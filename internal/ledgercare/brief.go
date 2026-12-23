package ledgercare

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// storeTimeout：情况说明里读写库最多等这么久（库在本机，正常几毫秒）。定值
const storeTimeout = 2 * time.Second

var _ brain.Briefer = (*Service)(nil)

// Brief 实现 brain.Briefer：每次不一样的固定支出到日子了，他下次在家里开口时让模型顺便问一句这次多少，一天最多问一次。
func (s *Service) Brief(person string) brain.Briefing {
	if person == "" {
		return brain.Briefing{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	list, err := s.opts.Books.AskingFixed(ctx, person)
	if err != nil {
		s.logger.Warn("读在问的固定支出出错：这一轮不提", "person", person, "err", err)
		return brain.Briefing{}
	}
	now := s.opts.Now().In(s.opts.Location)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var ids, texts []string
	cut := ""
	for _, f := range list {
		if f.MentionedOn == today.Format(time.DateOnly) || s.cuts.Exhausted(f.ID) {
			continue
		}
		name := fmt.Sprintf("「%s」", f.Name)
		if f.FromOutside { // 情况说明每轮都给：写了的话每轮都算看过别人写的内容
			name = "（照网页、邮件之类记的，要说是什么先查）"
		}
		texts = append(texts, fmt.Sprintf("%s %s（%d月%d日那次）", f.ID, name, f.Asking.Month(), f.Asking.Day()))
		if ids = append(ids, f.ID); s.cuts.Count(f.ID) > 0 {
			cut = brain.CutNote
		}
	}
	if len(ids) == 0 {
		return brain.Briefing{}
	}
	return brain.Briefing{Lines: []string{"固定支出到日子了，金额每次不一样，还不知道这次多少：" + strings.Join(texts, "、") +
		"。先答主人这一句，最后顺便问一句这次多少；他说了多少、说这次没有，用 record_fixed_cost 记（id 是前面那串）。他不接就算了，今天不再问。" + cut},
		Delivered: func() {
			late, cancel := context.WithTimeout(context.Background(), storeTimeout)
			defer cancel()
			if err := s.opts.Books.NoteMentioned(late, ids, today); err != nil {
				s.logger.Warn("没记下今天问过了：可能会再问一次", "err", err)
			}
			s.cuts.Forget(ids)
		}, Interrupted: func() { s.cuts.Add(ids) }}
}
