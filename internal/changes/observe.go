package changes

import "context"

type observerKey struct{}

// Observe 让 ctx 里做的每次改动，提交以后都告诉 observer 一声（撤销、找回也算，它们的 Undoes 不为空；没有变化的不告诉）。
// 一次工具调用做了几次改动、要出几张卡片，从这里知道；内置工具那一侧的 ctx 取得到调用方放的东西，不用改各个工具。
// 外面已经有一个的，两个都告诉。
func Observe(ctx context.Context, observer func(Change)) context.Context {
	outer, _ := ctx.Value(observerKey{}).(func(Change))
	return context.WithValue(ctx, observerKey{}, func(change Change) {
		observer(change)
		if outer != nil {
			outer(change)
		}
	})
}

func notify(ctx context.Context, change Change) {
	if observer, ok := ctx.Value(observerKey{}).(func(Change)); ok && change.ID != "" {
		observer(change)
	}
}
