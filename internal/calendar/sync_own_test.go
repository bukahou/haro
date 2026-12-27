package calendar

import (
	"strings"
	"testing"
	"time"
)

// 他把 haro 的订阅（或者导出的文件）加进了手机的日历，App 又把那个日历同步了回来：是他自己记的就跳过，不会每件两份、还和自己撞。编号前后有别的字也认得；
// 别人的、认不出的照收；自己删了的不会跟着手机上旧的那份回来。以前已经同步进来的，下一次同步就清掉。
func TestSyncSkipsWhatHaroWroteOut(t *testing.T) {
	f := newFixture(t)
	feeds, ctx := feedsOf(t, f, 1), t.Context()
	start := f.now.Add(24 * time.Hour)
	add := func(person, title string, hours int) Event {
		t.Helper()
		at := start.Add(time.Duration(hours) * time.Hour)
		return must[Event](t)(f.calendar.Create(ctx, person, Input{Title: title, Start: at, End: at.Add(time.Hour)}))
	}
	dentist, meeting, gone, theirs := add("主人", "牙医", 0), add("主人", "开会", 3), add("主人", "取消了的", 6), add("客人", "客人的课", 9)
	var written []string // 订阅里写的编号
	for line := range strings.SplitSeq(feedText(t, feeds, "主人"), "\r\n") {
		if uid, ok := strings.CutPrefix(line, "UID:"); ok {
			written = append(written, uid)
		}
	}
	if len(written) != 3 {
		t.Fatalf("对照：订阅里 %d 件", len(written))
	}
	uid := func(event Event) string { return event.ID + "@haro" }
	if err := f.calendar.Delete(ctx, "主人", gone.ID, Scope{}); err != nil {
		t.Fatal(err)
	}
	back := func(id string, event Event) SyncedEvent {
		return SyncedEvent{ExternalID: id, Title: event.Title, Start: event.Start, End: event.End}
	}
	const phone = "subscribed-1"
	for _, event := range []Event{dentist, meeting} { // 以前的版本照收了的两份
		copied := event
		copied.ID, copied.Source, copied.Calendar, copied.CalendarName, copied.ExternalID = "copy-"+event.ID, SourceSystem, phone, "haro", uid(event)
		if err := f.calendar.store.put(ctx, copied); err != nil {
			t.Fatal(err)
		}
	}
	clashing := func() (titles []string) {
		t.Helper()
		for _, listed := range must[[]Listed](t)(f.calendar.Listing(ctx, "主人", f.now, f.now.AddDate(0, 0, 3))) {
			if listed.Clash.Count > 0 {
				titles = append(titles, listed.Event.Title)
			}
		}
		return titles
	}
	if len(clashing()) != 4 {
		t.Fatalf("对照：以前每件两份、和自己撞：%q", clashing())
	}
	real := SyncedEvent{ExternalID: "4F2A-公司@example.com", Title: "公司的会", Start: start.Add(12 * time.Hour), End: start.Add(13 * time.Hour)}
	events := []SyncedEvent{back(written[0], dentist), back("8C1D:"+uid(meeting)+"/RID=820000000", meeting), back(uid(gone), gone), real}
	if result := must[SyncResult](t)(f.calendar.Sync(ctx, "主人", phone, "haro", events)); result != (SyncResult{Added: 1, Removed: 2}) {
		t.Errorf("新增一条、以前的两份清掉、跳过的不算：%+v", result)
	}
	for range 2 {
		if result := must[SyncResult](t)(f.calendar.Sync(ctx, "主人", phone, "haro", events)); result != (SyncResult{}) {
			t.Errorf("再来一次什么都不变：%+v", result)
		}
	}
	var kept []string
	for _, event := range must[[]Event](t)(f.calendar.All(ctx, "主人")) {
		kept = append(kept, event.Title+" "+event.Source)
	}
	if got := strings.Join(kept, "|"); got != "牙医 haro|开会 haro|公司的会 system" || clashing() != nil {
		t.Errorf("每件一份、不和自己撞：%s，%q", got, clashing())
	}

	// 别人的（两个人共用一台手机的日历）、早就彻底删掉的、只是长得像的照收
	others := []SyncedEvent{back(uid(theirs), theirs), back(strings.Repeat("0a", 16)+"@haro", dentist), back("牙医@haro", dentist), back(dentist.ID, meeting)}
	if result := must[SyncResult](t)(f.calendar.Sync(ctx, "主人", "other", "家人", others)); result.Added != len(others) {
		t.Errorf("照收：%+v", result)
	}
}
