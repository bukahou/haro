package conversationstore

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

func TestConfirmations(t *testing.T) {
	braintest.CheckConfirmationStore(t, func(t *testing.T) brain.ConfirmationStore {
		store, _ := openTestStore(t)
		return store
	})
}

func mustAdd(t *testing.T, store *SQLiteStore, record brain.ConfirmationRecord) {
	t.Helper()
	record.Tool, record.Arguments, record.Items = "forget", json.RawMessage(`{"ids":[1]}`), []brain.ActionItem{{Label: "不吃香菜"}}
	if err := store.AddConfirmation(record); err != nil {
		t.Fatal(err)
	}
}

func mustLoad(t *testing.T, store *SQLiteStore, person, thread, id string) brain.ConfirmationRecord {
	t.Helper()
	record, ok, err := store.LoadConfirmation(person, thread, id)
	if err != nil || !ok {
		t.Fatalf("读 %s：%v %v", id, ok, err)
	}
	return record
}

// 重启以后：家里提出、问话没说完的作废；问过了的、App 里的照样等着；取走了、没记下结果的写明不知道做没做成。
func TestRecoverConfirmations(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Now()
	waiting := brain.ConfirmationRecord{Person: "主人", ProposedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	for id, source := range map[string]string{"没问完": brain.ViaTerminal, "问过了": brain.ViaTerminal, "App": brain.ViaApp, "做到一半": brain.ViaApp, "做完了": brain.ViaApp} {
		waiting.ActionID, waiting.Source = id, source
		mustAdd(t, store, waiting)
	}
	if err := store.MarkConfirmationsAsked("主人", "", []string{"问过了"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"做到一半", "做完了"} {
		if ok, err := store.TakeConfirmation("主人", "", id, now); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if err := store.FinishConfirmation("主人", "", "做完了", brain.ConfirmationConfirmed, "", now); err != nil {
		t.Fatal(err)
	}
	for range 2 { // 再重启一次也一样
		if _, _, err := store.RecoverConfirmations(now, now); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]struct {
		state  brain.ConfirmationState
		reason brain.ConfirmationReason
	}{"没问完": {brain.ConfirmationCancelled, brain.ReasonNotAsked}, "问过了": {brain.ConfirmationOpen, ""}, "App": {brain.ConfirmationOpen, ""},
		"做到一半": {brain.ConfirmationConfirmed, brain.ReasonOutcomeUnknown}, "做完了": {brain.ConfirmationConfirmed, ""}} {
		if got := mustLoad(t, store, "主人", "", id); got.State != want.state || got.Reason != want.reason {
			t.Errorf("%s：%s %s，应是 %+v", id, got.State, got.Reason, want)
		}
	}
}

// 处理完、过期满 30 天的只剩结果（内容不在库里了），没满的照留；清掉以后不能重新提出来。
func TestPruneConfirmations(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Now()
	month := 30 * 24 * time.Hour
	for id, age := range map[string]time.Duration{"很久以前过期": month + 2*time.Hour, "很久以前取消": month + 2*time.Hour, "昨天过期": 24 * time.Hour, "还在等": 0} {
		at := now.Add(-age)
		mustAdd(t, store, brain.ConfirmationRecord{Person: "主人", ActionID: id, Source: brain.ViaApp, ProposedAt: at, ExpiresAt: at.Add(10 * time.Minute)})
	}
	if _, err := store.CancelConfirmations("主人", "", []string{"很久以前取消"}, "", now.Add(-month-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if cleared, err := store.PruneConfirmations(now.Add(-month)); err != nil || cleared != 2 {
		t.Fatalf("清了 %d 次，%v", cleared, err)
	}
	for id, want := range map[string]brain.ConfirmationState{"很久以前过期": brain.ConfirmationExpired, "很久以前取消": brain.ConfirmationCancelled,
		"昨天过期": brain.ConfirmationExpired, "还在等": brain.ConfirmationOpen} {
		got := mustLoad(t, store, "主人", "", id)
		kept := id == "昨天过期" || id == "还在等"
		if got.StateAt(now) != want || (got.Arguments != nil) != kept || (got.Items != nil) != kept || got.CanRetryAt(now) != (id == "昨天过期") {
			t.Errorf("%s：%+v", id, got)
		}
	}
}

// 删对话时里面还在等的一起作废（恢复以后也不再等），别的对话的不动；彻底删这个人时整行没有了，别人的还在。
func TestConfirmationsFollowThreadsAndPeople(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Now()
	if _, err := store.CreateThread(t.Context(), "主人", "t1", false, now); err != nil {
		t.Fatal(err)
	}
	for _, record := range []brain.ConfirmationRecord{{Person: "主人", Thread: "t1", ActionID: "act_1"}, {Person: "主人", ActionID: "act_1"}, {Person: "老大", ActionID: "act_1"}} {
		record.Source, record.ProposedAt, record.ExpiresAt = brain.ViaApp, now, now.Add(10*time.Minute)
		mustAdd(t, store, record)
	}
	if err := store.DeleteThread(t.Context(), "主人", "t1", now); err != nil {
		t.Fatal(err)
	}
	if err := store.RestoreThread(t.Context(), "主人", "t1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := mustLoad(t, store, "主人", "t1", "act_1"); got.State != brain.ConfirmationCancelled || got.Reason != brain.ReasonThreadDeleted {
		t.Errorf("删了对话，里面等着的：%+v", got)
	}
	if got := mustLoad(t, store, "主人", "", "act_1"); got.State != brain.ConfirmationOpen {
		t.Errorf("别的对话里的不动：%+v", got)
	}
	if err := store.ErasePerson(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.LoadConfirmation("主人", "", "act_1"); ok || err != nil {
		t.Errorf("彻底删了还在：%v %v", ok, err)
	}
	if got := mustLoad(t, store, "老大", "", "act_1"); got.State != brain.ConfirmationOpen {
		t.Errorf("别人的不动：%+v", got)
	}
}

// 没收好、之后再来的那一次：这次启动以后才问的、正在做的不动。
func TestRecoverConfirmationsLeavesNewOnes(t *testing.T) {
	store, _ := openTestStore(t)
	started := time.Now()
	later := started.Add(time.Minute)
	for id, at := range map[string]time.Time{"上次没问完": started.Add(-time.Minute), "正在问": later, "上次做到一半": started.Add(-time.Minute), "正在做": later} {
		mustAdd(t, store, brain.ConfirmationRecord{ActionID: id, Person: "主人", Source: brain.ViaTerminal, ProposedAt: at, ExpiresAt: at.Add(time.Hour)})
	}
	for id, at := range map[string]time.Time{"上次做到一半": started.Add(-time.Second), "正在做": later} {
		if ok, err := store.TakeConfirmation("主人", "", id, at); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if unheard, unknown, err := store.RecoverConfirmations(started, later.Add(time.Minute)); err != nil || unheard != 1 || unknown != 1 {
		t.Errorf("%d %d %v", unheard, unknown, err)
	}
	if got := mustLoad(t, store, "主人", "", "正在问"); got.State != brain.ConfirmationOpen {
		t.Errorf("正在问的：%+v", got)
	}
	if got := mustLoad(t, store, "主人", "", "正在做"); got.Reason != "" {
		t.Errorf("正在做的：%+v", got)
	}
}

// 启动时的清理、补做写不进去：库照样打得开、读得出。
func TestOpenSurvivesFailedUpkeep(t *testing.T) {
	store, path := openTestStore(t)
	for _, statement := range []string{
		`INSERT INTO outreach_early_answers (person, outreach_id, at) VALUES ('主人', 'old', 1)`,
		`INSERT INTO backstory_sources (item_id, person, seq, thread) VALUES (999, '主人', 1, '')`,
		`CREATE TRIGGER full_answers BEFORE DELETE ON outreach_early_answers BEGIN SELECT RAISE(FAIL, '盘满了'); END`,
		`CREATE TRIGGER full_sources BEFORE DELETE ON backstory_sources BEGIN SELECT RAISE(FAIL, '盘满了'); END`,
	} {
		if _, err := store.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	again, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatalf("清理没成不能打不开：%v", err)
	}
	defer again.Close()
	if _, _, err := again.LoadConversation("主人", ""); err != nil {
		t.Error(err)
	}
}
