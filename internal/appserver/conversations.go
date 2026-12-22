package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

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
	Upload(ctx context.Context, person, thread string, data []byte) (conversationstore.Attachment, error)
	Image(ctx context.Context, person, id string) ([]byte, error)
	Search(ctx context.Context, person, query string) ([]conversationstore.FoundTurn, error)
	Stop(ctx context.Context, person, thread, turnID string) error
	Threads(ctx context.Context, person string) ([]conversationstore.Thread, error)
	Create(ctx context.Context, person string, incognito bool) (conversationstore.Thread, error)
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
	updated := thread.UpdatedAt
	conversation := appapi.Conversation{ConversationId: thread.ID, Kind: appapi.Chat, Incognito: thread.Incognito,
		Title: optional(thread.Title), LastText: optional(brain.WithoutEmotionTags(thread.LastText)), UpdatedAt: &updated}
	return conversation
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
	voice := appapi.Conversation{ConversationId: voiceConversationID, Kind: appapi.Voice}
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
	thread, err := s.opts.Chat.Create(ctx, account.OwnerPerson, incognito)
	if err != nil {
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
	names := s.terminalNames(ctx, account)
	page := appapi.TurnPage{Turns: []appapi.Turn{}}
	for _, turn := range recorded {
		page.Turns = append(page.Turns, s.turnOf(ctx, account.OwnerPerson, thread, turn, names))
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

// turnOf 是给 App 看的一轮：主人说的（系统附注不算）、haro 的回答（文字、调用了的工具和给人看的说明、卡片，按顺序）。
// names 是这个账号现在的终端的名字（terminalNames）。
func (s *Server) turnOf(ctx context.Context, person, thread string, turn conversationstore.RecordedTurn, names map[string]string) appapi.Turn {
	language := languageFrom(ctx)
	reply := appapi.Turn{Seq: turn.Seq, Reply: []appapi.ReplyBlock{}}
	if turn.Via != "" {
		via := appapi.TurnVia(turn.Via)
		reply.Via = &via
	}
	if turn.TerminalID != "" {
		reply.Terminal = &appapi.TurnTerminal{TerminalId: turn.TerminalID, Name: optional(names[turn.TerminalID])}
	}
	if !turn.At.IsZero() {
		at := turn.At
		reply.At = &at
	}
	var said []string
	for _, message := range turn.Messages {
		switch {
		case message.Role == brain.RoleUser && !message.Synthetic && message.Text != "":
			said = append(said, message.Text)
		case message.Role == brain.RoleAssistant:
			for _, call := range message.ToolCalls {
				name, label := call.Name, s.opts.Phrases.ToolLabel(language, call, "")
				reply.Reply = append(reply.Reply, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeTool, Tool: &name, Label: &label})
			}
			if text := brain.WithoutEmotionTags(message.Text); text != "" { // 历史里存的是模型的原话（含情绪标记）
				reply.Reply = append(reply.Reply, appapi.ReplyBlock{Type: appapi.ReplyBlockTypeText, Text: &text})
			}
		case message.Role == brain.RoleTool && message.Card != nil:
			reply.Reply = append(reply.Reply, s.cardBlock(language, person, thread, *message.Card))
		}
	}
	if len(said) > 0 {
		text := strings.Join(said, "\n")
		reply.Said = &text
	}
	for _, message := range turn.Messages {
		if message.Role == brain.RoleUser && message.Attachment != "" {
			attachment := message.Attachment
			reply.Attachment = &attachment
		}
	}
	return reply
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

// cardBlock 是历史里的一张卡片（确认卡片还能不能点，看那次操作还在不在等确认）。
func (s *Server) cardBlock(language, person, thread string, card brain.Card) appapi.ReplyBlock {
	if card.Kind == brain.CardResearch {
		return appapi.ReplyBlock{Type: appapi.ReplyBlockTypeResearch, Research: &appapi.ResearchCard{TaskId: card.TaskID, Question: card.Question}}
	}
	open := false
	if action, ok := s.opts.Chat.Confirmation(person, thread, card.ActionID); ok {
		card.ExpiresAt, card.Items = action.ExpiresAt, action.Items
		open = action.StateAt(time.Now()) == brain.ConfirmationOpen
	}
	confirmation := s.confirmationCard(language, card, open)
	return appapi.ReplyBlock{Type: appapi.ReplyBlockTypeConfirmation, Confirmation: &confirmation}
}

// confirmationCard 是给 App 的确认卡片：要做什么由代码写清（工具说明、动哪几条），不看模型怎么说。
func (s *Server) confirmationCard(language string, card brain.Card, open bool) appapi.ConfirmationCard {
	return appapi.ConfirmationCard{ActionId: card.ActionID, Label: s.opts.Phrases.ToolLabel(language, brain.ToolCall{Name: card.Tool}, ""),
		ExpiresAt: card.ExpiresAt, Open: open}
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
	if err := json.NewDecoder(r.Body).Decode(&message); err != nil || strings.TrimSpace(message.Text) == "" ||
		len([]rune(message.Text)) > maxMessageRunes {
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "text"})
		return
	}
	speaker := chat.Speaker{Owner: account.OwnerPerson, Guest: account.GuestPerson, Admin: account.Role == accounts.RoleAdmin}
	language := languageFrom(r.Context())
	attachment := ""
	if message.Attachment != nil {
		attachment = *message.Attachment
	}
	turn, err := s.opts.Chat.Send(r.Context(), speaker, threadOf(r.PathValue("conversationId")),
		chat.Message{Text: message.Text, Attachment: attachment}, language)
	switch {
	case errors.Is(err, chat.ErrAttachmentNotFound), errors.Is(err, chat.ErrNoImages):
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "attachment"})
		return
	case errors.Is(err, chat.ErrNotFound):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case errors.Is(err, chat.ErrBusy):
		s.writeProblem(w, r, http.StatusConflict, appapi.ErrorCodeConflict, nil)
		return
	case err != nil:
		s.logger.Error("开一轮打字出错", "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	s.streamTurn(w, r, turn)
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
	speaker := chat.Speaker{Owner: account.OwnerPerson, Guest: account.GuestPerson, Admin: account.Role == accounts.RoleAdmin}
	turn, err := s.opts.Chat.Decide(r.Context(), speaker, threadOf(r.PathValue("conversationId")), actionID,
		decision.Decision == appapi.Confirm, languageFrom(r.Context()))
	switch {
	case errors.Is(err, chat.ErrNotFound):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case errors.Is(err, chat.ErrBusy):
		s.writeProblem(w, r, http.StatusConflict, appapi.ErrorCodeConflict, nil)
		return
	case err != nil:
		s.logger.Error("开一轮（点确认卡片）出错", "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	s.streamTurn(w, r, turn)
}

// maxActionIDBytes 是确认卡片上操作编号的上限（和契约 decideConfirmation 的 actionId 的 maxLength 一致）。
const maxActionIDBytes = 64

// streamTurn 把这一轮的事件以 Server-Sent Events 写回去，直到这一轮结束或 App 断开（断开后这一轮照样答完、存好）。
func (s *Server) streamTurn(w http.ResponseWriter, r *http.Request, turn *chat.Turn) {
	defer turn.Detach() // App 断开：这一轮照样答完、存好
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	for {
		select {
		case <-r.Context().Done():
			return
		case event, open := <-turn.Events():
			if !open {
				return
			}
			data, err := json.Marshal(s.chatEventOf(r.Context(), event))
			if err != nil {
				return
			}
			if _, err := w.Write([]byte("data: " + string(data) + "\n\n")); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// maxMessageRunes 是一句最多几个字（和契约 MessageSend.text 的 maxLength 一致，测试守着）。
const maxMessageRunes = 4000

// chatEventOf 是给 App 的事件。
func (s *Server) chatEventOf(ctx context.Context, event chat.Event) appapi.ChatEvent {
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
		if event.Card.Kind == brain.CardResearch {
			out.Type = appapi.ChatEventTypeResearch
			out.Research = &appapi.ResearchCard{TaskId: event.Card.TaskID, Question: event.Card.Question}
		} else {
			out.Type = appapi.ChatEventTypeConfirmation
			card := s.confirmationCard(languageFrom(ctx), *event.Card, true)
			out.Confirmation = &card
		}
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
		out.Code, out.Message = &code, &message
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
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "image"})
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
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "Content-Type"})
		return nil, false
	}
	body, started := meterBody(r), time.Now()
	data, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "size"})
		return nil, false
	case err != nil:
		s.logBrokenBody(r, body, started, err)
		return nil, false
	}
	return data, true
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
	names := s.terminalNames(ctx, account)
	reply := appapi.SearchTurns200JSONResponse{}
	for _, turn := range found {
		found := appapi.FoundTurn{ConversationId: turn.Thread, Kind: appapi.Chat, Title: optional(titles[turn.Thread]),
			Turn: s.turnOf(ctx, account.OwnerPerson, turn.Thread, turn.RecordedTurn, names)}
		if turn.Thread == brain.VoiceThread {
			found.ConversationId, found.Kind = voiceConversationID, appapi.Voice
		}
		reply = append(reply, found)
	}
	return reply, nil
}
