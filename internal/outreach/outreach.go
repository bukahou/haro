// Package outreach 是「haro 来找主人」的一处决定：提醒到点、要办的到期没办、调查查完了、早晚的简报、盯着的有变化，走哪条路告诉他只在这里定。
//
// 别处只说「有一件这一类的事要告诉这个人」（brain.Announcement，写明是哪一类、同一次的编号），这里按下面的先后定：
//
//	这一件单独说过的（调查的「查完马上告诉我」）→ 主人给这一类定的（Settings）→ 这一类的默认
//
// 名下没有终端的账号、安静时段里（自己定的提醒除外），家里都不出声。不管走哪条路，主对话里恰好留一轮（brain.ConversationBook.PutOutreach）。
//
// 什么时候该说、没说成隔多久再试、说过了记在哪，还是各处自己管（internal/reminders 的调度、internal/research 的任务账本）：这里交回结果，
// 它们照结果记。没有调度的（调查）用 Tell：一直试到告诉成了。
package outreach

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// Kind 是为什么找他。
type Kind string

const (
	KindReminder Kind = "reminder" // 自己定的提醒、日程带的提醒
	KindTodo     Kind = "todo"     // 要办的到期没办
	KindResearch Kind = "research" // 后台调查查完了（没查成的也算）
	KindBriefing Kind = "briefing" // 早晚的简报（internal/briefing）
	KindWatch    Kind = "watch"    // 盯着的有变化、停下来了（internal/watches）
	KindLedger   Kind = "ledger"   // 记账：花多了、上月小结、小票快到期……（internal/ledgercare）
	// KindService：集群里的服务说出事了、恢复了（internal/servicealerts）。走哪条路管的是严重的那种，不严重的总是只放 App（交来时就定了 RouteApp）
	KindService Kind = "service"
	// KindExport：他要的数据导出做好了、没做成（internal/dataexport）。总是只放 App（交来时就定了 RouteApp），不在 kindRules 里：设置里没有这一类
	KindExport Kind = "export"
)

// Route 是走哪条路。
type Route string

const (
	RouteSpeak Route = "speak" // 终端说出来
	RouteChime Route = "chime" // 终端响一声
	RouteApp   Route = "app"   // 家里不出声，只放进主对话
)

// Routes 是能选的几条路，照给主人看的顺序。每一类都能选。
var Routes = []Route{RouteSpeak, RouteChime, RouteApp}

// kindRule 是一类的规矩。
type kindRule struct {
	kind     Kind
	fallback Route // 主人没定过时走哪条路
	// ringsAtNight：安静时段里照样出声。只有主人自己定的提醒：几点响是他自己选的
	ringsAtNight bool
	// saidThoughOwnerOnly：只能跟本人说的（brain.Announcement.OwnerOnly）也念得出来：念的只是大意，要不要念他自己选；之后问起来还是只跟本人说
	saidThoughOwnerOnly bool
	// offeredTo：只有一部分账号有（Settings.OfferTo 说哪些），没说过的都没有
	offeredTo bool
}

// kindRules 是每一类的规矩，照给主人看的顺序。加一类 = 在这里加一行，契约的 OutreachKind 加一个值，texts.json 写好名字。
var kindRules = []kindRule{
	{kind: KindReminder, fallback: RouteSpeak, ringsAtNight: true},
	{kind: KindTodo, fallback: RouteSpeak},
	{kind: KindResearch, fallback: RouteChime},
	{kind: KindBriefing, fallback: RouteApp},
	{kind: KindWatch, fallback: RouteChime},
	{kind: KindLedger, fallback: RouteApp},
	{kind: KindService, fallback: RouteSpeak, saidThoughOwnerOnly: true, offeredTo: true},
}

// Kinds 是全部几类，照给主人看的顺序。
func Kinds() []Kind {
	kinds := make([]Kind, 0, len(kindRules))
	for _, rule := range kindRules {
		kinds = append(kinds, rule.kind)
	}
	return kinds
}

// ruleOf 是这一类的规矩；不认识的返回 false。
func ruleOf(kind Kind) (kindRule, bool) {
	i := slices.IndexFunc(kindRules, func(rule kindRule) bool { return rule.kind == kind })
	if i < 0 {
		return kindRule{}, false
	}
	return kindRules[i], true
}

// 点开去哪（契约的 OutreachTarget.screen）。
const (
	ScreenCalendarEvent = "calendar_event" // 哪条日程（提醒也是日程）
	ScreenTodos         = "todos"          // 要办的那一页；说的只有一件时带上是哪一件
	ScreenResearchTask  = "research_task"  // 哪个调查
	ScreenBriefing      = "briefing"       // 哪一份简报（Edition）
	ScreenReceipts      = "receipts"       // 等核对的小票
	ScreenWatch         = "watch"          // 盯着的哪一件
	// ScreenExpenseSummary 的编号是哪个月，说的只有一个分类时后面接上「/」和分类的键（ExpenseSummaryTarget）
	ScreenExpenseSummary = "expense_summary"
	ScreenFixedCosts     = "fixed_costs"    // 固定支出那一页
	ScreenDataExport     = "data_export"    // 导出全部数据那一页
	ScreenServiceAlerts  = "service_alerts" // 集群里的服务说的事那一页；说的只有一件时带上是哪一件
)

// Screens 是全部（顺序和契约一样）。
var Screens = []string{ScreenCalendarEvent, ScreenTodos, ScreenResearchTask, ScreenBriefing, ScreenReceipts, ScreenWatch, ScreenExpenseSummary, ScreenFixedCosts, ScreenDataExport, ScreenServiceAlerts}

// 编号：同一次找他总是同一个，由「是什么、哪一次」算出来，不另外发号 —— 再说一遍、重启以后再来一次都对得上，主对话里不会多出一轮。

// ReminderMessage 是一条日程提前 lead 的提醒、在 at 响的那一次。
func ReminderMessage(eventID string, lead time.Duration, at time.Time) *brain.Outreach {
	return &brain.Outreach{ID: "reminder-" + eventID + "-" + strconv.Itoa(int(lead/time.Second)) + "-" + strconv.FormatInt(at.Unix(), 10),
		Kind: string(KindReminder), Target: brain.OutreachTarget{Screen: ScreenCalendarEvent, ID: eventID}, Lead: lead, Due: at}
}

// TodoMessage 是 at 那一次催（几件并成一句；点开去要办的那一页，只有一件时由 brain.AnnouncementLine.TargetID 写明是哪一件）。
func TodoMessage(at time.Time) *brain.Outreach {
	return &brain.Outreach{ID: "todo-" + strconv.FormatInt(at.Unix(), 10), Kind: string(KindTodo), Target: brain.OutreachTarget{Screen: ScreenTodos}}
}

// ResearchMessage 是一个调查查完了。
func ResearchMessage(taskID int64) *brain.Outreach {
	id := strconv.FormatInt(taskID, 10)
	return &brain.Outreach{ID: "research-" + id, Kind: string(KindResearch), Target: brain.OutreachTarget{Screen: ScreenResearchTask, ID: id}}
}

// ExportMessage 是一份数据导出有了结果。
func ExportMessage(exportID string) *brain.Outreach {
	return &brain.Outreach{ID: "export-" + exportID, Kind: string(KindExport), Target: brain.OutreachTarget{Screen: ScreenDataExport}}
}

// ExpenseSummaryTarget 从 ScreenExpenseSummary 的编号里取出是哪个月（YYYY-MM）、哪个分类（空 = 不止一个、总数）。
func ExpenseSummaryTarget(id string) (month, category string) {
	month, category, _ = strings.Cut(id, "/")
	return month, category
}

// WatchMessage 是盯着的一件有变化：checkID 是哪一次看到的。
func WatchMessage(watchID, checkID int64) *brain.Outreach {
	id := strconv.FormatInt(watchID, 10)
	return &brain.Outreach{ID: "watch-" + id + "-" + strconv.FormatInt(checkID, 10), Kind: string(KindWatch), Target: brain.OutreachTarget{Screen: ScreenWatch, ID: id}}
}

// WatchCheckIn 从编号里取出是盯着的哪一件、哪一次看到的；不是 WatchMessage 的编号 ok 为 false。
func WatchCheckIn(messageID string) (watchID, checkID int64, ok bool) {
	rest, isWatch := strings.CutPrefix(messageID, "watch-")
	watch, check, both := strings.Cut(rest, "-")
	watchID, errWatch := strconv.ParseInt(watch, 10, 64)
	checkID, errCheck := strconv.ParseInt(check, 10, 64)
	return watchID, checkID, isWatch && both && errWatch == nil && errCheck == nil
}

// WatchStoppedMessage 是盯着的一件在 at 停下来了（到期、连着几次读不到）。
func WatchStoppedMessage(watchID int64, at time.Time) *brain.Outreach {
	id := strconv.FormatInt(watchID, 10)
	return &brain.Outreach{ID: "watch-" + id + "-stopped-" + strconv.FormatInt(at.Unix(), 10), Kind: string(KindWatch), Target: brain.OutreachTarget{Screen: ScreenWatch, ID: id}}
}
