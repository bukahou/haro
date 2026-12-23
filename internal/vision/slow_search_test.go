package vision

import (
	"context"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// punctualModel 是期限到了就答不了的模型（真的服务也是这样）。
type punctualModel struct{ *scriptedModel }

func (m punctualModel) StreamReply(ctx context.Context, request brain.ChatRequest) iter.Seq2[brain.ReplyDelta, error] {
	if err := ctx.Err(); err != nil {
		return func(yield func(brain.ReplyDelta, error) bool) { yield(brain.ReplyDelta{}, err) }
	}
	return m.scriptedModel.StreamReply(ctx, request)
}

// 搜得太慢：到了要留给写结论的时间就不等了，专家照画面交结论、写明没来得及核对，之后不再给它搜索；不会搜到整个期限用完、一句都交不出来。
func TestSlowSearchLeavesTimeToAnswer(t *testing.T) {
	const timeout = 600 * time.Millisecond
	slowRules := builtinRules(t)
	slowRules.Timeout = timeout
	model := &scriptedModel{replies: []brain.ReplyDelta{searchCall("蓝色 盒子"), reportCall("看着像硬盘盒，没来得及上网核对。", "蓝色盒子。")}}
	searched := 0
	expert, err := NewExpert(punctualModel{model}, "测试", slowRules, func(ctx context.Context, _ string) (string, error) {
		searched++
		<-ctx.Done() // 一直没有结果
		return "", ctx.Err()
	}, discard)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	report, err := expert.ExamineFrame(t.Context(), question)
	if err != nil || !strings.Contains(report.Spoken, "没来得及") {
		t.Fatalf("应照画面交结论：%+v %v", report, err)
	}
	if elapsed := time.Since(started); elapsed >= timeout {
		t.Errorf("用了 %v，应在期限 %v 之前", elapsed, timeout)
	}
	if told := model.requests[1][len(model.requests[1])-1]; told.Role != brain.RoleTool || !strings.Contains(told.Text, "来不及") {
		t.Errorf("要告诉专家没查成是因为来不及：%+v", told)
	}
	if searched != 1 || slices.Contains(toolNames(model.specs[1]), searchTool) {
		t.Errorf("没时间了就不再给搜索：搜了 %d 次，工具 %v", searched, toolNames(model.specs[1]))
	}
}
