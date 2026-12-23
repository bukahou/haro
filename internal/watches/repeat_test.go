package watches

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 说过一次以后又来的：到货、卖完、又到货；降价、涨回去、又降；攒着没说的时候又变了。

// wants 让 judge 只把 wanted 认得的值当成主人要的。
func (d *desk) wants(prefix string, wanted func(value string) bool) {
	find := func(lines []numbered) (int, string) {
		for _, line := range lines {
			if value, ok := strings.CutPrefix(line.Text, prefix+" "); ok {
				return line.Number, value
			}
		}
		return 0, ""
	}
	d.judge.locate = func(request LocateRequest) (Location, error) {
		number, value := find(request.Lines)
		return Location{Found: number != 0, Lines: []int{number}, Value: value}, nil
	}
	d.judge.judge = func(request JudgeRequest) (Verdict, error) {
		number, value := find(request.Lines)
		if number == 0 {
			return Verdict{Outcome: OutcomeMissing}, nil
		}
		outcome := OutcomeOther
		if wanted(value) {
			outcome = OutcomeChanged
		}
		return Verdict{Outcome: outcome, Line: number, Value: value}, nil
	}
}

func inStock(value string) bool { return value == "有货" }

func below10000(value string) bool { return len(value) <= len("9,999円") }

// each 一次次变成 states 里的样子，每次都到下一次看的时候。
func (d *desk) each(w Watch, prefix string, states ...string) {
	d.t.Helper()
	for _, state := range states {
		d.web.set(shop, prefix+" "+state)
		d.next(w)
	}
}

// 「到货了告诉我」：到货说一次，卖完了再到货还要说；「马上告诉我」的、建的时候就有货的都一样。没有变过的不重复说。
func TestRestocksAreToldAgain(t *testing.T) {
	const told = "「到货了告诉我」变了：从「没有货」变成「有货」。"
	for _, now := range []bool{false, true} {
		d := newDesk(t, at(1, 10, 0))
		d.wants("库存", inStock)
		d.web.set(shop, "库存 没有货")
		input, want := pageInput("到货了告诉我"), told
		if input.TellNow = now; now {
			want = "speak " + told
		}
		w := d.create("主人", input)
		d.each(w, "库存", "有货", "有货", "没有货", "没有货")
		d.told(want)
		d.each(w, "库存", "有货", "有货")
		d.told(want, want)
		d.restart()
		d.each(w, "库存", "没有货", "有货")
		d.told(want, want, want)
	}
	d := newDesk(t, at(1, 10, 0))
	d.wants("库存", inStock)
	d.web.set(shop, "库存 有货")
	w := d.create("主人", pageInput("到货了告诉我"))
	d.each(w, "库存", "有货", "没有货")
	d.told()
	d.each(w, "库存", "有货")
	d.told(told)
}

// 「低于一万告诉我」：回到一万以上再降下来也说，降到同一个价也算；一直在一万以下、价没变的不说。
func TestSamePriceAgain(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.wants("价格", below10000)
	d.web.set(shop, "价格 12,800円")
	w := d.create("主人", pageInput("低于一万告诉我"))
	d.each(w, "价格", "9,800円", "9,800円", "12,500円", "9,800円", "9,800円")
	d.told("「低于一万告诉我」变了：从「12,800円」变成「9,800円」。", "「低于一万告诉我」变了：从「12,500円」变成「9,800円」。")
}

// 同一天里到货、卖完、又到货：第二天合成一条说；说之前又卖完了的（和上次说起的一样）不说。
func TestRestocksWithinADay(t *testing.T) {
	d := newDesk(t, at(1, 8, 0))
	d.wants("库存", inStock)
	d.web.set(shop, "库存 没有货")
	hourly := pageInput("到货了告诉我")
	hourly.Every = time.Hour
	d.create("主人", hourly)
	state := func(when time.Time, state string) {
		t.Helper()
		d.web.set(shop, "库存 "+state)
		d.goTo(when)
	}
	const told = "「到货了告诉我」变了：从「没有货」变成「有货」。"
	state(at(1, 10, 0), "有货")
	state(at(1, 12, 0), "没有货")
	state(at(1, 14, 0), "有货")
	d.told(told)
	state(at(2, 8, 0), "有货")
	d.told(told, told)
	state(at(2, 10, 0), "没有货")
	state(at(2, 12, 0), "有货")
	state(at(2, 14, 0), "没有货")
	state(at(3, 8, 0), "没有货")
	d.told(told, told)
	state(at(3, 10, 0), "有货")
	d.told(told, told, told)
}

// 攒着没说的时候又变成他不要的样子了：两样都说，不说成「从 9,800 变成 13,000」。
func TestPassedBeforeTold(t *testing.T) {
	d := newDesk(t, at(1, 8, 0))
	d.wants("价格", below10000)
	d.web.set(shop, "价格 12,800円")
	hourly := pageInput("低于一万告诉我")
	hourly.Every = time.Hour
	w := d.create("主人", hourly)
	for i, yen := range []string{"9,800円", "9,500円", "13,000円"} {
		d.web.set(shop, "价格 "+yen)
		d.goTo(at(1, 10+2*i, 0))
	}
	first := "「低于一万告诉我」变了：从「12,800円」变成「9,800円」。"
	d.told(first)
	d.goTo(at(2, 8, 0))
	passed := "「低于一万告诉我」变成过「9,500円」，现在是「13,000円」。"
	d.told(first, passed)
	d.each(w, "价格", "9,500円")
	d.goTo(at(3, 8, 0))
	d.told(first, passed, "「低于一万告诉我」变了：从「13,000円」变成「9,500円」。")
}

// 「有哪天不下雨」：说了才算说过 —— 攒着没说的那天，说之前变坏、之后又变好，还要说；说过的那天不再说一遍。
func TestWeatherDaysHeldBack(t *testing.T) {
	d := newDesk(t, at(1, 8, 0))
	weekend := func(saturday, sunday float64) {
		d.sky.set("2026-12-05", 10, 5, saturday)
		d.sky.set("2026-12-06", 10, 5, sunday)
	}
	weekend(90, 90)
	input := rainless(5, 6)
	input.Target.Weather.All = false
	input.Every = 6 * time.Hour
	d.create("主人", input)
	weekend(0, 90)
	d.goTo(at(1, 15, 0))
	saturday := "「周末不下雨」符合了：12月5日降水概率 0%。"
	d.told(saturday)
	weekend(0, 0) // 星期日也好了：今天说过了，明天再说
	d.goTo(at(1, 21, 0))
	weekend(0, 90) // 说之前又变坏
	d.goTo(at(2, 3, 0))
	d.goTo(at(2, 9, 0))
	d.told(saturday)
	weekend(0, 0)
	d.goTo(at(2, 21, 0))
	d.goTo(at(3, 9, 0))
	both := "「周末不下雨」符合了：12月5日降水概率 0%；12月6日降水概率 0%。"
	d.told(saturday, both)
	weekend(90, 0)
	d.goTo(at(3, 21, 0))
	weekend(0, 0)
	d.goTo(at(4, 9, 0))
	d.told(saturday, both)
}

// 停掉几件、再盯满，停的那几件撤销不回来，说得出原因；腾出地方以后撤得了。
func TestUndoKeepsTheLimit(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "价格 100円")
	stop := func(w Watch) {
		if _, err := d.service.Edit(t.Context(), "主人", w.ID, Patch{Paused: new(true)}); err != nil {
			t.Fatal(err)
		}
	}
	first := d.create("主人", pageInput("第一件"))
	stop(first)
	deleted := d.create("主人", pageInput("第二件"))
	if _, err := d.service.Delete(t.Context(), "主人", deleted.ID); err != nil {
		t.Fatal(err)
	}
	var last Watch
	for i := range MaxPerPerson {
		last = d.create("主人", pageInput(fmt.Sprint("价格", i)))
	}
	list, err := d.service.Changes(t.Context(), "主人", changes.Query{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	for _, change := range list {
		if change.Action == changes.ActionCreated {
			continue
		}
		if _, err := d.service.UndoChange(t.Context(), "主人", change.ID); !errors.Is(err, changes.ErrFull) || change.Status.CanUndo || !errors.Is(change.Status.Reason, changes.ErrFull) {
			t.Errorf("满了还撤销 %s：%v %+v", change.Action, err, change.Status)
		}
		refused++
	}
	if active, err := activeWatches(t.Context(), d.store.db, "主人"); active != MaxPerPerson || refused != 2 || err != nil {
		t.Errorf("在盯 %d 件，试了 %d 次，%v", active, refused, err)
	}
	stop(last)
	list, _ = d.service.Changes(t.Context(), "主人", changes.Query{Limit: 100})
	for _, change := range list {
		if change.Action == changes.ActionDeleted {
			if _, err := d.service.UndoChange(t.Context(), "主人", change.ID); err != nil {
				t.Errorf("有地方了：%v", err)
			}
		}
	}
}
