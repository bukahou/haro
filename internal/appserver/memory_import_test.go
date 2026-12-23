package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/bukahou/haro/internal/changes"
	"github.com/bukahou/haro/internal/memory"
	"github.com/bukahou/haro/internal/memoryimport"
	"github.com/bukahou/haro/internal/memorytopic"
	"github.com/bukahou/haro/internal/notes"
)

// scriptedSorter 一行当成一条，照测试给的比对；gate 不为 nil 时等它关了才整理。
type scriptedSorter struct {
	findings []memoryimport.Finding
	carry    memory.Carry
	gate     chan struct{}
}

func (s *scriptedSorter) Extract(ctx context.Context, _, text string) (memoryimport.Extracted, error) {
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return memoryimport.Extracted{}, ctx.Err()
		}
	}
	out := memoryimport.Extracted{Withheld: map[memoryimport.Secret]int{memoryimport.SecretPassword: 1, memoryimport.SecretCard: 2}}
	for line := range strings.Lines(text) {
		out.Items = append(out.Items, memoryimport.Drafted{Text: strings.TrimSpace(line), Topic: memorytopic.Habits, Carry: s.carry})
	}
	return out, nil
}

func (s *scriptedSorter) Compare(context.Context, memoryimport.Comparison) ([]memoryimport.Finding, error) {
	return s.findings, nil
}

type importFixture struct {
	*memoryFixture
	sorter *scriptedSorter
}

func newImportFixture(t *testing.T) importFixture {
	t.Helper()
	sorter := &scriptedSorter{carry: memory.CarryNone}
	lifetime, stop := context.WithCancel(t.Context())
	return importFixture{newMemoryFixtureWith(t, func(m *memoryFixture, options *Options) {
		service, err := memoryimport.NewService(lifetime, memoryimport.Options{Store: m.notes, Keeper: m.keeper, Sorter: sorter, Logger: quietLogger})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stop(); _ = service.Close() })
		options.MemoryImports, options.Changes = service, changes.NewBook(m.keeper)
	}), sorter}
}

const importsPath = "/api/v1/memory/imports"

// ready 粘贴一段，等整理好。
func (f importFixture) ready(t *testing.T, text string) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"text": text})
	started := f.owner(t, "POST", importsPath, string(body), http.StatusAccepted)
	for range 500 {
		if view := f.owner(t, "GET", importsPath+"/"+started["import_id"].(string), "", 200); view["state"] != "sorting" {
			return view
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("一直没整理好")
	return nil
}

func draftItems(view map[string]any) (items []map[string]any) {
	for _, group := range view["groups"].([]any) {
		for _, item := range group.(map[string]any)["items"].([]any) {
			items = append(items, item.(map[string]any))
		}
	}
	return items
}

// 搬过来的整条路：粘贴 → 记忆页上看得到 → 改、换掉 → 存 → 卡片写几条、前几条 → 一次撤掉；旧的记法照样。
func TestMemoryImportOverHTTP(t *testing.T) {
	f := newImportFixture(t)
	if _, err := f.keeper.Remember(t.Context(), "主人", memory.Input{Content: "最爱吃牛排", Source: notes.SourceOwner, Carry: memory.CarryNone}); err != nil {
		t.Fatal(err)
	}
	limits := f.owner(t, "GET", "/api/v1/client-config", "", 200)["limits"].(map[string]any)
	if limits["memory_import_max_chars"] != 30000.0 || limits["memory_import_keep_days"] != 7.0 {
		t.Errorf("上限：%v", limits)
	}
	if page := f.owner(t, "GET", "/api/v1/memory", "", 200); page["import"] != nil {
		t.Errorf("平常没有：%v", page["import"])
	}
	f.owner(t, "POST", importsPath, `{"text":"  "}`, 400)
	tooLong, _ := json.Marshal(map[string]string{"text": strings.Repeat("字", maxMessageRunes+1)})
	f.owner(t, "POST", importsPath, string(tooLong), 400)

	f.sorter.gate = make(chan struct{})
	started := f.owner(t, "POST", importsPath, `{"text":"不吃牛肉\n怕冷"}`, 202)
	path := importsPath + "/" + started["import_id"].(string)
	if started["state"] != "sorting" || started["title"] != "正在整理" || started["progress"].(map[string]any)["total"] != 1.0 || started["progress"].(map[string]any)["label"] != "第 1 步，共 2 步：整理成一条一条（0/1）" || started["can_save"] != false {
		t.Errorf("刚开始：%v", started)
	}
	if brief := f.owner(t, "GET", "/api/v1/memory", "", 200)["import"].(map[string]any); brief["state"] != "sorting" || brief["title"] != "正在整理搬过来的" || brief["import_id"] != started["import_id"] {
		t.Errorf("记忆页上：%v", brief)
	}
	if busy := f.owner(t, "POST", importsPath, `{"text":"又一段"}`, 409); !strings.Contains(busy["detail"].(string), "上一份") {
		t.Errorf("%v", busy)
	}
	f.owner(t, "DELETE", path, "", 204)
	f.owner(t, "GET", path, "", 404)
	f.owner(t, "DELETE", path, "", 404)

	close(f.sorter.gate)
	f.sorter.findings = []memoryimport.Finding{{Item: 0, Other: 0, Relation: notes.ImportConflict}}
	view := f.ready(t, "不吃牛肉\n怕冷\n早起\n爱喝茶\n住在横滨\n会弹琴")
	path = importsPath + "/" + view["import_id"].(string)
	items := draftItems(view)
	if len(items) != 6 || view["title"] != "整理出 6 条" || view["save_label"] != "存这 5 条" || !strings.Contains(view["note"].(string), "有 1 条和记着的不一样") || !strings.Contains(view["note"].(string), "前没存就删掉") ||
		!strings.HasPrefix(view["withheld_note"].(string), "没收密码 1 样、卡号、账号 2 样") || view["notice"] != nil {
		t.Fatalf("整理好的：%v", view)
	}
	beef := items[0]
	if relation := beef["relation"].(map[string]any); relation["kind"] != "conflict" || relation["label"] != "和记着的不一样" || relation["text"] != "最爱吃牛排" || beef["choice"] != "skip" ||
		fmt.Sprint(beef["choices"]) != "[map[label:留着原来的 value:skip] map[label:换成这条 value:replace] map[label:两条都留 value:add]]" {
		t.Errorf("不一样的：%v", beef)
	}
	if brief := f.owner(t, "GET", "/api/v1/memory", "", 200)["import"].(map[string]any); brief["note"] != "6 条，等你看过再存" {
		t.Errorf("记忆页上：%v", brief)
	}
	patch := func(item map[string]any, body string, want int) map[string]any {
		t.Helper()
		return f.owner(t, "PATCH", path+"/items/"+item["draft_item_id"].(string), body, want)
	}
	patch(beef, `{"choice":"add_all"}`, 400)
	patch(items[1], `{"choice":"replace"}`, 400)
	patch(items[1], `{"group":"nope"}`, 400)
	patch(items[1], `{"carry":"always"}`, 400)
	patch(map[string]any{"draft_item_id": "77"}, `{"choice":"skip"}`, 404)
	patch(map[string]any{"draft_item_id": "x"}, `{"choice":"skip"}`, 404)
	patch(beef, `{"choice":"replace"}`, 200)
	view = patch(items[4], `{"text":"住在横滨市","group":"home","carry":"essential"}`, 200)
	if home := groupOf(view, memorytopic.Home); len(view["groups"].([]any)) != 5 || home["items"].([]any)[0].(map[string]any)["carry_label"] != "永远带着" || view["save_label"] != "存这 6 条" {
		t.Errorf("改了以后：%v", view)
	}
	if stale := f.owner(t, "POST", path+"/save", `{"revision":0}`, 409); !strings.Contains(stale["detail"].(string), "别处改过") {
		t.Errorf("%v", stale)
	}
	saved := f.owner(t, "POST", path+"/save", fmt.Sprintf(`{"revision":%v}`, view["revision"]), 200)
	done := saved["saved"].(map[string]any)
	change := done["change"].(map[string]any)
	item := change["item"].(map[string]any)
	if saved["state"] != "saved" || done["note"] != "记下了 6 条，在记忆页看得到。" || change["title"] != "搬过来了 6 条" || item["label"] != "怕冷" ||
		item["detail"] != "还有：早起、爱喝茶、住在横滨市……一共 6 条" || change["undo"].(map[string]any)["available"] != true {
		t.Errorf("存了以后：%v", saved)
	}
	page := f.owner(t, "GET", "/api/v1/memory", "", 200)
	if habits := itemTexts(groupOf(page, memorytopic.Habits)["items"]); page["import"] != nil || len(habits) != 5 || !slices.Contains(habits, "不吃牛肉") || page["recent"].(map[string]any)["unseen"] != 0.0 {
		t.Errorf("存了以后的记忆页：%v", page)
	}
	f.owner(t, "POST", "/api/v1/changes/"+change["change_id"].(string)+"/undo", "", 200)
	if again := f.owner(t, "GET", path, "", 200)["saved"].(map[string]any)["change"].(map[string]any); again["state"] != "undone" || again["undo"].(map[string]any)["redo_available"] != true {
		t.Errorf("撤了以后：%v", again)
	}
	if page := f.owner(t, "GET", "/api/v1/memory", "", 200); !slices.Equal(itemTexts(groupOf(page, memorytopic.Kept)["items"]), []string{"最爱吃牛排"}) && !slices.Equal(itemTexts(groupOf(page, memorytopic.Habits)["items"]), []string{"最爱吃牛排"}) {
		t.Errorf("一次撤掉以后：%v", page["groups"])
	}

	f.sorter.carry, f.sorter.findings = memory.CarryEssential, nil
	view = f.ready(t, strings.Repeat("忌", 400)+"\n"+strings.Repeat("讳", 400)+"\n"+strings.Repeat("口", 400))
	path = importsPath + "/" + view["import_id"].(string)
	if view["can_save"] != false || !strings.Contains(view["notice"].(string), "超出 200 字") {
		t.Errorf("永远带着的放不下：%v", view["notice"])
	}
	if full := f.owner(t, "POST", path+"/save", fmt.Sprintf(`{"revision":%v}`, view["revision"]), 409); !strings.Contains(full["detail"].(string), "超出 200 字") {
		t.Errorf("%v", full)
	}
	for _, item := range draftItems(view) {
		view = f.owner(t, "PATCH", path+"/items/"+item["draft_item_id"].(string), `{"choice":"skip"}`, 200)
	}
	if view["can_save"] != false || view["save_label"] != "一条都没选" {
		t.Errorf("一条都没选：%v", view["save_label"])
	}
	f.owner(t, "POST", path+"/save", fmt.Sprintf(`{"revision":%v}`, view["revision"]), 409)
	if status, _ := f.call(t, "GET", path, "", ""); status != 401 {
		t.Errorf("没登录：%d", status)
	}
}

// 删掉的对话列得出来、写明什么时候前能找回，恢复了就不在里面；别人的看不到。
func TestDeletedConversationsCanBeFound(t *testing.T) {
	m := newMemoryFixture(t)
	for i, title := range []string{"周末去哪", ""} {
		if _, err := m.conversations.CreateThread(t.Context(), "主人", fmt.Sprint("t", i), false, time.Now()); err != nil {
			t.Fatal(err)
		}
		if title != "" {
			if err := m.conversations.SetThreadTitle(t.Context(), "主人", "t0", title); err != nil {
				t.Fatal(err)
			}
		}
		m.owner(t, "DELETE", fmt.Sprint("/api/v1/conversations/t", i), "", 204)
		time.Sleep(1100 * time.Millisecond) // 删的先后按秒认
	}
	body := m.owner(t, "GET", "/api/v1/conversations/deleted", "", 200)
	list := body["conversations"].([]any)
	if len(list) != 2 || body["note"] != "30 天内能找回，之后彻底删掉。" {
		t.Fatalf("删掉的：%v", body)
	}
	first, second := list[0].(map[string]any), list[1].(map[string]any)
	if first["conversation_id"] != "t1" || first["title"] != nil || second["title"] != "周末去哪" || !strings.HasSuffix(second["until_note"].(string), "前能找回") || second["restorable_until"] == nil {
		t.Errorf("新删的在前：%v", list)
	}
	m.owner(t, "POST", "/api/v1/conversations/t0/restore", "", 200)
	if left := m.owner(t, "GET", "/api/v1/conversations/deleted", "", 200)["conversations"].([]any); len(left) != 1 {
		t.Errorf("恢复以后：%v", left)
	}
	if status, _ := m.call(t, "GET", "/api/v1/conversations/deleted", "", ""); status != 401 {
		t.Errorf("没登录：%d", status)
	}
}

// 契约里开放的清单和服务端会发的一样；每种说法三种语言都有字。
func TestMemoryImportTextsInEveryLanguage(t *testing.T) {
	spec, err := openapi3.NewLoader().LoadFromFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	listed := func(schema, property string) string {
		value := spec.Components.Schemas[schema].Value
		if property != "" {
			value = value.Properties[property].Value
		}
		data, _ := json.Marshal(value.Extensions["x-extensible-enum"])
		return string(data)
	}
	states := []notes.ImportState{notes.ImportSorting, notes.ImportReady, notes.ImportSaved, notes.ImportFailed}
	choices := []notes.ImportChoice{notes.ImportAdd, notes.ImportReplace, notes.ImportSkip}
	relations := []notes.ImportRelation{notes.ImportDuplicate, notes.ImportConflict}
	for name, pair := range map[string][2]any{"state": {listed("MemoryImportState", ""), states}, "choice": {listed("MemoryDraftItem", "choice"), choices}, "choices": {listed("MemoryDraftChoice", "value"), choices},
		"relation": {listed("MemoryDraftRelation", "kind"), relations}, "carry": {listed("MemoryDraftItem", "carry"), []memory.Carry{memory.CarryEssential, memory.CarryUsual, memory.CarryNone}},
		"group": {listed("MemoryDraftItem", "group"), memorytopic.All}} {
		if data, _ := json.Marshal(pair[1]); string(data) != pair[0] {
			t.Errorf("%s：契约 %s，服务端 %s", name, pair[0], data)
		}
	}
	if limit := spec.Components.Schemas["MemoryImportInput"].Value.Properties["text"].Value.MaxLength; limit == nil || *limit != maxMessageRunes {
		t.Errorf("一段文字的上限和打字一句的不一样：%v", limit)
	}
	var keys []string
	for _, state := range states {
		keys = append(keys, "memory.import."+string(state)+".title")
	}
	for _, problem := range memoryimport.Problems {
		keys = append(keys, "memory.import.failed."+string(problem))
	}
	for _, secret := range memoryimport.Secrets {
		keys = append(keys, "memory.import.withheld."+string(secret))
	}
	for _, relation := range append(relations, "") {
		prefix := "memory.import.choice."
		if relation != "" {
			prefix += string(relation) + "."
			keys = append(keys, "memory.import.relation."+string(relation), "memory.import.ready."+string(relation))
		}
		for _, choice := range memoryimport.Choices(notes.ImportItem{Relation: relation, RelatedNote: 1}) {
			keys = append(keys, prefix+string(choice))
		}
	}
	keys = append(keys, "memory.import.sorting.note", "memory.import.ready.not_compared", "memory.import.ready.unlisted", "memory.import.ready.expires", "memory.import.saved.note", "memory.import.saved.not_carried",
		"memory.import.withheld", "memory.import.notice.essential_full", "memory.import.notice.not_carried", "memory.import.notice.demoted", "memory.import.save", "memory.import.save.none", "memory.import.brief.sorting",
		"memory.import.brief.ready", "memory.import.brief.ready.note", "memory.import.brief.failed", "memory.import.open", "memory.import.changed", "memory.change.imported",
		"memory.change.with", "memory.change.with_more")
	for language, entries := range textsOf(t).Languages {
		for _, key := range keys {
			if entries[key] == "" {
				t.Errorf("%s 缺 %s", language, key)
			}
		}
	}
}
