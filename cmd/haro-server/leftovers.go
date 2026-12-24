package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/expenses"
	"github.com/bukahou/haro/internal/sqliteschema"
)

// 留在盘上、没有别处会清的文件：还原时换下来的旧库文件，没有记录的图片。里面都是主人的内容，这里只数出来写进日志，不删。

// leftover 是一类留下的文件：几个、一共多大。
type leftover struct {
	count int
	bytes int64
}

func (l *leftover) add(bytes int64) {
	l.count++
	l.bytes += bytes
}

// orphanAge：没有记录、又放了这么久的图片才算（图片先写文件再写记录，刚写的可能还没记上）
const orphanAge = 24 * time.Hour

// reportReplacedDatabases 启动时数一次还原换下来的旧库文件，写进日志。
func reportReplacedDatabases(settings config.ServerSettings, logger *slog.Logger) {
	if replaced := replacedDatabases(settings); replaced.count > 0 {
		logger.Warn("还原时换下来的旧库文件还留着（不会自动清，里面是主人的全部内容）：确认用不着了请手动删",
			"files", replaced.count, "bytes", replaced.bytes, "names", "<库>.replaced-*")
	}
}

// reportOrphanImages 启动时数一次没有记录的图片，写进日志。books 为 nil = 没开记账；booksClosed = 记账的库打不开
// （说不清哪些图片还有用，这次不数）。
func reportOrphanImages(ctx context.Context, images *attachments.Files, conversations *conversationstore.SQLiteStore,
	books *expenses.Service, booksClosed bool, logger *slog.Logger) {
	if booksClosed {
		logger.Warn("记账的库打不开：这次不数没有记录的图片")
		return
	}
	orphans, err := orphanImages(ctx, images, conversations, books, time.Now())
	switch {
	case err != nil:
		logger.Warn("数没有记录的图片出错", "err", err)
	case orphans.count > 0:
		logger.Warn("有图片不在任何记录里（存到一半断了、还原过旧的库会这样；不会自动清）", "files", orphans.count, "bytes", orphans.bytes)
	}
}

// replacedDatabases 数各个库还原时换下来的旧文件（连同 -wal、-shm）。
func replacedDatabases(settings config.ServerSettings) leftover {
	var found leftover
	for _, file := range databaseFiles(settings) {
		for _, replaced := range sqliteschema.ReplacedFiles(file.path) {
			found.add(replaced.Size)
		}
	}
	return found
}

// orphanImages 数存图片的目录里不在任何记录里的文件（对话里发的、小票和账目的都没有它），和没写完的临时文件。
func orphanImages(ctx context.Context, images *attachments.Files, conversations *conversationstore.SQLiteStore, books *expenses.Service,
	now time.Time) (leftover, error) {
	files, err := images.List() // 先列文件、再读记录：这期间新传的不会数错
	if err != nil {
		return leftover{}, err
	}
	documents, err := images.Documents() // 对话里发的文件在下面另一层
	if err != nil {
		return leftover{}, err
	}
	files = append(files, documents...)
	recorded := map[string]bool{}
	note := func(ids []string, err error) error {
		for _, id := range ids {
			recorded[id] = true
		}
		return err
	}
	if conversations != nil {
		if err := note(conversations.AttachmentIDs(ctx)); err != nil {
			return leftover{}, err
		}
	}
	if books != nil {
		if err := note(books.ImageIDs(ctx)); err != nil {
			return leftover{}, err
		}
	}
	var orphans leftover
	for _, file := range files {
		if !recorded[file.ID] && now.Sub(file.WrittenAt) > orphanAge {
			orphans.add(file.Size)
		}
	}
	return orphans, nil
}
