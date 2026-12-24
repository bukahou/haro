package outgoingmail

import (
	"net/mail"
	"slices"
	"strings"
	"unicode"
)

// Address 是一个收件人：完整的地址，和显示的名字（可以没有）。
type Address struct {
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
}

// normalized 核对、整理一个地址：要是完整的、只有英文写法的一个地址（别的文字能写得和英文字母一模一样）；名字见 displayName。
func (a Address) normalized() (Address, bool) {
	text := strings.TrimSpace(a.Address)
	parsed, err := mail.ParseAddress(text)
	if err != nil || parsed.Name != "" || parsed.Address != text || strings.ContainsFunc(text, func(r rune) bool { return r > unicode.MaxASCII || r <= ' ' }) {
		return Address{}, false
	}
	local, domain, _ := strings.Cut(text, "@")
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, "[") || strings.HasPrefix(local, `"`) {
		return Address{}, false
	}
	return Address{Address: local + "@" + strings.ToLower(domain), Name: displayName(a.Name)}, true
}

// key 是拿来对照的写法：不分大小写。
func (a Address) key() string { return strings.ToLower(a.Address) }

func contains(list []Address, address Address) bool {
	return slices.ContainsFunc(list, func(one Address) bool { return one.key() == address.key() })
}

// Mark 是一个收件人要给主人标出来的。
type Mark string

// 要标出来的几种；写进契约（MailRecipient.marks）。
const (
	MarkFirstTime     Mark = "first_time"      // 以前没给这个地址发过信（收到过他的不算，回信也一样标）
	MarkLooksLike     Mark = "looks_like"      // 看起来像 Like 那个人，地址不一样
	MarkNotInOriginal Mark = "not_in_original" // 回信时：原信里没有他，是另外加的
	MarkFromOutside   Mark = "from_outside"    // 主人没写过这个地址，是 haro 从邮件、网页里找来的
)

// Notes 是一版里要给主人标出来的。
type Notes struct {
	Recipients []RecipientNote `json:"recipients,omitempty"` // 有要标的才在里面
	// Links 是正文里主人没写过的网址：可能是从别人写的内容里抄来的
	Links []string `json:"links,omitempty"`
	// LeftOut 是回信时没有发给的、写信来的人（换成了别人）
	LeftOut []Address `json:"left_out,omitempty"`
	Review  Review    `json:"review,omitzero"`
}

// Review 是核对的结果（见 Proofreader）：都是信里的原话。
type Review struct {
	Done     bool           `json:"done"`               // false = 没有核对过、没核对成
	Unsaid   []string       `json:"unsaid,omitempty"`   // 主人没说过的事
	Blanks   []string       `json:"blanks,omitempty"`   // 留着要他填的空：填上以前发不了
	Weekdays []WrongWeekday `json:"weekdays,omitempty"` // 写错了星期几的日期
	Clashes  []Clash        `json:"clashes,omitempty"`  // 前后对不上的两处
}

// RecipientNote 是一个收件人的标记。
type RecipientNote struct {
	Address string `json:"address"`
	Marks   []Mark `json:"marks"`
	Like    string `json:"like,omitempty"` // MarkLooksLike：像哪个地址
}

// Of 是这个地址的标记。
func (n Notes) Of(address Address) RecipientNote {
	for _, note := range n.Recipients {
		if strings.EqualFold(note.Address, address.Address) {
			return note
		}
	}
	return RecipientNote{Address: address.Address}
}

// 差几个字以内算像（定值）：@ 前面至少 minLocalForTypo 长的差一个字、域名至少 minDomainForTypo 长的差 maxDomainTypo 个字；短的差一个字很平常（li@、lu@）。
const (
	minLocalForTypo  = 5
	minDomainForTypo = 10
	maxDomainTypo    = 2
)

// looksLike 在 known 里找一个看起来是同一个人、地址却不一样的：显示的名字一样，写出来看着一样，域名只差一点，同一个域名里只差一个字。
// inTalk：known 是同一封信里的人，这时 @ 前面一样、换了一家邮箱的也算（平常的不算：各家都有 support@）。
func looksLike(address Address, known []Address, inTalk bool) (like Address, found bool) {
	local, domain, _ := strings.Cut(address.key(), "@")
	if contains(known, address) {
		return Address{}, false
	}
	for _, one := range known {
		knownLocal, knownDomain, _ := strings.Cut(one.key(), "@")
		sameLocal, sameDomain := drawn(local) == drawn(knownLocal), domain == knownDomain
		closeDomain := drawn(domain) == drawn(knownDomain) || min(len(domain), len(knownDomain)) >= minDomainForTypo && distance(domain, knownDomain) <= maxDomainTypo
		switch {
		case address.Name != "" && strings.EqualFold(address.Name, one.Name),
			!sameDomain && closeDomain,
			!sameDomain && sameLocal && inTalk && len(local) >= minLocalForTypo,
			sameDomain && sameLocal,
			sameDomain && len(knownLocal) >= minLocalForTypo && distance(local, knownLocal) == 1:
			return one, true
		}
	}
	return Address{}, false
}

// drawnAlike 是写出来看着一样的几个字。
var drawnAlike = strings.NewReplacer("rn", "m", "vv", "w", "0", "o", "1", "l", "i", "l", "5", "s", "-", "", "_", "", ".", "")

// drawn 是「看着是什么样」：看着一样的字写成同一个。
func drawn(text string) string { return drawnAlike.Replace(text) }

// distance 是两段字差几个字（加、减、换各算一个）。
func distance(a, b string) int {
	previous := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := range len(a) {
		current := make([]int, len(b)+1)
		current[0] = i + 1
		for j := range len(b) {
			cost := 1
			if a[i] == b[j] {
				cost = 0
			}
			current[j+1] = min(previous[j]+cost, previous[j+1]+1, current[j]+1)
		}
		previous = current
	}
	return previous[len(b)]
}
