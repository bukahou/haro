package pdfpages

import (
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"

	"github.com/bukahou/haro/internal/pdfpages/pdfsample"
)

func TestMain(m *testing.M) {
	RunIfCounter() // 测试的程序就是「自己」
	os.Exit(m.Run())
}

func saved(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "a.pdf")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// 数出来的是真的有几页：不信文件自己写的总数；分了几层的、绕圈的都数得对；同一页列几次就算几次，说不准的多算，不少算。
func TestCount(t *testing.T) {
	lying := bytes.Replace(pdfsample.Pages(12, 0), []byte("/Count 12"), []byte("/Count 01"), 1)
	circular := bytes.Replace(pdfsample.Pages(3, 0), []byte("/Kids [3 0 R "), []byte("/Kids [2 0 R "), 1)
	const root, page = "<</Type/Catalog/Pages 2 0 R>>", "<</Type/Page/Parent 2 0 R/MediaBox[0 0 595 842]>>"
	listed := func(times int, node string) string { return strings.Repeat(node+" 0 R ", times) }
	shared := pdfsample.File(root, "<</Type/Pages/Kids ["+listed(600, "3")+"]/Count 1>>", page)
	blanks := pdfsample.File(root, "<</Type/Pages/Kids ["+listed(5, "3 0 R 4")+"]/Count 10>>", page, page)
	branches := pdfsample.File(root, "<</Type/Pages/Kids ["+listed(30, "3")+"]/Count 600>>", "<</Type/Pages/Parent 2 0 R/Kids ["+listed(20, "4")+"]/Count 20>>", page)
	disguised := pdfsample.File(root, "<</Type/Pages/Kids ["+listed(7, "3")+"]/Count 7>>", "<</Type/Page/Parent 2 0 R/Kids []/MediaBox[0 0 595 842]>>")
	inline := pdfsample.File(root, "<</Type/Pages/Kids [<</Type/Page/MediaBox[0 0 595 842]>> <</Type/Page/MediaBox[0 0 595 842]>>]/Count 2>>")
	damaged := pdfsample.File(root, "<</Type/Pages/Kids [3 0 R 99 0 R 4 0 R]/Count 3>>", page, "<</Type/Pages/Parent 2 0 R/Kids 7>>")
	hollow := pdfsample.File(root, "<</Type/Pages/Kids ["+listed(100, "3")+"]>>", "<</Type/Pages/Kids ["+listed(100, "4")+"]>>", "<</Type/Pages/Kids ["+listed(100, "5")+"]>>", "<</Type/Pages/Kids []>>")
	fanned := pdfsample.File(root, "<</Type/Pages/Kids ["+listed(100, "3")+"]>>", "<</Type/Pages/Kids ["+listed(100, "4")+"]>>", "<</Type/Pages/Kids ["+listed(100, "5")+"]>>", page)
	for name, test := range map[string]struct {
		data []byte
		want int
	}{"一页": {pdfsample.Pages(1, 0), 1}, "一百页": {pdfsample.Pages(100, 0), 100}, "写着一页其实十二页": {lying, 12}, "自己指着自己": {circular, 2},
		"同一页列了六百次": {shared, 600}, "几张空白页共用": {blanks, 10}, "直接写在目录里的页": {inline, 2}, "一枝列了三十次": {branches, 600}, "写着是一页、又带着空的下一级": {disguised, 7},
		"有一页没了、有一枝坏了：各算一页": {damaged, 3}, "一层一层翻一百倍": {fanned, MaxPages}, "一层一层翻一百倍、最底下是空的": {hollow, MaxPages},
		"太多了数到上限为止": {pdfsample.Pages(MaxPages+50, 0), MaxPages}} {
		if got, err := Count(t.Context(), saved(t, test.data)); err != nil || got != test.want {
			t.Errorf("%s：%d %v，应是 %d", name, got, err, test.want)
		}
	}
}

// 坏的、加了密码的说得出是哪一种；炸弹（解开几百兆、嵌套几万层）只是读不出来，不把这个进程拖垮、不拖很久。
func TestHostileFiles(t *testing.T) {
	whole := pdfsample.Pages(5, 0)
	encrypted := saved(t, whole)
	locked := model.NewAESConfiguration("user", "owner", 256)
	if err := api.EncryptFile(t.Context(), encrypted, "", locked); err != nil {
		t.Fatal(err)
	}
	if _, err := Count(t.Context(), encrypted); !errors.Is(err, ErrEncrypted) {
		t.Errorf("加了密码：%v", err)
	}
	open := saved(t, whole)
	if err := api.EncryptFile(t.Context(), open, "", model.NewAESConfiguration("", "owner", 256)); err != nil { // 打得开，只是限制了权限
		t.Fatal(err)
	}
	if _, err := Count(t.Context(), open); !errors.Is(err, ErrEncrypted) {
		t.Errorf("空密码的：%v", err)
	}
	var packed bytes.Buffer
	writer := zlib.NewWriter(&packed)
	zeros := make([]byte, 1<<20)
	for range 1200 {
		_, _ = writer.Write(zeros)
	}
	_ = writer.Close()
	bombs := func(count int) []byte {
		objects := []string{"<</Type/Catalog/Pages 2 0 R>>", "<</Type/Pages/Kids[]/Count 0>>"}
		for range count {
			objects = append(objects, fmt.Sprintf("<</Type/ObjStm/N 1000/First 8000/Filter/FlateDecode/Length %d>>\nstream\n%s\nendstream", packed.Len(), packed.String()))
		}
		return pdfsample.File(objects...)
	}
	for name, data := range map[string][]byte{
		"空的": {}, "不是 PDF": []byte("hello"), "只有开头": []byte("%PDF-1.7\n"), "掐了一半": whole[:len(whole)/2], "一堆 %PDF": bytes.Repeat([]byte("%PDF-1.7\n"), 1<<17),
		"一个炸弹": bombs(1), "四个炸弹": bombs(4),
		"嵌套几十万层": pdfsample.File("<</Type/Catalog/Pages 2 0 R>>", "<</Type/Pages/Kids "+strings.Repeat("[", 400_000)+strings.Repeat("]", 400_000)+"/Count 1>>"),
		"只在里面绕":  pdfsample.File("<</Type/Catalog/Pages 2 0 R>>", "<</Type/Pages/Kids ["+strings.Repeat("3 0 R ", 1000)+"]>>", "<</Type/Pages/Kids ["+strings.Repeat("2 0 R ", 1000)+"]>>"),
		"编号大得离谱": []byte("%PDF-1.7\nxref\n0 99999999999\ntrailer<</Size 99999999999/Root 1 0 R>>\nstartxref\n9\n%%EOF"),
	} {
		started := time.Now()
		pages, err := Count(t.Context(), saved(t, data))
		if took := time.Since(started); !errors.Is(err, ErrUnreadable) || took > countTimeout+2*time.Second {
			t.Errorf("%s：%d 页 %v，用了 %v", name, pages, err, took)
		}
	}
	if got, err := Count(t.Context(), saved(t, whole)); err != nil || got != 5 {
		t.Errorf("之后好的照样数得出：%d %v", got, err)
	}
}
