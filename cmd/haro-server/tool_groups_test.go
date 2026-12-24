package main

import (
	"slices"
	"testing"

	"github.com/bukahou/haro/internal/config"
)

func offeredToolNames(kit tooling) []string {
	if kit.toolbox == nil {
		return nil
	}
	var names []string
	for _, spec := range kit.toolbox.Specs() {
		names = append(names, spec.Name)
	}
	return names
}

// HARO_TOOLS 只列出的组才装：只开天气时没有记事、提醒、搜索、调查的工具（也不用记事库）。
func TestToolGroupsSelectBuiltins(t *testing.T) {
	all := offeredToolNames(fullTooling(t))
	weatherOnly := offeredToolNames(toolingWith(t, func(s *config.ServerSettings) {
		s.ToolGroups, s.NotesDB = []string{config.ToolGroupWeather}, ""
	}))
	if len(weatherOnly) == 0 || len(weatherOnly) >= len(all) {
		t.Fatalf("只开天气：%v（全开：%v）", weatherOnly, all)
	}
	for _, name := range weatherOnly {
		if !slices.Contains(all, name) {
			t.Errorf("只开天气时多出了 %s", name)
		}
	}
	if slices.Contains(weatherOnly, "web_search") || slices.Contains(weatherOnly, "remember") || slices.Contains(weatherOnly, "add_expense") {
		t.Errorf("只开天气时不该有搜索、记事、记账：%v", weatherOnly)
	}
	if !slices.Contains(all, "add_expense") {
		t.Errorf("全开、设了记账的库时要有语音记账：%v", all)
	}
	if noBooks := offeredToolNames(toolingWith(t, func(s *config.ServerSettings) { s.ExpensesDB = "" })); slices.Contains(noBooks, "add_expense") {
		t.Errorf("没设记账的库时不该有语音记账：%v", noBooks)
	}
	// 起草邮件、看服务说的事不归 HARO_TOOLS 管，各跟着连接器、通知入口的开关
	if kit := toolingWith(t, func(s *config.ServerSettings) {
		s.ToolGroups, s.ConnectorGmailSend, s.NotifyListen = []string{config.ToolGroupsNone}, false, ""
	}); kit.toolbox != nil {
		t.Errorf("none = 一个工具都没有：%v", offeredToolNames(kit))
	}
}
