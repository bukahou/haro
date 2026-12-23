package calendar

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/retention"
)

const keepMonth = 30 * 24 * time.Hour

// written 是日程、提醒、改动记录里哪儿还写着 text。
func (f *fixture) written(t *testing.T, text string) (places []string) {
	t.Helper()
	for place, query := range map[string]string{"events": `SELECT COUNT(*) FROM events WHERE title || location || notes LIKE ?`, "reminders": `SELECT COUNT(*) FROM reminders WHERE text LIKE ?`,
		"change_items": `SELECT COUNT(*) FROM change_items WHERE COALESCE(before_state, '') || COALESCE(after_state, '') LIKE ?`,
		"changes":      `SELECT COUNT(*) FROM changes WHERE extra LIKE ?`} {
		var count int
		if err := f.calendar.store.db.QueryRowContext(t.Context(), query, "%"+text+"%").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count > 0 {
			places = append(places, fmt.Sprintf("%s %d", place, count))
		}
	}
	return places
}

func (f *fixture) lastDeletion(t *testing.T, id string) changes.Change {
	t.Helper()
	list, err := f.calendar.Changes(t.Context(), "主人", changes.Query{Limit: 100, Actions: []changes.Action{changes.ActionDeleted}})
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range list {
		if change.Items[0].ID == id {
			return change
		}
	}
	t.Fatalf("没有删掉 %s 的改动", id)
	return changes.Change{}
}

// 删掉满 30 天的日程、提醒彻底删：日程、终端那边的提醒、改动记录里存着的内容；没到期的、在用的、别人的不动。到期了的撤销不了、恢复不了。
func TestPurgeDeletedEvents(t *testing.T) {
	f := newFixtureAt(t, time.UTC, filepath.Join(t.TempDir(), "notes.db"))
	f.calendar.kept = retention.NewWindow(keepMonth, 0, func() time.Time { return f.now })
	ctx := t.Context()
	add := func(person, title string) Event {
		t.Helper()
		start := f.now.AddDate(1, 0, 0) // 一年以后：到期以后还没响
		event, err := f.calendar.Create(ctx, person, Input{Title: title, Notes: title + "的备注", Start: start, End: start.Add(time.Hour), Alerts: []time.Duration{time.Hour}, AlertTerminal: true})
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	due, edge, live, other := add("主人", "体检"), add("主人", "搬家"), add("主人", "婚礼"), add("客人", "客人的")
	if len(f.written(t, "体检")) != 4 { // 同一个时间：后加的两条记着和它撞了
		t.Fatalf("对照：%v", f.written(t, "体检"))
	}
	reminder, err := f.desk.Set(ctx, "主人", reminders.Request{Text: "吃药", At: f.now.AddDate(1, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.calendar.Sync(ctx, "主人", "icloud", "家里", []SyncedEvent{{ExternalID: "a", Title: "同步的", Start: f.now, End: f.now.Add(time.Hour)}, {ExternalID: "b", Title: "又同步", Start: f.now, End: f.now.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.calendar.Delete(ctx, "主人", due.ID, Scope{}), f.calendar.Delete(ctx, "客人", other.ID, Scope{})); err != nil {
		t.Fatal(err)
	}
	if _, err := f.desk.Cancel(ctx, "主人", reminder.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.calendar.Sync(ctx, "主人", "icloud", "家里", nil); err != nil { // 手机上都删了
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Second)
	if err := f.calendar.Delete(ctx, "主人", edge.ID, Scope{}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(keepMonth - 2*time.Second)
	if purged, err := f.calendar.Purge(ctx, f.now.Add(-keepMonth)); err != nil || purged != 0 {
		t.Fatalf("还没满就删了 %d 条：%v", purged, err)
	}
	if status := f.lastDeletion(t, due.ID).Status; !status.CanUndo || !status.Until.Equal(f.now.Add(time.Second)) {
		t.Errorf("最后一秒还撤得了：%+v", status)
	}
	f.now = f.now.Add(time.Second)
	if _, err := f.calendar.UndoChange(ctx, "主人", f.lastDeletion(t, due.ID).ID); !errors.Is(err, changes.ErrExpired) {
		t.Errorf("到期了、还没清的也撤不了：%v", err)
	}
	if _, err := f.desk.Restore(ctx, "主人", reminder.ID); err == nil {
		t.Error("到期了的提醒不给恢复")
	}
	// 手机上又有了的：同步回来，不删
	if result, err := f.calendar.Sync(ctx, "主人", "icloud", "家里", []SyncedEvent{{ExternalID: "b", Title: "又同步", Start: f.now, End: f.now.Add(time.Hour)}}); err != nil || result.Updated != 1 {
		t.Fatal(result, err)
	}
	if purged, err := f.calendar.Purge(ctx, f.now.Add(-keepMonth)); err != nil || purged != 4 {
		t.Fatalf("应删 4 条（体检、吃药、客人的、同步的），删了 %d：%v", purged, err)
	}
	for _, text := range []string{"体检", "吃药", "客人的"} {
		if places := f.written(t, text); len(places) != 0 {
			t.Errorf("%q 还留在 %v", text, places)
		}
	}
	if places := f.written(t, "同步的"); len(places) != 0 {
		t.Errorf("同步进来的还留在 %v", places)
	}
	if places := strings.Join(f.written(t, "搬家"), " "); !strings.Contains(places, "changes 1") {
		t.Errorf("没到期的撞车照样记着：%s", places)
	}
	for _, text := range []string{"搬家", "婚礼", "又同步"} {
		if len(f.written(t, text)) == 0 {
			t.Errorf("%q 不该动", text)
		}
	}
	if _, err := f.calendar.UndoChange(ctx, "主人", f.lastDeletion(t, edge.ID).ID); err != nil {
		t.Errorf("没到期的照样找得回来：%v", err)
	}
	if _, err := f.calendar.Get(ctx, "主人", live.ID); err != nil {
		t.Error(err)
	}
	if armed, err := f.scheduler.EventReminders(ctx, live.ID); err != nil || len(armed) != 1 {
		t.Errorf("在用的提醒还挂着：%+v %v", armed, err)
	}
	if purged, err := f.calendar.Purge(ctx, f.now.Add(1000*24*time.Hour)); err != nil || purged != 0 {
		t.Errorf("在用的永远不删：%d %v", purged, err)
	}
}

// 清理和撤销、同步、新建同时来：撤销成了的一定还在，在用的一条不少。
func TestPurgeWhileUndoing(t *testing.T) {
	for seed := range uint64(8) {
		random := rand.New(rand.NewPCG(seed, 9))
		f := newFixtureAt(t, time.UTC, filepath.Join(t.TempDir(), "notes.db"))
		f.calendar.kept = retention.NewWindow(keepMonth, 0, func() time.Time { return f.now })
		ctx := t.Context()
		var deletions []changes.Change
		for i := range 30 {
			event, err := f.calendar.Create(ctx, "主人", Input{Title: fmt.Sprintf("事%02d", i), Start: f.now, End: f.now})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.calendar.Delete(ctx, "主人", event.ID, Scope{}); err != nil {
				t.Fatal(err)
			}
			deletions = append(deletions, f.lastDeletion(t, event.ID))
		}
		var phone []SyncedEvent
		for i := range 20 {
			phone = append(phone, SyncedEvent{ExternalID: fmt.Sprint(i), Title: fmt.Sprintf("手机%02d", i), Start: f.now, End: f.now})
		}
		if _, err := f.calendar.Sync(ctx, "主人", "icloud", "家里", phone); err != nil {
			t.Fatal(err)
		}
		if _, err := f.calendar.Sync(ctx, "主人", "icloud", "家里", nil); err != nil {
			t.Fatal(err)
		}
		cutoff := f.now // 都到期了（钟没拨：撤销那边还没到期，和清理抢）
		random.Shuffle(len(deletions), func(i, j int) { deletions[i], deletions[j] = deletions[j], deletions[i] })
		restored := make([]bool, len(deletions))
		var work sync.WaitGroup
		work.Go(func() {
			for range 5 {
				if _, err := f.calendar.Purge(ctx, cutoff); err != nil {
					t.Error(err)
				}
			}
		})
		work.Go(func() {
			for i, change := range deletions[:15] {
				_, err := f.calendar.UndoChange(ctx, "主人", change.ID)
				if restored[i] = err == nil; err != nil && !errors.Is(err, changes.ErrExpired) {
					t.Error(err)
				}
			}
		})
		work.Go(func() {
			if _, err := f.calendar.Sync(ctx, "主人", "icloud", "家里", phone); err != nil {
				t.Error(err)
			}
		})
		work.Wait()
		for i, change := range deletions[:15] {
			if _, err := f.calendar.Get(ctx, "主人", change.Items[0].ID); (err == nil) != restored[i] {
				t.Errorf("种子 %d：撤销说成了 %v，实际 %v", seed, restored[i], err)
			}
		}
		if places := strings.Join(f.written(t, "手机"), " "); !strings.Contains(places, "events 20") {
			t.Errorf("种子 %d：同步进来的都在：%s", seed, places)
		}
	}
}
