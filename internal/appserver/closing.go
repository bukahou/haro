package appserver

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 自己注销账号（accounts.Closer）。正在注销的账号登录得进来，但是只有契约里标了 x-allowed-while-closing 的几个接口能用（见 loginGate），
// 别的都回 403 account_closing。

// AccountCloser 注销、撤销（accounts.Closer 实现）。
type AccountCloser interface {
	Close(ctx context.Context, id string) (accounts.Account, error)
	Reopen(ctx context.Context, id string) (accounts.Account, error)
}

// confirmName 是注销时要再输一次的名字：显示名称；没有名字的是账号编号的开头。
func confirmName(account accounts.Account) string {
	return cmp.Or(strings.TrimSpace(account.DisplayName), account.ID[:min(8, len(account.ID))])
}

// GetAccountClosing 实现 appapi.StrictServerInterface。
func (s *Server) GetAccountClosing(ctx context.Context, _ appapi.GetAccountClosingRequestObject) (appapi.GetAccountClosingResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	out, err := s.closingPage(ctx, account)
	if err != nil {
		return s.internalError(ctx, "读注销到哪了", err), nil
	}
	return appapi.GetAccountClosing200JSONResponse(out), nil
}

// CloseAccount 实现 appapi.StrictServerInterface。
func (s *Server) CloseAccount(ctx context.Context, request appapi.CloseAccountRequestObject) (appapi.CloseAccountResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Closing == nil {
		return s.notImplemented(ctx), nil
	}
	if account.Role == accounts.RoleAdmin {
		return s.conflict(ctx, s.closingText(ctx, "blocked.admin", nil)), nil
	}
	typed := func(name string) string { return norm.NFC.String(strings.TrimSpace(name)) }
	if typed(request.Body.DisplayName) != typed(confirmName(account)) {
		return s.invalid(ctx, fieldIssue{pointer: []string{"display_name"}, rule: "close_name"}), nil
	}
	closed, err := s.opts.Closing.Close(ctx, account.ID)
	switch {
	case errors.Is(err, accounts.ErrIsAdmin):
		return s.conflict(ctx, s.closingText(ctx, "blocked.admin", nil)), nil
	case errors.Is(err, accounts.ErrAccountState):
		return s.fail(ctx, http.StatusConflict, appapi.ErrorCodeConflict, nil), nil
	case err != nil:
		return s.internalError(ctx, "注销账号", err), nil
	}
	out, err := s.closingPage(ctx, closed)
	if err != nil {
		return s.internalError(ctx, "读注销到哪了", err), nil
	}
	return appapi.CloseAccount200JSONResponse(out), nil
}

// UndoAccountClosing 实现 appapi.StrictServerInterface。
func (s *Server) UndoAccountClosing(ctx context.Context, _ appapi.UndoAccountClosingRequestObject) (appapi.UndoAccountClosingResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Closing == nil {
		return s.notImplemented(ctx), nil
	}
	back, err := s.opts.Closing.Reopen(ctx, account.ID)
	switch {
	case errors.Is(err, accounts.ErrAccountState), errors.Is(err, accounts.ErrIsAdmin):
		return s.conflict(ctx, s.closingText(ctx, "not_closing", nil)), nil
	case err != nil:
		return s.internalError(ctx, "撤销注销", err), nil
	}
	out := appapi.AccountClosing{State: closingOpen, Title: s.closingText(ctx, "title.undone", nil), Problems: []string{}, CanClose: true, ConfirmName: new(confirmName(back))}
	if out.Sections, err = s.afterUndo(ctx, back); err != nil {
		return s.internalError(ctx, "读撤销以后要重新来的", err), nil
	}
	return appapi.UndoAccountClosing200JSONResponse(out), nil
}

// AccountClosing.state 的值。
const (
	closingOpen    = "open"
	closingClosing = "closing"
)

func (s *Server) closingText(ctx context.Context, key string, values map[string]string) string {
	return s.texts.say(s.languageOf(ctx), "closing."+key, values)
}

// noteSection 是写好的一段：第一个键是标题，后面几个是一条一条的。
func (s *Server) noteSection(ctx context.Context, values map[string]string, title string, items ...string) appapi.NoteSection {
	section := appapi.NoteSection{Title: s.texts.say(s.languageOf(ctx), title, values), Items: make([]string, 0, len(items))}
	for _, item := range items {
		section.Items = append(section.Items, s.texts.say(s.languageOf(ctx), item, values))
	}
	return section
}

// closingPage 是注销那一页现在的样子。
func (s *Server) closingPage(ctx context.Context, account accounts.Account) (appapi.AccountClosing, error) {
	out := appapi.AccountClosing{State: closingOpen, Title: s.closingText(ctx, "title.open", nil), Problems: []string{}}
	if !account.ClosedByOwner {
		days := map[string]string{"days": strconv.Itoa(int(accounts.DeletionGrace / (24 * time.Hour)))}
		out.Sections = []appapi.NoteSection{
			s.noteSection(ctx, nil, "closing.now", "closing.now.devices", "closing.now.services", "closing.now.stops", "closing.now.voice"),
			s.noteSection(ctx, days, "closing.undo", "closing.undo.how"),
			s.noteSection(ctx, days, "closing.purge", "closing.purge.all", "closing.purge.spending"),
		}
		backups := map[string]string{"days": strconv.Itoa(int(sqliteschema.MaxBackupAge / (24 * time.Hour)))}
		out.Sections[2].Items = append(out.Sections[2].Items, s.closingText(ctx, "purge.backups", backups))
		if s.opts.Exports != nil {
			out.Sections = append(out.Sections, s.noteSection(ctx, nil, "closing.keep", "closing.keep.export"))
		}
		if out.CanClose = account.Role != accounts.RoleAdmin && s.opts.Closing != nil; !out.CanClose {
			out.BlockedNote = optional(s.closingText(ctx, "blocked.admin", nil))
		} else {
			out.ConfirmName = new(confirmName(account))
		}
		return out, nil
	}
	due := account.DeletionDueAt
	out.State, out.DueAt, out.CanUndo = closingClosing, &due, due.After(time.Now())
	out.Title = s.closingText(ctx, "title.closing", map[string]string{"date": s.opts.Phrases.TimeText(s.languageOf(ctx), dayOf(due), dayOf(due), true)})
	var err error
	if out.Sections, err = s.afterUndo(ctx, account); err != nil {
		return out, err
	}
	if s.opts.Connectors != nil {
		unrevoked, err := s.opts.Connectors.Unrevoked(ctx, account.OwnerPerson)
		if err != nil {
			return out, err
		}
		for _, connector := range unrevoked {
			out.Problems = append(out.Problems, s.closingText(ctx, "problem.service", map[string]string{"name": s.connectorOf(ctx, connector).Name}))
		}
	}
	if len(account.ClosingSteps) > 0 {
		out.Problems = append(out.Problems, s.closingText(ctx, "problem.unfinished", nil))
	}
	return out, nil
}

// afterUndo 是撤销以后哪些回得来、哪些要重新来。
func (s *Server) afterUndo(ctx context.Context, account accounts.Account) ([]appapi.NoteSection, error) {
	redo := []string{"closing.redo.terminals"}
	values := map[string]string{}
	if s.opts.Connectors != nil {
		list, err := s.opts.Connectors.List(ctx, account.OwnerPerson)
		if err != nil {
			return nil, err
		}
		var names []string
		for _, connector := range list {
			names = append(names, s.connectorOf(ctx, connector).Name)
		}
		if len(names) > 0 {
			slices.Sort(names)
			values["names"] = strings.Join(names, "、")
			redo = append(redo, "closing.redo.services")
		}
	}
	if s.opts.Research != nil {
		redo = append(redo, "closing.redo.research")
	}
	if s.opts.Exports != nil {
		redo = append(redo, "closing.redo.export")
	}
	return []appapi.NoteSection{s.noteSection(ctx, nil, "closing.back", "closing.back.data", "closing.back.voice", "closing.back.reminders"), s.noteSection(ctx, values, "closing.redo", redo...)}, nil
}
