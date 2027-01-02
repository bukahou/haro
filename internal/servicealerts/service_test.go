package servicealerts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
)

const owner = "主人"

// inbox 是「找主人」的那一处：收下以后马上（hold 时等 release）告诉成，结果是 outcome。
type inbox struct {
	outcome brain.AnnouncementOutcome
	hold    bool
	held    []func()
	told    []told
	posted  map[string]bool
}

type told struct {
	id, text, aloud, target string
	route                   outreach.Route
	announcement            brain.Announcement
}

func (b *inbox) Tell(a brain.Announcement, asked outreach.Route, _ time.Time) {
	deliver := func() {
		line, err := a.Latest()
		switch {
		case err != nil:
			panic(err)
		case line.Text == "":
			a.Done(brain.AnnouncementMoot)
			return
		}
		b.told = append(b.told, told{id: a.Outreach.ID, text: line.Text, aloud: line.Aloud, target: a.Outreach.Target.ID, route: asked, announcement: a})
		if b.posted == nil {
			b.posted = map[string]bool{}
		}
		b.posted[a.Outreach.ID] = true
		outcome := b.outcome
		if asked == outreach.RouteApp {
			outcome = brain.AnnouncementPosted
		}
		a.Done(outcome)
	}
	if b.hold {
		b.held = append(b.held, deliver)
		return
	}
	deliver()
}

func (b *inbox) Posted(_, id string) bool { return b.posted[id] }

// take 取出从上次以来告诉过的几条（文字）。
func (b *inbox) take() []string {
	texts := []string{}
	for _, one := range b.told {
		texts = append(texts, one.text)
	}
	b.told = nil
	return texts
}

type house struct {
	t       *testing.T
	service *Service
	inbox   *inbox
	now     time.Time
	revoked map[string]bool
}

func (h *house) ServiceAllowed(_ context.Context, name string) (bool, error) {
	return !h.revoked[name], nil
}

func openHouse(t *testing.T, path string, box *inbox) *house {
	t.Helper()
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	h := &house{t: t, inbox: box, now: time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC), revoked: map[string]bool{}}
	phrases.Now = func() time.Time { return h.now }
	h.service = NewService(Options{Store: store, Reach: box, Sources: h, Owner: owner, Phrases: phrases, Now: func() time.Time { return h.now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Tool: "list_service_alerts"})
	t.Cleanup(func() { _ = h.service.Close() })
	return h
}

func notice(event string, severity Severity, title string) Notice {
	return Notice{Source: "监控", EventID: event, Severity: severity, Title: title}
}

// send 交来一次，时间写现在。
func (h *house) send(n Notice, recovered bool) Result {
	h.t.Helper()
	n.Recovered = recovered
	if n.At.IsZero() {
		n.At = h.now
	}
	_, result, err := h.service.Receive(h.t.Context(), n)
	if err != nil {
		h.t.Fatal(err)
	}
	return result
}

// after 过 wait 这么久：中间到时候要说的照时候说。返回这期间告诉过的。
func (h *house) after(wait time.Duration) []string {
	h.t.Helper()
	until := h.now.Add(wait)
	for {
		next, err := h.service.round(h.t.Context())
		if err != nil {
			h.t.Fatal(err)
		}
		if next.IsZero() || next.After(until) {
			break
		}
		if next.After(h.now) {
			h.now = next
		}
	}
	h.now = until
	if _, err := h.service.round(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
	return h.inbox.take()
}

func (h *house) want(what string, got []string, want ...string) {
	h.t.Helper()
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		h.t.Errorf("%s：\n%q\n应该是\n%q", what, got, want)
	}
}

// 严重的说一次；同一件反复来只更新；恢复了、稳住以后再说一次；隔一阵又出事是「又出事了」，要稳住更久才说恢复。
func TestSevereIsToldOnceAndAgainWhenRecovered(t *testing.T) {
	box := &inbox{outcome: brain.AnnouncementSpoken}
	h := openHouse(t, "", box)
	down := notice("api", SeverityCritical, "接口报错变多。")
	if got := h.send(down, false); got != ResultRecorded {
		t.Error(got)
	}
	h.want("先等一等", h.after(gather-time.Second))
	h.want("说一次", h.after(2*time.Second), "监控 说出事了：接口报错变多。")
	for range 5 {
		h.now = h.now.Add(10 * time.Minute)
		if got := h.send(down, false); got != ResultUnchanged {
			t.Error(got)
		}
	}
	down.Title, down.Body = "接口全挂了", "详细"
	if got := h.send(down, false); got != ResultUpdated {
		t.Error(got)
	}
	h.want("反复来、内容换了，不重复说", h.after(time.Hour))
	if got := h.send(down, true); got != ResultRecovered {
		t.Error(got)
	}
	if got := h.send(down, true); got != ResultUnchanged {
		t.Error(got)
	}
	h.want("恢复了先稳一稳", h.after(settleFirst-time.Second))
	h.now = h.now.Add(2 * time.Second)
	if _, err := h.service.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(box.told) != 1 || box.told[0].route != "" {
		t.Errorf("家里出过声的，恢复了照主人定的走法：%+v", box.told)
	}
	h.want("再说一次", box.take(), "监控 说恢复了：接口全挂了。")
	h.want("之后没了", h.after(24*time.Hour-time.Hour))
	if got := h.send(down, false); got != ResultReopened {
		t.Error(got)
	}
	h.want("又出事", h.after(gather), "监控 说又出事了：接口全挂了。")
	h.send(down, true)
	h.want("第二次要稳住更久", h.after(2*settleFirst-time.Second))
	h.want("稳住了", h.after(time.Second), "监控 说恢复了：接口全挂了。")
	h.now = h.now.Add(freshAfter + time.Hour)
	h.send(down, false)
	h.want("隔了一天以上，从头算", h.after(gather), "监控 说出事了：接口全挂了。")
}

// 时好时坏：没稳住就又坏的不说恢复、也不再说出事；越来越久才说恢复。一天里来回一百次，说不了几句，最后一句总和真的一样。
func TestFlappingStaysQuiet(t *testing.T) {
	box := &inbox{outcome: brain.AnnouncementSpoken}
	h := openHouse(t, "", box)
	flapping := notice("probe", SeverityCritical, "外面打不开")
	var said []string
	for range 100 {
		h.send(flapping, false)
		said = append(said, h.after(4*time.Minute)...)
		h.send(flapping, true)
		said = append(said, h.after(7*time.Minute)...)
	}
	if len(said) > 6 {
		t.Errorf("来回一百次说了 %d 句：%q", len(said), said)
	}
	if last := said[len(said)-1]; strings.Contains(last, "恢复") {
		t.Errorf("还在来回，最后一句却是恢复了：%q", said)
	}
	h.want("真的稳住了才说", h.after(time.Hour), "监控 说恢复了：外面打不开。")
}

// 不严重的只放 App、恢复了不说；变严重了要说，说的是变严重了；告诉他之前就好了的，写已经恢复了。
func TestMinorStaysInTheAppUntilItGetsWorse(t *testing.T) {
	box := &inbox{outcome: brain.AnnouncementSpoken}
	h := openHouse(t, "", box)
	disk := notice("disk", SeverityWarning, "磁盘快满了")
	h.send(disk, false)
	if _, err := h.service.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(gather)
	if _, err := h.service.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(box.told) != 1 || box.told[0].route != outreach.RouteApp || box.told[0].target != "1" || !box.told[0].announcement.OwnerOnly || !box.told[0].announcement.FromOutside {
		t.Fatalf("%+v", box.told)
	}
	h.want("不严重的", box.take(), "监控 说有件事，不算严重：磁盘快满了。")
	disk.Severity = SeverityCritical
	h.send(disk, false)
	h.now = h.now.Add(gather)
	if _, err := h.service.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(box.told) != 1 || box.told[0].route != "" {
		t.Fatalf("变严重的照主人定的走法：%+v", box.told)
	}
	h.want("变严重", box.take(), "监控 说变严重了：磁盘快满了。")
	disk.Severity = SeverityWarning // 又轻了，再恢复：他听过严重的，恢复了要说
	h.send(disk, false)
	h.send(disk, true)
	h.want("恢复", h.after(time.Hour), "监控 说恢复了：磁盘快满了。")

	memory := notice("memory", SeverityInfo, "内存涨了")
	h.send(memory, false)
	h.now = h.now.Add(time.Second)
	h.send(memory, true)
	h.want("还没告诉他就好了", h.after(time.Hour), "监控 说出过事，现在已经恢复了：内存涨了。")
	h.send(notice("never", SeverityCritical, "没听说过"), true)
	h.want("只收到过恢复的不说", h.after(time.Hour))
}

// 一下子来一大批：合成一条，念三件；接着来的攒着，过了间隔再合成一条。不严重的另一条，只放 App。
func TestBurstBecomesOneMessage(t *testing.T) {
	box := &inbox{outcome: brain.AnnouncementSpoken}
	h := openHouse(t, "", box)
	for i := range 25 {
		h.send(notice(fmt.Sprint("a", i), SeverityCritical, fmt.Sprintf("第%d个坏了", i)), false)
		h.send(notice(fmt.Sprint("b", i), SeverityWarning, fmt.Sprintf("第%d个有点慢", i)), false)
	}
	h.now = h.now.Add(gather)
	if _, err := h.service.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(box.told) != 2 {
		t.Fatalf("两条：%+v", box.told)
	}
	aloud := box.told[slices.IndexFunc(box.told, func(one told) bool { return one.route == "" })]
	if aloud.aloud != "监控 说出了 25 件事：第0个坏了；第1个坏了；第2个坏了；还有 22 件。" || aloud.target != "" || strings.Count(aloud.text, "坏了") != listedTitles {
		t.Errorf("%+v", aloud)
	}
	box.take()
	h.now = h.now.Add(time.Minute)
	h.send(notice("c1", SeverityCritical, "又一个"), false)
	h.now = h.now.Add(time.Minute)
	h.send(notice("c2", SeverityCritical, "再一个"), false)
	h.send(notice("c3", SeverityWarning, "慢"), false)
	h.want("隔开", h.after(aloudGap-2*time.Minute-time.Second))
	h.want("攒着的合成一条", h.after(time.Second), "监控 说出了 2 件事：又一个；再一个。")
	h.want("只放 App 的隔得更久", h.after(silentGap-aloudGap), "监控 说有件事，不算严重：慢。")
}

// 家里没出过声的（夜里、没有终端），恢复了也不出声；说恢复之前又坏了的，那句不说。
func TestRecoveryIsOnlyHeardWhenTheProblemWas(t *testing.T) {
	box := &inbox{outcome: brain.AnnouncementPosted}
	h := openHouse(t, "", box)
	night := notice("db", SeverityCritical, "库连不上")
	h.send(night, false)
	h.want("夜里", h.after(gather), "监控 说出事了：库连不上。")
	h.send(night, true)
	h.now = h.now.Add(settleFirst)
	box.hold = true
	if _, err := h.service.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Second)
	h.send(night, false) // 排着等说的时候又坏了
	box.hold = false
	for _, deliver := range box.held {
		deliver()
	}
	box.held = nil
	h.want("「恢复了」不说了，说又出事", h.after(gather+aloudGap), "监控 说又出事了：库连不上。")
	h.send(night, true)
	h.now = h.now.Add(settleLongest)
	if _, err := h.service.round(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(box.told) != 1 || box.told[0].route != outreach.RouteApp {
		t.Errorf("没出过声的，恢复只放 App：%+v", box.told)
	}
}

// 排着等说的这会儿已经恢复了：说的是现在的样子，之后不再说一遍恢复。
func TestTellsHowItIsWhenItFinallySpeaks(t *testing.T) {
	box := &inbox{outcome: brain.AnnouncementSpoken, hold: true}
	h := openHouse(t, "", box)
	h.send(notice("a", SeverityCritical, "甲"), false)
	h.send(notice("b", SeverityCritical, "乙"), false)
	h.after(gather)
	h.send(notice("a", SeverityCritical, "甲"), true)
	h.want("还在排着", h.after(time.Hour))
	box.hold = false
	box.held[0]()
	h.want("现在的样子", box.take(), "监控 说出事了：乙。\n监控 说出过事，现在已经恢复了：甲。")
	h.want("甲不再说恢复", h.after(time.Hour))
	h.send(notice("b", SeverityCritical, "乙"), true)
	h.want("乙说恢复", h.after(time.Hour), "监控 说恢复了：乙。")
}

// 迟到的、过时的不算数；写着以后的时间的当成现在；时间不写时区以外的错在入口就拦了。
func TestOldNewsIsIgnored(t *testing.T) {
	h := openHouse(t, "", &inbox{outcome: brain.AnnouncementSpoken})
	start := h.now.Add(-time.Hour)
	at := func(minutes int, severity Severity, recovered bool) Result {
		n := notice("x", severity, "甲")
		n.At = start.Add(time.Duration(minutes) * time.Minute)
		return h.send(n, recovered)
	}
	for i, step := range []struct {
		got, want Result
	}{{at(10, SeverityCritical, true), ResultRecovered}, {at(5, SeverityCritical, false), ResultOutdated}, {at(10, SeverityCritical, false), ResultOutdated},
		{at(20, SeverityCritical, false), ResultReopened}, {at(15, SeverityInfo, false), ResultOutdated}, {at(12, SeverityCritical, true), ResultOutdated},
		{at(600, SeverityWarning, false), ResultUpdated}} {
		if step.got != step.want {
			t.Errorf("第 %d 步：%s，应该是 %s", i+1, step.got, step.want)
		}
	}
	list, err := h.service.Alerts(t.Context(), owner, Query{Limit: 10})
	if err != nil || len(list) != 1 || !list[0].ChangedAt.Equal(h.now) || list[0].State != StateOpen || list[0].StartedAt.IsZero() {
		t.Errorf("%+v %v", list, err)
	}
	h.want("恢复先到、出事后到的也要说", h.after(time.Hour), "监控 说有件事，不算严重：甲。")
}

// 令牌作废了：没说的不说，正排着的那条也不说；记着的还看得到。
func TestRevokedSourceFallsSilent(t *testing.T) {
	box := &inbox{outcome: brain.AnnouncementSpoken, hold: true}
	h := openHouse(t, "", box)
	h.send(notice("a", SeverityCritical, "甲"), false)
	h.after(gather)
	h.send(notice("b", SeverityCritical, "乙"), false)
	h.revoked["监控"] = true
	box.hold = false
	box.held[0]()
	h.want("一句都不说", h.after(24*time.Hour))
	if list, err := h.service.Alerts(t.Context(), owner, Query{Limit: 10}); err != nil || len(list) != 2 {
		t.Errorf("%+v %v", list, err)
	}
}

// 每一步之间重启：说好了要说的那条接着说，说过的不再说。
func TestRestartNeitherRepeatsNorLoses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.db")
	box := &inbox{outcome: brain.AnnouncementSpoken, hold: true}
	h := openHouse(t, path, box)
	h.send(notice("a", SeverityCritical, "甲"), false)
	h.after(gather) // 存下、交出去了，还没有结果就停了
	at := h.now
	_ = h.service.Close()

	box = &inbox{outcome: brain.AnnouncementSpoken}
	h = openHouse(t, path, box)
	h.now = at
	h.want("接着说", h.after(time.Minute), "监控 说出事了：甲。")
	at = h.now
	if _, err := h.service.opts.Store.db.Exec(`UPDATE service_messages SET delivered_at = NULL; UPDATE service_alerts SET sounded = 0`); err != nil { // 说完了、没记下就停了
		t.Fatal(err)
	}
	_ = h.service.Close()
	posted := box.posted
	box = &inbox{outcome: brain.AnnouncementSpoken, posted: posted}
	h = openHouse(t, path, box)
	h.now = at
	h.want("不再说", h.after(time.Hour))
	h.send(notice("a", SeverityCritical, "甲"), true)
	h.want("恢复照样说", h.after(time.Hour), "监控 说恢复了：甲。")
}

// 对方写的字：看不见的去掉、换行并成一行；网址只收 https；没有字的标题不收。
func TestNoticeIsCleaned(t *testing.T) {
	h := openHouse(t, "", &inbox{})
	got, _, err := h.service.Receive(t.Context(), Notice{Source: "监控", EventID: "1", Severity: SeverityInfo, Title: " 第一行\n第\u202e二\u200b行\x07 ", Body: "a\r\n\tb\x00c\n", URL: "https://example.com/a?b=1", At: h.now})
	if err != nil || got.Title != "第一行 第二行" || got.Body != "a\n\tbc" || got.URL != "https://example.com/a?b=1" {
		t.Errorf("%+v %v", got, err)
	}
	for _, address := range []string{"http://example.com", "javascript:alert(1)", "https://", "https:foo", "//example.com", "https://user:pass@example.com/", "HTTPS//x", "https://exa mple.com"} {
		if _, _, err := h.service.Receive(t.Context(), Notice{Source: "监控", EventID: "1", Severity: SeverityInfo, Title: "x", URL: address, At: h.now}); !errors.Is(err, ErrAddress) {
			t.Errorf("%q：%v", address, err)
		}
	}
	if _, _, err := h.service.Receive(t.Context(), Notice{Source: "监控", EventID: "1", Severity: SeverityInfo, Title: "\u200b\n", At: h.now}); !errors.Is(err, ErrNoVisibleTitle) {
		t.Error(err)
	}
	h.service.opts.Owner = ""
	if _, _, err := h.service.Receive(t.Context(), notice("1", SeverityInfo, "x")); !errors.Is(err, ErrNoOwner) {
		t.Error(err)
	}
}

// 标题念出来的样子。
func TestSpeakable(t *testing.T) {
	for title, want := range map[string]string{
		"接口报错变多":                                  "接口报错变多",
		"API error rate > 5% | prod":              "API error rate 5% prod",
		"Pod payment-service-7f9c6d5b8-x2x4k 重启了": "Pod 重启了",
		"看 https://example.com/x 这里":              "看 这里",
		"🔥🔥🔥":                                     "", "***": "", "https://example.com/a/very/long/path": "",
		"<b>坏了</b> `rm -rf`":           "b 坏了 b rm -rf",
		"磁盘用了 91.5%，剩 2 GiB":           "磁盘用了 91.5%，剩 2 GiB",
		strings.Repeat("长", 60):        strings.Repeat("长", 40) + "…",
		strings.Repeat("abcdefg ", 20): strings.TrimSpace(strings.Repeat("abcdefg ", 10)) + "…",
	} {
		if got := speakable(title); got != want {
			t.Errorf("%q → %q，应该是 %q", title, got, want)
		}
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	for language, want := range map[string]string{"zh": "监控 说出事了：是什么我念不出来，App 里看得到。", "ja": "監視", "en": "app"} {
		alert := Alert{Source: map[string]string{"zh": "监控", "ja": "監視", "en": "Monitor"}[language], Title: "🔥", State: StateOpen, Severity: SeverityCritical, Occurrence: 1}
		text, aloud := Words{phrases}.tell([]item{{alert: alert, occurrence: 1, telling: tellProblem}}, language)
		if !strings.Contains(aloud, want) || !strings.Contains(text, "🔥") {
			t.Errorf("%s：%q %q", language, text, aloud)
		}
	}
}

// App 里那条消息下面写的是现在怎样；别人的、别的消息没有。清掉放够了的、彻底删一个人的都干净；一个来源记满了去掉恢复了的、最久没来的。
func TestStateLinesAndCleaning(t *testing.T) {
	h := openHouse(t, "", &inbox{outcome: brain.AnnouncementSpoken})
	h.send(notice("a", SeverityCritical, "甲"), false)
	h.send(notice("b", SeverityCritical, "乙"), false)
	h.after(gather)
	h.send(notice("a", SeverityCritical, "甲"), true)
	recovered := h.now.Local().Format("1月2日 15:04") + " 恢复了"
	lines, err := h.service.ToldLines(t.Context(), owner, "service-1", "zh")
	if err != nil || !slices.Equal(lines, []string{"甲：" + recovered, "乙：还没恢复"}) {
		t.Errorf("%q %v", lines, err)
	}
	for _, other := range [][2]string{{"别人", "service-1"}, {owner, "service-9"}, {owner, "watch-1-2"}, {owner, "service-x"}} {
		if lines, err := h.service.ToldLines(t.Context(), other[0], other[1], "zh"); err != nil || len(lines) != 0 {
			t.Errorf("%v：%q %v", other, lines, err)
		}
	}
	h.after(time.Hour)
	h.now = h.now.Add(KeepRecovered)
	if err := h.service.opts.Store.clean(t.Context(), h.now); err != nil {
		t.Fatal(err)
	}
	if list, err := h.service.Alerts(t.Context(), owner, Query{Limit: 10}); err != nil || len(list) != 1 || list[0].Title != "乙" {
		t.Errorf("恢复了的满 30 天删，没恢复的留着：%+v %v", list, err)
	}
	for i := range maxPerSource + 5 {
		h.now = h.now.Add(time.Second)
		h.send(notice(fmt.Sprint("n", i), SeverityInfo, "丙"), i%2 == 0)
	}
	var total, open int
	if err := h.service.opts.Store.db.QueryRow(`SELECT COUNT(*), SUM(state = 'open') FROM service_alerts`).Scan(&total, &open); err != nil || total != maxPerSource || open != (maxPerSource+5)/2+1 {
		t.Errorf("最多 %d 件，没恢复的都在：%d %d %v", maxPerSource, total, open, err)
	}
	if err := h.service.ErasePerson(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"service_alerts", "service_messages", "service_message_items"} {
		var left int
		if err := h.service.opts.Store.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&left); err != nil || left != 0 {
			t.Errorf("%s 还剩 %d %v", table, left, err)
		}
	}
}

// 给人看的清单：还没恢复的在前，严重的在最上面，同样轻重的新的在前；恢复了的在后，新的在前。哪一页断开都一件不重、一件不漏。
func TestUrgentAlertsComeFirst(t *testing.T) {
	h := openHouse(t, "", &inbox{})
	for _, one := range []struct {
		title     string
		severity  Severity
		recovered bool
	}{{"严重·早", SeverityCritical, false}, {"留意", SeverityWarning, false}, {"知道一下·早", SeverityInfo, false}, {"严重·好了", SeverityCritical, true}, {"严重·晚", SeverityCritical, false},
		{"知道一下·晚", SeverityInfo, false}, {"知道一下·好了", SeverityInfo, true}} {
		h.now = h.now.Add(time.Minute)
		h.send(notice(one.title, one.severity, one.title), one.recovered)
	}
	open := []string{"严重·晚", "严重·早", "留意", "知道一下·晚", "知道一下·早"}
	recovered := []string{"知道一下·好了", "严重·好了"}
	for state, want := range map[State][]string{StateOpen: open, StateRecovered: recovered, "": append(slices.Clone(open), recovered...)} {
		for limit := 1; limit <= len(want)+1; limit++ {
			var titles []string
			for query := (Query{State: state, UrgentFirst: true, Limit: limit}); len(titles) <= len(want); {
				page, err := h.service.Alerts(t.Context(), owner, query)
				if err != nil {
					t.Fatal(err)
				}
				if len(page) == 0 {
					break
				}
				for _, alert := range page {
					titles = append(titles, alert.Title)
				}
				query.Before = CursorOf(page[len(page)-1])
			}
			if !slices.Equal(titles, want) {
				t.Errorf("%q 一页 %d 件：%v，应是 %v", state, limit, titles, want)
			}
		}
	}
}

// 翻页：最近有变化的在前，一件不重、一件不漏；按怎样了分开看。
func TestPaging(t *testing.T) {
	h := openHouse(t, "", &inbox{})
	for i := range 7 {
		h.send(notice(fmt.Sprint(i), SeverityInfo, fmt.Sprint(i)), i == 3) // 时间都一样：靠编号分先后
	}
	var titles []string
	for query := (Query{Limit: 3}); ; {
		page, err := h.service.Alerts(t.Context(), owner, query)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, alert := range page {
			titles = append(titles, alert.Title)
		}
		query.Before = CursorOf(page[len(page)-1])
	}
	if !slices.Equal(titles, []string{"6", "5", "4", "3", "2", "1", "0"}) {
		t.Error(titles)
	}
	if page, err := h.service.Alerts(t.Context(), owner, Query{State: StateRecovered, Limit: 3}); err != nil || len(page) != 1 {
		t.Error(page, err)
	}
	if _, err := h.service.Alert(t.Context(), "别人", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人看不到：%v", err)
	}
}
