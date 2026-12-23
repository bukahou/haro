package appserver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/watches"
	"github.com/bukahou/haro/internal/weather"
	"github.com/bukahou/haro/internal/webaddress"
)

// 盯着的：看到了什么、从什么变成什么、为什么停了，都在这里写好，App 直接显示。

// Watches 是盯着的（watches.Service 实现）。
type Watches interface {
	Create(ctx context.Context, person string, input watches.Input) (watches.Watch, error)
	List(ctx context.Context, person string) ([]watches.Watch, error)
	Get(ctx context.Context, person string, id int64) (watches.Watch, error)
	Checks(ctx context.Context, person string, id, before int64, changedOnly bool, limit int) ([]watches.Check, error)
	Edit(ctx context.Context, person string, id int64, patch watches.Patch) (watches.Watch, error)
	Delete(ctx context.Context, person string, id int64) (watches.Watch, error)
	Words() watches.Words
	Now() time.Time
}

// 新建、改的时候给选的几项。定值：最密一小时、最少一天一次（D45），最多 90 天（D44）
var (
	watchEveryChoices = []int{1, 3, 6, 12, 24}
	watchDayChoices   = []int{7, 14, 30, 60, watches.MaxDays}
)

// watchWriter 把盯着的写成给 App 的样子。
type watchWriter struct {
	server   *Server
	language string
	words    watches.Words
	now      time.Time
	route    outreach.Route // 盯着的有变化走哪条路
}

func (s *Server) watchWriter(ctx context.Context, account accounts.Account) watchWriter {
	writer := watchWriter{server: s, language: s.languageOf(ctx), words: s.opts.Watches.Words(), now: s.opts.Watches.Now(), route: outreach.RouteChime}
	if s.opts.OutreachSettings != nil {
		for _, kind := range s.opts.OutreachSettings.ViewOf(account.ID).Kinds {
			if kind.Kind == outreach.KindWatch {
				writer.route = kind.Route
			}
		}
	}
	return writer
}

func (w watchWriter) say(key string, values map[string]string) string {
	return w.server.texts.say(w.language, "watch."+key, values)
}

func (w watchWriter) every(hours int) string {
	return w.server.opts.Phrases.ValueText(w.language, brain.ItemValue{EveryHours: hours})
}

func (w watchWriter) watch(watch watches.Watch) appapi.Watch {
	state, progress := watch.StateAt(w.now), watch.Progress
	hours := int(watch.Every / time.Hour)
	until := watch.Until
	if watch.Kind == watches.KindWeather { // 盯到那天零点的，说的是前一天
		until = until.Add(-time.Second)
	}
	tell := "tell." + string(w.route)
	if watch.TellNow {
		tell = "tell.now"
	}
	out := appapi.Watch{WatchId: watch.ID, Kind: string(watch.Kind), What: watch.What, TargetLabel: w.words.Target(w.language, watch), State: string(state),
		StateLabel: w.say("state."+string(state), nil), StateNote: optional(w.note(state, progress)), Value: optional(w.words.Value(w.language, watch, progress.Value)),
		EveryHours: hours, EveryLabel: w.every(hours), Until: watch.Until, UntilLabel: w.say("until", map[string]string{"date": w.day(until)}), TellNow: watch.TellNow,
		TellLabel: w.say(tell, nil), NextCheckAt: timeOrNil(progress.NextCheck), CanPause: watch.Active(), CanResume: !watch.Active(), CreatedAt: watch.CreatedAt, UpdatedAt: watch.UpdatedAt}
	if progress.Value != "" {
		out.ValueAt = timeOrNil(progress.ValueAt)
	}
	if watch.Active() { // 停了的，原因写在 state_note 里
		out.LastProblem = optional(w.words.Reason(w.language, progress.Problem))
	}
	if changed := progress.Changed; changed != nil {
		out.ChangeLabel, out.ChangedAt = optional(w.words.ChangeLabel(w.language, watch, *changed)), timeOrNil(changed.At)
	}
	if watch.Kind == watches.KindPage {
		site := webaddress.Site(watch.Target.URL)
		out.Url, out.Site, out.TargetLabel = &watch.Target.URL, &site, site
	} else if target := watch.Target.Weather; target != nil {
		out.Weather = weatherOf(*target)
	}
	return out
}

// day 是家里的时区里的那一天。
func (w watchWriter) day(at time.Time) string {
	local := at.Local()
	date := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	return w.server.opts.Phrases.TimeText(w.language, date, date.AddDate(0, 0, 1), true)
}

// note 是为什么停了、什么时候接着看；正常盯着的为空。
func (w watchWriter) note(state watches.State, progress watches.Progress) string {
	if state == watches.StateWatching {
		return ""
	}
	return w.say("note."+string(state), map[string]string{"count": strconv.Itoa(watches.MaxFailures), "why": w.words.Reason(w.language, progress.Problem)})
}

func weatherOf(target watches.WeatherTarget) *appapi.WatchWeather {
	out := &appapi.WatchWeather{Match: watchAnyDay, Conditions: []appapi.WatchWeatherCondition{}}
	if target.All {
		out.Match = watchEveryDay
	}
	if target.Place != nil {
		out.Place = &target.Place.Name
	}
	from, _ := time.Parse(time.DateOnly, target.From) // 存之前核对过
	to, _ := time.Parse(time.DateOnly, target.To)
	out.From, out.To = openapi_types.Date{Time: from}, openapi_types.Date{Time: to}
	for _, condition := range target.Conditions {
		out.Conditions = append(out.Conditions, appapi.WatchWeatherCondition{Metric: string(condition.Metric), Compare: string(condition.Compare), Number: condition.Number})
	}
	return out
}

// 契约的 WatchWeather.match。
const (
	watchAnyDay   = "any"
	watchEveryDay = "all"
)

func (w watchWriter) check(watch watches.Watch, check watches.Check) appapi.WatchCheck {
	return appapi.WatchCheck{CheckId: check.ID, At: check.At, Value: optional(w.words.Value(w.language, watch, check.Value)), Changed: check.Change != watches.ChangeNone,
		ChangeLabel: optional(w.words.ChangeLabel(w.language, watch, check)), Note: optional(check.Note), Evidence: optional(check.Evidence), Url: optional(check.URL),
		Problem: optional(w.words.Reason(w.language, check.Problem))}
}

// watchOwner 是这次请求的账号；没开盯着的时回 501。
func (s *Server) watchOwner(ctx context.Context) (accounts.Account, *problemReply) {
	account, denied := s.me(ctx)
	if denied != nil {
		return account, denied
	}
	if s.opts.Watches == nil {
		reply := s.notImplemented(ctx)
		return account, &reply
	}
	return account, nil
}

// watchTarget 是请求里盯的是哪里；都没写的是零值。认不出的地名返回那一项不对。
func (s *Server) watchTarget(ctx context.Context, page *appapi.WatchPageInput, asked *appapi.WatchWeather) (watches.Target, *problemReply) {
	var target watches.Target
	if page != nil {
		target.URL = page.Url
	}
	if asked == nil {
		return target, nil
	}
	refuse := func(reply problemReply) (watches.Target, *problemReply) { return watches.Target{}, &reply }
	if s.opts.Places == nil {
		return refuse(s.conflict(ctx, s.texts.say(s.languageOf(ctx), "watch.weather_closed", nil)))
	}
	if asked.Match != watchAnyDay && asked.Match != watchEveryDay {
		return refuse(s.invalid(ctx, fieldIssue{pointer: []string{"weather", "match"}, rule: "enum", values: map[string]string{"allowed": watchAnyDay + ", " + watchEveryDay}}))
	}
	wanted := watches.WeatherTarget{From: asked.From.Format(time.DateOnly), To: asked.To.Format(time.DateOnly), All: asked.Match == watchEveryDay}
	for _, condition := range asked.Conditions {
		wanted.Conditions = append(wanted.Conditions, watches.Condition{Metric: watches.Metric(condition.Metric), Compare: watches.Compare(condition.Compare), Number: condition.Number})
	}
	if name := deref(asked.Place); name != "" {
		found, err := s.opts.Places.FindPlaces(ctx, weather.PlaceQuery{Name: name, Language: s.languageOf(ctx)}, 1)
		if err != nil {
			return refuse(s.internalError(ctx, "找盯哪里的天气", err))
		}
		if len(found) == 0 {
			return refuse(s.invalid(ctx, fieldIssue{pointer: []string{"weather", "place"}, rule: "unknown_place"}))
		}
		wanted.Place = &found[0]
	}
	target.Weather = &wanted
	return target, nil
}

// notFoundOnPage 是网页打得开、问题出在要盯的东西上的几种：标在「盯什么」那一项上，别的标在网址上。
var notFoundOnPage = []watches.Problem{watches.ProblemLost, watches.ProblemUnclear}

// watchProblem 是盯着的错误对应的回答（按错误的类型分）；认不出的是 500。
func (s *Server) watchProblem(ctx context.Context, what string, err error) problemReply {
	language := s.languageOf(ctx)
	var refused *watches.UnwatchableError
	switch {
	case errors.As(err, &refused) && !errors.Is(err, watches.ErrBusy) && !errors.Is(err, watches.ErrOverBudget):
		pointer := []string{"page", "url"}
		if slices.Contains(notFoundOnPage, refused.Problem) {
			pointer = []string{"what"}
		} else if refused.Problem == watches.ProblemNoHome {
			pointer = []string{"weather", "place"}
		}
		return s.invalid(ctx, fieldIssue{pointer: pointer, rule: "watch_refused", values: map[string]string{"why": s.opts.Watches.Words().Reason(language, refused.Problem)}})
	case errors.Is(err, watches.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
	case errors.Is(err, watches.ErrInvalid):
		if issue, ok := businessIssue(err); ok {
			return s.invalid(ctx, issue)
		}
	}
	for _, conflict := range []struct {
		err  error
		text string
	}{{watches.ErrFull, "watch.full"}, {watches.ErrOverBudget, "watch.over_budget"}, {watches.ErrBusy, "watch.busy"}} {
		if errors.Is(err, conflict.err) {
			return s.conflict(ctx, s.texts.say(language, conflict.text, map[string]string{"limit": strconv.Itoa(watches.MaxPerPerson)}))
		}
	}
	return s.internalError(ctx, what, err)
}

// ListWatches 实现 appapi.StrictServerInterface。
func (s *Server) ListWatches(ctx context.Context, _ appapi.ListWatchesRequestObject) (appapi.ListWatchesResponseObject, error) {
	account, problem := s.watchOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	list, err := s.opts.Watches.List(ctx, account.OwnerPerson)
	if err != nil {
		return s.watchProblem(ctx, "读盯着的", err), nil
	}
	writer := s.watchWriter(ctx, account)
	out := appapi.WatchList{Watches: make([]appapi.Watch, 0, len(list)), Options: appapi.WatchOptions{DefaultDays: watches.DefaultDays, DefaultEveryHours: int(watches.DefaultEvery / time.Hour)}}
	for _, watch := range list {
		out.Watches = append(out.Watches, writer.watch(watch))
	}
	for _, hours := range watchEveryChoices {
		out.Options.Every = append(out.Options.Every, struct {
			EveryHours int    `json:"every_hours"`
			Label      string `json:"label"`
		}{hours, writer.every(hours)})
	}
	for _, days := range watchDayChoices {
		out.Options.Days = append(out.Options.Days, struct {
			Days  int    `json:"days"`
			Label string `json:"label"`
		}{days, writer.say("days", map[string]string{"count": strconv.Itoa(days)})})
	}
	return appapi.ListWatches200JSONResponse(out), nil
}

// CreateWatch 实现 appapi.StrictServerInterface。
func (s *Server) CreateWatch(ctx context.Context, request appapi.CreateWatchRequestObject) (appapi.CreateWatchResponseObject, error) {
	account, problem := s.watchOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	target, problem := s.watchTarget(ctx, request.Body.Page, request.Body.Weather)
	if problem != nil {
		return *problem, nil
	}
	created, err := s.opts.Watches.Create(ctx, account.OwnerPerson, watches.Input{What: request.Body.What, Target: target, Every: time.Duration(deref(request.Body.EveryHours)) * time.Hour,
		Days: deref(request.Body.Days), TellNow: deref(request.Body.TellNow), Source: watches.SourceApp, Language: s.languageOf(ctx)})
	if err != nil {
		return s.watchProblem(ctx, "盯一件", err), nil
	}
	return appapi.CreateWatch201JSONResponse(s.watchWriter(ctx, account).watch(created)), nil
}

// GetWatch 实现 appapi.StrictServerInterface。
func (s *Server) GetWatch(ctx context.Context, request appapi.GetWatchRequestObject) (appapi.GetWatchResponseObject, error) {
	account, problem := s.watchOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	watch, err := s.opts.Watches.Get(ctx, account.OwnerPerson, request.WatchId)
	if err != nil {
		return s.watchProblem(ctx, "读盯着的", err), nil
	}
	return appapi.GetWatch200JSONResponse(s.watchWriter(ctx, account).watch(watch)), nil
}

// UpdateWatch 实现 appapi.StrictServerInterface。
func (s *Server) UpdateWatch(ctx context.Context, request appapi.UpdateWatchRequestObject) (appapi.UpdateWatchResponseObject, error) {
	account, problem := s.watchOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	body := request.Body
	target, problem := s.watchTarget(ctx, body.Page, body.Weather)
	if problem != nil {
		return *problem, nil
	}
	patch := watches.Patch{What: body.What, Days: body.Days, TellNow: body.TellNow, Paused: body.Paused, ByOwner: true}
	if body.Page != nil || body.Weather != nil {
		patch.Target = &target
	}
	if body.EveryHours != nil {
		patch.Every = new(time.Duration(*body.EveryHours) * time.Hour)
	}
	watch, err := s.opts.Watches.Edit(ctx, account.OwnerPerson, request.WatchId, patch)
	if err != nil {
		return s.watchProblem(ctx, "改盯着的", err), nil
	}
	return appapi.UpdateWatch200JSONResponse(s.watchWriter(ctx, account).watch(watch)), nil
}

// DeleteWatch 实现 appapi.StrictServerInterface。
func (s *Server) DeleteWatch(ctx context.Context, request appapi.DeleteWatchRequestObject) (appapi.DeleteWatchResponseObject, error) {
	account, problem := s.watchOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	if _, err := s.opts.Watches.Delete(ctx, account.OwnerPerson, request.WatchId); err != nil {
		return s.watchProblem(ctx, "删盯着的", err), nil
	}
	return appapi.DeleteWatch204Response{}, nil
}

// ListWatchChecks 实现 appapi.StrictServerInterface。
func (s *Server) ListWatchChecks(ctx context.Context, request appapi.ListWatchChecksRequestObject) (appapi.ListWatchChecksResponseObject, error) {
	account, problem := s.watchOwner(ctx)
	if problem != nil {
		return *problem, nil
	}
	watch, err := s.opts.Watches.Get(ctx, account.OwnerPerson, request.WatchId)
	if err != nil {
		return s.watchProblem(ctx, "读盯着的", err), nil
	}
	list, err := s.opts.Watches.Checks(ctx, account.OwnerPerson, request.WatchId, deref(request.Params.Before), deref(request.Params.Changed), pageSize+1) // 多取一条：看还有没有更早的
	if err != nil {
		return s.watchProblem(ctx, "读看过的", err), nil
	}
	out := appapi.WatchCheckPage{Checks: []appapi.WatchCheck{}}
	if len(list) > pageSize {
		list = list[:pageSize]
		out.NextBefore = &list[pageSize-1].ID
	}
	writer := s.watchWriter(ctx, account)
	for _, check := range list {
		out.Checks = append(out.Checks, writer.check(watch, check))
	}
	return appapi.ListWatchChecks200JSONResponse(out), nil
}
