package appserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/watches"
	"github.com/bukahou/haro/internal/weather"
	"github.com/bukahou/haro/internal/webpage"
)

// shopWindow 是只有一行字的网站；problem 不为空时读不到。
type shopWindow struct {
	text    string
	problem webpage.Problem
}

func (w *shopWindow) Read(_ context.Context, address string) (webpage.Page, error) {
	if w.problem != "" {
		return webpage.Page{}, &webpage.ReadError{Problem: w.problem, Err: errors.New("打不开")}
	}
	return webpage.Page{URL: address, Lines: []webpage.Line{{Text: w.text, Path: " p"}}}, nil
}

// reader 把第一行当成值；missing 时说找不到。
type shopReader struct{ missing bool }

func (r *shopReader) Locate(_ context.Context, request watches.LocateRequest) (watches.Location, error) {
	return watches.Location{Found: !r.missing, Lines: []int{1}, Value: request.Lines[0].Text}, nil
}

func (r *shopReader) Judge(_ context.Context, request watches.JudgeRequest) (watches.Verdict, error) {
	return watches.Verdict{Outcome: watches.OutcomeChanged, Line: request.Lines[0].Number, Value: request.Lines[0].Text, Note: "便宜了"}, nil
}

type mildSky struct{ now func() time.Time }

func (m mildSky) ForecastFor(_ context.Context, _ weather.Place, days int) (weather.Forecast, error) {
	var out weather.Forecast
	for i := range days {
		out.Days = append(out.Days, weather.DayCast{Date: m.now().AddDate(0, 0, i).Format(time.DateOnly), High: new(15.0), Low: new(5.0), RainChancePercent: new(10.0)})
	}
	return out, nil
}

type unreached struct{}

func (unreached) Tell(brain.Announcement, outreach.Route, time.Time) {}
func (unreached) Posted(string, string) bool                         { return false }

type oneTown struct{}

func (oneTown) FindPlaces(_ context.Context, query weather.PlaceQuery, _ int) ([]weather.Place, error) {
	if query.Name != "大阪" {
		return nil, nil
	}
	return []weather.Place{{Name: "大阪市"}}, nil
}

// 盯着的接口走一遍：建的时候带着现在的值，字都写好；看不了的指到那一项、什么都没建；改、停、重开、删、翻看过的；别人的看不到；
// 改动的卡片写明认得 change_watch 才给，撤得了；上限、能选的几项、花费都由服务端给。
func TestWatches(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo)
	store, err := watches.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	window, reader := &shopWindow{text: "12,800円"}, &shopReader{}
	clock := func() time.Time { return now }
	service := watches.NewService(store, watches.Options{Reader: window, Judge: reader, Home: weather.FixedHome{Place: weather.Place{Name: "家"}}, Forecaster: mildSky{clock}, Reach: unreached{},
		Phrases: phrasesOf(t), Location: tokyo, Now: clock, Logger: quietLogger})
	f := newChatFixtureWith(t, echoModel{}, nil, func(options *Options) {
		options.Watches, options.Changes, options.Places = service, changes.NewBook(service), oneTown{}
	})
	owner, guest := f.adminKey.AccessToken, f.member(t, "客人")
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/"+path, owner, body, "Accept-Language", "zh")
	}
	pointers := func(body map[string]any) string {
		var out []string
		for _, issue := range asList(body["errors"]) {
			issue := issue.(map[string]any)
			out = append(out, fmt.Sprintf("%v %v", issue["pointer"], issue["detail"]))
		}
		return strings.Join(out, "|")
	}

	status, made := call("POST", "watches", `{"what":"耳机的价格","page":{"url":"https://www.shop.example.com/item?id=1"}}`)
	for key, want := range map[string]any{"kind": "page", "what": "耳机的价格", "url": "https://www.shop.example.com/item?id=1", "site": "shop.example.com", "target_label": "shop.example.com",
		"state": "watching", "state_label": "在盯", "state_note": nil, "value": "12,800円", "change_label": nil, "every_hours": 24.0, "every_label": "每天", "until_label": "盯到2027年1月22日",
		"tell_now": false, "tell_label": "有变化家里响一声，一天最多一次", "weather": nil, "last_problem": nil, "can_pause": true, "can_resume": false} {
		if made[key] != want {
			t.Errorf("建好的 %s：%v，应是 %v", key, made[key], want)
		}
	}
	if status != 201 || made["next_check_at"] == nil || made["value_at"] == nil {
		t.Fatalf("建：%d %v", status, made)
	}
	path := fmt.Sprintf("watches/%d", int64(made["watch_id"].(float64)))

	for name, c := range map[string]struct {
		problem webpage.Problem
		missing bool
		body    string
		status  int
		want    string
	}{
		"读不到":    {problem: webpage.ProblemGone, body: `{"what":"价格","page":{"url":"https://a.example.com/"}}`, status: 400, want: "#/page/url 网站说没有这一页了"},
		"内网的":    {problem: webpage.ProblemPrivate, body: `{"what":"价格","page":{"url":"http://192.168.0.1/"}}`, status: 400, want: "#/page/url 这个地址不在公网上，我不去连"},
		"页面上没有":  {missing: true, body: `{"what":"价格","page":{"url":"https://a.example.com/"}}`, status: 400, want: "#/what 页面打得开，但是上面找不到要盯的"},
		"不是网址":   {body: `{"what":"价格","page":{"url":"file:///etc/passwd"}}`, status: 400, want: "#/page/url 要是 http 或 https 的网址"},
		"两样都写":   {body: `{"what":"价格","page":{"url":"https://a.example.com/"},"weather":{"from":"2026-12-26","to":"2026-12-27","match":"any","conditions":[{"metric":"low","compare":"below","number":0}]}}`, status: 400, want: "#/weather 不能和 page 一起带"},
		"都没写":    {body: `{"what":"价格"}`, status: 400, want: "#/page 必须填"},
		"没有的地方":  {body: `{"what":"天气","weather":{"place":"没有","from":"2026-12-26","to":"2026-12-27","match":"any","conditions":[{"metric":"low","compare":"below","number":0}]}}`, status: 400, want: "#/weather/place 没找到这个地方：换个写法，或者写全称"},
		"没有这一项":  {body: `{"what":"天气","weather":{"from":"2026-12-26","to":"2026-12-27","match":"any","conditions":[{"metric":"wind","compare":"below","number":0}]}}`, status: 400, want: "#/weather/conditions/0/metric 只能是这几个之一：rain_chance, rain_mm, high, low"},
		"过去了":    {body: `{"what":"天气","weather":{"from":"2026-12-20","to":"2026-12-21","match":"any","conditions":[{"metric":"low","compare":"below","number":0}]}}`, status: 400, want: "#/weather/to 这个时间已经过了"},
		"这边断网":   {problem: webpage.ProblemOffline, body: `{"what":"价格","page":{"url":"https://a.example.com/"}}`, status: 409, want: ""},
		"多久一次太密": {body: `{"what":"价格","page":{"url":"https://a.example.com/"},"every_hours":0}`, status: 400, want: "#/every_hours 不能小于 1"},
	} {
		window.problem, reader.missing = c.problem, c.missing
		if status, body := call("POST", "watches", c.body); status != c.status || pointers(body) != c.want || body["detail"] == "" {
			t.Errorf("%s：%d %q %v", name, status, pointers(body), body["detail"])
		}
	}
	window.problem, reader.missing = "", false

	status, sky := call("POST", "watches", `{"what":"周末不下雨","weather":{"place":"大阪","from":"2026-12-26","to":"2026-12-27","match":"all","conditions":[{"metric":"rain_chance","compare":"at_most","number":30}]},"tell_now":true}`)
	if status != 201 || sky["value"] != "12月26日降水概率 10%；12月27日降水概率 10%" || sky["target_label"] != "大阪市，12月26日–12月27日，每天都要符合：降水概率不超过 30%" ||
		sky["until_label"] != "盯到12月27日" || sky["url"] != nil || sky["tell_label"] != "有变化马上在家里说出来" ||
		mustJSON(sky["weather"]) != `{"conditions":[{"compare":"at_most","metric":"rain_chance","number":30}],"from":"2026-12-26","match":"all","place":"大阪市","to":"2026-12-27"}` {
		t.Errorf("盯天气：%d %s", status, mustJSON(sky))
	}

	window.text, now = "11,800円", now.AddDate(0, 0, 1).Add(10*time.Minute)
	running, stop := context.WithCancel(t.Context())
	defer stop()
	go service.Run(running)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if watch, err := service.Get(t.Context(), "主人", int64(made["watch_id"].(float64))); err != nil || watch.Progress.Changed != nil {
			break
		}
	}
	_, body := call("GET", path, "")
	if body["change_label"] != "从「12,800円」变成「11,800円」" || body["value"] != "11,800円" || body["changed_at"] != "2026-12-24T01:10:00Z" {
		t.Errorf("变了以后：%v", body)
	}
	if status, checks := call("GET", path+"/checks", ""); status != 200 || len(asList(checks["checks"])) != 2 || checks["next_before"] != nil {
		t.Errorf("看过的：%d %v", status, checks)
	} else if latest := asList(checks["checks"])[0].(map[string]any); latest["note"] != "便宜了" || latest["evidence"] != "11,800円" || latest["changed"] != true || latest["problem"] != nil ||
		latest["url"] != "https://www.shop.example.com/item?id=1" {
		t.Errorf("最近一次：%v", latest)
	}
	if _, checks := call("GET", path+"/checks?changed=true", ""); len(asList(checks["checks"])) != 1 {
		t.Errorf("只要有变化的：%v", checks)
	}

	if status, body := call("PATCH", path, `{"paused":true,"every_hours":6,"days":14}`); status != 200 || body["state"] != "paused" || body["state_note"] != "你停的，要接着盯就重开" || body["can_resume"] != true ||
		body["every_label"] != "每 6 小时" || body["next_check_at"] != nil || body["until_label"] != "盯到2027年1月7日" {
		t.Errorf("停、改：%d %v", status, body)
	}
	if status, body := call("PATCH", path, `{"paused":false}`); status != 200 || body["state"] != "watching" {
		t.Errorf("重开：%d %v", status, body)
	}
	if status, _ := call("PATCH", path, `{}`); status != 400 {
		t.Errorf("什么都没写：%d", status)
	}
	if status, body := call("PATCH", path, `{"weather":{"from":"2026-12-26","to":"2026-12-27","match":"any","conditions":[{"metric":"low","compare":"below","number":0}]}}`); status != 400 ||
		pointers(body) != "#/weather 盯的种类不能换：要盯别的就新建一件" {
		t.Errorf("换种类：%d %v", status, body)
	}

	_, plain := call("GET", "changes", "")
	if got := len(asList(plain["changes"])); got != 0 {
		t.Errorf("没写明认得的不给：%d", got)
	}
	_, listed := call("GET", "changes?kind=watch", "")
	cards := asList(listed["changes"])
	if len(cards) != 4 {
		t.Fatalf("改动：%v", listed)
	}
	paused := cards[1].(map[string]any)
	if paused["title"] != "改了盯着的" || paused["item"].(map[string]any)["label"] != "耳机的价格" ||
		!strings.Contains(mustJSON(paused["fields"]), `{"after":"停了","before":"在盯","label":"盯不盯"},{"after":"每 6 小时","before":"每天","label":"多久看一次"}`) {
		t.Errorf("改动的卡片：%s", mustJSON(paused))
	}
	if status, _ := call("DELETE", path, ""); status != 204 {
		t.Errorf("删：%d", status)
	}
	if status, _ := call("GET", path, ""); status != 404 {
		t.Errorf("删了以后：%d", status)
	}
	_, listed = call("GET", "changes?kind=watch", "")
	if status, body := call("POST", fmt.Sprintf("changes/%s/undo", asList(listed["changes"])[0].(map[string]any)["change_id"]), ""); status != 200 {
		t.Errorf("撤销删除：%d %v", status, body)
	}

	status, all := call("GET", "watches", "")
	if status != 200 || len(asList(all["watches"])) != 2 || mustJSON(all["options"]) != `{"days":[{"days":7,"label":"7 天"},{"days":14,"label":"14 天"},{"days":30,"label":"30 天"},{"days":60,"label":"60 天"},{"days":90,"label":"90 天"}],`+
		`"default_days":30,"default_every_hours":24,"every":[{"every_hours":1,"label":"每小时"},{"every_hours":3,"label":"每 3 小时"},{"every_hours":6,"label":"每 6 小时"},{"every_hours":12,"label":"每 12 小时"},{"every_hours":24,"label":"每天"}]}` {
		t.Errorf("清单：%d %s", status, mustJSON(all))
	}
	if _, body := f.call(t, "GET", "/api/v1/watches", guest, ""); len(asList(body["watches"])) != 0 {
		t.Errorf("别的账号看到了：%v", body)
	}
	for _, request := range [][2]string{{"GET", path}, {"PATCH", path}, {"DELETE", path}, {"GET", path + "/checks"}} {
		body := ""
		if request[0] == "PATCH" {
			body = `{"paused":true}`
		}
		if status, _ := f.call(t, request[0], "/api/v1/"+request[1], guest, body); status != 404 {
			t.Errorf("别的账号 %s %s：%d", request[0], request[1], status)
		}
	}
	_, config := call("GET", "client-config", "")
	if limits := config["limits"].(map[string]any); limits["watches_max"] != 20.0 || limits["watch_max_days"] != 90.0 {
		t.Errorf("上限：%v", limits)
	}
	if _, spending := call("GET", "spending", ""); spending["today"].(map[string]any)["watch"] == nil {
		t.Errorf("花费页今天盯着的：%v", spending["today"])
	}
}

// 没开盯着的：接口 501，client-config、花费页里没有它的那几项。
func TestWatchesClosed(t *testing.T) {
	f := newChatFixtureWith(t, echoModel{}, nil)
	if status, _ := f.call(t, "GET", "/api/v1/watches", f.adminKey.AccessToken, ""); status != 501 {
		t.Errorf("%d", status)
	}
	_, config := f.call(t, "GET", "/api/v1/client-config", f.adminKey.AccessToken, "")
	_, spending := f.call(t, "GET", "/api/v1/spending", f.adminKey.AccessToken, "")
	if config["limits"].(map[string]any)["watches_max"] != nil || spending["today"].(map[string]any)["watch"] != nil {
		t.Errorf("没开的不该有：%v %v", config["limits"], spending["today"])
	}
}

func asList(value any) []any { list, _ := value.([]any); return list }
