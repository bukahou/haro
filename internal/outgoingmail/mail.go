// Package outgoingmail 是替主人发邮件：haro 只起草，主人在 App 里看过收件人、主题、全文，点了发送才发。
//
// 规矩都在这里守着，不靠调用的一方：
//   - 发的就是主人看过的那一版：点的时候带着版本号，中间改过的发不了（ErrChanged）；内容从存着的那一版取，不用谁再交一遍。
//   - 只发一次：先在库里从「等着」换成「正在发」，换到的那一处才去发；点两下、几处同时点、断网重试都只有一处换得到。
//   - 没等到结果、发到一半服务端停了的，记成「不知道发出去没有」，⛔ 不自己再发一次。
//   - 当面说的十分钟没点就作废（后台准备的七天），能再来一次；一天最多发 DailyLimit 封。
//
// 草稿、发过的都存在 haro 自己的库里（不放进邮箱的草稿箱）；真的发出去由 Mailer 做，它自己再核对一遍（Approval）。
package outgoingmail

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// State 是一封现在怎样；存进库里，也写进契约（MailState）。
type State string

// 现在怎样。
const (
	StateOpen      State = "open"      // 等主人点
	StateSending   State = "sending"   // 主人点了，正在发
	StateSent      State = "sent"      // 发出去了
	StateFailed    State = "failed"    // 没发出去（Reason 写明为什么），能再来一次
	StateUnknown   State = "unknown"   // 不知道发出去没有：不自己重发
	StateCancelled State = "cancelled" // 主人说不要
	StateExpired   State = "expired"   // 过期了，没有发（不存，按 ExpiresAt 算）
)

// Reason 是为什么没发成（稳定的代号，给人看的话按语言另写）。
type Reason string

// 为什么没发成。
const (
	ReasonRefused     Reason = "refused"      // 邮箱没收下（收件人不对、内容不让发……）
	ReasonUnreachable Reason = "unreachable"  // 连不上邮箱，没发出去
	ReasonReconnect   Reason = "reconnect"    // 邮箱的授权过期了，要重新接入
	ReasonNeedsAccess Reason = "needs_access" // 主人没同意发信，要重新接入
	ReasonNotAttached Reason = "not_attached" // 没有接邮箱
)

// Origin 是谁提的。
type Origin string

// 谁提的。
const (
	OriginAsked    Origin = "asked"    // 主人当面说的
	OriginPrepared Origin = "prepared" // 后台准备的
)

// Author 是这一版谁写的。
type Author string

// 谁写的。
const (
	AuthorHaro  Author = "haro"
	AuthorOwner Author = "owner" // 主人在 App 里直接改的
)

// 时效和上限。
const (
	// AskedTTL、PreparedTTL：多久没点就作废。来历：App 第 10 批的方案（当面问的十分钟，后台攒下的七天）
	AskedTTL    = 10 * time.Minute
	PreparedTTL = 7 * 24 * time.Hour
	// DailyLimit 是一个人一天最多发几封：防出错时一直发。来历：第 10 批的方案
	DailyLimit = 20
	// KeepUnsent：没发出去的（作废、不要了、没发成）留多久再删，这期间能再来一次
	KeepUnsent = 30 * 24 * time.Hour
	// MaxRecipients、MaxSubjectRunes、MaxBodyRunes：收件人加抄送几个、主题和正文几个字。定值
	MaxRecipients   = 10
	MaxSubjectRunes = 200
	MaxBodyRunes    = 20_000
)

// Content 是一版的内容。
type Content struct {
	To      []Address `json:"to"`
	Cc      []Address `json:"cc,omitempty"`
	Subject string    `json:"subject"`
	Body    string    `json:"body"` // 纯文字
}

// Recipients 是全部收件人（收件人在前，再是抄送）。
func (c Content) Recipients() []Address {
	return append(append([]Address(nil), c.To...), c.Cc...)
}

// Reply 是回的哪一封：收件人、主题、对话线都从原信取。
type Reply struct {
	MessageID string    `json:"message_id"`
	ThreadID  string    `json:"thread_id"`
	Subject   string    `json:"subject"`          // 原信的主题
	To        []Address `json:"to"`               // 回给谁：写信来的人；原信是主人自己发的，就是那封的收件人
	Others    []Address `json:"others,omitempty"` // 原信里别的人
	URL       string    `json:"url,omitempty"`    // 在邮箱里打开原信
	From      *Address  `json:"from,omitempty"`   // 原信是谁写的
	At        time.Time `json:"at,omitzero"`      // 原信的时间
}

// Mail 是一封（现在的那一版，或者以前的一版）。
type Mail struct {
	ID, Person, Thread string
	Origin             Origin
	Version            int
	Latest             int // 最新是第几版；比 Version 大 = 这一版已经作废了
	State              State
	Reason             Reason
	Content            Content
	Notes              Notes
	Reply              *Reply // nil = 新写的
	Author             Author
	SawOutside         bool // 写的时候模型看过别人写的内容
	WrittenAt          time.Time
	ProposedAt         time.Time
	ExpiresAt          time.Time
	SendingAt          time.Time // 主人点了发送的时间；零值 = 没点过
	FinishedAt         time.Time
	MessageID, URL     string // 发出去以后邮箱给的
}

// Superseded 判断这一版是不是已经被新的一版代替了。
func (m Mail) Superseded() bool { return m.Version < m.Latest }

// stateAt 是到 now 为止的状态。
func (m Mail) stateAt(now time.Time) State {
	if m.State == StateOpen && !now.Before(m.ExpiresAt) {
		return StateExpired
	}
	return m.State
}

// Waiting 判断是不是还等着主人处理；CanSend、CanChange、CanRetry 判断现在能不能点发送（留着空的要先填）、能不能改（出新的一版）、能不能再来一次。
func (m Mail) Waiting() bool { return !m.Superseded() && m.State == StateOpen }
func (m Mail) CanSend() bool { return m.Waiting() && len(m.Notes.Review.Blanks) == 0 }
func (m Mail) CanChange() bool {
	switch m.State {
	case StateOpen, StateExpired, StateFailed, StateCancelled:
		return !m.Superseded()
	}
	return false
}
func (m Mail) CanRetry() bool {
	return !m.Superseded() && (m.State == StateExpired || m.State == StateFailed)
}

// Settled 判断是不是有结果了、能删记录。
func (m Mail) Settled() bool { return m.State != StateOpen && m.State != StateSending }

// Approval 是主人在 App 里点的那一下：谁、哪一封、哪一版、那一版的内容。发的一方拿它自己再核对。
type Approval struct {
	Person  string
	MailID  string
	Version int
	Digest  string
	At      time.Time
	Expires time.Time
}

// Approve 记下 person 在 at 点了头：第 version 版的这份内容，到 expires 为止有效。只由 Service.Send 在主人点了以后用。
func Approve(person, id string, version int, content Content, reply *Reply, at, expires time.Time) Approval {
	return Approval{Person: person, MailID: id, Version: version, Digest: digestOf(content, reply), At: at, Expires: expires}
}

// ErrNotApproved 表示要发的和主人点的对不上：不发。
var ErrNotApproved = errors.New("要发的不是主人点的那一封")

// Check 核对要替 person 发的是不是主人点的那一封、那一版，过期没有。
func (a Approval) Check(person string, content Content, reply *Reply, now time.Time) error {
	switch {
	case a.Person == "" || a.Person != person:
		return fmt.Errorf("%w：不是他点的", ErrNotApproved)
	case a.MailID == "" || a.Version < 1 || a.Digest != digestOf(content, reply):
		return fmt.Errorf("%w：内容不一样", ErrNotApproved)
	case a.At.IsZero() || now.After(a.Expires):
		return fmt.Errorf("%w：过期了", ErrNotApproved)
	}
	return nil
}

func digestOf(content Content, reply *Reply) string {
	data, _ := json.Marshal(struct {
		Content Content
		Reply   *Reply
	}{content, reply}) // 都是字符串，编码不会出错
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Sent 是发出去以后邮箱给的。
type Sent struct{ MessageID, URL string }

// Mailer 是这个人的邮箱：能不能发、原信是谁写的、给谁发过信、真的发出去（组装时接他自己接的谷歌邮箱）。
type Mailer interface {
	// Ready 判断现在能不能替他发：不能的返回 *NotSentError（没接、授权过期、没同意发信）。只看这边存着的
	Ready(ctx context.Context, person string) error
	// Original 取原信是谁写的、发给谁、什么主题；邮箱不给看的是 ErrOriginalWithheld，没有的是 ErrOriginalNotFound
	Original(ctx context.Context, person, threadID, messageID string) (Reply, error)
	// SentTo 判断给这个地址发过信没有（只收到过他的不算）；查不出来时交回错误
	SentTo(ctx context.Context, person, address string) (bool, error)
	// Send 发一封，只发一次、不重试。确定没发出去的返回 *NotSentError；别的错误都当成不知道发出去没有
	Send(ctx context.Context, approval Approval, content Content, reply *Reply) (Sent, error)
	// SentFolder 是在邮箱里看「已发送」的网址
	SentFolder() string
}

// NotSentError 是确定没发出去。
type NotSentError struct {
	Reason Reason
	Err    error
}

func (e *NotSentError) Error() string {
	if e.Err == nil {
		return "没发出去：" + string(e.Reason)
	}
	return "没发出去（" + string(e.Reason) + "）：" + e.Err.Error()
}
func (e *NotSentError) Unwrap() error { return e.Err }

// 错误（errors.Is 判断）。
var (
	ErrNotFound = errors.New("没有这一封")
	// ErrChanged：不是最新的那一版了，在别处改过
	ErrChanged = errors.New("这一封改过了：不是最新的那一版")
	ErrExpired = errors.New("过期了，没有发")
	// ErrClosed：已经发了、正在发、不知道发出去没有、不要了的，做不了这件事
	ErrClosed = errors.New("这一封已经处理过了")
	// ErrDailyLimit：今天发得太多了
	ErrDailyLimit = errors.New("今天发的到上限了")
	// ErrBlanks：信里还留着要主人填的空
	ErrBlanks = errors.New("还有要填的空，没有发")
	// ErrOriginalWithheld：邮箱不把原信给 haro 看，不知道该回给谁；ErrOriginalNotFound：没有这封信
	ErrOriginalWithheld = errors.New("邮箱没有把原信给 haro 看")
	ErrOriginalNotFound = errors.New("没有找到要回的那封信")
	// ErrInvalid：内容不对（具体哪一项用 fieldissue 取）
	ErrInvalid = errors.New("邮件的内容不对")
	// ErrUnknownAddress：这个地址主人没说过、哪里都没出现过
	ErrUnknownAddress = errors.New("这个地址哪里都没出现过")
	// ErrReplySubject：回信的主题照原信，模型不能另写
	ErrReplySubject = errors.New("回信的主题照原信")
)
