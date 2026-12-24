package brain

import (
	"cmp"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/money"
)

// 要主人确认的操作，动的是哪几条由代码从参数和现有的数据里取（ActionItem），不靠模型转述：模型说错、被别人写的内容带偏时，
// 主人看到的、听到的照样是真正要做的。存的是数据，给主人看（App 的卡片）、念给主人听时才按语言写成字。
// 标题、备注、参数的值可能是别人写的：去掉换行和看不见的字、太长的截短（写明截了），放在「」里，冒充不了 haro 的话。

// ActionItemKind 是一条要确认的内容是什么。
type ActionItemKind string

const (
	ItemRecord   ActionItemKind = ""         // 主人自己的一条：日程、提醒、记忆、账目
	ItemService  ActionItemKind = "service"  // 用哪个外部服务（Label）的哪个工具（Detail）
	ItemArgument ActionItemKind = "argument" // 交给外部服务的一个参数：名字（Label）和值（Detail）
	ItemField    ActionItemKind = "field"    // 要改的一项：哪一项（Label，见 Field*）、改之前（Was）、改之后（Now）
)

// 要改的是哪一项（ItemField 的 Label；给主人看的名字在固定的话里，键是 item_field_ 加上它）。
const (
	FieldTitle     = "title"
	FieldSays      = "says" // 提醒到点说的话
	FieldTime      = "time"
	FieldLocation  = "location"
	FieldNotes     = "notes"
	FieldRepeat    = "repeat"
	FieldAlerts    = "alerts"
	FieldImportant = "important" // 日程、提醒要不要紧
	FieldContent   = "content"   // 记住的内容
	FieldCarry     = "carry"     // 要不要每次都带着
	FieldMerchant  = "merchant"
	FieldTotal     = "total"
	FieldTax       = "tax"
	FieldCategory  = "category"
	FieldPayment   = "payment"
	FieldItems     = "items" // 明细
	FieldImages    = "images"
	FieldDue       = "due"  // 要办的期限
	FieldDone      = "done" // 办没办
	// 怎么找主人：FieldReach 后面接哪一类（internal/outreach 的 Kind）；安静时段、临时安静；FieldBriefing 后面接哪一份简报（Edition）
	FieldReach      = "reach_"
	FieldQuietHours = "quiet_hours"
	FieldQuietUntil = "quiet_until"
	FieldBriefing   = "briefing_"
	// 盯着的：盯什么、盯哪里和条件、多久看一次、盯到什么时候、有变化怎么告诉他、在不在盯
	FieldWhat     = "what"
	FieldTarget   = "target"
	FieldEvery    = "every"
	FieldUntil    = "until"
	FieldTellNow  = "tell_now"
	FieldOnce     = "once"
	FieldWatching = "watching"
	// 固定支出
	FieldFixedName    = "fixed_name"
	FieldFixedOn      = "fixed_on"
	FieldFixedAmount  = "fixed_amount"
	FieldFixedStart   = "fixed_start"
	FieldFixedThis    = "fixed_this"    // 这次多少、这次没有
	FieldRecentTurns  = "recent_turns"  // 最近几轮别记进记忆
	FieldMonthlyTotal = "monthly_total" // 每月总额
)

// itemFields 是全部（启动时核对每种语言都有名字）。
var itemFields = []string{FieldTitle, FieldSays, FieldTime, FieldLocation, FieldNotes, FieldRepeat, FieldAlerts, FieldImportant, FieldContent, FieldCarry,
	FieldMerchant, FieldTotal, FieldTax, FieldCategory, FieldPayment, FieldItems, FieldImages, FieldDue, FieldDone,
	FieldReach + "reminder", FieldReach + "todo", FieldReach + "research", FieldReach + "briefing", FieldReach + "watch", FieldReach + "ledger", FieldReach + "service", FieldQuietHours, FieldQuietUntil,
	FieldBriefing + "morning", FieldBriefing + "evening", FieldWhat, FieldTarget, FieldEvery, FieldUntil, FieldTellNow, FieldOnce, FieldWatching, FieldFixedName, FieldFixedOn, FieldFixedAmount, FieldFixedStart, FieldFixedThis, FieldMonthlyTotal, FieldRecentTurns}

// ActionItem 是一次要确认的操作要动的一条。
type ActionItem struct {
	Kind   ActionItemKind `json:"kind,omitempty"`
	Label  string         `json:"label,omitempty"` // 标题：日程、店的名字，提醒的话，记住的内容
	At     time.Time      `json:"at,omitzero"`     // 什么时候；全天的只看日期
	End    time.Time      `json:"end,omitzero"`    // 到什么时候（全天的不含那天）；没写的只有一个时刻
	AllDay bool           `json:"all_day,omitempty"`
	Scope  string         `json:"scope,omitempty"` // 重复的动到哪：this / future / all；不重复的为空
	Amount money.Amount   `json:"amount,omitzero"`
	Detail string         `json:"detail,omitempty"`
	// Was、Now 是 ItemField 的改之前、改之后
	Was ItemValue `json:"was,omitzero"`
	Now ItemValue `json:"now,omitzero"`
	// FromOutside：这一条标着字是看得到别人写的内容时写下的。只在动手之前的核对里用（要问主人时内容也交给模型，见 askFirst），不存
	FromOutside bool `json:"-"`
}

// sameItems 判断两次取出来的是不是同样的内容（时间按同一刻比，和时区的写法无关）。
func sameItems(a, b []ActionItem) bool {
	return slices.EqualFunc(a, b, func(x, y ActionItem) bool {
		if !x.At.Truncate(time.Second).Equal(y.At.Truncate(time.Second)) || !x.End.Truncate(time.Second).Equal(y.End.Truncate(time.Second)) {
			return false
		}
		x.At, y.At, x.End, y.End = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		x.FromOutside, y.FromOutside = false, false // 存下的没有
		return reflect.DeepEqual(x, y)
	})
}

// recordsIn 是要动的几样东西（不含一次调用的参数、要改成什么）。
func recordsIn(items []ActionItem) []ActionItem {
	return slices.DeleteFunc(slices.Clone(items), func(item ActionItem) bool { return item.Kind != ItemRecord })
}

// CountRecords 是要动的有几样东西。
func CountRecords(items []ActionItem) int { return len(recordsIn(items)) }

// ConfirmationItem 是给主人看的一条（写成字的）。Before、After 只有要改的一项（ItemField）才有，空 = 没有。
type ConfirmationItem struct{ Label, Detail, Before, After string }

// Text 把一条写成一行（交给模型的）。
func (i ConfirmationItem) Text() string {
	switch {
	case i.Before != "" || i.After != "":
		return i.Label + "：" + i.Before + " → " + i.After
	case i.Detail != "":
		return i.Label + "：" + i.Detail
	}
	return i.Label
}

// 一段文字最多给主人看、念多少字：卡片上看得完大半页，念出来的要短。定值
const (
	shownItemRunes  = 300
	spokenItemRunes = 60
)

// ConfirmationItems 把要动的几条写成 language 的字（App 的确认卡片用）。
func (p Phrases) ConfirmationItems(language string, items []ActionItem) []ConfirmationItem {
	out := make([]ConfirmationItem, 0, len(items))
	for _, item := range items {
		out = append(out, p.confirmationItem(language, item, shownItemRunes))
	}
	return out
}

func (p Phrases) confirmationItem(language string, item ActionItem, limit int) ConfirmationItem {
	label, detail := p.plainLine(language, item.Label, limit), p.plainLine(language, item.Detail, limit)
	switch item.Kind {
	case ItemService:
		return ConfirmationItem{Label: p.Say(language, PhraseItemService, map[string]string{"service": label}),
			Detail: p.Say(language, PhraseItemServiceTool, map[string]string{"tool": detail})}
	case ItemArgument:
		return ConfirmationItem{Label: p.Say(language, PhraseItemArgument, map[string]string{"name": label}), Detail: detail}
	case ItemField:
		return ConfirmationItem{Label: p.Say(language, phraseItemField+item.Label, nil), Before: p.valueText(language, item.Was, limit),
			After: p.valueText(language, item.Now, limit)}
	}
	var details []string
	if !item.At.IsZero() {
		end := item.End
		if end.IsZero() && item.AllDay {
			end = item.At.AddDate(0, 0, 1)
		}
		details = append(details, p.TimeText(language, item.At, end, item.AllDay))
	}
	if item.Scope != "" {
		details = append(details, p.Say(language, phraseItemScope+item.Scope, nil))
	}
	if item.Amount.Currency != "" {
		details = append(details, p.Say(language, PhraseItemAmount, map[string]string{"amount": item.Amount.Rounded(), PhraseCurrency: item.Amount.Currency}))
	}
	if detail != "" {
		details = append(details, detail)
	}
	if label == "" && len(details) > 0 { // 没有标题的（提高上限只有金额）
		label, details = details[0], details[1:]
	}
	return ConfirmationItem{Label: label, Detail: strings.Join(details, p.Say(language, PhraseItemComma, nil))}
}

// itemTime 是一条的时间：全天的只有日期（照存的那一天，不换时区）；今年的不写年份。
func (p Phrases) itemTime(language string, at time.Time, allDay bool) string {
	if !allDay {
		at = at.Local()
	}
	key := PhraseItemDate
	if at.Year() != time.Now().Year() {
		key = PhraseItemDateYear
	}
	text := p.Say(language, key, map[string]string{"year": strconv.Itoa(at.Year()), "month": strconv.Itoa(int(at.Month())), "day": strconv.Itoa(at.Day())})
	if allDay {
		return text
	}
	return text + " " + at.Format(clockLayout)
}

// VisibleLine 让一段可能是别人写的文字只占一行：换行、控制字换成空格，看不见的字（改变显示方向的也是）去掉。
func VisibleLine(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r), unicode.Is(unicode.Cc, r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, text)
	return strings.Join(strings.Fields(text), " ")
}

// quotesInside 把「」换成『』：念的时候整段放在「」里，它自己跳不出来。
var quotesInside = strings.NewReplacer("「", "『", "」", "』")

// plainLine 是给主人看、念的一段可能是别人写的文字：只占一行（VisibleLine），超过 limit 个字的截短、写明一共多少字。
func (p Phrases) plainLine(language, text string, limit int) string {
	text = quotesInside.Replace(VisibleLine(text))
	total := utf8.RuneCountInString(text)
	if total <= limit {
		return text
	}
	return p.Say(language, PhraseItemCut, map[string]string{"text": string([]rune(text)[:limit]), "total": strconv.Itoa(total)})
}

// confirmationQuestion 是念给主人听的一次要确认的操作：做什么、动哪几条、要不要做。
func (p Phrases) confirmationQuestion(language, tool string, items []ActionItem) string {
	if tool == RaiseMonthlyCapTool && len(items) == 1 {
		return p.Say(language, PhraseConfirmCapRaise, map[string]string{"raise": items[0].Amount.Rounded(), PhraseCurrency: items[0].Amount.Currency})
	}
	oneCall := slices.ContainsFunc(items, func(item ActionItem) bool { return item.Kind != ItemRecord }) // 一次调用和它的参数，不是几条东西
	key := PhraseConfirmAction
	if len(items) > 1 && !oneCall {
		key = PhraseConfirmActions
	}
	return p.Say(language, key, map[string]string{"action": p.ToolLabel(language, ToolCall{Name: tool}, ""),
		"count": strconv.Itoa(len(items)), "items": p.itemsLine(language, items)})
}

// confirmInApp 告诉主人这件事要他自己在 App 里点。
func (p Phrases) confirmInApp(language, tool string, items []ActionItem) string {
	if tool == RaiseMonthlyCapTool && len(items) == 1 {
		return p.Say(language, PhraseCapRaiseInApp, map[string]string{"raise": items[0].Amount.Rounded(), PhraseCurrency: items[0].Amount.Currency})
	}
	return p.Say(language, PhraseConfirmInApp, map[string]string{"action": p.ToolLabel(language, ToolCall{Name: tool}, ""), "items": p.itemsLine(language, items)})
}

// itemsLine 把几条连成一行（短的写法）。
func (p Phrases) itemsLine(language string, items []ActionItem) string {
	comma := p.Say(language, PhraseItemComma, nil)
	texts := make([]string, 0, len(items))
	for _, item := range items {
		written := p.confirmationItem(language, item, spokenItemRunes)
		text := written.Label
		switch {
		case item.Kind == ItemField && written.After == "":
			text = p.Say(language, PhraseItemCleared, map[string]string{"field": text})
		case item.Kind == ItemField:
			text = p.Say(language, PhraseItemBecomes, map[string]string{"field": text, "value": "「" + written.After + "」"})
		case item.Kind == ItemRecord:
			text = "「" + text + "」"
		case item.Kind == ItemArgument:
			written.Detail = "「" + written.Detail + "」"
		}
		if written.Detail != "" {
			text += comma + written.Detail
		}
		texts = append(texts, text)
	}
	return strings.Join(texts, p.Say(language, PhraseItemSeparator, nil))
}

// CallItems 是照参数写出一次调用要给主人看的：哪个外部服务的哪个工具、全部参数（按名字排，一个都不省）。
func CallItems(spec ToolSpec, arguments map[string]any) []ActionItem {
	items := []ActionItem{{Label: cmp.Or(spec.Title, spec.Name)}}
	if spec.Service != "" { // 服务自己起的标题不用：它可以写成任何话
		items[0] = ActionItem{Kind: ItemService, Label: spec.Service, Detail: spec.ServiceTool}
	}
	names := make([]string, 0, len(arguments))
	for name := range arguments {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		items = append(items, ActionItem{Kind: ItemArgument, Label: name, Detail: argumentText(arguments[name])})
	}
	return items
}

// argumentText 是一个参数的值：文字照原样，别的写成 JSON。
func argumentText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(data)
}
