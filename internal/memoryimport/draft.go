package memoryimport

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
)

// 草稿：主人看、改、点头。

// View 是一份现在的样子。
type View struct {
	notes.Import
	Chosen    int        // 选上的有几条
	Fit       memory.Fit // 照现在选的存，放不放得下；刚存进去的是存的那一下
	ExpiresAt time.Time
}

// CanSave 判断现在能不能存。
func (v View) CanSave() bool {
	return v.State == notes.ImportReady && v.Chosen > 0 && v.Fit.EssentialOver == 0
}

// Choices 是这一条能选的几种，平常默认的在前（永远带着的，说重复也默认记上）。
func Choices(item notes.ImportItem) []notes.ImportChoice {
	switch {
	case item.Relation == "":
		return []notes.ImportChoice{notes.ImportAdd, notes.ImportSkip}
	case item.Relation == notes.ImportConflict && item.RelatedNote != 0:
		return []notes.ImportChoice{notes.ImportSkip, notes.ImportReplace, notes.ImportAdd}
	}
	return []notes.ImportChoice{notes.ImportSkip, notes.ImportAdd}
}

// CarryOf 是这一条要不要每次都带着。
func CarryOf(item notes.ImportItem) memory.Carry {
	return memory.CarryOf(notes.Note{Resident: item.Resident, Essential: item.Essential})
}

// Find 取一份；没有、过期了时 notes.ErrImportNotFound。
func (s *Service) Find(ctx context.Context, person, id string) (View, error) {
	found, err := s.Store.FindImport(ctx, person, id, s.after())
	if err != nil {
		return View{}, err
	}
	return s.view(ctx, found)
}

// Open 是这个人还没了结的那一份（正在整理、等他点头、没整理成）；没有时 ID 为空。
func (s *Service) Open(ctx context.Context, person string) (View, error) {
	open, err := s.Store.OpenImport(ctx, person, s.after())
	if err != nil || open.ID == "" {
		return View{}, err
	}
	view, err := s.Find(ctx, person, open.ID)
	if errors.Is(err, notes.ErrImportNotFound) { // 刚好不要了
		return View{}, nil
	}
	return view, err
}

// view 照现在的情况写：沾着的那条记事改过了就给现在的内容，忘掉了的不再沾着。
func (s *Service) view(ctx context.Context, found notes.Import) (View, error) {
	view := View{Import: found, ExpiresAt: found.CreatedAt.Add(KeepFor)}
	if found.State != notes.ImportReady {
		return view, nil
	}
	var related []int64
	for _, item := range found.Items {
		if item.RelatedNote != 0 {
			related = append(related, item.RelatedNote)
		}
	}
	current := map[int64]string{}
	if len(related) > 0 {
		remembered, err := s.Keeper.Notes(ctx, found.Person, related)
		if err != nil {
			return View{}, err
		}
		for _, note := range remembered {
			if note.DeletedAt.IsZero() {
				current[note.ID] = note.Content
			}
		}
	}
	texts := map[int]string{}
	for _, item := range view.Items {
		texts[item.Position] = item.Text
	}
	for i := range view.Items {
		item := &view.Items[i]
		if item.RelatedItem != 0 {
			item.RelatedText = texts[item.RelatedItem]
		}
		if item.RelatedNote != 0 {
			if item.RelatedText = current[item.RelatedNote]; item.RelatedText == "" {
				item.Relation, item.RelatedNote = "", 0
			}
		}
		if !slices.Contains(Choices(*item), item.Choice) { // 要换掉的那条没了：当成新的记
			item.Choice = notes.ImportAdd
		}
		if item.Choice != notes.ImportSkip {
			view.Chosen++
		}
	}
	var err error
	view.Fit, err = s.Keeper.FitAll(ctx, found.Person, incoming(view.Items))
	return view, err
}

// incoming 是选上的几条。
func incoming(items []notes.ImportItem) []memory.Incoming {
	var chosen []memory.Incoming
	for _, item := range items {
		if item.Choice == notes.ImportSkip {
			continue
		}
		one := memory.Incoming{Content: item.Text, Topic: item.Topic, Carry: CarryOf(item)}
		if item.Choice == notes.ImportReplace {
			one.Replaces = item.RelatedNote
		}
		chosen = append(chosen, one)
	}
	return chosen
}

// Patch 是只改其中几项：nil = 不动。
type Patch struct {
	Text   *string
	Topic  *memorytopic.Topic
	Carry  *memory.Carry
	Choice *notes.ImportChoice
}

// Edit 改草稿里的一条，返回改后的整份。没有这一条、不在等他点头了时 notes.ErrImportNotFound，太长时 memory.ErrTooLong，不能这样选时 ErrUnknownChoice。
func (s *Service) Edit(ctx context.Context, person, id string, position int, patch Patch) (View, error) {
	view, err := s.Find(ctx, person, id)
	if err != nil {
		return View{}, err
	}
	at := slices.IndexFunc(view.Items, func(item notes.ImportItem) bool { return item.Position == position })
	if view.State != notes.ImportReady || at < 0 {
		return View{}, notes.ErrImportNotFound
	}
	item := view.Items[at]
	if patch.Text != nil {
		if item.Text = strings.TrimSpace(*patch.Text); item.Text == "" {
			return View{}, ErrEmpty
		}
		if utf8.RuneCountInString(item.Text) > memory.MaxContentRunes {
			return View{}, memory.ErrTooLong
		}
	}
	if patch.Topic != nil {
		item.Topic = *patch.Topic
	}
	if patch.Carry != nil {
		item.Resident, item.Essential = *patch.Carry != memory.CarryNone, *patch.Carry == memory.CarryEssential
	}
	if patch.Choice != nil {
		if item.Choice = *patch.Choice; !slices.Contains(Choices(item), item.Choice) {
			return View{}, ErrUnknownChoice
		}
	}
	if err := s.Store.EditImportItem(ctx, person, id, item); err != nil {
		return View{}, err
	}
	return s.Find(ctx, person, id)
}

// Save 是主人点头：选上的存进去，算一次改动。revision 是他看着的那一份：改过了时 notes.ErrImportChanged，什么都不存；已经存过的原样返回。
// 永远带着的放不下时 memory.ErrEssentialFull（View 里写着差多少），一条都没选时 ErrNothingChosen。
func (s *Service) Save(ctx context.Context, person, id string, revision int) (View, error) {
	view, err := s.Find(ctx, person, id)
	switch {
	case err != nil, view.State == notes.ImportSaved:
		return view, err
	case view.State != notes.ImportReady || view.Revision != revision:
		return view, notes.ErrImportChanged
	case view.Chosen == 0:
		return view, ErrNothingChosen
	}
	fit, err := s.Keeper.SaveImport(ctx, person, id, revision, incoming(view.Items))
	if err != nil {
		return view, err
	}
	saved, err := s.Find(ctx, person, id)
	saved.Fit = fit
	return saved, err
}

// Discard 是不要了：正在整理的停下，草稿一起删；存进去的不动。
func (s *Service) Discard(ctx context.Context, person, id string) error {
	if err := s.Store.DeleteImport(ctx, person, id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel, sorting := s.running[id]; sorting {
		cancel()
	}
	return nil
}
