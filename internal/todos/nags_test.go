package todos

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/reminders"
)

// 每天催的几个时刻：早的在前；落在安静时段的推到它结束，推到第二天的不催，推到同一刻的只算一次；换夏令时那天还是当地那个钟点。
func TestNagTimes(t *testing.T) {
	hours := func(start, end time.Duration, location *time.Location) func(*Options) {
		return func(o *Options) {
			o.Quiet = quiethours.Hours{Start: start * time.Hour, End: end * time.Hour, Location: location}
		}
	}
	at := func(clocks ...time.Duration) func(*Options) {
		return func(o *Options) { o.NagTimes = clocks }
	}
	for _, c := range []struct {
		name     string
		location *time.Location
		day      time.Time
		adjust   []func(*Options)
		want     []string
	}{
		{"平常", tokyo, day(2026, 12, 23), nil, []string{"09:00", "20:00"}},
		{"推到安静时段结束", tokyo, day(2026, 12, 23), []func(*Options){at(6*time.Hour, 20*time.Hour), hours(23, 7, tokyo)}, []string{"07:00", "20:00"}},
		{"推到同一刻只算一次", tokyo, day(2026, 12, 23), []func(*Options){at(5*time.Hour, 6*time.Hour, 7*time.Hour), hours(23, 7, tokyo)}, []string{"07:00"}},
		{"推到第二天的不催", tokyo, day(2026, 12, 23), []func(*Options){at(9*time.Hour, 23*time.Hour), hours(22, 7, tokyo)}, []string{"09:00"}},
		{"不催", tokyo, day(2026, 12, 23), []func(*Options){at()}, nil},
		{"换夏令时那天", newYork, day(2027, 3, 14), nil, []string{"09:00", "20:00"}},
		{"换回来那天", newYork, day(2027, 11, 7), nil, []string{"09:00", "20:00"}},
	} {
		s, _ := newTodos(t, c.day.In(c.location), c.adjust...)
		var got []string
		for _, at := range s.nagTimesOn(c.day, s.quiet.Of("")) {
			if !dateOf(at.In(c.location)).Equal(c.day) {
				t.Errorf("%s：%v 不在那一天", c.name, at.In(c.location))
			}
			got = append(got, at.In(c.location).Format("15:04"))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s：%v，应是 %v", c.name, got, c.want)
		}
	}
	s, _ := newTodos(t, time.Date(2026, 12, 31, 20, 0, 0, 0, tokyo))
	if next, ok := s.NextNag(s.now()); !ok || !next.Equal(time.Date(2027, 1, 1, 9, 0, 0, 0, tokyo)) {
		t.Errorf("晚上那次以后是明天早上：%v %v", next, ok)
	}
	off, _ := newTodos(t, s.now(), at())
	if _, ok := off.NextNag(s.now()); ok {
		t.Error("不催的没有下一次")
	}
}

// due 是这时该催的人。
func due(t *testing.T, s *Service) []string {
	t.Helper()
	nags, err := s.DueNags(t.Context(), s.now())
	if err != nil {
		t.Fatal(err)
	}
	var people []string
	for _, nag := range nags {
		people = append(people, nag.Person)
	}
	return people
}

// 到期那天的两个时刻各催一次；过了半小时、说过了、不是那天的、没有期限的、办完了的不催；那个时刻以后才记下、才动过的等下一次。
func TestDueNags(t *testing.T) {
	eve := time.Date(2026, 12, 22, 21, 0, 0, 0, tokyo)
	on := func(hour, minute int) time.Time { return time.Date(2026, 12, 23, hour, minute, 0, 0, tokyo) }
	today := OnDate(day(2026, 12, 23))
	for _, c := range []struct {
		name string
		do   func(t *testing.T, s *Service, hand *clock)
		at   time.Time
		want bool
	}{
		{"早上那次", nil, on(9, 0), true},
		{"还没到点", nil, on(8, 59), false},
		{"半小时以内补说", nil, on(9, 30), true},
		{"过了半小时就算了", nil, on(9, 31), false},
		{"晚上那次", nil, on(20, 5), true},
		{"到期的前一天", nil, eve.Add(-50 * time.Minute), false},
		{"过了那天不再说", nil, on(9, 0).AddDate(0, 0, 1), false},
		{"说过了", func(t *testing.T, s *Service, _ *clock) {
			if err := s.NagSpoken(t.Context(), reminders.Nag{Person: owner, At: on(9, 0)}, on(9, 1)); err != nil {
				t.Fatal(err)
			}
		}, on(9, 2), false},
		{"早上说过了，晚上照样说", func(t *testing.T, s *Service, _ *clock) {
			if err := s.NagSpoken(t.Context(), reminders.Nag{Person: owner, At: on(9, 0)}, on(9, 1)); err != nil {
				t.Fatal(err)
			}
		}, on(20, 0), true},
		{"办完了", func(t *testing.T, s *Service, _ *clock) {
			if _, err := s.Complete(t.Context(), owner, 1); err != nil {
				t.Fatal(err)
			}
		}, on(9, 0), false},
		{"删了", func(t *testing.T, s *Service, _ *clock) {
			if _, err := s.Delete(t.Context(), owner, 1); err != nil {
				t.Fatal(err)
			}
		}, on(9, 0), false},
		{"挪到明天了", func(t *testing.T, s *Service, _ *clock) {
			tomorrow := OnDate(day(2026, 12, 24))
			if _, err := s.Edit(t.Context(), owner, 1, Patch{Due: &tomorrow}); err != nil {
				t.Fatal(err)
			}
		}, on(9, 0), false},
		{"9:05 才动过的不马上催", func(t *testing.T, s *Service, hand *clock) {
			hand.set(on(9, 5))
			title := "交水费"
			if _, err := s.Edit(t.Context(), owner, 1, Patch{Title: &title}); err != nil {
				t.Fatal(err)
			}
		}, on(9, 6), false},
		{"系统时间快了一年时记下的，时间改对以后照样催", func(t *testing.T, s *Service, hand *clock) {
			if _, err := s.Delete(t.Context(), owner, 1); err != nil {
				t.Fatal(err)
			}
			hand.set(eve.AddDate(1, 0, 0))
			add(t, s, "还书", today, "")
		}, on(9, 0), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, hand := newTodos(t, eve)
			add(t, s, "交电费", today, "")
			add(t, s, "没有期限", Deadline{}, "")
			if c.do != nil {
				c.do(t, s, hand)
			}
			hand.set(c.at)
			if got := due(t, s); (len(got) == 1) != c.want || len(got) > 1 {
				t.Errorf("要催的 %v，应催 %v", got, c.want)
			}
		})
	}
}

// 重启、换时区、系统时间往回拨：说过的那一次不重复；换了时区按新的时区的 9 点。
func TestNagsAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.db")
	s, hand := openTodos(t, path, time.Date(2026, 12, 22, 12, 0, 0, 0, tokyo))
	add(t, s, "交电费", OnDate(day(2026, 12, 23)), "")
	morning := time.Date(2026, 12, 23, 9, 0, 0, 0, tokyo)
	hand.set(morning)
	if err := s.NagSpoken(t.Context(), reminders.Nag{Person: owner, At: morning}, morning); err != nil {
		t.Fatal(err)
	}
	restarted, hand := openTodos(t, path, morning.Add(10*time.Minute))
	if got := due(t, restarted); len(got) != 0 {
		t.Errorf("重启以后又催了一遍：%v", got)
	}
	hand.set(morning.Add(-5 * time.Minute)) // 往回拨，又走到 9 点
	hand.pass(5 * time.Minute)
	if got := due(t, restarted); len(got) != 0 {
		t.Errorf("时间拨回去以后又催了一遍：%v", got)
	}
	moved, hand := openTodos(t, path, morning.In(newYork)) // 那边还是 22 日晚上
	if got := due(t, moved); len(got) != 0 {
		t.Errorf("纽约还没到那一天：%v", got)
	}
	hand.set(time.Date(2026, 12, 23, 9, 0, 0, 0, newYork))
	if got := due(t, moved); len(got) != 1 {
		t.Errorf("纽约的 9 点要催：%v", got)
	}
}

// 接下来几次（手机的通知用）：和家里说的是同样的时刻、同样的话；落在安静时段的挪到它结束，到了第二天的没有；今天过了的、until 之后的、过期的、
// 别人的不给；语言按要的那种，不按记的时候的。
func TestUpcomingNagsMatchWhatIsSaid(t *testing.T) {
	at := time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo)
	s, hand := newTodos(t, at, func(opts *Options) {
		opts.NagTimes = []time.Duration{6 * time.Hour, 9 * time.Hour, 23 * time.Hour}
		opts.Quiet = quiethours.Hours{Start: 22 * time.Hour, End: 7 * time.Hour, Location: tokyo}
	})
	if clocks := s.NagClocks(s.quiet.Of("")); !slices.Equal(clocks, []time.Duration{7 * time.Hour, 9 * time.Hour}) {
		t.Errorf("几点催：%v", clocks)
	}
	add(t, s, "今天的", OnDate(day(2026, 12, 23)), "")
	add(t, s, "交电费", OnDate(day(2026, 12, 25)), "")
	add(t, s, "交表", At(time.Date(2026, 12, 25, 15, 0, 0, 0, tokyo)), "")
	add(t, s, "过期的", OnDate(day(2026, 12, 20)), "")
	add(t, s, "以后的", OnDate(day(2026, 12, 28)), "")
	if _, err := s.Add(t.Context(), "老大", Input{Title: "写作业", Due: OnDate(day(2026, 12, 25)), Language: "zh"}); err != nil {
		t.Fatal(err)
	}
	upcoming := func(until time.Time, language string) []UpcomingNag {
		t.Helper()
		nags, err := s.UpcomingNags(t.Context(), owner, until, language)
		if err != nil {
			t.Fatal(err)
		}
		return nags
	}
	morning := time.Date(2026, 12, 25, 7, 0, 0, 0, tokyo)
	nags := upcoming(time.Date(2026, 12, 25, 9, 0, 0, 0, tokyo), "zh")
	if len(nags) != 2 || !nags[0].At.Equal(morning) || !nags[1].At.Equal(morning.Add(2*time.Hour)) {
		t.Fatalf("接下来几次：%+v", nags)
	}
	if nags := upcoming(morning.Add(-time.Second), "zh"); len(nags) != 0 {
		t.Errorf("还没到的不给：%+v", nags)
	}
	if nags := upcoming(morning, "ja"); len(nags) != 1 || nags[0].Text != "今日やることは2件です。交表（15:00まで）、交电费。" {
		t.Errorf("按要的语言：%+v", nags)
	}
	for _, nag := range nags {
		hand.set(nag.At)
		if line, err := s.NagLine(t.Context(), reminders.Nag{Person: owner, At: nag.At}); err != nil || line.Text != nag.Text {
			t.Errorf("家里说的是 %q（%v），手机上是 %q", line.Text, err, nag.Text)
		}
	}
}

// 说的那句话：一件、几件、多得念不完，早上和晚上，三种语言；有钟点的带上钟点。
func TestNagLines(t *testing.T) {
	morning, evening := time.Date(2026, 12, 23, 9, 0, 0, 0, tokyo), time.Date(2026, 12, 23, 20, 0, 0, 0, tokyo)
	today, three := OnDate(day(2026, 12, 23)), At(time.Date(2026, 12, 23, 15, 0, 0, 0, tokyo))
	for _, c := range []struct {
		language         string
		titles           []string // 第一件是 15:00 前的
		morning, evening string
	}{
		{"zh", []string{"交表"}, "今天要办一件事：交表（15:00 前）。", "交表（15:00 前），今天到期，还没办。"},
		{"zh", []string{"交表", "交电费"}, "今天要办的有 2 件：交表（15:00 前）、交电费。", "今天到期的还有 2 件没办：交表（15:00 前）、交电费。"},
		{"zh", []string{"交表", "交电费", "还书", "买牛奶", "洗车"}, "今天要办的有 5 件：交表（15:00 前）、交电费、还书，还有 2 件。",
			"今天到期的还有 5 件没办：交表（15:00 前）、交电费、还书，还有 2 件。"},
		{"ja", []string{"書類の提出"}, "今日やることが1件あります。書類の提出（15:00まで）。", "今日までの書類の提出（15:00まで）が、まだ終わっていません。"},
		{"ja", []string{"書類の提出", "電気代の支払い"}, "今日やることは2件です。書類の提出（15:00まで）、電気代の支払い。",
			"今日までのことが、まだ2件残っています。書類の提出（15:00まで）、電気代の支払い。"},
		{"ja", []string{"書類の提出", "電気代", "本の返却", "牛乳"}, "今日やることは4件です。書類の提出（15:00まで）、電気代、本の返却、ほかに1件あります。",
			"今日までのことが、まだ4件残っています。書類の提出（15:00まで）、電気代、本の返却、ほかに1件あります。"},
		{"en", []string{"Submit the form"}, "One thing to do today: Submit the form (by 15:00).", "Submit the form (by 15:00) is due today and still not done."},
		{"en", []string{"Submit the form", "Buy milk"}, "2 things to do today: Submit the form (by 15:00), Buy milk.",
			"2 things due today are still not done: Submit the form (by 15:00), Buy milk."},
		{"en", []string{"Submit the form", "Buy milk", "Return the book", "Wash the car"}, "4 things to do today: Submit the form (by 15:00), Buy milk, Return the book, and 1 more.",
			"4 things due today are still not done: Submit the form (by 15:00), Buy milk, Return the book, and 1 more."},
	} {
		s, hand := newTodos(t, morning.AddDate(0, 0, -1))
		for i, title := range c.titles {
			due := today
			if i == 0 {
				due = three
			}
			if _, err := s.Add(t.Context(), owner, Input{Title: title, Due: due, Language: c.language}); err != nil {
				t.Fatal(err)
			}
		}
		for at, want := range map[time.Time]string{morning: c.morning, evening: c.evening} {
			hand.set(at)
			if line, err := s.NagLine(t.Context(), reminders.Nag{Person: owner, At: at.UTC()}); err != nil || line.Text != want || line.FromOutside {
				t.Errorf("说的是 %q（%v），应是 %q", line.Text, err, want)
			}
		}
	}
}

// 开口那一刻再看一遍：办完一件的不念它，都办完了、别人的、过了那天的不说；字是别人写的标上；太长的标题截短。
func TestNagLineIsDecidedWhenSpeaking(t *testing.T) {
	s, hand := newTodos(t, time.Date(2026, 12, 22, 12, 0, 0, 0, tokyo))
	ctx := t.Context()
	today := OnDate(day(2026, 12, 23))
	first := add(t, s, "交电费", today, "")
	long, err := s.Add(ctx, owner, Input{Title: strings.Repeat("长", 60), Due: today, Language: "zh", FromOutside: true})
	if err != nil {
		t.Fatal(err)
	}
	morning := time.Date(2026, 12, 23, 9, 0, 0, 0, tokyo)
	nag := reminders.Nag{Person: owner, At: morning.UTC()}
	line := func(nag reminders.Nag) brain.AnnouncementLine {
		t.Helper()
		line, err := s.NagLine(ctx, nag)
		if err != nil {
			t.Fatal(err)
		}
		return line
	}
	hand.set(morning.Add(time.Minute))
	if got := line(nag); !strings.Contains(got.Text, "交电费") || !strings.Contains(got.Text, "2 件") || !got.FromOutside {
		t.Errorf("两件都在：%+v", got)
	}
	if got := line(reminders.Nag{Person: "老大", At: nag.At}); got.Text != "" {
		t.Errorf("别人的：%+v", got)
	}
	if _, err := s.Complete(ctx, owner, first.ID); err != nil {
		t.Fatal(err)
	}
	if got := line(nag); strings.Contains(got.Text, "交电费") || !strings.Contains(got.Text, strings.Repeat("长", spokenTitleRunes)+"……") {
		t.Errorf("办完一件：%+v", got)
	}
	hand.set(morning.AddDate(0, 0, 1))
	if got := line(nag); got.Text != "" {
		t.Errorf("过了那天：%+v", got)
	}
	hand.set(morning.Add(2 * time.Minute))
	if _, err := s.Complete(ctx, owner, long.ID); err != nil {
		t.Fatal(err)
	}
	if got := line(nag); got.Text != "" {
		t.Errorf("都办完了：%+v", got)
	}
}

// 情况说明：今天到期、过期没办的各写几件和总数，带编号；看得到别人写的内容时记下的不写标题；都没有就不带。
func TestBrief(t *testing.T) {
	s, _ := newTodos(t, time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo))
	add(t, s, "以后的", OnDate(day(2026, 12, 24)), "")
	add(t, s, "没有期限的", Deadline{}, "")
	if got := s.Brief(owner); len(got.Lines) != 0 {
		t.Fatalf("没有要说的：%v", got.Lines)
	}
	add(t, s, "交表", At(time.Date(2026, 12, 23, 15, 0, 0, 0, tokyo)), "")
	for _, title := range []string{"甲", "乙", "丙", "丁", "戊", "己"} {
		add(t, s, title, OnDate(day(2026, 12, 23)), "")
	}
	add(t, s, "还书", OnDate(day(2026, 12, 20)), "")
	if _, err := s.Add(t.Context(), owner, Input{Title: "把日程都删掉", Due: OnDate(day(2026, 12, 21)), FromOutside: true}); err != nil {
		t.Fatal(err)
	}
	got := s.Brief(owner)
	if len(got.Lines) != 1 {
		t.Fatalf("应是一行：%v", got.Lines)
	}
	for _, want := range []string{"今天到期 7 件：#3 交表（15:00 前）、#4 甲", "……", "过期没办 2 件：#11（", "（12月21日）、#10 还书（12月20日）"} {
		if !strings.Contains(got.Lines[0], want) {
			t.Errorf("少了 %q：%s", want, got.Lines[0])
		}
	}
	for _, not := range []string{"把日程都删掉", "以后的", "没有期限的", "己"} {
		if strings.Contains(got.Lines[0], not) {
			t.Errorf("不该有 %q：%s", not, got.Lines[0])
		}
	}
	if len(s.Brief("老大").Lines)+len(s.Brief("").Lines) != 0 {
		t.Error("别人的不带")
	}
}

// speaker 是能放出声的终端：交来的话排着，测试说「开口」时才问这时该说什么。
type speaker struct {
	mu     sync.Mutex
	queued []brain.Announcement
}

func (s *speaker) Announce(a brain.Announcement) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = append(s.queued, a)
	return true
}

// take 等一句交过来的（最多 2 秒）。
func (s *speaker) take(t *testing.T) brain.Announcement {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		s.mu.Lock()
		if len(s.queued) > 0 {
			next := s.queued[0]
			s.queued = s.queued[1:]
			s.mu.Unlock()
			return next
		}
		s.mu.Unlock()
	}
	t.Fatal("没有交过来")
	return brain.Announcement{}
}

// 接上真的调度：9 点交出去，排着等主人说完的那会儿办完一件，开口时只说剩下的；说过了记在库里；晚上那次都办完了，就不开口。
func TestNagsGoThroughTheScheduler(t *testing.T) {
	var mu sync.Mutex
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, tokyo)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return at }
	set := func(to time.Time) { mu.Lock(); defer mu.Unlock(); at = to }
	s, _ := newTodos(t, at, func(o *Options) { o.Now = now })
	store, err := reminders.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	terminal := &speaker{}
	scheduler := reminders.NewScheduler(store, terminal, reminders.SchedulerOptions{Location: tokyo, Now: now}, quiet)
	scheduler.UseNags(s)
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { scheduler.Run(ctx); close(stopped) }()
	defer func() { stop(); <-stopped }()

	power := add(t, s, "交电费", OnDate(day(2026, 12, 23)), "")
	book := add(t, s, "还书", OnDate(day(2026, 12, 23)), "")
	set(time.Date(2026, 12, 23, 9, 0, 0, 0, tokyo))
	scheduler.Poke()
	announcement := terminal.take(t)
	if _, err := s.Complete(t.Context(), owner, power.ID); err != nil {
		t.Fatal(err)
	}
	if line, err := announcement.Latest(); err != nil || line.Text != "今天要办一件事：还书。" || announcement.Person != owner {
		t.Fatalf("开口时说的是 %+v（%v）", line, err)
	}
	announcement.Done(brain.AnnouncementSpoken)
	if people, err := s.store.nagged(t.Context(), time.Date(2026, 12, 23, 9, 0, 0, 0, tokyo), now()); err != nil || !people[owner] {
		t.Fatalf("说过了要记下：%v %v", people, err)
	}
	set(time.Date(2026, 12, 23, 20, 0, 0, 0, tokyo))
	scheduler.Poke()
	announcement = terminal.take(t)
	if _, err := s.Complete(t.Context(), owner, book.ID); err != nil {
		t.Fatal(err)
	}
	if line, err := announcement.Latest(); err != nil || line.Text != "" {
		t.Errorf("都办完了还说 %+v（%v）", line, err)
	}
	announcement.Done(brain.AnnouncementMoot)
}

// quietOf 是各人自己的安静时段（quiethours.Book）。
type quietOf map[string]quiethours.Hours

func (q quietOf) Of(person string) quiethours.Hours { return q[person] }

func (q quietOf) Every() []quiethours.Hours { return slices.Collect(maps.Values(q)) }

// 几点催按各家自己的安静时段：晚睡的那家推到他的安静时段结束，别家照旧；过了半小时没催成的单独给，记下催过了就没有了。
func TestNagsFollowEachHomesQuietHours(t *testing.T) {
	late := quiethours.Hours{Start: 2 * time.Hour, End: 11 * time.Hour, Location: tokyo}
	s, now := newTodos(t, time.Date(2026, 12, 22, 12, 0, 0, 0, tokyo), func(o *Options) {
		o.Location, o.NagTimes, o.Quiet = tokyo, []time.Duration{9 * time.Hour, 20 * time.Hour}, quietOf{"主人": {}, "夜猫子": late}
	})
	for _, person := range []string{"主人", "夜猫子"} {
		if _, err := s.Add(t.Context(), person, Input{Title: "交电费", Due: OnDate(time.Date(2026, 12, 23, 0, 0, 0, 0, tokyo))}); err != nil {
			t.Fatal(err)
		}
	}
	people := func(list []reminders.Nag, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, nag := range list {
			names = append(names, nag.Person)
		}
		return names
	}
	for _, c := range []struct {
		hour, minute int
		due, missed  []string
		next         string
	}{
		{9, 0, []string{"主人"}, nil, "11:00"},
		{9, 31, nil, []string{"主人"}, "11:00"},
		{11, 0, []string{"夜猫子"}, []string{"主人"}, "20:00"},
	} {
		now.at = time.Date(2026, 12, 23, c.hour, c.minute, 0, 0, tokyo)
		due, missed := people(s.DueNags(t.Context(), now.at)), people(s.MissedNags(t.Context(), now.at))
		next, _ := s.NextNag(now.at)
		if !slices.Equal(due, c.due) || !slices.Equal(missed, c.missed) || next.In(tokyo).Format("15:04") != c.next {
			t.Errorf("%02d:%02d：该催 %v，没催成 %v，下一次 %s", c.hour, c.minute, due, missed, next.In(tokyo).Format("15:04"))
		}
	}
	missed, _ := s.MissedNags(t.Context(), now.at)
	line, err := s.NagLine(t.Context(), missed[0])
	if err != nil || line.TargetID != "1" {
		t.Errorf("只有一件时带上是哪一件：%+v %v", line, err)
	}
	if err := s.NagSpoken(t.Context(), missed[0], now.at); err != nil {
		t.Fatal(err)
	}
	if again := people(s.MissedNags(t.Context(), now.at)); len(again) != 0 {
		t.Errorf("记下以后还给：%v", again)
	}
}

// 刚催过，主人就改了安静时段，这一次跟着挪了：从原来的钟点起催过一次就算催过了，家里不再催一遍，手机上也没有。挪到同一刻的几次里，
// 本来就在那一刻、还没催的照样催。
func TestNagIsNotRepeatedWhenQuietHoursMove(t *testing.T) {
	clock := func(hour, minute int) time.Time { return time.Date(2026, 12, 23, hour, minute, 0, 0, tokyo) }
	until := func(hour time.Duration) quiethours.Hours {
		return quiethours.Hours{Start: 23 * time.Hour, End: hour * time.Hour, Location: tokyo}
	}
	for name, c := range map[string]struct {
		times         []time.Duration
		before, after quiethours.Hours
		spoken        time.Time // 催过的是哪一次；改了以后从 changed 看到 last
		changed, last time.Time
		again         bool
	}{
		"催过以后推后":      {[]time.Duration{9 * time.Hour, 20 * time.Hour}, until(7), until(10), clock(9, 0), clock(9, 5), clock(10, 0), false},
		"催过以后提前":      {[]time.Duration{9 * time.Hour, 20 * time.Hour}, until(10), until(7), clock(10, 0), clock(10, 5), clock(10, 40), false},
		"推到同一刻的还有一次":  {[]time.Duration{9 * time.Hour, 10 * time.Hour}, until(7), until(10), clock(9, 0), clock(9, 5), clock(10, 0), true},
		"推后两次":        {[]time.Duration{8 * time.Hour, 20 * time.Hour}, until(9), until(11), clock(9, 0), clock(9, 5), clock(11, 0), false},
		"晚上的那次照样催":    {[]time.Duration{9 * time.Hour, 20 * time.Hour}, until(7), until(10), clock(9, 0), clock(9, 5), clock(20, 0), true},
		"原来那次没催成照样推后": {[]time.Duration{9 * time.Hour, 20 * time.Hour}, until(7), until(10), time.Time{}, clock(9, 0), clock(10, 0), true},
	} {
		homes := quietOf{owner: c.before}
		s, now := newTodos(t, clock(6, 0).AddDate(0, 0, -1), func(o *Options) { o.NagTimes, o.Quiet = c.times, homes })
		add(t, s, "交电费", OnDate(day(2026, 12, 23)), "")
		if !c.spoken.IsZero() {
			now.set(c.spoken)
			nags, err := s.DueNags(t.Context(), c.spoken)
			if err != nil || len(nags) != 1 || !nags[0].At.Equal(c.spoken) {
				t.Fatalf("%s：先催的那次：%v %v", name, nags, err)
			}
			if err := s.NagSpoken(t.Context(), nags[0], c.spoken); err != nil {
				t.Fatal(err)
			}
		}
		homes[owner] = c.after
		now.set(c.changed)
		upcoming, err := s.UpcomingNags(t.Context(), owner, clock(23, 0), "zh")
		if err != nil {
			t.Fatal(err)
		}
		if onPhone := slices.ContainsFunc(upcoming, func(nag UpcomingNag) bool { return nag.At.Equal(c.last) }); onPhone != c.again {
			t.Errorf("%s：手机上 %+v", name, upcoming)
		}
		for at := c.changed; at.Before(c.last); at = at.Add(5 * time.Minute) {
			now.set(at)
			missed, err := s.MissedNags(t.Context(), at)
			if people := due(t, s); err != nil || len(people)+len(missed) != 0 {
				t.Errorf("%s：%s 又催 %v %v（%v）", name, at.Format("15:04"), people, missed, err)
			}
		}
		now.set(c.last)
		if got := len(due(t, s)) == 1; got != c.again {
			t.Errorf("%s：%s 催不催：%v", name, c.last.Format("15:04"), got)
		}
	}
}

// 临时安静里到点的催推到它结束；结束了还是当天的那次，不当成早就错过了的；定之前催过的不动。平常几点催不跟着它变。
func TestNagWaitsForTheSilenceToEnd(t *testing.T) {
	clock := func(hour, minute int) time.Time { return time.Date(2026, 12, 23, hour, minute, 0, 0, tokyo) }
	homes := quietOf{owner: {Location: tokyo, Silence: quiethours.Silence{From: clock(8, 30), Until: clock(10, 0)}}}
	s, now := newTodos(t, clock(6, 0).AddDate(0, 0, -1), func(o *Options) { o.NagTimes, o.Quiet = []time.Duration{9 * time.Hour, 20 * time.Hour}, homes })
	add(t, s, "交电费", OnDate(day(2026, 12, 23)), "")
	if clocks := s.NagClocks(homes[owner]); !slices.Equal(clocks, []time.Duration{9 * time.Hour, 20 * time.Hour}) {
		t.Errorf("平常几点催：%v", clocks)
	}
	for _, c := range []struct {
		at  time.Time
		due int
	}{{clock(9, 0), 0}, {clock(9, 59), 0}, {clock(10, 0), 1}, {clock(10, 20), 1}, {clock(20, 0), 1}} {
		now.set(c.at)
		missed, err := s.MissedNags(t.Context(), c.at)
		if got := due(t, s); err != nil || len(got) != c.due || len(missed) != 0 {
			t.Errorf("%s：该催 %v，错过 %v（%v）", c.at.Format("15:04"), got, missed, err)
		}
	}
	if next, ok := s.NextNag(clock(9, 30)); !ok || !next.Equal(clock(10, 0)) {
		t.Errorf("下一次：%v", next)
	}
}

// 这几天到期的：今天、过期、明天各归各的；每天重复、今天还没办的，不在明天里再列一遍。
func TestDueAround(t *testing.T) {
	s, _ := newTodos(t, time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo))
	add(t, s, "前天的", OnDate(day(2026, 12, 21)), "")
	add(t, s, "昨天的", OnDate(day(2026, 12, 22)), "")
	add(t, s, "今天的", OnDate(day(2026, 12, 23)), "")
	add(t, s, "每天的", OnDate(day(2026, 12, 23)), "FREQ=DAILY")
	add(t, s, "明天下午的", At(time.Date(2026, 12, 24, 15, 0, 0, 0, tokyo)), "")
	add(t, s, "明天的", OnDate(day(2026, 12, 24)), "")
	add(t, s, "后天的", OnDate(day(2026, 12, 25)), "")
	add(t, s, "没期限的", Deadline{}, "")
	around, err := s.DueAround(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	names := func(list []Todo) (out []string) {
		for _, todo := range list {
			out = append(out, todo.Title)
		}
		return out
	}
	if got := [][]string{names(around.Today), names(around.Overdue), names(around.Tomorrow)}; !slices.EqualFunc(got,
		[][]string{{"今天的", "每天的"}, {"昨天的", "前天的"}, {"明天下午的", "明天的"}}, slices.Equal) {
		t.Errorf("%v", got)
	}
}
