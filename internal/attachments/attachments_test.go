package attachments

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func pngOf(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for x := range width {
		img.Set(x, 0, color.RGBA{R: 200, A: 255})
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// PNG 转成 JPEG；长边超过上限的等比缩小，小的不放大；解不开的报 ErrUnsupported。
func TestNormalize(t *testing.T) {
	big, err := Normalize(pngOf(t, 3136, 1000))
	if err != nil || big.Width != MaxSide || big.Height != 500 {
		t.Fatalf("大图：%dx%d %v", big.Width, big.Height, err)
	}
	if _, err := jpeg.DecodeConfig(bytes.NewReader(big.JPEG)); err != nil {
		t.Errorf("应存成 JPEG：%v", err)
	}
	if small, err := Normalize(pngOf(t, 200, 100)); err != nil || small.Width != 200 || small.Height != 100 || small.TakenAt != "" {
		t.Errorf("小图不放大：%dx%d %q %v", small.Width, small.Height, small.TakenAt, err)
	}
	if _, err := Normalize([]byte("不是图片")); !errors.Is(err, ErrUnsupported) {
		t.Errorf("解不开：%v", err)
	}
}

// pngHeader 是只有头的 PNG（真彩色带透明）：尺寸和位深看头就知道，不用真造一张大图。
func pngHeader(width, height uint32, bitDepth byte) []byte {
	chunk := append([]byte("IHDR"), binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, width), height)...)
	chunk = append(chunk, bitDepth, 6, 0, 0, 0)
	data := binary.BigEndian.AppendUint32([]byte("\x89PNG\r\n\x1a\n"), uint32(len(chunk)-4))
	return binary.BigEndian.AppendUint32(append(data, chunk...), crc32.ChecksumIEEE(chunk))
}

// jpegHeader 是只有头的 JPEG：frame 是帧头的种类（0xC0 基线、0xC2 渐进式），前面有 JFIF、EXIF 两段。
func jpegHeader(width, height uint16, frame byte) []byte {
	data := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 16, 'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1, 0, 1, 0, 0}
	data = append(data, 0xFF, 0xE1, 0, 6, 'E', 'x', 'i', 'f', 0xFF, frame, 0, 17, 8)
	data = binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(data, height), width)
	return append(data, 3, 1, 0x11, 0, 2, 0x11, 0, 3, 0x11, 0)
}

// 像素数没超、解码要占的内存超了的不解；同样大小、占得少的不在这里拦（只有头，之后解码才报错）。
func TestNormalizeRefusesCostlyImages(t *testing.T) {
	for name, tc := range map[string]struct {
		data    []byte
		refused bool
	}{
		"16 位的大图":       {pngHeader(7000, 7000, 16), true},
		"8 位的同样大小":      {pngHeader(7000, 7000, 8), false},
		"渐进式 JPEG 的大图":  {jpegHeader(7000, 7000, 0xC2), true},
		"基线 JPEG 的同样大小": {jpegHeader(7000, 7000, 0xC0), false},
	} {
		if _, _, err := image.DecodeConfig(bytes.NewReader(tc.data)); err != nil {
			t.Fatalf("%s：头写得不对：%v", name, err)
		}
		_, err := Normalize(tc.data)
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s：%v", name, err)
		}
		if refused := errors.Is(err, errTooCostly); refused != tc.refused {
			t.Errorf("%s：因为占内存被拒 = %v，应为 %v（%v）", name, refused, tc.refused, err)
		}
	}
}

// 文件：存了取得回来、只有自己能读；编号写法不对的不碰文件系统；删掉后取不到，删两次不算错。
func TestFiles(t *testing.T) {
	files, err := OpenFiles(filepath.Join(t.TempDir(), "attachments"))
	if err != nil {
		t.Fatal(err)
	}
	id := "0123456789abcdef0123456789abcdef"
	if err := files.Write(id, []byte("jpeg")); err != nil {
		t.Fatal(err)
	}
	if data, err := files.Read(id); err != nil || string(data) != "jpeg" {
		t.Errorf("取回：%q %v", data, err)
	}
	if info, err := os.Stat(filepath.Join(files.dir, id+".jpg")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("权限：%v %v", info.Mode(), err)
	}
	for _, bad := range []string{"../x", "ABC", ""} {
		if _, err := files.Read(bad); err == nil {
			t.Errorf("%q 不该读得到", bad)
		}
	}
	if err := files.Remove(id); err != nil {
		t.Fatal(err)
	}
	if _, err := files.Read(id); err == nil {
		t.Error("删掉后取不到")
	}
	if err := files.Remove(id); err != nil {
		t.Errorf("删两次：%v", err)
	}
}
