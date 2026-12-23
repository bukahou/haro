package appserver

import (
	"context"

	"github.com/bukahou/haro/internal/appapi"
)

// ListOutreach 实现 appapi.StrictServerInterface。
func (s *Server) ListOutreach(ctx context.Context, _ appapi.ListOutreachRequestObject) (appapi.ListOutreachResponseObject, error) {
	return s.notImplemented(ctx), nil
}

// MarkOutreachSeen 实现 appapi.StrictServerInterface。
func (s *Server) MarkOutreachSeen(ctx context.Context, _ appapi.MarkOutreachSeenRequestObject) (appapi.MarkOutreachSeenResponseObject, error) {
	return s.notImplemented(ctx), nil
}

// GetOutreachSettings 实现 appapi.StrictServerInterface。
func (s *Server) GetOutreachSettings(ctx context.Context, _ appapi.GetOutreachSettingsRequestObject) (appapi.GetOutreachSettingsResponseObject, error) {
	return s.notImplemented(ctx), nil
}

// UpdateOutreachSettings 实现 appapi.StrictServerInterface。
func (s *Server) UpdateOutreachSettings(ctx context.Context, _ appapi.UpdateOutreachSettingsRequestObject) (appapi.UpdateOutreachSettingsResponseObject, error) {
	return s.notImplemented(ctx), nil
}
