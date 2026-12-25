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
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/sqliteschema"
	"github.com/bukahou/haro/internal/todos"
)

// 删掉、去掉满期限（config.KeepRemoved，30 天）的彻底删：对话（连图片）、日程和提醒、要办的、记忆、背景记录，连同改动记录里存着的内容和向量。
// 找不回来。启动时清一次，之后每天一次；系统时间看着不对时先等一阵（cleanupHold）。每一样删什么、按什么日子算写在各自的 Purge 里。
// 升到会彻底删的程序以后头三天只数不删（retention.FirstWait）：每一类满了期限的有几条、最早是哪天删的写进日志。要办的后来才开始彻底删，
// 自己等自己的三天（services.removedTodos），别的几类照原来的日子清。
// 账目（internal/expenses）、盯着的（internal/watches）各自在清，期限一样。

// purgeInterval：多久清一次。purgedPerRound：一次最多彻底删几条对话，再多的第二天接着（每条一个事务，不长时间占着库）。定值
const (
	purgeInterval  = 24 * time.Hour
	purgedPerRound = 200
)

// expiredData 是一起等、一起清的几处；没开的是 nil。
type expiredData struct {
	kept          *retention.Window
	conversations *conversationstore.SQLiteStore
	book          *brain.ConversationBook
	images        *attachments.Files
	background    *backstory.Service
	memory        *memory.Keeper
	calendar      *calendar.Service
	todos         *todos.Service
	logger        *slog.Logger
}

// places 是要彻底删东西的每一处（第一次彻底删之前等了多久记在它们的库里）。
func (e expiredData) places() (places []retention.Place) {
	if e.conversations != nil {
		places = append(places, e.conversations)
	}
	if e.memory != nil {
		places = append(places, e.memory)
	}
	if e.calendar != nil {
		places = append(places, e.calendar)
	}
	if e.todos != nil {
		places = append(places, e.todos)
	}
	return places
}

// startPurge 在后台清，随 ctx 结束。
func startPurge(ctx context.Context, settings config.ServerSettings, deps services, kit tooling, book *brain.ConversationBook, background *backstory.Service,
	logger *slog.Logger, shutdown *shutdownSteps) error {
	rounds := expiredRounds(deps, kit, book, background, logger.With("component", "purge"))
	if settings.AttachmentsDir != "" {
		images, err := attachments.OpenFiles(settings.AttachmentsDir)
		if err != nil {
			return err
		}
		rounds[0].images = images
	}
	logger.Info("删掉的对话、日程、要办的、记忆满期限彻底删", "keep", settings.KeepRemoved())
	for _, each := range rounds {
		if _, err := each.kept.Count(ctx, each.places()...); err != nil { // 从这一版第一次启动算起。没记成的照旧等着，什么都不删
			logger.Error("记下彻底删之前等了多久出错", "err", err)
		}
	}
	shutdown.background("彻底删到期的对话、日程、要办的、记忆", func() {
		heldFor(ctx, deps.cleanupHold, func() {
			for {
				next, err := purgeRound(ctx, rounds)
				if err != nil && ctx.Err() == nil {
					logger.Error("彻底删到期的出错（明天再试）", "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(next):
				}
			}
		})
	})
	return nil
}

// expiredRounds 是各自等各自的几份：对话、日程、记忆、背景一份，后来才开始彻底删的要办的一份。
func expiredRounds(deps services, kit tooling, book *brain.ConversationBook, background *backstory.Service, logger *slog.Logger) []expiredData {
	rounds := []expiredData{{kept: deps.removed, conversations: deps.conversations, book: book, background: background, memory: kit.memory, calendar: kit.calendar, logger: logger}}
	if kit.todos != nil {
		rounds = append(rounds, expiredData{kept: deps.removedTodos, todos: kit.todos, logger: logger})
	}
	return rounds
}

// purgeRound 每一份各做一轮，一份出错不耽误别的；next 是多久以后再来（等够了就清，不用再等一天）。
func purgeRound(ctx context.Context, rounds []expiredData) (next time.Duration, err error) {
	next = purgeInterval
	var failed []error
	for _, each := range rounds {
		left, err := each.round(ctx)
		failed = append(failed, err)
		if left > 0 {
			next = min(next, left)
		}
	}
	return next, errors.Join(failed...)
}

// round 做一轮：还没等够（left 是还要等多久）只数不删，等够了彻底删到期的。
func (e expiredData) round(ctx context.Context) (left time.Duration, err error) {
	left, err = e.kept.Count(ctx, e.places()...)
	switch {
	case err != nil:
		return 0, err
	case left > 0:
		return left, e.report(ctx, left)
	default:
		return 0, e.purge(ctx)
	}
}

// report 数每一类满了期限的有几条、最早是哪天删的，写进日志（不写内容）；什么都不删。
func (e expiredData) report(ctx context.Context, left time.Duration) error {
	before := e.kept.FullBefore()
	attributes := []any{"left", left.Round(time.Minute), "before", before.Format(time.RFC3339)}
	var failed []error
	found := 0
	count := func(name, what string, full retention.Full, err error) {
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", what, err))
			return
		}
		attributes, found = append(attributes, name, full.Count), found+full.Count
		if !full.Oldest.IsZero() {
			attributes = append(attributes, name+"_oldest", full.Oldest.Format(time.DateOnly))
		}
	}
	if e.conversations != nil {
		full, err := e.conversations.FullThreads(ctx, before)
		count("conversations", "对话", full, err)
		taken, err := e.conversations.BackstoryTakenByThreads(ctx, before) // 跟着那几条对话没的，没有自己的日子
		count("background_with_conversations", "跟着对话没的背景", retention.Full{Count: taken}, err)
	}
	if e.background != nil {
		full, err := e.background.FullRemoved(ctx, before)
		count("background", "背景记录", full, err)
	}
	if e.memory != nil {
		full, err := e.memory.Full(ctx, before)
		count("memories", "记忆", full, err)
	}
	if e.calendar != nil {
		full, err := e.calendar.Full(ctx, before)
		count("events", "日程", full, err)
	}
	if e.todos != nil {
		full, err := e.todos.Full(ctx, before)
		count("todos", "要办的", full, err)
	}
	if found == 0 {
		e.logger.Info("第一次彻底删之前先等几天：现在没有删掉满了期限的", attributes...)
	} else {
		e.logger.Warn("第一次彻底删之前先等几天：这些删掉已经满了期限，到时候彻底删，找不回来；要留的这几天里还能恢复", attributes...)
	}
	return errors.Join(failed...)
}

// purge 清一次，一处出错不耽误别的；删了几条写进日志（不写内容）。
func (e expiredData) purge(ctx context.Context) error {
	before := e.kept.ExpiredBefore()
	if before.IsZero() {
		return nil
	}
	var failed []error
	note := func(what string, err error) {
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", what, err))
		}
	}
	attributes := []any{"before", before.Format(time.RFC3339)}
	removedWithThreads := 0
	if e.conversations != nil {
		gone, err := e.purgeConversations(ctx, before)
		note("对话", err)
		pictures := 0
		if e.images != nil {
			pictures, err = e.conversations.RemovePurgedImages(ctx, e.images.Remove)
			note("对话里的图片", err)
		}
		removedWithThreads = gone.removed
		attributes = append(attributes, "conversations", gone.threads, "turns", gone.turns, "pictures", pictures, "background_with_conversations", gone.background)
	}
	if e.background != nil {
		background, err := e.background.Purge(ctx, before)
		note("背景记录", err)
		attributes = append(attributes, "background", background+int64(removedWithThreads))
	}
	if e.memory != nil {
		forgotten, err := e.memory.Purge(ctx, before)
		note("记忆", err)
		attributes = append(attributes, "memories", forgotten)
	}
	if e.calendar != nil {
		events, err := e.calendar.Purge(ctx, before)
		note("日程", err)
		attributes = append(attributes, "events", events)
	}
	if e.todos != nil {
		dropped, err := e.todos.Purge(ctx, before)
		note("要办的", err)
		attributes = append(attributes, "todos", dropped)
	}
	e.logger.Info("彻底删掉到期的", append(attributes, "failed", len(failed))...)
	return errors.Join(failed...)
}

// purgedConversations 是彻底删了几条对话、几轮，跟着没的背景几条（removed 是主人已经去掉的）。
type purgedConversations struct{ threads, turns, background, removed int }

// purgeConversations 一条一条彻底删到期的对话；删完从内存里拿掉（不再写盘），按意思找的索引、提示词里的背景跟上。
func (e expiredData) purgeConversations(ctx context.Context, before time.Time) (gone purgedConversations, err error) {
	people := map[string]bool{}
	for range purgedPerRound {
		purged, ok, err := e.conversations.PurgeThread(ctx, before)
		if err != nil {
			return gone, err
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
		gone.threads, gone.turns, people[purged.Person] = gone.threads+1, gone.turns+len(purged.Seqs), true
		gone.background, gone.removed = gone.background+purged.Background, gone.removed+purged.Removed
	}
	if e.background != nil {
		for person := range people {
			if err := e.background.Refresh(ctx, person); err != nil {
				return gone, err
			}
		}
	}
	return gone, nil
}

// --- 升级之前自动留的备份

// startBackupCleanup 每天清掉满期限的备份（sqliteschema.PruneExpired），随 ctx 结束。
func startBackupCleanup(ctx context.Context, settings config.ServerSettings, hold time.Duration, logger *slog.Logger, shutdown *shutdownSteps) {
	shutdown.background("清旧的备份", func() {
		heldFor(ctx, hold, func() {
			for {
				pruneBackups(databaseFiles(settings), time.Now(), logger)
				select {
				case <-ctx.Done():
					return
				case <-time.After(purgeInterval):
				}
			}
		})
	})
}

func pruneBackups(files []databaseFile, now time.Time, logger *slog.Logger) {
	for _, file := range files {
		removed, err := sqliteschema.PruneExpired(file.path, now)
		if err != nil {
			logger.Error("清旧的备份出错（明天再清）", "db", file.path, "err", err)
		}
		if removed > 0 {
			logger.Info("清掉了满期限的备份", "db", file.path, "backups", removed)
		}
	}
}
