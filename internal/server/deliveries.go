package server

import (
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Created under the same session lock as the idempotency receipt. The editable
// server queue remains authoritative until dispatch starts.
type messageDelivery struct {
	SessionID     string    `gorm:"primaryKey" json:"-"`
	ClientID      string    `gorm:"primaryKey" json:"clientMessageId"`
	Status        string    `json:"status"`
	Preview       string    `json:"preview"`
	NativeQueueID *string   `json:"nativeQueueId,omitempty"`
	TurnID        *string   `json:"turnId,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

func beginDelivery(tx *gorm.DB, row session, input turnInput) error {
	if row.RuntimeType != "codex" {
		return nil
	}
	preview := []rune(strings.TrimSpace(input.Content))
	if len(preview) > 96 {
		preview = append(preview[:95], '…')
	}
	now := clock()
	return tx.Create(&messageDelivery{SessionID: row.ID, ClientID: input.ClientID, Status: "sending", Preview: string(preview), CreatedAt: now, UpdatedAt: now}).Error
}

func deliveryResult(code int, result map[string]any) string {
	switch {
	case code == 503:
		return "unknown"
	case code != 200:
		return "failed"
	case jsonText(result["nativeQueueId"]) != "":
		return "native_queued"
	case jsonText(result["turnId"]) != "":
		return "started"
	default:
		return "accepted"
	}
}

// A timeline upsert can race the response. Once started, no late acknowledgement
// or timeout is allowed to move it back to pending.
func finishDelivery(tx *gorm.DB, row session, id string, code int, body gin.H) error {
	if row.RuntimeType != "codex" {
		return nil
	}
	result := objectValue(body["result"])
	change := map[string]any{"updated_at": clock(), "status": gorm.Expr("IF(status = 'started', status, ?)", deliveryResult(code, result))}
	if q := jsonText(result["nativeQueueId"]); q != "" && len(q) <= 190 {
		change["native_queue_id"] = q
	}
	if t := jsonText(result["turnId"]); t != "" && len(t) <= 190 {
		change["turn_id"] = gorm.Expr("COALESCE(turn_id, ?)", t)
	}
	if err := tx.Model(&messageDelivery{}).Where("session_id=? AND client_id=?", row.ID, id).UpdateColumns(change).Error; err != nil {
		return err
	}
	return touchDeliveryRevision(tx, row.ID)
}

func touchDeliveryRevision(tx *gorm.DB, id string) error {
	qs := queueState{SessionID: id}
	if err := tx.Where("session_id=?", id).Find(&qs).Error; err != nil {
		return err
	}
	return queueRevision(tx, qs, qs.Paused)
}

func observeDelivery(tx *gorm.DB, row session, next incomingItem) (bool, error) {
	id, turn := ptrText(next.Source.ClientMessageID), ptrText(next.TurnID)
	if row.RuntimeType != "codex" || next.Source.Runtime != "codex" || next.Type != "message" || ptrText(next.Role) != "user" || id == "" || turn == "" || len(turn) > 190 || next.Status == "pending" {
		return false, nil
	}
	result := tx.Model(&messageDelivery{}).Where("session_id=? AND client_id=? AND status IN ?", row.ID, id, []string{"sending", "native_queued", "accepted", "unknown"}).UpdateColumns(map[string]any{"status": "started", "turn_id": turn, "updated_at": clock()})
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	// An uncertain worker can leave a failed head behind. A matching native
	// user message resolves that uncertainty without issuing another write.
	drop := tx.Where("session_id=? AND client_id=? AND status='failed' AND error_code='queue_dispatch_unknown'", row.ID, id).Delete(&queuedMessage{})
	return true, drop.Error
}

// Waiting entries take precedence over recent acknowledgements. Long-running
// native queues remain visible even when the history page has been replaced.
func includeDeliveries(db *gorm.DB, row session, view gin.H) error {
	if row.RuntimeType != "codex" {
		return nil
	}
	var entries []messageDelivery
	if err := db.Where("session_id=? AND (status IN ? OR updated_at>=?)", row.ID, []string{"native_queued", "unknown", "sending", "accepted"}, clock().Add(-24*time.Hour)).
		Order("status IN ('started','failed'), updated_at DESC, client_id").Limit(50).Find(&entries).Error; err != nil {
		return err
	}
	for i := range entries {
		if entries[i].Status == "sending" && clock().Sub(entries[i].UpdatedAt) > 120*time.Second {
			entries[i].Status = "unknown"
		}
	}
	view["deliveries"] = entries
	return nil
}

func deliveryConfirmed(db *gorm.DB, id, clientID string) bool {
	var count int64
	return db.Model(&messageDelivery{}).Where("session_id=? AND client_id=? AND status IN ?", id, clientID, []string{"native_queued", "started", "accepted"}).Count(&count).Error == nil && count > 0
}
