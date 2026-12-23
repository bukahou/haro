package appserver

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memoryimport"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
)

// 搬过来（internal/memoryimport）：粘贴一段文字 → 整理成草稿 → 主人看、改、点头才存。

// MemoryImports 是搬过来（memoryimport.Service 实现）。
type MemoryImports interface {
	Start(ctx context.Context, person, text string) (memoryimport.View, error)
	Find(ctx context.Context, person, id string) (memoryimport.View, error)
	Open(ctx context.Context, person string) (memoryimport.View, error)
	Edit(ctx context.Context, person, id string, position int, patch memoryimport.Patch) (memoryimport.View, error)
	Save(ctx context.Context, person, id string, revision int) (memoryimport.View, error)
	Discard(ctx context.Context, person, id string) error
}

// memoryImportPattern 是交一段文字的路由（请求体和打字一句一样大）。
const memoryImportPattern = "POST " + PathPrefix + "memory/imports"

func countOf(n int) map[string]string { return map[string]string{"count": strconv.Itoa(n)} }

// imported 写一份搬过来的；person 用来取存进去的那次改动。
func (w memoryWriter) imported(ctx context.Context, person string, view memoryimport.View) appapi.MemoryImport {
	out := appapi.MemoryImport{ImportId: view.ID, State: string(view.State), Revision: view.Revision, Title: w.say("memory.import."+string(view.State)+".title", countOf(len(view.Items))),
		Groups: []appapi.MemoryDraftGroup{}, CanSave: view.CanSave(), SaveLabel: w.say("memory.import.save", countOf(view.Chosen)), ExpiresAt: view.ExpiresAt}
	if view.Chosen == 0 {
		out.SaveLabel = w.say("memory.import.save.none", nil)
	}
	var note []string
	add := func(key string, count int) {
		if count > 0 {
			note = append(note, w.say(key, countOf(count)))
		}
	}
	switch view.State {
	case notes.ImportSorting:
		note = append(note, w.say("memory.import.sorting.note", nil))
		step := "memory.import.sorting.step"
		if view.Comparing {
			step = "memory.import.comparing.step"
		}
		out.Progress = &appapi.MemoryImportProgress{Done: view.Done, Total: view.Parts, Label: w.say(step, map[string]string{"done": strconv.Itoa(view.Done), "total": strconv.Itoa(view.Parts)})}
	case notes.ImportFailed:
		note = append(note, w.say("memory.import.failed."+view.Problem, nil))
	case notes.ImportSaved:
		add("memory.import.saved.note", view.Saved)
		add("memory.import.saved.not_carried", view.Fit.NotCarried)
		out.Saved = &appapi.MemoryImportSaved{Note: strings.Join(note, " "),
			Change: w.server.changeWriter(ctx, person).card(ctx, brain.ChangeRef{ID: view.ChangeID, Kind: string(changes.KindMemory), Action: string(changes.ActionCreated)})}
	case notes.ImportReady:
		relations, kept := map[notes.ImportRelation]int{}, 0
		for _, item := range view.Items {
			if item.Essential && item.Choice == notes.ImportAdd && (item.Relation == notes.ImportDuplicate || item.Relation == notes.ImportRepeated) {
				kept++
				continue
			}
			relations[item.Relation]++
		}
		add("memory.import.ready.duplicate", relations[notes.ImportDuplicate])
		add("memory.import.ready.repeated", relations[notes.ImportRepeated])
		add("memory.import.ready.kept", kept)
		add("memory.import.ready.conflict", relations[notes.ImportConflict])
		if !view.Compared {
			note = append(note, w.say("memory.import.ready.not_compared", nil))
		}
		add("memory.import.ready.unlisted", view.Unlisted)
		note = append(note, w.say("memory.import.ready.expires", map[string]string{"date": w.server.opts.Phrases.TimeText(w.language, dayOf(view.ExpiresAt), dayOf(view.ExpiresAt).AddDate(0, 0, 1), true)}))
		out.Groups, out.Notice, out.WithheldNote = w.drafts(view.Items), w.fit(view.Fit), w.withheld(view.Withheld)
	}
	out.Note = optional(strings.Join(note, " "))
	return out
}

// drafts 按记忆页的五组排好；没有东西的组也给（换组时选得到）。
func (w memoryWriter) drafts(items []notes.ImportItem) []appapi.MemoryDraftGroup {
	groups := []appapi.MemoryDraftGroup{}
	for _, topic := range memorytopic.All {
		group := appapi.MemoryDraftGroup{Key: string(topic), Title: w.say("memory.group."+string(topic), nil), Items: []appapi.MemoryDraftItem{}}
		for _, item := range items {
			if item.Topic.Shown() == topic {
				group.Items = append(group.Items, w.draft(item))
			}
		}
		groups = append(groups, group)
	}
	return groups
}

func (w memoryWriter) draft(item notes.ImportItem) appapi.MemoryDraftItem {
	carry := memoryimport.CarryOf(item)
	out := appapi.MemoryDraftItem{DraftItemId: strconv.Itoa(item.Position), Text: item.Text, Group: string(item.Topic.Shown()), Carry: string(carry), Choice: string(item.Choice),
		Choices: []appapi.MemoryDraftChoice{}}
	if carry == memory.CarryEssential {
		out.CarryLabel = optional(w.say("memory.carry.essential", nil))
	}
	prefix := "memory.import.choice."
	if item.Relation != "" {
		prefix += string(item.Relation) + "."
		kind := item.Relation
		if kind == notes.ImportRepeated { // App 上和「已经记着了」同一个样子，label 写明是和哪一边的一样
			kind = notes.ImportDuplicate
		}
		out.Relation = &appapi.MemoryDraftRelation{Kind: string(kind), Label: w.say("memory.import.relation."+string(item.Relation), nil), Text: item.RelatedText}
	}
	for _, choice := range memoryimport.Choices(item) {
		out.Choices = append(out.Choices, appapi.MemoryDraftChoice{Value: string(choice), Label: w.say(prefix+string(choice), nil)})
	}
	return out
}

// fit 是照现在选的存会怎样；都放得下的没有。
func (w memoryWriter) fit(fit memory.Fit) *string {
	if fit.EssentialOver > 0 {
		return optional(w.say("memory.import.notice.essential_full", countOf(fit.EssentialOver)))
	}
	var lines []string
	if fit.Demoted > 0 {
		lines = append(lines, w.say("memory.import.notice.demoted", countOf(fit.Demoted)))
	}
	if fit.NotCarried > 0 {
		lines = append(lines, w.say("memory.import.notice.not_carried", countOf(fit.NotCarried)))
	}
	return optional(strings.Join(lines, " "))
}

// withheld 写明没收什么、为什么；都收了的没有。
func (w memoryWriter) withheld(kinds map[string]int) *string {
	var parts []string
	for _, secret := range memoryimport.Secrets {
		if count := kinds[string(secret)]; count > 0 {
			parts = append(parts, w.say("memory.import.withheld."+string(secret), countOf(count)))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return optional(w.say("memory.import.withheld", map[string]string{"items": strings.Join(parts, w.say("list_separator", nil))}))
}

// openImport 是记忆页上搬过来那一份的入口；没有、读不出来的为 nil（读不出来的记日志，不耽误这一页）。
func (w memoryWriter) openImport(ctx context.Context, person string) *appapi.MemoryImportBrief {
	if w.server.opts.MemoryImports == nil {
		return nil
	}
	view, err := w.server.opts.MemoryImports.Open(ctx, person)
	if err != nil {
		w.server.logger.Warn("读搬过来的那一份出错：记忆页上不显示", "err", err)
		return nil
	}
	if view.ID == "" {
		return nil
	}
	brief := appapi.MemoryImportBrief{ImportId: view.ID, State: string(view.State), Title: w.say("memory.import.brief."+string(view.State), nil)}
	switch view.State {
	case notes.ImportReady:
		brief.Note = optional(w.say("memory.import.brief.ready.note", countOf(len(view.Items))))
	case notes.ImportFailed:
		brief.Note = optional(w.say("memory.import.failed."+view.Problem, nil))
	}
	return &brief
}

// importProblem 是搬过来的几个接口共用的「出错 → 状态和错误码」。
func (s *Server) importProblem(ctx context.Context, what string, view memoryimport.View, err error) problemReply {
	writer := s.memoryWriter(ctx)
	switch {
	case errors.Is(err, notes.ErrImportNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
	case errors.Is(err, notes.ErrImportOpen):
		return s.conflict(ctx, writer.say("memory.import.open", nil))
	case errors.Is(err, notes.ErrImportChanged):
		return s.conflict(ctx, writer.say("memory.import.changed", nil))
	case errors.Is(err, memoryimport.ErrNothingChosen):
		return s.conflict(ctx, writer.say("memory.import.save.none", nil))
	case errors.Is(err, memory.ErrEssentialFull):
		if notice := writer.fit(view.Fit); notice != nil {
			return s.conflict(ctx, *notice)
		}
		return s.conflict(ctx, writer.say("note.essential_full", nil)) // 刚刚在别处又记了一条永远带着的
	case errors.Is(err, memoryimport.ErrEmpty):
		return s.invalid(ctx, fieldIssue{pointer: []string{"text"}, rule: "required"})
	case errors.Is(err, memory.ErrTooLong):
		return s.invalid(ctx, fieldIssue{pointer: []string{"text"}, rule: "maxLength", values: map[string]string{"limit": strconv.Itoa(memory.MaxContentRunes)}})
	case errors.Is(err, memoryimport.ErrUnknownChoice):
		return s.invalid(ctx, fieldIssue{pointer: []string{"choice"}, rule: "unknown_choice"})
	}
	return s.internalError(ctx, what, err)
}

// importPerson 是这次请求的人；没登录、没开搬过来时 denied 不为 nil。
func (s *Server) importPerson(ctx context.Context) (person string, denied *problemReply) {
	account, denied := s.me(ctx)
	if denied == nil && s.opts.MemoryImports == nil {
		problem := s.notImplemented(ctx)
		denied = &problem
	}
	return account.OwnerPerson, denied
}

// StartMemoryImport 实现 appapi.StrictServerInterface。
func (s *Server) StartMemoryImport(ctx context.Context, request appapi.StartMemoryImportRequestObject) (appapi.StartMemoryImportResponseObject, error) {
	person, denied := s.importPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	if utf8.RuneCountInString(request.Body.Text) > maxMessageRunes {
		return s.invalid(ctx, fieldIssue{pointer: []string{"text"}, rule: "maxLength", values: map[string]string{"limit": strconv.Itoa(maxMessageRunes)}}), nil
	}
	view, err := s.opts.MemoryImports.Start(ctx, person, request.Body.Text)
	if err != nil {
		return s.importProblem(ctx, "开始整理搬过来的", view, err), nil
	}
	return appapi.StartMemoryImport202JSONResponse(s.memoryWriter(ctx).imported(ctx, person, view)), nil
}

// GetMemoryImport 实现 appapi.StrictServerInterface。
func (s *Server) GetMemoryImport(ctx context.Context, request appapi.GetMemoryImportRequestObject) (appapi.GetMemoryImportResponseObject, error) {
	person, denied := s.importPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	view, err := s.opts.MemoryImports.Find(ctx, person, request.ImportId)
	if err != nil {
		return s.importProblem(ctx, "读搬过来的草稿", view, err), nil
	}
	return appapi.GetMemoryImport200JSONResponse(s.memoryWriter(ctx).imported(ctx, person, view)), nil
}

// DiscardMemoryImport 实现 appapi.StrictServerInterface。
func (s *Server) DiscardMemoryImport(ctx context.Context, request appapi.DiscardMemoryImportRequestObject) (appapi.DiscardMemoryImportResponseObject, error) {
	person, denied := s.importPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	if err := s.opts.MemoryImports.Discard(ctx, person, request.ImportId); err != nil {
		return s.importProblem(ctx, "不要搬过来的草稿", memoryimport.View{}, err), nil
	}
	return appapi.DiscardMemoryImport204Response{}, nil
}

// UpdateMemoryDraftItem 实现 appapi.StrictServerInterface。
func (s *Server) UpdateMemoryDraftItem(ctx context.Context, request appapi.UpdateMemoryDraftItemRequestObject) (appapi.UpdateMemoryDraftItemResponseObject, error) {
	person, denied := s.importPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	position, err := strconv.Atoi(request.DraftItemId)
	if err != nil {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	patch := memoryimport.Patch{Text: request.Body.Text}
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
	if request.Body.Choice != nil {
		choice := notes.ImportChoice(*request.Body.Choice)
		patch.Choice = &choice
	}
	view, err := s.opts.MemoryImports.Edit(ctx, person, request.ImportId, position, patch)
	if err != nil {
		return s.importProblem(ctx, "改搬过来的草稿", view, err), nil
	}
	return appapi.UpdateMemoryDraftItem200JSONResponse(s.memoryWriter(ctx).imported(ctx, person, view)), nil
}

// SaveMemoryImport 实现 appapi.StrictServerInterface。
func (s *Server) SaveMemoryImport(ctx context.Context, request appapi.SaveMemoryImportRequestObject) (appapi.SaveMemoryImportResponseObject, error) {
	person, denied := s.importPerson(ctx)
	if denied != nil {
		return *denied, nil
	}
	view, err := s.opts.MemoryImports.Save(ctx, person, request.ImportId, request.Body.Revision)
	if err != nil {
		return s.importProblem(ctx, "存搬过来的", view, err), nil
	}
	return appapi.SaveMemoryImport200JSONResponse(s.memoryWriter(ctx).imported(ctx, person, view)), nil
}
