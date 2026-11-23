package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type apiProblem struct {
	Status  int
	Code    string
	Message string
}

func (e *apiProblem) Error() string                        { return e.Message }
func problem(status int, code, message string) *apiProblem { return &apiProblem{status, code, message} }

func (s *Server) operationError(c *gin.Context, err error, resource string) {
	var status *apiProblem
	if errors.As(err, &status) {
		if status.Code == "" {
			fail(c, status.Status, status.Message)
		} else {
			fail(c, status.Status, gin.H{"code": status.Code, "message": status.Message})
		}
		return
	}
	s.resourceResult(c, err, resource)
}

func operationID(id string) bool {
	return id != "" && len(id) <= 160 && strings.TrimSpace(id) == id && !strings.ContainsRune(id, 0)
}

type operationReceipt struct {
	ScopeKey    string `gorm:"primaryKey"`
	OperationID string `gorm:"primaryKey"`
	Fingerprint string
	Status      string
	Reply       []byte
	CreatedAt   time.Time
}

func takeOperation(tx *gorm.DB, scope, id string, payload any) (operationReceipt, bool, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return operationReceipt{}, false, err
	}
	receipt := operationReceipt{ScopeKey: digest(scope), OperationID: id, Fingerprint: digest(string(raw)), Status: "pending", CreatedAt: clock()}
	err = tx.Create(&receipt).Error
	if !duplicate(err) {
		return receipt, false, err
	}
	var prior operationReceipt
	if err := tx.Where("scope_key = ? AND operation_id = ?", receipt.ScopeKey, id).Take(&prior).Error; err != nil {
		return receipt, false, err
	}
	if prior.Fingerprint != receipt.Fingerprint {
		return prior, true, problem(409, "operation_conflict", "operationId is already bound to a different request")
	}
	return prior, true, nil
}

type operationReply struct {
	HTTP int `json:"http"`
	Body any `json:"body"`
}

func saveOperation(db *gorm.DB, receipt *operationReceipt, code int, body any) error {
	raw, err := json.Marshal(operationReply{code, body})
	if err != nil {
		return err
	}
	return db.Model(receipt).UpdateColumns(map[string]any{"status": "complete", "reply": raw}).Error
}

func sendOperationReply(c *gin.Context, receipt operationReceipt) {
	var response struct {
		HTTP int
		Body json.RawMessage
	}
	if receipt.Status == "complete" && json.Unmarshal(receipt.Reply, &response) == nil && response.HTTP >= 200 && response.HTTP <= 599 {
		c.Data(response.HTTP, "application/json; charset=utf-8", response.Body)
		return
	}
	fail(c, 409, gin.H{"code": "outcome_unknown", "message": "Check current state before retrying this operation.", "queryBeforeRetry": true})
}

func writeDetached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}
