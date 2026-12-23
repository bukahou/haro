package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/asrserver"
	"github.com/bukahou/haro/internal/assistant"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brainclient"
	"github.com/bukahou/haro/internal/brainserver"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/enrollment"
	"github.com/bukahou/haro/internal/pairing"
	"github.com/bukahou/haro/internal/readiness"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/voiceprint"
)

// 局域网的入口要不要凭证（HARO_TERMINAL_CREDENTIAL_REQUIRED）：真的服务端路由 + 真的终端代码（连接、配对、登记声纹）。

// toneSynthesizer 把每个字合成成一小段声音；broken 时合成不了。
type toneSynthesizer struct {
	broken bool
	calls  int
}

func (s *toneSynthesizer) Synthesize(context.Context, brain.Utterance) iter.Seq2[realtimeproto.PCMAudio, error] {
	s.calls++
	return func(yield func(realtimeproto.PCMAudio, error) bool) {
		if s.broken {
			yield(realtimeproto.PCMAudio{}, errors.New("合成服务不在"))
			return
		}
		for range 2 {
			if !yield(realtimeproto.PCMAudio{Format: realtimeproto.AudioFormat{SampleRate: 24000, Channels: 1}, Data: make([]byte, 480)}, nil) {
				return
			}
		}
	}
}

// voices 是登记时轮流录到的声音：每一段是哪个人（声音里的第一个样本就是他的号）。
type voices struct{ next []int16 }

func (v *voices) StartRecording(context.Context) (assistant.Recording, error) {
	who := v.next[0]
	v.next = v.next[1:]
	pcm := make([]byte, 3200)
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], uint16(who*1000))
	}
	return recorded(pcm), nil
}

type recorded []byte

func (r recorded) Stop() (realtimeproto.PCMAudio, error) { return realtimeproto.PCMAudio{Data: r}, nil }

// byVoice 给每个人一个互相垂直的声纹向量。
type byVoice struct{}

func (byVoice) Embed(samples []float32) ([]float32, error) {
	embedding := make([]float32, 8)
	embedding[int(samples[0]*32768)/1000] = 1
	return embedding, nil
}

// entrance 是一个入口：真的路由、真的账号库、真的声纹登记（算向量的是假的）。
type entrance struct {
	url, voices string
	store       *accounts.Store
	admin       accounts.Account
	synthesizer *toneSynthesizer
}

func openEntrance(t *testing.T, required bool) entrance {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := accounts.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	admin, err := store.EnsureAdmin(t.Context(), accounts.Admin{Subject: "admin", DisplayName: "主人", Person: "主人", GuestPerson: brain.SharedPerson})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	asr := httptest.NewServer(asrserver.NewHandler(asrserver.Dependencies{WakePhrases: []string{"哈罗哈罗"}, Logger: quiet,
		Speakers: &asrserver.SpeakerCheck{Embedder: byVoice{}, Threshold: 0.5, MinEnrollmentSimilarity: 0.4, Dir: dir, Model: "m"}}))
	t.Cleanup(asr.Close)
	phrases, err := brain.LoadPhrases("")
	if err != nil {
		t.Fatal(err)
	}
	synthesizer := &toneSynthesizer{}
	handler, err := brainHandler(config.ServerSettings{ASRURL: asr.URL, TerminalCredentialRequired: required},
		func(brainserver.Terminal) brainserver.Session { return silentSession{} }, readiness.NewMonitor(nil, time.Minute, time.Second, quiet),
		entrypoints{online: brainserver.NewOnlineTerminals(), accounts: store, notPaired: notPairedNotice(phrases, synthesizer, quiet)}, quiet, false)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return entrance{url: server.URL, voices: dir, store: store, admin: admin, synthesizer: synthesizer}
}

func (e entrance) dial(t *testing.T, credential string) error {
	client, err := brainclient.Dial(t.Context(), brainclient.DialOptions{BaseURL: e.url, Credential: credential, InputFormat: realtimeproto.TranscriptionFormat},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		_ = client.Close()
	}
	return err
}

// enroll 是 haro -enroll：who 是一段段录到的是谁的声音。返回屏幕上打印的。
func (e entrance) enroll(t *testing.T, credential string, who ...int16) (string, error) {
	var out bytes.Buffer
	err := enrollment.Run(t.Context(), enrollment.Options{ServerURL: e.url, Credential: credential, Name: "主人", Seconds: time.Millisecond, Recorder: &voices{next: who},
		In: strings.NewReader(strings.Repeat("\n", len(who))), Out: &out, Client: http.DefaultClient})
	return out.String(), err
}

// pair 是 haro -pair，主人在 App 里输了配对码：返回存下的设备凭证。
func (e entrance) pair(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "credential")
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- pairing.Run(t.Context(), pairing.Options{ServerURL: e.url, Name: "客厅", CredentialFile: file, Out: writer, Client: http.DefaultClient})
		_ = writer.Close()
	}()
	shown := make([]byte, 0, 1024)
	for !strings.Contains(string(shown), "分钟内有效") {
		buffer := make([]byte, 512)
		n, err := reader.Read(buffer)
		if err != nil {
			t.Fatalf("配对码没显示出来：%v %s", err, shown)
		}
		shown = append(shown, buffer[:n]...)
	}
	go func() { _, _ = io.Copy(io.Discard, reader) }()
	_, code, _ := strings.Cut(string(shown), "配对码：")
	code, _, _ = strings.Cut(code, "（")
	if _, err := e.store.PairRegistration(t.Context(), e.admin.ID, code); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	credential, err := pairing.LoadCredential(file)
	if err != nil || credential == "" {
		t.Fatalf("没存下凭证：%q %v", credential, err)
	}
	return credential
}

func TestLocalEntranceCredentials(t *testing.T) {
	for _, required := range []bool{false, true} {
		e := openEntrance(t, required)
		name := map[bool]string{false: "不要凭证（默认）", true: "都要凭证"}[required]
		// 不带凭证的：开关关着照旧，开着一样都进不来
		if err := e.dial(t, ""); (err == nil) == required || required && !errors.Is(err, realtimeproto.ErrNotPaired) {
			t.Errorf("%s：没配对的连语音：%v", name, err)
		}
		printed, err := e.enroll(t, "", 1, 1, 1)
		if (err == nil) == required {
			t.Errorf("%s：没配对的登记声纹：%v", name, err)
		}
		if required && (!strings.Contains(err.Error(), "haro -pair") || strings.Contains(printed, "录音中")) {
			t.Errorf("没配对的在开始录之前就该知道：%v\n%s", err, printed)
		}
		for method, path := range map[string]string{"POST": realtimeproto.VoiceprintPath + "owner", "GET": realtimeproto.EnrollmentScriptPath} {
			request, _ := http.NewRequest(method, e.url+path, strings.NewReader(`{"append":false,"clips":[]}`))
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if (response.StatusCode == http.StatusUnauthorized) != required {
				t.Errorf("%s：不带凭证的 %s %s：%d", name, method, path, response.StatusCode)
			}
		}
		// 普通 Realtime 客户端（没报 haro 的协议，Authorization 是它自己的）
		address := "ws" + strings.TrimPrefix(e.url, "http") + realtimeproto.ConversationPath
		conn, _, err := websocket.Dial(t.Context(), address, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer sk-other"}}})
		if (err == nil) == required {
			t.Errorf("%s：普通客户端：%v", name, err)
		}
		if err == nil {
			conn.CloseNow()
		}
		// 旧版协议：不管开没开，都说是版本不合（先升级，再配对）
		_, response, err := websocket.Dial(t.Context(), address, &websocket.DialOptions{Subprotocols: []string{"haro.realtime.v3"}})
		if err == nil || response.StatusCode != http.StatusBadRequest {
			t.Errorf("%s：旧版协议：%v", name, err)
		}
		// 配对要先走的几步不要凭证；配过对的都照常
		credential := e.pair(t)
		if err := e.dial(t, credential); err != nil {
			t.Errorf("%s：配过对的连语音：%v", name, err)
		}
		if _, err := e.enroll(t, credential, 1, 1, 1); err != nil {
			t.Errorf("%s：配过对的登记：%v", name, err)
		}
		if err := e.dial(t, "haro-made-up"); !errors.Is(err, realtimeproto.ErrInvalidCredential) || errors.Is(err, realtimeproto.ErrNotPaired) {
			t.Errorf("%s：凭证不对的：%v", name, err)
		}
	}
}

// 没配对的终端拿去放给人听的那一句：合成一次就留着；合成不了时终端知道没有声音（改放提示音），下次再试。
func TestNotPairedNotice(t *testing.T) {
	e := openEntrance(t, true)
	e.synthesizer.broken = true
	if _, err := pairing.FetchNotice(t.Context(), e.url, http.DefaultClient); err == nil || !strings.Contains(err.Error(), "还没配对") {
		t.Errorf("合成不了：%v", err)
	}
	e.synthesizer.broken = false
	for range 3 {
		audio, err := pairing.FetchNotice(t.Context(), e.url, http.DefaultClient)
		if err != nil || len(audio.Data) != 960 || audio.Format != (realtimeproto.AudioFormat{SampleRate: 24000, Channels: 1}) {
			t.Fatalf("那一句：%d 字节 %+v %v", len(audio.Data), audio.Format, err)
		}
	}
	if e.synthesizer.calls != 2 {
		t.Errorf("合成了 %d 次（没合成出来的一次、留着的一次）", e.synthesizer.calls)
	}
}

// 登记时第二句录坏了：只请他重读那一句，读好了才存；一直录坏的停下，原来的还在。
func TestEnrollmentAsksToRereadOneSentence(t *testing.T) {
	e := openEntrance(t, false)
	printed, err := e.enroll(t, "", 1, 2, 1, 1)
	if err != nil || strings.Count(printed, "第 2/3 句") != 2 || strings.Count(printed, "第 1/3 句") != 1 || !strings.Contains(printed, "没有存") || !strings.Contains(printed, "已登记") {
		t.Fatalf("%v\n%s", err, printed)
	}
	if saved, err := voiceprint.Load(e.voices, "主人"); err != nil || len(saved.Embeddings) != 3 || saved.Embeddings[1][1] != 1 {
		t.Fatalf("存下的：%+v %v", saved, err)
	}
	printed, err = e.enroll(t, "", 3, 4, 3, 4, 4, 4, 4)
	if err == nil || strings.Contains(printed, "已登记") {
		t.Errorf("一直录坏：%v\n%s", err, printed)
	}
	if saved, err := voiceprint.Load(e.voices, "主人"); err != nil || saved.Embeddings[0][1] != 1 {
		t.Errorf("原来的不该动：%+v %v", saved, err)
	}
}
