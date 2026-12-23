package watches

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/webpage"
)

// 有一页一去看服务端就停（把内存撑爆那种）：起来以后不马上又去看它，单独看，连着几次都这样就不看了；别的几件照常。

// killer 是看到某个网址就再也不回来的网站：等着被「弄停」。
type killer struct {
	*web
	mu     sync.Mutex
	deadly string
	hit    chan struct{} // 看到它了
	over   chan struct{} // 测试完了
	both   bool          // 看着它的时候还有别的在看
	inside map[string]bool
}

func (k *killer) Read(ctx context.Context, address string) (webpage.Page, error) {
	k.mu.Lock()
	k.inside[address] = true
	k.both = k.both || k.inside[k.deadly] && len(k.inside) > 1
	k.mu.Unlock()
	if address == k.deadly {
		k.hit <- struct{}{}
		<-k.over // 服务端没了：这一次没有下文
		return webpage.Page{}, context.Canceled
	}
	page, err := k.web.Read(ctx, address)
	k.mu.Lock()
	delete(k.inside, address)
	k.mu.Unlock()
	return page, err
}

// crash 是没有好好关就没了：换一个新的服务端打开同一个库文件的副本（原来的还卡在那里，不能再写）。
func (d *desk) crash(reader Reader) {
	d.t.Helper()
	copied := filepath.Join(d.t.TempDir(), "notes.db")
	if _, err := d.store.db.Exec(`VACUUM INTO ?`, copied); err != nil {
		d.t.Fatal(err)
	}
	d.cancel()
	d.path = copied
	d.start()
	d.service.pages.reader = reader
}

func TestAPageThatKillsTheServer(t *testing.T) {
	const deadly = "https://deadly.example.com/"
	d := newDesk(t, at(1, 10, 0))
	other := []string{"https://one.example.com/", "https://two.example.com/"}
	for _, address := range append(other, deadly) {
		d.web.set(address, "价格 100円")
	}
	input := func(address string) Input {
		return Input{What: "价格", Target: Target{URL: address}, Language: "zh", Every: time.Hour}
	}
	bad, good := d.create("主人", input(deadly)), []Watch{d.create("主人", input(other[0])), d.create("主人", input(other[1]))}
	trap := &killer{web: d.web, deadly: deadly, hit: make(chan struct{}, 1), over: make(chan struct{}), inside: map[string]bool{}}
	defer close(trap.over)
	for i := range MaxFailures {
		d.crash(trap)
		p := d.get(bad).Progress
		if p.Unfinished != i || i > 0 && p.NextCheck.Before(d.service.Now()) {
			t.Fatalf("第 %d 次起来：%+v", i+1, p)
		}
		trap.mu.Lock()
		trap.both, trap.inside = false, map[string]bool{}
		trap.mu.Unlock()
		d.now.Store(max(p.NextCheck.Unix(), d.now.Load()+int64(2*time.Hour/time.Second)))
		for _, address := range other {
			d.web.set(address, "价格 "+strings.Repeat("9", i+1)+"円")
		}
		d.service.Wake()
		<-trap.hit
		time.Sleep(20 * time.Millisecond) // 看着它的这会儿，别的不该跟着去看
		trap.mu.Lock()
		if i > 0 && trap.both {
			t.Error("上次没看完的要单独看")
		}
		trap.mu.Unlock()
	}
	d.crash(trap)
	d.now.Add(int64(2 * time.Hour / time.Second))
	d.service.Wake()
	d.settled()
	stopped := d.get(bad)
	if stopped.StateAt(d.service.Now()) != StateUnreadable || stopped.Progress.Problem != ProblemUnfinished {
		t.Errorf("连着几次都没看完：%+v", stopped.Progress)
	}
	if notice := "app 「价格」连着 3 次没看成，我先不看了：每次看到一半就出错。"; !slices.Contains(d.messenger.texts(), notice) {
		t.Errorf("告诉他：%q", d.messenger.texts())
	}
	for _, w := range good {
		if got := d.get(w); got.StateAt(d.service.Now()) != StateWatching || got.Progress.Unfinished != 0 || got.Progress.Value != "999円" {
			t.Errorf("别的照常：%+v", got.Progress)
		}
	}
	if _, err := d.service.Edit(t.Context(), "主人", bad.ID, Patch{Paused: new(false)}); err != nil {
		t.Fatal(err)
	}
	<-trap.hit // 他要重开就再看
}

// 好好关掉的（发新版）：正在看的那一次当没去过，起来马上接着看；看的那会儿主人停了的，重开以后照常。
func TestShutdownIsNotACrash(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "价格 100円")
	w := d.create("主人", pageInput("价格"))
	looking := func() (release func()) {
		hold, reads := make(chan struct{}), d.web.count()
		d.web.mu.Lock()
		d.web.hold = hold
		d.web.mu.Unlock()
		d.now.Store(d.get(w).Progress.NextCheck.Unix())
		d.service.Wake()
		for d.web.count() == reads {
			time.Sleep(time.Millisecond)
		}
		return func() {
			d.web.mu.Lock()
			d.web.hold = nil
			d.web.mu.Unlock()
			close(hold)
		}
	}
	before := d.get(w).Progress.NextCheck
	release := looking()
	if p := d.get(w).Progress; p.Unfinished != 1 || !p.NextCheck.After(d.service.Now()) {
		t.Errorf("去看之前先记下：%+v", p)
	}
	d.stop()
	release()
	reads := d.web.count()
	d.start()
	d.settled()
	if p := d.get(w).Progress; p.Unfinished != 0 || p.Problem != "" || !p.NextCheck.After(before) || d.web.count() != reads+1 {
		t.Errorf("起来接着看：%+v，看了 %d 次", p, d.web.count()-reads)
	}

	release = looking()
	if _, err := d.service.Edit(t.Context(), "主人", w.ID, Patch{Paused: new(true)}); err != nil {
		t.Fatal(err)
	}
	release()
	d.settled()
	if p := d.get(w).Progress; p.Unfinished != 0 || !p.NextCheck.IsZero() {
		t.Errorf("看的那会儿停了：%+v", p)
	}
}

// 要去看这一笔都记不下的（盘满了），不去看：看了也存不下。
func TestNotRecordedNotLooked(t *testing.T) {
	d := newDesk(t, at(1, 10, 0))
	d.web.set(shop, "价格 100円")
	w := d.create("主人", pageInput("价格"))
	if _, err := d.store.db.Exec(`CREATE TRIGGER broken BEFORE UPDATE ON watches BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	d.web.set(shop, "价格 90円")
	reads, asked := d.web.count(), d.judge.asked.Load()
	d.now.Store(d.get(w).Progress.NextCheck.Unix())
	d.service.Wake()
	time.Sleep(100 * time.Millisecond)
	if d.web.count() != reads || d.judge.asked.Load() != asked {
		t.Errorf("看了 %d 次，问了模型 %d 次", d.web.count()-reads, d.judge.asked.Load()-asked)
	}
	if _, err := d.store.db.Exec(`DROP TRIGGER broken`); err != nil {
		t.Fatal(err)
	}
	d.settled()
	d.told("「价格」变了：从「100円」变成「90円」。")
	if _, err := d.store.checks(t.Context(), w.ID, 0, false, 10); errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}
