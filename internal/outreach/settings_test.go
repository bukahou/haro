package outreach_test

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
)

// memoryStore 是放在内存里的账号设置；broken 时存不进去。
type memoryStore struct {
	mu     sync.Mutex
	saved  map[string]accounts.OutreachSettings
	broken bool
}

func (s *memoryStore) OutreachSettings(context.Context) (map[string]accounts.OutreachSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saved == nil {
		s.saved = map[string]accounts.OutreachSettings{}
	}
	return maps.Clone(s.saved), nil
}

func (s *memoryStore) ReplaceOutreachSettings(_ context.Context, id string, settings accounts.OutreachSettings) (accounts.OutreachSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken {
		return accounts.OutreachSettings{}, errors.New("database is locked")
	}
	s.saved[id] = settings
	return settings, nil
}

// 两家互不影响；没定过的跟着默认；家里别的人照安静时段、不照本人定的路；不是本人改不了；存不进去的不生效；重启以后还在。
func TestSettingsArePerAccount(t *testing.T) {
	ctx, store := t.Context(), &memoryStore{}
	people := map[string]struct {
		account string
		owner   bool
	}{"主人": {"a1", true}, "老大": {"a1", false}, "邻居": {"a2", true}}
	accountOf := func(person string) (string, bool) { return people[person].account, people[person].owner }
	settings, err := outreach.OpenSettings(ctx, store, accountOf, night, nil)
	if err != nil {
		t.Fatal(err)
	}
	changed := 0
	settings.OnChange(func() { changed++ })
	eight, ten := 8*time.Hour, 22*time.Hour
	if _, err := settings.ChangeFor(ctx, "主人", outreach.Change{Quiet: &outreach.QuietChange{End: &eight}, Routes: map[outreach.Kind]outreach.Route{outreach.KindReminder: outreach.RouteApp}}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.ChangeFor(ctx, "老大", outreach.Change{Quiet: &outreach.QuietChange{Start: &ten}}); !errors.Is(err, outreach.ErrNotOwner) {
		t.Errorf("不是本人：%v", err)
	}
	his := quiethours.Hours{Start: night.Start, End: eight, Location: time.UTC}
	if settings.Of("主人") != his || settings.Of("老大") != his || settings.Of("邻居") != night {
		t.Errorf("安静时段：%v %v %v", settings.Of("主人"), settings.Of("老大"), settings.Of("邻居"))
	}
	if settings.RouteOf("主人", outreach.KindReminder) != outreach.RouteApp || settings.RouteOf("老大", outreach.KindReminder) != outreach.RouteSpeak ||
		settings.RouteOf("邻居", outreach.KindReminder) != outreach.RouteSpeak || settings.RouteOf("主人", outreach.KindResearch) != outreach.RouteChime {
		t.Error("走哪条路只管本人的事，没定过的照默认")
	}
	if every := settings.Every(); len(every) != 2 || changed != 1 {
		t.Errorf("用着的安静时段 %v，通知了 %d 次", every, changed)
	}

	off, on := false, true
	view, err := settings.ChangeOf(ctx, "a1", outreach.Change{Quiet: &outreach.QuietChange{Enabled: &off}})
	if err != nil || view.Quiet.Enabled || view.Quiet.End != eight || settings.Of("主人").Start != settings.Of("主人").End {
		t.Errorf("关掉：%+v %v", view, err)
	}
	if view, err = settings.ChangeOf(ctx, "a1", outreach.Change{Quiet: &outreach.QuietChange{Enabled: &on}}); err != nil || !view.Quiet.Enabled || view.Quiet.End != eight {
		t.Errorf("再打开还是原来的几点：%+v %v", view, err)
	}
	store.broken = true
	if _, err := settings.ChangeOf(ctx, "a1", outreach.Change{Routes: map[outreach.Kind]outreach.Route{outreach.KindTodo: outreach.RouteChime}}); err == nil ||
		settings.RouteOf("主人", outreach.KindTodo) != outreach.RouteSpeak {
		t.Errorf("存不进去的不生效：%v", err)
	}
	store.broken = false
	again, err := outreach.OpenSettings(ctx, store, accountOf, night, nil)
	if err != nil || again.Of("主人") != his || again.RouteOf("主人", outreach.KindReminder) != outreach.RouteApp {
		t.Errorf("重启以后：%v %v", again.Of("主人"), err)
	}
	view, err = again.ChangeOf(ctx, "a1", outreach.Change{Quiet: &outreach.QuietChange{UseDefault: true}, Routes: map[outreach.Kind]outreach.Route{outreach.KindReminder: ""}})
	if err != nil || !view.Quiet.IsDefault || again.Of("主人") != night || !view.Kinds[0].IsDefault {
		t.Errorf("回到默认：%+v %v", view, err)
	}
	for _, c := range []struct {
		change outreach.Change
		want   error
	}{
		{outreach.Change{Quiet: &outreach.QuietChange{Start: &eight, End: &eight}}, outreach.ErrSameTime},
		{outreach.Change{Routes: map[outreach.Kind]outreach.Route{"spam": outreach.RouteApp}}, outreach.ErrUnknownKind},
		{outreach.Change{Routes: map[outreach.Kind]outreach.Route{outreach.KindTodo: "shout"}}, outreach.ErrUnknownRoute},
	} {
		if _, err := again.ChangeOf(ctx, "a1", c.change); !errors.Is(err, c.want) {
			t.Errorf("%+v：%v", c.change, err)
		}
	}
}

// 临时安静：只在这段时间里和安静时段一样，每天的不动；存着，重启还在；再改时间从原来开始的那时算；提前结束马上恢复；过了的当没有。
// 过去的、超过一天的退回；只有本人能改；两家互不影响。
func TestSilence(t *testing.T) {
	ctx, store := t.Context(), &memoryStore{}
	now := noon
	clock := func() time.Time { return now }
	accountOf := func(person string) (string, bool) { return "a-" + person, person != "老大" }
	open := func() *outreach.Settings {
		settings, err := outreach.OpenSettings(ctx, store, accountOf, night, clock)
		if err != nil {
			t.Fatal(err)
		}
		return settings
	}
	settings := open()
	until := func(after time.Duration) *time.Time { at := now.Add(after); return &at }
	for after, want := range map[time.Duration]error{0: outreach.ErrSilencePast, -time.Hour: outreach.ErrSilencePast, 25 * time.Hour: outreach.ErrSilenceTooLong} {
		if _, err := settings.ChangeFor(ctx, "主人", outreach.Change{QuietUntil: until(after)}); !errors.Is(err, want) {
			t.Errorf("安静到 %v 以后：%v", after, err)
		}
	}
	if _, err := settings.ChangeFor(ctx, "老大", outreach.Change{QuietUntil: until(time.Hour)}); !errors.Is(err, outreach.ErrNotOwner) {
		t.Errorf("不是本人：%v", err)
	}
	view, err := settings.ChangeFor(ctx, "主人", outreach.Change{QuietUntil: until(2 * time.Hour)})
	if err != nil || !view.QuietUntil.Equal(now.Add(2*time.Hour)) || view.Quiet.Start != night.Start || !view.Quiet.IsDefault {
		t.Fatalf("定下：%+v %v", view, err)
	}
	now = now.Add(time.Hour)
	settings = open() // 重启
	if quiet, ends := settings.Of("主人").At(now); !quiet || !ends.Equal(noon.Add(2*time.Hour)) {
		t.Errorf("重启还在：%v %v", quiet, ends)
	}
	if quiet, _ := settings.Of("邻居").At(now); quiet {
		t.Error("别家不受影响")
	}
	if _, err := settings.ChangeFor(ctx, "主人", outreach.Change{QuietUntil: until(3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if silence := settings.Of("主人").Silence; !silence.From.Equal(noon) || !silence.Until.Equal(noon.Add(4*time.Hour)) {
		t.Errorf("改到更晚，从原来开始的那时算：%+v", silence)
	}
	if view, err = settings.ChangeFor(ctx, "主人", outreach.Change{EndQuiet: true}); err != nil || !view.QuietUntil.IsZero() {
		t.Errorf("提前结束：%+v %v", view, err)
	}
	if quiet, _ := settings.Of("主人").At(now); quiet {
		t.Error("结束了马上恢复")
	}
	if _, err := settings.ChangeFor(ctx, "主人", outreach.Change{EndQuiet: true}); err != nil {
		t.Errorf("没有临时安静时结束，不算错：%v", err)
	}
	if _, err := settings.ChangeFor(ctx, "主人", outreach.Change{QuietUntil: until(outreach.MaxSilence)}); err != nil {
		t.Errorf("正好一天：%v", err)
	}
	now = now.Add(outreach.MaxSilence)
	if view, _ := settings.ViewFor("主人"); !view.QuietUntil.IsZero() {
		t.Errorf("过了的当没有：%v", view.QuietUntil)
	}
}

// 临时安静里：自己定的提醒照响，调查只放 App，要办的推到结束以后（刚催过的不再催）。
func TestSilenceFollowsTheQuietHoursRules(t *testing.T) {
	f := newFamily(t, t.TempDir(), noon)
	device := f.connect(voice{}, false)
	if _, err := f.settings.ChangeOf(t.Context(), "a1", outreach.Change{QuietUntil: new(noon.Add(2 * time.Hour))}); err != nil {
		t.Fatal(err)
	}
	f.remind("该吃药了。", false)
	f.pass(time.Minute)
	device.saidLines(t, 1)
	results := make(chan brain.AnnouncementOutcome, 1)
	for _, kind := range []outreach.Kind{outreach.KindResearch, outreach.KindBriefing} {
		f.reach.Tell(occasion(kind, results), outreach.RouteSpeak, noon.Add(time.Hour))
		if outcome := wait(t, results); outcome != brain.AnnouncementPosted {
			t.Errorf("%s：只放 App：%v", kind, outcome)
		}
	}
	if plan := f.reach.PlanAt("主人", outreach.KindTodo, "", noon.Add(time.Hour)); plan.Route != outreach.RouteApp || !plan.QuietUntil.Equal(noon.Add(2*time.Hour)) {
		t.Errorf("要办的：%+v", plan)
	}
	if plan := f.reach.PlanAt("主人", outreach.KindTodo, "", noon.Add(2*time.Hour)); plan.Route != outreach.RouteSpeak {
		t.Errorf("到点恢复：%+v", plan)
	}
	if device.rung() != 0 {
		t.Error("安静着响了")
	}
}

// 简报点不点得开只看是不是今天的那一份（家里的时区）：过了零点，前一天的就打不开了；别的消息不给是哪一份。
func TestOnlyTodaysBriefingOpens(t *testing.T) {
	home := time.FixedZone("家里", 9*60*60)
	lastMinute := time.Date(2026, 12, 23, 23, 59, 0, 0, home)
	evening, morning := *outreach.BriefingMessage(lastMinute, outreach.EditionEvening), *outreach.BriefingMessage(lastMinute, outreach.EditionMorning)
	for name, c := range map[string]struct {
		message brain.Outreach
		now     time.Time
		want    outreach.Edition
	}{
		"当天的":          {evening, lastMinute, outreach.EditionEvening},
		"当天早上的":        {morning, lastMinute, outreach.EditionMorning},
		"过了零点":         {evening, lastMinute.Add(time.Minute), ""},
		"昨天的":          {morning, lastMinute.AddDate(0, 0, 1), ""},
		"简报里的一行（没有编号）": {brain.Outreach{Target: evening.Target}, lastMinute, ""},
		"别的消息":         {*outreach.TodoMessage(lastMinute), lastMinute, ""},
	} {
		if got := outreach.OpenableEdition(c.message, c.now); got != c.want {
			t.Errorf("%s：%q，应是 %q", name, got, c.want)
		}
	}
}

// 简报的时间、开关：没定过的跟着默认；只写几点也算打开；关掉再打开还是原来的几点；能定的范围；没有的一份退回。
func TestBriefingSchedule(t *testing.T) {
	settings, err := outreach.OpenSettings(t.Context(), &memoryStore{}, func(string) (string, bool) { return "a1", true }, night, nil)
	if err != nil {
		t.Fatal(err)
	}
	change := func(edition outreach.Edition, change outreach.BriefingChange) error {
		_, err := settings.ChangeOf(t.Context(), "a1", outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{edition: change}})
		return err
	}
	clock := func(hour, minute time.Duration) *time.Duration { at := hour*time.Hour + minute*time.Minute; return &at }
	expect := func(what string, enabled, isDefault bool, at time.Duration) {
		t.Helper()
		if got := settings.BriefingOf("主人", outreach.EditionMorning); got.Enabled != enabled || got.IsDefault != isDefault || got.At != at || got.Default != 7*time.Hour {
			t.Errorf("%s：%+v", what, got)
		}
	}
	expect("没定过", true, true, 7*time.Hour)
	if evening := settings.BriefingOf("主人", outreach.EditionEvening); !evening.Enabled || evening.At != 21*time.Hour {
		t.Errorf("晚上那份：%+v", evening)
	}
	for _, step := range []struct {
		what    string
		change  outreach.BriefingChange
		enabled bool
		at      time.Duration
	}{
		{"改几点", outreach.BriefingChange{At: clock(8, 15)}, true, *clock(8, 15)},
		{"关掉", outreach.BriefingChange{Enabled: new(false)}, false, *clock(8, 15)},
		{"再打开", outreach.BriefingChange{Enabled: new(true)}, true, *clock(8, 15)},
		{"关着改几点就打开", outreach.BriefingChange{Enabled: new(false)}, false, *clock(8, 15)},
		{"最晚", outreach.BriefingChange{At: clock(11, 30)}, true, *clock(11, 30)},
	} {
		if err := change(outreach.EditionMorning, step.change); err != nil {
			t.Fatal(err)
		}
		expect(step.what, step.enabled, false, step.at)
	}
	var outOfRange *outreach.BriefingTimeError
	if err := change(outreach.EditionMorning, outreach.BriefingChange{At: clock(11, 31)}); !errors.As(err, &outOfRange) || outOfRange.Latest != *clock(11, 30) {
		t.Errorf("太晚：%v", err)
	}
	if err := change("noon", outreach.BriefingChange{At: clock(12, 0)}); !errors.Is(err, outreach.ErrUnknownEdition) {
		t.Errorf("没有的一份：%v", err)
	}
	if err := change(outreach.EditionMorning, outreach.BriefingChange{UseDefault: true}); err != nil {
		t.Fatal(err)
	}
	expect("回到默认", true, true, 7*time.Hour)
}
