package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type timelineItem struct {
	SessionID      string `gorm:"primaryKey"`
	ID             string `gorm:"primaryKey"`
	OrderSeq       int32
	SourceOrderSeq int32
	SourceRevision int64
	Revision       int64
	UpdatedSeq     int64
	Fingerprint    string
	ObservedAt     *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
	Deleted        bool
	Body           []byte
}

type timelineSource struct {
	Runtime         string  `json:"runtime"`
	SessionID       *string `json:"sessionId"`
	ItemID          *string `json:"itemId"`
	ItemType        *string `json:"itemType"`
	Event           *string `json:"event"`
	DerivedKey      *string `json:"derivedKey"`
	ClientMessageID *string `json:"clientMessageId"`
}

type incomingItem struct {
	ID          string          `json:"id"`
	SessionID   string          `json:"sessionId"`
	TurnID      *string         `json:"turnId"`
	Type        string          `json:"type"`
	Status      string          `json:"status"`
	Role        *string         `json:"role"`
	Content     json.RawMessage `json:"content"`
	Source      timelineSource  `json:"source"`
	Order       *int64          `json:"orderSeq"`
	Revision    int64           `json:"revision"`
	ContentHash string          `json:"contentHash"`
	Created     *string         `json:"createdAt"`
	Updated     *string         `json:"updatedAt"`
	Completed   *string         `json:"completedAt"`
}

type snapshotRange struct {
	After   *int64 `json:"afterOrderSeq"`
	Through *int64 `json:"throughOrderSeq"`
}

func (r *snapshotRange) includes(order int64) bool {
	return r == nil || (r.After == nil || order > *r.After) && (r.Through == nil || order <= *r.Through)
}

func storableOrder(value *int64) bool {
	return value == nil || *value >= math.MinInt32 && *value <= math.MaxInt32
}

var errTimelineOrder = errors.New("timeline orderSeq is outside the signed 32-bit range")

func addTimelineReceipt(tx *gorm.DB, id, hash string) (bool, error) {
	err := tx.Exec("INSERT INTO timeline_receipts (session_id, fingerprint) VALUES (?, ?)", id, hash).Error
	if duplicate(err) {
		return false, nil
	}
	return err == nil, err
}

func (s *Server) ingestTimeline(ctx context.Context, connector string, item notification) *rejection {
	var p struct {
		sessionIdentity
		Item     json.RawMessage   `json:"item"`
		Items    []json.RawMessage `json:"items"`
		Complete bool              `json:"complete"`
		Range    json.RawMessage   `json:"snapshotRange"`
		Observed string            `json:"sourceObservedAt"`
	}
	if json.Unmarshal(item.Params, &p) != nil || !p.acceptable() {
		return rejected(item.Method, "invalid_timeline", "sessionId and valid timeline parameters are required")
	}
	observed, err := parseTimestamp(p.Observed)
	if err != nil {
		return rejected(item.Method, "invalid_timeline", "invalid sourceObservedAt")
	}
	var span *snapshotRange
	if len(p.Range) > 0 {
		if json.Unmarshal(p.Range, &span) != nil || (span != nil && (!storableOrder(span.After) || !storableOrder(span.Through) ||
			span.After != nil && span.Through != nil && *span.After > *span.Through)) {
			return rejected(item.Method, "invalid_snapshot_range", "invalid snapshotRange bounds")
		}
	}
	raw := p.Items
	if item.Method == "timeline.itemUpsert" {
		raw = []json.RawMessage{p.Item}
		p.Complete, span = false, nil
	}
	items := make([]incomingItem, 0, len(raw))
	index := make(map[string]int, len(raw))
	for _, value := range raw {
		next := incomingItem{Revision: 1, Content: json.RawMessage("{}")}
		if json.Unmarshal(value, &next) != nil || next.ID == "" || len(next.ID) > 190 || next.SessionID != p.SessionID ||
			next.Source.Runtime == "" || next.ContentHash == "" || next.Revision < 1 || next.Revision > maxSequence {
			return rejected(item.Method, "invalid_timeline", "invalid timeline item or session binding")
		}
		if next.Order == nil || !storableOrder(next.Order) {
			return rejected(item.Method, "invalid_order_seq", errTimelineOrder.Error())
		}
		if !span.includes(*next.Order) {
			return rejected(item.Method, "invalid_snapshot_range", "timeline item is outside the snapshot range")
		}
		switch next.Type {
		case "message", "tool", "artifact", "marker", "system":
		case "turn.start", "turn.end":
			return rejected(item.Method, "unsupported_timeline_marker", "turn lifecycle markers must use dedicated session notifications")
		default:
			return rejected(item.Method, "invalid_timeline", "invalid timeline type")
		}
		switch next.Status {
		case "pending", "running", "waiting_approval", "done", "failed", "cancelled", "interrupted":
		default:
			return rejected(item.Method, "invalid_timeline", "invalid timeline status")
		}
		if i, exists := index[next.ID]; exists {
			items[i] = next
		} else {
			index[next.ID] = len(items)
			items = append(items, next)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if *items[i].Order == *items[j].Order {
			return items[i].ID < items[j].ID
		}
		return *items[i].Order < *items[j].Order
	})
	if p.ExternalID == "" && len(items) > 0 {
		// Native IDs help resolve a connector alias. An explicit session
		// binding always takes priority over item provenance.
		if p.Runtime == "" && p.RuntimeType == "" && items[0].Source.Runtime != "platform" {
			p.Runtime = items[0].Source.Runtime
		}
	}
	var row session
	var changed, wholeReset, deliveryChanged bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		row, err = resolveSession(tx, connector, p.sessionIdentity, true)
		if errors.Is(err, gorm.ErrRecordNotFound) && len(items) > 0 && p.ExternalID == "" {
			p.ExternalID = ptrText(items[0].Source.SessionID)
			row, err = resolveSession(tx, connector, p.sessionIdentity, true)
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, next := range items {
			if next.Source.Runtime != row.RuntimeType && next.Source.Runtime != "platform" {
				return errSessionBinding
			}
		}
		replace := span != nil || p.Complete
		if replace {
			if older(observed, row.TimelineObservedAt) {
				return nil
			}
			keys := make([]any, 0, len(items))
			for _, next := range items {
				keys = append(keys, []any{next.ID, *next.Order, next.ContentHash})
			}
			canonical, _ := json.Marshal([]any{"snapshot", p.Complete, span, optionalISO(observed), keys})
			fresh, err := addTimelineReceipt(tx, row.ID, digest(string(canonical)))
			if err != nil || !fresh {
				return err
			}
		}
		changed, wholeReset, err = writeTimeline(tx, &row, items, span, p.Complete, item.Method == "timeline.sync", observed, &deliveryChanged)
		if err != nil {
			return err
		}
		if deliveryChanged {
			if err := touchDeliveryRevision(tx, row.ID); err != nil {
				return err
			}
		}
		return projectAPState(tx, row, items)
	})
	switch {
	case errors.Is(err, errTimelineOrder):
		return rejected(item.Method, "invalid_order_seq", err.Error())
	case err != nil:
		return sessionIngestError(item.Method, err)
	case changed:
		s.streams.timelineChanged(row, wholeReset)
		if deliveryChanged {
			s.publishQueue(ctx, row)
		}
	}
	return nil
}

func writeTimeline(tx *gorm.DB, row *session, items []incomingItem, span *snapshotRange, complete, sync bool, observed *time.Time, deliveryChanged *bool) (bool, bool, error) {
	replace := complete || span != nil
	var highest *int32
	if err := tx.Model(&timelineItem{}).Where("session_id = ? AND deleted = FALSE", row.ID).
		Select("MAX(order_seq)").Row().Scan(&highest); err != nil {
		return false, false, err
	}
	sequence := row.Sequence
	nextSeq := func() (int64, error) {
		if sequence >= maxSequence {
			return 0, errSequence
		}
		sequence++
		return sequence, nil
	}
	keep := make(map[string]bool, len(items))
	reset := false
	now := clock()
	// A partial import may restart its local order counter. Append new
	// items in source order while preserving positions of existing IDs.
	for _, next := range items {
		keep[next.ID] = true
		var previous timelineItem
		err := tx.Omit("body").Where("session_id = ? AND id = ?", row.ID, next.ID).Take(&previous).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, false, err
		}
		exists := err == nil
		order := int32(*next.Order)
		if exists && !replace {
			order = previous.OrderSeq
		}
		if !exists && sync && !replace && highest != nil && order <= *highest {
			if *highest == math.MaxInt32 {
				return false, false, errTimelineOrder
			}
			order = *highest + 1
		}
		if exists && (older(observed, previous.ObservedAt) || next.Revision < previous.SourceRevision) {
			continue
		}
		contentFingerprint := digest(next.ContentHash)
		moved := exists && !previous.Deleted && previous.OrderSeq != order
		identical := exists && previous.Fingerprint == contentFingerprint
		if exists && !previous.Deleted && identical && !moved {
			continue
		}
		if exists && previous.Deleted && !replace {
			continue
		}
		if exists && previous.Deleted && !newer(observed, previous.ObservedAt) && next.Revision <= previous.SourceRevision {
			continue
		}
		if !identical {
			key := digest("item:" + next.ID + ":" + contentFingerprint)
			fresh, err := addTimelineReceipt(tx, row.ID, key)
			if err != nil {
				return false, false, err
			}
			if !fresh && (!replace || !newer(observed, previous.ObservedAt)) {
				continue
			}
		}
		seq, err := nextSeq()
		if err != nil {
			return false, false, err
		}
		created, itemUpdated := now, now
		if parsed, err := parseTimestamp(ptrText(next.Created)); err == nil && parsed != nil {
			created = *parsed
		}
		if parsed, err := parseTimestamp(ptrText(next.Updated)); err == nil && parsed != nil {
			itemUpdated = *parsed
		}
		revision := int64(1)
		currentObservation := observed
		if exists {
			created = previous.CreatedAt
			if currentObservation == nil {
				currentObservation = previous.ObservedAt
			}
			revision = previous.Revision + 1
			if revision > maxSequence {
				return false, false, errSequence
			}
		}
		if identical && moved {
			err = tx.Model(&previous).UpdateColumns(map[string]any{"order_seq": order, "source_order_seq": int32(*next.Order), "updated_seq": seq,
				"revision": revision, "observed_at": currentObservation}).Error
		} else {
			next.SessionID = row.ID
			body, err := json.Marshal(next)
			if err != nil {
				return false, false, err
			}
			record := timelineItem{row.ID, next.ID, order, int32(*next.Order), next.Revision, revision, seq, contentFingerprint, currentObservation,
				created, itemUpdated, false, body}
			if exists {
				err = tx.Save(&record).Error
			} else {
				err = tx.Create(&record).Error
			}
			if err != nil {
				return false, false, err
			}
		}
		if err != nil {
			return false, false, err
		}
		if !identical && next.Source.ClientMessageID != nil {
			started, err := observeDelivery(tx, *row, next)
			if err != nil {
				return false, false, err
			}
			*deliveryChanged = *deliveryChanged || started
		}
		reset = reset || moved
		if highest == nil || order > *highest {
			highest = &order
		}
	}
	if replace {
		query := tx.Model(&timelineItem{}).Where("session_id = ? AND deleted = FALSE", row.ID)
		if span != nil {
			if span.After != nil {
				query = query.Where("order_seq > ?", *span.After)
			}
			if span.Through != nil {
				query = query.Where("order_seq <= ?", *span.Through)
			}
		}
		if observed != nil {
			query = query.Where("observed_at IS NULL OR observed_at <= ?", *observed)
		}
		if len(keep) > 0 {
			ids := make([]string, 0, len(keep))
			for id := range keep {
				ids = append(ids, id)
			}
			query = query.Where("id NOT IN ?", ids)
		}
		columns := map[string]any{"deleted": true}
		if observed != nil {
			columns["observed_at"] = observed
		}
		result := query.UpdateColumns(columns)
		if result.Error != nil {
			return false, false, result.Error
		}
		if result.RowsAffected > 0 {
			if _, err := nextSeq(); err != nil {
				return false, false, err
			}
			reset = true
		}
	}
	updates := map[string]any{}
	if newer(observed, row.TimelineObservedAt) {
		updates["timeline_observed_at"] = observed
	}
	if sequence != row.Sequence {
		var latest timelineItem
		err := tx.Select("order_seq", "created_at", "updated_at").Where("session_id = ? AND deleted = FALSE", row.ID).
			Order("order_seq DESC, id DESC").Take(&latest).Error
		updates["last_item_at"], updates["last_item_order_seq"] = nil, nil
		if err == nil {
			updates["last_item_at"], updates["last_item_order_seq"] = latest.CreatedAt, latest.OrderSeq
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, false, err
		}
		updates["sequence"], updates["meta_seq"], updates["updated_at"] = sequence, sequence, now
	}
	if reset {
		updates["reset_seq"] = sequence
	}
	changed := sequence != row.Sequence
	if len(updates) != 0 {
		if err := tx.Model(row).UpdateColumns(updates).Error; err != nil {
			return false, false, err
		}
	}
	return changed, reset && complete && span == nil, nil
}

func timelineBody(row timelineItem) gin.H {
	data, _ := decodeObject(row.Body)
	data["orderSeq"], data["revision"], data["updatedSeq"] = row.OrderSeq, row.Revision, row.UpdatedSeq
	data["createdAt"], data["updatedAt"] = iso(row.CreatedAt), iso(row.UpdatedAt)
	return gin.H(data)
}

func timelinePage(tx *gorm.DB, id, mode string, after, before, limit int64) ([]timelineItem, bool, error) {
	query := tx.Where("session_id = ? AND deleted = FALSE", id)
	switch mode {
	case "changes":
		query = query.Where("updated_seq > ?", after).Order("updated_seq ASC")
	case "history":
		query = query.Where("order_seq < ?", before).Order("order_seq DESC, id DESC")
	default:
		query = query.Order("order_seq DESC, id DESC")
	}
	result, err := query.Model(&timelineItem{}).Limit(int(limit) + 1).Rows()
	if err != nil {
		return nil, false, err
	}
	defer result.Close()
	rows := make([]timelineItem, 0, limit)
	more := false
	size := 0
	for result.Next() {
		var row timelineItem
		if err := tx.ScanRows(result, &row); err != nil {
			return nil, false, err
		}
		if len(rows) == int(limit) || (len(rows) > 0 && size+len(row.Body) > maxBody) {
			more = true
			break
		}
		size += len(row.Body)
		rows = append(rows, row)
	}
	if err := result.Err(); err != nil {
		return nil, false, err
	}
	if mode != "changes" {
		for l, r := 0, len(rows)-1; l < r; l, r = l+1, r-1 {
			rows[l], rows[r] = rows[r], rows[l]
		}
	}
	return rows, more, nil
}

func timelineViews(rows []timelineItem) []gin.H {
	items := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		items = append(items, timelineBody(r))
	}
	return items
}

var readSnapshot = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}

func (s *Server) sessionTimeline(c *gin.Context) {
	limit, ok := intParam(c, "limit", 100, 1, 500)
	if !ok {
		return
	}
	after, ok := intParam(c, "afterSeq", 0, 0, maxSequence)
	if !ok {
		return
	}
	before, ok := intParam(c, "beforeOrderSeq", 0, 1, math.MaxInt32+1)
	if !ok {
		return
	}
	mode := c.DefaultQuery("mode", "latest")
	if mode != "latest" && mode != "changes" && mode != "history" {
		fail(c, 422, "invalid timeline mode")
		return
	}
	if mode == "history" && before == 0 {
		fail(c, 422, "beforeOrderSeq is required for history mode")
		return
	}
	var row session
	var rows []timelineItem
	var more bool
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := ownedSessions(tx, caller(c).ID).Where("sessions.id = ?", c.Param("session")).Take(&row).Error; err != nil {
			return err
		}
		var err error
		rows, more, err = timelinePage(tx, row.ID, mode, after, before, limit)
		return err
	}, readSnapshot)
	if s.resourceResult(c, err, "session") {
		if mode == "latest" {
			s.recordSessionView(c.Request.Context(), row)
		}
		c.JSON(200, gin.H{"sessionId": row.ID, "items": timelineViews(rows), "hasMore": more, "nextSeq": row.Sequence, "serverTime": nowISO()})
	}
}
