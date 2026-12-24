package config

import (
	"fmt"

	"github.com/caarlos0/env/v11"
)

// ASRSettings 是语音识别服务 haro-asr 的配置。haro-asr 和服务端各自运行（集群里是同一个 Pod 的两个容器），
// 只读这些项；服务端只认它的地址（HARO_ASR_URL）。
//
// 模型文件按目录 + 文件名给出（文件名相对各自的目录），不按文件名猜。文件名的默认值是现在实际在用的那几个
// （开发机上的模型目录里都有）。服务端镜像不靠这些默认值：用哪个文件由镜像自己的 ENV 写明，和拷哪个文件写在一起
// （deploy/server/Dockerfile）。
type ASRSettings struct {
	// LogText：识别出来的话写进日志（排查识别用）。平时关着：别的账号、访客说的话也会写进去
	LogText  bool   `env:"HARO_ASR_LOG_TEXT" envDefault:"false"`
	Listen   string `env:"HARO_ASR_LISTEN,required,notEmpty"`    // 监听地址，例如 127.0.0.1:59126（只对本机开放）
	ModelDir string `env:"HARO_ASR_MODEL_DIR,required,notEmpty"` // SenseVoice 模型目录（词表 tokens.txt 也在这里）
	// SenseVoice 用目录里的哪个模型文件：默认 int8 量化版
	ModelFile      string `env:"HARO_ASR_MODEL_FILE" envDefault:"model.int8.onnx"`
	Threads        int    `env:"HARO_ASR_THREADS" envDefault:"4"`     // 推理线程数（实测 4 线程每句 24–35ms，再多收益很小）
	Language       string `env:"HARO_ASR_LANGUAGE" envDefault:"auto"` // auto / zh / en / ja / ko / yue
	VADModel       string `env:"HARO_VAD_MODEL,required,notEmpty"`    // Silero VAD（silero_vad.onnx）：流式转写要用
	TurnModel      string `env:"HARO_TURN_MODEL"`                     // Smart Turn v3（smart-turn-v3.2-cpu.onnx）；空 = 不支持 semantic_vad
	OnnxruntimeLib string `env:"HARO_ONNXRUNTIME_LIB" envDefault:"libonnxruntime.so"`

	// 唤醒词是唯一的对话方式：模型和关键词文件都必填
	KWSModelDir string `env:"HARO_KWS_MODEL_DIR,required,notEmpty"` // sherpa-onnx 唤醒词模型目录（词表 tokens.txt 也在这里）
	// 唤醒词模型（zipformer transducer）用目录里的哪三个文件：默认 chunk-16 那一组，encoder、joiner 用 int8 量化版
	// （decoder 没有量化版）
	KWSEncoderFile string  `env:"HARO_KWS_ENCODER_FILE" envDefault:"encoder-epoch-13-avg-2-chunk-16-left-64.int8.onnx"`
	KWSDecoderFile string  `env:"HARO_KWS_DECODER_FILE" envDefault:"decoder-epoch-13-avg-2-chunk-16-left-64.onnx"`
	KWSJoinerFile  string  `env:"HARO_KWS_JOINER_FILE" envDefault:"joiner-epoch-13-avg-2-chunk-16-left-64.int8.onnx"`
	WakeWordsFile  string  `env:"HARO_WAKE_WORDS_FILE,required,notEmpty"` // 关键词文件（每行：拼音单元 … [:加分] [#门槛] @显示名）
	KWSThreshold   float64 `env:"HARO_KWS_THRESHOLD" envDefault:"0.25"`   // 默认触发门槛（关键词文件里写了 #门槛 的以文件为准）
	KWSScore       float64 `env:"HARO_KWS_SCORE" envDefault:"1.0"`        // 默认加分（关键词文件里写了 :加分 的以文件为准）

	// 声纹：只有登记过的人能唤醒、才会被回答。不设模型 = 关闭；设了但还没人登记 = 不过滤
	SpeakerModel   string `env:"HARO_SPEAKER_MODEL"`                  // sherpa-onnx 说话人识别模型（CAM++）
	SpeakerThreads int    `env:"HARO_SPEAKER_THREADS" envDefault:"2"` // 说话人识别的推理线程数（定值，没有单独实测）
	VoiceprintsDir string `env:"HARO_VOICEPRINTS_DIR"`                // 登记的声纹（终端 haro -enroll 经服务端登记生成；生物特征，只在本地）
	// 一句话的相似度达到这个值才算认出来：只用在这次醒着还没认出是谁时（手动唤醒、唤醒词的声纹算不出来、没开唤醒词）
	SpeakerThreshold float64 `env:"HARO_SPEAKER_THRESHOLD" envDefault:"0.5"`
	// 唤醒词只有 1 秒多，声纹算不稳（真机：同一人同一位置，整句 0.73、唤醒词 0.25–0.38）：唤醒用低一些的门槛。
	// 过了就算认出是谁：这次醒着的话（追问、打断、确认）都算他，不再每句比对（短句、打断句的分数天生偏低）
	WakeSpeakerThreshold float64 `env:"HARO_WAKE_SPEAKER_THRESHOLD" envDefault:"0.2"`
	// 确认危险的操作（删除、取消……）时要更像：这次醒着期间有一句到过 HARO_SURE_SPEAKER_THRESHOLD，或者唤醒词以外的有一句到过
	// HARO_SURE_SPEAKER_MARGIN_FLOOR、又比第二像的人高 HARO_SURE_SPEAKER_MARGIN 以上（只登记了一个人时没有第二，只看前一个）；
	// 不够就请他再说一次、再不够请他在 App 里点。平时说话不看这几个。
	// 来历：0.5 是一句话认出是谁的门槛（同一个人整句约 0.73）；0.15 没有真机的数，先取同一个人和旁人平常差距（约 0.3）的一半；0.35 也没有真机的数，
	// 先取唤醒的门槛 0.2 和 0.5 的中间：没登记的人、电视的 0.2 上下不能只靠差距就过。真机再调。MARGIN 设 0 = 不看差距
	SureSpeakerThreshold float64 `env:"HARO_SURE_SPEAKER_THRESHOLD" envDefault:"0.5"`
	SureSpeakerMargin    float64 `env:"HARO_SURE_SPEAKER_MARGIN" envDefault:"0.15"`
	SureSpeakerFloor     float64 `env:"HARO_SURE_SPEAKER_MARGIN_FLOOR" envDefault:"0.35"`
	// 登记声纹时几句两两比，相似度低于这个值的那一句要重读：都够了才存，原来的声纹不动。0 = 不核对
	// （来历：真机上同一个人的短句常在 0.5 上下，按 0.6 会把好的也退回；先取 0.4，按真机的分数再调）
	EnrollmentMinSimilarity float64 `env:"HARO_ENROLLMENT_MIN_SIMILARITY" envDefault:"0.4"`
}

// LoadASRSettings 读取并校验 haro-asr 的配置。
func LoadASRSettings() (ASRSettings, error) {
	settings, err := env.ParseAs[ASRSettings]()
	if err != nil {
		return settings, err
	}
	return settings, settings.validate()
}

func (s ASRSettings) validate() error {
	for name, threads := range map[string]int{"HARO_ASR_THREADS": s.Threads, "HARO_SPEAKER_THREADS": s.SpeakerThreads} {
		if threads < 1 {
			return fmt.Errorf("%s 至少是 1，现在是 %d", name, threads)
		}
	}
	if s.SpeakerModel != "" && s.VoiceprintsDir == "" {
		return fmt.Errorf("设了 HARO_SPEAKER_MODEL 就要设 HARO_VOICEPRINTS_DIR（登记的声纹放在哪）")
	}
	for name, threshold := range map[string]float64{"HARO_KWS_THRESHOLD": s.KWSThreshold, "HARO_SPEAKER_THRESHOLD": s.SpeakerThreshold,
		"HARO_WAKE_SPEAKER_THRESHOLD": s.WakeSpeakerThreshold, "HARO_SURE_SPEAKER_THRESHOLD": s.SureSpeakerThreshold, "HARO_SURE_SPEAKER_MARGIN": s.SureSpeakerMargin,
		"HARO_SURE_SPEAKER_MARGIN_FLOOR": s.SureSpeakerFloor, "HARO_ENROLLMENT_MIN_SIMILARITY": s.EnrollmentMinSimilarity} {
		if threshold < 0 || threshold > 1 {
			return fmt.Errorf("%s 要在 0–1 之间，现在是 %v", name, threshold)
		}
	}
	return nil
}
