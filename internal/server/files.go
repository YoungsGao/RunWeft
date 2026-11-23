package server

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const transferLimit = 128 << 20

type fileGrant struct {
	TokenHash   string `gorm:"primaryKey"`
	Purpose     string
	UserID      string
	ConnectorID string
	Root        string
	Path        string
	ExpiresAt   time.Time
	ConsumedAt  *time.Time
}

type fileTransfer struct {
	ID            string
	TokenHash     string
	UserID        string
	ConnectorID   string
	Root          string
	Path          string
	ConnectorPath string
	Name          string
	MediaType     string
	Size          int64
	SHA256        string `gorm:"column:sha256"`
	Status        string
	ExpiresAt     time.Time
}

func (s *Server) registerFileRoutes(api, devices *gin.RouterGroup) {
	base := "/sessions/:session/attachments"
	api.POST(base, s.requireUser, s.uploadAttachments)
	api.GET(base+"/:file", s.requireUser, s.userAttachment("json"))
	api.GET(base+"/:file/open", s.userAttachment("open"))
	api.GET(base+"/:file/thumb", s.userAttachment("thumb"))
	api.GET("/sessions/local/:session/:file", s.userAttachment("open"))
	api.GET("/connector/sessions/:session/attachments/:file/content", s.connectorAttachment)
	api.PUT("/connector/fs/transfers/:transfer", s.transferUpload)
	api.GET("/connectors/:id/fs/transfers/:transfer", s.transferDownload)
	for _, action := range []string{"list", "read", "readText", "write", "preview-token"} {
		devices.POST("/:id/fs/"+action, s.deviceFileAction(action))
	}
	api.POST("/connectors/fs/preview-session", s.exchangeFileGrant)
	api.POST("/connectors/fs/preview/read", s.previewFileAction("read"))
	api.POST("/connectors/fs/preview/readText", s.previewFileAction("readText"))
}

var windowsPath = regexp.MustCompile(`^[A-Za-z]:`)

func remotePath(root, value string) (string, bool) {
	if root == "" || len(root) > 4096 || len(value) > 4096 || strings.ContainsRune(root+value, 0) {
		return "", false
	}
	root = strings.TrimSpace(root)
	value = strings.TrimSpace(value)
	if root == "" {
		return "", false
	}
	if strings.HasPrefix(value, "~") {
		return value, true
	}
	windows := windowsPath.MatchString(strings.TrimPrefix(root, "/")) || strings.Contains(root, "\\") || strings.HasPrefix(root, "//")
	if !windows {
		if strings.HasPrefix(value, "/") {
			return path.Clean(value), true
		}
		return path.Join(root, value), true
	}
	root = strings.ReplaceAll(root, "\\", "/")
	value = strings.ReplaceAll(value, "\\", "/")
	if windowsPath.MatchString(strings.TrimPrefix(root, "/")) {
		root = strings.TrimPrefix(root, "/")
	}
	if windowsPath.MatchString(strings.TrimPrefix(value, "/")) {
		value = strings.TrimPrefix(value, "/")
	}
	switch {
	case windowsPath.MatchString(value) || strings.HasPrefix(value, "//"):
	case strings.HasPrefix(value, "/") && windowsPath.MatchString(root):
		value = root[:2] + value
	default:
		value = strings.TrimRight(root, "/") + "/" + strings.TrimLeft(value, "/")
	}
	unc := strings.HasPrefix(value, "//")
	if windowsPath.MatchString(value) {
		value = value[:2] + path.Clean("/"+strings.TrimLeft(value[2:], "/"))
	} else {
		value = path.Clean(value)
		if unc {
			value = "/" + value
		}
	}
	return strings.ReplaceAll(value, "/", "\\"), true
}

func (s *Server) deviceFileAction(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		d, ok := s.getOwned(c)
		if !ok {
			return
		}
		input, ok := rawBody(c)
		if !ok {
			return
		}
		root := c.Query("root")
		if root == "" && action == "list" {
			root = jsonText(input["root"])
		}
		value, valid := input["path"].(string)
		if input["path"] == nil && action == "list" {
			value, valid = ".", true
		}
		resolved, ok := remotePath(root, value)
		if !ok || !valid || (action != "list" && strings.TrimSpace(value) == "") {
			fail(c, 422, "root and path are required")
			return
		}
		if action == "list" && ptrText(d.DeviceOS) == "windows" && value == "" {
			resolved = ""
		}
		grant := fileGrant{UserID: d.UserID, ConnectorID: d.ID, Root: root, Path: resolved}
		if action == "preview-token" {
			grant.Purpose, grant.ExpiresAt = "open", clock().Add(2*time.Minute)
			token := randomToken("fpo_", 24)
			grant.TokenHash = digest(token)
			if err := s.db.WithContext(c.Request.Context()).Create(&grant).Error; err != nil {
				s.databaseError(c, err)
				return
			}
			noCache(c)
			c.JSON(200, gin.H{"previewToken": token, "expiresAt": iso(grant.ExpiresAt), "serverTime": nowISO()})
			return
		}
		s.performFileAction(c, action, grant, input, "")
	}
}

func (s *Server) exchangeFileGrant(c *gin.Context) {
	var input struct {
		Token string `json:"previewToken"`
	}
	if !jsonBody(c, &input) {
		return
	}
	var grant fileGrant
	token := randomToken("fpa_", 24)
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		query := tx.Model(&fileGrant{}).Where("token_hash = ? AND purpose = 'open' AND expires_at > ? AND consumed_at IS NULL", digest(input.Token), clock())
		result := query.UpdateColumn("consumed_at", clock())
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return problem(400, "invalid_preview_token", "preview token is invalid or already used")
		}
		if err := tx.Take(&grant, "token_hash = ?", digest(input.Token)).Error; err != nil {
			return err
		}
		grant.TokenHash, grant.Purpose, grant.ConsumedAt, grant.ExpiresAt = digest(token), "preview", nil, clock().Add(15*time.Minute)
		return tx.Create(&grant).Error
	})
	if err != nil {
		s.operationError(c, err, "preview")
		return
	}
	noCache(c)
	c.JSON(200, gin.H{"previewAccessToken": token, "expiresAt": iso(grant.ExpiresAt), "connectorId": grant.ConnectorID, "root": grant.Root, "path": grant.Path, "serverTime": nowISO()})
}

func (s *Server) accessFileGrant(c *gin.Context, token string) (fileGrant, bool) {
	var grant fileGrant
	if token == "" {
		fail(c, 401, "preview token required")
		return grant, false
	}
	err := s.db.WithContext(c.Request.Context()).Table("file_grants").Select("file_grants.*").
		Joins("JOIN devices ON devices.id = file_grants.connector_id AND devices.user_id = file_grants.user_id").
		Joins("JOIN users ON users.id = file_grants.user_id").
		Where("file_grants.token_hash = ? AND file_grants.purpose = 'preview' AND file_grants.expires_at > ? AND devices.deleted_at IS NULL AND users.disabled = FALSE",
			digest(token), clock()).Take(&grant).Error
	return grant, s.resourceResult(c, err, "preview")
}

func (s *Server) previewFileAction(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		input, ok := rawBody(c)
		if !ok {
			return
		}
		preview := jsonText(input["previewAccessToken"])
		grant, ok := s.accessFileGrant(c, preview)
		if ok {
			s.performFileAction(c, action, grant, input, preview)
		}
	}
}

func (s *Server) deviceRPC(ctx context.Context, id, method string, params map[string]any, ttl time.Duration) (map[string]any, error) {
	peer := s.hub.OnlinePeer(id)
	if peer == nil {
		return callPeer(ctx, nil, method, params)
	}
	ctx, cancel := context.WithTimeout(ctx, ttl)
	defer cancel()
	raw, err := peer.Call(ctx, method, params)
	if err != nil {
		return nil, err
	}
	if !s.hub.Current(id, peer) {
		return nil, errRuntimeReplaced
	}
	return decodeObject(raw)
}

func fsParams(grant fileGrant) map[string]any {
	return map[string]any{"sessionId": "browse_" + grant.ConnectorID, "root": grant.Root, "path": grant.Path}
}

func (s *Server) performFileAction(c *gin.Context, action string, grant fileGrant, input map[string]any, preview string) {
	params := fsParams(grant)
	method := map[string]string{"list": "fs.readDir", "readText": "fs.readText", "read": "fs.prepareDownload", "write": "fs.writeFile"}[action]
	switch action {
	case "readText":
		maxBytes, ok := safeRevision(input["maxBytes"])
		if input["maxBytes"] == nil {
			maxBytes, ok = 1<<20, true
		}
		if !ok || maxBytes < 1 || maxBytes > 4<<20 {
			fail(c, 422, "invalid maxBytes")
			return
		}
		params["maxBytes"] = maxBytes
	case "write":
		content, ok := input["content"].(string)
		encoding := jsonText(input["encoding"])
		if !ok || len(content) > 4<<20 || (encoding != "" && encoding != "utf8" && encoding != "utf-8") {
			fail(c, 422, "invalid text or encoding")
			return
		}
		params["content"], params["encoding"] = content, "utf8"
		if input["ifMatch"] != nil {
			params["ifMatch"] = jsonText(input["ifMatch"])
		}
	}
	ctx := c.Request.Context()
	result, err := s.deviceRPC(ctx, grant.ConnectorID, method, params, 30*time.Second)
	if err != nil {
		rpcFailure(c, err, "file")
		return
	}
	noCache(c)
	if action == "readText" {
		result["serverTime"] = nowISO()
		c.JSON(200, result)
		return
	}
	if action == "read" {
		size, ok := safeRevision(result["size"])
		hash := jsonText(result["sha256"])
		_, valid := hex.DecodeString(hash)
		filePath := jsonText(result["path"])
		if !ok || size > transferLimit || len(hash) != 64 || valid != nil || filePath == "" || len(filePath) > 4096 {
			fail(c, 502, "invalid file transfer metadata")
			return
		}
		token := randomToken("ftr_", 24)
		row := fileTransfer{ID: randomToken("transfer_", 24), TokenHash: digest(token), UserID: grant.UserID, ConnectorID: grant.ConnectorID,
			Root: grant.Root, Path: grant.Path, ConnectorPath: filePath, Name: safeName(jsonText(result["name"])), MediaType: "application/octet-stream", Size: size,
			SHA256: strings.ToLower(hash), Status: "ready", ExpiresAt: clock().Add(5 * time.Minute)}
		if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
			s.databaseError(c, err)
			return
		}
		values := url.Values{"token": {token}}
		if preview != "" {
			values.Set("previewAccessToken", preview)
		}
		result["transferId"], result["token"] = row.ID, token
		result["downloadUrl"] = apiPrefix + "/connectors/" + row.ConnectorID + "/fs/transfers/" + row.ID + "?" + values.Encode()
	}
	c.JSON(200, gin.H{"ok": true, "result": result})
}

func (s *Server) transferDownload(c *gin.Context) {
	ctx := c.Request.Context()
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(3 * time.Minute))
	token := c.Query("token")
	var row fileTransfer
	err := s.db.WithContext(ctx).Where("id = ? AND connector_id = ? AND token_hash = ? AND expires_at > ?",
		c.Param("transfer"), c.Param("id"), digest(token), clock()).Take(&row).Error
	if !s.resourceResult(c, err, "transfer") {
		return
	}
	if preview := c.Query("previewAccessToken"); preview != "" {
		grant, ok := s.accessFileGrant(c, preview)
		if !ok {
			return
		}
		if row.UserID != grant.UserID || row.ConnectorID != grant.ConnectorID || row.Root != grant.Root || row.Path != grant.Path {
			fail(c, 404, "transfer not found")
			return
		}
	} else {
		u, ok := s.fileUser(c, "")
		if !ok {
			return
		}
		if u.ID != row.UserID {
			fail(c, 404, "transfer not found")
			return
		}
	}
	var d device
	if !s.resourceResult(c, activeDevice(s.db.WithContext(ctx), row.ConnectorID).Where("user_id = ?", row.UserID).Take(&d).Error, "transfer") {
		return
	}
	claim := s.db.WithContext(ctx).Model(&fileTransfer{}).Where("id = ? AND status = 'ready'", row.ID).UpdateColumn("status", "requested")
	if claim.Error != nil {
		s.databaseError(c, claim.Error)
		return
	}
	if claim.RowsAffected == 1 {
		params := fsParams(fileGrant{ConnectorID: row.ConnectorID, Root: row.Root, Path: row.ConnectorPath})
		params["transferId"], params["token"], params["uploadUrl"] = row.ID, token, apiPrefix+"/connector/fs/transfers/"+row.ID
		if _, err := s.deviceRPC(ctx, row.ConnectorID, "fs.uploadPreparedDownload", params, 10*time.Second); err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			rpcFailure(c, err, "file_transfer")
			return
		}
	}
	wait, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := s.db.WithContext(wait).Take(&row, "id = ?", row.ID).Error; err != nil {
			s.operationError(c, err, "transfer")
			return
		}
		if row.Status == "complete" {
			break
		}
		if row.Status == "failed" {
			fail(c, 502, "file transfer failed")
			return
		}
		select {
		case <-wait.Done():
			if ctx.Err() == nil {
				fail(c, 504, "file transfer timed out")
			}
			return
		case <-tick.C:
		}
	}
	file, err := s.files.Open(row.ID)
	if err != nil {
		fail(c, 502, "file storage unavailable")
		return
	}
	defer file.Close()
	noCache(c)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("X-File-Size", strconv.FormatInt(row.Size, 10))
	fileHeaders(c, row.Name, row.SHA256, row.MediaType, "attachment")
	http.ServeContent(c.Writer, c.Request, "", time.Time{}, file)
}

func (s *Server) transferUpload(c *gin.Context) {
	ctx := c.Request.Context()
	_ = http.NewResponseController(c.Writer).SetReadDeadline(time.Now().Add(2 * time.Minute))
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(2*time.Minute + 10*time.Second))
	d, err := s.authenticateConnector(ctx, parseConnectorToken(c))
	if errors.Is(err, errAccess) {
		fail(c, 401, "connector authentication failed")
		return
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	var row fileTransfer
	err = s.db.WithContext(ctx).Take(&row, "id = ? AND connector_id = ? AND token_hash = ? AND expires_at > ?", c.Param("transfer"), d.ID, digest(c.Query("token")), clock()).Error
	if !s.resourceResult(c, err, "transfer") {
		return
	}
	claim := s.db.WithContext(ctx).Model(&fileTransfer{}).Where("id = ? AND status = 'requested'", row.ID).UpdateColumn("status", "uploading")
	if claim.Error != nil {
		s.databaseError(c, claim.Error)
		return
	}
	if claim.RowsAffected != 1 {
		fail(c, 409, "transfer is unavailable")
		return
	}
	size, hash, _, err := s.copyBlob(ctx, row.ID, c.Request.Body, row.Size, true)
	ok := err == nil && size == row.Size && hash == row.SHA256
	work, cancel := writeDetached(ctx)
	defer cancel()
	status := "complete"
	if !ok {
		status = "failed"
		_ = s.files.Remove(row.ID)
	}
	if err := s.db.WithContext(work).Model(&row).Where("status = 'uploading'").UpdateColumn("status", status).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	if !ok {
		fail(c, 422, "file transfer integrity check failed")
		return
	}
	c.JSON(200, gin.H{"status": "accepted"})
}

func (s *Server) sweepFiles() {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-s.workerCtx.Done():
			return
		case <-tick.C:
			ctx, cancel := context.WithTimeout(s.workerCtx, 5*time.Second)
			db := s.db.WithContext(ctx)
			_ = db.Where("expires_at < ?", clock()).Delete(&fileGrant{}).Error
			_ = db.Where("expires_at < ?", clock()).Delete(&shellTask{}).Error
			_ = db.Where("expires_at < ?", clock()).Delete(&tokensChallenge{}).Error
			var expired []fileTransfer
			if db.Where("expires_at < ?", clock()).Limit(100).Find(&expired).Error == nil {
				for _, row := range expired {
					if err := s.files.Remove(row.ID); err == nil || errors.Is(err, os.ErrNotExist) {
						_ = db.Delete(&row).Error
					}
				}
			}
			cancel()
		}
	}
}
