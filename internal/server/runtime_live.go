package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/devicechannel"
	"github.com/YoungsGao/agents-anywhere-go/internal/runtimes"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const approvalCapability = "session.interaction.approval"
const liveRPCDeadline = 5 * time.Second

var (
	errRuntimeReply    = errors.New("invalid runtime response")
	errRuntimeReplaced = errors.New("connector connection changed")
)

type liveParts struct {
	peer                *devicechannel.Peer
	connectorID         string
	runtimeID           string
	touched             time.Time
	state               map[string]any
	capabilities        map[string]any
	notices             map[string]map[string]any
	catalogs            map[string]any
	stateRevision       int64
	sourceStateRevision int64
}

type catalogKey struct{ connector, runtime, instance, kind string }
type sharedCatalog struct {
	peer    *devicechannel.Peer
	hash    string
	catalog map[string]any
	seen    time.Time
}

type liveCache struct {
	catalogs map[catalogKey]sharedCatalog
	mu       sync.Mutex
	sessions map[string]liveParts
}

func newLiveCache() *liveCache {
	return &liveCache{sessions: make(map[string]liveParts), catalogs: make(map[catalogKey]sharedCatalog)}
}

func (s *Server) currentLive(row session) liveParts {
	peer := s.hub.OnlinePeer(row.ConnectorID)
	if peer == nil {
		return liveParts{}
	}
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	current := s.live.sessions[row.ID]
	if current.peer != peer || time.Since(current.touched) > 10*time.Minute {
		current = liveParts{}
	}
	// Only the read view combines immutable defaults with session overrides.
	view := make(map[string]any, 2)
	for _, kind := range []string{"model", "permission"} {
		if value := s.live.shared(row, peer, kind); value != nil {
			view[kind] = value
		}
	}
	maps.Copy(view, current.catalogs)
	current.catalogs = view
	return current
}

// Caller holds live.mu.
func (cache *liveCache) shared(row session, peer *devicechannel.Peer, kind string) map[string]any {
	entry := cache.catalogs[catalogKey{row.ConnectorID, row.RuntimeType, row.RuntimeID, kind}]
	if entry.peer != peer || time.Since(entry.seen) > 90*time.Second {
		return nil
	}
	return entry.catalog
}

func (s *Server) updateLive(row session, peer *devicechannel.Peer, change func(*liveParts) bool) bool {
	if peer == nil || !s.hub.Current(row.ConnectorID, peer) {
		return false
	}
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	prior := s.live.sessions[row.ID]
	if prior.peer != peer {
		prior = liveParts{peer: peer, connectorID: row.ConnectorID, runtimeID: row.RuntimeID}
	}
	if !change(&prior) {
		return false
	}
	prior.touched = time.Now()
	if len(s.live.sessions) >= 1024 {
		var oldestID string
		var oldestTime time.Time
		for id, entry := range s.live.sessions {
			if oldestID == "" || entry.touched.Before(oldestTime) {
				oldestID, oldestTime = id, entry.touched
			}
		}
		delete(s.live.sessions, oldestID)
	}
	s.live.sessions[row.ID] = prior
	return true
}

func (s *Server) clearLive(peer *devicechannel.Peer) {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	for key, entry := range s.live.catalogs {
		if entry.peer == peer {
			delete(s.live.catalogs, key)
		}
	}
	for id, entry := range s.live.sessions {
		if entry.peer == peer {
			delete(s.live.sessions, id)
		}
	}
}

func (s *Server) clearRuntimeLive(connector, runtime string) {
	s.live.mu.Lock()
	defer s.live.mu.Unlock()
	for key := range s.live.catalogs {
		if key.connector == connector && key.instance == runtime {
			delete(s.live.catalogs, key)
		}
	}
	for id, entry := range s.live.sessions {
		if entry.connectorID == connector && entry.runtimeID == runtime {
			delete(s.live.sessions, id)
		}
	}
}

func (p liveParts) noticeList() []map[string]any {
	keys := make([]string, 0, len(p.notices))
	for id := range p.notices {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	output := make([]map[string]any, 0, len(keys))
	for _, id := range keys {
		output = append(output, p.notices[id])
	}
	return output
}

func (p liveParts) catalogViews() map[string]any {
	catalogs := make(map[string]any, len(p.catalogs)+2)
	maps.Copy(catalogs, p.catalogs)
	for _, kind := range []string{"model", "permission"} {
		if catalog := selectionCatalog(p.state, kind); catalog != nil {
			catalogs[kind] = catalog
		}
	}
	return catalogs
}

func selectionCatalog(state map[string]any, kind string) map[string]any {
	metadata := objectValue(state["metadata"])
	if jsonText(state["runtime"]) != "claude" || jsonText(metadata["source"]) != "claude.desktop" {
		return nil
	}
	catalog := objectValue(objectValue(metadata["selectionCatalogs"])[kind])
	itemsKey := "models"
	if kind == "permission" {
		itemsKey = "permissions"
	}
	items, ok := catalog[itemsKey].([]any)
	if !ok || len(items) == 0 || len(items) > 200 {
		return nil
	}
	catalog = maps.Clone(catalog)
	catalog["runtime"] = state["runtime"]
	catalog["runtimeId"] = state["runtimeId"]
	return catalog
}

func rpcFailure(c *gin.Context, err error, method string) {
	var remote *devicechannel.RPCError
	switch {
	case errors.Is(err, devicechannel.ErrOffline), errors.Is(err, errRuntimeReplaced):
		fail(c, 409, "connector is offline or reconnecting")
	case errors.Is(err, context.DeadlineExceeded):
		fail(c, 504, gin.H{"code": "runtime_" + method + "_timeout", "message": "connector request timed out"})
	case errors.Is(err, devicechannel.ErrBusy):
		fail(c, 503, "connector is busy")
	case errors.As(err, &remote):
		fail(c, 502, gin.H{"code": remote.Code, "message": remote.Message})
	default:
		fail(c, 502, gin.H{"code": "invalid_runtime_response", "message": "connector did not return a valid " + method + " response"})
	}
}

func sessionParams(row session) map[string]any {
	params := map[string]any{"sessionId": row.ID, "runtime": row.RuntimeType, "runtimeId": row.RuntimeID}
	if row.ExternalSessionID != nil {
		params["externalSessionId"] = *row.ExternalSessionID
	}
	return params
}

func callPeer(ctx context.Context, peer *devicechannel.Peer, method string, params map[string]any) (map[string]any, error) {
	if peer == nil {
		return nil, devicechannel.ErrOffline
	}
	ctx, cancel := context.WithTimeout(ctx, liveRPCDeadline)
	defer cancel()
	raw, err := peer.Call(ctx, method, params)
	if err != nil {
		return nil, err
	}
	result, err := decodeObject(raw)
	if err != nil {
		return nil, errRuntimeReply
	}
	return result, nil
}

func bindingOK(row session, value map[string]any) bool {
	for key, want := range map[string]string{"runtime": row.RuntimeType, "runtimeType": row.RuntimeType, "runtimeId": row.RuntimeID} {
		if got := jsonText(value[key]); got != "" && got != want {
			return false
		}
	}
	if got := jsonText(value["sessionId"]); got != "" && got != row.ID && got != ptrText(row.ExternalSessionID) {
		return false
	}
	if got := jsonText(value["externalSessionId"]); got != "" && row.ExternalSessionID != nil && got != *row.ExternalSessionID {
		return false
	}
	return true
}

func (s *Server) sessionRPC(ctx context.Context, row session, peer *devicechannel.Peer, method string, params map[string]any) (map[string]any, error) {
	result, err := callPeer(ctx, peer, method, params)
	if err != nil {
		return nil, err
	}
	if !s.hub.Current(row.ConnectorID, peer) {
		return nil, errRuntimeReplaced
	}
	if !bindingOK(row, result) {
		return nil, errRuntimeReply
	}
	return result, nil
}

func valueNumber(value any) int64 {
	switch v := value.(type) {
	case json.Number:
		n, _ := v.Int64()
		return n
	case int64:
		return v
	case int:
		return int64(v)
	default:
		return 0
	}
}

func nonNilObject(v any) map[string]any {
	if result := objectValue(v); result != nil {
		return result
	}
	return map[string]any{}
}

func (s *Server) storeState(row session, peer *devicechannel.Peer, raw map[string]any) bool {
	if raw == nil || !bindingOK(row, raw) {
		return false
	}
	state := map[string]any{
		"sessionId": row.ID, "runtime": row.RuntimeType, "runtimeType": row.RuntimeType, "runtimeId": row.RuntimeID,
		"externalSessionId": row.ExternalSessionID, "status": raw["status"], "statusReason": raw["statusReason"],
		"error": objectValue(raw["error"]), "selections": nonNilObject(raw["selections"]), "metadata": nonNilObject(raw["metadata"]),
	}
	switch state["status"] {
	case "idle", "waiting", "pending", "running", "stopping", "waiting_approval", "blocked", "error", "disconnected":
	case nil:
		state["status"] = "idle"
	default:
		return false
	}
	payloadChanged := false
	catalogUpdates := make(map[string]any, 2)
	changed := s.updateLive(row, peer, func(p *liveParts) bool {
		sourceRevision := max(valueNumber(raw["revision"]), valueNumber(raw["updatedSeq"]))
		if _, ok := runtimes.APDisplayName(row.RuntimeType); ok {
			if revision, valid := safeRevision(objectValue(raw["metadata"])["ap_version"]); valid {
				sourceRevision = revision + 1
			}
		}
		if sourceRevision > 0 && sourceRevision < p.sourceStateRevision {
			return false
		}
		advanced := sourceRevision > p.sourceStateRevision
		if advanced {
			p.sourceStateRevision = sourceRevision
		}
		if p.state != nil {
			prior := maps.Clone(p.state)
			delete(prior, "updatedSeq")
			delete(prior, "createdAt")
			delete(prior, "updatedAt")
			a, _ := json.Marshal(prior)
			b, _ := json.Marshal(state)
			if string(a) == string(b) {
				return advanced
			}
		}
		p.stateRevision = max(row.Sequence, p.stateRevision+1)
		state["createdAt"], state["updatedAt"], state["updatedSeq"] = iso(row.CreatedAt), nowISO(), p.stateRevision
		for _, kind := range []string{"model", "permission"} {
			previous, next := selectionCatalog(p.state, kind), selectionCatalog(state, kind)
			if !reflect.DeepEqual(previous, next) {
				if next != nil {
					catalogUpdates[kind] = next
				} else if fallback := p.catalogs[kind]; fallback != nil {
					catalogUpdates[kind] = fallback
				} else if shared := s.live.shared(row, peer, kind); shared != nil {
					catalogUpdates[kind] = shared
				}
			}
		}
		p.state = state
		payloadChanged = true
		return true
	})
	if changed && payloadChanged {
		s.streams.liveChanged(row, "runtime.state.updated", gin.H{"state": state})
		for kind, catalog := range catalogUpdates {
			s.streams.liveChanged(row, "runtime.catalog.updated", gin.H{"catalogType": kind, "catalog": catalog})
		}
		if state["status"] == "idle" {
			s.wakeQueue(row.ID)
		}
	}
	return true
}

func (s *Server) fetchState(ctx context.Context, row session, peer *devicechannel.Peer) error {
	previous := s.currentLive(row).stateRevision
	result, err := s.sessionRPC(ctx, row, peer, "session.state", sessionParams(row))
	if err != nil {
		return err
	}
	if s.currentLive(row).stateRevision > previous {
		return nil
	}
	if result["state"] != nil && !s.storeState(row, peer, objectValue(result["state"])) {
		return errRuntimeReply
	}
	return nil
}

func emptyCapabilities(capabilities map[string]any) map[string]any {
	if capabilities == nil {
		return map[string]any{"revision": 0, "capabilities": []any{}}
	}
	return capabilities
}

func normalizeCapabilitySet(raw any) map[string]any {
	set := objectValue(raw)
	rev, ok := set["revision"].(json.Number)
	if !ok {
		return nil
	}
	version, err := rev.Int64()
	if err != nil || version < 0 || version > maxSequence {
		return nil
	}
	list, ok := set["capabilities"].([]any)
	if !ok {
		if _, present := set["capabilities"]; present {
			return nil
		}
		set["capabilities"] = []any{}
		return set
	}
	for _, value := range list {
		entry := objectValue(value)
		if jsonText(entry["capabilityId"]) == "" {
			return nil
		}
		// Connectors may omit defaults. Native clients decode these fields as required.
		if entry["version"] == nil {
			entry["version"] = "1"
		}
		if entry["scope"] == nil {
			entry["scope"] = "runtime"
		}
		if entry["parameters"] == nil {
			entry["parameters"] = map[string]any{}
		}
		for _, key := range []string{"supported", "available", "allowed"} {
			item, present := entry[key]
			if !present {
				entry[key] = true
			} else if _, ok := item.(bool); !ok {
				return nil
			}
		}
	}
	return set
}

func flag(entry map[string]any, key string) bool {
	value, ok := entry[key].(bool)
	return entry != nil && (!ok || value)
}

var requiredCapabilities = []string{"session.send_message", "session.interrupt", "session.steer", approvalCapability,
	"session.commands", "session.goal", "session.planning", "session.plan_document", "session.plan_review", "catalog.model", "catalog.permission", "catalog.effort"}

func sessionCapabilityServed(id string) bool {
	switch id {
	case approvalCapability, "runtime.attachment", "session.commands", "catalog.model", "catalog.permission", "catalog.effort",
		"session.send_message", "session.interrupt", "session.steer",
		"session.goal", "session.planning", "session.plan_document", "session.plan_review", "session.close", "session.recover",
		"session.configuration.read", "session.configuration.update", "session.execution_position.read", "session.execution_position.select":
		return true
	default:
		return false
	}
}

func (s *Server) effectiveCapabilities(row session, raw map[string]any) map[string]any {
	online := s.hub.Online(row.ConnectorID)
	list, _ := raw["capabilities"].([]any)
	best := map[string]map[string]any{}
	scores := map[string]int{}
	for _, value := range list {
		e := objectValue(value)
		id := jsonText(e["capabilityId"])
		scope, sessionID, runtime, instance := jsonText(e["scope"]), jsonText(e["sessionId"]), jsonText(e["runtime"]), jsonText(e["runtimeId"])
		if id == "" || (runtime != "" && runtime != row.RuntimeType) || (instance != "" && instance != row.RuntimeID) ||
			(sessionID != "" && sessionID != row.ID) || scope == "session" && sessionID == "" {
			continue
		}
		score := 1
		if scope == "session" {
			score += 2
		}
		if instance != "" {
			score++
		}
		if score > scores[id] {
			best[id], scores[id] = e, score
		}
	}
	// The action endpoints for subsequent milestones have their own policy.
	ids := append([]string(nil), requiredCapabilities...)
	for _, id := range []string{"runtime.attachment", "session.close", "session.recover", "session.configuration.read", "session.configuration.update",
		"session.execution_position.read", "session.execution_position.select"} {
		if best[id] != nil {
			ids = append(ids, id)
		}
	}
	projected := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		src := best[id]
		supported := flag(src, "supported")
		served := sessionCapabilityServed(id)
		available := supported && served && online && row.ArchivedAt == nil && row.SourceAvailability == "available" && flag(src, "available")
		readOnly := id == "session.configuration.read" || id == "session.execution_position.read"
		allowed := (src == nil || flag(src, "allowed")) && (row.Takeover || readOnly)
		var reason any
		switch {
		case !supported:
			reason = "runtime_capability_unsupported"
		case !online:
			reason = "connector_offline"
		case !served:
			reason = "server_capability_unavailable"
		case row.ArchivedAt != nil:
			reason = "session_archived"
		case row.SourceAvailability != "available":
			reason = "session_source_unavailable"
		case !allowed && !row.Takeover && !readOnly:
			reason = "session_not_taken_over"
		case !available || !allowed:
			reason = src["unavailableReason"]
			if reason == nil {
				reason = "runtime_capability_unavailable"
			}
		}
		version := jsonText(src["version"])
		if version == "" {
			version = "1"
		}
		projected = append(projected, map[string]any{
			"capabilityId": id, "version": version, "scope": "session", "runtime": row.RuntimeType, "runtimeId": row.RuntimeID,
			"sessionId": row.ID, "supported": supported, "available": available, "allowed": allowed, "unavailableReason": reason,
			"parameters": nonNilObject(src["parameters"]), "metadata": nonNilObject(src["metadata"]),
		})
	}
	queueSupported := flag(best["session.send_message"], "supported")
	if _, ok := runtimes.APDisplayName(row.RuntimeType); ok {
		queueSupported = false
	}
	queueAvailable := queueSupported && online && row.ArchivedAt == nil && row.SourceAvailability == "available"
	var queueReason any
	switch {
	case !queueSupported:
		queueReason = "runtime_capability_unsupported"
	case !online:
		queueReason = "connector_offline"
	case row.ArchivedAt != nil:
		queueReason = "session_archived"
	case row.SourceAvailability != "available":
		queueReason = "session_source_unavailable"
	case !row.Takeover:
		queueReason = "session_not_taken_over"
	}
	projected = append(projected, map[string]any{"capabilityId": "session.queue", "version": "1", "scope": "session", "runtime": row.RuntimeType,
		"runtimeId": row.RuntimeID, "sessionId": row.ID, "supported": queueSupported, "available": queueAvailable,
		"allowed": row.Takeover, "unavailableReason": queueReason, "metadata": gin.H{"maxItems": maxQueue}, "parameters": gin.H{}})
	return map[string]any{"revision": max(row.MetaSeq, valueNumber(raw["revision"])), "capabilities": projected}
}

func (s *Server) storeCapabilities(row session, peer *devicechannel.Peer, set map[string]any) {
	changed := s.updateLive(row, peer, func(p *liveParts) bool {
		if valueNumber(set["revision"]) < valueNumber(p.capabilities["revision"]) {
			return false
		}
		left, _ := json.Marshal(p.capabilities)
		right, _ := json.Marshal(set)
		if string(left) == string(right) {
			return false
		}
		p.capabilities = set
		return true
	})
	if changed {
		s.streams.liveChanged(row, "runtime.capability.updated", gin.H{"capabilitySet": s.effectiveCapabilities(row, set)})
	}
}

func (s *Server) fetchCapabilities(ctx context.Context, row session, peer *devicechannel.Peer) (map[string]any, error) {
	result, err := s.sessionRPC(ctx, row, peer, "session.capabilities", sessionParams(row))
	if err != nil {
		return nil, err
	}
	set := normalizeCapabilitySet(result["capabilitySet"])
	if set == nil {
		return nil, errRuntimeReply
	}
	s.storeCapabilities(row, peer, set)
	if current := s.currentLive(row).capabilities; valueNumber(current["revision"]) > valueNumber(set["revision"]) {
		return current, nil
	}
	return set, nil
}

func validNotice(row session, raw any) map[string]any {
	n := objectValue(raw)
	id := jsonText(n["noticeId"])
	source := objectValue(n["source"])
	if id == "" || len(id) > 190 || !bindingOK(row, n) ||
		jsonText(source["runtime"]) != "platform" && !bindingOK(row, source) {
		return nil
	}
	n = maps.Clone(n)
	n["sessionId"] = row.ID
	if _, exists := n["revision"]; !exists {
		n["revision"] = int64(1)
	}
	if n["status"] == nil {
		n["status"] = "open"
	}
	return n
}

func (s *Server) fetchNotices(ctx context.Context, row session, peer *devicechannel.Peer) ([]map[string]any, error) {
	result, err := s.sessionRPC(ctx, row, peer, "session.notices", sessionParams(row))
	if err != nil {
		return nil, err
	}
	raw, ok := result["notices"].([]any)
	if !ok || len(raw) > 256 {
		return nil, errRuntimeReply
	}
	list := make([]map[string]any, 0, len(raw))
	index := make(map[string]map[string]any, len(raw))
	for _, value := range raw {
		n := validNotice(row, value)
		if n == nil {
			return nil, errRuntimeReply
		}
		list = append(list, n)
		index[jsonText(n["noticeId"])] = n
	}
	s.updateLive(row, peer, func(p *liveParts) bool { p.notices = index; return true })
	return list, nil
}

func (s *Server) snapshotLive(parent context.Context, row session) liveParts {
	saved, _ := s.durableAPState(parent, row)
	peer := s.hub.OnlinePeer(row.ConnectorID)
	if peer == nil {
		return liveParts{state: saved}
	}
	ctx, cancel := context.WithTimeout(parent, 1200*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	if saved == nil {
		wg.Go(func() { _ = s.fetchState(ctx, row, peer) })
	}
	wg.Go(func() { _, _ = s.fetchCapabilities(ctx, row, peer) })
	wg.Go(func() { _, _ = s.fetchNotices(ctx, row, peer) })
	wg.Wait()
	live := s.currentLive(row)
	if live.state == nil || saved != nil &&
		valueNumber(objectValue(saved["metadata"])["ap_version"]) > valueNumber(objectValue(live.state["metadata"])["ap_version"]) {
		live.state = saved
	}
	return live
}

func (s *Server) sessionState(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	saved, err := s.durableAPState(c.Request.Context(), row)
	if err != nil {
		s.databaseError(c, err)
		return
	}
	if saved != nil {
		c.JSON(200, gin.H{"state": saved, "serverTime": nowISO()})
		return
	}
	peer := s.hub.OnlinePeer(row.ConnectorID)
	if peer != nil {
		if err := s.fetchState(c.Request.Context(), row, peer); errors.Is(err, errRuntimeReply) {
			rpcFailure(c, err, "state")
			return
		}
	}
	state := s.currentLive(row).state
	if state == nil {
		state = map[string]any{"sessionId": row.ID, "runtime": row.RuntimeType, "runtimeType": row.RuntimeType, "runtimeId": row.RuntimeID,
			"externalSessionId": row.ExternalSessionID, "status": "idle", "statusReason": "runtime_state_unavailable", "updatedSeq": row.Sequence,
			"selections": map[string]any{}, "error": nil, "metadata": map[string]any{}, "createdAt": iso(row.CreatedAt), "updatedAt": iso(row.UpdatedAt)}
	}
	c.JSON(200, gin.H{"state": state, "serverTime": nowISO()})
}

func (s *Server) sessionCapabilities(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	set, err := s.fetchCapabilities(c.Request.Context(), row, s.hub.OnlinePeer(row.ConnectorID))
	if err != nil {
		rpcFailure(c, err, "capabilities")
		return
	}
	c.JSON(200, gin.H{"connectorId": row.ConnectorID, "capabilitySet": s.effectiveCapabilities(row, set), "serverTime": nowISO()})
}

func (s *Server) sessionNotices(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	list, err := s.fetchNotices(c.Request.Context(), row, s.hub.OnlinePeer(row.ConnectorID))
	if err != nil {
		rpcFailure(c, err, "notices")
		return
	}
	c.JSON(200, gin.H{"notices": list, "serverTime": nowISO()})
}

func (s *Server) requireCapability(c *gin.Context, row session, peer *devicechannel.Peer, id string) bool {
	return s.requireTurnCapability(c, row, peer, id, nil)
}

func controlTurn(raw map[string]any) string {
	return jsonText(objectValue(objectValue(raw["metadata"])["control"])["turnId"])
}

func (s *Server) requireTurnCapability(c *gin.Context, row session, peer *devicechannel.Peer, id string, expected *string) bool {
	raw, err := s.fetchCapabilities(c.Request.Context(), row, peer)
	if err != nil {
		rpcFailure(c, err, "capabilities")
		return false
	}
	if expected != nil && row.RuntimeType == "codex" {
		turn := controlTurn(raw)
		if *expected != "" && *expected != turn {
			fail(c, 409, gin.H{"code": "turn_changed", "message": "回合已变化，请刷新后再操作。"})
			return false
		}
		*expected = turn
	}
	for _, entry := range s.effectiveCapabilities(row, raw)["capabilities"].([]map[string]any) {
		if entry["capabilityId"] == id && flag(entry, "supported") && flag(entry, "available") && flag(entry, "allowed") {
			return true
		}
	}
	fail(c, 409, "session capability is unavailable: "+id)
	return false
}

func (s *Server) sessionCatalog(method, field string) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, ok := s.loadSession(c)
		if !ok {
			return
		}
		var fallback map[string]any
		if method == "runtime.modelCatalog" || method == "runtime.permissionCatalog" {
			kind := "model"
			if method == "runtime.permissionCatalog" {
				kind = "permission"
			}
			live := s.currentLive(row)
			state := live.state
			// Codex uses the runtime catalog for every thread. Other adapters
			// can implement scoped reads and must keep that RPC.
			if row.RuntimeType == "codex" && live.catalogs[kind] != nil {
				c.JSON(200, gin.H{field: live.catalogs[kind], "serverTime": nowISO()})
				return
			}
			fallback = selectionCatalog(state, kind)
			if fallback != nil && objectValue(state["metadata"])["desktopSelectionEditable"] != true {
				c.JSON(200, gin.H{field: fallback, "serverTime": nowISO()})
				return
			}
		}
		peer := s.hub.OnlinePeer(row.ConnectorID)
		params := sessionParams(row)
		params["limit"] = 200
		if method == "session.commands" {
			limit, ok := intParam(c, "limit", 100, 1, 1000)
			if !ok {
				return
			}
			if !s.requireCapability(c, row, peer, "session.commands") {
				return
			}
			params = sessionParams(row)
			params["limit"] = limit
			if query, present := c.GetQuery("query"); present && len(query) <= 4096 {
				params["query"] = query
			}
		}
		result, err := s.sessionRPC(c.Request.Context(), row, peer, method, params)
		if err != nil {
			if fallback != nil {
				c.JSON(200, gin.H{field: fallback, "serverTime": nowISO()})
				return
			}
			rpcFailure(c, err, field)
			return
		}
		if !validCatalogField(field, result[field]) {
			rpcFailure(c, errRuntimeReply, field)
			return
		}
		c.JSON(200, gin.H{field: result[field], "serverTime": nowISO()})
	}
}

func validCatalogField(field string, value any) bool {
	if field == "commands" {
		_, ok := value.([]any)
		return ok
	}
	return objectValue(value) != nil
}

func (s *Server) sessionSelections(c *gin.Context) {
	var input struct {
		Selections map[string]*string `json:"selections"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if len(input.Selections) < 1 || len(input.Selections) > 32 {
		fail(c, 422, "selections must contain 1 to 32 entries")
		return
	}
	for key, value := range input.Selections {
		if key == "" || len(key) > 128 || value != nil && len(*value) > 1024 {
			fail(c, 422, "invalid selection")
			return
		}
	}
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	if !row.Takeover || row.ArchivedAt != nil || row.SourceAvailability != "available" {
		fail(c, 409, "session is not available for selection changes")
		return
	}
	peer := s.hub.OnlinePeer(row.ConnectorID)
	params := sessionParams(row)
	params["selections"] = input.Selections
	result, err := s.sessionRPC(c.Request.Context(), row, peer, "session.selections.update", params)
	if err != nil {
		rpcFailure(c, err, "selections")
		return
	}
	if result["ok"] == false {
		fail(c, 409, gin.H{"code": result["code"], "message": result["message"]})
		return
	}
	if raw := objectValue(result["state"]); raw != nil {
		s.storeState(row, peer, raw)
	} else {
		_ = s.fetchState(c.Request.Context(), row, peer)
	}
	c.JSON(200, gin.H{"ok": true, "state": s.currentLive(row).state, "connectorResult": result, "serverTime": nowISO()})
}

func (s *Server) syncSession(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	if row.ExternalSessionID == nil {
		fail(c, 409, "session has no external runtime id")
		return
	}
	result, err := s.sessionRPC(c.Request.Context(), row, s.hub.OnlinePeer(row.ConnectorID), "session.sync", sessionParams(row))
	if err != nil {
		rpcFailure(c, err, "sync")
		return
	}
	rpcResult(c, true, result, "", "")
}

func (s *Server) ingestLive(ctx context.Context, connector string, item notification) *rejection {
	data, err := decodeObject(item.Params)
	if err != nil {
		return rejected(item.Method, "invalid_runtime_update", "invalid live payload")
	}
	idData := data
	if child := objectValue(data["state"]); jsonText(data["sessionId"]) == "" && child != nil {
		idData = child
	}
	if child := objectValue(data["notice"]); jsonText(data["sessionId"]) == "" && child != nil {
		idData = child
	}
	id := sessionIdentity{jsonText(idData["sessionId"]), jsonText(data["runtime"]), jsonText(data["runtimeType"]), jsonText(data["runtimeId"]), jsonText(data["externalSessionId"])}
	if hint := objectValue(idData["source"]); id.Runtime == "" && hint != nil && jsonText(hint["runtime"]) != "platform" {
		id.Runtime, id.RuntimeID = jsonText(hint["runtime"]), jsonText(hint["runtimeId"])
	}
	peer := s.hub.OnlinePeer(connector)
	if item.Method == "runtime.catalog.updated" && id.SessionID == "" {
		return s.ingestRuntimeCatalog(ctx, connector, item, data, peer)
	}
	if item.Method == "runtime.capability.updated" && id.SessionID == "" {
		set := objectValue(data["capabilitySet"])
		if set == nil {
			set = data
		}
		if list, ok := set["capabilities"].([]any); ok && len(list) > 0 {
			id.SessionID = jsonText(objectValue(list[0])["sessionId"])
		}
		if id.SessionID == "" {
			return nil
		}
	}
	if !id.acceptable() {
		return rejected(item.Method, "invalid_runtime_update", "sessionId is required")
	}
	row, err := resolveSession(s.db.WithContext(ctx), connector, id, false)
	if errors.Is(err, gorm.ErrRecordNotFound) || peer == nil {
		return nil
	}
	if err != nil {
		return sessionIngestError(item.Method, err)
	}
	switch item.Method {
	case "session.state.updated", "runtime.state.updated":
		state := objectValue(data["state"])
		if state == nil {
			state = data
		}
		// History discovery can use a different platform ID for a session first
		// created remotely. resolveSession already matched that alias by device,
		// runtime instance and native ID. Validate every other field as usual.
		if id.SessionID != row.ID && jsonText(state["sessionId"]) == id.SessionID {
			state["sessionId"] = row.ID
		}
		if !s.storeState(row, peer, state) {
			return rejected(item.Method, "invalid_runtime_state", "runtime state does not match the session")
		}
	case "notice.upsert", "runtime.notice.updated":
		raw := data["notice"]
		if raw == nil {
			raw = data
		}
		n := validNotice(row, raw)
		if n == nil {
			return rejected(item.Method, "invalid_runtime_notices", "invalid notice")
		}
		noticeID := jsonText(n["noticeId"])
		changed := s.updateLive(row, peer, func(p *liveParts) bool {
			if valueNumber(n["revision"]) < valueNumber(p.notices[noticeID]["revision"]) {
				return false
			}
			p.notices = maps.Clone(p.notices)
			if p.notices == nil {
				p.notices = map[string]map[string]any{}
			}
			p.notices[noticeID] = n
			return true
		})
		if changed {
			s.recordApprovalNotice(ctx, row, n)
			s.streams.liveChanged(row, "runtime.notice.updated", gin.H{"notice": n})
		}
	case "runtime.notice.snapshot":
		items, ok := data["notices"].([]any)
		if !ok || len(items) > 256 {
			return rejected(item.Method, "invalid_runtime_notices", "invalid notice snapshot")
		}
		list := make([]map[string]any, 0, len(items))
		index := make(map[string]map[string]any, len(items))
		for _, raw := range items {
			n := validNotice(row, raw)
			if n == nil {
				return rejected(item.Method, "invalid_runtime_notices", "invalid notice")
			}
			list = append(list, n)
			index[jsonText(n["noticeId"])] = n
		}
		if s.updateLive(row, peer, func(p *liveParts) bool { p.notices = index; return true }) {
			for _, notice := range list {
				s.recordApprovalNotice(ctx, row, notice)
			}
			s.streams.liveChanged(row, "runtime.notice.snapshot", gin.H{"notices": list})
		}
	case "runtime.capability.updated":
		raw := data["capabilitySet"]
		if raw == nil {
			raw = data
		}
		set := normalizeCapabilitySet(raw)
		if set == nil {
			return rejected(item.Method, "invalid_capability_set", "invalid runtime capability set")
		}
		s.storeCapabilities(row, peer, set)
	case "runtime.catalog.updated":
		s.storeCatalog(row, peer, data)
	case "runtime.error":
		s.usageObservation(ctx, row, "runtime_error", digest(string(item.Params))+"|"+clock().Format("2006-01-02T15:04"), "", nil)
		s.streams.liveChanged(row, "runtime.refetch_required", gin.H{"reason": "runtime_error"})
	}
	return nil
}

func (s *Server) storeCatalog(row session, peer *devicechannel.Peer, data map[string]any) {
	typ := jsonText(data["catalogType"])
	if (typ == "model" || typ == "permission") && objectValue(data["catalog"]) != nil {
		var overridden bool
		changed := s.updateLive(row, peer, func(p *liveParts) bool {
			if reflect.DeepEqual(p.catalogs[typ], data["catalog"]) {
				return false
			}
			p.catalogs = maps.Clone(p.catalogs)
			if p.catalogs == nil {
				p.catalogs = map[string]any{}
			}
			p.catalogs[typ] = data["catalog"]
			overridden = selectionCatalog(p.state, typ) != nil
			return true
		})
		if changed && !overridden {
			s.streams.liveChanged(row, "runtime.catalog.updated", gin.H{"catalogType": typ, "catalog": data["catalog"]})
		}
	}
}

func (s *Server) ingestRuntimeCatalog(ctx context.Context, connector string, item notification, data map[string]any, peer *devicechannel.Peer) *rejection {
	runtime, instance := identityValues(jsonText(data["runtime"]), jsonText(data["runtimeType"]), jsonText(data["runtimeId"]))
	if peer == nil || !validRuntimeIdentity(runtime, instance) {
		return nil
	}
	kind := jsonText(data["catalogType"])
	catalog := objectValue(data["catalog"])
	if (kind != "model" && kind != "permission") || catalog == nil || !s.hub.Current(connector, peer) {
		return nil
	}
	key := catalogKey{connector, runtime, instance, kind}
	raw, err := json.Marshal(catalog)
	if err != nil {
		return sessionIngestError(item.Method, err)
	}
	hash := digest(string(raw))
	s.live.mu.Lock()
	prior := s.live.catalogs[key]
	if prior.peer == peer && prior.hash == hash {
		prior.seen = time.Now()
		s.live.catalogs[key] = prior
		s.live.mu.Unlock()
		return nil
	}
	s.live.mu.Unlock()
	// A remote stream hub may have subscribers we cannot see locally.
	ids := s.streams.subscribedSessions()
	var rows []session
	if len(ids) > 0 || s.streams.broadcast != nil {
		query := s.db.WithContext(ctx).Select("id", "sequence").Where("connector_id=? AND runtime_type=? AND runtime_id=?", connector, runtime, instance)
		if s.streams.broadcast == nil {
			query = query.Where("id IN ?", ids)
		}
		if err := query.Find(&rows).Error; err != nil {
			return sessionIngestError(item.Method, err)
		}
	}
	if !s.hub.Current(connector, peer) {
		return nil
	}
	s.live.mu.Lock()
	if current := s.live.catalogs[key]; current.peer == peer && current.hash == hash {
		s.live.mu.Unlock()
		return nil
	}
	for k, v := range s.live.catalogs {
		if time.Since(v.seen) > 10*time.Minute {
			delete(s.live.catalogs, k)
		}
	}
	s.live.catalogs[key] = sharedCatalog{peer, hash, catalog, time.Now()}
	targets := rows[:0]
	for _, row := range rows {
		entry := s.live.sessions[row.ID]
		if entry.peer == peer && (entry.catalogs[kind] != nil || selectionCatalog(entry.state, kind) != nil) {
			continue
		}
		targets = append(targets, row)
	}
	s.live.mu.Unlock()
	// Serialization and remote stream publication must not block state reads.
	for _, row := range targets {
		s.streams.liveChanged(row, "runtime.catalog.updated", gin.H{"catalogType": kind, "catalog": catalog})
	}
	return nil
}
