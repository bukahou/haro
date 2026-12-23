package appserver

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/watches"
)

// 「等你处理」：各处等着主人处理的事合成一个清单。每一类是一个 pendingSource，标题、说明、点了去哪都由它写好；加一类 = 写一个实现，
// 放进 pendingSources，契约的 PendingKind（要去新的地方时还有 PendingScreen）加一个值。App 不认得的类别照样显示，不用跟着升级。

// 等你处理的几类（契约的 PendingKind）、点了去哪（PendingScreen）。
const (
	pendingConfirmation  = "confirmation"
	pendingTerminal      = "terminal"
	pendingAccount       = "account"
	pendingReceipt       = "receipt"
	pendingWatch         = "watch"
	pendingFixedCost     = "fixed_cost"
	pendingFixedCostHint = "fixed_cost_hint"

	screenConversation      = "conversation"
	screenTerminalApprovals = "terminal_approvals"
	screenAccounts          = "accounts"
	screenReceipt           = "receipt"
	screenWatch             = "watch"
	screenFixedCost         = "fixed_cost"
	screenFixedCosts        = "fixed_costs"
)

const (
	// pendingPerKind：清单里每一类最多列几件，再多的只算进总数。定值
	pendingPerKind = 50
	// pendingRecords：一条要确认的操作的说明里最多写要动的哪几条，再多的只说一共几条。定值
	pendingRecords = 3
)

// pendingSource 是「等你处理」的一类。读不出来时交回错误：只少这一类。
type pendingSource interface {
	kind() string
	// seenBy 判断这个账号有没有这一类。没有的连「现在看不了」也不说：不是管理员的不该知道有人在等管理员
	seenBy(account accounts.Account) bool
	// count 只数一下（概览每次打开都要，要便宜）
	count(ctx context.Context, account accounts.Account) (int, error)
	// list 是清单，要先处理的在前，最多 limit 件
	list(ctx context.Context, account accounts.Account, limit int) ([]appapi.PendingItem, error)
}

// pendingSources 是服务端开着的几类，照这个顺序给：有时效的在前。
func (s *Server) pendingSources() []pendingSource {
	var sources []pendingSource
	if s.opts.Chat != nil {
		sources = append(sources, awaitingConfirmations{s})
	}
	if s.opts.Registry != nil {
		sources = append(sources, terminalsToApprove{s})
	}
	if s.opts.Mail != nil {
		sources = append(sources, mailsToSend{s})
	}
	sources = append(sources, accountsToApprove{s})
	if s.opts.Expenses != nil || s.closed(appapi.UnavailableFeatureExpenses) {
		sources = append(sources, receiptsToHandle{s})
	}
	if s.opts.FixedCosts != nil {
		sources = append(sources, fixedCostsAsking{s}, fixedCostHints{s})
	}
	if s.opts.Watches != nil {
		sources = append(sources, expiredWatches{s})
	}
	return sources
}

// pendingTotal 是等这个账号处理的一共几件；partial 表示有一类数不出来，没算进去。
func (s *Server) pendingTotal(ctx context.Context, account accounts.Account) (total int, partial bool) {
	for _, source := range s.pendingSources() {
		if !source.seenBy(account) {
			continue
		}
		count, err := source.count(ctx, account)
		if err != nil {
			s.logUnreadable(source, err)
			partial = true
			continue
		}
		total += count
	}
	return total, partial
}

// errClosed 表示这一块的库打不开、服务端启动时单独关掉了（那时已经记过日志）。
var errClosed = errors.New("这一块关着")

func (s *Server) logUnreadable(source pendingSource, err error) {
	if !errors.Is(err, errClosed) {
		s.logger.Error("「等你处理」里有一类读不出来：少这一类，别的照常", "kind", source.kind(), "err", err)
	}
}

// ListPending 实现 appapi.StrictServerInterface。
func (s *Server) ListPending(ctx context.Context, _ appapi.ListPendingRequestObject) (appapi.ListPendingResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	out := appapi.PendingList{Items: []appapi.PendingItem{}, Unavailable: []appapi.PendingUnavailable{}}
	for _, source := range s.pendingSources() {
		if !source.seenBy(account) {
			continue
		}
		items, err := source.list(ctx, account, pendingPerKind)
		count := len(items)
		if err == nil && count == pendingPerKind { // 可能没列完
			count, err = source.count(ctx, account)
		}
		if err != nil {
			s.logUnreadable(source, err)
			out.Unavailable = append(out.Unavailable, appapi.PendingUnavailable{Kind: source.kind(),
				Note: s.texts.say(s.languageOf(ctx), "pending.unavailable."+source.kind(), nil)})
			continue
		}
		out.Total += count
		out.Items = append(out.Items, items...)
	}
	return appapi.ListPending200JSONResponse(out), nil
}

// pendingText 是「等你处理」里的一句话。
func (s *Server) pendingText(ctx context.Context, key string, values map[string]string) string {
	return s.texts.say(s.languageOf(ctx), "pending."+key, values)
}

// deadlineText 是到什么时候为止：今天的只写钟点。
func (s *Server) deadlineText(ctx context.Context, at time.Time) string {
	if at, now := at.Local(), time.Now(); at.Format(time.DateOnly) == now.Format(time.DateOnly) {
		return at.Format("15:04")
	}
	return s.opts.Phrases.TimeText(s.languageOf(ctx), at, at, false)
}

// parts 把几段说明连成一行，空的不要。
func (s *Server) parts(ctx context.Context, texts ...string) *string {
	texts = slices.DeleteFunc(texts, func(text string) bool { return text == "" })
	return optional(strings.Join(texts, s.opts.Phrases.Say(s.languageOf(ctx), brain.PhraseItemComma, nil)))
}

// awaitingConfirmations 是每条对话里还在等主人确认的操作（家里的终端、App 里提出的都算；都能在 App 里点，见 decideConfirmation）。
type awaitingConfirmations struct{ s *Server }

func (awaitingConfirmations) kind() string { return pendingConfirmation }

func (awaitingConfirmations) seenBy(accounts.Account) bool { return true }

func (c awaitingConfirmations) count(_ context.Context, account accounts.Account) (int, error) {
	open, err := c.s.opts.Chat.AwaitingConfirmations(account.OwnerPerson) // 只有 10 分钟内提出的，没几条
	return len(open), err
}

func (c awaitingConfirmations) list(ctx context.Context, account accounts.Account, limit int) ([]appapi.PendingItem, error) {
	open, err := c.s.opts.Chat.AwaitingConfirmations(account.OwnerPerson)
	if err != nil {
		return nil, err
	}
	language := c.s.languageOf(ctx)
	var items []appapi.PendingItem
	for _, action := range open[:min(len(open), limit)] {
		conversation, note := action.Thread, "until"
		if conversation == brain.VoiceThread {
			conversation = voiceConversationID
		}
		if action.Source == brain.ViaTerminal {
			note = "from_home_until"
		}
		actionID, expires := action.ActionID, action.ExpiresAt
		items = append(items, appapi.PendingItem{PendingId: pendingConfirmation + ":" + conversation + ":" + actionID, Kind: pendingConfirmation,
			Title: c.s.opts.Phrases.ToolLabel(language, brain.ToolCall{Name: action.Tool}, ""), Detail: c.records(ctx, action.Items),
			Note: optional(c.s.pendingText(ctx, note, map[string]string{"time": c.s.deadlineText(ctx, expires)})), At: action.ProposedAt, ExpiresAt: &expires,
			Target: appapi.PendingTarget{Screen: screenConversation, ConversationId: &conversation, ActionId: &actionID}})
	}
	return items, nil
}

// records 是要动的哪几条，写成一行。交给外部服务的只写哪个服务的哪个工具：参数在卡片上看。没有动哪一条、只有改哪一项的（怎么找主人）写那几项。
func (c awaitingConfirmations) records(ctx context.Context, items []brain.ActionItem) *string {
	records := slices.DeleteFunc(slices.Clone(items), func(item brain.ActionItem) bool {
		return item.Kind != brain.ItemRecord && item.Kind != brain.ItemService
	})
	if len(records) == 0 {
		records = items
	}
	var lines []string
	for _, item := range c.s.opts.Phrases.ConfirmationItems(c.s.languageOf(ctx), records[:min(len(records), pendingRecords)]) {
		if item.Before != "" || item.After != "" {
			lines = append(lines, item.Text())
			continue
		}
		lines = append(lines, deref(c.s.parts(ctx, item.Label, item.Detail)))
	}
	text := strings.Join(lines, c.s.opts.Phrases.Say(c.s.languageOf(ctx), brain.PhraseItemSeparator, nil))
	if len(records) > pendingRecords {
		text = c.s.pendingText(ctx, "more_records", map[string]string{"records": text, "count": strconv.Itoa(len(records))})
	}
	return optional(text)
}

// terminalsToApprove 是等管理员批的新终端。
type terminalsToApprove struct{ s *Server }

func (terminalsToApprove) kind() string { return pendingTerminal }

func (terminalsToApprove) seenBy(account accounts.Account) bool { return isAdmin(account) }

func (t terminalsToApprove) count(ctx context.Context, _ accounts.Account) (int, error) {
	waiting, err := t.s.opts.Registry.PendingRegistrations(ctx) // 只有 10 分钟内登记的，没几条
	return len(waiting), err
}

func (t terminalsToApprove) list(ctx context.Context, _ accounts.Account, limit int) ([]appapi.PendingItem, error) {
	waiting, err := t.s.opts.Registry.PendingRegistrations(ctx)
	if err != nil {
		return nil, err
	}
	var items []appapi.PendingItem
	for _, registration := range waiting[:min(len(waiting), limit)] {
		id, expires := registration.ID, registration.ExpiresAt
		items = append(items, appapi.PendingItem{PendingId: pendingTerminal + ":" + id, Kind: pendingTerminal, Title: t.s.pendingText(ctx, "terminal.title", nil),
			Detail: t.s.parts(ctx, registration.Name, t.s.pendingText(ctx, "terminal.number", map[string]string{"number": registration.ShortID})),
			Note: t.s.parts(ctx, t.s.pendingText(ctx, "terminal."+string(networkOf(registration.Remote)), nil),
				t.s.pendingText(ctx, "until", map[string]string{"time": t.s.deadlineText(ctx, expires)})),
			At: registration.CreatedAt, ExpiresAt: &expires, Target: appapi.PendingTarget{Screen: screenTerminalApprovals, TerminalId: &id}})
	}
	return items, nil
}

// accountsToApprove 是等管理员同意的新账号。
type accountsToApprove struct{ s *Server }

func (accountsToApprove) kind() string { return pendingAccount }

func (accountsToApprove) seenBy(account accounts.Account) bool { return isAdmin(account) }

func (a accountsToApprove) count(ctx context.Context, _ accounts.Account) (int, error) {
	return a.s.pendingAccounts(ctx)
}

func (a accountsToApprove) list(ctx context.Context, _ accounts.Account, limit int) ([]appapi.PendingItem, error) {
	all, err := a.s.accounts.List(ctx)
	if err != nil {
		return nil, err
	}
	var items []appapi.PendingItem
	for _, account := range all {
		if account.Status != accounts.StatusPendingApproval || len(items) == limit {
			continue
		}
		id := account.ID
		items = append(items, appapi.PendingItem{PendingId: pendingAccount + ":" + id, Kind: pendingAccount, Title: a.s.pendingText(ctx, "account.title", nil),
			Detail: optional(account.DisplayName), At: account.CreatedAt, Target: appapi.PendingTarget{Screen: screenAccounts, AccountId: &id}})
	}
	return items, nil
}

// receiptsToHandle 是读好了等核对的、没读成要重拍的小票（expenses.Receipt.AwaitsOwner）。
type receiptsToHandle struct{ s *Server }

func (receiptsToHandle) kind() string { return pendingReceipt }

func (receiptsToHandle) seenBy(accounts.Account) bool { return true }

func (r receiptsToHandle) count(ctx context.Context, account accounts.Account) (int, error) {
	if r.s.opts.Expenses == nil {
		return 0, errClosed
	}
	return r.s.opts.Expenses.AwaitingReceipts(ctx, account.OwnerPerson)
}

func (r receiptsToHandle) list(ctx context.Context, account accounts.Account, limit int) ([]appapi.PendingItem, error) {
	if r.s.opts.Expenses == nil {
		return nil, errClosed
	}
	receipts, err := r.s.opts.Expenses.OpenReceipts(ctx, account.OwnerPerson)
	if err != nil {
		return nil, err
	}
	var items []appapi.PendingItem
	for _, receipt := range receipts {
		if !receipt.AwaitsOwner() || len(items) == limit {
			continue
		}
		id, dropped := receipt.ID, receipt.CreatedAt.Add(expenses.ReceiptRetention)
		item := appapi.PendingItem{PendingId: pendingReceipt + ":" + id, Kind: pendingReceipt, At: receipt.CreatedAt, ExpiresAt: &dropped,
			Target: appapi.PendingTarget{Screen: screenReceipt, ReceiptId: &id}}
		item.Title, item.Detail = r.s.receiptTitle(ctx, receipt)
		if receipt.Status == expenses.StatusFailed || receipt.Draft == nil {
			item.Detail = optional(r.s.texts.say(r.s.languageOf(ctx), "receipt_failure."+receipt.Failure, nil))
		} else {
			matches, fixed := r.s.receiptMatches(ctx, receipt), r.s.receiptFixedCosts(ctx, receipt)
			notes := r.s.receiptNotes(ctx, receipt, matches, fixed)
			switch {
			case len(matches)+len(fixed) == 0 && receipt.Draft.Unsure():
				item.Note = optional(r.s.pendingText(ctx, "receipt.unsure", nil))
			case len(notes) > 0:
				item.Note = &notes[0]
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// expiredWatches 是盯到期了、等他说还盯不盯的（watches.Service.AskToGoOn）。
type expiredWatches struct{ s *Server }

func (expiredWatches) kind() string { return pendingWatch }

func (expiredWatches) seenBy(accounts.Account) bool { return true }

func (e expiredWatches) count(ctx context.Context, account accounts.Account) (int, error) {
	expired, err := e.s.opts.Watches.AskToGoOn(ctx, account.OwnerPerson) // 每人没几件
	return len(expired), err
}

func (e expiredWatches) list(ctx context.Context, account accounts.Account, limit int) ([]appapi.PendingItem, error) {
	expired, err := e.s.opts.Watches.AskToGoOn(ctx, account.OwnerPerson)
	if err != nil {
		return nil, err
	}
	var items []appapi.PendingItem
	for _, watch := range expired[:min(len(expired), limit)] {
		id, stopped := watch.ID, watch.Progress.StoppedAt
		until := stopped.Add(watches.ExpiredAsk)
		item := appapi.PendingItem{PendingId: pendingWatch + ":" + strconv.FormatInt(id, 10) + ":" + strconv.FormatInt(stopped.Unix(), 10), Kind: pendingWatch,
			Title: e.s.pendingText(ctx, "watch.title", nil), Detail: &watch.What, At: stopped, ExpiresAt: &until,
			Target: appapi.PendingTarget{Screen: screenWatch, WatchId: &id}}
		if seen := e.s.opts.Watches.Words().Value(e.s.languageOf(ctx), watch, watch.Progress.Value); seen != "" {
			item.Note = optional(e.s.pendingText(ctx, "watch.seen", map[string]string{"value": seen}))
		}
		items = append(items, item)
	}
	return items, nil
}

func isAdmin(account accounts.Account) bool { return account.Role == accounts.RoleAdmin }
