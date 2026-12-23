package speech

import "testing"

// 念之前去掉千位逗号；一串号码、日期、句子里的逗号不动。
func TestUngrouped(t *testing.T) {
	for text, want := range map[string]string{
		"一个月大约 10,379,239 日元。": "一个月大约 10379239 日元。", "¥1,200.50，还剩 980": "¥1200.50，还剩 980", "抽到 3,14,15 号": "抽到 3,14,15 号",
		"1,2345": "1,2345", "先 1,200，再 3,400,000": "先 1200，再 3400000", "Hi, 5, 600": "Hi, 5, 600", "1200": "1200",
	} {
		if got := ungrouped(text); got != want {
			t.Errorf("%q：念的是 %q，应是 %q", text, got, want)
		}
	}
}
