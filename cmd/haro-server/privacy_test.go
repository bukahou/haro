package main

import (
	"slices"
	"testing"

	"github.com/bukahou/haro/internal/appserver"
	"github.com/bukahou/haro/internal/config"
)

// 隐私政策列出的外部服务跟着设置走：只列开着的，主机名取自实际连的地址。
func TestPrivacyFacts(t *testing.T) {
	cloud := config.ServerSettings{OIDCIssuer: "https://id.example.com/", LLMProvider: config.LLMCloud, CloudLLMAPI: config.CloudAPIAnthropic,
		TavilyAPIKey: "key", TavilyMCPURL: "https://search.example.com/mcp/", WeatherHome: config.WeatherHomeByIP,
		WeatherForecastURL: "https://forecast.example.com/v1", WeatherGeocodingURL: "https://geo.example.com/v1",
		WeatherIPLocateURL: "https://ip.example.com/json", ModelPricesURL: "https://prices.example.com/api.json",
		ExchangeRatesURL: "https://rates.example.com/daily.xml", PrivacyContact: "someone@example.com"}
	facts := privacyFacts(cloud)
	want := map[string][]string{
		appserver.RecipientLogin:          {"id.example.com"},
		appserver.RecipientModel:          {"api.anthropic.com"},
		appserver.RecipientModelRetention: {"api.anthropic.com"},
		appserver.RecipientWebSearch:      {"search.example.com"},
		appserver.RecipientWeather:        {"forecast.example.com", "geo.example.com", "ip.example.com"},
		appserver.RecipientPublicData:     {"prices.example.com"}, // 没设费用上限：不拉汇率
	}
	if facts.Contact != "someone@example.com" || len(facts.Recipients) != len(want) {
		t.Fatalf("云端：%+v", facts)
	}
	for _, recipient := range facts.Recipients {
		if !slices.Equal(recipient.Hosts, want[recipient.Kind]) {
			t.Errorf("%s：%v，应为 %v", recipient.Kind, recipient.Hosts, want[recipient.Kind])
		}
	}
	if facts.KeepRemoved != cloud.KeepRemoved() {
		t.Errorf("删掉的留多久：%v", facts.KeepRemoved)
	}
	// App、网页的流量经过的网络服务：设了才写，写的是名字
	cloud.PrivacyNetworkService = "Example Tunnel"
	if network := privacyFacts(cloud).Recipients[1]; network.Kind != appserver.RecipientNetwork || !slices.Equal(network.Hosts, []string{"Example Tunnel"}) {
		t.Errorf("网络服务：%+v", network)
	}
	cloud.PrivacyNetworkService = ""
	// 配了难题那一档、免费的搜索用完以后由服务商自己搜的，各多写一段；没有的时候一个字都不提
	cloud.HardLLMModel, cloud.SearchOverflow, cloud.SearchDailyCredits = "hard-model", true, 30
	kinds := []string{}
	for _, recipient := range privacyFacts(cloud).Recipients {
		kinds = append(kinds, recipient.Kind)
		if own := recipient.Kind == appserver.RecipientHardModel || recipient.Kind == appserver.RecipientModelWebSearch; own && !slices.Equal(recipient.Hosts, []string{"api.anthropic.com"}) {
			t.Errorf("%s：%v", recipient.Kind, recipient.Hosts)
		}
	}
	if !slices.Equal(kinds, []string{appserver.RecipientLogin, appserver.RecipientModel, appserver.RecipientModelRetention, appserver.RecipientHardModel, appserver.RecipientWebSearch,
		appserver.RecipientModelWebSearch, appserver.RecipientWeather, appserver.RecipientPublicData}) {
		t.Errorf("顺序：%v", kinds)
	}
	// 别家服务商留多久不知道：不写
	cloud.CloudLLMAPI, cloud.CloudLLMURL, cloud.SearchOverflow = config.CloudAPIOpenAI, "https://llm.example.com/v1", false
	if slices.ContainsFunc(privacyFacts(cloud).Recipients, func(recipient appserver.PrivacyRecipient) bool {
		return recipient.Kind == appserver.RecipientModelRetention
	}) {
		t.Error("别家的不写留 30 天")
	}
	// 日历订阅：密钥、App 的接口、日历三样都有才写（和真的给不给开是同一个判断）
	subscribed := config.ServerSettings{ConnectorKey: "k", AppPublicURL: "https://haro.example.com"}
	for name, c := range map[string]struct {
		adjust func(*config.ServerSettings)
		want   bool
	}{
		"都有":        {func(*config.ServerSettings) {}, true},
		"没设密钥":      {func(s *config.ServerSettings) { s.ConnectorKey = "" }, false},
		"没开 App 接口": {func(s *config.ServerSettings) { s.AppPublicURL = "" }, false},
		"没开日历":      {func(s *config.ServerSettings) { s.ToolGroups = []string{config.ToolGroupMemory} }, false},
	} {
		settings := subscribed
		c.adjust(&settings)
		if got := privacyFacts(settings).OffersCalendarSubscription; got != c.want {
			t.Errorf("日历订阅，%s：%v", name, got)
		}
	}
	local := config.ServerSettings{OIDCIssuer: "https://id.example.com", LLMProvider: config.LLMLocal, ToolGroups: []string{config.ToolGroupMemory}}
	if facts := privacyFacts(local); len(facts.Recipients) != 1 || facts.Recipients[0].Kind != appserver.RecipientLogin {
		t.Errorf("本地模型、没有搜索和天气时只有登录：%+v", facts.Recipients)
	}
}
