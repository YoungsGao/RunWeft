package server

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type sessionIdentity struct {
	SessionID   string `json:"sessionId"`
	Runtime     string `json:"runtime"`
	RuntimeType string `json:"runtimeType"`
	RuntimeID   string `json:"runtimeId"`
	ExternalID  string `json:"externalSessionId"`
}

func (i sessionIdentity) nativeKey() *string {
	if i.ExternalID == "" {
		return nil
	}
	key := digest(i.ExternalID)
	return &key
}

func (i sessionIdentity) acceptable() bool {
	return i.SessionID != "" && len(i.SessionID) <= 190 && !strings.ContainsRune(i.SessionID, 0) && len(i.ExternalID) <= 384 &&
		(i.Runtime == "" || i.RuntimeType == "" || i.Runtime == i.RuntimeType)
}

// An existing database binding is authoritative. An alias is only looked
// up on the authenticated device and in the named runtime instance.
func resolveSession(tx *gorm.DB, connector string, i sessionIdentity, lock bool) (session, error) {
	var row session
	find := func() *gorm.DB {
		if lock {
			return tx.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		return tx
	}
	err := find().Where("id = ?", i.SessionID).Take(&row).Error
	if err == nil {
		if row.ConnectorID != connector || retiredRuntimeType(row.RuntimeType) ||
			(i.Runtime != "" && i.Runtime != row.RuntimeType) ||
			(i.RuntimeType != "" && i.RuntimeType != row.RuntimeType) || (i.RuntimeID != "" && i.RuntimeID != row.RuntimeID) ||
			(i.ExternalID != "" && row.ExternalSessionID != nil && i.ExternalID != *row.ExternalSessionID) {
			return row, errSessionBinding
		}
		return row, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) || i.ExternalID == "" {
		return row, err
	}
	runtimeType, runtimeID := identityValues(i.Runtime, i.RuntimeType, i.RuntimeID)
	if !validRuntimeIdentity(runtimeType, runtimeID) {
		return row, errSessionBinding
	}
	err = find().Where("connector_id = ? AND runtime_type = ? AND runtime_id = ? AND external_key = ?",
		connector, runtimeType, runtimeID, i.nativeKey()).Take(&row).Error
	return row, err
}

func identityValues(runtime, alias, instance string) (string, string) {
	if runtime == "" {
		runtime = alias
	}
	if runtime == "" {
		runtime = "codex"
	}
	if instance == "" {
		instance = runtime
	}
	return runtime, instance
}

func parseTimestamp(value string) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, err
	}
	parsed = parsed.UTC().Truncate(time.Microsecond)
	return &parsed, nil
}

func older(a, b *time.Time) bool { return a != nil && b != nil && a.Before(*b) }
func newer(a, b *time.Time) bool { return a != nil && (b == nil || a.After(*b)) }

func (s *Server) ingestSessionMeta(ctx context.Context, connector string, item notification) *rejection {
	var p struct {
		sessionIdentity
		Title    *string `json:"title"`
		Cwd      *string `json:"cwd"`
		Activity string  `json:"lastActivityAt"`
		Synced   string  `json:"lastSyncedAt"`
		Observed string  `json:"sourceObservedAt"`
		Source   *struct {
			Availability string  `json:"availability"`
			Reason       *string `json:"reason"`
			Observed     string  `json:"observedAt"`
			Origin       *string `json:"observationOrigin"`
		} `json:"sourceState"`
	}
	if json.Unmarshal(item.Params, &p) != nil || !p.acceptable() ||
		(p.Title != nil && utf8.RuneCountInString(*p.Title) > 255) {
		return rejected(item.Method, "invalid_session_meta", "sessionId and valid session fields are required")
	}
	if item.Method == "session.source.updated" && p.Source == nil {
		var sourceRaw map[string]json.RawMessage
		_ = json.Unmarshal(item.Params, &sourceRaw)
		if sourceRaw["source"] != nil {
			_ = json.Unmarshal(sourceRaw["source"], &p.Source)
		}
		if p.Source == nil {
			_ = json.Unmarshal(item.Params, &p.Source)
		}
	}
	activity, activityErr := parseTimestamp(p.Activity)
	synced, syncErr := parseTimestamp(p.Synced)
	observed, obsErr := parseTimestamp(p.Observed)
	if p.Source != nil && p.Source.Observed != "" {
		observed, obsErr = parseTimestamp(p.Source.Observed)
	}
	if activityErr != nil || syncErr != nil || obsErr != nil {
		return rejected(item.Method, "invalid_session_meta", "invalid session timestamp")
	}
	if p.Source != nil {
		switch p.Source.Availability {
		case "available", "archived", "unavailable", "deleted", "missing", "unknown":
		default:
			return rejected(item.Method, "invalid_session_meta", "invalid source availability")
		}
		if (p.Source.Reason != nil && utf8.RuneCountInString(*p.Source.Reason) > 255) ||
			(p.Source.Origin != nil && *p.Source.Origin != "event" && *p.Source.Origin != "inventory" && *p.Source.Origin != "operation") {
			return rejected(item.Method, "invalid_session_meta", "invalid source observation")
		}
	}
	var row session
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var d device
		if err := activeDevice(tx, connector).Select("id", "user_id").Clauses(clause.Locking{Strength: "UPDATE"}).Take(&d).Error; err != nil {
			return err
		}
		var err error
		row, err = resolveSession(tx, connector, p.sessionIdentity, true)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		created := errors.Is(err, gorm.ErrRecordNotFound)
		if created && item.Method == "session.source.updated" {
			return nil
		}
		if created {
			runtimeType, runtimeID := identityValues(p.Runtime, p.RuntimeType, p.RuntimeID)
			if !validRuntimeIdentity(runtimeType, runtimeID) {
				return errSessionBinding
			}
			if p.Cwd == nil {
				return nil
			}
			now := clock()
			row = session{ID: p.SessionID, ConnectorID: d.ID, UserID: d.UserID, RuntimeType: runtimeType, RuntimeID: runtimeID,
				SourceAvailability: "available", CreatedAt: now, UpdatedAt: now}
		}
		if older(observed, row.SourceObservedAt) {
			return nil
		}
		updates := map[string]any{}
		if p.Cwd != nil && (ptrText(row.Cwd) != *p.Cwd || row.ProjectID == nil) {
			workspace, hash, ok := workspaceIdentity(*p.Cwd)
			if !ok {
				if created {
					return nil
				}
			} else {
				name := path.Base(strings.TrimRight(strings.ReplaceAll(workspace, "\\", "/"), "/"))
				if name == "." || name == "/" || !projectNameOK(name) {
					name = "Workspace"
				}
				project, err := ensureProject(tx, d.UserID, d.ID, workspace, hash, name, false)
				if err != nil {
					return err
				}
				updates["project_id"], updates["cwd"] = project.ID, workspace
			}
		}
		if p.Title != nil && !row.TitleLocked && ptrText(row.Title) != *p.Title {
			updates["title"] = *p.Title
		}
		if p.ExternalID != "" && row.ExternalSessionID == nil {
			updates["external_session_id"], updates["external_key"] = p.ExternalID, p.nativeKey()
		}
		if newer(activity, row.LastActivityAt) {
			updates["last_activity_at"] = activity
		}
		if newer(synced, row.LastSyncedAt) {
			updates["last_synced_at"] = synced
		}
		if newer(observed, row.SourceObservedAt) {
			updates["source_observed_at"] = observed
		}
		if p.Source != nil && !older(observed, row.SourceAvailabilityUpdatedAt) &&
			(p.Source.Availability != row.SourceAvailability || ptrText(p.Source.Reason) != ptrText(row.SourceAvailabilityReason) ||
				ptrText(p.Source.Origin) != ptrText(row.SourceObservationOrigin)) {
			when := clock()
			if observed != nil {
				when = *observed
			}
			if p.Source.Availability == "archived" && row.SourceAvailability == "available" && row.ArchivedAt == nil {
				updates["archived_at"] = when
			}
			updates["source_availability"], updates["source_availability_reason"] = p.Source.Availability, p.Source.Reason
			updates["source_availability_updated_at"], updates["source_observation_origin"] = when, p.Source.Origin
			updates["source_changed_at"] = clock()
		}
		if created {
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		}
		changed = len(updates) != 0
		return writeSessionMeta(tx, &row, updates)
	})
	if err != nil {
		return sessionIngestError(item.Method, err)
	}
	if changed {
		s.streams.sessionChanged(row)
	}
	return nil
}

func sessionIngestError(method string, err error) *rejection {
	switch {
	case errors.Is(err, errSessionBinding) || duplicate(err):
		return rejected(method, "session_identity_conflict", "notification does not match the session binding")
	case errors.Is(err, errSequence):
		return rejected(method, "sequence_exhausted", err.Error())
	default:
		return &rejection{Method: method, Code: "notification_failed", Message: "could not persist session update", Retryable: retryableDB(err)}
	}
}

func (s *Server) ingestTurnEnd(ctx context.Context, connector string, item notification) *rejection {
	var p struct {
		sessionIdentity
		TurnID     string `json:"turnId"`
		Outcome    string `json:"outcome"`
		DurationMS *int64 `json:"durationMs"`
	}
	if json.Unmarshal(item.Params, &p) != nil || !p.acceptable() {
		return rejected(item.Method, "invalid_turn_end", "sessionId is required")
	}
	switch p.Outcome {
	case "completed", "interrupted", "cancelled", "failed":
	default:
		return rejected(item.Method, "invalid_turn_end", "invalid outcome")
	}
	var row session
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		row, err = resolveSession(tx, connector, p.sessionIdentity, true)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		key := digest("turn-end:" + p.TurnID)
		if p.TurnID == "" {
			raw, _ := decodeObject(item.Params)
			canonical, _ := json.Marshal(raw)
			key = digest("turn-end:" + string(canonical))
		}
		fresh, err := addTimelineReceipt(tx, row.ID, key)
		if err != nil || !fresh {
			return err
		}
		changed = true
		duration, err := s.queueTurnEnded(tx, row, p.TurnID, p.Outcome)
		if err != nil {
			return err
		}
		if p.DurationMS != nil && *p.DurationMS >= 0 {
			duration = p.DurationMS
		}
		if err := s.recordUsageDuration(tx, row, "turn_ended", key, p.Outcome, duration); err != nil {
			return err
		}
		if strings.HasPrefix(row.ID, "sess_team_") {
			if err := recordTeamEnd(tx, row, p.Outcome); err != nil {
				return err
			}
		}
		return writeSessionMeta(tx, &row, map[string]any{"latest_turn_end_seq": row.Sequence + 1})
	})
	if err != nil {
		return sessionIngestError(item.Method, err)
	}
	if changed {
		if strings.HasPrefix(row.ID, "sess_team_") {
			s.wakeTeam(row.ID)
		}
		s.streams.sessionChanged(row)
		s.publishQueue(ctx, row)
		s.wakeQueue(row.ID)
	}
	return nil
}
