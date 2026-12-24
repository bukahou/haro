// Package tools 把大脑能用的内置工具汇总成一个 Toolbox：内置工具注册在进程内的 MCP 服务上（经内存连接调用）；
// 每个人自己接的外部服务是连接器（internal/connectors，按人提供），连远程 MCP 服务的底层（RemoteConnection）在这里。每个内置工具的参数、结果都是结构体（AddTool），
// 定义由结构体生成、调用前校验；每个工具标注只读 / 会改数据 / 会破坏，确认闸只看「会破坏」：
// 会破坏的工具执行时还要带着主人的确认（brain.Confirmation），工具箱自己核对。
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/toolschema"
)

// Toolbox 实现 brain.Toolbox。
type Toolbox struct {
	logger *slog.Logger

	mu      sync.RWMutex
	specs   []brain.ToolSpec
	callers map[string]toolCaller // 工具名 → 由谁执行
	// confirmed：会破坏的工具（RequiresConfirmation）。执行方自己守门：调用时见不到主人对它的确认
	// （brain.RequireConfirmation）就拒绝，不假设上游已经问过主人
	confirmed map[string]bool
	// readOnly：标了只读的工具。别的都会改东西，只听认出的本人的（Call 核对，没标注的也算会改）
	readOnly map[string]bool
	// schemas：每个工具的参数定义（解析好的）。执行前按它校验，不对就交回 brain.ErrInvalidArguments（叫模型改参数重调），
	// 不交给工具服务：服务那边的校验只给一段文字，分不出是参数不对还是服务出了问题
	schemas map[string]*toolschema.Parameters
	// personal：说明要按人补一段的工具（例如记账工具里这个人自己加的分类），见 Personalize、SpecsFor
	personal map[string]Personalizer
	// offered：只给一部分人的工具（见 OfferOnlyTo）
	offered map[string]func(person string) bool
	closers []func() error // 关停时要断开的
}

// Personalizer 给一个自带工具的说明按人补一段（接在大家共用的说明后面）；返回空串 = 不补。
type Personalizer func(ctx context.Context, person string) (string, error)

// personalWait 是补一段说明最多等多久：等不到就不补（照常提供工具，只是少了这个人的信息）。
const personalWait = 2 * time.Second

// toolCaller 执行一个工具调用（进程内的服务要额外经元数据带上说话人等）。
type toolCaller interface {
	call(ctx context.Context, name string, arguments map[string]any) (string, error)
}

// NewToolbox 建进程内的工具服务（内置工具），汇总工具清单。起不来、或者工具重名，就失败。ctx 是服务端的运行期。
func NewToolbox(ctx context.Context, logger *slog.Logger, builtins ...Builtin) (*Toolbox, error) {
	box := &Toolbox{logger: logger, callers: map[string]toolCaller{}, confirmed: map[string]bool{}, readOnly: map[string]bool{},
		schemas: map[string]*toolschema.Parameters{}, personal: map[string]Personalizer{}, offered: map[string]func(string) bool{}}
	builtin, err := startBuiltinServer(ctx, builtins, logger)
	if err != nil {
		return nil, err
	}
	box.addCloser(builtin.MCPServer.Close)
	if err := box.add(builtin.MCPServer, builtin); err != nil {
		box.Close()
		return nil, err
	}
	return box, nil
}

// addCloser 登记关停时要断开的连接。
func (b *Toolbox) addCloser(closer func() error) {
	b.mu.Lock()
	b.closers = append(b.closers, closer)
	b.mu.Unlock()
}

// add 把一个服务的工具加进清单。和已有的重名就报错、一个都不加（模型看到两个同名工具，调用哪个说不清）。
func (b *Toolbox) add(server *MCPServer, caller toolCaller) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var added []*mcp.Tool
	for _, tool := range server.tools {
		if _, taken := b.callers[tool.Name]; taken {
			return fmt.Errorf("工具重名：%s（%s 里又有一个）", tool.Name, server.name)
		}
		added = append(added, tool)
	}
	specs, schemas := make([]brain.ToolSpec, 0, len(added)), make(map[string]*toolschema.Parameters, len(added))
	for _, tool := range added {
		parameters, resolved, err := ToolParameters(tool)
		if err != nil {
			return fmt.Errorf("%s 的工具 %s：%w", server.name, tool.Name, err)
		}
		schemas[tool.Name] = resolved
		sometimes := tool.Meta[metaConfirms] == confirmsSometimes // 要不要问在动手之前判断
		specs = append(specs, brain.ToolSpec{Name: tool.Name, Title: ToolTitle(tool), Description: tool.Description, Parameters: parameters,
			ReadOnly: MarkedReadOnly(tool.Annotations), RequiresConfirmation: !sometimes && RequiresConfirmation(tool.Annotations),
			MayRequireConfirmation: sometimes,
			Outside:                outsideContentOf(tool), Timeout: timeoutOf(tool)})
	}
	for _, spec := range specs { // 全部校验过才加：不留下加了一半的服务
		b.specs = append(b.specs, spec)
		b.schemas[spec.Name] = schemas[spec.Name]
		b.callers[spec.Name] = caller
		b.confirmed[spec.Name], b.readOnly[spec.Name] = spec.RequiresConfirmation, spec.ReadOnly
	}
	return nil
}

// ToolParameters 是一个 MCP 工具的参数定义：交给模型的 JSON Schema，和解析好、执行前校验用的那份。
func ToolParameters(tool *mcp.Tool) (json.RawMessage, *toolschema.Parameters, error) {
	parameters, err := json.Marshal(tool.InputSchema)
	if err != nil {
		return nil, nil, fmt.Errorf("参数格式有误: %w", err)
	}
	resolved, err := toolschema.ParseParameters(parameters)
	if err != nil {
		return nil, nil, err
	}
	return parameters, resolved, nil
}

// MarkedReadOnly 判断服务把这个工具标成了只读。
func MarkedReadOnly(annotations *mcp.ToolAnnotations) bool {
	return annotations != nil && annotations.ReadOnlyHint
}

// RequiresConfirmation 按 MCP 规范解读标注：只读的不需要；非只读时 destructiveHint 缺省视为 true（规范的默认值）。
func RequiresConfirmation(annotations *mcp.ToolAnnotations) bool {
	if annotations == nil {
		return true
	}
	if annotations.ReadOnlyHint {
		return false
	}
	return annotations.DestructiveHint == nil || *annotations.DestructiveHint
}

// Specs 返回大家都有的工具（共用的说明）：只给一部分人的不在里面。
func (b *Toolbox) Specs() []brain.ToolSpec {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return slices.DeleteFunc(slices.Clone(b.specs), func(spec brain.ToolSpec) bool { return b.offered[spec.Name] != nil })
}

// AllSpecs 返回全部工具，只给一部分人的也在里面（查重名、对照文档用）。
func (b *Toolbox) AllSpecs() []brain.ToolSpec {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return slices.Clone(b.specs)
}

// OfferOnlyTo 让这个工具只给 to 说行的人（而且这一轮认出是本人）：别人那里没有它，系统提示词里也不介绍。装配时、开始服务之前调用。
// 执行的一方照样要自己核对。没有这个工具时报错。
func (b *Toolbox) OfferOnlyTo(tool string, to func(person string) bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.callers[tool]; !ok {
		return fmt.Errorf("没有叫 %s 的工具", tool)
	}
	b.offered[tool] = to
	for i := range b.specs {
		b.specs[i].OwnerOnly = b.specs[i].OwnerOnly || b.specs[i].Name == tool
	}
	return nil
}

// Personalize 让 tool 的说明按人补一段（describe）。没有这个工具时报错。
func (b *Toolbox) Personalize(tool string, describe Personalizer) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.callers[tool]; !ok {
		return fmt.Errorf("没有叫 %s 的工具，补不了说明", tool)
	}
	b.personal[tool] = describe
	return nil
}

// SpecsFor 实现 brain.PersonalTools：这个人看到的工具，要按人补的说明接上他的那一段（名字、参数、要不要确认都不变）。
// 补不出来（出错、超时）的照共用的说明给，记日志。
func (b *Toolbox) SpecsFor(person string) []brain.ToolSpec {
	specs := b.AllSpecs()
	b.mu.RLock()
	personal, offered := maps.Clone(b.personal), maps.Clone(b.offered)
	b.mu.RUnlock()
	specs = slices.DeleteFunc(specs, func(spec brain.ToolSpec) bool { to := offered[spec.Name]; return to != nil && !to(person) })
	for i, spec := range specs {
		describe := personal[spec.Name]
		if describe == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), personalWait)
		extra, err := describe(ctx, person)
		cancel()
		if err != nil {
			b.logger.Warn("按人补工具说明出错：照共用的说明给", "tool", spec.Name, "err", err)
			continue
		}
		if extra != "" {
			specs[i].Description += extra
		}
	}
	return specs
}

// Call 执行一次调用。不是只读的工具，ctx 里没认出是本人（brain.WithVoiceVerified）就不执行、交回 brain.ErrOwnerOnly：
// 守在这一处，新加的工具自动算进来。参数先按工具的定义校验，不对就交回 brain.ErrInvalidArguments、不执行。
// 会破坏的工具要 ctx 里带着主人对它的确认（brain.WithConfirmation），没有就不执行、交回
// brain.ErrNotConfirmed：不管调用来自哪个入口（会话、以后的手机入口、后台代理），都要先问过主人。
func (b *Toolbox) Call(ctx context.Context, call brain.ToolCall) (string, error) {
	b.mu.RLock()
	caller, ok := b.callers[call.Name]
	schema, confirmed, readOnly, offered := b.schemas[call.Name], b.confirmed[call.Name], b.readOnly[call.Name], b.offered[call.Name]
	b.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("没有叫 %s 的工具", call.Name)
	}
	if offered != nil && (!brain.VoiceVerifiedFrom(ctx) || !offered(brain.SpeakerFrom(ctx))) {
		b.logger.Info("这个工具不给他用：不做", "tool", call.Name)
		return "", brain.ErrOwnerOnly
	}
	if !readOnly && !brain.VoiceVerifiedFrom(ctx) {
		b.logger.Info("没认出是本人：不做", "tool", call.Name)
		return "", brain.ErrOwnerOnly
	}
	if err := CheckArguments(schema, call); err != nil {
		return "", err
	}
	if confirmed {
		if _, err := brain.RequireConfirmation(ctx, call.Name, ""); err != nil {
			return "", err
		}
	}
	made := &changesMade{}
	result, err := caller.call(changes.Observe(ctx, made.add), call.Name, call.Arguments)
	made.show(ctx) // 出错的也看：做到一半才出错的，已经改了的照样有卡片
	return result, err
}

// changesMade 收一次调用里记下的改动，做完以后各出一张卡片。
type changesMade struct {
	mu   sync.Mutex
	list []changes.Change
}

// add 收一条；撤掉的是这次调用自己刚做的（定提醒没挂上，把日程撤干净）时，两条都不算。
func (m *changesMade) add(change changes.Change) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if undone := slices.IndexFunc(m.list, func(made changes.Change) bool { return change.Undoes != "" && made.ID == change.Undoes }); undone >= 0 {
		m.list = slices.Delete(m.list, undone, undone+1)
		return
	}
	m.list = append(m.list, change)
}

func (m *changesMade) show(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, change := range m.list {
		brain.ShowCard(ctx, brain.Card{Kind: brain.CardChange, Change: brain.ChangeRef{ID: change.ID, Kind: string(change.Kind), Action: string(change.Action)}})
	}
}

// CheckArguments 按工具的参数定义校验这次调用的参数；不对的交回 brain.ErrInvalidArguments。
func CheckArguments(schema *toolschema.Parameters, call brain.ToolCall) error {
	if err := schema.CheckArguments(call.Arguments); err != nil {
		return brain.InvalidArguments(fmt.Errorf("参数不符合 %s 的定义：%w", call.Name, err))
	}
	return nil
}

// Close 断开所有工具服务。
func (b *Toolbox) Close() {
	b.mu.Lock()
	closers := b.closers
	b.closers = nil
	b.mu.Unlock()
	for _, closer := range closers {
		_ = closer()
	}
}

// ToolTitle 是 MCP 服务给这个工具声明的、给人看的名字（tool.title，旧的写在 annotations.title）；没有时为空。
func ToolTitle(tool *mcp.Tool) string {
	if tool.Title != "" {
		return tool.Title
	}
	if tool.Annotations != nil {
		return tool.Annotations.Title
	}
	return ""
}
