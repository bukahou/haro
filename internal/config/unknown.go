package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/caarlos0/env/v11"
)

// 名字写错的配置（多一个字母、用了没有的名字）不会报错，只是不起作用：上限写错了名字就等于没有上限。
// 所以启动时把环境里的 HARO_* 都对一遍，不认识的写进日志。

// settingPrefix 是 haro 的配置项的开头。
const settingPrefix = "HARO_"

// readElsewhere 是不在三份配置的结构体里、由别处读的名字。
var readElsewhere = []string{"HARO_VERSION", "HARO_INSTALL_DIR", "HARO_ENV_FILE", "HARO_MODELS_BASE_URL", "HARO_RELEASE_BASE_URL"}

// serviceLink 是 Kubernetes 给 Pod 注入的同一个命名空间里各个 Service 的地址（HARO_WEB_SERVICE_HOST、HARO_WEB_PORT_80_TCP_ADDR
// 之类）：服务的名字以 haro 开头时，变量名也以 HARO_ 开头，不是配置项。
var serviceLink = regexp.MustCompile(`_(SERVICE_HOST|SERVICE_PORT(_[A-Z0-9_]+)?|PORT(_\d+_(TCP|UDP|SCTP)(_(PROTO|PORT|ADDR))?)?)$`)

// testPrefixes 是只给测试、评测用的名字的开头。
var testPrefixes = []string{"HARO_TEST_", "HARO_EVAL_"}

// knownSettings 是三个程序（服务端、终端、haro-asr）认得的全部配置项：它们常共用一份环境，别的程序的不算写错。
func knownSettings() (map[string]bool, error) {
	known := map[string]bool{}
	for _, settings := range []any{&ServerSettings{}, &TerminalSettings{}, &ASRSettings{}} {
		fields, err := env.GetFieldParams(settings)
		if err != nil {
			return nil, err
		}
		for _, field := range fields {
			known[field.Key] = true
		}
	}
	for _, name := range readElsewhere {
		known[name] = true
	}
	for _, setting := range removedSettings { // 删掉的另有提醒
		known[setting.name] = true
	}
	return known, nil
}

// unknownSettingNotes 是环境（NAME=value 的清单）里不认识的 HARO_* 的提醒。
func unknownSettingNotes(environ []string) []string {
	known, err := knownSettings()
	if err != nil {
		return []string{"没能核对配置项的名字：" + err.Error()}
	}
	var notes []string
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(name, settingPrefix) || known[name] || serviceLink.MatchString(name) ||
			slices.ContainsFunc(testPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			continue
		}
		notes = append(notes, fmt.Sprintf("不认识的配置项 %s：不起作用，看看名字是不是写错了", name))
	}
	slices.Sort(notes)
	return notes
}
