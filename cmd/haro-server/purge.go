package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/backstory"
	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/memory"
)

// 删掉、去掉满期限（config.KeepRemoved，30 天）的彻底删：对话（连图片）、日程和提醒、记忆、背景记录，连同改动记录里存着的内容和向量。
// 找不回来。启动时清一次，之后每天一次；系统时间看着不对时先等一阵（cleanupHold）。每一样删什么、按什么日子算写在各自的 Purge 里。
// 账目（internal/expenses）、盯着的（internal/watches）各自在清，期限一样。

// purgeInterval：多久清一次。purgedPerRound：一次最多彻底删几条对话，再多的第二天接着（每条一个事务，不长时间占着库）。定值
const (
	purgeInterval  = 24 * time.Hour
	purgedPerRound = 200
)

// expiredData 是要清的几处；没开的是 nil。
type expiredData struct {
	keep          time.Duration
	conversations *conversationstore.SQLiteStore
	book          *brain.ConversationBook
	images        *attachments.Files
	background    *backstory.Service
	memory        *memory.Keeper
	calendar      *calendar.Service
	now           func() time.Time
	logger        *slog.Logger
}

// startPurge 在后台清，随 ctx 结束。
func startPurge(ctx context.Context, settings config.ServerSettings, deps services, kit tooling, book *brain.ConversationBook, background *backstory.Service,
	logger *slog.Logger, shutdown *shutdownSteps) error {
	expired := expiredData{keep: settings.KeepRemoved(), conversations: deps.conversations, book: book, background: background, memory: kit.memory, calendar: kit.calendar,
		now: time.Now, logger: logger.With("component", "purge")}
	if settings.AttachmentsDir != "" {
		images, err := attachments.OpenFiles(settings.AttachmentsDir)
		if err != nil {
			return err
		}
		expired.images = images
	}
	logger.Info("删掉的对话、日程、记忆满期限彻底删", "keep", expired.keep)
	shutdown.background("彻底删到期的对话、日程、记忆", func() {
		heldFor(ctx, deps.cleanupHold, func() {
			for {
				if err := expired.purge(ctx); err != nil && ctx.Err() == nil {
					logger.Error("彻底删到期的出错（明天再试）", "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(purgeInterval):
				}
			}
		})
	})
	return nil
}

// purge 清一次，一处出错不耽误别的；删了几条写进日志（不写内容）。
func (e expiredData) purge(ctx context.Context) error {
	before := e.now().Add(-e.keep)
	var failed []error
	note := func(what string, err error) {
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", what, err))
		}
	}
	threads, turns, pictures, background, forgotten, events := 0, 0, 0, int64(0), int64(0), 0
	var err error
	if e.conversations != nil {
		threads, turns, err = e.purgeConversations(ctx, before)
		note("对话", err)
		if e.images != nil {
			pictures, err = e.conversations.RemovePurgedImages(ctx, e.images.Remove)
			note("对话里的图片", err)
		}
	}
	if e.background != nil {
		background, err = e.background.Purge(ctx)
		note("背景记录", err)
	}
	if e.memory != nil {
		forgotten, err = e.memory.Purge(ctx, before)
		note("记忆", err)
	}
	if e.calendar != nil {
		events, err = e.calendar.Purge(ctx, before)
		note("日程", err)
	}
	e.logger.Info("彻底删掉到期的", "before", before.Format(time.RFC3339), "conversations", threads, "turns", turns, "pictures", pictures, "background", background,
		"memories", forgotten, "events", events, "failed", len(failed))
	return errors.Join(failed...)
}

// purgeConversations 一条一条彻底删到期的对话；删完从内存里拿掉（不再写盘），按意思找的索引、提示词里的背景跟上。
func (e expiredData) purgeConversations(ctx context.Context, before time.Time) (threads, turns int, err error) {
	people := map[string]bool{}
	for range purgedPerRound {
		purged, ok, err := e.conversations.PurgeThread(ctx, before)
		if err != nil {
			return threads, turns, err
		}
		if !ok {
			break
		}
		if e.book != nil {
			e.book.ForgetThread(purged.Person, purged.Thread)
		}
		if e.memory != nil {
			e.memory.DropTurns(purged.Person, purged.Seqs)
		}
		threads, turns, people[purged.Person] = threads+1, turns+len(purged.Seqs), true
	}
	if e.background != nil {
		for person := range people {
			if err := e.background.Refresh(ctx, person); err != nil {
				return threads, turns, err
			}
		}
	}
	return threads, turns, nil
}
