package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type shellTask struct {
	ID          string
	ConnectorID string
	SessionID   string
	Status      string
	Body        []byte
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

func (s *Server) shellRun(background bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		d, ok := s.getOwned(c)
		if !ok {
			return
		}
		var input struct {
			Command string `json:"command"`
			Cwd     string `json:"cwd"`
			Timeout int    `json:"timeoutMs"`
		}
		input.Timeout = 120000
		if !jsonBody(c, &input) {
			return
		}
		root := c.Query("root")
		cwd, valid := remotePath(root, input.Cwd)
		if !valid || input.Timeout < 1 || input.Timeout > 300000 || len(input.Command) > 32000 || strings.TrimSpace(input.Command) == "" {
			fail(c, 422, "invalid command, root or timeout")
			return
		}
		ctx := c.Request.Context()
		scope := "browse_" + d.ID
		params := map[string]any{"sessionId": scope, "root": root, "cwd": cwd, "command": input.Command, "timeoutMs": input.Timeout}
		if !background {
			_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(time.Duration(input.Timeout)*time.Millisecond + 8*time.Second))
			result, err := s.deviceRPC(ctx, d.ID, "shell.exec", params, time.Duration(input.Timeout)*time.Millisecond+5*time.Second)
			if err != nil {
				rpcFailure(c, err, "shell")
				return
			}
			c.JSON(200, gin.H{"ok": true, "result": result})
			return
		}
		now := clock()
		body, _ := json.Marshal(gin.H{"command": input.Command, "cwd": cwd, "timeoutMs": input.Timeout})
		task := shellTask{ID: randomToken("task_", 24), ConnectorID: d.ID, SessionID: scope, Status: "pending",
			Body: body, CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute)}
		if err := s.db.WithContext(ctx).Create(&task).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		params["taskId"] = task.ID
		_, err := s.deviceRPC(ctx, d.ID, "shell.task.start", params, 10*time.Second)
		if err != nil {
			if ctx.Err() == nil {
				c.JSON(200, task.view())
			}
			return
		}
		if err := s.db.WithContext(ctx).Model(&task).Where("status = 'pending'").UpdateColumn("status", "running").Error; err != nil {
			s.databaseError(c, err)
			return
		}
		if err := s.db.WithContext(ctx).Take(&task, "id = ?", task.ID).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, task.view())
	}
}

func (t shellTask) view() gin.H {
	var out gin.H
	_ = json.Unmarshal(t.Body, &out)
	if out == nil {
		out = gin.H{}
	}
	for _, field := range []string{"result", "error"} {
		if _, exists := out[field]; !exists {
			out[field] = nil
		}
	}
	out["taskId"], out["sessionId"], out["connectorId"], out["status"] = t.ID, t.SessionID, t.ConnectorID, t.Status
	out["createdAt"], out["serverTime"] = iso(t.CreatedAt), nowISO()
	return out
}

func (s *Server) completeShell(ctx context.Context, connector string, item notification) *rejection {
	data, err := decodeObject(item.Params)
	if err != nil || jsonText(data["sessionId"]) != "browse_"+connector || !operationID(jsonText(data["taskId"])) {
		return rejected(item.Method, "invalid_shell_task", "invalid task notification")
	}
	state := jsonText(data["status"])
	if item.Method == "shell.task.started" {
		if state != "running" {
			return rejected(item.Method, "invalid_shell_task", "invalid task status")
		}
		err := s.db.WithContext(ctx).Model(&shellTask{}).
			Where("id = ? AND connector_id = ? AND session_id = ? AND status = 'pending' AND expires_at > ?",
				data["taskId"], connector, data["sessionId"], clock()).UpdateColumn("status", "running").Error
		if err != nil {
			return rejected(item.Method, "shell_task_write_failed", "could not record task start")
		}
		return nil
	}
	if state != "completed" && state != "failed" && state != "cancelled" {
		return rejected(item.Method, "invalid_shell_task", "invalid task status")
	}
	body, _ := json.Marshal(gin.H{"result": data["result"], "error": data["error"], "completedAt": nowISO()})
	err = s.db.WithContext(ctx).Model(&shellTask{}).
		Where("id = ? AND connector_id = ? AND session_id = ? AND status IN ('pending','running') AND expires_at > ?", data["taskId"], connector, data["sessionId"], clock()).
		UpdateColumns(map[string]any{"status": state, "body": gorm.Expr("JSON_MERGE_PATCH(body, CAST(? AS JSON))", string(body))}).Error
	if err != nil {
		return rejected(item.Method, "shell_task_write_failed", "could not record task outcome")
	}
	return nil
}

func (s *Server) shellWait(c *gin.Context) {
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	millis, ok := intParam(c, "timeoutMs", 120000, 1, 300000)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(time.Duration(millis)*time.Millisecond + 3*time.Second))
	id := c.Param("task")
	wait, cancel := context.WithTimeout(ctx, time.Duration(millis)*time.Millisecond)
	defer cancel()
	tick := time.NewTicker(125 * time.Millisecond)
	defer tick.Stop()
	for {
		var task shellTask
		err := s.db.WithContext(ctx).Take(&task, "id = ? AND connector_id = ? AND expires_at > ?", id, d.ID, clock()).Error
		if !s.resourceResult(c, err, "shell task") {
			return
		}
		if task.Status != "running" && task.Status != "pending" {
			c.JSON(200, task.view())
			return
		}
		select {
		case <-tick.C:
		case <-wait.Done():
			if ctx.Err() == nil {
				fail(c, 408, "shell task wait timed out")
			}
			return
		}
	}
}

func (s *Server) shellCancel(c *gin.Context) {
	d, ok := s.getOwned(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	var task shellTask
	err := s.db.WithContext(ctx).Take(&task, "id = ? AND connector_id = ? AND expires_at > ?", c.Param("task"), d.ID, clock()).Error
	if !s.resourceResult(c, err, "shell task") {
		return
	}
	if task.Status == "running" || task.Status == "pending" {
		_, err := s.deviceRPC(ctx, d.ID, "shell.task.cancel", map[string]any{"taskId": task.ID, "sessionId": task.SessionID}, 5*time.Second)
		if err != nil {
			rpcFailure(c, err, "shell_cancel")
			return
		}
	}
	c.JSON(200, task.view())
}
