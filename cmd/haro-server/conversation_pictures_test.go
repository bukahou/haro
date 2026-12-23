package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/config"
	"github.com/bukahou/haro/internal/conversationstore"
	"github.com/bukahou/haro/internal/tools"
)

// 交小票的工具取对话里的图：只给本人的，带着照片自带的拍摄时间；别人的、文件没了的都说没有了；没有对话库时没有这一样。
func TestConversationPictures(t *testing.T) {
	settings := config.ServerSettings{AttachmentsDir: t.TempDir()}
	files, err := attachments.OpenFiles(settings.AttachmentsDir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := conversationstore.OpenSQLite(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	kept, lost := strings.Repeat("a", 32), strings.Repeat("b", 32)
	for _, id := range []string{kept, lost} {
		if err := store.AddAttachment(t.Context(), conversationstore.Attachment{ID: id, Person: "主人", Width: 3, Height: 4, TakenAt: "2026-12-20T12:00:00", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := files.Write(kept, []byte("图")); err != nil {
		t.Fatal(err)
	}
	pictures, err := conversationPictures(settings, store)
	if err != nil {
		t.Fatal(err)
	}
	if found, err := pictures(t.Context(), "主人", []string{kept}); err != nil || len(found) != 1 || string(found[0].JPEG) != "图" || found[0].TakenAt != "2026-12-20T12:00:00" {
		t.Errorf("%+v %v", found, err)
	}
	for person, id := range map[string]string{"别人": kept, "主人": lost} {
		if _, err := pictures(t.Context(), person, []string{id}); !errors.Is(err, tools.ErrPictureGone) {
			t.Errorf("%s 的 %s：%v", person, id, err)
		}
	}
	if none, err := conversationPictures(settings, nil); none != nil || err != nil {
		t.Errorf("没有对话库：%v", err)
	}
}
