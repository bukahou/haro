package briefing_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/todos"
)

// 中途变了的几种：改时间、关了再开、临时安静、停着、跨过零点、账号没了；和「昨晚留下的」只有别处没有的那几件。

// put 把一条「找你」的消息放进主对话，写成 when 那时的。
func (h *house) put(when time.Time, message *brain.Outreach, text string) {
	h.t.Helper()
	if err := h.book.PutOutreach(h.t.Context(), "主人", brain.OutreachMessage{Outreach: *message, Text: text}); err != nil {
		h.t.Fatal(err)
	}
	unwrite(h.t, filepath.Join(h.dir(), "conversations.db"), `UPDATE outreach SET at = ? WHERE outreach_id = ?`, when.Unix(), message.ID)
}

// missed 放一条 when 那时没人应的要紧提醒。
func (h *house) missed(when time.Time, event, text string) {
	h.t.Helper()
	message := outreach.ReminderMessage(event, 0, when)
	message.Important = true
	h.put(when, message, text)
	if err := h.conversations.GiveUpOutreachAnswer(h.t.Context(), "主人", message.ID, "missed", when.Add(30*time.Minute)); err != nil {
		h.t.Fatal(err)
	}
}

func clock(t *testing.T, text string) time.Duration {
	t.Helper()
	at := must[time.Time](t)(time.Parse("15:04", text))
	return time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute
}

// 一天里改几点、关了再开、重启：最多一份，编号不变；没到新的钟点不出；关着过了钟点的，中午以前再打开马上出，中午以后才打开当天不出。
func TestChangingTheTimeDuringTheDay(t *testing.T) {
	type step struct {
		now, do string // do：off / on / restart，或者改到几点（HH:MM）
		count   int    // 之后一共几条
	}
	for name, steps := range map[string][]step{
		"没到点就改晚":         {{"06:50", "08:00", 0}, {"07:30", "", 0}, {"08:00", "", 1}},
		"没到点就改早，已经过了":    {{"06:50", "06:00", 1}, {"07:00", "", 1}},
		"出了以后改晚，到点不再出":   {{"07:00", "", 1}, {"07:10", "09:00", 1}, {"09:00", "", 1}},
		"出了以后关了再开、再改":    {{"07:00", "", 1}, {"07:10", "off", 1}, {"07:20", "on", 1}, {"07:30", "restart", 1}, {"07:40", "08:00", 1}, {"08:00", "", 1}},
		"关着过了钟点，中午以前打开":  {{"06:50", "off", 0}, {"07:30", "", 0}, {"10:00", "on", 1}},
		"关着过了钟点，中午以后才打开": {{"06:50", "off", 0}, {"12:00", "on", 0}, {"15:00", "", 0}},
		"停着的时候过了改过的钟点":   {{"06:50", "08:00", 0}, {"09:00", "restart", 1}},
		"停到中午以后":         {{"12:00", "restart", 0}},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDisk(t)
			h := d.start(t, at(23, 6, 30), nil)
			h.event("主人", "开会", at(23, 15, 0), at(23, 16, 0))
			for _, step := range steps {
				now := at(23, 0, 0).Add(clock(t, step.now))
				change := outreach.BriefingChange{}
				switch step.do {
				case "restart":
					h.stop()
					h = d.start(t, now, nil)
				case "on", "off":
					change.Enabled = new(step.do == "on")
				case "":
				default:
					change.At = new(clock(t, step.do))
				}
				h.now.Store(now.Unix())
				if change != (outreach.BriefingChange{}) {
					h.change("主人", outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{outreach.EditionMorning: change}})
				}
				h.goTo(now)
				if message := h.waitFor("主人", step.count); step.count > 0 && message.ID != outreach.BriefingMessage(now, outreach.EditionMorning).ID {
					t.Errorf("%s：%s", step.now, message.ID)
				}
			}
		})
	}
}

// 晚上那份到了零点还没读出来的不再出：过了零点说的「明天」就不对了；第二天早上那份照常。
func TestNotIssuedAfterMidnight(t *testing.T) {
	h := newDisk(t).start(t, at(23, 20, 0), nil)
	h.event("主人", "开会", at(24, 15, 0), at(24, 16, 0))
	h.receipts.broken.Store(true)
	h.goTo(at(23, 23, 59))
	h.waitFor("主人", 0)
	h.now.Store(at(24, 0, 0).Unix())
	h.receipts.broken.Store(false)
	h.goTo(at(24, 0, 0))
	h.waitFor("主人", 0)
	h.goTo(at(24, 7, 0))
	if message := h.waitFor("主人", 1); message.ID != outreach.BriefingMessage(at(24, 0, 0), outreach.EditionMorning).ID {
		t.Errorf("第二天早上：%s", message.ID)
	}
}

// 零点前开始读、读完过了零点的也不出。
func TestNotIssuedWhenReadingPassesMidnight(t *testing.T) {
	h := newDisk(t).start(t, at(23, 19, 0), nil)
	h.event("主人", "开会", at(24, 15, 0), at(24, 16, 0))
	read := make(chan struct{})
	during := func() { h.now.Store(at(24, 0, 0).Unix()); close(read) }
	h.receipts.during.Store(&during)
	h.goTo(at(23, 23, 59))
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("一直没去读")
	}
	h.goTo(at(24, 7, 0))
	if message := h.waitFor("主人", 1); message.ID != outreach.BriefingMessage(at(24, 0, 0), outreach.EditionMorning).ID {
		t.Errorf("只该有第二天早上的：%s", message.ID)
	}
}

// 账号软删除以后不再出；到期彻底删掉以后，什么都不再写回来（软删除到彻底删隔着三十天，出一份最多几十秒，碰不上）。
func TestErasedAccountStaysErased(t *testing.T) {
	d := newDisk(t)
	h := d.start(t, at(23, 6, 59), nil)
	h.receipts.count.Store(1)
	h.goTo(at(23, 7, 0))
	h.waitFor("主人", 1)
	h.waitFor("邻居", 1)
	d.owners.Store(&[]string{"邻居"})
	h.goTo(at(23, 21, 0))
	h.waitFor("邻居", 2)
	h.waitFor("主人", 1)
	if err := h.briefings.ErasePerson(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	if err := h.conversations.ErasePerson(t.Context(), "主人"); err != nil {
		t.Fatal(err)
	}
	h.goTo(at(24, 7, 0))
	h.waitFor("邻居", 3)
	h.waitFor("主人", 0)
	h.stop()
	if left := countRows(t, filepath.Join(d.dir, "notes.db"), `SELECT (SELECT COUNT(*) FROM briefings WHERE person = '主人') + (SELECT COUNT(*) FROM briefing_weather WHERE person = '主人')`); left != 0 {
		t.Errorf("还留着 %d 行", left)
	}
}

// 临时安静里不附在回答后面，结束以后（中午以前）再附；说「别出声」的那一轮已经附上了的，不算说过。每天的安静时段里照附：开口就是醒了。
func TestNotCarriedWhileSilenced(t *testing.T) {
	h := newDisk(t).start(t, at(23, 5, 59), nil)
	h.receipts.count.Store(1)
	h.change("主人", outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{outreach.EditionMorning: {At: new(6 * time.Hour)}}})
	h.goTo(at(23, 6, 0))
	h.waitFor("主人", 1)
	carried := func() bool { return len(h.briefings.Brief("主人").Lines) > 0 }
	if !carried() {
		t.Fatal("每天的安静时段里（23:00–07:00）开口：照附")
	}
	asking := h.briefings.Brief("主人") // 「我要开会，先别出声」：这一轮已经附上了
	h.now.Store(at(23, 6, 0).Unix() + 5)
	h.change("主人", outreach.Change{QuietUntil: new(at(23, 8, 0))})
	asking.Delivered()
	if carried() {
		t.Error("临时安静里不附")
	}
	h.goTo(at(23, 8, 0))
	if !carried() {
		t.Fatal("安静结束以后再附")
	}
	later := h.briefings.Brief("主人")
	later.Delivered()
	if carried() {
		t.Error("听完了不再附")
	}
	if !h.messages("主人")[0].Seen() {
		t.Error("听完了算看过")
	}
}

// 只有昨晚留下的普通提醒时不附：那几件别处没有附着，说了也没头没尾，也不算看过；有别的要说时，写的是「有就说，没有就不提」。
func TestOvernightAloneIsNotCarried(t *testing.T) {
	h := newDisk(t).start(t, at(23, 6, 59), nil)
	h.put(at(23, 2, 0), outreach.ReminderMessage("ev1", 0, at(23, 2, 0)), "该收衣服了。")
	h.goTo(at(23, 7, 0))
	h.waitFor("主人", 2)
	if _, lines := h.shown("主人", outreach.EditionMorning); !slices.Equal(lines, []string{"overnight：该收衣服了。"}) {
		t.Fatalf("App 里：%q", lines)
	}
	if lines := h.briefings.Brief("主人").Lines; len(lines) != 0 {
		t.Errorf("附上了：%q", lines)
	}
	h.todo("主人", "交电费", todos.OnDate(date(23)))
	if lines := h.briefings.Brief("主人").Lines; len(lines) != 1 || !strings.Contains(lines[0], "没有就不提") {
		t.Errorf("还有要办的：%q", lines)
	}
}

// 每天的要紧提醒几天没应：只留最近的一次，昨晚真正留下的不被挤掉；提前量不同的、别的提醒各算各的。
func TestSameReminderUnconfirmedForDays(t *testing.T) {
	h := newDisk(t).start(t, at(18, 6, 0), nil)
	for day := 18; day <= 22; day++ {
		h.missed(at(day, 8, 0), "pills", "该吃药了。")
	}
	h.missed(at(21, 9, 0), "train", "该出门赶车了。")
	h.put(at(23, 2, 0), outreach.ResearchMessage(1), "调查「哪种好」查完了。")
	h.now.Store(at(23, 7, 0).Unix())
	if _, lines := h.shown("主人", outreach.EditionMorning); !slices.Equal(lines, []string{"overnight：没确认：该出门赶车了。", "overnight：没确认：该吃药了。", "overnight：调查「哪种好」查完了。"}) {
		t.Errorf("%q", lines)
	}
	if list := must[[]conversationstore.OutreachMessage](t)(h.conversations.UnconfirmedOutreach(context.Background(), "主人", "")); len(list) != 6 {
		t.Errorf("没确认的记录都还在：%d 条", len(list))
	}
}

// 到点以后、还没放进主对话的一会儿写着正在出；出了、没有要说的、没到点、关着的都不是。
func TestIssuing(t *testing.T) {
	d := newDisk(t)
	h := d.start(t, at(23, 6, 0), nil)
	h.receipts.count.Store(1)
	issuing := func() bool { shown, _ := h.shown("主人", outreach.EditionMorning); return shown.Issuing }
	if issuing() {
		t.Error("没到点")
	}
	release := make(chan struct{})
	d.sky.hold.Store(&release)
	h.goTo(at(23, 7, 0))
	for deadline := time.Now().Add(3 * time.Second); d.sky.asked.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	h.morning(false)
	if issuing() {
		t.Error("关着的")
	}
	h.morning(true)
	d.sky.hold.Store(nil) // App 里打开的那一次照常查得到
	if !issuing() || len(h.messages("主人")) != 0 {
		t.Error("正在查天气：还没出")
	}
	close(release)
	h.waitFor("主人", 1)
	for deadline := time.Now().Add(3 * time.Second); issuing(); time.Sleep(time.Millisecond) { // 放进主对话以后才记下
		if time.Now().After(deadline) {
			t.Fatal("出了")
		}
	}
	h.receipts.count.Store(0)
	h.goTo(at(24, 7, 0))
	for deadline := time.Now().Add(3 * time.Second); issuing(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("那时没有要说的")
		}
	}
	h.goTo(at(24, 12, 0))
	if issuing() {
		t.Error("过了中午")
	}
}

func (h *house) morning(enabled bool) {
	h.t.Helper()
	h.change("主人", outreach.Change{Briefings: map[outreach.Edition]outreach.BriefingChange{outreach.EditionMorning: {Enabled: &enabled}}})
}
