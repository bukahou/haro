package embedding

import (
	"context"
	"errors"
	"slices"
	"syscall"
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
func TestBatchesEmbed(t *testing.T) {
	embedder := &pickyEmbedder{}
	var batches Batches
	vectors, failed, err := batches.Embed(t.Context(), embedder, []string{"短的", "这一段特别特别长", "短"})
	if err != nil || len(failed) != 1 || failed[1] == nil || vectors[0] == nil || vectors[1] != nil || vectors[2] == nil {
		t.Errorf("%v %v %v", vectors, failed, err)
	}
	embedder.calls = 0
	if _, failed, err := batches.Embed(t.Context(), embedder, []string{"一", "二"}); err != nil || failed != nil || embedder.calls != 1 {
		t.Errorf("都算得了：请求了 %d 次，%v %v", embedder.calls, failed, err)
	}
	embedder.calls, embedder.down = 0, true
	if _, _, err := batches.Embed(t.Context(), embedder, []string{"一", "二"}); err == nil || embedder.calls != 2 {
		t.Errorf("连不上：请求了 %d 次，%v", embedder.calls, err)
	}
}

// fragileEmbedder 像内存不够的服务：一批的总长太长整批拒收；算到 killer 那一段就断掉（之后都连不上），revive 之后又通了。
type fragileEmbedder struct {
	killer    string
	killBatch bool // 整批里有 killer 时也断掉（不设 = 整批只是拒收）
	down      bool
	kills     int
}

func (f *fragileEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	if f.down {
		return nil, syscall.ECONNREFUSED
	}
	if slices.Contains(texts, f.killer) && (len(texts) == 1 || f.killBatch) {
		f.down = true
		f.kills++
		return nil, errors.New("EOF")
	}
	if len(texts) > 3 {
		return nil, errors.New("413")
	}
	vectors := make([][]float32, len(texts))
	for i := range texts {
		vectors[i] = []float32{1, 2}
	}
	return vectors, nil
}

func (f *fragileEmbedder) revive() { f.down = false }

// 逐段算到一半服务断了：整批下次再试，不把后面几段当成「算不了」（那样就再也按意思找不到了）。
func TestServiceDyingMidwayRetriesTheBatch(t *testing.T) {
	embedder := &fragileEmbedder{killer: "二"}
	var batches Batches
	if vectors, failed, err := batches.Embed(t.Context(), embedder, []string{"一", "二", "三", "四", "五"}); err == nil || vectors != nil || failed != nil {
		t.Errorf("应整批返回错误：%v %v %v", vectors, failed, err)
	}
	embedder.revive()
	embedder.killer = "" // 只是碰巧那时断的：再试就都算得了
	vectors, failed, err := batches.Embed(t.Context(), embedder, []string{"一", "二", "三", "四", "五"})
	if err != nil || len(failed) != 0 || slices.ContainsFunc(vectors, func(vector []float32) bool { return vector == nil }) {
		t.Errorf("恢复以后应都算得了：%v %v %v", vectors, failed, err)
	}
}

// 每次算到同一段服务都断：断了两次就当它算不了，别的照算，不会一直卡在它这里。整批一起送时断的也一样。
func TestPoisonousTextIsGivenUp(t *testing.T) {
	for name, killBatch := range map[string]bool{"逐段算时断": false, "整批送时断": true} {
		t.Run(name, func(t *testing.T) {
			embedder := &fragileEmbedder{killer: "二", killBatch: killBatch}
			var batches Batches
			for round := 1; ; round++ {
				vectors, failed, err := batches.Embed(t.Context(), embedder, []string{"一", "二", "三", "四", "五"})
				if err != nil {
					if round > 5 {
						t.Fatalf("第 %d 次还卡着（断了 %d 次）：%v", round, embedder.kills, err)
					}
					embedder.revive()
					continue
				}
				if len(failed) != 1 || failed[1] == nil || vectors[0] == nil || vectors[2] == nil || vectors[4] == nil {
					t.Errorf("只有它算不了：%v %v", vectors, failed)
				}
				break
			}
		})
	}
}
