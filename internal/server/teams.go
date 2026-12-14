package server

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type teamNode struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Connector    string   `json:"connectorId"`
	Project      string   `json:"projectId"`
	Runtime      string   `json:"runtimeId"`
	Instructions string   `json:"instructions"`
	Depends      []string `json:"depends"`
	Model        string   `json:"model,omitempty"`
	Permission   string   `json:"permission,omitempty"`
	Simulate     bool     `json:"simulate,omitempty"`
}
type teamPlan struct {
	Name     string     `json:"name"`
	Nodes    []teamNode `json:"nodes"`
	Parallel int        `json:"parallel"`
}
type teamRequest struct {
	Plan      teamPlan `json:"plan"`
	Goal      string   `json:"goal"`
	RequestID string   `json:"requestId"`
}
type teamTemplate struct {
	ID        string          `json:"id"`
	UserID    string          `json:"-"`
	Name      string          `json:"name"`
	Plan      json.RawMessage `json:"plan"`
	UpdatedAt time.Time       `json:"updatedAt"`
}
type teamRun struct {
	Version     string          `json:"version,omitempty" gorm:"-"`
	ID          string          `json:"id"`
	UserID      string          `json:"-"`
	RequestID   string          `json:"requestId"`
	Fingerprint string          `json:"-"`
	Goal        string          `json:"goal"`
	Plan        json.RawMessage `json:"plan"`
	Status      string          `json:"status"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
	Steps       []teamStep      `json:"steps" gorm:"foreignKey:RunID"`
}
type teamStep struct {
	RunID     string    `json:"-" gorm:"primaryKey"`
	NodeID    string    `json:"nodeId" gorm:"primaryKey"`
	SessionID *string   `json:"sessionId"`
	Status    string    `json:"status"`
	Detail    string    `json:"detail"`
	Output    string    `json:"output"`
	Outcome   string    `json:"-"`
	EndSeq    int64     `json:"-"`
	TurnID    string    `json:"-"`
	UpdatedAt time.Time `json:"updatedAt"`
}

var nodeID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,48}$`)

func normalizeTeam(plan *teamPlan) {
	for i := range plan.Nodes {
		if plan.Nodes[i].Depends == nil {
			plan.Nodes[i].Depends = []string{}
		}
	}
}

func validatePlan(plan teamPlan) error {
	invalid := func(reason string) error { return problem(422, "invalid_plan", reason) }
	if _, ok := runtimeName(plan.Name); !ok || len(plan.Nodes) < 1 || len(plan.Nodes) > 16 || plan.Parallel < 1 || plan.Parallel > 6 {
		return invalid("请填写方案名，添加 1–16 个节点，并设置 1–6 个并行任务")
	}
	_, err := teamOrder(plan.Nodes)
	return err
}
func teamOrder(input []teamNode) ([]teamNode, error) {
	nodes := map[string]teamNode{}
	for _, n := range input {
		if _, ok := runtimeName(n.Name); !ok || !nodeID.MatchString(n.ID) || nodes[n.ID].ID != "" || n.Connector == "" || n.Project == "" || n.Runtime == "" || len(n.Instructions) > 12000 || len(n.Model) > 1024 || len(n.Permission) > 256 || len(n.Depends) >= len(input) {
			return nil, problem(422, "invalid_plan", "节点标识重复、信息不完整或超出长度限制")
		}
		nodes[n.ID] = n
	}
	// The editor can reorder nodes. Validate the graph independently of display order.
	order := make([]teamNode, 0, len(input))
	seen := map[string]bool{}
	var visit func(string) bool
	visit = func(id string) bool {
		if ok, visited := seen[id]; visited {
			return ok
		}
		n, ok := nodes[id]
		if !ok {
			return false
		}
		seen[id] = false
		deps := map[string]bool{}
		for _, prev := range n.Depends {
			if deps[prev] || !visit(prev) {
				return false
			}
			deps[prev] = true
		}
		order = append(order, n)
		seen[id] = true
		return true
	}
	for _, n := range input {
		if !visit(n.ID) {
			return nil, problem(422, "invalid_plan", "依赖不存在、重复或形成循环")
		}
	}
	return order, nil
}

func checkTargets(db *gorm.DB, owner string, plan teamPlan) error {
	if err := validatePlan(plan); err != nil {
		return err
	}
	// Keep connector, project and runtime paired even when IDs repeat on other devices.
	keys := make([][]any, 0, len(plan.Nodes))
	for _, n := range plan.Nodes {
		keys = append(keys, []any{n.Connector, n.Project, n.Runtime})
	}
	var targets []struct{ ConnectorID, ProjectID, RuntimeID, RuntimeType string }
	err := ownedProjects(db, owner).Select("projects.connector_id,projects.id AS project_id,r.runtime_id,r.runtime_type").
		Joins("JOIN runtime_instances r ON r.connector_id=projects.connector_id AND r.active=TRUE").
		Where("(projects.connector_id,projects.id,r.runtime_id) IN ?", keys).Scan(&targets).Error
	if err != nil {
		return err
	}
	types := make(map[[3]string]string, len(targets))
	for _, r := range targets {
		types[[3]string{r.ConnectorID, r.ProjectID, r.RuntimeID}] = r.RuntimeType
	}
	for _, n := range plan.Nodes {
		t, ok := types[[3]string{n.Connector, n.Project, n.Runtime}]
		if !ok {
			return gorm.ErrRecordNotFound
		}
		if n.Permission != "" && t != "codex" {
			return problem(422, "invalid_permission", "当前实例不支持团队权限设置")
		}
		if n.Simulate && !strings.HasPrefix(t, "ap-") {
			return problem(422, "invalid_simulation", "仅 Agent Platform 支持模拟")
		}
	}
	return nil
}

func (s *Server) registerTeams(api *gin.RouterGroup) {
	g := api.Group("/teams", s.requireUser)
	g.GET("/inventory", func(c *gin.Context) {
		inv, err := s.teamInventory(c.Request.Context(), caller(c).ID, nil)
		if err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, inv)
	})
	g.GET("/templates", func(c *gin.Context) {
		var rows []teamTemplate
		if err := s.db.WithContext(c.Request.Context()).Where("user_id = ?", caller(c).ID).Order("updated_at DESC").Find(&rows).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, rows)
	})
	g.POST("/templates", func(c *gin.Context) {
		var plan teamPlan
		if !jsonBody(c, &plan) {
			return
		}
		db, owner := s.db.WithContext(c.Request.Context()), caller(c).ID
		if err := checkTargets(db, owner, plan); err != nil {
			s.operationError(c, err, "team target")
			return
		}
		normalizeTeam(&plan)
		data, _ := json.Marshal(plan)
		row := teamTemplate{randomToken("tpl_", 15), owner, plan.Name, data, clock()}
		if err := db.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"plan", "updated_at"})}).Create(&row).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, gin.H{"saved": true})
	})
	g.DELETE("/templates/:template", func(c *gin.Context) {
		if err := s.db.WithContext(c.Request.Context()).Where("id = ? AND user_id = ?", c.Param("template"), caller(c).ID).Delete(&teamTemplate{}).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, gin.H{"deleted": true})
	})
	g.POST("/runs", throttle(4, 10), func(c *gin.Context) {
		var req teamRequest
		if !jsonBody(c, &req) {
			return
		}
		run, err := s.submitTeam(c.Request.Context(), caller(c).ID, req)
		if err != nil {
			s.operationError(c, err, "team target")
			return
		}
		c.JSON(202, run)
	})
	g.GET("/runs", func(c *gin.Context) {
		var rows []teamRun
		q := s.db.WithContext(c.Request.Context()).Where("user_id = ?", caller(c).ID).Order("created_at DESC").Limit(50)
		if c.Query("summary") == "1" {
			q = q.Select("id,created_at,status,LEFT(goal,64) AS goal,JSON_OBJECT('name',plan->>'$.name') AS plan")
		}
		if err := q.Find(&rows).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, rows)
	})
	g.GET("/runs/:run", s.serveTeam)
	g.POST("/runs/:run/stop", func(c *gin.Context) {
		row, err := s.stopTeam(c.Request.Context(), caller(c).ID, c.Param("run"))
		if s.resourceResult(c, err, "team run") {
			c.JSON(202, row)
		}
	})
	s.registerTools(api, g)
}

func (s *Server) teamInventory(ctx context.Context, owner string, allowed []string) (gin.H, error) {
	db := s.db.WithContext(ctx)
	var devices []device
	q := db.Select("id,name").Where("user_id = ? AND deleted_at IS NULL", owner)
	if allowed != nil {
		q = q.Where("id IN ?", allowed)
	}
	if err := q.Order("name, id").Find(&devices).Error; err != nil {
		return nil, err
	}
	ids := []string{}
	dlist, agents, projects := []gin.H{}, []gin.H{}, []gin.H{}
	for _, d := range devices {
		ids = append(ids, d.ID)
		dlist = append(dlist, gin.H{"id": d.ID, "name": d.Name, "online": s.hub.Online(d.ID)})
	}
	var rs []runtimeInstance
	var ps []project
	if err := db.Select("runtime_id,connector_id,name,runtime_type,status").Where("connector_id IN ? AND active = ?", ids, true).Order("name,runtime_id").Find(&rs).Error; err != nil {
		return nil, err
	}
	if err := ownedProjects(db, owner).Select("id,connector_id,name,workspace_path").Where("connector_id IN ?", ids).Order("name,id").Find(&ps).Error; err != nil {
		return nil, err
	}
	for _, r := range rs {
		agents = append(agents, gin.H{"id": r.RuntimeID, "connectorId": r.ConnectorID, "type": r.RuntimeType, "name": r.Name, "status": r.Status})
	}
	for _, p := range ps {
		projects = append(projects, gin.H{"id": p.ID, "connectorId": p.ConnectorID, "name": p.Name, "cwd": p.WorkspacePath})
	}
	return gin.H{"devices": dlist, "agents": agents, "projects": projects}, nil
}

func (s *Server) submitTeam(ctx context.Context, owner string, req teamRequest) (teamRun, error) {
	var row teamRun
	if !operationID(req.RequestID) || strings.TrimSpace(req.Goal) == "" || len(req.Goal) > 24000 {
		return row, problem(422, "invalid_goal", "请输入任务目标和请求标识")
	}
	db := s.db.WithContext(ctx)
	normalizeTeam(&req.Plan)
	fp := encodedFingerprint(req)
	load := func() (teamRun, error) {
		var saved teamRun
		err := db.Preload("Steps").Take(&saved, "user_id = ? AND request_id = ?", owner, req.RequestID).Error
		if err == nil && saved.Fingerprint != fp {
			return teamRun{}, problem(409, "operation_conflict", "请求已用于其他任务")
		}
		return saved, err
	}
	if saved, err := load(); !errors.Is(err, gorm.ErrRecordNotFound) {
		return saved, err
	}
	if err := checkTargets(db, owner, req.Plan); err != nil {
		return row, err
	}
	data, _ := json.Marshal(req.Plan)
	row = teamRun{ID: randomToken("team_", 16), RequestID: req.RequestID, Fingerprint: fp, UserID: owner, Plan: data, Goal: req.Goal, Status: "running"}
	for _, n := range req.Plan.Nodes {
		row.Steps = append(row.Steps, teamStep{NodeID: n.ID, Status: "pending"})
	}
	err := db.Create(&row).Error
	if duplicate(err) {
		return load()
	}
	if err == nil {
		s.wakeTeam(row.ID)
	}
	return row, err
}

func (s *Server) serveTeam(c *gin.Context) {
	ctx, id, after := c.Request.Context(), c.Param("run"), c.Query("after")
	var wake <-chan struct{}
	if after != "" {
		// Subscribe before reading so a commit during the read cannot be lost.
		sub, release := s.streams.subscribe("team:" + id)
		defer release()
		if sub != nil {
			wake = sub.wake
		}
	}
	for {
		row, err := s.getTeam(ctx, caller(c).ID, id)
		if !s.resourceResult(c, err, "team run") {
			return
		}
		if row.Status == "running" || row.Status == "stopping" {
			// Outputs are immutable once completed. Avoid hashing up to 16 full transcripts.
			state := make([][3]string, len(row.Steps))
			for i, st := range row.Steps {
				state[i] = [3]string{st.NodeID, st.Status, st.Detail}
			}
			row.Version = encodedFingerprint([]any{row.Status, state})
		}
		if after == "" || after != row.Version {
			c.JSON(200, row)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-s.streams.done:
			return
		case <-wake:
			after = "" // One more read, even for a concurrent stale signal.
		case <-time.After(4 * time.Second):
			c.Status(204)
			return
		}
	}
}

func (s *Server) getTeam(ctx context.Context, owner, id string) (teamRun, error) {
	var row teamRun
	db := s.db.WithContext(ctx)
	err := db.Preload("Steps", func(q *gorm.DB) *gorm.DB { return q.Order("node_id") }).Take(&row, "id = ? AND user_id = ?", id, owner).Error
	if err != nil || row.Status != "running" {
		return row, err
	}
	ids := []string{}
	for _, st := range row.Steps {
		if st.Status == "running" && st.SessionID != nil {
			ids = append(ids, *st.SessionID)
		}
	}
	if len(ids) == 0 {
		return row, nil
	}
	var sessions []session
	if err := ownedSessions(db, owner).Select("id,connector_id,runtime_type,runtime_id,sequence,created_at").Where("sessions.id IN ?", ids).Find(&sessions).Error; err != nil {
		return row, err
	}
	for _, child := range sessions {
		state := s.currentLive(child).state
		if state == nil && strings.HasPrefix(child.RuntimeType, "ap-") {
			state, err = s.durableAPState(ctx, child)
			if err != nil {
				return row, err
			}
		}
		for i := range row.Steps {
			st := &row.Steps[i]
			if ptrText(st.SessionID) != child.ID {
				continue
			}
			if !s.hub.Online(child.ConnectorID) {
				st.Detail = "设备离线，等待同步执行结果"
				continue
			}
			switch state["status"] {
			case "waiting", "waiting_approval", "blocked":
				st.Status = jsonText(state["status"])
				st.Detail = "请打开子会话处理后继续"
			case "error":
				st.Detail = "Agent 报告异常，请打开子会话检查"
			}
		}
	}
	return row, nil
}
func (s *Server) stopTeam(ctx context.Context, owner, id string) (teamRun, error) {
	res := s.db.WithContext(ctx).Model(&teamRun{}).Where("id = ? AND user_id = ? AND status = 'running'", id, owner).Update("status", "stopping")
	if res.Error != nil {
		return teamRun{}, res.Error
	}
	if res.RowsAffected > 0 {
		s.wakeTeam(id)
		s.streams.signal("team:" + id)
	}
	return s.getTeam(ctx, owner, id)
}
