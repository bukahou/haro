package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// voiceConversationID 是语音那条对话在接口里的编号（存储里是 brain.VoiceThread）。
const voiceConversationID = "voice"

// sendMessagePattern 是打字的路由（回答是 Server-Sent Events，手写挂载，不经生成的代码）。
const sendMessagePattern = "POST " + PathPrefix + "conversations/{conversationId}/messages"

// decidePattern 是点确认卡片的路由（回答同样是流）。
const decidePattern = "POST " + PathPrefix + "conversations/{conversationId}/confirmations/{actionId}"

// Chat 是打字对话（chat.Service 实现）。
type Chat interface {
	CheckThread(ctx context.Context, person, thread string) error
	Send(ctx context.Context, speaker chat.Speaker, thread string, message chat.Message, language string) (*chat.Turn, error)
	Decide(ctx context.Context, speaker chat.Speaker, thread, actionID string, confirm bool, language string) (*chat.Turn, error)
	Confirmation(person, thread, actionID string) (brain.ConfirmationRecord, bool)
	Retry(ctx context.Context, speaker chat.Speaker, thread, actionID, language string) (brain.ConfirmationRecord, error)
	// Revise 换掉最后一轮的回答（重新回答、接着写）；RevisionBlocks 是那一轮现在为什么不能（空 = 能）；Versions 是换掉了的回答
	Revise(ctx context.Context, speaker chat.Speaker, thread string, request brain.RevisionRequest, tier brain.AnswerTier, language string) (*chat.Turn, error)
	RevisionBlocks(person, thread string, turn conversationstore.RecordedTurn) (regenerate, continueAnswer brain.RevisionBlock)
	Versions(ctx context.Context, person, thread string, seq int64) ([]conversationstore.TurnVersion, error)
	AwaitingConfirmations(person string) ([]brain.ConfirmationRecord, error)
	Answering(person, thread string) bool
	Upload(ctx context.Context, person, thread string, data []byte) (conversationstore.Attachment, error)
	Image(ctx context.Context, person, id string) ([]byte, error)
	UploadFile(ctx context.Context, person, thread, name string, body io.Reader) (file conversationstore.Attachment, preview string, err error)
	File(ctx context.Context, person, id string) (*os.File, conversationstore.Attachment, error)
	Search(ctx context.Context, person, query string) ([]conversationstore.FoundTurn, error)
	Stop(ctx context.Context, person, thread, turnID string) error
	Threads(ctx context.Context, person string) ([]conversationstore.Thread, error)
	Deleted(ctx context.Context, person string) ([]chat.DeletedThread, error)
	Create(ctx context.Context, person string, incognito bool, tier brain.AnswerTier) (conversationstore.Thread, error)
	// Thread 是一条对话；SetTier 定它以后用哪一档
	Thread(ctx context.Context, person, thread string) (conversationstore.Thread, error)
	SetTier(ctx context.Context, person, thread string, tier brain.AnswerTier) (conversationstore.Thread, error)
	Delete(ctx context.Context, person, thread string) error
	Restore(ctx context.Context, person, thread string) (conversationstore.Thread, error)
	Turns(ctx context.Context, person, thread string, before int64, limit int) ([]conversationstore.RecordedTurn, error)
	TurnsAfter(ctx context.Context, person, thread string, after int64, limit int) ([]conversationstore.RecordedTurn, error)
}

// threadOf 把接口里的对话编号换成存储里的线程。
func threadOf(conversationID string) string {
	if conversationID == voiceConversationID {
		return brain.VoiceThread
	}
	return conversationID
}

func conversationOf(thread conversationstore.Thread) appapi.Conversation {
	updated, tier := thread.UpdatedAt, string(thread.Tier)
	conversation := appapi.Conversation{Tier: &tier, ConversationId: thread.ID, Kind: appapi.Chat, Incognito: thread.Incognito,
		Title: optional(thread.Title), LastText: optional(brain.WithoutEmotionTags(thread.LastText)), UpdatedAt: &updated}
	return conversation
}

// ListDeletedConversations 实现 appapi.StrictServerInterface。
func (s *Server) ListDeletedConversations(ctx context.Context, _ appapi.ListDeletedConversationsRequestObject) (appapi.ListDeletedConversationsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	deleted, err := s.opts.Chat.Deleted(ctx, account.OwnerPerson)
	if err != nil {
		return s.internalError(ctx, "读删掉的对话", err), nil
	}
	language := s.languageOf(ctx)
	out := appapi.ListDeletedConversations200JSONResponse{Conversations: []appapi.DeletedConversation{},
		Note: s.texts.say(language, "memory.removed.note", map[string]string{"count": strconv.Itoa(s.opts.KeepRemovedDays)})}
	for _, thread := range deleted {
		one := appapi.DeletedConversation{ConversationId: thread.ID, Title: optional(thread.Title), Incognito: thread.Incognito, DeletedAt: *thread.DeletedAt, RestorableUntil: moment(thread.Until)}
		if !thread.Until.IsZero() {
			one.UntilNote = optional(s.texts.say(language, "change.until", map[string]string{"date": s.opts.Phrases.TimeText(language, dayOf(thread.Until), dayOf(thread.Until).AddDate(0, 0, 1), true)}))
		}
		out.Conversations = append(out.Conversations, one)
	}
	return out, nil
}

// ListConversations 实现 appapi.StrictServerInterface：语音那条在最前。
func (s *Server) ListConversations(ctx context.Context, _ appapi.ListConversationsRequestObject) (appapi.ListConversationsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	daily := string(brain.TierDaily)
	voice := appapi.Conversation{ConversationId: voiceConversationID, Kind: appapi.Voice, Tier: &daily}
	latest, err := s.opts.Chat.Turns(ctx, account.OwnerPerson, brain.VoiceThread, 0, 1)
	if err != nil {
		return s.internalError(ctx, "读语音的对话", err), nil
	}
	if len(latest) == 1 {
		voice.LastText = optional(lastReply(latest[0].Messages))
		if !latest[0].At.IsZero() {
			at := latest[0].At
			voice.UpdatedAt = &at
		}
	}
	threads, err := s.opts.Chat.Threads(ctx, account.OwnerPerson)
	if err != nil {
		return s.internalError(ctx, "读对话", err), nil
	}
	reply := appapi.ListConversations200JSONResponse{voice}
	for _, thread := range threads {
		reply = append(reply, conversationOf(thread))
	}
	return reply, nil
}

// CreateConversation 实现 appapi.StrictServerInterface。
func (s *Server) CreateConversation(ctx context.Context, request appapi.CreateConversationRequestObject) (appapi.CreateConversationResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	incognito := request.Body != nil && request.Body.Incognito != nil && *request.Body.Incognito
	var tier brain.AnswerTier
	if request.Body != nil {
		var known bool
		if tier, known = tierOf(request.Body.Tier); !known {
			return s.unknownTier(ctx), nil
		}
	}
	thread, err := s.opts.Chat.Create(ctx, account.OwnerPerson, incognito, tier)
	if err != nil {
		if reply := s.tierProblem(ctx, err); reply != nil {
			return *reply, nil
		}
		return s.internalError(ctx, "建对话", err), nil
	}
	return appapi.CreateConversation201JSONResponse(conversationOf(thread)), nil
}

// DeleteConversation 实现 appapi.StrictServerInterface。
func (s *Server) DeleteConversation(ctx context.Context, request appapi.DeleteConversationRequestObject) (appapi.DeleteConversationResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	err := s.opts.Chat.Delete(ctx, account.OwnerPerson, threadOf(request.ConversationId))
	switch {
	case errors.Is(err, chat.ErrVoiceThread):
		return s.fail(ctx, http.StatusConflict, appapi.ErrorCodeConflict, nil), nil
	case errors.Is(err, chat.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "删对话", err), nil
	}
	return appapi.DeleteConversation204Response{}, nil
}

// RestoreConversation 实现 appapi.StrictServerInterface。
func (s *Server) RestoreConversation(ctx context.Context, request appapi.RestoreConversationRequestObject) (appapi.RestoreConversationResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	thread, err := s.opts.Chat.Restore(ctx, account.OwnerPerson, threadOf(request.ConversationId))
	switch {
	case errors.Is(err, chat.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "恢复对话", err), nil
	}
	return appapi.RestoreConversation200JSONResponse(conversationOf(thread)), nil
}

// ListTurns 实现 appapi.StrictServerInterface：一页 page_size 轮，旧的在前（往前翻，或者带 after 看有没有新的）。
func (s *Server) ListTurns(ctx context.Context, request appapi.ListTurnsRequestObject) (appapi.ListTurnsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	if request.Params.Before != nil && request.Params.After != nil {
		return s.invalid(ctx, fieldIssue{parameter: "after", rule: "exclusive", values: map[string]string{"other": "before"}}), nil
	}
	thread := threadOf(request.ConversationId)
	var recorded []conversationstore.RecordedTurn
	var err error
	if request.Params.After != nil {
		recorded, err = s.opts.Chat.TurnsAfter(ctx, account.OwnerPerson, thread, *request.Params.After, pageSize)
	} else {
		recorded, err = s.opts.Chat.Turns(ctx, account.OwnerPerson, thread, deref(request.Params.Before), pageSize)
	}
	switch {
	case errors.Is(err, chat.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "读对话记录", err), nil
	}
	writer := s.turnWriter(ctx, account, request.Params.Blocks)
	if thread == brain.VoiceThread {
		writer.findOutreach(ctx, seqsOf(recorded, func(turn conversationstore.RecordedTurn) int64 { return turn.Seq }))
	}
	page := appapi.TurnPage{Turns: []appapi.Turn{}, Answering: s.opts.Chat.Answering(account.OwnerPerson, thread)}
	remembering := writer.rememberings(ctx, thread)
	for _, turn := range recorded {
		written := writer.turn(ctx, thread, turn)
		written.Remembering = remembering(turn.At)
		page.Turns = append(page.Turns, written)
	}
	if last := len(recorded) - 1; last >= 0 && request.Params.Before == nil && (request.Params.After == nil || len(recorded) < pageSize) {
		s.offerRevisions(ctx, account.OwnerPerson, thread, recorded[last], &page.Turns[last]) // 这条对话的最后一轮
	}
	switch {
	case len(recorded) < pageSize:
	case request.Params.After != nil: // 新的可能还没给完：接着从这一页最后一轮往后取
		next := recorded[len(recorded)-1].Seq
		page.NextAfter = &next
	case recorded[0].Seq > 1:
		next := recorded[0].Seq
		page.NextBefore = &next
	}
	return appapi.ListTurns200JSONResponse(page), nil
}

// seqsOf 是这几轮的编号。
func seqsOf[T any](turns []T, seq func(T) int64) []int64 {
	seqs := make([]int64, 0, len(turns))
	for _, turn := range turns {
		seqs = append(seqs, seq(turn))
	}
	return seqs
}

// turnWriter 把 person 的对话记录写成给 App 的样子；一次请求建一个。
type turnWriter struct {
	server *Server
	person string
	names  map[string]string // 这个账号现在的终端的名字（terminalNames）
	// blocks：客户端写明认得哪些新的块。没写 change 的和以前完全一样：没有改动的卡片，家里说的几轮里也没有卡片
	blocks  knownBlocks
	changes *changeWriter
	// outreach 是这一页里哪几轮是 haro 来找他的（findOutreach）
	outreach map[int64]conversationstore.OutreachMessage
}

func (s *Server) turnWriter(ctx context.Context, account accounts.Account, blocks *[]string) *turnWriter {
	return &turnWriter{server: s, person: account.OwnerPerson, names: s.terminalNames(ctx, account), blocks: deref(blocks),
		changes: s.changeWriter(ctx, account.OwnerPerson)}
}

// turn 是给 App 看的一轮：主人说的（系统附注不算）、haro 的回答（文字、调用了的工具和给人看的说明、卡片，按顺序）、怎么结束的。
func (w *turnWriter) turn(ctx context.Context, thread string, turn conversationstore.RecordedTurn) appapi.Turn {
	reply := appapi.Turn{Seq: turn.Seq}
	if turn.Via != "" {
		via := appapi.TurnVia(turn.Via)
		reply.Via = &via
	}
	if turn.TerminalID != "" {
		reply.Terminal = &appapi.TurnTerminal{TerminalId: turn.TerminalID, Name: optional(w.names[turn.TerminalID])}
	}
	if !turn.At.IsZero() {
		at := turn.At
		reply.At = &at
	}
	if !turn.AnsweredAt.IsZero() {
		answered := turn.AnsweredAt
		reply.AnsweredAt = &answered
	}
	versions := turn.Versions
	reply.Versions = &versions
	var said []string
	attached, files := []string{}, []appapi.SentFile{}
	for _, message := range turn.Messages {
		if message.Role == brain.RoleUser && !message.Synthetic && (message.Text != "" || len(message.Pictures())+len(message.Files) > 0) { // 只发了图、文件的是空字符串
			said = append(said, message.Text)
		}
	}
	reply.Reply = w.withOutreach(ctx, turn.Seq, w.replyBlocks(ctx, thread, turn.Via, turn.Messages))
	if len(said) > 0 {
		text := strings.Join(said, "\n")
		reply.Said = &text
	}
	for _, message := range turn.Messages {
		if message.About != nil {
			reply.About = turnAbout(message.About)
		}
		for _, picture := range message.Pictures() {
			attached = append(attached, picture.ID)
		}
		for _, file := range message.Files {
			files = append(files, w.server.sentFile(ctx, file))
		}
	}
	reply.Attachments, reply.Files = &attached, &files
	if len(attached) > 0 {
		reply.Attachment = &attached[0]
	}
	reply.Ending, reply.EndingNote = w.ending(turn.Ending)
	reply.Tier, reply.TierLabel = w.server.tierLabels(w.changes.language, turn.Tier)
	return reply
}

// ending 是怎么结束的、没说完时给人看的一句（到了输出上限的，回答的最后已经写明）。
func (w *turnWriter) ending(ending brain.TurnEnding) (value, note *string) {
	if ending == brain.EndingStopped || ending == brain.EndingFailed {
		note = optional(w.server.texts.say(w.changes.language, "turn.ending."+string(ending), nil))
	}
	return optional(string(ending)), note
}

// replyBlocks 是一份回答里的文字、调用了的工具、卡片，按顺序；via 是这一轮从哪来。
func (w *turnWriter) replyBlocks(ctx context.Context, thread, via string, messages []brain.ChatMessage) []appapi.ReplyBlock {
	s, language, blocks := w.server, w.changes.language, []appapi.ReplyBlock{}
	var sources brain.TurnSources // 下面要列的资料；客户端没写认得出处时是空的
	if w.blocks.has(blockSources) {
		sources = brain.SourcesOf(messages)
	}
	for _, message := range messages {
		switch {
		case message.Role == brain.RoleAssistant:
			// 先说的话、再是它接着调的工具：和流里一样的顺序
			if text := brain.WithoutEmotionTags(message.Text); text != "" { // 历史里存的是模型的原话（含情绪标记）
				block := appapi.ReplyBlock{Type: appapi.ReplyBlockTypeText, Text: &text}
				if message.StandIn {
					block.Placeholder = &message.StandIn
				}
				block.TailNote = optional(message.Text[len(message.Text)-message.SystemTail:])
				if sources.Cited {
					block.Passages = textPassages(message, text, sources.List)
				}
				blocks = append(blocks, block)
			}
			for _, call := range message.ToolCalls {
				name, label := call.Name, s.opts.Phrases.ToolLabel(language, call, "")
				blocks = append(blocks, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeTool, Tool: &name, Label: &label})
			}
		case message.Role == brain.RoleTool:
			if message.Card != nil && (w.blocks.has(blockChange) || via != brain.ViaTerminal) {
				blocks = append(blocks, s.cardBlock(ctx, w.person, thread, *message.Card))
			}
			if message.Receipt != "" && w.blocks.has(blockReceipt) {
				card := s.receiptCard(ctx, w.person, message.Receipt, message.ReceiptAgain)
				blocks = append(blocks, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeReceipt, Receipt: &card})
			}
			if message.MemoryPage && w.blocks.has(blockMemory) {
				card := s.memoryCard(ctx, w.person)
				blocks = append(blocks, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeMemory, Memory: &card})
			}
			if message.Mail != nil && w.blocks.has(blockMail) {
				if card := s.mailCard(ctx, w.person, *message.Mail); card != nil {
					blocks = append(blocks, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeMail, Mail: card})
				}
			}
			for _, ref := range message.Changes {
				if !w.blocks.shows(ref) {
					continue
				}
				change := w.changes.card(ctx, ref)
				blocks = append(blocks, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeChange, Change: &change})
			}
		}
	}
	if w.blocks.has(blockEventGroup) {
		blocks = s.groupEvents(ctx, blocks)
	}
	if len(sources.List) > 0 {
		list := s.citedSources(language, sources.List)
		kind, label := s.sourcesHeading(language, sources)
		blocks = append(blocks, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeSources, Sources: &list, SourcesKind: &kind, SourcesLabel: &label})
	}
	return blocks
}

// terminalNames 是这个账号现在的终端的名字（编号 → 名字）。读不出来只记日志、不给名字：对话照样看得了。
func (s *Server) terminalNames(ctx context.Context, account accounts.Account) map[string]string {
	if s.opts.Registry == nil {
		return nil
	}
	terminals, err := s.opts.Registry.TerminalsOf(ctx, account.ID)
	if err != nil {
		s.logger.Warn("读终端的名字出错：这一页不给", "err", err)
		return nil
	}
	names := make(map[string]string, len(terminals))
	for _, terminal := range terminals {
		names[terminal.ID] = terminal.Name
	}
	return names
}

// lastReply 是一轮里 haro 最后的回答（去掉情绪标记）。
func lastReply(messages []brain.ChatMessage) string {
	answer := ""
	for _, message := range messages {
		if text := brain.WithoutEmotionTags(message.Text); message.Role == brain.RoleAssistant && text != "" {
			answer = text
		}
	}
	return answer
}

// StopTurn 实现 appapi.StrictServerInterface。
func (s *Server) StopTurn(ctx context.Context, request appapi.StopTurnRequestObject) (appapi.StopTurnResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	err := s.opts.Chat.Stop(ctx, account.OwnerPerson, threadOf(request.ConversationId), request.TurnId)
	switch {
	case errors.Is(err, chat.ErrTurnNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "停止这一轮", err), nil
	}
	return appapi.StopTurn204Response{}, nil
}

// cardBlock 是历史里的一张调查、确认卡片。
func (s *Server) cardBlock(ctx context.Context, person, thread string, card brain.Card) appapi.ReplyBlock {
	if card.Kind == brain.CardResearch {
		return appapi.ReplyBlock{Type: appapi.ReplyBlockTypeResearch, Research: &appapi.ResearchCard{TaskId: card.TaskID, Question: card.Question}}
	}
	action, found := s.opts.Chat.Confirmation(person, thread, card.ActionID)
	confirmation := s.confirmationCard(ctx, card, action, found)
	return appapi.ReplyBlock{Type: appapi.ReplyBlockTypeConfirmation, Confirmation: &confirmation}
}

// RetryConfirmation 实现 appapi.StrictServerInterface。
func (s *Server) RetryConfirmation(ctx context.Context, request appapi.RetryConfirmationRequestObject) (appapi.RetryConfirmationResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	action, err := s.opts.Chat.Retry(ctx, speakerOf(account), threadOf(request.ConversationId), request.ActionId, s.languageOf(ctx))
	switch {
	case errors.Is(err, chat.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case errors.Is(err, brain.ErrCannotRetry):
		s.logger.Info("过期的操作没能重新提出来", "action", request.ActionId, "err", err)
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "confirmation.cannot_retry", nil)), nil
	case err != nil:
		return s.internalError(ctx, "重新提出要确认的操作", err), nil
	}
	return appapi.RetryConfirmation200JSONResponse(s.confirmationCard(ctx, brain.Card{ActionID: action.ActionID}, action, true)), nil
}

// speakerOf 是登录的这个账号在打字。
func speakerOf(account accounts.Account) chat.Speaker {
	return chat.Speaker{Owner: account.OwnerPerson, Guest: account.GuestPerson, Admin: account.Role == accounts.RoleAdmin}
}

// sendMessage 是打字：验令牌（和契约里要登录的接口一样）、按契约校验请求体，开一轮，把回答以 Server-Sent Events 写回去。
func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request) {
	account, ok := s.bearerAccount(w, r)
	if !ok {
		return
	}
	if s.opts.Chat == nil {
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	}
	var message appapi.MessageSend
	err := json.NewDecoder(r.Body).Decode(&message)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) || err == nil && utf8.RuneCountInString(message.Text) > maxMessageRunes {
		writeProblemJSON(w, s.invalidProblem(s.languageOf(r.Context()), []fieldIssue{{pointer: []string{"text"}, rule: "maxLength",
			values: map[string]string{"limit": strconv.Itoa(maxMessageRunes)}}}))
		return
	}
	attached, invalid := attachmentsOf(message)
	if invalid != nil {
		writeProblemJSON(w, s.invalidProblem(s.languageOf(r.Context()), []fieldIssue{*invalid}))
		return
	}
	files, invalid := filesOf(message)
	if invalid != nil {
		writeProblemJSON(w, s.invalidProblem(s.languageOf(r.Context()), []fieldIssue{*invalid}))
		return
	}
	if err != nil || strings.TrimSpace(message.Text) == "" && len(attached)+len(files) == 0 {
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "text"})
		return
	}
	speaker := speakerOf(account)
	language := languageFrom(r.Context())
	about, lookup, invalid := s.aboutOf(r.Context(), account, message.About)
	if invalid != nil {
		writeProblemJSON(w, s.invalidProblem(s.languageOf(r.Context()), []fieldIssue{*invalid}))
		return
	}
	if about == nil {
		var denied *problemReply
		if lookup, denied = s.askedResearch(r.Context(), account.OwnerPerson, message.ResearchTaskId); denied != nil {
			_ = denied.write(w)
			return
		}
	}
	tier, known := tierOf(message.Tier)
	if !known {
		_ = s.unknownTier(r.Context()).write(w)
		return
	}
	turn, err := s.opts.Chat.Send(r.Context(), speaker, threadOf(r.PathValue("conversationId")),
		chat.Message{Text: message.Text, Attachments: attached, Files: files, Lookup: lookup, About: about, Tier: tier}, language)
	var missing *chat.AttachmentError
	switch {
	case errors.As(err, &missing):
		writeProblemJSON(w, s.invalidProblem(s.languageOf(r.Context()), []fieldIssue{attachmentIssue(message, missing)}))
		return
	case errors.Is(err, chat.ErrNoImages), errors.Is(err, chat.ErrNoFiles):
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "attachment"})
		return
	case errors.Is(err, chat.ErrNotFound):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case errors.Is(err, chat.ErrBusy):
		_ = s.conflict(r.Context(), s.texts.say(s.languageOf(r.Context()), "conversation.answering", nil)).write(w)
		return
	case err != nil:
		if reply := s.tierProblem(r.Context(), err); reply != nil {
			_ = reply.write(w)
			return
		}
		s.logger.Error("开一轮打字出错", "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	s.streamTurn(w, r, turn, eventWriter{server: s, person: account.OwnerPerson, thread: threadOf(r.PathValue("conversationId")), blocks: streamBlocks(r)})
}

// attachmentsOf 是这一句带的图片（两个都写时只看 attachments）；太多、有重复的时 invalid 写明哪里不对。
func attachmentsOf(message appapi.MessageSend) (attached []string, invalid *fieldIssue) {
	attached = deref(message.Attachments)
	if len(attached) == 0 && deref(message.Attachment) != "" {
		attached = []string{*message.Attachment}
	}
	if len(attached) > brain.MaxPictures {
		return nil, &fieldIssue{pointer: []string{"attachments"}, rule: "too_many_images", values: map[string]string{"limit": strconv.Itoa(brain.MaxPictures)}}
	}
	for i, id := range attached {
		if slices.Contains(attached[:i], id) {
			return nil, &fieldIssue{pointer: []string{"attachments", strconv.Itoa(i)}, rule: "repeated_image"}
		}
	}
	return attached, nil
}

// attachmentIssue 是这一句带的图片里有一张不行：指到请求里的那一项，说明按为什么不行写。
func attachmentIssue(message appapi.MessageSend, missing *chat.AttachmentError) fieldIssue {
	if missing.File {
		issue := fieldIssue{pointer: []string{"files", strconv.Itoa(missing.Index)}, rule: "unknown_file"}
		if errors.Is(missing, chat.ErrAttachmentGone) {
			issue.rule = "file_gone"
		}
		return issue
	}
	issue := fieldIssue{pointer: []string{"attachment"}, rule: "unknown_image"}
	if len(deref(message.Attachments)) > 0 {
		issue.pointer = []string{"attachments", strconv.Itoa(missing.Index)}
	}
	if errors.Is(missing, chat.ErrAttachmentGone) {
		issue.rule = "image_gone"
	}
	return issue
}

// decideConfirmation 是主人在确认卡片上点了确认 / 取消：开一轮（先确认或作废，再由 haro 说结果），回答同样以事件流写回去。
func (s *Server) decideConfirmation(w http.ResponseWriter, r *http.Request) {
	account, ok := s.bearerAccount(w, r)
	if !ok {
		return
	}
	if s.opts.Chat == nil {
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	}
	var decision appapi.ConfirmationDecision
	actionID := r.PathValue("actionId")
	if err := json.NewDecoder(r.Body).Decode(&decision); err != nil || !decision.Decision.Valid() || actionID == "" || len(actionID) > maxActionIDBytes {
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "decision"})
		return
	}
	speaker := speakerOf(account)
	turn, err := s.opts.Chat.Decide(r.Context(), speaker, threadOf(r.PathValue("conversationId")), actionID,
		decision.Decision == appapi.Confirm, languageFrom(r.Context()))
	switch {
	case errors.Is(err, chat.ErrNotFound):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case errors.Is(err, chat.ErrBusy):
		_ = s.conflict(r.Context(), s.texts.say(s.languageOf(r.Context()), "conversation.answering", nil)).write(w)
		return
	case err != nil:
		s.logger.Error("开一轮（点确认卡片）出错", "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	s.streamTurn(w, r, turn, eventWriter{server: s, person: account.OwnerPerson, thread: threadOf(r.PathValue("conversationId")), blocks: streamBlocks(r)})
}

// maxActionIDBytes 是确认卡片上操作编号的上限（和契约 decideConfirmation 的 actionId 的 maxLength 一致）。
const maxActionIDBytes = 64

// streamTurn 把这一轮的事件以 Server-Sent Events 写回去，直到这一轮结束或 App 断开（断开后这一轮照样答完、存好）。
func (s *Server) streamTurn(w http.ResponseWriter, r *http.Request, turn *chat.Turn, writer eventWriter) {
	defer turn.Detach() // App 断开：这一轮照样答完、存好
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	s.streamEvents(w, r.Context(), turn.Events(), writer)
}

// streamEvents 把事件一个个写出去，直到事件完了、ctx 结束或写不出去。
func (s *Server) streamEvents(w http.ResponseWriter, ctx context.Context, events <-chan chat.Event, writer eventWriter) {
	flusher, _ := w.(http.Flusher)
	for {
		select {
		case <-ctx.Done():
			return
		case event, open := <-events:
			if !open {
				return
			}
			if event.Type == chat.EventCard && event.Card.Kind == brain.CardChange && !writer.blocks.shows(event.Card.Change) {
				continue
			}
			if event.Type == chat.EventCard && event.Card.Kind == brain.CardReceipt && !writer.blocks.has(blockReceipt) {
				continue
			}
			if event.Type == chat.EventCard && event.Card.Kind == brain.CardMemory && !writer.blocks.has(blockMemory) {
				continue
			}
			if event.Type == chat.EventCard && event.Card.Kind == brain.CardMail && !writer.blocks.has(blockMail) {
				continue
			}
			if event.Type == chat.EventSources && !writer.blocks.has(blockSources) {
				continue
			}
			var line string
			if event.Type == chat.EventThinking && !writer.blocks.has(blockThinking) {
				if event.Elapsed < quietStreamAfter {
					continue
				}
				line = ":\n\n" // 注释行：客户端按规范跳过，只是不让中间的代理当成断了
			} else {
				data, err := json.Marshal(writer.grouped(ctx, writer.event(ctx, event)))
				if err != nil {
					return
				}
				line = "data: " + string(data) + "\n\n"
			}
			if _, err := w.Write([]byte(line)); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// quietStreamAfter：想了这么久还没写，而客户端不认得 thinking 事件：改发注释行，免得长时间没有数据被中间的代理断开。
// 定值：平常那档最多想 20 秒，走不到这里
const quietStreamAfter = 25 * time.Second

// maxMessageRunes 是一句最多几个字（和契约 MessageSend.text 的 maxLength 一致，测试守着）。
const maxMessageRunes = 30_000

// messageMaxBytes 是说一句的请求体的上限：一个字最多 12 字节（写成两个 \\uXXXX 的那种），加上别的几项。
const messageMaxBytes = maxMessageRunes*12 + 4<<10

// eventWriter 把 person 在 thread 这条对话里的一轮写成给 App 的事件。
type eventWriter struct {
	server         *Server
	person, thread string
	blocks         knownBlocks
	events         []appapi.Change // 到现在为止连着记的几条日程（见 event_groups.go）；断开了是空的
}

// streamBlocks 是流里给哪些后来加的：最早的四类改动卡片总是给（0.27.0 起就是这样），别的（要办的卡片、出处）要在地址里写明。
func streamBlocks(r *http.Request) knownBlocks {
	return append(knownBlocks{blockChange}, r.URL.Query()["blocks"]...)
}

// grouped 把连着记的第二条日程起换成合起来的一张（客户端认得时）；别的事件原样返回。
func (w *eventWriter) grouped(ctx context.Context, out appapi.ChatEvent) appapi.ChatEvent {
	switch {
	case !w.blocks.has(blockEventGroup) || out.Type == appapi.ChatEventTypeToolStarted || out.Type == appapi.ChatEventTypeToolFinished || out.Type == appapi.ChatEventTypeThinking:
	case !newEvent(out.Change):
		w.events = nil
	default:
		if w.events = append(w.events, *out.Change); len(w.events) > 1 {
			return appapi.ChatEvent{Type: appapi.ChatEventTypeEventGroup, EventGroup: w.server.eventGroup(ctx, slices.Clone(w.events))}
		}
	}
	return out
}

// event 是给 App 的一个事件。
func (w eventWriter) event(ctx context.Context, event chat.Event) appapi.ChatEvent {
	s := w.server
	out := appapi.ChatEvent{Type: appapi.ChatEventType(event.Type)}
	switch event.Type {
	case chat.EventStarted:
		out.TurnId = &event.TurnID
	case chat.EventText:
		out.Text = &event.Text
	case chat.EventToolStarted:
		out.CallId, out.Label = &event.CallID, &event.Label
	case chat.EventToolFinished:
		out.CallId = &event.CallID
	case chat.EventCard:
		if event.Card.Kind == brain.CardReceipt {
			card := s.receiptCard(ctx, w.person, event.Card.ReceiptID, event.Card.Again)
			out.Type, out.Receipt = appapi.ChatEventTypeReceipt, &card
			break
		}
		if event.Card.Kind == brain.CardMemory {
			card := s.memoryCard(ctx, w.person)
			out.Type, out.Memory = appapi.ChatEventTypeMemory, &card
			break
		}
		if event.Card.Kind == brain.CardMail {
			out.Type, out.Mail = appapi.ChatEventTypeMail, s.mailCard(ctx, w.person, event.Card.Mail)
			break
		}
		if event.Card.Kind == brain.CardChange {
			change := s.changeWriter(ctx, w.person).card(ctx, event.Card.Change)
			out.Type, out.Change = appapi.ChatEventTypeChange, &change
			break
		}
		block := s.cardBlock(ctx, w.person, w.thread, *event.Card)
		out.Type, out.Research, out.Confirmation = appapi.ChatEventType(block.Type), block.Research, block.Confirmation
	case chat.EventSources:
		list := s.citedSources(s.languageOf(ctx), event.Sources.List)
		kind, label := s.sourcesHeading(s.languageOf(ctx), event.Sources)
		out.Sources, out.SourcesKind, out.SourcesLabel = &list, &kind, &label
	case chat.EventThinking:
		label, elapsed := s.texts.say(s.languageOf(ctx), "thinking", nil), int(event.Elapsed.Seconds())
		out.Label, out.ElapsedSeconds = &label, &elapsed
	case chat.EventDone:
		status := appapi.ChatEventStatusCompleted
		switch event.Status {
		case realtimeproto.StatusCancelled:
			status = appapi.ChatEventStatusCancelled
		case realtimeproto.StatusIncomplete:
			status = appapi.ChatEventStatusIncomplete
		}
		out.Status = &status
	case chat.EventFailed:
		code := appapi.ErrorCodeGenerationFailed
		if event.Reason == "" {
			code = appapi.ErrorCodeInternal
		}
		text := "problem." + string(code)
		if event.Reason == realtimeproto.ReasonModelRefused { // 再说一次也没用：说清楚要看账户、设置（错误码还是 generation_failed）
			text = "problem.model_refused"
		}
		message := s.texts.say(languageFrom(ctx), text, nil)
		if event.Revision != nil && event.Reason != realtimeproto.ReasonModelRefused {
			message = s.revisionFailure(languageFrom(ctx), *event.Revision)
		}
		if event.Failure != nil { // 难题那一档：原因分得更细，照它的错误码和说明
			code = appapi.ErrorCode(event.Failure.Code)
			if event.Revision == nil {
				message = event.Failure.Said
			}
		}
		out.Code, out.Message = optional(string(code)), &message
	}
	if event.Revision != nil {
		out.TurnChanged = &event.Revision.Changed
	}
	return out
}

// 图片：上传、取回（二进制，手写挂载）。
const (
	uploadPattern     = "POST " + PathPrefix + "conversations/{conversationId}/attachments"
	attachmentPattern = "GET " + PathPrefix + "attachments/{attachmentId}"
	// attachmentMaxBytes 是上传的一张图片最多多少字节（client-config 给 App）。
	attachmentMaxBytes = 10 << 20
)

// uploadedTypes 是收的图片格式（和契约 uploadAttachment 的请求体一致，测试守着）。
var uploadedTypes = []string{"image/jpeg", "image/png", "image/webp"}

// uploadAttachment 是在一条对话里传一张图片：请求体就是图片。
func (s *Server) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	account, ok := s.bearerAccount(w, r)
	if !ok {
		return
	}
	if s.opts.Chat == nil {
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	}
	data, ok := s.readImage(w, r)
	if !ok {
		return
	}
	attachment, err := s.opts.Chat.Upload(r.Context(), account.OwnerPerson, threadOf(r.PathValue("conversationId")), data)
	switch {
	case errors.Is(err, chat.ErrNotFound):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case errors.Is(err, attachments.ErrUnsupported):
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, s.imageProblem(r.Context(), "unreadable_image"))
		return
	case errors.Is(err, chat.ErrNoImages):
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	case err != nil:
		s.logger.Error("存图片出错", "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(appapi.AttachmentInfo{AttachmentId: attachment.ID, Width: attachment.Width, Height: attachment.Height})
}

// readImage 读请求体里的一张图片（聊天的图片、小票共用）：格式不在 uploadedTypes 里、超过上限的回 400。
func (s *Server) readImage(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !slices.Contains(uploadedTypes, media) {
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, s.imageProblem(r.Context(), "unreadable_image"))
		return nil, false
	}
	body, started := meterBody(r), time.Now()
	data, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, s.imageProblem(r.Context(), "image_too_large"))
		return nil, false
	case err != nil:
		s.logBrokenBody(r, body, started, err)
		return nil, false
	}
	return data, true
}

// imageProblem 是传上来的图片为什么不收（写进说明里的一句；App 直接标在那一张上）。
func (s *Server) imageProblem(ctx context.Context, rule string) map[string]string {
	return map[string]string{"detail": s.texts.say(s.languageOf(ctx), "field."+rule, map[string]string{"limit": strconv.Itoa(attachmentMaxBytes >> 20)})}
}

// meteredBody 数请求体读进来多少字节：上传读到一半断了（手机网络断开、卡住）时，日志里要看得出读了多少、用了多久（G5 失败留痕）。
type meteredBody struct {
	io.ReadCloser
	read int64
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)
	return n, err
}

// meterBody 把请求体换成数字节的。
func meterBody(r *http.Request) *meteredBody {
	body := &meteredBody{ReadCloser: r.Body}
	r.Body = body
	return body
}

// logBrokenBody 记一次读请求体中途出错（超过大小上限的不算：那是回 400 的正常情况）。
func (s *Server) logBrokenBody(r *http.Request, body *meteredBody, started time.Time, err error) {
	s.logger.Warn("读请求体中途出错", "path", r.URL.Path, "read_bytes", body.read, "content_length", r.ContentLength,
		"elapsed", time.Since(started).Round(time.Millisecond), "err", err)
}

// writeImage 回一张存好的图片（都是 JPEG；只有本人取得到，浏览器可以缓存一天）。
func writeImage(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	_, _ = w.Write(data)
}

// getAttachment 是取回自己的一张图片。
func (s *Server) getAttachment(w http.ResponseWriter, r *http.Request) {
	account, ok := s.bearerAccount(w, r)
	if !ok {
		return
	}
	if s.opts.Chat == nil {
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	}
	data, err := s.opts.Chat.Image(r.Context(), account.OwnerPerson, r.PathValue("attachmentId"))
	switch {
	case errors.Is(err, chat.ErrNotFound), errors.Is(err, chat.ErrNoImages):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case err != nil:
		s.logger.Error("取图片出错", "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	writeImage(w, data)
}

// SearchTurns 实现 appapi.StrictServerInterface。
func (s *Server) SearchTurns(ctx context.Context, request appapi.SearchTurnsRequestObject) (appapi.SearchTurnsResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	found, err := s.opts.Chat.Search(ctx, account.OwnerPerson, request.Params.Q)
	if err != nil {
		return s.internalError(ctx, "搜对话", err), nil
	}
	threads, err := s.opts.Chat.Threads(ctx, account.OwnerPerson)
	if err != nil {
		return s.internalError(ctx, "读对话列表", err), nil
	}
	titles := make(map[string]string, len(threads)) // 找到的各轮在哪条对话：带上那条的标题，App 不用再对一遍列表
	for _, thread := range threads {
		titles[thread.ID] = thread.Title
	}
	writer := s.turnWriter(ctx, account, request.Params.Blocks)
	writer.findOutreach(ctx, seqsOf(found, func(turn conversationstore.FoundTurn) int64 { return turn.Seq }))
	reply := appapi.SearchTurns200JSONResponse{}
	for _, turn := range found {
		found := appapi.FoundTurn{ConversationId: turn.Thread, Kind: appapi.Chat, Title: optional(titles[turn.Thread]),
			Turn: writer.turn(ctx, turn.Thread, turn.RecordedTurn)}
		if turn.Thread == brain.VoiceThread {
			found.ConversationId, found.Kind = voiceConversationID, appapi.Voice
		}
		reply = append(reply, found)
	}
	return reply, nil
}
