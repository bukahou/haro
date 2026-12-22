package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/spending"
)

// databaseSettings 是 7 个库都用上的配置，库文件都在 dir 里。
func databaseSettings(dir string) config.ServerSettings {
	return config.ServerSettings{UsageDB: filepath.Join(dir, "usage.db"), ConversationsDB: filepath.Join(dir, "conversations.db"),
		NotesDB: filepath.Join(dir, "notes.db"), ResearchDB: filepath.Join(dir, "research.db"), AccountsDB: filepath.Join(dir, "accounts.db"),
		ExpensesDB: filepath.Join(dir, "expenses.db"), ConnectorsDB: filepath.Join(dir, "connectors.db"),
		AppPublicURL: "https://api.example.com", ConnectorKey: "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=", TavilyAPIKey: "test"}
}

// createDatabases 按 settings 建好 7 个库（只有表，没有内容）。
func createDatabases(t *testing.T, settings config.ServerSettings) {
	t.Helper()
	ctx := t.Context()
	closeAfter := func(store interface{ Close() error }, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	ledger, err := spending.OpenLedger(ctx, settings.UsageDB)
	closeAfter(ledger, err)
	conversations, err := conversationstore.OpenSQLite(ctx, settings.ConversationsDB)
	closeAfter(conversations, err)
	memories, err := notes.Open(ctx, settings.NotesDB)
	closeAfter(memories, err)
	tasks, err := research.OpenTaskStore(ctx, settings.ResearchDB)
	closeAfter(tasks, err)
	users, err := accounts.Open(ctx, settings.AccountsDB)
	closeAfter(users, err)
	books, err := expenses.OpenStore(ctx, settings.ExpensesDB)
	closeAfter(books, err)
	services, err := connectors.Open(ctx, connectors.Options{DB: settings.ConnectorsDB, Key: settings.ConnectorKeyBytes(), CallbackURL: "x"})
	closeAfter(services, err)
}

// fillNotes 往记事库里存一条（「别的库已经有数据」）。
func fillNotes(t *testing.T, settings config.ServerSettings) {
	t.Helper()
	store, err := notes.Open(t.Context(), settings.NotesDB)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Save(t.Context(), notes.NewNote{Person: "主人", Content: "不吃香菜", Source: notes.SourceOwner}); err != nil {
		t.Fatal(err)
	}
}

func fillLedger(t *testing.T, settings config.ServerSettings) {
	t.Helper()
	ledger, err := spending.OpenLedger(t.Context(), settings.UsageDB)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if err := ledger.Record(t.Context(), spending.Charge{At: time.Now(), Purpose: spending.PurposeSearch, Item: "tavily", Credits: 1,
		Cost: money.Amount{Micros: 1, Currency: money.USD}}); err != nil {
		t.Fatal(err)
	}
}

// checkDatabases 跑一次启动前的检查，返回写了什么警告和错误。
func checkDatabases(t *testing.T, settings config.ServerSettings) (string, error) {
	t.Helper()
	var log bytes.Buffer
	err := checkMissingDatabases(t.Context(), settings, slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn})))
	return log.String(), err
}

// 照常启动的几种：全新安装；第一次启动到一半断了（建了几个空库）；7 个库都在、都有数据（现在的线上）；没用上的库不管。
func TestDatabaseCheckLetsNormalStartsThrough(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, settings *config.ServerSettings){
		"全新安装": func(*testing.T, *config.ServerSettings) {},
		"第一次启动到一半断了": func(t *testing.T, settings *config.ServerSettings) {
			ledger, err := spending.OpenLedger(t.Context(), settings.UsageDB)
			if err != nil {
				t.Fatal(err)
			}
			ledger.Close()
		},
		"都在、有数据": func(t *testing.T, settings *config.ServerSettings) {
			createDatabases(t, *settings)
			fillNotes(t, *settings)
			fillLedger(t, *settings)
		},
		"没开 App 的接口、没开连接器": func(t *testing.T, settings *config.ServerSettings) {
			createDatabases(t, *settings)
			fillNotes(t, *settings)
			for _, path := range []string{settings.AccountsDB, settings.ConnectorsDB} {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			settings.AppPublicURL, settings.ConnectorKey = "", ""
		},
		"没设库（只在内存里）": func(_ *testing.T, settings *config.ServerSettings) { settings.UsageDB, settings.ResearchDB = "", "" },
	} {
		t.Run(name, func(t *testing.T) {
			settings := databaseSettings(t.TempDir())
			prepare(t, &settings)
			if log, err := checkDatabases(t, settings); err != nil || log != "" {
				t.Errorf("应照常启动、不出声：%v %s", err, log)
			}
		})
	}
}

// 别的库有数据、这个库却不见了（或是空文件）：警告里写明是哪个；花费、账号的不启动，设了开关才从空的开始。
func TestDatabaseCheckNoticesMissingDatabases(t *testing.T) {
	remove := func(path string) error { return os.Remove(path) }
	empty := func(path string) error { return os.Truncate(path, 0) }
	for name, c := range map[string]struct {
		path      func(config.ServerSettings) string
		lose      func(string) error
		essential bool
	}{
		"对话库没了":    {func(s config.ServerSettings) string { return s.ConversationsDB }, remove, false},
		"账目库空了":    {func(s config.ServerSettings) string { return s.ExpensesDB }, empty, false},
		"花费账本没了":   {func(s config.ServerSettings) string { return s.UsageDB }, remove, true},
		"花费账本是空文件": {func(s config.ServerSettings) string { return s.UsageDB }, empty, true},
		"账号库没了":    {func(s config.ServerSettings) string { return s.AccountsDB }, remove, true},
	} {
		t.Run(name, func(t *testing.T) {
			settings := databaseSettings(t.TempDir())
			createDatabases(t, settings)
			fillNotes(t, settings)
			lost := c.path(settings)
			if err := c.lose(lost); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(lost+".replaced-20261222-120000", []byte("x"), 0o600); err != nil { // 还原换到一半留下的
				t.Fatal(err)
			}
			log, err := checkDatabases(t, settings)
			if c.essential != (err != nil) {
				t.Errorf("该不该拦住：%v，得到 %v", c.essential, err)
			}
			said := log
			if err != nil {
				said += err.Error()
			}
			if !strings.Contains(said, lost) || !strings.Contains(said, lost+".replaced-20261222-120000") {
				t.Errorf("应写明 %s 不见了、旁边有什么：%s", lost, said)
			}
			settings.CreateMissingDatabases = true
			if log, err := checkDatabases(t, settings); err != nil || !strings.Contains(log, lost) {
				t.Errorf("设了开关：照样启动、留一条警告：%v %s", err, log)
			}
		})
	}
}

// 剩下的库坏了、读不了：说不清有没有数据，当成有。
func TestDatabaseCheckTreatsUnreadableAsData(t *testing.T) {
	dir := t.TempDir()
	settings := databaseSettings(dir)
	brokenDatabase(t, dir, "notes.db")
	if _, err := checkDatabases(t, settings); err == nil {
		t.Error("花费账本不见了，应不启动")
	}
}
