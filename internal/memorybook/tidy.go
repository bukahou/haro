package memorybook

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
)

// 后台的整理：每人每天最多一次。
//
//   - 补分组：以前记的、记的时候没说放哪一组的，交给模型一批一批分；一天最多 sortBatches 批，剩下的第二天接着。都分过了的不问模型。
//   - 每次都带着的快放不下了（crowded）：把说同一件事的几条合起来，记进改动记录，能撤销。永远带着的（忌口、过敏、称呼）一条都不动。
//     还是那几条的不再问第二遍；合了还是挤的，在这一页上请主人挑（attention）。关了自动记的不替他合，直接请他挑。

// 定值。
const (
	tidyEvery   = time.Hour       // 多久看一次有没有要整理的
	tidyDelay   = 5 * time.Minute // 启动以后等一会儿再看：不和启动时的事抢
	tidyTimeout = 2 * time.Minute // 问一次模型最多等多久
	// sortBatch、sortBatches：一次分几条、一天最多几批。一条三十来个 token，一批连说明两三千，日常那档一批不到 0.2 日元
	sortBatch   = 60
	sortBatches = 3
	// crowdedShare：用到几成算快放不下了
	crowdedShare = 0.8
)

// Combination 是说同一件事的几条（交给它的清单里的编号，从 0 数）合成的一条。
type Combination struct {
	Numbers []int
	Text    string
}

// Tidier 看几条记忆（AgentTidier 实现）。
type Tidier interface {
	// Sort 说每一条放在哪一组（按交给它的先后，从 0 数）；说不清的不在里面。
	Sort(ctx context.Context, items []string) (map[int]memorytopic.Topic, error)
	// Combine 找出说同一件事的，各合成一条；没有的为空。
	Combine(ctx context.Context, items []string) ([]Combination, error)
}

// Run 在后台整理，随 ctx 结束。
func (b *Book) Run(ctx context.Context) {
	if b.Tidier == nil {
		return
	}
	timer := time.NewTimer(tidyDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		b.Tick(ctx)
		timer.Reset(tidyEvery)
	}
}

// Tick 看一轮：今天还没整理过的人各整理一次。没成的明天再来：同样的原因多半当天还是不成，每试一次都要花钱。
func (b *Book) Tick(ctx context.Context) {
	people, err := b.people(ctx)
	if err != nil {
		b.Logger.Warn("整理记忆：没读到有哪些人", "err", err)
		return
	}
	day := b.Now().Format(time.DateOnly)
	for _, person := range people {
		if ctx.Err() != nil {
			return
		}
		if b.tidied[person] == day {
			continue
		}
		b.tidied[person] = day
		if err := b.sortUngrouped(ctx, person); err != nil {
			b.Logger.Warn("给记忆补分组没成（明天再来）", "person", person, "err", err)
		}
		if err := b.combine(ctx, person); err != nil {
			b.Logger.Warn("合起说同一件事的记忆没成（明天再来）", "person", person, "err", err)
		}
	}
}

func (b *Book) people(ctx context.Context) ([]string, error) {
	people, err := b.Notes.People(ctx)
	if err != nil || b.Conversations == nil {
		return people, err
	}
	more, err := b.Conversations.BackstoryPeople(ctx)
	people = append(people, more...)
	slices.Sort(people)
	return slices.Compact(people), err
}

// ungrouped 是还没分组的一条，和怎么补。
type ungrouped struct {
	text string
	fill func(ctx context.Context, topic memorytopic.Topic) error
}

func (b *Book) sortUngrouped(ctx context.Context, person string) error {
	remembered, err := b.Notes.Untopiced(ctx, person, sortBatch*sortBatches)
	if err != nil {
		return err
	}
	view, err := b.background(ctx, person)
	if err != nil {
		return err
	}
	var waiting []ungrouped
	for _, note := range remembered {
		waiting = append(waiting, ungrouped{note.Content, func(ctx context.Context, topic memorytopic.Topic) error {
			return b.Notes.FillTopic(ctx, person, note.ID, topic)
		}})
	}
	for _, entry := range view.Items {
		if entry.Topic == "" {
			waiting = append(waiting, ungrouped{entry.Text, func(ctx context.Context, topic memorytopic.Topic) error {
				return b.Background.FillTopic(ctx, person, entry.ID, topic)
			}})
		}
	}
	waiting = waiting[:min(len(waiting), sortBatch*sortBatches)]
	for batch := range slices.Chunk(waiting, sortBatch) {
		texts := make([]string, 0, len(batch))
		for _, one := range batch {
			texts = append(texts, one.text)
		}
		asking, cancel := context.WithTimeout(brain.WithBillingPerson(ctx, person), tidyTimeout)
		topics, err := b.Tidier.Sort(asking, texts)
		cancel()
		if err != nil {
			return err
		}
		for i, one := range batch {
			if err := one.fill(ctx, topics[i].Shown()); err != nil { // 没说的、写错的放进「记下的东西」：不每天都来问
				return err
			}
		}
		b.Logger.Info("给记忆补了分组", "person", person, "items", len(batch), "answered", len(topics))
	}
	return nil
}

// crowded 判断每次都带着的是不是快放不下了（有放不下的，或者用到了 crowdedShare）。
func crowded(c memory.Crowding) bool {
	return len(c.LeftOut) > 0 || float64(c.Used) >= float64(c.Max)*crowdedShare
}

// digestOf 是这几条的摘要：看是不是还是上次那几条。
func digestOf(list []notes.Note) string {
	lines := make([]string, 0, len(list))
	for _, note := range list {
		lines = append(lines, fmt.Sprintf("%d %s", note.ID, note.Content))
	}
	slices.Sort(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// combine 在快放不下的时候把说同一件事的合起来。
func (b *Book) combine(ctx context.Context, person string) error {
	crowding, err := b.Notes.Crowding(ctx, person)
	if err != nil || !crowded(crowding) || len(crowding.Mergeable) < 2 || !b.Auto(person) {
		return err
	}
	seen, err := b.Notes.Tidied(ctx, person)
	if err != nil || seen == digestOf(crowding.Mergeable) {
		return err
	}
	texts := make([]string, 0, len(crowding.Mergeable))
	for _, note := range crowding.Mergeable {
		texts = append(texts, note.Content)
	}
	asking, cancel := context.WithTimeout(brain.WithBillingPerson(ctx, person), tidyTimeout)
	defer cancel()
	combinations, err := b.Tidier.Combine(asking, texts)
	if err != nil {
		return err
	}
	used := map[int]bool{}
	for _, combination := range combinations {
		into, dropped, ok := chosen(crowding.Mergeable, combination, used)
		if !ok {
			b.Logger.Warn("模型说要合起来的对不上，这几条不动", "person", person, "numbers", combination.Numbers)
			continue
		}
		if _, err := b.Notes.Combine(ctx, person, into, combination.Text, dropped); err != nil {
			b.Logger.Warn("没合成（刚好改过、忘掉了），这几条不动", "person", person, "err", err)
		}
	}
	after, err := b.Notes.Crowding(ctx, person)
	if err != nil {
		return err
	}
	return b.Notes.SetTidied(ctx, person, digestOf(after.Mergeable))
}

// chosen 核对模型说的一组：至少两条、都在清单里、没有哪条用过，合起来以后不比原来几条加起来长。返回留哪一条（主人说的在前，再是先记的）、去掉哪几条。
func chosen(list []notes.Note, combination Combination, used map[int]bool) (into notes.Note, dropped []notes.Note, ok bool) {
	numbers := slices.Compact(slices.Sorted(slices.Values(combination.Numbers)))
	length := 0
	for _, number := range numbers {
		if number < 0 || number >= len(list) || used[number] {
			return into, nil, false
		}
		length += utf8.RuneCountInString(list[number].Content)
	}
	text := utf8.RuneCountInString(strings.TrimSpace(combination.Text))
	if len(numbers) < 2 || text == 0 || text > min(length, memory.MaxContentRunes) {
		return into, nil, false
	}
	members := make([]notes.Note, 0, len(numbers))
	for _, number := range numbers {
		used[number] = true
		members = append(members, list[number])
	}
	slices.SortFunc(members, func(x, y notes.Note) int {
		return cmp.Or(cmp.Compare(boolRank(x.Source != notes.SourceOwner), boolRank(y.Source != notes.SourceOwner)), x.CreatedAt.Compare(y.CreatedAt), cmp.Compare(x.ID, y.ID))
	})
	return members[0], members[1:], true
}

// whilePicking 做主人的一次改动：正请他挑着的时候（haro 合过、合不动了），去掉、改了一条，剩下的不用等 haro 再看一遍，还挤就接着请他挑。
func (b *Book) whilePicking(ctx context.Context, person string, change func() error) error {
	digest := func() (string, error) {
		crowding, err := b.Notes.Crowding(ctx, person)
		if err != nil || !crowded(crowding) {
			return "", err
		}
		return digestOf(crowding.Mergeable), nil
	}
	before, err := digest()
	if err != nil {
		return err
	}
	seen, err := b.Notes.Tidied(ctx, person)
	if err != nil {
		return err
	}
	if err := change(); err != nil || before == "" || seen != before {
		return err
	}
	after, err := digest()
	if err == nil && after != "" {
		err = b.Notes.SetTidied(ctx, person, after)
	}
	if err != nil { // 改动已经做了：只是要到明天 haro 看过以后才接着请他挑
		b.Logger.Warn("记下剩下的几条看过了出错", "person", person, "err", err)
	}
	return nil
}

// attention 是要主人挑的：每次都带着的快放不下了，而 haro 已经合过、没有能合的、或者不该替他合；永远带着的快满了也是。放不下的在前，再是长的在前。
func (b *Book) attention(ctx context.Context, person string) ([]Item, error) {
	crowding, err := b.Notes.Crowding(ctx, person)
	if err != nil {
		return nil, err
	}
	essential := float64(crowding.Essential) >= float64(crowding.EssentialMax)*crowdedShare
	if !essential && !crowded(crowding) {
		return nil, nil
	}
	if !essential && b.Tidier != nil && b.Auto(person) && len(crowding.Mergeable) >= 2 {
		if seen, err := b.Notes.Tidied(ctx, person); err != nil || seen != digestOf(crowding.Mergeable) { // 后台还没看过这几条
			return nil, err
		}
	}
	leftOut := func(note notes.Note) int { return boolRank(!slices.Contains(crowding.LeftOut, note.ID)) }
	slices.SortStableFunc(crowding.Resident, func(x, y notes.Note) int {
		return cmp.Or(cmp.Compare(leftOut(x), leftOut(y)), cmp.Compare(utf8.RuneCountInString(y.Content), utf8.RuneCountInString(x.Content)))
	})
	return b.items(ctx, person, crowding.Resident, nil)
}
