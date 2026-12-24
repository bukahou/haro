package appserver

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/dataexport"
)

// 导出全部数据：做、看做到哪了、下载、不要了。里面有什么见 export_contents.go。

const exportFilePattern = "GET " + PathPrefix + "me/export/file"

// exportRefreshSeconds：在做的时候 App 隔几秒再取一次。定值
const exportRefreshSeconds = 3

// Exports 做、存导出（dataexport.Service 实现）。
type Exports interface {
	UseSource(source dataexport.Source)
	Start(ctx context.Context, account accounts.Account, language string) (accounts.DataExport, error)
	Of(ctx context.Context, accountID string) (export accounts.DataExport, step string, ok bool, err error)
	File(ctx context.Context, accountID string) (*os.File, accounts.DataExport, error)
	Discard(ctx context.Context, accountID string) error
}

func (s *Server) exportText(ctx context.Context, key string, values map[string]string) string {
	return s.texts.say(s.languageOf(ctx), "export."+key, values)
}

var exportHours = map[string]string{"hours": strconv.Itoa(int(dataexport.KeepFor / time.Hour))}

// GetDataExport 实现 appapi.StrictServerInterface。
func (s *Server) GetDataExport(ctx context.Context, _ appapi.GetDataExportRequestObject) (appapi.GetDataExportResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Exports == nil {
		return s.notImplemented(ctx), nil
	}
	out := appapi.DataExportPage{KeepNote: s.exportText(ctx, "keep", exportHours), CanStart: true, Sections: s.exportSections(ctx)}
	export, step, ok, err := s.opts.Exports.Of(ctx, account.ID)
	if err != nil {
		return s.internalError(ctx, "读导出", err), nil
	}
	if ok {
		out.Export = new(s.exportOf(ctx, export, step))
		if export.State == accounts.ExportRunning {
			out.CanStart, out.BlockedNote = false, optional(s.exportText(ctx, "blocked.running", nil))
		}
	}
	return appapi.GetDataExport200JSONResponse(out), nil
}

// exportSections 是里面有什么、没有导出什么：App 里和压缩包里的目录写的是同一份。
func (s *Server) exportSections(ctx context.Context) []appapi.NoteSection {
	excluded := s.noteSection(ctx, nil, "export.excluded", "export.excluded.deleted", "export.excluded.voiceprint", "export.excluded.credentials")
	if closed := s.closedNames(ctx); closed != "" {
		excluded.Items = append(excluded.Items, s.exportText(ctx, "excluded.unavailable", map[string]string{"features": closed}))
	}
	inside := []string{"export.contents.conversations", "export.contents.calendar", "export.contents.expenses", "export.contents.records"}
	if s.hearsServices(ctx) {
		inside = append(inside, "export.contents.services")
	}
	return []appapi.NoteSection{s.noteSection(ctx, nil, "export.contents", append(inside, "export.contents.settings")...), excluded}
}

func (s *Server) exportOf(ctx context.Context, export accounts.DataExport, step string) appapi.DataExport {
	state := string(export.State)
	out := appapi.DataExport{ExportId: export.ID, State: state, CreatedAt: export.CreatedAt}
	values := map[string]string{"hours": exportHours["hours"], "size": sizeText(export.Bytes)}
	out.Label = s.exportText(ctx, "state."+state, values)
	switch export.State {
	case accounts.ExportRunning:
		if step == "" {
			step = exportStepStart
		}
		out.Note, out.RefreshAfterSeconds = optional(s.exportText(ctx, "note.step."+step, nil)), new(exportRefreshSeconds)
	case accounts.ExportReady:
		until := export.ExpiresAt
		out.ExpiresAt, out.Bytes = &until, &export.Bytes
		out.Note = optional(s.exportText(ctx, "note.ready", map[string]string{"until": s.opts.Phrases.TimeText(s.languageOf(ctx), until, until, false)}))
	case accounts.ExportFailed:
		out.Note = optional(s.exportText(ctx, "problem."+export.Problem, map[string]string{"limit": sizeText(dataexport.MaxBytes)}))
	case accounts.ExportExpired:
		out.Note = optional(s.exportText(ctx, "note.expired", nil))
	}
	return out
}

// sizeText 是给人看的大小。
func sizeText(bytes int64) string {
	switch mega := float64(bytes) / (1 << 20); {
	case mega >= 1024:
		return fmt.Sprintf("%.1f GB", mega/1024)
	case mega >= 0.95:
		return fmt.Sprintf("%.1f MB", mega)
	}
	return fmt.Sprintf("%d KB", max(1, bytes>>10))
}

// StartDataExport 实现 appapi.StrictServerInterface。
func (s *Server) StartDataExport(ctx context.Context, _ appapi.StartDataExportRequestObject) (appapi.StartDataExportResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Exports == nil {
		return s.notImplemented(ctx), nil
	}
	export, err := s.opts.Exports.Start(ctx, account, s.languageOf(ctx))
	var space *dataexport.SpaceError
	switch {
	case errors.Is(err, dataexport.ErrRunning):
		return s.conflict(ctx, s.exportText(ctx, "blocked.running", nil)), nil
	case errors.Is(err, dataexport.ErrBusy):
		return s.conflict(ctx, s.exportText(ctx, "blocked.busy", nil)), nil
	case errors.Is(err, dataexport.ErrTooLarge):
		return s.conflict(ctx, s.exportText(ctx, "problem.too_large", map[string]string{"limit": sizeText(dataexport.MaxBytes)})), nil
	case errors.As(err, &space):
		s.logger.Warn("导出：数据盘不够，没有开始", "account", account.ID, "need", space.Need, "have", space.Have)
		return s.conflict(ctx, s.exportText(ctx, "blocked.space", map[string]string{"need": sizeText(space.Need), "have": sizeText(space.Have)})), nil
	case err != nil:
		return s.internalError(ctx, "开始导出", err), nil
	}
	return appapi.StartDataExport202JSONResponse(s.exportOf(ctx, export, "")), nil
}

// DiscardDataExport 实现 appapi.StrictServerInterface。
func (s *Server) DiscardDataExport(ctx context.Context, _ appapi.DiscardDataExportRequestObject) (appapi.DiscardDataExportResponseObject, error) {
	account, denied := s.me(ctx)
	if denied != nil {
		return *denied, nil
	}
	if s.opts.Exports == nil {
		return s.notImplemented(ctx), nil
	}
	if err := s.opts.Exports.Discard(ctx, account.ID); err != nil {
		return s.internalError(ctx, "不要导出了", err), nil
	}
	return appapi.DiscardDataExport204Response{}, nil
}

// getDataExportFile 下载做好的那一份；断了能接着下（Range）。
func (s *Server) getDataExportFile(w http.ResponseWriter, r *http.Request) {
	account, ok := s.bearerAccount(w, r)
	if !ok {
		return
	}
	if s.opts.Exports == nil {
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	}
	file, export, err := s.opts.Exports.File(r.Context(), account.ID)
	switch {
	case errors.Is(err, dataexport.ErrNone):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case err != nil:
		s.logger.Error("取导出出错", "account", account.ID, "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	defer file.Close()
	s.logger.Info("下载导出", "account", account.ID, "export", export.ID, "range", r.Header.Get("Range") != "")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "haro-" + export.CreatedAt.Local().Format("20060102") + ".zip"}))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("ETag", `"`+export.ID+`"`) // 接着下的是不是同一份
	http.ServeContent(w, r, "", export.FinishedAt, file)
}
