package watches

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/changes"
)

// 有终点的：等到了说一次就停；到期了的问他还盯不盯。

const doneNote = "等到了，我不再盯了，想接着盯就跟我说。"

// 等到了说一次就停，状态是等到了；重开以后接着盯，又来了照样说、照样停。没有终点的说完接着盯。
func TestOnceStopsWhenItHappens(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.wants("库存", inStock)
	d.web.set(shop, "库存 没有货")
	input := pageInput("有货了告诉我")
	input.Once = new(true)
	w := d.create("主人", input)
	if !w.Once || d.judge.endings.Load() != 0 {
		t.Errorf("说明了的照他的，不问模型：%v，问了 %d 次", w.Once, d.judge.endings.Load())
	}
	d.each(w, "库存", "没有货", "快有了") // 不是他要的那种变化：接着盯
	d.told()
	d.each(w, "库存", "有货")
	const told = "「有货了告诉我」变了：从「没有货」变成「有货」。" + doneNote
	d.told(told)
	reads := d.web.count()
	done := d.get(w)
	if done.StateAt(d.service.Now()) != StateDone || done.Active() || !done.Progress.NextCheck.IsZero() || done.Progress.StopUnsaid {
		t.Errorf("等到了：%+v", done.Progress)
	}
	d.goTo(d.service.Now().AddDate(0, 0, 3))
	if d.web.count() != reads {
		t.Error("等到了就不再看")
	}
	reopened, err := d.service.Edit(t.Context(), "主人", w.ID, Patch{Paused: new(false)})
	if err != nil || !reopened.Active() || !reopened.Once {
		t.Fatalf("重开：%+v %v", reopened, err)
	}
	d.settled()
	d.each(w, "库存", "没有货", "有货")
	d.told(told, told)
	if _, err := d.service.Edit(t.Context(), "主人", w.ID, Patch{Once: new(false)}); err != nil { // 改成一直盯：接着盯
		t.Fatal(err)
	}
	d.settled()
	d.each(w, "库存", "没有货", "有货")
	d.told(told, told, "「有货了告诉我」变了：从「没有货」变成「有货」。")
	if got := d.get(w); !got.Active() || got.Once {
		t.Errorf("一直盯的说完接着盯：%+v", got)
	}
	list, err := d.service.Changes(t.Context(), "主人", changes.Query{Limit: 10})
	if err != nil || len(list) == 0 || list[0].Action != changes.ActionUpdated {
		t.Fatalf("改动记录：%+v %v", list, err)
	}
	if _, err := d.service.UndoChange(t.Context(), "主人", list[0].ID); err != nil || !d.get(w).Once {
		t.Errorf("改了的撤得回来：%v", err)
	}
}

// 没说明的问模型（和当场看的那一次一起）；来信的不问，当没有终点；模型答不成的当没有终点，照样建。
func TestEndingIsJudgedWhenNotSaid(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "价格 100円")
	answer := true
	d.judge.ends = func(string) (bool, error) { return answer, nil }
	if w := d.create("主人", pageInput("降到一万")); !w.Once {
		t.Error("有终点的")
	}
	answer = false
	if w := d.create("主人", pageInput("这个价格")); w.Once {
		t.Error("没有终点的")
	}
	answer = true
	if w := d.create("主人", rainless(5, 6)); !w.Once || d.judge.endings.Load() != 3 {
		t.Errorf("天气的也问：%v，问了 %d 次", w.Once, d.judge.endings.Load())
	}
	if w := d.create("主人", mailInput()); w.Once || d.judge.endings.Load() != 3 {
		t.Errorf("来信的不问：%v，问了 %d 次", w.Once, d.judge.endings.Load())
	}
	d.judge.ends = func(string) (bool, error) { return true, errors.New("模型用不了") }
	if w := d.create("主人", pageInput("降到一万")); w.Once {
		t.Error("答不成的当没有终点")
	}
}

// 「哪天低于 0 度」：等到一天就停。「周末不下雨」每天都要符合的：符合了不停，又不符合了还说，看到那几天过完；过完时还符合的算等到了，不符合的是到期。
func TestOnceWeather(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	cold := d.create("主人", Input{What: "哪天低于 0 度", Language: "zh", Once: new(true), Target: Target{Weather: &WeatherTarget{From: "2026-12-01", To: "2026-12-31",
		Conditions: []Condition{{MetricLow, CompareBelow, 0}}}}})
	d.sky.set("2026-12-05", 5, -1.5, 0)
	d.next(cold)
	d.told("「哪天低于 0 度」符合了：12月5日最低温 -1.5 度。" + doneNote)
	if got := d.get(cold).StateAt(d.service.Now()); got != StateDone {
		t.Errorf("等到了：%s", got)
	}

	for _, stays := range []bool{true, false} {
		d := newDesk(t, at(1, 10, 0))
		d.sky.set("2026-12-05", 10, 5, 80)
		input := rainless(5, 6)
		input.Once = new(true)
		w := d.create("主人", input)
		d.sky.set("2026-12-05", 10, 5, 0)
		d.next(w)
		if texts := d.messenger.texts(); len(texts) != 1 || !d.get(w).Active() {
			t.Errorf("符合了接着看：%q", texts)
		}
		want := StateDone
		if !stays {
			want = StateExpired
			d.sky.set("2026-12-05", 10, 5, 90)
			d.next(w)
		}
		d.goTo(at(7, 12, 0))
		if got := d.get(w).StateAt(d.service.Now()); got != want {
			t.Errorf("过完了：%s，应是 %s", got, want)
		}
		if ask, err := d.service.AskToGoOn(t.Context(), "主人"); len(ask) != 0 || err != nil {
			t.Errorf("那几天过完了，没有东西可以接着盯，不问：%+v %v", ask, err)
		}
		if d.service.CanLetGo(d.get(w)) {
			t.Error("那几天过完了，也就没有「不盯了」可点")
		}
		if told := len(d.messenger.texts()); stays && told != 1 || !stays && told != 3 {
			t.Errorf("一共说了：%q", d.messenger.texts())
		}
	}
}

// 等到了、还没告诉他就重启：恰好说一次，照样是等到了。
func TestOnceAcrossRestart(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.wants("库存", inStock)
	d.web.set(shop, "库存 没有货")
	input := pageInput("有货了告诉我")
	input.Once = new(true)
	w := d.create("主人", input)
	d.messenger.stuck = true
	d.web.set(shop, "库存 有货")
	d.now.Store(d.get(w).Progress.NextCheck.Unix())
	d.service.Wake()
	for deadline := time.Now().Add(3 * time.Second); len(d.messenger.texts()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("一直没告诉")
		}
	}
	d.messenger.stuck = false
	d.restart()
	d.settled()
	d.told("「有货了告诉我」变了：从「没有货」变成「有货」。" + doneNote)
	if got := d.get(w); got.StateAt(d.service.Now()) != StateDone || got.Progress.Unsaid != 0 {
		t.Errorf("%+v", got.Progress)
	}
}

// 到期了的问他要不要接着盯：继续盯从今天起重新算天数；不盯了的不再问，那一件留着、照样能重开；七天没理就不问了。主人停的、读不到停的、删了的不问。
func TestExpiredAsksOnce(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "价格 100円")
	d.web.set("https://gone.example.com/", "价格 5円")
	short := func(what string) Input {
		input := pageInput(what)
		input.Days = 5
		return input
	}
	on, off, ignored, stopped, deleted := d.create("主人", short("接着盯的")), d.create("主人", short("不盯了的")), d.create("主人", short("没理的")), d.create("主人", short("他停的")), d.create("主人", short("他删的"))
	other := d.create("别人", short("别人的"))
	broken := short("读不到的")
	broken.Target.URL = "https://gone.example.com/"
	lost := d.create("主人", broken)
	d.web.breakWith("https://gone.example.com/", "gone")
	asks := func() (names []string) {
		t.Helper()
		list, err := d.service.AskToGoOn(t.Context(), "主人")
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range list {
			names = append(names, w.What)
		}
		all, err := d.service.List(t.Context(), "主人")
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range all { // 一件一件看的和问的是同样的几件
			if asked := slices.Contains(names, w.What); d.service.CanLetGo(w) != asked {
				t.Errorf("「%s」能不能点「不盯了」：%v，问不问：%v", w.What, !asked, asked)
			}
		}
		return names
	}
	edit := func(w Watch, patch Patch) Watch {
		t.Helper()
		out, err := d.service.Edit(t.Context(), "主人", w.ID, patch)
		if err != nil {
			t.Fatal(err)
		}
		d.settled()
		return out
	}
	for range MaxFailures {
		d.next(lost)
	}
	edit(on, Patch{LetGo: true}) // 还没到期：不起作用
	if got := asks(); len(got) != 0 {
		t.Errorf("还没到期：%q", got)
	}
	d.goTo(at(6, 10, 0))
	edit(stopped, Patch{Paused: new(true)})
	if _, err := d.service.Delete(t.Context(), "主人", deleted.ID); err != nil {
		t.Fatal(err)
	}
	if got := asks(); !slices.Equal(got, []string{"接着盯的", "不盯了的", "没理的"}) {
		t.Fatalf("到期了的：%q", got)
	}
	resumed := edit(on, Patch{Paused: new(false)})
	if !resumed.Active() || !resumed.Until.Equal(d.service.Now().AddDate(0, 0, DefaultDays)) {
		t.Errorf("继续盯：%s，盯到 %s", resumed.StateAt(d.service.Now()), resumed.Until)
	}
	if let := edit(off, Patch{LetGo: true}); let.StateAt(d.service.Now()) != StateExpired || !let.Until.Equal(off.Until) {
		t.Errorf("不盯了：%+v", let)
	}
	d.restart()
	if got := asks(); !slices.Equal(got, []string{"没理的"}) {
		t.Errorf("处理过的不再问：%q", got)
	}
	checks, err := d.service.Checks(t.Context(), "主人", off.ID, 0, false, 10)
	if err != nil || len(checks) == 0 {
		t.Errorf("看到过的都留着：%d %v", len(checks), err)
	}
	expired := d.get(ignored).Progress.StoppedAt
	d.goTo(expired.Add(ExpiredAsk - time.Minute))
	if got := asks(); len(got) != 1 {
		t.Errorf("七天以内：%q", got)
	}
	d.goTo(expired.Add(ExpiredAsk + time.Minute))
	if got := asks(); len(got) != 0 {
		t.Errorf("七天没理：%q", got)
	}
	if again := edit(off, Patch{Days: new(3)}); !again.Active() || again.Progress.LetGo {
		t.Errorf("照样能重开：%+v", again.Progress)
	}
	d.goTo(d.service.Now().AddDate(0, 0, 3))
	if got := asks(); !slices.Equal(got, []string{"不盯了的"}) {
		t.Errorf("又到期了再问：%q", got)
	}
	if list, err := d.service.AskToGoOn(t.Context(), "别人"); err != nil || len(list) != 0 && list[0].ID != other.ID {
		t.Errorf("别人的：%+v %v", list, err)
	}
}
