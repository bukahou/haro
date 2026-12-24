// Package pdfpages 数一份 PDF 有几页。PDF 是别人给的文件：坏的、里面藏着炸弹（一小段解开几百兆、自己指着自己）的都会有，
// 所以在单独的一个进程里数 —— 限内存、限时间，卡住了、用光了只影响这一份，服务端照常。进程就是自己这个程序，换一个参数起（见 RunIfCounter）。
//
// 解析用 pdfcpu；页数照页面的树一页一页数，不信文件自己写的总数。
package pdfpages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	// MaxPages 是数到多少页就不再数（返回 MaxPages，表示至少这么多）。定值：收的最多 100 页，够说清「太多了」
	MaxPages = 5000
	// countTimeout 是数一份最多等多久。定值：100 页、10 MB 的不到一秒
	countTimeout = 20 * time.Second
	// counterMemory 是那个进程最多用多少内存，counterHeap 是 Go 从多少起抓紧回收。来历：服务端的容器一共 512 MiB，平常用一百多；
	// 10 MB 的文件实测用不到 100 MiB
	counterMemory = 256 << 20
	counterHeap   = "120MiB"
	// counterArgument 是叫自己当数页数的进程的参数
	counterArgument = "count-pdf-pages"
)

// 数不出来的原因（errors.Is 判断）。
var (
	// ErrEncrypted：加了密码、限制了权限的，模型那边也打不开
	ErrEncrypted = errors.New("PDF 加了密码")
	// ErrUnreadable：坏了、不是 PDF、解开太大、太久
	ErrUnreadable = errors.New("PDF 读不出来")
)

// answer 是那个进程交回的一行。
type answer struct {
	Pages     int    `json:"pages,omitempty"`
	Encrypted bool   `json:"encrypted,omitempty"`
	Problem   string `json:"problem,omitempty"`
}

// counting 让文件一份一份数：几个同时数会叠加。
var counting = make(chan struct{}, 1)

// Count 数 path 这份 PDF 有几页。
func Count(ctx context.Context, path string) (int, error) {
	select {
	case counting <- struct{}{}:
		defer func() { <-counting }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	program, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("找不到自己的程序: %w", err)
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	limited, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	command := exec.CommandContext(limited, program, counterArgument)
	command.Env = []string{"GOMEMLIMIT=" + counterHeap, "GOMAXPROCS=2", "GOTRACEBACK=none"} // 服务端的凭证都在环境变量里：一样都不给它
	command.Stdin = file
	var out, complaint bytes.Buffer
	command.Stdout, command.Stderr = &out, &limitedBuffer{into: &complaint}
	runErr := command.Run()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	var counted answer
	if runErr != nil || json.Unmarshal(out.Bytes(), &counted) != nil {
		return 0, fmt.Errorf("%w：数页数的进程没有交出结果（%v）%s", ErrUnreadable, runErr, firstLine(complaint.String()))
	}
	switch {
	case counted.Encrypted:
		return 0, ErrEncrypted
	case counted.Problem != "" || counted.Pages <= 0:
		return 0, fmt.Errorf("%w：%s", ErrUnreadable, counted.Problem)
	}
	return counted.Pages, nil
}

// RunIfCounter 在程序一开始调用：是被 Count 叫起来数页数的，数完就退出，不往下走。
func RunIfCounter() {
	if len(os.Args) != 2 || os.Args[1] != counterArgument {
		return
	}
	limitSelf()
	pages, err := countIn(os.Stdin)
	counted := answer{Pages: pages}
	switch {
	case errors.Is(err, ErrEncrypted):
		counted = answer{Encrypted: true}
	case err != nil:
		counted = answer{Problem: brief(err.Error())}
	}
	if json.NewEncoder(os.Stdout).Encode(counted) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// limitedBuffer 只留开头几 KB：崩溃时会打很长的调用栈。
type limitedBuffer struct{ into *bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := 4<<10 - b.into.Len(); room > 0 {
		b.into.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return brief(line)
}

// brief 是错误写进日志的样子：里面可能带着文件里的字，截短。
func brief(text string) string { return strings.ToValidUTF8(text[:min(len(text), 200)], "") }
