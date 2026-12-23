package braintest

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/money"
)

// CheckConfirmationStore 是存「等主人确认的操作」的几份实现（对话库、只在内存里的）共同的要求：open 每次交一份空的。
func CheckConfirmationStore(t *testing.T, open func(t *testing.T) brain.ConfirmationStore) {
	now := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	const huge = `{"id":9007199254740993}` // 比浮点数能存准的整数大 1
	propose := func(t *testing.T, store brain.ConfirmationStore, person, thread, id string) brain.ConfirmationRecord {
		t.Helper()
		record := brain.ConfirmationRecord{Person: person, Thread: thread, ActionID: id, Source: brain.ViaTerminal, TerminalID: "客厅", Tool: "delete_note",
			Arguments: json.RawMessage(huge), AppOnly: true, ProposedAt: now, ExpiresAt: now.Add(10 * time.Minute),
			Items: []brain.ActionItem{{Label: "看牙医", At: now, AllDay: true, Scope: "all", Detail: "说明",
				Amount: money.Of(12.5, "USD"), Kind: brain.ItemRecord}}}
		if err := store.AddConfirmation(record); err != nil {
			t.Fatal(err)
		}
		return record
	}
	load := func(t *testing.T, store brain.ConfirmationStore, person, thread, id string) brain.ConfirmationRecord {
		t.Helper()
		record, ok, err := store.LoadConfirmation(person, thread, id)
		if err != nil || !ok {
			t.Fatalf("读 %s：%v %v", id, ok, err)
		}
		return record
	}

	t.Run("存进去的读出来一样，编号只在一条对话里不重复", func(t *testing.T) {
		store := open(t)
		want := propose(t, store, "主人", "", "act_1")
		propose(t, store, "主人", "t1", "act_1")
		propose(t, store, "老大", "", "act_1")
		if err := store.AddConfirmation(want); !errors.Is(err, brain.ErrConfirmationExists) {
			t.Errorf("同一个编号存两次：%v", err)
		}
		got := load(t, store, "主人", "", "act_1")
		if got.State != brain.ConfirmationOpen || string(got.Arguments) != huge || got.Tool != want.Tool || got.Source != want.Source ||
			got.TerminalID != want.TerminalID || !got.AppOnly || got.Asked || !got.ProposedAt.Equal(want.ProposedAt) || !got.ExpiresAt.Equal(want.ExpiresAt) ||
			len(got.Items) != 1 || got.Items[0].Label != "看牙医" || !got.Items[0].At.Equal(now) || got.Items[0].Amount != want.Items[0].Amount ||
			!got.DecidedAt.IsZero() || !got.FinishedAt.IsZero() {
			t.Errorf("读出来：%+v", got)
		}
		if _, ok, err := store.LoadConfirmation("主人", "", "act_9"); ok || err != nil {
			t.Errorf("没有的：%v %v", ok, err)
		}
	})
	t.Run("取走只有一次，记下结果", func(t *testing.T) {
		store := open(t)
		propose(t, store, "主人", "", "act_1")
		var taken atomic.Int32
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if ok, err := store.TakeConfirmation("主人", "", "act_1", now); err == nil && ok {
					taken.Add(1)
				}
			})
		}
		wg.Wait()
		if taken.Load() != 1 {
			t.Fatalf("同时取走了 %d 次", taken.Load())
		}
		if got := load(t, store, "主人", "", "act_1"); got.State != brain.ConfirmationConfirmed || got.DecidedAt.IsZero() || !got.FinishedAt.IsZero() {
			t.Errorf("取走了、正在做：%+v", got)
		}
		if err := store.FinishConfirmation("主人", "", "act_1", brain.ConfirmationFailed, brain.ReasonExecutionFailed, now); err != nil {
			t.Fatal(err)
		}
		if got := load(t, store, "主人", "", "act_1"); got.State != brain.ConfirmationFailed || got.Reason != brain.ReasonExecutionFailed || got.FinishedAt.IsZero() {
			t.Errorf("没做成：%+v", got)
		}
		if n, err := store.CancelConfirmations("主人", "", []string{"act_1"}, "", now); n != 0 || err != nil {
			t.Errorf("做过的不能再作废：%d %v", n, err)
		}
	})
	t.Run("还在等的、作废、过期", func(t *testing.T) {
		store := open(t)
		for _, id := range []string{"act_1", "act_2", "act_3"} {
			propose(t, store, "主人", "", id)
		}
		propose(t, store, "主人", "t1", "act_1")
		propose(t, store, "老大", "", "act_1")
		everywhere := func(at time.Time) []string {
			open, err := store.AllOpenConfirmations("主人", at)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, record := range open {
				ids = append(ids, record.Thread+"/"+record.ActionID)
			}
			return ids
		}
		waiting := func(at time.Time) []string {
			open, err := store.OpenConfirmations("主人", "", at)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, record := range open {
				ids = append(ids, record.ActionID)
			}
			return ids
		}
		if n, err := store.CancelConfirmations("主人", "", []string{"act_2", "act_9"}, brain.ReasonNotAsked, now); n != 1 || err != nil {
			t.Fatalf("作废：%d %v", n, err)
		}
		if got := waiting(now); !slices.Equal(got, []string{"act_1", "act_3"}) {
			t.Errorf("还在等的：%v", got)
		}
		if got := everywhere(now); !slices.Equal(got, []string{"/act_1", "/act_3", "t1/act_1"}) {
			t.Errorf("每条对话里还在等的（别人的不算）：%v", got)
		}
		if n, _ := store.CancelConfirmations("主人", "", nil, "", now); n != 0 {
			t.Errorf("一个编号都没给时不作废：%d", n)
		}
		late := now.Add(10 * time.Minute) // 正好到点就算过期
		if got := waiting(late); len(got) != 0 {
			t.Errorf("过期了的不算在等：%v", got)
		}
		if got := everywhere(late); len(got) != 0 {
			t.Errorf("过期了的不算在等：%v", got)
		}
		if ok, err := store.TakeConfirmation("主人", "", "act_1", late); ok || err != nil {
			t.Errorf("过期了取不走：%v %v", ok, err)
		}
		if got := load(t, store, "主人", "", "act_2"); got.State != brain.ConfirmationCancelled || got.Reason != brain.ReasonNotAsked || got.CanRetryAt(late) {
			t.Errorf("作废的：%+v", got)
		}
	})
	t.Run("过期的能重新提出来，只成一次", func(t *testing.T) {
		store := open(t)
		propose(t, store, "主人", "", "act_1")
		later := now.Add(time.Hour)
		fresh := []brain.ActionItem{{Label: "看牙医（改期）"}}
		if ok, err := store.ReopenConfirmation("主人", "", "act_1", fresh, now, later); ok || err != nil {
			t.Errorf("还没过期的不用重新提：%v %v", ok, err)
		}
		if !load(t, store, "主人", "", "act_1").CanRetryAt(later) {
			t.Error("过期了、内容还在的能重新提")
		}
		for i, want := range []bool{true, false} {
			if ok, err := store.ReopenConfirmation("主人", "", "act_1", fresh, later, later.Add(10*time.Minute)); ok != want || err != nil {
				t.Errorf("第 %d 次重新提：%v %v", i+1, ok, err)
			}
		}
		got := load(t, store, "主人", "", "act_1")
		if got.StateAt(later) != brain.ConfirmationOpen || got.Items[0].Label != "看牙医（改期）" || got.Source != brain.ViaApp || string(got.Arguments) != huge {
			t.Errorf("重新等确认，内容是现在的：%+v", got)
		}
	})
	t.Run("记下问过主人", func(t *testing.T) {
		store := open(t)
		propose(t, store, "主人", "", "act_1")
		propose(t, store, "主人", "", "act_2")
		if err := store.MarkConfirmationsAsked("主人", "", []string{"act_1"}); err != nil {
			t.Fatal(err)
		}
		if !load(t, store, "主人", "", "act_1").Asked || load(t, store, "主人", "", "act_2").Asked {
			t.Error("只记问过的那一次")
		}
	})
}
