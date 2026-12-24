package appserver

import (
	"context"
	"slices"
	"strconv"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/changes"
)

// 一张学校通知、一张演出海报里有好几条日程：连着记的几条合成一张卡片，每条照样各撤各的。历史里和流里用同一个判断：
// 中间只隔着「用了什么工具」的算连着，haro 说了别的话、出了别的卡片就断开。

// newEvent 判断这次改动是不是新记了一条日程。
func newEvent(change *appapi.Change) bool {
	return change != nil && change.Kind == string(changes.KindEvent) && change.Action == string(changes.ActionCreated)
}

// eventGroup 把几条写成一张卡片。
func (s *Server) eventGroup(ctx context.Context, items []appapi.Change) *appapi.EventGroup {
	group := &appapi.EventGroup{GroupId: items[0].ChangeId, Title: s.texts.say(s.languageOf(ctx), "event_group.title", map[string]string{"count": strconv.Itoa(len(items))}), Items: items}
	gone := 0
	for _, item := range items {
		if item.State == string(changes.StateUndone) || item.State == string(changes.StateDeleted) {
			gone++
		}
	}
	if gone > 0 {
		group.Note = optional(s.texts.say(s.languageOf(ctx), "event_group.gone", map[string]string{"count": strconv.Itoa(gone)}))
	}
	return group
}

// groupEvents 把一份回答里连着的几张「记了一条日程」换成一张，放在第一张的位置；只有一张的不动。
func (s *Server) groupEvents(ctx context.Context, blocks []appapi.ReplyBlock) []appapi.ReplyBlock {
	var run []int // 连着的几张在哪
	merged := make([]bool, len(blocks))
	flush := func() {
		if len(run) > 1 {
			items := make([]appapi.Change, 0, len(run))
			for _, at := range run {
				items, merged[at] = append(items, *blocks[at].Change), at != run[0]
			}
			blocks[run[0]] = appapi.ReplyBlock{Type: appapi.ReplyBlockTypeEventGroup, EventGroup: s.eventGroup(ctx, items)}
		}
		run = nil
	}
	for i := range blocks {
		switch {
		case newEvent(blocks[i].Change):
			run = append(run, i)
		case blocks[i].Type != appapi.ReplyBlockTypeTool:
			flush()
		}
	}
	flush()
	kept := blocks[:0]
	for i, block := range blocks {
		if !merged[i] {
			kept = append(kept, block)
		}
	}
	return slices.Clip(kept)
}
