package appserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/mailbox"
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
type shopReader struct{ missing, ends bool }

func (r *shopReader) Locate(_ context.Context, request watches.LocateRequest) (watches.Location, error) {
	return watches.Location{Found: !r.missing, Lines: []int{1}, Value: request.Lines[0].Text}, nil
}

func (r *shopReader) Judge(_ context.Context, request watches.JudgeRequest) (watches.Verdict, error) {
	return watches.Verdict{Outcome: watches.OutcomeChanged, Line: request.Lines[0].Number, Value: request.Lines[0].Text, Note: "便宜了"}, nil
}

func (r *shopReader) News(context.Context, watches.NewsRequest) (watches.Picked, error) {
	return watches.Picked{Items: []int{1}}, nil
}

func (r *shopReader) Ends(context.Context, string) (bool, error) { return r.ends, nil }

func (r *shopReader) Letters(_ context.Context, request watches.LettersRequest) (watches.PickedLetters, error) {
	var all watches.PickedLetters
	for _, letter := range request.Letters {
		all.Wanted = append(all.Wanted, letter.Number)
	}
	return all, nil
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
		Phrases: phrasesAt(t, clock), Location: tokyo, Now: clock, Logger: quietLogger})
	f := newChatFixtureWith(t, echoModel{}, nil, func(options *Options) {
		options.Phrases = phrasesAt(t, clock)
		options.Watches, options.Changes, options.Places = service, changes.NewBook(service), oneTown{}
	})
	owner, guest := f.adminKey.AccessToken, f.member(t, "客人")
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/"+path, owner, body, "Accept-Language", "zh")
	}
	counted := func(when string, want float64) { // 首页的数和清单里还在盯的一样多
		t.Helper()
		_, overview := call("GET", "me/overview", "")
		_, all := call("GET", "watches", "")
		active := 0.0
		for _, watch := range asList(all["watches"]) {
			if watch.(map[string]any)["can_pause"] == true {
				active++
			}
		}
		if got, _ := overview["watches"].(map[string]any); got == nil || got["active"] != want || active != want {
			t.Errorf("%s：首页 %v，清单里在盯的 %v，应是 %v", when, overview["watches"], active, want)
		}
	}
	counted("一件都没有", 0)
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
		"tell_now": false, "once": false, "tell_label": "有变化家里响一声，一天最多一次，一直盯到期", "weather": nil, "last_problem": nil, "can_pause": true, "can_resume": false} {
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
		sky["until_label"] != "盯到12月27日" || sky["url"] != nil || sky["tell_label"] != "有变化马上在家里说出来，一直盯到期" ||
		mustJSON(sky["weather"]) != `{"conditions":[{"compare":"at_most","metric":"rain_chance","number":30}],"from":"2026-12-26","match":"all","place":"大阪市","to":"2026-12-27"}` {
		t.Errorf("盯天气：%d %s", status, mustJSON(sky))
	}
	// 改条件时地点照给的名字交回来：还是原来那个地方，不重新找（这个名字找不到）
	if status, body := call("PATCH", fmt.Sprintf("watches/%d", int64(sky["watch_id"].(float64))), `{"weather":{"place":"大阪市","from":"2026-12-26","to":"2026-12-27","match":"all","conditions":[{"metric":"rain_chance","compare":"at_most","number":40}]}}`); status != 200 ||
		body["target_label"] != "大阪市，12月26日–12月27日，每天都要符合：降水概率不超过 40%" {
		t.Errorf("只改条件：%d %v", status, body)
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
	counted("停了一件", 1)
	if status, body := call("PATCH", path, `{"paused":false}`); status != 200 || body["state"] != "watching" {
		t.Errorf("重开：%d %v", status, body)
	}
	counted("重开了", 2)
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
	if len(cards) != 5 {
		t.Fatalf("改动：%v", listed)
	}
	paused := cards[1].(map[string]any)
	if paused["title"] != "改了盯着的" || paused["item"].(map[string]any)["label"] != "耳机的价格" || !strings.HasSuffix(path, fmt.Sprintf("/%v", paused["item"].(map[string]any)["watch_id"])) ||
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
		`"default_days":30,"default_every_hours":24,"every":[{"every_hours":1,"label":"每小时"},{"every_hours":3,"label":"每 3 小时"},{"every_hours":6,"label":"每 6 小时"},{"every_hours":12,"label":"每 12 小时"},{"every_hours":24,"label":"每天"}],`+
		`"kinds":[{"available":true,"default_every_hours":24,"fix_screen":null,"kind":"page","label":"网页","min_every_hours":1,"note":null},{"available":false,"default_every_hours":24,"fix_screen":null,"kind":"topic","label":"话题","min_every_hours":6,"note":"这个服务端没开联网搜索"},`+
		`{"available":true,"default_every_hours":24,"fix_screen":null,"kind":"weather","label":"天气","min_every_hours":1,"note":null},{"available":false,"default_every_hours":3,"fix_screen":null,"kind":"mail","label":"邮箱来信","min_every_hours":1,"note":"这个服务端没开连接器，接不了邮箱"}]}` {
		t.Errorf("清单：%d %s", status, mustJSON(all))
	}
	if _, body := f.call(t, "GET", "/api/v1/watches", guest, ""); len(asList(body["watches"])) != 0 {
		t.Errorf("别的账号看到了：%v", body)
	}
	if _, overview := f.call(t, "GET", "/api/v1/me/overview", guest, ""); mustJSON(overview["watches"]) != `{"active":0}` {
		t.Errorf("别的账号的首页：%v", overview["watches"])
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

// 有终点的、到期了的：不写 once 时照 haro 判断的给回来；等到了停下、写明；到期了的进「等你处理」，接着盯从今天起重新算天数，不盯了的从清单里拿掉、那一件还在，七天没理也拿掉。
func TestWatchesThatEnd(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Date(2026, 12, 23, 10, 0, 0, 0, tokyo).Unix())
	clock := func() time.Time { return time.Unix(now.Load(), 0).In(tokyo) }
	conversations, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer conversations.Close()
	store, err := watches.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	window, reader := &shopWindow{text: "没有货"}, &shopReader{ends: true}
	service := watches.NewService(store, watches.Options{Reader: window, Judge: reader, Reach: intoConversation{book: brain.NewConversationBook(conversations, brain.Options{}, quietLogger), store: conversations},
		Phrases: phrasesAt(t, clock), Location: tokyo, Now: clock, SiteGap: -1, Logger: quietLogger})
	f := newChatFixtureWith(t, echoModel{}, nil, func(options *Options) {
		options.Phrases, options.Watches, options.Changes = phrasesAt(t, clock), service, changes.NewBook(service)
	})
	guest := f.member(t, "客人")
	call := func(method, path, body string) map[string]any {
		t.Helper()
		status, out := f.call(t, method, "/api/v1/"+path, f.adminKey.AccessToken, body, "Accept-Language", "zh")
		if status >= 300 {
			t.Fatalf("%s %s：%d %v", method, path, status, out)
		}
		return out
	}
	make := func(body string) string {
		return fmt.Sprintf("watches/%d", int64(call("POST", "watches", body)["watch_id"].(float64)))
	}
	until := func(path, state string) map[string]any {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if watch := call("GET", path, ""); watch["state"] == state {
				return watch
			} else if time.Now().After(deadline) {
				t.Fatalf("一直不是 %s：%v", state, watch)
			}
		}
	}
	const page = `"page":{"url":"https://shop.example.com/"}`
	stock := make(`{"what":"有货了告诉我",` + page + `}`)
	if watch := call("GET", stock, ""); watch["once"] != true || watch["tell_label"] != "等到了家里响一声，就停" {
		t.Errorf("haro 判断的：%v %v", watch["once"], watch["tell_label"])
	}
	price := make(`{"what":"价格","once":false,"days":7,` + page + `}`)
	other := make(`{"what":"别的价格","once":false,"days":7,"tell_now":true,` + page + `}`)
	if watch := call("PATCH", price, `{"once":true}`); watch["once"] != true {
		t.Errorf("改成等到就停：%v", watch["once"])
	}
	if watch := call("PATCH", price, `{"once":false}`); watch["once"] != false || watch["tell_label"] != "有变化家里响一声，一天最多一次，一直盯到期" {
		t.Errorf("改回来：%v", watch)
	}
	running, stop := context.WithCancel(t.Context())
	defer stop()
	go service.Run(running)

	window.text = "有货"
	now.Add(int64(25 * time.Hour / time.Second))
	service.Wake()
	done := until(stock, "done")
	if overview := call("GET", "me/overview", ""); mustJSON(overview["watches"]) != `{"active":2}` {
		t.Errorf("等到了的不再算：%v", overview["watches"])
	}
	if done["state_label"] != "等到了" || done["state_note"] != "等到了，已经告诉过你。要接着盯就重开" || done["can_resume"] != true || done["can_pause"] != false || done["next_check_at"] != nil {
		t.Errorf("等到了：%v", done)
	}

	pending := func(token string) (items []map[string]any) {
		t.Helper()
		_, list := f.waiting(t, token, "zh")
		for _, item := range asList(list["items"]) {
			items = append(items, item.(map[string]any))
		}
		return items
	}
	// 能点「不盯了」的就是「等你处理」里列的那几件；清单里的和单独取的一样
	askable := func(want ...string) {
		t.Helper()
		var listed, waiting []string
		for _, watch := range asList(call("GET", "watches", "")["watches"]) {
			path := fmt.Sprintf("watches/%.0f", watch.(map[string]any)["watch_id"])
			if watch.(map[string]any)["can_let_go"] == true {
				listed = append(listed, path)
			}
			if one := call("GET", path, ""); one["can_let_go"] != watch.(map[string]any)["can_let_go"] {
				t.Errorf("%s：单独取的是 %v", path, one["can_let_go"])
			}
		}
		for _, item := range pending(f.adminKey.AccessToken) {
			waiting = append(waiting, fmt.Sprintf("watches/%.0f", item["target"].(map[string]any)["watch_id"]))
		}
		slices.Sort(listed)
		slices.Sort(waiting)
		if slices.Sort(want); !slices.Equal(listed, want) || !slices.Equal(waiting, want) {
			t.Errorf("能点「不盯了」的 %v，等你处理里的 %v，应是 %v", listed, waiting, want)
		}
	}
	askable() // 在盯的、等到了停下的都没有
	if got := pending(f.adminKey.AccessToken); len(got) != 0 {
		t.Errorf("等到了的、还在盯的不问：%v", got)
	}
	now.Add(int64(7 * 24 * time.Hour / time.Second))
	service.Wake()
	until(price, "expired")
	until(other, "expired")
	asked := pending(f.adminKey.AccessToken)
	if len(asked) != 2 || asked[0]["kind"] != "watch" || asked[0]["title"] != "盯到期了，还接着盯吗" || asked[0]["detail"] != "价格" || asked[0]["note"] != "最近看到的：有货" ||
		mustJSON(asked[0]["target"]) != fmt.Sprintf(`{"screen":"watch","watch_id":%s}`, strings.TrimPrefix(price, "watches/")) || asked[0]["expires_at"] == nil {
		t.Fatalf("到期了的：%s", mustJSON(asked))
	}
	askable(price, other)
	if got := pending(guest); len(got) != 0 {
		t.Errorf("别的账号：%v", got)
	}
	if on := call("PATCH", price, `{"paused":false}`); on["state"] != "watching" || on["until_label"] != "盯到2027年1月30日" {
		t.Errorf("接着盯：%v %v", on["state"], on["until_label"])
	}
	if off := call("PATCH", other, `{"let_go":true}`); off["state"] != "expired" || off["value"] != "有货" {
		t.Errorf("不盯了：%v", off)
	}
	if got := pending(f.adminKey.AccessToken); len(got) != 0 {
		t.Errorf("都处理了：%v", got)
	}
	askable()
	now.Add(int64(31 * 24 * time.Hour / time.Second))
	service.Wake()
	until(price, "expired")
	askable(price)
	if stopped := call("PATCH", price, `{"paused":true}`); stopped["state"] != "paused" || stopped["can_let_go"] != false {
		t.Errorf("自己停了的：%v %v", stopped["state"], stopped["can_let_go"])
	}
	call("PATCH", price, `{"paused":false,"days":1}`)
	now.Add(int64(25 * time.Hour / time.Second))
	service.Wake()
	until(price, "expired")
	now.Add(int64(watches.ExpiredAsk / time.Second))
	askable() // 七天没理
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

// inbox 是假的邮箱。
type inbox struct {
	mu      sync.Mutex
	letters []mailbox.Letter
	err     error
}

func (i *inbox) Search(_ context.Context, _ string, _ mailbox.Conditions, _ time.Time, seen func(string) bool) (mailbox.Found, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return mailbox.Found{Letters: slices.DeleteFunc(slices.Clone(i.letters), func(letter mailbox.Letter) bool { return seen(letter.ID) })}, i.err
}

func (i *inbox) Ready(context.Context, string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.err
}

func (*inbox) Body(context.Context, string, mailbox.Letter, int) (string, error) { return "", nil }

type headlines struct{}

func (headlines) Search(context.Context, string, bool) ([]watches.SearchHit, error) {
	return []watches.SearchHit{{Title: "iPhone 18 発表", URL: "https://news.example.com/a"}}, nil
}

// intoConversation 把告诉他的放进真的主对话。
type intoConversation struct {
	book  *brain.ConversationBook
	store *conversationstore.SQLiteStore
}

func (r intoConversation) Tell(a brain.Announcement, _ outreach.Route, _ time.Time) {
	go func() {
		line := brain.AnnouncementLine{Text: a.Text}
		if a.Latest != nil {
			line, _ = a.Latest()
		}
		_ = r.book.PutOutreach(context.Background(), a.Person, brain.OutreachMessage{Outreach: *a.Outreach, Note: a.About, Text: line.Text, FromOutside: line.FromOutside, OwnerOnly: a.OwnerOnly})
		a.Done(brain.AnnouncementChimed)
	}()
}

func (r intoConversation) Posted(person, id string) bool { return r.book.HasOutreach(person, id) }

// 话题、邮箱的接口：能盯哪几种、盯不了的写着怎么弄好；条件原样回来、写好一句；告诉来信的那条里没有内容，另外几行只给本人；要重新接入的停下来。
func TestTopicAndMailWatches(t *testing.T) {
	store, err := watches.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	conversations, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer conversations.Close()
	book := brain.NewConversationBook(conversations, brain.Options{}, quietLogger)
	book.FindOutreachIn(conversations)
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 24, 10, 0, 0, 0, tokyo).Unix())
	box := &inbox{}
	build := func(credentials bool) *watches.Service {
		return watches.NewService(store, watches.Options{Judge: &shopReader{}, Searcher: headlines{}, Mailbox: box, CredentialsRequired: credentials, Reach: intoConversation{book, conversations}, Phrases: phrasesOf(t),
			Location: tokyo, Now: func() time.Time { return time.Unix(clock.Load(), 0) }, Logger: quietLogger})
	}
	service := build(true)
	fixture := func(service *watches.Service) func(method, path, body string) (int, map[string]any) {
		f := newChatFixtureWith(t, echoModel{}, nil, func(options *Options) { options.Watches, options.Outreach = service, conversations })
		return func(method, path, body string) (int, map[string]any) {
			t.Helper()
			return f.call(t, method, "/api/v1/"+path, f.adminKey.AccessToken, body, "Accept-Language", "zh")
		}
	}
	call := fixture(service)
	kindsOf := func(body map[string]any) string {
		var out []string
		for _, kind := range asList(body["options"].(map[string]any)["kinds"]) {
			kind := kind.(map[string]any)
			out = append(out, fmt.Sprintf("%v%v%v%v", kind["kind"], kind["label"], kind["min_every_hours"], kind["available"])+strings.TrimPrefix(fmt.Sprint(kind["fix_screen"]), "<nil>"))
		}
		return strings.Join(out, " ")
	}
	if _, body := call("GET", "watches", ""); kindsOf(body) != "page网页1true topic话题6true weather天气1false mail邮箱来信1true" {
		t.Errorf("能盯哪几种：%s", kindsOf(body))
	}
	if _, body := fixture(build(false))("GET", "watches", ""); !strings.Contains(kindsOf(body), "mail邮箱来信1falseterminals") || !strings.Contains(fmt.Sprint(body), "haro -pair") {
		t.Errorf("家里的终端不用凭证也能连：%v", body["options"])
	}
	const letters = `{"what":"房东来信","mail":{"from":["landlord@example.com"],"subject":["退租","房租"]},"every_hours":1,"tell_now":true}`
	if status, body := fixture(build(false))("POST", "watches", letters); status != 400 || !strings.Contains(fmt.Sprint(body["errors"]), "#/mail") {
		t.Errorf("建不了，指到那一项：%d %v", status, body)
	}
	status, topic := call("POST", "watches", `{"what":"新 iPhone","topic":{"search":"iPhone 18 発売日"}}`)
	if status != 201 || topic["value"] != "iPhone 18 発表" || topic["target_label"] != "网上搜「iPhone 18 発売日」" || topic["url"] != nil || topic["mail"] != nil || fmt.Sprint(topic["topic"]) != "map[search:iPhone 18 発売日]" {
		t.Errorf("话题：%d %v", status, topic)
	}
	if status, body := call("POST", "watches", `{"what":"新 iPhone","topic":{"search":"iPhone"},"every_hours":3}`); status != 400 || !strings.Contains(fmt.Sprint(body["errors"]), "#/every_hours") {
		t.Errorf("话题太密：%d %v", status, body)
	}
	status, mail := call("POST", "watches", letters)
	if status != 201 || mail["value"] != nil || mail["target_label"] != "谷歌邮箱里的信：发件人是「landlord@example.com」、标题里有「退租」或「房租」" || mail["tell_label"] != "有新的家里马上响一声，每次都响，不念内容，一直盯到期" ||
		fmt.Sprint(mail["mail"]) != "map[from:[landlord@example.com] subject:[退租 房租]]" {
		t.Errorf("邮箱：%d %v", status, mail)
	}

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); service.Run(ctx) }()
	defer func() { cancel(); <-stopped }()
	path := fmt.Sprintf("watches/%d", int64(mail["watch_id"].(float64)))
	until := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("等不到：%s", what)
			}
		}
	}
	box.mu.Lock()
	box.letters = []mailbox.Letter{{ID: "t1", Sender: "landlord@example.com", Subject: "退租的日子", Snippet: "26 号行吗", URL: "https://mail.google.com/mail/#all/t1"}}
	box.mu.Unlock()
	clock.Add(int64(2 * time.Hour / time.Second))
	service.Wake()
	var items []any
	until("告诉他", func() bool {
		_, page := call("GET", "outreach", "")
		items = asList(page["items"])
		return len(items) == 1
	})
	item := items[0].(map[string]any)
	if item["text"] != "「房东来信」来了 1 封新的信。" || fmt.Sprint(item["outreach"].(map[string]any)["owner_lines"]) != "[landlord@example.com：退租的日子]" {
		t.Errorf("告诉他的那条：%v", item)
	}
	if _, page := call("GET", path+"/checks?changed=true", ""); len(asList(page["checks"])) != 1 || !strings.Contains(fmt.Sprint(page), "26 号行吗") || !strings.Contains(fmt.Sprint(page), "mail.google.com") {
		t.Errorf("看过的：%v", page)
	}
	box.mu.Lock()
	box.err = mailbox.ErrReconnect
	box.mu.Unlock()
	clock.Add(int64(2 * time.Hour / time.Second))
	service.Wake()
	var got map[string]any
	until("停下", func() bool { _, got = call("GET", path, ""); return got["state"] == "blocked" })
	if _, body := call("GET", "watches", ""); !strings.Contains(kindsOf(body), "mail邮箱来信1falseconnectors") || got["fix_screen"] != "connectors" {
		t.Errorf("在哪一页弄：%v %s", got["fix_screen"], kindsOf(body))
	}
	if got["can_resume"] != true || !strings.Contains(fmt.Sprint(got["state_note"]), "重新接入") || got["state_label"] != "停了，要弄一下" {
		t.Errorf("授权过期：%v", got)
	}
}

// vanishingWatches 里 gone 那一件列出来以后主人就删了。
type vanishingWatches struct {
	Watches
	gone string
}

func (v vanishingWatches) Get(ctx context.Context, person string, id int64) (watches.Watch, error) {
	watch, err := v.Watches.Get(ctx, person, id)
	if err == nil && watch.What == v.gone {
		_, _ = v.Delete(ctx, person, id)
		return v.Watches.Get(ctx, person, id)
	}
	return watch, err
}

// 做导出的时候主人删掉了盯着的一件：别的照样做成，里面没有它。
func TestExportSurvivesDeletedWatch(t *testing.T) {
	store, err := watches.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service := watches.NewService(store, watches.Options{Reader: &shopWindow{text: "没有货"}, Judge: &shopReader{}, Phrases: phrasesOf(t), Location: tokyo, Now: time.Now, SiteGap: -1, Logger: quietLogger})
	f, told := exportFixture(t, echoModel{}, nil, func(options *Options) {
		options.Watches, options.Changes = vanishingWatches{service, "删掉的"}, changes.NewBook(service)
	})
	for _, what := range []string{"留着的", "删掉的"} {
		if status, out := f.call(t, "POST", "/api/v1/watches", f.adminKey.AccessToken, fmt.Sprintf(`{"what":%q,"page":{"url":"https://shop.example.com/%d"}}`, what, len(what))); status != 201 {
			t.Fatal(status, out)
		}
	}
	if text := f.exported(t, told)["watches.json"]; !strings.Contains(text, "留着的") || strings.Contains(text, "删掉的") {
		t.Errorf("%s", text)
	}
}
