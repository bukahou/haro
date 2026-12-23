package memory

import (
	"errors"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/notes"
)

func residentKeeper(t *testing.T) (*Keeper, notes.Repository) {
	t.Helper()
	store := openNotes(t)
	return NewKeeper(store, nil, nil, 20, quiet), store
}

func remember(t *testing.T, keeper *Keeper, content string, carry Carry) Outcome {
	t.Helper()
	outcome, err := keeper.Remember(t.Context(), "主人", Input{Content: content, Source: notes.SourceModel, Carry: carry})
	if err != nil {
		t.Fatal(err)
	}
	return outcome
}

func brief(keeper *Keeper) string { return strings.Join(keeper.Brief("主人").Lines, "\n") }

// filler 是 n 个字、开头是 name 的一段。
func filler(name string, n int) string { return name + strings.Repeat("长", n-len([]rune(name))) }

// 每轮带着的：不限条数，永远带着的在最前，以前记的（没标过，说不定是忌口）在标过的一般的前面，同一档新的在前；不常驻的不带。
func TestBriefOrder(t *testing.T) {
	keeper, store := residentKeeper(t)
	if briefing := keeper.Brief("主人"); len(briefing.Lines) != 0 {
		t.Fatalf("没有常驻的不附：%+v", briefing)
	}
	remember(t, keeper, "不吃香菜", CarryEssential)
	old, err := store.Save(t.Context(), notes.NewNote{Person: "主人", Content: "对花生过敏", Source: notes.SourceOwner, Resident: true})
	if err != nil {
		t.Fatal(err)
	}
	unmark(t, store, old)
	for range 20 {
		remember(t, keeper, "早起", CarryUsual)
	}
	remember(t, keeper, "车停在 C3", CarryNone)
	remember(t, keeper, "叫我老板", CarryEssential)
	line := brief(keeper)
	previous := -1
	for _, content := range []string{"叫我老板", "不吃香菜", "对花生过敏", "早起"} {
		position := strings.Index(line, content)
		if position <= previous {
			t.Errorf("「%s」的先后不对：%s", content, line)
		}
		previous = position
	}
	if strings.Count(line, "早起") != 20 || strings.Contains(line, "C3") {
		t.Errorf("不限条数、不常驻的不带：%s", line)
	}
}

// unmark 把一条改成没标过的样子（以前的程序记的）。
func unmark(t *testing.T, store notes.Repository, note notes.Note) {
	t.Helper()
	note.Judged, note.Essential = false, false
	if _, err := store.Update(t.Context(), "主人", note); err != nil {
		t.Fatal(err)
	}
}

// 放不下时不悄悄丢：一般的记成用到时再找的；永远带着的让一般的腾地方（旧的先让，没标过的最后让）；永远带着的自己满了就不记。
// 腾地方和记住算一次改动，撤销以后都回来。
func TestResidentLimits(t *testing.T) {
	keeper, store := residentKeeper(t)
	unmarked := remember(t, keeper, filler("以前记的", 300), CarryUsual)
	unmark(t, store, unmarked.Note)
	first, second := remember(t, keeper, filler("旧习惯", 400), CarryUsual), remember(t, keeper, filler("新习惯", 400), CarryUsual)
	remember(t, keeper, filler("忌口", 400), CarryEssential)
	if usage, err := keeper.Residents(t.Context(), "主人"); err != nil || usage.Used != 1500 || usage.Max != 1500 || usage.LeftOut != nil {
		t.Fatalf("正好放满：%+v %v", usage, err)
	}
	if more := remember(t, keeper, "周三加班", CarryUsual); !more.NotCarried || more.Resident || more.Demoted != nil {
		t.Errorf("一般的放不下：记成用到时再找的：%+v", more)
	}
	allergy := remember(t, keeper, filler("过敏", 450), CarryEssential)
	if allergy.NotCarried || len(allergy.Demoted) != 2 || allergy.Demoted[0].ID != first.ID || allergy.Demoted[1].ID != second.ID {
		t.Fatalf("永远带着的让一般的腾地方：%+v", allergy.Demoted)
	}
	if line := brief(keeper); !strings.Contains(line, "过敏") || !strings.Contains(line, "以前记的") || strings.Contains(line, "旧习惯") {
		t.Errorf("带着的：%s", line)
	}
	if _, err := keeper.Remember(t.Context(), "主人", Input{Content: filler("称呼", 200), Source: notes.SourceOwner, Carry: CarryEssential}); !errors.Is(err, ErrEssentialFull) {
		t.Errorf("永远带着的自己满了：%v", err)
	}
	if listing, _ := keeper.List(t.Context(), "主人", 0, false); listing.Total != 6 {
		t.Errorf("没记成的不该留下：%d 条", listing.Total)
	}
	list, err := keeper.Changes(t.Context(), "主人", changes.Query{Limit: 1})
	if err != nil || len(list[0].Items) != 3 {
		t.Fatalf("记住和腾地方是一次改动：%+v %v", list, err)
	}
	if _, err := keeper.UndoChange(t.Context(), "主人", list[0].ID); err != nil {
		t.Fatal(err)
	}
	if line := brief(keeper); strings.Contains(line, "过敏") || !strings.Contains(line, "旧习惯") || !strings.Contains(line, "新习惯") {
		t.Errorf("撤销以后让出去的都回来：%s", line)
	}
}

// 恢复、撤销回来的可能放不下：长的跳过，后面短的照样带；哪几条没带上说得出来。别人的、全家共用的：共用的算进每个人的字数。
func TestResidentsLeftOut(t *testing.T) {
	keeper, store := residentKeeper(t)
	forgotten := remember(t, keeper, filler("长篇", 500), CarryUsual)
	if _, err := keeper.Forget(t.Context(), "主人", forgotten.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(t.Context(), notes.NewNote{Content: filler("全家的", 700), Source: notes.SourceOwner, Resident: true}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"习惯一", "习惯二"} {
		if outcome := remember(t, keeper, filler(name, 400), CarryUsual); outcome.NotCarried {
			t.Fatalf("%s 放得下", name)
		}
	}
	if _, err := keeper.Restore(t.Context(), "主人", forgotten.ID); err != nil {
		t.Fatal(err)
	}
	if usage, err := keeper.Residents(t.Context(), "主人"); err != nil || len(usage.LeftOut) != 1 || usage.LeftOut[0] != forgotten.ID || usage.Used != 1500 {
		t.Errorf("恢复回来的放不下：%+v %v", usage, err)
	}
	if usage, err := keeper.Residents(t.Context(), "老大"); err != nil || usage.Used != 700 {
		t.Errorf("老大只有全家共用的：%+v %v", usage, err)
	}
}

// 改一条：内容、要不要一直带着；按意思找马上按新的来，正在后台算的旧向量不会盖回来；撤销以后又按旧的来。
func TestUpdateMemory(t *testing.T) {
	store := openNotes(t)
	embedder := &scriptedEmbedder{vectors: embeddings}
	keeper := NewKeeper(store, embedder, nil, 20, quiet)
	note := remember(t, keeper, "车停在 C3 的 7 号位", CarryNone)
	finds := func(query string) bool {
		t.Helper()
		recollection, err := keeper.Recall(t.Context(), "主人", query)
		if err != nil {
			t.Fatal(err)
		}
		return len(recollection.Notes) == 1 && recollection.Notes[0].ID == note.ID
	}
	stale, err := keeper.embedDocuments(t.Context(), []string{note.Content}) // 后台正拿旧内容在算
	if err != nil {
		t.Fatal(err)
	}
	content, always := "不吃香菜", CarryEssential
	updated, err := keeper.Update(t.Context(), "主人", note.ID, &content, &always)
	if err != nil || updated.ID != note.ID || updated.Content != content || !updated.Resident || !updated.Essential || updated.UpdatedAt.IsZero() {
		t.Fatalf("%+v %v", updated, err)
	}
	if err := keeper.keepVector(t.Context(), note.Note, embedder.Model(), stale[0]); err != nil {
		t.Fatal(err)
	}
	vector, err := store.Vector(t.Context(), note.ID, embedder.Model())
	if err != nil || len(vector) == 0 || vector[0] != 1 || !finds("我有什么忌口") {
		t.Errorf("旧内容的向量盖回来了：%v %v", vector, err)
	}
	list, _ := keeper.Changes(t.Context(), "主人", changes.Query{Limit: 1})
	if list[0].Action != changes.ActionUpdated {
		t.Fatalf("%+v", list[0])
	}
	if _, err := keeper.UndoChange(t.Context(), "主人", list[0].ID); err != nil {
		t.Fatal(err)
	}
	if vector, _ := store.Vector(t.Context(), note.ID, embedder.Model()); vector != nil {
		t.Error("撤销以后按新内容算的向量要去掉")
	}
	keeper.indexPending(t.Context())
	if back, _ := store.Get(t.Context(), "主人", []int64{note.ID}); back[0].Content != note.Content || back[0].Resident || !finds("我车停哪了") {
		t.Errorf("撤销以后：%+v", back)
	}
	onlyMark := CarryUsual
	calls := embedder.callCount()
	if marked, err := keeper.Update(t.Context(), "主人", note.ID, nil, &onlyMark); err != nil || CarryOf(marked.Note) != CarryUsual || embedder.callCount() != calls {
		t.Errorf("只改要不要带着，不用重算：%+v %v", marked, err)
	}
	for name, person := range map[string]string{"别人的": "老大", "没有的": "主人"} {
		id := note.ID
		if name == "没有的" {
			id = 99
		}
		if _, err := keeper.Update(t.Context(), person, id, &content, nil); !errors.Is(err, notes.ErrNotFound) {
			t.Errorf("%s：%v", name, err)
		}
	}
	long := strings.Repeat("长", MaxContentRunes+1)
	if _, err := keeper.Update(t.Context(), "主人", note.ID, &long, nil); !errors.Is(err, ErrTooLong) {
		t.Errorf("太长：%v", err)
	}
}
