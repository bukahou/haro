package conversationstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// numberedTurn 是第 seq 轮：主人说 question、助手回 answer。
func numberedTurn(seq int, question, answer string) brain.ConversationTurn {
	return brain.ConversationTurn{Seq: seq, At: time.Unix(int64(1_700_000_000+seq), 0),
		Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: question}, {Role: brain.RoleAssistant, Text: answer}}}
}

// transcriptOf 读一个人完整的对话记录：轮次编号 → 助手那句。
func transcriptOf(t *testing.T, store *SQLiteStore, person string) map[int]string {
	t.Helper()
	rows, err := store.db.Query(`SELECT seq, messages FROM transcript WHERE person = ? ORDER BY seq`, person)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	answers := map[int]string{}
	for rows.Next() {
		var seq int
		var data string
		if err := rows.Scan(&seq, &data); err != nil {
			t.Fatal(err)
		}
		var messages []brain.ChatMessage
		if err := json.Unmarshal([]byte(data), &messages); err != nil {
			t.Fatal(err)
		}
		answers[seq] = messages[len(messages)-1].Text
	}
	return answers
}

// 完整的对话记录只增不删：掉出窗口、压进摘要的轮次都还在；同一轮被打断后改成主人听到的部分时跟着更新；
// 没编号的不写进去。
func TestTranscriptKeepsEveryTurn(t *testing.T) {
	store, _ := openTestStore(t)
	record := brain.ConversationRecord{Person: "主人", TurnCount: 3, UpdatedAt: time.Now(),
		History: []brain.ConversationTurn{numberedTurn(1, "一", "答一"), numberedTurn(2, "二", "答二"), numberedTurn(3, "三", "答三")}}
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	record.TurnCount, record.Summary = 5, "聊过一、二"
	record.History = []brain.ConversationTurn{numberedTurn(3, "三", "答三"), numberedTurn(4, "四", "答四"),
		numberedTurn(5, "五", "答五（完整）"), {Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "没编号"}}}}
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	record.History[2] = numberedTurn(5, "五", "答五（听到的部分）")
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	got := transcriptOf(t, store, "主人")
	want := map[int]string{1: "答一", 2: "答二", 3: "答三", 4: "答四", 5: "答五（听到的部分）"}
	if len(got) != len(want) {
		t.Fatalf("完整记录应有 %d 轮：%v", len(want), got)
	}
	for seq, answer := range want {
		if got[seq] != answer {
			t.Errorf("第 %d 轮：%q，应为 %q", seq, got[seq], answer)
		}
	}
	loaded, ok, err := store.LoadConversation("主人", "")
	if err != nil || !ok || loaded.TurnCount != 5 || loaded.History[0].Seq != 3 || loaded.History[3].Seq != 0 {
		t.Errorf("轮次编号和编到第几都要存下：%+v %v", loaded, err)
	}
}

// 同一编号来了另一轮（说话的时间不同，例如对话从头编号了）：完整记录里原来那一轮不被盖掉；这份对话照样存下，
// 交回说明哪几轮没写进记录的错误。同一轮（时间相同）照常更新，见 TestTranscriptKeepsEveryTurn。
func TestTranscriptKeepsTurnWhenSeqIsReused(t *testing.T) {
	store, _ := openTestStore(t)
	var history []brain.ConversationTurn
	for seq := 1; seq <= 3; seq++ { // 一轮一轮存：完整记录里攒下 1..3
		history = append(history, numberedTurn(seq, "旧问", "旧答"+strconv.Itoa(seq)))
		if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", Summary: "旧摘要", TurnCount: seq,
			History: history, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	reused := brain.ConversationTurn{Seq: 1, At: time.Unix(1_800_000_000, 0),
		Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "新问"}, {Role: brain.RoleAssistant, Text: "新答"}}}
	err := store.SaveConversation(brain.ConversationRecord{Person: "主人", TurnCount: 1,
		History: []brain.ConversationTurn{reused}, UpdatedAt: time.Now()})
	var kept *TranscriptKeptError
	if !errors.As(err, &kept) || !slices.Equal(kept.Seqs, []int64{1}) {
		t.Errorf("编号 1 已经是另一轮：应交回没覆盖的是哪几轮：%v", err)
	}
	got := transcriptOf(t, store, "主人")
	for seq, answer := range map[int]string{1: "旧答1", 2: "旧答2", 3: "旧答3"} {
		if got[seq] != answer {
			t.Errorf("完整记录第 %d 轮被改了：%q，应为 %q", seq, got[seq], answer)
		}
	}
	if loaded, ok, err := store.LoadConversation("主人", ""); err != nil || !ok || loaded.TurnCount != 1 || len(loaded.History) != 1 {
		t.Errorf("这份对话照样存下：%+v %v", loaded, err)
	}
}

// 加完整记录之前的库：已有的轮次按先后编号（等压进摘要的在前），写进完整记录；编到第几接着往下。
func TestTranscriptMigrationNumbersExistingTurns(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "conversations.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	first, err := fs.ReadFile(migrationFiles, "migrations/00001_conversations.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := sqliteschema.Migrate(ctx, old, fstest.MapFS{"migrations/00001_conversations.sql": {Data: first}}); err != nil {
		t.Fatal(err)
	}
	if _, err := old.ExecContext(ctx, `INSERT INTO conversations (person, updated_at) VALUES ('主人', 1);
		INSERT INTO turns (person, part, position, at, messages) VALUES
			('主人', 'history', 0, 3, '[{"role":"assistant","text":"最近一"}]'),
			('主人', 'history', 1, 4, '[{"role":"assistant","text":"最近二"}]'),
			('主人', 'unsummarized', 0, 1, '[{"role":"assistant","text":"较早一"}]'),
			('主人', 'unsummarized', 1, 2, '[{"role":"assistant","text":"较早二"}]');`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	store, err := OpenSQLite(ctx, path)
	if err != nil {
		t.Fatalf("升级旧的对话库：%v", err)
	}
	defer store.Close()
	got := transcriptOf(t, store, "主人")
	for seq, answer := range map[int]string{1: "较早一", 2: "较早二", 3: "最近一", 4: "最近二"} {
		if got[seq] != answer {
			t.Errorf("第 %d 轮：%q，应为 %q（全部：%v）", seq, got[seq], answer, got)
		}
	}
	record, ok, err := store.LoadConversation("主人", "")
	if err != nil || !ok || record.TurnCount != 4 || record.Unsummarized[0].Seq != 1 || record.History[1].Seq != 4 {
		t.Errorf("迁移后读出来的轮次应带编号、编到第 4 轮：%+v %v", record, err)
	}
}

// 完整记录的向量：没有向量的轮次要算；算过的不再要；这一轮的文字后来变了（被打断）就重算；换了模型都重算；
// 按编号取回主人说的和 haro 答的（系统附注不算主人说的）。外键：不存在的轮次存不进向量。
func TestTranscriptVectors(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t)
	note := brain.ChatMessage{Role: brain.RoleUser, Text: "【现在的情况】到点提醒 #1", Synthetic: true}
	reminder := brain.ConversationTurn{Seq: 3, At: time.Unix(1_700_000_003, 0),
		Messages: []brain.ChatMessage{note, {Role: brain.RoleAssistant, Text: "该喝水了。"}}}
	record := brain.ConversationRecord{Person: "主人", TurnCount: 3, UpdatedAt: time.Now(),
		History: []brain.ConversationTurn{numberedTurn(1, "关西学院哪个学部有名", "法学部和经济学部"), numberedTurn(2, "二", "答二"), reminder}}
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	pending, err := store.UnindexedTurns(ctx, "e5", 10)
	if err != nil || len(pending) != 3 {
		t.Fatalf("三轮都要算：%+v %v", pending, err)
	}
	if pending[0].Said != "关西学院哪个学部有名" || pending[0].Answered != "法学部和经济学部" || pending[2].Said != "" ||
		pending[2].Text() != "haro：该喝水了。" {
		t.Errorf("主人说的、haro 答的（系统附注不算）：%+v", pending)
	}
	for _, turn := range pending {
		if _, err := store.SaveTurnVector(ctx, turn.Person, turn.Seq, "e5", turn.Digest(), []float32{float32(turn.Seq)}); err != nil {
			t.Fatal(err)
		}
	}
	if pending, _ := store.UnindexedTurns(ctx, "e5", 10); len(pending) != 0 {
		t.Fatalf("算过的不再要：%+v", pending)
	}
	record.History[1] = numberedTurn(2, "二", "答二（听到的部分）") // 第 2 轮被打断，改成听到的部分
	if err := store.SaveConversation(record); err != nil {
		t.Fatal(err)
	}
	if pending, _ := store.UnindexedTurns(ctx, "e5", 10); len(pending) != 1 || pending[0].Seq != 2 {
		t.Fatalf("文字变了的那一轮要重算：%+v", pending)
	}
	if pending, _ := store.UnindexedTurns(ctx, "bge", 10); len(pending) != 3 {
		t.Errorf("换了模型都要重算：%+v", pending)
	}
	vectors, err := store.TurnVectors(ctx, "e5")
	if err != nil || len(vectors) != 3 || vectors[0].Vector[0] != 1 {
		t.Errorf("向量：%+v %v", vectors, err)
	}
	turns, err := store.TranscriptTurns(ctx, "主人", []int64{2, 9, 1})
	if err != nil || len(turns) != 2 || turns[0].Seq != 2 || turns[1].Answered != "法学部和经济学部" || turns[1].At.IsZero() {
		t.Errorf("按编号取：%+v %v", turns, err)
	}
	if saved, err := store.SaveTurnVector(ctx, "主人", 99, "e5", "x", []float32{1}); err != nil || saved {
		t.Error("不存在的轮次不该存进向量")
	}
}

// 分线程之前的库（第 3 版）：对话、最近几轮、完整记录、向量都原样搬到语音那条线程（”）下，一行不少；之后接着编号。
func TestThreadMigrationKeepsEverything(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "conversations.db")
	old, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	previous := fstest.MapFS{}
	for _, name := range []string{"00001_conversations.sql", "00002_transcript.sql", "00003_transcript_vectors.sql"} {
		data, err := fs.ReadFile(migrationFiles, "migrations/"+name)
		if err != nil {
			t.Fatal(err)
		}
		previous["migrations/"+name] = &fstest.MapFile{Data: data}
	}
	if err := sqliteschema.Migrate(ctx, old, previous); err != nil {
		t.Fatal(err)
	}
	if _, err := old.ExecContext(ctx, `INSERT INTO conversations (person, persona_id, summary, tool_call_count, turn_count, open_turn, updated_at)
			VALUES ('主人', 'buddy', '旧摘要', 7, 3, NULL, 100), ('老大', '', '', 0, 1, NULL, 50);
		INSERT INTO turns (person, part, position, at, messages, seq) VALUES
			('主人', 'unsummarized', 0, 1, '[{"role":"assistant","text":"较早"}]', 1),
			('主人', 'history', 0, 2, '[{"role":"assistant","text":"最近一"}]', 2),
			('主人', 'history', 1, 3, '[{"role":"assistant","text":"最近二"}]', 3),
			('老大', 'history', 0, 4, '[{"role":"assistant","text":"老大的"}]', 1);
		INSERT INTO transcript (person, seq, at, messages) SELECT person, seq, at, messages FROM turns;
		INSERT INTO transcript_vectors (person, seq, model, digest, vector) VALUES ('主人', 2, 'e5', 'd', x'00000000');`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	store, err := OpenSQLite(ctx, path)
	if err != nil {
		t.Fatalf("升级：%v", err)
	}
	defer store.Close()
	record, ok, err := store.LoadConversation("主人", brain.VoiceThread)
	if err != nil || !ok || record.PersonaID != "buddy" || record.Summary != "旧摘要" || record.ToolCallCount != 7 || record.TurnCount != 3 ||
		len(record.Unsummarized) != 1 || len(record.History) != 2 || record.History[1].Seq != 3 {
		t.Errorf("主人的对话：%+v %v", record, err)
	}
	if other, ok, _ := store.LoadConversation("老大", brain.VoiceThread); !ok || len(other.History) != 1 {
		t.Errorf("老大的对话：%+v", other)
	}
	if got := transcriptOf(t, store, "主人"); got[1] != "较早" || got[3] != "最近二" {
		t.Errorf("完整记录：%v", got)
	}
	if vectors, err := store.TurnVectors(ctx, "e5"); err != nil || len(vectors) != 1 || vectors[0].Seq != 2 {
		t.Errorf("向量：%+v %v", vectors, err)
	}
	if last, err := store.LastSeq("主人"); err != nil || last != 3 {
		t.Errorf("编号到第几了：%d %v", last, err)
	}
	if backups, err := sqliteschema.Backups(path); err != nil || len(backups) != 1 {
		t.Errorf("迁移前应有备份：%v %v", backups, err)
	}
}

// migrationsBefore 是第 last 版为止的迁移（以前的程序带的那些）。
func migrationsBefore(t *testing.T, last string) fstest.MapFS {
	t.Helper()
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	kept := fstest.MapFS{}
	for _, name := range names {
		if path.Base(name) > last {
			continue
		}
		data, err := fs.ReadFile(migrationFiles, name)
		if err != nil {
			t.Fatal(err)
		}
		kept[name] = &fstest.MapFile{Data: data}
	}
	return kept
}

// 第 7 版的库升上来：每一轮原样在，都还带着工具结果。退回旧版：库打得开，照旧整份存（不认识新的一列）；再升回来也读得了，
// 旧版存过的那些当成还带着。
func TestResultsWithheldMigration(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "conversations.db")
	asOldVersion := func(statement string) {
		t.Helper()
		db, err := sqliteschema.Open(ctx, file, migrationsBefore(t, "00007_turn_origin.sql"), sqliteschema.Options{ForeignKeys: true})
		if err != nil {
			t.Fatalf("旧版打不开：%v", err)
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("旧版写不了：%v", err)
		}
	}
	const saveTurn = `DELETE FROM turns WHERE person = '主人';
		INSERT INTO turns (person, thread, part, position, seq, at, messages, via, terminal_id)
			VALUES ('主人', '', 'history', 0, 1, 100, '[{"role":"tool","tool_name":"x","text":"查到的"}]', 'app', '')`
	asOldVersion(`INSERT INTO conversations (person, thread, turn_count, updated_at) VALUES ('主人', '', 1, 100);` + saveTurn)
	loadTurn := func(change func(*brain.ConversationRecord)) brain.ConversationTurn {
		t.Helper()
		store, err := OpenSQLite(ctx, file)
		if err != nil {
			t.Fatalf("升级：%v", err)
		}
		defer store.Close()
		record, ok, err := store.LoadConversation("主人", brain.VoiceThread)
		if err != nil || !ok || len(record.History) != 1 || record.History[0].Messages[0].Text != "查到的" || record.History[0].Via != "app" {
			t.Fatalf("升级后读到：%+v %v", record, err)
		}
		loaded := record.History[0]
		if change != nil {
			change(&record)
			if err := store.SaveConversation(record); err != nil {
				t.Fatal(err)
			}
		}
		return loaded
	}
	if loadTurn(func(record *brain.ConversationRecord) { record.History[0].ResultsWithheld = true }).ResultsWithheld {
		t.Error("旧库里的轮次应还带着工具结果")
	}
	if !loadTurn(nil).ResultsWithheld {
		t.Error("记下以后重新打开应还记着")
	}
	asOldVersion(saveTurn)
	turn := loadTurn(nil)
	if turn.ResultsWithheld {
		t.Error("旧版整份存过以后当成还带着")
	}
	if turn.OutsideSeen != brain.OutsideUnknown || !turn.SawOutsideContent() {
		t.Errorf("旧版写的那一轮不知道看没看过别人写的内容：有工具结果的从严，%q", turn.OutsideSeen)
	}
}

// 同一个人的两条线程：各存各的历史，编号共用一套（完整记录里不撞号）；同一编号别的线程写不进来。
func TestThreadsShareNumbering(t *testing.T) {
	store, _ := openTestStore(t)
	voice := brain.ConversationRecord{Person: "主人", TurnCount: 1, UpdatedAt: time.Now(),
		History: []brain.ConversationTurn{numberedTurn(1, "语音问", "语音答")}}
	chat := brain.ConversationRecord{Person: "主人", Thread: "t1", TurnCount: 2, UpdatedAt: time.Now(),
		History: []brain.ConversationTurn{numberedTurn(2, "打字问", "打字答")}}
	for _, record := range []brain.ConversationRecord{voice, chat} {
		if err := store.SaveConversation(record); err != nil {
			t.Fatal(err)
		}
	}
	if got, _, _ := store.LoadConversation("主人", "t1"); len(got.History) != 1 || got.History[0].Seq != 2 {
		t.Errorf("App 的线程：%+v", got)
	}
	if got, _, _ := store.LoadConversation("主人", brain.VoiceThread); len(got.History) != 1 || got.History[0].Seq != 1 {
		t.Errorf("语音那条：%+v", got)
	}
	if last, _ := store.LastSeq("主人"); last != 2 {
		t.Errorf("编号共用：%d", last)
	}
	clash := brain.ConversationRecord{Person: "主人", Thread: "t2", TurnCount: 2, UpdatedAt: time.Now(),
		History: []brain.ConversationTurn{numberedTurn(2, "撞号", "撞号")}}
	var kept *TranscriptKeptError
	if err := store.SaveConversation(clash); !errors.As(err, &kept) {
		t.Errorf("别的线程用了同一编号：不覆盖完整记录：%v", err)
	}
	if got := transcriptOf(t, store, "主人"); got[2] != "打字答" {
		t.Errorf("完整记录没被盖掉：%v", got)
	}
}

// 每一轮怎么结束的跟着存：播放中被打断的改成停下；旧版程序写回来的不知道（空），完整记录里原来记的留着。
func TestTurnEndingIsKept(t *testing.T) {
	store, _ := openTestStore(t)
	turn := numberedTurn(1, "讲个故事", "从前有座山")
	save := func(ending brain.TurnEnding) {
		t.Helper()
		turn.Ending = ending
		if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", TurnCount: 1, UpdatedAt: time.Now(), History: []brain.ConversationTurn{turn}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ saved, history, transcript brain.TurnEnding }{
		{"", "", ""}, {brain.EndingCompleted, brain.EndingCompleted, brain.EndingCompleted}, {brain.EndingStopped, brain.EndingStopped, brain.EndingStopped},
		{"", "", brain.EndingStopped},
	} {
		save(c.saved)
		record, _, err := store.LoadConversation("主人", "")
		if err != nil {
			t.Fatal(err)
		}
		turns, err := store.ThreadTurns(t.Context(), "主人", "", 0, 5)
		if err != nil {
			t.Fatal(err)
		}
		found, err := store.SearchTurns(t.Context(), "主人", "有座山", 5)
		if err != nil {
			t.Fatal(err)
		}
		if record.History[0].Ending != c.history || turns[0].Ending != c.transcript || found[0].Ending != c.transcript {
			t.Errorf("存 %q：窗口 %q，完整记录 %q，搜到的 %q", c.saved, record.History[0].Ending, turns[0].Ending, found[0].Ending)
		}
	}
}

// 第 12 版的库升上来：并过的轮次不会都变成要重新并；换了回答的只记那一轮。退回旧版：照旧写得了；再升回来，记着的还在。
func TestRemergeMigration(t *testing.T) {
	ctx, file := t.Context(), filepath.Join(t.TempDir(), "conversations.db")
	asOldVersion := func(statement string) {
		t.Helper()
		db, err := sqliteschema.Open(ctx, file, migrationsBefore(t, "00012_turn_versions.sql"), sqliteschema.Options{ForeignKeys: true})
		if err != nil {
			t.Fatalf("旧版打不开：%v", err)
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("旧版写不了：%v", err)
		}
	}
	toMerge := func(change func(*SQLiteStore)) (seqs []int64) {
		t.Helper()
		store, err := OpenSQLite(ctx, file)
		if err != nil {
			t.Fatalf("升级：%v", err)
		}
		defer store.Close()
		if change != nil {
			change(store)
		}
		pool, err := store.BackstoryOf(ctx, "主人")
		if err != nil {
			t.Fatal(err)
		}
		turns, err := store.TurnsToMerge(ctx, "主人", pool.MergedSeq, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range turns {
			seqs = append(seqs, turn.Seq)
		}
		return seqs
	}
	const messages = `'[{"role":"user","text":"问"},{"role":"assistant","text":"答"}]'`
	asOldVersion(`INSERT INTO transcript (person, seq, thread, at, messages) VALUES ('主人', 1, 't1', 100, ` + messages + `), ('主人', 2, '', 200, ` + messages + `);
		INSERT INTO backstory_state (person, merged_seq) VALUES ('主人', 2)`)
	if seqs := toMerge(nil); len(seqs) != 0 {
		t.Errorf("升上来：并过的不重来，%v", seqs)
	}
	revise := func(store *SQLiteStore) {
		revised := numberedTurn(1, "问", "新的答")
		revised.At, revised.AnsweredAt = time.Unix(100, 0), time.Unix(300, 0)
		if err := store.ReviseTurn(brain.ConversationRecord{Person: "主人", Thread: "t1", TurnCount: 1, UpdatedAt: time.Unix(300, 0),
			History: []brain.ConversationTurn{revised}}, 1, nil); err != nil {
			t.Fatal(err)
		}
	}
	if seqs := toMerge(revise); !slices.Equal(seqs, []int64{1}) {
		t.Errorf("换了第 1 轮的回答：要重新并 %v", seqs)
	}
	asOldVersion(`INSERT INTO transcript (person, seq, thread, at, messages) VALUES ('主人', 3, '', 400, ` + messages + `)`)
	if seqs := toMerge(nil); !slices.Equal(seqs, []int64{1, 3}) {
		t.Errorf("退回旧版再升回来：要并 %v", seqs)
	}
}

// 第 14 版的库升上来：每一轮原样在、图都还带着；记下不再带的、图片的拍摄时间存得住。退回旧版：库打得开，照旧整份存（不认识新的列）；
// 再升回来也读得了，旧版存过的那些当成还带着。
func TestPicturesMigration(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "conversations.db")
	asOldVersion := func(statement string) {
		t.Helper()
		db, err := sqliteschema.Open(ctx, file, migrationsBefore(t, "00015_pictures_withheld.sql"), sqliteschema.Options{ForeignKeys: true})
		if err != nil {
			t.Fatalf("旧版打不开：%v", err)
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("旧版写不了：%v", err)
		}
	}
	const saveTurn = `DELETE FROM turns WHERE person = '主人';
		INSERT INTO turns (person, thread, part, position, seq, at, messages, via, terminal_id, tier)
			VALUES ('主人', '', 'history', 0, 1, 100, '[{"role":"user","text":"看","attachment":"a"}]', 'app', '', 'daily')`
	asOldVersion(`INSERT INTO conversations (person, thread, turn_count, updated_at) VALUES ('主人', '', 1, 100);
		INSERT INTO attachments (id, person, thread, width, height, bytes, created_at) VALUES ('a', '主人', '', 40, 20, 900, 100);` + saveTurn)
	open := func(use func(*SQLiteStore, *brain.ConversationRecord)) {
		t.Helper()
		store, err := OpenSQLite(ctx, file)
		if err != nil {
			t.Fatalf("升级：%v", err)
		}
		defer store.Close()
		record, ok, err := store.LoadConversation("主人", brain.VoiceThread)
		if err != nil || !ok || len(record.History) != 1 || len(record.History[0].Messages[0].Pictures()) != 1 {
			t.Fatalf("升级后读到：%+v %v", record, err)
		}
		use(store, &record)
	}
	open(func(store *SQLiteStore, record *brain.ConversationRecord) {
		if record.History[0].PicturesWithheld {
			t.Error("旧库里的图应还带着")
		}
		if old, err := store.AttachmentOf(ctx, "主人", "a"); err != nil || old.TakenAt != "" || old.Width != 40 {
			t.Errorf("旧库里的图片：%+v %v", old, err)
		}
		record.History[0].PicturesWithheld = true
		if err := store.SaveConversation(*record); err != nil {
			t.Fatal(err)
		}
		if err := store.AddAttachment(ctx, Attachment{ID: "b", Person: "主人", TakenAt: "2026-12-20T18:33:05+09:00", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	})
	open(func(store *SQLiteStore, record *brain.ConversationRecord) {
		if photo, err := store.AttachmentOf(ctx, "主人", "b"); err != nil || photo.TakenAt != "2026-12-20T18:33:05+09:00" || !record.History[0].PicturesWithheld {
			t.Errorf("重新打开：%+v %v，不再带 = %v", photo, err, record.History[0].PicturesWithheld)
		}
	})
	asOldVersion(saveTurn)
	open(func(_ *SQLiteStore, record *brain.ConversationRecord) {
		if record.History[0].PicturesWithheld {
			t.Error("旧版整份存过以后当成还带着")
		}
	})
}

// 退回旧版：它只认得第一张图，重存窗口里的几轮时把其余的从消息里丢掉了。再升回来，历史、完整的记录、搜索里几张都还在。
func TestSeveralPicturesSurviveTheOldVersion(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "conversations.db")
	pictures := []brain.Attachment{{ID: "a", Width: 40, Height: 20, Bytes: 9}, {ID: "b"}, {ID: "c"}}
	at := time.Unix(100, 0)
	store, err := OpenSQLite(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	turn := brain.ConversationTurn{Seq: 1, At: at, Via: brain.ViaApp, Messages: []brain.ChatMessage{
		{Role: brain.RoleUser, Text: "三张", Attachment: "a", Attachments: pictures}, {Role: brain.RoleAssistant, Text: "好。"}}}
	if err := store.SaveConversation(brain.ConversationRecord{Person: "主人", TurnCount: 1, UpdatedAt: at, History: []brain.ConversationTurn{turn}}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	db, err := sqliteschema.Open(ctx, file, migrationsBefore(t, "00015_pictures_withheld.sql"), sqliteschema.Options{ForeignKeys: true})
	if err != nil {
		t.Fatal(err)
	}
	const rewritten = `[{"role":"user","text":"三张","attachment":"a"},{"role":"assistant","text":"好。"}]`
	if _, err := db.ExecContext(ctx, `DELETE FROM turns; INSERT INTO turns (person, thread, part, position, seq, at, messages) VALUES ('主人', '', 'history', 0, 1, 100, ?);
		UPDATE transcript SET messages = ? WHERE person = '主人' AND seq = 1`, rewritten, rewritten); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if store, err = OpenSQLite(ctx, file); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	record, _, err := store.LoadConversation("主人", brain.VoiceThread)
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := store.ThreadTurns(ctx, "主人", brain.VoiceThread, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	found, err := store.SearchTurns(ctx, "主人", "三张", 10)
	if err != nil {
		t.Fatal(err)
	}
	for where, messages := range map[string][]brain.ChatMessage{"历史": record.History[0].Messages, "完整的记录": recorded[0].Messages, "搜索": found[0].Messages} {
		if got := messages[0].Pictures(); !slices.Equal(got, pictures) {
			t.Errorf("%s里的图：%+v", where, got)
		}
	}
}
