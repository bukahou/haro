package brain

import (
	"context"
	"fmt"
)

// askAttempts 是请代理用一个工具交东西时，一共最多请它几次。定值：写法不对的，告诉它哪里不对以后多半一次就改好
const askAttempts = 3

// AskTool 请代理用 spec 这一个工具交回一份 T（按 T 的参数定义核对）。没调用、参数不合定义的，把哪里不对告诉它、请它整份重新交；
// 几次都不行时返回最后一次的错误。模型出错（连不上、写到上限……）不在这里重试。
func AskTool[T any](ctx context.Context, model ChatModel, messages []ChatMessage, spec ToolSpec) (T, error) {
	var nothing T
	var problem error
	for range askAttempts {
		reply, err := CollectReply(ctx, model, ChatRequest{Messages: messages, Tools: []ToolSpec{spec}})
		if err != nil {
			return nothing, err
		}
		messages = append(messages[:len(messages):len(messages)], ChatMessage{Role: RoleAssistant, Text: reply.Text, ToolCalls: reply.ToolCalls, Replay: reply.Replay})
		problem = fmt.Errorf("没调用 %s", spec.Name)
		for _, call := range reply.ToolCalls {
			if call.Name == spec.Name { // 执行方自己守门：只认给了它的工具
				var given T
				if given, problem = DecodeArguments[T](call.Arguments); problem == nil {
					return given, nil
				}
			}
			messages = append(messages, ChatMessage{Role: RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: "没收下：" + problem.Error() +
				"。照工具的定义改好，用 " + spec.Name + " 整份重新交一次。"})
		}
		if len(reply.ToolCalls) == 0 {
			messages = append(messages, ChatMessage{Role: RoleUser, Text: "用 " + spec.Name + " 交回来，不要写成文字。", Synthetic: true})
		}
	}
	return nothing, fmt.Errorf("%w: %w", ErrUnusableAnswer, problem)
}
