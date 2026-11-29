package memory

import (
	"cmp"
	"slices"

	"github.com/bukahou/haro/internal/vectorindex"
)

// Index 是长期记忆的向量索引（vectorindex.Index 上分了类）：记住的事和以前的对话各一类，按人过滤，按余弦相似度取前几名。
// 可以并发使用。
type Index struct {
	entries *vectorindex.Index[entryKey]
}

// Kind 是被检索的东西是哪一类。
type Kind int

const (
	KindNote Kind = iota // 记住的事（记事库里的一条）
	KindTurn             // 以前的对话（完整记录里的一轮）
)

// entryKey 指一条：哪一类、属于谁（记事：空 = 全家共用；对话：说话的人）、编号（记事的 id，对话的轮次）。
type entryKey struct {
	kind   Kind
	person string
	id     int64
}

// Hit 是检索到的一条和它的相似度（-1–1，越大越像）。
type Hit struct {
	Kind   Kind
	Person string
	ID     int64
	Score  float32
}

// NewIndex 建一个空索引。一样像时编号小的在前（结果稳定）。
func NewIndex() *Index {
	return &Index{entries: vectorindex.New(func(a, b entryKey) int { return cmp.Compare(a.id, b.id) })}
}

// Put 放进（或替换）一条。零向量不放（没法比）。
func (x *Index) Put(kind Kind, person string, id int64, vector []float32) {
	x.entries.Put(entryKey{kind, person, id}, vector)
}

// Remove 去掉一条（例如忘掉的记事）。
func (x *Index) Remove(kind Kind, person string, id int64) {
	x.entries.Remove(entryKey{kind, person, id})
}

// Len 是一共有几条。
func (x *Index) Len() int { return x.entries.Len() }

// Search 在这一类里、属于 people 里任一个人的条目中，找和 query 最像的 limit 条（最像的在前）。
// 维度和 query 不一样的（换模型之前算的）跳过。
func (x *Index) Search(query []float32, kind Kind, people []string, limit int) []Hit {
	found := x.entries.Search(query, func(key entryKey) bool {
		return key.kind == kind && slices.Contains(people, key.person)
	}, limit)
	var hits []Hit
	for _, hit := range found {
		hits = append(hits, Hit{Kind: kind, Person: hit.Key.person, ID: hit.Key.id, Score: hit.Score})
	}
	return hits
}
