package appserver

import (
	"net/http"

	"github.com/getkin/kin-openapi/openapi3"
)

// loginGate 在按契约校验请求之前先验令牌：校验库遇到「没登录」不马上返回，会先把整个请求体解析、逐条校验完，
// 所以没登录的请求要在这里就挡住、不读请求体。哪些接口要登录仍只在契约里写一处（security），这里从契约取。
type loginGate struct {
	server  *Server
	routes  *http.ServeMux  // 契约里的每个接口
	secured map[string]bool // 要登录的（按路由的写法）
	closing map[string]bool // 正在注销的账号也能用的（契约里标了 x-allowed-while-closing）
}

func newLoginGate(spec *openapi3.T, server *Server) loginGate {
	gate := loginGate{server: server, routes: http.NewServeMux(), secured: map[string]bool{}, closing: map[string]bool{}}
	for path, item := range spec.Paths.Map() {
		for method, operation := range item.Operations() {
			pattern := method + " " + path
			gate.routes.Handle(pattern, http.NotFoundHandler())
			requirements := &spec.Security
			if operation.Security != nil {
				requirements = operation.Security
			}
			gate.secured[pattern] = len(*requirements) > 0
			gate.closing[pattern], _ = operation.Extensions["x-allowed-while-closing"].(bool)
		}
	}
	return gate
}

// wrap 对要登录的接口先验令牌，没过就回 401；验过的账号放进 caller，按契约校验时不再验一次（见 authenticate）。
// 契约里没有的路径照旧往下走（回 404）。
func (g loginGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := g.routes.Handler(r); g.secured[pattern] {
			account, ok := g.server.bearerOf(w, r, g.closing[pattern])
			if !ok {
				return
			}
			if holder, _ := r.Context().Value(callerKey{}).(*caller); holder != nil {
				holder.account, holder.checked = account, true
			}
		}
		next.ServeHTTP(w, r)
	})
}
