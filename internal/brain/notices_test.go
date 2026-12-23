package brain

import (
	"io"
	"log/slog"
	"testing"

	"github.com/bukahou/haro/internal/realtimeproto"
)

func newHubSession(hub *NoticeHub) *Session {
	s := NewSession(Components{Notices: hub}, Options{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.hasSpeaker = true
	return s
}

func received(s *Session) int {
	n := 0
	for {
		select {
		case event := <-s.Events():
			if _, ok := event.(realtimeproto.HaroNotice); ok {
				n++
			}
		default:
			return n
		}
	}
}

// 提示送到这个人最近说话的那台终端；他在哪台都没说过话就送到所有终端；关掉的终端不送。
func TestNoticeGoesToWhereThePersonLastSpoke(t *testing.T) {
	hub := NewNoticeHub()
	kitchen, bedroom := newHubSession(hub), newHubSession(hub)
	defer kitchen.Close()
	notice := realtimeproto.HaroNotice{Kind: realtimeproto.NoticeResearchDone}

	if n := hub.Notify("主人", notice); n != 2 || received(kitchen) != 1 || received(bedroom) != 1 {
		t.Fatalf("没在任何终端说过话：应送到所有终端（%d）", n)
	}
	kitchen.useConversationOf("主人")
	bedroom.useConversationOf("主人") // 后在卧室说的
	if n := hub.Notify("主人", notice); n != 1 || received(bedroom) != 1 || received(kitchen) != 0 {
		t.Fatalf("应只送到最近说话的卧室（%d）", n)
	}
	bedroom.Close()
	if n := hub.Notify("主人", notice); n != 1 || received(kitchen) != 1 {
		t.Fatalf("卧室关了：送到还连着的厨房（%d）", n)
	}
}

// 「响一声」只送给有音箱的：主人最近在说话的那台没有音箱，就送给家里别的；一台都没有的算没送到（交来的一方照没有终端办）。
func TestNoticeSkipsTerminalsWithoutSpeaker(t *testing.T) {
	hub := NewNoticeHub()
	kitchen, bedroom := newHubSession(hub), newHubSession(hub)
	defer kitchen.Close()
	defer bedroom.Close()
	notice := realtimeproto.HaroNotice{Kind: realtimeproto.NoticeReminder}
	kitchen.useConversationOf("主人")
	kitchen.hasSpeaker = false
	if n := hub.Notify("主人", notice); n != 1 || received(bedroom) != 1 || received(kitchen) != 0 {
		t.Errorf("应送到有音箱的卧室（%d）", n)
	}
	bedroom.hasSpeaker = false
	if n := hub.Notify("主人", notice); n != 0 || received(bedroom) != 0 {
		t.Errorf("都没有音箱：算没送到（%d）", n)
	}
}
