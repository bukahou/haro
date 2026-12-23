package attachments

import (
	"bytes"
	"strings"
	"time"

	"github.com/bep/imagemeta"
)

// 照片自带的信息（EXIF）只读两样：方向（转正用）、拍摄时间（小票用，只当参考）。⛔ 拍摄地点和别的都不读、不存、不进日志；
// 存下的图是重新编码的，里面什么都不带。
//
// 图是别人能随便造的，读它有三道上限；到了上限、写坏了、超时都当成没有这些信息，图照样收（写坏了、超时的在 Picture.MetadataErr 里说明）。
const (
	// maxTagsRead 是最多看几个标签：相机、手机拍的照片一百个上下，留几倍的余地
	maxTagsRead = 500
	// maxTagBytes 是一个标签的值最多读几个字节：要的几样最长 20 个字节，更大的直接跳过
	maxTagBytes = 64
	// metadataTimeout 是最多读多久：图已经在内存里，平常不到一毫秒；机器忙的时候也够
	metadataTimeout = 2 * time.Second
)

// photoMetadata 是照片自带的信息里要用的。
type photoMetadata struct {
	orientation orientation // 存着的像素要怎么转才是正的
	takenAt     string      // 见 Picture.TakenAt
}

// metadataFormats 是哪些格式会带这些信息（键是 image.Decode 给的格式名）。
var metadataFormats = map[string]imagemeta.ImageFormat{"jpeg": imagemeta.JPEG, "png": imagemeta.PNG, "webp": imagemeta.WebP}

// EXIF 里要读的标签。都在主图的那一份里（IFD0，拍摄时间在它下面一层；IFD1 是缩略图的）。
const (
	mainImage = "IFD0"

	orientationTag   = "Orientation"
	takenAtTag       = "DateTimeOriginal"
	takenAtOffsetTag = "OffsetTimeOriginal"
)

func wantedTag(tag imagemeta.TagInfo) bool {
	switch tag.Tag {
	case orientationTag:
		return tag.Namespace == mainImage
	case takenAtTag, takenAtOffsetTag:
		return strings.HasPrefix(tag.Namespace, mainImage+"/")
	}
	return false
}

// readMetadata 读一张图自带的方向和拍摄时间；没有、读不出来时是零值（照原样，不知道什么时候拍的）。
func readMetadata(data []byte, format string) (photoMetadata, error) {
	kind, ok := metadataFormats[format]
	if !ok {
		return photoMetadata{}, nil
	}
	var found photoMetadata
	var takenAt, offset string
	_, err := imagemeta.Decode(imagemeta.Options{R: bytes.NewReader(data), ImageFormat: kind, Sources: imagemeta.EXIF,
		ShouldHandleTag: wantedTag, LimitNumTags: maxTagsRead, LimitTagSize: maxTagBytes, Timeout: metadataTimeout,
		HandleTag: func(tag imagemeta.TagInfo) error {
			switch value := tag.Value.(type) {
			case uint16:
				if tag.Tag == orientationTag && orientation(value).known() {
					found.orientation = orientation(value)
				}
			case string:
				switch tag.Tag {
				case takenAtTag:
					takenAt = value
				case takenAtOffsetTag:
					offset = value
				}
			}
			return nil
		}})
	if err != nil { // 写坏了的：读到一半的也不用，免得把正的图转歪
		return photoMetadata{}, err
	}
	found.takenAt = photoTime(takenAt, offset)
	return found, nil
}

// photoTime 把 EXIF 的时间（「2026:12:20 18:33:05」，时差另写）换成 Picture.TakenAt 的写法；写得不对、没填的为空。
func photoTime(taken, offset string) string {
	at, err := time.Parse("2006:01:02 15:04:05", strings.TrimSpace(taken))
	if err != nil {
		return ""
	}
	local := at.Format(photoTimeLayout)
	if _, err := time.Parse("-07:00", strings.TrimSpace(offset)); err == nil {
		return local + strings.TrimSpace(offset)
	}
	return local
}

// photoTimeLayout 是 Picture.TakenAt 里不带时差的写法。
const photoTimeLayout = "2006-01-02T15:04:05"
