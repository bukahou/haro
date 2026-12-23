package memorybook

import (
	"cmp"
	"context"
	"slices"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/memory"
)

// maxHighlights、maxHighlightRunes：「你记得我什么」交给模型挑的最多几条、一共多少字（它再挑三五条说）。定值
const (
	maxHighlights     = 24
	maxHighlightRunes = 1500
)

// Highlights 是要紧的几条，给模型挑着说：永远带着的、每次都带着的、背景、别的，同一档里新的在前。total 是一共几条，unseen 是没看过的有几条。
func (b *Book) Highlights(ctx context.Context, person string) (items []Item, total, unseen int, err error) {
	page, err := b.Page(ctx, person)
	if err != nil {
		return nil, 0, 0, err
	}
	var all []Item
	for _, group := range page.Groups {
		all = append(all, group.Items...)
	}
	order := []memory.Carry{memory.CarryEssential, memory.CarryUsual, CarryAlways, memory.CarryNone}
	slices.SortStableFunc(all, func(x, y Item) int {
		return cmp.Or(cmp.Compare(slices.Index(order, x.Carry), slices.Index(order, y.Carry)), y.RecordedAt.Compare(x.RecordedAt))
	})
	used := 0
	for _, item := range all {
		used += utf8.RuneCountInString(item.Text)
		if len(items) == maxHighlights || used > maxHighlightRunes {
			break
		}
		items = append(items, item)
	}
	return items, len(all), page.Unseen, nil
}
