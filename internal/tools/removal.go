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

// maxRemovedAtOnce 是一次调用最多删、取消、打勾几条：要问主人时一条条念给他听，再多就听不清了。定值
const maxRemovedAtOnce = 10

// confirmsSometimes 是工具定义的元数据里 metaConfirms 的值：有时要先问主人（brain.ToolSpec.MayRequireConfirmation）。
const confirmsSometimes = "sometimes"

// removalNote 接在这些工具的说明后面。
const removalNote = "主人要删、要取消就直接做，不用先问他（这次要先问的话，结果里会说）；做完说清动的是哪一条。"

// changeNote 接在看过别人写的内容以后要先问主人的修改工具（AddAskedChangeTool）的说明后面。
const changeNote = "主人要的就直接做，不用先问他（这次要先问的话，结果里会说）。"

// AddAskedChangeTool 注册一个不删东西、改得回来的工具（记住、改）：平常直接做，模型看得到别人写的内容时先问主人。
// 不问的话，一封邮件能让 haro 记住、改掉什么，等对话里没有别人写的内容了再起作用。describe 按参数写出给主人看的：
// 动的是哪一条、每一项改成什么；参数不对、没有那一条时由它退回；交回空的 = 这次什么都不会变（只是看、本来就是这样），不用问。
func AddAskedChangeTool[In, Out any](server *mcp.Server, tool *mcp.Tool, describe func(context.Context, In) ([]brain.ActionItem, error),
	run func(context.Context, In) (Out, error)) {
	tool.Annotations = Changes
	tool.Description += changeNote
	markAskedSometimes(tool)
	AddTool(server, tool, func(ctx context.Context, in In) (Out, error) {
		var nothing Out
		items, err := describe(ctx, in)
		if err != nil {
			return nothing, err
		}
		if len(items) > 0 || brain.AskOnly(ctx) {
			if err := brain.AllowChange(ctx, tool.Name, items); err != nil {
				return nothing, err
			}
		}
		return run(ctx, in)
	})
}

// markAskedSometimes 在工具定义上标明：有时要先问主人，要不要问在动手之前判断。
func markAskedSometimes(tool *mcp.Tool) {
	meta := maps.Clone(tool.Meta)
	if meta == nil {
		meta = mcp.Meta{}
	}
	meta[metaConfirms] = confirmsSometimes
	tool.Meta = meta
}

// AddRemovalTool 注册一个能找回的删除、取消工具。describe 按参数取出要动的几条（给主人看的就是它）：编号没有的不算；一条都没有时
// 照样执行 run（由它说明没找到，或者这次其实不删东西）；只来问的（brain.AskOnly）怎样都不执行。
func AddRemovalTool[In, Out any](server *mcp.Server, tool *mcp.Tool, describe func(context.Context, In) ([]brain.ActionItem, error),
	run func(context.Context, In) (Out, error)) {
	tool.Annotations = Destructive
	tool.Description += removalNote
	addItemsTool(server, tool, func(In) allowance { return brain.AllowRemoval }, describe, run)
}

// askRule 是一次调用照哪种规矩先问主人。
type askRule int

const (
	askAsRemoval askRule = iota // 删、取消：同 AddRemovalTool
	askAsChange                 // 改：同 AddAskedChangeTool
	askNever                    // 不问：随时改得回来、照着做了也不会少什么、不带来新的字
)

// AddChangeOrRemovalTool 注册一个又能改、又能删的工具（都找得回来）：ruleOf 判断这一次照哪种规矩问。
func AddChangeOrRemovalTool[In, Out any](server *mcp.Server, tool *mcp.Tool, ruleOf func(In) askRule, describe func(context.Context, In) ([]brain.ActionItem, error),
	run func(context.Context, In) (Out, error)) {
	tool.Annotations = Destructive
	tool.Description += removalNote
	addItemsTool(server, tool, func(in In) allowance {
		switch ruleOf(in) {
		case askNever:
			return allowUnasked
		case askAsChange:
			return brain.AllowChange
		}
		return brain.AllowRemoval
	}, describe, run)
}

// allowUnasked 不问就放行；只来问的（brain.AskOnly）照旧不做。
func allowUnasked(ctx context.Context, tool string, items []brain.ActionItem) error {
	if brain.AskOnly(ctx) {
		return brain.AllowChange(ctx, tool, items)
	}
	return nil
}

// allowance 是动手之前的核对：要不要先问主人。
type allowance = func(ctx context.Context, tool string, items []brain.ActionItem) error

// AddBatchTool 注册一个一次能动好几条、不删东西、改得回来的工具（打勾）：平常直接做，模型看得到别人写的内容、又一下子动很多条时才先问
// （brain.AllowBatch）。describe 的规矩和 AddRemovalTool 一样。
func AddBatchTool[In, Out any](server *mcp.Server, tool *mcp.Tool, describe func(context.Context, In) ([]brain.ActionItem, error),
	run func(context.Context, In) (Out, error)) {
	tool.Annotations = Changes
	tool.Description += changeNote
	addItemsTool(server, tool, func(In) allowance { return brain.AllowBatch }, describe, run)
}

// addItemsTool 注册一个动手之前先看要动哪几条的工具：太多的退回，要不要先问主人由 allow 判断。
func addItemsTool[In, Out any](server *mcp.Server, tool *mcp.Tool, allow func(In) allowance,
	describe func(context.Context, In) ([]brain.ActionItem, error), run func(context.Context, In) (Out, error)) {
	markAskedSometimes(tool)
	AddTool(server, tool, func(ctx context.Context, in In) (Out, error) {
		var nothing Out
		items, err := describe(ctx, in)
		if err != nil {
			return nothing, err
		}
		if brain.CountRecords(items) > maxRemovedAtOnce {
			return nothing, brain.InvalidArguments(fmt.Errorf("一次最多 %d 条：分几次来", maxRemovedAtOnce))
		}
		if len(items) > 0 || brain.AskOnly(ctx) {
			if err := allow(in)(ctx, tool.Name, items); err != nil {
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
