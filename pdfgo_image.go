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
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"image"
	"image/color"
	"io"
	"maps"
	"math"
	"math/bits"
	"os"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/jbig2"
	baseimage "github.com/xiaoqidun/pdfgo/internal/base/image"
)

// jbig2GlobalsCacheBudget 限制JBIG2全局字典共享缓存的总字节上限
const jbig2GlobalsCacheBudget int64 = 32 << 20

// fastColor8ScratchPool 跨调用复用8位快速色彩解码行工作缓冲
var fastColor8ScratchPool sync.Pool

// jbig2FileHeader 为顺序组织且页数未知的JBIG2文件头
var jbig2FileHeader = []byte{0x97, 0x4a, 0x42, 0x32, 0x0d, 0x0a, 0x1a, 0x0a, 3}

// unpremul8Recip 保存1至254的8位预乘反算定点倒数ceil(65535*2^16/a)，与16位反预乘取高8位逐值相等
var unpremul8Recip [256]uint32

// matteInvAlphaQ32 保存1至255的Matte反预乘Q32定点倒数round(255*2^32/a)
var matteInvAlphaQ32 [256]uint64

// Image 保存图像有效属性及原始数据流，颜色空间和遮罩使用PDF对象，Intent为空时继承绘图状态或回退相对色度
// Warning非空时恢复尺寸、Decode、遮罩及封装差异并报告，ReadImage返回时默认为nil且不自动继承ReaderOptions.Warning
// Workers限制图像内部解码并发度，非正值沿用Reader配置或自动选择
type Image struct {
	Width               int
	Height              int
	BitsPerComponent    int
	ColorSpace          Object
	Intent              Name
	Decode              Array
	ImageMask           bool
	Interpolate         bool
	Mask                Object
	SoftMask            Object
	Stream              *Stream
	Warning             func(Diagnostic)
	Workers             int
	reader              *Reader
	effectiveColorSpace bool
	jpxSlot             *jpxDecoderSlot
	jxlSlot             *jxlDecoderSlot
	resKey              *imageResourceKeySlot
}

// imageResourceKeySlot 并发安全持有单次惰性计算的图像资源指纹快照
type imageResourceKeySlot struct {
	entry atomic.Pointer[imageResourceKeyEntry]
}

// imageResourceKeyEntry 保存ResourceKey结果及对应字段快照以在值拷贝改字段时准确失效
type imageResourceKeyEntry struct {
	key                 string
	stream              *Stream
	streamRef           Reference
	dataPtr             *byte
	dataLen             int
	width               int
	height              int
	bitsPerComponent    int
	imageMask           bool
	interpolate         bool
	effectiveColorSpace bool
	intent              Name
	colorSpaceKind      uint8
	colorSpaceName      Name
	colorSpaceRef       Reference
	colorSpaceArrPtr    *Object
	colorSpaceArrLen    int
	decodePtr           *Object
	decodeLen           int
	softMaskKind        uint8
	softMaskRef         Reference
	maskKind            uint8
	maskRef             Reference
	maskArrPtr          *Object
	maskArrLen          int
}

// ImageRawEncodingInfo 描述图像流的原始滤镜链、编码参数、色彩空间及原始流长度摘要
type ImageRawEncodingInfo struct {
	Filters            []Name
	TerminalFilter     Name
	IsJPEG             bool
	IsJPX              bool
	IsCCITT            bool
	IsJBIG2            bool
	IsSingleFlate      bool
	Predictor          int
	Colors             int
	BitsPerComponent   int
	Columns            int
	CCITTK             int
	BlackIs1           bool
	DefaultDecode      bool
	InvertedCMYKDecode bool
	ColorSpaceName     Name
	ICCProfile         []byte
	RawStreamBytes     int64
}

// jbig2GlobalsEntry 保存单个JBIG2全局字典缓存项及其LRU链表节点
type jbig2GlobalsEntry struct {
	ref    Reference
	raw    []byte
	parsed *jbig2.Globals
	size   int64
	prev   *jbig2GlobalsEntry
	next   *jbig2GlobalsEntry
}

// jbig2GlobalsCache 按字节预算LRU缓存按对象引用共享的JBIG2全局字典原文及已解析状态
type jbig2GlobalsCache struct {
	mu      sync.Mutex
	entries map[Reference]*jbig2GlobalsEntry
	head    *jbig2GlobalsEntry
	tail    *jbig2GlobalsEntry
	used    int64
	budget  int64
}

// deviceSampleImage 按需组合设备色或索引色样本与遮罩，不重复展开像素缓冲
type deviceSampleImage struct {
	source    image.Image
	mask      *imageResample
	inverted  bool
	palette   *imagePalette
	maximum   float64
	byteExact bool
	embedded  bool
}

// imagePalette 保存索引色的原始分量和显示颜色
type imagePalette struct {
	space     *ColorSpace
	process   *ProcessColorants
	colorants *ColorantSpace
	values    [][4]float64
	tints     [][]float64
	colors    []color.NRGBA64
}

// imageResample 在统一图像坐标中采样，不缩减任一轴的原始采样数
type imageResample struct {
	source      image.Image
	bounds      image.Rectangle
	interpolate bool
}

// cmykSample 保存未经过色彩管理的十六位四色分量
type cmykSample [4]uint16

// packedCMYKImage 保留逐行对齐的四色样本，按需无损展开分量并支持融合反相读取
type packedCMYKImage struct {
	data          []byte
	rect          image.Rectangle
	stride, depth int
	inverted      bool
}

// packedRGB8Image 零拷贝保留逐行紧凑8位3通道RGB样本，供色彩转换行快路径直接消费而免除3到4字节预展开
type packedRGB8Image struct {
	data   []byte
	rect   image.Rectangle
	stride int
}

// fastColor8Scratch 复用decodeImageRowsOwned与decodeImageRowsFastColor8的临时行及缩放工作缓冲，消除逐图解码堆分配
type fastColor8Scratch struct {
	alphaBuf    []byte
	alphaRow    []byte
	keyBuf      []byte
	rowBuf      []byte
	rgbBuf      []byte
	jpxBuf      []byte
	jpxExtra    []byte
	unpremulBuf []byte
	streamRow   []byte
	xStarts     []int
	scaleAcc    [][4]uint64
	jpxScratch  jpxRowScratch
}

// sampleLease 托管图像解码期间借用的池化解压流缓冲、gfxgo像素表面与CMYK图像句柄
type sampleLease struct {
	buf    *streamBuffer
	surf   *gfxgo.Surface
	cmyk   *gfxgo.CMYKImage
	opaque bool
}

// packedGrayImage 保留低位深灰度或索引样本的逐行紧凑布局
type packedGrayImage struct {
	data   []byte
	rect   image.Rectangle
	stride int
	depth  int
}

// emptySampleImage 保留None图像的声明边界，不分配无效颜色样本
type emptySampleImage struct {
	rect image.Rectangle
}

// maskOpaqueProbe 在解码遮罩图像时单遍合并全不透明状态探测
type maskOpaqueProbe struct {
	inverted bool
	known    bool
	opaque   bool
}

// targetDirectSources 聚合ImageComponents恒等直出快路径的源图像与遮罩视图
type targetDirectSources struct {
	samples     image.Image
	nrgba       *image.NRGBA
	rgba        *image.RGBA
	gray        *image.Gray
	packedRGB   *packedRGB8Image
	ycbcr       *image.YCbCr
	ycbcrShift  uint
	nrgba64     *image.NRGBA64
	gray16      *image.Gray16
	packedGray  *packedGrayImage
	cmyk        *image.CMYK
	packedCMYK  *packedCMYKImage
	packedCMYKA *packedCMYKAImage
	mask        *imageResample
	mask8       bool
	inverted    bool
	embedded    bool
	rgbaOpaque  bool
	directMem   bool
	components  int
	w           int
}

// matteFixed8 预计算8位Matte反预乘所需的Q24定点参数，配合Q32倒数表与64位整数乘法消除逐像素浮点除法与舍入
type matteFixed8 struct {
	components int
	hasDecode  bool
	useFloat   bool
	matteClamp [4]uint8
	loByte     [4]uint8
	hiByte     [4]uint8
	mQ24       [4]int64
	loQ24      [4]int64
	hiQ24      [4]int64
	decodeByte [4][256]uint8
	decodeQ24  [4][256]int64
	matte      []float64
	limits     []float64
	decodeF    *[4][256]float64
}

// init 预计算8位反预乘与Matte定点倒数查找表
func init() {
	for a := 1; a < 255; a++ {
		unpremul8Recip[a] = uint32((uint64(65535)<<16 + uint64(a) - 1) / uint64(a))
	}
	for a := 1; a <= 255; a++ {
		matteInvAlphaQ32[a] = (uint64(255)<<32 + uint64(a)/2) / uint64(a)
	}
}

// acquireFastColor8Scratch 从对象池获取8位色彩解码临时行工作区
// 返回: *fastColor8Scratch 复用行工作区
func acquireFastColor8Scratch() *fastColor8Scratch {
	if v := fastColor8ScratchPool.Get(); v != nil {
		return v.(*fastColor8Scratch)
	}
	return &fastColor8Scratch{}
}

// releaseFastColor8Scratch 裁剪超限切片后将8位色彩解码行工作区归还对象池
// 入参: s 待归还工作区
func releaseFastColor8Scratch(s *fastColor8Scratch) {
	if s == nil {
		return
	}
	const maxKeep = 256 << 10
	if cap(s.alphaBuf) > maxKeep {
		s.alphaBuf = nil
	}
	if cap(s.alphaRow) > maxKeep {
		s.alphaRow = nil
	}
	if cap(s.keyBuf) > maxKeep {
		s.keyBuf = nil
	}
	if cap(s.rowBuf) > maxKeep {
		s.rowBuf = nil
	}
	if cap(s.rgbBuf) > maxKeep {
		s.rgbBuf = nil
	}
	if cap(s.jpxBuf) > maxKeep {
		s.jpxBuf = nil
	}
	if cap(s.jpxExtra) > maxKeep {
		s.jpxExtra = nil
	}
	if cap(s.unpremulBuf) > maxKeep {
		s.unpremulBuf = nil
	}
	if cap(s.streamRow) > maxKeep {
		s.streamRow = nil
	}
	if cap(s.xStarts)*8 > maxKeep {
		s.xStarts = nil
	}
	if cap(s.scaleAcc)*32 > maxKeep {
		s.scaleAcc = nil
	}
	s.jpxScratch.reset(maxKeep)
	fastColor8ScratchPool.Put(s)
}

// deviceModelName 按分量数返回标准设备色彩空间名称，消除临时map分配
// 入参: components 颜色分量数
// 返回: Name 设备色名称
func deviceModelName(components int) Name {
	switch components {
	case 1:
		return "DeviceGray"
	case 3:
		return "DeviceRGB"
	case 4:
		return "DeviceCMYK"
	default:
		return ""
	}
}

// imageDecodeWorkers 计算单幅图像像素行转换可使用的并发工作协程数，Fork工作视图固定为1避免过度订阅
// 入参: ctx 取消上下文, img 目标图像
// 返回: int 生效并发度
func imageDecodeWorkers(ctx context.Context, img *Image) int {
	if img != nil {
		if img.Workers > 0 {
			return img.Workers
		}
		if img.reader != nil && img.reader.decodeWorkers > 0 {
			return img.reader.decodeWorkers
		}
	}
	if w := innerWorkersFromContext(ctx); w > 0 {
		return w
	}
	return max(1, runtime.GOMAXPROCS(0))
}

// growIntScratch 按需扩容复用int切片并返回精确长度视图
// 入参: buf 指向可复用切片的指针, n 目标长度
// 返回: []int 长度为n的切片
func growIntScratch(buf *[]int, n int) []int {
	if cap(*buf) < n {
		*buf = make([]int, n)
	}
	return (*buf)[:n]
}

// growScaleAccScratch 按需扩容并清零复用缩放累加切片
// 入参: buf 指向可复用累加切片的指针, n 目标宽度
// 返回: [][4]uint64 清零后的累加切片
func growScaleAccScratch(buf *[][4]uint64, n int) [][4]uint64 {
	if cap(*buf) < n {
		*buf = make([][4]uint64, n)
		return *buf
	}
	out := (*buf)[:n]
	clear(out)
	return out
}

// fillDownsampleBounds 将按比例下采样的水平像素边界写入已分配切片
// 入参: src 源宽度, dst 目标宽度, out 长度至少为dst+1的目标切片
// 返回: []int 长度为dst+1的边界切片
func fillDownsampleBounds(src, dst int, out []int) []int {
	out = out[:dst+1]
	for i := 0; i <= dst; i++ {
		out[i] = int(int64(i) * int64(src) / int64(dst))
	}
	return out
}

// growScratchSlice 按需扩容复用字节切片并返回精确长度视图
// 入参: buf 指向可复用切片的指针, n 目标长度
// 返回: []byte 长度为n的切片
func growScratchSlice(buf *[]byte, n int) []byte {
	if cap(*buf) < n {
		*buf = make([]byte, n)
	}
	return (*buf)[:n]
}

// newJBIG2GlobalsCache 创建带字节预算LRU的JBIG2全局字典共享缓存
// 返回: *jbig2GlobalsCache 缓存实例
func newJBIG2GlobalsCache() *jbig2GlobalsCache {
	return newJBIG2GlobalsCacheWithBudget(jbig2GlobalsCacheBudget)
}

// newJBIG2GlobalsCacheWithBudget 按指定字节预算创建JBIG2全局字典LRU缓存
// 入参: budget 字节上限，非正数使用默认预算
// 返回: *jbig2GlobalsCache 缓存实例
func newJBIG2GlobalsCacheWithBudget(budget int64) *jbig2GlobalsCache {
	if budget <= 0 {
		budget = jbig2GlobalsCacheBudget
	}
	return &jbig2GlobalsCache{entries: make(map[Reference]*jbig2GlobalsEntry), budget: budget}
}

// jbig2SinglePageContext 仅解析段头验证完整单页边界，不为后续页面分配像素
// 入参: ctx 取消上下文, data 顺序组织的文件或嵌入段数据
// 返回: error 不完整段、多页、未知段长度或取消错误
func jbig2SinglePageContext(ctx context.Context, data []byte) error {
	if bytes.HasPrefix(data, jbig2FileHeader[:8]) {
		if len(data) < 9 || data[8]&1 == 0 {
			return fmt.Errorf("JBIG2 dimension recovery requires sequential segments")
		}
		offset := 9
		if data[8]&2 == 0 {
			offset = 13
		}
		if len(data) < offset {
			return io.ErrUnexpectedEOF
		}
		data = data[offset:]
	}
	pages := 0
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		segment := jbig2.NewSegment()
		parser := jbig2.NewDocument(data, nil, false, false)
		if parser.ParseSegmentHeader(segment) != jbig2.ResultSuccess || segment.DataLength == ^uint32(0) {
			return fmt.Errorf("JBIG2 dimension recovery requires complete explicit segment lengths")
		}
		end := uint64(segment.DataOffset) + uint64(segment.DataLength)
		if end == 0 || end > uint64(len(data)) {
			return io.ErrUnexpectedEOF
		}
		if segment.Flags.Type == 48 {
			pages++
			if pages > 1 {
				return fmt.Errorf("JBIG2 dimension recovery requires a complete single page")
			}
		}
		if segment.Flags.Type == 51 && end != uint64(len(data)) {
			return fmt.Errorf("JBIG2 has data after the end-of-file segment")
		}
		data = data[int(end):]
	}
	if pages != 1 {
		return fmt.Errorf("JBIG2 dimension recovery requires one coded page")
	}
	return ctx.Err()
}

// imageMaskOpaque 判断图像遮罩是否全部不透明，使用字节块与位块快路径避免逐像素虚调用
// 入参: ctx 取消上下文, source 遮罩图像, inverted 是否反相遮罩
// 返回: bool 是否全不透明, error 取消错误
func imageMaskOpaque(ctx context.Context, source image.Image, inverted bool) (bool, error) {
	if ds, ok := source.(*deviceSampleImage); ok && ds.mask == nil && ds.palette == nil && !ds.embedded {
		source = ds.source
	}
	bounds := source.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return true, ctx.Err()
	}
	var pix []byte
	var stride, rowBytes int
	switch src := source.(type) {
	case *image.Gray:
		pix, stride, rowBytes = src.Pix[src.PixOffset(bounds.Min.X, bounds.Min.Y):], src.Stride, w
	case *image.Gray16:
		pix, stride, rowBytes = src.Pix[src.PixOffset(bounds.Min.X, bounds.Min.Y):], src.Stride, w*2
	case *packedGrayImage:
		if src.depth == 1 {
			wantByte := byte(0xFF)
			if inverted {
				wantByte = 0x00
			}
			return packed1MaskAllByte(ctx, src, wantByte)
		}
		if src.depth == 2 || src.depth == 4 {
			wantByte := byte(0xFF)
			if inverted {
				wantByte = 0x00
			}
			return packedSubByteMaskAll(ctx, src, wantByte)
		}
	case *mappedGrayImage:
		if src.source != nil && src.source.depth == 1 {
			want16 := uint16(65535)
			if inverted {
				want16 = 0
			}
			m0, m1 := src.lookup[0] == want16, src.lookup[1] == want16
			if m0 && m1 {
				return true, ctx.Err()
			}
			if !m0 && !m1 {
				return false, ctx.Err()
			}
			wantByte := byte(0xFF)
			if m0 {
				wantByte = 0x00
			}
			return packed1MaskAllByte(ctx, src.source, wantByte)
		}
	}
	if pix != nil {
		want := uint8(255)
		want64 := ^uint64(0)
		if inverted {
			want = 0
			want64 = 0
		}
		for y := 0; y < h; y++ {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			row := pix[y*stride : y*stride+rowBytes]
			i := 0
			for ; i+8 <= rowBytes; i += 8 {
				if binary.LittleEndian.Uint64(row[i:i+8]) != want64 {
					return false, nil
				}
			}
			for ; i < rowBytes; i++ {
				if row[i] != want {
					return false, nil
				}
			}
		}
		return true, nil
	}
	want := uint16(65535)
	if inverted {
		want = 0
	}
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		if err := prepareImageRows(ctx, source, y, y+1); err != nil {
			return false, err
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if imageRGBA64At(source, x, y).R != want {
				return false, nil
			}
		}
	}
	return true, nil
}

// packed1MaskAllByte 按8字节块检查1位打包遮罩所有有效位是否全部等于目标字节模式
// 入参: ctx 取消上下文, src 1位打包灰度图, wantByte 0x00或0xFF目标字节
// 返回: bool 是否全匹配, error 取消错误
func packed1MaskAllByte(ctx context.Context, src *packedGrayImage, wantByte byte) (bool, error) {
	w, h := src.rect.Dx(), src.rect.Dy()
	fullBytes := w >> 3
	remBits := uint(w & 7)
	tailMask := byte(0xFF << (8 - remBits))
	wantTail := wantByte & tailMask
	want64 := uint64(0)
	if wantByte == 0xFF {
		want64 = ^uint64(0)
	}
	for y := 0; y < h; y++ {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		row := src.data[y*src.stride:]
		i := 0
		for ; i+8 <= fullBytes; i += 8 {
			if binary.LittleEndian.Uint64(row[i:i+8]) != want64 {
				return false, nil
			}
		}
		for ; i < fullBytes; i++ {
			if row[i] != wantByte {
				return false, nil
			}
		}
		if remBits != 0 && row[fullBytes]&tailMask != wantTail {
			return false, nil
		}
	}
	return true, nil
}

// packedSubByteMaskAll 按8字节块检查2位或4位打包遮罩所有有效样本是否全为极值
// 入参: ctx 取消上下文, src 打包灰度图, wantByte 0x00或0xFF目标字节
// 返回: bool 是否全匹配, error 取消错误
func packedSubByteMaskAll(ctx context.Context, src *packedGrayImage, wantByte byte) (bool, error) {
	w, h := src.rect.Dx(), src.rect.Dy()
	totalBits := w * src.depth
	fullBytes := totalBits >> 3
	remBits := uint(totalBits & 7)
	tailMask := byte(0xFF << (8 - remBits))
	wantTail := wantByte & tailMask
	want64 := uint64(0)
	if wantByte == 0xFF {
		want64 = ^uint64(0)
	}
	for y := 0; y < h; y++ {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		row := src.data[y*src.stride:]
		i := 0
		for ; i+8 <= fullBytes; i += 8 {
			if binary.LittleEndian.Uint64(row[i:i+8]) != want64 {
				return false, nil
			}
		}
		for ; i < fullBytes; i++ {
			if row[i] != wantByte {
				return false, nil
			}
		}
		if remBits != 0 && row[fullBytes]&tailMask != wantTail {
			return false, nil
		}
	}
	return true, nil
}

// imageSource8Bit 判断样本或遮罩是否为8位及以下精确位深来源，不扫描NRGBA像素透明度
// 入参: source 样本或遮罩图像
// 返回: bool 是否为8位及以下来源
func imageSource8Bit(source image.Image) bool {
	switch s := source.(type) {
	case *image.NRGBA, *image.RGBA, *image.Gray, *image.YCbCr, *image.CMYK, *packedRGB8Image:
		return true
	case *packedGrayImage:
		return s.depth <= 8
	case *packedCMYKImage:
		return s.depth <= 8
	case *mappedGrayImage:
		return s.byteExact
	case *rowGrayImage:
		return s.byteExact
	case *deviceSampleImage:
		return s.byteExact
	case *jpxSampleImage:
		for _, n := range s.channels {
			if s.precision(n) > 8 {
				return false
			}
		}
		if s.alpha >= 0 && s.precision(s.alpha) > 8 {
			return false
		}
		return true
	case *imageResample:
		return imageSource8Bit(s.source)
	default:
		return false
	}
}

// ycbcrToRGB8 内联定点整数YCbCr转RGB算法，与标准库color.YCbCrToRGB逐bit一致
// 入参: y 亮度分量, cb 蓝色差分量, cr 红色差分量
// 返回: uint8 红, uint8 绿, uint8 蓝
func ycbcrToRGB8(y, cb, cr uint8) (uint8, uint8, uint8) {
	yy1 := int32(y) * 0x10101
	cb1 := int32(cb) - 128
	cr1 := int32(cr) - 128
	r := yy1 + 91881*cr1
	if uint32(r)&0xff000000 == 0 {
		r >>= 16
	} else {
		r = ^(r >> 31)
	}
	g := yy1 - 22554*cb1 - 46802*cr1
	if uint32(g)&0xff000000 == 0 {
		g >>= 16
	} else {
		g = ^(g >> 31)
	}
	b := yy1 + 116130*cb1
	if uint32(b)&0xff000000 == 0 {
		b >>= 16
	} else {
		b = ^(b >> 31)
	}
	return uint8(r), uint8(g), uint8(b)
}

// imageByteExact 判断样本及重采样结果是否可由八位分量无损表达
// 入参: source 样本图像
// 返回: bool 是否可无损表达
func imageByteExact(source image.Image) bool {
	switch s := source.(type) {
	case *image.NRGBA:
		return s.Opaque()
	case *image.RGBA, *image.Gray, *image.YCbCr, *packedRGB8Image:
		return true
	case *packedGrayImage:
		return s.depth <= 8
	case *mappedGrayImage:
		return s.byteExact
	case *rowGrayImage:
		return s.byteExact
	case *deviceSampleImage:
		return s.byteExact
	case *jpxSampleImage:
		if s.ycc {
			return false
		}
		for _, n := range s.channels {
			bits := s.precision(n)
			if bits != 1 && bits != 2 && bits != 4 && bits != 8 {
				return false
			}
		}
		if s.alpha >= 0 {
			bits := s.precision(s.alpha)
			return bits == 1 || bits == 2 || bits == 4 || bits == 8
		}
		return true
	case *imageResample:
		return (!s.interpolate || s.source.Bounds() == s.bounds) && imageByteExact(s.source)
	default:
		return false
	}
}

// ccittImageReader 按图像尺寸和过滤器参数建立CCITT解码器
// 入参: source 编码数据流, width 图像宽度, height 图像高度, params 解码参数
// 返回: io.Reader 样本读取器, bool 是否需要块结束标记, error 参数错误
func ccittImageReader(source io.Reader, width, height int, params Dictionary) (io.Reader, bool, error) {
	return ccittImageReaderWithData(nil, source, nil, width, height, params)
}

// ccittImageReaderWithData 按内存切片或流建立CCITT解码器，内存切片路径启用uint64零拷贝位流缓冲
// 入参: ctx 取消上下文, source 编码数据流, data 可选编码字节切片, width 图像宽度, height 图像高度, params 解码参数
// 返回: io.Reader 样本读取器, bool 是否需要块结束标记, error 参数错误
func ccittImageReaderWithData(ctx context.Context, source io.Reader, data []byte, width, height int, params Dictionary) (io.Reader, bool, error) {
	k, err := integerDefault(params, "K", 0)
	if err != nil {
		return nil, false, err
	}
	columns, err := integerDefault(params, "Columns", 1728)
	if err != nil {
		return nil, false, err
	}
	if columns != int64(width) || columns <= 0 || height <= 0 {
		return nil, false, fmt.Errorf("CCITT dimensions differ from image dictionary")
	}
	rows, err := integerDefault(params, "Rows", 0)
	if err != nil || rows < 0 {
		return nil, false, fmt.Errorf("invalid CCITT Rows")
	}
	endOfBlock, align, invert, endOfLine := true, false, false, false
	for _, flag := range []struct {
		name  Name
		value *bool
	}{{"EndOfBlock", &endOfBlock}, {"EncodedByteAlign", &align}, {"BlackIs1", &invert}, {"EndOfLine", &endOfLine}} {
		if value := params[flag.name]; value != nil {
			boolean, ok := value.(Boolean)
			if !ok {
				return nil, false, fmt.Errorf("invalid CCITT %s", flag.name)
			}
			*flag.value = bool(boolean)
		}
	}
	if endOfLine && k < 0 {
		return nil, false, &UnsupportedError{Feature: "CCITT Group 4 end-of-line markers"}
	}
	damage := int64(0)
	if k >= 0 && endOfLine {
		damage, err = integerDefault(params, "DamagedRowsBeforeError", 0)
		if err != nil || damage < 0 || uint64(damage) > uint64(^uint(0)>>1) {
			return nil, false, fmt.Errorf("invalid CCITT DamagedRowsBeforeError")
		}
	}
	if !endOfBlock && rows != 0 {
		if uint64(rows) > uint64(^uint(0)>>1) {
			return nil, false, fmt.Errorf("invalid CCITT Rows")
		}
		height = int(rows)
	}
	return baseimage.NewFaxReader(baseimage.FaxConfig{
		Source:      source,
		Data:        data,
		Context:     ctx,
		Width:       width,
		Height:      height,
		K:           int(k),
		EndOfLine:   endOfLine,
		Align:       align,
		Invert:      invert,
		EndOfBlock:  endOfBlock,
		AllowDamage: int(damage),
		Unsupported: func(feature string) error { return &UnsupportedError{Feature: feature} },
	}), endOfBlock, nil
}

// imageNRGBASample 取得非预乘颜色，保留透明像素中仍有效的原始颜色分量
// 入参: pixel 样本颜色
// 返回: color.NRGBA64 非预乘颜色
func imageNRGBASample(pixel color.Color) color.NRGBA64 {
	if pixel == nil {
		return color.NRGBA64{}
	}
	switch c := pixel.(type) {
	case color.CMYK:
		sample := cmykSample{uint16(c.C) * 257, uint16(c.M) * 257, uint16(c.Y) * 257, uint16(c.K) * 257}
		r, g, b, a := sample.RGBA()
		return color.NRGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
	case jpxSample:
		if !c.cmyk {
			return color.NRGBA64{R: c.values[0], G: c.values[1], B: c.values[2], A: c.alpha}
		}
	case color.NRGBA:
		return color.NRGBA64{R: uint16(c.R) * 257, G: uint16(c.G) * 257, B: uint16(c.B) * 257, A: uint16(c.A) * 257}
	case color.NRGBA64:
		return c
	}
	return color.NRGBA64Model.Convert(pixel).(color.NRGBA64)
}

// imageCMYKSample 统一取得八位或十六位四色样本，保留黑色分量
// 入参: pixel 样本颜色
// 返回: cmykSample 四色分量, bool 是否为四色样本
func imageCMYKSample(pixel color.Color) (cmykSample, bool) {
	if sample, ok := pixel.(jpxSample); ok && sample.cmyk {
		return sample.values, true
	}
	switch c := pixel.(type) {
	case color.CMYK:
		return cmykSample{uint16(c.C) * 257, uint16(c.M) * 257, uint16(c.Y) * 257, uint16(c.K) * 257}, true
	case cmykSample:
		return c, true
	}
	return cmykSample{}, false
}

// imageCMYKAt 直接读取四色及重采样分量，保留原有最近邻和双线性舍入
// 入参: source 样本图像, x 横向坐标, y 纵向坐标
// 返回: cmykSample 四色分量, bool 是否为四色样本
func imageCMYKAt(source image.Image, x, y int) (cmykSample, bool) {
	switch s := source.(type) {
	case *image.CMYK:
		pixel := s.CMYKAt(x, y)
		return cmykSample{uint16(pixel.C) * 257, uint16(pixel.M) * 257, uint16(pixel.Y) * 257, uint16(pixel.K) * 257}, true
	case *packedCMYKImage:
		if !image.Pt(x, y).In(s.rect) {
			return cmykSample{}, false
		}
		return s.sample(x, y), true
	case *packedCMYKAImage:
		if !image.Pt(x, y).In(s.rect) {
			return cmykSample{}, false
		}
		return s.sample(x, y).values, true
	case *imageResample:
		b := s.source.Bounds()
		if b == s.bounds {
			return imageCMYKAt(s.source, x, y)
		}
		sx := (float64(x-s.bounds.Min.X)+.5)*float64(b.Dx())/float64(s.bounds.Dx()) - .5
		sy := (float64(y-s.bounds.Min.Y)+.5)*float64(b.Dy())/float64(s.bounds.Dy()) - .5
		if !s.interpolate {
			return imageCMYKAt(s.source, b.Min.X+min(b.Dx()-1, max(0, int(math.Floor(sx+.5)))), b.Min.Y+min(b.Dy()-1, max(0, int(math.Floor(sy+.5)))))
		}
		x0, y0 := int(math.Floor(sx)), int(math.Floor(sy))
		fx, fy := sx-float64(x0), sy-float64(y0)
		var values [4]float64
		for dy := 0; dy < 2; dy++ {
			for dx := 0; dx < 2; dx++ {
				pixel, ok := imageCMYKAt(s.source, b.Min.X+min(b.Dx()-1, max(0, x0+dx)), b.Min.Y+min(b.Dy()-1, max(0, y0+dy)))
				if !ok {
					return cmykSample{}, false
				}
				wx, wy := 1-fx, 1-fy
				if dx == 1 {
					wx = fx
				}
				if dy == 1 {
					wy = fy
				}
				for c, value := range pixel {
					values[c] += float64(value) * wx * wy
				}
			}
		}
		return cmykSample{uint16(math.Round(values[0])), uint16(math.Round(values[1])), uint16(math.Round(values[2])), uint16(math.Round(values[3]))}, true
	default:
		return imageCMYKSample(source.At(x, y))
	}
}

// normalizeDeviceColorSpace 将单元素设备颜色空间数组规约为对应名称
// 入参: space 颜色空间对象
// 返回: Object 规约后的颜色空间
func normalizeDeviceColorSpace(space Object) Object {
	if array, ok := space.(Array); ok && len(array) == 1 {
		if name, ok := array[0].(Name); ok && (name == "DeviceGray" || name == "DeviceRGB" || name == "DeviceCMYK") {
			return name
		}
	}
	return space
}

// imageSampleMaximum 返回给定分量位深的最大离散样本值，避免移位溢出
// 入参: bits 分量位深
// 返回: float64 最大样本值
func imageSampleMaximum(bits int) float64 {
	if bits <= 0 || bits > 38 {
		return 0
	}
	return float64((uint64(1) << uint(bits)) - 1)
}

// detachSampleLease 在样本图像逃逸出解码函数前解除对池化解码缓冲与表面句柄的归还依赖
// 入参: img 待返回的样本图像, lease 指向池化资源句柄的指针
func detachSampleLease(img image.Image, lease *sampleLease) {
	if lease == nil {
		return
	}
	if lease.buf != nil {
		detachSampleBuffer(img, &lease.buf)
	}
	if lease.surf != nil {
		lease.surf = nil
		lease.opaque = false
	}
	if lease.cmyk != nil {
		lease.cmyk = nil
	}
}

// detachSampleBuffer 在样本图像逃逸出decodeImageRows前解除对池化解码缓冲的借用依赖
// 入参: img 待返回的样本图像, sb 指向池化缓冲的指针
func detachSampleBuffer(img image.Image, sb **streamBuffer) {
	if sb == nil || *sb == nil {
		return
	}
	for {
		if rs, ok := img.(*imageResample); ok {
			img = rs.source
			continue
		}
		break
	}
	detachSlice := func(slice *[]byte) {
		if len(*slice) == 0 {
			return
		}
		if cap(*slice) <= len(*slice)+4096 {
			(*sb).data = nil
			*sb = nil
			return
		}
		owned := make([]byte, len(*slice))
		copy(owned, *slice)
		*slice = owned
	}
	switch s := img.(type) {
	case *image.Gray:
		detachSlice(&s.Pix)
	case *image.Gray16:
		detachSlice(&s.Pix)
	case *packedGrayImage:
		detachSlice(&s.data)
	case *packedCMYKImage:
		detachSlice(&s.data)
	case *packedRGB8Image:
		detachSlice(&s.data)
	case *packedDeviceNImage:
		detachSlice(&s.data)
	}
}

// unpremulRGBA8Pixel 使用定点倒数表将单个预乘8位RGBA像素还原为非预乘RGB，与16位反预乘取高8位精确一致
// 入参: r/g/b 预乘8位分量, a 8位透明度
// 返回: uint8/uint8/uint8 非预乘8位RGB分量
func unpremulRGBA8Pixel(r, g, b, a uint8) (uint8, uint8, uint8) {
	if a == 255 {
		return r, g, b
	}
	if a == 0 {
		return 0, 0, 0
	}
	inv := unpremul8Recip[a]
	var nr, ng, nb uint8
	if r >= a {
		nr = 255
	} else {
		nr = uint8((uint32(r) * inv) >> 24)
	}
	if g >= a {
		ng = 255
	} else {
		ng = uint8((uint32(g) * inv) >> 24)
	}
	if b >= a {
		nb = 255
	} else {
		nb = uint8((uint32(b) * inv) >> 24)
	}
	return nr, ng, nb
}

// unpremulRGBA8Row 将一行预乘RGBA8反预乘为NRGBA8，全不透明行零拷贝直接返回src
// 入参: dst 目标4字节NRGBA行缓冲（可与src重叠）, src 源4字节预乘RGBA行, w 像素宽度
// 返回: []byte 可直接送入SIMD行转换的非预乘NRGBA行切片
func unpremulRGBA8Row(dst, src []byte, w int) []byte {
	n := w * 4
	src = src[:n]
	i := 0
	for ; i+16 <= n; i += 16 {
		if src[i+3]&src[i+7]&src[i+11]&src[i+15] != 255 {
			break
		}
	}
	for ; i < n && src[i+3] == 255; i += 4 {
	}
	if i == n {
		return src
	}
	dst = dst[:n]
	copy(dst[:i], src[:i])
	for ; i < n; i += 4 {
		a := src[i+3]
		if a == 255 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = src[i], src[i+1], src[i+2], 255
			continue
		}
		if a == 0 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = 0, 0, 0, 0
			continue
		}
		inv := unpremul8Recip[a]
		r, g, b := src[i], src[i+1], src[i+2]
		if r >= a {
			dst[i] = 255
		} else {
			dst[i] = uint8((uint32(r) * inv) >> 24)
		}
		if g >= a {
			dst[i+1] = 255
		} else {
			dst[i+1] = uint8((uint32(g) * inv) >> 24)
		}
		if b >= a {
			dst[i+2] = 255
		} else {
			dst[i+2] = uint8((uint32(b) * inv) >> 24)
		}
		dst[i+3] = a
	}
	return dst
}

// accumulateScaledRow8 将一行8位NRGBA像素按水平桶累加并在垂直桶结束时写出缩放行
// 入参: out8 目标8位非预乘图像, rowBuf 单行4字节NRGBA源缓冲, xStarts 列区间起止表, scaleAcc 累加器切片, y 当前源行号, srcH 源高, scaleTarget 目标尺寸, scaleDY/scaleY0/scaleY1 垂直缩放游标
func accumulateScaledRow8(out8 *image.NRGBA, rowBuf []byte, xStarts []int, scaleAcc [][4]uint64, y, srcH int, scaleTarget image.Point, scaleDY, scaleY0, scaleY1 *int) {
	dstW := scaleTarget.X
	for dx := range dstW {
		x0, x1 := xStarts[dx], xStarts[dx+1]
		var sR, sG, sB, sA uint64
		for sx := x0; sx < x1; sx++ {
			off := sx * 4
			a := uint64(rowBuf[off+3])
			if a == 0 {
				continue
			}
			sR += uint64(rowBuf[off]) * a
			sG += uint64(rowBuf[off+1]) * a
			sB += uint64(rowBuf[off+2]) * a
			sA += a
		}
		scaleAcc[dx][0] += sR
		scaleAcc[dx][1] += sG
		scaleAcc[dx][2] += sB
		scaleAcc[dx][3] += sA
	}
	if y+1 == *scaleY1 {
		rowsCount := uint64(*scaleY1 - *scaleY0)
		outRow := out8.Pix[*scaleDY*out8.Stride:]
		for dx := range dstW {
			sumA := scaleAcc[dx][3]
			if sumA == 0 {
				continue
			}
			count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
			di := dx * 4
			outRow[di] = uint8((scaleAcc[dx][0] + sumA/2) / sumA)
			outRow[di+1] = uint8((scaleAcc[dx][1] + sumA/2) / sumA)
			outRow[di+2] = uint8((scaleAcc[dx][2] + sumA/2) / sumA)
			outRow[di+3] = uint8((sumA + count/2) / count)
		}
		*scaleDY++
		if *scaleDY < scaleTarget.Y {
			clear(scaleAcc)
			*scaleY0 = *scaleY1
			*scaleY1 = int(int64(*scaleDY+1) * int64(srcH) / int64(scaleTarget.Y))
		}
	}
}

// emitStreamRow8 将单行4字节NRGBA缓冲按目标透明布局写入流式PNG编码器
// 入参: ctx 取消上下文, streamEnc 流式PNG编码器, streamOpaque 是否3通道不透明, rowBuf 4字节NRGBA行, rgbBuf 可选3字节RGB复用行, w 像素宽度
// 返回: error 编码或写入错误
func emitStreamRow8(ctx context.Context, streamEnc *gfxgo.PNGStreamEncoder, streamOpaque bool, rowBuf, rgbBuf []byte, w int) error {
	if !streamOpaque {
		return streamEnc.WriteRGBARows(ctx, rowBuf, w*4, 1, false)
	}
	for x := range w {
		si, di := x*4, x*3
		rgbBuf[di], rgbBuf[di+1], rgbBuf[di+2] = rowBuf[si], rowBuf[si+1], rowBuf[si+2]
	}
	return streamEnc.WriteRGBRows(ctx, rgbBuf, w*3, 1)
}

// decodeImageRowsFastLUT1D8 为1通道8位及以下Indexed、CalGray、ICCBased灰度与Separation图像构建256项查表并按行直出NRGBA或流式PNG
// 入参: ctx 取消上下文, out8 目标8位非预乘图像, streamEnc 可选流式PNG编码器, streamOpaque 流式输出是否不透明RGB, samples 源样本, mask 可选遮罩, bounds 图像边界, inverted 遮罩反相, embedded 是否内嵌Alpha, bits 位深, maximum 最大离散值, ranges/limits Decode与钳位范围, keys 色键范围, palette/calibrated/profile/separation 色彩定义, intent 渲染意图, scaleTarget/xStarts/scaleAcc 可选缩放状态
// 返回: bool 是否命中快路径, error 解码或取消错误
func decodeImageRowsFastLUT1D8(ctx context.Context, out8 *image.NRGBA, streamEnc *gfxgo.PNGStreamEncoder, streamOpaque bool, samples image.Image, mask *imageResample, bounds image.Rectangle, inverted, embedded bool, bits int, maximum float64, ranges, limits, keys []float64, palette *imagePalette, calibrated *calRGBSpace, profile *iccColorSpace, separation *separationSpace, intent Name, scaleTarget image.Point, xStarts []int, scaleAcc [][4]uint64) (bool, error) {
	if embedded || bits <= 0 || bits > 8 {
		return false, nil
	}
	var srcGray *image.Gray
	var srcPacked *packedGrayImage
	var srcJPX *jpxSampleImage
	var srcResample *imageResampleRowReader
	switch s := samples.(type) {
	case *image.Gray:
		if s.Bounds() == bounds && bits == 8 {
			srcGray = s
		}
	case *packedGrayImage:
		if s.rect == bounds && s.depth == bits {
			srcPacked = s
		}
	case *jpxSampleImage:
		if s.bounds == bounds && !s.ycc && !s.cmyk && len(s.channels) == 1 && bits == 8 && s.precision(s.channels[0]) == 8 {
			srcJPX = s
		}
	case *imageResample:
		if s.bounds == bounds && bits == 8 && (!s.interpolate || (palette == nil && len(keys) == 0)) {
			srcResample = newImageResampleRowReader(s, 1, false)
		}
	}
	if srcGray == nil && srcPacked == nil && srcJPX == nil && srcResample == nil {
		return false, nil
	}
	maxVal := (1 << uint(bits)) - 1
	var lut [256][4]uint8
	var lut32 [256]uint32
	var iccGrayLUT *[256][3]uint8
	if profile != nil && len(keys) == 0 && ranges[0] == 0 && ranges[1] == 1 {
		iccGrayLUT, _ = profile.cachedGrayFastLUT(intent)
	}
	var calGrayLUT [256][3]uint8
	useCalGrayLUT := calibrated != nil && len(keys) == 0 && ranges[0] == 0 && ranges[1] == 1 && bits == 8
	if useCalGrayLUT {
		calGrayLUT = calibrated.grayLUT8()
	}
	normIntent := normalizeRenderingIntent(intent)
	for n := 0; n <= maxVal; n++ {
		raw16 := uint16(uint32(n) * 65535 / uint32(maxVal))
		v := float64(raw16) / 65535
		transparent := false
		if len(keys) != 0 {
			s := math.Round(v * maximum)
			transparent = s >= keys[0] && s <= keys[1]
		}
		mapped := functionValue(v, ranges[0], ranges[1])
		if palette == nil {
			mapped = max(limits[0], min(limits[1], mapped))
		}
		var r, g, b, a uint8
		a = 255
		switch {
		case palette != nil:
			idx := int(max(0.0, min(float64(len(palette.colors)-1), math.Round(mapped))))
			p := palette.colors[idx]
			r = uint8((uint32(p.R) + 128) / 257)
			g = uint8((uint32(p.G) + 128) / 257)
			b = uint8((uint32(p.B) + 128) / 257)
			a = uint8((uint32(p.A) + 128) / 257)
		case useCalGrayLUT:
			c := calGrayLUT[n]
			r, g, b = c[0], c[1], c[2]
		case calibrated != nil:
			p := calibrated.color(mapped, mapped, mapped)
			r = uint8((uint32(p.R) + 128) / 257)
			g = uint8((uint32(p.G) + 128) / 257)
			b = uint8((uint32(p.B) + 128) / 257)
		case iccGrayLUT != nil:
			idx := uint8(raw16 >> 8)
			c := iccGrayLUT[idx]
			r, g, b = c[0], c[1], c[2]
		case profile != nil:
			rgb, err := profile.color([]float64{mapped}, normIntent)
			if err != nil {
				return false, err
			}
			r = uint8(rgb[0]*255.0 + 0.5)
			g = uint8(rgb[1]*255.0 + 0.5)
			b = uint8(rgb[2]*255.0 + 0.5)
			if profile.alternate != nil && profile.alternate.invisible {
				a = 0
			}
		case separation != nil:
			paint, err := separation.alternatePaint(mapped, intent)
			if err != nil {
				return false, err
			}
			r = uint8(paint.RGB[0]*255.0 + 0.5)
			g = uint8(paint.RGB[1]*255.0 + 0.5)
			b = uint8(paint.RGB[2]*255.0 + 0.5)
			if separation.name == "None" || separation.none {
				a = 0
			}
		}
		if transparent {
			a = 0
		}
		lut[n] = [4]uint8{r, g, b, a}
		lut32[n] = uint32(r) | uint32(g)<<8 | uint32(b)<<16 | uint32(a)<<24
	}
	w, h := bounds.Dx(), bounds.Dy()
	var sc *fastColor8Scratch
	ensureScratch := func() *fastColor8Scratch {
		if sc == nil {
			sc = acquireFastColor8Scratch()
		}
		return sc
	}
	defer func() {
		if sc != nil {
			releaseFastColor8Scratch(sc)
		}
	}()
	var alphaBuf, rowBuf, rgbBuf, jpxRow []byte
	if mask != nil {
		alphaBuf = growScratchSlice(&ensureScratch().alphaBuf, w)
	}
	if srcJPX != nil || srcResample != nil {
		jpxRow = growScratchSlice(&ensureScratch().jpxBuf, w)
	}
	scaleDY, scaleY0, scaleY1 := 0, 0, 0
	if scaleAcc != nil {
		rowBuf = growScratchSlice(&ensureScratch().rowBuf, w*4)
		scaleY1 = int(int64(h) / int64(scaleTarget.Y))
	} else if streamEnc != nil {
		if streamOpaque {
			rgbBuf = growScratchSlice(&ensureScratch().rgbBuf, w*3)
		} else {
			rowBuf = growScratchSlice(&ensureScratch().rowBuf, w*4)
		}
	}
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if srcJPX != nil {
			if err := prepareImageRows(ctx, srcJPX, y, y+1); err != nil {
				return false, err
			}
			ok, jerr := srcJPX.readRowPacked8(ctx, jpxRow, bounds.Min.Y+y, false, &sc.jpxScratch)
			if jerr != nil {
				return false, jerr
			}
			if !ok {
				return false, nil
			}
		} else if srcResample != nil {
			if err := prepareImageRows(ctx, samples, y, y+1); err != nil {
				return false, err
			}
			if err := srcResample.readRow(ctx, jpxRow, bounds.Min.Y+y); err != nil {
				return false, err
			}
		}
		if mask != nil {
			if err := prepareImageRows(ctx, mask, y, y+1); err != nil {
				return false, err
			}
			if err := mask.WriteAlphaRow8(ctx, alphaBuf, y, inverted); err != nil {
				return false, err
			}
		}
		var sRow []byte
		if srcGray != nil {
			sRow = srcGray.Pix[srcGray.PixOffset(0, y) : srcGray.PixOffset(0, y)+w]
		} else if srcJPX != nil || srcResample != nil {
			sRow = jpxRow
		} else {
			sRow = srcPacked.data[y*srcPacked.stride:]
		}
		if streamEnc != nil && streamOpaque && mask == nil {
			if srcPacked == nil {
				for x := range w {
					c := lut[sRow[x]]
					off := x * 3
					rgbBuf[off], rgbBuf[off+1], rgbBuf[off+2] = c[0], c[1], c[2]
				}
			} else {
				for x := range w {
					c := lut[byte(packedSample(sRow, int64(x), bits))]
					off := x * 3
					rgbBuf[off], rgbBuf[off+1], rgbBuf[off+2] = c[0], c[1], c[2]
				}
			}
			if err := streamEnc.WriteRGBRows(ctx, rgbBuf, w*3, 1); err != nil {
				return false, err
			}
			continue
		}
		var outRow []byte
		if scaleAcc != nil || streamEnc != nil {
			outRow = rowBuf
		} else {
			outRow = out8.Pix[y*out8.Stride : y*out8.Stride+w*4]
		}
		if srcPacked == nil && mask == nil {
			if w > 0 {
				_ = sRow[w-1]
				_ = outRow[w*4-1]
				x, di := 0, 0
				for ; x+8 <= w; x, di = x+8, di+32 {
					binary.LittleEndian.PutUint64(outRow[di:], uint64(lut32[sRow[x]])|uint64(lut32[sRow[x+1]])<<32)
					binary.LittleEndian.PutUint64(outRow[di+8:], uint64(lut32[sRow[x+2]])|uint64(lut32[sRow[x+3]])<<32)
					binary.LittleEndian.PutUint64(outRow[di+16:], uint64(lut32[sRow[x+4]])|uint64(lut32[sRow[x+5]])<<32)
					binary.LittleEndian.PutUint64(outRow[di+24:], uint64(lut32[sRow[x+6]])|uint64(lut32[sRow[x+7]])<<32)
				}
				for ; x < w; x, di = x+1, di+4 {
					binary.LittleEndian.PutUint32(outRow[di:], lut32[sRow[x]])
				}
			}
		} else {
			for x := range w {
				var idx byte
				if srcPacked == nil {
					idx = sRow[x]
				} else {
					idx = byte(packedSample(sRow, int64(x), bits))
				}
				c := lut[idx]
				a := c[3]
				if mask != nil {
					ma := alphaBuf[x]
					if a == 255 {
						a = ma
					} else if ma != 255 {
						a = uint8((uint32(a)*uint32(ma) + 127) / 255)
					}
				}
				off := x * 4
				outRow[off], outRow[off+1], outRow[off+2], outRow[off+3] = c[0], c[1], c[2], a
			}
		}
		if streamEnc != nil {
			if err := streamEnc.WriteRGBARows(ctx, rowBuf, w*4, 1, false); err != nil {
				return false, err
			}
		} else if scaleAcc != nil {
			accumulateScaledRow8(out8, rowBuf, xStarts, scaleAcc, y, h, scaleTarget, &scaleDY, &scaleY0, &scaleY1)
		}
	}
	return true, nil
}

// targetDirectMaskParallelSafe 判断遮罩源是否为纯内存只读图像以允许行级并行读取
// 入参: mask 重采样遮罩
// 返回: bool 是否可安全并发按行读取
func targetDirectMaskParallelSafe(mask *imageResample) bool {
	if mask == nil {
		return true
	}
	switch mask.source.(type) {
	case *image.Gray, *image.NRGBA, *image.RGBA, *image.Gray16, *image.NRGBA64, *packedGrayImage, *mappedGrayImage:
		return true
	default:
		return false
	}
}

// readTargetDirectMask16 读取16位遮罩单像素透明度并应用反相标志
// 入参: mask 重采样遮罩, x 横向坐标, y 纵向坐标, inverted 是否反相
// 返回: uint16 16位透明度
func readTargetDirectMask16(mask *imageResample, x, y int, inverted bool) uint16 {
	a := imageRGBA64At(mask, x, y).R
	if inverted {
		return 65535 - a
	}
	return a
}

// writeRow 执行单行纯整数零浮点ImageComponents直出，与逐像素浮点恒等路径100%比特等价
// 入参: ctx 取消上下文, dst 当前行目标16位分量缓冲, y 行号, alphaBuf 8位遮罩行缓冲, needPrepareMask 是否需预备遮罩行
// 返回: error 解码或取消错误
func (s *targetDirectSources) writeRow(ctx context.Context, dst []uint16, y int, alphaBuf []byte, needPrepareMask bool) error {
	if !s.directMem {
		if err := prepareImageRows(ctx, s.samples, y, y+1); err != nil {
			return err
		}
	}
	if s.mask != nil {
		if needPrepareMask {
			if err := prepareImageRows(ctx, s.mask, y, y+1); err != nil {
				return err
			}
		}
		if !s.embedded && s.mask8 {
			if err := s.mask.WriteAlphaRow8(ctx, alphaBuf, y, s.inverted); err != nil {
				return err
			}
		}
	}
	w := s.w
	useMask8 := s.mask != nil && !s.embedded && s.mask8
	useMask16 := s.mask != nil && !s.embedded && !s.mask8
	opaqueAlpha := s.mask == nil && !s.embedded
	switch s.components {
	case 3:
		_ = dst[w*4-1]
		switch {
		case s.nrgba != nil:
			src := s.nrgba.Pix[s.nrgba.PixOffset(0, y):]
			_ = src[w*4-1]
			switch {
			case opaqueAlpha:
				for x := range w {
					o := x * 4
					dst[o] = uint16(src[o]) * 257
					dst[o+1] = uint16(src[o+1]) * 257
					dst[o+2] = uint16(src[o+2]) * 257
					dst[o+3] = 65535
				}
			case s.embedded:
				for x := range w {
					o := x * 4
					dst[o] = uint16(src[o]) * 257
					dst[o+1] = uint16(src[o+1]) * 257
					dst[o+2] = uint16(src[o+2]) * 257
					dst[o+3] = uint16(src[o+3]) * 257
				}
			case useMask8:
				_ = alphaBuf[w-1]
				for x := range w {
					o := x * 4
					dst[o] = uint16(src[o]) * 257
					dst[o+1] = uint16(src[o+1]) * 257
					dst[o+2] = uint16(src[o+2]) * 257
					dst[o+3] = uint16(alphaBuf[x]) * 257
				}
			default:
				for x := range w {
					o := x * 4
					dst[o] = uint16(src[o]) * 257
					dst[o+1] = uint16(src[o+1]) * 257
					dst[o+2] = uint16(src[o+2]) * 257
					dst[o+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				}
			}
		case s.rgba != nil:
			src := s.rgba.Pix[s.rgba.PixOffset(0, y):]
			_ = src[w*4-1]
			if s.rgbaOpaque {
				switch {
				case opaqueAlpha || s.embedded:
					for x := range w {
						o := x * 4
						dst[o] = uint16(src[o]) * 257
						dst[o+1] = uint16(src[o+1]) * 257
						dst[o+2] = uint16(src[o+2]) * 257
						dst[o+3] = 65535
					}
				case useMask8:
					_ = alphaBuf[w-1]
					for x := range w {
						o := x * 4
						dst[o] = uint16(src[o]) * 257
						dst[o+1] = uint16(src[o+1]) * 257
						dst[o+2] = uint16(src[o+2]) * 257
						dst[o+3] = uint16(alphaBuf[x]) * 257
					}
				default:
					for x := range w {
						o := x * 4
						dst[o] = uint16(src[o]) * 257
						dst[o+1] = uint16(src[o+1]) * 257
						dst[o+2] = uint16(src[o+2]) * 257
						dst[o+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
					}
				}
			} else {
				switch {
				case opaqueAlpha:
					for x := range w {
						o := x * 4
						r8, g8, b8 := unpremulRGBA8Pixel(src[o], src[o+1], src[o+2], src[o+3])
						dst[o] = uint16(r8) * 257
						dst[o+1] = uint16(g8) * 257
						dst[o+2] = uint16(b8) * 257
						dst[o+3] = 65535
					}
				case s.embedded:
					for x := range w {
						o := x * 4
						a8 := src[o+3]
						r8, g8, b8 := unpremulRGBA8Pixel(src[o], src[o+1], src[o+2], a8)
						dst[o] = uint16(r8) * 257
						dst[o+1] = uint16(g8) * 257
						dst[o+2] = uint16(b8) * 257
						dst[o+3] = uint16(a8) * 257
					}
				case useMask8:
					_ = alphaBuf[w-1]
					for x := range w {
						o := x * 4
						r8, g8, b8 := unpremulRGBA8Pixel(src[o], src[o+1], src[o+2], src[o+3])
						dst[o] = uint16(r8) * 257
						dst[o+1] = uint16(g8) * 257
						dst[o+2] = uint16(b8) * 257
						dst[o+3] = uint16(alphaBuf[x]) * 257
					}
				default:
					for x := range w {
						o := x * 4
						r8, g8, b8 := unpremulRGBA8Pixel(src[o], src[o+1], src[o+2], src[o+3])
						dst[o] = uint16(r8) * 257
						dst[o+1] = uint16(g8) * 257
						dst[o+2] = uint16(b8) * 257
						dst[o+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
					}
				}
			}
		case s.packedRGB != nil:
			src := s.packedRGB.data[y*s.packedRGB.stride:]
			_ = src[w*3-1]
			switch {
			case opaqueAlpha || s.embedded:
				for x := range w {
					si, di := x*3, x*4
					dst[di] = uint16(src[si]) * 257
					dst[di+1] = uint16(src[si+1]) * 257
					dst[di+2] = uint16(src[si+2]) * 257
					dst[di+3] = 65535
				}
			case useMask8:
				_ = alphaBuf[w-1]
				for x := range w {
					si, di := x*3, x*4
					dst[di] = uint16(src[si]) * 257
					dst[di+1] = uint16(src[si+1]) * 257
					dst[di+2] = uint16(src[si+2]) * 257
					dst[di+3] = uint16(alphaBuf[x]) * 257
				}
			default:
				for x := range w {
					si, di := x*3, x*4
					dst[di] = uint16(src[si]) * 257
					dst[di+1] = uint16(src[si+1]) * 257
					dst[di+2] = uint16(src[si+2]) * 257
					dst[di+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				}
			}
		case s.ycbcr != nil:
			yRow := s.ycbcr.Y[s.ycbcr.YOffset(0, y):]
			cOff := s.ycbcr.COffset(0, y)
			cbRow := s.ycbcr.Cb[cOff:]
			crRow := s.ycbcr.Cr[cOff:]
			shift := s.ycbcrShift
			_ = yRow[w-1]
			switch {
			case opaqueAlpha || s.embedded:
				for x := range w {
					cx := x >> shift
					r16, g16, b16, _ := color.YCbCr{Y: yRow[x], Cb: cbRow[cx], Cr: crRow[cx]}.RGBA()
					di := x * 4
					dst[di] = uint16(r16)
					dst[di+1] = uint16(g16)
					dst[di+2] = uint16(b16)
					dst[di+3] = 65535
				}
			case useMask8:
				_ = alphaBuf[w-1]
				for x := range w {
					cx := x >> shift
					r16, g16, b16, _ := color.YCbCr{Y: yRow[x], Cb: cbRow[cx], Cr: crRow[cx]}.RGBA()
					di := x * 4
					dst[di] = uint16(r16)
					dst[di+1] = uint16(g16)
					dst[di+2] = uint16(b16)
					dst[di+3] = uint16(alphaBuf[x]) * 257
				}
			default:
				for x := range w {
					cx := x >> shift
					r16, g16, b16, _ := color.YCbCr{Y: yRow[x], Cb: cbRow[cx], Cr: crRow[cx]}.RGBA()
					di := x * 4
					dst[di] = uint16(r16)
					dst[di+1] = uint16(g16)
					dst[di+2] = uint16(b16)
					dst[di+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				}
			}
		case s.nrgba64 != nil:
			src := s.nrgba64.Pix[s.nrgba64.PixOffset(0, y):]
			_ = src[w*8-1]
			switch {
			case opaqueAlpha:
				for x := range w {
					si, di := x*8, x*4
					dst[di] = uint16(src[si])<<8 | uint16(src[si+1])
					dst[di+1] = uint16(src[si+2])<<8 | uint16(src[si+3])
					dst[di+2] = uint16(src[si+4])<<8 | uint16(src[si+5])
					dst[di+3] = 65535
				}
			case s.embedded:
				for x := range w {
					si, di := x*8, x*4
					dst[di] = uint16(src[si])<<8 | uint16(src[si+1])
					dst[di+1] = uint16(src[si+2])<<8 | uint16(src[si+3])
					dst[di+2] = uint16(src[si+4])<<8 | uint16(src[si+5])
					dst[di+3] = uint16(src[si+6])<<8 | uint16(src[si+7])
				}
			case useMask8:
				_ = alphaBuf[w-1]
				for x := range w {
					si, di := x*8, x*4
					dst[di] = uint16(src[si])<<8 | uint16(src[si+1])
					dst[di+1] = uint16(src[si+2])<<8 | uint16(src[si+3])
					dst[di+2] = uint16(src[si+4])<<8 | uint16(src[si+5])
					dst[di+3] = uint16(alphaBuf[x]) * 257
				}
			default:
				for x := range w {
					si, di := x*8, x*4
					dst[di] = uint16(src[si])<<8 | uint16(src[si+1])
					dst[di+1] = uint16(src[si+2])<<8 | uint16(src[si+3])
					dst[di+2] = uint16(src[si+4])<<8 | uint16(src[si+5])
					dst[di+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				}
			}
		case s.gray != nil:
			src := s.gray.Pix[s.gray.PixOffset(0, y):]
			_ = src[w-1]
			for x := range w {
				v := uint16(src[x]) * 257
				di := x * 4
				dst[di], dst[di+1], dst[di+2] = v, v, v
				if useMask8 {
					dst[di+3] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+3] = 65535
				}
			}
		case s.gray16 != nil:
			src := s.gray16.Pix[s.gray16.PixOffset(0, y):]
			_ = src[w*2-1]
			for x := range w {
				si, di := x*2, x*4
				v := uint16(src[si])<<8 | uint16(src[si+1])
				dst[di], dst[di+1], dst[di+2] = v, v, v
				if useMask8 {
					dst[di+3] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+3] = 65535
				}
			}
		default:
			for x := range w {
				if x&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				sp := imageNRGBA64At(s.samples, x, y)
				di := x * 4
				dst[di], dst[di+1], dst[di+2] = sp.R, sp.G, sp.B
				if s.embedded {
					dst[di+3] = sp.A
				} else if useMask8 {
					dst[di+3] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+3] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+3] = 65535
				}
			}
		}
	case 1:
		_ = dst[w*2-1]
		switch {
		case s.gray != nil:
			src := s.gray.Pix[s.gray.PixOffset(0, y):]
			_ = src[w-1]
			switch {
			case opaqueAlpha || s.embedded:
				for x := range w {
					di := x * 2
					dst[di] = uint16(src[x]) * 257
					dst[di+1] = 65535
				}
			case useMask8:
				_ = alphaBuf[w-1]
				for x := range w {
					di := x * 2
					dst[di] = uint16(src[x]) * 257
					dst[di+1] = uint16(alphaBuf[x]) * 257
				}
			default:
				for x := range w {
					di := x * 2
					dst[di] = uint16(src[x]) * 257
					dst[di+1] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				}
			}
		case s.gray16 != nil:
			src := s.gray16.Pix[s.gray16.PixOffset(0, y):]
			_ = src[w*2-1]
			switch {
			case opaqueAlpha || s.embedded:
				for x := range w {
					o := x * 2
					dst[o] = uint16(src[o])<<8 | uint16(src[o+1])
					dst[o+1] = 65535
				}
			case useMask8:
				_ = alphaBuf[w-1]
				for x := range w {
					o := x * 2
					dst[o] = uint16(src[o])<<8 | uint16(src[o+1])
					dst[o+1] = uint16(alphaBuf[x]) * 257
				}
			default:
				for x := range w {
					o := x * 2
					dst[o] = uint16(src[o])<<8 | uint16(src[o+1])
					dst[o+1] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				}
			}
		case s.packedGray != nil:
			row := s.packedGray.data[y*s.packedGray.stride:]
			depth := s.packedGray.depth
			maxVal := (uint32(1) << depth) - 1
			for x := range w {
				var v uint16
				switch depth {
				case 8:
					v = uint16(row[x]) * 257
				case 16:
					o := x * 2
					v = uint16(row[o])<<8 | uint16(row[o+1])
				case 1:
					if (row[x>>3]>>uint(7-(x&7)))&1 != 0 {
						v = 65535
					}
				default:
					v = uint16(uint32(packedSample(row, int64(x), depth)) * 65535 / maxVal)
				}
				di := x * 2
				dst[di] = v
				if useMask8 {
					dst[di+1] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+1] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+1] = 65535
				}
			}
		case s.nrgba != nil:
			src := s.nrgba.Pix[s.nrgba.PixOffset(0, y):]
			_ = src[w*4-1]
			for x := range w {
				si, di := x*4, x*2
				dst[di] = uint16(src[si]) * 257
				if s.embedded {
					dst[di+1] = uint16(src[si+3]) * 257
				} else if useMask8 {
					dst[di+1] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+1] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+1] = 65535
				}
			}
		case s.rgba != nil:
			src := s.rgba.Pix[s.rgba.PixOffset(0, y):]
			_ = src[w*4-1]
			for x := range w {
				si, di := x*4, x*2
				a8 := src[si+3]
				r8 := src[si]
				if !s.rgbaOpaque {
					r8, _, _ = unpremulRGBA8Pixel(src[si], src[si+1], src[si+2], a8)
				}
				dst[di] = uint16(r8) * 257
				if s.embedded {
					dst[di+1] = uint16(a8) * 257
				} else if useMask8 {
					dst[di+1] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+1] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+1] = 65535
				}
			}
		case s.nrgba64 != nil:
			src := s.nrgba64.Pix[s.nrgba64.PixOffset(0, y):]
			_ = src[w*8-1]
			for x := range w {
				si, di := x*8, x*2
				dst[di] = uint16(src[si])<<8 | uint16(src[si+1])
				if s.embedded {
					dst[di+1] = uint16(src[si+6])<<8 | uint16(src[si+7])
				} else if useMask8 {
					dst[di+1] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+1] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+1] = 65535
				}
			}
		case s.packedRGB != nil:
			src := s.packedRGB.data[y*s.packedRGB.stride:]
			_ = src[w*3-1]
			for x := range w {
				di := x * 2
				dst[di] = uint16(src[x*3]) * 257
				if useMask8 {
					dst[di+1] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+1] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+1] = 65535
				}
			}
		default:
			for x := range w {
				if x&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				sp := imageNRGBA64At(s.samples, x, y)
				di := x * 2
				dst[di] = sp.R
				if s.embedded {
					dst[di+1] = sp.A
				} else if useMask8 {
					dst[di+1] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+1] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+1] = 65535
				}
			}
		}
	case 4:
		_ = dst[w*5-1]
		switch {
		case s.cmyk != nil:
			src := s.cmyk.Pix[s.cmyk.PixOffset(0, y):]
			_ = src[w*4-1]
			switch {
			case opaqueAlpha:
				for x := range w {
					si, di := x*4, x*5
					dst[di] = uint16(src[si]) * 257
					dst[di+1] = uint16(src[si+1]) * 257
					dst[di+2] = uint16(src[si+2]) * 257
					dst[di+3] = uint16(src[si+3]) * 257
					dst[di+4] = 65535
				}
			case useMask8:
				_ = alphaBuf[w-1]
				for x := range w {
					si, di := x*4, x*5
					dst[di] = uint16(src[si]) * 257
					dst[di+1] = uint16(src[si+1]) * 257
					dst[di+2] = uint16(src[si+2]) * 257
					dst[di+3] = uint16(src[si+3]) * 257
					dst[di+4] = uint16(alphaBuf[x]) * 257
				}
			default:
				for x := range w {
					si, di := x*4, x*5
					dst[di] = uint16(src[si]) * 257
					dst[di+1] = uint16(src[si+1]) * 257
					dst[di+2] = uint16(src[si+2]) * 257
					dst[di+3] = uint16(src[si+3]) * 257
					dst[di+4] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				}
			}
		case s.packedCMYK != nil:
			row := s.packedCMYK.data[y*s.packedCMYK.stride:]
			switch s.packedCMYK.depth {
			case 8:
				_ = row[w*4-1]
				xor := byte(0)
				if s.packedCMYK.inverted {
					xor = 0xFF
				}
				switch {
				case opaqueAlpha:
					for x := range w {
						si, di := x*4, x*5
						dst[di] = uint16(row[si]^xor) * 257
						dst[di+1] = uint16(row[si+1]^xor) * 257
						dst[di+2] = uint16(row[si+2]^xor) * 257
						dst[di+3] = uint16(row[si+3]^xor) * 257
						dst[di+4] = 65535
					}
				case useMask8:
					_ = alphaBuf[w-1]
					for x := range w {
						si, di := x*4, x*5
						dst[di] = uint16(row[si]^xor) * 257
						dst[di+1] = uint16(row[si+1]^xor) * 257
						dst[di+2] = uint16(row[si+2]^xor) * 257
						dst[di+3] = uint16(row[si+3]^xor) * 257
						dst[di+4] = uint16(alphaBuf[x]) * 257
					}
				default:
					for x := range w {
						si, di := x*4, x*5
						dst[di] = uint16(row[si]^xor) * 257
						dst[di+1] = uint16(row[si+1]^xor) * 257
						dst[di+2] = uint16(row[si+2]^xor) * 257
						dst[di+3] = uint16(row[si+3]^xor) * 257
						dst[di+4] = readTargetDirectMask16(s.mask, x, y, s.inverted)
					}
				}
			case 16:
				_ = row[w*8-1]
				xor := uint16(0)
				if s.packedCMYK.inverted {
					xor = 0xFFFF
				}
				for x := range w {
					si, di := x*8, x*5
					dst[di] = (uint16(row[si])<<8 | uint16(row[si+1])) ^ xor
					dst[di+1] = (uint16(row[si+2])<<8 | uint16(row[si+3])) ^ xor
					dst[di+2] = (uint16(row[si+4])<<8 | uint16(row[si+5])) ^ xor
					dst[di+3] = (uint16(row[si+6])<<8 | uint16(row[si+7])) ^ xor
					if useMask8 {
						dst[di+4] = uint16(alphaBuf[x]) * 257
					} else if useMask16 {
						dst[di+4] = readTargetDirectMask16(s.mask, x, y, s.inverted)
					} else {
						dst[di+4] = 65535
					}
				}
			default:
				for x := range w {
					cmyk := s.packedCMYK.sample(x, y)
					di := x * 5
					dst[di], dst[di+1], dst[di+2], dst[di+3] = cmyk[0], cmyk[1], cmyk[2], cmyk[3]
					if useMask8 {
						dst[di+4] = uint16(alphaBuf[x]) * 257
					} else if useMask16 {
						dst[di+4] = readTargetDirectMask16(s.mask, x, y, s.inverted)
					} else {
						dst[di+4] = 65535
					}
				}
			}
		case s.packedCMYKA != nil:
			row := s.packedCMYKA.data[y*s.packedCMYKA.stride:]
			_ = row[w*10-1]
			for x := range w {
				si, di := x*10, x*5
				dst[di] = uint16(row[si])<<8 | uint16(row[si+1])
				dst[di+1] = uint16(row[si+2])<<8 | uint16(row[si+3])
				dst[di+2] = uint16(row[si+4])<<8 | uint16(row[si+5])
				dst[di+3] = uint16(row[si+6])<<8 | uint16(row[si+7])
				if s.embedded {
					dst[di+4] = uint16(row[si+8])<<8 | uint16(row[si+9])
				} else if useMask8 {
					dst[di+4] = uint16(alphaBuf[x]) * 257
				} else if useMask16 {
					dst[di+4] = readTargetDirectMask16(s.mask, x, y, s.inverted)
				} else {
					dst[di+4] = 65535
				}
			}
		default:
			for x := range w {
				if x&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				di := x * 5
				if s.embedded {
					sc := s.samples.At(x, y)
					cmyk, ok := imageCMYKSample(sc)
					if !ok {
						return fmt.Errorf("invalid CMYK image samples")
					}
					_, _, _, av := sc.RGBA()
					dst[di], dst[di+1], dst[di+2], dst[di+3], dst[di+4] = cmyk[0], cmyk[1], cmyk[2], cmyk[3], uint16(av)
				} else {
					cmyk, ok := imageCMYKAt(s.samples, x, y)
					if !ok {
						return fmt.Errorf("invalid CMYK image samples")
					}
					dst[di], dst[di+1], dst[di+2], dst[di+3] = cmyk[0], cmyk[1], cmyk[2], cmyk[3]
					if useMask8 {
						dst[di+4] = uint16(alphaBuf[x]) * 257
					} else if useMask16 {
						dst[di+4] = readTargetDirectMask16(s.mask, x, y, s.inverted)
					} else {
						dst[di+4] = 65535
					}
				}
			}
		}
	default:
		_ = dst[w*3-1]
		for x := range w {
			if x&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			sp := imageNRGBA64At(s.samples, x, y)
			di := x * 3
			dst[di], dst[di+1] = sp.R, sp.G
			if s.embedded {
				dst[di+2] = sp.A
			} else if useMask8 {
				dst[di+2] = uint16(alphaBuf[x]) * 257
			} else if useMask16 {
				dst[di+2] = readTargetDirectMask16(s.mask, x, y, s.inverted)
			} else {
				dst[di+2] = 65535
			}
		}
	}
	return nil
}

// decodeImageRowsTargetDirect 为unitDirect且无需色彩映射的ImageComponents提取提供零浮点整行直出与行级并行快路径
// 入参: ctx 取消上下文, target 目标16位分量缓冲, samples 源样本图像, mask 可选重采样遮罩, bounds 图像边界, inverted 遮罩反相, embedded 是否使用内嵌透明度, rgbaOpaque 源RGBA是否全不透明, components 分量数, workers 并发工作协程数
// 返回: error 解码或取消错误
func decodeImageRowsTargetDirect(ctx context.Context, target *ImageComponents, samples image.Image, mask *imageResample, bounds image.Rectangle, inverted, embedded, rgbaOpaque bool, components, workers int) error {
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return ctx.Err()
	}
	st := targetDirectSources{
		samples:    samples,
		mask:       mask,
		mask8:      mask != nil && imageSource8Bit(mask),
		inverted:   inverted,
		embedded:   embedded,
		rgbaOpaque: rgbaOpaque,
		components: components,
		w:          w,
	}
	if components == 4 {
		switch s := samples.(type) {
		case *image.CMYK:
			if !embedded && s.Bounds() == bounds {
				st.cmyk = s
				st.directMem = true
			}
		case *packedCMYKImage:
			if !embedded && s.rect == bounds {
				st.packedCMYK = s
				st.directMem = true
			}
		case *packedCMYKAImage:
			if s.rect == bounds {
				st.packedCMYKA = s
				st.directMem = true
			}
		}
	} else {
		switch s := samples.(type) {
		case *image.NRGBA:
			if s.Bounds() == bounds {
				st.nrgba = s
				st.directMem = true
			}
		case *image.RGBA:
			if s.Bounds() == bounds {
				st.rgba = s
				st.directMem = true
			}
		case *packedRGB8Image:
			if s.rect == bounds {
				st.packedRGB = s
				st.directMem = true
			}
		case *image.YCbCr:
			if s.Bounds() == bounds && components == 3 {
				st.ycbcr = s
				switch s.SubsampleRatio {
				case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
					st.ycbcrShift = 1
				case image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410:
					st.ycbcrShift = 2
				}
				st.directMem = true
			}
		case *image.Gray:
			if s.Bounds() == bounds {
				st.gray = s
				st.directMem = true
			}
		case *image.NRGBA64:
			if s.Bounds() == bounds {
				st.nrgba64 = s
				st.directMem = true
			}
		case *image.Gray16:
			if s.Bounds() == bounds {
				st.gray16 = s
				st.directMem = true
			}
		case *packedGrayImage:
			if s.rect == bounds && components == 1 {
				st.packedGray = s
				st.directMem = true
			}
		}
	}
	stride := w * (components + 1)
	maskParallel := mask == nil || (!embedded && st.mask8 && targetDirectMaskParallelSafe(mask))
	if workers > 1 && st.directMem && maskParallel && int64(w)*int64(h) >= 65536 && h >= 32 {
		nWorkers := min(workers, max(1, h/16))
		if nWorkers > 1 {
			rowsPerWorker := (h + nWorkers - 1) / nWorkers
			var wg sync.WaitGroup
			var firstErr atomic.Pointer[error]
			for wi := range nWorkers {
				y0 := wi * rowsPerWorker
				if y0 >= h {
					break
				}
				y1 := min(y0+rowsPerWorker, h)
				wg.Add(1)
				go func(startY, endY int) {
					defer wg.Done()
					var localAlpha []byte
					if mask != nil && !embedded && st.mask8 {
						localAlpha = make([]byte, w)
					}
					for y := startY; y < endY; y++ {
						if (y-startY)&15 == 0 {
							if firstErr.Load() != nil {
								return
							}
							if err := ctx.Err(); err != nil {
								firstErr.CompareAndSwap(nil, &err)
								return
							}
						}
						rowDst := target.Pix[y*stride : (y+1)*stride]
						if err := st.writeRow(ctx, rowDst, y, localAlpha, false); err != nil {
							firstErr.CompareAndSwap(nil, &err)
							return
						}
					}
				}(y0, y1)
			}
			wg.Wait()
			if ep := firstErr.Load(); ep != nil {
				return *ep
			}
			return ctx.Err()
		}
	}
	var alphaBuf []byte
	if mask != nil && !embedded && st.mask8 {
		sc := acquireFastColor8Scratch()
		defer releaseFastColor8Scratch(sc)
		alphaBuf = growScratchSlice(&sc.alphaBuf, w)
	}
	needPrepareMask := mask != nil && !maskParallel
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		rowDst := target.Pix[y*stride : (y+1)*stride]
		if err := st.writeRow(ctx, rowDst, y, alphaBuf, needPrepareMask); err != nil {
			return err
		}
	}
	return nil
}

// decodeImageRowsFastColor8 为8位ICC矩阵、3D/4D CLUT、DeviceCMYK与CalRGB图像提供直出NRGBA或流式PNG无升格行快路径
// 支持packedRGB8Image零拷贝3字节输入、不透明RGBA零拷贝直通AVX2、*jpxSampleImage批量行提取、反相与线性Decode、异尺寸遮罩行重采样与缩放累加
// 入参: ctx 取消上下文, out8 目标8位非预乘图像, streamEnc 可选流式PNG编码器, streamOpaque 流式输出是否不透明RGB, samples 源样本图像, mask 可选遮罩重采样器, bounds 图像边界, inverted 遮罩反相, embedded 是否含内嵌透明通道, invertSrc 源分量是否整体[1,0]反相, rgbaOpaque 源RGBA是否已知全不透明, components 分量数, fastICC RGB/CalRGB矩阵查找表, fastLUT8 3D/4D层级线性查找表, scaleTarget/xStarts/scaleAcc 可选缩放状态
// 返回: bool 是否命中快路径, error 解码或取消错误
func decodeImageRowsFastColor8(ctx context.Context, out8 *image.NRGBA, streamEnc *gfxgo.PNGStreamEncoder, streamOpaque bool, samples image.Image, mask *imageResample, bounds image.Rectangle, inverted, embedded, invertSrc, rgbaOpaque bool, components int, fastICC *iccRGBFastLUT, fastLUT8 *iccLUTFast, scaleTarget image.Point, xStarts []int, scaleAcc [][4]uint64, workers int) (bool, error) {
	w, h := bounds.Dx(), bounds.Dy()
	srcXOR := byte(0)
	if invertSrc {
		srcXOR = 0xFF
	}
	var sc *fastColor8Scratch
	ensureScratch := func() *fastColor8Scratch {
		if sc == nil {
			sc = acquireFastColor8Scratch()
		}
		return sc
	}
	defer func() {
		if sc != nil {
			releaseFastColor8Scratch(sc)
		}
	}()
	var alphaBuf, alphaRow, rowBuf, rgbBuf, jpxBuf, unpremulBuf []byte
	if mask != nil {
		alphaBuf = growScratchSlice(&ensureScratch().alphaBuf, w)
	}
	scaleDY, scaleY0, scaleY1 := 0, 0, 0
	if scaleAcc != nil {
		rowBuf = growScratchSlice(&ensureScratch().rowBuf, w*4)
		scaleY1 = int(int64(h) / int64(scaleTarget.Y))
	} else if streamEnc != nil {
		if streamOpaque {
			rgbBuf = growScratchSlice(&ensureScratch().rgbBuf, w*3)
		}
		rowBuf = growScratchSlice(&ensureScratch().rowBuf, w*4)
	}
	if components == 4 {
		if fastLUT8 == nil || embedded {
			return false, nil
		}
		var cmykImg *image.CMYK
		var packedCMYK *packedCMYKImage
		var jpxCMYK *jpxSampleImage
		var resampleCMYK *imageResampleRowReader
		switch s := samples.(type) {
		case *image.CMYK:
			if s.Bounds() == bounds {
				cmykImg = s
			}
		case *packedCMYKImage:
			if s.depth == 8 && s.rect == bounds {
				packedCMYK = s
			}
		case *jpxSampleImage:
			if s.bounds == bounds && !s.ycc && len(s.channels) == 4 && imageSource8Bit(s) {
				jpxCMYK = s
				jpxBuf = growScratchSlice(&ensureScratch().jpxBuf, w*4)
			}
		case *imageResample:
			if s.bounds == bounds {
				if rr := newImageResampleRowReader(s, 4, false); rr != nil {
					resampleCMYK = rr
					jpxBuf = growScratchSlice(&ensureScratch().jpxBuf, w*4)
				}
			}
		}
		if cmykImg == nil && packedCMYK == nil && jpxCMYK == nil && resampleCMYK == nil {
			return false, nil
		}
		cmykXOR := srcXOR
		if packedCMYK != nil && packedCMYK.inverted {
			cmykXOR ^= 0xFF
		}
		if workers > 1 && out8 != nil && streamEnc == nil && scaleAcc == nil && mask == nil && (cmykImg != nil || packedCMYK != nil) && int64(w)*int64(h) >= 65536 && h >= 32 {
			nWorkers := min(workers, max(1, h/16))
			if nWorkers > 1 {
				rowsPerWorker := (h + nWorkers - 1) / nWorkers
				var wg sync.WaitGroup
				for wi := range nWorkers {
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
							var srcRow []byte
							if cmykImg != nil {
								off := cmykImg.PixOffset(0, y)
								srcRow = cmykImg.Pix[off : off+w*4]
							} else {
								srcRow = packedCMYK.data[y*packedCMYK.stride : y*packedCMYK.stride+w*4]
							}
							outRow := out8.Pix[y*out8.Stride : y*out8.Stride+w*4]
							fastLUT8.convertRowCMYKToNRGBA8(outRow, srcRow, w, cmykXOR)
						}
					}(y0, y1)
				}
				wg.Wait()
				if err := ctx.Err(); err != nil {
					return false, err
				}
				return true, nil
			}
		}
		for y := 0; y < h; y++ {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if jpxCMYK != nil {
				if err := prepareImageRows(ctx, jpxCMYK, y, y+1); err != nil {
					return false, err
				}
				ok, jerr := jpxCMYK.readRowPacked8(ctx, jpxBuf, bounds.Min.Y+y, false, &sc.jpxScratch)
				if jerr != nil {
					return false, jerr
				}
				if !ok {
					return false, nil
				}
			} else if resampleCMYK != nil {
				if err := prepareImageRows(ctx, samples, y, y+1); err != nil {
					return false, err
				}
				if err := resampleCMYK.readRow(ctx, jpxBuf, bounds.Min.Y+y); err != nil {
					return false, err
				}
			}
			if mask != nil {
				if err := prepareImageRows(ctx, mask, y, y+1); err != nil {
					return false, err
				}
				if err := mask.WriteAlphaRow8(ctx, alphaBuf, y, inverted); err != nil {
					return false, err
				}
			}
			var srcRow []byte
			if cmykImg != nil {
				srcRow = cmykImg.Pix[cmykImg.PixOffset(0, y) : cmykImg.PixOffset(0, y)+w*4]
			} else if packedCMYK != nil {
				srcRow = packedCMYK.data[y*packedCMYK.stride : y*packedCMYK.stride+w*4]
			} else {
				srcRow = jpxBuf
			}
			if streamEnc != nil && streamOpaque && mask == nil {
				fastLUT8.convertRowCMYKToRGB8(rgbBuf, srcRow, w, cmykXOR)
				if err := streamEnc.WriteRGBRows(ctx, rgbBuf, w*3, 1); err != nil {
					return false, err
				}
				continue
			}
			var outRow []byte
			if scaleAcc != nil || streamEnc != nil {
				outRow = rowBuf
			} else {
				outRow = out8.Pix[y*out8.Stride : y*out8.Stride+w*4]
			}
			fastLUT8.convertRowCMYKToNRGBA8(outRow, srcRow, w, cmykXOR)
			if mask != nil {
				for x := range w {
					outRow[x*4+3] = alphaBuf[x]
				}
			}
			if streamEnc != nil {
				if err := emitStreamRow8(ctx, streamEnc, streamOpaque, rowBuf, rgbBuf, w); err != nil {
					return false, err
				}
			} else if scaleAcc != nil {
				accumulateScaledRow8(out8, rowBuf, xStarts, scaleAcc, y, h, scaleTarget, &scaleDY, &scaleY0, &scaleY1)
			}
		}
		return true, nil
	}
	if components != 3 {
		return false, nil
	}
	packedRGBSrc, _ := samples.(*packedRGB8Image)
	nrgbaSrc, _ := samples.(*image.NRGBA)
	rgbaSrc, _ := samples.(*image.RGBA)
	ycbcrSrc, _ := samples.(*image.YCbCr)
	jpxSrc, _ := samples.(*jpxSampleImage)
	var resampleRGB *imageResampleRowReader
	if rs, ok := samples.(*imageResample); ok && !embedded && rs.bounds == bounds {
		if rr := newImageResampleRowReader(rs, 3, true); rr != nil {
			resampleRGB = rr
			jpxBuf = growScratchSlice(&ensureScratch().jpxBuf, w*3)
		}
	}
	if packedRGBSrc != nil && packedRGBSrc.rect != bounds {
		packedRGBSrc = nil
	}
	if nrgbaSrc != nil && nrgbaSrc.Bounds() != bounds {
		nrgbaSrc = nil
	}
	if rgbaSrc != nil && rgbaSrc.Bounds() != bounds {
		rgbaSrc = nil
	}
	if ycbcrSrc != nil && ycbcrSrc.Bounds() != bounds {
		ycbcrSrc = nil
	}
	if jpxSrc != nil && (jpxSrc.bounds != bounds || jpxSrc.cmyk || len(jpxSrc.channels) != 3 || !jpxSrc.channelsMax8(embedded)) {
		jpxSrc = nil
	}
	if jpxSrc != nil {
		ch := 3
		if embedded {
			ch = 4
		}
		jpxBuf = growScratchSlice(&ensureScratch().jpxBuf, w*ch)
	}
	shiftX := uint(0)
	if ycbcrSrc != nil {
		switch ycbcrSrc.SubsampleRatio {
		case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
			shiftX = 1
		case image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410:
			shiftX = 2
		}
	}
	if workers > 1 && out8 != nil && streamEnc == nil && scaleAcc == nil && mask == nil && !embedded && (packedRGBSrc != nil || nrgbaSrc != nil || rgbaSrc != nil || ycbcrSrc != nil) && int64(w)*int64(h) >= 65536 && h >= 32 {
		nWorkers := min(workers, max(1, h/16))
		if nWorkers > 1 {
			rowsPerWorker := (h + nWorkers - 1) / nWorkers
			var wg sync.WaitGroup
			for wi := range nWorkers {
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
						outRow := out8.Pix[y*out8.Stride : y*out8.Stride+w*4]
						switch {
						case packedRGBSrc != nil:
							srcRow := packedRGBSrc.data[y*packedRGBSrc.stride : y*packedRGBSrc.stride+w*3]
							if fastICC != nil {
								fastICC.convertRowRGBToNRGBA8(outRow, srcRow, w, srcXOR)
							} else {
								fastLUT8.convertRowRGBToNRGBA8(outRow, srcRow, w, srcXOR)
							}
						case nrgbaSrc != nil:
							off := nrgbaSrc.PixOffset(0, y)
							srcRow := nrgbaSrc.Pix[off : off+w*4]
							if fastICC != nil {
								fastICC.convertRowNRGBA8(outRow, srcRow, w, srcXOR)
							} else {
								fastLUT8.convertRowNRGBA8(outRow, srcRow, w, srcXOR)
							}
						case rgbaSrc != nil:
							off := rgbaSrc.PixOffset(0, y)
							srcRow := rgbaSrc.Pix[off : off+w*4]
							inRow := srcRow
							if !rgbaOpaque {
								inRow = unpremulRGBA8Row(outRow, srcRow, w)
							}
							if fastICC != nil {
								fastICC.convertRowNRGBA8(outRow, inRow, w, srcXOR)
							} else {
								fastLUT8.convertRowNRGBA8(outRow, inRow, w, srcXOR)
							}
						default:
							yRow := ycbcrSrc.Y[ycbcrSrc.YOffset(0, y):]
							cOff := ycbcrSrc.COffset(0, y)
							cbRow := ycbcrSrc.Cb[cOff:]
							crRow := ycbcrSrc.Cr[cOff:]
							if fastICC != nil {
								fastICC.convertRowYCbCrToNRGBA8(outRow, yRow, cbRow, crRow, w, shiftX, srcXOR)
							} else {
								fastLUT8.convertRowYCbCrToNRGBA8(outRow, yRow, cbRow, crRow, w, shiftX, srcXOR)
							}
						}
					}
				}(y0, y1)
			}
			wg.Wait()
			if err := ctx.Err(); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	graySrc, _ := samples.(*image.Gray)
	if graySrc != nil && graySrc.Bounds() != bounds {
		graySrc = nil
	}
	palSrc, _ := samples.(*image.Paletted)
	var palNRGBA [256][4]uint8
	if palSrc != nil && (palSrc.Bounds() != bounds || len(palSrc.Palette) == 0 || len(palSrc.Palette) > 256) {
		palSrc = nil
	} else if palSrc != nil {
		for idx, entry := range palSrc.Palette {
			p := imageNRGBASample(entry)
			palNRGBA[idx] = [4]uint8{uint8(p.R >> 8), uint8(p.G >> 8), uint8(p.B >> 8), uint8(p.A >> 8)}
		}
	}
	hasEmbeddedAlpha := embedded && packedRGBSrc == nil && ycbcrSrc == nil && resampleRGB == nil
	if hasEmbeddedAlpha {
		alphaRow = growScratchSlice(&ensureScratch().alphaRow, w)
	}
	needUnpremulBuf := (rgbaSrc != nil && !rgbaOpaque && (hasEmbeddedAlpha || (streamEnc != nil && streamOpaque && mask == nil && !embedded))) || (packedRGBSrc == nil && nrgbaSrc == nil && rgbaSrc == nil && ycbcrSrc == nil && jpxSrc == nil && resampleRGB == nil)
	if needUnpremulBuf {
		unpremulBuf = growScratchSlice(&ensureScratch().unpremulBuf, w*4)
	}
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := prepareImageRows(ctx, samples, y, y+1); err != nil {
			return false, err
		}
		if mask != nil {
			if err := prepareImageRows(ctx, mask, y, y+1); err != nil {
				return false, err
			}
			if err := mask.WriteAlphaRow8(ctx, alphaBuf, y, inverted); err != nil {
				return false, err
			}
		}
		var jpxRow []byte
		if jpxSrc != nil {
			ok, jerr := jpxSrc.readRowPacked8(ctx, jpxBuf, bounds.Min.Y+y, embedded, &sc.jpxScratch)
			if jerr != nil {
				return false, jerr
			}
			if ok {
				jpxRow = jpxBuf
			}
		} else if resampleRGB != nil {
			if err := resampleRGB.readRow(ctx, jpxBuf, bounds.Min.Y+y); err != nil {
				return false, err
			}
			jpxRow = jpxBuf
		}
		if streamEnc != nil && streamOpaque && mask == nil && !embedded && (packedRGBSrc != nil || nrgbaSrc != nil || rgbaSrc != nil || jpxRow != nil || ycbcrSrc != nil) {
			switch {
			case packedRGBSrc != nil:
				srcRow := packedRGBSrc.data[y*packedRGBSrc.stride : y*packedRGBSrc.stride+w*3]
				if fastICC != nil {
					fastICC.convertRowRGB8XOR(rgbBuf, srcRow, w, srcXOR)
				} else {
					fastLUT8.convertRowRGB8XOR(rgbBuf, srcRow, w, srcXOR)
				}
			case jpxRow != nil:
				if fastICC != nil {
					fastICC.convertRowRGB8XOR(rgbBuf, jpxRow, w, srcXOR)
				} else {
					fastLUT8.convertRowRGB8XOR(rgbBuf, jpxRow, w, srcXOR)
				}
			case nrgbaSrc != nil:
				srcRow := nrgbaSrc.Pix[nrgbaSrc.PixOffset(0, y) : nrgbaSrc.PixOffset(0, y)+w*4]
				if fastICC != nil {
					fastICC.convertRowNRGBAToRGB8(rgbBuf, srcRow, w, srcXOR)
				} else {
					fastLUT8.convertRowNRGBAToRGB8(rgbBuf, srcRow, w, srcXOR)
				}
			case rgbaSrc != nil:
				srcRow := rgbaSrc.Pix[rgbaSrc.PixOffset(0, y) : rgbaSrc.PixOffset(0, y)+w*4]
				inRow := srcRow
				if !rgbaOpaque {
					inRow = unpremulRGBA8Row(unpremulBuf, srcRow, w)
				}
				if fastICC != nil {
					fastICC.convertRowNRGBAToRGB8(rgbBuf, inRow, w, srcXOR)
				} else {
					fastLUT8.convertRowNRGBAToRGB8(rgbBuf, inRow, w, srcXOR)
				}
			default:
				yRow := ycbcrSrc.Y[ycbcrSrc.YOffset(0, y):]
				cOff := ycbcrSrc.COffset(0, y)
				cbRow := ycbcrSrc.Cb[cOff:]
				crRow := ycbcrSrc.Cr[cOff:]
				if fastICC != nil {
					fastICC.convertRowYCbCrToRGB8(rgbBuf, yRow, cbRow, crRow, w, shiftX, srcXOR)
				} else {
					fastLUT8.convertRowYCbCrToRGB8(rgbBuf, yRow, cbRow, crRow, w, shiftX, srcXOR)
				}
			}
			if err := streamEnc.WriteRGBRows(ctx, rgbBuf, w*3, 1); err != nil {
				return false, err
			}
			continue
		}
		var outRow []byte
		if scaleAcc != nil || streamEnc != nil {
			outRow = rowBuf
		} else {
			outRow = out8.Pix[y*out8.Stride : y*out8.Stride+w*4]
		}
		switch {
		case packedRGBSrc != nil:
			srcRow := packedRGBSrc.data[y*packedRGBSrc.stride : y*packedRGBSrc.stride+w*3]
			if fastICC != nil {
				fastICC.convertRowRGBToNRGBA8(outRow, srcRow, w, srcXOR)
			} else {
				fastLUT8.convertRowRGBToNRGBA8(outRow, srcRow, w, srcXOR)
			}
		case jpxRow != nil && !embedded:
			if fastICC != nil {
				fastICC.convertRowRGBToNRGBA8(outRow, jpxRow, w, srcXOR)
			} else {
				fastLUT8.convertRowRGBToNRGBA8(outRow, jpxRow, w, srcXOR)
			}
		case jpxRow != nil:
			for x := range w {
				alphaRow[x] = jpxRow[x*4+3]
			}
			if fastICC != nil {
				fastICC.convertRowNRGBA8(outRow, jpxRow, w, srcXOR)
			} else {
				fastLUT8.convertRowNRGBA8(outRow, jpxRow, w, srcXOR)
			}
		case nrgbaSrc != nil:
			srcRow := nrgbaSrc.Pix[nrgbaSrc.PixOffset(0, y) : nrgbaSrc.PixOffset(0, y)+w*4]
			if hasEmbeddedAlpha {
				for x := range w {
					alphaRow[x] = srcRow[x*4+3]
				}
			}
			if fastICC != nil {
				fastICC.convertRowNRGBA8(outRow, srcRow, w, srcXOR)
			} else {
				fastLUT8.convertRowNRGBA8(outRow, srcRow, w, srcXOR)
			}
		case rgbaSrc != nil:
			srcRow := rgbaSrc.Pix[rgbaSrc.PixOffset(0, y) : rgbaSrc.PixOffset(0, y)+w*4]
			if hasEmbeddedAlpha {
				for x := range w {
					alphaRow[x] = srcRow[x*4+3]
				}
			}
			inRow := srcRow
			if !rgbaOpaque {
				dstTmp := outRow
				if hasEmbeddedAlpha {
					dstTmp = unpremulBuf
				}
				inRow = unpremulRGBA8Row(dstTmp, srcRow, w)
			}
			if fastICC != nil {
				fastICC.convertRowNRGBA8(outRow, inRow, w, srcXOR)
			} else {
				fastLUT8.convertRowNRGBA8(outRow, inRow, w, srcXOR)
			}
		case ycbcrSrc != nil:
			yRow := ycbcrSrc.Y[ycbcrSrc.YOffset(0, y):]
			cOff := ycbcrSrc.COffset(0, y)
			cbRow := ycbcrSrc.Cb[cOff:]
			crRow := ycbcrSrc.Cr[cOff:]
			if fastICC != nil {
				fastICC.convertRowYCbCrToNRGBA8(outRow, yRow, cbRow, crRow, w, shiftX, srcXOR)
			} else {
				fastLUT8.convertRowYCbCrToNRGBA8(outRow, yRow, cbRow, crRow, w, shiftX, srcXOR)
			}
		default:
			if len(unpremulBuf) < w*4 {
				unpremulBuf = growScratchSlice(&ensureScratch().unpremulBuf, w*4)
			}
			switch {
			case graySrc != nil:
				gRow := graySrc.Pix[graySrc.PixOffset(0, y) : graySrc.PixOffset(0, y)+w]
				for x := range w {
					v := gRow[x]
					off := x * 4
					unpremulBuf[off], unpremulBuf[off+1], unpremulBuf[off+2], unpremulBuf[off+3] = v, v, v, 255
				}
				if hasEmbeddedAlpha {
					for x := range w {
						alphaRow[x] = 255
					}
				}
			case palSrc != nil:
				pRow := palSrc.Pix[palSrc.PixOffset(0, y) : palSrc.PixOffset(0, y)+w]
				maxIdx := uint8(len(palSrc.Palette) - 1)
				for x := range w {
					idx := pRow[x]
					if idx > maxIdx {
						idx = 0
					}
					c := palNRGBA[idx]
					off := x * 4
					unpremulBuf[off], unpremulBuf[off+1], unpremulBuf[off+2], unpremulBuf[off+3] = c[0], c[1], c[2], 255
					if hasEmbeddedAlpha {
						alphaRow[x] = c[3]
					}
				}
			default:
				for x := range w {
					if x&4095 == 0 {
						if err := ctx.Err(); err != nil {
							return false, err
						}
					}
					sp := imageNRGBA64At(samples, x, y)
					off := x * 4
					unpremulBuf[off], unpremulBuf[off+1], unpremulBuf[off+2], unpremulBuf[off+3] = uint8(sp.R>>8), uint8(sp.G>>8), uint8(sp.B>>8), 255
					if hasEmbeddedAlpha {
						alphaRow[x] = uint8(sp.A >> 8)
					}
				}
			}
			if fastICC != nil {
				fastICC.convertRowNRGBA8(outRow, unpremulBuf, w, srcXOR)
			} else {
				fastLUT8.convertRowNRGBA8(outRow, unpremulBuf, w, srcXOR)
			}
		}
		if hasEmbeddedAlpha {
			if mask != nil {
				for x := range w {
					a, ma := alphaRow[x], alphaBuf[x]
					if a == 255 {
						a = ma
					} else if ma != 255 {
						a = uint8((uint32(a)*uint32(ma) + 127) / 255)
					}
					outRow[x*4+3] = a
				}
			} else {
				for x := range w {
					outRow[x*4+3] = alphaRow[x]
				}
			}
		} else if mask != nil {
			for x := range w {
				outRow[x*4+3] = alphaBuf[x]
			}
		}
		if streamEnc != nil {
			if err := emitStreamRow8(ctx, streamEnc, streamOpaque, rowBuf, rgbBuf, w); err != nil {
				return false, err
			}
		} else if scaleAcc != nil {
			accumulateScaledRow8(out8, rowBuf, xStarts, scaleAcc, y, h, scaleTarget, &scaleDY, &scaleY0, &scaleY1)
		}
	}
	return true, nil
}

// mulMatteQ32 计算带符号Q24差值与Q32无符号倒数的高精整数乘积并右移32位四舍五入
// 入参: diff Q24差值, inv Q32倒数
// 返回: int64 Q24结果
func mulMatteQ32(diff int64, inv uint64) int64 {
	neg := diff < 0
	mag := uint64(diff)
	if neg {
		mag = uint64(-diff)
	}
	hi, lo := bits.Mul64(mag, inv)
	lo, carry := bits.Add64(lo, 1<<31, 0)
	hi += carry
	res := int64((hi << 32) | (lo >> 32))
	if neg {
		return -res
	}
	return res
}

// newMatteFixed8 为图像级8位Matte反预乘预计算定点通道参数与可选Decode定点表
// 入参: components 分量数, matte Matte背景分量, limits 各通道上下限, decodeFloatLUT 可选浮点Decode查找表
// 返回: matteFixed8 预计算定点反预乘状态
func newMatteFixed8(components int, matte, limits []float64, decodeFloatLUT *[4][256]float64) matteFixed8 {
	st := matteFixed8{
		components: components,
		hasDecode:  decodeFloatLUT != nil,
		matte:      matte,
		limits:     limits,
		decodeF:    decodeFloatLUT,
	}
	const q24Scale = float64(1 << 24)
	for c := range components {
		m := max(limits[c*2], min(limits[c*2+1], matte[c]))
		st.matteClamp[c] = uint8(max(0.0, min(1.0, m))*255.0 + 0.5)
		if math.IsNaN(matte[c]) || math.IsInf(matte[c], 0) || math.Abs(matte[c]) > 16 || limits[c*2] > limits[c*2+1] {
			st.useFloat = true
			continue
		}
		lo := max(0.0, min(1.0, limits[c*2]))
		hi := max(0.0, min(1.0, limits[c*2+1]))
		st.loByte[c] = uint8(lo*255.0 + 0.5)
		st.hiByte[c] = uint8(hi*255.0 + 0.5)
		st.loQ24[c] = int64(math.Round(lo * 255.0 * q24Scale))
		st.hiQ24[c] = int64(math.Round(hi * 255.0 * q24Scale))
		st.mQ24[c] = int64(math.Round(matte[c] * 255.0 * q24Scale))
		if decodeFloatLUT != nil {
			for b := range 256 {
				v := decodeFloatLUT[c][b]
				if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 16 {
					st.useFloat = true
					break
				}
				st.decodeByte[c][b] = uint8(max(0.0, min(1.0, v))*255.0 + 0.5)
				st.decodeQ24[c][b] = int64(math.Round(v * 255.0 * q24Scale))
			}
		}
	}
	return st
}

// applyRow 对一行紧凑8位源分量原地执行定点Matte反预乘并按分量范围钳位
// 入参: src 源紧凑分量行（原地更新）, alpha 对应像素8位Alpha行
func (m *matteFixed8) applyRow(src, alpha []byte) {
	w := len(alpha)
	if w == 0 {
		return
	}
	if m.useFloat {
		var matte255 [4]float64
		for c := range m.components {
			matte255[c] = m.matte[c] * 255.0
		}
		if m.decodeF != nil {
			for x := range w {
				a := alpha[x]
				off := x * m.components
				if a == 255 {
					for c := range m.components {
						u := m.decodeF[c][src[off+c]]
						src[off+c] = uint8(max(0.0, min(1.0, u))*255.0 + 0.5)
					}
					continue
				}
				if a == 0 {
					for c := range m.components {
						src[off+c] = m.matteClamp[c]
					}
					continue
				}
				fa := float64(uint32(a) * 257)
				for c := range m.components {
					u := m.matte[c] + (m.decodeF[c][src[off+c]]-m.matte[c])*65535/fa
					u = max(m.limits[c*2], min(m.limits[c*2+1], u))
					v16 := uint16(math.Round(max(0.0, min(1.0, u)) * 65535))
					src[off+c] = uint8((uint32(v16) + 128) / 257)
				}
			}
			return
		}
		for x := range w {
			a := alpha[x]
			if a == 255 {
				continue
			}
			off := x * m.components
			if a == 0 {
				for c := range m.components {
					src[off+c] = m.matteClamp[c]
				}
				continue
			}
			fa := float64(a)
			for c := range m.components {
				u := m.matte[c] + (float64(src[off+c])-matte255[c])/fa
				u = max(m.limits[c*2], min(m.limits[c*2+1], u))
				src[off+c] = uint8(max(0.0, min(1.0, u))*255.0 + 0.5)
			}
		}
		return
	}
	const half24 = int64(1) << 23
	if m.hasDecode {
		for x := range w {
			a := alpha[x]
			off := x * m.components
			if a == 255 {
				for c := range m.components {
					src[off+c] = m.decodeByte[c][src[off+c]]
				}
				continue
			}
			if a == 0 {
				for c := range m.components {
					src[off+c] = m.matteClamp[c]
				}
				continue
			}
			inv := matteInvAlphaQ32[a]
			for c := range m.components {
				v := m.mQ24[c] + mulMatteQ32(m.decodeQ24[c][src[off+c]]-m.mQ24[c], inv)
				if v <= m.loQ24[c] {
					src[off+c] = m.loByte[c]
				} else if v >= m.hiQ24[c] {
					src[off+c] = m.hiByte[c]
				} else {
					src[off+c] = uint8((v + half24) >> 24)
				}
			}
		}
		return
	}
	switch m.components {
	case 3:
		mc0, mc1, mc2 := m.matteClamp[0], m.matteClamp[1], m.matteClamp[2]
		m0, m1, m2 := m.mQ24[0], m.mQ24[1], m.mQ24[2]
		lo0, lo1, lo2 := m.loQ24[0], m.loQ24[1], m.loQ24[2]
		hi0, hi1, hi2 := m.hiQ24[0], m.hiQ24[1], m.hiQ24[2]
		lb0, lb1, lb2 := m.loByte[0], m.loByte[1], m.loByte[2]
		hb0, hb1, hb2 := m.hiByte[0], m.hiByte[1], m.hiByte[2]
		for x := range w {
			a := alpha[x]
			if a == 255 {
				continue
			}
			off := x * 3
			if a == 0 {
				src[off], src[off+1], src[off+2] = mc0, mc1, mc2
				continue
			}
			inv := matteInvAlphaQ32[a]
			v0 := m0 + mulMatteQ32((int64(src[off])<<24)-m0, inv)
			if v0 <= lo0 {
				src[off] = lb0
			} else if v0 >= hi0 {
				src[off] = hb0
			} else {
				src[off] = uint8((v0 + half24) >> 24)
			}
			v1 := m1 + mulMatteQ32((int64(src[off+1])<<24)-m1, inv)
			if v1 <= lo1 {
				src[off+1] = lb1
			} else if v1 >= hi1 {
				src[off+1] = hb1
			} else {
				src[off+1] = uint8((v1 + half24) >> 24)
			}
			v2 := m2 + mulMatteQ32((int64(src[off+2])<<24)-m2, inv)
			if v2 <= lo2 {
				src[off+2] = lb2
			} else if v2 >= hi2 {
				src[off+2] = hb2
			} else {
				src[off+2] = uint8((v2 + half24) >> 24)
			}
		}
	case 1:
		mc0, m0 := m.matteClamp[0], m.mQ24[0]
		lo0, hi0, lb0, hb0 := m.loQ24[0], m.hiQ24[0], m.loByte[0], m.hiByte[0]
		for x := range w {
			a := alpha[x]
			if a == 255 {
				continue
			}
			if a == 0 {
				src[x] = mc0
				continue
			}
			v := m0 + mulMatteQ32((int64(src[x])<<24)-m0, matteInvAlphaQ32[a])
			if v <= lo0 {
				src[x] = lb0
			} else if v >= hi0 {
				src[x] = hb0
			} else {
				src[x] = uint8((v + half24) >> 24)
			}
		}
	case 4:
		mc0, mc1, mc2, mc3 := m.matteClamp[0], m.matteClamp[1], m.matteClamp[2], m.matteClamp[3]
		m0, m1, m2, m3 := m.mQ24[0], m.mQ24[1], m.mQ24[2], m.mQ24[3]
		lo0, lo1, lo2, lo3 := m.loQ24[0], m.loQ24[1], m.loQ24[2], m.loQ24[3]
		hi0, hi1, hi2, hi3 := m.hiQ24[0], m.hiQ24[1], m.hiQ24[2], m.hiQ24[3]
		lb0, lb1, lb2, lb3 := m.loByte[0], m.loByte[1], m.loByte[2], m.loByte[3]
		hb0, hb1, hb2, hb3 := m.hiByte[0], m.hiByte[1], m.hiByte[2], m.hiByte[3]
		for x := range w {
			a := alpha[x]
			if a == 255 {
				continue
			}
			off := x * 4
			if a == 0 {
				src[off], src[off+1], src[off+2], src[off+3] = mc0, mc1, mc2, mc3
				continue
			}
			inv := matteInvAlphaQ32[a]
			v0 := m0 + mulMatteQ32((int64(src[off])<<24)-m0, inv)
			if v0 <= lo0 {
				src[off] = lb0
			} else if v0 >= hi0 {
				src[off] = hb0
			} else {
				src[off] = uint8((v0 + half24) >> 24)
			}
			v1 := m1 + mulMatteQ32((int64(src[off+1])<<24)-m1, inv)
			if v1 <= lo1 {
				src[off+1] = lb1
			} else if v1 >= hi1 {
				src[off+1] = hb1
			} else {
				src[off+1] = uint8((v1 + half24) >> 24)
			}
			v2 := m2 + mulMatteQ32((int64(src[off+2])<<24)-m2, inv)
			if v2 <= lo2 {
				src[off+2] = lb2
			} else if v2 >= hi2 {
				src[off+2] = hb2
			} else {
				src[off+2] = uint8((v2 + half24) >> 24)
			}
			v3 := m3 + mulMatteQ32((int64(src[off+3])<<24)-m3, inv)
			if v3 <= lo3 {
				src[off+3] = lb3
			} else if v3 >= hi3 {
				src[off+3] = hb3
			} else {
				src[off+3] = uint8((v3 + half24) >> 24)
			}
		}
	default:
		for x := range w {
			a := alpha[x]
			if a == 255 {
				continue
			}
			off := x * m.components
			if a == 0 {
				for c := range m.components {
					src[off+c] = m.matteClamp[c]
				}
				continue
			}
			inv := matteInvAlphaQ32[a]
			for c := range m.components {
				v := m.mQ24[c] + mulMatteQ32((int64(src[off+c])<<24)-m.mQ24[c], inv)
				if v <= m.loQ24[c] {
					src[off+c] = m.loByte[c]
				} else if v >= m.hiQ24[c] {
					src[off+c] = m.hiByte[c]
				} else {
					src[off+c] = uint8((v + half24) >> 24)
				}
			}
		}
	}
}

// applyMatteUnpremulRow8 对一行紧凑8位源分量执行定点Matte反预乘并按分量范围钳位，支持浮点Decode表避免小Alpha放大舍入误差
// 入参: src 源紧凑分量行（原地更新）, alpha 对应像素8位Alpha行, components 分量数, matte Matte背景分量, limits 各通道上下限, decodeFloatLUT 可选浮点Decode查找表
func applyMatteUnpremulRow8(src, alpha []byte, components int, matte, limits []float64, decodeFloatLUT *[4][256]float64) {
	st := newMatteFixed8(components, matte, limits, decodeFloatLUT)
	st.applyRow(src, alpha)
}

// decodeImageRowsSRGBRow8 通过ColorSpace.SRGBRow8行级CLUT、线性Decode查找表、ColorKey遮罩与8位行级Matte反预乘批量转换任意8位源图像
// 入参: ctx 取消上下文, out8 目标8位非预乘图像, streamEnc 可选流式PNG编码器, streamOpaque 流式输出是否不透明RGB, samples 源样本, mask 可选遮罩, bounds 图像边界, inverted 遮罩反相, embedded 是否含内嵌Alpha, simpleDecode 是否默认或全反相Decode, invertSrc 是否全反相Decode, rgbaOpaque 源RGBA是否全不透明, components 分量数, ranges Decode区间, limits 分量钳位边界, matte 可选Matte数组, keys 可选ColorKey区间, maximum 默认样本最大值, channelMaxima 各通道样本最大值, displaySpace 目标显示色彩空间, intent 渲染意图, scaleTarget/xStarts/scaleAcc 可选缩放状态
// 返回: bool 是否命中快路径, error 解码或取消错误
func decodeImageRowsSRGBRow8(ctx context.Context, out8 *image.NRGBA, streamEnc *gfxgo.PNGStreamEncoder, streamOpaque bool, samples image.Image, mask *imageResample, bounds image.Rectangle, inverted, embedded, simpleDecode, invertSrc, rgbaOpaque bool, components int, ranges, limits, matte, keys []float64, maximum float64, channelMaxima []float64, displaySpace *ColorSpace, intent Name, scaleTarget image.Point, xStarts []int, scaleAcc [][4]uint64) (bool, error) {
	if components != 1 && components != 3 && components != 4 {
		return false, nil
	}
	if pc, ok := samples.(*packedCMYKImage); ok && pc.depth != 8 {
		return false, nil
	}
	normIntent := normalizeRenderingIntent(intent)
	var decodeByteLUT [4][256]byte
	var decodeFloatLUT [4][256]float64
	var decodeFloatPtr *[4][256]float64
	var fusedRGB *iccRGBFastLUT
	var fusedLUT *iccLUTFast
	var fusedGray1D *[256][3]byte
	useDecodeByteLUT := false
	if !simpleDecode {
		isLinearSpace := displaySpace.profile == nil && (displaySpace.Model == "DeviceGray" || displaySpace.Model == "DeviceRGB") || displaySpace.profile != nil && normIntent != "AbsoluteColorimetric" && displaySpace.profile.exactSRGB8()
		decodeExact := true
		for c := range components {
			r0, r1 := ranges[c*2], ranges[c*2+1]
			l0, l1 := limits[c*2], limits[c*2+1]
			for b := range 256 {
				v := max(l0, min(l1, functionValue(float64(uint32(b)*257)/65535, r0, r1)))
				decodeFloatLUT[c][b] = v
				v16 := uint16(math.Round(v * 65535))
				decodeByteLUT[c][b] = uint8((uint32(v16) + 128) / 257)
				if math.Abs(v*255.0-math.Round(v*255.0)) > 1e-6 {
					decodeExact = false
				}
			}
		}
		if len(matte) != 0 {
			decodeFloatPtr = &decodeFloatLUT
		} else if isLinearSpace || decodeExact {
			useDecodeByteLUT = true
		} else if components == 1 {
			var gLUT [256][3]byte
			var val [1]float64
			for b := range 256 {
				val[0] = decodeFloatLUT[0][b]
				rgb, serr := displaySpace.srgbNormalized(val[:1], normIntent)
				if serr != nil {
					return false, serr
				}
				gLUT[b][0] = uint8((uint32(uint16(math.Round(rgb[0]*65535))) + 128) / 257)
				gLUT[b][1] = uint8((uint32(uint16(math.Round(rgb[1]*65535))) + 128) / 257)
				gLUT[b][2] = uint8((uint32(uint16(math.Round(rgb[2]*65535))) + 128) / 257)
			}
			fusedGray1D = &gLUT
		} else if displaySpace.profile != nil {
			if components == 3 {
				if lut, ok := displaySpace.profile.cachedRGBFastLUT(normIntent); ok {
					if fused, fok := lut.withLinearDecode(ranges, limits); fok {
						fusedRGB = fused
					}
				}
			}
			if fusedRGB == nil {
				if lut, ok := displaySpace.profile.cachedLUTFast(normIntent); ok && lut.channels == components {
					fusedLUT = lut.withLinearDecode(ranges, limits)
				}
			}
			if fusedRGB == nil && fusedLUT == nil {
				return false, nil
			}
		} else if components == 4 && displaySpace.Model == "DeviceCMYK" {
			if prof := defaultCMYKSpace(); prof != nil {
				if lut, ok := prof.cachedLUTFast("Perceptual"); ok && lut.channels == 4 {
					fusedLUT = lut.withLinearDecode(ranges, limits)
				}
			}
			if fusedLUT == nil {
				return false, nil
			}
		} else {
			return false, nil
		}
	}
	hasKeys := len(keys) != 0
	var keyLo, keyHi [4]int
	keysPossible := false
	if hasKeys {
		keysPossible = true
		for c := range components {
			maxSample := maximum
			if c < len(channelMaxima) {
				maxSample = channelMaxima[c]
			}
			lo, hi := 256, -1
			k0, k1 := keys[c*2], keys[c*2+1]
			for b := range 256 {
				s := math.Round(float64(uint16(b)*257) / 65535 * maxSample)
				if s >= k0 && s <= k1 {
					if lo == 256 {
						lo = b
					}
					hi = b
				}
			}
			keyLo[c], keyHi[c] = lo, hi
			if lo > hi {
				keysPossible = false
			}
		}
	}
	w, h := bounds.Dx(), bounds.Dy()
	srcXOR := byte(0)
	if simpleDecode && invertSrc {
		srcXOR = 0xFF
	}
	sc := acquireFastColor8Scratch()
	defer releaseFastColor8Scratch(sc)
	srcRow := growScratchSlice(&sc.jpxBuf, w*components)
	rgbRow := growScratchSlice(&sc.rgbBuf, w*3)
	var alphaRow, maskRow, keyRow, rowBuf, jpxBuf []byte
	hasAlpha := mask != nil || embedded || hasKeys
	if hasAlpha || len(matte) != 0 {
		alphaRow = growScratchSlice(&sc.alphaRow, w)
	}
	if mask != nil {
		maskRow = growScratchSlice(&sc.alphaBuf, w)
	}
	if keysPossible && len(matte) != 0 {
		keyRow = growScratchSlice(&sc.keyBuf, w)
	}
	scaleDY, scaleY0, scaleY1 := 0, 0, 0
	if scaleAcc != nil {
		rowBuf = growScratchSlice(&sc.rowBuf, w*4)
		scaleY1 = int(int64(h) / int64(scaleTarget.Y))
	} else if streamEnc != nil && !streamOpaque {
		rowBuf = growScratchSlice(&sc.rowBuf, w*4)
	}
	var resampleRow *imageResampleRowReader
	if rs, ok := samples.(*imageResample); ok && !embedded && rs.bounds == bounds {
		resampleRow = newImageResampleRowReader(rs, components, true)
	}
	jpxSrc, _ := samples.(*jpxSampleImage)
	if jpxSrc != nil && (jpxSrc.bounds != bounds || len(jpxSrc.channels) != components || !jpxSrc.channelsMax8(embedded)) {
		jpxSrc = nil
	}
	if jpxSrc != nil {
		ch := components
		if embedded {
			ch++
		}
		jpxBuf = growScratchSlice(&sc.jpxExtra, w*ch)
	}
	var matteState matteFixed8
	if len(matte) != 0 {
		matteState = newMatteFixed8(components, matte, limits, decodeFloatPtr)
	}
	for y := 0; y < h; y++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := prepareImageRows(ctx, samples, y, y+1); err != nil {
			return false, err
		}
		if mask != nil {
			if err := prepareImageRows(ctx, mask, y, y+1); err != nil {
				return false, err
			}
			if err := mask.WriteAlphaRow8(ctx, maskRow, y, inverted); err != nil {
				return false, err
			}
		}
		if hasAlpha || len(matte) != 0 {
			for i := range alphaRow {
				alphaRow[i] = 255
			}
		}
		if resampleRow != nil {
			if err := resampleRow.readRow(ctx, srcRow, bounds.Min.Y+y); err != nil {
				return false, err
			}
		} else {
			switch components {
			case 1:
				if jpxSrc != nil {
					ok, jerr := jpxSrc.readRowPacked8(ctx, jpxBuf, bounds.Min.Y+y, embedded, &sc.jpxScratch)
					if jerr != nil {
						return false, jerr
					}
					if ok {
						if embedded {
							for x := range w {
								srcRow[x] = jpxBuf[x*2]
								alphaRow[x] = jpxBuf[x*2+1]
							}
						} else {
							copy(srcRow, jpxBuf[:w])
						}
						break
					}
				}
				if err := readGraySourceRow8(ctx, samples, srcRow, bounds.Min.Y+y); err != nil {
					return false, err
				}
				if embedded {
					switch s := samples.(type) {
					case *image.NRGBA:
						sRow := s.Pix[s.PixOffset(0, y):]
						for x := range w {
							alphaRow[x] = sRow[x*4+3]
						}
					case *image.RGBA:
						sRow := s.Pix[s.PixOffset(0, y):]
						for x := range w {
							alphaRow[x] = sRow[x*4+3]
						}
					default:
						for x := range w {
							alphaRow[x] = uint8(imageNRGBA64At(samples, x, y).A >> 8)
						}
					}
				}
			case 3:
				switch s := samples.(type) {
				case *packedRGB8Image:
					copy(srcRow, s.data[y*s.stride:y*s.stride+w*3])
				case *image.NRGBA:
					sRow := s.Pix[s.PixOffset(0, y):]
					for x := range w {
						si, di := x*4, x*3
						srcRow[di], srcRow[di+1], srcRow[di+2] = sRow[si], sRow[si+1], sRow[si+2]
						if embedded {
							alphaRow[x] = sRow[si+3]
						}
					}
				case *image.RGBA:
					sRow := s.Pix[s.PixOffset(0, y):]
					if rgbaOpaque {
						for x := range w {
							si, di := x*4, x*3
							srcRow[di], srcRow[di+1], srcRow[di+2] = sRow[si], sRow[si+1], sRow[si+2]
						}
					} else {
						for x := range w {
							si, di := x*4, x*3
							a := sRow[si+3]
							if a == 255 {
								srcRow[di], srcRow[di+1], srcRow[di+2] = sRow[si], sRow[si+1], sRow[si+2]
							} else {
								r, g, b := unpremulRGBA8Pixel(sRow[si], sRow[si+1], sRow[si+2], a)
								srcRow[di], srcRow[di+1], srcRow[di+2] = r, g, b
								if embedded {
									alphaRow[x] = a
								}
							}
						}
					}
				case *image.Gray:
					sRow := s.Pix[s.PixOffset(0, y):]
					for x := range w {
						v := sRow[x]
						di := x * 3
						srcRow[di], srcRow[di+1], srcRow[di+2] = v, v, v
					}
				case *image.YCbCr:
					yRow := s.Y[s.YOffset(0, y):]
					cOff := s.COffset(0, y)
					cbRow, crRow := s.Cb[cOff:], s.Cr[cOff:]
					shiftX := uint(0)
					switch s.SubsampleRatio {
					case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
						shiftX = 1
					case image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410:
						shiftX = 2
					}
					for x := range w {
						ci := x >> shiftX
						r, g, b := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
						di := x * 3
						srcRow[di], srcRow[di+1], srcRow[di+2] = r, g, b
					}
				default:
					extracted := false
					if jpxSrc != nil {
						ok, jerr := jpxSrc.readRowPacked8(ctx, jpxBuf, bounds.Min.Y+y, embedded, &sc.jpxScratch)
						if jerr != nil {
							return false, jerr
						}
						if ok {
							extracted = true
							if embedded {
								for x := range w {
									si, di := x*4, x*3
									srcRow[di], srcRow[di+1], srcRow[di+2] = jpxBuf[si], jpxBuf[si+1], jpxBuf[si+2]
									alphaRow[x] = jpxBuf[si+3]
								}
							} else {
								copy(srcRow, jpxBuf[:w*3])
							}
						}
					}
					if !extracted {
						for x := range w {
							sp := imageNRGBA64At(samples, x, y)
							di := x * 3
							srcRow[di], srcRow[di+1], srcRow[di+2] = uint8(sp.R>>8), uint8(sp.G>>8), uint8(sp.B>>8)
							if embedded {
								alphaRow[x] = uint8(sp.A >> 8)
							}
						}
					}
				}
			case 4:
				switch s := samples.(type) {
				case *image.CMYK:
					copy(srcRow, s.Pix[s.PixOffset(0, y):s.PixOffset(0, y)+w*4])
				case *packedCMYKImage:
					rawRow := s.data[y*s.stride : y*s.stride+w*4]
					if s.inverted {
						for idx := range srcRow[:w*4] {
							srcRow[idx] = ^rawRow[idx]
						}
					} else {
						copy(srcRow, rawRow)
					}
				default:
					extracted := false
					if jpxSrc != nil {
						ok, jerr := jpxSrc.readRowPacked8(ctx, jpxBuf, bounds.Min.Y+y, embedded, &sc.jpxScratch)
						if jerr != nil {
							return false, jerr
						}
						if ok {
							extracted = true
							if embedded {
								for x := range w {
									si, di := x*5, x*4
									srcRow[di], srcRow[di+1], srcRow[di+2], srcRow[di+3] = jpxBuf[si], jpxBuf[si+1], jpxBuf[si+2], jpxBuf[si+3]
									alphaRow[x] = jpxBuf[si+4]
								}
							} else {
								copy(srcRow, jpxBuf[:w*4])
							}
						}
					}
					if !extracted {
						for x := range w {
							var cmyk cmykSample
							var ok bool
							if embedded {
								scSample := samples.At(x, y)
								_, _, _, av := scSample.RGBA()
								alphaRow[x] = uint8((av + 128) / 257)
								cmyk, ok = imageCMYKSample(scSample)
							} else {
								cmyk, ok = imageCMYKAt(samples, x, y)
							}
							if !ok {
								return false, fmt.Errorf("invalid CMYK image samples")
							}
							di := x * 4
							srcRow[di], srcRow[di+1], srcRow[di+2], srcRow[di+3] = uint8(cmyk[0]>>8), uint8(cmyk[1]>>8), uint8(cmyk[2]>>8), uint8(cmyk[3]>>8)
						}
					}
				}
			}
		}
		if mask != nil {
			if !embedded {
				copy(alphaRow, maskRow)
			} else {
				for x := range w {
					a, ma := alphaRow[x], maskRow[x]
					if a == 255 {
						alphaRow[x] = ma
					} else if ma != 255 {
						alphaRow[x] = uint8((uint32(a)*uint32(ma) + 127) / 255)
					}
				}
			}
		}
		if keysPossible {
			switch components {
			case 1:
				lo0, hi0 := keyLo[0], keyHi[0]
				if keyRow != nil {
					for x := range w {
						v0 := int(srcRow[x])
						if v0 >= lo0 && v0 <= hi0 {
							keyRow[x] = 1
						} else {
							keyRow[x] = 0
						}
					}
				} else {
					for x := range w {
						v0 := int(srcRow[x])
						if v0 >= lo0 && v0 <= hi0 {
							alphaRow[x] = 0
						}
					}
				}
			case 3:
				lo0, hi0 := keyLo[0], keyHi[0]
				lo1, hi1 := keyLo[1], keyHi[1]
				lo2, hi2 := keyLo[2], keyHi[2]
				if keyRow != nil {
					for x := range w {
						off := x * 3
						v0, v1, v2 := int(srcRow[off]), int(srcRow[off+1]), int(srcRow[off+2])
						if v0 >= lo0 && v0 <= hi0 && v1 >= lo1 && v1 <= hi1 && v2 >= lo2 && v2 <= hi2 {
							keyRow[x] = 1
						} else {
							keyRow[x] = 0
						}
					}
				} else {
					for x := range w {
						off := x * 3
						v0, v1, v2 := int(srcRow[off]), int(srcRow[off+1]), int(srcRow[off+2])
						if v0 >= lo0 && v0 <= hi0 && v1 >= lo1 && v1 <= hi1 && v2 >= lo2 && v2 <= hi2 {
							alphaRow[x] = 0
						}
					}
				}
			case 4:
				lo0, hi0 := keyLo[0], keyHi[0]
				lo1, hi1 := keyLo[1], keyHi[1]
				lo2, hi2 := keyLo[2], keyHi[2]
				lo3, hi3 := keyLo[3], keyHi[3]
				if keyRow != nil {
					for x := range w {
						off := x * 4
						v0, v1, v2, v3 := int(srcRow[off]), int(srcRow[off+1]), int(srcRow[off+2]), int(srcRow[off+3])
						if v0 >= lo0 && v0 <= hi0 && v1 >= lo1 && v1 <= hi1 && v2 >= lo2 && v2 <= hi2 && v3 >= lo3 && v3 <= hi3 {
							keyRow[x] = 1
						} else {
							keyRow[x] = 0
						}
					}
				} else {
					for x := range w {
						off := x * 4
						v0, v1, v2, v3 := int(srcRow[off]), int(srcRow[off+1]), int(srcRow[off+2]), int(srcRow[off+3])
						if v0 >= lo0 && v0 <= hi0 && v1 >= lo1 && v1 <= hi1 && v2 >= lo2 && v2 <= hi2 && v3 >= lo3 && v3 <= hi3 {
							alphaRow[x] = 0
						}
					}
				}
			}
		}
		if srcXOR != 0 {
			for i := range srcRow {
				srcRow[i] ^= srcXOR
			}
		} else if useDecodeByteLUT {
			switch components {
			case 1:
				l0 := &decodeByteLUT[0]
				for x := range w {
					srcRow[x] = l0[srcRow[x]]
				}
			case 3:
				l0, l1, l2 := &decodeByteLUT[0], &decodeByteLUT[1], &decodeByteLUT[2]
				for x := range w {
					off := x * 3
					srcRow[off] = l0[srcRow[off]]
					srcRow[off+1] = l1[srcRow[off+1]]
					srcRow[off+2] = l2[srcRow[off+2]]
				}
			case 4:
				l0, l1, l2, l3 := &decodeByteLUT[0], &decodeByteLUT[1], &decodeByteLUT[2], &decodeByteLUT[3]
				for x := range w {
					off := x * 4
					srcRow[off] = l0[srcRow[off]]
					srcRow[off+1] = l1[srcRow[off+1]]
					srcRow[off+2] = l2[srcRow[off+2]]
					srcRow[off+3] = l3[srcRow[off+3]]
				}
			}
		}
		if len(matte) != 0 {
			matteState.applyRow(srcRow, alphaRow)
			if keyRow != nil {
				for x := range w {
					if keyRow[x] != 0 {
						alphaRow[x] = 0
					}
				}
			}
		}
		switch {
		case fusedRGB != nil:
			fusedRGB.convertRowRGB8(rgbRow, srcRow)
		case fusedLUT != nil:
			fusedLUT.convertRow8(rgbRow, srcRow)
		case fusedGray1D != nil:
			for x := range w {
				c := fusedGray1D[srcRow[x]]
				off := x * 3
				rgbRow[off], rgbRow[off+1], rgbRow[off+2] = c[0], c[1], c[2]
			}
		default:
			if err := displaySpace.SRGBRow8(rgbRow, srcRow, normIntent); err != nil {
				return false, err
			}
		}
		if streamEnc != nil && streamOpaque {
			if err := streamEnc.WriteRGBRows(ctx, rgbRow, w*3, 1); err != nil {
				return false, err
			}
			continue
		}
		var outRow []byte
		if scaleAcc != nil || streamEnc != nil {
			outRow = rowBuf
		} else {
			outRow = out8.Pix[y*out8.Stride : y*out8.Stride+w*4]
		}
		if hasAlpha {
			for x := range w {
				si, di := x*3, x*4
				outRow[di], outRow[di+1], outRow[di+2], outRow[di+3] = rgbRow[si], rgbRow[si+1], rgbRow[si+2], alphaRow[x]
			}
		} else {
			for x := range w {
				si, di := x*3, x*4
				outRow[di], outRow[di+1], outRow[di+2], outRow[di+3] = rgbRow[si], rgbRow[si+1], rgbRow[si+2], 255
			}
		}
		if streamEnc != nil {
			if err := streamEnc.WriteRGBARows(ctx, rowBuf, w*4, 1, false); err != nil {
				return false, err
			}
		} else if scaleAcc != nil {
			accumulateScaledRow8(out8, rowBuf, xStarts, scaleAcc, y, h, scaleTarget, &scaleDY, &scaleY0, &scaleY1)
		}
	}
	return true, nil
}

// premulNRGBAInPlace 使用与gfxgo一致的精确div255公式将非预乘NRGBA像素缓冲区原地预乘为PixelRGBA8Premul
// 入参: pix 像素缓冲区, stride 行字节跨度, w 宽度, h 高度
func premulNRGBAInPlace(pix []byte, stride, w, h int) {
	for y := 0; y < h; y++ {
		row := pix[y*stride : y*stride+w*4]
		for off := 0; off < w*4; off += 4 {
			a := row[off+3]
			if a == 255 {
				continue
			}
			if a == 0 {
				row[off], row[off+1], row[off+2] = 0, 0, 0
				continue
			}
			ua := uint32(a)
			r := uint32(row[off]) * ua
			g := uint32(row[off+1]) * ua
			b := uint32(row[off+2]) * ua
			row[off] = uint8((r + 1 + (r >> 8)) >> 8)
			row[off+1] = uint8((g + 1 + (g >> 8)) >> 8)
			row[off+2] = uint8((b + 1 + (b >> 8)) >> 8)
		}
	}
}

// downsamplePremultipliedToSurface 按预乘透明度面积加权将8位设备样本图像直接写入池化gfxgo.Surface，跳过中间图像拷贝
// 入参: ctx 取消上下文, src 设备样本源图像, target 目标尺寸
// 返回: *gfxgo.Surface 池化预乘表面, error 缓冲或取消错误
func downsamplePremultipliedToSurface(ctx context.Context, src *deviceSampleImage, target image.Point) (*gfxgo.Surface, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dstW, dstH := target.X, target.Y
	if _, _, err := imageBufferSize(dstW, dstH, 4); err != nil {
		return nil, err
	}
	surf, err := gfxgo.AcquireSurface(dstW, dstH, gfxgo.PixelRGBA8Premul, gfxgo.SRGB())
	if err != nil {
		return nil, err
	}
	clear(surf.Data[:dstH*surf.Stride])
	out8 := &image.NRGBA{Pix: surf.Data[:dstH*surf.Stride], Stride: surf.Stride, Rect: image.Rect(0, 0, dstW, dstH)}
	xStarts := downsampleBounds(srcW, dstW)
	if !src.embedded && src.mask != nil && src.mask.source.Bounds() == b {
		if _, handled, ferr := downsamplePremultipliedMask8(ctx, src, out8, xStarts, b, srcH, dstW, dstH, true); ferr != nil {
			surf.Release()
			return nil, ferr
		} else if handled {
			if err := ctx.Err(); err != nil {
				surf.Release()
				return nil, err
			}
			return surf, nil
		}
	}
	for dy := 0; dy < dstH; dy++ {
		if err := ctx.Err(); err != nil {
			surf.Release()
			return nil, err
		}
		y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
		row8 := out8.Pix[dy*out8.Stride:]
		for dx := 0; dx < dstW; dx++ {
			if dx&255 == 255 {
				if err := ctx.Err(); err != nil {
					surf.Release()
					return nil, err
				}
			}
			x0, x1 := xStarts[dx], xStarts[dx+1]
			var sumR, sumG, sumB, sumA uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					if (sx-x0)&255 == 255 {
						if err := ctx.Err(); err != nil {
							surf.Release()
							return nil, err
						}
					}
					p := src.NRGBA64At(b.Min.X+sx, b.Min.Y+sy)
					a := uint64(p.A >> 8)
					sumR += uint64(p.R>>8) * a
					sumG += uint64(p.G>>8) * a
					sumB += uint64(p.B>>8) * a
					sumA += a
				}
			}
			if sumA == 0 {
				continue
			}
			count := uint64(x1-x0) * uint64(y1-y0)
			r := uint32((sumR + sumA/2) / sumA)
			g := uint32((sumG + sumA/2) / sumA)
			bl := uint32((sumB + sumA/2) / sumA)
			a := uint32((sumA + count/2) / count)
			di := dx * 4
			if a == 255 {
				row8[di], row8[di+1], row8[di+2], row8[di+3] = uint8(r), uint8(g), uint8(bl), 255
			} else if a > 0 {
				pr, pg, pb := r*a, g*a, bl*a
				row8[di] = uint8((pr + 1 + (pr >> 8)) >> 8)
				row8[di+1] = uint8((pg + 1 + (pg >> 8)) >> 8)
				row8[di+2] = uint8((pb + 1 + (pb >> 8)) >> 8)
				row8[di+3] = uint8(a)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		surf.Release()
		return nil, err
	}
	return surf, nil
}

// downsamplePremultipliedImage 按预乘透明度面积加权将设备样本图像缩放到目标尺寸
// 入参: ctx 取消上下文, src 设备样本源图像, target 目标尺寸
// 返回: image.Image 缩放后的非预乘图像, error 缓冲或取消错误
func downsamplePremultipliedImage(ctx context.Context, src *deviceSampleImage, target image.Point) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dstW, dstH := target.X, target.Y
	pixelBytes, shift := 8, uint(0)
	if src.byteExact {
		pixelBytes, shift = 4, 8
	}
	if _, _, err := imageBufferSize(dstW, dstH, pixelBytes); err != nil {
		return nil, err
	}
	xStarts := downsampleBounds(srcW, dstW)
	rect := image.Rect(0, 0, dstW, dstH)
	var out8 *image.NRGBA
	var out16 *image.NRGBA64
	if src.byteExact {
		out8 = image.NewNRGBA(rect)
	} else {
		out16 = image.NewNRGBA64(rect)
	}
	if out8 != nil && !src.embedded && src.mask != nil && src.mask.source.Bounds() == b {
		if fast, handled, err := downsamplePremultipliedMask8(ctx, src, out8, xStarts, b, srcH, dstW, dstH, false); err != nil {
			return nil, err
		} else if handled {
			return fast, ctx.Err()
		}
	}
	for dy := 0; dy < dstH; dy++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
		var row8 []byte
		if out8 != nil {
			row8 = out8.Pix[dy*out8.Stride:]
		}
		for dx := 0; dx < dstW; dx++ {
			if dx&255 == 255 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			x0, x1 := xStarts[dx], xStarts[dx+1]
			var sumR, sumG, sumB, sumA uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					if (sx-x0)&255 == 255 {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
					}
					p := src.NRGBA64At(b.Min.X+sx, b.Min.Y+sy)
					a := uint64(p.A >> shift)
					sumR += uint64(p.R>>shift) * a
					sumG += uint64(p.G>>shift) * a
					sumB += uint64(p.B>>shift) * a
					sumA += a
				}
			}
			if sumA == 0 {
				continue
			}
			count := uint64(x1-x0) * uint64(y1-y0)
			r, g, bl, a := (sumR+sumA/2)/sumA, (sumG+sumA/2)/sumA, (sumB+sumA/2)/sumA, (sumA+count/2)/count
			if out8 != nil {
				row8[dx*4], row8[dx*4+1], row8[dx*4+2], row8[dx*4+3] = uint8(r), uint8(g), uint8(bl), uint8(a)
			} else {
				out16.SetNRGBA64(dx, dy, color.NRGBA64{R: uint16(r), G: uint16(g), B: uint16(bl), A: uint16(a)})
			}
		}
	}
	if out8 != nil {
		return out8, ctx.Err()
	}
	return out16, ctx.Err()
}

// downsamplePremultipliedMask8 为8位精确且含同尺寸灰度或1位紧凑遮罩的图像提供零装箱预乘降采样快路径
// 入参: ctx 取消上下文, src 设备样本源图像, out 目标8位输出图像, xStarts 列区间起止表, b 源边界, srcH 源高, dstW 目标宽, dstH 目标高, premulOut 是否直接写出预乘像素
// 返回: image.Image 输出图像, bool 是否命中快路径, error 取消错误
func downsamplePremultipliedMask8(ctx context.Context, src *deviceSampleImage, out *image.NRGBA, xStarts []int, b image.Rectangle, srcH, dstW, dstH int, premulOut bool) (image.Image, bool, error) {
	maskGray, isGrayMask := src.mask.source.(*image.Gray)
	var maskPacked *packedGrayImage
	var bitA0, bitA1 uint64
	isPacked1Mask := false
	switch ms := src.mask.source.(type) {
	case *packedGrayImage:
		if ms.depth == 1 {
			maskPacked = ms
			isPacked1Mask = true
			bitA0, bitA1 = 0, 255
		}
	case *mappedGrayImage:
		if ms.byteExact && ms.source != nil && ms.source.depth == 1 {
			maskPacked = ms.source
			isPacked1Mask = true
			bitA0 = uint64(ms.lookup[0] >> 8)
			bitA1 = uint64(ms.lookup[1] >> 8)
		}
	}
	if !isGrayMask && !isPacked1Mask {
		return nil, false, nil
	}
	if isPacked1Mask && src.inverted {
		bitA0, bitA1 = 255-bitA0, 255-bitA1
	}
	srcW := b.Dx()
	var ycbcrSrc *image.YCbCr
	var packedRGBSrc *packedRGB8Image
	var nrgbaSrc *image.NRGBA
	var rgbaSrc *image.RGBA
	var graySrc *image.Gray
	var smallLUT [][4]uint8
	var smallW int
	var smallXMap, smallYMap []int
	if src.palette == nil {
		if ys, ok := src.source.(*image.YCbCr); ok && ys.Bounds() == b {
			ycbcrSrc = ys
		} else if pr, ok := src.source.(*packedRGB8Image); ok && pr.rect == b {
			packedRGBSrc = pr
		} else if ns, ok := src.source.(*image.NRGBA); ok && ns.Bounds() == b {
			nrgbaSrc = ns
		} else if rs, ok := src.source.(*image.RGBA); ok && rs.Bounds() == b {
			rgbaSrc = rs
		} else if gs, ok := src.source.(*image.Gray); ok && gs.Bounds() == b {
			graySrc = gs
		}
	}
	if ycbcrSrc == nil && packedRGBSrc == nil && nrgbaSrc == nil && rgbaSrc == nil && graySrc == nil {
		if rs, ok := src.source.(*imageResample); ok && !rs.interpolate {
			ob := rs.source.Bounds()
			ow, oh := ob.Dx(), ob.Dy()
			if ow > 0 && oh > 0 && ow*oh <= 256 {
				smallW = ow
				smallLUT = make([][4]uint8, ow*oh)
				for oy := 0; oy < oh; oy++ {
					for ox := 0; ox < ow; ox++ {
						p := src.combineAlpha(imageNRGBA64At(rs.source, ob.Min.X+ox, ob.Min.Y+oy), 65535)
						smallLUT[oy*ow+ox] = [4]uint8{uint8(p.R >> 8), uint8(p.G >> 8), uint8(p.B >> 8), uint8(p.A >> 8)}
					}
				}
				smallXMap = make([]int, srcW)
				for sx := 0; sx < srcW; sx++ {
					v := int(math.Floor((float64(sx) + 0.5) * float64(ow) / float64(srcW)))
					smallXMap[sx] = min(ow-1, max(0, v))
				}
				smallYMap = make([]int, srcH)
				for sy := 0; sy < srcH; sy++ {
					v := int(math.Floor((float64(sy) + 0.5) * float64(oh) / float64(srcH)))
					smallYMap[sy] = min(oh-1, max(0, v)) * ow
				}
			}
		}
	}
	samplePixel := func(sx, sy int, maskA uint64) (uint64, uint64, uint64, uint64) {
		switch {
		case ycbcrSrc != nil:
			px, py := b.Min.X+sx, b.Min.Y+sy
			r, g, bl := ycbcrToRGB8(ycbcrSrc.Y[ycbcrSrc.YOffset(px, py)], ycbcrSrc.Cb[ycbcrSrc.COffset(px, py)], ycbcrSrc.Cr[ycbcrSrc.COffset(px, py)])
			return uint64(r), uint64(g), uint64(bl), maskA
		case packedRGBSrc != nil:
			off := sy*packedRGBSrc.stride + sx*3
			return uint64(packedRGBSrc.data[off]), uint64(packedRGBSrc.data[off+1]), uint64(packedRGBSrc.data[off+2]), maskA
		case nrgbaSrc != nil:
			off := nrgbaSrc.PixOffset(b.Min.X+sx, b.Min.Y+sy)
			return uint64(nrgbaSrc.Pix[off]), uint64(nrgbaSrc.Pix[off+1]), uint64(nrgbaSrc.Pix[off+2]), maskA
		case rgbaSrc != nil:
			off := rgbaSrc.PixOffset(b.Min.X+sx, b.Min.Y+sy)
			r, g, bl := unpremulRGBA8Pixel(rgbaSrc.Pix[off], rgbaSrc.Pix[off+1], rgbaSrc.Pix[off+2], rgbaSrc.Pix[off+3])
			return uint64(r), uint64(g), uint64(bl), maskA
		case graySrc != nil:
			v := uint64(graySrc.Pix[graySrc.PixOffset(b.Min.X+sx, b.Min.Y+sy)])
			return v, v, v, maskA
		case smallW > 0:
			c := smallLUT[smallYMap[sy]+smallXMap[sx]]
			a := maskA
			if c[3] != 255 {
				a = uint64(uint16(uint32(c[3])*257*uint32(maskA)*257/65535) >> 8)
			}
			return uint64(c[0]), uint64(c[1]), uint64(c[2]), a
		default:
			p := src.NRGBA64At(b.Min.X+sx, b.Min.Y+sy)
			return uint64(p.R >> 8), uint64(p.G >> 8), uint64(p.B >> 8), uint64(p.A >> 8)
		}
	}
	inv := src.inverted
	maskXOR := byte(0)
	skip4 := uint32(0)
	if inv {
		maskXOR = 0xFF
		skip4 = 0xFFFFFFFF
	}
	skipZeroByte := isPacked1Mask && bitA0 == 0
	skipFullByte := isPacked1Mask && bitA1 == 0
	binary01 := isPacked1Mask && ((bitA0 == 0 && bitA1 == 255) || (bitA0 == 255 && bitA1 == 0)) && (ycbcrSrc != nil || nrgbaSrc != nil || rgbaSrc != nil || graySrc != nil)
	byteXOR := byte(0)
	if bitA0 == 255 {
		byteXOR = 0xFF
	}
	shiftX := uint(0)
	if ycbcrSrc != nil {
		switch ycbcrSrc.SubsampleRatio {
		case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
			shiftX = 1
		case image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410:
			shiftX = 2
		}
	}
	cBaseX := b.Min.X >> shiftX
	maxDX := 0
	for dx := 0; dx < dstW; dx++ {
		if span := xStarts[dx+1] - xStarts[dx]; span > maxDX {
			maxDX = span
		}
	}
	maxDY := (srcH + dstH - 1) / dstH
	useU32Div := uint64(maxDX)*uint64(maxDY) <= 65535
	var accStack [1024][4]uint64
	var acc [][4]uint64
	if dstW <= len(accStack) {
		acc = accStack[:dstW]
	} else {
		acc = make([][4]uint64, dstW)
	}
	for dy := 0; dy < dstH; dy++ {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		y0, y1 := int(int64(dy)*int64(srcH)/int64(dstH)), int(int64(dy+1)*int64(srcH)/int64(dstH))
		clear(acc)
		if isGrayMask {
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, true, err
				}
				mOff := maskGray.PixOffset(b.Min.X, b.Min.Y+sy)
				mRow := maskGray.Pix[mOff : mOff+srcW]
				switch {
				case ycbcrSrc != nil:
					py := b.Min.Y + sy
					yRow := ycbcrSrc.Y[ycbcrSrc.YOffset(b.Min.X, py):]
					cOff := ycbcrSrc.COffset(b.Min.X, py)
					cbRow := ycbcrSrc.Cb[cOff:]
					crRow := ycbcrSrc.Cr[cOff:]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						for sx := x0; sx < x1; {
							if sx+4 <= x1 && binary.LittleEndian.Uint32(mRow[sx:]) == skip4 {
								sx += 4
								continue
							}
							a := uint64(mRow[sx] ^ maskXOR)
							if a != 0 {
								ci := ((b.Min.X + sx) >> shiftX) - cBaseX
								r, g, bl := ycbcrToRGB8(yRow[sx], cbRow[ci], crRow[ci])
								sR += uint64(r) * a
								sG += uint64(g) * a
								sB += uint64(bl) * a
								sA += a
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				case packedRGBSrc != nil:
					sRow := packedRGBSrc.data[sy*packedRGBSrc.stride : sy*packedRGBSrc.stride+srcW*3]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						sx := x0
						for ; sx+4 <= x1; sx += 4 {
							mv := binary.LittleEndian.Uint32(mRow[sx:])
							if mv == skip4 {
								continue
							}
							a0 := uint64(byte(mv) ^ maskXOR)
							a1 := uint64(byte(mv>>8) ^ maskXOR)
							a2 := uint64(byte(mv>>16) ^ maskXOR)
							a3 := uint64(byte(mv>>24) ^ maskXOR)
							off := sx * 3
							sR += uint64(sRow[off])*a0 + uint64(sRow[off+3])*a1 + uint64(sRow[off+6])*a2 + uint64(sRow[off+9])*a3
							sG += uint64(sRow[off+1])*a0 + uint64(sRow[off+4])*a1 + uint64(sRow[off+7])*a2 + uint64(sRow[off+10])*a3
							sB += uint64(sRow[off+2])*a0 + uint64(sRow[off+5])*a1 + uint64(sRow[off+8])*a2 + uint64(sRow[off+11])*a3
							sA += a0 + a1 + a2 + a3
						}
						for ; sx < x1; sx++ {
							a := uint64(mRow[sx] ^ maskXOR)
							if a != 0 {
								off := sx * 3
								sR += uint64(sRow[off]) * a
								sG += uint64(sRow[off+1]) * a
								sB += uint64(sRow[off+2]) * a
								sA += a
							}
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				case nrgbaSrc != nil:
					sOff := nrgbaSrc.PixOffset(b.Min.X, b.Min.Y+sy)
					sRow := nrgbaSrc.Pix[sOff : sOff+srcW*4]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						sx := x0
						for ; sx+4 <= x1; sx += 4 {
							mv := binary.LittleEndian.Uint32(mRow[sx:])
							if mv == skip4 {
								continue
							}
							a0 := uint64(byte(mv) ^ maskXOR)
							a1 := uint64(byte(mv>>8) ^ maskXOR)
							a2 := uint64(byte(mv>>16) ^ maskXOR)
							a3 := uint64(byte(mv>>24) ^ maskXOR)
							off := sx * 4
							sR += uint64(sRow[off])*a0 + uint64(sRow[off+4])*a1 + uint64(sRow[off+8])*a2 + uint64(sRow[off+12])*a3
							sG += uint64(sRow[off+1])*a0 + uint64(sRow[off+5])*a1 + uint64(sRow[off+9])*a2 + uint64(sRow[off+13])*a3
							sB += uint64(sRow[off+2])*a0 + uint64(sRow[off+6])*a1 + uint64(sRow[off+10])*a2 + uint64(sRow[off+14])*a3
							sA += a0 + a1 + a2 + a3
						}
						for ; sx < x1; sx++ {
							a := uint64(mRow[sx] ^ maskXOR)
							if a != 0 {
								off := sx * 4
								sR += uint64(sRow[off]) * a
								sG += uint64(sRow[off+1]) * a
								sB += uint64(sRow[off+2]) * a
								sA += a
							}
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				case rgbaSrc != nil:
					sOff := rgbaSrc.PixOffset(b.Min.X, b.Min.Y+sy)
					sRow := rgbaSrc.Pix[sOff : sOff+srcW*4]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						sx := x0
						for ; sx+4 <= x1; sx += 4 {
							mv := binary.LittleEndian.Uint32(mRow[sx:])
							if mv == skip4 {
								continue
							}
							off := sx * 4
							if sRow[off+3]&sRow[off+7]&sRow[off+11]&sRow[off+15] == 255 {
								a0 := uint64(byte(mv) ^ maskXOR)
								a1 := uint64(byte(mv>>8) ^ maskXOR)
								a2 := uint64(byte(mv>>16) ^ maskXOR)
								a3 := uint64(byte(mv>>24) ^ maskXOR)
								sR += uint64(sRow[off])*a0 + uint64(sRow[off+4])*a1 + uint64(sRow[off+8])*a2 + uint64(sRow[off+12])*a3
								sG += uint64(sRow[off+1])*a0 + uint64(sRow[off+5])*a1 + uint64(sRow[off+9])*a2 + uint64(sRow[off+13])*a3
								sB += uint64(sRow[off+2])*a0 + uint64(sRow[off+6])*a1 + uint64(sRow[off+10])*a2 + uint64(sRow[off+14])*a3
								sA += a0 + a1 + a2 + a3
								continue
							}
							for k := range 4 {
								a := uint64(mRow[sx+k] ^ maskXOR)
								if a == 0 {
									continue
								}
								o := off + k*4
								r, g, bl := unpremulRGBA8Pixel(sRow[o], sRow[o+1], sRow[o+2], sRow[o+3])
								sR += uint64(r) * a
								sG += uint64(g) * a
								sB += uint64(bl) * a
								sA += a
							}
						}
						for ; sx < x1; sx++ {
							a := uint64(mRow[sx] ^ maskXOR)
							if a != 0 {
								off := sx * 4
								r, g, bl := unpremulRGBA8Pixel(sRow[off], sRow[off+1], sRow[off+2], sRow[off+3])
								sR += uint64(r) * a
								sG += uint64(g) * a
								sB += uint64(bl) * a
								sA += a
							}
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				case graySrc != nil:
					sOff := graySrc.PixOffset(b.Min.X, b.Min.Y+sy)
					sRow := graySrc.Pix[sOff : sOff+srcW]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sV, sA uint64
						sx := x0
						for ; sx+4 <= x1; sx += 4 {
							mv := binary.LittleEndian.Uint32(mRow[sx:])
							if mv == skip4 {
								continue
							}
							a0 := uint64(byte(mv) ^ maskXOR)
							a1 := uint64(byte(mv>>8) ^ maskXOR)
							a2 := uint64(byte(mv>>16) ^ maskXOR)
							a3 := uint64(byte(mv>>24) ^ maskXOR)
							sV += uint64(sRow[sx])*a0 + uint64(sRow[sx+1])*a1 + uint64(sRow[sx+2])*a2 + uint64(sRow[sx+3])*a3
							sA += a0 + a1 + a2 + a3
						}
						for ; sx < x1; sx++ {
							a := uint64(mRow[sx] ^ maskXOR)
							if a != 0 {
								sV += uint64(sRow[sx]) * a
								sA += a
							}
						}
						acc[dx][0] += sV
						acc[dx][1] += sV
						acc[dx][2] += sV
						acc[dx][3] += sA
					}
				case smallW > 0:
					lutRow := smallLUT[smallYMap[sy]:]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						for sx := x0; sx < x1; {
							if sx+4 <= x1 && binary.LittleEndian.Uint32(mRow[sx:]) == skip4 {
								sx += 4
								continue
							}
							a := uint64(mRow[sx] ^ maskXOR)
							if a != 0 {
								c := lutRow[smallXMap[sx]]
								effA := a
								if c[3] != 255 {
									effA = uint64(uint16(uint32(c[3])*257*uint32(a)*257/65535) >> 8)
								}
								if effA != 0 {
									sR += uint64(c[0]) * effA
									sG += uint64(c[1]) * effA
									sB += uint64(c[2]) * effA
									sA += effA
								}
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				default:
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						for sx := x0; sx < x1; {
							if sx+4 <= x1 && binary.LittleEndian.Uint32(mRow[sx:]) == skip4 {
								sx += 4
								continue
							}
							a := uint64(mRow[sx] ^ maskXOR)
							if a != 0 {
								r, g, bl, effA := samplePixel(sx, sy, a)
								if effA != 0 {
									sR += r * effA
									sG += g * effA
									sB += bl * effA
									sA += effA
								}
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				}
			}
		} else if binary01 {
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, true, err
				}
				mRow := maskPacked.data[sy*maskPacked.stride:]
				switch {
				case ycbcrSrc != nil:
					py := b.Min.Y + sy
					yRow := ycbcrSrc.Y[ycbcrSrc.YOffset(b.Min.X, py):]
					cOff := ycbcrSrc.COffset(b.Min.X, py)
					cbRow := ycbcrSrc.Cb[cOff:]
					crRow := ycbcrSrc.Cr[cOff:]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, cnt uint64
						sx := x0
						for sx < x1 && sx&7 != 0 {
							if ((mRow[sx>>3]^byteXOR)>>uint(7-(sx&7)))&1 != 0 {
								ci := ((b.Min.X + sx) >> shiftX) - cBaseX
								r, g, bl := ycbcrToRGB8(yRow[sx], cbRow[ci], crRow[ci])
								sR += uint64(r)
								sG += uint64(g)
								sB += uint64(bl)
								cnt++
							}
							sx++
						}
						for sx+8 <= x1 {
							bv := mRow[sx>>3] ^ byteXOR
							if bv == 0 {
								sx += 8
								continue
							}
							if bv == 0xFF {
								for k := range 8 {
									p := sx + k
									ci := ((b.Min.X + p) >> shiftX) - cBaseX
									r, g, bl := ycbcrToRGB8(yRow[p], cbRow[ci], crRow[ci])
									sR += uint64(r)
									sG += uint64(g)
									sB += uint64(bl)
								}
								cnt += 8
								sx += 8
								continue
							}
							for bv != 0 {
								bit := bits.LeadingZeros8(bv)
								bv &^= byte(0x80) >> uint(bit)
								p := sx + bit
								ci := ((b.Min.X + p) >> shiftX) - cBaseX
								r, g, bl := ycbcrToRGB8(yRow[p], cbRow[ci], crRow[ci])
								sR += uint64(r)
								sG += uint64(g)
								sB += uint64(bl)
								cnt++
							}
							sx += 8
						}
						for sx < x1 {
							if ((mRow[sx>>3]^byteXOR)>>uint(7-(sx&7)))&1 != 0 {
								ci := ((b.Min.X + sx) >> shiftX) - cBaseX
								r, g, bl := ycbcrToRGB8(yRow[sx], cbRow[ci], crRow[ci])
								sR += uint64(r)
								sG += uint64(g)
								sB += uint64(bl)
								cnt++
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += cnt
					}
				case nrgbaSrc != nil:
					sOff := nrgbaSrc.PixOffset(b.Min.X, b.Min.Y+sy)
					sRow := nrgbaSrc.Pix[sOff : sOff+srcW*4]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, cnt uint64
						sx := x0
						for sx < x1 && sx&7 != 0 {
							if ((mRow[sx>>3]^byteXOR)>>uint(7-(sx&7)))&1 != 0 {
								off := sx * 4
								sR += uint64(sRow[off])
								sG += uint64(sRow[off+1])
								sB += uint64(sRow[off+2])
								cnt++
							}
							sx++
						}
						for sx+8 <= x1 {
							bv := mRow[sx>>3] ^ byteXOR
							if bv == 0 {
								sx += 8
								continue
							}
							if bv == 0xFF {
								base := sx * 4
								for k := 0; k < 32; k += 4 {
									sR += uint64(sRow[base+k])
									sG += uint64(sRow[base+k+1])
									sB += uint64(sRow[base+k+2])
								}
								cnt += 8
								sx += 8
								continue
							}
							for bv != 0 {
								bit := bits.LeadingZeros8(bv)
								bv &^= byte(0x80) >> uint(bit)
								off := (sx + bit) * 4
								sR += uint64(sRow[off])
								sG += uint64(sRow[off+1])
								sB += uint64(sRow[off+2])
								cnt++
							}
							sx += 8
						}
						for sx < x1 {
							if ((mRow[sx>>3]^byteXOR)>>uint(7-(sx&7)))&1 != 0 {
								off := sx * 4
								sR += uint64(sRow[off])
								sG += uint64(sRow[off+1])
								sB += uint64(sRow[off+2])
								cnt++
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += cnt
					}
				case rgbaSrc != nil:
					sOff := rgbaSrc.PixOffset(b.Min.X, b.Min.Y+sy)
					sRow := rgbaSrc.Pix[sOff : sOff+srcW*4]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, cnt uint64
						sx := x0
						for sx < x1 && sx&7 != 0 {
							if ((mRow[sx>>3]^byteXOR)>>uint(7-(sx&7)))&1 != 0 {
								off := sx * 4
								r, g, bl := unpremulRGBA8Pixel(sRow[off], sRow[off+1], sRow[off+2], sRow[off+3])
								sR += uint64(r)
								sG += uint64(g)
								sB += uint64(bl)
								cnt++
							}
							sx++
						}
						for sx+8 <= x1 {
							bv := mRow[sx>>3] ^ byteXOR
							if bv == 0 {
								sx += 8
								continue
							}
							if bv == 0xFF {
								for k := range 8 {
									off := (sx + k) * 4
									r, g, bl := unpremulRGBA8Pixel(sRow[off], sRow[off+1], sRow[off+2], sRow[off+3])
									sR += uint64(r)
									sG += uint64(g)
									sB += uint64(bl)
								}
								cnt += 8
								sx += 8
								continue
							}
							for bv != 0 {
								bit := bits.LeadingZeros8(bv)
								bv &^= byte(0x80) >> uint(bit)
								off := (sx + bit) * 4
								r, g, bl := unpremulRGBA8Pixel(sRow[off], sRow[off+1], sRow[off+2], sRow[off+3])
								sR += uint64(r)
								sG += uint64(g)
								sB += uint64(bl)
								cnt++
							}
							sx += 8
						}
						for sx < x1 {
							if ((mRow[sx>>3]^byteXOR)>>uint(7-(sx&7)))&1 != 0 {
								off := sx * 4
								r, g, bl := unpremulRGBA8Pixel(sRow[off], sRow[off+1], sRow[off+2], sRow[off+3])
								sR += uint64(r)
								sG += uint64(g)
								sB += uint64(bl)
								cnt++
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += cnt
					}
				default:
					sOff := graySrc.PixOffset(b.Min.X, b.Min.Y+sy)
					sRow := graySrc.Pix[sOff : sOff+srcW]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sV, cnt uint64
						sx := x0
						for sx < x1 && sx&7 != 0 {
							if ((mRow[sx>>3]^byteXOR)>>uint(7-(sx&7)))&1 != 0 {
								sV += uint64(sRow[sx])
								cnt++
							}
							sx++
						}
						for sx+8 <= x1 {
							bv := mRow[sx>>3] ^ byteXOR
							if bv == 0 {
								sx += 8
								continue
							}
							if bv == 0xFF {
								sV += uint64(sRow[sx]) + uint64(sRow[sx+1]) + uint64(sRow[sx+2]) + uint64(sRow[sx+3]) +
									uint64(sRow[sx+4]) + uint64(sRow[sx+5]) + uint64(sRow[sx+6]) + uint64(sRow[sx+7])
								cnt += 8
								sx += 8
								continue
							}
							for bv != 0 {
								bit := bits.LeadingZeros8(bv)
								bv &^= byte(0x80) >> uint(bit)
								sV += uint64(sRow[sx+bit])
								cnt++
							}
							sx += 8
						}
						for sx < x1 {
							if ((mRow[sx>>3]^byteXOR)>>uint(7-(sx&7)))&1 != 0 {
								sV += uint64(sRow[sx])
								cnt++
							}
							sx++
						}
						acc[dx][0] += sV
						acc[dx][1] += sV
						acc[dx][2] += sV
						acc[dx][3] += cnt
					}
				}
			}
		} else {
			for sy := y0; sy < y1; sy++ {
				if err := ctx.Err(); err != nil {
					return nil, true, err
				}
				mRow := maskPacked.data[sy*maskPacked.stride:]
				switch {
				case ycbcrSrc != nil:
					py := b.Min.Y + sy
					yRow := ycbcrSrc.Y[ycbcrSrc.YOffset(b.Min.X, py):]
					cOff := ycbcrSrc.COffset(b.Min.X, py)
					cbRow := ycbcrSrc.Cb[cOff:]
					crRow := ycbcrSrc.Cr[cOff:]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						for sx := x0; sx < x1; {
							if sx&7 == 0 && sx+8 <= x1 {
								bv := mRow[sx>>3]
								if (skipZeroByte && bv == 0) || (skipFullByte && bv == 0xFF) {
									sx += 8
									continue
								}
							}
							a := bitA0
							if (mRow[sx>>3]>>uint(7-(sx&7)))&1 != 0 {
								a = bitA1
							}
							if a != 0 {
								ci := ((b.Min.X + sx) >> shiftX) - cBaseX
								r, g, bl := ycbcrToRGB8(yRow[sx], cbRow[ci], crRow[ci])
								sR += uint64(r) * a
								sG += uint64(g) * a
								sB += uint64(bl) * a
								sA += a
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				case nrgbaSrc != nil:
					sRow := nrgbaSrc.Pix[nrgbaSrc.PixOffset(b.Min.X, b.Min.Y+sy):]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						for sx := x0; sx < x1; {
							if sx&7 == 0 && sx+8 <= x1 {
								bv := mRow[sx>>3]
								if (skipZeroByte && bv == 0) || (skipFullByte && bv == 0xFF) {
									sx += 8
									continue
								}
							}
							a := bitA0
							if (mRow[sx>>3]>>uint(7-(sx&7)))&1 != 0 {
								a = bitA1
							}
							if a != 0 {
								off := sx * 4
								sR += uint64(sRow[off]) * a
								sG += uint64(sRow[off+1]) * a
								sB += uint64(sRow[off+2]) * a
								sA += a
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				case graySrc != nil:
					sRow := graySrc.Pix[graySrc.PixOffset(b.Min.X, b.Min.Y+sy):]
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sV, sA uint64
						for sx := x0; sx < x1; {
							if sx&7 == 0 && sx+8 <= x1 {
								bv := mRow[sx>>3]
								if (skipZeroByte && bv == 0) || (skipFullByte && bv == 0xFF) {
									sx += 8
									continue
								}
							}
							a := bitA0
							if (mRow[sx>>3]>>uint(7-(sx&7)))&1 != 0 {
								a = bitA1
							}
							if a != 0 {
								sV += uint64(sRow[sx]) * a
								sA += a
							}
							sx++
						}
						acc[dx][0] += sV
						acc[dx][1] += sV
						acc[dx][2] += sV
						acc[dx][3] += sA
					}
				default:
					for dx := 0; dx < dstW; dx++ {
						x0, x1 := xStarts[dx], xStarts[dx+1]
						var sR, sG, sB, sA uint64
						for sx := x0; sx < x1; {
							if sx&7 == 0 && sx+8 <= x1 {
								bv := mRow[sx>>3]
								if (skipZeroByte && bv == 0) || (skipFullByte && bv == 0xFF) {
									sx += 8
									continue
								}
							}
							var a uint64
							if (mRow[sx>>3]>>uint(7-(sx&7)))&1 == 0 {
								a = bitA0
							} else {
								a = bitA1
							}
							if a != 0 {
								r, g, bl, effA := samplePixel(sx, sy, a)
								if effA != 0 {
									sR += r * effA
									sG += g * effA
									sB += bl * effA
									sA += effA
								}
							}
							sx++
						}
						acc[dx][0] += sR
						acc[dx][1] += sG
						acc[dx][2] += sB
						acc[dx][3] += sA
					}
				}
			}
		}
		rows := uint64(y1 - y0)
		row8 := out.Pix[dy*out.Stride : dy*out.Stride+dstW*4]
		if binary01 {
			if useU32Div {
				var prevCount, prevCountInv uint64
				for dx := 0; dx < dstW; dx++ {
					cnt := acc[dx][3]
					if cnt == 0 {
						continue
					}
					count := uint64(xStarts[dx+1]-xStarts[dx]) * rows
					di := dx * 4
					if cnt == 1 {
						row8[di] = uint8(acc[dx][0])
						row8[di+1] = uint8(acc[dx][1])
						row8[di+2] = uint8(acc[dx][2])
					} else {
						inv := (^uint64(0))/cnt + 1
						half := cnt >> 1
						r, _ := bits.Mul64(acc[dx][0]+half, inv)
						g, _ := bits.Mul64(acc[dx][1]+half, inv)
						bl, _ := bits.Mul64(acc[dx][2]+half, inv)
						row8[di], row8[di+1], row8[di+2] = uint8(r), uint8(g), uint8(bl)
					}
					if count == 1 {
						row8[di+3] = uint8(cnt * 255)
					} else {
						if count != prevCount {
							prevCount = count
							prevCountInv = (^uint64(0))/count + 1
						}
						a, _ := bits.Mul64(cnt*255+(count>>1), prevCountInv)
						row8[di+3] = uint8(a)
					}
				}
			} else {
				for dx := 0; dx < dstW; dx++ {
					cnt := acc[dx][3]
					if cnt == 0 {
						continue
					}
					count := uint64(xStarts[dx+1]-xStarts[dx]) * rows
					di := dx * 4
					row8[di] = uint8((acc[dx][0] + cnt/2) / cnt)
					row8[di+1] = uint8((acc[dx][1] + cnt/2) / cnt)
					row8[di+2] = uint8((acc[dx][2] + cnt/2) / cnt)
					row8[di+3] = uint8((cnt*255 + count/2) / count)
				}
			}
		} else if useU32Div {
			var prevCount, prevCountInv uint64
			for dx := 0; dx < dstW; dx++ {
				sumA := acc[dx][3]
				if sumA == 0 {
					continue
				}
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rows
				di := dx * 4
				if sumA == 1 {
					row8[di] = uint8(acc[dx][0])
					row8[di+1] = uint8(acc[dx][1])
					row8[di+2] = uint8(acc[dx][2])
				} else {
					inv := (^uint64(0))/sumA + 1
					half := sumA >> 1
					r, _ := bits.Mul64(acc[dx][0]+half, inv)
					g, _ := bits.Mul64(acc[dx][1]+half, inv)
					bl, _ := bits.Mul64(acc[dx][2]+half, inv)
					row8[di], row8[di+1], row8[di+2] = uint8(r), uint8(g), uint8(bl)
				}
				if count == 1 {
					row8[di+3] = uint8(sumA)
				} else {
					if count != prevCount {
						prevCount = count
						prevCountInv = (^uint64(0))/count + 1
					}
					a, _ := bits.Mul64(sumA+(count>>1), prevCountInv)
					row8[di+3] = uint8(a)
				}
			}
		} else {
			for dx := 0; dx < dstW; dx++ {
				sumA := acc[dx][3]
				if sumA == 0 {
					continue
				}
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rows
				di := dx * 4
				row8[di] = uint8((acc[dx][0] + sumA/2) / sumA)
				row8[di+1] = uint8((acc[dx][1] + sumA/2) / sumA)
				row8[di+2] = uint8((acc[dx][2] + sumA/2) / sumA)
				row8[di+3] = uint8((sumA + count/2) / count)
			}
		}
		if premulOut {
			premulNRGBAInPlace(row8, dstW*4, dstW, 1)
		}
	}
	return out, true, nil
}

// hashPDFBytes 向资源指纹哈希写入带类型标签和长度前缀的字节序列
// 入参: h 哈希器, tag 类型标签, data 字节切片
func hashPDFBytes(h hash.Hash, tag byte, data []byte) {
	var hdr [9]byte
	hdr[0] = tag
	binary.BigEndian.PutUint64(hdr[1:], uint64(len(data)))
	_, _ = h.Write(hdr[:])
	if len(data) > 0 {
		_, _ = h.Write(data)
	}
}

// hashPDFInt64 向资源指纹哈希写入带类型标签的64位整数
// 入参: h 哈希器, tag 类型标签, v 整数值
func hashPDFInt64(h hash.Hash, tag byte, v int64) {
	var buf [9]byte
	buf[0] = tag
	binary.BigEndian.PutUint64(buf[1:], uint64(v))
	_, _ = h.Write(buf[:])
}

// hashPDFResourceObject 递归规范化PDF对象写入资源指纹哈希，间接引用优先按对象号编码
// 入参: h 哈希器, r 可选阅读器, obj PDF对象, active 活动容器环检测集合
func hashPDFResourceObject(h hash.Hash, r *Reader, obj Object, active map[objectHashNode]struct{}) {
	if obj == nil {
		_, _ = h.Write([]byte{'0'})
		return
	}
	switch v := obj.(type) {
	case Reference:
		if r != nil {
			if norm, err := r.resolveIndirectReference(v); err == nil && norm != (Reference{}) {
				v = norm
			}
		}
		var buf [17]byte
		buf[0] = 'R'
		binary.BigEndian.PutUint64(buf[1:9], uint64(v.Number))
		binary.BigEndian.PutUint64(buf[9:17], uint64(v.Generation))
		_, _ = h.Write(buf[:])
	case Boolean:
		if v {
			_, _ = h.Write([]byte{'T'})
		} else {
			_, _ = h.Write([]byte{'F'})
		}
	case Integer:
		hashPDFInt64(h, 'I', int64(v))
	case Real:
		f := float64(v)
		if f == 0 {
			f = 0
		}
		hashPDFInt64(h, 'D', int64(math.Float64bits(f)))
	case Name:
		hashPDFBytes(h, 'N', []byte(v))
	case String:
		hashPDFBytes(h, 'S', v)
	case Array:
		if len(v) > 0 {
			key := objectHashNode{kind: 1, ptr: reflect.ValueOf(v).Pointer(), n: len(v)}
			if _, exists := active[key]; exists {
				_, _ = h.Write([]byte{'0'})
				return
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		hashPDFInt64(h, 'A', int64(len(v)))
		for _, item := range v {
			hashPDFResourceObject(h, r, item, active)
		}
	case Dictionary:
		if ptr := dictPointer(v); ptr != 0 {
			key := objectHashNode{kind: 2, ptr: ptr}
			if _, exists := active[key]; exists {
				_, _ = h.Write([]byte{'0'})
				return
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		keys := slices.Sorted(maps.Keys(v))
		hashPDFInt64(h, 'M', int64(len(keys)))
		for _, k := range keys {
			hashPDFBytes(h, 'K', []byte(k))
			hashPDFResourceObject(h, r, v[k], active)
		}
	case *Stream:
		if v == nil {
			_, _ = h.Write([]byte{'0'})
			return
		}
		if v.Reference != (Reference{}) {
			hashPDFResourceObject(h, r, v.Reference, active)
			return
		}
		key := objectHashNode{kind: 3, ptr: reflect.ValueOf(v).Pointer()}
		if _, exists := active[key]; exists {
			_, _ = h.Write([]byte{'0'})
			return
		}
		if active == nil {
			active = make(map[objectHashNode]struct{}, 8)
		}
		active[key] = struct{}{}
		defer delete(active, key)
		sum := sha256.Sum256(v.Data)
		hashPDFBytes(h, 'X', sum[:])
		hashPDFResourceObject(h, r, v.Dictionary, active)
	default:
		_, _ = h.Write([]byte{'?'})
	}
}

// captureObjectSnap 提取常见不可变PDF对象快照，复杂字典等无法低成本比对的类型返回false以跳过缓存
// 入参: obj PDF对象
// 返回: uint8 类别(0=nil,1=Name,2=Reference,3=Array), Name 名称, Reference 引用, *Object 数组首元素指针, int 数组长度, bool 是否可快照缓存
func captureObjectSnap(obj Object) (uint8, Name, Reference, *Object, int, bool) {
	switch v := obj.(type) {
	case nil:
		return 0, "", Reference{}, nil, 0, true
	case Name:
		return 1, v, Reference{}, nil, 0, true
	case Reference:
		return 2, "", v, nil, 0, true
	case Array:
		var ptr *Object
		if len(v) > 0 {
			ptr = &v[0]
		}
		return 3, "", Reference{}, ptr, len(v), true
	default:
		return 0, "", Reference{}, nil, 0, false
	}
}

// release 幂等归还解码期间借用的流缓冲、像素表面与CMYK图像句柄
func (l *sampleLease) release() {
	if l.buf != nil {
		releaseStreamBuffer(l.buf)
		l.buf = nil
	}
	if l.surf != nil {
		l.surf.Release()
		l.surf = nil
	}
	if l.cmyk != nil {
		l.cmyk.Release()
		l.cmyk = nil
	}
	l.opaque = false
}

// moveToFront 将已存在缓存项移到LRU链头，调用方须持有互斥锁
// 入参: entry 缓存项
func (c *jbig2GlobalsCache) moveToFront(entry *jbig2GlobalsEntry) {
	if c.head == entry {
		return
	}
	if entry.prev != nil {
		entry.prev.next = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	}
	if c.tail == entry {
		c.tail = entry.prev
	}
	entry.prev = nil
	entry.next = c.head
	if c.head != nil {
		c.head.prev = entry
	}
	c.head = entry
	if c.tail == nil {
		c.tail = entry
	}
}

// evictOverBudget 淘汰最久未使用的JBIG2全局字典直至满足字节预算，调用方须持有互斥锁
func (c *jbig2GlobalsCache) evictOverBudget() {
	for c.used > c.budget && c.tail != nil {
		victim := c.tail
		c.tail = victim.prev
		if c.tail != nil {
			c.tail.next = nil
		} else {
			c.head = nil
		}
		victim.prev, victim.next = nil, nil
		delete(c.entries, victim.ref)
		c.used -= victim.size
	}
}

// getRaw 查询已缓存的JBIG2全局字典原文并刷新LRU顺序
// 入参: ref 全局字典对象引用
// 返回: []byte 原文字节, bool 是否命中
func (c *jbig2GlobalsCache) getRaw(ref Reference) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[ref]
	if !ok || entry.raw == nil {
		return nil, false
	}
	c.moveToFront(entry)
	return entry.raw, true
}

// setRaw 写入JBIG2全局字典原文并按字节预算执行LRU淘汰
// 入参: ref 全局字典对象引用, data 原文字节
func (c *jbig2GlobalsCache) setRaw(ref Reference, data []byte) {
	cost := max(int64(len(data)), 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if cost > c.budget {
		return
	}
	if entry, ok := c.entries[ref]; ok {
		c.used -= entry.size
		entry.raw = data
		entry.size = cost
		c.used += entry.size
		c.moveToFront(entry)
		c.evictOverBudget()
		return
	}
	entry := &jbig2GlobalsEntry{ref: ref, raw: data, size: cost}
	c.entries[ref] = entry
	c.used += entry.size
	c.moveToFront(entry)
	c.evictOverBudget()
}

// getParsed 查询已缓存的JBIG2全局符号字典并刷新LRU顺序
// 入参: ref 全局字典对象引用
// 返回: *jbig2.Globals 已解析字典, bool 是否命中
func (c *jbig2GlobalsCache) getParsed(ref Reference) (*jbig2.Globals, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[ref]
	if !ok || entry.parsed == nil {
		return nil, false
	}
	c.moveToFront(entry)
	return entry.parsed, true
}

// setParsed 写入已解析的JBIG2全局符号字典并按字节预算执行LRU淘汰
// 入参: ref 全局字典对象引用, parsed 已解析字典, rawLen 原始字节长度
func (c *jbig2GlobalsCache) setParsed(ref Reference, parsed *jbig2.Globals, rawLen int) {
	cost := max(int64(rawLen)*2, 4096)
	c.mu.Lock()
	defer c.mu.Unlock()
	if cost > c.budget {
		return
	}
	if entry, ok := c.entries[ref]; ok {
		c.used -= entry.size
		entry.parsed = parsed
		entry.size = max(entry.size, cost)
		c.used += entry.size
		c.moveToFront(entry)
		c.evictOverBudget()
		return
	}
	entry := &jbig2GlobalsEntry{ref: ref, parsed: parsed, size: cost}
	c.entries[ref] = entry
	c.used += entry.size
	c.moveToFront(entry)
	c.evictOverBudget()
}

// RawEncodingInfo 汇总图像流的滤镜链、编码参数、色彩空间及原始流大小，不解码像素；色彩空间为ICCBased时会解码ICC配置流
// 入参: ctx 取消上下文
// 返回: ImageRawEncodingInfo 原始编码信息, error 参数、解析或取消错误
func (i *Image) RawEncodingInfo(ctx context.Context) (ImageRawEncodingInfo, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return ImageRawEncodingInfo{}, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return ImageRawEncodingInfo{}, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return ImageRawEncodingInfo{}, os.ErrClosed
	}
	rawFilters, params, err := i.Stream.filterChain(i.reader)
	if err != nil {
		return ImageRawEncodingInfo{}, err
	}
	info := ImageRawEncodingInfo{
		BitsPerComponent: i.BitsPerComponent,
		Columns:          i.Width,
		RawStreamBytes:   int64(len(i.Stream.Data)),
	}
	if info.BitsPerComponent == 0 && i.ImageMask {
		info.BitsPerComponent = 1
	}
	if len(rawFilters) > 0 {
		info.Filters = make([]Name, len(rawFilters))
		for idx, item := range rawFilters {
			if name, ok := item.(Name); ok {
				info.Filters[idx] = name
			}
		}
		info.TerminalFilter = info.Filters[len(info.Filters)-1]
		info.IsJPEG = info.TerminalFilter == "DCTDecode"
		info.IsJPX = info.TerminalFilter == "JPXDecode"
		info.IsCCITT = info.TerminalFilter == "CCITTFaxDecode"
		info.IsJBIG2 = info.TerminalFilter == "JBIG2Decode"
		info.IsSingleFlate = len(info.Filters) == 1 && info.Filters[0] == "FlateDecode"
	}
	cs := normalizeDeviceColorSpace(i.ColorSpace)
	switch space := cs.(type) {
	case Name:
		info.ColorSpaceName = space
	case Array:
		if len(space) > 0 {
			if headObj, herr := i.reader.resolveOptional(space[0]); herr == nil {
				if name, ok := headObj.(Name); ok {
					info.ColorSpaceName = name
				}
			}
		}
		if info.ColorSpaceName == "ICCBased" && len(space) == 2 && i.reader != nil {
			if profStream, n, perr := i.reader.iccProfileStream(space); perr == nil && profStream != nil {
				info.Colors = int(n)
				if rawICC, derr := i.reader.DecodeStreamContext(ctx, profStream); derr == nil {
					info.ICCProfile = rawICC
				} else if ctx.Err() != nil {
					return ImageRawEncodingInfo{}, ctx.Err()
				}
			}
		}
	}
	if info.Colors == 0 {
		if comps, cerr := i.rawSampleComponents(); cerr == nil {
			info.Colors = comps
		}
	}
	var lastDict Dictionary
	if len(params) > 0 {
		if d, ok := params[len(params)-1].(Dictionary); ok {
			lastDict = d
		}
	}
	switch info.TerminalFilter {
	case "FlateDecode", "LZWDecode":
		info.Predictor = 1
		if lastDict != nil {
			if p, perr := integerDefault(lastDict, "Predictor", 1); perr == nil {
				info.Predictor = int(p)
			}
			if info.Colors == 0 && lastDict["Colors"] != nil {
				if c, cerr := integerDefault(lastDict, "Colors", 1); cerr == nil {
					info.Colors = int(c)
				}
			}
			if info.BitsPerComponent == 0 && lastDict["BitsPerComponent"] != nil {
				if b, berr := integerDefault(lastDict, "BitsPerComponent", 8); berr == nil {
					info.BitsPerComponent = int(b)
				}
			}
			if lastDict["Columns"] != nil {
				if col, cerr := integerDefault(lastDict, "Columns", 1); cerr == nil {
					info.Columns = int(col)
				}
			}
		}
	case "CCITTFaxDecode":
		if lastDict != nil {
			if k, kerr := integerDefault(lastDict, "K", 0); kerr == nil {
				info.CCITTK = int(k)
			}
			if b1, berr := i.reader.resolveOptional(lastDict["BlackIs1"]); berr == nil {
				info.BlackIs1 = b1 == Boolean(true)
			}
			if lastDict["Columns"] != nil {
				if col, cerr := integerDefault(lastDict, "Columns", 1728); cerr == nil {
					info.Columns = int(col)
				}
			}
		}
	}
	info.InvertedCMYKDecode = (info.ColorSpaceName == "DeviceCMYK" || info.ColorSpaceName == "ICCBased" && info.Colors == 4) && i.isInvertedCMYKDecode()
	decodeComps := info.Colors
	if info.TerminalFilter == "FlateDecode" || info.TerminalFilter == "LZWDecode" {
		if comps, cerr := i.rawSampleComponents(); cerr == nil && comps > 0 {
			decodeComps = comps
		}
	}
	info.DefaultDecode = i.isDefaultImageDecode(decodeComps)
	return info, ctx.Err()
}

// isDefaultImageDecode 判断图像Decode数组是否为空或匹配色彩空间默认映射范围
// 入参: components 图像有效分量数
// 返回: bool 是否为默认Decode范围
func (i *Image) isDefaultImageDecode(components int) bool {
	if len(i.Decode) == 0 {
		return true
	}
	if i.ImageMask {
		return i.isDefaultDecodeRange(1)
	}
	cs := normalizeDeviceColorSpace(i.ColorSpace)
	if space, ok := cs.(Array); ok && len(space) > 0 {
		switch space[0] {
		case Name("Indexed"):
			bits := i.BitsPerComponent
			if bits <= 0 {
				return false
			}
			values, ok, err := i.optionalNumberArray(i.Decode, 2)
			return err == nil && ok && values[0] == 0 && values[1] == imageSampleMaximum(bits)
		case Name("Lab"):
			if len(space) != 2 {
				return false
			}
			dictObj, err := i.reader.resolveOptional(space[1])
			if err != nil {
				return false
			}
			dict, ok := dictObj.(Dictionary)
			if !ok {
				return false
			}
			aMin, aMax, bMin, bMax := -100.0, 100.0, -100.0, 100.0
			if ranges, hasRange, rerr := i.optionalNumberArray(dict["Range"], 4); rerr == nil && hasRange {
				aMin, aMax, bMin, bMax = ranges[0], ranges[1], ranges[2], ranges[3]
			}
			values, ok, err := i.optionalNumberArray(i.Decode, 6)
			return err == nil && ok && values[0] == 0 && values[1] == 100 && values[2] == aMin && values[3] == aMax && values[4] == bMin && values[5] == bMax
		}
	}
	if components <= 0 {
		return false
	}
	return i.isDefaultDecodeRange(components)
}

// SoftMaskImageContext 分离提取显式软遮罩图像及可选Matte预混合分量，不解码主图像素
// 无显式软遮罩或为None时返回nil, nil, nil
// 入参: ctx 取消上下文
// 返回: *Image 独立软遮罩图像, []float64 可选Matte数组, error 参数、遮罩字典或取消错误
func (i *Image) SoftMaskImageContext(ctx context.Context) (*Image, []float64, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return nil, nil, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, nil, os.ErrClosed
	}
	if i.SoftMask == nil {
		return nil, nil, nil
	}
	object, err := i.reader.resolveOptional(i.SoftMask)
	if err != nil || object == nil || object == Name("None") {
		return nil, nil, err
	}
	if i.reader == nil {
		return nil, nil, fmt.Errorf("missing image reader")
	}
	mask, err := i.reader.readImage(ctx, object, nil)
	if err != nil {
		return nil, nil, err
	}
	mask.Warning = i.Warning
	mask.Workers = i.Workers
	nestedMask, err := i.reader.Resolve(mask.Mask)
	if err != nil {
		return nil, nil, err
	}
	nestedSoftMask, err := i.reader.Resolve(mask.SoftMask)
	if err != nil {
		return nil, nil, err
	}
	if nestedMask != nil || (nestedSoftMask != nil && nestedSoftMask != Name("None")) || mask.ImageMask || normalizeDeviceColorSpace(mask.ColorSpace) != Name("DeviceGray") {
		return nil, nil, fmt.Errorf("invalid image soft mask dictionary")
	}
	var matte []float64
	value, err := i.reader.Resolve(mask.Stream.Dictionary["Matte"])
	if err != nil {
		return nil, nil, err
	}
	if value != nil {
		cs := normalizeDeviceColorSpace(i.ColorSpace)
		if space, ok := cs.(Array); ok && len(space) > 0 && space[0] == Name("Indexed") {
			return nil, nil, fmt.Errorf("invalid Matte for Indexed image")
		}
		if mask.Width != i.Width || mask.Height != i.Height {
			return nil, nil, fmt.Errorf("invalid image Matte array")
		}
		components, err := i.rawSampleComponents()
		if err != nil {
			return nil, nil, err
		}
		array, ok := value.(Array)
		if !ok || len(array) != components {
			return nil, nil, fmt.Errorf("invalid image Matte array")
		}
		matte = make([]float64, len(array))
		for index, component := range array {
			matte[index], err = i.reader.number(component)
			if err != nil || math.IsNaN(matte[index]) || math.IsInf(matte[index], 0) {
				return nil, nil, fmt.Errorf("invalid image Matte value")
			}
		}
	}
	return mask, matte, ctx.Err()
}

// matches 判断当前图像字段是否与快照完全一致
// 入参: i 当前图像
// 返回: bool 是否完全匹配
func (e *imageResourceKeyEntry) matches(i *Image) bool {
	if e.stream != i.Stream || e.streamRef != i.Stream.Reference || e.dataLen != len(i.Stream.Data) ||
		e.width != i.Width || e.height != i.Height || e.bitsPerComponent != i.BitsPerComponent ||
		e.imageMask != i.ImageMask || e.interpolate != i.Interpolate || e.effectiveColorSpace != i.effectiveColorSpace ||
		e.intent != i.Intent || e.decodeLen != len(i.Decode) {
		return false
	}
	var dataPtr *byte
	if len(i.Stream.Data) > 0 {
		dataPtr = &i.Stream.Data[0]
	}
	if e.dataPtr != dataPtr {
		return false
	}
	var decodePtr *Object
	if len(i.Decode) > 0 {
		decodePtr = &i.Decode[0]
	}
	if e.decodePtr != decodePtr {
		return false
	}
	csK, csN, csR, csP, csL, csOK := captureObjectSnap(i.ColorSpace)
	if !csOK || csK != e.colorSpaceKind || csN != e.colorSpaceName || csR != e.colorSpaceRef || csP != e.colorSpaceArrPtr || csL != e.colorSpaceArrLen {
		return false
	}
	smK, _, smR, _, _, smOK := captureObjectSnap(i.SoftMask)
	if !smOK || (smK != 0 && smK != 2) || smK != e.softMaskKind || smR != e.softMaskRef {
		return false
	}
	mK, _, mR, mP, mL, mOK := captureObjectSnap(i.Mask)
	if !mOK || (mK != 0 && mK != 2 && mK != 3) || mK != e.maskKind || mR != e.maskRef || mP != e.maskArrPtr || mL != e.maskArrLen {
		return false
	}
	return true
}

// ResourceKey 综合对象引用或流摘要、尺寸、有效色彩空间、Decode、遮罩与渲染意图返回单Reader作用域内的稳定资源复用键，单次惰性缓存
// 返回: string 64位十六进制指纹，图像为空时返回空字符串
func (i *Image) ResourceKey() string {
	if i == nil || i.Stream == nil {
		return ""
	}
	if slot := i.resKey; slot != nil {
		if cached := slot.entry.Load(); cached != nil && cached.matches(i) {
			return cached.key
		}
	}
	h := sha256.New()
	if i.Stream.Reference != (Reference{}) {
		hashPDFResourceObject(h, i.reader, i.Stream.Reference, nil)
	} else {
		sum := sha256.Sum256(i.Stream.Data)
		hashPDFBytes(h, 'L', sum[:])
		hashPDFResourceObject(h, i.reader, i.Stream.Dictionary["Filter"], nil)
		hashPDFResourceObject(h, i.reader, i.Stream.Dictionary["DecodeParms"], nil)
	}
	hashPDFInt64(h, 'W', int64(i.Width))
	hashPDFInt64(h, 'H', int64(i.Height))
	hashPDFInt64(h, 'B', int64(i.BitsPerComponent))
	flags := int64(0)
	if i.ImageMask {
		flags |= 1
	}
	if i.Interpolate {
		flags |= 2
	}
	if i.effectiveColorSpace {
		flags |= 4
	}
	hashPDFInt64(h, 'G', flags)
	intent := i.Intent
	if intent == "" && i.Stream.Dictionary != nil {
		if v, err := i.reader.resolveOptional(i.Stream.Dictionary["Intent"]); err == nil {
			if n, ok := v.(Name); ok {
				intent = n
			}
		}
	}
	hashPDFBytes(h, 'P', []byte(normalizeRenderingIntent(intent)))
	hashPDFResourceObject(h, i.reader, i.ColorSpace, nil)
	hashPDFResourceObject(h, i.reader, i.Decode, nil)
	hashPDFResourceObject(h, i.reader, i.SoftMask, nil)
	hashPDFResourceObject(h, i.reader, i.Mask, nil)
	if i.Stream.Dictionary != nil {
		hashPDFResourceObject(h, i.reader, i.Stream.Dictionary["SMaskInData"], nil)
		hashPDFResourceObject(h, i.reader, i.Stream.Dictionary["Matte"], nil)
	}
	key := hex.EncodeToString(h.Sum(nil))
	if slot := i.resKey; slot != nil && slot.entry.Load() == nil {
		csK, csN, csR, csP, csL, csOK := captureObjectSnap(i.ColorSpace)
		smK, _, smR, _, _, smOK := captureObjectSnap(i.SoftMask)
		mK, _, mR, mP, mL, mOK := captureObjectSnap(i.Mask)
		if csOK && smOK && (smK == 0 || smK == 2) && mOK && (mK == 0 || mK == 2 || mK == 3) {
			var dataPtr *byte
			if len(i.Stream.Data) > 0 {
				dataPtr = &i.Stream.Data[0]
			}
			var decodePtr *Object
			if len(i.Decode) > 0 {
				decodePtr = &i.Decode[0]
			}
			slot.entry.CompareAndSwap(nil, &imageResourceKeyEntry{
				key:                 key,
				stream:              i.Stream,
				streamRef:           i.Stream.Reference,
				dataPtr:             dataPtr,
				dataLen:             len(i.Stream.Data),
				width:               i.Width,
				height:              i.Height,
				bitsPerComponent:    i.BitsPerComponent,
				imageMask:           i.ImageMask,
				interpolate:         i.Interpolate,
				effectiveColorSpace: i.effectiveColorSpace,
				intent:              i.Intent,
				colorSpaceKind:      csK,
				colorSpaceName:      csN,
				colorSpaceRef:       csR,
				colorSpaceArrPtr:    csP,
				colorSpaceArrLen:    csL,
				decodePtr:           decodePtr,
				decodeLen:           len(i.Decode),
				softMaskKind:        smK,
				softMaskRef:         smR,
				maskKind:            mK,
				maskRef:             mR,
				maskArrPtr:          mP,
				maskArrLen:          mL,
			})
		}
	}
	return key
}

// HasMask 判断模板、显式、色键及JPEG2000/JXL内嵌遮罩，空引用不构成遮罩
// 不解码像素，也不判断遮罩是否全不透明
// 返回: bool 是否具有生效遮罩, error 引用或遮罩参数错误
func (i *Image) HasMask() (bool, error) {
	if i == nil {
		return false, fmt.Errorf("missing image")
	}
	if i.reader != nil && i.reader.isClosed() {
		return false, os.ErrClosed
	}
	if i.ImageMask {
		return true, nil
	}
	if i.Stream == nil {
		return false, fmt.Errorf("missing image stream")
	}
	mode, err := i.embeddedMaskMode(context.Background())
	if err != nil || mode != 0 {
		return mode != 0, err
	}
	object, _, err := i.maskObject()
	return object != nil, err
}

// HasSoftMask 判断显式及JPEG2000/JXL内嵌软遮罩，不将硬遮罩当作软遮罩
// 返回: bool 是否具有软遮罩, error 引用或遮罩参数错误
func (i *Image) HasSoftMask() (bool, error) {
	return i.HasSoftMaskContext(context.Background())
}

// HasSoftMaskContext 在取消上下文内判断显式及JPEG2000/JXL内嵌软遮罩，不将硬遮罩当作软遮罩
// 入参: ctx 取消上下文
// 返回: bool 是否具有软遮罩, error 引用、遮罩参数或取消错误
func (i *Image) HasSoftMaskContext(ctx context.Context) (bool, error) {
	if ctx == nil {
		return false, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if i == nil {
		return false, fmt.Errorf("missing image")
	}
	if i.reader != nil && i.reader.isClosed() {
		return false, os.ErrClosed
	}
	if i.Stream == nil {
		return false, fmt.Errorf("missing image stream")
	}
	mode, err := i.embeddedMaskMode(ctx)
	if err != nil || mode != 0 {
		return mode != 0, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if i.SoftMask == nil {
		return false, nil
	}
	value, err := i.reader.resolveOptional(i.SoftMask)
	if err != nil {
		return false, err
	}
	return value != nil && value != Name("None"), ctx.Err()
}

// JBIG2File 无损封装可直接复用的单页JBIG2图像及全局段
// 不适合直接复用的图像返回nil，调用DecodeImage可得到已应用颜色与遮罩的像素
// 返回: []byte 完整JBIG2文件, error 解码参数或资源错误
func (i *Image) JBIG2File() ([]byte, error) {
	return i.JBIG2FileContext(context.Background())
}

// validateJBIG2FileHeader 校验PDF内JBIG2流是否含完整文件头，统一处理全局段冲突及严格模式拒收
// 入参: data JBIG2编码数据, hasGlobals 是否配置JBIG2Globals
// 返回: bool 是否含完整文件头, error 冲突或严格模式错误
func (i *Image) validateJBIG2FileHeader(data []byte, hasGlobals bool) (bool, error) {
	if !bytes.HasPrefix(data, jbig2FileHeader[:8]) {
		return false, nil
	}
	if hasGlobals {
		return false, fmt.Errorf("JBIG2 stream with file header cannot use JBIG2Globals")
	}
	if i.Warning == nil {
		return false, fmt.Errorf("JBIG2 stream cannot contain file header")
	}
	i.Warning(Diagnostic{Message: "JBIG2 image contains a complete file header; retaining original file"})
	return true, nil
}

// optionalNumberArray 解析可选定长有限数值数组，兼容未绑定阅读器的直构图像
// 入参: object 数组或引用, count 期望长度
// 返回: []float64 数值数组, bool 是否存在非空定义, error 解析、长度或非有限值错误
func (i *Image) optionalNumberArray(object Object, count int) ([]float64, bool, error) {
	value, err := i.reader.resolveOptional(object)
	if err != nil || value == nil {
		return nil, false, err
	}
	array, ok := value.(Array)
	if !ok || len(array) != count {
		return nil, false, fmt.Errorf("expected %d numbers", count)
	}
	values := make([]float64, count)
	for n, item := range array {
		resolved, err := i.reader.resolveOptional(item)
		if err != nil {
			return nil, false, err
		}
		switch num := resolved.(type) {
		case Integer:
			values[n] = float64(num)
		case Real:
			values[n] = float64(num)
		default:
			return nil, false, fmt.Errorf("expected number")
		}
		if math.IsNaN(values[n]) || math.IsInf(values[n], 0) {
			return nil, false, fmt.Errorf("invalid numeric value")
		}
	}
	return values, true, nil
}

// JBIG2FileContext 无损封装单页JBIG2，前置过滤器与全局段解码期间检查取消
// 入参: ctx 取消上下文
// 返回: []byte 完整JBIG2文件或空值, error 参数、编码或取消错误
func (i *Image) JBIG2FileContext(ctx context.Context) ([]byte, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, os.ErrClosed
	}
	if i.ImageMask || i.BitsPerComponent != 1 || normalizeDeviceColorSpace(i.ColorSpace) != Name("DeviceGray") || len(i.Decode) != 0 || i.Stream.Dictionary["Matte"] != nil {
		return nil, nil
	}
	masked, err := i.HasMask()
	if err != nil || masked {
		return nil, err
	}
	encoded, params, err := i.encodedFileContext(ctx, "JBIG2Decode")
	if err != nil {
		return nil, err
	}
	if encoded == nil {
		return nil, nil
	}
	globalsObj := params["JBIG2Globals"]
	if globalsObj != nil {
		resolved, err := i.reader.resolveOptional(globalsObj)
		if err != nil {
			return nil, err
		}
		if resolved == nil {
			globalsObj = nil
		}
	}
	hasHeader, err := i.validateJBIG2FileHeader(encoded, globalsObj != nil)
	if err != nil {
		return nil, err
	}
	var globals []byte
	if globalsObj != nil {
		globals, err = i.jbig2GlobalsRaw(ctx, globalsObj)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data := encoded
	if !hasHeader {
		data = make([]byte, 0, len(jbig2FileHeader)+len(globals)+len(encoded))
		data = append(data, jbig2FileHeader...)
		data = append(data, globals...)
		data = append(data, encoded...)
	}
	config, err := jbig2.DecodeConfigBytesWithOptions(data, i.jbig2DecodeOptions(ctx))
	if err != nil {
		return nil, err
	}
	if config.Width != i.Width || config.Height != i.Height {
		return nil, fmt.Errorf("JBIG2 dimensions differ from image dictionary")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

// encodedFileContext 解析图像过滤器链，仅解码末级图像编码之前的通用过滤器
// 入参: ctx 取消上下文, terminal 末级图像过滤器
// 返回: []byte 图像编码或空值, Dictionary 末级参数, error 编码或取消错误
func (i *Image) encodedFileContext(ctx context.Context, terminal Name) ([]byte, Dictionary, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	filters, params, err := i.Stream.filterChain(i.reader)
	if err != nil {
		return nil, nil, err
	}
	if len(filters) == 0 || filters[len(filters)-1] != terminal {
		return nil, nil, nil
	}
	data := i.Stream.Data
	if len(filters) > 1 {
		warning := i.Warning
		if warning == nil && i.reader != nil {
			warning = i.reader.warning
		}
		prefix := Stream{Dictionary: Dictionary{"Filter": filters[:len(filters)-1], "DecodeParms": params[:len(params)-1]}, Data: data}
		data, err = prefix.decodeWith(ctx, i.reader, warning)
		if err != nil {
			return nil, nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if data == nil {
		data = []byte{}
	}
	dict, _ := params[len(params)-1].(Dictionary)
	return data, dict, nil
}

// renderingIntent 取得图像有效渲染意图，支持直接构造的图像及间接字典值
// 返回: Name 渲染意图, error 解析或类型错误
func (i *Image) renderingIntent() (Name, error) {
	if i.Intent != "" {
		return normalizeRenderingIntent(i.Intent), nil
	}
	value, err := i.reader.resolveOptional(i.Stream.Dictionary["Intent"])
	if err != nil {
		return "", err
	}
	if value == nil {
		return "RelativeColorimetric", nil
	}
	intent, ok := value.(Name)
	if !ok {
		return "", fmt.Errorf("invalid image rendering intent")
	}
	return normalizeRenderingIntent(intent), nil
}

// DecodeImage 应用Decode映射及颜色空间变换，合成遮罩后返回非预乘透明图像
// 模板图像返回映射后的灰度样本，当前填充色由页面使用方应用
// 异尺寸遮罩按单位方形对齐，输出尺寸取各轴较大的采样数以保留边缘精度
// 返回: image.Image 解码图像, error 错误信息
func (i *Image) DecodeImage() (image.Image, error) {
	return i.DecodeImageContext(context.Background())
}

// DecodeImageContext 解码图像及遮罩，在读取和逐行映射之间检查取消
// 返回图像的后续延迟采样由调用方管理，不持有取消上下文
// 入参: ctx 取消上下文
// 返回: image.Image 解码图像, error 解码或取消错误
func (i *Image) DecodeImageContext(ctx context.Context) (image.Image, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	result, err := i.decodeImage(ctx, nil, false)
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	return result, err
}

// DecodeImage16Context 解码图像及遮罩并保留色彩管理与混合后的16位精度
// 入参: ctx 取消上下文
// 返回: image.Image 解码图像, error 解码或取消错误
func (i *Image) DecodeImage16Context(ctx context.Context) (image.Image, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	result, err := i.decodeImageRows(ctx, nil, false, image.Point{}, nil, nil, nil, true)
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	return result, err
}

// effectiveBitsPerComponent 校验并归一化图像分量位深，模板缺省按一位处理，JPEG2000与JXL按码流精度放行
// 入参: flexibleDepth 末级过滤器是否为JPXDecode或JXLDecode
// 返回: int 生效分量位深, error 非法位深错误
func (i *Image) effectiveBitsPerComponent(flexibleDepth bool) (int, error) {
	if i.ImageMask {
		if i.BitsPerComponent == 0 || i.BitsPerComponent == 1 {
			return 1, nil
		}
		return 0, fmt.Errorf("invalid stencil component depth")
	}
	if flexibleDepth {
		if i.BitsPerComponent < 0 || i.BitsPerComponent > 38 {
			return 0, fmt.Errorf("invalid image component depth")
		}
		return i.BitsPerComponent, nil
	}
	if i.BitsPerComponent != 1 && i.BitsPerComponent != 2 && i.BitsPerComponent != 4 && i.BitsPerComponent != 8 && i.BitsPerComponent != 16 {
		return 0, fmt.Errorf("invalid image component depth")
	}
	return i.BitsPerComponent, nil
}

// jpxChannelDepths 从JPEG2000容器与码流头推导各颜色通道真实位深，供索引与色键范围计算
// 入参: ctx 取消上下文, components 期望颜色通道数, indexed 是否索引色图像
// 返回: []int 各颜色通道真实位深, error 编码、精度或取消错误
func (i *Image) jpxChannelDepths(ctx context.Context, components int, indexed bool) ([]int, error) {
	data, _, err := i.encodedFileContext(ctx, "JPXDecode")
	if err != nil {
		return nil, err
	}
	code, err := jpxCodestream(data)
	if err != nil {
		return nil, err
	}
	_, _, count, err := jpxSize(code)
	if err != nil {
		return nil, err
	}
	mode, err := i.jpxMaskMode(ctx)
	if err != nil {
		return nil, err
	}
	compBits, err := jpxCodestreamDepth(code, count)
	if err != nil {
		return nil, err
	}
	return jpxChannelPrecisions(data, compBits, components, i.Stream.Dictionary["ColorSpace"] != nil, indexed, mode != 0)
}

// DecodeSamples 解码原始图像样本，不应用Decode数组、遮罩或色彩管理
// 返回的灰度值用于样本解释，不代表图像已完成页面合成
// CMYK图像还原DCT分量，取消通用JPEG解码器的Adobe反相处理
// 返回: image.Image 样本图像, error 错误信息
func (i *Image) DecodeSamples() (image.Image, error) {
	return i.DecodeSamplesContext(context.Background())
}

// DecodeSamplesContext 解码原始样本，在流读取及样本处理之间检查取消
// JPEG2000解码过程中可取消，JBIG2内部运算完成后检查取消
// 入参: ctx 取消上下文
// 返回: image.Image 独立原始样本, error 解码或取消错误
func (i *Image) DecodeSamplesContext(ctx context.Context) (image.Image, error) {
	return i.decodeSamplesRowsContext(ctx, image.Point{}, nil)
}

// decodeSamplesRowsContext 解码原始样本，行输出时为JPEG2000保留有界解码窗口
// 入参: ctx 取消上下文, size 像素需求, rows 可选行解码资源
// 返回: image.Image 原始样本, error 解码或取消错误
func (i *Image) decodeSamplesRowsContext(ctx context.Context, size image.Point, rows *imageRowContext) (image.Image, error) {
	samples, lease, err := i.decodeSamplesRowsOwnedContext(ctx, size, rows, false)
	if err != nil {
		return nil, err
	}
	detachSampleLease(samples, &lease)
	lease.release()
	return samples, nil
}

// decodeSamplesRowsOwnedContext 解码原始样本并将可复用池缓冲与表面句柄所有权交由调用方管理，避免色彩转换中间样本产生垃圾堆分配
// 入参: ctx 取消上下文, size 像素需求, rows 可选行解码资源, allowRGBPacked 是否允许8位3通道以紧凑packedRGB8Image返回
// 返回: image.Image 原始样本, sampleLease 关联池化资源句柄, error 解码或取消错误
func (i *Image) decodeSamplesRowsOwnedContext(ctx context.Context, size image.Point, rows *imageRowContext, allowRGBPacked bool) (image.Image, sampleLease, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return nil, sampleLease{}, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return nil, sampleLease{}, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, sampleLease{}, os.ErrClosed
	}
	if i.Width <= 0 || i.Height <= 0 {
		return nil, sampleLease{}, fmt.Errorf("invalid image dimensions")
	}
	var stackFilters [1]Object
	var stackParams [1]Object
	var filters, parameters Array
	var err error
	if singleName, singleDict, fast := i.Stream.fastSingleFilter(i.reader); fast {
		if singleName != "" {
			stackFilters[0] = singleName
			if singleDict != nil {
				stackParams[0] = singleDict
			}
			filters = stackFilters[:]
			parameters = stackParams[:]
		}
	} else {
		filters, parameters, err = i.Stream.filterChain(i.reader)
		if err != nil {
			return nil, sampleLease{}, err
		}
	}
	terminal := Name("")
	var terminalParams Dictionary
	if len(filters) > 0 {
		last := filters[len(filters)-1]
		if last == Name("DCTDecode") || last == Name("JBIG2Decode") || last == Name("JPXDecode") || last == Name("JXLDecode") || last == Name("CCITTFaxDecode") {
			terminal = last.(Name)
			if parameters[len(filters)-1] != nil {
				var ok bool
				terminalParams, ok = parameters[len(filters)-1].(Dictionary)
				if !ok {
					return nil, sampleLease{}, fmt.Errorf("invalid image decode parameters")
				}
			}
			filters = filters[:len(filters)-1]
			parameters = parameters[:len(parameters)-1]
		}
	}
	bits, err := i.effectiveBitsPerComponent(terminal == "JPXDecode" || terminal == "JXLDecode")
	if err != nil {
		return nil, sampleLease{}, err
	}
	if bits != i.BitsPerComponent {
		normalized := *i
		normalized.BitsPerComponent = bits
		i = &normalized
	}
	target := image.Point{}
	if size.X > 0 && size.Y > 0 {
		bounded := boundedSampleSize(i.Width, i.Height, size)
		if bounded.X < i.Width || bounded.Y < i.Height {
			target = bounded
		}
	}
	if terminal == "" && target != (image.Point{}) {
		result, handled, err := i.downsampleRawStreamContext(ctx, filters, parameters, target)
		if handled {
			return result, sampleLease{}, err
		}
		if err != nil {
			return nil, sampleLease{}, err
		}
	}
	data := i.Stream.Data
	var pooled *streamBuffer
	var surf *gfxgo.Surface
	var cmykImg *gfxgo.CMYKImage
	sharedSrc := true
	keepPooled := false
	keepSurf := false
	keepCMYK := false
	defer func() {
		if !keepPooled {
			releaseStreamBuffer(pooled)
		}
		if !keepSurf && surf != nil {
			surf.Release()
		}
		if !keepCMYK && cmykImg != nil {
			cmykImg.Release()
		}
	}()
	if terminal == "" || len(filters) != 0 {
		var expectedHint int64
		if terminal == "" {
			if comps, cerr := i.rawSampleComponents(); cerr == nil {
				if _, exp, serr := imageSampleSize(i.Width, i.Height, comps, i.BitsPerComponent); serr == nil {
					expectedHint = int64(exp)
					if len(parameters) > 0 {
						if lastDict, ok := parameters[len(parameters)-1].(Dictionary); ok {
							if pred, perr := integerDefault(lastDict, "Predictor", 1); perr == nil && pred >= 10 {
								expectedHint += int64(i.Height)
							}
						}
					}
				}
			}
		}
		pooled, data, err = i.Stream.decodePooledChain(ctx, filters, parameters, i.reader, i.Warning, expectedHint)
		if err != nil {
			if terminal == "" {
				recovered, recErr := i.recoverArrayPredictorSamplesContext(ctx, filters, parameters, err)
				if recErr != nil || target == (image.Point{}) {
					return recovered, sampleLease{}, recErr
				}
				ds, derr := downsampleDecodedImage(ctx, recovered, target)
				return ds, sampleLease{}, derr
			}
			return nil, sampleLease{}, err
		}
		sharedSrc = len(filters) == 0 || (len(filters) == 1 && filters[0] == Name("Crypt"))
	}
	var result image.Image
	dimensionsRecovered := false
	downsampled := false
	switch terminal {
	case "CCITTFaxDecode":
		result, err = i.ccittSamplesContext(ctx, data, terminalParams)
	case "DCTDecode":
		result, surf, cmykImg, err = i.jpegSamplesSizeOwnedContext(ctx, data, terminalParams, target)
		if err != nil {
			return nil, sampleLease{}, err
		}
		keepSurf = surf != nil
		keepCMYK = cmykImg != nil
		downsampled = target != (image.Point{})
	case "JBIG2Decode":
		if i.BitsPerComponent != 1 {
			return nil, sampleLease{}, fmt.Errorf("invalid JBIG2 component depth")
		}
		if _, _, err := imageBufferSize(i.Width, i.Height, 1); err != nil {
			return nil, sampleLease{}, err
		}
		globalsObj := terminalParams["JBIG2Globals"]
		if globalsObj != nil {
			resolved, err := i.reader.resolveOptional(globalsObj)
			if err != nil {
				return nil, sampleLease{}, err
			}
			if resolved == nil {
				globalsObj = nil
			}
		}
		if _, err := i.validateJBIG2FileHeader(data, globalsObj != nil); err != nil {
			return nil, sampleLease{}, err
		}
		opts := i.jbig2DecodeOptions(ctx)
		var parsedGlobals *jbig2.Globals
		if globalsObj != nil {
			parsedGlobals, err = i.jbig2GlobalsParsed(ctx, globalsObj, opts)
			if err != nil {
				return nil, sampleLease{}, err
			}
		}
		decoder, err := jbig2.NewDecoderBytesWithParsedGlobalsAndOptions(data, parsedGlobals, opts)
		if err != nil {
			return nil, sampleLease{}, err
		}
		if err := ctx.Err(); err != nil {
			return nil, sampleLease{}, err
		}
		bm, packErr := decoder.DecodePacked()
		if packErr == nil {
			pix := bm.Pix
			if bm.Inverted {
				idx := 0
				for ; idx+8 <= len(pix); idx += 8 {
					binary.LittleEndian.PutUint64(pix[idx:], ^binary.LittleEndian.Uint64(pix[idx:]))
				}
				for ; idx < len(pix); idx++ {
					pix[idx] = ^pix[idx]
				}
			}
			result = &packedGrayImage{
				data:   pix,
				rect:   image.Rect(0, 0, bm.Width, bm.Height),
				stride: bm.Stride,
				depth:  1,
			}
		} else if errors.Is(packErr, jbig2.ErrColorPage) {
			decoder, err = jbig2.NewDecoderBytesWithParsedGlobalsAndOptions(data, parsedGlobals, opts)
			if err != nil {
				return nil, sampleLease{}, err
			}
			result, err = decoder.DecodeNative()
			if err != nil {
				return nil, sampleLease{}, err
			}
		} else {
			return nil, sampleLease{}, packErr
		}
		bounds := result.Bounds()
		if i.Warning != nil && (bounds.Dx() != i.Width || bounds.Dy() != i.Height) {
			info, ok := decoder.GetDocument().GetPageInfo(0)
			if !ok || uint64(info.Width) != uint64(bounds.Dx()) || (info.Height != 0xFFFFFFFF && uint64(info.Height) != uint64(bounds.Dy())) {
				return nil, sampleLease{}, fmt.Errorf("JBIG2 decoded dimensions differ from coded page information")
			}
			if bounds.Dx() <= 0 || bounds.Dy() <= 0 || int64(bounds.Dx()) > int64(imageBufferLimit())/int64(bounds.Dy()) {
				return nil, sampleLease{}, fmt.Errorf("JBIG2 dimensions exceed platform buffer range")
			}
			if err := jbig2SinglePageContext(ctx, data); err != nil {
				return nil, sampleLease{}, err
			}
			i.Warning(Diagnostic{Message: fmt.Sprintf("JBIG2 dimensions differ from image dictionary %dx%d; retaining complete coded image dimensions %dx%d", i.Width, i.Height, bounds.Dx(), bounds.Dy())})
			dimensionsRecovered = true
		}
	case "JPXDecode":
		if pooled != nil && rows != nil {
			owned := make([]byte, len(data))
			copy(owned, data)
			releaseStreamBuffer(pooled)
			pooled = nil
			data = owned
		}
		cmyk := normalizeDeviceColorSpace(i.ColorSpace) == Name("DeviceCMYK")
		result, err = i.jpxSamplesRowsContext(ctx, data, cmyk, size, rows)
		downsampled = size.X > 0 && size.Y > 0
	case "JXLDecode":
		result, err = i.jxlSamplesContext(ctx, data, target)
		downsampled = target != (image.Point{})
	default:
		var borrowed bool
		result, borrowed, err = i.rawSamplesSizeBorrowed(ctx, data, target, pooled, sharedSrc, allowRGBPacked)
		keepPooled = borrowed && err == nil
		downsampled = target != (image.Point{})
	}
	if canceled := ctx.Err(); canceled != nil {
		keepPooled = false
		keepSurf = false
		keepCMYK = false
		return nil, sampleLease{}, canceled
	}
	if err != nil {
		keepPooled = false
		keepSurf = false
		keepCMYK = false
		return nil, sampleLease{}, err
	}
	if !dimensionsRecovered && !downsampled && (result.Bounds().Dx() != i.Width || result.Bounds().Dy() != i.Height) && (i.Warning == nil || terminal != "DCTDecode" && terminal != "JPXDecode" && terminal != "JXLDecode") {
		keepPooled = false
		keepSurf = false
		keepCMYK = false
		return nil, sampleLease{}, fmt.Errorf("decoded image dimensions differ from dictionary")
	}
	if !downsampled && target != (image.Point{}) {
		dst := boundedSampleSize(result.Bounds().Dx(), result.Bounds().Dy(), target)
		if dst.X < result.Bounds().Dx() || dst.Y < result.Bounds().Dy() {
			result, err = downsampleDecodedImage(ctx, result, dst)
			if err != nil {
				keepPooled = false
				keepSurf = false
				keepCMYK = false
				return nil, sampleLease{}, err
			}
			keepPooled = false
			keepSurf = false
			keepCMYK = false
		}
	}
	var lease sampleLease
	if keepPooled {
		lease.buf = pooled
	}
	if keepSurf && surf != nil {
		lease.surf = surf
		lease.opaque = surf.Opaque
	}
	if keepCMYK && cmykImg != nil {
		lease.cmyk = cmykImg
	}
	return result, lease, nil
}

// recoverArrayPredictorSamplesContext 仅在无效参数数组的PNG预测失败且原始样本完整时恢复单层Flate图像
// 入参: ctx 取消上下文, filters 生效过滤器, parameters 已解析参数, originalErr 原解码错误
// 返回: image.Image 精确尺寸的原始样本, error 原错误、校验或取消错误
func (i *Image) recoverArrayPredictorSamplesContext(ctx context.Context, filters, parameters Array, originalErr error) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.Warning == nil || i.reader == nil || len(filters) != 1 || filters[0] != Name("FlateDecode") || len(parameters) != 1 {
		return nil, originalErr
	}
	filter, err := i.reader.Resolve(i.Stream.Dictionary["Filter"])
	if err != nil {
		return nil, err
	}
	if _, ok := filter.(Name); !ok {
		return nil, originalErr
	}
	value, err := i.reader.Resolve(i.Stream.Dictionary["DecodeParms"])
	if err != nil {
		return nil, err
	}
	array, ok := value.(Array)
	if !ok || len(array) != 1 {
		return nil, originalErr
	}
	params, ok := parameters[0].(Dictionary)
	if !ok {
		return nil, originalErr
	}
	predictor, err := integerDefault(params, "Predictor", 1)
	if err != nil || predictor < 10 || predictor > 15 {
		return nil, originalErr
	}
	components, err := i.ColorSpaceComponents()
	if err != nil {
		return nil, err
	}
	for key, expected := range map[Name]int{"Columns": i.Width, "Colors": components, "BitsPerComponent": i.BitsPerComponent} {
		fallback := int64(1)
		if key == "BitsPerComponent" {
			fallback = 8
		}
		actual, err := integerDefault(params, key, fallback)
		if err != nil || actual != int64(expected) {
			return nil, originalErr
		}
	}
	stride, expected, err := imageSampleSize(i.Width, i.Height, components, i.BitsPerComponent)
	if err != nil {
		return nil, originalErr
	}
	if expected >= imageBufferLimit() {
		return nil, originalErr
	}
	sb := acquireStreamBuffer(expected + 64)
	defer releaseStreamBuffer(sb)
	raw, err := gfxgo.DecompressZlibAppend(sb.data[:0], i.Stream.Data)
	sb.data = raw
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	err = normalizeGfxZlibErr(err)
	if err != nil {
		return nil, err
	}
	if len(raw) != expected {
		return nil, originalErr
	}
	invalidFilter := false
	for position := 0; position < len(raw); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if raw[position] > 4 {
			invalidFilter = true
			break
		}
		if len(raw)-position <= stride+1 {
			break
		}
		position += stride + 1
	}
	if !invalidFilter {
		return nil, originalErr
	}
	validation := *i
	validation.Warning = nil
	samples, err := validation.rawSamples(ctx, raw)
	if err != nil {
		return nil, err
	}
	i.Warning(Diagnostic{Message: fmt.Sprintf("image Filter is a Name but DecodeParms is an array; PNG predictor failed, retaining complete unpredicted samples %dx%d with %d components at %d bits", i.Width, i.Height, components, i.BitsPerComponent)})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return samples, nil
}

// jbig2GlobalsRaw 读取并按对象引用缓存JBIG2全局字典流字节
// 入参: ctx 取消上下文, obj JBIG2Globals对象
// 返回: []byte 全局字典字节, error 解析或解码错误
func (i *Image) jbig2GlobalsRaw(ctx context.Context, obj Object) ([]byte, error) {
	ref, isRef := obj.(Reference)
	var cache *jbig2GlobalsCache
	if isRef && i.reader != nil {
		cache = i.reader.ensureJBIG2Globals()
	}
	if isRef && cache != nil {
		if cached, ok := cache.getRaw(ref); ok {
			return cached, nil
		}
	}
	value := obj
	var err error
	if i.reader != nil {
		value, err = i.reader.Resolve(obj)
		if err != nil {
			return nil, err
		}
	} else if isRef {
		return nil, fmt.Errorf("missing reader for JBIG2 globals")
	}
	stream, ok := value.(*Stream)
	if !ok || stream == nil {
		return nil, fmt.Errorf("invalid JBIG2 globals")
	}
	var data []byte
	if i.reader != nil {
		data, err = i.reader.DecodeStreamContext(ctx, stream)
	} else {
		data, err = stream.decodeWith(ctx, nil, i.Warning)
	}
	if err != nil {
		return nil, err
	}
	if isRef && cache != nil {
		cache.setRaw(ref, data)
	}
	return data, nil
}

// jbig2GlobalsParsed 解析并按对象引用缓存可复用的JBIG2全局符号字典
// 入参: ctx 取消上下文, obj JBIG2Globals对象, opts 解码选项
// 返回: *jbig2.Globals 已解析全局字典, error 解析错误
func (i *Image) jbig2GlobalsParsed(ctx context.Context, obj Object, opts *jbig2.DecodeOptions) (*jbig2.Globals, error) {
	ref, isRef := obj.(Reference)
	var cache *jbig2GlobalsCache
	if isRef && i.reader != nil {
		cache = i.reader.ensureJBIG2Globals()
	}
	if isRef && cache != nil {
		if cached, ok := cache.getParsed(ref); ok {
			return cached, nil
		}
	}
	raw, err := i.jbig2GlobalsRaw(ctx, obj)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	parsed, err := jbig2.ParseGlobalsWithOptions(raw, opts)
	if err != nil {
		return nil, err
	}
	if isRef && cache != nil {
		cache.setParsed(ref, parsed, len(raw))
	}
	return parsed, nil
}

// jbig2DecodeOptions 构造带上下文取消与并发度的JBIG2解码选项
// 入参: ctx 取消上下文
// 返回: *jbig2.DecodeOptions 解码选项
func (i *Image) jbig2DecodeOptions(ctx context.Context) *jbig2.DecodeOptions {
	workers := i.Workers
	if workers <= 0 && i.reader != nil {
		workers = i.reader.decodeWorkers
	}
	return &jbig2.DecodeOptions{
		Context: ctx,
		Workers: workers,
	}
}

// decodeImage 共用解码、遮罩和预混合恢复流程，按需保留颜色分量
// 入参: ctx 取消上下文, target 可选分量输出, sampled 是否按需访问设备色分量
// 返回: image.Image 显示图像，分量模式下为空, error 解码错误
func (i *Image) decodeImage(ctx context.Context, target *ImageComponents, sampled bool) (image.Image, error) {
	return i.decodeImageSize(ctx, target, sampled, image.Point{})
}

// decodeImageSize 共用颜色和遮罩解释，按显式像素需求对主图、遮罩及索引色分级降采样
// 入参: ctx 取消上下文, target 可选分量输出, sampled 延迟分量采样, size 显式像素需求
// 返回: image.Image 显示图像，分量模式下为空, error 解码错误
func (i *Image) decodeImageSize(ctx context.Context, target *ImageComponents, sampled bool, size image.Point) (image.Image, error) {
	return i.decodeImageOutput(ctx, target, sampled, size, nil)
}

// decodeImageForRenderOwned 面向8位页面光栅化路径解码图像并移交可池化表面句柄，供整页渲染结束后统一归还
// 入参: ctx 取消上下文, size 可选目标像素尺寸
// 返回: image.Image 适配渲染的像素图像, *gfxgo.Surface 关联池化表面句柄, bool 表面是否可直接作为渲染源, error 解码错误
func (i *Image) decodeImageForRenderOwned(ctx context.Context, size image.Point) (image.Image, *gfxgo.Surface, bool, error) {
	if ctx == nil {
		return nil, nil, false, fmt.Errorf("invalid image context")
	}
	var ownedSurf *gfxgo.Surface
	var direct bool
	img, err := i.decodeImageRowsOwned(ctx, nil, false, size, nil, nil, nil, false, &ownedSurf, &direct)
	if err != nil {
		if ownedSurf != nil {
			ownedSurf.Release()
		}
		return nil, nil, false, err
	}
	return img, ownedSurf, direct, nil
}

// decodeImageOutput 共用颜色、遮罩及分量解释，可按行写出校准色图像
// 入参: ctx 取消上下文, target 可选分量输出, sampled 延迟分量采样, size 显式像素需求, writer 可选PNG输出流
// 返回: image.Image 显示图像，分量或行输出模式下为空, error 解码或写入错误
func (i *Image) decodeImageOutput(ctx context.Context, target *ImageComponents, sampled bool, size image.Point, writer io.Writer) (image.Image, error) {
	var rows *imageRowContext
	if writer != nil {
		rows = &imageRowContext{}
		defer rows.close()
	}
	result, err := i.decodeImageRows(ctx, target, sampled, size, writer, rows, nil, false)
	if err != nil || result == nil || writer == nil {
		return result, err
	}
	return nil, EncodePNG(ctx, writer, result)
}

// decodeImageRows 共用颜色和遮罩处理，行输出及其遮罩共享解码资源
// 入参: ctx 取消上下文, target 可选分量输出, sampled 延迟分量采样, size 像素需求, writer 可选PNG输出流, rows 可选行解码资源, probe 可选遮罩不透明单遍探测, force16 是否强制保留16位输出精度
// 返回: image.Image 显示图像，直接输出时为空, error 解码或写入错误
func (i *Image) decodeImageRows(ctx context.Context, target *ImageComponents, sampled bool, size image.Point, writer io.Writer, rows *imageRowContext, probe *maskOpaqueProbe, force16 bool) (image.Image, error) {
	return i.decodeImageRowsOwned(ctx, target, sampled, size, writer, rows, probe, force16, nil, nil)
}

// decodeImageRowsOwned 共用颜色和遮罩处理并在调用方接管时零拷贝移交底层池化gfxgo.Surface所有权
// 入参: ctx 取消上下文, target 可选分量输出, sampled 延迟分量采样, size 像素需求, writer 可选PNG输出流, rows 可选行解码资源, probe 可选遮罩不透明单遍探测, force16 是否强制保留16位输出精度, outSurf 可选接收池化表面指针, outSurfDirect 可选直通渲染表面标记
// 返回: image.Image 显示图像，直接输出时为空, error 解码或写入错误
func (i *Image) decodeImageRowsOwned(ctx context.Context, target *ImageComponents, sampled bool, size image.Point, writer io.Writer, rows *imageRowContext, probe *maskOpaqueProbe, force16 bool, outSurf **gfxgo.Surface, outSurfDirect *bool) (image.Image, error) {
	if i == nil || i.Stream == nil {
		return nil, fmt.Errorf("missing image source")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, os.ErrClosed
	}
	if i.Width <= 0 || i.Height <= 0 {
		return nil, fmt.Errorf("invalid image dimensions")
	}
	filters, _, err := i.Stream.filterChain(i.reader)
	if err != nil {
		return nil, err
	}
	isJPX := len(filters) != 0 && filters[len(filters)-1] == Name("JPXDecode")
	isJXL := len(filters) != 0 && filters[len(filters)-1] == Name("JXLDecode")
	bits, err := i.effectiveBitsPerComponent(isJPX || isJXL)
	if err != nil {
		return nil, err
	}
	if isJXL && bits == 0 {
		data, _, jerr := i.encodedFileContext(ctx, "JXLDecode")
		if jerr != nil {
			return nil, jerr
		}
		info, jerr := i.jxlInfoContext(ctx, data)
		if jerr != nil {
			return nil, jerr
		}
		bits = jxlBitDepth(info.BitDepth)
	}
	normalizedSpace := normalizeDeviceColorSpace(i.ColorSpace)
	_, wasArray := i.ColorSpace.(Array)
	_, isName := normalizedSpace.(Name)
	if bits != i.BitsPerComponent || wasArray && isName {
		normalized := *i
		normalized.BitsPerComponent = bits
		normalized.ColorSpace = normalizedSpace
		i = &normalized
	}
	if target == nil && !i.ImageMask && i.reader != nil {
		none, err := i.reader.colorSpaceNoneContext(ctx, i.ColorSpace, i.effectiveColorSpace)
		if err != nil {
			return nil, err
		}
		if none {
			if _, _, err := imageBufferSize(i.Width, i.Height, 8); err != nil {
				return nil, err
			}
			return &emptySampleImage{rect: image.Rect(0, 0, i.Width, i.Height)}, nil
		}
	}
	palette, err := i.paletteContext(ctx)
	if err != nil {
		return nil, err
	}
	components := 0
	var calibrated *calRGBSpace
	var lab *labSpace
	var profile *iccColorSpace
	var separation *separationSpace
	var deviceN *deviceNSpace
	switch i.ColorSpace {
	case Name("DeviceGray"):
		components = 1
	case Name("DeviceRGB"):
		components = 3
	case Name("DeviceCMYK"):
		components = 4
	}
	if space, ok := i.ColorSpace.(Array); ok && len(space) == 2 && space[0] == Name("CalRGB") {
		calibrated, err = i.reader.readCalRGB(space)
		if err != nil {
			return nil, err
		}
		components = 3
	}
	if space, ok := i.ColorSpace.(Array); ok && len(space) == 2 && space[0] == Name("Lab") {
		lab, err = i.reader.readLab(space)
		if err != nil {
			return nil, err
		}
		components = 3
	}
	if space, ok := i.ColorSpace.(Array); ok && len(space) == 2 && space[0] == Name("CalGray") {
		calibrated, err = i.reader.readCalGray(space)
		if err != nil {
			return nil, err
		}
		components = 1
	}
	if space, ok := i.ColorSpace.(Array); ok && len(space) == 2 && space[0] == Name("ICCBased") {
		profile, err = i.reader.readICCSourceSpaceContext(ctx, space, i.effectiveColorSpace)
		if err != nil {
			return nil, err
		}
		components = profile.components()
	}
	if space, ok := i.ColorSpace.(Array); ok && len(space) == 4 && space[0] == Name("Separation") {
		separation, err = i.reader.readSeparationSpaceContext(ctx, space, i.effectiveColorSpace, 0)
		if err != nil {
			return nil, err
		}
		components = 1
	}
	if i.ImageMask {
		components = 1
	}
	if space, ok := i.ColorSpace.(Array); ok && len(space) > 0 && space[0] == Name("DeviceN") {
		deviceN, err = i.reader.readDeviceNSpaceContext(ctx, space, i.effectiveColorSpace, 0)
		if err != nil {
			return nil, err
		}
		components = deviceN.components
	}
	if palette != nil {
		components = 1
	}
	if components == 0 {
		return nil, &UnsupportedError{Feature: "image color space"}
	}
	var displaySpace *ColorSpace
	ensureDisplaySpace := func() (*ColorSpace, error) {
		if displaySpace != nil {
			return displaySpace, nil
		}
		if palette != nil || deviceN != nil || separation != nil || lab != nil {
			return nil, nil
		}
		if calibrated != nil {
			var cerr error
			displaySpace, cerr = calibratedSpaceFrom(calibrated, components == 1)
			if cerr != nil {
				return nil, cerr
			}
			return displaySpace, nil
		}
		displaySpace = &ColorSpace{Model: deviceModelName(components), profile: profile}
		return displaySpace, nil
	}
	embeddedMask, err := i.embeddedMaskMode(ctx)
	if err != nil {
		return nil, err
	}
	if embeddedMask == 2 && palette != nil {
		return nil, fmt.Errorf("invalid Matte for Indexed image")
	}
	intent, err := i.renderingIntent()
	if err != nil {
		return nil, err
	}
	var rangesBuf [8]float64
	var limitsBuf [8]float64
	var ranges []float64
	if components*2 <= len(rangesBuf) {
		ranges = rangesBuf[:components*2]
	} else {
		ranges = make([]float64, components*2)
	}
	for c := 0; c < components; c++ {
		ranges[c*2+1] = 1
	}
	if lab != nil {
		ranges[0], ranges[1] = 0, 100
		ranges[2], ranges[3], ranges[4], ranges[5] = lab.rangeAB[0], lab.rangeAB[1], lab.rangeAB[2], lab.rangeAB[3]
	}
	if profile != nil {
		bounds := profile.sourceRanges()
		copy(ranges, bounds[:components*2])
	}
	var channelDepths []int
	var channelMaxima []float64
	if isJPX {
		needDepth := palette != nil
		if !needDepth && embeddedMask == 0 && i.Mask != nil {
			maskObj, err := i.reader.resolveOptional(i.Mask)
			if err != nil {
				return nil, err
			}
			_, needDepth = maskObj.(Array)
		}
		if needDepth {
			channelDepths, err = i.jpxChannelDepths(ctx, components, palette != nil)
			if err != nil {
				return nil, err
			}
			maxBits := 0
			channelMaxima = make([]float64, len(channelDepths))
			for c, depth := range channelDepths {
				maxBits = max(maxBits, depth)
				channelMaxima[c] = imageSampleMaximum(depth)
			}
			if maxBits != 0 {
				bits = maxBits
				if bits != i.BitsPerComponent {
					normalized := *i
					normalized.BitsPerComponent = bits
					i = &normalized
				}
			}
		}
	}
	var limits []float64
	if len(ranges) <= len(limitsBuf) {
		limits = limitsBuf[:len(ranges)]
		copy(limits, ranges)
	} else {
		limits = append([]float64(nil), ranges...)
	}
	if palette != nil {
		ranges[1] = imageSampleMaximum(bits)
	}
	defaultDecode := true
	decode := i.Decode
	if len(decode) != 0 && !i.ImageMask && isJPX {
		decode = nil
	}
	if len(decode) != 0 {
		if len(decode) != len(ranges) {
			if i.Warning == nil {
				return nil, fmt.Errorf("invalid image Decode array")
			}
			if len(decode) < len(ranges) {
				i.Warning(Diagnostic{Message: "image Decode array too short; using default component ranges"})
				decode = nil
			} else {
				i.Warning(Diagnostic{Message: "image Decode array too long; retaining declared color component ranges"})
				decode = decode[:len(ranges)]
			}
		}
		for n, value := range decode {
			resolved, err := i.reader.resolveOptional(value)
			if err != nil {
				return nil, fmt.Errorf("invalid image Decode value")
			}
			var v float64
			switch num := resolved.(type) {
			case Integer:
				v = float64(num)
			case Real:
				v = float64(num)
			default:
				return nil, fmt.Errorf("invalid image Decode value")
			}
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("invalid image Decode value")
			}
			defaultDecode = defaultDecode && v == ranges[n]
			ranges[n] = v
		}
	}
	if target != nil || writer != nil {
		size = image.Point{}
	}
	var maskImage *Image
	var keys, matte []float64
	var inverted bool
	if embeddedMask == 0 {
		var soft bool
		maskImage, keys, soft, matte, err = i.prepareMask(ctx, components, channelDepths, palette != nil)
		if err != nil {
			return nil, err
		}
		inverted = !soft
	}
	fullW, fullH := i.Width, i.Height
	if maskImage != nil {
		fullW, fullH = max(fullW, maskImage.Width), max(fullH, maskImage.Height)
	}
	outSize := image.Point{}
	if size.X > 0 && size.Y > 0 {
		candidate := scaledImageSize(fullW, fullH, size)
		if candidate.X < fullW || candidate.Y < fullH {
			outSize = candidate
		}
	}
	var mask *imageResample
	if maskImage != nil {
		maskSize := image.Point{}
		if outSize != (image.Point{}) {
			if len(matte) != 0 {
				maskSize = boundedSampleSize(maskImage.Width, maskImage.Height, outSize)
			} else {
				alignW := max(i.Width, outSize.X)
				alignH := max(i.Height, outSize.Y)
				if maskImage.Width > alignW || maskImage.Height > alignH {
					maskSize = boundedSampleSize(maskImage.Width, maskImage.Height, image.Pt(alignW, alignH))
				}
			}
		}
		maskProbe := maskOpaqueProbe{inverted: inverted}
		decoded, err := maskImage.decodeImageRows(ctx, nil, false, maskSize, nil, rows, &maskProbe, false)
		if err != nil {
			return nil, err
		}
		var opaque bool
		if maskProbe.known {
			opaque = maskProbe.opaque
		} else {
			opaque, err = imageMaskOpaque(ctx, decoded, inverted)
			if err != nil {
				return nil, err
			}
		}
		if opaque {
			matte = nil
			if size.X > 0 && size.Y > 0 {
				candidate := scaledImageSize(i.Width, i.Height, size)
				if candidate.X < i.Width || candidate.Y < i.Height {
					outSize = candidate
				} else {
					outSize = image.Point{}
				}
			}
		} else {
			mask = &imageResample{source: decoded, bounds: decoded.Bounds(), interpolate: maskImage.Interpolate}
		}
	}
	deferScale := outSize != (image.Point{}) && (mask != nil && len(matte) == 0 || len(keys) != 0 || embeddedMask == 1)
	sampleSize := outSize
	if deferScale || palette != nil {
		sampleSize = image.Point{}
	}
	allowRGBPacked := target == nil && components == 3 && bits == 8 && (calibrated != nil || lab != nil || !defaultDecode || len(keys) != 0 || len(matte) != 0 || (deferScale && mask != nil && embeddedMask == 0) || (profile != nil && !(intent != "AbsoluteColorimetric" && profile.exactSRGB8())))
	samples, lease, err := i.decodeSamplesRowsOwnedContext(ctx, sampleSize, rows, allowRGBPacked)
	if err != nil {
		return nil, err
	}
	defer lease.release()
	if embeddedMask == 2 {
		if parsed, ok, err := i.optionalNumberArray(i.Stream.Dictionary["Matte"], components); err != nil {
			if isJXL {
				return nil, fmt.Errorf("invalid JXL Matte: %w", err)
			}
			return nil, fmt.Errorf("invalid JPEG2000 Matte: %w", err)
		} else if ok {
			matte = parsed
		} else {
			matte = make([]float64, components)
		}
	}
	sampleHasAlpha := false
	if outSize != (image.Point{}) && !deferScale && palette != nil && len(keys) == 0 && embeddedMask == 0 && len(matte) == 0 {
		sb := samples.Bounds()
		if sb.Dx() > outSize.X || sb.Dy() > outSize.Y {
			dst := boundedSampleSize(sb.Dx(), sb.Dy(), outSize)
			var expanded image.Image
			expanded, sampleHasAlpha, err = downsampleIndexedImage(ctx, samples, palette, ranges[0], ranges[1], dst)
			if err != nil {
				return nil, err
			}
			samples = expanded
			lease.release()
			palette = nil
			components = 3
			defaultDecode = true
			calibrated, lab, profile, separation, deviceN = nil, nil, nil, nil, nil
			ranges = []float64{0, 1, 0, 1, 0, 1}
			limits = []float64{0, 1, 0, 1, 0, 1}
			displaySpace = &ColorSpace{Model: "DeviceRGB"}
		}
	}
	bounds := samples.Bounds()
	var scaleTarget image.Point
	if outSize != (image.Point{}) && !deferScale {
		if mask == nil {
			targetSize := boundedSampleSize(bounds.Dx(), bounds.Dy(), outSize)
			bounds = image.Rect(0, 0, targetSize.X, targetSize.Y)
		} else {
			bounds = image.Rect(0, 0, outSize.X, outSize.Y)
		}
		if palette == nil && len(keys) == 0 && (samples.Bounds().Dx() > bounds.Dx() || samples.Bounds().Dy() > bounds.Dy()) {
			dst := boundedSampleSize(samples.Bounds().Dx(), samples.Bounds().Dy(), bounds.Size())
			samples, err = downsampleDecodedImageMode(ctx, samples, dst, embeddedMask == 2)
			if err != nil {
				return nil, err
			}
			lease.release()
		}
		if mask != nil && (mask.source.Bounds().Dx() > bounds.Dx() || mask.source.Bounds().Dy() > bounds.Dy()) {
			dst := boundedSampleSize(mask.source.Bounds().Dx(), mask.source.Bounds().Dy(), bounds.Size())
			scaledMask, err := downsampleDecodedImage(ctx, mask.source, dst)
			if err != nil {
				return nil, err
			}
			mask.source = scaledMask
			mask.bounds = scaledMask.Bounds()
		}
	} else {
		if mask != nil {
			bounds = image.Rect(0, 0, max(bounds.Dx(), mask.Bounds().Dx()), max(bounds.Dy(), mask.Bounds().Dy()))
		}
		if deferScale {
			candidate := scaledImageSize(bounds.Dx(), bounds.Dy(), size)
			if candidate.X < bounds.Dx() || candidate.Y < bounds.Dy() {
				scaleTarget = candidate
			}
		}
	}
	if target == nil && (i.ColorSpace == Name("DeviceGray") && !i.ImageMask || rows != nil && i.ImageMask) && embeddedMask == 0 && mask == nil && len(keys) == 0 && len(matte) == 0 {
		gray, opaqueKnown, opaque, err := decodeGrayImageOpaqueContext(ctx, samples, ranges[0], ranges[1], probe != nil, probe != nil && probe.inverted)
		if err != nil {
			return nil, err
		}
		if gray != nil {
			if mg, ok := gray.(*mappedGrayImage); ok {
				detachSampleLease(mg.source, &lease)
			} else if gray == samples {
				if outSurf != nil && lease.surf != nil && !i.ImageMask {
					*outSurf = lease.surf
					if outSurfDirect != nil {
						*outSurfDirect = true
					}
					lease.surf = nil
					detachSampleLease(samples, &lease)
				} else {
					detachSampleLease(samples, &lease)
				}
			}
			if probe != nil && opaqueKnown {
				probe.known = true
				probe.opaque = opaque
			}
			return gray, nil
		}
	}
	if samples.Bounds() != bounds {
		switch samples.(type) {
		case *image.NRGBA, *image.NRGBA64:
			samples = &deviceSampleImage{source: samples, byteExact: imageByteExact(samples), embedded: sampleHasAlpha}
		}
		samples = &imageResample{source: samples, bounds: bounds, interpolate: i.Interpolate && palette == nil && len(keys) == 0}
	}
	if mask != nil {
		mask.bounds = bounds
	}
	if target == nil && calibrated == nil && lab == nil && (profile == nil || (components == 3 && intent != "AbsoluteColorimetric" && profile.exactSRGB8())) && separation == nil && deviceN == nil && components != 4 && len(keys) == 0 && len(matte) == 0 && defaultDecode {
		byteExact := imageByteExact(samples)
		if mask != nil {
			byteExact = byteExact && imageByteExact(mask)
		}
		if palette != nil {
			for _, c := range palette.colors {
				if c.R%257 != 0 || c.G%257 != 0 || c.B%257 != 0 || c.A%257 != 0 {
					byteExact = false
					break
				}
			}
		}
		if palette != nil && !byteExact && !force16 && bits <= 8 && imageSource8Bit(samples) && (mask == nil || imageSource8Bit(mask)) {
		} else {
			pixelBytes := 4
			if !byteExact {
				pixelBytes = 8
			}
			if palette == nil && mask == nil && embeddedMask == 0 && !sampleHasAlpha && scaleTarget == (image.Point{}) && !i.ImageMask && bounds.Min == (image.Point{}) {
				switch samples.(type) {
				case *image.NRGBA, *image.RGBA, *image.Gray:
					if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), pixelBytes); err != nil {
						return nil, err
					}
					if outSurf != nil && lease.surf != nil {
						*outSurf = lease.surf
						if outSurfDirect != nil {
							*outSurfDirect = true
						}
						lease.surf = nil
						detachSampleLease(samples, &lease)
					} else {
						detachSampleLease(samples, &lease)
					}
					return samples, nil
				}
			}
			composed := &deviceSampleImage{source: samples, mask: mask, inverted: inverted, palette: palette, maximum: imageSampleMaximum(bits), byteExact: byteExact, embedded: embeddedMask != 0 || sampleHasAlpha}
			if scaleTarget != (image.Point{}) {
				if mask != nil {
					if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), pixelBytes); err != nil {
						return nil, err
					}
				}
				if outSurf != nil && byteExact {
					surf, serr := downsamplePremultipliedToSurface(ctx, composed, scaleTarget)
					if serr != nil {
						return nil, serr
					}
					*outSurf = surf
					if outSurfDirect != nil {
						*outSurfDirect = true
					}
					return surf.AsRGBA(), nil
				}
				return downsamplePremultipliedImage(ctx, composed, scaleTarget)
			}
			if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), pixelBytes); err != nil {
				return nil, err
			}
			detachSampleLease(samples, &lease)
			return composed, nil
		}
	}
	var out *image.NRGBA64
	var out8 *image.NRGBA
	var out8FromSurf bool
	var out8Opaque bool
	var ownedDirectSurf *gfxgo.Surface
	defer func() {
		if ownedDirectSurf != nil {
			ownedDirectSurf.Release()
		}
	}()
	var rowScratch *fastColor8Scratch
	ensureRowScratch := func() *fastColor8Scratch {
		if rowScratch == nil {
			rowScratch = acquireFastColor8Scratch()
		}
		return rowScratch
	}
	defer func() {
		if rowScratch != nil {
			releaseFastColor8Scratch(rowScratch)
		}
	}()
	var streamEnc *gfxgo.PNGStreamEncoder
	var streamRow []byte
	streamDepth, streamChannels := 0, 0
	var xStarts []int
	var scaleAcc [][4]uint64
	scaleDY, scaleY0, scaleY1 := 0, 0, 0
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rgbaOpaque := false
	if rgba, ok := samples.(*image.RGBA); ok {
		rgbaOpaque = lease.opaque || rgba.Opaque()
	}
	useOut8 := false
	if target == nil {
		if !force16 && bits <= 8 && imageSource8Bit(samples) && (mask == nil || imageSource8Bit(mask)) {
			useOut8 = true
		}
		baseOpaque := mask == nil && embeddedMask == 0 && len(keys) == 0 && (profile == nil || profile.alternate == nil || !profile.alternate.invisible)
		directOpaque := baseOpaque && palette == nil && (deviceN == nil || !deviceN.none) && (separation == nil || !separation.none)
		if writer != nil {
			channels, kind := 4, 6
			if directOpaque && (separation == nil || separation.name != "None") {
				channels, kind = 3, 2
			}
			depth := 16
			pixelBytes := channels * 2
			if useOut8 {
				depth = 8
				pixelBytes = channels
			}
			if mask != nil {
				if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), pixelBytes); err != nil {
					return nil, err
				}
			}
			streamEnc, err = newGFXPNGStreamEncoder(ctx, writer, bounds, depth, kind, nil, nil, false)
			if err != nil {
				return nil, err
			}
			defer func() {
				if streamEnc != nil {
					_ = streamEnc.Close()
				}
			}()
			streamDepth, streamChannels = depth, channels
			streamRow = growScratchSlice(&ensureRowScratch().streamRow, streamEnc.RowBytes())
			if depth == 16 {
				if channels == 4 {
					out = &image.NRGBA64{Pix: streamRow, Stride: len(streamRow), Rect: image.Rect(0, 0, bounds.Dx(), 1)}
				} else {
					stride, _, err := imageBufferSize(bounds.Dx(), 1, 8)
					if err != nil {
						return nil, err
					}
					out = &image.NRGBA64{Pix: growScratchSlice(&ensureRowScratch().rowBuf, stride), Stride: stride, Rect: image.Rect(0, 0, bounds.Dx(), 1)}
				}
			}
		} else if scaleTarget != (image.Point{}) {
			pixelBytes, accRows := 8, 4
			if useOut8 {
				pixelBytes, accRows = 4, 8
			}
			if mask != nil {
				if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), pixelBytes); err != nil {
					return nil, err
				}
			}
			if _, _, err := imageBufferSize(scaleTarget.X, scaleTarget.Y+accRows, pixelBytes); err != nil {
				return nil, err
			}
			if useOut8 {
				if outSurf != nil {
					dsurf, derr := gfxgo.AcquireSurface(scaleTarget.X, scaleTarget.Y, gfxgo.PixelRGBA8Premul, gfxgo.SRGB())
					if derr != nil {
						return nil, derr
					}
					ownedDirectSurf = dsurf
					out8 = &image.NRGBA{Pix: dsurf.Data[:scaleTarget.Y*dsurf.Stride], Stride: dsurf.Stride, Rect: image.Rect(0, 0, scaleTarget.X, scaleTarget.Y)}
					out8Opaque = directOpaque
				} else {
					out8 = image.NewNRGBA(image.Rect(0, 0, scaleTarget.X, scaleTarget.Y))
				}
			} else {
				out = image.NewNRGBA64(image.Rect(0, 0, scaleTarget.X, scaleTarget.Y))
			}
			sc := ensureRowScratch()
			xStarts = fillDownsampleBounds(bounds.Dx(), scaleTarget.X, growIntScratch(&sc.xStarts, scaleTarget.X+1))
			scaleAcc = growScaleAccScratch(&sc.scaleAcc, scaleTarget.X)
			scaleY1 = int(int64(bounds.Dy()) / int64(scaleTarget.Y))
		} else if useOut8 {
			if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), 4); err != nil {
				return nil, err
			}
			if nrgba, ok := samples.(*image.NRGBA); ok && nrgba.Rect == bounds && len(matte) == 0 && outSurf == nil {
				out8 = nrgba
			} else if rgba, ok := samples.(*image.RGBA); ok && rgba.Rect == bounds && rgbaOpaque && len(matte) == 0 {
				out8 = &image.NRGBA{Pix: rgba.Pix, Stride: rgba.Stride, Rect: rgba.Rect}
				out8FromSurf = lease.surf != nil
				out8Opaque = directOpaque
			} else if outSurf != nil && bounds.Min == (image.Point{}) {
				dsurf, derr := gfxgo.AcquireSurface(bounds.Dx(), bounds.Dy(), gfxgo.PixelRGBA8Premul, gfxgo.SRGB())
				if derr != nil {
					return nil, derr
				}
				ownedDirectSurf = dsurf
				out8 = &image.NRGBA{Pix: dsurf.Data[:bounds.Dy()*dsurf.Stride], Stride: dsurf.Stride, Rect: bounds}
				out8Opaque = directOpaque
			} else {
				out8 = image.NewNRGBA(bounds)
			}
		} else {
			if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), 8); err != nil {
				return nil, err
			}
			out = image.NewNRGBA64(bounds)
		}
	} else {
		if palette != nil {
			target.Space = palette.space
			target.Process = palette.process
			target.ColorantSpace = palette.colorants
		} else if deviceN != nil {
			target.Space = deviceN.alternate
			target.Process = deviceN.process
			target.ColorantSpace = deviceN.colorants
		} else if separation != nil {
			target.Space = separation.space
			target.ColorantSpace = separation.colorants
		} else if profile != nil {
			target.Space = &ColorSpace{Model: deviceModelName(components), profile: profile}
			if profile.alternate != nil {
				paint, err := profile.paint(make([]float64, components), intent)
				if err != nil {
					return nil, err
				}
				target.Space = paint.Space
				if target.Space == nil {
					target.Space = &ColorSpace{Model: "DeviceRGB", mapped: true}
				}
			}
		} else if calibrated != nil {
			target.Space, err = calibratedSpaceFrom(calibrated, components == 1)
			if err != nil {
				return nil, err
			}
		} else if lab != nil {
			target.Space = &ColorSpace{Model: "DeviceRGB", mapped: true}
		} else {
			target.Space = &ColorSpace{Model: deviceModelName(components)}
		}
		if target.Space == nil {
			return nil, &UnsupportedError{Feature: "image source color components"}
		}
		target.Rect = bounds
		target.Colorants, err = i.Colorants()
		if err != nil {
			return nil, err
		}
		if sampled && palette == nil && deviceN == nil && separation == nil && profile == nil && calibrated == nil && lab == nil {
			if mask != nil {
				if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), (components+1)*2); err != nil {
					return nil, err
				}
			}
			if components == 4 {
				if _, ok := imageCMYKAt(samples, bounds.Min.X, bounds.Min.Y); !ok {
					return nil, fmt.Errorf("invalid CMYK image samples")
				}
			}
			detachSampleLease(samples, &lease)
			viewRanges := append([]float64(nil), ranges...)
			view := &imageComponentView{source: samples, mask: mask, channels: components, ranges: viewRanges, keys: keys, matte: matte, inverted: inverted, embedded: embeddedMask != 0, maximum: imageSampleMaximum(bits), maxima: channelMaxima}
			view.initFastPath()
			target.view = view
			return nil, nil
		}
		alphaRequired := false
		if len(target.Colorants) > 0 {
			alphaRequired = palette != nil && palette.colors[0].A == 0 || deviceN != nil && deviceN.none || separation != nil && separation.none
			if target.processOnly {
				alphaRequired = mask != nil || embeddedMask != 0 || len(keys) != 0
			}
		}
		totalComponents := 0
		if !target.processOnly {
			totalComponents += target.Space.Components() + 1
		}
		if len(target.Colorants) > 0 {
			if len(target.Colorants) > int(^uint(0)>>1)/2-totalComponents-1 {
				return nil, fmt.Errorf("image sample size exceeds platform buffer range")
			}
			totalComponents += len(target.Colorants)
			if alphaRequired {
				totalComponents++
			}
		}
		if totalComponents > 0 {
			if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), totalComponents*2); err != nil {
				return nil, err
			}
		} else if mask != nil {
			if _, _, err := imageBufferSize(bounds.Dx(), bounds.Dy(), 2); err != nil {
				return nil, err
			}
		}
		size := 0
		if !target.processOnly {
			_, size, err = imageSampleSize(bounds.Dx(), bounds.Dy(), target.Space.Components()+1, 16)
			if err != nil {
				return nil, err
			}
		}
		if len(target.Colorants) > 0 {
			_, tintSize, err := imageSampleSize(bounds.Dx(), bounds.Dy(), len(target.Colorants), 16)
			if err != nil {
				return nil, err
			}
			target.Tints = make([]uint16, tintSize/2)
			if alphaRequired {
				_, alphaSize, err := imageBufferSize(bounds.Dx(), bounds.Dy(), 2)
				if err != nil {
					return nil, err
				}
				target.ColorantAlpha = make([]uint16, alphaSize/2)
			}
		}
		if !target.processOnly {
			target.Pix = make([]uint16, size/2)
		}
	}
	maximum := imageSampleMaximum(bits)
	var componentBuffer [4]float64
	inputs := componentBuffer[:min(components, len(componentBuffer))]
	if components > len(componentBuffer) {
		inputs = make([]float64, components)
	}
	var fastICC *iccRGBFastLUT
	var fastICC16 *iccRGBFastLUT
	var fastLUT8 *iccLUTFast
	invertSrc := false
	simpleDecode := defaultDecode
	if !defaultDecode && palette == nil && lab == nil && (profile == nil || profile.ranges == nil) && components > 0 && len(ranges) == components*2 {
		allInv := true
		for c := range components {
			if ranges[c*2] != 1 || ranges[c*2+1] != 0 {
				allInv = false
				break
			}
		}
		if allInv {
			simpleDecode = true
			invertSrc = true
		}
	}
	finalizeOut8 := func() (image.Image, error) {
		if ownedDirectSurf != nil && outSurf != nil {
			ownedDirectSurf.Opaque = out8Opaque
			if !out8Opaque {
				premulNRGBAInPlace(ownedDirectSurf.Data, ownedDirectSurf.Stride, ownedDirectSurf.Width, ownedDirectSurf.Height)
			}
			surf := ownedDirectSurf
			ownedDirectSurf = nil
			*outSurf = surf
			if outSurfDirect != nil {
				*outSurfDirect = true
			}
			return surf.AsRGBA(), nil
		}
		if out8FromSurf && lease.surf != nil {
			if outSurf != nil {
				lease.surf.Opaque = out8Opaque
				if !out8Opaque {
					premulNRGBAInPlace(lease.surf.Data, lease.surf.Stride, lease.surf.Width, lease.surf.Height)
				}
				surf := lease.surf
				lease.surf = nil
				*outSurf = surf
				if outSurfDirect != nil {
					*outSurfDirect = true
				}
				return surf.AsRGBA(), nil
			}
			lease.surf = nil
		}
		return out8, nil
	}
	nrgbaSrc, _ := samples.(*image.NRGBA)
	rgbaSrc, _ := samples.(*image.RGBA)
	stream8 := streamEnc != nil && streamDepth == 8
	streamOpaque := streamEnc != nil && streamChannels == 3
	if (out8 != nil || stream8) && components == 1 && len(matte) == 0 && bounds.Min == (image.Point{}) && (palette != nil || calibrated != nil || (profile != nil && !profile.lab && profile.ranges == nil) || separation != nil) {
		if handled, ferr := decodeImageRowsFastLUT1D8(ctx, out8, streamEnc, streamOpaque, samples, mask, bounds, inverted, embeddedMask != 0, bits, maximum, ranges, limits, keys, palette, calibrated, profile, separation, intent, scaleTarget, xStarts, scaleAcc); ferr != nil {
			return nil, ferr
		} else if handled {
			if streamEnc != nil {
				cerr := streamEnc.Close()
				streamEnc = nil
				return nil, cerr
			}
			return finalizeOut8()
		}
	}
	if target == nil && palette == nil && deviceN == nil && separation == nil && lab == nil && len(keys) == 0 && len(matte) == 0 {
		if simpleDecode {
			if components == 3 && profile != nil && !profile.lab {
				if lut, ok := profile.cachedRGBFastLUT(intent); ok {
					if defaultDecode {
						fastICC16 = lut
					}
					if bounds.Min == (image.Point{}) {
						if out8 != nil || stream8 {
							if imageSource8Bit(samples) {
								fastICC = lut
							}
						} else if defaultDecode && imageSource8Bit(samples) && imageByteExact(samples) {
							if _, isYCbCr := samples.(*image.YCbCr); !isYCbCr {
								fastICC = lut
							}
						}
					}
				}
			}
			if (out8 != nil || stream8) && bounds.Min == (image.Point{}) && fastICC == nil {
				if profile != nil && (components == 3 || components == 4) {
					if lut, ok := profile.cachedLUTFast(intent); ok && lut.channels == components {
						fastLUT8 = lut
					}
				} else if profile == nil && components == 4 && i.ColorSpace == Name("DeviceCMYK") {
					if prof := defaultCMYKSpace(); prof != nil {
						if lut, ok := prof.cachedLUTFast("Perceptual"); ok && lut.channels == 4 {
							fastLUT8 = lut
						}
					}
				} else if calibrated != nil && components == 3 {
					fastICC = calibrated.fastRGBLUT()
				}
			}
		} else if (out8 != nil || stream8) && bounds.Min == (image.Point{}) && (profile == nil || (!profile.lab && profile.ranges == nil && profile.alternate == nil)) {
			if components == 3 && profile != nil {
				if lut, ok := profile.cachedRGBFastLUT(intent); ok {
					if fused, fok := lut.withLinearDecode(ranges, limits); fok {
						fastICC = fused
					}
				}
			} else if components == 3 && calibrated != nil {
				if fused, fok := calibrated.fastRGBLUT().withLinearDecode(ranges, limits); fok {
					fastICC = fused
				}
			}
			if fastICC == nil {
				if profile != nil && (components == 3 || components == 4) {
					if lut, ok := profile.cachedLUTFast(intent); ok && lut.channels == components {
						fastLUT8 = lut.withLinearDecode(ranges, limits)
					}
				} else if profile == nil && components == 4 && i.ColorSpace == Name("DeviceCMYK") {
					if prof := defaultCMYKSpace(); prof != nil {
						if lut, ok := prof.cachedLUTFast("Perceptual"); ok && lut.channels == 4 {
							fastLUT8 = lut.withLinearDecode(ranges, limits)
						}
					}
				}
			}
		}
	}
	if (out8 != nil || stream8) && (fastICC != nil || fastLUT8 != nil) {
		if handled, ferr := decodeImageRowsFastColor8(ctx, out8, streamEnc, streamOpaque, samples, mask, bounds, inverted, embeddedMask != 0, invertSrc, rgbaOpaque, components, fastICC, fastLUT8, scaleTarget, xStarts, scaleAcc, imageDecodeWorkers(ctx, i)); ferr != nil {
			return nil, ferr
		} else if handled {
			if streamEnc != nil {
				cerr := streamEnc.Close()
				streamEnc = nil
				return nil, cerr
			}
			return finalizeOut8()
		}
	}
	if (out8 != nil || stream8) && target == nil && palette == nil && deviceN == nil && separation == nil && lab == nil && bounds.Min == (image.Point{}) && (profile == nil || (!profile.lab && profile.ranges == nil && profile.alternate == nil)) {
		ds, derr := ensureDisplaySpace()
		if derr != nil {
			return nil, derr
		}
		if ds != nil {
			if handled, ferr := decodeImageRowsSRGBRow8(ctx, out8, streamEnc, streamOpaque, samples, mask, bounds, inverted, embeddedMask != 0, simpleDecode, invertSrc, rgbaOpaque, components, ranges, limits, matte, keys, maximum, channelMaxima, ds, intent, scaleTarget, xStarts, scaleAcc); ferr != nil {
				return nil, ferr
			} else if handled {
				if streamEnc != nil {
					cerr := streamEnc.Close()
					streamEnc = nil
					return nil, cerr
				}
				return finalizeOut8()
			}
		}
	}
	if target == nil && palette == nil && deviceN == nil && separation == nil && lab == nil {
		if _, derr := ensureDisplaySpace(); derr != nil {
			return nil, derr
		}
	}
	normIntent := normalizeRenderingIntent(intent)
	if displaySpace != nil && displaySpace.Components() != components {
		return nil, fmt.Errorf("invalid color component count")
	}
	var colors *imageColorCache
	if target == nil && palette == nil && deviceN == nil && separation == nil && (profile != nil || calibrated != nil || lab != nil || i.ColorSpace == Name("DeviceCMYK")) && int64(bounds.Dx())*int64(bounds.Dy()) >= 4096 {
		colors = acquireImageColorCache()
		defer releaseImageColorCache(colors)
	}
	unitDirect := defaultDecode && len(keys) == 0 && len(matte) == 0 && palette == nil && lab == nil && (profile == nil || (!profile.lab && profile.ranges == nil))
	if target != nil && !target.processOnly && unitDirect && len(target.Colorants) == 0 && deviceN == nil && separation == nil && (profile == nil || (profile.alternate == nil && profile.ranges == nil)) && components >= 1 && components <= 4 && target.Space.Components() == components && bounds.Min == (image.Point{}) {
		if err := decodeImageRowsTargetDirect(ctx, target, samples, mask, bounds, inverted, embeddedMask != 0, rgbaOpaque, components, imageDecodeWorkers(ctx, i)); err != nil {
			return nil, err
		}
		return nil, nil
	}
	var jpxRowBuf []byte
	var jpxScratch jpxRowScratch
	jpxSrc, _ := samples.(*jpxSampleImage)
	if jpxSrc != nil && (jpxSrc.bounds != bounds || jpxSrc.cmyk || len(jpxSrc.channels) != 3) {
		jpxSrc = nil
	}
	var slowMaskRow []byte
	slowMask8 := mask != nil && bounds.Min == (image.Point{}) && imageSource8Bit(mask)
	if slowMask8 {
		slowMaskRow = growScratchSlice(&ensureRowScratch().alphaBuf, bounds.Dx())
	}
	var slowNRGBA *image.NRGBA
	var slowRGBA *image.RGBA
	var slowGray *image.Gray
	var slowPackedRGB *packedRGB8Image
	if components < 4 && bounds.Min == (image.Point{}) {
		switch s := samples.(type) {
		case *image.NRGBA:
			if s.Bounds() == bounds {
				slowNRGBA = s
			}
		case *image.RGBA:
			if s.Bounds() == bounds {
				slowRGBA = s
			}
		case *image.Gray:
			if s.Bounds() == bounds {
				slowGray = s
			}
		case *packedRGB8Image:
			if s.rect == bounds {
				slowPackedRGB = s
			}
		}
	}
	for y := 0; y < bounds.Dy(); y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := prepareImageRows(ctx, samples, y, y+1); err != nil {
			return nil, err
		}
		if mask != nil {
			if err := prepareImageRows(ctx, mask, y, y+1); err != nil {
				return nil, err
			}
			if slowMask8 {
				if err := mask.WriteAlphaRow8(ctx, slowMaskRow, y, inverted); err != nil {
					return nil, err
				}
			}
		}
		if fastICC != nil && out != nil {
			dx := bounds.Dx()
			scaleDX := 0
			var nrgbaRow, rgbaRow, jpxRow []byte
			if nrgbaSrc != nil {
				nrgbaRow = nrgbaSrc.Pix[nrgbaSrc.PixOffset(bounds.Min.X, bounds.Min.Y+y):]
			} else if rgbaSrc != nil {
				rgbaRow = rgbaSrc.Pix[rgbaSrc.PixOffset(bounds.Min.X, bounds.Min.Y+y):]
			} else if jpxSrc != nil {
				stride := 3
				if embeddedMask != 0 {
					stride = 4
				}
				if cap(jpxRowBuf) < dx*stride {
					jpxRowBuf = make([]byte, dx*stride)
				}
				if ok, jerr := jpxSrc.readRowPacked8(ctx, jpxRowBuf[:dx*stride], bounds.Min.Y+y, embeddedMask != 0, &jpxScratch); jerr != nil {
					return nil, jerr
				} else if ok {
					jpxRow = jpxRowBuf[:dx*stride]
				}
			}
			var outRow []byte
			if scaleAcc == nil {
				if streamEnc != nil {
					outRow = out.Pix
				} else {
					outRow = out.Pix[out.PixOffset(bounds.Min.X, bounds.Min.Y+y):]
				}
			}
			for x := 0; x < dx; x++ {
				if scaleAcc != nil && x == xStarts[scaleDX+1] {
					scaleDX++
				}
				if x&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				var sr, sg, sb uint8
				alpha := uint16(65535)
				if mask != nil {
					alpha = imageRGBA64At(mask, x, y).R
					if inverted {
						alpha = 65535 - alpha
					}
				}
				switch {
				case nrgbaRow != nil:
					off := x * 4
					sr, sg, sb = nrgbaRow[off], nrgbaRow[off+1], nrgbaRow[off+2]
					if embeddedMask != 0 {
						alpha = uint16(nrgbaRow[off+3]) * 257
					}
				case rgbaRow != nil:
					off := x * 4
					ra := rgbaRow[off+3]
					sr, sg, sb = unpremulRGBA8Pixel(rgbaRow[off], rgbaRow[off+1], rgbaRow[off+2], ra)
					if embeddedMask != 0 {
						alpha = uint16(ra) * 257
					}
				case jpxRow != nil:
					if embeddedMask != 0 {
						off := x * 4
						sr, sg, sb = jpxRow[off], jpxRow[off+1], jpxRow[off+2]
						alpha = uint16(jpxRow[off+3]) * 257
					} else {
						off := x * 3
						sr, sg, sb = jpxRow[off], jpxRow[off+1], jpxRow[off+2]
					}
				default:
					sp := imageNRGBA64At(samples, x, y)
					sr, sg, sb = uint8(sp.R>>8), uint8(sp.G>>8), uint8(sp.B>>8)
					if embeddedMask != 0 {
						alpha = sp.A
					}
				}
				pr, pg, pb := fastICC.evalRGB8(sr, sg, sb)
				if scaleAcc != nil {
					a := uint64(alpha)
					scaleAcc[scaleDX][0] += uint64(pr) * a
					scaleAcc[scaleDX][1] += uint64(pg) * a
					scaleAcc[scaleDX][2] += uint64(pb) * a
					scaleAcc[scaleDX][3] += a
				} else {
					off := x * 8
					outRow[off] = uint8(pr >> 8)
					outRow[off+1] = uint8(pr)
					outRow[off+2] = uint8(pg >> 8)
					outRow[off+3] = uint8(pg)
					outRow[off+4] = uint8(pb >> 8)
					outRow[off+5] = uint8(pb)
					outRow[off+6] = uint8(alpha >> 8)
					outRow[off+7] = uint8(alpha)
				}
			}
			if scaleAcc != nil && y+1 == scaleY1 {
				rowsCount := uint64(scaleY1 - scaleY0)
				for sx := 0; sx < scaleTarget.X; sx++ {
					sumA := scaleAcc[sx][3]
					if sumA == 0 {
						continue
					}
					count := uint64(xStarts[sx+1]-xStarts[sx]) * rowsCount
					out.SetNRGBA64(sx, scaleDY, color.NRGBA64{
						R: uint16((scaleAcc[sx][0] + sumA/2) / sumA),
						G: uint16((scaleAcc[sx][1] + sumA/2) / sumA),
						B: uint16((scaleAcc[sx][2] + sumA/2) / sumA),
						A: uint16((sumA + count/2) / count),
					})
				}
				scaleDY++
				if scaleDY < scaleTarget.Y {
					clear(scaleAcc)
					scaleY0 = scaleY1
					scaleY1 = int(int64(scaleDY+1) * int64(bounds.Dy()) / int64(scaleTarget.Y))
				}
			}
			if streamEnc != nil {
				if streamChannels == 3 {
					for start := 0; start < dx; start += 4096 {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						for x := start; x < min(start+4096, dx); x++ {
							copy(streamRow[x*6:x*6+6], out.Pix[x*8:x*8+6])
						}
					}
				}
				if err := streamEnc.WritePackedRow(streamRow); err != nil {
					return nil, err
				}
			}
			continue
		}
		scaleDX := 0
		var slowOut8Row []byte
		if out8 != nil && scaleAcc == nil && streamEnc == nil {
			slowOut8Row = out8.Pix[out8.PixOffset(bounds.Min.X, bounds.Min.Y+y):]
		}
		var slowOut64Row []byte
		if out != nil && scaleAcc == nil {
			if streamEnc != nil {
				slowOut64Row = out.Pix
			} else {
				slowOut64Row = out.Pix[out.PixOffset(bounds.Min.X, bounds.Min.Y+y):]
			}
		}
		var slowNRGBARow, slowRGBARow, slowGrayRow, slowPackedRGBRow []byte
		if slowNRGBA != nil {
			slowNRGBARow = slowNRGBA.Pix[slowNRGBA.PixOffset(0, y):]
		} else if slowRGBA != nil {
			slowRGBARow = slowRGBA.Pix[slowRGBA.PixOffset(0, y):]
		} else if slowGray != nil {
			slowGrayRow = slowGray.Pix[slowGray.PixOffset(0, y):]
		} else if slowPackedRGB != nil {
			slowPackedRGBRow = slowPackedRGB.data[y*slowPackedRGB.stride:]
		}
		for x := 0; x < bounds.Dx(); x++ {
			if scaleAcc != nil && x == xStarts[scaleDX+1] {
				scaleDX++
			}
			if x&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			alpha := uint16(65535)
			if mask != nil {
				if slowMask8 {
					alpha = uint16(slowMaskRow[x]) * 257
				} else {
					alpha = imageRGBA64At(mask, x, y).R
					if inverted {
						alpha = 65535 - alpha
					}
				}
			}
			var sampleColor color.Color
			var samplePixel color.NRGBA64
			if components > 4 || components == 4 && embeddedMask != 0 {
				sampleColor = samples.At(x, y)
			} else if components != 4 {
				switch {
				case slowNRGBARow != nil:
					off := x * 4
					samplePixel = color.NRGBA64{
						R: uint16(slowNRGBARow[off]) * 257,
						G: uint16(slowNRGBARow[off+1]) * 257,
						B: uint16(slowNRGBARow[off+2]) * 257,
						A: uint16(slowNRGBARow[off+3]) * 257,
					}
				case slowRGBARow != nil:
					off := x * 4
					a8 := slowRGBARow[off+3]
					r8, g8, b8 := unpremulRGBA8Pixel(slowRGBARow[off], slowRGBARow[off+1], slowRGBARow[off+2], a8)
					samplePixel = color.NRGBA64{
						R: uint16(r8) * 257,
						G: uint16(g8) * 257,
						B: uint16(b8) * 257,
						A: uint16(a8) * 257,
					}
				case slowGrayRow != nil:
					v := uint16(slowGrayRow[x]) * 257
					samplePixel = color.NRGBA64{R: v, G: v, B: v, A: 65535}
				case slowPackedRGBRow != nil:
					off := x * 3
					samplePixel = color.NRGBA64{
						R: uint16(slowPackedRGBRow[off]) * 257,
						G: uint16(slowPackedRGBRow[off+1]) * 257,
						B: uint16(slowPackedRGBRow[off+2]) * 257,
						A: 65535,
					}
				default:
					samplePixel = imageNRGBA64At(samples, x, y)
				}
			}
			if embeddedMask != 0 {
				if sampleColor != nil {
					_, _, _, value := sampleColor.RGBA()
					alpha = uint16(value)
				} else {
					alpha = samplePixel.A
				}
			}
			var raw [4]uint16
			if components > 4 {
				sample, ok := sampleColor.(imageComponentSample)
				if !ok {
					return nil, fmt.Errorf("invalid DeviceN image samples")
				}
				for c := range inputs {
					inputs[c] = float64(sample.component(c)) / 65535
				}
			} else if components == 4 {
				var cmyk cmykSample
				var ok bool
				if embeddedMask == 0 {
					cmyk, ok = imageCMYKAt(samples, x, y)
				} else {
					cmyk, ok = imageCMYKSample(sampleColor)
				}
				if !ok {
					return nil, fmt.Errorf("invalid CMYK image samples")
				}
				raw = [4]uint16(cmyk)
			} else {
				raw = [4]uint16{samplePixel.R, samplePixel.G, samplePixel.B}
			}
			var matteAlpha uint16
			if len(matte) != 0 {
				matteAlpha = alpha
			}
			entry, colorKey := colors.entry(raw, matteAlpha)
			if entry != nil && entry.gen == colors.gen && entry.key == colorKey {
				pixel := entry.pixel
				if mask != nil || embeddedMask != 0 {
					pixel.A = uint16(uint32(pixel.A) * uint32(alpha) / 65535)
				}
				if scaleAcc != nil {
					a := uint64(pixel.A)
					scaleAcc[scaleDX][0] += uint64(pixel.R) * a
					scaleAcc[scaleDX][1] += uint64(pixel.G) * a
					scaleAcc[scaleDX][2] += uint64(pixel.B) * a
					scaleAcc[scaleDX][3] += a
				} else if streamEnc != nil {
					if streamDepth == 8 {
						off := x * streamChannels
						streamRow[off] = uint8((uint32(pixel.R) + 128) / 257)
						streamRow[off+1] = uint8((uint32(pixel.G) + 128) / 257)
						streamRow[off+2] = uint8((uint32(pixel.B) + 128) / 257)
						if streamChannels == 4 {
							streamRow[off+3] = uint8((uint32(pixel.A) + 128) / 257)
						}
					} else {
						off := x * 8
						slowOut64Row[off] = uint8(pixel.R >> 8)
						slowOut64Row[off+1] = uint8(pixel.R)
						slowOut64Row[off+2] = uint8(pixel.G >> 8)
						slowOut64Row[off+3] = uint8(pixel.G)
						slowOut64Row[off+4] = uint8(pixel.B >> 8)
						slowOut64Row[off+5] = uint8(pixel.B)
						slowOut64Row[off+6] = uint8(pixel.A >> 8)
						slowOut64Row[off+7] = uint8(pixel.A)
					}
				} else if out8 != nil {
					off := x * 4
					slowOut8Row[off] = uint8((uint32(pixel.R) + 128) / 257)
					slowOut8Row[off+1] = uint8((uint32(pixel.G) + 128) / 257)
					slowOut8Row[off+2] = uint8((uint32(pixel.B) + 128) / 257)
					slowOut8Row[off+3] = uint8((uint32(pixel.A) + 128) / 257)
				} else {
					off := x * 8
					slowOut64Row[off] = uint8(pixel.R >> 8)
					slowOut64Row[off+1] = uint8(pixel.R)
					slowOut64Row[off+2] = uint8(pixel.G >> 8)
					slowOut64Row[off+3] = uint8(pixel.G)
					slowOut64Row[off+4] = uint8(pixel.B >> 8)
					slowOut64Row[off+5] = uint8(pixel.B)
					slowOut64Row[off+6] = uint8(pixel.A >> 8)
					slowOut64Row[off+7] = uint8(pixel.A)
				}
				continue
			}
			values := [4]float64{float64(raw[0]) / 65535, float64(raw[1]) / 65535, float64(raw[2]) / 65535, float64(raw[3]) / 65535}
			if components <= 4 {
				copy(inputs, values[:components])
			}
			transparent := false
			if !unitDirect {
				transparent = len(keys) != 0
				for c := 0; c < components; c++ {
					if transparent {
						maxSample := maximum
						if c < len(channelMaxima) {
							maxSample = channelMaxima[c]
						}
						sample := math.Round(inputs[c] * maxSample)
						transparent = sample >= keys[c*2] && sample <= keys[c*2+1]
					}
					inputs[c] = functionValue(inputs[c], ranges[c*2], ranges[c*2+1])
					if palette == nil {
						inputs[c] = max(limits[c*2], min(limits[c*2+1], inputs[c]))
						if len(matte) != 0 {
							if alpha == 0 {
								inputs[c] = max(limits[c*2], min(limits[c*2+1], matte[c]))
							} else {
								inputs[c] = max(limits[c*2], min(limits[c*2+1], matte[c]+(inputs[c]-matte[c])*65535/float64(alpha)))
							}
						}
					}
				}
				copy(values[:], inputs)
			}
			if profile != nil && (!unitDirect || profile.ranges != nil) {
				values = profile.normalize(values[:components])
			}
			if target != nil && len(target.Colorants) > 0 {
				tints := inputs
				if palette != nil {
					index := int(math.Max(0, math.Min(float64(len(palette.tints)-1), math.Round(values[0]))))
					tints = palette.tints[index]
				}
				offset := (y*bounds.Dx() + x) * len(target.Colorants)
				for c := range target.Colorants {
					target.Tints[offset+c] = uint16(math.Round(math.Max(0, math.Min(1, tints[c])) * 65535))
				}
				if target.ColorantAlpha != nil {
					coverage := alpha
					if transparent {
						coverage = 0
					}
					target.ColorantAlpha[y*bounds.Dx()+x] = coverage
				}
				if target.processOnly {
					continue
				}
			}
			if deviceN != nil {
				values, err = deviceN.values(inputs...)
				if err != nil {
					return nil, err
				}
			}
			if target != nil {
				if profile != nil && profile.alternate != nil {
					paint, err := profile.paint(inputs, intent)
					if err != nil {
						return nil, err
					}
					values = paint.Values
					if paint.Space == nil {
						copy(values[:], paint.RGB[:])
					}
					if paint.None {
						alpha = 0
					}
				}
				if palette != nil {
					index := int(math.Max(0, math.Min(float64(len(palette.values)-1), math.Round(values[0]))))
					values = palette.values[index]
					alpha = uint16(uint32(alpha) * uint32(palette.colors[index].A) / 65535)
				} else if lab != nil {
					pixel := lab.color(values[0], values[1], values[2])
					values = [4]float64{float64(pixel.R) / 65535, float64(pixel.G) / 65535, float64(pixel.B) / 65535}
				} else if separation != nil {
					values, err = separation.values(values[0])
					if err != nil {
						return nil, err
					}
					if separation.name == "None" || separation.none {
						alpha = 0
					}
				}
				channels := target.Space.Components()
				offset := (y*bounds.Dx() + x) * (channels + 1)
				for c := 0; c < channels; c++ {
					target.Pix[offset+c] = uint16(math.Round(values[c] * 65535))
				}
				if transparent || deviceN != nil && deviceN.none {
					alpha = 0
				}
				target.Pix[offset+channels] = alpha
				continue
			}
			var pixel color.NRGBA64
			if palette != nil {
				index := int(math.Max(0, math.Min(float64(len(palette.colors)-1), math.Round(values[0]))))
				pixel = palette.colors[index]
			} else if deviceN != nil {
				rgb, err := deviceN.alternate.SRGB(values[:deviceN.alternate.Components()], normIntent)
				if err != nil {
					return nil, err
				}
				pixel = color.NRGBA64{R: uint16(math.Round(rgb[0] * 65535)), G: uint16(math.Round(rgb[1] * 65535)), B: uint16(math.Round(rgb[2] * 65535)), A: 65535}
				if deviceN.none {
					pixel.A = 0
				}
			} else if separation != nil {
				paint, err := separation.alternatePaint(values[0], normIntent)
				if err != nil {
					return nil, err
				}
				pixel = color.NRGBA64{R: uint16(math.Round(paint.RGB[0] * 65535)), G: uint16(math.Round(paint.RGB[1] * 65535)), B: uint16(math.Round(paint.RGB[2] * 65535)), A: 65535}
				if separation.name == "None" || separation.none {
					pixel.A = 0
				}
			} else if lab != nil {
				pixel = lab.color(values[0], values[1], values[2])
			} else if fastICC16 != nil {
				pr, pg, pb := fastICC16.evalRGB16(raw[0], raw[1], raw[2])
				pixel = color.NRGBA64{R: pr, G: pg, B: pb, A: 65535}
			} else {
				converted, err := displaySpace.srgbNormalized(values[:components], normIntent)
				if err != nil {
					return nil, err
				}
				pixel = color.NRGBA64{R: uint16(math.Round(converted[0] * 65535)), G: uint16(math.Round(converted[1] * 65535)), B: uint16(math.Round(converted[2] * 65535)), A: 65535}
				if profile != nil && profile.alternate != nil && profile.alternate.invisible {
					pixel.A = 0
				}
			}
			if transparent {
				pixel.A = 0
			}
			if entry != nil {
				entry.key, entry.pixel, entry.gen = colorKey, pixel, colors.gen
			}
			if mask != nil || embeddedMask != 0 {
				pixel.A = uint16(uint32(pixel.A) * uint32(alpha) / 65535)
			}
			if scaleAcc != nil {
				a := uint64(pixel.A)
				scaleAcc[scaleDX][0] += uint64(pixel.R) * a
				scaleAcc[scaleDX][1] += uint64(pixel.G) * a
				scaleAcc[scaleDX][2] += uint64(pixel.B) * a
				scaleAcc[scaleDX][3] += a
			} else if streamEnc != nil {
				if streamDepth == 8 {
					off := x * streamChannels
					streamRow[off] = uint8((uint32(pixel.R) + 128) / 257)
					streamRow[off+1] = uint8((uint32(pixel.G) + 128) / 257)
					streamRow[off+2] = uint8((uint32(pixel.B) + 128) / 257)
					if streamChannels == 4 {
						streamRow[off+3] = uint8((uint32(pixel.A) + 128) / 257)
					}
				} else {
					off := x * 8
					slowOut64Row[off] = uint8(pixel.R >> 8)
					slowOut64Row[off+1] = uint8(pixel.R)
					slowOut64Row[off+2] = uint8(pixel.G >> 8)
					slowOut64Row[off+3] = uint8(pixel.G)
					slowOut64Row[off+4] = uint8(pixel.B >> 8)
					slowOut64Row[off+5] = uint8(pixel.B)
					slowOut64Row[off+6] = uint8(pixel.A >> 8)
					slowOut64Row[off+7] = uint8(pixel.A)
				}
			} else if out8 != nil {
				off := x * 4
				slowOut8Row[off] = uint8((uint32(pixel.R) + 128) / 257)
				slowOut8Row[off+1] = uint8((uint32(pixel.G) + 128) / 257)
				slowOut8Row[off+2] = uint8((uint32(pixel.B) + 128) / 257)
				slowOut8Row[off+3] = uint8((uint32(pixel.A) + 128) / 257)
			} else {
				off := x * 8
				slowOut64Row[off] = uint8(pixel.R >> 8)
				slowOut64Row[off+1] = uint8(pixel.R)
				slowOut64Row[off+2] = uint8(pixel.G >> 8)
				slowOut64Row[off+3] = uint8(pixel.G)
				slowOut64Row[off+4] = uint8(pixel.B >> 8)
				slowOut64Row[off+5] = uint8(pixel.B)
				slowOut64Row[off+6] = uint8(pixel.A >> 8)
				slowOut64Row[off+7] = uint8(pixel.A)
			}
		}
		if scaleAcc != nil && y+1 == scaleY1 {
			rowsCount := uint64(scaleY1 - scaleY0)
			for dx := 0; dx < scaleTarget.X; dx++ {
				sumA := scaleAcc[dx][3]
				if sumA == 0 {
					continue
				}
				count := uint64(xStarts[dx+1]-xStarts[dx]) * rowsCount
				r16 := uint16((scaleAcc[dx][0] + sumA/2) / sumA)
				g16 := uint16((scaleAcc[dx][1] + sumA/2) / sumA)
				b16 := uint16((scaleAcc[dx][2] + sumA/2) / sumA)
				a16 := uint16((sumA + count/2) / count)
				if out8 != nil {
					off := out8.PixOffset(dx, scaleDY)
					out8.Pix[off] = uint8((uint32(r16) + 128) / 257)
					out8.Pix[off+1] = uint8((uint32(g16) + 128) / 257)
					out8.Pix[off+2] = uint8((uint32(b16) + 128) / 257)
					out8.Pix[off+3] = uint8((uint32(a16) + 128) / 257)
				} else {
					out.SetNRGBA64(dx, scaleDY, color.NRGBA64{R: r16, G: g16, B: b16, A: a16})
				}
			}
			scaleDY++
			if scaleDY < scaleTarget.Y {
				clear(scaleAcc)
				scaleY0 = scaleY1
				scaleY1 = int(int64(scaleDY+1) * int64(bounds.Dy()) / int64(scaleTarget.Y))
			}
		}
		if streamEnc != nil {
			if streamDepth == 16 && streamChannels == 3 {
				for start := 0; start < bounds.Dx(); start += 4096 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					for x := start; x < min(start+4096, bounds.Dx()); x++ {
						copy(streamRow[x*6:x*6+6], out.Pix[x*8:x*8+6])
					}
				}
			}
			if err := streamEnc.WritePackedRow(streamRow); err != nil {
				return nil, err
			}
		}
	}
	if streamEnc != nil {
		cerr := streamEnc.Close()
		streamEnc = nil
		return nil, cerr
	}
	if out8 != nil {
		return finalizeOut8()
	}
	if out == nil {
		return nil, nil
	}
	return out, nil
}

// paletteContext 在取消上下文内解析索引色查找表，保留原始索引样本供Decode和色键遮罩使用
// 入参: ctx 取消上下文
// 返回: *imagePalette 调色板，非索引色时为空, error 解析或取消错误
func (i *Image) paletteContext(ctx context.Context) (*imagePalette, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	array, ok := normalizeDeviceColorSpace(i.ColorSpace).(Array)
	if !ok {
		return nil, nil
	}
	if len(array) > 0 && array[0] == Name("DeviceN") {
		return nil, nil
	}
	if len(array) == 2 && (array[0] == Name("CalRGB") || array[0] == Name("CalGray") || array[0] == Name("Lab") || array[0] == Name("ICCBased")) || len(array) == 4 && array[0] == Name("Separation") {
		return nil, nil
	}
	if len(array) != 4 || array[0] != Name("Indexed") {
		return nil, &UnsupportedError{Feature: "image color space"}
	}
	base, err := i.reader.resolveColorSpace(array[1])
	if err != nil {
		return nil, err
	}
	components := 0
	base = normalizeDeviceColorSpace(base)
	var calibrated *calRGBSpace
	var profile *iccColorSpace
	var deviceN *deviceNSpace
	var separation *separationSpace
	var lab *labSpace
	switch base {
	case Name("DeviceGray"):
		components = 1
	case Name("DeviceRGB"):
		components = 3
	case Name("DeviceCMYK"):
		components = 4
	default:
		if space, ok := base.(Array); ok && len(space) > 0 && space[0] == Name("Separation") {
			separation, err = i.reader.readSeparationSpaceContext(ctx, space, i.effectiveColorSpace, 0)
			if err != nil {
				return nil, err
			}
			components = 1
		} else if space, ok := base.(Array); ok && len(space) > 0 && space[0] == Name("DeviceN") {
			deviceN, err = i.reader.readDeviceNSpaceContext(ctx, space, i.effectiveColorSpace, 0)
			if err != nil {
				return nil, err
			}
			components = deviceN.components
		} else if space, ok := base.(Array); ok && len(space) == 2 && space[0] == Name("ICCBased") {
			profile, err = i.reader.readICCSourceSpaceContext(ctx, space, i.effectiveColorSpace)
			if err != nil {
				return nil, err
			}
			components = profile.components()
		} else if space, ok := base.(Array); ok && len(space) == 2 && space[0] == Name("Lab") {
			lab, err = i.reader.readLab(space)
			if err != nil {
				return nil, err
			}
			components = 3
		} else if space, ok := base.(Array); ok && len(space) == 2 && space[0] == Name("CalGray") {
			calibrated, err = i.reader.readCalGray(space)
			if err != nil {
				return nil, err
			}
			components = 1
		} else {
			calibrated, err = i.reader.readCalRGB(base)
			if err != nil {
				return nil, err
			}
			components = 3
		}
	}
	high, err := i.reader.resolveOptional(array[2])
	if err != nil {
		return nil, err
	}
	n, ok := high.(Integer)
	if !ok || n < 0 || n > 255 {
		return nil, fmt.Errorf("invalid Indexed high value")
	}
	lookup, err := i.reader.resolveOptional(array[3])
	if err != nil {
		return nil, err
	}
	var data []byte
	var pooled *streamBuffer
	defer func() {
		releaseStreamBuffer(pooled)
	}()
	switch value := lookup.(type) {
	case String:
		data = value
	case *Stream:
		if i.reader != nil {
			pooled, data, err = i.reader.decodeStreamPooled(ctx, value)
		} else {
			pooled, data, err = value.decodePooledWithHint(ctx, nil, i.Warning, 0)
		}
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("invalid Indexed lookup")
	}
	expected := int(n+1) * components
	if len(data) < expected {
		return nil, fmt.Errorf("invalid Indexed lookup length")
	}
	if len(data) > expected {
		if i.Warning == nil {
			return nil, fmt.Errorf("invalid Indexed lookup length")
		}
		i.Warning(Diagnostic{Message: fmt.Sprintf("Indexed color space lookup table has %d excess bytes; using declared %d entries", len(data)-expected, int(n+1))})
		data = data[:expected]
	}
	palette := make([]color.NRGBA64, int(n+1))
	result := &imagePalette{colors: palette, values: make([][4]float64, len(palette))}
	if deviceN != nil || separation != nil {
		result.tints = make([][]float64, len(palette))
	}
	if deviceN != nil {
		result.space = deviceN.alternate
		result.process = deviceN.process
		result.colorants = deviceN.colorants
	} else if separation != nil {
		result.space = separation.space
		result.colorants = separation.colorants
	} else if calibrated != nil {
		result.space, err = calibratedSpaceFrom(calibrated, components == 1)
		if err != nil {
			return nil, err
		}
	} else if lab != nil {
		result.space = &ColorSpace{Model: "DeviceRGB", mapped: true}
	} else {
		result.space = &ColorSpace{Model: deviceModelName(components), profile: profile}
	}
	intent, err := i.renderingIntent()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if profile != nil && profile.alternate != nil {
		paint, err := profile.paint(make([]float64, components), intent)
		if err != nil {
			return nil, err
		}
		result.space = paint.Space
		if result.space == nil {
			result.space = &ColorSpace{Model: "DeviceRGB", mapped: true}
		}
	}
	for index := range palette {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		v := data[index*components:]
		for c := 0; c < min(components, 4); c++ {
			result.values[index][c] = float64(v[c]) / 255
		}
		if separation != nil {
			result.tints[index] = append([]float64(nil), result.values[index][:1]...)
			paint, err := separation.alternatePaint(result.values[index][0], intent)
			if err != nil {
				return nil, err
			}
			rgb := paint.RGB
			result.values[index], err = separation.values(result.tints[index][0])
			if err != nil {
				return nil, err
			}
			alpha := uint16(65535)
			if separation.name == "None" || separation.none {
				alpha = 0
			}
			palette[index] = color.NRGBA64{R: uint16(math.Round(rgb[0] * 65535)), G: uint16(math.Round(rgb[1] * 65535)), B: uint16(math.Round(rgb[2] * 65535)), A: alpha}
			continue
		}
		if lab != nil {
			values := [4]float64{float64(v[0]) * 100 / 255, lab.rangeAB[0] + float64(v[1])*(lab.rangeAB[1]-lab.rangeAB[0])/255, lab.rangeAB[2] + float64(v[2])*(lab.rangeAB[3]-lab.rangeAB[2])/255}
			palette[index] = lab.color(values[0], values[1], values[2])
			pixel := palette[index]
			result.values[index] = [4]float64{float64(pixel.R) / 65535, float64(pixel.G) / 65535, float64(pixel.B) / 65535}
			continue
		}
		if deviceN != nil {
			result.tints[index] = make([]float64, components)
			for c := range result.tints[index] {
				result.tints[index][c] = float64(v[c]) / 255
			}
			values, err := deviceN.values(result.tints[index]...)
			if err != nil {
				return nil, err
			}
			result.values[index] = values
			rgb, err := deviceN.alternate.SRGB(values[:deviceN.alternate.Components()], intent)
			if err != nil {
				return nil, err
			}
			palette[index] = color.NRGBA64{R: uint16(math.Round(rgb[0] * 65535)), G: uint16(math.Round(rgb[1] * 65535)), B: uint16(math.Round(rgb[2] * 65535)), A: 65535}
			if deviceN.none {
				palette[index].A = 0
			}
			continue
		}
		if profile != nil {
			values := result.values[index]
			if profile.alternate != nil {
				device := profile.deviceValues(values[:components])
				paint, err := profile.paint(device[:components], intent)
				if err != nil {
					return nil, err
				}
				result.values[index] = paint.Values
				if paint.Space == nil {
					copy(result.values[index][:], paint.RGB[:])
				}
				alpha := uint16(65535)
				if paint.None {
					alpha = 0
				}
				palette[index] = color.NRGBA64{R: uint16(math.Round(paint.RGB[0] * 65535)), G: uint16(math.Round(paint.RGB[1] * 65535)), B: uint16(math.Round(paint.RGB[2] * 65535)), A: alpha}
				continue
			}
			rgb, err := result.space.SRGB(values[:components], intent)
			if err != nil {
				return nil, err
			}
			palette[index] = color.NRGBA64{R: uint16(math.Round(rgb[0] * 65535)), G: uint16(math.Round(rgb[1] * 65535)), B: uint16(math.Round(rgb[2] * 65535)), A: 65535}
			continue
		}
		rgb, err := result.space.SRGB(result.values[index][:components], intent)
		if err != nil {
			return nil, err
		}
		palette[index] = color.NRGBA64{R: uint16(math.Round(rgb[0] * 65535)), G: uint16(math.Round(rgb[1] * 65535)), B: uint16(math.Round(rgb[2] * 65535)), A: 65535}
	}
	return result, ctx.Err()
}

// prepareMask 解析有效外部遮罩描述、色键和预混合底色，不提前解码遮罩像素
// 入参: ctx 取消上下文, components 原始图像分量数, channelDepths 可选各通道位深, indexed 是否索引色图像
// 返回: *Image 遮罩图像描述, []float64 色键范围, bool 是否软遮罩, []float64 预混合底色, error 错误信息
func (i *Image) prepareMask(ctx context.Context, components int, channelDepths []int, indexed bool) (*Image, []float64, bool, []float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, false, nil, err
	}
	object, soft, err := i.maskObject()
	if err != nil {
		return nil, nil, false, nil, err
	}
	if object == nil {
		return nil, nil, false, nil, nil
	}
	if i.ImageMask {
		return nil, nil, false, nil, fmt.Errorf("stencil image cannot have a mask")
	}
	if keys, ok := object.(Array); ok && !soft {
		if len(keys) != components*2 {
			return nil, nil, false, nil, fmt.Errorf("invalid color key mask")
		}
		values := make([]float64, len(keys))
		for n, key := range keys {
			depth := i.BitsPerComponent
			if n/2 < len(channelDepths) {
				depth = channelDepths[n/2]
			}
			if depth <= 0 || depth > 38 {
				return nil, nil, false, nil, fmt.Errorf("invalid image component depth")
			}
			maximum := (int64(1) << uint(depth)) - 1
			value, err := i.reader.resolveOptional(key)
			if err != nil {
				return nil, nil, false, nil, err
			}
			v, ok := value.(Integer)
			if !ok || v < 0 || int64(v) > maximum || n%2 == 1 && float64(v) < values[n-1] {
				return nil, nil, false, nil, fmt.Errorf("invalid color key range")
			}
			values[n] = float64(v)
		}
		return nil, values, false, nil, nil
	}
	if i.Warning != nil {
		if stream, ok := object.(*Stream); ok && stream != nil {
			copyStream := *stream
			copyStream.Dictionary = maps.Clone(stream.Dictionary)
			if copyStream.Dictionary == nil {
				copyStream.Dictionary = make(Dictionary)
			}
			for key, fallback := range map[Name]int{"Width": i.Width, "Height": i.Height} {
				value, err := i.reader.Resolve(stream.Dictionary[key])
				if err != nil {
					return nil, nil, false, nil, err
				}
				if n, ok := value.(Integer); !ok || n <= 0 {
					copyStream.Dictionary[key] = Integer(fallback)
					i.Warning(Diagnostic{Message: fmt.Sprintf("invalid image mask %s; using parent dimension %d", key, fallback)})
				}
			}
			object = &copyStream
		}
	}
	mask, err := i.reader.readImage(ctx, object, nil)
	if err != nil {
		return nil, nil, false, nil, err
	}
	mask.Warning = i.Warning
	mask.Workers = i.Workers
	nestedMask, err := i.reader.Resolve(mask.Mask)
	if err != nil {
		return nil, nil, false, nil, err
	}
	nestedSoftMask, err := i.reader.Resolve(mask.SoftMask)
	if err != nil {
		return nil, nil, false, nil, err
	}
	if nestedMask != nil || (nestedSoftMask != nil && nestedSoftMask != Name("None")) || soft && (mask.ImageMask || mask.ColorSpace != Name("DeviceGray")) || !soft && !mask.ImageMask {
		return nil, nil, false, nil, fmt.Errorf("invalid image mask dictionary")
	}
	var matte []float64
	value, err := i.reader.Resolve(mask.Stream.Dictionary["Matte"])
	if err != nil {
		return nil, nil, false, nil, err
	}
	if value != nil {
		if indexed {
			return nil, nil, false, nil, fmt.Errorf("invalid Matte for Indexed image")
		}
		if !soft || mask.Width != i.Width || mask.Height != i.Height {
			return nil, nil, false, nil, fmt.Errorf("invalid image Matte array")
		}
		array, ok := value.(Array)
		if !ok || len(array) != components {
			return nil, nil, false, nil, fmt.Errorf("invalid image Matte array")
		}
		matte = make([]float64, len(array))
		for index, component := range array {
			matte[index], err = i.reader.number(component)
			if err != nil || math.IsNaN(matte[index]) || math.IsInf(matte[index], 0) {
				return nil, nil, false, nil, fmt.Errorf("invalid image Matte value")
			}
		}
	}
	return mask, nil, soft, matte, nil
}

// maskObject 解析生效的外部遮罩，软遮罩优先，空引用不构成遮罩
// 返回: Object 遮罩流或颜色键, bool 是否软遮罩, error 引用解析错误
func (i *Image) maskObject() (Object, bool, error) {
	object, err := i.reader.resolveOptional(i.SoftMask)
	if err != nil {
		return nil, false, err
	}
	if object != nil && object != Name("None") {
		return object, true, nil
	}
	if i.ImageMask {
		return nil, false, nil
	}
	object, err = i.reader.resolveOptional(i.Mask)
	if err == nil && i.Warning != nil {
		if stream, ok := object.(*Stream); ok && stream != nil {
			flag, resolveErr := i.reader.resolveOptional(stream.Dictionary["ImageMask"])
			if resolveErr != nil {
				return nil, false, resolveErr
			}
			if flag != Boolean(true) {
				i.Warning(Diagnostic{Message: "ignoring image Mask stream without ImageMask, as required by display semantics"})
				return nil, false, nil
			}
		}
	}
	return object, false, err
}

// ccittSamplesContext 按行边界读取CCITT样本并检查取消
// 入参: ctx 取消上下文, data 编码数据, params 解码参数
// 返回: image.Image 样本图像, error 解码或取消错误
func (i *Image) ccittSamplesContext(ctx context.Context, data []byte, params Dictionary) (image.Image, error) {
	if i.BitsPerComponent != 1 {
		return nil, fmt.Errorf("invalid CCITT component depth")
	}
	_, expected, err := imageSampleSize(i.Width, i.Height, 1, 1)
	if err != nil {
		return nil, err
	}
	reader, endOfBlock, err := ccittImageReaderWithData(ctx, nil, data, i.Width, i.Height, params)
	if err != nil {
		return nil, err
	}
	samples := make([]byte, expected)
	if _, err := io.ReadFull(reader, samples); err != nil {
		if err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if endOfBlock {
		var extra [1]byte
		n, err := io.ReadFull(reader, extra[:])
		if n != 0 {
			return nil, fmt.Errorf("CCITT dimensions differ from image dictionary")
		}
		if err != io.EOF {
			if i.Warning != nil && ctx.Err() == nil && errors.Is(err, io.ErrUnexpectedEOF) {
				i.Warning(Diagnostic{Message: "CCITT end-of-block marker missing; complete declared image samples retained"})
			} else {
				return nil, err
			}
		}
	}
	return i.rawSamples(ctx, samples)
}

// rawSampleComponents 解析原始图像流对应的颜色分量数
// 返回: int 分量数, error 颜色空间错误
func (i *Image) rawSampleComponents() (int, error) {
	components := 0
	colorSpace := normalizeDeviceColorSpace(i.ColorSpace)
	if space, ok := colorSpace.(Array); ok && len(space) > 0 && space[0] == Name("DeviceN") {
		deviceN, err := i.reader.readDeviceNSpace(space, i.effectiveColorSpace, 0)
		if err != nil {
			return 0, err
		}
		components = deviceN.components
	}
	switch colorSpace {
	case Name("DeviceGray"):
		components = 1
	case Name("DeviceRGB"):
		components = 3
	case Name("DeviceCMYK"):
		components = 4
	}
	if i.ImageMask {
		components = 1
	}
	if space, ok := colorSpace.(Array); ok && len(space) == 4 && space[0] == Name("Indexed") {
		components = 1
	}
	if space, ok := colorSpace.(Array); ok && len(space) == 4 && space[0] == Name("Separation") {
		components = 1
	}
	if space, ok := colorSpace.(Array); ok && len(space) == 2 && (space[0] == Name("CalRGB") || space[0] == Name("Lab")) {
		components = 3
	}
	if space, ok := colorSpace.(Array); ok && len(space) == 2 && space[0] == Name("CalGray") {
		components = 1
	}
	if space, ok := colorSpace.(Array); ok && len(space) == 2 && space[0] == Name("ICCBased") {
		profile, err := i.reader.resolveOptional(space[1])
		if err != nil {
			return 0, err
		}
		stream, ok := profile.(*Stream)
		if !ok {
			return 0, fmt.Errorf("invalid ICC profile stream")
		}
		nVal, err := i.reader.resolveOptional(stream.Dictionary["N"])
		if err != nil {
			return 0, err
		}
		switch nVal {
		case Integer(1), Integer(3), Integer(4):
			components = int(nVal.(Integer))
		default:
			return 0, &UnsupportedError{Feature: "image ICC component count"}
		}
	}
	if components == 0 {
		return 0, &UnsupportedError{Feature: "raw image color space"}
	}
	return components, nil
}

// rawSamples 接管独立解压缓冲，将设备色彩样本或颜色索引解释为图像
// 入参: ctx 取消上下文, data 独立原始样本字节
// 返回: image.Image 样本图像, error 错误信息
func (i *Image) rawSamples(ctx context.Context, data []byte) (image.Image, error) {
	return i.rawSamplesSize(ctx, data, image.Point{})
}

// rawSamplesSize 将独立原始样本解释为图像，有目标尺寸时直接按行盒式降采样
// 入参: ctx 取消上下文, data 独立原始样本字节, target 目标尺寸限制
// 返回: image.Image 样本图像, error 错误信息
func (i *Image) rawSamplesSize(ctx context.Context, data []byte, target image.Point) (image.Image, error) {
	img, _, err := i.rawSamplesSizeBorrowed(ctx, data, target, nil, false, false)
	return img, err
}

// rawSamplesSizeBorrowed 将借用或独立原始样本解释为图像，支持3字节紧凑RGB零拷贝及池缓冲借用避免临时堆分配
// 入参: ctx 取消上下文, data 原始样本字节, target 目标尺寸限制, pooled 调用方池化缓冲（可为nil）, sharedSrc 是否别名源流只读数据, allowRGBPacked 是否允许8位3通道以packedRGB8Image返回
// 返回: image.Image 样本图像, bool 结果是否直接借用了pooled缓冲, error 错误信息
func (i *Image) rawSamplesSizeBorrowed(ctx context.Context, data []byte, target image.Point, pooled *streamBuffer, sharedSrc, allowRGBPacked bool) (image.Image, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	components, err := i.rawSampleComponents()
	if err != nil {
		return nil, false, err
	}
	stride, expected, err := imageSampleSize(i.Width, i.Height, components, i.BitsPerComponent)
	if err != nil {
		return nil, false, err
	}
	if expected > len(data) {
		return nil, false, fmt.Errorf("image sample size mismatch")
	}
	if expected < len(data) {
		for n, value := range data[expected:] {
			if n&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			if value != 0 {
				if i.Warning == nil {
					return nil, false, fmt.Errorf("image sample size mismatch")
				}
				i.Warning(Diagnostic{Message: fmt.Sprintf("image has %d excess sample bytes; decoded using declared dimensions %dx%d", len(data)-expected, i.Width, i.Height)})
				break
			}
		}
		data = data[:expected]
	}
	if target.X > 0 && target.Y > 0 {
		dst := boundedSampleSize(i.Width, i.Height, target)
		if dst.X < i.Width || dst.Y < i.Height {
			result, _, err := i.downsampleRawReaderContext(ctx, bytes.NewReader(data), components, stride, dst, false)
			return result, false, err
		}
	}
	if components == 3 && i.BitsPerComponent == 8 {
		if allowRGBPacked {
			borrowed := pooled != nil
			if !borrowed && (sharedSrc || cap(data) > len(data)+4096) {
				data = bytes.Clone(data)
			}
			return &packedRGB8Image{data: data, rect: image.Rect(0, 0, i.Width, i.Height), stride: stride}, borrowed, nil
		}
		if _, _, err := imageBufferSize(i.Width, i.Height, 4); err != nil {
			return nil, false, err
		}
		out := image.NewNRGBA(image.Rect(0, 0, i.Width, i.Height))
		w := i.Width
		for y := 0; y < i.Height; y++ {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			input := data[y*stride : y*stride+w*3]
			output := out.Pix[y*out.Stride : y*out.Stride+w*4]
			x, si, di := 0, 0, 0
			limit := w - 1
			for ; x+4 <= limit; x, si, di = x+4, si+12, di+16 {
				binary.LittleEndian.PutUint32(output[di:], binary.LittleEndian.Uint32(input[si:])|0xFF000000)
				binary.LittleEndian.PutUint32(output[di+4:], binary.LittleEndian.Uint32(input[si+3:])|0xFF000000)
				binary.LittleEndian.PutUint32(output[di+8:], binary.LittleEndian.Uint32(input[si+6:])|0xFF000000)
				binary.LittleEndian.PutUint32(output[di+12:], binary.LittleEndian.Uint32(input[si+9:])|0xFF000000)
			}
			for ; x < limit; x, si, di = x+1, si+3, di+4 {
				binary.LittleEndian.PutUint32(output[di:], binary.LittleEndian.Uint32(input[si:])|0xFF000000)
			}
			if x < w {
				output[di] = input[si]
				output[di+1] = input[si+1]
				output[di+2] = input[si+2]
				output[di+3] = 255
			}
		}
		return out, false, nil
	}
	maximum := (uint32(1) << i.BitsPerComponent) - 1
	if components == 2 || components == 3 {
		if _, _, err := imageBufferSize(i.Width, i.Height, 8); err != nil {
			return nil, false, err
		}
		out := image.NewNRGBA64(image.Rect(0, 0, i.Width, i.Height))
		for y := 0; y < i.Height; y++ {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			line := data[y*stride : (y+1)*stride]
			for x := 0; x < i.Width; x++ {
				var values [3]uint16
				for c := 0; c < components; c++ {
					values[c] = uint16(uint32(packedSample(line, int64(x)*int64(components)+int64(c), i.BitsPerComponent)) * 65535 / maximum)
				}
				out.SetNRGBA64(x, y, color.NRGBA64{R: values[0], G: values[1], B: values[2], A: 65535})
			}
		}
		return out, false, nil
	}
	borrowed := pooled != nil
	if !borrowed && (sharedSrc || cap(data) > len(data)+4096) {
		data = bytes.Clone(data)
	}
	if components > 4 {
		return &packedDeviceNImage{data: data, rect: image.Rect(0, 0, i.Width, i.Height), stride: stride, depth: i.BitsPerComponent, channels: components}, borrowed, nil
	}
	if components == 4 {
		return &packedCMYKImage{data: data, rect: image.Rect(0, 0, i.Width, i.Height), stride: stride, depth: i.BitsPerComponent}, borrowed, nil
	}
	if i.BitsPerComponent < 8 {
		return &packedGrayImage{data: data, rect: image.Rect(0, 0, i.Width, i.Height), stride: stride, depth: i.BitsPerComponent}, borrowed, nil
	}
	if i.BitsPerComponent == 16 {
		return &image.Gray16{Pix: data, Stride: stride, Rect: image.Rect(0, 0, i.Width, i.Height)}, borrowed, nil
	}
	return &image.Gray{Pix: data, Stride: stride, Rect: image.Rect(0, 0, i.Width, i.Height)}, borrowed, nil
}

// ColorModel 返回透明图像的非预乘颜色模型
// 返回: color.Model 颜色模型
func (s *emptySampleImage) ColorModel() color.Model { return color.NRGBA64Model }

// Bounds 返回声明的图像边界
// 返回: image.Rectangle 图像边界
func (s *emptySampleImage) Bounds() image.Rectangle { return s.rect }

// At 返回None色料的零覆盖率
// 入参: x 横坐标, y 纵坐标
// 返回: color.Color 透明颜色
func (s *emptySampleImage) At(x, y int) color.Color { return color.NRGBA64{} }

// NRGBA64At 返回None色料的零覆盖率十六位颜色
// 入参: x 横坐标, y 纵坐标
// 返回: color.NRGBA64 透明颜色
func (s *emptySampleImage) NRGBA64At(x, y int) color.NRGBA64 { return color.NRGBA64{} }

// RGBA64At 返回None色料的零覆盖率预乘颜色，避免接口装箱
// 入参: x 横坐标, y 纵坐标
// 返回: color.RGBA64 透明颜色
func (s *emptySampleImage) RGBA64At(x, y int) color.RGBA64 { return color.RGBA64{} }

// Opaque 报告图像并非全不透明，恒返回false
// 返回: bool 是否完全不透明
func (s *emptySampleImage) Opaque() bool { return false }

// ReadImage 读取图像XObject描述，按标准选择生效属性，不隐式转换颜色
// 入参: object 图像对象或引用
// 返回: *Image 图像描述, error 错误信息
func (r *Reader) ReadImage(object Object) (*Image, error) {
	return r.readImage(context.Background(), object, nil)
}

// ReadImageWithResources 读取图像并按当前资源解析颜色空间及默认设备色
// 入参: object 图像对象或引用, resources 当前资源字典
// 返回: *Image 图像描述, error 图像或颜色空间错误
func (r *Reader) ReadImageWithResources(object Object, resources Dictionary) (*Image, error) {
	return r.ReadImageWithResourcesContext(context.Background(), object, resources)
}

// ReadImageWithResourcesContext 在取消上下文内读取图像并按当前资源解析颜色空间及默认设备色
// 入参: ctx 取消上下文, object 图像对象或引用, resources 当前资源字典
// 返回: *Image 图像描述, error 图像、颜色空间或取消错误
func (r *Reader) ReadImageWithResourcesContext(ctx context.Context, object Object, resources Dictionary) (*Image, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resources == nil {
		resources = Dictionary{}
	}
	return r.readImage(ctx, object, resources)
}

// readImage 在取消上下文内读取图像XObject描述，并在给定资源时先解析颜色空间再推导JPX默认位深
// 入参: ctx 取消上下文, object 图像对象或引用, resources 可选当前资源字典
// 返回: *Image 图像描述, error 图像、颜色空间或取消错误
func (r *Reader) readImage(ctx context.Context, object Object, resources Dictionary) (*Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolved, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	stream, ok := resolved.(*Stream)
	if !ok || stream == nil {
		return nil, fmt.Errorf("expected image XObject")
	}
	kind, err := r.Resolve(stream.Dictionary["Subtype"])
	if err != nil {
		return nil, err
	}
	if kind != Name("Image") {
		return nil, fmt.Errorf("expected image XObject")
	}
	dict := stream.Dictionary
	readInteger := func(key Name) (int64, error) {
		value, err := r.Resolve(dict[key])
		if err != nil {
			return 0, err
		}
		n, ok := value.(Integer)
		if !ok {
			return 0, fmt.Errorf("invalid image %s", key)
		}
		return int64(n), nil
	}
	w, widthErr := readInteger("Width")
	h, heightErr := readInteger("Height")
	if widthErr != nil || heightErr != nil || w <= 0 || h <= 0 || uint64(w) > uint64(^uint(0)>>1) || uint64(h) > uint64(^uint(0)>>1) {
		width, height := 0, 0
		var encodedErr error
		if r.warning != nil {
			width, height, encodedErr = r.encodedImageDimensions(ctx, stream)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if r.warning != nil && encodedErr == nil && width > 0 && height > 0 {
			w, h = int64(width), int64(height)
			r.warning(Diagnostic{Message: fmt.Sprintf("invalid image dictionary dimensions; using encoded image dimensions %dx%d", width, height)})
		} else if widthErr != nil {
			return nil, widthErr
		} else if heightErr != nil {
			return nil, heightErr
		} else {
			return nil, fmt.Errorf("invalid image dimensions or platform integer overflow")
		}
	}
	maskObject, err := r.Resolve(dict["ImageMask"])
	if err != nil {
		return nil, err
	}
	mask := false
	if maskObject != nil {
		b, ok := maskObject.(Boolean)
		if !ok {
			return nil, fmt.Errorf("invalid image mask flag")
		}
		mask = bool(b)
	}
	var space Object
	effectiveColorSpace := false
	imageMask := dict["Mask"]
	if mask {
		imageMask = nil
	} else {
		space, err = r.resolveColorSpace(dict["ColorSpace"])
		if err != nil {
			return nil, err
		}
		space = normalizeDeviceColorSpace(space)
		if resources != nil && space != nil {
			space, err = r.resourceColorSpaceContext(ctx, space, resources)
			if err != nil {
				return nil, err
			}
			space = normalizeDeviceColorSpace(space)
			effectiveColorSpace = true
		}
	}
	bits := int64(1)
	var embeddedSpace Object
	var jpxDepth int
	var jxlDepth int
	var jxlSlot *jxlDecoderSlot
	if !mask {
		jpxDepth, embeddedSpace, err = r.jpxDefaults(ctx, stream, space)
		if err != nil {
			return nil, err
		}
		if jpxDepth != 0 {
			bits = int64(jpxDepth)
		} else {
			jxlDepth, embeddedSpace, jxlSlot, err = r.jxlDefaults(ctx, stream, space)
			if err != nil {
				return nil, err
			}
			if jxlDepth != 0 {
				bits = int64(jxlDepth)
			}
		}
		if space == nil {
			space = embeddedSpace
			if resources != nil {
				space, err = r.resourceColorSpaceContext(ctx, space, resources)
				if err != nil {
					return nil, err
				}
				space = normalizeDeviceColorSpace(space)
				effectiveColorSpace = true
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if jpxDepth == 0 && (dict["BitsPerComponent"] != nil || !mask && jxlDepth == 0) {
		bits, err = readInteger("BitsPerComponent")
		if err != nil {
			return nil, err
		}
	}
	if jpxDepth == 0 && jxlDepth == 0 {
		if bits != 1 && bits != 2 && bits != 4 && bits != 8 && bits != 16 {
			return nil, fmt.Errorf("invalid image component depth")
		}
	} else if bits < 1 || bits > 16 {
		return nil, fmt.Errorf("invalid image component depth")
	}
	if mask && bits != 1 {
		return nil, fmt.Errorf("invalid stencil component depth")
	}
	var decodeObject Object
	if jpxDepth == 0 {
		decodeObject, err = r.Resolve(dict["Decode"])
		if err != nil {
			return nil, err
		}
	}
	decode, ok := decodeObject.(Array)
	if decodeObject != nil && !ok {
		return nil, fmt.Errorf("invalid image decode array")
	}
	interpolate, err := r.Resolve(dict["Interpolate"])
	if err != nil {
		return nil, err
	}
	if interpolate != nil && interpolate != Boolean(true) && interpolate != Boolean(false) {
		return nil, fmt.Errorf("invalid image interpolation flag")
	}
	var intent Name
	value, err := r.Resolve(dict["Intent"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		var ok bool
		intent, ok = value.(Name)
		if !ok {
			return nil, fmt.Errorf("invalid image rendering intent")
		}
		intent = normalizeRenderingIntent(intent)
	}
	var jpxSlot *jpxDecoderSlot
	if jpxDepth != 0 {
		jpxSlot = &jpxDecoderSlot{}
	}
	return &Image{Width: int(w), Height: int(h), BitsPerComponent: int(bits), ColorSpace: space, Intent: intent, Decode: decode, ImageMask: mask, Interpolate: interpolate == Boolean(true), Mask: imageMask, SoftMask: dict["SMask"], Stream: stream, reader: r, effectiveColorSpace: effectiveColorSpace, jpxSlot: jpxSlot, jxlSlot: jxlSlot, resKey: &imageResourceKeySlot{}}, nil
}

// ColorModel 返回可无损表达原始采样精度的非预乘颜色模型
// 返回: color.Model 颜色模型
func (s *deviceSampleImage) ColorModel() color.Model {
	if s.byteExact {
		return color.NRGBAModel
	}
	return color.NRGBA64Model
}

// Bounds 返回对齐后的图像边界
// 返回: image.Rectangle 图像边界
func (s *deviceSampleImage) Bounds() image.Rectangle { return s.source.Bounds() }

// Opaque 对无透明度来源的图像直接返回结果，其余图像按覆盖率检查
// 返回: bool 是否完全不透明
func (s *deviceSampleImage) Opaque() bool {
	if s.mask == nil {
		opaque := !s.embedded
		if s.embedded {
			if source, ok := s.source.(interface{ Opaque() bool }); ok {
				opaque = source.Opaque()
			}
		}
		if opaque && s.palette != nil {
			for _, pixel := range s.palette.colors {
				if pixel.A != 65535 {
					opaque = false
					break
				}
			}
		}
		if opaque {
			return true
		}
	}
	bounds := s.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if s.NRGBA64At(x, y).A != 65535 {
				return false
			}
		}
	}
	return true
}

// At 按原始采样精度返回非预乘颜色，边界外透明
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 像素颜色
func (s *deviceSampleImage) At(x, y int) color.Color {
	pixel := s.NRGBA64At(x, y)
	if s.byteExact {
		return color.NRGBA{R: uint8(pixel.R >> 8), G: uint8(pixel.G >> 8), B: uint8(pixel.B >> 8), A: uint8(pixel.A >> 8)}
	}
	return pixel
}

// NRGBA64At 直接读取非预乘颜色，避免逐像素接口分配
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 像素颜色
func (s *deviceSampleImage) NRGBA64At(x, y int) color.NRGBA64 {
	if !image.Pt(x, y).In(s.Bounds()) {
		return color.NRGBA64{}
	}
	pixel := imageNRGBA64At(s.source, x, y)
	return s.combine(pixel, x, y)
}

// RGBA64At 直接返回预乘十六位颜色以实现image.RGBA64Image，彻底消除At的接口装箱
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 预乘像素颜色
func (s *deviceSampleImage) RGBA64At(x, y int) color.RGBA64 {
	p := s.NRGBA64At(x, y)
	a := uint32(p.A)
	return color.RGBA64{
		R: uint16(uint32(p.R) * a / 65535),
		G: uint16(uint32(p.G) * a / 65535),
		B: uint16(uint32(p.B) * a / 65535),
		A: p.A,
	}
}

// canWriteRowRGBA8 零分配预检当前deviceSampleImage是否支持writeRowRGBA8逐行合成快路径
// 返回: bool 是否支持逐行合成快路径
func (s *deviceSampleImage) canWriteRowRGBA8() bool {
	if s == nil || !s.byteExact || s.embedded || s.source == nil {
		return false
	}
	b := s.source.Bounds()
	if b.Empty() {
		return false
	}
	if s.mask != nil && s.mask.source == nil {
		return false
	}
	if s.palette != nil {
		if len(s.palette.colors) == 0 {
			return false
		}
		switch src := s.source.(type) {
		case *image.Gray:
			return s.maximum == 255
		case *packedGrayImage:
			return src.depth > 0 && src.depth <= 8 && s.maximum == float64((uint(1)<<uint(src.depth))-1)
		default:
			return false
		}
	}
	switch src := s.source.(type) {
	case *image.NRGBA, *image.RGBA, *image.Gray, *image.YCbCr, *packedRGB8Image:
		return true
	case *packedGrayImage:
		return src.depth == 1 || src.depth == 2 || src.depth == 4 || src.depth == 8
	case *jpxSampleImage:
		return !src.cmyk && !src.ycc && (len(src.channels) == 1 || len(src.channels) == 3) && src.channelsMax8(false)
	default:
		return false
	}
}

// writeRowRGBA8 为8位精确常见RGB/Gray/YCbCr/Indexed/JPX图像及同尺寸SMask/1位遮罩提供零虚调用行级合成快路径
// 入参: ctx 取消上下文, dst 目标4字节RGBA行缓冲, y 源行纵坐标, premul 是否输出预乘RGBA
// 返回: bool 是否命中快路径, error 解码或取消错误
func (s *deviceSampleImage) writeRowRGBA8(ctx context.Context, dst []byte, y int, premul bool) (bool, error) {
	if !s.byteExact || s.embedded {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	b := s.source.Bounds()
	w := b.Dx()
	if y < b.Min.Y || y >= b.Max.Y || len(dst) < w*4 {
		return false, nil
	}
	var maskGray *image.Gray
	var maskPacked *packedGrayImage
	var alphaRow []byte
	var alphaStack [2048]byte
	var bitA0, bitA1 uint8
	hasMask := s.mask != nil
	if hasMask {
		if s.mask.source.Bounds() == b {
			switch ms := s.mask.source.(type) {
			case *image.Gray:
				maskGray = ms
			case *packedGrayImage:
				if ms.depth == 1 {
					maskPacked = ms
					bitA0, bitA1 = 0, 255
				}
			case *mappedGrayImage:
				if ms.byteExact && ms.source != nil && ms.source.depth == 1 {
					maskPacked = ms.source
					bitA0, bitA1 = uint8(ms.lookup[0]>>8), uint8(ms.lookup[1]>>8)
				}
			}
			if maskPacked != nil && s.inverted {
				bitA0, bitA1 = 255-bitA0, 255-bitA1
			}
		}
		if maskGray == nil && maskPacked == nil {
			if w <= len(alphaStack) {
				alphaRow = alphaStack[:w]
			} else {
				alphaRow = make([]byte, w)
			}
			if err := s.mask.WriteAlphaRow8(ctx, alphaRow, y, s.inverted); err != nil {
				return false, err
			}
		}
	}
	var mRow []byte
	if maskGray != nil {
		mRow = maskGray.Pix[maskGray.PixOffset(b.Min.X, y):]
	} else if maskPacked != nil {
		mRow = maskPacked.data[(y-b.Min.Y)*maskPacked.stride:]
	}
	inv := s.inverted
	readMaskAlpha := func(x int) uint8 {
		if alphaRow != nil {
			return alphaRow[x]
		}
		if maskGray != nil {
			a := mRow[x]
			if inv {
				a = 255 - a
			}
			return a
		}
		if (mRow[x>>3]>>uint(7-(x&7)))&1 == 0 {
			return bitA0
		}
		return bitA1
	}
	writePixel := func(off int, r, g, bl, a uint8) {
		if premul && a != 255 {
			if a == 0 {
				dst[off], dst[off+1], dst[off+2], dst[off+3] = 0, 0, 0, 0
				return
			}
			a32 := uint32(a)
			tR := uint32(r)*a32 + 128
			tG := uint32(g)*a32 + 128
			tB := uint32(bl)*a32 + 128
			dst[off] = uint8((tR + (tR >> 8)) >> 8)
			dst[off+1] = uint8((tG + (tG >> 8)) >> 8)
			dst[off+2] = uint8((tB + (tB >> 8)) >> 8)
			dst[off+3] = a
			return
		}
		dst[off], dst[off+1], dst[off+2], dst[off+3] = r, g, bl, a
	}
	if s.palette != nil {
		palColors := s.palette.colors
		maxIdx := len(palColors) - 1
		if maxIdx < 0 {
			return false, nil
		}
		switch src := s.source.(type) {
		case *image.Gray:
			if s.maximum != 255 {
				return false, nil
			}
			sRow := src.Pix[src.PixOffset(b.Min.X, y):]
			for x := 0; x < w; x++ {
				idx := min(int(sRow[x]), maxIdx)
				c := palColors[idx]
				ca := uint8(c.A >> 8)
				if hasMask {
					ma := readMaskAlpha(x)
					if ca == 255 {
						ca = ma
					} else if ma != 255 {
						ca = uint8((uint32(ca) * 257 * uint32(ma) * 257 / 65535) >> 8)
					}
				}
				writePixel(x*4, uint8(c.R>>8), uint8(c.G>>8), uint8(c.B>>8), ca)
			}
			return true, nil
		case *packedGrayImage:
			if src.depth <= 0 || src.depth > 8 || s.maximum != float64((uint(1)<<uint(src.depth))-1) {
				return false, nil
			}
			sRow := src.data[(y-b.Min.Y)*src.stride:]
			for x := 0; x < w; x++ {
				idx := min(int(packedSample(sRow, int64(x), src.depth)), maxIdx)
				c := palColors[idx]
				ca := uint8(c.A >> 8)
				if hasMask {
					ma := readMaskAlpha(x)
					if ca == 255 {
						ca = ma
					} else if ma != 255 {
						ca = uint8((uint32(ca) * 257 * uint32(ma) * 257 / 65535) >> 8)
					}
				}
				writePixel(x*4, uint8(c.R>>8), uint8(c.G>>8), uint8(c.B>>8), ca)
			}
			return true, nil
		}
		return false, nil
	}
	switch src := s.source.(type) {
	case *image.NRGBA:
		sRow := src.Pix[src.PixOffset(b.Min.X, y):]
		if !hasMask {
			for x := 0; x < w; x++ {
				off := x * 4
				dst[off], dst[off+1], dst[off+2], dst[off+3] = sRow[off], sRow[off+1], sRow[off+2], 255
			}
			return true, nil
		}
		if maskGray != nil {
			for x := 0; x < w; x++ {
				a := mRow[x]
				if inv {
					a = 255 - a
				}
				off := x * 4
				writePixel(off, sRow[off], sRow[off+1], sRow[off+2], a)
			}
			return true, nil
		}
		if alphaRow != nil {
			for x := 0; x < w; x++ {
				off := x * 4
				writePixel(off, sRow[off], sRow[off+1], sRow[off+2], alphaRow[x])
			}
			return true, nil
		}
		for x := 0; x < w; x++ {
			a := bitA0
			if (mRow[x>>3]>>uint(7-(x&7)))&1 != 0 {
				a = bitA1
			}
			off := x * 4
			writePixel(off, sRow[off], sRow[off+1], sRow[off+2], a)
		}
		return true, nil
	case *image.RGBA:
		sRow := src.Pix[src.PixOffset(b.Min.X, y):]
		if !hasMask {
			for x := 0; x < w; x++ {
				off := x * 4
				r, g, bl := unpremulRGBA8Pixel(sRow[off], sRow[off+1], sRow[off+2], sRow[off+3])
				dst[off], dst[off+1], dst[off+2], dst[off+3] = r, g, bl, 255
			}
			return true, nil
		}
		for x := 0; x < w; x++ {
			a := readMaskAlpha(x)
			off := x * 4
			r, g, bl := unpremulRGBA8Pixel(sRow[off], sRow[off+1], sRow[off+2], sRow[off+3])
			writePixel(off, r, g, bl, a)
		}
		return true, nil
	case *image.Gray:
		sRow := src.Pix[src.PixOffset(b.Min.X, y):]
		if !hasMask {
			for x := 0; x < w; x++ {
				v := sRow[x]
				off := x * 4
				dst[off], dst[off+1], dst[off+2], dst[off+3] = v, v, v, 255
			}
			return true, nil
		}
		if maskGray != nil {
			for x := 0; x < w; x++ {
				a := mRow[x]
				if inv {
					a = 255 - a
				}
				v := sRow[x]
				writePixel(x*4, v, v, v, a)
			}
			return true, nil
		}
		for x := 0; x < w; x++ {
			v := sRow[x]
			writePixel(x*4, v, v, v, readMaskAlpha(x))
		}
		return true, nil
	case *packedGrayImage:
		if src.depth != 1 && src.depth != 2 && src.depth != 4 && src.depth != 8 {
			return false, nil
		}
		sRow := src.data[(y-b.Min.Y)*src.stride:]
		scale := uint8(255 / ((1 << src.depth) - 1))
		for x := 0; x < w; x++ {
			v := uint8(packedSample(sRow, int64(x), src.depth)) * scale
			if !hasMask {
				off := x * 4
				dst[off], dst[off+1], dst[off+2], dst[off+3] = v, v, v, 255
				continue
			}
			writePixel(x*4, v, v, v, readMaskAlpha(x))
		}
		return true, nil
	case *packedRGB8Image:
		sRow := src.data[(y-b.Min.Y)*src.stride:]
		if !hasMask {
			for x := 0; x < w; x++ {
				si, di := x*3, x*4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = sRow[si], sRow[si+1], sRow[si+2], 255
			}
			return true, nil
		}
		for x := 0; x < w; x++ {
			si, di := x*3, x*4
			writePixel(di, sRow[si], sRow[si+1], sRow[si+2], readMaskAlpha(x))
		}
		return true, nil
	case *jpxSampleImage:
		ch := len(src.channels)
		if src.cmyk || src.ycc || (ch != 1 && ch != 3) || !src.channelsMax8(false) {
			return false, nil
		}
		var jpxStack [6144]byte
		var jpxBuf []byte
		if w*ch <= len(jpxStack) {
			jpxBuf = jpxStack[:w*ch]
		} else {
			jpxBuf = make([]byte, w*ch)
		}
		ok, err := src.readRowPacked8(ctx, jpxBuf, y, false, nil)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		if ch == 1 {
			if !hasMask {
				for x := 0; x < w; x++ {
					v := jpxBuf[x]
					di := x * 4
					dst[di], dst[di+1], dst[di+2], dst[di+3] = v, v, v, 255
				}
				return true, nil
			}
			for x := 0; x < w; x++ {
				v := jpxBuf[x]
				writePixel(x*4, v, v, v, readMaskAlpha(x))
			}
			return true, nil
		}
		if !hasMask {
			for x := 0; x < w; x++ {
				si, di := x*3, x*4
				dst[di], dst[di+1], dst[di+2], dst[di+3] = jpxBuf[si], jpxBuf[si+1], jpxBuf[si+2], 255
			}
			return true, nil
		}
		for x := 0; x < w; x++ {
			si, di := x*3, x*4
			writePixel(di, jpxBuf[si], jpxBuf[si+1], jpxBuf[si+2], readMaskAlpha(x))
		}
		return true, nil
	case *image.YCbCr:
		yOff := src.YOffset(b.Min.X, y)
		cOff := src.COffset(b.Min.X, y)
		yRow := src.Y[yOff:]
		cbRow := src.Cb[cOff:]
		crRow := src.Cr[cOff:]
		shiftX := uint(0)
		switch src.SubsampleRatio {
		case image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420:
			shiftX = 1
		case image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410:
			shiftX = 2
		}
		cBaseX := b.Min.X >> shiftX
		if !hasMask {
			for x := 0; x < w; x++ {
				ci := ((b.Min.X + x) >> shiftX) - cBaseX
				r, g, bl := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
				off := x * 4
				dst[off], dst[off+1], dst[off+2], dst[off+3] = r, g, bl, 255
			}
			return true, nil
		}
		if maskGray != nil {
			for x := 0; x < w; x++ {
				a := mRow[x]
				if inv {
					a = 255 - a
				}
				off := x * 4
				if premul && a == 0 {
					dst[off], dst[off+1], dst[off+2], dst[off+3] = 0, 0, 0, 0
					continue
				}
				ci := ((b.Min.X + x) >> shiftX) - cBaseX
				r, g, bl := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
				writePixel(off, r, g, bl, a)
			}
			return true, nil
		}
		for x := 0; x < w; x++ {
			a := readMaskAlpha(x)
			off := x * 4
			if premul && a == 0 {
				dst[off], dst[off+1], dst[off+2], dst[off+3] = 0, 0, 0, 0
				continue
			}
			ci := ((b.Min.X + x) >> shiftX) - cBaseX
			r, g, bl := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
			writePixel(off, r, g, bl, a)
		}
		return true, nil
	}
	return false, nil
}

// combine 将已采样颜色与索引色、内嵌透明度和显式遮罩合成
// 入参: pixel 非预乘颜色, x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 合成颜色
func (s *deviceSampleImage) combine(pixel color.NRGBA64, x, y int) color.NRGBA64 {
	alpha := uint32(65535)
	if s.mask != nil {
		gray := imageRGBA64At(s.mask, x, y)
		alpha = uint32(gray.R)
		if s.inverted {
			alpha = 65535 - alpha
		}
	}
	return s.combineAlpha(pixel, alpha)
}

// combineAlpha 将已采样颜色和遮罩覆盖率合成，保持索引色及精度规则
// 入参: pixel 非预乘颜色, alpha 遮罩覆盖率
// 返回: color.NRGBA64 合成颜色
func (s *deviceSampleImage) combineAlpha(pixel color.NRGBA64, alpha uint32) color.NRGBA64 {
	if !s.embedded {
		pixel.A = 65535
	}
	if s.palette != nil {
		index := int(math.Max(0, math.Min(float64(len(s.palette.colors)-1), math.Round(float64(pixel.R)/65535*s.maximum))))
		alpha := pixel.A
		pixel = s.palette.colors[index]
		if s.embedded {
			pixel.A = uint16(uint32(pixel.A) * uint32(alpha) / 65535)
		}
	}
	pixel.A = uint16(uint32(pixel.A) * alpha / 65535)
	if s.byteExact {
		pixel = color.NRGBA64{R: pixel.R >> 8 * 257, G: pixel.G >> 8 * 257, B: pixel.B >> 8 * 257, A: pixel.A >> 8 * 257}
	}
	return pixel
}

// ColorModel 返回原始图像的颜色模型
// 返回: color.Model 颜色模型
func (s *imageResample) ColorModel() color.Model { return s.source.ColorModel() }

// Bounds 返回合成图像的采样边界
// 返回: image.Rectangle 采样边界
func (s *imageResample) Bounds() image.Rectangle { return s.bounds }

// At 按像素中心执行最近邻或双线性采样，保留原始设备色和专色分量
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 采样颜色
func (s *imageResample) At(x, y int) color.Color {
	b := s.source.Bounds()
	if b == s.bounds {
		if source, ok := s.source.(*image.CMYK); ok {
			pixel, _ := imageCMYKSample(source.CMYKAt(x, y))
			return pixel
		}
		return s.source.At(x, y)
	}
	sx := (float64(x-s.bounds.Min.X)+.5)*float64(b.Dx())/float64(s.bounds.Dx()) - .5
	sy := (float64(y-s.bounds.Min.Y)+.5)*float64(b.Dy())/float64(s.bounds.Dy()) - .5
	if !s.interpolate {
		pixel := s.source.At(b.Min.X+min(b.Dx()-1, max(0, int(math.Floor(sx+.5)))), b.Min.Y+min(b.Dy()-1, max(0, int(math.Floor(sy+.5)))))
		if _, ok := pixel.(color.CMYK); ok {
			sample, _ := imageCMYKSample(pixel)
			return sample
		}
		return pixel
	}
	x0, y0 := int(math.Floor(sx)), int(math.Floor(sy))
	fx, fy := sx-float64(x0), sy-float64(y0)
	if _, ok := s.source.At(b.Min.X, b.Min.Y).(imageComponentSample); ok {
		var sample resampledDeviceNSample
		for dy := 0; dy < 2; dy++ {
			for dx := 0; dx < 2; dx++ {
				weightX, weightY := 1-fx, 1-fy
				if dx == 1 {
					weightX = fx
				}
				if dy == 1 {
					weightY = fy
				}
				index := 2*dy + dx
				sample.samples[index] = s.source.At(b.Min.X+min(b.Dx()-1, max(0, x0+dx)), b.Min.Y+min(b.Dy()-1, max(0, y0+dy))).(imageComponentSample)
				sample.weights[index] = weightX * weightY
			}
		}
		return sample
	}
	var values [4]float64
	var alpha float64
	first := s.source.At(b.Min.X, b.Min.Y)
	_, cmyk := imageCMYKSample(first)
	cmykAlpha := false
	if sample, ok := first.(jpxSample); ok && sample.cmyk {
		cmykAlpha = true
	}
	for dy := 0; dy < 2; dy++ {
		for dx := 0; dx < 2; dx++ {
			weightX, weightY := 1-fx, 1-fy
			if dx == 1 {
				weightX = fx
			}
			if dy == 1 {
				weightY = fy
			}
			weight := weightX * weightY
			pixel := s.source.At(b.Min.X+min(b.Dx()-1, max(0, x0+dx)), b.Min.Y+min(b.Dy()-1, max(0, y0+dy)))
			if cmyk {
				c, _ := imageCMYKSample(pixel)
				for i, v := range c {
					values[i] += float64(v) * weight
				}
				if cmykAlpha {
					alpha += float64(pixel.(jpxSample).alpha) * weight
				}
				continue
			}
			r, g, b, a := pixel.RGBA()
			for i, v := range [4]uint32{r, g, b, a} {
				values[i] += float64(v) * weight
			}
		}
	}
	if cmyk {
		sample := cmykSample{uint16(math.Round(values[0])), uint16(math.Round(values[1])), uint16(math.Round(values[2])), uint16(math.Round(values[3]))}
		if cmykAlpha {
			return jpxSample{values: sample, alpha: uint16(math.Round(alpha)), cmyk: true}
		}
		return sample
	}
	return color.RGBA64{R: uint16(math.Round(values[0])), G: uint16(math.Round(values[1])), B: uint16(math.Round(values[2])), A: uint16(math.Round(values[3]))}
}

// RGBA 返回不透明的设备色预览，原始分量由图像解码流程解释
// 返回: uint32 红、绿、蓝及透明度
func (c cmykSample) RGBA() (uint32, uint32, uint32, uint32) {
	values := [4]float64{float64(c[0]) / 65535, float64(c[1]) / 65535, float64(c[2]) / 65535, float64(c[3]) / 65535}
	rgb := deviceCMYKRGB(values[:])
	return uint32(math.Round(rgb[0] * 65535)), uint32(math.Round(rgb[1] * 65535)), uint32(math.Round(rgb[2] * 65535)), 65535
}

// ColorModel 返回八位非预乘颜色模型
// 返回: color.Model 颜色模型
func (s *packedRGB8Image) ColorModel() color.Model { return color.NRGBAModel }

// Bounds 返回紧凑RGB样本边界
// 返回: image.Rectangle 图像边界
func (s *packedRGB8Image) Bounds() image.Rectangle { return s.rect }

// At 按8位RGB返回非预乘颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 像素颜色
func (s *packedRGB8Image) At(x, y int) color.Color {
	if x < s.rect.Min.X || x >= s.rect.Max.X || y < s.rect.Min.Y || y >= s.rect.Max.Y {
		return color.NRGBA{}
	}
	off := (y-s.rect.Min.Y)*s.stride + (x-s.rect.Min.X)*3
	return color.NRGBA{R: s.data[off], G: s.data[off+1], B: s.data[off+2], A: 255}
}

// NRGBA64At 直接读取十六位非预乘不透明颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.NRGBA64 像素颜色
func (s *packedRGB8Image) NRGBA64At(x, y int) color.NRGBA64 {
	if x < s.rect.Min.X || x >= s.rect.Max.X || y < s.rect.Min.Y || y >= s.rect.Max.Y {
		return color.NRGBA64{}
	}
	off := (y-s.rect.Min.Y)*s.stride + (x-s.rect.Min.X)*3
	return color.NRGBA64{R: uint16(s.data[off]) * 257, G: uint16(s.data[off+1]) * 257, B: uint16(s.data[off+2]) * 257, A: 65535}
}

// RGBA64At 直接读取十六位不透明预乘颜色
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 像素颜色
func (s *packedRGB8Image) RGBA64At(x, y int) color.RGBA64 {
	if x < s.rect.Min.X || x >= s.rect.Max.X || y < s.rect.Min.Y || y >= s.rect.Max.Y {
		return color.RGBA64{}
	}
	off := (y-s.rect.Min.Y)*s.stride + (x-s.rect.Min.X)*3
	return color.RGBA64{R: uint16(s.data[off]) * 257, G: uint16(s.data[off+1]) * 257, B: uint16(s.data[off+2]) * 257, A: 65535}
}

// ColorModel 返回保留十六位四色样本的颜色模型
// 返回: color.Model 颜色模型
func (s *packedCMYKImage) ColorModel() color.Model {
	return color.ModelFunc(func(c color.Color) color.Color {
		if sample, ok := imageCMYKSample(c); ok {
			return sample
		}
		r, g, b, _ := c.RGBA()
		white := max(r, g, b)
		if white == 0 {
			return cmykSample{0, 0, 0, 65535}
		}
		return cmykSample{uint16(white - r), uint16(white - g), uint16(white - b), uint16(65535 - white)}
	})
}

// Bounds 返回原始样本边界
// 返回: image.Rectangle 图像边界
func (s *packedCMYKImage) Bounds() image.Rectangle { return s.rect }

// At 读取逐行打包的四色分量，边界外返回零透明度
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 样本颜色
func (s *packedCMYKImage) At(x, y int) color.Color {
	if !image.Pt(x, y).In(s.rect) {
		return color.RGBA64{}
	}
	return s.sample(x, y)
}

// RGBA64At 直接返回转换后的十六位不透明RGB颜色，避免At的接口装箱
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 像素颜色
func (s *packedCMYKImage) RGBA64At(x, y int) color.RGBA64 {
	if !image.Pt(x, y).In(s.rect) {
		return color.RGBA64{}
	}
	r, g, b, a := s.sample(x, y).RGBA()
	return color.RGBA64{R: uint16(r), G: uint16(g), B: uint16(b), A: uint16(a)}
}

// sample 读取已校验边界内的打包四色，供解码循环复用而不创建color.Color接口
// 入参: x 横向坐标, y 纵向坐标
// 返回: cmykSample 原始四色分量
func (s *packedCMYKImage) sample(x, y int) cmykSample {
	line := s.data[(y-s.rect.Min.Y)*s.stride:]
	var sample cmykSample
	for c := range sample {
		value := uint32(packedSample(line, int64(x-s.rect.Min.X)*4+int64(c), s.depth))
		v := uint16(value * 65535 / ((uint32(1) << s.depth) - 1))
		if s.inverted {
			v = 65535 - v
		}
		sample[c] = v
	}
	return sample
}

// ColorModel 返回十六位灰度模型
// 返回: color.Model 颜色模型
func (s *packedGrayImage) ColorModel() color.Model { return color.Gray16Model }

// Bounds 返回原始采样边界
// 返回: image.Rectangle 图像边界
func (s *packedGrayImage) Bounds() image.Rectangle { return s.rect }

// At 将单个紧凑样本无损展开为十六位灰度，边界外返回零值
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.Color 灰度样本
func (s *packedGrayImage) At(x, y int) color.Color {
	if !image.Pt(x, y).In(s.rect) {
		return color.Gray16{}
	}
	line := s.data[(y-s.rect.Min.Y)*s.stride:]
	value := uint32(packedSample(line, int64(x-s.rect.Min.X), s.depth))
	return color.Gray16{Y: uint16(value * 65535 / ((uint32(1) << s.depth) - 1))}
}

// RGBA64At 直接返回十六位灰度预乘颜色，避免At的接口装箱
// 入参: x 横向坐标, y 纵向坐标
// 返回: color.RGBA64 灰度样本
func (s *packedGrayImage) RGBA64At(x, y int) color.RGBA64 {
	if !image.Pt(x, y).In(s.rect) {
		return color.RGBA64{}
	}
	line := s.data[(y-s.rect.Min.Y)*s.stride:]
	value := uint16(uint32(packedSample(line, int64(x-s.rect.Min.X), s.depth)) * 65535 / ((uint32(1) << s.depth) - 1))
	return color.RGBA64{R: value, G: value, B: value, A: 65535}
}
