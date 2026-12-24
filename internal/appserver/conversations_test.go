package appserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/chat"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/speech"
)

// echoModel 回一句固定的话（带一个情绪标记：那是给语音用的，流给 App 的和记录里都不该有）。
type echoModel struct{}

func (echoModel) StreamReply(context.Context, brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	return func(yield func(brain.ReplyDelta, error) bool) {
		for _, token := range []string{"[温柔]好的，", "**记下了**。"} {
			if !yield(brain.ReplyDelta{Text: token}, nil) {
				return
			}
		}
		yield(brain.ReplyDelta{Usage: &brain.ReplyUsage{PromptTokens: 10, OutputTokens: 2}, Stop: brain.StopCompleted}, nil)
	}
}

// titleModel 起一个固定的标题（比上限长：要截掉）。
type titleModel struct{}

func (titleModel) StreamReply(context.Context, brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	return func(yield func(brain.ReplyDelta, error) bool) {
		yield(brain.ReplyDelta{Text: "记事情的对话标题写得太长了要截掉一部分才行", Stop: brain.StopCompleted}, nil)
	}
}

func newChatFixture(t *testing.T) fixture {
	t.Helper()
	return newChatFixtureWith(t, echoModel{}, nil)
}

// newChatFixtureWith 是打字对话的夹具：前台用 model、工具用 tools（nil = 没有工具）。
func newChatFixtureWith(t *testing.T, model brain.ChatModel, tools brain.Toolbox, adjust ...func(*Options)) fixture {
	t.Helper()
	return newChatFixtureTiered(t, model, tools, nil, nil, adjust...)
}

// outreachSettingsOf 是 store 里各账号怎么找他的设置，默认的安静时段 23:00–07:00。
func outreachSettingsOf(t *testing.T, store *accounts.Store) *outreach.Settings {
	t.Helper()
	settings, err := outreach.OpenSettings(t.Context(), store, func(person string) (string, bool) { return "", false },
		quiethours.Hours{Start: 23 * time.Hour, End: 7 * time.Hour, Location: time.Local}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return settings
}

// newChatFixtureTiered 同上，再加上难题那一档：parts 改会话的部件、tiers 判断给不给选（都可以是 nil）。
func newChatFixtureTiered(t *testing.T, model brain.ChatModel, tools brain.Toolbox, parts func(*brain.Components), tiers chat.Tiers,
	adjust ...func(*Options)) fixture {
	t.Helper()
	ctx := t.Context()
	store, err := accounts.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	admin, err := store.EnsureAdmin(ctx, accounts.Admin{Subject: "sub-owner", DisplayName: "主人", Person: "主人", GuestPerson: brain.SharedPerson})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := store.IssueTokens(ctx, admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	conversationsDB := filepath.Join(t.TempDir(), "conversations.db")
	conversations, err := conversationstore.OpenSQLite(ctx, conversationsDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conversations.Close() })
	options := brain.Options{MaxHistoryTurn: 6}
	book := brain.NewConversationBook(conversations, options, quietLogger)
	if err := book.KeepConfirmationsIn(conversations); err != nil {
		t.Fatal(err)
	}
	attached := t.TempDir()
	images, err := attachments.OpenFiles(attached)
	if err != nil {
		t.Fatal(err)
	}
	book.ShowPicturesFrom(images)
	documents, err := attachments.OpenDocuments(attached)
	if err != nil {
		t.Fatal(err)
	}
	book.ShowFilesFrom(documents)
	service := chat.NewService(ctx, chat.Options{Store: conversations, Retention: retention.NewWindow(30*24*time.Hour, 0, time.Now), Images: images, Documents: documents, Logger: quietLogger,
		Titler:  chat.AgentTitler{Agent: brain.Agent{Name: "起标题", Model: titleModel{}}},
		Actions: book, Tiers: tiers,
		Sessions: func(speaker chat.Speaker, thread conversationstore.Thread, activity brain.ActivityObserver) chat.TextSession {
			components := brain.Components{Front: brain.Agent{Name: "前台", Model: model, MaxSteps: 8, RepeatLimit: 3, RepeatWindow: 4},
				Conversations: book, Thread: thread.ID, TextOnly: true, Activity: activity,
				NewSegmenter: func() brain.TextSegmenter { return speech.NewSentenceSegmenter(4, 40) }}
			if tools != nil {
				components.Tools = tools
			}
			if parts != nil {
				parts(&components)
			}
			return brain.NewSession(components, options, quietLogger)
		}})
	serverOptions := Options{Accounts: store, Admin: store, Spending: fakeSpending{}, DefaultCurrency: "JPY", MinAppVersion: "1.0.0",
		ProfileMaxChars: 10000, Chat: service, Registry: store, Logger: quietLogger, Outreach: conversations, OutreachAnswers: outreachAnswersOf(t, conversations), OutreachSettings: outreachSettingsOf(t, store)}
	for _, change := range adjust {
		change(&serverOptions)
	}
	handler, err := NewHandler(ctx, serverOptions)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return fixture{server: server, store: store, admin: admin, adminKey: pair, images: images, conversations: conversations, conversationsDB: conversationsDB, chat: service}
}

// stream 发一句、读完事件流，返回各事件。
func (f fixture) stream(t *testing.T, conversation, token, body string) (int, []map[string]any) {
	t.Helper()
	return f.events(t, "/api/v1/conversations/"+conversation+"/messages", token, body)
}

// events 向 path 发请求、读完事件流，返回各事件。
func (f fixture) events(t *testing.T, path, token, body string) (int, []map[string]any) {
	t.Helper()
	request, _ := http.NewRequest("POST", f.server.URL+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var events []map[string]any
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		event := map[string]any{}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("事件解不开：%q", data)
		}
		if err := chatEventSchema(t).VisitJSON(event); err != nil {
			t.Errorf("事件和契约对不上：%v", err)
		}
		events = append(events, event)
	}
	return response.StatusCode, events
}

func chatEventSchema(t *testing.T) *openapi3.Schema {
	t.Helper()
	spec, err := appapi.GetSwagger()
	if err != nil {
		t.Fatal(err)
	}
	return spec.Components.Schemas["ChatEvent"].Value
}

func textsOf(t *testing.T) *texts {
	t.Helper()
	loaded, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

// 打字：新建对话 → 说一句，回答以事件流回来（started → text… → done）→ 列表里有它（语音那条在最前）、翻得到这一轮；
// 语音那条也能接着打字；没登录 401、空的 400、语音那条不能删、停一个不存在的轮 404。
func TestChatOverHTTP(t *testing.T) {
	f := newChatFixture(t)
	key := f.adminKey.AccessToken
	status, created := f.call(t, "POST", "/api/v1/conversations", key, `{}`)
	if status != 201 || created["kind"] != "chat" {
		t.Fatalf("新建：%d %v", status, created)
	}
	id := created["conversation_id"].(string)
	status, events := f.stream(t, id, key, `{"text":"帮我记一下"}`)
	if status != 200 || len(events) < 3 || events[0]["type"] != "started" || events[0]["turn_id"] == "" ||
		events[len(events)-1]["type"] != "done" || events[len(events)-1]["status"] != "completed" {
		t.Fatalf("事件流：%d %v", status, events)
	}
	text := ""
	for _, event := range events {
		if event["type"] == "text" {
			text += event["text"].(string)
		}
	}
	if text != "好的，**记下了**。" {
		t.Errorf("回答的文字：%q", text)
	}
	conversations := f.list(t, "/api/v1/conversations", "zh")
	if len(conversations) != 2 || conversations[0]["conversation_id"] != "voice" || conversations[1]["last_text"] != "好的，**记下了**。" {
		t.Errorf("列表：%v", conversations)
	}
	status, page := f.call(t, "GET", "/api/v1/conversations/"+id+"/turns", key, "")
	turns, _ := page["turns"].([]any)
	if status != 200 || len(turns) != 1 || turns[0].(map[string]any)["said"] != "帮我记一下" || page["next_before"] != nil {
		t.Fatalf("翻记录：%d %v", status, page)
	}
	if blocks := turns[0].(map[string]any)["reply"].([]any); len(blocks) != 1 || blocks[0].(map[string]any)["text"] != "好的，**记下了**。" {
		t.Errorf("记录里的回答（不带情绪标记）：%v", blocks)
	}
	seq := int64(turns[0].(map[string]any)["seq"].(float64))
	if status, page := f.call(t, "GET", fmt.Sprintf("/api/v1/conversations/%s/turns?after=%d", id, seq-1), key, ""); status != 200 ||
		len(page["turns"].([]any)) != 1 || page["next_after"] != nil || page["next_before"] != nil {
		t.Errorf("比手上的新的：%d %v", status, page)
	}
	if status, page := f.call(t, "GET", fmt.Sprintf("/api/v1/conversations/%s/turns?after=%d", id, seq), key, ""); status != 200 ||
		len(page["turns"].([]any)) != 0 {
		t.Errorf("没有新的：%d %v", status, page)
	}
	if status, body := f.call(t, "GET", "/api/v1/conversations/"+id+"/turns?after=1&before=9", key, ""); status != 400 ||
		len(problemErrors(body)) != 1 || problemErrors(body)["after"] != "不能和 before 一起带" {
		t.Errorf("before 和 after 不能一起带：%d %v", status, body)
	}
	waitTitle := time.Now().Add(2 * time.Second)
	for {
		listed := f.list(t, "/api/v1/conversations", "zh")
		if title, _ := listed[1]["title"].(string); title != "" {
			if utf8.RuneCountInString(title) != chat.TitleMaxRunes {
				t.Errorf("标题截到 %d 个字：%q", chat.TitleMaxRunes, title)
			}
			break
		}
		if time.Now().After(waitTitle) {
			t.Fatal("第一轮答完后应在后台起好标题")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status, events := f.stream(t, "voice", key, `{"text":"语音那条也能打字"}`); status != 200 || events[len(events)-1]["type"] != "done" {
		t.Errorf("语音那条：%d %v", status, events)
	}
	if status, _ := f.stream(t, id, "", `{"text":"x"}`); status != 401 {
		t.Errorf("没登录：%d", status)
	}
	if status, _ := f.stream(t, id, key, `{"text":"  "}`); status != 400 {
		t.Errorf("空的：%d", status)
	}
	if status, _ := f.stream(t, "nope", key, `{"text":"x"}`); status != 404 {
		t.Errorf("没有这条对话：%d", status)
	}
	if status, body := f.call(t, "DELETE", "/api/v1/conversations/voice", key, ""); status != 409 || body["code"] != "conflict" {
		t.Errorf("语音那条不能删：%d %v", status, body)
	}
	if status, _ := f.call(t, "POST", "/api/v1/conversations/"+id+"/turns/x/stop", key, ""); status != 404 {
		t.Errorf("停一个不存在的轮：%d", status)
	}
	if maxMessageRunes != 30_000 {
		t.Error("和契约 MessageSend.text 的 maxLength 对不上")
	}
}

// upload 传一张图片。
func (f fixture) upload(t *testing.T, conversation, contentType string, data []byte) (int, map[string]any) {
	t.Helper()
	request, _ := http.NewRequest("POST", f.server.URL+"/api/v1/conversations/"+conversation+"/attachments", bytes.NewReader(data))
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Authorization", "Bearer "+f.adminKey.AccessToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body := map[string]any{}
	_ = json.NewDecoder(response.Body).Decode(&body)
	return response.StatusCode, body
}

// 图片：在对话里传（PNG 存成 JPEG）→ 带着它说一句 → 记录里这一轮带附件编号 → 取回是 JPEG；格式不对、别的对话的图片不收。
// 搜以前的对话：按文字找得到（带在哪条对话）。
func TestAttachmentsAndSearch(t *testing.T) {
	f := newChatFixture(t)
	key := f.adminKey.AccessToken
	img := image.NewRGBA(image.Rect(0, 0, 40, 20))
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	status, info := f.upload(t, "voice", "image/png", encoded.Bytes())
	if status != 201 || info["width"] != float64(40) {
		t.Fatalf("上传：%d %v", status, info)
	}
	id := info["attachment_id"].(string)
	if status, _ := f.upload(t, "voice", "text/plain", []byte("x")); status != 400 {
		t.Errorf("格式不对：%d", status)
	}
	if status, _ := f.upload(t, "voice", "image/png", []byte("不是图片")); status != 400 {
		t.Errorf("解不开：%d", status)
	}
	status, events := f.stream(t, "voice", key, fmt.Sprintf(`{"text":"这是什么猫","attachment":%q}`, id))
	if status != 200 || events[len(events)-1]["type"] != "done" {
		t.Fatalf("带图说一句：%d %v", status, events)
	}
	status, page := f.call(t, "GET", "/api/v1/conversations/voice/turns", key, "")
	turns, _ := page["turns"].([]any)
	if status != 200 || len(turns) != 1 || turns[0].(map[string]any)["attachment"] != id {
		t.Errorf("记录里带附件：%d %v", status, page)
	}
	request, _ := http.NewRequest("GET", f.server.URL+"/api/v1/attachments/"+id, nil)
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, decodeErr := jpeg.DecodeConfig(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "image/jpeg" || decodeErr != nil {
		t.Errorf("取回：%d %s %v", response.StatusCode, response.Header.Get("Content-Type"), decodeErr)
	}
	_, created := f.call(t, "POST", "/api/v1/conversations", key, `{}`)
	if status, _ := f.stream(t, created["conversation_id"].(string), key, fmt.Sprintf(`{"text":"再看看","attachment":%q}`, id)); status != 400 {
		t.Errorf("别的对话的图片：%d", status)
	}
	found := f.list(t, "/api/v1/turns/search?q=%E7%8C%AB", "zh")
	if len(found) != 1 || found[0]["conversation_id"] != "voice" || found[0]["kind"] != "voice" || found[0]["title"] != nil {
		t.Errorf("搜「猫」（带上是哪种对话、标题）：%v", found)
	}
	// 记录在、图片文件没了（还原了旧的库之后会有）：当成没有这张图，不是服务端出错
	if err := f.images.Remove(id); err != nil {
		t.Fatal(err)
	}
	if status, body := f.call(t, "GET", "/api/v1/attachments/"+id, key, ""); status != 404 || body["code"] != "not_found" {
		t.Errorf("图片文件没了，取回：%d %v", status, body)
	}
	if status, _ := f.stream(t, "voice", key, fmt.Sprintf(`{"text":"再看看","attachment":%q}`, id)); status != 400 {
		t.Errorf("图片文件没了，带着它说一句：%d", status)
	}
	contract, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for media := range contract.Paths.Find("/api/v1/conversations/{conversationId}/attachments").Post.RequestBody.Value.Content {
		types = append(types, media)
	}
	slices.Sort(types)
	if want := slices.Sorted(slices.Values(uploadedTypes)); !slices.Equal(types, want) {
		t.Errorf("契约里收的图片格式 %v，代码里 %v", types, want)
	}
}

// gateToolbox 有一个只读的搜索和一个会破坏的删除（要过确认闸），记下执行过的。
type gateToolbox struct {
	mu    sync.Mutex
	calls []string
}

func (g *gateToolbox) Specs() []brain.ToolSpec {
	return []brain.ToolSpec{{Name: "web_search", Parameters: json.RawMessage(`{}`)},
		{Name: "delete_note", Parameters: json.RawMessage(`{}`), RequiresConfirmation: true}}
}

func (g *gateToolbox) Call(_ context.Context, call brain.ToolCall) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, call.Name)
	return `{"ok":true}`, nil
}

func (g *gateToolbox) called() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.calls)
}

// 先说一句再调工具的，记录里也是先字、后工具，不对调。
func TestReplyBlocksKeepTheOrderOfSpeech(t *testing.T) {
	first := braintest.Call("web_search", map[string]any{"query": "天气"})
	first.Chunks = []string{"我查一下。"}
	f := newChatFixtureWith(t, braintest.NewModel(t, first, braintest.Say("是晴天。")), &gateToolbox{})
	key := f.adminKey.AccessToken
	_, created := f.call(t, "POST", "/api/v1/conversations", key, `{}`)
	id := created["conversation_id"].(string)
	f.stream(t, id, key, `{"text":"明天天气"}`)
	var stored []string
	_, page := f.call(t, "GET", "/api/v1/conversations/"+id+"/turns", key, "")
	for _, block := range page["turns"].([]any)[0].(map[string]any)["reply"].([]any) {
		stored = append(stored, block.(map[string]any)["type"].(string))
	}
	if want := []string{"text", "tool", "text"}; !slices.Equal(stored, want) {
		t.Errorf("记录里 %v，应为 %v", stored, want)
	}
}

// 打字对话里的工具进度和确认卡片：事件流里有工具开始 / 做完（带给人看的说明）、确认卡片；记录里的工具带说明、卡片还能点；
// 点卡片上的确认（decideConfirmation）才执行，之后记录里那张卡片不能再点。请求体不对 400、没有这条对话 404。
func TestChatActivityAndConfirmationCard(t *testing.T) {
	model := braintest.NewModel(t, braintest.Call("web_search", map[string]any{"query": "笔记"}),
		braintest.Call("delete_note", map[string]any{"ids": []any{3}}), braintest.Say("要删掉第 3 条吗？"), braintest.Say("删好了。"))
	tools := &gateToolbox{}
	f := newChatFixtureWith(t, model, tools)
	key := f.adminKey.AccessToken
	_, created := f.call(t, "POST", "/api/v1/conversations", key, `{}`)
	id := created["conversation_id"].(string)

	status, events := f.stream(t, id, key, `{"text":"把第 3 条笔记删了"}`)
	var kinds []string
	var confirmation map[string]any
	for _, event := range events {
		kinds = append(kinds, event["type"].(string))
		if event["type"] == "tool_started" && event["label"] == "搜索：笔记" && event["call_id"] == "" {
			t.Error("工具开始要带调用编号")
		}
		if event["type"] == "confirmation" {
			confirmation = event["confirmation"].(map[string]any)
		}
	}
	if status != 200 || !slices.Contains(kinds, "tool_started") || !slices.Contains(kinds, "tool_finished") || confirmation == nil ||
		confirmation["action_id"] != "act_1" || confirmation["open"] != true || confirmation["label"] != "用工具" || kinds[len(kinds)-1] != "done" {
		t.Fatalf("事件流：%d %v", status, events)
	}
	if slices.Contains(tools.called(), "delete_note") {
		t.Fatal("点确认之前不应执行删除")
	}
	blocks := func() []any {
		_, page := f.call(t, "GET", "/api/v1/conversations/"+id+"/turns", key, "")
		return page["turns"].([]any)[0].(map[string]any)["reply"].([]any)
	}
	var labels []string
	var open any
	for _, block := range blocks() {
		block := block.(map[string]any)
		if block["type"] == "tool" {
			labels = append(labels, block["label"].(string))
		}
		if block["type"] == "confirmation" {
			open = block["confirmation"].(map[string]any)["open"]
			if label := block["confirmation"].(map[string]any)["label"]; label != confirmation["label"] {
				t.Errorf("重新打开对话，卡片上还是同样的说明：%v", label)
			}
		}
	}
	if len(labels) != 2 || labels[0] != "搜索：笔记" || open != true {
		t.Errorf("记录里的工具说明、确认卡片：%v %v", labels, blocks())
	}

	path := "/api/v1/conversations/" + id + "/confirmations/act_1"
	if status, _ := f.events(t, path, key, `{"decision":"maybe"}`); status != 400 {
		t.Errorf("决定不对：%d", status)
	}
	if status, _ := f.events(t, "/api/v1/conversations/nope/confirmations/act_1", key, `{"decision":"confirm"}`); status != 404 {
		t.Errorf("没有这条对话：%d", status)
	}
	status, events = f.events(t, path, key, `{"decision":"confirm"}`)
	if status != 200 || events[len(events)-1]["type"] != "done" {
		t.Fatalf("点确认：%d %v", status, events)
	}
	if got := tools.called(); !slices.Equal(got, []string{"web_search", "delete_note"}) {
		t.Errorf("点了确认才执行删除：%v", got)
	}
	for _, block := range blocks() {
		if block := block.(map[string]any); block["type"] == "confirmation" && block["confirmation"].(map[string]any)["open"] != false {
			t.Errorf("确认过的卡片不能再点：%v", block)
		}
	}
}

// 每一轮给出从哪来：App 里打的写 app、没有终端；家里说的带终端编号和现在的名字，移除了的只有编号；开始记之前的都是空。
func TestTurnsTellWhereTheyCameFrom(t *testing.T) {
	f := newChatFixture(t)
	f.stream(t, "voice", f.adminKey.AccessToken, `{"text":"在吗"}`)
	_, page := f.call(t, "GET", "/api/v1/conversations/voice/turns", f.adminKey.AccessToken, "")
	turns, _ := page["turns"].([]any)
	if len(turns) != 1 || turns[0].(map[string]any)["via"] != "app" || turns[0].(map[string]any)["terminal"] != nil {
		t.Fatalf("App 里打的：%v", turns)
	}
	registration, err := f.store.StartRegistration(t.Context(), "客厅", "v0.0.1", "192.168.1.30", "")
	if err != nil {
		t.Fatal(err)
	}
	paired, err := f.store.PairRegistration(t.Context(), f.admin.ID, registration.Code)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{opts: Options{Registry: f.store}, texts: textsOf(t), logger: quietLogger}
	writer := server.turnWriter(t.Context(), f.admin, nil)
	shown := func(turn conversationstore.RecordedTurn) appapi.Turn { return writer.turn(t.Context(), "", turn) }
	if home := shown(conversationstore.RecordedTurn{Via: brain.ViaTerminal, TerminalID: paired.ID}); home.Via == nil || *home.Via != appapi.TurnViaTerminal ||
		home.Terminal == nil || home.Terminal.Name == nil || *home.Terminal.Name != "客厅" {
		t.Errorf("家里说的：%+v %+v", home.Via, home.Terminal)
	}
	if removed := shown(conversationstore.RecordedTurn{Via: brain.ViaTerminal, TerminalID: "移除了的"}); removed.Terminal == nil || removed.Terminal.Name != nil {
		t.Errorf("移除了的终端只给编号：%+v", removed.Terminal)
	}
	if old := shown(conversationstore.RecordedTurn{}); old.Via != nil || old.Terminal != nil {
		t.Errorf("开始记之前的应为空：%+v %+v", old.Via, old.Terminal)
	}
}

// 答不成时 App 看得到原因：错误码不变（契约里现成的），说明按原因写 —— 模型不收请求时说清楚要看账户、设置，别的让主人再说一次。
func TestFailedAnswerTellsWhy(t *testing.T) {
	server := &Server{texts: textsOf(t), logger: quietLogger}
	messages := map[string]bool{}
	for _, code := range brain.FailureCodes { // 难题那一档：错误码和说明照大脑给的
		event := eventWriter{server: server}.event(t.Context(), chat.Event{Type: chat.EventFailed, Reason: realtimeproto.ReasonGenerationFailed,
			Failure: &brain.AnswerFailure{Code: code, Said: "说明" + string(code)}})
		if deref(event.Code) != string(code) || deref(event.Message) != "说明"+string(code) {
			t.Errorf("%s：%+v", code, event)
		}
	}
	for reason, code := range map[realtimeproto.ResponseReason]appapi.ErrorCode{realtimeproto.ReasonGenerationFailed: appapi.ErrorCodeGenerationFailed,
		realtimeproto.ReasonModelRefused: appapi.ErrorCodeGenerationFailed, "": appapi.ErrorCodeInternal} {
		event := eventWriter{server: server}.event(t.Context(), chat.Event{Type: chat.EventFailed, Reason: reason})
		if event.Code == nil || *event.Code != string(code) || event.Message == nil || *event.Message == "" {
			t.Errorf("%q：%+v", reason, event)
			continue
		}
		messages[*event.Message] = true
	}
	if len(messages) != 3 {
		t.Errorf("三种原因的说明应各不相同：%v", messages)
	}
}
