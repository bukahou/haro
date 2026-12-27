package appserver

import (
	"maps"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/memoryimport"
	"github.com/bukahou/haro/internal/servicealerts"
	"github.com/bukahou/haro/internal/watches"
)

// privacyFixture 是带着隐私政策设置的接口。
func privacyFixture(t *testing.T, facts PrivacyFacts) fixture {
	t.Helper()
	f := newFixture(t)
	handler, err := NewHandler(t.Context(), Options{Accounts: f.store, Spending: fakeSpending{}, DefaultCurrency: "JPY", MinAppVersion: "1.0.0",
		Privacy: facts, Logger: quietLogger})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	f.server = server
	return f
}

// paragraphsOf 是回答里 key 那一节的段落。
func paragraphsOf(t *testing.T, body map[string]any, key string) []string {
	t.Helper()
	sections, _ := body["sections"].([]any)
	for _, raw := range sections {
		section := raw.(map[string]any)
		if section["key"] != key {
			continue
		}
		var out []string
		for _, paragraph := range section["paragraphs"].([]any) {
			out = append(out, paragraph.(string))
		}
		return out
	}
	t.Fatalf("没有 %s 这一节：%v", key, body)
	return nil
}

// 不用登录；没设联系邮箱、没有外部服务时说请联系管理员、不交给外部服务；可选的语言默认语言在前。
func TestPrivacyPolicyDefaults(t *testing.T) {
	f := newFixture(t)
	status, body := f.call(t, "GET", "/api/v1/privacy", "", "")
	if status != 200 || body["language"] != "zh" || body["contact_email"] != nil || body["updated_on"] == "" {
		t.Fatalf("隐私政策：%d %v", status, body)
	}
	languages, _ := body["available_languages"].([]any)
	if !slices.Equal(languages, []any{"zh", "en", "ja"}) {
		t.Errorf("可选的语言：%v", languages)
	}
	policy := privacyOf(t)
	zh := policy.Languages["zh"]
	if contact := paragraphsOf(t, body, privacyContact); !slices.Equal(contact, []string{zh.ContactMissing}) {
		t.Errorf("联系方式：%v", contact)
	}
	if parties := paragraphsOf(t, body, privacyThirdParties); parties[len(parties)-1] != zh.RecipientsNone {
		t.Errorf("外部服务：%v", parties)
	}
	days := strconv.Itoa(int(expenses.ReceiptRetention / (24 * time.Hour)))
	if !strings.Contains(strings.Join(paragraphsOf(t, body, "calendar_expenses"), ""), days+" 天") {
		t.Errorf("小票保留的天数没填上：%v", paragraphsOf(t, body, "calendar_expenses"))
	}
}

// lang 优先于 Accept-Language；不支持的语言用默认语言；联系邮箱、外部服务、常用服务的权限照设置和代码填进去。
func TestPrivacyPolicyFacts(t *testing.T) {
	f := privacyFixture(t, PrivacyFacts{Contact: "owner@example.com", Recipients: []PrivacyRecipient{
		{Kind: RecipientModel, Hosts: []string{"model.example"}},
		{Kind: RecipientWeather, Hosts: []string{"a.example", "b.example"}},
	}})
	for _, tc := range []struct{ query, header, want string }{
		{"", "en-US,en;q=0.9", "en"}, {"?lang=ja", "en", "ja"}, {"?lang=fr", "", "zh"},
	} {
		status, body := f.call(t, "GET", "/api/v1/privacy"+tc.query, "", "", "Accept-Language", tc.header)
		if status != 200 || body["language"] != tc.want || body["contact_email"] != "owner@example.com" {
			t.Fatalf("%q %q：%d %v", tc.query, tc.header, status, body)
		}
	}
	_, body := f.call(t, "GET", "/api/v1/privacy?lang=en", "", "")
	parties := strings.Join(paragraphsOf(t, body, privacyThirdParties), "\n")
	if !strings.Contains(parties, "model.example") || !strings.Contains(parties, "a.example, b.example") ||
		strings.Contains(parties, "Web search") {
		t.Errorf("外部服务按设置列：%s", parties)
	}
	if contact := paragraphsOf(t, body, privacyContact); len(contact) != 1 || !strings.Contains(contact[0], "owner@example.com") {
		t.Errorf("联系方式：%v", contact)
	}
	presets := strings.Join(paragraphsOf(t, body, privacyConnectors), "\n")
	for _, preset := range connectors.Presets {
		for _, scope := range preset.Scopes {
			if !strings.Contains(presets, scope) {
				t.Errorf("常用服务 %s 的权限 %s 没写上：%s", preset.Key, scope, presets)
			}
		}
	}
}

// 集群里的服务能给管理员发消息：开着入口才有这一节，谁看得到、什么交给模型、留多久都写明了，天数照代码里的。
func TestPrivacyServices(t *testing.T) {
	policy := privacyOf(t)
	appTexts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	recovered, silent := daysText(servicealerts.KeepRecovered), daysText(servicealerts.KeepSilent)
	for language, want := range map[string][]string{
		"zh": {"只有管理员本人看得到", "一起交给云端模型", "只在管理员问起来时", "留 " + recovered + " 天", "满 " + silent + " 天"},
		"ja": {"管理者本人だけ", "クラウドのモデルにも渡します", "尋ねたときだけ", recovered + " 日間", silent + " 日間"},
		"en": {"Only the admin can see", "sent to the cloud model along with", "only when the admin asks", recovered + " days", silent + " days"},
	} {
		written := func(facts PrivacyFacts) string {
			for _, section := range policy.render(language, facts, appTexts).Sections {
				if section.Key == privacyServices {
					return section.Heading + "\n" + strings.Join(section.Paragraphs, "\n")
				}
			}
			return ""
		}
		if text := written(PrivacyFacts{}); text != "" {
			t.Errorf("%s 没开入口也写了：%s", language, text)
		}
		text := written(PrivacyFacts{HearsServices: true})
		for _, part := range want {
			if !strings.Contains(text, part) {
				t.Errorf("%s 没写「%s」：%s", language, part, text)
			}
		}
	}
}

// 日历订阅：开着这个功能才写，写明默认关着、知道地址的人看得到什么、看不到什么、能换能关。
func TestPrivacyCalendarSubscription(t *testing.T) {
	policy := privacyOf(t)
	appTexts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	for language, want := range map[string][]string{
		"zh": {"默认关着", "知道这个地址的人", "标题、时间、地点和每条最后改动的时间", "看不到备注、要办的事", "旧的马上失效", "关掉"},
		"ja": {"初期設定はオフ", "この URL を知っている人", "タイトル・日時・場所と、それぞれを最後に変更した日時", "メモ、やること", "すぐに無効", "オフにする"},
		"en": {"off until you turn it on", "anyone who knows the address", "titles, times and places of", "when each was last changed", "cannot see notes, to-dos", "stops working immediately", "turn it off"},
	} {
		written := func(facts PrivacyFacts) []string {
			for _, section := range policy.render(language, facts, appTexts).Sections {
				if section.Key == privacyCalendar {
					return section.Paragraphs
				}
			}
			return nil
		}
		off, on := written(PrivacyFacts{}), written(PrivacyFacts{OffersCalendarSubscription: true})
		if len(off) == 0 || len(on) != len(off)+1 || !slices.Equal(on[:len(off)], off) {
			t.Fatalf("%s：没开时 %d 段，开着 %d 段", language, len(off), len(on))
		}
		for _, part := range want {
			if !strings.Contains(on[len(off)], part) {
				t.Errorf("%s 没写「%s」：%s", language, part, on[len(off)])
			}
		}
	}
}

// 盯着的：谁会看到服务器的地址、什么交给模型、什么时候自己去看邮箱、留多久都写明了，天数照代码里的；连接器那一节不再说「只在你提出要求时」。
func TestPrivacyWatches(t *testing.T) {
	policy := privacyOf(t)
	appTexts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	stopped, deleted := daysText(watches.KeepStopped), daysText(watches.KeepDeleted)
	for language, want := range map[string][]string{
		"zh": {"公网地址", "发件人、标题和开头", "定时把搜索词发给搜索服务", "满 " + stopped + " 天的", "满 " + deleted + " 天的"},
		"ja": {"グローバル IP アドレス", "差出人、件名、冒頭", "定期的に検索語", stopped + " 日", deleted + " 日"},
		"en": {"public IP address", "sender, subject and opening lines", "regularly sends the search terms", stopped + " days", deleted + " days"},
	} {
		sections := map[string]string{}
		for _, section := range policy.render(language, PrivacyFacts{}, appTexts).Sections {
			sections[section.Key] = strings.Join(section.Paragraphs, "\n")
		}
		for _, part := range want {
			if !strings.Contains(sections["watches"], part) {
				t.Errorf("%s 没写「%s」：%s", language, part, sections["watches"])
			}
		}
		if only := map[string]string{"zh": "haro 只在你提出要求时才", "ja": "あなたが求めたときだけ", "en": "only when you ask."}[language]; strings.Contains(sections[privacyConnectors], only) {
			t.Errorf("%s 还写着「%s」", language, only)
		}
	}
}

// 记忆、保存与删除：能恢复几天、备份留几天、草稿几天删照代码和设置里的；哪些交给云端模型、关掉自动记以后怎样、谁说的话不保存、日志里有什么都写明了；
// 流量经过的网络服务设了才写。
func TestPrivacyMemoryAndRetention(t *testing.T) {
	policy := privacyOf(t)
	appTexts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	facts := PrivacyFacts{KeepRemoved: 30 * 24 * time.Hour, Recipients: []PrivacyRecipient{{Kind: RecipientNetwork, Hosts: []string{"Example Tunnel"}}}}
	draft := daysText(memoryimport.KeepFor)
	for language, want := range map[string]map[string][]string{
		"zh": {"conversations": {appTexts.say("zh", "memory.card.title", nil), appTexts.say("zh", "memory.auto.title", nil), "已经记下的照样用", "交给云端模型整理成一条一条", "原文整理完就不留", draft + " 天后删除", "说同一件事的合起来", "不存进对话记录"},
			"retention": {"30 天内能恢复，之后彻底删除", "日程、提醒、要办的事", "背景跟着去掉", "备份最多留 30 天", "运行日志"}, "voice": {"是谁在叫醒时认定", "比完就丢，不保存"}, privacyThirdParties: {"Example Tunnel", "它能看到经过的内容"},
			privacyConnectors: {"不会整理进背景", "haro 不替你确认", "只用来每隔一阵再请一次，作废了就删除"}},
		"ja": {"conversations": {appTexts.say("ja", "memory.card.title", nil), appTexts.say("ja", "memory.auto.title", nil), "そのまま使います", "元の文章は整理が終われば残しません", draft + " 日後に削除"},
			"retention": {"30 日以内なら元に戻せ", "最長 30 日", "リマインダー、「やること」", "動作ログ"}, "voice": {"誰なのかは呼ばれたときに決める", "比べたあとは保存しません"}, privacyThirdParties: {"Example Tunnel"},
			privacyConnectors: {"背景にはまとめません", "代わって確認することはありません", "無効化されたら削除します"}},
		"en": {"conversations": {appTexts.say("en", "memory.card.title", nil), appTexts.say("en", "memory.auto.title", nil), "keeps using what it has already noted", "original text is not kept", draft + " days"},
			"retention": {"within 30 days", "at most 30 days", "reminders and to-dos you delete", "server's logs"}, "voice": {"decided at waking", "nothing from the comparison is kept"}, privacyThirdParties: {"Example Tunnel"},
			privacyConnectors: {"not summarized into the background", "never confirms on your behalf", "once revoked, they are deleted"}},
	} {
		sections := map[string]string{}
		for _, section := range policy.render(language, facts, appTexts).Sections {
			sections[section.Key] = strings.Join(section.Paragraphs, "\n")
		}
		for section, parts := range want {
			for _, part := range parts {
				if !strings.Contains(sections[section], part) {
					t.Errorf("%s 的 %s 没写「%s」：%s", language, section, part, sections[section])
				}
			}
		}
	}
	for _, section := range policy.render("zh", PrivacyFacts{}, appTexts).Sections {
		if strings.Contains(strings.Join(section.Paragraphs, ""), "它能看到经过的内容") {
			t.Errorf("没设的不写：%s", section.Key)
		}
	}
}

// 每种语言填完以后都不剩 {…}；recipients 正好是那几种用途。
func TestPrivacyTextsComplete(t *testing.T) {
	policy := privacyOf(t)
	appTexts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	facts := PrivacyFacts{Contact: "owner@example.com"}
	for _, kind := range recipientKinds {
		facts.Recipients = append(facts.Recipients, PrivacyRecipient{Kind: kind, Hosts: []string{kind + ".example"}})
	}
	for _, language := range policy.languages {
		if got := slices.Sorted(maps.Keys(policy.Languages[language].Recipients)); !slices.Equal(got, slices.Sorted(slices.Values(recipientKinds))) {
			t.Errorf("%s 的 recipients：%v", language, got)
		}
		rendered := policy.render(language, facts, appTexts)
		texts := []string{rendered.Title, rendered.Intro}
		for _, section := range rendered.Sections {
			texts = append(texts, section.Heading)
			texts = append(texts, section.Paragraphs...)
		}
		for _, text := range texts {
			if strings.ContainsAny(text, "{}") {
				t.Errorf("%s 有没填的占位：%s", language, text)
			}
		}
	}
}

func privacyOf(t *testing.T) *privacyPolicy {
	t.Helper()
	appTexts, err := loadTexts()
	if err != nil {
		t.Fatal(err)
	}
	policy, err := loadPrivacy(appTexts)
	if err != nil {
		t.Fatal(err)
	}
	return policy
}
