// Package memorytopic 是 haro 记着的东西按内容分的几组（记忆页的五组）。组由模型在记的时候定，主人能换；写法、给模型看的说明只在这里定义一处，
// 组的名字在 App 的文字里（internal/appserver/texts.json），按语言。
package memorytopic

import "strings"

// Topic 是哪一组；存进库里、写进契约（MemoryGroup.key）的都是它。空 = 还没分。
type Topic string

// 五组。
const (
	You    Topic = "you"    // 主人自己
	Home   Topic = "home"   // 家里
	Habits Topic = "habits" // 习惯和喜好
	Recent Topic = "recent" // 最近在忙
	Kept   Topic = "kept"   // 记下的东西
)

// All 是全部，按页面上的顺序。
var All = []Topic{You, Home, Habits, Recent, Kept}

// Valid 判断是不是认得的一组。
func (t Topic) Valid() bool {
	for _, known := range All {
		if t == known {
			return true
		}
	}
	return false
}

// Shown 是放在哪一组：没分的、不认得的放在「记下的东西」。
func (t Topic) Shown() Topic {
	if t.Valid() {
		return t
	}
	return Kept
}

// 给模型看的说明（工具的参数、代理的正文都从这里来）。
var meanings = map[Topic]string{
	You:    "主人自己：怎么称呼、生日、工作、身体情况、过敏和忌口",
	Home:   "家里：家人、宠物、住处、家里的东西和设备",
	Habits: "习惯和喜好：作息、口味、爱去的店、喜欢的做法",
	Recent: "最近在忙：进行中的事、近期的打算、过一阵就不再要紧的",
	Kept:   "记下的东西：东西放在哪、编号、要查得到的零碎",
}

// Guide 是几组各装什么，写成一句给模型看。
func Guide() string {
	parts := make([]string, 0, len(All))
	for _, topic := range All {
		parts = append(parts, string(topic)+" "+meanings[topic])
	}
	return strings.Join(parts, "；")
}
