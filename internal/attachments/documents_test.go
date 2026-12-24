package attachments

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/unicode"

	"github.com/bukahou/haro/internal/pdfpages"
	"github.com/bukahou/haro/internal/pdfpages/pdfsample"
)

func TestMain(m *testing.M) {
	pdfpages.RunIfCounter() // 数页数的进程就是测试的程序自己
	os.Exit(m.Run())
}

const letter = "お知らせ：三者面談は 1月15日（金）に行います。\n氏名,金額\n山田 太郎,1200\n東京都大田区"

// 几种编码的同一段字都读得出来；分不清、不是文字的说得出是哪一种。
func TestDecodeText(t *testing.T) {
	with := func(e encoding.Encoding, text string) []byte {
		out, err := e.NewEncoder().Bytes([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	kanjiOnly := "日付,店名,金額\n一月十日,東京電力,四千円"
	for name, raw := range map[string][]byte{
		"UTF-8": []byte(letter), "带标记的 UTF-8": []byte("\xef\xbb\xbf" + letter), "Shift_JIS": with(japanese.ShiftJIS, letter), "EUC-JP": with(japanese.EUCJP, letter),
		"ISO-2022-JP": with(japanese.ISO2022JP, letter), "UTF-16 小端": with(unicode.UTF16(unicode.LittleEndian, unicode.UseBOM), letter), "UTF-16 大端": with(unicode.UTF16(unicode.BigEndian, unicode.UseBOM), letter),
		"换行是 CRLF 的": with(japanese.ShiftJIS, strings.ReplaceAll(letter, "\n", "\r\n")),
	} {
		if got, err := DecodeText(raw); err != nil || got != letter {
			t.Errorf("%s：%q %v", name, got, err)
		}
	}
	for name, e := range map[string]encoding.Encoding{"Shift_JIS": japanese.ShiftJIS, "EUC-JP": japanese.EUCJP} {
		if got, err := DecodeText(with(e, kanjiOnly)); err != nil || got != kanjiOnly {
			t.Errorf("全是汉字的 %s：%q %v", name, got, err)
		}
	}
	random := bytes.Repeat([]byte{0xff, 0x81, 0xfe, 0x01, 0x90, 0xf5}, 200)
	if got, err := DecodeText(random); err == nil {
		t.Errorf("一堆乱的：%q", got)
	}
	if _, err := DecodeText([]byte("a\x00b")); !errors.Is(err, ErrDocumentKind) {
		t.Errorf("有 0 字节的：%v", err)
	}
}

// 收下的存得住、取得回；不收的说得出为什么，一点不留。
func TestAccept(t *testing.T) {
	dir := t.TempDir()
	files, err := OpenDocuments(dir)
	if err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	pdf := pdfsample.Pages(12, 100)
	got, err := files.Accept(t.Context(), id, bytes.NewReader(pdf))
	if err != nil || got.Kind != DocumentPDF || got.Pages != 12 || got.Bytes != len(pdf) {
		t.Fatalf("%+v %v", got, err)
	}
	if data, err := files.Read(id); err != nil || !bytes.Equal(data, pdf) {
		t.Errorf("取回：%v", err)
	}
	sjis, _ := japanese.ShiftJIS.NewEncoder().Bytes([]byte(letter))
	if got, err := files.Accept(t.Context(), strings.Repeat("a", 32), bytes.NewReader(sjis)); err != nil || got.Kind != DocumentText || got.Runes != len([]rune(letter)) || !strings.HasPrefix(got.Preview, "お知らせ：三者面談は") {
		t.Errorf("%+v %v", got, err)
	}
	if data, _ := files.Read(strings.Repeat("a", 32)); string(data) != letter {
		t.Errorf("存成 UTF-8：%q", data)
	}
	note := "# PDF 的格式\n开头写着 %PDF-1.7。\n"
	if got, err := files.Accept(t.Context(), strings.Repeat("a", 32), strings.NewReader(note)); err != nil || got.Kind != DocumentText || got.Runes != len([]rune(note)) {
		t.Errorf("写到 PDF 的笔记当文字收：%+v %v", got, err)
	}
	var limit *LimitError
	for name, test := range map[string]struct {
		body io.Reader
		want error
		have int
	}{
		"空的": {strings.NewReader(""), ErrDocumentEmpty, 0}, "只有空白": {strings.NewReader(" \n "), ErrDocumentEmpty, 0}, "太多页": {bytes.NewReader(pdfsample.Pages(101, 0)), ErrDocumentTooManyPages, 101},
		"太长": {strings.NewReader(strings.Repeat("字", MaxTextRunes+1)), ErrDocumentTooLong, MaxTextRunes + 1}, "太大": {io.LimitReader(zeros{}, 1<<40), ErrDocumentTooLarge, 0},
		"太大的文字": {strings.NewReader(strings.Repeat("a", MaxTextBytes+1)), ErrTextTooLarge, 0}, "Word": {strings.NewReader("PK\x03\x04word/document.xml"), ErrDocumentKind, 0},
		"坏的 PDF":       {strings.NewReader("%PDF-1.7\nxx"), ErrDocumentUnreadable, 0},
		"前面有几个字的坏 PDF": {strings.NewReader("\n\x00%PDF-1.7\nxx"), ErrDocumentUnreadable, 0}, "写到 PDF 的笔记太长": {strings.NewReader(note + strings.Repeat("字", MaxTextRunes)), ErrDocumentTooLong, MaxTextRunes + len([]rune(note))}, "传到一半断了": {io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(io.ErrUnexpectedEOF)), io.ErrUnexpectedEOF, 0},
	} {
		_, err := files.Accept(t.Context(), strings.Repeat("b", 32), test.body)
		if !errors.Is(err, test.want) || test.have > 0 && (!errors.As(err, &limit) || limit.Have != test.have) {
			t.Errorf("%s：%v，应是 %v", name, err, test.want)
		}
	}
	if left, err := files.List(); err != nil || len(left) != 2 {
		t.Errorf("不收的不该留下：%+v %v", left, err)
	}
	pictures, err := OpenFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := pictures.Remove(id); err != nil {
		t.Error(err)
	}
	if _, err := files.Read(id); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("按编号删，文件一起没了：%v", err)
	}
	if seen, err := pictures.List(); err != nil || len(seen) != 0 {
		t.Errorf("列图片时看不到文件：%+v %v", seen, err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }
