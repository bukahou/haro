package conversationstore

import (
	"path/filepath"
	"testing"
	"time"
)

// 要紧的提醒走到哪了：存得下、读得回；等着、没确认、应过各在各的清单里；不要紧的没有这一套；两个人互不影响。
func TestOutreachAnswers(t *testing.T) {
	ctx, now := t.Context(), time.Unix(1_800_000_000, 0).UTC()
	store, _ := openTestStore(t)
	important := func(seq int, id string) {
		t.Helper()
		turn := outreachTurn(seq, id, "该吃药了")
		turn.Outreach.Important, turn.Outreach.Lead, turn.Outreach.Due = true, time.Hour, now
		turn.Outreach.Target.OccurrenceStart = now.Add(time.Hour)
		save(t, store, "主人", turn)
	}
	message := func(id string) OutreachMessage {
		t.Helper()
		message, ok, err := store.OutreachMessageOf(ctx, "主人", id)
		if err != nil || !ok {
			t.Fatal(id, ok, err)
		}
		return message
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	important(1, "r1")
	if got := message("r1"); !got.Important || got.Lead != time.Hour || !got.Due.Equal(now) || !got.Target.OccurrenceStart.Equal(now.Add(time.Hour)) || got.Person != "主人" || got.Answer != (OutreachAnswer{}) {
		t.Errorf("刚存下：%+v", got)
	}
	must(store.AwaitOutreachAnswer(ctx, "主人", "r1", "speak", now.Add(5*time.Minute), now.Add(10*time.Minute)))
	must(store.AwaitOutreachAnswer(ctx, "主人", "r1", "app", time.Time{}, now)) // 早就在等的不动
	if got := message("r1").Answer; got.ToldHow != "speak" || !got.AgainAt.Equal(now.Add(5*time.Minute)) || !got.GiveUpAt.Equal(now.Add(10*time.Minute)) {
		t.Errorf("在等：%+v", got)
	}
	if told, answered, err := store.OutreachStanding(ctx, "主人", "r1"); !told || answered || err != nil {
		t.Errorf("告诉过、没应：%v %v %v", told, answered, err)
	}
	must(store.OutreachSaidAgain(ctx, "主人", "r1", now.Add(5*time.Minute), now.Add(11*time.Minute)))
	if waiting, err := store.AwaitingOutreach(ctx); err != nil || len(waiting) != 1 || !waiting[0].Answer.AgainAt.IsZero() || !waiting[0].Answer.GiveUpAt.Equal(now.Add(11*time.Minute)) {
		t.Errorf("说过第二遍：%+v %v", waiting, err)
	}
	must(store.GiveUpOutreachAnswer(ctx, "主人", "r1", "", now.Add(11*time.Minute)))
	if ids, err := store.AcknowledgeHeard(ctx, "主人", now, "speak"); err != nil || len(ids) != 0 {
		t.Errorf("没确认以后说话不算应：%v %v", ids, err)
	}
	if list, _ := store.UnconfirmedOutreach(ctx, "主人", "missed"); len(list) != 1 || !list[0].Answer.Unconfirmed() {
		t.Errorf("没确认的：%+v", list)
	}
	if unseen, unconfirmed, _ := store.CountOutreach(ctx, "主人"); unseen != 1 || unconfirmed != 1 {
		t.Errorf("各有几条：%d %d", unseen, unconfirmed)
	}
	for range 2 {
		if found, err := store.AcknowledgeOutreach(ctx, "主人", "r1", now.Add(time.Hour), true); !found || err != nil {
			t.Fatal(found, err)
		}
	}
	must(store.GiveUpOutreachAnswer(ctx, "主人", "r1", "", now))
	if got := message("r1"); !got.Answer.Acknowledged() || got.Answer.Unconfirmed() || !got.Seen() {
		t.Errorf("应过了：%+v", got)
	}
	if found, err := store.AcknowledgeOutreach(ctx, "邻居", "r1", now, true); found || err != nil {
		t.Errorf("别人的：%v %v", found, err)
	}
	plain := outreachTurn(2, "todo-1", "交电费")
	save(t, store, "主人", plain)
	must(store.AwaitOutreachAnswer(ctx, "主人", "todo-1", "speak", now, now))
	must(store.GiveUpOutreachAnswer(ctx, "主人", "todo-1", "missed", now))
	if got := message("todo-1").Answer; got != (OutreachAnswer{}) {
		t.Errorf("不要紧的：%+v", got)
	}
}

// 家里还没说就先应了的：存下那一条时算应过、看过；过了一天的清掉；彻底删一个人时一起没。
func TestEarlyAnswers(t *testing.T) {
	ctx, now := t.Context(), time.Unix(1_800_000_000, 0).UTC()
	store, _ := openTestStore(t)
	count := func() (rows int) {
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM outreach_early_answers`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	for i, id := range []string{"旧的", "r1", "r1"} {
		if err := store.AcknowledgeEarly(ctx, "主人", id, now.Add(time.Duration(i)*25*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if told, answered, _ := store.OutreachStanding(ctx, "主人", "r1"); told || !answered || count() != 1 {
		t.Errorf("先应了：%v %v，记着 %d 条", told, answered, count())
	}
	turn := outreachTurn(1, "r1", "该吃药了")
	turn.Outreach.Important = true
	save(t, store, "主人", turn)
	if got, _, _ := store.OutreachMessageOf(ctx, "主人", "r1"); !got.Answer.Acknowledged() || !got.Seen() {
		t.Errorf("存下以后：%+v", got)
	}
	if err := store.AcknowledgeEarly(ctx, "主人", "r1", now); err != nil || count() > 1 {
		t.Errorf("已经有了的记在它上面：%v，记着 %d 条", err, count())
	}
	if _, err := store.ErasePerson(ctx, "主人"); err != nil || count() != 0 {
		t.Errorf("彻底删：%v，还记着 %d 条", err, count())
	}
}

// 启动时清掉早就没用了的：旧版彻底删人时不认得这张表，留下的不会一直在。刚记下的留着。
func TestOldEarlyAnswersAreForgottenOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversations.db")
	open := func() *SQLiteStore {
		store, err := OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := open()
	for id, ago := range map[string]time.Duration{"昨天以前的": 25 * time.Hour, "刚记下的": time.Minute} {
		if _, err := store.db.Exec(`INSERT INTO outreach_early_answers (person, outreach_id, at) VALUES ('主人', ?, ?)`, id, time.Now().Add(-ago).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.Close()
	store = open()
	defer store.Close()
	_, old, _ := store.OutreachStanding(t.Context(), "主人", "昨天以前的")
	if _, recent, err := store.OutreachStanding(t.Context(), "主人", "刚记下的"); err != nil || old || !recent {
		t.Errorf("昨天以前的 %v，刚记下的 %v（%v）", old, recent, err)
	}
}
