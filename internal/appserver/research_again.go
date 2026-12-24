package appserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/research"
)

// 调查的「再查一次」「分享结论」。

// noteAgain 填上再查一次的按钮、和上一次比的那几项。
func (s *Server) noteAgain(ctx context.Context, account accounts.Account, task research.Task, reply *appapi.ResearchTask) {
	language := s.languageOf(ctx)
	if task.PreviousID != 0 {
		reply.PreviousTaskId = &task.PreviousID
	}
	if task.NextID != 0 {
		reply.NextTaskId = &task.NextID
	}
	if !task.Status.Finished() {
		return
	}
	reply.Again = &appapi.AnswerAction{Available: true}
	if task.PreviousID == 0 || task.Conclusion == "" {
		return
	}
	previous, err := s.opts.Research.Task(ctx, account.OwnerPerson, task.PreviousID)
	if err != nil {
		s.logger.Warn("读不出上一次的调查：不写和哪次比", "id", task.ID, "err", err)
		return
	}
	if previous.Conclusion == "" {
		return
	}
	compared := appapi.ResearchComparison{Title: s.comparedWith(language, task, previous), Changes: []string{}}
	switch {
	case task.Compared == nil:
		compared.Note = optional(s.texts.say(language, "research.not_compared", nil))
	case len(task.Compared.Changes) == 0:
		compared.Note = optional(s.texts.say(language, "research.unchanged", nil))
	default:
		compared.Changes = task.Compared.Changes
	}
	reply.Comparison = &compared
}

// comparedWith 是「和哪一次比」：平常写日期；同一天查的两次写到几点，那一天就是今天的写「今天」。按家里的时区。
func (s *Server) comparedWith(language string, task, previous research.Task) string {
	before := previous.CreatedAt.Local()
	day := func(at time.Time) string { return at.Local().Format(time.DateOnly) }
	switch day(before) {
	default:
		return s.texts.say(language, "research.compared", map[string]string{"date": s.opts.Phrases.TimeText(language, before, before, true)})
	case day(time.Now()):
		return s.texts.say(language, "research.compared_today", map[string]string{"time": before.Format("15:04")})
	case day(task.CreatedAt):
		return strings.TrimSpace(s.texts.say(language, "research.compared", map[string]string{"date": s.opts.Phrases.TimeText(language, before, before, false) + " "}))
	}
}

// ResearchAgain 实现 appapi.StrictServerInterface。
func (s *Server) ResearchAgain(ctx context.Context, request appapi.ResearchAgainRequestObject) (appapi.ResearchAgainResponseObject, error) {
	account, denied := s.researchFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	ctx = brain.WithBillingPerson(brain.WithLanguage(ctx, s.languageOf(ctx)), account.OwnerPerson)
	task, err := s.opts.Research.Again(ctx, account.OwnerPerson, request.TaskId)
	var refused *research.DepthError
	switch {
	case errors.Is(err, research.ErrTaskNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case errors.Is(err, research.ErrStillRunning):
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "research.again.running", nil)), nil
	case errors.Is(err, research.ErrAlreadyAgain):
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "research.again.already", nil)), nil
	case errors.Is(err, research.ErrBusy):
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "research.again.busy", map[string]string{"limit": s.count(ctx, research.MaxRunning)})), nil
	case errors.As(err, &refused):
		return s.depthRefused(ctx, err, refused), nil
	case err != nil:
		if reply := s.budgetConflict(ctx, err); reply != nil {
			return *reply, nil
		}
		return s.internalError(ctx, "再查一次", err), nil
	}
	return appapi.ResearchAgain201JSONResponse(s.researchTaskOf(ctx, account, task)), nil
}

// budgetConflict 是额度用完了的 409：说明照给主人听的那句写；不是这一类的返回 nil。
func (s *Server) budgetConflict(ctx context.Context, err error) *problemReply {
	var spoken brain.SpokenError
	if !errors.As(err, &spoken) {
		return nil
	}
	key, values := spoken.Phrase()
	reply := s.conflict(ctx, s.opts.Phrases.Say(s.languageOf(ctx), key, values))
	return &reply
}

// ShareResearch 实现 appapi.StrictServerInterface。
func (s *Server) ShareResearch(ctx context.Context, request appapi.ShareResearchRequestObject) (appapi.ShareResearchResponseObject, error) {
	account, denied := s.researchFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	shared, err := s.opts.Research.Share(ctx, account.OwnerPerson, request.TaskId)
	switch {
	case errors.Is(err, research.ErrTaskNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case errors.Is(err, research.ErrNoConclusion):
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "research.share.nothing", nil)), nil
	case err != nil:
		return s.internalError(ctx, "写能发给别人的一份", err), nil
	}
	out := appapi.ResearchShare{Title: shared.Title, Conclusion: shared.Conclusion, SourceList: sourcesOfTask(shared.Task)}
	var text strings.Builder
	text.WriteString(shared.Title + "\n\n" + shared.Conclusion)
	for i, source := range out.SourceList {
		if i == 0 {
			text.WriteString("\n\n" + s.texts.say(s.languageOf(ctx), "research.share.sources", nil))
		}
		text.WriteString("\n- " + source.Title)
		if source.Url != nil {
			text.WriteString(" " + *source.Url)
		}
	}
	out.Text = text.String()
	if !shared.Cleaned {
		out.Note = optional(s.texts.say(s.languageOf(ctx), "research.share.unchecked", nil))
	}
	return appapi.ShareResearch200JSONResponse(out), nil
}

// researchFor 是这次请求的账号；没登录、没开调查时 denied 不为 nil。
func (s *Server) researchFor(ctx context.Context) (account accounts.Account, denied *problemReply) {
	account, denied = s.me(ctx)
	if denied == nil && s.opts.Research == nil {
		absent := s.absent(ctx, appapi.UnavailableFeatureResearch)
		denied = &absent
	}
	return account, denied
}
