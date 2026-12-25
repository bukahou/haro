package brain

import (
	"context"
	"strings"
	"testing"
)

// 分账号的终端只认本人：别人的声音是访客、不算声纹确认、名字不告诉终端；不分账号时照旧。
func TestResidents(t *testing.T) {
	account := Residents{Owner: "account:a", Guest: "account:a:guest"}
	for _, check := range []struct {
		residents          Residents
		speaker, person    string
		verified           bool
		reported, briefing string
	}{
		{account, "account:a", "account:a", true, "account:a", "现在说话的是这台终端的主人（按声纹认出）。"},
		{account, "主人", "account:a:guest", false, "account:a:guest", ""},
		{Residents{}, "主人", "主人", true, "主人", "现在说话的是：主人（按声纹认出）。"},
	} {
		person := check.residents.personFor(check.speaker)
		if person != check.person || check.residents.verified(check.speaker) != check.verified ||
			check.residents.reported(check.speaker) != check.reported || check.residents.speakerLine(person, true) != check.briefing {
			t.Errorf("%+v 说话的是 %q：算成 %q、确认 %v、告诉终端 %q、说明 %q", check.residents, check.speaker, person,
				check.residents.verified(check.speaker), check.residents.reported(check.speaker), check.residents.speakerLine(person, true))
		}
		// 声纹没算出来、接着他的对话的那一句：不说成认出了
		if unsure := check.residents.speakerLine(person, false); (unsure == "") != (check.briefing == "") || strings.Contains(unsure, "按声纹认出") || check.briefing != "" && !strings.Contains(unsure, "没认出是谁说的") {
			t.Errorf("没认出的那一句：%q", unsure)
		}
	}
	if account.shared() != "account:a:guest" || (Residents{}).shared() != SharedPerson {
		t.Error("还没认出时用的人")
	}
	if account.reported("") != "" || account.verified("") {
		t.Error("没认出的照旧")
	}
}

// 别的账号的终端：声纹报的是本人的声纹名（account-<编号>）时算本人、算声纹确认；别的声音算访客。
func TestResidentsOwnerVoice(t *testing.T) {
	r := Residents{Owner: "account:a1", Guest: "account:a1:guest", OwnerVoice: "account-a1"}
	if got := r.personFor("account-a1"); got != "account:a1" || !r.verified("account-a1") {
		t.Errorf("本人：%q %v", got, r.verified("account-a1"))
	}
	if got := r.personFor("主人"); got != "account:a1:guest" || r.verified("主人") {
		t.Errorf("别人：%q %v", got, r.verified("主人"))
	}
}

// 管理员的终端：别的账号的人登记过的声纹算访客，不算声纹确认；家里人照旧。
func TestOtherAccountsAreVisitors(t *testing.T) {
	r := Residents{OtherAccount: func(speaker string) bool { return speaker == "account-b" }}
	if person := r.personFor("account-b"); person != VisitorPerson || r.verified("account-b") || r.speakerLine(person, true) != "" ||
		r.reported("account-b") != VisitorPerson {
		t.Errorf("别的账号的人：算成 %q、确认 %v、告诉终端 %q", person, r.verified("account-b"), r.reported("account-b"))
	}
	if r.personFor("主人") != "主人" || !r.verified("主人") {
		t.Error("家里人照旧")
	}
}

// personalTools 是一个人接了一个连接器、有一个工具。
type personalTools struct{ owner string }

func (personalTools) NotAccepted(string) {}

func (p personalTools) SpecsFor(person string) []ToolSpec {
	if person != p.owner {
		return nil
	}
	return []ToolSpec{{Name: "gmail_search_threads"}}
}
func (personalTools) CallFor(context.Context, string, ToolCall) (string, error) { return "", nil }

type builtinTools struct{}

func (builtinTools) Specs() []ToolSpec                              { return []ToolSpec{{Name: "get_weather"}} }
func (builtinTools) Call(context.Context, ToolCall) (string, error) { return "", nil }

// 连接器的工具只给声纹认出的本人：访客、全家共用、没认准的都不给；自带的工具照常。
func TestConnectorToolsOnlyForVerifiedOwner(t *testing.T) {
	residents := Residents{Owner: "account:a1", Guest: "account:a1:guest"}
	names := func(person string, verified bool) []string {
		s := &Session{parts: Components{Tools: builtinTools{}, Connectors: personalTools{owner: person}, Residents: residents}}
		s.useConnectorsOf(person, verified)
		var got []string
		for _, spec := range s.toolboxSpecs() {
			got = append(got, spec.Name)
		}
		return got
	}
	if got := names("account:a1", true); len(got) != 2 || got[1] != "gmail_search_threads" {
		t.Errorf("本人：%v", got)
	}
	for _, check := range []struct {
		person   string
		verified bool
	}{{"account:a1", false}, {"account:a1:guest", true}, {SharedPerson, true}} {
		if got := names(check.person, check.verified); len(got) != 1 || got[0] != "get_weather" {
			t.Errorf("%+v：%v", check, got)
		}
	}
}
