package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const maxAttachment = 25 << 20
const maxUploadFiles = 5

type attachment struct {
	ID        string
	SessionID string
	Name      string
	MediaType string
	Size      int64
	SHA256    string `gorm:"column:sha256"`
	CreatedAt time.Time
}

type inlineFile struct {
	name string
	data []byte
}

func (s *Server) openFileStore() error {
	dir := s.config.FilesDir
	if dir == "" {
		var err error
		dir, err = os.MkdirTemp("", "agents-anywhere-files-")
		if err != nil {
			return err
		}
		s.temporaryFiles = dir
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	s.files = root
	return err
}

func safeName(name string) string {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
	for len(name) > 250 {
		_, n := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-n]
	}
	if name == "" || name == "." || name == ".." || name == "/" {
		return "attachment"
	}
	return name
}

func (s *Server) copyBlob(ctx context.Context, id string, source io.Reader, limit int64, allowEmpty bool) (int64, string, string, error) {
	out, err := s.files.OpenFile(id, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, "", "", err
	}
	keep := false
	defer func() {
		_ = out.Close()
		if !keep {
			_ = s.files.Remove(id)
		}
	}()
	reader := io.LimitReader(contextReader{ctx, source}, limit+1)
	header := make([]byte, 512)
	n, err := io.ReadFull(reader, header)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return 0, "", "", err
	}
	if n == 0 && !allowEmpty {
		return 0, "", "", problem(422, "empty_file", "file is empty")
	}
	hash := sha256.New()
	count, err := io.Copy(io.MultiWriter(out, hash), io.MultiReader(bytes.NewReader(header[:n]), reader))
	if err != nil {
		return 0, "", "", err
	}
	if count > limit {
		return 0, "", "", problem(413, "upload_too_large", "file exceeds the upload limit")
	}
	if err := out.Close(); err != nil {
		return 0, "", "", err
	}
	keep = true
	return count, hex.EncodeToString(hash.Sum(nil)), http.DetectContentType(header[:n]), nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buf)
}

func (s *Server) stageAttachment(ctx context.Context, sessionID, name string, source io.Reader) (attachment, error) {
	id := randomToken("file_", 24)
	size, hash, media, err := s.copyBlob(ctx, id, source, maxAttachment, false)
	return attachment{ID: id, SessionID: sessionID, Name: safeName(name), MediaType: media, Size: size, SHA256: hash, CreatedAt: clock()}, err
}

func (a attachment) ref() gin.H {
	return gin.H{"fileId": a.ID, "name": a.Name, "size": a.Size, "sha256": a.SHA256, "mediaType": a.MediaType}
}

func (a attachment) view() gin.H {
	base := apiPrefix + "/sessions/" + url.PathEscape(a.SessionID) + "/attachments/" + a.ID
	view := a.ref()
	view["sessionId"], view["createdAt"], view["downloadUrl"], view["openUrl"] = a.SessionID, iso(a.CreatedAt), base, base+"/open"
	view["thumbnailUrl"] = ""
	if a.image() {
		view["thumbnailUrl"] = base + "/thumb?w=512"
	}
	return view
}

func (a attachment) image() bool {
	return a.MediaType == "image/png" || a.MediaType == "image/jpeg" || a.MediaType == "image/gif"
}

func (s *Server) uploadAttachments(c *gin.Context) {
	row, ok := s.loadSession(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	_ = http.NewResponseController(c.Writer).SetReadDeadline(time.Now().Add(2 * time.Minute))
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(2*time.Minute + 10*time.Second))
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxUploadFiles*maxAttachment+(1<<20))
	reader, err := c.Request.MultipartReader()
	if err != nil {
		fail(c, 422, "multipart files are required")
		return
	}
	items := make([]attachment, 0, maxUploadFiles)
	committed := false
	defer func() {
		if !committed {
			for _, item := range items {
				_ = s.files.Remove(item.ID)
			}
		}
	}()
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			s.uploadError(c, err)
			return
		}
		if part.FormName() != "files" || part.FileName() == "" || len(items) == maxUploadFiles {
			fail(c, 422, "send one to five files in the files field")
			return
		}
		item, err := s.stageAttachment(ctx, row.ID, part.FileName(), part)
		if err != nil {
			s.uploadError(c, err)
			return
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		fail(c, 422, "no files were uploaded")
		return
	}
	if err := s.persistAttachments(ctx, row.UserID, items); err != nil {
		s.databaseError(c, err)
		return
	}
	committed = true
	views := make([]gin.H, 0, len(items))
	for _, item := range items {
		views = append(views, item.view())
	}
	c.JSON(200, gin.H{"attachments": views, "serverTime": nowISO()})
}

func (s *Server) uploadError(c *gin.Context, err error) {
	var max *http.MaxBytesError
	var known *apiProblem
	switch {
	case errors.As(err, &max):
		fail(c, 413, "request body too large")
	case errors.As(err, &known):
		s.operationError(c, known, "file")
	case errors.Is(err, context.Canceled):
		fail(c, 400, "upload cancelled")
	default:
		fail(c, 400, "could not read upload")
	}
}

func decodeInlineAttachments(value any) ([]inlineFile, error) {
	if value == nil {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok || len(items) > 10 {
		return nil, problem(422, "invalid_attachment", "invalid inline attachments")
	}
	files := make([]inlineFile, 0, len(items))
	for _, value := range items {
		item, ok := value.(map[string]any)
		if !ok {
			return nil, problem(422, "invalid_attachment", "invalid inline attachments")
		}
		data, err := base64.StdEncoding.DecodeString(jsonText(item["contentBase64"]))
		if err != nil || len(data) == 0 || len(data) > maxAttachment {
			return nil, problem(422, "invalid_attachment", "invalid inline file content")
		}
		files = append(files, inlineFile{jsonText(item["name"]), data})
	}
	return files, nil
}

func (s *Server) storeInlineFiles(ctx context.Context, row session, operation string, files []inlineFile) ([]gin.H, error) {
	items := make([]attachment, 0, len(files))
	committed := false
	defer func() {
		if !committed {
			for _, item := range items {
				_ = s.files.Remove(item.ID)
			}
		}
	}()
	refs := make([]gin.H, 0, len(files))
	for _, file := range files {
		item, err := s.stageAttachment(ctx, row.ID, file.name, bytes.NewReader(file.data))
		if err != nil {
			return nil, err
		}
		items = append(items, item)
		refs = append(refs, item.ref())
	}
	if len(items) > 0 {
		if err := s.persistAttachments(ctx, row.UserID, items); err != nil {
			return nil, err
		}
	}
	committed = true
	return refs, nil
}

func (s *Server) readAttachment(ctx context.Context, sessionID, id string) (attachment, error) {
	var row attachment
	err := s.db.WithContext(ctx).Where("session_id = ? AND id = ?", sessionID, id).Take(&row).Error
	return row, err
}

func (s *Server) persistAttachments(ctx context.Context, owner string, items []attachment) error {
	db := s.db.WithContext(ctx)
	if s.config.RabbitMQURL == "" {
		return db.Create(&items).Error
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&items).Error; err != nil {
			return err
		}
		for _, item := range items {
			if item.image() {
				if err := enqueueAsyncJob(tx, thumbnailJobID(item.ID), owner, jobThumbnail, item.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Server) messageAttachments(ctx context.Context, row session, refs []attachmentRef) ([]gin.H, error) {
	files := make([]gin.H, 0, len(refs))
	for _, ref := range refs {
		file, err := s.readAttachment(ctx, row.ID, ref.FileID)
		if err != nil {
			return nil, err
		}
		files = append(files, file.ref())
	}
	return files, nil
}

func (s *Server) queueAttachments(ctx context.Context, row session, refs []attachmentRef) ([]attachmentRef, error) {
	if _, err := s.messageAttachments(ctx, row, refs); err != nil {
		return nil, err
	}
	if refs == nil {
		refs = []attachmentRef{}
	}
	return refs, nil
}

func (s *Server) fileUser(c *gin.Context, token string) (user, bool) {
	if token == "" {
		token, _ = bearer(c)
	}
	u, err := lookupUserToken(s.db.WithContext(c.Request.Context()), token, "access")
	if errors.Is(err, gorm.ErrRecordNotFound) || u.Disabled {
		fail(c, 401, "invalid user access token")
		return u, false
	}
	if err != nil {
		s.databaseError(c, err)
		return u, false
	}
	return u, true
}

func (s *Server) userAttachment(format string) gin.HandlerFunc {
	return func(c *gin.Context) {
		var u user
		if format == "json" {
			u = caller(c)
		} else {
			var ok bool
			u, ok = s.fileUser(c, c.Query("token"))
			if !ok {
				return
			}
		}
		ctx := c.Request.Context()
		var row session
		err := ownedSessions(s.db.WithContext(ctx), u.ID).Take(&row, "sessions.id = ?", c.Param("session")).Error
		if !s.resourceResult(c, err, "session") {
			return
		}
		item, err := s.readAttachment(ctx, row.ID, c.Param("file"))
		if !s.resourceResult(c, err, "file") {
			return
		}
		s.serveAttachment(c, item, format)
	}
}

func (s *Server) connectorAttachment(c *gin.Context) {
	ctx := c.Request.Context()
	d, err := s.authenticateConnector(ctx, parseConnectorToken(c))
	if errors.Is(err, errAccess) {
		fail(c, 401, "connector authentication failed")
		return
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	var row session
	err = s.db.WithContext(ctx).Where("id = ? AND connector_id = ?", c.Param("session"), d.ID).Take(&row).Error
	if !s.resourceResult(c, err, "file") {
		return
	}
	item, err := s.readAttachment(ctx, row.ID, c.Param("file"))
	if s.resourceResult(c, err, "file") {
		s.serveAttachment(c, item, "connector")
	}
}

func (s *Server) serveAttachment(c *gin.Context, item attachment, format string) {
	file, err := s.files.Open(item.ID)
	if errors.Is(err, os.ErrNotExist) {
		fail(c, 404, "file not found")
		return
	}
	if err != nil {
		s.databaseError(c, err)
		return
	}
	defer file.Close()
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Referrer-Policy", "no-referrer")
	noCache(c)
	switch format {
	case "json":
		data, err := io.ReadAll(io.LimitReader(file, maxAttachment+1))
		if err != nil || int64(len(data)) != item.Size {
			fail(c, 502, "file storage is unavailable")
			return
		}
		view := item.view()
		view["contentBase64"], view["path"], view["serverTime"] = base64.StdEncoding.EncodeToString(data), item.Name, nowISO()
		c.JSON(200, view)
	case "thumb":
		s.serveThumbnail(c, item, file)
	default:
		disposition, media := "attachment", "application/octet-stream"
		if item.image() || format == "connector" {
			media = item.MediaType
		}
		if item.image() {
			disposition = "inline"
		}
		fileHeaders(c, item.Name, item.SHA256, media, disposition)
		http.ServeContent(c.Writer, c.Request, "", item.CreatedAt, file)
	}
}

func fileHeaders(c *gin.Context, name, sha, media, disposition string) {
	c.Header("Content-Type", media)
	c.Header("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	c.Header("X-File-Name", strings.Map(func(r rune) rune {
		if r > 127 {
			return '?'
		}
		return r
	}, name))
	c.Header("X-File-Sha256", sha)
	if sha != "" {
		c.Header("ETag", `"`+sha+`"`)
	}
}

func (s *Server) serveThumbnail(c *gin.Context, item attachment, file *os.File) {
	if !item.image() {
		fail(c, 404, "thumbnail unavailable")
		return
	}
	requested, ok := intParam(c, "w", 512, 1, 4096)
	if !ok {
		return
	}
	width := int(requested)
	switch {
	case width <= 256:
		width = 256
	case width <= 512:
		width = 512
	default:
		width = 1024
	}
	if width == 512 && s.config.RabbitMQURL != "" {
		var cached []byte
		db := s.db.WithContext(c.Request.Context())
		if err := db.Table("attachment_thumbnails").Select("png").Where("attachment_id = ?", item.ID).Row().Scan(&cached); err == nil {
			c.Data(200, "image/png", cached)
			return
		}
	}
	output, err := renderThumbnail(c.Request.Context(), file, width)
	if err != nil {
		fail(c, 404, "thumbnail unavailable")
		return
	}
	c.Data(200, "image/png", output)
}

var errThumbnailImage = errors.New("cannot render attachment image")

func renderThumbnail(ctx context.Context, file *os.File, width int) ([]byte, error) {
	input := contextReader{ctx, file}
	info, _, err := image.DecodeConfig(input)
	if err != nil || info.Width <= 0 || info.Height <= 0 || int64(info.Width)*int64(info.Height) > 16_000_000 {
		return nil, errThumbnailImage
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	source, _, err := image.Decode(input)
	if err != nil {
		return nil, errThumbnailImage
	}
	width = min(width, info.Width)
	height := max(1, info.Height*width/info.Width)
	if height > 1024 {
		width = max(1, width*1024/height)
		height = 1024
	}
	target := image.NewNRGBA(image.Rect(0, 0, width, height))
	bounds := source.Bounds()
	for y := 0; y < height; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for x := 0; x < width; x++ {
			target.Set(x, y, source.At(bounds.Min.X+x*info.Width/width, bounds.Min.Y+y*info.Height/height))
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, target); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (s *Server) prepareThumbnail(tx *gorm.DB, id string) (string, error) {
	var item attachment
	err := tx.Take(&item, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	file, err := s.files.Open(item.ID)
	if err != nil {
		return "attachment_unavailable", nil
	}
	defer file.Close()
	work, cancel := context.WithTimeout(tx.Statement.Context, 8*time.Second)
	defer cancel()
	output, err := renderThumbnail(work, file, 512)
	if err != nil {
		if ctxErr := tx.Statement.Context.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if work.Err() != nil {
			return "thumbnail_timeout", nil
		}
		return "thumbnail_render_failed", nil
	}
	return "", tx.Exec(`INSERT INTO attachment_thumbnails (attachment_id, png) VALUES (?, ?)
		ON DUPLICATE KEY UPDATE png = attachment_thumbnails.png`, item.ID, output).Error
}
