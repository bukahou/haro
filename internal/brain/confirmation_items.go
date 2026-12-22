package brain

import (
	"cmp"
	"encoding/json"
	"fmt"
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
)

// ActionItem 是一次要确认的操作要动的一条。
type ActionItem struct {
	Kind   ActionItemKind `json:"kind,omitempty"`
	Label  string         `json:"label,omitempty"` // 标题：日程、店的名字，提醒的话，记住的内容
	At     time.Time      `json:"at,omitzero"`     // 什么时候；全天的只看日期
	AllDay bool           `json:"all_day,omitempty"`
	Scope  string         `json:"scope,omitempty"` // 重复的动到哪：this / future / all；不重复的为空
	Amount money.Amount   `json:"amount,omitzero"`
	Detail string         `json:"detail,omitempty"`
}

// sameItems 判断两次取出来的是不是同样的内容（时间按同一刻比，和时区的写法无关）。
func sameItems(a, b []ActionItem) bool {
	return slices.EqualFunc(a, b, func(x, y ActionItem) bool {
		if !x.At.Truncate(time.Second).Equal(y.At.Truncate(time.Second)) {
			return false
		}
		x.At, y.At = time.Time{}, time.Time{}
		return x == y
	})
}

// ConfirmationItem 是给主人看的一条（写成字的）。
type ConfirmationItem struct{ Label, Detail string }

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
	}
	var details []string
	if !item.At.IsZero() {
		details = append(details, p.itemTime(language, item.At, item.AllDay))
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
	return text + " " + at.Format("15:04")
}

// plainLine 让一段可能是别人写的文字只占一行：换行、控制字、看不见的字（改变显示方向的也是）换成空格或去掉，
// 「」换成『』（念的时候整段放在「」里，它自己跳不出来），超过 limit 个字的截短、写明一共多少字。
func (p Phrases) plainLine(language, text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '「':
			return '『'
		case r == '」':
			return '』'
		case unicode.IsSpace(r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r), unicode.Is(unicode.Cc, r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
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

// ConfirmationLabel 是确认卡片上一行写清的「要做什么」：工具说明和动哪几条；内容清掉了的只有工具说明。
func (p Phrases) ConfirmationLabel(language, tool string, items []ActionItem) string {
	action := p.ToolLabel(language, ToolCall{Name: tool}, "")
	if len(items) == 0 {
		return action
	}
	return p.Say(language, PhraseConfirmLabel, map[string]string{"action": action, "items": p.itemsLine(language, items)})
}

// itemsLine 把几条连成一行（短的写法）。
func (p Phrases) itemsLine(language string, items []ActionItem) string {
	comma := p.Say(language, PhraseItemComma, nil)
	texts := make([]string, 0, len(items))
	for _, item := range items {
		written := p.confirmationItem(language, item, spokenItemRunes)
		text := written.Label
		switch {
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
