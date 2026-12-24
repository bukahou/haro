package llm

import (
	"context"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/bukahou/haro/internal/brain"
)

const (
	// documentsInFlight 是几次请求里主人发的文件加起来最多多少字节，满了的排队等前面的答完。来历：文件在内存里有几份（原样、编码后的、整个请求），排到了才从盘上读，
	// 一直留到答完；服务端的容器只有 512 MiB。七条对话同时问各自 10 MB 的一份，实测最高 437 MB（含读文件的缓存）
	documentsInFlight = 20 << 20
	// documentsUnqueued：一次请求带着的加起来这么小时不排队：占不了多少内存，不该等别人的大文件（家里说话、只带着一张一页的单子都会走这里）。
	// 定值，和语音那条带的上限一样
	documentsUnqueued = 2 << 20
	// documentsWait 是带着文件时多等它多久才开始响应：几十兆要传上去，几百页要先整个看一遍，平常的几秒不够。定值
	documentsWait = 90 * time.Second
)

var documentsGate = semaphore.NewWeighted(documentsInFlight)

// documentBytes 是这次请求带着多少文件。
func documentBytes(request brain.ChatRequest) (bytes int64) {
	for _, message := range request.Messages {
		for _, document := range message.Documents {
			bytes += int64(document.Bytes)
		}
	}
	return bytes
}

// holdDocuments 在带着文件时排队，占住要用的内存；答完调 release。没带文件的、只带着小的不排。
func holdDocuments(ctx context.Context, request brain.ChatRequest) (release func(), err error) {
	bytes := min(documentBytes(request), documentsInFlight)
	if bytes <= documentsUnqueued {
		return func() {}, nil
	}
	if err := documentsGate.Acquire(ctx, bytes); err != nil {
		return nil, err
	}
	return func() { documentsGate.Release(bytes) }, nil
}

// longerWith 是带着文件时放宽的等待上限；0（不限）照旧。
func longerWith(request brain.ChatRequest, limit time.Duration) time.Duration {
	if limit <= 0 || documentBytes(request) == 0 {
		return limit
	}
	return limit + documentsWait
}
