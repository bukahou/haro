package llm

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"sync"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// cachedPrefixes 记着哪些请求开头刚进过提示词缓存：没开始响应就停下的请求，用量不知道，要估它哪一部分是从缓存读的（价差十几倍，带着一百页的文件时
// 差得很多）。只认两处一定打了断点的：系统提示词末尾、最后一份文件后面；开头有一个字不一样、过了缓存留的时间，就当没进过 —— 宁可多估。
type cachedPrefixes struct {
	mu    sync.Mutex
	until map[prefixKey]time.Time
}

type prefixKey [sha256.Size]byte

// maxCachedPrefixes 是最多记几个：满了先清过期的，还满就全忘掉（忘了只是多估）。定值
const maxCachedPrefixes = 1000

// remember 记下 request 的开头进了缓存，留到 until。
func (c *cachedPrefixes) remember(request brain.ChatRequest, now, until time.Time) {
	var keys []prefixKey // 第一个是系统提示词末尾（或者唯一的一份文件），最后一个是最后一份文件后面；中间的没打断点
	eachPrefix(request, func(_ int, key prefixKey) { keys = append(keys, key) })
	if len(keys) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.until) >= maxCachedPrefixes {
		for key, expires := range c.until {
			if !expires.After(now) {
				delete(c.until, key)
			}
		}
	}
	if c.until == nil || len(c.until) >= maxCachedPrefixes {
		c.until = map[prefixKey]time.Time{}
	}
	c.until[keys[len(keys)-1]] = until
	if request.Messages[0].Role == brain.RoleSystem {
		c.until[keys[0]] = until
	}
}

// cachedTokens 估 request 的开头有多少 token 这时候还在缓存里。
func (c *cachedPrefixes) cachedTokens(request brain.ChatRequest, now time.Time) (tokens int) {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cached := -1
	eachPrefix(request, func(upTo int, key prefixKey) {
		if c.until[key].After(now) {
			cached = upTo
		}
	})
	if cached < 0 {
		return 0
	}
	return estimatedRequestTokens(brain.ChatRequest{Messages: request.Messages[:cached+1], Tools: request.Tools})
}

// eachPrefix 依次交出 request 的每个断点：到第几条消息为止、那一段是什么。工具、许不许调用工具变了，后面的缓存都接不上，所以排在最前面。
func eachPrefix(request brain.ChatRequest, visit func(upTo int, key prefixKey)) {
	digest := sha256.New()
	tools, _ := json.Marshal(request.Tools)
	writePart(digest, tools)
	writePart(digest, []byte{map[bool]byte{true: 1}[request.ForbidToolCalls]})
	last := 0
	for i, message := range request.Messages {
		if len(message.Documents) > 0 {
			last = i
		}
	}
	for i, message := range request.Messages[:min(last+1, len(request.Messages))] {
		calls, _ := json.Marshal(message.ToolCalls)
		for _, part := range [][]byte{[]byte(message.Role), []byte(message.Text), calls, []byte(message.ToolCallID)} {
			writePart(digest, part)
		}
		for _, image := range message.Images {
			writePart(digest, image)
		}
		if message.Replay != nil {
			writePart(digest, message.Replay.Data)
		}
		for _, document := range message.Documents { // 内容不会变，编号就够了
			writePart(digest, []byte(document.ID))
		}
		if i == 0 && message.Role == brain.RoleSystem || len(message.Documents) > 0 {
			visit(i, prefixKey(digest.Sum(nil)))
		}
	}
}

func writePart(digest hash.Hash, part []byte) {
	_, _ = digest.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part)))) // 带上长度：两段接起来一样的分得开
	_, _ = digest.Write(part)
}
