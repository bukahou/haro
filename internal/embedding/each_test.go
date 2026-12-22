package embedding

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// pickyEmbedder 拒绝太长的文字（一段太长整批都不算）；down 时什么都不行。
type pickyEmbedder struct {
	down  bool
	calls int
}

func (p *pickyEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	p.calls++
	if p.down || slices.ContainsFunc(texts, func(text string) bool { return len(text) > 10 }) {
		return nil, errors.New("413")
	}
	vectors := make([][]float32, len(texts))
	for i := range texts {
		vectors[i] = []float32{1, 2}
	}
	return vectors, nil
}

// 一段算不了：别的照算，只有它没有向量；都算得了时只请求一次；服务连不上时整批报错、不逐段试。
func TestEmbedEach(t *testing.T) {
	embedder := &pickyEmbedder{}
	vectors, failed, err := EmbedEach(t.Context(), embedder, []string{"短的", "这一段特别特别长", "短"})
	if err != nil || len(failed) != 1 || failed[1] == nil || vectors[0] == nil || vectors[1] != nil || vectors[2] == nil {
		t.Errorf("%v %v %v", vectors, failed, err)
	}
	embedder.calls = 0
	if _, failed, err := EmbedEach(t.Context(), embedder, []string{"一", "二"}); err != nil || failed != nil || embedder.calls != 1 {
		t.Errorf("都算得了：请求了 %d 次，%v %v", embedder.calls, failed, err)
	}
	embedder.calls, embedder.down = 0, true
	if _, _, err := EmbedEach(t.Context(), embedder, []string{"一", "二"}); err == nil || embedder.calls != 2 {
		t.Errorf("连不上：请求了 %d 次，%v", embedder.calls, err)
	}
}
