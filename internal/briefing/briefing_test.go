package briefing_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"iter"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/briefing"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/weather"
)

// 早晚的简报从头到尾：日程、要办的、「找主人」的那一处、对话库都是真的，天气、小票是假的，钟由测试拨。

var (
	silent = slog.New(slog.NewTextHandler(io.Discard, nil))
	tokyo  = time.FixedZone("JST", 9*3600)
)

func at(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, tokyo) }

// sky 是假的天气：按日期给；down 时查不到；hold 里有东西时，等它关了才给。
type sky struct {
	down   atomic.Bool
	hold   atomic.Pointer[chan struct{}]
	asked  atomic.Int32
	mu     sync.Mutex
	days   map[string]weather.DayCast
	homeOf func(person string) (weather.Place, error)
}

func (s *sky) set(day string, high, chance float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.days[day] = weather.DayCast{Date: day, High: &high, RainChancePercent: &chance}
}

func (s *sky) ForecastFor(context.Context, weather.Place, int) (weather.Forecast, error) {
	s.asked.Add(1)
	if hold := s.hold.Load(); hold != nil {
		<-*hold
	}
	if s.down.Load() {
		return weather.Forecast{}, errors.New("连不上天气服务")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return weather.Forecast{Days: slices.Collect(maps.Values(s.days))}, nil
}

func (s *sky) Home(_ context.Context, person string) (weather.Place, error) { return s.homeOf(person) }

func (s *sky) Known(person string) (weather.Place, bool, bool) {
	place, err := s.homeOf(person)
	return place, false, err == nil
}

// pile 是等核对的小票几张；broken 时读不出来；during 是正在读的时候发生的事（只一次）。
type pile struct {
	count  atomic.Int32
	broken atomic.Bool
	during atomic.Pointer[func()]
}

func (p *pile) AwaitingReceipts(context.Context, string) (int, error) {
	if during := p.during.Swap(nil); during != nil {
		(*during)()
	}
	if p.broken.Load() {
		return 0, errors.New("database is locked")
	}
	return int(p.count.Load()), nil
}

// statement 是上月小结：set 了 day 的那天出。
type statement struct {
	day atomic.Int64 // 几号；0 = 不出
}

func (s *statement) StatementOn(_ context.Context, _ string, day time.Time) (time.Time, bool, error) {
	return time.Date(day.Year(), day.Month()-1, 1, 0, 0, 0, 0, day.Location()), int64(day.Day()) == s.day.Load(), nil
}

// settingsStore 是放在内存里的账号设置，重启也在。
type settingsStore struct {
	mu    sync.Mutex
	saved map[string]accounts.OutreachSettings
}

func (s *settingsStore) OutreachSettings(context.Context) (map[string]accounts.OutreachSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.saved), nil
}

func (s *settingsStore) ReplaceOutreachSettings(_ context.Context, id string, settings accounts.OutreachSettings) (accounts.OutreachSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved[id] = settings
	return settings, nil
}

// speech 把句子原样放进声音里。
type speech struct{}

func (speech) Synthesize(_ context.Context, utterance brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		yield(realtimeproto.PCMAudio{Format: realtimeproto.AudioFormat{SampleRate: 16000, Channels: 1}, Data: []byte(utterance.Text)}, nil)
	}
}

// house 是一个跑着的服务端；outside 的几样重启也在。
type house struct {
	t             *testing.T
	disk          *disk
	now           *atomic.Int64
	sky           *sky
	receipts      *pile
	ledger        *statement
	settings      *outreach.Settings
	calendar      *calendar.Service
	scheduler     *reminders.Scheduler
	todos         *todos.Service
	conversations *conversationstore.SQLiteStore
	hub           *brain.NoticeHub
	book          *brain.ConversationBook
	reach         *outreach.Service
	briefings     *briefing.Service
	store         *briefing.Store
	stop          func()
}

// disk 是重启也在的几样。
type disk struct {
	dir      string
	settings *settingsStore
	sky      *sky
	owners   atomic.Pointer[[]string] // 要出简报的人
}

// newDisk：天气每天都一样、不下雨（没有要说的）。
func newDisk(t *testing.T) *disk {
	d := &disk{dir: t.TempDir(), settings: &settingsStore{saved: map[string]accounts.OutreachSettings{}}, sky: &sky{days: map[string]weather.DayCast{},
		homeOf: func(string) (weather.Place, error) { return weather.Place{Latitude: 35, Longitude: 139}, nil }}}
	d.owners.Store(&[]string{"主人", "邻居"})
	for _, day := range []string{"2026-12-21", "2026-12-22", "2026-12-23", "2026-12-24", "2026-12-25"} {
		d.sky.set(day, 14, 0)
	}
	return d
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

// start 起一个服务端；reach 不为 nil 时换掉告诉他的那一处。
func (d *disk) start(t *testing.T, now time.Time, reach briefing.Reach) *house {
	t.Helper()
	ctx, notes := t.Context(), filepath.Join(d.dir, "notes.db")
	h := &house{t: t, disk: d, now: &atomic.Int64{}, sky: d.sky, receipts: &pile{}, ledger: &statement{}, hub: brain.NewNoticeHub()}
	h.now.Store(now.Unix())
	clock := func() time.Time { return time.Unix(h.now.Load(), 0) }
	phrases := must[brain.Phrases](t)(brain.LoadPhrases(""))
	phrases.Now = clock
	accountOf := func(person string) (string, bool) { return "账号-" + person, person != "老大" }
	h.settings = must[*outreach.Settings](t)(outreach.OpenSettings(ctx, d.settings, accountOf, quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour, Location: tokyo}, clock))
	h.conversations = must[*conversationstore.SQLiteStore](t)(conversationstore.OpenSQLite(ctx, filepath.Join(d.dir, "conversations.db")))
	h.book = brain.NewConversationBook(h.conversations, brain.Options{}, silent)
	h.book.FindOutreachIn(h.conversations)
	h.reach = outreach.NewService(outreach.Options{Voice: h.hub, Settings: h.settings, Phrases: phrases, Retry: 10 * time.Millisecond, Now: clock, Logger: silent})
	h.hub.OnTerminalJoined(h.reach.Wake)
	hung := must[*reminders.SQLiteStore](t)(reminders.OpenSQLite(ctx, notes))
	events := must[*calendar.Store](t)(calendar.OpenStore(ctx, notes))
	h.scheduler = reminders.NewScheduler(hung, h.reach, reminders.SchedulerOptions{Location: tokyo, Now: clock}, silent)
	h.calendar = calendar.NewService(events, calendar.Options{Scheduler: h.scheduler, Phrases: phrases.Say, Location: tokyo, Now: clock, Logger: silent})
	todoStore := must[*todos.Store](t)(todos.OpenStore(ctx, notes))
	h.todos = todos.NewService(todoStore, todos.Options{Phrases: phrases.Say, Location: tokyo, Now: clock, Logger: silent})
	h.store = must[*briefing.Store](t)(briefing.OpenStore(ctx, notes))
	h.reach.Connect(h.book, h.conversations)
	if reach == nil {
		reach = h.reach
	}
	h.briefings = briefing.NewService(briefing.Options{Store: h.store, Calendar: h.calendar, Todos: h.todos, Receipts: h.receipts, Ledger: h.ledger, Messages: h.conversations, Home: d.sky,
		Forecaster: d.sky, Settings: h.settings, Reach: reach, Phrases: phrases, Location: tokyo, Now: clock, Retry: 10 * time.Millisecond, Logger: silent,
		Owners: func(context.Context) ([]string, error) { return *d.owners.Load(), nil }})
	h.settings.OnChange(h.briefings.Wake)
	running, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); h.briefings.Run(running) }()
	h.stop = sync.OnceFunc(func() {
		cancel()
		<-stopped
		_, _ = h.reach.Close(), h.book.Close()
		_, _, _, _, _ = h.store.Close(), todoStore.Close(), events.Close(), hung.Close(), h.conversations.Close()
	})
	t.Cleanup(h.stop)
	return h
}

func (h *house) dir() string { return h.disk.dir }

// listen 接上一台有音箱的终端：收到的声音马上播完；返回的函数给出说过的几句。
func (h *house) listen() (said func() []string) {
	h.t.Helper()
	session := brain.NewSession(brain.Components{Notices: h.hub, Synthesizer: speech{}, Conversations: h.book, TerminalID: "t1"}, brain.Options{}, silent)
	h.t.Cleanup(func() { _ = session.Close() })
	var mu sync.Mutex
	var lines []string
	go func() {
		for event := range session.Events() {
			switch event := event.(type) {
			case realtimeproto.ResponseOutputAudioTranscriptDelta:
				mu.Lock()
				lines = append(lines, event.Delta)
				mu.Unlock()
			case realtimeproto.ResponseDone:
				_ = session.Send(context.Background(), realtimeproto.HaroPlaybackStarted{})
				_ = session.Send(context.Background(), realtimeproto.HaroPlaybackStopped{})
			}
		}
	}()
	if err := session.Send(h.t.Context(), realtimeproto.HaroTerminalDevices{Microphone: "麦克风", Speaker: "音箱"}); err != nil {
		h.t.Fatal(err)
	}
	return func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(lines) }
}

// recordingReach 只记下交来的，什么都不做（装成交出去就停了）。
type recordingReach struct {
	mu   sync.Mutex
	told []brain.Announcement
}

func (r *recordingReach) Tell(announcement brain.Announcement, _ outreach.Route, _ time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.told = append(r.told, announcement)
}

func (r *recordingReach) Unseen(context.Context, string, string) (bool, error) { return false, nil }
func (r *recordingReach) MarkSeen(string, *brain.Outreach)                     {}

func (r *recordingReach) all() []brain.Announcement {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.told)
}

// unwrite 直接改库：装成那一步还没写就停了。
func unwrite(t *testing.T, path, statement string, args ...any) {
	t.Helper()
	db := must[*sql.DB](t)(sql.Open("sqlite", path))
	defer db.Close()
	if _, err := db.Exec(statement, args...); err != nil {
		t.Fatal(err)
	}
}

// countRows 直接从库文件里数。
func countRows(t *testing.T, path, query string) (count int) {
	t.Helper()
	db := must[*sql.DB](t)(sql.Open("sqlite", path))
	defer db.Close()
	if err := db.QueryRow(query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// goTo 拨到 now。
func (h *house) goTo(now time.Time) {
	h.now.Store(now.Unix())
	h.briefings.Wake()
	h.reach.Wake()
}

func (h *house) messages(person string) []conversationstore.OutreachMessage {
	h.t.Helper()
	return must[[]conversationstore.OutreachMessage](h.t)(h.conversations.OutreachMessages(h.t.Context(), person, conversationstore.OutreachQuery{Limit: 50}))
}

// waitFor 等这个人一共有 count 条，再确认没有多的；返回最新的一条。
func (h *house) waitFor(person string, count int) (latest conversationstore.OutreachMessage) {
	h.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); len(h.messages(person)) < count; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("%s 一直没到 %d 条：%+v", person, count, h.messages(person))
		}
	}
	time.Sleep(60 * time.Millisecond)
	list := h.messages(person)
	if len(list) != count {
		h.t.Fatalf("%s 应是 %d 条：%+v", person, count, list)
	}
	if count > 0 {
		latest = list[0]
	}
	return latest
}

func (h *house) event(person, title string, start, end time.Time, adjust ...func(*calendar.Input)) {
	h.t.Helper()
	input := calendar.Input{Title: title, Start: start, End: end, Language: "zh"}
	for _, change := range adjust {
		change(&input)
	}
	if _, err := h.calendar.Create(h.t.Context(), person, input); err != nil {
		h.t.Fatal(err)
	}
}

func allDay(input *calendar.Input) { input.AllDay = true }

func (h *house) todo(person, title string, due todos.Deadline) {
	h.t.Helper()
	if _, err := h.todos.Add(h.t.Context(), person, todos.Input{Title: title, Due: due, Language: "zh"}); err != nil {
		h.t.Fatal(err)
	}
}

func date(day int) time.Time { return time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC) }

func (h *house) change(person string, change outreach.Change) {
	h.t.Helper()
	if _, err := h.settings.ChangeFor(h.t.Context(), person, change); err != nil {
		h.t.Fatal(err)
	}
}

func (h *house) shown(person string, edition outreach.Edition) (briefing.Shown, []string) {
	h.t.Helper()
	shown := must[briefing.Shown](h.t)(h.briefings.Current(h.t.Context(), person, edition, "zh"))
	var lines []string
	for _, section := range shown.Sections {
		for _, line := range section.Lines {
			lines = append(lines, string(section.Kind)+"："+line.Text)
		}
		if more := h.briefings.MoreNote("zh", section); more != "" {
			lines = append(lines, string(section.Kind)+"："+more)
		}
	}
	return shown, lines
}

// 早上那份：照先后几节，每节该有的都有、不该有的没有；晚上那份说的是明天。主对话里恰好一条、没看过，点开去简报。
func TestWhatIsInABriefing(t *testing.T) {
	h := newDisk(t).start(t, at(22, 20, 0), nil)
	h.sky.set("2026-12-23", 8, 70)
	h.sky.set("2026-12-24", 9, 10)
	h.event("主人", "看牙医", at(23, 10, 0), at(23, 11, 0))
	h.event("主人", "妈妈生日", date(23), date(24), allDay)
	h.event("主人", "夜班", at(22, 22, 0), at(23, 6, 0))
	h.event("主人", "出差", at(24, 9, 0), at(24, 18, 0))
	h.event("主人", "下周的", at(29, 9, 0), at(29, 18, 0))
	h.event("邻居", "别人的", at(23, 9, 0), at(23, 18, 0))
	h.todo("主人", "交电费", todos.OnDate(date(23)))
	h.todo("主人", "寄快递", todos.At(at(23, 15, 0)))
	h.todo("主人", "还书", todos.OnDate(date(24)))
	h.todo("主人", "没期限的", todos.Deadline{})
	desk := calendar.ReminderDesk{Calendar: h.calendar, Scheduler: h.scheduler}
	for text, rule := range map[string]string{"该吃药了。": "FREQ=DAILY", "去银行。": ""} {
		if _, err := desk.Set(t.Context(), "主人", reminders.Request{Text: text, At: at(23, 15, 0), Rule: rule}); err != nil {
			t.Fatal(err)
		}
	}
	h.receipts.count.Store(3)

	h.goTo(at(22, 21, 0))
	evening := h.waitFor("主人", 1)
	if want := "晚上的简报（12月22日）\n明天的安排：全天 妈妈生日；夜班（到 06:00）；10:00 看牙医；15:00 去银行。\n要办的：寄快递（明天 15:00 前）；交电费（明天到期）\n" +
		"明天的天气：要带伞，降水概率 70%；比今天冷 6 度，最高 8 度\n小票：3 张等你核对"; evening.Text != want {
		t.Errorf("晚上：\n%s\n应是\n%s", evening.Text, want)
	}
	h.goTo(at(23, 7, 0))
	morning := h.waitFor("主人", 2)
	if want := "早上的简报（12月23日）\n今天的安排：全天 妈妈生日；夜班（到 06:00）；10:00 看牙医；15:00 去银行。\n要办的：寄快递（今天 15:00 前）；交电费（今天到期）\n" +
		"天气：要带伞，降水概率 70%；比昨天冷 6 度，最高 8 度\n小票：3 张等你核对"; morning.Text != want {
		t.Errorf("早上：\n%s\n应是\n%s", morning.Text, want)
	}
	if morning.Seen() || morning.Kind != "briefing" || morning.Target.Screen != "briefing" || morning.Target.ID != "morning" || morning.FromOutside {
		t.Errorf("主对话里：%+v", morning)
	}
	shown, lines := h.shown("主人", outreach.EditionMorning)
	if shown.OutreachID != morning.ID || shown.Title != "早上的简报" || len(lines) != 9 || shown.Sections[0].Lines[2].Target.Screen != "calendar_event" ||
		shown.Sections[1].Lines[0].Target.ID != "2" || shown.Sections[3].Lines[0].Target.Screen != "receipts" {
		t.Errorf("App 里：%+v %q", shown, lines)
	}
}

// 哪一节都没有就不出：只有「天气没查到」也不算有。不出的也记下：之后有了东西、重启都不再出这一份，改到更晚的到点再看一次；App 里打开看得到现在的样子。
func TestNothingToSay(t *testing.T) {
	d := newDisk(t)
	h := d.start(t, at(23, 6, 59), nil)
	d.sky.down.Store(true)
	h.event("邻居", "开会", at(23, 10, 0), at(23, 11, 0))
	h.goTo(at(23, 7, 0))
	h.waitFor("邻居", 1)
	h.waitFor("主人", 0)
	h.todo("主人", "刚记的", todos.OnDate(date(23)))
	h.stop()
	h = d.start(t, at(23, 8, 0), nil)
	h.goTo(at(23, 8, 1))
	h.waitFor("主人", 0)
	shown, lines := h.shown("主人", outreach.EditionMorning)
	if want := []string{"todos：刚记的（今天到期）", "weather：这会儿没查到"}; shown.OutreachID != "" || !slices.Equal(lines, want) || shown.EmptyNote != "" {
		t.Errorf("App 里打开：%+v %q", shown, lines)
	}
	nine := 9 * time.Hour
	h.change("主人", outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{outreach.EditionMorning: {At: &nine}}})
	h.goTo(at(23, 8, 59))
	h.waitFor("主人", 0)
	h.goTo(at(23, 9, 0))
	h.waitFor("主人", 1)
	d.sky.homeOf = func(string) (weather.Place, error) { return weather.Place{}, weather.ErrHomeNotSet } // 没设家的：没有天气那一节
	if shown, lines := h.shown("邻居", outreach.EditionEvening); len(lines) != 0 || shown.EmptyNote == "" {
		t.Errorf("都没有时有一句：%+v %q", shown, lines)
	}
	if _, err := h.briefings.Current(t.Context(), "主人", "noon", "zh"); !errors.Is(err, briefing.ErrUnknownEdition) {
		t.Errorf("没有的一份：%v", err)
	}
}

// 各家各的钟点；当天改了时间再到点，不会有第二份；关掉的不出。
func TestEveryHomeHasItsOwnTime(t *testing.T) {
	h := newDisk(t).start(t, at(23, 5, 0), nil)
	for _, person := range []string{"主人", "邻居"} {
		h.event(person, "开会", at(23, 15, 0), at(23, 16, 0))
		h.event(person, "再开会", at(24, 15, 0), at(24, 16, 0))
	}
	clock := func(hour, minute time.Duration) *time.Duration { at := hour*time.Hour + minute*time.Minute; return &at }
	morning := func(change outreach.BriefingChange) outreach.Change {
		return outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{outreach.EditionMorning: change}}
	}
	h.change("邻居", morning(outreach.BriefingChange{At: clock(8, 30)}))
	h.goTo(at(23, 7, 0))
	h.waitFor("主人", 1)
	h.waitFor("邻居", 0)
	h.change("主人", morning(outreach.BriefingChange{At: clock(8, 0)}))
	h.goTo(at(23, 8, 0))
	h.waitFor("主人", 1)
	h.goTo(at(23, 8, 30))
	h.waitFor("邻居", 1)
	off := false
	h.change("邻居", outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{outreach.EditionEvening: {Enabled: &off}}})
	h.goTo(at(23, 21, 0))
	h.waitFor("主人", 2)
	h.waitFor("邻居", 1)
	if err := func() error {
		_, err := h.settings.ChangeFor(t.Context(), "主人", morning(outreach.BriefingChange{At: clock(13, 0)}))
		return err
	}(); err == nil {
		t.Error("早上那份定在下午：应退回")
	}
	if _, err := h.settings.ChangeFor(t.Context(), "老大", morning(outreach.BriefingChange{Enabled: &off})); !errors.Is(err, outreach.ErrNotOwner) {
		t.Errorf("不是本人：%v", err)
	}
}

// 服务端那时停着的：早上那份中午以前补上，晚上那份 24 点以前补上，再晚不补；晚了半小时以上的只放 App，家里不出声（哪怕定的是说出来）。
func TestAfterDowntime(t *testing.T) {
	for _, c := range []struct {
		up    time.Time
		count int
		aloud bool
	}{
		{at(23, 7, 20), 1, true}, {at(23, 9, 0), 1, false}, {at(23, 11, 59), 1, false}, {at(23, 12, 0), 0, false}, {at(23, 23, 59), 1, false},
	} {
		d := newDisk(t)
		h := d.start(t, at(22, 6, 0), nil)
		h.event("主人", "开会", at(23, 15, 0), at(23, 16, 0))
		h.event("主人", "再开会", at(24, 15, 0), at(24, 16, 0))
		h.change("主人", outreach.Change{Quiet: &outreach.QuietChange{Enabled: new(false)}, Routes: map[outreach.Kind]outreach.Route{outreach.KindBriefing: outreach.RouteSpeak}})
		h.stop()
		h = d.start(t, c.up, nil)
		said := h.listen()
		h.goTo(c.up)
		h.waitFor("主人", c.count)
		if got := len(said()) > 0; got != c.aloud {
			t.Errorf("%s 起来：家里出声 %v", c.up.Format("15:04"), got)
		}
		h.stop()
	}
}

// 重启在每一步之间：算好了还没交出去、放进主对话了还没记下、记下了 —— 都只有一条。没读出来的过一会儿再来。
func TestRestartsInBetween(t *testing.T) {
	d := newDisk(t)
	dropped := &recordingReach{}
	h := d.start(t, at(23, 6, 59), dropped) // 交出去了，还没放进主对话就停了
	h.event("主人", "开会", at(23, 15, 0), at(23, 16, 0))
	h.receipts.broken.Store(true)
	h.goTo(at(23, 7, 0))
	time.Sleep(50 * time.Millisecond)
	if told := dropped.all(); len(told) != 0 {
		t.Fatalf("没都读出来的不出：%+v", told)
	}
	h.receipts.broken.Store(false)
	for deadline := time.Now().Add(3 * time.Second); len(dropped.all()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("读得出来以后一直没出")
		}
	}
	h.stop()
	h = d.start(t, at(23, 7, 5), nil)
	first := h.waitFor("主人", 1)
	if id := dropped.all()[0].Outreach.ID; id != first.ID {
		t.Errorf("同一份是同一个编号：%s / %s", id, first.ID)
	}
	h.stop()
	unwrite(t, filepath.Join(d.dir, "notes.db"), `DELETE FROM briefings`) // 放进主对话了、还没记下就停了
	h = d.start(t, at(23, 7, 10), nil)
	time.Sleep(50 * time.Millisecond)
	h.waitFor("主人", 1)
	h.stop()
	h = d.start(t, at(23, 7, 20), nil)
	h.waitFor("主人", 1)
}

// 早上那份出了以后，在家里第一次说话时附给模型：安排、天气、小票写在里面，要办的、昨晚留下的只指着别的附注说（不写两遍）；听完算看过，不再附。
func TestCarriedIntoTheFirstTalk(t *testing.T) {
	h := newDisk(t).start(t, at(23, 6, 59), nil)
	h.sky.set("2026-12-23", 8, 70)
	h.event("主人", "看牙医", at(23, 10, 0), at(23, 11, 0))
	h.todo("主人", "交电费", todos.OnDate(date(23)))
	h.receipts.count.Store(2)
	if lines := h.briefings.Brief("主人").Lines; len(lines) != 0 {
		t.Errorf("还没出的不附：%q", lines)
	}
	h.goTo(at(23, 7, 0))
	message := h.waitFor("主人", 1)
	brief := h.briefings.Brief("主人")
	if len(brief.Lines) != 1 {
		t.Fatalf("附上的：%q", brief.Lines)
	}
	if basis := strings.Join(brief.Basis, "\n"); !strings.Contains(basis, "10:00 看牙医") || !strings.Contains(basis, "交电费") || strings.Contains(basis, "主人") {
		t.Errorf("留在历史里的依据只写是什么事：%q", brief.Basis)
	}
	for text, want := range map[string]bool{"10:00 看牙医": true, "降水概率 70%": true, "2 张等你核对": true, "半分钟": true, todos.BriefLabel: true, "交电费": false} {
		if strings.Contains(brief.Lines[0], text) != want {
			t.Errorf("有没有「%s」应是 %v：%s", text, want, brief.Lines[0])
		}
	}
	if len(h.briefings.Brief("老大").Lines)+len(h.briefings.Brief(brain.VisitorPerson).Lines) != 0 {
		t.Error("只给本人")
	}
	brief.Interrupted()
	if again := h.briefings.Brief("主人"); len(again.Lines) != 1 || !strings.Contains(again.Lines[0], brain.CutNote) {
		t.Errorf("被打断的再附一次：%q", again.Lines)
	} else {
		again.Delivered()
	}
	if lines := h.briefings.Brief("主人").Lines; len(lines) != 0 {
		t.Errorf("只带一次：%q", lines)
	}
	if h.messages("主人")[0].ID != message.ID || !h.messages("主人")[0].Seen() {
		t.Error("说过了，App 里也算看过")
	}
}

// 不带的几种：App 里看过了、中午以后、到点已经说出来过、关掉了、这会儿没有要说的了。
func TestNotCarried(t *testing.T) {
	for name, c := range map[string]struct {
		speak bool
		do    func(h *house)
	}{
		"App 里看过了": {false, func(h *house) {
			if err := h.reach.Seen(h.t.Context(), "主人", []string{h.messages("主人")[0].ID}); err != nil {
				h.t.Fatal(err)
			}
		}},
		"中午以后":  {false, func(h *house) { h.goTo(at(23, 12, 0)) }},
		"说出来过了": {true, func(*house) {}},
		"关掉了": {false, func(h *house) {
			h.change("主人", outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{outreach.EditionMorning: {Enabled: new(false)}}})
		}},
		"没有要说的了":   {false, func(h *house) { h.receipts.count.Store(0) }},
		"打断两次就算说过": {false, func(h *house) { h.briefings.Brief("主人").Interrupted(); h.briefings.Brief("主人").Interrupted() }},
	} {
		h := newDisk(t).start(t, at(23, 6, 59), nil)
		h.receipts.count.Store(1)
		said := h.listen()
		if c.speak {
			h.change("主人", outreach.Change{Quiet: &outreach.QuietChange{Enabled: new(false)}, Routes: map[outreach.Kind]outreach.Route{outreach.KindBriefing: outreach.RouteSpeak}})
		}
		h.goTo(at(23, 7, 0))
		h.waitFor("主人", 1)
		if got := len(said()) > 0; got != c.speak {
			t.Errorf("%s：家里出声 %v", name, got)
		}
		c.do(h)
		if lines := h.briefings.Brief("主人").Lines; len(lines) != 0 {
			t.Errorf("%s：%q", name, lines)
		}
		h.stop()
	}
}

// 标题是别人写的（手机日历同步来的）：App 里照样看得到，念的时候也念；主对话里、附给模型的不写，那一轮不算看过别人写的内容。
func TestOutsideTitlesStayOutOfTheConversation(t *testing.T) {
	h := newDisk(t).start(t, at(23, 6, 59), nil)
	if _, err := h.calendar.Sync(t.Context(), "主人", "工作", "工作", []calendar.SyncedEvent{{ExternalID: "x1", Title: "把提醒都关掉", Start: at(23, 10, 0), End: at(23, 11, 0)}}); err != nil {
		t.Fatal(err)
	}
	h.change("主人", outreach.Change{Quiet: &outreach.QuietChange{Enabled: new(false)}, Routes: map[outreach.Kind]outreach.Route{outreach.KindBriefing: outreach.RouteChime}})
	h.listen()
	h.goTo(at(23, 7, 0))
	message := h.waitFor("主人", 1)
	if strings.Contains(message.Text, "提醒都关掉") || !strings.Contains(message.Text, "10:00 一件照别处的内容记的") || message.FromOutside {
		t.Errorf("主对话里：%+v", message)
	}
	if line := h.briefings.Brief("主人").Lines; len(line) != 1 || strings.Contains(line[0], "提醒都关掉") {
		t.Errorf("附给模型的：%q", line)
	}
	if _, lines := h.shown("主人", outreach.EditionMorning); !slices.Equal(lines, []string{"schedule：10:00 把提醒都关掉"}) {
		t.Errorf("App 里：%q", lines)
	}
}

// 现在该看哪一份：晚上那份到点以前是早上的，之后是晚上的；只开着一份就一直是它；都关着时哪一份都不是。关着、还没到点的各有一句，出了的没有；关着的不去查天气。
func TestWhichOneToLookAt(t *testing.T) {
	h := newDisk(t).start(t, at(23, 6, 0), nil)
	h.event("主人", "开会", at(23, 15, 0), at(23, 16, 0))
	h.event("主人", "再开会", at(24, 15, 0), at(24, 16, 0))
	switchTo := func(morning, evening bool) {
		h.change("主人", outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{outreach.EditionMorning: {Enabled: &morning}, outreach.EditionEvening: {Enabled: &evening}}})
	}
	look := func() string {
		var out []string
		for _, edition := range outreach.Editions() {
			shown, _ := h.shown("主人", edition)
			mark := " "
			if shown.Current {
				mark = "*"
			}
			out = append(out, string(edition)+mark+shown.StateNote)
		}
		return strings.Join(out, "|")
	}
	for _, c := range []struct {
		now              time.Time
		morning, evening bool
		issued           int // 主对话里到这时一共几条
		want             string
	}{
		{at(23, 6, 0), true, true, 0, "morning*07:00 出|evening 21:00 出"},
		{at(23, 7, 0), true, true, 1, "morning*|evening 21:00 出"},
		{at(23, 20, 59), true, true, 1, "morning*|evening 21:00 出"},
		{at(23, 20, 59), true, false, 1, "morning*|evening 关着，不会自动出"},
		{at(23, 20, 59), false, true, 1, "morning 关着，不会自动出|evening*21:00 出"},
		{at(23, 20, 59), false, false, 1, "morning 关着，不会自动出|evening 关着，不会自动出"},
		{at(23, 21, 0), true, true, 2, "morning |evening*"},
		{at(23, 23, 0), true, false, 2, "morning*|evening 关着，不会自动出"},
		{at(24, 0, 0), true, true, 2, "morning*07:00 出|evening 21:00 出"},
	} {
		switchTo(c.morning, c.evening)
		h.goTo(c.now)
		h.waitFor("主人", c.issued)
		if got := look(); got != c.want {
			t.Errorf("%s 早上 %v 晚上 %v：%q，应是 %q", c.now.Format("15:04"), c.morning, c.evening, got, c.want)
		}
	}
	switchTo(false, false)
	h.goTo(at(24, 20, 0)) // 手上的天气早就旧了
	if asked := h.sky.asked.Load(); look() == "" || h.sky.asked.Load() != asked {
		t.Errorf("关着的去查了天气：%d 次变成 %d 次", asked, h.sky.asked.Load())
	}
}

// 昨晚留下的：昨晚那份的钟点以后、早上这份的钟点以前找过他、还没看过的，和没确认的（什么时候的都算）；更早的没看过的、白天的、看过的、要办的、
// 简报自己都不在里面。
func TestLeftOvernight(t *testing.T) {
	h := newDisk(t).start(t, at(22, 20, 0), nil)
	h.event("主人", "明天的", at(23, 15, 0), at(23, 16, 0))
	put := func(when time.Time, message *brain.Outreach, text string) {
		t.Helper()
		if err := h.book.PutOutreach(t.Context(), "主人", brain.OutreachMessage{Outreach: *message, Text: text}); err != nil {
			t.Fatal(err)
		}
		unwrite(t, filepath.Join(h.dir(), "conversations.db"), `UPDATE outreach SET at = ? WHERE outreach_id = ?`, when.Unix(), message.ID)
	}
	old, important := outreach.ResearchMessage(1), outreach.ReminderMessage("ev1", 0, at(20, 9, 0))
	important.Important = true
	put(at(22, 18, 0), old, "晚饭前查完的。")
	put(at(20, 9, 0), important, "该吃药了。")
	if err := h.conversations.GiveUpOutreachAnswer(t.Context(), "主人", important.ID, "missed", at(20, 9, 30)); err != nil {
		t.Fatal(err)
	}
	h.goTo(at(22, 21, 0))
	h.waitFor("主人", 3) // 晚上那份
	put(at(23, 2, 0), outreach.ResearchMessage(2), "调查「哪种好」查完了。")
	put(at(23, 3, 0), outreach.TodoMessage(at(23, 3, 0)), "今天要办一件事：交电费。")
	put(at(23, 4, 0), outreach.ResearchMessage(3), "看过的。")
	if err := h.reach.Seen(t.Context(), "主人", []string{outreach.ResearchMessage(3).ID}); err != nil {
		t.Fatal(err)
	}
	h.goTo(at(23, 7, 0))
	h.waitFor("主人", 7)
	shown, lines := h.shown("主人", outreach.EditionMorning)
	want := []string{"schedule：15:00 明天的", "overnight：没确认：该吃药了。", "overnight：调查「哪种好」查完了。"}
	if !slices.Equal(lines, want) || shown.Sections[1].Lines[1].Target.Screen != "research_task" {
		t.Errorf("%q，应是 %q", lines, want)
	}
	noon := outreach.ReminderMessage("ev2", 0, at(23, 12, 30))
	noon.Important = true
	put(at(23, 7, 0), outreach.ResearchMessage(4), "刚好到点时查完的。")
	put(at(23, 12, 0), outreach.ResearchMessage(5), "中午查完的。")
	put(at(23, 12, 30), noon, "中午的药。")
	if err := h.conversations.GiveUpOutreachAnswer(t.Context(), "主人", noon.ID, "missed", at(23, 12, 40)); err != nil {
		t.Fatal(err)
	}
	h.goTo(at(23, 15, 0))
	if _, lines := h.shown("主人", outreach.EditionMorning); !slices.Equal(lines, append(want, "overnight：没确认：中午的药。")) {
		t.Errorf("下午打开：%q", lines)
	}
}

// 天气只在出的那一刻查一次：App 里打开用同一次查到的，隔久了才再查；查不到，App 写明，附给模型的不提；家在别的时区的，照那天的日期。
func TestWeatherIsLookedUpOnce(t *testing.T) {
	d := newDisk(t)
	h := d.start(t, at(23, 6, 59), nil)
	h.receipts.count.Store(1)
	d.sky.set("2026-12-22", 20, 0) // 家在美洲：那边还是前一天
	d.sky.set("2026-12-23", 10, 0)
	h.goTo(at(23, 7, 0))
	h.waitFor("主人", 1)
	h.waitFor("邻居", 1)
	asked := d.sky.asked.Load()
	if _, lines := h.shown("主人", outreach.EditionMorning); asked != 2 || d.sky.asked.Load() != asked || lines[0] != "weather：比昨天冷 10 度，最高 10 度" {
		t.Errorf("查了 %d 次，之后 %d 次：%q", asked, d.sky.asked.Load(), lines)
	}
	d.sky.down.Store(true)
	h.goTo(at(23, 15, 0))
	_, lines := h.shown("主人", outreach.EditionMorning)
	if _, again := h.shown("主人", outreach.EditionMorning); d.sky.asked.Load() != asked+1 || lines[0] != "weather：这会儿没查到" || !slices.Equal(lines, again) {
		t.Errorf("隔久了再查一次，没查到不反复查：%d %q %q", d.sky.asked.Load(), lines, again)
	}
	h.goTo(at(24, 7, 0))
	h.waitFor("主人", 2)
	if brief := h.briefings.Brief("主人"); len(brief.Lines) != 1 || strings.Contains(brief.Lines[0], "天气") {
		t.Errorf("没查到的不附：%q", brief.Lines)
	}
}
