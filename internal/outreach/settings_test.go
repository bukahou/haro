package outreach_test

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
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
