// Package dataexport 把一个账号的主人现在看得到的全部打成一个 zip：在后台边读边写，不整份放在内存里，一次只做一份，做好留一天。
// 里面有什么由 Source 写（App 的接口那一层实现：App 里看得到的才有）；这里管怎么写进压缩包、放得下放不下、做到一半停了怎么办、什么时候删。
package dataexport

import (
	"archive/zip"
	"compress/flate"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// 写不下去的原因（errors.Is 判断）。
var (
	// ErrNoSpace：数据盘剩的不够
	ErrNoSpace = errors.New("数据盘剩的地方不够")
	// ErrTooLarge：超过了一份的上限
	ErrTooLarge = errors.New("导出超过了一份的上限")
)

// Archive 是正在写的压缩包。同一时间只写一个文件：开下一个，上一个就写完了。
type Archive struct {
	zip   *zip.Writer
	out   *pacedWriter
	names map[string]bool
	step  func(step string)
}

func newArchive(ctx context.Context, into io.Writer, limit int64, free func() (int64, error), reserve int64, step func(string)) *Archive {
	out := &pacedWriter{ctx: ctx, into: into, limit: limit, free: free, reserve: reserve, resumed: time.Now()}
	archive := &Archive{zip: zip.NewWriter(out), out: out, names: map[string]bool{}, step: step}
	archive.zip.RegisterCompressor(zip.Deflate, func(into io.Writer) (io.WriteCloser, error) { return flate.NewWriter(into, flate.BestSpeed) })
	return archive
}

// Step 记下做到哪了（给主人看进度的键）。
func (a *Archive) Step(step string) { a.step(step) }

// Create 开一个文件，写进返回的 Writer；会压缩。
func (a *Archive) Create(name string) (io.Writer, error) {
	return a.create(name, zip.Deflate, time.Now())
}

// JSON 写一个 JSON 文件。
func (a *Archive) JSON(name string, value any) error {
	into, err := a.Create(name)
	if err != nil {
		return err
	}
	return WriteJSON(into, value)
}

// WriteJSON 把 value 写成给人看得懂的 JSON（缩进，字不转义）。
func WriteJSON(into io.Writer, value any) error {
	encoder := json.NewEncoder(into)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

// Copy 把一个本来就压过的文件（图片、PDF）原样放进去，边读边写。
func (a *Archive) Copy(name string, content io.Reader, at time.Time) error {
	into, err := a.create(name, zip.Store, at)
	if err != nil {
		return err
	}
	_, err = io.Copy(into, content)
	return err
}

func (a *Archive) create(name string, method uint16, at time.Time) (io.Writer, error) {
	if !insideArchive(name) || a.names[strings.ToLower(name)] {
		return nil, fmt.Errorf("压缩包里的文件名不对、或者重名了：%q", name)
	}
	a.names[strings.ToLower(name)] = true
	return a.zip.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: at})
}

// insideArchive 判断 name 是不是老老实实的相对路径：解开时出不了那个目录。
func insideArchive(name string) bool {
	return name != "" && path.Clean(name) == name && !path.IsAbs(name) && name != ".." && !strings.HasPrefix(name, "../") && !strings.ContainsAny(name, "\\:") && utf8.ValidString(name)
}

func (a *Archive) close() error { return a.zip.Close() }

// maxNameRunes 是 FileName 最多留几个字。定值
const maxNameRunes = 80

// FileName 把别人起的名字写成能放进压缩包、哪个系统都解得开的一个文件名（不带目录）；没有像样的名字时为空。调用方在前面加上编号，不会重名，
// 也不会是 Windows 不许用的那几个名字。
func FileName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, name)
	if runes := []rune(name); len(runes) > maxNameRunes { // 留着扩展名
		name = string(runes[:maxNameRunes-20]) + "…" + string(runes[len(runes)-19:])
	}
	if name = strings.Trim(name, ". "); strings.Trim(name, "_") == "" {
		return ""
	}
	return name
}

// 做多久歇多久，家里说话、App 里聊天不会变慢；每写这么多看一次盘。定值
const (
	workSpell  = 40 * time.Millisecond
	checkEvery = 8 << 20
)

// pacedWriter 是写到盘上的那一层：数写了多少（超过上限、盘快满了就停下），取消了马上停，做一会儿歇一会儿。
type pacedWriter struct {
	ctx            context.Context
	into           io.Writer
	limit, reserve int64
	free           func() (int64, error)

	written, checked int64
	resumed          time.Time // 从什么时候接着做的
}

func (w *pacedWriter) Write(p []byte) (int, error) {
	if err := w.pause(); err != nil {
		return 0, err
	}
	if w.written+int64(len(p)) > w.limit {
		return 0, ErrTooLarge
	}
	if w.written-w.checked >= checkEvery || w.checked == 0 {
		w.checked = max(w.written, 1)
		if free, err := w.free(); err != nil {
			return 0, err
		} else if free < w.reserve {
			return 0, ErrNoSpace
		}
	}
	n, err := w.into.Write(p)
	w.written += int64(n)
	return n, err
}

func (w *pacedWriter) pause() error {
	worked := time.Since(w.resumed)
	if worked < workSpell {
		return w.ctx.Err()
	}
	select {
	case <-w.ctx.Done():
		return w.ctx.Err()
	case <-time.After(min(worked, 4*workSpell)):
	}
	w.resumed = time.Now()
	return nil
}
