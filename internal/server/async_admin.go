package server

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type dailyUsageCount struct {
	Date        string `json:"date"`
	RuntimeType string `json:"runtimeType"`
	Kind        string `json:"kind"`
	Count       uint64 `json:"count"`
}

func (s *Server) usageAsyncDaily(c *gin.Context) {
	today := clock().Format(time.DateOnly)
	to, err := time.Parse(time.DateOnly, c.DefaultQuery("to", today))
	if err != nil {
		fail(c, http.StatusUnprocessableEntity, "invalid end date")
		return
	}
	from, err := time.Parse(time.DateOnly, c.DefaultQuery("from", to.AddDate(0, 0, -29).Format(time.DateOnly)))
	if err != nil || from.After(to) || !from.AddDate(0, 0, 366).After(to) {
		fail(c, http.StatusUnprocessableEntity, "invalid date range")
		return
	}
	counts := []dailyUsageCount{}
	db := s.db.WithContext(c.Request.Context())
	if err := db.Table("usage_daily_counts").
		Select("DATE_FORMAT(day, '%Y-%m-%d') AS date, runtime_type, kind, SUM(event_count) AS count").
		Where("day >= ? AND day <= ?", from.Format(time.DateOnly), to.Format(time.DateOnly)).
		Group("day, runtime_type, kind").Order("day, runtime_type, kind").Scan(&counts).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"from": from.Format(time.DateOnly), "to": to.Format(time.DateOnly), "timezone": "UTC",
		"rows": counts, "enabled": s.config.RabbitMQURL != "", "serverTime": nowISO()})
}

func (s *Server) deadJobs(c *gin.Context) {
	limit, ok := intParam(c, "limit", 50, 1, 100)
	if !ok {
		return
	}
	jobs := []asyncJob{}
	if err := s.db.WithContext(c.Request.Context()).Where("status = ?", "dead").
		Order("updated_at DESC, id DESC").Limit(int(limit)).Find(&jobs).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"jobs": jobs, "serverTime": nowISO()})
}

func (s *Server) replayJob(c *gin.Context) {
	id := c.Param("event")
	if !validAsyncJobID(id) {
		fail(c, http.StatusUnprocessableEntity, "invalid eventId")
		return
	}
	db := s.db.WithContext(c.Request.Context())
	update := db.Model(&asyncJob{}).Where("id = ? AND status = ?", id, "dead").Updates(map[string]any{
		"status": "pending", "attempts": 0, "available_at": clock(), "last_error": "", "replays": gorm.Expr("replays + 1"),
	})
	if update.Error != nil {
		s.databaseError(c, update.Error)
		return
	}
	if update.RowsAffected == 0 {
		var existing asyncJob
		err := db.Select("id").Take(&existing, "id = ?", id).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			fail(c, http.StatusNotFound, "async job not found")
		case err != nil:
			s.databaseError(c, err)
		default:
			fail(c, http.StatusConflict, "only dead jobs can be replayed")
		}
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"eventId": id, "status": "pending", "serverTime": nowISO()})
}

func (s *Server) asyncJobStatus(c *gin.Context) {
	id := c.Param("event")
	if !validAsyncJobID(id) {
		fail(c, http.StatusUnprocessableEntity, "invalid eventId")
		return
	}
	var job asyncJob
	err := s.db.WithContext(c.Request.Context()).Take(&job, "id = ?", id).Error
	if s.resourceResult(c, err, "async job") {
		c.JSON(http.StatusOK, gin.H{"job": job, "serverTime": nowISO()})
	}
}
