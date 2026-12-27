package appserver

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memoryimport"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/outgoingmail"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/spending"
	"github.com/bukahou/haro/internal/todos"
	"github.com/bukahou/haro/internal/watches"
)

// pageSize 是列表每页多少条（client-config 给 App）。
const pageSize = 20

// fail 是出错的回答（说明按这次请求的语言）。
func (s *Server) fail(ctx context.Context, status int, code appapi.ErrorCode, values map[string]string) problemReply {
	return problemReply{problem: s.problemIn(s.languageOf(ctx), status, code, values)}
}

// invalid 是业务规则查出来某几项不对的 400：和按契约查出来的同一个写法（errors 里一项一项列出来）。
func (s *Server) invalid(ctx context.Context, issues ...fieldIssue) problemReply {
	return problemReply{problem: s.invalidProblem(s.languageOf(ctx), issues)}
}

// languageOf 是这次请求的语言（没有时用默认语言）。
func (s *Server) languageOf(ctx context.Context) string {
	return cmp.Or(languageFrom(ctx), s.texts.Default)
}

// notImplemented 是契约里有、这一步还没做的接口（分批上线）：如实回 501，⛔ 不装成成功。
func (s *Server) notImplemented(ctx context.Context) problemReply {
	return s.fail(ctx, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
}

// closed 表示 feature 这一块的库打不开、被单独关掉了。
func (s *Server) closed(feature appapi.UnavailableFeature) bool {
	return slices.Contains(s.opts.Unavailable, feature)
}

// absence 是服务端没有 feature 这一块时回的状态和错误码：被单独关掉的 503，本来就没开的 501。
func (s *Server) absence(feature appapi.UnavailableFeature) (int, appapi.ErrorCode) {
	if s.closed(feature) {
		return http.StatusServiceUnavailable, appapi.ErrorCodeFeatureUnavailable
	}
	return http.StatusNotImplemented, appapi.ErrorCodeNotImplemented
}

func (s *Server) absent(ctx context.Context, feature appapi.UnavailableFeature) problemReply {
	status, code := s.absence(feature)
	return s.fail(ctx, status, code, nil)
}

func (s *Server) writeAbsent(w http.ResponseWriter, r *http.Request, feature appapi.UnavailableFeature) {
	status, code := s.absence(feature)
	s.writeProblem(w, r, status, code, nil)
}

// internalError 记下出错的原因，回 500（原因不给 App 看）。
func (s *Server) internalError(ctx context.Context, what string, err error) problemReply {
	s.logger.Error("App 接口出错", "what", what, "err", err)
	return s.fail(ctx, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
}

// me 是这次请求验过的账号；拿不到时（不该发生）回 401。
func (s *Server) me(ctx context.Context) (accounts.Account, *problemReply) {
	account, ok := callerFrom(ctx)
	if !ok {
		reply := s.fail(ctx, http.StatusUnauthorized, appapi.ErrorCodeUnauthorized, nil)
		return accounts.Account{}, &reply
	}
	return account, nil
}

// currencyOf 是账号的默认货币（账号没改时用服务端的）。
func (s *Server) currencyOf(account accounts.Account) string {
	if account.DefaultCurrency != "" {
		return account.DefaultCurrency
	}
	return s.opts.DefaultCurrency
}

func moneyOf(amount money.Amount) appapi.Money {
	return appapi.Money{Amount: amount.Rounded(), Currency: amount.Currency}
}

// optionalMoney 是「零值 = 不设」的金额（上限这类）：不设时为 nil。
func optionalMoney(amount money.Amount) *appapi.Money {
	if amount.Micros <= 0 {
		return nil
	}
	value := moneyOf(amount)
	return &value
}

// moneyTotal 是一笔花费的合计。
func (s *Server) moneyTotal(ctx context.Context, spent spending.Spent) appapi.MoneyTotal {
	return s.convertedTotal(ctx, spent.ByCurrency, spent.Total)
}

// convertedTotal 是一笔合计（换成默认货币 + 按币种的原始合计 + 有换算、有没算进去的币种时的提示）。
func (s *Server) convertedTotal(ctx context.Context, byCurrency money.Sum, converted money.Total) appapi.MoneyTotal {
	total := appapi.MoneyTotal{Total: moneyOf(converted.Amount), ByCurrency: []appapi.Money{}}
	for _, code := range byCurrency.Currencies() {
		total.ByCurrency = append(total.ByCurrency, moneyOf(byCurrency.Amount(code)))
	}
	var notes []string
	if len(converted.Converted) > 0 {
		notes = append(notes, s.texts.say(languageFrom(ctx), "conversion", map[string]string{"currencies": strings.Join(converted.Converted, "、"),
			"date": converted.RateDate.Format(time.DateOnly), "target": converted.Amount.Currency}))
		date := openapi_types.Date{Time: converted.RateDate}
		total.RateDate = &date
	}
	if len(converted.Missing) > 0 {
		notes = append(notes, s.texts.say(languageFrom(ctx), "conversion_missing", map[string]string{"currencies": strings.Join(converted.Missing, "、")}))
	}
	if len(notes) > 0 {
		note := strings.Join(notes, " ")
		total.ConversionNote = &note
	}
	return total
}

// monthSpending 是这个月的花费（概览、花费页共用）。
func (s *Server) monthSpending(ctx context.Context, summary spending.Summary) appapi.MonthSpending {
	month := appapi.MonthSpending{Spent: s.moneyTotal(ctx, summary.Month), Status: appapi.SpendingStatus(summary.Status),
		CanRaise: summary.CanRaise, Cap: optionalMoney(summary.MonthCap), RaiseAmount: optionalMoney(summary.Raise)}
	if summary.MonthCap.Micros > 0 {
		left, ratio := leftOf(summary.Month, summary.MonthCap)
		month.Remaining, month.UsedRatio = &left, &ratio
	}
	if month.Estimated = optionalMoney(summary.Month.Estimated); month.Estimated != nil {
		month.EstimatedNote = optional(s.opts.Phrases.Say(s.languageOf(ctx), brain.PhraseSpendingEstimated,
			map[string]string{"amount": summary.Month.Estimated.Rounded(), brain.PhraseCurrency: summary.Currency}))
	}
	if hard := summary.Hard; hard != nil {
		left, ratio := leftOf(hard.Spent, hard.Cap)
		month.Hard = &appapi.HardSpending{Label: s.tierName(s.languageOf(ctx), brain.TierHard), Spent: s.moneyTotal(ctx, hard.Spent),
			Estimated: optionalMoney(hard.Spent.Estimated), Cap: moneyOf(hard.Cap), Remaining: left, UsedRatio: ratio, Status: appapi.SpendingStatus(hard.Status)}
	}
	return month
}

// leftOf 是离上限 limit 还有多少、用了几成（估计的也算，和放不放行同一个口径）。
func leftOf(spent spending.Spent, limit money.Amount) (left appapi.Money, usedRatio float64) {
	counted := spent.Counted()
	return moneyOf(money.Amount{Micros: max(limit.Micros-counted.Micros, 0), Currency: limit.Currency}),
		min(float64(counted.Micros)/float64(limit.Micros), 1)
}

// GetClientConfig 实现 appapi.StrictServerInterface。字数上限从契约里取（只写一处）。
func (s *Server) GetClientConfig(ctx context.Context, _ appapi.GetClientConfigRequestObject) (appapi.GetClientConfigResponseObject, error) {
	config := appapi.ClientConfig{ServerVersion: serverVersion(), ApiVersion: s.spec.Info.Version, MinAppVersion: s.opts.MinAppVersion,
		Limits: appapi.Limits{ProfileMaxChars: s.opts.ProfileMaxChars, PageSize: pageSize, AttachmentMaxBytes: attachmentMaxBytes,
			CalendarSyncDaysBack: calendarSyncDaysBack, CalendarSyncDaysAhead: calendarSyncDaysAhead, CalendarListDays: calendarListDays,
			ReceiptKeepDays:  int(expenses.ReceiptRetention / (24 * time.Hour)),
			ReceiptMaxImages: expenses.MaxImages,
			MessageMaxChars:  maxMessageRunes, NoteMaxChars: memory.MaxContentRunes, MessageMaxAttachments: new(brain.MaxPictures),
			ResearchConditionMaxChars: new(research.MaxConditionRunes), ConnectorsMax: new(connectors.MaxPerPerson),
			TodoTitleMaxChars: todos.MaxTitleRunes, TodoNotesMaxChars: todos.MaxNotesRunes,
			DisplayNameMaxChars: s.maxLength("MeUpdate", "display_name"), TerminalNameMaxChars: s.maxLength("TerminalUpdate", "name")},
		CalendarAlertOptions: make([]int, 0, len(calendar.AlertChoices)), Features: appapi.Features{DataExport: new(s.opts.Exports != nil), Services: new(s.opts.ServiceAlerts != nil), Mail: new(s.opts.Mail != nil), Files: new(s.opts.AcceptsFiles),
			CalendarSubscription: new(s.opts.CalendarFeeds != nil),
			Connectors:           s.opts.Connectors != nil || s.closed(appapi.UnavailableFeatureConnectors)}, Todos: s.todoSettings(ctx)}
	if s.opts.Watches != nil {
		config.Limits.WatchesMax, config.Limits.WatchMaxDays = new(watches.MaxPerPerson), new(watches.MaxDays)
	}
	if s.opts.Research != nil {
		config.Limits.ResearchMaxRunning = new(research.MaxRunning)
	}
	if s.opts.AcceptsFiles {
		config.Limits.MessageMaxFiles, config.Limits.FileMaxBytes = new(brain.MaxFiles), new(attachments.MaxDocumentBytes)
		config.Limits.FileMaxPages, config.Limits.FileMaxTextChars = new(attachments.MaxDocumentPages), new(attachments.MaxTextRunes)
	}
	if s.opts.Mail != nil {
		config.Limits.MailDailyMax = new(outgoingmail.DailyLimit)
	}
	if s.opts.MemoryImports != nil {
		config.Limits.MemoryImportMaxChars, config.Limits.MemoryImportKeepDays = new(maxMessageRunes), new(int(memoryimport.KeepFor/(24*time.Hour)))
	}
	if s.opts.FixedCosts != nil {
		config.Limits.FixedCostsMax = new(expenses.MaxFixedCosts)
	}
	for _, lead := range calendar.AlertChoices {
		config.CalendarAlertOptions = append(config.CalendarAlertOptions, int(lead/time.Second))
	}
	if s.opts.Expenses != nil {
		if days := int(s.opts.Expenses.KeepDeleted() / (24 * time.Hour)); days > 0 {
			config.Limits.ExpenseKeepDeletedDays = &days
		}
	}
	if s.opts.Calendar != nil {
		timed, allDay := s.opts.Calendar.DefaultAlertLeads()
		config.CalendarDefaults = &appapi.CalendarDefaults{TimedAlerts: []int{int(timed.Seconds())}, AllDayAlerts: []int{int(allDay.Seconds())},
			ShortNoticeSeconds: int(timed.Seconds()), ShortNoticeAlerts: []int{0}}
		config.CalendarImportantNote = optional(s.texts.say(s.languageOf(ctx), "calendar.important_note", map[string]string{"minutes": strconv.Itoa(int(outreach.AnswerWait / time.Minute))}))
	}
	if quiet := s.opts.QuietHours; quiet != nil {
		start, end := clockText(quiet.Start), clockText(quiet.End)
		config.QuietHours = &appapi.QuietHours{Start: start, End: end, TimeZone: quiet.TimeZone, Label: start + "–" + end}
	}
	config.DefaultMonthlyCap = optionalMoney(s.opts.DefaultMemberCap)
	if len(s.opts.CapOptions) > 0 {
		options := make([]appapi.Money, 0, len(s.opts.CapOptions))
		for _, value := range s.opts.CapOptions {
			options = append(options, moneyOf(money.Of(value, s.opts.DefaultCurrency)))
		}
		config.MonthlyCapOptions = &options
	}
	return appapi.GetClientConfig200JSONResponse(config), nil
}

// clockText 是一天里的几点（HH:MM），since 是从 0 点起多久。
func clockText(since time.Duration) string { return time.Time{}.Add(since).Format("15:04") }

// daysText 是多少天（整数）。
func daysText(span time.Duration) string { return strconv.Itoa(int(span / (24 * time.Hour))) }

// maxLength 是契约里某个字段的 maxLength（没写时为 0）。
func (s *Server) maxLength(schema, property string) int {
	ref := s.spec.Components.Schemas[schema]
	if ref == nil || ref.Value == nil || ref.Value.Properties[property] == nil || ref.Value.Properties[property].Value == nil {
		return 0
	}
	if limit := ref.Value.Properties[property].Value.MaxLength; limit != nil {
		return int(*limit)
	}
	return 0
}

func (s *Server) meOf(account accounts.Account) appapi.Me {
	return appapi.Me{AccountId: account.ID, CreatedAt: account.CreatedAt, DefaultCurrency: s.currencyOf(account),
		DisplayName: account.DisplayName, Role: appapi.Role(account.Role), Status: appapi.AccountStatus(account.Status)}
}

// GetMe 实现 appapi.StrictServerInterface。
func (s *Server) GetMe(ctx context.Context, _ appapi.GetMeRequestObject) (appapi.GetMeResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	return appapi.GetMe200JSONResponse(s.meOf(account)), nil
}

// UpdateMe 实现 appapi.StrictServerInterface。
func (s *Server) UpdateMe(ctx context.Context, request appapi.UpdateMeRequestObject) (appapi.UpdateMeResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	var name, currency string
	if request.Body != nil && request.Body.DisplayName != nil {
		name = strings.TrimSpace(*request.Body.DisplayName)
	}
	if request.Body != nil && request.Body.DefaultCurrency != nil {
		code, err := money.ParseCurrency(*request.Body.DefaultCurrency)
		if err != nil {
			return s.fail(ctx, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": err.Error()}), nil
		}
		currency = code
	}
	updated, err := s.accounts.UpdateProfile(ctx, account.ID, name, currency)
	if err != nil {
		return s.internalError(ctx, "改账号", err), nil
	}
	return appapi.UpdateMe200JSONResponse(s.meOf(updated)), nil
}

// GetOverview 实现 appapi.StrictServerInterface。
func (s *Server) GetOverview(ctx context.Context, request appapi.GetOverviewRequestObject) (appapi.GetOverviewResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	location := time.Local // 不带时区时按服务端的（和日历、记账一样：TZ）
	if zone := request.Params.TimeZone; zone != nil {
		loaded, err := time.LoadLocation(*zone)
		if err != nil {
			return s.invalid(ctx, fieldIssue{parameter: "time_zone", rule: "time_zone"}), nil
		}
		location = loaded
	}
	overview := appapi.Overview{Unavailable: append([]appapi.UnavailableFeature{}, s.opts.Unavailable...)}
	overview.Account.DisplayName, overview.Account.Role = account.DisplayName, appapi.Role(account.Role)
	terminals, err := s.terminalCounts(ctx, account)
	if err != nil {
		return s.internalError(ctx, "数终端", err), nil
	}
	overview.Terminals.Total, overview.Terminals.Online, overview.Terminals.NeedsUpgrade = terminals.total, terminals.online, terminals.needsUpgrade
	if s.opts.Memory != nil {
		resident, notes, err := s.opts.Memory.Counts(ctx, account.OwnerPerson)
		if err != nil {
			return s.internalError(ctx, "数记忆", err), nil
		}
		overview.Memory.Resident, overview.Memory.Notes = resident, notes
	}
	if s.opts.Backstory != nil {
		view, _, err := s.opts.Backstory.View(ctx, account.OwnerPerson)
		if err != nil {
			return s.internalError(ctx, "数背景记录", err), nil
		}
		overview.Memory.BackgroundItems = len(view.Items)
	}
	if s.opts.MemoryBook != nil {
		if overview.Memory.Unseen, err = s.opts.MemoryBook.Unseen(ctx, account.OwnerPerson); err != nil {
			return s.internalError(ctx, "数新记的", err), nil
		}
	}
	if s.opts.Research != nil {
		running, err := s.opts.Research.Running(ctx, account.OwnerPerson)
		if err != nil {
			s.unreadable(&overview, appapi.UnavailableFeatureResearch, err)
		}
		overview.Research.Running = running
	}
	summary, err := s.spendingFor(ctx, account)
	if err != nil {
		return s.internalError(ctx, "花费", err), nil
	}
	overview.Spending = s.monthSpending(ctx, summary)
	if s.opts.Calendar != nil {
		today := startOfDay(time.Now(), location)
		occurrences, err := s.opts.Calendar.Occurrences(ctx, account.OwnerPerson, today, today.AddDate(0, 0, 1))
		if err != nil {
			return s.internalError(ctx, "数今天的日程", err), nil
		}
		reminding := 0
		for _, occurrence := range occurrences {
			if occurrence.Event.Origin == calendar.OriginReminder {
				reminding++
			}
		}
		overview.Calendar = &struct {
			TodayOccurrences int `json:"today_occurrences"`
			TodayReminders   int `json:"today_reminders"`
		}{TodayOccurrences: len(occurrences) - reminding, TodayReminders: reminding}
	}
	if s.opts.Expenses != nil {
		pending, err := s.opts.Expenses.AwaitingReceipts(ctx, account.OwnerPerson)
		if err != nil {
			s.unreadable(&overview, appapi.UnavailableFeatureExpenses, err)
		} else {
			overview.Expenses = &struct {
				PendingReceipts int `json:"pending_receipts"`
			}{PendingReceipts: pending}
		}
	}
	if account.Role == accounts.RoleAdmin {
		pending, err := s.pendingAccounts(ctx)
		if err != nil {
			return s.internalError(ctx, "数账号", err), nil
		}
		terminals := 0
		if s.opts.Registry != nil {
			waiting, err := s.opts.Registry.PendingRegistrations(ctx)
			if err != nil {
				return s.internalError(ctx, "数等着批准的终端", err), nil
			}
			terminals = len(waiting)
		}
		overdue, err := s.overdueErasures(ctx)
		if err != nil {
			return s.internalError(ctx, "数没彻底删成的账号", err), nil
		}
		overview.Admin = &struct {
			OverdueErasures  int `json:"overdue_erasures"`
			PendingAccounts  int `json:"pending_accounts"`
			PendingTerminals int `json:"pending_terminals"`
		}{OverdueErasures: overdue, PendingAccounts: pending, PendingTerminals: terminals}
	}
	overview.Pending.Total, overview.Pending.Partial = s.pendingTotal(ctx, account)
	if s.opts.Outreach != nil {
		unseen, unconfirmed, err := s.opts.Outreach.CountOutreach(ctx, account.OwnerPerson)
		if err != nil {
			return s.internalError(ctx, "数没看过的「找你」", err), nil
		}
		overview.Outreach = &struct {
			Unconfirmed int `json:"unconfirmed"`
			Unseen      int `json:"unseen"`
		}{Unseen: unseen, Unconfirmed: unconfirmed}
	}
	if s.opts.Todos != nil {
		open, today, overdue, err := s.todoCounts(ctx, account.OwnerPerson)
		if err != nil {
			return s.internalError(ctx, "数要办的", err), nil
		}
		overview.Todos = &struct {
			Open    int `json:"open"`
			Overdue int `json:"overdue"`
			Today   int `json:"today"`
		}{Open: open, Today: today, Overdue: overdue}
	}
	if s.opts.Watches != nil {
		active, err := s.opts.Watches.CountActive(ctx, account.OwnerPerson)
		if err != nil {
			return s.internalError(ctx, "数盯着的", err), nil
		}
		overview.Watches = &struct {
			Active int `json:"active"`
		}{Active: active}
	}
	return appapi.GetOverview200JSONResponse(overview), nil
}

// unreadable 把概览里读不出来的一块（库开着、里面坏了）标成用不了，记下原因：不让整个概览跟着出错。
func (s *Server) unreadable(overview *appapi.Overview, feature appapi.UnavailableFeature, err error) {
	s.logger.Error("概览里有一块读不出来：标成用不了，别的照常", "feature", feature, "err", err)
	overview.Unavailable = append(overview.Unavailable, feature)
}

// startOfDay 是 at 那天（按 location）的零点。
func startOfDay(at time.Time, location *time.Location) time.Time {
	year, month, day := at.In(location).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, location)
}

// spendingFor 是这个账号看到的花费：管理员看全局的（所有账号一起、全局的上限），别的账号看自己的（管理员给它定的上限）。
func (s *Server) spendingFor(ctx context.Context, account accounts.Account) (spending.Summary, error) {
	return s.opts.Spending.SummaryFor(ctx, billingAccount(account))
}

// billingAccount 是账本里记这个账号用的名字：管理员为空（和 accounts.BillingAccountOf 对管理员的人给的一样）。
func billingAccount(account accounts.Account) string {
	if account.Role == accounts.RoleAdmin {
		return ""
	}
	return account.ID
}

func (s *Server) pendingAccounts(ctx context.Context) (int, error) {
	list, err := s.accounts.List(ctx)
	if err != nil {
		return 0, err
	}
	pending := 0
	for _, account := range list {
		if account.Status == accounts.StatusPendingApproval {
			pending++
		}
	}
	return pending, nil
}

// GetSpending 实现 appapi.StrictServerInterface。
func (s *Server) GetSpending(ctx context.Context, _ appapi.GetSpendingRequestObject) (appapi.GetSpendingResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	summary, err := s.spendingFor(ctx, account)
	if err != nil {
		return s.internalError(ctx, "花费", err), nil
	}
	reply := appapi.Spending{Month: s.monthSpending(ctx, summary), ByPurpose: []appapi.PurposeSpending{}}
	monthTotal := summary.Month.Total.Amount.Micros
	for _, purpose := range summary.ByPurpose {
		share := 0.0
		if monthTotal > 0 {
			share = float64(purpose.Spent.Total.Amount.Micros) / float64(monthTotal)
		}
		reply.ByPurpose = append(reply.ByPurpose, appapi.PurposeSpending{Purpose: string(purpose.Purpose),
			Label: s.texts.say(languageFrom(ctx), "purpose."+string(purpose.Purpose), nil), Spent: s.moneyTotal(ctx, purpose.Spent),
			Share: share})
	}
	reply.Today.Research.Spent = s.moneyTotal(ctx, summary.TodayResearch)
	reply.Today.Research.Cap = optionalMoney(summary.ResearchCap)
	if summary.ResearchCap.Micros > 0 {
		left, _ := leftOf(summary.TodayResearch, summary.ResearchCap)
		reply.Today.Research.Remaining = &left
	}
	if s.opts.Watches != nil {
		reply.Today.Watch = &struct {
			Cap       *appapi.Money     `json:"cap"`
			Remaining *appapi.Money     `json:"remaining"`
			Spent     appapi.MoneyTotal `json:"spent"`
		}{Spent: s.moneyTotal(ctx, summary.TodayWatch), Cap: optionalMoney(summary.WatchCap)}
		if summary.WatchCap.Micros > 0 {
			left, _ := leftOf(summary.TodayWatch, summary.WatchCap)
			reply.Today.Watch.Remaining = &left
		}
	}
	reply.Today.Search.Used = summary.SearchCredits
	if summary.SearchCap > 0 {
		reply.Today.Search.Cap = &summary.SearchCap
	}
	return appapi.GetSpending200JSONResponse(reply), nil
}

// ListAccounts 实现 appapi.StrictServerInterface：只有管理员能看，只给运维信息。
func (s *Server) ListAccounts(ctx context.Context, _ appapi.ListAccountsRequestObject) (appapi.ListAccountsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if account.Role != accounts.RoleAdmin {
		return s.fail(ctx, http.StatusForbidden, appapi.ErrorCodeForbidden, nil), nil
	}
	list, err := s.accounts.List(ctx)
	if err != nil {
		return s.internalError(ctx, "列账号", err), nil
	}
	reply := appapi.ListAccounts200JSONResponse{}
	for _, each := range list {
		row, err := s.accountSummary(ctx, each)
		if err != nil {
			return s.internalError(ctx, "读账号", err), nil
		}
		reply = append(reply, row)
	}
	return reply, nil
}

// RefreshTokens 实现 appapi.StrictServerInterface。
func (s *Server) RefreshTokens(ctx context.Context, request appapi.RefreshTokensRequestObject) (appapi.RefreshTokensResponseObject, error) {
	pair, err := s.accounts.Refresh(ctx, request.Body.RefreshToken)
	if err != nil {
		status, code := accountProblem(err)
		if status == http.StatusNotFound || status == http.StatusInternalServerError {
			if status == http.StatusInternalServerError {
				return s.internalError(ctx, "刷新令牌", err), nil
			}
			status, code = http.StatusUnauthorized, appapi.ErrorCodeInvalidToken
		}
		return s.fail(ctx, status, code, nil), nil
	}
	return appapi.RefreshTokens200JSONResponse(tokenPairOf(pair)), nil
}

func tokenPairOf(pair accounts.TokenPair) appapi.TokenPair {
	return appapi.TokenPair{AccessToken: pair.AccessToken, RefreshToken: pair.RefreshToken,
		ExpiresIn: int(pair.ExpiresIn / time.Second), TokenType: appapi.Bearer}
}

// Logout 实现 appapi.StrictServerInterface：令牌本来就无效时也是 204。
func (s *Server) Logout(ctx context.Context, request appapi.LogoutRequestObject) (appapi.LogoutResponseObject, error) {
	if err := s.accounts.Revoke(ctx, request.Body.RefreshToken); err != nil {
		return s.internalError(ctx, "登出", err), nil
	}
	return appapi.Logout204Response{}, nil
}
