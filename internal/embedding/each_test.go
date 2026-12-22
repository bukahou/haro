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

// fragileEmbedder 像内存不够的服务：一批的总长太长整批拒收；算到 killers 里的一段就断掉（之后都连不上），revive 之后又通了。
type fragileEmbedder struct {
	killers   []string
	killBatch bool // 整批里有 killers 时也断掉（不设 = 整批只是拒收）
	down      bool
	kills     int
}

func (f *fragileEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float32, error) {
	if f.down {
		return nil, syscall.ECONNREFUSED
	}
	if slices.ContainsFunc(texts, func(text string) bool { return slices.Contains(f.killers, text) }) && (len(texts) == 1 || f.killBatch) {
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
	embedder := &fragileEmbedder{killers: []string{"二"}}
	var batches Batches
	if vectors, failed, err := batches.Embed(t.Context(), embedder, []string{"一", "二", "三", "四", "五"}); err == nil || vectors != nil || failed != nil {
		t.Errorf("应整批返回错误：%v %v %v", vectors, failed, err)
	}
	embedder.revive()
	embedder.killers = nil // 只是碰巧那时断的：再试就都算得了
	vectors, failed, err := batches.Embed(t.Context(), embedder, []string{"一", "二", "三", "四", "五"})
	if err != nil || len(failed) != 0 || slices.ContainsFunc(vectors, func(vector []float32) bool { return vector == nil }) {
		t.Errorf("恢复以后应都算得了：%v %v %v", vectors, failed, err)
	}
}

// 算到某一段服务都断：断了两次就当它算不了，别的照算，不会一直卡着。整批一起送时断的、有好几段都会弄断的也一样。
func TestPoisonousTextsAreGivenUp(t *testing.T) {
	texts := []string{"一", "二", "三", "四", "五"}
	for name, c := range map[string]struct {
		killers   []string
		killBatch bool
	}{"逐段算时断": {[]string{"二"}, false}, "整批送时断": {[]string{"二"}, true}, "两段都会弄断": {[]string{"二", "三"}, true}, "三段": {[]string{"一", "三", "五"}, false}} {
		t.Run(name, func(t *testing.T) {
			embedder := &fragileEmbedder{killers: c.killers, killBatch: c.killBatch}
			var batches Batches
			vectors, failed, err := batches.Embed(t.Context(), embedder, texts)
			for err != nil {
				if embedder.kills > crashLimit*len(c.killers)+1 { // 整批送时断的那次不知道是哪段
					t.Fatalf("断了 %d 次还卡着：%v", embedder.kills, err)
				}
				embedder.revive()
				vectors, failed, err = batches.Embed(t.Context(), embedder, texts)
			}
			for i, text := range texts {
				if bad := slices.Contains(c.killers, text); (failed[i] != nil) != bad || (vectors[i] == nil) != bad {
					t.Errorf("「%s」：向量 %v、原因 %v", text, vectors[i], failed[i])
				}
			}
			if len(batches.suspects) != 0 {
				t.Errorf("都有结果了，不用再记着：%v", batches.suspects)
			}
		})
	}
}
