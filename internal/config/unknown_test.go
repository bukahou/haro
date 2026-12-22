package config

import (
	"math"
	"strings"
	"testing"
)

// 名字写错的配置项要提醒；认得的（三个程序的）、已经另有提醒的、测试用的、Kubernetes 注入的不提醒。
func TestUnknownSettingsAreReported(t *testing.T) {
	notes := unknownSettingNotes([]string{"HARO_RESEARCH_DAILY_CAPS=100", "HARO_RESEARCH_DAILY_CAP=100", "HARO_SERVER_URL=x", "HARO_ASR_LISTEN=x",
		"HARO_WEATHER=1", "HARO_TEST_X=1", "HARO_WEB_SERVICE_HOST=10.0.0.1", "HARO_SERVER_LB_PORT_8080_TCP_ADDR=10.0.0.1", "HARO_WEB_PORT=tcp://10.0.0.1:80",
		"HARO_WEB_SERVICE_PORT_HTTP=80", "PATH=/bin"})
	if len(notes) != 1 || !strings.Contains(notes[0], "HARO_RESEARCH_DAILY_CAPS") {
		t.Errorf("提醒：%q", notes)
	}
}

// 上限写成 NaN、Inf（能解析成数）要拒绝：当上限用就等于没有上限。
func TestCapsMustBeFinite(t *testing.T) {
	for _, value := range []float64{math.NaN(), math.Inf(1)} {
		if positive("HARO_MONTHLY_CAP", value) == nil || notNegative("HARO_RESEARCH_DAILY_CAP", value) == nil {
			t.Errorf("%v 应拒绝", value)
		}
	}
	if positive("HARO_MONTHLY_CAP", 3000.0) != nil || notNegative("HARO_RESEARCH_DAILY_CAP", 0.0) != nil {
		t.Error("平常的数照收")
	}
}
