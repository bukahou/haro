package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
)

// 会删掉、取消东西、但找得回来的内置工具（AddRemovalTool）：动手之前先从现有的数据里取出要动的是哪几条，交给 brain.AllowRemoval
// 判断要不要先问主人。要问时什么都没做，交回 *brain.ConfirmationNeeded（经 MCP 时带在结果的元数据里），会话存下、问主人，
// 主人确认后带着确认再调一次；这时内容变了的照样不做。

// maxRemovedAtOnce 是一次调用最多删、取消几条：要问主人时一条条念给他听，再多就听不清了。定值
const maxRemovedAtOnce = 10

// confirmsSometimes 是工具定义的元数据里 metaConfirms 的值：有时要先问主人（brain.ToolSpec.MayRequireConfirmation）。
const confirmsSometimes = "sometimes"

// removalNote 接在这些工具的说明后面。
const removalNote = "主人要删、要取消就直接做，不用先问他（这次要先问的话，结果里会说）；做完说清动的是哪一条。"

// askedAfterOutsideContent 是看过别人写的内容以后也要先问主人的、不删东西的工具（记住、改……）。现在一个都没有：它们改得回来，照旧直接做。
// 要加就在这里写上工具名：问主人的路和删除的是同一条，给主人看的是这次调用的全部参数。
var askedAfterOutsideContent = map[string]bool{}

// AddRemovalTool 注册一个能找回的删除、取消工具。describe 按参数取出要动的几条（给主人看的就是它）：编号没有的不算；一条都没有时
// 照样执行 run（由它说明没找到，或者这次其实不删东西）。
func AddRemovalTool[In, Out any](server *mcp.Server, tool *mcp.Tool, describe func(context.Context, In) ([]brain.ActionItem, error),
	run func(context.Context, In) (Out, error)) {
	tool.Annotations = Destructive
	tool.Description += removalNote
	meta := maps.Clone(tool.Meta)
	if meta == nil {
		meta = mcp.Meta{}
	}
	meta[metaConfirms] = confirmsSometimes
	tool.Meta = meta
	AddTool(server, tool, func(ctx context.Context, in In) (Out, error) {
		var nothing Out
		items, err := describe(ctx, in)
		if err != nil {
			return nothing, err
		}
		if len(items) > maxRemovedAtOnce {
			return nothing, brain.InvalidArguments(fmt.Errorf("一次最多 %d 条：分几次来", maxRemovedAtOnce))
		}
		if len(items) > 0 {
			if err := brain.AllowRemoval(ctx, tool.Name, items); err != nil {
				return nothing, err
			}
		}
		return run(ctx, in)
	})
}

// neededIn 从结果元数据里取出「这次要先问主人」（元数据是 JSON 解出来的，按 JSON 再解一次）。
func neededIn(meta mcp.Meta) (*brain.ConfirmationNeeded, bool) {
	value, ok := meta[metaNeeded]
	if !ok {
		return nil, false
	}
	data, err := json.Marshal(value)
	needed := &brain.ConfirmationNeeded{}
	if err != nil || json.Unmarshal(data, needed) != nil {
		return nil, false
	}
	return needed, true
}

// uniqueIDs 去掉重复的编号（同一条不数两次），顺序不变。
func uniqueIDs(ids []int64) []int64 {
	var unique []int64
	for _, id := range ids {
		if !slices.Contains(unique, id) {
			unique = append(unique, id)
		}
	}
	return unique
}
