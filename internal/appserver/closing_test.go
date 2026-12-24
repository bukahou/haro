package appserver

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/dataexport"
)

// storeCloser 直接在账号库里注销。
type storeCloser struct{ *accounts.Closer }

func closerOf(store *accounts.Store) storeCloser {
	return storeCloser{&accounts.Closer{Store: store, Logger: quietLogger}}
}

// 自己注销：名字输错不算；注销以后原来的令牌马上不能用；登录回来只有注销那一页能用，别的都是 403 account_closing，手写挂载的接口也一样；
// 撤销以后照常，写着哪些要重新来。管理员不能注销自己、也恢复不了别人自己注销的。
func TestCloseAccountOverHTTP(t *testing.T) {
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t)}, nil, func(options *Options) {
		options.Closing, options.Admin, options.AcceptsFiles = closerOf(options.Accounts.(*accounts.Store)), options.Accounts.(*accounts.Store), true
	})
	key := f.member(t, "妈妈")
	call := func(method, path, token, body string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/"+path, token, body, "Accept-Language", "zh")
	}
	_, me := call("GET", "me", key, "")
	id, name := me["account_id"].(string), me["display_name"].(string)
	status, page := call("GET", "me/closing", key, "")
	if status != 200 || page["state"] != "open" || page["can_close"] != true || page["confirm_name"] != name || page["due_at"] != nil || !strings.Contains(mustJSON(page), "备份满 30 天清掉") {
		t.Fatalf("还没注销：%d %s", status, mustJSON(page))
	}
	if status, wrong := call("POST", "me/closing", key, `{"display_name":"别的名字"}`); status != 400 || !strings.Contains(mustJSON(wrong["errors"]), "/display_name") {
		t.Errorf("名字不对：%d %s", status, mustJSON(wrong))
	}
	confirm := fmt.Sprintf(`{"display_name":%q}`, " "+name+" ")
	if status, admin := call("POST", "me/closing", f.adminKey.AccessToken, `{"display_name":"主人"}`); status != 409 || !strings.Contains(fmt.Sprint(admin["detail"]), "管理员") {
		t.Errorf("管理员：%d %v", status, admin)
	}
	if status, closed := call("POST", "me/closing", key, confirm); status != 200 || closed["state"] != "closing" || closed["due_at"] == nil || closed["can_undo"] != true || !strings.Contains(fmt.Sprint(closed["title"]), "正在注销") {
		t.Fatalf("注销：%d %s", status, mustJSON(closed))
	}
	if status, _ := call("GET", "me/closing", key, ""); status != 401 {
		t.Errorf("原来的令牌：%d", status)
	}
	back, err := f.store.IssueTokens(t.Context(), id) // 用原来的方式登录回来
	if err != nil {
		t.Fatal(err)
	}
	key = back.AccessToken
	for _, request := range [][2]string{{"GET", "me"}, {"PATCH", "me"}, {"GET", "conversations"}, {"POST", "conversations"}, {"GET", "me/overview"}, {"GET", "files/x"}, {"POST", "conversations/voice/messages"}, {"POST", "conversations/voice/files"}, {"GET", "me/export"}, {"GET", "me/export/file"}} {
		if status, answer := call(request[0], request[1], key, map[bool]string{true: `{}`}[request[0] != "GET"]); status != 403 || answer["code"] != "account_closing" {
			t.Errorf("%v：%d %v", request, status, answer)
		}
	}
	if status, page := call("GET", "me/closing", key, ""); status != 200 || page["state"] != "closing" || !strings.Contains(mustJSON(page), "重新配对") {
		t.Errorf("注销那一页：%d %s", status, mustJSON(page))
	}
	if status, _ := call("POST", "admin/accounts/"+id+"/enable", f.adminKey.AccessToken, ""); status != 409 {
		t.Errorf("管理员恢复不了：%d", status)
	}
	if status, undone := call("DELETE", "me/closing", key, ""); status != 200 || undone["state"] != "open" || undone["title"] != "撤销了，账号接着用" || !strings.Contains(mustJSON(undone), "重新配对") {
		t.Errorf("撤销：%d %s", status, mustJSON(undone))
	}
	if status, _ := call("GET", "me", key, ""); status != 200 {
		t.Errorf("撤销以后：%d", status)
	}
	if status, _ := call("DELETE", "me/closing", key, ""); status != 409 {
		t.Errorf("没在注销的：%d", status)
	}
}

// 导出：做好了下得到一份 zip，里面是这个账号现在看得到的：对话有网页和 JSON，字里的网页代码都转义了、不引用外面的东西；删了的对话、别人的没有；
// 要登录、别人取不到；能接着下。
func TestDataExportOverHTTP(t *testing.T) {
	const nasty = `<script>alert(1)</script><img src=https://evil.example/x onerror=alert(2)>`
	f, told := exportFixture(t, &scriptedModel{braintest.NewModel(t, braintest.Say("看到了 "+nasty), braintest.Say("好。"), braintest.Say("别人的"))}, nil)
	key, other := f.adminKey.AccessToken, f.member(t, "别人")
	call := func(method, path, token, body string, headers ...string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/"+path, token, body, append(headers, "Accept-Language", "zh")...)
	}
	start := func(token string, incognito bool) string {
		_, created := call("POST", "conversations", token, fmt.Sprintf(`{"incognito":%v}`, incognito))
		return created["conversation_id"].(string)
	}
	kept, removed, theirs := start(key, true), start(key, false), start(other, false)
	_, file := call("POST", "conversations/"+kept+"/files?name="+"a%3Cb%3E.txt", key, "文件的内容", "Content-Type", "application/octet-stream")
	for _, said := range []struct{ conversation, token, body string }{{kept, key, fmt.Sprintf(`{"text":%q,"files":[%q]}`, "你看 "+nasty, file["file_id"])}, {removed, key, `{"text":"删掉的那条"}`}, {theirs, other, `{"text":"别人的话"}`}} {
		if status, _ := f.stream(t, said.conversation, said.token, said.body); status != 200 {
			t.Fatalf("说一句：%d", status)
		}
	}
	call("DELETE", "conversations/"+removed, key, "")
	if status, page := call("GET", "me/export", key, ""); status != 200 || page["export"] != nil || page["can_start"] != true || !strings.Contains(mustJSON(page["sections"]), "没有导出的") {
		t.Fatalf("还没做过：%d %s", status, mustJSON(page))
	}
	if status, _ := call("GET", "me/export/file", key, ""); status != 404 {
		t.Errorf("还没有：%d", status)
	}
	if status, started := call("POST", "me/export", key, ""); status != 202 || started["state"] != "running" || started["refresh_after_seconds"] == nil {
		t.Fatalf("开始：%d %s", status, mustJSON(started))
	}
	if done := <-told; done.State != accounts.ExportReady {
		t.Fatalf("%+v", done)
	}
	if _, page := call("GET", "me/export", key, ""); !strings.Contains(mustJSON(page["export"]), "做好了") {
		t.Errorf("做好了：%s", mustJSON(page))
	}
	fetch := func(token, span string) (int, http.Header, []byte) {
		request, _ := http.NewRequestWithContext(context.Background(), "GET", f.server.URL+"/api/v1/me/export/file", nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		if span != "" {
			request.Header.Set("Range", span)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, response.Header, body
	}
	for token, want := range map[string]int{"": 401, other: 404} {
		if status, _, _ := fetch(token, ""); status != want {
			t.Errorf("没登录、别人：%d，应是 %d", status, want)
		}
	}
	status, header, whole := fetch(key, "")
	if status != 200 || header.Get("Content-Type") != "application/zip" || !strings.Contains(header.Get("Content-Disposition"), "haro-"+time.Now().Format("2006")) {
		t.Fatalf("下载：%d %v", status, header)
	}
	if status, _, rest := fetch(key, "bytes=100-"); status != 206 || !bytes.Equal(rest, whole[100:]) {
		t.Errorf("接着下：%d %d", status, len(rest))
	}
	reader, err := zip.NewReader(bytes.NewReader(whole), int64(len(whole)))
	if err != nil {
		t.Fatal(err)
	}
	contents, names := map[string]string{}, []string{}
	for _, entry := range reader.File {
		opened, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(opened)
		if err != nil {
			t.Fatalf("%s：%v", entry.Name, err)
		}
		contents[entry.Name], names = string(data), append(names, entry.Name)
	}
	page, record := contents["conversations/0002-"+kept+".html"], contents["conversations/0002-"+kept+".json"]
	if !strings.Contains(page, "&lt;script&gt;alert(1)") || strings.Contains(page, "<script") || strings.Contains(page, "<img src=https") || !strings.Contains(page, "无痕") {
		t.Errorf("网页里的字都要转义：%s", page)
	}
	if !strings.Contains(record, "alert(1)") || !strings.Contains(record, `"incognito": true`) && !strings.Contains(record, `"incognito":true`) {
		t.Errorf("JSON：%s", record)
	}
	if path := "files/" + file["file_id"].(string) + "-a_b_.txt"; contents[path] != "文件的内容" || !strings.Contains(page, `href="../`+path+`"`) {
		t.Errorf("文件：%v", names)
	}
	for _, name := range []string{"index.html", "settings.json"} {
		if contents[name] == "" {
			t.Errorf("没有 %s：%v", name, names)
		}
	}
	all := strings.Join(mapValues(contents), "\n")
	for _, absent := range []string{"删掉的那条", "别人的话", removed, theirs, f.adminKey.RefreshToken} {
		if strings.Contains(all, absent) {
			t.Errorf("不该有「%s」", absent)
		}
	}
	for name, text := range contents {
		if strings.HasSuffix(name, ".html") && (strings.Contains(text, `src="http`) || strings.Contains(text, `href="http`) || !strings.Contains(text, "default-src 'none'")) {
			t.Errorf("%s 引用了外面的东西", name)
		}
	}
	if status, _ := call("DELETE", "me/export", key, ""); status != 204 {
		t.Errorf("不要了：%d", status)
	}
	if status, _, _ := fetch(key, ""); status != 404 {
		t.Errorf("不要了以后：%d", status)
	}
}

// exportFixture 是能导出的一套；wrap 换掉对话那一边（nil = 照原样）。
func exportFixture(t *testing.T, model brain.ChatModel, wrap func(Chat) Chat, adjust ...func(*Options)) (fixture, chan accounts.DataExport) {
	t.Helper()
	told := make(chan accounts.DataExport, 1)
	f := newChatFixtureWith(t, model, nil, func(options *Options) {
		service := dataexport.Open(t.Context(), dataexport.Options{Dir: filepath.Join(t.TempDir(), "exports"), Records: options.Accounts.(*accounts.Store), Logger: quietLogger,
			Tell: func(export accounts.DataExport) { told <- export }})
		t.Cleanup(func() { _ = service.Close() })
		options.Exports, options.AcceptsFiles = service, true
		if wrap != nil {
			options.Chat = wrap(options.Chat)
		}
		for _, change := range adjust {
			change(options)
		}
	})
	return f, told
}

// exported 做一份管理员的，解开。
func (f fixture) exported(t *testing.T, told chan accounts.DataExport) map[string]string {
	t.Helper()
	if status, started := f.call(t, "POST", "/api/v1/me/export", f.adminKey.AccessToken, "", "Accept-Language", "zh"); status != 202 {
		t.Fatalf("开始：%d %v", status, started)
	}
	if done := <-told; done.State != accounts.ExportReady {
		t.Fatalf("没做成：%+v", done)
	}
	request, _ := http.NewRequestWithContext(t.Context(), "GET", f.server.URL+"/api/v1/me/export/file", nil)
	request.Header.Set("Authorization", "Bearer "+f.adminKey.AccessToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	whole, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(whole), int64(len(whole)))
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string]string{}
	for _, entry := range reader.File {
		opened, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(opened)
		if err != nil {
			t.Fatalf("%s：%v", entry.Name, err)
		}
		contents[entry.Name] = string(data)
	}
	return contents
}

// vanishingChat 在第 when 次读 thread 之前，主人把它删了。
type vanishingChat struct {
	Chat
	thread *string
	when   int
	reads  *int
}

func (v vanishingChat) read(ctx context.Context, person, thread string) {
	if thread != *v.thread {
		return
	}
	if *v.reads++; *v.reads == v.when {
		_ = v.Delete(ctx, person, thread)
	}
}

func (v vanishingChat) Thread(ctx context.Context, person, thread string) (conversationstore.Thread, error) {
	v.read(ctx, person, thread)
	return v.Chat.Thread(ctx, person, thread)
}

func (v vanishingChat) TurnsAfter(ctx context.Context, person, thread string, after int64, limit int) ([]conversationstore.RecordedTurn, error) {
	v.read(ctx, person, thread)
	return v.Chat.TurnsAfter(ctx, person, thread, after, limit)
}

// 做导出的时候主人删掉了一条对话（还没写到、写到一半）：别的照样做成；目录里没有它，写了一半的 JSON 也解得开。
func TestExportSurvivesDeletedConversation(t *testing.T) {
	for when, name := range map[int]string{1: "还没写到", 2: "正要写 JSON", 3: "写完 JSON、正要写网页"} {
		t.Run(name, func(t *testing.T) {
			var victim string
			reads := 0
			f, told := exportFixture(t, &scriptedModel{braintest.NewModel(t, braintest.Say("好。"), braintest.Say("好。"))}, func(chat Chat) Chat {
				return vanishingChat{Chat: chat, thread: &victim, when: when, reads: &reads}
			})
			threads := []string{}
			for _, said := range []string{"留着的", "要删的"} {
				_, created := f.call(t, "POST", "/api/v1/conversations", f.adminKey.AccessToken, `{}`)
				threads = append(threads, created["conversation_id"].(string))
				if status, _ := f.stream(t, threads[len(threads)-1], f.adminKey.AccessToken, fmt.Sprintf(`{"text":%q}`, said)); status != 200 {
					t.Fatal(status)
				}
			}
			victim = threads[1]
			contents := f.exported(t, told)
			if reads < when {
				t.Fatalf("没有读到第 %d 次：%d", when, reads)
			}
			if index := contents["index.html"]; strings.Contains(index, victim) || !strings.Contains(index, threads[0]) {
				t.Errorf("目录：%s", index)
			}
			for name, text := range contents {
				if strings.HasSuffix(name, ".json") && !json.Valid([]byte(text)) {
					t.Errorf("%s 解不开：%s", name, text)
				}
				if when == 1 && strings.Contains(name, victim) {
					t.Errorf("还没写到就删了的，不写：%s", name)
				}
				if strings.Contains(name, victim) && strings.HasSuffix(name, ".html") && !strings.Contains(text, "</html>") {
					t.Errorf("网页要写完整：%s", text)
				}
			}
		})
	}
}

// 发过的文件在网页里点得开：名字里有 #、?、% 的；名字不像文字文件、PDF 的后面加上该有的扩展名，点开不会当网页跑。
func TestExportedFileLinks(t *testing.T) {
	f, told := exportFixture(t, &scriptedModel{braintest.NewModel(t, braintest.Say("好。"), braintest.Say("好。"))}, nil)
	_, created := f.call(t, "POST", "/api/v1/conversations", f.adminKey.AccessToken, `{}`)
	thread, ids := created["conversation_id"].(string), []string{}
	names := map[string]string{"报价#1 50%20.txt": "报价#1 50%20.txt", "说明.html": "说明.html.txt", "表.CSV": "表.CSV", "没有扩展名": "没有扩展名.txt"}
	for name := range names {
		status, file := f.call(t, "POST", "/api/v1/conversations/"+thread+"/files?name="+url.QueryEscape(name), f.adminKey.AccessToken, "<script>alert(1)</script>"+name, "Content-Type", "application/octet-stream")
		if status != 201 {
			t.Fatalf("%s：%d %v", name, status, file)
		}
		ids = append(ids, file["file_id"].(string))
	}
	for _, few := range [][]string{ids[:2], ids[2:]} {
		if status, _ := f.stream(t, thread, f.adminKey.AccessToken, fmt.Sprintf(`{"files":[%q,%q]}`, few[0], few[1])); status != 200 {
			t.Fatal(status)
		}
	}
	contents := f.exported(t, told)
	var page string
	for name, text := range contents {
		if strings.HasPrefix(name, "conversations/") && strings.HasSuffix(name, ".html") && strings.Contains(name, thread) {
			page = text
		}
	}
	links := regexp.MustCompile(`href="(\.\./files/[^"]+)"`).FindAllStringSubmatch(page, -1)
	if len(links) != len(names) {
		t.Fatalf("%d 个链接：%s", len(links), page)
	}
	found := map[string]bool{}
	for _, link := range links {
		address, err := url.Parse(html.UnescapeString(link[1]))
		if err != nil || address.Fragment != "" || address.RawQuery != "" {
			t.Fatalf("%s：%v", link[1], err)
		}
		path := strings.TrimPrefix(address.Path, "../")
		text, ok := contents[path]
		_, name, _ := strings.Cut(path, "-")
		if found[name] = true; !ok || !strings.Contains(text, "alert(1)") {
			t.Errorf("%s 点不开：%v", link[1], slices.Sorted(maps.Keys(contents)))
		}
	}
	for name, want := range names {
		if !found[want] {
			t.Errorf("%s 应写成 %s：%v", name, want, found)
		}
	}
}

func mapValues(contents map[string]string) (values []string) {
	for _, value := range contents {
		values = append(values, value)
	}
	return values
}

// 契约里写的和真的一样：正在注销时，要登录的接口除了标着 x-allowed-while-closing 的都回 403 account_closing，契约里也都列了 403；标着的、不用登录的都不回。
func TestClosingRefusalsMatchTheContract(t *testing.T) {
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t)}, nil, func(options *Options) {
		options.Closing, options.AcceptsFiles = closerOf(options.Accounts.(*accounts.Store)), true
	})
	key := f.member(t, "妈妈")
	_, me := f.call(t, "GET", "/api/v1/me", key, "")
	id := me["account_id"].(string)
	if _, err := f.store.CloseAccount(t.Context(), id, nil); err != nil {
		t.Fatal(err)
	}
	back, err := f.store.IssueTokens(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := appapi.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	parameter, checked := regexp.MustCompile(`\{[^}]+\}`), 0
	for path, item := range spec.Paths.Map() {
		for method, operation := range item.Operations() {
			allowed, _ := operation.Extensions["x-allowed-while-closing"].(bool)
			public := operation.Security != nil && len(*operation.Security) == 0
			if allowed || public {
				continue
			}
			checked++
			if operation.Responses.Value("403") == nil {
				t.Errorf("%s 没写会回 403", operation.OperationID)
			}
			status, answer := f.call(t, method, parameter.ReplaceAllString(path, "1"), back.AccessToken, "", "CF-Connecting-IP", fmt.Sprintf("203.0.113.%d", checked)) // 每个接口换一个来源：不碰限流
			if status != http.StatusForbidden || answer["code"] != "account_closing" {
				t.Errorf("%s（%s %s）：%d %v", operation.OperationID, method, path, status, answer["code"])
			}
		}
	}
	if checked < 150 {
		t.Errorf("只查了 %d 个接口", checked)
	}
}
