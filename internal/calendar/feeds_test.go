package calendar

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sealing"
	"github.com/bukahou/haro/internal/sqliteschema"
)

func feedsOf(t *testing.T, f *fixture, first byte) *Feeds {
	t.Helper()
	material := make([]byte, sealing.KeySize)
	material[0] = first
	return must[*Feeds](t)(NewFeeds(f.calendar, material))
}

// 打开、再点一次还是原来的地址；换新的旧的马上不认；关掉不认，再开是新的；各人各的；库文件里搜不到令牌，打印出来也看不到。
func TestFeedAddresses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	f := newFixtureAt(t, time.UTC, path)
	feeds, ctx := feedsOf(t, f, 1), t.Context()
	closed := func(what string, token FeedToken) {
		t.Helper()
		if visit, err := feeds.Visit(ctx, token); !errors.Is(err, ErrFeedClosed) || visit.Person != "" {
			t.Errorf("%s：%+v %v", what, visit, err)
		}
	}
	if _, err := feeds.Feed(ctx, "主人"); !errors.Is(err, ErrFeedClosed) {
		t.Errorf("默认关着：%v", err)
	}
	if _, err := feeds.Renew(ctx, "主人"); !errors.Is(err, ErrFeedClosed) {
		t.Errorf("没开的换不了：%v", err)
	}
	opened := must[Feed](t)(feeds.Open(ctx, "主人"))
	if len(opened.Token) != 43 || !opened.OpenedAt.Equal(f.now) || !opened.ReadAt.IsZero() {
		t.Errorf("打开：%d 个字 %+v", len(opened.Token), opened)
	}
	f.now = f.now.Add(time.Hour)
	if again := must[Feed](t)(feeds.Open(ctx, "主人")); again != opened {
		t.Errorf("再点一次：%+v，原来是 %+v", again, opened)
	}
	other := must[Feed](t)(feeds.Open(ctx, "客人"))
	for token, person := range map[FeedToken]string{opened.Token: "主人", other.Token: "客人"} {
		if visit := must[FeedVisit](t)(feeds.Visit(ctx, token)); visit.Person != person {
			t.Errorf("认成了 %s，应是 %s", visit.Person, person)
		}
	}
	for what, token := range map[string]FeedToken{"空的": "", "少一个字": opened.Token[:42], "多一个字": opened.Token + "A", "大小写": FeedToken(strings.ToUpper(string(opened.Token))), "随便写的": "x' OR '1'='1"} {
		closed(what, token)
	}

	visit := must[FeedVisit](t)(feeds.Visit(ctx, opened.Token))
	if err := feeds.NoteRead(ctx, visit); err != nil {
		t.Fatal(err)
	}
	if read := must[Feed](t)(feeds.Feed(ctx, "主人")); !read.ReadAt.Equal(f.now) || read.Token != opened.Token {
		t.Errorf("读过了：%+v", read)
	}
	renewed := must[Feed](t)(feeds.Renew(ctx, "主人"))
	if renewed.Token == opened.Token || !renewed.ReadAt.IsZero() || !renewed.OpenedAt.Equal(f.now) {
		t.Errorf("换新的：%+v", renewed)
	}
	closed("换掉的", opened.Token)
	if err := feeds.NoteRead(ctx, visit); err != nil { // 换之前就开始读的：不记到新的头上
		t.Error(err)
	}
	if fresh := must[Feed](t)(feeds.Feed(ctx, "主人")); !fresh.ReadAt.IsZero() {
		t.Errorf("新的还没人读过：%v", fresh.ReadAt)
	}

	for _, name := range []string{path, path + "-wal"} {
		if data, err := os.ReadFile(name); err == nil && (bytes.Contains(data, []byte(renewed.Token)) || bytes.Contains(data, []byte(opened.Token))) {
			t.Errorf("%s 里搜得到令牌", filepath.Base(name))
		}
	}
	if shown := fmt.Sprintf("%v %+v %s %q", renewed, renewed, renewed.Token, renewed.Token); strings.Contains(shown, string(renewed.Token)) {
		t.Errorf("打印出来了：%s", shown)
	}

	for range 2 { // 关两次也算成了
		if err := feeds.Close(ctx, "主人"); err != nil {
			t.Fatal(err)
		}
	}
	closed("关掉的", renewed.Token)
	if back := must[Feed](t)(feeds.Open(ctx, "主人")); back.Token == renewed.Token || back.Token == opened.Token {
		t.Error("再开应是新的地址")
	}
	if visit := must[FeedVisit](t)(feeds.Visit(ctx, other.Token)); visit.Person != "客人" {
		t.Errorf("别人的不动：%+v", visit)
	}
}

// 上次读取的时间一分钟以内最多写一次库；时钟往回拨了照样写。
func TestFeedReadTimeIsWrittenOnceAMinute(t *testing.T) {
	f := newFixture(t)
	feeds, ctx := feedsOf(t, f, 1), t.Context()
	token, start := must[Feed](t)(feeds.Open(ctx, "主人")).Token, f.now
	for _, step := range []struct{ at, want time.Duration }{{0, 0}, {59 * time.Second, 0}, {time.Minute, time.Minute}, {time.Minute + time.Second, time.Minute}, {time.Hour, time.Hour}, {30 * time.Minute, 30 * time.Minute}} {
		f.now = start.Add(step.at)
		if err := feeds.NoteRead(ctx, must[FeedVisit](t)(feeds.Visit(ctx, token))); err != nil {
			t.Fatal(err)
		}
		if read := must[Feed](t)(feeds.Feed(ctx, "主人")).ReadAt; !read.Equal(start.Add(step.want)) {
			t.Errorf("%v 时读：记的是 %v，应是 %v", step.at, read.Sub(start), step.want)
		}
	}
}

// 加密的密钥换过：看不到地址了，原来的照样读得到（认的是哈希），换新的就又看得到。
func TestFeedAfterTheKeyChanged(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	before := must[Feed](t)(feedsOf(t, f, 1).Open(ctx, "主人"))
	feeds := feedsOf(t, f, 2)
	for _, look := range []func() (Feed, error){func() (Feed, error) { return feeds.Feed(ctx, "主人") }, func() (Feed, error) { return feeds.Open(ctx, "主人") }} {
		if feed := must[Feed](t)(look()); feed.Token != "" || !feed.OpenedAt.Equal(before.OpenedAt) {
			t.Errorf("开着、看不到地址：%+v", feed)
		}
	}
	if visit := must[FeedVisit](t)(feeds.Visit(ctx, before.Token)); visit.Person != "主人" {
		t.Errorf("原来的照样读得到：%+v", visit)
	}
	if renewed := must[Feed](t)(feeds.Renew(ctx, "主人")); renewed.Token == "" || renewed.Token == before.Token {
		t.Error("换新的以后看得到")
	}
	if _, err := NewFeeds(f.calendar, []byte("short")); err == nil {
		t.Error("密钥太短")
	}
}

// feedText 是 person 那份订阅（折的行接回来）。
func feedText(t *testing.T, feeds *Feeds, person string) string {
	t.Helper()
	var out strings.Builder
	if err := feeds.Write(t.Context(), &out, person, time.UTC); err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(out.String(), "\r\n ", "")
}

// 只有 haro 自己记的日程和提醒，写标题、时间、地点；备注、提醒的时间、同步进来的、删了的、别人的都没有；提醒不占着时间。结束超过一年的不放，
// 重复的还没到头就放（写规则），到头不满一年的也放。
func TestFeedContents(t *testing.T) {
	f := newFixture(t)
	feeds, ctx := feedsOf(t, f, 1), t.Context()
	hour := func(days int, h float64) time.Time {
		return f.now.AddDate(0, 0, days).Add(time.Duration(h * float64(time.Hour)))
	}
	add := func(person string, input Input) Event {
		t.Helper()
		return must[Event](t)(f.calendar.Create(ctx, person, input))
	}
	add("主人", Input{Title: "牙医", Location: "3 楼", Notes: "带上医保卡", Start: hour(1, 0), End: hour(1, 1), Alerts: []time.Duration{time.Hour}, AlertPhone: true, AlertTerminal: true})
	must[reminders.Reminder](t)(f.desk.Set(ctx, "主人", reminders.Request{Text: "吃药", At: hour(1, 2), Rule: "FREQ=DAILY"}))
	add("主人", Input{Title: "旅行", Start: time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC), End: time.Date(2027, 1, 3, 0, 0, 0, 0, time.UTC), AllDay: true})
	add("客人", Input{Title: "别人的", Start: hour(1, 0), End: hour(1, 1)})
	gone := add("主人", Input{Title: "删了的", Start: hour(1, 0), End: hour(1, 1)})
	if err := f.calendar.Delete(ctx, "主人", gone.ID, Scope{}); err != nil {
		t.Fatal(err)
	}
	must[SyncResult](t)(f.calendar.Sync(ctx, "主人", "work", "公司日历", []SyncedEvent{{ExternalID: "1", Title: "公司的周会", Start: hour(2, 0), End: hour(2, 1)}}))
	for title, input := range map[string]Input{
		"一年前就过了的":     {Start: hour(-367, 0), End: hour(-367, 1)},
		"不满一年的":       {Start: hour(-364, 0), End: hour(-364, 1)},
		"老早开始还在重复的":   {Start: hour(-1000, 0), End: hour(-1000, 1), Rule: "FREQ=WEEKLY"},
		"老早就到头的":      {Start: hour(-1000, 0), End: hour(-1000, 1), Rule: "FREQ=DAILY;COUNT=5"},
		"到某天为止、早到头的":  {Start: hour(-1000, 0), End: hour(-1000, 1), Rule: "FREQ=DAILY;UNTIL=" + hour(-900, 0).Format("20060102")},
		"上个月才到头的":     {Start: hour(-1000, 0), End: hour(-1000, 1), Rule: "FREQ=DAILY;UNTIL=" + hour(-30, 0).Format("20060102")},
		"还剩几次的":       {Start: hour(-1000, 0), End: hour(-1000, 1), Rule: "FREQ=YEARLY;COUNT=5"},
		"每天，到明年某天为止的": {Start: hour(3, 0), End: hour(3, 1), Rule: "FREQ=DAILY;UNTIL=20270110"},
		"全天的，到某天为止":   {Start: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), AllDay: true, Rule: "FREQ=DAILY;UNTIL=20261208"},
	} {
		input.Title = title
		add("主人", input)
	}

	text := feedText(t, feeds, "主人")
	var titles []string
	for line := range strings.SplitSeq(text, "\r\n") {
		if title, ok := strings.CutPrefix(line, "SUMMARY:"); ok {
			titles = append(titles, title)
		}
	}
	slices.Sort(titles)
	want := slices.Sorted(slices.Values([]string{"牙医", "吃药", "旅行", "不满一年的", "老早开始还在重复的", "上个月才到头的", "还剩几次的", "每天，到明年某天为止的", "全天的，到某天为止"}))
	if !slices.Equal(titles, want) {
		t.Errorf("放了 %q，应是 %q", titles, want)
	}
	for _, hidden := range []string{"医保卡", "DESCRIPTION", "VALARM", "CATEGORIES", "CREATED", "公司", "别人", "删了的", "主人"} {
		if strings.Contains(text, hidden) {
			t.Errorf("不该有 %q", hidden)
		}
	}
	for _, needed := range []string{"NAME:haro\r\nX-WR-CALNAME:haro\r\nREFRESH-INTERVAL;VALUE=DURATION:PT1H\r\nX-PUBLISHED-TTL:PT1H\r\n", "SUMMARY:牙医\r\nLOCATION:3 楼\r\nEND:VEVENT",
		"RRULE:FREQ=DAILY\r\nSUMMARY:吃药\r\nTRANSP:TRANSPARENT\r\nEND:VEVENT", "RRULE:FREQ=DAILY;UNTIL=20270110T235959Z", "RRULE:FREQ=DAILY;UNTIL=20261208\r\n", "RRULE:FREQ=WEEKLY\r\n"} {
		if !strings.Contains(text, needed) {
			t.Errorf("没有 %q", needed)
		}
	}
	if strings.Count(text, "TRANSP:") != 1 {
		t.Error("只有提醒不占着时间")
	}
	if empty := feedText(t, feeds, "谁都不是"); strings.Contains(empty, "VEVENT") || !strings.HasSuffix(empty, "END:VCALENDAR\r\n") {
		t.Errorf("一条都没有也是一份完整的日历：%s", empty)
	}
	if exported := new(strings.Builder); WriteICS(exported, must[[]Event](t)(f.calendar.All(ctx, "主人")), time.UTC, f.now) != nil ||
		!strings.Contains(exported.String(), "DESCRIPTION:带上医保卡") || !strings.Contains(exported.String(), "CREATED:") || !strings.Contains(exported.String(), "BEGIN:VALARM") || !strings.Contains(exported.String(), "CATEGORIES:公司日历") ||
		strings.Contains(exported.String(), "X-WR-CALNAME") || strings.Contains(exported.String(), "TRANSP") {
		t.Error("导出数据照旧：备注、提醒、同步进来的都在")
	}
}

// 内容没变时，过了一阵再写出来一个字节都不差；改了一条就不一样。
func TestFeedBytesOnlyChangeWithTheContent(t *testing.T) {
	f := newFixtureIn(t, must[*time.Location](t)(time.LoadLocation("Asia/Tokyo")))
	feeds, ctx := feedsOf(t, f, 1), t.Context()
	var event Event
	for i := range 5 { // 同一刻开始的几条，先后也要固定
		event = must[Event](t)(f.calendar.Create(ctx, "主人", Input{Title: fmt.Sprint("第", i, "件"), Start: f.now.Add(time.Hour), End: f.now.Add(2 * time.Hour), Rule: "FREQ=DAILY"}))
	}
	write := func() string {
		t.Helper()
		var out strings.Builder
		if err := feeds.Write(ctx, &out, "主人", f.calendar.Location()); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	first := write()
	for _, later := range []time.Duration{time.Second, time.Hour, 40 * 24 * time.Hour} {
		if f.now = f.now.Add(later); write() != first {
			t.Errorf("过了 %v，没改也不一样了", later)
		}
	}
	must[Saved](t)(f.calendar.Edit(ctx, "主人", event.ID, Patch{Title: text("改过的")}, Scope{Kind: ScopeAll}))
	if write() == first {
		t.Error("改了一条应该不一样")
	}
}

// 几千条时读一次的耗时、占的内存。
func TestFeedStaysFastWithThousands(t *testing.T) {
	f := newFixture(t)
	feeds, ctx := feedsOf(t, f, 1), t.Context()
	const count = 5000
	for i := range count {
		start := f.now.Add(time.Duration(i) * time.Hour)
		event := Event{ID: fmt.Sprint("e", i), Person: "主人", Title: fmt.Sprint("第", i, "件要做的事"), Location: "办公室三楼", Notes: strings.Repeat("备注", 50), Start: start, End: start.Add(time.Hour), Source: SourceHaro, CreatedAt: f.now, UpdatedAt: f.now}
		if i%10 == 0 { // 十分之一是老早就开始的、写明几次的
			event.Start, event.End, event.Rule = start.AddDate(-3, 0, 0), start.AddDate(-3, 0, 0).Add(time.Hour), "FREQ=DAILY;COUNT=2000"
		}
		if err := f.calendar.store.put(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	began := time.Now()
	written := len(feedText(t, feeds, "主人"))
	took := time.Since(began)
	runtime.ReadMemStats(&after)
	t.Logf("%d 条：%v，写出 %d KB，一共分配 %d MB", count, took, written>>10, (after.TotalAlloc-before.TotalAlloc)>>20)
	if took > 5*time.Second || written < count*100 {
		t.Errorf("%v，%d 字节", took, written)
	}
}

// 第 4 版的库升上来：原来的日程都在，能打开订阅。退回旧版：打得开、照常读写日程，多出来的表不碍事；再升回来，订阅还是原来的地址。
func TestFeedsJoinAnExistingDatabase(t *testing.T) {
	ctx, path := t.Context(), filepath.Join(t.TempDir(), "notes.db")
	before := fstest.MapFS{}
	for _, name := range []string{"00001_calendar.sql", "00002_changes.sql", "00003_from_outside.sql", "00004_important.sql"} {
		before["migrations/"+name] = &fstest.MapFile{Data: must[[]byte](t)(migrationFiles.ReadFile("migrations/" + name))}
	}
	oldProgram := func(use func(store *Store)) {
		t.Helper()
		db, err := sqliteschema.Open(ctx, path, before, sqliteschema.Options{VersionTable: versionTable, Shared: []sqliteschema.Schema{changes.Schema, retention.Schema}})
		if err != nil {
			t.Fatalf("旧版打不开：%v", err)
		}
		defer db.Close()
		use(&Store{db: db})
	}
	event := func(id string) Event {
		start := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
		return Event{ID: id, Person: "主人", Title: id, Start: start, End: start.Add(time.Hour), Source: SourceHaro, CreatedAt: start, UpdatedAt: start}
	}
	oldProgram(func(store *Store) {
		if err := store.put(ctx, event("以前的")); err != nil {
			t.Fatal(err)
		}
	})

	upgraded := newFixtureAt(t, time.UTC, path)
	opened := must[Feed](t)(feedsOf(t, upgraded, 1).Open(ctx, "主人"))
	if text := feedText(t, feedsOf(t, upgraded, 1), "主人"); !strings.Contains(text, "SUMMARY:以前的") {
		t.Errorf("升级以后：%s", text)
	}
	if err := upgraded.calendar.store.Close(); err != nil {
		t.Fatal(err)
	}
	oldProgram(func(store *Store) {
		if kept, err := store.get(ctx, "以前的"); err != nil || kept.Title != "以前的" {
			t.Errorf("退回旧版：%+v %v", kept, err)
		}
		if err := store.put(ctx, event("退回时记的")); err != nil {
			t.Errorf("退回旧版写不进：%v", err)
		}
	})
	again := newFixtureAt(t, time.UTC, path)
	if visit := must[FeedVisit](t)(feedsOf(t, again, 1).Visit(ctx, opened.Token)); visit.Person != "主人" {
		t.Errorf("再升回来地址照旧：%+v", visit)
	}
	if text := feedText(t, feedsOf(t, again, 1), "主人"); !strings.Contains(text, "SUMMARY:退回时记的") {
		t.Error("退回旧版时记的也在")
	}

	if err := again.calendar.ErasePerson(ctx, "主人"); err != nil { // 彻底删账号
		t.Fatal(err)
	}
	if _, err := feedsOf(t, again, 1).Visit(ctx, opened.Token); !errors.Is(err, ErrFeedClosed) {
		t.Errorf("彻底删了账号，地址还在：%v", err)
	}
}
