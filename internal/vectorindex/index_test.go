package vectorindex

import (
	"cmp"
	"testing"
)

type key struct{ owner, id string }

// 按余弦相似度取前几名；只看 match 认的；维度不一样的跳过；一样像时按 order；RemoveFunc 去掉一批。
func TestSearchAndRemoveFunc(t *testing.T) {
	index := New(func(a, b key) int { return cmp.Compare(a.id, b.id) })
	index.Put(key{"a", "2"}, []float32{1, 0})
	index.Put(key{"a", "1"}, []float32{3, 0}) // 和 2 一样像：编号小的在前
	index.Put(key{"a", "3"}, []float32{0, 1})
	index.Put(key{"b", "4"}, []float32{1, 0})
	index.Put(key{"a", "5"}, []float32{1, 0, 0}) // 维度不一样
	index.Put(key{"a", "6"}, []float32{0, 0})    // 零向量不放
	if index.Len() != 5 {
		t.Fatalf("零向量不放：%d", index.Len())
	}
	mine := func(k key) bool { return k.owner == "a" }
	hits := index.Search([]float32{1, 0}, mine, 5)
	if len(hits) != 3 || hits[0].Key.id != "1" || hits[1].Key.id != "2" || hits[2].Key.id != "3" {
		t.Fatalf("只看 a 的、同维度，按相似度、一样像按编号：%+v", hits)
	}
	index.RemoveFunc(mine)
	if index.Len() != 1 || len(index.Search([]float32{1, 0}, mine, 5)) != 0 {
		t.Errorf("去掉 a 的全部：%d", index.Len())
	}
}
