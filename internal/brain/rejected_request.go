package brain

import (
	"errors"
	"slices"
)

// 模型服务不收这次请求（ErrRequestRejected）时的补救。历史太长时原样再发永远被拒，以后每一句都答不了；最占地方的是工具查到的内容，
// 所以去掉它们再问一次（只改这一次请求）。收了 = 确实是它们的问题：之后不再带给模型。还是不收 = 和它们无关（账户、设置……）：
// 什么都不改。存着的历史、完整的对话记录两种情况都不动。

// toolResultWithheld 是没带给模型的工具结果的替身。
const toolResultWithheld = "（这次的结果没有带上：模型服务没收下带着它的请求，多半是太长）"

// withoutToolResults 是把第 from 条起的工具结果换成一句说明的一份消息（原来的不动），返回换了几条。
// 前面的内容改了，模型服务要求原样带回的内容（ChatMessage.Replay）带回去会被拒，也去掉。
func withoutToolResults(messages []ChatMessage, from int) ([]ChatMessage, int) {
	slimmed, replaced := WithoutReplay(messages), 0
	for i := from; i < len(slimmed); i++ {
		if slimmed[i].Role == RoleTool && slimmed[i].Text != toolResultWithheld {
			slimmed[i].Text = toolResultWithheld
			replaced++
		}
	}
	return slimmed, replaced
}

// withholdToolResults：去掉工具结果以后模型服务收了，之后不再把它们带给模型。historyToo = 连以前几轮的一起去掉了。
func (s *Session) withholdToolResults(record *turnRecord, historyToo bool) {
	record.resultsWithheld = record.resultsWithheld || record.executedTools() > 0
	turns := 0
	if historyToo {
		turns = s.currentConversation().withholdToolResults()
	}
	s.logger.Warn("去掉工具结果以后模型服务收了：这些结果之后不再带给模型（对话记录里都在）", "history_turns", turns,
		"this_turn", record.resultsWithheld)
}

// 去掉工具结果还是不收时，再看是不是别人写的工具定义的问题（主人自己填地址接的服务，写法、大小都由它定）：工具结果照带、去掉这些工具
// 再问一次。收了 = 是它们的问题：这一轮接着答，之后先不提供（ConnectorTools.NotAccepted，页面上写明）。

// withoutOutsideTools 是去掉说明由别人写的工具以后的一份清单，返回去掉了几个。
func withoutOutsideTools(specs []ToolSpec) ([]ToolSpec, int) {
	kept := slices.DeleteFunc(slices.Clone(specs), func(spec ToolSpec) bool { return spec.OutsideDescription })
	return kept, len(specs) - len(kept)
}

// refusedByService 判断是不是模型服务不收请求（到了这里 = 去掉工具结果、别人写的工具定义也不收，或者没有可去掉的）：多半要主人去看账户、设置。
func refusedByService(err error) bool {
	return errors.Is(err, ErrRequestRejected) || errors.Is(err, ErrModelRefused)
}
