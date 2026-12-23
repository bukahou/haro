// Package changes 是改动记录：主人的东西（日程、提醒、记忆、账目、要办的……）每次新增、修改、删除、恢复都记一条，撤销、再找回靠它。
//
// 分工：
//
//   - 这里只写一份：表结构（Schema）、记一条（Log.Do）、现在和这次改完相比怎样、能不能撤（Status）、撤销和找回（Log.Undo、Log.Redo）、
//     列出来（Log.List），以及彻底删的时候把内容清掉（ClearGone、EraseStatements）。
//   - 存东西的模块（internal/calendar、internal/notes、internal/expenses、internal/todos）实现 Subject：现在什么样、写得回某个样子吗、写成某个样子。
//     以后多一类东西，就多一个 Subject、在那个模块的 NewLog 里登记，这里不用改。
//   - 谁调用谁：模块的服务层把每次写入都包在 Log.Do 里（工具、接口、网页都走服务层，所以都会记）；撤销也从模块的服务层进
//     （它自己还有提交以后的事：重新挂提醒、补向量），几个模块合在一起用 Book。
//
// 规矩：
//
//   - 记录和数据在同一个库、同一个事务里。事务里只能用给的 tx：每个库只有一个连接，用库的句柄（或另一个模块的）会一直等下去。
//   - 能不能撤只看内容：这次动过的每一条，现在的样子和记下的「改后」一样才撤。不看「最近一次改动是不是它」：旧版程序改的、
//     没记的写入（系统日历同步、启动时收编旧提醒）也要认得出来。更新时间、向量不算内容，不写进样子里。
//   - 一次改动可以动很多条（只改这一次 = 改原来的系列 + 另建一条），要么都撤，要么都不撤。没有实际变化的不记。
//   - 记录里有内容：⛔ 不写进日志；彻底删一样东西时清掉每一条提到它的，彻底删账号时一起删。
package changes

import (
	"encoding/json"
	"errors"
	"time"
)

// Kind 是改的是哪一类东西（给主人看的分类；对应的常量只在这里定义一处）。
type Kind string

// 哪一类。
const (
	KindEvent     Kind = "event"      // 日程
	KindReminder  Kind = "reminder"   // 语音定的提醒（存成一条日程）
	KindExpense   Kind = "expense"    // 账目
	KindMemory    Kind = "memory"     // 记住的事
	KindTodo      Kind = "todo"       // 要办的
	KindWatch     Kind = "watch"      // 盯着的
	KindFixedCost Kind = "fixed_cost" // 固定支出
)

// Action 是做了什么。
type Action string

// 做了什么。
const (
	ActionCreated  Action = "created"
	ActionUpdated  Action = "updated"
	ActionDeleted  Action = "deleted"
	ActionRestored Action = "restored"
)

// State 是现在和这次改完相比怎样。
type State string

// 现在怎样。
const (
	StateCurrent State = "current" // 还是这次改完的样子
	StateChanged State = "changed" // 之后又动过
	StateDeleted State = "deleted" // 后来删掉了
	StateUndone  State = "undone"  // 撤销了（或者又改回了原来的样子）
)

// 撤不了、找不回来的原因（errors.Is 判断）。
var (
	ErrNotFound  = errors.New("没有这条改动")
	ErrChanged   = errors.New("之后又动过了，撤不了")
	ErrUndone    = errors.New("这次改动已经撤销了")
	ErrNotUndone = errors.New("这次改动没有撤销，不用找回")
	ErrExpired   = errors.New("已经彻底删掉了，找不回来")
	ErrPast      = errors.New("时间已经过了，撤回去也不会响：要的话重新定一个")
	ErrFull      = errors.New("已经到最多几件的上限了，放不回去：先停掉、删掉一些")
)

// About 写明一次改动是谁做的、动了哪一类、做了什么。
type About struct {
	Person string // 属于谁；空 = 全家共用的
	Actor  string // 谁做的
	Kind   Kind
	Action Action
	// Scope 是重复的日程动到哪（this / future / all）；别的为空。Occurrence 是 this、future 时的哪一次
	Scope      string
	Occurrence time.Time
	// Extra 是当时一起记下、以后不变的（例如和哪些日程撞了），存成 JSON；nil = 没有
	Extra any
}

// Change 是一次改动。
type Change struct {
	ID         string // 开头是时间：按编号从大到小就是新的在前
	Person     string
	Actor      string
	Kind       Kind
	Action     Action
	Scope      string
	Occurrence time.Time
	At         time.Time
	Undoes     string          // 这一条是撤销（或找回）哪一条；空 = 平常的改动
	Extra      json.RawMessage // 见 About.Extra
	Items      []Item          // 第一条是主要的
	Status     Status
}

// Item 是一次改动动到的一条。样子是 JSON，由存它的模块解（例如 calendar.DecodeEvent）；nil = 那时没有这一条。
type Item struct {
	Type string // 是哪一种东西（模块登记 Subject 时给的名字）
	ID   string
	// Before、After 是改前、改后的样子；Current 是现在的样子
	Before, After, Current json.RawMessage
	Cleared                bool // 已经彻底删掉，内容跟着清掉了
}

// Status 是这次改动现在怎样、能不能撤。
type Status struct {
	State State
	// CanUndo：能撤销（写回改前的样子）；CanRedo：撤销了，能再找回来（写回改后的样子）。都不能时 Reason 是原因（上面的 Err*）
	CanUndo, CanRedo bool
	Reason           error
	// Until 是最晚到什么时候还能撤（找回）；零值 = 不限
	Until time.Time
}

// Viewer 是谁在看、在撤：看得到、动得了 Owners 名下的（和那样东西本身同一条规则）；Actor 是做的人。
type Viewer struct {
	Actor  string
	Owners []string
}

// Query 是列改动的条件。
type Query struct {
	Kinds   []Kind   // 空 = 不限
	Actions []Action // 空 = 不限
	// SkipUndos：不要撤销、找回本身的记录（只列原来的改动，它的状态写着撤没撤）
	SkipUndos bool
	Before    string // 往前翻：上一页最后一条的编号；空 = 从最新的开始
	Limit     int    // 最多几条（要大于 0）
}
