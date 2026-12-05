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
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"sync"

	"github.com/xiaoqidun/gfxgo"
	baseimage "github.com/xiaoqidun/pdfgo/internal/base/image"
)

// PageBox 定义渲染采用的PDF页面裁切边界框类型
type PageBox uint8

// 页面边界框类型枚举
const (
	BoxCrop PageBox = iota
	BoxMedia
	BoxBleed
	BoxTrim
	BoxArt
)

// RenderOptions 配置PDF页面光栅化渲染参数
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

// SVGOptions 配置PDF页面矢量SVG导出参数
type SVGOptions struct {
	Box             PageBox
	Background      *color.RGBA
	Annotations     *bool
	Precision       int
	FallbackDPI     float64
	Fonts           FontOptions
	OptionalContent func(Object) (bool, error)
	Warning         func(Diagnostic)
}

// Renderer 提供复用页面索引与三级字体缓存的PDF多页渲染器
type Renderer struct {
	reader *Reader
	opts   RenderOptions
	fonts  *fontRegistry
	mu     sync.Mutex
	pages  []*Page
	loaded bool
}

// NewRenderer 基于已打开的PDF阅读器构造可复用多页渲染器
// 入参: reader PDF阅读器, opts 默认渲染选项
// 返回: *Renderer 渲染器, error 参数错误
func NewRenderer(reader *Reader, opts RenderOptions) (*Renderer, error) {
	if reader == nil {
		return nil, fmt.Errorf("nil PDF reader")
	}
	if reader.isClosed() {
		return nil, os.ErrClosed
	}
	return &Renderer{
		reader: reader,
		opts:   opts,
		fonts:  newFontRegistry(opts.Fonts),
	}, nil
}

// loadPages 按需缓存文档全部页面元数据
// 入参: ctx 取消上下文
// 返回: error 读取或取消错误
func (r *Renderer) loadPages(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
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

// PageCount 返回文档总页数
// 入参: ctx 取消上下文
// 返回: int 页数, error 错误信息
func (r *Renderer) PageCount(ctx context.Context) (int, error) {
	if r == nil {
		return 0, fmt.Errorf("nil renderer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := r.loadPages(ctx); err != nil {
		return 0, err
	}
	return len(r.pages), nil
}

// Page 按零起始索引获取页面对象
// 入参: ctx 取消上下文, index 零起始页码
// 返回: *Page 页面对象, error 越界或读取错误
func (r *Renderer) Page(ctx context.Context, index int) (*Page, error) {
	if r == nil {
		return nil, fmt.Errorf("nil renderer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := r.loadPages(ctx); err != nil {
		return nil, err
	}
	if index < 0 || index >= len(r.pages) {
		return nil, fmt.Errorf("page index %d out of range [0,%d)", index, len(r.pages))
	}
	return r.pages[index], nil
}

// RenderPage 渲染指定零起始页码为*image.RGBA图像
// 入参: ctx 取消上下文, index 零起始页码
// 返回: *image.RGBA 渲染图像, error 渲染错误
func (r *Renderer) RenderPage(ctx context.Context, index int) (*image.RGBA, error) {
	page, err := r.Page(ctx, index)
	if err != nil {
		return nil, err
	}
	return r.reader.renderPageImageWithFonts(ctx, page, r.opts, r.fonts)
}

// RenderPagePNG 将指定页码渲染并编码为PNG写入输出流
// 入参: ctx 取消上下文, index 零起始页码, w 目标输出流
// 返回: error 渲染或编码错误
func (r *Renderer) RenderPagePNG(ctx context.Context, index int, w io.Writer) error {
	img, err := r.RenderPage(ctx, index)
	if err != nil {
		return err
	}
	return png.Encode(w, img)
}

// RenderPageJPEG 将指定页码渲染并编码为JPEG写入输出流
// 入参: ctx 取消上下文, index 零起始页码, w 目标输出流, quality JPEG压缩质量(1-100, <=0默认90)
// 返回: error 渲染或编码错误
func (r *Renderer) RenderPageJPEG(ctx context.Context, index int, w io.Writer, quality int) error {
	img, err := r.RenderPage(ctx, index)
	if err != nil {
		return err
	}
	if quality <= 0 {
		quality = 90
	}
	return jpeg.Encode(w, img, &jpeg.Options{Quality: quality})
}

// RenderPageSVG 将指定页码导出为矢量SVG写入输出流
// 入参: ctx 取消上下文, index 零起始页码, w 目标输出流, opts SVG导出选项
// 返回: error 导出或写入错误
func (r *Renderer) RenderPageSVG(ctx context.Context, index int, w io.Writer, opts SVGOptions) error {
	page, err := r.Page(ctx, index)
	if err != nil {
		return err
	}
	fonts := r.fonts
	if len(opts.Fonts.Dirs) > 0 || len(opts.Fonts.FS) > 0 || opts.Fonts.Lookup != nil || opts.Fonts.DisableSystem != r.opts.Fonts.DisableSystem {
		fonts = newFontRegistry(opts.Fonts)
	}
	return r.reader.renderPageSVGWithFonts(ctx, page, w, opts, fonts)
}

// RenderPageImage 将单页渲染为*image.RGBA像素图像
// 入参: ctx 取消上下文, page 目标页面, opts 渲染选项
// 返回: *image.RGBA 渲染图像, error 渲染错误
func (r *Reader) RenderPageImage(ctx context.Context, page *Page, opts RenderOptions) (*image.RGBA, error) {
	return r.renderPageImageWithFonts(ctx, page, opts, newFontRegistry(opts.Fonts))
}

// RenderPagePNG 将单页渲染为PNG图像写入输出流
// 入参: ctx 取消上下文, page 目标页面, w 输出流, opts 渲染选项
// 返回: error 渲染或写入错误
func (r *Reader) RenderPagePNG(ctx context.Context, page *Page, w io.Writer, opts RenderOptions) error {
	img, err := r.RenderPageImage(ctx, page, opts)
	if err != nil {
		return err
	}
	return png.Encode(w, img)
}

// RenderPageJPEG 将单页渲染为JPEG图像写入输出流
// 入参: ctx 取消上下文, page 目标页面, w 输出流, quality 压缩质量(1-100, <=0默认90), opts 渲染选项
// 返回: error 渲染或写入错误
func (r *Reader) RenderPageJPEG(ctx context.Context, page *Page, w io.Writer, quality int, opts RenderOptions) error {
	img, err := r.RenderPageImage(ctx, page, opts)
	if err != nil {
		return err
	}
	if quality <= 0 {
		quality = 90
	}
	return jpeg.Encode(w, img, &jpeg.Options{Quality: quality})
}

// RenderPageSVG 将单页渲染为矢量SVG写入输出流
// 入参: ctx 取消上下文, page 目标页面, w 输出流, opts SVG选项
// 返回: error 渲染或写入错误
func (r *Reader) RenderPageSVG(ctx context.Context, page *Page, w io.Writer, opts SVGOptions) error {
	return r.renderPageSVGWithFonts(ctx, page, w, opts, newFontRegistry(opts.Fonts))
}

// renderPageImageWithFonts 复用字体注册表将页面光栅化为RGBA图像
// 入参: ctx 取消上下文, page 页面, opts 渲染选项, fonts 字体注册表
// 返回: *image.RGBA 像素图像, error 渲染错误
func (r *Reader) renderPageImageWithFonts(ctx context.Context, page *Page, opts RenderOptions, fonts *fontRegistry) (*image.RGBA, error) {
	if r == nil || page == nil {
		return nil, fmt.Errorf("nil reader or page")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	box := r.resolvePageBox(page, opts.Box)
	scale := opts.Scale
	if scale <= 0 {
		dpi := opts.DPI
		if dpi <= 0 {
			dpi = 72
		}
		userUnit := page.UserUnit
		if userUnit <= 0 {
			userUnit = 1
		}
		scale = (dpi / 72.0) * userUnit
	}
	xf, widthF, heightF := pageViewportTransform(box, page.Rotation, scale)
	pxW := int(math.Ceil(widthF))
	pxH := int(math.Ceil(heightF))
	if pxW <= 0 || pxH <= 0 {
		return nil, fmt.Errorf("empty page dimensions")
	}
	renderAnnots := true
	if opts.Annotations != nil {
		renderAnnots = *opts.Annotations
	}
	scene, err := r.buildPageScene(ctx, page, box, renderAnnots, false, fonts, opts.OptionalContent, opts.Warning)
	if err != nil {
		return nil, err
	}
	bg := gfxgo.White
	if opts.Background != nil {
		bg = gfxgo.RGBA8(opts.Background.R, opts.Background.G, opts.Background.B, opts.Background.A)
	}
	limits := opts.Limits
	if limits == (gfxgo.Limits{}) {
		limits = gfxgo.DefaultLimits()
	}
	return gfxgo.RenderImage(ctx, scene, pxW, pxH, gfxgo.RenderOptions{
		Transform:  xf,
		Region:     opts.Region,
		Background: &bg,
		Workers:    opts.Workers,
		Limits:     limits,
	})
}

// renderPageSVGWithFonts 复用字体注册表将页面导出为矢量SVG
// 入参: ctx 取消上下文, page 页面, w 输出流, opts SVG选项, fonts 字体注册表
// 返回: error 导出错误
func (r *Reader) renderPageSVGWithFonts(ctx context.Context, page *Page, w io.Writer, opts SVGOptions, fonts *fontRegistry) error {
	if r == nil || page == nil || w == nil {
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
	if userUnit <= 0 {
		userUnit = 1
	}
	xf, widthF, heightF := pageViewportTransform(box, page.Rotation, userUnit)
	if widthF <= 0 || heightF <= 0 {
		return fmt.Errorf("empty page dimensions")
	}
	renderAnnots := true
	if opts.Annotations != nil {
		renderAnnots = *opts.Annotations
	}
	scene, err := r.buildPageScene(ctx, page, box, renderAnnots, true, fonts, opts.OptionalContent, opts.Warning)
	if err != nil {
		return err
	}
	bg := gfxgo.White
	if opts.Background != nil {
		bg = gfxgo.RGBA8(opts.Background.R, opts.Background.G, opts.Background.B, opts.Background.A)
	}
	return baseimage.ExportSVG(ctx, scene, w, baseimage.SVGOptions{
		Width:       widthF,
		Height:      heightF,
		Transform:   xf,
		Background:  &bg,
		Precision:   opts.Precision,
		FallbackDPI: opts.FallbackDPI,
	})
}

// resolvePageBox 根据PageBox选项解析有效页面矩形并规范化边界
// 入参: page 页面对象, box 边界框类型
// 返回: Rectangle 规范化页面边界
func (r *Reader) resolvePageBox(page *Page, box PageBox) Rectangle {
	var key Name
	switch box {
	case BoxMedia:
		return normalizeRect(page.MediaBox)
	case BoxBleed:
		key = "BleedBox"
	case BoxTrim:
		key = "TrimBox"
	case BoxArt:
		key = "ArtBox"
	default:
		b := normalizeRect(page.CropBox)
		if b.XMax > b.XMin && b.YMax > b.YMin {
			return b
		}
		return normalizeRect(page.MediaBox)
	}
	if page.Dictionary != nil {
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

// buildPageScene 解释整页内容流与可见批注外观并构建不可变gfxgo.Scene
// 入参: ctx 取消上下文, page 页面, box 页面边界框, renderAnnots 是否绘制批注, recordTags 是否录制语义标签, fonts 字体注册表, oc 可选内容回调, warn 诊断回调
// 返回: *gfxgo.Scene 页面场景, error 构建错误
func (r *Reader) buildPageScene(ctx context.Context, page *Page, box Rectangle, renderAnnots, recordTags bool, fonts *fontRegistry, oc func(Object) (bool, error), warn func(Diagnostic)) (*gfxgo.Scene, error) {
	rec := gfxgo.NewRecorder()
	b := &sceneBuilder{
		ctx:        ctx,
		reader:     r,
		fonts:      fonts,
		rec:        rec,
		pageBox:    box,
		recordTags: recordTags,
		oc:         oc,
		warn:       warn,
		images:     make(map[*Stream]*cachedImageSurface),
	}
	var clipPB gfxgo.PathBuilder
	clipPB.AddRect(rectToGFX(box))
	rec.PushClip(clipPB.Build(), gfxgo.FillNonZero)
	if err := r.WalkPage(ctx, page, b.visitor()); err != nil {
		return nil, err
	}
	b.resetTransientLayers()
	if renderAnnots {
		annots, err := page.AnnotationsContext(ctx)
		if err == nil {
			for _, annot := range annots {
				flags, ferr := r.ReadAnnotationFlags(annot)
				if ferr != nil {
					continue
				}
				if flags&2 != 0 || flags&32 != 0 {
					continue
				}
				if werr := r.WalkAnnotationAppearance(ctx, page, annot, b.visitor()); werr != nil && warn != nil {
					warn(Diagnostic{Message: "annotation appearance skipped: " + werr.Error()})
				}
				b.resetTransientLayers()
			}
		}
	}
	rec.PopClip()
	return rec.Finish(), nil
}

// cachedImageSurface 缓存已解码的普通图像与模板掩码表面
type cachedImageSurface struct {
	surf *gfxgo.Surface
	mask *gfxgo.Surface
}

// sceneBuilder 将PDFGo Visitor图元流增量录制为gfxgo.Scene
type sceneBuilder struct {
	ctx           context.Context
	reader        *Reader
	fonts         *fontRegistry
	rec           *gfxgo.Recorder
	pb            gfxgo.PathBuilder
	pageBox       Rectangle
	recordTags    bool
	oc            func(Object) (bool, error)
	warn          func(Diagnostic)
	images        map[*Stream]*cachedImageSurface
	activeClips   []Path
	knockoutObj   *TextObject
	knockoutOpen  bool
	patternDepth  int
	softMaskDepth int
}

// visitor 返回绑定当前sceneBuilder的PDFGo图元访问器
// 返回: Visitor 访问器
func (b *sceneBuilder) visitor() Visitor {
	return Visitor{
		Path:            b.visitPath,
		Text:            b.visitText,
		Image:           b.visitImage,
		Form:            b.visitForm,
		Group:           b.visitGroup,
		MarkedContent:   b.visitMarkedContent,
		OptionalContent: b.oc,
		Warning:         b.warn,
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
}

// closeKnockout 关闭正在进行的TextObject挖空图层
func (b *sceneBuilder) closeKnockout() {
	if b.knockoutOpen {
		b.rec.PopLayer()
		b.knockoutOpen = false
	}
	b.knockoutObj = nil
}

// syncKnockout 维护同一TextObject下Knockout挖空合成图层的开启与关闭
// 入参: obj 当前文字对象
func (b *sceneBuilder) syncKnockout(obj *TextObject) {
	if obj == nil || !obj.Knockout {
		b.closeKnockout()
		return
	}
	if b.knockoutOpen && b.knockoutObj == obj {
		return
	}
	b.closeKnockout()
	b.rec.PushLayer(gfxgo.LayerSpec{Knockout: true})
	b.knockoutObj = obj
	b.knockoutOpen = true
}

// syncClips 按最长公共前缀增量更新当前裁剪图层栈
// 入参: clips 目标裁剪路径序列
func (b *sceneBuilder) syncClips(clips []Path) {
	common := 0
	limit := min(len(b.activeClips), len(clips))
	for common < limit && pathsEqual(b.activeClips[common], clips[common]) {
		common++
	}
	if common < len(b.activeClips) {
		b.closeKnockout()
		for len(b.activeClips) > common {
			b.rec.PopClip()
			b.activeClips = b.activeClips[:len(b.activeClips)-1]
		}
	}
	for i := common; i < len(clips); i++ {
		gp := b.convertClipPath(clips[i])
		rule := gfxgo.FillNonZero
		if clips[i].EvenOdd {
			rule = gfxgo.FillEvenOdd
		}
		b.rec.PushClip(gp, rule)
		b.activeClips = append(b.activeClips, clips[i])
	}
}

// pathsEqual 快速判定两条PDF裁剪路径是否语义一致，优先命中共享切片指针快路径
// 入参: a 路径A, b 路径B
// 返回: bool 是否一致
func pathsEqual(a, b Path) bool {
	if a.EvenOdd != b.EvenOdd || len(a.Segments) != len(b.Segments) || len(a.Text) != len(b.Text) {
		return false
	}
	sameSegs := len(a.Segments) == 0 || &a.Segments[0] == &b.Segments[0]
	sameText := len(a.Text) == 0 || &a.Text[0] == &b.Text[0]
	if sameSegs && sameText {
		return true
	}
	if !sameText {
		for i := range a.Text {
			if a.Text[i] != b.Text[i] {
				return false
			}
		}
	}
	if !sameSegs {
		for i := range a.Segments {
			sa, sb := a.Segments[i], b.Segments[i]
			if sa.Operator != sb.Operator || len(sa.Points) != len(sb.Points) {
				return false
			}
			if len(sa.Points) > 0 && &sa.Points[0] == &sb.Points[0] {
				continue
			}
			for k := range sa.Points {
				if sa.Points[k] != sb.Points[k] {
					return false
				}
			}
		}
	}
	return true
}

// convertClipPath 将PDF普通路径或文本裁剪转换为gfxgo.Path
// 入参: p PDF裁剪路径
// 返回: gfxgo.Path 矢量裁剪路径
func (b *sceneBuilder) convertClipPath(p Path) gfxgo.Path {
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
		for i, g := range tc.Glyphs {
			if i >= len(tc.Positions) {
				break
			}
			outline, ok := rf.outline(tc.Font, g)
			if !ok {
				continue
			}
			m := textGlyphMatrix(tc.Matrix, tc.Positions[i], tc.Size, tc.HorizontalScale)
			b.pb.AddPath(outline, m)
		}
	}
	return b.pb.Build()
}

// pushStyleEffects 若当前样式包含混合模式、软蒙版或传递函数则开启合成图层
// 入参: st 绘制样式, bounds 图元包围盒
// 返回: bool 是否开启了特效图层, error 软蒙版构建错误
func (b *sceneBuilder) pushStyleEffects(st Style, bounds gfxgo.Rect) (bool, error) {
	blend := mapBlendMode(st.BlendMode)
	var mask *gfxgo.SoftMask
	if st.SoftMask != nil && b.softMaskDepth < 8 {
		var err error
		mask, err = b.buildSoftMask(st.SoftMask)
		if err != nil {
			return false, err
		}
	}
	var filter gfxgo.Filter
	if st.Transfer != nil {
		filter = &pdfTransferFilter{transfer: st.Transfer}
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
	b.syncClips(mark.Style.Clips)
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

// visitText 处理矢量文字与Type3字形绘制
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
	b.syncClips(mark.Style.Clips)
	b.syncKnockout(mark.Object)
	if mark.Font.Subtype == "Type3" {
		opened, err := b.pushStyleEffects(mark.Style, rectToGFX(b.pageBox))
		if err != nil {
			return err
		}
		if opened {
			defer b.rec.PopLayer()
		}
		for i := range mark.Glyphs {
			sub := b.forkSubBuilder(b.rec)
			if err := b.reader.WalkType3Glyph(b.ctx, mark, i, sub.visitor()); err != nil && b.warn != nil {
				b.warn(Diagnostic{Message: "Type3 glyph skipped: " + err.Error()})
			}
			sub.resetTransientLayers()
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
	b.pb.Reset()
	for i, g := range mark.Glyphs {
		if i >= len(mark.Positions) {
			break
		}
		outline, ok := rf.outline(mark.Font, g)
		if !ok {
			continue
		}
		m := textGlyphMatrix(mark.Matrix, mark.Positions[i], mark.Size, mark.HorizontalScale)
		b.pb.AddPath(outline, m)
	}
	gp := b.pb.Build()
	if gp.Empty() {
		return nil
	}
	effBounds := gp.Bounds()
	if doStroke {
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

// visitImage 处理普通图像与模板遮罩(ImageMask)绘制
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
	b.syncClips(mark.Style.Clips)
	cached, err := b.decodeImageSurface(mark.Image)
	if err != nil {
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
	b.rec.Save()
	b.rec.Concat(imgMat)
	defer b.rec.Restore()
	if mark.Image.ImageMask {
		if cached.mask == nil || mark.Style.Fill.None {
			return nil
		}
		gpPaint, handled, err := b.buildGFXPaint(mark.Style.Fill)
		if err != nil {
			return err
		}
		if handled {
			b.rec.DrawMask(cached.mask, dst, gpPaint)
			return nil
		}
		b.rec.DrawMask(cached.mask, dst, gfxgo.Solid(pdfRGBAColor(mark.Style.Fill.RGB, mark.Style.Fill.Alpha)))
		return nil
	}
	if cached.surf == nil {
		return nil
	}
	filter := gfxgo.FilterAuto
	if mark.Image.Interpolate {
		filter = gfxgo.FilterBilinear
	}
	opacity := float32(clampUnit(mark.Style.Fill.Alpha))
	if opacity <= 0 {
		return nil
	}
	b.rec.DrawImage(cached.surf, dst, filter, opacity)
	return nil
}

// visitForm 展开非透明表单XObject
// 入参: mark 表单元信息, walk 子内容流遍历函数
// 返回: error 录制错误
func (b *sceneBuilder) visitForm(mark FormMark, walk func(Visitor) error) error {
	if err := b.ctx.Err(); err != nil {
		return err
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
	b.closeKnockout()
	if mark.OuterClips < len(b.activeClips) {
		for len(b.activeClips) > mark.OuterClips {
			b.rec.PopClip()
			b.activeClips = b.activeClips[:len(b.activeClips)-1]
		}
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

// forkSubBuilder 创建共享资源缓存的子场景录制器（拥有独立裁剪与挖空栈）
// 入参: rec 目标Recorder
// 返回: *sceneBuilder 子构建器
func (b *sceneBuilder) forkSubBuilder(rec *gfxgo.Recorder) *sceneBuilder {
	return &sceneBuilder{
		ctx:           b.ctx,
		reader:        b.reader,
		fonts:         b.fonts,
		rec:           rec,
		pageBox:       b.pageBox,
		recordTags:    b.recordTags,
		oc:            b.oc,
		warn:          b.warn,
		images:        b.images,
		patternDepth:  b.patternDepth,
		softMaskDepth: b.softMaskDepth,
	}
}

// fillPathWithPaint 用PDF Paint填充路径，完整支持纯色、全部Shading与平铺图案
// 入参: path 矢量路径, rule 填充规则, paint PDF着色器
// 返回: error 绘制错误
func (b *sceneBuilder) fillPathWithPaint(path gfxgo.Path, rule gfxgo.FillRule, paint Paint) error {
	if paint.Shading != nil {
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
	b.rec.Fill(path, rule, gp)
	return nil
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
		} else if inv, ok := sm.Invert(); ok {
			localPath := path.Transform(inv)
			if style.Width <= 0 {
				style.Width = 0.5 / max(1e-3, sm.MaxScale())
			}
			expanded, err := gfxgo.StrokePath(localPath, style)
			if err != nil || expanded.Empty() {
				return nil
			}
			return b.fillPathWithPaint(expanded.Transform(sm), gfxgo.FillNonZero, paint)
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
		return b.buildAxialPaint(p.Axial, alpha), true, nil
	}
	if p.Radial != nil {
		return b.buildRadialPaint(p.Radial, alpha), true, nil
	}
	if p.Function != nil {
		return b.buildFunctionPaint(p.Function, alpha), true, nil
	}
	if p.Mesh != nil {
		return b.buildMeshPaint(p.Mesh, alpha), true, nil
	}
	if p.Tiling != nil {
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
	if len(g.Stops) > 0 && g.function == nil {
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
	if len(g.Stops) > 0 && g.function == nil {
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
	sampler := g.NewSampler()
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
	evalSample := func(patchIdx int, u, v float64) gfxgo.Color {
		vals, err := sampler.ValuesAt(patchIdx, u, v)
		if err != nil || g.Space == nil {
			return gfxgo.Transparent
		}
		return evalColor(vals[:g.Space.Components()])
	}
	if !useFunc {
		for _, p := range g.Patches {
			var mp gfxgo.MeshPatch
			for u := 0; u < 4; u++ {
				for v := 0; v < 4; v++ {
					mp.Points[u][v] = gfxgo.Pt(p.Points[u][v].X, p.Points[u][v].Y)
				}
			}
			mp.Colors[0][0] = evalColor(p.Colors[0])
			mp.Colors[0][1] = evalColor(p.Colors[1])
			mp.Colors[1][1] = evalColor(p.Colors[2])
			mp.Colors[1][0] = evalColor(p.Colors[3])
			spec.Patches = append(spec.Patches, mp)
		}
		for _, tr := range g.Triangles {
			spec.Triangles = append(spec.Triangles, gfxgo.MeshTriangle{
				A: gfxgo.MeshVertex{Pos: gfxgo.Pt(tr.Points[0].X, tr.Points[0].Y), Color: evalColor(tr.Colors[0])},
				B: gfxgo.MeshVertex{Pos: gfxgo.Pt(tr.Points[1].X, tr.Points[1].Y), Color: evalColor(tr.Colors[1])},
				C: gfxgo.MeshVertex{Pos: gfxgo.Pt(tr.Points[2].X, tr.Points[2].Y), Color: evalColor(tr.Colors[2])},
			})
		}
	} else {
		const steps = 8
		for pi, p := range g.Patches {
			var grid [steps + 1][steps + 1]gfxgo.MeshVertex
			for iu := 0; iu <= steps; iu++ {
				u := float64(iu) / steps
				for iv := 0; iv <= steps; iv++ {
					v := float64(iv) / steps
					pt := p.PointAt(u, v)
					grid[iu][iv] = gfxgo.MeshVertex{
						Pos:   gfxgo.Pt(pt.X, pt.Y),
						Color: evalSample(pi, u, v),
					}
				}
			}
			for iu := 0; iu < steps; iu++ {
				for iv := 0; iv < steps; iv++ {
					spec.Triangles = append(spec.Triangles,
						gfxgo.MeshTriangle{A: grid[iu][iv], B: grid[iu+1][iv], C: grid[iu+1][iv+1]},
						gfxgo.MeshTriangle{A: grid[iu][iv], B: grid[iu+1][iv+1], C: grid[iu][iv+1]},
					)
				}
			}
		}
		for ti, tr := range g.Triangles {
			idx := len(g.Patches) + ti
			const tSteps = 4
			for i := 0; i < tSteps; i++ {
				for j := 0; j < tSteps-i; j++ {
					vtx := func(a, c int) gfxgo.MeshVertex {
						u := float64(a) / tSteps
						v := float64(c) / tSteps
						w := 1 - u - v
						px := w*tr.Points[0].X + u*tr.Points[1].X + v*tr.Points[2].X
						py := w*tr.Points[0].Y + u*tr.Points[1].Y + v*tr.Points[2].Y
						return gfxgo.MeshVertex{Pos: gfxgo.Pt(px, py), Color: evalSample(idx, u, v)}
					}
					v00 := vtx(i, j)
					v10 := vtx(i+1, j)
					v01 := vtx(i, j+1)
					spec.Triangles = append(spec.Triangles, gfxgo.MeshTriangle{A: v00, B: v10, C: v01})
					if i+j+1 < tSteps {
						v11 := vtx(i+1, j+1)
						spec.Triangles = append(spec.Triangles, gfxgo.MeshTriangle{A: v10, B: v11, C: v01})
					}
				}
			}
		}
	}
	return gfxgo.Paint{Kind: gfxgo.PaintMesh, Mesh: spec}
}

// buildTilingPaint 将PDF平铺图案录制为gfxgo.PatternPaint
// 入参: p 含Tiling的着色器, alpha 不透明度
// 返回: gfxgo.Paint 底纹着色器, bool 是否有效, error 录制错误
func (b *sceneBuilder) buildTilingPaint(p Paint, alpha float64) (gfxgo.Paint, bool, error) {
	if b.patternDepth >= 8 || p.Tiling == nil {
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
	rec := gfxgo.NewRecorder()
	var clipPB gfxgo.PathBuilder
	clipPB.AddRect(rectToGFX(bbox))
	rec.PushClip(clipPB.Build(), gfxgo.FillNonZero)
	sub := b.forkSubBuilder(rec)
	sub.pageBox = bbox
	sub.patternDepth = b.patternDepth + 1
	base := Paint{RGB: p.RGB, Alpha: alpha}
	if err := tp.Walk(b.ctx, base, sub.visitor()); err != nil {
		return gfxgo.Paint{}, false, err
	}
	sub.resetTransientLayers()
	rec.PopClip()
	mat := gfxgo.Identity()
	if !isZeroMatrix(tp.Matrix) {
		mat = pdfMatrixToGFX(tp.Matrix)
	}
	return gfxgo.PatternPaint(gfxgo.PatternSpec{
		Scene:  rec.Finish(),
		Bounds: rectToGFX(bbox),
		XStep:  xStep,
		YStep:  yStep,
		Matrix: mat,
		Filter: gfxgo.FilterAuto,
	}), true, nil
}

// buildSoftMask 将PDF SoftMask内容流录制为gfxgo.SoftMask
// 入参: sm PDF软蒙版
// 返回: *gfxgo.SoftMask GFXGo软蒙版, error 录制错误
func (b *sceneBuilder) buildSoftMask(sm *SoftMask) (*gfxgo.SoftMask, error) {
	if sm == nil {
		return nil, nil
	}
	rec := gfxgo.NewRecorder()
	sub := b.forkSubBuilder(rec)
	sub.softMaskDepth = b.softMaskDepth + 1
	if err := sm.Walk(b.ctx, sub.visitor()); err != nil {
		return nil, err
	}
	sub.resetTransientLayers()
	mode := gfxgo.MaskAlpha
	if sm.Subtype == "Luminosity" {
		mode = gfxgo.MaskLuminosity
	}
	backdrop := gfxgo.Transparent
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
	return &gfxgo.SoftMask{
		Scene:    rec.Finish(),
		Bounds:   rectToGFX(b.pageBox),
		Matrix:   gfxgo.Identity(),
		Mode:     mode,
		Backdrop: backdrop,
		Transfer: tf,
	}, nil
}

// decodeImageSurface 解码并按Stream缓存PDF图像或模板掩码为gfxgo.Surface
// 入参: img PDF图像对象
// 返回: *cachedImageSurface 像素表面缓存, error 解码错误
func (b *sceneBuilder) decodeImageSurface(img *Image) (*cachedImageSurface, error) {
	if img.Stream != nil {
		if cached, ok := b.images[img.Stream]; ok {
			return cached, nil
		}
	}
	decoded, err := img.DecodeImageContext(b.ctx)
	if err != nil {
		return nil, err
	}
	if decoded == nil {
		return nil, nil
	}
	res := &cachedImageSurface{}
	if img.ImageMask {
		bounds := decoded.Bounds()
		w, h := bounds.Dx(), bounds.Dy()
		maskSurf, serr := gfxgo.NewSurface(w, h, gfxgo.PixelAlpha8, gfxgo.SRGB())
		if serr != nil {
			return nil, serr
		}
		fillAlphaMask(maskSurf, decoded)
		res.mask = maskSurf
	} else {
		surf, serr := gfxgo.SurfaceFromImage(decoded, gfxgo.SRGB())
		if serr != nil {
			return nil, serr
		}
		res.surf = surf
	}
	if img.Stream != nil {
		b.images[img.Stream] = res
	}
	return res, nil
}

// fillAlphaMask 将模板遮罩图像高速转换为PixelAlpha8反相覆盖掩码
// 入参: dst 目标Alpha8表面, src 已解码的灰度或RGBA图像
func fillAlphaMask(dst *gfxgo.Surface, src image.Image) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	switch s := src.(type) {
	case *image.Gray:
		for y := 0; y < h; y++ {
			sRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dRow := dst.Data[y*dst.Stride:]
			for x := 0; x < w; x++ {
				dRow[x] = 255 - sRow[x]
			}
		}
	case *image.Gray16:
		for y := 0; y < h; y++ {
			sRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dRow := dst.Data[y*dst.Stride:]
			for x := 0; x < w; x++ {
				dRow[x] = 255 - sRow[x*2]
			}
		}
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			sRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dRow := dst.Data[y*dst.Stride:]
			for x := 0; x < w; x++ {
				off := x * 4
				luma := uint8((19595*uint32(sRow[off]) + 38470*uint32(sRow[off+1]) + 7471*uint32(sRow[off+2]) + 32768) >> 16)
				dRow[x] = 255 - luma
			}
		}
	case *image.RGBA:
		for y := 0; y < h; y++ {
			sRow := s.Pix[s.PixOffset(b.Min.X, b.Min.Y+y):]
			dRow := dst.Data[y*dst.Stride:]
			for x := 0; x < w; x++ {
				off := x * 4
				luma := uint8((19595*uint32(sRow[off]) + 38470*uint32(sRow[off+1]) + 7471*uint32(sRow[off+2]) + 32768) >> 16)
				dRow[x] = 255 - luma
			}
		}
	default:
		for y := 0; y < h; y++ {
			dRow := dst.Data[y*dst.Stride:]
			for x := 0; x < w; x++ {
				r, g, bl, _ := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
				luma := uint8((19595*r + 38470*g + 7471*bl + 1<<23) >> 24)
				dRow[x] = 255 - luma
			}
		}
	}
}

// pdfTransferFilter 将PDF图形状态TransferFunction适配为gfxgo.Filter
type pdfTransferFilter struct {
	transfer *TransferFunction
}

// Apply 对图层表面应用PDF传递函数
// 入参: ctx 取消上下文, src 源表面
// 返回: *gfxgo.Surface 变换后的像素表面, error 执行错误
func (f *pdfTransferFilter) Apply(ctx context.Context, src *gfxgo.Surface) (*gfxgo.Surface, error) {
	if f == nil || f.transfer == nil || src == nil {
		return src, nil
	}
	dst, err := gfxgo.NewSurface(src.Width, src.Height, gfxgo.PixelRGBA8Premul, src.Space)
	if err != nil {
		return nil, err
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
			invA := float64(1 / c.A)
			rgb := []float64{clampUnit(float64(c.R) * invA), clampUnit(float64(c.G) * invA), clampUnit(float64(c.B) * invA)}
			out, err := f.transfer.Apply(rgb, "DeviceRGB", "DeviceRGB")
			if err != nil {
				dst.SetPixelPremul(x, y, c)
				continue
			}
			dst.SetPixelPremul(x, y, gfxgo.Color{
				R: float32(clampUnit(out[0])) * c.A,
				G: float32(clampUnit(out[1])) * c.A,
				B: float32(clampUnit(out[2])) * c.A,
				A: c.A,
			})
		}
	}
	return dst, nil
}

// appendPDFPath 将PDF路径段写入gfxgo.PathBuilder
// 入参: pb 路径构造器, p PDF路径
func appendPDFPath(pb *gfxgo.PathBuilder, p Path) {
	for _, seg := range p.Segments {
		switch seg.Operator {
		case "M":
			if len(seg.Points) >= 1 {
				pb.MoveTo(gfxgo.Pt(seg.Points[0].X, seg.Points[0].Y))
			}
		case "L":
			if len(seg.Points) >= 1 {
				pb.LineTo(gfxgo.Pt(seg.Points[0].X, seg.Points[0].Y))
			}
		case "B":
			if len(seg.Points) >= 3 {
				pb.CubicTo(
					gfxgo.Pt(seg.Points[0].X, seg.Points[0].Y),
					gfxgo.Pt(seg.Points[1].X, seg.Points[1].Y),
					gfxgo.Pt(seg.Points[2].X, seg.Points[2].Y),
				)
			}
		case "Q":
			if len(seg.Points) >= 2 {
				pb.QuadTo(
					gfxgo.Pt(seg.Points[0].X, seg.Points[0].Y),
					gfxgo.Pt(seg.Points[1].X, seg.Points[1].Y),
				)
			}
		case "C":
			if len(seg.Points) >= 3 {
				pb.CubicTo(
					gfxgo.Pt(seg.Points[0].X, seg.Points[0].Y),
					gfxgo.Pt(seg.Points[1].X, seg.Points[1].Y),
					gfxgo.Pt(seg.Points[2].X, seg.Points[2].Y),
				)
			} else {
				pb.Close()
			}
		case "Z":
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

// textGlyphMatrix 构造单字形从1-EM字体空间到页面用户空间的仿射矩阵
// 入参: textMat 文字矩阵, pos 字形相对位置, size 字号, hscale 水平缩放
// 返回: gfxgo.Matrix 字形矩阵
func textGlyphMatrix(textMat Matrix, pos Point, size, hscale float64) gfxgo.Matrix {
	tm := pdfMatrixToGFX(textMat)
	return tm.Mul(gfxgo.Translate(pos.X, pos.Y)).Mul(gfxgo.Scale(size*hscale, size))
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
