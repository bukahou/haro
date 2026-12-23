package appserver

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/household"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memorybook"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/tools"
)

// memoryFixture 是记忆页连着真的库、真的工具；模型照脚本走。
type memoryFixture struct {
	fixture
	keeper *memory.Keeper
	notes  *notes.SQLiteStore
	pool   *backstory.Service
}

func newMemoryFixture(t *testing.T, replies ...braintest.Reply) *memoryFixture {
	return newMemoryFixtureWith(t, func(*memoryFixture, *Options) {}, replies...)
}

func newMemoryFixtureWith(t *testing.T, more func(m *memoryFixture, options *Options), replies ...braintest.Reply) *memoryFixture {
	t.Helper()
	const month = 30 * 24 * time.Hour
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	kept := retention.NewWindow(month, 0, time.Now)
	remembered, err := notes.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "notes.db"), notes.WithRetention(kept))
	must(err)
	t.Cleanup(func() { _ = remembered.Close() })
	m := &memoryFixture{notes: remembered, keeper: memory.NewKeeper(remembered, nil, nil, 50, quietLogger)}
	book := memorybook.NewBook(memorybook.Options{Notes: m.keeper, Retention: kept, Logger: quietLogger})
	box, err := tools.NewToolbox(t.Context(), quietLogger, tools.MemoryTools(m.keeper, book, time.Local, quietLogger))
	must(err)
	t.Cleanup(box.Close)
	m.fixture = newChatFixtureWith(t, &scriptedModel{braintest.NewModel(t, replies...)}, box, func(options *Options) {
		options.Memory, options.MemoryBook, options.KeepRemovedDays = m.keeper, book, 30
		store := options.Accounts.(*accounts.Store)
		account, err := store.BySubject(t.Context(), "sub-owner")
		must(err)
		families, err := household.Open(t.Context(), store, household.Admin{AccountID: account.ID, OwnerPerson: "主人"}, household.Defaults{}, quietLogger)
		must(err)
		options.Household = families
		more(m, options)
	})
	m.pool, err = backstory.Open(t.Context(), m.conversations, nil, time.Hour, quietLogger)
	must(err)
	m.pool.KeepRemovedFor(kept)
	m.keeper.UseAutoMemory(m.pool.AutoMemory)
	book.Background, book.Conversations = m.pool, m.conversations
	return m
}

func (m *memoryFixture) owner(t *testing.T, method, path, body string, want int) map[string]any {
	t.Helper()
	status, answer := m.call(t, method, path, m.adminKey.AccessToken, body, "Accept-Language", "zh")
	if status != want {
		t.Fatalf("%s %s：%d %v", method, path, status, answer)
	}
	return answer
}

// texts 是一组 MemoryItem 的内容。
func itemTexts(value any) (texts []string) {
	list, _ := value.([]any)
	for _, item := range list {
		texts = append(texts, item.(map[string]any)["text"].(string))
	}
	return texts
}

func groupOf(page map[string]any, key memorytopic.Topic) map[string]any {
	for _, group := range page["groups"].([]any) {
		if group := group.(map[string]any); group["key"] == string(key) {
			return group
		}
	}
	return nil
}

// 从对话里记下来，到记忆页上看、改、去掉、找回、看过了；「你记得我什么」出入口；「刚才那段别记」；App 里点别记。
func TestMemoryPageOverHTTP(t *testing.T) {
	m := newMemoryFixture(t,
		braintest.Call(tools.RememberTool, map[string]any{"content": "对花生过敏", "source": "owner", "carry": "essential", "group": "you"}), braintest.Say("记住了。"),
		braintest.Call(tools.RememberTool, map[string]any{"content": "在学潜水", "source": "model", "group": "乱写的"}), braintest.Say("好玩。"),
		braintest.Call(tools.ShowMemoryTool, nil), braintest.Say("我记得你对花生过敏，在学潜水。"),
		braintest.Call(tools.SkipTurnsTool, map[string]any{"turns": 2}), braintest.Say("好，不记。"))
	ctx := t.Context()
	page := m.owner(t, "GET", "/api/v1/memory", "", 200)
	if groups := page["groups"].([]any); len(groups) != 5 || groups[0].(map[string]any)["title"] != "你" || page["attention"] != nil || page["recent"].(map[string]any)["unseen"] != 0.0 {
		t.Fatalf("空的一页：%v", page)
	}
	texts := groupOf(page, memorytopic.Home)["texts"].([]any)
	if len(texts) != 1 || texts[0].(map[string]any)["field"] != "household" || texts[0].(map[string]any)["text"] != "" {
		t.Errorf("还没写的大段也给：%v", texts)
	}
	m.owner(t, "PUT", "/api/v1/me/profile", `{"household":"养了一只猫\n猫叫小橘","owner":"程序员"}`, 200)
	send := func(text, blocks string) []map[string]any {
		t.Helper()
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second))) // 哪一轮按说话的时间（秒）认
		status, events := m.events(t, "/api/v1/conversations/voice/messages"+blocks, m.adminKey.AccessToken, `{"text":"`+text+`"}`)
		if status != 200 {
			t.Fatalf("%d %v", status, events)
		}
		return events
	}
	send("记住我对花生过敏", "")
	send("最近在学潜水", "")
	page = m.owner(t, "GET", "/api/v1/memory", "", 200)
	you := groupOf(page, memorytopic.You)["items"].([]any)
	if !slices.Equal(itemTexts(you), []string{"对花生过敏"}) {
		t.Fatalf("你：%v", you)
	}
	peanut := you[0].(map[string]any)
	source, _ := peanut["source"].(map[string]any)
	if peanut["origin"] != "owner" || peanut["origin_label"] != "你说的" || peanut["carry_label"] != "永远带着" || peanut["is_new"] != false || source["conversation_id"] != "voice" || source["seq"] != 1.0 ||
		!strings.Contains(fmt.Sprint(peanut["source_label"]), "主对话里说的") {
		t.Errorf("%v", peanut)
	}
	recent := page["recent"].(map[string]any)
	if recent["unseen"] != 1.0 || !slices.Equal(itemTexts(recent["items"]), []string{"在学潜水"}) || !slices.Equal(itemTexts(groupOf(page, memorytopic.Kept)["items"]), []string{"在学潜水"}) {
		t.Errorf("最近新记的：%v", recent)
	}
	diving := recent["items"].([]any)[0].(map[string]any)["item_id"].(string)
	if overview := m.owner(t, "GET", "/api/v1/me/overview", "", 200)["memory"].(map[string]any); overview["unseen"] != 1.0 {
		t.Errorf("概览：%v", overview)
	}
	if seen := m.owner(t, "POST", "/api/v1/memory/seen", `{"item_ids":["`+diving+`","没有的"]}`, 200); seen["unseen"] != 0.0 {
		t.Errorf("看过了：%v", seen)
	}
	edited := m.owner(t, "PATCH", "/api/v1/memory/items/"+diving, `{"text":"在考潜水证","group":"recent","carry":"usual"}`, 200)
	if edited["text"] != "在考潜水证" || edited["group"] != "recent" || edited["origin"] != "owner" || edited["carry"] != "usual" || edited["edited_at"] == nil {
		t.Errorf("改：%v", edited)
	}
	for body, pointer := range map[string]string{`{"group":"没有的"}`: "#/group", `{"carry":"always"}`: "#/carry", `{"text":"  "}`: "#/text"} {
		if answer := m.owner(t, "PATCH", "/api/v1/memory/items/"+diving, body, 400); answer["errors"].([]any)[0].(map[string]any)["pointer"] != pointer {
			t.Errorf("%s：%v", body, answer)
		}
	}
	if found := m.owner(t, "GET", "/api/v1/memory/search?q=%E5%B0%8F%E6%A9%98", "", 200)["items"].([]any); len(found) != 1 || found[0].(map[string]any)["text"] != "猫叫小橘" || found[0].(map[string]any)["can_edit"] != false {
		t.Errorf("搜到大段里的一行：%v", found)
	}
	if found := m.owner(t, "GET", "/api/v1/memory/search?q=%E6%BD%9C%E6%B0%B4", "", 200)["items"]; !slices.Equal(itemTexts(found), []string{"在考潜水证"}) {
		t.Errorf("搜：%v", found)
	}

	// 「你记得我什么」：没写认得的客户端看不到入口
	card := func(events []map[string]any) map[string]any {
		for _, event := range events {
			if event["type"] == "memory" {
				return event["memory"].(map[string]any)
			}
		}
		return nil
	}
	if shown := card(send("你记得我什么", "?blocks=memory")); shown == nil || shown["title"] != "haro 记得的" || !strings.Contains(fmt.Sprint(shown["detail"]), "一共 2 条") {
		t.Errorf("流里的入口：%v", shown)
	}
	blocks := func(query string) (types []string, turns []any) {
		turns = m.owner(t, "GET", "/api/v1/conversations/voice/turns"+query, "", 200)["turns"].([]any)
		for _, block := range turns[len(turns)-1].(map[string]any)["reply"].([]any) {
			types = append(types, block.(map[string]any)["type"].(string))
		}
		return types, turns
	}
	if types, _ := blocks("?blocks=memory"); !slices.Contains(types, "memory") {
		t.Errorf("对话里的入口：%v", types)
	}
	if types, _ := blocks(""); slices.Contains(types, "memory") {
		t.Errorf("旧的客户端不该看到：%v", types)
	}

	// 「刚才那段别记」：前两轮（潜水、你记得我什么）和这一句
	send("刚才那段别记", "")
	page = m.owner(t, "GET", "/api/v1/memory", "", 200)
	if removed := page["removed"].(map[string]any); !slices.Equal(itemTexts(removed["items"]), []string{"在考潜水证"}) || !strings.Contains(fmt.Sprint(removed["note"]), "30 天") ||
		removed["items"].([]any)[0].(map[string]any)["restorable_until"] == nil {
		t.Errorf("去掉的：%v", removed)
	}
	_, turns := blocks("")
	var kept []any
	for _, turn := range turns {
		kept = append(kept, turn.(map[string]any)["remembering"].(map[string]any)["remember"])
	}
	if !slices.Equal(kept, []any{true, false, false, false}) {
		t.Errorf("哪几轮记：%v", kept)
	}
	restored := m.owner(t, "POST", "/api/v1/memory/items/"+diving+"/restore", "", 200)
	if restored["removed_at"] != nil || restored["can_edit"] != true {
		t.Errorf("找回：%v", restored)
	}
	result := m.owner(t, "POST", "/api/v1/conversations/voice/remembering", `{"seqs":[1,99],"remember":false}`, 200)
	if fmt.Sprint(result["seqs"]) != "[1]" || !slices.Equal(itemTexts(result["removed"]), []string{"对花生过敏"}) || !strings.Contains(fmt.Sprint(result["note"]), "1 条") {
		t.Errorf("App 里点别记：%v", result)
	}
	m.owner(t, "POST", "/api/v1/conversations/voice/remembering", `{"seqs":[1,2],"remember":true}`, 200)
	// 原来就记着、在那一轮里改了的：改回去，写明
	first, err := m.conversations.TurnTimes(ctx, "主人", []int64{2})
	if err != nil || len(first) != 1 {
		t.Fatalf("%v %v", first, err)
	}
	job, err := m.keeper.Remember(ctx, "主人", memory.Input{Content: "在上班", Source: notes.SourceOwner, Carry: memory.CarryNone})
	if err != nil {
		t.Fatal(err)
	}
	quitting := "打算辞职"
	if _, err := m.keeper.Update(brain.WithTurnPlace(ctx, brain.TurnPlace{Thread: brain.VoiceThread, At: first[2]}), "主人", job.ID, &quitting, nil); err != nil {
		t.Fatal(err)
	}
	result = m.owner(t, "POST", "/api/v1/conversations/voice/remembering", `{"seqs":[2],"remember":false}`, 200)
	if !slices.Equal(itemTexts(result["reverted"]), []string{"在上班"}) || !strings.Contains(fmt.Sprint(result["note"]), "改回了原来的") {
		t.Errorf("改回去：%v", result)
	}
	m.owner(t, "POST", "/api/v1/conversations/voice/remembering", `{"seqs":[2],"remember":true}`, 200)
	m.owner(t, "POST", "/api/v1/conversations/voice/remembering", `{"seqs":[99],"remember":false}`, 404)
	m.owner(t, "POST", "/api/v1/conversations/没有的/remembering", `{"seqs":[1],"remember":false}`, 404)
	m.owner(t, "POST", "/api/v1/conversations/voice/remembering", `{"seqs":[1,2,3,4,5,6,7,8,9,10,11],"remember":false}`, 400)

	// 开关：说明写明已经记下的照样用
	if auto := m.owner(t, "PATCH", "/api/v1/memory/settings", `{"auto":false}`, 200); auto["enabled"] != false || !strings.Contains(fmt.Sprint(auto["note"]), "已经记下的照样用") ||
		!strings.Contains(fmt.Sprint(auto["note"]), "家里别人说的照样会记") {
		t.Errorf("关掉：%v", auto)
	}
	// 背景：不能改成别的带法；去掉、找回
	if err := m.conversations.ReplaceGenerated(ctx, "主人", []conversationstore.BackstoryItem{{ID: "b1", Text: "想换工作", Topic: memorytopic.Recent}}, nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	m.owner(t, "PATCH", "/api/v1/memory/items/back-b1", `{"carry":"none"}`, 400)
	m.owner(t, "DELETE", "/api/v1/memory/items/back-b1", "", 204)
	m.owner(t, "DELETE", "/api/v1/memory/items/back-b1", "", 404)
	m.owner(t, "POST", "/api/v1/memory/items/back-b1/restore", "", 200)
	if status, _ := m.call(t, "GET", "/api/v1/memory", "", ""); status != 401 {
		t.Errorf("没登录：%d", status)
	}
}

// 记忆页的分组、谁记的、怎么带着：契约里开放的清单和服务端会发的一样，三种语言都有字。
func TestMemoryPageTextsInEveryLanguage(t *testing.T) {
	spec, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	listed := func(schema, property string) string {
		t.Helper()
		value := spec.Components.Schemas[schema].Value
		if property != "" {
			value = value.Properties[property].Value
		}
		data, _ := json.Marshal(value.Extensions["x-extensible-enum"])
		return string(data)
	}
	origins := []string{string(memorybook.OriginOwner), string(memorybook.OriginHaro), "operator"}
	carries := []memory.Carry{memory.CarryEssential, memory.CarryUsual, memory.CarryNone, memorybook.CarryAlways}
	for where, sent := range map[string]any{listed("MemoryGroup", "key"): memorytopic.All, listed("MemoryItem", "group"): memorytopic.All, listed("MemoryOrigin", ""): origins, listed("MemoryItem", "carry"): carries} {
		if data, _ := json.Marshal(sent); string(data) != where {
			t.Errorf("契约 %s，服务端 %s", where, data)
		}
	}
	keys := []string{"memory.origin.owner", "memory.origin.haro", "memory.origin.written.owner", "memory.origin.written.operator", "memory.carry.essential", "memory.said.in", "memory.said.untitled",
		"memory.said.main", "memory.text.owner", "memory.text.household", "memory.auto.title", "memory.auto.on", "memory.auto.off", "memory.auto.unused", "memory.auto.others", "memory.skip.reverted", "memory.skip.both", "memory.recent.title", "memory.recent.note",
		"memory.recent.none", "memory.removed.title", "memory.removed.note", "memory.attention.title", "memory.attention.note", "memory.card.title", "memory.card.open", "memory.card.total",
		"memory.card.unseen", "memory.turn.skipped", "memory.turn.skip", "memory.turn.resume", "memory.skip.done", "memory.skip.removed", "memory.skip.undone", "memory.change.combined", "field.fixed_carry"}
	for _, topic := range memorytopic.All {
		keys = append(keys, "memory.group."+string(topic))
	}
	for language, entries := range textsOf(t).Languages {
		for _, key := range keys {
			if entries[key] == "" {
				t.Errorf("%s 缺 %s", language, key)
			}
		}
	}
}
