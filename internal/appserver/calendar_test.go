package appserver

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/reminders"
)

// 日历：建（每周的、提前 10 分钟）→ 展开的每一次 → 只改其中一次 → 手机的提醒 → 系统日历同步（只读，改它 409）→ 删；不合规的 400。
func TestCalendarOverHTTP(t *testing.T) {
	ctx := t.Context()
	store, err := accounts.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	admin, _ := store.EnsureAdmin(ctx, accounts.Admin{Subject: "sub-owner", DisplayName: "主人", Person: "主人", GuestPerson: brain.SharedPerson})
	pair, _ := store.IssueTokens(ctx, admin.ID)
	events, err := calendar.OpenStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = events.Close() })
	service := calendar.NewService(events, calendar.Options{Location: time.UTC, Logger: quietLogger})
	handler, err := NewHandler(ctx, Options{Accounts: store, Spending: fakeSpending{}, DefaultCurrency: "JPY", MinAppVersion: "1.0.0",
		ProfileMaxChars: 10000, Calendar: service, Logger: quietLogger})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	f := fixture{server: server, store: store, admin: admin, adminKey: pair}
	key := pair.AccessToken
	start := time.Now().UTC().Truncate(time.Hour).Add(24 * time.Hour)
	weekday := []string{"SU", "MO", "TU", "WE", "TH", "FR", "SA"}[start.Weekday()]
	body := fmt.Sprintf(`{"title":"英语课","start":%q,"end":%q,"all_day":false,"rrule":"FREQ=WEEKLY;BYDAY=%s","alerts":[600],
		"alert_terminal":true,"alert_phone":true}`, start.Format(time.RFC3339), start.Add(time.Hour).Format(time.RFC3339), weekday)
	status, created := f.call(t, "POST", "/api/v1/calendar/events", key, body)
	if status != 201 || created["editable"] != true || created["source"] != "haro" {
		t.Fatalf("建：%d %v", status, created)
	}
	id := created["event_id"].(string)
	// 首页的摘要：今天的日程（每周的那个从明天开始，不算）；「今天」按 App 带的时区
	now := time.Now().UTC()
	dentist := fmt.Sprintf(`{"title":"看牙","start":%q,"end":%q,"all_day":false,"alerts":[],"alert_terminal":false,"alert_phone":false}`,
		now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	if status, body := f.call(t, "POST", "/api/v1/calendar/events", key, dentist); status != 201 {
		t.Fatalf("建今天的：%d %v", status, body)
	}
	remindersDB, err := reminders.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remindersDB.Close() })
	desk := calendar.ReminderDesk{Calendar: service, Scheduler: reminders.NewScheduler(remindersDB, brain.NewNoticeHub(), reminders.SchedulerOptions{Location: time.UTC}, quietLogger)}
	reminder, err := desk.Set(ctx, "主人", reminders.Request{Text: "该吃药了", After: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, event := f.call(t, "GET", "/api/v1/calendar/events/"+reminder.EventID, key, ""); event["origin"] != "reminder" || created["origin"] != "owner" {
		t.Errorf("怎么来的：提醒 %v、日程 %v", event["origin"], created["origin"])
	}
	status, overview := f.call(t, "GET", "/api/v1/me/overview?time_zone=UTC", key, "")
	if today, _ := overview["calendar"].(map[string]any); status != 200 || today["today_occurrences"] != float64(1) || today["today_reminders"] != float64(1) {
		t.Errorf("今天几个日程：%d %v", status, overview)
	}
	if _, err := desk.Cancel(ctx, "主人", reminder.ID); err != nil { // 后面数手机的提醒，不要这一条
		t.Fatal(err)
	}

	status, overview = f.call(t, "GET", "/api/v1/me/overview?time_zone=Mars%2FOlympus", key, "")
	if got := problemErrors(overview); status != 400 || got["time_zone"] == "" {
		t.Errorf("不认识的时区：%d %v", status, overview)
	}
	window := "/api/v1/calendar/occurrences?from=" + url.QueryEscape(start.Format(time.RFC3339)) +
		"&to=" + url.QueryEscape(start.AddDate(0, 0, 21).Format(time.RFC3339))
	occurrences := f.list(t, window, "zh")
	if len(occurrences) != 3 || occurrences[0]["recurring"] != true {
		t.Fatalf("三周：%v", occurrences)
	}
	second := occurrences[1]["start"].(string)
	moved := fmt.Sprintf(`{"title":"英语课（改时间）","start":%q,"end":%q,"all_day":false,"alerts":[],"alert_terminal":false,"alert_phone":false}`,
		start.AddDate(0, 0, 8).Format(time.RFC3339), start.AddDate(0, 0, 8).Add(time.Hour).Format(time.RFC3339))
	if status, changed := f.call(t, "PATCH", "/api/v1/calendar/events/"+id+"?scope=this&occurrence="+url.QueryEscape(second), key, moved); status != 200 ||
		changed["title"] != "英语课（改时间）" || changed["rrule"] != nil {
		t.Fatalf("只改这一次：%d %v", status, changed)
	}
	occurrences = f.list(t, window, "zh")
	if len(occurrences) != 3 || occurrences[1]["event"].(map[string]any)["title"] != "英语课（改时间）" {
		t.Errorf("改后：%v", occurrences)
	}
	until := url.QueryEscape(time.Now().Add(15 * 24 * time.Hour).Format(time.RFC3339))
	if alerts := f.list(t, "/api/v1/calendar/alerts?until="+until, "zh"); len(alerts) != 2 || alerts[0]["lead_seconds"] != float64(600) {
		t.Errorf("手机的提醒（改了的那次不响）：%v", alerts)
	}
	sync := fmt.Sprintf(`{"name":"工作","events":[{"external_id":"x1","title":"周会","start":%q,"end":%q,"all_day":false}]}`,
		start.Add(2*time.Hour).Format(time.RFC3339), start.Add(3*time.Hour).Format(time.RFC3339))
	if status, result := f.call(t, "PUT", "/api/v1/calendar/syncs/work-1", key, sync); status != 200 || result["added"] != float64(1) {
		t.Fatalf("同步：%d %v", status, result)
	}
	var synced string
	for _, occurrence := range f.list(t, window, "zh") {
		if event := occurrence["event"].(map[string]any); event["source"] == "system" {
			synced = event["event_id"].(string)
		}
	}
	if status, _ := f.call(t, "PATCH", "/api/v1/calendar/events/"+synced, key, moved); status != 409 {
		t.Errorf("同步进来的只读：%d", status)
	}
	if syncs := f.list(t, "/api/v1/calendar/syncs", "zh"); len(syncs) != 1 || syncs[0]["name"] != "工作" {
		t.Errorf("上次同步：%v", syncs)
	}
	if status, _ := f.call(t, "DELETE", "/api/v1/calendar/syncs/work-1", key, ""); status != 204 {
		t.Errorf("不再同步：%d", status)
	}
	for _, occurrence := range f.list(t, window, "zh") {
		if occurrence["event"].(map[string]any)["source"] == "system" {
			t.Errorf("不再同步后它的日程应去掉：%v", occurrence)
		}
	}
	if syncs := f.list(t, "/api/v1/calendar/syncs", "zh"); len(syncs) != 0 {
		t.Errorf("同步记录应删掉：%v", syncs)
	}
	if status, _ := f.call(t, "DELETE", "/api/v1/calendar/syncs/work-1", key, ""); status != 404 {
		t.Errorf("没同步过的：%d", status)
	}
	// 重复得很密的没有全给：最后一次上写着只列到哪天（按请求的语言），别的日程上没有
	water := fmt.Sprintf(`{"title":"喝水","start":%q,"end":%q,"all_day":false,"rrule":"FREQ=MINUTELY;INTERVAL=5","alerts":[],"alert_terminal":false,"alert_phone":false}`,
		start.Format(time.RFC3339), start.Format(time.RFC3339))
	if status, body := f.call(t, "POST", "/api/v1/calendar/events", key, water); status != 201 {
		t.Fatalf("建很密的：%d %v", status, body)
	}
	for language, layout := range map[string]string{"zh": "「喝水」次数太多，只列到 1月2日", "ja": "「喝水」は回数が多いため、1月2日までの表示です", "en": "“喝水” repeats too often; shown through Jan 2"} {
		var notes []string
		last := ""
		for _, occurrence := range f.list(t, window, language) {
			if occurrence["event"].(map[string]any)["title"] == "喝水" {
				last = occurrence["start"].(string)
			}
			if note, ok := occurrence["truncation_note"].(string); ok {
				notes = append(notes, note)
			}
		}
		listed, err := time.Parse(time.RFC3339, last)
		if err != nil || len(notes) != 1 || notes[0] != listed.Format(layout) {
			t.Errorf("%s：%v，应为 %q（%v）", language, notes, listed.Format(layout), err)
		}
	}
	bad := fmt.Sprintf(`{"title":"错","start":%q,"end":%q,"all_day":false,"rrule":"FREQ=NEVER","alerts":[],"alert_terminal":true,"alert_phone":true}`,
		start.Format(time.RFC3339), start.Format(time.RFC3339))
	if status, body := f.call(t, "POST", "/api/v1/calendar/events", key, bad); status != 400 || body["code"] != "validation_failed" ||
		problemErrors(body)["#/rrule"] == "" {
		t.Errorf("不合规的规则（errors 指出 rrule）：%d %v", status, body)
	}
	// 业务规则查出来的错也指出是哪一项（领域包的 fieldissue → errors）
	backwards := fmt.Sprintf(`{"title":"倒着","start":%q,"end":%q,"all_day":false,"alerts":[],"alert_terminal":false,"alert_phone":false}`,
		start.Format(time.RFC3339), start.Add(-time.Hour).Format(time.RFC3339))
	if status, body := f.call(t, "POST", "/api/v1/calendar/events", key, backwards); status != 400 ||
		problemErrors(body)["#/end"] != "不能早于 start" {
		t.Errorf("结束早于开始：%d %v", status, body)
	}
	span := "/api/v1/calendar/occurrences?from=" + start.Format(time.RFC3339) + "&to=" + start.AddDate(0, 4, 0).Format(time.RFC3339)
	if status, body := f.call(t, "GET", strings.ReplaceAll(span, "+", "%2B"), key, ""); status != 400 ||
		problemErrors(body)["to"] != "离 from 最多 92 天" {
		t.Errorf("一次查太长：%d %v", status, body)
	}
	if status, _ := f.call(t, "DELETE", "/api/v1/calendar/events/"+id, key, ""); status != 204 {
		t.Errorf("删：%d", status)
	}
	if status, _ := f.call(t, "GET", "/api/v1/calendar/events/"+id, key, ""); status != 404 {
		t.Errorf("删了以后：%d", status)
	}
}
