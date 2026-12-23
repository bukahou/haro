package backstory

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memorytopic"
)

// saveTool 是代理交回新清单用的工具（只在这里定义一处；正文里用 {{.SaveTool}} 引用）。
const saveTool = "save_backstory"

// PromptValues 是代理「背景记录池」正文里引用的值。
func PromptValues() map[string]any {
	return map[string]any{"MaxChars": MaxRunes, "SaveTool": saveTool, "Groups": memorytopic.Guide()}
}

type saveInput struct {
	Items []savedItem `json:"items" jsonschema:"新的背景清单（后台整理的部分，全部交回；主人改过的那几条不用交）"`
}

type savedItem struct {
	Text      string  `json:"text" jsonschema:"一条背景，一句话"`
	Group     string  `json:"group,omitempty" jsonschema:"放在哪一组（正文里写的五组之一）"`
	FromItems []int   `json:"from_items,omitempty" jsonschema:"从现在清单里的哪几条来（清单里的编号）：没变的、改写的写它自己，几条合成一条的都写上；全新的不填"`
	FromTurns []int64 `json:"from_turns,omitempty" jsonschema:"新的对话里主人在哪几轮说到了它（对话里标的轮次编号）：补充了内容、又提到了一遍的都算，只有 haro 提起的不算；没有的不填"`
}

var saveSpec = brain.ToolSpec{Name: saveTool, Parameters: brain.ParametersFor[saveInput](),
	Description: "交回整理好的背景清单。整理完一定要调用一次，把全部条目交回（不是只交新增的）。"}

// AgentMerger 用代理「背景记录池」合并、整理。
type AgentMerger struct{ Agent brain.Agent }

// Merge 实现 Merger：一次交给代理，它用 save_backstory 交回新清单；超过 MaxRunes 时再请它压短一次，仍然超的照存（提示词里只放得下的那些）。
func (m AgentMerger) Merge(ctx context.Context, kept, current []Entry, turns []conversationstore.FoundTurn) ([]Entry, error) {
	messages := []brain.ChatMessage{{Role: brain.RoleSystem, Text: m.Agent.Instructions},
		{Role: brain.RoleUser, Text: describe(kept, current, turns)}}
	entries, err := m.ask(ctx, messages, current)
	if err != nil {
		return nil, err
	}
	if total(kept)+total(entries) <= MaxRunes {
		return entries, nil
	}
	messages = append(messages, brain.ChatMessage{Role: brain.RoleUser,
		Text: fmt.Sprintf("太长了：连主人改过的一共要在 %d 字以内。合并、删掉不重要的，再调用一次 %s。", MaxRunes, saveTool)})
	if shorter, err := m.ask(ctx, messages, current); err == nil {
		return shorter, nil
	}
	return entries, nil
}

// ask 请代理整理一次，取它用工具交回的清单；current 是交给它的那份（它按编号说从哪几条来）。
func (m AgentMerger) ask(ctx context.Context, messages []brain.ChatMessage, current []Entry) ([]Entry, error) {
	input, err := brain.AskTool[saveInput](ctx, m.Agent.Model, messages, saveSpec)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(input.Items))
	for _, item := range input.Items {
		entry := Entry{Text: item.Text, Topic: memorytopic.Topic(item.Group), Turns: item.FromTurns}
		for _, number := range item.FromItems {
			if number >= 1 && number <= len(current) {
				entry.Items = append(entry.Items, current[number-1].Items...)
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// describe 是交给代理的材料：主人改过的（只读）、现在后台整理的、新的几轮对话（带轮次编号）。
func describe(kept, current []Entry, turns []conversationstore.FoundTurn) string {
	var text strings.Builder
	section := func(title string, entries []Entry, numbered bool) {
		text.WriteString(title + "\n")
		if len(entries) == 0 {
			text.WriteString("（没有）\n")
		}
		for i, entry := range entries {
			mark := "- "
			if numbered {
				mark = strconv.Itoa(i+1) + ". "
				if entry.Topic != "" {
					mark += "[" + string(entry.Topic) + "] "
				}
			}
			text.WriteString(mark + entry.Text + "\n")
		}
		text.WriteString("\n")
	}
	section("主人改过的（只读：不要改、不要重复、不用交回）：", kept, false)
	section("现在的背景清单（后台整理的，前面是编号和放在哪一组）：", current, true)
	if len(turns) == 0 {
		text.WriteString("这次没有新的对话：只整理上面的清单（合并重复的、去掉过时的）。\n")
		return text.String()
	}
	text.WriteString("新的对话（按轮次）：\n")
	for _, turn := range turns {
		text.WriteString("第 " + strconv.FormatInt(turn.Seq, 10) + " 轮")
		if !turn.At.IsZero() {
			text.WriteString("（" + turn.At.Local().Format("2006-01-02 15:04") + "）")
		}
		if turn.Remerge {
			text.WriteString(remergeNote)
		}
		text.WriteString("\n")
		for _, message := range turn.Messages {
			switch {
			case byOwner(message):
				text.WriteString("主人：" + shortened(message.OwnerWords()) + "\n")
			case message.Role == brain.RoleAssistant && message.Text != "":
				text.WriteString("haro：" + shortened(message.Text) + "\n")
			}
		}
	}
	return text.String()
}

// byOwner 判断一条消息是主人说的话。
func byOwner(message brain.ChatMessage) bool {
	return message.Role == brain.RoleUser && !message.Synthetic && message.OwnerWords() != ""
}

// ownerSpoke 判断这一轮主人开没开口。
func ownerSpoke(turn conversationstore.FoundTurn) bool {
	return slices.ContainsFunc(turn.Messages, byOwner)
}

// remergeNote 标在换了回答、重新并一次的那一轮上：它比清单里别的条目可能旧得多，主人说的那句也已经并过。
const remergeNote = "（以前并过，后来换了回答：只照新的回答更正清单里的条目。主人说的已经并过，清单里没有的可能是主人删掉的，不要加回来；" +
	"和更晚的说法冲突时以更晚的为准）"

// maxMessageRunes：一段话最多交给代理这么多字。一次并几十轮，一句最多几万字：全带上会超过模型的上限，这批轮次就一直并不进去；
// 贴进来的长文多半也不是主人自己的事。定值
const maxMessageRunes = 4000

func shortened(text string) string {
	head := brain.HeadRunes(text, maxMessageRunes)
	if head == text {
		return text
	}
	return head + "……（后面还有，没有带上）"
}

func total(entries []Entry) int {
	sum := 0
	for _, entry := range entries {
		sum += utf8.RuneCountInString(entry.Text)
	}
	return sum
}
