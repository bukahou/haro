package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/calendar"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/outreach"
	"github.com/bukahou/haro/internal/quiethours"
	"github.com/bukahou/haro/internal/reminders"
	"github.com/bukahou/haro/internal/retention"
	"github.com/bukahou/haro/internal/todos"
)

// timekeeping 是到点会说话的几样：提醒、日历、要办的，都在 HARO_NOTES_DB 这个库文件里，共用一个调度。
type timekeeping struct {
	scheduler *reminders.Scheduler
	calendar  *calendar.Service
	todos     *todos.Service
	stop      func() error // 先等调度循环退出，再关库
}

// startReminders 打开提醒的存储（和记事本同一个库文件：HARO_NOTES_DB）、日历、要办的（同一个库文件），把原来的提醒收编成日程，
// 再起调度循环（挂在日程上的提醒下一次到点问日历、到期没办的问要办的：先接上再跑）。到点的交给 reach 告诉他；有终端连上时叫醒调度
// （等着终端的提醒可以补说了）。
func startReminders(ctx context.Context, settings config.ServerSettings, removed *retention.Window, notices *brain.NoticeHub, reach *outreach.Service, preferences *outreach.Settings,
	logger *slog.Logger) (timekeeping, error) {
	store, err := reminders.OpenSQLite(ctx, settings.NotesDB)
	if err != nil {
		return timekeeping{}, err
	}
	scheduler := reminders.NewScheduler(store, reach, reminders.SchedulerOptions{}, logger)
	scheduler.UseMissedPoster(reach)
	phrases, err := brain.LoadPhrases(settings.PhrasesFile)
	if err != nil {
		return timekeeping{}, err
	}
	events, err := calendar.OpenStore(ctx, settings.NotesDB)
	if err != nil {
		return timekeeping{}, err
	}
	options := calendarOptions(settings, removed, scheduler, phrases.Say, logger)
	options.Changed = reach.EventChanged // 日程删了、改了时间：它的提醒不用再等他应
	calendarService := calendar.NewService(events, options)
	reach.UseReminders(calendarService, scheduler)
	notices.OnSpoke(reach.Spoke) // 本人说了话：等着他应的要紧提醒算应了
	scheduler.UseEvents(calendarService)
	if err := calendarService.Adopt(ctx); err != nil { // 没收编成的照样到点响，只是日程里看不到：下次启动再来（运行中不再来：正在定的提醒也是先存提醒、再挂日程）
		logger.Error("有原来的提醒没收编成日程", "err", err)
	}
	if err := calendarService.Reconcile(ctx); err != nil { // 核对不了不耽误启动：已经挂着的照样响
		logger.Error("核对日程的提醒出错", "err", err)
	}
	todoStore, err := todos.OpenStore(ctx, settings.NotesDB)
	if err != nil {
		return timekeeping{}, err
	}
	todoService := todos.NewService(todoStore, todoOptions(settings, removed, scheduler.Location(), preferences, phrases.Say, logger))
	scheduler.UseNags(todoService)
	preferences.OnChange(scheduler.Poke) // 安静时段改了：几点催跟着变，重新看睡多久
	notices.OnTerminalJoined(scheduler.Poke)
	running := make(chan struct{})
	go func() {
		defer close(running)
		scheduler.Run(ctx) // ctx 随退出信号结束
	}()
	logger.Info("提醒已开启", "catch_up_window", reminders.CatchUpWindow, "max_active_per_person", reminders.MaxActivePerPerson,
		"zone", scheduler.Location().String(), "todo_nags_per_day", len(settings.TodoNagTimes))
	stop := func() error {
		select {
		case <-running:
		case <-time.After(shutdownReminders):
			logger.Warn("提醒的调度没在期限内停下：照样关库", "timeout", shutdownReminders)
		}
		return errors.Join(store.Close(), events.Close(), todoStore.Close())
	}
	return timekeeping{scheduler: scheduler, calendar: calendarService, todos: todoService, stop: stop}, nil
}

// todoOptions 是要办的部件和部署的配置（到期那天几点催、删掉的留多久）；quiet 是每个人的安静时段。
func todoOptions(settings config.ServerSettings, removed *retention.Window, location *time.Location, quiet quiethours.Book, phrases todos.Phrases, logger *slog.Logger) todos.Options {
	options := todos.Options{Phrases: phrases, Quiet: quiet, Location: location, Logger: logger}
	if purgeDeletedTodos {
		options.Retention = removed
	}
	for _, at := range settings.TodoNagTimes {
		options.NagTimes = append(options.NagTimes, time.Duration(at))
	}
	return options
}

// calendarOptions 是日历的部件和部署的配置（默认提醒、找撞车的范围、删掉的留多久）。
func calendarOptions(settings config.ServerSettings, removed *retention.Window, scheduler *reminders.Scheduler, phrases calendar.Phrases, logger *slog.Logger) calendar.Options {
	return calendar.Options{Scheduler: scheduler, Phrases: phrases, Location: scheduler.Location(), Logger: logger,
		Defaults: calendar.DefaultAlerts{Lead: settings.DefaultAlertLead, AllDayDays: settings.DefaultAllDayAlertDays,
			AllDayTime: time.Duration(settings.DefaultAllDayAlertTime)},
		Conflicts: calendar.ConflictLimits{Days: settings.CalendarConflictDays, Listed: settings.CalendarConflictLimit}, Retention: removed}
}
