package brain

import (
	"slices"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// NoticeHub 把服务端给某个人的提示（例如后台调查查完了）和服务端要说的话（到点的提醒）送到他最近说话的那台终端。
// 所有终端连接共用一个；会话建立时加入、关闭时离开。
type NoticeHub struct {
	mu       sync.Mutex
	sessions map[*Session]*hubTerminal
	joined   []func()            // 有终端连上时逐个调用（例如让提醒的调度看看有没有等着终端的提醒）
	spokeUp  func(person string) // 有人在终端上说了话（听到了字、认出是谁以后）时调用
	// accountOf 是这个人所在的账号（空 = 管理员家）；nil = 不分账号
	accountOf func(person string) string
}

// hubTerminal 是一台连着的终端：什么时候连上的、每个人最近一次在这台说话的时间。
type hubTerminal struct {
	joinedAt time.Time
	spoke    map[string]time.Time
}

// NewNoticeHub 创建提示中转。
func NewNoticeHub() *NoticeHub {
	return &NoticeHub{sessions: map[*Session]*hubTerminal{}}
}

// UseAccounts 分账号：给一个人的提示、要说的话只送到他所在账号的终端，别家的终端不收。启动时、有终端连上之前调用一次。
func (h *NoticeHub) UseAccounts(accountOf func(person string) string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.accountOf = accountOf
}

// servesLocked 判断这台终端是不是 person 所在账号的。调用方持有 h.mu。
func (h *NoticeHub) servesLocked(s *Session, person string) bool {
	return h.accountOf == nil || h.accountOf(s.parts.Residents.Owner) == h.accountOf(person)
}

// OnTerminalJoined 登记一件「有终端连上了」时要做的事（在连上的那个 goroutine 里调用，不能阻塞）。组装时调用。
func (h *NoticeHub) OnTerminalJoined(joined func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.joined = append(h.joined, joined)
}

func (h *NoticeHub) join(s *Session) {
	h.mu.Lock()
	h.sessions[s] = &hubTerminal{joinedAt: time.Now(), spoke: map[string]time.Time{}}
	h.mu.Unlock()
	h.tellJoined()
}

// tellJoined 告诉登记过的几处：现在有终端能用了。
func (h *NoticeHub) tellJoined() {
	h.mu.Lock()
	joined := slices.Clone(h.joined)
	h.mu.Unlock()
	for _, tell := range joined {
		tell()
	}
}

// becameAudible 在一台终端报了有音箱之后调用：等着有终端说的提醒可以交出去了（刚连上时还没报设备，那时交不了）。
func (h *NoticeHub) becameAudible() { h.tellJoined() }

func (h *NoticeHub) leave(s *Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, s)
}

// OnSpoke 登记有人在终端上说了话、听到了字、认出是谁以后要做的事（在那个会话的 goroutine 里调用，不能阻塞）。只听到标点的（一声响动）、打字的不算。
// 组装时调用一次。
func (h *NoticeHub) OnSpoke(spokeUp func(person string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.spokeUp = spokeUp
}

// spoke 记下这个人刚在这台终端说过话：之后找他就用这台。没听清的也算，他就在这台旁边。
func (h *NoticeHub) spoke(s *Session, person string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if terminal, ok := h.sessions[s]; ok {
		terminal.spoke[person] = time.Now()
	}
}

// saidWords 告诉登记过的那一处：这个人在这台终端上说了话，听得到字。
func (h *NoticeHub) saidWords(s *Session, person string) {
	h.mu.Lock()
	_, connected := h.sessions[s]
	spokeUp := h.spokeUp
	h.mu.Unlock()
	if connected && spokeUp != nil {
		spokeUp(person)
	}
}

// latestAudible 在 person 所在账号有音箱的终端里找：他最近说话的那台（哪台都没说过话时为 nil）、最近连上的那台（一台都没有时为 nil）、全部。
func (h *NoticeHub) latestAudible(person string) (spokeLast, joinedLast *Session, all []*Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var spokeAt, joinedAt time.Time
	for s, terminal := range h.sessions {
		if !h.servesLocked(s, person) || !s.audible() {
			continue
		}
		all = append(all, s)
		if at, ok := terminal.spoke[person]; ok && at.After(spokeAt) {
			spokeLast, spokeAt = s, at
		}
		if terminal.joinedAt.After(joinedAt) {
			joinedLast, joinedAt = s, terminal.joinedAt
		}
	}
	return spokeLast, joinedLast, all
}

// Notify 把提示送到 person 最近说话的那台终端；他在哪台都没说过话（例如那台终端断线重连过）就送到他所在账号的所有终端。
// 没有音箱的、还没报过设备的不算（和 Announce 一样）：响了没人听得到。返回送到了几台。不阻塞：终端那边积压太多事件时丢掉这次提示（下次叫醒时任务板照样会说）。
func (h *NoticeHub) Notify(person string, notice realtimeproto.HaroNotice) int {
	latest, _, targets := h.latestAudible(person)
	if latest != nil {
		targets = []*Session{latest}
	}
	delivered := 0
	for _, s := range targets {
		if s.tryEmit(notice) {
			delivered++
		}
	}
	return delivered
}

// Announce 让 announcement.Person 最近说话的那台终端说出这句话（v9 D5）；他在哪台都没说过话（例如服务端刚重启）时
// 交给他所在账号最近连上的那一台（只说一遍：几台一起说，同一句会在几个房间响、历史里也记几遍）。
// 没有音箱的、还没报过设备的（在等麦克风，不读服务端发来的）不算：说了没人听得到。
// 交出去了返回 true：之后恰好调用一次 announcement.Done。没有这样的终端、或那台排队满了返回 false（不调用 Done）。
func (h *NoticeHub) Announce(announcement Announcement) bool {
	latest, joinedLast, _ := h.latestAudible(announcement.Person)
	target := latest
	if target == nil {
		target = joinedLast
	}
	return target != nil && target.announce(announcement)
}
