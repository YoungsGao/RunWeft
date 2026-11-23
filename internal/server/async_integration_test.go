package server

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"mime/multipart"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"
)

func TestRabbitMQUsageAndThumbnailRecovery(t *testing.T) {
	address := os.Getenv("AA_TEST_RABBITMQ_URL")
	if address == "" {
		t.Skip("set AA_TEST_RABBITMQ_URL for the real broker test")
	}
	broker, err := url.Parse(address)
	if err != nil {
		t.Fatal("invalid test broker URL")
	}
	link := newFaultLink(t, broker.Host)
	link.disconnect(true)
	broker.Host = link.listener.Addr().String()
	a := newTestAppConfigured(t, true, func(config *Config) { config.RabbitMQURL = broker.String() })
	owner := a.signup(t, "async-owner@example.org")
	member := a.signup(t, "async-member@example.org")
	a.json("GET", "/health/ready", "", nil).expect(t, 200, nil)
	a.json("GET", "/admin/jobs/dead", member.AccessToken, nil).expect(t, 403, nil)
	a.json("GET", "/admin/usage/async-daily", "", nil).expect(t, 401, nil)
	row := session{UserID: owner.UserID, RuntimeType: "codex"}
	entryID := func(kind, key string) string {
		return encodedFingerprint([]string{row.UserID, row.ID, kind, key})
	}
	job := func(id string) asyncJob {
		t.Helper()
		var result asyncJob
		if err := a.db.Take(&result, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		return result
	}
	record := func(key string) {
		t.Helper()
		if err := a.db.Transaction(func(tx *gorm.DB) error {
			return a.recordUsage(tx, row, "message_sent", key, "")
		}); err != nil {
			t.Fatal(err)
		}
	}
	record("first")
	record("first")
	first := entryID("message_sent", "first")
	if job(first).Status != "pending" {
		t.Fatal("outbox did not retain the event during outage")
	}
	if err := a.db.Create(&usageEntry{
		ID: entryID("session_viewed", "historical"), UserID: owner.UserID, Kind: "session_viewed", RuntimeType: "codex", CreatedAt: clock(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	rolledBack := errors.New("test rollback")
	err = a.db.Transaction(func(tx *gorm.DB) error {
		if err := a.recordUsage(tx, row, "message_sent", "rollback", ""); err != nil {
			return err
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) || !errors.Is(a.db.Take(&asyncJob{}, "id = ?", entryID("message_sent", "rollback")).Error, gorm.ErrRecordNotFound) {
		t.Fatal("outbox row escaped rollback")
	}
	link.disconnect(false)
	awaitAsync(t, "first event and historical backfill", func() bool {
		var historical asyncJob
		return job(first).Status == "done" &&
			a.db.Take(&historical, "id = ?", entryID("session_viewed", "historical")).Error == nil && historical.Status == "done"
	})

	// Leave a confirmed persistent delivery in the durable RabbitMQ queue,
	// then restart the broker while the application cannot consume it.
	link.disconnect(true)
	record("restart")
	restartID := entryID("message_sent", "restart")
	conn, channel := asyncTestChannel(t, address)
	sent, err := a.dispatchAsyncJob(context.Background(), func(ctx context.Context, id string) error {
		if id != restartID {
			t.Fatalf("unexpected outbox id %s", id)
		}
		return publishAsyncTestMessage(ctx, channel, id)
	})
	if !sent || err != nil {
		t.Fatalf("could not publish a persistent message: %v", err)
	}
	_ = conn.Close()
	if container := os.Getenv("AA_TEST_RABBIT_RESTART_CONTAINER"); container != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", "restart", container)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restart test RabbitMQ: %v %s", err, output)
		}
	}
	conn, channel = asyncTestChannel(t, address)
	queue, err := channel.QueueInspect(asyncQueue)
	if err != nil || queue.Messages < 1 {
		t.Fatalf("confirmed delivery missing after reconnect: %v", err)
	}
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := publishAsyncTestMessage(ctx, channel, restartID)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	link.disconnect(false)
	awaitAsync(t, "reconnected broker delivery and duplicates", func() bool {
		queue, err := channel.QueueInspect(asyncQueue)
		return err == nil && queue.Messages == 0 && job(restartID).Status == "done"
	})
	_ = conn.Close()
	var report struct{ Rows []dailyUsageCount }
	a.json("GET", "/admin/usage/async-daily", owner.AccessToken, nil).expect(t, 200, &report)
	counts := map[string]uint64{}
	for _, row := range report.Rows {
		counts[row.Kind] += row.Count
	}
	if counts["message_sent"] != 2 || counts["session_viewed"] != 1 {
		t.Fatalf("incorrect async counts: %v", counts)
	}

	device := a.enroll(t, owner.AccessToken)
	a.ingest(t, device, inputNotice("session.meta.upsert", sessionInput("ss-async", "codex", "codex", "/workspace")))
	link.disconnect(true)
	var picture, body bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 640, 320))); err != nil {
		t.Fatal(err)
	}
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("files", "image.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(picture.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	var upload struct{ Attachments []struct{ FileID string } }
	a.send("POST", "/sessions/ss-async/attachments", "Bearer "+owner.AccessToken, form.FormDataContentType(), body.Bytes()).expect(t, 200, &upload)
	if len(upload.Attachments) != 1 {
		t.Fatal("missing uploaded image")
	}
	fileID := upload.Attachments[0].FileID
	thumbID := thumbnailJobID(fileID)
	thumbURL := "/sessions/ss-async/attachments/" + fileID + "/thumb?w=512"
	originalThumb := a.json("GET", thumbURL, owner.AccessToken, nil)
	originalThumb.expect(t, 200, nil)
	imageConfig, err := png.DecodeConfig(bytes.NewReader(originalThumb.body))
	if err != nil || imageConfig.Width != 512 || imageConfig.Height != 256 {
		t.Fatalf("unexpected fallback thumbnail: %v %v", imageConfig, err)
	}
	if err := a.files.Rename(fileID, fileID+".hidden"); err != nil {
		t.Fatal(err)
	}
	link.disconnect(false)
	awaitAsync(t, "thumbnail retry exhaustion", func() bool { return job(thumbID).Status == "dead" })
	var dead struct{ Jobs []asyncJob }
	a.json("GET", "/admin/jobs/dead", owner.AccessToken, nil).expect(t, 200, &dead)
	if len(dead.Jobs) != 1 || dead.Jobs[0].ID != thumbID || dead.Jobs[0].Attempts != 3 || dead.Jobs[0].LastError != "attachment_unavailable" {
		t.Fatalf("unexpected dead letters: %+v", dead.Jobs)
	}
	replayURL := "/admin/jobs/" + thumbID + "/replay"
	a.json("POST", replayURL, member.AccessToken, nil).expect(t, 403, nil)
	if err := a.files.Rename(fileID+".hidden", fileID); err != nil {
		t.Fatal(err)
	}
	a.json("POST", replayURL, owner.AccessToken, nil).expect(t, 202, nil)
	a.json("POST", replayURL, owner.AccessToken, nil).expect(t, 409, nil)
	awaitAsync(t, "replayed thumbnail", func() bool { return job(thumbID).Status == "done" })
	var status struct{ Job asyncJob }
	a.json("GET", "/admin/jobs/"+thumbID, owner.AccessToken, nil).expect(t, 200, &status)
	var saved []byte
	if err := a.db.Table("attachment_thumbnails").Select("png").Where("attachment_id = ?", fileID).Row().Scan(&saved); err != nil {
		t.Fatal(err)
	}
	result := a.json("GET", thumbURL, owner.AccessToken, nil)
	result.expect(t, 200, nil)
	if !bytes.Equal(originalThumb.body, saved) || !bytes.Equal(result.body, saved) || status.Job.Status != "done" || status.Job.Replays != 1 {
		t.Fatal("replayed thumbnail did not match the existing wire response")
	}
}

func awaitAsync(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func asyncTestChannel(t *testing.T, address string) (*amqp.Connection, *amqp.Channel) {
	t.Helper()
	var conn *amqp.Connection
	awaitAsync(t, "RabbitMQ handshake", func() bool {
		var err error
		conn, err = amqp.DialConfig(address, amqp.Config{Dial: amqp.DefaultDial(3 * time.Second)})
		return err == nil
	})
	t.Cleanup(func() { _ = conn.Close() })
	channel, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	if err := channel.Confirm(false); err != nil {
		t.Fatal(err)
	}
	return conn, channel
}

func publishAsyncTestMessage(ctx context.Context, ch *amqp.Channel, id string) error {
	confirm, err := ch.PublishWithDeferredConfirmWithContext(ctx, "", asyncQueue, false, false,
		amqp.Publishing{MessageId: id, DeliveryMode: amqp.Persistent, Body: []byte(id)})
	if err != nil {
		return err
	}
	ok, err := confirm.WaitContext(ctx)
	if err == nil && !ok {
		return errors.New("test message was not confirmed")
	}
	return err
}
