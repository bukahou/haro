// Package ledgercare 是记账替主人操心的那几件事：到日子记固定支出，花多了、每月总额用到八成和用完、上月小结、小票快到期、看着像固定支出的规律，各说一次。
//
// 账目、怎么算都在 internal/expenses，这里只管什么时候看、说什么、说过没有。每天看一次，在他早上那份简报的钟点；默认只放 App（internal/outreach 的 ledger 一类）。
// 全由代码算、用固定的话拼，不问模型。
//
// 恰好说一次：要说的话和「说过了」在同一个事务里存下，再交给「找主人」的那一处；中间断了，起来接着交，编号一样，主对话里不会多一条。
package ledgercare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// Books 是账目（expenses.Service 实现）。
type Books interface {
	RecordDue(ctx context.Context, serves func(person string) bool) (int, error)
	FindHabits(ctx context.Context, person string) ([]expenses.Habit, error)
	Habits(ctx context.Context, person string) ([]expenses.Habit, error)
	CompareMonth(ctx context.Context, person, currency string, converter money.Converter, through time.Time) (*expenses.Comparison, error)
	BudgetOf(ctx context.Context, person string, month time.Time, converter money.Converter) (*expenses.Budget, error)
	Summarize(ctx context.Context, person string, month time.Time, currency string, converter money.Converter) (expenses.Summary, error)
	OpenReceipts(ctx context.Context, person string) ([]expenses.Receipt, error)
	AskingFixed(ctx context.Context, person string) ([]expenses.FixedCost, error)
	Unrecorded(ctx context.Context, person string, month time.Time) ([]expenses.Unrecorded, error)
	NoteMentioned(ctx context.Context, ids []string, day time.Time) error
	Categories(ctx context.Context, person string) ([]expenses.Category, error)
}

// Reach 是告诉他的那一处（outreach.Service 实现）。
type Reach interface {
	Tell(announcement brain.Announcement, asked outreach.Route, until time.Time)
	Posted(person, id string) bool
}

// Options 是组装时交进来的部件。
type Options struct {
	Store      *Store
	Books      Books
	Reach      Reach
	Owners     func(ctx context.Context) ([]string, error) // 要看的人：每个用着的账号的本人
	Serves     func(person string) bool                    // 这个人现在还给不给记；nil = 都记
	CurrencyOf func(ctx context.Context, person string) string
	Rates      money.Converter
	Clock      func(person string) time.Duration // 每天几点看（从 0 点起）：他早上那份简报的钟点
	Phrases    brain.Phrases
	Location   *time.Location // 家里的时区
	Now        func() time.Time
	Retry      time.Duration // 没做成的隔多久再来；零值 = defaultRetry
	Logger     *slog.Logger
}

const (
	defaultRetry = time.Minute
	maxSleep     = time.Hour // 最长睡这么久就醒来看一眼：新的账号、系统时间被调过也不会一直睡过头
	// statementLastDay：上月小结当月几号以前补。来历：App 第 8 批的方案
	statementLastDay = 7
	// receiptNotice：小票到期前多久提醒。来历同上
	receiptNotice = 3 * 24 * time.Hour
	// budgetNear：用到几成先说一声。来历同上
	budgetNear = 0.8
	// statementTop：小结里列花得最多的几类
	statementTop = 3
)

// Service 见包的说明。
type Service struct {
	opts   Options
	logger *slog.Logger
	wake   chan struct{}

	mu      sync.Mutex
	looked  map[string]string // 每个人哪天看过了：重启以后会再看一遍，说过的不再说
	handing map[string]bool   // 交给「找主人」、还没有结果的
	cleaned string            // 哪天清过
	cuts    brain.BriefingCuts[string]
}

// NewService 建好；Run 之后才开始看。
func NewService(opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Retry == 0 {
		opts.Retry = defaultRetry
	}
	if opts.Location == nil {
		opts.Location = time.Local
	}
	if opts.Serves == nil {
		opts.Serves = func(string) bool { return true }
	}
	return &Service{opts: opts, logger: opts.Logger.With("component", "ledgercare"), wake: make(chan struct{}, 1), looked: map[string]string{}, handing: map[string]bool{}}
}

// Words 把比的结果、用了多少写成字。
func (s *Service) Words() Words { return Words{s.opts.Phrases} }

// Wake 让它马上重新看一遍（加了、改了固定支出）。不阻塞。
func (s *Service) Wake() {
	if s == nil { // 没开（没有账号库）
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run 到日子记账、每天看一次，直到 ctx 结束。
func (s *Service) Run(ctx context.Context) {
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

// clockOn 是 day 那天的几点（按钟点算，换夏令时的那天也是）。
func clockOn(day time.Time, since time.Duration) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), int(since/time.Hour), int(since%time.Hour/time.Minute), 0, 0, day.Location())
}

// tick 做这会儿该做的，返回睡多久再看。
func (s *Service) tick(ctx context.Context) time.Duration {
	now := s.opts.Now().In(s.opts.Location)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.opts.Location)
	sleep := min(maxSleep, today.AddDate(0, 0, 1).Sub(now)) // 过了零点就有新到日子的
	retry := func(what string, err error) {
		if ctx.Err() == nil {
			s.logger.Error(what, "err", err)
		}
		sleep = min(sleep, s.opts.Retry)
	}
	if recorded, err := s.opts.Books.RecordDue(ctx, s.opts.Serves); err != nil {
		retry("到日子的固定支出没记全（过一会儿再记）", err)
	} else if recorded > 0 {
		s.logger.Info("固定支出到日子，记上了", "expenses", recorded)
	}
	owners, err := s.opts.Owners(ctx)
	if err != nil {
		retry("记账提醒：没读到有哪些账号", err)
	}
	for _, person := range owners {
		due := clockOn(today, s.opts.Clock(person))
		if now.Before(due) {
			sleep = min(sleep, due.Sub(now))
			continue
		}
		if day := today.Format(time.DateOnly); s.looked[person] != day {
			if err := s.look(ctx, person, today); err != nil {
				retry("记账提醒：没看完（过一会儿再看）", fmt.Errorf("%s: %w", person, err))
				continue
			}
			s.looked[person] = day
		}
	}
	if day := today.Format(time.DateOnly); s.cleaned != day {
		if err := s.opts.Store.cleanup(ctx, now); err != nil {
			retry("清记账提醒的旧记录出错", err)
		} else {
			s.cleaned = day
		}
	}
	if err := s.hand(ctx); err != nil {
		retry("记账提醒：没读到要说的", err)
	}
	return max(sleep, 0)
}

// look 是每天看的那一次：要说的存下来。一样出错不耽误别的。
func (s *Service) look(ctx context.Context, person string, today time.Time) error {
	language := "" // 照默认的语言
	return errors.Join(s.statement(ctx, person, language, today), s.overspending(ctx, person, language, today), s.budget(ctx, person, language, today),
		s.expiringReceipts(ctx, person, language), s.habits(ctx, person, language))
}

// say 存下要说的一条，说的是 marks 这几件。
func (s *Service) say(ctx context.Context, person, what, text string, fromOutside bool, screen, target string, marks ...string) error {
	sum := sha256.Sum256([]byte(strings.Join(marks, "\n")))
	m := message{person: person, id: "ledger-" + what + "-" + hex.EncodeToString(sum[:8]), text: text, fromOutside: fromOutside, screen: screen, target: target}
	s.logger.Info("记账提醒", "person", person, "what", what, "about", len(marks))
	return s.opts.Store.put(ctx, m, marks, s.opts.Now())
}

// told 判断 mark 说过没有。
func (s *Service) told(ctx context.Context, person, mark string) (bool, error) {
	at, err := s.opts.Store.toldAt(ctx, person, mark)
	return !at.IsZero(), err
}

func statementMark(month time.Time) string { return "statement:" + month.Format(expenses.MonthLayout) }

// statement 是上月小结：每月 1 号出，停机错过的 statementLastDay 号以前补；上个月一笔没有的不出。
func (s *Service) statement(ctx context.Context, person, language string, today time.Time) error {
	month, due, err := s.StatementOn(ctx, person, today)
	if err != nil || !due {
		return err
	}
	if told, err := s.told(ctx, person, statementMark(month)); told || err != nil {
		return err
	}
	summary, err := s.opts.Books.Summarize(ctx, person, month, s.opts.CurrencyOf(ctx, person), s.opts.Rates)
	if err != nil {
		return err
	}
	name, err := s.categoryNames(ctx, person, language)
	if err != nil {
		return err
	}
	unrecorded, err := s.opts.Books.Unrecorded(ctx, person, month)
	if err != nil {
		return err
	}
	text, err := s.Words().Statement(language, summary, unrecorded, s.opts.CurrencyOf(ctx, person), s.opts.Rates, name, s.opts.Location)
	if err != nil {
		return err
	}
	return s.say(ctx, person, "statement", text, false, outreach.ScreenExpenseSummary, month.Format(expenses.MonthLayout), statementMark(month))
}

// StatementOn 判断 day（家里的日子）这天出不出上月小结，是哪个月的：已经出了的，看是不是这天出的。早上的简报也用它。
func (s *Service) StatementOn(ctx context.Context, person string, day time.Time) (month time.Time, due bool, err error) {
	month = time.Date(day.Year(), day.Month()-1, 1, 0, 0, 0, 0, s.opts.Location)
	if day.Day() > statementLastDay {
		return month, false, nil
	}
	at, err := s.opts.Store.toldAt(ctx, person, statementMark(month))
	if err != nil {
		return month, false, err
	}
	if !at.IsZero() {
		return month, at.In(s.opts.Location).Format(time.DateOnly) == day.Format(time.DateOnly), nil
	}
	summary, err := s.opts.Books.Summarize(ctx, person, month, s.opts.CurrencyOf(ctx, person), s.opts.Rates)
	return month, err == nil && summary.Count > 0, err
}

// overspending 看到昨天为止花多了没有：总数和每个分类，一个月各说一次，同一天的并成一条。1 号不看：有上月小结。
func (s *Service) overspending(ctx context.Context, person, language string, today time.Time) error {
	if today.Day() == 1 {
		return nil
	}
	yesterday := time.Date(today.Year(), today.Month(), today.Day()-1, 0, 0, 0, 0, time.UTC)
	found, err := s.opts.Books.CompareMonth(ctx, person, s.opts.CurrencyOf(ctx, person), s.opts.Rates, yesterday)
	if err != nil || found == nil {
		return err
	}
	month := today.Format(expenses.MonthLayout)
	var over []expenses.Compared
	var marks []string
	collect := func(row expenses.Compared, mark string) error {
		if !row.Lasting {
			return nil
		}
		told, err := s.told(ctx, person, mark)
		if err == nil && !told {
			over, marks = append(over, row), append(marks, mark)
		}
		return err
	}
	errTotal := collect(found.Total, "over:"+month+":")
	overall := len(over) > 0
	for _, row := range found.Categories {
		mark := "over:" + month + ":" + row.Category
		if row.Category == "" {
			mark += "none"
		}
		if err := collect(row, mark); err != nil {
			return err
		}
	}
	if errTotal != nil || len(over) == 0 {
		return errTotal
	}
	name, err := s.categoryNames(ctx, person, language)
	if err != nil {
		return err
	}
	var lines []string
	for i, row := range over {
		if overall && i == 0 {
			lines = append(lines, s.Words().OverTotal(language, *found, row, s.opts.Location))
		} else {
			lines = append(lines, s.Words().OverCategory(language, *found, row, name(row.Category), s.opts.Location))
		}
	}
	target := month
	if len(over) == 1 && !overall && over[0].Category != "" {
		target += "/" + over[0].Category
	}
	return s.say(ctx, person, "over", strings.Join(append(lines, s.Words().missing(language, found.Missing)...), "\n"), false, outreach.ScreenExpenseSummary, target, marks...)
}

// budget 看每月总额：用到八成、用完各说一次；一下子就用完了的只说用完。改了总额的重新算。
func (s *Service) budget(ctx context.Context, person, language string, today time.Time) error {
	budget, err := s.opts.Books.BudgetOf(ctx, person, today, s.opts.Rates)
	if err != nil || budget == nil || budget.Share() < budgetNear {
		return err
	}
	month := today.Format(expenses.MonthLayout)
	limit := ":" + strconv.FormatInt(budget.Limit.Micros, 10) + budget.Limit.Currency
	near, used := "budget:"+month+":near"+limit, "budget:"+month+":used"+limit
	mark, marks := near, []string{near}
	if budget.Share() >= 1 {
		mark, marks = used, []string{used, near}
	}
	if told, err := s.told(ctx, person, mark); told || err != nil {
		return err
	}
	text := strings.Join(append([]string{s.Words().BudgetAlert(language, *budget)}, s.Words().missing(language, budget.Missing)...), "\n")
	return s.say(ctx, person, "budget", text, false, outreach.ScreenExpenseSummary, month, marks...)
}

// expiringReceipts 提醒快到期、要删掉的小票，几张并成一条。
func (s *Service) expiringReceipts(ctx context.Context, person, language string) error {
	list, err := s.opts.Books.OpenReceipts(ctx, person)
	if err != nil {
		return err
	}
	var marks []string
	var first time.Time
	for _, receipt := range list {
		gone := receipt.CreatedAt.Add(expenses.ReceiptRetention)
		if !receipt.AwaitsOwner() || gone.Sub(s.opts.Now()) > receiptNotice {
			continue
		}
		mark := "receipt:" + receipt.ID + ":" + strconv.FormatInt(receipt.CreatedAt.Unix(), 10) // 退回来的重新算天数
		told, err := s.told(ctx, person, mark)
		if err != nil {
			return err
		}
		if !told {
			marks = append(marks, mark)
			if first.IsZero() || gone.Before(first) {
				first = gone
			}
		}
	}
	if len(marks) == 0 {
		return nil
	}
	return s.say(ctx, person, "receipts", s.Words().ExpiringReceipts(language, len(marks), first.In(s.opts.Location)), false, outreach.ScreenReceipts, "", marks...)
}

// habits 找看着像固定支出的规律，没说过的并成一条说一次（「等你处理」里也有）：刚开始记账、刚用上这个的，一下子能认出好几样。
func (s *Service) habits(ctx context.Context, person, language string) error {
	if _, err := s.opts.Books.FindHabits(ctx, person); err != nil {
		return err
	}
	asking, err := s.opts.Books.Habits(ctx, person)
	if err != nil {
		return err
	}
	var fresh []expenses.Habit
	var marks []string
	for _, habit := range asking {
		mark := "habit:" + habit.ID
		told, err := s.told(ctx, person, mark)
		if err != nil {
			return err
		}
		if !told {
			fresh, marks = append(fresh, habit), append(marks, mark)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	return s.say(ctx, person, "habit", s.Words().Habits(language, fresh), false, outreach.ScreenFixedCosts, "", marks...)
}

// hand 把还没放进主对话的交给「找主人」的那一处。
func (s *Service) hand(ctx context.Context) error {
	list, err := s.opts.Store.waiting(ctx)
	if err != nil {
		return err
	}
	for _, m := range list {
		key := m.person + "\n" + m.id
		s.mu.Lock()
		busy := s.handing[key]
		s.handing[key] = true
		s.mu.Unlock()
		if busy {
			continue
		}
		done := func() {
			late, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := s.opts.Store.delivered(late, m, s.opts.Now()); err != nil {
				s.logger.Error("记账提醒：放进主对话了，没记下（下次再交一次，不会多一条）", "err", err)
			}
			s.mu.Lock()
			delete(s.handing, key)
			s.mu.Unlock()
		}
		if s.opts.Reach.Posted(m.person, m.id) {
			done()
			continue
		}
		about := "记账的提醒"
		s.opts.Reach.Tell(brain.Announcement{Reason: realtimeproto.UnpromptedReminder, Person: m.person, Text: m.text, FromOutside: m.fromOutside, About: about,
			Note:     about + "：下面这句是 haro 自己说出来的，不是在回答主人。",
			Outreach: &brain.Outreach{ID: m.id, Kind: string(outreach.KindLedger), Target: brain.OutreachTarget{Screen: m.screen, ID: m.target}},
			Done:     func(brain.AnnouncementOutcome) { done() }}, "", s.opts.Now())
	}
	return nil
}

// categoryNames 给分类的键起给人看的名字。
func (s *Service) categoryNames(ctx context.Context, person, language string) (func(key string) string, error) {
	list, err := s.opts.Books.Categories(ctx, person)
	return s.Words().categoryNamer(language, list), err
}

// ErasePerson 删掉这个人的（彻底删账号时用）。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	return s.opts.Store.ErasePerson(ctx, person)
}
