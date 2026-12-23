package watches

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/webpage"
)

// 认得出是同一处：清单很长的、类名每次打开都不一样的；看了答不成的、日志里写什么。

// newest 盯清单：指最上面的两条，新冒出来的里写着「公告」的算，值是第一条。
func (d *desk) newest() {
	d.judge.locate = func(request LocateRequest) (Location, error) {
		at := lineOf(request.Lines, "公告")
		if at == 0 {
			return Location{}, nil
		}
		return Location{Found: true, Entries: true, Lines: []int{at, at + 1}, Value: request.Lines[at-1].Text}, nil
	}
	d.judge.judge = func(request JudgeRequest) (Verdict, error) {
		at := lineOf(request.Lines, "公告")
		if at == 0 {
			return Verdict{Outcome: OutcomeOther}, nil
		}
		for _, line := range request.Lines {
			if line.Number == at {
				return Verdict{Outcome: OutcomeChanged, Line: at, Value: line.Text}, nil
			}
		}
		return Verdict{Outcome: OutcomeMissing}, nil
	}
}

// 清单比记得下的还长：一个字没变就不问、不说；多了一条才说；掉下去的旧的又出现也不当成新的。
func TestLongLists(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.newest()
	list := func(from, to int) {
		var lines []string
		for i := to; i > from; i-- {
			lines = append(lines, fmt.Sprintf("ul li|公告第 %d 条", i))
		}
		d.web.set(shop, lines...)
	}
	const size = maxKnown + 1000
	list(0, size)
	w := d.create("主人", pageInput("有没有新公告"))
	for range 3 {
		d.next(w)
	}
	if asked := d.judge.asked.Load(); asked != 1 {
		t.Errorf("一个字没变，问了 %d 次", asked-1)
	}
	list(1, size+1)
	d.next(w)
	d.next(w)
	list(0, size+1)
	d.next(w)
	told := fmt.Sprintf("「有没有新公告」有新的：「公告第 %d 条」。", size+1)
	d.told(told)
	if asked := d.judge.asked.Load(); asked != 2 {
		t.Errorf("多了一条，一共问了 %d 次", asked)
	}
}

// 类名每次打开都不一样：值没变就不问模型；变了只把那一带的几行给模型，说得出从多少变到多少。
func TestRandomClassNames(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	visit := 0
	show := func(price string, others ...string) {
		visit++
		lines := []string{fmt.Sprintf("div.h%d h1|耳机", visit), fmt.Sprintf("div.a%d div.b%d|价格 %s", visit, visit, price)}
		for i, other := range others {
			lines = append(lines, fmt.Sprintf("div.c%d p.d%d|%s", visit, i, other))
		}
		for i := range 40 {
			lines = append(lines, fmt.Sprintf("div.e%d p.f%d|评论 %d", visit, i, i))
		}
		d.web.set(shop, lines...)
	}
	show("100円", "送料别", "包装", "保修")
	w := d.create("主人", pageInput("价格"))
	for range 5 {
		show("100円", "送料别", "包装", "保修")
		d.next(w)
	}
	if asked := d.judge.asked.Load(); asked != 1 {
		t.Errorf("值没变，五次里问了 %d 次", asked-1)
	}
	d.told()
	show("80円", "送料别", "包装", "保修")
	d.next(w)
	d.told("「价格」变了：从「100円」变成「80円」。")
	if seen := d.judge.seen; len(seen) != 1 || len(seen[0].Lines) > 2*movedLines+1 {
		t.Errorf("只给那一带的几行：问了 %d 次，给了 %d 行", len(seen), len(seen[0].Lines))
	}
	for range 3 {
		show("80円", "送料别", "包装", "保修")
		d.next(w)
	}
	if asked := d.judge.asked.Load(); asked != 2 {
		t.Errorf("变过以后又不变，一共问了 %d 次", asked)
	}
}

// 打折：原来的价格换了类名划掉，旁边多了新的 —— 字还在，也不能当没变。
func TestSalePriceNextToTheOldOne(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.judge.judge = func(request JudgeRequest) (Verdict, error) {
		if at := lineOf(request.Lines, "9,800円"); at != 0 {
			return Verdict{Outcome: OutcomeChanged, Line: at, Value: "9,800円"}, nil
		}
		return Verdict{Outcome: OutcomeSame}, nil
	}
	d.web.set(shop, "h1|耳机", "div.price|价格 12,800円", "p|送料别")
	w := d.create("主人", pageInput("价格"))
	d.web.set(shop, "h1|耳机", "div.was|价格 12,800円", "div.sale|特价 9,800円", "p|送料别")
	d.next(w)
	d.told("「价格」变了：从「12,800円」变成「9,800円」。")
}

// 类名每次都变的清单：认得出是原来那一块（见过的最多），别的一样样子的块不算；多了一条照样说。
func TestRandomClassNamesInLists(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.newest()
	visit := 0
	show := func(ads string, entries ...string) {
		visit++
		lines := []string{"h1|公司"}
		for _, ad := range strings.Fields(ads) {
			lines = append(lines, fmt.Sprintf("div.a%d ul.x%d li|广告%s", visit, visit, ad))
		}
		for _, entry := range entries {
			lines = append(lines, fmt.Sprintf("div.a%d ul.y%d li|公告%s", visit, visit, entry))
		}
		d.web.set(shop, lines...)
	}
	show("甲 乙 丙", "二", "一")
	w := d.create("主人", pageInput("有没有新公告"))
	for i := range 4 {
		show(fmt.Sprintf("甲%d 乙%d 丙%d", i, i, i), "二", "一")
		d.next(w)
	}
	if asked := d.judge.asked.Load(); asked != 1 {
		t.Errorf("只有广告变了，问了 %d 次", asked-1)
	}
	show("丁", "三", "二", "一")
	d.next(w)
	d.told("「有没有新公告」有新的：「公告三」。")
	show("戊", "四", "三")
	d.next(w)
	d.told("「有没有新公告」有新的：「公告三」。", "「有没有新公告」有新的：「公告四」。")
}

// 看了、答不成的（不肯答、写到了上限、没照要求交回）：照原来的间隔再看，连着几次就停，告诉他；连不上模型的不算。
func TestAnswersThatNeverCome(t *testing.T) {
	for name, failure := range map[string]error{
		"不肯答": brain.ErrAnswerRefused, "写到了上限": fmt.Errorf("读到一半: %w", brain.ErrTruncated), "没照要求交回": fmt.Errorf("%w: 没调用", brain.ErrUnusableAnswer),
	} {
		d := newDesk(t, at(1, 10, 0))
		d.web.set(shop, "价格 100円")
		w := d.create("主人", pageInput("价格"))
		d.web.set(shop, "价格 90円")
		d.judge.judge = func(JudgeRequest) (Verdict, error) { return Verdict{}, failure }
		asked := d.judge.asked.Load()
		for range MaxFailures {
			before := d.service.Now()
			d.next(w)
			if p := d.get(w).Progress; p.Problem != ProblemUnanswered || p.Stopped == "" && p.NextCheck.Sub(before) < 23*time.Hour {
				t.Errorf("%s：%+v", name, p)
			}
		}
		if got := d.judge.asked.Load() - asked; got != MaxFailures || d.get(w).StateAt(d.service.Now()) != StateUnreadable {
			t.Errorf("%s：问了 %d 次，现在 %s", name, got, d.get(w).StateAt(d.service.Now()))
		}
		d.told("app 「价格」连着 3 次没看成，我先不看了：看了，但是没看出结果来。")
	}
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "价格 100円")
	w := d.create("主人", pageInput("价格"))
	d.web.set(shop, "价格 90円")
	d.judge.judge = func(JudgeRequest) (Verdict, error) { return Verdict{}, brain.ErrModelUnavailable }
	for range 2 * MaxFailures {
		d.next(w)
	}
	if got := d.get(w); !got.Active() || got.Progress.Problem != ProblemModel {
		t.Errorf("连不上模型：%+v", got.Progress)
	}
}

// 别的账号盯的网址、没看成的原因（里面有网址）不写进日志；主人自己的照写。
func TestOthersAddressesStayOutOfTheLog(t *testing.T) {
	var log bytes.Buffer
	d := newDesk(t, at(1, 10, 0))
	d.stop()
	d.start()
	d.service.logger = slog.New(slog.NewTextHandler(&log, nil))
	d.service.opts.Private = func(person string) bool { return person != "主人" }
	secret := func(name string) string { return "https://clinic.example.com/visit?patient=" + name }
	for _, person := range []string{"主人", "山田"} {
		address := secret(person)
		d.web.set(address, "价格 100円")
		w := d.create(person, Input{What: "价格", Target: Target{URL: address}, Language: "zh"})
		d.web.breakWithError(address, &webpage.ReadError{Problem: webpage.ProblemUnreachable, Err: errors.New("Get " + address + ": 连不上")})
		d.next(w)
		if _, err := d.service.Edit(t.Context(), person, w.ID, Patch{What: new("别的")}); err == nil {
			t.Error("看不了的不改")
		}
	}
	d.stop()
	if text := log.String(); strings.Contains(text, "山田") && strings.Contains(text, "patient=山田") || strings.Count(text, "patient=主人") != 2 {
		t.Errorf("日志：\n%s", text)
	}
}
