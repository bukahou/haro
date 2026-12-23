// Package todos 是「要办的」：做完要打勾的事，可以有期限（一个时刻，或者只有日期）、可以重复。和日程、提醒、记忆在同一个库文件里，
// 每次改动记进同一份改动记录（internal/changes），能撤销、找回。
//
//   - 重复的只存眼下这一次：打勾 = 这一次办完，按规则另建下一次，两条是一次改动，撤销时一起回去。忘了打勾、又轮到了的，
//     这一件就是新的那一次，上一次不另外留着：眼下是哪一次只在 Todo.asOf 判断，按问的时候现算，不改库里存的。
//   - 「今天到期」「过期」按 location（服务端的时区）的日子算，只在 Todo.StandingAt 判断。
//   - 到期那天还没办的，几件并成一句，由提醒的调度（internal/reminders）说出来：什么时候催、催哪几件每次现算（nags.go），
//     改了、办完了、换了时区都跟着变，不另外挂着。
package todos

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/teambition/rrule-go"

	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/recurrence"
)

// 上限（定值）。
const (
	MaxTitleRunes = 200
	MaxNotesRunes = 2000
	// MaxOpenPerPerson：每人没办的最多这么多件（表要有上限）
	MaxOpenPerPerson = 500
)

// 从哪记的。
const (
	SourceChat = "chat" // 和 haro 说的（家里、打字的对话）
	SourceApp  = "app"  // 在 App、网页里记的
)

// 错误（App 的接口按它们给状态）。
var (
	ErrNotFound = errors.New("没有这一件要办的")
	ErrInvalid  = errors.New("要办的不合规")
	ErrFull     = fmt.Errorf("没办的已经有 %d 件，放不下了：先办掉、删掉一些", MaxOpenPerPerson)
	ErrDone     = errors.New("这一件已经办完了")
	ErrNotDone  = errors.New("这一件本来就没办完")
	// ErrNextMoved：重复的要取消打勾，得把打勾时出来的下一次收回去，可是下一次已经改过、办完了：收回去会把那些丢掉
	ErrNextMoved = errors.New("打勾以后出来的下一次已经改过或办完了，取消不了这一次的打勾")
)

// Deadline 是期限。DateOnly：只有日期，At 是那一天 00:00 UTC（只当日期用，换了时区还是那一天）；不然是一个时刻。零值 = 没有期限。
type Deadline struct {
	At       time.Time
	DateOnly bool
}

// OnDate 是只有日期的期限：t 在它自己时区里的那一天。
func OnDate(t time.Time) Deadline { return Deadline{At: dateOf(t), DateOnly: true} }

// At 是有钟点的期限。
func At(t time.Time) Deadline { return Deadline{At: t.UTC().Truncate(time.Second)} }

// IsZero 判断是不是没有期限。
func (d Deadline) IsZero() bool { return d.At.IsZero() }

// Equal 判断两个期限是不是一样。
func (d Deadline) Equal(other Deadline) bool {
	return d.DateOnly == other.DateOnly && d.At.Equal(other.At)
}

// Day 是期限在哪一天（有钟点的按 location 的日子），写成那一天的 00:00 UTC，只用来比日期。
func (d Deadline) Day(location *time.Location) time.Time {
	if d.DateOnly {
		return dateOf(d.At.UTC())
	}
	return dateOf(d.At.In(location))
}

// dateOf 是 t 在它自己时区里的那一天，写成 00:00 UTC。
func dateOf(t time.Time) time.Time {
	year, month, day := t.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// Repeat 是怎么重复。零值 = 不重复。
type Repeat struct {
	Rule string // RRULE 一行
	// First 是规则从哪一次数起，Slot 是眼下这一条是其中的哪一次；DateOnly：每一次只有日期。
	// 只把这一次的期限挪了的，Slot 不变：下一次照原来的规则出
	First, Slot time.Time
	DateOnly    bool
}

// Todo 是一件要办的。时间都是 UTC。
type Todo struct {
	ID           int64
	Person       string
	Title, Notes string
	Due          Deadline
	Repeat       Repeat
	Previous     int64     // 重复的：哪一条打了勾以后出来的；0 = 主人记的
	DoneAt       time.Time // 零值 = 还没办
	Source       string
	Language     string // 记的时候的语言
	// FromOutside：标题、备注是模型看得到别人写的内容（网页、邮件……）时写下的，交给模型时照样当成别人写的
	FromOutside          bool
	CreatedAt, UpdatedAt time.Time
}

// Repeats 判断是不是重复的。
func (t Todo) Repeats() bool { return t.Repeat.Rule != "" }

// Done 判断办完了没有。
func (t Todo) Done() bool { return !t.DoneAt.IsZero() }

// Standing 是一件要办的现在算哪一种。
type Standing string

// 哪一种。今天到期、有钟点的，钟点过了也还算今天的，那一天过完才算过期。
const (
	StandingOverdue Standing = "overdue" // 到期那天已经过去了，还没办
	StandingToday   Standing = "today"   // 今天到期
	StandingLater   Standing = "later"   // 以后到期
	StandingUndated Standing = "undated" // 没有期限
	StandingDone    Standing = "done"    // 办完了
)

// StandingAt 判断 now 时算哪一种（日子按 location）。
func (t Todo) StandingAt(now time.Time, location *time.Location) Standing {
	switch {
	case t.Done():
		return StandingDone
	case t.Due.IsZero():
		return StandingUndated
	}
	switch days := t.Due.daysFrom(now, location); {
	case days < 0:
		return StandingOverdue
	case days == 0:
		return StandingToday
	}
	return StandingLater
}

// comesAfter 判断期限是不是比 other 晚：先比哪一天；同一天的，两边都有钟点才分先后（只有日期的是一整天）。
func (d Deadline) comesAfter(other Deadline, location *time.Location) bool {
	if order := d.Day(location).Compare(other.Day(location)); order != 0 {
		return order > 0
	}
	return !d.DateOnly && !other.DateOnly && d.At.After(other.At)
}

// daysFrom 是期限那天离 now 那天还有几天（日子按 location）；过去了的是负的。
func (d Deadline) daysFrom(now time.Time, location *time.Location) int {
	return int(d.Day(location).Sub(dateOf(now.In(location))) / (24 * time.Hour)) // 两边都是 00:00 UTC，正好整天
}

// ruleFields 是要办的重复规则、期限不对时怎么报（核对本身和日程共用）。
var ruleFields = recurrence.Fields{Invalid: ErrInvalid, Start: "due", StartInText: "期限"}

// normalize 整理、核对内容：标题一行、不空不太长，备注不太长，重复的要有期限。
func (t *Todo) normalize() error {
	t.Title, t.Notes = strings.Join(strings.Fields(t.Title), " "), strings.TrimSpace(t.Notes)
	if !t.Due.IsZero() {
		if t.Due.DateOnly {
			t.Due = OnDate(t.Due.At.UTC())
		} else {
			t.Due = At(t.Due.At)
		}
		if err := ruleFields.CheckTime(t.Due.At); err != nil {
			return err
		}
	}
	switch {
	case t.Title == "":
		return fieldissue.InBody(ErrInvalid, "required", nil, "标题不能为空", "title")
	case utf8.RuneCountInString(t.Title) > MaxTitleRunes:
		return fieldissue.InBody(ErrInvalid, "maxLength", map[string]string{"limit": strconv.Itoa(MaxTitleRunes)},
			fmt.Sprintf("标题最多 %d 字", MaxTitleRunes), "title")
	case utf8.RuneCountInString(t.Notes) > MaxNotesRunes:
		return fieldissue.InBody(ErrInvalid, "maxLength", map[string]string{"limit": strconv.Itoa(MaxNotesRunes)},
			fmt.Sprintf("备注最多 %d 字", MaxNotesRunes), "notes")
	case t.Repeats() && t.Due.IsZero():
		return fieldissue.InBody(ErrInvalid, "required", nil, "重复的要有期限（这一次是什么时候）", "due")
	}
	return nil
}

// repeatFrom 是从 due 这一次起按 rule 重复（due 要是规则里的一次）。
func repeatFrom(rule string, due Deadline, location *time.Location, now time.Time) (Repeat, error) {
	repeat := Repeat{Rule: strings.TrimSpace(rule), First: due.At, Slot: due.At, DateOnly: due.DateOnly}
	if repeat.Rule == "" {
		return Repeat{}, nil
	}
	return repeat, ruleFields.Check(repeat.Rule, repeat.First, repeat.location(location), now)
}

// location 是规则里的钟点、日子按哪个时区：只有日期的按存的那一天。
func (r Repeat) location(home *time.Location) *time.Location {
	if r.DateOnly {
		return time.UTC
	}
	return home
}

// parse 解析规则（钟点、日子按 home）。
func (r Repeat) parse(home *time.Location) (*rrule.RRule, error) {
	return ruleFields.Parse(r.Rule, r.First, r.location(home))
}

// arrived 是到 now 为止最近轮到的一次：今天有的，是今天到了点的最后一次，都没到点的是今天第一次；今天没有的，是以前的最后一次。
// 一次都没轮到的是零值。
func (r Repeat) arrived(rule *rrule.RRule, now time.Time, home *time.Location) time.Time {
	today := dateOf(now.In(home))
	if r.DateOnly {
		return rule.Before(today, true)
	}
	last := rule.Before(now, true)
	if !last.IsZero() && dateOf(last.In(home)).Equal(today) {
		return last
	}
	if upcoming := rule.After(now, false); !upcoming.IsZero() && dateOf(upcoming.In(home)).Equal(today) {
		return upcoming
	}
	return last
}

// after 是这一次在 now 办完以后的下一次：规则里在它之后、还没轮到的第一次。轮到了的（今天那次、过期的几次）都跟着这一次算办完了。
// 到头了（写明次数、截止的）返回 false。
func (r Repeat) after(now time.Time, home *time.Location) (Repeat, bool, error) {
	rule, err := r.parse(home)
	if err != nil {
		return Repeat{}, false, err
	}
	passed := r.arrived(rule, now, home)
	if r.Slot.After(passed) {
		passed = r.Slot
	}
	next := rule.After(passed, false)
	if next.IsZero() {
		return Repeat{}, false, nil
	}
	r.Slot = next.UTC()
	return r, true, nil
}

// deadline 是眼下这一次照规则的期限。
func (r Repeat) deadline() Deadline { return Deadline{At: r.Slot, DateOnly: r.DateOnly} }

// asOf 是这一件到 now 时的样子。没办完的重复的，规则里又轮到了一次、眼下的期限已经在它之前：这一件就是新轮到的那一次（期限跟着换），
// 上一次不另外留着；没轮到的日子还是原来那次。把期限挪到了更后面的，照挪的。先按早的时间算、再按晚的时间算，和直接按晚的算一样。
func (t Todo) asOf(now time.Time, home *time.Location) (Todo, error) {
	if t.Done() || !t.Repeats() || t.Due.daysFrom(now, home) > 0 {
		return t, nil
	}
	rule, err := t.Repeat.parse(home)
	if err != nil {
		return t, err
	}
	latest := t.Repeat
	latest.Slot = latest.arrived(rule, now, home).UTC()
	if latest.Slot.After(t.Repeat.Slot) && latest.deadline().comesAfter(t.Due, home) {
		t.Due, t.Repeat = latest.deadline(), latest
	}
	return t, nil
}

// next 是这一件在 now 打勾以后该出来的下一次；不重复的、到头了的返回 false。
func (t Todo) next(now time.Time, home *time.Location) (Todo, bool, error) {
	if !t.Repeats() {
		return Todo{}, false, nil
	}
	repeat, ok, err := t.Repeat.after(now, home)
	if err != nil || !ok {
		return Todo{}, false, err
	}
	return Todo{Person: t.Person, Title: t.Title, Notes: t.Notes, Due: repeat.deadline(), Repeat: repeat, Previous: t.ID, Source: t.Source,
		Language: t.Language, FromOutside: t.FromOutside, CreatedAt: now, UpdatedAt: now}, true, nil
}

// untouchedSince 判断这一件（previous 打勾以后出来的）还是不是刚出来的样子：没改过、没办完。
func (t Todo) untouchedSince(previous Todo) bool {
	return !t.Done() && t.Title == previous.Title && t.Notes == previous.Notes && t.Due.Equal(t.Repeat.deadline()) &&
		t.Repeat.Rule == previous.Repeat.Rule && t.Repeat.First.Equal(previous.Repeat.First) && t.Repeat.DateOnly == previous.Repeat.DateOnly
}

// byDue 把先到期的排在前面，没有期限的在最后（先记的在前）。
func byDue(location *time.Location) func(a, b Todo) int {
	return func(a, b Todo) int {
		if a.Due.IsZero() != b.Due.IsZero() {
			if a.Due.IsZero() {
				return 1
			}
			return -1
		}
		return cmp.Or(a.Due.Day(location).Compare(b.Due.Day(location)), a.clockRank().Compare(b.clockRank()), cmp.Compare(a.ID, b.ID))
	}
}

// clockRank 是同一天里的先后：有钟点的按时刻，只有日期的在最后（那一天里什么时候都行）。
func (t Todo) clockRank() time.Time {
	if t.Due.DateOnly {
		return t.Due.At.AddDate(0, 0, 2)
	}
	return t.Due.At
}
