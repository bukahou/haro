package appserver

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorybook"
	"github.com/bukahou/haro/internal/memorytopic"
)

// 「haro 记得的」那一页：记住的事和从对话里整理的背景在 internal/memorybook 合好，这里加上主人自己写的大段（主人资料），写成给 App 直接显示的样子。

// MemoryBook 是记忆页（memorybook.Book 实现）。
type MemoryBook interface {
	Page(ctx context.Context, person string) (memorybook.Page, error)
	Search(ctx context.Context, person, query string) ([]memorybook.Item, error)
	Edit(ctx context.Context, person, id string, patch memorybook.Patch) (memorybook.Edited, error)
	Remove(ctx context.Context, person, id string) error
	Restore(ctx context.Context, person, id string) (memorybook.Edited, error)
	MarkSeen(ctx context.Context, person string, ids []string) error
	Unseen(ctx context.Context, person string) (int, error)
	Count(ctx context.Context, person string) (total, unseen int, err error)
	SetAuto(ctx context.Context, person string, auto bool) error
	Skip(ctx context.Context, person, thread string, seqs []int64) (memorybook.Skipped, error)
	Resume(ctx context.Context, person, thread string, seqs []int64) (memorybook.Skipped, error)
	SkippedTurns(ctx context.Context, person, thread string) (map[int64]bool, error)
}

// memoryWriter 按语言写记忆页。
type memoryWriter struct {
	server   *Server
	language string
}

func (w memoryWriter) say(key string, values map[string]string) string {
	return w.server.texts.say(w.language, key, values)
}

// moment 是写好的一个时间；零值时为 nil。
func moment(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

func (w memoryWriter) item(item memorybook.Item) appapi.MemoryItem {
	inUse := item.RemovedAt.IsZero()
	out := appapi.MemoryItem{ItemId: item.ID, Group: string(item.Topic), Text: item.Text, Origin: string(item.Origin), OriginLabel: w.say("memory.origin."+string(item.Origin), nil),
		RecordedAt: moment(item.RecordedAt), EditedAt: moment(item.EditedAt), Carry: string(item.Carry), IsNew: item.New && inUse, CanEdit: inUse, CanMove: inUse, CanRemove: inUse,
		RemovedAt: moment(item.RemovedAt), RestorableUntil: moment(item.Until)}
	if item.Carry == memory.CarryEssential {
		out.CarryLabel = optional(w.say("memory.carry.essential", nil))
	}
	if said := item.Said; said != nil {
		id := said.Thread
		values := map[string]string{"day": w.server.opts.Phrases.TimeText(w.language, dayOf(said.At), dayOf(said.At).AddDate(0, 0, 1), true), "title": said.Title}
		key := "memory.said.in"
		switch {
		case id == brain.VoiceThread:
			id, key = voiceConversationID, "memory.said.main"
		case said.Title == "":
			key = "memory.said.untitled"
		}
		out.Source = &appapi.TurnRef{ConversationId: id, Seq: said.Seq}
		out.SourceLabel = optional(w.say(key, values))
	}
	return out
}

func (w memoryWriter) items(list []memorybook.Item) []appapi.MemoryItem {
	out := make([]appapi.MemoryItem, 0, len(list))
	for _, item := range list {
		out = append(out, w.item(item))
	}
	return out
}

// edited 是改、找回以后的那一条，和要告诉主人的一句。
func (w memoryWriter) edited(edited memorybook.Edited) appapi.MemoryItem {
	out := w.item(edited.Item)
	switch {
	case edited.NotCarried:
		out.Notice = optional(w.say("note.not_carried", nil))
	case edited.Demoted > 0:
		out.Notice = optional(w.say("note.demoted", map[string]string{"count": strconv.Itoa(edited.Demoted)}))
	}
	return out
}

// auto 是自动记的开关；background 是背景记录还在不在用（旧的开关整个关掉的不在用）。开关按账号，家里的终端上别人说的另算：有终端的写明。
func (w memoryWriter) auto(ctx context.Context, account accounts.Account, enabled, background bool) appapi.MemoryAuto {
	note := "memory.auto.on"
	switch {
	case !background:
		note = "memory.auto.unused"
	case !enabled:
		note = "memory.auto.off"
	}
	out := appapi.MemoryAuto{Enabled: enabled, Title: w.say("memory.auto.title", nil), Note: w.say(note, nil)}
	if w.server.talksAtHome(ctx, account) {
		out.Note += " " + w.say("memory.auto.others", nil)
	}
	return out
}

// talksAtHome 判断这个账号在家里的终端上说不说话：管理员家的，和连着自己的终端的。
func (s *Server) talksAtHome(ctx context.Context, account accounts.Account) bool {
	return isAdmin(account) || len(s.terminalNames(ctx, account)) > 0
}

// texts 是主人自己写的两段，放在「你」「家里」。
func (w memoryWriter) texts(account accounts.Account) map[memorytopic.Topic]appapi.MemoryText {
	if w.server.opts.Household == nil {
		return nil
	}
	view := w.server.opts.Household.ProfileOf(account.ID)
	text := func(field, written string) appapi.MemoryText {
		origin := string(memorybook.OriginOwner)
		if view.UpdatedAt == nil && written != "" { // 还没在 App 里改过、却有内容：服务端的资料文件里的
			origin = "operator"
		}
		return appapi.MemoryText{Field: field, Title: w.say("memory.text."+field, nil), Text: written, MaxChars: w.server.opts.ProfileMaxChars, Origin: origin,
			OriginLabel: w.say("memory.origin.written."+origin, nil), UpdatedAt: view.UpdatedAt}
	}
	return map[memorytopic.Topic]appapi.MemoryText{memorytopic.You: text("owner", view.Owner), memorytopic.Home: text("household", view.Household)}
}

func (w memoryWriter) page(ctx context.Context, account accounts.Account, page memorybook.Page, keepDays int) appapi.MemoryPage {
	count := func(n int) map[string]string { return map[string]string{"count": strconv.Itoa(n)} }
	out := appapi.MemoryPage{Auto: w.auto(ctx, account, page.Auto, page.Background), Groups: []appapi.MemoryGroup{},
		Recent:        appapi.MemoryRecent{Title: w.say("memory.recent.title", nil), Note: w.say("memory.recent.none", nil), Unseen: page.Unseen, Items: w.items(page.Recent)},
		Removed:       appapi.MemoryRemoved{Title: w.say("memory.removed.title", nil), Note: w.say("memory.removed.note", count(keepDays)), Items: w.items(page.Removed)},
		ResidentUsage: appapi.MemoryUsage{UsedChars: page.Usage.Used, MaxChars: page.Usage.Max}}
	if len(page.Recent) > 0 {
		out.Recent.Note = w.say("memory.recent.note", nil)
	}
	if left := len(page.Usage.LeftOut); left > 0 {
		out.ResidentUsage.Note = optional(w.say("note.left_out", count(left)))
	}
	texts := w.texts(account)
	for _, group := range page.Groups {
		written := appapi.MemoryGroup{Key: string(group.Topic), Title: w.say("memory.group."+string(group.Topic), nil), Texts: []appapi.MemoryText{}, Items: w.items(group.Items)}
		if text, ok := texts[group.Topic]; ok {
			written.Texts = append(written.Texts, text)
		}
		out.Groups = append(out.Groups, written)
	}
	if len(page.Attention) > 0 {
		out.Attention = &appapi.MemoryAttention{Title: w.say("memory.attention.title", nil), Note: w.say("memory.attention.note", nil), Items: w.items(page.Attention)}
	}
	return out
}

func (s *Server) memoryWriter(ctx context.Context) memoryWriter {
	return memoryWriter{s, s.languageOf(ctx)}
}

// memoryPerson 是这次请求的人；没登录、没开这一块时 denied 不为 nil。
func (s *Server) memoryPerson(ctx context.Context) (account accounts.Account, denied *problemReply) {
	account, denied = s.me(ctx)
	if denied == nil && s.opts.MemoryBook == nil {
		problem := s.notImplemented(ctx)
		denied = &problem
	}
	return account, denied
}

// GetMemory 实现 appapi.StrictServerInterface。
func (s *Server) GetMemory(ctx context.Context, _ appapi.GetMemoryRequestObject) (appapi.GetMemoryResponseObject, error) {
	account, denied := s.memoryPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	page, err := s.opts.MemoryBook.Page(ctx, account.OwnerPerson)
	if err != nil {
		return s.internalError(ctx, "读记忆页", err), nil
	}
	writer := s.memoryWriter(ctx)
	out := writer.page(ctx, account, page, s.opts.KeepRemovedDays)
	out.Import = writer.openImport(ctx, account.OwnerPerson)
	return appapi.GetMemory200JSONResponse(out), nil
}

// SearchMemory 实现 appapi.StrictServerInterface。
func (s *Server) SearchMemory(ctx context.Context, request appapi.SearchMemoryRequestObject) (appapi.SearchMemoryResponseObject, error) {
	account, denied := s.memoryPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	if strings.TrimSpace(request.Params.Q) == "" {
		return s.invalid(ctx, fieldIssue{parameter: "q", rule: "required"}), nil
	}
	found, err := s.opts.MemoryBook.Search(ctx, account.OwnerPerson, request.Params.Q)
	if err != nil {
		return s.internalError(ctx, "搜记忆页", err), nil
	}
	writer := s.memoryWriter(ctx)
	return appapi.SearchMemory200JSONResponse{Items: append(writer.linesOf(account, request.Params.Q), writer.items(found)...)}, nil
}

// maxFoundLines：自己写的大段里最多给对得上的几行。定值
const maxFoundLines = 10

// linesOf 是自己写的大段里对得上 query 的几行：改要去改那一段，这里只给看。
func (w memoryWriter) linesOf(account accounts.Account, query string) []appapi.MemoryItem {
	lines := []appapi.MemoryItem{}
	texts := w.texts(account)
	for _, topic := range memorytopic.All {
		text, ok := texts[topic]
		if !ok {
			continue
		}
		for i, line := range strings.Split(text.Text, "\n") {
			if line = strings.TrimSpace(line); line == "" || !memorybook.Contains(line, query) || len(lines) == maxFoundLines {
				continue
			}
			lines = append(lines, appapi.MemoryItem{ItemId: "text-" + text.Field + "-" + strconv.Itoa(i), Group: string(topic), Text: line, Origin: text.Origin, OriginLabel: text.OriginLabel,
				RecordedAt: text.UpdatedAt, Carry: string(memorybook.CarryAlways)})
		}
	}
	return lines
}

// UpdateMemorySettings 实现 appapi.StrictServerInterface。
func (s *Server) UpdateMemorySettings(ctx context.Context, request appapi.UpdateMemorySettingsRequestObject) (appapi.UpdateMemorySettingsResponseObject, error) {
	account, denied := s.memoryPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	err := s.opts.MemoryBook.SetAuto(ctx, account.OwnerPerson, request.Body.Auto)
	if errors.Is(err, memorybook.ErrUnavailable) {
		return s.notImplemented(ctx), nil
	}
	if err != nil {
		return s.internalError(ctx, "改自动记的开关", err), nil
	}
	page, err := s.opts.MemoryBook.Page(ctx, account.OwnerPerson)
	if err != nil {
		return s.internalError(ctx, "读记忆页", err), nil
	}
	return appapi.UpdateMemorySettings200JSONResponse(s.memoryWriter(ctx).auto(ctx, account, page.Auto, page.Background)), nil
}

// MarkMemorySeen 实现 appapi.StrictServerInterface。
func (s *Server) MarkMemorySeen(ctx context.Context, request appapi.MarkMemorySeenRequestObject) (appapi.MarkMemorySeenResponseObject, error) {
	account, denied := s.memoryPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	if err := s.opts.MemoryBook.MarkSeen(ctx, account.OwnerPerson, request.Body.ItemIds); err != nil {
		return s.internalError(ctx, "记下看过了", err), nil
	}
	unseen, err := s.opts.MemoryBook.Unseen(ctx, account.OwnerPerson)
	if err != nil {
		return s.internalError(ctx, "数没看过的", err), nil
	}
	return appapi.MarkMemorySeen200JSONResponse{Unseen: unseen}, nil
}

// UpdateMemoryItem 实现 appapi.StrictServerInterface。
func (s *Server) UpdateMemoryItem(ctx context.Context, request appapi.UpdateMemoryItemRequestObject) (appapi.UpdateMemoryItemResponseObject, error) {
	account, denied := s.memoryPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	var patch memorybook.Patch
	if text := request.Body.Text; text != nil {
		if strings.TrimSpace(*text) == "" {
			return s.invalid(ctx, fieldIssue{pointer: []string{"text"}, rule: "required"}), nil
		}
		patch.Text = text
	}
	if request.Body.Group != nil {
		topic := memorytopic.Topic(*request.Body.Group)
		if !topic.Valid() {
			return s.invalid(ctx, fieldIssue{pointer: []string{"group"}, rule: "unknown_choice"}), nil
		}
		patch.Topic = &topic
	}
	if request.Body.Carry != nil {
		carry := memory.Carry(*request.Body.Carry)
		if !carry.Valid() {
			return s.invalid(ctx, fieldIssue{pointer: []string{"carry"}, rule: "unknown_choice"}), nil
		}
		patch.Carry = &carry
	}
	edited, err := s.opts.MemoryBook.Edit(ctx, account.OwnerPerson, request.MemoryItemId, patch)
	switch {
	case errors.Is(err, memorybook.ErrNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case errors.Is(err, memorybook.ErrFixedCarry):
		return s.invalid(ctx, fieldIssue{pointer: []string{"carry"}, rule: "fixed_carry"}), nil
	case errors.Is(err, memory.ErrEssentialFull):
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "note.essential_full", nil)), nil
	case errors.Is(err, memory.ErrTooLong):
		return s.invalid(ctx, fieldIssue{pointer: []string{"text"}, rule: "maxLength", values: map[string]string{"limit": strconv.Itoa(memory.MaxContentRunes)}}), nil
	case err != nil:
		return s.internalError(ctx, "改记忆页的一条", err), nil
	}
	return appapi.UpdateMemoryItem200JSONResponse(s.memoryWriter(ctx).edited(edited)), nil
}

// RemoveMemoryItem 实现 appapi.StrictServerInterface。
func (s *Server) RemoveMemoryItem(ctx context.Context, request appapi.RemoveMemoryItemRequestObject) (appapi.RemoveMemoryItemResponseObject, error) {
	account, denied := s.memoryPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	err := s.opts.MemoryBook.Remove(ctx, account.OwnerPerson, request.MemoryItemId)
	if errors.Is(err, memorybook.ErrNotFound) {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	if err != nil {
		return s.internalError(ctx, "去掉记忆页的一条", err), nil
	}
	return appapi.RemoveMemoryItem204Response{}, nil
}

// RestoreMemoryItem 实现 appapi.StrictServerInterface。
func (s *Server) RestoreMemoryItem(ctx context.Context, request appapi.RestoreMemoryItemRequestObject) (appapi.RestoreMemoryItemResponseObject, error) {
	account, denied := s.memoryPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	restored, err := s.opts.MemoryBook.Restore(ctx, account.OwnerPerson, request.MemoryItemId)
	if errors.Is(err, memorybook.ErrNotFound) {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	if err != nil {
		return s.internalError(ctx, "找回记忆页的一条", err), nil
	}
	return appapi.RestoreMemoryItem200JSONResponse(s.memoryWriter(ctx).edited(restored)), nil
}

// SetTurnsRemembered 实现 appapi.StrictServerInterface。
func (s *Server) SetTurnsRemembered(ctx context.Context, request appapi.SetTurnsRememberedRequestObject) (appapi.SetTurnsRememberedResponseObject, error) {
	account, denied := s.memoryPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Chat == nil {
		return s.notImplemented(ctx), nil
	}
	thread := threadOf(request.ConversationId)
	if err := s.opts.Chat.CheckThread(ctx, account.OwnerPerson, thread); err != nil {
		if errors.Is(err, chat.ErrNotFound) {
			return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
		}
		return s.internalError(ctx, "读对话", err), nil
	}
	do, key := s.opts.MemoryBook.Skip, "memory.skip.done"
	if request.Body.Remember {
		do, key = s.opts.MemoryBook.Resume, "memory.skip.undone"
	}
	skipped, err := do(ctx, account.OwnerPerson, thread, request.Body.Seqs)
	if errors.Is(err, memorybook.ErrUnavailable) {
		return s.notImplemented(ctx), nil
	}
	if err != nil {
		return s.internalError(ctx, "改这几轮记不记", err), nil
	}
	if len(skipped.Seqs) == 0 {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	removed, reverted := len(skipped.Removed), len(skipped.Reverted)
	switch {
	case removed > 0 && reverted > 0:
		key = "memory.skip.both"
	case removed > 0:
		key = "memory.skip.removed"
	case reverted > 0:
		key = "memory.skip.reverted"
	}
	writer := s.memoryWriter(ctx)
	return appapi.SetTurnsRemembered200JSONResponse{Seqs: skipped.Seqs, Removed: writer.items(skipped.Removed), Reverted: writer.items(skipped.Reverted),
		Note: writer.say(key, map[string]string{"count": strconv.Itoa(removed + reverted), "removed": strconv.Itoa(removed), "reverted": strconv.Itoa(reverted)})}, nil
}

// memoryCard 是记忆页的入口：显示的时候现数。数不出来时只给入口。
func (s *Server) memoryCard(ctx context.Context, person string) appapi.MemoryCard {
	writer := s.memoryWriter(ctx)
	card := appapi.MemoryCard{Title: writer.say("memory.card.title", nil), Detail: writer.say("memory.card.open", nil)}
	if s.opts.MemoryBook == nil {
		return card
	}
	total, unseen, err := s.opts.MemoryBook.Count(ctx, person)
	if err != nil {
		s.logger.Warn("数记忆页有几条出错：入口上不写", "err", err)
		return card
	}
	key := "memory.card.total"
	if unseen > 0 {
		key = "memory.card.unseen"
	}
	card.Unseen, card.Detail = unseen, writer.say(key, map[string]string{"count": strconv.Itoa(total), "unseen": strconv.Itoa(unseen)})
	return card
}

// rememberings 给出这条对话里每一轮进不进记忆；无痕的对话本来就不记，没开记忆页的不显示：给 nil。
func (w *turnWriter) rememberings(ctx context.Context, thread string) func(at time.Time) *appapi.TurnRemembering {
	none := func(time.Time) *appapi.TurnRemembering { return nil }
	s := w.server
	if s.opts.MemoryBook == nil || s.opts.Chat == nil {
		return none
	}
	info, err := s.opts.Chat.Thread(ctx, w.person, thread)
	if err != nil || info.Incognito {
		return none
	}
	skipped, err := s.opts.MemoryBook.SkippedTurns(ctx, w.person, thread)
	if err != nil {
		s.logger.Warn("读哪几轮不记出错：这一页不标", "err", err)
		return none
	}
	return func(at time.Time) *appapi.TurnRemembering {
		if at.IsZero() { // 不知道是什么时候说的，标不了
			return nil
		}
		if skipped[at.Unix()] {
			return &appapi.TurnRemembering{Label: optional(s.texts.say(w.changes.language, "memory.turn.skipped", nil)), ActionLabel: s.texts.say(w.changes.language, "memory.turn.resume", nil)}
		}
		return &appapi.TurnRemembering{Remember: true, ActionLabel: s.texts.say(w.changes.language, "memory.turn.skip", nil)}
	}
}
