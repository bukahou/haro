// Package memorybook 是「haro 记得的」那一页：把记住的事（internal/memory）和从对话里整理的背景（internal/backstory）合在一起，按内容分成五组，
// 不管从哪来都用同一套编号改、换组、去掉、找回。东西还存在原来的两处，只在读的时候合；主人自己写的大段资料由接口那一层放进「你」「家里」。
//
// 另外管：最近新记的和看没看过、整份开关自动记、「刚才那段别记」、「你记得我什么」挑要紧的，和后台的整理（tidy.go：补分组、快放不下时把说同一件事的合起来）。
package memorybook

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/retention"
)

// 一页的几个数（定值）。
const (
	// recentFor：haro 自己记下的，几天以内算「最近新记的」；没看过的不管多久都算
	recentFor = 7 * 24 * time.Hour
	// maxRecent、maxRemoved、maxItems：这几处最多列几条。记住的事平常几十条，一千条只是防万一
	maxRecent  = 50
	maxRemoved = 50
	maxItems   = 1000
	// MaxSkippedTurns：「刚才那段别记」一次最多几轮。来历：App 第 9 批的方案
	MaxSkippedTurns = 10
	// maxFound：搜到的最多给几条
	maxFound = 50
)

// 错误。
var (
	ErrNotFound = errors.New("记忆页上没有这一条")
	// ErrFixedCarry：背景总是带着，改不了
	ErrFixedCarry = errors.New("从对话里整理的背景总是带着，不能改成别的")
	// ErrUnavailable：没开这一块（没有对话库）
	ErrUnavailable = errors.New("没开对话记录：做不了这件事")
)

// Origin 是谁记的。
type Origin string

// 谁记的。
const (
	OriginOwner Origin = "owner" // 主人说的、写的、改过的
	OriginHaro  Origin = "haro"  // haro 自己记的
)

// CarryAlways 是背景：总是带着，不能改。别的见 memory.Carry。
const CarryAlways memory.Carry = "always"

// Place 是哪条对话的哪一轮说的。
type Place struct {
	Thread string
	Seq    int64
	At     time.Time // 说话的时间
	Title  string    // 那条对话的标题；语音那条、还没起的为空
}

// Item 是页上的一条。
type Item struct {
	ID         string
	Topic      memorytopic.Topic // 放在哪一组（没分的已经放进「记下的东西」）
	Text       string
	Origin     Origin
	RecordedAt time.Time
	EditedAt   time.Time // 零值 = 没改过
	Said       *Place    // nil = 不知道，或者那条对话删了
	Carry      memory.Carry
	New        bool // haro 自己记的、主人还没看过
	RemovedAt  time.Time
	Until      time.Time // 去掉了的：什么时候彻底删；零值 = 一直留着
}

// Notes 是记住的事（memory.Keeper 实现）。
type Notes interface {
	All(ctx context.Context, person string, limit int) ([]notes.Note, error)
	Notes(ctx context.Context, person string, ids []int64) ([]notes.Note, error)
	Forgotten(ctx context.Context, person string, limit int) ([]notes.Note, error)
	Search(ctx context.Context, person, query string) ([]notes.Note, error)
	Rewrite(ctx context.Context, person string, id int64, content *string, carry *memory.Carry) (memory.Outcome, error)
	Forget(ctx context.Context, person string, id int64) (notes.Note, error)
	Restore(ctx context.Context, person string, id int64) (notes.Note, error)
	SetTopic(ctx context.Context, person string, id int64, topic memorytopic.Topic) error
	FillTopic(ctx context.Context, person string, id int64, topic memorytopic.Topic) error
	Untopiced(ctx context.Context, person string, limit int) ([]notes.Note, error)
	NewByModel(ctx context.Context, person string, since time.Time, limit int) ([]notes.Note, error)
	Unseen(ctx context.Context, person string) (int, error)
	MarkSeen(ctx context.Context, person string, ids []int64) error
	Residents(ctx context.Context, person string) (memory.ResidentUsage, error)
	Crowding(ctx context.Context, person string) (memory.Crowding, error)
	Combine(ctx context.Context, person string, into notes.Note, content string, dropped []notes.Note) (notes.Note, error)
	Tidied(ctx context.Context, person string) (string, error)
	SetTidied(ctx context.Context, person, digest string) error
	People(ctx context.Context) ([]string, error)
	ForgetSaid(ctx context.Context, person, thread string, at []time.Time) (forgotten, reverted []notes.Note, err error)
	DropTurns(person string, seqs []int64)
}

// Background 是从对话里整理的背景（backstory.Service 实现）。
type Background interface {
	View(ctx context.Context, person string) (conversationstore.Backstory, int, error)
	Removed(ctx context.Context, person string, limit int) ([]conversationstore.BackstoryItem, error)
	Edit(ctx context.Context, person, id, text string) error
	Delete(ctx context.Context, person, id string) error
	Restore(ctx context.Context, person, id string) error
	SetTopic(ctx context.Context, person, id string, topic memorytopic.Topic) error
	FillTopic(ctx context.Context, person, id string, topic memorytopic.Topic) error
	MarkSeen(ctx context.Context, person string, ids []string) error
	AutoMemory(person string) bool
	SetAuto(ctx context.Context, person string, auto bool) error
	ForgetTurns(ctx context.Context, person, thread string, at []time.Time) ([]conversationstore.BackstoryItem, error)
	RememberTurns(ctx context.Context, person, thread string, at []time.Time) error
}

// Conversations 是完整的对话记录（conversationstore.SQLiteStore 实现）：找是哪一轮说的。
type Conversations interface {
	Threads(ctx context.Context, person string, withDeleted bool) ([]conversationstore.Thread, error)
	ThreadTurns(ctx context.Context, person, thread string, before int64, limit int) ([]conversationstore.RecordedTurn, error)
	TurnsBySeq(ctx context.Context, person string, seqs []int64) ([]conversationstore.FoundTurn, error)
	TurnsAt(ctx context.Context, person, thread string, at []time.Time) (map[time.Time]int64, error)
	TurnTimes(ctx context.Context, person string, seqs []int64) (map[int64]time.Time, error)
	Unremembered(ctx context.Context, person, thread string) (map[int64]bool, error)
	BackstoryPeople(ctx context.Context) ([]string, error)
}

// Options 是部件。Background、Conversations 一起有或者都没有（没设对话库：没有背景，也不知道是哪一轮说的）；Tidier 为 nil = 不在后台整理。
type Options struct {
	Notes         Notes
	Background    Background
	Conversations Conversations
	Tidier        Tidier
	Retention     *retention.Window // 去掉的留多久再彻底删；nil = 一直留着
	// DropFromSummary 在这条对话有几轮说了别记以后调用：早就压进对话摘要的，在后台去掉（brain.ConversationBook 实现）；nil = 没有摘要
	DropFromSummary func(person, thread string)
	Now             func() time.Time
	Logger          *slog.Logger
}

// Book 见包的说明。
type Book struct {
	Options
	tidied map[string]string // 哪天给谁整理过了（只在 Tick 里用）
}

// NewBook 建好；Run 以后才在后台整理。
func NewBook(options Options) *Book {
	if options.Now == nil {
		options.Now = time.Now
	}
	options.Logger = options.Logger.With("component", "memorybook")
	return &Book{Options: options, tidied: map[string]string{}}
}

// 编号：从哪来 + 原来的编号。
const (
	notePrefix       = "note-"
	backgroundPrefix = "back-"
)

func noteID(id int64) string { return notePrefix + strconv.FormatInt(id, 10) }

// parseID 分出是记住的事（note 不为 0）还是背景；都不是的 ErrNotFound。
func parseID(id string) (note int64, background string, err error) {
	if text, ok := strings.CutPrefix(id, notePrefix); ok {
		if note, err := strconv.ParseInt(text, 10, 64); err == nil && note > 0 {
			return note, "", nil
		}
	} else if text, ok := strings.CutPrefix(id, backgroundPrefix); ok && text != "" {
		return 0, text, nil
	}
	return 0, "", ErrNotFound
}

// notFound 把两处各自的「没有这一条」换成 ErrNotFound。
func notFound(err error) error {
	if errors.Is(err, notes.ErrNotFound) || errors.Is(err, conversationstore.ErrBackstoryItemNotFound) {
		return ErrNotFound
	}
	return err
}

func ofNote(note notes.Note) Item {
	item := Item{ID: noteID(note.ID), Topic: note.Topic.Shown(), Text: note.Content, Origin: OriginOwner, RecordedAt: note.CreatedAt, EditedAt: note.UpdatedAt,
		Carry: memory.CarryOf(note), RemovedAt: note.DeletedAt}
	if note.Source == notes.SourceModel {
		item.Origin, item.New = OriginHaro, note.SeenAt.IsZero()
	}
	return item
}

func ofBackground(entry conversationstore.BackstoryItem) Item {
	item := Item{ID: backgroundPrefix + entry.ID, Topic: entry.Topic.Shown(), Text: entry.Text, Origin: OriginHaro, RecordedAt: entry.CreatedAt, Carry: CarryAlways,
		New: entry.SeenAt.IsZero(), RemovedAt: entry.RemovedAt}
	if entry.UpdatedAt.After(entry.CreatedAt) {
		item.EditedAt = entry.UpdatedAt
	}
	if entry.Edited {
		item.Origin, item.New = OriginOwner, false
	}
	return item
}

// until 是去掉了的什么时候彻底删。
func (b *Book) until(item Item) Item {
	if !item.RemovedAt.IsZero() {
		item.Until = b.Retention.Until(item.RemovedAt)
	}
	return item
}

// items 换成页上的几条，写明是哪一轮说的。
func (b *Book) items(ctx context.Context, person string, remembered []notes.Note, background []conversationstore.BackstoryItem) ([]Item, error) {
	places, err := b.places(ctx, person, remembered, background)
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(remembered)+len(background))
	for _, note := range remembered {
		items = append(items, b.until(ofNote(note)))
	}
	for _, entry := range background {
		items = append(items, b.until(ofBackground(entry)))
	}
	for i := range items {
		items[i].Said = places[items[i].ID]
	}
	return items, nil
}

// places 找每一条是哪条对话的哪一轮说的；那条对话删了的、对不上的没有。
func (b *Book) places(ctx context.Context, person string, remembered []notes.Note, background []conversationstore.BackstoryItem) (map[string]*Place, error) {
	if b.Conversations == nil || len(remembered)+len(background) == 0 {
		return nil, nil
	}
	threads, err := b.Conversations.Threads(ctx, person, true)
	if err != nil {
		return nil, err
	}
	titles := map[string]string{"": ""} // 语音那条没有标题；删了的不在里面
	for _, thread := range threads {
		if thread.DeletedAt == nil {
			titles[thread.ID] = thread.Title
		}
	}
	found := map[string]*Place{}
	said := map[string][]notes.Note{} // 哪条对话里说的几条
	for _, note := range remembered {
		if _, open := titles[note.SaidIn]; open && !note.SaidAt.IsZero() && note.Person == person {
			said[note.SaidIn] = append(said[note.SaidIn], note)
		}
	}
	for thread, list := range said {
		at := make([]time.Time, 0, len(list))
		for _, note := range list {
			at = append(at, note.SaidAt)
		}
		seqs, err := b.Conversations.TurnsAt(ctx, person, thread, at)
		if err != nil {
			return nil, err
		}
		for _, note := range list {
			if seq, ok := seqs[note.SaidAt]; ok {
				found[noteID(note.ID)] = &Place{Thread: thread, Seq: seq, At: note.SaidAt, Title: titles[thread]}
			}
		}
	}
	var seqs []int64
	latest := map[string]conversationstore.TurnKey{}
	for _, entry := range background {
		for _, source := range slices.Backward(entry.Sources) { // 最近说到的那一轮
			if _, open := titles[source.Thread]; open && !source.Gone {
				latest[entry.ID] = source
				seqs = append(seqs, source.Seq)
				break
			}
		}
	}
	times, err := b.Conversations.TurnTimes(ctx, person, seqs)
	if err != nil {
		return nil, err
	}
	for id, source := range latest {
		if at, ok := times[source.Seq]; ok {
			found[backgroundPrefix+id] = &Place{Thread: source.Thread, Seq: source.Seq, At: at, Title: titles[source.Thread]}
		}
	}
	return found, nil
}

// Page 是这一页。
type Page struct {
	Auto       bool // 开着自动记
	Background bool // 从对话里整理的背景在用（旧的开关整个关掉时不带给模型）
	Groups     []Group
	Recent     []Item // 最近新记的，新的在前
	Unseen     int
	Removed    []Item // 去掉了、还能找回的，最近去掉的在前
	Usage      memory.ResidentUsage
	Attention  []Item // 要他挑的：每次都带着的快放不下了、合不动了；平常是空的
}

// Group 是一组：永远带着的在前，再是新的在前。
type Group struct {
	Topic memorytopic.Topic
	Items []Item
}

// background 是这个人现在的背景；没开时是空的、开着的。
func (b *Book) background(ctx context.Context, person string) (conversationstore.Backstory, error) {
	if b.Background == nil {
		return conversationstore.Backstory{Enabled: true}, nil
	}
	view, _, err := b.Background.View(ctx, person)
	return view, err
}

// Page 取 person 的这一页。
func (b *Book) Page(ctx context.Context, person string) (Page, error) {
	view, err := b.background(ctx, person)
	if err != nil {
		return Page{}, err
	}
	remembered, err := b.Notes.All(ctx, person, maxItems)
	if err != nil {
		return Page{}, err
	}
	items, err := b.items(ctx, person, remembered, view.Items)
	if err != nil {
		return Page{}, err
	}
	page := Page{Auto: b.Auto(person), Background: view.Enabled}
	if page.Usage, err = b.Notes.Residents(ctx, person); err != nil {
		return Page{}, err
	}
	newest := func(x, y Item) int { return cmp.Or(y.RecordedAt.Compare(x.RecordedAt), cmp.Compare(y.ID, x.ID)) }
	slices.SortStableFunc(items, newest)
	since := b.Now().Add(-recentFor)
	for _, item := range items {
		if item.New {
			page.Unseen++
		}
		if item.New || item.Origin == OriginHaro && !item.RecordedAt.Before(since) {
			page.Recent = append(page.Recent, item)
		}
	}
	slices.SortStableFunc(page.Recent, func(x, y Item) int { return cmp.Compare(boolRank(!x.New), boolRank(!y.New)) }) // 放不下时先留没看过的
	page.Recent = page.Recent[:min(len(page.Recent), maxRecent)]
	slices.SortStableFunc(page.Recent, newest)
	for _, topic := range memorytopic.All {
		group := Group{Topic: topic}
		for _, item := range items {
			if item.Topic == topic {
				group.Items = append(group.Items, item)
			}
		}
		slices.SortStableFunc(group.Items, func(x, y Item) int {
			return cmp.Compare(boolRank(x.Carry != memory.CarryEssential), boolRank(y.Carry != memory.CarryEssential))
		})
		page.Groups = append(page.Groups, group)
	}
	if page.Removed, err = b.removed(ctx, person); err != nil {
		return Page{}, err
	}
	page.Attention, err = b.attention(ctx, person)
	return page, err
}

func boolRank(later bool) int {
	if later {
		return 1
	}
	return 0
}

func (b *Book) removed(ctx context.Context, person string) ([]Item, error) {
	forgotten, err := b.Notes.Forgotten(ctx, person, maxRemoved)
	if err != nil {
		return nil, err
	}
	var background []conversationstore.BackstoryItem
	if b.Background != nil {
		if background, err = b.Background.Removed(ctx, person, maxRemoved); err != nil {
			return nil, err
		}
	}
	items, err := b.items(ctx, person, forgotten, background)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(item Item) bool { return b.Retention.Expired(item.RemovedAt) }) // 到期了、还没清到的
	slices.SortStableFunc(items, func(x, y Item) int { return cmp.Or(y.RemovedAt.Compare(x.RemovedAt), cmp.Compare(y.ID, x.ID)) })
	return items[:min(len(items), maxRemoved)], nil
}

// Auto 判断这个人开没开自动记。
func (b *Book) Auto(person string) bool {
	return b.Background == nil || b.Background.AutoMemory(person)
}

// SetAuto 开、关自动记。
func (b *Book) SetAuto(ctx context.Context, person string, auto bool) error {
	if b.Background == nil {
		return ErrUnavailable
	}
	b.Logger.Info("自动记的开关", "person", person, "auto", auto)
	return b.Background.SetAuto(ctx, person, auto)
}

// Unseen 是 haro 自己新记的、没看过的有几条；Count 是一共记着几条（自己写的大段不算）。
func (b *Book) Unseen(ctx context.Context, person string) (int, error) {
	count, err := b.Notes.Unseen(ctx, person)
	if err != nil {
		return 0, err
	}
	view, err := b.background(ctx, person)
	for _, entry := range view.Items {
		if ofBackground(entry).New {
			count++
		}
	}
	return count, err
}

// Count 见 Unseen。
func (b *Book) Count(ctx context.Context, person string) (total, unseen int, err error) {
	if unseen, err = b.Unseen(ctx, person); err != nil {
		return 0, 0, err
	}
	view, err := b.background(ctx, person)
	if err != nil {
		return 0, 0, err
	}
	remembered, err := b.Notes.All(ctx, person, maxItems)
	return len(view.Items) + len(remembered), unseen, err
}

// MarkSeen 记下这几条看过了；不认识的编号不管。
func (b *Book) MarkSeen(ctx context.Context, person string, ids []string) error {
	var remembered []int64
	var background []string
	for _, id := range ids {
		if note, entry, err := parseID(id); err == nil && note > 0 {
			remembered = append(remembered, note)
		} else if err == nil {
			background = append(background, entry)
		}
	}
	if len(remembered) > 0 {
		if err := b.Notes.MarkSeen(ctx, person, remembered); err != nil {
			return err
		}
	}
	if len(background) > 0 && b.Background != nil {
		return b.Background.MarkSeen(ctx, person, background)
	}
	return nil
}

// Search 在这一页里搜：记住的事按文字和按意思找，背景按文字找；新的在前。
func (b *Book) Search(ctx context.Context, person, query string) ([]Item, error) {
	remembered, err := b.Notes.Search(ctx, person, strings.TrimSpace(query))
	if err != nil {
		return nil, err
	}
	view, err := b.background(ctx, person)
	if err != nil {
		return nil, err
	}
	background := slices.DeleteFunc(view.Items, func(entry conversationstore.BackstoryItem) bool { return !Contains(entry.Text, query) })
	items, err := b.items(ctx, person, remembered, background)
	slices.SortStableFunc(items, func(x, y Item) int { return cmp.Or(y.RecordedAt.Compare(x.RecordedAt), cmp.Compare(y.ID, x.ID)) })
	return items[:min(len(items), maxFound)], err
}

// Contains 判断 text 里有没有 query（不分大小写，两头的空白不算）。
func Contains(text, query string) bool {
	return strings.Contains(strings.ToLower(text), strings.ToLower(strings.TrimSpace(query)))
}

// item 取一条现在的样子（去掉了的也给）。
func (b *Book) item(ctx context.Context, person, id string) (Item, error) {
	note, background, err := parseID(id)
	if err != nil {
		return Item{}, err
	}
	var remembered []notes.Note
	var entries []conversationstore.BackstoryItem
	if note > 0 {
		remembered, err = b.Notes.Notes(ctx, person, []int64{note})
	} else {
		var view conversationstore.Backstory
		view, err = b.background(ctx, person)
		entries = slices.DeleteFunc(view.Items, func(entry conversationstore.BackstoryItem) bool { return entry.ID != background })
	}
	if err != nil {
		return Item{}, err
	}
	items, err := b.items(ctx, person, remembered, entries)
	if err != nil || len(items) == 0 {
		return Item{}, cmp.Or(err, ErrNotFound)
	}
	return items[0], nil
}

// Patch 是只改其中几项：nil = 不动。
type Patch struct {
	Text  *string
	Topic *memorytopic.Topic
	Carry *memory.Carry
}

// Edited 是改、找回以后的样子，和要告诉主人的。
type Edited struct {
	Item
	NotCarried bool // 说了要每次带着，但放不下
	Demoted    int  // 给它让出地方的有几条
}

// Edit 是主人动手改一条。改了内容的以后算他说的，haro 不再自己改它。永远带着的满了时 memory.ErrEssentialFull，太长时 memory.ErrTooLong，都什么也没改。
func (b *Book) Edit(ctx context.Context, person, id string, patch Patch) (Edited, error) {
	note, background, err := parseID(id)
	if err != nil {
		return Edited{}, err
	}
	var out Edited
	if note > 0 {
		if patch.Text != nil || patch.Carry != nil {
			var outcome memory.Outcome
			if err := b.whilePicking(ctx, person, func() (err error) {
				outcome, err = b.Notes.Rewrite(ctx, person, note, patch.Text, patch.Carry)
				return err
			}); err != nil {
				return Edited{}, notFound(err)
			}
			out.NotCarried, out.Demoted = outcome.NotCarried, len(outcome.Demoted)
		}
		if patch.Topic != nil {
			err = b.Notes.SetTopic(ctx, person, note, *patch.Topic)
		}
	} else {
		switch {
		case patch.Carry != nil:
			return Edited{}, ErrFixedCarry
		case b.Background == nil:
			return Edited{}, ErrNotFound
		case patch.Text != nil && utf8.RuneCountInString(strings.TrimSpace(*patch.Text)) > memory.MaxContentRunes:
			return Edited{}, memory.ErrTooLong
		}
		if patch.Text != nil {
			err = b.Background.Edit(ctx, person, background, *patch.Text)
		}
		if err == nil && patch.Topic != nil {
			err = b.Background.SetTopic(ctx, person, background, *patch.Topic)
		}
	}
	if err != nil {
		return Edited{}, notFound(err)
	}
	if err := b.MarkSeen(ctx, person, []string{id}); err != nil { // 动过的当然看过
		return Edited{}, err
	}
	out.Item, err = b.item(ctx, person, id)
	if err == nil && !out.RemovedAt.IsZero() { // 刚好在别处去掉了
		err = ErrNotFound
	}
	return out, err
}

// Remove 去掉一条（能找回）。
func (b *Book) Remove(ctx context.Context, person, id string) error {
	note, background, err := parseID(id)
	switch {
	case err != nil:
		return err
	case note > 0:
		err = b.whilePicking(ctx, person, func() error {
			_, err := b.Notes.Forget(ctx, person, note)
			return err
		})
	case b.Background == nil:
		return ErrNotFound
	default:
		err = b.Background.Delete(ctx, person, background)
	}
	return notFound(err)
}

// Restore 找回一条。
func (b *Book) Restore(ctx context.Context, person, id string) (Edited, error) {
	note, background, err := parseID(id)
	if err != nil {
		return Edited{}, err
	}
	var out Edited
	if note > 0 {
		if _, err := b.Notes.Restore(ctx, person, note); err != nil {
			return Edited{}, notFound(err)
		}
		usage, err := b.Notes.Residents(ctx, person)
		if err != nil {
			return Edited{}, err
		}
		out.NotCarried = slices.Contains(usage.LeftOut, note)
	} else if b.Background == nil {
		return Edited{}, ErrNotFound
	} else if err := b.Background.Restore(ctx, person, background); err != nil {
		return Edited{}, notFound(err)
	}
	out.Item, err = b.item(ctx, person, id)
	return out, err
}
