// Copyright 2026 肖其顿 (XIAO QI DUN)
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
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"os"
	"runtime"
	"sort"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/j2kgo"
	baseimage "github.com/xiaoqidun/pdfgo/internal/base/image"
)

// jpxFullDecodeMemoryLimit 限制行输出模式下直走单次全图DecodeSize的安全内存上限
const jpxFullDecodeMemoryLimit uint64 = 64 << 20

// jpegRecoveryPixelLimit 限制异常JPEG恢复验证的像素预算，不按损坏帧头扩大分配
const jpegRecoveryPixelLimit = 128 << 20

// pngRowCacheLimit 限制单个重采样器的临时缓存，超限仍按原图像采样
const pngRowCacheLimit = 8 << 20

// jpxPrec8To16与jpxPrec8To8预计算1..8位无符号分量到16位和8位的精确归一化查表
var (
	jpxPrec8To16 = buildJPXPrec8To16()
	jpxPrec8To8  = buildJPXPrec8To8()
)

// jpxDecoderSlot 并发安全缓存同一JPX码流的已解析解码器与无损检测结果，消除双重NewDecoder
type jpxDecoderSlot struct {
	mu            sync.Mutex
	decoder       *j2kgo.Decoder
	stream        []byte
	maxBytes      int64
	workers       int
	losslessKnown bool
	lossless      bool
	maxBits       int
}

// jpegFrame 保存采样布局、分量标识与独立显示元数据状态
type jpegFrame struct {
	components      int
	width, height   int
	progressive     bool
	sampling        [4][2]int
	compIDs         [4]byte
	hasJFIF         bool
	adobe           byte
	hasAdobe        bool
	displayMetadata bool
}

// jpegCMYKImage 为超大CMYK图像提供零拷贝印刷色彩视图，避免超预算缓冲分配
type jpegCMYKImage struct {
	source *image.CMYK
	origin image.Point
	bounds image.Rectangle
}

// jpxSample 保存JPEG2000颜色分量与独立透明度
type jpxSample struct {
	values cmykSample
	alpha  uint16
	cmyk   bool
}

// jpxMapping 保存容器输出通道到码流分量或调色板列的映射
type jpxMapping struct {
	component int
	precision int
	palette   []uint16
}

// jpxPlaneMeta 缓存JPEG2000原始分量的规格、完整边界与采样坐标偏移
type jpxPlaneMeta struct {
	spec   j2kgo.ComponentInfo
	bounds image.Rectangle
	xStep  int64
	yStep  int64
	xBase  int64
	yBase  int64
	xLast  int64
	yLast  int64
}

// jpxChannelCache 缓存JPEG2000输出通道的平面映射、静态LUT与快速路径标记
type jpxChannelCache struct {
	comp    int
	palette []uint16
	useLUT8 bool
	lut8    *[256]byte
	lut16   *[256]uint16
	directX bool
	direct8 bool
	maxVal  uint32
	step16  uint32
}

// jpxYCCLUT 保存sYCC 8位色度到RGB的只读预计算色差系数表
type jpxYCCLUT struct {
	crR [256]float64
	cbG [256]float64
	crG [256]float64
	cbB [256]float64
}

// jpxRowScratch 保存单次行遍历局部复用的临时行缓冲与sYCC色度行缓存，禁止跨Goroutine共享
type jpxRowScratch struct {
	buf8       []byte
	buf16      []uint16
	tmp8       []byte
	yccValid8  [2]bool
	yccValid16 [2]bool
	yccLastY8  [2]int
	yccLastY16 [2]int
	yccRow8    [2][]byte
	yccRow16   [2][]uint16
}

// jpxSampleImage 保留原始分量平面，按通道定义和采样间隔读取
type jpxSampleImage struct {
	planes       []*j2kgo.Component
	channels     []int
	mapping      []jpxMapping
	alpha        int
	bounds       image.Rectangle
	x0, y0       int64
	cmyk         bool
	ycc          bool
	chroma       [2]float64
	rows         *jpxRowReader
	planeMeta    []jpxPlaneMeta
	chCache      []jpxChannelCache
	planeMetaBuf [4]jpxPlaneMeta
	chCacheBuf   [4]jpxChannelCache
	yccLUT       *jpxYCCLUT
}

// pngContextWriter 在分块写入前检查取消及短写
type pngContextWriter struct {
	ctx    context.Context
	writer io.Writer
}

// pngRowSampler 独立复用颜色及遮罩的重采样行，不展开整幅图像
type pngRowSampler struct {
	source image.Image
	device *deviceSampleImage
	colors *pngResampleRows
	mask   *pngResampleRows
}

// pngResampleRows 保存两行预乘样本及像素中心的横向映射
type pngResampleRows struct {
	resample *imageResample
	x        []pngSampleColumn
	rows     [2][]color.RGBA64
	y        [2]int
	valid    [2]bool
	weightY  float64
}

// pngSampleColumn 保存像素中心映射及相邻样本的插值比例
type pngSampleColumn struct {
	left   int
	right  int
	weight float64
}

// pngPrecisionImage 提供直接十六位采样，避免高精度调色板被量化为八位颜色
type pngPrecisionImage struct {
	image.Image
}

// JPEGFileOptions 配置原生JPEG直通提取选项
// AllowPositiveCMYK允许无Decode或显式正相[0 1 ...]的DeviceCMYK/4通道ICCBased图像直通原始DCT码流，开启后输出码流保持正相CMYK极性（与Adobe反相约定相反，调用方须按正相极性处理）
// AllowICCBased允许合规灰度/RGB/CMYK ICCBased色彩空间的JPEG图像直通原始DCT码流（拦截Lab、非默认Range与损坏ICC流）
// EmbedICC在ICCBased直通时将PDF的ICCBased配置以标准APP2 ICC_PROFILE分片注入输出JPEG
type JPEGFileOptions struct {
	AllowPositiveCMYK bool
	AllowICCBased     bool
	EmbedICC          bool
}

// pngEncodeLevelCtxKey 在Context中传递PNG流式编码压缩级别
type pngEncodeLevelCtxKey struct{}

// pngNormalizedPaletteImage 统一八位精确调色板为非预乘颜色，保留索引PNG编码路径
type pngNormalizedPaletteImage struct {
	image.PalettedImage
	palette color.Palette
}

// buildJPXPrec8To16 构建1..8位JPEG2000精度到16位无符号分量的静态查找表
// 返回: [9][256]uint16 精度查找表
func buildJPXPrec8To16() [9][256]uint16 {
	var t [9][256]uint16
	for prec := 1; prec <= 8; prec++ {
		maximum := uint32(1)<<prec - 1
		for v := range 256 {
			u := min(uint32(v), maximum)
			t[prec][v] = uint16((u*65535 + maximum/2) / maximum)
		}
	}
	return t
}

// buildJPXPrec8To8 构建1..8位JPEG2000精度到8位无符号分量的静态查找表
// 返回: [9][256]byte 精度查找表
func buildJPXPrec8To8() [9][256]byte {
	var t [9][256]byte
	for prec := 1; prec <= 8; prec++ {
		maximum := uint32(1)<<prec - 1
		for v := range 256 {
			u := min(uint32(v), maximum)
			s16 := (u*65535 + maximum/2) / maximum
			t[prec][v] = byte((s16 + 128) / 257)
		}
	}
	return t
}

// newJPXSampleImage 构造JPEG2000分量样本视图并在构造期一次性预计算只读平面、通道与sYCC查找表
// 入参: planes 原始分量平面, channels 输出颜色通道映射, mapping 容器通道映射, alpha 透明通道索引（无则为-1）, bounds 图像边界, x0/y0 参考网格原点, cmyk 是否四色印刷, ycc 是否sYCC色彩空间, rows 可选分带行读取器
// 返回: *jpxSampleImage 只读元数据已就绪的样本图
func newJPXSampleImage(planes []*j2kgo.Component, channels []int, mapping []jpxMapping, alpha int, bounds image.Rectangle, x0, y0 int64, cmyk, ycc bool, rows *jpxRowReader) *jpxSampleImage {
	out := &jpxSampleImage{
		planes:   planes,
		channels: channels,
		mapping:  mapping,
		alpha:    alpha,
		bounds:   bounds,
		x0:       x0,
		y0:       y0,
		cmyk:     cmyk,
		ycc:      ycc && len(channels) >= 3,
		rows:     rows,
	}
	if out.ycc {
		for n := range out.chroma {
			precision := out.precision(channels[n+1])
			out.chroma[n] = float64(uint64(1)<<(precision-1)) * 65535 / float64(uint64(1)<<precision-1)
		}
	}
	out.initCache()
	return out
}

// jpxFullRasterBytes 估算整幅JPX解码所需分量平面及小波工作集内存字节数
// 入参: info 码流头信息
// 返回: uint64 估算字节数，溢出时返回0
func jpxFullRasterBytes(info j2kgo.Info) uint64 {
	bounds := info.Bounds
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 || len(info.Components) == 0 {
		return 0
	}
	var total uint64
	for _, comp := range info.Components {
		xStep, yStep := int64(max(1, int(comp.XStep))), int64(max(1, int(comp.YStep)))
		cw := uint64((int64(w) + xStep - 1) / xStep)
		ch := uint64((int64(h) + yStep - 1) / yStep)
		if cw == 0 || ch == 0 || cw > math.MaxUint64/ch {
			return 0
		}
		pixels := cw * ch
		sampleBytes := uint64(1)
		if comp.Precision > 16 {
			sampleBytes = 4
		} else if comp.Precision > 8 {
			sampleBytes = 2
		}
		if pixels > (math.MaxUint64-total)/(sampleBytes+4) {
			return 0
		}
		total += pixels * (sampleBytes + 4)
	}
	return total
}

// jpegEncodingImage 为不透明八位及CMYK图像生成一致的JPEG编码视图，避免朴素CMYK公式与逐像素接口分配
// 入参: ctx 取消上下文, source 待编码图像
// 返回: image.Image 只读编码视图, error 缓冲或取消错误
func jpegEncodingImage(ctx context.Context, source image.Image) (image.Image, error) {
	switch s := source.(type) {
	case *image.NRGBA:
		opaque, err := imageOpaqueContext(ctx, s)
		if err != nil {
			return nil, err
		}
		if !opaque {
			return source, nil
		}
		return &image.RGBA{Pix: s.Pix, Stride: s.Stride, Rect: s.Rect}, nil
	case *image.CMYK:
		return jpegCMYKEncodingImage(ctx, s)
	default:
		return source, ctx.Err()
	}
}

// convertCMYKRGBAFastRows 使用预计算4D CLUT批量行并发将CMYK像素转换为不透明RGBA图像，支持可选反相掩码与原点对齐
// 入参: ctx 取消Context, src 四色像素图像, fastLUT 4通道快速查找表, srcXOR 源反相掩码, dstRect 目标图像矩形
// 返回: *image.RGBA 转换结果, error 取消错误
func convertCMYKRGBAFastRows(ctx context.Context, src *image.CMYK, fastLUT *iccLUTFast, srcXOR byte, dstRect image.Rectangle) (*image.RGBA, error) {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dst := image.NewRGBA(dstRect)
	workers := innerWorkersFromContext(ctx)
	if workers <= 0 {
		workers = min(8, runtime.GOMAXPROCS(0))
	}
	if workers > 1 && int64(w)*int64(h) >= 16384 && h >= 16 {
		if workers > h/8 {
			workers = max(1, h/8)
		}
	} else {
		workers = 1
	}
	if workers <= 1 {
		for y := 0; y < h; y++ {
			if y&15 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			srcRow := src.Pix[src.PixOffset(bounds.Min.X, bounds.Min.Y+y):]
			dstRow := dst.Pix[y*dst.Stride:]
			fastLUT.convertRowCMYKToNRGBA8(dstRow, srcRow, w, srcXOR)
		}
		return dst, ctx.Err()
	}
	var wg sync.WaitGroup
	rowsPerWorker := (h + workers - 1) / workers
	for wi := range workers {
		y0 := wi * rowsPerWorker
		if y0 >= h {
			break
		}
		y1 := min(y0+rowsPerWorker, h)
		wg.Add(1)
		go func(startY, endY int) {
			defer wg.Done()
			for y := startY; y < endY; y++ {
				if (y-startY)&15 == 0 && ctx.Err() != nil {
					return
				}
				srcRow := src.Pix[src.PixOffset(bounds.Min.X, bounds.Min.Y+y):]
				dstRow := dst.Pix[y*dst.Stride:]
				fastLUT.convertRowCMYKToNRGBA8(dstRow, srcRow, w, srcXOR)
			}
		}(y0, y1)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return dst, nil
}

// jpegCMYKEncodingImage 按内置印刷配置将CMYK图像转换为原点对齐的不透明RGBA，超预算时退回零拷贝视图
// 入参: ctx 取消上下文, src 四色像素图像
// 返回: image.Image sRGB编码视图, error 缓冲或取消错误
func jpegCMYKEncodingImage(ctx context.Context, src *image.CMYK) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if bounds.Empty() || w <= 0 || h <= 0 {
		return src, nil
	}
	if err := validateNativePixelBuffer(src.Pix, src.Stride, w, h, 4); err != nil {
		return nil, err
	}
	if !pixelsWithinBudget(int64(w), int64(h), optimizationBufferLimit/4) {
		return &jpegCMYKImage{source: src, origin: bounds.Min, bounds: image.Rect(0, 0, w, h)}, nil
	}
	if prof := defaultCMYKSpace(); prof != nil {
		if fastLUT, ok := prof.cachedLUTFast("Perceptual"); ok && fastLUT != nil && fastLUT.channels == 4 {
			return convertCMYKRGBAFastRows(ctx, src, fastLUT, 0, image.Rect(0, 0, w, h))
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		if y&15 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		srcRow := src.Pix[src.PixOffset(bounds.Min.X, bounds.Min.Y+y):]
		dstRow := dst.Pix[y*dst.Stride:]
		for x := 0; x < w; x++ {
			off := x * 4
			pixel := imageNRGBASample(color.CMYK{C: srcRow[off], M: srcRow[off+1], Y: srcRow[off+2], K: srcRow[off+3]})
			dstRow[off] = uint8((uint32(pixel.R) + 128) / 257)
			dstRow[off+1] = uint8((uint32(pixel.G) + 128) / 257)
			dstRow[off+2] = uint8((uint32(pixel.B) + 128) / 257)
			dstRow[off+3] = 255
		}
	}
	return dst, ctx.Err()
}

// jpegICCProfileSegments 将原始ICC配置切分为标准APP2 ICC_PROFILE标记段
// 入参: profile 原始ICC字节
// 返回: [][]byte APP2标记段列表, bool 是否可合法分片
func jpegICCProfileSegments(profile []byte) ([][]byte, bool) {
	if len(profile) == 0 {
		return nil, false
	}
	const maxChunk = 65519
	count := (len(profile)-1)/maxChunk + 1
	if count > 255 {
		return nil, false
	}
	segments := make([][]byte, 0, count)
	for seq := 1; seq <= count; seq++ {
		start := (seq - 1) * maxChunk
		end := min(start+maxChunk, len(profile))
		chunk := profile[start:end]
		segLen := 2 + 14 + len(chunk)
		seg := make([]byte, 2+segLen)
		seg[0], seg[1] = 0xff, 0xe2
		binary.BigEndian.PutUint16(seg[2:4], uint16(segLen))
		copy(seg[4:16], "ICC_PROFILE\x00")
		seg[16] = byte(seq)
		seg[17] = byte(count)
		copy(seg[18:], chunk)
		segments = append(segments, seg)
	}
	return segments, true
}

// jpegInjectAfterSOI 在JPEG的SOI标记后依次插入指定标记段并返回新切片
// 入参: data 原始JPEG字节, segments 待插入的完整标记段
// 返回: []byte 插入标记段后的JPEG字节
func jpegInjectAfterSOI(data []byte, segments ...[]byte) []byte {
	if len(data) < 2 {
		return bytes.Clone(data)
	}
	extra := 0
	for _, seg := range segments {
		extra += len(seg)
	}
	out := make([]byte, len(data)+extra)
	copy(out, data[:2])
	pos := 2
	for _, seg := range segments {
		copy(out[pos:], seg)
		pos += len(seg)
	}
	copy(out[pos:], data[2:])
	return out
}

// withPNGEncodeLevel 将指定的PNG压缩等级绑定到Context
// 入参: ctx 父级Context, level 压缩等级
// 返回: context.Context 携带PNG压缩等级的Context
func withPNGEncodeLevel(ctx context.Context, level int) context.Context {
	level = normalizePNGEncodeLevel(level)
	if ctx == nil || level == 0 {
		return ctx
	}
	return context.WithValue(ctx, pngEncodeLevelCtxKey{}, level)
}

// pngEncodeLevelFromContext 从Context读取PNG压缩等级，未设置时返回fallback
// 入参: ctx Context, fallback 默认等级
// 返回: int 生效压缩等级
func pngEncodeLevelFromContext(ctx context.Context, fallback int) int {
	if ctx != nil {
		if level, ok := ctx.Value(pngEncodeLevelCtxKey{}).(int); ok {
			if norm := normalizePNGEncodeLevel(level); norm != 0 {
				return norm
			}
		}
	}
	return fallback
}

// jpegAdobeMarker 构建四通道CMYK或YCCK的Adobe APP14标记
// 入参: transform 是否采用YCCK颜色变换
// 返回: []byte 16字节APP14标记段
func jpegAdobeMarker(transform bool) []byte {
	return baseimage.JPEGAdobeMarker(transform)
}

// jpegColorInfoContext 分段扫描JPEG标记及渐进数据，限制取消检查间隔
// 入参: ctx 取消上下文, data JPEG数据
// 返回: jpegFrame 采样布局, byte Adobe变换, bool Adobe标记, error 格式或取消错误
func jpegColorInfoContext(ctx context.Context, data []byte) (jpegFrame, byte, bool, error) {
	return jpegColorSegmentsContext(ctx, data, nil)
}

// jpegColorSegmentsContext 解析颜色标记并访问扫描前后的完整片段
// 入参: ctx 取消上下文, data JPEG数据, visit 可选片段处理函数
// 返回: jpegFrame 采样布局, byte Adobe变换, bool Adobe标记, error 格式、处理或取消错误
func jpegColorSegmentsContext(ctx context.Context, data []byte, visit func(byte, int, int) error) (jpegFrame, byte, bool, error) {
	return jpegReadSegmentsContext(ctx, data, visit, nil)
}

// jpegReadSegmentsContext 检查JPEG标记，恢复扫描时只移除扫描外的多余字节
// 入参: ctx 取消上下文, data 编码数据, visit 片段访问函数, skip 多余字节处理函数
// 返回: jpegFrame 采样布局, byte Adobe变换, bool Adobe标记, error 格式或取消错误
func jpegReadSegmentsContext(ctx context.Context, data []byte, visit func(byte, int, int) error, skip func(int, int) error) (jpegFrame, byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return jpegFrame{}, 0, false, err
	}
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		return jpegFrame{}, 0, false, fmt.Errorf("invalid JPEG start marker")
	}
	var frame jpegFrame
	adobe, tagged, entropy := byte(0), false, false
	for pos := 2; pos < len(data); {
		if err := ctx.Err(); err != nil {
			return jpegFrame{}, 0, false, err
		}
		if data[pos] != 0xff {
			if !entropy {
				if skip == nil {
					return jpegFrame{}, 0, false, fmt.Errorf("invalid JPEG marker")
				}
				end := pos + min(65536, len(data)-pos)
				n := bytes.IndexByte(data[pos:end], 0xff)
				if n >= 0 {
					end = pos + n
				}
				if err := skip(pos, end); err != nil {
					return jpegFrame{}, 0, false, err
				}
				pos = end
				continue
			}
			end := pos + min(65536, len(data)-pos)
			n := bytes.IndexByte(data[pos:end], 0xff)
			if n < 0 {
				if end == len(data) {
					return jpegFrame{}, 0, false, fmt.Errorf("truncated JPEG scan")
				}
				pos = end
				continue
			}
			pos += n
		}
		start := pos
		for pos < len(data) && data[pos] == 0xff {
			if pos&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return jpegFrame{}, 0, false, err
				}
			}
			pos++
		}
		if pos == len(data) {
			break
		}
		marker := data[pos]
		pos++
		if entropy && (marker == 0 || marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		if skip != nil && marker == 0 {
			if err := skip(start, pos); err != nil {
				return jpegFrame{}, 0, false, err
			}
			continue
		}
		entropy = false
		if marker == 0xd9 {
			return frame, adobe, tagged, nil
		}
		if marker == 1 {
			continue
		}
		if marker == 0 || marker == 0xd8 || len(data)-pos < 2 {
			return jpegFrame{}, 0, false, fmt.Errorf("invalid JPEG marker")
		}
		size := int(binary.BigEndian.Uint16(data[pos:]))
		if size < 2 || size > len(data)-pos {
			return jpegFrame{}, 0, false, fmt.Errorf("invalid JPEG segment length")
		}
		segment := data[pos+2 : pos+size]
		if marker == 0xe1 && bytes.HasPrefix(segment, []byte("Exif\x00\x00")) || marker == 0xe2 && bytes.HasPrefix(segment, []byte("ICC_PROFILE\x00")) {
			frame.displayMetadata = true
		}
		if visit != nil {
			if err := visit(marker, start, pos+size); err != nil {
				return jpegFrame{}, 0, false, err
			}
		}
		switch marker {
		case 0xe0:
			if len(segment) >= 5 && string(segment[:5]) == "JFIF\x00" {
				frame.hasJFIF = true
			}
		case 0xc0, 0xc1, 0xc2:
			if len(segment) < 6 {
				return jpegFrame{}, 0, false, fmt.Errorf("invalid JPEG frame header")
			}
			frame.components = int(segment[5])
			frame.width = int(binary.BigEndian.Uint16(segment[3:5]))
			frame.height = int(binary.BigEndian.Uint16(segment[1:3]))
			frame.progressive = marker == 0xc2
			if len(segment) != 6+3*frame.components {
				return jpegFrame{}, 0, false, fmt.Errorf("invalid JPEG frame header")
			}
			for n := 0; n < min(frame.components, len(frame.sampling)); n++ {
				frame.compIDs[n] = segment[6+3*n]
				frame.sampling[n] = [2]int{int(segment[7+3*n] >> 4), int(segment[7+3*n] & 15)}
			}
		case 0xee:
			if len(segment) >= 12 && string(segment[:5]) == "Adobe" {
				adobe, tagged = segment[11], true
				frame.adobe, frame.hasAdobe = adobe, true
			}
		case 0xda:
			entropy = true
		}
		pos += size
	}
	return jpegFrame{}, 0, false, fmt.Errorf("missing JPEG end marker")
}

// jpegRestoreFramePrefix 保留原量化数据，仅恢复被前一片段长度吞入的帧标记前缀
// 入参: ctx 取消上下文, data 待完整解码验证的JPEG副本
// 返回: []byte 恢复标记前缀的编码或原编码, error 取消错误
func jpegRestoreFramePrefix(ctx context.Context, data []byte) ([]byte, error) {
	for position := 2; position+4 <= len(data); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if data[position] != 255 {
			if data[position-1] == 255 && (data[position] == 192 || data[position] == 193 || data[position] == 194) {
				result := make([]byte, len(data)+1)
				copy(result, data[:position])
				result[position] = 255
				copy(result[position+1:], data[position:])
				return result, ctx.Err()
			}
			return data, nil
		}
		marker := data[position+1]
		if marker == 218 || marker == 217 {
			return data, nil
		}
		length := int(binary.BigEndian.Uint16(data[position+2:]))
		if length < 2 || length > len(data)-position-2 {
			return data, nil
		}
		position += length + 2
	}
	return data, ctx.Err()
}

// jpegDisplayFileContext 无损移除PDF忽略的Exif和ICC片段，保留颜色标记及扫描数据
// 入参: ctx 取消上下文, data JPEG数据
// 返回: []byte 独立JPEG副本, error 标记或取消错误
func jpegDisplayFileContext(ctx context.Context, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output := make([]byte, 0, len(data))
	pos := 0
	appendUntil := func(end int) error {
		for pos < end {
			if err := ctx.Err(); err != nil {
				return err
			}
			next := pos + min(65536, end-pos)
			output = append(output, data[pos:next]...)
			pos = next
		}
		return ctx.Err()
	}
	_, _, _, err := jpegColorSegmentsContext(ctx, data, func(marker byte, start, end int) error {
		segment := start + 1
		for data[segment] == 255 {
			segment++
		}
		payload := data[segment+3 : end]
		if !(marker == 0xe1 && bytes.HasPrefix(payload, []byte("Exif\x00\x00")) || marker == 0xe2 && bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00"))) {
			return nil
		}
		if err := appendUntil(start); err != nil {
			return err
		}
		pos = end
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := appendUntil(len(data)); err != nil {
		return nil, err
	}
	return output, nil
}

// jpegMetadataProfileContext 扫描JPEG元数据并按需剥离色彩标记与重组ICC分段
// 入参: ctx 取消上下文, data JPEG数据, stripColor 是否剥离APP14与ICC_PROFILE段
// 返回: []byte 保留的元数据段, []byte 重组后的ICC数据, jpegFrame 帧头信息, byte Adobe变换值, bool 是否含Adobe标记, bool ICC分段是否有效, error 解析或取消错误
func jpegMetadataProfileContext(ctx context.Context, data []byte, stripColor bool) ([]byte, []byte, jpegFrame, byte, bool, bool, error) {
	var metadata []byte
	var parts [255][]byte
	count, found, total := 0, 0, 0
	iccValid := true
	frame, adobe, tagged, err := jpegColorSegmentsContext(ctx, data, func(marker byte, start, end int) error {
		if marker < 0xe0 || marker > 0xef && marker != 0xfe {
			return nil
		}
		segment := start + 1
		for data[segment] == 255 {
			segment++
		}
		payload := data[segment+3 : end]
		isICC := marker == 0xe2 && bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00"))
		isAdobe := marker == 0xee && len(payload) >= 12 && bytes.HasPrefix(payload, []byte("Adobe"))
		if isICC && stripColor {
			if len(payload) <= 14 {
				iccValid = false
			} else {
				index, n := int(payload[12]), int(payload[13])
				if index == 0 || index > n || count != 0 && count != n || parts[index-1] != nil {
					iccValid = false
				} else {
					count, found = n, found+1
					parts[index-1] = payload[14:]
					total += len(payload) - 14
				}
			}
			return nil
		}
		if isAdobe && stripColor {
			return nil
		}
		for start < end {
			if err := ctx.Err(); err != nil {
				return err
			}
			next := start + min(65536, end-start)
			metadata = append(metadata, data[start:next]...)
			start = next
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, nil, jpegFrame{}, 0, false, false, err
	}
	if !stripColor || found == 0 {
		return metadata, nil, frame, adobe, tagged, iccValid, ctx.Err()
	}
	if !iccValid || found != count {
		return metadata, nil, frame, adobe, tagged, false, ctx.Err()
	}
	profile := make([]byte, 0, total)
	for _, part := range parts[:count] {
		profile = append(profile, part...)
	}
	return metadata, profile, frame, adobe, tagged, true, ctx.Err()
}

// jpegHeaderDimensionsContext 单遍仅扫描JPEG帧头获取宽高，不解码熵流与哈夫曼表
// 入参: ctx 取消Context, data JPEG原始字节
// 返回: int 宽度, int 高度, error 格式或取消错误
func jpegHeaderDimensionsContext(ctx context.Context, data []byte) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		return 0, 0, fmt.Errorf("invalid JPEG start marker")
	}
	for pos := 2; pos < len(data); {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		if data[pos] != 0xff {
			return 0, 0, fmt.Errorf("invalid JPEG marker")
		}
		for pos < len(data) && data[pos] == 0xff {
			pos++
		}
		if pos >= len(data) {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0xd9 || marker == 0xda {
			break
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		if marker == 0 || marker == 0xd8 || len(data)-pos < 2 {
			return 0, 0, fmt.Errorf("invalid JPEG marker")
		}
		size := int(binary.BigEndian.Uint16(data[pos:]))
		if size < 2 || size > len(data)-pos {
			return 0, 0, fmt.Errorf("invalid JPEG segment length")
		}
		if marker == 0xc0 || marker == 0xc1 || marker == 0xc2 {
			seg := data[pos+2 : pos+size]
			if len(seg) < 6 {
				return 0, 0, fmt.Errorf("invalid JPEG frame header")
			}
			h := int(binary.BigEndian.Uint16(seg[1:3]))
			w := int(binary.BigEndian.Uint16(seg[3:5]))
			if w <= 0 || h <= 0 {
				return 0, 0, fmt.Errorf("invalid JPEG dimensions")
			}
			return w, h, nil
		}
		pos += size
	}
	return 0, 0, fmt.Errorf("missing JPEG frame header")
}

// jbig2HeaderDimensions 轻量扫描JBIG2段头提取页信息段声明的图像宽高，不执行像素解码
// 入参: data JBIG2流字节
// 返回: int 宽度, int 高度, error 格式错误
func jbig2HeaderDimensions(data []byte) (int, int, error) {
	pos := 0
	if len(data) >= 13 && bytes.Equal(data[:8], []byte{0x97, 'J', 'B', '2', '\r', '\n', 0x1a, '\n'}) {
		flags := data[8]
		pos = 9
		if flags&2 == 0 {
			pos += 4
		}
	}
	for pos+11 <= len(data) {
		hdrFlags := data[pos+4]
		segType := hdrFlags & 0x3f
		refByte := data[pos+5]
		refCount := int(refByte >> 5)
		off := pos + 6
		if refCount == 7 {
			if off+3 > len(data) {
				break
			}
			refCount = int(binary.BigEndian.Uint32(data[pos+5:pos+9]) & 0x1fffffff)
			off = pos + 9 + (refCount+1)/8
		}
		segNum := binary.BigEndian.Uint32(data[pos : pos+4])
		refSize := 1
		if segNum > 65535 {
			refSize = 4
		} else if segNum > 255 {
			refSize = 2
		}
		off += refCount * refSize
		if hdrFlags&0x40 != 0 {
			off += 4
		} else {
			off++
		}
		if off+4 > len(data) {
			break
		}
		segLenU := binary.BigEndian.Uint32(data[off : off+4])
		off += 4
		if segType == 48 {
			if off+8 > len(data) {
				break
			}
			wU := binary.BigEndian.Uint32(data[off : off+4])
			hU := binary.BigEndian.Uint32(data[off+4 : off+8])
			if wU > 0 && hU > 0 && hU != 0xffffffff && uint64(wU) <= uint64(math.MaxInt) && uint64(hU) <= uint64(math.MaxInt) {
				return int(wU), int(hU), nil
			}
			return 0, 0, fmt.Errorf("invalid JBIG2 page dimensions")
		}
		if segLenU == 0xffffffff || uint64(segLenU) > uint64(len(data)-off) {
			break
		}
		pos = off + int(segLenU)
	}
	return 0, 0, fmt.Errorf("missing JBIG2 page information segment")
}

// imageFromDecodedSurface 将gfxgo解码表面零拷贝包装为标准图像并返回需归还池的表面句柄
// 入参: surf 解码表面
// 返回: image.Image 标准图像视图, *gfxgo.Surface 需按生命周期归还的池化表面（未共享底层切片时为nil）
func imageFromDecodedSurface(surf *gfxgo.Surface) (image.Image, *gfxgo.Surface) {
	if surf == nil {
		return nil, nil
	}
	switch surf.Format {
	case gfxgo.PixelRGBA8Premul:
		return surf.AsRGBA(), surf
	case gfxgo.PixelGray8:
		return &image.Gray{
			Pix:    surf.Data[:surf.Height*surf.Stride],
			Stride: surf.Stride,
			Rect:   image.Rect(0, 0, surf.Width, surf.Height),
		}, surf
	default:
		img := surf.ToImage()
		surf.Release()
		return img, nil
	}
}

// jpegDimensionRecoveryAllowed 判断宽松模式下JPEG与字典的尺寸差异是否属于可恢复的单向偏差
// 入参: dictWidth 字典宽度, dictHeight 字典高度, frameWidth 编码宽度, frameHeight 编码高度
// 返回: bool 是否允许按编码尺寸恢复
func jpegDimensionRecoveryAllowed(dictWidth, dictHeight, frameWidth, frameHeight int) bool {
	if frameWidth <= 0 || frameHeight <= 0 {
		return false
	}
	return frameWidth == dictWidth || frameHeight == dictHeight
}

// jpxTargetSize 调色板图像保留完整分辨率，其余图像使用请求尺寸
// 入参: ctx 取消Context, data 容器数据, size 像素需求
// 返回: image.Point 解码目标尺寸, error 容器或取消错误
func jpxTargetSize(ctx context.Context, data []byte, size image.Point) (image.Point, error) {
	if size.X <= 0 || size.Y <= 0 {
		return image.Point{}, ctx.Err()
	}
	if bytes.HasPrefix(data, []byte{255, 79}) {
		return size, ctx.Err()
	}
	err := walkJPXBoxes(data, func(name string, payload []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if name != "jp2h" {
			return nil
		}
		return walkJPXBoxes(payload, func(name string, payload []byte) error {
			if name == "pclr" {
				size = image.Point{}
			}
			return ctx.Err()
		})
	})
	return size, err
}

// jpxLimits 按生效流解压上限构造JPEG2000解码资源限额，非正值放开至平台缓冲上限，正值严格遵循配置预算
// 入参: maxBytes 生效流解压字节上限（非正值表示不限制）
// 返回: j2kgo.Limits 资源限额配置
func jpxLimits(maxBytes int64) j2kgo.Limits {
	platformLimit := uint64(imageBufferLimit())
	if maxBytes <= 0 {
		return j2kgo.Limits{
			MaxInputBytes:  platformLimit,
			MaxSamples:     platformLimit,
			MaxMemoryBytes: platformLimit,
		}
	}
	limit := min(platformLimit, uint64(imageCompositeBudget(maxBytes)))
	memLimit := limit
	if uint64(maxBytes) <= math.MaxUint64/2 {
		memLimit = min(limit, max(uint64(maxBytes)*2, uint64(64<<20)))
	}
	return j2kgo.Limits{
		MaxInputBytes:  limit,
		MaxSamples:     limit,
		MaxMemoryBytes: memLimit,
	}
}

// imageRecoveryPixelLimit 按生效流解压上限推导图像尺寸探测与恢复的像素上限，非正值仅保留平台切片可寻址防溢出边界
// 入参: maxBytes 生效流解压字节上限（非正值表示不限制）
// 返回: int64 最大允许像素数
func imageRecoveryPixelLimit(maxBytes int64) int64 {
	platformLimit := int64(imageBufferLimit())
	if maxBytes <= 0 {
		return platformLimit
	}
	budget := imageCompositeBudget(maxBytes)
	if budget <= 0 {
		return platformLimit
	}
	limit := max(int64(1), budget/8)
	if maxBytes == defaultMaxStreamBytes {
		limit = jpegRecoveryPixelLimit
	}
	return min(platformLimit, limit)
}

// jpxReduction 查询码流在目标尺寸下可用的分辨率缩减级数
// 入参: ctx 取消上下文, data 容器数据, stream 码流数据, size 像素需求
// 返回: int 缩减级数, error 容器、码流或取消错误
func jpxReduction(ctx context.Context, data, stream []byte, size image.Point) (int, error) {
	return jpxReductionWithOptions(ctx, data, stream, size, nil)
}

// jpxReductionWithOptions 按显式解码限额查询码流在目标尺寸下可用的分辨率缩减级数
// 入参: ctx 取消上下文, data 容器数据, stream 码流数据, size 像素需求, options 解码选项（可为nil）
// 返回: int 缩减级数, error 容器、码流或取消错误
func jpxReductionWithOptions(ctx context.Context, data, stream []byte, size image.Point, options *j2kgo.DecodeOptions) (int, error) {
	size, err := jpxTargetSize(ctx, data, size)
	if err != nil || size == (image.Point{}) {
		return 0, err
	}
	var opts j2kgo.DecodeOptions
	if options != nil {
		opts = *options
	} else {
		opts.Limits = jpxLimits(defaultMaxStreamBytes)
	}
	opts.Workers = 1
	decoder, err := j2kgo.NewDecoderBytes(ctx, stream, &opts)
	if err != nil {
		return 0, err
	}
	defer decoder.Close()
	return decoder.Reduction(size)
}

// jpxSize 校验码流尺寸和分量描述，不依赖普通图像颜色模型或分配像素
// 入参: data 原始码流
// 返回: int 宽度, int 高度, int 分量数, error 头部或平台范围错误
func jpxSize(data []byte) (int, int, int, error) {
	if len(data) < 42 || !bytes.Equal(data[:4], []byte{255, 79, 255, 81}) {
		return 0, 0, 0, fmt.Errorf("invalid JPEG2000 size marker")
	}
	count := int(binary.BigEndian.Uint16(data[40:42]))
	if count == 0 || len(data) < 42+3*count || int(binary.BigEndian.Uint16(data[4:6])) != 38+3*count {
		return 0, 0, 0, fmt.Errorf("invalid JPEG2000 component descriptors")
	}
	x, y := int64(binary.BigEndian.Uint32(data[8:12])), int64(binary.BigEndian.Uint32(data[12:16]))
	x0, y0 := int64(binary.BigEndian.Uint32(data[16:20])), int64(binary.BigEndian.Uint32(data[20:24]))
	maximum := int64(^uint(0) >> 1)
	if x <= x0 || y <= y0 || x > maximum || y > maximum {
		return 0, 0, 0, fmt.Errorf("invalid JPEG2000 reference grid or platform range")
	}
	width, height := int(x-x0), int(y-y0)
	for n := 0; n < count; n++ {
		if int(data[42+3*n]&127)+1 > 31 {
			return 0, 0, 0, &UnsupportedError{Feature: "JPEG2000 component precision"}
		}
		if data[43+3*n] == 0 || data[44+3*n] == 0 {
			return 0, 0, 0, fmt.Errorf("invalid JPEG2000 component sampling")
		}
	}
	return width, height, count, nil
}

// jpxCheckSampleBudget 在解码前按码流分量步长与颜色通道数校验合成预算及平台缓冲上限
// 入参: stream 原始码流, width 校验宽度, height 校验高度, streamCount 码流分量数, colorCount 生效颜色通道数, maxBytes 流解压字节上限
// 返回: error 超限或平台缓冲范围错误
func jpxCheckSampleBudget(stream []byte, width, height, streamCount, colorCount int, maxBytes int64) error {
	if _, _, err := imageCompositeBufferSize(width, height, max(1, colorCount), maxBytes); err != nil {
		return err
	}
	budget := imageCompositeBudget(maxBytes)
	limit := int64(imageBufferLimit())
	var total int64
	for n := 0; n < streamCount; n++ {
		bits := int(stream[42+3*n]&127) + 1
		xStep := int64(stream[43+3*n])
		yStep := int64(stream[44+3*n])
		cw := (int64(width) + xStep - 1) / xStep
		ch := (int64(height) + yStep - 1) / yStep
		sampleBytes := int64(1)
		if bits > 16 {
			sampleBytes = 4
		} else if bits > 8 {
			sampleBytes = 2
		}
		if cw <= 0 || ch <= 0 || cw > math.MaxInt64/sampleBytes/ch {
			if budget > 0 {
				return fmt.Errorf("JPEG2000 %w", ErrStreamLimitExceeded)
			}
			return fmt.Errorf("image buffer size exceeds platform buffer range")
		}
		planeBytes := cw * ch * sampleBytes
		if planeBytes > math.MaxInt64-total {
			if budget > 0 {
				return fmt.Errorf("JPEG2000 %w", ErrStreamLimitExceeded)
			}
			return fmt.Errorf("image buffer size exceeds platform buffer range")
		}
		total += planeBytes
		if budget > 0 && total > budget {
			return fmt.Errorf("JPEG2000 %w", ErrStreamLimitExceeded)
		}
		if total > limit {
			return fmt.Errorf("image buffer size exceeds platform buffer range")
		}
	}
	return nil
}

// wrapJPXError 将j2kgo资源上限错误统一映射为包装ErrStreamLimitExceeded的错误
// 入参: err 原始错误
// 返回: error 映射后的错误
func wrapJPXError(err error) error {
	var limitErr *j2kgo.LimitError
	if errors.As(err, &limitErr) {
		return fmt.Errorf("JPEG2000 %w: %w", ErrStreamLimitExceeded, err)
	}
	return err
}

// jpxComponentMapping 解析JP2调色板和直接通道映射，保留原始采样精度
// 入参: data 容器数据, components 码流分量
// 返回: []jpxMapping 输出通道映射, error 容器错误
func jpxComponentMapping(data []byte, components []*j2kgo.Component) ([]jpxMapping, error) {
	if len(data) >= 2 && data[0] == 255 && data[1] == 79 {
		return nil, nil
	}
	var palette, channelMap []byte
	err := walkJPXBoxes(data, func(name string, payload []byte) error {
		if name != "jp2h" {
			return nil
		}
		return walkJPXBoxes(payload, func(name string, payload []byte) error {
			switch name {
			case "pclr":
				if palette != nil {
					return fmt.Errorf("duplicate JPEG2000 palette")
				}
				palette = payload
			case "cmap":
				if channelMap != nil {
					return fmt.Errorf("duplicate JPEG2000 component mapping")
				}
				channelMap = payload
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if palette == nil && channelMap == nil {
		return nil, nil
	}
	if len(channelMap) == 0 || len(channelMap)%4 != 0 {
		return nil, fmt.Errorf("invalid JPEG2000 component mapping")
	}
	var columns [][]uint16
	var depths []byte
	if palette != nil {
		if len(palette) < 3 {
			return nil, fmt.Errorf("invalid JPEG2000 palette header")
		}
		entries, count := int(binary.BigEndian.Uint16(palette)), int(palette[2])
		if entries == 0 || count == 0 || len(palette) < 3+count {
			return nil, fmt.Errorf("invalid JPEG2000 palette dimensions")
		}
		depths = palette[3 : 3+count]
		stride := 0
		for _, depth := range depths {
			bits := int(depth&127) + 1
			if bits > 31 {
				return nil, &UnsupportedError{Feature: "JPEG2000 palette precision"}
			}
			stride += (bits + 7) / 8
		}
		values := palette[3+count:]
		if len(values) != entries*stride {
			return nil, fmt.Errorf("invalid JPEG2000 palette data length")
		}
		columns = make([][]uint16, count)
		for n := range columns {
			columns[n] = make([]uint16, entries)
		}
		for row := 0; row < entries; row++ {
			for n, depth := range depths {
				bits := uint(depth&127) + 1
				width := (bits + 7) / 8
				v := uint64(0)
				for _, b := range values[:width] {
					v = v<<8 | uint64(b)
				}
				maximum := uint64(1)<<bits - 1
				v &= maximum
				if depth&128 != 0 {
					v = (v + uint64(1)<<(bits-1)) & maximum
				}
				columns[n][row] = uint16((v*65535 + maximum/2) / maximum)
				values = values[width:]
			}
		}
	}
	mapping := make([]jpxMapping, len(channelMap)/4)
	for n := range mapping {
		entry := channelMap[4*n:]
		component, kind, column := int(binary.BigEndian.Uint16(entry)), entry[2], int(entry[3])
		if component >= len(components) || kind > 1 || kind == 0 && column != 0 || kind == 1 && column >= len(columns) {
			return nil, fmt.Errorf("invalid JPEG2000 mapped channel")
		}
		mapping[n] = jpxMapping{component: component, precision: int(components[component].Info().Precision)}
		if kind == 1 {
			mapping[n].palette = columns[column]
			mapping[n].precision = int(depths[column]&127) + 1
		}
	}
	return mapping, nil
}

// jpxChannelsFromCdef 按已收集的通道定义箱解析颜色排序及全通道软遮罩，未指定软遮罩时忽略透明度
// 入参: cdefBoxes 通道定义数据列表, planes 分量数, colors 颜色数, masked 是否使用软遮罩
// 返回: []int 颜色平面, int 透明平面, error 通道错误
func jpxChannelsFromCdef(cdefBoxes [][]byte, planes, colors int, masked bool) ([]int, int, error) {
	channels := make([]int, colors)
	for c := range channels {
		channels[c] = c
	}
	alpha, defined := -1, len(cdefBoxes) != 0
	coverage := make([]bool, colors)
	for _, entries := range cdefBoxes {
		for c := range channels {
			channels[c] = -1
		}
		alpha = -1
		clear(coverage)
		for entry := entries; len(entry) > 0; entry = entry[6:] {
			channel, kind, association := int(binary.BigEndian.Uint16(entry)), binary.BigEndian.Uint16(entry[2:]), int(binary.BigEndian.Uint16(entry[4:]))
			if channel >= planes {
				return nil, -1, fmt.Errorf("invalid JPEG2000 channel index")
			}
			switch kind {
			case 0:
				if association < 1 || association > colors || channels[association-1] != -1 {
					return nil, -1, fmt.Errorf("invalid JPEG2000 color association")
				}
				channels[association-1] = channel
			case 1, 2:
				if association == 65535 {
					continue
				}
				if masked && alpha != -1 && alpha != channel {
					return nil, -1, fmt.Errorf("JPEG2000 soft mask requires one opacity channel")
				}
				alpha = channel
				if association == 0 {
					for c := range coverage {
						coverage[c] = true
					}
				} else if association <= colors {
					coverage[association-1] = true
				} else {
					return nil, -1, fmt.Errorf("invalid JPEG2000 opacity association")
				}
			case 65535:
			default:
				return nil, -1, fmt.Errorf("invalid JPEG2000 channel type")
			}
		}
	}
	if !defined && planes == colors+1 {
		alpha = colors
		for c := range coverage {
			coverage[c] = true
		}
	}
	for _, c := range channels {
		if c < 0 || c >= planes || masked && c == alpha {
			return nil, -1, fmt.Errorf("JPEG2000 color channels differ from color space")
		}
	}
	if masked && alpha < 0 {
		return nil, -1, fmt.Errorf("missing JPEG2000 opacity channel")
	}
	if masked {
		for _, covered := range coverage {
			if !covered {
				return nil, -1, fmt.Errorf("JPEG2000 soft mask must cover all color channels")
			}
		}
	}
	if !masked {
		alpha = -1
	}
	return channels, alpha, nil
}

// jpxHasCmap 检测JP2容器头中是否存在非空分量映射盒
// 入参: data 容器或码流数据
// 返回: bool 是否存在非空cmap盒, error 容器错误
func jpxHasCmap(data []byte) (bool, error) {
	if len(data) >= 2 && data[0] == 255 && data[1] == 79 {
		return false, nil
	}
	found := false
	err := walkJPXBoxes(data, func(name string, payload []byte) error {
		if name != "jp2h" {
			return nil
		}
		return walkJPXBoxes(payload, func(name string, payload []byte) error {
			if name == "cmap" && len(payload) > 0 {
				found = true
			}
			return nil
		})
	})
	return found, err
}

// jpxChannels 解析颜色排序及全通道软遮罩，未指定软遮罩时忽略透明度
// 入参: data 容器数据, planes 分量数, colors 颜色数, masked 是否使用软遮罩
// 返回: []int 颜色平面, int 透明平面, error 通道错误
func jpxChannels(data []byte, planes, colors int, masked bool) ([]int, int, error) {
	var cdefBoxes [][]byte
	if !(len(data) >= 2 && data[0] == 0xff && data[1] == 0x4f) {
		err := walkJPXBoxes(data, func(name string, payload []byte) error {
			if name != "jp2h" {
				return nil
			}
			return walkJPXBoxes(payload, func(name string, payload []byte) error {
				if name != "cdef" {
					return nil
				}
				if len(payload) < 2 || len(payload) != 2+6*int(binary.BigEndian.Uint16(payload)) {
					return fmt.Errorf("invalid JPEG2000 channel definition")
				}
				cdefBoxes = append(cdefBoxes, payload[2:])
				return nil
			})
		})
		if err != nil {
			return nil, -1, err
		}
	}
	return jpxChannelsFromCdef(cdefBoxes, planes, colors, masked)
}

// jpxCodestream 读取单码流容器，颜色空间由PDF字典确定
// 入参: data JPEG2000编码数据
// 返回: []byte 原始码流, error 容器错误
func jpxCodestream(data []byte) ([]byte, error) {
	if len(data) >= 2 && data[0] == 0xff && data[1] == 0x4f {
		return data, nil
	}
	if len(data) < 12 || !bytes.Equal(data[:12], []byte{0, 0, 0, 12, 'j', 'P', ' ', ' ', 13, 10, 135, 10}) {
		return nil, fmt.Errorf("invalid JPEG2000 container signature")
	}
	var stream []byte
	err := walkJPXBoxes(data, func(name string, payload []byte) error {
		switch name {
		case "jp2c":
			if stream != nil {
				return &UnsupportedError{Feature: "multiple JPEG2000 codestreams"}
			}
			stream = payload
		case "jp2h":
			return walkJPXBoxes(payload, func(name string, payload []byte) error {
				switch name {
				case "cdef":
					if len(payload) < 2 {
						return fmt.Errorf("invalid JPEG2000 channel definition")
					}
					n := int(binary.BigEndian.Uint16(payload))
					if len(payload) != 2+6*n {
						return fmt.Errorf("invalid JPEG2000 channel definition")
					}
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(stream) == 0 {
		return nil, fmt.Errorf("missing JPEG2000 codestream")
	}
	return stream, nil
}

// walkJPXBoxes 访问单层JPEG2000数据盒，支持扩展长度和末尾数据盒
// 入参: data 数据盒序列, visit 数据盒访问函数
// 返回: error 边界或访问错误
func walkJPXBoxes(data []byte, visit func(string, []byte) error) error {
	for len(data) > 0 {
		if len(data) < 8 {
			return fmt.Errorf("truncated JPEG2000 box")
		}
		length, header := uint64(binary.BigEndian.Uint32(data)), uint64(8)
		if length == 1 {
			if len(data) < 16 {
				return fmt.Errorf("truncated JPEG2000 box length")
			}
			length, header = binary.BigEndian.Uint64(data[8:]), 16
		} else if length == 0 {
			length = uint64(len(data))
		}
		if length < header || length > uint64(len(data)) {
			return fmt.Errorf("invalid JPEG2000 box length")
		}
		if err := visit(string(data[4:8]), data[header:length]); err != nil {
			return err
		}
		data = data[length:]
	}
	return nil
}

// clampRoundU16 将浮点分量钳位至16位无符号整数区间并四舍五入
// 入参: v 浮点分量
// 返回: uint16 16位无符号分量
func clampRoundU16(v float64) uint16 {
	if !(v > 0) {
		return 0
	}
	if v >= 65535 {
		return 65535
	}
	return uint16(v + 0.5)
}

// jpxCodestreamDepth 校验JPEG2000码流所有分量精度并返回各分量位深
// 入参: code 原始码流, count 分量数
// 返回: []int 各分量位深, error 精度超限错误
func jpxCodestreamDepth(code []byte, count int) ([]int, error) {
	compBits := make([]int, count)
	for n := 0; n < count; n++ {
		bits := int(code[42+3*n]&127) + 1
		if bits > 16 {
			return nil, &UnsupportedError{Feature: "JPEG2000 component precision"}
		}
		compBits[n] = bits
	}
	return compBits, nil
}

// jpxChannelPrecisions 从JPEG2000容器与已校验分量位深提取颜色通道的真实位深
// 入参: data 容器或码流数据, compBits 已校验的各码流分量位深, colorCount 期望颜色分量数，零值按容器推导, explicitSpace 是否显式指定颜色空间, indexed 是否索引色, masked 是否启用内嵌软遮罩
// 返回: []int 各颜色通道真实位深, error 精度超限或容器错误
func jpxChannelPrecisions(data []byte, compBits []int, colorCount int, explicitSpace, indexed, masked bool) ([]int, error) {
	count := len(compBits)
	planeBits := compBits
	applyMapping := !(indexed && explicitSpace)
	hasCmap := false
	var palette, channelMap []byte
	var cdefBoxes [][]byte
	if !(len(data) >= 2 && data[0] == 255 && data[1] == 79) {
		err := walkJPXBoxes(data, func(name string, payload []byte) error {
			if name != "jp2h" {
				return nil
			}
			return walkJPXBoxes(payload, func(name string, payload []byte) error {
				switch name {
				case "pclr":
					if applyMapping {
						if palette != nil {
							return fmt.Errorf("duplicate JPEG2000 palette")
						}
						palette = payload
					}
				case "cmap":
					if len(payload) > 0 {
						hasCmap = true
					}
					if applyMapping {
						if channelMap != nil {
							return fmt.Errorf("duplicate JPEG2000 component mapping")
						}
						channelMap = payload
					}
				case "cdef":
					if len(payload) < 2 || len(payload) != 2+6*int(binary.BigEndian.Uint16(payload)) {
						return fmt.Errorf("invalid JPEG2000 channel definition")
					}
					cdefBoxes = append(cdefBoxes, payload[2:])
				}
				return nil
			})
		})
		if err != nil {
			return nil, err
		}
	}
	if !applyMapping && hasCmap {
		cdefBoxes = nil
	}
	if palette != nil || channelMap != nil {
		if len(channelMap) == 0 || len(channelMap)%4 != 0 {
			return nil, fmt.Errorf("invalid JPEG2000 component mapping")
		}
		var depths []byte
		if palette != nil {
			if len(palette) < 3 {
				return nil, fmt.Errorf("invalid JPEG2000 palette header")
			}
			entries, cols := int(binary.BigEndian.Uint16(palette)), int(palette[2])
			if entries == 0 || cols == 0 || len(palette) < 3+cols {
				return nil, fmt.Errorf("invalid JPEG2000 palette dimensions")
			}
			depths = palette[3 : 3+cols]
			for _, depth := range depths {
				if int(depth&127)+1 > 31 {
					return nil, &UnsupportedError{Feature: "JPEG2000 palette precision"}
				}
			}
		}
		mapped := make([]int, len(channelMap)/4)
		for n := range mapped {
			entry := channelMap[4*n:]
			component, kind, column := int(binary.BigEndian.Uint16(entry)), entry[2], int(entry[3])
			if component >= count || kind > 1 || kind == 0 && column != 0 || kind == 1 && column >= len(depths) {
				return nil, fmt.Errorf("invalid JPEG2000 mapped channel")
			}
			if kind == 1 {
				mapped[n] = min(int(depths[column]&127)+1, 16)
			} else {
				mapped[n] = compBits[component]
			}
		}
		planeBits = mapped
	}
	if colorCount > 0 {
		channels, _, err := jpxChannelsFromCdef(cdefBoxes, len(planeBits), colorCount, false)
		if err == nil {
			depths := make([]int, len(channels))
			for n, ch := range channels {
				depths[n] = planeBits[ch]
			}
			return depths, nil
		}
		if indexed {
			return []int{planeBits[0]}, nil
		}
	}
	if len(cdefBoxes) != 0 {
		cdef := cdefBoxes[len(cdefBoxes)-1]
		type colorEntry struct {
			association int
			bits        int
		}
		var entries []colorEntry
		for entry := cdef; len(entry) != 0; entry = entry[6:] {
			channel := int(binary.BigEndian.Uint16(entry))
			kind := binary.BigEndian.Uint16(entry[2:])
			association := int(binary.BigEndian.Uint16(entry[4:]))
			if kind == 0 && channel < len(planeBits) && association >= 1 && association != 65535 {
				entries = append(entries, colorEntry{association: association, bits: planeBits[channel]})
			}
		}
		if len(entries) != 0 {
			sort.SliceStable(entries, func(a, b int) bool { return entries[a].association < entries[b].association })
			depths := make([]int, len(entries))
			for n, entry := range entries {
				depths[n] = entry.bits
			}
			return depths, nil
		}
	}
	if colorCount > 0 && colorCount <= len(planeBits) {
		return planeBits[:colorCount], nil
	}
	if masked && len(planeBits) > 1 {
		return planeBits[:len(planeBits)-1], nil
	}
	return planeBits, nil
}

// EncodePNG 按行无损编码图像，保留颜色精度及透明度，不展开整幅延迟图像
// 图像解码由调用方完成，取消或写入失败时输出可能不完整
// 入参: ctx 取消Context, writer 输出流, source 已解码图像
// 返回: error 图像参数、取消或写入错误
func EncodePNG(ctx context.Context, writer io.Writer, source image.Image) error {
	if ctx == nil || writer == nil {
		return fmt.Errorf("missing PNG context or writer")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if source == nil {
		return fmt.Errorf("missing PNG image")
	}
	bounds := source.Bounds()
	if bounds.Empty() || bounds.Dx() <= 0 || bounds.Dy() <= 0 || int64(bounds.Dx()) > 1<<31-1 || int64(bounds.Dy()) > 1<<31-1 {
		return fmt.Errorf("invalid PNG dimensions")
	}
	if err := validateSourceImage(ctx, source); err != nil {
		return err
	}
	if palette, ok := source.ColorModel().(color.Palette); ok {
		palImg, isPalImg := source.(image.PalettedImage)
		precise := !isPalImg || len(palette) > 256
		needsNormalize := false
		if !precise {
			for _, entry := range palette {
				if err := ctx.Err(); err != nil {
					return err
				}
				pixel := imageNRGBASample(entry)
				if pixel.R%257 != 0 || pixel.G%257 != 0 || pixel.B%257 != 0 || pixel.A%257 != 0 {
					precise = true
					break
				}
				if _, ok := entry.(color.NRGBA); !ok {
					needsNormalize = true
				}
			}
		}
		if precise {
			source = &pngPrecisionImage{source}
		} else if needsNormalize {
			normalized := make(color.Palette, len(palette))
			for i, entry := range palette {
				if err := ctx.Err(); err != nil {
					return err
				}
				pixel := imageNRGBASample(entry)
				normalized[i] = color.NRGBA{R: uint8(pixel.R >> 8), G: uint8(pixel.G >> 8), B: uint8(pixel.B >> 8), A: uint8(pixel.A >> 8)}
			}
			if pal, ok := source.(*image.Paletted); ok {
				copied := *pal
				copied.Palette = normalized
				source = &copied
			} else {
				source = &pngNormalizedPaletteImage{PalettedImage: palImg, palette: normalized}
			}
		}
	}
	output := pngContextWriter{ctx: ctx, writer: writer}
	if ds, ok := source.(*deviceSampleImage); ok && ds.mask == nil && ds.palette == nil && ds.source.Bounds() == bounds {
		switch inner := ds.source.(type) {
		case *image.Gray:
			source = inner
		case *image.NRGBA:
			if ds.embedded || (ds.byteExact && inner.Opaque()) {
				source = inner
			}
		case *image.RGBA:
			if ds.embedded || inner.Opaque() {
				source = inner
			}
		}
	}
	if pg, ok := source.(*packedGrayImage); ok && pg.depth == 8 {
		source = &image.Gray{Pix: pg.data, Stride: pg.stride, Rect: pg.rect}
	}
	switch src := source.(type) {
	case *image.NRGBA, *image.RGBA, *image.Gray, *image.Paletted:
		if _, rowBytes, err := imageBufferSize(bounds.Dx(), 6, 8); err != nil || bounds.Dx() > imageBufferLimit()/64 || rowBytes > optimizationBufferLimit {
			return fmt.Errorf("PNG row exceeds platform buffer range")
		}
		if pal, ok := src.(*image.Paletted); !ok || (len(pal.Palette) > 0 && len(pal.Palette) <= 256) {
			workers := innerWorkersFromContext(ctx)
			if workers <= 0 && int64(bounds.Dx())*int64(bounds.Dy()) < 65536 {
				workers = 1
			}
			return gfxgo.EncodePNGContext(ctx, output, src, gfxgo.PNGEncodeOptions{
				CompressionLevel: pngEncodeLevelFromContext(ctx, 5),
				Workers:          workers,
			})
		}
	case *deviceSampleImage:
		if src.byteExact {
			width := bounds.Dx()
			opaque := src.mask == nil && !src.embedded && src.palette == nil
			kind := 6
			if opaque {
				kind = 2
			}
			streamEnc, err := newGFXPNGStreamEncoder(ctx, writer, bounds, 8, kind, nil, nil, false)
			if err != nil {
				return err
			}
			jpxOpaque, _ := src.source.(*jpxSampleImage)
			useJPXRGB := opaque && jpxOpaque != nil && !jpxOpaque.cmyk && len(jpxOpaque.channels) == 3
			var rowBuf []byte
			var rgbBuf []byte
			if useJPXRGB {
				rgbBuf = make([]byte, width*3)
			}
			var jpxScratch jpxRowScratch
			for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
				if err := ctx.Err(); err != nil {
					_ = streamEnc.Close()
					return err
				}
				if err := prepareImageRows(ctx, src, y, y+1); err != nil {
					_ = streamEnc.Close()
					return err
				}
				if useJPXRGB {
					if written, jerr := jpxOpaque.readRowPacked8(ctx, rgbBuf, y, false, &jpxScratch); jerr != nil {
						_ = streamEnc.Close()
						return jerr
					} else if written {
						if err := streamEnc.WriteRGBRows(ctx, rgbBuf, width*3, 1); err != nil {
							_ = streamEnc.Close()
							return err
						}
						continue
					}
				}
				if rowBuf == nil {
					rowBuf = make([]byte, width*4)
				}
				okRow, werr := src.writeRowRGBA8(ctx, rowBuf, y, false)
				if werr != nil {
					_ = streamEnc.Close()
					return werr
				}
				if !okRow {
					written, jerr := pngJPXRow(ctx, rowBuf, src, y, 8, 4, &jpxScratch)
					if jerr != nil {
						_ = streamEnc.Close()
						return jerr
					}
					if !written {
						for x := 0; x < width; x++ {
							if x&4095 == 4095 {
								if err := ctx.Err(); err != nil {
									_ = streamEnc.Close()
									return err
								}
							}
							p := src.NRGBA64At(bounds.Min.X+x, y)
							off := x * 4
							rowBuf[off] = uint8(p.R >> 8)
							rowBuf[off+1] = uint8(p.G >> 8)
							rowBuf[off+2] = uint8(p.B >> 8)
							rowBuf[off+3] = uint8(p.A >> 8)
						}
					}
				}
				if err := streamEnc.WriteRGBARows(ctx, rowBuf, width*4, 1, false); err != nil {
					_ = streamEnc.Close()
					return err
				}
			}
			return streamEnc.Close()
		}
	case *jpxSampleImage:
		if !src.cmyk && !src.ycc && imageByteExact(src) {
			width := bounds.Dx()
			kind, channels := 6, 4
			if src.alpha < 0 {
				if len(src.channels) == 1 {
					kind, channels = 0, 1
				} else {
					kind, channels = 2, 3
				}
			}
			streamEnc, err := newGFXPNGStreamEncoder(ctx, writer, bounds, 8, kind, nil, nil, false)
			if err != nil {
				return err
			}
			rowBuf := make([]byte, streamEnc.RowBytes())
			var jpxScratch jpxRowScratch
			for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
				if err := ctx.Err(); err != nil {
					_ = streamEnc.Close()
					return err
				}
				if err := prepareImageRows(ctx, src, y, y+1); err != nil {
					_ = streamEnc.Close()
					return err
				}
				var written bool
				var jerr error
				if (channels == 1 && len(src.channels) == 1) || (channels == 3 && len(src.channels) == 3) || (channels == 4 && len(src.channels) == 3) {
					written, jerr = src.readRowPacked8(ctx, rowBuf, y, channels == 4, &jpxScratch)
				} else {
					written, jerr = pngJPXRow(ctx, rowBuf, src, y, 8, channels, &jpxScratch)
				}
				if jerr != nil {
					_ = streamEnc.Close()
					return jerr
				}
				if !written {
					for x := 0; x < width; x++ {
						if x&4095 == 4095 {
							if err := ctx.Err(); err != nil {
								_ = streamEnc.Close()
								return err
							}
						}
						p := src.NRGBA64At(bounds.Min.X+x, y)
						off := x * channels
						rowBuf[off] = uint8(p.R >> 8)
						if channels >= 3 {
							rowBuf[off+1] = uint8(p.G >> 8)
							rowBuf[off+2] = uint8(p.B >> 8)
						}
						if channels == 4 {
							rowBuf[off+3] = uint8(p.A >> 8)
						}
					}
				}
				if err := streamEnc.WritePackedRow(rowBuf); err != nil {
					_ = streamEnc.Close()
					return err
				}
			}
			return streamEnc.Close()
		}
	}
	if pal, ok := source.ColorModel().(color.Palette); ok && len(pal) > 0 && len(pal) <= 256 {
		if palImg, ok := source.(image.PalettedImage); ok {
			palNRGBA := make([]color.NRGBA, len(pal))
			for idx, entry := range pal {
				p := imageNRGBASample(entry)
				palNRGBA[idx] = color.NRGBA{R: uint8(p.R >> 8), G: uint8(p.G >> 8), B: uint8(p.B >> 8), A: uint8(p.A >> 8)}
			}
			depth := 8
			switch {
			case len(palNRGBA) <= 2:
				depth = 1
			case len(palNRGBA) <= 4:
				depth = 2
			case len(palNRGBA) <= 16:
				depth = 4
			}
			streamEnc, err := newGFXPNGStreamEncoder(ctx, writer, bounds, depth, 3, palNRGBA, nil, false)
			if err != nil {
				return err
			}
			row := make([]byte, streamEnc.RowBytes())
			width := bounds.Dx()
			for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
				if err := ctx.Err(); err != nil {
					_ = streamEnc.Close()
					return err
				}
				if depth == 8 {
					for x := 0; x < width; x++ {
						if x&4095 == 4095 {
							if err := ctx.Err(); err != nil {
								_ = streamEnc.Close()
								return err
							}
						}
						row[x] = palImg.ColorIndexAt(bounds.Min.X+x, y)
					}
				} else {
					clear(row)
					for x := 0; x < width; x++ {
						if x&4095 == 4095 {
							if err := ctx.Err(); err != nil {
								_ = streamEnc.Close()
								return err
							}
						}
						setPackedSample(row, int64(x), depth, uint16(palImg.ColorIndexAt(bounds.Min.X+x, y)))
					}
				}
				if err := streamEnc.WritePackedRow(row); err != nil {
					_ = streamEnc.Close()
					return err
				}
			}
			return streamEnc.Close()
		}
	}
	if _, rowBytes, err := imageBufferSize(bounds.Dx(), 6, 8); err != nil || bounds.Dx() > imageBufferLimit()/64 || rowBytes > optimizationBufferLimit {
		return fmt.Errorf("PNG row exceeds platform buffer range")
	}
	depth, channels, kind, err := pngSampleFormat(ctx, source)
	if err != nil {
		return err
	}
	sampler, err := newPNGRowSampler(source)
	if err != nil {
		return err
	}
	gray, _ := source.(*mappedGrayImage)
	var grayBytes [256]byte
	if gray != nil && depth == gray.source.depth && depth < 8 {
		grayBytes = pngGrayByteMap(gray, depth)
	}
	streamEnc, err := newGFXPNGStreamEncoder(ctx, writer, bounds, depth, kind, nil, nil, false)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = streamEnc.Close()
		}
	}()
	pixelBytes := max(1, channels*depth/8)
	row := make([]byte, streamEnc.RowBytes())
	var jpxScratch jpxRowScratch
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sampler.prepare(ctx, y); err != nil {
			return err
		}
		if gray != nil {
			if err := pngGrayRow(ctx, row, gray, y, depth, &grayBytes); err != nil {
				return err
			}
		} else {
			written, err := pngJPXRow(ctx, row, source, y, depth, channels, &jpxScratch)
			if err != nil {
				return err
			}
			if !written {
				for start := bounds.Min.X; start < bounds.Max.X; {
					if err := ctx.Err(); err != nil {
						return err
					}
					end := start + min(4096, bounds.Max.X-start)
					for x := start; x < end; x++ {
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
					start = end
				}
			}
		}
		if err := streamEnc.WritePackedRow(row); err != nil {
			return err
		}
	}
	closed = true
	return streamEnc.Close()
}

// pngColorTypeFromKind 将RFC 2083颜色类型编号映射为gfxgo.PNGColorType枚举
// 入参: kind PNG颜色类型编号（0/2/3/4/6）
// 返回: gfxgo.PNGColorType 色彩类型枚举, int 通道数, bool 是否合法
func pngColorTypeFromKind(kind int) (gfxgo.PNGColorType, int, bool) {
	switch kind {
	case 0:
		return gfxgo.PNGColorGray, 1, true
	case 2:
		return gfxgo.PNGColorRGB, 3, true
	case 3:
		return gfxgo.PNGColorIndexed, 1, true
	case 4:
		return gfxgo.PNGColorGrayAlpha, 2, true
	case 6:
		return gfxgo.PNGColorRGBA, 4, true
	default:
		return gfxgo.PNGColorAuto, 0, false
	}
}

// newGFXPNGStreamEncoder 校验PNG尺寸与行缓冲上限并创建gfxgo流式PNG编码器
// 入参: ctx 取消Context, writer 输出流, bounds 图像边界, depth 位深, kind 颜色类型编号, palette 可选调色板, iccp 可选ICC配置, optimized 是否启用最高压缩级别
// 返回: *gfxgo.PNGStreamEncoder 流式PNG编码器, error 参数或写入错误
func newGFXPNGStreamEncoder(ctx context.Context, writer io.Writer, bounds image.Rectangle, depth, kind int, palette []color.NRGBA, iccp []byte, optimized bool) (*gfxgo.PNGStreamEncoder, error) {
	level := 5
	if optimized {
		level = 9
	} else {
		level = pngEncodeLevelFromContext(ctx, level)
	}
	return newGFXPNGStreamEncoderLevel(ctx, writer, bounds, depth, kind, palette, iccp, level)
}

// newGFXPNGStreamEncoderLevel 按显式压缩级别创建gfxgo流式PNG编码器
// 入参: ctx 取消Context, writer 输出流, bounds 图像边界, depth 位深, kind 颜色类型编号, palette 可选调色板, iccp 可选ICC配置, level zlib压缩级别
// 返回: *gfxgo.PNGStreamEncoder 流式PNG编码器, error 参数或写入错误
func newGFXPNGStreamEncoderLevel(ctx context.Context, writer io.Writer, bounds image.Rectangle, depth, kind int, palette []color.NRGBA, iccp []byte, level int) (*gfxgo.PNGStreamEncoder, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if bounds.Empty() || bounds.Dx() <= 0 || bounds.Dy() <= 0 || int64(bounds.Dx()) > 1<<31-1 || int64(bounds.Dy()) > 1<<31-1 {
		return nil, fmt.Errorf("invalid PNG dimensions")
	}
	ct, channels, ok := pngColorTypeFromKind(kind)
	if !ok {
		return nil, fmt.Errorf("invalid PNG color type")
	}
	stride, _, err := imageSampleSize(bounds.Dx(), 1, channels, depth)
	if err != nil || stride >= imageBufferLimit()/4 || stride > optimizationBufferLimit/4 {
		return nil, fmt.Errorf("PNG row exceeds platform buffer range")
	}
	level = normalizePNGEncodeLevel(level)
	if level == 0 {
		level = 5
	}
	return gfxgo.NewPNGStreamEncoder(pngContextWriter{ctx: ctx, writer: writer}, gfxgo.PNGStreamOptions{
		Width:            bounds.Dx(),
		Height:           bounds.Dy(),
		ColorType:        ct,
		BitDepth:         depth,
		Palette:          palette,
		ICCP:             iccp,
		CompressionLevel: level,
	})
}

// pngJPXRow 使用j2kgo.ReadRowUint8/16批量读取分量行并按采样间隔展开，保留通道顺序、调色板及透明度精度
// 入参: ctx 取消Context, row 输出行, source 图像, y 行坐标, depth 输出位深, channels 输出通道数, scratch 可选调用方局部行缓冲
// 返回: bool 是否完成直接采样, error 读取或取消错误
func pngJPXRow(ctx context.Context, row []byte, source image.Image, y, depth, channels int, scratch *jpxRowScratch) (bool, error) {
	var samples *jpxSampleImage
	embedded := true
	switch s := source.(type) {
	case *jpxSampleImage:
		samples = s
	case *deviceSampleImage:
		if s.mask != nil || s.palette != nil {
			return false, nil
		}
		samples, _ = s.source.(*jpxSampleImage)
		embedded = s.embedded
	}
	if samples == nil || samples.cmyk || len(samples.channels) != 1 && len(samples.channels) != 3 {
		return false, nil
	}
	width := samples.bounds.Dx()
	wantAlpha := channels == 4
	useAlpha := wantAlpha && embedded
	if depth == 8 {
		nCh := len(samples.channels)
		if (nCh == 1 && channels == 1) || (nCh == 3 && (channels == 3 || (channels == 4 && embedded))) {
			return samples.readRowPacked8(ctx, row, y, useAlpha, scratch)
		}
		packedCh := nCh
		if useAlpha {
			packedCh++
		}
		tmp := make([]byte, width*packedCh)
		ok, err := samples.readRowPacked8(ctx, tmp, y, useAlpha, scratch)
		if err != nil || !ok {
			return ok, err
		}
		switch {
		case nCh == 1 && channels == 3:
			for x := range width {
				v := tmp[x]
				off := x * 3
				row[off], row[off+1], row[off+2] = v, v, v
			}
		case nCh == 1 && channels == 4:
			for x := range width {
				var v, a byte
				if useAlpha {
					v, a = tmp[x*2], tmp[x*2+1]
				} else {
					v, a = tmp[x], 255
				}
				off := x * 4
				row[off], row[off+1], row[off+2], row[off+3] = v, v, v, a
			}
		case nCh == 3 && channels == 4:
			for x := range width {
				si, di := x*3, x*4
				row[di], row[di+1], row[di+2], row[di+3] = tmp[si], tmp[si+1], tmp[si+2], 255
			}
		}
		return true, nil
	}
	if depth != 16 {
		return false, nil
	}
	nCh := len(samples.channels)
	packedCh := nCh
	if useAlpha {
		packedCh++
	}
	tmp16 := make([]uint16, width*packedCh)
	ok, err := samples.readRowPacked16(ctx, tmp16, y, useAlpha, scratch)
	if err != nil || !ok {
		return ok, err
	}
	switch {
	case nCh == 1 && channels == 1:
		for x := range width {
			binary.BigEndian.PutUint16(row[x*2:], tmp16[x])
		}
	case nCh == 1 && channels == 3:
		for x := range width {
			v := tmp16[x]
			off := x * 6
			binary.BigEndian.PutUint16(row[off:], v)
			binary.BigEndian.PutUint16(row[off+2:], v)
			binary.BigEndian.PutUint16(row[off+4:], v)
		}
	case nCh == 1 && channels == 4:
		for x := range width {
			var v, a uint16
			if useAlpha {
				v, a = tmp16[x*2], tmp16[x*2+1]
			} else {
				v, a = tmp16[x], 65535
			}
			off := x * 8
			binary.BigEndian.PutUint16(row[off:], v)
			binary.BigEndian.PutUint16(row[off+2:], v)
			binary.BigEndian.PutUint16(row[off+4:], v)
			binary.BigEndian.PutUint16(row[off+6:], a)
		}
	case nCh == 3 && channels == 3:
		for x := range width {
			si, di := x*3, x*6
			binary.BigEndian.PutUint16(row[di:], tmp16[si])
			binary.BigEndian.PutUint16(row[di+2:], tmp16[si+1])
			binary.BigEndian.PutUint16(row[di+4:], tmp16[si+2])
		}
	case nCh == 3 && channels == 4:
		for x := range width {
			var r, g, b, a uint16
			if useAlpha {
				si := x * 4
				r, g, b, a = tmp16[si], tmp16[si+1], tmp16[si+2], tmp16[si+3]
			} else {
				si := x * 3
				r, g, b, a = tmp16[si], tmp16[si+1], tmp16[si+2], 65535
			}
			di := x * 8
			binary.BigEndian.PutUint16(row[di:], r)
			binary.BigEndian.PutUint16(row[di+2:], g)
			binary.BigEndian.PutUint16(row[di+4:], b)
			binary.BigEndian.PutUint16(row[di+6:], a)
		}
	default:
		return false, nil
	}
	return true, nil
}

// pngSampleFormat 按颜色模型选择无损位深，已知不透明时省略透明度通道
// 入参: ctx 取消Context, source 图像
// 返回: int 位深, int 通道数, int PNG颜色类型, error 取消错误
func pngSampleFormat(ctx context.Context, source image.Image) (int, int, int, error) {
	depth := 16
	model := source.ColorModel()
	if model == color.GrayModel || model == color.NRGBAModel || model == color.RGBAModel {
		depth = 8
	}
	if model == color.GrayModel || model == color.Gray16Model {
		if gray, ok := source.(*mappedGrayImage); ok && gray.byteExact {
			for _, bits := range []int{1, 2, 4} {
				step := uint16(65535 / (1<<bits - 1))
				exact := true
				for _, value := range gray.lookup[:1<<gray.source.depth] {
					if value%step != 0 {
						exact = false
						break
					}
				}
				if exact {
					return bits, 1, 0, nil
				}
			}
		}
		return depth, 1, 0, nil
	}
	switch s := source.(type) {
	case *image.CMYK, *image.YCbCr, *packedCMYKImage:
		return depth, 3, 2, nil
	case *image.NRGBA, *image.NRGBA64, *image.RGBA64, *image.NYCbCrA, *image.Paletted, *pngPrecisionImage:
		opaque, err := imageOpaqueContext(ctx, s)
		if err != nil {
			return 0, 0, 0, err
		}
		if opaque {
			return depth, 3, 2, nil
		}
	case *deviceSampleImage:
		if s.mask == nil && !s.embedded && s.palette == nil {
			return depth, 3, 2, nil
		}
	case *jpxSampleImage:
		if s.alpha < 0 {
			return depth, 3, 2, nil
		}
	}
	return depth, 4, 6, nil
}

// pngGrayByteMap 将同位深的灰度映射合并为逐字节查找表
// 入参: source 紧凑灰度图像, depth 输出位深
// 返回: [256]byte 字节映射表
func pngGrayByteMap(source *mappedGrayImage, depth int) (lookup [256]byte) {
	maximum := uint16(1<<depth - 1)
	step := uint16(65535 / maximum)
	for n := range lookup {
		for shift := 8 - depth; shift >= 0; shift -= depth {
			value := source.lookup[uint16(n>>shift)&maximum] / step
			lookup[n] |= byte(value << shift)
		}
	}
	return lookup
}

// pngGrayRow 按输出位深直接映射样本行，不展开整幅灰度图像
// 入参: ctx 取消Context, row 输出行, source 紧凑图像, y 源行坐标, depth 输出位深, lookup 字节映射表
// 返回: error 取消错误
func pngGrayRow(ctx context.Context, row []byte, source *mappedGrayImage, y, depth int, lookup *[256]byte) error {
	width := source.Bounds().Dx()
	input := source.source.data[(y-source.Bounds().Min.Y)*source.source.stride:]
	if depth < 8 {
		if depth == source.source.depth {
			for n := range row {
				if n&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				row[n] = lookup[input[n]]
			}
		} else {
			clear(row)
			step := uint16(65535 / (1<<depth - 1))
			for x := 0; x < width; x++ {
				if x&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				value := source.lookup[packedSample(input, int64(x), source.source.depth)] / step
				setPackedSample(row, int64(x), depth, value)
			}
		}
		if remainder := width % (8 / depth) * depth; remainder != 0 {
			row[len(row)-1] &= byte(0xff << (8 - remainder))
		}
		return ctx.Err()
	}
	for x := 0; x < width; x++ {
		if x&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		value := source.lookup[packedSample(input, int64(x), source.source.depth)]
		if depth == 8 {
			row[x] = byte(value >> 8)
		} else {
			binary.BigEndian.PutUint16(row[2*x:], value)
		}
	}
	return ctx.Err()
}

// newPNGRowSampler 为颜色及遮罩建立独立缓存，其他图像保留直接采样
// 入参: source 图像
// 返回: pngRowSampler 行采样器, error 行缓冲尺寸错误
func newPNGRowSampler(source image.Image) (pngRowSampler, error) {
	s := pngRowSampler{source: source}
	device, ok := source.(*deviceSampleImage)
	if !ok {
		return s, nil
	}
	s.device = device
	var err error
	if r, ok := device.source.(*imageResample); ok {
		s.colors, err = newPNGResampleRows(r)
		if err != nil {
			return s, err
		}
	}
	if device.mask != nil {
		s.mask, err = newPNGResampleRows(device.mask)
	}
	return s, err
}

// newPNGResampleRows 为双线性插值建立有界行缓存，不改变超限图像的精度
// 入参: r 重采样图像
// 返回: *pngResampleRows 可选缓存, error 无效源尺寸
func newPNGResampleRows(r *imageResample) (*pngResampleRows, error) {
	if !r.interpolate || r.bounds == r.source.Bounds() {
		return nil, nil
	}
	switch raw := r.source.(type) {
	case *image.CMYK, *packedCMYKImage, *packedDeviceNImage, *imageResample:
		return nil, nil
	case *jpxSampleImage:
		if raw.cmyk || len(raw.channels) > 4 {
			return nil, nil
		}
	}
	b := r.source.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 || r.bounds.Dx() <= 0 || r.bounds.Dy() <= 0 {
		return nil, fmt.Errorf("invalid PNG resampling dimensions")
	}
	if b.Dx() > pngRowCacheLimit/16 || r.bounds.Dx() > (pngRowCacheLimit-b.Dx()*16)/24 {
		return nil, nil
	}
	s := &pngResampleRows{resample: r}
	s.rows = [2][]color.RGBA64{make([]color.RGBA64, b.Dx()), make([]color.RGBA64, b.Dx())}
	s.x = make([]pngSampleColumn, r.bounds.Dx())
	for index := range s.x {
		coordinate := (float64(index)+.5)*float64(b.Dx())/float64(r.bounds.Dx()) - .5
		left := int(math.Floor(coordinate))
		s.x[index] = pngSampleColumn{left: min(b.Dx()-1, max(0, left)), right: min(b.Dx()-1, max(0, left+1)), weight: coordinate - float64(left)}
	}
	return s, nil
}

// pngInterpolate 按原有累加顺序插值非负样本，保留半值向上舍入
// 入参: a 左上样本, b 右上样本, c 左下样本, d 右下样本, x 横向比例, y 纵向比例
// 返回: uint16 插值样本
func pngInterpolate(a, b, c, d uint16, x, y float64) uint16 {
	value := float64(a) * (1 - x) * (1 - y)
	value += float64(b) * x * (1 - y)
	value += float64(c) * (1 - x) * y
	value += float64(d) * x * y
	integer := uint16(value)
	if value-float64(integer) >= .5 {
		integer++
	}
	return integer
}

// readRGBA64SourceRow 批量将常见图像源单行提取为16位预乘color.RGBA64切片，消除逐像素虚调用
// 入参: ctx 取消Context, dst 目标行切片, src 源图像, b 源边界, sy 源行绝对纵坐标
// 返回: error 取消错误
func readRGBA64SourceRow(ctx context.Context, dst []color.RGBA64, src image.Image, b image.Rectangle, sy int) error {
	w := len(dst)
	if w == 0 {
		return nil
	}
	switch s := src.(type) {
	case *image.NRGBA:
		row := s.Pix[s.PixOffset(b.Min.X, sy):]
		for x := range w {
			off := x * 4
			a := row[off+3]
			if a == 255 {
				dst[x] = color.RGBA64{R: uint16(row[off]) * 257, G: uint16(row[off+1]) * 257, B: uint16(row[off+2]) * 257, A: 65535}
			} else if a == 0 {
				dst[x] = color.RGBA64{}
			} else {
				a32 := uint32(a)
				dst[x] = color.RGBA64{
					R: uint16(uint32(row[off]) * 257 * a32 / 255),
					G: uint16(uint32(row[off+1]) * 257 * a32 / 255),
					B: uint16(uint32(row[off+2]) * 257 * a32 / 255),
					A: uint16(a) * 257,
				}
			}
		}
		return ctx.Err()
	case *image.RGBA:
		row := s.Pix[s.PixOffset(b.Min.X, sy):]
		for x := range w {
			off := x * 4
			dst[x] = color.RGBA64{R: uint16(row[off]) * 257, G: uint16(row[off+1]) * 257, B: uint16(row[off+2]) * 257, A: uint16(row[off+3]) * 257}
		}
		return ctx.Err()
	case *packedRGB8Image:
		row := s.data[(sy-b.Min.Y)*s.stride:]
		for x := range w {
			off := x * 3
			dst[x] = color.RGBA64{R: uint16(row[off]) * 257, G: uint16(row[off+1]) * 257, B: uint16(row[off+2]) * 257, A: 65535}
		}
		return ctx.Err()
	case *image.Gray:
		row := s.Pix[s.PixOffset(b.Min.X, sy):]
		for x := range w {
			v := uint16(row[x]) * 257
			dst[x] = color.RGBA64{R: v, G: v, B: v, A: 65535}
		}
		return ctx.Err()
	case *image.Gray16:
		row := s.Pix[s.PixOffset(b.Min.X, sy):]
		for x := range w {
			v := uint16(row[x*2])<<8 | uint16(row[x*2+1])
			dst[x] = color.RGBA64{R: v, G: v, B: v, A: 65535}
		}
		return ctx.Err()
	case *image.YCbCr:
		yRow := s.Y[s.YOffset(b.Min.X, sy):]
		cOff := s.COffset(b.Min.X, sy)
		cbRow, crRow := s.Cb[cOff:], s.Cr[cOff:]
		shiftX := uint(0)
		switch s.SubsampleRatio {
		case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
			shiftX = 1
		case image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410:
			shiftX = 2
		}
		cBaseX := b.Min.X >> shiftX
		for x := range w {
			ci := ((b.Min.X + x) >> shiftX) - cBaseX
			yy1 := int32(yRow[x]) * 0x10101
			cb1 := int32(cbRow[ci]) - 128
			cr1 := int32(crRow[ci]) - 128
			r := yy1 + 91881*cr1
			if uint32(r)&0xff000000 == 0 {
				r >>= 8
			} else {
				r = ^(r >> 31) & 0xffff
			}
			g := yy1 - 22554*cb1 - 46802*cr1
			if uint32(g)&0xff000000 == 0 {
				g >>= 8
			} else {
				g = ^(g >> 31) & 0xffff
			}
			bl := yy1 + 116130*cb1
			if uint32(bl)&0xff000000 == 0 {
				bl >>= 8
			} else {
				bl = ^(bl >> 31) & 0xffff
			}
			dst[x] = color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(bl), A: 65535}
		}
		return ctx.Err()
	case *jpxSampleImage:
		if !s.cmyk && (len(s.channels) == 1 || len(s.channels) == 3) {
			hasAlpha := s.alpha >= 0
			ch := len(s.channels)
			if hasAlpha {
				ch++
			}
			tmp := make([]uint16, w*ch)
			ok, err := s.readRowPacked16(ctx, tmp, sy, hasAlpha, nil)
			if err != nil {
				return err
			}
			if ok {
				if len(s.channels) == 1 {
					if hasAlpha {
						for x := range w {
							v := tmp[x*2]
							a := tmp[x*2+1]
							if a == 65535 {
								dst[x] = color.RGBA64{R: v, G: v, B: v, A: 65535}
							} else if a == 0 {
								dst[x] = color.RGBA64{}
							} else {
								pv := uint16(uint32(v) * uint32(a) / 65535)
								dst[x] = color.RGBA64{R: pv, G: pv, B: pv, A: a}
							}
						}
					} else {
						for x := range w {
							v := tmp[x]
							dst[x] = color.RGBA64{R: v, G: v, B: v, A: 65535}
						}
					}
					return ctx.Err()
				}
				if hasAlpha {
					for x := range w {
						off := x * 4
						a := tmp[off+3]
						if a == 65535 {
							dst[x] = color.RGBA64{R: tmp[off], G: tmp[off+1], B: tmp[off+2], A: 65535}
						} else if a == 0 {
							dst[x] = color.RGBA64{}
						} else {
							a32 := uint32(a)
							dst[x] = color.RGBA64{
								R: uint16(uint32(tmp[off]) * a32 / 65535),
								G: uint16(uint32(tmp[off+1]) * a32 / 65535),
								B: uint16(uint32(tmp[off+2]) * a32 / 65535),
								A: a,
							}
						}
					}
				} else {
					for x := range w {
						off := x * 3
						dst[x] = color.RGBA64{R: tmp[off], G: tmp[off+1], B: tmp[off+2], A: 65535}
					}
				}
				return ctx.Err()
			}
		}
	}
	for x := range w {
		if x&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		dst[x] = imageRGBA64At(src, b.Min.X+x, sy)
	}
	return ctx.Err()
}

// reset 重置sYCC色度行缓存有效性并在容量超限时释放过大切片，便于跨图安全复用
// 入参: maxKeep 允许保留的单个切片字节上限，非正数表示不裁剪容量
func (s *jpxRowScratch) reset(maxKeep int) {
	s.yccValid8 = [2]bool{}
	s.yccValid16 = [2]bool{}
	if maxKeep <= 0 {
		return
	}
	if cap(s.buf8) > maxKeep {
		s.buf8 = nil
	}
	if cap(s.buf16)*2 > maxKeep {
		s.buf16 = nil
	}
	if cap(s.tmp8) > maxKeep {
		s.tmp8 = nil
	}
	for i := range s.yccRow8 {
		if cap(s.yccRow8[i]) > maxKeep {
			s.yccRow8[i] = nil
		}
		if cap(s.yccRow16[i])*2 > maxKeep {
			s.yccRow16[i] = nil
		}
	}
}

// ColorModel 返回十六位非预乘sRGB颜色模型
// 返回: color.Model 颜色模型
func (j *jpegCMYKImage) ColorModel() color.Model {
	return color.NRGBA64Model
}

// Bounds 返回原点归一化后的图像边界
// 返回: image.Rectangle 图像边界
func (j *jpegCMYKImage) Bounds() image.Rectangle {
	return j.bounds
}

// At 按内置印刷配置读取像素sRGB颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 十六位非预乘颜色
func (j *jpegCMYKImage) At(x, y int) color.Color {
	return imageNRGBA64At(j.source, j.origin.X+x, j.origin.Y+y)
}

// RGBA64At 按内置印刷配置读取像素十六位预乘颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 十六位预乘颜色
func (j *jpegCMYKImage) RGBA64At(x, y int) color.RGBA64 {
	return imageRGBA64At(j.source, j.origin.X+x, j.origin.Y+y)
}

// matchStream 判断缓存槽是否对应同一段底层JPX码流字节切片
// 入参: stream 码流切片
// 返回: bool 是否匹配
func (s *jpxDecoderSlot) matchStream(stream []byte) bool {
	if len(stream) == 0 || len(s.stream) != len(stream) {
		return false
	}
	return &s.stream[0] == &stream[0] || bytes.Equal(s.stream, stream)
}

// cachedLossless 返回同码流已缓存的无损标志与最大分量位深
// 入参: stream 码流切片
// 返回: bool 是否无损, int 最大位深, bool 是否命中缓存
func (s *jpxDecoderSlot) cachedLossless(stream []byte) (bool, int, bool) {
	if s == nil || len(stream) == 0 {
		return false, 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.losslessKnown || !s.matchStream(stream) {
		return false, 0, false
	}
	return s.lossless, s.maxBits, true
}

// storeLossless 缓存无损检测结果并保留已解析解码器供同Image后续解码复用
// 入参: stream 码流切片, maxBytes 预算上限, workers 解码并发度, decoder 已打开解码器, lossless 是否无损, maxBits 最大位深
// 返回: bool 是否已接管解码器所有权
func (s *jpxDecoderSlot) storeLossless(stream []byte, maxBytes int64, workers int, decoder *j2kgo.Decoder, lossless bool, maxBits int) bool {
	if s == nil || len(stream) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.decoder != nil && s.decoder != decoder {
		_ = s.decoder.Close()
		s.decoder = nil
	}
	s.stream = stream
	s.maxBytes = maxBytes
	s.workers = workers
	s.losslessKnown = true
	s.lossless = lossless
	s.maxBits = maxBits
	s.decoder = decoder
	return decoder != nil
}

// recordNonLossless 记录已确认非可逆JPX码流的无损判定结果，避免后续重复打开解码器
// 入参: stream 码流切片, info 码流头信息
func (s *jpxDecoderSlot) recordNonLossless(stream []byte, info j2kgo.Info) {
	if s == nil || len(stream) == 0 {
		return
	}
	maxBits := 0
	for _, component := range info.Components {
		if int(component.Precision) > maxBits {
			maxBits = int(component.Precision)
		}
	}
	s.mu.Lock()
	if !s.losslessKnown {
		s.stream = stream
		s.losslessKnown = true
		s.lossless = false
		s.maxBits = maxBits
	}
	s.mu.Unlock()
}

// takeDecoder 消费并移交与当前码流及预算配置匹配的已解析解码器，避免重复解析头部与包索引
// 入参: stream 码流切片, maxBytes 预算上限, workers 解码并发度
// 返回: *j2kgo.Decoder 可复用解码器，未命中时返回nil
func (s *jpxDecoderSlot) takeDecoder(stream []byte, maxBytes int64, workers int) *j2kgo.Decoder {
	if s == nil || len(stream) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.decoder == nil || !s.matchStream(stream) || s.maxBytes != maxBytes || s.workers != workers {
		return nil
	}
	decoder := s.decoder
	s.decoder = nil
	return decoder
}

// isYCbCr 按与标准JPEG解码器一致的规则判定3通道帧是否采用YCbCr颜色模型
// 返回: bool 是否为YCbCr颜色模型
func (f jpegFrame) isYCbCr() bool {
	if f.components != 3 {
		return false
	}
	if f.hasJFIF {
		return true
	}
	if f.hasAdobe && f.adobe == 0 {
		return false
	}
	return !(f.compIDs[0] == 'R' && f.compIDs[1] == 'G' && f.compIDs[2] == 'B')
}

// sampleSize 校验JPEG解码器的采样平面、黑色通道、渐进系数及流内存预算
// 入参: maxBytes 流解压字节上限，非正数表示仅校验平台缓冲上限
// 返回: error 不可分配的缓冲尺寸或超限错误
func (f jpegFrame) sampleSize(maxBytes int64) error {
	if f.components != 1 && f.components != 3 && f.components != 4 {
		return fmt.Errorf("invalid JPEG component count")
	}
	if f.width <= 0 || f.height <= 0 {
		return fmt.Errorf("invalid JPEG dimensions")
	}
	if f.components == 1 {
		f.sampling[0] = [2]int{1, 1}
	}
	maxH, maxV := 1, 1
	for n := 0; n < f.components; n++ {
		h, v := f.sampling[n][0], f.sampling[n][1]
		if h < 1 || h > 4 || v < 1 || v > 4 {
			return fmt.Errorf("invalid JPEG sampling factors")
		}
		maxH, maxV = max(maxH, h), max(maxV, v)
	}
	budget := imageCompositeBudget(maxBytes)
	limit := int64(imageBufferLimit())
	overflow := func(msg string) error {
		if budget > 0 {
			return fmt.Errorf("%w: JPEG sample buffer exceeds limit", ErrStreamLimitExceeded)
		}
		return fmt.Errorf("%s", msg)
	}
	if int64(f.width) > math.MaxInt64-int64(8*maxH) || int64(f.height) > math.MaxInt64-int64(8*maxV) {
		return overflow("JPEG sample size exceeds platform buffer range")
	}
	columns := (int64(f.width) + int64(8*maxH) - 1) / int64(8*maxH)
	rows := (int64(f.height) + int64(8*maxV) - 1) / int64(8*maxV)
	width, height := columns*int64(8*maxH), rows*int64(8*maxV)
	if width > math.MaxInt64/height {
		return overflow("JPEG sample size exceeds platform buffer range")
	}
	size := width * height
	imgBytes := size
	if budget > 0 && imgBytes > budget {
		return fmt.Errorf("%w: JPEG sample buffer exceeds limit", ErrStreamLimitExceeded)
	}
	sampleOverLimit := size > limit
	if f.components > 1 {
		chromaWidth, chromaHeight := width, height
		if f.sampling[1] == f.sampling[2] && f.sampling[0] == [2]int{maxH, maxV} {
			chromaWidth = columns * int64(8*f.sampling[1][0])
			chromaHeight = rows * int64(8*f.sampling[1][1])
		}
		chromaSize := chromaWidth * chromaHeight
		if f.components == 4 {
			if size > math.MaxInt64-imgBytes {
				return overflow("JPEG sample size exceeds platform buffer range")
			}
			imgBytes += size
		}
		if chromaSize > (math.MaxInt64-imgBytes)/2 {
			return overflow("JPEG sample size exceeds platform buffer range")
		}
		imgBytes += 2 * chromaSize
		if budget > 0 && imgBytes > budget {
			return fmt.Errorf("%w: JPEG sample buffer exceeds limit", ErrStreamLimitExceeded)
		}
		if imgBytes > limit {
			sampleOverLimit = true
		}
	}
	total := imgBytes
	progOverLimit := false
	if f.progressive {
		for n := 0; n < f.components; n++ {
			pw, ph := columns*int64(8*f.sampling[n][0]), rows*int64(8*f.sampling[n][1])
			if pw > math.MaxInt64/4/ph {
				return overflow("JPEG progressive coefficient size exceeds platform buffer range")
			}
			progSize := pw * ph * 4
			if progSize > math.MaxInt64-total {
				return overflow("JPEG progressive coefficient size exceeds platform buffer range")
			}
			total += progSize
			if budget > 0 && total > budget {
				return fmt.Errorf("%w: JPEG sample buffer exceeds limit", ErrStreamLimitExceeded)
			}
			if total > limit {
				progOverLimit = true
			}
		}
	}
	if sampleOverLimit {
		return fmt.Errorf("JPEG sample size exceeds platform buffer range")
	}
	if progOverLimit {
		return fmt.Errorf("JPEG progressive coefficient size exceeds platform buffer range")
	}
	return nil
}

// encodedImageDimensions 在取消Context内只读取单层JPEG、JPEG2000、JBIG2或JXL图像头，不为无效字典推测尺寸
// 入参: ctx 取消Context, stream 图像编码流
// 返回: int 编码宽度, int 编码高度, error 不可确定的尺寸、编码或取消错误
func (r *Reader) encodedImageDimensions(ctx context.Context, stream *Stream) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	filters, _, err := stream.filterChain(r)
	if err != nil {
		return 0, 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if len(filters) == 1 {
		maxBytes, _ := effectiveStreamLimits(r, stream)
		pixelLimit := imageRecoveryPixelLimit(maxBytes)
		switch filters[0] {
		case Name("DCTDecode"):
			w, h, err := jpegHeaderDimensionsContext(ctx, stream.Data)
			if err != nil {
				return 0, 0, err
			}
			if h <= 0 || w <= 0 || int64(w) > pixelLimit/int64(h) {
				return 0, 0, fmt.Errorf("JPEG dimension recovery exceeds sample budget")
			}
			return w, h, nil
		case Name("JPXDecode"):
			data, err := jpxCodestream(stream.Data)
			if err != nil {
				return 0, 0, err
			}
			if err := ctx.Err(); err != nil {
				return 0, 0, err
			}
			width, height, _, err := jpxSize(data)
			if err == nil && (height <= 0 || width <= 0 || int64(width) > pixelLimit/int64(height)) {
				return 0, 0, fmt.Errorf("JPEG2000 dimension recovery exceeds sample budget")
			}
			return width, height, err
		case Name("JBIG2Decode"):
			w, h, err := jbig2HeaderDimensions(stream.Data)
			if err == nil && (h <= 0 || w <= 0 || int64(w) > pixelLimit/int64(h)) {
				return 0, 0, fmt.Errorf("JBIG2 dimension recovery exceeds sample budget")
			}
			return w, h, err
		case Name("JXLDecode"):
			return jxlEncodedDimensions(ctx, stream.Data, maxBytes)
		}
	}
	return 0, 0, fmt.Errorf("image encoding has no independent dimensions")
}

// jpxSpaceComponents 推导JPEG2000颜色空间的源通道数及索引标志，不解码配置流
// 入参: space 已解析颜色空间
// 返回: int 源颜色通道数，未知资源名返回零, bool 是否为索引色
func (r *Reader) jpxSpaceComponents(space Object) (int, bool) {
	switch value := space.(type) {
	case Name:
		switch value {
		case "DeviceGray":
			return 1, false
		case "DeviceRGB":
			return 3, false
		case "DeviceCMYK":
			return 4, false
		}
	case Array:
		if len(value) == 0 {
			return 0, false
		}
		switch value[0] {
		case Name("Indexed"):
			if len(value) == 4 {
				return 1, true
			}
		case Name("CalGray"):
			if len(value) == 2 {
				return 1, false
			}
		case Name("Separation"):
			if len(value) == 4 {
				return 1, false
			}
		case Name("CalRGB"), Name("Lab"):
			if len(value) == 2 {
				return 3, false
			}
		case Name("ICCBased"):
			if _, n, err := r.iccProfileStream(value); err == nil {
				return int(n), false
			}
		case Name("DeviceN"):
			if names, _, err := r.deviceNColorants(value); err == nil {
				return len(names), false
			}
		}
	}
	return 0, false
}

// jpxDefaults 在取消Context内读取JPEG2000颜色通道真实位深及容器颜色声明，按PDF标准选择回退空间
// 入参: ctx 取消Context, stream 图像流, explicitSpace 已解析的显式颜色空间
// 返回: int 位深, Object 颜色空间, error 容器、颜色或取消错误
func (r *Reader) jpxDefaults(ctx context.Context, stream *Stream, explicitSpace Object) (int, Object, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	filters, parameters, err := stream.filterChain(r)
	if err != nil || len(filters) == 0 || filters[len(filters)-1] != Name("JPXDecode") {
		return 0, nil, err
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	data := stream.Data
	if len(filters) > 1 {
		data, err = r.DecodeStreamContext(ctx, &Stream{Dictionary: Dictionary{"Filter": filters[:len(filters)-1], "DecodeParms": parameters[:len(parameters)-1]}, Data: data, maxStreamBytes: stream.maxStreamBytes, maxFilterChain: stream.maxFilterChain})
		if err != nil {
			return 0, nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	code, err := jpxCodestream(data)
	if err != nil {
		return 0, nil, err
	}
	_, _, count, err := jpxSize(code)
	if err != nil {
		return 0, nil, err
	}
	compBits, err := jpxCodestreamDepth(code, count)
	if err != nil {
		return 0, nil, err
	}
	space, _, err := r.jpxColorSpace(ctx, data, stream.Dictionary, count)
	if err != nil {
		return 0, nil, err
	}
	effectiveSpace := explicitSpace
	if effectiveSpace == nil {
		effectiveSpace = space
	}
	colorCount, indexed := r.jpxSpaceComponents(effectiveSpace)
	masked := false
	if value, err := r.resolveOptional(stream.Dictionary["SMaskInData"]); err == nil {
		if mode, ok := value.(Integer); ok && mode != 0 {
			masked = true
		}
	}
	depths, err := jpxChannelPrecisions(data, compBits, colorCount, explicitSpace != nil, indexed, masked)
	if err != nil {
		return 0, nil, err
	}
	depth := 0
	for _, bits := range depths {
		depth = max(depth, bits)
	}
	return depth, space, ctx.Err()
}

// jpxColorSpace 按颜色声明优先级和近似程度选择空间，未支持时按通道数回退
// 入参: ctx 取消Context, data 容器数据, dict 图像字典, count 码流通道数
// 返回: Object 颜色空间, bool 是否使用sYCC, error 容器或取消错误
func (r *Reader) jpxColorSpace(ctx context.Context, data []byte, dict Dictionary, count int) (Object, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	space, err := r.resolveOptional(dict["ColorSpace"])
	if err != nil {
		return nil, false, err
	}
	if space != nil {
		return nil, false, nil
	}
	var specifications [][]byte
	var definitions []byte
	if len(data) >= 12 && bytes.Equal(data[:12], []byte{0, 0, 0, 12, 'j', 'P', ' ', ' ', 13, 10, 135, 10}) {
		err := walkJPXBoxes(data, func(name string, payload []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if name != "jp2h" {
				return nil
			}
			return walkJPXBoxes(payload, func(name string, payload []byte) error {
				switch name {
				case "colr":
					if len(payload) < 3 {
						return fmt.Errorf("invalid JPEG2000 color specification")
					}
					specifications = append(specifications, payload)
				case "cmap":
					if len(payload) == 0 || len(payload)%4 != 0 {
						return fmt.Errorf("invalid JPEG2000 component mapping")
					}
					count = len(payload) / 4
				case "cdef":
					if len(payload) < 2 || len(payload) != 2+6*int(binary.BigEndian.Uint16(payload)) {
						return fmt.Errorf("invalid JPEG2000 channel definition")
					}
					definitions = payload[2:]
				}
				return nil
			})
		})
		if err != nil {
			return nil, false, err
		}
	}
	sort.SliceStable(specifications, func(a, b int) bool {
		x, y := specifications[a], specifications[b]
		if x[1] != y[1] {
			return int8(x[1]) > int8(y[1])
		}
		return x[2] < y[2]
	})
	for _, specification := range specifications {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		switch specification[0] {
		case 1:
			if len(specification) < 7 {
				return nil, false, fmt.Errorf("invalid JPEG2000 enumerated color space")
			}
			code := binary.BigEndian.Uint32(specification[3:])
			switch code {
			case 16, 18:
				return Name("DeviceRGB"), code == 18, nil
			case 17:
				return Name("DeviceGray"), false, nil
			case 12:
				return Name("DeviceCMYK"), false, nil
			}
		case 2, 3:
			profile := specification[3:]
			if len(profile) < 128 {
				if r == nil || r.warning == nil {
					return nil, false, fmt.Errorf("invalid JPEG2000 ICC profile")
				}
				continue
			}
			model := string(profile[16:20])
			var components Integer
			switch model {
			case "GRAY":
				components = 1
			case "RGB ", "Lab ":
				components = 3
			case "CMYK":
				components = 4
			}
			if components == 0 || r == nil {
				continue
			}
			profile = bytes.Clone(profile)
			parsed, err := r.readICCProfileData(ctx, profile, int(components))
			if err != nil {
				if ctx.Err() != nil {
					return nil, false, ctx.Err()
				}
				if isFatalReaderError(err) {
					return nil, false, err
				}
				continue
			}
			if parsed == nil {
				continue
			}
			streamDict := Dictionary{"N": components}
			if model == "Lab " {
				streamDict["Range"] = Array{Integer(0), Integer(100), Integer(-128), Integer(127), Integer(-128), Integer(127)}
			}
			return Array{Name("ICCBased"), &Stream{Dictionary: streamDict, Data: profile, reader: r, cache: r.cache, hasWarning: r.warning != nil}}, false, nil
		}
	}
	if definitions != nil {
		nonColor := make(map[uint16]bool)
		for entry := definitions; len(entry) != 0; entry = entry[6:] {
			kind := binary.BigEndian.Uint16(entry[2:])
			if kind == 1 || kind == 2 || kind == 65535 {
				nonColor[binary.BigEndian.Uint16(entry)] = true
			}
		}
		count -= len(nonColor)
	} else {
		value, err := r.resolveOptional(dict["SMaskInData"])
		if err != nil {
			return nil, false, err
		}
		if mode, ok := value.(Integer); ok && mode != 0 {
			count--
		}
	}
	fallback := map[int]Name{1: "DeviceGray", 3: "DeviceRGB", 4: "DeviceCMYK"}[count]
	if fallback == "" {
		return nil, false, &UnsupportedError{Feature: "JPEG2000 color channel count"}
	}
	return fallback, false, nil
}

// JPEGFile 返回可脱离PDF字典直接显示的JPEG，移除PDF忽略的方向和配置文件
// 返回: []byte 未重编码的JPEG或空值, error 解码参数错误
func (i *Image) JPEGFile() ([]byte, error) {
	return i.JPEGFileContext(context.Background())
}

// JPEGFileContext 返回可直接复用的JPEG，移除显示元数据期间检查取消
// 支持灰度、RGB、exact-sRGB及符合Adobe反相约定的四通道CMYK图像直通，兼容显式默认Decode数组与级联流剥离
// 入参: ctx 取消Context
// 返回: []byte 未重编码的JPEG或空值, error 参数、编码或取消错误
func (i *Image) JPEGFileContext(ctx context.Context) ([]byte, error) {
	return i.JPEGFileWithOptions(ctx, JPEGFileOptions{})
}

// JPEGFileWithOptions 按指定直通选项返回可直接复用的原生JPEG码流，不重编码像素
// 兼容显式默认Decode数组、exact-sRGB、正相CMYK直通及ICCBased配置APP2分片注入
// 入参: ctx 取消Context, options 直通选项
// 返回: []byte 未重编码的JPEG或空值, error 参数、编码或取消错误
func (i *Image) JPEGFileWithOptions(ctx context.Context, options JPEGFileOptions) ([]byte, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, os.ErrClosed
	}
	if i.ImageMask {
		return nil, nil
	}
	colorSpace := normalizeDeviceColorSpace(i.ColorSpace)
	wantComp := 0
	var iccRaw []byte
	switch cs := colorSpace.(type) {
	case Name:
		switch cs {
		case "DeviceGray":
			if !i.isDefaultDecodeRange(1) {
				return nil, nil
			}
			wantComp = 1
		case "DeviceRGB":
			if !i.isDefaultDecodeRange(3) {
				return nil, nil
			}
			wantComp = 3
		case "DeviceCMYK":
			inverted := i.isInvertedCMYKDecode()
			positive := !inverted && options.AllowPositiveCMYK && i.isDefaultDecodeRange(4)
			if !inverted && !positive {
				return nil, nil
			}
			wantComp = 4
		default:
			return nil, nil
		}
	case Array:
		if len(cs) != 2 || cs[0] != Name("ICCBased") || i.reader == nil {
			return nil, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		profStream, n, err := i.reader.iccProfileStream(cs)
		if err != nil || profStream == nil || (n != 1 && n != 3 && n != 4) {
			return nil, nil
		}
		if n != 3 && !options.AllowICCBased {
			return nil, nil
		}
		switch n {
		case 1:
			if !i.isDefaultDecodeRange(1) {
				return nil, nil
			}
		case 3:
			if !i.isDefaultDecodeRange(3) {
				return nil, nil
			}
		case 4:
			inverted := i.isInvertedCMYKDecode()
			positive := !inverted && options.AllowPositiveCMYK && i.isDefaultDecodeRange(4)
			if !inverted && !positive {
				return nil, nil
			}
		}
		profile, perr := i.reader.readICCSourceSpaceContext(ctx, cs, i.effectiveColorSpace)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if perr != nil || profile == nil || profile.lab || profile.ranges != nil || profile.alternate != nil {
			return nil, nil
		}
		exactSRGB := false
		if n == 3 {
			if intent, ierr := i.renderingIntent(); ierr == nil && intent != "AbsoluteColorimetric" && profile.exactSRGB8() {
				exactSRGB = true
			}
		}
		if !exactSRGB && !options.AllowICCBased {
			return nil, nil
		}
		wantComp = int(n)
		if options.AllowICCBased && options.EmbedICC {
			raw, derr := i.reader.DecodeStreamContext(ctx, profStream)
			if derr != nil {
				return nil, derr
			}
			if len(raw) == 0 {
				return nil, nil
			}
			iccRaw = raw
		}
	default:
		return nil, nil
	}
	masked, err := i.HasMask()
	if err != nil || masked {
		return nil, err
	}
	data, params, err := i.encodedFileContext(ctx, "DCTDecode")
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	data, frame, transform, tagged, err := i.jpegReadTransformContext(ctx, data, params)
	if err != nil {
		return nil, err
	}
	if frame.components != wantComp {
		return nil, nil
	}
	reader := func() io.Reader { return bytes.NewReader(data) }
	if wantComp == 4 && !tagged {
		marker := jpegAdobeMarker(transform)
		reader = func() io.Reader {
			return io.MultiReader(bytes.NewReader(data[:2]), bytes.NewReader(marker), bytes.NewReader(data[2:]))
		}
	}
	config, err := jpeg.DecodeConfig(&contextInput{ctx: ctx, reader: reader()})
	if err != nil {
		return nil, err
	}
	if config.Width != i.Width || config.Height != i.Height {
		if i.Warning == nil || !jpegDimensionRecoveryAllowed(i.Width, i.Height, config.Width, config.Height) {
			return nil, fmt.Errorf("JPEG dimensions differ from image dictionary")
		}
		i.Warning(Diagnostic{Message: fmt.Sprintf("JPEG dimensions differ from image dictionary; using complete image data dimensions %dx%d", config.Width, config.Height)})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch wantComp {
	case 1:
	case 3:
		if transform != (config.ColorModel == color.YCbCrModel) {
			return nil, nil
		}
	case 4:
		if config.ColorModel != color.CMYKModel {
			return nil, nil
		}
	default:
		return nil, nil
	}
	cleaned := false
	if frame.displayMetadata {
		data, err = jpegDisplayFileContext(ctx, data)
		if err != nil {
			return nil, err
		}
		cleaned = true
	}
	var inject [][]byte
	if wantComp == 4 && !tagged {
		inject = append(inject, jpegAdobeMarker(transform))
	}
	if len(iccRaw) > 0 {
		segs, ok := jpegICCProfileSegments(iccRaw)
		if !ok {
			return nil, nil
		}
		inject = append(inject, segs...)
	}
	if len(inject) > 0 {
		return jpegInjectAfterSOI(data, inject...), nil
	}
	if cleaned {
		return data, nil
	}
	return bytes.Clone(data), nil
}

// JPXFileContext 剥离外层无损流直接提取原生JPEG2000码流，不执行像素解码
// 入参: ctx 取消Context
// 返回: []byte 原生JPEG2000码流或空值, error 参数、流解码或取消错误
func (i *Image) JPXFileContext(ctx context.Context) ([]byte, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, os.ErrClosed
	}
	if i.ImageMask {
		return nil, nil
	}
	data, _, err := i.encodedFileContext(ctx, "JPXDecode")
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty JPEG2000 stream")
	}
	return bytes.Clone(data), nil
}

// isDefaultDecodeRange 判断Decode数组为空或等于各通道默认[0 1]映射范围
// 入参: components 分量数
// 返回: bool 是否为默认[0 1]映射
func (i *Image) isDefaultDecodeRange(components int) bool {
	if len(i.Decode) == 0 {
		return true
	}
	if len(i.Decode) != components*2 {
		return false
	}
	values, ok, err := i.optionalNumberArray(i.Decode, components*2)
	if err != nil || !ok {
		return false
	}
	for c := range components {
		if values[c*2] != 0 || values[c*2+1] != 1 {
			return false
		}
	}
	return true
}

// isInvertedCMYKDecode 判断解码数组是否为标准四通道反相映射
// 返回: bool 是否为反相四通道解码
func (i *Image) isInvertedCMYKDecode() bool {
	if len(i.Decode) != 8 {
		return false
	}
	values, ok, err := i.optionalNumberArray(i.Decode, 8)
	if err != nil || !ok {
		return false
	}
	return values[0] == 1 && values[1] == 0 && values[2] == 1 && values[3] == 0 && values[4] == 1 && values[5] == 0 && values[6] == 1 && values[7] == 0
}

// jpegTransformContext 解析DCT颜色规则并检查标记扫描取消
// 入参: ctx 取消Context, data JPEG数据, params DCT参数
// 返回: jpegFrame 采样布局, bool 颜色变换, bool Adobe标记, error 参数或取消错误
func (i *Image) jpegTransformContext(ctx context.Context, data []byte, params Dictionary) (jpegFrame, bool, bool, error) {
	frame, adobe, tagged, err := jpegColorInfoContext(ctx, data)
	if err != nil {
		return jpegFrame{}, false, false, err
	}
	components := frame.components
	transform := components == 3
	if tagged {
		if components == 3 && adobe != 0 && adobe != 1 || components == 4 && adobe != 0 && adobe != 2 {
			return jpegFrame{}, false, false, fmt.Errorf("invalid Adobe JPEG color transform")
		}
		transform = adobe != 0
	} else if (components == 3 || components == 4) && params["ColorTransform"] != nil {
		value, err := i.reader.resolveOptional(params["ColorTransform"])
		if err != nil {
			return jpegFrame{}, false, false, err
		}
		if value != Integer(0) && value != Integer(1) {
			return jpegFrame{}, false, false, fmt.Errorf("invalid JPEG ColorTransform")
		}
		transform = value == Integer(1)
	}
	return frame, transform, tagged, nil
}

// jpegSamplesSizeOwnedContext 按PDF的DCT颜色规则解码，通过池化表面与池化CMYK图像消除整图分配并将句柄交由调用方管理
// 入参: ctx 取消Context, data JPEG数据, params DCT解码参数, size 目标尺寸限制
// 返回: image.Image 原始或降采样后的颜色样本, *gfxgo.Surface 可归还池化的表面句柄, *gfxgo.CMYKImage 可归还池化的CMYK句柄, error 参数、解码或取消错误
func (i *Image) jpegSamplesSizeOwnedContext(ctx context.Context, data []byte, params Dictionary, size image.Point) (image.Image, *gfxgo.Surface, *gfxgo.CMYKImage, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	data, frame, transform, tagged, err := i.jpegReadTransformContext(ctx, data, params)
	if err != nil {
		return nil, nil, nil, err
	}
	components := frame.components
	if frame.width <= 0 || frame.height <= 0 || (components != 1 && components != 3 && components != 4) {
		return nil, nil, nil, fmt.Errorf("invalid JPEG frame header")
	}
	if frame.width != i.Width || frame.height != i.Height {
		if i.Warning == nil || !jpegDimensionRecoveryAllowed(i.Width, i.Height, frame.width, frame.height) {
			return nil, nil, nil, fmt.Errorf("JPEG dimensions differ from image dictionary")
		}
		i.Warning(Diagnostic{Message: fmt.Sprintf("JPEG dimensions differ from image dictionary; using image data dimensions %dx%d", frame.width, frame.height)})
	}
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	if err := frame.sampleSize(maxBytes); err != nil {
		return nil, nil, nil, err
	}
	dst := boundedSampleSize(frame.width, frame.height, size)
	downscale := size.X > 0 && size.Y > 0 && (dst.X < frame.width || dst.Y < frame.height)
	workers := i.Workers
	if workers <= 0 && i.reader != nil {
		workers = i.reader.decodeWorkers
	}
	if components == 4 {
		if !downscale {
			if _, _, err := imageCompositeBufferSize(frame.width, frame.height, 4, maxBytes); err != nil {
				return nil, nil, nil, err
			}
		}
		ct := gfxgo.JPEGColorTransformAuto
		if !tagged {
			if transform {
				ct = gfxgo.JPEGColorTransformYCbCr
			} else {
				ct = gfxgo.JPEGColorTransformNone
			}
		}
		cmyk, err := gfxgo.DecodeJPEGCMYKPooledContext(ctx, data, gfxgo.JPEGDecodeOptions{Workers: workers, ColorTransform: ct})
		if err != nil {
			return nil, nil, nil, err
		}
		out := &packedCMYKImage{data: cmyk.Data, rect: image.Rect(0, 0, cmyk.Width, cmyk.Height), stride: cmyk.Stride, depth: 8, inverted: true}
		if downscale {
			scaled, derr := downsampleDecodedImage(ctx, out, dst, maxBytes)
			cmyk.Release()
			if derr != nil {
				return nil, nil, nil, derr
			}
			return scaled, nil, nil, nil
		}
		return out, nil, cmyk, nil
	}
	isYCbCr := frame.isYCbCr()
	rgbCompIDs := frame.compIDs[0] == 'R' && frame.compIDs[1] == 'G' && frame.compIDs[2] == 'B'
	canFastSurface := components == 1 || (components == 3 && (transform == isYCbCr || (!tagged && !frame.hasJFIF && !rgbCompIDs)))
	if canFastSurface {
		pixelBytes := 4
		if components == 1 {
			pixelBytes = 1
		}
		if _, surfBytes, budgetErr := imageCompositeBufferSize(frame.width, frame.height, pixelBytes, maxBytes); budgetErr == nil && ((^uint(0)>>63 != 0 && runtime.GOARCH != "wasm") || !isYCbCr || surfBytes <= 128<<20) {
			ct := gfxgo.JPEGColorTransformAuto
			if components == 3 && !tagged {
				if transform {
					ct = gfxgo.JPEGColorTransformYCbCr
				} else {
					ct = gfxgo.JPEGColorTransformNone
				}
			}
			surf, err := gfxgo.DecodeJPEGToSurfacePooledContext(ctx, data, gfxgo.JPEGDecodeOptions{Workers: workers, ColorTransform: ct})
			if err != nil {
				return nil, nil, nil, err
			}
			if downscale {
				if surf.Format == gfxgo.PixelRGBA8Premul && dst.X >= 32 && dst.Y >= 32 {
					scaled, serr := gfxgo.ScaleSurfacePooledContext(ctx, surf, dst.X, dst.Y, gfxgo.FilterAuto)
					surf.Release()
					if serr != nil {
						return nil, nil, nil, serr
					}
					surf = scaled
				} else {
					img, ownSurf := imageFromDecodedSurface(surf)
					scaled, derr := downsampleDecodedImage(ctx, img, dst, maxBytes)
					if ownSurf != nil {
						ownSurf.Release()
					}
					return scaled, nil, nil, derr
				}
			}
			img, ownSurf := imageFromDecodedSurface(surf)
			return img, ownSurf, nil, nil
		}
	}
	if !downscale && components == 3 && (!isYCbCr || !transform) {
		if _, _, err := imageCompositeBufferSize(frame.width, frame.height, 4, maxBytes); err != nil {
			return nil, nil, nil, err
		}
	}
	result, err := jpeg.Decode(&contextInput{ctx: ctx, reader: bytes.NewReader(data)})
	if err != nil {
		return nil, nil, nil, err
	}
	if components != 3 {
		if downscale {
			scaled, err := downsampleDecodedImage(ctx, result, dst, maxBytes)
			return scaled, nil, nil, err
		}
		return result, nil, nil, nil
	}
	ycbcr, rawYCbCr := result.(*image.YCbCr)
	if downscale && rawYCbCr {
		scaled, err := downsampleYCbCr(ctx, ycbcr, dst, transform, maxBytes)
		return scaled, nil, nil, err
	}
	if transform == rawYCbCr {
		if downscale {
			scaled, err := downsampleDecodedImage(ctx, result, dst, maxBytes)
			return scaled, nil, nil, err
		}
		return result, nil, nil, nil
	}
	if downscale {
		result, err = downsampleDecodedImage(ctx, result, dst, maxBytes)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	out := image.NewRGBA(result.Bounds())
	for y := out.Rect.Min.Y; y < out.Rect.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		for x := out.Rect.Min.X; x < out.Rect.Max.X; x++ {
			var red, green, blue uint8
			if rawYCbCr {
				value := ycbcr.YCbCrAt(x, y)
				red, green, blue = value.Y, value.Cb, value.Cr
			} else {
				r, g, b, _ := result.At(x, y).RGBA()
				red, green, blue = color.YCbCrToRGB(uint8(r>>8), uint8(g>>8), uint8(b>>8))
			}
			out.SetRGBA(x, y, color.RGBA{R: red, G: green, B: blue, A: 255})
		}
	}
	return out, nil, nil, nil
}

// jpegReadTransformContext 仅在完整样本可严格解码时恢复结束标记及扫描外冗余数据
// 入参: ctx 取消Context, data JPEG数据, params DCT参数
// 返回: []byte 有效编码, jpegFrame 采样布局, bool 颜色变换, bool Adobe标记, error 解码或取消错误
func (i *Image) jpegReadTransformContext(ctx context.Context, data []byte, params Dictionary) ([]byte, jpegFrame, bool, bool, error) {
	frame, transform, tagged, err := i.jpegTransformContext(ctx, data, params)
	if err == nil && i.Warning != nil && (frame.width != i.Width || frame.height != i.Height) {
		data, err = i.jpegDimensionFileContext(ctx, data, frame, params)
		if err == nil {
			frame, transform, tagged, err = i.jpegTransformContext(ctx, data, params)
		}
		return data, frame, transform, tagged, err
	}
	if err == nil || i.Warning == nil || ctx.Err() != nil {
		return data, frame, transform, tagged, err
	}
	originalErr := err
	if len(data) < 2 || data[0] != 255 || data[1] != 216 || len(data) > imageBufferLimit()-2 {
		return nil, jpegFrame{}, false, false, originalErr
	}
	candidate := make([]byte, 0, len(data)+2)
	for position := 0; position < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, jpegFrame{}, false, false, err
		}
		end := position + min(65536, len(data)-position)
		candidate = append(candidate, data[position:end]...)
		position = end
	}
	if data[len(data)-2] != 255 || data[len(data)-1] != 217 {
		candidate = append(candidate, 255, 217)
	}
	candidate, err = jpegRestoreFramePrefix(ctx, candidate)
	if err != nil {
		return nil, jpegFrame{}, false, false, err
	}
	var normalized []byte
	position := 0
	frame, _, _, err = jpegReadSegmentsContext(ctx, candidate, nil, func(start, end int) error {
		normalized = append(normalized, candidate[position:start]...)
		position = end
		return ctx.Err()
	})
	if err != nil {
		return nil, jpegFrame{}, false, false, err
	}
	if position != 0 {
		normalized = append(normalized, candidate[position:]...)
		candidate = normalized
	}
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	if err := frame.sampleSize(maxBytes); err != nil {
		return nil, jpegFrame{}, false, false, err
	}
	pixelLimit := imageRecoveryPixelLimit(maxBytes)
	if frame.height <= 0 || frame.width <= 0 || int64(frame.width) > pixelLimit/int64(frame.height) {
		return nil, jpegFrame{}, false, false, fmt.Errorf("JPEG framing recovery exceeds sample budget")
	}
	validation := *i
	validation.Width, validation.Height, validation.Warning = frame.width, frame.height, nil
	_, valSurf, valCMYK, err := validation.jpegSamplesSizeOwnedContext(ctx, candidate, params, image.Point{})
	if valSurf != nil {
		valSurf.Release()
	}
	if valCMYK != nil {
		valCMYK.Release()
	}
	if err != nil {
		return nil, jpegFrame{}, false, false, err
	}
	frame, transform, tagged, err = i.jpegTransformContext(ctx, candidate, params)
	if err != nil {
		return nil, jpegFrame{}, false, false, err
	}
	i.Warning(Diagnostic{Message: fmt.Sprintf("recovered JPEG framing after complete sample validation: %v", originalErr)})
	return candidate, frame, transform, tagged, ctx.Err()
}

// jpegDimensionFileContext 用完整扫描验证字典高度候选，禁止截去额外MCU行或按损坏高度分配巨幅图像
// 入参: ctx 取消Context, data JPEG数据, frame 原编码布局, params DCT参数
// 返回: []byte 已验证的编码副本或原编码, error 不完整扫描、预算或取消错误
func (i *Image) jpegDimensionFileContext(ctx context.Context, data []byte, frame jpegFrame, params Dictionary) ([]byte, error) {
	if !jpegDimensionRecoveryAllowed(i.Width, i.Height, frame.width, frame.height) {
		return nil, fmt.Errorf("JPEG dimensions differ from image dictionary")
	}
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	pixelLimit := imageRecoveryPixelLimit(maxBytes)
	validate := func(encoded []byte, width, height int) error {
		if width <= 0 || height <= 0 || int64(width) > pixelLimit/int64(height) {
			return fmt.Errorf("JPEG dimension recovery exceeds sample budget")
		}
		validation := *i
		validation.Width, validation.Height, validation.Warning = width, height, nil
		_, valSurf, valCMYK, err := validation.jpegSamplesSizeOwnedContext(ctx, encoded, params, image.Point{})
		if valSurf != nil {
			valSurf.Release()
		}
		if valCMYK != nil {
			valCMYK.Release()
		}
		return err
	}
	maxH, maxV := 1, 1
	for n := 0; n < min(frame.components, len(frame.sampling)); n++ {
		maxH = max(maxH, frame.sampling[n][0])
		maxV = max(maxV, frame.sampling[n][1])
	}
	if !frame.progressive && frame.width == i.Width && i.Height > 0 && i.Height < frame.height && (frame.width+8*maxH-1)/(8*maxH) > 8 {
		frameStart, scanStart, scanCount := 0, 0, 0
		_, _, _, err := jpegColorSegmentsContext(ctx, data, func(marker byte, start, end int) error {
			switch marker {
			case 0xc0, 0xc1:
				if frameStart != 0 {
					return fmt.Errorf("multiple JPEG frames cannot recover dimensions")
				}
				for data[start+1] == 255 {
					start++
				}
				frameStart = start + 5
			case 0xda:
				scanCount++
				for data[start+1] == 255 {
					start++
				}
				if start+4 < end && int(data[start+4]) == frame.components {
					scanStart = end
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if frameStart != 0 && scanStart != 0 && scanCount == 1 {
			end := scanStart
			for end+1 < len(data) {
				if end&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				if data[end] != 255 {
					end++
					continue
				}
				marker := data[end+1]
				if marker == 0 || marker >= 0xd0 && marker <= 0xd7 {
					end += 2
					continue
				}
				if marker == 255 {
					end++
					continue
				}
				break
			}
			if end > scanStart && end+1 < len(data) && data[end+1] == 217 && data[end-1] != 0 {
				unit := 8 * maxV
				firstHeight := (i.Height + unit - 1) / unit * unit
				for _, height := range [2]int{firstHeight, firstHeight + unit} {
					if height >= frame.height || height > 65535 {
						continue
					}
					candidate := bytes.Clone(data)
					binary.BigEndian.PutUint16(candidate[frameStart:], uint16(height))
					if err := validate(candidate, frame.width, height); err == nil {
						probe := make([]byte, end+1)
						copy(probe, candidate[:end-1])
						probe[end-1], probe[end] = 255, 217
						if err := validate(probe, frame.width, height); err != nil && ctx.Err() == nil {
							i.Warning(Diagnostic{Message: fmt.Sprintf("JPEG frame height %d disagrees with complete scan; recovered verified height %d", frame.height, height)})
							return candidate, nil
						}
					}
				}
			}
		}
	}
	if err := validate(data, frame.width, frame.height); err != nil {
		return nil, err
	}
	return data, ctx.Err()
}

// JPXLossless 查询JPEG2000图像流的无损编码标志及最大分量位深，仅解析头部不解码像素
// 非JPXDecode图像返回false、0和nil错误
// 返回: bool 是否无损编码, int 最大分量位深, error 容器或码流错误
func (i *Image) JPXLossless() (bool, int, error) {
	return i.JPXLosslessContext(context.Background())
}

// JPXLosslessContext 查询JPEG2000图像流的无损编码标志及最大分量位深，仅解析头部不解码像素
// 非JPXDecode图像返回false、0和nil错误
// 入参: ctx 取消Context
// 返回: bool 是否无损编码, int 最大分量位深, error 容器、码流或取消错误
func (i *Image) JPXLosslessContext(ctx context.Context) (bool, int, error) {
	if ctx == nil {
		return false, 0, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	if i == nil || i.Stream == nil {
		return false, 0, nil
	}
	if i.reader != nil && i.reader.isClosed() {
		return false, 0, os.ErrClosed
	}
	data, _, err := i.encodedFileContext(ctx, "JPXDecode")
	if err != nil || data == nil {
		return false, 0, err
	}
	stream, err := jpxCodestream(data)
	if err != nil {
		return false, 0, err
	}
	if cachedLossless, cachedBits, ok := i.jpxSlot.cachedLossless(stream); ok {
		return cachedLossless, cachedBits, ctx.Err()
	}
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	options := i.jpxDecodeOptions(false, maxBytes)
	decoder, err := j2kgo.NewDecoderBytes(ctx, stream, options)
	if err != nil {
		return false, 0, wrapJPXError(err)
	}
	retained := false
	defer func() {
		if !retained {
			decoder.Close()
		}
	}()
	info := decoder.Info()
	maxBitDepth := 0
	for _, component := range info.Components {
		if int(component.Precision) > maxBitDepth {
			maxBitDepth = int(component.Precision)
		}
	}
	var lossless bool
	if decoder.Reversible() {
		lossless, err = decoder.Lossless(ctx)
		if err != nil {
			return false, 0, wrapJPXError(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	retained = i.jpxSlot.storeLossless(stream, maxBytes, options.Workers, decoder, lossless, maxBitDepth)
	return lossless, maxBitDepth, nil
}

// jpxMaskMode 在取消Context内读取JPEG2000内嵌软遮罩模式
// 入参: ctx 取消Context
// 返回: int 遮罩模式, error 参数或取消错误
func (i *Image) jpxMaskMode(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	filters, _, err := i.Stream.filterChain(i.reader)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(filters) == 0 || filters[len(filters)-1] != Name("JPXDecode") {
		return 0, nil
	}
	value, err := i.reader.resolveOptional(i.Stream.Dictionary["SMaskInData"])
	if err != nil || value == nil {
		return 0, err
	}
	mode, ok := value.(Integer)
	if !ok || mode < 0 || mode > 2 {
		return 0, fmt.Errorf("invalid JPEG2000 SMaskInData")
	}
	return int(mode), ctx.Err()
}

// jpxSamplesRowsContext 按PDF通道定义读取原始分量，行输出时保留区域解码器并执行流预算校验
// 入参: ctx 取消Context, data 编码数据, cmyk 四色空间, size 像素需求, rows 可选行解码资源, maxBytes 流解压字节上限
// 返回: image.Image 分量图像, error 解码、超限或取消错误
func (i *Image) jpxSamplesRowsContext(ctx context.Context, data []byte, cmyk bool, size image.Point, rows *imageRowContext, maxBytes int64) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	streamMax, _ := effectiveStreamLimits(i.reader, i.Stream)
	if maxBytes <= 0 || streamMax > 0 && streamMax < maxBytes {
		maxBytes = streamMax
	}
	stream, err := jpxCodestream(data)
	if err != nil {
		return nil, err
	}
	width, height, streamCount, err := jpxSize(stream)
	if err != nil {
		return nil, err
	}
	colorSpace := normalizeDeviceColorSpace(i.ColorSpace)
	cmyk = cmyk || colorSpace == Name("DeviceCMYK")
	count := 3
	if cmyk {
		count = 4
	} else if colorSpace == Name("DeviceGray") || i.ImageMask {
		count = 1
	} else if space, ok := colorSpace.(Array); ok && len(space) > 0 {
		switch space[0] {
		case Name("CalGray"), Name("Indexed"), Name("Separation"):
			count = 1
		case Name("DeviceN"):
			definition, err := i.reader.readDeviceNSpaceContext(ctx, space, i.effectiveColorSpace, 0)
			if err != nil {
				return nil, err
			}
			count = definition.components
		case Name("ICCBased"):
			_, n, err := i.reader.iccProfileStream(space)
			if err != nil {
				return nil, err
			}
			count = int(n)
		}
	}
	mode, err := i.jpxMaskMode(ctx)
	if err != nil {
		return nil, err
	}
	size, err = jpxTargetSize(ctx, data, size)
	if err != nil {
		return nil, err
	}
	checkW, checkH := width, height
	if size != (image.Point{}) && rows == nil {
		dst := boundedSampleSize(width, height, size)
		checkW, checkH = dst.X, dst.Y
	}
	if width != i.Width || height != i.Height {
		if i.Warning == nil {
			return nil, fmt.Errorf("JPEG2000 dimensions differ from image dictionary")
		}
		if err := jpxCheckSampleBudget(stream, checkW, checkH, streamCount, count, maxBytes); err != nil {
			return nil, err
		}
		pixelLimit := imageRecoveryPixelLimit(maxBytes)
		if width <= 0 || height <= 0 || int64(width) > pixelLimit/int64(height) {
			return nil, fmt.Errorf("JPEG2000 dimension recovery exceeds sample budget")
		}
		i.Warning(Diagnostic{Message: fmt.Sprintf("JPEG2000 dimensions differ from image dictionary; using image data dimensions %dx%d", width, height)})
	} else if err := jpxCheckSampleBudget(stream, checkW, checkH, streamCount, count, maxBytes); err != nil {
		return nil, err
	}
	options := i.jpxDecodeOptions(true, maxBytes)
	var decoder *j2kgo.Decoder
	if i.Warning == nil {
		decoder = i.jpxSlot.takeDecoder(stream, maxBytes, options.Workers)
	}
	if decoder == nil {
		decoder, err = j2kgo.NewDecoderBytes(ctx, stream, options)
		var limitErr *j2kgo.LimitError
		if err != nil && !errors.As(err, &limitErr) && i.Warning != nil && ctx.Err() == nil {
			end := bytes.LastIndex(stream, []byte{255, 217}) + 2
			if end > 2 && end < len(stream) {
				if recovered, recoveredErr := j2kgo.NewDecoderBytes(ctx, stream[:end], i.jpxDecodeOptions(false, maxBytes)); recoveredErr == nil {
					i.Warning(Diagnostic{Message: fmt.Sprintf("JPEG2000 has %d trailing bytes after a complete EOC; retaining all validated tile-parts", len(stream)-end)})
					decoder, err = recovered, nil
				}
			}
		}
		if err != nil {
			return nil, wrapJPXError(err)
		}
		if !decoder.Reversible() {
			i.jpxSlot.recordNonLossless(stream, decoder.Info())
		}
	}
	retained := false
	defer func() {
		if !retained {
			decoder.Close()
		}
	}()
	var limitErr *j2kgo.LimitError
	var raster *j2kgo.Raster
	var rowReader *jpxRowReader
	reduce, err := decoder.Reduction(size)
	if err != nil {
		return nil, wrapJPXError(err)
	}
	fullBudget := min(options.Limits.MaxMemoryBytes, jpxFullDecodeMemoryLimit)
	fullBytes := jpxFullRasterBytes(decoder.Info())
	preferFull := rows == nil || reduce > 0 || (fullBytes > 0 && fullBytes <= fullBudget)
	if preferFull {
		raster, err = decoder.DecodeSize(ctx, size)
		if err != nil && rows != nil && reduce == 0 && errors.As(err, &limitErr) {
			rowReader = newJPXRowReader(decoder)
			raster, err = rowReader.read(ctx, 0, 1)
		}
	} else {
		rowReader = newJPXRowReader(decoder)
		raster, err = rowReader.read(ctx, 0, 1)
	}
	if err != nil && size != (image.Point{}) {
		full := decoder.Info().Bounds
		for errors.As(err, &limitErr) {
			shift := uint(reduce + 1)
			if shift >= 31 {
				break
			}
			nextSize := image.Point{X: max(1, full.Dx()>>shift), Y: max(1, full.Dy()>>shift)}
			nextReduce, reduceErr := decoder.Reduction(nextSize)
			if reduceErr != nil || nextReduce <= reduce {
				break
			}
			reduce = nextReduce
			raster, err = decoder.DecodeSize(ctx, nextSize)
			if err == nil && i.Warning != nil {
				b := raster.Info().Bounds
				i.Warning(Diagnostic{Message: fmt.Sprintf("JPEG2000 target size reduced to %dx%d to stay within wavelet memory budget", b.Dx(), b.Dy())})
			}
		}
	}
	if err != nil {
		return nil, wrapJPXError(err)
	}
	info := raster.Info()
	if rowReader != nil {
		info = rowReader.info
	}
	components := make([]*j2kgo.Component, len(info.Components))
	for n := range components {
		components[n] = raster.Component(n)
		if components[n].Bounds().Empty() {
			return nil, fmt.Errorf("empty JPEG2000 component plane")
		}
	}
	if i.ImageMask && (len(components) != 1 || info.Components[0].Precision != 1) {
		return nil, fmt.Errorf("JPEG2000 stencil requires one one-bit channel")
	}
	planeCount := len(components)
	var mapping []jpxMapping
	indexed := false
	if space, ok := colorSpace.(Array); ok && len(space) > 0 {
		indexed = space[0] == Name("Indexed")
	}
	channelData := data
	if !(indexed && i.Stream.Dictionary["ColorSpace"] != nil) {
		mapping, err = jpxComponentMapping(data, components)
		if err != nil {
			return nil, err
		}
		if len(mapping) != 0 {
			planeCount = len(mapping)
		}
	} else {
		hasCmap, err := jpxHasCmap(data)
		if err != nil {
			return nil, err
		}
		if hasCmap {
			channelData = stream
		}
	}
	channels, alpha, err := jpxChannels(channelData, planeCount, count, mode != 0)
	if err != nil {
		return nil, err
	}
	var ycc bool
	if !i.ImageMask {
		_, ycc, err = i.reader.jpxColorSpace(ctx, data, i.Stream.Dictionary, len(components))
		if err != nil {
			return nil, err
		}
	}
	bounds := image.Rect(0, 0, info.Bounds.Dx(), info.Bounds.Dy())
	x0, y0 := int64(info.Bounds.Min.X), int64(info.Bounds.Min.Y)
	out := newJPXSampleImage(components, channels, mapping, alpha, bounds, x0, y0, count == 4, ycc, rowReader)
	if rowReader != nil {
		rows.sources = append(rows.sources, out)
		retained = true
	}
	return out, nil
}

// jpxDecodeOptions 构造JPEG2000解码选项并透传并发与流内存预算上限
// 入参: withWarning 是否附带诊断回调, maxBytes 流解压字节上限
// 返回: *j2kgo.DecodeOptions 解码选项
func (i *Image) jpxDecodeOptions(withWarning bool, maxBytes int64) *j2kgo.DecodeOptions {
	workers := i.Workers
	if workers <= 0 && i.reader != nil {
		workers = i.reader.decodeWorkers
	}
	options := &j2kgo.DecodeOptions{
		Workers: workers,
		Limits:  jpxLimits(maxBytes),
	}
	if withWarning && i.Warning != nil {
		options.Warning = func(err error) { i.Warning(Diagnostic{Message: err.Error()}) }
	}
	return options
}

// ColorModel 返回非预乘颜色模型
// 返回: color.Model 颜色模型
func (s *jpxSampleImage) ColorModel() color.Model { return color.NRGBA64Model }

// Bounds 返回JPEG2000图像边界
// 返回: image.Rectangle 图像边界
func (s *jpxSampleImage) Bounds() image.Rectangle { return s.bounds }

// initCache 构造期预缓存各分量规格、边界、xBase/yBase与8/16位只读静态LUT
func (s *jpxSampleImage) initCache() {
	nPlanes := len(s.planes)
	if nPlanes <= len(s.planeMetaBuf) {
		s.planeMeta = s.planeMetaBuf[:nPlanes]
	} else {
		s.planeMeta = make([]jpxPlaneMeta, nPlanes)
	}
	for i, c := range s.planes {
		if c == nil {
			continue
		}
		spec := c.Info()
		pb := s.planeBounds(i)
		xStep := max(int64(spec.XStep), 1)
		yStep := max(int64(spec.YStep), 1)
		s.planeMeta[i] = jpxPlaneMeta{
			spec:   spec,
			bounds: pb,
			xStep:  xStep,
			yStep:  yStep,
			xBase:  (s.x0 + xStep - 1) / xStep,
			yBase:  (s.y0 + yStep - 1) / yStep,
			xLast:  int64(pb.Dx() - 1),
			yLast:  int64(pb.Dy() - 1),
		}
	}
	nCh := nPlanes
	if len(s.mapping) != 0 {
		nCh = len(s.mapping)
	}
	if nCh <= len(s.chCacheBuf) {
		s.chCache = s.chCacheBuf[:nCh]
	} else {
		s.chCache = make([]jpxChannelCache, nCh)
	}
	minX, maxX := s.bounds.Min.X, s.bounds.Max.X
	for idx := range nCh {
		comp := idx
		var pal []uint16
		if len(s.mapping) != 0 {
			comp = s.mapping[idx].component
			pal = s.mapping[idx].palette
		}
		if comp < 0 || comp >= nPlanes {
			continue
		}
		pm := &s.planeMeta[comp]
		prec := pm.spec.Precision
		var maxVal, step16 uint32
		if prec > 0 && prec <= 16 {
			maxVal = uint32(1)<<prec - 1
			if 65535%maxVal == 0 {
				step16 = 65535 / maxVal
			}
		}
		var lut8 *[256]byte
		var lut16 *[256]uint16
		useLUT8 := false
		if prec > 0 && prec <= 8 {
			if pal != nil {
				useLUT8 = true
				var t8 [256]byte
				var t16 [256]uint16
				last := len(pal) - 1
				for v := range 256 {
					p := pal[min(v, last)]
					t16[v] = p
					t8[v] = byte((uint32(p) + 128) / 257)
				}
				lut8 = &t8
				lut16 = &t16
			} else {
				lut8 = &jpxPrec8To8[prec]
				lut16 = &jpxPrec8To16[prec]
				useLUT8 = prec != 8
			}
		}
		directX := pm.xStep == 1 && minX >= 0 && pm.bounds.Dx() >= maxX
		direct8 := !useLUT8 && prec == 8 && directX
		s.chCache[idx] = jpxChannelCache{
			comp:    comp,
			palette: pal,
			useLUT8: useLUT8,
			lut8:    lut8,
			lut16:   lut16,
			directX: directX,
			direct8: direct8,
			maxVal:  maxVal,
			step16:  step16,
		}
	}
	s.yccLUT = nil
	if s.ycc && len(s.channels) >= 3 {
		cbCh, crCh := s.channels[1], s.channels[2]
		if cbCh >= 0 && cbCh < len(s.chCache) && crCh >= 0 && crCh < len(s.chCache) {
			cbLUT, crLUT := s.chCache[cbCh].lut16, s.chCache[crCh].lut16
			if cbLUT != nil && crLUT != nil {
				yl := &jpxYCCLUT{}
				c0, c1 := s.chroma[0], s.chroma[1]
				for i := range 256 {
					cb := float64(cbLUT[i]) - c0
					cr := float64(crLUT[i]) - c1
					yl.crR[i] = 1.402 * cr
					yl.cbG[i] = 0.344136 * cb
					yl.crG[i] = 0.714136 * cr
					yl.cbB[i] = 1.772 * cb
				}
				s.yccLUT = yl
			}
		}
	}
}

// channelsMax8 检查当前输出颜色通道及可选Alpha通道的底层码流精度是否均不超过8位
// 入参: includeAlpha 是否同时检查Alpha通道
// 返回: bool 是否均不超过8位
func (s *jpxSampleImage) channelsMax8(includeAlpha bool) bool {
	if s == nil {
		return false
	}
	for _, idx := range s.channels {
		if idx < 0 || idx >= len(s.chCache) {
			return false
		}
		prec := s.planeMeta[s.chCache[idx].comp].spec.Precision
		if prec == 0 || prec > 8 {
			return false
		}
	}
	if includeAlpha && s.alpha >= 0 {
		if s.alpha >= len(s.chCache) {
			return false
		}
		prec := s.planeMeta[s.chCache[s.alpha].comp].spec.Precision
		if prec == 0 || prec > 8 {
			return false
		}
	}
	return true
}

// mapPlaneY 将图像行坐标映射为分量平面行索引并钳位至有效范围
// 入参: pm 分量元信息, y 图像纵坐标
// 返回: int 分量平面内相对行索引
func (s *jpxSampleImage) mapPlaneY(pm *jpxPlaneMeta, y int) int {
	sy := y
	if pm.yStep != 1 {
		sy = int((int64(y)+s.y0)/pm.yStep - pm.yBase)
	}
	return min(int(pm.yLast), max(0, sy))
}

// mapPlaneX 将图像列坐标映射为分量平面列索引并钳位至有效范围
// 入参: pm 分量元信息, x 图像横坐标
// 返回: int 分量平面内相对列索引
func (s *jpxSampleImage) mapPlaneX(pm *jpxPlaneMeta, x int) int {
	sx := x
	if pm.xStep != 1 {
		sx = int((int64(x)+s.x0)/pm.xStep - pm.xBase)
	}
	return min(int(pm.xLast), max(0, sx))
}

// opaqueContext 按行批量扫描JPEG2000的Alpha平面判定是否完全不透明，分带懒加载时按条带准备行窗口，8位无调色板路径以64位字步进检查
// 入参: ctx 可选取消Context
// 返回: bool 是否完全不透明, error 取消或分带解码错误
func (s *jpxSampleImage) opaqueContext(ctx context.Context) (bool, error) {
	if s.alpha < 0 || s.bounds.Empty() {
		return true, nil
	}
	if s.alpha >= len(s.chCache) {
		return true, nil
	}
	cl := &s.chCache[s.alpha]
	pm := &s.planeMeta[cl.comp]
	prec := pm.spec.Precision
	pw := pm.bounds.Dx()
	prepCtx := ctx
	if prepCtx == nil {
		prepCtx = context.Background()
	}
	strip := 64
	if s.rows != nil && s.rows.height > 0 && s.rows.height < strip {
		strip = s.rows.height
	}
	ensureStrip := func(y int) error {
		if s.rows == nil {
			return nil
		}
		if y >= s.rows.ready.Min.Y && y < s.rows.ready.Max.Y && s.planes[cl.comp] != nil {
			return nil
		}
		return s.prepareRows(prepCtx, y, min(y+strip, s.bounds.Max.Y))
	}
	if (s.rows == nil && s.planes[cl.comp] == nil) || prec == 0 || prec > 16 || pw <= 0 || pm.bounds.Dy() <= 0 {
		for y := s.bounds.Min.Y; y < s.bounds.Max.Y; y++ {
			if err := ensureStrip(y); err != nil {
				return false, err
			}
			for x := s.bounds.Min.X; x < s.bounds.Max.X; x++ {
				if ctx != nil && (x-s.bounds.Min.X)&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return false, err
					}
				}
				if s.sample(s.alpha, x, y) != 65535 {
					return false, nil
				}
			}
		}
		return true, nil
	}
	firstSX := s.mapPlaneX(pm, s.bounds.Min.X)
	lastSX := s.mapPlaneX(pm, s.bounds.Max.X-1)
	if firstSX > lastSX {
		firstSX, lastSX = lastSX, firstSX
	}
	lastSY := -1
	if prec <= 8 {
		var stackBuf [4096]byte
		var rowBuf []byte
		if pw <= len(stackBuf) {
			rowBuf = stackBuf[:pw]
		} else {
			rowBuf = make([]byte, pw)
		}
		maxByte := byte(cl.maxVal)
		for y := s.bounds.Min.Y; y < s.bounds.Max.Y; y++ {
			if ctx != nil && (y-s.bounds.Min.Y)&15 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			sy := s.mapPlaneY(pm, y)
			if sy == lastSY {
				continue
			}
			lastSY = sy
			if err := ensureStrip(y); err != nil {
				return false, err
			}
			plane := s.planes[cl.comp]
			if _, err := plane.ReadRowUint8(rowBuf, pm.bounds.Min.Y+sy); err != nil {
				for x := s.bounds.Min.X; x < s.bounds.Max.X; x++ {
					if s.sample(s.alpha, x, y) != 65535 {
						return false, nil
					}
				}
				continue
			}
			sub := rowBuf[firstSX : lastSX+1]
			if cl.palette != nil {
				lut := cl.lut16
				for _, v := range sub {
					if lut[v] != 65535 {
						return false, nil
					}
				}
			} else if prec == 8 {
				i := 0
				for ; i+8 <= len(sub); i += 8 {
					if binary.LittleEndian.Uint64(sub[i:]) != ^uint64(0) {
						return false, nil
					}
				}
				for ; i < len(sub); i++ {
					if sub[i] != 0xFF {
						return false, nil
					}
				}
			} else {
				for _, v := range sub {
					if v < maxByte {
						return false, nil
					}
				}
			}
		}
		if ctx != nil {
			return true, ctx.Err()
		}
		return true, nil
	}
	var stackBuf16 [2048]uint16
	var rowBuf16 []uint16
	if pw <= len(stackBuf16) {
		rowBuf16 = stackBuf16[:pw]
	} else {
		rowBuf16 = make([]uint16, pw)
	}
	maxU16 := uint16(cl.maxVal)
	for y := s.bounds.Min.Y; y < s.bounds.Max.Y; y++ {
		if ctx != nil && (y-s.bounds.Min.Y)&15 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		sy := s.mapPlaneY(pm, y)
		if sy == lastSY {
			continue
		}
		lastSY = sy
		if err := ensureStrip(y); err != nil {
			return false, err
		}
		plane := s.planes[cl.comp]
		if _, err := plane.ReadRowUint16(rowBuf16, pm.bounds.Min.Y+sy); err != nil {
			for x := s.bounds.Min.X; x < s.bounds.Max.X; x++ {
				if s.sample(s.alpha, x, y) != 65535 {
					return false, nil
				}
			}
			continue
		}
		sub := rowBuf16[firstSX : lastSX+1]
		if cl.palette != nil {
			pal := cl.palette
			last := len(pal) - 1
			for _, v := range sub {
				if pal[min(int(v), last)] != 65535 {
					return false, nil
				}
			}
		} else {
			for _, v := range sub {
				if v < maxU16 {
					return false, nil
				}
			}
		}
	}
	if ctx != nil {
		return true, ctx.Err()
	}
	return true, nil
}

// Opaque 按行批量扫描透明度通道，不执行逐像素颜色变换
// 返回: bool 是否完全不透明
func (s *jpxSampleImage) Opaque() bool {
	ok, _ := s.opaqueContext(context.Background())
	return ok
}

// At 读取映射后的颜色和透明度，不应用PDF色彩管理
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 样本颜色
func (s *jpxSampleImage) At(x, y int) color.Color {
	if !image.Pt(x, y).In(s.bounds) {
		return jpxSample{}
	}
	if len(s.channels) > 4 {
		return jpxDeviceNSample{source: s, x: x, y: y}
	}
	return s.pixel(x, y)
}

// NRGBA64At 直接读取JPEG2000预览颜色，保留独立透明度
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *jpxSampleImage) NRGBA64At(x, y int) color.NRGBA64 {
	if !image.Pt(x, y).In(s.bounds) {
		return color.NRGBA64{}
	}
	if len(s.channels) > 4 {
		return imageNRGBASample(jpxDeviceNSample{source: s, x: x, y: y})
	}
	pixel := s.pixel(x, y)
	if pixel.cmyk {
		r, g, b, a := pixel.RGBA()
		return imageUnpremultiply(color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)})
	}
	return color.NRGBA64{R: pixel.values[0], G: pixel.values[1], B: pixel.values[2], A: pixel.alpha}
}

// pixel 读取映射后的原始分量，不通过color.Color接口传递
// 入参: x 横向坐标, y 纵向坐标
// 返回: jpxSample 样本颜色
func (s *jpxSampleImage) pixel(x, y int) jpxSample {
	pixel := jpxSample{alpha: 65535, cmyk: s.cmyk}
	n := len(s.channels)
	switch n {
	case 3:
		if s.ycc && s.yccLUT != nil {
			yl := s.yccLUT
			yv := float64(s.sample(s.channels[0], x, y))
			cb := s.sampleRaw8(s.channels[1], x, y)
			cr := s.sampleRaw8(s.channels[2], x, y)
			pixel.values[0] = clampRoundU16(yv + yl.crR[cr])
			pixel.values[1] = clampRoundU16(yv - yl.cbG[cb] - yl.crG[cr])
			pixel.values[2] = clampRoundU16(yv + yl.cbB[cb])
			if s.alpha >= 0 {
				pixel.alpha = s.sample(s.alpha, x, y)
			}
			return pixel
		}
		pixel.values[0] = s.sample(s.channels[0], x, y)
		pixel.values[1] = s.sample(s.channels[1], x, y)
		pixel.values[2] = s.sample(s.channels[2], x, y)
	case 1:
		v := s.sample(s.channels[0], x, y)
		pixel.values[0], pixel.values[1], pixel.values[2] = v, v, v
	case 4:
		pixel.values[0] = s.sample(s.channels[0], x, y)
		pixel.values[1] = s.sample(s.channels[1], x, y)
		pixel.values[2] = s.sample(s.channels[2], x, y)
		pixel.values[3] = s.sample(s.channels[3], x, y)
	default:
		for c, index := range s.channels {
			pixel.values[c] = s.sample(index, x, y)
		}
	}
	if s.ycc {
		cb, cr := float64(pixel.values[1])-s.chroma[0], float64(pixel.values[2])-s.chroma[1]
		yv := float64(pixel.values[0])
		pixel.values[0] = clampRoundU16(yv + 1.402*cr)
		pixel.values[1] = clampRoundU16(yv - 0.344136*cb - 0.714136*cr)
		pixel.values[2] = clampRoundU16(yv + 1.772*cb)
	}
	if s.alpha >= 0 {
		pixel.alpha = s.sample(s.alpha, x, y)
	}
	return pixel
}

// sampleRaw8 读取8位及以下通道经有符号偏置并钳位至[0,255]的原始查找表下标
// 入参: index 通道索引, x 横向坐标, y 纵向坐标
// 返回: uint8 钳位后的查找表下标
func (s *jpxSampleImage) sampleRaw8(index, x, y int) uint8 {
	cl := &s.chCache[index]
	pm := &s.planeMeta[cl.comp]
	sx := x
	if !cl.directX {
		sx = s.mapPlaneX(pm, x)
	}
	sy := y
	if pm.yStep != 1 || sy < 0 || int64(sy) > pm.yLast {
		sy = s.mapPlaneY(pm, y)
	}
	raw := s.planes[cl.comp].Sample(pm.bounds.Min.X+sx, pm.bounds.Min.Y+sy)
	if pm.spec.Signed {
		raw += int64(1) << (pm.spec.Precision - 1)
	}
	if raw <= 0 {
		return 0
	}
	if raw >= 255 {
		return 255
	}
	return uint8(raw)
}

// sample 按采样网格读取原始样本并复用预缓存查表归一化为十六位分量
// 入参: index 平面索引, x 横向坐标, y 纵向坐标
// 返回: uint16 样本值
func (s *jpxSampleImage) sample(index, x, y int) uint16 {
	cl := &s.chCache[index]
	pm := &s.planeMeta[cl.comp]
	sx := x
	if !cl.directX {
		sx = s.mapPlaneX(pm, x)
	}
	sy := y
	if pm.yStep != 1 || sy < 0 || int64(sy) > pm.yLast {
		sy = s.mapPlaneY(pm, y)
	}
	raw := s.planes[cl.comp].Sample(pm.bounds.Min.X+sx, pm.bounds.Min.Y+sy)
	if pm.spec.Signed {
		raw += int64(1) << (pm.spec.Precision - 1)
	}
	if cl.lut16 != nil {
		if raw <= 0 {
			return cl.lut16[0]
		}
		if raw >= 255 {
			return cl.lut16[255]
		}
		return cl.lut16[raw]
	}
	if cl.palette != nil {
		if raw <= 0 {
			return cl.palette[0]
		}
		if uint64(raw) >= uint64(len(cl.palette)) {
			return cl.palette[len(cl.palette)-1]
		}
		return cl.palette[raw]
	}
	if raw <= 0 {
		return 0
	}
	maximum := uint64(cl.maxVal)
	value := min(uint64(raw), maximum)
	if pm.spec.Precision == 16 {
		return uint16(value)
	}
	if cl.step16 != 0 {
		return uint16(value * uint64(cl.step16))
	}
	return uint16((value*65535 + maximum/2) / maximum)
}

// precision 返回容器输出通道的有效位深
// 入参: index 输出通道
// 返回: int 分量位深
func (s *jpxSampleImage) precision(index int) int {
	if len(s.mapping) != 0 {
		return s.mapping[index].precision
	}
	if index >= 0 && index < len(s.planeMeta) {
		return int(s.planeMeta[index].spec.Precision)
	}
	return int(s.planes[index].Info().Precision)
}

// readYCCChromaRow8 读取并按调用方局部缓冲缓存8位及以下sYCC色度分量行，避免4:2:0/4:2:2奇偶行重复读取
// 入参: slot 色度槽位(0为Cb，1为Cr), chIdx 通道索引, y 图像纵坐标, scratch 可选调用方局部行缓冲
// 返回: []byte 完整分量行, error 读取错误
func (s *jpxSampleImage) readYCCChromaRow8(slot, chIdx, y int, scratch *jpxRowScratch) ([]byte, error) {
	cl := &s.chCache[chIdx]
	pm := &s.planeMeta[cl.comp]
	sy := s.mapPlaneY(pm, y)
	pw := pm.bounds.Dx()
	if scratch != nil && scratch.yccValid8[slot] && scratch.yccLastY8[slot] == sy && len(scratch.yccRow8[slot]) == pw {
		return scratch.yccRow8[slot], nil
	}
	var row []byte
	if scratch != nil {
		if cap(scratch.yccRow8[slot]) < pw {
			scratch.yccRow8[slot] = make([]byte, pw)
		}
		row = scratch.yccRow8[slot][:pw]
	} else {
		row = make([]byte, pw)
	}
	if _, err := s.planes[cl.comp].ReadRowUint8(row, pm.bounds.Min.Y+sy); err != nil {
		return nil, err
	}
	if scratch != nil {
		scratch.yccRow8[slot] = row
		scratch.yccLastY8[slot] = sy
		scratch.yccValid8[slot] = true
	}
	return row, nil
}

// readYCCChromaRow16 读取并按调用方局部缓冲缓存16位sYCC色度归一化分量行，避免4:2:0/4:2:2奇偶行重复读取
// 入参: slot 色度槽位(0为Cb，1为Cr), chIdx 通道索引, y 图像纵坐标, scratch 可选调用方局部行缓冲, tmp8 可选8位临时缓冲
// 返回: []uint16 完整归一化分量行, error 读取错误
func (s *jpxSampleImage) readYCCChromaRow16(slot, chIdx, y int, scratch *jpxRowScratch, tmp8 *[]byte) ([]uint16, error) {
	cl := &s.chCache[chIdx]
	pm := &s.planeMeta[cl.comp]
	sy := s.mapPlaneY(pm, y)
	pw := pm.bounds.Dx()
	if scratch != nil && scratch.yccValid16[slot] && scratch.yccLastY16[slot] == sy && len(scratch.yccRow16[slot]) == pw {
		return scratch.yccRow16[slot], nil
	}
	var row []uint16
	if scratch != nil {
		if cap(scratch.yccRow16[slot]) < pw {
			scratch.yccRow16[slot] = make([]uint16, pw)
		}
		row = scratch.yccRow16[slot][:pw]
	} else {
		row = make([]uint16, pw)
	}
	if pm.spec.Precision <= 8 {
		if cap(*tmp8) < pw {
			*tmp8 = make([]byte, pw)
		}
		buf8 := (*tmp8)[:pw]
		if _, err := s.planes[cl.comp].ReadRowUint8(buf8, pm.bounds.Min.Y+sy); err != nil {
			return nil, err
		}
		lut := cl.lut16
		for i, v := range buf8 {
			row[i] = lut[v]
		}
	} else {
		if _, err := s.planes[cl.comp].ReadRowUint16(row, pm.bounds.Min.Y+sy); err != nil {
			return nil, err
		}
		if cl.palette != nil {
			pal := cl.palette
			last := len(pal) - 1
			for i, v := range row {
				row[i] = pal[min(int(v), last)]
			}
		} else if pm.spec.Precision != 16 {
			maximum := cl.maxVal
			step := cl.step16
			if step != 0 {
				for i, v := range row {
					row[i] = uint16(min(uint32(v), maximum) * step)
				}
			} else {
				half := maximum / 2
				for i, v := range row {
					row[i] = uint16((min(uint32(v), maximum)*65535 + half) / maximum)
				}
			}
		}
	}
	if scratch != nil {
		scratch.yccRow16[slot] = row
		scratch.yccLastY16[slot] = sy
		scratch.yccValid16[slot] = true
	}
	return row, nil
}

// readRowPacked8 使用j2kgo.Component.ReadRowUint8整行批量提取8位及以下交错分量，支持sYCC、非零Min、4:2:0/4:2:2水平展开与调色板
// 入参: ctx 取消Context, dst 目标交错字节切片, y 图像绝对行坐标, includeAlpha 是否附加Alpha通道, scratch 可选调用方局部行缓冲
// 返回: bool 是否完成批量提取, error 读取或取消错误
func (s *jpxSampleImage) readRowPacked8(ctx context.Context, dst []byte, y int, includeAlpha bool, scratch *jpxRowScratch) (bool, error) {
	if s == nil {
		return false, nil
	}
	nCh := len(s.channels)
	if nCh != 1 && nCh != 3 && nCh != 4 {
		return false, nil
	}
	if s.ycc && (nCh != 3 || s.yccLUT == nil) {
		return false, nil
	}
	outCh := nCh
	if includeAlpha {
		outCh++
	}
	width := s.bounds.Dx()
	if width <= 0 || y < s.bounds.Min.Y || y >= s.bounds.Max.Y || len(dst) < width*outCh {
		return false, nil
	}
	var indices [5]int
	copy(indices[:nCh], s.channels)
	if includeAlpha {
		indices[nCh] = s.alpha
	}
	maxPlaneW := 0
	allDirect8 := !s.ycc && (!includeAlpha || s.alpha >= 0)
	for c := 0; c < outCh; c++ {
		idx := indices[c]
		if idx < 0 {
			allDirect8 = false
			continue
		}
		if idx >= len(s.chCache) {
			return false, nil
		}
		cl := &s.chCache[idx]
		pm := &s.planeMeta[cl.comp]
		if s.planes[cl.comp] == nil || pm.spec.Precision == 0 || pm.spec.Precision > 8 || pm.bounds.Dx() <= 0 || pm.bounds.Dy() <= 0 {
			return false, nil
		}
		if !cl.direct8 {
			allDirect8 = false
		}
		if pm.bounds.Dx() > maxPlaneW {
			maxPlaneW = pm.bounds.Dx()
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	minX := s.bounds.Min.X
	if s.ycc {
		need := maxPlaneW
		var buf []byte
		var stackBuf [4096]byte
		if scratch != nil {
			if cap(scratch.buf8) < need {
				scratch.buf8 = make([]byte, need)
			}
			buf = scratch.buf8[:need]
		} else if need <= len(stackBuf) {
			buf = stackBuf[:need]
		} else {
			buf = make([]byte, need)
		}
		clY := &s.chCache[indices[0]]
		pmY := &s.planeMeta[clY.comp]
		yRow := buf[:pmY.bounds.Dx()]
		if _, err := s.planes[clY.comp].ReadRowUint8(yRow, pmY.bounds.Min.Y+s.mapPlaneY(pmY, y)); err != nil {
			return false, err
		}
		cbRow, err := s.readYCCChromaRow8(0, indices[1], y, scratch)
		if err != nil {
			return false, err
		}
		crRow, err := s.readYCCChromaRow8(1, indices[2], y, scratch)
		if err != nil {
			return false, err
		}
		clCb, clCr := &s.chCache[indices[1]], &s.chCache[indices[2]]
		pmCb, pmCr := &s.planeMeta[clCb.comp], &s.planeMeta[clCr.comp]
		yLUT16 := clY.lut16
		crR, cbG, crG, cbB := &s.yccLUT.crR, &s.yccLUT.cbG, &s.yccLUT.crG, &s.yccLUT.cbB
		out := dst[:width*outCh]
		if clY.directX && clCb.directX && clCr.directX {
			ys, cbs, crs := yRow[minX:minX+width], cbRow[minX:minX+width], crRow[minX:minX+width]
			for x := range width {
				yv := float64(yLUT16[ys[x]])
				cbIdx, crIdx := cbs[x], crs[x]
				r16 := clampRoundU16(yv + crR[crIdx])
				g16 := clampRoundU16(yv - cbG[cbIdx] - crG[crIdx])
				b16 := clampRoundU16(yv + cbB[cbIdx])
				off := x * outCh
				out[off], out[off+1], out[off+2] = byte(r16>>8), byte(g16>>8), byte(b16>>8)
			}
		} else {
			for x := range width {
				gx := minX + x
				var rawY, rawCb, rawCr byte
				if clY.directX {
					rawY = yRow[gx]
				} else {
					rawY = yRow[s.mapPlaneX(pmY, gx)]
				}
				if clCb.directX {
					rawCb = cbRow[gx]
				} else {
					rawCb = cbRow[s.mapPlaneX(pmCb, gx)]
				}
				if clCr.directX {
					rawCr = crRow[gx]
				} else {
					rawCr = crRow[s.mapPlaneX(pmCr, gx)]
				}
				yv := float64(yLUT16[rawY])
				r16 := clampRoundU16(yv + crR[rawCr])
				g16 := clampRoundU16(yv - cbG[rawCb] - crG[rawCr])
				b16 := clampRoundU16(yv + cbB[rawCb])
				off := x * outCh
				out[off], out[off+1], out[off+2] = byte(r16>>8), byte(g16>>8), byte(b16>>8)
			}
		}
		if includeAlpha {
			aIdx := indices[3]
			if aIdx < 0 {
				for x := range width {
					out[x*4+3] = 255
				}
			} else {
				clA := &s.chCache[aIdx]
				pmA := &s.planeMeta[clA.comp]
				aRow := buf[:pmA.bounds.Dx()]
				if _, err := s.planes[clA.comp].ReadRowUint8(aRow, pmA.bounds.Min.Y+s.mapPlaneY(pmA, y)); err != nil {
					return false, err
				}
				if clA.directX {
					as := aRow[minX : minX+width]
					if !clA.useLUT8 {
						for x := range width {
							out[x*4+3] = as[x]
						}
					} else {
						lut := clA.lut8
						for x := range width {
							out[x*4+3] = lut[as[x]]
						}
					}
				} else if !clA.useLUT8 {
					for x := range width {
						out[x*4+3] = aRow[s.mapPlaneX(pmA, minX+x)]
					}
				} else {
					lut := clA.lut8
					for x := range width {
						out[x*4+3] = lut[aRow[s.mapPlaneX(pmA, minX+x)]]
					}
				}
			}
		}
		return true, nil
	}
	if allDirect8 && nCh == 1 && !includeAlpha && minX == 0 {
		cl := &s.chCache[indices[0]]
		pm := &s.planeMeta[cl.comp]
		if _, err := s.planes[cl.comp].ReadRowUint8(dst[:width], pm.bounds.Min.Y+s.mapPlaneY(pm, y)); err != nil {
			return false, err
		}
		return true, nil
	}
	need := maxPlaneW
	stride := minX + width
	if allDirect8 {
		need = stride * outCh
	}
	var buf []byte
	var stackBuf [4096]byte
	if scratch != nil {
		if cap(scratch.buf8) < need {
			scratch.buf8 = make([]byte, need)
		}
		buf = scratch.buf8[:need]
	} else if need <= len(stackBuf) {
		buf = stackBuf[:need]
	} else {
		buf = make([]byte, need)
	}
	if allDirect8 {
		for c := 0; c < outCh; c++ {
			cl := &s.chCache[indices[c]]
			pm := &s.planeMeta[cl.comp]
			if _, err := s.planes[cl.comp].ReadRowUint8(buf[c*stride:c*stride+stride], pm.bounds.Min.Y+s.mapPlaneY(pm, y)); err != nil {
				return false, err
			}
		}
		out := dst[:width*outCh]
		switch outCh {
		case 1:
			copy(out, buf[minX:minX+width])
		case 2:
			c0, c1 := buf[minX:minX+width], buf[stride+minX:stride+minX+width]
			for x := range width {
				off := x * 2
				out[off], out[off+1] = c0[x], c1[x]
			}
		case 3:
			c0, c1, c2 := buf[minX:minX+width], buf[stride+minX:stride+minX+width], buf[stride*2+minX:stride*2+minX+width]
			for x := range width {
				off := x * 3
				out[off], out[off+1], out[off+2] = c0[x], c1[x], c2[x]
			}
		case 4:
			c0, c1, c2, c3 := buf[minX:minX+width], buf[stride+minX:stride+minX+width], buf[stride*2+minX:stride*2+minX+width], buf[stride*3+minX:stride*3+minX+width]
			for x := range width {
				off := x * 4
				out[off], out[off+1], out[off+2], out[off+3] = c0[x], c1[x], c2[x], c3[x]
			}
		default:
			c0, c1, c2, c3, c4 := buf[minX:minX+width], buf[stride+minX:stride+minX+width], buf[stride*2+minX:stride*2+minX+width], buf[stride*3+minX:stride*3+minX+width], buf[stride*4+minX:stride*4+minX+width]
			for x := range width {
				off := x * 5
				out[off], out[off+1], out[off+2], out[off+3], out[off+4] = c0[x], c1[x], c2[x], c3[x], c4[x]
			}
		}
		return true, nil
	}
	for c := 0; c < outCh; c++ {
		idx := indices[c]
		if idx < 0 {
			for x := range width {
				dst[x*outCh+c] = 255
			}
			continue
		}
		cl := &s.chCache[idx]
		pm := &s.planeMeta[cl.comp]
		compRow := buf[:pm.bounds.Dx()]
		if _, err := s.planes[cl.comp].ReadRowUint8(compRow, pm.bounds.Min.Y+s.mapPlaneY(pm, y)); err != nil {
			return false, err
		}
		if cl.directX {
			src := compRow[minX : minX+width]
			if !cl.useLUT8 {
				for x := range width {
					dst[x*outCh+c] = src[x]
				}
			} else {
				lut := cl.lut8
				for x := range width {
					dst[x*outCh+c] = lut[src[x]]
				}
			}
			continue
		}
		if !cl.useLUT8 {
			for x := range width {
				dst[x*outCh+c] = compRow[s.mapPlaneX(pm, minX+x)]
			}
		} else {
			lut := cl.lut8
			for x := range width {
				dst[x*outCh+c] = lut[compRow[s.mapPlaneX(pm, minX+x)]]
			}
		}
	}
	return true, nil
}

// readRowPacked16 使用j2kgo.Component.ReadRowUint8/ReadRowUint16整行批量提取16位交错分量，支持sYCC与非零Min且与sample逐bit一致
// 入参: ctx 取消Context, dst 目标交错uint16切片, y 图像绝对行坐标, includeAlpha 是否附加Alpha通道, scratch 可选调用方局部行缓冲
// 返回: bool 是否完成批量提取, error 读取或取消错误
func (s *jpxSampleImage) readRowPacked16(ctx context.Context, dst []uint16, y int, includeAlpha bool, scratch *jpxRowScratch) (bool, error) {
	if s == nil {
		return false, nil
	}
	nCh := len(s.channels)
	if nCh != 1 && nCh != 3 && nCh != 4 {
		return false, nil
	}
	if s.ycc && nCh != 3 {
		return false, nil
	}
	outCh := nCh
	if includeAlpha {
		outCh++
	}
	width := s.bounds.Dx()
	if width <= 0 || y < s.bounds.Min.Y || y >= s.bounds.Max.Y || len(dst) < width*outCh {
		return false, nil
	}
	var indices [5]int
	copy(indices[:nCh], s.channels)
	if includeAlpha {
		indices[nCh] = s.alpha
	}
	maxPlaneW := 0
	for c := 0; c < outCh; c++ {
		idx := indices[c]
		if idx < 0 {
			continue
		}
		if idx >= len(s.chCache) {
			return false, nil
		}
		cl := &s.chCache[idx]
		pm := &s.planeMeta[cl.comp]
		if s.planes[cl.comp] == nil || pm.spec.Precision == 0 || pm.spec.Precision > 16 || pm.bounds.Dx() <= 0 || pm.bounds.Dy() <= 0 {
			return false, nil
		}
		if pm.bounds.Dx() > maxPlaneW {
			maxPlaneW = pm.bounds.Dx()
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	minX := s.bounds.Min.X
	var buf []uint16
	var stackBuf [2048]uint16
	if scratch != nil {
		if cap(scratch.buf16) < maxPlaneW {
			scratch.buf16 = make([]uint16, maxPlaneW)
		}
		buf = scratch.buf16[:maxPlaneW]
	} else if maxPlaneW <= len(stackBuf) {
		buf = stackBuf[:maxPlaneW]
	} else {
		buf = make([]uint16, maxPlaneW)
	}
	var stackTmp8 [2048]byte
	var localTmp8 []byte
	tmp8 := &localTmp8
	if scratch != nil {
		tmp8 = &scratch.tmp8
	}
	if s.ycc {
		clY := &s.chCache[indices[0]]
		pmY := &s.planeMeta[clY.comp]
		yRow16 := buf[:pmY.bounds.Dx()]
		if pmY.spec.Precision <= 8 {
			var b8 []byte
			if pmY.bounds.Dx() <= len(stackTmp8) {
				b8 = stackTmp8[:pmY.bounds.Dx()]
			} else {
				if cap(*tmp8) < pmY.bounds.Dx() {
					*tmp8 = make([]byte, pmY.bounds.Dx())
				}
				b8 = (*tmp8)[:pmY.bounds.Dx()]
			}
			if _, err := s.planes[clY.comp].ReadRowUint8(b8, pmY.bounds.Min.Y+s.mapPlaneY(pmY, y)); err != nil {
				return false, err
			}
			lut := clY.lut16
			for i, v := range b8 {
				yRow16[i] = lut[v]
			}
		} else {
			if _, err := s.planes[clY.comp].ReadRowUint16(yRow16, pmY.bounds.Min.Y+s.mapPlaneY(pmY, y)); err != nil {
				return false, err
			}
			if clY.palette != nil {
				pal := clY.palette
				last := len(pal) - 1
				for i, v := range yRow16 {
					yRow16[i] = pal[min(int(v), last)]
				}
			} else if pmY.spec.Precision != 16 {
				maximum, step := clY.maxVal, clY.step16
				if step != 0 {
					for i, v := range yRow16 {
						yRow16[i] = uint16(min(uint32(v), maximum) * step)
					}
				} else {
					half := maximum / 2
					for i, v := range yRow16 {
						yRow16[i] = uint16((min(uint32(v), maximum)*65535 + half) / maximum)
					}
				}
			}
		}
		cbRow16, err := s.readYCCChromaRow16(0, indices[1], y, scratch, tmp8)
		if err != nil {
			return false, err
		}
		crRow16, err := s.readYCCChromaRow16(1, indices[2], y, scratch, tmp8)
		if err != nil {
			return false, err
		}
		clCb, clCr := &s.chCache[indices[1]], &s.chCache[indices[2]]
		pmCb, pmCr := &s.planeMeta[clCb.comp], &s.planeMeta[clCr.comp]
		c0, c1 := s.chroma[0], s.chroma[1]
		out := dst[:width*outCh]
		for x := range width {
			gx := minX + x
			var vY, vCb, vCr uint16
			if clY.directX {
				vY = yRow16[gx]
			} else {
				vY = yRow16[s.mapPlaneX(pmY, gx)]
			}
			if clCb.directX {
				vCb = cbRow16[gx]
			} else {
				vCb = cbRow16[s.mapPlaneX(pmCb, gx)]
			}
			if clCr.directX {
				vCr = crRow16[gx]
			} else {
				vCr = crRow16[s.mapPlaneX(pmCr, gx)]
			}
			cb, cr := float64(vCb)-c0, float64(vCr)-c1
			yv := float64(vY)
			crR := 1.402 * cr
			cbG := 0.344136 * cb
			crG := 0.714136 * cr
			cbB := 1.772 * cb
			off := x * outCh
			out[off] = uint16(math.Round(math.Max(0, math.Min(65535, yv+crR))))
			out[off+1] = uint16(math.Round(math.Max(0, math.Min(65535, yv-cbG-crG))))
			out[off+2] = uint16(math.Round(math.Max(0, math.Min(65535, yv+cbB))))
		}
		if includeAlpha {
			aIdx := indices[3]
			if aIdx < 0 {
				for x := range width {
					out[x*4+3] = 65535
				}
			} else {
				clA := &s.chCache[aIdx]
				pmA := &s.planeMeta[clA.comp]
				compRow := buf[:pmA.bounds.Dx()]
				if _, err := s.planes[clA.comp].ReadRowUint16(compRow, pmA.bounds.Min.Y+s.mapPlaneY(pmA, y)); err != nil {
					return false, err
				}
				maximum, step := clA.maxVal, clA.step16
				for x := range width {
					var raw uint16
					if clA.directX {
						raw = compRow[minX+x]
					} else {
						raw = compRow[s.mapPlaneX(pmA, minX+x)]
					}
					if clA.palette != nil {
						out[x*4+3] = clA.palette[min(int(raw), len(clA.palette)-1)]
					} else if pmA.spec.Precision == 16 {
						out[x*4+3] = raw
					} else if step != 0 {
						out[x*4+3] = uint16(min(uint32(raw), maximum) * step)
					} else {
						out[x*4+3] = uint16((min(uint32(raw), maximum)*65535 + maximum/2) / maximum)
					}
				}
			}
		}
		return true, nil
	}
	for c := 0; c < outCh; c++ {
		idx := indices[c]
		if idx < 0 {
			for x := range width {
				dst[x*outCh+c] = 65535
			}
			continue
		}
		cl := &s.chCache[idx]
		pm := &s.planeMeta[cl.comp]
		pw := pm.bounds.Dx()
		if pm.spec.Precision <= 8 {
			var b8 []byte
			if pw <= len(stackTmp8) {
				b8 = stackTmp8[:pw]
			} else {
				if cap(*tmp8) < pw {
					*tmp8 = make([]byte, pw)
				}
				b8 = (*tmp8)[:pw]
			}
			if _, err := s.planes[cl.comp].ReadRowUint8(b8, pm.bounds.Min.Y+s.mapPlaneY(pm, y)); err != nil {
				return false, err
			}
			lut := cl.lut16
			if cl.directX {
				src := b8[minX : minX+width]
				for x := range width {
					dst[x*outCh+c] = lut[src[x]]
				}
			} else {
				for x := range width {
					dst[x*outCh+c] = lut[b8[s.mapPlaneX(pm, minX+x)]]
				}
			}
			continue
		}
		compRow := buf[:pw]
		if _, err := s.planes[cl.comp].ReadRowUint16(compRow, pm.bounds.Min.Y+s.mapPlaneY(pm, y)); err != nil {
			return false, err
		}
		maximum, step := cl.maxVal, cl.step16
		for x := range width {
			var raw uint16
			if cl.directX {
				raw = compRow[minX+x]
			} else {
				raw = compRow[s.mapPlaneX(pm, minX+x)]
			}
			var val uint16
			if cl.palette != nil {
				val = cl.palette[min(int(raw), len(cl.palette)-1)]
			} else if pm.spec.Precision == 16 {
				val = raw
			} else if step != 0 {
				val = uint16(min(uint32(raw), maximum) * step)
			} else {
				val = uint16((min(uint32(raw), maximum)*65535 + maximum/2) / maximum)
			}
			dst[x*outCh+c] = val
		}
	}
	return true, nil
}

// RGBA 返回预乘设备色预览，原始分量由图像解码流程解释
// 返回: uint32 红、绿、蓝及透明度
func (s jpxSample) RGBA() (uint32, uint32, uint32, uint32) {
	r, g, b := uint32(s.values[0]), uint32(s.values[1]), uint32(s.values[2])
	if s.cmyk {
		r, g, b, _ = s.values.RGBA()
	}
	a := uint32(s.alpha)
	return r * a / 65535, g * a / 65535, b * a / 65535, a
}

// Unwrap 返回被包装的底层图像
// 返回: image.Image 底层图像
func (p *pngPrecisionImage) Unwrap() image.Image {
	return p.Image
}

// NRGBA64At 读取非预乘颜色及独立透明度
// 入参: x 横坐标, y 纵坐标
// 返回: color.NRGBA64 十六位颜色
func (p *pngPrecisionImage) NRGBA64At(x, y int) color.NRGBA64 {
	return imageNRGBA64At(p.Image, x, y)
}

// ColorModel 返回归一化后的八位非预乘调色板
// 返回: color.Model 调色板颜色模型
func (p *pngNormalizedPaletteImage) ColorModel() color.Model {
	return p.palette
}

// At 按索引返回归一化后的八位非预乘颜色
// 入参: x 横坐标, y 纵坐标
// 返回: color.Color 非预乘颜色
func (p *pngNormalizedPaletteImage) At(x, y int) color.Color {
	if len(p.palette) == 0 {
		return color.NRGBA{}
	}
	if !image.Pt(x, y).In(p.Bounds()) {
		return p.palette[0]
	}
	idx := int(p.ColorIndexAt(x, y))
	if idx >= len(p.palette) {
		return color.NRGBA{}
	}
	return p.palette[idx]
}

// prepare 更新颜色及遮罩行缓存，在读取样本期间检查取消
// 入参: ctx 取消上下文, y 输出行坐标
// 返回: error 取消错误
func (s *pngRowSampler) prepare(ctx context.Context, y int) error {
	if err := prepareImageRows(ctx, s.source, y, y+1); err != nil {
		return err
	}
	if s.colors != nil {
		if err := s.colors.prepare(ctx, y); err != nil {
			return err
		}
	}
	if s.mask != nil {
		return s.mask.prepare(ctx, y)
	}
	return ctx.Err()
}

// sample 使用缓存样本执行原有预乘插值和整数舍入，再合成遮罩
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *pngRowSampler) sample(x, y int) color.NRGBA64 {
	if s.device == nil {
		return imageNRGBA64At(s.source, x, y)
	}
	var pixel color.NRGBA64
	if s.colors != nil {
		pixel = s.colors.sample(x)
	} else {
		pixel = imageNRGBA64At(s.device.source, x, y)
	}
	alpha := uint32(65535)
	if s.mask != nil {
		alpha = uint32(s.mask.red(x))
	} else if s.device.mask != nil {
		alpha = uint32(imageRGBA64At(s.device.mask, x, y).R)
	}
	if s.device.mask != nil && s.device.inverted {
		alpha = 65535 - alpha
	}
	return s.device.combineAlpha(pixel, alpha)
}

// prepare 仅在源行变化时批量读取原始样本，取消后不继续填充缓存
// 入参: ctx 取消上下文, y 输出行坐标
// 返回: error 取消错误
func (s *pngResampleRows) prepare(ctx context.Context, y int) error {
	b := s.resample.source.Bounds()
	coordinate := (float64(y-s.resample.bounds.Min.Y)+.5)*float64(b.Dy())/float64(s.resample.bounds.Dy()) - .5
	low := int(math.Floor(coordinate))
	s.weightY = coordinate - float64(low)
	rows := [2]int{b.Min.Y + min(b.Dy()-1, max(0, low)), b.Min.Y + min(b.Dy()-1, max(0, low+1))}
	if s.valid[1] && s.y[1] == rows[0] {
		s.rows[0], s.rows[1] = s.rows[1], s.rows[0]
		s.y[0], s.y[1] = s.y[1], s.y[0]
		s.valid[0], s.valid[1] = s.valid[1], s.valid[0]
	}
	for n, row := range rows {
		if s.valid[n] && s.y[n] == row {
			continue
		}
		s.valid[n] = false
		if err := readRGBA64SourceRow(ctx, s.rows[n], s.resample.source, b, row); err != nil {
			return err
		}
		s.y[n], s.valid[n] = row, true
	}
	return ctx.Err()
}

// sample 使用缓存执行预乘插值，已知不透明时不重复插值覆盖率
// 入参: x 输出横向坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *pngResampleRows) sample(x int) color.NRGBA64 {
	column := s.x[x-s.resample.bounds.Min.X]
	a, b, c, d := s.rows[0][column.left], s.rows[0][column.right], s.rows[1][column.left], s.rows[1][column.right]
	alpha := uint16(65535)
	if a.A != 65535 || b.A != 65535 || c.A != 65535 || d.A != 65535 {
		alpha = pngInterpolate(a.A, b.A, c.A, d.A, column.weight, s.weightY)
	}
	return imageUnpremultiply(color.RGBA64{
		R: pngInterpolate(a.R, b.R, c.R, d.R, column.weight, s.weightY),
		G: pngInterpolate(a.G, b.G, c.G, d.G, column.weight, s.weightY),
		B: pngInterpolate(a.B, b.B, c.B, d.B, column.weight, s.weightY),
		A: alpha,
	})
}

// red 直接读取遮罩插值后的预乘灰度，避免反预乘往返的舍入损失
// 入参: x 输出横向坐标
// 返回: uint16 遮罩覆盖率
func (s *pngResampleRows) red(x int) uint16 {
	column := s.x[x-s.resample.bounds.Min.X]
	a, b, c, d := s.rows[0][column.left], s.rows[0][column.right], s.rows[1][column.left], s.rows[1][column.right]
	return pngInterpolate(a.R, b.R, c.R, d.R, column.weight, s.weightY)
}

// Write 在写入前后检查取消，不接受未报告错误的短写
// 入参: data 输出数据
// 返回: int 已写字节数, error 取消或写入错误
func (w pngContextWriter) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = w.ctx.Err()
	}
	return n, err
}
