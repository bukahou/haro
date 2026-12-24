package outgoingmail

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 核对：每写好一版，另请一个代理看正文里有没有主人没说过的事、留着要他填的空、写错的日期。发出去收不回来，写信的模型自己看不出自己多写了什么。
// 代理只交回正文里的原话；原话在不在、那天到底星期几由这里核对。没核对成不拦着发，照实写明。

// Proofreader 核对一版写的（代理「核对邮件」）。
type Proofreader interface {
	Proofread(ctx context.Context, proof Proof) (Findings, error)
}

// Proof 是要核对的一版。
type Proof struct {
	Subject, Body string
	Reply         *Reply // nil = 新写的
	// ByOwner：主人自己在 App 里改的，不核对「他没说过」
	ByOwner bool
	// Talk 是写这一版的那条对话里主人和 haro 说的话，早的在前
	Talk []Line
	// Previous 是上一版的正文，他看过、核对过：里面的事当他说过的，PreviousUnsaid 那几处除外；空 = 没有上一版
	Previous       string
	PreviousUnsaid []string
	Now            time.Time // 按家里的时区
}

// Line 是对话里的一句。
type Line struct {
	ByOwner bool // false = haro 说的
	Text    string
}

// Findings 是代理交回的，还没核对。
type Findings struct {
	Unsaid, Blanks []string
	Weekdays       []WeekdayClaim
	Clashes        []Clash
}

// WeekdayClaim 是信里写着的一个带星期几的日期。
type WeekdayClaim struct {
	Quote   string
	Date    time.Time // 哪一天（只看年月日）
	Written time.Weekday
}

// Clash 是信里前后对不上的两处。
type Clash struct {
	One   string `json:"one"`
	Other string `json:"other"`
}

// WrongWeekday 是写错了星期几的一处：Date（年月日，UTC）那天不是 Written。
type WrongWeekday struct {
	Quote   string       `json:"quote"`
	Date    time.Time    `json:"date"`
	Written time.Weekday `json:"written"`
}

const (
	// proofTimeout 是核对一次最多等多久：主人在等草稿出来，等不到就当没核对过。定值
	proofTimeout = 20 * time.Second
	// maxQuotes、maxQuoteRunes：一种最多列几处、一处最多几个字（多了没人看）。定值
	maxQuotes     = 6
	maxQuoteRunes = 80
	// weekdaysBefore、weekdaysAfter：信里的日期在今天前后多远以内才核对星期几。合起来不到一年，同一个月日只有一个，年份认错了也对不上别的那天。定值
	weekdaysBefore = 62 * 24 * time.Hour
	weekdaysAfter  = 300 * 24 * time.Hour
)

// ProofreadWith 开始核对每一版（组装时调一次，在有人用以前）；没有时每一版都写成没核对过。
func (s *Service) ProofreadWith(proofreader Proofreader) { s.proofreader = proofreader }

// proofread 核对这一版，返回要标出来的；previous 是改的哪一版（nil = 新起草的）。
func (s *Service) proofread(ctx context.Context, person string, author Author, content Content, reply *Reply, evidence Evidence, previous *Mail) Review {
	proof := Proof{Subject: content.Subject, Body: content.Body, Reply: reply, ByOwner: author == AuthorOwner, Now: s.Now().In(s.Location)}
	if previous != nil {
		before := previous.Notes.Review
		if before.Done && previous.Content.Subject == content.Subject && previous.Content.Body == content.Body { // 只动了收件人
			return before
		}
		if before.Done || previous.Author == AuthorOwner {
			proof.Previous, proof.PreviousUnsaid = previous.Content.Body, before.Unsaid
		}
	}
	if evidence != nil {
		proof.Talk = evidence.Talk()
	}
	review := Review{}
	if s.proofreader != nil {
		asking, cancel := context.WithTimeout(brain.WithBillingPerson(ctx, person), proofTimeout)
		defer cancel()
		found, err := s.proofreader.Proofread(asking, proof)
		if err != nil {
			s.Logger.Warn("没核对成邮件写的：照样能发，写明没核对过", "person", person, "kind", errorKind(err))
		} else {
			review = checked(found, content, proof.Now)
		}
	}
	if author == AuthorOwner { // 他没动过的那几处照样标着
		review.Unsaid = nil
		if previous != nil {
			review.Unsaid = quotedIn(previous.Notes.Review.Unsaid, content)
		}
	}
	return review
}

// checked 只留下核对得上的：原话真的在信里，日期那天真的不是信里写的星期几。
func checked(found Findings, content Content, now time.Time) Review {
	review := Review{Done: true, Blanks: quotedIn(found.Blanks, content)}
	review.Unsaid = slices.DeleteFunc(quotedIn(found.Unsaid, content), func(quote string) bool { // 空着的已经另外说了
		return slices.ContainsFunc(review.Blanks, func(blank string) bool { return strings.Contains(quote, blank) || strings.Contains(blank, quote) })
	})
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	for _, claim := range found.Weekdays {
		quote := quotedIn([]string{claim.Quote}, content)
		date := time.Date(claim.Date.Year(), claim.Date.Month(), claim.Date.Day(), 0, 0, 0, 0, time.UTC)
		if len(quote) == 1 && date.Weekday() != claim.Written && date.After(today.Add(-weekdaysBefore)) && date.Before(today.Add(weekdaysAfter)) && len(review.Weekdays) < maxQuotes {
			review.Weekdays = append(review.Weekdays, WrongWeekday{Quote: quote[0], Date: date, Written: claim.Written})
		}
	}
	for _, clash := range found.Clashes {
		if quotes := quotedIn([]string{clash.One, clash.Other}, content); len(quotes) == 2 && len(review.Clashes) < maxQuotes {
			review.Clashes = append(review.Clashes, Clash{One: quotes[0], Other: quotes[1]})
		}
	}
	return review
}

// quotedIn 是 quotes 里真的写在信里的（主题或者正文，不看换行、空格），一样的只留一处，太长的截短。
func quotedIn(quotes []string, content Content) []string {
	oneLine := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	texts := []string{oneLine(content.Subject), oneLine(content.Body)}
	var kept []string
	for _, quote := range quotes {
		quote = strings.TrimSuffix(oneLine(quote), cutMark)
		if quote == "" || !slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, quote) }) {
			continue
		}
		if short := brain.HeadRunes(quote, maxQuoteRunes); short != quote {
			quote = short + cutMark
		}
		if !slices.Contains(kept, quote) && len(kept) < maxQuotes {
			kept = append(kept, quote)
		}
	}
	return kept
}

// cutMark 接在截短了的原话后面。
const cutMark = "……"
