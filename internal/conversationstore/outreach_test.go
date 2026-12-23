package conversationstore

import (
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// outreachTurn 是第 seq 轮、对着 id 这一条的「haro 找你」。
func outreachTurn(seq int, id, text string) brain.ConversationTurn {
	return brain.ConversationTurn{At: time.Unix(1_800_000_000+int64(seq), 0), Seq: seq, Outreach: &brain.Outreach{ID: id, Kind: "todo", Target: brain.OutreachTarget{Screen: "todos"}},
		Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "附注", Synthetic: true}, {Role: brain.RoleAssistant, Text: text}}}
}

func save(t *testing.T, store *SQLiteStore, person string, turns ...brain.ConversationTurn) {
	t.Helper()
	if err := store.SaveConversation(brain.ConversationRecord{Person: person, History: turns, TurnCount: len(turns), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// 「找你」的记录和那一轮一起存：反复保存还是一条；读出来带着那一轮的话，新的在前、能往前翻、能只要没看过的；看过只记第一次；
// 两个人互不影响；历史里没有了的那一轮照样改得了；彻底删一个人时一起没。
func TestOutreachRecords(t *testing.T) {
	ctx := t.Context()
	store, _ := openTestStore(t)
	plain := brain.ConversationTurn{At: time.Unix(1_800_000_002, 0), Seq: 2, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "早"}, {Role: brain.RoleAssistant, Text: "早"}}}
	for range 2 {
		save(t, store, "主人", outreachTurn(1, "todo-1", "交电费"), plain, outreachTurn(3, "todo-2", "还书"))
	}
	save(t, store, "邻居", outreachTurn(1, "todo-1", "邻居的事"))
	list, err := store.OutreachMessages(ctx, "主人", OutreachQuery{Limit: 10})
	if err != nil || len(list) != 2 || list[0].ID != "todo-2" || list[0].Text != "还书" || list[1].Seq != 1 || list[1].Target.Screen != "todos" || list[1].Seen() {
		t.Fatalf("清单：%+v %v", list, err)
	}
	if older, _ := store.OutreachMessages(ctx, "主人", OutreachQuery{Before: 3, Limit: 10}); len(older) != 1 || older[0].ID != "todo-1" {
		t.Errorf("往前翻：%+v", older)
	}
	if bySeq, err := store.OutreachBySeq(ctx, "主人", []int64{1, 2}); err != nil || len(bySeq) != 1 || bySeq[1].ID != "todo-1" {
		t.Errorf("按轮次：%+v %v", bySeq, err)
	}
	first := time.Unix(1_800_000_100, 0)
	for i, at := range []time.Time{first, first.Add(time.Hour)} {
		if seen, err := store.MarkOutreachSeen(ctx, "主人", []string{"todo-1", "没有这一条"}, at); err != nil || len(seen) != 1-i {
			t.Fatal(i, seen, err)
		}
	}
	if unseen, _ := store.OutreachMessages(ctx, "主人", OutreachQuery{Unseen: true, Limit: 10}); len(unseen) != 1 || unseen[0].ID != "todo-2" {
		t.Errorf("没看过的：%+v", unseen)
	}
	if list, _ = store.OutreachMessages(ctx, "主人", OutreachQuery{Limit: 10}); !list[1].SeenAt.Equal(first) {
		t.Errorf("看过的时间应是第一次：%v", list[1].SeenAt)
	}
	if count, _, err := store.CountOutreach(ctx, "邻居"); err != nil || count != 1 {
		t.Errorf("邻居的不受影响：%d %v", count, err)
	}
	save(t, store, "主人", plain) // 掉出了历史：完整的记录里还在
	if err := store.RewriteTurn("主人", 1, outreachTurn(1, "todo-1", "电费交了吗")); err != nil {
		t.Fatal(err)
	}
	if seq, ok, err := store.OutreachSeq("主人", "todo-1"); err != nil || !ok || seq != 1 {
		t.Errorf("按编号找：%d %v %v", seq, ok, err)
	}
	if list, _ = store.OutreachMessages(ctx, "主人", OutreachQuery{Limit: 10}); list[1].Text != "电费交了吗" {
		t.Errorf("改了以后：%+v", list[1])
	}
	if store.RewriteTurn("主人", 9, plain) == nil {
		t.Error("没有的一轮改不了")
	}
	if _, err := store.ErasePerson(ctx, "主人"); err != nil {
		t.Fatal(err)
	}
	if list, _ = store.OutreachMessages(ctx, "主人", OutreachQuery{Limit: 10}); len(list) != 0 {
		t.Errorf("删了的人：%+v", list)
	}
	if count, _, _ := store.CountOutreach(ctx, "邻居"); count != 1 {
		t.Error("别人的不该动")
	}
}

// 旧库升级：原来的对话都在，没有「找你」的记录；升级以后照常存。
func TestUpgradeAddsOutreach(t *testing.T) {
	path, old := filepath.Join(t.TempDir(), "conversations.db"), fstest.MapFS{}
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if data, err := migrationFiles.ReadFile(name); err != nil {
			t.Fatal(err)
		} else if name < "migrations/00017" {
			old[name] = &fstest.MapFile{Data: data}
		}
	}
	db, err := sqliteschema.Open(t.Context(), path, old, sqliteschema.Options{Private: true, ForeignKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversations (person, thread, updated_at, turn_count) VALUES ('主人', '', 1, 1);
		INSERT INTO turns (person, thread, part, position, seq, at, messages) VALUES ('主人', '', 'history', 0, 1, 5, '[{"role":"assistant","text":"该喝水了"}]');
		INSERT INTO transcript (person, seq, thread, at, messages) VALUES ('主人', 1, '', 5, '[{"role":"assistant","text":"该喝水了"}]')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	store, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	record, ok, err := store.LoadConversation("主人", "")
	if err != nil || !ok || len(record.History) != 1 {
		t.Fatalf("原来的对话：%+v %v", record, err)
	}
	if list, err := store.OutreachMessages(t.Context(), "主人", OutreachQuery{Limit: 10}); err != nil || len(list) != 0 {
		t.Errorf("以前说过的没有记录：%+v %v", list, err)
	}
	record.History = append(record.History, outreachTurn(2, "todo-1", "交电费"))
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	if list, _ := store.OutreachMessages(t.Context(), "主人", OutreachQuery{Limit: 10}); len(list) != 1 {
		t.Errorf("升级以后存的：%+v", list)
	}
}
