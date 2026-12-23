package outreach

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/accounts"
	"github.com/bukahou/haro/internal/brain"
)

// 早晚的简报：有哪几份、默认几点、能定在什么时候。里面写什么、什么时候出在 internal/briefing。

// Edition 是哪一份简报。
type Edition string

const (
	EditionMorning Edition = "morning"
	EditionEvening Edition = "evening"
)

// editionRule 是一份简报的规矩（都是从 0 点起多久）。
type editionRule struct {
	edition          Edition
	usual            time.Duration // 没定过时几点。来历：用户 2026-12-22「都同意」（07:00、21:00）
	earliest, latest time.Duration // 能定在什么时候之间（都含）
	expires          time.Duration // 那时没出成的（服务端停着），到这时还没出就不出了
	onPhone          bool          // 手机到点弹一条（来历：D41，早上的弹，晚上的只放 App）；和家里走哪条路无关
}

// editionRules 照给主人看的顺序。早上的只能定在中午以前：说的是今天，过了中午就没用了；晚上的说的是明天，下午三点以后才定得准。
var editionRules = []editionRule{
	{edition: EditionMorning, usual: 7 * time.Hour, earliest: 4 * time.Hour, latest: 11*time.Hour + 30*time.Minute, expires: 12 * time.Hour, onPhone: true},
	{edition: EditionEvening, usual: 21 * time.Hour, earliest: 15 * time.Hour, latest: 23*time.Hour + 30*time.Minute, expires: 24 * time.Hour},
}

// Editions 是全部几份，照给主人看的顺序。
func Editions() []Edition {
	editions := make([]Edition, 0, len(editionRules))
	for _, rule := range editionRules {
		editions = append(editions, rule.edition)
	}
	return editions
}

func editionRuleOf(edition Edition) (editionRule, bool) {
	i := slices.IndexFunc(editionRules, func(rule editionRule) bool { return rule.edition == edition })
	if i < 0 {
		return editionRule{}, false
	}
	return editionRules[i], true
}

// Expires 是这一份那天过了几点还没出就不出了（从 0 点起多久）；没有这一份的是 0。
func (e Edition) Expires() time.Duration {
	rule, _ := editionRuleOf(e)
	return rule.expires
}

// BriefingView 是给主人看的一份简报的设置。
type BriefingView struct {
	Edition          Edition
	Enabled          bool
	At, Default      time.Duration // 从 0 点起多久；关着时 At 是再打开会用的
	Earliest, Latest time.Duration
	IsDefault        bool
	OnPhone          bool // 手机到点弹一条；关着的不弹
}

// BriefingChange 改一份简报：UseDefault 回到默认，不和别的一起写；只写了几点也算打开。
type BriefingChange struct {
	UseDefault bool
	Enabled    *bool
	At         *time.Duration
}

func briefingView(rule editionRule, saved map[string]accounts.BriefingSchedule) BriefingView {
	view := BriefingView{Edition: rule.edition, Enabled: true, At: rule.usual, Default: rule.usual, Earliest: rule.earliest, Latest: rule.latest, IsDefault: true}
	if schedule, ok := saved[string(rule.edition)]; ok {
		view.Enabled, view.At, view.IsDefault = !schedule.Off, time.Duration(schedule.Minutes)*time.Minute, false
	}
	view.OnPhone = rule.onPhone && view.Enabled
	return view
}

// BriefingOf 是这个人的这一份几点出、开没开。
func (s *Settings) BriefingOf(person string, edition Edition) BriefingView {
	accountID, _ := s.accountOf(person)
	rule, _ := editionRuleOf(edition)
	return briefingView(rule, s.of(accountID).Briefings)
}

// applyBriefing 把一份简报的改动写进 saved（调用方自己的一份）。
func applyBriefing(saved map[string]accounts.BriefingSchedule, edition Edition, change BriefingChange) error {
	rule, ok := editionRuleOf(edition)
	if !ok {
		return fmt.Errorf("%w：%s", ErrUnknownEdition, edition)
	}
	if change.UseDefault {
		delete(saved, string(edition))
		return nil
	}
	view := briefingView(rule, saved)
	if change.At != nil {
		view.At, view.Enabled = *change.At, true
	}
	if change.Enabled != nil {
		view.Enabled = *change.Enabled
	}
	if view.At < rule.earliest || view.At > rule.latest {
		return &BriefingTimeError{Edition: edition, Earliest: rule.earliest, Latest: rule.latest}
	}
	saved[string(edition)] = accounts.BriefingSchedule{Off: !view.Enabled, Minutes: int(view.At / time.Minute)}
	return nil
}

// BriefingTimeError 是简报定的时间不在能定的范围里（errors.As 判断）。
type BriefingTimeError struct {
	Edition          Edition
	Earliest, Latest time.Duration
}

func (e *BriefingTimeError) Error() string {
	return fmt.Sprintf("这一份简报只能定在 %s 到 %s 之间", clockOf(e.Earliest), clockOf(e.Latest))
}

// clockOf 是一天里的几点（HH:MM），since 是从 0 点起多久。
func clockOf(since time.Duration) string {
	return fmt.Sprintf("%02d:%02d", int(since.Hours()), int(since.Minutes())%60)
}

// BriefingMessage 是 day（那天，只看日期）的这一份简报。编号只看哪天的哪一份：重启、改了时间都还是同一条。
func BriefingMessage(day time.Time, edition Edition) *brain.Outreach {
	return &brain.Outreach{ID: "briefing-" + day.Format(time.DateOnly) + "-" + string(edition), Kind: string(KindBriefing),
		Target: brain.OutreachTarget{Screen: ScreenBriefing, ID: string(edition)}}
}

// OpenableEdition 是点开这一条能看到哪一份：简报只取得到今天的，以前某一天的、不是简报的是空的。now 用家里的时区。
func OpenableEdition(message brain.Outreach, now time.Time) Edition {
	if edition := Edition(message.Target.ID); message.Target.Screen == ScreenBriefing && message.ID == BriefingMessage(now, edition).ID {
		return edition
	}
	return ""
}

// 临时安静。

// MaxSilence：临时安静最长这么久，再长的该改每天的安静时段。来历：用户 2026-12-23 定的第 4 条
const MaxSilence = 24 * time.Hour

// silenceSlack：「安静 24 小时」是先算好时刻再交来的，路上过的这一会儿不算超过。定值
const silenceSlack = time.Minute

// applySilence 改临时安静：到什么时候为止；提前结束的写成到 now 为止（不清掉：当天早些时候推后的那次催，要靠它知道推到了几点）。
func applySilence(settings *accounts.OutreachSettings, until *time.Time, end bool, now time.Time) error {
	active := now.Before(settings.Silence.Until)
	if end {
		if active {
			settings.Silence.Until = now.UTC().Truncate(time.Second)
		}
		return nil
	}
	switch {
	case !until.After(now):
		return ErrSilencePast
	case until.Sub(now) > MaxSilence+silenceSlack:
		return fmt.Errorf("%w（最多 %s 小时）", ErrSilenceTooLong, strconv.Itoa(int(MaxSilence/time.Hour)))
	}
	if !active { // 还安静着的时候改到更晚、更早：还是从原来开始的那时算
		settings.Silence.From = now.UTC().Truncate(time.Second)
	}
	settings.Silence.Until = until.UTC().Truncate(time.Second)
	return nil
}
