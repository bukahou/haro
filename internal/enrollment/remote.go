// Package enrollment 是终端一侧的远程登记声纹（`haro -enroll 名字`）：在终端这台机器上录几句话，
// 发给服务端（服务端转给 haro-asr 算向量、存进服务端的数据目录、立刻生效）。终端不需要说话人识别模型。
//
// ⚠️ 录音经 HTTP POST 发给服务端（和对话连的是同一个地址 HARO_SERVER_URL；没有加密和鉴权，只在可信网络里用）；
// 声纹只存在服务端那边。
package enrollment

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/assistant"
	"github.com/bukahou/haro/internal/buildinfo"
	"github.com/bukahou/haro/internal/endpoint"
	"github.com/bukahou/haro/internal/realtimeproto"
)

// Options 是一次登记的参数。要读的句子向服务端要（第一句以 haro-asr 关键词文件里的唤醒词开头，终端不配唤醒词）。
type Options struct {
	ServerURL string // 服务端的地址（同 HARO_SERVER_URL）
	// Credential 是配对后存下的设备凭证（空 = 没配对：只有局域网的入口收）。别的账号的终端登记时，名字由服务端定（这里填的不算）
	Credential string
	Name       string
	Append     bool          // 补录（换了麦克风、换了位置时）
	Seconds    time.Duration // 每句录多久
	MinLevel   float64       // 一句的音量（RMS，0–1）低于这个就让用户重读；0 = DefaultMinLevel
	Recorder   assistant.AudioRecorder
	In         io.Reader // 按回车开始录（一般是 os.Stdin）
	Out        io.Writer
	Client     *http.Client
}

// DefaultMinLevel 是默认的音量门槛（RMS）。定值，没有单独实测：约 -46 dBFS，只拦下几乎没录到声音的情况
// （麦克风静音、离得太远）。
const DefaultMinLevel = 0.005

// Run 向服务端要登记要读的句子，录下每一句，发给服务端登记，打印结果。
func Run(ctx context.Context, opts Options) error {
	if opts.Name == "" {
		return fmt.Errorf("要给出登记的名字")
	}
	minLevel := opts.MinLevel
	if minLevel <= 0 {
		minLevel = DefaultMinLevel
	}
	sentences, err := fetchSentences(ctx, opts)
	if err != nil {
		return err
	}
	if opts.Append {
		fmt.Fprintf(opts.Out, "补录「%s」：录 %d 句，加进原来的声纹\n", opts.Name, len(sentences))
	}
	input := bufio.NewReader(opts.In)
	clips := make([]string, len(sentences))
	reading := make([]int, len(sentences)) // 这一遍要读第几句（从 0 数起）
	for i := range reading {
		reading[i] = i
	}
	var result realtimeproto.VoiceprintEnrollmentResult
	for round := 1; ; round++ {
		for _, i := range reading {
			if clips[i], err = readAloud(ctx, opts, input, minLevel, fmt.Sprintf("第 %d/%d 句", i+1, len(sentences)), sentences[i]); err != nil {
				return err
			}
		}
		result, err = upload(ctx, opts, clips)
		var unlike *unlikeClips
		if !errors.As(err, &unlike) {
			break
		}
		if round == maxRounds {
			return fmt.Errorf("读了 %d 遍，%s。先查一下麦克风和周围的声音，过一会儿再登记", round, unlike.message)
		}
		fmt.Fprintf(opts.Out, "\n⚠️ %s。\n", unlike.message)
		reading = unlike.reread
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(opts.Out, "\n几句之间的相似度（越接近 1 越像）：")
	for _, pair := range result.Pairwise {
		fmt.Fprintf(opts.Out, "    第 %d 句 ↔ 第 %d 句：%.2f\n", pair.A, pair.B, pair.Score)
	}
	if result.BestVsExisting != nil {
		fmt.Fprintf(opts.Out, "和原来登记的最高相似度：%.2f（换了麦克风或位置时低一些是正常的）\n", *result.BestVsExisting)
	}
	fmt.Fprintf(opts.Out, "\n✅ 已登记「%s」（共 %d 句），已经生效。现在认得：%s\n", result.Name, result.Sentences,
		strings.Join(result.Speakers, "、"))
	return nil
}

// maxRounds 是几句互相不像时，连第一遍一共最多读几遍。定值：读了这么多遍还不像，多半是麦克风、噪声的问题，再读也没用
const maxRounds = 5

// readAloud 请他读一句、录下来（base64）；太小声的请他再读。which 是第几句。
func readAloud(ctx context.Context, opts Options, input *bufio.Reader, minLevel float64, which, sentence string) (string, error) {
	for {
		fmt.Fprintf(opts.Out, "\n%s。按回车后，用平时说话的音量读：\n    「%s」\n", which, sentence)
		if _, err := input.ReadString('\n'); err != nil {
			return "", err
		}
		pcm, err := recordFor(ctx, opts.Recorder, opts.Seconds, opts.Out)
		if err != nil {
			return "", err
		}
		if level := rms(pcm); level < minLevel {
			fmt.Fprintf(opts.Out, "⚠️ 声音太小（音量 %.4f），离麦克风近一点，再读一次。\n", level)
			continue
		}
		return base64.StdEncoding.EncodeToString(pcm), nil
	}
}

func recordFor(ctx context.Context, recorder assistant.AudioRecorder, seconds time.Duration, out io.Writer) ([]byte, error) {
	recording, err := recorder.StartRecording(ctx)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "🔴 录音中（%s）…\n", seconds)
	select {
	case <-time.After(seconds):
	case <-ctx.Done():
		_, _ = recording.Stop()
		return nil, ctx.Err()
	}
	audio, err := recording.Stop()
	return audio.Data, err
}

// fetchSentences 向服务端要登记要读的句子（服务端转给 haro-asr：它按关键词文件里的唤醒词生成第一句）。
func fetchSentences(ctx context.Context, opts Options) ([]string, error) {
	address, err := endpoint.Join(opts.ServerURL, realtimeproto.EnrollmentScriptPath, nil)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", buildinfo.UserAgent())
	request.Header.Set(buildinfo.Header, buildinfo.Version)
	if opts.Credential != "" {
		request.Header.Set("Authorization", "Bearer "+opts.Credential)
	}
	response, err := opts.Client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("连不上服务端 %s: %w", opts.ServerURL, err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("取登记要读的句子失败：%w", httpFailure(response.StatusCode, data))
	}
	var script realtimeproto.EnrollmentScript
	if err := json.Unmarshal(data, &script); err != nil {
		return nil, fmt.Errorf("解析登记要读的句子: %w", err)
	}
	if len(script.Sentences) == 0 {
		return nil, errors.New("服务端没给登记要读的句子")
	}
	return script.Sentences, nil
}

// httpFailure 把服务端回的错误说清楚：有 OpenAI 格式的错误说明就用它，没有就带上状态码和原文。
func httpFailure(status int, body []byte) error {
	var failure realtimeproto.HTTPError
	if json.Unmarshal(body, &failure) == nil && failure.Error.Message != "" {
		return errors.New(failure.Error.Message)
	}
	return fmt.Errorf("HTTP %d %s", status, strings.TrimSpace(string(body)))
}

// unlikeClips 是服务端说这几句互相不像、什么都没存：要重读 reread 里的（从 0 数起）。
type unlikeClips struct {
	message string
	reread  []int
}

func (e *unlikeClips) Error() string { return "登记失败：" + e.message }

// unlikeIn 从出错的回答里取出要重读哪几句；不是这种错误、没写哪几句的返回 nil。
func unlikeIn(body []byte, clips int) *unlikeClips {
	var failure realtimeproto.HTTPError
	if json.Unmarshal(body, &failure) != nil || failure.Error.Code != realtimeproto.CodeVoiceprintUnlike {
		return nil
	}
	unlike := &unlikeClips{message: failure.Error.Message}
	for _, number := range failure.Error.Reread {
		if number >= 1 && number <= clips {
			unlike.reread = append(unlike.reread, number-1)
		}
	}
	if len(unlike.reread) == 0 {
		return nil
	}
	return unlike
}

func upload(ctx context.Context, opts Options, clips []string) (realtimeproto.VoiceprintEnrollmentResult, error) {
	var none realtimeproto.VoiceprintEnrollmentResult
	body, err := json.Marshal(realtimeproto.VoiceprintEnrollment{Append: &opts.Append, Clips: clips}) // 补录还是覆盖都写明
	if err != nil {
		return none, err
	}
	address, err := endpoint.Join(opts.ServerURL, realtimeproto.VoiceprintPath, nil, opts.Name)
	if err != nil {
		return none, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return none, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", buildinfo.UserAgent())
	request.Header.Set(buildinfo.Header, buildinfo.Version)
	if opts.Credential != "" {
		request.Header.Set("Authorization", "Bearer "+opts.Credential)
	}
	response, err := opts.Client.Do(request)
	if err != nil {
		return none, fmt.Errorf("连不上服务端 %s: %w", opts.ServerURL, err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		if unlike := unlikeIn(data, len(clips)); unlike != nil {
			return none, unlike
		}
		return none, fmt.Errorf("登记失败：%w", httpFailure(response.StatusCode, data))
	}
	var parsed realtimeproto.VoiceprintEnrollmentResult
	if err := json.Unmarshal(data, &parsed); err != nil {
		return none, fmt.Errorf("解析登记结果: %w", err)
	}
	return parsed, nil
}

// rms 是 pcm16 的音量（0–1）。
func rms(pcm []byte) float64 {
	samples := len(pcm) / 2
	if samples == 0 {
		return 0
	}
	var sum float64
	for i := 0; i < samples; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / 32768
		sum += v * v
	}
	return math.Sqrt(sum / float64(samples))
}
