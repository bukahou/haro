package brain

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/money"
)

// 不经模型、直接念给主人的话：模型用不了时的说明（连不上、不收请求、出错、额度用完、账本读不出、模型拒答）。每种语言一份，
// 按主人最近一句话识别出的语种选；程序里带一份（phrases.json），部署时可以用文件换掉。

// 话的键（SpokenError.Phrase 交的就是它们）。话里的 {名字} 换成交过来的值。
const (
	PhraseOverMonthlyBudget = "over_monthly_budget" // {spent} {limit}：每月总费用到上限
	PhraseOverResearchDaily = "over_research_daily" // {spent} {limit}：今天的调查到上限
	PhraseOverWatchDaily    = "over_watch_daily"    // {spent} {limit}：今天盯着的到上限
	PhraseOverSearchDaily   = "over_search_daily"   // {used} {limit}：今天的搜索到上限
	PhraseReadUnusable      = "read_unusable"       // 同上，读网页用不了（搜索还能用）
	PhraseSearchUnusable    = "search_unusable"     // 免费的用完了，按钱算的也用不了
	PhraseLedgerUnavailable = "ledger_unavailable"  // 读不出费用账本
	PhraseRefused           = "refused"             // 模型拒绝回答
	PhraseNoAnswer          = "no_answer"           // 模型一个字都没说就结束了
	PhraseNoAnswerTooLong   = "no_answer_too_long"  // 同上，输出上限都用在想上了：再说一次多半也一样
	PhraseNoAnswerDone      = "no_answer_done"      // 同上，但这一轮调用过工具
	PhraseModelUnavailable  = "model_unavailable"   // {time}：连不上云端的模型（最低能力：说明状态，顺带报时）
	PhraseThinkingTimeout   = "thinking_timeout"    // 想得太久还没开口，先停下了
	PhraseModelRefused      = "model_refused"       // 模型服务不收请求：再说一次也没用，要看账户、设置
	PhraseAnswerFailed      = "answer_failed"       // 模型出了别的错：没能答完（可能已经说了一半）
	// {spent} {limit} {raise}：每月总费用到上限，可以口头临时提高 {raise} 日元
	PhraseOverMonthlyBudgetRaisable = "over_monthly_budget_raisable"
	PhraseConfirmCapRaise           = "confirm_cap_raise"  // {raise}：问主人要不要临时提高上限
	PhraseMonthlyCapRaised          = "monthly_cap_raised" // {limit}：上限提高了
	// 日历里的日程在终端响的提醒（到点时直接念标题）。有钟点的：{title} {span}（还有多久，下面的 PhraseSpan* 拼成）、晚了补说时已经开始了；
	// 全天的：{title}，按离那一天还有几天（{days}）
	PhraseCalendarAlertAhead     = "calendar_alert_ahead"
	PhraseCalendarAlertStarted   = "calendar_alert_started"
	PhraseCalendarAlertToday     = "calendar_alert_today"
	PhraseCalendarAlertTomorrow  = "calendar_alert_tomorrow"
	PhraseCalendarAlertInTwoDays = "calendar_alert_in_two_days"
	PhraseCalendarAlertInDays    = "calendar_alert_in_days"
	// 一段时间怎么念：1 个单位、{count} 个单位，两段连起来（{first} {second}，例如 1 小时 30 分钟）
	PhraseSpanDay     = "span_day"
	PhraseSpanDays    = "span_days"
	PhraseSpanHour    = "span_hour"
	PhraseSpanHours   = "span_hours"
	PhraseSpanMinute  = "span_minute"
	PhraseSpanMinutes = "span_minutes"
	PhraseSpanPair    = "span_pair"
	// {spent} {limit}：这个账号这个月的费用到了管理员给它定的上限（不能口头提高）
	PhraseOverAccountMonthly = "over_account_monthly"
	// 难题那一档：{spent} {limit} 到上限；不是管理员；没开、核对没过；连不上；{minutes} 想得太久；想完了没写出来
	PhraseOverHardMonthly     = "over_hard_monthly"
	PhraseHardAdminOnly       = "hard_admin_only"
	PhraseHardClosed          = "hard_closed"
	PhraseHardUnavailable     = "hard_unavailable"
	PhraseHardThinkingTimeout = "hard_thinking_timeout"
	PhraseHardNoAnswer        = "hard_no_answer"
	PhraseHardDoneBefore      = "hard_done_before"     // 没答成、但这一轮已经改过东西：放在上面那几句前面
	PhraseOverMonthlyInHard   = "over_monthly_in_hard" // {spent} {limit} {raise}：难题那一档里碰到每月总上限：要换回日常才能口头提高
	PhraseHardSwitchCost      = "hard_switch_cost"     // {cost}：换到难题之前，告诉主人第一句大约多少钱
	PhraseSpendingEstimated   = "spending_estimated"   // {amount}：花费页：另有多少是估计的
	// PhraseCardConfirm、PhraseCardCancel：主人在确认卡片上点的（记成主人这一轮说的话）
	PhraseCardConfirm = "card_confirm"
	PhraseCardCancel  = "card_cancel"
	// {name}：这个人的连接器授权过期了、被撤销了（要在 App 或网页的连接器里重新接入）
	PhraseConnectorReauthorize = "connector_reauthorize"
	// PhraseTerminalNotPaired 是还没配对、连不上的终端放给人听的那一句
	PhraseTerminalNotPaired = "terminal_not_paired"
	// 要主人确认的操作念给他听：{action}（工具说明）、{items}（动哪几条）；几条一起时还有 {count}
	PhraseConfirmAction  = "confirm_action"
	PhraseConfirmInApp   = "confirm_in_app"            // {action}、{items}：这件事要主人自己在 App 里点
	PhraseCapRaiseInApp  = "confirm_cap_raise_in_app"  // {raise}：提高上限要在 App 里点
	PhraseCapRaiseOnCard = "confirm_cap_raise_on_card" // {raise}：打字说的，到了上限也能提高：在卡片上点
	PhraseConfirmActions = "confirm_actions"
	// 要确认的一条怎么写（App 的卡片、念给主人听共用）：日期（{year} {month} {day}）、金额、重复的动到哪、外部服务的名字和工具、
	// 参数的名字、太长的截短（{text} {total}）、一条里几项之间、几条之间的分隔
	PhraseItemDate        = "item_date"
	PhraseItemDateYear    = "item_date_year"
	PhraseItemAmount      = "item_amount"
	PhraseItemScopeThis   = phraseItemScope + "this"
	PhraseItemScopeFuture = phraseItemScope + "future"
	PhraseItemScopeAll    = phraseItemScope + "all"
	PhraseItemService     = "item_service"
	PhraseItemServiceTool = "item_service_tool"
	PhraseItemArgument    = "item_argument"
	PhraseItemCut         = "item_cut"
	PhraseItemComma       = "item_comma"
	PhraseItemSeparator   = "item_separator"
	// 一项改成了什么（念的）：{field} {value}；去掉了：{field}；几样东西：{count}；几个并列的之间
	PhraseItemBecomes = "item_becomes"
	PhraseItemCleared = "item_cleared"
	PhraseItemCount   = "item_count"
	PhraseItemEdited  = "item_edited" // 一组东西改过了（还是那么多项）
	PhraseListComma   = "list_comma"
	// 重复：不重复、每周的哪几天（{days}）、一共几次（{count}）、到哪天为止（{date}）
	PhraseRepeatNever    = phraseRepeat + "never"
	PhraseRepeatWeeklyOn = phraseRepeat + "weekly_on"
	PhraseRepeatCount    = phraseRepeat + "count"
	PhraseRepeatUntil    = phraseRepeat + "until"
	// 每几个月（{count}）、每月的哪几天（{days}，一天是 {day} 号或者最后一天）
	phraseRepeatEvery     = phraseRepeat + "every_" // 后面接 RepeatUnit
	PhraseRepeatMonthDays = phraseRepeat + "month_days"
	PhraseRepeatMonthDay  = phraseRepeat + "month_day"
	PhraseRepeatMonthLast = phraseRepeat + "month_last"
	// 提醒：不提醒、到点时、提前多久（{span}）；全天的当天、前一天、前几天（{days}）的几点（{time}）
	PhraseNoAlert         = "alert_none"
	PhraseAlertAtStart    = "alert_at_start"
	PhraseAlertBefore     = "alert_before"
	PhraseAlertSameDay    = "alert_same_day"
	PhraseAlertDayBefore  = "alert_day_before"
	PhraseAlertDaysBefore = "alert_days_before"
	// 日程、提醒要不要紧
	PhraseImportant    = "important_yes"
	PhraseNotImportant = "important_no"
	// 怎么找主人：走哪条路（后面接 internal/outreach 的 Route）；没有安静时段
	PhraseReachRoute = "reach_route_"
	PhraseQuietNone  = "quiet_none"
	// 简报关着
	PhraseBriefingOff = "briefing_off"
	// 盯着的（internal/watches 拼）。告诉他的话：PhraseWatchTold 后面接哪种变化（watches.Change，{what} {from} {to}），PhraseWatchStopped 后面接为什么停
	// （watches.Stopped，{what} {count} {why}）；App 里看的：PhraseWatchLabel 后面接哪种变化（{from} {to}）
	PhraseWatchTold    = "watch_told_"
	PhraseWatchStopped = "watch_stopped_"
	PhraseWatchLabel   = "watch_label_"
	PhraseWatchProblem = "watch_problem_" // 后面接为什么没看成（watches.Problem）
	PhraseWatchNoneMet = "watch_none_met"
	PhraseWatchFact    = "watch_fact"    // {metric} {value}
	PhraseWatchDay     = "watch_day"     // {day} {facts}
	PhraseWatchMetric  = "watch_metric_" // 后面接看哪一项（watches.Metric）
	PhraseWatchNumber  = "watch_number_" // 同上：{number} 带上单位
	PhraseWatchCompare = "watch_compare_"
	PhraseWatchHome    = "watch_home"
	PhraseWatchAny     = "watch_any"
	PhraseWatchAll     = "watch_all"
	PhraseWatchWeather = "watch_weather" // {place} {days} {match} {conditions}
	// 有变化时怎么告诉他；在不在盯；多久看一次（{count} 小时）
	// 盯话题、盯邮箱
	PhraseWatchToldPassed  = "watch_told_passed"  // {what} {wanted} {to}：到过他要的那样，说之前又变了
	PhraseWatchToldDone    = "watch_told_done"    // {told}：等到了，说完那句（told）就不盯了
	PhraseWatchToldNews    = "watch_told_news"    // {what} {to} {count}：话题攒了几条新的
	PhraseWatchToldMail    = "watch_told_mail"    // {what} {count}：来了几封信，不说内容
	PhraseWatchTopic       = "watch_topic"        // {search}
	PhraseWatchMail        = "watch_mail"         // {conditions}
	PhraseWatchMailFrom    = "watch_mail_from"    // {values}
	PhraseWatchMailSubject = "watch_mail_subject" // {values}
	PhraseWatchMailWords   = "watch_mail_words"   // {values}
	PhraseWatchQuoted      = "watch_quoted"       // {text}
	PhraseWatchOr          = "watch_or"
	PhraseWatchLetter      = "watch_letter" // {sender} {subject}
	PhraseWatchNoSubject   = "watch_no_subject"
	PhraseWatchWithheld    = "watch_withheld" // {count}

	PhraseWatchTellNow    = "watch_tell_now"
	PhraseWatchTellDaily  = "watch_tell_daily"
	PhraseWatchOnce       = "watch_once"
	PhraseWatchOngoing    = "watch_ongoing"
	PhraseWatchOn         = "watch_on"
	PhraseWatchOff        = "watch_off"
	PhraseWatchEveryHour  = "watch_every_hour"
	PhraseWatchEveryHours = "watch_every_hours"
	PhraseWatchEveryDay   = "watch_every_day"
	// 早晚的简报（internal/briefing 拼）：PhraseBriefingTitle、PhraseBriefingEmpty 后面接哪一份；PhraseBriefingSection 后面接哪一节、哪一份；
	// Colder、Warmer 后面接 _ 和哪一份（和昨天比、和今天比）
	PhraseBriefingTitle          = "briefing_title_"
	PhraseBriefingEmpty          = "briefing_empty_"
	PhraseBriefingSection        = "briefing_section_"
	PhraseBriefingClosed         = "briefing_closed"    // App 里打开看的：这一份关着
	PhraseBriefingComing         = "briefing_coming"    // {time}：还没到点
	PhraseBriefingHeading        = "briefing_heading"   // {title} {date}
	PhraseBriefingRow            = "briefing_row"       // {label} {items}：主对话里的一行
	PhraseBriefingSeparator      = "briefing_separator" // 一节里几件之间
	PhraseBriefingMore           = "briefing_more"      // {count}
	PhraseBriefingAloud          = "briefing_aloud"     // {title}：念的时候的开头
	PhraseBriefingAloudRow       = "briefing_aloud_row" // {label} {items}：念的一节
	PhraseBriefingAllDay         = "briefing_all_day"
	PhraseBriefingAt             = "briefing_at"
	PhraseBriefingUntil          = "briefing_until"
	PhraseBriefingDueToday       = "briefing_due_today"
	PhraseBriefingDueTodayBy     = "briefing_due_today_by"
	PhraseBriefingOverdue        = "briefing_overdue"
	PhraseBriefingDueTomorrow    = "briefing_due_tomorrow"
	PhraseBriefingOutside        = "briefing_outside" // 标题是别人写的时，代替标题
	PhraseBriefingUmbrella       = "briefing_umbrella"
	PhraseBriefingUmbrellaAmount = "briefing_umbrella_amount"
	PhraseBriefingColder         = "briefing_colder" // {degrees}
	PhraseBriefingWarmer         = "briefing_warmer"
	PhraseBriefingDegrees        = "briefing_degrees" // {change} {range}：冷热后面写上最高、最低温
	PhraseBriefingHighLow        = "briefing_high_low"
	PhraseBriefingHigh           = "briefing_high"
	PhraseBriefingLow            = "briefing_low"
	PhraseBriefingWeatherUnknown = "briefing_weather_unknown"
	PhraseBriefingLeft           = "briefing_left"
	PhraseBriefingUnconfirmed    = "briefing_unconfirmed"
	PhraseBriefingLeftCount      = "briefing_left_count"
	PhraseBriefingReceipts       = "briefing_receipts"
	// 记住的事要不要每次都带着
	PhraseCarryEssential = "carry_essential"
	PhraseCarryUsual     = "carry_usual"
	PhraseCarryNone      = "carry_none"
	// 要办的：没办、办完了；到期那天催的话（{items} 几件连起来，{count} 一共几件，{rest} 没念的几件；PhraseTodoNagBy 是一件有钟点的：{title} {time}）。
	// Early 的几种是前一天先说的（明天一早就到期的），PhraseTodoNagTodayAndEarly 把今天的那句、先说的那句接起来（{today} {early}）。
	// 分那天的第一次（今天要办的）和之后（还没办的），各分一件、几件、多得念不完
	PhraseTodoOpen         = "todo_open"
	PhraseTodoDone         = "todo_done"
	PhraseTodoNagTodayOne  = "todo_nag_today_one"
	PhraseTodoNagTodayMany = "todo_nag_today_many"
	PhraseTodoNagTodayMore = "todo_nag_today_more"
	PhraseTodoNagLeftOne   = "todo_nag_left_one"
	PhraseTodoNagLeftMany  = "todo_nag_left_many"
	PhraseTodoNagLeftMore  = "todo_nag_left_more"
	PhraseTodoNagBy        = "todo_nag_by"
	PhraseTodoNagSeparator = "todo_nag_separator"

	PhraseTodoNagEarly         = "todo_nag_early"
	PhraseTodoNagEarlyMore     = "todo_nag_early_more"
	PhraseTodoNagByTomorrow    = "todo_nag_by_tomorrow"
	PhraseTodoNagByMidnight    = "todo_nag_by_midnight"
	PhraseTodoNagTodayAndEarly = "todo_nag_today_and_early"
	// haro 来找主人的：{time} {text} 那时该说、家里没说成的；调查（{question}）查完了、只查了一部分、没查成（念出来，和写在主对话里是同一句）
	PhraseOutreachMissed = "outreach_missed"
	PhraseOutreachAgain  = "outreach_again" // {text}：要紧的提醒没人应，说第二遍时念的（只念，不记）
	// 他要的数据导出做好了、没做成
	PhraseExportReady  = "export_ready"
	PhraseExportFailed = "export_failed"
	// PhraseService 后面接集群里的服务说的是哪种（internal/servicealerts 的 Words 拼）：{source} {title}，几件并成一句的（_many）{source} {count} {titles}；
	// 几件之间、说不完的（{titles} {count}）、标题念不出来的；App 里看的现在怎样（{time}；几件的一行 {title} {state}）
	PhraseService         = "service_"
	PhraseResearchDone    = "research_done"
	PhraseResearchPartial = "research_partial"
	PhraseResearchFailed  = "research_failed"
	// 再查一次的查完了：{question}，{count} 和上次比变了几处；没比成的、可能不全的、没查成的
	PhraseResearchAgainChanged = "research_again_changed"
	PhraseResearchAgainSame    = "research_again_same"
	PhraseResearchAgainDone    = "research_again_done"
	PhraseResearchAgainPartial = "research_again_partial"
	PhraseResearchAgainFailed  = "research_again_failed"
	// PhraseExpenseCategory 后面接账目固定分类的键；已删的分类、没分类的也在这里
	PhraseExpenseCategory = "expense_category."

	// 记账提醒、固定支出（internal/ledgercare 拼；占位的名字见 phrases.json）
	PhraseLedgerUncategorized = "ledger_uncategorized"
	PhraseLedgerOver          = "ledger_over"
	PhraseLedgerOverTotal     = "ledger_over_total"
	PhraseLedgerCompared      = "ledger_compared"
	PhraseLedgerComparedTotal = "ledger_compared_total"
	PhraseLedgerMissing       = "ledger_missing"
	PhraseLedgerAboutUsual    = "ledger_about_usual"
	PhraseLedgerLessByNow     = "ledger_less_by_now"          // {difference}：这个月的，比平时到这一天
	PhraseLedgerMoreByNow     = "ledger_more_by_now"          // {difference}
	PhraseLedgerLessUsual     = "ledger_less_than_usual"      // {difference}：过完的月份，比平时一整个月
	PhraseLedgerMoreUsual     = "ledger_more_than_usual"      // {difference}
	PhraseLedgerBiggestFew    = "ledger_biggest_few"          // {items}
	PhraseLedgerItemOn        = "ledger_item_on"              // {day} {amount}：不写店名的
	PhraseLedgerUnrecorded    = "ledger_unrecorded"           // {items}
	PhraseLedgerMissedDays    = "ledger_unrecorded_days"      // {what} {days}
	PhraseLedgerMissedMore    = "ledger_unrecorded_more"      // {what} {days} {count}
	PhraseLedgerMonthly       = "ledger_monthly"              // {total}
	PhraseLedgerMonthlyVaries = "ledger_monthly_varying"      // {total} {count}
	PhraseLedgerOnlyVarying   = "ledger_monthly_only_varying" // {count}
	PhraseLedgerMonthlyRest   = "ledger_monthly_rest"         // {count}：合计旁边写的
	PhraseLedgerMonthlyVary   = "ledger_monthly_vary"         // {count}：没有合计时
	PhraseLedgerBudgetNear    = "ledger_budget_near"
	PhraseLedgerBudgetUsed    = "ledger_budget_used"
	PhraseLedgerBudgetNote    = "ledger_budget_note"
	PhraseLedgerBudgetOver    = "ledger_budget_over"
	PhraseLedgerMonth         = "ledger_month"
	PhraseLedgerStatement     = "ledger_statement"
	PhraseLedgerMore          = "ledger_more"
	PhraseLedgerLess          = "ledger_less"
	PhraseLedgerSame          = "ledger_same"
	PhraseLedgerItem          = "ledger_item"
	PhraseLedgerTop           = "ledger_top"
	PhraseLedgerBiggest       = "ledger_biggest"
	PhraseLedgerFixed         = "ledger_fixed"
	PhraseLedgerReady         = "ledger_ready"
	PhraseLedgerReceipts      = "ledger_receipts"
	PhraseLedgerHabit         = "ledger_habit"
	PhraseLedgerHabitUnnamed  = "ledger_habit_unnamed"
	PhraseLedgerHabits        = "ledger_habits"         // {count} {names}
	PhraseLedgerHabitsUnnamed = "ledger_habits_unnamed" // {count}
	PhraseLedgerHabitDays     = "ledger_habit_days"
	PhraseFixedVaries         = "fixed_varies"
	PhraseFixedOn             = "fixed_on"
	PhraseFixedNone           = "fixed_none"
	PhraseFixedNextRecords    = "fixed_next_records"
	PhraseFixedNextAsks       = "fixed_next_asks"
	PhraseFixedNextSaid       = "fixed_next_said" // {day} {amount}
	PhraseFixedAsking         = "fixed_asking"
	PhraseFixedTwoMonths      = "fixed_two_months"
	PhraseFixedThreeMonths    = "fixed_three_months"
	PhraseFixedHalfYear       = "fixed_half_year"
	PhraseFixedTwoWeeks       = "fixed_two_weeks"
	PhraseFixedMonthEnd       = "fixed_month_end"
)

const (
	phraseItemScope = "item_scope_" // 后面接 ActionItem.Scope
	phraseItemField = "item_field_" // 后面接 itemFields 里的一个
	phraseRepeat    = "repeat_"     // 后面接 RepeatUnit
	phraseWeekday   = "weekday_"    // 后面接 time.Weekday（0 = 周日）
)

var phraseKeys = []string{PhraseOverMonthlyBudget, PhraseOverResearchDaily, PhraseOverWatchDaily, PhraseOverSearchDaily, PhraseSearchUnusable, PhraseReadUnusable, PhraseHardDoneBefore,
	PhraseLedgerUnavailable, PhraseRefused, PhraseNoAnswer, PhraseNoAnswerTooLong, PhraseNoAnswerDone, PhraseThinkingTimeout, PhraseModelUnavailable, PhraseModelRefused, PhraseAnswerFailed,
	PhraseOutreachMissed, PhraseOutreachAgain, PhraseExportReady, PhraseExportFailed, PhraseResearchDone, PhraseResearchPartial, PhraseResearchFailed,
	PhraseResearchAgainChanged, PhraseResearchAgainSame, PhraseResearchAgainDone, PhraseResearchAgainPartial, PhraseResearchAgainFailed,
	PhraseOverMonthlyBudgetRaisable, PhraseConfirmCapRaise,
	PhraseMonthlyCapRaised, PhraseCalendarAlertAhead, PhraseCalendarAlertStarted, PhraseCalendarAlertToday, PhraseCalendarAlertTomorrow,
	PhraseCalendarAlertInTwoDays, PhraseCalendarAlertInDays, PhraseSpanDay, PhraseSpanDays, PhraseSpanHour, PhraseSpanHours, PhraseSpanMinute,
	PhraseSpanMinutes, PhraseSpanPair, PhraseOverAccountMonthly, PhraseOverHardMonthly,
	PhraseHardAdminOnly, PhraseHardClosed, PhraseHardUnavailable, PhraseHardThinkingTimeout, PhraseHardNoAnswer, PhraseOverMonthlyInHard, PhraseHardSwitchCost,
	PhraseSpendingEstimated, PhraseCardConfirm, PhraseCardCancel, PhraseConnectorReauthorize, PhraseTerminalNotPaired, toolLabelFallback,
	PhraseConfirmAction, PhraseConfirmActions, PhraseConfirmInApp, PhraseCapRaiseInApp, PhraseCapRaiseOnCard, PhraseItemDate, PhraseItemDateYear, PhraseItemAmount, PhraseItemScopeThis, PhraseItemScopeFuture,
	PhraseItemScopeAll, PhraseItemService, PhraseItemServiceTool, PhraseItemArgument, PhraseItemCut, PhraseItemComma, PhraseItemSeparator,
	PhraseItemBecomes, PhraseItemCleared, PhraseItemCount, PhraseItemEdited, PhraseListComma, PhraseRepeatNever, PhraseRepeatWeeklyOn, PhraseRepeatCount, PhraseRepeatUntil,
	PhraseRepeatMonthDays, PhraseRepeatMonthDay, PhraseRepeatMonthLast, PhraseLedgerBiggestFew, PhraseLedgerItemOn, PhraseLedgerUnrecorded, PhraseLedgerMissedDays, PhraseLedgerMissedMore,
	PhraseLedgerMonthly, PhraseLedgerMonthlyVaries, PhraseLedgerOnlyVarying, PhraseLedgerMonthlyRest, PhraseLedgerMonthlyVary, PhraseFixedNextSaid,
	PhraseNoAlert, PhraseAlertAtStart, PhraseAlertBefore, PhraseAlertSameDay, PhraseAlertDayBefore, PhraseAlertDaysBefore,
	PhraseImportant, PhraseNotImportant, PhraseReachRoute + "speak", PhraseReachRoute + "chime", PhraseReachRoute + "app", PhraseQuietNone, PhraseBriefingOff,
	PhraseBriefingHeading, PhraseBriefingRow, PhraseBriefingSeparator, PhraseBriefingMore, PhraseBriefingAloud, PhraseBriefingAloudRow, PhraseBriefingAllDay,
	PhraseBriefingAt, PhraseBriefingUntil, PhraseBriefingDueToday, PhraseBriefingDueTodayBy, PhraseBriefingOverdue, PhraseBriefingDueTomorrow, PhraseBriefingOutside,
	PhraseBriefingUmbrella, PhraseBriefingUmbrellaAmount, PhraseBriefingDegrees, PhraseBriefingHighLow, PhraseBriefingHigh, PhraseBriefingLow, PhraseBriefingWeatherUnknown,
	PhraseWatchNoneMet, PhraseWatchFact, PhraseWatchDay, PhraseWatchHome, PhraseWatchAny, PhraseWatchAll, PhraseWatchWeather, PhraseWatchTellNow, PhraseWatchTellDaily,
	PhraseLedgerUncategorized, PhraseLedgerOver, PhraseLedgerOverTotal, PhraseLedgerCompared, PhraseLedgerComparedTotal, PhraseLedgerMissing, PhraseLedgerAboutUsual, PhraseLedgerLessByNow, PhraseLedgerMoreByNow, PhraseLedgerLessUsual, PhraseLedgerMoreUsual, PhraseLedgerBudgetNear, PhraseLedgerBudgetUsed, PhraseLedgerBudgetNote, PhraseLedgerBudgetOver, PhraseLedgerMonth, PhraseLedgerStatement, PhraseLedgerMore, PhraseLedgerLess, PhraseLedgerSame,
	PhraseLedgerItem, PhraseLedgerTop, PhraseLedgerBiggest, PhraseLedgerFixed, PhraseLedgerReady, PhraseLedgerReceipts, PhraseLedgerHabit, PhraseLedgerHabitUnnamed, PhraseLedgerHabits, PhraseLedgerHabitsUnnamed, PhraseLedgerHabitDays, PhraseFixedVaries, PhraseFixedNextRecords, PhraseFixedNextAsks, PhraseFixedAsking, PhraseFixedTwoMonths, PhraseFixedThreeMonths, PhraseFixedHalfYear, PhraseFixedTwoWeeks, PhraseFixedMonthEnd,
	PhraseFixedOn, PhraseFixedNone, PhraseWatchOnce, PhraseWatchOngoing, PhraseWatchOn, PhraseWatchOff, PhraseWatchEveryHour, PhraseWatchEveryHours, PhraseWatchEveryDay, PhraseWatchStopped + "expired", PhraseWatchStopped + "unreadable",
	PhraseWatchStopped + "blocked", PhraseWatchToldPassed, PhraseWatchToldDone, PhraseWatchToldNews, PhraseWatchToldMail, PhraseWatchTopic, PhraseWatchMail, PhraseWatchMailFrom, PhraseWatchMailSubject, PhraseWatchMailWords,
	PhraseWatchQuoted, PhraseWatchOr, PhraseWatchLetter, PhraseWatchNoSubject, PhraseWatchWithheld,
	PhraseBriefingLeft, PhraseBriefingUnconfirmed, PhraseBriefingLeftCount, PhraseBriefingReceipts, PhraseBriefingClosed, PhraseBriefingComing,
	PhraseCarryEssential, PhraseCarryUsual, PhraseCarryNone, PhraseTodoOpen, PhraseTodoDone, PhraseTodoNagTodayOne, PhraseTodoNagTodayMany,
	PhraseTodoNagTodayMore, PhraseTodoNagLeftOne, PhraseTodoNagLeftMany, PhraseTodoNagLeftMore, PhraseTodoNagBy, PhraseTodoNagSeparator,
	PhraseTodoNagEarly, PhraseTodoNagEarlyMore, PhraseTodoNagByTomorrow, PhraseTodoNagByMidnight, PhraseTodoNagTodayAndEarly}

// numberedPhraseKeys 是名字由别的清单决定的那些：每一项的名字、重复的单位、星期。
func numberedPhraseKeys() []string {
	var keys []string
	for _, edition := range []string{"morning", "evening"} { // internal/outreach 的 Edition
		keys = append(keys, PhraseBriefingTitle+edition, PhraseBriefingEmpty+edition, PhraseBriefingColder+"_"+edition, PhraseBriefingWarmer+"_"+edition)
		for _, section := range []string{"schedule", "todos", "weather", "overnight", "receipts", "ledger"} { // internal/briefing 的 SectionKind
			keys = append(keys, PhraseBriefingSection+section+"_"+edition)
		}
	}
	for _, saying := range []string{"problem", "minor", "worse", "again", "recovered", "passed"} { // internal/servicealerts 的 sayings
		keys = append(keys, PhraseService+saying, PhraseService+saying+"_many")
	}
	for _, rest := range []string{"separator", "more", "unreadable", "state_of", "state_open", "state_recovered"} {
		keys = append(keys, PhraseService+rest)
	}
	for _, change := range []string{"value", "entries", "met", "unmet"} { // internal/watches 的 Change
		keys = append(keys, PhraseWatchTold+change, PhraseWatchLabel+change)
	}
	for _, metric := range []string{"rain_chance", "rain_mm", "high", "low"} { // internal/watches 的 Metric
		keys = append(keys, PhraseWatchMetric+metric, PhraseWatchNumber+metric)
	}
	for _, compare := range []string{"below", "at_most", "at_least", "above"} { // internal/watches 的 Compare
		keys = append(keys, PhraseWatchCompare+compare)
	}
	for _, field := range itemFields {
		keys = append(keys, phraseItemField+field)
	}
	for _, unit := range []RepeatUnit{RepeatDaily, RepeatWeekly, RepeatMonthly, RepeatYearly, RepeatCustom} {
		keys = append(keys, phraseRepeat+string(unit))
		if unit != RepeatCustom {
			keys = append(keys, phraseRepeatEvery+string(unit))
		}
	}
	for day := range 7 {
		keys = append(keys, phraseWeekday+strconv.Itoa(day))
	}
	return keys
}

// Phrases 是每种语言的固定的话：语种（识别给的，例如 zh、ja、en）→ 键 → 话。Default 是没有这种语言时用的。
type Phrases struct {
	Default   string                       `json:"default"`
	Languages map[string]map[string]string `json:"languages"`
	// Money 是每种语言里金额怎么念：币种代码 → 写法（{amount} 换成数值）；"*" 是没列出的币种（{currency} 换成代码）。
	// 话里写 {名字:money} 的地方按它念，币种取 values 里的 PhraseCurrency。
	Money map[string]map[string]string `json:"money"`
	// Now 是现在几点，用来判断一个日子是不是今年的（不是今年的写上年份）；nil = time.Now（测试用）。
	Now func() time.Time `json:"-"`
}

func (p Phrases) now() time.Time {
	if p.Now == nil {
		return time.Now()
	}
	return p.Now()
}

// PhraseCurrency 是 values 里放币种代码（ISO 4217）的名字：话里 {名字:money} 的金额都按这个币种念。
const PhraseCurrency = "currency"

// moneyAnyCurrency 是 Money 里「没列出的币种」那一项。
const moneyAnyCurrency = "*"

//go:embed phrases.json
var builtinPhrases []byte

// LoadPhrases 读固定的话：path 为空用程序里带的那份。每种语言都要有全部的键，默认语言要在里面。
func LoadPhrases(path string) (Phrases, error) {
	data := builtinPhrases
	if path != "" {
		var err error
		if data, err = os.ReadFile(path); err != nil {
			return Phrases{}, fmt.Errorf("读取固定的话: %w", err)
		}
	}
	var phrases Phrases
	if err := json.Unmarshal(data, &phrases); err != nil {
		return Phrases{}, fmt.Errorf("解析固定的话 %s: %w", path, err)
	}
	if _, ok := phrases.Languages[phrases.Default]; !ok {
		return Phrases{}, fmt.Errorf("固定的话 %s：默认语言 %q 不在 languages 里", path, phrases.Default)
	}
	for language, texts := range phrases.Languages {
		for _, key := range slices.Concat(phraseKeys, numberedPhraseKeys()) {
			if strings.TrimSpace(texts[key]) == "" {
				return Phrases{}, fmt.Errorf("固定的话 %s：%s 缺少 %s", path, language, key)
			}
		}
		if !strings.Contains(phrases.Money[language][moneyAnyCurrency], "{amount}") {
			return Phrases{}, fmt.Errorf("固定的话 %s：money 里 %s 缺少 %q（没列出的币种怎么念，要有 {amount}）", path, language, moneyAnyCurrency)
		}
	}
	return phrases, nil
}

// builtin 是程序里带的那份（测试、没配置时用）；它读不出来就是程序写错了。
func builtinPhrasesOrPanic() Phrases {
	phrases, err := LoadPhrases("")
	if err != nil {
		panic(err)
	}
	return phrases
}

// Say 取 language 的 key 那句，填上 values；没有这种语言用默认语言。
func (p Phrases) Say(language, key string, values map[string]string) string {
	if _, ok := p.Languages[language]; !ok {
		language = p.Default
	}
	text := p.moneyPlaceholders(language, p.Languages[language][key], values)
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		text = strings.ReplaceAll(text, "{"+name+"}", values[name])
	}
	return text
}

// MoneyText 是一个金额给人看的写法（「37 日元」），四舍五入到整数。
func (p Phrases) MoneyText(language string, amount money.Amount) string {
	return p.moneyPlaceholders(language, "{amount:money}", map[string]string{"amount": amount.Rounded(), PhraseCurrency: amount.Currency})
}

// moneyPlaceholders 把话里的 {名字:money} 换成这种语言写的金额（数值取 values[名字]，币种取 values[PhraseCurrency]），整数部分带千位逗号；
// 念出来时由语音合成那一层去掉逗号（internal/speech 的 ungrouped）。
func (p Phrases) moneyPlaceholders(language, text string, values map[string]string) string {
	formats := p.Money[language]
	code := values[PhraseCurrency]
	format, ok := formats[code]
	if !ok {
		format = strings.ReplaceAll(formats[moneyAnyCurrency], "{currency}", code)
	}
	for name, value := range values {
		text = strings.ReplaceAll(text, "{"+name+":money}", strings.ReplaceAll(format, "{amount}", money.Grouped(value)))
	}
	return text
}
