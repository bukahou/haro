package appserver

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/connectors"
	"github.com/bukahou/haro/internal/dataexport"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/memoryimport"
	"github.com/bukahou/haro/internal/outgoingmail"
	"github.com/bukahou/haro/internal/servicealerts"
	"github.com/bukahou/haro/internal/sqliteschema"
	"github.com/bukahou/haro/internal/watches"
)

// 隐私政策（GET /api/v1/privacy）：正文在 privacy.json，每种语言一份，节的顺序和标识相同。天数、收到数据的外部服务、
// 常用服务申请的权限、联系邮箱按实际的设置和代码里的值填进去，⛔ 不写死在文字里。
//
//go:embed privacy.json
var builtinPrivacy []byte

// 这几节在固定的段落后面按实际设置补上段落（privacy.json 每种语言都要有）。
const (
	privacyConnectors   = "connectors"    // 每个常用服务一段：申请哪些权限
	privacyThirdParties = "third_parties" // 每个收到数据的外部服务一段
	privacyContact      = "contact"       // 联系方式
	privacyServices     = "services"      // 集群里的服务找管理员：开着入口才有这一节
)

// 收到数据的外部服务的用途（PrivacyRecipient.Kind）：privacy.json 的 recipients 里每种一段说明。
const (
	RecipientLogin      = "login"       // 登录服务
	RecipientModel      = "model"       // 云端模型
	RecipientWebSearch  = "web_search"  // 联网搜索、读网页
	RecipientWeather    = "weather"     // 天气、定位
	RecipientPublicData = "public_data" // 只下载公开数据（汇率、模型价格表）
	// RecipientModelRetention 接着云端模型那一段：服务商把发过去的内容留多久
	RecipientModelRetention = "model_retention"
	// RecipientHardModel 是难题那一档的模型谁能用（配了那一档才有）
	RecipientHardModel = "model_hard"
	// RecipientModelWebSearch 是每天的搜索次数用完以后由云端模型的服务商自己搜（开着才有）
	RecipientModelWebSearch = "model_web_search"
	// RecipientNetwork 是 App、网页的流量经过的网络服务（隧道、CDN）：代码里看不出有没有，由部署的设置写明
	RecipientNetwork = "network"
)

var recipientKinds = []string{RecipientLogin, RecipientModel, RecipientWebSearch, RecipientWeather, RecipientPublicData,
	RecipientModelRetention, RecipientHardModel, RecipientModelWebSearch, RecipientNetwork}

// PrivacyFacts 是隐私政策里照实际设置写的事（由组装服务端的地方按设置给出）。
type PrivacyFacts struct {
	Contact string // 联系邮箱；空 = 没设（正文写请联系管理员）
	// KeepDeletedExpenses 是删掉的账目留多久再彻底删
	KeepDeletedExpenses time.Duration
	// KeepRemoved 是删掉的对话、日程、记忆、背景留多久再彻底删
	KeepRemoved time.Duration
	// PurgesTodos：删掉的要办的事也留 KeepRemoved 再彻底删；false = 只是收起来
	PurgesTodos bool
	// SendsMail：开着替主人发邮件（接入谷歌邮箱时多申请发信）
	SendsMail bool
	// HearsServices：开着集群内的通知入口
	HearsServices bool
	Recipients    []PrivacyRecipient // 开着的、会收到数据的外部服务（按这个顺序列）
}

// PrivacyRecipient 是一个收到数据的外部服务。
type PrivacyRecipient struct {
	Kind  string   // Recipient*
	Hosts []string // 收到数据的主机名（RecipientNetwork 的是服务的名字）
}

type privacySection struct {
	Key        string   `json:"key"`
	Heading    string   `json:"heading"`
	Paragraphs []string `json:"paragraphs"`
}

type privacyText struct {
	Title           string            `json:"title"`
	UpdatedLabel    string            `json:"updated_label"`
	Intro           string            `json:"intro"`
	Sections        []privacySection  `json:"sections"`
	ConnectorPreset string            `json:"connector_preset"` // {name}、{scopes}
	Recipients      map[string]string `json:"recipients"`       // 用途 → 一段说明（{hosts}）
	RecipientsNone  string            `json:"recipients_none"`
	MailSending     string            `json:"mail_sending"` // 开着替主人发邮件时，接在各个常用服务后面
	TodosKept       string            `json:"todos_kept"`   // {removed_todos}：删掉的要办的事只是收起来
	TodosPurged     string            `json:"todos_purged"` // {removed_todos}：也留几天再彻底删
	Contact         string            `json:"contact"`      // {email}
	ContactMissing  string            `json:"contact_missing"`
}

type privacyPolicy struct {
	UpdatedOn string                 `json:"updated_on"`
	Languages map[string]privacyText `json:"languages"`
	updated   time.Time
	languages []string // 默认语言在前，其余按代码排
}

// loadPrivacy 读程序里带的隐私政策，查它和 App 的文字是同一组语言、各语言的节一样、该有的都有。
func loadPrivacy(appTexts *texts) (*privacyPolicy, error) {
	var policy privacyPolicy
	if err := json.Unmarshal(builtinPrivacy, &policy); err != nil {
		return nil, fmt.Errorf("隐私政策: %w", err)
	}
	updated, err := time.Parse(time.DateOnly, policy.UpdatedOn)
	if err != nil {
		return nil, fmt.Errorf("隐私政策的更新日期: %w", err)
	}
	policy.updated = updated
	for code := range policy.Languages {
		if _, ok := appTexts.Languages[code]; !ok {
			return nil, fmt.Errorf("隐私政策：%s 不在 App 的文字里", code)
		}
	}
	reference, ok := policy.Languages[appTexts.Default]
	if !ok {
		return nil, fmt.Errorf("隐私政策：缺默认语言 %s", appTexts.Default)
	}
	keys := sectionKeys(reference.Sections)
	for _, required := range []string{privacyConnectors, privacyThirdParties, privacyContact, privacyServices} {
		if !slices.Contains(keys, required) {
			return nil, fmt.Errorf("隐私政策：缺 %s 这一节", required)
		}
	}
	for code := range appTexts.Languages {
		text, ok := policy.Languages[code]
		if !ok {
			return nil, fmt.Errorf("隐私政策：缺 %s", code)
		}
		if !slices.Equal(sectionKeys(text.Sections), keys) {
			return nil, fmt.Errorf("隐私政策：%s 的节和 %s 不一样", code, appTexts.Default)
		}
		for name, value := range map[string]string{"title": text.Title, "updated_label": text.UpdatedLabel, "intro": text.Intro, "connector_preset": text.ConnectorPreset,
			"recipients_none": text.RecipientsNone, "mail_sending": text.MailSending, "todos_kept": text.TodosKept, "todos_purged": text.TodosPurged, "contact": text.Contact, "contact_missing": text.ContactMissing} {
			if strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf("隐私政策：%s 缺 %s", code, name)
			}
		}
		for _, kind := range recipientKinds {
			if strings.TrimSpace(text.Recipients[kind]) == "" {
				return nil, fmt.Errorf("隐私政策：%s 缺 recipients.%s", code, kind)
			}
		}
		if code != appTexts.Default {
			policy.languages = append(policy.languages, code)
		}
	}
	slices.Sort(policy.languages)
	policy.languages = append([]string{appTexts.Default}, policy.languages...)
	return &policy, nil
}

func sectionKeys(sections []privacySection) []string {
	keys := make([]string, 0, len(sections))
	for _, section := range sections {
		keys = append(keys, section.Key)
	}
	return keys
}

// render 是 language 那一份，填好天数、各常用服务的权限、收到数据的外部服务和联系方式。
func (p *privacyPolicy) render(language string, facts PrivacyFacts, appTexts *texts) appapi.PrivacyPolicy {
	text := p.Languages[language]
	todos := text.TodosKept
	if facts.PurgesTodos {
		todos = fill(text.TodosPurged, map[string]string{"removed_keep_days": daysText(facts.KeepRemoved)})
	}
	values := map[string]string{
		"receipt_keep_days":   strconv.Itoa(int(expenses.ReceiptRetention / (24 * time.Hour))),
		"deletion_grace_days": strconv.Itoa(int(accounts.DeletionGrace / (24 * time.Hour))),
		"export_keep_hours":   strconv.Itoa(int(dataexport.KeepFor / time.Hour)),
		"expense_keep_days":   daysText(facts.KeepDeletedExpenses),
		"removed_keep_days":   daysText(facts.KeepRemoved),
		"removed_todos":       todos,
		"import_keep_days":    daysText(memoryimport.KeepFor),
		"backup_keep_days":    daysText(sqliteschema.MaxBackupAge),
		"confirmation_days":   daysText(brain.KeepConfirmationContent),
		"watch_stopped_days":  daysText(watches.KeepStopped),
		"watch_deleted_days":  daysText(watches.KeepDeleted),

		"service_recovered_days": daysText(servicealerts.KeepRecovered),
		"service_silent_days":    daysText(servicealerts.KeepSilent),
	}
	out := appapi.PrivacyPolicy{Language: language, AvailableLanguages: p.languages, UpdatedOn: openapi_types.Date{Time: p.updated},
		UpdatedLabel: text.UpdatedLabel, Title: text.Title, Intro: text.Intro, Sections: make([]appapi.PrivacySection, 0, len(text.Sections))}
	for _, section := range text.Sections {
		if section.Key == privacyServices && !facts.HearsServices {
			continue
		}
		paragraphs := make([]string, 0, len(section.Paragraphs)+len(facts.Recipients)+len(connectors.Presets))
		for _, paragraph := range section.Paragraphs {
			paragraphs = append(paragraphs, fill(paragraph, values))
		}
		switch section.Key {
		case privacyConnectors:
			scopes := connectors.SendingScopes(facts.SendsMail)
			for _, preset := range connectors.Presets {
				paragraphs = append(paragraphs, fill(text.ConnectorPreset, map[string]string{
					"name":   appTexts.say(language, "connector."+preset.Key+".name", nil),
					"scopes": strings.Join(scopes[preset.Key], ", "),
				}))
			}
			if facts.SendsMail {
				paragraphs = append(paragraphs, fill(text.MailSending, map[string]string{"unsent_days": daysText(outgoingmail.KeepUnsent)}))
			}
		case privacyThirdParties:
			for _, recipient := range facts.Recipients {
				paragraphs = append(paragraphs, fill(text.Recipients[recipient.Kind], map[string]string{"hosts": strings.Join(recipient.Hosts, ", ")}))
			}
			if len(facts.Recipients) == 0 {
				paragraphs = append(paragraphs, text.RecipientsNone)
			}
		case privacyContact:
			if facts.Contact != "" {
				paragraphs = append(paragraphs, fill(text.Contact, map[string]string{"email": facts.Contact}))
			} else {
				paragraphs = append(paragraphs, text.ContactMissing)
			}
		}
		out.Sections = append(out.Sections, appapi.PrivacySection{Key: section.Key, Heading: section.Heading, Paragraphs: paragraphs})
	}
	if facts.Contact != "" {
		out.ContactEmail = &facts.Contact
	}
	return out
}

// fill 把 {名字} 换成值。
func fill(text string, values map[string]string) string {
	for name, value := range values {
		text = strings.ReplaceAll(text, "{"+name+"}", value)
	}
	return text
}

// GetPrivacyPolicy 实现 appapi.StrictServerInterface：lang 优先，没带时按 Accept-Language。
func (s *Server) GetPrivacyPolicy(ctx context.Context, request appapi.GetPrivacyPolicyRequestObject) (appapi.GetPrivacyPolicyResponseObject, error) {
	language := s.languageOf(ctx)
	if request.Params.Lang != nil {
		language = s.texts.pick(*request.Params.Lang)
	}
	return appapi.GetPrivacyPolicy200JSONResponse(s.privacy.render(language, s.opts.Privacy, s.texts)), nil
}
