package server

import (
	"context"
	"errors"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func (s *Server) wakeQueue(id string) {
	if s.workerCtx.Err() != nil {
		return
	}
	if _, busy := s.queueWorking.LoadOrStore(id, true); busy {
		return
	}
	select {
	case s.queueSlots <- struct{}{}:
		if !s.startWorker(func() {
			defer func() { <-s.queueSlots; s.queueWorking.Delete(id) }()
			ctx, cancel := context.WithTimeout(s.workerCtx, 25*time.Second)
			defer cancel()
			s.dispatchQueue(ctx, id)
		}) {
			<-s.queueSlots
			s.queueWorking.Delete(id)
		}
	default:
		s.queueWorking.Delete(id)
		s.diagnostics.dropped.WithLabelValues("queue_workers").Inc()
	}
}

func (s *Server) sweepQueues() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	after := ""
	for {
		select {
		case <-s.workerCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(s.workerCtx, 5*time.Second)
			var ids []string
			err := s.db.WithContext(ctx).Model(&queuedMessage{}).Distinct("session_id").
				Where("session_id > ? AND (status = 'queued' OR (status = 'sending' AND updated_at < ?))", after, clock().Add(-120*time.Second)).
				Order("session_id").Limit(250).Pluck("session_id", &ids).Error
			cancel()
			if err == nil {
				after = ""
				if len(ids) == 250 {
					after = ids[len(ids)-1]
				}
				for _, id := range ids {
					s.wakeQueue(id)
				}
			}
		}
	}
}

func (s *Server) dispatchQueue(ctx context.Context, id string) {
	db := s.db.WithContext(ctx)
	var row session
	if db.Take(&row, "id = ?", id).Error != nil {
		return
	}
	qs, items, err := queueRows(db, id)
	if err != nil || len(items) == 0 {
		return
	}
	if items[0].Status == "sending" {
		if items[0].UpdatedAt.Before(clock().Add(-120 * time.Second)) {
			s.finishQueuedMessage(ctx, row, items[0], (deliveryConfirmed(db, id, items[0].ClientID) || s.sentInTimeline(db, id, items[0].ClientID)), "queue_dispatch_unknown")
		}
		return
	}
	if row.ArchivedAt != nil {
		if db.Transaction(func(tx *gorm.DB) error {
			if _, err := lockSession(tx, row); err != nil {
				return err
			}
			current, _, err := queueRows(tx, id)
			if err != nil {
				return err
			}
			if err := tx.Where("session_id = ? AND status <> 'sending'", id).Delete(&queuedMessage{}).Error; err != nil {
				return err
			}
			return queueRevision(tx, current, current.Paused)
		}) == nil {
			s.publishQueue(ctx, row)
		}
		return
	}
	if qs.Paused || items[0].Status != "queued" || queuePolicy(row) != nil {
		return
	}
	peer := s.hub.OnlinePeer(row.ConnectorID)
	if peer == nil {
		return
	}
	status, err := s.freshRuntimeStatus(ctx, row, peer)
	if err != nil || status != "idle" {
		return
	}
	raw, err := s.fetchCapabilities(ctx, row, peer)
	if err != nil {
		return
	}
	allowed := false
	for _, cap := range s.effectiveCapabilities(row, raw)["capabilities"].([]map[string]any) {
		if cap["capabilityId"] == "session.send_message" && flag(cap, "supported") && flag(cap, "available") && flag(cap, "allowed") {
			allowed = true
			break
		}
	}
	if !allowed {
		return
	}
	head := items[0]
	refs, err := decodeQueueRefs(head.Attachments)
	if err != nil {
		return
	}
	input := turnInput{Content: head.Content, ClientID: head.ClientID, Attachments: refs}
	params, err := s.turnParams(ctx, row, input)
	if err != nil {
		s.finishQueuedMessage(ctx, row, head, false, "attachment_missing")
		return
	}
	var receipt operationReceipt
	didClaim := false
	claimedAt := clock()
	err = db.Transaction(func(tx *gorm.DB) error {
		if _, err := lockSession(tx, row); err != nil {
			return err
		}
		now, rows, err := queueRows(tx, id)
		if err != nil {
			return err
		}
		if now.Paused || len(rows) == 0 || rows[0].ID != head.ID || rows[0].Status != "queued" || !rows[0].UpdatedAt.Equal(head.UpdatedAt) {
			return nil
		}
		var prior bool
		receipt, prior, err = s.startTurnClaim(tx, row, input, true)
		if err != nil {
			return err
		}
		if prior {
			return problem(409, "queue_dispatch_unknown", "message already has an operation receipt")
		}
		if err := tx.Model(&head).UpdateColumns(map[string]any{"status": "sending", "updated_at": claimedAt}).Error; err != nil {
			return err
		}
		didClaim = true
		return queueRevision(tx, now, false)
	})
	if err != nil {
		var p *apiProblem
		if errors.As(err, &p) && p.Code == "queue_dispatch_unknown" {
			s.finishQueuedMessage(ctx, row, head, s.sentInTimeline(db, id, head.ClientID), "queue_dispatch_unknown")
		}
		return
	}
	if !didClaim {
		return
	}
	head.Status, head.UpdatedAt = "sending", claimedAt
	s.publishQueue(ctx, row)
	result, rpcErr := s.sessionRPC(ctx, row, peer, "session.send_message", params)
	httpStatus, body := messageResult(row.RuntimeType, input.ClientID, result, rpcErr)
	if err := s.finishTurn(ctx, row, input.ClientID, receipt, httpStatus, body); err != nil {
		httpStatus = 503
	}
	errorCode := "queue_dispatch_failed"
	if httpStatus == 503 {
		errorCode = "queue_dispatch_unknown"
	}
	s.finishQueuedMessage(ctx, row, head, httpStatus == 200, errorCode)
}

func (s *Server) finishQueuedMessage(parent context.Context, row session, msg queuedMessage, success bool, code string) {
	ctx, cancel := writeDetached(parent)
	defer cancel()
	publish := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockSession(tx, row); err != nil {
			return err
		}
		qs, items, err := queueRows(tx, row.ID)
		if err != nil {
			return err
		}
		for i, m := range items {
			if m.ID != msg.ID || m.Status != msg.Status || !m.UpdatedAt.Equal(msg.UpdatedAt) {
				continue
			}
			if !success && code == "queue_dispatch_unknown" && deliveryConfirmed(tx, row.ID, m.ClientID) {
				success = true
			}
			if success {
				if err := tx.Delete(&m).Error; err != nil {
					return err
				}
				if err := writeQueueOrder(tx, append(items[:i], items[i+1:]...)); err != nil {
					return err
				}
			} else if err := tx.Model(&m).UpdateColumns(map[string]any{"status": "failed", "error_code": code, "updated_at": clock()}).Error; err != nil {
				return err
			}
			publish = true
			return queueRevision(tx, qs, qs.Paused)
		}
		return nil
	})
	if err == nil && publish {
		s.publishQueue(ctx, row)
	}
}

func (s *Server) wakeDeviceQueues(ctx context.Context, id string) {
	var sessions []string
	err := s.db.WithContext(ctx).Model(&session{}).Where("connector_id = ? AND id IN (SELECT session_id FROM queued_messages)", id).Pluck("id", &sessions).Error
	if err == nil {
		for _, session := range sessions {
			s.wakeQueue(session)
		}
	}
}

func (s *Server) queueTurnEnded(tx *gorm.DB, row session, turnID, outcome string) (*int64, error) {
	var duration *int64
	var claim runClaim
	err := tx.Take(&claim, "session_id = ?", row.ID).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if err == nil {
		if saved := ptrText(claim.TurnID); saved != "" && turnID != "" && saved != turnID {
			return nil, nil
		}
		evidenced := claim.Status == "accepted" || s.sentInTimeline(tx, row.ID, claim.ClientID)
		if evidenced {
			elapsed := max(0, clock().Sub(claim.StartedAt).Milliseconds())
			duration = &elapsed
			if err := tx.Delete(&claim).Error; err != nil {
				return nil, err
			}
		}
	}
	qs, messages, err := queueRows(tx, row.ID)
	if err != nil {
		return nil, err
	}
	if outcome == "failed" && len(messages) > 0 && !qs.Paused {
		return duration, queueRevision(tx, qs, true)
	}
	return duration, nil
}

func appendQueueEvent(s *Server, tx *gorm.DB, row session, events []eventEnvelope) ([]eventEnvelope, error) {
	state, err := s.queueView(tx, row)
	if err != nil {
		return nil, err
	}
	return append(events, sessionEvent(row.ID, row.Sequence, "runtime.queue.updated", gin.H{"queue": state})), nil
}
