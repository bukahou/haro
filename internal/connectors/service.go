package connectors

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/bukahou/haro/internal/fieldissue"
	"github.com/bukahou/haro/internal/publicnet"
	"github.com/bukahou/haro/internal/sealing"
)

// Options 是连接器要的设置（凭证只来自配置）。
type Options struct {
	DB  string // 库文件；空 = 只在内存里（测试）
	Key []byte // 加密授权的密钥（sealing.KeySize 字节）
	// CallbackURL 是授权完回来的地址（公网上 App 接口的回调）；ClientMetadataURL 是 haro 公开的客户端身份
	// （Client ID Metadata Document）的地址：不是 https 时不用这种方式
	CallbackURL       string
	ClientMetadataURL string
	ClientURI         string                 // haro 的主页（给对方的同意页显示）；可以为空
	Credentials       map[string]Credentials // 常用服务事先登记的客户端（按 Preset.Key）；没配的常用服务不能添加
	// Client 是连常用服务用的 HTTP 客户端（地址写在代码里）；nil = http.DefaultClient。主人自己填的地址另用只连公网的客户端
	Client *http.Client
	// Reserved 是自带工具的名字：连接器的工具名不能和它们撞
	Reserved []string
	// Sending：向常用服务多申请「替主人发」的权限（Preset.Sending）。关着时和以前一样只读：对方的后台还没登记这个权限时，带着它去接入会被拦下来
	Sending bool
	Logger  *slog.Logger
	Now     func() time.Time // 测试用；nil = time.Now
}

// Service 是连接器的门面：接口（appserver）、大脑（brain.ConnectorTools）、删账号都经它。
type Service struct {
	store        *store
	sealer       *sealing.Sealer
	credentials  map[string]Credentials
	callbackURL  string
	metadataURL  string // 空 = 不用 Client ID Metadata Document
	clientURI    string
	presetClient *http.Client
	publicClient *http.Client
	reserved     map[string]bool
	sendingOn    bool
	logger       *slog.Logger
	now          func() time.Time
	live         *livePool
	registering  singleflight.Group // 正在动态登记的（按授权服务器）
	// withdrawing：收回授权、请对方作废的时候写锁；发出去同意的地址、换令牌到存好的时候读锁（见 withdraw.go）
	withdrawing sync.RWMutex

	mu      sync.Mutex
	offered map[string][]offeredTool // 人 → 交给大脑的工具（缓存）
	changes map[string]int           // 人 → 连接器变过几次（读清单期间变了的，读到的不缓存）
	// notAccepted：模型服务不收带着他自己接的服务的工具的请求（连接器有变化时清掉）
	notAccepted map[string]bool
}

// Open 打开连接器的库、接好加密。ctx 是服务端的运行期：闲置的会话在后台断开，随它结束。
func Open(ctx context.Context, opts Options) (*Service, error) {
	sealer, err := sealing.NewSealer(opts.Key)
	if err != nil {
		return nil, err
	}
	if opts.CallbackURL == "" {
		return nil, errors.New("连接器要有授权完回来的地址")
	}
	store, err := openStore(ctx, opts.DB)
	if err != nil {
		return nil, err
	}
	service := &Service{store: store, sealer: sealer, credentials: map[string]Credentials{}, callbackURL: opts.CallbackURL,
		clientURI: opts.ClientURI, presetClient: opts.Client, publicClient: limitResponses(publicnet.NewClient()), reserved: map[string]bool{},
		logger: opts.Logger, now: opts.Now, live: newLivePool(), offered: map[string][]offeredTool{}, changes: map[string]int{},
		notAccepted: map[string]bool{}, sendingOn: opts.Sending}
	if strings.HasPrefix(opts.ClientMetadataURL, "https://") {
		service.metadataURL = opts.ClientMetadataURL
	}
	for key, credentials := range opts.Credentials {
		if credentials.ClientID != "" {
			service.credentials[key] = credentials
		}
	}
	for _, name := range opts.Reserved {
		service.reserved[name] = true
	}
	if service.presetClient == nil {
		service.presetClient = http.DefaultClient
	}
	service.presetClient = limitResponses(service.presetClient)
	if service.logger == nil {
		service.logger = slog.Default()
	}
	if service.now == nil {
		service.now = time.Now
	}
	go service.watchIdle(ctx)
	return service, nil
}

// Close 断开所有会话、存好还没存下的令牌、关库。
func (s *Service) Close() error {
	s.live.closeAll()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.live.flush(ctx)
	return s.store.close()
}

// clientFor 是连这个连接器的服务用的 HTTP 客户端：常用服务用平常的，主人填的地址只许连公网。
func (s *Service) clientFor(connector Connector) *http.Client {
	if connector.Preset != "" {
		return s.presetClient
	}
	return s.publicClient
}

// PresetState 是一个常用服务对这个人的情况。
type PresetState struct {
	Preset
	Available bool // 服务端配了它的客户端
	Added     bool // 这个人已经加了
}

// Presets 是常用服务对这个人的情况（按 Presets 的顺序）。
func (s *Service) Presets(ctx context.Context, person string) ([]PresetState, error) {
	states := make([]PresetState, 0, len(Presets))
	for _, preset := range Presets {
		added, err := s.store.exists(ctx, person, preset.URL)
		if err != nil {
			return nil, err
		}
		_, available := s.credentials[preset.Key]
		states = append(states, PresetState{Preset: preset, Available: available, Added: added})
	}
	return states, nil
}

// List 是这个人的连接器（先加的在前）。
func (s *Service) List(ctx context.Context, person string) ([]Connector, error) {
	return s.shaped(ctx, person)
}

// one 是这个人的一个连接器（工具算好了交给模型的样子：一共能给多少个要连着别的连接器一起算）。
func (s *Service) one(ctx context.Context, person, id string) (Connector, error) {
	connectors, err := s.shaped(ctx, person)
	if err != nil {
		return Connector{}, err
	}
	index := slices.IndexFunc(connectors, func(connector Connector) bool { return connector.ID == id })
	if index < 0 {
		return Connector{}, ErrNotFound
	}
	return connectors[index], nil
}

// AddInput 是添加一个连接器：Preset、URL 正好给一个。
type AddInput struct {
	Preset string
	URL    string
	Client Client
	// AnyAddress：这个账号能不能自己填地址接服务（管理员）；不能的只能用列出来的常用服务
	AnyAddress bool
}

// Add 给这个人加一个连接器：要授权的返回去对方那里同意的地址（连接器是「还没同意完」）；不要授权的直接连上、读出工具。
func (s *Service) Add(ctx context.Context, person string, input AddInput) (Connector, string, error) {
	if (input.Preset == "") == (input.URL == "") {
		return Connector{}, "", fieldissue.InBody(ErrInvalid, "exactly_one", map[string]string{"other": "url"},
			"preset、url 正好给一个", "preset")
	}
	if input.URL != "" && !input.AnyAddress {
		return Connector{}, "", ErrAddressNotAllowed
	}
	connector := Connector{Person: person, Status: StatusPending, CreatedAt: s.now().UTC().Truncate(time.Second)}
	connector.UpdatedAt = connector.CreatedAt
	var preset Preset
	if input.Preset != "" {
		found, ok := PresetOf(input.Preset)
		if !ok {
			keys := make([]string, 0, len(Presets))
			for _, preset := range Presets {
				keys = append(keys, preset.Key)
			}
			return Connector{}, "", fieldissue.InBody(ErrInvalid, "enum", map[string]string{"allowed": strings.Join(keys, ", ")},
				"没有这个常用服务", "preset")
		}
		if _, configured := s.credentials[found.Key]; !configured {
			return Connector{}, "", fmt.Errorf("%w: 服务端没配 %s 的客户端", ErrUnsupported, found.Key)
		}
		preset, connector.Preset, connector.URL, connector.Name = found, found.Key, found.URL, found.Title
	} else {
		normalized, err := serverURL(input.URL)
		if err != nil {
			return Connector{}, "", err
		}
		connector.URL, connector.Name = normalized, hostOf(normalized)
	}
	exists, err := s.store.exists(ctx, person, connector.URL)
	switch {
	case err != nil:
		return Connector{}, "", err
	case exists:
		return Connector{}, "", ErrExists
	}
	if count, err := s.store.count(ctx, person); err != nil {
		return Connector{}, "", err
	} else if count >= MaxPerPerson { // 先看一眼：不用白连一次对方
		return Connector{}, "", ErrFull
	}
	used, err := s.store.prefixes(ctx, person)
	if err != nil {
		return Connector{}, "", err
	}
	connector.prefix = freePrefix(prefixOf(preset, connector.URL), used)
	if connector.ID, err = randomID(); err != nil {
		return Connector{}, "", err
	}
	if connector.auth, err = s.discover(ctx, connector, preset); err != nil {
		return Connector{}, "", err
	}
	if err := s.store.insert(ctx, connector); err != nil {
		return Connector{}, "", err
	}
	defer s.changed(person, connector.ID)
	if !connector.auth.required() {
		if err := s.refreshTools(ctx, connector); err != nil {
			s.logger.Warn("连接器加上了，但连不上服务、读不出工具", "connector", connector.ID, "err", err)
		}
		added, err := s.one(ctx, person, connector.ID)
		return added, "", err
	}
	authorizeURL, err := s.beginFlow(ctx, connector, input.Client)
	if err != nil { // 不留下半个连接器：再点一次会说已经加过了
		return Connector{}, "", errors.Join(err, s.store.remove(context.WithoutCancel(ctx), person, connector.ID))
	}
	s.logger.Info("加了连接器，等主人去对方那里同意", "connector", connector.ID, "person", person, "service", connector.Title(),
		"registration", connector.auth.Registration)
	return connector, authorizeURL, nil
}

// discover 找这个服务要不要授权、去哪里授权、客户端怎么来。出错时遮掉地址里可能带着的密钥（错误要写日志）。
func (s *Service) discover(ctx context.Context, connector Connector, preset Preset) (authorization, error) {
	auth, err := s.findAuthorization(ctx, connector, preset)
	if err == nil && preset.Key == "" {
		if stored, _ := json.Marshal(auth); len(stored) > maxAuthorizationBytes {
			auth, err = authorization{}, fmt.Errorf("%w: 它的授权信息太长（%d 字节）", ErrUnsupported, len(stored))
		}
	}
	return auth, shortenedError(withoutAddress(err, connector.URL), maxLoggedRunes)
}

const (
	// maxAuthorizationBytes 是一个服务的授权信息（端点、权限……）最多多大：平常不到 1 KB，权限特别多的几 KB。它存进库、写进去授权的地址
	maxAuthorizationBytes = 16 << 10
	// maxCredentialBytes 是动态登记时对方给的编号加密钥最多多长：平常几十到几百字节，用 JWT 当编号的几 KB
	maxCredentialBytes = 8 << 10
	// maxLoggedRunes 是写进日志的错误最多多少字（里面有对方写的话）
	maxLoggedRunes = 1000
)

// findAuthorization：常用服务的授权服务器写在代码里、客户端来自配置；
// 填地址的按 MCP 规范去找，客户端按 registerClient 的顺序定。
func (s *Service) findAuthorization(ctx context.Context, connector Connector, preset Preset) (authorization, error) {
	ctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	client := s.clientFor(connector)
	if preset.Key != "" {
		metadata, err := serverMetadata(ctx, client, preset.Issuer)
		if err != nil {
			return authorization{}, err
		}
		auth := fromMetadata(metadata, preset.URL, preset.scopes(s.sendingOn))
		auth.Params, auth.Registration, auth.ClientID = preset.AuthParams, registrationPreset, s.credentials[preset.Key].ClientID
		auth.AuthStyle = clientAuthStyle(metadata.TokenEndpointAuthMethodsSupported)
		return auth, nil
	}
	probed, err := probeServer(ctx, client, connector.URL)
	if err != nil || !probed.needsAuth {
		return authorization{}, err
	}
	resource, err := resourceMetadata(ctx, client, connector.URL, probed.challenges)
	if err != nil {
		return authorization{}, err
	}
	metadata, err := serverMetadata(ctx, client, resource.AuthorizationServers[0])
	if err != nil {
		return authorization{}, err
	}
	auth := fromMetadata(metadata, resource.Resource, requestedScopes(probed.challenges, resource))
	if err := s.registerClient(ctx, client, metadata, &auth); err != nil {
		return authorization{}, err
	}
	return auth, nil
}

// Authorize 重新接入：重新找一遍授权信息（端点、客户端可能变了），返回去对方那里同意的地址。
func (s *Service) Authorize(ctx context.Context, person, id string, client Client) (string, error) {
	connector, err := s.store.connector(ctx, person, id)
	if err != nil {
		return "", err
	}
	preset, _ := PresetOf(connector.Preset)
	if preset.Key != "" {
		if _, configured := s.credentials[preset.Key]; !configured {
			return "", fmt.Errorf("%w: 服务端没配 %s 的客户端", ErrUnsupported, preset.Key)
		}
	}
	auth, err := s.discover(ctx, connector, preset)
	if err != nil {
		return "", err
	}
	if !auth.required() { // 现在不要授权了：直接连
		connector.auth = auth
		if err := s.store.setAuthorization(ctx, id, auth, s.now()); err != nil {
			return "", err
		}
		s.live.forget(id)
		defer s.changed(person, id)
		return "", s.refreshTools(ctx, connector)
	}
	connector.auth = auth // 先跟着这次授权存着，主人同意了才换到连接器上：没同意时原来的授权照旧能用、能刷新
	return s.beginFlow(ctx, connector, client)
}

// SetTools 开关几个工具（名字要是这个连接器的工具）。
func (s *Service) SetTools(ctx context.Context, person, id string, changes map[string]bool) (Connector, error) {
	connector, err := s.store.connector(ctx, person, id)
	if err != nil {
		return Connector{}, err
	}
	index := 0
	for name := range changes {
		if !slices.ContainsFunc(connector.Tools, func(tool Tool) bool { return tool.Name == name }) {
			return Connector{}, fieldissue.InBody(ErrInvalid, "unknown_tool", map[string]string{"name": name}, "这个连接器没有工具 "+name,
				"tools", strconv.Itoa(index), "name")
		}
		index++
	}
	if err := s.store.setTools(ctx, id, changes, s.now()); err != nil {
		return Connector{}, err
	}
	s.changed(person, id)
	return s.one(ctx, person, id)
}

// Remove 断开并删掉一个连接器：马上不能再用、清单里看不到，再请对方作废授权（支持时）。对方没作废成的，加密的令牌和注销时收回的放在一处，
// 接着请直到作废（RetryWithdrawn）。
func (s *Service) Remove(ctx context.Context, person, id string) error {
	connector, err := s.takeBackRemoved(ctx, person, id)
	if err != nil {
		return err
	}
	s.changed(person, id)
	s.logger.Info("删掉了连接器", "connector", id, "person", person, "service", connector.Title())
	if connector.auth.required() {
		revokeCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
		defer cancel()
		if _, err := s.revokeWithdrawn(revokeCtx, person, connector.auth.Issuer); err != nil {
			s.logger.Warn("读收回的授权出错：过一会儿再请对方作废", "connector", id, "err", err)
		}
	}
	return nil
}

// ErasePerson 删掉这个人的全部连接器（彻底删账号时用）：先请对方作废授权（注销时收回了的也最后再请一次；尽力而为，只写日志），再删掉 haro 存的。
func (s *Service) ErasePerson(ctx context.Context, person string) error {
	if _, err := s.Withdraw(ctx, person); err != nil {
		return err
	}
	if err := s.store.erasePerson(ctx, person); err != nil {
		return err
	}
	s.changed(person, "")
	return nil
}

// ClientMetadata 是 haro 公开的客户端身份（Client ID Metadata Document）；不用这种方式时 ok 为 false。
type ClientMetadata struct {
	ClientID, ClientName, ClientURI string
	RedirectURIs                    []string
}

// ClientMetadata 是 haro 公开的客户端身份；不用这种方式（地址不是 https）时 ok 为 false。
func (s *Service) ClientMetadata() (ClientMetadata, bool) {
	if s.metadataURL == "" {
		return ClientMetadata{}, false
	}
	return ClientMetadata{ClientID: s.metadataURL, ClientName: clientName, ClientURI: s.clientURI, RedirectURIs: []string{s.callbackURL}}, true
}

// --- 地址、前缀、编号

// serverURL 检查主人填的地址：https、有主机、不带用户名密码；去掉 # 后面的部分。
func serverURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return "", fieldissue.InBody(ErrInvalid, "https_url", nil, "要是 https 的地址", "url")
	}
	parsed.Fragment, parsed.RawFragment = "", ""
	return parsed.String(), nil
}

func hostOf(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return parsed.Hostname()
}

var prefixUnsafe = regexp.MustCompile(`[^a-z0-9]+`)

// prefixOf 是工具名前缀的候选：常用服务用写好的；填地址的用域名里能认出服务的那一节（mcp.example.com → example）。
func prefixOf(preset Preset, serverURL string) string {
	if preset.ToolPrefix != "" {
		return preset.ToolPrefix
	}
	host := strings.ToLower(hostOf(serverURL))
	if _, err := netip.ParseAddr(host); err == nil { // 直接写 IP 的：认不出是什么服务
		return "mcp"
	}
	labels := strings.Split(host, ".")
	label := labels[0]
	if len(labels) >= 2 {
		label = labels[len(labels)-2]
	}
	label = prefixUnsafe.ReplaceAllString(label, "")
	if label == "" || len(label) > 16 {
		label = "mcp"
	}
	return label
}

// freePrefix 是这个人还没用过的前缀：撞了就在后面加数字。
func freePrefix(candidate string, used map[string]bool) string {
	prefix := candidate
	for n := 2; used[prefix]; n++ {
		prefix = candidate + strconv.Itoa(n)
	}
	return prefix
}

func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
