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
		appserver.RecipientLogin:      {"id.example.com"},
		appserver.RecipientModel:      {"api.anthropic.com"},
		appserver.RecipientWebSearch:  {"search.example.com"},
		appserver.RecipientWeather:    {"forecast.example.com", "geo.example.com", "ip.example.com"},
		appserver.RecipientPublicData: {"prices.example.com"}, // 没设费用上限：不拉汇率
	}
	if facts.Contact != "someone@example.com" || len(facts.Recipients) != len(want) {
		t.Fatalf("云端：%+v", facts)
	}
	for _, recipient := range facts.Recipients {
		if !slices.Equal(recipient.Hosts, want[recipient.Kind]) {
			t.Errorf("%s：%v，应为 %v", recipient.Kind, recipient.Hosts, want[recipient.Kind])
		}
	}
	local := config.ServerSettings{OIDCIssuer: "https://id.example.com", LLMProvider: config.LLMLocal, ToolGroups: []string{config.ToolGroupMemory}}
	if facts := privacyFacts(local); len(facts.Recipients) != 1 || facts.Recipients[0].Kind != appserver.RecipientLogin {
		t.Errorf("本地模型、没有搜索和天气时只有登录：%+v", facts.Recipients)
	}
}
