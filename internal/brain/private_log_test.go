package brain_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// 日志：服务端主人自己的内容照写；别的账号的、无痕对话里的只写有多少字。
func TestPrivateContentStaysOutOfLogs(t *testing.T) {
	const secret = "妈妈的体检结果"
	for name, c := range map[string]struct {
		residents brain.Residents
		incognito bool
		written   bool
	}{
		"主人自己的": {written: true},
		"无痕对话":  {incognito: true},
		"别的账号":  {residents: brain.Residents{Owner: "account:a1", Guest: "account:a1:guest"}},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&log, nil))
			model := braintest.NewModel(t, braintest.Call("save_note", map[string]any{"text": secret}), braintest.Call("fail", nil),
				braintest.Reply{Chunks: []string{"你说的是" + secret + "，"}, Hang: true})
			session := brain.NewSession(brain.Components{Front: withTestSteps(brain.Agent{Model: model}), Tools: &failingTools{message: "找不到标题里有「" + secret + "」的邮件"}, TextOnly: true,
				Residents: c.residents, Incognito: c.incognito}, brain.Options{}, logger)
			if err := session.SubmitText(brain.TextInput{Text: "记一下" + secret, Person: "account:a1", Language: "zh"}); err != nil {
				t.Fatal(err)
			}
			shownUntil(t, session, secret)
			if err := session.Send(context.Background(), realtimeproto.ResponseCancel{}); err != nil {
				t.Fatal(err)
			}
			braintest.CollectUntilDone(t, session)
			_ = session.Close()
			if !strings.Contains(log.String(), "save_note") || !strings.Contains(log.String(), "没说完") {
				t.Fatalf("应记下调用了什么、怎么结束的：%s", log.String())
			}
			if strings.Contains(log.String(), secret) != c.written {
				t.Errorf("日志：%s", log.String())
			}
		})
	}
}

// failingTools 的 fail 报错，报错的文字里带着查的内容（连接器的常这样）。
type failingTools struct {
	slowTools
	message string
}

func (f *failingTools) Specs() []brain.ToolSpec {
	return append(f.slowTools.Specs(), brain.ToolSpec{Name: "fail", Parameters: []byte(`{}`)})
}

func (f *failingTools) Call(ctx context.Context, call brain.ToolCall) (string, error) {
	if call.Name == "fail" {
		return "", errors.New(f.message)
	}
	return f.slowTools.Call(ctx, call)
}
