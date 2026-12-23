package brain

import (
	"reflect"
	"testing"
)

func web(address, title string) Source { return Source{Kind: SourceWeb, URL: address, Title: title} }

// 出处跟着文字走：收尾时去掉空白、给人看时去掉情绪标记、被打断时只剩一截、后面接上系统的说明，指的还是同一段话。
func TestCitationsFollowTheText(t *testing.T) {
	const raw = "\n[笑]东京今天 28 度。\n[温柔] 明天下雨。"
	cited := &Citations{}
	first, second := len("\n[笑]"), len("\n[笑]东京今天 28 度。\n[温柔] ")
	cited.add(first, first+len("东京今天 28 度。"), []Source{web("https://a.example/", "天气")})
	cited.add(second, second+len("明天下雨。"), []Source{web("https://b.example/x", ""), web("https://A.example#top", "")})
	for _, c := range []struct {
		name, text string
		want       []string // 每一段引用的文字
		sources    int
	}{
		{"原样", raw, []string{"东京今天 28 度。", "明天下雨。"}, 2},
		{"去掉空白", "[笑]东京今天 28 度。\n[温柔] 明天下雨。", []string{"东京今天 28 度。", "明天下雨。"}, 2},
		{"去掉情绪标记", WithoutEmotionTags(raw), []string{"东京今天 28 度。", "明天下雨。"}, 2},
		{"一句一句念的", "东京今天 28 度。明天下雨。", []string{"东京今天 28 度。", "明天下雨。"}, 2},
		{"念到一半", "东京今天 28 度。明天", []string{"东京今天 28 度。", "明天"}, 2},
		{"只念了第一句", "东京今天 28 度。", []string{"东京今天 28 度。"}, 1},
		{"接上系统的说明", "东京今天 28 度。明天（回答到了输出上限）", []string{"东京今天 28 度。", "明天"}, 2},
		{"换成了别的话", "（还没说出口就被主人打断了）", nil, 0},
	} {
		moved := cited.movedTo(raw, c.text)
		var got []string
		sources := 0
		if moved != nil {
			sources = len(moved.Sources)
			for _, passage := range moved.Passages {
				got = append(got, c.text[passage.Start:passage.End])
			}
		}
		if !reflect.DeepEqual(got, c.want) || sources != c.sources {
			t.Errorf("%s：引用的文字 = %q、%d 条，应为 %q、%d 条", c.name, got, sources, c.want, c.sources)
		}
	}
}

// 同一个网址合成一条（# 后面、大小写不同也算同一个），按第一次引用的先后；几段文字合起来用一套编号。分成的几段接起来就是原文。
func TestCitedSourcesAreMerged(t *testing.T) {
	one, two := &Citations{}, &Citations{}
	one.add(0, 3, []Source{web("https://b.example/x#1", "")})
	two.add(3, 6, []Source{web("https://a.example", "A"), web("https://B.example/x/", "B"), {Kind: SourceResearch, TaskID: 7, Title: "哪个好"}})
	messages := []ChatMessage{{Role: RoleAssistant, Text: "先", Citations: one}, {Role: RoleAssistant, Text: "甲乙丙", Citations: two}}
	sources := CitedSources(messages)
	want := []Source{web("https://b.example/x#1", "B"), web("https://a.example", "A"), {Kind: SourceResearch, TaskID: 7, Title: "哪个好"}}
	if !reflect.DeepEqual(sources, want) {
		t.Fatalf("出处 = %+v，应为 %+v", sources, want)
	}
	passages := PassagesOf(messages[1], "甲乙丙", sources)
	if !reflect.DeepEqual(passages, []TextPassage{{Text: "甲"}, {Text: "乙", Sources: []int{0, 1, 2}}, {Text: "丙"}}) {
		t.Errorf("分段 = %+v", passages)
	}
	if PassagesOf(ChatMessage{Text: "没有引用"}, "没有引用", sources) != nil {
		t.Error("没有引用的文字不用分段")
	}
	if joined := one.joined(two, 3); joined.Passages[1].Start != 6 || len(joined.Sources) != 3 {
		t.Errorf("接上以后 = %+v", joined)
	}
}
