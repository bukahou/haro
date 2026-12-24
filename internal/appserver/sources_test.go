package appserver

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/research"
	"github.com/bukahou/haro/internal/tools"
)

var citedPage = brain.Source{Kind: brain.SourceWeb, URL: "https://www.a.example/1", Title: "甲的价格"}

// citedReply 是一句引用了资料的回答（第二半句引用了）。
func citedReply(text string) braintest.Reply {
	return braintest.Reply{Chunks: []string{text, "依据是甲。"}, Cited: map[int][]brain.Source{1: {citedPage, {Kind: brain.SourceResearch, TaskID: 1, Title: "查完的"}}}}
}

// fakeDesk 是假的后台调查：只看的几样照给的回；补条件、取消记下来，refuse 不为 nil 时都不收。
type fakeDesk struct {
	deskReads
	refuse error
	added  []string

	careful    bool  // 有仔细的那种
	notCareful error // 仔细的现在用不了

}

func newDesk(tasks []research.Task) *fakeDesk {
	for i := range tasks {
		if tasks[i].Status == research.StatusRunning {
			tasks[i].Progress, tasks[i].ProgressText = &research.Progress{Step: research.StepReading, At: time.Now()}, "在读第 4 页"
		} else {
			tasks[i].SourceTitles = []string{"甲的价格"}
		}
	}
	return &fakeDesk{deskReads: deskReads{tasks: tasks}}
}

func (d *fakeDesk) Cancel(ctx context.Context, person string, id int64) (research.Task, error) {
	task, err := d.Task(ctx, person, id)
	if err != nil || d.refuse != nil {
		return task, cmpError(err, d.refuse)
	}
	task.Status, task.Progress = research.StatusCancelled, nil
	return task, nil
}

func (d *fakeDesk) AddCondition(ctx context.Context, person string, id int64, condition string) (research.Task, error) {
	task, err := d.Task(ctx, person, id)
	if err != nil || d.refuse != nil {
		return task, cmpError(err, d.refuse)
	}
	d.added = append(d.added, condition)
	for i := range d.tasks {
		if d.tasks[i].ID == id {
			d.tasks[i].Conditions = append(d.tasks[i].Conditions, condition)
		}
	}
	return task, nil
}

// alwaysChime：查完都响一声。
type alwaysChime struct{}

func (alwaysChime) PlanAt(string, outreach.Kind, outreach.Route, time.Time) outreach.Plan {
	return outreach.Plan{Route: outreach.RouteChime}
}

func (d *fakeDesk) Start(context.Context, research.NewTask) (research.Task, int, error) {
	return research.Task{}, 0, nil
}

func (d *fakeDesk) Status(ctx context.Context, person string, id *int64, _ bool) (research.StatusReport, error) {
	task, err := d.Task(ctx, person, *id)
	return research.StatusReport{Tasks: []research.Task{task}}, err
}

func (d *fakeDesk) LongestWait(research.Depth) time.Duration { return time.Minute }

func (d *fakeDesk) CarefulOffered() bool { return d.careful }

func (d *fakeDesk) AllowCareful(context.Context, string) error { return d.notCareful }

func (d *fakeDesk) Estimate(_ string, depth research.Depth) string {
	return "大约（" + string(depth) + "）"
}

func (d *fakeDesk) ChangeDepth(ctx context.Context, person string, id int64, depth research.Depth) (research.Task, error) {
	task, err := d.Task(ctx, person, id)
	if err != nil || d.refuse != nil {
		return task, cmpError(err, d.refuse)
	}
	for i := range d.tasks {
		if d.tasks[i].ID == id {
			d.tasks[i].Depth = depth
		}
	}
	return task, nil
}

// Again 照给的那个另派一个：在查的、没有的不派。
func (d *fakeDesk) Again(ctx context.Context, person string, id int64) (research.Task, error) {
	previous, err := d.Task(ctx, person, id)
	if err != nil || d.refuse != nil {
		return research.Task{}, cmpError(err, d.refuse)
	}
	if !previous.Status.Finished() {
		return research.Task{}, research.ErrStillRunning
	}
	return research.Task{ID: 9, Question: previous.Question, Status: research.StatusQueued, PreviousID: id}, nil
}

func (d *fakeDesk) Share(ctx context.Context, person string, id int64) (research.Shared, error) {
	task, err := d.Task(ctx, person, id)
	if err != nil {
		return research.Shared{}, err
	}
	if task.Conclusion == "" {
		return research.Shared{}, research.ErrNoConclusion
	}
	return research.Shared{Task: task, Title: "标题", Conclusion: "结论。", Cleaned: d.refuse == nil}, nil
}

func (d *fakeDesk) Search(_ context.Context, _, query string, _ int) ([]research.Task, error) {
	return slices.DeleteFunc(slices.Clone(d.tasks), func(task research.Task) bool { return !strings.Contains(task.Question, query) }), nil
}

func cmpError(first, second error) error {
	if first != nil {
		return first
	}
	return second
}

// 写明认得出处的：文字块上有分好的几段，最后一块是出处；流里在结束之前有一个 sources；旧版本里也有。
func TestSourcesInReplies(t *testing.T) {
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t, citedReply("旧的。"), citedReply("新的。"), braintest.Say("没引用。"))}, nil,
		func(options *Options) { options.Research = newDesk(oldTasks()) })
	base := "/api/v1/conversations/" + ask0(t, f, "/api/v1/conversations")
	list := `[{"kind":"web","number":1,"research_task_id":null,"site":"a.example","title":"甲的价格","url":"https://www.a.example/1"},` +
		`{"kind":"research","number":2,"research_task_id":1,"site":"后台调查","title":"查完的","url":null}]`
	stream := func(path, body string) []map[string]any {
		t.Helper()
		status, events := f.events(t, base+path, f.adminKey.AccessToken, body)
		if status != 200 {
			t.Fatalf("%d %v", status, events)
		}
		return events
	}
	events := stream("/messages?blocks=sources", `{"text":"问"}`)
	if last := events[len(events)-2]; last["type"] != "sources" || mustJSON(last["sources"]) != list {
		t.Errorf("结束之前应有出处：%s", mustJSON(events))
	}
	stream("/turns/1/regenerate?blocks=sources", "")
	want := `[{"passages":[{"sources":[],"text":"%"},{"sources":[1,2],"text":"依据是甲。"}],"tail_note":null,"text":"%依据是甲。","type":"text"},{"sources":` + list + `,"sources_kind":"cited","sources_label":"引用的资料","tail_note":null,"type":"sources"}]`
	_, page := f.call(t, "GET", base+"/turns?blocks=sources", f.adminKey.AccessToken, "")
	if got := mustJSON(page["turns"].([]any)[0].(map[string]any)["reply"]); got != strings.ReplaceAll(want, "%", "新的。") {
		t.Errorf("这一轮 = %s", got)
	}
	_, versions := f.call(t, "GET", base+"/turns/1/versions?blocks=sources", f.adminKey.AccessToken, "")
	if got := mustJSON(versions["versions"].([]any)[0].(map[string]any)["reply"]); got != strings.ReplaceAll(want, "%", "旧的。") {
		t.Errorf("旧版本 = %s", got)
	}
	if events := stream("/messages?blocks=sources", `{"text":"再问"}`); slices.ContainsFunc(events, func(e map[string]any) bool { return e["type"] == "sources" }) {
		t.Errorf("没引用资料的回答没有出处：%s", mustJSON(events))
	}
}

// 在查的调查给出查到哪一步、能不能取消和补条件；补不上、取消不了时照实说原因；不是数字的、别人的回 404，空的回 400。
func TestResearchProgressAndActions(t *testing.T) {
	desk := newDesk(oldTasks())
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t)}, nil, func(options *Options) { options.Research = desk })
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/research/tasks/"+path, f.adminKey.AccessToken, body)
	}
	_, running := call("GET", "2", "")
	progress := running["progress"].(map[string]any)
	if progress["step"] != "reading" || progress["label"] != "在读第 4 页" || progress["refresh_after_seconds"] != float64(researchRefreshSeconds) ||
		mustJSON(running["cancel"]) != `{"available":true,"reason":null}` || mustJSON(running["add_condition"]) != `{"available":true,"reason":null}` {
		t.Errorf("在查的 = %s", mustJSON(running))
	}
	_, done := call("GET", "1", "")
	if done["progress"] != nil || done["cancel"] != nil || done["add_condition"] != nil ||
		mustJSON(done["source_list"]) != `[{"site":"a.example","title":"甲的价格","url":"https://a.example/1"}]` {
		t.Errorf("查完的 = %s", mustJSON(done))
	}
	if status, added := call("POST", "2/conditions", `{"text":"只看两万以下的"}`); status != 200 || mustJSON(added["conditions"]) != `["只看两万以下的"]` {
		t.Errorf("补条件：%d %s", status, mustJSON(added))
	}
	if status, _ := call("POST", "9/conditions", `{"text":"x"}`); status != 404 {
		t.Errorf("没有这个调查：%d", status)
	}
	if status, _ := call("POST", "2/conditions", `{"text":""}`); status != 400 {
		t.Errorf("空的条件：%d", status)
	}
	if status, cancelled := call("POST", "2/cancel", ""); status != 200 || cancelled["status"] != "cancelled" || cancelled["progress"] != nil {
		t.Errorf("取消：%d %s", status, mustJSON(cancelled))
	}
	desk.refuse = &research.ConditionError{Block: research.ConditionConcluding, ID: 2}
	if status, refused := call("POST", "2/conditions", `{"text":"太晚了"}`); status != 409 || !strings.Contains(refused["detail"].(string), "已经在写结论") {
		t.Errorf("来不及的：%d %v", status, refused)
	}
	desk.refuse = &research.FinishedError{ID: 2, Status: research.StatusDone}
	if status, refused := call("POST", "2/cancel", ""); status != 409 || refused["detail"] == "" {
		t.Errorf("已经结束的：%d %v", status, refused)
	}
	desk.tasks[0].ConditionBlock = research.ConditionConcluding
	if _, late := call("GET", "2", ""); !strings.Contains(mustJSON(late["add_condition"]), "已经在写结论") || !strings.Contains(mustJSON(late["add_condition"]), `"available":false`) {
		t.Errorf("补不了时写明原因：%s", mustJSON(late["add_condition"]))
	}
}

// 查得多细：在查的写明是哪一种、大约多久多少钱、能换成哪一种；换不了的写明原因、给对应的错误码；不是管理员的看不到那个按钮、也换不了。
func TestResearchDepth(t *testing.T) {
	desk := newDesk(oldTasks())
	desk.careful, desk.tasks[0].Depth, desk.tasks[1].Depth = true, research.DepthNormal, research.DepthNormal
	f := newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t)}, nil, func(options *Options) { options.Research = desk })
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		return f.call(t, method, "/api/v1/research/tasks/"+path, f.adminKey.AccessToken, body)
	}
	_, running := call("GET", "2", "")
	if running["depth"] != "normal" || running["depth_label"] != nil || running["estimate"] != "大约（normal）" ||
		mustJSON(running["change_depth"]) != `{"available":true,"label":"改成仔细查","note":"大约（careful）","reason":null,"to":"careful"}` {
		t.Errorf("普通的 = %s", mustJSON(running))
	}
	if _, done := call("GET", "1", ""); done["change_depth"] != nil || done["estimate"] != nil {
		t.Errorf("查完的 = %s", mustJSON(done))
	}
	status, changed := call("PUT", "2/depth", `{"depth":"careful"}`)
	if status != 200 || changed["depth"] != "careful" || changed["depth_label"] != "仔细查" || !strings.Contains(mustJSON(changed["change_depth"]), `"to":"normal"`) {
		t.Errorf("换成仔细的：%d %s", status, mustJSON(changed))
	}
	if status, _ := call("PUT", "9/depth", `{"depth":"careful"}`); status != 404 {
		t.Errorf("没有这个调查：%d", status)
	}
	desk.refuse = &research.DepthLateError{Block: research.ConditionConcluding, ID: 2}
	if status, late := call("PUT", "2/depth", `{"depth":"normal"}`); status != 409 || late["code"] != "conflict" || !strings.Contains(late["detail"].(string), "来不及改") {
		t.Errorf("来不及的：%d %v", status, late)
	}
	desk.refuse = nil
	desk.tasks[0].Depth, desk.tasks[0].ConditionBlock = research.DepthNormal, research.ConditionConcluding
	if _, late := call("GET", "2", ""); !strings.Contains(mustJSON(late["change_depth"]), "来不及改") {
		t.Errorf("在写结论的：%s", mustJSON(late["change_depth"]))
	}
	desk.careful = false
	if _, none := call("GET", "2", ""); none["change_depth"] != nil {
		t.Errorf("没有仔细的那种时不显示：%s", mustJSON(none["change_depth"]))
	}
}

// 接着一个调查问：先取出它的结论和来源再请模型答（记成这一轮的一次工具往来）；重新回答时照样先取。没有的调查回 400，什么都不开始。
func TestAskAboutResearch(t *testing.T) {
	desk := newDesk(oldTasks())
	box, err := tools.NewToolbox(t.Context(), quietLogger, tools.ResearchTools(desk, alwaysChime{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	model := braintest.NewModel(t, braintest.Say("因为便宜。"), braintest.Say("因为更便宜。"))
	f := newChatFixtureWith(t, &scriptedModel{model}, box, func(options *Options) { options.Research = desk })
	base := "/api/v1/conversations/" + ask0(t, f, "/api/v1/conversations")
	if status, _ := f.events(t, base+"/messages", f.adminKey.AccessToken, `{"text":"为什么","research_task_id":9}`); status != 400 {
		t.Errorf("没有的调查：%d", status)
	}
	for _, path := range []string{"/messages", "/turns/1/regenerate"} {
		if status, events := f.events(t, base+path, f.adminKey.AccessToken, `{"text":"为什么甲好","research_task_id":1}`); status != 200 || events[1]["type"] != "tool_started" {
			t.Fatalf("%s：%d %v", path, status, events)
		}
		messages := model.LastRequest().Messages
		if last := messages[len(messages)-1]; last.Role != brain.RoleTool || last.ToolName != research.StatusTool ||
			!strings.Contains(last.Text, "甲好。") || !strings.Contains(last.Text, "https://a.example/1") {
			t.Errorf("%s：模型答之前应拿到结论和来源：%+v", path, last)
		}
		if err := braintest.CheckToolPairs(messages); err != nil {
			t.Error(err)
		}
	}
}

// 开放的清单和契约一样；每个补不了的原因三种语言都有话。
func TestSourceEnumsMatchTheContract(t *testing.T) {
	spec, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		schema, field string
		sent          any
	}{{"CitedSource", "kind", sourceKinds}, {"ResearchProgress", "step", research.Steps},
		{"ChatEvent", "code", append([]string{string(brain.FailureGeneration), string(appapi.ErrorCodeInternal)}, failureCodesAfterFirst()...)}} {
		property := spec.Components.Schemas[c.schema].Value.Properties[c.field].Value
		if listed := mustJSON(property.Extensions["x-extensible-enum"]); listed != mustJSON(c.sent) || len(property.Enum) != 0 {
			t.Errorf("%s.%s：契约 %s，服务端会发 %s", c.schema, c.field, listed, mustJSON(c.sent))
		}
	}
	for schema, sent := range map[string]any{"AnswerTier": brain.AnswerTiers, "SourcesKind": []string{sourcesCited, sourcesConsulted}} {
		value := spec.Components.Schemas[schema].Value
		if listed := mustJSON(value.Extensions["x-extensible-enum"]); listed != mustJSON(sent) || len(value.Enum) != 0 {
			t.Errorf("%s：契约 %s，服务端会发 %s", schema, listed, mustJSON(sent))
		}
	}
	if limit := spec.Components.Schemas["ResearchCondition"].Value.Properties["text"].Value.MaxLength; *limit != research.MaxConditionRunes {
		t.Errorf("补的条件最多几个字：契约 %d", *limit)
	}
	for _, block := range research.ConditionBlocks {
		if strings.Count(string(builtinTexts), `"research.condition.`+string(block)+`"`) != 3 {
			t.Errorf("%s 少了某种语言的说明", block)
		}
	}
	if !reflect.DeepEqual(sourceKinds, []brain.SourceKind{"web", "research"}) {
		t.Error(sourceKinds)
	}
}

// failureCodesAfterFirst 是难题那一档另有的错误码（generation_failed 之后的）。
func failureCodesAfterFirst() []string {
	var codes []string
	for _, code := range brain.FailureCodes[1:] {
		codes = append(codes, string(code))
	}
	return codes
}

// 出处、调查的来源：标题是别的网站写的，网站名取自它的网址 —— 换行、看不见的字、改变显示方向的字去掉，太长的截短；
// 去掉以后什么都不剩的写网站名。网址不改，不是 http / https 的不给点。
func TestSourceTextIsOnePlainLine(t *testing.T) {
	server := &Server{texts: textsOf(t)}
	const odd = "官方\u202Emoc.live\u202C\u200b\n第二行"
	page := "https://b\u202Eank.example/a"
	cases := []struct{ title, address, wantTitle, wantSite, wantURL string }{
		{odd, page, "官方moc.live 第二行", "bank.example", page},
		{"\u200b\u202E\n", "https://a.example/1", "a.example", "a.example", "https://a.example/1"},
		{strings.Repeat("长", 500), "https://" + strings.Repeat("a", 500) + ".example/", strings.Repeat("长", maxSourceTextRunes), strings.Repeat("a", maxSourceTextRunes),
			"https://" + strings.Repeat("a", 500) + ".example/"},
		{"", "javascript:\u202Ealert(1)", "javascript:alert(1)", "", ""},
		{"甲的价格", "https://bank.example@evil.example/login", "甲的价格", "evil.example", "https://bank.example@evil.example/login"},
	}
	for _, c := range cases {
		cited := server.citedSources("zh", []brain.Source{{Kind: brain.SourceWeb, Title: c.title, URL: c.address}})[0]
		listed := (*server.researchTaskOf(t.Context(), accounts.Account{}, research.Task{Status: research.StatusDone, Sources: []string{c.address}, SourceTitles: []string{c.title}}).SourceList)[0]
		for from, got := range map[string][3]string{"出处": {cited.Title, cited.Site, deref(cited.Url)}, "调查的来源": {listed.Title, listed.Site, deref(listed.Url)}} {
			if got != [3]string{c.wantTitle, c.wantSite, c.wantURL} {
				t.Errorf("%s %q：%q", from, c.title, got)
			}
		}
	}
	if cited := server.citedSources("zh", []brain.Source{{Kind: brain.SourceResearch, TaskID: 1, Title: odd}})[0]; cited.Title != "官方moc.live 第二行" {
		t.Errorf("调查的题目：%q", cited.Title)
	}
}
