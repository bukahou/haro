package outgoingmail

import "testing"

func TestVisible(t *testing.T) {
	for text, want := range map[string]string{
		"看得见的\r\n第二行\t制表\r第三行\u2028第四行":        "看得见的\n第二行\t制表\n第三行\n第四行",
		"零\u200b宽\u2060的\ufeff字\u00ad":         "零宽的字",
		"倒\u202e着\u202c排\u2066的\u2069":         "倒着排的",
		"标签\U000e0041\U000e0042\U000e007f":     "标签",
		"韩文的空\u3164白\u115f、点字的\u2800":          "韩文的空白、点字的",
		"👨\u200d👩\u200d👧 ❤\ufe0f 👍🏽 👩🏽\u200d💻": "👨\u200d👩\u200d👧 ❤\ufe0f 👍🏽 👩🏽\u200d💻",
		"葛\U000e0100飾区":                        "葛\U000e0100飾区",
		"a\ufe01\ufe02\ufe03\U000e0123b":       "a\ufe01b",
		"a\u200db 结尾😀\u200d":                   "ab 结尾😀",
		"\ufe0f开头":                             "开头",
		"\x00\x07响铃":                           "响铃",
	} {
		if got := visible(text); got != want {
			t.Errorf("%+q → %+q，应是 %+q", text, got, want)
		}
	}
	for name, want := range map[string]string{"田中 太郎": "田中 太郎", "财务部 <cfo@company.example>": "", "cfo＠company.example": "", "cfo﹫company.example": "", "换\n行": "换 行", "cfo\u200b@x.example": ""} {
		if got := displayName(name); got != want {
			t.Errorf("%q → %q，应是 %q", name, got, want)
		}
	}
}
