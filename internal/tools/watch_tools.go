package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/watches"
	"github.com/bukahou/haro/internal/weather"
)

// WatchDesk 是盯着的工具要用的（watches.Service 实现）。
type WatchDesk interface {
	Create(ctx context.Context, person string, input watches.Input) (watches.Watch, error)
	List(ctx context.Context, person string) ([]watches.Watch, error)
	Get(ctx context.Context, person string, id int64) (watches.Watch, error)
	Checks(ctx context.Context, person string, id, before int64, changedOnly bool, limit int) ([]watches.Check, error)
	Preview(ctx context.Context, person string, id int64, patch watches.Patch) (before, after watches.Watch, err error)
	Edit(ctx context.Context, person string, id int64, patch watches.Patch) (watches.Watch, error)
	Delete(ctx context.Context, person string, id int64) (watches.Watch, error)
	Words() watches.Words
	Now() time.Time
}

// 盯着的工具名（只在这里定义一处）。
const (
	WatchForTool    = "watch_for"
	ListWatchesTool = "list_watches"
	ChangeWatchTool = "change_watch"
)

// 对一件盯着的做什么。
const (
	watchActionChange = "change"
	watchActionStop   = "stop"
	watchActionResume = "resume"
	watchActionDelete = "delete"
)

// listedWatchChanges：问一件时给它最近几次有变化的。定值
const listedWatchChanges = 10

// WatchTools 是盯着的三个工具：建（当场看一次，看不了的不建）、查、改（停、重开、删也是它）。places 按地名找坐标，nil = 没开天气：盯不了天气。
func WatchTools(service WatchDesk, places PlaceFinder, geocodingLanguage string, location *time.Location, logger *slog.Logger) Builtin {
	desk := watchDesk{WatchDesk: service, places: places, language: geocodingLanguage, location: location, logger: logger.With("tool", "watches")}
	return func(server *mcp.Server) {
		AddTool(server, takesUpTo(watches.LookTimeout+10*time.Second, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: WatchForTool, Annotations: Changes,
			Description: fmt.Sprintf("替主人盯着一样会变的东西，变了就告诉他（「这个降价了告诉我」「周末要是不下雨告诉我」「哪天低于 0 度提醒我」）。能盯两样：一个网页（url，page 上的一个值，"+
				"或者有没有多出新的），天气（weather）。现在就想知道的直接查；到点说一句话用 %s。网址只能是主人给的，或者搜索结果里的：没有就先搜到那一页，或者问他要。"+
				"要登录才看得到的、邮箱、没有具体网页的话题盯不了，照实说。没说多久就不填（盯 %d 天、每天看一次），最多同时盯 %d 件。"+
				"建的时候会当场看一次：盯上了的，把看到的值（value）念给他听，让他知道盯对了，再说多久看一次、盯到哪天；盯不了的什么都没建，照原因告诉他。",
				SetReminderTool, watches.DefaultDays, watches.MaxPerPerson)})),
			func(ctx context.Context, in watchForInput) (watchOutput, error) {
				input, note, err := desk.input(ctx, in)
				if err != nil {
					return watchOutput{}, err
				}
				created, err := desk.Create(ctx, brain.SpeakerFrom(ctx), input)
				desk.logger.Info("盯一件", "id", created.ID, "page", input.Target.URL != "", "err", brain.LogError(ctx, err))
				if err != nil {
					return watchOutput{}, desk.failure(ctx, err)
				}
				return watchOutput{Watch: desk.view(ctx, created), Note: note}, nil
			})
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ListWatchesTool, Annotations: ReadOnly,
			Description: "看主人让你盯着什么、现在怎样。他问「那个机票怎么样了」「你在帮我盯什么」，或者要改、停、删某一件而不知道编号时用。" +
				"填 id 只看那一件，连同最近几次变化；照 value、change 答，不用再去读网页。"}),
			func(ctx context.Context, in listWatchesInput) (listWatchesOutput, error) { return desk.list(ctx, in) })
		AddChangeOrRemovalTool(server, takesUpTo(watches.LookTimeout+10*time.Second, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: ChangeWatchTool,
			Description: "改、停、重开、删盯着的一件。主人说不用盯了、别看了、不想盯了，都用 stop（不用确认，随时能重开，放着满 90 天自己清掉）；他明说删掉这一件才用 delete（能找回）；" +
				"到期了、读不到停了的，要接着盯用 resume。" +
				"改盯什么、换网页、换天气条件的会当场再看一次，看不了的不改。"})),
			changeWatchInput.askRule,
			desk.describe, desk.change)
	}
}

// watchDesk 是工具背后的事。
type watchDesk struct {
	WatchDesk
	places   PlaceFinder
	language string // 地名库用什么语言
	location *time.Location
	logger   *slog.Logger
}

type watchForInput struct {
	What       string           `json:"what" jsonschema:"盯什么、什么样的变化要告诉他，用主人的话写成一句短的（「耳机的价格低于一万」「有没有新的招聘」「周末不下雨」）：以后告诉他的时候也用它"`
	URL        string           `json:"url,omitempty" jsonschema:"盯网页：那一页的网址"`
	Weather    *weatherForInput `json:"weather,omitempty" jsonschema:"盯天气：哪几天、什么条件"`
	EveryHours int              `json:"every_hours,omitempty" jsonschema:"几小时看一次，1–24；主人说了才填（「盯紧点」可以填 1）"`
	Days       int              `json:"days,omitempty" jsonschema:"盯多少天，1–90；主人说了才填。天气不用填，盯到那几天过完"`
	TellNow    bool             `json:"tell_now,omitempty" jsonschema:"主人说有变化马上告诉他时填 true：终端直接说出来，每次变都说。没这么要求的不填：终端响一声，同一件一天最多一次"`
}

type weatherForInput struct {
	Place       string             `json:"place,omitempty" jsonschema:"地名；主人没说就是家里，不填"`
	CountryCode string             `json:"country_code,omitempty" jsonschema:"地点所在国家的两位代码（ISO 3166-1，例如 JP）：知道时填"`
	From        string             `json:"from,omitempty" jsonschema:"从哪天起，YYYY-MM-DD；不填 = 今天"`
	To          string             `json:"to,omitempty" jsonschema:"到哪天为止（含），YYYY-MM-DD：「周末」是星期六到星期日；没说到什么时候的不填 = 一个月"`
	EveryDay    bool               `json:"every_day,omitempty" jsonschema:"true = 那几天每一天都要符合才告诉他（「周末不下雨」）；不填 = 有哪一天符合就告诉他（「哪天低于 0 度」）"`
	Conditions  []conditionToWatch `json:"conditions" jsonschema:"同一天都要满足的条件。「不下雨」写降水概率不超过 30"`
}

type conditionToWatch struct {
	Metric  string  `json:"metric" jsonschema:"rain_chance 降水概率（%）、rain_mm 一天的雨量（毫米）、high 最高温、low 最低温（摄氏度）"`
	Compare string  `json:"compare" jsonschema:"below 低于、at_most 不超过、at_least 不低于、above 高于"`
	Number  float64 `json:"number"`
}

// target 是盯哪里：网页的核对过主人给过、搜到过；天气的找好了地点。note 是要告诉模型的一句（同名的地方不止一个）。
func (d watchDesk) target(ctx context.Context, url string, asked *weatherForInput) (target watches.Target, note string, err error) {
	if url != "" {
		address, allowed := seenIn(ctx, nil).openable(url)
		if !allowed {
			return target, "", brain.InvalidArguments(errors.New("搜索结果里没有、主人也没写过这个网址，不去盯：先搜到那一页，或者问主人要网址"))
		}
		target.URL = address
	}
	if asked == nil {
		return target, "", nil
	}
	if d.places == nil {
		return target, "", brain.NoRetry(errors.New("这个服务端没开天气，盯不了天气"))
	}
	today := d.Now().In(d.location)
	wanted := watches.WeatherTarget{From: cmp.Or(asked.From, today.Format(time.DateOnly)), To: cmp.Or(asked.To, today.AddDate(0, 0, watches.DefaultDays).Format(time.DateOnly)), All: asked.EveryDay}
	for _, condition := range asked.Conditions {
		wanted.Conditions = append(wanted.Conditions, watches.Condition{Metric: watches.Metric(condition.Metric), Compare: watches.Compare(condition.Compare), Number: condition.Number})
	}
	if name := strings.TrimSpace(asked.Place); name != "" {
		found, err := d.places.FindPlaces(ctx, weather.PlaceQuery{Name: name, Language: d.language, CountryCode: asked.CountryCode}, placeCandidates)
		if err != nil {
			return target, "", err
		}
		if len(found) == 0 {
			return target, "", brain.InvalidArguments(errors.New("地名库里没找到这个地名：换成正式全称、罗马字再试，或者问主人具体是哪里"))
		}
		if len(found) > 1 {
			note = "同名的地方不止一个，盯的是 " + placeText(found[0]) + "：主人说的可能是别处时，跟他核对一下。"
		}
		wanted.Place = &found[0]
	}
	target.Weather = &wanted
	return target, note, nil
}

func placeText(place weather.Place) string {
	parts := []string{place.Name}
	for _, part := range []string{place.Region, place.Country} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "，")
}

func (d watchDesk) input(ctx context.Context, in watchForInput) (watches.Input, string, error) {
	target, note, err := d.target(ctx, in.URL, in.Weather)
	return watches.Input{What: in.What, Target: target, Every: time.Duration(in.EveryHours) * time.Hour, Days: in.Days, TellNow: in.TellNow, Source: watches.SourceChat,
		Language: brain.LanguageFrom(ctx), FromOutside: brain.SeesOutsideContent(ctx)}, note, err
}

// watchJSON 是交给模型的一件盯着的。
type watchJSON struct {
	ID        int64  `json:"id"`
	What      string `json:"what"`
	Where     string `json:"where"`                // 哪个网页，或者哪里、哪几天的什么天气
	State     string `json:"state,omitempty"`      // watching 在盯、paused 主人停的、expired 到期了、unreadable 读不到停了、budget_used 今天的钱用完了，明天接着看
	Problem   string `json:"problem,omitempty"`    // 最近一次没看成的原因
	Value     string `json:"value,omitempty"`      // 最近一次看到的
	ValueAt   string `json:"value_at,omitempty"`   // 什么时候看到的
	Change    string `json:"change,omitempty"`     // 最近一次变化
	ChangedAt string `json:"changed_at,omitempty"` // 什么时候看到变的
	Every     int    `json:"every_hours"`
	Until     string `json:"until"`
	TellNow   bool   `json:"tell_now,omitempty"`
}

// view 是交给模型的一件；带着网页上的字的、盯什么是照别处写的，这一轮就算看过。
func (d watchDesk) view(ctx context.Context, w watches.Watch) watchJSON {
	noteFromOutside(ctx, w.FromOutside || w.Kind == watches.KindPage && w.Progress.Value != "")
	language, words, progress := brain.LanguageFrom(ctx), d.Words(), w.Progress
	view := watchSnapshot(w, d.location)
	view.Where, view.State, view.Problem = words.Target(language, w), string(w.StateAt(d.Now())), words.Reason(language, progress.Problem)
	if progress.Value != "" {
		view.Value, view.ValueAt = words.Value(language, w, progress.Value), progress.ValueAt.In(d.location).Format(time.RFC3339)
	}
	if changed := progress.Changed; changed != nil {
		view.Change, view.ChangedAt = words.ChangeLabel(language, w, *changed), changed.At.In(d.location).Format(time.RFC3339)
	}
	return view
}

// watchSnapshot 是一件盯着的那时的样子（改动记录里的）：只有主人定的几项。
func watchSnapshot(w watches.Watch, location *time.Location) watchJSON {
	view := watchJSON{ID: w.ID, What: w.What, Where: w.Target.URL, Every: int(w.Every / time.Hour), Until: w.Until.In(location).Format(time.RFC3339), TellNow: w.TellNow}
	if w.Paused {
		view.State = string(watches.StatePaused)
	}
	return view
}

type watchOutput struct {
	Watch watchJSON `json:"watch"`
	Note  string    `json:"note,omitempty"`
}

type listWatchesInput struct {
	ID int64 `json:"id,omitempty" jsonschema:"只看这一件"`
}

type watchChangeJSON struct {
	At       string `json:"at"`
	Change   string `json:"change"`
	Note     string `json:"note,omitempty"`
	Evidence string `json:"evidence,omitempty"` // 页面上的那一行
}

type listWatchesOutput struct {
	Watches []watchJSON       `json:"watches"`
	Changes []watchChangeJSON `json:"changes,omitempty"` // 填了 id 时：最近几次变化，新的在前
}

func (d watchDesk) list(ctx context.Context, in listWatchesInput) (listWatchesOutput, error) {
	out, person := listWatchesOutput{Watches: []watchJSON{}}, brain.SpeakerFrom(ctx)
	if in.ID == 0 {
		list, err := d.List(ctx, person)
		for _, w := range list {
			out.Watches = append(out.Watches, d.view(ctx, w))
		}
		return out, err
	}
	w, err := d.Get(ctx, person, in.ID)
	if err != nil {
		return out, d.failure(ctx, err)
	}
	out.Watches = append(out.Watches, d.view(ctx, w))
	checks, err := d.Checks(ctx, person, in.ID, 0, true, listedWatchChanges)
	for _, check := range checks {
		noteFromOutside(ctx, w.Kind == watches.KindPage)
		out.Changes = append(out.Changes, watchChangeJSON{At: check.At.In(d.location).Format(time.RFC3339), Change: d.Words().ChangeLabel(brain.LanguageFrom(ctx), w, check),
			Note: check.Note, Evidence: check.Evidence})
	}
	return out, err
}

type changeWatchInput struct {
	ID         int64            `json:"id" jsonschema:"哪一件的编号"`
	Action     string           `json:"action,omitempty" jsonschema:"stop 停下（不用盯了）、resume 重开、delete 删掉（主人明说删掉才用）；不填 = 改下面填了的几项"`
	What       string           `json:"what,omitempty" jsonschema:"换成盯什么（写法同建的时候）"`
	URL        string           `json:"url,omitempty" jsonschema:"换一个网页"`
	Weather    *weatherForInput `json:"weather,omitempty" jsonschema:"换天气的条件：整个重写"`
	EveryHours int              `json:"every_hours,omitempty" jsonschema:"几小时看一次，1–24"`
	Days       int              `json:"days,omitempty" jsonschema:"从今天起再盯多少天，1–90"`
	TellNow    *bool            `json:"tell_now,omitempty" jsonschema:"true = 有变化马上说出来；false = 终端响一声，一天最多一次"`
}

// askRule：删、改照平常的规矩；只是停下的（没有顺带改别的）不问 —— 盯着的内容都是别人写的，每次停都会问到。停了在 App 里看得到，随时能重开。
func (in changeWatchInput) askRule() askRule {
	switch {
	case in.Action == watchActionDelete:
		return askAsRemoval
	case reflect.DeepEqual(in, changeWatchInput{ID: in.ID, Action: watchActionStop}):
		return askNever
	}
	return askAsChange
}

// patch 把参数换成要改的几项；什么都没填的退回。
func (d watchDesk) patch(ctx context.Context, in changeWatchInput) (watches.Patch, string, error) {
	patch := watches.Patch{TellNow: in.TellNow, FromOutside: brain.SeesOutsideContent(ctx)}
	switch in.Action {
	case "", watchActionChange:
	case watchActionStop:
		patch.Paused = new(true)
	case watchActionResume:
		patch.Paused = new(false)
	default:
		return patch, "", brain.InvalidArguments(errors.New("action 只能是 stop、resume、delete，改别的不填"))
	}
	if in.What != "" {
		patch.What = &in.What
	}
	if in.EveryHours != 0 {
		patch.Every = new(time.Duration(in.EveryHours) * time.Hour)
	}
	if in.Days != 0 {
		patch.Days = &in.Days
	}
	target, note, err := d.target(ctx, in.URL, in.Weather)
	if err != nil {
		return patch, "", err
	}
	if target != (watches.Target{}) {
		patch.Target = &target
	}
	if patch.Empty() {
		return patch, "", brain.InvalidArguments(errors.New("要改什么没有填"))
	}
	return patch, note, nil
}

// describe 是要动的那一件，改的写明哪几项改成什么。
func (d watchDesk) describe(ctx context.Context, in changeWatchInput) ([]brain.ActionItem, error) {
	person := brain.SpeakerFrom(ctx)
	if in.Action == watchActionDelete {
		w, err := d.Get(ctx, person, in.ID)
		if err != nil {
			return nil, d.failure(ctx, err)
		}
		return []brain.ActionItem{changeview.WatchItem(w)}, nil
	}
	patch, _, err := d.patch(ctx, in)
	if err != nil {
		return nil, err
	}
	before, after, err := d.Preview(ctx, person, in.ID, patch)
	if err != nil {
		return nil, d.failure(ctx, err)
	}
	return append([]brain.ActionItem{changeview.WatchItem(before)}, changeview.WatchFields(before, after)...), nil
}

type changeWatchOutput struct {
	Watch   watchJSON `json:"watch"`
	Deleted bool      `json:"deleted,omitempty"`
	Note    string    `json:"note,omitempty"`
}

func (d watchDesk) change(ctx context.Context, in changeWatchInput) (changeWatchOutput, error) {
	person := brain.SpeakerFrom(ctx)
	if in.Action == watchActionDelete {
		w, err := d.Delete(ctx, person, in.ID)
		d.logger.Info("删盯着的", "id", in.ID, "err", err)
		if err != nil {
			return changeWatchOutput{}, d.failure(ctx, err)
		}
		noteFromOutside(ctx, w.FromOutside)
		return changeWatchOutput{Watch: watchSnapshot(w, d.location), Deleted: true}, nil
	}
	patch, note, err := d.patch(ctx, in)
	if err != nil {
		return changeWatchOutput{}, err
	}
	w, err := d.Edit(ctx, person, in.ID, patch)
	d.logger.Info("改盯着的", "id", in.ID, "action", in.Action, "err", brain.LogError(ctx, err))
	if err != nil {
		return changeWatchOutput{}, d.failure(ctx, err)
	}
	return changeWatchOutput{Watch: d.view(ctx, w), Note: note}, nil
}

// failure 把盯着的错误换成交给模型的：盯不了的写明原因、说清什么都没建，不用再试；参数不对的叫它改正再调。
func (d watchDesk) failure(ctx context.Context, err error) error {
	var refused *watches.UnwatchableError
	switch {
	case errors.As(err, &refused):
		return brain.NoRetry(fmt.Errorf("盯不了，什么都没改：%s。照实告诉主人，可以问他有没有别的网页", d.Words().Reason(brain.LanguageFrom(ctx), refused.Problem)))
	case errors.Is(err, watches.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这个编号的：先用 " + ListWatchesTool + " 找到 id"))
	case errors.Is(err, watches.ErrInvalid):
		return brain.InvalidArguments(err)
	case errors.Is(err, watches.ErrFull):
		return brain.NoRetry(watches.ErrFull)
	case errors.Is(err, watches.ErrOverBudget):
		return brain.NoRetry(watches.ErrOverBudget)
	case errors.Is(err, watches.ErrBusy):
		return watches.ErrBusy
	}
	return err
}
