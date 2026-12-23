package brain

import (
	"context"
	"errors"
	"fmt"
)

// askAttempts 是请代理用一个工具交东西时，一共最多请它几次。定值：写法不对的，告诉它哪里不对以后多半一次就改好
const askAttempts = 3

// AskTool 请代理用 spec 这一个工具交回一份 T（按 T 的参数定义核对）。没调用、参数不合定义的，把哪里不对告诉它、请它整份重新交；
// 几次都不行时是 ErrUnusableAnswer，只写明是没调用还是写法不对：哪里不对的原话里带着它写的内容（主人说的、粘贴的），错误会进日志。
// 模型出错（连不上、写到上限……）不在这里重试。
func AskTool[T any](ctx context.Context, model ChatModel, messages []ChatMessage, spec ToolSpec) (T, error) {
	var nothing T
	var problem error
	for range askAttempts {
		reply, err := CollectReply(ctx, model, ChatRequest{Messages: messages, Tools: []ToolSpec{spec}})
		if err != nil {
			return nothing, err
		}
		messages = append(messages[:len(messages):len(messages)], ChatMessage{Role: RoleAssistant, Text: reply.Text, ToolCalls: reply.ToolCalls, Replay: reply.Replay})
		problem = errNotCalled
		for _, call := range reply.ToolCalls {
			told := "没调用 " + spec.Name
			if call.Name == spec.Name { // 执行方自己守门：只认给了它的工具
				var given T
				var wrong error
				if given, wrong = DecodeArguments[T](call.Arguments); wrong == nil {
					return given, nil
				}
				problem, told = errWrongShape, wrong.Error()
			}
			messages = append(messages, ChatMessage{Role: RoleTool, ToolName: call.Name, ToolCallID: call.ID, Text: "没收下：" + told +
				"。照工具的定义改好，用 " + spec.Name + " 整份重新交一次。"})
		}
		if len(reply.ToolCalls) == 0 {
			messages = append(messages, ChatMessage{Role: RoleUser, Text: "用 " + spec.Name + " 交回来，不要写成文字。", Synthetic: true})
		}
	}
	return nothing, fmt.Errorf("%w：%s %w", ErrUnusableAnswer, spec.Name, problem)
}

// 交回的不能用是哪一种。
var (
	errNotCalled  = errors.New("没调用")
	errWrongShape = errors.New("的参数不合定义")
)
