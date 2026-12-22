package appserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/research"
)

// 后台调查：最近的几个、一个的结论和来源；在查的查到哪一步、取消、补一句条件；接着它问（sendMessage 的 research_task_id）。

// researchRefreshSeconds 是 App 正显示着一个在查的调查时隔几秒再取一次。定值：一步一般几秒到十几秒，再密也看不出新东西
const researchRefreshSeconds = 4

func (s *Server) researchTaskOf(ctx context.Context, task research.Task) appapi.ResearchTask {
	language := s.languageOf(ctx)
	reply := appapi.ResearchTask{TaskId: task.ID, Question: task.Question, Status: appapi.ResearchStatus(task.Status),
		StatusLabel: s.texts.say(language, "research."+string(task.Status), nil), Conclusion: optional(task.Conclusion),
		Sources: append([]string{}, task.Sources...), StopReason: optional(task.StopReason), CreatedAt: task.CreatedAt}
	conditions, sources := append([]string{}, task.Conditions...), make([]appapi.WebSource, 0, len(task.Sources))
	for i, source := range task.Sources {
		title := ""
		if i < len(task.SourceTitles) {
			title = task.SourceTitles[i]
		}
		sources = append(sources, webSource(title, source))
	}
	reply.Conditions, reply.SourceList = &conditions, &sources
	if task.Status.Finished() || task.Progress == nil {
		return reply
	}
	reply.Progress = &appapi.ResearchProgress{Step: string(task.Progress.Step), Label: task.ProgressText, UpdatedAt: task.Progress.At,
		RefreshAfterSeconds: researchRefreshSeconds}
	reply.Cancel, reply.AddCondition = &appapi.AnswerAction{Available: true}, &appapi.AnswerAction{Available: task.ConditionBlock == ""}
	if task.ConditionBlock != "" {
		reply.AddCondition.Reason = optional(s.conditionReason(language, task.ConditionBlock))
	}
	return reply
}

// ListResearchTasks 实现 appapi.StrictServerInterface。
func (s *Server) ListResearchTasks(ctx context.Context, _ appapi.ListResearchTasksRequestObject) (appapi.ListResearchTasksResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Research == nil {
		return s.absent(ctx, appapi.UnavailableFeatureResearch), nil
	}
	tasks, err := s.opts.Research.Tasks(brain.WithLanguage(ctx, s.languageOf(ctx)), account.OwnerPerson, researchListLimit)
	if err != nil {
		return s.internalError(ctx, "读调查", err), nil
	}
	out := appapi.ListResearchTasks200JSONResponse{}
	for _, task := range tasks {
		out = append(out, s.researchTaskOf(ctx, task))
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
	return appapi.GetResearchTask200JSONResponse(s.researchTaskOf(ctx, task)), nil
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
	return appapi.CancelResearchTask200JSONResponse(s.researchTaskOf(ctx, task)), nil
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
	return appapi.AddResearchCondition200JSONResponse(s.researchTaskOf(ctx, task)), nil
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
	return &brain.ToolCall{Name: research.StatusTool, Arguments: map[string]any{"id": *id}}, nil
}
