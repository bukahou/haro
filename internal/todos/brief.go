package todos

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 每轮的情况说明最多写几件（一共几件照写）：每轮都带着，要短。定值
const (
	briefedToday   = 5
	briefedOverdue = 3
)

// storeTimeout：情况说明里读库最多等这么久（库在本机，正常几毫秒）；定值
const storeTimeout = 2 * time.Second

var _ brain.Briefer = (*Service)(nil)

// Brief 实现 brain.Briefer：今天到期的、过期没办的，让模型每轮都知道（带编号，主人说办完了时直接打勾）；都没有就不带。
// 看得到别人写的内容时写下的标题不放进来：情况说明每轮都给，放了的话每轮都算看过别人写的内容。
func (s *Service) Brief(person string) brain.Briefing {
	if person == "" {
		return brain.Briefing{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	open, err := s.Open(ctx, person)
	if err != nil {
		s.logger.Warn("读要办的失败：这一轮不提", "person", person, "err", err)
		return brain.Briefing{}
	}
	var today, overdue []Todo
	for _, todo := range open {
		switch s.StandingOf(todo) {
		case StandingToday:
			today = append(today, todo)
		case StandingOverdue:
			overdue = append(overdue, todo)
		}
	}
	slices.Reverse(overdue) // 最近过期的在前
	var parts []string
	if len(today) > 0 {
		parts = append(parts, "今天到期 "+s.briefed(today, briefedToday, false))
	}
	if len(overdue) > 0 {
		parts = append(parts, "过期没办 "+s.briefed(overdue, briefedOverdue, true))
	}
	if len(parts) == 0 {
		return brain.Briefing{}
	}
	return brain.Briefing{Lines: []string{"主人要办的：" + strings.Join(parts, "；") + "。他没问就不用提；问今天有什么事时说到。"}}
}

// briefed 是写进情况说明的几件，最多 limit 件；withDate 时写上是哪天到期的。
func (s *Service) briefed(todos []Todo, limit int, withDate bool) string {
	texts := make([]string, 0, limit)
	for _, todo := range todos[:min(len(todos), limit)] {
		text := fmt.Sprintf("#%d %s", todo.ID, shorten(todo.Title, spokenTitleRunes))
		if todo.FromOutside {
			text = fmt.Sprintf("#%d（照网页、邮件之类记的，要说是什么先查）", todo.ID)
		}
		switch at := todo.Due.At.In(s.location); {
		case withDate:
			day := todo.Due.Day(s.location)
			text += fmt.Sprintf("（%d月%d日）", day.Month(), day.Day())
		case !todo.Due.DateOnly:
			text += "（" + at.Format("15:04") + " 前）"
		}
		texts = append(texts, text)
	}
	more := ""
	if len(todos) > limit {
		more = "……"
	}
	return fmt.Sprintf("%d 件：%s%s", len(todos), strings.Join(texts, "、"), more)
}
