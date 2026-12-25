package brain

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

// 主人在 App 里发的图片。历史里只存编号和大小（图片本身是另外的文件），之后的每一轮照编号读出来、和当时那句一起再带给模型，
// 直到那一轮压进摘要；太多、太大时从最早的一轮起不再带，换成一句「当时有几张图」。
//
// 同一段历史每次带给模型的要逐字节一样，提示词缓存才接得上：不再带的记在那一轮上（ConversationTurn.PicturesWithheld），一次多去几张，
// 之后的几轮就不用再动。

// MaxPictures 是一句话最多带几张图。
const MaxPictures = 5

// Attachment 是主人发的一张图片：编号，和存下来的宽高、大小（算上下文多长、一次请求多大用；0 = 不知道，旧版记的只有编号）。
type Attachment struct {
	ID     string `json:"id"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Bytes  int    `json:"bytes,omitempty"`
}

// Picture 是主人这句带的一张图片：Attachment 加上图片本身（JPEG）。
type Picture struct {
	Attachment
	JPEG []byte
}

// PictureFiles 按编号取图片（JPEG），由存图片的那边实现；文件没了时返回 fs.ErrNotExist。
type PictureFiles interface {
	Read(id string) ([]byte, error)
}

// Pictures 是主人这句带的图片，按顺序（旧版记的只有第一张、只有编号）。
func (m ChatMessage) Pictures() []Attachment {
	if len(m.Attachments) > 0 || m.Attachment == "" {
		return m.Attachments
	}
	return []Attachment{{ID: m.Attachment}}
}

// attach 记下主人这句带了哪几张图片；第一张照旧也写在原来的字段里，旧版程序照样读得到。
func (m *ChatMessage) attach(pictures []Attachment) {
	m.Attachment, m.Attachments = "", nil
	if len(pictures) > 0 {
		m.Attachment, m.Attachments = pictures[0].ID, pictures
	}
}

// OwnerWords 是主人这句写成的一段文字：发了图、文件的前面写明几张、几份（文件的名字是别人起的，不写）。给只看文字的地方用（摘要、背景记录、起标题）。
func (m ChatMessage) OwnerWords() string { return OwnerWords(m.Text, len(m.Pictures()), len(m.Files)) }

// KeptForOwner 判断这一条里是不是有只能跟本人说的（信里写了什么）：没认出是本人的那几轮、家里那条对话的摘要、背景记录、按意思找都不给。
func (m ChatMessage) KeptForOwner() bool { return m.OwnerOnly || m.OwnerOnlyCalls }

// ByOwner 判断这一条是主人说的话（系统合成的、空的不算）。
func (m ChatMessage) ByOwner() bool {
	return m.Role == RoleUser && !m.Synthetic && m.OwnerWords() != ""
}

// OwnerWords 是主人说的 text，发了 pictures 张图、files 份文件的前面写明。
func OwnerWords(text string, pictures, files int) string {
	var sent []string
	if pictures > 0 {
		sent = append(sent, fmt.Sprintf("%d 张图", pictures))
	}
	if files > 0 {
		sent = append(sent, fmt.Sprintf("%d 份文件", files))
	}
	switch what := strings.Join(sent, "、"); {
	case what == "":
		return text
	case strings.TrimSpace(text) == "":
		return "（只发了 " + what + "，没有写字）"
	default:
		return "（发了 " + what + "）" + text
	}
}

// onlyPicturesNote 是主人这句一个字都没写时给模型的附注：不然它前面只有系统附注，看不出主人说了什么。
const onlyPicturesNote = "主人这句只发了 %d 张图，没有写字：看图回答，有工具的说明写着这种图该用它的就用；看不出他想做什么时，简短说说看到了什么，再问一句。"

// pictureBudget 是一条对话的历史一次最多带几张图、一共多大。超过 max 时从最早的一轮起整轮不再带，去到 keep 以内；
// 最近带图的那一轮总是留着（一句最多 MaxPictures 张）。
type pictureBudget struct {
	max, keep           int
	maxBytes, keepBytes int
}

// 两种对话各自的上限（不含这一句自己带的）。定值：
//   - 打字的：加上这一句的 5 张，一次请求正好 20 张以内 —— 再多，模型服务对每张图的尺寸另有更严的限制；15 张最多约 4.7 万 token，
//     没到压缩的门槛（默认 8 万）。平常一张三五百 KB，字节数只拦特别大的；
//   - 语音那条：每次请求都要把图整个传一遍，家里开口前等的就是它，所以只带一句话的量：3 MiB 在 100 Mbps 的线路上约 0.3 秒。
var (
	typedPictures = pictureBudget{max: 15, keep: 8, maxBytes: 8 << 20, keepBytes: 4 << 20}
	voicePictures = pictureBudget{max: MaxPictures, keep: 3, maxBytes: 3 << 20, keepBytes: 2 << 20}
)

const (
	// pictureBlock 是模型看图时一块的边长（像素）：一张图的 token 数 = 横着几块 × 竖着几块（官方的算法）
	pictureBlock = 28
	// unknownPictureTokens、unknownPictureBytes：不知道宽高、大小时按存得下的最大一张（1568 见方）算；字节数按平常偏大的算
	unknownPictureTokens = 56 * 56
	unknownPictureBytes  = 512 << 10
)

// tokens 估这张图大约多少 token。
func (a Attachment) tokens() int {
	if a.Width <= 0 || a.Height <= 0 {
		return unknownPictureTokens
	}
	blocks := func(side int) int { return (side + pictureBlock - 1) / pictureBlock }
	return blocks(a.Width) * blocks(a.Height)
}

// estimatedPictureTokens 估一条消息里的图片大约多少 token。
func estimatedPictureTokens(message ChatMessage) int {
	pictures := message.Pictures()
	if len(pictures) == 0 { // 摄像头的画面、小票：没记宽高
		return len(message.Images) * unknownPictureTokens
	}
	tokens := 0
	for _, picture := range pictures {
		tokens += picture.tokens()
	}
	return tokens
}

// pictureLoad 是这一轮带着的图片有几张、多大（不再带给模型的不算）。
func (t ConversationTurn) pictureLoad() (count, bytes int) {
	if t.PicturesWithheld {
		return 0, 0
	}
	for _, message := range t.Messages {
		for _, picture := range message.Pictures() {
			count, bytes = count+1, bytes+cmp.Or(picture.Bytes, unknownPictureBytes)
		}
	}
	return count, bytes
}

// limitPicturesLocked 在历史里的图超过上限时，从最早的一轮起不再带（见 pictureBudget）。每次取历史之前看一遍：结果只由历史决定，
// 记在那一轮上，下次还是一样。调用方持有 c.mu。
func (c *Conversation) limitPicturesLocked() {
	budget := voicePictures
	if c.typed() {
		budget = typedPictures
	}
	var carrying []*ConversationTurn // 带着图的几轮，早的在前
	count, bytes := 0, 0
	for _, turns := range [][]ConversationTurn{c.unsummarized, c.history} {
		for i := range turns {
			if n, size := turns[i].pictureLoad(); n > 0 {
				carrying, count, bytes = append(carrying, &turns[i]), count+n, bytes+size
			}
		}
	}
	if count <= budget.max && bytes <= budget.maxBytes {
		return
	}
	dropped := 0
	for len(carrying) > 1 && (count > budget.keep || bytes > budget.keepBytes) {
		n, size := carrying[0].pictureLoad()
		carrying[0].PicturesWithheld = true
		carrying, count, bytes, dropped = carrying[1:], count-n, bytes-size, dropped+n
	}
	if dropped > 0 {
		c.book.logger.Info("历史里的图太多：最早的几张不再带给模型（对话记录里都在）", "person", c.person, "dropped", dropped, "kept", count, "kept_bytes", bytes)
	}
}

// withholdPictures 从现在起不再把历史里（含还没压进摘要的）的图带给模型，返回涉及几轮。
func (c *Conversation) withholdPictures() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	withheld := 0
	for _, turns := range [][]ConversationTurn{c.history, c.unsummarized} {
		for i := range turns {
			if count, _ := turns[i].pictureLoad(); count > 0 {
				turns[i].PicturesWithheld = true
				withheld++
			}
		}
	}
	return withheld
}

// withoutPictures 是没带上图的这条消息：文字后面写明当时有几张。没有图的原样返回。
func withoutPictures(message ChatMessage) ChatMessage {
	pictures := message.Pictures()
	total := len(pictures)
	if total == 0 {
		return message
	}
	message.Text = strings.TrimSuffix(strings.TrimSuffix(message.Text, pictureNumbers(pictures)), "\n") // 图不带了，编号也不留
	message.attach(nil)
	message.Images = nil
	message.Text = withNote(message.Text, fmt.Sprintf("（当时发了 %d 张图，这里没有带上）", total))
	return message
}

// pictureNumberLength 是给模型看的编号取附件编号的前几位（随机的十六进制）：八位在一条对话里不会重，又比整个编号（32 位）省得多。定值
const pictureNumberLength = 8

// Number 是这张图写给模型看的编号，工具的参数里用它说是哪一张（见 ShownPicture）。
func (a Attachment) Number() string { return a.ID[:min(len(a.ID), pictureNumberLength)] }

// pictureNumbers 是接在带图的一句后面的编号，pictures 是真的带上了的几张。这一句和历史里的都从这里写：每次一模一样，提示词缓存才接得上。
func pictureNumbers(pictures []Attachment) string {
	numbers := make([]string, 0, len(pictures))
	for _, picture := range pictures {
		numbers = append(numbers, picture.Number())
	}
	return "（图的编号，按顺序：" + strings.Join(numbers, "、") + "。只在调用工具时用，不要念给主人）"
}

// ShownPicture 是这次请求里模型看得到的、编号是 number 的那张图（主人在这条对话里发的）；没有时 ok=false。工具执行时用。
func ShownPicture(ctx context.Context, number string) (picture Attachment, ok bool) {
	for _, message := range TranscriptFrom(ctx) {
		if len(message.Images) == 0 {
			continue
		}
		for _, shown := range message.Pictures() {
			if number != "" && shown.Number() == number {
				return shown, true
			}
		}
	}
	return Attachment{}, false
}

func withNote(text, note string) string {
	if strings.TrimSpace(text) == "" {
		return note
	}
	return text + "\n" + note
}

// showPictures 把历史消息里的图片读出来带上（messages 是调用方自己的一份）。文件没了的、读不出来的，写明有几张没带上。
func (b *ConversationBook) showPictures(messages []ChatMessage) {
	for i := range messages {
		pictures := messages[i].Pictures()
		if len(pictures) == 0 {
			continue
		}
		var images [][]byte
		var shown []Attachment
		for _, picture := range pictures {
			if b.pictures == nil {
				break
			}
			image, err := b.pictures.Read(picture.ID)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					b.logger.Warn("读历史里的图出错：这次不带它", "image", picture.ID, "err", err)
				}
				continue
			}
			images, shown = append(images, image), append(shown, picture)
		}
		switch missing := len(pictures) - len(images); {
		case len(images) == 0:
			messages[i] = withoutPictures(messages[i])
		case missing > 0:
			messages[i].Images = images
			messages[i].Text = withNote(messages[i].Text, fmt.Sprintf("（当时发了 %d 张图，有 %d 张已经没有了）", len(pictures), missing))
		default:
			messages[i].Images = images
		}
		if len(images) > 0 {
			messages[i].Text = withNote(messages[i].Text, pictureNumbers(shown))
		}
	}
}

// ShowPicturesFrom 让之后的每一轮把历史里的图也带给模型，图从 files 取；不调用时只写明当时有几张。组装时、开始接待之前调用一次。
func (b *ConversationBook) ShowPicturesFrom(files PictureFiles) { b.pictures = files }
