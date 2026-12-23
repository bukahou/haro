package memorybook

import (
	"context"
	"fmt"
	"strings"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorytopic"
)

// 两个代理交回结果用的工具（只在这里定义一处；正文里用 {{.SortTool}}、{{.CombineTool}} 引用）。
const (
	sortTool    = "sort_memories"
	combineTool = "combine_memories"
)

// SortPromptValues、CombinePromptValues 是代理「记忆分组」「合起记忆」正文里引用的值。
func SortPromptValues() map[string]any {
	return map[string]any{"SortTool": sortTool, "Groups": memorytopic.Guide()}
}
func CombinePromptValues() map[string]any {
	return map[string]any{"CombineTool": combineTool, "MaxChars": memory.MaxContentRunes}
}

type sortInput struct {
	Items []sortedItem `json:"items" jsonschema:"每一条放在哪一组，一条都不要漏"`
}

type sortedItem struct {
	Number int    `json:"number" jsonschema:"清单里的编号"`
	Group  string `json:"group" jsonschema:"正文里写的五组之一"`
}

type combineInput struct {
	Combinations []combinedItem `json:"combinations" jsonschema:"说同一件事的，一组一项；没有就给空的"`
}

type combinedItem struct {
	Numbers []int  `json:"numbers" jsonschema:"说同一件事的是哪几条（清单里的编号，至少两条；一条只能在一组里）"`
	Text    string `json:"text" jsonschema:"合成的一条：几条里说到的都要在，不添新的"`
}

var (
	sortSpec    = brain.ToolSpec{Name: sortTool, Parameters: brain.ParametersFor[sortInput](), Description: "交回每一条放在哪一组。看完一定要调用一次。"}
	combineSpec = brain.ToolSpec{Name: combineTool, Parameters: brain.ParametersFor[combineInput](), Description: "交回能合起来的几条。看完一定要调用一次，没有能合的给空的。"}
)

// AgentTidier 用代理「记忆分组」「合起记忆」实现 Tidier。
type AgentTidier struct{ Sorter, Combiner brain.Agent }

// numbered 是编上号的清单（从 1 数）。
func numbered(items []string) string {
	var text strings.Builder
	for i, item := range items {
		fmt.Fprintf(&text, "%d. %s\n", i+1, strings.Join(strings.Fields(item), " "))
	}
	return text.String()
}

func ask[T any](ctx context.Context, agent brain.Agent, items []string, spec brain.ToolSpec) (T, error) {
	return brain.AskTool[T](ctx, agent.Model, []brain.ChatMessage{{Role: brain.RoleSystem, Text: agent.Instructions}, {Role: brain.RoleUser, Text: numbered(items)}}, spec)
}

// Sort 实现 Tidier。
func (t AgentTidier) Sort(ctx context.Context, items []string) (map[int]memorytopic.Topic, error) {
	input, err := ask[sortInput](ctx, t.Sorter, items, sortSpec)
	if err != nil {
		return nil, err
	}
	topics := map[int]memorytopic.Topic{}
	for _, item := range input.Items {
		if topic := memorytopic.Topic(item.Group); topic.Valid() && item.Number >= 1 && item.Number <= len(items) {
			topics[item.Number-1] = topic
		}
	}
	return topics, nil
}

// Combine 实现 Tidier。
func (t AgentTidier) Combine(ctx context.Context, items []string) ([]Combination, error) {
	input, err := ask[combineInput](ctx, t.Combiner, items, combineSpec)
	if err != nil {
		return nil, err
	}
	combinations := make([]Combination, 0, len(input.Combinations))
	for _, item := range input.Combinations {
		combination := Combination{Text: strings.TrimSpace(item.Text)}
		for _, number := range item.Numbers {
			combination.Numbers = append(combination.Numbers, number-1)
		}
		combinations = append(combinations, combination)
	}
	return combinations, nil
}
