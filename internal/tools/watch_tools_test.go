package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/watches"
	"github.com/bukahou/haro/internal/weather"
	"github.com/bukahou/haro/internal/webpage"
)

// onePage 是只有一行字的网站：broken 时读不到。
type onePage struct {
	text   string
	broken webpage.Problem
	read   []string
}

func (p *onePage) Read(_ context.Context, address string) (webpage.Page, error) {
	p.read = append(p.read, address)
	if p.broken != "" {
		return webpage.Page{}, &webpage.ReadError{Problem: p.broken, Err: errors.New("打不开")}
	}
	return webpage.Page{URL: address, Lines: []webpage.Line{{Text: p.text, Path: " p"}}}, nil
}

// firstLine 是把第一行当成值的「模型」。
type firstLine struct{}

func (firstLine) Locate(_ context.Context, request watches.LocateRequest) (watches.Location, error) {
	return watches.Location{Found: true, Lines: []int{1}, Value: request.Lines[0].Text}, nil
}

func (firstLine) Judge(_ context.Context, request watches.JudgeRequest) (watches.Verdict, error) {
	return watches.Verdict{Outcome: watches.OutcomeChanged, Line: request.Lines[0].Number, Value: request.Lines[0].Text}, nil
}

// calmSky 每天 5 到 15 度、不下雨。
type calmSky struct{ now time.Time }

func (c calmSky) ForecastFor(_ context.Context, _ weather.Place, days int) (weather.Forecast, error) {
	var out weather.Forecast
	for i := range days {
		out.Days = append(out.Days, weather.DayCast{Date: c.now.AddDate(0, 0, i).Format(time.DateOnly), High: new(15.0), Low: new(5.0), RainChancePercent: new(10.0)})
	}
	return out, nil
}

type towns map[string][]weather.Place

func (t towns) FindPlaces(_ context.Context, query weather.PlaceQuery, _ int) ([]weather.Place, error) {
	return t[query.Name], nil
}

type noReach struct{}

func (noReach) Tell(brain.Announcement, outreach.Route, time.Time) {}
func (noReach) Posted(string, string) bool                         { return false }

// 建、看、改、停、重开、删走一遍：看到的第一个值交回去好念给他听；网址只能是主人写的、搜到的；盯不了的说清原因、不建，不叫它再试；
// 带着网页上的字的，这一轮算看过别人写的内容。
func TestWatchTools(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, jstZone) // 星期三
	page := &onePage{text: "12,800円"}
	store, err := watches.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	service := watches.NewService(store, watches.Options{Reader: page, Judge: firstLine{}, Home: weather.FixedHome{Place: weather.Place{Name: "家"}}, Forecaster: calmSky{now}, Reach: noReach{},
		Phrases: phrases, Location: jstZone, Now: func() time.Time { return now }, Logger: quietLogger})
	places := towns{"大阪市": {{Name: "大阪市", Region: "大阪府", Country: "日本"}}, "府中": {{Name: "府中市", Region: "东京都"}, {Name: "府中市", Region: "广岛县"}}}
	box, err := NewToolbox(t.Context(), quietLogger, WatchTools(service, places, "ja", jstZone, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	guard := brain.NewTurnGuard(false)
	turn := brain.WithTranscript(brain.WithTurnGuard(ownerTurn(), guard), []brain.ChatMessage{{Role: brain.RoleUser, Text: "盯着 https://shop.example.com/item 的价格"}})
	create := func(arguments map[string]any) (watchOutput, error) {
		t.Helper()
		return callJSONWith[watchOutput](t, turn, box, WatchForTool, arguments)
	}
	weatherFor := func(what string, conditions map[string]any) map[string]any {
		return map[string]any{"what": what, "weather": conditions}
	}
	dry := []any{map[string]any{"metric": "rain_chance", "compare": "at_most", "number": 30}}

	made, err := create(map[string]any{"what": "周末不下雨", "weather": map[string]any{"from": "2026-12-26", "to": "2026-12-27", "every_day": true, "conditions": dry}})
	if err != nil || made.Watch.Value != "12月26日降水概率 10%；12月27日降水概率 10%" || !strings.HasPrefix(made.Watch.Where, "家里，") || made.Watch.State != "watching" {
		t.Errorf("盯天气：%+v %v", made, err)
	}
	if guard.SawOutside() {
		t.Error("天气不算别人写的内容")
	}
	if made, err = create(weatherFor("哪天低于 0 度", map[string]any{"place": "府中", "conditions": []any{map[string]any{"metric": "low", "compare": "below", "number": 0}}})); err != nil ||
		!strings.Contains(made.Note, "东京都") || !strings.HasPrefix(made.Watch.Where, "府中市，12月23日–2027") {
		t.Errorf("没说到哪天、同名的地方：%+v %v", made, err)
	}
	if _, err := create(weatherFor("天气", map[string]any{"place": "没有的地方", "conditions": dry})); !errors.Is(err, brain.ErrInvalidArguments) {
		t.Errorf("找不到的地方：%v", err)
	}
	if _, err := create(map[string]any{"what": "价格", "url": "https://evil.example.com/?q=secret"}); !errors.Is(err, brain.ErrInvalidArguments) || len(page.read) != 0 {
		t.Errorf("主人没写、没搜到的网址：%v，去读了 %v", err, page.read)
	}
	page.broken = webpage.ProblemRefused
	if _, err := create(map[string]any{"what": "价格", "url": "https://shop.example.com/item"}); !errors.Is(err, brain.ErrNoRetry) || !strings.Contains(err.Error(), "要登录") {
		t.Errorf("读不到的：%v", err)
	}
	page.broken = ""
	if guard.SawOutside() {
		t.Error("还没读到过网页")
	}
	made, err = create(map[string]any{"what": "价格", "url": "https://shop.example.com/item", "every_hours": 6, "days": 7, "tell_now": true})
	if watch := made.Watch; err != nil || watch.Value != "12,800円" || watch.Where != "https://shop.example.com/item" || watch.Every != 6 || !watch.TellNow ||
		watch.Until != "2026-12-30T10:00:00+09:00" || !guard.SawOutside() {
		t.Errorf("盯网页：%+v %v，算看过别人写的 %v", made, err, guard.SawOutside())
	}

	guard = brain.NewTurnGuard(false)
	turn = brain.WithTurnGuard(ownerTurn(), guard)
	list, err := callJSONWith[listWatchesOutput](t, turn, box, ListWatchesTool, nil)
	if err != nil || len(list.Watches) != 3 || !guard.SawOutside() {
		t.Errorf("都有哪些：%+v %v", list, err)
	}
	page.text = "11,800円"
	now = now.AddDate(0, 0, 1)
	running, cancel := context.WithCancel(t.Context())
	defer cancel()
	go service.Run(running)
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if list, err = callJSONWith[listWatchesOutput](t, turn, box, ListWatchesTool, map[string]any{"id": made.Watch.ID}); err != nil || time.Now().After(deadline) {
			t.Fatalf("一直没看到变化：%+v %v", list, err)
		}
		if len(list.Changes) > 0 && list.Watches[0].Change != "" { // 先读这一件、再读记录：正好在中间变的，再读一次
			break
		}
	}
	if change := list.Changes[0]; change.Change != "从「12,800円」变成「11,800円」" || change.Evidence != "11,800円" || list.Watches[0].Change != change.Change {
		t.Errorf("怎么变的：%+v", list)
	}

	change := func(arguments map[string]any) (changeWatchOutput, error) { // 每次一轮新的：结果里带着网页上的字，同一轮里再改就要先问了
		t.Helper()
		turn := brain.WithTurnGuard(ownerTurn(), brain.NewTurnGuard(false))
		arguments["id"] = made.Watch.ID
		return callJSONWith[changeWatchOutput](t, turn, box, ChangeWatchTool, arguments)
	}
	for action, state := range map[string]string{"stop": "paused", "resume": "watching"} {
		if out, err := change(map[string]any{"action": "stop"}); err != nil || out.Watch.State != "paused" {
			t.Errorf("停下：%+v %v", out, err)
		}
		if out, err := change(map[string]any{"action": action}); err != nil || out.Watch.State != state {
			t.Errorf("%s：%+v %v", action, out, err)
		}
	}
	if out, err := change(map[string]any{"every_hours": 24, "tell_now": false}); err != nil || out.Watch.Every != 24 || out.Watch.TellNow {
		t.Errorf("改：%+v %v", out, err)
	}
	for _, wrong := range []map[string]any{{}, {"action": "explode"}, {"every_hours": 48}, {"url": "https://evil.example.com/"}} {
		if _, err := change(wrong); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%v：%v", wrong, err)
		}
	}
	if out, err := change(map[string]any{"action": "delete"}); err != nil || !out.Deleted {
		t.Errorf("删：%+v %v", out, err)
	}
	if _, err := change(map[string]any{"action": "stop"}); !errors.Is(err, brain.ErrInvalidArguments) {
		t.Errorf("没有了：%v", err)
	}
}
