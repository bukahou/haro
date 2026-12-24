package main

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/research"
)

// 「haro 来找主人」的装配：一处决定（outreach.Service）和每个账号的设置（outreach.Settings）；提醒的调度、调查把要告诉他的事交给它。

// openOutreach 建好决定的那一处和设置，放进 kit。接上主对话（connectOutreach）之前到点的，先等着。
func openOutreach(ctx context.Context, settings config.ServerSettings, deps services, kit *tooling, logger *slog.Logger, shutdown *shutdownSteps) error {
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return err
	}
	var store outreach.Store // 没开 App 的接口时是 nil 接口：都用默认
	if deps.accounts.store != nil {
		store = deps.accounts.store
	}
	if kit.preferences, err = outreach.OpenSettings(ctx, store, kit.household.AccountOf, quietHours(settings), nil); err != nil {
		return err
	}
	kit.reach = outreach.NewService(outreach.Options{Voice: kit.notices, Settings: kit.preferences, HasTerminal: deps.accounts.terminalLookup(ctx, logger),
		Phrases: phrases, Logger: logger})
	kit.notices.OnTerminalJoined(kit.reach.Wake)
	return nil
}

// connectOutreach 接上主对话：每找一次在里面留一轮，记录在对话库里（没设对话库时 store 为 nil：只在内存里）。关停时在关对话库之前停下。
func connectOutreach(reach *outreach.Service, conversations *brain.ConversationBook, store *conversationstore.SQLiteStore, shutdown *shutdownSteps) {
	var records outreach.Records
	if store != nil {
		conversations.FindOutreachIn(store)
		records = store
	}
	reach.Connect(conversations, records)
	shutdown.add("找主人", reach.Close)
}

// spokenQuestionRunes：告诉他调查查完了时，问题最多念几个字：再长就听不进去了。定值
const spokenQuestionRunes = 40

// tellWhenResearched 让查完的调查去告诉派它的人；在对话里说过了的，那一条算看过；那一条在 App 里看过了，也算告诉过了。
func tellWhenResearched(settings config.ServerSettings, runner *research.Runner, reach *outreach.Service) error {
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return err
	}
	runner.OnReported(func(person string, ids []int64) {
		for _, id := range ids {
			reach.MarkSeen(person, outreach.ResearchMessage(id))
		}
	})
	reach.OnSeen(func(person string, messages []brain.Outreach) { // 在 App 里看过了，家里不再提「查完了，要听吗」
		var ids []int64
		for _, message := range messages {
			if id, err := strconv.ParseInt(message.Target.ID, 10, 64); err == nil && message.Target.Screen == outreach.ScreenResearchTask {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			runner.MarkReported(person, ids)
		}
	})
	runner.OnFinished(func(task research.Task) {
		asked := outreach.Route("")
		if task.TellAloud {
			asked = outreach.RouteSpeak
		}
		announcement := researchAnnouncement(phrases, task)
		announcement.Done = func(outcome brain.AnnouncementOutcome) { runner.Told(task.ID, outcome == brain.AnnouncementSpoken) }
		reach.Tell(announcement, asked, task.FinishedAt.Add(reminders.CatchUpWindow))
	})
	return nil
}

// researchAnnouncement 是查完了要告诉他的：只说查完了，不念结论 —— 结论长，而且里面有别人写的内容。
func researchAnnouncement(phrases brain.Phrases, task research.Task) brain.Announcement {
	key := brain.PhraseResearchFailed
	switch task.Status {
	case research.StatusDone:
		key = brain.PhraseResearchDone
	case research.StatusPartial:
		key = brain.PhraseResearchPartial
	}
	values := map[string]string{}
	if task.PreviousID != 0 { // 再查一次的：说得出和第一次的分别；变了什么是照网页写的，只说几处
		switch {
		case task.Status == research.StatusDone && task.Compared != nil && len(task.Compared.Changes) > 0:
			key, values["count"] = brain.PhraseResearchAgainChanged, strconv.Itoa(len(task.Compared.Changes))
		case task.Status == research.StatusDone && task.Compared != nil:
			key = brain.PhraseResearchAgainSame
		default:
			key = map[string]string{brain.PhraseResearchDone: brain.PhraseResearchAgainDone, brain.PhraseResearchPartial: brain.PhraseResearchAgainPartial, brain.PhraseResearchFailed: brain.PhraseResearchAgainFailed}[key]
		}
	}
	question := []rune(task.Question)
	if len(question) > spokenQuestionRunes {
		question = append(question[:spokenQuestionRunes:spokenQuestionRunes], '…')
	}
	values["question"] = string(question)
	about := fmt.Sprintf("后台调查 #%d 结束了（%s；结论用 %s 取）", task.ID, task.Status.Label(), research.StatusTool)
	if task.PreviousID != 0 {
		about = fmt.Sprintf("后台调查 #%d 结束了（把 #%d 再查一次的；%s；结论和变了什么用 %s 取）", task.ID, task.PreviousID, task.Status.Label(), research.StatusTool)
	}
	return brain.Announcement{Reason: realtimeproto.UnpromptedResearch, Person: task.Person, Language: task.Language, FromOutside: task.FromOutside,
		Text:     phrases.Say(task.Language, key, values),
		Outreach: outreach.ResearchMessage(task.ID), About: about, Note: about + "：下面这句是 haro 自己说出来的，不是在回答主人。"}
}
