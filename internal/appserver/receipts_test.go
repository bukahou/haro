package appserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/appapi"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/tools"
)

// clearReceipt 是读得准的一张：12 点半，麺屋，1,200 日元。
func clearReceipt() expenses.Draft {
	yes, spent := true, time.Date(2026, 11, 10, 3, 30, 0, 0, time.UTC)
	return expenses.Draft{Merchant: "麺屋", SpentAt: &spent, Currency: "JPY", Total: "1200", ItemsIncludeTax: &yes, Category: "dining",
		Items: []expenses.DraftItem{{Name: "ラーメン", Amount: "1000"}, {Name: "味玉", Amount: "200"}}}
}

// hand 交一张图，返回收下时的回答。
func (f *changesFixture) hand(t *testing.T, image []byte) map[string]any {
	t.Helper()
	status, _, body := f.raw(t, "POST", "/api/v1/receipts", "image/png", image)
	var receipt map[string]any
	if err := json.Unmarshal(body, &receipt); err != nil || status != 202 {
		t.Fatalf("交小票：%d %s", status, body)
	}
	return receipt
}

// reads 让读小票的交回 draft 改过以后的样子。
func (f *changesFixture) reads(change func(*expenses.Draft)) {
	draft := clearReceipt()
	change(&draft)
	f.receipts.next.Store(&draft)
}

// 对话里交小票：一句两张不同的分两次交，各出一张卡片，读好了卡片跟着变；App 没写认得小票卡片的不给；撤销了回到等核对，作废了写明不在了。
func TestReceiptsInConversation(t *testing.T) {
	f := newChangesFixture(t, false)
	f.reads(func(*expenses.Draft) {})
	var ids []string
	images, firstRead := [][]byte{pngImage(t), pngImage(t)}, make(chan struct{})
	f.receipts.before = func(ctx context.Context, photos []expenses.Photo) { // 两张同时读，一模一样的谁先读完谁入账：让第二张等第一张
		if imageWidth(t, photos[0].JPEG) == imageWidth(t, images[1]) {
			select {
			case <-firstRead:
			case <-ctx.Done():
			}
		}
	}
	for _, image := range images {
		_, _, body := f.raw(t, "POST", "/api/v1/conversations/voice/attachments", "image/png", image)
		var attachment struct {
			ID string `json:"attachment_id"`
		}
		if err := json.Unmarshal(body, &attachment); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, attachment.ID)
	}
	filing := func(ids ...string) brain.ToolCall {
		var numbers []any
		for _, id := range ids {
			numbers = append(numbers, brain.Attachment{ID: id}.Number())
		}
		return brain.ToolCall{ID: "c" + ids[0][:4], Name: tools.FileReceiptTool, Arguments: map[string]any{"images": numbers, "note": "出差"}}
	}
	f.model.Model = braintest.NewModel(t, braintest.Reply{ToolCalls: []brain.ToolCall{filing(ids[0]), filing(ids[1])}}, braintest.Say("收下了，在读。"),
		braintest.Reply{ToolCalls: []brain.ToolCall{filing(ids[0])}}, braintest.Say("那张交过了。"),
		braintest.Call(tools.FileReceiptTool, map[string]any{"images": []any{"00000000"}}),
		braintest.Say("没有那张图。"))
	key := f.adminKey.AccessToken
	say := func(blocks, body string) []map[string]any {
		status, events := f.events(t, "/api/v1/conversations/voice/messages"+blocks, key, body)
		if status != 200 {
			t.Fatalf("%d %v", status, events)
		}
		return slices.DeleteFunc(events, func(event map[string]any) bool { return event["type"] != "receipt" })
	}
	shown := say("?blocks=receipt", fmt.Sprintf(`{"text":"","attachments":["%s","%s"]}`, ids[0], ids[1]))
	if len(shown) != 2 {
		t.Fatalf("应各出一张卡片：%v", shown)
	}
	first := shown[0]["receipt"].(map[string]any)["receipt_id"].(string)
	f.waitReceipt(t, first)
	close(firstRead)
	f.waitReceipt(t, shown[1]["receipt"].(map[string]any)["receipt_id"].(string))

	cards := f.cards(t, "receipt", "?blocks=receipt")
	if len(cards) != 2 || cards[0]["receipt_id"] != first || cards[0]["note"] != nil {
		t.Fatalf("记录里的卡片：%v", cards)
	}
	_, direct := f.owner(t, "GET", "/api/v1/receipts/"+first, "")
	card := cards[0]["receipt"].(map[string]any)
	if got, want := mustJSON(card), mustJSON(direct); got != want {
		t.Errorf("卡片和 getReceipt 给的要一样：\n%s\n%s", got, want)
	}
	how := card["filing"].(map[string]any)
	change := how["change"].(map[string]any)
	if card["status"] != "confirmed" || card["title"] != "读得准，已经入账" || card["detail"] != "麺屋，1,200 日元" || how["filed_by"] != "auto" || how["undo_label"] != "撤销" ||
		change["title"] != "小票自动入账" || change["undo"].(map[string]any)["available"] != true || change["item"].(map[string]any)["expense"].(map[string]any)["note"] != "出差" ||
		card["refresh_after_seconds"] != nil || fmt.Sprint(card["notes"]) != "[第一次用「餐饮」这个分类，请看一下对不对]" {
		t.Errorf("直接入账的：%s", mustJSON(card))
	}
	if old := f.cards(t, "receipt", "?blocks=change"); len(old) != 0 {
		t.Errorf("没写认得的不给：%v", old)
	}
	if again := say("", `{"text":"第一张再交一次"}`); len(again) != 0 {
		t.Errorf("流里也一样：%v", again)
	}
	if again := f.cards(t, "receipt", "?blocks=receipt"); len(again) != 1 || again[0]["receipt_id"] != first || again[0]["resubmitted"] != true || cards[0]["resubmitted"] != false {
		t.Errorf("交过的给原来那张，写明交过：%v", again)
	}
	second := cards[1]["receipt"].(map[string]any) // 读出来和第一张一模一样：可能是同一张拍了两次，留给主人
	if list := f.list(t, "/api/v1/expenses?month=2026-11", "zh"); len(list) != 1 || second["status"] != "ready" || len(second["matches"].([]any)) != 1 {
		t.Errorf("不能悄悄记两笔：%v\n%s", list, mustJSON(second))
	}

	if status, body := f.owner(t, "POST", "/api/v1/changes/"+change["change_id"].(string)+"/undo", ""); status != 200 {
		t.Fatalf("撤销：%d %v", status, body)
	}
	back := f.cards(t, "receipt", "?blocks=receipt")[0]["receipt"].(map[string]any)
	if back["status"] != "ready" || back["filing"] != nil || len(back["images"].([]any)) != 1 || back["title"] != "小票等你核对" ||
		!strings.HasPrefix(fmt.Sprint(back["notes"]), "[你撤销过这一张，要你确认了才会再记") ||
		back["reconciliation"].(map[string]any)["result"] != "matched" {
		t.Errorf("撤销以后：%s", mustJSON(back))
	}

	// 照说明里写好的样子确认、再撤销：说明里已经有的提醒不再接一遍
	note := back["draft"].(map[string]any)["note"]
	status, confirmed := f.owner(t, "POST", "/api/v1/receipts/"+first+"/confirm", mustJSON(map[string]any{"merchant": "麺屋", "spent_at": "2026-11-27T03:30:00Z",
		"currency": "JPY", "total": "1200", "category": "dining", "note": note, "items": []any{}}))
	if status != 201 || confirmed["note"] != note {
		t.Fatalf("确认：%d %v", status, confirmed)
	}
	_, confirmedReceipt := f.owner(t, "GET", "/api/v1/receipts/"+first, "")
	undo := confirmedReceipt["filing"].(map[string]any)["change"].(map[string]any)["change_id"].(string)
	if status, body := f.owner(t, "POST", "/api/v1/changes/"+undo+"/undo", ""); status != 200 {
		t.Fatalf("再撤销：%d %v", status, body)
	}
	if _, again := f.owner(t, "GET", "/api/v1/receipts/"+first, ""); strings.Count(again["draft"].(map[string]any)["note"].(string), "第一次用") != 1 {
		t.Errorf("提醒写了两遍：%q", again["draft"].(map[string]any)["note"])
	}
	if status, _ := f.owner(t, "DELETE", "/api/v1/receipts/"+first, ""); status != 204 {
		t.Fatal(status)
	}
	if gone := f.cards(t, "receipt", "?blocks=receipt")[0]; gone["receipt"] != nil || gone["note"] != "这张小票已经不在了" {
		t.Errorf("作废以后：%v", gone)
	}
	if made := say("?blocks=receipt", `{"text":"还有一张"}`); len(made) != 0 {
		t.Errorf("编造的编号不能交：%v", made)
	}
}

// 等主人核对的写明为什么：对不上、没法核对、算出来的、可能记过；草稿的说明里照旧接着这几条（可能记过的不写进去）。
func TestReceiptSaysWhatToLookAt(t *testing.T) {
	f := newChangesFixture(t, false)
	for _, c := range []struct {
		name         string
		change       func(*expenses.Draft)
		result, note string
		row          string // 第 2 行：金额、是不是算的
	}{
		{"对不上", func(d *expenses.Draft) { d.Total, d.Mismatches = "1300", nil }, "mismatched", "差 JP¥ 100", "200 <nil>"},
		{"没有合计", func(d *expenses.Draft) { d.Total = "" }, "unverifiable", "没法核对：图里没有合计", "200 <nil>"},
		{"两行没读出来", func(d *expenses.Draft) { d.Items[0].Amount, d.Items[1].Amount = "", "?" }, "unverifiable", "没法核对：明细没读全", " <nil>"},
		{"倒推", func(d *expenses.Draft) { d.Items[1].Amount = "" }, "unverifiable", "第 2 行「味玉」的金额图上读不出，按合计算出来是 JP¥ 200，请核对", "200 true"},
	} {
		f.reads(c.change)
		receipt := f.waitReceipt(t, f.hand(t, pngImage(t))["receipt_id"].(string))
		draft := receipt["draft"].(map[string]any)
		row := draft["items"].([]any)[1].(map[string]any)
		notes := fmt.Sprint(receipt["notes"])
		if check := receipt["reconciliation"].(map[string]any); receipt["status"] != "ready" || check["result"] != c.result || !strings.Contains(notes, c.note) ||
			!strings.Contains(draft["note"].(string), c.note) || fmt.Sprint(row["amount"], " ", row["amount_derived"]) != c.row {
			t.Errorf("%s：%s", c.name, mustJSON(receipt))
		}
	}

	// 看不准的、日子在以后的：说明里没有别的可写，卡片上也写明为什么没有直接入账；草稿的说明（会跟着账目存）里不写
	tomorrow := time.Now().Add(48 * time.Hour)
	for want, change := range map[string]func(*expenses.Draft){
		"有几处看不准，确认之前看一眼":         func(d *expenses.Draft) { d.Uncertain = []string{"merchant"} },
		"消费的时间不对（没有，或者在以后），请看一下": func(d *expenses.Draft) { d.SpentAt = &tomorrow },
	} {
		f.reads(change)
		receipt := f.waitReceipt(t, f.hand(t, pngImage(t))["receipt_id"].(string))
		if receipt["status"] != "ready" || receipt["notes"].([]any)[0] != want || strings.Contains(fmt.Sprint(receipt["draft"].(map[string]any)["note"]), want) {
			t.Errorf("%s：%s", want, mustJSON(receipt))
		}
	}

	spent := clearReceipt().SpentAt
	lunch, err := f.expenses.Create(t.Context(), "主人", expenses.Draft{Merchant: "午饭", SpentAt: spent, Currency: "JPY", Total: "1200", Category: "entertainment", Note: "和小李"})
	if err != nil {
		t.Fatal(err)
	}
	f.reads(func(*expenses.Draft) {})
	photo := pngImage(t)
	handed := f.hand(t, photo)
	if handed["resubmitted"] != false || handed["title"] != "在读小票" || handed["refresh_after_seconds"] != float64(receiptRefreshSeconds) {
		t.Errorf("刚交上来：%v", handed)
	}
	id := handed["receipt_id"].(string)
	receipt := f.waitReceipt(t, id) // 没配认小票的：有像的就留给主人
	match := receipt["matches"].([]any)[0].(map[string]any)
	if receipt["status"] != "ready" || match["expense_id"] != lunch.ID || match["can_merge"] != true || match["likely"] != false ||
		!strings.HasPrefix(match["note"].(string), "可能就是先前记的「午饭」") || receipt["notes"].([]any)[0] != match["note"] ||
		strings.Contains(fmt.Sprint(receipt["draft"].(map[string]any)["note"]), "午饭") {
		t.Errorf("可能记过的：%s", mustJSON(receipt))
	}
	_, pending := f.owner(t, "GET", "/api/v1/pending", "")
	for _, item := range pending["items"].([]any) {
		if item := item.(map[string]any); item["pending_id"] == "receipt:"+id && (item["note"] != match["note"] || item["title"] != receipt["title"] || item["detail"] != receipt["detail"]) {
			t.Errorf("「等你处理」里写的要一样：%v", item)
		}
	}
	if pending["total"] != float64(7) {
		t.Errorf("一共 7 张等着：%v", pending["total"])
	}
	if again := f.hand(t, photo); again["resubmitted"] != true || again["receipt_id"] != id || again["status"] != "ready" {
		t.Errorf("同一张再交：%v", again)
	}

	confirm := `{"merchant":"麺屋","spent_at":"2026-11-10T03:30:00Z","currency":"JPY","total":"1200","category":"dining","note":"出差","items":[{"name":"ラーメン","amount":"1200"}]}`
	path := "/api/v1/receipts/" + id + "/confirm"
	if status, body := f.owner(t, "POST", path+"?revision=7", confirm); status != 409 || !strings.Contains(body["detail"].(string), "重新读过了") {
		t.Errorf("旧的草稿：%d %v", status, body)
	}
	if status, _ := f.owner(t, "POST", path+"?merge_into=nothing", confirm); status != 404 {
		t.Errorf("没有那笔账：%d", status)
	}
	status, merged := f.owner(t, "POST", path+"?revision=0&merge_into="+lunch.ID, confirm)
	if status != 201 || merged["expense_id"] != lunch.ID || merged["merchant"] != "麺屋" || merged["note"] != "和小李\n出差" ||
		merged["category"].(map[string]any)["key"] != "entertainment" || len(merged["images"].([]any)) != 1 {
		t.Errorf("合并：%d %v", status, merged)
	}
	_, filed := f.owner(t, "GET", "/api/v1/receipts/"+id, "")
	how := filed["filing"].(map[string]any)
	if filed["title"] != "合进了先前记的那笔账" || how["merged"] != true || how["filed_by"] != "owner" || how["undo_label"] != "拆开" || len(filed["notes"].([]any)) != 0 ||
		how["change"].(map[string]any)["title"] != "小票合进了一笔账" || !strings.Contains(fieldsOf(how["change"].(map[string]any)), "午饭 → 麺屋") {
		t.Errorf("合并以后：%s", mustJSON(filed))
	}

	other := f.waitReceipt(t, f.hand(t, pngImage(t))["receipt_id"].(string)) // 同一张小票又拍了一次
	match = other["matches"].([]any)[0].(map[string]any)
	if match["can_merge"] != false || !strings.HasPrefix(match["note"].(string), "可能交过了") {
		t.Errorf("已经有小票的那笔：%v", match)
	}
	if status, body := f.owner(t, "POST", "/api/v1/receipts/"+other["receipt_id"].(string)+"/confirm?merge_into="+lunch.ID, confirm); status != 409 ||
		!strings.Contains(body["detail"].(string), "已经有小票了") {
		t.Errorf("再合进去：%d %v", status, body)
	}
	if status, _ := f.call(t, "GET", "/api/v1/receipts/"+id, f.guest, ""); status != 404 {
		t.Errorf("别人的：%d", status)
	}
}

// 契约里开放的清单和服务端会发的一样。
func TestReceiptListsMatchTheContract(t *testing.T) {
	spec, err := appapi.GetSwagger()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		schema, property string
		sent             []string
	}{
		{"ReceiptReconciliation", "result", []string{expenses.ReconciledMatched, expenses.ReconciledMismatched, expenses.ReconciledUnverifiable}},
		{"ReceiptFiling", "filed_by", []string{expenses.FiledByOwner, expenses.FiledAuto}},
	} {
		property := spec.Components.Schemas[c.schema].Value.Properties[c.property].Value
		if listed := mustJSON(property.Extensions["x-extensible-enum"]); listed != mustJSON(c.sent) || len(property.Enum) != 0 {
			t.Errorf("%s.%s：契约里是 %s，会发 %v", c.schema, c.property, listed, c.sent)
		}
	}
}

// 传上来的图不收时，说明写的是人看得懂的一句（App 直接标在那一张上）。
func TestRefusedPictureSaysWhy(t *testing.T) {
	f := newChangesFixture(t, false)
	for _, path := range []string{"/api/v1/conversations/voice/attachments", "/api/v1/receipts"} {
		for media, body := range map[string][]byte{"image/png": []byte("不是图片"), "image/heic": pngImage(t)} {
			status, _, reply := f.raw(t, "POST", path, media, body)
			if status != 400 || !strings.Contains(string(reply), "打不开这张图片（只收 JPEG、PNG、WebP）") {
				t.Errorf("%s %s：%d %s", path, media, status, reply)
			}
		}
	}
}

func imageWidth(t *testing.T, data []byte) int {
	t.Helper()
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Error(err)
	}
	return config.Width
}
