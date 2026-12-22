package memory

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/bukahou/haro/internal/notes"
)

// fullNotes 是存不进向量的记事库（盘满）。
type fullNotes struct{ notes.Repository }

func (fullNotes) SaveVector(context.Context, notes.Note, string, []float32) (bool, error) {
	return false, errors.New("database or disk is full (13)")
}

// 向量没补成时，日志把两种原因分开写：存不进库、嵌入服务连不上，查起来方向不同。
func TestIndexFailureSaysWhichPartFailed(t *testing.T) {
	const embedderDown, saveFailed = "嵌入服务连不上", "没存进库"
	for name, c := range map[string]struct {
		full, down bool
		want, not  string
	}{
		"存不进库": {full: true, want: saveFailed, not: embedderDown},
		"连不上":  {down: true, want: embedderDown, not: saveFailed},
	} {
		t.Run(name, func(t *testing.T) {
			store := openNotes(t)
			if _, err := store.Save(t.Context(), notes.NewNote{Person: "主人", Content: "不吃香菜", Source: notes.SourceOwner}); err != nil {
				t.Fatal(err)
			}
			if c.full {
				store = fullNotes{store}
			}
			var log bytes.Buffer
			embedder := &scriptedEmbedder{vectors: embeddings, down: c.down}
			NewKeeper(store, embedder, nil, 20, slog.New(slog.NewTextHandler(&log, nil))).indexPending(t.Context())
			if text := log.String(); !strings.Contains(text, c.want) || strings.Contains(text, c.not) {
				t.Errorf("应写「%s」、不写「%s」：%s", c.want, c.not, text)
			}
		})
	}
}
