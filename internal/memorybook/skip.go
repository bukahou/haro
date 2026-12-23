package memorybook

import (
	"context"
	"slices"
	"time"

	"github.com/bukahou/haro/internal/conversationstore"
)

// 「刚才那段别记」：那几轮以后不进记忆，已经从里面记下的去掉（能找回）；对话还在，这条对话里照样接得下去。

// Skipped 是做了什么。
type Skipped struct {
	Seqs    []int64 // 哪几轮（正在答的那一轮还没有编号，不在里面）
	Removed []Item  // 跟着去掉了的几条
}

// SkipRecent 是这条对话最近 count 轮（最多 MaxSkippedTurns）别记，说这句话的这一轮（at，零值 = 不知道）也算上。
func (b *Book) SkipRecent(ctx context.Context, person, thread string, count int, at time.Time) (Skipped, error) {
	if b.Background == nil || b.Conversations == nil {
		return Skipped{}, ErrUnavailable
	}
	turns, err := b.Conversations.ThreadTurns(ctx, person, thread, 0, min(max(count, 1), MaxSkippedTurns))
	if err != nil {
		return Skipped{}, err
	}
	return b.skip(ctx, person, thread, turns, at)
}

// Skip 是主人在 App 里点的那几轮别记；不在这条对话里的不管。
func (b *Book) Skip(ctx context.Context, person, thread string, seqs []int64) (Skipped, error) {
	turns, err := b.turns(ctx, person, thread, seqs)
	if err != nil {
		return Skipped{}, err
	}
	return b.skip(ctx, person, thread, turns, time.Time{})
}

// Resume 是那几轮又能记了；之前去掉的不会自己回来。
func (b *Book) Resume(ctx context.Context, person, thread string, seqs []int64) (Skipped, error) {
	turns, err := b.turns(ctx, person, thread, seqs)
	if err != nil {
		return Skipped{}, err
	}
	at, numbers := momentsOf(turns)
	if len(at) == 0 {
		return Skipped{}, nil
	}
	b.Logger.Info("这几轮又能记了", "person", person, "turns", len(at))
	return Skipped{Seqs: numbers}, b.Background.RememberTurns(ctx, person, thread, at)
}

// SkippedTurns 是这条对话里标着别记的那几轮，按说话的时间（Unix 秒）。
func (b *Book) SkippedTurns(ctx context.Context, person, thread string) (map[int64]bool, error) {
	if b.Conversations == nil {
		return nil, nil
	}
	return b.Conversations.Unremembered(ctx, person, thread)
}

func (b *Book) turns(ctx context.Context, person, thread string, seqs []int64) ([]conversationstore.RecordedTurn, error) {
	if b.Background == nil || b.Conversations == nil {
		return nil, ErrUnavailable
	}
	found, err := b.Conversations.TurnsBySeq(ctx, person, seqs)
	if err != nil {
		return nil, err
	}
	var turns []conversationstore.RecordedTurn
	for _, turn := range slices.Backward(found) { // 交来的是新的在前
		if turn.Thread == thread {
			turns = append(turns, turn.RecordedTurn)
		}
	}
	return turns, nil
}

// momentsOf 是这几轮说话的时间和编号；不知道时间的（很早以前的）标不了，不算。
func momentsOf(turns []conversationstore.RecordedTurn) (at []time.Time, seqs []int64) {
	for _, turn := range turns {
		if !turn.At.IsZero() {
			at, seqs = append(at, turn.At), append(seqs, turn.Seq)
		}
	}
	return at, seqs
}

func (b *Book) skip(ctx context.Context, person, thread string, turns []conversationstore.RecordedTurn, now time.Time) (Skipped, error) {
	at, seqs := momentsOf(turns)
	if !now.IsZero() {
		at = append(at, now)
	}
	if len(at) == 0 {
		return Skipped{}, nil
	}
	background, err := b.Background.ForgetTurns(ctx, person, thread, at) // 先标上：之后的整理、算向量都不再碰这几轮
	if err != nil {
		return Skipped{}, err
	}
	b.Notes.DropTurns(person, seqs)
	forgotten, err := b.Notes.ForgetSaid(ctx, person, thread, at)
	if err != nil {
		return Skipped{}, err
	}
	b.Logger.Info("这几轮别记", "person", person, "turns", len(at), "forgotten", len(forgotten), "background", len(background))
	items, err := b.items(ctx, person, forgotten, background)
	return Skipped{Seqs: seqs, Removed: items}, err
}
