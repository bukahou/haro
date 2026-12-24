// Package backstory 是背景记录池：后台把一个人的对话（无痕的、删了的除外）压成几条「关于主人的背景」—— 近况、偏好、进行中的事、
// 常提的人和地方 —— 每轮接在主人资料后面带给模型，haro 一开口就知道最近的情况（细节仍靠长期记忆按意思查原始记录）。
//
// 一条对话闲下来后（和闲置压缩同一个时机）把新内容并进去，每天再整理一次（合并重复、去掉过时的）；合并、整理都交给代理「背景记录池」，
// 它用工具交回新的条目清单（⛔ 不从它写的文字里找标记）。主人在 App 里改过的条目后台不改、不删。总长度有上限（MaxRunes）。
//
// 每一条记着来自哪几轮：删了一条对话，只从它来的几条跟着看不到（恢复了又回来）；主人说「别记」的那几轮不并，从它们来的去掉。主人关了自动记
// （SetAuto）就不再并、不再整理，已经有的照样带。主人去掉的留一阵（KeepRemovedFor）能找回，之后彻底删。
package backstory

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/retention"
)

// 背景记录池的设置（定值）。
const (
	// MaxRunes 是一个人的背景记录池最多多少字（每轮都带给模型，算输入的钱）。
	MaxRunes = 3000
	// checkEvery 是多久看一次有没有闲下来、要并的人。
	checkEvery = 5 * time.Minute
	// consolidateEvery 是多久整理一次。
	consolidateEvery = 24 * time.Hour
	// mergeBatch 是一次最多并几轮（太久没并的分几次并）。
	mergeBatch = 40
	// mergeTimeout 是一次合并、整理最多等多久。
	mergeTimeout = 2 * time.Minute
	// firstBackfill 是一个人第一次建背景记录池时，往回并最近几轮（更早的不并：只是近况，也免得上线时把多年的对话一次并完）。
	firstBackfill = 3 * mergeBatch
)

// Store 是背景记录池的存储（conversationstore.SQLiteStore 实现）。
type Store interface {
	BackstoryOf(ctx context.Context, person string) (conversationstore.Backstory, error)
	BackstoryPeople(ctx context.Context) ([]string, error)
	ReplaceGenerated(ctx context.Context, person string, generated []conversationstore.BackstoryItem, merged []conversationstore.FoundTurn,
		consolidated *time.Time, now time.Time) error
	EditBackstoryItem(ctx context.Context, person, id, text string, now time.Time) error
	DeleteBackstoryItem(ctx context.Context, person, id string, now time.Time) error
	RestoreBackstoryItem(ctx context.Context, person, id string, after time.Time) error
	RemovedBackstory(ctx context.Context, person string, after time.Time, limit int) ([]conversationstore.BackstoryItem, error)
	PurgeBackstory(ctx context.Context, before time.Time) (int64, error)
	FullRemovedBackstory(ctx context.Context, before time.Time) (retention.Full, error)
	SetBackstoryTopic(ctx context.Context, person, id string, topic memorytopic.Topic, keep bool) error
	MarkBackstorySeen(ctx context.Context, person string, ids []string, now time.Time) error
	SetBackstoryEnabled(ctx context.Context, person string, enabled bool) error
	SetAutoMemory(ctx context.Context, person string, auto bool) error
	ForgetTurns(ctx context.Context, person, thread string, at []time.Time, now time.Time) ([]conversationstore.BackstoryItem, error)
	RememberTurns(ctx context.Context, person, thread string, at []time.Time) error
	PeopleToMerge(ctx context.Context, idleBefore time.Time) ([]conversationstore.PendingPerson, error)
	TurnsToMerge(ctx context.Context, person string, after int64, limit int) ([]conversationstore.FoundTurn, error)
}

// Entry 是交给代理、代理交回的一条。
type Entry struct {
	Text  string
	Topic memorytopic.Topic // 放在哪一组；空 = 没说
	// Items：交给代理的那几条的编号；代理交回的是从现在清单里哪几条来的（没变的、改写的、合起来的），空 = 新的
	Items []string
	// Turns：代理交回的：从交给它的哪几轮来
	Turns []int64
}

// Merger 合并、整理背景记录池（代理「背景记录池」实现，见 AgentMerger）。kept 是主人改过的（只读，不交回）；
// current 是后台生成的；turns 是要并进来的新轮次（整理时为空）。交回新的「后台生成的」清单。
type Merger interface {
	Merge(ctx context.Context, kept, current []Entry, turns []conversationstore.FoundTurn) ([]Entry, error)
}

// Service 是背景记录池。
type Service struct {
	store     Store
	merger    Merger
	idleAfter time.Duration
	logger    *slog.Logger
	now       func() time.Time

	kept   *retention.Window // 主人去掉的留多久（见 KeepRemovedFor）；nil = 一直留着
	mu     sync.RWMutex
	blocks map[string]string // 人 → 放进提示词的那一段（开着、有条目时）
	manual map[string]bool   // 关了自动记的人

	changes sync.Mutex       // 改库的排队（主人改、后台写回）
	edits   map[string]int64 // 人 → 主人动过几次；后台写回之前核对（changes 保护）

	failures map[string]failure // 人 → 连着没成几次、什么时候再试（只在 Tick 里用）
}

// failure 是后台给一个人并入、整理没成的记录。
type failure struct {
	count int
	retry time.Time // 到这时再试
}

// maxRetryAfter 是没成以后最久隔多久再试。间隔从 checkEvery 起每次翻倍：每试一次都要花钱，同样的原因（例如清单长到
// 写不下）多半下次还是不成。
const maxRetryAfter = 24 * time.Hour

// waiting 判断这个人是不是没成过、还没到再试的时候。
func (s *Service) waiting(person string) bool {
	failed, ok := s.failures[person]
	return ok && s.now().Before(failed.retry)
}

// note 记下这个人这一次成没成：成了清零，没成就把下次推后。
func (s *Service) note(person, what string, err error) {
	if err == nil {
		delete(s.failures, person)
		return
	}
	failed := s.failures[person]
	failed.count++
	failed.retry = s.now().Add(min(checkEvery<<min(failed.count, 16), maxRetryAfter))
	s.failures[person] = failed
	s.logger.Log(context.Background(), brain.UpkeepLogLevel(err), what, "person", person, "failures", failed.count, "retry_at", failed.retry.Format(time.DateTime), "err", err)
}

// Open 读出所有人的背景记录池（提示词用的那一段留在内存里）。idleAfter 是一条对话闲多久算闲下来。
func Open(ctx context.Context, store Store, merger Merger, idleAfter time.Duration, logger *slog.Logger) (*Service, error) {
	service := &Service{store: store, merger: merger, idleAfter: idleAfter, logger: logger.With("component", "backstory"),
		now: time.Now, blocks: map[string]string{}, manual: map[string]bool{}, edits: map[string]int64{}, failures: map[string]failure{}}
	people, err := store.BackstoryPeople(ctx)
	if err != nil {
		return nil, err
	}
	for _, person := range people {
		if err := service.refresh(ctx, person); err != nil {
			return nil, err
		}
	}
	return service, nil
}

// KeepRemovedFor 定主人去掉的留多久再彻底删（Purge），这期间能找回。装配时、Run 之前调用。
func (s *Service) KeepRemovedFor(kept *retention.Window) { s.kept = kept }

// refresh 按存着的重新算这个人放进提示词的那一段，和开没开自动记。
func (s *Service) refresh(ctx context.Context, person string) error {
	backstory, err := s.store.BackstoryOf(ctx, person)
	if err != nil {
		return err
	}
	block := ""
	if backstory.Enabled {
		block = render(backstory.Items)
	}
	s.mu.Lock()
	if block == "" {
		delete(s.blocks, person)
	} else {
		s.blocks[person] = block
	}
	if auto := backstory.Enabled && backstory.Auto; auto {
		delete(s.manual, person)
	} else {
		s.manual[person] = true
	}
	s.mu.Unlock()
	return nil
}

// AutoMemory 判断这个人开没开自动记（没设过是开着的；背景记录池整个关了的也算关着）。每轮都调用：不读库。
func (s *Service) AutoMemory(person string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.manual[person]
}

// Refresh 在这个人删了、恢复了一条对话以后调用：只从它来的几条跟着看不到、又回来；正在并的结果可能带着它，作废。
func (s *Service) Refresh(ctx context.Context, person string) error {
	return s.change(ctx, person, func() error { return nil })
}

// render 是放进提示词的那一段；超过 MaxRunes 时从最旧的起不放（存着的不动）。
func render(items []conversationstore.BackstoryItem) string {
	var lines []string
	total := 0
	for i := len(items) - 1; i >= 0; i-- {
		line := "- " + items[i].Text
		total += utf8.RuneCountInString(line)
		if total > MaxRunes {
			break
		}
		lines = append([]string{line}, lines...)
	}
	if len(lines) == 0 {
		return ""
	}
	return "【关于主人的背景（后台从以前的对话整理的，可能过时；和主人资料、主人明说要记住的事冲突时，以它们为准）】\n" +
		strings.Join(lines, "\n")
}

// Block 是这个人放进提示词的那一段（没有、关了时为空）。每轮都调用：不读库。
func (s *Service) Block(person string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.blocks[person]
}

// Run 定时并入闲下来的人的新轮次、每天整理一次，随 ctx 结束。
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Tick(ctx)
		}
	}
}

// Tick 做一轮：并入闲下来的人的新轮次；超过 consolidateEvery 没整理的整理一次。
func (s *Service) Tick(ctx context.Context) {
	people, err := s.store.PeopleToMerge(ctx, s.now().Add(-s.idleAfter))
	if err != nil {
		s.logger.Warn("找要并的人出错（下一轮再试）", "err", err)
		return
	}
	for _, pending := range people {
		if ctx.Err() != nil {
			return
		}
		if !s.waiting(pending.Person) {
			s.note(pending.Person, "并入背景记录池没成", s.mergeNew(ctx, pending.Person, pending.LastSeq))
		}
	}
	known, err := s.store.BackstoryPeople(ctx)
	if err != nil {
		s.logger.Warn("读背景记录池出错", "err", err)
		return
	}
	for _, person := range known {
		if ctx.Err() != nil {
			return
		}
		if s.waiting(person) { // 刚才并入没成的也不接着整理：多半是同样的原因
			continue
		}
		if err := s.consolidateIfDue(ctx, person); err != nil {
			s.note(person, "整理背景记录池没成", err)
		}
	}
}

// mergeNew 把这个人还没并的、换了回答要重新并的轮次（一次最多 mergeBatch 轮）并进去，haro 自己来说的、里面有别人写的字的不并（brain.ConversationTurn.ToldFromOutside）；lastSeq 是这个人最新一轮的编号。
// 第一次（还什么都没有）只从最近 firstBackfill 轮开始。
func (s *Service) mergeNew(ctx context.Context, person string, lastSeq int64) error {
	ctx, cancel := context.WithTimeout(ctx, mergeTimeout)
	defer cancel()
	edits := s.editsOf(person)
	backstory, err := s.store.BackstoryOf(ctx, person)
	if err != nil || !backstory.Enabled || !backstory.Auto {
		return err
	}
	after := backstory.MergedSeq
	if after == 0 && len(backstory.Items) == 0 {
		after = max(0, lastSeq-firstBackfill)
	}
	turns, err := s.store.TurnsToMerge(ctx, person, after, mergeBatch)
	if err != nil || len(turns) == 0 {
		return err
	}
	kept, entries := split(backstory.Items)
	said := slices.DeleteFunc(slices.Clone(turns), func(turn conversationstore.FoundTurn) bool { return turn.ToldFromOutside() })
	if len(said) > 0 { // 没有要并的：清单不变，只记下这几轮看过了
		if entries, err = s.merger.Merge(brain.WithBillingPerson(ctx, person), kept, entries, said); err != nil { // 花费算这个人
			return err
		}
	}
	origins := map[int64]origin{}
	for _, turn := range said {
		origins[turn.Seq] = origin{thread: turn.Thread, ownerSpoke: turn.OwnerSpoke()}
	}
	if saved, err := s.save(ctx, person, entries, backstory.Items, origins, turns, nil, edits); err != nil || !saved {
		return err
	}
	s.logger.Info("背景记录池并入了新的对话", "person", person, "turns", len(turns), "items", len(entries))
	return nil
}

// consolidateIfDue 在超过 consolidateEvery 没整理、有后台生成的条目时整理一次。
func (s *Service) consolidateIfDue(ctx context.Context, person string) error {
	ctx, cancel := context.WithTimeout(ctx, mergeTimeout)
	defer cancel()
	edits := s.editsOf(person)
	backstory, err := s.store.BackstoryOf(ctx, person)
	if err != nil || !backstory.Enabled || !backstory.Auto {
		return err
	}
	now := s.now()
	if backstory.ConsolidatedAt != nil && now.Sub(*backstory.ConsolidatedAt) < consolidateEvery {
		return nil
	}
	kept, current := split(backstory.Items)
	if len(current) == 0 {
		return nil
	}
	entries, err := s.merger.Merge(brain.WithBillingPerson(ctx, person), kept, current, nil)
	if err != nil {
		return err
	}
	if saved, err := s.save(ctx, person, entries, backstory.Items, nil, nil, &now, edits); err != nil || !saved {
		return err
	}
	s.logger.Info("背景记录池整理了", "person", person, "before", len(current), "after", len(entries))
	return nil
}

// editsOf 是这个人到现在动过几次（读清单之前取，写回时核对）。
func (s *Service) editsOf(person string) int64 {
	s.changes.Lock()
	defer s.changes.Unlock()
	return s.edits[person]
}

// maxSources 是一条最多记几个来处：看是不是别的对话也提到过，用不着更多（见 recentSources）。定值
const maxSources = 50

// origin 是并进来的一轮：哪条对话的、主人开没开口（haro 自己来说的没有）。
type origin struct {
	thread     string
	ownerSpoke bool
}

// succeed 是代理交回的 entry 存成什么样：从 current 里哪几条来的，沿用头一条的编号（taken 是已经有别的条目用了的）、分组、记下的时间，来处合在一起。
// 有新的几轮（origins，按编号）说到它的，算新记的，主人还没看过。主人没开口的那几轮不算又说到它：背景每轮都带着，haro 自己会再提起，
// 都算的话删了主人说它的那条对话也带不走它；全新的一条只来自这样的几轮时才算它的来处。
func succeed(entry Entry, current map[string]conversationstore.BackstoryItem, taken map[string]bool, origins map[int64]origin, now time.Time) (conversationstore.BackstoryItem, error) {
	item := conversationstore.BackstoryItem{Text: strings.TrimSpace(entry.Text), Topic: entry.Topic, CreatedAt: now, UpdatedAt: now}
	if !item.Topic.Valid() {
		item.Topic = ""
	}
	var sources, unprompted []conversationstore.TurnKey
	unseen, inherited := false, false
	for _, id := range entry.Items {
		old, known := current[id]
		if !known {
			continue
		}
		if !inherited {
			inherited = true
			item.Topic, item.CreatedAt, item.SeenAt = cmp.Or(old.Topic, item.Topic), old.CreatedAt, old.SeenAt // 主人换过的组不改回去
			if old.Text == item.Text {
				item.UpdatedAt = old.UpdatedAt
			}
		}
		if item.ID == "" && !taken[id] {
			item.ID, taken[id] = id, true
		}
		unseen = unseen || old.SeenAt.IsZero()
		sources = append(sources, old.Sources...)
	}
	for _, seq := range entry.Turns {
		turn, given := origins[seq]
		key := conversationstore.TurnKey{Thread: turn.thread, Seq: seq}
		switch {
		case !given: // 代理给的编号要是交给它的那几轮里的
		case turn.ownerSpoke:
			sources, unseen = append(sources, key), true
		default:
			unprompted = append(unprompted, key)
		}
	}
	if !inherited && len(sources) == 0 {
		sources = unprompted
	}
	if unseen || !inherited {
		item.SeenAt = time.Time{}
	}
	slices.SortFunc(sources, func(a, b conversationstore.TurnKey) int { return cmp.Compare(a.Seq, b.Seq) })
	sources = slices.Compact(sources)
	item.Sources = recentSources(sources)
	if item.ID != "" {
		return item, nil
	}
	var err error
	item.ID, err = randomID()
	return item, err
}

// recentSources 是最多留 maxSources 个来处（sources 按编号从旧到新）：每条对话最近的那一个先留，再留别的最近的。
// 只留最近的话，后来在一条很长的对话里提了很多次，早先说到过的对话就挤掉了，删了长的那条会带走它。
func recentSources(sources []conversationstore.TurnKey) []conversationstore.TurnKey {
	if len(sources) <= maxSources {
		return sources
	}
	var latest, others []conversationstore.TurnKey // 新的在前
	seen := map[string]bool{}
	for _, source := range slices.Backward(sources) {
		if seen[source.Thread] {
			others = append(others, source)
			continue
		}
		seen[source.Thread] = true
		latest = append(latest, source)
	}
	kept := append(latest, others...)[:maxSources]
	slices.SortFunc(kept, func(a, b conversationstore.TurnKey) int { return cmp.Compare(a.Seq, b.Seq) })
	return kept
}

// save 存下后台生成的新清单（主人改过的不动；before 是交给代理时的清单）和并进去了哪几轮（merged），重新算提示词那一段。edits 是读清单时主人动过几次：
// 等模型的这段时间里主人又改了、去掉了、关了、删了对话，这份清单就不对了，不写回（返回 false，下一轮再并）。
func (s *Service) save(ctx context.Context, person string, entries []Entry, before []conversationstore.BackstoryItem, origins map[int64]origin,
	merged []conversationstore.FoundTurn, consolidated *time.Time, edits int64) (bool, error) {
	current, texts := map[string]conversationstore.BackstoryItem{}, map[string]string{}
	for _, item := range before {
		if !item.Edited {
			current[item.ID], texts[item.Text] = item, item.ID
		}
	}
	taken, now := map[string]bool{}, s.now()
	items := make([]conversationstore.BackstoryItem, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Text) == "" {
			continue
		}
		if same, ok := texts[strings.TrimSpace(entry.Text)]; ok && len(entry.Items) == 0 { // 原样交回、忘了写编号的
			entry.Items = []string{same}
		}
		item, err := succeed(entry, current, taken, origins, now)
		if err != nil {
			return false, err
		}
		items = append(items, item)
	}
	s.changes.Lock()
	defer s.changes.Unlock()
	if s.edits[person] != edits {
		s.logger.Info("整理期间主人动过背景记录：这次的结果不要，下一轮再并", "person", person)
		return false, nil
	}
	if err := s.store.ReplaceGenerated(ctx, person, items, merged, consolidated, now); err != nil {
		return false, err
	}
	return true, s.refresh(ctx, person)
}

// change 做一次主人的改动（改、删、开关），记下动过一次，重新算提示词那一段。
func (s *Service) change(ctx context.Context, person string, apply func() error) error {
	s.changes.Lock()
	defer s.changes.Unlock()
	if err := apply(); err != nil {
		return err
	}
	s.edits[person]++
	return s.refresh(ctx, person)
}

// Erase 彻底删掉这个人的数据时用：erase 删库里的；正在并的结果作废，内存里的那一段一起清掉。
func (s *Service) Erase(ctx context.Context, person string, erase func() error) error {
	return s.change(ctx, person, erase)
}

// split 分出主人改过的（只读）和后台生成的。
func split(items []conversationstore.BackstoryItem) (kept, current []Entry) {
	for _, item := range items {
		entry := Entry{Text: item.Text, Topic: item.Topic, Items: []string{item.ID}}
		if item.Edited {
			kept = append(kept, entry)
		} else {
			current = append(current, entry)
		}
	}
	return kept, current
}

// View 是 App 里看到的背景记录池：条目、用了多少字。
func (s *Service) View(ctx context.Context, person string) (conversationstore.Backstory, int, error) {
	backstory, err := s.store.BackstoryOf(ctx, person)
	if err != nil {
		return conversationstore.Backstory{}, 0, err
	}
	used := 0
	for _, item := range backstory.Items {
		used += utf8.RuneCountInString(item.Text)
	}
	return backstory, used, nil
}

// Edit 是主人改一条（之后后台不改、不删它）。
func (s *Service) Edit(ctx context.Context, person, id, text string) error {
	return s.change(ctx, person, func() error {
		return s.store.EditBackstoryItem(ctx, person, id, strings.TrimSpace(text), s.now())
	})
}

// Delete 是主人去掉一条（能找回）。
func (s *Service) Delete(ctx context.Context, person, id string) error {
	return s.change(ctx, person, func() error { return s.store.DeleteBackstoryItem(ctx, person, id, s.now()) })
}

// Restore 找回去掉的一条；到期了的当成没有。
func (s *Service) Restore(ctx context.Context, person, id string) error {
	return s.change(ctx, person, func() error { return s.store.RestoreBackstoryItem(ctx, person, id, s.kept.ExpiredBefore()) })
}

// Removed 是最近去掉、还能找回的几条。
func (s *Service) Removed(ctx context.Context, person string, limit int) ([]conversationstore.BackstoryItem, error) {
	return s.store.RemovedBackstory(ctx, person, s.kept.ExpiredBefore(), limit)
}

// Purge 彻底删掉 before 或更早去掉的，返回删了几条；FullRemoved 是有几条、最早是什么时候去掉的。
func (s *Service) Purge(ctx context.Context, before time.Time) (int64, error) {
	return s.store.PurgeBackstory(ctx, before)
}
func (s *Service) FullRemoved(ctx context.Context, before time.Time) (retention.Full, error) {
	return s.store.FullRemovedBackstory(ctx, before)
}

// SetTopic 是主人换一条的分组；FillTopic 是后台补分组，主人刚换过的不动。都算动过一次：正在并的那份清单里还是旧的分组。
func (s *Service) SetTopic(ctx context.Context, person, id string, topic memorytopic.Topic) error {
	return s.change(ctx, person, func() error { return s.store.SetBackstoryTopic(ctx, person, id, topic, false) })
}
func (s *Service) FillTopic(ctx context.Context, person, id string, topic memorytopic.Topic) error {
	return s.change(ctx, person, func() error { return s.store.SetBackstoryTopic(ctx, person, id, topic, true) })
}

// MarkSeen 记下主人看过了这几条。
func (s *Service) MarkSeen(ctx context.Context, person string, ids []string) error {
	return s.change(ctx, person, func() error { return s.store.MarkBackstorySeen(ctx, person, ids, s.now()) })
}

// SetAuto 是主人开、关自动记。关了不再并、不再整理，已经有的照样带；打开以后从那时说的开始，关着的那段不补。
func (s *Service) SetAuto(ctx context.Context, person string, auto bool) error {
	return s.change(ctx, person, func() error { return s.store.SetAutoMemory(ctx, person, auto) })
}

// ForgetTurns 是主人说这几轮别记（见 conversationstore.ForgetTurns），返回去掉了哪几条；RememberTurns 是又能记了。
func (s *Service) ForgetTurns(ctx context.Context, person, thread string, at []time.Time) (removed []conversationstore.BackstoryItem, err error) {
	err = s.change(ctx, person, func() error {
		removed, err = s.store.ForgetTurns(ctx, person, thread, at, s.now())
		return err
	})
	return removed, err
}
func (s *Service) RememberTurns(ctx context.Context, person, thread string, at []time.Time) error {
	return s.change(ctx, person, func() error { return s.store.RememberTurns(ctx, person, thread, at) })
}

// SetEnabled 是主人开、关背景记录池（关了就不带、也不更新）。
func (s *Service) SetEnabled(ctx context.Context, person string, enabled bool) error {
	return s.change(ctx, person, func() error { return s.store.SetBackstoryEnabled(ctx, person, enabled) })
}

func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("编号: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// ProfileSource 是 brain.ProfileSource 的样子（主人资料）。
type ProfileSource interface {
	Profile(person string) string
}

// WithProfile 把背景记录池接在主人资料后面（实现 brain.ProfileSource）：都在系统提示词里，很少变，吃得到提示词缓存。
type WithProfile struct {
	Profiles ProfileSource // nil = 没有主人资料
	Pool     *Service
}

// Profile 实现 brain.ProfileSource。
func (w WithProfile) Profile(person string) string {
	var parts []string
	if w.Profiles != nil {
		if profile := w.Profiles.Profile(person); profile != "" {
			parts = append(parts, profile)
		}
	}
	if block := w.Pool.Block(person); block != "" {
		parts = append(parts, block)
	}
	return strings.Join(parts, "\n\n")
}

// DefaultIdle 是没开闲置压缩时，一条对话闲多久算闲下来（并进背景记录池）。
const DefaultIdle = 30 * time.Minute
