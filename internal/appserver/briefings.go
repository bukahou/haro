package appserver

import (
	"context"
	"errors"
	"net/http"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/briefing"
	"github.com/bukahou/haro/internal/outreach"
)

// Briefings 是早晚的简报（briefing.Service 实现）。
type Briefings interface {
	Current(ctx context.Context, person string, edition outreach.Edition, language string) (briefing.Shown, error)
	MoreNote(language string, section briefing.Section) string
}

// briefingRefreshSeconds：正在出的简报，App 隔几秒再取一次。定值：手机的通知一响就点开的人在等，出一份多半只要一两秒
const briefingRefreshSeconds = 3

// GetBriefing 实现 appapi.StrictServerInterface。
func (s *Server) GetBriefing(ctx context.Context, request appapi.GetBriefingRequestObject) (appapi.GetBriefingResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Briefings == nil {
		return s.notImplemented(ctx), nil
	}
	language := s.languageOf(ctx)
	shown, err := s.opts.Briefings.Current(ctx, account.OwnerPerson, outreach.Edition(request.Edition), language)
	switch {
	case errors.Is(err, briefing.ErrUnknownEdition):
		return s.fail(ctx, http.StatusNotFound, appapi.ErrorCodeNotFound, nil), nil
	case err != nil:
		return s.internalError(ctx, "取简报", err), nil
	}
	out := appapi.Briefing{Edition: string(shown.Edition), Title: shown.Title, Date: openapi_types.Date{Time: shown.Day}, Sections: []appapi.BriefingSection{},
		EmptyNote: optional(shown.EmptyNote), OutreachId: optional(shown.OutreachID), Current: shown.Current, StateNote: optional(shown.StateNote)}
	if shown.Issuing {
		out.RefreshAfterSeconds = new(briefingRefreshSeconds)
	}
	for _, section := range shown.Sections {
		written := appapi.BriefingSection{Kind: string(section.Kind), Label: section.Label, Lines: []appapi.BriefingLine{}, MoreNote: optional(s.opts.Briefings.MoreNote(language, section))}
		for _, line := range section.Lines {
			item := appapi.BriefingLine{Text: line.Text}
			if line.Target.Screen != "" {
				item.Target = new(outreachTargetOf(brain.Outreach{Target: line.Target}, shown.Day))
			}
			written.Lines = append(written.Lines, item)
		}
		out.Sections = append(out.Sections, written)
	}
	return appapi.GetBriefing200JSONResponse(out), nil
}
