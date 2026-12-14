package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/YoungsGao/agents-anywhere-go/internal/runtimes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type agentPlatformSessionState struct {
	SessionID     string `gorm:"primaryKey"`
	RunID         string
	SourceVersion int64
	Stage         string
	Reason        string
	UpdatedAt     time.Time
}

func (agentPlatformSessionState) TableName() string { return "agent_platform_session_states" }

func apRuntimeStatus(stage string) string {
	switch stage {
	case "RESEARCHING", "ARCHITECTING", "DEVELOPING", "GATING", "REVIEWING", "ACCEPTING":
		return "running"
	case "AWAITING_HUMAN":
		return "waiting_approval"
	case "DONE", "ABORTED":
		return "idle"
	default:
		return ""
	}
}

// projectAPState mirrors the latest workflow stage in the timeline transaction.
// resolveSession already holds the session row lock and checks connector ownership.
func projectAPState(tx *gorm.DB, row session, items []incomingItem) error {
	if _, ok := runtimes.APDisplayName(row.RuntimeType); !ok {
		return nil
	}
	var latest *agentPlatformSessionState
	for _, item := range items {
		kind := ptrText(item.Source.Event)
		if item.Source.Runtime != row.RuntimeType || (kind != "transition" && kind != "run_created") {
			continue
		}
		var body struct {
			Event struct {
				RunID  string `json:"run_id"`
				Kind   string `json:"kind"`
				Stage  string `json:"target"`
				Reason string `json:"reason"`
				Seq    int64  `json:"seq"`
			} `json:"agentPlatform"`
		}
		if err := json.Unmarshal(item.Content, &body); err != nil {
			return errSessionBinding
		}
		event := body.Event
		if kind == "run_created" {
			event.Stage, event.Reason = "RESEARCHING", "created"
		}
		if kind != event.Kind || event.RunID == "" || len(event.RunID) > 128 ||
			event.RunID != ptrText(item.Source.SessionID) ||
			(row.ExternalSessionID != nil && event.RunID != *row.ExternalSessionID) ||
			(latest != nil && latest.RunID != event.RunID) ||
			apRuntimeStatus(event.Stage) == "" || event.Seq < 0 || event.Seq > maxSequence ||
			len(event.Reason) > 255 {
			return errSessionBinding
		}
		if latest == nil || event.Seq > latest.SourceVersion {
			latest = &agentPlatformSessionState{row.ID, event.RunID, event.Seq, event.Stage, event.Reason, clock()}
		}
	}
	if latest == nil {
		return nil
	}
	var previous agentPlatformSessionState
	err := tx.Take(&previous, "session_id = ?", row.ID).Error
	if err == nil {
		if previous.RunID != latest.RunID {
			return errSessionBinding
		}
		if previous.SourceVersion >= latest.SourceVersion {
			return nil
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns(
		[]string{"source_version", "stage", "reason", "updated_at"},
	)}).Create(latest).Error
}

func (s *Server) durableAPState(ctx context.Context, row session) (map[string]any, error) {
	if _, ok := runtimes.APDisplayName(row.RuntimeType); !ok {
		return nil, nil
	}
	var state agentPlatformSessionState
	err := s.db.WithContext(ctx).Take(&state, "session_id = ?", row.ID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"sessionId": row.ID, "runtime": row.RuntimeType, "runtimeType": row.RuntimeType,
		"runtimeId": row.RuntimeID, "externalSessionId": state.RunID,
		"status": apRuntimeStatus(state.Stage), "statusReason": state.Stage, "updatedSeq": row.Sequence,
		"createdAt": iso(row.CreatedAt), "updatedAt": iso(state.UpdatedAt), "selections": map[string]any{},
		"metadata": map[string]any{
			"ap_state": state.Stage, "ap_version": state.SourceVersion,
			"ap_role": strings.TrimPrefix(row.RuntimeType, "ap-"), "ap_reason": state.Reason,
		},
	}, nil
}
