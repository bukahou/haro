package main

import (
	"net/url"
	"slices"

	"github.com/bukahou/haro/internal/appserver"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/llm"
)

// privacyFacts 是隐私政策里照实际设置写的事：联系邮箱，以及会收到数据的外部服务。
// 每一项开不开的条件和组装那一处用的是同一个判断（UsesCloudLLM、connectWebSearch、weatherHome、exchangeRates、OwnWebSearch）。
func privacyFacts(settings config.ServerSettings) appserver.PrivacyFacts {
	facts := appserver.PrivacyFacts{Contact: settings.PrivacyContact, KeepDeletedExpenses: settings.KeepDeleted(config.KeptExpenses), KeepRemoved: settings.KeepRemoved(), SendsMail: settings.SendsMail(),
		HearsServices: settings.NotifyListen != "", OffersCalendarSubscription: settings.OffersCalendarSubscription()}
	add := func(kind string, addresses ...string) {
		var hosts []string
		for _, address := range addresses {
			if host := hostOf(address); host != "" && !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
		}
		if len(hosts) > 0 {
			facts.Recipients = append(facts.Recipients, appserver.PrivacyRecipient{Kind: kind, Hosts: hosts})
		}
	}
	add(appserver.RecipientLogin, settings.OIDCIssuer)
	if settings.PrivacyNetworkService != "" {
		facts.Recipients = append(facts.Recipients, appserver.PrivacyRecipient{Kind: appserver.RecipientNetwork, Hosts: []string{settings.PrivacyNetworkService}})
	}
	if settings.UsesCloudLLM() {
		address := settings.CloudLLMURL
		if settings.CloudLLMAPI == config.CloudAPIAnthropic {
			address = llm.ClaudeAPIURL(settings.CloudLLMURL)
		}
		add(appserver.RecipientModel, address)
		if settings.CloudLLMAPI == config.CloudAPIAnthropic { // 留多久是这家服务商的规矩，别家的不知道
			add(appserver.RecipientModelRetention, address)
		}
		if settings.HardLLMModel != "" {
			add(appserver.RecipientHardModel, address)
		}
	}
	if settings.TavilyAPIKey != "" {
		add(appserver.RecipientWebSearch, settings.TavilyMCPURL)
		if settings.OwnWebSearch() {
			add(appserver.RecipientModelWebSearch, llm.ClaudeAPIURL(settings.CloudLLMURL))
		}
	}
	if settings.ToolGroupOn(config.ToolGroupWeather) {
		weather := []string{settings.WeatherForecastURL, settings.WeatherGeocodingURL}
		if home, _ := settings.WeatherHomePlace(); home.ByIP {
			weather = append(weather, settings.WeatherIPLocateURL)
		}
		if settings.WeatherBackup == config.WeatherBackupJMA {
			weather = append(weather, settings.WeatherJMAURL, settings.WeatherReverseGeocoderURL)
		}
		add(appserver.RecipientWeather, weather...)
	}
	var public []string
	if settings.HasSpendingCaps() {
		public = append(public, settings.ExchangeRatesURL)
	}
	if settings.UsesCloudLLM() {
		public = append(public, settings.ModelPricesURL)
	}
	add(appserver.RecipientPublicData, public...)
	return facts
}

// hostOf 是地址里的主机名（解析不了、没有主机时为空）。
func hostOf(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}
