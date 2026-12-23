package attachments

import (
	"image"

	"golang.org/x/image/draw"
)

// orientation 是照片自带的方向（EXIF 的 Orientation，1–8）：存着的像素要怎么转、怎么翻才是正的。零值 = 没写，照原样。
type orientation uint16

// known 判断是不是规范里有的方向。
func (o orientation) known() bool { return o >= 1 && o <= 8 }

// turned 判断是不是要照这个方向动一下像素。
func (o orientation) turned() bool { return o > 1 && o.known() }

// source 是正过来以后 (x, y) 这一点，在存着的图（width × height）里是哪一点。
func (o orientation) source(x, y, width, height int) (int, int) {
	switch o {
	case 2: // 左右翻了
		return width - 1 - x, y
	case 3: // 倒着的
		return width - 1 - x, height - 1 - y
	case 4: // 上下翻了
		return x, height - 1 - y
	case 5: // 沿左上到右下的对角线翻了
		return y, x
	case 6: // 要顺时针转 90 度
		return y, height - 1 - x
	case 7: // 沿右上到左下的对角线翻了
		return width - 1 - y, height - 1 - x
	case 8: // 要逆时针转 90 度
		return width - 1 - y, x
	}
	return x, y
}

// upright 照方向把图正过来（img 已经缩到 MaxSide 以内）。先缩后转：缩的办法左右、上下、横竖都对称，和先转后缩得到的是同一张图，
// 但最多只多占两张缩好的图（各 10 MiB 以下）的内存，不用为几千万像素的原图再占一份。
func upright(img image.Image, o orientation) image.Image {
	if !o.turned() {
		return img
	}
	bounds := img.Bounds()
	stored, ok := img.(*image.RGBA)
	if !ok {
		stored = image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
		draw.Copy(stored, image.Point{}, img, bounds, draw.Src, nil)
	}
	width, height := stored.Rect.Dx(), stored.Rect.Dy()
	turned := image.NewRGBA(image.Rect(0, 0, width, height))
	if o >= 5 {
		turned = image.NewRGBA(image.Rect(0, 0, height, width))
	}
	const pixel = 4 // RGBA 一点四个字节
	for y := range turned.Rect.Dy() {
		row := turned.Pix[y*turned.Stride:]
		for x := range turned.Rect.Dx() {
			fromX, fromY := o.source(x, y, width, height)
			from := fromY*stored.Stride + fromX*pixel
			copy(row[x*pixel:(x+1)*pixel], stored.Pix[from:from+pixel])
		}
	}
	return turned
}
