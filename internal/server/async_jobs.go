package server

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	jobUsage        = "usage"
	jobThumbnail    = "thumbnail"
	jobMaxAttempts  = 3
	asyncQueue      = "agents-anywhere.jobs.v1"
	jobDeliveryWait = 45 * time.Second
)

type asyncJob struct {
	ID          string    `json:"eventId"`
	UserID      string    `json:"-"`
	Kind        string    `json:"kind"`
	SubjectID   string    `json:"subjectId"`
	Status      string    `json:"status"`
	Attempts    int       `json:"attempts"`
	Replays     int       `json:"replays"`
	AvailableAt time.Time `json:"availableAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	LastError   string    `json:"lastError"`
}

func validateRabbitMQURL(value string) error {
	if value == "" {
		return nil
	}
	if _, err := amqp.ParseURI(value); err != nil {
		return errors.New("AA_RABBITMQ_URL must be a valid amqp:// or amqps:// URL")
	}
	return nil
}

func enqueueAsyncJob(tx *gorm.DB, id, owner, kind, subject string) error {
	job := asyncJob{ID: id, UserID: owner, Kind: kind, SubjectID: subject, Status: "pending", AvailableAt: clock()}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&job).Error
}

// Historical rows precede the outbox. Page by primary key once at startup.
// New rows are enqueued in their business transaction, including during this scan.
func (s *Server) seedUsageJobs(ctx context.Context, cursor *string) (bool, error) {
	var rows []usageEntry
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Select("id", "user_id").Where("id > ?", *cursor).Order("id").Limit(128).Find(&rows).Error; err != nil {
			return err
		}
		jobs := make([]asyncJob, 0, len(rows))
		now := clock()
		for _, entry := range rows {
			jobs = append(jobs, asyncJob{ID: entry.ID, UserID: entry.UserID, Kind: jobUsage, SubjectID: entry.ID, Status: "pending", AvailableAt: now})
		}
		if len(jobs) == 0 {
			return nil
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&jobs).Error
	})
	if err == nil && len(rows) != 0 {
		*cursor = rows[len(rows)-1].ID
	}
	return len(rows) < 128, err
}

func (s *Server) runAsyncJobs() {
	var cursor string
	seeded := false
	for s.workerCtx.Err() == nil {
		if err := s.asyncSession(&cursor, &seeded); err != nil && s.workerCtx.Err() == nil {
			// Broker errors may contain connection parameters. Log a fixed message.
			s.log.Warn("async job worker disconnected; will retry")
		}
		select {
		case <-s.workerCtx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Server) asyncSession(cursor *string, seeded *bool) error {
	ctx := s.workerCtx
	var socket net.Conn
	var stop func() bool
	broker, err := amqp.DialConfig(s.config.RabbitMQURL, amqp.Config{
		Heartbeat: 10 * time.Second,
		Dial: func(network, address string) (net.Conn, error) {
			result, err := (&net.Dialer{Timeout: 4 * time.Second}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			socket = result
			stop = context.AfterFunc(ctx, func() { _ = result.Close() })
			_ = socket.SetDeadline(time.Now().Add(5 * time.Second))
			return socket, nil
		},
	})
	if socket != nil {
		defer socket.Close()
		defer stop()
	}
	if err != nil {
		return err
	}
	// Bound the topology/consumer RPCs after the AMQP handshake.
	_ = socket.SetDeadline(time.Now().Add(5 * time.Second))
	ch, err := broker.Channel()
	if err != nil {
		return err
	}
	if _, err = ch.QueueDeclare(asyncQueue, true, false, false, false, amqp.Table{
		"x-queue-type": "quorum", "x-max-length": int32(4096), "x-overflow": "reject-publish",
	}); err != nil {
		return err
	}
	if err = ch.Qos(4, 0, false); err != nil {
		return err
	}
	if err = ch.Confirm(false); err != nil {
		return err
	}
	returned := ch.NotifyReturn(make(chan amqp.Return, 1))
	deliveries, err := ch.Consume(asyncQueue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	_ = socket.SetDeadline(time.Time{})
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-deliveries:
			if !ok {
				return errors.New("async delivery channel closed")
			}
			work, cancel := context.WithTimeout(ctx, 12*time.Second)
			err := s.consumeAsyncJob(work, msg)
			cancel()
			if err != nil {
				return err
			}
		case <-tick.C:
			if !*seeded {
				work, cancel := context.WithTimeout(ctx, 4*time.Second)
				*seeded, err = s.seedUsageJobs(work, cursor)
				cancel()
				if err != nil {
					return err
				}
			}
			for range 8 {
				sent, err := s.dispatchAsyncJob(ctx, func(work context.Context, id string) error {
					_ = socket.SetWriteDeadline(time.Now().Add(3 * time.Second))
					defer socket.SetWriteDeadline(time.Time{})
					confirm, err := ch.PublishWithDeferredConfirmWithContext(work, "", asyncQueue, true, false,
						amqp.Publishing{MessageId: id, DeliveryMode: amqp.Persistent, Body: []byte(id)})
					if err != nil {
						return err
					}
					accepted, err := confirm.WaitContext(work)
					if err != nil || !accepted {
						return errors.New("async publish was not confirmed")
					}
					// AMQP sends a mandatory return before the publisher confirm.
					select {
					case <-returned:
						return errors.New("async publish was unroutable")
					default:
						return nil
					}
				})
				if err != nil {
					return err
				}
				if !sent {
					break
				}
			}
		}
	}
}

func (s *Server) dispatchAsyncJob(ctx context.Context, send func(context.Context, string) error) (bool, error) {
	work, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var job asyncJob
	err := s.db.WithContext(work).Transaction(func(tx *gorm.DB) error {
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("status IN ? AND available_at <= ?", []string{"pending", "sent"}, clock()).
			Order("available_at, id").Take(&job).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		publish, cancel := context.WithTimeout(work, 3*time.Second)
		defer cancel()
		if err := send(publish, job.ID); err != nil {
			return err
		}
		return tx.Model(&job).Updates(map[string]any{"status": "sent", "available_at": clock().Add(jobDeliveryWait)}).Error
	})
	return job.ID != "" && err == nil, err
}

func (s *Server) consumeAsyncJob(ctx context.Context, msg amqp.Delivery) error {
	id := msg.MessageId
	if validAsyncJobID(id) && string(msg.Body) == id {
		if err := s.applyAsyncJob(ctx, id); err != nil {
			// Leave it unacked and reconnect. The database remains authoritative.
			return err
		}
	}
	return msg.Ack(false)
}

func validAsyncJobID(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (s *Server) applyAsyncJob(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job asyncJob
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&job, "id = ?", id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil || job.Status != "sent" {
			return err
		}
		var failure string
		switch job.Kind {
		case jobUsage:
			err = aggregateUsageEvent(tx, job)
		case jobThumbnail:
			failure, err = s.prepareThumbnail(tx, job.SubjectID)
		default:
			failure = "unknown_kind"
		}
		if err != nil {
			return err
		}
		next := map[string]any{"status": "done", "last_error": "", "available_at": clock()}
		if failure != "" {
			job.Attempts++
			next["status"], next["attempts"], next["last_error"] = "pending", job.Attempts, failure
			switch job.Attempts {
			case 1:
				next["available_at"] = clock().Add(2 * time.Second)
			case 2:
				next["available_at"] = clock().Add(10 * time.Second)
			default:
				next["status"] = "dead"
			}
		}
		return tx.Model(&job).Updates(next).Error
	})
}

func aggregateUsageEvent(tx *gorm.DB, job asyncJob) error {
	// The job row is the receipt. The increment and its "done" state
	// commit together, before RabbitMQ receives the consumer ACK.
	return tx.Exec(`INSERT INTO usage_daily_counts (day, runtime_type, kind, user_id, event_count)
		SELECT DATE(created_at), runtime_type, kind, user_id, 1 FROM usage_entries WHERE id = ? AND user_id = ?
		ON DUPLICATE KEY UPDATE event_count = usage_daily_counts.event_count + 1`, job.SubjectID, job.UserID).Error
}

func thumbnailJobID(id string) string {
	return digest(jobThumbnail + ":" + id)
}
