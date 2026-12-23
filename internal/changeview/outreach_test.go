package changeview

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/outreach"
)

// 怎么找主人改了哪几项：没变的不写；安静时段写几点到几点，关着的写没有，关着时几点改了不算。每一类、每条路都有说法（新加的一类漏写就不过）。
func TestOutreachFields(t *testing.T) {
	view := func(route outreach.Route, enabled bool, start, end time.Duration) outreach.View {
		out := outreach.View{Quiet: outreach.QuietView{Enabled: enabled, Start: start * time.Hour, End: end * time.Hour}}
		for _, kind := range outreach.Kinds() {
			out.Kinds = append(out.Kinds, outreach.KindView{Kind: kind, Route: route})
		}
		return out
	}
	night := view(outreach.RouteApp, true, 23, 7)
	for what, c := range map[string]struct {
		after outreach.View
		want  []string
	}{
		"没变":       {night, nil},
		"白天的一段":    {view(outreach.RouteApp, true, 13, 14), []string{"安静时段：23:00–07:00 → 13:00–14:00"}},
		"不要安静时段了":  {view(outreach.RouteApp, false, 23, 7), []string{"安静时段：23:00–07:00 → 没有"}},
		"跨过半夜的另一段": {view(outreach.RouteApp, true, 22, 8), []string{"安静时段：23:00–07:00 → 22:00–08:00"}},
	} {
		if got := words(t, OutreachFields(night, c.after)); !slices.Equal(got, c.want) {
			t.Errorf("%s：%q", what, got)
		}
	}
	if got := OutreachFields(view(outreach.RouteApp, false, 23, 7), view(outreach.RouteApp, false, 1, 2)); got != nil {
		t.Errorf("关着时几点改了不算：%+v", got)
	}
	for _, route := range outreach.Routes {
		for _, line := range words(t, OutreachFields(view("", true, 23, 7), view(route, true, 23, 7))) {
			label, rest, _ := strings.Cut(line, "：")
			if _, now, _ := strings.Cut(rest, " → "); label == "" || now == "" {
				t.Errorf("%s：没有说法：%q", route, line)
			}
		}
	}
	if got := len(OutreachFields(view(outreach.RouteApp, true, 23, 7), view(outreach.RouteSpeak, true, 23, 7))); got != len(outreach.Kinds()) {
		t.Errorf("每一类都改了：%d 项", got)
	}
}
