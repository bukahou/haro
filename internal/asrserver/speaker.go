package asrserver

import (
	"math"
	"sync"

	"github.com/bukahou/haro/internal/voiceprint"
)

// SpeakerEmbedder 把一段 16 kHz 语音算成声纹向量（cgo 实现在 internal/sherpa）。
type SpeakerEmbedder interface {
	Embed(samples []float32) ([]float32, error)
}

// SpeakerCheck 是声纹比对：唤醒词要是登记过的人说的才醒；每句话标上是谁说的（这次醒着认出了谁就算他，见 awakeSpeaker）。
// 没有登记任何声纹时不比对（否则谁都用不了）。
type SpeakerCheck struct {
	Embedder    SpeakerEmbedder
	Voiceprints []voiceprint.Voiceprint // 登记了新声纹后整体替换（mu 保护）
	Threshold   float64                 // 相似度达到这个值才算认出来
	// WakeThreshold：唤醒词（只有 1 秒多，声纹算不稳）达到这个值就能唤醒，并算认出是谁（这次醒着的话都算他）。
	// 0 或高于 Threshold 时按 Threshold。
	WakeThreshold float64
	// SureThreshold、SureMargin、SureMarginFloor：确认危险的操作时，这次醒着期间要有一句（唤醒词也算）到过 SureThreshold；或者唤醒词以外的
	// 有一句自己到过 SureMarginFloor、又比第二像的人高 SureMargin 以上（只登记了一个人时没有第二，只看 SureThreshold）。唤醒词太短，分数低时
	// 差距说明不了什么：没登记的人也常常像其中一个多一点。SureThreshold 为 0 时按 Threshold；SureMargin 为 0 = 不看差距
	SureThreshold, SureMargin, SureMarginFloor float64
	// MinEnrollmentSimilarity：登记时几句之间的相似度都要到这个值才存（voiceprint.Unlike）；0 = 不核对
	MinEnrollmentSimilarity float64
	// 远程登记：存到哪、用哪个模型算的；Dir 为空时不接受登记
	Dir   string
	Model string

	mu       sync.RWMutex // 保护 Voiceprints
	enrollMu sync.Mutex   // 登记一次一个（读出原来的声纹、存盘、重新加载）
}

func (c *SpeakerCheck) enabled() bool {
	return c != nil && c.Embedder != nil && len(c.voiceprints()) > 0
}

func (c *SpeakerCheck) voiceprints() []voiceprint.Voiceprint {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Voiceprints
}

// identity 是一段声音像谁。
type identity struct {
	name          string  // 过了门槛的那个人；没认出来为空
	score, second float64 // 最像的人、第二像的人的分数（只登记了一个人时 second 是 -1）
	sure          bool    // 确实像 name（见 SureThreshold）
}

// identify 看一句话像谁：达到 Threshold 才算认出来。
func (c *SpeakerCheck) identify(samples []float32) (identity, error) {
	return c.compare(samples, c.Threshold, true)
}

// identifyWake 比对唤醒词的声纹：达到唤醒的门槛就算认出来；确实像不像不看差距。
func (c *SpeakerCheck) identifyWake(samples []float32) (identity, error) {
	return c.compare(samples, c.wakeThreshold(), false)
}

// identifyAwake 看醒着以后的一句像谁：门槛同唤醒的，够不够像他差距也算。
func (c *SpeakerCheck) identifyAwake(samples []float32) (identity, error) {
	return c.compare(samples, c.wakeThreshold(), true)
}

func (c *SpeakerCheck) compare(samples []float32, threshold float64, byMargin bool) (identity, error) {
	embedding, err := c.Embedder.Embed(samples)
	if err != nil {
		return identity{}, err
	}
	closest, score, second := voiceprint.Closest(c.voiceprints(), embedding)
	found := identity{score: score, second: second}
	if score < threshold {
		return found, nil
	}
	enough := c.SureThreshold
	if enough <= 0 {
		enough = c.Threshold
	}
	found.name = closest
	apart := byMargin && c.SureMargin > 0 && second > -1 && score-second >= c.SureMargin
	found.sure = score >= enough || apart && score >= max(c.wakeThreshold(), c.SureMarginFloor)
	return found, nil
}

// wakeThreshold 是唤醒用的门槛：没设或设得比 Threshold 还高时，就用 Threshold。
func (c *SpeakerCheck) wakeThreshold() float64 {
	if c.WakeThreshold <= 0 || c.WakeThreshold > c.Threshold {
		return c.Threshold
	}
	return c.WakeThreshold
}

// wakeQuality 是一次唤醒的质量：声纹分数 + 音量（多台终端同时听到时，服务端据此选一台回答）。
type wakeQuality struct{ score, level float64 }

// rootMeanSquare 是一段声音的音量（RMS，0–1）。
func rootMeanSquare(samples []float32) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, sample := range samples {
		sum += float64(sample) * float64(sample)
	}
	return math.Sqrt(sum / float64(len(samples)))
}
