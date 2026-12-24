package ratelimit

import (
	"fmt"
	"testing"
)

// 记着的来源有上限：满了丢最久没来的，刚来过的还在（额度不会因此重新算）。
func TestKeepsABoundedTable(t *testing.T) {
	limiter := NewLimiter(t.Context())
	for limiter.Allow("常来的", 10) { // 用完它的额度
	}
	for i := range maxSources + 200 {
		limiter.Allow(fmt.Sprint("来源", i), 10)
		if i%1000 == 0 {
			limiter.Allow("常来的", 10)
		}
	}
	if len(limiter.sources) > maxSources {
		t.Errorf("记着 %d 个来源，上限是 %d", len(limiter.sources), maxSources)
	}
	if limiter.Allow("常来的", 10) {
		t.Error("一直在来的来源被挤掉、额度重新算了")
	}
}
