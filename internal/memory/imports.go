package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
)

// 一次记好几条（搬过来的，internal/memoryimport）：能不能每次都带着，和一条一条记时同一个规矩，只是一起算。

// Incoming 是一起记的一条；Replaces 不为 0 时换掉已经记着的那一条。
type Incoming struct {
	Content  string
	Topic    memorytopic.Topic
	Carry    Carry
	Replaces int64
}

// Fit 是照这样记，放不放得下。
type Fit struct {
	// EssentialOver：永远带着的超出多少字；大于 0 就一条都存不了（ErrEssentialFull）
	EssentialOver int
	NotCarried    int // 说了要每次带着、放不下的几条：存成用到时再找的
	Demoted       int // 给永远带着的腾地方的几条
}

// placed 是算好了的：每一条存成什么样（顺序和交来的一样），给永远带着的让出地方的几条。
type placed struct {
	notes   []notes.Note
	demoted []notes.Note
	fit     Fit
}

// FitAll 算照 incoming 记放不放得下，什么都不动。
func (k *Keeper) FitAll(ctx context.Context, person string, incoming []Incoming) (Fit, error) {
	placed, err := k.placeAll(ctx, person, incoming)
	return placed.fit, err
}

// placeAll 给一起记的几条找地方：永远带着的先放，放不下的让一般常驻的让出来（旧的先让）；一般的按顺序放，放不下的改成用到时再找。
func (k *Keeper) placeAll(ctx context.Context, person string, incoming []Incoming) (placed, error) {
	resident, err := k.notes.Resident(ctx, person, maxResidentNotes)
	if err != nil {
		return placed{}, err
	}
	var replaced []int64
	for _, one := range incoming {
		if one.Replaces != 0 {
			replaced = append(replaced, one.Replaces)
		}
	}
	olds, err := k.notes.Get(ctx, person, replaced)
	if err != nil {
		return placed{}, err
	}
	resident = slices.DeleteFunc(resident, func(note notes.Note) bool { return slices.Contains(replaced, note.ID) })
	total, essential := 0, 0
	for _, note := range resident {
		runes := utf8.RuneCountInString(note.Content)
		total += runes
		if note.Essential {
			essential += runes
		}
	}
	out := placed{notes: make([]notes.Note, len(incoming))}
	taken := map[int64]bool{} // 几条都要换掉同一条时，第一条换，后面的另外记
	length := func(note notes.Note) int { return utf8.RuneCountInString(note.Content) }
	for i, one := range incoming {
		note := notes.Note{Person: person}
		if at := slices.IndexFunc(olds, func(old notes.Note) bool { return old.ID == one.Replaces }); one.Replaces != 0 && at >= 0 && olds[at].DeletedAt.IsZero() && !taken[one.Replaces] {
			note, taken[one.Replaces] = olds[at], true
			one.Carry = stronger(one.Carry, CarryOf(note)) // 换了说法的忌口还是忌口
		}
		note.Content, note.Source, note.Topic = strings.TrimSpace(one.Content), notes.SourceOwner, one.Topic
		one.Carry.mark(&note)
		if out.notes[i] = note; note.Essential {
			essential, total = essential+length(note), total+length(note)
		}
	}
	out.fit.EssentialOver = max(essential-essentialMaxRunes, 0)
	slices.SortFunc(resident, func(a, b notes.Note) int {
		return cmp.Or(cmp.Compare(rank(b), rank(a)), a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	for _, note := range resident {
		if total <= residentMaxRunes {
			break
		}
		if !note.Essential && note.Person == person {
			total -= length(note)
			note.Resident = false
			out.demoted = append(out.demoted, note)
		}
	}
	for i := range out.notes {
		switch note := &out.notes[i]; {
		case !note.Resident || note.Essential:
		case total+length(*note) > residentMaxRunes:
			note.Resident = false
			out.fit.NotCarried++
		default:
			total += length(*note)
		}
	}
	out.fit.Demoted = len(out.demoted)
	return out, nil
}

// stronger 是两种里带得更勤的那种。
func stronger(a, b Carry) Carry {
	for _, carry := range []Carry{CarryEssential, CarryUsual} {
		if a == carry || b == carry {
			return carry
		}
	}
	return CarryNone
}

// SaveImport 把搬过来的草稿存进去，算一次改动；要换掉的那条已经不在了的当成新的记上。永远带着的放不下时 ErrEssentialFull，什么都不存。
func (k *Keeper) SaveImport(ctx context.Context, person, importID string, revision int, incoming []Incoming) (Fit, error) {
	for _, one := range incoming {
		if err := checkLength(one.Content); err != nil {
			return Fit{}, err
		}
	}
	fit, err := k.saveImport(ctx, person, importID, revision, incoming)
	if err != nil {
		return fit, err
	}
	k.logger.Info("搬过来的存进去了", "person", person, "items", len(incoming), "not_carried", fit.NotCarried, "demoted", fit.Demoted)
	k.Poke() // 向量后台算：一次几十条，不让主人等
	return fit, nil
}

func (k *Keeper) saveImport(ctx context.Context, person, importID string, revision int, incoming []Incoming) (Fit, error) {
	k.changing.Lock()
	defer k.changing.Unlock()
	placed, err := k.placeAll(ctx, person, incoming)
	if err != nil {
		return placed.fit, err
	}
	if placed.fit.EssentialOver > 0 {
		return placed.fit, fmt.Errorf("%w（超出 %d 字）", ErrEssentialFull, placed.fit.EssentialOver)
	}
	imported := notes.ImportedNotes{ID: importID, Revision: revision, Demoted: idsOf(placed.demoted)}
	for _, note := range placed.notes {
		if note.ID != 0 {
			imported.Replace = append(imported.Replace, note)
			continue
		}
		imported.Add = append(imported.Add, notes.NewNote{Person: person, Content: note.Content, Source: note.Source, Resident: note.Resident, Essential: note.Essential, Topic: note.Topic})
	}
	if err := k.notes.ApplyImport(ctx, person, imported); err != nil {
		return placed.fit, err
	}
	for _, note := range imported.Replace {
		k.index.Remove(KindNote, note.Person, note.ID)
	}
	return placed.fit, nil
}
