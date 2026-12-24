// Package pdfsample 造测试用的 PDF：几页、每页多大由测试定。
package pdfsample

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"strings"
)

// File 把 objects 依次编成 1、2、3……号对象，写成一份 PDF；1 号是目录。
func File(objects ...string) []byte {
	var out bytes.Buffer
	out.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objects))
	for i, object := range objects {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	start := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&out, "trailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, start)
	return out.Bytes()
}

// Pages 是 count 页的一份；padding 是每页另外塞多少字节压不动的内容（扫描件那样大）。
func Pages(count, padding int) []byte {
	kids := make([]string, count)
	objects := []string{"<</Type/Catalog/Pages 2 0 R>>", ""}
	for i := range count {
		kids[i] = fmt.Sprintf("%d 0 R ", 3+2*i)
		content := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (page %d) Tj ET", i+1)
		if padding > 0 {
			noise := make([]byte, padding)
			random := rand.NewChaCha8([32]byte{byte(i)})
			_, _ = random.Read(noise)
			content += "\n%" + strings.NewReplacer("\n", "x", "\r", "x", "endstream", "").Replace(string(noise))
		}
		objects = append(objects, fmt.Sprintf("<</Type/Page/Parent 2 0 R/MediaBox[0 0 595 842]/Contents %d 0 R/Resources<</Font<</F1<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>>>>>>>", 4+2*i),
			fmt.Sprintf("<</Length %d>>\nstream\n%s\nendstream", len(content), content))
	}
	objects[1] = fmt.Sprintf("<</Type/Pages/Kids [%s]/Count %d>>", strings.Join(kids, ""), count)
	return File(objects...)
}
