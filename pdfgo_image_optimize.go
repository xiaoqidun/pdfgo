// Copyright 2026-2027 肖其顿 (XIAO QI DUN)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pdfgo

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"math/bits"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/j2kgo"
	baseimage "github.com/xiaoqidun/pdfgo/internal/base/image"
)

// optimizationBufferLimit 限制图片压缩候选的缓冲大小，单位为字节
const optimizationBufferLimit = 64 << 20

// pngBufferPoolMaxWidth 限制跨调用池化保留的PNG编码缓冲对应的最大图像宽度
const pngBufferPoolMaxWidth = 8192

// pngEncoderBufferPool 跨调用复用符合尺寸上限的标准库PNG编码缓冲
var pngEncoderBufferPool sync.Pool

// pngOptGfxEncoder 跨调用并发安全复用gfxgo无损PNG编码器，消除重复分配DEFLATE工作缓冲
var pngOptGfxEncoder = gfxgo.NewPNGEncoder()

// optimizationBuffer 限制候选编码缓冲，超过上限时终止当前编码
type optimizationBuffer struct {
	buffer   *bytes.Buffer
	limit    int
	exceeded bool
}

// pngOptimizationBuffers 在图片优化中复用PNG编码缓冲并在尺寸安全时归还全局池
type pngOptimizationBuffers struct {
	buffer *png.EncoderBuffer
	width  int
}

// innerWorkersCtxKey 在Context中传递图像缩放与编解码内层并发度上限
type innerWorkersCtxKey struct{}

// jpegOriginImage 将非零起点图像平移至原点，规避标准库JPEG分块步进溢出
type jpegOriginImage struct {
	source image.Image
	origin image.Point
	bounds image.Rectangle
}

// runLengthStreamReader 按需流式解码RunLengthDecode字节流，避免为巨幅图像分配完整解压缓冲
type runLengthStreamReader struct {
	ctx        context.Context
	data       []byte
	pos        int
	literal    int
	repeat     int
	checkpoint int
	value      byte
	done       bool
	warning    func(Diagnostic)
}

// packedCMYKAImage 保留十六位四色分量及独立透明度，供带内嵌遮罩的四色降采样使用
type packedCMYKAImage struct {
	data   []byte
	rect   image.Rectangle
	stride int
}

// packedDeviceNAImage 按行保留十六位专色分量及独立透明度，供带内嵌遮罩的专色降采样使用
type packedDeviceNAImage struct {
	data             []byte
	rect             image.Rectangle
	stride, channels int
}

// packedDeviceNASample 按需读取带独立透明度的十六位专色像素
type packedDeviceNASample struct {
	source *packedDeviceNAImage
	x, y   int
}

// pngOptimizationChunk 引用已校验的原PNG块，不复制编码内容
type pngOptimizationChunk struct {
	kind string
	data []byte
}

// pngIDATReader 顺序读取分散的IDAT内容，不合并完整压缩缓冲
type pngIDATReader struct {
	chunks []pngOptimizationChunk
	index  int
	offset int
}

// jpxPlaneSampler 为JPEG2000分量平面提供按行批量读取与缓存的归一化采样器
type jpxPlaneSampler struct {
	plane   *j2kgo.Component
	bounds  image.Rectangle
	palette []uint16
	yStep   int64
	yBase   int64
	y0      int64
	firstX  int
	span    int
	bias    int64
	maximum uint64
	prec    uint8
	rawBuf8 []byte
	lut16   *[256]uint16
	rawBuf  []int64
	valBuf  []uint16
	row16   []uint16
	xMap    []int
	lastPY  int
}

// pngPaletteTable 使用栈上固定开放定址表零分配追踪最多256种不重复NRGBA颜色
type pngPaletteTable struct {
	keys   [512]uint32
	vals   [512]uint16
	colors [256]color.NRGBA
	count  int
}

// OptimizeImageResource 优化资源图片，有损模式允许无元数据不透明照片改用JPEG（调用方须更新格式声明，固定格式请用OptimizeImage），不修改输入且返回值只读
// 入参: ctx 取消上下文, data 图片数据, options 压缩配置, size 像素需求
// 返回: []byte 更小的图片数据, error 编码错误
func OptimizeImageResource(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := options.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Mode == CompressionLossy && bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return optimizePNG(ctx, data, options, size, true)
	}
	return OptimizeImage(ctx, data, options, size)
}

// OptimizeImageFromPixels 从内存像素单次编码最优PNG（不修改输入、不降采样、不附加元数据），候选超64MiB返回io.ErrShortBuffer
// 入参: ctx 取消上下文, source 已解码图像, options 压缩配置
// 返回: []byte 最优PNG数据, error 参数、编码或取消错误
func OptimizeImageFromPixels(ctx context.Context, source image.Image, options CompressionOptions) ([]byte, error) {
	return encodeImage(ctx, source, options, false)
}

// EncodePNGWithOptions 基于内存像素单次编码优化PNG（不修改输入、不降采样、不附加元数据），候选超64MiB返回io.ErrShortBuffer，失败时输出可能不完整
// 入参: ctx 取消上下文, writer 输出流, source 已解码图像, options 压缩配置
// 返回: error 参数、编码、取消或写入错误
func EncodePNGWithOptions(ctx context.Context, writer io.Writer, source image.Image, options CompressionOptions) error {
	if writer == nil {
		return fmt.Errorf("missing PNG writer")
	}
	data, err := encodeImage(ctx, source, options, false)
	if err != nil {
		return err
	}
	_, err = (pngContextWriter{ctx: ctx, writer: writer}).Write(data)
	return err
}

// EncodeImageResource 基于内存像素编码优化资源图片，有损模式不透明照片可用JPEG其余保留PNG（须按返回数据设格式，不降采样不附元数据），超64MiB返回io.ErrShortBuffer
// 入参: ctx 取消上下文, source 已解码图像, options 压缩配置
// 返回: []byte 图片编码, error 参数、编码或取消错误
func EncodeImageResource(ctx context.Context, source image.Image, options CompressionOptions) ([]byte, error) {
	return encodeImage(ctx, source, options, true)
}

// withInnerWorkers 将内层并发度上限绑定到Context，防止外层并行时过度订阅
// 入参: ctx 父级Context, workers 内层并发度上限
// 返回: context.Context 携带内层并发度的Context
func withInnerWorkers(ctx context.Context, workers int) context.Context {
	if ctx == nil || workers <= 0 {
		return ctx
	}
	return context.WithValue(ctx, innerWorkersCtxKey{}, workers)
}

// innerWorkersFromContext 从Context读取内层并发度上限，未设置时返回0
// 入参: ctx Context
// 返回: int 并发度上限或0
func innerWorkersFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	if n, ok := ctx.Value(innerWorkersCtxKey{}).(int); ok && n > 0 {
		return n
	}
	return 0
}

// palEntryNRGBA 安全将调色板颜色项转换为8位color.NRGBA
// 入参: entry 调色板颜色项
// 返回: color.NRGBA 8位非预乘颜色
func palEntryNRGBA(entry color.Color) color.NRGBA {
	if entry == nil {
		return color.NRGBA{}
	}
	if c, ok := entry.(color.NRGBA); ok {
		return c
	}
	s := imageNRGBASample(entry)
	return color.NRGBA{R: uint8(s.R >> 8), G: uint8(s.G >> 8), B: uint8(s.B >> 8), A: uint8(s.A >> 8)}
}

// encodeImage 直接基于内存像素生成最优图像编码，避免先编再解的冗余PNG回路
// 入参: ctx 取消上下文, source 已解码图像, options 压缩配置, resource 是否允许更换格式
// 返回: []byte 图片编码, error 参数、编码或取消错误
func encodeImage(ctx context.Context, source image.Image, options CompressionOptions, resource bool) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := options.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, fmt.Errorf("missing PNG image")
	}
	bounds := source.Bounds()
	if bounds.Empty() || bounds.Dx() <= 0 || bounds.Dy() <= 0 || int64(bounds.Dx()) > 1<<31-1 || int64(bounds.Dy()) > 1<<31-1 {
		return nil, fmt.Errorf("invalid PNG dimensions")
	}
	if options.Mode == CompressionUnchanged {
		var output bytes.Buffer
		limit := &optimizationBuffer{buffer: &output, limit: optimizationBufferLimit}
		if err := EncodePNG(ctx, limit, source); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return output.Bytes(), nil
	}
	if err := validateSourceImage(ctx, source); err != nil {
		return nil, err
	}
	var jpegBest []byte
	if resource && options.Mode == CompressionLossy {
		tryJPEG, allGray, grayKnown, err := lossyJPEGCandidateInfo(ctx, source, options.SourceJPEG)
		if err != nil {
			return nil, err
		}
		if tryJPEG {
			encoded, err := encodePhotoJPEGWithGray(ctx, source, options.ImageQuality(), optimizationBufferLimit, allGray, grayKnown)
			if err != nil {
				return nil, err
			}
			jpegBest = encoded
		}
	}
	data, err := encodeOptimalPNGFromPixels(ctx, source, jpegBest, options)
	if err != nil {
		return nil, err
	}
	return data, ctx.Err()
}

// packNRGBA 将8位非预乘颜色打包为小端32位键
// 入参: c 8位非预乘颜色
// 返回: uint32 打包颜色键
func packNRGBA(c color.NRGBA) uint32 {
	return uint32(c.R) | uint32(c.G)<<8 | uint32(c.B)<<16 | uint32(c.A)<<24
}

// rgbaRowAllOpaque 使用4路SWAR按位与批量检查4字节RGBA/NRGBA行切片是否全不透明
// 入参: row 4字节对齐像素行切片
// 返回: bool 是否全不透明
func rgbaRowAllOpaque(row []byte) bool {
	const alphaMask = 0xFF000000FF000000
	n := len(row)
	i := 0
	for ; i+32 <= n; i += 32 {
		v := binary.LittleEndian.Uint64(row[i:]) &
			binary.LittleEndian.Uint64(row[i+8:]) &
			binary.LittleEndian.Uint64(row[i+16:]) &
			binary.LittleEndian.Uint64(row[i+24:])
		if v&alphaMask != alphaMask {
			return false
		}
	}
	for ; i+8 <= n; i += 8 {
		if binary.LittleEndian.Uint64(row[i:])&alphaMask != alphaMask {
			return false
		}
	}
	for ; i+4 <= n; i += 4 {
		if row[i+3] != 255 {
			return false
		}
	}
	return true
}

// encodeOptimalPNGFromPixels 单遍分析内存像素特征并直通最优PNG编码，跳过中间PNG往返
// 入参: ctx 取消上下文, source 源像素图像, best 可选已有更优候选, options 压缩配置
// 返回: []byte 最优图像编码, error 编码或取消错误
func encodeOptimalPNGFromPixels(ctx context.Context, source image.Image, best []byte, options CompressionOptions) ([]byte, error) {
	bounds := source.Bounds()
	buffers := pngOptimizationBuffers{width: bounds.Dx()}
	defer buffers.release()
	img := source
	if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), 4); err != nil || !pixelsWithinBudget(int64(bounds.Dx()), int64(bounds.Dy()), optimizationBufferLimit/4) {
		var out bytes.Buffer
		maxLen := optimizationBufferLimit
		if len(best) > 0 {
			maxLen = min(len(best), optimizationBufferLimit)
		}
		limit := &optimizationBuffer{buffer: &out, limit: maxLen}
		if err := EncodePNG(ctx, limit, img); err != nil {
			if limit.exceeded && len(best) > 0 {
				return best, ctx.Err()
			}
			return nil, err
		}
		if len(best) == 0 || out.Len() < len(best) {
			best = out.Bytes()
		}
		return best, ctx.Err()
	}
	depth16 := sourceNeeds16BitPNG(ctx, img)
	if depth16 && options.Mode != CompressionLossy {
		var byteExact bool
		var err error
		img, byteExact, err = compactPNGPrecision(ctx, img)
		if err != nil {
			return nil, err
		}
		if !byteExact {
			if _, gray := img.(*pngGrayAlphaImage); gray {
				return compactPNGGray(ctx, img, 16, true, best)
			}
			if _, gray := img.(*image.Gray16); gray {
				return compactPNGImage(ctx, img, best, &buffers, true)
			}
			return encodeBestPNG16(ctx, img, best)
		}
	}
	quantize := options.Mode == CompressionLossy && options.ImageQuality() < 100
	w := bounds.Dx()
	if graySrc, isGray := img.(*image.Gray); isGray && !quantize {
		var seen [256]bool
		depth := 1
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			row := graySrc.Pix[graySrc.PixOffset(bounds.Min.X, y) : graySrc.PixOffset(bounds.Min.X, y)+w]
			for x, v := range row {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				if seen[v] {
					continue
				}
				seen[v] = true
				if depth < 8 {
					if v%17 != 0 {
						depth = 8
					} else if v%85 != 0 {
						depth = 4
					} else if v%255 != 0 && depth < 2 {
						depth = 2
					}
				}
			}
			if depth == 8 {
				break
			}
		}
		if depth < 8 {
			return compactPNGGray(ctx, graySrc, depth, false, best)
		}
		return compactPNGImage(ctx, graySrc, best, &buffers, true)
	}
	var pixels image.Image
	var writable *image.NRGBA
	reused := false
	if !quantize {
		switch src := img.(type) {
		case *image.NRGBA:
			pixels, reused = src, true
		case *image.RGBA:
			pixels, reused = src, true
		case *image.Paletted:
			if len(src.Palette) <= 256 {
				pixels, reused = normalizePalettedPNG(src), true
			}
		}
	}
	if pixels == nil {
		writable = image.NewNRGBA(bounds)
		pixels = writable
	}
	var palTab pngPaletteTable
	gray, opaque := true, true
	levels := (1 << uint(4+options.ImageQuality()*4/100)) - 1
	quant := func(v uint8) uint8 { return uint8(((int(v)*levels + 127) / 255) * 255 / levels) }
	rgbaSrc, isRGBA := img.(*image.RGBA)
	nrgbaSrc, isNRGBA := img.(*image.NRGBA)
	palSrc, isPal := pixels.(*image.Paletted)
	scanSource := img
	if writable == nil && !isRGBA && !isNRGBA && !isPal {
		scanSource = pixels
	}
	var lastColor color.NRGBA
	hasLast := false
	var palUsed [256]bool
	fastAlphaScan := false
	alphaStartY := bounds.Min.Y
scanLoop:
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch {
		case isRGBA && !quantize:
			row := rgbaSrc.Pix[rgbaSrc.PixOffset(bounds.Min.X, y):]
			for x := 0; x < w; x++ {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				off := x * 4
				a := row[off+3]
				var c color.NRGBA
				if a == 255 {
					c = color.NRGBA{R: row[off], G: row[off+1], B: row[off+2], A: 255}
				} else if a == 0 {
					opaque = false
				} else {
					opaque = false
					a32 := uint32(a)
					c = color.NRGBA{
						R: uint8(min(uint32(row[off])*65535/a32, 65535) >> 8),
						G: uint8(min(uint32(row[off+1])*65535/a32, 65535) >> 8),
						B: uint8(min(uint32(row[off+2])*65535/a32, 65535) >> 8),
						A: a,
					}
				}
				if hasLast && c == lastColor {
					continue
				}
				lastColor, hasLast = c, true
				if gray && (c.R != c.G || c.G != c.B) {
					gray = false
				}
				if palTab.count <= 256 {
					palTab.add(c)
				}
				if !gray && palTab.count > 256 {
					if opaque {
						if x+1 < w && !rgbaRowAllOpaque(row[(x+1)*4:w*4]) {
							opaque = false
						} else {
							fastAlphaScan = true
							alphaStartY = y + 1
						}
					}
					break scanLoop
				}
			}
		case isNRGBA && !quantize:
			row := nrgbaSrc.Pix[nrgbaSrc.PixOffset(bounds.Min.X, y):]
			for x := 0; x < w; x++ {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				off := x * 4
				c := color.NRGBA{R: row[off], G: row[off+1], B: row[off+2], A: row[off+3]}
				if hasLast && c == lastColor {
					continue
				}
				lastColor, hasLast = c, true
				if c.A != 255 {
					opaque = false
				}
				if gray && (c.R != c.G || c.G != c.B) {
					gray = false
				}
				if palTab.count <= 256 {
					palTab.add(c)
				}
				if !gray && palTab.count > 256 {
					if opaque {
						if x+1 < w && !rgbaRowAllOpaque(row[(x+1)*4:w*4]) {
							opaque = false
						} else {
							fastAlphaScan = true
							alphaStartY = y + 1
						}
					}
					break scanLoop
				}
			}
		case isPal && !quantize:
			row := palSrc.Pix[palSrc.PixOffset(bounds.Min.X, y) : palSrc.PixOffset(bounds.Min.X, y)+w]
			for x, idx := range row {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				if palUsed[idx] {
					continue
				}
				palUsed[idx] = true
				var c color.NRGBA
				if int(idx) < len(palSrc.Palette) {
					c = palEntryNRGBA(palSrc.Palette[idx])
				}
				if c.A != 255 {
					opaque = false
				}
				if gray && (c.R != c.G || c.G != c.B) {
					gray = false
				}
				if palTab.count <= 256 {
					palTab.add(c)
				}
			}
		default:
			var dstRow []byte
			if writable != nil {
				dstRow = writable.Pix[writable.PixOffset(bounds.Min.X, y):]
			}
			for x := 0; x < w; x++ {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				c := imageNRGBAAt(scanSource, bounds.Min.X+x, y)
				if quantize {
					c.R, c.G, c.B = quant(c.R), quant(c.G), quant(c.B)
				}
				if writable != nil {
					off := x * 4
					dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = c.R, c.G, c.B, c.A
				}
				if hasLast && c == lastColor {
					continue
				}
				lastColor, hasLast = c, true
				if gray && (c.R != c.G || c.G != c.B) {
					gray = false
				}
				if opaque && c.A != 255 {
					opaque = false
				}
				if palTab.count <= 256 {
					palTab.add(c)
				}
			}
		}
		if reused && !gray && !opaque && palTab.count > 256 {
			break
		}
	}
	if fastAlphaScan && opaque {
		var pix []byte
		var stride, baseOff int
		if isNRGBA {
			pix, stride, baseOff = nrgbaSrc.Pix, nrgbaSrc.Stride, nrgbaSrc.PixOffset(bounds.Min.X, alphaStartY)
		} else {
			pix, stride, baseOff = rgbaSrc.Pix, rgbaSrc.Stride, rgbaSrc.PixOffset(bounds.Min.X, alphaStartY)
		}
		rowBytes := w * 4
		for y := alphaStartY; y < bounds.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !rgbaRowAllOpaque(pix[baseOff : baseOff+rowBytes]) {
				opaque = false
				break
			}
			baseOff += stride
		}
	}
	var err error
	if gray && opaque {
		depth := 1
		if palTab.count > 16 {
			depth = 8
		} else {
			for i := range palTab.count {
				value := palTab.colors[i].R
				if value%17 != 0 {
					depth = 8
					break
				}
				if value%85 != 0 {
					depth = 4
				} else if value%255 != 0 {
					depth = max(depth, 2)
				}
			}
		}
		if depth < 8 {
			return compactPNGGray(ctx, pixels, depth, false, best)
		}
		g, err := buildStandardGray8(ctx, pixels)
		if err != nil {
			return nil, err
		}
		return compactPNGImage(ctx, g, best, &buffers, true)
	}
	if gray && !opaque {
		best, err = compactPNGGray(ctx, pixels, 8, true, best)
		if err != nil {
			return nil, err
		}
		if palTab.count <= 256 {
			p, err := buildStandardPaletted(ctx, pixels, palTab.buildPalette(), &palTab)
			if err != nil {
				return nil, err
			}
			best, err = compactPNGImage(ctx, p, best, &buffers, false)
			if err != nil {
				return nil, err
			}
		}
		return best, ctx.Err()
	}
	if palTab.count <= 256 {
		p, err := buildStandardPaletted(ctx, pixels, palTab.buildPalette(), &palTab)
		if err != nil {
			return nil, err
		}
		best, err = compactPNGImage(ctx, p, best, &buffers, opaque)
		if err != nil {
			return nil, err
		}
		if palTab.count <= 64 {
			return best, ctx.Err()
		}
	}
	trueColor, err := ensureStandardColorImage(ctx, pixels, opaque)
	if err != nil {
		return nil, err
	}
	return compactPNGImage(ctx, trueColor, best, &buffers, opaque)
}

// sourceNeeds16BitPNG 判断源图像是否包含超出8位精度的高位深像素
// 入参: ctx 取消上下文, img 源图像
// 返回: bool 是否可能需要16位PNG编码
func sourceNeeds16BitPNG(ctx context.Context, img image.Image) bool {
	switch img.(type) {
	case *image.RGBA, *image.NRGBA, *image.Gray, *image.Alpha, *packedGrayImage:
		return false
	case *image.Paletted:
		return !palettedByteExact(img.(*image.Paletted).Palette)
	case *image.RGBA64, *image.NRGBA64, *image.Gray16, *image.Alpha16, *image.CMYK, *image.YCbCr:
		return true
	}
	if palette, ok := img.ColorModel().(color.Palette); ok {
		for _, entry := range palette {
			if ctx.Err() != nil {
				return false
			}
			if entry == nil {
				return true
			}
			c := imageNRGBASample(entry)
			if c.R%257 != 0 || c.G%257 != 0 || c.B%257 != 0 || c.A%257 != 0 {
				return true
			}
		}
		return false
	}
	depth, _, _, err := pngSampleFormat(ctx, img)
	return err == nil && depth == 16
}

// encodeBestPNG16 以最高无损压缩等级单次编码16位彩色PNG，保留非预乘透明度
// 入参: ctx 取消上下文, img 16位图像, best 可选已有候选
// 返回: []byte 更小编码, error 编码或取消错误
func encodeBestPNG16(ctx context.Context, img image.Image, best []byte) ([]byte, error) {
	var out bytes.Buffer
	maxLen := optimizationBufferLimit
	if len(best) > 0 {
		maxLen = min(len(best), optimizationBufferLimit)
	}
	limit := &optimizationBuffer{buffer: &out, limit: maxLen}
	depth, channels, kind, err := pngSampleFormat(ctx, img)
	if err != nil {
		return nil, err
	}
	sampler, err := newPNGRowSampler(img)
	if err != nil {
		return nil, err
	}
	bounds := img.Bounds()
	encoder, err := newGFXPNGStreamEncoder(ctx, limit, bounds, depth, kind, nil, nil, true)
	if err != nil {
		if limit.exceeded {
			if len(best) == 0 {
				return nil, io.ErrShortBuffer
			}
			return best, ctx.Err()
		}
		return nil, err
	}
	defer func() { _ = encoder.Close() }()
	pixelBytes := max(1, channels*depth/8)
	row := make([]byte, encoder.RowBytes())
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := sampler.prepare(ctx, y); err != nil {
			return nil, err
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if (x-bounds.Min.X)&4095 == 4095 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			pixel := sampler.sample(x, y)
			values := [4]uint16{pixel.R, pixel.G, pixel.B, pixel.A}
			for c := 0; c < channels; c++ {
				offset := (x-bounds.Min.X)*pixelBytes + c*depth/8
				if depth == 8 {
					row[offset] = byte(values[c] >> 8)
				} else {
					binary.BigEndian.PutUint16(row[offset:], values[c])
				}
			}
		}
		if err := encoder.WritePackedRow(row); err != nil {
			if limit.exceeded {
				if len(best) == 0 {
					return nil, io.ErrShortBuffer
				}
				return best, ctx.Err()
			}
			return nil, err
		}
	}
	if err := encoder.Close(); err != nil {
		if limit.exceeded {
			if len(best) == 0 {
				return nil, io.ErrShortBuffer
			}
			return best, ctx.Err()
		}
		return nil, err
	}
	if len(best) == 0 || out.Len() < len(best) {
		best = out.Bytes()
	}
	return best, ctx.Err()
}

// encodePhotoJPEGWithGray 复用已有全灰判定结果并通过gfxgo单遍直出最优霍夫曼表JPEG
// 入参: ctx 取消上下文, img 图像, quality 有损质量, maxBytes 编码缓冲上限, knownGray 已知是否全灰, grayKnown 是否已判定全灰
// 返回: []byte JPEG编码，超限或超尺寸时为空, error 编码或取消错误
func encodePhotoJPEGWithGray(ctx context.Context, img image.Image, quality, maxBytes int, knownGray, grayKnown bool) ([]byte, error) {
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if bounds.Empty() || w <= 0 || h <= 0 || w > 65535 || h > 65535 {
		return nil, nil
	}
	if _, total, err := imageBufferSize(w, h, 1); err != nil || total > optimizationBufferLimit {
		return nil, nil
	}
	gray := knownGray
	var err error
	if !grayKnown {
		gray, err = imageAllGray(ctx, img)
		if err != nil {
			return nil, err
		}
	}
	if gray {
		img, err = imageToGray8(ctx, img)
	} else {
		img, err = jpegEncodingImage(ctx, img)
	}
	if err != nil {
		return nil, err
	}
	img = jpegZeroOrigin(img)
	var out bytes.Buffer
	limit := &optimizationBuffer{buffer: &out, limit: maxBytes}
	workers := innerWorkersFromContext(ctx)
	if workers <= 0 {
		workers = 1
		if w*h >= 256*256 {
			workers = 0
		}
	}
	if err := gfxgo.EncodeJPEGContext(ctx, limit, img, gfxgo.JPEGEncodeOptions{
		Quality:        quality,
		Workers:        workers,
		OptimizeCoding: true,
	}); err != nil {
		if limit.exceeded {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return out.Bytes(), ctx.Err()
}

// jpegZeroOrigin 将非零起点图像无拷贝平移至原点，防止JPEG编码器按块步进时坐标溢出
// 入参: img 待编码图像
// 返回: image.Image 原点归一化后的只读图像
func jpegZeroOrigin(img image.Image) image.Image {
	b := img.Bounds()
	if b.Min == (image.Point{}) {
		return img
	}
	rect := image.Rect(0, 0, b.Dx(), b.Dy())
	switch s := img.(type) {
	case *image.Gray:
		return &image.Gray{Pix: s.Pix, Stride: s.Stride, Rect: rect}
	case *image.RGBA:
		return &image.RGBA{Pix: s.Pix, Stride: s.Stride, Rect: rect}
	case *image.NRGBA:
		return &image.NRGBA{Pix: s.Pix, Stride: s.Stride, Rect: rect}
	default:
		return &jpegOriginImage{source: img, origin: b.Min, bounds: rect}
	}
}

// imageToGray8 将图像转换为8位单通道灰度图像，已有8位灰度直接复用
// 入参: ctx 取消上下文, src 源图像
// 返回: *image.Gray 8位灰度图像, error 缓冲或取消错误
func imageToGray8(ctx context.Context, src image.Image) (*image.Gray, error) {
	if gray, ok := src.(*image.Gray); ok {
		return gray, ctx.Err()
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if _, _, err := imageBufferSize(w, h, 1); err != nil {
		return nil, err
	}
	dst := image.NewGray(image.Rect(0, 0, w, h))
	switch s := src.(type) {
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				dstRow[x] = srcRow[x*4]
			}
		}
	case *image.RGBA:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				off := x * 4
				a := srcRow[off+3]
				if a == 255 {
					dstRow[x] = srcRow[off]
				} else if a == 0 {
					dstRow[x] = 0
				} else {
					dstRow[x] = uint8(min(uint32(srcRow[off])*65535/uint32(a), 65535) >> 8)
				}
			}
		}
	case *image.YCbCr:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			py := b.Min.Y + y
			yRow := s.Y[s.YOffset(b.Min.X, py):]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			switch s.SubsampleRatio {
			case image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio440:
				cOff := s.COffset(b.Min.X, py)
				cbRow := s.Cb[cOff:]
				crRow := s.Cr[cOff:]
				for x := 0; x < w; x++ {
					r, _, _ := ycbcrToRGB8(yRow[x], cbRow[x], crRow[x])
					dstRow[x] = r
				}
			case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
				cBase := s.COffset(b.Min.X, py)
				minX2 := b.Min.X >> 1
				cb := s.Cb
				cr := s.Cr
				for x := 0; x < w; x++ {
					ci := cBase + ((b.Min.X + x) >> 1) - minX2
					r, _, _ := ycbcrToRGB8(yRow[x], cb[ci], cr[ci])
					dstRow[x] = r
				}
			default:
				for x := 0; x < w; x++ {
					ci := s.COffset(b.Min.X+x, py)
					r, _, _ := ycbcrToRGB8(yRow[x], s.Cb[ci], s.Cr[ci])
					dstRow[x] = r
				}
			}
		}
	default:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				dstRow[x] = imageNRGBAAt(src, b.Min.X+x, b.Min.Y+y).R
			}
		}
	}
	return dst, ctx.Err()
}

// photographicImage 保守识别连续色调图片，支持彩色与灰度照片并检查取消
// 入参: ctx 取消上下文, img 图片
// 返回: bool 是否适合JPEG, error 取消错误
func photographicImage(ctx context.Context, img image.Image) (bool, error) {
	photo, _, _, err := photographicImageInfo(ctx, img)
	return photo, err
}

// photographicImageInfo 保守识别连续色调图片并同步返回单次全灰判定结果，消除后续重复扫描
// 入参: ctx 取消上下文, img 图片
// 返回: bool 是否适合JPEG, bool 是否全灰, bool 全灰结果是否已确定, error 取消错误
func photographicImageInfo(ctx context.Context, img image.Image) (bool, bool, bool, error) {
	photo, _, allGray, grayKnown, err := photographicImageProbe(ctx, img)
	return photo, allGray, grayKnown, err
}

// lossyJPEGCandidateInfo 判断有损模式下不透明图像是否应生成JPEG候选并与PNG实际大小择小
// 仅SourceJPEG为真时跳过强边缘阈值，非JPEG源保留强边缘保护避免锐利图表与文字产生振铃伪影
// 入参: ctx 取消上下文, img 源图像, sourceJPEG 源图是否来自JPEG
// 返回: bool 是否尝试JPEG候选, bool 是否全灰, bool 全灰是否已确定, error 取消错误
func lossyJPEGCandidateInfo(ctx context.Context, img image.Image, sourceJPEG bool) (bool, bool, bool, error) {
	if sourceJPEG {
		opaque, err := imageOpaqueContext(ctx, img)
		if err != nil || !opaque {
			return false, false, false, err
		}
		return true, false, false, nil
	}
	photo, _, allGray, grayKnown, err := photographicImageProbe(ctx, img)
	if err != nil {
		return false, false, false, err
	}
	return photo, allGray, grayKnown, nil
}

// photographicImageProbe 抽样扫描不透明图像的色彩丰富度与边缘密度，同时输出全灰判定
// 入参: ctx 取消上下文, img 图片
// 返回: photo 是否经典连续色调照片, richColor 是否富色不透明图, allGray 是否全灰, grayKnown 全灰是否确定, err 取消错误
func photographicImageProbe(ctx context.Context, img image.Image) (photo, richColor, allGray, grayKnown bool, err error) {
	if _, ok := img.(interface{ Opaque() bool }); !ok {
		return false, false, false, false, ctx.Err()
	}
	opaque, err := imageOpaqueContext(ctx, img)
	if err != nil || !opaque {
		return false, false, false, false, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if b.Empty() || w <= 0 || h <= 0 {
		return false, false, false, false, ctx.Err()
	}
	stepX, stepY := max(1, w/128), max(1, h/128)
	var palTab pngPaletteTable
	gray := true
	count, edges := 0, 0
	var lastColor color.NRGBA
	hasLast := false
	switch s := img.(type) {
	case *image.NRGBA:
		for dy := 0; ; {
			if err := ctx.Err(); err != nil {
				return false, false, false, false, err
			}
			row := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+dy):]
			for dx := 0; ; {
				off := dx * 4
				c := color.NRGBA{R: row[off], G: row[off+1], B: row[off+2], A: 255}
				if !hasLast || c != lastColor {
					lastColor, hasLast = c, true
					if gray && (c.R != c.G || c.G != c.B) {
						gray = false
					}
					if palTab.count <= 256 {
						palTab.add(c)
					}
				}
				if dx < w-1 {
					dr := int(c.R) - int(row[off+4])
					if dr < 0 {
						dr = -dr
					}
					dg := int(c.G) - int(row[off+5])
					if dg < 0 {
						dg = -dg
					}
					db := int(c.B) - int(row[off+6])
					if db < 0 {
						db = -db
					}
					if dr+dg+db > 120 {
						edges++
					}
					count++
				}
				if dx >= w-stepX {
					break
				}
				dx += stepX
			}
			if dy >= h-stepY {
				break
			}
			dy += stepY
		}
	case *image.RGBA:
		for dy := 0; ; {
			if err := ctx.Err(); err != nil {
				return false, false, false, false, err
			}
			row := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+dy):]
			for dx := 0; ; {
				off := dx * 4
				c := color.NRGBA{R: row[off], G: row[off+1], B: row[off+2], A: 255}
				if !hasLast || c != lastColor {
					lastColor, hasLast = c, true
					if gray && (c.R != c.G || c.G != c.B) {
						gray = false
					}
					if palTab.count <= 256 {
						palTab.add(c)
					}
				}
				if dx < w-1 {
					dr := int(c.R) - int(row[off+4])
					if dr < 0 {
						dr = -dr
					}
					dg := int(c.G) - int(row[off+5])
					if dg < 0 {
						dg = -dg
					}
					db := int(c.B) - int(row[off+6])
					if db < 0 {
						db = -db
					}
					if dr+dg+db > 120 {
						edges++
					}
					count++
				}
				if dx >= w-stepX {
					break
				}
				dx += stepX
			}
			if dy >= h-stepY {
				break
			}
			dy += stepY
		}
	case *image.YCbCr:
		ratio := s.SubsampleRatio
		minX2 := b.Min.X >> 1
		for dy := 0; ; {
			if err := ctx.Err(); err != nil {
				return false, false, false, false, err
			}
			y := b.Min.Y + dy
			yRow := s.Y[s.YOffset(b.Min.X, y):]
			cBase := s.COffset(b.Min.X, y)
			for dx := 0; ; {
				x := b.Min.X + dx
				var ci int
				switch ratio {
				case image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio440:
					ci = cBase + dx
				case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
					ci = cBase + (x >> 1) - minX2
				default:
					ci = s.COffset(x, y)
				}
				r, g, bl := ycbcrToRGB8(yRow[dx], s.Cb[ci], s.Cr[ci])
				c := color.NRGBA{R: r, G: g, B: bl, A: 255}
				if !hasLast || c != lastColor {
					lastColor, hasLast = c, true
					if gray && (r != g || g != bl) {
						gray = false
					}
					if palTab.count <= 256 {
						palTab.add(c)
					}
				}
				if dx < w-1 {
					var ci2 int
					switch ratio {
					case image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio440:
						ci2 = cBase + dx + 1
					case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
						ci2 = cBase + ((x + 1) >> 1) - minX2
					default:
						ci2 = s.COffset(x+1, y)
					}
					r2, g2, bl2 := ycbcrToRGB8(yRow[dx+1], s.Cb[ci2], s.Cr[ci2])
					dr := int(r) - int(r2)
					if dr < 0 {
						dr = -dr
					}
					dg := int(g) - int(g2)
					if dg < 0 {
						dg = -dg
					}
					db := int(bl) - int(bl2)
					if db < 0 {
						db = -db
					}
					if dr+dg+db > 120 {
						edges++
					}
					count++
				}
				if dx >= w-stepX {
					break
				}
				dx += stepX
			}
			if dy >= h-stepY {
				break
			}
			dy += stepY
		}
	default:
		for dy := 0; ; {
			if err := ctx.Err(); err != nil {
				return false, false, false, false, err
			}
			y := b.Min.Y + dy
			for dx := 0; ; {
				x := b.Min.X + dx
				c := imageNRGBAAt(img, x, y)
				if !hasLast || c != lastColor {
					lastColor, hasLast = c, true
					if gray && (c.R != c.G || c.G != c.B) {
						gray = false
					}
					if palTab.count <= 256 {
						palTab.add(c)
					}
				}
				if dx < w-1 {
					d := imageNRGBAAt(img, x+1, y)
					dr := int(c.R) - int(d.R)
					if dr < 0 {
						dr = -dr
					}
					dg := int(c.G) - int(d.G)
					if dg < 0 {
						dg = -dg
					}
					db := int(c.B) - int(d.B)
					if db < 0 {
						db = -db
					}
					if dr+dg+db > 120 {
						edges++
					}
					count++
				}
				if dx >= w-stepX {
					break
				}
				dx += stepX
			}
			if dy >= h-stepY {
				break
			}
			dy += stepY
		}
	}
	edgeOK := edges*20 < count
	if palTab.count > 256 {
		return edgeOK, true, false, !gray, ctx.Err()
	}
	if gray && palTab.count > 32 {
		ag, err := imageAllGray(ctx, img)
		return edgeOK && ag, ag, ag, err == nil, err
	}
	return false, false, false, !gray, ctx.Err()
}

// compactPNG 共用一次解码和降采样，优先比较JPEG、索引色和灰度候选
// 入参: ctx 取消上下文, data 待重编码的PNG, best 已有候选, options 压缩配置, size 像素需求, resource 是否允许更换格式
// 返回: []byte 更小的图片编码, error 编码错误
func compactPNG(ctx context.Context, data, best []byte, options CompressionOptions, size image.Point, resource bool) ([]byte, error) {
	return compactPNGSource(ctx, data, best, options, size, resource, nil)
}

// compactPNGSource 比较颜色表示候选，复用指定只读像素或自行解码
// 入参: ctx 取消上下文, data PNG数据, best 已有候选, options 压缩配置, size 像素需求, resource 是否允许更换格式, source 与编码一致的像素或空值
// 返回: []byte 更小的图片编码, error 编码错误
func compactPNGSource(ctx context.Context, data, best []byte, options CompressionOptions, size image.Point, resource bool, source image.Image) ([]byte, error) {
	return compactPNGSourceMode(ctx, data, best, options, size, resource, source, true, true)
}

// compactPNGSourceMode 按允许的颜色类型比较压缩候选，有损模式支持16位降8位量化与调色板优化
// 入参: ctx 取消上下文, data PNG数据, best 已有候选, options 压缩配置, size 像素需求, resource 是否允许更换格式, source 已解码像素或空值, allowGray 允许输出灰度, allowColor 允许输出彩色或调色板
// 返回: []byte 更小的图片编码, error 编码错误
func compactPNGSourceMode(ctx context.Context, data, best []byte, options CompressionOptions, size image.Point, resource bool, source image.Image, allowGray, allowColor bool) ([]byte, error) {
	config, err := png.DecodeConfig(&contextInput{ctx: ctx, reader: bytes.NewReader(data)})
	if err != nil {
		return nil, err
	}
	buffers := pngOptimizationBuffers{width: config.Width}
	defer buffers.release()
	depth16 := data[24] == 16
	pixelSize := int64(4)
	if depth16 {
		pixelSize = 8
	}
	if int64(config.Width)*int64(config.Height) > optimizationBufferLimit/pixelSize {
		return best, ctx.Err()
	}
	img := source
	if img == nil {
		img, err = png.Decode(&contextInput{ctx: ctx, reader: bytes.NewReader(data)})
		if err != nil {
			return nil, err
		}
	}
	photo := false
	allGray := false
	grayKnown := false
	if resource && options.Mode == CompressionLossy {
		photo, allGray, grayKnown, err = lossyJPEGCandidateInfo(ctx, img, options.SourceJPEG)
		if err != nil {
			return nil, err
		}
	}
	if options.Mode == CompressionLossy {
		resized, resizeErr := ResizeImage(ctx, img, size)
		if resizeErr != nil {
			return nil, resizeErr
		}
		if resized != img {
			grayKnown = false
		}
		img = resized
		buffers.width = img.Bounds().Dx()
	}
	if photo {
		best, err = compactJPEGWithGray(ctx, img, best, options.ImageQuality(), allGray, grayKnown)
		if err != nil {
			return nil, err
		}
	}
	if depth16 && options.Mode != CompressionLossy {
		var byteExact bool
		img, byteExact, err = compactPNGPrecision(ctx, img)
		if err != nil {
			return nil, err
		}
		if !byteExact {
			if _, gray := img.(*pngGrayAlphaImage); gray {
				return compactPNGGray(ctx, img, 16, true, best)
			}
			if _, gray := img.(*image.Gray16); gray || img.Bounds().Dx() != config.Width || img.Bounds().Dy() != config.Height {
				return compactPNGImage(ctx, img, best, &buffers, false)
			}
			return best, ctx.Err()
		}
	}
	b := img.Bounds()
	quantize := options.Mode == CompressionLossy && options.ImageQuality() < 100
	if graySrc, isGray := img.(*image.Gray); isGray && !quantize && allowGray {
		var seen [256]bool
		depth := 1
		w := b.Dx()
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			row := graySrc.Pix[graySrc.PixOffset(b.Min.X, y) : graySrc.PixOffset(b.Min.X, y)+w]
			for x, v := range row {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				if seen[v] {
					continue
				}
				seen[v] = true
				if depth < 8 {
					if v%17 != 0 {
						depth = 8
					} else if v%85 != 0 {
						depth = 4
					} else if v%255 != 0 && depth < 2 {
						depth = 2
					}
				}
			}
			if depth == 8 {
				break
			}
		}
		if depth < 8 {
			best, err = compactPNGGray(ctx, graySrc, depth, false, best)
			if err != nil {
				return nil, err
			}
		}
		return compactPNGImage(ctx, graySrc, best, &buffers, true)
	}
	var pixels image.Image
	var writable *image.NRGBA
	reused := true
	if !quantize {
		switch s := img.(type) {
		case *image.Gray:
			pixels = s
		case *image.Paletted:
			pixels = normalizePalettedPNG(s)
		}
	}
	if pixels == nil {
		if source != nil && quantize {
			writable, reused = image.NewNRGBA(b), false
		} else {
			writable, reused, err = compactPNGStorage(ctx, img)
			if err != nil {
				return nil, err
			}
		}
		pixels = writable
	}
	scanSource := img
	if writable == nil {
		scanSource = pixels
	}
	var palTab pngPaletteTable
	gray, opaque := true, true
	levels := (1 << uint(4+options.ImageQuality()*4/100)) - 1
	quant := func(v uint8) uint8 { return uint8(((int(v)*levels + 127) / 255) * 255 / levels) }
	fastAlphaScan := false
	alphaStartY := b.Min.Y
	var lastColor color.NRGBA
	hasLast := false
	for y := b.Min.Y; y < b.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for x := b.Min.X; x < b.Max.X; x++ {
			if (x-b.Min.X)&4095 == 4095 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			c := imageNRGBAAt(scanSource, x, y)
			if quantize {
				c.R, c.G, c.B = quant(c.R), quant(c.G), quant(c.B)
			}
			if !reused || quantize {
				writable.SetNRGBA(x, y, c)
			}
			if hasLast && c == lastColor {
				continue
			}
			lastColor, hasLast = c, true
			gray = gray && c.R == c.G && c.G == c.B
			opaque = opaque && c.A == 255
			if palTab.count <= 256 {
				palTab.add(c)
			}
		}
		if reused && options.Mode != CompressionLossy && !gray && palTab.count > 256 {
			if !opaque {
				break
			}
			if writable != nil {
				fastAlphaScan = true
				alphaStartY = y + 1
				break
			}
		}
	}
	if fastAlphaScan && opaque {
		rowBytes := b.Dx() * 4
		for y := alphaStartY; y < b.Max.Y && opaque; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			row := writable.Pix[writable.PixOffset(b.Min.X, y):][:rowBytes]
			if !rgbaRowAllOpaque(row) {
				opaque = false
			}
		}
	}
	if allowColor && palTab.count <= 256 {
		p, err := buildStandardPaletted(ctx, pixels, palTab.buildPalette(), &palTab)
		if err != nil {
			return nil, err
		}
		best, err = compactPNGImage(ctx, p, best, &buffers, opaque)
		if err != nil {
			return nil, err
		}
	}
	if allowGray && gray && !opaque {
		best, err = compactPNGGray(ctx, pixels, 8, true, best)
		if err != nil {
			return nil, err
		}
	}
	if allowGray && gray && opaque {
		depth := 1
		for i := range palTab.count {
			value := palTab.colors[i].R
			if value%17 != 0 {
				depth = 8
				break
			}
			if value%85 != 0 {
				depth = 4
			} else if value%255 != 0 {
				depth = max(depth, 2)
			}
		}
		if depth < 8 {
			best, err = compactPNGGray(ctx, pixels, depth, false, best)
			if err != nil {
				return nil, err
			}
		}
		g, err := buildStandardGray8(ctx, pixels)
		if err != nil {
			return nil, err
		}
		best, err = compactPNGImage(ctx, g, best, &buffers, true)
		if err != nil {
			return nil, err
		}
	}
	if allowColor && !(allowGray && gray && opaque) {
		trueColor, err := ensureStandardColorImage(ctx, pixels, opaque)
		if err != nil {
			return nil, err
		}
		if !allowGray && gray {
			best, err = compactPNGImageRGB(ctx, trueColor, best, opaque)
		} else {
			best, err = compactPNGImage(ctx, trueColor, best, &buffers, opaque)
		}
		if err != nil {
			return nil, err
		}
	}
	return best, ctx.Err()
}

// normalizePalettedPNG 返回调色板已归一化为8位color.NRGBA的标准*image.Paletted视图，不复制像素缓冲
// 入参: src 源索引图像
// 返回: *image.Paletted 归一化视图
func normalizePalettedPNG(src *image.Paletted) *image.Paletted {
	needsCopy := false
	for _, entry := range src.Palette {
		if _, ok := entry.(color.NRGBA); !ok {
			needsCopy = true
			break
		}
	}
	if !needsCopy {
		return src
	}
	view := *src
	view.Palette = make(color.Palette, len(src.Palette))
	for i, entry := range src.Palette {
		c := imageNRGBASample(entry)
		view.Palette[i] = color.NRGBA{R: uint8(c.R >> 8), G: uint8(c.G >> 8), B: uint8(c.B >> 8), A: uint8(c.A >> 8)}
	}
	return &view
}

// buildStandardPaletted 构造标准*image.Paletted以命中image/png零分配快路径，原始调色板满足条件时零像素拷贝复用
// 入参: ctx 取消上下文, src 源图像, palette 颜色表, indices 栈上颜色索引表
// 返回: *image.Paletted 标准索引图像, error 取消错误
func buildStandardPaletted(ctx context.Context, src image.Image, palette color.Palette, indices *pngPaletteTable) (*image.Paletted, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if pal, ok := src.(*image.Paletted); ok && len(pal.Palette) == len(palette) && len(pal.Palette) <= 256 {
		allInBounds := true
		if len(pal.Palette) < 256 {
			for y := 0; y < h && allInBounds; y++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				row := pal.Pix[pal.PixOffset(b.Min.X, b.Min.Y+y) : pal.PixOffset(b.Min.X, b.Min.Y+y)+w]
				for _, idx := range row {
					if int(idx) >= len(pal.Palette) {
						allInBounds = false
						break
					}
				}
			}
		}
		if allInBounds {
			return normalizePalettedPNG(pal), ctx.Err()
		}
	}
	dst := image.NewPaletted(b, palette)
	var lastColor color.NRGBA
	var lastIdx uint8
	hasLast := false
	switch s := src.(type) {
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				off := x * 4
				c := color.NRGBA{R: srcRow[off], G: srcRow[off+1], B: srcRow[off+2], A: srcRow[off+3]}
				if hasLast && c == lastColor {
					dstRow[x] = lastIdx
					continue
				}
				idx, _ := indices.lookup(c)
				lastColor, lastIdx, hasLast = c, idx, true
				dstRow[x] = idx
			}
		}
	case *image.RGBA:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				off := x * 4
				a := srcRow[off+3]
				var c color.NRGBA
				if a == 255 {
					c = color.NRGBA{R: srcRow[off], G: srcRow[off+1], B: srcRow[off+2], A: 255}
				} else if a != 0 {
					a32 := uint32(a)
					c = color.NRGBA{
						R: uint8(min(uint32(srcRow[off])*65535/a32, 65535) >> 8),
						G: uint8(min(uint32(srcRow[off+1])*65535/a32, 65535) >> 8),
						B: uint8(min(uint32(srcRow[off+2])*65535/a32, 65535) >> 8),
						A: a,
					}
				}
				if hasLast && c == lastColor {
					dstRow[x] = lastIdx
					continue
				}
				idx, _ := indices.lookup(c)
				lastColor, lastIdx, hasLast = c, idx, true
				dstRow[x] = idx
			}
		}
	case *image.Paletted:
		if len(s.Palette) <= 256 {
			var remap [256]uint8
			zeroIdx, _ := indices.lookup(color.NRGBA{})
			for i := range remap {
				remap[i] = zeroIdx
			}
			for i, entry := range s.Palette {
				remap[i], _ = indices.lookup(palEntryNRGBA(entry))
			}
			for y := 0; y < h; y++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y) : s.PixOffset(b.Min.X, b.Min.Y+y)+w]
				dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
				for x, oldIdx := range srcRow {
					dstRow[x] = remap[oldIdx]
				}
			}
			return dst, ctx.Err()
		}
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				c := imageNRGBAAt(src, b.Min.X+x, b.Min.Y+y)
				if hasLast && c == lastColor {
					dstRow[x] = lastIdx
					continue
				}
				idx, _ := indices.lookup(c)
				lastColor, lastIdx, hasLast = c, idx, true
				dstRow[x] = idx
			}
		}
	case *image.Gray:
		var remap [256]uint8
		for i := range 256 {
			v := uint8(i)
			if idx, ok := indices.lookup(color.NRGBA{R: v, G: v, B: v, A: 255}); ok {
				remap[i] = idx
			}
		}
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y) : s.PixOffset(b.Min.X, b.Min.Y+y)+w]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x, v := range srcRow {
				dstRow[x] = remap[v]
			}
		}
	default:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				c := imageNRGBAAt(src, b.Min.X+x, b.Min.Y+y)
				if hasLast && c == lastColor {
					dstRow[x] = lastIdx
					continue
				}
				idx, _ := indices.lookup(c)
				lastColor, lastIdx, hasLast = c, idx, true
				dstRow[x] = idx
			}
		}
	}
	return dst, ctx.Err()
}

// buildStandardGray8 构造标准*image.Gray以命中image/png零分配快路径，原始已是*image.Gray直接透传
// 入参: ctx 取消上下文, src 已确认全灰不透明图像
// 返回: *image.Gray 标准8位灰度图像, error 取消错误
func buildStandardGray8(ctx context.Context, src image.Image) (*image.Gray, error) {
	if g, ok := src.(*image.Gray); ok {
		return g, ctx.Err()
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewGray(b)
	switch s := src.(type) {
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				dstRow[x] = srcRow[x*4]
			}
		}
	case *image.RGBA:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				dstRow[x] = srcRow[x*4]
			}
		}
	case *image.Paletted:
		if len(s.Palette) <= 256 {
			var palY [256]uint8
			for i, entry := range s.Palette {
				palY[i] = palEntryNRGBA(entry).R
			}
			for y := 0; y < h; y++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				srcRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y) : s.PixOffset(b.Min.X, b.Min.Y+y)+w]
				dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
				for x, idx := range srcRow {
					dstRow[x] = palY[idx]
				}
			}
			return dst, ctx.Err()
		}
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				dstRow[x] = imageNRGBAAt(src, b.Min.X+x, b.Min.Y+y).R
			}
		}
	default:
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
			for x := 0; x < w; x++ {
				dstRow[x] = imageNRGBAAt(src, b.Min.X+x, b.Min.Y+y).R
			}
		}
	}
	return dst, ctx.Err()
}

// ensureStandardColorImage 返回标准*image.NRGBA或*image.RGBA以启用零分配真彩PNG快路径
// 入参: ctx 取消上下文, src 源图像, opaque 是否全不透明
// 返回: image.Image 标准真彩图像, error 取消错误
func ensureStandardColorImage(ctx context.Context, src image.Image, opaque bool) (image.Image, error) {
	switch s := src.(type) {
	case *image.NRGBA:
		return s, nil
	case *image.RGBA:
		if opaque {
			return &image.NRGBA{Pix: s.Pix, Stride: s.Stride, Rect: s.Rect}, nil
		}
		return s, nil
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewNRGBA(b)
	if pal, ok := src.(*image.Paletted); ok && len(pal.Palette) <= 256 {
		var lut [256]color.NRGBA
		for i, entry := range pal.Palette {
			lut[i] = palEntryNRGBA(entry)
		}
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			srcRow := pal.Pix[pal.PixOffset(b.Min.X, b.Min.Y+y) : pal.PixOffset(b.Min.X, b.Min.Y+y)+w]
			dstRow := dst.Pix[y*dst.Stride:]
			for x, idx := range srcRow {
				c := lut[idx]
				off := x * 4
				dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = c.R, c.G, c.B, c.A
			}
		}
		return dst, ctx.Err()
	}
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dstRow := dst.Pix[y*dst.Stride:]
		for x := 0; x < w; x++ {
			c := imageNRGBAAt(src, b.Min.X+x, b.Min.Y+y)
			off := x * 4
			dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = c.R, c.G, c.B, c.A
		}
	}
	return dst, ctx.Err()
}

// compactPNGStorage 复用非预乘像素或分配独立缓冲，复用的外部输入仅可读取不可原地量化
// 入参: ctx 取消上下文, img 图像
// 返回: *image.NRGBA 可写像素, bool 是否复用原像素, error 取消错误
func compactPNGStorage(ctx context.Context, img image.Image) (*image.NRGBA, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	switch source := img.(type) {
	case *image.NRGBA:
		return source, true, nil
	case *image.RGBA:
		opaque, err := imageOpaqueContext(ctx, source)
		if err != nil {
			return nil, false, err
		}
		if opaque {
			return &image.NRGBA{Pix: source.Pix, Stride: source.Stride, Rect: source.Rect}, true, nil
		}
	}
	return image.NewNRGBA(img.Bounds()), false, nil
}

// compactPNGPrecision 检查16位分量能否精确降位，或以灰度减少通道
// 入参: ctx 取消上下文, img 图像
// 返回: image.Image 等价图像, bool 是否能精确表示为8位, error 取消错误
func compactPNGPrecision(ctx context.Context, img image.Image) (image.Image, bool, error) {
	bounds := img.Bounds()
	byteExact, gray, opaque := true, true, true
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if (x-bounds.Min.X)&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			c := imageNRGBA64At(img, x, y)
			byteExact = byteExact && c.R%257 == 0 && c.G%257 == 0 && c.B%257 == 0 && c.A%257 == 0
			gray = gray && c.R == c.G && c.G == c.B
			opaque = opaque && c.A == 65535
			if !byteExact && !gray {
				return img, false, ctx.Err()
			}
		}
	}
	if byteExact {
		return img, true, ctx.Err()
	}
	if !opaque {
		return &pngGrayAlphaImage{img}, false, ctx.Err()
	}
	if _, ok := img.(*image.Gray16); ok {
		return img, false, ctx.Err()
	}
	if _, total, err := imageBufferSize(bounds.Dx(), bounds.Dy(), 2); err != nil || total > optimizationBufferLimit {
		return img, false, ctx.Err()
	}
	result := image.NewGray16(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if (x-bounds.Min.X)&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			result.SetGray16(x, y, color.Gray16{Y: imageNRGBA64At(img, x, y).R})
		}
	}
	return result, false, ctx.Err()
}

// compactPNGImageRGB 在禁止降格灰度时使用gfxgo流式编码器强制输出真彩RGB或RGBA PNG
// 入参: ctx 取消上下文, img 标准真彩图像, best 已有候选, knownOpaque 是否已知全不透明
// 返回: []byte 更小的编码, error 编码或取消错误
func compactPNGImageRGB(ctx context.Context, img image.Image, best []byte, knownOpaque bool) ([]byte, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	var out bytes.Buffer
	maxLen := optimizationBufferLimit
	if len(best) > 0 {
		maxLen = min(len(best), optimizationBufferLimit)
	}
	limit := &optimizationBuffer{buffer: &out, limit: maxLen}
	enc, err := gfxgo.NewPNGStreamEncoder(limit, gfxgo.PNGStreamOptions{
		Width:            w,
		Height:           h,
		Opaque:           knownOpaque,
		Gray:             false,
		CompressionLevel: 9,
		Encoder:          pngOptGfxEncoder,
	})
	if err != nil {
		if limit.exceeded {
			if len(best) == 0 {
				return nil, io.ErrShortBuffer
			}
			return best, ctx.Err()
		}
		return nil, err
	}
	var writeErr error
	switch src := img.(type) {
	case *image.NRGBA:
		writeErr = enc.WriteRGBARows(ctx, src.Pix[src.PixOffset(b.Min.X, b.Min.Y):], src.Stride, h, false)
	case *image.RGBA:
		writeErr = enc.WriteRGBARows(ctx, src.Pix[src.PixOffset(b.Min.X, b.Min.Y):], src.Stride, h, true)
	default:
		rowBuf := make([]byte, w*4)
		for y := 0; y < h && writeErr == nil; y++ {
			for x := 0; x < w; x++ {
				c := imageNRGBAAt(img, b.Min.X+x, b.Min.Y+y)
				off := x * 4
				rowBuf[off], rowBuf[off+1], rowBuf[off+2], rowBuf[off+3] = c.R, c.G, c.B, c.A
			}
			writeErr = enc.WriteRGBARows(ctx, rowBuf, w*4, 1, false)
		}
	}
	closeErr := enc.Close()
	if writeErr != nil {
		err = writeErr
	} else {
		err = closeErr
	}
	if err != nil {
		if limit.exceeded {
			if len(best) == 0 {
				return nil, io.ErrShortBuffer
			}
			return best, ctx.Err()
		}
		return nil, err
	}
	if len(best) == 0 || out.Len() < len(best) {
		best = out.Bytes()
	}
	return best, ctx.Err()
}

// compactPNGImage 限制PNG候选体积，全面优先走gfxgo高速编码，极小调色板与16位图保留标准库紧凑位深编码
// 入参: ctx 取消上下文, img 标准图像, best 已有候选, buffers 池化编码缓冲, knownOpaque 是否已知全不透明
// 返回: []byte 更小的编码, error 编码或取消错误
func compactPNGImage(ctx context.Context, img image.Image, best []byte, buffers *pngOptimizationBuffers, knownOpaque bool) ([]byte, error) {
	var out bytes.Buffer
	maxLen := optimizationBufferLimit
	if len(best) > 0 {
		maxLen = min(len(best), optimizationBufferLimit)
	}
	limit := &optimizationBuffer{buffer: &out, limit: maxLen}
	var err error
	useFastPNG := false
	switch src := img.(type) {
	case *image.NRGBA, *image.RGBA, *image.Gray:
		useFastPNG = true
	case *image.Paletted:
		useFastPNG = len(src.Palette) > 16 && len(src.Palette) <= 256
	}
	if useFastPNG {
		b := img.Bounds()
		workers := innerWorkersFromContext(ctx)
		if workers <= 0 && int64(b.Dx())*int64(b.Dy()) < 65536 {
			workers = 1
		}
		err = gfxgo.EncodePNGContext(ctx, limit, img, gfxgo.PNGEncodeOptions{
			CompressionLevel: 9,
			Workers:          workers,
			KnownOpaque:      knownOpaque,
			Encoder:          pngOptGfxEncoder,
		})
	} else {
		encoder := png.Encoder{CompressionLevel: png.BestCompression, BufferPool: buffers}
		err = encoder.Encode(&pdfOutput{ctx: ctx, writer: limit}, img)
	}
	if err != nil {
		if limit.exceeded {
			if len(best) == 0 {
				return nil, io.ErrShortBuffer
			}
			return best, ctx.Err()
		}
		return nil, err
	}
	if len(best) == 0 || out.Len() < len(best) {
		best = out.Bytes()
	}
	return best, ctx.Err()
}

// compactJPEGWithGray 复用全灰判定编码最优JPEG候选，仅采用更小结果
// 入参: ctx 取消上下文, img 图像, best 已有候选, quality 有损质量, knownGray 是否全灰, grayKnown 是否已判定
// 返回: []byte 更小的编码, error 编码或取消错误
func compactJPEGWithGray(ctx context.Context, img image.Image, best []byte, quality int, knownGray, grayKnown bool) ([]byte, error) {
	encoded, err := encodePhotoJPEGWithGray(ctx, img, quality, optimizationBufferLimit, knownGray, grayKnown)
	if err != nil {
		return nil, err
	}
	if len(encoded) != 0 && len(encoded) < len(best) {
		best = encoded
	}
	return best, ctx.Err()
}

// scaledImageSize 按ResizeImage的等比两轴需求计算目标缩小尺寸，无需缩小时返回原尺寸
// 入参: width 原宽, height 原高, size 两轴像素需求
// 返回: image.Point 目标尺寸
func scaledImageSize(width, height int, size image.Point) image.Point {
	if size.X <= 0 || size.Y <= 0 || width <= 0 || height <= 0 {
		return image.Point{X: width, Y: height}
	}
	scale := math.Max(float64(size.X)/float64(width), float64(size.Y)/float64(height))
	if scale >= 1 {
		return image.Point{X: width, Y: height}
	}
	return image.Point{X: max(1, int(math.Ceil(float64(width)*scale))), Y: max(1, int(math.Ceil(float64(height)*scale)))}
}

// boundedSampleSize 将单层样本两轴收敛至不超过目标合成尺寸且不放大
// 入参: width 源宽, height 源高, target 目标尺寸
// 返回: image.Point 有效样本尺寸
func boundedSampleSize(width, height int, target image.Point) image.Point {
	if target.X <= 0 || target.Y <= 0 || width <= 0 || height <= 0 {
		return image.Point{X: width, Y: height}
	}
	return image.Point{X: min(width, target.X), Y: min(height, target.Y)}
}

// downsampleBounds 预计算盒式降采样的源像素列区间起止表
// 入参: srcW 源宽度, dstW 目标宽度
// 返回: []int 长度为dstW+1的区间边界表
func downsampleBounds(srcW, dstW int) []int {
	starts := make([]int, dstW+1)
	for dx := 0; dx <= dstW; dx++ {
		starts[dx] = int(int64(dx) * int64(srcW) / int64(dstW))
	}
	return starts
}

// countBitsRange 统计MSB优先位图中半开区间内置位像素数量
// 入参: line 行字节数据, start 起始像素列, end 结束像素列
// 返回: uint64 置位像素数
func countBitsRange(line []byte, start, end int) uint64 {
	b0, o0 := start>>3, uint(start&7)
	b1, o1 := (end-1)>>3, uint((end-1)&7)
	if b0 == b1 {
		mask := byte(0xff>>o0) & byte(0xff<<(7-o1))
		return uint64(bits.OnesCount8(line[b0] & mask))
	}
	sum := uint64(bits.OnesCount8(line[b0] & byte(0xff>>o0)))
	for b := b0 + 1; b < b1; b++ {
		sum += uint64(bits.OnesCount8(line[b]))
	}
	sum += uint64(bits.OnesCount8(line[b1] & byte(0xff<<(7-o1))))
	return sum
}

// readSampleRow 完整读取单行原始样本，并在末行容忍可控校验和或尾部多余输入错误
// 入参: reader 数据源, line 行缓冲, lastRow 是否最后一行
// 返回: error 读取或延迟校验错误
func readSampleRow(reader io.Reader, line []byte, lastRow bool) error {
	filled := 0
	for filled < len(line) {
		n, err := reader.Read(line[filled:])
		filled += n
		if err != nil {
			if filled == len(line) && (err == io.EOF || lastRow && (errors.Is(err, zlib.ErrChecksum) || err == io.ErrUnexpectedEOF || err.Error() == "brotli: excessive input")) {
				if err == io.EOF {
					return nil
				}
				return err
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("image sample size mismatch")
			}
			return err
		}
	}
	return nil
}

// checkStreamTrailingSamples 检查原始图像流读满声明行后的尾部多余字节
// 入参: ctx 取消上下文, reader 剩余数据源, warning 可恢复诊断, width 图像宽, height 图像高, limited 可选流字节限流器
// 返回: int64 多余字节总数, error 多余非零数据、超限、读取或取消错误
func checkStreamTrailingSamples(ctx context.Context, reader io.Reader, warning func(Diagnostic), width, height int, limited *io.LimitedReader) (int64, error) {
	var buf [4096]byte
	var excess int64
	nonZero := false
	for {
		if err := ctx.Err(); err != nil {
			return excess, err
		}
		n, err := reader.Read(buf[:])
		if n > 0 {
			excess += int64(n)
			if limited != nil && limited.N == 0 {
				return excess, ErrStreamLimitExceeded
			}
			if !nonZero {
				for _, b := range buf[:n] {
					if b != 0 {
						nonZero = true
						break
					}
				}
			}
			if nonZero && warning == nil {
				return excess, fmt.Errorf("image sample size mismatch")
			}
		}
		if err != nil {
			if err == io.EOF {
				if limited != nil && limited.N == 0 {
					return excess, ErrStreamLimitExceeded
				}
				break
			}
			if nonZero && warning != nil {
				warning(Diagnostic{Message: fmt.Sprintf("image has %d excess sample bytes; decoded using declared dimensions %dx%d", excess, width, height)})
			}
			return excess, err
		}
	}
	if nonZero && warning != nil {
		warning(Diagnostic{Message: fmt.Sprintf("image has %d excess sample bytes; decoded using declared dimensions %dx%d", excess, width, height)})
	}
	return excess, ctx.Err()
}

// downsampleYCbCr 直接在YCbCr采样平面执行盒式区域平均，并在需要时转换为RGB
// 入参: ctx 取消上下文, src YCbCr图像, target 目标尺寸, convertRGB 是否执行YCbCr到RGB转换, maxBytes 流解压字节上限
// 返回: *image.NRGBA 降采样后的三通道图像, error 内存、超限或取消错误
func downsampleYCbCr(ctx context.Context, src *image.YCbCr, target image.Point, convertRGB bool, maxBytes int64) (*image.NRGBA, error) {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	target = boundedSampleSize(srcW, srcH, target)
	dstW, dstH := target.X, target.Y
	if _, _, err := imageCompositeBufferSize(dstW, dstH, 4, maxBytes); err != nil {
		return nil, err
	}
	out := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	xStarts := downsampleBounds(srcW, dstW)
	shiftX, shiftY := uint(0), uint(0)
	switch src.SubsampleRatio {
	case image.YCbCrSubsampleRatio422:
		shiftX = 1
	case image.YCbCrSubsampleRatio420:
		shiftX, shiftY = 1, 1
	case image.YCbCrSubsampleRatio440:
		shiftY = 1
	case image.YCbCrSubsampleRatio411:
		shiftX = 2
	case image.YCbCrSubsampleRatio410:
		shiftX, shiftY = 2, 1
	}
	cx0s := make([]int, dstW)
	cx1s := make([]int, dstW)
	cBaseX := b.Min.X >> shiftX
	cBaseY := b.Min.Y >> shiftY
	for dx := 0; dx < dstW; dx++ {
		cx0s[dx] = ((b.Min.X + xStarts[dx]) >> shiftX) - cBaseX
		cx1s[dx] = ((b.Min.X + xStarts[dx+1] - 1) >> shiftX) - cBaseX
	}
	accY := make([]uint64, dstW)
	accCb := make([]uint64, dstW)
	accCr := make([]uint64, dstW)
	yOrigin := src.YOffset(b.Min.X, b.Min.Y)
	cOrigin := src.COffset(b.Min.X, b.Min.Y)
	for dy := 0; dy < dstH; dy++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		y0 := int(int64(dy) * int64(srcH) / int64(dstH))
		y1 := int(int64(dy+1) * int64(srcH) / int64(dstH))
		cy0 := ((b.Min.Y + y0) >> shiftY) - cBaseY
		cy1 := ((b.Min.Y + y1 - 1) >> shiftY) - cBaseY
		clear(accY)
		clear(accCb)
		clear(accCr)
		for sy := y0; sy < y1; sy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			yRow := src.Y[yOrigin+sy*src.YStride:]
			for dx := 0; dx < dstW; dx++ {
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var s uint64
				for _, v := range yRow[x0:x1] {
					s += uint64(v)
				}
				accY[dx] += s
			}
		}
		for cy := cy0; cy <= cy1; cy++ {
			rowOff := cOrigin + cy*src.CStride
			cbRow := src.Cb[rowOff:]
			crRow := src.Cr[rowOff:]
			for dx := 0; dx < dstW; dx++ {
				c0, c1 := cx0s[dx], cx1s[dx]+1
				var sb, sr uint64
				for i := c0; i < c1; i++ {
					sb += uint64(cbRow[i])
					sr += uint64(crRow[i])
				}
				accCb[dx] += sb
				accCr[dx] += sr
			}
		}
		yRows := uint64(y1 - y0)
		cRows := uint64(cy1 - cy0 + 1)
		outRow := out.Pix[dy*out.Stride:]
		for dx := 0; dx < dstW; dx++ {
			yCount := uint64(xStarts[dx+1]-xStarts[dx]) * yRows
			avgY := uint8((accY[dx] + yCount/2) / yCount)
			cCount := uint64(cx1s[dx]-cx0s[dx]+1) * cRows
			avgCb := uint8((accCb[dx] + cCount/2) / cCount)
			avgCr := uint8((accCr[dx] + cCount/2) / cCount)
			var r, g, bl uint8
			if convertRGB {
				r, g, bl = color.YCbCrToRGB(avgY, avgCb, avgCr)
			} else {
				r, g, bl = avgY, avgCb, avgCr
			}
			di := dx * 4
			outRow[di] = r
			outRow[di+1] = g
			outRow[di+2] = bl
			outRow[di+3] = 255
		}
	}
	return out, ctx.Err()
}

// downsampleDecodedImage 对已解码图像按目标尺寸执行盒式区域平均降采样，保留原始通道布局
// 入参: ctx 取消上下文, src 源图像, target 目标尺寸, maxBytes 流解压字节上限
// 返回: image.Image 降采样后的图像, error 缓冲、超限或取消错误
func downsampleDecodedImage(ctx context.Context, src image.Image, target image.Point, maxBytes int64) (image.Image, error) {
	return downsampleDecodedImageMode(ctx, src, target, false, maxBytes)
}

// downsampleDecodedImageMode 按预乘模式对已解码图像执行盒式区域平均降采样，保留原始通道布局
// 入参: ctx 取消上下文, src 源图像, target 目标尺寸, premultiplied 内嵌透明样本是否已预乘, maxBytes 流解压字节上限
// 返回: image.Image 降采样后的图像, error 缓冲、超限或取消错误
func downsampleDecodedImageMode(ctx context.Context, src image.Image, target image.Point, premultiplied bool, maxBytes int64) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if target.X <= 0 || target.Y <= 0 {
		return src, nil
	}
	target = boundedSampleSize(srcW, srcH, target)
	dstW, dstH := target.X, target.Y
	if dstW >= srcW && dstH >= srcH {
		return src, nil
	}
	rect := image.Rect(0, 0, dstW, dstH)
	switch s := src.(type) {
	case *image.YCbCr:
		return downsampleYCbCr(ctx, s, target, true, maxBytes)
	case *image.Gray:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 1, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewGray(rect)
		acc := make([]uint64, dstW)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			clear(acc)
			for sy := y0; sy < y1; sy++ {
				row := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+sy):]
				for dx := 0; dx < dstW; dx++ {
					var sum uint64
					for _, v := range row[xStarts[dx]:xStarts[dx+1]] {
						sum += uint64(v)
					}
					acc[dx] += sum
				}
			}
			rows := uint64(y1 - y0)
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rows
				outRow[dx] = uint8((acc[dx] + count/2) / count)
			}
		}
		return out, nil
	case *image.Gray16:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 2, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewGray16(rect)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sum uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					off := s.PixOffset(b.Min.X+x0, b.Min.Y+sy)
					for sx := 0; sx < x1-x0; sx++ {
						if sx&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						sum += uint64(binary.BigEndian.Uint16(s.Pix[off+sx*2:]))
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				binary.BigEndian.PutUint16(outRow[dx*2:], uint16((sum+count/2)/count))
			}
		}
		return out, nil
	case *packedGrayImage:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 1, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewGray(rect)
		maximum := uint64(1)<<s.depth - 1
		acc := make([]uint64, dstW)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			clear(acc)
			for sy := y0; sy < y1; sy++ {
				line := s.data[sy*s.stride:]
				if s.depth == 1 {
					for dx := 0; dx < dstW; dx++ {
						acc[dx] += countBitsRange(line, xStarts[dx], xStarts[dx+1])
					}
				} else {
					for dx := 0; dx < dstW; dx++ {
						var sum uint64
						for sx := xStarts[dx]; sx < xStarts[dx+1]; sx++ {
							sum += uint64(packedSample(line, int64(sx), s.depth))
						}
						acc[dx] += sum
					}
				}
			}
			rows := uint64(y1 - y0)
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				denom := uint64(xStarts[dx+1]-xStarts[dx]) * rows * maximum
				outRow[dx] = uint8((acc[dx]*255 + denom/2) / denom)
			}
		}
		return out, nil
	case *mappedGrayImage:
		if s.byteExact {
			if _, _, err := imageCompositeBufferSize(dstW, dstH, 1, maxBytes); err != nil {
				return nil, err
			}
			xStarts := downsampleBounds(srcW, dstW)
			out := image.NewGray(rect)
			for dy := 0; dy < dstH; dy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
				outRow := out.Pix[dy*out.Stride:]
				for dx := 0; dx < dstW; dx++ {
					if dx&255 == 255 {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
					}
					x0, x1 := xStarts[dx], xStarts[dx+1]
					var sum uint64
					for sy := y0; sy < y1; sy++ {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						line := s.source.data[sy*s.source.stride:]
						for sx := x0; sx < x1; sx++ {
							if (sx-x0)&255 == 255 {
								if err := ctx.Err(); err != nil {
									return nil, err
								}
							}
							sum += uint64(s.lookup[packedSample(line, int64(sx), s.source.depth)] >> 8)
						}
					}
					count := uint64(x1-x0) * uint64(y1-y0)
					outRow[dx] = uint8((sum + count/2) / count)
				}
			}
			return out, nil
		}
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 2, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewGray16(rect)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sum uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					line := s.source.data[sy*s.source.stride:]
					for sx := x0; sx < x1; sx++ {
						if (sx-x0)&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						sum += uint64(s.lookup[packedSample(line, int64(sx), s.source.depth)])
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				binary.BigEndian.PutUint16(outRow[dx*2:], uint16((sum+count/2)/count))
			}
		}
		return out, nil
	case *image.NRGBA:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 4, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewNRGBA(rect)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sumR, sumG, sumB, sumA uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					off := s.PixOffset(b.Min.X+x0, b.Min.Y+sy)
					for sx := 0; sx < x1-x0; sx++ {
						if sx&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						pos := off + sx*4
						a := uint64(s.Pix[pos+3])
						if premultiplied {
							sumR += uint64(s.Pix[pos])
							sumG += uint64(s.Pix[pos+1])
							sumB += uint64(s.Pix[pos+2])
						} else {
							sumR += uint64(s.Pix[pos]) * a
							sumG += uint64(s.Pix[pos+1]) * a
							sumB += uint64(s.Pix[pos+2]) * a
						}
						sumA += a
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				if premultiplied {
					outRow[dx*4] = uint8((sumR + count/2) / count)
					outRow[dx*4+1] = uint8((sumG + count/2) / count)
					outRow[dx*4+2] = uint8((sumB + count/2) / count)
					outRow[dx*4+3] = uint8((sumA + count/2) / count)
					continue
				}
				if sumA == 0 {
					continue
				}
				outRow[dx*4] = uint8((sumR + sumA/2) / sumA)
				outRow[dx*4+1] = uint8((sumG + sumA/2) / sumA)
				outRow[dx*4+2] = uint8((sumB + sumA/2) / sumA)
				outRow[dx*4+3] = uint8((sumA + count/2) / count)
			}
		}
		return out, nil
	case *packedRGB8Image:
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, 3, maxBytes)
		if err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := &packedRGB8Image{data: make([]byte, outBytes), rect: rect, stride: outStride}
		acc := make([][3]uint64, dstW)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			clear(acc)
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				sRow := s.data[sy*s.stride:]
				for dx := 0; dx < dstW; dx++ {
					x0, x1 := xStarts[dx], xStarts[dx+1]
					var sR, sG, sB uint64
					for sx := x0; sx < x1; sx++ {
						pos := sx * 3
						sR += uint64(sRow[pos])
						sG += uint64(sRow[pos+1])
						sB += uint64(sRow[pos+2])
					}
					acc[dx][0] += sR
					acc[dx][1] += sG
					acc[dx][2] += sB
				}
			}
			rows := uint64(y1 - y0)
			outRow := out.data[dy*out.stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rows
				di := dx * 3
				outRow[di] = uint8((acc[dx][0] + count/2) / count)
				outRow[di+1] = uint8((acc[dx][1] + count/2) / count)
				outRow[di+2] = uint8((acc[dx][2] + count/2) / count)
			}
		}
		return out, nil
	case *image.RGBA:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 4, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewNRGBA(rect)
		acc := make([][4]uint64, dstW)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			clear(acc)
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				sRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+sy):]
				for dx := 0; dx < dstW; dx++ {
					x0, x1 := xStarts[dx], xStarts[dx+1]
					var sR, sG, sB, sA uint64
					for sx := x0; sx < x1; sx++ {
						pos := sx * 4
						sR += uint64(sRow[pos])
						sG += uint64(sRow[pos+1])
						sB += uint64(sRow[pos+2])
						sA += uint64(sRow[pos+3])
					}
					acc[dx][0] += sR
					acc[dx][1] += sG
					acc[dx][2] += sB
					acc[dx][3] += sA
				}
			}
			rows := uint64(y1 - y0)
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				sumA := acc[dx][3]
				if sumA == 0 {
					continue
				}
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rows
				di := dx * 4
				if sumA == count*255 {
					outRow[di] = uint8((acc[dx][0] + count/2) / count)
					outRow[di+1] = uint8((acc[dx][1] + count/2) / count)
					outRow[di+2] = uint8((acc[dx][2] + count/2) / count)
					outRow[di+3] = 255
					continue
				}
				outRow[di] = uint8(min(255, (acc[dx][0]*255+sumA/2)/sumA))
				outRow[di+1] = uint8(min(255, (acc[dx][1]*255+sumA/2)/sumA))
				outRow[di+2] = uint8(min(255, (acc[dx][2]*255+sumA/2)/sumA))
				outRow[di+3] = uint8((sumA + count/2) / count)
			}
		}
		return out, nil
	case *packedCMYKImage:
		outDepth := 16
		pixelBytes := 8
		if s.depth == 8 {
			outDepth = 8
			pixelBytes = 4
		}
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, pixelBytes, maxBytes)
		if err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := &packedCMYKImage{data: make([]byte, outBytes), rect: rect, stride: outStride, depth: outDepth}
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.data[dy*out.stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sum [4]uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if s.depth == 8 {
						row := s.data[sy*s.stride:]
						if s.inverted {
							for sx := x0; sx < x1; sx++ {
								if (sx-x0)&255 == 255 {
									if err := ctx.Err(); err != nil {
										return nil, err
									}
								}
								pos := sx * 4
								sum[0] += uint64(^row[pos])
								sum[1] += uint64(^row[pos+1])
								sum[2] += uint64(^row[pos+2])
								sum[3] += uint64(^row[pos+3])
							}
						} else {
							for sx := x0; sx < x1; sx++ {
								if (sx-x0)&255 == 255 {
									if err := ctx.Err(); err != nil {
										return nil, err
									}
								}
								pos := sx * 4
								sum[0] += uint64(row[pos])
								sum[1] += uint64(row[pos+1])
								sum[2] += uint64(row[pos+2])
								sum[3] += uint64(row[pos+3])
							}
						}
					} else {
						for sx := x0; sx < x1; sx++ {
							if (sx-x0)&255 == 255 {
								if err := ctx.Err(); err != nil {
									return nil, err
								}
							}
							sample := s.sample(b.Min.X+sx, b.Min.Y+sy)
							for c := 0; c < 4; c++ {
								sum[c] += uint64(sample[c])
							}
						}
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				if outDepth == 8 {
					for c := 0; c < 4; c++ {
						outRow[dx*4+c] = uint8((sum[c] + count/2) / count)
					}
				} else {
					for c := 0; c < 4; c++ {
						binary.BigEndian.PutUint16(outRow[dx*8+c*2:], uint16((sum[c]+count/2)/count))
					}
				}
			}
		}
		return out, nil
	case *packedDeviceNImage:
		if s.channels <= 0 || s.channels > int(^uint(0)>>1)/2 {
			return nil, fmt.Errorf("image sample size exceeds platform buffer range")
		}
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, s.channels*2, maxBytes)
		if err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := &packedDeviceNImage{data: make([]byte, outBytes), rect: rect, stride: outStride, depth: 16, channels: s.channels}
		sum := make([]uint64, s.channels)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.data[dy*out.stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				clear(sum)
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					for sx := x0; sx < x1; sx++ {
						if (sx-x0)&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						sample := packedDeviceNSample{source: s, x: b.Min.X + sx, y: b.Min.Y + sy}
						for c := 0; c < s.channels; c++ {
							sum[c] += uint64(sample.component(c))
						}
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				for c := 0; c < s.channels; c++ {
					binary.BigEndian.PutUint16(outRow[(dx*s.channels+c)*2:], uint16((sum[c]+count/2)/count))
				}
			}
		}
		return out, nil
	case *image.CMYK:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 4, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewCMYK(rect)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sum [4]uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					off := s.PixOffset(b.Min.X+x0, b.Min.Y+sy)
					for sx := 0; sx < x1-x0; sx++ {
						if sx&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						pos := off + sx*4
						sum[0] += uint64(s.Pix[pos])
						sum[1] += uint64(s.Pix[pos+1])
						sum[2] += uint64(s.Pix[pos+2])
						sum[3] += uint64(s.Pix[pos+3])
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				outRow[dx*4] = uint8((sum[0] + count/2) / count)
				outRow[dx*4+1] = uint8((sum[1] + count/2) / count)
				outRow[dx*4+2] = uint8((sum[2] + count/2) / count)
				outRow[dx*4+3] = uint8((sum[3] + count/2) / count)
			}
		}
		return out, nil
	case *packedCMYKAImage:
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, 10, maxBytes)
		if err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := &packedCMYKAImage{data: make([]byte, outBytes), rect: rect, stride: outStride}
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.data[dy*out.stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sum [4]uint64
				var sumA uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					for sx := x0; sx < x1; sx++ {
						if (sx-x0)&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						sample := s.sample(b.Min.X+sx, b.Min.Y+sy)
						a := uint64(sample.alpha)
						if premultiplied {
							for c := 0; c < 4; c++ {
								sum[c] += uint64(sample.values[c])
							}
						} else {
							for c := 0; c < 4; c++ {
								sum[c] += uint64(sample.values[c]) * a
							}
						}
						sumA += a
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				off := dx * 10
				if premultiplied {
					for c := 0; c < 4; c++ {
						binary.BigEndian.PutUint16(outRow[off+c*2:], uint16((sum[c]+count/2)/count))
					}
					binary.BigEndian.PutUint16(outRow[off+8:], uint16((sumA+count/2)/count))
					continue
				}
				if sumA == 0 {
					continue
				}
				for c := 0; c < 4; c++ {
					binary.BigEndian.PutUint16(outRow[off+c*2:], uint16(min(65535, (sum[c]+sumA/2)/sumA)))
				}
				binary.BigEndian.PutUint16(outRow[off+8:], uint16((sumA+count/2)/count))
			}
		}
		return out, nil
	case *packedDeviceNAImage:
		if s.channels <= 0 || s.channels > int(^uint(0)>>1)/2-1 {
			return nil, fmt.Errorf("image sample size exceeds platform buffer range")
		}
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, (s.channels+1)*2, maxBytes)
		if err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := &packedDeviceNAImage{data: make([]byte, outBytes), rect: rect, stride: outStride, channels: s.channels}
		sum := make([]uint64, s.channels)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.data[dy*out.stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				clear(sum)
				var sumA uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					for sx := x0; sx < x1; sx++ {
						if (sx-x0)&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						sample := packedDeviceNASample{source: s, x: b.Min.X + sx, y: b.Min.Y + sy}
						a := uint64(sample.component(s.channels))
						if premultiplied {
							for c := 0; c < s.channels; c++ {
								sum[c] += uint64(sample.component(c))
							}
						} else {
							for c := 0; c < s.channels; c++ {
								sum[c] += uint64(sample.component(c)) * a
							}
						}
						sumA += a
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				off := dx * (s.channels + 1) * 2
				if premultiplied {
					for c := 0; c < s.channels; c++ {
						binary.BigEndian.PutUint16(outRow[off+c*2:], uint16((sum[c]+count/2)/count))
					}
					binary.BigEndian.PutUint16(outRow[off+s.channels*2:], uint16((sumA+count/2)/count))
					continue
				}
				if sumA == 0 {
					continue
				}
				for c := 0; c < s.channels; c++ {
					binary.BigEndian.PutUint16(outRow[off+c*2:], uint16(min(65535, (sum[c]+sumA/2)/sumA)))
				}
				binary.BigEndian.PutUint16(outRow[off+s.channels*2:], uint16((sumA+count/2)/count))
			}
		}
		return out, nil
	case *jpxSampleImage:
		return downsampleJPXImage(ctx, s, target, premultiplied, maxBytes)
	default:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 8, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewNRGBA64(rect)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sumR, sumG, sumB, sumA uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					for sx := x0; sx < x1; sx++ {
						if (sx-x0)&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						p := imageNRGBA64At(src, b.Min.X+sx, b.Min.Y+sy)
						a := uint64(p.A)
						if premultiplied {
							sumR += uint64(p.R)
							sumG += uint64(p.G)
							sumB += uint64(p.B)
						} else {
							sumR += uint64(p.R) * a
							sumG += uint64(p.G) * a
							sumB += uint64(p.B) * a
						}
						sumA += a
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				if premultiplied {
					out.SetNRGBA64(dx, dy, color.NRGBA64{
						R: uint16((sumR + count/2) / count),
						G: uint16((sumG + count/2) / count),
						B: uint16((sumB + count/2) / count),
						A: uint16((sumA + count/2) / count),
					})
					continue
				}
				if sumA == 0 {
					continue
				}
				out.SetNRGBA64(dx, dy, color.NRGBA64{
					R: uint16(min(65535, (sumR+sumA/2)/sumA)),
					G: uint16(min(65535, (sumG+sumA/2)/sumA)),
					B: uint16(min(65535, (sumB+sumA/2)/sumA)),
					A: uint16((sumA + count/2) / count),
				})
			}
		}
		return out, nil
	}
}

// newJPXPlaneSampler 为指定通道构造可按行批量读取并复用行缓冲的平面采样器
// 入参: s JPEG2000样本图, chIndex 输出通道索引, b 源图像边界
// 返回: *jpxPlaneSampler 平面采样器
func newJPXPlaneSampler(s *jpxSampleImage, chIndex int, b image.Rectangle) *jpxPlaneSampler {
	cl := &s.chCache[chIndex]
	pm := &s.planeMeta[cl.comp]
	plane := s.planes[cl.comp]
	spec, pb := pm.spec, pm.bounds
	srcW := b.Dx()
	xStep, yStep := pm.xStep, pm.yStep
	xBase, yBase := pm.xBase, pm.yBase
	var bias int64
	if spec.Signed {
		bias = int64(1) << (spec.Precision - 1)
	}
	mapX := func(x int) int {
		sx := x
		if xStep != 1 {
			sx = int((int64(x)+s.x0)/xStep - xBase)
		}
		return min(pb.Dx()-1, max(0, sx))
	}
	firstX := mapX(b.Min.X)
	lastX := mapX(b.Min.X + srcW - 1)
	span := max(1, lastX-firstX+1)
	ps := &jpxPlaneSampler{
		plane:   plane,
		bounds:  pb,
		palette: cl.palette,
		yStep:   yStep,
		yBase:   yBase,
		y0:      s.y0,
		firstX:  firstX,
		span:    span,
		bias:    bias,
		maximum: uint64(1)<<spec.Precision - 1,
		prec:    uint8(spec.Precision),
		row16:   make([]uint16, srcW),
		lastPY:  -1,
	}
	if spec.Precision > 0 && spec.Precision <= 8 {
		ps.rawBuf8 = make([]byte, pb.Dx())
		ps.lut16 = cl.lut16
		if xStep != 1 || span != srcW {
			ps.xMap = make([]int, srcW)
			for sx := 0; sx < srcW; sx++ {
				ps.xMap[sx] = mapX(b.Min.X+sx) - firstX
			}
		}
		return ps
	}
	ps.rawBuf = make([]int64, span)
	if xStep != 1 || span != srcW {
		ps.valBuf = make([]uint16, span)
		ps.xMap = make([]int, srcW)
		for sx := 0; sx < srcW; sx++ {
			ps.xMap[sx] = mapX(b.Min.X+sx) - firstX
		}
	}
	return ps
}

// downsampleJPXImage 对已解码的JPEG2000分量图像按平面批量行读取执行盒式降采样，保留原始颜色通道及预乘语义
// 入参: ctx 取消上下文, s JPEG2000样本图, target 目标尺寸, premultiplied 内嵌透明是否已预乘, maxBytes 流解压字节上限
// 返回: image.Image 降采样后的样本图, error 缓冲、超限或取消错误
func downsampleJPXImage(ctx context.Context, s *jpxSampleImage, target image.Point, premultiplied bool, maxBytes int64) (image.Image, error) {
	if s.rows != nil {
		return s, nil
	}
	b := s.bounds
	srcW, srcH := b.Dx(), b.Dy()
	dstW, dstH := target.X, target.Y
	rect := image.Rect(0, 0, dstW, dstH)
	channels := len(s.channels)
	samplers := make([]*jpxPlaneSampler, channels)
	for c, idx := range s.channels {
		samplers[c] = newJPXPlaneSampler(s, idx, b)
	}
	var alphaSampler *jpxPlaneSampler
	if s.alpha >= 0 {
		alphaSampler = newJPXPlaneSampler(s, s.alpha, b)
	}
	if channels > 4 {
		if s.alpha >= 0 {
			if channels >= int(^uint(0)>>1)/2 {
				return nil, fmt.Errorf("image sample size exceeds platform buffer range")
			}
			outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, (channels+1)*2, maxBytes)
			if err != nil {
				return nil, err
			}
			xStarts := downsampleBounds(srcW, dstW)
			out := &packedDeviceNAImage{data: make([]byte, outBytes), rect: rect, stride: outStride, channels: channels}
			acc := make([]uint64, dstW*channels)
			accA := make([]uint64, dstW)
			chRows := make([][]uint16, channels)
			for dy := 0; dy < dstH; dy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
				clear(acc)
				clear(accA)
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					py := b.Min.Y + sy
					aRow, err := alphaSampler.readRow(py)
					if err != nil {
						return nil, err
					}
					for c := 0; c < channels; c++ {
						chRows[c], err = samplers[c].readRow(py)
						if err != nil {
							return nil, err
						}
					}
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						base := dx * channels
						var sA uint64
						if premultiplied {
							for sx := x0; sx < x1; sx++ {
								sA += uint64(aRow[sx])
								for c := 0; c < channels; c++ {
									acc[base+c] += uint64(chRows[c][sx])
								}
							}
						} else {
							for sx := x0; sx < x1; sx++ {
								a := uint64(aRow[sx])
								sA += a
								for c := 0; c < channels; c++ {
									acc[base+c] += uint64(chRows[c][sx]) * a
								}
							}
						}
						accA[dx] += sA
					}
				}
				rowsCount := uint64(y1 - y0)
				outRow := out.data[dy*out.stride:]
				for dx := 0; dx < dstW; dx++ {
					count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
					base := dx * (channels + 1) * 2
					accBase := dx * channels
					sumA := accA[dx]
					if premultiplied {
						for c := 0; c < channels; c++ {
							binary.BigEndian.PutUint16(outRow[base+c*2:], uint16((acc[accBase+c]+count/2)/count))
						}
						binary.BigEndian.PutUint16(outRow[base+channels*2:], uint16((sumA+count/2)/count))
						continue
					}
					if sumA == 0 {
						continue
					}
					for c := 0; c < channels; c++ {
						binary.BigEndian.PutUint16(outRow[base+c*2:], uint16(min(65535, (acc[accBase+c]+sumA/2)/sumA)))
					}
					binary.BigEndian.PutUint16(outRow[base+channels*2:], uint16((sumA+count/2)/count))
				}
			}
			return out, nil
		}
		if channels > int(^uint(0)>>1)/2 {
			return nil, fmt.Errorf("image sample size exceeds platform buffer range")
		}
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, channels*2, maxBytes)
		if err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := &packedDeviceNImage{data: make([]byte, outBytes), rect: rect, stride: outStride, depth: 16, channels: channels}
		acc := make([]uint64, dstW*channels)
		chRows := make([][]uint16, channels)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			clear(acc)
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				py := b.Min.Y + sy
				for c := 0; c < channels; c++ {
					chRows[c], err = samplers[c].readRow(py)
					if err != nil {
						return nil, err
					}
				}
				for dx := 0; dx < dstW; dx++ {
					x0, x1 := xStarts[dx], xStarts[dx+1]
					base := dx * channels
					for c := 0; c < channels; c++ {
						var sum uint64
						for _, v := range chRows[c][x0:x1] {
							sum += uint64(v)
						}
						acc[base+c] += sum
					}
				}
			}
			rowsCount := uint64(y1 - y0)
			outRow := out.data[dy*out.stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				accBase := dx * channels
				for c := 0; c < channels; c++ {
					binary.BigEndian.PutUint16(outRow[(dx*channels+c)*2:], uint16((acc[accBase+c]+count/2)/count))
				}
			}
		}
		return out, nil
	}
	if s.cmyk {
		if s.alpha >= 0 {
			outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, 10, maxBytes)
			if err != nil {
				return nil, err
			}
			xStarts := downsampleBounds(srcW, dstW)
			out := &packedCMYKAImage{data: make([]byte, outBytes), rect: rect, stride: outStride}
			acc := make([][5]uint64, dstW)
			for dy := 0; dy < dstH; dy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
				clear(acc)
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					py := b.Min.Y + sy
					r0, err := samplers[0].readRow(py)
					if err != nil {
						return nil, err
					}
					r1, err := samplers[1].readRow(py)
					if err != nil {
						return nil, err
					}
					r2, err := samplers[2].readRow(py)
					if err != nil {
						return nil, err
					}
					r3, err := samplers[3].readRow(py)
					if err != nil {
						return nil, err
					}
					aRow, err := alphaSampler.readRow(py)
					if err != nil {
						return nil, err
					}
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var s0, s1, s2, s3, sA uint64
						if premultiplied {
							for sx := x0; sx < x1; sx++ {
								s0 += uint64(r0[sx])
								s1 += uint64(r1[sx])
								s2 += uint64(r2[sx])
								s3 += uint64(r3[sx])
								sA += uint64(aRow[sx])
							}
						} else {
							for sx := x0; sx < x1; sx++ {
								a := uint64(aRow[sx])
								s0 += uint64(r0[sx]) * a
								s1 += uint64(r1[sx]) * a
								s2 += uint64(r2[sx]) * a
								s3 += uint64(r3[sx]) * a
								sA += a
							}
						}
						acc[dx][0] += s0
						acc[dx][1] += s1
						acc[dx][2] += s2
						acc[dx][3] += s3
						acc[dx][4] += sA
					}
				}
				rowsCount := uint64(y1 - y0)
				outRow := out.data[dy*out.stride:]
				for dx := 0; dx < dstW; dx++ {
					count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
					sumA := acc[dx][4]
					if premultiplied {
						for c := 0; c < 4; c++ {
							binary.BigEndian.PutUint16(outRow[dx*10+c*2:], uint16((acc[dx][c]+count/2)/count))
						}
						binary.BigEndian.PutUint16(outRow[dx*10+8:], uint16((sumA+count/2)/count))
						continue
					}
					if sumA == 0 {
						continue
					}
					for c := 0; c < 4; c++ {
						binary.BigEndian.PutUint16(outRow[dx*10+c*2:], uint16(min(65535, (acc[dx][c]+sumA/2)/sumA)))
					}
					binary.BigEndian.PutUint16(outRow[dx*10+8:], uint16((sumA+count/2)/count))
				}
			}
			return out, nil
		}
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, 8, maxBytes)
		if err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := &packedCMYKImage{data: make([]byte, outBytes), rect: rect, stride: outStride, depth: 16}
		acc := make([][4]uint64, dstW)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			clear(acc)
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				py := b.Min.Y + sy
				r0, err := samplers[0].readRow(py)
				if err != nil {
					return nil, err
				}
				r1, err := samplers[1].readRow(py)
				if err != nil {
					return nil, err
				}
				r2, err := samplers[2].readRow(py)
				if err != nil {
					return nil, err
				}
				r3, err := samplers[3].readRow(py)
				if err != nil {
					return nil, err
				}
				for dx := 0; dx < dstW; dx++ {
					x0, x1 := xStarts[dx], xStarts[dx+1]
					var s0, s1, s2, s3 uint64
					for sx := x0; sx < x1; sx++ {
						s0 += uint64(r0[sx])
						s1 += uint64(r1[sx])
						s2 += uint64(r2[sx])
						s3 += uint64(r3[sx])
					}
					acc[dx][0] += s0
					acc[dx][1] += s1
					acc[dx][2] += s2
					acc[dx][3] += s3
				}
			}
			rowsCount := uint64(y1 - y0)
			outRow := out.data[dy*out.stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				for c := 0; c < 4; c++ {
					binary.BigEndian.PutUint16(outRow[dx*8+c*2:], uint16((acc[dx][c]+count/2)/count))
				}
			}
		}
		return out, nil
	}
	if channels == 1 && s.alpha < 0 {
		byteExact := imageByteExact(s)
		elemBytes := 2
		if byteExact {
			elemBytes = 1
		}
		if _, _, err := imageCompositeBufferSize(dstW, dstH, elemBytes, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		acc := make([]uint64, dstW)
		var out8 *image.Gray
		var out16 *image.Gray16
		if byteExact {
			out8 = image.NewGray(rect)
		} else {
			out16 = image.NewGray16(rect)
		}
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			clear(acc)
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				r0, err := samplers[0].readRow(b.Min.Y + sy)
				if err != nil {
					return nil, err
				}
				if byteExact {
					for dx := 0; dx < dstW; dx++ {
						var sum uint64
						for _, v := range r0[xStarts[dx]:xStarts[dx+1]] {
							sum += uint64(v >> 8)
						}
						acc[dx] += sum
					}
				} else {
					for dx := 0; dx < dstW; dx++ {
						var sum uint64
						for _, v := range r0[xStarts[dx]:xStarts[dx+1]] {
							sum += uint64(v)
						}
						acc[dx] += sum
					}
				}
			}
			rowsCount := uint64(y1 - y0)
			if out8 != nil {
				outRow := out8.Pix[dy*out8.Stride:]
				for dx := 0; dx < dstW; dx++ {
					count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
					outRow[dx] = uint8((acc[dx] + count/2) / count)
				}
			} else {
				outRow := out16.Pix[dy*out16.Stride:]
				for dx := 0; dx < dstW; dx++ {
					count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
					binary.BigEndian.PutUint16(outRow[dx*2:], uint16((acc[dx]+count/2)/count))
				}
			}
		}
		if out8 != nil {
			return out8, nil
		}
		return out16, nil
	}
	readRGBRow := func(py int) ([]uint16, []uint16, []uint16, error) {
		r0, err := samplers[0].readRow(py)
		if err != nil {
			return nil, nil, nil, err
		}
		if channels == 1 {
			return r0, r0, r0, nil
		}
		r1, err := samplers[1].readRow(py)
		if err != nil {
			return nil, nil, nil, err
		}
		r2, err := samplers[2].readRow(py)
		if err != nil {
			return nil, nil, nil, err
		}
		return r0, r1, r2, nil
	}
	if s.alpha < 0 && imageByteExact(s) {
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 4, maxBytes); err != nil {
			return nil, err
		}
		xStarts := downsampleBounds(srcW, dstW)
		out := image.NewNRGBA(rect)
		acc := make([][3]uint64, dstW)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			clear(acc)
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				r0, r1, r2, err := readRGBRow(b.Min.Y + sy)
				if err != nil {
					return nil, err
				}
				for dx := 0; dx < dstW; dx++ {
					x0, x1 := xStarts[dx], xStarts[dx+1]
					var sR, sG, sB uint64
					for sx := x0; sx < x1; sx++ {
						sR += uint64(r0[sx] >> 8)
						sG += uint64(r1[sx] >> 8)
						sB += uint64(r2[sx] >> 8)
					}
					acc[dx][0] += sR
					acc[dx][1] += sG
					acc[dx][2] += sB
				}
			}
			rowsCount := uint64(y1 - y0)
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				outRow[dx*4] = uint8((acc[dx][0] + count/2) / count)
				outRow[dx*4+1] = uint8((acc[dx][1] + count/2) / count)
				outRow[dx*4+2] = uint8((acc[dx][2] + count/2) / count)
				outRow[dx*4+3] = 255
			}
		}
		return out, nil
	}
	if _, _, err := imageCompositeBufferSize(dstW, dstH, 8, maxBytes); err != nil {
		return nil, err
	}
	xStarts := downsampleBounds(srcW, dstW)
	out := image.NewNRGBA64(rect)
	acc := make([][4]uint64, dstW)
	for dy := 0; dy < dstH; dy++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
		clear(acc)
		for sy := y0; sy < y1; sy++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			py := b.Min.Y + sy
			r0, r1, r2, err := readRGBRow(py)
			if err != nil {
				return nil, err
			}
			var aRow []uint16
			if alphaSampler != nil {
				aRow, err = alphaSampler.readRow(py)
				if err != nil {
					return nil, err
				}
			}
			for dx := 0; dx < dstW; dx++ {
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sR, sG, sB, sA uint64
				if s.ycc {
					c0, c1 := s.chroma[0], s.chroma[1]
					for sx := x0; sx < x1; sx++ {
						yv := float64(r0[sx])
						cb, cr := float64(r1[sx])-c0, float64(r2[sx])-c1
						rv := uint64(math.Round(math.Max(0, math.Min(65535, yv+1.402*cr))))
						gv := uint64(math.Round(math.Max(0, math.Min(65535, yv-.344136*cb-.714136*cr))))
						bv := uint64(math.Round(math.Max(0, math.Min(65535, yv+1.772*cb))))
						if aRow == nil {
							sR += rv
							sG += gv
							sB += bv
						} else if premultiplied {
							sR += rv
							sG += gv
							sB += bv
							sA += uint64(aRow[sx])
						} else {
							a := uint64(aRow[sx])
							sR += rv * a
							sG += gv * a
							sB += bv * a
							sA += a
						}
					}
				} else if aRow == nil {
					for sx := x0; sx < x1; sx++ {
						sR += uint64(r0[sx])
						sG += uint64(r1[sx])
						sB += uint64(r2[sx])
					}
				} else if premultiplied {
					for sx := x0; sx < x1; sx++ {
						sR += uint64(r0[sx])
						sG += uint64(r1[sx])
						sB += uint64(r2[sx])
						sA += uint64(aRow[sx])
					}
				} else {
					for sx := x0; sx < x1; sx++ {
						a := uint64(aRow[sx])
						sR += uint64(r0[sx]) * a
						sG += uint64(r1[sx]) * a
						sB += uint64(r2[sx]) * a
						sA += a
					}
				}
				acc[dx][0] += sR
				acc[dx][1] += sG
				acc[dx][2] += sB
				acc[dx][3] += sA
			}
		}
		rowsCount := uint64(y1 - y0)
		for dx := 0; dx < dstW; dx++ {
			count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
			if alphaSampler == nil {
				out.SetNRGBA64(dx, dy, color.NRGBA64{
					R: uint16((acc[dx][0] + count/2) / count),
					G: uint16((acc[dx][1] + count/2) / count),
					B: uint16((acc[dx][2] + count/2) / count),
					A: 65535,
				})
			} else if premultiplied {
				out.SetNRGBA64(dx, dy, color.NRGBA64{
					R: uint16((acc[dx][0] + count/2) / count),
					G: uint16((acc[dx][1] + count/2) / count),
					B: uint16((acc[dx][2] + count/2) / count),
					A: uint16((acc[dx][3] + count/2) / count),
				})
			} else if sumA := acc[dx][3]; sumA != 0 {
				out.SetNRGBA64(dx, dy, color.NRGBA64{
					R: uint16(min(65535, (acc[dx][0]+sumA/2)/sumA)),
					G: uint16(min(65535, (acc[dx][1]+sumA/2)/sumA)),
					B: uint16(min(65535, (acc[dx][2]+sumA/2)/sumA)),
					A: uint16((sumA + count/2) / count),
				})
			}
		}
	}
	return out, nil
}

// downsampleIndexedImage 先按调色板展开索引样本再在颜色空间执行盒式降采样，禁止对索引值插值
// 入参: ctx 取消上下文, src 索引样本图, palette 调色板, lower Decode起点, upper Decode终点, target 目标尺寸, maxBytes 流解压字节上限
// 返回: image.Image 展开并降采样后的颜色图像, bool 调色板是否包含透明像素, error 缓冲、超限或取消错误
func downsampleIndexedImage(ctx context.Context, src image.Image, palette *imagePalette, lower, upper float64, target image.Point, maxBytes int64) (image.Image, bool, error) {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	target = boundedSampleSize(srcW, srcH, target)
	dstW, dstH := target.X, target.Y
	hasAlpha := false
	byteExact := true
	for _, c := range palette.colors {
		if c.A != 65535 {
			hasAlpha = true
		}
		if c.R%257 != 0 || c.G%257 != 0 || c.B%257 != 0 || c.A%257 != 0 {
			byteExact = false
		}
	}
	pixelBytes := 8
	if byteExact && !hasAlpha {
		pixelBytes = 4
	}
	if _, _, err := imageCompositeBufferSize(dstW, dstH, pixelBytes, maxBytes); err != nil {
		return nil, false, err
	}
	maxIndex := float64(len(palette.colors) - 1)
	lookupColor := func(norm float64) color.NRGBA64 {
		v := functionValue(norm, lower, upper)
		index := int(math.Max(0, math.Min(maxIndex, math.Round(v))))
		return palette.colors[index]
	}
	graySrc, isGray := src.(*image.Gray)
	packedSrc, isPacked := src.(*packedGrayImage)
	var lut [256]color.NRGBA64
	if isPacked && packedSrc.depth <= 8 {
		maxVal := (1 << packedSrc.depth) - 1
		for n := 0; n <= maxVal; n++ {
			lut[n] = lookupColor(float64(uint32(n)*65535/uint32(maxVal)) / 65535)
		}
	} else if isGray {
		for n := 0; n < 256; n++ {
			lut[n] = lookupColor(float64(n) / 255)
		}
	}
	xStarts := downsampleBounds(srcW, dstW)
	rect := image.Rect(0, 0, dstW, dstH)
	if byteExact && !hasAlpha {
		out := image.NewNRGBA(rect)
		for dy := 0; dy < dstH; dy++ {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
			outRow := out.Pix[dy*out.Stride:]
			for dx := 0; dx < dstW; dx++ {
				if dx&255 == 255 {
					if err := ctx.Err(); err != nil {
						return nil, false, err
					}
				}
				x0, x1 := xStarts[dx], xStarts[dx+1]
				var sumR, sumG, sumB uint64
				for sy := y0; sy < y1; sy++ {
					if err := ctx.Err(); err != nil {
						return nil, false, err
					}
					switch {
					case isGray:
						off := graySrc.PixOffset(b.Min.X+x0, b.Min.Y+sy)
						for i, idx := range graySrc.Pix[off : off+(x1-x0)] {
							if i&255 == 255 {
								if err := ctx.Err(); err != nil {
									return nil, false, err
								}
							}
							c := lut[idx]
							sumR += uint64(c.R >> 8)
							sumG += uint64(c.G >> 8)
							sumB += uint64(c.B >> 8)
						}
					case isPacked && packedSrc.depth <= 8:
						line := packedSrc.data[sy*packedSrc.stride:]
						for sx := x0; sx < x1; sx++ {
							if (sx-x0)&255 == 255 {
								if err := ctx.Err(); err != nil {
									return nil, false, err
								}
							}
							c := lut[packedSample(line, int64(sx), packedSrc.depth)]
							sumR += uint64(c.R >> 8)
							sumG += uint64(c.G >> 8)
							sumB += uint64(c.B >> 8)
						}
					default:
						for sx := x0; sx < x1; sx++ {
							if (sx-x0)&255 == 255 {
								if err := ctx.Err(); err != nil {
									return nil, false, err
								}
							}
							c := lookupColor(float64(imageNRGBA64At(src, b.Min.X+sx, b.Min.Y+sy).R) / 65535)
							sumR += uint64(c.R >> 8)
							sumG += uint64(c.G >> 8)
							sumB += uint64(c.B >> 8)
						}
					}
				}
				count := uint64(x1-x0) * uint64(y1-y0)
				outRow[dx*4] = uint8((sumR + count/2) / count)
				outRow[dx*4+1] = uint8((sumG + count/2) / count)
				outRow[dx*4+2] = uint8((sumB + count/2) / count)
				outRow[dx*4+3] = 255
			}
		}
		return out, false, nil
	}
	out := image.NewNRGBA64(rect)
	for dy := 0; dy < dstH; dy++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
		for dx := 0; dx < dstW; dx++ {
			if dx&255 == 255 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			x0, x1 := xStarts[dx], xStarts[dx+1]
			var sumR, sumG, sumB, sumA uint64
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
				switch {
				case isGray:
					off := graySrc.PixOffset(b.Min.X+x0, b.Min.Y+sy)
					for i, idx := range graySrc.Pix[off : off+(x1-x0)] {
						if i&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, false, err
							}
						}
						c := lut[idx]
						a := uint64(c.A)
						sumR += uint64(c.R) * a
						sumG += uint64(c.G) * a
						sumB += uint64(c.B) * a
						sumA += a
					}
				case isPacked && packedSrc.depth <= 8:
					line := packedSrc.data[sy*packedSrc.stride:]
					for sx := x0; sx < x1; sx++ {
						if (sx-x0)&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, false, err
							}
						}
						c := lut[packedSample(line, int64(sx), packedSrc.depth)]
						a := uint64(c.A)
						sumR += uint64(c.R) * a
						sumG += uint64(c.G) * a
						sumB += uint64(c.B) * a
						sumA += a
					}
				default:
					for sx := x0; sx < x1; sx++ {
						if (sx-x0)&255 == 255 {
							if err := ctx.Err(); err != nil {
								return nil, false, err
							}
						}
						c := lookupColor(float64(imageNRGBA64At(src, b.Min.X+sx, b.Min.Y+sy).R) / 65535)
						a := uint64(c.A)
						sumR += uint64(c.R) * a
						sumG += uint64(c.G) * a
						sumB += uint64(c.B) * a
						sumA += a
					}
				}
			}
			count := uint64(x1-x0) * uint64(y1-y0)
			if sumA == 0 {
				continue
			}
			out.SetNRGBA64(dx, dy, color.NRGBA64{
				R: uint16(min(65535, (sumR+sumA/2)/sumA)),
				G: uint16(min(65535, (sumG+sumA/2)/sumA)),
				B: uint16(min(65535, (sumB+sumA/2)/sumA)),
				A: uint16((sumA + count/2) / count),
			})
		}
	}
	return out, hasAlpha, nil
}

// OptimizeImage 优化PNG/JPEG且仅采用更小结果（未知格式原样返回），无损保留像素与元数据，有损可按像素需求等比缩小（不放大，未知尺寸传零）并降精度/质量
// 不修改输入，返回值可能共享输入内存须视为只读
// 入参: ctx 取消上下文, data 图片数据, options 压缩配置, size 像素需求
// 返回: []byte 图片数据, error 编码错误
func OptimizeImage(ctx context.Context, data []byte, options CompressionOptions, size image.Point) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := options.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Mode == CompressionUnchanged {
		return data, nil
	}
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return optimizePNG(ctx, data, options, size, false)
	}
	if !bytes.HasPrefix(data, []byte{255, 216}) {
		return data, nil
	}
	best, err := OptimizeJPEG(ctx, data)
	if err != nil {
		return nil, err
	}
	if options.Mode != CompressionLossy {
		return best, nil
	}
	config, err := jpeg.DecodeConfig(&contextInput{ctx: ctx, reader: bytes.NewReader(data)})
	if err != nil {
		return nil, err
	}
	cmykSource := config.ColorModel == color.CMYKModel
	metadata, profileData, frame, adobe, tagged, iccValid, err := jpegMetadataProfileContext(ctx, data, cmykSource)
	if err != nil {
		return nil, err
	}
	if !cmykSource && frame.components == 3 && tagged && adobe == 0 || (cmykSource || frame.components == 4) && (!iccValid || !tagged || adobe != 0 && adobe != 2) || len(metadata) >= optimizationBufferLimit {
		return best, nil
	}
	if !cmykSource && (size.X <= 0 || size.Y <= 0 || size.X >= config.Width || size.Y >= config.Height) {
		sufficient, err := baseimage.JPEGQualitySufficient(ctx, data, options.ImageQuality())
		if err != nil {
			return nil, err
		}
		if sufficient {
			return best, nil
		}
	}
	pixelBytes := int64(4)
	if cmykSource {
		pixelBytes = 8
	}
	if int64(config.Width)*int64(config.Height) > optimizationBufferLimit/pixelBytes || frame.sampleSize(optimizationBufferLimit/8) != nil {
		return best, nil
	}
	var img image.Image
	var jpegSurf *gfxgo.Surface
	var jpegCMYK *gfxgo.CMYKImage
	defer func() {
		if jpegSurf != nil {
			jpegSurf.Release()
		}
		if jpegCMYK != nil {
			jpegCMYK.Release()
		}
	}()
	decodeWorkers := innerWorkersFromContext(ctx)
	if cmykSource {
		ct := gfxgo.JPEGColorTransformNone
		if adobe == 2 {
			ct = gfxgo.JPEGColorTransformYCbCr
		}
		jpegCMYK, err = gfxgo.DecodeJPEGCMYKPooledContext(ctx, data, gfxgo.JPEGDecodeOptions{Workers: decodeWorkers, ColorTransform: ct})
		if err == nil {
			img = jpegCMYK.AsCMYK()
		}
	} else if frame.components == 1 || frame.components == 3 {
		jpegSurf, err = gfxgo.DecodeJPEGToSurfacePooledContext(ctx, data, gfxgo.JPEGDecodeOptions{Workers: decodeWorkers, ColorTransform: gfxgo.JPEGColorTransformAuto})
		if err == nil {
			img, jpegSurf = imageFromDecodedSurface(jpegSurf)
		}
	} else {
		img, err = jpeg.Decode(&contextInput{ctx: ctx, reader: bytes.NewReader(data)})
	}
	if err != nil {
		return nil, err
	}
	if cmykImg, ok := img.(*image.CMYK); ok {
		converted, ok, err := convertCMYKJPEGToRGBA(ctx, cmykImg, profileData)
		if err != nil {
			return nil, err
		}
		if !ok {
			return best, nil
		}
		img = converted
	}
	img, err = ResizeImage(ctx, img, size)
	if err != nil {
		return nil, err
	}
	if len(metadata) != 0 {
		valid, err := resizeJPEGPhysical(ctx, metadata, image.Pt(config.Width, config.Height), img.Bounds().Size())
		if err != nil {
			return nil, err
		}
		if !valid {
			return best, ctx.Err()
		}
		metadata, valid, err = baseimage.ResizeJPEGExif(ctx, metadata, image.Pt(config.Width, config.Height), img.Bounds().Size())
		if err != nil {
			return nil, err
		}
		if !valid {
			return best, ctx.Err()
		}
	}
	img, err = jpegEncodingImage(ctx, img)
	if err != nil {
		return nil, err
	}
	img = jpegZeroOrigin(img)
	var encoded bytes.Buffer
	limit := &optimizationBuffer{buffer: &encoded, limit: optimizationBufferLimit - len(metadata)}
	jb := img.Bounds()
	workers := innerWorkersFromContext(ctx)
	if workers <= 0 {
		workers = 1
		if int64(jb.Dx())*int64(jb.Dy()) >= 256*256 {
			workers = 0
		}
	}
	if err := gfxgo.EncodeJPEGContext(ctx, limit, img, gfxgo.JPEGEncodeOptions{
		Quality:        options.ImageQuality(),
		Workers:        workers,
		OptimizeCoding: true,
	}); err != nil {
		if limit.exceeded {
			return best, ctx.Err()
		}
		return nil, err
	}
	candidate := encoded.Bytes()
	if len(candidate)+len(metadata) < len(best) {
		best = insertJPEGSegments(candidate, metadata)
	}
	return best, ctx.Err()
}

// insertJPEGSegments 在JPEG起始标记后插入元数据段，无附加段时直接返回原数据
// 入参: data JPEG数据, segment 待插入应用段
// 返回: []byte 拼接后的JPEG数据
func insertJPEGSegments(data, segment []byte) []byte {
	if len(segment) == 0 {
		return data
	}
	joined := make([]byte, len(data)+len(segment))
	copy(joined, data[:2])
	copy(joined[2:], segment)
	copy(joined[2+len(segment):], data[2:])
	return joined
}

// convertCMYKJPEGToRGBA 按内嵌CMYK配置或内置印刷配置将四色JPEG像素转为不透明RGBA
// 入参: ctx 取消上下文, src 四色像素, profileData 可选内嵌ICC配置
// 返回: *image.RGBA 转换结果, bool 配置是否可用, error 取消错误
func convertCMYKJPEGToRGBA(ctx context.Context, src *image.CMYK, profileData []byte) (*image.RGBA, bool, error) {
	return convertCMYKJPEGToRGBAXOR(ctx, src, profileData, 0)
}

// convertCMYKJPEGToRGBAXOR 按内嵌CMYK配置或内置印刷配置将四色JPEG像素经可选反相掩码转为不透明RGBA
// 入参: ctx 取消上下文, src 四色像素, profileData 可选内嵌ICC配置, srcXOR 源反相掩码
// 返回: *image.RGBA 转换结果, bool 配置是否可用, error 取消错误
func convertCMYKJPEGToRGBAXOR(ctx context.Context, src *image.CMYK, profileData []byte, srcXOR byte) (*image.RGBA, bool, error) {
	var space *ColorSpace
	var intent Name
	var fastLUT *iccLUTFast
	if len(profileData) != 0 {
		parsed, err := NewICCColorSpace(profileData)
		if err != nil || parsed.Model != "DeviceCMYK" {
			return nil, false, ctx.Err()
		}
		space, intent = parsed, parsed.DefaultIntent()
		if parsed.profile != nil {
			if lut, ok := parsed.profile.cachedLUTFast(intent); ok && lut != nil && lut.channels == 4 {
				fastLUT = lut
			}
		}
	} else if prof := defaultCMYKSpace(); prof != nil {
		if lut, ok := prof.cachedLUTFast("Perceptual"); ok && lut != nil && lut.channels == 4 {
			fastLUT = lut
		}
	}
	bounds := src.Bounds()
	if fastLUT != nil && !bounds.Empty() {
		dst, err := convertCMYKRGBAFastRows(ctx, src, fastLUT, srcXOR, bounds)
		if err != nil {
			return nil, false, err
		}
		return dst, true, nil
	}
	dst := image.NewRGBA(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if y&15 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		}
		srcRow := src.Pix[src.PixOffset(bounds.Min.X, y):]
		dstRow := dst.Pix[dst.PixOffset(bounds.Min.X, y):]
		for x := 0; x < bounds.Dx(); x++ {
			off := x * 4
			c, m, yv, k := srcRow[off]^srcXOR, srcRow[off+1]^srcXOR, srcRow[off+2]^srcXOR, srcRow[off+3]^srcXOR
			var rgb [3]float64
			if space != nil {
				values := [4]float64{float64(c) / 255, float64(m) / 255, float64(yv) / 255, float64(k) / 255}
				var err error
				rgb, err = space.SRGB(values[:], intent)
				if err != nil {
					return nil, false, ctx.Err()
				}
			} else {
				rgb = DeviceCMYKToSRGB(float64(c)/255, float64(m)/255, float64(yv)/255, float64(k)/255)
			}
			dstRow[off] = uint8(math.Round(math.Max(0, math.Min(1, rgb[0])) * 255))
			dstRow[off+1] = uint8(math.Round(math.Max(0, math.Min(1, rgb[1])) * 255))
			dstRow[off+2] = uint8(math.Round(math.Max(0, math.Min(1, rgb[2])) * 255))
			dstRow[off+3] = 255
		}
	}
	return dst, true, ctx.Err()
}

// optimizePNG 比较图像表示并限制IDAT重压缩体积，按块复制规则保留附加信息
// 入参: ctx 取消上下文, data PNG数据, options 压缩配置, size 像素上限, resource 是否允许更换格式
// 返回: []byte 优化数据, error 编码错误
func optimizePNG(ctx context.Context, data []byte, options CompressionOptions, size image.Point, resource bool) ([]byte, error) {
	return optimizePNGSource(ctx, data, options, size, resource, nil)
}

// optimizePNGSource 比较PNG编码候选，内部编码入口可复用与编码一致的只读像素
// 入参: ctx 取消上下文, data PNG数据, options 压缩配置, size 像素上限, resource 是否允许更换格式, pixels 已编码像素或空值
// 返回: []byte 优化数据, error 编码错误
func optimizePNGSource(ctx context.Context, data []byte, options CompressionOptions, size image.Point, resource bool, pixels image.Image) ([]byte, error) {
	var chunks []pngOptimizationChunk
	plain := true
	unsafeMetadata := false
	ended := false
	var density, iccpChunk, gamaChunk, chrmChunk []byte
	srgbChunk, hdrColor, hasMetadata := false, false, false
	imageData := false
	imageDataEnded := false
	palette := false
	for pos := 8; pos < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(data)-pos < 12 {
			return nil, fmt.Errorf("truncated PNG chunk")
		}
		n := int64(binary.BigEndian.Uint32(data[pos:]))
		if n > int64(len(data)-pos-12) {
			return nil, fmt.Errorf("invalid PNG length")
		}
		raw := data[pos : pos+12+int(n)]
		kind := string(raw[4:8])
		for _, letter := range raw[4:8] {
			if letter < 'A' || letter > 'Z' && letter < 'a' || letter > 'z' {
				return nil, fmt.Errorf("invalid PNG chunk type")
			}
		}
		if raw[6]&32 != 0 || pos == 8 && kind != "IHDR" {
			return nil, fmt.Errorf("invalid PNG chunk type or order")
		}
		if crc32.ChecksumIEEE(raw[4:len(raw)-4]) != binary.BigEndian.Uint32(raw[len(raw)-4:]) {
			return nil, fmt.Errorf("invalid PNG checksum")
		}
		switch kind {
		case "IHDR":
			if pos != 8 || n != 13 {
				return nil, fmt.Errorf("invalid PNG header")
			}
		case "PLTE":
			if palette || imageData || n == 0 || n > 768 || n%3 != 0 || data[25] == 0 || data[25] == 4 || data[25] == 3 && n/3 > 1<<data[24] {
				return nil, fmt.Errorf("invalid PNG palette")
			}
			palette = true
		case "IDAT":
			if imageDataEnded || data[25] == 3 && !palette {
				return nil, fmt.Errorf("invalid PNG image data order")
			}
		case "IEND":
			if !imageData || n != 0 {
				return nil, fmt.Errorf("invalid PNG end")
			}
		default:
			if raw[4]&32 == 0 {
				return nil, fmt.Errorf("unsupported PNG critical chunk %s", kind)
			}
		}
		chunks = append(chunks, pngOptimizationChunk{kind, raw})
		if kind != "IHDR" && kind != "IDAT" && kind != "IEND" && kind != "PLTE" && kind != "tRNS" && kind != "pHYs" {
			plain = false
		}
		switch kind {
		case "IHDR", "IDAT", "IEND", "PLTE", "tRNS":
		case "pHYs":
			if n != 9 || density != nil || imageData || raw[16] > 1 || binary.BigEndian.Uint32(raw[8:]) > math.MaxInt32 || binary.BigEndian.Uint32(raw[12:]) > math.MaxInt32 {
				return nil, fmt.Errorf("invalid PNG physical dimensions")
			}
			density = raw
		case "iCCP":
			iccpChunk = raw[8 : len(raw)-4]
		case "sRGB":
			srgbChunk = true
		case "gAMA":
			gamaChunk = raw[8 : len(raw)-4]
		case "cHRM":
			chrmChunk = raw[8 : len(raw)-4]
		case "cICP", "mDCV", "cLLI":
			hdrColor = true
		default:
			hasMetadata = true
		}
		imageDataEnded = imageDataEnded || imageData && kind != "IDAT"
		imageData = imageData || kind == "IDAT"
		switch kind {
		case "IHDR", "IDAT", "IEND", "PLTE", "tRNS", "hIST", "sBIT", "cHRM", "gAMA", "iCCP", "sRGB", "cICP", "mDCV", "cLLI", "bKGD", "pHYs", "tIME", "tEXt", "zTXt", "iTXt", "eXIf":
		case "acTL", "fcTL", "fdAT":
			unsafeMetadata = true
		default:
			unsafeMetadata = unsafeMetadata || raw[7]&32 == 0
		}
		pos += len(raw)
		if kind == "IEND" {
			ended = true
			if pos != len(data) {
				return data, nil
			}
			break
		}
	}
	if !ended {
		return nil, fmt.Errorf("missing PNG end")
	}
	if unsafeMetadata {
		return data, ctx.Err()
	}
	best := data
	if plain {
		var candidate []byte
		var err error
		if density == nil {
			candidate, err = compactPNGSource(ctx, data, best, options, size, resource, pixels)
		} else {
			candidate, err = compactPNGPhysical(ctx, data, best, density, options, size, resource)
		}
		if err != nil {
			return nil, err
		}
		if len(candidate) < len(best) {
			best = candidate
		}
	}
	var reused [][]byte
	if len(best) < len(data) && len(best) >= 33 && (data[25] == 2 || data[25] == 6) && bytes.Equal(data[:33], best[:33]) {
		var err error
		reused, err = reusePNGImageData(ctx, chunks, best)
		if err != nil {
			return nil, err
		}
	}
	if reused == nil {
		input, err := acquireZlibReader(&contextInput{ctx: ctx, reader: &pngIDATReader{chunks: chunks}})
		if err != nil {
			return nil, err
		}
		var packed bytes.Buffer
		budget := min(len(best)-1, optimizationBufferLimit) - 8 - 12
		for _, chunk := range chunks {
			if chunk.kind != "IDAT" {
				budget -= len(chunk.data)
			}
		}
		output := &optimizationBuffer{buffer: &packed, limit: max(0, budget)}
		encoder := optimizationCompressor(output)
		defer releaseOptimizationCompressor(encoder)
		source := &io.LimitedReader{R: &contextInput{ctx: ctx, reader: input}, N: 512<<20 + 1}
		_, err = io.Copy(encoder, source)
		if output.exceeded {
			_, err = io.Copy(io.Discard, source)
		}
		input.Close()
		releaseZlibReader(input)
		closeErr := encoder.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if source.N == 0 {
			return data, nil
		}
		if err != nil {
			return nil, err
		}
		if closeErr != nil && !output.exceeded {
			return nil, closeErr
		}
		if !output.exceeded {
			reused = [][]byte{packed.Bytes()}
		}
	}
	if reused != nil {
		var out bytes.Buffer
		length := uint64(8 + 12)
		for _, part := range reused {
			length += uint64(len(part))
		}
		for _, c := range chunks {
			if c.kind != "IDAT" {
				length += uint64(len(c.data))
			}
		}
		if length < uint64(len(best)) && length <= optimizationBufferLimit {
			out.Grow(int(length))
			out.Write(data[:8])
			written := false
			for _, c := range chunks {
				if c.kind == "IDAT" {
					if !written {
						writePNGChunk(&out, "IDAT", reused...)
						written = true
					}
				} else {
					out.Write(c.data)
				}
			}
			best = out.Bytes()
		}
	}
	if !plain && options.Mode == CompressionLossy && (resource || options.ImageQuality() < 100 || size.X > 0 && size.Y > 0 || data[24] == 16) {
		config, err := png.DecodeConfig(&contextInput{ctx: ctx, reader: bytes.NewReader(data)})
		if err != nil {
			return nil, err
		}
		pixelSize := int64(4)
		if data[24] == 16 {
			pixelSize = 8
		}
		if int64(config.Width)*int64(config.Height) > optimizationBufferLimit/pixelSize {
			return best, ctx.Err()
		}
		img, err := png.Decode(&contextInput{ctx: ctx, reader: bytes.NewReader(data)})
		if err != nil {
			return nil, err
		}
		before := image.Pt(config.Width, config.Height)
		if resource && !hdrColor && !hasMetadata {
			photo, allGray, grayKnown, err := lossyJPEGCandidateInfo(ctx, img, options.SourceJPEG)
			if err != nil {
				return nil, err
			}
			if photo {
				srgbImg, ok, err := pngImageToSRGB(ctx, img, iccpChunk, srgbChunk, gamaChunk, chrmChunk)
				if err != nil {
					return nil, err
				}
				if ok {
					resized, err := ResizeImage(ctx, srgbImg, size)
					if err != nil {
						return nil, err
					}
					if resized != img {
						grayKnown = false
					}
					encoded, err := encodePhotoJPEGWithGray(ctx, resized, options.ImageQuality(), min(len(best), optimizationBufferLimit), allGray, grayKnown)
					if err != nil {
						return nil, err
					}
					if len(encoded) != 0 {
						var jfif []byte
						densityOK := true
						if density != nil {
							jfif, densityOK = jfifSegmentFromPNGPhysical(density, before, resized.Bounds().Size())
						}
						if densityOK && len(encoded)+len(jfif) < len(best) && len(encoded)+len(jfif) <= optimizationBufferLimit {
							best = insertJPEGSegments(encoded, jfif)
						}
					}
				}
			}
		}
		allowGray, allowColor := true, true
		if len(iccpChunk) != 0 {
			if data[25] == 0 || data[25] == 4 {
				allowColor = false
			} else {
				allowGray = false
			}
		}
		if hdrColor {
			allowGray = false
		}
		candidate, err := compactPNGSourceMode(ctx, data, best, options, size, false, img, allowGray, allowColor)
		if err != nil {
			return nil, err
		}
		if &candidate[0] != &best[0] {
			assembled, err := assembleLossyPNGChunks(ctx, data, chunks, candidate, len(best))
			if err != nil {
				return nil, err
			}
			if len(assembled) != 0 && len(assembled) < len(best) {
				best = assembled
			}
		}
	}
	return best, ctx.Err()
}

// pngImageToSRGB 按PNG色彩块将图像转换到sRGB，保留纯灰度特征以支持单通道JPEG编码
// 入参: ctx 取消上下文, img 解码图像, iccp iCCP块载荷, hasSRGB 是否存在sRGB块, gama gAMA块载荷, chrm cHRM块载荷
// 返回: image.Image sRGB图像, bool 色彩配置是否可安全转换, error 取消错误
func pngImageToSRGB(ctx context.Context, img image.Image, iccp []byte, hasSRGB bool, gama, chrm []byte) (image.Image, bool, error) {
	if len(iccp) == 0 && (hasSRGB || len(gama) == 0 && len(chrm) == 0) {
		return img, true, ctx.Err()
	}
	var space *ColorSpace
	var intent Name
	var gammaOnly float64
	if len(iccp) != 0 {
		parsed, ok, err := pngICCColorSpace(ctx, iccp)
		if err != nil || !ok {
			return nil, false, err
		}
		space, intent = parsed, parsed.DefaultIntent()
	} else if len(chrm) != 0 {
		parsed, ok := pngCalRGBColorSpace(gama, chrm)
		if !ok {
			return nil, false, ctx.Err()
		}
		space, intent = parsed, "RelativeColorimetric"
	} else if len(gama) == 4 {
		raw := binary.BigEndian.Uint32(gama)
		if raw == 0 {
			return nil, false, ctx.Err()
		}
		if raw >= 44955 && raw <= 45955 {
			return img, true, ctx.Err()
		}
		gammaOnly = 100000.0 / float64(raw)
	} else {
		return nil, false, ctx.Err()
	}
	bounds := img.Bounds()
	if space != nil && space.Model == "DeviceGray" {
		dst := image.NewGray(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
		var cache [256]uint8
		var cached [256]bool
		for y := 0; y < bounds.Dy(); y++ {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			for x := 0; x < bounds.Dx(); x++ {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, false, err
					}
				}
				c := imageNRGBA64At(img, bounds.Min.X+x, bounds.Min.Y+y)
				if c.R%257 == 0 && cached[c.R>>8] {
					dst.Pix[y*dst.Stride+x] = cache[c.R>>8]
					continue
				}
				rgb, err := space.SRGB([]float64{float64(c.R) / 65535}, intent)
				if err != nil {
					return nil, false, ctx.Err()
				}
				v := uint8(math.Round(math.Max(0, math.Min(1, rgb[0])) * 255))
				if c.R%257 == 0 {
					cache[c.R>>8], cached[c.R>>8] = v, true
				}
				dst.Pix[y*dst.Stride+x] = v
			}
		}
		return dst, true, ctx.Err()
	}
	if space != nil && space.Model != "DeviceRGB" {
		return nil, false, ctx.Err()
	}
	var gammaLUT [256]uint8
	if gammaOnly > 0 {
		for i := range gammaLUT {
			gammaLUT[i] = uint8(srgbComponent(math.Pow(float64(i)/255, gammaOnly)) >> 8)
		}
	}
	_, isGray := img.(*image.Gray)
	_, isGray16 := img.(*image.Gray16)
	if (isGray || isGray16) && gammaOnly > 0 {
		dst := image.NewGray(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
		for y := 0; y < bounds.Dy(); y++ {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			for x := 0; x < bounds.Dx(); x++ {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return nil, false, err
					}
				}
				c := imageNRGBA64At(img, bounds.Min.X+x, bounds.Min.Y+y)
				if isGray {
					dst.Pix[y*dst.Stride+x] = gammaLUT[c.R>>8]
				} else {
					dst.Pix[y*dst.Stride+x] = uint8(srgbComponent(math.Pow(float64(c.R)/65535, gammaOnly)) >> 8)
				}
			}
		}
		return dst, true, ctx.Err()
	}
	dst := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	var prev color.NRGBA64
	var prevRGB color.RGBA
	hasPrev := false
	for y := 0; y < bounds.Dy(); y++ {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		for x := 0; x < bounds.Dx(); x++ {
			if x&4095 == 4095 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			c := imageNRGBA64At(img, bounds.Min.X+x, bounds.Min.Y+y)
			if hasPrev && c == prev {
				dst.SetRGBA(x, y, prevRGB)
				continue
			}
			var out color.RGBA
			if gammaOnly > 0 {
				if c.R>>8 == c.R&0xff && c.G>>8 == c.G&0xff && c.B>>8 == c.B&0xff {
					out = color.RGBA{
						R: gammaLUT[c.R>>8],
						G: gammaLUT[c.G>>8],
						B: gammaLUT[c.B>>8],
						A: 255,
					}
				} else {
					out = color.RGBA{
						R: uint8(srgbComponent(math.Pow(float64(c.R)/65535, gammaOnly)) >> 8),
						G: uint8(srgbComponent(math.Pow(float64(c.G)/65535, gammaOnly)) >> 8),
						B: uint8(srgbComponent(math.Pow(float64(c.B)/65535, gammaOnly)) >> 8),
						A: 255,
					}
				}
			} else {
				rgb, err := space.SRGB([]float64{float64(c.R) / 65535, float64(c.G) / 65535, float64(c.B) / 65535}, intent)
				if err != nil {
					return nil, false, ctx.Err()
				}
				out = color.RGBA{
					R: uint8(math.Round(math.Max(0, math.Min(1, rgb[0])) * 255)),
					G: uint8(math.Round(math.Max(0, math.Min(1, rgb[1])) * 255)),
					B: uint8(math.Round(math.Max(0, math.Min(1, rgb[2])) * 255)),
					A: 255,
				}
			}
			prev, prevRGB, hasPrev = c, out, true
			dst.SetRGBA(x, y, out)
		}
	}
	return dst, true, ctx.Err()
}

// pngICCColorSpace 解压并解析PNG的iCCP色彩配置文件
// 入参: ctx 取消上下文, payload iCCP块载荷
// 返回: *ColorSpace 色彩空间, bool 是否解析有效, error 取消错误
func pngICCColorSpace(ctx context.Context, payload []byte) (*ColorSpace, bool, error) {
	sep := bytes.IndexByte(payload, 0)
	if sep < 1 || sep > 79 || sep+2 >= len(payload) || payload[sep+1] != 0 {
		return nil, false, ctx.Err()
	}
	br := acquireBytesReader(payload[sep+2:])
	reader, err := acquireZlibReader(br)
	if err != nil {
		releaseBytesReader(br)
		return nil, false, ctx.Err()
	}
	profile, err := readAllEstimated(io.LimitReader(&contextInput{ctx: ctx, reader: reader}, 16<<20+1), estimateFlateCapacity(len(payload)-sep-2, 16<<20))
	closeErr := reader.Close()
	releaseZlibReader(reader)
	releaseBytesReader(br)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if err != nil || closeErr != nil || len(profile) > 16<<20 {
		return nil, false, nil
	}
	space, err := NewICCColorSpace(profile)
	if err != nil {
		return nil, false, nil
	}
	return space, true, nil
}

// pngCalRGBColorSpace 由PNG的cHRM与gAMA块构造CalRGB色彩空间
// 入参: gama 可选gAMA块载荷, chrm cHRM块载荷
// 返回: *ColorSpace 校准RGB空间, bool 参数是否有效
func pngCalRGBColorSpace(gama, chrm []byte) (*ColorSpace, bool) {
	if len(chrm) != 32 {
		return nil, false
	}
	decodeGamma := 2.2
	if len(gama) == 4 {
		raw := binary.BigEndian.Uint32(gama)
		if raw == 0 {
			return nil, false
		}
		decodeGamma = 100000.0 / float64(raw)
	}
	var vals [8]float64
	for i := range vals {
		vals[i] = float64(binary.BigEndian.Uint32(chrm[i*4:])) / 100000.0
	}
	wx, wy, rx, ry, gx, gy, bx, by := vals[0], vals[1], vals[2], vals[3], vals[4], vals[5], vals[6], vals[7]
	if wy <= 0 || ry <= 0 || gy <= 0 || by <= 0 {
		return nil, false
	}
	xw, zw := wx/wy, (1-wx-wy)/wy
	xr, zr := rx/ry, (1-rx-ry)/ry
	xg, zg := gx/gy, (1-gx-gy)/gy
	xb, zb := bx/by, (1-bx-by)/by
	det := xr*(zb-zg) + xg*(zr-zb) + xb*(zg-zr)
	if det == 0 || math.IsNaN(det) || math.IsInf(det, 0) {
		return nil, false
	}
	sr := (xw*(zb-zg) + xg*(zw-zb) + xb*(zg-zw)) / det
	sg := (xr*(zb-zw) + xw*(zr-zb) + xb*(zw-zr)) / det
	sb := (xr*(zw-zg) + xg*(zr-zw) + xw*(zg-zr)) / det
	if sr <= 0 || sg <= 0 || sb <= 0 {
		return nil, false
	}
	space, err := NewCalRGBColorSpace(
		[3]float64{xw, 1, zw},
		[3]float64{0, 0, 0},
		[3]float64{decodeGamma, decodeGamma, decodeGamma},
		[9]float64{sr * xr, sr, sr * zr, sg * xg, sg, sg * zg, sb * xb, sb, sb * zb},
	)
	if err != nil {
		return nil, false
	}
	return space, true
}

// assembleLossyPNGChunks 按PNG标准块顺序合并新图像数据与原安全辅助块，同步缩放pHYs和eXIf
// 入参: ctx 取消上下文, data 原PNG, chunks 原PNG块, candidate 新编码PNG, limit 目标体积上限
// 返回: []byte 合并后的PNG或空值, error 取消错误
func assembleLossyPNGChunks(ctx context.Context, data []byte, chunks []pngOptimizationChunk, candidate []byte, limit int) ([]byte, error) {
	if len(candidate) < 33 {
		return nil, ctx.Err()
	}
	header := candidate[8:33]
	before := image.Pt(int(binary.BigEndian.Uint32(data[16:])), int(binary.BigEndian.Uint32(data[20:])))
	after := image.Pt(int(binary.BigEndian.Uint32(header[8:])), int(binary.BigEndian.Uint32(header[12:])))
	var newPLTE, newTRNS []byte
	var newIDAT [][]byte
	for pos := 33; pos < len(candidate); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(candidate)-pos < 12 {
			return nil, nil
		}
		n := int(binary.BigEndian.Uint32(candidate[pos:]))
		if n < 0 || pos+12+n > len(candidate) {
			return nil, nil
		}
		raw := candidate[pos : pos+12+n]
		switch string(raw[4:8]) {
		case "PLTE":
			newPLTE = raw
		case "tRNS":
			newTRNS = raw
		case "IDAT":
			newIDAT = append(newIDAT, raw[8:8+n])
		}
		pos += 12 + n
	}
	if len(newIDAT) == 0 {
		return nil, ctx.Err()
	}
	sameFormat := header[16] == data[24] && header[17] == data[25] && newPLTE == nil
	var beforePLTE, afterPLTE, afterIDAT [][]byte
	for _, c := range chunks {
		switch c.kind {
		case "cHRM", "gAMA", "iCCP", "sRGB", "cICP", "mDCV", "cLLI":
			beforePLTE = append(beforePLTE, c.data)
		case "pHYs":
			chunk, ok := resizePNGPhysical(c.data, before, after)
			if !ok {
				return nil, ctx.Err()
			}
			beforePLTE = append(beforePLTE, chunk)
		case "bKGD":
			if sameFormat {
				afterPLTE = append(afterPLTE, c.data)
			}
		case "eXIf":
			if before == after {
				afterIDAT = append(afterIDAT, c.data)
			} else {
				updated, ok := baseimage.ResizeExifGeometry(ctx, c.data[8:len(c.data)-4], before, after)
				if !ok {
					return nil, ctx.Err()
				}
				var buf bytes.Buffer
				_ = writePNGChunk(&buf, "eXIf", updated)
				afterIDAT = append(afterIDAT, buf.Bytes())
			}
		case "tEXt", "zTXt", "iTXt", "tIME":
			afterIDAT = append(afterIDAT, c.data)
		}
	}
	var out bytes.Buffer
	buf := &optimizationBuffer{buffer: &out, limit: min(limit-1, optimizationBufferLimit)}
	writeRaw := func(raw []byte) bool {
		_, err := buf.Write(raw)
		return err == nil
	}
	if !writeRaw(data[:8]) || !writeRaw(header) {
		return nil, ctx.Err()
	}
	for _, raw := range beforePLTE {
		if !writeRaw(raw) {
			return nil, ctx.Err()
		}
	}
	if newPLTE != nil && !writeRaw(newPLTE) {
		return nil, ctx.Err()
	}
	if newTRNS != nil && !writeRaw(newTRNS) {
		return nil, ctx.Err()
	}
	for _, raw := range afterPLTE {
		if !writeRaw(raw) {
			return nil, ctx.Err()
		}
	}
	if err := writePNGChunk(buf, "IDAT", newIDAT...); err != nil {
		return nil, ctx.Err()
	}
	for _, raw := range afterIDAT {
		if !writeRaw(raw) {
			return nil, ctx.Err()
		}
	}
	if err := writePNGChunk(buf, "IEND", nil); err != nil {
		return nil, ctx.Err()
	}
	return out.Bytes(), ctx.Err()
}

// reusePNGImageData 逐块核对过滤后的扫描行，复用完全相同的已压缩图像流
// 入参: ctx 取消上下文, original 原始PNG块, candidate 已生成的PNG候选
// 返回: [][]byte 可复用的IDAT片段，不一致时为空, error 读取或取消错误
func reusePNGImageData(ctx context.Context, original []pngOptimizationChunk, candidate []byte) ([][]byte, error) {
	var chunks []pngOptimizationChunk
	var parts [][]byte
	for pos := 8; pos < len(candidate); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(candidate)-pos < 12 {
			return nil, fmt.Errorf("truncated PNG chunk")
		}
		size := uint64(binary.BigEndian.Uint32(candidate[pos:]))
		if size > uint64(len(candidate)-pos-12) {
			return nil, fmt.Errorf("invalid PNG length")
		}
		raw := candidate[pos : pos+12+int(size)]
		if string(raw[4:8]) == "IDAT" {
			chunks = append(chunks, pngOptimizationChunk{kind: "IDAT", data: raw})
			parts = append(parts, raw[8:len(raw)-4])
		}
		pos += len(raw)
	}
	left, err := acquireZlibReader(&contextInput{ctx: ctx, reader: &pngIDATReader{chunks: original}})
	if err != nil {
		return nil, err
	}
	defer func() {
		left.Close()
		releaseZlibReader(left)
	}()
	right, err := acquireZlibReader(&contextInput{ctx: ctx, reader: &pngIDATReader{chunks: chunks}})
	if err != nil {
		return nil, err
	}
	defer func() {
		right.Close()
		releaseZlibReader(right)
	}()
	a, b := make([]byte, 32<<10), make([]byte, 32<<10)
	for total := 0; total <= 512<<20; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, leftErr := io.ReadFull(left, a)
		m, rightErr := io.ReadFull(right, b)
		if leftErr != nil && leftErr != io.EOF && leftErr != io.ErrUnexpectedEOF {
			return nil, leftErr
		}
		if rightErr != nil && rightErr != io.EOF && rightErr != io.ErrUnexpectedEOF {
			return nil, rightErr
		}
		if n != m || !bytes.Equal(a[:n], b[:m]) {
			return nil, nil
		}
		total += n
		if leftErr != nil || rightErr != nil {
			if leftErr == rightErr && total <= 512<<20 {
				return parts, nil
			}
			return nil, nil
		}
	}
	return nil, nil
}

// writePNGChunk 将分段数据写为一个带校验的PNG块，不复制合并数据
// 入参: w 输出流, kind 块类型, data 按序排列的块内容片段
// 返回: error 写入错误
func writePNGChunk(w io.Writer, kind string, data ...[]byte) error {
	var length uint64
	for _, part := range data {
		length += uint64(len(part))
		if length > 1<<31-1 {
			return fmt.Errorf("invalid PNG chunk length")
		}
	}
	var header [8]byte
	binary.BigEndian.PutUint32(header[:4], uint32(length))
	copy(header[4:], kind)
	hash := crc32.Update(0, crc32.IEEETable, header[4:])
	for _, part := range data {
		hash = crc32.Update(hash, crc32.IEEETable, part)
	}
	var checksum [4]byte
	binary.BigEndian.PutUint32(checksum[:], hash)
	write := func(part []byte) error {
		n, err := w.Write(part)
		if err != nil {
			return err
		}
		if n != len(part) {
			return io.ErrShortWrite
		}
		return nil
	}
	if err := write(header[:]); err != nil {
		return err
	}
	for _, part := range data {
		if err := write(part); err != nil {
			return err
		}
	}
	return write(checksum[:])
}

// OptimizeJPEG 在不改变量化、尺寸与元数据下优化单扫描顺序霍夫曼JPEG熵编码（其余或无收益返回原数据），结果可能共享输入内存须只读，取消或损坏返回错误
// 入参: ctx 取消上下文, data JPEG原始数据
// 返回: []byte 优化数据, error 编码错误
func OptimizeJPEG(ctx context.Context, data []byte) ([]byte, error) {
	return baseimage.OptimizeJPEG(ctx, data)
}

// add 向栈上开放定址调色板表登记颜色，超过256种时置溢出标记并跳过后续插入
// 入参: c 8位非预乘颜色
func (t *pngPaletteTable) add(c color.NRGBA) {
	if t.count > 256 {
		return
	}
	key := packNRGBA(c)
	slot := (key * 2654435761) >> 23
	for {
		v := t.vals[slot]
		if v == 0 {
			if t.count == 256 {
				t.count = 257
				return
			}
			idx := t.count
			t.keys[slot] = key
			t.vals[slot] = uint16(idx + 1)
			t.colors[idx] = c
			t.count++
			return
		}
		if t.keys[slot] == key {
			return
		}
		slot = (slot + 1) & 511
	}
}

// lookup 在栈上开放定址表中查询颜色对应的调色板索引
// 入参: c 8位非预乘颜色
// 返回: uint8 调色板索引, bool 是否命中
func (t *pngPaletteTable) lookup(c color.NRGBA) (uint8, bool) {
	key := packNRGBA(c)
	slot := (key * 2654435761) >> 23
	for {
		v := t.vals[slot]
		if v == 0 {
			return 0, false
		}
		if t.keys[slot] == key {
			return uint8(v - 1), true
		}
		slot = (slot + 1) & 511
	}
}

// buildPalette 从栈上调色板表构造标准color.Palette切片
// 返回: color.Palette 颜色表
func (t *pngPaletteTable) buildPalette() color.Palette {
	p := make(color.Palette, t.count)
	for i := range t.count {
		p[i] = t.colors[i]
	}
	return p
}

// Get 优先复用本次优化的编码缓冲，未命中且图像宽度符合上限时从全局池获取
// 返回: *png.EncoderBuffer 可复用缓冲或空值
func (p *pngOptimizationBuffers) Get() *png.EncoderBuffer {
	if p.buffer != nil {
		buffer := p.buffer
		p.buffer = nil
		return buffer
	}
	if p.width <= pngBufferPoolMaxWidth {
		if v := pngEncoderBufferPool.Get(); v != nil {
			return v.(*png.EncoderBuffer)
		}
	}
	return nil
}

// Put 暂存本次优化的编码缓冲以供后续候选复用
// 入参: buffer 编码缓冲
func (p *pngOptimizationBuffers) Put(buffer *png.EncoderBuffer) {
	p.buffer = buffer
}

// release 在优化结束时将未超宽度的编码缓冲归还至全局池
func (p *pngOptimizationBuffers) release() {
	if p.buffer == nil {
		return
	}
	buf := p.buffer
	p.buffer = nil
	if p.width <= pngBufferPoolMaxWidth {
		pngEncoderBufferPool.Put(buf)
	}
}

// Write 写入受限缓冲区
// 入参: data 编码数据
// 返回: int 已写字节数, error 容量错误
func (b *optimizationBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.buffer.Len() {
		b.exceeded = true
		return 0, io.ErrShortBuffer
	}
	return b.buffer.Write(data)
}

// ColorModel 返回底层图像的颜色模型
// 返回: color.Model 颜色模型
func (j *jpegOriginImage) ColorModel() color.Model {
	return j.source.ColorModel()
}

// Bounds 返回平移至原点后的图像边界
// 返回: image.Rectangle 归一化边界
func (j *jpegOriginImage) Bounds() image.Rectangle {
	return j.bounds
}

// At 按原始坐标偏移读取像素颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 像素颜色
func (j *jpegOriginImage) At(x, y int) color.Color {
	return j.source.At(j.origin.X+x, j.origin.Y+y)
}

// RGBA64At 按原始坐标偏移读取十六位预乘颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 十六位预乘颜色
func (j *jpegOriginImage) RGBA64At(x, y int) color.RGBA64 {
	return imageRGBA64At(j.source, j.origin.X+x, j.origin.Y+y)
}

// Read 从游程流解码下一批字节并响应取消
// 入参: p 目标缓冲区
// 返回: int 写入字节数, error 结束、格式或取消错误
func (r *runLengthStreamReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.done {
		return 0, io.EOF
	}
	written := 0
	for written < len(p) {
		if r.checkpoint >= 4096 {
			r.checkpoint = 0
			if err := r.ctx.Err(); err != nil {
				return written, err
			}
		}
		if r.literal > 0 {
			n := min(r.literal, len(p)-written)
			copy(p[written:written+n], r.data[r.pos:r.pos+n])
			r.pos += n
			r.literal -= n
			written += n
			r.checkpoint += n
			continue
		}
		if r.repeat > 0 {
			n := min(r.repeat, len(p)-written)
			for i := 0; i < n; i++ {
				p[written+i] = r.value
			}
			r.repeat -= n
			written += n
			r.checkpoint += n
			continue
		}
		if r.pos >= len(r.data) {
			r.done = true
			if r.warning != nil {
				r.warning(Diagnostic{Offset: int64(len(r.data)), Message: "RunLength terminator missing; encoded stream boundary retained"})
				if written > 0 {
					return written, nil
				}
				return 0, io.EOF
			}
			return written, fmt.Errorf("missing RunLength terminator")
		}
		b := int(r.data[r.pos])
		r.pos++
		r.checkpoint++
		if b == 128 {
			r.done = true
			if written > 0 {
				return written, nil
			}
			return 0, io.EOF
		}
		if b < 128 {
			count := b + 1
			if count > len(r.data)-r.pos {
				r.done = true
				return written, io.ErrUnexpectedEOF
			}
			r.literal = count
		} else {
			if r.pos >= len(r.data) {
				r.done = true
				return written, io.ErrUnexpectedEOF
			}
			r.repeat = 257 - b
			r.value = r.data[r.pos]
			r.pos++
		}
	}
	return written, nil
}

// downsampleRawStreamContext 对常见单层通用流执行流式逐行盒式降采样，不分配全尺寸原始样本缓冲
// 入参: ctx 取消上下文, filters 生效过滤器, parameters 对应参数, target 目标尺寸, maxBytes 流解压字节上限
// 返回: image.Image 降采样图像, bool 是否已由流式路径处理, error 解码、超限或取消错误
func (i *Image) downsampleRawStreamContext(ctx context.Context, filters, parameters Array, target image.Point, maxBytes int64) (image.Image, bool, error) {
	if target.X <= 0 || target.Y <= 0 {
		return nil, false, nil
	}
	target = boundedSampleSize(i.Width, i.Height, target)
	if target.X >= i.Width && target.Y >= i.Height {
		return nil, false, nil
	}
	components, err := i.rawSampleComponents()
	if err != nil {
		return nil, false, err
	}
	stride, _, err := imageSampleSize(i.Width, i.Height, components, i.BitsPerComponent)
	if err != nil {
		return nil, false, err
	}
	filterName := Name("")
	var filterParams Dictionary
	if len(filters) == 1 {
		filterName = filters[0].(Name)
		filterParams, _ = parameters[0].(Dictionary)
	} else if len(filters) > 1 {
		return nil, false, nil
	}
	streamMax, _ := effectiveStreamLimits(i.reader, i.Stream)
	if maxBytes <= 0 || streamMax > 0 && streamMax < maxBytes {
		maxBytes = streamMax
	}
	declaredBytes := int64(stride) * int64(i.Height)
	var reader io.Reader
	var flateCloser *gfxZlibReader
	var flateBytes *bytes.Reader
	var brotliReader *brotli.Reader
	var limited *io.LimitedReader
	flateClosed := false
	isFlate := false
	isBrotli := false
	brotliFailed := true
	brotliLargeWindow := false
	switch filterName {
	case "", "Crypt":
		if filterName == "Crypt" && filterParams["Name"] != nil && filterParams["Name"] != Name("Identity") {
			return nil, false, &UnsupportedError{Feature: "stream crypt filter"}
		}
		if maxBytes > 0 && (declaredBytes > maxBytes || int64(len(i.Stream.Data)) > maxBytes) {
			return nil, true, ErrStreamLimitExceeded
		}
		reader = bytes.NewReader(i.Stream.Data)
	case "FlateDecode":
		predictor, err := integerDefault(filterParams, "Predictor", 1)
		if err != nil || predictor != 1 {
			return nil, false, nil
		}
		if maxBytes > 0 && declaredBytes > maxBytes {
			return nil, true, ErrStreamLimitExceeded
		}
		flateBytes = acquireBytesReader(i.Stream.Data)
		flateCloser, err = acquireZlibReader(flateBytes)
		if err != nil {
			releaseBytesReader(flateBytes)
			return nil, false, nil
		}
		defer func() {
			if !flateClosed {
				_ = flateCloser.Close()
			}
			releaseZlibReader(flateCloser)
			releaseBytesReader(flateBytes)
		}()
		reader = &contextInput{ctx: ctx, reader: flateCloser}
		isFlate = true
	case "BrotliDecode":
		predictor, err := integerDefault(filterParams, "Predictor", 1)
		if err != nil || predictor != 1 {
			return nil, false, nil
		}
		if maxBytes > 0 && declaredBytes > maxBytes {
			return nil, true, ErrStreamLimitExceeded
		}
		brotliInput, largeWindow, err := checkBrotliLimits(ctx, i.Stream.Data, maxBytes)
		if err != nil {
			return nil, true, err
		}
		brotliLargeWindow = largeWindow
		brotliReader = acquireBrotliReaderWith(&contextInput{ctx: ctx, reader: brotliInput}, brotliLargeWindow)
		reader = &contextInput{ctx: ctx, reader: brotliReader}
		isBrotli = true
	case "RunLengthDecode":
		if maxBytes > 0 && declaredBytes > maxBytes {
			return nil, true, ErrStreamLimitExceeded
		}
		reader = &runLengthStreamReader{ctx: ctx, data: i.Stream.Data, warning: i.Warning}
	default:
		return nil, false, nil
	}
	if maxBytes > 0 && maxBytes < math.MaxInt64 {
		limited = &io.LimitedReader{R: reader, N: maxBytes + 1}
		reader = limited
	}
	if isBrotli {
		defer func() {
			decodedBytes := declaredBytes
			if limited != nil {
				decodedBytes = maxBytes + 1 - limited.N
			}
			releaseBrotliReaderWith(brotliReader, decodedBytes, brotliFailed, brotliLargeWindow)
		}()
	}
	result, trailingErr, err := i.downsampleRawReaderContext(ctx, reader, components, stride, target, isFlate || isBrotli, maxBytes)
	if canceled := ctx.Err(); canceled != nil {
		return nil, true, canceled
	}
	if limited != nil && limited.N == 0 {
		return nil, true, ErrStreamLimitExceeded
	}
	if err != nil {
		return nil, true, err
	}
	var excessBytes int64
	if trailingErr == nil {
		excessBytes, trailingErr = checkStreamTrailingSamples(ctx, reader, i.Warning, i.Width, i.Height, limited)
	}
	if limited != nil && limited.N == 0 {
		return nil, true, ErrStreamLimitExceeded
	}
	if isFlate {
		closeErr := flateCloser.Close()
		flateClosed = true
		if trailingErr == nil {
			trailingErr = closeErr
		}
		if trailingErr != nil && i.Warning != nil && ctx.Err() == nil && (errors.Is(trailingErr, zlib.ErrChecksum) || trailingErr == io.ErrUnexpectedEOF && completeFlatePayload(ctx, i.Stream.Data, declaredBytes+excessBytes)) {
			message := "Flate checksum truncated; complete compressed data retained"
			if errors.Is(trailingErr, zlib.ErrChecksum) {
				message = "Flate checksum mismatch; complete compressed data retained"
			}
			i.Warning(Diagnostic{Message: message})
			trailingErr = nil
		}
	}
	if isBrotli && trailingErr != nil && i.Warning != nil && ctx.Err() == nil && trailingErr.Error() == "brotli: excessive input" {
		i.Warning(Diagnostic{Message: "Brotli stream has trailing bytes; complete compressed data retained"})
		trailingErr = nil
	}
	if trailingErr != nil {
		return nil, true, trailingErr
	}
	brotliFailed = false
	return result, true, ctx.Err()
}

// downsampleRawReaderContext 按目标网格逐行读取原始样本并做盒式区域平均
// 入参: ctx 取消上下文, reader 原始样本流, components 分量数, stride 源行字节数, target 目标尺寸, allowChecksum 是否延迟处理末行校验和错误, maxBytes 流解压字节上限
// 返回: image.Image 降采样样本图, error 末行校验和延迟错误, error 解码、内存、超限或取消错误
func (i *Image) downsampleRawReaderContext(ctx context.Context, reader io.Reader, components, stride int, target image.Point, allowChecksum bool, maxBytes int64) (image.Image, error, error) {
	srcW, srcH := i.Width, i.Height
	target = boundedSampleSize(srcW, srcH, target)
	dstW, dstH := target.X, target.Y
	depth := i.BitsPerComponent
	if _, _, err := imageCompositeBufferSize(dstW, components, 8, maxBytes); err != nil {
		return nil, nil, err
	}
	var outGray *image.Gray
	var outGray16 *image.Gray16
	var outNRGBA *image.NRGBA
	var outNRGBA64 *image.NRGBA64
	var outCMYK *packedCMYKImage
	var outDeviceN *packedDeviceNImage
	rect := image.Rect(0, 0, dstW, dstH)
	switch {
	case components == 1 && depth <= 8:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 1, maxBytes); err != nil {
			return nil, nil, err
		}
		outGray = image.NewGray(rect)
	case components == 1 && depth == 16:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 2, maxBytes); err != nil {
			return nil, nil, err
		}
		outGray16 = image.NewGray16(rect)
	case components == 3 && depth == 8:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 4, maxBytes); err != nil {
			return nil, nil, err
		}
		outNRGBA = image.NewNRGBA(rect)
	case components == 2 || components == 3:
		if _, _, err := imageCompositeBufferSize(dstW, dstH, 8, maxBytes); err != nil {
			return nil, nil, err
		}
		outNRGBA64 = image.NewNRGBA64(rect)
	case components == 4:
		outDepth := 16
		pixelBytes := 8
		if depth == 8 {
			outDepth = 8
			pixelBytes = 4
		}
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, pixelBytes, maxBytes)
		if err != nil {
			return nil, nil, err
		}
		outCMYK = &packedCMYKImage{data: make([]byte, outBytes), rect: rect, stride: outStride, depth: outDepth}
	default:
		if components <= 0 || components > int(^uint(0)>>1)/2 {
			return nil, nil, fmt.Errorf("image sample size exceeds platform buffer range")
		}
		outStride, outBytes, err := imageCompositeBufferSize(dstW, dstH, components*2, maxBytes)
		if err != nil {
			return nil, nil, err
		}
		outDeviceN = &packedDeviceNImage{data: make([]byte, outBytes), rect: rect, stride: outStride, depth: 16, channels: components}
	}
	xStarts := downsampleBounds(srcW, dstW)
	line := make([]byte, stride)
	acc := make([]uint64, dstW*components)
	maximum := uint64(1)<<depth - 1
	scale16 := uint64(65535) / maximum
	var trailingErr error
	for dy := 0; dy < dstH; dy++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		y0 := int(int64(dy) * int64(srcH) / int64(dstH))
		y1 := int(int64(dy+1) * int64(srcH) / int64(dstH))
		clear(acc)
		for sy := y0; sy < y1; sy++ {
			if sy&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
			}
			err := readSampleRow(reader, line, allowChecksum && sy == srcH-1)
			if err != nil {
				if allowChecksum && sy == srcH-1 && (errors.Is(err, zlib.ErrChecksum) || err == io.ErrUnexpectedEOF || err.Error() == "brotli: excessive input") {
					trailingErr = err
				} else {
					return nil, nil, err
				}
			}
			switch {
			case components == 1 && depth == 1:
				for dx := 0; dx < dstW; dx++ {
					acc[dx] += countBitsRange(line, xStarts[dx], xStarts[dx+1])
				}
			case components == 1 && depth == 8:
				for dx := 0; dx < dstW; dx++ {
					var sum uint64
					for _, v := range line[xStarts[dx]:xStarts[dx+1]] {
						sum += uint64(v)
					}
					acc[dx] += sum
				}
			case components == 3 && depth == 8:
				for dx := 0; dx < dstW; dx++ {
					var r, g, b uint64
					seg := line[xStarts[dx]*3 : xStarts[dx+1]*3]
					for pos := 0; pos < len(seg); pos += 3 {
						r += uint64(seg[pos])
						g += uint64(seg[pos+1])
						b += uint64(seg[pos+2])
					}
					base := dx * 3
					acc[base] += r
					acc[base+1] += g
					acc[base+2] += b
				}
			case components == 1 && depth == 16:
				for dx := 0; dx < dstW; dx++ {
					var sum uint64
					for sx := xStarts[dx]; sx < xStarts[dx+1]; sx++ {
						sum += uint64(binary.BigEndian.Uint16(line[sx*2:]))
					}
					acc[dx] += sum
				}
			default:
				for dx := 0; dx < dstW; dx++ {
					base := dx * components
					for sx := xStarts[dx]; sx < xStarts[dx+1]; sx++ {
						offset := int64(sx) * int64(components)
						for c := 0; c < components; c++ {
							acc[base+c] += uint64(packedSample(line, offset+int64(c), depth))
						}
					}
				}
			}
		}
		rowsCount := uint64(y1 - y0)
		switch {
		case outGray != nil:
			row := outGray.Pix[dy*outGray.Stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				if depth == 8 {
					row[dx] = uint8((acc[dx] + count/2) / count)
				} else {
					denom := count * maximum
					row[dx] = uint8((acc[dx]*255 + denom/2) / denom)
				}
			}
		case outGray16 != nil:
			row := outGray16.Pix[dy*outGray16.Stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				binary.BigEndian.PutUint16(row[dx*2:], uint16((acc[dx]+count/2)/count))
			}
		case outNRGBA != nil:
			row := outNRGBA.Pix[dy*outNRGBA.Stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				base := dx * 3
				row[dx*4] = uint8((acc[base] + count/2) / count)
				row[dx*4+1] = uint8((acc[base+1] + count/2) / count)
				row[dx*4+2] = uint8((acc[base+2] + count/2) / count)
				row[dx*4+3] = 255
			}
		case outNRGBA64 != nil:
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				base := dx * components
				var vals [3]uint16
				for c := 0; c < components; c++ {
					vals[c] = uint16((acc[base+c]*scale16 + count/2) / count)
				}
				outNRGBA64.SetNRGBA64(dx, dy, color.NRGBA64{R: vals[0], G: vals[1], B: vals[2], A: 65535})
			}
		case outCMYK != nil:
			row := outCMYK.data[dy*outCMYK.stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				base := dx * 4
				if outCMYK.depth == 8 {
					for c := 0; c < 4; c++ {
						row[dx*4+c] = uint8((acc[base+c] + count/2) / count)
					}
				} else {
					for c := 0; c < 4; c++ {
						binary.BigEndian.PutUint16(row[dx*8+c*2:], uint16((acc[base+c]*scale16+count/2)/count))
					}
				}
			}
		case outDeviceN != nil:
			row := outDeviceN.data[dy*outDeviceN.stride:]
			for dx := 0; dx < dstW; dx++ {
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				base := dx * components
				for c := 0; c < components; c++ {
					binary.BigEndian.PutUint16(row[(dx*components+c)*2:], uint16((acc[base+c]*scale16+count/2)/count))
				}
			}
		}
	}
	switch {
	case outGray != nil:
		return outGray, trailingErr, nil
	case outGray16 != nil:
		return outGray16, trailingErr, nil
	case outNRGBA != nil:
		return outNRGBA, trailingErr, nil
	case outNRGBA64 != nil:
		return outNRGBA64, trailingErr, nil
	case outCMYK != nil:
		return outCMYK, trailingErr, nil
	default:
		return outDeviceN, trailingErr, nil
	}
}

// ColorModel 返回非预乘颜色模型
// 返回: color.Model 颜色模型
func (s *packedCMYKAImage) ColorModel() color.Model { return color.NRGBA64Model }

// Bounds 返回带透明度的四色图像边界
// 返回: image.Rectangle 图像边界
func (s *packedCMYKAImage) Bounds() image.Rectangle { return s.rect }

// At 读取十六位四色分量及独立透明度，边界外返回零值样本
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 四色透明样本
func (s *packedCMYKAImage) At(x, y int) color.Color {
	if !image.Pt(x, y).In(s.rect) {
		return jpxSample{}
	}
	return s.sample(x, y)
}

// sample 读取已校验边界内的四色分量及独立透明度
// 入参: x 横向坐标, y 纵向坐标
// 返回: jpxSample 四色透明样本
func (s *packedCMYKAImage) sample(x, y int) jpxSample {
	off := (y-s.rect.Min.Y)*s.stride + (x-s.rect.Min.X)*10
	return jpxSample{
		values: cmykSample{
			binary.BigEndian.Uint16(s.data[off:]),
			binary.BigEndian.Uint16(s.data[off+2:]),
			binary.BigEndian.Uint16(s.data[off+4:]),
			binary.BigEndian.Uint16(s.data[off+6:]),
		},
		alpha: binary.BigEndian.Uint16(s.data[off+8:]),
		cmyk:  true,
	}
}

// ColorModel 返回非预乘颜色模型
// 返回: color.Model 颜色模型
func (s *packedDeviceNAImage) ColorModel() color.Model { return color.NRGBA64Model }

// Bounds 返回带透明度的专色图像边界
// 返回: image.Rectangle 图像边界
func (s *packedDeviceNAImage) Bounds() image.Rectangle { return s.rect }

// At 读取带独立透明度的专色样本，边界外返回透明色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 专色透明样本
func (s *packedDeviceNAImage) At(x, y int) color.Color {
	if !image.Pt(x, y).In(s.rect) {
		return color.NRGBA64{}
	}
	return packedDeviceNASample{source: s, x: x, y: y}
}

// component 读取指定通道的十六位专色或透明度样本
// 入参: channel 通道索引
// 返回: uint16 样本值
func (s packedDeviceNASample) component(channel int) uint16 {
	off := (s.y-s.source.rect.Min.Y)*s.source.stride + ((s.x-s.source.rect.Min.X)*(s.source.channels+1)+channel)*2
	return binary.BigEndian.Uint16(s.source.data[off:])
}

// RGBA 返回前三个专色分量的预乘预览及独立透明度
// 返回: uint32 红、绿、蓝及透明度
func (s packedDeviceNASample) RGBA() (uint32, uint32, uint32, uint32) {
	alpha := uint32(s.component(s.source.channels))
	return uint32(s.component(0)) * alpha / 65535, uint32(s.component(1)) * alpha / 65535, uint32(s.component(2)) * alpha / 65535, alpha
}

// readRow 批量读取并归一化指定源行的16位样本切片，相邻重复采样行直接复用缓存
// 入参: y 源行纵坐标
// 返回: []uint16 长度为源宽度的16位归一化样本行, error 读取错误
func (p *jpxPlaneSampler) readRow(y int) ([]uint16, error) {
	py := y
	if p.yStep != 1 {
		py = int((int64(y)+p.y0)/p.yStep - p.yBase)
	}
	py = min(p.bounds.Dy()-1, max(0, py))
	if py == p.lastPY {
		return p.row16, nil
	}
	if p.lut16 != nil {
		if _, err := p.plane.ReadRowUint8(p.rawBuf8, p.bounds.Min.Y+py); err != nil {
			return nil, err
		}
		src := p.rawBuf8[p.firstX : p.firstX+p.span]
		lut := p.lut16
		if p.xMap != nil {
			for sx, idx := range p.xMap {
				p.row16[sx] = lut[src[idx]]
			}
		} else {
			for i, v := range src {
				p.row16[i] = lut[v]
			}
		}
		p.lastPY = py
		return p.row16, nil
	}
	if err := p.plane.ReadSamples(p.rawBuf, p.bounds.Min.X+p.firstX, p.bounds.Min.Y+py); err != nil {
		return nil, err
	}
	dst := p.row16
	if p.xMap != nil {
		dst = p.valBuf
	}
	bias, maximum := p.bias, p.maximum
	if p.palette != nil {
		pal := p.palette
		maxIdx := uint64(len(pal) - 1)
		for i, v := range p.rawBuf {
			raw := v + bias
			if raw < 0 {
				raw = 0
			}
			dst[i] = pal[min(uint64(raw), maxIdx)]
		}
	} else {
		switch p.prec {
		case 1:
			for i, v := range p.rawBuf {
				raw := v + bias
				if raw <= 0 {
					dst[i] = 0
				} else {
					dst[i] = 65535
				}
			}
		case 2:
			for i, v := range p.rawBuf {
				raw := v + bias
				if raw <= 0 {
					dst[i] = 0
				} else {
					dst[i] = uint16(min(uint64(raw), 3) * 21845)
				}
			}
		case 4:
			for i, v := range p.rawBuf {
				raw := v + bias
				if raw <= 0 {
					dst[i] = 0
				} else {
					dst[i] = uint16(min(uint64(raw), 15) * 4369)
				}
			}
		case 8:
			for i, v := range p.rawBuf {
				raw := v + bias
				if raw <= 0 {
					dst[i] = 0
				} else {
					dst[i] = uint16(min(uint64(raw), 255) * 257)
				}
			}
		case 16:
			for i, v := range p.rawBuf {
				raw := v + bias
				if raw <= 0 {
					dst[i] = 0
				} else {
					dst[i] = uint16(min(uint64(raw), 65535))
				}
			}
		default:
			half := maximum / 2
			for i, v := range p.rawBuf {
				raw := v + bias
				if raw <= 0 {
					dst[i] = 0
				} else {
					dst[i] = uint16((min(uint64(raw), maximum)*65535 + half) / maximum)
				}
			}
		}
	}
	if p.xMap != nil {
		for sx, idx := range p.xMap {
			p.row16[sx] = dst[idx]
		}
	}
	p.lastPY = py
	return p.row16, nil
}

// Read 读取下一个非空IDAT片段
// 入参: data 读取缓冲
// 返回: int 读取字节数, error 流结束标记
func (r *pngIDATReader) Read(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	for r.index < len(r.chunks) {
		chunk := r.chunks[r.index]
		if chunk.kind != "IDAT" || r.offset >= len(chunk.data)-12 {
			r.index++
			r.offset = 0
			continue
		}
		n := copy(data, chunk.data[8+r.offset:len(chunk.data)-4])
		r.offset += n
		return n, nil
	}
	return 0, io.EOF
}
