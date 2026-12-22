package embedding

import "context"

// DocumentEmbedder 把几段文字变成向量（Client 实现）。
type DocumentEmbedder interface {
	EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error)
}

// Placeholder 是算不了向量的内容存下的占位（零向量）：不进检索，也不会每次都被挑出来重算。
func Placeholder() []float32 { return []float32{0} }

// probeText 是看嵌入服务通不通用的一小段文字。
const probeText = "ping"

// EmbedEach 算一批文字的向量。整批没成、服务却是通的（例如其中一段太长被拒），就逐段算：还是算不了的那段给 nil，
// failed 是它们的原因（按下标）。服务连不上时返回 err，之后整批再试。
func EmbedEach(ctx context.Context, embedder DocumentEmbedder, texts []string) (vectors [][]float32, failed map[int]error, err error) {
	if len(texts) == 0 {
		return nil, nil, nil
	}
	vectors, err = embedder.EmbedDocuments(ctx, texts)
	if err == nil {
		return vectors, nil, nil
	}
	if _, probeErr := embedder.EmbedDocuments(ctx, []string{probeText}); probeErr != nil { // 不是哪一段的问题
		return nil, nil, err
	}
	vectors, failed = make([][]float32, len(texts)), map[int]error{}
	for i, text := range texts {
		one, err := embedder.EmbedDocuments(ctx, []string{text})
		switch {
		case ctx.Err() != nil:
			return nil, nil, ctx.Err()
		case err != nil:
			failed[i] = err
		default:
			vectors[i] = one[0]
		}
	}
	return vectors, failed, nil
}
