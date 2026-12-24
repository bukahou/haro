package conversationstore

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

const picture = "0123456789abcdef0123456789abcdef" // 一张图的编号

// clean 清一次：满一天的一张一张核对，返回删掉的。
func clean(t *testing.T, store *SQLiteStore, now time.Time) (deleted []string) {
	t.Helper()
	ids, err := store.UnusedAttachments(t.Context(), now.Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		gone, err := store.DeleteUnusedAttachment(t.Context(), id, now, func(string) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		if gone {
			deleted = append(deleted, id)
		}
	}
	return deleted
}

func addPicture(t *testing.T, store *SQLiteStore, person, id string, created time.Time) {
	t.Helper()
	if err := store.AddAttachment(t.Context(), Attachment{ID: id, Person: person, Thread: "t1", CreatedAt: created}); err != nil {
		t.Fatal(err)
	}
}

// 对话库里每一列都要说清会不会写着图片的编号：会的在 pictureColumns 里，只有那一列写着也算用上；不会的写在这里。加了列没说清的不过。
func TestEveryColumnThatNamesPictures(t *testing.T) {
	store, _ := openTestStore(t)
	// 整张表都不写消息原文的
	const vectors, names = "只有摘要和向量", "只有编号、标题、状态"
	tables := map[string]string{"transcript_vectors": vectors, "threads": names, "outreach": names, "outreach_early_answers": names, "backstory_state": names,
		"backstory_items": "模型写的一句话", "attachments": "图片自己的记录", "goose_db_version": "表结构的版本",
		"goose_db_version_retention": "表结构的版本", "housekeeping_removal_wait": "第一次彻底删之前等了多久",
		"backstory_removed": "模型写的一句话", "backstory_sources": names, "unremembered_turns": names, "last_seqs": names, "purged_images": "对话已经彻底删了、正要删的图片",
		"confirmations": "工具的参数、要动的几条：图片只写编号的前几位，说的是同一条对话里带着的"}
	// 写消息的那几张表里，不写图片编号的列
	const plain = "编号、时间、花费、哪一档这类"
	columns := map[string]string{"conversations.summary": "模型写的摘要，图片只写几张"}
	for table, list := range map[string]string{
		"conversations": "person thread persona_id tool_call_count action_count turn_count updated_at",
		"turns": "person thread part position at seq via terminal_id results_withheld outside_seen ending answered_at cost_micros cost_currency continued tier " +
			"pictures_withheld files_withheld",
		"transcript":    "person seq at thread via terminal_id outside_seen ending answered_at cost_micros cost_currency continued remerge tier",
		"turn_versions": "person seq version at ending outside_seen cost_micros cost_currency tier",
	} {
		for column := range strings.FieldsSeq(list) {
			columns[table+"."+column] = plain
		}
	}
	rows, err := store.db.QueryContext(t.Context(), `SELECT m.name, c.name FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	var found []pictureColumn
	for rows.Next() {
		var at pictureColumn
		if err := rows.Scan(&at.table, &at.column); err != nil {
			t.Fatal(err)
		}
		found = append(found, at)
	}
	if err := rows.Err(); err != nil || len(found) < 50 {
		t.Fatalf("只列出 %d 列：%v", len(found), err)
	}
	for _, at := range found {
		reason := tables[at.table] + columns[at.table+"."+at.column]
		if scanned := slices.Contains(pictureColumns, at); scanned == (reason != "") {
			t.Errorf("%s.%s 写不写图片的编号没说清：清没发出去的图时看不看它 %v，不看的理由「%s」", at.table, at.column, scanned, reason)
		}
	}
	for _, at := range pictureColumns {
		t.Run(at.table+"."+at.column, func(t *testing.T) {
			store, _ := openTestStore(t)
			now := time.Unix(1_700_000_000, 0)
			addPicture(t, store, "主人", picture, now.Add(-24*time.Hour))
			for _, statement := range []string{`INSERT INTO conversations (person, thread, updated_at) VALUES ('主人', 't1', 0)`,
				`INSERT INTO transcript (person, seq, thread, messages) VALUES ('主人', 1, 't1', '[]')`,
				`INSERT INTO turns (person, thread, part, position, messages) VALUES ('主人', 't1', 'history', 0, '[]')`,
				`INSERT INTO turn_versions (person, seq, version, messages) VALUES ('主人', 1, 1, '[]')`,
				`UPDATE ` + at.table + ` SET ` + at.column + ` = '{"messages":[{"role":"user","attachment":"` + picture + `"}]}'`} {
				if _, err := store.db.ExecContext(t.Context(), statement); err != nil {
					t.Fatalf("%s：%v", statement, err)
				}
			}
			if deleted := clean(t, store, now); len(deleted) != 0 {
				t.Error("用上了的图删掉了")
			}
			if again, err := store.UnusedAttachments(t.Context(), now); err != nil || len(again) != 0 {
				t.Errorf("记过用上了的，不用再翻对话：%v %v", again, err)
			}
		})
	}
}

// 没有哪一句用上的才删：从没带上过的、放开了的；别人的、别的对话的占不住，要占的有一张不在就一张都不占；刚占住的不删；没满一天的不删。
// 答到一半断了的那一轮（真的存法）带着的几张都留着。
func TestDeleteUnusedAttachments(t *testing.T) {
	ctx := t.Context()
	store, _ := openTestStore(t)
	now := time.Unix(1_700_000_000, 0)
	for _, id := range []string{"open-first", "open-second", "unsent", "exactly", "claimed", "released"} {
		addPicture(t, store, "主人", id, now.Add(-24*time.Hour))
	}
	addPicture(t, store, "主人", "fresh", now.Add(-24*time.Hour+time.Second))
	addPicture(t, store, "别人", "his", now.Add(-24*time.Hour))
	open := []brain.ConversationTurn{{At: now, Via: brain.ViaApp, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "两张", Attachment: "open-first",
		Attachments: []brain.Attachment{{ID: "open-first"}, {ID: "open-second"}}}}}}
	if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", Thread: "t1", UpdatedAt: now, OpenTurns: open}); err != nil {
		t.Fatal(err)
	}
	claim := func(thread string, ids ...string) ([]Attachment, int) {
		claimed, missing, err := store.ClaimAttachments(ctx, "主人", thread, ids, now)
		if err != nil {
			t.Fatal(err)
		}
		return claimed, missing
	}
	if claimed, missing := claim("t1", "unsent", "his"); missing != 1 || claimed != nil {
		t.Errorf("别人的占不住：%v 第 %d 张", claimed, missing)
	}
	if claimed, missing := claim("t2", "unsent"); missing != 0 || claimed != nil {
		t.Errorf("别的对话的占不住：%v 第 %d 张", claimed, missing)
	}
	first, _ := claim("t1", "claimed")
	again, _ := claim("t1", "claimed", "released")
	if !first[0].FirstUse || again[0].FirstUse || !again[1].FirstUse {
		t.Errorf("是不是第一次用：%+v %+v", first, again)
	}
	if err := store.ReleaseAttachments(ctx, again); err != nil { // 第二句没有收下：第一句用着的不放开
		t.Fatal(err)
	}
	deleted := clean(t, store, now)
	slices.Sort(deleted)
	if want := []string{"exactly", "his", "released", "unsent"}; !slices.Equal(deleted, want) {
		t.Errorf("删掉的：%v，应是 %v", deleted, want)
	}
}

// 旧库升上来：以前的图都没记着用上了，第一次清理一张一张翻对话补记，没发出去的删掉；之后不再翻。退回旧版（不认得这一列）再传、再发的，升回来以后也一样。
func TestUpgradeMarksPicturesInUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	now := time.Unix(1_700_000_000, 0)
	raw := func(statements ...string) {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, statement := range statements {
			if _, err := db.ExecContext(t.Context(), statement); err != nil {
				t.Fatalf("%s：%v", statement, err)
			}
		}
	}
	asOldVersion := func(used, unsent string, seq int) {
		t.Helper()
		var statements []string
		for _, id := range []string{used, unsent} {
			statements = append(statements, fmt.Sprintf(`INSERT INTO attachments (id, person, thread, width, height, bytes, created_at) VALUES ('%s', '主人', 't1', 1, 1, 1, %d)`,
				id, now.Add(-48*time.Hour).Unix()))
		}
		raw(append(statements, fmt.Sprintf(`INSERT INTO transcript (person, seq, thread, at, messages) VALUES ('主人', %d, 't1', 100, '[{"role":"user","attachment":"%s"}]')`, seq, used))...)
	}
	store, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	raw(downOf(t, "00021_files.sql"), downOf(t, "00020_memory_page.sql"), `ALTER TABLE attachments DROP COLUMN used_at`, `DELETE FROM goose_db_version WHERE version_id >= 19`) // 退回 18 的样子
	asOldVersion("old-used", "old-unsent", 1)
	upgrade := func(wantDeleted string) {
		t.Helper()
		store, err := OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if deleted := clean(t, store, now); !slices.Equal(deleted, []string{wantDeleted}) {
			t.Errorf("删掉的：%v，应只有 %s", deleted, wantDeleted)
		}
		if again, err := store.UnusedAttachments(t.Context(), now); err != nil || len(again) != 0 {
			t.Errorf("第二次还要翻：%v %v", again, err)
		}
	}
	upgrade("old-unsent")
	asOldVersion("back-used", "back-unsent", 2)
	upgrade("back-unsent")
}

// 发送和清理同时来：要么占住了、没删，要么删了、占不住 —— 不会占住了又被删。文件没删成的，记录留着，照样占得住。
func TestClaimingRacesWithCleaning(t *testing.T) {
	ctx := t.Context()
	store, _ := openTestStore(t)
	now := time.Now()
	const count = 40
	for i := range count {
		addPicture(t, store, "主人", fmt.Sprintf("p%02d", i), now.Add(-48*time.Hour))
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
		for i := range count {
			id := fmt.Sprintf("p%02d", count-1-i)
			gone, err := store.DeleteUnusedAttachment(ctx, id, now, func(string) error { return nil })
			if err != nil {
				t.Error(err)
			}
			if gone {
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
	addPicture(t, store, "主人", picture, now.Add(-48*time.Hour))
	if gone, err := store.DeleteUnusedAttachment(ctx, picture, now, func(string) error { return os.ErrPermission }); gone || err == nil {
		t.Errorf("文件没删成：%v %v", gone, err)
	}
	if _, missing, err := store.ClaimAttachments(ctx, "主人", "t1", []string{picture}, now); missing >= 0 || err != nil {
		t.Errorf("记录应还在：%d %v", missing, err)
	}
}

// downOf 是一份迁移退回去的那几句（goose 的 Down 一段）：做出旧版的库用。
func downOf(t *testing.T, file string) string {
	t.Helper()
	data, err := migrationFiles.ReadFile("migrations/" + file)
	if err != nil {
		t.Fatal(err)
	}
	_, down, ok := strings.Cut(string(data), "-- +goose Down")
	if !ok {
		t.Fatalf("%s 没有退回去的那一段", file)
	}
	return down
}
