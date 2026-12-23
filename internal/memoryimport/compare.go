package memoryimport

import (
	"context"
	"errors"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/notes"
)

// 比对：整理出来的每一条，和已经记着的、这一份里排在它前面的，有没有说的是同一件事、对不上的。字都一样的代码直接认；别的请模型看，
// 它说重复的一定列给主人看：认错了也不会悄悄丢掉。

// known 是已经记着的一条。
type known struct {
	text   string
	note   int64 // 哪条记事；0 = 是背景、他自己写的大段里的
	always bool  // 每次说话都带着，不会因为放不下漏掉
}

func (s *Service) known(ctx context.Context, person string) ([]known, error) {
	var list []known
	if s.Written != nil {
		for line := range strings.Lines(s.Written(person)) {
			if line = strings.TrimSpace(line); line != "" {
				list = append(list, known{text: line, always: true})
			}
		}
	}
	if s.Background != nil {
		view, _, err := s.Background.View(ctx, person)
		if err != nil {
			return nil, err
		}
		for _, item := range view.Items {
			list = append(list, known{text: item.Text, always: true})
		}
	}
	remembered, err := s.Keeper.All(ctx, person, maxKnown)
	if err != nil {
		return nil, err
	}
	for _, note := range remembered {
		list = append(list, known{text: note.Content, note: note.ID, always: note.Essential})
	}
	used := 0
	for i, one := range list {
		if used += utf8.RuneCountInString(one.text); used > knownRunes {
			s.Logger.Info("已经记着的太多：只拿前面的比", "person", person, "known", len(list), "compared", i)
			return list[:i], nil
		}
	}
	return list, nil
}

// compared 是比对完的草稿，和拿掉了的不该收的。
type compared struct {
	items   []notes.ImportItem
	secrets map[Secret]int
}

// compare 把 drafts 分几批同时比对，标上关系、选好默认的；看出来不该收的拿掉。有一批没比成的（err 不为 nil）照样交回，那一批没有标。
func (s *Service) compare(ctx context.Context, person, id string, drafts []Drafted) (compared, error) {
	list, err := s.known(ctx, person)
	if err != nil {
		return draftsWith(drafts, nil, nil), err
	}
	comparison := Comparison{Known: make([]string, 0, len(list)), Items: make([]string, 0, len(drafts))}
	for _, one := range list {
		comparison.Known = append(comparison.Known, one.text)
	}
	for _, draft := range drafts {
		comparison.Items = append(comparison.Items, draft.Text)
	}
	batches := (len(drafts) + compareBatch - 1) / compareBatch
	if err := s.Store.ImportProgress(ctx, id, true, 0, batches); err != nil {
		return compared{}, err
	}
	var (
		mu       sync.Mutex
		findings []Finding
		failed   []error
		done     int
		work     sync.WaitGroup
		slots    = make(chan struct{}, parallel)
	)
	for from := 0; from < len(drafts); from += compareBatch {
		work.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			batch := Comparison{Known: comparison.Known, Items: comparison.Items[:min(from+compareBatch, len(drafts))], From: from}
			var found []Finding
			err := s.again(ctx, func(ctx context.Context) (err error) {
				found, err = s.Sorter.Compare(ctx, batch)
				return err
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil { // 别的几批照样比：哪一条是密码，看出来一条是一条
				failed = append(failed, err)
				return
			}
			findings, done = append(findings, found...), done+1
			if err := s.Store.ImportProgress(ctx, id, true, done, batches); err != nil && ctx.Err() == nil {
				s.Logger.Warn("记下比对到哪了出错", "import", id, "err", err)
			}
		})
	}
	work.Wait()
	return draftsWith(drafts, list, findings), errors.Join(failed...)
}

// draftsWith 是标好关系、选好默认的草稿。
func draftsWith(drafts []Drafted, list []known, findings []Finding) compared {
	verdicts := make([]*Finding, len(drafts)) // 每一条要写的那一样
	same := map[string]int{}
	for i, one := range list {
		if _, seen := same[bare(one.text)]; !seen {
			same[bare(one.text)] = i
		}
	}
	literal := map[int]bool{}
	for i, draft := range drafts {
		if at, ok := same[bare(draft.Text)]; ok {
			verdicts[i], literal[i] = &Finding{Item: i, Other: at, Relation: notes.ImportDuplicate}, true
		}
	}
	for _, finding := range findings {
		if finding.Relation == notes.ImportRepeated && finding.Secret == "" && finding.Other > finding.Item { // 后面的和前面的一样，不能反过来：不然两条互相指着，都不选
			finding.Item, finding.Other = finding.Other, finding.Item
		}
		if !finding.fits(len(drafts), len(list)) {
			continue
		}
		if held := verdicts[finding.Item]; held == nil || finding.rank() > held.rank() {
			verdicts[finding.Item] = &finding
		}
	}
	out := compared{secrets: map[Secret]int{}}
	positions := make([]int, len(drafts)) // 列出来以后的编号；0 = 没列
	for i, draft := range drafts {
		verdict := verdicts[i]
		if verdict != nil && verdict.Secret != "" {
			out.secrets[verdict.Secret]++
			continue
		}
		positions[i] = len(out.items) + 1
		item := notes.ImportItem{Position: positions[i], Text: draft.Text, Topic: draft.Topic.Shown(), Resident: draft.Carry != memory.CarryNone, Essential: draft.Carry == memory.CarryEssential,
			Choice: notes.ImportAdd}
		switch {
		case verdict == nil:
		case verdict.Relation == notes.ImportRepeated:
			if positions[verdict.Other] != 0 { // 那一条没收的，这一条自己列
				item.Relation, item.RelatedItem, item.Choice = notes.ImportRepeated, positions[verdict.Other], notes.ImportSkip
			}
		default:
			related := list[verdict.Other]
			item.Relation, item.RelatedNote, item.RelatedText, item.Choice = verdict.Relation, related.note, related.text, notes.ImportSkip
			if literal[i] && related.always {
				out.items = append(out.items, item)
				continue
			}
		}
		if item.Essential && item.Relation != notes.ImportConflict { // 忌口、过敏、称呼：说重复的可能认错了，漏掉会出事
			item.Choice = notes.ImportAdd
		}
		out.items = append(out.items, item)
	}
	return out
}

// fits 判断编号对不对得上。
func (f Finding) fits(items, known int) bool {
	switch {
	case f.Item < 0 || f.Item >= items:
		return false
	case f.Secret != "":
		return true
	case f.Relation == notes.ImportRepeated:
		return f.Other >= 0 && f.Other < f.Item
	}
	return f.Relation != "" && f.Other >= 0 && f.Other < known
}

// rank：一条有好几样时写哪一样：不该收的，和已经记着的，和这一份里的。
func (f Finding) rank() int {
	switch {
	case f.Secret != "":
		return 3
	case f.Relation == notes.ImportRepeated:
		return 1
	}
	return 2
}

// bare 是只留下字的样子：不看空白、标点。数字前面的留着：3.5 和 35、-5 和 5 不是一回事。
func bare(text string) string {
	runes := []rune(text)
	kept := make([]rune, 0, len(runes))
	for i, r := range runes {
		beforeDigit := i+1 < len(runes) && unicode.IsDigit(runes[i+1])
		switch {
		case unicode.IsSpace(r) && !(beforeDigit && i > 0 && unicode.IsDigit(runes[i-1])):
		case unicode.IsPunct(r) && !beforeDigit:
		default:
			kept = append(kept, r)
		}
	}
	if len(kept) == 0 {
		return text
	}
	return string(kept)
}
