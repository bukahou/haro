package main

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/household"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/speech"
)

// 装配好以后，要告诉他的经同一处进主对话，记录在对话库里；接上主对话之前交来的不丢；关停时先停它。
func TestOutreachIsWired(t *testing.T) {
	ctx, logger := t.Context(), slog.New(slog.DiscardHandler)
	store, err := conversationstore.OpenSQLite(ctx, filepath.Join(t.TempDir(), "conversations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	kit := tooling{notices: brain.NewNoticeHub()}
	if kit.household, err = household.Open(ctx, nil, household.Admin{}, household.Defaults{}, logger); err != nil {
		t.Fatal(err)
	}
	var shutdown shutdownSteps
	settings := config.ServerSettings{QuietHours: config.ClockRange{Start: config.ClockTime(23 * time.Hour), End: config.ClockTime(7 * time.Hour)}}
	if err := openOutreach(ctx, settings, services{}, &kit, logger, &shutdown); err != nil {
		t.Fatal(err)
	}
	if hours := kit.preferences.Of("主人"); hours.Start != 23*time.Hour || hours.End != 7*time.Hour {
		t.Errorf("没有账号库时照服务端的默认：%+v", hours)
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	announcement := researchAnnouncement(phrases, research.Task{ID: 7, Person: "主人", Status: research.StatusDone, Question: strings.Repeat("很长", 40), FromOutside: true})
	if runes := []rune(announcement.Text); len(runes) > spokenQuestionRunes+30 || !strings.Contains(announcement.Text, "查完了") || !announcement.FromOutside {
		t.Errorf("要说的那句：%+v", announcement)
	}
	told := make(chan brain.AnnouncementOutcome, 1)
	announcement.Done = func(outcome brain.AnnouncementOutcome) { told <- outcome }
	kit.reach.Tell(announcement, outreach.RouteApp, time.Now())
	connectOutreach(kit.reach, brain.NewConversationBook(store, brain.Options{}, logger), store, &shutdown)
	select {
	case outcome := <-told:
		if outcome != brain.AnnouncementPosted {
			t.Errorf("结果 %d", outcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("接上以后没告诉")
	}
	if list, err := store.OutreachMessages(ctx, "主人", conversationstore.OutreachQuery{Unseen: true, Limit: 5}); err != nil || len(list) != 1 || list[0].Target.ID != "7" {
		t.Errorf("对话库里：%+v %v", list, err)
	}
	shutdown.run(logger)
	if kit.reach.Announce(announcement) {
		t.Error("关了以后不再收")
	}
}

// 再查一次的查完了，说出来的和第一次的分得清：变了几处、没变、没比成、没查成；变了什么（照网页写的）不说。
func TestRecheckAnnouncement(t *testing.T) {
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	for want, task := range map[string]research.Task{
		"调查「耳机」查完了，想听结论就跟我说。":             {Status: research.StatusDone},
		"调查「耳机」重新查完了，和上次比有 2 处变了，想听就跟我说。": {Status: research.StatusDone, PreviousID: 1, Compared: &research.Comparison{Changes: []string{"甲", "乙"}}},
		"调查「耳机」重新查完了，要紧的都没变。":             {Status: research.StatusDone, PreviousID: 1, Compared: &research.Comparison{}},
		"调查「耳机」重新查完了，想听结论就跟我说。":           {Status: research.StatusDone, PreviousID: 1},
		"调查「耳机」重新查完了，可能不全，想听结论就跟我说。":      {Status: research.StatusPartial, PreviousID: 1, Compared: &research.Comparison{Changes: []string{"甲"}}},
		"调查「耳机」重新查的这次没查成，想知道怎么回事就问我。":     {Status: research.StatusFailed, PreviousID: 1},
	} {
		task.Question, task.Language = "耳机", "zh"
		if got := researchAnnouncement(phrases, task); got.Text != want {
			t.Errorf("%q，应是 %q", got.Text, want)
		}
	}
}

// 查完的那一条在 App 里看过了，就算告诉过了：任务板不再附「查完了，要听吗」；别的没看过的照旧附着。
func TestSeeingTheResearchMessageCountsAsTold(t *testing.T) {
	ctx, logger := t.Context(), slog.New(slog.DiscardHandler)
	conversations, err := conversationstore.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer conversations.Close()
	path := filepath.Join(t.TempDir(), "research.db")
	kit := toolingWith(t, func(settings *config.ServerSettings) { settings.ResearchDB = path })
	tasks, err := research.OpenTaskStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer tasks.Close()
	book := brain.NewConversationBook(conversations, brain.Options{}, logger)
	book.FindOutreachIn(conversations)
	kit.reach.Connect(book, conversations)
	defer kit.reach.Close()
	var ids []string
	for _, question := range []string{"除湿机", "电饭煲"} {
		task, err := tasks.Create(ctx, research.NewTask{Person: "主人", Question: question})
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := tasks.Finish(ctx, task.ID, research.StatusDone, "结论", nil, ""); err != nil || !ok {
			t.Fatal(ok, err)
		}
		message := outreach.ResearchMessage(task.ID)
		if err := book.PutOutreach(ctx, "主人", brain.OutreachMessage{Outreach: *message, Note: "附注", Text: "查完了"}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, message.ID)
	}
	board := func() string { return strings.Join(kit.research.Brief("主人").Lines, "\n") }
	if got := board(); !strings.Contains(got, "除湿机") || !strings.Contains(got, "电饭煲") {
		t.Fatalf("没看过的都附着：%q", got)
	}
	if err := kit.reach.Seen(ctx, "主人", ids[:1]); err != nil {
		t.Fatal(err)
	}
	if got := board(); strings.Contains(got, "除湿机") || !strings.Contains(got, "电饭煲") {
		t.Errorf("看过一条以后：%q", got)
	}
}

// 装配好以后，要紧的提醒等他应的几条路都接上了：本人在终端上说了话、那条日程删了、家里还没说先在手机上点了「知道了」。
func TestAnswersAreWired(t *testing.T) {
	ctx, logger := t.Context(), slog.New(slog.DiscardHandler)
	conversations, err := conversationstore.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer conversations.Close()
	kit := fullTooling(t)
	book := brain.NewConversationBook(conversations, brain.Options{}, logger)
	book.FindOutreachIn(conversations)
	kit.reach.Connect(book, conversations)
	defer kit.reach.Close()
	start := time.Now().Add(30 * time.Second).UTC().Truncate(time.Second)
	event, err := kit.calendar.Create(ctx, "主人", calendar.Input{Title: "赶车", Start: start, End: start, Alerts: []time.Duration{0}, AlertTerminal: true, Important: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	waiting := func(id string) string { // 等着他应的一条
		t.Helper()
		message := outreach.ReminderMessage(event.ID, 0, start)
		message.ID, message.Important = id, true
		if err := book.PutOutreach(ctx, "主人", brain.OutreachMessage{Outreach: *message, Note: "附注", Text: "赶车"}); err != nil {
			t.Fatal(err)
		}
		if err := conversations.AwaitOutreachAnswer(ctx, "主人", id, "speak", start.Add(time.Hour), start.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	answered := func(what, id string) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			if _, answered, err := conversations.OutreachStanding(ctx, "主人", id); err != nil || time.Now().After(deadline) {
				t.Fatal(what, "没算应过", err)
			} else if answered {
				return
			}
		}
	}
	id := waiting("r1")
	ears := braintest.NewVoice()
	session := brain.NewSession(brain.Components{Notices: kit.notices, Conversations: book, Streaming: ears, Synthesizer: silent{},
		NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) },
		Front:        brain.Agent{Model: braintest.NewModel(t, braintest.Say("好。"))}}, brain.Options{}, logger)
	defer session.Close()
	stream := braintest.Open(t, session, ears, realtimeproto.SessionUpdate{})
	braintest.Ask(t, session, stream, braintest.Utterance{Text: "知道了", Speaker: "主人", SpeakerChecked: true})
	answered("本人说了话", id)
	early := outreach.ReminderMessage(event.ID, 0, start).ID
	if err := kit.reach.Acknowledge(ctx, "主人", early); err != nil {
		t.Errorf("家里还没说的：%v", err)
	}
	answered("手机上先点了", early)
	id = waiting("r2")
	if err := kit.calendar.Delete(ctx, "主人", event.ID, calendar.Scope{Kind: calendar.ScopeAll}); err != nil {
		t.Fatal(err)
	}
	answered("日程删了", id)
}
