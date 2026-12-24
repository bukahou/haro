package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"time"

	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/spending"
)

// 对话里发的文件（PDF、txt、md、csv）：上传、取回、发之前写好页数和大约多少钱。请求体、响应是文件本身，手写挂载。

const (
	fileUploadPattern = "POST " + PathPrefix + "conversations/{conversationId}/files"
	filePattern       = "GET " + PathPrefix + "files/{fileId}"
)

// FileQuoter 估发一份文件大约多少钱（组装时接 spending.Guard.QuoteFile）；least、most 是大约多少 token。没有这一档时 ok 为 false。
type FileQuoter interface {
	QuoteFile(tier brain.AnswerTier, least, most int) (quote spending.FileQuote, ok bool, err error)
}

// uploadFile 是在一条对话里传一份文件：请求体就是文件，边收边存。
func (s *Server) uploadFile(w http.ResponseWriter, r *http.Request) {
	account, ok := s.bearerAccount(w, r)
	if !ok {
		return
	}
	if s.opts.Chat == nil || !s.opts.AcceptsFiles {
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	}
	body, started := meterBody(r), time.Now()
	file, preview, err := s.opts.Chat.UploadFile(r.Context(), account.OwnerPerson, threadOf(r.PathValue("conversationId")), r.URL.Query().Get("name"), r.Body)
	switch why := s.fileProblem(r.Context(), err); {
	case errors.Is(err, chat.ErrNotFound):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case errors.Is(err, chat.ErrNoFiles):
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	case why != "":
		s.logger.Info("没收下一份文件", "bytes", body.read, "err", err) // 错误里只有哪一种、超了多少，没有文件里的字、没有名字
		problem := s.problem(r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, nil)
		problem.Detail = &why // 说的是这份文件，App 写在它的名字下面，不加「请求的内容不对」
		writeProblemJSON(w, problem)
		return
	case errors.Is(err, io.ErrUnexpectedEOF), err != nil && r.Context().Err() != nil: // 传到一半断了
		s.logBrokenBody(r, body, started, err)
		return
	case err != nil:
		s.logger.Error("存文件出错", "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	sent := s.sentFile(r.Context(), fileOf(file))
	once := file.Thread == brain.VoiceThread && !brain.StaysInVoiceTalk(fileOf(file)) // 家里说话的那条只带小的：大的只有发的这一句看得到
	out := appapi.UploadedFile{FileId: sent.FileId, Name: sent.Name, Kind: sent.Kind, SizeLabel: sent.SizeLabel, Preview: optional(preview), CostNotes: s.fileCosts(r.Context(), account, fileOf(file), once)}
	if once {
		out.HistoryNote = optional(s.texts.say(s.languageOf(r.Context()), "file.once_in_voice", nil))
	}
	if file.Pages > 0 {
		out.Pages = &file.Pages
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(out)
}

func fileOf(attachment conversationstore.Attachment) brain.FileAttachment {
	return brain.FileAttachment{ID: attachment.ID, Kind: attachment.Kind, Name: attachment.Name, Pages: attachment.Pages, Runes: attachment.Runes, Bytes: attachment.Bytes}
}

// fileProblem 是这份文件为什么不收，写好的一句；不是文件的问题时为空。
func (s *Server) fileProblem(ctx context.Context, err error) string {
	say := func(key string, limit int) string {
		values := map[string]string{"limit": s.count(ctx, limit)}
		var over *attachments.LimitError
		if errors.As(err, &over) {
			values["count"] = s.count(ctx, over.Have)
		}
		return s.texts.say(s.languageOf(ctx), "file."+key, values)
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, attachments.ErrDocumentTooLarge), errors.As(err, &tooLarge):
		return say("too_large", attachments.MaxDocumentBytes>>20)
	case errors.Is(err, attachments.ErrTextTooLarge):
		return say("text_too_large", attachments.MaxTextRunes)
	case errors.Is(err, attachments.ErrDocumentTooManyPages):
		return say("too_many_pages", attachments.MaxDocumentPages)
	case errors.Is(err, attachments.ErrDocumentTooLong):
		return say("too_long", attachments.MaxTextRunes)
	case errors.Is(err, attachments.ErrDocumentEncrypted):
		return say("encrypted", 0)
	case errors.Is(err, attachments.ErrDocumentUnreadable):
		return say("unreadable", 0)
	case errors.Is(err, attachments.ErrDocumentEncoding):
		return say("encoding", 0)
	case errors.Is(err, attachments.ErrDocumentKind):
		return say("kind", 0)
	case errors.Is(err, attachments.ErrDocumentEmpty):
		return say("empty", 0)
	}
	return ""
}

// count 是给人看的数（带千位分隔）。
func (s *Server) count(ctx context.Context, n int) string {
	return message.NewPrinter(language.Make(s.languageOf(ctx))).Sprint(n)
}

// sentFile 写成给 App 直接显示的样子。
func (s *Server) sentFile(ctx context.Context, file brain.FileAttachment) appapi.SentFile {
	size := s.texts.say(s.languageOf(ctx), "file.chars", map[string]string{"count": s.count(ctx, file.Runes)})
	if file.Kind == brain.FilePDF {
		size = s.texts.say(s.languageOf(ctx), "file.pages", map[string]string{"count": s.count(ctx, file.Pages)})
	}
	return appapi.SentFile{FileId: file.ID, Name: file.Name, Kind: file.Kind, SizeLabel: size}
}

// fileCosts 是发出去大约多少钱，每一档一句；once = 只有发的这一句带着它。估不出来的（汇率、价格不知道）只记日志、不给。
func (s *Server) fileCosts(ctx context.Context, account accounts.Account, file brain.FileAttachment, once bool) []appapi.FileCostNote {
	notes := []appapi.FileCostNote{}
	if s.opts.FileCosts == nil {
		return notes
	}
	tiers := []brain.AnswerTier{brain.TierDaily}
	if account.Role == accounts.RoleAdmin && s.opts.Hard != nil {
		tiers = append(tiers, brain.TierHard)
	}
	least, most := file.Tokens()
	for _, tier := range tiers {
		quote, ok, err := s.opts.FileCosts.QuoteFile(tier, least, most)
		if err != nil {
			s.logger.Warn("估不出发一份文件大约多少钱：不给", "tier", tier, "err", err)
		}
		if ok && err == nil {
			notes = append(notes, appapi.FileCostNote{Tier: appapi.AnswerTier(tier), Label: s.costNote(ctx, quote, once)})
		}
	}
	return notes
}

// costNote 是一句「发出去大约 37–71 日元，之后接着说每句大约 2–4 日元；隔 1 小时以上再说，要再付一次开头那么多」；
// 第一句都不到一块钱的只写不到一块，只带这一句的没有「之后」。
func (s *Server) costNote(ctx context.Context, quote spending.FileQuote, once bool) string {
	lang := s.languageOf(ctx)
	one := s.opts.Phrases.MoneyText(lang, money.Of(1, quote.First[1].Currency))
	between := func(amounts [2]money.Amount) string {
		least, most := money.Grouped(amounts[0].Rounded()), money.Grouped(amounts[1].Rounded())
		switch text := s.opts.Phrases.MoneyText(lang, amounts[1]); {
		case amounts[1].Value() < 1:
			return s.texts.say(lang, "file.cost_under", map[string]string{"one": one})
		case least == most || amounts[0].Value() < 1:
			return text
		default:
			return s.texts.say(lang, "file.cost_range", map[string]string{"least": least, "most": text})
		}
	}
	if quote.First[1].Value() < 1 {
		return s.texts.say(lang, "file.cost_small", map[string]string{"one": one})
	}
	if once {
		return s.texts.say(lang, "file.cost_once", map[string]string{"first": between(quote.First)})
	}
	unit, count := "file.gap_minutes", int(quote.KeptFor/time.Minute)
	if quote.KeptFor >= time.Hour {
		unit, count = "file.gap_hours", int(quote.KeptFor/time.Hour)
	}
	gap := s.texts.say(lang, unit, map[string]string{"count": strconv.Itoa(count)})
	return s.texts.say(lang, "file.cost", map[string]string{"first": between(quote.First), "later": between(quote.Later), "gap": gap})
}

// getFile 是取回自己发过的一份文件。
func (s *Server) getFile(w http.ResponseWriter, r *http.Request) {
	account, ok := s.bearerAccount(w, r)
	if !ok {
		return
	}
	if s.opts.Chat == nil {
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	}
	file, attachment, err := s.opts.Chat.File(r.Context(), account.OwnerPerson, r.PathValue("fileId"))
	switch {
	case errors.Is(err, chat.ErrNotFound), errors.Is(err, chat.ErrNoFiles):
		s.writeProblem(w, r, http.StatusNotFound, appapi.ErrorCodeNotFound, nil)
		return
	case err != nil:
		s.logger.Error("取文件出错", "err", err)
		s.writeProblem(w, r, http.StatusInternalServerError, appapi.ErrorCodeInternal, nil)
		return
	}
	defer file.Close()
	media := "text/plain; charset=utf-8"
	if attachment.Kind == brain.FilePDF {
		media = "application/pdf"
	}
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": attachment.Name})) // 别人写的文件：只下载，不在接口的域名下打开
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	_, _ = io.Copy(w, file)
}

// filesOf 是这一句带的文件；太多、有重复的时 invalid 写明哪里不对。
func filesOf(sent appapi.MessageSend) (files []string, invalid *fieldIssue) {
	files = deref(sent.Files)
	if len(files) > brain.MaxFiles {
		return nil, &fieldIssue{pointer: []string{"files"}, rule: "too_many_files", values: map[string]string{"limit": strconv.Itoa(brain.MaxFiles)}}
	}
	for i, id := range files {
		if slices.Contains(files[:i], id) {
			return nil, &fieldIssue{pointer: []string{"files", strconv.Itoa(i)}, rule: "repeated_file"}
		}
	}
	return files, nil
}
