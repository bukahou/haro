package conversationstore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// rowsOf 是库里每张表的每一行（写成「表 | JSON」）。
func rowsOf(t *testing.T, store *SQLiteStore) []string {
	t.Helper()
	tables, err := store.db.QueryContext(t.Context(), `SELECT m.name, (SELECT group_concat(CASE WHEN c.type = 'BLOB' THEN 'hex(' || c.name || ')' ELSE c.name END) FROM pragma_table_info(m.name) c)
		FROM sqlite_master m WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%' AND m.name NOT LIKE 'goose%' ORDER BY m.name`)
	if err != nil {
		t.Fatal(err)
	}
	columns := map[string]string{}
	for tables.Next() {
		var name, list string
		if err := tables.Scan(&name, &list); err != nil {
			t.Fatal(err)
		}
		columns[name] = list
	}
	if err := errors.Join(tables.Err(), tables.Close()); err != nil {
		t.Fatal(err)
	}
	var all []string
	for name, list := range columns {
		rows, err := store.db.QueryContext(t.Context(), `SELECT json_array(`+list+`) FROM `+name)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			all = append(all, name+" | "+row)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(all)
	return all
}

// fill 存一条什么都有的对话：两轮（编号 seq、seq+1）、向量、换掉的回答、图片、等确认的操作、别记的标记、只从它来的背景。每一处都写着 secret。
func fill(t *testing.T, store *SQLiteStore, person, thread, secret string, seq int64) {
	t.Helper()
	ctx := t.Context()
	if thread != brain.VoiceThread {
		if _, err := store.CreateThread(ctx, person, thread, false, time.Unix(1000, 0)); err != nil {
			t.Fatal(err)
		}
		if err := store.SetThreadTitle(ctx, person, thread, secret+"标题"); err != nil {
			t.Fatal(err)
		}
	}
	var turns []brain.ConversationTurn
	for i := range int64(2) {
		turns = append(turns, brain.ConversationTurn{Seq: int(seq + i), At: time.Unix(1000+seq+i, 0), Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: secret + "说的"}, {Role: brain.RoleAssistant, Text: secret + "答的"}}})
	}
	record := brain.ConversationRecord{Person: person, Thread: thread, Summary: secret + "摘要", TurnCount: int(seq + 1), History: turns, UpdatedAt: time.Unix(1000+seq, 0)}
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	image := strings.ToLower(fmt.Sprintf("%x", secret)) + fmt.Sprint(seq)
	if err := store.AddAttachment(ctx, Attachment{ID: image, Person: person, Thread: thread, CreatedAt: time.Unix(1000, 0)}); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.SaveTurnVector(ctx, person, seq, "m", "d", []float32{1}); err != nil || !saved {
		t.Fatal(saved, err)
	}
	for _, statement := range []string{
		`INSERT INTO turn_versions (person, seq, version, messages) VALUES (?1, ?2, 1, '["' || ?4 || '旧的回答"]')`,
		`INSERT INTO outreach (person, outreach_id, kind, seq, screen, at) VALUES (?1, ?3 || ?4, 'reminder', ?2, 'todos', 1)`,
		`INSERT INTO confirmations (person, thread, action_id, source, tool, items, proposed_at, expires_at, state) VALUES (?1, ?3, 'act_1', 'app', 'forget', ?4 || '要动的', 1, 2, 'expired')`,
		`INSERT INTO unremembered_turns (person, thread, at) VALUES (?1, ?3, 1000 + ?2 + 1)`,
		`INSERT INTO backstory_items (id, person, text, source_thread, source_seq, position, created_at, updated_at) VALUES (?4 || 'b', ?1, ?4 || '背景', ?3, ?2, 0, 1, 1)`,
		`INSERT INTO backstory_sources (item_id, person, seq, thread) VALUES (?4 || 'b', ?1, ?2, ?3)`,
	} {
		if _, err := store.db.ExecContext(ctx, statement, person, seq, thread, secret); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// 删掉满 30 天的对话彻底删：连图片、向量、换掉的回答、摘要、标题、只从它来的背景，一个字都不剩；别的对话、别人的、没到期的一行都不变。
// 编号不重用；恢复不了；图片的文件没删成的下次接着删。
func TestPurgeThread(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := t.Context()
	day := func(days int) time.Time { return time.Unix(1_800_000_000, 0).AddDate(0, 0, days) }
	fill(t, store, "主人", brain.VoiceThread, "语音", 1)
	fill(t, store, "主人", "keep", "留着", 11)
	fill(t, store, "主人", "late", "没到期", 21)
	fill(t, store, "客人", "old", "客人的", 31) // 同名的一条，别人的
	fill(t, store, "主人", "old", "机密", 41)
	fill(t, store, "主人", "older", "更早", 51)
	for _, statement := range []string{
		// 别的对话也提到过的、主人改过的，从 old 来也留着
		`INSERT INTO backstory_items (id, person, text, position, updated_at) VALUES ('both', '主人', '两处都说过', 5, 1), ('mine', '主人', '主人改过的', 6, 1)`,
		`UPDATE backstory_items SET edited = 1, source_thread = 'old', source_seq = 42 WHERE id = 'mine'`,
		`INSERT INTO backstory_sources (item_id, person, seq, thread) VALUES ('both', '主人', 42, 'old'), ('both', '主人', 11, 'keep'), ('mine', '主人', 42, 'old')`,
		`INSERT INTO backstory_removed (id, person, text, updated_at, removed_at) VALUES ('gone', '主人', '机密去掉的', 1, 1)`,
		`INSERT INTO backstory_sources (item_id, person, seq, thread) VALUES ('gone', '主人', 41, 'old')`,
	} {
		if _, err := store.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	before := rowsOf(t, store)
	for thread, at := range map[string]time.Time{"old": day(1), "older": day(0), "late": day(2)} {
		if err := store.DeleteThread(ctx, "主人", thread, at); err != nil {
			t.Fatal(err)
		}
	}
	cutoff := day(1)
	if err := store.RestoreThread(ctx, "主人", "old", cutoff); !errors.Is(err, ErrThreadNotFound) {
		t.Errorf("到期了、还没清的也不给恢复：%v", err)
	}
	var purged []string
	for {
		thread, ok, err := store.PurgeThread(ctx, cutoff)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		purged = append(purged, fmt.Sprint(thread))
	}
	if want := []string{"{主人 older [51 52] 1 0}", "{主人 old [41 42] 1 1}"}; !slices.Equal(purged, want) {
		t.Fatalf("彻底删了 %q，应是 %q", purged, want)
	}
	if err := store.RestoreThread(ctx, "主人", "late", cutoff); err != nil { // 差一天到期的还恢复得了
		t.Errorf("没到期的：%v", err)
	}
	failing := map[string]bool{}
	first := true
	remove := func(id string) error {
		if first {
			first = false
			failing[id] = true
			return errors.New("磁盘忙")
		}
		return nil
	}
	if removed, err := store.RemovePurgedImages(ctx, remove); err == nil || removed != 1 {
		t.Errorf("一张没删成：删了 %d 张，%v", removed, err)
	}
	if removed, err := store.RemovePurgedImages(ctx, func(id string) error { delete(failing, id); return nil }); err != nil || removed != 1 || len(failing) != 0 {
		t.Errorf("下次接着删：删了 %d 张，%v", removed, err)
	}
	after := rowsOf(t, store)
	for _, secret := range []string{"机密", "更早", "old|", `"older"`} {
		for _, row := range after {
			if strings.Contains(row, secret) {
				t.Errorf("还留着 %q：%s", secret, row)
			}
		}
	}
	// 留着的一行都没变（「主人改过的」去掉了来处；编号记了一行）
	expected := slices.DeleteFunc(slices.Clone(before), func(row string) bool {
		return strings.Contains(row, "机密") || strings.Contains(row, "更早") || strings.Contains(row, `"older"`) || strings.Contains(row, `"old"`) && !strings.Contains(row, "客人") ||
			strings.HasPrefix(row, `transcript_vectors | ["主人",41,`) || strings.HasPrefix(row, `transcript_vectors | ["主人",51,`)
	})
	expected = append(expected, `backstory_items | ["mine","主人","主人改过的",null,null,1,6,1,"",null,null]`, `last_seqs | ["主人",52]`)
	slices.Sort(expected)
	if !slices.Equal(after, expected) {
		for _, row := range after {
			if !slices.Contains(expected, row) {
				t.Errorf("多了、变了：%s", row)
			}
		}
		for _, row := range expected {
			if !slices.Contains(after, row) {
				t.Errorf("少了：%s", row)
			}
		}
	}
	if last, err := store.LastSeq("主人"); err != nil || last != 52 {
		t.Errorf("编号不重用：%d %v", last, err)
	}
	if ids, err := store.EverySentFile(ctx, "主人"); errors.Join(err, store.ErasePerson(ctx, "主人")) != nil || len(ids) != 3 {
		t.Errorf("彻底删账号：%v %v", ids, err)
	}
	for _, row := range rowsOf(t, store) {
		if strings.Contains(row, "主人") {
			t.Errorf("彻底删账号以后还有：%s", row)
		}
	}
}

// 彻底删的时候随时断电（事务中间取消）：一条对话要么整条都在、要么整条都没了；同时在恢复、说新的话、存向量的，互不影响。
func TestPurgeThreadIsAllOrNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	store, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { store.Close() }()
	const count = 40
	deletedAt := time.Unix(1_800_000_000, 0)
	for i := range int64(count) {
		thread := fmt.Sprintf("t%02d", i)
		fill(t, store, "主人", thread, fmt.Sprintf("第%02d条", i), 1+i*10)
		if err := store.DeleteThread(t.Context(), "主人", thread, deletedAt.Add(time.Duration(i%2)*time.Hour)); err != nil { // 一半到期
			t.Fatal(err)
		}
	}
	whole := map[string]int{}
	for _, row := range rowsOf(t, store) {
		for i := range count {
			if strings.Contains(row, fmt.Sprintf("第%02d条", i)) {
				whole[fmt.Sprintf("第%02d条", i)]++
			}
		}
	}
	for round := range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		timer := time.AfterFunc(time.Duration(round*17%900)*time.Microsecond, cancel)
		_, _, _ = store.PurgeThread(ctx, deletedAt)
		timer.Stop()
		cancel()
		if round%20 == 10 {
			store.Close()
			if store, err = OpenSQLite(t.Context(), path); err != nil {
				t.Fatal(err)
			}
		}
		left := map[string]int{}
		for _, row := range rowsOf(t, store) {
			for i := range count {
				if name := fmt.Sprintf("第%02d条", i); strings.Contains(row, name) {
					left[name]++
				}
			}
		}
		for i := range count {
			name := fmt.Sprintf("第%02d条", i)
			if n := left[name]; n != 0 && n != whole[name] || n == 0 && i%2 == 1 {
				t.Fatalf("第 %d 次断在中间：%s 剩 %d 行，原来 %d 行", round, name, n, whole[name])
			}
		}
	}
	for {
		if _, ok, err := store.PurgeThread(t.Context(), deletedAt); err != nil {
			t.Fatal(err)
		} else if !ok {
			break
		}
	}
	threads, err := store.Threads(t.Context(), "主人", true)
	if err != nil || len(threads) != count/2 {
		t.Errorf("没到期的 %d 条都在：%d %v", count/2, len(threads), err)
	}
}

// 按意思找以前的对话：删了的对话里的、主人说别记的不给；恢复了、又能记了的照给。
func TestForgottenTurnsAreNotFound(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := t.Context()
	fill(t, store, "主人", brain.VoiceThread, "语音", 1)
	fill(t, store, "主人", "t1", "话题", 11)
	if _, err := store.db.Exec(`DELETE FROM unremembered_turns`); err != nil {
		t.Fatal(err)
	}
	found := func() (seqs []int64) {
		t.Helper()
		turns, err := store.TranscriptTurns(ctx, "主人", []int64{1, 2, 11, 12})
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range turns {
			seqs = append(seqs, turn.Seq)
		}
		return seqs
	}
	waiting := func() (seqs []int64) {
		t.Helper()
		turns, err := store.UnindexedTurns(ctx, "m", 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range turns {
			if turn.Seq != 1 && turn.Seq != 11 { // 摘要是编的，这两轮每次都算变了
				seqs = append(seqs, turn.Seq)
			}
		}
		return seqs
	}
	if got := found(); !slices.Equal(got, []int64{1, 2, 11, 12}) {
		t.Fatalf("对照：%v", got)
	}
	if removed, err := store.ForgetTurns(ctx, "主人", brain.VoiceThread, []time.Time{time.Unix(1001, 0), time.Unix(1011, 0)}, time.Unix(5000, 0)); err != nil || len(removed) != 1 || removed[0].Text != "语音背景" {
		t.Fatalf("去掉了的背景：%+v %v", removed, err)
	}
	if err := store.DeleteThread(ctx, "主人", "t1", time.Unix(5000, 0)); err != nil {
		t.Fatal(err)
	}
	if got := found(); !slices.Equal(got, []int64{2}) {
		t.Errorf("只剩第 2 轮：%v", got)
	}
	if got := waiting(); !slices.Equal(got, []int64{2}) {
		t.Errorf("要算向量的：%v", got)
	}
	if saved, err := store.SaveTurnVector(ctx, "主人", 1, "m", "d", []float32{1}); err != nil || saved {
		t.Errorf("别记的那一轮不存向量：%v %v", saved, err)
	}
	if turns, err := store.ThreadTurns(ctx, "主人", brain.VoiceThread, 0, 10); err != nil || len(turns) != 2 {
		t.Errorf("对话还在：%d %v", len(turns), err)
	}
	if marked, err := store.Unremembered(ctx, "主人", brain.VoiceThread); err != nil || !marked[1001] || marked[1002] {
		t.Errorf("标着哪几轮：%v %v", marked, err)
	}
	if err := errors.Join(store.RestoreThread(ctx, "主人", "t1", time.Time{}), store.RememberTurns(ctx, "主人", brain.VoiceThread, []time.Time{time.Unix(1001, 0)})); err != nil {
		t.Fatal(err)
	}
	if got := found(); !slices.Equal(got, []int64{1, 2, 11, 12}) {
		t.Errorf("都回来了：%v", got)
	}
}

// 旧程序写的背景（没有新的几列）：打开以后补上来处、当成记下的时间是改写的时间；旧程序看不到去掉了的几条。
func TestOldBackstoryRowsAreAdopted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	store, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	fill(t, store, "主人", "t1", "话题", 11)
	if err := store.DeleteBackstoryItem(t.Context(), "主人", "话题b", time.Unix(9, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM backstory_items WHERE person = '主人'; INSERT INTO backstory_items (id, person, text, source_thread, source_seq, edited, position, updated_at) VALUES ('old', '主人', '旧程序写的', 't1', 12, 0, 0, 77)`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if store, err = OpenSQLite(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	view, err := store.BackstoryOf(t.Context(), "主人")
	if err != nil || len(view.Items) != 1 || !slices.Equal(view.Items[0].Sources, []TurnKey{{Thread: "t1", Seq: 12}}) || !view.Items[0].CreatedAt.Equal(time.Unix(77, 0)) || !view.Items[0].SeenAt.IsZero() {
		t.Errorf("%+v %v", view, err)
	}
}

// 彻底删和恢复同时来：恢复说成了的，整条都在；没说成的，整条都没了。
func TestPurgeWhileRestoring(t *testing.T) {
	store, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "conversations.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const count = 40
	deletedAt := time.Unix(1_800_000_000, 0)
	for i := range int64(count) {
		thread := fmt.Sprintf("t%02d", i)
		fill(t, store, "主人", thread, fmt.Sprintf("第%02d条", i), 1+i*10)
		if err := store.DeleteThread(t.Context(), "主人", thread, deletedAt.Add(time.Duration(i)*time.Second)); err != nil { // 早删的先清
			t.Fatal(err)
		}
	}
	restored := make([]bool, count)
	var work sync.WaitGroup
	work.Go(func() {
		for {
			if _, ok, err := store.PurgeThread(t.Context(), deletedAt.Add(time.Hour)); err != nil {
				t.Error(err)
				return
			} else if !ok {
				return
			}
		}
	})
	work.Go(func() {
		for i := count - 1; i >= 0; i-- { // 从另一头恢复，中间碰上
			err := store.RestoreThread(t.Context(), "主人", fmt.Sprintf("t%02d", i), time.Time{})
			if restored[i] = err == nil; err != nil && !errors.Is(err, ErrThreadNotFound) {
				t.Error(err)
			}
		}
	})
	work.Wait()
	all := strings.Join(rowsOf(t, store), "\n")
	some := false
	for i := range count {
		if has := strings.Contains(all, fmt.Sprintf("第%02d条说的", i)); has != restored[i] {
			t.Errorf("第 %d 条：恢复 %v，内容在不在 %v", i, restored[i], has)
		}
		some = some || restored[i]
	}
	if !some {
		t.Error("对照：一条都没恢复成，没碰上")
	}
}

// 从没有来处的旧程序升上来：那时还在的对话记成来处；早就删掉了的不记 —— 旧程序只记着最后一轮，分不清别的对话里提没提过，留着由主人自己去掉。
// 升级以后再删的照新的来；退回旧程序又升上来的一样。
func TestUpgradeKeepsBackgroundFromAlreadyDeletedConversations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	open := func() *SQLiteStore {
		t.Helper()
		store, err := OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	run := func(store *SQLiteStore, statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := store.db.Exec(statement); err != nil {
				t.Fatalf("%s：%v", statement, err)
			}
		}
	}
	live := func(store *SQLiteStore) (ids []string) {
		t.Helper()
		view, err := store.BackstoryOf(t.Context(), "主人")
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range view.Items {
			ids = append(ids, item.ID)
		}
		slices.Sort(ids)
		return ids
	}
	drop := func(store *SQLiteStore, thread string) {
		t.Helper()
		if err := store.DeleteThread(t.Context(), "主人", thread, time.Unix(5000, 0)); err != nil {
			t.Fatal(err)
		}
	}
	const row = `INSERT INTO backstory_items (id, person, text, source_thread, source_seq, edited, position, updated_at) VALUES `
	store := open()
	fill(t, store, "主人", "gone", "早就删了的", 11)
	fill(t, store, "主人", "kept", "还在的", 21)
	drop(store, "gone")
	run(store, downOf(t, "00021_files.sql"), downOf(t, "00020_memory_page.sql"), `DELETE FROM goose_db_version WHERE version_id >= 20`, `DELETE FROM backstory_items`,
		row+`('a', '主人', '从早就删了的来', 'gone', 11, 0, 0, 77), ('b', '主人', '从还在的来', 'kept', 21, 0, 1, 77)`)
	store.Close()

	store = open()
	if got := live(store); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("升上来以后都在：%q", got)
	}
	for range 2 { // 早就删了的那条彻底删掉，也不带走它
		if _, _, err := store.PurgeThread(t.Context(), time.Unix(6000, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if got := live(store); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("早就删了的那条彻底删了以后：%q", got)
	}
	drop(store, "kept")
	if got := live(store); !slices.Equal(got, []string{"a"}) {
		t.Errorf("升级以后再删的照新的来：%q", got)
	}
	// 退回旧程序：它又写了一条，来处的那条对话在它手里删了；再升上来
	run(store, row+`('c', '主人', '旧程序写的', 'kept', 22, 0, 2, 88)`)
	store.Close()
	for range 2 {
		store = open()
		if got := live(store); !slices.Equal(got, []string{"a", "c"}) {
			t.Errorf("退回去又升上来：%q", got)
		}
		store.Close()
	}
}

// 满了期限的对话会带走几条背景：数的和真删的一样。
func TestCountsBackgroundTakenByConversations(t *testing.T) {
	store, err := OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	for i, thread := range []string{"a", "b", "c"} {
		fill(t, store, "主人", thread, thread, int64(1+i*10))
	}
	item := func(id string, edited bool, threads ...string) BackstoryItem {
		out := BackstoryItem{ID: id, Text: id, Edited: edited}
		for i, thread := range threads {
			out.Sources = append(out.Sources, TurnKey{Thread: thread, Seq: int64(100 + i)})
		}
		return out
	}
	if _, err := store.db.Exec(`DELETE FROM backstory_items; DELETE FROM backstory_removed; DELETE FROM backstory_sources`); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceGenerated(ctx, "主人", []BackstoryItem{item("只从a", false, "a"), item("a和b", false, "a", "b"), item("a和c", false, "a", "c"), item("改过的", true, "a"), item("不知道", false), item("去掉的", false, "b")}, nil, nil, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteBackstoryItem(ctx, "主人", "去掉的", time.Unix(5000, 0)); err != nil {
		t.Fatal(err)
	}
	for i, thread := range []string{"a", "b", "c"} {
		if err := store.DeleteThread(ctx, "主人", thread, time.Unix(int64(5000+i*1000), 0)); err != nil {
			t.Fatal(err)
		}
	}
	for before, want := range map[int64]int{4999: 0, 5000: 1, 6000: 2, 7000: 3} { // 去掉的那条另数（FullRemovedBackstory）
		if got, err := store.BackstoryTakenByThreads(ctx, time.Unix(before, 0)); err != nil || got != want {
			t.Errorf("到 %d：%d 条，应是 %d 条：%v", before, got, want, err)
		}
	}
	taken, removed := 0, 0
	for {
		purged, ok, err := store.PurgeThread(ctx, time.Unix(6000, 0))
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		taken, removed = taken+purged.Background, removed+purged.Removed
	}
	if taken != 2 || removed != 1 {
		t.Errorf("真删了 %d 条，去掉的 %d 条", taken, removed)
	}
}

// 说过别记的，摘要里可能还有的几轮给得出原话；记下没有了的不再给；又能记了再说别记的，重新算。旧版标下的（没有这一列）都算可能还有；没存进来的那一轮不在里面。
func TestMarkedTurnsThatMayBeSummarized(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := t.Context()
	at := time.Unix(1_790_000_000, 0).UTC()
	var history []brain.ConversationTurn
	for i := range 3 {
		history = append(history, brain.ConversationTurn{Seq: i + 1, At: at.Add(time.Duration(i) * time.Minute), OutsideSeen: brain.OutsideNotSeen,
			Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: fmt.Sprintf("第%d句", i+1)}, {Role: brain.RoleAssistant, Text: "好"}}})
	}
	for _, thread := range []string{brain.VoiceThread, "t1"} {
		record := brain.ConversationRecord{Person: "主人", Thread: thread, TurnCount: 3, UpdatedAt: at, History: history}
		if thread == "t1" { // 别的对话里同一时刻说的
			record.History = []brain.ConversationTurn{{Seq: 9, At: at, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "别的对话"}}}}
		}
		if err := store.SaveConversation(record); err != nil {
			t.Fatal(err)
		}
	}
	spoken := func() (texts []string) {
		t.Helper()
		turns, err := store.MayBeSummarized(ctx, "主人", brain.VoiceThread)
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range turns {
			texts = append(texts, turn.Messages[0].Text)
		}
		return texts
	}
	answering := at.Add(time.Hour)
	if _, err := store.ForgetTurns(ctx, "主人", brain.VoiceThread, []time.Time{history[0].At, history[2].At, answering}, at); err != nil {
		t.Fatal(err)
	}
	if got := spoken(); !slices.Equal(got, []string{"第1句", "第3句"}) {
		t.Errorf("可能还有的：%v", got)
	}
	if err := store.LeftSummary(ctx, "主人", brain.VoiceThread, []time.Time{history[0].At}); err != nil {
		t.Fatal(err)
	}
	if got := spoken(); !slices.Equal(got, []string{"第3句"}) {
		t.Errorf("记下没有了的不再给：%v", got)
	}
	if _, err := store.ForgetTurns(ctx, "主人", brain.VoiceThread, []time.Time{history[0].At}, at); err != nil { // 又点了一次别记
		t.Fatal(err)
	}
	if got := spoken(); !slices.Equal(got, []string{"第3句"}) {
		t.Errorf("本来就标着的不重新算：%v", got)
	}
	if err := store.RememberTurns(ctx, "主人", brain.VoiceThread, []time.Time{history[0].At}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ForgetTurns(ctx, "主人", brain.VoiceThread, []time.Time{history[0].At}, at); err != nil {
		t.Fatal(err)
	}
	if got := spoken(); !slices.Equal(got, []string{"第1句", "第3句"}) {
		t.Errorf("又能记过一阵，可能又压进去了：%v", got)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO unremembered_turns (person, thread, at) VALUES ('主人', '', ?)`, history[1].At.Unix()); err != nil { // 旧版程序这样写
		t.Fatal(err)
	}
	if got := spoken(); !slices.Equal(got, []string{"第1句", "第2句", "第3句"}) {
		t.Errorf("旧版标下的也看一遍：%v", got)
	}
}
