package appserver

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/japanese"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/money"
	"github.com/bukahou/haro/internal/pdfpages/pdfsample"
	"github.com/bukahou/haro/internal/spending"
)

// yen 是照给的几个数报价的（日元）。
type yen map[brain.AnswerTier][4]float64

func (y yen) QuoteFile(tier brain.AnswerTier, _, _ int) (spending.FileQuote, bool, error) {
	q, ok := y[tier]
	of := func(value float64) money.Amount { return money.Of(value, "JPY") }
	return spending.FileQuote{First: [2]money.Amount{of(q[0]), of(q[1])}, Later: [2]money.Amount{of(q[2]), of(q[3])}, KeptFor: time.Hour}, ok, nil
}

// 传一份 PDF、一份 Shift_JIS 的 csv：写好页数、大约多少钱、开头一小段；说一句带上它们，模型看得到；历史里写着，本人取得回，别人取不到；删了对话取不到。
func TestFilesOverHTTP(t *testing.T) {
	model := braintest.NewModel(t, braintest.Say("是租房合同，押金两个月。"))
	f := newChatFixtureWith(t, &scriptedModel{model}, nil, func(options *Options) {
		phrases, err := brain.LoadPhrases("")
		if err != nil {
			t.Fatal(err)
		}
		options.Phrases, options.AcceptsFiles, options.FileCosts = phrases, true, yen{brain.TierDaily: {36.6, 71.2, 1.9, 3.6}}
	})
	key := f.adminKey.AccessToken
	upload := func(conversation, name, body string, want int) map[string]any {
		t.Helper()
		status, answer := f.call(t, "POST", "/api/v1/conversations/"+conversation+"/files?name="+name, key, body, "Content-Type", "application/octet-stream", "Accept-Language", "zh")
		if status != want {
			t.Fatalf("%s：%d %v", name, status, answer)
		}
		return answer
	}
	_, created := f.call(t, "POST", "/api/v1/conversations", key, `{}`)
	conversation := created["conversation_id"].(string)
	pdf := string(pdfsample.Pages(12, 100))
	contract := upload(conversation, "%E5%90%88%E5%90%8C.pdf", pdf, 201)
	if contract["name"] != "合同.pdf" || contract["kind"] != "pdf" || contract["pages"] != 12.0 || contract["size_label"] != "12 页" || contract["preview"] != nil ||
		fmt.Sprint(contract["cost_notes"]) != "[map[label:发出去大约 37–71 日元，之后接着说每句大约 2–4 日元；隔 1 小时以上再说，要再付一次开头那么多 tier:daily]]" || contract["history_note"] != nil {
		t.Errorf("%v", contract)
	}
	sjis, _ := japanese.ShiftJIS.NewEncoder().String("氏名,金額\r\n山田 太郎,1200\r\n")
	table := upload(conversation, "..%2F..%2Fetc%2Fmeibo.csv", sjis, 201)
	if table["name"] != "meibo.csv" || table["kind"] != "text" || table["pages"] != nil || table["preview"] != "氏名,金額 山田 太郎,1200" || table["size_label"] != "17 字" {
		t.Errorf("%v", table)
	}
	for name, body := range map[string]string{"最多 100 页": string(pdfsample.Pages(101, 0)), "Word、Excel 先存成": "PK\x03\x04word", "打不开": "%PDF-1.7 坏的", "这份文件是空的": " "} {
		if bad := upload(conversation, "x.pdf", body, 400); !strings.Contains(fmt.Sprint(bad["detail"]), name) || strings.HasPrefix(fmt.Sprint(bad["detail"]), "请求的内容不对") {
			t.Errorf("%s：%v", name, bad)
		}
	}
	upload("没有的对话", "x.pdf", pdf, 404)
	for pages, note := range map[int]any{3: nil, 12: "家里说话的这条对话里，只有这一句看得到它。之后还要问，去别的对话里发"} { // 语音那条只带小的
		at := upload("voice", "a.pdf", string(pdfsample.Pages(pages, 0)), 201)
		if label := fmt.Sprint(at["cost_notes"]); at["history_note"] != note || strings.Contains(label, "之后") != (note == nil) || !strings.Contains(label, "37–71 日元") {
			t.Errorf("语音那条里的 %d 页：%v", pages, at)
		}
	}

	send := fmt.Sprintf(`{"text":"有没有坑","files":[%q,%q]}`, contract["file_id"], table["file_id"])
	if status, events := f.stream(t, conversation, key, send); status != 200 || events[len(events)-1]["type"] != "done" {
		t.Fatalf("%d %v", status, events)
	}
	var seen []string
	for _, message := range model.Requests()[0].Messages {
		for _, document := range message.Documents {
			content, _ := document.Content()
			seen = append(seen, document.Name+"/"+document.Kind+"/"+fmt.Sprint(len(content)))
		}
	}
	if want := []string{fmt.Sprintf("合同.pdf/pdf/%d", len(pdf)), "meibo.csv/text/" + fmt.Sprint(len("氏名,金額\n山田 太郎,1200\n"))}; !slices.Equal(seen, want) {
		t.Errorf("模型看到的：%v，应是 %v", seen, want)
	}
	_, page := f.call(t, "GET", "/api/v1/conversations/"+conversation+"/turns", key, "")
	turn := page["turns"].([]any)[0].(map[string]any)
	if files := turn["files"].([]any); turn["said"] != "有没有坑" || len(files) != 2 || files[0].(map[string]any)["name"] != "合同.pdf" || files[0].(map[string]any)["size_label"] != "12 页" {
		t.Errorf("历史：%v", turn)
	}
	fetch := func(token string) (int, http.Header, string) {
		request, _ := http.NewRequest("GET", f.server.URL+"/api/v1/files/"+contract["file_id"].(string), nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, response.Header, string(body)
	}
	if status, header, body := fetch(key); status != 200 || body != pdf || header.Get("Content-Type") != "application/pdf" || !strings.HasPrefix(header.Get("Content-Disposition"), "attachment") || header.Get("Content-Security-Policy") != "sandbox" {
		t.Errorf("取回：%d %v", status, header)
	}
	if status, _, _ := fetch(f.member(t, "别人")); status != 404 {
		t.Errorf("别人取：%d", status)
	}
	for body, want := range map[string]string{`{"text":"x","files":["没有的"]}`: "/files/0", fmt.Sprintf(`{"text":"x","files":[%[1]q,%[1]q]}`, table["file_id"]): "/files/1", `{"text":"x","files":["a","b","c","d"]}`: "/files",
		fmt.Sprintf(`{"text":"x","attachments":[%q]}`, table["file_id"]): "/attachments/0"} {
		if status, answer := f.call(t, "POST", "/api/v1/conversations/"+conversation+"/messages", key, body); status != 400 || !strings.Contains(fmt.Sprint(answer["errors"]), want) {
			t.Errorf("%s：%d %v", body, status, answer)
		}
	}
	f.call(t, "DELETE", "/api/v1/conversations/"+conversation, key, "")
	if status, _, _ := fetch(key); status != 404 {
		t.Errorf("对话删了：%d", status)
	}
}

// 没开收文件：开关是 false，接口回 501。一点点的文件只写不到一块钱。
func TestFilesOff(t *testing.T) {
	f := newChatFixture(t)
	key := f.adminKey.AccessToken
	if _, config := f.call(t, "GET", "/api/v1/client-config", key, ""); config["features"].(map[string]any)["files"] != false || config["limits"].(map[string]any)["file_max_pages"] != nil {
		t.Errorf("%v", config)
	}
	if status, _ := f.call(t, "POST", "/api/v1/conversations/voice/files?name=a.txt", key, "你好", "Content-Type", "text/plain"); status != 501 {
		t.Errorf("%d", status)
	}
	texts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{texts: texts, opts: Options{Phrases: phrases}}
	quote, _, _ := yen{brain.TierDaily: {0.1, 0.4, 0, 0.1}}.QuoteFile(brain.TierDaily, 0, 0)
	if note := s.costNote(t.Context(), quote, false); note != "发出去大约不到 1 日元" {
		t.Error(note)
	}
	quote, _, _ = yen{brain.TierDaily: {1.6, 2.4, 0.1, 0.4}}.QuoteFile(brain.TierDaily, 0, 0)
	quote.KeptFor = 5 * time.Minute
	if note := s.costNote(t.Context(), quote, false); note != "发出去大约 2 日元，之后接着说每句大约 1 日元以内；隔 5 分钟以上再说，要再付一次开头那么多" {
		t.Error(note)
	}
}

// 传了一直没发出去的，满一天连文件一起删。
func TestUnsentFilesAreCleaned(t *testing.T) {
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t)}, nil, func(options *Options) { options.AcceptsFiles = true })
	_, uploaded := f.call(t, "POST", "/api/v1/conversations/voice/files?name=a.txt", f.adminKey.AccessToken, "你好", "Content-Type", "text/plain")
	if stored, err := f.images.Documents(); err != nil || len(stored) != 1 {
		t.Fatalf("%v %v", stored, err)
	}
	if err := f.chat.CleanUnsent(t.Context(), time.Now().Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if stored, err := f.images.Documents(); err != nil || len(stored) != 0 {
		t.Errorf("还在：%v %v（%v）", stored, err, uploaded)
	}
}

// 不收的文件：日志里只写哪一种不收，没有文件里的字、没有名字（解析器的报错会把文件里的字带回来）。没有名字、名字里只有看不见的字的，给一个默认的。
func TestRefusedFilesAreNotQuotedInTheLog(t *testing.T) {
	const secret = "HIMITSU"
	var written bytes.Buffer
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t)}, nil, func(options *Options) {
		options.AcceptsFiles, options.Logger = true, slog.New(slog.NewTextHandler(&written, nil))
	})
	key := f.member(t, "别人")
	sample := string(pdfsample.Pages(1, 0))
	for i, body := range []string{
		strings.Replace(sample, "xref\n0", "xref\n"+secret, 1),
		strings.Replace(sample, "%PDF-1.7", "%PDF-"+secret, 1),
		string(pdfsample.File("<</Type/Catalog/Pages 2 0 R>>", secret+" kensa kekka")),
	} {
		if status, answer := f.call(t, "POST", "/api/v1/conversations/voice/files?name="+secret+".pdf", key, body, "Content-Type", "application/octet-stream"); status != 400 {
			t.Fatalf("第 %d 份：%d %v", i, status, answer)
		}
	}
	if text := written.String(); strings.Contains(text, secret) || strings.Count(text, "没收下一份文件") != 3 {
		t.Errorf("%s", text)
	}
	for name, want := range map[string]string{"": "file.txt", "%E2%80%8B": "file.txt", "a%2F": "file.txt", "..": "file.txt"} {
		if status, sent := f.call(t, "POST", "/api/v1/conversations/voice/files?name="+name, key, "你好", "Content-Type", "text/plain"); status != 201 || sent["name"] != want {
			t.Errorf("名字 %q：%d %v", name, status, sent)
		}
	}
}
