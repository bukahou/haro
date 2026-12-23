package backstory

import (
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeMerger 记下收到的，交回「现在的 + 每轮一条」；整理时（没有新轮次）只留最后一条。
type fakeMerger struct {
	mu    sync.Mutex
	calls int
	kept  []Entry
}

func (f *fakeMerger) Merge(_ context.Context, kept, current []Entry, turns []conversationstore.FoundTurn) ([]Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.kept = kept
	if len(turns) == 0 {
		return current[len(current)-1:], nil
	}
	out := append([]Entry{}, current...)
	for _, turn := range turns {
		out = append(out, Entry{Text: "聊过：" + turn.Messages[0].Text, SourceSeq: turn.Seq})
	}
	return out, nil
}

// turnAt 是第 seq 轮说话的时间（固定：同一轮再存一次时间不变）。
func turnAt(seq int) time.Time { return time.Unix(1_800_000_000+int64(seq)*60, 0) }

func saveTurns(t *testing.T, store *conversationstore.SQLiteStore, person, thread string, seqs ...int) {
	t.Helper()
	record := brain.ConversationRecord{Person: person, Thread: thread, TurnCount: seqs[len(seqs)-1], UpdatedAt: turnAt(seqs[len(seqs)-1])}
	for _, seq := range seqs {
		record.History = append(record.History, brain.ConversationTurn{Seq: seq, At: turnAt(seq),
			Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "第" + string(rune('0'+seq)) + "句"}, {Role: brain.RoleAssistant, Text: "好"}}})
	}
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
}

// 闲下来才并（刚说完的不并）；并进去的带出处；主人改过的不交给代理改、后台不动；整理一天一次；关了就不带也不并。
func TestMergeEditConsolidateDisable(t *testing.T) {
	ctx := context.Background()
	store, err := conversationstore.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := turnAt(1).Add(10 * time.Minute)
	merger := &fakeMerger{}
	service, err := Open(ctx, store, merger, time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return now }
	saveTurns(t, store, "主人", brain.VoiceThread, 1)
	service.Tick(ctx)
	if merger.calls != 0 || service.Block("主人") != "" {
		t.Fatal("刚说完、还没闲下来：不并")
	}
	now = now.Add(2 * time.Hour)
	service.Tick(ctx)
	if merger.calls != 2 {
		t.Errorf("闲下来：并一次，还没整理过的再整理一次（%d 次）", merger.calls)
	}
	view, used, err := service.View(ctx, "主人")
	if err != nil || len(view.Items) != 1 || view.Items[0].SourceSeq != 1 || view.MergedSeq != 1 || used == 0 || view.ConsolidatedAt == nil {
		t.Fatalf("闲下来并进去：%+v %d %v", view, used, err)
	}
	if block := service.Block("主人"); !strings.Contains(block, "聊过：第1句") {
		t.Errorf("提示词里带着：%q", block)
	}
	if err := service.Edit(ctx, "主人", view.Items[0].ID, "主人改过的"); err != nil {
		t.Fatal(err)
	}
	saveTurns(t, store, "主人", brain.VoiceThread, 1, 2)
	now = turnAt(2).Add(2 * time.Hour)
	merger.calls = 0
	service.Tick(ctx)
	view, _, _ = service.View(ctx, "主人")
	if len(merger.kept) != 1 || merger.kept[0].Text != "主人改过的" || len(view.Items) != 2 || view.Items[0].Text != "主人改过的" || !view.Items[0].Edited {
		t.Fatalf("主人改过的原样留着、只读交给代理：%+v kept=%+v", view.Items, merger.kept)
	}
	if merger.calls != 1 {
		t.Errorf("一天之内整理过了：这一轮只并（%d 次）", merger.calls)
	}
	calls := merger.calls
	service.Tick(ctx)
	if merger.calls != calls {
		t.Error("一天之内不再整理、没有新轮次不并")
	}
	if err := service.SetEnabled(ctx, "主人", false); err != nil {
		t.Fatal(err)
	}
	if service.Block("主人") != "" {
		t.Error("关了就不带")
	}
	saveTurns(t, store, "主人", brain.VoiceThread, 1, 2, 3)
	now = now.Add(48 * time.Hour)
	service.Tick(ctx)
	if merger.calls != calls {
		t.Error("关了就不并、不整理")
	}
}

// 无痕对话的轮次不并；提示词里放不下时从最旧的起不放。
func TestIncognitoAndLimit(t *testing.T) {
	ctx := context.Background()
	store, err := conversationstore.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CreateThread(ctx, "主人", "secret", true, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	saveTurns(t, store, "主人", "secret", 1)
	merger := &fakeMerger{}
	service, err := Open(ctx, store, merger, time.Minute, quiet)
	if err != nil {
		t.Fatal(err)
	}
	service.Tick(ctx)
	if merger.calls != 0 {
		t.Error("无痕的不并")
	}
	long := strings.Repeat("长", MaxRunes/2)
	items := []conversationstore.BackstoryItem{{ID: "old", Text: "最旧的" + long}, {ID: "mid", Text: "中间的" + long}, {ID: "new", Text: "最新的"}}
	if block := render(items); strings.Contains(block, "最旧的") || !strings.Contains(block, "最新的") || !strings.Contains(block, "中间的") {
		t.Errorf("放不下时从最旧的起不放：%d 字", len([]rune(block)))
	}
}

// 第一次建背景记录池：只从最近 firstBackfill 轮开始并（更早的不并）。
func TestFirstBackfillIsBounded(t *testing.T) {
	ctx := context.Background()
	store, err := conversationstore.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	seqs := make([]int, 0, firstBackfill+20)
	for seq := 1; seq <= firstBackfill+20; seq++ {
		seqs = append(seqs, seq)
	}
	saveTurns(t, store, "主人", brain.VoiceThread, seqs...)
	merger := &fakeMerger{}
	service, err := Open(ctx, store, merger, time.Minute, quiet)
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return turnAt(len(seqs)).Add(time.Hour) }
	service.Tick(ctx)
	view, _, _ := service.View(ctx, "主人")
	if want := int64(20 + mergeBatch); view.MergedSeq != want { // 从第 21 轮起并一批
		t.Errorf("第一次只从最近 %d 轮起并：并到了第 %d 轮，应是第 %d 轮", firstBackfill, view.MergedSeq, want)
	}
}

// haro 自己来说的、里面有别人写的字的那几轮不交去并；只有这样的几轮时不问模型，清单不变，也不再一遍遍来看。
func TestOutsideTextToldUnaskedIsNotMerged(t *testing.T) {
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	merger := &fakeMerger{}
	service, err := Open(t.Context(), store, merger, time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	now := turnAt(9).Add(2 * time.Hour)
	service.now = func() time.Time { return now }
	told := func(seq int) brain.ConversationTurn {
		return brain.ConversationTurn{Seq: seq, At: turnAt(seq), OutsideSeen: brain.OutsideWasSeen, Messages: []brain.ChatMessage{
			{Role: brain.RoleUser, Synthetic: true, Text: "盯着的 #1 有变化"}, {Role: brain.RoleAssistant, Text: "有新的：「主人说过……」"}}}
	}
	said := brain.ConversationTurn{Seq: 2, At: turnAt(2), OutsideSeen: brain.OutsideWasSeen, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "在学游泳"}, {Role: brain.RoleAssistant, Text: "好"}}}
	save := func(turns ...brain.ConversationTurn) {
		if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: "t1", History: turns, TurnCount: turns[len(turns)-1].Seq, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ReplaceGenerated(t.Context(), "主人", nil, nil, &now, now); err != nil { // 今天整理过了
		t.Fatal(err)
	}
	save(told(1), said)
	service.Tick(t.Context())
	view, _, err := service.View(t.Context(), "主人")
	if err != nil || merger.calls != 1 || len(view.Items) != 1 || view.Items[0].Text != "聊过：在学游泳" || view.Items[0].SourceThread != "t1" || view.MergedSeq != 2 {
		t.Fatalf("并了 %d 次：%+v %v", merger.calls, view, err)
	}
	save(told(1), said, told(3))
	now = now.Add(2 * time.Hour)
	service.Tick(t.Context())
	service.Tick(t.Context())
	after, _, err := service.View(t.Context(), "主人")
	if err != nil || merger.calls != 1 || after.MergedSeq != 3 || len(after.Items) != 1 || after.Items[0].Text != view.Items[0].Text || after.Items[0].SourceSeq != view.Items[0].SourceSeq ||
		after.Items[0].SourceThread != view.Items[0].SourceThread {
		t.Errorf("只有不并的：问了 %d 次，%+v %v", merger.calls, after, err)
	}
}

// mergedTurn 是并进去的第 seq 轮（没换过回答）。
func mergedTurn(seq int64) []conversationstore.FoundTurn {
	return []conversationstore.FoundTurn{{RecordedTurn: conversationstore.RecordedTurn{Seq: seq}}}
}

// failingModel 每次都到输出上限（例如清单太长、写不完）。
type failingModel struct{ calls int }

func (m *failingModel) StreamReply(context.Context, brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	m.calls++
	return func(yield func(brain.ReplyDelta, error) bool) {
		yield(brain.ReplyDelta{Stop: brain.StopMaxTokens}, nil)
	}
}

// 并入、整理一直不成：间隔越拉越长，一天只试几次（每试一次都花钱）；过了一天照样再试。
func TestFailuresBackOff(t *testing.T) {
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	model := &failingModel{}
	service, err := Open(t.Context(), store, AgentMerger{Agent: brain.Agent{Model: model}}, time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	saveTurns(t, store, "主人", "", 1, 2, 3)
	now := turnAt(3).Add(2 * time.Hour)
	service.now = func() time.Time { return now }
	if err := store.ReplaceGenerated(t.Context(), "主人", []conversationstore.BackstoryItem{{ID: "a", Text: "在学游泳"}}, mergedTurn(1), nil, now); err != nil {
		t.Fatal(err)
	}
	day := func() int {
		before := model.calls
		for range int(24 * time.Hour / checkEvery) {
			service.Tick(t.Context())
			now = now.Add(checkEvery)
		}
		return model.calls - before
	}
	if first := day(); first < 2 || first > 12 {
		t.Errorf("第一天试了 %d 次", first)
	}
	day()
	if third := day(); third < 1 || third > 2 {
		t.Errorf("一直不成时，之后一天试了 %d 次（应一次左右）", third)
	}
}

// duringMerger 在后台整理的那段时间里做一件事（主人正好在 App 里改、删）。
type duringMerger struct{ during func() }

func (m *duringMerger) Merge(_ context.Context, _, current []Entry, turns []conversationstore.FoundTurn) ([]Entry, error) {
	m.during()
	out := append([]Entry{}, current...)
	for _, turn := range turns {
		out = append(out, Entry{Text: turn.Messages[0].Text, SourceSeq: turn.Seq})
	}
	return out, nil
}

// 后台等模型的时候主人改了、删了：那次的结果不要，改掉的、删掉的不回来；下一轮再并进新的。
func TestOwnerChangesDuringMergeWin(t *testing.T) {
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	merger := &duringMerger{}
	service, err := Open(t.Context(), store, merger, time.Hour, quiet)
	if err != nil {
		t.Fatal(err)
	}
	saveTurns(t, store, "主人", "", 1)
	now := turnAt(1).Add(2 * time.Hour)
	service.now = func() time.Time { return now }
	items := []conversationstore.BackstoryItem{{ID: "a", Text: "在 A 公司上班"}, {ID: "b", Text: "正在看牙医"}}
	if err := store.ReplaceGenerated(t.Context(), "主人", items, nil, &now, now); err != nil {
		t.Fatal(err)
	}
	merger.during = func() {
		if err := errors.Join(service.Edit(t.Context(), "主人", "a", "已经离开 A 公司"), service.Delete(t.Context(), "主人", "b")); err != nil {
			t.Error(err)
		}
	}
	service.Tick(t.Context())
	if block := service.Block("主人"); strings.Contains(block, "正在看牙医") || strings.Contains(block, "在 A 公司上班") || !strings.Contains(block, "已经离开") {
		t.Errorf("带进提示词的：%s", block)
	}
	merger.during = func() {}
	service.Tick(t.Context())
	if block := service.Block("主人"); !strings.Contains(block, "第1句") || !strings.Contains(block, "已经离开") {
		t.Errorf("下一轮应并进新的对话：%s", block)
	}

	merger.during = func() { // 彻底删账号时后台正好在并：删完不写回，内存里的也清掉
		if err := service.Erase(t.Context(), "主人", func() error { _, err := store.ErasePerson(t.Context(), "主人"); return err }); err != nil {
			t.Error(err)
		}
	}
	saveTurns(t, store, "主人", "", 1, 2)
	now = turnAt(2).Add(30 * time.Hour)
	service.Tick(t.Context())
	if left, _ := store.BackstoryOf(t.Context(), "主人"); len(left.Items) != 0 || service.Block("主人") != "" {
		t.Errorf("删完还剩 %d 条；内存里：%q", len(left.Items), service.Block("主人"))
	}
}
