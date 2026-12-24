package brain

import (
	"errors"
	"slices"
)

// 模型服务不收这次请求（ErrRequestRejected）时的补救。历史太长时原样再发永远被拒，以后每一句都答不了；最占地方的是工具查到的内容
// 和以前几轮的图，所以去掉它们再问一次（只改这一次请求）。收了 = 确实是它们的问题：之后不再带给模型。还是不收 = 和它们无关
// （账户、设置……）：什么都不改。存着的历史、完整的对话记录两种情况都不动。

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

// slimmedMessages 是补救时再问一次用的一份消息（原来的不动）：第 from 条起的工具结果、第 historyEnd 条之前（以前几轮）的图、文件都换成一句说明，
// 返回各换了几处。这一轮自己带的图、文件不动：没有它就答不了主人问的。
func slimmedMessages(messages []ChatMessage, from, historyEnd int) (slimmed []ChatMessage, results, pictures int) {
	slimmed, results = withoutToolResults(messages, from)
	for i := from; i < historyEnd; i++ {
		if n := len(slimmed[i].Images); n > 0 {
			slimmed[i], pictures = withoutPictures(slimmed[i]), pictures+n
		}
		if n := len(slimmed[i].Documents); n > 0 && !slimmed[i].fresh {
			slimmed[i], pictures = withoutFiles(slimmed[i], filesTooMany), pictures+n
		}
	}
	return slimmed, results, pictures
}

// dropFresh 把这一句带的文件换成一句说明（直接改 messages），返回有没有。
func dropFresh(messages []ChatMessage) bool {
	for i := range messages {
		if messages[i].fresh {
			messages[i] = withoutFiles(messages[i], filesRejected)
			messages[i].fresh = false
			return true
		}
	}
	return false
}

// withholdFromNowOn：去掉工具结果和以前的图以后模型服务收了，之后不再把它们带给模型。historyToo = 连以前几轮的一起去掉了。
func (s *Session) withholdFromNowOn(record *turnRecord, historyToo bool) {
	record.resultsWithheld = record.resultsWithheld || record.executedTools() > 0
	results, pictures := 0, 0
	if historyToo {
		conversation := s.currentConversation()
		results, pictures = conversation.withholdToolResults(), conversation.withholdPictures()+conversation.withholdFiles()
	}
	s.logger.Warn("去掉工具结果和以前的图以后模型服务收了：它们之后不再带给模型（对话记录里都在）", "history_turns", results,
		"picture_turns", pictures, "this_turn", record.resultsWithheld)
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

// withoutHistoryPictures 去掉 historyEnd 之前的图、文件（这一轮的留着），返回去掉了几张；原来的不改。
func withoutHistoryPictures(messages []ChatMessage, historyEnd int) (slimmed []ChatMessage, pictures int) {
	slimmed = slices.Clone(messages)
	for i := range historyEnd {
		if n := len(slimmed[i].Images); n > 0 {
			slimmed[i], pictures = withoutPictures(slimmed[i]), pictures+n
		}
		if n := len(slimmed[i].Documents); n > 0 && !slimmed[i].fresh {
			slimmed[i], pictures = withoutFiles(slimmed[i], filesTooMany), pictures+n
		}
	}
	return slimmed, pictures
}
