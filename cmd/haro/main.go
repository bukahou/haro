// haro：终端（只管硬件：麦克风、摄像头、音箱、对话窗口）。
// 「听懂、思考、说什么」都在服务端 haro-server 里，两者经 WebSocket 传 Realtime 事件（架构见 docs/architecture.md）。
// 这里只做组装（组装点）：读配置 → 打开平台层（internal/platform）→ 注入看守（internal/terminal）一直运行。
// 只有这里认识具体实现；看守与对话逻辑只认接口。
// 服务端断了、设备没了都不退出，由看守重连、等设备；只有关机信号才退出。
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bukahou/haro/assets/tones"
	"github.com/bukahou/haro/internal/assistant"
	"github.com/bukahou/haro/internal/brainclient"
	"github.com/bukahou/haro/internal/buildinfo"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/enrollment"
	"github.com/bukahou/haro/internal/pairing"
	"github.com/bukahou/haro/internal/platform"
	"github.com/bukahou/haro/internal/realtimeproto"
	"github.com/bukahou/haro/internal/telemetry"
	"github.com/bukahou/haro/internal/terminal"
	"github.com/bukahou/haro/internal/terminaltools"
	"github.com/bukahou/haro/internal/trigger"
)

func main() {
	enrollName := flag.String("enroll", "", "登记声纹：在这台终端上照着念几句话，发给服务端登记，例如 -enroll 主人")
	enrollAppend := flag.Bool("append", false, "和 -enroll 一起用：补录（换了麦克风、换了位置时），加进原来的声纹")
	enrollSeconds := flag.Duration("seconds", 5*time.Second, "和 -enroll 一起用：每句录多久")
	pair := flag.Bool("pair", false, "配对这台终端：显示配对码，在 App 的「添加终端」里输入（或请管理员批准），配好后存下设备凭证")
	pairName := flag.String("name", "", "和 -pair 一起用：这台终端的名字（App 里显示、能改）；不填 = 主机名")
	pairInvite := flag.String("invite", "", "和 -pair 一起用：管理员发的邀请码（有效时直接配好，不用等批准）")
	showVersion := flag.Bool("version", false, "打印版本号后退出")
	versionJSON := flag.Bool("json", false, "和 -version 一起用：输出一行 JSON（program、version、os、arch、go），给安装脚本、CI 读")
	flag.Parse()
	if *showVersion {
		if err := buildinfo.WriteVersion(os.Stdout, "haro", *versionJSON); err != nil {
			fmt.Fprintln(os.Stderr, "打印版本号：", err)
			os.Exit(1)
		}
		return
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(logger)
	if *pair {
		if err := pairTerminal(*pairName, *pairInvite); err != nil {
			fmt.Fprintln(os.Stderr, "配对失败：", err)
			os.Exit(1)
		}
		return
	}
	if *enrollName != "" {
		if err := enroll(logger, *enrollName, *enrollAppend, *enrollSeconds); err != nil {
			fmt.Fprintln(os.Stderr, "登记失败：", err)
			os.Exit(1)
		}
		return
	}
	if err := run(logger); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("haro 退出", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	settings, err := config.LoadTerminalSettings()
	if err != nil {
		return err
	}
	credential, err := deviceCredential(settings, logger)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTelemetry, err := telemetry.Setup(ctx, telemetry.ServiceTerminal, settings.OTLPEndpoint)
	if err != nil {
		return err
	}
	defer func() { // 最多等 telemetry.ShutdownTimeout：采集器连不上时不拖住停止 / 重启
		if err := shutdownTelemetry(); err != nil {
			logger.Warn("退出时遥测没发出去", "err", err)
		}
	}()

	local, err := platform.OpenLocalDevices(logger)
	if err != nil {
		return err
	}
	defer local.Close()
	camera, err := openCamera(ctx, settings, local, logger)
	if err != nil {
		return err
	}
	sounds, err := tones.Load(settings.TonesDir) // 不设 = 内置的不含人声的提示音
	if err != nil {
		return err
	}
	keyboard := trigger.NewKeyboardTrigger(os.Stdin)
	options := assistantOptions(settings, sounds)
	logger.Info("haro 启动", "version", buildinfo.Version, "server", settings.ServerURL,
		"turn_detection", settings.TurnDetection, "barge_in", settings.BargeIn, "camera_backend", settings.CameraBackend)
	zone := config.LocalTimeZone(time.Now())
	logger.Info("时区（日志里的时间按它；用环境变量 TZ 改）", "zone", zone.Name, "utc_offset", zone.Offset, "TZ", zone.TZ)
	for _, note := range settings.RemovedSettingNotes {
		logger.Warn(note)
	}

	// 看守：连服务端 → 等麦克风 → 运行；出什么错都退回去重来，只有关机信号才退出
	supervisor := terminal.NewSupervisor(terminal.SupervisorDependencies{
		Dial: func(ctx context.Context) (terminal.Connection, error) {
			return brainclient.Dial(ctx, brainclient.DialOptions{BaseURL: settings.ServerURL, Credential: credential,
				InputFormat: local.MicrophoneFormat()}, logger)
		},
		Catalog:            local,
		MicrophoneOverride: settings.AudioSource,
		SpeakerOverride:    settings.AudioSink,
		CameraName:         cameraName(camera),
		Tools:              terminaltools.NewServer(camera, buildinfo.Version, logger),
		NewSession: func(conn terminal.Connection, devices terminal.SelectedDevices) terminal.Session {
			logger.Info("🎤 麦克风", "device", devices.Microphone.Name, "id", devices.Microphone.ID, "why", devices.Microphone.Reason)
			if devices.HasSpeaker {
				logger.Info("🔊 音箱", "device", devices.Speaker.Name, "why", devices.Speaker.Reason)
			} else {
				logger.Warn("没有音箱：照常听，回答只写日志", "why", devices.WhyNoSpeaker)
			}
			return assistant.NewAssistant(assistant.Dependencies{
				Manual:     keyboard,
				Microphone: local.OpenMicrophone(devices.Microphone.ID),
				// 配置指定了音箱就一直用它：对话开始时它可能还没开，选出来的是空的（系统默认），之后开了也放错地方
				Speaker: local.OpenSpeaker(cmp.Or(settings.AudioSink, devices.Speaker.ID)),
				Brain:   conn,
			}, options, logger)
		},
		ToneSink: local.OpenSpeaker(settings.AudioSink),
		Offline:  sounds.Offline,
		Online:   sounds.Online,
		NotPaired: func(ctx context.Context) (realtimeproto.PCMAudio, error) {
			return pairing.FetchNotice(ctx, settings.ServerURL, http.DefaultClient)
		},
	}, terminal.DefaultTiming, logger)
	return supervisor.Run(ctx)
}

// deviceCredential 读配对后存下的设备凭证；没配对时为空（服务端局域网的入口不要凭证时照旧能连）。
func deviceCredential(settings config.TerminalSettings, logger *slog.Logger) (string, error) {
	path, err := settings.DeviceCredentialPath()
	if err != nil {
		return "", err
	}
	credential, err := pairing.LoadCredential(path)
	if err != nil {
		return "", err
	}
	if credential == "" {
		logger.Info("这台终端还没配对（haro -pair）：不带设备凭证连服务端，服务端只收配对过的时会被拒绝", "credential_file", path)
	} else {
		logger.Info("带着设备凭证连服务端", "credential_file", path)
	}
	return credential, nil
}

// pairTerminal 是 haro -pair：向服务端登记这台终端，显示配对码，等到批准后存下设备凭证。
func pairTerminal(name, invite string) error {
	settings, err := config.LoadTerminalSettings()
	if err != nil {
		return err
	}
	path, err := settings.DeviceCredentialPath()
	if err != nil {
		return err
	}
	if name == "" {
		if name, err = os.Hostname(); err != nil {
			return fmt.Errorf("取主机名（用 -name 给个名字）: %w", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Printf("服务端：%s\n这台终端：%s\n", settings.ServerURL, name)
	return pairing.Run(ctx, pairing.Options{ServerURL: settings.ServerURL, Name: name, Invite: invite, CredentialFile: path, Out: os.Stdout,
		Client: &http.Client{Timeout: 30 * time.Second}})
}

// enroll 是 haro -enroll：用这台终端的麦克风录音，发给服务端登记声纹（服务端要在线）。
func enroll(logger *slog.Logger, name string, appendMode bool, seconds time.Duration) error {
	settings, err := config.LoadTerminalSettings()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	local, err := platform.OpenLocalDevices(logger)
	if err != nil {
		return err
	}
	defer local.Close()
	microphones, err := local.Microphones()
	if err != nil {
		return err
	}
	microphone, err := terminal.ChooseMicrophone(microphones, settings.AudioSource)
	if err != nil {
		return err
	}
	fmt.Printf("🎤 麦克风：%s（%s）\n服务端：%s\n", microphone.Name, microphone.Reason, settings.ServerURL)
	credential, err := deviceCredential(settings, logger)
	if err != nil {
		return err
	}
	return enrollment.Run(ctx, enrollment.Options{ServerURL: settings.ServerURL, Credential: credential, Name: name,
		Append: appendMode, Seconds: seconds, Recorder: local.OpenRecorder(microphone.ID), In: os.Stdin, Out: os.Stdout,
		Client: &http.Client{Timeout: 60 * time.Second}})
}

// assistantOptions 由配置组装对话选项（系统提示词由服务端持有，终端不发）。
func assistantOptions(settings config.TerminalSettings, sounds tones.Tones) assistant.Options {
	return assistant.Options{
		TurnDetection: settings.TurnDetectionSettings(), // create_response 不填 = 服务端判定说完时自己开始回答
		EchoGuard:     settings.EchoGuard,
		WakeWord:      assistant.WakeWordOptions{IdleTimeout: settings.WakeIdle, SleepTone: sounds.Sleep},
		BargeIn:       settings.BargeIn != config.BargeInOff, // 一开口就停（voice）由 TurnDetection.InterruptResponse 带给服务端
		NoticeTone:    sounds.Notice,
		FailureTone:   sounds.Failure,
		NoticeTones: map[string]realtimeproto.PCMAudio{ // 服务端那边听不见了：和服务端断开时同样的两声
			realtimeproto.NoticeTranscriptionLost:     sounds.Offline,
			realtimeproto.NoticeTranscriptionRestored: sounds.Online,
			realtimeproto.NoticeReminder:              sounds.Reminder, // 到点的提醒没能说出来（服务端的语音合成用不了）
		},
	}
}

// openCamera 选摄像头并准备好（这时不打开，要看的时候才打开）。HARO_CAMERA_DEVICE=none 时不用摄像头，返回 nil。
// 列不出摄像头不退出；要的拍照方式这个系统上不支持时返回错误（配置写错了，启动失败）。
func openCamera(ctx context.Context, settings config.TerminalSettings, local *platform.LocalDevices,
	logger *slog.Logger) (terminal.Camera, error) {
	if settings.CameraDevice == terminal.CameraNone {
		logger.Info("📷 不用摄像头", "why", "配置关闭（HARO_CAMERA_DEVICE=none）")
		return nil, nil
	}
	cameras, err := local.Cameras(ctx)
	if err != nil {
		logger.Warn("列不出摄像头：当作现在没有", "err", err)
	}
	choice := terminal.ChooseCamera(cameras, settings.CameraDevice)
	if choice.ID == "" {
		logger.Info("📷 现在没有摄像头", "why", choice.Reason)
	} else {
		logger.Info("📷 摄像头", "device", choice.Name, "id", choice.ID, "why", choice.Reason)
	}
	return local.OpenCamera(choice, terminal.PickCameraFrom(local, settings.CameraDevice), terminal.CameraOptions{
		Backend:     cameraBackend(settings.CameraBackend),
		CaptureSize: terminal.FrameSize{Width: settings.CameraSize.Width, Height: settings.CameraSize.Height},
		OutputWidth: settings.FrameWidth,
	})
}

// cameraBackend 把配置值换成平台层的选项。
func cameraBackend(value string) terminal.CameraBackend {
	switch value {
	case config.CameraBackendMediaDevices:
		return terminal.CameraMediaDevices
	case config.CameraBackendFFmpeg:
		return terminal.CameraFFmpeg
	default:
		return terminal.CameraAuto
	}
}

// cameraName 让看守随时知道摄像头能不能用；没有摄像头时为 nil。
func cameraName(camera terminal.Camera) func() string {
	if camera == nil {
		return nil
	}
	return camera.CurrentName
}
