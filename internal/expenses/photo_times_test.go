package expenses

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bukahou/haro/internal/attachments"
	"github.com/bukahou/haro/internal/brain"
)

// photoTaken 是一张写着拍摄时间的照片（JPEG，开头插一段 EXIF）。
func photoTaken(t *testing.T, at string) []byte {
	t.Helper()
	little := binary.LittleEndian
	tag := func(id, kind uint16, count, value uint32) []byte {
		entry := little.AppendUint16(little.AppendUint16(nil, id), kind)
		return little.AppendUint32(little.AppendUint32(entry, count), value)
	}
	const mainAt, photoAt, textAt = 8, 8 + 2 + 12 + 4, 8 + 2*(2+12+4)
	exif := append([]byte("II*\x00"), mainAt, 0, 0, 0)
	exif = append(append(append(exif, 1, 0), tag(0x8769, 4, 1, photoAt)...), 0, 0, 0, 0)
	exif = append(append(append(exif, 1, 0), tag(0x9003, 2, uint32(len(at)+1), textAt)...), 0, 0, 0, 0)
	segment := append([]byte("Exif\x00\x00"), append(append(exif, at...), 0)...)
	var picture bytes.Buffer
	if err := jpeg.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 20, 30)), nil); err != nil {
		t.Fatal(err)
	}
	data := binary.BigEndian.AppendUint16([]byte{0xFF, 0xD8, 0xFF, 0xE1}, uint16(len(segment)+2))
	return append(append(data, segment...), picture.Bytes()[2:]...)
}

// captions 是交给代理的几张图前面的说明。
func captions(request brain.ChatRequest) []string {
	var shown []string
	for _, message := range request.Messages {
		if len(message.Images) > 0 {
			shown = append(shown, message.Text)
		}
	}
	return shown
}

// 照片自带的拍摄时间跟着小票：读的时候写明是照片的时间；改顺序、加、删图以后重新读也对得上；重新打开库还在。
func TestPhotoTimesReachTheParser(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "expenses.db")
	files, err := attachments.OpenFiles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var requests []brain.ChatRequest
	open := func() (*Service, *Store) {
		store, err := OpenStore(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		parser := AgentParser{Agent: brain.Agent{Model: recordingModel{requests: &requests, arguments: map[string]any{"readable": true, "merchant": "店",
			"currency": "JPY", "total": "100", "items": []any{}}}}}
		return NewService(ctx, Options{Store: store, Images: files, Parser: parser, Location: time.UTC, Logger: quiet}), store
	}
	service, store := open()
	receipt, _, err := service.Upload(ctx, "主人", [][]byte{photoTaken(t, "2026:12:20 18:33:05"), pngBytes(t)}, Hint{})
	if err != nil {
		t.Fatal(err)
	}
	waitParsed(t, service, "主人", receipt.ID)
	const taken = "（照片自带的拍摄时间：2026-12-20T18:33:05）"
	if got := captions(requests[0]); !slices.Equal(got, []string{"第 1 张" + taken, "第 2 张"}) {
		t.Errorf("第一次读：%v", got)
	}
	service.Wait()
	_ = store.Close()

	service, store = open()
	defer store.Close()
	steps := []func() (Receipt, error){
		func() (Receipt, error) {
			return service.ReorderReceiptImages(ctx, "主人", receipt.ID, []string{receipt.Images[1], receipt.Images[0]})
		},
		func() (Receipt, error) {
			return service.AddReceiptImage(ctx, "主人", receipt.ID, photoTaken(t, "2026:12:21 09:00:00"))
		},
		func() (Receipt, error) {
			return service.RemoveReceiptImage(ctx, "主人", receipt.ID, receipt.Images[0])
		},
	}
	want := [][]string{{"第 1 张", "第 2 张" + taken}, {"第 1 张", "第 2 张" + taken, "第 3 张（照片自带的拍摄时间：2026-12-21T09:00:00）"},
		{"第 1 张", "第 2 张（照片自带的拍摄时间：2026-12-21T09:00:00）"}}
	for i, step := range steps {
		if _, err := step(); err != nil {
			t.Fatal(err)
		}
		waitParsed(t, service, "主人", receipt.ID)
		if got := captions(requests[len(requests)-1]); !slices.Equal(got, want[i]) {
			t.Errorf("第 %d 次改图以后：%v，应为 %v", i+1, got, want[i])
		}
	}
	last, err := service.Receipt(ctx, "主人", receipt.ID)
	if err != nil || len(last.PhotoTimes) != 1 || strings.Contains(last.PhotoTimes[last.Images[1]], "20T") {
		t.Errorf("去掉的图，时间也不留：%v %v", last.PhotoTimes, err)
	}
	service.Wait()
}
