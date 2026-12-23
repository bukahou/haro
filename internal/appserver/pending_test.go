package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/money"
)

// brokenRegistry 是读不出登记的那份。
type brokenRegistry struct{ TerminalRegistry }

func (brokenRegistry) PendingRegistrations(context.Context) ([]accounts.PendingRegistration, error) {
	return nil, errors.New("disk I/O error")
}

func newPendingFixture(t *testing.T, adjust ...func(*Options)) (fixture, *scriptedParser, string) {
	t.Helper()
	books, err := expenses.OpenStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = books.Close() })
	images, err := attachments.OpenFiles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parser := &scriptedParser{}
	service := expenses.NewService(t.Context(), expenses.Options{Store: books, Images: images, Parser: parser, Location: time.UTC, Logger: quietLogger})
	f := newChatFixtureWith(t, echoModel{}, nil, append([]func(*Options){func(options *Options) { options.Expenses = service }}, adjust...)...)
	return f, parser, f.member(t, "客人")
}

// propose 放一次等 person 确认的操作（valid 之后过期）。
func (f fixture) propose(t *testing.T, person, thread, id, source, tool string, valid time.Duration, items ...brain.ActionItem) {
	t.Helper()
	now := time.Now()
	if err := f.conversations.AddConfirmation(brain.ConfirmationRecord{Person: person, Thread: thread, ActionID: id, Source: source, Tool: tool, Items: items,
		Arguments: []byte(`{}`), ProposedAt: now.Add(-time.Minute), ExpiresAt: now.Add(valid), State: brain.ConfirmationOpen}); err != nil {
		t.Fatal(err)
	}
}

// waiting 是清单里的几条：哪一类、标题、说明、补的一句（钟点换成占位）、点了去哪；顺便核对总数和概览里的一样。
func (f fixture) waiting(t *testing.T, token, language string) ([]string, map[string]any) {
	t.Helper()
	status, list := f.call(t, "GET", "/api/v1/pending", token, "", "Accept-Language", language)
	if status != http.StatusOK {
		t.Fatalf("%d %v", status, list)
	}
	var lines []string
	for _, item := range list["items"].([]any) {
		item := item.(map[string]any)
		note := fmt.Sprint(item["note"])
		if expires, err := time.Parse(time.RFC3339, fmt.Sprint(item["expires_at"])); err == nil {
			note = strings.NewReplacer(phrasesOf(t).TimeText(language, expires, expires, false), "<钟点>", expires.Local().Format("15:04"), "<钟点>").Replace(note)
		}
		target := item["target"].(map[string]any)
		lines = append(lines, fmt.Sprintf("%v｜%v｜%v｜%s｜%v", item["kind"], item["title"], item["detail"], note, target["screen"]))
	}
	_, overview := f.call(t, "GET", "/api/v1/me/overview", token, "")
	pending := overview["pending"].(map[string]any)
	if pending["total"] != list["total"] || pending["partial"] != (len(list["unavailable"].([]any)) > 0) {
		t.Errorf("概览里 %v，清单里一共 %v、看不了 %v", pending, list["total"], list["unavailable"])
	}
	return lines, list
}

// 几类合在一个清单里：有时效的在前，标题、说明、点了去哪都写好了；家里提出的也在里面；过期的、别人的不在。管理员才处理的，别的账号看不到，
// 总数里也没有。概览里的总数和清单一样。
func TestPendingList(t *testing.T) {
	f, parser, guest := newPendingFixture(t)
	if lines, list := f.waiting(t, f.adminKey.AccessToken, "zh"); len(lines) != 0 || list["total"] != float64(0) {
		t.Errorf("什么都没有：%v", list)
	}
	day := time.Date(2099, 12, 24, 0, 0, 0, 0, time.UTC)
	record := func(label string) brain.ActionItem { return brain.ActionItem{Label: label, At: day, AllDay: true} }
	f.propose(t, "主人", brain.VoiceThread, "act_1", brain.ViaTerminal, "delete_calendar_event", 5*time.Minute, record("看牙医"))
	f.propose(t, "主人", "t1", "act_1", brain.ViaApp, "forget", 5*time.Minute, brain.ActionItem{Label: "甲"}, brain.ActionItem{Label: "乙"}, brain.ActionItem{Label: "丙"},
		brain.ActionItem{Label: "丁"})
	f.propose(t, "主人", "t1", "act_2", brain.ViaApp, "mail__send", 5*time.Minute, brain.ActionItem{Kind: brain.ItemService, Label: "邮箱", Detail: "send"},
		brain.ActionItem{Kind: brain.ItemArgument, Label: "to", Detail: "someone"})
	f.propose(t, "主人", "t1", "act_3", brain.ViaApp, "forget", -time.Second, brain.ActionItem{Label: "过期的"})
	guestPerson, err := f.store.BySubject(t.Context(), "sub-客人")
	if err != nil {
		t.Fatal(err)
	}
	f.propose(t, guestPerson.OwnerPerson, brain.VoiceThread, "act_1", brain.ViaApp, "delete_expense", 5*time.Minute, brain.ActionItem{Label: "便利店", Amount: money.Of(500, "JPY")})
	if _, err := f.store.StartRegistration(t.Context(), "厨房", "v0.5.0", "192.168.1.20", ""); err != nil {
		t.Fatal(err)
	}
	_, _ = f.store.ResolveLogin(t.Context(), "sub-new", "新来的", "")
	for _, unreadable := range []bool{false, true} {
		parser.unreadable.Store(unreadable)
		var receipt map[string]any
		_, _, body := f.raw(t, "POST", "/api/v1/receipts", "image/png", pngImage(t))
		_ = json.Unmarshal(body, &receipt)
		f.waitReceipt(t, receipt["receipt_id"].(string))
	}

	lines, list := f.waiting(t, f.adminKey.AccessToken, "zh")
	registered, err := f.store.PendingRegistrations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"confirmation｜删日程｜看牙医，2099年12月24日｜家里提出的，<钟点> 前有效｜conversation",
		"confirmation｜忘掉记下的事｜甲；乙；丙……一共 4 条｜<钟点> 前有效｜conversation",
		"confirmation｜用工具｜外部服务「邮箱」，工具 send｜<钟点> 前有效｜conversation",
		"terminal｜新终端等你批｜厨房，编号 " + registered[0].ShortID + "｜从家里的网络登记，<钟点> 前有效｜terminal_approvals",
		"account｜新账号等你同意｜新来的｜<nil>｜accounts",
		"receipt｜小票没读成｜看不清这张图，或者看不出是小票。请重拍一张。｜<nil>｜receipt",
		"receipt｜小票等你核对｜ロピア，198 日元｜有几处看不准，核对时留意｜receipt"}
	slices.Sort(lines[len(lines)-2:]) // 两张是同一秒交的，先后不一定
	slices.Sort(want[len(want)-2:])
	if !slices.Equal(lines, want) || list["total"] != float64(7) {
		t.Errorf("管理员的 %v 件：\n%s\n应是\n%s", list["total"], strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	var targets []string
	seen := map[any]bool{}
	for _, item := range list["items"].([]any) {
		item := item.(map[string]any)
		seen[item["pending_id"]] = true
		target := item["target"].(map[string]any)
		targets = append(targets, fmt.Sprint(target["conversation_id"], "/", target["action_id"], " ", target["terminal_id"] == registered[0].ID, target["account_id"] != nil, target["receipt_id"] != nil))
	}
	if len(seen) != 7 || !slices.Equal(targets, []string{"voice/act_1 false false false", "t1/act_1 false false false", "t1/act_2 false false false",
		"<nil>/<nil> true false false", "<nil>/<nil> false true false", "<nil>/<nil> false false true", "<nil>/<nil> false false true"}) {
		t.Errorf("点了去哪：%q", targets)
	}
	if lines, _ := f.waiting(t, f.adminKey.AccessToken, "en"); lines[0] != "confirmation｜"+phrasesOf(t).ToolLabel("en", brain.ToolCall{Name: "delete_calendar_event"}, "")+
		"｜看牙医, 2099-12-24｜Asked at home, valid until <钟点>｜conversation" {
		t.Errorf("英语：%q", lines[0])
	}
	if lines, list := f.waiting(t, guest, "zh"); !slices.Equal(lines, []string{"confirmation｜删账｜便利店，500 日元｜<钟点> 前有效｜conversation"}) || list["total"] != float64(1) {
		t.Errorf("别的账号：%q %v", lines, list["total"])
	}
}

// 没有动哪一条、只有改哪一项的（怎么找主人）：说明写哪一项从什么改成什么。
func TestPendingListSaysWhichFieldChanges(t *testing.T) {
	f, _, _ := newPendingFixture(t)
	f.propose(t, "主人", "t1", "act_1", brain.ViaApp, "set_how_to_reach_owner", 5*time.Minute, brain.ActionItem{Kind: brain.ItemField, Label: brain.FieldReach + "reminder",
		Was: brain.ItemValue{Phrase: brain.PhraseReachRoute + "speak"}, Now: brain.ItemValue{Phrase: brain.PhraseReachRoute + "app"}})
	want := []string{"confirmation｜改怎么找你｜自己定的提醒：家里说出来 → 家里不出声，只放在 App｜<钟点> 前有效｜conversation"}
	if lines, _ := f.waiting(t, f.adminKey.AccessToken, "zh"); !slices.Equal(lines, want) {
		t.Errorf("%q", lines)
	}
}

// 多得列不完的：清单里最多 50 件，总数照实。
func TestPendingListIsCapped(t *testing.T) {
	f, _, _ := newPendingFixture(t)
	for i := range pendingPerKind + 3 {
		f.propose(t, "主人", "t1", fmt.Sprint("act_", i), brain.ViaApp, "forget", 5*time.Minute)
	}
	if lines, list := f.waiting(t, f.adminKey.AccessToken, "zh"); len(lines) != pendingPerKind || list["total"] != float64(pendingPerKind+3) {
		t.Errorf("列了 %d 件，总数 %v", len(lines), list["total"])
	}
}

// 哪一类读不出来只少哪一类，写明；管理员才有的那几类读不出来，别的账号也不知道。
func TestPendingWithoutOneSource(t *testing.T) {
	unavailable := func(list map[string]any) []string {
		var notes []string
		for _, each := range list["unavailable"].([]any) {
			each := each.(map[string]any)
			notes = append(notes, fmt.Sprint(each["kind"], "：", each["note"]))
		}
		return notes
	}
	noReceipts := []string{"receipt：小票现在看不了：存它的数据库打不开"}
	for name, adjust := range map[string]func(*Options){
		"账目的库关着": func(options *Options) {
			options.Expenses, options.Unavailable = nil, []appapi.UnavailableFeature{appapi.UnavailableFeatureExpenses}
		},
		"账目的库里面坏了": func(options *Options) { options.Expenses = brokenBooks{} },
	} {
		f, _, guest := newPendingFixture(t, adjust)
		f.propose(t, "主人", brain.VoiceThread, "act_1", brain.ViaTerminal, "forget", time.Minute)
		if lines, list := f.waiting(t, f.adminKey.AccessToken, "zh"); len(lines) != 1 || list["total"] != float64(1) || !slices.Equal(unavailable(list), noReceipts) {
			t.Errorf("%s：%q %v", name, lines, list["unavailable"])
		}
		if _, list := f.waiting(t, guest, "zh"); !slices.Equal(unavailable(list), noReceipts) {
			t.Errorf("%s，别的账号：%v", name, list["unavailable"])
		}
	}
	f, _, guest := newPendingFixture(t, func(options *Options) { options.Registry = brokenRegistry{} })
	if _, list := f.call(t, "GET", "/api/v1/pending", f.adminKey.AccessToken, ""); !slices.Equal(unavailable(list), []string{"terminal：等着批的终端现在读不出来，请稍后再看"}) {
		t.Errorf("管理员：%v", list)
	}
	if _, list := f.call(t, "GET", "/api/v1/pending", guest, ""); len(unavailable(list)) != 0 || list["total"] != float64(0) {
		t.Errorf("别的账号不该知道：%v", list)
	}
}
