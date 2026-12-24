package conversationstore

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/brain"
)

// 发的文件跟着那一轮存；旧版程序重写消息时丢掉的，读的时候补得回来（对话、历史、搜到的都一样）。没有文件的一轮不受影响。
func TestFilesSurviveAnOldVersion(t *testing.T) {
	store, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	files := []brain.FileAttachment{{ID: "aaaa", Kind: brain.FilePDF, Name: "合同.pdf", Pages: 3, Bytes: 9}}
	at := time.Unix(1000, 0).UTC()
	save := func(sent []brain.FileAttachment) {
		t.Helper()
		record := brain.ConversationRecord{Person: "主人", History: []brain.ConversationTurn{
			{Seq: 1, At: at, FilesWithheld: true, Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "有没有坑", Files: sent}, {Role: brain.RoleAssistant, Text: "没有"}}},
			{Seq: 2, At: at.Add(time.Minute), Messages: []brain.ChatMessage{{Role: brain.RoleUser, Text: "谢谢坑"}, {Role: brain.RoleAssistant, Text: "好"}}}}}
		if err := store.SaveConversation(record); err != nil {
			t.Fatal(err)
		}
	}
	for name, sent := range map[string][]brain.FileAttachment{"新版存的": files, "旧版重写过的": nil} {
		save(files)
		save(sent)
		record, _, err := store.LoadConversation("主人", "")
		if err != nil || !reflect.DeepEqual(record.History[0].Messages[0].Files, files) || !record.History[0].FilesWithheld || record.History[1].Messages[0].Files != nil {
			t.Errorf("%s，对话：%+v %v", name, record.History, err)
		}
		turns, err := store.ThreadTurns(t.Context(), "主人", "", 0, 10)
		if err != nil || len(turns) != 2 || !reflect.DeepEqual(turns[0].Messages[0].Files, files) && !reflect.DeepEqual(turns[1].Messages[0].Files, files) {
			t.Errorf("%s，历史：%+v %v", name, turns, err)
		}
		found, err := store.SearchTurns(t.Context(), "主人", "有没有", 10)
		if err != nil || len(found) != 1 || !reflect.DeepEqual(found[0].Messages[0].Files, files) {
			t.Errorf("%s，搜到的：%+v %v", name, found, err)
		}
	}
}
