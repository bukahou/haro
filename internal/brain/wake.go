package brain

import "fmt"

// 叫醒之后的那一句：识别流把整句原样交过来（唤醒词、打断时混进的回声都在里面），代码不删字，
// 只在这一轮的情况说明里告诉模型这些不是主人要说的，由模型自己分。只叫了唤醒词时，由模型简短应一声。

const (
	// 只写「只是叫了你就应一声」时，模型把带着正事的整句也当成只是叫它：先应一声「哈罗哈罗，我在呢」再回答，
	// 有时还把这段说明念出来。所以两种情况分开写，并说清后面有话时不要先应。
	wakeNote = "主人这句话是叫醒你之后说的第一句：开头可能带着唤醒词「%s」（识别时可能写成近音字），唤醒词不是主人要说的内容。" +
		"整句只有唤醒词时，简短应一声；后面还有话时，直接回应那些话：不要先应一声（例如重复唤醒词、说「我在」），也不要提到这段说明。"
	bargeInNote = "主人这句话是在你说话时打断你说的：开头可能混着你自己刚才那句话的回声和唤醒词「%s」，这些都不是他要说的内容。" +
		"他只是叫停了你、没说别的时，简短应一声；后面还有话时，直接回应那些话，不要先应一声，也不要提到这段说明。"
	// 一开口就打断（终端有回声消除）：没有唤醒词；回声消除没消干净时会被自己的声音打断，这时接着说完
	voiceBargeInNote = "主人这句话是在你说话时开口打断你的：开头可能混着你自己刚才那句话的回声，那不是主人说的。" +
		"整句看起来都只是你自己刚才的话（被自己的声音误打断了）时，接着把被打断的话说完；主人只是让你停下、没说别的时，" +
		"简短应一声；后面还有话时，直接回应那些话，不要先应一声，也不要提到这段说明。"
)

// wakeNotes 是这一轮情况说明里关于唤醒词的附注（不是叫醒后的第一句时没有）。
func (s *Session) wakeNotes(job *transcriptionJob) []string {
	s.mu.Lock()
	keyword := s.lastWakeKeyword
	s.mu.Unlock()
	if keyword == "" {
		keyword = "唤醒词"
	}
	switch {
	case job.bargeIn && job.wake:
		return []string{fmt.Sprintf(bargeInNote, keyword)}
	case job.bargeIn:
		return []string{voiceBargeInNote}
	case job.wake:
		return []string{fmt.Sprintf(wakeNote, keyword)}
	}
	return nil
}

// rememberLanguage 记下主人最近一句话识别出的语种（不经模型、直接念的固定的话按它选语言）。
func (s *Session) rememberLanguage(language string) {
	if language == "" {
		return
	}
	s.mu.Lock()
	s.language = language
	s.mu.Unlock()
}
