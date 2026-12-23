// Package watches 是「盯着」：主人要 haro 替他盯着一个网页、天气，隔一阵看一次，有他要的变化就告诉他。
//
//   - 建的时候当场看一次（Service.Create）：读不到、页面上找不到要盯的就不建，说清原因；看到的第一个值念给他听。
//   - 之后由一个调度去看（Service.Run）：网页由 internal/webpage 读，值所在的那几行没变就不问模型（page.go）；变了才把相关的几行交给模型判断是不是
//     他要的变化，它只能用一个工具交回结果（judge.go）。天气的条件在建的时候就换成了结构，由代码自己比（weather.go）。
//   - 告诉他只走 internal/outreach（tell.go）：没说「马上告诉我」的，同一件一天最多告诉一次，之后又变了的留到第二天合成一条说最新的。
//   - 花的钱单独一类、每天有上限：到了就停到第二天，第二天自己接着看。连着几次读不到就停，停了也告诉一次。
//
// 页面上的字是别人写的：看到的值、依据、模型写的一句都只当资料，存在这里、给主人看，⛔ 不进系统提示、记忆、背景记录；告诉他的那一轮标成看过别人写的内容。
//
// 和日程、提醒、要办的在同一个库文件里。主人改得了的几项（盯什么、多久一次、到什么时候、停没停）记进改动记录，能撤销；看到哪了（Progress）不记。
package watches

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/weather"
	"github.com/bukahou/haro/internal/webpage"
)

// Kind 是盯的是什么。
type Kind string

const (
	KindPage    Kind = "page"    // 一个网页
	KindWeather Kind = "weather" // 天气
)

// 上限和默认（来历：D44、D45，用户 2026-12-22 定的；默认 30 天、每天一次是方案替用户选的，改得回来）。
const (
	MaxPerPerson = 20 // 同时盯着的；停了的不算
	MaxDays      = 90
	DefaultDays  = 30
	MinEvery     = time.Hour
	MaxEvery     = 24 * time.Hour
	DefaultEvery = 24 * time.Hour
	// MaxFailures：连着这么多次读不到就停
	MaxFailures = 3
)

// MaxWhatRunes：盯什么最多写几个字。定值
const MaxWhatRunes = 200

// 从哪建的。
const (
	SourceChat = "chat"
	SourceApp  = "app"
)

// 错误（App 的接口按它们给状态）。
var (
	ErrNotFound = errors.New("没有这一件盯着的")
	ErrInvalid  = errors.New("盯着的不合规")
	ErrFull     = fmt.Errorf("已经盯着 %d 件了，再多盯不过来：先停掉、删掉一些", MaxPerPerson)
	// ErrBusy：这会儿看不了，不是这一件的问题（模型、天气服务、这边的网络用不了），过一会儿再来
	ErrBusy = errors.New("这会儿看不了，过一会儿再试")
	// ErrOverBudget：今天盯着的钱（或者这个月的）用完了
	ErrOverBudget = errors.New("今天盯着的钱用完了，明天才能再看")
)

// Problem 是没看成的原因：webpage 的几种，和下面的。
type Problem string

const (
	ProblemLost    Problem = "lost"    // 页面打得开，上面找不到要盯的了
	ProblemUnclear Problem = "unclear" // 看了，交回的依据在页面上对不上
	ProblemModel   Problem = "model"   // 模型这会儿用不了
	ProblemWeather Problem = "weather" // 天气没查到
	ProblemNoHome  Problem = "no_home" // 没设家在哪
	ProblemBudget  Problem = "budget"  // 今天盯着的钱用完了
)

// Problems 是全部的原因（给每种语言写字、测试对照用）。
var Problems = []Problem{Problem(webpage.ProblemAddress), Problem(webpage.ProblemPrivate), Problem(webpage.ProblemUnreachable), Problem(webpage.ProblemOffline),
	Problem(webpage.ProblemGone), Problem(webpage.ProblemRefused), Problem(webpage.ProblemNotText), Problem(webpage.ProblemTooLarge), Problem(webpage.ProblemEmpty),
	ProblemLost, ProblemUnclear, ProblemModel, ProblemWeather, ProblemNoHome, ProblemBudget}

// passing 是过一会儿多半就好、不怪这一件的几种：不算「连着几次读不到」。
func (p Problem) passing() bool {
	switch p {
	case ProblemModel, ProblemWeather, ProblemBudget, Problem(webpage.ProblemOffline):
		return true
	}
	return false
}

// UnwatchableError 是当场看了一次、盯不了（errors.As 判断）。
type UnwatchableError struct {
	Problem Problem
	Err     error
}

func (e *UnwatchableError) Error() string {
	return "盯不了（" + string(e.Problem) + "）: " + e.Err.Error()
}
func (e *UnwatchableError) Unwrap() error { return e.Err }

// Target 是盯的是哪里：和 Kind 对应的那一项有值。
type Target struct {
	URL     string         `json:"url,omitempty"`
	Weather *WeatherTarget `json:"weather,omitempty"`
}

// same 判断盯的是不是同一处、同样的条件。
func (t Target) same(other Target) bool {
	if t.URL != other.URL || (t.Weather == nil) != (other.Weather == nil) {
		return false
	}
	return t.Weather == nil || t.Weather.same(*other.Weather)
}

// Watch 是盯着的一件。
type Watch struct {
	ID     int64
	Person string
	Kind   Kind
	What   string // 盯什么、什么样的变化要告诉他：主人的话
	Target Target
	Every  time.Duration
	Until  time.Time // 盯到什么时候（UTC）
	// TellNow：有变化马上说出来，每次都说；false = 照这一类走的路，一天最多一次
	TellNow bool
	Paused  bool // 主人停的
	Source  string
	// Language 是建的时候的语言：主动告诉他时按它写
	Language string
	// FromOutside：What 是模型看得到别人写的内容时写下的
	FromOutside          bool
	CreatedAt, UpdatedAt time.Time
	Progress             Progress
}

// Stopped 是自己停下来的原因；空 = 没停。
type Stopped string

const (
	StoppedExpired    Stopped = "expired"    // 盯到期了
	StoppedUnreadable Stopped = "unreadable" // 连着 MaxFailures 次读不到
)

// Progress 是看到哪了：只有调度和当场看的那一次写它。
type Progress struct {
	Stopped    Stopped
	StoppedAt  time.Time
	StopUnsaid bool      // 停了，还没告诉他
	HeldUntil  time.Time // 今天的钱用完了：到这时接着看
	NextCheck  time.Time // 下一次什么时候看；停了的是零值
	Failures   int       // 连着几次读不到
	Problem    Problem   // 最近一次没看成的原因；最近一次看成了的为空
	Memo       string    // 下次拿来比的（各种类自己的写法，JSON）；空 = 还没看成过、换了要盯的
	Value      string    // 最近一次看到的（天气是 JSON，见 weatherReading）；空 = 还没看到过
	ValueAt    time.Time
	Baseline   string    // 上次告诉他时的值；没告诉过的是第一次看到的
	ToldAt     time.Time // 上次告诉他有变化是什么时候
	Unsaid     int64     // 还没告诉他的变化是哪一次看到的（Check.ID）；0 = 没有
	// Changed 是最近一次有变化的那次；nil = 没变过
	Changed *Check
}

// State 是现在怎样。
type State string

const (
	StateWatching   State = "watching"
	StatePaused     State = "paused"
	StateExpired    State = "expired"
	StateUnreadable State = "unreadable"
	StateBudgetUsed State = "budget_used"
)

// States 是全部几种。
var States = []State{StateWatching, StatePaused, StateExpired, StateUnreadable, StateBudgetUsed}

// StateAt 是 now 那时怎样。整个程序只有这里判断。
func (w Watch) StateAt(now time.Time) State {
	switch {
	case w.Paused:
		return StatePaused
	case w.Progress.Stopped != "":
		return State(w.Progress.Stopped)
	case w.Progress.HeldUntil.After(now):
		return StateBudgetUsed
	}
	return StateWatching
}

// Active 判断还在不在盯（钱用完了、等第二天的也算）。
func (w Watch) Active() bool { return !w.Paused && w.Progress.Stopped == "" }

// Change 是看到了哪种变化。
type Change string

const (
	ChangeNone    Change = ""
	ChangeValue   Change = "value"   // 值变了：从 Check.Previous 到 Check.Value
	ChangeEntries Change = "entries" // 多了新的：Check.Value 是最新的一条
	ChangeMet     Change = "met"     // 天气：符合了
	ChangeUnmet   Change = "unmet"   // 天气：又不符合了
)

// Check 是看了一次。
type Check struct {
	ID       int64
	At       time.Time
	Value    string // 写法同 Progress.Value；没看成的为空
	Previous string // 变之前的
	Change   Change
	Wanted   bool    // 是他要的那种变化（要告诉他的）
	Note     string  // 模型写的一句
	Evidence string  // 页面上的那一行原文
	URL      string  // 在哪个网页上看到的（跳转以后）
	Problem  Problem // 没看成的原因
}

// Input 是新建一件。
type Input struct {
	What        string
	Target      Target
	Every       time.Duration // 零值 = DefaultEvery
	Days        int           // 盯多少天；0 = DefaultDays，天气是盯到那几天过完
	TellNow     bool
	Source      string
	Language    string
	FromOutside bool
}

// Patch 是只改其中几项：nil = 不动。
type Patch struct {
	What        *string
	Target      *Target // 种类不能换
	Every       *time.Duration
	Days        *int // 从今天起再盯多少天
	TellNow     *bool
	Paused      *bool // false = 重开（到期的、读不到停了的也是）
	FromOutside bool  // 这次给的 What 可能来自别人写的内容
	ByOwner     bool  // 主人自己在 App 里打的字
}

// Empty 判断是不是什么都没要改。
func (p Patch) Empty() bool {
	return p.What == nil && p.Target == nil && p.Every == nil && p.Days == nil && p.TellNow == nil && p.Paused == nil
}

func invalid(rule string, values map[string]string, message string, pointer ...string) error {
	return fieldissue.InBody(ErrInvalid, rule, values, message, pointer...)
}

// kindOf 是盯的是哪一种：正好写了一项。
func (t Target) kind() (Kind, error) {
	switch {
	case t.URL != "" && t.Weather != nil:
		return "", invalid("exclusive", map[string]string{"other": "page"}, "网页和天气只能写一样", "weather")
	case t.Weather != nil:
		return KindWeather, nil
	case t.URL != "":
		return KindPage, nil
	}
	return "", invalid("required", nil, "要写明盯哪个网页，或者盯什么天气", "page")
}

// normalize 核对主人写的几项，改成存的写法。today 是家里今天（日期写法），天气的那几天不能都过去了。
func (w *Watch) normalize(today string) error {
	w.What = strings.Join(strings.Fields(w.What), " ")
	if w.What == "" {
		return invalid("required", nil, "要写明盯什么", "what")
	}
	if utf8.RuneCountInString(w.What) > MaxWhatRunes {
		return invalid("maxLength", map[string]string{"limit": strconv.Itoa(MaxWhatRunes)}, fmt.Sprintf("盯什么最多写 %d 个字", MaxWhatRunes), "what")
	}
	kind, err := w.Target.kind()
	if err != nil {
		return err
	}
	if w.Kind != "" && w.Kind != kind {
		return invalid("watch_kind", nil, "盯的种类不能换：另建一件", string(kind))
	}
	w.Kind = kind
	if kind == KindPage {
		address, err := webpage.CheckAddress(w.Target.URL)
		if err != nil {
			return invalid("web_url", nil, "要是 http 或 https 的网址", "page", "url")
		}
		w.Target.URL = address
	} else if err := w.Target.Weather.check(today); err != nil {
		return err
	}
	if w.Every < MinEvery || w.Every > MaxEvery {
		return invalid("maximum", map[string]string{"limit": strconv.Itoa(int(MaxEvery / time.Hour))}, "最密一小时看一次，最少一天看一次", "every_hours")
	}
	return nil
}

// checkDays 核对盯多少天。
func checkDays(days int) error {
	if days < 1 || days > MaxDays {
		return invalid("maximum", map[string]string{"limit": strconv.Itoa(MaxDays)}, fmt.Sprintf("最多盯 %d 天", MaxDays), "days")
	}
	return nil
}

// dayText 是一天的写法（YYYY-MM-DD），在 t 自己的时区。
func dayText(t time.Time) string { return t.Format(time.DateOnly) }

// weatherPlace 是盯的天气在哪；家里的是 nil。
func (w Watch) weatherPlace() *weather.Place {
	if w.Target.Weather == nil {
		return nil
	}
	return w.Target.Weather.Place
}
