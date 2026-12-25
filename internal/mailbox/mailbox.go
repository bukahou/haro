// Package mailbox 是替主人看他邮箱里符合条件的信：条件是结构（发件人、标题里的词、信里的词），怎么换成邮箱自己的搜索语句、回答怎么读，
// 都在各个邮箱的适配里（Gmail）。只看得到、动不了：用的是主人自己接的连接器，执行的一方只放行搜信、读信两个只读工具
// （connectors.Service.ReadUnattended）。信的内容是别人写的。
package mailbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/fieldissue"
)

// Conditions 是要看哪些信：几样都写了的要同时满足，一样里写了几个的有一个就算。
type Conditions struct {
	From    []string `json:"from,omitempty"`    // 发件人：地址、域名或者名字
	Subject []string `json:"subject,omitempty"` // 标题里有这个词
	Words   []string `json:"words,omitempty"`   // 信里（标题、正文、发件人）有这个词
}

// Same 判断是不是同样的条件。
func (c Conditions) Same(other Conditions) bool {
	return slices.Equal(c.From, other.From) && slices.Equal(c.Subject, other.Subject) && slices.Equal(c.Words, other.Words)
}

// 条件的上限（定值）：再多就不是盯几个人、几件事了，搜索语句也太长。
const (
	MaxPerCondition = 10
	MaxValueRunes   = 100
)

// ErrInvalid 是条件写得不对（具体哪一项用 fieldissue 取）。
var ErrInvalid = errors.New("看哪些信的条件不对")

// Normalized 核对条件、整理写法：至少要写一样 —— 只看主人定了条件的信，不看整个邮箱。pointer 是这一项在请求里的位置。
func (c Conditions) Normalized(pointer ...string) (Conditions, error) {
	for _, field := range []struct {
		name   string
		values *[]string
	}{{"from", &c.From}, {"subject", &c.Subject}, {"words", &c.Words}} {
		var kept []string
		for i, value := range *field.values {
			at := append(slices.Clone(pointer), field.name, strconv.Itoa(i))
			if value = plain(value); value == "" {
				return c, fieldissue.InBody(ErrInvalid, "required", nil, "不能是空的、只有标点的", at...)
			}
			if utf8.RuneCountInString(value) > MaxValueRunes {
				return c, fieldissue.InBody(ErrInvalid, "maxLength", map[string]string{"limit": strconv.Itoa(MaxValueRunes)}, fmt.Sprintf("一项最多写 %d 个字", MaxValueRunes), at...)
			}
			if !slices.Contains(kept, value) {
				kept = append(kept, value)
			}
		}
		if len(kept) > MaxPerCondition {
			return c, fieldissue.InBody(ErrInvalid, "maxItems", map[string]string{"limit": strconv.Itoa(MaxPerCondition)}, fmt.Sprintf("一样最多写 %d 个", MaxPerCondition),
				append(slices.Clone(pointer), field.name)...)
		}
		*field.values = kept
	}
	if len(c.From)+len(c.Subject)+len(c.Words) == 0 {
		return c, fieldissue.InBody(ErrInvalid, "required", nil, "要写明看哪些信：发件人、标题里的词、信里的词，至少一样", append(slices.Clone(pointer), "from")...)
	}
	return c, nil
}

// plain 是一个条件值的写法：引号、换行、控制字符去掉（放进搜索语句时整个括在引号里，里面不能再有引号），一个字、一个数字都没有的当成空的。
func plain(value string) string {
	value = strings.Map(func(r rune) rune {
		switch {
		case r == '"' || r == '\\':
			return -1
		case unicode.IsSpace(r) || unicode.IsControl(r):
			return ' '
		}
		return r
	}, value)
	if !strings.ContainsFunc(value, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	return strings.Join(strings.Fields(value), " ")
}

// Letter 是符合条件的一封。
type Letter struct {
	ID      string
	Thread  string // 在哪个会话里
	Sender  string
	Subject string
	Snippet string    // 开头一小段
	URL     string    // 在邮箱里打开它；没有的为空
	At      time.Time // 信上写的日期（寄信的那边写的，会写错）；认不出的是零值
}

// Found 是搜到的、没见过的：新的在前。
type Found struct {
	// Letters 按每一封算：同一个会话里来了几封符合的就是几封，主人自己发的不算
	Letters []Letter
	// Others 是同一个会话里不符合条件的几封（只有编号）：记下来当见过的，下次不用再核对
	Others []string
	// Withheld 是符合条件、邮箱却不给看内容的会话（只有会话的编号，里面有几封看不出来）；见过的也在里面
	Withheld []string
	// Hidden：还有邮箱不给看的，连编号都没给
	Hidden bool
}

// Mailbox 替一个人看他的邮箱。
type Mailbox interface {
	// Ready 判断这个人的邮箱现在看不看得了：看不了的返回下面几种原因。只看这边存着的，不去连邮箱
	Ready(ctx context.Context, person string) error
	// Search 找 since 以来、没见过的信；seen 按编号判断见没见过（Letter.ID、Found.Others），会同时调
	Search(ctx context.Context, person string, conditions Conditions, since time.Time, seen func(id string) bool) (Found, error)
	// Body 是一封信的正文，最多 limit 个字
	Body(ctx context.Context, person string, letter Letter, limit int) (string, error)
}

// 看不了的原因（errors.Is 判断）；别的错误是一时连不上。
var (
	ErrNotConnected = errors.New("没有接邮箱")
	ErrReconnect    = errors.New("邮箱的授权过期了，要重新接入")
	ErrToolOff      = errors.New("主人在连接器里关掉了搜信、读信的工具")
)
