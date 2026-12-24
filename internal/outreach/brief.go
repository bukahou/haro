package outreach

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/conversationstore"
)

// 没人应的要紧提醒，他下次开口时告诉他（附在情况说明里）。说过、没人应的在这里说（Brief）；那时没能说成的由提醒的调度说
// （reminders.Scheduler.Brief 的「错过了」），这边只告诉它之前还有几次、听完以后把它们记成应过。

// briefedAtMost：一次最多附上几件没确认的，再多的只说还有几件、留到下一次：一口气说十几件听不进去，主人这次问的反而答不好。定值
const briefedAtMost = 3

// unanswered 是同一个提醒没确认的几次。
type unanswered struct {
	latest  conversationstore.OutreachMessage
	earlier []conversationstore.OutreachMessage // latest 之前的几次，早的在前
}

func (u unanswered) all() []conversationstore.OutreachMessage {
	return append(slices.Clone(u.earlier), u.latest)
}

// sameReminder 判断两条是不是同一个提醒（同一条日程、同样的提前量）的两次。没有日程的旧提醒认不出来，各算各的。
func sameReminder(a, b brain.Outreach) bool {
	return a.Target.ID != "" && a.Target.Screen == b.Target.Screen && a.Target.ID == b.Target.ID && a.Lead == b.Lead
}

// byReminder 把没确认的几条（早的在前）按提醒归在一起，按最近一次的先后排。
func byReminder(messages []conversationstore.OutreachMessage) []unanswered {
	var groups []unanswered
	for _, message := range messages {
		group := unanswered{latest: message}
		if i := slices.IndexFunc(groups, func(group unanswered) bool { return sameReminder(group.latest.Outreach, message.Outreach) }); i >= 0 {
			group.earlier = groups[i].all()
			groups = slices.Delete(groups, i, i+1)
		}
		groups = append(groups, group)
	}
	return groups
}

// LatestOfEach 是没确认的几条（早的在前）里每个提醒最近的一次，按先后：同一个提醒几天都没应的只算一件。
func LatestOfEach(messages []conversationstore.OutreachMessage) []conversationstore.OutreachMessage {
	var latest []conversationstore.OutreachMessage
	for _, group := range byReminder(messages) {
		latest = append(latest, group.latest)
	}
	return latest
}

// earlierNote 是「在这之前还有几次」；没有时为空。how 是那几次怎么了（「没应」「没说成」）。
func earlierNote(count int, first time.Time, how string) string {
	if count == 0 {
		return ""
	}
	return fmt.Sprintf("；在这之前还有 %d 次也%s（最早 %s）", count, how, first.Local().Format("1月2日 15:04"))
}

// Brief 实现 brain.Briefer：说过、一直没人应的要紧提醒，附在他下次开口的情况说明里；他听完那一轮就算应过了。同一个提醒的几次只说一句，
// 最多说 briefedAtMost 件。附上的那一轮被打断，最多再附上一次（brain.BriefingCuts）。
func (s *Service) Brief(person string) brain.Briefing {
	_, records, _ := s.connected()
	if records == nil {
		return brain.Briefing{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	unconfirmed, err := records.UnconfirmedOutreach(ctx, person, howMissed)
	if err != nil {
		s.logger.Warn("读没确认的提醒失败：这一轮不提", "person", person, "err", err)
		return brain.Briefing{}
	}
	groups := slices.DeleteFunc(byReminder(unconfirmed), func(group unanswered) bool {
		key := answerKey(group.latest)
		if !s.cuts.Exhausted(key) {
			return false
		}
		if s.settleAll(ctx, records, group.all(), "附上了几次都被打断，当告诉过了") {
			s.cuts.Forget([]string{key})
		}
		return true
	})
	if len(groups) == 0 {
		return brain.Briefing{}
	}
	left := max(0, len(groups)-briefedAtMost)
	groups = groups[left:] // 最近的几件先说
	var lines, basis, keys []string
	var told []conversationstore.OutreachMessage
	for _, group := range groups {
		message, key := group.latest, answerKey(group.latest)
		words := "「" + brain.WithoutEmotionTags(message.Text) + "」"
		if message.FromOutside {
			words = "（照网页、邮件之类定的，要说是什么先查那时候的日程）"
		}
		how := "主人一直没应"
		if !message.Answer.SaidAgainAt.IsZero() {
			how = "说了两遍，" + how
		}
		earlier := ""
		if len(group.earlier) > 0 {
			earlier = earlierNote(len(group.earlier), group.earlier[0].Due, "没应")
		}
		fact := fmt.Sprintf("要紧的提醒%s（%s 的）%s，不知道他听到没有%s。", words, message.Due.Local().Format("1月2日 15:04"), how, earlier)
		line := fact + "先回答主人这次说的话，再顺便告诉他一声。"
		if s.cuts.Count(key) > 0 {
			line += brain.CutNote
		}
		lines, basis, keys, told = append(lines, line), append(basis, fact), append(keys, key), append(told, group.all()...)
	}
	if left > 0 {
		more := "没确认的要紧提醒除了上面这些，还有 " + strconv.Itoa(left) + " 件更早的"
		lines, basis = append(lines, more+"：只说还有几件、在 App 的「找你的」里看得到，下次再说是什么。"), append(basis, more)
	}
	return brain.Briefing{Lines: lines, Basis: basis, Interrupted: func() { s.cuts.Add(keys) }, Delivered: func() {
		ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
		defer cancel()
		s.settleAll(ctx, records, told, "他开口时告诉过他了")
		s.cuts.Forget(keys)
	}}
}

// settleAll 记下这几条都告诉过他了：算应过，也算看过。有没记成的返回 false。
func (s *Service) settleAll(ctx context.Context, records Records, messages []conversationstore.OutreachMessage, why string) bool {
	done := true
	for _, message := range messages {
		if err := s.settled(ctx, records, message, true, why); err != nil {
			s.logger.Warn("记没确认的提醒告诉过了失败：App 里还标着没确认，之后会再说一次", "id", message.ID, "err", err)
			done = false
		}
	}
	return done
}

// missedBefore 是同一个提醒在 missed 这一次之前、也没能说成、到现在没应过的几次，早的在前。
func missedBefore(ctx context.Context, records Records, person string, missed brain.Outreach) ([]conversationstore.OutreachMessage, error) {
	unconfirmed, err := records.UnconfirmedOutreach(ctx, person, "")
	return slices.DeleteFunc(unconfirmed, func(message conversationstore.OutreachMessage) bool {
		return message.Answer.ToldHow != howMissed || !sameReminder(message.Outreach, missed) || !message.Due.Before(missed.Due)
	}), err
}

// EarlierMisses 实现 reminders.MissedPoster：调度每个提醒只记着最后错过的那一次，要紧的在它之前还有几次也没说成，接在告诉他的那句后面；
// 没有时为空。
func (s *Service) EarlierMisses(person string, missed *brain.Outreach) string {
	_, records, _ := s.connected()
	if records == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	earlier, err := missedBefore(ctx, records, person, *missed)
	if err != nil || len(earlier) == 0 {
		if err != nil {
			s.logger.Warn("没读到之前还有几次没说成：这一句不提", "id", missed.ID, "err", err)
		}
		return ""
	}
	return earlierNote(len(earlier), earlier[0].Due, "没说成")
}

// MissedTold 实现 reminders.MissedPoster：错过的这几条在对话里告诉过他了，里面要紧的不用再标着没确认；同一个提醒之前没说成的几次一起算。
func (s *Service) MissedTold(person string, messages []*brain.Outreach) {
	_, records, _ := s.connected()
	if records == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	for _, missed := range messages {
		told, err := missedBefore(ctx, records, person, *missed)
		if err != nil {
			s.logger.Warn("没读到之前还有几次没说成：App 里还标着没确认", "id", missed.ID, "err", err)
		}
		message, ok, err := records.OutreachMessageOf(ctx, person, missed.ID)
		if err != nil {
			s.logger.Warn("没读到错过的这一条：App 里还标着没确认", "id", missed.ID, "err", err)
		}
		if ok && message.Important {
			told = append(told, message)
		}
		s.settleAll(ctx, records, told, "他开口时告诉过他了")
	}
}
