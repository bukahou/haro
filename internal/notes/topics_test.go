package notes

import (
	"cmp"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/retention"
)

const keepDays = 30 * 24 * time.Hour

// clocked 是钟能拨、忘掉的留 30 天的记事库。
func clocked(t *testing.T) (*SQLiteStore, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	store, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "notes.db"), WithRetention(retention.NewWindow(keepDays, 0, func() time.Time { return now })), WithClock(func() time.Time { return now }),
		WithHousehold(func(person string) bool { return person == "主人" }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, &now
}

func save(t *testing.T, store *SQLiteStore, note NewNote) Note {
	t.Helper()
	note.Person, note.Source = cmp.Or(note.Person, "主人"), cmp.Or(note.Source, SourceModel)
	saved, err := store.Save(t.Context(), note)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

// stored 判断库里哪儿还存着这段字：记事、改动记录。
func stored(t *testing.T, store *SQLiteStore, text string) bool {
	t.Helper()
	var found bool
	if err := store.db.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM notes WHERE content LIKE '%' || ?1 || '%') OR EXISTS
		(SELECT 1 FROM change_items WHERE COALESCE(before_state, '') || COALESCE(after_state, '') LIKE '%' || ?1 || '%')`, text).Scan(&found); err != nil {
		t.Fatal(err)
	}
	return found
}

// 忘掉满 30 天的彻底删：那一条、向量、改动记录里存着的内容（改之前的也算）；没到 30 天的、没忘的、别人的一条都不动。删了的撤销不了、找不回来。
func TestPurgeForgotten(t *testing.T) {
	store, now := clocked(t)
	ctx := t.Context()
	old, kept, live := save(t, store, NewNote{Content: "停车在 B2"}), save(t, store, NewNote{Content: "钥匙在抽屉"}), save(t, store, NewNote{Content: "对花生过敏"})
	other := save(t, store, NewNote{Person: "客人", Content: "客人的事"})
	for _, note := range []Note{old, kept, live, other} {
		if saved, err := store.SaveVector(ctx, note, "m", []float32{1, 2}); err != nil || !saved {
			t.Fatal(saved, err)
		}
	}
	changed := old
	changed.Content = "停车在 B3"
	if _, err := store.Update(ctx, "主人", changed); err != nil {
		t.Fatal(err)
	}
	for _, note := range []Note{old, other} {
		if _, err := store.Delete(ctx, note.Person, note.ID); err != nil {
			t.Fatal(err)
		}
	}
	*now = now.Add(time.Second)
	if _, err := store.Delete(ctx, "主人", kept.ID); err != nil {
		t.Fatal(err)
	}
	deletion := func(id int64) changes.Change {
		t.Helper()
		list, err := store.ChangeLog().List(ctx, viewerOf(store, "主人"), changes.Query{Limit: 50, Actions: []changes.Action{changes.ActionDeleted}})
		at := slices.IndexFunc(list, func(change changes.Change) bool { return change.Items[0].ID == itemID(id) })
		if err != nil || at < 0 {
			t.Fatal(list, err)
		}
		return list[at]
	}
	*now = now.Add(keepDays - 2*time.Second) // 差一秒满
	if purged, err := store.Purge(ctx, now.Add(-keepDays)); err != nil || purged != 0 {
		t.Fatalf("还没满 30 天就删了 %d 条：%v", purged, err)
	}
	if status := deletion(old.ID).Status; !status.CanUndo || !status.Until.Equal(now.Add(time.Second)) {
		t.Errorf("最后一秒还撤得了，写明到什么时候：%+v", status)
	}
	*now = now.Add(time.Second)
	if _, err := store.Restore(ctx, "主人", old.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("到期了、还没清到的也不给找回：%v", err)
	}
	if deletion(old.ID).Status.CanUndo {
		t.Error("到期了的删除撤销不了")
	}
	if purged, err := store.Purge(ctx, now.Add(-keepDays)); err != nil || purged != 2 {
		t.Fatalf("应删两条（主人的、客人的），删了 %d：%v", purged, err)
	}
	for _, text := range []string{"停车在 B2", "停车在 B3", "客人的事"} {
		if stored(t, store, text) {
			t.Errorf("还留着 %q", text)
		}
	}
	if change := deletion(old.ID); change.Status.CanUndo || !change.Items[0].Cleared {
		t.Errorf("改动还在，内容清掉了：%+v", change)
	}
	if _, err := store.ChangeLog().Undo(ctx, viewerOf(store, "主人"), deletion(old.ID).ID); err == nil {
		t.Error("彻底删了的不能撤销出来")
	}
	if vectors, err := store.Vectors(ctx, "m"); err != nil || len(vectors) != 1 || vectors[0].ID != live.ID {
		t.Errorf("在用的向量：%+v %v", vectors, err)
	}
	if restored, err := store.Restore(ctx, "主人", kept.ID); err != nil || restored.Content != "钥匙在抽屉" {
		t.Errorf("没到 30 天的找得回来：%+v %v", restored, err)
	}
	if vector, err := store.Vector(ctx, kept.ID, "m"); err != nil || len(vector) != 2 {
		t.Errorf("它的向量还在：%v %v", vector, err)
	}
	*now = now.Add(100 * 24 * time.Hour)
	if purged, err := store.Purge(ctx, now.Add(-keepDays)); err != nil || purged != 0 || len(contents(t, store, "主人")) != 2 {
		t.Errorf("在用的不会删：%d %v %q", purged, err, contents(t, store, "主人"))
	}
}

// 分组不算改动；后台补的不盖主人换过的；看过没看过只管模型自己记的。
func TestTopicsAndSeen(t *testing.T) {
	store, now := clocked(t)
	ctx := t.Context()
	said := *now
	asked := save(t, store, NewNote{Content: "车位 B2", Source: SourceOwner, Topic: memorytopic.Kept})
	mine := save(t, store, NewNote{Content: "在学潜水", SaidIn: "thread", SaidAt: said})
	shared, err := store.Save(ctx, NewNote{Content: "全家的", Source: SourceModel})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := store.Untopiced(ctx, "主人", 10); err != nil || len(found) != 2 {
		t.Fatalf("没分组的：%+v %v", found, err)
	}
	if err := store.SetTopic(ctx, "主人", mine.ID, memorytopic.Recent); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(store.FillTopic(ctx, "主人", mine.ID, memorytopic.You), store.FillTopic(ctx, "主人", shared.ID, memorytopic.Home)); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, "主人", []int64{mine.ID, shared.ID})
	if err != nil || got[0].Topic != memorytopic.Recent || got[1].Topic != memorytopic.Home || got[0].SaidIn != "thread" || !got[0].SaidAt.Equal(said) {
		t.Errorf("分组：%+v %v", got, err)
	}
	if list, err := store.ChangeLog().List(ctx, viewerOf(store, "主人"), changes.Query{Limit: 10}); err != nil || len(list) != 3 || !list[1].Status.CanUndo {
		t.Errorf("换组不记改动，原来的照样能撤：%+v %v", list, err)
	}
	if err := store.SetTopic(ctx, "客人", mine.ID, memorytopic.You); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人的换不了：%v", err)
	}
	fresh, err := store.NewByModel(ctx, "主人", now.Add(time.Hour), 10)
	if err != nil || len(fresh) != 2 || slices.ContainsFunc(fresh, func(note Note) bool { return note.ID == asked.ID }) {
		t.Errorf("没看过的：%+v %v", fresh, err)
	}
	if err := store.MarkSeen(ctx, "客人", []int64{mine.ID, shared.ID}); err != nil {
		t.Fatal(err)
	}
	if count, _ := store.Unseen(ctx, "主人"); count != 2 {
		t.Errorf("别人报的不算：%d", count)
	}
	if err := store.MarkSeen(ctx, "主人", []int64{mine.ID, 999}); err != nil {
		t.Fatal(err)
	}
	if count, _ := store.Unseen(ctx, "主人"); count != 1 {
		t.Errorf("还有 %d 条没看过", count)
	}
	if found, err := store.SaidIn(ctx, "主人", "thread", []time.Time{said}); err != nil || len(found) != 1 || found[0].ID != mine.ID {
		t.Errorf("那一轮记下的：%+v %v", found, err)
	}
}

// 合起来是一次改动，撤销就都回来；整理的时候主人改过、忘掉了的，什么都不动。
func TestCombine(t *testing.T) {
	store, _ := clocked(t)
	ctx := t.Context()
	a, b, _ := save(t, store, NewNote{Content: "早上喝咖啡", Resident: true}), save(t, store, NewNote{Content: "咖啡不加糖", Resident: true}), save(t, store, NewNote{Content: "住横滨"})
	stale := b
	stale.Content = "咖啡加糖"
	if _, err := store.Combine(ctx, "主人", a, "合", []Note{stale}); !errors.Is(err, ErrNotFound) || !slices.Contains(contents(t, store, "主人"), "早上喝咖啡") {
		t.Fatalf("对不上的不动：%v %q", err, contents(t, store, "主人"))
	}
	if _, err := store.Combine(ctx, "客人", a, "合", []Note{b}); !errors.Is(err, ErrNotFound) {
		t.Errorf("别人的不动：%v", err)
	}
	combined, err := store.Combine(ctx, "主人", a, "早上喝咖啡，不加糖", []Note{b})
	if err != nil || combined.ID != a.ID || !combined.Resident || !slices.Equal(contents(t, store, "主人"), []string{"住横滨", "早上喝咖啡，不加糖"}) {
		t.Fatalf("%+v %v %q", combined, err, contents(t, store, "主人"))
	}
	list, err := store.ChangeLog().List(ctx, viewerOf(store, "主人"), changes.Query{Limit: 1})
	if err != nil || len(list) != 1 || !CombinedInChange(list[0]) || !list[0].Status.CanUndo {
		t.Fatalf("%+v %v", list, err)
	}
	if _, err := store.ChangeLog().Undo(ctx, viewerOf(store, "主人"), list[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, store, "主人"); !slices.Equal(got, []string{"住横滨", "咖啡不加糖", "早上喝咖啡"}) {
		t.Errorf("撤销以后：%q", got)
	}
}
