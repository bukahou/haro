// Package attachments 是 App 里发的图片：解码（JPEG / PNG / WebP）、按照片的方向转正、长边缩到上限以内、统一存成 JPEG（模型的适配层只收 JPEG），
// 按编号存成文件、取回。谁的、哪条对话的记在对话库里（conversationstore 的 attachments 表）；这里只管图片本身。
package attachments

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png" // 注册 PNG 解码
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // 注册 WebP 解码
)

// 存下来的图片的设置。
const (
	// MaxSide 是长边最多多少像素（更大的等比缩小）：模型看图的效果到这里就够了，再大只多花 token。
	MaxSide = 1568
	// jpegQuality 是存成 JPEG 的质量。
	jpegQuality = 85
	// maxPixels 是解码前允许的最大像素数（宽 × 高）：挡住宽高写得极大、解码时吃光内存的图。
	maxPixels = 50_000_000
	// maxDecodedBytes 是解码时最多占多少内存：同样的像素数，每个像素占的字节能差十几倍（16 位的 PNG 是 8 字节，
	// 渐进式的 JPEG 还要存下全部系数）。服务端的容器只有 512 MiB。
	maxDecodedBytes = 240 << 20
	// largePixels 以上的图，用完马上把内存还给系统：平常的截图、压过的图不到这么多，不值得每次都收
	largePixels = 4_000_000
)

// decoding 让图片一张一张解码：几张大图同时解会叠加。
var decoding sync.Mutex

// ErrUnsupported 是图片解不开或格式不认识（App 的接口回 400）。
var ErrUnsupported = errors.New("图片格式不认识或解不开（只收 JPEG、PNG、WebP）")

// errTooCostly 是解码要占的内存超过 maxDecodedBytes（同时也是 ErrUnsupported）。
var errTooCostly = errors.New("解码要占的内存太多")

// Picture 是整理好的一张图：转正、缩过、存成 JPEG（不带照片自带的任何信息）。小票、账目、对话里的图都经 Normalize 走这一处。
type Picture struct {
	JPEG          []byte
	Width, Height int // 正过来以后的
	// TakenAt 是照片自带的拍摄时间：当地时间「2026-12-20T18:33:05」，照片写明了时差的后面带上（「+09:00」）；空 = 没有（截图、去掉了的）。
	// 是照片的时间，不是单据上的：只当参考
	TakenAt string
	// MetadataErr 是照片自带的信息为什么没读出来（图照原样收了，可能没转正）；nil = 读好了、或者没有。由调用方留一条日志
	MetadataErr error
}

// Normalize 把上传的图片解码、按照片自带的方向转正、缩到长边不超过 MaxSide、存成 JPEG。
func Normalize(data []byte) (Picture, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return Picture{}, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width*config.Height > maxPixels {
		return Picture{}, fmt.Errorf("%w: 尺寸 %dx%d 不行", ErrUnsupported, config.Width, config.Height)
	}
	if size := config.Width * config.Height * bytesPerPixel(data, format, config.ColorModel); size > maxDecodedBytes {
		return Picture{}, fmt.Errorf("%w: %w（要 %d MiB）", ErrUnsupported, errTooCostly, size>>20)
	}
	decoding.Lock()
	defer decoding.Unlock()
	metadata, metadataErr := readMetadata(data, format)
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return Picture{}, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	if config.Width*config.Height > largePixels {
		defer debug.FreeOSMemory() // 下一张还等着（见 decoding）：这一张占的先还掉，不叠在一起
	}
	for longest := max(decoded.Bounds().Dx(), decoded.Bounds().Dy()); longest >= 2*MaxSide; longest /= 2 {
		decoded = halved(decoded)
	}
	if config.Width*config.Height > largePixels {
		debug.FreeOSMemory() // 解出来的原图用不着了
	}
	bounds := decoded.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if longest := max(width, height); longest > MaxSide {
		width, height = max(1, width*MaxSide/longest), max(1, height*MaxSide/longest)
		scaled := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.CatmullRom.Scale(scaled, scaled.Bounds(), decoded, bounds, draw.Over, nil)
		decoded = scaled
	}
	decoded = upright(decoded, metadata.orientation)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, decoded, &jpeg.Options{Quality: jpegQuality}); err != nil {
		return Picture{}, fmt.Errorf("存成 JPEG: %w", err)
	}
	return Picture{JPEG: out.Bytes(), Width: decoded.Bounds().Dx(), Height: decoded.Bounds().Dy(), TakenAt: metadata.takenAt,
		MetadataErr: metadataErr}, nil
}

// halved 是缩小一半的图：每四个像素取平均（正好一半时 ApproxBiLinear 就是这样算的），不用另占内存。大图先这样缩到差不多再细缩：
// 直接细缩的话，临时占的是「缩好的宽 × 原图的高 × 32 字节」，4800 万像素要三百兆。
func halved(source image.Image) image.Image {
	bounds := source.Bounds()
	width, height := max(1, bounds.Dx()/2), max(1, bounds.Dy()/2)
	small := image.NewRGBA(image.Rect(0, 0, width, height))
	even := image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Min.X+min(2*width, bounds.Dx()), bounds.Min.Y+min(2*height, bounds.Dy()))
	draw.ApproxBiLinear.Scale(small, small.Bounds(), source, even, draw.Src, nil)
	return small
}

// Files 是存图片（或者文件，见 OpenDocuments）的目录（只有自己能读）。
type Files struct{ dir, suffix string }

// idPattern 是附件编号的写法（随机的十六进制）：拼文件名之前先核对，路径里不会出现别的字。
var idPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// OpenFiles 打开（没有就建）存图片的目录。
func OpenFiles(dir string) (*Files, error) { return openFiles(dir, pictureSuffix) }

// 图片直接在目录里；文件（见 OpenDocuments）在下面另一层。
const (
	pictureSuffix, documentSuffix = ".jpg", ".file"
	documentsDir                  = "files"
)

func openFiles(dir, suffix string) (*Files, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("建存图片的目录 %s: %w", dir, err)
	}
	return &Files{dir: dir, suffix: suffix}, nil
}

func (f *Files) path(id string) (string, error) {
	if !idPattern.MatchString(id) {
		return "", fmt.Errorf("附件编号 %q 的写法不对", id)
	}
	return filepath.Join(f.dir, id+f.suffix), nil
}

// temporaryPattern 是写到一半时的文件名。
const temporaryPattern = ".upload-*"

// Write 存一张图片（先写临时文件再改名：写一半不会留下坏文件）。
func (f *Files) Write(id string, data []byte) error {
	path, err := f.path(id)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(f.dir, temporaryPattern)
	if err != nil {
		return fmt.Errorf("存图片: %w", err)
	}
	defer os.Remove(temp.Name())
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return fmt.Errorf("存图片: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("存图片: %w", err)
	}
	if err := os.Chmod(temp.Name(), 0o600); err != nil {
		return fmt.Errorf("存图片: %w", err)
	}
	return os.Rename(temp.Name(), path)
}

// Open 打开一份（用完要关），给边读边写回去的用。
func (f *Files) Open(id string) (*os.File, error) {
	path, err := f.path(id)
	if err != nil {
		return nil, err
	}
	return os.Open(path)
}

// Check 看一个编号的文件在不在、打不打得开；没有了的报 fs.ErrNotExist。
func (f *Files) Check(id string) error {
	file, err := f.Open(id)
	if err != nil {
		return err
	}
	return file.Close()
}

// Read 取回一张图片。
func (f *Files) Read(id string) ([]byte, error) {
	path, err := f.path(id)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// StoredFile 是目录里的一个文件；ID 为空 = 不是存好的图片（写到一半留下的临时文件）。
type StoredFile struct {
	ID        string
	Size      int64
	WrittenAt time.Time
}

// List 列出目录里的全部文件（含写到一半留下的临时文件）。
func (f *Files) List() ([]StoredFile, error) {
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		return nil, err
	}
	files := make([]StoredFile, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) { // 列的时候刚好删掉了
			continue
		}
		if err != nil {
			return nil, err
		}
		if entry.IsDir() {
			continue
		}
		file := StoredFile{Size: info.Size(), WrittenAt: info.ModTime()}
		if id, ok := strings.CutSuffix(entry.Name(), f.suffix); ok && idPattern.MatchString(id) {
			file.ID = id
		}
		files = append(files, file)
	}
	return files, nil
}

// Remove 删一张图片、一份文件（没有也不算出错）。编号是随机的，两边不会重：存图片的目录删一个编号时，文件那边有的一起删，
// 彻底删对话、删账号、清没发出去的都不用分是哪一种。
func (f *Files) Remove(id string) error {
	path, err := f.path(id)
	if err != nil {
		return err
	}
	paths := []string{path}
	if f.suffix == pictureSuffix {
		paths = append(paths, filepath.Join(f.dir, documentsDir, id+documentSuffix))
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// bytesPerPixel 是解码时每个像素最多占几个字节（往多里算）。
func bytesPerPixel(data []byte, format string, model color.Model) int {
	const progressiveJPEG = 15 // 三个分量各一份 32 位的系数，加上解出来的像素
	if format == "jpeg" && isProgressiveJPEG(data) {
		return progressiveJPEG
	}
	switch model {
	case color.RGBA64Model, color.NRGBA64Model:
		return 8
	case color.Gray16Model:
		return 2
	case color.GrayModel:
		return 1
	case color.YCbCrModel:
		return 3
	}
	if _, paletted := model.(color.Palette); paletted {
		return 1
	}
	return 4
}

// isProgressiveJPEG 看 JPEG 的帧头是不是渐进式（SOF2）：帧头在图像数据之前，逐段跳过去找。
func isProgressiveJPEG(data []byte) bool {
	const (
		marker, startOfScan = 0xFF, 0xDA
		progressiveFrame    = 0xC2
	)
	for at := 2; at+4 <= len(data); {
		if data[at] != marker {
			return false
		}
		switch kind := data[at+1]; kind {
		case progressiveFrame:
			return true
		case startOfScan:
			return false
		case marker: // 段之间的填充
			at++
			continue
		}
		at += 2 + int(data[at+2])<<8 + int(data[at+3])
	}
	return false
}
