package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/buildinfo"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/notes"
)

var quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

type echoInput struct {
	Text string `json:"text"`
}

type echoOutput struct {
	Echo string `json:"echo"`
}

// echoTools 是三个标注各不相同的工具（只读、只新增、没有标注）。
func echoTools(server *mcp.Server) {
	echo := func(_ context.Context, _ *mcp.CallToolRequest, in echoInput) (*mcp.CallToolResult, echoOutput, error) {
		return nil, echoOutput{Echo: in.Text}, nil
	}
	mcp.AddTool(server, &mcp.Tool{Name: "read_echo", Description: "只读", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, echo)
	mcp.AddTool(server, &mcp.Tool{Name: "add_echo", Description: "只新增", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)}}, echo)
	mcp.AddTool(server, &mcp.Tool{Name: "wipe_echo", Description: "没有标注：按规范视为有破坏性"}, echo)
}

func confirmations(box *Toolbox) map[string]bool {
	needs := map[string]bool{}
	for _, spec := range box.Specs() {
		needs[spec.Name] = spec.RequiresConfirmation || spec.MayRequireConfirmation
	}
	return needs
}

// 工具清单按 MCP 标注决定要不要口头确认（只读的不要；非只读时 destructiveHint 缺省按有破坏性），调用转给工具服务。
func TestToolboxConfirmationFollowsAnnotations(t *testing.T) {
	ctx := context.Background()
	box, err := NewToolbox(ctx, quietLogger, echoTools)
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	for _, spec := range box.Specs() {
		if !json.Valid(spec.Parameters) {
			t.Errorf("%s 的参数定义不是合法 JSON", spec.Name)
		}
	}
	want := map[string]bool{"read_echo": false, "add_echo": false, "wipe_echo": true}
	if got := confirmations(box); len(got) != len(want) {
		t.Errorf("工具清单：%v", got)
	} else {
		for name, needs := range want {
			if got[name] != needs {
				t.Errorf("%s：需要确认应为 %v", name, needs)
			}
		}
	}
	if echoed, err := box.Call(ctx, brain.ToolCall{Name: "read_echo", Arguments: map[string]any{"text": "你好"}}); err != nil || echoed != `{"echo":"你好"}` {
		t.Errorf("read_echo：%s %v", echoed, err)
	}
	if _, err := box.Call(ctx, brain.ToolCall{Name: "no_such_tool"}); err == nil {
		t.Error("不存在的工具应返回错误")
	}
}

// 和工具服务握手时报的版本是程序的版本号：进程内的内置服务、连远程服务的客户端都是。
func TestToolboxReportsProgramVersion(t *testing.T) {
	saved := buildinfo.Version
	buildinfo.Version = "v0.0.0-test"
	t.Cleanup(func() { buildinfo.Version = saved })
	clientVersions := make(chan string, 1)
	server := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "0.0.1"}, &mcp.ServerOptions{
		InitializedHandler: func(_ context.Context, request *mcp.InitializedRequest) {
			clientVersions <- request.Session.InitializeParams().ClientInfo.Version
		}})
	mcp.AddTool(server, &mcp.Tool{Name: "read_echo", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest, in echoInput) (*mcp.CallToolResult, echoOutput, error) {
			return nil, echoOutput{Echo: in.Text}, nil
		})
	remote := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer remote.Close()

	builtin, err := startBuiltinServer(t.Context(), nil, quietLogger)
	if err != nil {
		t.Fatal(err)
	}
	defer builtin.Close()
	if got := builtin.session.InitializeResult().ServerInfo.Version; got != buildinfo.Version {
		t.Errorf("内置服务报的版本：%q", got)
	}
	client, err := ConnectMCPServer(context.Background(), ServerSpec{Name: "fake", URL: remote.URL}, quietLogger) // 联网搜索走这条路
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case got := <-clientVersions:
		if got != buildinfo.Version {
			t.Errorf("连远程服务时报的客户端版本：%q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("远程服务没收到握手")
	}
}

// 工具重名（内置之间、内置和远程之间）：启动就报错，不让模型看到两个同名工具。
func TestDuplicateToolNamesFailAtStartup(t *testing.T) {
	ctx := context.Background()
	greet := func(server *mcp.Server) {
		AddTool(server, &mcp.Tool{Name: "say_hi", Annotations: ReadOnly}, func(context.Context, struct{}) (struct{}, error) {
			return struct{}{}, nil
		})
	}
	if _, err := NewToolbox(ctx, quietLogger, greet, greet); err == nil || !strings.Contains(err.Error(), "say_hi") {
		t.Errorf("内置工具重名应启动失败：%v", err)
	}
}

// spoken 是能直接念给主人的错误。
type spoken struct{}

func (spoken) Error() string { return "额度用完了" }
func (spoken) Phrase() (string, map[string]string) {
	return brain.PhraseOverMonthlyBudget, map[string]string{"spent": "3100", "limit": "3000"}
}

// collected 收下工具登记的「主人听完才算数」的事。
type collected struct {
	mu   sync.Mutex
	list []func()
}

func (c *collected) Add(delivered func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, delivered)
}

// 过了 MCP 这层：说话人和「主人听完才算数的事」经元数据带到工具里；能念给主人的错误原样还原；参数按定义校验。
func TestBuiltinToolsGetSpeakerDeliveriesAndSpokenErrors(t *testing.T) {
	ctx := context.Background()
	probe := func(server *mcp.Server) {
		AddTool(server, &mcp.Tool{Name: "whoami", Annotations: ReadOnly}, func(ctx context.Context, in echoInput) (echoOutput, error) {
			brain.OnDelivered(ctx, func() {})
			return echoOutput{Echo: brain.SpeakerFrom(ctx) + ":" + in.Text}, nil
		})
		AddTool(server, &mcp.Tool{Name: "over_budget", Annotations: ReadOnly}, func(context.Context, struct{}) (echoOutput, error) {
			return echoOutput{}, spoken{}
		})
	}
	box, err := NewToolbox(ctx, quietLogger, probe)
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()

	var heard collected
	turn := brain.WithDeliveries(brain.WithSpeaker(ctx, "主人"), &heard)
	if result, err := box.Call(turn, brain.ToolCall{Name: "whoami", Arguments: map[string]any{"text": "嗨"}}); err != nil ||
		result != `{"echo":"主人:嗨"}` || len(heard.list) != 1 {
		t.Errorf("说话人、登记的事要带到工具里：%s %v（登记了 %d 件）", result, err, len(heard.list))
	}
	if _, err := box.Call(ctx, brain.ToolCall{Name: "whoami", Arguments: map[string]any{"text": 3}}); err == nil {
		t.Error("参数类型不对应在调用前就报错")
	}
	_, err = box.Call(ctx, brain.ToolCall{Name: "over_budget"})
	var spokenErr brain.SpokenError
	if !errors.As(err, &spokenErr) {
		t.Fatalf("能念给主人的错误要原样还原：%v", err)
	}
	if key, values := spokenErr.Phrase(); key != brain.PhraseOverMonthlyBudget || values["spent"] != "3100" || values["limit"] != "3000" {
		t.Errorf("那句话的键和数要原样带过来：%s %v", key, values)
	}
}

func callJSON[Out any](t *testing.T, box *Toolbox, name string, arguments map[string]any) (Out, error) {
	t.Helper()
	return callJSONWith[Out](t, context.Background(), box, name, arguments)
}

// callJSONWith 同 callJSON，调用时用 ctx（例如带着主人的确认）。
func callJSONWith[Out any](t *testing.T, ctx context.Context, box *Toolbox, name string, arguments map[string]any) (Out, error) {
	t.Helper()
	var out Out
	result, err := box.Call(ctx, brain.ToolCall{Name: name, Arguments: arguments})
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal([]byte(result), &out); err != nil {
		t.Fatalf("%s 的结果不是 JSON：%s", name, result)
	}
	return out, nil
}

// confirmedFor 是认出了本人、带着主人对 tool 的确认的 ctx（确认闸执行时就是这样带的）。
func confirmedFor(tool string) context.Context {
	return brain.WithConfirmation(brain.WithVoiceVerified(context.Background(), true), brain.Confirmation{ActionID: "act_1", Tool: tool, Person: "主人"})
}

// agreed 是主人看过要动的几条、点了头以后的 ctx：先不带确认调一次，拿到要问主人的内容，再照它带上确认（确认闸就是这样做的）。
func agreed(t *testing.T, box *Toolbox, tool string, arguments map[string]any) context.Context {
	t.Helper()
	_, err := box.Call(brain.WithTurnGuard(ownerTurn(), brain.NewTurnGuard(true)), brain.ToolCall{Name: tool, Arguments: arguments})
	var needed *brain.ConfirmationNeeded
	if !errors.As(err, &needed) {
		t.Fatalf("%s：要先问主人，带上要动的几条：%v", tool, err)
	}
	return brain.WithConfirmation(ownerTurn(), brain.Confirmation{ActionID: "act_1", Tool: tool, Person: "主人", Items: needed.Items})
}

// openMemory 建一个只在内存里的长期记忆（不按意思找：工具的测试不用嵌入服务）。
func openMemory(t *testing.T) (*memory.Keeper, notes.Repository) {
	t.Helper()
	store, err := notes.Open(context.Background(), filepath.Join(t.TempDir(), "notes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return memory.NewKeeper(store, nil, nil, 2, quietLogger), store
}

// owner 是主人（声纹认出）在说话的一轮，模型没看过别人写的内容。
func owner(ctx context.Context) context.Context {
	return brain.WithTurnGuard(brain.WithVoiceVerified(brain.WithSpeaker(ctx, "主人"), true), brain.NewTurnGuard(false))
}

// 会破坏的工具（forget）由工具箱自己守门：绕过会话直接调用、带着别的工具的确认、确认的人没认出来，都不执行
// （记忆还在）；阳性对照：带着主人对它的确认就忘掉。不会破坏的工具不用确认。
func TestDestructiveToolNeedsConfirmation(t *testing.T) {
	ctx := context.Background()
	keeper, store := openMemory(t)
	box, err := NewToolbox(ctx, quietLogger, MemoryTools(keeper, nil, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	saved, err := callJSONWith[savedMemoryOutput](t, owner(ctx), box, RememberTool, map[string]any{"content": "车停在C3的7号位。", "source": "owner"})
	if err != nil {
		t.Fatalf("不会破坏的工具不用确认：%v", err)
	}
	forget := map[string]any{"ids": []any{saved.Memory.ID}}
	for label, call := range map[string]context.Context{
		"绕过会话直接调用":  brain.WithTurnGuard(owner(ctx), nil),
		"带着别的工具的确认": brain.WithSpeaker(confirmedFor("raise_monthly_cap"), "主人"),
		"确认的人没认出来":  brain.WithConfirmation(owner(ctx), brain.Confirmation{ActionID: "act_1", Tool: ForgetTool, Person: brain.SharedPerson}),
	} {
		call = brain.WithTurnGuard(call, nil) // 不在一轮回答里
		if _, err := box.Call(call, brain.ToolCall{Name: ForgetTool, Arguments: forget}); !errors.Is(err, brain.ErrNotConfirmed) {
			t.Errorf("%s：应拒绝执行：%v", label, err)
		}
	}
	if list, _, err := store.List(ctx, "主人", 0, 10); err != nil || len(list) != 1 {
		t.Fatalf("没确认的忘掉不该执行：%v %v", list, err)
	}
	forgotten, err := callJSONWith[forgetOutput](t, agreed(t, box, ForgetTool, forget), box, ForgetTool, forget)
	if err != nil || len(forgotten.Forgotten) != 1 {
		t.Errorf("带着主人的确认应能忘掉：%+v %v", forgotten, err)
	}
}

// 长期记忆的工具：记住（只认声纹认出的这句，来源必须是认得的）、按意思找（没配嵌入服务时给最近的并写明）、
// 列出（超过上限时写明一共几条）、按编号忘掉（只有它要确认；没有的写进 not_found）、恢复（只认声纹认出的这句）；只看得到自己的。
func TestMemoryTools(t *testing.T) {
	ctx := context.Background()
	keeper, _ := openMemory(t)
	box, err := NewToolbox(ctx, quietLogger, MemoryTools(keeper, nil, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	want := map[string]bool{RememberTool: true, RecallTool: false, ListMemoriesTool: false, UpdateMemoryTool: true, ForgetTool: true, RestoreMemoryTool: false}
	if got := confirmations(box); len(got) != len(want) {
		t.Fatalf("工具清单：%v", got)
	} else {
		for name, needs := range want {
			if got[name] != needs {
				t.Errorf("%s：需要确认应为 %v", name, needs)
			}
		}
	}
	remember := map[string]any{"content": "不吃香菜", "source": "model", "carry": "usual"}
	if _, err := callJSONWith[savedMemoryOutput](t, brain.WithSpeaker(ctx, "主人"), box, RememberTool, remember); err == nil ||
		!strings.Contains(err.Error(), "没认出") {
		t.Fatalf("声纹没认出时不能记：%v", err)
	}
	if _, err := callJSONWith[savedMemoryOutput](t, owner(ctx), box, RememberTool, map[string]any{"content": "随便", "source": "guess"}); err == nil {
		t.Error("不认得的来源应报错")
	}
	var ids []int64
	for _, args := range []map[string]any{remember, {"content": "车停在C3的7号位。", "source": "owner"}, {"content": "第三条", "source": "owner"}} {
		saved, err := callJSONWith[savedMemoryOutput](t, owner(ctx), box, RememberTool, args)
		if err != nil || !saved.Saved || saved.Memory.ID == 0 {
			t.Fatalf("remember：%+v %v", saved, err)
		}
		ids = append(ids, saved.Memory.ID)
	}
	if listed, err := callJSONWith[memoryListOutput](t, owner(ctx), box, ListMemoriesTool, nil); err != nil || listed.Total != 3 ||
		len(listed.Memories) != 2 || listed.Note == "" || listed.Memories[0].ID != ids[2] {
		t.Errorf("超过上限：只给最近的（新的在前），并写明一共几条：%+v %v", listed, err)
	}
	other := brain.WithVoiceVerified(brain.WithSpeaker(ctx, "老大"), true)
	if listed, _ := callJSONWith[memoryListOutput](t, other, box, ListMemoriesTool, nil); listed.Total != 0 {
		t.Errorf("只看得到自己的：%+v", listed)
	}
	recalled, err := callJSONWith[recallOutput](t, owner(ctx), box, RecallTool, map[string]any{"query": "主人有什么忌口"})
	if err != nil || len(recalled.Memories) == 0 || recalled.Note == "" || len(recalled.Conversations) != 0 {
		t.Errorf("没配嵌入服务：给最近的并写明，对话查不了：%+v %v", recalled, err)
	}
	forget := map[string]any{"ids": []any{ids[1], 999, ids[1]}}
	forgotten, err := callJSONWith[forgetOutput](t, agreed(t, box, ForgetTool, forget), box, ForgetTool, forget)
	if err != nil || len(forgotten.Forgotten) != 1 || len(forgotten.NotFound) != 1 || forgotten.NotFound[0] != 999 {
		t.Errorf("forget：忘掉有的、没有的写进 not_found：%+v %v", forgotten, err)
	}
	gone, err := callJSONWith[memoryListOutput](t, owner(ctx), box, ListMemoriesTool, map[string]any{"include_forgotten": true})
	if err != nil || len(gone.Forgotten) != 1 || gone.Forgotten[0].ID != ids[1] || gone.Forgotten[0].ForgottenAt == "" {
		t.Errorf("列出最近忘掉的：%+v %v", gone, err)
	}
	restore := map[string]any{"id": ids[1]}
	if _, err := callJSONWith[savedMemoryOutput](t, brain.WithSpeaker(ctx, "主人"), box, RestoreMemoryTool, restore); err == nil {
		t.Error("声纹没认出时不能恢复")
	}
	if restored, err := callJSONWith[savedMemoryOutput](t, owner(ctx), box, RestoreMemoryTool, restore); err != nil || restored.Memory.ID != ids[1] {
		t.Errorf("恢复：%+v %v", restored, err)
	}
	if _, err := box.Call(owner(ctx), brain.ToolCall{Name: RestoreMemoryTool, Arguments: restore}); err == nil {
		t.Error("没忘掉的恢复不了")
	}
}

// 改记住的一条、一直带着的满了：放不下的照实写在结果里（不是参数不对，不会叫模型换个写法硬记）；编号、写法不对的叫模型改。
func TestUpdateMemoryTool(t *testing.T) {
	keeper, _ := openMemory(t)
	box, err := NewToolbox(t.Context(), quietLogger, MemoryTools(keeper, nil, time.UTC, quietLogger))
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	save := func(tool string, arguments map[string]any) (savedMemoryOutput, error) {
		return callJSONWith[savedMemoryOutput](t, owner(t.Context()), box, tool, arguments)
	}
	beef, err := save(RememberTool, map[string]any{"content": "爱吃牛肉", "source": "model"})
	if err != nil || beef.Memory.Carry != "" {
		t.Fatalf("%+v %v", beef, err)
	}
	changed, err := save(UpdateMemoryTool, map[string]any{"id": beef.Memory.ID, "content": "不吃牛肉", "carry": "essential"})
	if err != nil || !changed.Saved || changed.Memory.ID != beef.Memory.ID || changed.Memory.Content != "不吃牛肉" || changed.Memory.Carry != "essential" || changed.Note != "" {
		t.Errorf("%+v %v", changed, err)
	}
	long := func(n int) string { return strings.Repeat("长", n) }
	for _, runes := range []int{400, 400} {
		if out, err := save(RememberTool, map[string]any{"content": long(runes), "source": "owner", "carry": "essential"}); err != nil || !out.Saved {
			t.Fatalf("%+v %v", out, err)
		}
	}
	full, err := save(RememberTool, map[string]any{"content": long(300), "source": "owner", "carry": "essential"})
	if err != nil || full.Saved || full.Memory != nil || !strings.Contains(full.Note, "没存下") {
		t.Errorf("永远带着的满了：%+v %v", full, err)
	}
	if fits, err := save(RememberTool, map[string]any{"content": long(500), "source": "owner", "carry": "usual"}); err != nil || fits.Memory.Carry != "usual" || fits.Note != "" {
		t.Errorf("放得下的：%+v %v", fits, err)
	}
	usual, err := save(RememberTool, map[string]any{"content": long(200), "source": "owner", "carry": "usual"})
	if err != nil || !usual.Saved || usual.Memory.Carry != "" || !strings.Contains(usual.Note, "不会一直带着") {
		t.Errorf("一般的放不下：%+v %v", usual, err)
	}
	for name, arguments := range map[string]map[string]any{
		"没有的编号":    {"id": 99, "content": "x"},
		"没说改什么":    {"id": beef.Memory.ID},
		"carry 写错": {"id": beef.Memory.ID, "carry": "always"},
	} {
		if _, err := save(UpdateMemoryTool, arguments); !errors.Is(err, brain.ErrInvalidArguments) {
			t.Errorf("%s：%v", name, err)
		}
	}
}

// 参数不对的调用：不符合工具定义的，工具箱自己拦下、不交给工具服务；工具自己说参数不对的（brain.InvalidArguments），
// 结果里带着标记，工具箱还原成同样的错误。两种都满足 errors.Is(err, brain.ErrInvalidArguments)，说明原样保留；
// 工具的其他错误不带这个标记（阳性对照：同一个工具在参数对时照常执行）。
func TestInvalidArgumentsAreMarked(t *testing.T) {
	ctx := context.Background()
	var ran int
	probe := func(server *mcp.Server) {
		AddTool(server, &mcp.Tool{Name: "strict_echo", Annotations: ReadOnly}, func(_ context.Context, in echoInput) (echoOutput, error) {
			ran++
			switch in.Text {
			case "":
				return echoOutput{}, brain.InvalidArguments(errors.New("text 不能为空：写要说的话"))
			case "坏了":
				return echoOutput{}, errors.New("上游一时连不上")
			}
			return echoOutput{Echo: in.Text}, nil
		})
	}
	box, err := NewToolbox(ctx, quietLogger, probe)
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()

	_, err = box.Call(ctx, brain.ToolCall{Name: "strict_echo", Arguments: map[string]any{"text": 3}})
	if !errors.Is(err, brain.ErrInvalidArguments) || ran != 0 {
		t.Errorf("类型不对的参数应由工具箱拦下（不执行）、标成参数不对：%v（执行了 %d 次）", err, ran)
	}
	_, err = box.Call(ctx, brain.ToolCall{Name: "strict_echo", Arguments: map[string]any{"text": "嗨", "extra": true}})
	if !errors.Is(err, brain.ErrInvalidArguments) || ran != 0 {
		t.Errorf("多出定义里没有的参数应由工具箱拦下：%v（执行了 %d 次）", err, ran)
	}

	_, err = box.Call(ctx, brain.ToolCall{Name: "strict_echo", Arguments: map[string]any{"text": ""}})
	var toolErr *ToolError
	if !errors.Is(err, brain.ErrInvalidArguments) || !errors.As(err, &toolErr) || err.Error() != "text 不能为空：写要说的话" {
		t.Errorf("工具说参数不对时应还原成同样的错误、说明不变：%v", err)
	}
	_, err = box.Call(ctx, brain.ToolCall{Name: "strict_echo", Arguments: map[string]any{"text": "坏了"}})
	if err == nil || errors.Is(err, brain.ErrInvalidArguments) {
		t.Errorf("工具的其他错误不该标成参数不对：%v", err)
	}
	if out, err := box.Call(ctx, brain.ToolCall{Name: "strict_echo", Arguments: map[string]any{"text": "嗨"}}); err != nil ||
		!strings.Contains(out, "嗨") {
		t.Errorf("参数对时照常执行：%q %v", out, err)
	}
}

// shownCards 收 App 该看到的卡片。
type shownCards struct{ cards []brain.Card }

func (*shownCards) ToolStarted(string, string)              {}
func (*shownCards) ToolFinished(string)                     {}
func (s *shownCards) SourcesCited(brain.TurnSources)        {}
func (s *shownCards) Thinking(time.Time)                    {}
func (s *shownCards) AnswerFailed(brain.AnswerFailure)      {}
func (s *shownCards) RevisionSettled(brain.RevisionOutcome) {}
func (s *shownCards) CardShown(card brain.Card)             { s.cards = append(s.cards, card) }

// 内置工具在自己的服务里执行，照样能出卡片（App 的打字对话），也看得到这一轮的对话。
func TestBuiltinToolsCanShowCards(t *testing.T) {
	var asked string
	box, err := NewToolbox(t.Context(), quietLogger, func(server *mcp.Server) {
		AddTool(server, &mcp.Tool{Name: "start", Annotations: Changes, Description: "派一个"}, func(ctx context.Context, _ struct{}) (struct{}, error) {
			brain.ShowCard(ctx, brain.Card{Kind: brain.CardResearch, TaskID: 7})
			if transcript := brain.TranscriptFrom(ctx); len(transcript) > 0 {
				asked = transcript[len(transcript)-1].Text
			}
			return struct{}{}, nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(box.Close)
	shown := &shownCards{}
	session := brain.NewSession(brain.Components{Front: brain.Agent{Model: braintest.NewModel(t, braintest.Call("start", nil), braintest.Say("开始查了。")),
		MaxSteps: 4, RepeatLimit: 3, RepeatWindow: 4}, TextOnly: true, Tools: box, Activity: shown}, brain.Options{}, quietLogger)
	t.Cleanup(func() { _ = session.Close() })
	if err := session.SubmitText(brain.TextInput{Person: "主人", Text: "查一下"}); err != nil {
		t.Fatal(err)
	}
	braintest.CollectUntilDone(t, session)
	if len(shown.cards) != 1 || shown.cards[0].TaskID != 7 {
		t.Errorf("App 收到的卡片：%+v", shown.cards)
	}
	if !strings.Contains(asked, "查一下") {
		t.Errorf("工具看到的主人这句：%q", asked)
	}
}

// 一处在连、对方不回话：另一处按自己的期限等，不跟着等。
func TestConnectingDoesNotHoldOthers(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer hang.Close()
	defer hang.CloseClientConnections()
	searcher := NewTavilySearcher(hang.URL, "k", &http.Client{Timeout: 10 * time.Second}, quietLogger)
	background, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	go func() { _, _ = searcher.Search(background, "调查", 5, &countingMeter{}) }()
	time.Sleep(50 * time.Millisecond)
	foreground, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := searcher.Search(foreground, "天气", 3, &countingMeter{}); err == nil || time.Since(started) > time.Second {
		t.Errorf("期限 100ms，等了 %v（%v）", time.Since(started), err)
	}
}
