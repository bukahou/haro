// Package servicealerts 是同一个集群里的服务（例如监控）说的事：出事了、变严重了、恢复了。收下、记着，由 haro 去找主人。
//
// 收进来的入口在 internal/notifyserver（只在集群里），走哪条路告诉他由 internal/outreach 定（service 一类），这里管：同一件认成一件、什么时候说、几件并成一条、怎么说。
//
//   - 标题、正文、网址都是对方写的字：告诉主人的话由代码按固定的句子拼（来源 + 标题），不请模型；那一轮标成有别人写的字（brain.Announcement.FromOutside）——
//     不进摘要、背景、记忆，主人接着问它时，改和删都先问。⛔ 对方写的字不进系统附注、不进系统提示词。
//   - 只有主人本人问得到（brain.Announcement.OwnerOnly、工具只给他）。家里念出来的只有来源和标题。
//   - 严重的（critical）照主人给这一类定的走法，别的只放 App；安静时段照 internal/outreach 的规矩。
//   - 同一件再来只更新：不再说一遍；从不严重变严重要说；严重的恢复了再说一次。
//   - 一下子来一大批合成一条说（见 pacing.go）。时好时坏的，越反复越要稳住更久才说恢复了：在那之前他知道的一直是「还没好」，不会听着「恢复了」其实又坏了。
//
// 恰好一条：要说哪几件和「说过了」在同一个事务里存下，再交给「找主人」的那一处；中间断了，起来接着交，编号一样，主对话里不会多一条。
package servicealerts

import (
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// Severity 是轻重（契约 api/notify.yaml 的 Notice.severity）。
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

// Severities 是全部，重的在前。
var Severities = []Severity{SeverityCritical, SeverityWarning, SeverityInfo}

// severe 判断是不是严重的：只有它会出声。
func (s Severity) severe() bool { return s == SeverityCritical }

// State 是一件事现在怎样。
type State string

const (
	StateOpen      State = "open"
	StateRecovered State = "recovered"
)

// States 是全部。
var States = []State{StateOpen, StateRecovered}

// Result 是收下以后怎么算的（契约的 Receipt.result）。
type Result string

const (
	ResultRecorded  Result = "recorded"  // 新的一件
	ResultUpdated   Result = "updated"   // 还是那一件，内容、轻重换了
	ResultUnchanged Result = "unchanged" // 和知道的一样
	ResultReopened  Result = "reopened"  // 恢复以后又出事了
	ResultRecovered Result = "recovered" // 恢复了
	ResultOutdated  Result = "outdated"  // 比知道的早，没改
)

// Results 是全部，顺序和契约一样。
var Results = []Result{ResultRecorded, ResultUpdated, ResultUnchanged, ResultReopened, ResultRecovered, ResultOutdated}

// Notice 是对方交来的一次。
type Notice struct {
	Source, Language string // 来源的名字、告诉主人用哪种语言（都是发令牌时定的）
	EventID          string
	Recovered        bool
	Severity         Severity
	Title, Body, URL string
	At               time.Time // 这次变化是什么时候发生的
}

// 告诉过哪种（service_alerts.told）。
const (
	toldMinor  = "minor"
	toldSevere = "severe"
)

// Alert 是记着的一件事。
type Alert struct {
	ID                                int64
	Person, Source, EventID, Language string
	Severity                          Severity
	State                             State
	Title, Body, URL                  string
	StartedAt                         time.Time // 这一次出事的时间；零值 = 没收到过出事的，只收到过恢复
	ChangedAt                         time.Time // 最近一次变化的时间（对方说的）
	RecoveredAt                       time.Time // 恢复的时间（对方说的）；没恢复的是零值
	ReceivedAt                        time.Time // 最近一次收到
	Occurrence                        int       // 一天里第几次

	recoveryHeardAt       time.Time
	told                  string
	sounded, recoveryTold bool
	owedSince             time.Time
}

// ErrNoVisibleTitle 表示标题去掉看不见的字以后什么都不剩；ErrAddress 表示网址不收。
var (
	ErrNoVisibleTitle = errors.New("标题里没有看得见的字")
	ErrAddress        = errors.New("只收 https 的网址，要有主机名，不能带用户名密码")
	ErrNoOwner        = errors.New("还没有能收的人（没设管理员）")
)

// cleaned 整理对方写的字、核对网址；晚于 now 的时间当成 now。
func (n Notice) cleaned(now time.Time) (Notice, error) {
	n.Title, n.Body = oneLine(n.Title), visibleText(n.Body)
	if n.Title == "" {
		return n, ErrNoVisibleTitle
	}
	if n.URL != "" {
		address, err := url.Parse(n.URL)
		if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil || address.Opaque != "" {
			return n, ErrAddress
		}
		n.URL = address.String()
	}
	if n.At.After(now) {
		n.At = now
	}
	n.At = n.At.UTC().Truncate(time.Millisecond)
	return n, nil
}

// visibleText 去掉看不见的字（控制字符、改变左右方向的、零宽的），换行、制表留着。
func visibleText(text string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || unicode.IsPrint(r):
			return r
		case unicode.IsSpace(r):
			return ' '
		}
		return -1
	}, strings.ReplaceAll(text, "\r\n", "\n")))
}

// oneLine 把一段字写成一行：换行、连着的空白并成一个空格。
func oneLine(text string) string { return strings.Join(strings.Fields(visibleText(text)), " ") }

// receive 把一次来的合进这一件（a 是零值 = 第一次听说），返回合过以后的和算成什么。now 是收到的时间。
func (a Alert) receive(n Notice, now time.Time) (Alert, Result) {
	a.ReceivedAt = now
	fresh := a.ID == 0
	switch {
	case fresh:
		a.Source, a.EventID, a.Language = n.Source, n.EventID, n.Language
	case n.At.Before(a.ChangedAt), !n.Recovered && a.State == StateRecovered && !n.At.After(a.ChangedAt): // 迟到的；恢复和出事写着同一时刻的，算先出事、后恢复
		return a, ResultOutdated
	}
	a.Language = n.Language
	if n.Recovered {
		if !fresh && a.State == StateRecovered {
			return a, ResultUnchanged
		}
		a.State, a.RecoveredAt, a.recoveryHeardAt, a.ChangedAt = StateRecovered, n.At, now, n.At
		if fresh {
			a.Severity, a.Title, a.Body, a.URL, a.Occurrence = n.Severity, n.Title, n.Body, n.URL, 1
		}
		a.owedSince = now
		return a, ResultRecovered
	}
	before, result := a, ResultUpdated
	a.Severity, a.Title, a.Body, a.URL, a.ChangedAt = n.Severity, n.Title, n.Body, n.URL, n.At
	switch {
	case fresh:
		a.State, a.StartedAt, a.Occurrence, a.owedSince = StateOpen, n.At, 1, now
		return a, ResultRecorded
	case before.State == StateRecovered:
		result = ResultReopened
		again := before.toldOver(now)
		a.State, a.RecoveredAt, a.recoveryHeardAt = StateOpen, time.Time{}, time.Time{}
		if !again { // 还没说恢复了：在他那里一直没好，还是那一次
			if a.StartedAt.IsZero() { // 恢复的先到了
				a.StartedAt, a.owedSince = n.At, now
			}
			break
		}
		a.StartedAt, a.told, a.sounded, a.recoveryTold, a.owedSince = n.At, "", false, false, now
		if a.Occurrence++; before.RecoveredAt.IsZero() || n.At.Sub(before.RecoveredAt) > freshAfter {
			a.Occurrence = 1
		}
		return a, result
	case before.Severity == a.Severity && before.Title == a.Title && before.Body == a.Body && before.URL == a.URL:
		result = ResultUnchanged
	}
	if a.Severity.severe() && a.told == toldMinor && !before.Severity.severe() { // 变严重了：从现在起有话要说
		a.owedSince = now
	}
	return a, result
}
