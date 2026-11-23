package server

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type instanceValue struct {
	Name string `gorm:"primaryKey"`
	Body []byte
}

func readInstance(db *gorm.DB, name string, target any) error {
	var item instanceValue
	err := db.Take(&item, "name = ?", name).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(item.Body, target)
}

func putInstance(db *gorm.DB, name string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&instanceValue{Name: name, Body: body}).Error
}

func requireAdmin(c *gin.Context) {
	if caller(c).Role != "admin" {
		fail(c, 403, "administrator required")
		return
	}
	noCache(c)
	c.Next()
}

func (s *Server) registerAdminRoutes(api *gin.RouterGroup) {
	admin := api.Group("/admin", s.requireUser, requireAdmin)
	admin.GET("/settings", s.instanceSettings(false))
	admin.PATCH("/settings", s.instanceSettings(true))
	admin.GET("/users", s.adminUsers)
	admin.POST("/users", s.adminCreate)
	admin.PATCH("/users/:user", s.adminUpdate)
	admin.DELETE("/users/:user", s.adminDelete)
	admin.GET("/service", s.adminService)
	admin.GET("/usage/live", s.usageLive)
	admin.GET("/usage/report", s.usageReport)
	admin.GET("/usage/async-daily", s.usageAsyncDaily)
	admin.GET("/jobs/dead", s.deadJobs)
	admin.GET("/jobs/:event", s.asyncJobStatus)
	admin.POST("/jobs/:event/replay", s.replayJob)
	admin.GET("/announcement", s.adminAnnouncement(false))
	admin.PUT("/announcement", s.adminAnnouncement(true))
	api.GET("/announcement", s.publicAnnouncement)
	api.POST("/sessions/:session/shares", s.requireUser, s.createShare)
	api.GET("/public/shares/:share", s.getShare(false))
	api.GET("/public/shares/:share/attachments/:file", s.getShare(true))
}

func (s *Server) registrationOpen(db *gorm.DB) (bool, error) {
	open := s.config.RegistrationOpen
	err := readInstance(db, "registration_open", &open)
	return open, err
}

func (s *Server) instanceSettings(update bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		db := s.db.WithContext(c.Request.Context())
		if update {
			var input struct {
				RegistrationOpen      *bool                   `json:"registrationOpen"`
				OAuthRegistrationOpen bool                    `json:"oauthRegistrationOpen"`
				PasswordResetEnabled  bool                    `json:"passwordResetEnabled"`
				OAuth                 *struct{ Enabled bool } `json:"oauth"`
				Email                 *struct{ Enabled bool } `json:"email"`
			}
			if !jsonBody(c, &input) {
				return
			}
			if input.OAuthRegistrationOpen || input.PasswordResetEnabled || (input.OAuth != nil && input.OAuth.Enabled) || (input.Email != nil && input.Email.Enabled) {
				fail(c, 422, "external identity and email delivery are unavailable")
				return
			}
			if input.RegistrationOpen != nil {
				if err := db.Transaction(func(tx *gorm.DB) error {
					if err := lockAdmin(tx, caller(c).ID); err != nil {
						return err
					}
					return putInstance(tx, "registration_open", *input.RegistrationOpen)
				}); err != nil {
					s.operationError(c, err, "settings")
					return
				}
			}
		}
		open, err := s.registrationOpen(db)
		if err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, gin.H{"registrationOpen": open, "oauthRegistrationOpen": false, "passwordResetEnabled": false,
			"oauth": nil, "email": gin.H{"enabled": false, "configured": false, "smtpPasswordSet": false}})
	}
}

func visibleAccount(u user) gin.H {
	return gin.H{"userId": u.ID, "email": u.Email, "emailVerified": false, "displayName": u.DisplayName, "role": u.Role,
		"disabled": u.Disabled, "serverTime": nowISO()}
}

func lockAdmin(tx *gorm.DB, actor string) error {
	var gate int
	if err := tx.Raw("SELECT id FROM bootstrap_lock WHERE id=1 FOR UPDATE").Row().Scan(&gate); err != nil {
		return err
	}
	var count int64
	err := tx.Model(&user{}).Where("id = ? AND role = 'admin' AND disabled = FALSE", actor).Count(&count).Error
	if err == nil && count != 1 {
		return problem(403, "admin_required", "administrator required")
	}
	return err
}

func (s *Server) adminUsers(c *gin.Context) {
	limit, ok := intParam(c, "limit", 1000, 1, 1000)
	if !ok {
		return
	}
	offset, ok := intParam(c, "offset", 0, 0, 2_000_000_000)
	if !ok {
		return
	}
	db := s.db.WithContext(c.Request.Context())
	var count int64
	var accounts []user
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&user{}).Count(&count).Error; err != nil {
			return err
		}
		return tx.Order("id").Offset(int(offset)).Limit(int(limit)).Find(&accounts).Error
	}, readSnapshot)
	if err != nil {
		s.databaseError(c, err)
		return
	}
	views := make([]gin.H, 0, len(accounts))
	for _, u := range accounts {
		views = append(views, visibleAccount(u))
	}
	c.JSON(200, gin.H{"users": views, "total": count, "serverTime": nowISO()})
}

func validAdminName(name string) bool {
	return strings.TrimSpace(name) != "" && utf8.RuneCountInString(name) <= 64 && strings.IndexFunc(name, func(r rune) bool { return r < 32 }) < 0
}

func (s *Server) adminCreate(c *gin.Context) {
	var input struct {
		credentials
		Role string `json:"role"`
	}
	input.Role = "member"
	if !jsonBody(c, &input) {
		return
	}
	email, ok := readEmail(c, input.Email)
	if !ok {
		return
	}
	if !validAdminName(input.DisplayName) || (input.Role != "admin" && input.Role != "member") {
		fail(c, 422, "invalid display name or role")
		return
	}
	salt, hash, err := s.makePassword(input.credentials)
	if err != nil {
		fail(c, 422, err.Error())
		return
	}
	u := user{ID: randomToken("usr_", 12), Email: email, DisplayName: strings.TrimSpace(input.DisplayName), Role: input.Role, PasswordSalt: salt, PasswordHash: hash}
	err = s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockAdmin(tx, caller(c).ID); err != nil {
			return err
		}
		if err := tx.Create(&u).Error; err != nil {
			return err
		}
		return s.recordUsage(tx, session{UserID: u.ID}, "user_created", u.ID, "")
	})
	if duplicate(err) {
		fail(c, 409, "email is already in use")
		return
	}
	if err != nil {
		s.operationError(c, err, "user")
		return
	}
	c.JSON(201, visibleAccount(u))
}

func (s *Server) adminUpdate(c *gin.Context) {
	var input struct {
		DisplayName *string `json:"displayName"`
		Role        *string `json:"role"`
		Disabled    *bool   `json:"disabled"`
		Password    *string `json:"password"`
		Verifier    *string `json:"passwordVerifier"`
		Salt        string  `json:"passwordSalt"`
	}
	if !jsonBody(c, &input) {
		return
	}
	actor, id := caller(c), c.Param("user")
	if id == actor.ID && ((input.Disabled != nil && *input.Disabled) || (input.Role != nil && *input.Role != actor.Role)) {
		fail(c, 409, "cannot disable yourself or change your own role")
		return
	}
	updates := map[string]any{}
	if input.DisplayName != nil {
		if !validAdminName(*input.DisplayName) {
			fail(c, 422, "invalid display name")
			return
		}
		updates["display_name"] = strings.TrimSpace(*input.DisplayName)
	}
	if input.Role != nil {
		if *input.Role != "admin" && *input.Role != "member" {
			fail(c, 422, "invalid role")
			return
		}
		updates["role"] = *input.Role
	}
	if input.Disabled != nil {
		updates["disabled"] = *input.Disabled
	}
	revoke := input.Disabled != nil && *input.Disabled
	if input.Password != nil || input.Verifier != nil {
		salt, hash, err := s.makePassword(credentials{Password: input.Password, Verifier: input.Verifier, Salt: input.Salt})
		if err != nil {
			fail(c, 422, err.Error())
			return
		}
		updates["password_salt"], updates["password_hash"], revoke = salt, hash, true
	}
	var u user
	var connectors []string
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockAdmin(tx, actor.ID); err != nil {
			return err
		}
		if err := tx.Take(&u, "id = ?", id).Error; err != nil {
			return err
		}
		if err := tx.Model(&u).UpdateColumns(updates).Error; err != nil {
			return err
		}
		if revoke {
			if err := tx.Where("user_id = ?", u.ID).Delete(&userToken{}).Error; err != nil {
				return err
			}
		}
		if input.Disabled != nil && *input.Disabled {
			if err := tx.Model(&device{}).Where("user_id = ?", u.ID).Pluck("id", &connectors).Error; err != nil {
				return err
			}
		}
		return tx.Take(&u, "id = ?", id).Error
	})
	if err != nil {
		s.operationError(c, err, "user")
		return
	}
	for _, connector := range connectors {
		s.hub.Disconnect(connector, "account disabled")
	}
	c.JSON(200, visibleAccount(u))
}

func (s *Server) adminDelete(c *gin.Context) {
	id, actor := c.Param("user"), caller(c).ID
	if id == actor {
		fail(c, 409, "cannot delete yourself")
		return
	}
	var connectors, files, transfers []string
	err := s.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := lockAdmin(tx, actor); err != nil {
			return err
		}
		var u user
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&u, "id = ?", id).Error; err != nil {
			return err
		}
		if err := tx.Model(&device{}).Where("user_id = ?", id).Pluck("id", &connectors).Error; err != nil {
			return err
		}
		if err := tx.Table("attachments").Joins("JOIN sessions ON sessions.id = attachments.session_id").Where("sessions.user_id = ?", id).Pluck("attachments.id", &files).Error; err != nil {
			return err
		}
		if err := tx.Model(&fileTransfer{}).Where("user_id = ?", id).Pluck("id", &transfers).Error; err != nil {
			return err
		}
		for _, table := range []string{"sessions", "projects", "usage_entries"} {
			if err := tx.Exec("DELETE FROM "+table+" WHERE user_id = ?", id).Error; err != nil {
				return err
			}
		}
		if len(connectors) > 0 {
			for _, table := range []string{"runtime_instances", "runtime_types", "session_inventory_scans"} {
				if err := tx.Exec("DELETE FROM "+table+" WHERE connector_id IN ?", connectors).Error; err != nil {
					return err
				}
			}
		}
		return tx.Delete(&u).Error
	})
	if err != nil {
		s.operationError(c, err, "user")
		return
	}
	for _, connector := range connectors {
		s.hub.Disconnect(connector, "account deleted")
	}
	for _, file := range append(files, transfers...) {
		_ = s.files.Remove(file)
	}
	c.Status(204)
}

func (s *Server) adminService(c *gin.Context) {
	c.JSON(200, gin.H{"endpoint": s.origin(c), "version": version, "database": "MySQL", "databasePath": nil,
		"databaseSchemaVersion": schemaVersion, "coordination": s.coordinationMode(), "instanceId": s.instanceID,
		"startedAt": iso(s.startedAt), "uptimeSeconds": int64(time.Since(s.startedAt).Seconds()), "serverTime": nowISO()})
}

type announcement struct {
	Enabled     bool    `json:"enabled"`
	Markdown    string  `json:"markdown"`
	PublishedAt *string `json:"publishedAt"`
}

func (s *Server) adminAnnouncement(update bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		var value announcement
		db := s.db.WithContext(c.Request.Context())
		if update {
			var input struct {
				Enabled  *bool   `json:"enabled"`
				Markdown *string `json:"markdown"`
			}
			if !jsonBody(c, &input) {
				return
			}
			if input.Enabled == nil || input.Markdown == nil || utf8.RuneCountInString(*input.Markdown) > 20000 ||
				(*input.Enabled && strings.TrimSpace(*input.Markdown) == "") {
				fail(c, 422, "invalid announcement")
				return
			}
			err := db.Transaction(func(tx *gorm.DB) error {
				if err := lockAdmin(tx, caller(c).ID); err != nil {
					return err
				}
				if err := readInstance(tx, "announcement", &value); err != nil {
					return err
				}
				if *input.Enabled && (!value.Enabled || value.Markdown != *input.Markdown || value.PublishedAt == nil) {
					now := nowISO()
					value.PublishedAt = &now
				}
				value.Enabled, value.Markdown = *input.Enabled, *input.Markdown
				if !value.Enabled {
					value.PublishedAt = nil
				}
				return putInstance(tx, "announcement", value)
			})
			if err != nil {
				s.operationError(c, err, "announcement")
				return
			}
		} else if err := readInstance(db, "announcement", &value); err != nil {
			s.databaseError(c, err)
			return
		}
		c.JSON(200, value)
	}
}

func (s *Server) publicAnnouncement(c *gin.Context) {
	noCache(c)
	var value announcement
	if err := readInstance(s.db.WithContext(c.Request.Context()), "announcement", &value); err != nil {
		s.databaseError(c, err)
		return
	}
	var published any
	if value.Enabled && value.PublishedAt != nil {
		published = gin.H{"markdown": value.Markdown, "publishedAt": value.PublishedAt}
	}
	c.JSON(200, gin.H{"announcement": published})
}
