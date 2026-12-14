package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// sessionSSE consumes the same durable cursor and live notifications as sessionWS.
func (s *Server) sessionSSE(c *gin.Context) {
	ctx, id, owner := c.Request.Context(), c.Param("session"), caller(c).ID
	cursor := c.DefaultQuery("after", "seq:0")
	if header := c.GetHeader("Last-Event-ID"); header != "" {
		cursor = header
	}
	seq, err := parseEventCursor(cursor)
	if err != nil {
		fail(c, 422, err.Error())
		return
	}
	sub, cancel := s.streams.subscribe("session:" + id)
	defer cancel()
	if sub == nil {
		fail(c, 503, "too many session subscriptions")
		return
	}
	row, recovery, err := s.recoverSession(ctx, owner, id, seq, false)
	if !s.resourceResult(c, err, "session") {
		return
	}

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache, no-transform")
	c.Header("X-Accel-Buffering", "no")
	writer := http.NewResponseController(c.Writer)
	write := func(event eventEnvelope, resumable bool) error {
		payload, err := json.Marshal(event)
		if err != nil {
			return err
		}
		_ = writer.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if resumable {
			if _, err = fmt.Fprintf(c.Writer, "id: %s\n", event.Cursor); err != nil {
				return err
			}
		}
		_, err = fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event.Type, payload)
		return err
	}
	replay := func() error {
		if recovery.SnapshotRequired {
			event := sessionEvent(id, row.Sequence, "session.refetch_required", gin.H{"reason": "timeline_reset_or_recovery_limit"})
			return write(event, true)
		}
		for _, event := range recovery.Events {
			if err := write(event, true); err != nil {
				return err
			}
		}
		return nil
	}
	if replay() != nil || write(sessionEvent(id, row.Sequence, "session.subscribed", gin.H{"eventCursor": cursorText(row.Sequence)}), true) != nil ||
		writer.Flush() != nil {
		return
	}
	seq = row.Sequence
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.streams.done:
			return
		case <-heartbeat.C:
		case <-sub.wake:
		}
		_, live, overflow := s.streams.pending(sub)
		row, recovery, err = s.recoverSession(ctx, owner, id, seq, false)
		if err != nil || replay() != nil {
			return
		}
		seq = row.Sequence
		if overflow {
			if write(sessionEvent(id, seq, "runtime.refetch_required", gin.H{"reason": "subscriber_lag"}), false) != nil {
				return
			}
		}
		for _, event := range live {
			switch event.Type {
			case "session.meta.updated":
				event.Payload = gin.H{"session": s.presentSession(row)}
			case "runtime.capability.updated":
				event.Payload = gin.H{"capabilitySet": s.effectiveCapabilities(row, s.currentLive(row).capabilities)}
			}
			if write(sessionEvent(id, seq, event.Type, event.Payload), false) != nil {
				return
			}
		}
		_ = writer.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := fmt.Fprint(c.Writer, ": keepalive\n\n"); err != nil || writer.Flush() != nil {
			return
		}
	}
}
