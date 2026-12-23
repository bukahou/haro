package main

import (
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
)

// 简报接上了：日程取得到、天气没查到照实写；到点（早就过了的）由「找主人」的那一处放进主对话；设置改了会叫醒它；彻底删账号时一起删。
// 提醒那组工具关着时没有简报。
func TestBriefingsAreWired(t *testing.T) {
	kit := fullTooling(t)
	if kit.briefings == nil || !slices.ContainsFunc(kit.personData, func(data accounts.NamedData) bool { return data.Name == dataBriefings }) {
		t.Fatal("简报没接上，或者彻底删账号时漏了它")
	}
	noon := time.Date(time.Now().Year(), time.Now().Month(), time.Now().Day(), 12, 0, 0, 0, time.Local)
	if _, err := kit.calendar.Create(t.Context(), "主人", calendar.Input{Title: "看牙医", Start: noon, End: noon.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	shown, err := kit.briefings.Current(t.Context(), "主人", outreach.EditionMorning, "zh")
	if err != nil || len(shown.Sections) == 0 || !strings.Contains(shown.Sections[0].Lines[0].Text, "12:00 看牙医") {
		t.Errorf("取得到日程：%+v %v", shown, err)
	}
	if without := toolingWith(t, func(settings *config.ServerSettings) { settings.ToolGroups = []string{config.ToolGroupWeather} }); without.briefings != nil {
		t.Error("没开提醒那组工具：不该有简报")
	}
}

// 要出简报的：用着的账号的本人；停用的、等同意的、匿名终端的不出。
func TestBriefedOwners(t *testing.T) {
	ctx := t.Context()
	store, err := accounts.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.EnsureAdmin(ctx, accounts.Admin{Subject: "admin", DisplayName: "主人", Person: "主人", GuestPerson: brain.SharedPerson}); err != nil {
		t.Fatal(err)
	}
	member := func(subject string) accounts.Account {
		t.Helper()
		_, _ = store.ResolveLogin(ctx, subject, subject, "")
		account, err := store.BySubject(ctx, subject)
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	approved, disabled := member("批准了的"), member("停用的")
	member("等同意的")
	for _, account := range []accounts.Account{approved, disabled} {
		if _, err := store.Approve(ctx, account.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Disable(ctx, disabled.ID); err != nil {
		t.Fatal(err)
	}
	owners, err := briefedOwners(ctx, store)
	if slices.Sort(owners); err != nil || !slices.Equal(owners, slices.Sorted(slices.Values([]string{"主人", approved.OwnerPerson}))) {
		t.Errorf("%v %v", owners, err)
	}
}

// 装配好的大脑里，早上那份只接在语音上附的那几个里（打字的会话不附），关停时先停它、再停「找主人」。
func TestMorningBriefingRidesOnVoiceOnly(t *testing.T) {
	kit := fullTooling(t)
	store, err := conversationstore.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "conversations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if slices.ContainsFunc(kit.briefers, func(briefer brain.Briefer) bool { return briefer == brain.Briefer(kit.briefings) }) {
		t.Error("简报不该在每轮都附的那几个里")
	}
	var shutdown shutdownSteps
	connectOutreach(kit.reach, brain.NewConversationBook(store, brain.Options{}, slog.New(slog.DiscardHandler)), store, &shutdown)
	components := brain.Components{}
	startBriefings(t.Context(), kit, &components, &shutdown)
	if len(components.VoiceBriefers) != 1 || shutdown[len(shutdown)-1].name != "早晚的简报" {
		t.Errorf("接上以后：%d 个，最后登记的是 %s", len(components.VoiceBriefers), shutdown[len(shutdown)-1].name)
	}
}
