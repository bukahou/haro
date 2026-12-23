package backstory

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/retention"
)

// scripted 是照给的办法合并的代理。
type scripted struct {
	merge func(kept, current []Entry, turns []conversationstore.FoundTurn) []Entry
	calls int
}

func (m *scripted) Merge(_ context.Context, kept, current []Entry, turns []conversationstore.FoundTurn) ([]Entry, error) {
	m.calls++
	return m.merge(kept, current, turns), nil
}

// pool 是第 2、4 轮在「游泳」那条、第 3 轮在「工作」那条、第 1 轮在语音那条的背景记录池，钟能拨；今天整理过了。
type pool struct {
	*Service
	t      *testing.T
	store  *conversationstore.SQLiteStore
	merger *scripted
	clock  time.Time
}

func newPool(t *testing.T) *pool {
	t.Helper()
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	p := &pool{t: t, store: store, merger: &scripted{merge: func(_, current []Entry, _ []conversationstore.FoundTurn) []Entry { return current }}, clock: turnAt(4).Add(2 * time.Hour)}
	for _, thread := range []string{"swim", "work"} {
		if _, err := store.CreateThread(t.Context(), "主人", thread, false, time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ReplaceGenerated(t.Context(), "主人", nil, nil, &p.clock, p.clock); err != nil {
		t.Fatal(err)
	}
	if p.Service, err = Open(t.Context(), store, p.merger, time.Hour, quiet); err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return p.clock }
	p.KeepRemovedFor(retention.NewWindow(30*24*time.Hour, 0, p.now))
	saveTurns(t, store, "主人", brain.VoiceThread, 1)
	saveTurns(t, store, "主人", "swim", 2, 4)
	saveTurns(t, store, "主人", "work", 3)
	return p
}

// mergeAs 让下一次合并交回 entries，跑一轮。
func (p *pool) mergeAs(entries ...Entry) {
	p.t.Helper()
	p.merger.merge = func(_, _ []Entry, _ []conversationstore.FoundTurn) []Entry { return entries }
	p.Tick(p.t.Context())
}

func (p *pool) items() []conversationstore.BackstoryItem {
	p.t.Helper()
	view, _, err := p.View(p.t.Context(), "主人")
	if err != nil {
		p.t.Fatal(err)
	}
	return view.Items
}

func (p *pool) texts() (texts []string) {
	p.t.Helper()
	for _, item := range p.items() {
		texts = append(texts, item.Text)
	}
	slices.Sort(texts)
	return texts
}

func (p *pool) expect(what string, want ...string) {
	p.t.Helper()
	slices.Sort(want)
	if got := p.texts(); !slices.Equal(got, want) {
		p.t.Errorf("%s：%q，应是 %q", what, got, want)
	}
	for _, text := range want {
		if !strings.Contains(p.Block("主人"), text) {
			p.t.Errorf("%s：提示词里没有 %q", what, text)
		}
	}
	if got := strings.Count(p.Block("主人"), "\n- "); got != len(want) {
		p.t.Errorf("%s：提示词里有 %d 条，应是 %d 条", what, got, len(want))
	}
}

func (p *pool) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
}

// 删了一条对话：只从它来的跟着看不到、不带给模型，恢复了又回来；主人改过的、别的对话也提到过的、不知道从哪来的留着。
func TestItemsFollowTheirConversation(t *testing.T) {
	p := newPool(t)
	ctx := t.Context()
	p.mergeAs(Entry{Text: "在学游泳", Turns: []int64{2}, Topic: memorytopic.Recent}, Entry{Text: "想换工作", Turns: []int64{3, 4}}, Entry{Text: "泳镜丢了", Turns: []int64{4, 99}}, Entry{Text: "不知道哪来的"})
	items := p.items()
	at := func(text string) conversationstore.BackstoryItem {
		t.Helper()
		i := slices.IndexFunc(p.items(), func(item conversationstore.BackstoryItem) bool { return item.Text == text })
		if i < 0 {
			t.Fatalf("没有 %q：%q", text, p.texts())
		}
		return p.items()[i]
	}
	if len(items) != 4 || at("在学游泳").Topic != memorytopic.Recent || !at("在学游泳").SeenAt.IsZero() ||
		!slices.Equal(at("想换工作").Sources, []conversationstore.TurnKey{{Thread: "work", Seq: 3}, {Thread: "swim", Seq: 4}}) || len(at("泳镜丢了").Sources) != 1 {
		t.Fatalf("%+v", items)
	}
	p.must(p.Edit(ctx, "主人", at("泳镜丢了").ID, "泳镜找到了"))
	p.must(p.store.DeleteThread(ctx, "主人", "swim", p.clock))
	p.must(p.Refresh(ctx, "主人"))
	p.expect("删了游泳那条", "想换工作", "泳镜找到了", "不知道哪来的")
	if got := at("想换工作").Sources; len(got) != 2 || got[0].Gone || !got[1].Gone {
		t.Errorf("出处写明哪条删了：%+v", got)
	}
	// 删着的时候照样整理：看不到的那条不交给代理，也不会被整理掉
	p.clock = p.clock.Add(25 * time.Hour)
	p.merger.merge = func(_, current []Entry, _ []conversationstore.FoundTurn) []Entry {
		if len(current) != 2 {
			t.Errorf("交给代理的：%+v", current)
		}
		return []Entry{{Text: "打算换工作", Items: slices.Concat(current[0].Items, current[1].Items)}}
	}
	p.Tick(ctx)
	p.expect("整理以后", "打算换工作", "泳镜找到了")
	p.must(p.store.DeleteThread(ctx, "主人", "work", p.clock))
	p.must(p.Refresh(ctx, "主人"))
	p.expect("两条都删了", "泳镜找到了")
	p.must(p.store.RestoreThread(ctx, "主人", "swim", time.Time{}))
	p.must(p.Refresh(ctx, "主人"))
	p.expect("恢复了游泳那条", "在学游泳", "打算换工作", "泳镜找到了")
}

// 整理、改写不换编号：记下的时间、主人换过的组、看过没有都跟着；又有新的几轮说到的，算新记的。
func TestRewritingKeepsTheItem(t *testing.T) {
	p := newPool(t)
	ctx := t.Context()
	p.mergeAs(Entry{Text: "在学游泳", Turns: []int64{2}, Topic: memorytopic.Recent}, Entry{Text: "每周三游泳", Turns: []int64{4}, Topic: "不认得的组"})
	first := p.items()
	p.must(p.SetTopic(ctx, "主人", first[0].ID, memorytopic.Habits))
	p.must(p.FillTopic(ctx, "主人", first[0].ID, memorytopic.You))
	p.must(p.FillTopic(ctx, "主人", first[1].ID, memorytopic.Recent))
	p.must(p.MarkSeen(ctx, "主人", []string{first[0].ID, first[1].ID, "没有的"}))
	p.clock = p.clock.Add(25 * time.Hour)
	p.mergeAs(Entry{Text: "在学游泳，每周三去", Items: []string{first[0].ID, first[1].ID}, Topic: memorytopic.Recent})
	items := p.items()
	if len(items) != 1 || items[0].ID != first[0].ID || !items[0].CreatedAt.Equal(first[0].CreatedAt) || items[0].SeenAt.IsZero() || items[0].Topic != memorytopic.Habits || len(items[0].Sources) != 2 {
		t.Fatalf("合起来以后：%+v", items)
	}
	saveTurns(t, p.store, "主人", "work", 3, 5)
	p.clock = p.clock.Add(3 * time.Hour)
	p.mergeAs(Entry{Text: "在学游泳，改成周四去", Items: []string{items[0].ID, items[0].ID}, Turns: []int64{5}}, Entry{Text: "在学游泳，改成周四去", Items: []string{items[0].ID}})
	after := p.items()
	if len(after) != 2 || after[0].ID != items[0].ID || after[1].ID == items[0].ID || !after[0].SeenAt.IsZero() || len(after[0].Sources) != 3 {
		t.Errorf("新的一轮说到了：%+v", after)
	}
	// 原样交回、忘了写编号的，还是原来那条
	p.clock = p.clock.Add(25 * time.Hour)
	p.mergeAs(Entry{Text: "在学游泳，改成周四去"})
	if last := p.items(); len(last) != 1 || last[0].ID != after[1].ID && last[0].ID != after[0].ID {
		t.Errorf("%+v", last)
	}
}

// 去掉的能找回，满 30 天彻底没了；去掉的不会从同一轮又冒出来。
func TestRemovedItems(t *testing.T) {
	p := newPool(t)
	ctx := t.Context()
	p.mergeAs(Entry{Text: "在学游泳", Turns: []int64{2}, Topic: memorytopic.Recent}, Entry{Text: "想换工作", Turns: []int64{3}})
	id := p.items()[0].ID
	p.must(p.Delete(ctx, "主人", id))
	p.expect("去掉一条", "想换工作")
	if err := p.Delete(ctx, "主人", id); !errors.Is(err, conversationstore.ErrBackstoryItemNotFound) {
		t.Errorf("再去一次：%v", err)
	}
	removed, err := p.Removed(ctx, "主人", 10)
	if err != nil || len(removed) != 1 || removed[0].Text != "在学游泳" || !removed[0].RemovedAt.Equal(p.clock.UTC()) || len(removed[0].Sources) != 1 || removed[0].Topic != memorytopic.Recent {
		t.Fatalf("去掉了的：%+v %v", removed, err)
	}
	if others, _ := p.Removed(ctx, "客人", 10); len(others) != 0 {
		t.Errorf("别人看不到：%+v", others)
	}
	if err := p.Restore(ctx, "客人", id); err == nil {
		t.Error("别人找不回")
	}
	p.clock = p.clock.Add(30*24*time.Hour - time.Second)
	if purged, err := p.Purge(ctx, p.kept.ExpiredBefore()); err != nil || purged != 0 {
		t.Fatalf("没满就删了 %d 条：%v", purged, err)
	}
	p.must(p.Restore(ctx, "主人", id))
	p.expect("找回来", "在学游泳", "想换工作")
	p.must(p.Delete(ctx, "主人", id))
	p.clock = p.clock.Add(30 * 24 * time.Hour)
	if err := p.Restore(ctx, "主人", id); !errors.Is(err, conversationstore.ErrBackstoryItemNotFound) {
		t.Errorf("到期了、还没清的也不给找回：%v", err)
	}
	if purged, err := p.Purge(ctx, p.kept.ExpiredBefore()); err != nil || purged != 1 {
		t.Errorf("满 30 天：删了 %d 条 %v", purged, err)
	}
	if left, _ := p.Removed(ctx, "主人", 10); len(left) != 0 {
		t.Errorf("还留着 %+v", left)
	}
	p.expect("没去掉的一条不动", "想换工作")
}

// 只有 haro 提起、主人没开口的那几轮不算又说到：删了主人说它的那条对话，这一条照样跟着没；只来自这样几轮的新的一条算它们的。
func TestTurnsWhereOnlyHaroSpokeAreNotSources(t *testing.T) {
	p := newPool(t)
	ctx := t.Context()
	p.mergeAs(Entry{Text: "公司搬到新桥", Turns: []int64{4}}, Entry{Text: "早睡", Turns: []int64{1}})
	p.must(p.MarkSeen(ctx, "主人", []string{p.items()[0].ID, p.items()[1].ID}))
	record := brain.ConversationRecord{Person: "主人", Thread: "work", TurnCount: 7, UpdatedAt: turnAt(7)}
	for seq, messages := range map[int][]brain.ChatMessage{
		6: {{Role: brain.RoleUser, Text: "（现在是早上）", Synthetic: true}, {Role: brain.RoleAssistant, Text: "新桥那边今天有雨"}},
		7: {{Role: brain.RoleUser, Text: "第七句"}, {Role: brain.RoleAssistant, Text: "好"}},
	} {
		record.History = append(record.History, brain.ConversationTurn{Seq: seq, At: turnAt(seq), Messages: messages})
	}
	slices.SortFunc(record.History, func(a, b brain.ConversationTurn) int { return a.Seq - b.Seq })
	p.must(p.store.SaveConversation(record))
	p.clock = p.clock.Add(3 * time.Hour)
	p.merger.merge = func(_, current []Entry, _ []conversationstore.FoundTurn) []Entry {
		for i := range current {
			current[i].Turns = map[string][]int64{"公司搬到新桥": {6}, "早睡": {7}}[current[i].Text]
		}
		return append(current, Entry{Text: "早上会下雨", Turns: []int64{6}})
	}
	p.Tick(ctx)
	sources := map[string][]int64{}
	for _, item := range p.items() {
		for _, source := range item.Sources {
			sources[item.Text] = append(sources[item.Text], source.Seq)
		}
		if seen := !item.SeenAt.IsZero(); seen != (item.Text == "公司搬到新桥") {
			t.Errorf("%s 看没看过：%v", item.Text, seen)
		}
	}
	if !slices.Equal(sources["公司搬到新桥"], []int64{4}) || !slices.Equal(sources["早睡"], []int64{1, 7}) || !slices.Equal(sources["早上会下雨"], []int64{6}) {
		t.Errorf("来处：%v", sources)
	}
	p.must(p.store.DeleteThread(ctx, "主人", "swim", p.clock))
	p.must(p.Refresh(ctx, "主人"))
	p.expect("删了说搬家的那条", "早睡", "早上会下雨")
}

// 主人说别记的那几轮：不并；从它们来的去掉（能找回），改过的留着；还没存进来的那一轮先记着。又能记了以后重新并。
func TestTurnsNotToRemember(t *testing.T) {
	p := newPool(t)
	ctx := t.Context()
	p.mergeAs(Entry{Text: "在学游泳", Turns: []int64{2}}, Entry{Text: "想换工作", Turns: []int64{3, 4}}, Entry{Text: "早睡", Turns: []int64{1}})
	removed, err := p.ForgetTurns(ctx, "主人", "swim", []time.Time{turnAt(2), turnAt(4), turnAt(6)})
	if err != nil || len(removed) != 2 {
		t.Fatalf("去掉了的：%+v %v", removed, err)
	}
	p.expect("别记以后", "早睡")
	saveTurns(t, p.store, "主人", "swim", 2, 4, 6) // 正在答的那一轮存进来了
	p.clock = p.clock.Add(3 * time.Hour)
	p.merger.calls = 0
	p.Tick(ctx)
	if p.merger.calls != 0 {
		t.Errorf("别记的那几轮不并（并了 %d 次）", p.merger.calls)
	}
	p.must(p.RememberTurns(ctx, "主人", "swim", []time.Time{turnAt(2), turnAt(6)}))
	var seqs []int64
	p.merger.merge = func(_, current []Entry, turns []conversationstore.FoundTurn) []Entry {
		for _, turn := range turns {
			seqs = append(seqs, turn.Seq)
		}
		return current
	}
	p.Tick(ctx)
	if !slices.Equal(seqs, []int64{2, 6}) {
		t.Errorf("又能记的那几轮：%v", seqs)
	}
	// 正在并的时候说别记：那次的结果不要
	saveTurns(t, p.store, "主人", "work", 3, 7)
	p.clock = p.clock.Add(3 * time.Hour)
	p.merger.merge = func(_, current []Entry, turns []conversationstore.FoundTurn) []Entry {
		if _, err := p.ForgetTurns(ctx, "主人", "work", []time.Time{turnAt(7)}); err != nil {
			t.Fatal(err)
		}
		return append(current, Entry{Text: "不该留下的", Turns: []int64{7}})
	}
	p.Tick(ctx)
	p.expect("正在并的那次作废", "早睡")
}

// 关了自动记：不并、不整理，已经有的照样带；打开以后关着的那段不补。旧的整个关掉也算关着，打开自动记时一起打开。
func TestAutoMemorySwitch(t *testing.T) {
	p := newPool(t)
	ctx := t.Context()
	p.mergeAs(Entry{Text: "早睡", Turns: []int64{1}})
	p.must(p.SetAuto(ctx, "主人", false))
	if p.AutoMemory("主人") || !p.AutoMemory("客人") {
		t.Error("只关了主人的")
	}
	saveTurns(t, p.store, "主人", "work", 3, 5)
	p.merger.calls = 0
	p.clock = p.clock.Add(48 * time.Hour)
	p.Tick(ctx)
	if p.merger.calls != 0 {
		t.Errorf("关着还并了 %d 次", p.merger.calls)
	}
	p.expect("已经记下的照样带", "早睡")
	p.must(p.SetAuto(ctx, "主人", true))
	p.must(p.SetAuto(ctx, "主人", true))
	saveTurns(t, p.store, "主人", "work", 3, 5, 6)
	p.clock = p.clock.Add(3 * time.Hour)
	var seqs []int64
	p.merger.merge = func(_, current []Entry, turns []conversationstore.FoundTurn) []Entry {
		for _, turn := range turns {
			seqs = append(seqs, turn.Seq)
		}
		return current
	}
	p.Tick(ctx)
	if !slices.Equal(seqs, []int64{6}) {
		t.Errorf("打开以后只并新说的：%v", seqs)
	}
	p.must(p.SetEnabled(ctx, "主人", false))
	if p.AutoMemory("主人") || p.Block("主人") != "" {
		t.Error("整个关了：不带，也不自动记")
	}
	p.must(p.SetAuto(ctx, "主人", true))
	if !p.AutoMemory("主人") || p.Block("主人") == "" {
		t.Error("打开自动记，背景也接着用")
	}
	if reopened, err := Open(ctx, p.store, p.merger, time.Hour, quiet); err != nil || !reopened.AutoMemory("主人") {
		t.Errorf("重启以后：%v", err)
	}
}

// 一条说到过很多次：来处只留最近的五十个，可是每条对话至少留一个 —— 删了后来那条很长的，早先说到过的那条还在，就不带走它。
func TestEveryConversationKeepsASource(t *testing.T) {
	origins := map[int64]origin{}
	entry := Entry{Text: "在学游泳"}
	say := func(thread string, seqs ...int64) {
		for _, seq := range seqs {
			origins[seq] = origin{thread: thread, ownerSpoke: true}
			entry.Turns = append(entry.Turns, seq)
		}
	}
	say("早先", 1, 2)
	say("也说过", 3)
	for seq := range int64(60) {
		say("很长", 10+seq)
	}
	item, err := succeed(entry, nil, map[string]bool{}, origins, time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, source := range item.Sources {
		count[source.Thread]++
	}
	if len(item.Sources) != maxSources || count["早先"] != 1 || count["也说过"] != 1 || item.Sources[0] != (conversationstore.TurnKey{Thread: "早先", Seq: 2}) ||
		!slices.IsSortedFunc(item.Sources, func(a, b conversationstore.TurnKey) int { return int(a.Seq - b.Seq) }) || item.Sources[maxSources-1].Seq != 69 {
		t.Errorf("%v：%+v", count, item.Sources)
	}
}
