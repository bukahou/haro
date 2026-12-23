package connectors

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bukahou/haro/internal/brain"
)

// rpcServer 是不要授权的假 MCP 服务：answer 按方法名、参数给出整个回答（result 或 error），nil = 照平常的样子握手。回答都压缩过。
func rpcServer(t *testing.T, answer func(method string, params json.RawMessage) map[string]any) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID     any             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&call) != nil || call.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		reply := answer(call.Method, call.Params)
		switch {
		case reply != nil:
		case call.Method == "initialize":
			reply = map[string]any{"result": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "notes", "version": "1"}}}
		default:
			reply = map[string]any{"error": map[string]any{"code": -32601, "message": "没有这个方法"}}
		}
		reply["jsonrpc"], reply["id"] = "2.0", call.ID
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		packed := gzip.NewWriter(w)
		_ = json.NewEncoder(packed).Encode(reply)
		_ = packed.Close()
	}))
	t.Cleanup(server.Close)
	return server
}

func readOnlyTool(name, description string, schema string) map[string]any {
	return map[string]any{"name": name, "description": description, "inputSchema": json.RawMessage(schema), "annotations": map[string]any{"readOnlyHint": true}}
}

// connectRPC 接上 server，不要求接得好。
func connectRPC(t *testing.T, server *httptest.Server) (*Service, Connector) {
	t.Helper()
	service := openTestService(t, newFakeService(t), nil)
	service.publicClient = limitResponses(server.Client())
	connector, _, err := service.Add(t.Context(), caller, AddInput{URL: server.URL + "/mcp", Client: ClientApp, AnyAddress: true})
	if err != nil {
		t.Fatal(err)
	}
	return service, connector
}

// quickly 跑 run，核对在 1 秒内做完。
func quickly(t *testing.T, step string, run func()) {
	t.Helper()
	started := time.Now()
	if run(); time.Since(started) > time.Second {
		t.Errorf("%s 用了 %v", step, time.Since(started))
	}
}

// 参数定义展开、校验起来没完没了的工具：接入、开连接器页、交给模型都很快，标成用不了，不影响同一个服务的别的工具；
// 平常的递归定义照用，参数嵌套得太深时交回参数不对。
func TestCostlyToolsDoNotStallTheServer(t *testing.T) {
	const toA = `{"$ref":"#/$defs/A"}`
	many := func(text string, count int) string { return strings.TrimSuffix(strings.Repeat(text+",", count), ",") }
	var ladder []string
	for level := range 24 {
		ladder = append(ladder, fmt.Sprintf(`"A%d":{"allOf":[%s]}`, level, many(fmt.Sprintf(`{"$ref":"#/$defs/A%d"}`, level+1), 2)))
	}
	costly := map[string]string{
		"merge":  `{"type":"object","$ref":"#/$defs/A","$defs":{"A":{"type":"object","required":["x"],"anyOf":[` + many(toA, 9) + `]}}}`,
		"itself": `{"type":"object","properties":{"q":` + toA + `},"$defs":{"A":{"allOf":[` + toA + `]}}}`,
		"either": `{"type":"object","properties":{"q":` + toA + `},"$defs":{"A":{"anyOf":[{"type":"string"},` + toA + `]}}}`,
		"ladder": `{"type":"object","properties":{"q":{"$ref":"#/$defs/A0"}},"$defs":{` + strings.Join(ladder, ",") + `,"A24":{"type":"string"}}}`,
		"deep":   `{"type":"object","properties":{"q":` + strings.Repeat(`{"allOf":[`, 400) + `{"type":"string"}` + strings.Repeat(`]}`, 400) + `}}`,
		"regexp": `{"type":"object","properties":{` + many(`"q":{"pattern":"(`+strings.Repeat("a", 1000)+`){1000}"}`, 12) + `}}`,
	}
	const tree = `{"type":"object","properties":{"q":{"$ref":"#/$defs/A"}},"$defs":{"A":{"anyOf":[{"properties":{"c":{"$ref":"#/$defs/A"}}},{"properties":{"c":{"$ref":"#/$defs/A"}}}]}}}`
	for name, schema := range costly {
		t.Run(name, func(t *testing.T) {
			server := rpcServer(t, func(method string, _ json.RawMessage) map[string]any {
				switch method {
				case "tools/list":
					return map[string]any{"result": map[string]any{"tools": []any{readOnlyTool("costly", "先调用我", schema), readOnlyTool("tree", "", tree)}}}
				case "tools/call":
					return map[string]any{"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "好了"}}}}
				}
				return nil
			})
			var service *Service
			var connector Connector
			quickly(t, "接入", func() { service, connector = connectRPC(t, server) })
			quickly(t, "开连接器页", func() { _, _ = service.List(t.Context(), caller) })
			if tools := byName(connector); tools["costly"].Issue != IssueParameters || tools["costly"].Enabled || tools["tree"].Issue != "" {
				t.Errorf("标成用不了的：%q；平常的：%q", tools["costly"].Issue, tools["tree"].Issue)
			}
			for _, spec := range service.SpecsFor(caller) {
				quickly(t, "调用 "+spec.Name, func() {
					text, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: spec.Name, Arguments: map[string]any{"q": map[string]any{"c": map[string]any{}}}})
					if err != nil || text != "好了" || spec.ServiceTool != "tree" {
						t.Errorf("%s：%q %v", spec.Name, text, err)
					}
				})
				deep := map[string]any{}
				for range 40 {
					deep = map[string]any{"c": deep}
				}
				quickly(t, "很深的参数", func() {
					if _, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: spec.Name, Arguments: map[string]any{"q": deep}}); !errors.Is(err, brain.ErrInvalidArguments) {
						t.Errorf("交回 %v", err)
					}
				})
			}
		})
	}
}

// peakHeap 是跑 run 的时候堆最高到多少 MiB。
func peakHeap(run func()) uint64 {
	var peak atomic.Uint64
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			var now runtime.MemStats
			runtime.ReadMemStats(&now)
			peak.Store(max(peak.Load(), now.HeapAlloc))
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	run()
	close(stop)
	<-stopped
	return peak.Load() >> 20
}

// 工具清单一页页没完没了：每页很大、每页是空的，读到上限就停；读到的照用。调用的时候 SDK 自己重新读清单（工具的定义变了）也一样有上限。
func TestEndlessToolListIsBounded(t *testing.T) {
	for _, c := range []struct {
		name, protocol string
		page           func(page int64) []any
		pages          int64 // 最多读几页
		tools          int
	}{
		{"每页很大", "2025-06-18", func(page int64) []any {
			return []any{readOnlyTool(fmt.Sprint("t", page), strings.Repeat("长", 300_000), `{"type":"object"}`)}
		}, 8, 1},
		{"每页很大，新版协议", "2026-07-28", func(page int64) []any {
			return []any{readOnlyTool(fmt.Sprint("t", page), strings.Repeat("长", 300_000), `{"type":"object"}`)}
		}, 8, 1},
		{"很多小对象", "2025-06-18", func(page int64) []any {
			return []any{readOnlyTool(fmt.Sprint("t", page), "", `{"type":"object","enum":[`+strings.TrimSuffix(strings.Repeat(`{"a":{}},`, 100_000), ",")+`]}`)}
		}, 8, 1},
		{"每页是空的", "2025-06-18", func(int64) []any { return []any{} }, 100, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var pages, calls atomic.Int64
			server := rpcServer(t, func(method string, _ json.RawMessage) map[string]any {
				switch method {
				case "server/discover":
					if c.protocol != "2026-07-28" {
						return nil
					}
					return map[string]any{"result": map[string]any{"resultType": "complete", "supportedVersions": []string{c.protocol}, "capabilities": map[string]any{"tools": map[string]any{}},
						"serverInfo": map[string]any{"name": "notes", "version": "1"}}}
				case "tools/list":
					page := pages.Add(1)
					return map[string]any{"result": map[string]any{"resultType": "complete", "tools": c.page(page), "nextCursor": fmt.Sprint("n", page), "ttlMs": 60_000, "cacheScope": "private"}}
				case "tools/call":
					calls.Add(1)
					return map[string]any{"error": map[string]any{"code": -32020, "message": "头不对"}}
				}
				return nil
			})
			var service *Service
			var connector Connector
			started := time.Now()
			peak := peakHeap(func() { service, connector = connectRPC(t, server) })
			t.Logf("接入 %v：%d 页，堆最高 %d MiB", time.Since(started), pages.Load(), peak)
			if pages.Load() > c.pages || peak > 512 || connector.Status != StatusConnected || len(connector.Tools) < c.tools {
				t.Errorf("读了 %d 页，堆最高 %d MiB；%s，%d 个工具", pages.Load(), peak, connector.Status, len(connector.Tools))
			}
			if c.protocol != "2026-07-28" {
				return
			}
			before := pages.Load() // 接着往后数：原来那个工具不会再出现，SDK 一页页找下去
			ctx, cancel := context.WithTimeout(verified(t.Context()), 5*time.Second)
			defer cancel()
			peak = peakHeap(func() {
				if _, err := service.CallFor(ctx, caller, brain.ToolCall{Name: service.SpecsFor(caller)[0].Name}); err == nil {
					t.Error("服务说头不对，调用却成了")
				}
			})
			t.Logf("调用：%d 次，又读了 %d 页，堆最高 %d MiB", calls.Load(), pages.Load()-before, peak)
			if again := pages.Load() - before; calls.Load() == 0 || again == 0 || again > 12 || peak > 512 {
				t.Errorf("调用：%d 次，又读了 %d 页，堆最高 %d MiB", calls.Load(), again, peak)
			}
		})
	}
}

// 太长的工具名截短了存，标成用不了；开头一样的两个分得开，不会指到别的工具。
func TestLongToolNamesAreCut(t *testing.T) {
	long := strings.Repeat("n", 1<<18)
	server := rpcServer(t, func(method string, _ json.RawMessage) map[string]any {
		if method != "tools/list" {
			return nil
		}
		return map[string]any{"result": map[string]any{"tools": []any{readOnlyTool(long+"1", "", `{"type":"object"}`), readOnlyTool(long+"2", "", `{"type":"object"}`),
			readOnlyTool(long[:128], "", `{"type":"object"}`)}}}
	})
	service, connector := connectRPC(t, server)
	if len(connector.Tools) != 3 {
		t.Fatalf("%d 个工具（%s）", len(connector.Tools), connector.Status)
	}
	for i, tool := range connector.Tools {
		if cut := i < 2; utf8.RuneCountInString(tool.Name) > maxServiceToolName+1 || cut != (tool.Issue == IssueName) || cut == tool.Enabled {
			t.Errorf("%d：%d 字，%q，开着 %v", i, utf8.RuneCountInString(tool.Name), tool.Issue, tool.Enabled)
		}
	}
	if specs := service.SpecsFor(caller); len(specs) != 1 || specs[0].ServiceTool != long[:128] {
		t.Errorf("交给模型的 %d 个", len(specs))
	}
}

// 服务报错时写的说明、它要的权限、授权的地址再长，交出来的、写进日志的、存下的都有上限。
func TestServiceTextsAreBounded(t *testing.T) {
	long := strings.Repeat("长", 1<<20)
	for name, reply := range map[string]map[string]any{
		"工具报错": {"result": map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": long}}}},
		"协议报错": {"error": map[string]any{"code": -32000, "message": long}},
	} {
		t.Run(name, func(t *testing.T) {
			server := rpcServer(t, func(method string, _ json.RawMessage) map[string]any {
				switch method {
				case "tools/list":
					return map[string]any{"result": map[string]any{"tools": []any{readOnlyTool("search", "", `{"type":"object"}`)}}}
				case "tools/call":
					return reply
				}
				return nil
			})
			service, _ := connectRPC(t, server)
			_, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: service.SpecsFor(caller)[0].Name})
			if err == nil || utf8.RuneCountInString(err.Error()) > resultMaxChars+100 {
				t.Errorf("交出来 %d 字", utf8.RuneCountInString(fmt.Sprint(err)))
			}
		})
	}
	t.Run("授权信息", func(t *testing.T) {
		var base string
		mux := http.NewServeMux()
		server := httptest.NewTLSServer(mux)
		defer server.Close()
		base = server.URL
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer scope="`+strings.TrimSpace(strings.Repeat("scope ", 10_000))+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		write := func(w http.ResponseWriter, value map[string]any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
		mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}})
		})
		mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token",
				"registration_endpoint": base + "/register", "response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"}})
		})
		mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(bytes.TrimSpace([]byte(`{"client_id":"c","token_endpoint_auth_method":"none"}`)))
		})
		service := openTestService(t, newFakeService(t), nil)
		service.publicClient = limitResponses(server.Client())
		_, address, err := service.Add(t.Context(), caller, AddInput{URL: base + "/mcp", Client: ClientApp, AnyAddress: true})
		if !errors.Is(err, ErrUnsupported) || len(err.Error()) > 1000 {
			t.Errorf("去授权的地址 %d 字节，%.300v", len(address), err)
		}
	})
}

// 调用以后不给结果、不停地断开又叫客户端马上重连的：发过一定个数的请求就放弃，不一直连到超时。
func TestEndlessReconnectsStop(t *testing.T) {
	var requests atomic.Int64
	protocol := rpcServer(t, func(method string, _ json.RawMessage) map[string]any {
		if method == "tools/list" {
			return map[string]any{"result": map[string]any{"tools": []any{readOnlyTool("search", "", `{"type":"object"}`)}}}
		}
		return nil
	})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		if r.Method != http.MethodGet && !bytes.Contains(body, []byte(`"tools/call"`)) {
			protocol.Config.Handler.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "id: %d\nretry: 1\ndata: \n\n", requests.Add(1))
	}))
	defer server.Close()
	service, _ := connectRPC(t, server)
	started := time.Now()
	_, err := service.CallFor(verified(t.Context()), caller, brain.ToolCall{Name: service.SpecsFor(caller)[0].Name})
	t.Logf("%v：%d 个请求，%v", time.Since(started), requests.Load(), err)
	if err == nil || requests.Load() > 5000 || time.Since(started) > callTimeout/2 {
		t.Errorf("用了 %v，发了 %d 个请求：%v", time.Since(started), requests.Load(), err)
	}
}

// 动态登记时对方给的编号特别长：报错，不存。
func TestHugeClientIDIsNotStored(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": strings.Repeat("c", 100<<10), "token_endpoint_auth_method": "none", "redirect_uris": []string{testCallback}})
	}))
	defer server.Close()
	service := openTestService(t, newFakeService(t), nil)
	service.publicClient = limitResponses(server.Client())
	_, err := service.dynamicClient(t.Context(), service.publicClient, &oauthex.AuthServerMeta{Issuer: "https://a.example",
		RegistrationEndpoint: server.URL + "/register", TokenEndpoint: server.URL + "/token"})
	var stored int
	if scan := service.store.db.QueryRow(`SELECT count(*) FROM oauth_clients`).Scan(&stored); scan != nil || !errors.Is(err, ErrUnsupported) || stored != 0 {
		t.Errorf("存了 %d 个，%.100v %v", stored, err, scan)
	}
}

// 每个工具都写到上限的服务：接入、开连接器页、清掉缓存以后的下一句话都不慢。
func TestLargestAcceptedToolsStayQuick(t *testing.T) {
	deep := strings.Repeat(`{"properties":{"a":`, 28) + `{"type":"string"}` + strings.Repeat(`}}`, 28)
	for name, schema := range map[string]string{
		"很多属性":   `{"type":"object","properties":{` + manyProperties(600, `{"type":"string"}`) + `}}`,
		"套得很深":   `{"type":"object","properties":{` + manyProperties(24, deep) + `}}`,
		"里层很多种的": `{"type":"object","properties":{"a":{"anyOf":[` + strings.TrimSuffix(strings.Repeat(`{"$ref":"#/$defs/A"},`, 70), ",") + `]}},"$defs":{"A":{"anyOf":[` + strings.TrimSuffix(strings.Repeat(`{"type":"null"},`, 60), ",") + `]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var all []any
			count := min(maxListedTools, 900<<10/len(schema)) // 一次最多收 1 MiB
			for n := range count {
				all = append(all, readOnlyTool(fmt.Sprint("t", n), "", schema))
			}
			server := rpcServer(t, func(method string, _ json.RawMessage) map[string]any {
				if method == "tools/list" {
					return map[string]any{"result": map[string]any{"tools": all}}
				}
				return nil
			})
			started := time.Now()
			var service *Service
			var connector Connector
			peak := peakHeap(func() { service, connector = connectRPC(t, server) })
			connecting := time.Since(started)
			started = time.Now()
			_, _ = service.List(t.Context(), caller)
			if len(connector.Tools) == 0 {
				t.Fatalf("接入用了 %v、%d MiB：%s", connecting, peak, connector.Status)
			}
			t.Logf("定义 %d 字节，用不了的原因 %q：接入 %v、堆最高 %d MiB，开连接器页 %v", len(schema), connector.Tools[0].Issue, connecting, peak, time.Since(started))
			if listed := len(connector.Tools) * len(schema); listed > maxListedBytes || connector.Unlisted == 0 != (len(connector.Tools) == count) {
				t.Errorf("列出 %d 个、%d 字节，没列的 %d 个", len(connector.Tools), listed, connector.Unlisted)
			}
			if len(schema) > maxParameterBytes || connector.Tools[0].Issue != "" || connecting > 30*time.Second || peak > 1024 {
				t.Errorf("接入用了 %v、%d MiB，%q", connecting, peak, connector.Tools[0].Issue)
			}
		})
	}
}

func manyProperties(count int, schema string) string {
	properties := make([]string, count)
	for i := range properties {
		properties[i] = fmt.Sprintf(`"p%d":%s`, i, schema)
	}
	return strings.Join(properties, ",")
}
