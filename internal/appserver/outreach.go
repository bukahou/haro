package appserver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
)

// haro 来找主人的消息（主对话里的块、清单、看过）和怎么找他的设置。名字、说明、可选项都在这里按语言写好。

// Outreach 是「haro 找你」的消息（conversationstore.SQLiteStore 实现）。
type Outreach interface {
	OutreachMessages(ctx context.Context, person string, query conversationstore.OutreachQuery) ([]conversationstore.OutreachMessage, error)
	OutreachMessageOf(ctx context.Context, person, id string) (conversationstore.OutreachMessage, bool, error)
	OutreachBySeq(ctx context.Context, person string, seqs []int64) (map[int64]conversationstore.OutreachMessage, error)
	CountOutreach(ctx context.Context, person string) (unseen, unconfirmed int, err error)
}

// OutreachAnswers 是他在 App 里看过、应过了要告诉的那一处（outreach.Service 实现）。
type OutreachAnswers interface {
	Seen(ctx context.Context, person string, ids []string) error
	Acknowledge(ctx context.Context, person, id string) error
}

// OutreachSettings 是每个账号怎么找他（outreach.Settings 实现）。
type OutreachSettings interface {
	ViewOf(accountID string) outreach.View
	HoursOf(accountID string) quiethours.Hours
	ChangeOf(ctx context.Context, accountID string, change outreach.Change) (outreach.View, error)
}

// blockOutreach 是客户端写明认得「haro 找你」的块。
const blockOutreach = "outreach"

// outreachOf 是给 App 的一条「haro 找你」。
func (s *Server) outreachOf(ctx context.Context, language string, message conversationstore.OutreachMessage) appapi.Outreach {
	out := appapi.Outreach{OutreachId: message.ID, Kind: message.Kind, KindLabel: s.texts.say(language, "outreach.kind."+message.Kind, nil),
		Seen: message.Seen(), At: message.At, Target: outreachTargetOf(message.Outreach, time.Now())}
	out.OwnerLines = s.ownerLines(ctx, language, message)
	if message.Important {
		out.Important, out.CanAcknowledge = true, !message.Answer.Acknowledged()
		out.Answer = new(answerOf(message.Answer))
		out.AnswerLabel = new(s.texts.say(language, "outreach.answer."+*out.Answer, nil))
		out.SaidAgainAt = timeOrNil(message.Answer.SaidAgainAt)
	}
	return out
}

// ownerLines 是接在那句话下面、只给本人看的几行：盯邮箱来信的发件人和标题，服务说的事现在怎样了。读不出来的不给，那句话照样看得到。
func (s *Server) ownerLines(ctx context.Context, language string, message conversationstore.OutreachMessage) *[]string {
	read := map[string]func(ctx context.Context, person, messageID, language string) ([]string, error){}
	if s.opts.Watches != nil {
		read[string(outreach.KindWatch)] = s.opts.Watches.ToldLines
	}
	if s.opts.ServiceAlerts != nil {
		read[string(outreach.KindService)] = s.opts.ServiceAlerts.ToldLines
	}
	told := read[message.Kind]
	if told == nil {
		return nil
	}
	lines, err := told(ctx, message.Person, message.ID, language)
	if err != nil {
		s.logger.Warn("「找你」的消息里只给本人看的几行没读出来", "id", message.ID, "err", err)
	}
	return listOrNil(lines)
}

// outreachTargetOf 是给 App 的「点开去哪」，主对话、清单、简报里的每一行都用它。以前某一天的简报打不开了，不给是哪一份。
func outreachTargetOf(message brain.Outreach, now time.Time) appapi.OutreachTarget {
	target := message.Target
	out := appapi.OutreachTarget{Screen: target.Screen}
	number := func() *int64 {
		id, err := strconv.ParseInt(target.ID, 10, 64)
		if err != nil {
			return nil
		}
		return &id
	}
	switch target.Screen {
	case outreach.ScreenCalendarEvent:
		out.EventId, out.OccurrenceStart = optional(target.ID), timeOrNil(target.OccurrenceStart)
	case outreach.ScreenTodos:
		out.TodoId = number()
	case outreach.ScreenResearchTask:
		out.ResearchTaskId = number()
	case outreach.ScreenBriefing:
		out.BriefingEdition = optional(string(outreach.OpenableEdition(message, now.Local())))
	case outreach.ScreenWatch:
		out.WatchId = number()
	case outreach.ScreenServiceAlerts:
		out.ServiceAlertId = number()
	case outreach.ScreenExpenseSummary:
		month, category := outreach.ExpenseSummaryTarget(target.ID)
		out.ExpenseMonth, out.ExpenseCategory = optional(month), optional(category)
	}
	return out
}

// 要紧的提醒有没有人应（契约的 OutreachAnswer）。
const (
	answerWaiting      = "waiting"
	answerUnconfirmed  = "unconfirmed"
	answerAcknowledged = "acknowledged"
)

var outreachAnswers = []string{answerWaiting, answerUnconfirmed, answerAcknowledged}

func answerOf(answer conversationstore.OutreachAnswer) string {
	switch {
	case answer.Acknowledged():
		return answerAcknowledged
	case answer.Unconfirmed():
		return answerUnconfirmed
	}
	return answerWaiting
}

func timeOrNil(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

// findOutreach 找出这几轮里哪些是「haro 找你」（客户端写明认得才找）。读不出来只记日志、不给块：对话照样看得了。
func (w *turnWriter) findOutreach(ctx context.Context, seqs []int64) {
	if w.server.opts.Outreach == nil || !w.blocks.has(blockOutreach) || len(seqs) == 0 {
		return
	}
	found, err := w.server.opts.Outreach.OutreachBySeq(ctx, w.person, seqs)
	if err != nil {
		w.server.logger.Warn("读「找你」的消息出错：这一页不给", "err", err)
		return
	}
	w.outreach = found
}

// withOutreach 在这一轮的回答前面加上「haro 找你」的块。
func (w *turnWriter) withOutreach(ctx context.Context, seq int64, blocks []appapi.ReplyBlock) []appapi.ReplyBlock {
	message, ok := w.outreach[seq]
	if !ok {
		return blocks
	}
	shown := w.server.outreachOf(ctx, w.changes.language, message)
	return slices.Insert(blocks, 0, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeOutreach, Outreach: &shown})
}

// ListOutreach 实现 appapi.StrictServerInterface。
func (s *Server) ListOutreach(ctx context.Context, request appapi.ListOutreachRequestObject) (appapi.ListOutreachResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Outreach == nil {
		return s.notImplemented(ctx), nil
	}
	messages, err := s.opts.Outreach.OutreachMessages(ctx, account.OwnerPerson, conversationstore.OutreachQuery{Before: deref(request.Params.Before),
		Unseen: deref(request.Params.Unseen), Unconfirmed: deref(request.Params.Unconfirmed), Limit: pageSize + 1}) // 多取一条：看还有没有更早的
	if err != nil {
		return s.internalError(ctx, "读「找你」的消息", err), nil
	}
	page := appapi.OutreachPage{Items: []appapi.OutreachItem{}}
	if len(messages) > pageSize {
		messages = messages[:pageSize]
		page.NextBefore = &messages[pageSize-1].Seq
	}
	for _, message := range messages {
		page.Items = append(page.Items, appapi.OutreachItem{Outreach: s.outreachOf(ctx, s.languageOf(ctx), message), Seq: message.Seq, Text: brain.WithoutEmotionTags(message.Text)})
	}
	return appapi.ListOutreach200JSONResponse(page), nil
}

// MarkOutreachSeen 实现 appapi.StrictServerInterface。
func (s *Server) MarkOutreachSeen(ctx context.Context, request appapi.MarkOutreachSeenRequestObject) (appapi.MarkOutreachSeenResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Outreach == nil || s.opts.OutreachAnswers == nil {
		return s.notImplemented(ctx), nil
	}
	if err := s.opts.OutreachAnswers.Seen(ctx, account.OwnerPerson, request.Body.OutreachIds); err != nil {
		return s.internalError(ctx, "记「找你」看过了", err), nil
	}
	unseen, unconfirmed, err := s.opts.Outreach.CountOutreach(ctx, account.OwnerPerson)
	if err != nil {
		return s.internalError(ctx, "数没看过的「找你」", err), nil
	}
	return appapi.MarkOutreachSeen200JSONResponse{Unseen: unseen, Unconfirmed: unconfirmed}, nil
}

// AcknowledgeOutreach 实现 appapi.StrictServerInterface。
func (s *Server) AcknowledgeOutreach(ctx context.Context, request appapi.AcknowledgeOutreachRequestObject) (appapi.AcknowledgeOutreachResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Outreach == nil || s.opts.OutreachAnswers == nil {
		return s.notImplemented(ctx), nil
	}
	switch err := s.opts.OutreachAnswers.Acknowledge(ctx, account.OwnerPerson, request.OutreachId); {
	case errors.Is(err, outreach.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "记「知道了」", err), nil
	}
	out := appapi.AcknowledgeOutreach200JSONResponse{}
	message, ok, err := s.opts.Outreach.OutreachMessageOf(ctx, account.OwnerPerson, request.OutreachId)
	if err == nil {
		out.Unseen, out.Unconfirmed, err = s.opts.Outreach.CountOutreach(ctx, account.OwnerPerson)
	}
	if err != nil {
		return s.internalError(ctx, "读「找你」的消息", err), nil
	}
	if ok { // 家里还没说、先应了的，主对话里还没有这一条
		out.Outreach = new(s.outreachOf(ctx, s.languageOf(ctx), message))
	}
	return out, nil
}

// GetOutreachSettings 实现 appapi.StrictServerInterface。
func (s *Server) GetOutreachSettings(ctx context.Context, _ appapi.GetOutreachSettingsRequestObject) (appapi.GetOutreachSettingsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.OutreachSettings == nil {
		return s.notImplemented(ctx), nil
	}
	return appapi.GetOutreachSettings200JSONResponse(s.outreachSettings(ctx, account.ID, s.opts.OutreachSettings.ViewOf(account.ID))), nil
}

// UpdateOutreachSettings 实现 appapi.StrictServerInterface。
func (s *Server) UpdateOutreachSettings(ctx context.Context, request appapi.UpdateOutreachSettingsRequestObject) (appapi.UpdateOutreachSettingsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.OutreachSettings == nil {
		return s.notImplemented(ctx), nil
	}
	kinds := s.opts.OutreachSettings.ViewOf(account.ID).Kinds // 这个账号有的几类
	change, issues := outreachChange(*request.Body, func(asked outreach.Kind) bool {
		return slices.ContainsFunc(kinds, func(kind outreach.KindView) bool { return kind.Kind == asked })
	})
	if len(issues) > 0 {
		return s.invalid(ctx, issues...), nil
	}
	view, err := s.opts.OutreachSettings.ChangeOf(ctx, account.ID, change)
	var briefingTime *outreach.BriefingTimeError
	switch {
	case errors.Is(err, outreach.ErrSilencePast):
		return s.invalid(ctx, fieldIssue{pointer: []string{"quiet_until"}, rule: "past"}), nil
	case errors.Is(err, outreach.ErrSilenceTooLong):
		return s.invalid(ctx, fieldIssue{pointer: []string{"quiet_until"}, rule: "quiet_too_long", values: map[string]string{"hours": strconv.Itoa(int(outreach.MaxSilence.Hours()))}}), nil
	case errors.As(err, &briefingTime):
		at := slices.IndexFunc(deref(request.Body.Briefings), func(briefing appapi.BriefingUpdate) bool { return briefing.Edition == string(briefingTime.Edition) })
		return s.invalid(ctx, fieldIssue{pointer: []string{"briefings", strconv.Itoa(at), "time"}, rule: "clock_range",
			values: map[string]string{"earliest": clockText(briefingTime.Earliest), "latest": clockText(briefingTime.Latest)}}), nil
	case errors.Is(err, outreach.ErrSameTime):
		return s.invalid(ctx, fieldIssue{pointer: []string{"quiet_hours", "end"}, rule: "same_time"}), nil
	case err != nil:
		return s.internalError(ctx, "改怎么找他", err), nil
	}
	return appapi.UpdateOutreachSettings200JSONResponse(s.outreachSettings(ctx, account.ID, view)), nil
}

// outreachChange 核对交来的几项，换成要改的；offered 判断这个账号有没有这一类。
func outreachChange(body appapi.OutreachSettingsUpdate, offered func(outreach.Kind) bool) (change outreach.Change, issues []fieldIssue) {
	if quiet := body.QuietHours; quiet != nil {
		change.Quiet = &outreach.QuietChange{UseDefault: deref(quiet.UseDefault), Enabled: quiet.Enabled, Start: clockSince(quiet.Start), End: clockSince(quiet.End)}
		if change.Quiet.UseDefault && (quiet.Enabled != nil || quiet.Start != nil || quiet.End != nil) {
			issues = append(issues, fieldIssue{pointer: []string{"quiet_hours", "use_default"}, rule: "alone"})
		}
	}
	change.QuietUntil, change.EndQuiet = body.QuietUntil, deref(body.EndQuiet)
	if change.QuietUntil != nil && change.EndQuiet {
		issues = append(issues, fieldIssue{pointer: []string{"end_quiet"}, rule: "exclusive", values: map[string]string{"other": "quiet_until"}})
	}
	for i, briefing := range deref(body.Briefings) {
		at := []string{"briefings", strconv.Itoa(i)}
		edition, reset := outreach.Edition(briefing.Edition), deref(briefing.UseDefault)
		_, repeated := change.Briefings[edition]
		switch {
		case !slices.Contains(outreach.Editions(), edition), repeated:
			issues = append(issues, fieldIssue{pointer: append(at, "edition"), rule: "unknown_choice"})
		case reset && (briefing.Enabled != nil || briefing.Time != nil):
			issues = append(issues, fieldIssue{pointer: append(at, "use_default"), rule: "alone"})
		case !reset && briefing.Enabled == nil && briefing.Time == nil:
			issues = append(issues, fieldIssue{pointer: append(at, "enabled"), rule: "required"})
		default:
			if change.Briefings == nil {
				change.Briefings = map[outreach.Edition]outreach.BriefingChange{}
			}
			change.Briefings[edition] = outreach.BriefingChange{UseDefault: reset, Enabled: briefing.Enabled, At: clockSince(briefing.Time)}
		}
	}
	for i, kind := range deref(body.Kinds) {
		at := []string{"kinds", strconv.Itoa(i)}
		switch route, reset := outreach.Route(deref(kind.Route)), deref(kind.UseDefault); {
		case !offered(outreach.Kind(kind.Kind)):
			issues = append(issues, fieldIssue{pointer: append(at, "kind"), rule: "unknown_choice"})
		case reset == (kind.Route != nil):
			issues = append(issues, fieldIssue{pointer: append(at, "route"), rule: "exactly_one", values: map[string]string{"other": "use_default"}})
		case !reset && !slices.Contains(outreach.Routes, route):
			issues = append(issues, fieldIssue{pointer: append(at, "route"), rule: "unknown_choice"})
		default:
			if change.Routes == nil {
				change.Routes = map[outreach.Kind]outreach.Route{}
			}
			change.Routes[outreach.Kind(kind.Kind)] = route
		}
	}
	return change, issues
}

// clockSince 是一天里的几点（HH:MM，契约里已经核对过写法）从 0 点起多久；没给的是 nil。
func clockSince(clock *string) *time.Duration {
	if clock == nil {
		return nil
	}
	at, err := time.Parse("15:04", *clock)
	if err != nil {
		return nil
	}
	return new(time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute)
}

// outreachSettings 把一个账号的设置写成给 App 的样子。
func (s *Server) outreachSettings(ctx context.Context, accountID string, view outreach.View) appapi.OutreachSettings {
	language := s.languageOf(ctx)
	say := func(key string, values map[string]string) string {
		return s.texts.say(language, "outreach."+key, values)
	}
	start, end := clockText(view.Quiet.Start), clockText(view.Quiet.End)
	quiet := appapi.OutreachQuietHours{Enabled: view.Quiet.Enabled, Start: start, End: end, TimeZone: s.opts.TimeZone, IsDefault: view.Quiet.IsDefault,
		Label: start + "–" + end, Note: say("quiet.note", nil)}
	if !view.Quiet.Enabled {
		quiet.Label = say("quiet.off", nil)
	}
	out := appapi.OutreachSettings{QuietHours: quiet, Kinds: []appapi.OutreachKindSetting{}, Briefings: []appapi.BriefingSetting{},
		QuietUntil: timeOrNil(view.QuietUntil), QuietUntilOptions: s.quietOptions(language, view, time.Now())}
	if out.QuietUntil != nil {
		out.QuietUntilLabel = new(say("silence.label", map[string]string{"time": s.untilText(language, view.QuietUntil, time.Now())}))
	}
	if s.opts.Briefings != nil {
		for _, briefing := range view.Briefings {
			edition := string(briefing.Edition)
			out.Briefings = append(out.Briefings, appapi.BriefingSetting{Edition: edition, Label: s.opts.Phrases.Say(language, brain.PhraseBriefingTitle+edition, nil),
				Note: s.texts.say(language, "briefing.note."+edition, nil), Enabled: briefing.Enabled, Time: clockText(briefing.At), DefaultTime: clockText(briefing.Default),
				Earliest: clockText(briefing.Earliest), Latest: clockText(briefing.Latest), IsDefault: briefing.IsDefault, PhoneAlert: s.phoneAlertOf(language, briefing)})
		}
	}
	options := make([]appapi.OutreachRouteOption, 0, len(outreach.Routes))
	for _, route := range outreach.Routes {
		options = append(options, appapi.OutreachRouteOption{Route: string(route), Label: say("route."+string(route), nil)})
	}
	for _, kind := range view.Kinds {
		out.Kinds = append(out.Kinds, appapi.OutreachKindSetting{Kind: string(kind.Kind), Label: say("kind."+string(kind.Kind), nil), Note: say("note."+string(kind.Kind), nil),
			Route: string(kind.Route), DefaultRoute: string(kind.Default), IsDefault: kind.IsDefault, Options: options})
	}
	if s.opts.Todos != nil {
		_, out.TodoNagNote = s.nagTimes(language, s.opts.OutreachSettings.HoursOf(accountID))
	}
	return out
}

// phoneAlertOf 是手机到点弹的那一条；不弹的是 nil。
func (s *Server) phoneAlertOf(language string, briefing outreach.BriefingView) *appapi.BriefingPhoneAlert {
	if !briefing.OnPhone {
		return nil
	}
	edition := string(briefing.Edition)
	return &appapi.BriefingPhoneAlert{Title: s.texts.say(language, "briefing.phone_title."+edition, nil), Body: s.texts.say(language, "briefing.phone_body."+edition, nil)}
}

// quietForChoices 是要临时安静时给他选的几个「多久」。定值
var quietForChoices = []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour}

// quietOptions 是要临时安静时给他选的几个：过多久、到早上（他每天的安静时段结束的时候；今天的还没到就是今天）。
func (s *Server) quietOptions(language string, view outreach.View, now time.Time) []appapi.QuietUntilOption {
	options := make([]appapi.QuietUntilOption, 0, len(quietForChoices)+1)
	add := func(key string, until time.Time, values map[string]string) {
		values["time"] = s.untilText(language, until, now)
		options = append(options, appapi.QuietUntilOption{Label: s.texts.say(language, "outreach.silence."+key, values), QuietUntil: until.UTC()})
	}
	soon := now.Truncate(time.Minute)
	for _, span := range quietForChoices {
		add("for_hours", soon.Add(span), map[string]string{"hours": strconv.Itoa(int(span.Hours()))})
	}
	today := now.Local()
	morning := func(day int) time.Time {
		return time.Date(today.Year(), today.Month(), today.Day()+day, int(view.Quiet.End/time.Hour), int(view.Quiet.End%time.Hour/time.Minute), 0, 0, time.Local)
	}
	if next := morning(0); next.After(now) {
		add("until_morning", next, map[string]string{})
	} else {
		add("until_morning", morning(1), map[string]string{})
	}
	return slices.DeleteFunc(options, func(option appapi.QuietUntilOption) bool { return option.QuietUntil.Sub(now) > outreach.MaxSilence })
}

// untilText 是「到什么时候」：今天的只写钟点。
func (s *Server) untilText(language string, until, now time.Time) string {
	if until.Local().Format(time.DateOnly) == now.Local().Format(time.DateOnly) {
		return until.Local().Format("15:04")
	}
	return s.opts.Phrases.TimeText(language, until, until, false)
}

// nagTimes 是安静时段是 quiet 的那家，到期那天几点催、写好的一句；不催的是空的、nil。
func (s *Server) nagTimes(language string, quiet quiethours.Hours) (times []string, note *string) {
	times = []string{}
	for _, clock := range s.opts.Todos.NagClocks(quiet) {
		times = append(times, clockText(clock))
	}
	if len(times) == 0 {
		return times, nil
	}
	return times, optional(s.texts.say(language, "todo.nag_note", map[string]string{"times": s.joined(language, times), "first": times[0], "last": times[len(times)-1]}))
}
