package connectors

import (
	"net/http"

	"github.com/bukahou/haro/internal/publicnet"
)

// maxResponseBytes 是连接器的服务一次回答最多多大（按解压之后算）。平常的工具结果几十 KB；定值。
const maxResponseBytes = 8 << 20

// errResponseTooLarge 是对方的回答超过 maxResponseBytes。
var errResponseTooLarge = publicnet.ErrTooLarge

// limitResponses 返回一个每次回答都有大小上限的客户端（不改原来的）。
func limitResponses(client *http.Client) *http.Client {
	return publicnet.LimitResponses(client, maxResponseBytes)
}
