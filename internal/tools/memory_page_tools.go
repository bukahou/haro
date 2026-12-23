package tools

import (
	"context"
	"errors"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/memorybook"
)

// addMemoryPageTools 加上记忆页的两个工具：挑要紧的说给主人听、附上那一页的入口；刚才那几轮别记。
func addMemoryPageTools(server *mcp.Server, page MemoryPage, logger *slog.Logger) {
	AddTool(server, &mcp.Tool{Name: ShowMemoryTool, Annotations: ReadOnly,
		Description: "主人问「你记得我什么」「你了解我多少」「你都记了些什么」时用。结果里是要紧的几条：挑三到五条用自己的话说，不要照着念一长串，也不要念编号；" +
			"最后照 note 说一句在哪看全。只是要找某一件事用 " + RecallTool + "，要改、忘掉哪一条用 " + ListMemoriesTool + "。"},
		func(ctx context.Context, _ struct{}) (showMemoryOutput, error) {
			if !brain.VoiceVerifiedFrom(ctx) { // 记着的是他的事：没认出是他本人的不念
				return showMemoryOutput{}, brain.NoRetry(brain.ErrOwnerOnly)
			}
			items, total, unseen, err := page.Highlights(ctx, brain.SpeakerFrom(ctx))
			if err != nil {
				return showMemoryOutput{}, err
			}
			out := showMemoryOutput{Memories: []shownMemory{}, Total: total, NotSeenYet: unseen, Note: "全部的在 App 的记忆页里，看得到、改得掉、去得掉。"}
			for _, item := range items {
				out.Memories = append(out.Memories, shownMemory{Text: item.Text, Group: string(item.Topic), NotedByYou: item.Origin == memorybook.OriginHaro})
			}
			if brain.OwnerSeesCards(ctx) {
				out.Note = "记忆页的入口已经出现在回答下面，点开看得到全部、改得掉、去得掉。"
			}
			brain.ShowCard(ctx, brain.Card{Kind: brain.CardMemory})
			logger.Info("说记得什么", "memories", len(items), "total", total)
			return out, nil
		})
	AddAskedChangeTool(server, &mcp.Tool{Name: SkipTurnsTool, // 跟着去掉的只有这几轮里记下的，都能找回
		Description: "主人说「刚才那段别记」「刚才说的别记下来」时用：最近几轮不进记忆，已经从里面记下的一起去掉（能找回）；对话还在，这条对话里你照样记得。" +
			"turns 是主人说这句话之前的几轮，按他说的从哪到哪数；说不清是从哪开始的先问一句。只是要忘掉记住的某一件事用 " + ForgetTool + "。" +
			"办完简短说一句，结果里 removed 不为空的，说一句去掉了几条。"},
		func(_ context.Context, in skipTurnsInput) ([]brain.ActionItem, error) {
			if err := in.check(); err != nil {
				return nil, err
			}
			return []brain.ActionItem{{Kind: brain.ItemField, Label: brain.FieldRecentTurns, Now: brain.ItemValue{Count: in.Turns}}}, nil
		},
		func(ctx context.Context, in skipTurnsInput) (skipTurnsOutput, error) {
			if err := in.check(); err != nil {
				return skipTurnsOutput{}, err
			}
			said := brain.TurnPlaceFrom(ctx)
			skipped, err := page.SkipRecent(ctx, brain.SpeakerFrom(ctx), said.Thread, in.Turns, said.At)
			if errors.Is(err, memorybook.ErrUnavailable) {
				return skipTurnsOutput{}, brain.NoRetry(err)
			}
			if err != nil {
				return skipTurnsOutput{}, err
			}
			out := skipTurnsOutput{Turns: len(skipped.Seqs), Removed: []string{}}
			for _, item := range skipped.Removed {
				out.Removed = append(out.Removed, item.Text)
			}
			return out, nil
		})
}

type skipTurnsInput struct {
	Turns int `json:"turns" jsonschema:"主人说这句话之前的几轮（1 到 10；一问一答算一轮）"`
}

func (in skipTurnsInput) check() error {
	if in.Turns < 1 || in.Turns > memorybook.MaxSkippedTurns {
		return brain.InvalidArguments(errors.New("turns 要在 1 到 10 之间；更早的请主人在 App 的那条对话里点"))
	}
	return nil
}

type skipTurnsOutput struct {
	Turns   int      `json:"turns"`   // 标成不记的有几轮
	Removed []string `json:"removed"` // 跟着去掉了的几条
}

type showMemoryOutput struct {
	Memories   []shownMemory `json:"memories"`
	Total      int           `json:"total"`
	NotSeenYet int           `json:"not_seen_yet,omitempty"` // 你自己记的、主人还没看过的有几条
	Note       string        `json:"note"`
}

type shownMemory struct {
	Text       string `json:"text"`
	Group      string `json:"group"`
	NotedByYou bool   `json:"noted_by_you,omitempty"` // 你自己记的，不是他让记的
}
