package brain

// 主人在一条日程、一笔账、一个调查、一件要办的页面上点「问 haro」：这一句带着它。模型看到的是它现在的样子（先替模型查一次，见 TextInput.Lookup）；
// 历史里记着带的是哪一条，App 重新打开对话时照样显示。

// AboutKind 是带着哪一类（写进契约 AboutKind）。
type AboutKind string

// 能带的几类。
const (
	AboutEvent    AboutKind = "event"
	AboutExpense  AboutKind = "expense"
	AboutResearch AboutKind = "research"
	AboutTodo     AboutKind = "todo"
)

// About 是主人这一句说的是哪一条。
type About struct {
	Kind AboutKind `json:"kind"`
	ID   string    `json:"id"`
	// Start 是重复的日程的哪一次（那一次的开始，RFC 3339）；空 = 没指明
	Start string `json:"start,omitempty"`
	// Label 是带着它的时候它叫什么（给 App 显示；可能是别人写的字，⛔ 不交给模型）；空 = 那时已经没有了
	Label string `json:"label,omitempty"`
}
