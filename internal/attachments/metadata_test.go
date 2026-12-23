package attachments

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bep/imagemeta"
	"golang.org/x/image/draw"
)

// exifTag 是手写的一个 EXIF 标签；value 超过 4 个字节的另放，放在哪由 exifOf 算。
type exifTag struct {
	id, kind uint16
	count    uint32
	value    []byte
}

const (
	asciiKind, shortKind, longKind, rationalKind = 2, 3, 4, 5

	orientationID, exifPointerID, gpsPointerID = 0x0112, 0x8769, 0x8825
	takenID, takenOffsetID                     = 0x9003, 0x9011
	latitudeRefID, latitudeID                  = 0x0001, 0x0002
)

func shortTag(id, value uint16) exifTag {
	return exifTag{id, shortKind, 1, binary.LittleEndian.AppendUint16(nil, value)}
}

func textTag(id uint16, text string) exifTag {
	return exifTag{id, asciiKind, uint32(len(text) + 1), append([]byte(text), 0)}
}

// exifBytes 是一段 EXIF（小端）：主信息里的标签，加上照片信息、位置各一层（空的不写）。
func exifBytes(main, photo, gps []exifTag) []byte {
	size := func(tags []exifTag) uint32 {
		if len(tags) == 0 {
			return 0
		}
		n := 2 + 12*len(tags) + 4
		for _, tag := range tags {
			if len(tag.value) > 4 {
				n += len(tag.value)
			}
		}
		return uint32(n)
	}
	const start = 8
	pointers := 0
	for _, below := range [][]exifTag{photo, gps} {
		if len(below) > 0 {
			pointers++
		}
	}
	photoAt := start + size(main) + uint32(12*pointers)
	if len(main) == 0 {
		photoAt += 6
	}
	gpsAt := photoAt + size(photo)
	if len(photo) > 0 {
		main = append(main, exifTag{exifPointerID, longKind, 1, binary.LittleEndian.AppendUint32(nil, photoAt)})
	}
	if len(gps) > 0 {
		main = append(main, exifTag{gpsPointerID, longKind, 1, binary.LittleEndian.AppendUint32(nil, gpsAt)})
	}
	data := binary.LittleEndian.AppendUint32([]byte("II*\x00"), start)
	for _, tags := range [][]exifTag{main, photo, gps} {
		if len(tags) == 0 {
			continue
		}
		valuesAt := uint32(len(data)) + 2 + 12*uint32(len(tags)) + 4
		data = binary.LittleEndian.AppendUint16(data, uint16(len(tags)))
		var values []byte
		for _, tag := range tags {
			data = binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint16(data, tag.id), tag.kind)
			data = binary.LittleEndian.AppendUint32(data, tag.count)
			if len(tag.value) > 4 {
				data = binary.LittleEndian.AppendUint32(data, valuesAt+uint32(len(values)))
				values = append(values, tag.value...)
				continue
			}
			data = append(data, append(bytes.Clone(tag.value), make([]byte, 4-len(tag.value))...)...)
		}
		data = append(append(data, 0, 0, 0, 0), values...)
	}
	return data
}

// jpegWith 把一段 EXIF 插在 JPEG 的开头；pngWith 把它插在 PNG 的头后面。
func jpegWith(t *testing.T, picture, exif []byte) []byte {
	t.Helper()
	segment := append([]byte("Exif\x00\x00"), exif...)
	if len(segment)+2 > 0xFFFF {
		t.Fatalf("一段最多 64 KiB，现在 %d", len(segment))
	}
	head := binary.BigEndian.AppendUint16([]byte{0xFF, 0xD8, 0xFF, 0xE1}, uint16(len(segment)+2))
	return append(append(head, segment...), picture[2:]...)
}

func pngWith(picture, exif []byte) []byte {
	const header = 8 + 25 // 签名 + IHDR
	chunk := append([]byte("eXIf"), exif...)
	data := binary.BigEndian.AppendUint32(bytes.Clone(picture[:header]), uint32(len(exif)))
	data = binary.BigEndian.AppendUint32(append(data, chunk...), crc32.ChecksumIEEE(chunk))
	return append(data, picture[header:]...)
}

// spots 是正着看的一张图：3 列 2 行，六块颜色都不一样，每块 side 像素见方。
var spotColors = [2][3]color.RGBA{
	{{R: 230, A: 255}, {G: 200, A: 255}, {B: 230, A: 255}},
	{{R: 230, G: 230, A: 255}, {R: 200, B: 200, A: 255}, {R: 250, G: 250, B: 250, A: 255}},
}

// storedFor 是手机按这个方向存下来的像素。规范说的是「存着的第 0 行、第 0 列，正着看时在哪一边」，照它反过来摆。
func storedFor(orientation uint16, side int) *image.RGBA {
	const columns, rows = 3, 2
	sides := map[uint16][2]string{ // 第 0 行在哪边、第 0 列在哪边
		1: {"上", "左"}, 2: {"上", "右"}, 3: {"下", "右"}, 4: {"下", "左"}, 5: {"左", "上"}, 6: {"右", "上"}, 7: {"右", "下"}, 8: {"左", "下"},
	}[orientation]
	width, height := columns, rows
	if orientation >= 5 {
		width, height = rows, columns
	}
	stored := image.NewRGBA(image.Rect(0, 0, width*side, height*side))
	for row := range height {
		for column := range width {
			var x, y int // 这一块正着看时在第几列、第几行
			for i, at := range [2]int{row, column} {
				switch sides[i] {
				case "上":
					y = at
				case "下":
					y = rows - 1 - at
				case "左":
					x = at
				case "右":
					x = columns - 1 - at
				}
			}
			for dy := range side {
				for dx := range side {
					stored.SetRGBA(column*side+dx, row*side+dy, spotColors[y][x])
				}
			}
		}
	}
	return stored
}

// 八种方向（带镜像的也算）存下来都是正的，逐点核对；三种来源（要缩的、不缩的 PNG，JPEG）都一样。
func TestNormalizeTurnsPhotosUpright(t *testing.T) {
	encodePNG := func(img image.Image) []byte {
		var out bytes.Buffer
		if err := png.Encode(&out, img); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	encodeJPEG := func(img image.Image) []byte {
		var out bytes.Buffer
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 100}); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	for orientation := uint16(1); orientation <= 8; orientation++ {
		exif := exifBytes([]exifTag{shortTag(orientationID, orientation)}, nil, nil)
		for name, tc := range map[string]struct {
			data []byte
			side int // 正过来、缩好以后每块多大
		}{
			"PNG":     {pngWith(encodePNG(storedFor(orientation, 48)), exif), 48},
			"JPEG":    {jpegWith(t, encodeJPEG(storedFor(orientation, 48)), exif), 48},
			"要缩的 PNG": {pngWith(encodePNG(storedFor(orientation, 2*MaxSide/3)), exif), MaxSide / 3},
		} {
			picture, err := Normalize(tc.data)
			if err != nil {
				t.Fatalf("方向 %d %s：%v", orientation, name, err)
			}
			if max(abs(picture.Width-3*tc.side), abs(picture.Height-2*tc.side)) > 2 {
				t.Errorf("方向 %d %s：正过来应是 %d×%d，实际 %d×%d", orientation, name, 3*tc.side, 2*tc.side, picture.Width, picture.Height)
				continue
			}
			got, err := jpeg.Decode(bytes.NewReader(picture.JPEG))
			if err != nil {
				t.Fatal(err)
			}
			if at, ok := firstWrongSpot(got, tc.side); ok {
				t.Errorf("方向 %d %s：%s", orientation, name, at)
			}
		}
	}
}

// firstWrongSpot 逐点核对六块颜色（JPEG 有损：颜色信息两点存一份、按 16 点一块压，离边界一块以内的不看，别的每个分量差 12 以内）。
func firstWrongSpot(got image.Image, side int) (string, bool) {
	const edge, tolerance = 17, 12
	for y := range 2 * side {
		for x := range 3 * side {
			if x%side < edge || x%side >= side-edge || y%side < edge || y%side >= side-edge {
				continue
			}
			want := spotColors[y/side][x/side]
			r, g, b, _ := got.At(x, y).RGBA()
			if abs(int(r>>8)-int(want.R)) > tolerance || abs(int(g>>8)-int(want.G)) > tolerance || abs(int(b>>8)-int(want.B)) > tolerance {
				return fmt.Sprintf("(%d, %d) 应是 %v，实际 (%d %d %d)", x, y, want, r>>8, g>>8, b>>8), true
			}
		}
	}
	return "", false
}

func abs(n int) int { return max(n, -n) }

// 先缩后转和先转后缩是同一张图：每个分量最多差 1（取整）。
func TestUprightAfterScalingMatchesBefore(t *testing.T) {
	stored := image.NewRGBA(image.Rect(0, 0, 97, 61))
	for y := range 61 {
		for x := range 97 {
			stored.SetRGBA(x, y, color.RGBA{R: uint8(x*37 + y*11), G: uint8(x * y), B: uint8(255 - x*2), A: 255})
		}
	}
	scale := func(img *image.RGBA, width, height int) *image.RGBA {
		scaled := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.CatmullRom.Scale(scaled, scaled.Rect, img, img.Rect, draw.Over, nil)
		return scaled
	}
	for o := orientation(1); o <= 8; o++ {
		width, height := 48, 30
		after := upright(scale(stored, width, height), o).(*image.RGBA)
		before := upright(stored, o).(*image.RGBA)
		if o >= 5 {
			width, height = height, width
		}
		before = scale(before, width, height)
		if after.Rect != before.Rect {
			t.Fatalf("方向 %d：大小 %v 和 %v", o, after.Rect, before.Rect)
		}
		for i := range after.Pix {
			if abs(int(after.Pix[i])-int(before.Pix[i])) > 1 {
				t.Fatalf("方向 %d：第 %d 个字节 %d 和 %d", o, i, after.Pix[i], before.Pix[i])
			}
		}
	}
}

// 拍摄时间照照片写的给出来；照片里的位置不读，存下的图里什么信息都不带。
func TestNormalizeReadsWhenThePhotoWasTaken(t *testing.T) {
	photo := func(tags ...exifTag) []byte {
		gps := []exifTag{textTag(latitudeRefID, "N"), {latitudeID, rationalKind, 3, bytes.Repeat([]byte{0x41}, 24)}}
		return exifBytes([]exifTag{shortTag(orientationID, 1)}, tags, gps)
	}
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, storedFor(1, 16), nil); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		exif []byte
		want string
	}{
		"没写时差":  {photo(textTag(takenID, "2026:12:20 18:33:05")), "2026-12-20T18:33:05"},
		"写明了时差": {photo(textTag(takenID, "2026:12:20 18:33:05"), textTag(takenOffsetID, "+09:00")), "2026-12-20T18:33:05+09:00"},
		"时差写坏了": {photo(textTag(takenID, "2026:12:20 18:33:05"), textTag(takenOffsetID, "东京")), "2026-12-20T18:33:05"},
		"没填的":   {photo(textTag(takenID, "0000:00:00 00:00:00")), ""},
		"写坏了的":  {photo(textTag(takenID, "昨天")), ""},
		"没有":    {photo(), ""},
	} {
		picture, err := Normalize(jpegWith(t, plain.Bytes(), tc.exif))
		if err != nil || picture.TakenAt != tc.want {
			t.Errorf("%s：%q（应为 %q）%v", name, picture.TakenAt, tc.want, err)
		}
		if bytes.Contains(picture.JPEG, []byte("Exif")) || bytes.Contains(picture.JPEG, bytes.Repeat([]byte{0x41}, 8)) {
			t.Errorf("%s：存下的图里还带着照片的信息", name)
		}
	}
	var asked []string
	for _, tag := range []string{"GPSLatitude", "GPSLongitude", "Make", "Model", "UserComment"} {
		for _, namespace := range []string{mainImage, mainImage + "/ExifIFDP", mainImage + "/GPSInfoIFD"} {
			if wantedTag(imagemeta.TagInfo{Source: imagemeta.EXIF, Tag: tag, Namespace: namespace}) {
				asked = append(asked, namespace+"/"+tag)
			}
		}
	}
	if len(asked) > 0 {
		t.Errorf("只该读方向和拍摄时间，还读了：%v", asked)
	}
}

// 恶意的、写坏了的信息：图照样收、照原样（不转），不多占内存，很快就完。
func TestNormalizeSurvivesHostileMetadata(t *testing.T) {
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, storedFor(1, 16), nil); err != nil {
		t.Fatal(err)
	}
	var plainPNG bytes.Buffer
	if err := png.Encode(&plainPNG, storedFor(1, 16)); err != nil {
		t.Fatal(err)
	}
	turned := shortTag(orientationID, 6)
	huge := func(id uint16, count uint32) exifTag { // 说自己有 count 个值，其实没有
		return exifTag{id, rationalKind, count, binary.LittleEndian.AppendUint32(nil, 8)}
	}
	many := make([]exifTag, 5000)
	for i := range many {
		many[i] = shortTag(uint16(0xC000+i%1000), 1)
	}
	loop := exifBytes([]exifTag{{exifPointerID, longKind, 1, binary.LittleEndian.AppendUint32(nil, 8)}}, nil, nil) // 指回自己
	claims := exifBytes([]exifTag{huge(orientationID, 0xFFFF), huge(0x010F, 0xFFFFFFFF)}, []exifTag{huge(takenID, 0xFFFF)}, nil)
	pngClaims := bytes.Clone(pngWith(plainPNG.Bytes(), exifBytes([]exifTag{turned}, nil, nil)))
	binary.BigEndian.PutUint32(pngClaims[8+25:], 0x7FFFFFF0) // 说这一段有 2 GiB
	for name, tc := range map[string]struct {
		data []byte
		// turned：信息在上限以内就读得到，照样转
		turned bool
	}{
		"标签多得离谱（方向在最前面）": {jpegWith(t, plain.Bytes(), exifBytes(append([]exifTag{turned}, many...), nil, nil)), true},
		"标签多得离谱（方向在最后面）": {jpegWith(t, plain.Bytes(), exifBytes(append(slices.Clone(many), turned), nil, nil)), false},
		"值大得离谱":   {jpegWith(t, plain.Bytes(), claims), false},
		"一层指回自己":  {jpegWith(t, plain.Bytes(), loop), false},
		"方向是没有的数": {jpegWith(t, plain.Bytes(), exifBytes([]exifTag{shortTag(orientationID, 9)}, nil, nil)), false},
		"只写了一半":   {jpegWith(t, plain.Bytes(), exifBytes([]exifTag{turned}, nil, nil)[:12]), false},
		"PNG 的一段说自己 2 GiB（后面的像素也就没有了）": {pngClaims, false},
		"全是乱的": {jpegWith(t, plain.Bytes(), bytes.Repeat([]byte("II*\x00\xFF\xFF\xFF\xFF"), 6000)), false},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		started := time.Now()
		metadata, readErr := readMetadata(tc.data, map[bool]string{true: "png", false: "jpeg"}[bytes.HasPrefix(tc.data, []byte("\x89PNG"))])
		elapsed := time.Since(started)
		runtime.ReadMemStats(&after)
		if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 16 {
			t.Errorf("%s：读信息用了 %d MiB 内存", name, used)
		}
		if elapsed > metadataTimeout+time.Second {
			t.Errorf("%s：读了 %v", name, elapsed)
		}
		if metadata.orientation.turned() != tc.turned || metadata.takenAt != "" {
			t.Errorf("%s：读出 %+v", name, metadata)
		}
		if strings.HasPrefix(name, "PNG") { // 这张连像素都没有，不会存下；只看为什么没读出来
			if readErr == nil {
				t.Errorf("%s：要说明为什么没读出来", name)
			}
			continue
		}
		picture, err := Normalize(tc.data)
		if err != nil || (picture.Height > picture.Width) != tc.turned {
			t.Errorf("%s：图应照样收：%d×%d %v", name, picture.Width, picture.Height, err)
		}
	}
}
