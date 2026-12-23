package main

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/household"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/research"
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
	if list, err := store.OutreachMessages(ctx, "主人", 0, true, 5); err != nil || len(list) != 1 || list[0].Target.ID != "7" {
		t.Errorf("对话库里：%+v %v", list, err)
	}
	shutdown.run(logger)
	if kit.reach.Announce(announcement) {
		t.Error("关了以后不再收")
	}
}
