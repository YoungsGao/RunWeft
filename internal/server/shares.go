package server

import (
	"encoding/json"
	"net/url"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type sessionShare struct {
	ID        string
	SessionID string
	UserID    string
	Body      []byte
	CreatedAt time.Time
}

type shareSnapshot struct {
	Scope   string          `json:"scope"`
	Session gin.H           `json:"session"`
	Items   []gin.H         `json:"items"`
	Files   map[string]bool `json:"files"`
}

func (s *Server) createShare(c *gin.Context) {
	var input struct {
		Scope   string   `json:"scope"`
		ItemIDs []string `json:"itemIds"`
	}
	if !jsonBody(c, &input) {
		return
	}
	if (input.Scope != "session" && input.Scope != "message") || (input.Scope == "message" && len(input.ItemIDs) == 0) || len(input.ItemIDs) > 100 {
		fail(c, 422, "invalid share scope or itemIds")
		return
	}
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	share := sessionShare{ID: randomToken("shr_", 24), SessionID: row.ID, UserID: row.UserID, CreatedAt: clock()}
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var current session
		if err := ownedSessions(tx, row.UserID).Take(&current, "sessions.id = ?", row.ID).Error; err != nil {
			return err
		}
		query := tx.Where("session_id = ? AND deleted = FALSE", row.ID)
		ids := map[string]bool{}
		if input.Scope == "message" {
			query = query.Where("id IN ?", input.ItemIDs)
			for _, id := range input.ItemIDs {
				ids[id] = true
			}
		}
		rows, err := query.Model(&timelineItem{}).Order("order_seq, id").Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		snapshot := shareSnapshot{Scope: input.Scope, Session: gin.H{"id": current.ID, "title": current.Title,
			"runtime": current.RuntimeType, "runtimeName": current.RuntimeType, "cwd": nil}, Items: []gin.H{}, Files: map[string]bool{}}
		size := 0
		for rows.Next() {
			var record timelineItem
			if err := tx.ScanRows(rows, &record); err != nil {
				return err
			}
			size += len(record.Body)
			if size > 8<<20 || len(snapshot.Items) >= 20_000 {
				return problem(413, "share_too_large", "share exceeds the snapshot limit")
			}
			item := timelineBody(record)
			if input.Scope == "message" && (item["type"] != "message" || item["role"] != "assistant") {
				return problem(422, "invalid_share_item", "a reply share may contain assistant messages only")
			}
			delete(item, "source")
			delete(item, "cwd")
			publicShareAttachments(item, snapshot.Files, share.ID)
			snapshot.Items = append(snapshot.Items, item)
			delete(ids, record.ID)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(ids) > 0 {
			return problem(404, "share_item_missing", "timeline item not found")
		}
		if len(snapshot.Items) == 0 {
			return problem(422, "share_empty", "there is no content to share")
		}
		var allowed []string
		for id := range snapshot.Files {
			allowed = append(allowed, id)
		}
		snapshot.Files = map[string]bool{}
		if len(allowed) > 0 {
			var owned []string
			if err := tx.Model(&attachment{}).Where("session_id = ? AND id IN ?", row.ID, allowed).Pluck("id", &owned).Error; err != nil {
				return err
			}
			for _, id := range owned {
				snapshot.Files[id] = true
			}
		}
		share.Body, err = json.Marshal(snapshot)
		if err != nil {
			return err
		}
		return tx.Create(&share).Error
	})
	if err != nil {
		s.operationError(c, err, "share")
		return
	}
	path := "/share/" + share.ID
	noCache(c)
	c.JSON(201, gin.H{"shareId": share.ID, "scope": input.Scope, "sharePath": path, "shareUrl": s.origin(c) + path, "createdAt": iso(share.CreatedAt)})
}

func publicShareAttachments(value any, files map[string]bool, share string) {
	switch data := value.(type) {
	case gin.H:
		publicShareAttachments(map[string]any(data), files, share)
	case map[string]any:
		if id := jsonText(data["fileId"]); operationID(id) {
			files[id] = true
			path := apiPrefix + "/public/shares/" + share + "/attachments/" + url.PathEscape(id)
			data["downloadUrl"], data["openUrl"], data["thumbnailUrl"] = path, path, ""
			delete(data, "path")
		}
		for _, item := range data {
			publicShareAttachments(item, files, share)
		}
	case []any:
		for _, item := range data {
			publicShareAttachments(item, files, share)
		}
	case json.RawMessage:
		// Timeline values are decoded into objects before this walk.
	}
}

func (s *Server) getShare(download bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		var share sessionShare
		err := s.db.WithContext(ctx).Take(&share, "id = ?", c.Param("share")).Error
		if !s.resourceResult(c, err, "share") {
			return
		}
		var snapshot shareSnapshot
		if err := json.Unmarshal(share.Body, &snapshot); err != nil {
			s.databaseError(c, err)
			return
		}
		noCache(c)
		c.Header("Referrer-Policy", "no-referrer")
		c.Header("X-Robots-Tag", "noindex, nofollow")
		if download {
			id := c.Param("file")
			if !snapshot.Files[id] {
				fail(c, 404, "file not found")
				return
			}
			item, err := s.readAttachment(ctx, share.SessionID, id)
			if s.resourceResult(c, err, "file") {
				s.serveAttachment(c, item, "share")
			}
			return
		}
		c.JSON(200, gin.H{"shareId": share.ID, "scope": snapshot.Scope, "session": snapshot.Session, "items": snapshot.Items,
			"createdAt": iso(share.CreatedAt), "serverTime": nowISO()})
	}
}
