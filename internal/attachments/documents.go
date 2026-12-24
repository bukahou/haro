package attachments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/japanese"
	xunicode "golang.org/x/text/encoding/unicode"

	"github.com/bukahou/haro/internal/pdfpages"
)

// App 里发的文件：PDF 照原样存，文字文件（txt、md、csv）统一换成 UTF-8 存。都是别人写的内容，只存、只交给模型看，不打开里面的东西。

// DocumentKind 是哪种文件；存进库里，也写进契约（FileKind）。
type DocumentKind string

// 收的几种。Word、Excel 不收。
const (
	DocumentPDF  DocumentKind = "pdf"
	DocumentText DocumentKind = "text"
)

// 收的上限。来历：PDF 最多 100 页是 App 第 11 批的方案（模型那边一次最多 600 页）；大小按服务端的内存定 —— 每次请求都要把历史里的文件整个编码一遍再传。
const (
	MaxDocumentPages = 100
	MaxDocumentBytes = 10 << 20
	// MaxTextBytes、MaxTextRunes：文字文件最多多大、几个字（十万字大约十来万 token）
	MaxTextBytes = 1 << 20
	MaxTextRunes = 100_000
)

// 一份文件为什么不收（errors.Is 判断）。
var (
	ErrDocumentTooLarge     = errors.New("文件太大")
	ErrTextTooLarge         = errors.New("文字文件太大")
	ErrDocumentTooManyPages = errors.New("页数太多")
	ErrDocumentTooLong      = errors.New("字数太多")
	ErrDocumentEncrypted    = errors.New("PDF 加了密码")
	ErrDocumentUnreadable   = errors.New("文件读不出来")
	ErrDocumentEncoding     = errors.New("认不出是什么编码的文字")
	ErrDocumentKind         = errors.New("这种文件不收")
	ErrDocumentEmpty        = errors.New("文件是空的")
)

// LimitError 是超过了上限：现在是多少（几页、几个字）。
type LimitError struct {
	Err  error
	Have int
}

func (e *LimitError) Error() string { return fmt.Sprintf("%v（%d）", e.Err, e.Have) }
func (e *LimitError) Unwrap() error { return e.Err }

// Document 是收下的一份文件（还没有编号）。
type Document struct {
	Kind  DocumentKind
	Bytes int
	Pages int // PDF 有几页
	Runes int // 文字文件有几个字
	// Preview 是文字文件开头的一小段：编码认错了主人一眼看得出来
	Preview string
}

const previewRunes = 80

// OpenDocuments 打开（没有就建）存文件的目录：在存图片的目录下面另一层，列图片、清图片碰不到它。
func OpenDocuments(dir string) (*Files, error) {
	return openFiles(filepath.Join(dir, documentsDir), documentSuffix)
}

// Documents 列出存图片的目录下面那一层的文件（见 OpenDocuments；还没有那一层时没有）。
func (f *Files) Documents() ([]StoredFile, error) {
	files, err := (&Files{dir: filepath.Join(f.dir, documentsDir), suffix: documentSuffix}).List()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return files, err
}

// Accept 边收边存 body（不整份放在内存里），看清是什么、有几页、合不合上限，存成编号 id；不收的不留。
func (f *Files) Accept(ctx context.Context, id string, body io.Reader) (Document, error) {
	path, err := f.path(id)
	if err != nil {
		return Document{}, err
	}
	temp, err := os.CreateTemp(f.dir, temporaryPattern)
	if err != nil {
		return Document{}, fmt.Errorf("存文件: %w", err)
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	size, err := io.Copy(temp, io.LimitReader(body, MaxDocumentBytes+1))
	switch {
	case err != nil:
		return Document{}, err
	case size > MaxDocumentBytes:
		return Document{}, ErrDocumentTooLarge
	case size == 0:
		return Document{}, ErrDocumentEmpty
	}
	head := make([]byte, headBytes)
	n, err := temp.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return Document{}, fmt.Errorf("存文件: %w", err)
	}
	head = head[:n]
	document, err := inspect(ctx, temp, head, size)
	if err != nil {
		return Document{}, err
	}
	if err := errors.Join(temp.Chmod(0o600), temp.Close()); err != nil {
		return Document{}, fmt.Errorf("存文件: %w", err)
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return Document{}, fmt.Errorf("存文件: %w", err)
	}
	return document, nil
}

// inspect 看清 file 是什么、有几页；是文字的换成 UTF-8 写回去。head 是它的开头。
func inspect(ctx context.Context, file *os.File, head []byte, size int64) (Document, error) {
	switch at := bytes.Index(head, []byte("%PDF-")); {
	case at >= 0:
		pages, err := pagesOf(ctx, file.Name())
		if errors.Is(err, ErrDocumentUnreadable) && at > 0 { // 只是写到了 PDF 的笔记：整份认得出是文字的当文字收
			if text, textErr := keepAsText(file, size); textErr == nil || errors.Is(textErr, ErrDocumentTooLong) {
				return text, textErr
			}
		}
		return Document{Kind: DocumentPDF, Bytes: int(size), Pages: pages}, err
	case isPacked(head):
		return Document{}, ErrDocumentKind
	}
	return keepAsText(file, size)
}

// headBytes：在开头多少字节里找是不是 PDF（规范允许前面有点别的）。
const headBytes = 1024

// isPacked 认得出几种一定不是文字的：Word、Excel（新的是 zip，旧的是 OLE）、图片、压缩包。
func isPacked(head []byte) bool {
	for _, magic := range []string{"PK\x03\x04", "\xd0\xcf\x11\xe0", "\x89PNG", "\xff\xd8\xff", "GIF8", "\x1f\x8b", "Rar!", "7z\xbc\xaf", "{\\rtf"} {
		if bytes.HasPrefix(head, []byte(magic)) {
			return true
		}
	}
	return false
}

func pagesOf(ctx context.Context, path string) (int, error) {
	pages, err := pdfpages.Count(ctx, path)
	switch {
	case errors.Is(err, pdfpages.ErrEncrypted):
		return 0, ErrDocumentEncrypted
	case errors.Is(err, pdfpages.ErrUnreadable):
		return 0, fmt.Errorf("%w：%w", ErrDocumentUnreadable, err)
	case err != nil:
		return 0, err
	case pages > MaxDocumentPages:
		return 0, &LimitError{Err: ErrDocumentTooManyPages, Have: pages}
	}
	return pages, nil
}

// keepAsText 把 file 里的文字换成 UTF-8 写回去。
func keepAsText(file *os.File, size int64) (Document, error) {
	if size > MaxTextBytes {
		return Document{}, ErrTextTooLarge
	}
	raw := make([]byte, size)
	if _, err := file.ReadAt(raw, 0); err != nil && !errors.Is(err, io.EOF) {
		return Document{}, fmt.Errorf("读文件: %w", err)
	}
	text, err := DecodeText(raw)
	if err != nil {
		return Document{}, err
	}
	if strings.TrimSpace(text) == "" {
		return Document{}, ErrDocumentEmpty
	}
	runes := utf8.RuneCountInString(text)
	if runes > MaxTextRunes {
		return Document{}, &LimitError{Err: ErrDocumentTooLong, Have: runes}
	}
	if err := file.Truncate(0); err != nil {
		return Document{}, fmt.Errorf("存文件: %w", err)
	}
	if _, err := file.WriteAt([]byte(text), 0); err != nil {
		return Document{}, fmt.Errorf("存文件: %w", err)
	}
	return Document{Kind: DocumentText, Bytes: len(text), Runes: runes, Preview: preview(text)}, nil
}

// preview 是开头的一小段，写成一行。
func preview(text string) string {
	runes := []rune(strings.Join(strings.Fields(text[:min(len(text), previewRunes*16)]), " "))
	return strings.ToValidUTF8(string(runes[:min(len(runes), previewRunes)]), "")
}

// DecodeText 认出编码、换成 UTF-8：开头有标记的照标记，合得上 UTF-8 的就是，别的在日文的几种旧编码里挑一个解得最干净的
// （解不出的字最少，其次半角片假名最少：EUC-JP 当成 Shift_JIS 解，会解出一大片半角片假名）。都解不干净时 ErrDocumentEncoding。
func DecodeText(raw []byte) (string, error) {
	for _, marked := range []struct {
		mark  string
		bytes encoding.Encoding
	}{{"\xef\xbb\xbf", nil}, {"\xff\xfe", xunicode.UTF16(xunicode.LittleEndian, xunicode.ExpectBOM)}, {"\xfe\xff", xunicode.UTF16(xunicode.BigEndian, xunicode.ExpectBOM)}} {
		if !bytes.HasPrefix(raw, []byte(marked.mark)) {
			continue
		}
		if marked.bytes == nil {
			raw = raw[len(marked.mark):]
			break
		}
		text, err := marked.bytes.NewDecoder().Bytes(raw)
		if err != nil {
			return "", fmt.Errorf("%w：%w", ErrDocumentEncoding, err)
		}
		return tidied(string(text))
	}
	candidates := []encoding.Encoding{japanese.ShiftJIS, japanese.EUCJP}
	switch {
	case bytes.Contains(raw, []byte("\x1b$")): // 转义序列打头的只有它；每个字节都合得上 UTF-8，要先看
		candidates = []encoding.Encoding{japanese.ISO2022JP}
	case utf8.Valid(raw):
		return tidied(string(raw))
	}
	best, bestScore := "", -1
	for _, tried := range candidates {
		decoded, err := tried.NewDecoder().Bytes(raw)
		if err != nil {
			continue
		}
		text := string(decoded)
		broken, halfWidth := strings.Count(text, "\ufffd"), 0
		for _, r := range text {
			if r >= '\uff61' && r <= '\uff9f' {
				halfWidth++
			}
		}
		if score := broken*len(raw) + halfWidth; bestScore < 0 || score < bestScore {
			best, bestScore = text, score
		}
	}
	if best == "" || strings.Count(best, "\ufffd")*brokenShare > utf8.RuneCountInString(best) {
		return "", ErrDocumentEncoding
	}
	return tidied(best)
}

// brokenShare：解不出的字超过几分之一就算认不出编码。定值：几千字里坏一两个的照收
const brokenShare = 200

// tidied 核对解出来的是不是文字：有 0 字节、控制字太多的是别的文件。
func tidied(text string) (string, error) {
	if strings.ContainsRune(text, 0) {
		return "", ErrDocumentKind
	}
	return strings.ToValidUTF8(strings.ReplaceAll(text, "\r\n", "\n"), "\ufffd"), nil
}
