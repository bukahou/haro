package main

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/tools"
)

// brokenDatabase 在 dir 里放一个坏了的库文件（旁边有一份升级前的备份），返回它的路径。
func brokenDatabase(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	for file, content := range map[string]string{path: "这不是一个数据库" + strings.Repeat("坏", 4096), path + ".before-schema-v1": "备份"} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// 会单独关掉的每一块都有给人看的名字。
func TestEveryClosableFeatureHasALabel(t *testing.T) {
	for _, feature := range appapi.UnavailableFeatures {
		if featureLabels[feature] == "" {
			t.Errorf("%s 没有名字", feature)
		}
	}
	if len(featureLabels) != len(appapi.UnavailableFeatures) {
		t.Errorf("有名字的 %d 块，会关掉的 %d 块", len(featureLabels), len(appapi.UnavailableFeatures))
	}
}

// 连接器、调查、账目的库坏了：只关掉那一块，别的照常；它的工具不给模型，情况说明里告诉模型用不了；坏文件原样留着；
// 日志写明是哪个文件、有哪些备份。
func TestBrokenOptionalDatabasesOnlyCloseTheirFeature(t *testing.T) {
	dir := t.TempDir()
	broken := map[appapi.UnavailableFeature]string{
		appapi.UnavailableFeatureConnectors: brokenDatabase(t, dir, "connectors.db"),
		appapi.UnavailableFeatureResearch:   brokenDatabase(t, dir, "research.db"),
		appapi.UnavailableFeatureExpenses:   brokenDatabase(t, dir, "expenses.db"),
	}
	before := map[string]string{}
	for _, path := range broken {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = string(content)
	}
	var log bytes.Buffer
	kit, err := buildTestTooling(t, func(settings *config.ServerSettings) {
		settings.ConnectorsDB, settings.ResearchDB, settings.ExpensesDB = broken[appapi.UnavailableFeatureConnectors],
			broken[appapi.UnavailableFeatureResearch], broken[appapi.UnavailableFeatureExpenses]
		settings.ConnectorKey = "MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE="
		settings.AppPublicURL = "https://api.example.com"
	}, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatalf("应照样起得来：%v", err)
	}
	if kit.expenses != nil || kit.research != nil || kit.connectors != nil || connectorTools(kit.connectors) != nil {
		t.Error("关掉的几块应是空的")
	}
	for feature, path := range broken {
		if !slices.Contains(kit.closed, feature) {
			t.Errorf("没记下 %s 关掉了：%v", feature, kit.closed)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != before[path] {
			t.Errorf("坏文件 %s 被动过了（%v）", path, err)
		}
		if text := log.String(); !strings.Contains(text, path) || !strings.Contains(text, path+".before-schema-v1") {
			t.Errorf("日志应写明 %s 和它的备份：%s", path, text)
		}
	}
	names := offeredToolNames(kit)
	for _, spec := range names {
		if slices.Contains([]string{tools.AddExpenseTool, tools.FindExpensesTool, "start_research"}, spec) {
			t.Errorf("用不了的工具 %s 不该给模型", spec)
		}
	}
	if !slices.Contains(names, tools.WeatherTool) || kit.memory == nil || kit.calendar == nil {
		t.Errorf("别的应照常：%v", names)
	}
	var lines []string
	for _, briefer := range kit.briefers {
		lines = append(lines, briefer.Brief("主人").Lines...)
	}
	for _, name := range []string{"连接器", "后台调查", "记账"} {
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, name) }) {
			t.Errorf("情况说明里应写明「%s」用不了：%v", name, lines)
		}
	}
	// 彻底删账号：关掉的那几块里还有他的数据，删不了要报错（账号留着，下次再删）
	for _, name := range []string{dataConnectors, dataResearch, dataExpenses} {
		refused := false
		for _, place := range kit.personData {
			refused = refused || place.Name == name && errors.Is(place.Data.ErasePerson(t.Context(), "account:a1"), accounts.ErrPlaceClosed)
		}
		if !refused {
			t.Errorf("%s 删不了，应报错", name)
		}
	}
}

// 记事（日程、提醒也在里面）的库坏了照旧不启动，坏文件原样留着。
func TestBrokenNotesDatabaseStopsStartup(t *testing.T) {
	path := brokenDatabase(t, t.TempDir(), "notes.db")
	before, _ := os.ReadFile(path)
	if _, err := buildTestTooling(t, func(settings *config.ServerSettings) { settings.NotesDB = path }, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("记事的库坏了应不启动")
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Errorf("坏文件被动过了（%v）", err)
	}
}
