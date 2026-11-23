package server

import (
	"context"
	"sort"
	"strconv"
	"time"
	_ "time/tzdata"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type usageEntry struct {
	ID          string
	UserID      string
	ConnectorID string
	SessionID   string
	RuntimeType string
	Kind        string
	Outcome     string
	DurationMS  *int64 `gorm:"column:duration_ms"`
	CreatedAt   time.Time
}

func (s *Server) recordUsage(tx *gorm.DB, row session, kind, key, outcome string) error {
	return s.recordUsageDuration(tx, row, kind, key, outcome, nil)
}

func (s *Server) recordUsageDuration(tx *gorm.DB, row session, kind, key, outcome string, duration *int64) error {
	entry := usageEntry{ID: encodedFingerprint([]string{row.UserID, row.ID, kind, key}), UserID: row.UserID, ConnectorID: row.ConnectorID,
		SessionID: row.ID, RuntimeType: row.RuntimeType, Kind: kind, Outcome: outcome, DurationMS: duration, CreatedAt: clock()}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&entry).Error; err != nil {
		return err
	}
	if s.config.RabbitMQURL != "" {
		return enqueueAsyncJob(tx, entry.ID, entry.UserID, jobUsage, entry.ID)
	}
	return nil
}

func (s *Server) usageObservation(ctx context.Context, row session, kind, key, outcome string, value *int64) {
	work, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()
	_ = s.db.WithContext(work).Transaction(func(tx *gorm.DB) error {
		return s.recordUsageDuration(tx, row, kind, key, outcome, value)
	})
}

func (s *Server) recordSessionView(ctx context.Context, row session) {
	bucket := strconv.FormatInt(clock().Unix()/300, 10)
	s.usageObservation(ctx, row, "session_viewed", bucket, "", nil)
}

func (s *Server) recordApprovalNotice(ctx context.Context, row session, notice map[string]any) {
	if jsonText(notice["status"]) != "open" || objectValue(objectValue(notice["context"])["approvalSource"]) == nil {
		return
	}
	id := jsonText(notice["noticeId"])
	if id != "" {
		s.usageObservation(ctx, row, "approval_requested", id, "", nil)
	}
}

func (s *Server) usageLive(c *gin.Context) {
	db := s.db.WithContext(c.Request.Context())
	var links []device
	if err := db.Select("id").Where("deleted_at IS NULL").Find(&links).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	online := 0
	for _, d := range links {
		if s.hub.Online(d.ID) {
			online++
		}
	}
	var active, running int64
	if err := db.Model(&usageEntry{}).Where("created_at >= ?", clock().Add(-15*time.Minute)).Distinct("user_id").Count(&active).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	if err := db.Model(&runClaim{}).Where("status = 'accepted'").Count(&running).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	c.JSON(200, gin.H{"onlineConnectors": online, "totalConnectors": len(links), "runningTurns": running, "activeUsers15m": active, "serverTime": nowISO()})
}

type usageTotals struct {
	users                                             map[string]bool
	viewed, written                                   map[string]bool
	perUser                                           map[string]int
	online                                            map[string]bool
	messages, created, sessions, turns, failed, views int
	approvals, resolved, runtimeErrors                int
	turnDurations, approvalDurations                  []int64
}

func (x *usageTotals) add(entry usageEntry) {
	if x.users == nil {
		x.users = map[string]bool{}
	}
	x.users[entry.UserID] = true
	switch entry.Kind {
	case "user_created":
		x.created++
	case "message_sent":
		x.messages++
		if x.written == nil {
			x.written = map[string]bool{}
		}
		x.written[entry.SessionID] = true
		if x.perUser == nil {
			x.perUser = map[string]int{}
		}
		x.perUser[entry.UserID]++
	case "session_created":
		x.sessions++
	case "session_viewed":
		x.views++
		if x.viewed == nil {
			x.viewed = map[string]bool{}
		}
		x.viewed[entry.SessionID] = true
	case "connector_online":
		if x.online == nil {
			x.online = map[string]bool{}
		}
		x.online[entry.ConnectorID] = true
	case "approval_requested":
		x.approvals++
	case "approval_resolved":
		x.resolved++
		if entry.DurationMS != nil {
			x.approvalDurations = append(x.approvalDurations, *entry.DurationMS)
		}
	case "runtime_error":
		x.runtimeErrors++
	case "turn_ended":
		x.turns++
		if entry.Outcome == "failed" || entry.Outcome == "error" {
			x.failed++
		}
		if entry.Outcome == "completed" && entry.DurationMS != nil {
			x.turnDurations = append(x.turnDurations, *entry.DurationMS)
		}
	}
}

func (x *usageTotals) view() gin.H {
	readonly := 0
	for id := range x.viewed {
		if !x.written[id] {
			readonly++
		}
	}
	return gin.H{"activeUsers": len(x.users), "newUsers": x.created, "messages": x.messages, "sessions": x.sessions,
		"turns": x.turns, "turnsFailed": x.failed, "sessionViews": x.views, "sessionsViewed": len(x.viewed), "sessionsReadOnly": readonly,
		"approvalsRequested": x.approvals, "approvalsResolved": x.resolved, "runtimeErrors": x.runtimeErrors, "connectorsOnline": len(x.online)}
}

func durationPercentiles(samples []int64) gin.H {
	result := gin.H{"p50": nil, "p90": nil, "p99": nil, "samples": len(samples)}
	if len(samples) == 0 {
		return result
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	for name, quantile := range map[string]int{"p50": 50, "p90": 90, "p99": 99} {
		result[name] = samples[(len(samples)*quantile+99)/100-1]
	}
	return result
}

func rollingUsage(day time.Time, days int, activity map[string]*usageTotals) int {
	actors := map[string]bool{}
	for offset := 0; offset < days; offset++ {
		item := activity[day.AddDate(0, 0, -offset).Format(time.DateOnly)]
		if item != nil {
			for id := range item.users {
				actors[id] = true
			}
		}
	}
	return len(actors)
}

func (s *Server) usageReport(c *gin.Context) {
	zone := c.DefaultQuery("tz", "UTC")
	loc, err := time.LoadLocation(zone)
	if err != nil || zone == "Local" {
		fail(c, 422, "unknown time zone")
		return
	}
	today := clock().In(loc).Format(time.DateOnly)
	to, err := time.ParseInLocation(time.DateOnly, c.DefaultQuery("to", today), loc)
	if err != nil {
		fail(c, 422, "invalid end date")
		return
	}
	from, err := time.ParseInLocation(time.DateOnly, c.DefaultQuery("from", to.AddDate(0, 0, -29).Format(time.DateOnly)), loc)
	if err != nil || from.After(to) || !from.AddDate(0, 0, 366).After(to) {
		fail(c, 422, "invalid date range")
		return
	}
	end := to.AddDate(0, 0, 1)
	todayStart, _ := time.ParseInLocation(time.DateOnly, today, loc)
	activityEnd := end.AddDate(0, 0, 30)
	if nextDay := todayStart.AddDate(0, 0, 1); nextDay.Before(activityEnd) {
		activityEnd = nextDay
		if end.After(activityEnd) {
			activityEnd = end
		}
	}
	db := s.db.WithContext(c.Request.Context())
	rows, err := db.Model(&usageEntry{}).Where("created_at >= ? AND created_at < ?", from.AddDate(0, 0, -29).UTC(), activityEnd.UTC()).Order("created_at").Rows()
	if err != nil {
		s.databaseError(c, err)
		return
	}
	defer rows.Close()
	dailyTotals := map[string]*usageTotals{}
	runtimes := map[string]*usageTotals{}
	hourly := [24]usageTotals{}
	outcomes := map[string]int{}
	approvalOutcomes := map[string]int{}
	signups := map[string]time.Time{}
	total := usageTotals{}
	seen := 0
	for rows.Next() {
		seen++
		if seen > 500_000 {
			fail(c, 422, "usage range contains too many events")
			return
		}
		var entry usageEntry
		if err := db.ScanRows(rows, &entry); err != nil {
			s.databaseError(c, err)
			return
		}
		local := entry.CreatedAt.In(loc)
		key := local.Format(time.DateOnly)
		if dailyTotals[key] == nil {
			dailyTotals[key] = &usageTotals{}
		}
		dailyTotals[key].add(entry)
		if local.Before(from) || !local.Before(end) {
			continue
		}
		if entry.Kind == "user_created" {
			date, _ := time.ParseInLocation(time.DateOnly, key, loc)
			signups[entry.UserID] = date
		}
		hourly[local.Hour()].add(entry)
		total.add(entry)
		if entry.RuntimeType != "" {
			if runtimes[entry.RuntimeType] == nil {
				runtimes[entry.RuntimeType] = &usageTotals{}
			}
			runtimes[entry.RuntimeType].add(entry)
		}
		if entry.Kind == "turn_ended" {
			outcomes[entry.Outcome]++
		}
		if entry.Kind == "approval_resolved" {
			approvalOutcomes[entry.Outcome]++
		}
	}
	if err := rows.Err(); err != nil {
		s.databaseError(c, err)
		return
	}
	_ = rows.Close()
	var accounts int64
	if err := db.Model(&user{}).Count(&accounts).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	var links []device
	if err := db.Select("id, device_os, last_seen_at, created_at, deleted_at").Where("created_at < ?", end.UTC()).Find(&links).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	daily := []gin.H{}
	inventory := []gin.H{}
	var dailyUsers int
	for date := from; date.Before(end); date = date.AddDate(0, 0, 1) {
		key := date.Format(time.DateOnly)
		item := dailyTotals[key]
		if item == nil {
			item = &usageTotals{}
		}
		view := item.view()
		view["date"] = key
		view["wau"], view["mau"] = rollingUsage(date, 7, dailyTotals), rollingUsage(date, 30, dailyTotals)
		duration := durationPercentiles(item.turnDurations)
		view["turnDurationP50Ms"], view["turnDurationP90Ms"] = duration["p50"], duration["p90"]
		dayEnd := date.AddDate(0, 0, 1)
		connectors := 0
		for _, d := range links {
			if d.CreatedAt.Before(dayEnd) && (d.DeletedAt == nil || !d.DeletedAt.Before(dayEnd)) {
				connectors++
			}
		}
		inventory = append(inventory, gin.H{"date": key, "connectors": connectors})
		dailyUsers += len(item.users)
		daily = append(daily, view)
	}
	hours := make([]gin.H, 0, 24)
	for hour, item := range hourly {
		hours = append(hours, gin.H{"hour": hour, "messages": item.messages, "activeUsers": len(item.users)})
	}
	runtimeViews := []gin.H{}
	type runtimeReach struct {
		RuntimeType            string
		Configured, Discovered int
	}
	var reach []runtimeReach
	if err := db.Table("runtime_types").Select("runtime_types.runtime_type, COUNT(DISTINCT runtime_types.connector_id) AS discovered, " +
		"COUNT(DISTINCT IF(runtime_instances.sealed_config IS NOT NULL, runtime_instances.connector_id, NULL)) AS configured").
		Joins("JOIN devices ON devices.id = runtime_types.connector_id AND devices.deleted_at IS NULL").
		Joins("LEFT JOIN runtime_instances ON runtime_instances.connector_id = runtime_types.connector_id AND runtime_instances.runtime_type = runtime_types.runtime_type").
		Where("runtime_types.present = TRUE").Group("runtime_types.runtime_type").Scan(&reach).Error; err != nil {
		s.databaseError(c, err)
		return
	}
	registry := map[string]runtimeReach{}
	for _, entry := range reach {
		registry[entry.RuntimeType] = entry
		if runtimes[entry.RuntimeType] == nil {
			runtimes[entry.RuntimeType] = &usageTotals{}
		}
	}
	for runtime, item := range runtimes {
		view := item.view()
		view["runtimeType"], view["displayName"] = runtime, runtime
		view["turnDurationP50Ms"] = durationPercentiles(item.turnDurations)["p50"]
		view["configuredConnectors"], view["discoveredConnectors"] = registry[runtime].Configured, registry[runtime].Discovered
		runtimeViews = append(runtimeViews, view)
	}
	sort.Slice(runtimeViews, func(i, j int) bool {
		return jsonText(runtimeViews[i]["runtimeType"]) < jsonText(runtimeViews[j]["runtimeType"])
	})
	var dataSince *time.Time
	if err := db.Model(&usageEntry{}).Select("MIN(created_at)").Row().Scan(&dataSince); err != nil {
		s.databaseError(c, err)
		return
	}
	var first any
	if dataSince != nil {
		first = dataSince.UTC().Format(time.DateOnly)
	}
	turnDuration, approvalDuration := durationPercentiles(total.turnDurations), durationPercentiles(total.approvalDurations)
	osRows, devices, seen7, seen30, online := s.deviceUsage(links)
	summary := total.view()
	summary["totalUsers"], summary["totalConnectors"], summary["avgDau"] = accounts, devices, float64(dailyUsers)/float64(len(daily))
	summary["turnDurationMs"], summary["approvalWaitMs"], summary["turnFailureRate"] = turnDuration, approvalDuration, nil
	summary["wau"], summary["mau"], summary["connectorsOnline"] = rollingUsage(to, 7, dailyTotals), rollingUsage(to, 30, dailyTotals), online
	if total.turns > 0 {
		summary["turnFailureRate"] = float64(total.failed) / float64(total.turns)
	}
	segments, histogram := usageDistribution(total.perUser)
	c.JSON(200, gin.H{"range": gin.H{"fromDate": from.Format(time.DateOnly), "toDate": to.Format(time.DateOnly), "timezone": zone, "dataSince": first, "generatedAt": nowISO()},
		"summary": summary, "daily": daily, "hourOfDay": hours, "runtimes": runtimeViews,
		"users":   gin.H{"segments": segments, "messageHistogram": histogram, "retention": usageRetention(signups, dailyTotals, todayStart)},
		"devices": gin.H{"totalConnectors": devices, "connectorsSeen7d": seen7, "connectorsSeen30d": seen30, "byOs": osRows, "inventoryDaily": inventory, "inventoryAsOf": "live"},
		"quality": gin.H{"turnOutcomes": outcomeCounts(outcomes), "turnDurationMs": turnDuration, "approvalOutcomes": outcomeCounts(approvalOutcomes),
			"approvalWaitMs": approvalDuration, "runtimeErrors": total.runtimeErrors}, "serverTime": nowISO()})
}

func usageRetention(signups map[string]time.Time, activity map[string]*usageTotals, today time.Time) []gin.H {
	type cohort struct {
		week               time.Time
		members            int
		eligible, returned [3]int
	}
	weeks := map[string]*cohort{}
	for id, day := range signups {
		monday := day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
		key := monday.Format(time.DateOnly)
		if weeks[key] == nil {
			weeks[key] = &cohort{week: monday}
		}
		group := weeks[key]
		group.members++
		for i, delta := range []int{1, 7, 30} {
			followup := day.AddDate(0, 0, delta)
			if followup.After(today) {
				continue
			}
			group.eligible[i]++
			if stats := activity[followup.Format(time.DateOnly)]; stats != nil && stats.users[id] {
				group.returned[i]++
			}
		}
	}
	result := make([]gin.H, 0, len(weeks))
	for key, group := range weeks {
		view := gin.H{"cohortStart": key, "cohortEnd": group.week.AddDate(0, 0, 6).Format(time.DateOnly), "cohortSize": group.members}
		for i, name := range []string{"d1", "d7", "d30"} {
			view[name] = nil
			if group.eligible[i] > 0 {
				view[name] = float64(group.returned[i]) / float64(group.eligible[i])
			}
		}
		result = append(result, view)
	}
	sort.Slice(result, func(i, j int) bool { return jsonText(result[i]["cohortStart"]) < jsonText(result[j]["cohortStart"]) })
	return result
}

func outcomeCounts(counts map[string]int) []gin.H {
	out := make([]gin.H, 0, len(counts))
	for state, count := range counts {
		out = append(out, gin.H{"outcome": state, "count": count})
	}
	sort.Slice(out, func(i, j int) bool { return jsonText(out[i]["outcome"]) < jsonText(out[j]["outcome"]) })
	return out
}

func usageDistribution(users map[string]int) ([]gin.H, []gin.H) {
	light, medium, heavy := 0, 0, 0
	for _, count := range users {
		switch {
		case count <= 5:
			light++
		case count <= 30:
			medium++
		default:
			heavy++
		}
	}
	return []gin.H{{"segment": "light", "min": 1, "max": 5, "count": light}, {"segment": "medium", "min": 6, "max": 30, "count": medium},
			{"segment": "heavy", "min": 31, "max": nil, "count": heavy}},
		[]gin.H{{"label": "1–5", "min": 1, "max": 5, "count": light}, {"label": "6–30", "min": 6, "max": 30, "count": medium},
			{"label": "31+", "min": 31, "max": nil, "count": heavy}}
}

func (s *Server) deviceUsage(links []device) ([]gin.H, int, int, int, int) {
	type counts struct{ total, online int }
	byOS := map[string]counts{}
	now := clock()
	total, seen7, seen30, online := 0, 0, 0, 0
	for _, d := range links {
		if d.DeletedAt != nil {
			continue
		}
		total++
		label := ptrText(d.DeviceOS)
		if label == "" {
			label = "unknown"
		}
		value := byOS[label]
		value.total++
		if d.LastSeenAt != nil && d.LastSeenAt.After(now.AddDate(0, 0, -30)) {
			seen30++
			if d.LastSeenAt.After(now.AddDate(0, 0, -7)) {
				seen7++
			}
		}
		if s.hub.Online(d.ID) {
			online++
			value.online++
		}
		byOS[label] = value
	}
	views := make([]gin.H, 0, len(byOS))
	for os, value := range byOS {
		views = append(views, gin.H{"os": os, "connectors": value.total, "connectorsOnline": value.online})
	}
	sort.Slice(views, func(i, j int) bool { return jsonText(views[i]["os"]) < jsonText(views[j]["os"]) })
	return views, total, seen7, seen30, online
}
