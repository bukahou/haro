package embedding

import (
	"cmp"
	"context"
	"sync"
)

// DocumentEmbedder 把几段文字变成向量（Client 实现）。
type DocumentEmbedder interface {
	EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error)
}

// Placeholder 是算不了向量的内容存下的占位（零向量）：不进检索，也不会每次都被挑出来重算。
func Placeholder() []float32 { return []float32{0} }

// probeText 是看嵌入服务通不通用的一小段文字。
const probeText = "ping"

const (
	// crashLimit：算到同一段文字时服务断了这么多次，就当是它弄断的，不再算它。定值：一次可能是碰巧
	crashLimit = 2
	// maxSuspects：最多记着几段；算完的那批会清掉自己的，记到这么多说明是服务自己在反复断，从头数
	maxSuspects = 100
)

// Batches 一批批地算向量，记着上一批是怎么断的。零值可用，可以并发使用；一个用途一个（各自的队列各记各的）。
type Batches struct {
	mu sync.Mutex
	// interrupted：上一批算的时候服务断了。下一批先看服务通不通，通了就逐段算：整批送的话，弄断它的那段会再弄断一次
	interrupted bool
	// suspects 是服务断的时候正在算的那几段（可能不止一段会弄断它，每段各记各的）
	suspects map[string]suspect
}

// suspect 是算到一段文字时服务断了几次、最近一次的错误。
type suspect struct {
	crashes int
	lastErr error
}

// Embed 算一批文字的向量。整批没成、服务却是通的（例如其中一段太长被拒），就逐段算：还是算不了的那段给 nil，
// failed 是它们的原因（按下标）。服务连不上（包括算到一半断了）时返回 err，之后整批再试：断了之后的那几段不是算不了。
func (b *Batches) Embed(ctx context.Context, embedder DocumentEmbedder, texts []string) (vectors [][]float32, failed map[int]error, err error) {
	if len(texts) == 0 {
		return nil, nil, nil
	}
	if !b.wasInterrupted() {
		if vectors, err = embedder.EmbedDocuments(ctx, texts); err == nil {
			return vectors, nil, nil
		}
		if ctx.Err() != nil { // 调用方不等了：说明不了服务怎么样
			return nil, nil, err
		}
	}
	if probeErr := probe(ctx, embedder); probeErr != nil { // 不是哪一段的问题
		b.interruptedAt("", nil)
		return nil, nil, cmp.Or(err, probeErr)
	}
	vectors, failed = make([][]float32, len(texts)), map[int]error{}
	for i, text := range texts {
		if reason := b.givenUp(text); reason != nil {
			failed[i] = reason
			continue
		}
		one, err := embedder.EmbedDocuments(ctx, []string{text})
		if err == nil {
			vectors[i] = one[0]
			continue
		}
		probeErr := probe(ctx, embedder)
		switch {
		case ctx.Err() != nil:
			return nil, nil, err
		case probeErr == nil: // 服务还通着：是这一段算不了
			failed[i] = err
		default:
			b.interruptedAt(text, err)
			return nil, nil, err
		}
	}
	b.finished(texts)
	return vectors, failed, nil
}

func (b *Batches) wasInterrupted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.interrupted
}

// givenUp 是不再算这一段的原因（算到它时服务断了 crashLimit 次）；还要算的返回 nil。
func (b *Batches) givenUp(text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if found := b.suspects[text]; found.crashes >= crashLimit {
		return found.lastErr
	}
	return nil
}

// interruptedAt 记下服务断了；text 是那时正在算的那段（空 = 不知道是哪段）。
func (b *Batches) interruptedAt(text string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.interrupted = true
	if text == "" {
		return
	}
	if b.suspects == nil || len(b.suspects) >= maxSuspects {
		b.suspects = map[string]suspect{}
	}
	b.suspects[text] = suspect{crashes: b.suspects[text].crashes + 1, lastErr: err}
}

// finished：这一批逐段算完了，每段都有了结果：里面弄断过服务的不用再记着。
func (b *Batches) finished(texts []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.interrupted = false
	for _, text := range texts {
		delete(b.suspects, text)
	}
}

func probe(ctx context.Context, embedder DocumentEmbedder) error {
	_, err := embedder.EmbedDocuments(ctx, []string{probeText})
	return err
}
