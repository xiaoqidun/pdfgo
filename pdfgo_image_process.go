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
	"math/big"
	"math/bits"
	"os"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/j2kgo"
	"github.com/xiaoqidun/jbig2"
)

// jpxRowMemoryLimit 设置条带样本与小波重建缓冲的估算内存目标
const jpxRowMemoryLimit = 8 << 20

// inv255FloatLUT 预计算8位整数样本归一化到[0,1]区间的浮点查找表
var inv255FloatLUT = func() [256]float64 {
	var t [256]float64
	for i := range t {
		t[i] = float64(i) / 255.0
	}
	return t
}()

// mul257FloatLUT 预计算8位整数扩展到16位后的浮点查找表，与float64(uint16(v)*257)逐bit一致
var mul257FloatLUT = func() [256]float64 {
	var t [256]float64
	for i := range t {
		t[i] = float64(uint16(i) * 257)
	}
	return t
}()

// imageColorCachePool 复用单次图像解码使用的96KiB精确颜色缓存，配合世代号实现O(1)零清零复用
var imageColorCachePool = sync.Pool{
	New: func() any {
		return &imageColorCache{gen: 1}
	},
}

// imageColorEntry 保存完全相同输入分量和背景还原透明度的颜色，包含色键透明度但不叠加遮罩
type imageColorEntry struct {
	key   [5]uint16
	pixel color.NRGBA64
	gen   uint32
}

// imageColorCache 在单次图像解码内固定保存4096项，不近似输入或保留颜色配置文件
type imageColorCache struct {
	gen     uint32
	entries [4096]imageColorEntry
}

// ImageComponents 保存经Decode、索引映射及遮罩处理后的16位非预乘颜色分量，Pix交错保存各通道分量与透明度
// DecodeComponentsView的设备色Pix可为空，请通过ValuesAt读取只读分量；模板图像保留灰度样本，由调用方应用填充色
// Process保留原生过程通道并由ValuesAt返回；Colorants与Tints保留专色名称与逐像素浓度
// ColorantAlpha仅在备用色None时保存源遮罩，为nil时复用Pix透明度
type ImageComponents struct {
	Space         *ColorSpace
	Process       *ProcessColorants
	ColorantSpace *ColorantSpace
	Rect          image.Rectangle
	Pix           []uint16
	Colorants     []Name
	Tints         []uint16
	ColorantAlpha []uint16
	view          *imageComponentView
	processOnly   bool
}

// imageComponentView 在独立原始样本上应用设备色映射，不展开整幅十六位缓冲
type imageComponentView struct {
	source        image.Image
	mask          *imageResample
	channels      int
	ranges        []float64
	keys          []float64
	matte         []float64
	inverted      bool
	embedded      bool
	maximum       float64
	maxima        []float64
	fastSimple    bool
	fastLUT       bool
	decodeLUT     [4][256]float64
	srcNRGBA      *image.NRGBA
	srcRGBA       *image.RGBA
	srcGray       *image.Gray
	srcYCbCr      *image.YCbCr
	srcNRGBA64    *image.NRGBA64
	srcPacked1    *packedGrayImage
	srcPackedGray *packedGrayImage
	srcPackedRGB  *packedRGB8Image
	srcCMYK       *image.CMYK
	srcPackedCMYK *packedCMYKImage
	maskGray      *image.Gray
	maskPacked1   *packedGrayImage
	maskDirect    bool
}

// imageComponentSample 保留超过四色的原始图像分量
type imageComponentSample interface {
	color.Color
	component(int) uint16
}

// packedDeviceNImage 按行保留任意数量专色的紧凑样本
type packedDeviceNImage struct {
	data                    []byte
	rect                    image.Rectangle
	stride, depth, channels int
}

// packedDeviceNSample 按需读取专色像素，不截断原始分量
type packedDeviceNSample struct {
	source *packedDeviceNImage
	x, y   int
}

// jpxDeviceNSample 按需读取JPEG2000专色及独立透明度
type jpxDeviceNSample struct {
	source *jpxSampleImage
	x, y   int
}

// resampledDeviceNSample 保留重采样后的全部专色分量及透明度
type resampledDeviceNSample struct {
	samples [4]imageComponentSample
	weights [4]float64
}

// mappedGrayImage 在紧凑灰度样本上按需应用Decode映射
type mappedGrayImage struct {
	source    *packedGrayImage
	lookup    [256]uint16
	byteExact bool
}

// pngGrayAlphaImage 标记已经验证的等值灰度通道，保留原始非预乘透明样本
type pngGrayAlphaImage struct {
	image.Image
}

// ImageProcess 保存已校验的原生图像采样，源分量和色料定义在使用期间须保持只读
// 不复制像素缓冲，可并发采样，不执行备用变换或图像插值
type ImageProcess struct {
	source  *ImageComponents
	process *ColorantProcess
}

// imageScaleSource 为延迟图像补齐预乘采样接口，避免缩放器跳过非预乘目标
type imageScaleSource struct{ image.Image }

// catmullRomSpan 保存目标轴上单个输出坐标对应的源采样权重区间
type catmullRomSpan struct {
	start              int
	end                int
	invTotalWeight     float64
	invTotalWeightFFFF float64
}

// catmullRomContrib 保存单个源坐标对目标像素的卷积权重
type catmullRomContrib struct {
	coord  int
	weight float64
}

// catmullRomDistrib 保存一维Catmull-Rom缩放权重分布
type catmullRomDistrib struct {
	spans    []catmullRomSpan
	contribs []catmullRomContrib
}

// catmullRomHorizScratch 保存单个工作Goroutine水平解包复用的行缓冲
type catmullRomHorizScratch struct {
	premul []uint16
	rgb16  []uint16
	gray   []byte
	row8   []byte
	rgba64 []color.RGBA64
}

// imageRowContext 管理一次图像导出使用的区域解码器
type imageRowContext struct {
	sources []*jpxSampleImage
}

// jpxRowReader 保存完整图像信息及当前已解码的行范围
type jpxRowReader struct {
	decoder *j2kgo.Decoder
	info    j2kgo.Info
	planes  []image.Rectangle
	ready   image.Rectangle
	margin  int
	height  int
}

// rowGrayImage 按需映射灰度样本，避免展开整幅遮罩
type rowGrayImage struct {
	source    *jpxSampleImage
	lower     float64
	upper     float64
	byteExact bool
}

// imageUnwrapper 允许包装图像暴露底层原生图像以启用快速路径
type imageUnwrapper interface {
	Unwrap() image.Image
}

// PNGEncodeOptions 配置PDF图像直出PNG时的压缩等级、广色域ICC保留与色键tRNS透明块策略
// CompressionLevel为0或-1时使用默认压缩等级并允许零重压IDAT直通，1至9为压缩等级，-2表示无压缩
// PreserveICC为真时对合规灰度/RGB ICCBased图像保留原始分量并嵌入PNG iCCP块，避免色域裁剪
// AllowTRNS为真时对色键Mask图像优先写出PNG tRNS透明块而非展开为32位RGBA
type PNGEncodeOptions struct {
	CompressionLevel int
	PreserveICC      bool
	AllowTRNS        bool
}

// pngDirectReader 包装bytes.Reader并实现io.ByteReader，确保zlib精确计数消耗字节不超读
type pngDirectReader struct {
	r *bytes.Reader
}

// pngTRNSInjectWriter 在首个IDAT块之前流式插入灰度或真彩色tRNS块，随后零拷贝透传底层写入
type pngTRNSInjectWriter struct {
	dst  io.Writer
	trns []byte
	buf  []byte
	pos  int
	done bool
	err  error
}

// pngDirectSpec 描述满足零重压IDAT直通或无预测器流式直传的PDF图像格式参数
type pngDirectSpec struct {
	kind       int
	components int
	bits       int
	rowBytes   int
	plte       []byte
	palette    []color.NRGBA
	iccp       []byte
	trns       []byte
}

// resampleTap 保存单像素双线性重采样的左右源字节偏移与互补定点数权重，16字节对齐并合并切片分配
type resampleTap struct {
	left  int32
	right int32
	wx0   uint32
	wx    uint32
}

// imageResampleRowReader 为8位1/3/4通道重采样源提供零拷贝直读或2行滚动缓存与预计算水平映射的零虚调用整行读取器
type imageResampleRowReader struct {
	resample   *imageResample
	rawSource  image.Image
	srcBounds  image.Rectangle
	channels   int
	srcW, srcH int
	dstW, dstH int
	directPix  []byte
	directStep int
	directBase int
	xNear      []int32
	xTaps      []resampleTap
	rows       [2][]byte
	rowY       [2]int
	valid      [2]bool
	jpxScratch jpxRowScratch
}

// acquireImageColorCache 从对象池获取并推进世代号以O(1)逻辑清空颜色缓存
// 返回: *imageColorCache 可用颜色缓存
func acquireImageColorCache() *imageColorCache {
	c := imageColorCachePool.Get().(*imageColorCache)
	c.gen++
	if c.gen == 0 {
		clear(c.entries[:])
		c.gen = 1
	}
	return c
}

// releaseImageColorCache 将颜色缓存归还对象池以供后续图像解码复用
// 入参: c 待归还缓存
func releaseImageColorCache(c *imageColorCache) {
	if c != nil {
		imageColorCachePool.Put(c)
	}
}

// compactPNGPhysical 优化带像素密度的PNG，有损资源模式允许转JPEG并同步物理密度
// 入参: ctx 取消上下文, data 原PNG, best 已有候选, density 已校验的pHYs块, options 压缩配置, size 像素需求, resource 是否允许更换格式
// 返回: []byte 更小的图片编码, error 编码或取消错误
func compactPNGPhysical(ctx context.Context, data, best, density []byte, options CompressionOptions, size image.Point, resource bool) ([]byte, error) {
	candidate, err := compactPNG(ctx, data, best, options, size, resource)
	if err != nil {
		return nil, err
	}
	before := image.Pt(int(binary.BigEndian.Uint32(data[16:])), int(binary.BigEndian.Uint32(data[20:])))
	if bytes.HasPrefix(candidate, []byte{255, 216}) {
		config, err := jpeg.DecodeConfig(&contextInput{ctx: ctx, reader: bytes.NewReader(candidate)})
		if err != nil {
			return nil, err
		}
		jfif, ok := jfifSegmentFromPNGPhysical(density, before, image.Pt(config.Width, config.Height))
		if !ok || len(candidate)+len(jfif) >= len(best) || len(candidate)+len(jfif) > optimizationBufferLimit {
			return best, ctx.Err()
		}
		return insertJPEGSegments(candidate, jfif), ctx.Err()
	}
	if len(candidate)+len(density) >= len(best) || len(candidate)+len(density) > optimizationBufferLimit {
		return best, ctx.Err()
	}
	config, err := png.DecodeConfig(&contextInput{ctx: ctx, reader: bytes.NewReader(candidate)})
	if err != nil {
		return nil, err
	}
	chunk, ok := resizePNGPhysical(density, before, image.Pt(config.Width, config.Height))
	if !ok {
		return best, ctx.Err()
	}
	result := make([]byte, len(candidate)+len(chunk))
	copy(result, candidate[:33])
	copy(result[33:], chunk)
	copy(result[33+len(chunk):], candidate[33:])
	return result, ctx.Err()
}

// jfifSegmentFromPNGPhysical 将PNG物理密度块按缩放后尺寸转换为JFIF应用段
// 入参: chunk 已校验的pHYs块, before 原尺寸, after 新尺寸
// 返回: []byte JFIF应用段, bool 密度是否可安全表示
func jfifSegmentFromPNGPhysical(chunk []byte, before, after image.Point) ([]byte, bool) {
	scaled, ok := resizePNGPhysical(chunk, before, after)
	if !ok {
		return nil, false
	}
	x, y := uint64(binary.BigEndian.Uint32(scaled[8:])), uint64(binary.BigEndian.Uint32(scaled[12:]))
	if x == 0 && y == 0 {
		return nil, true
	}
	if x == 0 || y == 0 {
		return nil, false
	}
	unit := byte(0)
	var dx, dy uint64
	if scaled[16] == 0 {
		ratio := new(big.Rat).SetFrac64(int64(x), int64(y))
		dx, dy = ratio.Num().Uint64(), ratio.Denom().Uint64()
	} else if x%100 == 0 && y%100 == 0 && x/100 <= 65535 && y/100 <= 65535 {
		unit, dx, dy = 2, x/100, y/100
	} else {
		unit = 1
		dx = max(1, (x*254+5000)/10000)
		dy = max(1, (y*254+5000)/10000)
	}
	if dx == 0 || dy == 0 || dx > 65535 || dy > 65535 {
		return nil, false
	}
	segment := []byte{0xff, 0xe0, 0, 16, 'J', 'F', 'I', 'F', 0, 1, 1, unit, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(segment[12:], uint16(dx))
	binary.BigEndian.PutUint16(segment[14:], uint16(dy))
	return segment, true
}

// resizePNGPhysical 按缩放后的像素数更新密度，相对单位保留精确比例
// 入参: chunk 已校验的pHYs块, before 原尺寸, after 新尺寸
// 返回: []byte 密度块，可能引用输入, bool 是否可在PNG整数范围内表示
func resizePNGPhysical(chunk []byte, before, after image.Point) ([]byte, bool) {
	if before == after {
		return chunk, true
	}
	x, y := uint64(binary.BigEndian.Uint32(chunk[8:])), uint64(binary.BigEndian.Uint32(chunk[12:]))
	if chunk[16] == 0 {
		if x == 0 || y == 0 {
			return nil, false
		}
		ratio := new(big.Rat).SetFrac64(int64(x)*int64(after.X), int64(y)*int64(after.Y))
		ratio.Mul(ratio, new(big.Rat).SetFrac64(int64(before.Y), int64(before.X)))
		if ratio.Num().BitLen() > 31 || ratio.Denom().BitLen() > 31 {
			return nil, false
		}
		x, y = ratio.Num().Uint64(), ratio.Denom().Uint64()
	} else {
		x = (x*uint64(after.X) + uint64(before.X)/2) / uint64(before.X)
		y = (y*uint64(after.Y) + uint64(before.Y)/2) / uint64(before.Y)
		if x > math.MaxInt32 || y > math.MaxInt32 || x == 0 && binary.BigEndian.Uint32(chunk[8:]) != 0 || y == 0 && binary.BigEndian.Uint32(chunk[12:]) != 0 {
			return nil, false
		}
	}
	result := bytes.Clone(chunk)
	binary.BigEndian.PutUint32(result[8:], uint32(x))
	binary.BigEndian.PutUint32(result[12:], uint32(y))
	binary.BigEndian.PutUint32(result[17:], crc32.ChecksumIEEE(result[4:17]))
	return result, true
}

// resizeJPEGPhysical 同步JPEG降采样后的JFIF密度，直接扫描保留元数据避免剥离偏移错位
// 入参: ctx 取消上下文, metadata 独占的元数据缓冲, before 原尺寸, after 新尺寸
// 返回: bool 密度是否可表示, error 取消错误
func resizeJPEGPhysical(ctx context.Context, metadata []byte, before, after image.Point) (bool, error) {
	if before == after {
		return true, ctx.Err()
	}
	valid, found := true, false
	for start := 0; start < len(metadata); {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		marker := start
		for marker < len(metadata) && metadata[marker] == 255 {
			marker++
		}
		if marker == start || marker+3 > len(metadata) {
			return false, nil
		}
		size := int(binary.BigEndian.Uint16(metadata[marker+1:]))
		end := marker + 1 + size
		if size < 2 || end > len(metadata) {
			return false, nil
		}
		payload := metadata[marker+3 : end]
		if metadata[marker] == 0xe0 && bytes.HasPrefix(payload, []byte("JFIF\x00")) {
			if found || !resizeJFIFDensity(payload, before, after) {
				valid = false
			}
			found = true
		}
		start = end
	}
	return valid, ctx.Err()
}

// resizeJFIFDensity 更新JFIF有效载荷中的密度，绝对单位四舍五入，相对单位保留精确比例
// 入参: payload 独占的JFIF有效载荷, before 原尺寸, after 新尺寸
// 返回: bool 是否可在非零16位密度范围内表示
func resizeJFIFDensity(payload []byte, before, after image.Point) bool {
	if len(payload) < 14 || len(payload) != 14+3*int(payload[12])*int(payload[13]) || payload[7] > 2 {
		return false
	}
	x, y := uint64(binary.BigEndian.Uint16(payload[8:])), uint64(binary.BigEndian.Uint16(payload[10:]))
	if x == 0 || y == 0 || before.X <= 0 || before.Y <= 0 || after.X <= 0 || after.Y <= 0 || before.X > 65535 || before.Y > 65535 || after.X > 65535 || after.Y > 65535 {
		return false
	}
	if payload[7] == 0 {
		ratio := new(big.Rat).SetFrac64(int64(x)*int64(after.X), int64(y)*int64(after.Y))
		ratio.Mul(ratio, new(big.Rat).SetFrac64(int64(before.Y), int64(before.X)))
		x, y = ratio.Num().Uint64(), ratio.Denom().Uint64()
	} else {
		x = (x*uint64(after.X) + uint64(before.X)/2) / uint64(before.X)
		y = (y*uint64(after.Y) + uint64(before.Y)/2) / uint64(before.Y)
	}
	if x == 0 || y == 0 || x > 65535 || y > 65535 {
		return false
	}
	binary.BigEndian.PutUint16(payload[8:], uint16(x))
	binary.BigEndian.PutUint16(payload[10:], uint16(y))
	return true
}

// numberValue 将PDF数值对象转换为float64
// 入参: obj PDF对象
// 返回: float64 数值, bool 是否为有限数值
func numberValue(obj Object) (float64, bool) {
	switch v := obj.(type) {
	case Integer:
		return float64(v), true
	case Real:
		f := float64(v)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

// clampIndexedPNGRow 按PDF标准将打包索引行中超出调色板上限的样本钳位至最大有效索引
// 入参: row 单行打包字节缓冲, width 图像宽度, bits 位深, maxIdx 最大合法索引
func clampIndexedPNGRow(row []byte, width, bits int, maxIdx byte) {
	switch bits {
	case 8:
		for x := range width {
			if row[x] > maxIdx {
				row[x] = maxIdx
			}
		}
	case 4:
		full := width >> 1
		for idx := range full {
			b := row[idx]
			hi := b >> 4
			lo := b & 0x0F
			if hi > maxIdx {
				hi = maxIdx
			}
			if lo > maxIdx {
				lo = maxIdx
			}
			row[idx] = (hi << 4) | lo
		}
		if width&1 != 0 {
			hi := row[full] >> 4
			if hi > maxIdx {
				hi = maxIdx
			}
			row[full] = hi << 4
		}
	case 2:
		for idx := range row {
			b := row[idx]
			var out byte
			for k := range 4 {
				if idx*4+k >= width {
					break
				}
				shift := uint(6 - k*2)
				v := (b >> shift) & 0x03
				if v > maxIdx {
					v = maxIdx
				}
				out |= v << shift
			}
			row[idx] = out
		}
	case 1:
		if maxIdx == 0 {
			clear(row)
		}
	}
}

// validateFlateRawImageStream 预校验无预测器Flate图像流的完整性、全零尾部与解压预算，避免写出半截PNG
// 入参: ctx 取消上下文, raw 压缩流字节, expectedBytes 期望样本字节数, maxBytes 流解压字节上限
// 返回: bool 是否验证通过可安全流式写出, error 取消或超限错误
func validateFlateRawImageStream(ctx context.Context, raw []byte, expectedBytes, maxBytes int64) (bool, error) {
	br := acquireBytesReader(raw)
	zr, err := acquireZlibReader(br)
	if err != nil {
		releaseBytesReader(br)
		return false, nil
	}
	var buf [16384]byte
	var total int64
	valid := true
	var fatalErr error
	for {
		if cerr := ctx.Err(); cerr != nil {
			fatalErr = cerr
			valid = false
			break
		}
		chunk := buf[:]
		if maxBytes > 0 {
			remain := maxBytes - total
			if remain < 0 {
				fatalErr = fmt.Errorf("Flate %w", ErrStreamLimitExceeded)
				valid = false
				break
			}
			if remain < int64(len(chunk)) {
				chunk = chunk[:remain+1]
			}
		}
		n, rerr := zr.Read(chunk)
		if n > 0 {
			prev := total
			total += int64(n)
			if maxBytes > 0 && total > maxBytes {
				fatalErr = fmt.Errorf("Flate %w", ErrStreamLimitExceeded)
				valid = false
				break
			}
			if total > expectedBytes {
				start := 0
				if prev < expectedBytes {
					start = int(expectedBytes - prev)
				}
				for k := start; k < n; k++ {
					if chunk[k] != 0 {
						valid = false
						break
					}
				}
				if !valid {
					break
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			valid = false
			break
		}
	}
	cerr := zr.Close()
	releaseZlibReader(zr)
	releaseBytesReader(br)
	if fatalErr != nil {
		return false, fatalErr
	}
	if !valid || cerr != nil || total < expectedBytes {
		return false, nil
	}
	return true, nil
}

// normalizePNGEncodeLevel 归一化PNG编码压缩级别，0与-1均视为默认（0），-2为无压缩，其余映射至1至9
// 入参: level 原始压缩级别
// 返回: int 归一化压缩级别
func normalizePNGEncodeLevel(level int) int {
	if level == gfxgo.PNGNoCompression {
		return gfxgo.PNGNoCompression
	}
	if level <= 0 {
		return 0
	}
	if level > 9 {
		return 9
	}
	return level
}

// packDirectPNGRow 将已解码的原始颜色样本行打包为PNG扫描线字节布局，支持灰度、真彩与索引样本
// 入参: dst 目标扫描线缓冲, samples 原始样本图像, y 行号, width 图像宽度, bits 位深, kind PNG颜色类型
// 返回: bool 是否成功打包该样本类型
func packDirectPNGRow(dst []byte, samples image.Image, y, width, bits, kind int) bool {
	b := samples.Bounds()
	if b.Dx() != width || y < 0 || y >= b.Dy() {
		return false
	}
	sy := b.Min.Y + y
	switch kind {
	case 0, 3:
		switch s := samples.(type) {
		case *packedGrayImage:
			if s.depth != bits {
				return false
			}
			off := y * s.stride
			if off+len(dst) > len(s.data) {
				return false
			}
			copy(dst, s.data[off:off+len(dst)])
			return true
		case *image.Gray:
			if bits != 8 {
				return false
			}
			off := s.PixOffset(b.Min.X, sy)
			copy(dst, s.Pix[off:off+width])
			return true
		case *image.Gray16:
			if bits != 16 || kind != 0 {
				return false
			}
			off := s.PixOffset(b.Min.X, sy)
			copy(dst, s.Pix[off:off+width*2])
			return true
		case *jbig2.Image:
			if s == nil || bits != 1 || kind != 0 || s.ColorModel() != color.GrayModel {
				return false
			}
			clear(dst)
			for x := range width {
				if s.GrayAt(b.Min.X+x, sy).Y >= 128 {
					dst[x>>3] |= 0x80 >> uint(x&7)
				}
			}
			return true
		case *jpxSampleImage:
			if s == nil || s.cmyk || s.ycc || s.alpha >= 0 || s.rows != nil || len(s.channels) != 1 {
				return false
			}
			ch := s.channels[0]
			if kind == 3 {
				if len(s.mapping) != 0 || s.precision(ch) != bits || (ch < len(s.chCache) && s.chCache[ch].palette != nil) {
					return false
				}
			}
			switch bits {
			case 1, 2, 4:
				clear(dst)
				maxVal := uint32((1 << bits) - 1)
				for x := range width {
					v := s.sample(ch, b.Min.X+x, sy)
					setPackedSample(dst, int64(x), bits, uint16((uint32(v)*maxVal+32767)/65535))
				}
				return true
			case 8:
				for x := range width {
					v := s.sample(ch, b.Min.X+x, sy)
					dst[x] = byte((uint32(v) + 128) / 257)
				}
				return true
			case 16:
				if kind != 0 {
					return false
				}
				for x := range width {
					binary.BigEndian.PutUint16(dst[x*2:], s.sample(ch, b.Min.X+x, sy))
				}
				return true
			}
		}
	case 2:
		switch s := samples.(type) {
		case *packedRGB8Image:
			if bits != 8 {
				return false
			}
			off := y * s.stride
			if off+len(dst) > len(s.data) {
				return false
			}
			copy(dst, s.data[off:off+len(dst)])
			return true
		case *image.RGBA:
			if bits != 8 {
				return false
			}
			off := s.PixOffset(b.Min.X, sy)
			row := s.Pix[off : off+width*4]
			for x := range width {
				si, di := x*4, x*3
				dst[di], dst[di+1], dst[di+2] = row[si], row[si+1], row[si+2]
			}
			return true
		case *image.NRGBA:
			if bits != 8 {
				return false
			}
			off := s.PixOffset(b.Min.X, sy)
			row := s.Pix[off : off+width*4]
			for x := range width {
				si, di := x*4, x*3
				dst[di], dst[di+1], dst[di+2] = row[si], row[si+1], row[si+2]
			}
			return true
		case *image.YCbCr:
			if bits != 8 {
				return false
			}
			for x := range width {
				c := s.YCbCrAt(b.Min.X+x, sy)
				r, g, bl := color.YCbCrToRGB(c.Y, c.Cb, c.Cr)
				di := x * 3
				dst[di], dst[di+1], dst[di+2] = r, g, bl
			}
			return true
		case *image.NRGBA64:
			if bits != 16 {
				return false
			}
			off := s.PixOffset(b.Min.X, sy)
			row := s.Pix[off : off+width*8]
			for x := range width {
				si, di := x*8, x*6
				copy(dst[di:di+6], row[si:si+6])
			}
			return true
		case *image.RGBA64:
			if bits != 16 {
				return false
			}
			off := s.PixOffset(b.Min.X, sy)
			row := s.Pix[off : off+width*8]
			for x := range width {
				si, di := x*8, x*6
				copy(dst[di:di+6], row[si:si+6])
			}
			return true
		case *jpxSampleImage:
			if s == nil || s.cmyk || s.alpha >= 0 || s.rows != nil || len(s.channels) != 3 {
				return false
			}
			switch bits {
			case 8:
				for x := range width {
					p := s.pixel(b.Min.X+x, sy)
					di := x * 3
					dst[di] = byte((uint32(p.values[0]) + 128) / 257)
					dst[di+1] = byte((uint32(p.values[1]) + 128) / 257)
					dst[di+2] = byte((uint32(p.values[2]) + 128) / 257)
				}
				return true
			case 16:
				for x := range width {
					p := s.pixel(b.Min.X+x, sy)
					di := x * 6
					binary.BigEndian.PutUint16(dst[di:], p.values[0])
					binary.BigEndian.PutUint16(dst[di+2:], p.values[1])
					binary.BigEndian.PutUint16(dst[di+4:], p.values[2])
				}
				return true
			}
		}
	}
	return false
}

// writePNGICCPChunkWithZlib 将原始ICC配置压缩并写出标准RFC 2083 iCCP辅助块
// 入参: w 输出流, profile 原始ICC字节
// 返回: error 压缩或写入错误
func writePNGICCPChunkWithZlib(w io.Writer, profile []byte) error {
	var zbuf bytes.Buffer
	zw := imageCompressor(&zbuf)
	_, werr := zw.Write(profile)
	cerr := zw.Close()
	releaseImageCompressor(zw)
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	header := []byte{'I', 'C', 'C', 0, 0}
	return writePNGChunk(w, "iCCP", header, zbuf.Bytes())
}

// decodeGrayImageOpaqueContext 应用灰度映射并在遍历写缓冲时单遍合并遮罩不透明探测
// 入参: ctx 取消上下文, samples 独立样本, lower 映射起点, upper 映射终点, maxBytes 流解压字节上限, checkOpaque 是否合并探测不透明, inverted 是否反相遮罩
// 返回: image.Image 灰度图像, bool 是否已完成不透明探测, bool 是否全不透明, error 尺寸、超限或取消错误
func decodeGrayImageOpaqueContext(ctx context.Context, samples image.Image, lower, upper float64, maxBytes int64, checkOpaque, inverted bool) (image.Image, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	bounds := samples.Bounds()
	if source, ok := samples.(*jpxSampleImage); ok && source.rows != nil {
		byteExact := imageByteExact(source) && (lower == 0 && upper == 1 || lower == 1 && upper == 0)
		pixelBytes := 2
		if byteExact {
			pixelBytes = 1
		}
		if _, _, err := imageCompositeBufferSize(bounds.Dx(), bounds.Dy(), pixelBytes, maxBytes); err != nil {
			return nil, false, false, err
		}
		return &rowGrayImage{source: source, lower: lower, upper: upper, byteExact: byteExact}, false, false, nil
	}
	want16 := uint16(65535)
	if inverted {
		want16 = 0
	}
	if source, ok := samples.(*image.Gray16); ok {
		if _, _, err := imageCompositeBufferSize(bounds.Dx(), bounds.Dy(), 2, maxBytes); err != nil {
			return nil, false, false, err
		}
		if lower != 0 || upper != 1 {
			allOpaque := true
			for y := 0; y < bounds.Dy(); y++ {
				if err := ctx.Err(); err != nil {
					return nil, false, false, err
				}
				row := source.Pix[y*source.Stride:]
				for x := 0; x < bounds.Dx(); x++ {
					value := uint16(row[2*x])<<8 | uint16(row[2*x+1])
					value = uint16(math.Round(math.Max(0, math.Min(1, functionValue(float64(value)/65535, lower, upper))) * 65535))
					row[2*x], row[2*x+1] = byte(value>>8), byte(value)
					if checkOpaque && value != want16 {
						allOpaque = false
					}
				}
			}
			return source, checkOpaque, allOpaque, nil
		}
		return source, false, false, nil
	}
	var source *image.Gray
	var packed *packedGrayImage
	maximum := 255
	switch value := samples.(type) {
	case *image.Gray:
		if lower == 0 && upper == 1 {
			if _, _, err := imageCompositeBufferSize(bounds.Dx(), bounds.Dy(), 1, maxBytes); err != nil {
				return nil, false, false, err
			}
			return value, false, false, nil
		}
		source = value
	case *packedGrayImage:
		if value.depth > 8 {
			return nil, false, false, nil
		}
		packed = value
		maximum = 1<<value.depth - 1
	default:
		return nil, false, false, nil
	}
	var lookup [256]uint16
	byteExact := true
	allMatch, anyMatch := true, false
	for n := 0; n <= maximum; n++ {
		value := float64(uint32(n)*65535/uint32(maximum)) / 65535
		lookup[n] = uint16(math.Round(math.Max(0, math.Min(1, functionValue(value, lower, upper))) * 65535))
		byteExact = byteExact && lookup[n]%257 == 0
		if lookup[n] == want16 {
			anyMatch = true
		} else {
			allMatch = false
		}
	}
	pixelBytes := 2
	if byteExact {
		pixelBytes = 1
	}
	if _, _, err := imageCompositeBufferSize(bounds.Dx(), bounds.Dy(), pixelBytes, maxBytes); err != nil {
		return nil, false, false, err
	}
	if packed != nil {
		img := &mappedGrayImage{source: packed, lookup: lookup, byteExact: byteExact}
		if checkOpaque && (allMatch || !anyMatch) {
			return img, true, allMatch, nil
		}
		return img, false, false, nil
	}
	var out8 *image.Gray
	var out16 *image.Gray16
	if byteExact {
		out8 = source
	} else {
		out16 = image.NewGray16(bounds)
	}
	allOpaque := true
	for y := 0; y < bounds.Dy(); y++ {
		if err := ctx.Err(); err != nil {
			return nil, false, false, err
		}
		row := source.Pix[y*source.Stride:]
		var output []byte
		if out8 != nil {
			output = out8.Pix[y*out8.Stride:]
		} else {
			output = out16.Pix[y*out16.Stride:]
		}
		for x := 0; x < bounds.Dx(); x++ {
			value := lookup[row[x]]
			if checkOpaque && value != want16 {
				allOpaque = false
			}
			if out8 != nil {
				output[x] = byte(value >> 8)
			} else {
				output[2*x], output[2*x+1] = byte(value>>8), byte(value)
			}
		}
	}
	if out8 != nil {
		return out8, checkOpaque, allOpaque, nil
	}
	return out16, checkOpaque, allOpaque, nil
}

// compactPNGGray 逐行编码灰度候选，支持精确降位和独立透明通道
// 入参: ctx 取消上下文, img 已验证灰度图像, depth 可精确表示样本的位深, alpha 是否保留透明通道, best 已有候选
// 返回: []byte 更小的编码, error 编码或取消错误
func compactPNGGray(ctx context.Context, img image.Image, depth int, alpha bool, best []byte) ([]byte, error) {
	var out bytes.Buffer
	maxLen := optimizationBufferLimit
	if len(best) > 0 {
		maxLen = min(len(best), optimizationBufferLimit)
	}
	limit := &optimizationBuffer{buffer: &out, limit: maxLen}
	bounds := img.Bounds()
	if depth == 8 && alpha {
		w, h := bounds.Dx(), bounds.Dy()
		streamEnc, err := gfxgo.NewPNGStreamEncoder(limit, gfxgo.PNGStreamOptions{
			Width:            w,
			Height:           h,
			Gray:             true,
			Opaque:           false,
			CompressionLevel: 9,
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
		nrgbaSrc, isNRGBA := img.(*image.NRGBA)
		var rowBuf []byte
		if !isNRGBA {
			rowBuf = make([]byte, w*4)
		}
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				_ = streamEnc.Close()
				return nil, err
			}
			var writeErr error
			if isNRGBA {
				srcRow := nrgbaSrc.Pix[nrgbaSrc.PixOffset(bounds.Min.X, bounds.Min.Y+y) : nrgbaSrc.PixOffset(bounds.Min.X, bounds.Min.Y+y)+w*4]
				writeErr = streamEnc.WriteRGBARows(ctx, srcRow, w*4, 1, false)
			} else {
				for x := 0; x < w; x++ {
					if x&4095 == 4095 {
						if err := ctx.Err(); err != nil {
							_ = streamEnc.Close()
							return nil, err
						}
					}
					c := imageNRGBAAt(img, bounds.Min.X+x, bounds.Min.Y+y)
					off := x * 4
					rowBuf[off], rowBuf[off+1], rowBuf[off+2], rowBuf[off+3] = c.R, c.G, c.B, c.A
				}
				writeErr = streamEnc.WriteRGBARows(ctx, rowBuf, w*4, 1, false)
			}
			if writeErr != nil {
				_ = streamEnc.Close()
				if limit.exceeded {
					if len(best) == 0 {
						return nil, io.ErrShortBuffer
					}
					return best, ctx.Err()
				}
				return nil, writeErr
			}
		}
		if err := streamEnc.Close(); err != nil {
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
	channels, kind := 1, 0
	if alpha {
		channels, kind = 2, 4
	}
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
	step := uint16(65535 / (1<<depth - 1))
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if depth < 8 {
			clear(row)
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if (x-bounds.Min.X)&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if depth < 8 {
				c := imageNRGBAAt(img, x, y)
				setPackedSample(row, int64(x-bounds.Min.X), depth, uint16(c.R)*257/step)
				continue
			}
			c := imageNRGBA64At(img, x, y)
			offset := (x - bounds.Min.X) * pixelBytes
			if depth == 8 {
				row[offset] = byte(c.R >> 8)
				if alpha {
					row[offset+1] = byte(c.A >> 8)
				}
			} else {
				binary.BigEndian.PutUint16(row[offset:], c.R)
				if alpha {
					binary.BigEndian.PutUint16(row[offset+2:], c.A)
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

// ResizeImage 按两轴像素需求等比缩小图片，保留灰度和透明通道，不修改输入
// 需求非正或无需缩小时返回原图；超出工作内存预算时保持原尺寸
// 入参: ctx 取消上下文, src 原图, size 像素需求
// 返回: image.Image 输出图片, error 参数或取消错误
func ResizeImage(ctx context.Context, src image.Image, size image.Point) (image.Image, error) {
	if ctx == nil || src == nil {
		return nil, fmt.Errorf("missing image resize context or source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateImageChain(ctx, src, true); err != nil {
		return nil, err
	}
	bounds := src.Bounds()
	if size.X <= 0 || size.Y <= 0 || bounds.Empty() {
		return src, nil
	}
	scaled := scaledImageSize(bounds.Dx(), bounds.Dy(), size)
	width, height := scaled.X, scaled.Y
	if width >= bounds.Dx() && height >= bounds.Dy() {
		return src, nil
	}
	if int64(width) > optimizationBufferLimit/4/int64(height) {
		return src, nil
	}
	rect := image.Rect(0, 0, width, height)
	var dst image.Image
	if _, ok := src.(*image.Gray); ok {
		dst = image.NewGray(rect)
	} else {
		dst = image.NewNRGBA(rect)
	}
	switch src.(type) {
	case *image.CMYK, *image.Paletted:
		src = imageScaleSource{Image: src}
	default:
		if _, ok := src.(image.RGBA64Image); !ok {
			src = imageScaleSource{Image: src}
		}
	}
	estSpan := int64(4)*int64(bounds.Dy())/int64(height) + 4
	estRing := int64(1)
	for estRing < estSpan && estRing < optimizationBufferLimit {
		estRing <<= 1
	}
	if int64(width) > optimizationBufferLimit/32/estRing || int64(bounds.Dx()) > optimizationBufferLimit/32 || int64(bounds.Dy()) > optimizationBufferLimit/32 {
		if err := scaleApproxBiLinear(ctx, dst, src.(image.RGBA64Image), bounds, width, height); err != nil {
			return nil, err
		}
	} else if err := scaleCatmullRom(ctx, dst, src.(image.RGBA64Image), bounds, width, height); err != nil {
		return nil, err
	}
	return dst, ctx.Err()
}

// scaleApproxBiLinear 以常量内存执行近似双线性缩放并周期响应Context取消，用于超大尺寸回退
// 入参: ctx 取消上下文, dst 目标图像, src 支持十六位预乘采样的源图像, bounds 源图像边界, width 目标宽度, height 目标高度
// 返回: error 取消错误
func scaleApproxBiLinear(ctx context.Context, dst image.Image, src image.RGBA64Image, bounds image.Rectangle, width, height int) error {
	srcW, srcH := bounds.Dx(), bounds.Dy()
	scaleX := float64(srcW) / float64(width)
	scaleY := float64(srcH) / float64(height)
	maxX, maxY := float64(srcW-1), float64(srcH-1)
	if grayDst, ok := dst.(*image.Gray); ok {
		if graySrc, srcOK := src.(*image.Gray); srcOK {
			for dy := 0; dy < height; dy++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				fy := (float64(dy)+0.5)*scaleY - 0.5
				var y0, y1 int
				var wy float64
				if fy >= maxY {
					y0, y1 = srcH-1, srcH-1
				} else if fy > 0 {
					y0 = int(fy)
					y1 = y0 + 1
					wy = fy - float64(y0)
				}
				invWy := 1 - wy
				row0 := graySrc.Pix[graySrc.PixOffset(bounds.Min.X, bounds.Min.Y+y0):]
				row1 := graySrc.Pix[graySrc.PixOffset(bounds.Min.X, bounds.Min.Y+y1):]
				outRow := grayDst.Pix[dy*grayDst.Stride:]
				for dx := 0; dx < width; dx++ {
					if dx&1023 == 1023 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					fx := (float64(dx)+0.5)*scaleX - 0.5
					var x0, x1 int
					var wx float64
					if fx >= maxX {
						x0, x1 = srcW-1, srcW-1
					} else if fx > 0 {
						x0 = int(fx)
						x1 = x0 + 1
						wx = fx - float64(x0)
					}
					invWx := 1 - wx
					v := float64(row0[x0])*invWx*invWy + float64(row0[x1])*wx*invWy + float64(row1[x0])*invWx*wy + float64(row1[x1])*wx*wy
					outRow[dx] = uint8(v + 0.5)
				}
			}
			return ctx.Err()
		}
	}
	nrgbaDst := dst.(*image.NRGBA)
	for dy := 0; dy < height; dy++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		fy := (float64(dy)+0.5)*scaleY - 0.5
		var y0, y1 int
		var wy float64
		if fy >= maxY {
			y0, y1 = srcH-1, srcH-1
		} else if fy > 0 {
			y0 = int(fy)
			y1 = y0 + 1
			wy = fy - float64(y0)
		}
		sy0, sy1 := bounds.Min.Y+y0, bounds.Min.Y+y1
		invWy := 1 - wy
		outRow := nrgbaDst.Pix[dy*nrgbaDst.Stride:]
		for dx := 0; dx < width; dx++ {
			if dx&1023 == 1023 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			fx := (float64(dx)+0.5)*scaleX - 0.5
			var x0, x1 int
			var wx float64
			if fx >= maxX {
				x0, x1 = srcW-1, srcW-1
			} else if fx > 0 {
				x0 = int(fx)
				x1 = x0 + 1
				wx = fx - float64(x0)
			}
			sx0, sx1 := bounds.Min.X+x0, bounds.Min.X+x1
			invWx := 1 - wx
			w00, w10, w01, w11 := invWx*invWy, wx*invWy, invWx*wy, wx*wy
			c00, c10 := src.RGBA64At(sx0, sy0), src.RGBA64At(sx1, sy0)
			c01, c11 := src.RGBA64At(sx0, sy1), src.RGBA64At(sx1, sy1)
			pr := float64(c00.R)*w00 + float64(c10.R)*w10 + float64(c01.R)*w01 + float64(c11.R)*w11
			pg := float64(c00.G)*w00 + float64(c10.G)*w10 + float64(c01.G)*w01 + float64(c11.G)*w11
			pb := float64(c00.B)*w00 + float64(c10.B)*w10 + float64(c01.B)*w01 + float64(c11.B)*w11
			pa := float64(c00.A)*w00 + float64(c10.A)*w10 + float64(c01.A)*w01 + float64(c11.A)*w11
			r16, g16, b16, a16 := uint16(pr+0.5), uint16(pg+0.5), uint16(pb+0.5), uint16(pa+0.5)
			r16, g16, b16 = min(r16, a16), min(g16, a16), min(b16, a16)
			di := dx * 4
			if a16 == 0xffff {
				outRow[di], outRow[di+1], outRow[di+2], outRow[di+3] = uint8(r16>>8), uint8(g16>>8), uint8(b16>>8), 0xff
			} else if a16 == 0 {
				outRow[di], outRow[di+1], outRow[di+2], outRow[di+3] = 0, 0, 0, 0
			} else {
				a32 := uint32(a16)
				outRow[di] = uint8((uint32(r16) * 0xffff / a32) >> 8)
				outRow[di+1] = uint8((uint32(g16) * 0xffff / a32) >> 8)
				outRow[di+2] = uint8((uint32(b16) * 0xffff / a32) >> 8)
				outRow[di+3] = uint8(a16 >> 8)
			}
		}
	}
	return ctx.Err()
}

// newCatmullRomDistrib 构建一维Catmull-Rom核权重表并响应Context取消
// 入参: ctx 取消上下文, dstSize 目标长度, srcSize 源长度
// 返回: catmullRomDistrib 权重分布, error 取消错误
func newCatmullRomDistrib(ctx context.Context, dstSize, srcSize int) (catmullRomDistrib, error) {
	scale := float64(srcSize) / float64(dstSize)
	halfWidth, argScale := 2.0, 1.0
	if scale > 1 {
		halfWidth *= scale
		argScale = 1 / scale
	}
	spans := make([]catmullRomSpan, dstSize)
	total := 0
	for x := range spans {
		if x&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return catmullRomDistrib{}, err
			}
		}
		center := (float64(x)+0.5)*scale - 0.5
		lo := max(0, int(math.Floor(center-halfWidth)))
		hi := min(srcSize, max(lo, int(math.Ceil(center+halfWidth))))
		spans[x] = catmullRomSpan{start: lo, end: hi, invTotalWeight: center}
		total += hi - lo
	}
	contribs := make([]catmullRomContrib, 0, total)
	for k, span := range spans {
		if k&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return catmullRomDistrib{}, err
			}
		}
		sum := 0.0
		base := len(contribs)
		for coord := span.start; coord < span.end; coord++ {
			if (coord-span.start)&255 == 255 {
				if err := ctx.Err(); err != nil {
					return catmullRomDistrib{}, err
				}
			}
			t := math.Abs((span.invTotalWeight - float64(coord)) * argScale)
			if t >= 2 {
				continue
			}
			var weight float64
			if t < 1 {
				weight = (1.5*t-2.5)*t*t + 1
			} else {
				weight = ((-0.5*t+2.5)*t-4)*t + 2
			}
			if weight == 0 {
				continue
			}
			sum += weight
			contribs = append(contribs, catmullRomContrib{coord: coord, weight: weight})
		}
		inv := 1 / sum
		spans[k] = catmullRomSpan{start: base, end: len(contribs), invTotalWeight: inv, invTotalWeightFFFF: inv / 0xffff}
	}
	return catmullRomDistrib{spans: spans, contribs: contribs}, ctx.Err()
}

// catmullRomUint16 将归一化浮点样本舍入并钳位为十六位无符号分量
// 入参: value 归一化分量值
// 返回: uint16 十六位无符号分量
func catmullRomUint16(value float64) uint16 {
	v := int32(0xffff*value + 0.5)
	if v > 0xffff {
		return 0xffff
	}
	if v > 0 {
		return uint16(v)
	}
	return 0
}

// catmullRomRingSize 计算覆盖垂直滑动窗口最大跨度所需的2的幂行缓冲槽数
// 入参: vert 垂直权重分布
// 返回: int 2的幂环缓冲行数
func catmullRomRingSize(vert *catmullRomDistrib) int {
	maxSpan := 1
	for _, span := range vert.spans {
		if span.end > span.start {
			lo := vert.contribs[span.start].coord
			hi := vert.contribs[span.end-1].coord
			if d := hi - lo + 1; d > maxSpan {
				maxSpan = d
			}
		}
	}
	ring := 1
	for ring < maxSpan {
		ring <<= 1
	}
	return ring
}

// computeCatmullRomHorizRow 按源图像具体类型计算单行水平Catmull-Rom滤波结果，严格保持float64累加顺序
// 入参: ctx 取消上下文, dst 目标滤波行, src 源图像, bounds 源图像边界, sy 源行相对偏移, horiz 水平权重分布, scratch 复用行缓冲
// 返回: error 取消错误
func computeCatmullRomHorizRow(ctx context.Context, dst [][4]float64, src image.RGBA64Image, bounds image.Rectangle, sy int, horiz *catmullRomDistrib, scratch *catmullRomHorizScratch) error {
	y := bounds.Min.Y + sy
	srcW := bounds.Dx()
	spans := horiz.spans
	contribs := horiz.contribs
	switch s := src.(type) {
	case *image.NRGBA:
		if cap(scratch.premul) < srcW*4 {
			scratch.premul = make([]uint16, srcW*4)
		}
		pm := scratch.premul[:srcW*4]
		row := s.Pix[s.PixOffset(bounds.Min.X, y):]
		for sx := 0; sx < srcW; sx++ {
			so := sx * 4
			a := row[so+3]
			if a == 255 {
				pm[so] = uint16(row[so]) * 257
				pm[so+1] = uint16(row[so+1]) * 257
				pm[so+2] = uint16(row[so+2]) * 257
				pm[so+3] = 0xffff
			} else if a == 0 {
				pm[so], pm[so+1], pm[so+2], pm[so+3] = 0, 0, 0, 0
			} else {
				a32 := uint32(a)
				pm[so] = uint16((uint32(row[so]) * 257 * a32) / 255)
				pm[so+1] = uint16((uint32(row[so+1]) * 257 * a32) / 255)
				pm[so+2] = uint16((uint32(row[so+2]) * 257 * a32) / 255)
				pm[so+3] = uint16(a) * 257
			}
		}
		for dx, span := range spans {
			hc := contribs[span.start:span.end]
			var pr, pg, pb, pa float64
			if len(hc) > 512 {
				for i, c := range hc {
					if i&255 == 255 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					off := c.coord * 4
					w := c.weight
					pr += float64(pm[off]) * w
					pg += float64(pm[off+1]) * w
					pb += float64(pm[off+2]) * w
					pa += float64(pm[off+3]) * w
				}
			} else {
				for _, c := range hc {
					off := c.coord * 4
					w := c.weight
					pr += float64(pm[off]) * w
					pg += float64(pm[off+1]) * w
					pb += float64(pm[off+2]) * w
					pa += float64(pm[off+3]) * w
				}
			}
			inv := span.invTotalWeightFFFF
			dst[dx] = [4]float64{pr * inv, pg * inv, pb * inv, pa * inv}
		}
	case *image.RGBA:
		row := s.Pix[s.PixOffset(bounds.Min.X, y):]
		for dx, span := range spans {
			hc := contribs[span.start:span.end]
			var pr, pg, pb, pa float64
			if len(hc) > 512 {
				for i, c := range hc {
					if i&255 == 255 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					off := c.coord * 4
					w := c.weight
					pr += mul257FloatLUT[row[off]] * w
					pg += mul257FloatLUT[row[off+1]] * w
					pb += mul257FloatLUT[row[off+2]] * w
					pa += mul257FloatLUT[row[off+3]] * w
				}
			} else {
				for _, c := range hc {
					off := c.coord * 4
					w := c.weight
					pr += mul257FloatLUT[row[off]] * w
					pg += mul257FloatLUT[row[off+1]] * w
					pb += mul257FloatLUT[row[off+2]] * w
					pa += mul257FloatLUT[row[off+3]] * w
				}
			}
			inv := span.invTotalWeightFFFF
			dst[dx] = [4]float64{pr * inv, pg * inv, pb * inv, pa * inv}
		}
	case *image.Gray:
		row := s.Pix[s.PixOffset(bounds.Min.X, y):]
		for dx, span := range spans {
			hc := contribs[span.start:span.end]
			var pg, pa float64
			if len(hc) > 512 {
				for i, c := range hc {
					if i&255 == 255 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					w := c.weight
					pg += mul257FloatLUT[row[c.coord]] * w
					pa += 65535.0 * w
				}
			} else {
				for _, c := range hc {
					w := c.weight
					pg += mul257FloatLUT[row[c.coord]] * w
					pa += 65535.0 * w
				}
			}
			inv := span.invTotalWeightFFFF
			gv := pg * inv
			dst[dx] = [4]float64{gv, gv, gv, pa * inv}
		}
	case *image.YCbCr:
		if cap(scratch.rgb16) < srcW*3 {
			scratch.rgb16 = make([]uint16, srcW*3)
		}
		rgb := scratch.rgb16[:srcW*3]
		yRow := s.Y[s.YOffset(bounds.Min.X, y):]
		var cRowOff int
		switch s.SubsampleRatio {
		case image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio410:
			cRowOff = (y/2 - s.Rect.Min.Y/2) * s.CStride
		default:
			cRowOff = (y - s.Rect.Min.Y) * s.CStride
		}
		cbRow := s.Cb[cRowOff:]
		crRow := s.Cr[cRowOff:]
		switch s.SubsampleRatio {
		case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
			cMinX := s.Rect.Min.X / 2
			for sx := 0; sx < srcW; sx++ {
				ci := (bounds.Min.X+sx)/2 - cMinX
				yy1 := int32(yRow[sx]) * 0x10101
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
				b := yy1 + 116130*cb1
				if uint32(b)&0xff000000 == 0 {
					b >>= 8
				} else {
					b = ^(b >> 31) & 0xffff
				}
				o := sx * 3
				rgb[o], rgb[o+1], rgb[o+2] = uint16(r), uint16(g), uint16(b)
			}
		case image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio440:
			cOff := bounds.Min.X - s.Rect.Min.X
			for sx := 0; sx < srcW; sx++ {
				yy1 := int32(yRow[sx]) * 0x10101
				cb1 := int32(cbRow[cOff+sx]) - 128
				cr1 := int32(crRow[cOff+sx]) - 128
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
				b := yy1 + 116130*cb1
				if uint32(b)&0xff000000 == 0 {
					b >>= 8
				} else {
					b = ^(b >> 31) & 0xffff
				}
				o := sx * 3
				rgb[o], rgb[o+1], rgb[o+2] = uint16(r), uint16(g), uint16(b)
			}
		case image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410:
			cMinX := s.Rect.Min.X / 4
			for sx := 0; sx < srcW; sx++ {
				ci := (bounds.Min.X+sx)/4 - cMinX
				yy1 := int32(yRow[sx]) * 0x10101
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
				b := yy1 + 116130*cb1
				if uint32(b)&0xff000000 == 0 {
					b >>= 8
				} else {
					b = ^(b >> 31) & 0xffff
				}
				o := sx * 3
				rgb[o], rgb[o+1], rgb[o+2] = uint16(r), uint16(g), uint16(b)
			}
		default:
			for sx := 0; sx < srcW; sx++ {
				ci := s.COffset(bounds.Min.X+sx, y)
				yy1 := int32(yRow[sx]) * 0x10101
				cb1 := int32(s.Cb[ci]) - 128
				cr1 := int32(s.Cr[ci]) - 128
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
				b := yy1 + 116130*cb1
				if uint32(b)&0xff000000 == 0 {
					b >>= 8
				} else {
					b = ^(b >> 31) & 0xffff
				}
				o := sx * 3
				rgb[o], rgb[o+1], rgb[o+2] = uint16(r), uint16(g), uint16(b)
			}
		}
		for dx, span := range spans {
			hc := contribs[span.start:span.end]
			var pr, pg, pb, pa float64
			if len(hc) > 512 {
				for i, c := range hc {
					if i&255 == 255 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					off := c.coord * 3
					w := c.weight
					pr += float64(rgb[off]) * w
					pg += float64(rgb[off+1]) * w
					pb += float64(rgb[off+2]) * w
					pa += 65535.0 * w
				}
			} else {
				for _, c := range hc {
					off := c.coord * 3
					w := c.weight
					pr += float64(rgb[off]) * w
					pg += float64(rgb[off+1]) * w
					pb += float64(rgb[off+2]) * w
					pa += 65535.0 * w
				}
			}
			inv := span.invTotalWeightFFFF
			dst[dx] = [4]float64{pr * inv, pg * inv, pb * inv, pa * inv}
		}
	case *packedRGB8Image:
		row := s.data[(y-bounds.Min.Y)*s.stride:]
		for dx, span := range spans {
			hc := contribs[span.start:span.end]
			var pr, pg, pb, pa float64
			if len(hc) > 512 {
				for i, c := range hc {
					if i&255 == 255 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					off := c.coord * 3
					w := c.weight
					pr += mul257FloatLUT[row[off]] * w
					pg += mul257FloatLUT[row[off+1]] * w
					pb += mul257FloatLUT[row[off+2]] * w
					pa += 65535.0 * w
				}
			} else {
				for _, c := range hc {
					off := c.coord * 3
					w := c.weight
					pr += mul257FloatLUT[row[off]] * w
					pg += mul257FloatLUT[row[off+1]] * w
					pb += mul257FloatLUT[row[off+2]] * w
					pa += 65535.0 * w
				}
			}
			inv := span.invTotalWeightFFFF
			dst[dx] = [4]float64{pr * inv, pg * inv, pb * inv, pa * inv}
		}
	case *deviceSampleImage:
		if s.canWriteRowRGBA8() {
			if cap(scratch.row8) < srcW*4 {
				scratch.row8 = make([]byte, srcW*4)
			}
			row := scratch.row8[:srcW*4]
			okRow, err := s.writeRowRGBA8(ctx, row, y, false)
			if err != nil {
				return err
			}
			if okRow {
				if cap(scratch.premul) < srcW*4 {
					scratch.premul = make([]uint16, srcW*4)
				}
				pm := scratch.premul[:srcW*4]
				for sx := 0; sx < srcW; sx++ {
					so := sx * 4
					a := row[so+3]
					if a == 255 {
						pm[so] = uint16(row[so]) * 257
						pm[so+1] = uint16(row[so+1]) * 257
						pm[so+2] = uint16(row[so+2]) * 257
						pm[so+3] = 0xffff
					} else if a == 0 {
						pm[so], pm[so+1], pm[so+2], pm[so+3] = 0, 0, 0, 0
					} else {
						a32 := uint32(a)
						pm[so] = uint16((uint32(row[so]) * 257 * a32) / 255)
						pm[so+1] = uint16((uint32(row[so+1]) * 257 * a32) / 255)
						pm[so+2] = uint16((uint32(row[so+2]) * 257 * a32) / 255)
						pm[so+3] = uint16(a) * 257
					}
				}
				for dx, span := range spans {
					hc := contribs[span.start:span.end]
					var pr, pg, pb, pa float64
					for i, c := range hc {
						if len(hc) > 512 && i&255 == 255 {
							if err := ctx.Err(); err != nil {
								return err
							}
						}
						off := c.coord * 4
						w := c.weight
						pr += float64(pm[off]) * w
						pg += float64(pm[off+1]) * w
						pb += float64(pm[off+2]) * w
						pa += float64(pm[off+3]) * w
					}
					inv := span.invTotalWeightFFFF
					dst[dx] = [4]float64{pr * inv, pg * inv, pb * inv, pa * inv}
				}
				return nil
			}
		}
		if cap(scratch.rgba64) < srcW {
			scratch.rgba64 = make([]color.RGBA64, srcW)
		}
		line := scratch.rgba64[:srcW]
		for sx := 0; sx < srcW; sx++ {
			if sx&255 == 255 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			line[sx] = s.RGBA64At(bounds.Min.X+sx, y)
		}
		for dx, span := range spans {
			var pr, pg, pb, pa float64
			for _, c := range contribs[span.start:span.end] {
				pu := line[c.coord]
				w := c.weight
				pr += float64(pu.R) * w
				pg += float64(pu.G) * w
				pb += float64(pu.B) * w
				pa += float64(pu.A) * w
			}
			inv := span.invTotalWeightFFFF
			dst[dx] = [4]float64{pr * inv, pg * inv, pb * inv, pa * inv}
		}
	case *jbig2.Image:
		if cap(scratch.gray) < srcW {
			scratch.gray = make([]byte, srcW)
		}
		gr := scratch.gray[:srcW]
		rowBits := s.RowBytes(y)
		if len(rowBits) == 0 {
			clear(gr)
		} else if bounds.Min.X == 0 {
			fullBytes := srcW >> 3
			for bi := 0; bi < fullBytes; bi++ {
				b := rowBits[bi]
				o := bi << 3
				gr[o] = ((b >> 7) & 1) - 1
				gr[o+1] = ((b >> 6) & 1) - 1
				gr[o+2] = ((b >> 5) & 1) - 1
				gr[o+3] = ((b >> 4) & 1) - 1
				gr[o+4] = ((b >> 3) & 1) - 1
				gr[o+5] = ((b >> 2) & 1) - 1
				gr[o+6] = ((b >> 1) & 1) - 1
				gr[o+7] = (b & 1) - 1
			}
			for sx := fullBytes << 3; sx < srcW; sx++ {
				gr[sx] = ((rowBits[sx>>3] >> uint(7-(sx&7))) & 1) - 1
			}
		} else {
			for sx := 0; sx < srcW; sx++ {
				x := bounds.Min.X + sx
				gr[sx] = ((rowBits[x>>3] >> uint(7-(x&7))) & 1) - 1
			}
		}
		for dx, span := range spans {
			hc := contribs[span.start:span.end]
			var pg, pa float64
			if len(hc) > 512 {
				for i, c := range hc {
					if i&255 == 255 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					w := c.weight
					if gr[c.coord] != 0 {
						pg += 65535.0 * w
					}
					pa += 65535.0 * w
				}
			} else {
				for _, c := range hc {
					w := c.weight
					if gr[c.coord] != 0 {
						pg += 65535.0 * w
					}
					pa += 65535.0 * w
				}
			}
			inv := span.invTotalWeightFFFF
			gv := pg * inv
			dst[dx] = [4]float64{gv, gv, gv, pa * inv}
		}
	default:
		if len(contribs) <= srcW {
			for dx, span := range spans {
				var pr, pg, pb, pa float64
				for i, c := range contribs[span.start:span.end] {
					if i&255 == 255 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					pu := src.RGBA64At(bounds.Min.X+c.coord, y)
					w := c.weight
					pr += float64(pu.R) * w
					pg += float64(pu.G) * w
					pb += float64(pu.B) * w
					pa += float64(pu.A) * w
				}
				inv := span.invTotalWeightFFFF
				dst[dx] = [4]float64{pr * inv, pg * inv, pb * inv, pa * inv}
			}
			return nil
		}
		if cap(scratch.rgba64) < srcW {
			scratch.rgba64 = make([]color.RGBA64, srcW)
		}
		line := scratch.rgba64[:srcW]
		for sx := 0; sx < srcW; sx++ {
			if sx&255 == 255 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			line[sx] = src.RGBA64At(bounds.Min.X+sx, y)
		}
		for dx, span := range spans {
			var pr, pg, pb, pa float64
			for _, c := range contribs[span.start:span.end] {
				pu := line[c.coord]
				w := c.weight
				pr += float64(pu.R) * w
				pg += float64(pu.G) * w
				pb += float64(pu.B) * w
				pa += float64(pu.A) * w
			}
			inv := span.invTotalWeightFFFF
			dst[dx] = [4]float64{pr * inv, pg * inv, pb * inv, pa * inv}
		}
	}
	return nil
}

// scaleCatmullRom 执行滑动窗口行环缓冲与按条带全核并行的Catmull-Rom缩放，保持严格相同float64累加顺序
// 入参: ctx 取消上下文, dst 目标图像, src 支持十六位预乘采样的源图像, bounds 源图像边界, width 目标宽度, height 目标高度
// 返回: error 取消错误
func scaleCatmullRom(ctx context.Context, dst image.Image, src image.RGBA64Image, bounds image.Rectangle, width, height int) error {
	srcH := bounds.Dy()
	horiz, err := newCatmullRomDistrib(ctx, width, bounds.Dx())
	if err != nil {
		return err
	}
	vert, err := newCatmullRomDistrib(ctx, height, srcH)
	if err != nil {
		return err
	}
	ringRows := catmullRomRingSize(&vert)
	ringMask := ringRows - 1
	workers := innerWorkersFromContext(ctx)
	if workers <= 0 {
		workers = optimizeWorkers(0)
	}
	if height < workers*2 || width*height < 32768 {
		workers = 1
	}
	if workers > 1 {
		perWorker := int64(ringRows) * int64(width) * 32
		if _, ok := dst.(*image.Gray); ok {
			perWorker = int64(ringRows) * int64(width) * 8
		}
		if perWorker > 0 && int64(workers)*perWorker > optimizationBufferLimit {
			workers = max(1, int(optimizationBufferLimit/perWorker))
		}
	}
	var canceled atomic.Bool
	runStripe := func(yStart, yEnd int) {
		if grayDst, ok := dst.(*image.Gray); ok {
			if graySrc, srcOK := src.(*image.Gray); srcOK {
				ring := make([]float64, ringRows*width)
				computedEnd := -1
				for dy := yStart; dy < yEnd; dy++ {
					if canceled.Load() || ctx.Err() != nil {
						canceled.Store(true)
						return
					}
					span := vert.spans[dy]
					contribs := vert.contribs[span.start:span.end]
					if len(contribs) > 0 {
						minSY := contribs[0].coord
						maxSY := contribs[len(contribs)-1].coord
						startSY := minSY
						if computedEnd > startSY {
							startSY = computedEnd
						}
						for sy := startSY; sy <= maxSY; sy++ {
							if err := ctx.Err(); err != nil {
								canceled.Store(true)
								return
							}
							srcRow := graySrc.Pix[graySrc.PixOffset(bounds.Min.X, bounds.Min.Y+sy):]
							dstRow := ring[(sy&ringMask)*width:]
							for dx, hSpan := range horiz.spans {
								hc := horiz.contribs[hSpan.start:hSpan.end]
								var sum float64
								if len(hc) > 512 {
									for i, c := range hc {
										if i&255 == 255 && ctx.Err() != nil {
											canceled.Store(true)
											return
										}
										sum += mul257FloatLUT[srcRow[c.coord]] * c.weight
									}
								} else {
									for _, c := range hc {
										sum += mul257FloatLUT[srcRow[c.coord]] * c.weight
									}
								}
								dstRow[dx] = sum * hSpan.invTotalWeightFFFF
							}
						}
						if maxSY+1 > computedEnd {
							computedEnd = maxSY + 1
						}
					}
					outRow := grayDst.Pix[dy*grayDst.Stride:]
					if len(contribs) > 512 {
						for dx := 0; dx < width; dx++ {
							var sum float64
							for i, c := range contribs {
								if i&255 == 255 && ctx.Err() != nil {
									canceled.Store(true)
									return
								}
								sum += ring[(c.coord&ringMask)*width+dx] * c.weight
							}
							outRow[dx] = uint8(catmullRomUint16(sum*span.invTotalWeight) >> 8)
						}
					} else {
						for dx := 0; dx < width; dx++ {
							var sum float64
							for _, c := range contribs {
								sum += ring[(c.coord&ringMask)*width+dx] * c.weight
							}
							outRow[dx] = uint8(catmullRomUint16(sum*span.invTotalWeight) >> 8)
						}
					}
				}
				return
			}
		}
		nrgbaDst := dst.(*image.NRGBA)
		ring := make([][4]float64, ringRows*width)
		var scratch catmullRomHorizScratch
		computedEnd := -1
		for dy := yStart; dy < yEnd; dy++ {
			if canceled.Load() || ctx.Err() != nil {
				canceled.Store(true)
				return
			}
			span := vert.spans[dy]
			contribs := vert.contribs[span.start:span.end]
			if len(contribs) > 0 {
				minSY := contribs[0].coord
				maxSY := contribs[len(contribs)-1].coord
				startSY := minSY
				if computedEnd > startSY {
					startSY = computedEnd
				}
				for sy := startSY; sy <= maxSY; sy++ {
					if err := ctx.Err(); err != nil {
						canceled.Store(true)
						return
					}
					rowBase := (sy & ringMask) * width
					if err := computeCatmullRomHorizRow(ctx, ring[rowBase:rowBase+width], src, bounds, sy, &horiz, &scratch); err != nil {
						canceled.Store(true)
						return
					}
				}
				if maxSY+1 > computedEnd {
					computedEnd = maxSY + 1
				}
			}
			outRow := nrgbaDst.Pix[dy*nrgbaDst.Stride:]
			invV := span.invTotalWeight
			longVert := len(contribs) > 512
			for dx := 0; dx < width; dx++ {
				var pr, pg, pb, pa float64
				if longVert {
					for i, c := range contribs {
						if i&255 == 255 && ctx.Err() != nil {
							canceled.Store(true)
							return
						}
						p := &ring[(c.coord&ringMask)*width+dx]
						w := c.weight
						pr += p[0] * w
						pg += p[1] * w
						pb += p[2] * w
						pa += p[3] * w
					}
				} else {
					for _, c := range contribs {
						p := &ring[(c.coord&ringMask)*width+dx]
						w := c.weight
						pr += p[0] * w
						pg += p[1] * w
						pb += p[2] * w
						pa += p[3] * w
					}
				}
				if pr > pa {
					pr = pa
				}
				if pg > pa {
					pg = pa
				}
				if pb > pa {
					pb = pa
				}
				r16 := catmullRomUint16(pr * invV)
				g16 := catmullRomUint16(pg * invV)
				b16 := catmullRomUint16(pb * invV)
				a16 := catmullRomUint16(pa * invV)
				di := dx * 4
				if a16 == 0xffff {
					outRow[di] = uint8(r16 >> 8)
					outRow[di+1] = uint8(g16 >> 8)
					outRow[di+2] = uint8(b16 >> 8)
					outRow[di+3] = 0xff
				} else if a16 == 0 {
					outRow[di], outRow[di+1], outRow[di+2], outRow[di+3] = 0, 0, 0, 0
				} else {
					a32 := uint32(a16)
					outRow[di] = uint8((uint32(r16) * 0xffff / a32) >> 8)
					outRow[di+1] = uint8((uint32(g16) * 0xffff / a32) >> 8)
					outRow[di+2] = uint8((uint32(b16) * 0xffff / a32) >> 8)
					outRow[di+3] = uint8(a16 >> 8)
				}
			}
		}
	}
	if workers <= 1 {
		runStripe(0, height)
		return ctx.Err()
	}
	var wg sync.WaitGroup
	for w := 0; w < workers-1; w++ {
		y0 := w * height / workers
		y1 := (w + 1) * height / workers
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			runStripe(start, end)
		}(y0, y1)
	}
	runStripe((workers-1)*height/workers, height)
	wg.Wait()
	return ctx.Err()
}

// newJPXRowReader 按分量宽度估算条带高度，保留原始网格与采样邻域
// 入参: decoder 区域解码器
// 返回: *jpxRowReader 行读取器
func newJPXRowReader(decoder *j2kgo.Decoder) *jpxRowReader {
	s := &jpxRowReader{decoder: decoder, info: decoder.Info()}
	s.planes = make([]image.Rectangle, len(s.info.Components))
	bounds := s.info.Bounds
	var memory uint64
	for n, component := range s.info.Components {
		s.margin = max(s.margin, int(component.YStep))
		x, y := int64(component.XStep), int64(component.YStep)
		s.planes[n] = image.Rect(int((int64(bounds.Min.X)+x-1)/x), int((int64(bounds.Min.Y)+y-1)/y), int((int64(bounds.Max.X)+x-1)/x), int((int64(bounds.Max.Y)+y-1)/y))
		memory += uint64(s.planes[n].Dx()) * (8 + uint64((component.Precision+7)/8))
	}
	s.height = max(1, int(min(256, jpxRowMemoryLimit/max(memory, 1)))-2*s.margin)
	return s
}

// prepareImageRows 在颜色取样前加载原始行及重采样邻域
// 入参: ctx 取消上下文, source 图像, first 起始行, last 结束行，不包含该行
// 返回: error 解码或取消错误
func prepareImageRows(ctx context.Context, source image.Image, first, last int) error {
	switch s := source.(type) {
	case *jpxSampleImage:
		return s.prepareRows(ctx, first, last)
	case *rowGrayImage:
		return prepareImageRows(ctx, s.source, first, last)
	case *deviceSampleImage:
		if err := prepareImageRows(ctx, s.source, first, last); err != nil {
			return err
		}
		if s.mask != nil {
			return prepareImageRows(ctx, s.mask, first, last)
		}
	case *imageResample:
		b := s.source.Bounds()
		if b == s.bounds {
			return prepareImageRows(ctx, s.source, first, last)
		}
		low := (float64(first-s.bounds.Min.Y)+.5)*float64(b.Dy())/float64(s.bounds.Dy()) - .5
		high := (float64(last-1-s.bounds.Min.Y)+.5)*float64(b.Dy())/float64(s.bounds.Dy()) - .5
		var start, end int
		if s.interpolate {
			start, end = int(math.Floor(low)), int(math.Floor(high))+1
		} else {
			start, end = int(math.Floor(low+.5)), int(math.Floor(high+.5))
		}
		start, end = max(0, min(b.Dy()-1, start)), max(0, min(b.Dy()-1, end))
		return prepareImageRows(ctx, s.source, b.Min.Y+start, b.Min.Y+end+1)
	}
	return ctx.Err()
}

// unwrapImage 解包包装图像直至得到最内层有效图像
// 入参: source 源图像
// 返回: image.Image 解包后的图像
func unwrapImage(source image.Image) image.Image {
	for range 16 {
		wrapper, ok := source.(imageUnwrapper)
		if !ok {
			return source
		}
		inner := wrapper.Unwrap()
		if inner == nil {
			return source
		}
		source = inner
	}
	return source
}

// imageNRGBAAt 直接读取八位非预乘颜色，保留全透明像素的隐藏颜色
// 入参: source 图像, x 横向坐标, y 纵向坐标
// 返回: color.NRGBA 非预乘颜色
func imageNRGBAAt(source image.Image, x, y int) color.NRGBA {
	if s, ok := source.(interface{ NRGBAAt(int, int) color.NRGBA }); ok {
		return s.NRGBAAt(x, y)
	}
	c := imageNRGBA64At(source, x, y)
	return color.NRGBA{R: uint8(c.R >> 8), G: uint8(c.G >> 8), B: uint8(c.B >> 8), A: uint8(c.A >> 8)}
}

// imageNativeAlpha 按行扫描原生透明度或调色板索引，保留十六位透明度精度
// 入参: ctx 取消上下文, source 图像
// 返回: bool 是否完全不透明, bool 是否支持原生扫描, error 取消或调色板错误
func imageNativeAlpha(ctx context.Context, source image.Image) (bool, bool, error) {
	var pixels []byte
	var stride, step int
	wide := false
	switch s := source.(type) {
	case *pngGrayAlphaImage:
		return imageNativeAlpha(ctx, s.Image)
	case *image.Paletted:
		result, err := imagePalettedAlpha(ctx, s)
		return result, true, err
	case *image.NRGBA:
		pixels, stride, step = s.Pix, s.Stride, 4
	case *image.RGBA:
		pixels, stride, step = s.Pix, s.Stride, 4
	case *image.Alpha:
		pixels, stride, step = s.Pix, s.Stride, 1
	case *image.NRGBA64:
		pixels, stride, step, wide = s.Pix, s.Stride, 8, true
	case *image.RGBA64:
		pixels, stride, step, wide = s.Pix, s.Stride, 8, true
	case *image.Alpha16:
		pixels, stride, step, wide = s.Pix, s.Stride, 2, true
	case *image.NYCbCrA:
		pixels, stride, step = s.A, s.AStride, 1
	default:
		return false, false, nil
	}
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if bounds.Empty() || width <= 0 || height <= 0 {
		return true, true, ctx.Err()
	}
	if err := validateNativePixelBuffer(pixels, stride, width, height, step); err != nil {
		return false, true, err
	}
	if step == 4 && !wide {
		rowBytes := width * 4
		for y := 0; y < height; y++ {
			if y&15 == 0 {
				if err := ctx.Err(); err != nil {
					return false, true, err
				}
			}
			if !rgbaRowAllOpaque(pixels[y*stride : y*stride+rowBytes]) {
				return false, true, ctx.Err()
			}
		}
		return true, true, ctx.Err()
	}
	for y := 0; y < height; y++ {
		row := pixels[y*stride:][:width*step]
		for x := 0; x < width; x++ {
			if x&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return false, true, err
				}
			}
			i := x*step + step - 1
			if row[i] != 255 || (wide && row[i-1] != 255) {
				return false, true, ctx.Err()
			}
		}
	}
	return true, true, ctx.Err()
}

// validateSourceImage 沿解包链逐层校验源图像边界、原生像素缓冲及调色板，拒绝空图或越界缓冲
// 入参: ctx 取消上下文, source 待校验源图像
// 返回: error 图像非法、缓冲越界、调色板非法或取消错误
func validateSourceImage(ctx context.Context, source image.Image) error {
	return validateImageChain(ctx, source, false)
}

// validateImageChain 沿解包链最多16层校验边界、原生像素缓冲和调色板
// 入参: ctx 取消上下文, source 待校验图像, allowEmpty 是否允许合法空矩形
// 返回: error 参数非法、越界或取消错误
func validateImageChain(ctx context.Context, source image.Image, allowEmpty bool) error {
	img := source
	for step := 0; ; step++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := validateSourceLayer(ctx, img, allowEmpty); err != nil {
			return err
		}
		if step >= 16 {
			break
		}
		wrapper, ok := img.(imageUnwrapper)
		if !ok {
			break
		}
		inner := wrapper.Unwrap()
		if inner == nil {
			break
		}
		img = inner
	}
	return ctx.Err()
}

// validateNativePixelBuffer 校验原生像素图像的行跨度与缓冲长度，杜绝切片越界与整数溢出
// 入参: pix 像素切片, stride 行字节跨度, width 图像宽度, height 图像高度, pixelBytes 单像素字节数
// 返回: error 像素缓冲不合法错误
func validateNativePixelBuffer(pix []byte, stride, width, height, pixelBytes int) error {
	rowBytes, _, err := imageBufferSize(width, 1, pixelBytes)
	if err != nil || stride < rowBytes || len(pix) < rowBytes {
		return fmt.Errorf("invalid image pixel buffer")
	}
	if height > 1 && height-1 > (len(pix)-rowBytes)/stride {
		return fmt.Errorf("invalid image pixel buffer")
	}
	return nil
}

// validateYCbCrBuffer 校验YCbCr图像亮度与色度平面的行跨度和缓冲长度
// 入参: img 待校验YCbCr图像
// 返回: error 像素缓冲不合法错误
func validateYCbCrBuffer(img *image.YCbCr) error {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if err := validateNativePixelBuffer(img.Y, img.YStride, w, h, 1); err != nil {
		return err
	}
	cw, ch := w, h
	switch img.SubsampleRatio {
	case image.YCbCrSubsampleRatio422:
		cw = (b.Max.X-1)/2 - b.Min.X/2 + 1
	case image.YCbCrSubsampleRatio420:
		cw = (b.Max.X-1)/2 - b.Min.X/2 + 1
		ch = (b.Max.Y-1)/2 - b.Min.Y/2 + 1
	case image.YCbCrSubsampleRatio440:
		ch = (b.Max.Y-1)/2 - b.Min.Y/2 + 1
	case image.YCbCrSubsampleRatio411:
		cw = (b.Max.X-1)/4 - b.Min.X/4 + 1
	case image.YCbCrSubsampleRatio410:
		cw = (b.Max.X-1)/4 - b.Min.X/4 + 1
		ch = (b.Max.Y-1)/2 - b.Min.Y/2 + 1
	}
	if err := validateNativePixelBuffer(img.Cb, img.CStride, cw, ch, 1); err != nil {
		return err
	}
	return validateNativePixelBuffer(img.Cr, img.CStride, cw, ch, 1)
}

// validateSourceLayer 校验单层图像的边界、色板条目及标准库原生像素缓冲
// 入参: ctx 取消上下文, img 单层图像, allowEmpty 是否允许空矩形
// 返回: error 图像非法、越界或取消错误
func validateSourceLayer(ctx context.Context, img image.Image, allowEmpty bool) error {
	p, isPaletted := img.(*image.Paletted)
	var palette color.Palette
	hasPalette := isPaletted
	if isPaletted {
		palette = p.Palette
	} else {
		palette, hasPalette = img.ColorModel().(color.Palette)
	}
	if hasPalette {
		if len(palette) == 0 {
			return fmt.Errorf("empty palette")
		}
		for _, entry := range palette {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry == nil {
				return fmt.Errorf("invalid palette color")
			}
		}
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		if allowEmpty {
			return ctx.Err()
		}
		return fmt.Errorf("invalid image dimensions")
	}
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 {
		return fmt.Errorf("invalid image dimensions")
	}
	switch s := img.(type) {
	case *image.Paletted:
		if err := validateNativePixelBuffer(s.Pix, s.Stride, width, height, 1); err != nil {
			return fmt.Errorf("invalid palette pixel buffer")
		}
		if len(s.Palette) >= 256 {
			return ctx.Err()
		}
		for dy := 0; dy < height; dy++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			offset := dy * s.Stride
			row := s.Pix[offset : offset+width]
			for x, index := range row {
				if x&4095 == 4095 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				if int(index) >= len(s.Palette) {
					return fmt.Errorf("palette index out of range")
				}
			}
		}
	case *image.NRGBA:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 4)
	case *image.RGBA:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 4)
	case *image.NRGBA64:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 8)
	case *image.RGBA64:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 8)
	case *image.Gray:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 1)
	case *image.Gray16:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 2)
	case *image.Alpha:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 1)
	case *image.Alpha16:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 2)
	case *image.CMYK:
		return validateNativePixelBuffer(s.Pix, s.Stride, width, height, 4)
	case *image.YCbCr:
		return validateYCbCrBuffer(s)
	case *image.NYCbCrA:
		if err := validateYCbCrBuffer(&s.YCbCr); err != nil {
			return err
		}
		return validateNativePixelBuffer(s.A, s.AStride, width, height, 1)
	}
	return ctx.Err()
}

// imagePalettedAlpha 扫描实际使用的调色板索引，单次调用复用各索引的不透明判定
// 入参: ctx 取消上下文, source 索引图像
// 返回: bool 是否完全不透明, error 取消或调色板错误
func imagePalettedAlpha(ctx context.Context, source *image.Paletted) (bool, error) {
	var opaque [256]bool
	width, height := source.Rect.Dx(), source.Rect.Dy()
	if source.Rect.Empty() || width <= 0 || height <= 0 {
		return true, ctx.Err()
	}
	if err := validateNativePixelBuffer(source.Pix, source.Stride, width, height, 1); err != nil {
		return false, fmt.Errorf("invalid palette pixel buffer")
	}
	for y := 0; y < height; y++ {
		offset := y * source.Stride
		row := source.Pix[offset : offset+width]
		for x, index := range row {
			if x&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			if opaque[index] {
				continue
			}
			if int(index) >= len(source.Palette) {
				return false, fmt.Errorf("palette index out of range")
			}
			entry := source.Palette[index]
			if entry == nil {
				return false, fmt.Errorf("invalid palette color")
			}
			_, _, _, alpha := entry.RGBA()
			if alpha != 65535 {
				return false, ctx.Err()
			}
			opaque[index] = true
		}
	}
	return true, ctx.Err()
}

// imageOpaqueContext 分段检查透明度，已知无透明通道时不扫描颜色
// 入参: ctx 取消上下文, source 图像
// 返回: bool 是否完全不透明, error 取消或调色板错误
func imageOpaqueContext(ctx context.Context, source image.Image) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	source = unwrapImage(source)
	if result, native, err := imageNativeAlpha(ctx, source); native {
		return result, err
	}
	switch s := source.(type) {
	case *image.Gray, *image.Gray16, *image.CMYK, *image.YCbCr, *jbig2.Image, *packedGrayImage, *mappedGrayImage, *packedCMYKImage:
		return true, nil
	case *jpxSampleImage:
		return s.opaqueContext(ctx)
	case *deviceSampleImage:
		if s.mask == nil && !s.embedded && s.palette == nil {
			return true, nil
		}
	}
	bounds := source.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if (x-bounds.Min.X)&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			var alpha uint16
			switch s := source.(type) {
			case image.RGBA64Image:
				alpha = s.RGBA64At(x, y).A
			default:
				alpha = imageNRGBA64At(source, x, y).A
			}
			if alpha != 65535 {
				return false, ctx.Err()
			}
		}
	}
	return true, ctx.Err()
}

// imageNRGBA64At 优先使用直接采样接口，保留透明像素的隐藏颜色
// 入参: source 图像, x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 非预乘颜色
func imageNRGBA64At(source image.Image, x, y int) color.NRGBA64 {
	switch s := source.(type) {
	case interface{ NRGBA64At(int, int) color.NRGBA64 }:
		return s.NRGBA64At(x, y)
	case *image.NRGBA:
		c := s.NRGBAAt(x, y)
		return color.NRGBA64{R: uint16(c.R) * 257, G: uint16(c.G) * 257, B: uint16(c.B) * 257, A: uint16(c.A) * 257}
	case *image.CMYK:
		if !image.Pt(x, y).In(s.Bounds()) {
			return color.NRGBA64{}
		}
		return imageNRGBASample(s.CMYKAt(x, y))
	case *image.Paletted:
		if len(s.Palette) == 0 {
			return color.NRGBA64{}
		}
		if !image.Pt(x, y).In(s.Rect) {
			return imageNRGBASample(s.Palette[0])
		}
		offset := s.PixOffset(x, y)
		if offset < 0 || offset >= len(s.Pix) {
			return color.NRGBA64{}
		}
		idx := int(s.Pix[offset])
		if idx >= len(s.Palette) {
			return color.NRGBA64{}
		}
		return imageNRGBASample(s.Palette[idx])
	case *packedRGB8Image:
		if x < s.rect.Min.X || x >= s.rect.Max.X || y < s.rect.Min.Y || y >= s.rect.Max.Y {
			return color.NRGBA64{}
		}
		off := (y-s.rect.Min.Y)*s.stride + (x-s.rect.Min.X)*3
		return color.NRGBA64{
			R: uint16(s.data[off]) * 257,
			G: uint16(s.data[off+1]) * 257,
			B: uint16(s.data[off+2]) * 257,
			A: 65535,
		}
	case *packedGrayImage:
		if !image.Pt(x, y).In(s.rect) {
			return color.NRGBA64{}
		}
		value := uint32(packedSample(s.data[(y-s.rect.Min.Y)*s.stride:], int64(x-s.rect.Min.X), s.depth))
		v := uint16(value * 65535 / ((uint32(1) << s.depth) - 1))
		return color.NRGBA64{R: v, G: v, B: v, A: 65535}
	case image.RGBA64Image:
		c := s.RGBA64At(x, y)
		return imageUnpremultiply(c)
	default:
		return imageNRGBASample(source.At(x, y))
	}
}

// imageRGBA64At 直接取得预乘颜色，避免颜色模型转换分配
// 入参: source 图像, x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 预乘颜色
func imageRGBA64At(source image.Image, x, y int) color.RGBA64 {
	if s, ok := source.(*image.CMYK); ok {
		pixel := imageNRGBA64At(s, x, y)
		return color.RGBA64{R: pixel.R, G: pixel.G, B: pixel.B, A: pixel.A}
	}
	if s, ok := source.(*image.Paletted); ok {
		if len(s.Palette) == 0 || !image.Pt(x, y).In(s.Rect) {
			return color.RGBA64{}
		}
		offset := s.PixOffset(x, y)
		if offset < 0 || offset >= len(s.Pix) {
			return color.RGBA64{}
		}
		idx := int(s.Pix[offset])
		if idx >= len(s.Palette) || s.Palette[idx] == nil {
			return color.RGBA64{}
		}
		entry := s.Palette[idx]
		if _, ok := entry.(color.CMYK); ok {
			pixel := imageNRGBASample(entry)
			return color.RGBA64{R: pixel.R, G: pixel.G, B: pixel.B, A: pixel.A}
		}
		r, g, b, a := entry.RGBA()
		return color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
	}
	if s, ok := source.(image.RGBA64Image); ok {
		return s.RGBA64At(x, y)
	}
	c := imageNRGBA64At(source, x, y)
	r, g, b, a := c.RGBA()
	return color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
}

// imageUnpremultiply 恢复十六位非预乘颜色，与标准颜色模型的整数舍入一致
// 入参: c 预乘颜色
// 返回: color.NRGBA64 非预乘颜色
func imageUnpremultiply(c color.RGBA64) color.NRGBA64 {
	if c.A == 0 {
		return color.NRGBA64{}
	}
	if c.A == 65535 {
		return color.NRGBA64{R: c.R, G: c.G, B: c.B, A: c.A}
	}
	a := uint32(c.A)
	return color.NRGBA64{
		R: uint16(min(uint32(c.R)*65535/a, 65535)),
		G: uint16(min(uint32(c.G)*65535/a, 65535)),
		B: uint16(min(uint32(c.B)*65535/a, 65535)),
		A: c.A,
	}
}

// unwrapOpaqueResampleSource 解包外层无遮罩无调色板非透明deviceSampleImage以暴露底层原生像素切片
// 入参: src 原始图像
// 返回: image.Image 底层原生图像
func unwrapOpaqueResampleSource(src image.Image) image.Image {
	if ds, ok := src.(*deviceSampleImage); ok && ds.mask == nil && ds.palette == nil && !ds.embedded && ds.source != nil {
		return ds.source
	}
	return src
}

// canReadPackedSourceRow8 判断底层图像是否支持按1/3/4通道8位紧凑字节整行直读
// 入参: src 底层源图像, channels 通道数(1/3/4), allowNRGBA 是否允许将NRGBA视作不透明3通道
// 返回: bool 是否支持整行直读
func canReadPackedSourceRow8(src image.Image, channels int, allowNRGBA bool) bool {
	switch channels {
	case 1:
		switch s := src.(type) {
		case *image.Gray, *packedGrayImage, *mappedGrayImage:
			return true
		case *jpxSampleImage:
			return !s.ycc && !s.cmyk && len(s.channels) == 1 && s.channelsMax8(false)
		}
	case 3:
		switch s := src.(type) {
		case *packedRGB8Image, *image.YCbCr:
			return true
		case *image.NRGBA:
			return allowNRGBA
		case *jpxSampleImage:
			return !s.cmyk && len(s.channels) == 3 && s.channelsMax8(false)
		}
	case 4:
		switch s := src.(type) {
		case *image.CMYK:
			return true
		case *packedCMYKImage:
			return s.depth == 8
		case *jpxSampleImage:
			return !s.ycc && len(s.channels) == 4 && s.channelsMax8(false)
		}
	}
	return false
}

// newImageResampleRowReader 为8位1/3/4通道重采样图像构造行级读取器，不满足条件时返回nil
// 入参: r 重采样图像, channels 通道数(1/3/4), allowNRGBA 是否允许将NRGBA视作不透明3通道
// 返回: *imageResampleRowReader 行级重采样读取器
func newImageResampleRowReader(r *imageResample, channels int, allowNRGBA bool) *imageResampleRowReader {
	if r == nil || r.source == nil || (channels != 1 && channels != 3 && channels != 4) {
		return nil
	}
	raw := unwrapOpaqueResampleSource(r.source)
	if !canReadPackedSourceRow8(raw, channels, allowNRGBA) {
		return nil
	}
	sb := raw.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	dstW, dstH := r.bounds.Dx(), r.bounds.Dy()
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return nil
	}
	rr := &imageResampleRowReader{
		resample:  r,
		rawSource: raw,
		srcBounds: sb,
		channels:  channels,
		srcW:      srcW,
		srcH:      srcH,
		dstW:      dstW,
		dstH:      dstH,
	}
	if sb == r.bounds {
		return rr
	}
	switch s := raw.(type) {
	case *image.Gray:
		if channels == 1 {
			rr.directPix = s.Pix
			rr.directStep = s.Stride
			rr.directBase = s.PixOffset(sb.Min.X, sb.Min.Y)
		}
	case *packedRGB8Image:
		if channels == 3 {
			rr.directPix = s.data
			rr.directStep = s.stride
			rr.directBase = 0
		}
	case *image.CMYK:
		if channels == 4 {
			rr.directPix = s.Pix
			rr.directStep = s.Stride
			rr.directBase = s.PixOffset(sb.Min.X, sb.Min.Y)
		}
	case *packedCMYKImage:
		if channels == 4 && !s.inverted {
			rr.directPix = s.data
			rr.directStep = s.stride
			rr.directBase = 0
		}
	}
	scaleX := float64(srcW) / float64(dstW)
	if !r.interpolate {
		if rr.directPix == nil {
			rr.rows[0] = make([]byte, srcW*channels)
		}
		rr.xNear = make([]int32, dstW)
		for x := range dstW {
			sxF := (float64(x)+.5)*scaleX - .5
			sx := min(srcW-1, max(0, int(math.Floor(sxF+.5))))
			rr.xNear[x] = int32(sx * channels)
		}
		return rr
	}
	if rr.directPix == nil {
		buf := make([]byte, srcW*channels*2)
		rr.rows[0] = buf[:srcW*channels]
		rr.rows[1] = buf[srcW*channels:]
	}
	rr.xTaps = make([]resampleTap, dstW)
	for x := range dstW {
		sxF := (float64(x)+.5)*scaleX - .5
		x0 := int(math.Floor(sxF))
		fx := sxF - float64(x0)
		wx := uint32(math.Round(fx * 32768))
		rr.xTaps[x] = resampleTap{
			left:  int32(min(srcW-1, max(0, x0)) * channels),
			right: int32(min(srcW-1, max(0, x0+1)) * channels),
			wx0:   32768 - wx,
			wx:    wx,
		}
	}
	return rr
}

// readGraySourceRow8 将任意灰度源图像的指定行批量读取为8位通道值，JPX路径透传上下文并传播错误
// 入参: ctx 取消上下文, src 源灰度图像, dst 目标切片（长度不少于源宽）, sy 源行绝对坐标
// 返回: error 解码或取消错误
func readGraySourceRow8(ctx context.Context, src image.Image, dst []byte, sy int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b := src.Bounds()
	w := b.Dx()
	out := dst[:w]
	switch s := src.(type) {
	case *image.Gray:
		off := s.PixOffset(b.Min.X, sy)
		copy(out, s.Pix[off:off+w])
	case *packedGrayImage:
		row := s.data[(sy-b.Min.Y)*s.stride:]
		switch s.depth {
		case 1:
			full := w >> 3
			for bx := range full {
				v := row[bx]
				base := bx << 3
				out[base] = uint8(-int8((v >> 7) & 1))
				out[base+1] = uint8(-int8((v >> 6) & 1))
				out[base+2] = uint8(-int8((v >> 5) & 1))
				out[base+3] = uint8(-int8((v >> 4) & 1))
				out[base+4] = uint8(-int8((v >> 3) & 1))
				out[base+5] = uint8(-int8((v >> 2) & 1))
				out[base+6] = uint8(-int8((v >> 1) & 1))
				out[base+7] = uint8(-int8(v & 1))
			}
			for x := full << 3; x < w; x++ {
				if (row[x>>3]>>uint(7-(x&7)))&1 != 0 {
					out[x] = 255
				} else {
					out[x] = 0
				}
			}
		case 2:
			scale := [4]byte{0, 85, 170, 255}
			for x := range w {
				out[x] = scale[(row[x>>2]>>uint(6-2*(x&3)))&3]
			}
		case 4:
			for x := range w {
				var v byte
				if x&1 == 0 {
					v = row[x>>1] >> 4
				} else {
					v = row[x>>1] & 15
				}
				out[x] = v | (v << 4)
			}
		case 8:
			copy(out, row[:w])
		default:
			maxVal := uint32(1)<<s.depth - 1
			for x := range w {
				v := uint32(packedSample(row, int64(x), s.depth))
				out[x] = uint8((v*255 + maxVal/2) / maxVal)
			}
		}
	case *mappedGrayImage:
		row := s.source.data[(sy-b.Min.Y)*s.source.stride:]
		if s.source.depth == 1 {
			a0 := uint8((uint32(s.lookup[0]) + 128) / 257)
			a1 := uint8((uint32(s.lookup[1]) + 128) / 257)
			for x := range w {
				if (row[x>>3]>>uint(7-(x&7)))&1 == 0 {
					out[x] = a0
				} else {
					out[x] = a1
				}
			}
		} else {
			for x := range w {
				v := s.lookup[packedSample(row, int64(x), s.source.depth)]
				out[x] = uint8((uint32(v) + 128) / 257)
			}
		}
	case *image.Gray16:
		off := s.PixOffset(b.Min.X, sy)
		row := s.Pix[off : off+w*2]
		for x := range w {
			v := uint32(row[x*2])<<8 | uint32(row[x*2+1])
			out[x] = uint8((v + 128) / 257)
		}
	case *jpxSampleImage:
		ok, err := s.readRowPacked8(ctx, out, sy, false, nil)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		for x := range w {
			v := imageRGBA64At(s, b.Min.X+x, sy).R
			out[x] = uint8((uint32(v) + 128) / 257)
		}
	default:
		for x := range w {
			v := imageRGBA64At(src, b.Min.X+x, sy).R
			out[x] = uint8((uint32(v) + 128) / 257)
		}
	}
	return nil
}

// imageBufferLimit 取得缓冲长度上限，WASM的线性内存范围独立于整数位宽
// 返回: int 平台可表达的缓冲字节数
func imageBufferLimit() int {
	maximum := uint64(^uint(0) >> 1)
	if runtime.GOARCH == "wasm" {
		maximum = min(maximum, uint64(1<<32-1))
	}
	return int(maximum)
}

// imageCompositeBudget 根据流解压上限派生合成图像输出缓冲预算，零值表示不额外封顶
// 入参: maxBytes 流解压字节上限
// 返回: int64 合成输出字节预算
func imageCompositeBudget(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return 0
	}
	const softFloor int64 = 64 << 20
	quad := int64(math.MaxInt64)
	if maxBytes <= math.MaxInt64/4 {
		quad = maxBytes * 4
	}
	oct := int64(math.MaxInt64)
	if maxBytes <= math.MaxInt64/8 {
		oct = maxBytes * 8
	}
	return min(oct, max(quad, softFloor))
}

// imageCompositeBufferSize 校验合成图像的流预算与平台缓冲上限，拦截异尺寸遮罩膨胀
// 入参: width 输出宽度, height 输出高度, pixelBytes 单像素字节数, maxBytes 流解压字节上限
// 返回: int 行字节数, int 缓冲字节数, error 超限或平台尺寸错误
func imageCompositeBufferSize(width, height, pixelBytes int, maxBytes int64) (int, int, error) {
	if width <= 0 || height <= 0 || pixelBytes <= 0 {
		return 0, 0, fmt.Errorf("image buffer size exceeds platform buffer range")
	}
	if budget := imageCompositeBudget(maxBytes); budget > 0 {
		if int64(width) > budget/int64(pixelBytes)/int64(height) {
			return 0, 0, fmt.Errorf("%w: composite image buffer exceeds limit", ErrStreamLimitExceeded)
		}
	}
	return imageBufferSize(width, height, pixelBytes)
}

// imageBufferSize 按实际像素字节数计算缓冲，乘法前校验平台缓冲范围
// 入参: width 图像宽度, height 图像高度, pixelBytes 像素字节数
// 返回: int 行字节数, int 缓冲字节数, error 尺寸错误
func imageBufferSize(width, height, pixelBytes int) (int, int, error) {
	if width <= 0 || height <= 0 || pixelBytes <= 0 || width > imageBufferLimit()/pixelBytes/height {
		return 0, 0, fmt.Errorf("image buffer size exceeds platform buffer range")
	}
	stride := width * pixelBytes
	return stride, stride * height, nil
}

// imageSampleSize 按分量位深计算逐行对齐的原始样本尺寸
// 入参: width 图像宽度, height 图像高度, components 分量数, depth 分量位深
// 返回: int 行字节数, int 样本字节数, error 尺寸或位深错误
func imageSampleSize(width, height, components, depth int) (int, int, error) {
	if depth == 8 || depth == 16 {
		if components <= 0 || components > int(^uint(0)>>1)/(depth/8) {
			return 0, 0, fmt.Errorf("image sample size exceeds platform buffer range")
		}
		return imageBufferSize(width, height, components*(depth/8))
	}
	if depth != 1 && depth != 2 && depth != 4 {
		return 0, 0, fmt.Errorf("invalid image component depth")
	}
	if width <= 0 || height <= 0 || components <= 0 || uint64(width) > uint64(1<<63-1)/uint64(components) {
		return 0, 0, fmt.Errorf("image sample size exceeds platform buffer range")
	}
	samples := int64(width) * int64(components)
	perByte := int64(8 / depth)
	stride := samples/perByte + min(1, samples%perByte)
	if stride > int64(imageBufferLimit()/height) {
		return 0, 0, fmt.Errorf("image sample size exceeds platform buffer range")
	}
	return int(stride), int(stride) * height, nil
}

// entry 定位颜色缓存，完整分量用于核对散列碰撞
// 入参: values 原始16位分量, alpha 背景还原透明度，无背景还原时为零
// 返回: *imageColorEntry 缓存位置或空值, [5]uint16 精确分量键
func (c *imageColorCache) entry(values [4]uint16, alpha uint16) (*imageColorEntry, [5]uint16) {
	if c == nil {
		return nil, [5]uint16{}
	}
	key := [5]uint16{values[0], values[1], values[2], values[3], alpha}
	h := (uint64(values[0]) | uint64(values[1])<<16 | uint64(values[2])<<32 | uint64(values[3])<<48) ^ (uint64(alpha) * 0x9e3779b97f4a7c15)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	return &c.entries[(h>>52)&4095], key
}

// ColorantSpace 读取图像或索引基础空间的只读色料定义及独立专色变换
// 返回: *ColorantSpace 色料定义，非色料空间为nil, error 颜色空间错误
func (i *Image) ColorantSpace() (*ColorantSpace, error) {
	object, err := i.colorantSpace()
	if err != nil {
		return nil, err
	}
	if i.reader == nil {
		return nil, nil
	}
	return i.reader.readColorantSpace(object, i.effectiveColorSpace)
}

// ColorSpaceFamily 读取源颜色空间族，不将索引基础空间或分色备用空间替代源定义
// 返回: Name 空间族，模板或未取得空间时为空, error 引用或空间类型错误
func (i *Image) ColorSpaceFamily() (Name, error) {
	if i == nil || i.reader == nil {
		return "", fmt.Errorf("invalid image reader")
	}
	if i.reader.isClosed() {
		return "", os.ErrClosed
	}
	if i.ImageMask {
		return "", nil
	}
	value, err := i.reader.resolveColorSpace(i.ColorSpace)
	if err != nil || value == nil {
		return "", err
	}
	if array, ok := value.(Array); ok && len(array) != 0 {
		value = array[0]
	}
	family, ok := value.(Name)
	if !ok {
		return "", fmt.Errorf("invalid image color space family")
	}
	switch family {
	case "DeviceGray", "DeviceRGB", "DeviceCMYK", "CalGray", "CalRGB", "Lab", "ICCBased", "Indexed", "Separation", "DeviceN":
		return family, nil
	default:
		return "", fmt.Errorf("invalid image color space family %q", family)
	}
}

// ColorSpaceComponents 读取源样本通道数，Indexed为1，不包含透明度或备用空间通道
// 仅校验通道定义，不解码图像、ICC配置或颜色变换；资源空间由ReadImageWithResources解析
// 返回: int 源通道数，模板为1，未取得空间时为0, error 引用或通道定义错误
func (i *Image) ColorSpaceComponents() (int, error) {
	if i == nil || i.reader == nil {
		return 0, fmt.Errorf("invalid image reader")
	}
	if i.reader.isClosed() {
		return 0, os.ErrClosed
	}
	if i.ImageMask {
		return 1, nil
	}
	value, err := i.reader.resolveColorSpace(i.ColorSpace)
	if err != nil || value == nil {
		return 0, err
	}
	space, ok := value.(Array)
	if !ok {
		space = Array{value}
	}
	if len(space) == 0 {
		return 0, fmt.Errorf("invalid image color space")
	}
	if len(space) == 1 {
		switch space[0] {
		case Name("DeviceGray"):
			return 1, nil
		case Name("DeviceRGB"):
			return 3, nil
		case Name("DeviceCMYK"):
			return 4, nil
		}
	}
	switch space[0] {
	case Name("ICCBased"):
		_, count, err := i.reader.iccProfileStream(space)
		return int(count), err
	case Name("DeviceN"):
		names, _, err := i.reader.deviceNColorants(space)
		return len(names), err
	case Name("Indexed"):
		if len(space) == 4 {
			return 1, nil
		}
	case Name("Separation"):
		if len(space) == 4 {
			name, err := i.reader.Resolve(space[1])
			if err != nil {
				return 0, err
			}
			if _, ok := name.(Name); ok {
				return 1, nil
			}
		}
	case Name("CalGray"), Name("CalRGB"), Name("Lab"):
		if len(space) == 2 {
			params, err := i.reader.Resolve(space[1])
			if err != nil {
				return 0, err
			}
			if _, ok := params.(Dictionary); ok {
				if space[0] == Name("CalGray") {
					return 1, nil
				}
				return 3, nil
			}
		}
	}
	return 0, fmt.Errorf("invalid image color space components")
}

// Colorants 读取图像或索引基础空间的专色名称，设备色返回空列表
// 返回: []Name 色料名称, error 颜色空间格式错误
func (i *Image) Colorants() ([]Name, error) {
	object, err := i.colorantSpace()
	if err != nil {
		return nil, err
	}
	a, ok := object.(Array)
	if !ok || len(a) == 0 {
		return nil, nil
	}
	if a[0] == Name("Separation") && len(a) == 4 {
		value, err := i.reader.Resolve(a[1])
		if err != nil {
			return nil, err
		}
		name, ok := value.(Name)
		if !ok {
			return nil, fmt.Errorf("invalid Separation colorant")
		}
		return []Name{name}, nil
	}
	if a[0] != Name("DeviceN") {
		return nil, nil
	}
	names, _, err := i.reader.deviceNColorants(a)
	return names, err
}

// ProcessColorants 读取图像或索引基础空间的原生过程通道
// 返回: *ProcessColorants 只读过程映射，非原生映射为nil, error 颜色空间错误
func (i *Image) ProcessColorants() (*ProcessColorants, error) {
	object, err := i.colorantSpace()
	if err != nil {
		return nil, err
	}
	a, ok := object.(Array)
	if !ok || len(a) != 5 || a[0] != Name("DeviceN") {
		return nil, nil
	}
	tint, err := i.reader.readDeviceNSpace(a, i.effectiveColorSpace, 0)
	if err != nil {
		return nil, err
	}
	return tint.process, nil
}

// colorantSpace 读取图像的源色料空间，索引图像使用基础空间
// 返回: Object 色料定义, error 颜色空间引用错误
func (i *Image) colorantSpace() (Object, error) {
	if i == nil {
		return nil, fmt.Errorf("invalid image reader")
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, os.ErrClosed
	}
	if i.ImageMask {
		return nil, nil
	}
	if i.reader == nil {
		space := normalizeDeviceColorSpace(i.ColorSpace)
		if space == Name("DeviceGray") || space == Name("DeviceRGB") || space == Name("DeviceCMYK") {
			return space, nil
		}
		return nil, fmt.Errorf("invalid image reader")
	}
	object, err := i.reader.resolveColorSpace(i.ColorSpace)
	if err != nil {
		return nil, err
	}
	object = normalizeDeviceColorSpace(object)
	if a, ok := object.(Array); ok && len(a) == 4 && a[0] == Name("Indexed") {
		object, err = i.reader.resolveColorSpace(a[1])
		if err != nil {
			return nil, err
		}
		object = normalizeDeviceColorSpace(object)
	}
	return object, nil
}

// DecodeComponents 读取已映射分量，专色保留备用空间及浓度，Lab映射为RGB
// 返回: *ImageComponents 颜色分量及透明度, error 解码或不支持的源空间错误
func (i *Image) DecodeComponents() (*ImageComponents, error) {
	return i.DecodeComponentsContext(context.Background())
}

// DecodeComponentsContext 读取映射后的颜色分量及遮罩，逐行检查取消
// 入参: ctx 取消上下文
// 返回: *ImageComponents 独立颜色分量及透明度, error 解码或取消错误
func (i *Image) DecodeComponentsContext(ctx context.Context) (*ImageComponents, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	result := &ImageComponents{}
	if _, err := i.decodeImage(ctx, result, false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// DecodeComponentsView 读取原生分量的只读视图，设备色和模板图像保持按需访问
// Pix可为空，使用ValuesAt采样；其他空间保留备用、过程和专色分量
// 返回: *ImageComponents 只读颜色分量及透明度, error 解码错误
func (i *Image) DecodeComponentsView() (*ImageComponents, error) {
	return i.DecodeComponentsViewContext(context.Background())
}

// DecodeComponentsViewContext 解码原始样本并按需读取设备色，不保留取消上下文
// 入参: ctx 解码取消上下文
// 返回: *ImageComponents 只读颜色分量及透明度, error 解码或取消错误
func (i *Image) DecodeComponentsViewContext(ctx context.Context) (*ImageComponents, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	result := &ImageComponents{}
	if _, err := i.decodeImage(ctx, result, true); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// EncodePNG 按原始尺寸无损导出图像，颜色、遮罩及精度与DecodeImageContext一致
// 符合标准FlateDecode+PNG预测器时零重压直通封装IDAT，无预测器时逐行直传gfxgo流式编码器
// JPEG2000按行带解码，校准色逐行转换，不分配整幅显示缓冲；取消或失败时输出可能不完整
// 入参: ctx 取消上下文, writer PNG输出流
// 返回: error 参数、解码、颜色或写入错误
func (i *Image) EncodePNG(ctx context.Context, writer io.Writer) error {
	return i.EncodePNGWithOptions(ctx, writer, PNGEncodeOptions{})
}

// EncodePNGWithOptions 按指定PNG编码选项将PDF图像流式编码为标准PNG
// 支持配置压缩等级、保留广色域ICCBased到iCCP块以及对色键Mask写出tRNS透明块避免展开RGBA
// 入参: ctx 取消上下文, writer PNG输出流, opts PNG编码选项
// 返回: error 参数、解码、颜色或写入错误
func (i *Image) EncodePNGWithOptions(ctx context.Context, writer io.Writer, opts PNGEncodeOptions) error {
	if ctx == nil || writer == nil || i == nil || i.Stream == nil || i.reader == nil {
		return fmt.Errorf("missing image export context, writer or source")
	}
	if i.reader.isClosed() {
		return os.ErrClosed
	}
	opts.CompressionLevel = normalizePNGEncodeLevel(opts.CompressionLevel)
	if handled, err := i.tryEncodePNGDirectWithOptions(ctx, writer, opts); err != nil || handled {
		return err
	}
	if opts.CompressionLevel != 0 {
		ctx = withPNGEncodeLevel(ctx, opts.CompressionLevel)
	}
	_, err := i.decodeImageOutput(ctx, nil, false, image.Point{}, writer)
	return err
}

// isDefaultPNGDecode 判断图像Decode数组是否为指定通道数的默认范围
// 入参: decode 图像Decode数组, components 分量数, upper 默认上限
// 返回: bool 是否为默认范围
func (i *Image) isDefaultPNGDecode(decode Array, components int, upper float64) bool {
	if len(decode) == 0 {
		return true
	}
	if len(decode) != components*2 {
		return false
	}
	for c := range components {
		loObj, err := i.reader.resolveOptional(decode[c*2])
		if err != nil {
			return false
		}
		hiObj, err := i.reader.resolveOptional(decode[c*2+1])
		if err != nil {
			return false
		}
		lo, ok1 := numberValue(loObj)
		hi, ok2 := numberValue(hiObj)
		if !ok1 || !ok2 || lo != 0 || hi != upper {
			return false
		}
	}
	return true
}

// resolvePNGColorKeyTRNS 校验色键Mask并构造对应PNG tRNS载荷，不适配时返回false
// 入参: kind PNG颜色类型, bits 位深, palette 索引调色板（索引色时就地更新透明度）
// 返回: []byte tRNS载荷, bool 是否可无损表达为PNG tRNS
func (i *Image) resolvePNGColorKeyTRNS(kind, bits int, palette []color.NRGBA) ([]byte, bool) {
	maskObj, err := i.reader.resolveOptional(i.Mask)
	if err != nil || maskObj == nil {
		return nil, false
	}
	arr, ok := maskObj.(Array)
	if !ok {
		return nil, false
	}
	maxVal := int64((1 << bits) - 1)
	readInt := func(item Object) (int64, bool) {
		resolved, rerr := i.reader.resolveOptional(item)
		if rerr != nil {
			return 0, false
		}
		n, ok := resolved.(Integer)
		if !ok || int64(n) < 0 || int64(n) > maxVal {
			return 0, false
		}
		return int64(n), true
	}
	switch kind {
	case 0:
		if len(arr) != 2 {
			return nil, false
		}
		lo, ok1 := readInt(arr[0])
		hi, ok2 := readInt(arr[1])
		if !ok1 || !ok2 || lo != hi {
			return nil, false
		}
		var trns [2]byte
		binary.BigEndian.PutUint16(trns[:], uint16(lo))
		return trns[:], true
	case 2:
		if len(arr) != 6 {
			return nil, false
		}
		r0, ok1 := readInt(arr[0])
		r1, ok2 := readInt(arr[1])
		g0, ok3 := readInt(arr[2])
		g1, ok4 := readInt(arr[3])
		b0, ok5 := readInt(arr[4])
		b1, ok6 := readInt(arr[5])
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || r0 != r1 || g0 != g1 || b0 != b1 {
			return nil, false
		}
		var trns [6]byte
		binary.BigEndian.PutUint16(trns[0:2], uint16(r0))
		binary.BigEndian.PutUint16(trns[2:4], uint16(g0))
		binary.BigEndian.PutUint16(trns[4:6], uint16(b0))
		return trns[:], true
	case 3:
		if len(arr) != 2 || len(palette) == 0 {
			return nil, false
		}
		lo, ok1 := readInt(arr[0])
		hi, ok2 := readInt(arr[1])
		if !ok1 || !ok2 || lo > hi || hi >= int64(len(palette)) {
			return nil, false
		}
		last := -1
		for idx := range palette {
			if int64(idx) >= lo && int64(idx) <= hi {
				palette[idx].A = 0
				last = idx
			}
		}
		if last < 0 {
			return nil, true
		}
		trns := make([]byte, last+1)
		for idx := 0; idx <= last; idx++ {
			trns[idx] = palette[idx].A
		}
		return trns, true
	}
	return nil, false
}

// resolvePNGDirectSpec 校验图像是否满足标准PNG直通/流式直传色彩与位深组合并解析辅助块数据
// 入参: ctx 取消上下文, bits 有效位深, opts PNG编码选项
// 返回: pngDirectSpec 格式规格, bool 是否满足直通条件
func (i *Image) resolvePNGDirectSpec(ctx context.Context, bits int, opts PNGEncodeOptions) (pngDirectSpec, bool) {
	if i.ImageMask || i.Width <= 0 || i.Height <= 0 || int64(i.Width) > 1<<31-1 || int64(i.Height) > 1<<31-1 {
		return pngDirectSpec{}, false
	}
	if i.SoftMask != nil || i.Stream.Dictionary["SMaskInData"] != nil || i.Stream.Dictionary["Matte"] != nil {
		return pngDirectSpec{}, false
	}
	if i.Mask != nil && !opts.AllowTRNS {
		return pngDirectSpec{}, false
	}
	devProfileN := int64(0)
	if i.reader.deviceProfile != nil {
		if n, ok := i.reader.deviceProfile.Dictionary["N"].(Integer); ok {
			devProfileN = int64(n)
		}
	}
	cs := normalizeDeviceColorSpace(i.ColorSpace)
	var spec pngDirectSpec
	matched := false
	switch space := cs.(type) {
	case Name:
		switch space {
		case "DeviceGray":
			if devProfileN == 1 || (bits != 1 && bits != 2 && bits != 4 && bits != 8 && bits != 16) {
				return pngDirectSpec{}, false
			}
			if !i.isDefaultPNGDecode(i.Decode, 1, 1) {
				return pngDirectSpec{}, false
			}
			rowBytes, _, err := imageSampleSize(i.Width, 1, 1, bits)
			if err != nil {
				return pngDirectSpec{}, false
			}
			spec, matched = pngDirectSpec{kind: 0, components: 1, bits: bits, rowBytes: rowBytes}, true
		case "DeviceRGB":
			if devProfileN == 3 || (bits != 8 && bits != 16) {
				return pngDirectSpec{}, false
			}
			if !i.isDefaultPNGDecode(i.Decode, 3, 1) {
				return pngDirectSpec{}, false
			}
			rowBytes, _, err := imageSampleSize(i.Width, 1, 3, bits)
			if err != nil {
				return pngDirectSpec{}, false
			}
			spec, matched = pngDirectSpec{kind: 2, components: 3, bits: bits, rowBytes: rowBytes}, true
		}
	case Array:
		if len(space) == 4 && space[0] == Name("Indexed") {
			if bits != 1 && bits != 2 && bits != 4 && bits != 8 {
				return pngDirectSpec{}, false
			}
			if !i.isDefaultPNGDecode(i.Decode, 1, imageSampleMaximum(bits)) {
				return pngDirectSpec{}, false
			}
			baseObj, err := i.reader.resolveOptional(space[1])
			if err != nil || normalizeDeviceColorSpace(baseObj) != Name("DeviceRGB") || devProfileN == 3 {
				return pngDirectSpec{}, false
			}
			hiObj, err := i.reader.resolveOptional(space[2])
			if err != nil {
				return pngDirectSpec{}, false
			}
			hival, ok := hiObj.(Integer)
			if !ok || hival < 0 || hival > 255 {
				return pngDirectSpec{}, false
			}
			lookupObj, err := i.reader.resolveOptional(space[3])
			if err != nil {
				return pngDirectSpec{}, false
			}
			var table []byte
			switch v := lookupObj.(type) {
			case String:
				table = []byte(v)
			case *Stream:
				table, err = i.reader.DecodeStreamContext(ctx, v)
				if err != nil {
					return pngDirectSpec{}, false
				}
			default:
				return pngDirectSpec{}, false
			}
			entries := int(hival) + 1
			if len(table) < entries*3 {
				return pngDirectSpec{}, false
			}
			maxEntries := 1 << bits
			if entries > maxEntries {
				entries = maxEntries
			}
			plte := table[:entries*3]
			pal := make([]color.NRGBA, entries)
			for idx := range entries {
				pal[idx] = color.NRGBA{R: plte[idx*3], G: plte[idx*3+1], B: plte[idx*3+2], A: 255}
			}
			rowBytes, _, err := imageSampleSize(i.Width, 1, 1, bits)
			if err != nil {
				return pngDirectSpec{}, false
			}
			spec, matched = pngDirectSpec{kind: 3, components: 1, bits: bits, rowBytes: rowBytes, plte: plte, palette: pal}, true
		}
		if len(space) == 2 && space[0] == Name("ICCBased") {
			profStream, n, err := i.reader.iccProfileStream(space)
			if err != nil || profStream == nil {
				return pngDirectSpec{}, false
			}
			if opts.PreserveICC {
				kind := 2
				if n == 1 {
					kind = 0
					if bits != 1 && bits != 2 && bits != 4 && bits != 8 && bits != 16 {
						return pngDirectSpec{}, false
					}
				} else if n == 3 {
					if bits != 8 && bits != 16 {
						return pngDirectSpec{}, false
					}
				} else {
					return pngDirectSpec{}, false
				}
				if !i.isDefaultPNGDecode(i.Decode, int(n), 1) {
					return pngDirectSpec{}, false
				}
				profile, err := i.reader.readICCSourceSpaceContext(ctx, space, i.effectiveColorSpace)
				if err != nil || profile == nil || profile.lab || profile.ranges != nil || profile.alternate != nil {
					return pngDirectSpec{}, false
				}
				rawICC, err := i.reader.DecodeStreamContext(ctx, profStream)
				if err != nil || len(rawICC) == 0 {
					return pngDirectSpec{}, false
				}
				rowBytes, _, err := imageSampleSize(i.Width, 1, int(n), bits)
				if err != nil {
					return pngDirectSpec{}, false
				}
				spec, matched = pngDirectSpec{kind: kind, components: int(n), bits: bits, rowBytes: rowBytes, iccp: rawICC}, true
			} else if n == 3 && bits == 8 {
				if !i.isDefaultPNGDecode(i.Decode, 3, 1) {
					return pngDirectSpec{}, false
				}
				intent, err := i.renderingIntent()
				if err != nil || intent == "AbsoluteColorimetric" {
					return pngDirectSpec{}, false
				}
				profile, err := i.reader.readICCSourceSpaceContext(ctx, space, i.effectiveColorSpace)
				if err != nil || profile == nil || profile.lab || profile.ranges != nil || profile.alternate != nil || !profile.exactSRGB8() {
					return pngDirectSpec{}, false
				}
				rawICC, err := i.reader.DecodeStreamContext(ctx, profStream)
				if err != nil || len(rawICC) == 0 {
					return pngDirectSpec{}, false
				}
				rowBytes, _, err := imageSampleSize(i.Width, 1, 3, bits)
				if err != nil {
					return pngDirectSpec{}, false
				}
				spec, matched = pngDirectSpec{kind: 2, components: 3, bits: bits, rowBytes: rowBytes, iccp: rawICC}, true
			}
		}
	}
	if !matched {
		return pngDirectSpec{}, false
	}
	if i.Mask != nil {
		trns, ok := i.resolvePNGColorKeyTRNS(spec.kind, spec.bits, spec.palette)
		if !ok {
			return pngDirectSpec{}, false
		}
		spec.trns = trns
	}
	return spec, true
}

// inferJPXPNGDirectBits 在JPX图像省略BitsPerComponent时从码流头推导统一PNG位深
// 入参: ctx 取消上下文
// 返回: int 推导位深, bool 是否可用作PNG直传位深, error 取消错误
func (i *Image) inferJPXPNGDirectBits(ctx context.Context) (int, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	cs := normalizeDeviceColorSpace(i.ColorSpace)
	comps, indexed := 0, false
	switch space := cs.(type) {
	case Name:
		switch space {
		case "DeviceGray":
			comps = 1
		case "DeviceRGB":
			comps = 3
		default:
			return 0, false, nil
		}
	case Array:
		if len(space) == 4 && space[0] == Name("Indexed") {
			comps, indexed = 1, true
		} else if len(space) == 2 && space[0] == Name("ICCBased") {
			_, n, err := i.reader.iccProfileStream(space)
			if err != nil || (n != 1 && n != 3) {
				return 0, false, nil
			}
			comps = int(n)
		} else {
			return 0, false, nil
		}
	default:
		return 0, false, nil
	}
	depths, err := i.jpxChannelDepths(ctx, comps, indexed)
	if err != nil {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		return 0, false, nil
	}
	if len(depths) != comps || comps == 0 {
		return 0, false, nil
	}
	bits := depths[0]
	for _, d := range depths[1:] {
		if d != bits {
			return 0, false, nil
		}
	}
	if bits != 1 && bits != 2 && bits != 4 && bits != 8 && bits != 16 {
		return 0, false, nil
	}
	return bits, true, nil
}

// tryEncodePNGDirectWithOptions 尝试对合规图像执行零重压IDAT直通、逐行流式直传或原始样本直传，支持tRNS/iCCP与压缩级别
// 入参: ctx 取消上下文, writer PNG输出流, opts PNG编码选项
// 返回: bool 是否已完成PNG写出, error 校验预算或写入错误
func (i *Image) tryEncodePNGDirectWithOptions(ctx context.Context, writer io.Writer, opts PNGEncodeOptions) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	opts.CompressionLevel = normalizePNGEncodeLevel(opts.CompressionLevel)
	filters, params, err := i.Stream.filterChain(i.reader)
	if err != nil {
		return false, nil
	}
	bits, err := i.effectiveBitsPerComponent(false)
	if err != nil {
		if len(filters) > 0 && filters[len(filters)-1] == Name("JPXDecode") && i.BitsPerComponent == 0 {
			jpxBits, ok, jerr := i.inferJPXPNGDirectBits(ctx)
			if jerr != nil {
				return false, jerr
			}
			if !ok {
				return false, nil
			}
			bits = jpxBits
		} else {
			return false, nil
		}
	}
	spec, ok := i.resolvePNGDirectSpec(ctx, bits, opts)
	if !ok {
		return false, nil
	}
	isFlate := len(filters) == 1 && filters[0] == Name("FlateDecode")
	isRaw := len(filters) == 0
	if !isFlate && !isRaw {
		if len(spec.trns) > 0 || (opts.PreserveICC && len(spec.iccp) > 0) || opts.CompressionLevel != 0 {
			return i.tryEncodePNGSamplesWithOptions(ctx, writer, spec, opts)
		}
		return false, nil
	}
	predictor := int64(1)
	if isFlate && len(params) == 1 && params[0] != nil {
		dict, ok := params[0].(Dictionary)
		if !ok {
			return false, nil
		}
		predictor, err = integerDefault(dict, "Predictor", 1)
		if err != nil {
			return false, nil
		}
		if predictor >= 10 && predictor <= 15 {
			cols, err1 := integerDefault(dict, "Columns", 1)
			colors, err2 := integerDefault(dict, "Colors", 1)
			pBits, err3 := integerDefault(dict, "BitsPerComponent", 8)
			if err1 != nil || err2 != nil || err3 != nil || cols != int64(i.Width) || colors != int64(spec.components) || pBits != int64(spec.bits) {
				return false, nil
			}
		} else if predictor != 1 {
			if len(spec.trns) > 0 || (opts.PreserveICC && len(spec.iccp) > 0) || opts.CompressionLevel != 0 {
				return i.tryEncodePNGSamplesWithOptions(ctx, writer, spec, opts)
			}
			return false, nil
		}
	}
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	pixelBytes := 4
	if spec.bits == 16 {
		pixelBytes = 8
	} else if spec.kind == 0 {
		pixelBytes = 1
	}
	if _, _, err := imageCompositeBufferSize(i.Width, i.Height, pixelBytes, maxBytes); err != nil {
		return true, err
	}
	decodedRowBytes := int64(spec.rowBytes)
	if isFlate && predictor >= 10 && predictor <= 15 {
		decodedRowBytes++
		if decodedRowBytes > int64(imageBufferLimit())/int64(i.Height) {
			return true, fmt.Errorf("image buffer size exceeds platform buffer range")
		}
		if budget := imageCompositeBudget(maxBytes); budget > 0 && decodedRowBytes > budget/int64(i.Height) {
			return true, fmt.Errorf("%w: composite image buffer exceeds limit", ErrStreamLimitExceeded)
		}
	}
	if decodedRowBytes >= int64(imageBufferLimit()/4) || decodedRowBytes > int64(optimizationBufferLimit/4) {
		return true, fmt.Errorf("PNG row exceeds platform buffer range")
	}
	if isFlate && maxBytes > 0 && decodedRowBytes > maxBytes/int64(i.Height) {
		return true, fmt.Errorf("Flate %w", ErrStreamLimitExceeded)
	}
	raw := i.Stream.Data
	if isFlate && predictor >= 10 && predictor <= 15 && opts.CompressionLevel == 0 {
		if spec.kind == 3 && len(spec.palette) < 1<<spec.bits {
			return false, nil
		}
		if len(raw) < 6 {
			return false, nil
		}
		br := bytes.NewReader(raw)
		zr, err := acquireExactZlibReader(pngDirectReader{r: br})
		if err != nil {
			return false, nil
		}
		lineBuf := make([]byte, 1+spec.rowBytes)
		valid := true
		for y := range i.Height {
			if y&63 == 0 {
				if cerr := ctx.Err(); cerr != nil {
					_ = zr.Close()
					releaseExactZlibReader(zr)
					return true, cerr
				}
			}
			if _, rerr := io.ReadFull(zr, lineBuf); rerr != nil || lineBuf[0] > 4 {
				valid = false
				break
			}
		}
		if valid {
			var extra [1]byte
			n, eerr := zr.Read(extra[:])
			if n != 0 || eerr != io.EOF {
				valid = false
			}
		}
		cerr := zr.Close()
		releaseExactZlibReader(zr)
		if !valid || cerr != nil {
			return false, nil
		}
		consumed := len(raw) - br.Len()
		if consumed < 6 {
			return false, nil
		}
		output := pngContextWriter{ctx: ctx, writer: writer}
		if _, err := output.Write([]byte("\x89PNG\r\n\x1a\n")); err != nil {
			return true, err
		}
		var ihdr [13]byte
		binary.BigEndian.PutUint32(ihdr[:4], uint32(i.Width))
		binary.BigEndian.PutUint32(ihdr[4:8], uint32(i.Height))
		ihdr[8], ihdr[9] = byte(spec.bits), byte(spec.kind)
		if err := writePNGChunk(output, "IHDR", ihdr[:]); err != nil {
			return true, err
		}
		if len(spec.iccp) > 0 {
			if err := writePNGICCPChunkWithZlib(output, spec.iccp); err != nil {
				return true, err
			}
		}
		if len(spec.plte) > 0 {
			if err := writePNGChunk(output, "PLTE", spec.plte); err != nil {
				return true, err
			}
		}
		if len(spec.trns) > 0 {
			if err := writePNGChunk(output, "tRNS", spec.trns); err != nil {
				return true, err
			}
		}
		payload := raw[:consumed]
		for len(payload) > 0 {
			n := min(len(payload), 65536)
			if err := writePNGChunk(output, "IDAT", payload[:n]); err != nil {
				return true, err
			}
			payload = payload[n:]
		}
		if err := writePNGChunk(output, "IEND", nil); err != nil {
			return true, err
		}
		return true, nil
	}
	if predictor != 1 {
		if len(spec.trns) > 0 || (opts.PreserveICC && len(spec.iccp) > 0) || opts.CompressionLevel != 0 {
			return i.tryEncodePNGSamplesWithOptions(ctx, writer, spec, opts)
		}
		return false, nil
	}
	expectedBytes := int64(spec.rowBytes) * int64(i.Height)
	var srcReader io.Reader
	var zr *gfxZlibReader
	var zbr *bytes.Reader
	if isFlate {
		valid, verr := validateFlateRawImageStream(ctx, raw, expectedBytes, maxBytes)
		if verr != nil {
			return true, verr
		}
		if !valid {
			return false, nil
		}
		var zerr error
		zbr = acquireBytesReader(raw)
		zr, zerr = acquireZlibReader(zbr)
		if zerr != nil {
			releaseBytesReader(zbr)
			return false, nil
		}
		defer func() {
			_ = zr.Close()
			releaseZlibReader(zr)
			releaseBytesReader(zbr)
		}()
		srcReader = zr
	} else {
		if int64(len(raw)) != expectedBytes {
			return false, nil
		}
		srcReader = bytes.NewReader(raw)
	}
	targetWriter := writer
	if len(spec.trns) > 0 && spec.kind != 3 {
		targetWriter = &pngTRNSInjectWriter{dst: writer, trns: spec.trns, pos: 8}
	}
	streamEnc, err := newGFXPNGStreamEncoderLevel(ctx, targetWriter, image.Rect(0, 0, i.Width, i.Height), spec.bits, spec.kind, spec.palette, spec.iccp, opts.CompressionLevel)
	if err != nil {
		return true, err
	}
	needClamp := spec.kind == 3 && len(spec.palette) < 1<<spec.bits
	maxIdx := byte(0)
	if needClamp {
		maxIdx = byte(len(spec.palette) - 1)
	}
	rowBuf := make([]byte, spec.rowBytes)
	for y := range i.Height {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				_ = streamEnc.Close()
				return true, err
			}
		}
		if _, err := io.ReadFull(srcReader, rowBuf); err != nil {
			_ = streamEnc.Close()
			return true, fmt.Errorf("image sample size mismatch")
		}
		if needClamp {
			clampIndexedPNGRow(rowBuf, i.Width, spec.bits, maxIdx)
		}
		if err := streamEnc.WritePackedRow(rowBuf); err != nil {
			_ = streamEnc.Close()
			return true, err
		}
	}
	return true, streamEnc.Close()
}

// tryEncodePNGSamplesWithOptions 解码原始颜色样本并按指定PNG规格流式直传编码器，支持任意滤镜的iCCP与tRNS输出
// 入参: ctx 取消上下文, writer PNG输出流, spec 目标PNG规格, opts PNG编码选项
// 返回: bool 是否已完成写出, error 预算、解码或写入错误
func (i *Image) tryEncodePNGSamplesWithOptions(ctx context.Context, writer io.Writer, spec pngDirectSpec, opts PNGEncodeOptions) (bool, error) {
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	samples, lease, err := i.decodeSamplesRowsOwnedContext(ctx, image.Point{}, nil, maxBytes, true)
	if err != nil {
		return true, err
	}
	defer lease.release()
	if samples == nil || samples.Bounds().Dx() != i.Width || samples.Bounds().Dy() != i.Height {
		return false, nil
	}
	rowBuf := make([]byte, spec.rowBytes)
	if !packDirectPNGRow(rowBuf, samples, 0, i.Width, spec.bits, spec.kind) {
		return false, nil
	}
	targetWriter := writer
	if len(spec.trns) > 0 && spec.kind != 3 {
		targetWriter = &pngTRNSInjectWriter{dst: writer, trns: spec.trns, pos: 8}
	}
	streamEnc, err := newGFXPNGStreamEncoderLevel(ctx, targetWriter, image.Rect(0, 0, i.Width, i.Height), spec.bits, spec.kind, spec.palette, spec.iccp, opts.CompressionLevel)
	if err != nil {
		return true, err
	}
	needClamp := spec.kind == 3 && len(spec.palette) < 1<<spec.bits
	maxIdx := byte(0)
	if needClamp {
		maxIdx = byte(len(spec.palette) - 1)
	}
	for y := range i.Height {
		if y > 0 {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					_ = streamEnc.Close()
					return true, err
				}
			}
			if !packDirectPNGRow(rowBuf, samples, y, i.Width, spec.bits, spec.kind) {
				_ = streamEnc.Close()
				return true, fmt.Errorf("image sample row mismatch")
			}
		}
		if needClamp {
			clampIndexedPNGRow(rowBuf, i.Width, spec.bits, maxIdx)
		}
		if err := streamEnc.WritePackedRow(rowBuf); err != nil {
			_ = streamEnc.Close()
			return true, err
		}
	}
	return true, streamEnc.Close()
}

// DecodeProcess 只解码设备可直接使用的原生过程通道，不生成备用颜色缓冲
// 入参: device 输出设备, group 组混合空间，nil继承设备, softMask 是否用于软遮罩
// 返回: *ImageProcess 原生采样，需要备用色时为nil, error 解码或布局错误
func (i *Image) DecodeProcess(device *ColorantDevice, group *ColorSpace, softMask bool) (*ImageProcess, error) {
	return i.DecodeProcessContext(context.Background(), device, group, softMask)
}

// DecodeProcessContext 共用源样本和遮罩解码，保留16位浓度及源透明度
// 入参: ctx 解码取消上下文, device 输出设备, group 组混合空间，nil继承设备, softMask 是否用于软遮罩
// 返回: *ImageProcess 独立只读采样，需要备用色时为nil, error 解码或取消错误
func (i *Image) DecodeProcessContext(ctx context.Context, device *ColorantDevice, group *ColorSpace, softMask bool) (*ImageProcess, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	colorants, err := i.ColorantSpace()
	if err != nil {
		return nil, err
	}
	process := colorants.PrepareProcess(device, group, softMask)
	if process == nil || process.Mask() == ([4]bool{}) {
		return nil, nil
	}
	source := &ImageComponents{processOnly: true}
	if _, err := i.decodeImage(ctx, source, false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := source.colorantSampleOffset(source.Rect.Min.X, source.Rect.Min.Y); err != nil {
		return nil, err
	}
	return &ImageProcess{source: source, process: process}, nil
}

// DecodeImageSize 按显式像素需求解码并等比缩小，不改变原始图像描述
// 入参: size 两轴像素需求
// 返回: image.Image 显示图像, error 参数或解码错误
func (i *Image) DecodeImageSize(size image.Point) (image.Image, error) {
	return i.DecodeImageSizeContext(context.Background(), size)
}

// DecodeImageSizeContext 按显式像素需求解码并等比缩小，不改变原始图像描述
// 支持对JPEG、JPEG2000、通用流、外部遮罩及调色板、专色图像分级降采样
// 零值或非正需求保持完整尺寸，缩小结果不用于无损输出
// 入参: ctx 取消上下文, size 两轴像素需求
// 返回: image.Image 显示图像, error 参数、解码或取消错误
func (i *Image) DecodeImageSizeContext(ctx context.Context, size image.Point) (image.Image, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return nil, fmt.Errorf("missing image decode context or source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, os.ErrClosed
	}
	decoded, err := i.decodeImageSize(ctx, nil, false, size)
	if err != nil {
		return nil, err
	}
	return ResizeImage(ctx, decoded, size)
}

// DecodeImageSize16Context 按显式像素需求解码并保留色彩管理与混合后的16位精度
// 入参: ctx 取消上下文, size 两轴像素需求
// 返回: image.Image 显示图像, error 参数、解码或取消错误
func (i *Image) DecodeImageSize16Context(ctx context.Context, size image.Point) (image.Image, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return nil, fmt.Errorf("missing image decode context or source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, os.ErrClosed
	}
	decoded, err := i.decodeImageRows(ctx, nil, false, size, nil, nil, nil, true)
	if err != nil {
		return nil, err
	}
	return ResizeImage(ctx, decoded, size)
}

// ResolveColorantsAt 按输出设备求值像素的源色料，透明度使用源遮罩而非备用色覆盖
// 入参: x 横坐标, y 纵坐标, device 输出设备, intent 渲染意图, softMask 是否用于软遮罩组
// 返回: ColorantResult 原生和备用色料, float64 源透明度, error 色料或变换错误
func (i *ImageComponents) ResolveColorantsAt(x, y int, device *ColorantDevice, intent Name, softMask bool) (ColorantResult, float64, error) {
	if device == nil {
		device = &ColorantDevice{space: &ColorSpace{Model: "DeviceRGB"}}
	}
	group := ColorantGroup{Space: device.space, Device: device}
	return i.ResolveColorantsInGroupAt(x, y, &group, intent, softMask)
}

// ResolveColorantsInGroupAt 在透明组空间求值像素，不将设备过程分量误用于其他组空间
// 入参: x 横坐标, y 纵坐标, group 组定义, intent 渲染意图, softMask 是否用于软遮罩组
// 返回: ColorantResult 组过程色、原生及备用专色, float64 源透明度, error 缓冲、定义或变换错误
func (i *ImageComponents) ResolveColorantsInGroupAt(x, y int, group *ColorantGroup, intent Name, softMask bool) (ColorantResult, float64, error) {
	if i == nil || i.ColorantSpace == nil || !(image.Point{X: x, Y: y}).In(i.Rect) {
		return ColorantResult{}, 0, nil
	}
	offset, err := i.colorantSampleOffset(x, y)
	if err != nil {
		return ColorantResult{}, 0, err
	}
	samples := i.TintsAt(x, y)
	var buffer [32]float64
	tints := buffer[:min(len(samples), len(buffer))]
	if len(samples) > len(buffer) {
		tints = make([]float64, len(samples))
	}
	for c, sample := range samples {
		tints[c] = float64(sample) / 65535
	}
	result, err := group.Resolve(&ColorantPaint{Space: i.ColorantSpace, Tints: tints}, intent, softMask)
	if err != nil || result.Process == nil && result.Spots == nil && len(result.Alternates) == 0 {
		return result, 0, err
	}
	var alpha uint16
	if i.ColorantAlpha != nil {
		alpha = i.ColorantAlpha[offset]
	} else if i.processOnly {
		alpha = 65535
	} else {
		alpha = i.Pix[offset*(i.Space.Components()+1)+i.Space.Components()]
	}
	return result, float64(alpha) / 65535, nil
}

// colorantSampleOffset 校验完整像素布局，防止无效公开缓冲触发切片越界
// 入参: x 区域内横坐标, y 区域内纵坐标
// 返回: int 像素下标, error 分量、尺寸或缓冲错误
func (i *ImageComponents) colorantSampleOffset(x, y int) (int, error) {
	width, height, count := i.Rect.Dx(), i.Rect.Dy(), len(i.Colorants)
	maximum := int(^uint(0) >> 1)
	if i.Space == nil || i.Space.Components() == 0 || count == 0 || count != len(i.ColorantSpace.Names) || width <= 0 || height <= 0 || height > maximum/width {
		return 0, fmt.Errorf("invalid image colorant layout")
	}
	pixels, channels := width*height, i.Space.Components()+1
	if pixels > maximum/count || !i.processOnly && pixels > maximum/channels || len(i.Tints) != pixels*count || i.ColorantAlpha != nil && len(i.ColorantAlpha) != pixels {
		return 0, fmt.Errorf("invalid image colorant buffers")
	}
	if i.processOnly && len(i.Pix) != 0 || !i.processOnly && len(i.Pix) != pixels*channels {
		return 0, fmt.Errorf("invalid image colorant buffers")
	}
	return (y-i.Rect.Min.Y)*width + x - i.Rect.Min.X, nil
}

// TintsAt 返回原始专色的已映射浓度，区域外或无专色时返回nil
// 入参: x 横坐标, y 纵坐标
// 返回: []uint16 非预乘浓度，返回切片只读
func (i *ImageComponents) TintsAt(x, y int) []uint16 {
	if i == nil || len(i.Colorants) == 0 || !(image.Point{X: x, Y: y}).In(i.Rect) {
		return nil
	}
	count := len(i.Colorants)
	if len(i.Tints) < count {
		return nil
	}
	width := int64(i.Rect.Dx())
	maxPixel := int64((len(i.Tints) - count) / count)
	dy := int64(y) - int64(i.Rect.Min.Y)
	dx := int64(x) - int64(i.Rect.Min.X)
	if width <= 0 || dy < 0 || dx < 0 || dy > maxPixel/width {
		return nil
	}
	pixel := dy*width + dx
	if pixel < 0 || pixel > maxPixel {
		return nil
	}
	offset := int(pixel) * count
	return i.Tints[offset : offset+count]
}

// ValuesAt 返回像素的单位颜色分量及透明度，区域外返回透明值
// 入参: x 横坐标, y 纵坐标
// 返回: [4]float64 非预乘颜色, float64 透明度
func (i *ImageComponents) ValuesAt(x, y int) ([4]float64, float64) {
	if i != nil && i.view == nil && i.Space != nil && i.Space.Model == "DeviceRGB" {
		w := i.Rect.Max.X - i.Rect.Min.X
		h := i.Rect.Max.Y - i.Rect.Min.Y
		if uint(w|h) < 1<<28 {
			dx := x - i.Rect.Min.X
			dy := y - i.Rect.Min.Y
			if uint(dx) < uint(w) && uint(dy) < uint(h) {
				off := (uint64(dy)*uint64(w) + uint64(dx)) * 4
				if off+3 < uint64(len(i.Pix)) {
					pix := i.Pix[off:]
					const inv65535 = 1.0 / 65535.0
					return [4]float64{float64(pix[0]) * inv65535, float64(pix[1]) * inv65535, float64(pix[2]) * inv65535, 0}, float64(pix[3]) * inv65535
				}
			}
			return [4]float64{}, 0
		}
	}
	return i.valuesAtSlow(x, y)
}

// valuesAtSlow 处理非DeviceRGB、延迟视图及超大尺寸坐标的像素分量读取
// 入参: x 横坐标, y 纵坐标
// 返回: [4]float64 非预乘颜色, float64 透明度
func (i *ImageComponents) valuesAtSlow(x, y int) ([4]float64, float64) {
	var values [4]float64
	if i == nil {
		return values, 0
	}
	w := i.Rect.Max.X - i.Rect.Min.X
	h := i.Rect.Max.Y - i.Rect.Min.Y
	dx := x - i.Rect.Min.X
	dy := y - i.Rect.Min.Y
	if uint(dx) >= uint(w) || uint(dy) >= uint(h) || w <= 0 || h <= 0 {
		return values, 0
	}
	if i.view != nil {
		return i.view.valuesAt(x, y)
	}
	channels := i.Space.Components()
	if channels <= 0 {
		return values, 0
	}
	stride := channels + 1
	var off uint64
	if uint(w|h) < 1<<28 {
		off = (uint64(dy)*uint64(w) + uint64(dx)) * uint64(stride)
	} else {
		hi, prod := bits.Mul64(uint64(dy), uint64(w))
		if hi != 0 || prod > math.MaxUint64-uint64(dx) {
			return values, 0
		}
		var hi2 uint64
		hi2, off = bits.Mul64(prod+uint64(dx), uint64(stride))
		if hi2 != 0 {
			return values, 0
		}
	}
	if off+uint64(stride) > uint64(len(i.Pix)) {
		return values, 0
	}
	pix := i.Pix[off : off+uint64(stride) : off+uint64(stride)]
	const inv65535 = 1.0 / 65535.0
	switch channels {
	case 4:
		values[0] = float64(pix[0]) * inv65535
		values[1] = float64(pix[1]) * inv65535
		values[2] = float64(pix[2]) * inv65535
		values[3] = float64(pix[3]) * inv65535
		return values, float64(pix[4]) * inv65535
	case 3:
		values[0] = float64(pix[0]) * inv65535
		values[1] = float64(pix[1]) * inv65535
		values[2] = float64(pix[2]) * inv65535
		return values, float64(pix[3]) * inv65535
	case 1:
		values[0] = float64(pix[0]) * inv65535
		return values, float64(pix[1]) * inv65535
	default:
		for c := range channels {
			values[c] = float64(pix[c]) * inv65535
		}
		return values, float64(pix[channels]) * inv65535
	}
}

// SampleRow 批量采样指定坐标序列的非预乘颜色分量及透明度，消除跨包逐像素调用与边界重检开销
// 入参: coords 像素坐标序列, dstValues 目标颜色分量切片, dstAlpha 目标透明度切片
func (i *ImageComponents) SampleRow(coords [][2]int, dstValues [][4]float64, dstAlpha []float64) {
	if i == nil {
		return
	}
	n := min(len(coords), min(len(dstValues), len(dstAlpha)))
	if n == 0 {
		return
	}
	b := i.Rect
	if i.view != nil {
		v := i.view
		if (v.fastSimple || v.fastLUT) && v.mask == nil && !v.embedded {
			l0, l1, l2, l3 := &inv255FloatLUT, &inv255FloatLUT, &inv255FloatLUT, &inv255FloatLUT
			if v.fastLUT {
				l0, l1, l2, l3 = &v.decodeLUT[0], &v.decodeLUT[1], &v.decodeLUT[2], &v.decodeLUT[3]
			}
			switch {
			case v.srcNRGBA != nil:
				src := v.srcNRGBA
				ch := v.channels
				for k := range n {
					x, y := coords[k][0], coords[k][1]
					if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
						dstValues[k] = [4]float64{}
						dstAlpha[k] = 0
						continue
					}
					off := (y-src.Rect.Min.Y)*src.Stride + (x-src.Rect.Min.X)*4
					if ch > 1 {
						dstValues[k] = [4]float64{l0[src.Pix[off]], l1[src.Pix[off+1]], l2[src.Pix[off+2]], 0}
					} else {
						dstValues[k] = [4]float64{l0[src.Pix[off]], 0, 0, 0}
					}
					dstAlpha[k] = 1
				}
				return
			case v.srcPackedRGB != nil:
				src := v.srcPackedRGB
				sb := src.rect
				ch := v.channels
				for k := range n {
					x, y := coords[k][0], coords[k][1]
					if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
						dstValues[k] = [4]float64{}
						dstAlpha[k] = 0
						continue
					}
					off := (y-sb.Min.Y)*src.stride + (x-sb.Min.X)*3
					if ch > 1 {
						dstValues[k] = [4]float64{l0[src.data[off]], l1[src.data[off+1]], l2[src.data[off+2]], 0}
					} else {
						dstValues[k] = [4]float64{l0[src.data[off]], 0, 0, 0}
					}
					dstAlpha[k] = 1
				}
				return
			case v.srcRGBA != nil:
				src := v.srcRGBA
				ch := v.channels
				for k := range n {
					x, y := coords[k][0], coords[k][1]
					if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
						dstValues[k] = [4]float64{}
						dstAlpha[k] = 0
						continue
					}
					off := (y-src.Rect.Min.Y)*src.Stride + (x-src.Rect.Min.X)*4
					if src.Pix[off+3] == 255 {
						if ch > 1 {
							dstValues[k] = [4]float64{l0[src.Pix[off]], l1[src.Pix[off+1]], l2[src.Pix[off+2]], 0}
						} else {
							dstValues[k] = [4]float64{l0[src.Pix[off]], 0, 0, 0}
						}
						dstAlpha[k] = 1
					} else {
						dstValues[k], dstAlpha[k] = v.valuesAt(x, y)
					}
				}
				return
			case v.srcYCbCr != nil:
				src := v.srcYCbCr
				ch := v.channels
				for k := range n {
					x, y := coords[k][0], coords[k][1]
					if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
						dstValues[k] = [4]float64{}
						dstAlpha[k] = 0
						continue
					}
					ci := src.COffset(x, y)
					r, g, bl := ycbcrToRGB8(src.Y[src.YOffset(x, y)], src.Cb[ci], src.Cr[ci])
					if ch > 1 {
						dstValues[k] = [4]float64{l0[r], l1[g], l2[bl], 0}
					} else {
						dstValues[k] = [4]float64{l0[r], 0, 0, 0}
					}
					dstAlpha[k] = 1
				}
				return
			case v.srcGray != nil:
				src := v.srcGray
				ch := v.channels
				for k := range n {
					x, y := coords[k][0], coords[k][1]
					if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
						dstValues[k] = [4]float64{}
						dstAlpha[k] = 0
						continue
					}
					g := src.Pix[(y-src.Rect.Min.Y)*src.Stride+(x-src.Rect.Min.X)]
					if ch > 1 {
						dstValues[k] = [4]float64{l0[g], l1[g], l2[g], 0}
					} else {
						dstValues[k] = [4]float64{l0[g], 0, 0, 0}
					}
					dstAlpha[k] = 1
				}
				return
			case v.srcPackedGray != nil && v.srcPackedGray.depth == 8:
				src := v.srcPackedGray
				sb := src.rect
				ch := v.channels
				for k := range n {
					x, y := coords[k][0], coords[k][1]
					if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
						dstValues[k] = [4]float64{}
						dstAlpha[k] = 0
						continue
					}
					g := src.data[(y-sb.Min.Y)*src.stride+(x-sb.Min.X)]
					if ch > 1 {
						dstValues[k] = [4]float64{l0[g], l1[g], l2[g], 0}
					} else {
						dstValues[k] = [4]float64{l0[g], 0, 0, 0}
					}
					dstAlpha[k] = 1
				}
				return
			case v.srcCMYK != nil:
				src := v.srcCMYK
				for k := range n {
					x, y := coords[k][0], coords[k][1]
					if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
						dstValues[k] = [4]float64{}
						dstAlpha[k] = 0
						continue
					}
					off := (y-src.Rect.Min.Y)*src.Stride + (x-src.Rect.Min.X)*4
					dstValues[k] = [4]float64{l0[src.Pix[off]], l1[src.Pix[off+1]], l2[src.Pix[off+2]], l3[src.Pix[off+3]]}
					dstAlpha[k] = 1
				}
				return
			case v.srcPackedCMYK != nil:
				src := v.srcPackedCMYK
				sb := src.rect
				xor := byte(0)
				if src.inverted {
					xor = 0xFF
				}
				for k := range n {
					x, y := coords[k][0], coords[k][1]
					if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
						dstValues[k] = [4]float64{}
						dstAlpha[k] = 0
						continue
					}
					off := (y-sb.Min.Y)*src.stride + (x-sb.Min.X)*4
					dstValues[k] = [4]float64{l0[src.data[off]^xor], l1[src.data[off+1]^xor], l2[src.data[off+2]^xor], l3[src.data[off+3]^xor]}
					dstAlpha[k] = 1
				}
				return
			}
		}
		for k := range n {
			x, y := coords[k][0], coords[k][1]
			if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
				dstValues[k] = [4]float64{}
				dstAlpha[k] = 0
				continue
			}
			dstValues[k], dstAlpha[k] = v.valuesAt(x, y)
		}
		return
	}
	channels := i.Space.Components()
	if channels <= 0 || b.Empty() {
		for k := range n {
			dstValues[k] = [4]float64{}
			dstAlpha[k] = 0
		}
		return
	}
	stride := channels + 1
	w, h := b.Dx(), b.Dy()
	hi1, px := bits.Mul64(uint64(w), uint64(h))
	hi2, total := bits.Mul64(px, uint64(stride))
	if hi1 == 0 && hi2 == 0 && total <= uint64(len(i.Pix)) {
		pix := i.Pix
		switch channels {
		case 3:
			for k := range n {
				x, y := coords[k][0], coords[k][1]
				if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
					dstValues[k] = [4]float64{}
					dstAlpha[k] = 0
					continue
				}
				off := ((y-b.Min.Y)*w + (x - b.Min.X)) * 4
				p := pix[off : off+4 : off+4]
				dstValues[k] = [4]float64{float64(p[0]) / 65535, float64(p[1]) / 65535, float64(p[2]) / 65535, 0}
				dstAlpha[k] = float64(p[3]) / 65535
			}
			return
		case 4:
			for k := range n {
				x, y := coords[k][0], coords[k][1]
				if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
					dstValues[k] = [4]float64{}
					dstAlpha[k] = 0
					continue
				}
				off := ((y-b.Min.Y)*w + (x - b.Min.X)) * 5
				p := pix[off : off+5 : off+5]
				dstValues[k] = [4]float64{float64(p[0]) / 65535, float64(p[1]) / 65535, float64(p[2]) / 65535, float64(p[3]) / 65535}
				dstAlpha[k] = float64(p[4]) / 65535
			}
			return
		case 1:
			for k := range n {
				x, y := coords[k][0], coords[k][1]
				if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
					dstValues[k] = [4]float64{}
					dstAlpha[k] = 0
					continue
				}
				off := ((y-b.Min.Y)*w + (x - b.Min.X)) * 2
				p := pix[off : off+2 : off+2]
				dstValues[k] = [4]float64{float64(p[0]) / 65535, 0, 0, 0}
				dstAlpha[k] = float64(p[1]) / 65535
			}
			return
		}
	}
	for k := range n {
		dstValues[k], dstAlpha[k] = i.ValuesAt(coords[k][0], coords[k][1])
	}
}

// ReadRowValues 按行批量解包指定行y从Rect.Min.X起的非预乘颜色分量及透明度，消除百万次逐像素虚调用与边界检查
// 入参: y 绝对图像纵坐标, dstValues 目标颜色分量切片, dstAlpha 目标透明度切片
// 返回: int 实际写入的像素数量
func (i *ImageComponents) ReadRowValues(y int, dstValues [][4]float64, dstAlpha []float64) int {
	if i == nil {
		return 0
	}
	b := i.Rect
	w := b.Dx()
	if w <= 0 || y < b.Min.Y || y >= b.Max.Y {
		return 0
	}
	n := min(w, min(len(dstValues), len(dstAlpha)))
	if n <= 0 {
		return 0
	}
	if i.view != nil {
		i.view.unpackRowValues(b.Min.X, y, n, dstValues[:n], dstAlpha[:n])
		return n
	}
	channels := i.Space.Components()
	if channels <= 0 {
		clear(dstValues[:n])
		clear(dstAlpha[:n])
		return n
	}
	stride := channels + 1
	dy := y - b.Min.Y
	hi1, rowStart := bits.Mul64(uint64(dy), uint64(w))
	hi2, base := bits.Mul64(rowStart, uint64(stride))
	hi3, need := bits.Mul64(uint64(n), uint64(stride))
	if hi1 == 0 && hi2 == 0 && hi3 == 0 && base <= uint64(len(i.Pix)) && need <= uint64(len(i.Pix))-base {
		pix := i.Pix[base : base+need]
		const inv65535 = 1.0 / 65535.0
		switch channels {
		case 3:
			for x := range n {
				off := x * 4
				dstValues[x] = [4]float64{float64(pix[off]) * inv65535, float64(pix[off+1]) * inv65535, float64(pix[off+2]) * inv65535, 0}
				dstAlpha[x] = float64(pix[off+3]) * inv65535
			}
			return n
		case 4:
			for x := range n {
				off := x * 5
				dstValues[x] = [4]float64{float64(pix[off]) * inv65535, float64(pix[off+1]) * inv65535, float64(pix[off+2]) * inv65535, float64(pix[off+3]) * inv65535}
				dstAlpha[x] = float64(pix[off+4]) * inv65535
			}
			return n
		case 1:
			for x := range n {
				off := x * 2
				dstValues[x] = [4]float64{float64(pix[off]) * inv65535, 0, 0, 0}
				dstAlpha[x] = float64(pix[off+1]) * inv65535
			}
			return n
		}
	}
	for x := range n {
		dstValues[x], dstAlpha[x] = i.ValuesAt(b.Min.X+x, y)
	}
	return n
}

// RGBA8Bytes 返回无遮罩、无色键且默认Decode的只读不透明8位RGBA像素缓冲与行跨度，不复制像素
// 返回: []byte 按RGBA顺序交错的只读像素切片（对应Rect.Min起算）, int 行字节跨度, bool 是否满足零拷贝视图
func (i *ImageComponents) RGBA8Bytes() ([]byte, int, bool) {
	if i == nil || i.view == nil || i.Space == nil || i.Space.Model != "DeviceRGB" || !i.view.fastSimple || i.view.channels != 3 || i.view.mask != nil || i.view.embedded {
		return nil, 0, false
	}
	if src := i.view.srcNRGBA; src != nil && src.Rect == i.Rect {
		return src.Pix, src.Stride, true
	}
	if src := i.view.srcRGBA; src != nil && src.Rect == i.Rect && src.Opaque() {
		return src.Pix, src.Stride, true
	}
	return nil, 0, false
}

// Gray8Bytes 返回无遮罩、无色键且默认Decode的只读8位灰度像素缓冲与行跨度，不复制像素
// 返回: []byte 只读8位灰度像素切片（对应Rect.Min起算）, int 行字节跨度, bool 是否满足零拷贝视图
func (i *ImageComponents) Gray8Bytes() ([]byte, int, bool) {
	if i == nil || i.view == nil || i.Space == nil || i.Space.Model != "DeviceGray" || !i.view.fastSimple || i.view.channels != 1 || i.view.mask != nil || i.view.embedded {
		return nil, 0, false
	}
	if src := i.view.srcGray; src != nil && src.Rect == i.Rect {
		return src.Pix, src.Stride, true
	}
	if src := i.view.srcPackedGray; src != nil && src.depth == 8 && src.rect == i.Rect {
		return src.data, src.stride, true
	}
	return nil, 0, false
}

// CMYK8Bytes 返回无遮罩、无色键且默认Decode的只读8位打包CMYK像素缓冲与行跨度，不复制像素
// 返回: []byte 按CMYK顺序交错的只读像素切片（对应Rect.Min起算）, int 行字节跨度, bool 是否满足零拷贝8位CMYK视图
func (i *ImageComponents) CMYK8Bytes() ([]byte, int, bool) {
	if i == nil || i.view == nil || i.Space == nil || i.Space.Model != "DeviceCMYK" || !i.view.fastSimple || i.view.channels != 4 || i.view.mask != nil || i.view.embedded {
		return nil, 0, false
	}
	if src := i.view.srcCMYK; src != nil && src.Rect == i.Rect {
		return src.Pix, src.Stride, true
	}
	if src := i.view.srcPackedCMYK; src != nil && src.depth == 8 && !src.inverted && src.rect == i.Rect {
		return src.data, src.stride, true
	}
	return nil, 0, false
}

// PrepareProcess 校验图像布局并编译原生过程通道，原始浓度与源透明度独立于备用色
// 入参: device 输出设备, group 组混合空间，nil继承设备, softMask 是否用于软遮罩
// 返回: *ImageProcess 原生采样，需备用色或独立专色时为nil, error 像素布局错误
func (i *ImageComponents) PrepareProcess(device *ColorantDevice, group *ColorSpace, softMask bool) (*ImageProcess, error) {
	if i == nil || i.ColorantSpace == nil {
		return nil, nil
	}
	process := i.ColorantSpace.PrepareProcess(device, group, softMask)
	if process == nil || process.Mask() == ([4]bool{}) {
		return nil, nil
	}
	if _, err := i.colorantSampleOffset(i.Rect.Min.X, i.Rect.Min.Y); err != nil {
		return nil, err
	}
	return &ImageProcess{source: i, process: process}, nil
}

// initFastPath 预解析底层具体像素与遮罩类型，为无色键、无Matte的常见8位/16位/压缩源启用零断言快路径与预计算Decode查找表
func (s *imageComponentView) initFastPath() {
	if len(s.keys) != 0 || len(s.matte) != 0 || s.channels > 4 {
		return
	}
	defaultDecode := true
	for c := 0; c < s.channels; c++ {
		if s.ranges[2*c] != 0 || s.ranges[2*c+1] != 1 {
			defaultDecode = false
			break
		}
	}
	matched8 := false
	matchedOther := false
	if s.channels == 4 {
		if !s.embedded {
			switch src := s.source.(type) {
			case *image.CMYK:
				s.srcCMYK = src
				matched8 = true
			case *packedCMYKImage:
				if src.depth == 8 {
					s.srcPackedCMYK = src
					matched8 = true
				}
			}
		}
	} else {
		switch src := s.source.(type) {
		case *image.NRGBA:
			s.srcNRGBA = src
			matched8 = true
		case *image.RGBA:
			s.srcRGBA = src
			matched8 = true
		case *image.Gray:
			s.srcGray = src
			matched8 = true
		case *image.YCbCr:
			s.srcYCbCr = src
			matched8 = true
		case *packedRGB8Image:
			s.srcPackedRGB = src
			matched8 = true
		case *image.NRGBA64:
			if defaultDecode {
				s.srcNRGBA64 = src
				matchedOther = true
			}
		case *packedGrayImage:
			if src.depth == 1 {
				s.srcPacked1 = src
				if defaultDecode {
					matchedOther = true
				}
			} else if src.depth == 8 {
				s.srcPackedGray = src
				matched8 = true
			}
		}
	}
	if defaultDecode && (matched8 || matchedOther) {
		s.fastSimple = true
	} else if !defaultDecode && matched8 {
		for c := 0; c < s.channels; c++ {
			lo, hi := s.ranges[2*c], s.ranges[2*c+1]
			for v := range 256 {
				mapped := math.Max(0, math.Min(1, functionValue(float64(v)/255, lo, hi)))
				s.decodeLUT[c][v] = float64(uint16(math.Round(mapped*65535))) / 65535
			}
		}
		s.fastLUT = true
	}
	if s.mask != nil && s.mask.source.Bounds() == s.mask.bounds {
		switch ms := s.mask.source.(type) {
		case *image.Gray:
			s.maskGray = ms
			s.maskDirect = true
		case *packedGrayImage:
			if ms.depth == 1 {
				s.maskPacked1 = ms
				s.maskDirect = true
			}
		}
	}
}

// unpackRowValues 批量解包整行连续像素的非预乘颜色分量与透明度，按源与遮罩类型在循环外分发以消除逐像素分支
// 入参: startX 起始横坐标, y 纵坐标, n 像素数, dstValues 目标颜色切片, dstAlpha 目标透明度切片
func (s *imageComponentView) unpackRowValues(startX, y, n int, dstValues [][4]float64, dstAlpha []float64) {
	if !s.fastSimple && !s.fastLUT {
		for x := range n {
			dstValues[x], dstAlpha[x] = s.valuesAt(startX+x, y)
		}
		return
	}
	if s.mask == nil {
		if !s.embedded {
			for x := range n {
				dstAlpha[x] = 1
			}
		}
	} else if s.maskDirect {
		if s.maskGray != nil {
			row := s.maskGray.Pix[s.maskGray.PixOffset(startX, y) : s.maskGray.PixOffset(startX, y)+n]
			if s.inverted {
				for x, mv := range row {
					dstAlpha[x] = inv255FloatLUT[255-mv]
				}
			} else {
				for x, mv := range row {
					dstAlpha[x] = inv255FloatLUT[mv]
				}
			}
		} else {
			sb := s.maskPacked1.rect
			line := s.maskPacked1.data[(y-sb.Min.Y)*s.maskPacked1.stride:]
			baseSX := startX - sb.Min.X
			inv := byte(0)
			if s.inverted {
				inv = 1
			}
			for x := range n {
				sx := baseSX + x
				if ((line[sx>>3]>>uint(7-(sx&7)))^inv)&1 != 0 {
					dstAlpha[x] = 1
				} else {
					dstAlpha[x] = 0
				}
			}
		}
	} else {
		const inv65535 = 1.0 / 65535.0
		for x := range n {
			mv := imageRGBA64At(s.mask, startX+x, y).R
			if s.inverted {
				mv = 65535 - mv
			}
			dstAlpha[x] = float64(mv) * inv65535
		}
	}
	l0, l1, l2, l3 := &inv255FloatLUT, &inv255FloatLUT, &inv255FloatLUT, &inv255FloatLUT
	if s.fastLUT {
		l0, l1, l2, l3 = &s.decodeLUT[0], &s.decodeLUT[1], &s.decodeLUT[2], &s.decodeLUT[3]
	}
	ch := s.channels
	switch {
	case s.srcCMYK != nil:
		row := s.srcCMYK.Pix[s.srcCMYK.PixOffset(startX, y) : s.srcCMYK.PixOffset(startX, y)+n*4]
		for x := range n {
			off := x * 4
			dstValues[x] = [4]float64{l0[row[off]], l1[row[off+1]], l2[row[off+2]], l3[row[off+3]]}
		}
	case s.srcPackedCMYK != nil:
		sb := s.srcPackedCMYK.rect
		base := (y-sb.Min.Y)*s.srcPackedCMYK.stride + (startX-sb.Min.X)*4
		row := s.srcPackedCMYK.data[base : base+n*4]
		if s.srcPackedCMYK.inverted {
			for x := range n {
				off := x * 4
				dstValues[x] = [4]float64{l0[row[off]^0xFF], l1[row[off+1]^0xFF], l2[row[off+2]^0xFF], l3[row[off+3]^0xFF]}
			}
		} else {
			for x := range n {
				off := x * 4
				dstValues[x] = [4]float64{l0[row[off]], l1[row[off+1]], l2[row[off+2]], l3[row[off+3]]}
			}
		}
	case s.srcNRGBA != nil:
		base := s.srcNRGBA.PixOffset(startX, y)
		row := s.srcNRGBA.Pix[base : base+n*4]
		if ch > 1 {
			if s.embedded {
				for x := range n {
					off := x * 4
					dstValues[x] = [4]float64{l0[row[off]], l1[row[off+1]], l2[row[off+2]], 0}
					dstAlpha[x] = inv255FloatLUT[row[off+3]]
				}
			} else {
				for x := range n {
					off := x * 4
					dstValues[x] = [4]float64{l0[row[off]], l1[row[off+1]], l2[row[off+2]], 0}
				}
			}
		} else if s.embedded {
			for x := range n {
				off := x * 4
				dstValues[x] = [4]float64{l0[row[off]], 0, 0, 0}
				dstAlpha[x] = inv255FloatLUT[row[off+3]]
			}
		} else {
			for x := range n {
				dstValues[x] = [4]float64{l0[row[x*4]], 0, 0, 0}
			}
		}
	case s.srcPackedRGB != nil:
		sb := s.srcPackedRGB.rect
		base := (y-sb.Min.Y)*s.srcPackedRGB.stride + (startX-sb.Min.X)*3
		row := s.srcPackedRGB.data[base : base+n*3]
		if ch > 1 {
			for x := range n {
				off := x * 3
				dstValues[x] = [4]float64{l0[row[off]], l1[row[off+1]], l2[row[off+2]], 0}
			}
		} else {
			for x := range n {
				dstValues[x] = [4]float64{l0[row[x*3]], 0, 0, 0}
			}
		}
	case s.srcRGBA != nil:
		base := s.srcRGBA.PixOffset(startX, y)
		row := s.srcRGBA.Pix[base : base+n*4]
		for x := range n {
			off := x * 4
			if row[off+3] == 255 {
				if ch > 1 {
					dstValues[x] = [4]float64{l0[row[off]], l1[row[off+1]], l2[row[off+2]], 0}
				} else {
					dstValues[x] = [4]float64{l0[row[off]], 0, 0, 0}
				}
				if s.embedded {
					dstAlpha[x] = 1
				}
			} else {
				dstValues[x], dstAlpha[x] = s.valuesAt(startX+x, y)
			}
		}
	case s.srcGray != nil:
		base := s.srcGray.PixOffset(startX, y)
		row := s.srcGray.Pix[base : base+n]
		if ch > 1 {
			for x, v := range row {
				dstValues[x] = [4]float64{l0[v], l1[v], l2[v], 0}
			}
		} else {
			for x, v := range row {
				dstValues[x] = [4]float64{l0[v], 0, 0, 0}
			}
		}
	case s.srcPackedGray != nil:
		sb := s.srcPackedGray.rect
		base := (y-sb.Min.Y)*s.srcPackedGray.stride + (startX - sb.Min.X)
		row := s.srcPackedGray.data[base : base+n]
		if ch > 1 {
			for x, v := range row {
				dstValues[x] = [4]float64{l0[v], l1[v], l2[v], 0}
			}
		} else {
			for x, v := range row {
				dstValues[x] = [4]float64{l0[v], 0, 0, 0}
			}
		}
	case s.srcYCbCr != nil:
		src := s.srcYCbCr
		yRow := src.Y[src.YOffset(startX, y):]
		ratio := src.SubsampleRatio
		canSIMD := (ratio == image.YCbCrSubsampleRatio444 || ratio == image.YCbCrSubsampleRatio440) ||
			((ratio == image.YCbCrSubsampleRatio422 || ratio == image.YCbCrSubsampleRatio420) && startX&1 == 0)
		if canSIMD {
			shiftX := uint(0)
			if ratio == image.YCbCrSubsampleRatio422 || ratio == image.YCbCrSubsampleRatio420 {
				shiftX = 1
			}
			cOff := src.COffset(startX, y)
			cbRow := src.Cb[cOff:]
			crRow := src.Cr[cOff:]
			const chunk = 1024
			var tmp [chunk * 4]byte
			for x := 0; x < n; x += chunk {
				m := min(chunk, n-x)
				sub := tmp[:m*4]
				ycbcrRowToNRGBA8(sub, yRow[x:x+m], cbRow[x>>shiftX:], crRow[x>>shiftX:], m, shiftX)
				if ch > 1 {
					for k := range m {
						off := k * 4
						dstValues[x+k] = [4]float64{l0[sub[off]], l1[sub[off+1]], l2[sub[off+2]], 0}
					}
				} else {
					for k := range m {
						dstValues[x+k] = [4]float64{l0[sub[k*4]], 0, 0, 0}
					}
				}
			}
			return
		}
		for x := range n {
			ci := src.COffset(startX+x, y)
			r, g, b := ycbcrToRGB8(yRow[x], src.Cb[ci], src.Cr[ci])
			if ch > 1 {
				dstValues[x] = [4]float64{l0[r], l1[g], l2[b], 0}
			} else {
				dstValues[x] = [4]float64{l0[r], 0, 0, 0}
			}
		}
	case s.srcNRGBA64 != nil:
		base := s.srcNRGBA64.PixOffset(startX, y)
		row := s.srcNRGBA64.Pix[base : base+n*8]
		const inv65535 = 1.0 / 65535.0
		for x := range n {
			off := x * 8
			r := float64(uint16(row[off])<<8|uint16(row[off+1])) * inv65535
			if ch > 1 {
				g := float64(uint16(row[off+2])<<8|uint16(row[off+3])) * inv65535
				b := float64(uint16(row[off+4])<<8|uint16(row[off+5])) * inv65535
				dstValues[x] = [4]float64{r, g, b, 0}
			} else {
				dstValues[x] = [4]float64{r, 0, 0, 0}
			}
			if s.embedded {
				dstAlpha[x] = float64(uint16(row[off+6])<<8|uint16(row[off+7])) * inv65535
			}
		}
	case s.srcPacked1 != nil:
		sb := s.srcPacked1.rect
		line := s.srcPacked1.data[(y-sb.Min.Y)*s.srcPacked1.stride:]
		baseSX := startX - sb.Min.X
		for x := range n {
			sx := baseSX + x
			v := float64((line[sx>>3] >> uint(7-(sx&7))) & 1)
			if ch > 1 {
				dstValues[x] = [4]float64{v, v, v, 0}
			} else {
				dstValues[x] = [4]float64{v, 0, 0, 0}
			}
		}
	default:
		for x := range n {
			dstValues[x], dstAlpha[x] = s.valuesAt(startX+x, y)
		}
	}
}

// valuesAt 应用Decode、色键与遮罩，保留与完整分量缓冲相同的十六位舍入
// 入参: x 横坐标, y 纵坐标
// 返回: [4]float64 原生非预乘颜色, float64 透明度
func (s *imageComponentView) valuesAt(x, y int) ([4]float64, float64) {
	if s.fastSimple || s.fastLUT {
		var values [4]float64
		a := 1.0
		if s.mask != nil {
			if s.maskDirect {
				if s.maskGray != nil {
					mv := s.maskGray.Pix[s.maskGray.PixOffset(x, y)]
					if s.inverted {
						mv = 255 - mv
					}
					a = inv255FloatLUT[mv]
				} else {
					sb := s.maskPacked1.rect
					line := s.maskPacked1.data[(y-sb.Min.Y)*s.maskPacked1.stride:]
					sx := x - sb.Min.X
					bit := (line[sx>>3] >> uint(7-(sx&7))) & 1
					if s.inverted {
						bit ^= 1
					}
					if bit == 0 {
						a = 0
					}
				}
			} else {
				mv := imageRGBA64At(s.mask, x, y).R
				if s.inverted {
					mv = 65535 - mv
				}
				a = float64(mv) / 65535
			}
		}
		l0, l1, l2, l3 := &inv255FloatLUT, &inv255FloatLUT, &inv255FloatLUT, &inv255FloatLUT
		if s.fastLUT {
			l0, l1, l2, l3 = &s.decodeLUT[0], &s.decodeLUT[1], &s.decodeLUT[2], &s.decodeLUT[3]
		}
		switch {
		case s.srcCMYK != nil:
			off := s.srcCMYK.PixOffset(x, y)
			pix := s.srcCMYK.Pix
			values[0] = l0[pix[off]]
			values[1] = l1[pix[off+1]]
			values[2] = l2[pix[off+2]]
			values[3] = l3[pix[off+3]]
			return values, a
		case s.srcPackedCMYK != nil:
			sb := s.srcPackedCMYK.rect
			off := (y-sb.Min.Y)*s.srcPackedCMYK.stride + (x-sb.Min.X)*4
			pix := s.srcPackedCMYK.data
			xor := byte(0)
			if s.srcPackedCMYK.inverted {
				xor = 0xFF
			}
			values[0] = l0[pix[off]^xor]
			values[1] = l1[pix[off+1]^xor]
			values[2] = l2[pix[off+2]^xor]
			values[3] = l3[pix[off+3]^xor]
			return values, a
		case s.srcNRGBA != nil:
			off := s.srcNRGBA.PixOffset(x, y)
			pix := s.srcNRGBA.Pix
			values[0] = l0[pix[off]]
			if s.channels > 1 {
				values[1] = l1[pix[off+1]]
				values[2] = l2[pix[off+2]]
			}
			if s.embedded {
				a = inv255FloatLUT[pix[off+3]]
			}
			return values, a
		case s.srcPackedRGB != nil:
			sb := s.srcPackedRGB.rect
			off := (y-sb.Min.Y)*s.srcPackedRGB.stride + (x-sb.Min.X)*3
			pix := s.srcPackedRGB.data
			values[0] = l0[pix[off]]
			if s.channels > 1 {
				values[1] = l1[pix[off+1]]
				values[2] = l2[pix[off+2]]
			}
			return values, a
		case s.srcRGBA != nil:
			off := s.srcRGBA.PixOffset(x, y)
			pix := s.srcRGBA.Pix
			if pix[off+3] == 255 {
				values[0] = l0[pix[off]]
				if s.channels > 1 {
					values[1] = l1[pix[off+1]]
					values[2] = l2[pix[off+2]]
				}
				return values, a
			}
			if s.fastSimple {
				p := imageNRGBA64At(s.srcRGBA, x, y)
				values[0] = float64(p.R) / 65535
				if s.channels > 1 {
					values[1] = float64(p.G) / 65535
					values[2] = float64(p.B) / 65535
				}
				if s.embedded {
					a = float64(p.A) / 65535
				}
				return values, a
			}
		case s.srcGray != nil:
			v := s.srcGray.Pix[s.srcGray.PixOffset(x, y)]
			values[0] = l0[v]
			if s.channels > 1 {
				values[1], values[2] = l1[v], l2[v]
			}
			return values, a
		case s.srcPackedGray != nil:
			sb := s.srcPackedGray.rect
			v := s.srcPackedGray.data[(y-sb.Min.Y)*s.srcPackedGray.stride+(x-sb.Min.X)]
			values[0] = l0[v]
			if s.channels > 1 {
				values[1], values[2] = l1[v], l2[v]
			}
			return values, a
		case s.srcYCbCr != nil:
			ci := s.srcYCbCr.COffset(x, y)
			r, g, b := ycbcrToRGB8(
				s.srcYCbCr.Y[s.srcYCbCr.YOffset(x, y)],
				s.srcYCbCr.Cb[ci],
				s.srcYCbCr.Cr[ci],
			)
			values[0] = l0[r]
			if s.channels > 1 {
				values[1] = l1[g]
				values[2] = l2[b]
			}
			return values, a
		case s.srcNRGBA64 != nil:
			off := s.srcNRGBA64.PixOffset(x, y)
			pix := s.srcNRGBA64.Pix
			values[0] = float64(uint16(pix[off])<<8|uint16(pix[off+1])) / 65535
			if s.channels > 1 {
				values[1] = float64(uint16(pix[off+2])<<8|uint16(pix[off+3])) / 65535
				values[2] = float64(uint16(pix[off+4])<<8|uint16(pix[off+5])) / 65535
			}
			if s.embedded {
				a = float64(uint16(pix[off+6])<<8|uint16(pix[off+7])) / 65535
			}
			return values, a
		case s.srcPacked1 != nil:
			sb := s.srcPacked1.rect
			line := s.srcPacked1.data[(y-sb.Min.Y)*s.srcPacked1.stride:]
			sx := x - sb.Min.X
			v := float64((line[sx>>3] >> uint(7-(sx&7))) & 1)
			values[0] = v
			if s.channels > 1 {
				values[1], values[2] = v, v
			}
			return values, a
		}
	}
	var values [4]float64
	alpha := uint16(65535)
	if s.mask != nil {
		value := imageRGBA64At(s.mask, x, y).R
		if s.inverted {
			value = 65535 - value
		}
		alpha = value
	}
	if s.channels == 4 {
		pixel, _ := imageCMYKAt(s.source, x, y)
		for c, value := range pixel {
			values[c] = float64(value) / 65535
		}
		if s.embedded {
			_, _, _, value := s.source.At(x, y).RGBA()
			alpha = uint16(value)
		}
	} else {
		pixel := imageNRGBA64At(s.source, x, y)
		values = [4]float64{float64(pixel.R) / 65535, float64(pixel.G) / 65535, float64(pixel.B) / 65535}
		if s.embedded {
			alpha = pixel.A
		}
	}
	transparent := len(s.keys) != 0
	for c := 0; c < s.channels; c++ {
		if transparent {
			maxSample := s.maximum
			if c < len(s.maxima) {
				maxSample = s.maxima[c]
			}
			sample := math.Round(values[c] * maxSample)
			transparent = sample >= s.keys[2*c] && sample <= s.keys[2*c+1]
		}
		value := math.Max(0, math.Min(1, functionValue(values[c], s.ranges[2*c], s.ranges[2*c+1])))
		if len(s.matte) != 0 {
			if alpha == 0 {
				value = math.Max(0, math.Min(1, s.matte[c]))
			} else {
				value = math.Max(0, math.Min(1, s.matte[c]+(value-s.matte[c])*65535/float64(alpha)))
			}
		}
		values[c] = float64(uint16(math.Round(value*65535))) / 65535
	}
	clear(values[s.channels:])
	if transparent {
		alpha = 0
	}
	return values, float64(alpha) / 65535
}

// ColorModel 返回原始分量预览使用的颜色模型
// 返回: color.Model 颜色模型
func (s *packedDeviceNImage) ColorModel() color.Model { return color.NRGBA64Model }

// Bounds 返回专色图像边界
// 返回: image.Rectangle 图像边界
func (s *packedDeviceNImage) Bounds() image.Rectangle { return s.rect }

// At 读取原始专色样本，区域外返回透明色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 样本颜色
func (s *packedDeviceNImage) At(x, y int) color.Color {
	if !image.Pt(x, y).In(s.rect) {
		return color.NRGBA64{}
	}
	return packedDeviceNSample{source: s, x: x, y: y}
}

// component 将紧凑样本归一化为十六位分量
// 入参: channel 分量索引
// 返回: uint16 样本值
func (s packedDeviceNSample) component(channel int) uint16 {
	line := s.source.data[(s.y-s.source.rect.Min.Y)*s.source.stride:]
	value := packedSample(line, int64(s.x-s.source.rect.Min.X)*int64(s.source.channels)+int64(channel), s.source.depth)
	return uint16(uint32(value) * 65535 / ((uint32(1) << s.source.depth) - 1))
}

// RGBA 返回前三个原始分量预览，不应用专色着色函数
// 返回: uint32 红、绿、蓝及透明度
func (s packedDeviceNSample) RGBA() (uint32, uint32, uint32, uint32) {
	return uint32(s.component(0)), uint32(s.component(1)), uint32(s.component(2)), 65535
}

// component 读取容器映射后的专色分量
// 入参: channel 分量索引
// 返回: uint16 样本值
func (s jpxDeviceNSample) component(channel int) uint16 {
	return s.source.sample(s.source.channels[channel], s.x, s.y)
}

// RGBA 返回原始分量预览及独立透明度
// 返回: uint32 红、绿、蓝及透明度
func (s jpxDeviceNSample) RGBA() (uint32, uint32, uint32, uint32) {
	alpha := uint32(65535)
	if s.source.alpha >= 0 {
		alpha = uint32(s.source.sample(s.source.alpha, s.x, s.y))
	}
	return uint32(s.component(0)) * alpha / 65535, uint32(s.component(1)) * alpha / 65535, uint32(s.component(2)) * alpha / 65535, alpha
}

// component 对原始专色浓度执行双线性插值
// 入参: channel 分量索引
// 返回: uint16 插值样本
func (s resampledDeviceNSample) component(channel int) uint16 {
	value := 0.0
	for n, sample := range s.samples {
		value += float64(sample.component(channel)) * s.weights[n]
	}
	return uint16(math.Round(value))
}

// RGBA 对预乘预览和透明度执行双线性插值
// 返回: uint32 红、绿、蓝及透明度
func (s resampledDeviceNSample) RGBA() (uint32, uint32, uint32, uint32) {
	var values [4]float64
	for n, sample := range s.samples {
		r, g, b, a := sample.RGBA()
		for c, value := range [4]uint32{r, g, b, a} {
			values[c] += float64(value) * s.weights[n]
		}
	}
	return uint32(math.Round(values[0])), uint32(math.Round(values[1])), uint32(math.Round(values[2])), uint32(math.Round(values[3]))
}

// Read 从底层字节读取器读取数据
// 入参: p 目标切片
// 返回: int 已读字节数, error 错误信息
func (d pngDirectReader) Read(p []byte) (int, error) {
	return d.r.Read(p)
}

// ReadByte 从底层字节读取器读取单个字节
// 返回: byte 读取字节, error 错误信息
func (d pngDirectReader) ReadByte() (byte, error) {
	return d.r.ReadByte()
}

// Write 识别首个IDAT块前自动注入tRNS透明块，随后直接透传底层流
// 入参: p 待写入PNG字节
// 返回: int 已写字节数, error 写入错误
func (w *pngTRNSInjectWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if w.done {
		return w.dst.Write(p)
	}
	w.buf = append(w.buf, p...)
	for w.pos >= 0 && uint64(len(w.buf)) >= uint64(w.pos)+8 {
		chunkLen := uint64(binary.BigEndian.Uint32(w.buf[w.pos : w.pos+4]))
		kind := string(w.buf[w.pos+4 : w.pos+8])
		if kind == "IDAT" {
			var trnsBuf bytes.Buffer
			_ = writePNGChunk(&trnsBuf, "tRNS", w.trns)
			combined := make([]byte, 0, len(w.buf)+trnsBuf.Len())
			combined = append(combined, w.buf[:w.pos]...)
			combined = append(combined, trnsBuf.Bytes()...)
			combined = append(combined, w.buf[w.pos:]...)
			if _, err := w.dst.Write(combined); err != nil {
				w.err = err
				w.buf = nil
				return 0, err
			}
			w.buf = nil
			w.done = true
			return len(p), nil
		}
		if chunkLen > math.MaxInt32 {
			w.err = fmt.Errorf("invalid PNG chunk length")
			w.buf = nil
			return 0, w.err
		}
		next := uint64(w.pos) + 12 + chunkLen
		if next > uint64(len(w.buf)) {
			break
		}
		w.pos = int(next)
	}
	return len(p), nil
}

// ColorModel 返回映射结果可无损表达的灰度模型
// 返回: color.Model 颜色模型
func (s *mappedGrayImage) ColorModel() color.Model {
	if s.byteExact {
		return color.GrayModel
	}
	return color.Gray16Model
}

// Bounds 返回原始采样边界
// 返回: image.Rectangle 图像边界
func (s *mappedGrayImage) Bounds() image.Rectangle { return s.source.rect }

// Opaque 返回灰度图像的不透明状态
// 返回: bool 是否不透明
func (s *mappedGrayImage) Opaque() bool { return true }

// At 读取映射后的灰度，边界外返回零值
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 灰度颜色
func (s *mappedGrayImage) At(x, y int) color.Color {
	value := s.Gray16At(x, y)
	if s.byteExact {
		return color.Gray{Y: byte(value.Y >> 8)}
	}
	return value
}

// Gray16At 直接读取映射后的十六位灰度
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Gray16 灰度颜色
func (s *mappedGrayImage) Gray16At(x, y int) color.Gray16 {
	if !image.Pt(x, y).In(s.Bounds()) {
		return color.Gray16{}
	}
	line := s.source.data[(y-s.source.rect.Min.Y)*s.source.stride:]
	return color.Gray16{Y: s.lookup[packedSample(line, int64(x-s.source.rect.Min.X), s.source.depth)]}
}

// NRGBA64At 直接读取非预乘颜色，避免逐像素颜色接口转换
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *mappedGrayImage) NRGBA64At(x, y int) color.NRGBA64 {
	value := s.Gray16At(x, y).Y
	return color.NRGBA64{R: value, G: value, B: value, A: 65535}
}

// RGBA64At 直接读取预乘颜色，保留灰度精度
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 预乘颜色
func (s *mappedGrayImage) RGBA64At(x, y int) color.RGBA64 {
	value := s.Gray16At(x, y).Y
	return color.RGBA64{R: value, G: value, B: value, A: 65535}
}

// NRGBA64At 读取原始非预乘样本，不经透明度往返换算
// 入参: x 横坐标, y 纵坐标
// 返回: color.NRGBA64 原始颜色及透明度
func (p *pngGrayAlphaImage) NRGBA64At(x, y int) color.NRGBA64 {
	return imageNRGBA64At(p.Image, x, y)
}

// Mask 返回显式指定的过程通道，零浓度仍标记对应通道
// 返回: [4]bool 原生过程通道
func (p *ImageProcess) Mask() [4]bool {
	if p == nil {
		return [4]bool{}
	}
	return p.process.Mask()
}

// Bounds 返回原始采样边界，不将非零原点归零
// 返回: image.Rectangle 源边界，未初始化时为空
func (p *ImageProcess) Bounds() image.Rectangle {
	if p == nil || p.source == nil {
		return image.Rectangle{}
	}
	return p.source.Rect
}

// ValuesAt 从原始16位浓度直接取样，不分配浓度快照或逐像素解析颜色定义
// 入参: x 横坐标, y 纵坐标
// 返回: [4]float64 原生过程分量, float64 源透明度，无效采样或区域外返回透明
func (p *ImageProcess) ValuesAt(x, y int) ([4]float64, float64) {
	var values [4]float64
	if p == nil || p.source == nil || p.process == nil {
		return values, 0
	}
	i := p.source
	if x < i.Rect.Min.X || x >= i.Rect.Max.X || y < i.Rect.Min.Y || y >= i.Rect.Max.Y {
		return values, 0
	}
	offset := (y-i.Rect.Min.Y)*i.Rect.Dx() + x - i.Rect.Min.X
	for c, input := range p.process.inputs {
		if input >= 0 {
			values[c] = float64(i.Tints[offset*p.process.components+input]) / 65535
			if p.process.complement {
				values[c] = 1 - values[c]
			}
		}
	}
	if i.ColorantAlpha != nil {
		return values, float64(i.ColorantAlpha[offset]) / 65535
	}
	if i.processOnly {
		return values, 1
	}
	channels := i.Space.Components() + 1
	return values, float64(i.Pix[offset*channels+channels-1]) / 65535
}

// Opaque 检查原生过程色图像透明度，不执行逐像素色域变换
// 返回: bool 是否完全不透明
func (p *ImageProcess) Opaque() bool {
	if p == nil || p.source == nil || p.process == nil {
		return false
	}
	i := p.source
	if i.Rect.Empty() {
		return true
	}
	if i.ColorantAlpha != nil {
		for _, alpha := range i.ColorantAlpha {
			if alpha != 65535 {
				return false
			}
		}
		return true
	}
	if i.processOnly {
		return true
	}
	channels := i.Space.Components() + 1
	for offset := channels - 1; offset < len(i.Pix); offset += channels {
		if i.Pix[offset] != 65535 {
			return false
		}
	}
	return true
}

// At 返回与十六位预乘采样一致的颜色，避免通用缩放回退绕过色彩转换
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 预乘颜色
func (s imageScaleSource) At(x, y int) color.Color {
	return s.RGBA64At(x, y)
}

// RGBA64At 保留源图像的采样精度，按缩放器要求返回预乘颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 预乘颜色
func (s imageScaleSource) RGBA64At(x, y int) color.RGBA64 {
	return imageRGBA64At(s.Image, x, y)
}

// close 释放解码器及保留的行样本，可重复调用
func (s *imageRowContext) close() {
	for _, source := range s.sources {
		source.rows.decoder.Close()
		source.rows.decoder = nil
		source.rows.planes = nil
		clear(source.planes)
		source.planes = nil
	}
	s.sources = nil
}

// read 解码覆盖指定行及采样邻域的横向条带，预算不足时缩小预读范围
// 入参: ctx 取消上下文, first 起始行, last 结束行，不包含该行
// 返回: *j2kgo.Raster 原始行样本, error 解码或取消错误
func (s *jpxRowReader) read(ctx context.Context, first, last int) (*j2kgo.Raster, error) {
	height := s.info.Bounds.Dy()
	if s.decoder == nil || first < 0 || last <= first || last > height {
		return nil, fmt.Errorf("invalid JPEG2000 row request")
	}
	start := max(0, first-s.margin)
	span := min(s.height, height-first)
	for {
		end := max(last, first+span)
		end += min(s.margin, height-end)
		bounds := image.Rect(s.info.Bounds.Min.X, s.info.Bounds.Min.Y+start, s.info.Bounds.Max.X, s.info.Bounds.Min.Y+end)
		raster, err := s.decoder.DecodeRegion(ctx, bounds)
		if err == nil {
			s.ready = image.Rect(0, first, s.info.Bounds.Dx(), end)
			return raster, nil
		}
		var limit *j2kgo.LimitError
		if first+span <= last || !errors.As(err, &limit) {
			return nil, err
		}
		span = max(1, span/2)
		s.height = span
	}
}

// prepareRows 更新区域样本，解码错误直接返回调用方
// 入参: ctx 取消上下文, first 起始行, last 结束行，不包含该行
// 返回: error 解码或取消错误
func (s *jpxSampleImage) prepareRows(ctx context.Context, first, last int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.rows != nil && s.rows.decoder == nil {
		return fmt.Errorf("JPEG2000 row decoder is closed")
	}
	if s.rows == nil || first >= s.rows.ready.Min.Y && last <= s.rows.ready.Max.Y {
		return nil
	}
	clear(s.planes)
	s.rows.ready = image.Rectangle{}
	raster, err := s.rows.read(ctx, first, last)
	if err != nil {
		return err
	}
	for n := range s.planes {
		s.planes[n] = raster.Component(n)
	}
	return nil
}

// planeBounds 返回完整分量网格，不随当前解码窗口变化
// 入参: index 原始分量索引
// 返回: image.Rectangle 完整分量边界
func (s *jpxSampleImage) planeBounds(index int) image.Rectangle {
	if s.rows == nil {
		return s.planes[index].Bounds()
	}
	return s.rows.planes[index]
}

// ColorModel 返回可无损表达映射灰度的颜色模型
// 返回: color.Model 灰度模型
func (s *rowGrayImage) ColorModel() color.Model {
	if s.byteExact {
		return color.GrayModel
	}
	return color.Gray16Model
}

// Bounds 返回原始图像边界
// 返回: image.Rectangle 图像边界
func (s *rowGrayImage) Bounds() image.Rectangle { return s.source.Bounds() }

// At 读取已准备行中的灰度，不执行解码操作
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 灰度颜色
func (s *rowGrayImage) At(x, y int) color.Color {
	return color.Gray16{Y: s.NRGBA64At(x, y).R}
}

// NRGBA64At 应用灰度映射，不修改原始样本
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *rowGrayImage) NRGBA64At(x, y int) color.NRGBA64 {
	if !image.Pt(x, y).In(s.Bounds()) {
		return color.NRGBA64{}
	}
	value := s.source.NRGBA64At(x, y).R
	value = uint16(math.Round(math.Max(0, math.Min(1, functionValue(float64(value)/65535, s.lower, s.upper))) * 65535))
	return color.NRGBA64{R: value, G: value, B: value, A: 65535}
}

// NRGBA64At 直接重采样显示颜色，原始四色和专色仍按原始分量插值
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 非预乘颜色
func (s *imageResample) NRGBA64At(x, y int) color.NRGBA64 {
	dstW := s.bounds.Max.X - s.bounds.Min.X
	dstH := s.bounds.Max.Y - s.bounds.Min.Y
	dx := x - s.bounds.Min.X
	dy := y - s.bounds.Min.Y
	if uint(dx) >= uint(dstW) || uint(dy) >= uint(dstH) || dstW <= 0 || dstH <= 0 {
		return color.NRGBA64{}
	}
	b := s.source.Bounds()
	if b == s.bounds {
		return imageNRGBA64At(s.source, x, y)
	}
	if s.interpolate {
		return imageUnpremultiply(s.RGBA64At(x, y))
	}
	srcW, srcH := b.Dx(), b.Dy()
	sx := (float64(dx)+.5)*float64(srcW)/float64(dstW) - .5
	sy := (float64(dy)+.5)*float64(srcH)/float64(dstH) - .5
	px := b.Min.X + min(srcW-1, max(0, int(math.Floor(sx+.5))))
	py := b.Min.Y + min(srcH-1, max(0, int(math.Floor(sy+.5))))
	return imageNRGBA64At(s.source, px, py)
}

// RGBA64At 直接重采样预乘颜色，展开2x2双线性插值并对常见底层类型直读，不经过反预乘往返
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 预乘颜色
func (s *imageResample) RGBA64At(x, y int) color.RGBA64 {
	dstW := s.bounds.Max.X - s.bounds.Min.X
	dstH := s.bounds.Max.Y - s.bounds.Min.Y
	dx := x - s.bounds.Min.X
	dy := y - s.bounds.Min.Y
	if uint(dx) >= uint(dstW) || uint(dy) >= uint(dstH) || dstW <= 0 || dstH <= 0 {
		return color.RGBA64{}
	}
	b := s.source.Bounds()
	if b == s.bounds {
		return imageRGBA64At(s.source, x, y)
	}
	if s.interpolate {
		switch source := s.source.(type) {
		case *image.CMYK, *packedCMYKImage, *packedDeviceNImage, *imageResample:
			return color.RGBA64Model.Convert(s.At(x, y)).(color.RGBA64)
		case *jpxSampleImage:
			if source.cmyk || len(source.channels) > 4 {
				return color.RGBA64Model.Convert(s.At(x, y)).(color.RGBA64)
			}
		}
	}
	srcW, srcH := b.Dx(), b.Dy()
	sx := (float64(dx)+.5)*float64(srcW)/float64(dstW) - .5
	sy := (float64(dy)+.5)*float64(srcH)/float64(dstH) - .5
	if !s.interpolate {
		return imageRGBA64At(s.source, b.Min.X+min(srcW-1, max(0, int(math.Floor(sx+.5)))), b.Min.Y+min(srcH-1, max(0, int(math.Floor(sy+.5)))))
	}
	x0, y0 := int(math.Floor(sx)), int(math.Floor(sy))
	fx, fy := sx-float64(x0), sy-float64(y0)
	px0 := b.Min.X + min(srcW-1, max(0, x0))
	px1 := b.Min.X + min(srcW-1, max(0, x0+1))
	py0 := b.Min.Y + min(srcH-1, max(0, y0))
	py1 := b.Min.Y + min(srcH-1, max(0, y0+1))
	w00 := (1 - fx) * (1 - fy)
	w10 := fx * (1 - fy)
	w01 := (1 - fx) * fy
	w11 := fx * fy
	var p00, p10, p01, p11 color.RGBA64
	switch src := s.source.(type) {
	case *image.RGBA:
		o00, o10 := src.PixOffset(px0, py0), src.PixOffset(px1, py0)
		o01, o11 := src.PixOffset(px0, py1), src.PixOffset(px1, py1)
		p00 = color.RGBA64{R: uint16(src.Pix[o00]) * 257, G: uint16(src.Pix[o00+1]) * 257, B: uint16(src.Pix[o00+2]) * 257, A: uint16(src.Pix[o00+3]) * 257}
		p10 = color.RGBA64{R: uint16(src.Pix[o10]) * 257, G: uint16(src.Pix[o10+1]) * 257, B: uint16(src.Pix[o10+2]) * 257, A: uint16(src.Pix[o10+3]) * 257}
		p01 = color.RGBA64{R: uint16(src.Pix[o01]) * 257, G: uint16(src.Pix[o01+1]) * 257, B: uint16(src.Pix[o01+2]) * 257, A: uint16(src.Pix[o01+3]) * 257}
		p11 = color.RGBA64{R: uint16(src.Pix[o11]) * 257, G: uint16(src.Pix[o11+1]) * 257, B: uint16(src.Pix[o11+2]) * 257, A: uint16(src.Pix[o11+3]) * 257}
	case *packedRGB8Image:
		o00, o10 := (py0-b.Min.Y)*src.stride+(px0-b.Min.X)*3, (py0-b.Min.Y)*src.stride+(px1-b.Min.X)*3
		o01, o11 := (py1-b.Min.Y)*src.stride+(px0-b.Min.X)*3, (py1-b.Min.Y)*src.stride+(px1-b.Min.X)*3
		p00 = color.RGBA64{R: uint16(src.data[o00]) * 257, G: uint16(src.data[o00+1]) * 257, B: uint16(src.data[o00+2]) * 257, A: 65535}
		p10 = color.RGBA64{R: uint16(src.data[o10]) * 257, G: uint16(src.data[o10+1]) * 257, B: uint16(src.data[o10+2]) * 257, A: 65535}
		p01 = color.RGBA64{R: uint16(src.data[o01]) * 257, G: uint16(src.data[o01+1]) * 257, B: uint16(src.data[o01+2]) * 257, A: 65535}
		p11 = color.RGBA64{R: uint16(src.data[o11]) * 257, G: uint16(src.data[o11+1]) * 257, B: uint16(src.data[o11+2]) * 257, A: 65535}
	case *image.Gray:
		v00 := uint16(src.Pix[src.PixOffset(px0, py0)]) * 257
		v10 := uint16(src.Pix[src.PixOffset(px1, py0)]) * 257
		v01 := uint16(src.Pix[src.PixOffset(px0, py1)]) * 257
		v11 := uint16(src.Pix[src.PixOffset(px1, py1)]) * 257
		v := uint16(math.Round(float64(v00)*w00 + float64(v10)*w10 + float64(v01)*w01 + float64(v11)*w11))
		return color.RGBA64{R: v, G: v, B: v, A: 65535}
	default:
		p00 = imageRGBA64At(s.source, px0, py0)
		p10 = imageRGBA64At(s.source, px1, py0)
		p01 = imageRGBA64At(s.source, px0, py1)
		p11 = imageRGBA64At(s.source, px1, py1)
	}
	return color.RGBA64{
		R: uint16(math.Round(float64(p00.R)*w00 + float64(p10.R)*w10 + float64(p01.R)*w01 + float64(p11.R)*w11)),
		G: uint16(math.Round(float64(p00.G)*w00 + float64(p10.G)*w10 + float64(p01.G)*w01 + float64(p11.G)*w11)),
		B: uint16(math.Round(float64(p00.B)*w00 + float64(p10.B)*w10 + float64(p01.B)*w01 + float64(p11.B)*w11)),
		A: uint16(math.Round(float64(p00.A)*w00 + float64(p10.A)*w10 + float64(p01.A)*w01 + float64(p11.A)*w11)),
	}
}

// WriteAlphaRow8 批量输出重采样遮罩指定行的8位Alpha覆盖率，同尺寸直拷、异尺寸按行最近邻或双线性重采样
// 入参: ctx 取消上下文, dst 目标字节切片（长度不少于目标宽）, y 输出行坐标, inverted 是否反相遮罩
// 返回: error 解码或取消错误
func (s *imageResample) WriteAlphaRow8(ctx context.Context, dst []byte, y int, inverted bool) error {
	dstW := s.bounds.Dx()
	if dstW <= 0 || len(dst) < dstW {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	out := dst[:dstW]
	if y < s.bounds.Min.Y || y >= s.bounds.Max.Y {
		if inverted {
			for i := range out {
				out[i] = 255
			}
		} else {
			clear(out)
		}
		return nil
	}
	b := s.source.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if b == s.bounds {
		if err := readGraySourceRow8(ctx, s.source, out, y); err != nil {
			return err
		}
		if inverted {
			for i, v := range out {
				out[i] = ^v
			}
		}
		return nil
	}
	syF := (float64(y-s.bounds.Min.Y)+.5)*float64(srcH)/float64(s.bounds.Dy()) - .5
	var stackA, stackB [2048]byte
	var row0 []byte
	if srcW <= len(stackA) {
		row0 = stackA[:srcW]
	} else {
		row0 = make([]byte, srcW)
	}
	scaleX := float64(srcW) / float64(dstW)
	if !s.interpolate {
		sy := b.Min.Y + min(srcH-1, max(0, int(math.Floor(syF+.5))))
		if err := readGraySourceRow8(ctx, s.source, row0, sy); err != nil {
			return err
		}
		if inverted {
			for x := range dstW {
				sx := min(srcW-1, max(0, int(math.Floor((float64(x)+.5)*scaleX))))
				out[x] = ^row0[sx]
			}
		} else {
			for x := range dstW {
				sx := min(srcW-1, max(0, int(math.Floor((float64(x)+.5)*scaleX))))
				out[x] = row0[sx]
			}
		}
		return nil
	}
	y0 := int(math.Floor(syF))
	fy := syF - float64(y0)
	sy0 := b.Min.Y + min(srcH-1, max(0, y0))
	sy1 := b.Min.Y + min(srcH-1, max(0, y0+1))
	if err := readGraySourceRow8(ctx, s.source, row0, sy0); err != nil {
		return err
	}
	var row1 []byte
	if sy1 == sy0 {
		row1 = row0
	} else {
		if srcW <= len(stackB) {
			row1 = stackB[:srcW]
		} else {
			row1 = make([]byte, srcW)
		}
		if err := readGraySourceRow8(ctx, s.source, row1, sy1); err != nil {
			return err
		}
	}
	wy0, wy1 := 1-fy, fy
	for x := range dstW {
		sxF := (float64(x)+.5)*scaleX - .5
		x0 := int(math.Floor(sxF))
		fx := sxF - float64(x0)
		lx := min(srcW-1, max(0, x0))
		rx := min(srcW-1, max(0, x0+1))
		wx0, wx1 := 1-fx, fx
		v := float64(row0[lx])*wx0*wy0 + float64(row0[rx])*wx1*wy0 + float64(row1[lx])*wx0*wy1 + float64(row1[rx])*wx1*wy1
		a := uint8(v + 0.5)
		if inverted {
			a = ^a
		}
		out[x] = a
	}
	return nil
}

// readSourceRow 按底层源图像具体类型整行提取8位1/3/4通道紧凑字节
// 入参: ctx 取消上下文, dst 目标源行缓冲, sy 源行绝对纵坐标
// 返回: error 读取或取消错误
func (rr *imageResampleRowReader) readSourceRow(ctx context.Context, dst []byte, sy int) error {
	b := rr.srcBounds
	w := rr.srcW
	switch rr.channels {
	case 1:
		if s, ok := rr.rawSource.(*jpxSampleImage); ok {
			if okRead, err := s.readRowPacked8(ctx, dst[:w], sy, false, &rr.jpxScratch); err != nil {
				return err
			} else if okRead {
				return nil
			}
		}
		return readGraySourceRow8(ctx, rr.rawSource, dst[:w], sy)
	case 3:
		out := dst[:w*3]
		switch s := rr.rawSource.(type) {
		case *packedRGB8Image:
			off := (sy - b.Min.Y) * s.stride
			copy(out, s.data[off:off+w*3])
		case *image.NRGBA:
			row := s.Pix[s.PixOffset(b.Min.X, sy):]
			for x := range w {
				si, di := x*4, x*3
				out[di], out[di+1], out[di+2] = row[si], row[si+1], row[si+2]
			}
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
				r, g, bl := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
				di := x * 3
				out[di], out[di+1], out[di+2] = r, g, bl
			}
		case *jpxSampleImage:
			okRead, err := s.readRowPacked8(ctx, out, sy, false, &rr.jpxScratch)
			if err != nil {
				return err
			}
			if !okRead {
				for x := range w {
					sp := s.NRGBA64At(b.Min.X+x, sy)
					di := x * 3
					out[di], out[di+1], out[di+2] = uint8(sp.R>>8), uint8(sp.G>>8), uint8(sp.B>>8)
				}
			}
		}
		return nil
	case 4:
		out := dst[:w*4]
		switch s := rr.rawSource.(type) {
		case *image.CMYK:
			off := s.PixOffset(b.Min.X, sy)
			copy(out, s.Pix[off:off+w*4])
		case *packedCMYKImage:
			off := (sy - b.Min.Y) * s.stride
			src := s.data[off : off+w*4]
			if s.inverted {
				for idx := range out {
					out[idx] = ^src[idx]
				}
			} else {
				copy(out, src)
			}
		case *jpxSampleImage:
			okRead, err := s.readRowPacked8(ctx, out, sy, false, &rr.jpxScratch)
			if err != nil {
				return err
			}
			if !okRead {
				for x := range w {
					p := s.pixel(b.Min.X+x, sy)
					di := x * 4
					out[di], out[di+1], out[di+2], out[di+3] = uint8(p.values[0]>>8), uint8(p.values[1]>>8), uint8(p.values[2]>>8), uint8(p.values[3]>>8)
				}
			}
		}
		return nil
	}
	return nil
}

// readRow 输出重采样后的第y行8位紧凑像素，原生连续源零拷贝直读行切片，其余源滚动缓存消除重复解码
// 入参: ctx 取消上下文, dst 目标输出行切片, y 输出行绝对纵坐标
// 返回: error 读取或取消错误
func (rr *imageResampleRowReader) readRow(ctx context.Context, dst []byte, y int) error {
	if rr.srcBounds == rr.resample.bounds {
		return rr.readSourceRow(ctx, dst, y)
	}
	b := rr.srcBounds
	syF := (float64(y-rr.resample.bounds.Min.Y)+.5)*float64(rr.srcH)/float64(rr.dstH) - .5
	if !rr.resample.interpolate {
		sy := b.Min.Y + min(rr.srcH-1, max(0, int(math.Floor(syF+.5))))
		var r0 []byte
		if rr.directPix != nil {
			off := rr.directBase + (sy-b.Min.Y)*rr.directStep
			r0 = rr.directPix[off : off+rr.srcW*rr.channels]
		} else {
			if !rr.valid[0] || rr.rowY[0] != sy {
				if err := rr.readSourceRow(ctx, rr.rows[0], sy); err != nil {
					return err
				}
				rr.rowY[0] = sy
				rr.valid[0] = true
			}
			r0 = rr.rows[0]
		}
		xNear := rr.xNear
		switch rr.channels {
		case 1:
			out := dst[:rr.dstW]
			for x, off := range xNear {
				out[x] = r0[off]
			}
		case 3:
			out := dst[:rr.dstW*3]
			for x, off := range xNear {
				di := x * 3
				out[di], out[di+1], out[di+2] = r0[off], r0[off+1], r0[off+2]
			}
		case 4:
			out := dst[:rr.dstW*4]
			for x, off := range xNear {
				di := x * 4
				binary.LittleEndian.PutUint32(out[di:], binary.LittleEndian.Uint32(r0[off:]))
			}
		}
		return nil
	}
	y0 := int(math.Floor(syF))
	wy := uint32(math.Round((syF - float64(y0)) * 32768))
	wy0 := 32768 - wy
	sy0 := b.Min.Y + min(rr.srcH-1, max(0, y0))
	sy1 := b.Min.Y + min(rr.srcH-1, max(0, y0+1))
	var r0, r1 []byte
	if rr.directPix != nil {
		rowBytes := rr.srcW * rr.channels
		off0 := rr.directBase + (sy0-b.Min.Y)*rr.directStep
		r0 = rr.directPix[off0 : off0+rowBytes]
		if sy1 == sy0 || wy == 0 {
			r1 = r0
		} else {
			off1 := rr.directBase + (sy1-b.Min.Y)*rr.directStep
			r1 = rr.directPix[off1 : off1+rowBytes]
		}
	} else {
		if rr.valid[1] && rr.rowY[1] == sy0 {
			rr.rows[0], rr.rows[1] = rr.rows[1], rr.rows[0]
			rr.rowY[0], rr.rowY[1] = rr.rowY[1], rr.rowY[0]
			rr.valid[0], rr.valid[1] = rr.valid[1], rr.valid[0]
		}
		if !rr.valid[0] || rr.rowY[0] != sy0 {
			if err := rr.readSourceRow(ctx, rr.rows[0], sy0); err != nil {
				return err
			}
			rr.rowY[0] = sy0
			rr.valid[0] = true
		}
		r0 = rr.rows[0]
		if sy1 == sy0 || wy == 0 {
			r1 = r0
		} else {
			if !rr.valid[1] || rr.rowY[1] != sy1 {
				if err := rr.readSourceRow(ctx, rr.rows[1], sy1); err != nil {
					return err
				}
				rr.rowY[1] = sy1
				rr.valid[1] = true
			}
			r1 = rr.rows[1]
		}
	}
	taps := rr.xTaps
	sameRow := sy1 == sy0 || wy == 0
	wy0u := uint64(wy0)
	wyu := uint64(wy)
	switch rr.channels {
	case 1:
		out := dst[:rr.dstW]
		if sameRow {
			for x, tap := range taps {
				out[x] = byte((uint32(r0[tap.left])*tap.wx0 + uint32(r0[tap.right])*tap.wx + (1 << 14)) >> 15)
			}
			return nil
		}
		for x, tap := range taps {
			top := uint32(r0[tap.left])*tap.wx0 + uint32(r0[tap.right])*tap.wx
			bot := uint32(r1[tap.left])*tap.wx0 + uint32(r1[tap.right])*tap.wx
			out[x] = byte((uint64(top)*wy0u + uint64(bot)*wyu + (1 << 29)) >> 30)
		}
	case 3:
		out := dst[:rr.dstW*3]
		if sameRow {
			for x, tap := range taps {
				l, r, wx0, wx := tap.left, tap.right, tap.wx0, tap.wx
				di := x * 3
				out[di] = byte((uint32(r0[l])*wx0 + uint32(r0[r])*wx + (1 << 14)) >> 15)
				out[di+1] = byte((uint32(r0[l+1])*wx0 + uint32(r0[r+1])*wx + (1 << 14)) >> 15)
				out[di+2] = byte((uint32(r0[l+2])*wx0 + uint32(r0[r+2])*wx + (1 << 14)) >> 15)
			}
			return nil
		}
		for x, tap := range taps {
			l, r, wx0, wx := tap.left, tap.right, tap.wx0, tap.wx
			di := x * 3
			t0 := uint32(r0[l])*wx0 + uint32(r0[r])*wx
			b0 := uint32(r1[l])*wx0 + uint32(r1[r])*wx
			out[di] = byte((uint64(t0)*wy0u + uint64(b0)*wyu + (1 << 29)) >> 30)
			t1 := uint32(r0[l+1])*wx0 + uint32(r0[r+1])*wx
			b1 := uint32(r1[l+1])*wx0 + uint32(r1[r+1])*wx
			out[di+1] = byte((uint64(t1)*wy0u + uint64(b1)*wyu + (1 << 29)) >> 30)
			t2 := uint32(r0[l+2])*wx0 + uint32(r0[r+2])*wx
			b2 := uint32(r1[l+2])*wx0 + uint32(r1[r+2])*wx
			out[di+2] = byte((uint64(t2)*wy0u + uint64(b2)*wyu + (1 << 29)) >> 30)
		}
	case 4:
		out := dst[:rr.dstW*4]
		if sameRow {
			for x, tap := range taps {
				l, r, wx0, wx := tap.left, tap.right, tap.wx0, tap.wx
				di := x * 4
				out[di] = byte((uint32(r0[l])*wx0 + uint32(r0[r])*wx + (1 << 14)) >> 15)
				out[di+1] = byte((uint32(r0[l+1])*wx0 + uint32(r0[r+1])*wx + (1 << 14)) >> 15)
				out[di+2] = byte((uint32(r0[l+2])*wx0 + uint32(r0[r+2])*wx + (1 << 14)) >> 15)
				out[di+3] = byte((uint32(r0[l+3])*wx0 + uint32(r0[r+3])*wx + (1 << 14)) >> 15)
			}
			return nil
		}
		for x, tap := range taps {
			l, r, wx0, wx := tap.left, tap.right, tap.wx0, tap.wx
			di := x * 4
			t0 := uint32(r0[l])*wx0 + uint32(r0[r])*wx
			b0 := uint32(r1[l])*wx0 + uint32(r1[r])*wx
			out[di] = byte((uint64(t0)*wy0u + uint64(b0)*wyu + (1 << 29)) >> 30)
			t1 := uint32(r0[l+1])*wx0 + uint32(r0[r+1])*wx
			b1 := uint32(r1[l+1])*wx0 + uint32(r1[r+1])*wx
			out[di+1] = byte((uint64(t1)*wy0u + uint64(b1)*wyu + (1 << 29)) >> 30)
			t2 := uint32(r0[l+2])*wx0 + uint32(r0[r+2])*wx
			b2 := uint32(r1[l+2])*wx0 + uint32(r1[r+2])*wx
			out[di+2] = byte((uint64(t2)*wy0u + uint64(b2)*wyu + (1 << 29)) >> 30)
			t3 := uint32(r0[l+3])*wx0 + uint32(r0[r+3])*wx
			b3 := uint32(r1[l+3])*wx0 + uint32(r1[r+3])*wx
			out[di+3] = byte((uint64(t3)*wy0u + uint64(b3)*wyu + (1 << 29)) >> 30)
		}
	}
	return nil
}
