package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorybook"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
)

// pageDesk 记下收到的，照给的交回。
type pageDesk struct {
	person, thread string
	count          int
	at             time.Time
	err            error
}

func (d *pageDesk) Highlights(_ context.Context, person string) ([]memorybook.Item, int, int, error) {
	d.person = person
	return []memorybook.Item{{Text: "对花生过敏", Topic: memorytopic.You, Origin: memorybook.OriginOwner}, {Text: "在学潜水", Topic: memorytopic.Recent, Origin: memorybook.OriginHaro}}, 23, 2, nil
}

func (d *pageDesk) SkipRecent(_ context.Context, person, thread string, count int, at time.Time) (memorybook.Skipped, error) {
	d.person, d.thread, d.count, d.at = person, thread, count, at
	return memorybook.Skipped{Seqs: []int64{1, 2}, Removed: []memorybook.Item{{Text: "在学潜水"}}}, d.err
}

// recordingDesk 是只记下 Remember 收到什么的记忆。
type recordingDesk struct {
	MemoryDesk
	input memory.Input
	err   error
}

func (d *recordingDesk) Remember(_ context.Context, _ string, input memory.Input) (memory.Outcome, error) {
	d.input = input
	return memory.Outcome{Note: notes.Note{ID: 1, Content: input.Content}}, d.err
}

// 「你记得我什么」只给认出是本人的：带上记忆页的入口；聊天里和家里的说法不一样。「刚才那段别记」把这一轮在哪条对话、什么时候说的带上，几轮要说清。
func TestMemoryPageTools(t *testing.T) {
	page, desk := &pageDesk{}, &recordingDesk{}
	box, err := NewToolbox(t.Context(), quietLogger, MemoryTools(desk, page, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	var cards []brain.Card
	home := brain.CollectCards(ownerTurn(), func(card brain.Card) { cards = append(cards, card) })
	shown, err := callJSONWith[showMemoryOutput](t, home, box, ShowMemoryTool, nil)
	if err != nil || page.person != "主人" || len(shown.Memories) != 2 || shown.Total != 23 || shown.NotSeenYet != 2 || !shown.Memories[1].NotedByYou || shown.Memories[0].Group != "you" ||
		!strings.Contains(shown.Note, "App 的记忆页") || len(cards) != 1 || cards[0].Kind != brain.CardMemory {
		t.Errorf("%+v %v %+v", shown, err, cards)
	}
	page.person = ""
	if _, err := callJSONWith[showMemoryOutput](t, brain.WithSpeaker(t.Context(), "主人"), box, ShowMemoryTool, nil); !errors.Is(err, brain.ErrNoRetry) || page.person != "" {
		t.Errorf("没认出是本人的不给：%v", err)
	}
	at := time.Date(2026, 12, 24, 3, 0, 5, 0, time.UTC)
	turn := brain.WithTurnPlace(ownerTurn(), brain.TurnPlace{Thread: "t1", At: at})
	skipped, err := callJSONWith[skipTurnsOutput](t, turn, box, SkipTurnsTool, map[string]any{"turns": 3})
	if err != nil || page.thread != "t1" || page.count != 3 || !page.at.Equal(at) || skipped.Turns != 2 || !slices.Equal(skipped.Removed, []string{"在学潜水"}) {
		t.Errorf("%+v %v %+v", skipped, err, page)
	}
	for _, turns := range []int{0, 11, -1} {
		if _, err := callJSONWith[skipTurnsOutput](t, turn, box, SkipTurnsTool, map[string]any{"turns": turns}); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%d 轮：%v", turns, err)
		}
	}
	page.err = memorybook.ErrUnavailable
	if _, err := callJSONWith[skipTurnsOutput](t, turn, box, SkipTurnsTool, map[string]any{"turns": 1}); !errors.Is(err, brain.ErrNoRetry) {
		t.Errorf("没开对话记录：%v", err)
	}
	// 记的时候：分组写错的不拦着，记下是哪一轮说的；关了自动记的不算出错，叫模型别提
	if saved, err := callJSONWith[savedMemoryOutput](t, turn, box, RememberTool, map[string]any{"content": "在学潜水", "source": "model", "group": "recent"}); err != nil || !saved.Saved ||
		desk.input.Topic != memorytopic.Recent || desk.input.SaidIn != "t1" || !desk.input.SaidAt.Equal(at) {
		t.Errorf("%+v %v %+v", saved, err, desk.input)
	}
	if _, err := callJSONWith[savedMemoryOutput](t, turn, box, RememberTool, map[string]any{"content": "x", "source": "model", "group": "爱好"}); err != nil || desk.input.Topic != "" {
		t.Errorf("分组写错的：%v %+v", err, desk.input)
	}
	desk.err = memory.ErrAutoOff
	if saved, err := callJSONWith[savedMemoryOutput](t, turn, box, RememberTool, map[string]any{"content": "在学潜水", "source": "model"}); err != nil || saved.Saved || !strings.Contains(saved.Note, "关了自动记") {
		t.Errorf("关了自动记：%+v %v", saved, err)
	}
}
