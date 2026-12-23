package appserver

import (
	"context"
	"errors"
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
	OutreachMessages(ctx context.Context, person string, before int64, unseen bool, limit int) ([]conversationstore.OutreachMessage, error)
	OutreachBySeq(ctx context.Context, person string, seqs []int64) (map[int64]conversationstore.OutreachMessage, error)
	UnseenOutreach(ctx context.Context, person string) (int, error)
	MarkOutreachSeen(ctx context.Context, person string, ids []string, at time.Time) error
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
func (s *Server) outreachOf(language string, message conversationstore.OutreachMessage) appapi.Outreach {
	out := appapi.Outreach{OutreachId: message.ID, Kind: message.Kind, KindLabel: s.texts.say(language, "outreach.kind."+message.Kind, nil),
		Seen: message.Seen(), At: message.At, Target: appapi.OutreachTarget{Screen: message.Target.Screen}}
	number := func() *int64 {
		id, err := strconv.ParseInt(message.Target.ID, 10, 64)
		if err != nil {
			return nil
		}
		return &id
	}
	switch message.Target.Screen {
	case outreach.ScreenCalendarEvent:
		out.Target.EventId = optional(message.Target.ID)
	case outreach.ScreenTodos:
		out.Target.TodoId = number()
	case outreach.ScreenResearchTask:
		out.Target.ResearchTaskId = number()
	}
	return out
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
func (w *turnWriter) withOutreach(seq int64, blocks []appapi.ReplyBlock) []appapi.ReplyBlock {
	message, ok := w.outreach[seq]
	if !ok {
		return blocks
	}
	shown := w.server.outreachOf(w.changes.language, message)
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
	messages, err := s.opts.Outreach.OutreachMessages(ctx, account.OwnerPerson, deref(request.Params.Before), deref(request.Params.Unseen), pageSize+1)
	if err != nil {
		return s.internalError(ctx, "读「找你」的消息", err), nil
	}
	page := appapi.OutreachPage{Items: []appapi.OutreachItem{}}
	if len(messages) > pageSize {
		messages = messages[:pageSize]
		page.NextBefore = &messages[pageSize-1].Seq
	}
	for _, message := range messages {
		page.Items = append(page.Items, appapi.OutreachItem{Outreach: s.outreachOf(s.languageOf(ctx), message), Seq: message.Seq, Text: brain.WithoutEmotionTags(message.Text)})
	}
	return appapi.ListOutreach200JSONResponse(page), nil
}

// MarkOutreachSeen 实现 appapi.StrictServerInterface。
func (s *Server) MarkOutreachSeen(ctx context.Context, request appapi.MarkOutreachSeenRequestObject) (appapi.MarkOutreachSeenResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Outreach == nil {
		return s.notImplemented(ctx), nil
	}
	if err := s.opts.Outreach.MarkOutreachSeen(ctx, account.OwnerPerson, request.Body.OutreachIds, time.Now()); err != nil {
		return s.internalError(ctx, "记「找你」看过了", err), nil
	}
	unseen, err := s.opts.Outreach.UnseenOutreach(ctx, account.OwnerPerson)
	if err != nil {
		return s.internalError(ctx, "数没看过的「找你」", err), nil
	}
	return appapi.MarkOutreachSeen200JSONResponse{Unseen: unseen}, nil
}

// AcknowledgeOutreach 实现 appapi.StrictServerInterface。
func (s *Server) AcknowledgeOutreach(ctx context.Context, _ appapi.AcknowledgeOutreachRequestObject) (appapi.AcknowledgeOutreachResponseObject, error) {
	return s.notImplemented(ctx), nil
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
	change, issues := outreachChange(*request.Body)
	if len(issues) > 0 {
		return s.invalid(ctx, issues...), nil
	}
	view, err := s.opts.OutreachSettings.ChangeOf(ctx, account.ID, change)
	switch {
	case errors.Is(err, outreach.ErrSameTime):
		return s.invalid(ctx, fieldIssue{pointer: []string{"quiet_hours", "end"}, rule: "same_time"}), nil
	case err != nil:
		return s.internalError(ctx, "改怎么找他", err), nil
	}
	return appapi.UpdateOutreachSettings200JSONResponse(s.outreachSettings(ctx, account.ID, view)), nil
}

// outreachChange 核对交来的几项，换成要改的。
func outreachChange(body appapi.OutreachSettingsUpdate) (change outreach.Change, issues []fieldIssue) {
	if quiet := body.QuietHours; quiet != nil {
		change.Quiet = &outreach.QuietChange{UseDefault: deref(quiet.UseDefault), Enabled: quiet.Enabled, Start: clockSince(quiet.Start), End: clockSince(quiet.End)}
		if change.Quiet.UseDefault && (quiet.Enabled != nil || quiet.Start != nil || quiet.End != nil) {
			issues = append(issues, fieldIssue{pointer: []string{"quiet_hours", "use_default"}, rule: "alone"})
		}
	}
	for i, kind := range deref(body.Kinds) {
		at := []string{"kinds", strconv.Itoa(i)}
		switch route, reset := outreach.Route(deref(kind.Route)), deref(kind.UseDefault); {
		case !slices.Contains(outreach.Kinds(), outreach.Kind(kind.Kind)):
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
	out := appapi.OutreachSettings{QuietHours: quiet, Kinds: []appapi.OutreachKindSetting{}}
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
