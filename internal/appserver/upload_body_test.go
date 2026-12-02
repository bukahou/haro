package appserver

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"
)

// brokenBody 先给出 data，然后报错（上传读到一半连接断了）。
type brokenBody struct{ data *bytes.Reader }

func (b brokenBody) Read(p []byte) (int, error) {
	if b.data.Len() == 0 {
		return 0, errors.New("connection reset by peer")
	}
	return b.data.Read(p)
}

// 上传读到一半断了：日志里记下读了多少字节、请求体本来多大（G5 失败留痕）；一张图的和几张图（multipart）的都记。
func TestBrokenUploadIsLogged(t *testing.T) {
	var logs bytes.Buffer
	loadedTexts, _ := loadTexts()
	server := &Server{texts: loadedTexts, logger: slog.New(slog.NewTextHandler(&logs, nil))}

	request := httptest.NewRequest("POST", "/api/v1/receipts", io.NopCloser(brokenBody{bytes.NewReader([]byte("12345"))}))
	request.Header.Set("Content-Type", "image/jpeg")
	request.ContentLength = 4096
	if _, ok := server.readImage(httptest.NewRecorder(), request); ok {
		t.Fatal("读到一半断了却当成读完")
	}
	if line := logs.String(); !strings.Contains(line, "read_bytes=5") || !strings.Contains(line, "content_length=4096") {
		t.Fatalf("一张图：日志 %q", line)
	}

	logs.Reset()
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, _ := writer.CreateFormFile(receiptImagesPart, "a.jpg")
	_, _ = part.Write(bytes.Repeat([]byte{0xff}, 100))
	cut := form.Len() // 没写完：结尾的分隔线没到
	request = httptest.NewRequest("POST", "/api/v1/receipts", io.NopCloser(brokenBody{bytes.NewReader(form.Bytes()[:cut])}))
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	if _, ok := server.readImages(recorder, request); ok || recorder.Code != 400 {
		t.Fatalf("几张图：读到一半断了 %d", recorder.Code)
	}
	if line := logs.String(); !strings.Contains(line, "读请求体中途出错") || !strings.Contains(line, "connection reset") {
		t.Fatalf("几张图：日志 %q", line)
	}
}
