package appserver

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/research"
)

// 后台调查：最近的几个、一个的结论和来源；在查的查到哪一步、取消、补一句条件、换成仔细的；接着它问（sendMessage 的 research_task_id）。

// researchRefreshSeconds 是 App 正显示着一个在查的调查时隔几秒再取一次。定值：一步一般几秒到十几秒，再密也看不出新东西
const researchRefreshSeconds = 4

func (s *Server) researchTaskOf(ctx context.Context, account accounts.Account, task research.Task) appapi.ResearchTask {
	language := s.languageOf(ctx)
	reply := appapi.ResearchTask{TaskId: task.ID, Question: task.Question, Status: appapi.ResearchStatus(task.Status),
		StatusLabel: s.texts.say(language, "research."+string(task.Status), nil), Conclusion: optional(task.Conclusion),
		Sources: append([]string{}, task.Sources...), StopReason: optional(task.StopReason), CreatedAt: task.CreatedAt}
	conditions, sources := append([]string{}, task.Conditions...), sourcesOfTask(task)
	reply.Conditions, reply.SourceList = &conditions, &sources
	reply.Depth = new(string(task.Depth))
	if task.Depth == research.DepthCareful {
		reply.DepthLabel = optional(s.texts.say(language, "research.depth.careful", nil))
	}
	s.noteAgain(ctx, account, task, &reply)
	if task.Status.Finished() || task.Progress == nil {
		return reply
	}
	reply.Progress = &appapi.ResearchProgress{Step: string(task.Progress.Step), Label: task.ProgressText, UpdatedAt: task.Progress.At,
		RefreshAfterSeconds: researchRefreshSeconds}
	reply.Cancel, reply.AddCondition = &appapi.AnswerAction{Available: true}, &appapi.AnswerAction{Available: task.ConditionBlock == ""}
	if task.ConditionBlock != "" {
		reply.AddCondition.Reason = optional(s.conditionReason(language, task.ConditionBlock))
	}
	reply.Estimate = optional(s.opts.Research.Estimate(language, task.Depth))
	reply.ChangeDepth = s.depthOption(ctx, account, task)
	return reply
}

// sourcesOfTask 是一个调查的来源，带着标题和网站名。
func sourcesOfTask(task research.Task) []appapi.WebSource {
	sources := make([]appapi.WebSource, 0, len(task.Sources))
	for i, source := range task.Sources {
		title := ""
		if i < len(task.SourceTitles) {
			title = task.SourceTitles[i]
		}
		sources = append(sources, webSource(title, source))
	}
	return sources
}

// depthRefused 是现在用不了仔细查的那种的回答。
func (s *Server) depthRefused(ctx context.Context, err error, refused *research.DepthError) problemReply {
	reply := s.tierProblem(ctx, err)
	if reply == nil { // 说不清是哪一类的：照用不了说
		problem := s.fail(ctx, http.StatusConflict, appapi.ErrorCodeHardUnavailable, nil)
		reply = &problem
	}
	said := refused.Said()
	reply.problem.Detail = &said
	return *reply
}

// depthOption 是在排队、在查的调查能换成另一种的那个按钮；不是管理员、没有仔细的那种时为 nil（不显示）。
func (s *Server) depthOption(ctx context.Context, account accounts.Account, task research.Task) *appapi.ResearchDepthOption {
	if account.Role != accounts.RoleAdmin || !s.opts.Research.CarefulOffered() {
		return nil
	}
	language, to := s.languageOf(ctx), research.DepthCareful
	if task.Depth == research.DepthCareful {
		to = research.DepthNormal
	}
	option := &appapi.ResearchDepthOption{To: string(to), Label: s.texts.say(language, "research.depth.to_"+string(to), nil),
		Note: s.opts.Research.Estimate(language, to), Available: true}
	var refused *research.DepthError
	switch {
	case task.ConditionBlock == research.ConditionFinished, task.ConditionBlock == research.ConditionConcluding:
		option.Available, option.Reason = false, optional(s.texts.say(language, "research.depth."+string(task.ConditionBlock), nil))
	case to == research.DepthCareful && errors.As(s.opts.Research.AllowCareful(brain.WithLanguage(ctx, language), account.OwnerPerson), &refused):
		option.Available, option.Reason = false, optional(refused.Said())
	}
	return option
}

// ChangeResearchDepth 实现 appapi.StrictServerInterface。
func (s *Server) ChangeResearchDepth(ctx context.Context, request appapi.ChangeResearchDepthRequestObject) (appapi.ChangeResearchDepthResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Research == nil {
		return s.absent(ctx, appapi.UnavailableFeatureResearch), nil
	}
	if request.TaskId <= 0 {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	ctx = brain.WithLanguage(ctx, s.languageOf(ctx))
	_, err := s.opts.Research.ChangeDepth(ctx, account.OwnerPerson, request.TaskId, research.Depth(request.Body.Depth))
	var late *research.DepthLateError
	var refused *research.DepthError
	switch {
	case errors.Is(err, research.ErrTaskNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case errors.As(err, &late):
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "research.depth."+string(late.Block), nil)), nil
	case errors.As(err, &refused):
		return s.depthRefused(ctx, err, refused), nil
	case errors.Is(err, brain.ErrInvalidArguments): // 不认得的一种：⛔ 不当成普通的
		return s.invalid(ctx, fieldIssue{pointer: []string{"depth"}, rule: "invalid"}), nil
	case err != nil:
		return s.internalError(ctx, "换调查的查法", err), nil
	}
	task, err := s.opts.Research.Task(ctx, account.OwnerPerson, request.TaskId)
	if err != nil {
		return s.internalError(ctx, "读换了查法的调查", err), nil
	}
	return appapi.ChangeResearchDepth200JSONResponse(s.researchTaskOf(ctx, account, task)), nil
}

// ListResearchTasks 实现 appapi.StrictServerInterface。
func (s *Server) ListResearchTasks(ctx context.Context, request appapi.ListResearchTasksRequestObject) (appapi.ListResearchTasksResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Research == nil {
		return s.absent(ctx, appapi.UnavailableFeatureResearch), nil
	}
	ctx = brain.WithLanguage(ctx, s.languageOf(ctx))
	find := func() ([]research.Task, error) {
		if query := strings.TrimSpace(deref(request.Params.Q)); query != "" {
			return s.opts.Research.Search(ctx, account.OwnerPerson, query, researchListLimit)
		}
		return s.opts.Research.Tasks(ctx, account.OwnerPerson, researchListLimit)
	}
	tasks, err := find()
	if err != nil {
		return s.internalError(ctx, "读调查", err), nil
	}
	out := appapi.ListResearchTasks200JSONResponse{}
	for _, task := range tasks {
		out = append(out, s.researchTaskOf(ctx, account, task))
	}
	return out, nil
}

// GetResearchTask 实现 appapi.StrictServerInterface。
func (s *Server) GetResearchTask(ctx context.Context, request appapi.GetResearchTaskRequestObject) (appapi.GetResearchTaskResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Research == nil {
		return s.absent(ctx, appapi.UnavailableFeatureResearch), nil
	}
	task, err := s.opts.Research.Task(brain.WithLanguage(ctx, s.languageOf(ctx)), account.OwnerPerson, request.TaskId)
	switch {
	case errors.Is(err, research.ErrTaskNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "读调查", err), nil
	}
	return appapi.GetResearchTask200JSONResponse(s.researchTaskOf(ctx, account, task)), nil
}

// conditionReason 是现在补不了条件的原因。
func (s *Server) conditionReason(language string, block research.ConditionBlock) string {
	return s.texts.say(language, "research.condition."+string(block), nil)
}

// CancelResearchTask 实现 appapi.StrictServerInterface。
func (s *Server) CancelResearchTask(ctx context.Context, request appapi.CancelResearchTaskRequestObject) (appapi.CancelResearchTaskResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Research == nil {
		return s.absent(ctx, appapi.UnavailableFeatureResearch), nil
	}
	if request.TaskId <= 0 { // 0 在服务层是「最近一个」：App 点的一定是具体的
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	task, err := s.opts.Research.Cancel(brain.WithLanguage(ctx, s.languageOf(ctx)), account.OwnerPerson, request.TaskId)
	var finished *research.FinishedError
	switch {
	case errors.Is(err, research.ErrTaskNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case errors.As(err, &finished):
		return s.conflict(ctx, s.texts.say(s.languageOf(ctx), "research.finished", nil)), nil
	case err != nil:
		return s.internalError(ctx, "取消调查", err), nil
	}
	return appapi.CancelResearchTask200JSONResponse(s.researchTaskOf(ctx, account, task)), nil
}

// AddResearchCondition 实现 appapi.StrictServerInterface。
func (s *Server) AddResearchCondition(ctx context.Context, request appapi.AddResearchConditionRequestObject) (appapi.AddResearchConditionResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Research == nil {
		return s.absent(ctx, appapi.UnavailableFeatureResearch), nil
	}
	if request.TaskId <= 0 {
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	}
	ctx = brain.WithLanguage(ctx, s.languageOf(ctx))
	_, err := s.opts.Research.AddCondition(ctx, account.OwnerPerson, request.TaskId, request.Body.Text)
	var blocked *research.ConditionError
	switch {
	case errors.Is(err, research.ErrTaskNotFound):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case errors.As(err, &blocked):
		return s.conflict(ctx, s.conditionReason(s.languageOf(ctx), blocked.Block)), nil
	case errors.Is(err, brain.ErrInvalidArguments): // 只有空白的（长短契约那层核对过）
		return s.invalid(ctx, fieldIssue{pointer: []string{"text"}, rule: "required"}), nil
	case err != nil:
		return s.internalError(ctx, "给调查补条件", err), nil
	}
	task, err := s.opts.Research.Task(ctx, account.OwnerPerson, request.TaskId)
	if err != nil {
		return s.internalError(ctx, "读补了条件的调查", err), nil
	}
	return appapi.AddResearchCondition200JSONResponse(s.researchTaskOf(ctx, account, task)), nil
}

// askedResearch 是这一句接着哪个调查问的：先取出它的结论和来源（和对话里的模型自己取时同一个工具）。没带时为 nil。
func (s *Server) askedResearch(ctx context.Context, person string, id *int64) (*brain.ToolCall, *problemReply) {
	if id == nil {
		return nil, nil
	}
	if s.opts.Research == nil {
		absent := s.absent(ctx, appapi.UnavailableFeatureResearch)
		return nil, &absent
	}
	if _, err := s.opts.Research.Task(ctx, person, *id); err != nil {
		if errors.Is(err, research.ErrTaskNotFound) {
			invalid := s.fail(ctx, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "research_task_id"})
			return nil, &invalid
		}
		failed := s.internalError(ctx, "读接着问的调查", err)
		return nil, &failed
	}
	return &brain.ToolCall{Name: research.StatusTool, Arguments: map[string]any{"id": *id, "earlier": true}}, nil
}
