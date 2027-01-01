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
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"io/fs"
	"math"
	"os"
	"reflect"
	"strconv"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	gfxsvg "github.com/xiaoqidun/gfxgo/svg"
)

// 页面边界框类型枚举
const (
	BoxCrop PageBox = iota
	BoxMedia
	BoxBleed
	BoxTrim
	BoxArt
)

// 渲染器跨页共享图像与表单缓存容量上限
const (
	maxSharedRenderImages           = 64
	maxSharedRenderImageBytes       = 64 << 20
	maxSingleSharedRenderImageBytes = 16 << 20
	maxSharedRenderForms            = 128
)

// maxPageGlyphXformCache 限制单页内预变换字形点序列缓存的最大条目数
const maxPageGlyphXformCache = 2048

// errSharedImageFlightPanicked 表示跨页图像singleflight解码执行者发生panic导致本次并发加载中止
var errSharedImageFlightPanicked = errors.New("shared image flight panicked")

// PageBox 定义渲染采用的PDF页面裁切边界框类型
type PageBox uint8

// RenderOptions 配置PDF页面光栅化渲染参数，Limits零值字段表示不限制，如需限制可显式配置或传入gfxgo.DefaultLimits()
type RenderOptions struct {
	DPI             float64
	Scale           float64
	Box             PageBox
	Region          *image.Rectangle
	Background      *color.RGBA
	Annotations     *bool
	Workers         int
	Limits          gfxgo.Limits
	Fonts           FontOptions
	OptionalContent func(Object) (bool, error)
	Warning         func(Diagnostic)
}

// SVGOptions 配置PDF页面矢量SVG导出参数，Limits零值字段表示不限制，如需限制可显式配置或传入gfxgo.DefaultLimits()
type SVGOptions struct {
	Box             PageBox
	Background      *color.RGBA
	Annotations     *bool
	Precision       int
	FallbackDPI     float64
	Limits          gfxgo.Limits
	Fonts           FontOptions
	OptionalContent func(Object) (bool, error)
	Warning         func(Diagnostic)
}

// Renderer 提供复用页面索引、跨页图像表单缓存与三级字体缓存的PDF多页渲染器
// 实例需单Goroutine顺序使用，多核并行渲染请调用Fork克隆独立工作视图
type Renderer struct {
	reader        *Reader
	publicReader  *Reader
	owned         bool
	opts          RenderOptions
	fonts         *fontRegistry
	sharedCache   *rendererSharedCache
	warnMu        *sync.Mutex
	readerWarning func(Diagnostic)
	mu            sync.Mutex
	pages         []*Page
	boundPages    map[int]*Page
	publicPages   map[int]*Page
	needsBind     bool
	loaded        bool
	pngEncoder    *gfxgo.PNGEncoder
}

// formSceneKey 按表单流、坐标变换、边界、页面视口、倍率、图像像素上限、字体注册表与继承状态指纹标识跨页复用的只读gfxgo.Scene
type formSceneKey struct {
	stream         *Stream
	bounds         Rectangle
	matrix         Matrix
	pageBox        Rectangle
	renderScale    float64
	maxImagePixels int64
	fontRegID      uint64
	recordTags     bool
	inheritHash    uint64
}

// sharedImageNode 保存跨页共享图像LRU节点
type sharedImageNode struct {
	key  imageSurfaceKey
	val  *cachedImageSurface
	cost int64
	prev *sharedImageNode
	next *sharedImageNode
}

// sharedImageFlight 合并并发解码同一跨页图像的singleflight槽
type sharedImageFlight struct {
	done    chan struct{}
	val     *cachedImageSurface
	shared  bool
	err     error
	waiters int
}

// sharedFormNode 保存跨页共享Form XObject场景LRU节点
type sharedFormNode struct {
	key   formSceneKey
	scene *gfxgo.Scene
	prev  *sharedFormNode
	next  *sharedFormNode
}

// rendererSharedCache 在Renderer及其所有Fork之间并发安全共享有界图像表面与Form XObject场景LRU
type rendererSharedCache struct {
	imgMu     sync.Mutex
	imgMap    map[imageSurfaceKey]*sharedImageNode
	imgFlight map[imageSurfaceKey]*sharedImageFlight
	imgHead   *sharedImageNode
	imgTail   *sharedImageNode
	imgBytes  int64
	formMu    sync.Mutex
	formMap   map[formSceneKey]*sharedFormNode
	formHead  *sharedFormNode
	formTail  *sharedFormNode
}

// imageSurfaceKey 按流指针、遮罩流、像素需求、渲染意图、有效色彩空间及黑版底色去除函数隔离图像表面缓存
type imageSurfaceKey struct {
	stream         *Stream
	maskStream     *Stream
	reqW           int
	reqH           int
	intent         Name
	colorSpaceHash uint64
	bgFunc         *ColorFunction
	ucrFunc        *ColorFunction
}

// cachedImageSurface 缓存已解码的普通图像与模板遮罩表面
type cachedImageSurface struct {
	surf *gfxgo.Surface
	mask *gfxgo.Surface
}

// softMaskSceneKey 按软遮罩内容流、变换矩阵、边界、背景色与渲染上下文标识可复用的gfxgo.SoftMask
type softMaskSceneKey struct {
	stream        *Stream
	subtype       Name
	matrix        Matrix
	bounds        Rectangle
	pageBox       Rectangle
	backdrop      gfxgo.Color
	transfer      *gradientFunction
	blendingSpace *ColorSpace
	pageResPtr    uintptr
	softMaskDepth int
	renderScale   float64
}

// tilingSceneKey 按平铺图案流、着色类型、包围盒、基色与不透明度标识可复用的gfxgo.Scene
type tilingSceneKey struct {
	stream       *Stream
	paintType    int
	bbox         Rectangle
	alpha        float64
	rgb          [3]float64
	none         bool
	intent       Name
	blending     *ColorSpace
	pageResPtr   uintptr
	renderScale  float64
	patternDepth int
}

// type3SceneKey 按Type3字体、字形名、着色类型、渲染意图、画刷颜色与缩放档位标识可复用的字形gfxgo.Scene
type type3SceneKey struct {
	font        *Font
	glyphName   Name
	kind        uint8
	resPtr      uintptr
	intent      Name
	fillNone    bool
	fillRGB     [3]float64
	fillAlpha   float64
	strokeNone  bool
	strokeRGB   [3]float64
	strokeAlpha float64
	lineWidth   float64
	cap         int
	join        int
	miterLimit  float64
	scaleBucket int
}

// glyphXformKey 按字体面、字形编号与线性仿射分量标识单页可复用的预变换轮廓
type glyphXformKey struct {
	fontID uint64
	gid    uint16
	m0     float64
	m1     float64
	m3     float64
	m4     float64
}

// cachedGlyphXform 保存经线性矩阵预变换后的字形指令与控制点序列，复用时仅需平移加法
type cachedGlyphXform struct {
	verbs   []gfxgo.Verb
	points  []gfxgo.Point
	weights []float64
}

// sceneCache 懒初始化并跨父子sceneBuilder共享单页内的图像、软遮罩、图案、Type3与预变换字形缓存
type sceneCache struct {
	images          map[imageSurfaceKey]*cachedImageSurface
	ownedSurfs      []*gfxgo.Surface
	softMasks       map[*SoftMask]*gfxgo.SoftMask
	softMaskByKey   map[softMaskSceneKey]*gfxgo.SoftMask
	tilingScenes    map[tilingSceneKey]*gfxgo.Scene
	transferFilters map[*TransferFunction]*pdfTransferFilter
	type3Scenes     map[type3SceneKey]*gfxgo.Scene
	glyphXforms     map[glyphXformKey]*cachedGlyphXform
}

// sceneBuilder 将PDFGo Visitor图元流增量录制为gfxgo.Scene
type sceneBuilder struct {
	ctx               context.Context
	reader            *Reader
	fonts             *fontRegistry
	rec               *gfxgo.Recorder
	pb                gfxgo.PathBuilder
	pageBox           Rectangle
	renderScale       float64
	limits            gfxgo.Limits
	recordTags        bool
	oc                func(Object) (bool, error)
	warn              func(Diagnostic)
	sharedCache       *rendererSharedCache
	cache             *sceneCache
	rootCache         sceneCache
	activeClipNode    *ClipNode
	activeClips       []Path
	knockoutObj       *TextObject
	knockoutOpen      bool
	patternDepth      int
	softMaskDepth     int
	type3CacheAbort   bool
	usedPageResources *bool
}

// pdfTransferFilter 将PDF图形状态TransferFunction通过共享256项查找表适配为gfxgo.Filter
type pdfTransferFilter struct {
	transfer *TransferFunction
}

// newRendererSharedCache 构造跨页共享图像与表单有界LRU缓存
// 返回: *rendererSharedCache 共享缓存实例
func newRendererSharedCache() *rendererSharedCache {
	return &rendererSharedCache{
		imgMap:    make(map[imageSurfaceKey]*sharedImageNode),
		imgFlight: make(map[imageSurfaceKey]*sharedImageFlight),
		formMap:   make(map[formSceneKey]*sharedFormNode),
	}
}

// cachedImageSurfaceBytes 估算已解码图像或掩码表面的内存字节数
// 入参: res 缓存表面条目
// 返回: int64 字节数
func cachedImageSurfaceBytes(res *cachedImageSurface) int64 {
	if res == nil {
		return 0
	}
	var total int64 = 256
	if res.surf != nil {
		total += int64(len(res.surf.Data))
	}
	if res.mask != nil {
		total += int64(len(res.mask.Data))
	}
	return total
}

// wrapWarningWithMutex 使用共享互斥锁保护诊断回调以支持多Fork并发调用
// 入参: mu 共享互斥锁, fn 原始诊断回调
// 返回: func(Diagnostic) 并发安全诊断回调
func wrapWarningWithMutex(mu *sync.Mutex, fn func(Diagnostic)) func(Diagnostic) {
	if fn == nil {
		return nil
	}
	return func(d Diagnostic) {
		mu.Lock()
		defer mu.Unlock()
		fn(d)
	}
}

// imageColorSpaceHash 计算图像有效色彩空间对象的稳定64位哈希，用于隔离页级DefaultGray/RGB/CMYK重映射缓存
// 入参: space 有效色彩空间对象, effective 是否已按页级资源重映射, imageMask 是否为模板遮罩
// 返回: uint64 稳定结构哈希
func imageColorSpaceHash(space Object, effective, imageMask bool) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	if effective {
		h = (h ^ 1) * prime64
	}
	if imageMask {
		h = (h ^ 2) * prime64
	}
	return hashPDFColorSpaceObject(h, space, 0)
}

// hashPDFColorSpaceObject 递归计算色彩空间PDF对象的FNV-1a哈希，流对象按指针标识避免完整流扫描
// 入参: h 当前哈希值, obj PDF对象, depth 嵌套深度
// 返回: uint64 更新后的哈希值
func hashPDFColorSpaceObject(h uint64, obj Object, depth int) uint64 {
	const prime64 = 1099511628211
	mix := func(v uint64) {
		h ^= v
		h *= prime64
	}
	mixStr := func(s string) {
		mix(uint64(len(s)))
		for i := 0; i < len(s); i++ {
			mix(uint64(s[i]))
		}
	}
	if depth > 16 {
		mix(0xFF)
		return h
	}
	switch v := obj.(type) {
	case nil:
		mix(0x10)
	case Boolean:
		if v {
			mix(0x11)
		} else {
			mix(0x12)
		}
	case Integer:
		mix(0x13)
		mix(uint64(v))
	case Real:
		mix(0x14)
		mix(math.Float64bits(float64(v)))
	case Name:
		mix(0x15)
		mixStr(string(v))
	case String:
		mix(0x16)
		mix(uint64(len(v)))
		for i := 0; i < len(v); i++ {
			mix(uint64(v[i]))
		}
	case Reference:
		mix(0x17)
		mix(uint64(v.Number))
		mix(uint64(v.Generation))
	case *Stream:
		mix(0x18)
		if v != nil {
			if v.Reference.Number != 0 {
				mix(uint64(v.Reference.Number))
				mix(uint64(v.Reference.Generation))
			} else {
				mix(uint64(reflect.ValueOf(v).Pointer()))
			}
		}
	case Array:
		mix(0x19)
		mix(uint64(len(v)))
		for _, item := range v {
			h = hashPDFColorSpaceObject(h, item, depth+1)
		}
	case Dictionary:
		mix(0x1A)
		mix(uint64(len(v)))
		keys := make([]Name, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sortNames(keys)
		for _, k := range keys {
			mixStr(string(k))
			h = hashPDFColorSpaceObject(h, v[k], depth+1)
		}
	default:
		mix(0x1B)
	}
	return h
}

// NewRenderer 基于已打开的PDF阅读器构造可复用多页渲染器，不原地修改外部Reader字段并隔离并发渲染状态
// 入参: reader PDF阅读器, opts 默认渲染选项
// 返回: *Renderer 渲染器, error 参数错误
func NewRenderer(reader *Reader, opts RenderOptions) (*Renderer, error) {
	if reader == nil {
		return nil, fmt.Errorf("nil PDF reader")
	}
	if reader.isClosed() {
		return nil, os.ErrClosed
	}
	var warnMu *sync.Mutex
	if shared := reader.ensureShared(); shared != nil {
		warnMu = &shared.warnMu
	} else {
		warnMu = &sync.Mutex{}
	}
	opts.Warning = wrapWarningWithMutex(warnMu, opts.Warning)
	readerWarning := wrapWarningWithMutex(warnMu, reader.warning)
	view := reader.Fork(ForkOptions{
		Warning:   readerWarning,
		ShapeText: reader.textShaper,
	})
	if view.isClosed() {
		return nil, os.ErrClosed
	}
	view.decodeWorkers = reader.decodeWorkers
	return &Renderer{
		reader:        view,
		publicReader:  reader,
		owned:         true,
		opts:          opts,
		fonts:         newFontRegistry(opts.Fonts),
		sharedCache:   newRendererSharedCache(),
		warnMu:        warnMu,
		readerWarning: readerWarning,
		pngEncoder:    gfxgo.NewPNGEncoder(),
	}, nil
}

// normalizeRect 确保矩形满足XMin<=XMax且YMin<=YMax
// 入参: r 原始矩形
// 返回: Rectangle 规范化矩形
func normalizeRect(r Rectangle) Rectangle {
	if r.XMin > r.XMax {
		r.XMin, r.XMax = r.XMax, r.XMin
	}
	if r.YMin > r.YMax {
		r.YMin, r.YMax = r.YMax, r.YMin
	}
	return r
}

// renderImageMaxPixels 根据渲染资源上限推导单张解码图像表面的最大像素数，零表示不封顶
// 入参: limits 渲染资源上限
// 返回: int64 最大像素数，零表示不封顶
func renderImageMaxPixels(limits gfxgo.Limits) int64 {
	var maxPixels int64
	if limits.MaxMemoryBytes > 0 {
		maxPixels = limits.MaxMemoryBytes / 4
	}
	if limits.MaxPixels > 0 && (maxPixels == 0 || limits.MaxPixels < maxPixels) {
		maxPixels = limits.MaxPixels
	}
	if maxPixels <= 0 {
		return 0
	}
	platformMax := int64(imageBufferLimit()) / 4
	if platformMax > 0 && maxPixels > platformMax {
		maxPixels = platformMax
	}
	if maxPixels < 4 {
		return 4
	}
	return maxPixels
}

// pageViewportTransform 计算PDF用户空间（Y轴向上）到设备视口（Y轴向下）的仿射变换与输出尺寸
// 入参: box 页面裁切框, rotation 页面顺时针旋转角度, scale 缩放因子
// 返回: gfxgo.Matrix 视口矩阵, float64 输出宽度, float64 输出高度
func pageViewportTransform(box Rectangle, rotation int, scale float64) (gfxgo.Matrix, float64, float64) {
	w := (box.XMax - box.XMin) * scale
	h := (box.YMax - box.YMin) * scale
	rot := ((rotation % 360) + 360) % 360
	switch rot {
	case 90:
		return gfxgo.Affine(0, scale, scale, 0, -box.YMin*scale, -box.XMin*scale), h, w
	case 180:
		return gfxgo.Affine(-scale, 0, 0, scale, box.XMax*scale, -box.YMin*scale), w, h
	case 270:
		return gfxgo.Affine(0, -scale, -scale, 0, box.YMax*scale, box.XMax*scale), h, w
	default:
		return gfxgo.Affine(scale, 0, 0, -scale, -box.XMin*scale, box.YMax*scale), w, h
	}
}

// pathsEqual 快速判定两条PDF裁剪路径是否语义一致，优先命中共享切片指针快路径
// 入参: a 路径A, b 路径B
// 返回: bool 是否一致
func pathsEqual(a, b Path) bool {
	if a.EvenOdd != b.EvenOdd || len(a.Ops) != len(b.Ops) || len(a.Points) != len(b.Points) || len(a.Text) != len(b.Text) {
		return false
	}
	sameOps := len(a.Ops) == 0 || &a.Ops[0] == &b.Ops[0]
	samePts := len(a.Points) == 0 || &a.Points[0] == &b.Points[0]
	sameText := len(a.Text) == 0 || &a.Text[0] == &b.Text[0]
	if sameOps && samePts && sameText {
		return true
	}
	if !sameText {
		for i := range a.Text {
			if a.Text[i] != b.Text[i] {
				return false
			}
		}
	}
	if !sameOps {
		for i := range a.Ops {
			if a.Ops[i] != b.Ops[i] {
				return false
			}
		}
	}
	if !samePts {
		for i := range a.Points {
			if a.Points[i] != b.Points[i] {
				return false
			}
		}
	}
	return true
}

// glyphCullMargin 计算单个字形原点在页面坐标下的保守剔除边距
// 入参: textMat 文字矩阵, size 字号, hscale 水平缩放, extra 附加描边扩展
// 返回: float64 扩展边距
func glyphCullMargin(textMat Matrix, size, hscale, extra float64) float64 {
	s1 := math.Hypot(textMat[0], textMat[1])
	s2 := math.Hypot(textMat[2], textMat[3])
	tmScale := max(1.0, max(s1, s2))
	em := max(math.Abs(size)*max(1.0, math.Abs(hscale)), math.Abs(size))
	return max(em, 16.0)*tmScale*2.5 + extra
}

// dictPtrValue 返回字典底层指针用于只读缓存键区分，空字典返回0
// 入参: dict PDF字典
// 返回: uintptr 字典地址
func dictPtrValue(dict Dictionary) uintptr {
	if len(dict) == 0 {
		return 0
	}
	return reflect.ValueOf(dict).Pointer()
}

// paintIsSimpleSolid 判断画刷是否为无渐变、无图案、无着色的纯色画刷
// 入参: p PDF画刷
// 返回: bool 是否为纯色
func paintIsSimpleSolid(p Paint) bool {
	return p.Axial == nil && p.Radial == nil && p.Function == nil && p.Mesh == nil && p.Tiling == nil && p.Shading == nil
}

// textMarkNeedsKnockout 判断文字图元在当前样式下是否必须开启Knockout挖空图层，纯色全不透明常规文字与直绘逐像素等价
// 入参: mark 文字图元
// 返回: bool 是否需要开启挖空图层
func textMarkNeedsKnockout(mark TextMark) bool {
	if mark.Object == nil || !mark.Object.Knockout {
		return false
	}
	if mark.Font != nil && mark.Font.Subtype == "Type3" {
		return true
	}
	if mapBlendMode(mark.Style.BlendMode) != gfxgo.BlendNormal || mark.Style.SoftMask != nil || mark.Style.Transfer != nil {
		return true
	}
	paintMode := mark.Mode % 4
	doFill := (paintMode == 0 || paintMode == 2) && !mark.Style.Fill.None
	doStroke := (paintMode == 1 || paintMode == 2) && !mark.Style.Stroke.None
	if doFill && (!paintIsSimpleSolid(mark.Style.Fill) || clampUnit(mark.Style.Fill.Alpha) < 1) {
		return true
	}
	if doStroke && (!paintIsSimpleSolid(mark.Style.Stroke) || clampUnit(mark.Style.Stroke.Alpha) < 1) {
		return true
	}
	return false
}

// type3ScaleBucket 将有效设备倍率量化为对数档位，保证位图型Type3字形按足够分辨率解码且高复用
// 入参: scale 有效设备倍率
// 返回: int 量化档位
func type3ScaleBucket(scale float64) int {
	if scale <= 0 || math.IsNaN(scale) || math.IsInf(scale, 0) {
		return 0
	}
	return int(math.Ceil(math.Log2(max(1.0, scale*4.0))))
}

// paintBoundsClip 提取着色图案声明的BBox裁剪边界及对应变换矩阵
// 入参: p PDF着色器
// 返回: gfxgo.Rect 局部边界框, gfxgo.Matrix 变换矩阵, bool 是否需要额外裁剪
func paintBoundsClip(p Paint) (gfxgo.Rect, gfxgo.Matrix, bool) {
	var rect *Rectangle
	var mat Matrix
	switch {
	case p.Axial != nil && p.Axial.Bounds != nil:
		rect, mat = p.Axial.Bounds, p.Axial.Matrix
	case p.Radial != nil && p.Radial.Bounds != nil:
		rect, mat = p.Radial.Bounds, p.Radial.Matrix
	case p.Function != nil && p.Function.Bounds != nil:
		rect, mat = p.Function.Bounds, p.Function.Matrix
	case p.Mesh != nil && p.Mesh.Bounds != nil:
		rect, mat = p.Mesh.Bounds, p.Mesh.Matrix
	default:
		return gfxgo.Rect{}, gfxgo.Identity(), false
	}
	r := rectToGFX(*rect)
	if r.Empty() {
		return gfxgo.Rect{}, gfxgo.Identity(), false
	}
	gm := gfxgo.Identity()
	if !isZeroMatrix(mat) {
		gm = pdfMatrixToGFX(mat)
	}
	return r, gm, true
}

// imageMaskInfo 解析图像SMask或显式Mask对象的流指针及声明宽高，支持间接尺寸与轻量头探测，绝不触发像素解码
// 入参: ctx 取消上下文, r PDF阅读器, obj 遮罩对象
// 返回: *Stream 遮罩流, int 宽度, int 高度
func imageMaskInfo(ctx context.Context, r *Reader, obj Object) (*Stream, int, int) {
	if obj == nil {
		return nil, 0, 0
	}
	resolved, err := r.Resolve(obj)
	if err != nil {
		return nil, 0, 0
	}
	st, ok := resolved.(*Stream)
	if !ok || st == nil {
		return nil, 0, 0
	}
	var w, h int
	if rawW, err := r.Resolve(st.Dictionary["Width"]); err == nil {
		if v, ok := rawW.(Integer); ok && v > 0 {
			w = int(v)
		}
	}
	if rawH, err := r.Resolve(st.Dictionary["Height"]); err == nil {
		if v, ok := rawH.(Integer); ok && v > 0 {
			h = int(v)
		}
	}
	if w <= 0 || h <= 0 {
		if ew, eh, err := r.encodedImageDimensions(ctx, st); err == nil && ew > 0 && eh > 0 {
			w, h = ew, eh
		}
	}
	return st, w, h
}

// imageToAlphaMaskContext 对1位打包图像直接展开为Alpha8掩码，其余委托gfxgo处理
// 入参: ctx 取消上下文, src 源图像
// 返回: *gfxgo.Surface Alpha8掩码表面, error 转换或取消错误
func imageToAlphaMaskContext(ctx context.Context, src image.Image) (*gfxgo.Surface, error) {
	if ds, ok := src.(*deviceSampleImage); ok && ds.mask == nil && ds.palette == nil && !ds.embedded {
		return imageToAlphaMaskContext(ctx, ds.source)
	}
	switch s := src.(type) {
	case *packedGrayImage:
		if s.depth == 1 {
			return packed1ToAlphaMask(ctx, s, 255, 0)
		}
	case *mappedGrayImage:
		if s.byteExact && s.source != nil && s.source.depth == 1 {
			return packed1ToAlphaMask(ctx, s.source, uint8(255-(s.lookup[0]>>8)), uint8(255-(s.lookup[1]>>8)))
		}
	}
	return gfxgo.AlphaMaskFromImageContext(ctx, src, true)
}

// packed1ToAlphaMask 将1位打包灰度图直接按位展开为gfxgo Alpha8掩码
// 入参: ctx 取消上下文, s 1位打包图像, a0 位0对应Alpha, a1 位1对应Alpha
// 返回: *gfxgo.Surface Alpha8表面, error 错误信息
func packed1ToAlphaMask(ctx context.Context, s *packedGrayImage, a0, a1 uint8) (*gfxgo.Surface, error) {
	w, h := s.rect.Dx(), s.rect.Dy()
	surf, err := gfxgo.NewSurface(w, h, gfxgo.PixelAlpha8, gfxgo.SRGB())
	if err != nil {
		return nil, err
	}
	for y := 0; y < h; y++ {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		srcRow := s.data[y*s.stride:]
		dstRow := surf.Data[y*surf.Stride:]
		fullBytes := w >> 3
		for bi := 0; bi < fullBytes; bi++ {
			bv := srcRow[bi]
			di := bi << 3
			if bv == 0 {
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3], dstRow[di+4], dstRow[di+5], dstRow[di+6], dstRow[di+7] = a0, a0, a0, a0, a0, a0, a0, a0
				continue
			}
			if bv == 0xFF {
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3], dstRow[di+4], dstRow[di+5], dstRow[di+6], dstRow[di+7] = a1, a1, a1, a1, a1, a1, a1, a1
				continue
			}
			for bit := 0; bit < 8; bit++ {
				if (bv>>uint(7-bit))&1 == 0 {
					dstRow[di+bit] = a0
				} else {
					dstRow[di+bit] = a1
				}
			}
		}
		for x := fullBytes << 3; x < w; x++ {
			if (srcRow[x>>3]>>uint(7-(x&7)))&1 == 0 {
				dstRow[x] = a0
			} else {
				dstRow[x] = a1
			}
		}
	}
	return surf, nil
}

// imageToSurfaceContext 解包deviceSampleImage并针对8位SMask、1位打包图像与标准图像高速转换为Surface同时响应取消
// 入参: ctx 取消上下文, src 源图像
// 返回: *gfxgo.Surface 像素表面, bool 是否为池化表面, error 转换或取消错误
func imageToSurfaceContext(ctx context.Context, src image.Image) (*gfxgo.Surface, bool, error) {
	if ds, ok := src.(*deviceSampleImage); ok {
		if ds.mask == nil && ds.palette == nil && !ds.embedded {
			switch inner := ds.source.(type) {
			case *image.Gray, *packedGrayImage, *mappedGrayImage, *image.YCbCr:
				return imageToSurfaceContext(ctx, inner)
			case *image.NRGBA:
				if ds.byteExact && inner.Opaque() {
					return imageToSurfaceContext(ctx, inner)
				}
			case *image.RGBA:
				if inner.Opaque() {
					return imageToSurfaceContext(ctx, inner)
				}
			}
		}
		if ds.mask == nil && ds.palette == nil && ds.embedded {
			if inner, ok := ds.source.(*image.NRGBA); ok {
				return imageToSurfaceContext(ctx, inner)
			}
		}
		if ds.byteExact && !ds.embedded {
			if surf, handled, err := deviceSampleToSurface(ctx, ds); err != nil || handled {
				return surf, surf != nil, err
			}
		}
	}
	switch s := src.(type) {
	case *packedGrayImage:
		if s.depth == 1 {
			surf, err := packed1ToSurface(ctx, s, 0, 255)
			return surf, false, err
		}
	case *mappedGrayImage:
		if s.byteExact && s.source != nil && s.source.depth == 1 {
			surf, err := packed1ToSurface(ctx, s.source, uint8(s.lookup[0]>>8), uint8(s.lookup[1]>>8))
			return surf, false, err
		}
	}
	surf, err := gfxgo.SurfaceFromImageContext(ctx, src, gfxgo.SRGB())
	return surf, false, err
}

// resolveDecodedImageSurface 将解码图像与借用池化表面归并为最终渲染表面及待统一归还的池化句柄
// 入参: ctx 取消上下文, decoded 解码后的图像, leasedSurf 解码阶段借用的池化表面, surfDirect 借用表面是否可直接渲染
// 返回: *gfxgo.Surface 最终渲染表面, *gfxgo.Surface 需统一归还的池化表面句柄, error 转换或取消错误
func resolveDecodedImageSurface(ctx context.Context, decoded image.Image, leasedSurf *gfxgo.Surface, surfDirect bool) (*gfxgo.Surface, *gfxgo.Surface, error) {
	if surfDirect && leasedSurf != nil {
		return leasedSurf, leasedSurf, nil
	}
	surf, pooled, err := imageToSurfaceContext(ctx, decoded)
	if err != nil {
		if leasedSurf != nil {
			leasedSurf.Release()
		}
		return nil, nil, err
	}
	var ownedSurf *gfxgo.Surface
	if leasedSurf != nil {
		if len(surf.Data) > 0 && len(leasedSurf.Data) > 0 && &surf.Data[0] == &leasedSurf.Data[0] {
			ownedSurf = leasedSurf
		} else {
			leasedSurf.Release()
			if pooled {
				ownedSurf = surf
			}
		}
	} else if pooled {
		ownedSurf = surf
	}
	return surf, ownedSurf, nil
}

// deviceSampleToSurface 使用writeRowRGBA8零虚调用行快路径直接将8位合成图像与SMask写入池化gfxgo.Surface
// 入参: ctx 取消上下文, ds 8位设备样本图像
// 返回: *gfxgo.Surface 池化预乘表面, bool 是否命中行快路径, error 转换或取消错误
func deviceSampleToSurface(ctx context.Context, ds *deviceSampleImage) (*gfxgo.Surface, bool, error) {
	if !ds.canWriteRowRGBA8() {
		return nil, false, nil
	}
	b := ds.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, false, nil
	}
	surf, err := gfxgo.AcquireSurface(w, h, gfxgo.PixelRGBA8Premul, gfxgo.SRGB())
	if err != nil {
		return nil, false, err
	}
	for y := 0; y < h; y++ {
		if y&31 == 0 {
			if err := ctx.Err(); err != nil {
				surf.Release()
				return nil, true, err
			}
		}
		ok, werr := ds.writeRowRGBA8(ctx, surf.Data[y*surf.Stride:], b.Min.Y+y, true)
		if werr != nil {
			surf.Release()
			return nil, true, werr
		}
		if !ok {
			surf.Release()
			return nil, false, nil
		}
	}
	surf.Opaque = ds.mask == nil && !ds.embedded && ds.palette == nil
	return surf, true, nil
}

// packed1ToSurface 将1位打包灰度图转为gfxgo表面，纯黑白直接零拷贝封装为PixelGray1，其余灰度对展开为PixelRGBA8Premul
// 入参: ctx 取消上下文, s 1位打包图像, g0 位0灰度值, g1 位1灰度值
// 返回: *gfxgo.Surface 像素表面, error 错误信息
func packed1ToSurface(ctx context.Context, s *packedGrayImage, g0, g1 uint8) (*gfxgo.Surface, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w, h := s.rect.Dx(), s.rect.Dy()
	if (g0 == 0 && g1 == 255) || (g0 == 255 && g1 == 0) {
		return gfxgo.SurfaceFromGray1(w, h, s.stride, s.data, g0 == 255, gfxgo.SRGB())
	}
	surf, err := gfxgo.NewSurface(w, h, gfxgo.PixelRGBA8Premul, gfxgo.SRGB())
	if err != nil {
		return nil, err
	}
	fullBytes := w >> 3
	for y := 0; y < h; y++ {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		srcRow := s.data[y*s.stride:]
		dstRow := surf.Data[y*surf.Stride:]
		for bi := 0; bi < fullBytes; bi++ {
			bv := srcRow[bi]
			di := bi << 5
			if bv == 0 {
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = g0, g0, g0, 255
				dstRow[di+4], dstRow[di+5], dstRow[di+6], dstRow[di+7] = g0, g0, g0, 255
				dstRow[di+8], dstRow[di+9], dstRow[di+10], dstRow[di+11] = g0, g0, g0, 255
				dstRow[di+12], dstRow[di+13], dstRow[di+14], dstRow[di+15] = g0, g0, g0, 255
				dstRow[di+16], dstRow[di+17], dstRow[di+18], dstRow[di+19] = g0, g0, g0, 255
				dstRow[di+20], dstRow[di+21], dstRow[di+22], dstRow[di+23] = g0, g0, g0, 255
				dstRow[di+24], dstRow[di+25], dstRow[di+26], dstRow[di+27] = g0, g0, g0, 255
				dstRow[di+28], dstRow[di+29], dstRow[di+30], dstRow[di+31] = g0, g0, g0, 255
				continue
			}
			if bv == 0xFF {
				dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = g1, g1, g1, 255
				dstRow[di+4], dstRow[di+5], dstRow[di+6], dstRow[di+7] = g1, g1, g1, 255
				dstRow[di+8], dstRow[di+9], dstRow[di+10], dstRow[di+11] = g1, g1, g1, 255
				dstRow[di+12], dstRow[di+13], dstRow[di+14], dstRow[di+15] = g1, g1, g1, 255
				dstRow[di+16], dstRow[di+17], dstRow[di+18], dstRow[di+19] = g1, g1, g1, 255
				dstRow[di+20], dstRow[di+21], dstRow[di+22], dstRow[di+23] = g1, g1, g1, 255
				dstRow[di+24], dstRow[di+25], dstRow[di+26], dstRow[di+27] = g1, g1, g1, 255
				dstRow[di+28], dstRow[di+29], dstRow[di+30], dstRow[di+31] = g1, g1, g1, 255
				continue
			}
			for bit := 0; bit < 8; bit++ {
				v := g0
				if (bv>>uint(7-bit))&1 != 0 {
					v = g1
				}
				o := di + bit*4
				dstRow[o], dstRow[o+1], dstRow[o+2], dstRow[o+3] = v, v, v, 255
			}
		}
		for x := fullBytes << 3; x < w; x++ {
			v := g0
			if (srcRow[x>>3]>>uint(7-(x&7)))&1 != 0 {
				v = g1
			}
			di := x * 4
			dstRow[di], dstRow[di+1], dstRow[di+2], dstRow[di+3] = v, v, v, 255
		}
	}
	return surf, nil
}

// appendPDFPath 将PDF扁平路径写入gfxgo.PathBuilder
// 入参: pb 路径构造器, p PDF路径
func appendPDFPath(pb *gfxgo.PathBuilder, p Path) {
	ptOff := 0
	for _, op := range p.Ops {
		switch op {
		case PathMoveTo:
			if ptOff < len(p.Points) {
				pb.MoveTo(gfxgo.Pt(p.Points[ptOff].X, p.Points[ptOff].Y))
				ptOff++
			}
		case PathLineTo:
			if ptOff < len(p.Points) {
				pb.LineTo(gfxgo.Pt(p.Points[ptOff].X, p.Points[ptOff].Y))
				ptOff++
			}
		case PathCurveTo:
			if ptOff+2 < len(p.Points) {
				pb.CubicTo(
					gfxgo.Pt(p.Points[ptOff].X, p.Points[ptOff].Y),
					gfxgo.Pt(p.Points[ptOff+1].X, p.Points[ptOff+1].Y),
					gfxgo.Pt(p.Points[ptOff+2].X, p.Points[ptOff+2].Y),
				)
				ptOff += 3
			}
		case PathClose:
			pb.Close()
		}
	}
}

// buildStrokeStyle 将PDF Style描边属性转换为gfxgo.StrokeStyle
// 入参: st PDF样式
// 返回: gfxgo.StrokeStyle 描边样式
func buildStrokeStyle(st Style) gfxgo.StrokeStyle {
	capStyle := gfxgo.CapButt
	switch st.Cap {
	case 1:
		capStyle = gfxgo.CapRound
	case 2:
		capStyle = gfxgo.CapSquare
	}
	joinStyle := gfxgo.JoinMiter
	switch st.Join {
	case 1:
		joinStyle = gfxgo.JoinRound
	case 2:
		joinStyle = gfxgo.JoinBevel
	}
	miter := st.MiterLimit
	if miter <= 0 {
		miter = 10
	}
	return gfxgo.StrokeStyle{
		Width:      st.LineWidth,
		MiterLimit: &miter,
		Cap:        capStyle,
		Join:       joinStyle,
		Dashes:     st.Dash,
		DashOffset: st.DashPhase,
	}
}

// pdfMatrixToGFX 将PDF六参数仿射矩阵转换为gfxgo.Matrix
// 入参: m PDF矩阵
// 返回: gfxgo.Matrix GFXGo矩阵
func pdfMatrixToGFX(m Matrix) gfxgo.Matrix {
	return gfxgo.Affine(m[0], m[1], m[2], m[3], m[4], m[5])
}

// isZeroMatrix 判断PDF矩阵是否为全零未初始化值
// 入参: m PDF矩阵
// 返回: bool 是否全零
func isZeroMatrix(m Matrix) bool {
	return m == (Matrix{})
}

// isIdentityMatrix 判断PDF矩阵是否为单位矩阵
// 入参: m PDF矩阵
// 返回: bool 是否为单位矩阵
func isIdentityMatrix(m Matrix) bool {
	return m == (Matrix{1, 0, 0, 1, 0, 0})
}

// isUniformGFXMatrix 判断GFXGo矩阵是否为等比变换
// 入参: m GFXGo矩阵
// 返回: bool 是否等比
func isUniformGFXMatrix(m gfxgo.Matrix) bool {
	if !m.IsAffine() {
		return false
	}
	p := m.AffineParams()
	l1 := math.Hypot(p[0], p[1])
	l2 := math.Hypot(p[2], p[3])
	dot := p[0]*p[2] + p[1]*p[3]
	if l1 == 0 || l2 == 0 {
		return false
	}
	return math.Abs(l1-l2) <= 1e-4*math.Max(l1, l2) && math.Abs(dot) <= 1e-4*l1*l2
}

// rectToGFX 将PDF Rectangle转换为gfxgo.Rect
// 入参: r PDF矩形
// 返回: gfxgo.Rect GFXGo矩形
func rectToGFX(r Rectangle) gfxgo.Rect {
	r = normalizeRect(r)
	return gfxgo.Rect{Min: gfxgo.Pt(r.XMin, r.YMin), Max: gfxgo.Pt(r.XMax, r.YMax)}
}

// gfxToRect 将gfxgo.Rect转换为PDF Rectangle
// 入参: r GFXGo矩形
// 返回: Rectangle PDF矩形
func gfxToRect(r gfxgo.Rect) Rectangle {
	return Rectangle{XMin: r.Min.X, YMin: r.Min.Y, XMax: r.Max.X, YMax: r.Max.Y}
}

// pdfRGBAColor 将PDF RGB三元组与Alpha转换为非预乘gfxgo.Color
// 入参: rgb 归一化sRGB分量, alpha 不透明度
// 返回: gfxgo.Color 颜色值
func pdfRGBAColor(rgb [3]float64, alpha float64) gfxgo.Color {
	return gfxgo.Color{
		R: float32(clampUnit(rgb[0])),
		G: float32(clampUnit(rgb[1])),
		B: float32(clampUnit(rgb[2])),
		A: float32(clampUnit(alpha)),
	}
}

// clampUnit 将浮点数限制在[0,1]之间
// 入参: v 浮点数
// 返回: float64 限制后的值
func clampUnit(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

// mapBlendMode 将PDF混合模式名映射为gfxgo.BlendMode
// 入参: name PDF混合模式名称
// 返回: gfxgo.BlendMode 混合模式枚举
func mapBlendMode(name Name) gfxgo.BlendMode {
	switch name {
	case "Multiply":
		return gfxgo.BlendMultiply
	case "Screen":
		return gfxgo.BlendScreen
	case "Overlay":
		return gfxgo.BlendOverlay
	case "Darken":
		return gfxgo.BlendDarken
	case "Lighten":
		return gfxgo.BlendLighten
	case "ColorDodge":
		return gfxgo.BlendColorDodge
	case "ColorBurn":
		return gfxgo.BlendColorBurn
	case "HardLight":
		return gfxgo.BlendHardLight
	case "SoftLight":
		return gfxgo.BlendSoftLight
	case "Difference":
		return gfxgo.BlendDifference
	case "Exclusion":
		return gfxgo.BlendExclusion
	case "Hue":
		return gfxgo.BlendHue
	case "Saturation":
		return gfxgo.BlendSaturation
	case "Color":
		return gfxgo.BlendColor
	case "Luminosity":
		return gfxgo.BlendLuminosity
	default:
		return gfxgo.BlendNormal
	}
}

// buildCachedGlyphXform 预计算字形轮廓经线性仿射矩阵变换后的扁平指令与控制点序列
// 入参: p 字形轮廓, m0 矩阵a00, m1 矩阵a01, m3 矩阵a10, m4 矩阵a11
// 返回: *cachedGlyphXform 预变换缓存条目，出现非有限坐标返回nil
func buildCachedGlyphXform(p gfxgo.Path, m0, m1, m3, m4 float64) *cachedGlyphXform {
	nv := p.Len()
	if nv == 0 {
		return nil
	}
	xg := &cachedGlyphXform{
		verbs:  make([]gfxgo.Verb, 0, nv),
		points: make([]gfxgo.Point, 0, nv*2),
	}
	xform := func(pt gfxgo.Point) (gfxgo.Point, bool) {
		tp := gfxgo.Point{X: m0*pt.X + m1*pt.Y, Y: m3*pt.X + m4*pt.Y}
		return tp, !math.IsNaN(tp.X) && !math.IsInf(tp.X, 0) && !math.IsNaN(tp.Y) && !math.IsInf(tp.Y, 0)
	}
	for seg := range p.Segments() {
		xg.verbs = append(xg.verbs, seg.Verb)
		switch seg.Verb {
		case gfxgo.VerbMove, gfxgo.VerbLine:
			p0, ok := xform(seg.P0)
			if !ok {
				return nil
			}
			xg.points = append(xg.points, p0)
		case gfxgo.VerbQuad:
			p0, ok0 := xform(seg.P0)
			p1, ok1 := xform(seg.P1)
			if !ok0 || !ok1 {
				return nil
			}
			xg.points = append(xg.points, p0, p1)
		case gfxgo.VerbCubic:
			p0, ok0 := xform(seg.P0)
			p1, ok1 := xform(seg.P1)
			p2, ok2 := xform(seg.P2)
			if !ok0 || !ok1 || !ok2 {
				return nil
			}
			xg.points = append(xg.points, p0, p1, p2)
		case gfxgo.VerbConic:
			p0, ok0 := xform(seg.P0)
			p1, ok1 := xform(seg.P1)
			if !ok0 || !ok1 {
				return nil
			}
			xg.points = append(xg.points, p0, p1)
			xg.weights = append(xg.weights, seg.Weight)
		}
	}
	return xg
}

// emitCachedGlyphXform 将已预变换字形控制点按指定平移量直接写入PathBuilder，零堆分配且与仿射变换逐bit等价
// 入参: pb 路径构造器, xg 预变换字形缓存, tx X平移量, ty Y平移量
func emitCachedGlyphXform(pb *gfxgo.PathBuilder, xg *cachedGlyphXform, tx, ty float64) {
	pts := xg.points
	ws := xg.weights
	pi, wi := 0, 0
	for _, v := range xg.verbs {
		switch v {
		case gfxgo.VerbMove:
			p0 := pts[pi]
			pb.MoveTo(gfxgo.Point{X: p0.X + tx, Y: p0.Y + ty})
			pi++
		case gfxgo.VerbLine:
			p0 := pts[pi]
			pb.LineTo(gfxgo.Point{X: p0.X + tx, Y: p0.Y + ty})
			pi++
		case gfxgo.VerbQuad:
			p0, p1 := pts[pi], pts[pi+1]
			pb.QuadTo(gfxgo.Point{X: p0.X + tx, Y: p0.Y + ty}, gfxgo.Point{X: p1.X + tx, Y: p1.Y + ty})
			pi += 2
		case gfxgo.VerbCubic:
			p0, p1, p2 := pts[pi], pts[pi+1], pts[pi+2]
			pb.CubicTo(gfxgo.Point{X: p0.X + tx, Y: p0.Y + ty}, gfxgo.Point{X: p1.X + tx, Y: p1.Y + ty}, gfxgo.Point{X: p2.X + tx, Y: p2.Y + ty})
			pi += 3
		case gfxgo.VerbConic:
			p0, p1 := pts[pi], pts[pi+1]
			pb.ConicTo(gfxgo.Point{X: p0.X + tx, Y: p0.Y + ty}, gfxgo.Point{X: p1.X + tx, Y: p1.Y + ty}, ws[wi])
			pi += 2
			wi++
		case gfxgo.VerbClose:
			pb.Close()
		}
	}
}

// addTransformedGlyphPath 将字形轮廓无临时Path分配地按仿射矩阵直写进PathBuilder
// 入参: pb 路径构造器, p 字形轮廓, m0 矩阵a00, m1 矩阵a01, m3 矩阵a10, m4 矩阵a11, tx X平移, ty Y平移
// 返回: bool 是否有效写入
func addTransformedGlyphPath(pb *gfxgo.PathBuilder, p gfxgo.Path, m0, m1, m3, m4, tx, ty float64) bool {
	if p.Empty() {
		return false
	}
	for seg := range p.Segments() {
		switch seg.Verb {
		case gfxgo.VerbMove:
			pb.MoveTo(gfxgo.Point{X: m0*seg.P0.X + m1*seg.P0.Y + tx, Y: m3*seg.P0.X + m4*seg.P0.Y + ty})
		case gfxgo.VerbLine:
			pb.LineTo(gfxgo.Point{X: m0*seg.P0.X + m1*seg.P0.Y + tx, Y: m3*seg.P0.X + m4*seg.P0.Y + ty})
		case gfxgo.VerbQuad:
			pb.QuadTo(
				gfxgo.Point{X: m0*seg.P0.X + m1*seg.P0.Y + tx, Y: m3*seg.P0.X + m4*seg.P0.Y + ty},
				gfxgo.Point{X: m0*seg.P1.X + m1*seg.P1.Y + tx, Y: m3*seg.P1.X + m4*seg.P1.Y + ty},
			)
		case gfxgo.VerbCubic:
			pb.CubicTo(
				gfxgo.Point{X: m0*seg.P0.X + m1*seg.P0.Y + tx, Y: m3*seg.P0.X + m4*seg.P0.Y + ty},
				gfxgo.Point{X: m0*seg.P1.X + m1*seg.P1.Y + tx, Y: m3*seg.P1.X + m4*seg.P1.Y + ty},
				gfxgo.Point{X: m0*seg.P2.X + m1*seg.P2.Y + tx, Y: m3*seg.P2.X + m4*seg.P2.Y + ty},
			)
		case gfxgo.VerbConic:
			pb.ConicTo(
				gfxgo.Point{X: m0*seg.P0.X + m1*seg.P0.Y + tx, Y: m3*seg.P0.X + m4*seg.P0.Y + ty},
				gfxgo.Point{X: m0*seg.P1.X + m1*seg.P1.Y + tx, Y: m3*seg.P1.X + m4*seg.P1.Y + ty},
				seg.Weight,
			)
		case gfxgo.VerbClose:
			pb.Close()
		}
	}
	return true
}

// release 幂等归还单页场景构建期间借用的全部池化图像表面缓冲
func (c *sceneCache) release() {
	if c == nil {
		return
	}
	for _, s := range c.ownedSurfs {
		if s != nil {
			s.Release()
		}
	}
	c.ownedSurfs = nil
	c.images = nil
}

// getOrLoadImage 从跨页共享LRU获取图像表面，未命中时singleflight解码并按容量上限缓存
// 入参: ctx 取消上下文, key 图像缓存键, load 解码函数，返回(表面, 是否允许跨页共享缓存, 错误)
// 返回: *cachedImageSurface 图像表面, bool 是否处于跨页缓存或并发共享状态（为真时调用方不得释放底层Surface）, error 解码错误
func (c *rendererSharedCache) getOrLoadImage(ctx context.Context, key imageSurfaceKey, load func() (*cachedImageSurface, bool, error)) (*cachedImageSurface, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	for {
		c.imgMu.Lock()
		if node, ok := c.imgMap[key]; ok {
			c.moveImgFrontLocked(node)
			val := node.val
			c.imgMu.Unlock()
			return val, true, nil
		}
		if fl, ok := c.imgFlight[key]; ok {
			fl.waiters++
			c.imgMu.Unlock()
			select {
			case <-fl.done:
				if fl.err != nil && (errors.Is(fl.err, context.Canceled) || errors.Is(fl.err, context.DeadlineExceeded)) {
					if cerr := ctx.Err(); cerr != nil {
						return nil, false, cerr
					}
					continue
				}
				return fl.val, fl.shared, fl.err
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		fl := &sharedImageFlight{done: make(chan struct{})}
		c.imgFlight[key] = fl
		c.imgMu.Unlock()
		var res *cachedImageSurface
		var cacheable bool
		var err error
		var shared bool
		completed := false
		func() {
			defer func() {
				c.imgMu.Lock()
				delete(c.imgFlight, key)
				if !completed {
					fl.err = errSharedImageFlightPanicked
				} else {
					cost := cachedImageSurfaceBytes(res)
					stored := err == nil && res != nil && cacheable && cost <= maxSingleSharedRenderImageBytes && cost <= maxSharedRenderImageBytes
					if stored {
						if existing, ok := c.imgMap[key]; ok {
							c.imgBytes -= existing.cost
							existing.val = res
							existing.cost = cost
							c.imgBytes += cost
							c.moveImgFrontLocked(existing)
						} else {
							node := &sharedImageNode{key: key, val: res, cost: cost}
							c.imgMap[key] = node
							c.pushImgFrontLocked(node)
							c.imgBytes += cost
						}
						for (len(c.imgMap) > maxSharedRenderImages || c.imgBytes > maxSharedRenderImageBytes) && c.imgTail != nil && c.imgTail.key != key {
							victim := c.imgTail
							c.removeImgLocked(victim)
							delete(c.imgMap, victim.key)
							c.imgBytes -= victim.cost
						}
					}
					if err == nil && res != nil {
						shared = stored || fl.waiters > 0
						fl.val = res
						fl.shared = shared
					} else {
						fl.err = err
					}
				}
				c.imgMu.Unlock()
				close(fl.done)
			}()
			res, cacheable, err = load()
			completed = true
		}()
		return res, shared, err
	}
}

// pushImgFrontLocked 将新节点插入图像LRU表头
// 入参: node 目标节点
func (c *rendererSharedCache) pushImgFrontLocked(node *sharedImageNode) {
	node.prev = nil
	node.next = c.imgHead
	if c.imgHead != nil {
		c.imgHead.prev = node
	} else {
		c.imgTail = node
	}
	c.imgHead = node
}

// removeImgLocked 从图像LRU链表摘除节点
// 入参: node 目标节点
func (c *rendererSharedCache) removeImgLocked(node *sharedImageNode) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		c.imgHead = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		c.imgTail = node.prev
	}
	node.prev = nil
	node.next = nil
}

// moveImgFrontLocked 将已有节点移至图像LRU表头
// 入参: node 目标节点
func (c *rendererSharedCache) moveImgFrontLocked(node *sharedImageNode) {
	if node == c.imgHead {
		return
	}
	c.removeImgLocked(node)
	c.pushImgFrontLocked(node)
}

// getForm 查询跨页共享Form XObject场景缓存
// 入参: key 表单缓存键
// 返回: *gfxgo.Scene 缓存场景, bool 是否命中
func (c *rendererSharedCache) getForm(key formSceneKey) (*gfxgo.Scene, bool) {
	c.formMu.Lock()
	node, ok := c.formMap[key]
	if !ok {
		c.formMu.Unlock()
		return nil, false
	}
	if node != c.formHead {
		c.removeFormLocked(node)
		c.pushFormFrontLocked(node)
	}
	sc := node.scene
	c.formMu.Unlock()
	return sc, true
}

// putForm 将不可变Form XObject场景存入跨页共享有界LRU
// 入参: key 表单缓存键, scene 只读场景
func (c *rendererSharedCache) putForm(key formSceneKey, scene *gfxgo.Scene) {
	if scene == nil {
		return
	}
	c.formMu.Lock()
	if existing, ok := c.formMap[key]; ok {
		existing.scene = scene
		if existing != c.formHead {
			c.removeFormLocked(existing)
			c.pushFormFrontLocked(existing)
		}
	} else {
		node := &sharedFormNode{key: key, scene: scene}
		c.formMap[key] = node
		c.pushFormFrontLocked(node)
	}
	for len(c.formMap) > maxSharedRenderForms && c.formTail != nil && c.formTail.key != key {
		victim := c.formTail
		c.removeFormLocked(victim)
		delete(c.formMap, victim.key)
	}
	c.formMu.Unlock()
}

// pushFormFrontLocked 将节点插入表单LRU表头
// 入参: node 目标节点
func (c *rendererSharedCache) pushFormFrontLocked(node *sharedFormNode) {
	node.prev = nil
	node.next = c.formHead
	if c.formHead != nil {
		c.formHead.prev = node
	} else {
		c.formTail = node
	}
	c.formHead = node
}

// removeFormLocked 从表单LRU摘除节点
// 入参: node 目标节点
func (c *rendererSharedCache) removeFormLocked(node *sharedFormNode) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		c.formHead = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		c.formTail = node.prev
	}
	node.prev = nil
	node.next = nil
}

// Close 释放渲染器持有的独立子阅读器视图，不关闭外部传入的原始Reader
// 返回: error 关闭错误
func (r *Renderer) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.owned || r.reader == nil {
		return nil
	}
	err := r.reader.Close()
	r.reader = nil
	r.publicReader = nil
	r.owned = false
	r.pages = nil
	r.boundPages = nil
	r.publicPages = nil
	r.needsBind = false
	r.loaded = false
	r.pngEncoder = nil
	return err
}

// Fork 克隆共享三级字体缓存、跨页资源缓存与只读页面索引的轻量并发渲染器，按需绑定单页而免克隆全书页级结构
// 入参: ctx 取消上下文
// 返回: *Renderer 独立工作渲染器, error 克隆、读取或取消错误
func (r *Renderer) Fork(ctx context.Context) (*Renderer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := r.loadPages(ctx); err != nil {
		return nil, err
	}
	readerWarn := r.readerWarning
	if readerWarn == nil && r.reader.warning != nil {
		if r.warnMu == nil {
			readerWarn = syncWarning(r.reader.warning)
		} else {
			readerWarn = wrapWarningWithMutex(r.warnMu, r.reader.warning)
		}
	}
	forkedReader := r.reader.Fork(ForkOptions{
		Warning:   readerWarn,
		ShapeText: r.reader.textShaper,
	})
	return &Renderer{
		reader:        forkedReader,
		owned:         true,
		opts:          r.opts,
		fonts:         r.fonts,
		sharedCache:   r.sharedCache,
		warnMu:        r.warnMu,
		readerWarning: readerWarn,
		pages:         r.pages,
		needsBind:     true,
		loaded:        true,
		pngEncoder:    gfxgo.NewPNGEncoder(),
	}, nil
}

// PageCount 返回文档总页数
// 入参: ctx 取消上下文
// 返回: int 页数, error 错误信息
func (r *Renderer) PageCount(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := r.loadPages(ctx); err != nil {
		return 0, err
	}
	return len(r.pages), nil
}

// Page 按零起始索引获取页面对象，主渲染器返回绑定外部原始Reader的页面，Fork视图按页按需轻量绑定
// 入参: ctx 取消上下文, index 零起始页码
// 返回: *Page 页面对象, error 越界或读取错误
func (r *Renderer) Page(ctx context.Context, index int) (*Page, error) {
	page, err := r.renderPageObj(ctx, index)
	if err != nil {
		return nil, err
	}
	if r.needsBind || r.publicReader == nil {
		return page, nil
	}
	if p := r.publicPages[index]; p != nil {
		return p, nil
	}
	if r.publicPages == nil {
		r.publicPages = make(map[int]*Page, 4)
	}
	bound := *page
	bound.reader = r.publicReader
	bound.cache = r.reader.cache
	r.publicPages[index] = &bound
	return &bound, nil
}

// renderPageObj 按零起始索引获取绑定到当前渲染器独立工作视图的内部页面对象
// 入参: ctx 取消上下文, index 零起始页码
// 返回: *Page 内部页面对象, error 越界或读取错误
func (r *Renderer) renderPageObj(ctx context.Context, index int) (*Page, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := r.loadPages(ctx); err != nil {
		return nil, err
	}
	if index < 0 || index >= len(r.pages) {
		return nil, fmt.Errorf("page index %d out of range [0,%d)", index, len(r.pages))
	}
	if !r.needsBind {
		return r.pages[index], nil
	}
	if p := r.boundPages[index]; p != nil {
		return p, nil
	}
	if r.boundPages == nil {
		r.boundPages = make(map[int]*Page, 4)
	}
	bound := r.reader.BindPage(r.pages[index])
	r.boundPages[index] = bound
	return bound, nil
}

// PageSize 返回指定页应用边界框、页面旋转及UserUnit后的逻辑宽高（单位pt）
// 入参: ctx 取消上下文, index 零起始页码
// 返回: float64 宽度, float64 高度, error 越界或读取错误
func (r *Renderer) PageSize(ctx context.Context, index int) (float64, float64, error) {
	page, err := r.renderPageObj(ctx, index)
	if err != nil {
		return 0, 0, err
	}
	box := r.reader.resolvePageBox(page, r.opts.Box)
	userUnit := page.UserUnit
	if userUnit <= 0 {
		userUnit = 1
	}
	_, w, h := pageViewportTransform(box, page.Rotation, userUnit)
	return w, h, nil
}

// RenderPage 使用默认选项渲染指定零起始页码为*image.RGBA图像
// 入参: ctx 取消上下文, index 零起始页码
// 返回: *image.RGBA 渲染图像, error 渲染错误
func (r *Renderer) RenderPage(ctx context.Context, index int) (*image.RGBA, error) {
	page, err := r.renderPageObj(ctx, index)
	if err != nil {
		return nil, err
	}
	return r.reader.renderPageImageWithFonts(ctx, page, r.opts, r.fonts, r.sharedCache)
}

// RenderPageWithOptions 使用覆盖选项渲染指定零起始页码，同时复用页面索引与默认字体缓存
// 入参: ctx 取消上下文, index 零起始页码, opts 本次渲染选项
// 返回: *image.RGBA 渲染图像, error 渲染错误
func (r *Renderer) RenderPageWithOptions(ctx context.Context, index int, opts RenderOptions) (*image.RGBA, error) {
	page, err := r.renderPageObj(ctx, index)
	if err != nil {
		return nil, err
	}
	return r.reader.renderPageImageWithFonts(ctx, page, opts, r.fontsFor(opts.Fonts), r.sharedCache)
}

// RenderPagePNG 将指定页码分带流式渲染并直连无损PNG编码器写入输出流
// 入参: ctx 取消上下文, index 零起始页码, w 目标输出流
// 返回: error 渲染或编码错误
func (r *Renderer) RenderPagePNG(ctx context.Context, index int, w io.Writer) error {
	if w == nil {
		return fmt.Errorf("missing output writer")
	}
	page, err := r.renderPageObj(ctx, index)
	if err != nil {
		return err
	}
	return r.reader.renderPagePNGWithFonts(ctx, page, w, r.opts, r.fonts, r.sharedCache, r.pngEncoder)
}

// RenderPageJPEG 将指定页码分带流式渲染并直连白底JPEG编码器写入输出流
// 入参: ctx 取消上下文, index 零起始页码, w 目标输出流, quality JPEG压缩质量(1-100, <=0默认90)
// 返回: error 渲染或编码错误
func (r *Renderer) RenderPageJPEG(ctx context.Context, index int, w io.Writer, quality int) error {
	if w == nil {
		return fmt.Errorf("missing output writer")
	}
	page, err := r.renderPageObj(ctx, index)
	if err != nil {
		return err
	}
	return r.reader.renderPageJPEGWithFonts(ctx, page, w, quality, r.opts, r.fonts, r.sharedCache)
}

// RenderPageSVG 将指定页码导出为矢量SVG写入输出流，未显式设置的Background、Annotations、OptionalContent、Warning、Limits与Fonts选项默认继承渲染器配置
// 入参: ctx 取消上下文, index 零起始页码, w 目标输出流, opts SVG导出选项
// 返回: error 导出或写入错误
func (r *Renderer) RenderPageSVG(ctx context.Context, index int, w io.Writer, opts SVGOptions) error {
	if w == nil {
		return fmt.Errorf("missing output writer")
	}
	page, err := r.renderPageObj(ctx, index)
	if err != nil {
		return err
	}
	if opts.Background == nil {
		opts.Background = r.opts.Background
	}
	if opts.Annotations == nil {
		opts.Annotations = r.opts.Annotations
	}
	if opts.OptionalContent == nil {
		opts.OptionalContent = r.opts.OptionalContent
	}
	if opts.Warning == nil {
		opts.Warning = r.opts.Warning
	}
	if opts.Limits == (gfxgo.Limits{}) {
		opts.Limits = r.opts.Limits
	}
	return r.reader.renderPageSVGWithFonts(ctx, page, w, opts, r.fontsFor(opts.Fonts), r.sharedCache)
}

// fontsFor 在字体选项无有效覆写时复用渲染器字体缓存，否则基于渲染器配置合并构建独立注册表并严守沙箱
// 入参: opts 字体查找选项
// 返回: *fontRegistry 字体注册表
func (r *Renderer) fontsFor(opts FontOptions) *fontRegistry {
	base := r.opts.Fonts
	if len(opts.Dirs) == 0 && len(opts.FS) == 0 && opts.Lookup == nil && (!opts.DisableSystem || base.DisableSystem) {
		return r.fonts
	}
	merged := FontOptions{
		DisableSystem: base.DisableSystem || opts.DisableSystem,
	}
	switch {
	case len(opts.Dirs) > 0 && len(base.Dirs) > 0:
		merged.Dirs = make([]string, 0, len(opts.Dirs)+len(base.Dirs))
		merged.Dirs = append(merged.Dirs, opts.Dirs...)
		merged.Dirs = append(merged.Dirs, base.Dirs...)
	case len(opts.Dirs) > 0:
		merged.Dirs = opts.Dirs
	default:
		merged.Dirs = base.Dirs
	}
	switch {
	case len(opts.FS) > 0 && len(base.FS) > 0:
		merged.FS = make([]fs.FS, 0, len(opts.FS)+len(base.FS))
		merged.FS = append(merged.FS, opts.FS...)
		merged.FS = append(merged.FS, base.FS...)
	case len(opts.FS) > 0:
		merged.FS = opts.FS
	default:
		merged.FS = base.FS
	}
	if opts.Lookup != nil {
		merged.Lookup = opts.Lookup
	} else {
		merged.Lookup = base.Lookup
	}
	return newFontRegistry(merged)
}

// loadPages 按需缓存文档全部页面元数据
// 入参: ctx 取消上下文
// 返回: error 读取或取消错误
func (r *Renderer) loadPages(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reader == nil || r.reader.isClosed() {
		return os.ErrClosed
	}
	if r.loaded {
		return nil
	}
	var pages []*Page
	err := r.reader.WalkPages(ctx, func(_ int, page *Page) error {
		pages = append(pages, page)
		return nil
	})
	if err != nil {
		return err
	}
	r.pages = pages
	r.loaded = true
	return nil
}

// RenderPageImage 将单页渲染为*image.RGBA像素图像
// 入参: ctx 取消上下文, page 目标页面, opts 渲染选项
// 返回: *image.RGBA 渲染图像, error 渲染错误
func (r *Reader) RenderPageImage(ctx context.Context, page *Page, opts RenderOptions) (*image.RGBA, error) {
	return r.renderPageImageWithFonts(ctx, page, opts, newFontRegistry(opts.Fonts), nil)
}

// RenderPagePNG 将单页分带流式渲染并编码为无损PNG写入输出流
// 入参: ctx 取消上下文, page 目标页面, w 输出流, opts 渲染选项
// 返回: error 渲染或写入错误
func (r *Reader) RenderPagePNG(ctx context.Context, page *Page, w io.Writer, opts RenderOptions) error {
	if w == nil {
		return fmt.Errorf("missing output writer")
	}
	return r.renderPagePNGWithFonts(ctx, page, w, opts, newFontRegistry(opts.Fonts), nil, nil)
}

// RenderPageJPEG 将单页分带流式渲染并编码为白底JPEG写入输出流
// 入参: ctx 取消上下文, page 目标页面, w 输出流, quality 压缩质量(1-100, <=0默认90), opts 渲染选项
// 返回: error 渲染或写入错误
func (r *Reader) RenderPageJPEG(ctx context.Context, page *Page, w io.Writer, quality int, opts RenderOptions) error {
	if w == nil {
		return fmt.Errorf("missing output writer")
	}
	return r.renderPageJPEGWithFonts(ctx, page, w, quality, opts, newFontRegistry(opts.Fonts), nil)
}

// RenderPageSVG 将单页渲染为矢量SVG写入输出流
// 入参: ctx 取消上下文, page 目标页面, w 输出流, opts SVG选项
// 返回: error 渲染或写入错误
func (r *Reader) RenderPageSVG(ctx context.Context, page *Page, w io.Writer, opts SVGOptions) error {
	return r.renderPageSVGWithFonts(ctx, page, w, opts, newFontRegistry(opts.Fonts), nil)
}

// preparePageRender 校验页面并构造矢量场景、目标像素尺寸与gfxgo渲染选项
// 入参: ctx 取消上下文, page 页面, opts 渲染选项, fonts 字体注册表, sharedCache 可选跨页资源缓存
// 返回: context.Context 归一化上下文, *gfxgo.Scene 场景, func() 场景资源释放回调, int 像素宽度, int 像素高度, gfxgo.RenderOptions 渲染选项, gfxgo.Color 背景色, error 构建错误
func (r *Reader) preparePageRender(ctx context.Context, page *Page, opts RenderOptions, fonts *fontRegistry, sharedCache *rendererSharedCache) (context.Context, *gfxgo.Scene, func(), int, int, gfxgo.RenderOptions, gfxgo.Color, error) {
	if page == nil {
		return nil, nil, nil, 0, 0, gfxgo.RenderOptions{}, gfxgo.Color{}, fmt.Errorf("nil page")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, 0, 0, gfxgo.RenderOptions{}, gfxgo.Color{}, err
	}
	box := r.resolvePageBox(page, opts.Box)
	scale := opts.Scale
	if !(scale > 0) || math.IsInf(scale, 0) {
		dpi := opts.DPI
		if !(dpi > 0) || math.IsInf(dpi, 0) {
			dpi = 72
		}
		userUnit := page.UserUnit
		if !(userUnit > 0) || math.IsInf(userUnit, 0) {
			userUnit = 1
		}
		scale = (dpi / 72.0) * userUnit
	}
	xf, widthF, heightF := pageViewportTransform(box, page.Rotation, scale)
	cw, ch := math.Ceil(widthF), math.Ceil(heightF)
	maxIntF := math.Ldexp(1, strconv.IntSize-1)
	if !(widthF > 0) || !(heightF > 0) || math.IsInf(widthF, 0) || math.IsInf(heightF, 0) || !(cw > 0) || !(ch > 0) || math.IsInf(cw, 0) || math.IsInf(ch, 0) || cw >= maxIntF || ch >= maxIntF {
		return nil, nil, nil, 0, 0, gfxgo.RenderOptions{}, gfxgo.Color{}, fmt.Errorf("empty page dimensions")
	}
	pxW := int(cw)
	pxH := int(ch)
	renderAnnots := true
	if opts.Annotations != nil {
		renderAnnots = *opts.Annotations
	}
	warn := opts.Warning
	if warn == nil {
		warn = r.warning
	}
	scene, releaseScene, err := r.buildPageScene(ctx, page, box, scale, opts.Limits, renderAnnots, false, fonts, sharedCache, opts.OptionalContent, warn)
	if err != nil {
		return nil, nil, nil, 0, 0, gfxgo.RenderOptions{}, gfxgo.Color{}, err
	}
	bg := gfxgo.White
	if opts.Background != nil {
		bg = gfxgo.RGBA8(opts.Background.R, opts.Background.G, opts.Background.B, opts.Background.A)
	}
	renderOpts := gfxgo.RenderOptions{
		Transform:  xf,
		Region:     opts.Region,
		Background: &bg,
		Workers:    opts.Workers,
		Limits:     opts.Limits,
	}
	return ctx, scene, releaseScene, pxW, pxH, renderOpts, bg, nil
}

// renderPageImageWithFonts 复用字体注册表与跨页资源缓存将页面光栅化为独立RGBA图像
// 入参: ctx 取消上下文, page 页面, opts 渲染选项, fonts 字体注册表, sharedCache 可选跨页资源缓存
// 返回: *image.RGBA 像素图像, error 渲染错误
func (r *Reader) renderPageImageWithFonts(ctx context.Context, page *Page, opts RenderOptions, fonts *fontRegistry, sharedCache *rendererSharedCache) (*image.RGBA, error) {
	ctx, scene, releaseScene, pxW, pxH, renderOpts, _, err := r.preparePageRender(ctx, page, opts, fonts, sharedCache)
	if err != nil {
		return nil, err
	}
	defer releaseScene()
	return gfxgo.RenderImage(ctx, scene, pxW, pxH, renderOpts)
}

// renderPagePNGWithFonts 复用字体注册表、跨页资源缓存与可选PNG编码器分带流式渲染并直出无损PNG
// 入参: ctx 取消上下文, page 页面, w 输出流, opts 渲染选项, fonts 字体注册表, sharedCache 可选跨页资源缓存, enc 可复用PNG编码器
// 返回: error 渲染或编码错误
func (r *Reader) renderPagePNGWithFonts(ctx context.Context, page *Page, w io.Writer, opts RenderOptions, fonts *fontRegistry, sharedCache *rendererSharedCache, enc *gfxgo.PNGEncoder) error {
	ctx, scene, releaseScene, pxW, pxH, renderOpts, bg, err := r.preparePageRender(ctx, page, opts, fonts, sharedCache)
	if err != nil {
		return err
	}
	defer releaseScene()
	return gfxgo.RenderPNGContext(ctx, w, scene, pxW, pxH, renderOpts, gfxgo.PNGEncodeOptions{
		CompressionLevel: 5,
		Workers:          opts.Workers,
		Encoder:          enc,
		KnownOpaque:      bg.A >= 1,
	})
}

// renderPageJPEGWithFonts 复用字体注册表与跨页资源缓存分带流式渲染并直出白底基线JPEG
// 入参: ctx 取消上下文, page 页面, w 输出流, quality JPEG压缩质量, opts 渲染选项, fonts 字体注册表, sharedCache 可选跨页资源缓存
// 返回: error 渲染或编码错误
func (r *Reader) renderPageJPEGWithFonts(ctx context.Context, page *Page, w io.Writer, quality int, opts RenderOptions, fonts *fontRegistry, sharedCache *rendererSharedCache) error {
	ctx, scene, releaseScene, pxW, pxH, renderOpts, _, err := r.preparePageRender(ctx, page, opts, fonts, sharedCache)
	if err != nil {
		return err
	}
	defer releaseScene()
	if quality <= 0 {
		quality = 90
	} else if quality > 100 {
		quality = 100
	}
	white := gfxgo.White
	return gfxgo.RenderJPEGContext(ctx, w, scene, pxW, pxH, renderOpts, gfxgo.JPEGEncodeOptions{
		Quality:    quality,
		Workers:    opts.Workers,
		Background: &white,
	})
}

// renderPageSVGWithFonts 复用字体注册表与跨页资源缓存将页面导出为矢量SVG
// 入参: ctx 取消上下文, page 页面, w 输出流, opts SVG选项, fonts 字体注册表, sharedCache 可选跨页资源缓存
// 返回: error 导出错误
func (r *Reader) renderPageSVGWithFonts(ctx context.Context, page *Page, w io.Writer, opts SVGOptions, fonts *fontRegistry, sharedCache *rendererSharedCache) error {
	if page == nil || w == nil {
		return fmt.Errorf("invalid SVG render arguments")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	box := r.resolvePageBox(page, opts.Box)
	userUnit := page.UserUnit
	if !(userUnit > 0) || math.IsInf(userUnit, 0) {
		userUnit = 1
	}
	xf, widthF, heightF := pageViewportTransform(box, page.Rotation, userUnit)
	if !(widthF > 0) || !(heightF > 0) || math.IsInf(widthF, 0) || math.IsInf(heightF, 0) {
		return fmt.Errorf("empty page dimensions")
	}
	renderAnnots := true
	if opts.Annotations != nil {
		renderAnnots = *opts.Annotations
	}
	warn := opts.Warning
	if warn == nil {
		warn = r.warning
	}
	fallbackDPI := opts.FallbackDPI
	if !(fallbackDPI > 0) || math.IsInf(fallbackDPI, 0) {
		fallbackDPI = 150
	}
	scene, releaseScene, err := r.buildPageScene(ctx, page, box, 0, opts.Limits, renderAnnots, true, fonts, sharedCache, opts.OptionalContent, warn)
	if err != nil {
		return err
	}
	defer releaseScene()
	bg := gfxgo.White
	if opts.Background != nil {
		bg = gfxgo.RGBA8(opts.Background.R, opts.Background.G, opts.Background.B, opts.Background.A)
	}
	return gfxsvg.Encode(ctx, scene, w, gfxsvg.EncodeOptions{
		Width:          widthF,
		Height:         heightF,
		Transform:      xf,
		Background:     &bg,
		Precision:      opts.Precision,
		FallbackDPI:    fallbackDPI,
		FallbackLimits: opts.Limits,
	})
}

// resolvePageBox 根据PageBox选项解析有效页面矩形并规范化边界
// 入参: page 页面对象, box 边界框类型
// 返回: Rectangle 规范化页面边界
func (r *Reader) resolvePageBox(page *Page, box PageBox) Rectangle {
	if box == BoxMedia {
		return normalizeRect(page.MediaBox)
	}
	var key Name
	switch box {
	case BoxBleed:
		key = "BleedBox"
	case BoxTrim:
		key = "TrimBox"
	case BoxArt:
		key = "ArtBox"
	}
	if key != "" && page.Dictionary != nil {
		if obj := page.Dictionary[key]; obj != nil {
			if rect, err := r.rectangle(obj); err == nil {
				b := normalizeRect(rect)
				if b.XMax > b.XMin && b.YMax > b.YMin {
					return b
				}
			}
		}
	}
	b := normalizeRect(page.CropBox)
	if b.XMax > b.XMin && b.YMax > b.YMin {
		return b
	}
	return normalizeRect(page.MediaBox)
}

// buildPageScene 解释整页内容流与可见批注外观并构建不可变gfxgo.Scene
// 入参: ctx 取消上下文, page 页面, box 页面边界框, renderScale 目标设备倍率, limits 渲染资源上限, renderAnnots 是否绘制批注, recordTags 是否录制语义标签, fonts 字体注册表, sharedCache 可选跨页资源缓存, oc 可选内容回调, warn 诊断回调
// 返回: *gfxgo.Scene 页面场景, func() 场景池化表面释放回调, error 构建错误
func (r *Reader) buildPageScene(ctx context.Context, page *Page, box Rectangle, renderScale float64, limits gfxgo.Limits, renderAnnots, recordTags bool, fonts *fontRegistry, sharedCache *rendererSharedCache, oc func(Object) (bool, error), warn func(Diagnostic)) (*gfxgo.Scene, func(), error) {
	rec := gfxgo.NewRecorder()
	b := &sceneBuilder{
		ctx:         ctx,
		reader:      r,
		fonts:       fonts,
		rec:         rec,
		pageBox:     box,
		renderScale: renderScale,
		limits:      limits,
		recordTags:  recordTags,
		oc:          oc,
		warn:        warn,
		sharedCache: sharedCache,
	}
	b.cache = &b.rootCache
	var clipPB gfxgo.PathBuilder
	clipPB.AddRect(rectToGFX(b.pageBox))
	rec.PushClip(clipPB.Build(), gfxgo.FillNonZero)
	if err := r.WalkPage(ctx, page, b.visitor()); err != nil {
		b.rootCache.release()
		return nil, nil, err
	}
	b.resetTransientLayers()
	if renderAnnots {
		annots, err := page.AnnotationsContext(ctx)
		if err == nil {
			for _, annot := range annots {
				if err := ctx.Err(); err != nil {
					b.rootCache.release()
					return nil, nil, err
				}
				flags, ferr := r.ReadAnnotationFlags(annot)
				if ferr != nil {
					continue
				}
				if flags&2 != 0 || flags&32 != 0 {
					continue
				}
				if werr := r.WalkAnnotationAppearance(ctx, page, annot, b.visitor()); werr != nil {
					if ctx.Err() != nil {
						b.rootCache.release()
						return nil, nil, ctx.Err()
					}
					if warn != nil {
						warn(Diagnostic{Message: "annotation appearance skipped: " + werr.Error()})
					}
				}
				b.resetTransientLayers()
			}
		}
	}
	rec.PopClip()
	return rec.Finish(), b.rootCache.release, nil
}

// visitor 返回绑定当前sceneBuilder的PDFGo图元访问器
// 返回: Visitor 访问器
func (b *sceneBuilder) visitor() Visitor {
	return Visitor{
		Path:              b.visitPath,
		Text:              b.visitText,
		Image:             b.visitImage,
		Form:              b.visitForm,
		Group:             b.visitGroup,
		MarkedContent:     b.visitMarkedContent,
		OptionalContent:   b.oc,
		Warning:           b.warn,
		BorrowPaths:       true,
		renderOnly:        true,
		skipMarkedContent: !b.recordTags,
		skipMCIDProps:     true,
		pageResourcesUsed: b.usedPageResources,
	}
}

// visitMarkedContent 处理标记内容区段并按需同步SVG语义标签
// 入参: mark 标记内容元信息
// 返回: error 取消错误
func (b *sceneBuilder) visitMarkedContent(mark MarkedContentMark) error {
	if !b.recordTags {
		return nil
	}
	switch mark.Operator {
	case "BMC", "BDC":
		b.rec.PushTag(gfxgo.Tag{Name: string(mark.Tag)})
	case "EMC":
		b.rec.PopTag()
	}
	return nil
}

// resetTransientLayers 关闭当前活动的文字挖空组和增量裁剪图层栈
func (b *sceneBuilder) resetTransientLayers() {
	b.closeKnockout()
	for len(b.activeClips) > 0 {
		b.rec.PopClip()
		b.activeClips = b.activeClips[:len(b.activeClips)-1]
	}
	b.activeClipNode = nil
}

// closeKnockout 关闭正在进行的TextObject挖空图层
func (b *sceneBuilder) closeKnockout() {
	if b.knockoutOpen {
		b.rec.PopLayer()
		b.knockoutOpen = false
	}
	b.knockoutObj = nil
}

// syncKnockout 按需维护同一TextObject下Knockout挖空合成图层的开启与关闭，纯色全不透明常规文字免除冗余非隔离挖空层
// 入参: mark 当前文字图元
func (b *sceneBuilder) syncKnockout(mark TextMark) {
	obj := mark.Object
	if obj == nil || !obj.Knockout {
		b.closeKnockout()
		return
	}
	if b.knockoutOpen && b.knockoutObj == obj {
		return
	}
	if !textMarkNeedsKnockout(mark) {
		b.closeKnockout()
		return
	}
	b.closeKnockout()
	b.rec.PushLayer(gfxgo.LayerSpec{Knockout: true})
	b.knockoutObj = obj
	b.knockoutOpen = true
}

// syncClips 按最长公共前缀增量更新当前裁剪图层栈
// 入参: clips 目标裁剪链表尾节点
// 返回: error 取消错误
func (b *sceneBuilder) syncClips(clips *ClipNode) error {
	if clips == b.activeClipNode {
		return nil
	}
	n := clips.Len()
	var stackBuf [32]Path
	var target []Path
	if n > 0 {
		if n <= len(stackBuf) {
			target = stackBuf[:n]
		} else {
			target = make([]Path, n)
		}
		for cur, idx := clips, n-1; cur != nil && idx >= 0; cur, idx = cur.Parent, idx-1 {
			target[idx] = cur.Path
		}
	}
	common := 0
	limit := min(len(b.activeClips), len(target))
	for common < limit && pathsEqual(b.activeClips[common], target[common]) {
		common++
	}
	if common < len(b.activeClips) {
		b.closeKnockout()
		for len(b.activeClips) > common {
			b.rec.PopClip()
			b.activeClips = b.activeClips[:len(b.activeClips)-1]
		}
	}
	for i := common; i < len(target); i++ {
		gp, err := b.convertClipPath(target[i])
		if err != nil {
			b.activeClipNode = nil
			return err
		}
		rule := gfxgo.FillNonZero
		if target[i].EvenOdd {
			rule = gfxgo.FillEvenOdd
		}
		b.rec.PushClip(gp, rule)
		b.activeClips = append(b.activeClips, target[i])
	}
	b.activeClipNode = clips
	return nil
}

// convertClipPath 将PDF普通路径或文本裁剪转换为gfxgo.Path并支持取消检查与视口外字形剔除
// 入参: p PDF裁剪路径
// 返回: gfxgo.Path 矢量裁剪路径, error 取消错误
func (b *sceneBuilder) convertClipPath(p Path) (gfxgo.Path, error) {
	b.pb.Reset()
	appendPDFPath(&b.pb, p)
	for _, tc := range p.Text {
		if tc == nil || tc.Font == nil {
			continue
		}
		rf := b.fonts.resolve(tc.Font)
		if rf == nil {
			continue
		}
		tm := pdfMatrixToGFX(tc.Matrix)
		margin := glyphCullMargin(tc.Matrix, tc.Size, tc.HorizontalScale, 0)
		minX, maxX := b.pageBox.XMin-margin, b.pageBox.XMax+margin
		minY, maxY := b.pageBox.YMin-margin, b.pageBox.YMax+margin
		for i, g := range tc.Glyphs {
			if i&255 == 0 {
				if err := b.ctx.Err(); err != nil {
					return gfxgo.Path{}, err
				}
			}
			if i >= len(tc.Positions) {
				break
			}
			pos := tc.Positions[i]
			px := tc.Matrix[0]*pos.X + tc.Matrix[2]*pos.Y + tc.Matrix[4]
			py := tc.Matrix[1]*pos.X + tc.Matrix[3]*pos.Y + tc.Matrix[5]
			if px < minX || px > maxX || py < minY || py > maxY {
				continue
			}
			outline, ok := rf.outline(tc.Font, g)
			if !ok {
				continue
			}
			m := tm.Mul(gfxgo.Translate(pos.X, pos.Y)).Mul(gfxgo.Scale(tc.Size*tc.HorizontalScale, tc.Size))
			b.pb.AddPath(outline, m)
		}
	}
	return b.pb.Build(), nil
}

// transferFilter 按不可变TransferFunction指针复用滤镜适配器并共享其256×3查找表
// 入参: tf 传递函数
// 返回: *pdfTransferFilter 滤镜适配器
func (b *sceneBuilder) transferFilter(tf *TransferFunction) *pdfTransferFilter {
	if tf == nil {
		return nil
	}
	if cached := b.cache.transferFilters[tf]; cached != nil {
		return cached
	}
	f := &pdfTransferFilter{transfer: tf}
	if len(b.cache.transferFilters) < 256 {
		if b.cache.transferFilters == nil {
			b.cache.transferFilters = make(map[*TransferFunction]*pdfTransferFilter)
		}
		b.cache.transferFilters[tf] = f
	}
	return f
}

// pushStyleEffects 若当前样式包含混合模式、软遮罩或传递函数则开启合成图层
// 入参: st 绘制样式, bounds 图元包围盒
// 返回: bool 是否开启了特效图层, error 软遮罩构建错误
func (b *sceneBuilder) pushStyleEffects(st Style, bounds gfxgo.Rect) (bool, error) {
	blend := mapBlendMode(st.BlendMode)
	var mask *gfxgo.SoftMask
	if st.SoftMask != nil && b.softMaskDepth < 8 {
		b.type3CacheAbort = true
		var err error
		mask, err = b.buildSoftMask(st.SoftMask)
		if err != nil {
			return false, err
		}
	}
	var filter gfxgo.Filter
	if st.Transfer != nil {
		filter = b.transferFilter(st.Transfer)
	}
	if blend == gfxgo.BlendNormal && mask == nil && filter == nil {
		return false, nil
	}
	spec := gfxgo.LayerSpec{
		Blend:  blend,
		Mask:   mask,
		Filter: filter,
	}
	if !bounds.Empty() {
		cb := bounds.Intersect(rectToGFX(b.pageBox))
		if !cb.Empty() {
			spec.Bounds = &cb
		}
	}
	b.rec.PushLayer(spec)
	return true, nil
}

// visitPath 处理路径填充与描边图元
// 入参: mark 路径图元
// 返回: error 录制错误
func (b *sceneBuilder) visitPath(mark PathMark) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	b.closeKnockout()
	if err := b.syncClips(mark.Style.Clips); err != nil {
		return err
	}
	b.pb.Reset()
	appendPDFPath(&b.pb, mark.Path)
	gp := b.pb.Build()
	if gp.Empty() {
		return nil
	}
	effBounds := gp.Bounds()
	if mark.Stroke {
		pad := mark.Style.LineWidth * max(1.0, mark.StrokeMatrix.MaxScale())
		effBounds = effBounds.Expand(pad, pad)
	}
	opened, err := b.pushStyleEffects(mark.Style, effBounds)
	if err != nil {
		return err
	}
	if opened {
		defer b.rec.PopLayer()
	}
	if mark.Fill && !mark.Style.Fill.None {
		rule := gfxgo.FillNonZero
		if mark.Path.EvenOdd {
			rule = gfxgo.FillEvenOdd
		}
		if err := b.fillPathWithPaint(gp, rule, mark.Style.Fill); err != nil {
			return err
		}
	}
	if mark.Stroke && !mark.Style.Stroke.None {
		if err := b.strokePathWithPaint(gp, mark.Style, mark.StrokeMatrix, mark.Style.Stroke); err != nil {
			return err
		}
	}
	return nil
}

// visitText 处理矢量文字与Type3字形绘制，执行视口外字形剔除与大段分批提交
// 入参: mark 文字图元
// 返回: error 录制错误
func (b *sceneBuilder) visitText(mark TextMark) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	paintMode := mark.Mode % 4
	if paintMode == 3 || mark.Font == nil {
		return nil
	}
	if err := b.syncClips(mark.Style.Clips); err != nil {
		return err
	}
	b.syncKnockout(mark)
	if mark.Font.Subtype == "Type3" {
		opened, err := b.pushStyleEffects(mark.Style, rectToGFX(b.pageBox))
		if err != nil {
			return err
		}
		if opened {
			defer b.rec.PopLayer()
		}
		for i := range mark.Glyphs {
			if i&63 == 0 {
				if err := b.ctx.Err(); err != nil {
					return err
				}
			}
			if err := b.renderType3Glyph(mark, i); err != nil {
				if b.ctx.Err() != nil {
					return b.ctx.Err()
				}
				if b.warn != nil {
					b.warn(Diagnostic{Message: "Type3 glyph skipped: " + err.Error()})
				}
			}
		}
		return nil
	}
	doFill := (paintMode == 0 || paintMode == 2) && !mark.Style.Fill.None
	doStroke := (paintMode == 1 || paintMode == 2) && !mark.Style.Stroke.None
	if !doFill && !doStroke {
		return nil
	}
	rf := b.fonts.resolve(mark.Font)
	if rf == nil {
		return nil
	}
	strokePad := 0.0
	if doStroke {
		strokePad = mark.Style.LineWidth * max(1.0, mark.StrokeMatrix.MaxScale())
	}
	margin := glyphCullMargin(mark.Matrix, mark.Size, mark.HorizontalScale, strokePad)
	minX, maxX := b.pageBox.XMin-margin, b.pageBox.XMax+margin
	minY, maxY := b.pageBox.YMin-margin, b.pageBox.YMax+margin
	tm := pdfMatrixToGFX(mark.Matrix)
	if b.recordTags && doFill && !doStroke && rf.face != nil && rf.face.ID != 0 && mark.Size != 0 && mark.HorizontalScale != 0 && paintIsSimpleSolid(mark.Style.Fill) {
		gp, ok, err := b.buildGFXPaint(mark.Style.Fill)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		face := rf.face
		items := make([]gfxgo.GlyphItem, 0, len(mark.Glyphs))
		for i, g := range mark.Glyphs {
			if i&255 == 0 {
				if err := b.ctx.Err(); err != nil {
					return err
				}
			}
			if i >= len(mark.Positions) {
				break
			}
			pos := mark.Positions[i]
			px := mark.Matrix[0]*pos.X + mark.Matrix[2]*pos.Y + mark.Matrix[4]
			py := mark.Matrix[1]*pos.X + mark.Matrix[3]*pos.Y + mark.Matrix[5]
			if px < minX || px > maxX || py < minY || py > maxY {
				continue
			}
			gid, matched := rf.resolveGlyphID(mark.Font, g)
			if !matched || !face.HasOutline(gid) {
				continue
			}
			items = append(items, gfxgo.GlyphItem{GID: uint32(gid), X: pos.X, Y: pos.Y})
		}
		if len(items) == 0 {
			return nil
		}
		opened, err := b.pushStyleEffects(mark.Style, rectToGFX(b.pageBox))
		if err != nil {
			return err
		}
		if opened {
			defer b.rec.PopLayer()
		}
		outlineFn := func(gid uint32) (gfxgo.Path, bool) {
			if gid > 0xFFFF {
				return gfxgo.Path{}, false
			}
			p, has, oerr := face.Outline(uint16(gid))
			if oerr != nil || !has {
				return gfxgo.Path{}, false
			}
			return p, true
		}
		b.rec.Save()
		b.rec.Concat(tm)
		b.rec.DrawGlyphRunOwned(gfxgo.GlyphRun{
			FontID:     face.ID,
			Glyphs:     items,
			FontMatrix: gfxgo.Scale(mark.Size*mark.HorizontalScale, mark.Size),
			Rule:       gfxgo.FillNonZero,
			Outline:    outlineFn,
		}, gp)
		b.rec.Restore()
		return nil
	}
	canBatch := !doStroke && mapBlendMode(mark.Style.BlendMode) == gfxgo.BlendNormal && mark.Style.SoftMask == nil && mark.Style.Transfer == nil && mark.Style.Fill.Shading == nil
	flushPath := func(gp gfxgo.Path) error {
		if gp.Empty() {
			return nil
		}
		effBounds := gp.Bounds()
		if doStroke {
			effBounds = effBounds.Expand(strokePad, strokePad)
		}
		opened, err := b.pushStyleEffects(mark.Style, effBounds)
		if err != nil {
			return err
		}
		if opened {
			defer b.rec.PopLayer()
		}
		if doFill {
			if err := b.fillPathWithPaint(gp, gfxgo.FillNonZero, mark.Style.Fill); err != nil {
				return err
			}
		}
		if doStroke {
			if err := b.strokePathWithPaint(gp, mark.Style, mark.StrokeMatrix, mark.Style.Stroke); err != nil {
				return err
			}
		}
		return nil
	}
	b.pb.Reset()
	inBatch := 0
	baseM := tm.Mul(gfxgo.Scale(mark.Size*mark.HorizontalScale, mark.Size))
	baseFinite := baseM.Finite()
	m0, m1, m3, m4 := baseM[0], baseM[1], baseM[3], baseM[4]
	canXformCache := baseFinite && rf.face != nil && rf.face.ID != 0
	var fontID uint64
	if canXformCache {
		fontID = rf.face.ID
	}
	for i, g := range mark.Glyphs {
		if i&255 == 0 {
			if err := b.ctx.Err(); err != nil {
				return err
			}
		}
		if i >= len(mark.Positions) {
			break
		}
		pos := mark.Positions[i]
		px := mark.Matrix[0]*pos.X + mark.Matrix[2]*pos.Y + mark.Matrix[4]
		py := mark.Matrix[1]*pos.X + mark.Matrix[3]*pos.Y + mark.Matrix[5]
		if px < minX || px > maxX || py < minY || py > maxY {
			continue
		}
		if !baseFinite || math.IsNaN(px) || math.IsInf(px, 0) || math.IsNaN(py) || math.IsInf(py, 0) {
			continue
		}
		if canXformCache {
			gid, matched := rf.resolveGlyphID(mark.Font, g)
			if !matched {
				continue
			}
			key := glyphXformKey{fontID: fontID, gid: gid, m0: m0, m1: m1, m3: m3, m4: m4}
			var xg *cachedGlyphXform
			if b.cache.glyphXforms != nil {
				xg = b.cache.glyphXforms[key]
			}
			if xg == nil {
				outline, hasOutline, oerr := rf.face.Outline(gid)
				if oerr != nil || !hasOutline {
					continue
				}
				if len(b.cache.glyphXforms) < maxPageGlyphXformCache {
					xg = buildCachedGlyphXform(outline, m0, m1, m3, m4)
					if xg == nil {
						continue
					}
					if b.cache.glyphXforms == nil {
						b.cache.glyphXforms = make(map[glyphXformKey]*cachedGlyphXform, 64)
					}
					b.cache.glyphXforms[key] = xg
				} else {
					if !addTransformedGlyphPath(&b.pb, outline, m0, m1, m3, m4, px, py) {
						continue
					}
					inBatch++
					if canBatch && inBatch >= 512 {
						if err := flushPath(b.pb.Build()); err != nil {
							return err
						}
						b.pb.Reset()
						inBatch = 0
					}
					continue
				}
			}
			emitCachedGlyphXform(&b.pb, xg, px, py)
			inBatch++
			if canBatch && inBatch >= 512 {
				if err := flushPath(b.pb.Build()); err != nil {
					return err
				}
				b.pb.Reset()
				inBatch = 0
			}
			continue
		}
		outline, ok := rf.outline(mark.Font, g)
		if !ok {
			continue
		}
		if !addTransformedGlyphPath(&b.pb, outline, m0, m1, m3, m4, px, py) {
			continue
		}
		inBatch++
		if canBatch && inBatch >= 512 {
			if err := flushPath(b.pb.Build()); err != nil {
				return err
			}
			b.pb.Reset()
			inBatch = 0
		}
	}
	if inBatch == 0 {
		return nil
	}
	return flushPath(b.pb.Build())
}

// visitImage 处理普通图像与模板遮罩(ImageMask)绘制，自动按渲染倍率分级降采样
// 入参: mark 图像图元
// 返回: error 录制错误
func (b *sceneBuilder) visitImage(mark ImageMark) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if mark.Image == nil {
		return nil
	}
	b.closeKnockout()
	if err := b.syncClips(mark.Style.Clips); err != nil {
		return err
	}
	maskStream, maskW, maskH := imageMaskInfo(b.ctx, b.reader, mark.Image.SoftMask)
	if maskStream == nil {
		maskStream, maskW, maskH = imageMaskInfo(b.ctx, b.reader, mark.Image.Mask)
	}
	reqSize := b.imageRequestSize(mark.Image, mark.Matrix, maskW, maskH)
	cached, err := b.decodeImageSurface(mark.Image, maskStream, reqSize, mark.Style.ColorConversion)
	if err != nil {
		if b.ctx.Err() != nil {
			return b.ctx.Err()
		}
		if b.warn != nil {
			b.warn(Diagnostic{Message: "image decode skipped: " + err.Error()})
			return nil
		}
		return err
	}
	if cached == nil {
		return nil
	}
	imgMat := pdfMatrixToGFX(mark.Matrix).Mul(gfxgo.Affine(1, 0, 0, -1, 0, 1))
	dst := gfxgo.RectXYWH(0, 0, 1, 1)
	effBounds := dst.Transform(imgMat)
	opened, err := b.pushStyleEffects(mark.Style, effBounds)
	if err != nil {
		return err
	}
	if opened {
		defer b.rec.PopLayer()
	}
	filter := gfxgo.FilterAuto
	if mark.Image.Interpolate {
		filter = gfxgo.FilterBilinear
	}
	if mark.Image.ImageMask {
		if cached.mask == nil || mark.Style.Fill.None {
			return nil
		}
		if paintIsSimpleSolid(mark.Style.Fill) {
			if clampUnit(mark.Style.Fill.Alpha) <= 0 {
				return nil
			}
			b.rec.Save()
			b.rec.Concat(imgMat)
			b.rec.DrawMask(cached.mask, dst, filter, gfxgo.Solid(pdfRGBAColor(mark.Style.Fill.RGB, mark.Style.Fill.Alpha)))
			b.rec.Restore()
			return nil
		}
		cb := effBounds.Intersect(rectToGFX(b.pageBox))
		if cb.Empty() {
			return nil
		}
		var mpb gfxgo.PathBuilder
		mpb.AddRect(dst)
		maskPath := mpb.Build().Transform(imgMat)
		maskRec := gfxgo.NewRecorder()
		maskRec.Save()
		maskRec.Concat(imgMat)
		maskRec.DrawMask(cached.mask, dst, filter, gfxgo.Solid(gfxgo.White))
		maskRec.Restore()
		b.type3CacheAbort = true
		b.rec.PushLayer(gfxgo.LayerSpec{
			Isolated: true,
			Mask: &gfxgo.SoftMask{
				Scene:  maskRec.Finish(),
				Bounds: effBounds,
				Matrix: gfxgo.Identity(),
				Mode:   gfxgo.MaskAlpha,
			},
			Bounds: &cb,
		})
		fillErr := b.fillPathWithPaint(maskPath, gfxgo.FillNonZero, mark.Style.Fill)
		b.rec.PopLayer()
		return fillErr
	}
	if cached.surf == nil {
		return nil
	}
	opacity := float32(clampUnit(mark.Style.Fill.Alpha))
	if opacity <= 0 {
		return nil
	}
	b.rec.Save()
	b.rec.Concat(imgMat)
	b.rec.DrawImage(cached.surf, dst, filter, opacity)
	b.rec.Restore()
	return nil
}

// visitForm 展开非透明表单XObject并在满足跨页隔离条件时复用有界Form场景缓存
// 入参: mark 表单元信息, walk 子内容流遍历函数
// 返回: error 录制错误
func (b *sceneBuilder) visitForm(mark FormMark, walk func(Visitor) error) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if b.sharedCache != nil && mark.Stream != nil && mark.Group == nil && mark.OuterClips == 0 && mark.inheritHash != 0 && b.oc == nil && b.warn == nil && b.patternDepth == 0 && b.softMaskDepth == 0 && !b.knockoutOpen {
		var fontRegID uint64
		if b.fonts != nil {
			fontRegID = b.fonts.id
		}
		key := formSceneKey{
			stream:         mark.Stream,
			bounds:         mark.Bounds,
			matrix:         mark.Matrix,
			pageBox:        b.pageBox,
			renderScale:    b.renderScale,
			maxImagePixels: renderImageMaxPixels(b.limits),
			fontRegID:      fontRegID,
			recordTags:     b.recordTags,
			inheritHash:    mark.inheritHash,
		}
		if cached, ok := b.sharedCache.getForm(key); ok {
			b.closeKnockout()
			if err := b.syncClips(nil); err != nil {
				return err
			}
			b.rec.DrawScene(cached, gfxgo.Identity(), 1)
			return nil
		}
		b.closeKnockout()
		if err := b.syncClips(nil); err != nil {
			return err
		}
		subRec := gfxgo.NewRecorder()
		var usedPageRes bool
		sub := &sceneBuilder{
			ctx:               b.ctx,
			reader:            b.reader,
			fonts:             b.fonts,
			rec:               subRec,
			pageBox:           b.pageBox,
			renderScale:       b.renderScale,
			limits:            b.limits,
			recordTags:        b.recordTags,
			oc:                b.oc,
			warn:              b.warn,
			sharedCache:       b.sharedCache,
			patternDepth:      b.patternDepth,
			softMaskDepth:     b.softMaskDepth,
			usedPageResources: &usedPageRes,
		}
		sub.cache = &sub.rootCache
		if err := walk(sub.visitor()); err != nil {
			sub.rootCache.release()
			return err
		}
		sub.resetTransientLayers()
		built := subRec.Finish()
		if usedPageRes && b.usedPageResources != nil {
			*b.usedPageResources = true
		}
		if len(sub.rootCache.ownedSurfs) == 0 && !usedPageRes {
			b.sharedCache.putForm(key, built)
		} else {
			b.cache.ownedSurfs = append(b.cache.ownedSurfs, sub.rootCache.ownedSurfs...)
			sub.rootCache.ownedSurfs = nil
		}
		b.rec.DrawScene(built, gfxgo.Identity(), 1)
		return nil
	}
	return walk(b.visitor())
}

// visitGroup 处理透明组（Isolated/Knockout/Opacity/BlendMode/SoftMask）
// 入参: mark 透明组元信息, walk 组内遍历函数
// 返回: error 录制错误
func (b *sceneBuilder) visitGroup(mark GroupMark, walk func(Visitor) error) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if mark.Page {
		return walk(b.visitor())
	}
	b.type3CacheAbort = true
	b.closeKnockout()
	if mark.OuterClips < len(b.activeClips) {
		for len(b.activeClips) > mark.OuterClips {
			b.rec.PopClip()
			b.activeClips = b.activeClips[:len(b.activeClips)-1]
		}
		b.activeClipNode = nil
	}
	var mask *gfxgo.SoftMask
	if mark.SoftMask != nil && b.softMaskDepth < 8 {
		var err error
		mask, err = b.buildSoftMask(mark.SoftMask)
		if err != nil {
			return err
		}
	}
	op := float32(clampUnit(mark.Alpha))
	spec := gfxgo.LayerSpec{
		Opacity:  &op,
		Blend:    mapBlendMode(mark.BlendMode),
		Isolated: mark.Isolated,
		Knockout: mark.Knockout,
		Mask:     mask,
	}
	if mark.Bounds.XMax > mark.Bounds.XMin && mark.Bounds.YMax > mark.Bounds.YMin {
		gb := rectToGFX(mark.Bounds).Transform(pdfMatrixToGFX(mark.Matrix))
		cb := gb.Intersect(rectToGFX(b.pageBox))
		if !cb.Empty() {
			spec.Bounds = &cb
		}
	}
	b.rec.PushLayer(spec)
	sub := b.forkSubBuilder(b.rec)
	err := walk(sub.visitor())
	sub.resetTransientLayers()
	b.rec.PopLayer()
	return err
}

// renderType3Glyph 渲染单个Type3字形，严格区分d0/d1语义并按局部Scene缓存复用
// 入参: mark 文字图元, index 字形索引
// 返回: error 渲染或取消错误
func (b *sceneBuilder) renderType3Glyph(mark TextMark, index int) error {
	direct := func() error {
		sub := b.forkSubBuilder(b.rec)
		err := b.reader.WalkType3Glyph(b.ctx, mark, index, sub.visitor())
		sub.resetTransientLayers()
		return err
	}
	if mark.depth != 0 || mark.uncoloredPattern || mark.uncoloredType3 || mark.opaqueGroup || len(mark.Style.Dash) != 0 || index < 0 || index >= len(mark.Glyphs) || index >= len(mark.Positions) {
		return direct()
	}
	if !paintIsSimpleSolid(mark.Style.Fill) || !paintIsSimpleSolid(mark.Style.Stroke) {
		return direct()
	}
	font := mark.Font
	glyph := mark.Glyphs[index]
	if font == nil || glyph.Name == "" || font.type3Procs == nil {
		return direct()
	}
	glyphName := Name(glyph.Name)
	procObj := font.type3Procs[glyphName]
	if procObj == nil {
		return nil
	}
	resolved, err := b.reader.Resolve(procObj)
	if err != nil {
		return err
	}
	stream, ok := resolved.(*Stream)
	if !ok || stream == nil {
		return direct()
	}
	_, kind, err := font.decodeType3CharProc(b.ctx, b.reader, glyphName, stream)
	if err != nil {
		return err
	}
	pos := mark.Positions[index]
	placementPDF := mark.Matrix.Mul(Matrix{mark.Size * mark.HorizontalScale, 0, 0, mark.Size, pos.X, pos.Y})
	if !matrixFinite(placementPDF) {
		return direct()
	}
	placement := pdfMatrixToGFX(placementPDF)
	effScale := b.renderScale * max(1.0, placement.MaxScale())
	var resPtr uintptr
	if font.type3Resources == nil {
		resPtr = dictPtrValue(mark.Resources)
	}
	key := type3SceneKey{
		font:        font,
		glyphName:   glyphName,
		kind:        kind,
		resPtr:      resPtr,
		intent:      normalizeRenderingIntent(mark.Style.RenderingIntent),
		fillNone:    mark.Style.Fill.None,
		fillRGB:     mark.Style.Fill.RGB,
		fillAlpha:   mark.Style.Fill.Alpha,
		lineWidth:   mark.Style.LineWidth,
		cap:         mark.Style.Cap,
		join:        mark.Style.Join,
		miterLimit:  mark.Style.MiterLimit,
		scaleBucket: type3ScaleBucket(effScale),
	}
	if kind != 2 {
		key.strokeNone = mark.Style.Stroke.None
		key.strokeRGB = mark.Style.Stroke.RGB
		key.strokeAlpha = mark.Style.Stroke.Alpha
	}
	if cached, found := b.cache.type3Scenes[key]; found {
		if cached != nil && !cached.Empty() {
			b.rec.DrawScene(cached, placement, 1)
		}
		return nil
	}
	localMark := mark
	localMark.Glyphs = mark.Glyphs[index : index+1]
	localMark.Positions = []Point{{0, 0}}
	localMark.Matrix = Identity()
	localMark.StrokeMatrix = Identity()
	localMark.Size = 1
	localMark.HorizontalScale = 1
	localMark.bounds = Rectangle{}
	localMark.Style.Clips = nil
	localMark.Style.BlendMode = "Normal"
	localMark.Style.SoftMask = nil
	localMark.Style.Transfer = nil
	if mark.state != nil {
		stCopy := mark.state.detach()
		stCopy.clips = nil
		ex := stCopy.editExtra()
		ex.blendMode = "Normal"
		ex.softMask = nil
		ex.transfer = nil
		localMark.state = &stCopy
	}
	glyphRec := gfxgo.NewRecorder()
	sub := b.forkSubBuilder(glyphRec)
	sub.pageBox = Rectangle{XMin: -1e9, YMin: -1e9, XMax: 1e9, YMax: 1e9}
	sub.renderScale = effScale
	sub.type3CacheAbort = false
	var pendingWarnings []Diagnostic
	if b.warn != nil {
		sub.warn = func(d Diagnostic) {
			pendingWarnings = append(pendingWarnings, d)
		}
	}
	if err := b.reader.WalkType3Glyph(b.ctx, localMark, 0, sub.visitor()); err != nil {
		sub.resetTransientLayers()
		for _, d := range pendingWarnings {
			b.warn(d)
		}
		return err
	}
	sub.resetTransientLayers()
	if sub.type3CacheAbort {
		return direct()
	}
	sc := glyphRec.Finish()
	if len(b.cache.type3Scenes) < 2048 {
		if b.cache.type3Scenes == nil {
			b.cache.type3Scenes = make(map[type3SceneKey]*gfxgo.Scene)
		}
		b.cache.type3Scenes[key] = sc
	}
	for _, d := range pendingWarnings {
		b.warn(d)
	}
	if sc != nil && !sc.Empty() {
		b.rec.DrawScene(sc, placement, 1)
	}
	return nil
}

// forkSubBuilder 创建共享资源缓存的子场景录制器（拥有独立裁剪与挖空栈）
// 入参: rec 目标Recorder
// 返回: *sceneBuilder 子构建器
func (b *sceneBuilder) forkSubBuilder(rec *gfxgo.Recorder) *sceneBuilder {
	return &sceneBuilder{
		ctx:               b.ctx,
		reader:            b.reader,
		fonts:             b.fonts,
		rec:               rec,
		pageBox:           b.pageBox,
		renderScale:       b.renderScale,
		limits:            b.limits,
		recordTags:        b.recordTags,
		oc:                b.oc,
		warn:              b.warn,
		sharedCache:       b.sharedCache,
		cache:             b.cache,
		patternDepth:      b.patternDepth,
		softMaskDepth:     b.softMaskDepth,
		usedPageResources: b.usedPageResources,
	}
}

// fillPathWithPaint 用PDF Paint填充路径，完整支持纯色、全部Shading与平铺图案及着色BBox裁剪
// 入参: path 矢量路径, rule 填充规则, paint PDF着色器
// 返回: error 绘制错误
func (b *sceneBuilder) fillPathWithPaint(path gfxgo.Path, rule gfxgo.FillRule, paint Paint) error {
	if paint.Shading != nil {
		b.type3CacheAbort = true
		b.rec.PushClip(path, rule)
		sub := b.forkSubBuilder(b.rec)
		bounds := gfxToRect(path.Bounds())
		err := paint.Shading.Walk(b.ctx, bounds, sub.visitor())
		sub.resetTransientLayers()
		b.rec.PopClip()
		return err
	}
	gp, ok, err := b.buildGFXPaint(paint)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if b.pushPaintBoundsClip(paint) {
		defer b.rec.PopClip()
	}
	b.rec.Fill(path, rule, gp)
	return nil
}

// pushPaintBoundsClip 若着色图案声明了有效BBox则压入裁剪路径并返回true
// 入参: p PDF着色器
// 返回: bool 是否压入了裁剪路径
func (b *sceneBuilder) pushPaintBoundsClip(p Paint) bool {
	clipRect, clipMat, hasClip := paintBoundsClip(p)
	if !hasClip {
		return false
	}
	var cpb gfxgo.PathBuilder
	cpb.AddRect(clipRect)
	cp := cpb.Build()
	if !clipMat.IsIdentity() {
		cp = cp.Transform(clipMat)
	}
	b.rec.PushClip(cp, gfxgo.FillNonZero)
	return true
}

// strokePathWithPaint 按PDF描边参数与可选非等比StrokeMatrix执行描边
// 入参: path 页面用户空间路径, st 绘制样式, strokeMat 描边局部变换矩阵, paint 描边着色器
// 返回: error 绘制错误
func (b *sceneBuilder) strokePathWithPaint(path gfxgo.Path, st Style, strokeMat Matrix, paint Paint) error {
	style := buildStrokeStyle(st)
	if !isZeroMatrix(strokeMat) && !isIdentityMatrix(strokeMat) {
		sm := pdfMatrixToGFX(strokeMat)
		if isUniformGFXMatrix(sm) {
			scale := sm.MaxScale()
			if style.Width > 0 {
				style.Width *= scale
			} else {
				style.Hairline = true
			}
			if len(style.Dashes) > 0 {
				scaled := make([]float64, len(style.Dashes))
				for i, d := range style.Dashes {
					scaled[i] = d * scale
				}
				style.Dashes = scaled
				style.DashOffset *= scale
			}
		} else {
			if style.Width <= 0 {
				style.Width = 0.5 / max(1e-3, sm.MaxScale())
			}
			style.PenMatrix = sm
		}
	} else if style.Width <= 0 {
		style.Hairline = true
	}
	if paint.Shading != nil {
		expanded, err := gfxgo.StrokePath(path, style)
		if err != nil || expanded.Empty() {
			return nil
		}
		return b.fillPathWithPaint(expanded, gfxgo.FillNonZero, paint)
	}
	gp, ok, err := b.buildGFXPaint(paint)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if b.pushPaintBoundsClip(paint) {
		defer b.rec.PopClip()
	}
	b.rec.Stroke(path, style, gp)
	return nil
}

// buildGFXPaint 将PDF Paint转换为对应的gfxgo.Paint着色器
// 入参: p PDF着色器
// 返回: gfxgo.Paint GFXGo着色器, bool 是否有效可见, error 构造错误
func (b *sceneBuilder) buildGFXPaint(p Paint) (gfxgo.Paint, bool, error) {
	if p.None {
		return gfxgo.Paint{}, false, nil
	}
	alpha := clampUnit(p.Alpha)
	if alpha <= 0 {
		return gfxgo.Paint{}, false, nil
	}
	if p.Axial != nil {
		b.type3CacheAbort = true
		return b.buildAxialPaint(p.Axial, alpha), true, nil
	}
	if p.Radial != nil {
		b.type3CacheAbort = true
		return b.buildRadialPaint(p.Radial, alpha), true, nil
	}
	if p.Function != nil {
		b.type3CacheAbort = true
		return b.buildFunctionPaint(p.Function, alpha), true, nil
	}
	if p.Mesh != nil {
		b.type3CacheAbort = true
		return b.buildMeshPaint(p.Mesh, alpha), true, nil
	}
	if p.Tiling != nil {
		b.type3CacheAbort = true
		return b.buildTilingPaint(p, alpha)
	}
	return gfxgo.Solid(pdfRGBAColor(p.RGB, alpha)), true, nil
}

// buildAxialPaint 构造PDF Type2轴向线性渐变着色器
// 入参: g 轴向渐变, alpha 不透明度
// 返回: gfxgo.Paint 着色器
func (b *sceneBuilder) buildAxialPaint(g *AxialGradient, alpha float64) gfxgo.Paint {
	spec := &gfxgo.GradientSpec{
		Start:       gfxgo.Pt(g.Start.X, g.Start.Y),
		End:         gfxgo.Pt(g.End.X, g.End.Y),
		ExtendStart: g.Extend[0],
		ExtendEnd:   g.Extend[1],
		Spread:      gfxgo.SpreadPad,
		Matrix:      gfxgo.Identity(),
	}
	if !isZeroMatrix(g.Matrix) {
		spec.Matrix = pdfMatrixToGFX(g.Matrix)
	}
	if g.Background != nil && g.Space != nil {
		if rgb, err := g.Space.SRGB(g.Background[:g.Space.Components()], g.Intent); err == nil {
			c := pdfRGBAColor(rgb, alpha)
			spec.Background = &c
		}
	}
	if len(g.Stops) > 0 && g.function == nil && (g.Space == nil || g.Space.SRGBEquivalent()) {
		spec.Stops = make([]gfxgo.ColorStop, len(g.Stops))
		for i, st := range g.Stops {
			spec.Stops[i] = gfxgo.ColorStop{
				Offset: st.Position,
				Color:  pdfRGBAColor(st.RGB, alpha),
			}
		}
	} else {
		spec.Sample = func(t float64) gfxgo.Color {
			rgb, err := g.ColorAt(t)
			if err != nil {
				return gfxgo.Transparent
			}
			return pdfRGBAColor(rgb, alpha)
		}
	}
	return gfxgo.Paint{Kind: gfxgo.PaintLinear, Gradient: spec}
}

// buildRadialPaint 构造PDF Type3双圆径向渐变着色器
// 入参: g 径向渐变, alpha 不透明度
// 返回: gfxgo.Paint 着色器
func (b *sceneBuilder) buildRadialPaint(g *RadialGradient, alpha float64) gfxgo.Paint {
	spec := &gfxgo.GradientSpec{
		Start:       gfxgo.Pt(g.Start.X, g.Start.Y),
		R0:          g.StartRadius,
		End:         gfxgo.Pt(g.End.X, g.End.Y),
		R1:          g.EndRadius,
		ExtendStart: g.Extend[0],
		ExtendEnd:   g.Extend[1],
		Spread:      gfxgo.SpreadPad,
		Matrix:      gfxgo.Identity(),
	}
	if !isZeroMatrix(g.Matrix) {
		spec.Matrix = pdfMatrixToGFX(g.Matrix)
	}
	if g.Background != nil && g.Space != nil {
		if rgb, err := g.Space.SRGB(g.Background[:g.Space.Components()], g.Intent); err == nil {
			c := pdfRGBAColor(rgb, alpha)
			spec.Background = &c
		}
	}
	if len(g.Stops) > 0 && g.function == nil && (g.Space == nil || g.Space.SRGBEquivalent()) {
		spec.Stops = make([]gfxgo.ColorStop, len(g.Stops))
		for i, st := range g.Stops {
			spec.Stops[i] = gfxgo.ColorStop{
				Offset: st.Position,
				Color:  pdfRGBAColor(st.RGB, alpha),
			}
		}
	} else {
		spec.Sample = func(t float64) gfxgo.Color {
			rgb, err := g.ColorAt(t)
			if err != nil {
				return gfxgo.Transparent
			}
			return pdfRGBAColor(rgb, alpha)
		}
	}
	return gfxgo.Paint{Kind: gfxgo.PaintRadial, Gradient: spec}
}

// buildFunctionPaint 构造PDF Type1二维函数着色器
// 入参: g 函数渐变, alpha 不透明度
// 返回: gfxgo.Paint 可编程着色器
func (b *sceneBuilder) buildFunctionPaint(g *FunctionGradient, alpha float64) gfxgo.Paint {
	mat := gfxgo.Identity()
	if !isZeroMatrix(g.Matrix) {
		mat = pdfMatrixToGFX(g.Matrix)
	}
	var bg *gfxgo.Color
	if g.Background != nil && g.Space != nil {
		if rgb, err := g.Space.SRGB(g.Background[:g.Space.Components()], g.Intent); err == nil {
			c := pdfRGBAColor(rgb, alpha)
			bg = &c
		}
	}
	return gfxgo.ShaderPaint(func(pt gfxgo.Point) gfxgo.Color {
		rgb, err := g.ColorAt(Point{X: pt.X, Y: pt.Y})
		if err != nil {
			if bg != nil {
				return *bg
			}
			return gfxgo.Transparent
		}
		return pdfRGBAColor(rgb, alpha)
	}, mat)
}

// buildMeshPaint 构造PDF Type4-7高洛德三角与双三次Coons/张量积网格着色器
// 入参: g 网格渐变, alpha 不透明度
// 返回: gfxgo.Paint 网格着色器
func (b *sceneBuilder) buildMeshPaint(g *MeshGradient, alpha float64) gfxgo.Paint {
	spec := &gfxgo.MeshSpec{
		Matrix: gfxgo.Identity(),
	}
	if !isZeroMatrix(g.Matrix) {
		spec.Matrix = pdfMatrixToGFX(g.Matrix)
	}
	if g.Background != nil && g.Space != nil {
		if rgb, err := g.Space.SRGB(g.Background[:g.Space.Components()], g.Intent); err == nil {
			c := pdfRGBAColor(rgb, alpha)
			spec.Background = &c
		}
	}
	useFunc := g.UsesFunction()
	evalColor := func(vals []float64) gfxgo.Color {
		if g.Space == nil {
			return gfxgo.Transparent
		}
		rgb, err := g.Space.SRGB(vals, g.Intent)
		if err != nil {
			return gfxgo.Transparent
		}
		return pdfRGBAColor(rgb, alpha)
	}
	for _, p := range g.Patches {
		var mp gfxgo.MeshPatch
		for u := 0; u < 4; u++ {
			for v := 0; v < 4; v++ {
				mp.Points[u][v] = gfxgo.Pt(p.Points[u][v].X, p.Points[u][v].Y)
			}
		}
		if !useFunc {
			mp.Colors[0][0] = evalColor(p.Colors[0])
			mp.Colors[0][1] = evalColor(p.Colors[1])
			mp.Colors[1][1] = evalColor(p.Colors[2])
			mp.Colors[1][0] = evalColor(p.Colors[3])
		}
		spec.Patches = append(spec.Patches, mp)
	}
	for _, tr := range g.Triangles {
		mt := gfxgo.MeshTriangle{
			A: gfxgo.MeshVertex{Pos: gfxgo.Pt(tr.Points[0].X, tr.Points[0].Y)},
			B: gfxgo.MeshVertex{Pos: gfxgo.Pt(tr.Points[1].X, tr.Points[1].Y)},
			C: gfxgo.MeshVertex{Pos: gfxgo.Pt(tr.Points[2].X, tr.Points[2].Y)},
		}
		if !useFunc {
			mt.A.Color = evalColor(tr.Colors[0])
			mt.B.Color = evalColor(tr.Colors[1])
			mt.C.Color = evalColor(tr.Colors[2])
		}
		spec.Triangles = append(spec.Triangles, mt)
	}
	if useFunc {
		patchCount := len(g.Patches)
		spaceComps := 0
		if g.Space != nil {
			spaceComps = g.Space.Components()
		}
		funcComps := 0
		if g.function != nil {
			funcComps = len(g.function.parts)
		}
		var samplerPool sync.Pool
		useSamplerPool := g.function != nil && funcComps > 16
		if useSamplerPool {
			samplerPool.New = func() any {
				return g.NewSampler()
			}
		}
		evalSample := func(idx int, u, v float64) gfxgo.Color {
			if g.Space == nil {
				return gfxgo.Transparent
			}
			var vals [4]float64
			var err error
			if useSamplerPool {
				sampler := samplerPool.Get().(*MeshSampler)
				vals, err = sampler.ValuesAt(idx, u, v)
				samplerPool.Put(sampler)
			} else if g.function != nil {
				var weights [4]float64
				var colors [4][]float64
				weights, colors, err = g.sourceColorsAt(idx, u, v)
				if err == nil {
					var x float64
					x, err = meshFunctionInput(weights, colors)
					if err == nil {
						if g.function.scalar != nil {
							var sv [4]float64
							sv, err = g.function.scalar.evaluate(x)
							if err == nil {
								vals, err = g.colorValues(sv[:funcComps])
							}
						} else {
							var buf [16]float64
							in := buf[:funcComps]
							if err = g.function.calculate(x, in); err == nil {
								vals, err = g.colorValues(in)
							}
						}
					}
				}
			} else {
				var weights [4]float64
				var colors [4][]float64
				weights, colors, err = g.sourceColorsAt(idx, u, v)
				if err == nil {
					if n := len(colors[0]); n <= 16 {
						var buf [16]float64
						in := buf[:n]
						meshInterpolate(weights, colors, in)
						vals, err = g.colorValues(in)
					} else {
						vals, err = g.ValuesAt(idx, u, v)
					}
				}
			}
			if err != nil {
				return gfxgo.Transparent
			}
			return evalColor(vals[:spaceComps])
		}
		if patchCount > 0 {
			spec.SamplePatch = func(patchIdx int, u, v float64) gfxgo.Color {
				return evalSample(patchIdx, u, v)
			}
		}
		if len(g.Triangles) > 0 {
			spec.SampleTriangle = func(triIdx int, u, v float64) gfxgo.Color {
				return evalSample(patchCount+triIdx, u, v)
			}
		}
	}
	return gfxgo.Paint{Kind: gfxgo.PaintMesh, Mesh: spec}
}

// buildTilingPaint 将PDF平铺图案录制为gfxgo.PatternPaint，按规范键复用已录制Scene以命中底层patCache
// 入参: p 含Tiling的着色器, alpha 不透明度
// 返回: gfxgo.Paint 底纹着色器, bool 是否有效, error 录制错误
func (b *sceneBuilder) buildTilingPaint(p Paint, alpha float64) (gfxgo.Paint, bool, error) {
	if b.patternDepth >= 8 {
		return gfxgo.Paint{}, false, nil
	}
	tp := p.Tiling
	xStep := math.Abs(tp.XStep)
	yStep := math.Abs(tp.YStep)
	if xStep <= 0 || yStep <= 0 {
		return gfxgo.Paint{}, false, nil
	}
	bbox := normalizeRect(tp.BBox)
	if bbox.XMax <= bbox.XMin || bbox.YMax <= bbox.YMin {
		return gfxgo.Paint{}, false, nil
	}
	mat := gfxgo.Identity()
	if !isZeroMatrix(tp.Matrix) {
		mat = pdfMatrixToGFX(tp.Matrix)
	}
	tpPaint := tp.initial.readPaint()
	tpExtra := tp.initial.readExtra()
	canCache := tp.stream != nil && tpExtra.transfer == nil && tpExtra.softMask == nil && len(tpExtra.dash) == 0 && tp.initial.lineWidth == 1 && tp.initial.lineCap == 0 && tp.initial.lineJoin == 0 && tpExtra.miterLimit == 10 && tpPaint.fillSpace == "DeviceGray" && tpPaint.strokeSpace == "DeviceGray" && tpPaint.fill.RGB == ([3]float64{}) && tpPaint.stroke.RGB == ([3]float64{})
	var key tilingSceneKey
	if canCache {
		key = tilingSceneKey{
			stream:       tp.stream,
			paintType:    tp.PaintType,
			bbox:         bbox,
			alpha:        alpha,
			intent:       tpExtra.renderingIntent,
			blending:     tp.blendingSpace,
			pageResPtr:   dictPtrValue(tp.pageResources),
			renderScale:  b.renderScale,
			patternDepth: b.patternDepth,
		}
		if tp.PaintType == 2 {
			key.rgb = p.RGB
			key.none = p.None
		}
		if cached := b.cache.tilingScenes[key]; cached != nil {
			return gfxgo.PatternPaint(gfxgo.PatternSpec{
				Scene:  cached,
				Bounds: rectToGFX(bbox),
				XStep:  xStep,
				YStep:  yStep,
				Matrix: mat,
				Filter: gfxgo.FilterAuto,
			}), true, nil
		}
	}
	rec := gfxgo.NewRecorder()
	var clipPB gfxgo.PathBuilder
	clipPB.AddRect(rectToGFX(bbox))
	rec.PushClip(clipPB.Build(), gfxgo.FillNonZero)
	if alpha < 1 {
		op := float32(alpha)
		rec.PushLayer(gfxgo.LayerSpec{Opacity: &op, Isolated: true})
	}
	sub := b.forkSubBuilder(rec)
	sub.pageBox = bbox
	sub.patternDepth = b.patternDepth + 1
	base := p
	base.Tiling = nil
	base.Alpha = 1
	if err := tp.Walk(b.ctx, base, sub.visitor()); err != nil {
		return gfxgo.Paint{}, false, err
	}
	sub.resetTransientLayers()
	if alpha < 1 {
		rec.PopLayer()
	}
	rec.PopClip()
	scene := rec.Finish()
	if canCache && len(b.cache.tilingScenes) < 512 {
		if b.cache.tilingScenes == nil {
			b.cache.tilingScenes = make(map[tilingSceneKey]*gfxgo.Scene)
		}
		b.cache.tilingScenes[key] = scene
	}
	return gfxgo.PatternPaint(gfxgo.PatternSpec{
		Scene:  scene,
		Bounds: rectToGFX(bbox),
		XStep:  xStep,
		YStep:  yStep,
		Matrix: mat,
		Filter: gfxgo.FilterAuto,
	}), true, nil
}

// buildSoftMask 将PDF SoftMask内容流录制并通过指针与规范键双级缓存为不可变gfxgo.SoftMask
// 入参: sm PDF软遮罩
// 返回: *gfxgo.SoftMask GFXGo软遮罩, error 录制错误
func (b *sceneBuilder) buildSoftMask(sm *SoftMask) (*gfxgo.SoftMask, error) {
	if cached, ok := b.cache.softMasks[sm]; ok {
		return cached, nil
	}
	mode := gfxgo.MaskAlpha
	backdrop := gfxgo.Transparent
	if sm.Subtype == "Luminosity" {
		mode = gfxgo.MaskLuminosityBT601
		if len(sm.Backdrop) > 0 && sm.ColorSpace != nil {
			if rgb, err := sm.ColorSpace.SRGB(sm.Backdrop, ""); err == nil {
				backdrop = pdfRGBAColor(rgb, 1)
			}
		} else if len(sm.Backdrop) == 1 {
			g := float32(clampUnit(sm.Backdrop[0]))
			backdrop = gfxgo.Color{R: g, G: g, B: g, A: 1}
		} else if len(sm.Backdrop) >= 3 {
			backdrop = pdfRGBAColor([3]float64{sm.Backdrop[0], sm.Backdrop[1], sm.Backdrop[2]}, 1)
		}
	}
	canKeyCache := sm.stream != nil && len(sm.interpreter.formStreams) == 0
	var key softMaskSceneKey
	if canKeyCache {
		key = softMaskSceneKey{
			stream:        sm.stream,
			subtype:       sm.Subtype,
			matrix:        sm.interpreter.state.matrix,
			bounds:        sm.interpreter.bounds,
			pageBox:       b.pageBox,
			backdrop:      backdrop,
			transfer:      sm.transfer,
			blendingSpace: sm.interpreter.blendingSpace,
			pageResPtr:    dictPtrValue(sm.interpreter.pageResources),
			softMaskDepth: b.softMaskDepth,
			renderScale:   b.renderScale,
		}
		if cached := b.cache.softMaskByKey[key]; cached != nil {
			if b.cache.softMasks == nil {
				b.cache.softMasks = make(map[*SoftMask]*gfxgo.SoftMask)
			}
			b.cache.softMasks[sm] = cached
			return cached, nil
		}
	}
	rec := gfxgo.NewRecorder()
	sub := b.forkSubBuilder(rec)
	sub.softMaskDepth = b.softMaskDepth + 1
	if err := sm.Walk(b.ctx, sub.visitor()); err != nil {
		return nil, err
	}
	sub.resetTransientLayers()
	var tf func(float32) float32
	if sm.transfer != nil {
		tf = func(v float32) float32 {
			out, err := sm.Transfer(float64(v))
			if err != nil {
				return v
			}
			return float32(out)
		}
	}
	built := &gfxgo.SoftMask{
		Scene:    rec.Finish(),
		Bounds:   rectToGFX(b.pageBox),
		Matrix:   gfxgo.Identity(),
		Mode:     mode,
		Backdrop: backdrop,
		Transfer: tf,
	}
	if b.cache.softMasks == nil {
		b.cache.softMasks = make(map[*SoftMask]*gfxgo.SoftMask)
	}
	b.cache.softMasks[sm] = built
	if canKeyCache && len(b.cache.softMaskByKey) < 256 {
		if b.cache.softMaskByKey == nil {
			b.cache.softMaskByKey = make(map[softMaskSceneKey]*gfxgo.SoftMask)
		}
		b.cache.softMaskByKey[key] = built
	}
	return built, nil
}

// imageRequestSize 根据图像绘制矩阵、视口倍率与资源上限估算目标解码像素尺寸；视口倍率非正时保留原始分辨率并仅受内存安全面积约束
// 入参: img PDF图像对象, mat 图像变换矩阵, maskW 遮罩声明宽度, maskH 遮罩声明高度
// 返回: image.Point 目标像素尺寸，零值表示保留原始分辨率
func (b *sceneBuilder) imageRequestSize(img *Image, mat Matrix, maskW, maskH int) image.Point {
	srcW, srcH := img.Width, img.Height
	if maskW > 0 && maskH > 0 {
		srcW = max(srcW, maskW)
		srcH = max(srcH, maskH)
	}
	if srcW <= 0 || srcH <= 0 {
		return image.Point{}
	}
	maxPixels := renderImageMaxPixels(b.limits)
	reqW, reqH := srcW, srcH
	if b.renderScale > 0 {
		dstW := math.Hypot(mat[0], mat[1]) * b.renderScale * 2.0
		dstH := math.Hypot(mat[2], mat[3]) * b.renderScale * 2.0
		if math.IsNaN(dstW) || math.IsInf(dstW, 0) || math.IsNaN(dstH) || math.IsInf(dstH, 0) || dstW <= 0 || dstH <= 0 {
			if maxPixels <= 0 || int64(srcW) <= maxPixels/int64(srcH) {
				return image.Point{}
			}
		} else {
			ratio := max(dstW/float64(srcW), dstH/float64(srcH))
			if ratio < 1.0 {
				reqW = min(max(2, int(math.Ceil(float64(srcW)*ratio))), srcW)
				reqH = min(max(2, int(math.Ceil(float64(srcH)*ratio))), srcH)
			}
		}
	}
	clamped := false
	if maxPixels > 0 && int64(reqW) > maxPixels/int64(reqH) {
		shrink := math.Sqrt(float64(maxPixels) / (float64(reqW) * float64(reqH)))
		reqW = min(max(2, int(math.Floor(float64(reqW)*shrink))), srcW)
		reqH = min(max(2, int(math.Floor(float64(reqH)*shrink))), srcH)
		for int64(reqW) > maxPixels/int64(reqH) && (reqW > 2 || reqH > 2) {
			if reqW >= reqH && reqW > 2 {
				reqW--
			} else if reqH > 2 {
				reqH--
			}
		}
		clamped = true
	}
	if reqW >= srcW && reqH >= srcH {
		return image.Point{}
	}
	if !clamped {
		alignedW := min(((reqW+63)/64)*64, srcW)
		alignedH := min(((reqH+63)/64)*64, srcH)
		if maxPixels <= 0 || int64(alignedW) <= maxPixels/int64(alignedH) {
			reqW, reqH = alignedW, alignedH
		}
	}
	if reqW >= srcW && reqH >= srcH {
		return image.Point{}
	}
	return image.Pt(reqW, reqH)
}

// decodeImageSurface 按目标尺寸分级解码并跨页复用PDF图像或模板遮罩为gfxgo.Surface
// 入参: img PDF图像对象, maskStream 关联遮罩流, reqSize 目标解码尺寸（零值表示原尺寸）, conv 色彩转换黑版与底色去除函数
// 返回: *cachedImageSurface 像素表面缓存, error 解码错误
func (b *sceneBuilder) decodeImageSurface(img *Image, maskStream *Stream, reqSize image.Point, conv ColorConversion) (*cachedImageSurface, error) {
	var key imageSurfaceKey
	if img.Stream != nil {
		key = imageSurfaceKey{
			stream:         img.Stream,
			maskStream:     maskStream,
			reqW:           reqSize.X,
			reqH:           reqSize.Y,
			intent:         normalizeRenderingIntent(img.Intent),
			colorSpaceHash: imageColorSpaceHash(img.ColorSpace, img.effectiveColorSpace, img.ImageMask),
			bgFunc:         conv.BlackGeneration,
			ucrFunc:        conv.UndercolorRemoval,
		}
		if cached, ok := b.cache.images[key]; ok {
			return cached, nil
		}
	}
	decodeLocal := func() (*cachedImageSurface, *gfxgo.Surface, error) {
		var decoded image.Image
		var leasedSurf *gfxgo.Surface
		var surfDirect bool
		var err error
		if img.ImageMask {
			if reqSize.X > 0 && reqSize.Y > 0 {
				decoded, err = img.DecodeImageSizeContext(b.ctx, reqSize)
			} else {
				decoded, err = img.DecodeImageContext(b.ctx)
			}
		} else {
			decoded, leasedSurf, surfDirect, err = img.decodeImageForRenderOwned(b.ctx, reqSize)
		}
		if err != nil {
			return nil, nil, err
		}
		if decoded == nil || decoded.Bounds().Empty() {
			if leasedSurf != nil {
				leasedSurf.Release()
			}
			return nil, nil, nil
		}
		res := &cachedImageSurface{}
		var ownedSurf *gfxgo.Surface
		if img.ImageMask {
			maskSurf, serr := imageToAlphaMaskContext(b.ctx, decoded)
			if serr != nil {
				return nil, nil, serr
			}
			res.mask = maskSurf
		} else {
			surf, owned, serr := resolveDecodedImageSurface(b.ctx, decoded, leasedSurf, surfDirect)
			if serr != nil {
				return nil, nil, serr
			}
			res.surf = surf
			ownedSurf = owned
		}
		return res, ownedSurf, nil
	}
	var res *cachedImageSurface
	var err error
	if img.Stream != nil && b.sharedCache != nil && b.warn == nil {
		var ownedSurf *gfxgo.Surface
		var shared bool
		res, shared, err = b.sharedCache.getOrLoadImage(b.ctx, key, func() (*cachedImageSurface, bool, error) {
			built, owned, derr := decodeLocal()
			if derr != nil || built == nil {
				return built, false, derr
			}
			ownedSurf = owned
			return built, true, nil
		})
		if err != nil {
			return nil, err
		}
		if !shared && ownedSurf != nil {
			b.cache.ownedSurfs = append(b.cache.ownedSurfs, ownedSurf)
		}
	} else {
		var ownedSurf *gfxgo.Surface
		res, ownedSurf, err = decodeLocal()
		if err != nil {
			return nil, err
		}
		if ownedSurf != nil {
			b.cache.ownedSurfs = append(b.cache.ownedSurfs, ownedSurf)
		}
	}
	if res == nil {
		return nil, nil
	}
	if img.Stream != nil {
		if b.cache.images == nil {
			b.cache.images = make(map[imageSurfaceKey]*cachedImageSurface)
		}
		b.cache.images[key] = res
	}
	return res, nil
}

// FilterMargin 返回零邻域半径，允许GFXGo在多核瓦片并发中直接执行传递函数点滤镜
// 返回: int 邻域边距
func (*pdfTransferFilter) FilterMargin() int {
	return 0
}

// Apply 对图层表面应用共享预计算256×3查找表的传递函数
// 入参: ctx 取消上下文, src 源表面
// 返回: *gfxgo.Surface 变换后的像素表面, error 执行错误
func (f *pdfTransferFilter) Apply(ctx context.Context, src *gfxgo.Surface) (*gfxgo.Surface, error) {
	lut := f.transfer.rgbLUT()
	dst, err := gfxgo.NewSurface(src.Width, src.Height, gfxgo.PixelRGBA8Premul, src.Space)
	if err != nil {
		return nil, err
	}
	if src.Format == gfxgo.PixelRGBA8Premul {
		for y := 0; y < src.Height; y++ {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			sRow := src.Data[y*src.Stride:]
			dRow := dst.Data[y*dst.Stride:]
			for x := 0; x < src.Width; x++ {
				off := x * 4
				a := uint32(sRow[off+3])
				if a == 0 {
					continue
				}
				if a == 255 {
					dRow[off] = lut.r[sRow[off]]
					dRow[off+1] = lut.g[sRow[off+1]]
					dRow[off+2] = lut.b[sRow[off+2]]
					dRow[off+3] = 255
					continue
				}
				ur := min(255, int((uint32(sRow[off])*255+a/2)/a))
				ug := min(255, int((uint32(sRow[off+1])*255+a/2)/a))
				ub := min(255, int((uint32(sRow[off+2])*255+a/2)/a))
				dRow[off] = uint8((uint32(lut.r[ur])*a + 127) / 255)
				dRow[off+1] = uint8((uint32(lut.g[ug])*a + 127) / 255)
				dRow[off+2] = uint8((uint32(lut.b[ub])*a + 127) / 255)
				dRow[off+3] = uint8(a)
			}
		}
		return dst, nil
	}
	for y := 0; y < src.Height; y++ {
		if y&31 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		for x := 0; x < src.Width; x++ {
			c := src.PixelPremulAt(x, y)
			if c.A <= 0 {
				continue
			}
			invA := 1 / c.A
			ur := uint8(math.Round(clampUnit(float64(c.R*invA)) * 255))
			ug := uint8(math.Round(clampUnit(float64(c.G*invA)) * 255))
			ub := uint8(math.Round(clampUnit(float64(c.B*invA)) * 255))
			dst.SetPixelPremul(x, y, gfxgo.Color{
				R: float32(lut.r[ur]) / 255 * c.A,
				G: float32(lut.g[ug]) / 255 * c.A,
				B: float32(lut.b[ub]) / 255 * c.A,
				A: c.A,
			})
		}
	}
	return dst, nil
}
