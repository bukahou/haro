package watches

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/webaddress"
)

// 隔一阵去看：一个循环，到点的一件件交出去看，看完按结果排下一次。重启接着原来的时刻；睡过头的只看一次，不补成一串。

// 调度的几个数（定值）。
const (
	maxAtOnce      = 3                // 一起看的最多几件：读一页、解开要占几十 MB，容器只有 512 MiB
	defaultSiteGap = 30 * time.Second // 同一个网站两次之间
	defaultRetry   = 30 * time.Second
	maxSleep       = time.Hour        // 最长睡这么久就醒来看一眼：系统时间被调过也不会一直睡过头
	passingRetry   = 30 * time.Minute // 不怪这一件的（模型、天气服务、这边的网络用不了）隔这么久再看
	topicRetry     = 3 * time.Hour    // 话题的：没搜成的也可能扣一次搜索次数
	jitterWithin   = 5 * time.Minute  // 每一件的时刻错开几分钟：不整点一起去
)

// Wake 让它马上重新看一遍（建了、改了）。不阻塞。
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run 到点去看、该告诉他的告诉他，直到 ctx 结束；返回时正在看的都停下了。
func (s *Service) Run(ctx context.Context) {
	defer s.looking.Wait()
	for {
		timer := time.NewTimer(s.tick(ctx))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// tick 做这会儿该做的，返回睡多久再看。
func (s *Service) tick(ctx context.Context) time.Duration {
	list, err := queryWatches(ctx, s.store.db, live+`(w.paused = 0 AND w.stopped = '' OR w.unsaid_check <> 0 OR w.stop_unsaid = 1) ORDER BY w.next_check_at, w.id`)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Warn("盯着的：没读出来，过一会儿再来", "err", err)
		}
		return s.opts.Retry
	}
	now, sleep := s.opts.Now(), maxSleep
	until := func(at time.Time) { sleep = min(sleep, max(at.Sub(now), 0)) }
	served := map[string]bool{}
	for _, w := range list {
		if _, known := served[w.Person]; !known {
			served[w.Person] = s.opts.Serves(ctx, w.Person)
		}
		if !served[w.Person] {
			continue
		}
		if w.Active() {
			switch {
			case !now.Before(w.Until):
				if err := s.expire(ctx, w); err != nil {
					s.logger.Warn("盯着的：没记下到期了，过一会儿再来", "id", w.ID, "err", err)
					sleep = min(sleep, s.opts.Retry)
				} else {
					s.Wake()
				}
			case w.Progress.NextCheck.After(now):
				until(earlier(w.Progress.NextCheck, w.Until))
			default:
				if wait := s.start(ctx, w, now); wait > 0 {
					sleep = min(sleep, wait)
				}
			}
		}
		if at, pending := s.tellAt(w); pending {
			if at.After(now) {
				until(at)
			} else {
				s.tell(w)
			}
		}
	}
	return sleep
}

// start 交出去看一次；这会儿轮不上的返回还要等多久（正在看的、名额满了的等看完了叫醒，返回 0）。
func (s *Service) start(ctx context.Context, w Watch, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[w.ID] || len(s.busy) >= maxAtOnce || ctx.Err() != nil {
		return 0
	}
	if site := webaddress.Site(w.Target.URL); site != "" {
		if next := s.siteNext[site]; next.After(now) {
			return next.Sub(now)
		}
		for old, next := range s.siteNext {
			if !next.After(now) {
				delete(s.siteNext, old)
			}
		}
		s.siteNext[site] = now.Add(s.opts.SiteGap)
	}
	s.busy[w.ID] = true
	s.looking.Go(func() {
		seen, err := s.look(ctx, w)
		if ctx.Err() == nil { // 正在关：这一次不算，重启以后再看
			s.keep(ctx, w, seen, err)
		}
		s.mu.Lock()
		delete(s.busy, w.ID)
		s.mu.Unlock()
		s.Wake()
	})
	return 0
}

// keep 存下看到的。看的这会儿主人停了、删了、换了要盯的，这一次不算。
func (s *Service) keep(ctx context.Context, w Watch, seen reading, failure error) {
	err := s.within(ctx, func(tx *sql.Tx) error {
		stored, err := watchByID(ctx, tx, w.ID)
		if errors.Is(err, ErrNotFound) || err == nil && (!stored.Active() || stored.differs(w)) {
			return nil
		}
		if err != nil {
			return err
		}
		return s.settle(ctx, tx, &stored, seen, failure)
	})
	if err != nil && ctx.Err() == nil {
		s.logger.Error("盯着的：看到的没存下来", "id", w.ID, "err", err)
		select { // 占着名额等一会儿：库写不进时，不接着一遍遍去看同一页
		case <-time.After(s.opts.Retry):
		case <-ctx.Done():
		}
	}
}

func (s *Service) within(ctx context.Context, run func(tx *sql.Tx) error) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// settle 把看了一次的结果记进 w（看到哪了、下一次什么时候），存下来。
func (s *Service) settle(ctx context.Context, tx *sql.Tx, w *Watch, seen reading, failure error) error {
	now := s.moment()
	p := &w.Progress
	if failure != nil {
		return s.settleFailure(ctx, tx, w, s.problemOf(failure), failure, now)
	}
	check := Check{At: now, Value: seen.value, Previous: seen.previous, Change: seen.change, Wanted: seen.wanted, Note: seen.note, Evidence: seen.evidence, URL: seen.url}
	p.Failures, p.Problem, p.HeldUntil, p.Memo = 0, "", time.Time{}, seen.memo
	if seen.value != "" {
		p.Value, p.ValueAt = seen.value, now
	}
	if seen.value != "" || w.Kind.arrivals() { // 天气还没进预报范围的，没有东西可记；话题、邮箱的看过没有新的也记
		for _, other := range seen.earlier { // 同一次一起来的另外几条
			if _, err := insertCheck(ctx, tx, w.ID, Check{At: now, Value: other.value, Previous: other.previous, Change: other.change, Wanted: other.wanted, Note: other.note,
				Evidence: other.evidence, URL: other.url}, false); err != nil {
				return err
			}
		}
		id, err := insertCheck(ctx, tx, w.ID, check, seen.first)
		if err != nil {
			return err
		}
		check.ID = id
	}
	switch {
	case seen.first:
		p.Baseline = seen.value
	case seen.change != ChangeNone:
		p.Changed = &check
		if seen.wanted {
			p.Unsaid = check.ID
		}
	}
	p.NextCheck = s.nextCheck(*w, now)
	if !seen.first {
		s.logger.Info("看过了", "id", w.ID, "kind", w.Kind, "change", seen.change, "wanted", seen.wanted, "next", p.NextCheck)
	}
	return saveProgress(ctx, tx, w.ID, *p)
}

// settleFailure 记下没看成：不怪这一件的过一会儿再看；今天用完了的等到明天；要主人去弄的马上停；连着 MaxFailures 次读不到就停。
func (s *Service) settleFailure(ctx context.Context, tx *sql.Tx, w *Watch, problem Problem, failure error, now time.Time) error {
	p := &w.Progress
	p.Problem = problem
	switch {
	case problem.tomorrow():
		local := now.In(s.opts.Location)
		p.HeldUntil = time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, s.opts.Location).UTC()
		p.NextCheck = s.slotFrom(*w, p.HeldUntil)
	case problem.passing():
		p.NextCheck = now.Add(passingRetry)
		if w.Kind == KindTopic {
			p.NextCheck = now.Add(topicRetry)
		}
	case problem.needsOwner():
		p.Stopped, p.StoppedAt, p.StopUnsaid, p.NextCheck = StoppedBlocked, now, true, time.Time{}
	default:
		p.Failures++
		p.NextCheck = s.nextCheck(*w, now)
		if p.Failures >= MaxFailures {
			p.Stopped, p.StoppedAt, p.StopUnsaid, p.NextCheck = StoppedUnreadable, now, true, time.Time{}
		}
	}
	if problem.tomorrow() || !problem.passing() {
		if _, err := insertCheck(ctx, tx, w.ID, Check{At: now, URL: w.Target.URL, Problem: problem}, false); err != nil {
			return err
		}
	}
	s.logger.Warn("盯着的：没看成", "id", w.ID, "kind", w.Kind, "problem", problem, "failures", p.Failures, "stopped", p.Stopped, "next", p.NextCheck, "err", brain.LogError(ctx, failure))
	return saveProgress(ctx, tx, w.ID, *p)
}

// expire 记下盯到期了。
func (s *Service) expire(ctx context.Context, w Watch) error {
	err := s.within(ctx, func(tx *sql.Tx) error {
		stored, err := watchByID(ctx, tx, w.ID)
		if errors.Is(err, ErrNotFound) || err == nil && (!stored.Active() || stored.Until.After(s.opts.Now())) {
			return nil
		}
		if err != nil {
			return err
		}
		p := stored.Progress
		p.Stopped, p.StoppedAt, p.StopUnsaid, p.NextCheck = StoppedExpired, s.moment(), true, time.Time{}
		return saveProgress(ctx, tx, w.ID, p)
	})
	if err == nil {
		s.logger.Info("盯到期了", "id", w.ID)
	}
	return err
}

// nextCheck 是 now 看过以后，下一次什么时候：从建的时候数起每隔 Every 一次（睡过头的那几次不补）；离现在太近的往后一次。
func (s *Service) nextCheck(w Watch, now time.Time) time.Time {
	return s.slotFrom(w, now.Add(w.Every/4))
}

// slotFrom 是 from 以后（含）的第一次。每一件错开几分钟。一天一次的不排在每天的安静时段里：夜里看到了变化也不出声，不如早上看。
// 天气还没进预报范围的，等到那一天。
func (s *Service) slotFrom(w Watch, from time.Time) time.Time {
	offset := time.Duration(w.ID*97%int64(jitterWithin/time.Second)) * time.Second
	if w.Target.Weather != nil {
		if opens := w.Target.Weather.forecastFrom(s.opts.Location); opens.After(from) {
			from = opens
		}
	}
	awake := func(at time.Time) time.Time {
		if quiet, ends := s.opts.Quiet.Of(w.Person).Daily().At(at); quiet && w.Every >= MaxEvery {
			return ends.Add(offset)
		}
		return at
	}
	slot := awake(w.CreatedAt.Add(offset))
	if slot.Before(from) {
		behind := from.Sub(slot)
		slot = slot.Add((behind + w.Every - 1) / w.Every * w.Every)
	}
	return awake(slot).UTC().Truncate(time.Second)
}

// RunCleanup 现在清一次、之后每天清一次（清哪些见 cleanup），直到 ctx 结束。
func (s *Service) RunCleanup(ctx context.Context) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		gone, err := s.store.cleanup(ctx, s.opts.Now())
		switch {
		case err != nil && ctx.Err() == nil:
			s.logger.Warn("清盯着的旧记录出错：明天再清", "err", err)
		case !gone.empty():
			s.logger.Info("清掉盯着的旧记录", "checks", gone.checks, "watches", gone.ids())
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
