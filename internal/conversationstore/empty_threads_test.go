package conversationstore

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// emptied 清一次一句都没说过、满一天的对话，返回清掉的是哪几条。
func emptied(t *testing.T, store *SQLiteStore, now time.Time) (cleared []string) {
	t.Helper()
	before := now.Add(-24 * time.Hour)
	listed, err := store.EmptyThreads(t.Context(), before)
	if err != nil {
		t.Fatal(err)
	}
	full, err := store.FullEmptyThreads(t.Context(), before)
	if err != nil || full.Count != len(listed) || len(listed) > 0 && !full.Oldest.Equal(listed[0].CreatedAt) {
		t.Fatalf("数的和列的不一样：%+v %+v %v", full, listed, err)
	}
	for _, thread := range listed {
		gone, err := store.DeleteEmptyThread(t.Context(), thread.Person, thread.ID, before)
		if err != nil || !gone {
			t.Fatalf("清 %s：%v %v", thread.ID, gone, err)
		}
		cleared = append(cleared, thread.Person+"/"+thread.ID)
	}
	return cleared
}

// 只清一句都没说过、满一天的：没满一天的、说过话的、动过的、有东西挂着的都不动；没发出去的图、文件跟着没（文件记着等着删），别人的、别的对话的不动。再清一次没有了。
func TestClearEmptyThreads(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Unix(1_700_000_000, 0).UTC()
	old := now.Add(-24 * time.Hour)
	run := func(statement string, args ...any) {
		t.Helper()
		if _, err := store.db.ExecContext(t.Context(), statement, args...); err != nil {
			t.Fatalf("%s：%v", statement, err)
		}
	}
	thread := func(id string, created time.Time) {
		t.Helper()
		if _, err := store.CreateThread(t.Context(), "主人", id, false, created); err != nil {
			t.Fatal(err)
		}
	}
	attach := func(person, thread, id string, created time.Time) {
		t.Helper()
		if err := store.AddAttachment(t.Context(), Attachment{ID: id, Person: person, Thread: thread, Kind: "pdf", CreatedAt: created}); err != nil {
			t.Fatal(err)
		}
	}
	// 清的
	thread("空的", old)
	thread("更早的", old.Add(-time.Hour))
	thread("选了没发", old)
	attach("主人", "选了没发", "unsent", old)
	if _, err := store.CreateThread(t.Context(), "主人", "无痕的", true, old); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateThread(t.Context(), "太太", "空的", false, old); err != nil { // 编号一样，不是同一个人的
		t.Fatal(err)
	}
	attach("太太", "说过话的", "hers", old)
	// 不清的：每一种动过的、有东西挂着的各一条
	kept := map[string]func(id string){
		"差一秒满一天": func(id string) { run(`UPDATE threads SET created_at = created_at + 1 WHERE thread = ?`, id) },
		"起了标题": func(id string) {
			if err := store.SetThreadTitle(t.Context(), "主人", id, "旅行"); err != nil {
				t.Fatal(err)
			}
		},
		"选了难题": func(id string) {
			if err := store.SetThreadTier(t.Context(), "主人", id, brain.TierHard); err != nil {
				t.Fatal(err)
			}
		},
		"选回日常": func(id string) {
			if err := store.SetThreadTier(t.Context(), "主人", id, brain.TierDaily); err != nil {
				t.Fatal(err)
			}
		},
		"删了的": func(id string) {
			if err := store.DeleteThread(t.Context(), "主人", id, now); err != nil {
				t.Fatal(err)
			}
		},
		"刚传了文件": func(id string) { attach("主人", id, "fresh", old.Add(time.Second)) },
		"文件占住了": func(id string) {
			attach("主人", id, "claimed", old)
			if _, missing, err := store.ClaimAttachments(t.Context(), "主人", id, []string{"claimed"}, now); err != nil || missing >= 0 {
				t.Fatal(missing, err)
			}
		},
		"说过话的": func(id string) {
			if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: id, TurnCount: 1, UpdatedAt: now, History: []brain.ConversationTurn{
				{Seq: 1, At: now, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "你好"}}}}}); err != nil {
				t.Fatal(err)
			}
		},
		"答到一半断了": func(id string) {
			if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: id, UpdatedAt: now, OpenTurns: []brain.ConversationTurn{{At: now, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "你好"}}}}}); err != nil {
				t.Fatal(err)
			}
		},
		"只剩完整记录": func(id string) {
			run(`INSERT INTO transcript (person, seq, thread, messages) VALUES ('主人', 90, ?, '[]')`, id)
		},
		"等着确认": func(id string) {
			run(`INSERT INTO confirmations (person, thread, action_id, source, tool, proposed_at, expires_at, state) VALUES ('主人', ?, 'act_1', 'app', 'x', 0, 0, 'open')`, id)
		},
		"有轮说了别记": func(id string) {
			run(`INSERT INTO unremembered_turns (person, thread, at) VALUES ('主人', ?, 1)`, id)
		},
		"背景从它来": func(id string) {
			run(`INSERT INTO backstory_sources (item_id, person, seq, thread) VALUES ('b1', '主人', 91, ?)`, id)
		},
		"旧背景从它来": func(id string) {
			run(`INSERT INTO backstory_items (id, person, text, source_thread, position, updated_at) VALUES ('b2', '主人', '养猫', ?, 0, 0)`, id)
		},
	}
	for id, touch := range kept {
		thread(id, old)
		touch(id)
	}
	if got, want := emptied(t, store, now), []string{"主人/更早的", "主人/无痕的", "主人/空的", "主人/选了没发", "太太/空的"}; !slices.Equal(got, want) {
		t.Errorf("清掉的是 %v，应是 %v", got, want)
	}
	if again := emptied(t, store, now); len(again) != 0 {
		t.Errorf("再清一次：%v", again)
	}
	left, err := store.Threads(t.Context(), "主人", true)
	if err != nil || len(left) != len(kept) {
		t.Errorf("应剩 %d 条：%d 条 %v", len(kept), len(left), err)
	}
	for id := range kept { // 点着名清也不清
		if gone, err := store.DeleteEmptyThread(t.Context(), "主人", id, old); err != nil || gone {
			t.Errorf("%s 不该清：%v %v", id, gone, err)
		}
	}
	if gone, err := store.DeleteEmptyThread(t.Context(), "主人", brain.VoiceThread, now); err != nil || gone {
		t.Errorf("语音那条永远不清：%v %v", gone, err)
	}
	var removed []string
	if count, err := store.RemovePurgedImages(t.Context(), func(id string) error { removed = append(removed, id); return nil }); err != nil || count != 1 || !slices.Equal(removed, []string{"unsent"}) {
		t.Errorf("跟着没的文件：%v %v", removed, err)
	}
	for _, id := range []string{"hers", "fresh", "claimed"} {
		var count int
		if err := store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments WHERE id = ?`, id).Scan(&count); err != nil || count != 1 {
			t.Errorf("%s 不该动：%d %v", id, count, err)
		}
	}
}

// 对话库里每张写着「哪条对话」的表，都要说清：有它的一行就不算空的（touchesThread），或者跟着空的对话一起没。加了表没说清的不过。
func TestEveryTableThatNamesThreads(t *testing.T) {
	store, _ := openTestStore(t)
	rows, err := store.db.QueryContext(t.Context(), `SELECT m.name, c.name FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type = 'table' AND c.name LIKE '%thread%'`)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for rows.Next() {
		var at threadColumn
		if err := rows.Scan(&at.table, &at.column); err != nil {
			t.Fatal(err)
		}
		found++
		if own := at.table == "threads" || at.table == "attachments"; own == slices.Contains(threadColumns, at) {
			t.Errorf("%s.%s：有它的一行算不算动过，没说清", at.table, at.column)
		}
	}
	if err := rows.Err(); err != nil || found < 8 || !strings.Contains(emptyThread, "h.title = ''") {
		t.Fatalf("只列出 %d 列：%v", found, err)
	}
}
