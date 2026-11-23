package server

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type sessionInventoryScan struct {
	ConnectorID string `gorm:"primaryKey"`
	RuntimeID   string `gorm:"primaryKey"`
	ScanToken   string
	StartedAt   time.Time
	Finished    bool
}

type inventoryEntry struct {
	state    string
	reason   *string
	observed *time.Time
}

func availabilityOK(value string) bool {
	switch value {
	case "available", "archived", "unavailable", "deleted", "missing", "unknown":
		return true
	default:
		return false
	}
}

func (s *Server) ingestInventory(ctx context.Context, connector string, item notification) *rejection {
	data, err := decodeObject(item.Params)
	runtime, instance := identityValues(jsonText(data["runtime"]), jsonText(data["runtimeType"]), jsonText(data["runtimeId"]))
	token := jsonText(data["scanToken"])
	if err != nil || !validRuntimeIdentity(runtime, instance) || len(token) < 16 || len(token) > 128 {
		return rejected(item.Method, "invalid_session_inventory_token", "scanToken and runtime identity are required")
	}
	var complete bool
	byID, byExternal := map[string]inventoryEntry{}, map[string]inventoryEntry{}
	begin := item.Method == "session.inventory.begin"
	if !begin {
		var valid bool
		complete, valid = data["complete"].(bool)
		list, present := data["sessions"].([]any)
		if !valid || !present || len(list) > 10000 {
			return rejected(item.Method, "invalid_session_inventory_sessions", "complete and a valid session list are required")
		}
		for _, value := range list {
			raw := objectValue(value)
			id, external := jsonText(raw["sessionId"]), jsonText(raw["externalSessionId"])
			entry := inventoryEntry{state: jsonText(raw["sourceState"])}
			if state := objectValue(raw["sourceState"]); state != nil {
				entry.state = jsonText(state["availability"])
				if reason := jsonText(state["reason"]); reason != "" {
					entry.reason = &reason
				}
				entry.observed, err = parseTimestamp(jsonText(state["observedAt"]))
			}
			if id == "" || len(id) > 190 || len(external) > 384 || !availabilityOK(entry.state) || err != nil ||
				entry.reason != nil && len(*entry.reason) > 255 {
				return rejected(item.Method, "invalid_session_inventory_entry", "invalid inventory session or source state")
			}
			if _, exists := byID[id]; exists {
				return rejected(item.Method, "duplicate_session_inventory_entry", "duplicate session ID")
			}
			byID[id] = entry
			if external != "" {
				if _, exists := byExternal[external]; exists {
					return rejected(item.Method, "duplicate_session_inventory_entry", "duplicate external session ID")
				}
				byExternal[external] = entry
			}
		}
	}
	changed := make([]session, 0)
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var scan sessionInventoryScan
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("connector_id = ? AND runtime_id = ?", connector, instance).Take(&scan).Error
		if begin {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return tx.Create(&sessionInventoryScan{connector, instance, token, clock(), false}).Error
			}
			if err != nil || scan.ScanToken == token {
				return err
			}
			return tx.Model(&scan).UpdateColumns(map[string]any{"scan_token": token, "started_at": clock(), "finished": false}).Error
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil || scan.ScanToken != token || scan.Finished {
			return err
		}
		var rows []session
		err = tx.Where("connector_id = ? AND runtime_type = ? AND runtime_id = ?", connector, runtime, instance).
			Order("id").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&rows).Error
		if err != nil {
			return err
		}
		now := clock()
		missingReason := "not returned by complete inventory"
		for _, row := range rows {
			if row.CreatedAt.After(scan.StartedAt) || newer(row.SourceChangedAt, &scan.StartedAt) {
				continue
			}
			entry, found := byID[row.ID]
			if !found && row.ExternalSessionID != nil {
				entry, found = byExternal[*row.ExternalSessionID]
			}
			if !found {
				if !complete {
					continue
				}
				entry = inventoryEntry{state: "missing", reason: &missingReason}
			}
			if row.SourceAvailability == entry.state && ptrText(row.SourceAvailabilityReason) == ptrText(entry.reason) &&
				ptrText(row.SourceObservationOrigin) == "inventory" {
				continue
			}
			observed := entry.observed
			if observed == nil {
				observed = &now
			}
			updates := map[string]any{"source_availability": entry.state, "source_availability_reason": entry.reason,
				"source_availability_updated_at": *observed, "source_observation_origin": "inventory", "source_changed_at": now}
			if newer(observed, row.SourceObservedAt) {
				updates["source_observed_at"] = *observed
			}
			if entry.state == "archived" && row.SourceAvailability == "available" && row.ArchivedAt == nil {
				updates["archived_at"] = *observed
			}
			if err := writeSessionMeta(tx, &row, updates); err != nil {
				return err
			}
			changed = append(changed, row)
		}
		return tx.Model(&scan).UpdateColumn("finished", true).Error
	})
	if err != nil {
		return sessionIngestError(item.Method, err)
	}
	for _, row := range changed {
		s.streams.sessionChanged(row)
	}
	return nil
}
