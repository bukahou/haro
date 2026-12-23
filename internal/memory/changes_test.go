package memory

import (
	"testing"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/notes"
)

// 撤销以后按意思找也跟上：撤了「忘掉」马上又找得到（向量还在，不用重算），撤了「记住」就找不到。
func TestUndoKeepsTheIndexInStep(t *testing.T) {
	store := openNotes(t)
	embedder := &scriptedEmbedder{vectors: embeddings}
	keeper := NewKeeper(store, embedder, nil, 20, quiet)
	car, err := keeper.Remember(t.Context(), "主人", Input{Content: "车停在 C3 的 7 号位", Source: notes.SourceOwner, Carry: CarryNone})
	if err != nil {
		t.Fatal(err)
	}
	found := func() bool {
		t.Helper()
		recollection, err := keeper.Recall(t.Context(), "主人", "我车停哪了")
		if err != nil || !recollection.ByMeaning {
			t.Fatalf("%+v %v", recollection, err)
		}
		return len(recollection.Notes) == 1 && recollection.Notes[0].ID == car.ID
	}
	if !found() {
		t.Fatal("对照：记住以后应找得到")
	}
	if _, err := keeper.Forget(t.Context(), "主人", car.ID); err != nil {
		t.Fatal(err)
	}
	if found() {
		t.Error("忘掉了还找得到")
	}
	list, err := keeper.Changes(t.Context(), "主人", changes.Query{Limit: 10})
	if err != nil || len(list) != 2 {
		t.Fatalf("记住、忘掉各一条：%+v %v", list, err)
	}
	embedded := embedder.callCount()
	if _, err := keeper.UndoChange(t.Context(), "主人", list[0].ID); err != nil {
		t.Fatal(err)
	}
	if !found() || embedder.callCount() != embedded+1 { // 多的一次是上面问句的
		t.Errorf("撤了「忘掉」应马上找得到、不重算（算了 %d 次）", embedder.callCount()-embedded)
	}
	if _, err := keeper.UndoChange(t.Context(), "主人", list[1].ID); err != nil {
		t.Fatal(err)
	}
	if found() || keeper.index.Len() != 0 {
		t.Error("撤了「记住」还找得到")
	}
	if change, err := keeper.RedoChange(t.Context(), "主人", list[1].ID); err != nil || change.Status.State != changes.StateCurrent || !found() {
		t.Errorf("再找回来：%+v %v", change.Status, err)
	}
}
