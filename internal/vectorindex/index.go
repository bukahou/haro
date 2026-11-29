// Package vectorindex 是内存里的向量检索：放进带键的向量，按余弦相似度取和问句最像的前几名。
//
// 逐条算（2026-11-26 用户裁定，代替 sqlite-vec）：家里的规模（对话一年约两万轮）一次几毫秒，不加依赖、不改构建；
// 向量的真身在各自的 SQLite 里，启动时载入。⚠️ 换掉的条件写在 docs：对话超过约 10 万轮，或一次检索超过 50 ms → 换 pgvector
// （只换这个类型后面的实现，调用方不变）。
package vectorindex

import (
	"math"
	"slices"
	"sync"
)

// Index 是一个向量索引，K 是每条的键（同一个键再放就替换）。可以并发使用。
type Index[K comparable] struct {
	mu      sync.RWMutex
	entries map[K][]float32 // 归一化过的向量（点积就是余弦相似度）
	order   func(a, b K) int
}

// Hit 是检索到的一条和它的相似度（-1–1，越大越像）。
type Hit[K comparable] struct {
	Key   K
	Score float32
}

// New 建一个空索引。order 决定一样像的几条谁在前（结果稳定）。
func New[K comparable](order func(a, b K) int) *Index[K] {
	return &Index[K]{entries: map[K][]float32{}, order: order}
}

// Put 放进（或替换）一条。零向量不放（没法比）。
func (x *Index[K]) Put(key K, vector []float32) {
	normalized := normalize(vector)
	if normalized == nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.entries[key] = normalized
}

// Remove 去掉一条。
func (x *Index[K]) Remove(key K) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.entries, key)
}

// RemoveFunc 去掉键满足 match 的每一条（例如一个人的全部）。
func (x *Index[K]) RemoveFunc(match func(K) bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for key := range x.entries {
		if match(key) {
			delete(x.entries, key)
		}
	}
}

// Len 是一共有几条。
func (x *Index[K]) Len() int {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return len(x.entries)
}

// Search 在键满足 match 的条目里找和 query 最像的 limit 条（最像的在前）。
// 维度和 query 不一样的（换模型之前算的）跳过。
func (x *Index[K]) Search(query []float32, match func(K) bool, limit int) []Hit[K] {
	normalized := normalize(query)
	if normalized == nil || limit <= 0 {
		return nil
	}
	x.mu.RLock()
	defer x.mu.RUnlock()
	var hits []Hit[K]
	for key, vector := range x.entries {
		if len(vector) != len(normalized) || !match(key) {
			continue
		}
		var score float32
		for i, value := range vector {
			score += value * normalized[i]
		}
		hits = append(hits, Hit[K]{Key: key, Score: score})
	}
	slices.SortFunc(hits, func(a, b Hit[K]) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return x.order(a.Key, b.Key)
	})
	return hits[:min(limit, len(hits))]
}

// normalize 把向量缩放到长度 1（复制一份）；零向量返回 nil。
func normalize(vector []float32) []float32 {
	var sum float64
	for _, value := range vector {
		sum += float64(value) * float64(value)
	}
	if sum == 0 {
		return nil
	}
	length := float32(math.Sqrt(sum))
	normalized := make([]float32, len(vector))
	for i, value := range vector {
		normalized[i] = value / length
	}
	return normalized
}
