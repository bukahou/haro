package memorybook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/retention"
)

var quiet = slog.New(slog.DiscardHandler)

const (
	owner = "主人"
	month = 30 * 24 * time.Hour
)

// desk 是记忆页连着真的两个库；钟能拨。
type desk struct {
	*Book
	t      *testing.T
	keeper *memory.Keeper
	pool   *backstory.Service
	store  *conversationstore.SQLiteStore
	tidier *fakeTidier
	clock  time.Time
}

type fakeTidier struct {
	sorted, combined [][]string
	topics           map[int]memorytopic.Topic
	combinations     []Combination
	err              error
}

func (f *fakeTidier) Sort(_ context.Context, items []string) (map[int]memorytopic.Topic, error) {
	f.sorted = append(f.sorted, items)
	return f.topics, f.err
}

func (f *fakeTidier) Combine(_ context.Context, items []string) ([]Combination, error) {
	f.combined = append(f.combined, items)
	return f.combinations, f.err
}

func newDesk(t *testing.T) *desk {
	t.Helper()
	d := &desk{t: t, clock: time.Now().Truncate(time.Second), tidier: &fakeTidier{}}
	now := func() time.Time { return d.clock }
	kept := retention.NewWindow(month, 0, now)
	remembered, err := notes.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "notes.db"), notes.WithRetention(kept), notes.WithClock(now),
		notes.WithHousehold(func(person string) bool { return person == owner }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remembered.Close() })
	if d.store, err = conversationstore.OpenSQLite(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.store.Close() })
	if d.pool, err = backstory.Open(t.Context(), d.store, nil, time.Hour, quiet); err != nil {
		t.Fatal(err)
	}
	d.pool.KeepRemovedFor(kept)
	d.keeper = memory.NewKeeper(remembered, nil, nil, 200, quiet)
	d.keeper.UseAutoMemory(d.pool.AutoMemory)
	d.Book = NewBook(Options{Notes: d.keeper, Background: d.pool, Conversations: d.store, Tidier: d.tidier, Retention: kept, Now: now, Logger: quiet})
	return d
}

func (d *desk) must(err error) {
	d.t.Helper()
	if err != nil {
		d.t.Fatal(err)
	}
}

func (d *desk) remember(input memory.Input) Item {
	d.t.Helper()
	input.Source = max(input.Source, notes.SourceModel)
	if input.Carry == "" {
		input.Carry = memory.CarryNone
	}
	outcome, err := d.keeper.Remember(d.t.Context(), owner, input)
	d.must(err)
	return ofNote(outcome.Note)
}

// say 在一条对话里说几轮，返回各轮说话的时间。
func (d *desk) say(thread string, seqs ...int) []time.Time {
	d.t.Helper()
	record, _, err := d.store.LoadConversation(owner, thread)
	d.must(err)
	record.Person, record.Thread, record.UpdatedAt = owner, thread, d.clock
	var at []time.Time
	for _, seq := range seqs {
		said := time.Unix(1_790_000_000+int64(seq)*60, 0).UTC()
		at = append(at, said)
		record.TurnCount = seq
		record.History = append(record.History, brain.ConversationTurn{Seq: seq, At: said, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: fmt.Sprint("第", seq, "句")}, {Role: brain.RoleAssistant, Text: "好"}}})
	}
	d.must(d.store.SaveConversation(record))
	return at
}

func (d *desk) background(items ...conversationstore.BackstoryItem) {
	d.t.Helper()
	d.must(d.store.ReplaceGenerated(d.t.Context(), owner, items, nil, nil, d.clock))
	d.must(d.pool.Refresh(d.t.Context(), owner))
}

func (d *desk) page() Page {
	d.t.Helper()
	page, err := d.Page(d.t.Context(), owner)
	d.must(err)
	return page
}

func textsOf(items []Item) (texts []string) {
	for _, item := range items {
		texts = append(texts, item.Text)
	}
	return texts
}

func (d *desk) group(topic memorytopic.Topic) []Item {
	d.t.Helper()
	page := d.page()
	if len(page.Groups) != len(memorytopic.All) {
		d.t.Fatalf("应有五组：%+v", page.Groups)
	}
	return page.Groups[slices.Index(memorytopic.All, topic)].Items
}

// 两处来的合在一起，按组分；写明谁记的、哪条对话的哪一轮说的；对话删了的不写出处。别的账号看不到。
func TestPageGathersBoth(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	_, err := d.store.CreateThread(ctx, owner, "t1", false, d.clock)
	d.must(err)
	d.must(d.store.SetThreadTitle(ctx, owner, "t1", "周末去哪"))
	swim, voice := d.say("t1", 1, 2), d.say(brain.VoiceThread, 3)
	d.remember(memory.Input{Content: "对花生过敏", Source: notes.SourceOwner, Carry: memory.CarryEssential, Topic: memorytopic.You, SaidIn: brain.VoiceThread, SaidAt: voice[0]})
	d.clock = d.clock.Add(time.Minute)
	d.remember(memory.Input{Content: "生日在五月", Topic: memorytopic.You, SaidIn: "t1", SaidAt: swim[1]})
	d.remember(memory.Input{Content: "没分组的"})
	d.background(conversationstore.BackstoryItem{ID: "b1", Text: "在学潜水", Topic: memorytopic.Recent, Sources: []conversationstore.TurnKey{{Thread: "t1", Seq: 1}, {Thread: "t1", Seq: 2}}})
	you := d.group(memorytopic.You)
	if !slices.Equal(textsOf(you), []string{"对花生过敏", "生日在五月"}) || you[0].Origin != OriginOwner || you[0].New || you[1].Origin != OriginHaro || !you[1].New {
		t.Fatalf("你：%+v", you)
	}
	if said := you[1].Said; said == nil || *said != (Place{Thread: "t1", Seq: 2, At: swim[1], Title: "周末去哪"}) || you[0].Said == nil || you[0].Said.Seq != 3 {
		t.Errorf("出处：%+v %+v", you[0].Said, you[1].Said)
	}
	recent := d.group(memorytopic.Recent)
	if len(recent) != 1 || recent[0].Said == nil || recent[0].Said.Seq != 2 || recent[0].Carry != CarryAlways {
		t.Errorf("最近在忙：%+v", recent)
	}
	if kept := d.group(memorytopic.Kept); !slices.Equal(textsOf(kept), []string{"没分组的"}) {
		t.Errorf("没分组的放在记下的东西：%+v", kept)
	}
	page := d.page()
	if page.Unseen != 3 || len(page.Recent) != 3 || !page.Auto || !page.Background || len(page.Attention) != 0 {
		t.Errorf("最近新记的：%d %q %+v", page.Unseen, textsOf(page.Recent), page)
	}
	d.must(d.store.DeleteThread(ctx, owner, "t1", d.clock))
	d.must(d.pool.Refresh(ctx, owner))
	if you := d.group(memorytopic.You); you[1].Said != nil || len(d.group(memorytopic.Recent)) != 0 {
		t.Errorf("对话删了：记住的事还在、没有出处，背景跟着看不到：%+v", you)
	}
	other, err := d.Page(ctx, "account:x:owner")
	d.must(err)
	for _, group := range other.Groups {
		if len(group.Items) != 0 {
			t.Errorf("别的账号看到了：%+v", group)
		}
	}
	if items, total, _, err := d.Highlights(ctx, "account:x:owner"); err != nil || total != 0 || len(items) != 0 {
		t.Errorf("别的账号问不出来：%+v %v", items, err)
	}
}

// 同一套编号改、换组、去掉、找回；改了内容的算主人说的；别人的、没有的都是 ErrNotFound。
func TestItemsAreManagedTheSameWay(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	note := d.remember(memory.Input{Content: "爱喝咖啡", Topic: memorytopic.Habits})
	d.background(conversationstore.BackstoryItem{ID: "b1", Text: "在学潜水", Topic: memorytopic.Recent})
	for _, id := range []string{note.ID, "back-b1"} {
		for _, bad := range []string{"account:x:owner", "客人"} {
			if _, err := d.Edit(ctx, bad, id, Patch{Text: new("改了")}); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s 改 %s：%v", bad, id, err)
			}
			if err := d.Remove(ctx, bad, id); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s 去掉 %s：%v", bad, id, err)
			}
		}
		d.clock = d.clock.Add(time.Second)
		edited, err := d.Edit(ctx, owner, id, Patch{Text: new("改过的 " + id), Topic: new(memorytopic.You)})
		if err != nil || edited.Text != "改过的 "+id || edited.Topic != memorytopic.You || edited.Origin != OriginOwner || edited.New || id == note.ID && edited.EditedAt.IsZero() {
			t.Fatalf("改 %s：%+v %v", id, edited, err)
		}
		d.must(d.Remove(ctx, owner, id))
		if err := d.Remove(ctx, owner, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("再去一次：%v", err)
		}
		if _, err := d.Edit(ctx, owner, id, Patch{Topic: new(memorytopic.Home)}); !errors.Is(err, ErrNotFound) {
			t.Errorf("去掉了的改不了：%v", err)
		}
		removed := d.page().Removed
		if len(removed) != 1 || removed[0].ID != id || !removed[0].Until.Equal(removed[0].RemovedAt.Add(month)) {
			t.Fatalf("去掉的：%+v", removed)
		}
		restored, err := d.Restore(ctx, owner, id)
		if err != nil || restored.Text != "改过的 "+id || !restored.RemovedAt.IsZero() || restored.Topic != memorytopic.You {
			t.Errorf("找回 %s：%+v %v", id, restored, err)
		}
	}
	for _, id := range []string{"", "note-", "note-x", "note-0", "note-999", "back-", "back-没有", "text-owner-1"} {
		if _, err := d.Restore(ctx, owner, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("找回 %q：%v", id, err)
		}
		if _, err := d.Edit(ctx, owner, id, Patch{Text: new("改")}); !errors.Is(err, ErrNotFound) {
			t.Errorf("改 %q：%v", id, err)
		}
	}
	if _, err := d.Edit(ctx, owner, "back-b1", Patch{Carry: new(memory.CarryNone)}); !errors.Is(err, ErrFixedCarry) {
		t.Errorf("背景总是带着：%v", err)
	}
	if _, err := d.Edit(ctx, owner, "back-b1", Patch{Text: new(strings.Repeat("长", memory.MaxContentRunes+1))}); !errors.Is(err, memory.ErrTooLong) {
		t.Errorf("太长：%v", err)
	}
	if edited, err := d.Edit(ctx, owner, note.ID, Patch{Carry: new(memory.CarryEssential)}); err != nil || edited.Carry != memory.CarryEssential {
		t.Errorf("永远带着：%+v %v", edited, err)
	}
	// 到期了的、还没清到的：不列、不给找回
	d.must(d.Remove(ctx, owner, note.ID))
	d.clock = d.clock.Add(month)
	if len(d.page().Removed) != 0 {
		t.Errorf("到期了的不列：%+v", d.page().Removed)
	}
	if _, err := d.Restore(ctx, owner, note.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("到期了的不给找回：%v", err)
	}
}

// 最近新记的：没看过的都在，看过的留到七天；看过由主人报。
func TestRecentAndSeen(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	old := d.remember(memory.Input{Content: "很久以前记的"})
	d.remember(memory.Input{Content: "他让记的", Source: notes.SourceOwner})
	d.background(conversationstore.BackstoryItem{ID: "b1", Text: "在学潜水"})
	d.clock = d.clock.Add(10 * 24 * time.Hour)
	fresh := d.remember(memory.Input{Content: "刚记的"})
	if page := d.page(); page.Unseen != 3 || !slices.Equal(textsOf(page.Recent)[:1], []string{"刚记的"}) || len(page.Recent) != 3 {
		t.Fatalf("没看过的都在：%d %q", page.Unseen, textsOf(page.Recent))
	}
	d.must(d.MarkSeen(ctx, "客人", []string{old.ID, "back-b1"}))
	d.must(d.MarkSeen(ctx, owner, []string{old.ID, fresh.ID, "back-b1", "乱写的", "note-999"}))
	if page := d.page(); page.Unseen != 0 || !slices.Equal(textsOf(page.Recent), []string{"刚记的"}) {
		t.Errorf("看过以后只留七天以内的：%d %q", page.Unseen, textsOf(page.Recent))
	}
	if unseen, err := d.Unseen(ctx, owner); err != nil || unseen != 0 {
		t.Errorf("%d %v", unseen, err)
	}
}

// 搜：两处都找；不分大小写。
func TestSearchBoth(t *testing.T) {
	d := newDesk(t)
	d.remember(memory.Input{Content: "车停在 B2"})
	d.background(conversationstore.BackstoryItem{ID: "b1", Text: "b2 考试在准备"}, conversationstore.BackstoryItem{ID: "b2", Text: "别的"})
	found, err := d.Search(t.Context(), owner, " B2 ")
	d.must(err)
	texts := textsOf(found)
	slices.Sort(texts)
	if !slices.Equal(texts, []string{"b2 考试在准备", "车停在 B2"}) {
		t.Errorf("%q", texts)
	}
}

// 关了自动记：模型自己要记的不记，主人让记的照记；已经记下的照样在用。
func TestAutoOff(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	d.remember(memory.Input{Content: "早睡", Carry: memory.CarryUsual})
	d.background(conversationstore.BackstoryItem{ID: "b1", Text: "在学潜水"})
	d.must(d.SetAuto(ctx, owner, false))
	if _, err := d.keeper.Remember(ctx, owner, memory.Input{Content: "顺口说的", Source: notes.SourceModel, Carry: memory.CarryNone}); !errors.Is(err, memory.ErrAutoOff) {
		t.Errorf("模型自己要记的：%v", err)
	}
	d.remember(memory.Input{Content: "他让记的", Source: notes.SourceOwner})
	moved := "搬到大阪了"
	id, _, _ := parseID(d.remember(memory.Input{Content: "住在东京", Source: notes.SourceOwner}).ID)
	if _, err := d.keeper.UpdateUnasked(ctx, owner, id, &moved, nil); !errors.Is(err, memory.ErrAutoOff) {
		t.Errorf("模型自己要改的：%v", err)
	}
	if found, err := d.keeper.Notes(ctx, owner, []int64{id}); err != nil || found[0].Content != "住在东京" {
		t.Errorf("不该动：%+v %v", found, err)
	}
	if _, err := d.keeper.Update(ctx, owner, id, &moved, nil); err != nil {
		t.Errorf("他让改的照样改：%v", err)
	}
	page := d.page()
	lines := strings.Join(d.keeper.Brief(owner).Lines, "\n")
	if page.Auto || !page.Background || !strings.Contains(lines, "早睡") || !strings.Contains(lines, "关了自动记") || !strings.Contains(d.pool.Block(owner), "在学潜水") {
		t.Errorf("%+v\n%s", page.Auto, lines)
	}
	d.must(d.SetAuto(ctx, owner, true))
	if lines := strings.Join(d.keeper.Brief(owner).Lines, "\n"); !d.page().Auto || strings.Contains(lines, "关了自动记") {
		t.Errorf("打开以后：%s", lines)
	}
}

// 「刚才那段别记」：最近几轮、连同正在说的这一句；从里面记下的去掉、能找回；别的轮次、别的对话里记的不动。App 里点的一样，能改回来。
func TestSkipTurns(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	_, err := d.store.CreateThread(ctx, owner, "t1", false, d.clock)
	d.must(err)
	at := d.say(brain.VoiceThread, 1, 2, 3)
	other := d.say("t1", 4)
	for i, moment := range at {
		d.remember(memory.Input{Content: fmt.Sprint("第", i+1, "轮记的"), SaidIn: brain.VoiceThread, SaidAt: moment})
	}
	d.remember(memory.Input{Content: "别处记的", SaidIn: "t1", SaidAt: other[0]})
	now := at[2].Add(time.Minute)
	d.remember(memory.Input{Content: "这一句记的", SaidIn: brain.VoiceThread, SaidAt: now})
	d.background(conversationstore.BackstoryItem{ID: "b1", Text: "第三轮的背景", Sources: []conversationstore.TurnKey{{Seq: 3}}}, conversationstore.BackstoryItem{ID: "b2", Text: "第一轮的背景", Sources: []conversationstore.TurnKey{{Seq: 1}}})
	var dropped []string
	d.DropFromSummary = func(person, thread string) { // 这时已经标下了
		marks, err := d.SkippedTurns(ctx, person, thread)
		dropped = append(dropped, fmt.Sprintf("%s %q %d %v", person, thread, len(marks), err))
	}
	skipped, err := d.SkipRecent(ctx, owner, brain.VoiceThread, 2, now)
	d.must(err)
	if want := []string{fmt.Sprintf("%s %q 3 <nil>", owner, brain.VoiceThread)}; !slices.Equal(dropped, want) {
		t.Errorf("标下以后请它从旧摘要里去掉：%q", dropped)
	}
	texts := textsOf(skipped.Removed)
	slices.Sort(texts)
	if !slices.Equal(skipped.Seqs, []int64{2, 3}) || !slices.Equal(texts, []string{"第2轮记的", "第3轮记的", "第三轮的背景", "这一句记的"}) {
		t.Fatalf("%+v %q", skipped.Seqs, texts)
	}
	var left []string
	page := d.page()
	for _, group := range page.Groups {
		left = append(left, textsOf(group.Items)...)
	}
	slices.Sort(left)
	if !slices.Equal(left, []string{"别处记的", "第1轮记的", "第一轮的背景"}) || len(page.Removed) != 4 {
		t.Errorf("留着的 %q，能找回的 %q", left, textsOf(page.Removed))
	}
	marks, err := d.SkippedTurns(ctx, owner, brain.VoiceThread)
	if err != nil || len(marks) != 3 || !marks[now.Unix()] || marks[at[0].Unix()] {
		t.Errorf("标着的：%v %v", marks, err)
	}
	for _, item := range page.Removed {
		if _, err := d.Restore(ctx, owner, item.ID); err != nil {
			t.Errorf("找回 %q：%v", item.Text, err)
		}
	}
	if skipped, err := d.Skip(ctx, owner, "t1", []int64{1, 4, 99}); err != nil || !slices.Equal(skipped.Seqs, []int64{4}) || !slices.Equal(textsOf(skipped.Removed), []string{"别处记的"}) {
		t.Errorf("只管这条对话里的：%+v %v", skipped, err)
	}
	if resumed, err := d.Resume(ctx, owner, "t1", []int64{4}); err != nil || !slices.Equal(resumed.Seqs, []int64{4}) {
		t.Errorf("%+v %v", resumed, err)
	}
	if marks, _ := d.SkippedTurns(ctx, owner, "t1"); len(marks) != 0 {
		t.Errorf("又能记了：%v", marks)
	}
	if skipped, err := d.Skip(ctx, "客人", brain.VoiceThread, []int64{1}); err != nil || len(skipped.Seqs) != 0 {
		t.Errorf("别人的动不了：%+v %v", skipped, err)
	}
}

// 补分组：只问没分过的，一天一次、有上限，剩下的第二天接着；没说的放进「记下的东西」，不再问；主人刚换过的不动。
func TestSortsUngroupedInBatches(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	d.Tick(ctx)
	total := sortBatch*sortBatches + 5
	for i := range total {
		d.remember(memory.Input{Content: fmt.Sprintf("第 %d 条", i)})
	}
	d.background(conversationstore.BackstoryItem{ID: "b1", Text: "在学潜水"})
	d.tidier.topics = map[int]memorytopic.Topic{0: memorytopic.Home, 1: "乱写的"}
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	d.Tick(ctx) // 同一天不再问
	if len(d.tidier.sorted) != sortBatches || len(d.tidier.sorted[0]) != sortBatch {
		t.Fatalf("问了 %d 次", len(d.tidier.sorted))
	}
	if home := d.group(memorytopic.Home); len(home) != sortBatches {
		t.Errorf("家里 %d 条", len(home))
	}
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	if len(d.tidier.sorted) != sortBatches+1 || len(d.tidier.sorted[sortBatches]) != 6 {
		t.Errorf("第二天接着：%d 次，最后一批 %d 条", len(d.tidier.sorted), len(d.tidier.sorted[len(d.tidier.sorted)-1]))
	}
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	if len(d.tidier.sorted) != sortBatches+1 {
		t.Error("都分过了，不再问")
	}
	d.remember(memory.Input{Content: "新的"})
	d.tidier.err = errors.New("模型用不了")
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	d.Tick(ctx)
	if len(d.tidier.sorted) != sortBatches+2 {
		t.Errorf("没成的当天不再试：%d 次", len(d.tidier.sorted))
	}
}

// 快放不下时把说同一件事的合起来：永远带着的不交给模型、一条不动；合了能撤销；对不上的不动；还是那几条的不再问；合不动了请主人挑。
func TestCombinesWhenCrowded(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	long := func(name string) string { return name + strings.Repeat("。", 300-len([]rune(name))) }
	d.remember(memory.Input{Content: "对花生过敏", Source: notes.SourceOwner, Carry: memory.CarryEssential})
	d.remember(memory.Input{Content: long("早上喝咖啡"), Carry: memory.CarryUsual, Topic: memorytopic.Habits})
	d.clock = d.clock.Add(time.Second)
	d.remember(memory.Input{Content: long("咖啡不加糖"), Carry: memory.CarryUsual, Topic: memorytopic.Habits})
	d.Tick(ctx)
	if len(d.tidier.combined) != 0 {
		t.Fatal("还放得下，不用合")
	}
	d.clock = d.clock.Add(24 * time.Hour)
	d.remember(memory.Input{Content: long("晚上散步"), Carry: memory.CarryUsual, Topic: memorytopic.Habits})
	d.remember(memory.Input{Content: long("周末爬山"), Carry: memory.CarryUsual, Topic: memorytopic.Habits})
	if len(d.page().Attention) != 0 {
		t.Error("后台还没看过这几条，先不请他挑")
	}
	d.tidier.combinations = []Combination{{Numbers: []int{3, 2, 2}, Text: "早上喝咖啡，不加糖"}, {Numbers: []int{2, 1}, Text: "用过了"}, {Numbers: []int{0, 9}, Text: "没有的"}, {Numbers: []int{0}, Text: "一条"},
		{Numbers: []int{0, 1}, Text: strings.Repeat("长", 501)}, {Numbers: []int{0, 1}, Text: "  "}}
	d.Tick(ctx)
	if len(d.tidier.combined) != 1 || slices.ContainsFunc(d.tidier.combined[0], func(text string) bool { return strings.Contains(text, "过敏") }) {
		t.Fatalf("交给模型的：%q", d.tidier.combined)
	}
	habits := textsOf(d.group(memorytopic.Habits))
	if len(habits) != 3 || !slices.Contains(habits, "早上喝咖啡，不加糖") || !slices.Contains(textsOf(d.group(memorytopic.Kept)), "对花生过敏") {
		t.Errorf("合了以后：%d 条", len(habits))
	}
	if len(d.page().Attention) != 0 {
		t.Error("松了，不用挑")
	}
	list, err := d.keeper.Changes(ctx, owner, changes.Query{Limit: 1})
	if err != nil || len(list) != 1 || !notes.CombinedInChange(list[0]) {
		t.Fatalf("%+v %v", list, err)
	}
	if _, err := d.keeper.UndoChange(ctx, owner, list[0].ID); err != nil {
		t.Fatal(err)
	}
	if habits := textsOf(d.group(memorytopic.Habits)); len(habits) != 4 {
		t.Errorf("撤销以后都回来：%d 条", len(habits))
	}
	d.tidier.combinations = nil
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	if attention := d.page().Attention; len(d.tidier.combined) != 2 || len(attention) != 5 {
		t.Errorf("合不动了请他挑：问了 %d 次，列了 %d 条", len(d.tidier.combined), len(attention))
	}
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	if len(d.tidier.combined) != 2 {
		t.Error("还是那几条，不再问")
	}
	// 关了自动记的不替他合，直接请他挑
	d.must(d.SetAuto(ctx, owner, false))
	d.remember(memory.Input{Content: "少盐", Source: notes.SourceOwner, Carry: memory.CarryUsual})
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	if len(d.tidier.combined) != 2 || len(d.page().Attention) == 0 {
		t.Errorf("关了自动记：问了 %d 次，挑 %d 条", len(d.tidier.combined), len(d.page().Attention))
	}
}

// 永远带着的快满了也请他挑，不替他合。
func TestEssentialsAreLeftToTheOwner(t *testing.T) {
	d := newDesk(t)
	for i := range 3 {
		d.remember(memory.Input{Content: fmt.Sprint(i, strings.Repeat("忌", 280)), Carry: memory.CarryEssential})
	}
	d.Tick(t.Context())
	if len(d.tidier.combined) != 0 || len(d.page().Attention) != 3 {
		t.Errorf("问了 %d 次，挑 %d 条", len(d.tidier.combined), len(d.page().Attention))
	}
}

// 请他挑的时候去掉、改了一条，剩下的还挤：接着请他挑，不用等 haro 第二天再看一遍；不挤了就不用挑。
func TestPickingGoesOnUntilThereIsRoom(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	for i := range 9 {
		d.remember(memory.Input{Content: fmt.Sprint(i, strings.Repeat("细", 160)), Source: notes.SourceOwner, Carry: memory.CarryUsual})
	}
	if len(d.page().Attention) != 0 {
		t.Error("haro 还没看过，先不请他挑")
	}
	d.Tick(ctx)
	attention := d.page().Attention
	if len(attention) != 9 {
		t.Fatalf("合不动了：挑 %d 条", len(attention))
	}
	none := memory.CarryNone
	if _, err := d.Edit(ctx, owner, attention[0].ID, Patch{Carry: &none}); err != nil {
		t.Fatal(err)
	}
	d.must(d.Remove(ctx, owner, attention[1].ID))
	if left := len(d.page().Attention); left != 0 { // 7 × 161 = 1127，不到八成
		t.Errorf("松了还请他挑 %d 条", left)
	}
	d.remember(memory.Input{Content: strings.Repeat("新", 160), Source: notes.SourceOwner, Carry: memory.CarryUsual})
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	d.remember(memory.Input{Content: strings.Repeat("又", 160), Source: notes.SourceOwner, Carry: memory.CarryUsual})
	d.clock = d.clock.Add(24 * time.Hour)
	d.Tick(ctx)
	if attention = d.page().Attention; len(attention) != 9 {
		t.Fatalf("又挤了：挑 %d 条", len(attention))
	}
	d.must(d.Remove(ctx, owner, attention[0].ID))
	if left := len(d.page().Attention); left != 8 { // 还有 8 条，过八成
		t.Errorf("还挤着，应接着挑剩下的 8 条：%d", left)
	}
}

func (d *desk) thread(id string) {
	d.t.Helper()
	_, err := d.store.CreateThread(d.t.Context(), owner, id, false, d.clock)
	d.must(err)
}

// 去掉一条背景，再把它来自的那条对话删了：点「找回」真的找得回来，那条对话彻底删了也不带走它。
func TestRestoresBackgroundFromADeletedConversation(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	for _, thread := range []string{"t1", "t2"} {
		d.thread(thread)
	}
	d.say("t1", 1)
	d.say("t2", 2)
	d.background(conversationstore.BackstoryItem{ID: "one", Text: "在学潜水", Sources: []conversationstore.TurnKey{{Thread: "t1", Seq: 1}}},
		conversationstore.BackstoryItem{ID: "two", Text: "养了猫", Sources: []conversationstore.TurnKey{{Thread: "t1", Seq: 1}, {Thread: "t2", Seq: 2}}})
	d.must(d.Remove(ctx, owner, "back-one"))
	d.must(d.Remove(ctx, owner, "back-two"))
	d.must(d.store.DeleteThread(ctx, owner, "t1", d.clock))
	for _, id := range []string{"back-one", "back-two"} {
		if restored, err := d.Restore(ctx, owner, id); err != nil || !restored.RemovedAt.IsZero() {
			t.Fatalf("找回 %s：%+v %v", id, restored, err)
		}
	}
	if page := d.page(); len(page.Removed) != 0 {
		t.Errorf("去掉的应空了：%q", textsOf(page.Removed))
	}
	purge := func(want ...string) {
		t.Helper()
		if _, _, err := d.store.PurgeThread(ctx, d.clock); err != nil {
			t.Fatal(err)
		}
		view, _, err := d.pool.View(ctx, owner)
		d.must(err)
		var texts []string
		for _, item := range view.Items {
			texts = append(texts, item.Text)
		}
		if slices.Sort(texts); !slices.Equal(texts, want) {
			t.Errorf("还在的：%q，应是 %q", texts, want)
		}
	}
	purge("养了猫", "在学潜水")
	d.must(d.store.DeleteThread(ctx, owner, "t2", d.clock)) // 还有来处的照旧跟着
	purge("在学潜水")
}

// 「刚才那段别记」，那几轮里改过的：改回去、能撤销；才记的去掉，后来主人动手改过的也一样；同一轮改了两次的也认得。
func TestSkippedTurnsPutChangesBack(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	d.thread("t1")
	at := d.say("t1", 1, 2, 3)
	in := func(turn int) context.Context {
		return brain.WithTurnPlace(ctx, brain.TurnPlace{Thread: "t1", At: at[turn-1]})
	}
	change := func(ctx context.Context, item Item, content string, carry memory.Carry) {
		t.Helper()
		id, _, _ := parseID(item.ID)
		_, err := d.keeper.Update(ctx, owner, id, &content, &carry)
		d.must(err)
	}
	before := at[0].Add(-time.Hour)
	job := d.remember(memory.Input{Content: "在一家公司上班", SaidIn: "t0", SaidAt: before})
	home := d.remember(memory.Input{Content: "住在东京", Source: notes.SourceOwner}) // 不知道哪一轮说的
	fresh := d.remember(memory.Input{Content: "想学潜水", SaidIn: "t1", SaidAt: at[1]})
	byHand := d.remember(memory.Input{Content: "猫叫 Momo", SaidIn: "t1", SaidAt: at[1]})
	first := d.remember(memory.Input{Content: "每天喝咖啡", SaidIn: "t1", SaidAt: at[0]})
	change(in(2), job, "打算辞职", memory.CarryNone)
	change(in(2), job, "打算明年三月辞职", memory.CarryUsual) // 同一轮又改了一次
	change(in(3), job, "打算明年三月辞职，还没跟老板说", memory.CarryUsual)
	change(in(3), home, "搬到大阪了", memory.CarryNone)
	change(in(3), fresh, "在考潜水证", memory.CarryNone)
	change(in(2), first, "不喝咖啡了", memory.CarryNone)
	text := "猫叫 Momo，三岁"
	if _, err := d.Edit(ctx, owner, byHand.ID, Patch{Text: &text}); err != nil {
		t.Fatal(err)
	}
	said := func(id string) Item {
		t.Helper()
		for _, group := range d.page().Groups {
			for _, item := range group.Items {
				if item.ID == id {
					return item
				}
			}
		}
		t.Fatalf("页上没有 %s", id)
		return Item{}
	}
	if place := said(job.ID).Said; place == nil || place.Seq != 3 {
		t.Errorf("改过的写着是第 3 轮说的：%+v", place)
	}
	skipped, err := d.SkipRecent(ctx, owner, "t1", 2, time.Time{})
	d.must(err)
	removed, reverted := textsOf(skipped.Removed), textsOf(skipped.Reverted)
	slices.Sort(reverted)
	if want := []string{"住在东京", "在一家公司上班", "每天喝咖啡"}; !slices.Equal(removed, []string{"在考潜水证", "猫叫 Momo，三岁"}) || !slices.Equal(reverted, want) || skipped.Spoken != 2 {
		t.Fatalf("去掉 %q，改回 %q", removed, reverted)
	}
	if item := said(job.ID); item.Carry != memory.CarryNone || item.Said != nil {
		t.Errorf("改回去的那条：%+v", item)
	}
	if again, err := d.SkipRecent(ctx, owner, "t1", 2, time.Time{}); err != nil || len(again.Removed)+len(again.Reverted) != 0 {
		t.Errorf("再说一次没有要动的：%+v %v", again, err)
	}
	list, err := d.keeper.Changes(ctx, owner, changes.Query{Limit: 1})
	d.must(err)
	if _, err := d.keeper.UndoChange(ctx, owner, list[0].ID); err != nil {
		t.Errorf("改回去的能撤销：%v", err)
	}
	if item := said(first.ID); item.Text != "不喝咖啡了" || item.Said == nil || item.Said.Seq != 2 {
		t.Errorf("撤销以后：%+v", item)
	}
	if _, err := d.keeper.RedoChange(ctx, owner, list[0].ID); err != nil {
		t.Fatal(err)
	}
	if skipped, err := d.Skip(ctx, owner, "t1", []int64{1}); err != nil || !slices.Equal(textsOf(skipped.Removed), []string{"每天喝咖啡"}) {
		t.Errorf("只有第一轮记的：%+v %v", skipped, err)
	}
}

// 数最近几轮只数主人说了话的：夹在中间的提醒不算一轮，一起标上；一共没说够的全标。
func TestSkipCountsWhatTheOwnerSaid(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	remind := func(seq int) {
		record, _, err := d.store.LoadConversation(owner, brain.VoiceThread)
		d.must(err)
		record.Person, record.TurnCount, record.UpdatedAt = owner, seq, d.clock
		record.History = append(record.History, brain.ConversationTurn{Seq: seq, At: time.Unix(1_790_000_000+int64(seq)*60, 0), Messages: []brain.ChatMessage{{Role: brain.RoleAssistant, Text: "该吃药了"}}})
		d.must(d.store.SaveConversation(record))
	}
	d.say(brain.VoiceThread, 1, 2)
	remind(3)
	d.say(brain.VoiceThread, 4)
	remind(5)
	for count, want := range map[int][]int64{1: {4, 5}, 2: {2, 3, 4, 5}, 3: {1, 2, 3, 4, 5}, 9: {1, 2, 3, 4, 5}} {
		if skipped, err := d.SkipRecent(ctx, owner, brain.VoiceThread, count, time.Time{}); err != nil || !slices.Equal(skipped.Seqs, want) || skipped.Spoken != min(count, 3) {
			t.Errorf("说了 %d 轮：标了 %v（他说了 %d 轮）%v", count, skipped.Seqs, skipped.Spoken, err)
		}
	}
}

// 改成别处来的、又撤掉了：那一轮别记的时候整条去掉，不会变成他撤掉的那一版。
func TestSkippingDoesNotBringBackWhatWasUndone(t *testing.T) {
	d := newDesk(t)
	ctx := t.Context()
	d.thread("t1")
	at := d.say("t1", 1)
	id, _, _ := parseID(d.remember(memory.Input{Content: "住在东京", SaidIn: "t1", SaidAt: at[0]}).ID)
	content := "搬到大阪了"
	if _, err := d.keeper.Update(brain.WithTurnPlace(ctx, brain.TurnPlace{Thread: "t0", At: at[0].Add(-time.Hour)}), owner, id, &content, nil); err != nil {
		t.Fatal(err)
	}
	list, err := d.keeper.Changes(ctx, owner, changes.Query{Limit: 1})
	d.must(err)
	if _, err := d.keeper.UndoChange(ctx, owner, list[0].ID); err != nil {
		t.Fatal(err)
	}
	if skipped, err := d.SkipRecent(ctx, owner, "t1", 1, time.Time{}); err != nil || !slices.Equal(textsOf(skipped.Removed), []string{"住在东京"}) || len(skipped.Reverted) != 0 {
		t.Errorf("%+v %v", skipped, err)
	}
}
