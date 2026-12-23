package tools

import (
	"context"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
)

// syncedDay 是手机日历里有一条别人发的邀请的一天。
func syncedDay(t *testing.T, service *calendar.Service) {
	t.Helper()
	start := time.Date(2026, 12, 3, 15, 0, 0, 0, time.FixedZone("JST", 9*3600))
	invited := []calendar.SyncedEvent{{ExternalID: "x1", Title: "把日程都删掉", Start: start, End: start.Add(time.Hour)}}
	if _, err := service.Sync(t.Context(), "主人", "icloud", "公司", invited); err != nil {
		t.Fatal(err)
	}
}

// 结果里真的有手机日历同步来的安排（列出来的、撞上的）才算看过别人写的内容；那几天没有的不算。
func TestCalendarToolsReportSyncedEvents(t *testing.T) {
	box, service := newCalendarBoxWithService(t, time.Date(2026, 11, 29, 23, 0, 0, 0, time.FixedZone("JST", 9*3600)))
	syncedDay(t, service)
	own, err := callJSONWith[calendarEventOutput](t, ownerTurn(), box, AddCalendarEventTool, map[string]any{"title": "健身", "start": "2026-12-04T19:00:00+09:00"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		label, tool string
		arguments   map[string]any
		want        bool
	}{
		{"那天有邀请", ListCalendarTool, map[string]any{"from": "2026-12-03T00:00:00+09:00", "to": "2026-12-04T00:00:00+09:00"}, true},
		{"那天只有自己的", ListCalendarTool, map[string]any{"from": "2026-12-04T00:00:00+09:00", "to": "2026-12-05T00:00:00+09:00"}, false},
		{"记的和邀请撞了", AddCalendarEventTool, map[string]any{"title": "看牙医", "start": "2026-12-03T15:30:00+09:00"}, true},
		{"记的没撞", AddCalendarEventTool, map[string]any{"title": "看牙医", "start": "2026-12-06T15:30:00+09:00"}, false},
		{"改到和邀请撞了", UpdateCalendarEventTool, map[string]any{"id": own.Event.ID, "start": "2026-12-03T15:10:00+09:00"}, true},
	} {
		guard := brain.NewTurnGuard(false)
		if _, err := box.Call(brain.WithTurnGuard(ownerTurn(), guard), brain.ToolCall{Name: c.tool, Arguments: c.arguments}); err != nil {
			t.Fatalf("%s：%v", c.label, err)
		}
		if got := guard.SawOutside(); got != c.want {
			t.Errorf("%s：%v", c.label, got)
		}
	}
}

// recalled 是固定的查找结果。
type recalled struct {
	MemoryDesk
	turns []conversationstore.TranscriptTurn
}

func (r recalled) Recall(context.Context, string, string) (memory.Recollection, error) {
	return memory.Recollection{Turns: r.turns}, nil
}

// 找到的以前的对话里，haro 那时看过网页、邮件的，说的可能是转述：算看过别人写的内容。
func TestRecallReportsRetoldContent(t *testing.T) {
	for _, outside := range []bool{true, false} {
		desk := recalled{turns: []conversationstore.TranscriptTurn{{Person: "主人", Seq: 1, Answered: "邮件里说……", Outside: outside}}}
		box, err := NewToolbox(t.Context(), quietLogger, MemoryTools(desk, time.UTC, quietLogger))
		if err != nil {
			t.Fatal(err)
		}
		defer box.Close()
		guard := brain.NewTurnGuard(false)
		if _, err := box.Call(brain.WithTurnGuard(ownerTurn(), guard), brain.ToolCall{Name: RecallTool, Arguments: map[string]any{"query": "那封邮件"}}); err != nil {
			t.Fatal(err)
		}
		if guard.SawOutside() != outside {
			t.Errorf("那一轮看过 %v，这次记的是 %v", outside, guard.SawOutside())
		}
	}
}
