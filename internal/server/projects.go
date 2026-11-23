package server

import (
	"errors"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errProjectName = errors.New("project name is already in use on this connector")

type project struct {
	ID              string
	UserID          string
	ConnectorID     string
	Name            string
	WorkspacePath   string
	PathHash        string
	ManuallyCreated bool
	PinnedAt        *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type projectCount struct {
	ProjectID      string
	Active         int
	Archived       int
	LastActivityAt *time.Time
}

func ownedProjects(db *gorm.DB, owner string) *gorm.DB {
	return db.Model(&project{}).Where("projects.user_id = ? AND EXISTS (SELECT 1 FROM devices WHERE devices.id = projects.connector_id AND devices.deleted_at IS NULL)", owner)
}

func (s *Server) loadProject(c *gin.Context) (project, bool) {
	var p project
	err := ownedProjects(s.db.WithContext(c.Request.Context()), caller(c).ID).Where("projects.id = ?", c.Param("project")).Take(&p).Error
	return p, s.resourceResult(c, err, "project")
}

func workspaceIdentity(value string) (string, string, bool) {
	value = strings.TrimSpace(value)
	if len(value) > 4096 || strings.ContainsRune(value, 0) {
		return "", "", false
	}
	windows := len(value) >= 3 && value[1] == ':' && (value[2] == '/' || value[2] == '\\') ||
		strings.HasPrefix(value, `\\`) || strings.HasPrefix(value, "//")
	if windows {
		converted := strings.ReplaceAll(value, `\`, "/")
		normalized := path.Clean(converted)
		if len(normalized) == 2 && normalized[1] == ':' {
			normalized += "/"
		}
		if strings.HasPrefix(converted, "//") {
			normalized = "/" + normalized
		}
		return value, digest(strings.ToLower(normalized)), true
	}
	if !strings.HasPrefix(value, "/") {
		return "", "", false
	}
	return value, digest(path.Clean(value)), true
}

func projectNameOK(value string) bool { return value != "" && utf8.RuneCountInString(value) <= 255 }

func ensureProject(tx *gorm.DB, owner, connector, workspace, hash, name string, manual bool) (project, error) {
	var p project
	query := func() *gorm.DB {
		return tx.Where("user_id = ? AND connector_id = ? AND path_hash = ?", owner, connector, hash)
	}
	err := query().Take(&p).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return p, err
	}
	if err == nil && !manual {
		return p, nil
	}
	if manual {
		var count int64
		err := tx.Model(&project{}).Where("user_id = ? AND connector_id = ? AND LOWER(name) = LOWER(?) AND path_hash <> ?",
			owner, connector, name, hash).Count(&count).Error
		if err != nil {
			return p, err
		}
		if count > 0 {
			return p, errProjectName
		}
	}
	if p.ID != "" {
		err := tx.Model(&p).UpdateColumns(map[string]any{"name": name, "manually_created": true, "updated_at": clock()}).Error
		return p, err
	}
	if !manual {
		var names []string
		if err := tx.Model(&project{}).Where("user_id = ? AND connector_id = ?", owner, connector).Pluck("name", &names).Error; err != nil {
			return p, err
		}
		taken := make(map[string]bool, len(names))
		for _, existing := range names {
			taken[strings.ToLower(existing)] = true
		}
		base := []rune(name)
		for sequence := 1; taken[strings.ToLower(name)]; sequence++ {
			ending := " (" + strconv.Itoa(sequence) + ")"
			name = string(base[:min(len(base), 255-len(ending))]) + ending
		}
	}
	now := clock()
	p = project{ID: randomToken("proj_", 12), UserID: owner, ConnectorID: connector, Name: name, WorkspacePath: workspace,
		PathHash: hash, ManuallyCreated: manual, CreatedAt: now, UpdatedAt: now}
	err = tx.Create(&p).Error
	if duplicate(err) {
		err = query().Clauses(clause.Locking{Strength: "UPDATE"}).Take(&p).Error
	}
	return p, err
}

func projectBody(p project, count projectCount) gin.H {
	return gin.H{"id": p.ID, "userId": p.UserID, "connectorId": p.ConnectorID, "name": p.Name, "workspacePath": p.WorkspacePath,
		"manuallyCreated": p.ManuallyCreated, "pinned": p.PinnedAt != nil, "pinnedAt": optionalISO(p.PinnedAt),
		"activeSessionCount": count.Active, "sidebarSessionCounts": gin.H{"active": count.Active, "archived": count.Archived},
		"lastActivityAt": optionalISO(count.LastActivityAt), "createdAt": iso(p.CreatedAt), "updatedAt": iso(p.UpdatedAt)}
}

func projectViews(db *gorm.DB, owner string, rows []project) ([]gin.H, error) {
	var totals []projectCount
	err := ownedSessions(db, owner).Where("project_id IS NOT NULL").
		Select("project_id, SUM(archived_at IS NULL) AS active, SUM(archived_at IS NOT NULL) AS archived, MAX(" + sessionSortTime + ") AS last_activity_at").
		Group("project_id").Scan(&totals).Error
	if err != nil {
		return nil, err
	}
	counts := make(map[string]projectCount, len(totals))
	for _, count := range totals {
		counts[count.ProjectID] = count
	}
	sort.Slice(rows, func(i, j int) bool {
		left, right := rows[i], rows[j]
		if newer(left.PinnedAt, right.PinnedAt) {
			return true
		}
		if newer(right.PinnedAt, left.PinnedAt) {
			return false
		}
		leftAt, rightAt := counts[left.ID].LastActivityAt, counts[right.ID].LastActivityAt
		if newer(leftAt, rightAt) {
			return true
		}
		if newer(rightAt, leftAt) {
			return false
		}
		if !left.UpdatedAt.Equal(right.UpdatedAt) {
			return left.UpdatedAt.After(right.UpdatedAt)
		}
		return left.ID > right.ID
	})
	views := make([]gin.H, 0, len(rows))
	for _, p := range rows {
		views = append(views, projectBody(p, counts[p.ID]))
	}
	return views, nil
}

func projectRows(db *gorm.DB, owner string) ([]project, error) {
	var rows []project
	err := ownedProjects(db, owner).Order("pinned_at DESC, created_at DESC, id DESC").Find(&rows).Error
	return rows, err
}

func (s *Server) listProjects(c *gin.Context) {
	db, owner := s.db.WithContext(c.Request.Context()), caller(c).ID
	rows, err := projectRows(db, owner)
	if !s.resourceResult(c, err, "project") {
		return
	}
	views, err := projectViews(db, owner, rows)
	if s.resourceResult(c, err, "project") {
		c.JSON(200, gin.H{"projects": views, "serverTime": nowISO()})
	}
}

func (s *Server) createProject(c *gin.Context) {
	input := struct {
		Name        string `json:"name"`
		ConnectorID string `json:"connectorId"`
		Path        string `json:"workspacePath"`
		Manual      bool   `json:"manuallyCreated"`
	}{Manual: true}
	if !jsonBody(c, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	workspace, hash, ok := workspaceIdentity(input.Path)
	if !ok || !projectNameOK(input.Name) || input.ConnectorID == "" {
		fail(c, 422, "name, connectorId and absolute workspacePath are required")
		return
	}
	db, owner := s.db.WithContext(c.Request.Context()), caller(c).ID
	var p project
	err := db.Transaction(func(tx *gorm.DB) error {
		var d device
		if err := ownedDevice(tx, input.ConnectorID, owner).Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Take(&d).Error; err != nil {
			return err
		}
		var err error
		p, err = ensureProject(tx, owner, d.ID, workspace, hash, input.Name, input.Manual)
		return err
	})
	if errors.Is(err, errProjectName) {
		fail(c, 409, gin.H{"code": "project_name_conflict", "message": err.Error()})
		return
	}
	if !s.resourceResult(c, err, "connector") {
		return
	}
	s.streams.signal("dashboard:" + owner)
	views, err := projectViews(db, owner, []project{p})
	if s.resourceResult(c, err, "project") {
		c.JSON(200, gin.H{"project": views[0], "attachedSessions": 0, "serverTime": nowISO()})
	}
}

func (s *Server) patchProject(c *gin.Context) {
	var input struct {
		Name   *string `json:"name"`
		Pinned *bool   `json:"pinned"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if !projectNameOK(name) {
			fail(c, 422, "invalid project name")
			return
		}
		input.Name = &name
	}
	if input.Name == nil && input.Pinned == nil {
		fail(c, 422, "at least one project field is required")
		return
	}
	db, owner := s.db.WithContext(c.Request.Context()), caller(c).ID
	p, ok := s.loadProject(c)
	if !ok {
		return
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		var deviceRow device
		if err := ownedDevice(tx, p.ConnectorID, owner).Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Take(&deviceRow).Error; err != nil {
			return err
		}
		if err := ownedProjects(tx, owner).Where("projects.id = ?", p.ID).Clauses(clause.Locking{Strength: "UPDATE"}).Take(&p).Error; err != nil {
			return err
		}
		updates := map[string]any{"updated_at": clock()}
		if input.Name != nil {
			var count int64
			err := tx.Model(&project{}).Where("connector_id = ? AND id <> ? AND LOWER(name) = LOWER(?)", p.ConnectorID, p.ID, *input.Name).Count(&count).Error
			if err != nil {
				return err
			}
			if count > 0 {
				return errProjectName
			}
			updates["name"] = *input.Name
			updates["manually_created"] = true
		}
		if input.Pinned != nil {
			updates["pinned_at"] = nil
			if *input.Pinned {
				updates["pinned_at"] = clock()
			}
		}
		return tx.Model(&p).UpdateColumns(updates).Error
	})
	if errors.Is(err, errProjectName) {
		fail(c, 409, gin.H{"code": "project_name_conflict", "message": err.Error()})
		return
	}
	if !s.resourceResult(c, err, "project") {
		return
	}
	s.streams.signal("dashboard:" + owner)
	views, err := projectViews(db, owner, []project{p})
	if s.resourceResult(c, err, "project") {
		c.JSON(200, gin.H{"project": views[0], "serverTime": nowISO()})
	}
}

func (s *Server) deleteProject(c *gin.Context) {
	p, ok := s.loadProject(c)
	if !ok {
		return
	}
	var detached []session
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var deviceRow device
		if err := ownedDevice(tx, p.ConnectorID, p.UserID).Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).Take(&deviceRow).Error; err != nil {
			return err
		}
		err := ownedSessions(tx, p.UserID).Where("project_id = ?", p.ID).Order("sessions.id").
			Clauses(clause.Locking{Strength: "UPDATE"}).Find(&detached).Error
		if err != nil {
			return err
		}
		for i := range detached {
			if err := writeSessionMeta(tx, &detached[i], map[string]any{"project_id": nil}); err != nil {
				return err
			}
		}
		result := tx.Where("id = ? AND user_id = ?", p.ID, p.UserID).Delete(&project{})
		if result.Error == nil && result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return result.Error
	})
	if !s.resourceResult(c, err, "project") {
		return
	}
	for _, row := range detached {
		s.streams.sessionChanged(row)
	}
	s.streams.signal("dashboard:" + p.UserID)
	c.JSON(200, gin.H{"projectId": p.ID, "detachedSessions": len(detached), "serverTime": nowISO()})
}
