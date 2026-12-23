package webpage

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/html"
)

// peakHeap 是跑 run 的时候堆最高到多少 MiB。
func peakHeap(run func()) uint64 {
	var peak atomic.Uint64
	stop, stopped := make(chan struct{}), make(chan struct{})
	runtime.GC()
	go func() {
		defer close(stopped)
		for {
			var now runtime.MemStats
			runtime.ReadMemStats(&now)
			peak.Store(max(peak.Load(), now.HeapInuse))
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	run()
	close(stop)
	<-stopped
	return peak.Load() >> 20
}

// hostilePages 是下载下来不到 3 MB、解开可能几 GB，或者解起来没完没了的网页。
func hostilePages() map[string]string {
	const size = maxBytes - 4096
	fill := func(unit string) string { return strings.Repeat(unit, size/len(unit)) }
	fonts := func(count int) string {
		var out strings.Builder
		for i := range count {
			fmt.Fprintf(&out, "<font size=%d>", i)
		}
		return out.String()
	}
	attributes := func(count int) string {
		var out strings.Builder
		for i := range count {
			fmt.Fprintf(&out, " a%x", i)
		}
		return out.String()
	}
	near := func(unit string, pieces int) string { return strings.Repeat(unit, (maxPieces-1000)/pieces) } // 差一点到标签的上限
	return map[string]string{
		"没关的格式标签":        "<p>" + fonts(40) + strings.Repeat("<p>x", 100_000),
		"没关的格式标签，很多个":    "<p>" + fonts(100_000) + strings.Repeat("<p>x", 200_000),
		"带很多属性的格式标签":     "<p><font" + attributes(100_000) + ">" + strings.Repeat("<p>x", 200_000),
		"表格里关不上的格式标签":    "<p>" + fonts(40) + "<table>" + strings.Repeat("</font>", 40) + "</table>" + strings.Repeat("<p>x", 200_000),
		"拆开写的格式标签":       strings.Repeat("<<b>font size=1>", 5000) + strings.Repeat("<p>x", 200_000),
		"xmp 里写的格式标签":    "<svg></svg><math><xmp>" + fonts(40) + "</xmp></math>" + strings.Repeat("<p>x", 200_000),
		"交错的格式标签":        fill("<b><p></b>"),
		"nobr":           fill("<nobr>"),
		"一层很长的类名":        `<div class="` + strings.Repeat("a", 1<<20) + `">` + strings.Repeat("<p>x</p>", 200_000),
		"一层很多个类名":        `<div class="` + strings.Repeat("a ", 1<<19) + `">` + strings.Repeat("<p>x</p>", 200_000),
		"很多层很长的编号":       strings.Repeat(`<div id="`+strings.Repeat("b", 5000)+`">`, 300) + strings.Repeat("<p>x</p>", 100_000),
		"很多层，每一行编号都不同":   strings.Repeat(`<div class="abcdefghijkl">`, 400) + distinct("<p id=%x>x", 140_000),
		"标签的名字很长":        strings.Repeat("<"+strings.Repeat("z", 5000)+">", 300) + strings.Repeat("<p>x</p>", 100_000),
		"很多个空标签":         fill("<p>"),
		"很多格":            "<table>" + fill("<td>x"),
		"很多张没关的表":        fill("<table>x"),
		"很多个选项":          fill("<option>"),
		"一个标签上很多属性":      "<p" + attributes(400_000) + ">x",
		"很多属性以后很多带属性的标签": "<p" + attributes(200_000) + ">" + strings.Repeat("<p a>x", 200_000),
		"很深":                 fill("<div>"),
		"很多行":                fill("a<br>"),
		"全是要换写法的字":           "<p>" + fill("&"),
		"全是实体":               "<p>" + fill("&amp;"),
		"一个字都不隔开":            "<p>" + fill("字"),
		"全是空格隔开的字":           "<p>" + fill("a "),
		"没关的脚本":              "<p>x<script>" + fill("<b>"),
		"没关的注释":              "<p>x<!--" + fill("a"),
		"没关的引号":              `<p>x<p class="` + fill("a"),
		"很多个 </p>（各补一个）":     fill("</p>"),
		"很多个 </br>（各补一个）":    fill("</br>"),
		"很多个 <html>":         fill("<html a=1>"),
		"模板套模板":              fill("<template>"),
		"框架里外交错（补标签多的）":      fill("<table><tr><td><table><caption>"),
		"很多个 <select>":       fill("<select><option>x"),
		"差一点到上限的段":           near("<p>x", 2),
		"差一点到上限的格":           "<table>" + near("<td>x", 2),
		"差一点到上限的表":           near("<table>x", 2),
		"差一点到上限的带编号的段":       near("<p id=a>x", 2),
		"差一点到上限、一百层里的行":      strings.Repeat("<div>", 100) + near("x<br>", 2),
		"差一点到上限的 </p>":       near("</p>", 1),
		"差一点到上限的列":           "<table>" + near("<col><td>", 2),
		"正文以后的标签":            "</body></html>" + fill("<p>x"),
		"格式标签和正常写法混着，能读得出来的": strings.Repeat("<p><b>一</b><a href=x>二</a></p>", 20_000),
	}
}

func distinct(unit string, count int) string {
	var out strings.Builder
	for i := range count {
		fmt.Fprintf(&out, unit, i)
	}
	return out.String()
}

// packed 把 body 压缩着给。
func packed(body string) http.HandlerFunc {
	var out bytes.Buffer
	writer := gzip.NewWriter(&out)
	_, _ = io.WriteString(writer, body)
	_ = writer.Close()
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(out.Bytes())
	}
}

// 解开以后很大、很费时间的网页：占的内存、花的时间都有上限，读不了的说得出原因；几页一起来也一样。
func TestHostilePagesStayBounded(t *testing.T) {
	const most = 260 // MiB，整个测试程序的（这些网页自己就占一百 MiB）
	pages := hostilePages()
	for name, body := range pages {
		if len(body) > maxBytes {
			t.Fatalf("%s：%d 字节，下载时就拦下了，试不出来", name, len(body))
		}
		started := time.Now()
		var page Page
		var err error
		peak := peakHeap(func() { page, err = open(t.Context(), download{isPage: true, text: []byte(body)}) })
		var known *ReadError
		if err != nil && !errors.As(err, &known) {
			t.Errorf("%s：说不出原因：%v", name, err)
		}
		paths := 0
		for _, line := range page.Lines {
			paths = max(paths, len(line.Path))
		}
		took := time.Since(started)
		t.Logf("%-20s %5.2f 秒 %4d MiB %5d 行 %v", name, took.Seconds(), peak, len(page.Lines), err)
		if peak > most || took > 10*time.Second || paths > maxPathBytes {
			t.Errorf("%s：%v，%d MiB，位置最长 %d", name, took, peak, paths)
		}
	}
	reads := map[string]error{}
	peak := peakHeap(func() {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { packed(pages[r.URL.Query().Get("page")])(w, r) }))
		defer server.Close()
		reader := NewReaderWith(server.Client())
		var mu sync.Mutex
		var all sync.WaitGroup
		for name := range pages {
			all.Go(func() {
				_, err := reader.Read(context.Background(), server.URL+"/?page="+url.QueryEscape(name))
				mu.Lock()
				defer mu.Unlock()
				reads[name] = err
			})
		}
		all.Wait()
	})
	t.Logf("%d 页一起来：最高 %d MiB", len(pages), peak)
	if peak > most+200 { // 发网页的假网站也在这个程序里
		t.Errorf("一起来：%d MiB", peak)
	}
	if err := reads["没关的格式标签"]; err != nil {
		t.Errorf("解得开的照样读得出来：%v", err)
	}
	if err := reads["很多个空标签"]; problemOf(err) != ProblemTooLarge {
		t.Errorf("太大的说得出来：%v", err)
	}
}

// 抄出来的一遍里没有格式标签，也没有多出没数过的：不管原来怎么写。
func TestSlimmedHasNoFormatting(t *testing.T) {
	for name, body := range hostilePages() {
		slim, err := slimmed(strings.NewReader(body))
		if err != nil {
			continue
		}
		tokens, pieces := html.NewTokenizer(bytes.NewReader(slim)), 0
		for tokens.Next() != html.ErrorToken {
			token := tokens.Token()
			if token.Type != html.TextToken {
				pieces++
			}
			if formatting[token.DataAtom] && token.Type != html.TextToken || dropped[token.DataAtom] || len(token.Attr) > 2 {
				t.Errorf("%s：抄出来的里面有 %s", name, token.String()[:20])
				break
			}
		}
		if pieces > maxPieces {
			t.Errorf("%s：%d 个", name, pieces)
		}
	}
}

// 几页一起来：同时在读的、在解的都有上限；等不到的说这会儿忙，不算网站的事。
func TestReadsAFewAtATime(t *testing.T) {
	release := make(chan struct{})
	var now, most atomic.Int32
	reader := readerOf(func(w http.ResponseWriter, _ *http.Request) {
		most.Store(max(most.Load(), now.Add(1)))
		<-release
		now.Add(-1)
		_, _ = io.WriteString(w, "<p>字</p>")
	})
	var reads sync.WaitGroup
	for range maxReading {
		reads.Go(func() {
			if _, err := reader.Read(context.Background(), "https://site.example/"); err != nil {
				t.Error(err)
			}
		})
	}
	for now.Load() < maxReading {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := reader.Read(ctx, "https://site.example/"); problemOf(err) != ProblemBusy {
		t.Errorf("没轮上：%v", err)
	}
	close(release)
	reads.Wait()
	if most.Load() > maxReading {
		t.Errorf("一起读了 %d 页", most.Load())
	}
	if _, err := reader.Read(t.Context(), "https://site.example/"); err != nil {
		t.Errorf("都读完以后：%v", err)
	}
}
