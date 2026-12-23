package conversationstore

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 没有哪一句用上的才删：完整记录里的（只记第一张的旧写法、几张的）、换掉的旧回答里的都算用上；别人的、别的对话的占不住；要占的有一张不在就一张都不占。
func TestDeleteUnsentAttachments(t *testing.T) {
	ctx := t.Context()
	store, _ := openTestStore(t)
	now := time.Unix(1_700_000_000, 0)
	add := func(person, id string, age time.Duration) {
		t.Helper()
		if err := store.AddAttachment(ctx, Attachment{ID: id, Person: person, Thread: "t1", CreatedAt: now.Add(-age)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"single", "first", "second", "replaced", "unsent", "exactly"} {
		add("主人", id, 24*time.Hour)
	}
	add("主人", "fresh", 24*time.Hour-time.Second)
	add("别人", "his", 24*time.Hour)
	turn := func(seq int, message brain.ChatMessage) brain.ConversationTurn {
		return brain.ConversationTurn{Seq: seq, At: now, Via: brain.ViaApp, Messages: []brain.ChatMessage{message, {Role: brain.RoleAssistant, Text: "好。"}}}
	}
	history := []brain.ConversationTurn{turn(1, brain.ChatMessage{Role: brain.RoleUser, Text: "一张", Attachment: "single"}),
		turn(2, brain.ChatMessage{Role: brain.RoleUser, Text: "两张", Attachment: "first", Attachments: []brain.Attachment{{ID: "first"}, {ID: "second"}}})}
	if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: "t1", TurnCount: 2, UpdatedAt: now, History: history}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO turn_versions (person, seq, version, messages) VALUES ('主人', 1, 1, '[{"role":"user","attachment":"replaced"}]')`); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		person, thread string
		ids            []string
		missing        int
	}{
		"别人的":   {"主人", "t1", []string{"unsent", "his"}, 1},
		"别的对话的": {"主人", "t2", []string{"unsent"}, 0},
	} {
		if claimed, missing, err := store.ClaimAttachments(ctx, c.person, c.thread, c.ids, now); err != nil || missing != c.missing || claimed != nil {
			t.Errorf("%s：%v 第 %d 张 %v", name, claimed, missing, err)
		}
	}
	deleted, err := store.DeleteUnsentAttachments(ctx, now.Add(-24*time.Hour))
	slices.Sort(deleted)
	if err != nil || !slices.Equal(deleted, []string{"exactly", "his", "unsent"}) { // 上面没占成的，不算占住过
		t.Errorf("删掉的：%v %v", deleted, err)
	}
}

// 发送和清理同时来：要么占住了、没删，要么删了、占不住 —— 不会占住了又被删。
func TestClaimingRacesWithCleaning(t *testing.T) {
	ctx := t.Context()
	store, _ := openTestStore(t)
	now := time.Now()
	const count = 40
	for i := range count {
		if err := store.AddAttachment(ctx, Attachment{ID: fmt.Sprintf("p%02d", i), Person: "主人", Thread: "t1", CreatedAt: now.Add(-48 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	var both sync.WaitGroup
	claimed, deleted := map[string]bool{}, map[string]bool{}
	both.Go(func() {
		for i := range count {
			id := fmt.Sprintf("p%02d", i)
			if _, missing, err := store.ClaimAttachments(ctx, "主人", "t1", []string{id}, now); err != nil {
				t.Error(err)
			} else if missing < 0 {
				claimed[id] = true
			}
		}
	})
	both.Go(func() {
		for range 20 {
			ids, err := store.DeleteUnsentAttachments(ctx, now.Add(-24*time.Hour))
			if err != nil {
				t.Error(err)
			}
			for _, id := range ids {
				deleted[id] = true
			}
		}
	})
	both.Wait()
	if len(claimed)+len(deleted) != count {
		t.Errorf("占住 %d 张、删了 %d 张，一共应是 %d", len(claimed), len(deleted), count)
	}
	for id := range claimed {
		if _, err := store.AttachmentOf(ctx, "主人", id); err != nil || deleted[id] {
			t.Errorf("占住了的 %s 不见了：%v", id, err)
		}
	}
}
