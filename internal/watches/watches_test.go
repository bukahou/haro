package watches

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/weather"
	"github.com/bukahou/haro/internal/webpage"
)

// 盯着的从头到尾：库是真的，网站、模型、天气、告诉他的那一处是假的，钟由测试拨。

var (
	silent = slog.New(slog.DiscardHandler)
	tokyo  = time.FixedZone("JST", 9*3600)
)

func at(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, tokyo) }

// line 是页面上的一行：「位置|字」，没写位置的在 p 里。
func pageOf(lines ...string) webpage.Page {
	page := webpage.Page{Title: "甲店"}
	for _, line := range lines {
		path, text, ok := strings.Cut(line, "|")
		if !ok {
			path, text = "p", line
		}
		page.Lines = append(page.Lines, webpage.Line{Text: text, Path: " html body " + path})
	}
	return page
}

// web 是假的网站：每个网址现在是什么样，或者打不开的原因。
type web struct {
	mu    sync.Mutex
	pages map[string]webpage.Page
	down  map[string]webpage.Problem
	fails map[string]error // 打不开、连错误一起写明的
	reads []string
	hold  chan struct{} // 不为 nil 时，等它关了才给
}

func (w *web) Read(ctx context.Context, address string) (webpage.Page, error) {
	w.mu.Lock()
	w.reads = append(w.reads, address)
	page, problem, failure, hold := w.pages[address], w.down[address], w.fails[address], w.hold
	w.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return webpage.Page{}, ctx.Err()
		}
	}
	if failure != nil {
		return webpage.Page{}, failure
	}
	if problem != "" {
		return webpage.Page{}, &webpage.ReadError{Problem: problem, Err: errors.New("打不开")}
	}
	page.URL = address
	return page, nil
}

func (w *web) set(address string, lines ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pages[address], w.down[address] = pageOf(lines...), ""
}

func (w *web) breakWith(address string, problem webpage.Problem) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.down[address] = problem
}

func (w *web) breakWithError(address string, failure error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fails = map[string]error{address: failure}
}

func (w *web) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.reads)
}

// scriptedJudge 照本子答：locate、judge 收到给它看的几行，交回结果。asked 是一共问了几次模型。
type scriptedJudge struct {
	asked  atomic.Int32
	mu     sync.Mutex
	locate func(request LocateRequest) (Location, error)
	judge  func(request JudgeRequest) (Verdict, error)
	seen   []JudgeRequest
	// 话题、邮箱：没写的答「一条都没有」
	news    func(request NewsRequest) Picked
	letters func(request LettersRequest) PickedLetters
	// ends 判断有没有终点；没写的答没有。endings 是问了几次（不算进 asked）
	ends    func(what string) (bool, error)
	endings atomic.Int32
}

func (s *scriptedJudge) Ends(_ context.Context, what string) (bool, error) {
	s.endings.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ends == nil {
		return false, nil
	}
	return s.ends(what)
}

func (s *scriptedJudge) News(_ context.Context, request NewsRequest) (Picked, error) {
	s.asked.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.news == nil {
		return Picked{}, nil
	}
	return s.news(request), nil
}

func (s *scriptedJudge) Letters(_ context.Context, request LettersRequest) (PickedLetters, error) {
	s.asked.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.letters == nil {
		return PickedLetters{}, nil
	}
	return s.letters(request), nil
}

func (s *scriptedJudge) Locate(_ context.Context, request LocateRequest) (Location, error) {
	s.asked.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.locate(request)
}

func (s *scriptedJudge) Judge(_ context.Context, request JudgeRequest) (Verdict, error) {
	s.asked.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, request)
	return s.judge(request)
}

// lineOf 是给模型看的几行里含着 text 的那一行的编号；没有时是 0。
func lineOf(lines []numbered, text string) int {
	i := slices.IndexFunc(lines, func(line numbered) bool { return strings.Contains(line.Text, text) })
	if i < 0 {
		return 0
	}
	return lines[i].Number
}

// priceJudge 找写着「円」的那一行：值就是它；没有了就说找不到。变了的都算主人要的。
func priceJudge() *scriptedJudge {
	price := func(lines []numbered) (int, string) {
		number := lineOf(lines, "円")
		if number == 0 {
			return 0, ""
		}
		i := slices.IndexFunc(lines, func(line numbered) bool { return line.Number == number })
		return number, strings.TrimPrefix(lines[i].Text, "价格 ")
	}
	return &scriptedJudge{locate: func(request LocateRequest) (Location, error) {
		number, value := price(request.Lines)
		return Location{Found: number != 0, Lines: []int{number}, Value: value}, nil
	}, judge: func(request JudgeRequest) (Verdict, error) {
		number, value := price(request.Lines)
		if number == 0 {
			return Verdict{Outcome: OutcomeMissing}, nil
		}
		return Verdict{Outcome: OutcomeChanged, Line: number, Value: value, Note: "价格变了"}, nil
	}}
}

// sky 是假的天气预报：从 today 起 7 天，没写的那天是 10–20 度、不下雨。
type sky struct {
	mu    sync.Mutex
	now   func() time.Time
	days  map[string]weather.DayCast
	down  bool
	asked int
}

func (s *sky) set(date string, high, low, chance float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.days[date] = weather.DayCast{High: &high, Low: &low, RainChancePercent: &chance}
}

func (s *sky) ForecastFor(_ context.Context, _ weather.Place, days int) (weather.Forecast, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	if s.down {
		return weather.Forecast{}, errors.New("天气服务没回")
	}
	var out weather.Forecast
	for i := range days {
		date := dayText(s.now().In(tokyo).AddDate(0, 0, i))
		day, ok := s.days[date]
		if !ok {
			day = weather.DayCast{High: new(20.0), Low: new(10.0), RainChancePercent: new(0.0)}
		}
		day.Date = date
		out.Days = append(out.Days, day)
	}
	return out, nil
}

// message 是告诉他的一条。
type message struct {
	person, id, text, route string
	ownerOnly, noContent    bool
}

// messenger 是告诉他的那一处：照真的那样在别的 goroutine 里问最新的话、记下、交回结果。silentFor 里的只收下、不交回结果（装成说到一半就重启了）。
type messenger struct {
	mu       sync.Mutex
	posted   []message
	outside  []bool
	stuck    bool
	outcomes sync.WaitGroup
}

func (m *messenger) Tell(announcement brain.Announcement, asked outreach.Route, _ time.Time) {
	m.mu.Lock()
	stuck := m.stuck
	m.mu.Unlock()
	m.outcomes.Go(func() {
		line := brain.AnnouncementLine{Text: announcement.Text, FromOutside: announcement.FromOutside}
		if announcement.Latest != nil {
			var err error
			if line, err = announcement.Latest(); err != nil {
				return
			}
			if line.Text == "" {
				announcement.Done(brain.AnnouncementMoot)
				return
			}
		}
		m.mu.Lock()
		m.posted = append(m.posted, message{announcement.Person, announcement.Outreach.ID, line.Text, string(asked), announcement.OwnerOnly, announcement.NoContent})
		m.outside = append(m.outside, line.FromOutside)
		m.mu.Unlock()
		if !stuck {
			announcement.Done(brain.AnnouncementChimed)
		}
	})
}

func (m *messenger) Posted(person, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.ContainsFunc(m.posted, func(told message) bool { return told.person == person && told.id == id })
}

func (m *messenger) texts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, told := range m.posted {
		out = append(out, strings.TrimSpace(told.route+" "+told.text))
	}
	return out
}

// desk 是一个跑着的服务端；path、web、judge、messenger、sky 重启也在。
type desk struct {
	t         *testing.T
	path      string
	now       *atomic.Int64
	web       *web
	judge     *scriptedJudge
	messenger *messenger
	sky       *sky
	search    *searchService
	box       *letterBox
	homeOpen  *atomic.Bool // 家里的终端不用凭证也能连（改了要重启才算）
	broke     *atomic.Bool // 今天的钱用完了
	serves    func(ctx context.Context, person string) bool
	service   *Service
	store     *Store
	cancel    context.CancelFunc // 只叫它停，不等
	stop      func()
}

var errBroke = errors.New("今天的上限到了")

func newDesk(t *testing.T, now time.Time) *desk {
	d := &desk{t: t, path: filepath.Join(t.TempDir(), "notes.db"), now: &atomic.Int64{}, web: &web{pages: map[string]webpage.Page{}, down: map[string]webpage.Problem{}},
		judge: priceJudge(), messenger: &messenger{}, broke: &atomic.Bool{},
		search: &searchService{}, box: &letterBox{}, homeOpen: &atomic.Bool{}}
	d.now.Store(now.Unix())
	d.sky = &sky{days: map[string]weather.DayCast{}, now: func() time.Time { return time.Unix(d.now.Load(), 0) }}
	d.start()
	return d
}

// start 起服务端（重启也用它）。
func (d *desk) start() {
	d.t.Helper()
	store, err := OpenStore(d.t.Context(), d.path)
	if err != nil {
		d.t.Fatal(err)
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		d.t.Fatal(err)
	}
	phrases.Now = func() time.Time { return time.Unix(d.now.Load(), 0) }
	d.store = store
	d.service = NewService(store, Options{Reader: d.web, Judge: d.judge, Home: weather.FixedHome{Place: weather.Place{Name: "家"}}, Forecaster: d.sky, Reach: d.messenger,
		Searcher: d.search, Mailbox: d.box, CredentialsRequired: !d.homeOpen.Load(),
		Quiet: quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour, Location: tokyo}, Phrases: phrases, Location: tokyo,
		Allow: func(context.Context) error {
			if d.broke.Load() {
				return errBroke
			}
			return nil
		}, OverBudget: func(err error) bool { return errors.Is(err, errBroke) }, Serves: d.serves,
		Now: func() time.Time { return time.Unix(d.now.Load(), 0) }, SiteGap: -1, // 测试里钟是停着的
		Retry: 10 * time.Millisecond, Logger: silent})
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	stopped := make(chan struct{})
	go func() { defer close(stopped); d.service.Run(ctx) }()
	d.stop = sync.OnceFunc(func() {
		cancel()
		<-stopped
		d.messenger.outcomes.Wait()
		_ = store.Close()
	})
	d.t.Cleanup(func() { d.stop() })
}

func (d *desk) restart() { d.t.Helper(); d.stop(); d.start() }

const shop = "https://shop.example.com/item"

func pageInput(what string) Input {
	return Input{What: what, Target: Target{URL: shop}, Language: "zh", Source: SourceChat}
}

func (d *desk) create(person string, input Input) Watch {
	d.t.Helper()
	w, err := d.service.Create(d.t.Context(), person, input)
	if err != nil {
		d.t.Fatal(err)
	}
	return w
}

func (d *desk) get(w Watch) Watch {
	d.t.Helper()
	found, err := d.service.Get(d.t.Context(), w.Person, w.ID)
	if err != nil {
		d.t.Fatal(err)
	}
	return found
}

// goTo 拨到 now，等到该做的都做完了（没有到点的、没有要告诉的）。
func (d *desk) goTo(now time.Time) {
	d.t.Helper()
	d.now.Store(now.Unix())
	d.service.Wake()
	d.settled()
}

func (d *desk) settled() {
	d.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			d.t.Fatal("一直没忙完")
		}
		if !d.working() {
			return
		}
	}
}

// working：先看库、再看正在做的、再看一次库 —— 看完、说完的都先存下才放开，三样都闲着才是真的没事了。
func (d *desk) working() bool {
	d.t.Helper()
	if d.due() {
		return true
	}
	d.service.mu.Lock()
	busy := len(d.service.busy)+len(d.service.telling) > 0
	d.service.mu.Unlock()
	return busy || d.due()
}

// due 判断库里还有没有这会儿该看的、该说的。
func (d *desk) due() bool {
	d.t.Helper()
	list, err := queryWatches(d.t.Context(), d.store.db, live+`1`)
	if err != nil {
		d.t.Fatal(err)
	}
	now := d.service.opts.Now()
	return slices.ContainsFunc(list, func(w Watch) bool {
		at, pending := d.service.tellAt(w)
		return w.Active() && (!w.Progress.NextCheck.After(now) || !now.Before(w.Until)) || pending && !at.After(now)
	})
}

// nextOf 拨到这一件下一次看的时刻。
func (d *desk) next(w Watch) { d.t.Helper(); d.goTo(d.get(w).Progress.NextCheck) }

func (d *desk) told(want ...string) {
	d.t.Helper()
	if got := d.messenger.texts(); !slices.Equal(got, want) {
		d.t.Errorf("告诉他的：%q\n应是：%q", got, want)
	}
}

// 没变就不问模型：建的时候问一次，之后页面一字不差、只有广告和时间变了的，看多少次都不问；值变了才问一次，告诉他从多少变到多少。
func TestUnchangedPagesDoNotAskTheModel(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "耳机", "div.price|价格 12,800円", "div.ad|今天的广告 0", "footer|10:00 更新")
	w := d.create("主人", pageInput("耳机的价格"))
	if w.Progress.Value != "12,800円" || d.judge.asked.Load() != 1 {
		t.Fatalf("第一次看到 %q，问了 %d 次", w.Progress.Value, d.judge.asked.Load())
	}
	for i := range 10 {
		if i > 3 {
			d.web.set(shop, "耳机", "div.ad|今天的广告 "+fmt.Sprint(i), "div.ad|又一条 "+fmt.Sprint(i), "div.price|价格 12,800円", "footer|更新了 "+fmt.Sprint(i))
		}
		reads := d.web.count()
		d.next(w)
		if d.web.count() != reads+1 {
			t.Fatalf("第 %d 天：去看了 %d 次", i, d.web.count()-reads)
		}
	}
	if asked := d.judge.asked.Load(); asked != 1 {
		t.Errorf("没变的十次里问了模型 %d 次", asked-1)
	}
	d.told()
	d.web.set(shop, "耳机", "div.ad|广告", "div.price|价格 11,800円")
	d.next(w)
	if asked := d.judge.asked.Load(); asked != 2 {
		t.Errorf("变了问一次：一共 %d 次", asked)
	}
	if seen := d.judge.seen[0]; len(seen.Lines) != 3 || seen.Watch.Progress.Value != "12,800円" {
		t.Errorf("只给那一带的几行：%+v", seen.Lines)
	}
	d.told("「耳机的价格」变了：从「12,800円」变成「11,800円」。")
	if d.messenger.outside[0] {
		t.Error("只有价格的不算别人写的话（onlyAmount）")
	}
	d.next(w)
	d.next(w)
	if asked := d.judge.asked.Load(); asked != 2 {
		t.Errorf("变过以后又不变：一共 %d 次", asked)
	}
	d.told("「耳机的价格」变了：从「12,800円」变成「11,800円」。")
}

// 同样的字别处也有（每个尺寸都写着「在庫なし」）：少了一行也是变了。
func TestSameTextElsewhereStillCounts(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	stock := func(lines []numbered) int { // M 那一行的下一行
		return lineOf(lines, "M 码") + 1
	}
	text := func(lines []numbered, number int) string {
		return lines[slices.IndexFunc(lines, func(line numbered) bool { return line.Number == number })].Text
	}
	d.judge.locate = func(request LocateRequest) (Location, error) {
		return Location{Found: true, Lines: []int{stock(request.Lines)}, Value: text(request.Lines, stock(request.Lines))}, nil
	}
	d.judge.judge = func(request JudgeRequest) (Verdict, error) {
		value := text(request.Lines, stock(request.Lines))
		outcome := OutcomeChanged
		if value == request.Watch.Progress.Value {
			outcome = OutcomeSame
		}
		return Verdict{Outcome: outcome, Line: stock(request.Lines), Value: value}, nil
	}
	d.web.set(shop, "dt|S 码", "dd|没有货", "dt|M 码", "dd|没有货", "dt|L 码", "dd|没有货")
	w := d.create("主人", pageInput("M 码有没有货"))
	d.web.set(shop, "dt|S 码", "dd|有货", "dt|M 码", "dd|没有货", "dt|L 码", "dd|没有货") // 别的尺寸有货了
	d.next(w)
	d.told()
	d.web.set(shop, "dt|S 码", "dd|有货", "dt|M 码", "dd|有货", "dt|L 码", "dd|没有货")
	d.next(w)
	d.told("「M 码有没有货」变了：从「没有货」变成「有货」。")
	if asked := d.judge.asked.Load(); asked != 3 {
		t.Errorf("一共问了 %d 次", asked)
	}
}

// 变了、但不是他要的那种（还没低于一万）：记下，不告诉他；之后低于一万了才说，从第一次看到的说起。
func TestOnlyWantedChangesAreTold(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	usual := d.judge.judge
	d.judge.judge = func(request JudgeRequest) (Verdict, error) {
		verdict, err := usual(request)
		if verdict.Value != "9,800円" {
			verdict.Outcome = OutcomeOther
		}
		return verdict, err
	}
	d.web.set(shop, "价格 12,800円")
	w := d.create("主人", pageInput("耳机低于一万"))
	d.web.set(shop, "价格 11,000円")
	d.next(w)
	d.told()
	if got := d.get(w).Progress; got.Value != "11,000円" || got.Changed == nil || got.Changed.Previous != "12,800円" || got.Changed.Wanted {
		t.Errorf("记下来的：%+v", got)
	}
	d.web.set(shop, "价格 9,800円")
	d.next(w)
	d.told("「耳机低于一万」变了：从「12,800円」变成「9,800円」。")
}

// 盯一串会多出来的（公告）：清单里多了一条才问模型；别的块里变了不问；模型说和主人要的无关的不说，之后也不再拿它问。
func TestNewEntries(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	newest := func(lines []numbered) numbered {
		return lines[slices.IndexFunc(lines, func(l numbered) bool { return strings.HasPrefix(l.Text, "公告") })]
	}
	d.judge.locate = func(request LocateRequest) (Location, error) {
		first := newest(request.Lines)
		return Location{Found: true, Entries: true, Lines: []int{first.Number, first.Number + 1}, Value: first.Text}, nil
	}
	d.judge.judge = func(request JudgeRequest) (Verdict, error) {
		if !request.Entries || len(request.Lines) != 1 {
			t.Errorf("只给新冒出来的：%+v", request)
		}
		if !strings.HasPrefix(request.Lines[0].Text, "公告") {
			return Verdict{Outcome: OutcomeOther}, nil
		}
		return Verdict{Outcome: OutcomeChanged, Line: request.Lines[0].Number, Value: request.Lines[0].Text, Note: "多了一条公告"}, nil
	}
	list := func(ad string, entries ...string) {
		lines := []string{"h1|公司", "div.ad|" + ad}
		for _, entry := range entries {
			lines = append(lines, "ul.news li a|"+entry)
		}
		d.web.set(shop, lines...)
	}
	list("一", "公告二", "公告一")
	w := d.create("主人", pageInput("有没有新公告"))
	list("二", "公告二", "公告一")
	d.next(w)
	if d.judge.asked.Load() != 1 {
		t.Error("清单以外的变了不问")
	}
	list("三", "公告三", "公告二", "公告一")
	d.next(w)
	d.told("「有没有新公告」有新的：「公告三」。")
	list("三", "推广一条", "公告三", "公告二")
	d.next(w)
	d.next(w)
	d.told("「有没有新公告」有新的：「公告三」。")
	if asked := d.judge.asked.Load(); asked != 3 {
		t.Errorf("一共问了 %d 次，应是 3 次（建、公告三、推广）", asked)
	}
	if changed := d.get(w).Progress.Changed; changed.Note != "多了一条公告" || changed.Evidence != "公告三" || changed.URL != shop {
		t.Errorf("留下的依据：%+v", changed)
	}
}

// 改版了：原来的位置没有了，整页重新找一次；值没变的不说，下次照新的位置比，不再问模型。找不到了连着三次就停，停了只在 App 说一次；重开以后接着看。
func TestRedesignAndLost(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "div.price|价格 12,800円")
	w := d.create("主人", pageInput("耳机的价格"))
	d.web.set(shop, "h1|新的样子", "main section.buy|价格 12,800円")
	d.next(w)
	d.next(w)
	d.told()
	if asked := d.judge.asked.Load(); asked != 2 {
		t.Errorf("改版只重新找一次：一共 %d 次", asked)
	}
	d.web.set(shop, "h1|又一个样子", "main section.sale|价格 9,900円")
	d.next(w)
	d.told("「耳机的价格」变了：从「12,800円」变成「9,900円」。")
	d.web.set(shop, "h1|卖完了")
	for i := range MaxFailures {
		if got := d.get(w); got.Progress.Failures != i || got.StateAt(d.service.Now()) != StateWatching {
			t.Fatalf("第 %d 次以前：%+v", i+1, got.Progress)
		}
		d.next(w)
	}
	stopped := d.get(w)
	if stopped.StateAt(d.service.Now()) != StateUnreadable || stopped.Progress.Problem != ProblemLost || !stopped.Progress.NextCheck.IsZero() {
		t.Errorf("停了：%+v", stopped.Progress)
	}
	const notice = "app 「耳机的价格」连着 3 次没看成，我先不看了：页面打得开，但是上面找不到要盯的。"
	d.told("「耳机的价格」变了：从「12,800円」变成「9,900円」。", notice)
	reads := d.web.count()
	d.goTo(d.service.Now().AddDate(0, 0, 3))
	d.restart()
	d.settled()
	if d.web.count() != reads {
		t.Error("停了还去看")
	}
	d.told("「耳机的价格」变了：从「12,800円」变成「9,900円」。", notice)
	d.web.set(shop, "main section.sale|价格 9,900円")
	if _, err := d.service.Edit(t.Context(), "主人", w.ID, Patch{Paused: new(false)}); err != nil {
		t.Fatal(err)
	}
	d.settled()
	if got := d.get(w); got.StateAt(d.service.Now()) != StateWatching || got.Progress.Failures != 0 || d.web.count() != reads+1 {
		t.Errorf("重开以后：%+v", got.Progress)
	}
}

// 读不到的（404、不给看、连不上）连着算；中间看成一次就从头数。这边网络断了、模型用不了的不算，隔半小时再看。
func TestFailuresInARow(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "价格 100円")
	w := d.create("主人", pageInput("价格"))
	for _, problem := range []webpage.Problem{webpage.ProblemGone, webpage.ProblemRefused} {
		d.web.breakWith(shop, problem)
		d.next(w)
	}
	if p := d.get(w).Progress; p.Failures != 2 || p.Problem != Problem(webpage.ProblemRefused) {
		t.Fatalf("两次：%+v", p)
	}
	d.web.breakWith(shop, "")
	d.next(w)
	if p := d.get(w).Progress; p.Failures != 0 || p.Problem != "" {
		t.Fatalf("看成了：%+v", p)
	}
	d.web.breakWith(shop, webpage.ProblemOffline)
	for range 5 {
		before := d.service.Now()
		d.next(w)
		if wait := d.get(w).Progress.NextCheck.Sub(d.service.Now()); wait != passingRetry || !d.service.Now().After(before) {
			t.Errorf("隔 %v 再看", wait)
		}
	}
	d.web.set(shop, "价格 200円")
	usual := d.judge.judge
	d.judge.judge = func(JudgeRequest) (Verdict, error) { return Verdict{}, errors.New("模型连不上") }
	d.next(w)
	if p := d.get(w).Progress; p.Failures != 0 || p.Problem != ProblemModel || p.Value != "100円" {
		t.Errorf("模型用不了：%+v", p)
	}
	d.judge.judge = usual
	d.next(w)
	d.told("「价格」变了：从「100円」变成「200円」。")
	checks, err := d.service.Checks(t.Context(), "主人", w.ID, 0, false, 50)
	if err != nil || len(checks) != 5 { // 第一次、两次没看成、看成、变了
		t.Errorf("留下的：%d 条 %v", len(checks), err)
	}
}

// 今天的钱用完了：变了的先不看，停到第二天，App 里写得出原因；没变的不花钱，照样看。第二天自己接着看，那次变化没有漏。
func TestDailyBudget(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	const other = "https://other.example.com/"
	d.web.set(shop, "价格 100円")
	d.web.set(other, "价格 5円")
	hourly := pageInput("价格")
	hourly.Every = time.Hour
	w := d.create("主人", hourly)
	hourly.Target.URL = other
	still := d.create("主人", hourly)
	d.broke.Store(true)
	d.web.set(shop, "价格 80円")
	d.goTo(at(1, 12, 30))
	held := d.get(w)
	if held.StateAt(d.service.Now()) != StateBudgetUsed || !held.Progress.HeldUntil.Equal(at(2, 0, 0)) || held.Progress.NextCheck.Before(at(2, 0, 0)) || held.Progress.Problem != ProblemBudget {
		t.Fatalf("停到第二天：%+v", held.Progress)
	}
	if got := d.get(still); got.StateAt(d.service.Now()) != StateWatching || got.Progress.Problem != "" {
		t.Errorf("没变的照样看：%+v", got.Progress)
	}
	if active, err := d.service.CountActive(t.Context(), "主人"); active != 2 || err != nil {
		t.Errorf("钱用完、等第二天的也算在盯：%d %v", active, err)
	}
	d.told()
	reads := d.web.count()
	d.goTo(at(1, 23, 50))
	if d.judge.asked.Load() != 2 {
		t.Errorf("用完以后还在问模型：%d 次", d.judge.asked.Load())
	}
	if got := d.web.count() - reads; got != 1 {
		t.Errorf("只该看没变的那一件：看了 %d 次", got)
	}
	if _, err := d.service.Create(t.Context(), "主人", pageInput("再盯一件")); !errors.Is(err, ErrOverBudget) {
		t.Errorf("用完以后新建：%v", err)
	}
	d.restart()
	d.broke.Store(false)
	d.goTo(at(2, 1, 0))
	if got := d.get(w); got.StateAt(d.service.Now()) != StateWatching || got.Progress.Value != "80円" {
		t.Errorf("第二天：%+v", got.Progress)
	}
	d.told("「价格」变了：从「100円」变成「80円」。")
}
