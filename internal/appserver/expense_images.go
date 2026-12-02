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

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/expenses"
)

// 一笔的几张图：交一笔时 multipart 带几张；没入账的小票加 / 删 / 调顺序（服务端按新的几张重新读），
// 入账了的账目加 / 删 / 调顺序（不重新读）。加一张、取一张是二进制的，手写挂载；删、调顺序走生成的代码。

// receiptImagesPart 是交一笔的 multipart 里每张图那一部分的名字（契约 uploadReceipt）。
const receiptImagesPart = "images"

// nonNil 让空的列表照样写成 []（契约里是必有的数组，不是 null）。
func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// readImages 读交一笔的图：multipart 时每个 images 部分一张（按顺序，每张不超过 attachmentMaxBytes，最多 expenses.MaxImages 张，
// 别的部分不认）；不是 multipart 时请求体就是一张图片。读不了时已经回了 400。
func (s *Server) readImages(w http.ResponseWriter, r *http.Request) ([][]byte, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "multipart/form-data" {
		data, ok := s.readImage(w, r)
		if !ok {
			return nil, false
		}
		return [][]byte{data}, true
	}
	body, started := meterBody(r), time.Now()
	parts, err := r.MultipartReader()
	if err != nil {
		s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "multipart"})
		return nil, false
	}
	var images [][]byte
	for {
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.badImages(w, r, body, started, err)
			return nil, false
		}
		if part.FormName() != receiptImagesPart {
			continue
		}
		if len(images) == expenses.MaxImages {
			s.writeInvalid(w, r, fieldIssue{pointer: []string{receiptImagesPart}, rule: "maxItems",
				values: map[string]string{"limit": strconv.Itoa(expenses.MaxImages)}})
			return nil, false
		}
		data, err := io.ReadAll(io.LimitReader(part, attachmentMaxBytes+1))
		if err != nil {
			s.badImages(w, r, body, started, err)
			return nil, false
		}
		if len(data) > attachmentMaxBytes {
			s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": "size"})
			return nil, false
		}
		images = append(images, data)
	}
	if len(images) == 0 {
		s.writeInvalid(w, r, fieldIssue{pointer: []string{receiptImagesPart}, rule: "required"})
		return nil, false
	}
	return images, true
}

// badImages 是读 multipart 出错：整个请求体太大时说 size，别的说 multipart（格式不对、或者读到一半断了，后者记日志）。
func (s *Server) badImages(w http.ResponseWriter, r *http.Request, body *meteredBody, started time.Time, err error) {
	var tooLarge *http.MaxBytesError
	detail := "multipart"
	if errors.As(err, &tooLarge) {
		detail = "size"
	} else {
		s.logBrokenBody(r, body, started, err)
	}
	s.writeProblem(w, r, http.StatusBadRequest, appapi.ErrorCodeValidationFailed, map[string]string{"detail": detail})
}

// writeInvalid 写出指出哪一项不对的 400（手写挂载的接口用）。
func (s *Server) writeInvalid(w http.ResponseWriter, r *http.Request, issues ...fieldIssue) {
	writeProblemJSON(w, s.invalidProblem(s.texts.pick(r.Header.Get("Accept-Language")), issues))
}

// addReceiptImage 是给还没入账的一笔加一张图（请求体就是图片），回 202 和重新在读的小票。
func (s *Server) addReceiptImage(w http.ResponseWriter, r *http.Request) {
	s.addImage(w, r, http.StatusAccepted, func(ctx context.Context, person string, data []byte) (any, error) {
		receipt, err := s.opts.Expenses.AddReceiptImage(ctx, person, r.PathValue("receiptId"), data)
		if err != nil {
			return nil, err
		}
		return s.receiptReply(ctx, receipt), nil
	})
}

// addExpenseImage 是给一笔账加一张图（请求体就是图片），回 200 和这笔账。
func (s *Server) addExpenseImage(w http.ResponseWriter, r *http.Request) {
	s.addImage(w, r, http.StatusOK, func(ctx context.Context, person string, data []byte) (any, error) {
		expense, err := s.opts.Expenses.AddExpenseImage(ctx, person, r.PathValue("expenseId"), data)
		if err != nil {
			return nil, err
		}
		return s.expenseReply(ctx, person, expense)
	})
}

func (s *Server) addImage(w http.ResponseWriter, r *http.Request, status int, add func(ctx context.Context, person string, data []byte) (any, error)) {
	account, ok := s.bearerAccount(w, r)
	if !ok {
		return
	}
	if s.opts.Expenses == nil {
		s.writeProblem(w, r, http.StatusNotImplemented, appapi.ErrorCodeNotImplemented, nil)
		return
	}
	data, ok := s.readImage(w, r)
	if !ok {
		return
	}
	reply, err := add(r.Context(), account.OwnerPerson, data)
	if err != nil {
		problem := s.expensesProblem(r.Context(), "加一张图", err)
		_ = problem.write(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(reply)
}

// getReceiptImageByID 是这一笔的一张原图。
func (s *Server) getReceiptImageByID(w http.ResponseWriter, r *http.Request) {
	s.serveExpenseImage(w, r, func(ctx context.Context, person string) ([]byte, error) {
		return s.opts.Expenses.ReceiptImage(ctx, person, r.PathValue("receiptId"), r.PathValue("imageId"))
	})
}

// getExpenseImageByID 是一笔账的一张原图。
func (s *Server) getExpenseImageByID(w http.ResponseWriter, r *http.Request) {
	s.serveExpenseImage(w, r, func(ctx context.Context, person string) ([]byte, error) {
		return s.opts.Expenses.ExpenseImage(ctx, person, r.PathValue("expenseId"), r.PathValue("imageId"))
	})
}

// RemoveReceiptImage 实现 appapi.StrictServerInterface。
func (s *Server) RemoveReceiptImage(ctx context.Context, request appapi.RemoveReceiptImageRequestObject) (appapi.RemoveReceiptImageResponseObject, error) {
	person, denied := s.expensesFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	receipt, err := s.opts.Expenses.RemoveReceiptImage(ctx, person, request.ReceiptId, request.ImageId)
	if err != nil {
		return s.expensesProblem(ctx, "去掉小票的一张图", err), nil
	}
	return appapi.RemoveReceiptImage202JSONResponse(s.receiptReply(ctx, receipt)), nil
}

// ReorderReceiptImages 实现 appapi.StrictServerInterface。
func (s *Server) ReorderReceiptImages(ctx context.Context, request appapi.ReorderReceiptImagesRequestObject) (appapi.ReorderReceiptImagesResponseObject, error) {
	person, denied := s.expensesFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	receipt, err := s.opts.Expenses.ReorderReceiptImages(ctx, person, request.ReceiptId, slices.Clone(request.Body.ImageIds))
	if err != nil {
		return s.expensesProblem(ctx, "给小票的图调顺序", err), nil
	}
	return appapi.ReorderReceiptImages202JSONResponse(s.receiptReply(ctx, receipt)), nil
}

// RemoveExpenseImage 实现 appapi.StrictServerInterface。
func (s *Server) RemoveExpenseImage(ctx context.Context, request appapi.RemoveExpenseImageRequestObject) (appapi.RemoveExpenseImageResponseObject, error) {
	person, denied := s.expensesFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	expense, err := s.opts.Expenses.RemoveExpenseImage(ctx, person, request.ExpenseId, request.ImageId)
	if err != nil {
		return s.expensesProblem(ctx, "去掉账目的一张图", err), nil
	}
	reply, err := s.expenseReply(ctx, person, expense)
	if err != nil {
		return s.expensesProblem(ctx, "读分类", err), nil
	}
	return appapi.RemoveExpenseImage200JSONResponse(reply), nil
}

// ReorderExpenseImages 实现 appapi.StrictServerInterface。
func (s *Server) ReorderExpenseImages(ctx context.Context, request appapi.ReorderExpenseImagesRequestObject) (appapi.ReorderExpenseImagesResponseObject, error) {
	person, denied := s.expensesFor(ctx)
	if denied != nil {
		return *denied, nil
	}
	expense, err := s.opts.Expenses.ReorderExpenseImages(ctx, person, request.ExpenseId, slices.Clone(request.Body.ImageIds))
	if err != nil {
		return s.expensesProblem(ctx, "给账目的图调顺序", err), nil
	}
	reply, err := s.expenseReply(ctx, person, expense)
	if err != nil {
		return s.expensesProblem(ctx, "读分类", err), nil
	}
	return appapi.ReorderExpenseImages200JSONResponse(reply), nil
}
