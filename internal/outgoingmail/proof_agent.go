package outgoingmail

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// proofTool 是代理「核对邮件」交回结果用的工具（正文里用 {{.Tool}} 引用）。
const proofTool = "report_mail_check"

// ProofPromptValues 是代理「核对邮件」正文里引用的值。
func ProofPromptValues() map[string]any { return map[string]any{"Tool": proofTool} }

type proofInput struct {
	Unsaid  []string    `json:"unsaid" jsonschema:"主人没说过的事，一处一项，照抄信里的原话（只抄那半句、一句，不要整段）；没有就给空的"`
	Blanks  []string    `json:"blanks" jsonschema:"留着等人填的空，一处一项，照抄信里的原样；没有就给空的"`
	Dates   []dateItem  `json:"dates" jsonschema:"信里每一处写着星期几的日期，对的、错的都列；没有就给空的"`
	Clashes []clashItem `json:"clashes" jsonschema:"信里自己前后对不上的时间、日期，一处一项；没有就给空的"`
}

type dateItem struct {
	Quote   string `json:"quote" jsonschema:"信里的原话，日期和星期几都在里面，例如「1月10日（土）」"`
	Date    string `json:"date" jsonschema:"那是哪一天，写成 2027-01-10：没写年份的，取离今天最近、说得通的那一天"`
	Weekday string `json:"weekday" jsonschema:"信里写的是星期几（照信里写的，不要改对）：Mon、Tue、Wed、Thu、Fri、Sat、Sun"`
}

type clashItem struct {
	One   string `json:"one" jsonschema:"其中一处的原话"`
	Other string `json:"other" jsonschema:"和它对不上的另一处的原话"`
}

var proofSpec = brain.ToolSpec{Name: proofTool, Parameters: brain.ParametersFor[proofInput](), Description: "交回核对的结果。看完一定要调用一次，什么都没有的几项给空的。"}

// AgentProofreader 用代理「核对邮件」实现 Proofreader。
type AgentProofreader struct{ Agent brain.Agent }

// Proofread 实现 Proofreader。对话、原信、草稿都放在各自的标签里，写明是资料。
func (a AgentProofreader) Proofread(ctx context.Context, proof Proof) (Findings, error) {
	input, err := brain.AskTool[proofInput](ctx, a.Agent.Model, []brain.ChatMessage{{Role: brain.RoleSystem, Text: a.Agent.Instructions}, {Role: brain.RoleUser, Text: proofRequest(proof)}}, proofSpec)
	if err != nil {
		return Findings{}, err
	}
	found := Findings{Unsaid: input.Unsaid, Blanks: input.Blanks}
	for _, item := range input.Dates {
		date, err := time.Parse(time.DateOnly, strings.TrimSpace(item.Date))
		if weekday, ok := weekdayOf(item.Weekday); ok && err == nil { // 写不对的当没说
			found.Weekdays = append(found.Weekdays, WeekdayClaim{Quote: item.Quote, Date: date, Written: weekday})
		}
	}
	for _, item := range input.Clashes {
		found.Clashes = append(found.Clashes, Clash(item))
	}
	return found, nil
}

func proofRequest(proof Proof) string {
	var text strings.Builder
	fmt.Fprintf(&text, "今天是 %s（%s）。前后两个月每天是星期几：\n%s\n", proof.Now.Format(time.DateOnly), shortDay(proof.Now.Weekday()), weekdayTable(proof.Now))
	if proof.ByOwner {
		text.WriteString("这一版是主人自己改的字：unsaid 给空的，只看别的几项。\n")
	} else {
		text.WriteString("主人和 haro 在这条对话里说的：\n<对话>\n")
		for _, line := range proof.Talk {
			who := "haro"
			if line.ByOwner {
				who = "主人"
			}
			text.WriteString(who + "：" + line.Text + "\n")
		}
		text.WriteString("</对话>\n")
		if proof.Previous != "" {
			text.WriteString("上一版，主人看过了，里面的事当他说过的：\n<上一版>\n" + proof.Previous + "\n</上一版>\n")
			if len(proof.PreviousUnsaid) > 0 {
				text.WriteString("上一版里这几处标过「主人没说过」，还没当他说过：\n- " + strings.Join(proof.PreviousUnsaid, "\n- ") + "\n")
			}
		}
	}
	if proof.Reply != nil {
		text.WriteString("这是一封回信，主题照的原信")
		if from := proof.Reply.From; from != nil && from.Name != "" {
			text.WriteString("，原信是 " + from.Name + " 写的")
		}
		text.WriteString("。\n")
	}
	return text.String() + "要核对的：\n<主题>\n" + proof.Subject + "\n</主题>\n<正文>\n" + proof.Body + "\n</正文>"
}

// weekdayTable 列出 now 前后两个月每天是星期几，一个月一行。
func weekdayTable(now time.Time) string {
	var table strings.Builder
	first := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.UTC)
	for day, end := first.AddDate(0, -2, 0), first.AddDate(0, 2, 0); !day.After(end); day = day.AddDate(0, 0, 1) {
		if table.Len() == 0 || day.Day() == 1 {
			if table.Len() > 0 {
				table.WriteString("\n")
			}
			table.WriteString(day.Format("2006-01") + "：")
		}
		fmt.Fprintf(&table, " %d%s", day.Day(), shortDay(day.Weekday()))
	}
	return table.String()
}

// shortDay 是星期几写给代理看的写法（Mon……Sun）；weekdayOf 反过来认。
func shortDay(day time.Weekday) string { return day.String()[:3] }

func weekdayOf(text string) (time.Weekday, bool) {
	for day := time.Sunday; day <= time.Saturday; day++ {
		if strings.EqualFold(strings.TrimSpace(text), shortDay(day)) || strings.EqualFold(strings.TrimSpace(text), day.String()) {
			return day, true
		}
	}
	return 0, false
}

// maxTalkRunes 是给代理看的对话最多几个字：太长时只留最近的。定值
const maxTalkRunes = 12_000

// RecentTalk 是 lines 里最近的一段，一共不超过 maxTalkRunes 个字。
func RecentTalk(lines []Line) []Line {
	left := maxTalkRunes
	for i, line := range slices.Backward(lines) {
		if left -= len([]rune(line.Text)); left < 0 {
			return lines[i+1:]
		}
	}
	return lines
}
