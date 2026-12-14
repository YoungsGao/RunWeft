package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maxSequence int64 = 9007199254740991

var (
	errSequence       = errors.New("sequence exceeds protocol limit")
	errSessionBinding = errors.New("session belongs to a different connector or runtime")
	errProjectBinding = errors.New("project does not belong to this connector")
)

type session struct {
	ID                          string
	ConnectorID                 string
	UserID                      string
	ProjectID                   *string
	RuntimeType                 string
	RuntimeID                   string
	ExternalSessionID           *string
	ExternalKey                 *string
	Title                       *string
	TitleLocked                 bool
	Cwd                         *string
	Takeover                    bool
	PinnedAt                    *time.Time
	ArchivedAt                  *time.Time
	UserArchived                bool
	SourceAvailability          string
	SourceAvailabilityReason    *string
	SourceAvailabilityUpdatedAt *time.Time
	SourceObservationOrigin     *string
	SourceObservedAt            *time.Time
	SourceChangedAt             *time.Time
	LastActivityAt              *time.Time
	LastSyncedAt                *time.Time
	LastItemAt                  *time.Time
	LastItemOrderSeq            *int32
	LastReadSeq                 int64
	LatestTurnEndSeq            int64
	Sequence                    int64
	MetaSeq                     int64
	ResetSeq                    int64
	TimelineObservedAt          *time.Time
	CreatedAt                   time.Time
	UpdatedAt                   time.Time
}

const sessionSortTime = "COALESCE(GREATEST(last_item_at, last_activity_at), last_item_at, last_activity_at, created_at)"
const sessionSortTuple = "(pinned_at IS NOT NULL, " + sessionSortTime + ", COALESCE(last_item_order_seq, -1), sequence, sessions.id)"

func (s *Server) registerSessionRoutes(api, devices *gin.RouterGroup) {
	p := api.Group("/projects", s.requireUser)
	p.GET("", s.listProjects)
	p.POST("", s.createProject)
	p.PATCH("/:project", s.patchProject)
	p.DELETE("/:project", s.deleteProject)
	p.GET("/:project/sessions", s.listSessions)
	p.POST("/:project/sessions/archive-all", s.archiveAllSessions)
	devices.POST("/:id/sessions/archive-all", s.archiveAllSessions)

	api.GET("/sessions/:session/ws", s.sessionWS)
	g := api.Group("/sessions", s.requireUser)
	g.GET("", s.listSessions)
	g.GET("/list", s.listSessionInventory)
	g.GET("/:session/meta", s.getSessionMeta)
	g.PATCH("/:session/meta", s.patchSessionMeta)
	g.POST("/archive", s.bulkSessionChange("archive"))
	g.POST("/unarchive", s.bulkSessionChange("unarchive"))
	g.POST("/read", s.bulkSessionChange("read"))
	g.POST("/:session/takeover", s.sessionTakeover(true))
	g.DELETE("/:session/takeover", s.sessionTakeover(false))
	g.GET("/:session/timeline", s.sessionTimeline)
	g.GET("/:session/snapshot", s.sessionSnapshot)
	g.GET("/:session/events", s.sessionEvents)
	g.POST("/:session/sync", s.syncSession)
	g.GET("/:session/runtime/state", s.sessionState)
	g.GET("/:session/runtime/capabilities", s.sessionCapabilities)
	g.GET("/:session/runtime/notices", s.sessionNotices)
	g.POST("/:session/runtime/notices/:notice/respond", s.respondNotice)
	g.PATCH("/:session/runtime/selections", s.sessionSelections)
	g.GET("/:session/runtime/catalogs/model", s.sessionCatalog("runtime.modelCatalog", "catalog"))
	g.GET("/:session/runtime/catalogs/permission", s.sessionCatalog("runtime.permissionCatalog", "catalog"))
	g.POST("/:session/runtime/commands", s.executeSessionCommand)
	g.GET("/:session/runtime/commands", s.sessionCatalog("session.commands", "commands"))
	s.registerQueueRoutes(g)
	s.registerPlanRoutes(g)
}

func ownedSessions(db *gorm.DB, owner string) *gorm.DB {
	return db.Model(&session{}).Where("sessions.user_id = ? AND EXISTS (SELECT 1 FROM devices WHERE devices.id = sessions.connector_id AND devices.deleted_at IS NULL)", owner)
}

func (s *Server) loadSession(c *gin.Context) (session, bool) {
	var row session
	err := ownedSessions(s.db.WithContext(c.Request.Context()), caller(c).ID).Where("sessions.id = ?", c.Param("session")).Take(&row).Error
	return row, s.resourceResult(c, err, "session")
}

func (s *Server) resourceResult(c *gin.Context, err error, resource string) bool {
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, 404, resource+" not found")
	case err != nil:
		s.databaseError(c, err)
	default:
		return true
	}
	return false
}

func (r session) sortTime() time.Time {
	if newer(r.LastItemAt, r.LastActivityAt) {
		return *r.LastItemAt
	}
	if r.LastActivityAt != nil {
		return *r.LastActivityAt
	}
	return r.CreatedAt
}

func (s *Server) presentSession(r session) gin.H {
	status, connection := "idle", "offline"
	if s.hub.Online(r.ConnectorID) {
		connection = "online"
		if live := s.currentLive(r); live.state != nil {
			if actual := jsonText(live.state["status"]); actual != "" {
				status = actual
			}
		}
	}
	sourceArchive := r.SourceAvailability == "archived"
	var archiveSource any
	switch {
	case sourceArchive && r.UserArchived:
		archiveSource = "both"
	case r.UserArchived:
		archiveSource = "user"
	case r.ArchivedAt != nil:
		archiveSource = "runtime"
	}
	return gin.H{
		"id": r.ID, "connectorId": r.ConnectorID, "connectorStatus": connection, "projectId": r.ProjectID,
		"runtime": r.RuntimeType, "runtimeType": r.RuntimeType, "runtimeId": r.RuntimeID, "runtimeName": nil, "runtimeTypeDisplayName": nil,
		"externalSessionId": r.ExternalSessionID, "title": r.Title, "cwd": r.Cwd, "status": status, "takeover": r.Takeover,
		"pinned": r.PinnedAt != nil, "pinnedAt": optionalISO(r.PinnedAt), "archived": r.ArchivedAt != nil,
		"archivedAt": optionalISO(r.ArchivedAt), "userArchived": r.UserArchived, "archiveSource": archiveSource,
		"sourceAvailability": r.SourceAvailability, "sourceAvailabilityReason": r.SourceAvailabilityReason,
		"sourceAvailabilityUpdatedAt": optionalISO(r.SourceAvailabilityUpdatedAt), "sourceObservationOrigin": r.SourceObservationOrigin,
		"sourceObservedAt": optionalISO(r.SourceObservedAt), "lastActivityAt": optionalISO(r.LastActivityAt),
		"lastSyncedAt": optionalISO(r.LastSyncedAt), "lastItemAt": optionalISO(r.LastItemAt), "lastItemOrderSeq": r.LastItemOrderSeq,
		"sortAt": iso(r.sortTime()), "unread": r.LatestTurnEndSeq > r.LastReadSeq, "lastReadSeq": r.LastReadSeq,
		"latestTurnEndSeq": r.LatestTurnEndSeq, "updatedSeq": r.MetaSeq,
	}
}

func sessionSort(db *gorm.DB) *gorm.DB {
	return db.Order("pinned_at IS NOT NULL DESC, " + sessionSortTime + " DESC, COALESCE(last_item_order_seq, -1) DESC, sequence DESC, sessions.id DESC")
}

type sessionListCursor struct {
	Version int    `json:"v"`
	Pinned  *int   `json:"p"`
	Time    string `json:"s"`
	Order   *int64 `json:"o"`
	Seq     *int64 `json:"u"`
	ID      string `json:"i"`
}

func encodeSessionCursor(row session) string {
	pinned, order := 0, int64(-1)
	if row.PinnedAt != nil {
		pinned = 1
	}
	if row.LastItemOrderSeq != nil {
		order = int64(*row.LastItemOrderSeq)
	}
	raw, _ := json.Marshal(sessionListCursor{1, &pinned, iso(row.sortTime()), &order, &row.Sequence, row.ID})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func intParam(c *gin.Context, name string, fallback, min, max int64) (int64, bool) {
	value, supplied := c.GetQuery(name)
	if !supplied {
		return fallback, true
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number < min || number > max {
		fail(c, 422, "invalid "+name)
		return 0, false
	}
	return number, true
}

func queryBool(c *gin.Context, key string) (bool, bool) {
	if value, set := c.GetQuery(key); set {
		switch strings.ToLower(value) {
		case "true", "1", "on", "yes":
			return true, true
		case "false", "0", "off", "no":
			return false, true
		default:
			fail(c, 422, "invalid "+key)
			return false, false
		}
	}
	return false, true
}

func (s *Server) sessionViews(rows []session) []gin.H {
	views := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		views = append(views, s.presentSession(row))
	}
	return views
}

func (s *Server) listSessions(c *gin.Context) {
	limit, ok := intParam(c, "limit", 100, 1, 100)
	if !ok {
		return
	}
	archived, ok := queryBool(c, "archived")
	if !ok {
		return
	}
	owner := caller(c).ID
	db := s.db.WithContext(c.Request.Context())
	query := ownedSessions(db, owner)
	if archived {
		query = query.Where("archived_at IS NOT NULL")
	} else {
		query = query.Where("archived_at IS NULL")
	}
	if id := c.Param("project"); id != "" {
		if _, ok := s.loadProject(c); !ok {
			return
		}
		query = query.Where("project_id = ?", id)
	}
	if raw, present := c.GetQuery("cursor"); present {
		var cursor sessionListCursor
		decoded, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(decoded, &cursor) != nil || cursor.Version != 1 ||
			cursor.Pinned == nil || *cursor.Pinned < 0 || *cursor.Pinned > 1 ||
			cursor.Order == nil || cursor.Seq == nil || cursor.ID == "" {
			fail(c, 400, "invalid session cursor")
			return
		}
		at, err := time.Parse(time.RFC3339Nano, cursor.Time)
		if err != nil {
			fail(c, 400, "invalid session cursor")
			return
		}
		query = query.Where(sessionSortTuple+" < (?, ?, ?, ?, ?)", *cursor.Pinned, at.UTC(), *cursor.Order, *cursor.Seq, cursor.ID)
	}
	var rows []session
	if !s.resourceResult(c, sessionSort(query).Limit(int(limit)+1).Find(&rows).Error, "session") {
		return
	}
	more := len(rows) > int(limit)
	var next any
	if more {
		rows = rows[:limit]
		next = encodeSessionCursor(rows[len(rows)-1])
	}
	c.JSON(200, gin.H{"sessions": s.sessionViews(rows), "hasMore": more, "nextCursor": next, "serverTime": nowISO()})
}

func (s *Server) listSessionInventory(c *gin.Context) {
	var rows []session
	err := sessionSort(ownedSessions(s.db.WithContext(c.Request.Context()), caller(c).ID)).Find(&rows).Error
	if s.resourceResult(c, err, "session") {
		c.JSON(200, gin.H{"sessions": s.sessionViews(rows), "serverTime": nowISO()})
	}
}

func (s *Server) getSessionMeta(c *gin.Context) {
	if row, ok := s.loadSession(c); ok {
		c.JSON(200, gin.H{"session": s.presentSession(row), "serverTime": nowISO()})
	}
}

func writeSessionMeta(tx *gorm.DB, row *session, updates map[string]any) error {
	if len(updates) == 0 {
		return nil
	}
	if row.Sequence >= maxSequence {
		return errSequence
	}
	updates["sequence"], updates["meta_seq"], updates["updated_at"] = row.Sequence+1, row.Sequence+1, clock()
	return tx.Model(row).UpdateColumns(updates).Error
}

func (s *Server) mutateSession(ctx context.Context, owner, id string, change func(*gorm.DB, *session) (map[string]any, error)) (session, error) {
	var row session
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		err := ownedSessions(tx, owner).Clauses(clause.Locking{Strength: "UPDATE"}).Where("sessions.id = ?", id).Take(&row).Error
		if err != nil {
			return err
		}
		updates, err := change(tx, &row)
		if err != nil {
			return err
		}
		changed = len(updates) > 0
		return writeSessionMeta(tx, &row, updates)
	})
	if err == nil && changed {
		s.streams.sessionChanged(row)
	}
	return row, err
}

func setArchive(row *session, archived bool, updates map[string]any) {
	if archived == (row.ArchivedAt != nil) && archived == row.UserArchived {
		return
	}
	if archived {
		if row.ArchivedAt == nil {
			updates["archived_at"] = clock()
		}
	} else {
		updates["archived_at"] = nil
	}
	updates["user_archived"] = archived
}

func (s *Server) patchSessionMeta(c *gin.Context) {
	var input struct {
		Title    *string         `json:"title"`
		Pinned   *bool           `json:"pinned"`
		Archived *bool           `json:"archived"`
		Project  json.RawMessage `json:"projectId"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if input.Title != nil {
		name := strings.TrimSpace(*input.Title)
		if name == "" || utf8.RuneCountInString(name) > 255 {
			fail(c, 422, "invalid session title")
			return
		}
		input.Title = &name
	}
	var projectID *string
	if len(input.Project) != 0 && (json.Unmarshal(input.Project, &projectID) != nil || (projectID != nil && *projectID == "")) {
		fail(c, 422, "invalid projectId")
		return
	}
	row, err := s.mutateSession(c.Request.Context(), caller(c).ID, c.Param("session"), func(tx *gorm.DB, row *session) (map[string]any, error) {
		updates := map[string]any{}
		if input.Title != nil && (ptrText(row.Title) != *input.Title || !row.TitleLocked) {
			updates["title"], updates["title_locked"] = *input.Title, true
		}
		if input.Pinned != nil && *input.Pinned != (row.PinnedAt != nil) {
			updates["pinned_at"] = nil
			if *input.Pinned {
				updates["pinned_at"] = clock()
			}
		}
		if input.Archived != nil {
			setArchive(row, *input.Archived, updates)
		}
		if len(input.Project) != 0 && ptrText(projectID) != ptrText(row.ProjectID) {
			if projectID != nil {
				var target project
				err := ownedProjects(tx, row.UserID).Where("projects.id = ? AND connector_id = ?", *projectID, row.ConnectorID).Take(&target).Error
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil, errProjectBinding
				}
				if err != nil {
					return nil, err
				}
			}
			updates["project_id"] = projectID
		}
		return updates, nil
	})
	if errors.Is(err, errProjectBinding) {
		fail(c, 404, "project not found")
		return
	}
	if s.resourceResult(c, err, "session") {
		c.JSON(200, gin.H{"session": s.presentSession(row), "serverTime": nowISO()})
	}
}

func (s *Server) sessionTakeover(enabled bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, err := s.mutateSession(c.Request.Context(), caller(c).ID, c.Param("session"), func(_ *gorm.DB, row *session) (map[string]any, error) {
			if row.Takeover == enabled {
				return nil, nil
			}
			return map[string]any{"takeover": enabled}, nil
		})
		if s.resourceResult(c, err, "session") {
			if enabled {
				s.wakeQueue(row.ID)
			}
			c.JSON(200, gin.H{"session": s.presentSession(row)})
		}
	}
}

func (s *Server) bulkSessionChange(mode string) gin.HandlerFunc {
	return func(c *gin.Context) {
		var ids []string
		if !jsonInput(c, &ids, '[') {
			return
		}
		if len(ids) < 1 || len(ids) > 200 {
			fail(c, 422, "expected 1 to 200 session IDs")
			return
		}
		seen := map[string]bool{}
		unique := make([]string, 0, len(ids))
		for _, id := range ids {
			id = strings.TrimSpace(id)
			if id == "" || len(id) > 190 {
				fail(c, 422, "invalid session ID")
				return
			}
			if !seen[id] {
				unique = append(unique, id)
				seen[id] = true
			}
		}
		s.applyBulkSessions(c, unique, mode, false)
	}
}

func (s *Server) archiveAllSessions(c *gin.Context) {
	var input struct {
		Archived *bool  `json:"archived"`
		Scope    string `json:"scope"`
	}
	input.Scope = "active"
	if !jsonBody(c, &input) {
		return
	}
	if input.Archived == nil {
		missing(c, "body", "archived")
		return
	}
	query := ownedSessions(s.db.WithContext(c.Request.Context()), caller(c).ID)
	if id := c.Param("project"); id != "" {
		if _, ok := s.loadProject(c); !ok {
			return
		}
		query = query.Where("project_id = ?", id)
	} else {
		if _, ok := s.getOwned(c); !ok {
			return
		}
		query = query.Where("connector_id = ?", c.Param("id"))
	}
	switch input.Scope {
	case "active":
		query = query.Where("archived_at IS NULL")
	case "archived":
		query = query.Where("archived_at IS NOT NULL")
	case "all":
	default:
		fail(c, 422, "invalid archive scope")
		return
	}
	var ids []string
	if !s.resourceResult(c, query.Order("sessions.id").Pluck("sessions.id", &ids).Error, "session") {
		return
	}
	mode := "unarchive"
	if *input.Archived {
		mode = "archive"
	}
	s.applyBulkSessions(c, ids, mode, true)
}

func (s *Server) applyBulkSessions(c *gin.Context, ids []string, mode string, all bool) {
	byID := make(map[string]session, len(ids))
	changed := make([]session, 0)
	db := s.db.WithContext(c.Request.Context())
	err := db.Transaction(func(tx *gorm.DB) error {
		var rows []session
		ordered := append([]string(nil), ids...)
		sort.Strings(ordered)
		if len(ordered) == 0 {
			return nil
		}
		err := ownedSessions(tx, caller(c).ID).Where("sessions.id IN ?", ordered).Order("sessions.id").
			Clauses(clause.Locking{Strength: "UPDATE"}).Find(&rows).Error
		if err != nil {
			return err
		}
		for _, row := range rows {
			updates := map[string]any{}
			if mode == "read" {
				if row.LastReadSeq < row.LatestTurnEndSeq {
					updates["last_read_seq"] = row.LatestTurnEndSeq
				}
			} else {
				setArchive(&row, mode == "archive", updates)
			}
			if err := writeSessionMeta(tx, &row, updates); err != nil {
				return err
			}
			if len(updates) != 0 {
				changed = append(changed, row)
			}
			byID[row.ID] = row
		}
		return nil
	})
	if !s.resourceResult(c, err, "session") {
		return
	}
	for _, row := range changed {
		s.streams.sessionChanged(row)
	}
	sessions, notFound := make([]gin.H, 0, len(ids)), make([]string, 0)
	for _, id := range ids {
		if row, ok := byID[id]; ok {
			sessions = append(sessions, s.presentSession(row))
		} else {
			notFound = append(notFound, id)
		}
	}
	body := gin.H{"sessions": sessions, "serverTime": nowISO()}
	if all {
		body["affected"] = len(sessions)
	} else {
		body["notFound"] = notFound
	}
	c.JSON(200, body)
}

func ptrText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func decodeObject(raw []byte) (map[string]any, error) {
	var data map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	err := d.Decode(&data)
	if err == nil && data == nil {
		err = errors.New("expected JSON object")
	}
	return data, err
}

func jsonText(value any) string { text, _ := value.(string); return text }

func objectValue(value any) map[string]any { data, _ := value.(map[string]any); return data }
