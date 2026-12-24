package notifyserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/notifyapi"
	"github.com/bukahou/haro/internal/servicealerts"
)

type callers struct {
	broken bool
	asked  int
}

func (c *callers) AuthenticateCaller(_ context.Context, token string) (Caller, error) {
	c.asked++
	if c.broken {
		return Caller{}, errors.New("库锁着")
	}
	if token != "good" {
		return Caller{}, ErrNotAllowed
	}
	return Caller{Name: "监控", Language: "ja"}, nil
}

type desk struct {
	got []servicealerts.Notice
	err error
}

func (d *desk) Receive(_ context.Context, notice servicealerts.Notice) (servicealerts.Alert, servicealerts.Result, error) {
	if d.err != nil {
		return servicealerts.Alert{}, "", d.err
	}
	d.got = append(d.got, notice)
	return servicealerts.Alert{ID: int64(len(d.got))}, servicealerts.ResultRecorded, nil
}

type entrance struct {
	t       *testing.T
	handler http.Handler
	callers *callers
	desk    *desk
}

func open(t *testing.T) *entrance {
	t.Helper()
	e := &entrance{t: t, callers: &callers{}, desk: &desk{}}
	var err error
	if e.handler, err = NewHandler(t.Context(), Options{Callers: e.callers, Desk: e.desk, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}); err != nil {
		t.Fatal(err)
	}
	return e
}

const good = `{"event_id":"a","status":"problem","severity":"critical","title":"坏了","body":"细节","url":"https://example.com/1","occurred_at":"2026-12-24T12:00:00+09:00"}`

func (e *entrance) post(body string, change func(*http.Request)) (int, map[string]any, http.Header) {
	e.t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/cluster/v1/notices", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer good")
	if change != nil {
		change(request)
	}
	recorder := httptest.NewRecorder()
	e.handler.ServeHTTP(recorder, request)
	var reply map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &reply); err != nil {
		e.t.Fatalf("回的不是 JSON：%d %q", recorder.Code, recorder.Body.String())
	}
	return recorder.Code, reply, recorder.Header()
}

// 收下了：来源、语言照令牌的，别的照交来的。
func TestAccepts(t *testing.T) {
	e := open(t)
	status, reply, _ := e.post(good, nil)
	if status != http.StatusOK || reply["accepted"] != true || reply["result"] != "recorded" || reply["alert_id"] != float64(1) {
		t.Fatalf("%d %v", status, reply)
	}
	want := servicealerts.Notice{Source: "监控", Language: "ja", EventID: "a", Severity: servicealerts.SeverityCritical, Title: "坏了", Body: "细节", URL: "https://example.com/1", At: e.desk.got[0].At}
	if e.desk.got[0] != want || !want.At.Equal(time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)) {
		t.Errorf("%+v", e.desk.got[0])
	}
	if status, _, _ := e.post(`{"event_id":"a","status":"recovered","severity":"info","title":"坏了","occurred_at":"2026-12-24T04:00:00Z"}`, nil); status != http.StatusOK || !e.desk.got[1].Recovered {
		t.Errorf("恢复：%d %+v", status, e.desk.got)
	}
}

// 没收下的每一种：状态码、错误码、要不要重试、哪一项不对；都没有交到里面去。
func TestRefusals(t *testing.T) {
	header := func(key, value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(key, value) }
	}
	with := func(old, new string) string { return strings.Replace(good, old, new, 1) }
	for name, c := range map[string]struct {
		body    string
		change  func(*http.Request)
		status  int
		code    string
		retry   bool
		pointer string
	}{
		"没带令牌":         {good, header("Authorization", ""), 401, notifyapi.CodeUnauthorized, false, ""},
		"令牌不对":         {good, header("Authorization", "Bearer bad"), 401, notifyapi.CodeUnauthorized, false, ""},
		"不是 Bearer":    {good, header("Authorization", "Basic good"), 401, notifyapi.CodeUnauthorized, false, ""},
		"经公网进来的":       {good, header("CF-Connecting-IP", "203.0.113.7"), 404, notifyapi.CodeNotFound, false, ""},
		"经公网进来的（另一个头）": {good, header("CF-Ray", "abc-NRT"), 404, notifyapi.CodeNotFound, false, ""},
		"别的路":          {good, func(r *http.Request) { r.URL.Path = "/api/v1/me" }, 404, notifyapi.CodeNotFound, false, ""},
		"GET":          {good, func(r *http.Request) { r.Method = http.MethodGet }, 404, notifyapi.CodeNotFound, false, ""},
		"不是 JSON":      {"坏了", nil, 400, notifyapi.CodeValidationFailed, false, ""},
		"空的":           {"", nil, 400, notifyapi.CodeValidationFailed, false, ""},
		"不是 JSON 类型":   {good, header("Content-Type", "text/plain"), 400, notifyapi.CodeValidationFailed, false, ""},
		"太大":           {with("细节", strings.Repeat("长", 30_000)), nil, 413, notifyapi.CodeTooLarge, false, ""},
		"正文太长":         {with("细节", strings.Repeat("长", 4001)), nil, 400, notifyapi.CodeValidationFailed, false, "/body"},
		"标题太长":         {with("坏了", strings.Repeat("长", 201)), nil, 400, notifyapi.CodeValidationFailed, false, "/title"},
		"标题是空的":        {with("坏了", ""), nil, 400, notifyapi.CodeValidationFailed, false, "/title"},
		"轻重写错":         {with("critical", "high"), nil, 400, notifyapi.CodeValidationFailed, false, "/severity"},
		"种类写错":         {with("problem", "firing"), nil, 400, notifyapi.CodeValidationFailed, false, "/status"},
		"少一项":          {with(`"event_id":"a",`, ""), nil, 400, notifyapi.CodeValidationFailed, false, "/event_id"},
		"多一项":          {with(`"body"`, `"boby":"x","body"`), nil, 400, notifyapi.CodeValidationFailed, false, ""},
		"时间没写时区":       {with("+09:00", ""), nil, 400, notifyapi.CodeValidationFailed, false, "/occurred_at"},
	} {
		e := open(t)
		status, reply, headers := e.post(c.body, c.change)
		if status != c.status || reply["code"] != c.code || reply["retryable"] != c.retry || reply["status"] != float64(c.status) || headers.Get("Content-Type") != "application/problem+json" {
			t.Errorf("%s：%d %v", name, status, reply)
		}
		if c.pointer != "" {
			errs, _ := reply["errors"].([]any)
			if !slices.ContainsFunc(errs, func(one any) bool { return one.(map[string]any)["pointer"] == c.pointer }) {
				t.Errorf("%s：没指到 %s：%v", name, c.pointer, reply)
			}
		}
		if len(e.desk.got) != 0 {
			t.Errorf("%s：交进去了", name)
		}
	}
	for name, c := range map[string]struct {
		err    error
		broken bool
		status int
		code   string
		retry  bool
	}{
		"标题没有字": {servicealerts.ErrNoVisibleTitle, false, 400, notifyapi.CodeValidationFailed, false},
		"网址不收":  {servicealerts.ErrAddress, false, 400, notifyapi.CodeValidationFailed, false},
		"没有管理员": {servicealerts.ErrNoOwner, false, 503, notifyapi.CodeUnavailable, true},
		"库出错":   {errors.New("盘满了"), false, 500, notifyapi.CodeInternal, true},
		"令牌验不了": {nil, true, 500, notifyapi.CodeInternal, true},
	} {
		e := open(t)
		e.desk.err, e.callers.broken = c.err, c.broken
		status, reply, headers := e.post(good, nil)
		if status != c.status || reply["code"] != c.code || reply["retryable"] != c.retry || (status == 503) != (headers.Get("Retry-After") != "") {
			t.Errorf("%s：%d %v", name, status, reply)
		}
		if detail, _ := reply["detail"].(string); strings.Contains(detail, "盘满") || strings.Contains(detail, "锁着") {
			t.Errorf("%s：里面的原因漏出去了：%q", name, detail)
		}
	}
}

// 限量：一个令牌太快是 429、写明过几秒；一个地址乱试令牌，到了量以后连令牌都不验。
func TestLimits(t *testing.T) {
	e := open(t)
	for i := range sourcePerMinute / 2 {
		if status, reply, _ := e.post(good, nil); status != http.StatusOK {
			t.Fatalf("第 %d 次：%v", i, reply)
		}
	}
	status, reply, headers := e.post(good, nil)
	if status != http.StatusTooManyRequests || reply["code"] != notifyapi.CodeRateLimited || reply["retryable"] != true || headers.Get("Retry-After") == "" {
		t.Errorf("%d %v %v", status, reply, headers)
	}
	e = open(t)
	limited := 0
	for range addressPerMinute {
		if status, _, _ := e.post(good, func(r *http.Request) { r.Header.Set("Authorization", "Bearer guess") }); status == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 || e.callers.asked+limited != addressPerMinute {
		t.Errorf("验了 %d 次令牌，挡下 %d 次", e.callers.asked, limited)
	}
	if status, _, _ := e.post(good, func(r *http.Request) { r.RemoteAddr = "203.0.113.9:1" }); status != http.StatusOK {
		t.Errorf("别的地址不受影响：%d", status)
	}
}

// 请求体一直不来的，到期限就断，占不住连接。
func TestStalledBodies(t *testing.T) {
	handler, err := NewHandler(t.Context(), Options{Callers: &callers{}, Desk: &desk{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), ReadWithin: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	real := httptest.NewServer(handler)
	defer real.Close()
	for token, want := range map[string]int{"": http.StatusUnauthorized, "good": http.StatusServiceUnavailable} {
		body, writer := io.Pipe()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, real.URL+"/cluster/v1/notices", body)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		started := time.Now()
		response, err := http.DefaultClient.Do(request)
		if err == nil {
			if response.StatusCode != want {
				t.Errorf("%q：%d", token, response.StatusCode)
			}
			_ = response.Body.Close()
		}
		if waited := time.Since(started); waited > 2*time.Second {
			t.Errorf("%q：占着连接 %v", token, waited)
		}
		_ = writer.Close()
	}
}

// 契约里开放的清单和代码里发的一样；轻重和 servicealerts 认的一样。
func TestListsMatchTheContract(t *testing.T) {
	spec, err := notifyapi.GetSwagger()
	if err != nil {
		t.Fatal(err)
	}
	listed := func(schema, property string) []string {
		var values []string
		for _, value := range spec.Components.Schemas[schema].Value.Properties[property].Value.Extensions["x-extensible-enum"].([]any) {
			values = append(values, value.(string))
		}
		return values
	}
	if got := listed("Problem", "code"); !slices.Equal(got, notifyapi.Codes) {
		t.Errorf("错误码：%v", got)
	}
	for _, code := range notifyapi.Codes {
		if kinds[code].status == 0 {
			t.Errorf("%s 没有状态码", code)
		}
	}
	var results []string
	for _, result := range servicealerts.Results {
		results = append(results, string(result))
	}
	if got := listed("Receipt", "result"); !slices.Equal(got, results) {
		t.Errorf("收下以后：%v", got)
	}
	for _, severity := range servicealerts.Severities {
		if !notifyapi.NoticeSeverity(severity).Valid() {
			t.Errorf("契约里没有 %s", severity)
		}
	}
}
