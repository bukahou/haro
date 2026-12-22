package main

import (
	"bytes"
	"image"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/expenses"
)

// 没有记录的图片只数出来：对话的、小票的都算有记录；刚写的（记录还没写上）、没有记录的分开；临时文件也数。一张都不删。
func TestOrphanImagesAreOnlyCounted(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	images, err := attachments.OpenFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	conversations, err := conversationstore.OpenSQLite(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer conversations.Close()
	books, err := expenses.OpenStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer books.Close()
	service := expenses.NewService(ctx, expenses.Options{Store: books, Images: images, Logger: slog.New(slog.DiscardHandler)})
	spent := time.Now()
	expense, err := service.Create(ctx, "主人", expenses.Draft{Merchant: "ロピア", SpentAt: &spent, Currency: "JPY", Total: "2300"})
	if err != nil {
		t.Fatal(err)
	}
	expense, err = service.AddExpenseImage(ctx, "主人", expense.ID, tinyPNG(t))
	if err != nil {
		t.Fatal(err)
	}
	id := func(letter string) string { return strings.Repeat(letter, 32) }
	for _, image := range []string{id("a"), id("b"), id("c")} { // a 有记录，b 没有，c 没有、但是刚写的
		if err := images.Write(image, []byte("12345")); err != nil {
			t.Fatal(err)
		}
	}
	if err := conversations.AddAttachment(ctx, conversationstore.Attachment{ID: id("a"), Person: "主人", Thread: "voice", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".upload-1"), []byte("123"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, name := range []string{id("a") + ".jpg", id("b") + ".jpg", expense.Images[0] + ".jpg", ".upload-1"} {
		if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	found, err := orphanImages(ctx, images, conversations, service, time.Now())
	if err != nil || found.count != 2 || found.bytes != 5+3 {
		t.Errorf("应数出 b 和那个临时文件：%+v %v", found, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 5 {
		t.Errorf("一个文件都不该少：%v %v", entries, err)
	}
}

// 还原换下来的旧库文件只数出来（连同附属文件），不删；别的库的、备份不算。
func TestReplacedDatabasesAreOnlyCounted(t *testing.T) {
	settings := databaseSettings(t.TempDir())
	for _, file := range []string{settings.NotesDB, settings.NotesDB + ".replaced-20261201-120000", settings.NotesDB + ".replaced-20261201-120000-wal",
		settings.UsageDB + ".replaced-20261202-120000", settings.NotesDB + ".before-schema-v3"} {
		if err := os.WriteFile(file, []byte("1234"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if found := replacedDatabases(settings); found.count != 3 || found.bytes != 12 {
		t.Errorf("应数出 3 个文件：%+v", found)
	}
	if entries, err := os.ReadDir(filepath.Dir(settings.NotesDB)); err != nil || len(entries) != 5 {
		t.Errorf("一个文件都不该少：%v %v", entries, err)
	}
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}
