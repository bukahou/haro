package brainserver

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/bukahou/haro/internal/realtimeproto"
)

// SpokenNotice 给被拒绝的终端一句放给人听的话（realtimeproto.PairingNoticeRoute）：谁都能要，说的总是同一句，合成一次就留着。
type SpokenNotice struct {
	text   string
	speak  func(ctx context.Context, text string) (realtimeproto.PCMAudio, error)
	limit  *rate.Limiter
	logger *slog.Logger

	mu    sync.Mutex // 合成时也拿着：同时来要的等同一次
	audio realtimeproto.PCMAudio
}

// noticePerMin 是一分钟最多给几次（整个服务端共用）；noticeSynthesis 是合成最多等多久。定值：没配对的终端隔几分钟才来一次
const (
	noticePerMin    = 30
	noticeSynthesis = 20 * time.Second
)

// NewSpokenNotice 创建；speak 把话合成成声音。
func NewSpokenNotice(text string, speak func(ctx context.Context, text string) (realtimeproto.PCMAudio, error), logger *slog.Logger) *SpokenNotice {
	return &SpokenNotice{text: text, speak: speak, limit: rate.NewLimiter(rate.Limit(float64(noticePerMin)/60), noticePerMin), logger: logger}
}

// ServeHTTP 交出那一句；合成不了时只有字，下次来要再试。
func (n *SpokenNotice) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !n.limit.Allow() {
		writeHTTPError(w, http.StatusTooManyRequests, realtimeproto.NewHTTPError(http.StatusTooManyRequests, realtimeproto.CodeRateLimited, "请求太频繁：过一会儿再试"))
		return
	}
	audio := n.spoken(r.Context())
	writeJSON(w, realtimeproto.PairingNotice{Text: n.text, SampleRate: audio.Format.SampleRate, Audio: audio.Data})
}

func (n *SpokenNotice) spoken(ctx context.Context) realtimeproto.PCMAudio {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.audio.Data) > 0 {
		return n.audio
	}
	ctx, cancel := context.WithTimeout(ctx, noticeSynthesis)
	defer cancel()
	audio, err := n.speak(ctx, n.text)
	if err != nil {
		n.logger.Warn("没配对的终端放的那一句没合成出来：只给字", "err", err)
		return realtimeproto.PCMAudio{}
	}
	n.audio = audio
	return audio
}
