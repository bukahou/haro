package tools

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changeview"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorybook"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
)

// MemoryDesk 是长期记忆的工具要用的（memory.Keeper 实现）。
type MemoryDesk interface {
	Remember(ctx context.Context, person string, input memory.Input) (memory.Outcome, error)
	Update(ctx context.Context, person string, id int64, content *string, carry *memory.Carry) (memory.Outcome, error)
	UpdateUnasked(ctx context.Context, person string, id int64, content *string, carry *memory.Carry) (memory.Outcome, error)
	Preview(ctx context.Context, person string, id int64, content *string, carry *memory.Carry) (before, after notes.Note, err error)
	Recall(ctx context.Context, person, query string) (memory.Recollection, error)
	List(ctx context.Context, person string, before int64, withForgotten bool) (memory.Listing, error)
	Notes(ctx context.Context, person string, ids []int64) ([]notes.Note, error)
	Forget(ctx context.Context, person string, id int64) (notes.Note, error)
	Restore(ctx context.Context, person string, id int64) (notes.Note, error)
	Residents(ctx context.Context, person string) (memory.ResidentUsage, error)
}

// MemoryPage 是「haro 记得的」那一页（memorybook.Book 实现）。
type MemoryPage interface {
	Highlights(ctx context.Context, person string) (items []memorybook.Item, total, unseen int, err error)
	SkipRecent(ctx context.Context, person, thread string, count int, at time.Time) (memorybook.Skipped, error)
}

// 长期记忆的工具名（只在这里定义一处）。
const (
	ShowMemoryTool    = "show_memory"
	SkipTurnsTool     = "forget_this_talk"
	RememberTool      = "remember"
	RecallTool        = "recall"
	ListMemoriesTool  = "list_memories"
	UpdateMemoryTool  = "update_memory"
	ForgetTool        = "forget"
	RestoreMemoryTool = "restore_memory"
)

// MemoryTools 是长期记忆的工具（v10，记事已并进来）：记住、按意思找、列出、改、忘掉（能找回，有时要先问主人，见 AddRemovalTool）、恢复；page 不为 nil 时
// 再加「你记得我什么」和「刚才那段别记」。
// 来源（主人让记的 / 你觉得该记的）和要不要一直带着由模型判断，代码不看内容；找哪一条、相关不相关也由模型判断。
// 按人：只看得到、只改得了自己的和全家共用的。时间按 location 写给模型看。
func MemoryTools(desk MemoryDesk, page MemoryPage, location *time.Location, logger *slog.Logger) Builtin {
	logger = logger.With("tool", "memory")
	view := func(note notes.Note) memoryJSON { return memoryView(note, location) }
	return func(server *mcp.Server) {
		if page != nil {
			addMemoryPageTools(server, page, logger)
		}
		AddAskedChangeTool(server, &mcp.Tool{Name: RememberTool,
			Description: "记住一件以后用得上的事：偏好、事实、东西放在哪。主人说「记一下」「你记住」时 source 填 owner；他顺口说出的（「我不吃香菜」）、" +
				"你觉得该记的，填 model，不用先问。忌口、过敏、怎么称呼他，carry 填 essential；作息、习惯这类每次说话都该记着的填 usual。" +
				"以前记过、现在变了的，用 " + UpdateMemoryTool + " 改那一条，不要再记一条。" +
				"哪天要做什么、几点有什么事用记日程的工具，到点要说一句的用定提醒的工具，都不记在这里。" +
				"不记密码、银行卡和账户号、证件号码、验证码和密钥这类拿到就能直接用的信息，也不记别人的隐私。" +
				"不记你对主人情绪、性格的猜测和评价；他自己说的（「我怕坐飞机」）照记。" + memoryResultNote},
			func(_ context.Context, in rememberInput) ([]brain.ActionItem, error) {
				_, carry, err := in.marks()
				if err != nil {
					return nil, err
				}
				items := []brain.ActionItem{{Label: in.Content}}
				if carry != memory.CarryNone {
					items = append(items, brain.ActionItem{Kind: brain.ItemField, Label: brain.FieldCarry, Now: changeview.CarryValue(carry)})
				}
				return items, nil
			},
			func(ctx context.Context, in rememberInput) (savedMemoryOutput, error) {
				source, carry, err := in.marks()
				if err != nil {
					return savedMemoryOutput{}, err
				}
				said := brain.TurnPlaceFrom(ctx)
				outcome, err := desk.Remember(ctx, brain.SpeakerFrom(ctx), memory.Input{Content: in.Content, Source: source, Carry: carry, Topic: in.topic(),
					SaidIn: said.Thread, SaidAt: said.At})
				return savedMemory(outcome, err, location)
			})
		AddAskedChangeTool(server, &mcp.Tool{Name: UpdateMemoryTool,
			Description: "改记住的一条：内容变了（「我现在不吃牛肉了」），或者要不要一直带着。先用 " + RecallTool + " 或 " + ListMemoriesTool + " 找到编号，" +
				"只填要改的。主人叫你改的 source 填 owner；他顺口说出来、你觉得该跟着改的填 model，不用先问。" + memoryResultNote},
			func(ctx context.Context, in updateMemoryInput) ([]brain.ActionItem, error) {
				content, carry, err := in.edit()
				if err != nil {
					return nil, err
				}
				before, after, err := desk.Preview(ctx, brain.SpeakerFrom(ctx), in.ID, content, carry)
				if err != nil {
					return nil, memoryFailure(err)
				}
				return append([]brain.ActionItem{changeview.NoteItem(before)}, changeview.NoteFields(before, after)...), nil
			},
			func(ctx context.Context, in updateMemoryInput) (savedMemoryOutput, error) {
				content, carry, err := in.edit()
				if err != nil {
					return savedMemoryOutput{}, err
				}
				update := desk.Update
				if _, err := brain.RequireConfirmation(ctx, UpdateMemoryTool, ""); err != nil && notes.Source(in.Source) != notes.SourceOwner { // 他点过确认的就是他让改的
					update = desk.UpdateUnasked
				}
				outcome, err := update(ctx, brain.SpeakerFrom(ctx), in.ID, content, carry)
				return savedMemory(outcome, err, location)
			})
		AddTool(server, bringsOutsideContent(brain.OutsideSometimes, &mcp.Tool{Name: RecallTool, Annotations: ReadOnly,
			Description: "按意思找以前记住的事和以前的对话（几天、几周前聊过的也找得到）。主人问以前的事（「我车停哪了」「我上次说的那家店」" +
				"「我们之前聊过 X 吗」），或者要回答的问题可能和以前记的有关时用，不要凭印象猜。结果里 memories 是记住的事，" +
				"conversations 是以前的对话（时间、主人说的、你答的）：你自己判断哪些相关，不相关的不要提。"}),
			func(ctx context.Context, in recallInput) (recallOutput, error) {
				if in.Query == "" {
					return recallOutput{}, brain.InvalidArguments(errors.New("query 不能为空：写要找什么"))
				}
				recollection, err := desk.Recall(ctx, brain.SpeakerFrom(ctx), in.Query)
				if err != nil {
					return recallOutput{}, err
				}
				out := recallOutput{Memories: []memoryJSON{}, Conversations: []pastTurnJSON{}, Note: recollection.Note}
				for _, note := range recollection.Notes {
					out.Memories = append(out.Memories, view(note))
				}
				for _, turn := range recollection.Turns {
					if turn.Outside { // haro 那时说的可能是转述网页、邮件里的话
						brain.NoteOutsideContent(ctx)
					}
					out.Conversations = append(out.Conversations, pastTurnView(turn, location))
				}
				logger.Info("按意思找", "memories", len(out.Memories), "conversations", len(out.Conversations), "by_meaning", recollection.ByMeaning)
				return out, nil
			})
		AddTool(server, &mcp.Tool{Name: ListMemoriesTool, Annotations: ReadOnly,
			Description: "列出记住的事（带编号，新的在前）。要改、忘掉或找回某一条时用；" +
				"要找回忘掉的，include_forgotten 填 true。"},
			func(ctx context.Context, in listMemoriesInput) (memoryListOutput, error) {
				listing, err := desk.List(ctx, brain.SpeakerFrom(ctx), 0, in.IncludeForgotten)
				if err != nil {
					return memoryListOutput{}, err
				}
				out := memoryListOutput{Memories: []memoryJSON{}, Total: listing.Total}
				for _, note := range listing.Notes {
					out.Memories = append(out.Memories, view(note))
				}
				if listing.Total > len(listing.Notes) {
					out.Note = "一共有这么多条，只给了最近的这些；更早的用 " + RecallTool + " 按意思找。"
				}
				if in.IncludeForgotten {
					out.Forgotten = []memoryJSON{}
					for _, note := range listing.Forgotten {
						out.Forgotten = append(out.Forgotten, view(note))
					}
				}
				return out, nil
			})
		AddRemovalTool(server, &mcp.Tool{Name: ForgetTool,
			Description: "按编号忘掉记住的事（可以恢复），一次可以多条。先用 " + RecallTool + " 或 " + ListMemoriesTool + " 找到编号。" +
				"结果里 not_found 是没有的编号，要如实告诉主人。"},
			func(ctx context.Context, in forgetInput) ([]brain.ActionItem, error) {
				if len(in.IDs) == 0 {
					return nil, brain.InvalidArguments(errors.New("ids 不能为空：要说清楚忘掉哪几条"))
				}
				found, err := desk.Notes(ctx, brain.SpeakerFrom(ctx), uniqueIDs(in.IDs))
				var items []brain.ActionItem
				for _, note := range found {
					if note.DeletedAt.IsZero() {
						items = append(items, changeview.NoteItem(note))
					}
				}
				return items, err
			},
			func(ctx context.Context, in forgetInput) (forgetOutput, error) {
				out := forgetOutput{Forgotten: []memoryJSON{}, NotFound: []int64{}}
				for _, id := range uniqueIDs(in.IDs) {
					note, err := desk.Forget(ctx, brain.SpeakerFrom(ctx), id)
					switch {
					case errors.Is(err, notes.ErrNotFound):
						out.NotFound = append(out.NotFound, id)
					case err != nil:
						return out, err
					default:
						out.Forgotten = append(out.Forgotten, view(note))
					}
				}
				return out, nil
			})
		AddTool(server, &mcp.Tool{Name: RestoreMemoryTool, Annotations: Changes,
			Description: "按编号恢复忘掉的事。先用 " + ListMemoriesTool + "（include_forgotten 填 true）找到编号。"},
			func(ctx context.Context, in restoreMemoryInput) (savedMemoryOutput, error) {
				person := brain.SpeakerFrom(ctx)
				note, err := desk.Restore(ctx, person, in.ID)
				if errors.Is(err, notes.ErrNotFound) {
					return savedMemoryOutput{}, brain.InvalidArguments(errors.New("没有这个编号的、忘掉了的记忆"))
				}
				if err != nil {
					return savedMemoryOutput{}, err
				}
				outcome := memory.Outcome{Note: note}
				if usage, err := desk.Residents(ctx, person); err != nil {
					logger.Warn("恢复了记忆，没查成它放不放得下", "id", note.ID, "err", err)
				} else {
					outcome.NotCarried = slices.Contains(usage.LeftOut, note.ID)
				}
				return savedMemory(outcome, nil, location)
			})
	}
}

type rememberInput struct {
	Content string `json:"content" jsonschema:"要记住的事（一两句要点）"`
	Source  string `json:"source" jsonschema:"owner = 主人让记的；model = 你觉得该记的"`
	Carry   string `json:"carry,omitempty" jsonschema:"每轮都带着：essential = 永远带着；usual = 放得下就带；用到时再找的不填"`
	Group   string `json:"group,omitempty" jsonschema:"放在记忆页的哪一组：you 主人自己；home 家里；habits 习惯和喜好；recent 最近在忙；kept 记下的东西（东西放在哪、编号）"`
}

// topic 是放在哪一组；没填、写错的空着，后台补：不为这个打断他。
func (in rememberInput) topic() memorytopic.Topic {
	if topic := memorytopic.Topic(in.Group); topic.Valid() {
		return topic
	}
	return ""
}

// marks 核对来源和要不要每轮带着。
func (in rememberInput) marks() (notes.Source, memory.Carry, error) {
	source, carry := notes.Source(in.Source), memory.Carry(cmp.Or(in.Carry, string(memory.CarryNone)))
	switch {
	case !source.Valid():
		return source, carry, brain.InvalidArguments(errors.New("source 只能是 owner（主人让记的）或 model（你觉得该记的）"))
	case !carry.Valid():
		return source, carry, errUnknownCarry
	}
	return source, carry, nil
}

type updateMemoryInput struct {
	ID      int64  `json:"id" jsonschema:"要改的编号"`
	Content string `json:"content,omitempty" jsonschema:"改完以后的整条"`
	Carry   string `json:"carry,omitempty" jsonschema:"每轮都带着：essential = 永远带着；usual = 放得下就带；none = 用到时再找"`
	Source  string `json:"source,omitempty" jsonschema:"每次都填：owner = 主人让改的；model = 你觉得该改的"`
}

// edit 把参数换成要改的几项（nil = 不动）；一项都没给时报错。
func (in updateMemoryInput) edit() (content *string, carry *memory.Carry, err error) {
	if in.Content != "" {
		content = &in.Content
	}
	if in.Carry != "" {
		value := memory.Carry(in.Carry)
		if !value.Valid() {
			return nil, nil, errUnknownCarry
		}
		carry = &value
	}
	if in.Source != "" && !notes.Source(in.Source).Valid() {
		return nil, nil, brain.InvalidArguments(errors.New("source 只能是 owner（主人让改的）或 model（你觉得该改的）"))
	}
	if content == nil && carry == nil {
		return nil, nil, brain.InvalidArguments(errors.New("要改什么没有填"))
	}
	return content, carry, nil
}

var errUnknownCarry = brain.InvalidArguments(errors.New("carry 只能是 essential、usual、none"))

type recallInput struct {
	Query string `json:"query" jsonschema:"要找什么（用一句话说清楚，例如「主人的车停在哪」）"`
}

type listMemoriesInput struct {
	IncludeForgotten bool `json:"include_forgotten,omitempty" jsonschema:"同时列出最近忘掉的（找回用）"`
}

type forgetInput struct {
	IDs []int64 `json:"ids" jsonschema:"要忘掉的编号（recall 或 list_memories 结果里的 id），一次可以多个"`
}

type restoreMemoryInput struct {
	ID int64 `json:"id" jsonschema:"要恢复的编号（list_memories 带上 include_forgotten 时结果里的 id）"`
}

// memoryJSON 是交给模型的一条记忆（时间按服务端的时区写）。
type memoryJSON struct {
	ID          int64  `json:"id"`
	Content     string `json:"content"`
	Source      string `json:"source"`           // owner / model
	Carry       string `json:"carry,omitempty"`  // 每轮都带着的：essential / usual
	Shared      bool   `json:"shared,omitempty"` // 全家共用（以前的记事）
	CreatedAt   string `json:"created_at"`
	ForgottenAt string `json:"forgotten_at,omitempty"`
}

// pastTurnJSON 是交给模型的以前的一轮对话。
type pastTurnJSON struct {
	At       string `json:"at,omitempty"` // 不知道时不写
	Said     string `json:"said,omitempty"`
	Answered string `json:"answered,omitempty"`
	Note     string `json:"note,omitempty"` // 太长、只取了一段的写明
}

// maxPastTextRunes 是以前的一轮里主人说的、haro 答的各最多给多少字：贴过长文的一轮整段带上，会把别的结果挤出一次工具结果的上限
// （2 万字，见 brain 的 limitResult）。按这个数，几轮对话和几条记忆都放得下，还留着转义的余量。
// 取开头的一段：按意思找时比的就是开头（conversationstore 的 IndexedText，嵌入模型也只看得到前面一段），命中的在这里。定值
const maxPastTextRunes = 1500

// pastTurnCutNote 写在只取了一段的那一轮上。
const pastTurnCutNote = "这一轮很长：太长的那段只给了开头，后面还有，不要当成全文"

// savedMemoryOutput 是记、改、恢复一条的结果。
type savedMemoryOutput struct {
	Saved  bool        `json:"saved"`
	Memory *memoryJSON `json:"memory,omitempty"`
	// Note 是要告诉主人的（放不下了）；NoLongerCarried 是给它腾地方、不再每轮带着的
	Note            string       `json:"note,omitempty"`
	NoLongerCarried []memoryJSON `json:"no_longer_carried,omitempty"`
}

// memoryResultNote 是记、改以后怎么跟主人说。
const memoryResultNote = "办完简短说一句；结果里有 note 的，照实告诉主人。"

// memoryFailure 把记忆的错误换成交给模型的：太长的压短了再记、编号不对的叫它先找。
func memoryFailure(err error) error {
	switch {
	case errors.Is(err, memory.ErrTooLong):
		return brain.InvalidArguments(err)
	case errors.Is(err, notes.ErrNotFound):
		return brain.InvalidArguments(errors.New("没有这个编号的记忆：先用 " + RecallTool + " 或 " + ListMemoriesTool + " 找到编号"))
	}
	return err
}

// savedMemory 是交给模型的结果；放不下不算出错：叫模型照实告诉主人，不是改了参数重来。
func savedMemory(outcome memory.Outcome, err error, location *time.Location) (savedMemoryOutput, error) {
	switch {
	case errors.Is(err, memory.ErrAutoOff):
		return savedMemoryOutput{Note: "没动：主人关了自动记，只记、只改他明说让你记、让你改的。这条不用跟他提，接着说你的；他这句就是让你记（改）的，source 填 owner 再来一次。"}, nil
	case errors.Is(err, memory.ErrEssentialFull):
		return savedMemoryOutput{Note: "没存下：" + err.Error() + "。告诉主人，问他现在一直带着的哪条可以不用了，改了、忘了那条再存；不要自己换成放得下就带。"}, nil
	case err != nil:
		return savedMemoryOutput{}, memoryFailure(err)
	}
	saved := memoryView(outcome.Note, location)
	out := savedMemoryOutput{Saved: true, Memory: &saved}
	switch {
	case outcome.NotCarried:
		out.Note = "存下了，但每轮带着的满了：这条不会一直带着，用到时要用 " + RecallTool + " 找。"
	case len(outcome.Demoted) > 0:
		out.Note = "存下了。每轮带着的满了，给它腾了地方：no_longer_carried 里的不再一直带着（没有忘，用到时找得到）。"
	}
	for _, note := range outcome.Demoted {
		out.NoLongerCarried = append(out.NoLongerCarried, memoryView(note, location))
	}
	return out, nil
}

type recallOutput struct {
	Memories      []memoryJSON   `json:"memories"`
	Conversations []pastTurnJSON `json:"conversations"`
	Note          string         `json:"note,omitempty"`
}

type memoryListOutput struct {
	Memories  []memoryJSON `json:"memories"`
	Total     int          `json:"total"`
	Note      string       `json:"note,omitempty"`
	Forgotten []memoryJSON `json:"forgotten,omitempty"`
}

type forgetOutput struct {
	Forgotten []memoryJSON `json:"forgotten"`
	NotFound  []int64      `json:"not_found"`
}

func memoryView(note notes.Note, location *time.Location) memoryJSON {
	view := memoryJSON{ID: note.ID, Content: note.Content, Source: string(note.Source), Shared: note.Person == "",
		CreatedAt: note.CreatedAt.In(location).Format(time.RFC3339)}
	if carry := memory.CarryOf(note); carry != memory.CarryNone {
		view.Carry = string(carry)
	}
	if !note.DeletedAt.IsZero() {
		view.ForgottenAt = note.DeletedAt.In(location).Format(time.RFC3339)
	}
	return view
}

func pastTurnView(turn conversationstore.TranscriptTurn, location *time.Location) pastTurnJSON {
	view := pastTurnJSON{Said: brain.HeadRunes(turn.Said, maxPastTextRunes), Answered: brain.HeadRunes(turn.Answered, maxPastTextRunes)}
	if view.Said != turn.Said || view.Answered != turn.Answered {
		view.Note = pastTurnCutNote
	}
	if !turn.At.IsZero() {
		view.At = turn.At.In(location).Format(time.RFC3339)
	}
	return view
}
