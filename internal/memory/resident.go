package memory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/notes"
)

// 常驻记忆：每轮附在情况说明里的那几条。放得下的都带着；放不下时不悄悄丢，由记、改的那一次当场告诉主人（Outcome）。

// Carry 是一条记忆要不要每轮带着，由模型在记、改的时候标。
type Carry string

// 要不要每轮带着。
const (
	CarryEssential Carry = "essential" // 永远带着：忌口、过敏、怎么称呼
	CarryUsual     Carry = "usual"     // 每次说话都该记着的（作息、习惯）：放得下就带
	CarryNone      Carry = "none"      // 用到时按意思找
)

// Valid 判断是不是认得的写法。
func (c Carry) Valid() bool { return c == CarryEssential || c == CarryUsual || c == CarryNone }

// CarryOf 是一条记忆现在标的是哪种。
func CarryOf(note notes.Note) Carry {
	switch {
	case !note.Resident:
		return CarryNone
	case note.Essential:
		return CarryEssential
	}
	return CarryUsual
}

func (c Carry) mark(note *notes.Note) {
	note.Resident, note.Essential, note.Judged = c != CarryNone, c == CarryEssential, true
}

const (
	// residentMaxRunes：每轮一共带多少字的记忆（全家共用的也算；每轮都发给模型，多了每轮都多花钱），不限条数。
	// essentialMaxRunes：其中永远带着的最多多少字。来历：用户 2026-12-22 定的 1,500 字
	residentMaxRunes  = 1500
	essentialMaxRunes = 1000
	// maxResidentNotes 是一次最多读几条常驻的（一条至少一个字，放得下的不会比字数多；再多的只是数个数）
	maxResidentNotes = 10_000
)

// ErrEssentialFull：永远带着的已经满了，这一条没记（没改）。
var ErrEssentialFull = errors.New("永远带着的记忆满了")

// Outcome 是记、改一条的结果。
type Outcome struct {
	notes.Note
	// NotCarried：说了要每轮带着，但放不下：存成了用到时再找的
	NotCarried bool
	// Demoted 是给它（永远带着的）腾地方、改成用到时再找的几条
	Demoted []notes.Note
}

// rank 是常驻的先后（小的先带）：永远带着的；没标过的（以前记的，说不定就是忌口）；标过、不是永远带着的。
func rank(note notes.Note) int {
	switch {
	case note.Essential:
		return 0
	case !note.Judged:
		return 1
	}
	return 2
}

// carried 分出这一轮带上的和放不下的。同一档里新的在前（交来的就是新的在前）；放不下的跳过，后面短的照样带：一条长的不能把别的都挤掉。
func carried(resident []notes.Note) (carried, leftOut []notes.Note, used int) {
	ordered := slices.Clone(resident)
	slices.SortStableFunc(ordered, func(a, b notes.Note) int { return cmp.Compare(rank(a), rank(b)) })
	for _, note := range ordered {
		length := utf8.RuneCountInString(note.Content)
		if used+length > residentMaxRunes {
			leftOut = append(leftOut, note)
			continue
		}
		used += length
		carried = append(carried, note)
	}
	return carried, leftOut, used
}

// ResidentUsage 是常驻的记忆用了多少字、最多多少字，和哪几条放不下、这一轮没带上（编号）。
type ResidentUsage struct {
	Used, Max int
	LeftOut   []int64
}

// Residents 是 person 的常驻记忆占用（App 的清单、恢复以后看带没带上）。
func (k *Keeper) Residents(ctx context.Context, person string) (ResidentUsage, error) {
	resident, err := k.notes.Resident(ctx, person, maxResidentNotes)
	if err != nil {
		return ResidentUsage{}, err
	}
	_, leftOut, used := carried(resident)
	usage := ResidentUsage{Used: used, Max: residentMaxRunes}
	for _, note := range leftOut {
		usage.LeftOut = append(usage.LeftOut, note.ID)
	}
	return usage, nil
}

// place 给要记（改成）的这一条找地方，调用方拿着 changing：放不下的一般常驻改成不常驻；永远带着的超过自己的上限时 ErrEssentialFull，
// 没超过、但总数放不下时，交回 person 自己的、要让出来的几条（一般的先让，旧的先让）。
func (k *Keeper) place(ctx context.Context, person string, note *notes.Note) (demoted []notes.Note, notCarried bool, err error) {
	if !note.Resident {
		return nil, false, nil
	}
	resident, err := k.notes.Resident(ctx, person, maxResidentNotes)
	if err != nil {
		return nil, false, err
	}
	resident = slices.DeleteFunc(resident, func(other notes.Note) bool { return other.ID == note.ID })
	length := utf8.RuneCountInString(strings.TrimSpace(note.Content))
	total, essential := length, length
	for _, other := range resident {
		runes := utf8.RuneCountInString(other.Content)
		total += runes
		if other.Essential {
			essential += runes
		}
	}
	if !note.Essential {
		if total > residentMaxRunes {
			note.Resident = false
			return nil, true, nil
		}
		return nil, false, nil
	}
	if essential > essentialMaxRunes {
		return nil, false, fmt.Errorf("%w（一共最多 %d 字）", ErrEssentialFull, essentialMaxRunes)
	}
	slices.SortFunc(resident, func(a, b notes.Note) int {
		return cmp.Or(cmp.Compare(rank(b), rank(a)), a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	for _, other := range resident {
		if total <= residentMaxRunes {
			break
		}
		if other.Essential || other.Person != person {
			continue
		}
		total -= utf8.RuneCountInString(other.Content)
		other.Resident = false
		demoted = append(demoted, other)
	}
	return demoted, false, nil
}

func idsOf(list []notes.Note) []int64 {
	var ids []int64
	for _, note := range list {
		ids = append(ids, note.ID)
	}
	return ids
}

// Brief 实现 brain.Briefer：这个人的（和全家共用的）常驻记忆，每轮附在情况说明里，永远带着的在前，一共 residentMaxRunes 字以内。
// 读不出来时记警告，这一轮不附（模型照样能用工具查）。
func (k *Keeper) Brief(person string) brain.Briefing {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	resident, err := k.notes.Resident(ctx, person, maxResidentNotes)
	if err != nil {
		k.logger.Warn("读常驻记忆失败：这一轮不附", "person", person, "err", err)
		return brain.Briefing{}
	}
	var lines []string
	with, leftOut, _ := carried(resident)
	if len(leftOut) > 0 { // 记、改的时候已经告诉过主人；撤销、恢复回来的也可能放不下
		k.logger.Info("常驻记忆放不下：有几条这一轮没带上", "person", person, "left_out", len(leftOut), "max_runes", residentMaxRunes)
	}
	if !k.AutoMemory(person) {
		lines = append(lines, "主人关了自动记：只记、只改他明说让你记、让你改的，不要自己主动记、主动改；别提起这个开关。")
	}
	items := make([]string, 0, len(with))
	for _, note := range with {
		items = append(items, fmt.Sprintf("%s（#%d）", note.Content, note.ID))
	}
	if len(items) > 0 {
		lines = append(lines, "一直记着的事（常驻记忆，括号里是编号；用得上时自然地用，不用特意提起）："+strings.Join(items, "；"))
	}
	return brain.Briefing{Lines: lines}
}
