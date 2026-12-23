package appserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"slices"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

// uploaded 在这条对话里传 n 张图片，返回编号。
func (f fixture) uploaded(t *testing.T, conversation string, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := range n {
		var data bytes.Buffer
		if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 40+i, 20))); err != nil {
			t.Fatal(err)
		}
		status, info := f.upload(t, conversation, "image/png", data.Bytes())
		if status != 201 {
			t.Fatalf("上传：%d %v", status, info)
		}
		ids = append(ids, info["attachment_id"].(string))
	}
	return ids
}

// 一句带几张图：按顺序交给模型、按顺序给回来，第一张也在原来的字段里；只发图不写字也行；上限由 client-config 给。
func TestMessageWithSeveralPictures(t *testing.T) {
	model := braintest.NewModel(t, braintest.Say("三张。"), braintest.Say("只有图。"), braintest.Say("一张。"))
	f := newChatFixtureWith(t, model, nil)
	key := f.adminKey.AccessToken
	ids := f.uploaded(t, "voice", 5)
	for _, body := range []string{
		fmt.Sprintf(`{"text":"这几张是什么","attachments":%s}`, mustJSON([]string{ids[2], ids[0], ids[1]})),
		fmt.Sprintf(`{"text":"","attachments":%s}`, mustJSON(ids[3:5])),
		fmt.Sprintf(`{"text":"旧的写法","attachment":%q}`, ids[4]),
	} {
		if status, events := f.stream(t, "voice", key, body); status != 200 || events[len(events)-1]["type"] != "done" {
			t.Fatalf("%s：%d %v", body, status, events)
		}
	}
	var sizes []string // 每次请求里主人这句带的几张图的宽（传的时候各不一样）
	for _, request := range model.Requests() {
		var widths []int
		for _, picture := range request.Input().Images {
			config, _, err := image.DecodeConfig(bytes.NewReader(picture))
			if err != nil {
				t.Fatal(err)
			}
			widths = append(widths, config.Width)
		}
		sizes = append(sizes, fmt.Sprint(widths))
	}
	if want := []string{"[42 40 41]", "[43 44]", "[44]"}; !slices.Equal(sizes, want) {
		t.Errorf("交给模型的几张图：%v，应为 %v", sizes, want)
	}
	_, page := f.call(t, "GET", "/api/v1/conversations/voice/turns", key, "")
	turns := page["turns"].([]any)
	var shown []string
	for _, turn := range turns {
		turn := turn.(map[string]any)
		shown = append(shown, mustJSON([]any{turn["said"], turn["attachment"], turn["attachments"]}))
	}
	want := []string{mustJSON([]any{"这几张是什么", ids[2], []string{ids[2], ids[0], ids[1]}}), mustJSON([]any{"", ids[3], ids[3:5]}),
		mustJSON([]any{"旧的写法", ids[4], ids[4:5]})}
	if !slices.Equal(shown, want) {
		t.Errorf("记录里：\n%v\n应为\n%v", shown, want)
	}
	if _, config := f.call(t, "GET", "/api/v1/client-config", "", ""); config["limits"].(map[string]any)["message_max_attachments"] != float64(brain.MaxPictures) {
		t.Errorf("上限要由后端给：%v", config["limits"])
	}
}

// 带的图不行：太多、重复、不是这条对话里传的（别的对话的、没有的）、已经没有了，各有说法，指到是第几张；什么都不发、不记。
func TestMessageWithBadPictures(t *testing.T) {
	f := newChatFixtureWith(t, braintest.NewModel(t), nil)
	key := f.adminKey.AccessToken
	ids := f.uploaded(t, "voice", 6)
	_, created := f.call(t, "POST", "/api/v1/conversations", key, `{}`)
	elsewhere := f.uploaded(t, created["conversation_id"].(string), 1)[0]
	if err := f.images.Remove(ids[5]); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		body, pointer, detail string
	}{
		"太多":     {fmt.Sprintf(`{"text":"看","attachments":%s}`, mustJSON(ids)), "#/attachments", "一句最多带 5 张图片"},
		"重复":     {fmt.Sprintf(`{"text":"看","attachments":%s}`, mustJSON([]string{ids[0], ids[1], ids[0]})), "#/attachments/2", "这张图片重复了"},
		"别的对话的":  {fmt.Sprintf(`{"text":"看","attachments":%s}`, mustJSON([]string{ids[0], elsewhere})), "#/attachments/1", "没有这张图片，要在这条对话里重新选"},
		"没有的":    {`{"text":"看","attachments":["没有"]}`, "#/attachments/0", "没有这张图片，要在这条对话里重新选"},
		"文件没了":   {fmt.Sprintf(`{"text":"","attachments":%s}`, mustJSON([]string{ids[0], ids[1], ids[5]})), "#/attachments/2", "这张图片已经没有了，要重新选"},
		"旧的写法":   {fmt.Sprintf(`{"text":"看","attachment":%q}`, elsewhere), "#/attachment", "没有这张图片，要在这条对话里重新选"},
		"没字也没图":  {`{"text":" ","attachments":[]}`, "", ""},
		"没字也没图二": {`{"text":""}`, "", ""},
	} {
		status, body := f.call(t, "POST", "/api/v1/conversations/voice/messages", key, tc.body)
		if status != 400 || body["code"] != "validation_failed" {
			t.Errorf("%s：%d %v", name, status, body)
			continue
		}
		if tc.pointer == "" {
			continue
		}
		data, _ := json.Marshal(body["errors"])
		if want := mustJSON([]any{map[string]any{"pointer": tc.pointer, "detail": tc.detail}}); mustJSON(json.RawMessage(data)) != want {
			t.Errorf("%s：%s，应为 %s", name, data, want)
		}
	}
	if _, page := f.call(t, "GET", "/api/v1/conversations/voice/turns", key, ""); len(page["turns"].([]any)) != 0 {
		t.Errorf("没发出去的不该记下：%v", page)
	}
}
