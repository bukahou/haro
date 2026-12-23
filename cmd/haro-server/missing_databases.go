package main

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 打开库之前先看一眼库文件：不见了的会建一个空的，看上去像数据全没了，继续用下去新旧两份就分开了。

// databaseFile 是一个库文件。essential：从空的开始会出错的（花费的上限从 0 算起、所有人被登出）。
type databaseFile struct {
	label, path string
	essential   bool
}

// databaseFiles 是按这份配置会打开的库文件（没用上的、只在内存里的不算）。
func databaseFiles(settings config.ServerSettings) []databaseFile {
	var files []databaseFile
	add := func(used bool, file databaseFile) {
		if used && file.path != "" {
			files = append(files, file)
		}
	}
	add(true, databaseFile{label: "花费账本", path: settings.UsageDB, essential: true})
	add(settings.AppAPIEnabled(), databaseFile{label: "账号库", path: settings.AccountsDB, essential: true})
	add(true, databaseFile{label: "对话库", path: settings.ConversationsDB})
	add(settings.ToolGroupOn(config.ToolGroupMemory) || settings.ToolGroupOn(config.ToolGroupReminders),
		databaseFile{label: "记事、提醒、日历、要办的的库", path: settings.NotesDB})
	add(true, databaseFile{label: "账目的库", path: settings.ExpensesDB})
	add(settings.ResearchesWithCloud(), databaseFile{label: "调查的任务账本", path: settings.ResearchDB})
	add(settings.ConnectorsEnabled(), databaseFile{label: "连接器的库", path: settings.ConnectorsDB})
	return files
}

// checkMissingDatabases 在打开任何库之前做：有库文件不见了（或是空文件）、别的库里却有数据，多半是换错了卷、没拷全、
// 还原换到一半 ⇒ 记警告；是花费、账号的库就不启动，设了 HARO_CREATE_MISSING_DATABASES 才从空的开始。
// 都没有数据（全新安装、第一次启动到一半断了）照常启动。
func checkMissingDatabases(ctx context.Context, settings config.ServerSettings, logger *slog.Logger) error {
	var missing []databaseFile
	hasData := false
	for _, file := range databaseFiles(settings) {
		gone, err := sqliteschema.Missing(file.path)
		if err != nil {
			return fmt.Errorf("看%s（%s）: %w", file.label, file.path, err)
		}
		if gone {
			missing = append(missing, file)
		} else if !hasData {
			filled, err := sqliteschema.HasData(ctx, file.path)
			hasData = filled || err != nil // 读不了的（坏了）说不清：当成有
		}
	}
	for _, file := range missing {
		if !hasData {
			logger.Info("新建库（还没有数据）", "label", file.label, "db", file.path)
			continue
		}
		nearby := filesBeside(file.path)
		if file.essential && !settings.CreateMissingDatabases {
			return fmt.Errorf("%s %s 不见了（或是空文件），别的库里却有数据：多半是换错了卷、没拷全，或还原换到一半（旁边的文件：%s）。"+
				"先找回它；确实要从空的开始（例如第一次开 App 的接口），设 HARO_CREATE_MISSING_DATABASES=true 启动一次",
				file.label, file.path, cmp.Or(strings.Join(nearby, "、"), "没有"))
		}
		logger.Warn("库文件不见了（或是空文件），别的库里却有数据：新建一个空的，原来的内容都看不到了", "label", file.label, "db", file.path,
			"nearby", nearby)
	}
	if len(missing) == 0 && settings.CreateMissingDatabases {
		logger.Warn("HARO_CREATE_MISSING_DATABASES 还开着：库文件都在，用不着它了，请去掉（开着时花费、账号的库不见了也照样建空的）")
	}
	return nil
}

// filesBeside 是和 path 同一个目录、名字以它开头的别的文件（升级前的备份、还原换下来的、-wal）：只用来提示，看不了就当没有。
func filesBeside(path string) []string {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil
	}
	var files []string
	for _, entry := range entries {
		if name := entry.Name(); name != filepath.Base(path) && strings.HasPrefix(name, filepath.Base(path)) {
			files = append(files, filepath.Join(filepath.Dir(path), name))
		}
	}
	return files
}
