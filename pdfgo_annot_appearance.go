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
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/bidi"
)

// maxSquigglyWaves 限制波浪线注释外观全部四边形的累计最大锯齿数，防止极端长宽比或多段四边形耗尽内存
const maxSquigglyWaves = 65536

// annotationCaptionSize 定义直线标题的缺省字号
const annotationCaptionSize float64 = 12

// annotationCaptionLeading 定义直线标题的缺省行距
const annotationCaptionLeading = annotationCaptionSize * 1.2

// annotationShapeCacheLimit 按字符与字形总数限制临时缓存，单个超限结果仅保留最近一次
const annotationShapeCacheLimit = 1 << 16

// annotationButtonCaptionReplacer 将按钮标题中的回车与换行规整为空格
var annotationButtonCaptionReplacer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

// annotationLineCaptionReplacer 将直线标题中的换行符统一规整为LF
var annotationLineCaptionReplacer = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// annotationBorder 保存注解边框和笔画的公共样式
type annotationBorder struct {
	width, rx, ry float64
	style         Name
	dash, color   Array
}

// annotationIconFit 保存按钮正常图标的缩放及对齐属性
type annotationIconFit struct {
	when Name
	kind Name
	x, y float64
	full bool
}

// annotationLineCaption 保存标题编码、度量和相对主线的布局
type annotationLineCaption struct {
	font          Object
	lines         [][]annotationLetter
	shaper        *annotationShaper
	widths        []float64
	rich          []annotationRichLine
	resources     Dictionary
	width, height float64
	descent       float64
	offset        [2]float64
	top           bool
}

// annotationShapedText 保存整形文字的外观范围、默认状态和对齐方式
type annotationShapedText struct {
	text      string
	matrix    Matrix
	font      Name
	defaults  string
	frame     Rectangle
	clip      Rectangle
	align     Integer
	multiline bool
	free      bool
	choice    *ChoiceField
}

// annotationShapeKey 按原文和段落方向区分整形结果
type annotationShapeKey struct {
	text string
	rtl  bool
}

// annotationShaper 在单次外观生成中保留段落整形，并限量缓存断行与字形编码
type annotationShaper struct {
	ctx         context.Context
	shape       TextShaper
	font        *Font
	cache       map[annotationShapeKey]*annotationShapedLine
	entries     map[uint16]fontEncodedGlyph
	cacheSize   int
	input       string
	paragraphs  []annotationShapedParagraph
	widths      map[uint16]float64
	resourceIDs []uint16
	maxBytes    int
}

// annotationShapedParagraph 保存段落方向与完整整形结果，不随候选行缓存淘汰
type annotationShapedParagraph struct {
	line *annotationShapedLine
	rtl  bool
}

// annotationShapedLine 保存不可变的整行字形与逻辑簇边界
type annotationShapedLine struct {
	runes    []rune
	glyphs   []ShapedGlyph
	clusters []annotationShapedCluster
	advance  float64
	words    int
}

// annotationShapedCluster 保存原文范围、视觉顺序和推进量
type annotationShapedCluster struct {
	start, end int
	visual     int
	advance    float64
	words      int
}

// writeAnnotationOperation 以PDF十进制数字编码外观操作，避免科学计数法
// 入参: content 外观内容, operator 操作符, values 数值
func writeAnnotationOperation(content *strings.Builder, operator string, values ...float64) {
	var buffer [256]byte
	data := buffer[:0]
	for _, value := range values {
		data = strconv.AppendFloat(data, value, 'f', -1, 64)
		data = append(data, ' ')
	}
	data = append(data, operator...)
	data = append(data, '\n')
	content.Write(data)
}

// annotationExpandedBounds 按实际图元范围和笔画余量计算有限非空外观边界，退化或溢出时沿用原边界
// 入参: minX 最小横坐标, minY 最小纵坐标, maxX 最大横坐标, maxY 最大纵坐标, pad 笔画外扩余量, fallback 退化时使用的原边界
// 返回: Rectangle 合法外观边界
func annotationExpandedBounds(minX, minY, maxX, maxY, pad float64, fallback Rectangle) Rectangle {
	if math.IsInf(minX, 0) || math.IsInf(minY, 0) || math.IsInf(maxX, 0) || math.IsInf(maxY, 0) || math.IsNaN(minX) || math.IsNaN(minY) || math.IsNaN(maxX) || math.IsNaN(maxY) || math.IsInf(pad, 0) || math.IsNaN(pad) || pad < 0 {
		return fallback
	}
	x0, y0, x1, y1 := minX-pad, minY-pad, maxX+pad, maxY+pad
	w, h := x1-x0, y1-y0
	if w <= 0 || h <= 0 || math.IsInf(x0, 0) || math.IsInf(y0, 0) || math.IsInf(x1, 0) || math.IsInf(y1, 0) || math.IsInf(w, 0) || math.IsInf(h, 0) || math.IsNaN(w) || math.IsNaN(h) {
		return fallback
	}
	return Rectangle{XMin: x0, YMin: y0, XMax: x1, YMax: y1}
}

// writeAnnotationCircle 写入圆形闭合路径，不改变绘图样式
// 入参: content 内容, x 横坐标, y 纵坐标, radius 半径
func writeAnnotationCircle(content *strings.Builder, x, y, radius float64) {
	k := radius * 4 * (math.Sqrt2 - 1) / 3
	writeAnnotationOperation(content, "m", x+radius, y)
	writeAnnotationOperation(content, "c", x+radius, y+k, x+k, y+radius, x, y+radius)
	writeAnnotationOperation(content, "c", x-k, y+radius, x-radius, y+k, x-radius, y)
	writeAnnotationOperation(content, "c", x-radius, y-k, x-k, y-radius, x, y-radius)
	writeAnnotationOperation(content, "c h", x+k, y-radius, x+radius, y-k, x+radius, y)
}

// writeRichLineCaption 在标题局部坐标写入段落，保留样式、行内基线偏移与字节上限检查
// 入参: ctx 取消上下文, content 内容, caption 富文本标题, contentLimit 内容流字节上限
// 返回: error 取消、超限或范围溢出错误
func writeRichLineCaption(ctx context.Context, content *strings.Builder, caption *annotationLineCaption, contentLimit int) error {
	decorated := annotationRichDecorated(caption.rich)
	var decorations annotationRichDecorations
	if decorated {
		content.WriteString("q\n")
	}
	content.WriteString("BT\n")
	if contentLimit > 0 && content.Len() > contentLimit {
		return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	state := newDefaultGraphicsState(Identity())
	top := caption.height / 2
	for _, line := range caption.rich {
		if err := ctx.Err(); err != nil {
			return err
		}
		left := -caption.width/2 + float64(line.style.align)*(caption.width-line.width)/2
		baseline := top - line.ascent
		for start := 0; start < len(line.glyphs); {
			if err := ctx.Err(); err != nil {
				return err
			}
			glyph := line.glyphs[start]
			end := start + 1
			for end < len(line.glyphs) && line.glyphs[end].font == glyph.font && line.glyphs[end].style == glyph.style {
				if end&255 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				end++
			}
			if err := writeAnnotationRichHorizontalRun(ctx, content, line.glyphs[start:end], state, "", Identity(), annotationCaptionSize, left, baseline, contentLimit); err != nil {
				return err
			}
			runLeft := left
			for i, current := range line.glyphs[start:end] {
				if i&255 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				left += annotationRichAdvance(current, state, annotationCaptionSize, false)
			}
			if err := decorations.add(ctx, glyph, state, annotationCaptionSize, runLeft, baseline, left-runLeft); err != nil {
				return err
			}
			start = end
		}
		top -= line.advance
	}
	content.WriteString("ET\n")
	if decorated {
		content.WriteString("Q\n")
		if contentLimit > 0 && content.Len() > contentLimit {
			return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
		}
		return writeAnnotationRichDecorations(ctx, content, decorations.spans, "0 g\n", Identity(), contentLimit)
	}
	if contentLimit > 0 && content.Len() > contentLimit {
		return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	return ctx.Err()
}

// annotationNeedsShaping 判断文字是否需要字形组合、上下文替换或双向排列
// 入参: text 原文
// 返回: bool 是否需要整形
func annotationNeedsShaping(text string) bool {
	for _, c := range text {
		if unicode.IsMark(c) || unicode.Is(unicode.Cf, c) || unicode.IsLetter(c) && !unicode.In(c, unicode.Latin, unicode.Greek, unicode.Cyrillic, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
			return true
		}
	}
	return false
}

// annotationParagraphRTL 按Unicode双向算法P2与P3确定段落方向，不计隔离区段内的强方向字符
// 入参: text 段落原文
// 返回: bool 是否从右向左
func annotationParagraphRTL(text string) bool {
	isolates := 0
	for _, c := range text {
		property, _ := bidi.LookupRune(c)
		switch property.Class() {
		case bidi.LRI, bidi.RLI, bidi.FSI:
			isolates++
			continue
		case bidi.PDI:
			isolates = max(0, isolates-1)
			continue
		}
		if isolates != 0 {
			continue
		}
		switch property.Class() {
		case bidi.L:
			return false
		case bidi.R, bidi.AL:
			return true
		}
	}
	return false
}

// ReadAnnotationBackground 按PDF标准表189读取外观特征中的背景色，空值表示透明
// 入参: annotation 注解，仅读取MK中的BG，不分析外观流
// 返回: *[3]float64 设备RGB背景色, error 字典、颜色或引用错误
func (r *Reader) ReadAnnotationBackground(annotation Annotation) (*[3]float64, error) {
	value, err := r.Resolve(annotation.Dictionary["MK"])
	if err != nil || value == nil {
		return nil, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid annotation appearance characteristics")
	}
	value, err = r.Resolve(dict["BG"])
	if err != nil || value == nil {
		return nil, err
	}
	array, ok := value.(Array)
	if !ok || len(array) != 0 && len(array) != 1 && len(array) != 3 && len(array) != 4 {
		return nil, fmt.Errorf("invalid annotation background color")
	}
	if len(array) == 0 {
		return nil, nil
	}
	var values [4]float64
	for i, component := range array {
		n, err := r.number(component)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 1 {
			return nil, fmt.Errorf("invalid annotation background component")
		}
		values[i] = n
	}
	color := [3]float64{values[0], values[1], values[2]}
	if len(array) == 1 {
		color = [3]float64{values[0], values[0], values[0]}
	} else if len(array) == 4 {
		color = deviceCMYKRGB(values[:])
	}
	return &color, nil
}

// readAnnotationBorder 读取注解笔画属性，BS优先于Border
// 入参: annotation 注解
// 返回: *annotationBorder 笔画样式, error 属性错误
func (r *Reader) readAnnotationBorder(annotation Annotation) (*annotationBorder, error) {
	width, rx, ry := 1.0, 0.0, 0.0
	style := Name("S")
	var dash Array
	value, err := r.Resolve(annotation.Dictionary["BS"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		border, ok := value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid annotation border style")
		}
		value, err = r.Resolve(border["W"])
		if err != nil {
			return nil, err
		}
		if value != nil {
			width, err = r.number(value)
			if err != nil {
				return nil, err
			}
		}
		value, err = r.Resolve(border["S"])
		if err != nil {
			return nil, err
		}
		if value != nil {
			style, ok = value.(Name)
			if !ok {
				return nil, fmt.Errorf("invalid annotation border style name")
			}
		}
		switch style {
		case "S", "D", "B", "I", "U":
		default:
			style = "S"
		}
		if style == "D" {
			dash = Array{Integer(3)}
			value, err = r.Resolve(border["D"])
			if err != nil {
				return nil, err
			}
			if value != nil {
				dash, ok = value.(Array)
				if !ok {
					return nil, fmt.Errorf("invalid annotation border dash")
				}
			}
		}
	} else {
		value, err = r.Resolve(annotation.Dictionary["Border"])
		if err != nil {
			return nil, err
		}
		if value != nil {
			border, ok := value.(Array)
			if ok && len(border) == 0 && r.warning != nil {
				r.warning(Diagnostic{Message: "empty annotation Border array has no visible border"})
				border = Array{Integer(0), Integer(0), Integer(0)}
			}
			if !ok || len(border) < 3 || len(border) > 4 {
				return nil, fmt.Errorf("invalid annotation border")
			}
			for i, target := range []*float64{&rx, &ry, &width} {
				*target, err = r.number(border[i])
				if err != nil {
					return nil, err
				}
			}
			if len(border) == 4 {
				value, err = r.Resolve(border[3])
				if err != nil {
					return nil, err
				}
				dash, ok = value.(Array)
				if !ok {
					return nil, fmt.Errorf("invalid annotation border dash")
				}
			}
		}
	}
	for _, n := range []float64{width, rx, ry} {
		if n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("invalid annotation border dimensions")
		}
	}
	value, err = r.Resolve(annotation.Dictionary["C"])
	if err != nil {
		return nil, err
	}
	color := Array{Integer(0)}
	if value != nil {
		var ok bool
		color, ok = value.(Array)
		if !ok {
			return nil, fmt.Errorf("invalid annotation border color")
		}
	}
	return &annotationBorder{width: width, rx: rx, ry: ry, style: style, dash: dash, color: color}, nil
}

// writeAnnotationStroke 写入共享笔画参数，不生成路径
// 入参: ctx 取消上下文, content 外观内容, border 笔画样式, contentLimit 内容流字节上限
// 返回: bool 是否绘制笔画, error 样式、超限或取消错误
func (r *Reader) writeAnnotationStroke(ctx context.Context, content *strings.Builder, border *annotationBorder, contentLimit int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if border.width == 0 || len(border.color) == 0 {
		return false, nil
	}
	if _, err := r.writeAnnotationColor(content, border.color, true); err != nil {
		return false, err
	}
	content.WriteString(strconv.FormatFloat(border.width, 'f', -1, 64))
	content.WriteString(" w ")
	if contentLimit > 0 && content.Len() > contentLimit {
		return false, fmt.Errorf("%w: annotation stroke content limit exceeded", ErrStreamLimitExceeded)
	}
	if err := r.writeAnnotationDash(ctx, content, border.dash, 0, contentLimit); err != nil {
		return false, err
	}
	return true, nil
}

// writeAnnotationDash 写入虚线数组及沿路径推进的相位
// 入参: ctx 取消上下文, content 外观内容, dash 虚线数组, phase 起始相位, contentLimit 内容流字节上限
// 返回: error 虚线分量、超限或取消错误
func (r *Reader) writeAnnotationDash(ctx context.Context, content *strings.Builder, dash Array, phase float64, contentLimit int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	content.WriteByte('[')
	for i, component := range dash {
		if i&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		n, err := r.number(component)
		if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("invalid annotation dash component")
		}
		content.WriteString(strconv.FormatFloat(n, 'f', -1, 64))
		content.WriteByte(' ')
		if contentLimit > 0 && content.Len() > contentLimit {
			return fmt.Errorf("%w: annotation dash content limit exceeded", ErrStreamLimitExceeded)
		}
	}
	content.WriteString("] ")
	writeAnnotationOperation(content, "d", phase)
	if contentLimit > 0 && content.Len() > contentLimit {
		return fmt.Errorf("%w: annotation dash content limit exceeded", ErrStreamLimitExceeded)
	}
	return ctx.Err()
}

// writeAnnotationColor 写入设备颜色，空数组表示透明
// 入参: content 外观内容, values 颜色分量, stroke 是否为描边
// 返回: bool 是否有颜色, error 颜色错误
func (r *Reader) writeAnnotationColor(content *strings.Builder, values Array, stroke bool) (bool, error) {
	if len(values) == 0 {
		return false, nil
	}
	var op string
	switch len(values) {
	case 1:
		op = "g"
	case 3:
		op = "rg"
	case 4:
		op = "k"
	default:
		return false, fmt.Errorf("invalid annotation color components")
	}
	if stroke {
		op = strings.ToUpper(op)
	}
	var numbers [4]float64
	for i, component := range values {
		n, err := r.number(component)
		if err != nil || n < 0 || n > 1 || math.IsNaN(n) {
			return false, fmt.Errorf("invalid annotation color component")
		}
		numbers[i] = n
	}
	writeAnnotationOperation(content, op, numbers[:len(values)]...)
	return true, nil
}

// linkAppearanceContext 在取消上下文与内容流上限内按链接的颜色和边框属性生成缺省外观
// 入参: ctx 取消上下文, annotation 链接注解
// 返回: *Stream 外观流, error 边界、属性、超限或取消错误
func (r *Reader) linkAppearanceContext(ctx context.Context, annotation Annotation) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w, h := annotation.Rect.XMax-annotation.Rect.XMin, annotation.Rect.YMax-annotation.Rect.YMin
	if w <= 0 || h <= 0 || math.IsNaN(w) || math.IsInf(w, 0) || math.IsNaN(h) || math.IsInf(h, 0) {
		return nil, fmt.Errorf("invalid link bounds")
	}
	border, err := r.readAnnotationBorder(annotation)
	if err != nil {
		return nil, err
	}
	var content strings.Builder
	contentLimit := annotationRichContentLimit(r)
	stroke, err := r.writeAnnotationStroke(ctx, &content, border, contentLimit)
	if err != nil {
		return nil, err
	}
	if stroke {
		width, rx, ry, style := border.width, border.rx, border.ry, border.style
		x0, y0 := math.Min(width/2, w/2), math.Min(width/2, h/2)
		x1, y1 := w-x0, h-y0
		switch style {
		case "B", "I":
			if err := r.writeAnnotationRelief(&content, border, Rectangle{0, 0, w, h}); err != nil {
				return nil, err
			}
		case "U":
			writeAnnotationOperation(&content, "m", x0, y0)
			writeAnnotationOperation(&content, "l S", x1, y0)
		default:
			rx, ry = math.Min(rx, (x1-x0)/2), math.Min(ry, (y1-y0)/2)
			if rx == 0 || ry == 0 {
				writeAnnotationOperation(&content, "re S", x0, y0, x1-x0, y1-y0)
			} else {
				k := 4 * (math.Sqrt2 - 1) / 3
				writeAnnotationOperation(&content, "m", x0+rx, y0)
				writeAnnotationOperation(&content, "l", x1-rx, y0)
				writeAnnotationOperation(&content, "c", x1-rx+k*rx, y0, x1, y0+ry-k*ry, x1, y0+ry)
				writeAnnotationOperation(&content, "l", x1, y1-ry)
				writeAnnotationOperation(&content, "c", x1, y1-ry+k*ry, x1-rx+k*rx, y1, x1-rx, y1)
				writeAnnotationOperation(&content, "l", x0+rx, y1)
				writeAnnotationOperation(&content, "c", x0+rx-k*rx, y1, x0, y1-ry+k*ry, x0, y1-ry)
				writeAnnotationOperation(&content, "l", x0, y0+ry)
				writeAnnotationOperation(&content, "c h S", x0, y0+ry-k*ry, x0+rx-k*rx, y0, x0+rx, y0)
			}
		}
	}
	if content.Len() > contentLimit {
		return nil, fmt.Errorf("%w: link appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Stream{Dictionary: Dictionary{"Type": Name("XObject"), "Subtype": Name("Form"), "BBox": Array{Integer(0), Integer(0), Real(w), Real(h)}}, Data: []byte(content.String()), reader: r, cache: r.cache, hasWarning: r.warning != nil}, nil
}

// inkAppearance 按原始手写坐标生成线段外观，保留公共笔画和不透明度
// 入参: ctx 取消上下文, annotation 手写注解
// 返回: *Stream 外观流, error 笔画、坐标、超限或取消错误
func (r *Reader) inkAppearance(ctx context.Context, annotation Annotation) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	border, err := r.readAnnotationBorder(annotation)
	if err != nil {
		return nil, err
	}
	if border.style == "B" || border.style == "I" || border.style == "U" {
		return nil, &UnsupportedError{Feature: "ink border style " + string(border.style)}
	}
	value, err := r.Resolve(annotation.Dictionary["InkList"])
	if err != nil {
		return nil, err
	}
	paths, ok := value.(Array)
	if !ok {
		return nil, fmt.Errorf("invalid ink paths")
	}
	alpha := 1.0
	value, err = r.Resolve(annotation.Dictionary["CA"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		alpha, err = r.number(value)
		if err != nil || alpha < 0 || alpha > 1 || math.IsNaN(alpha) {
			return nil, fmt.Errorf("invalid annotation opacity")
		}
	}
	var content strings.Builder
	contentLimit := annotationRichContentLimit(r)
	stroke, err := r.writeAnnotationStroke(ctx, &content, border, contentLimit)
	if err != nil {
		return nil, err
	}
	content.WriteString("/Opacity gs 1 J 1 j\n")
	if content.Len() > contentLimit {
		return nil, fmt.Errorf("%w: ink appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	var validated map[Reference]bool
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ref, resolved, err := r.resolveIndirect(path)
		if err != nil {
			return nil, err
		}
		points, ok := resolved.(Array)
		if !ok || len(points) < 2 || len(points)%2 != 0 {
			return nil, fmt.Errorf("invalid ink coordinates")
		}
		if !stroke {
			if ref != (Reference{}) && validated[ref] {
				continue
			}
			for i := 0; i < len(points); i += 2 {
				if i&511 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				x, err := r.number(points[i])
				if err != nil {
					return nil, err
				}
				y, err := r.number(points[i+1])
				if err != nil {
					return nil, err
				}
				if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
					return nil, fmt.Errorf("invalid ink coordinates")
				}
			}
			if ref != (Reference{}) {
				if validated == nil {
					validated = make(map[Reference]bool)
				}
				validated[ref] = true
			}
			continue
		}
		pairs := len(points) / 2
		if pairs == 1 {
			pairs = 2
		}
		if remaining := contentLimit - content.Len(); remaining < 6 || pairs > remaining/6 {
			return nil, fmt.Errorf("%w: ink appearance content limit exceeded", ErrStreamLimitExceeded)
		}
		for i := 0; i < len(points); i += 2 {
			if i&511 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			x, err := r.number(points[i])
			if err != nil {
				return nil, err
			}
			y, err := r.number(points[i+1])
			if err != nil {
				return nil, err
			}
			if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
				return nil, fmt.Errorf("invalid ink coordinates")
			}
			minX, minY = math.Min(minX, x), math.Min(minY, y)
			maxX, maxY = math.Max(maxX, x), math.Max(maxY, y)
			if i == 0 {
				writeAnnotationOperation(&content, "m", x, y)
				if len(points) == 2 {
					writeAnnotationOperation(&content, "l", x, y)
				}
			} else {
				writeAnnotationOperation(&content, "l", x, y)
			}
			if content.Len() > contentLimit {
				return nil, fmt.Errorf("%w: ink appearance content limit exceeded", ErrStreamLimitExceeded)
			}
		}
	}
	content.WriteString("S\n")
	if content.Len() > contentLimit {
		return nil, fmt.Errorf("%w: ink appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	box := annotation.Rect
	if stroke && minX <= maxX && minY <= maxY {
		box = annotationExpandedBounds(minX, minY, maxX, maxY, border.width/2, box)
	}
	resources := Dictionary{"ExtGState": Dictionary{"Opacity": Dictionary{"CA": Real(alpha), "ca": Real(alpha)}}}
	return &Stream{Dictionary: Dictionary{"Type": Name("XObject"), "Subtype": Name("Form"), "BBox": Array{Real(box.XMin), Real(box.YMin), Real(box.XMax), Real(box.YMax)}, "Resources": resources}, Data: []byte(content.String()), reader: r, cache: r.cache, hasWarning: r.warning != nil}, nil
}

// textMarkupAppearance 按文字四边形生成高亮、下划线、删除线或波浪线外观
// 入参: ctx 取消上下文, annotation 文字标记注解
// 返回: *Stream 外观流, error 坐标、超限、取消或颜色错误
func (r *Reader) textMarkupAppearance(ctx context.Context, annotation Annotation) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, err := r.Resolve(annotation.Dictionary["QuadPoints"])
	if err != nil {
		return nil, err
	}
	array, ok := value.(Array)
	if !ok || len(array) == 0 || len(array)%8 != 0 {
		return nil, fmt.Errorf("invalid text markup quadrilaterals")
	}
	values, err := r.numberArray(array, len(array))
	if err != nil {
		return nil, err
	}
	border, err := r.readAnnotationBorder(annotation)
	if err != nil {
		return nil, err
	}
	var content strings.Builder
	visible, err := r.writeAnnotationColor(&content, border.color, annotation.Subtype != "Highlight")
	if err != nil {
		return nil, err
	}
	contentLimit := annotationRichContentLimit(r)
	totalWaves := 0
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	pad := 0.0
	for i := 0; i < len(values); i += 8 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		points := [4]Point{}
		for j := range points {
			points[j] = Point{values[i+j*2], values[i+j*2+1]}
		}
		points, err = annotationQuadrilateral(points)
		if err != nil {
			return nil, err
		}
		a, b, c, d := points[0], points[1], points[2], points[3]
		cross := func(a, b, c Point) float64 { return (b.X-a.X)*(c.Y-a.Y) - (b.Y-a.Y)*(c.X-a.X) }
		dx, dy := b.X-a.X, b.Y-a.Y
		length := math.Hypot(dx, dy)
		height := (cross(a, b, c) + cross(a, b, d)) / (2 * length)
		width := math.Min(1, height/12)
		if math.IsNaN(height) || math.IsInf(height, 0) || math.IsInf(length, 0) || width <= 0 {
			return nil, fmt.Errorf("invalid text markup dimensions")
		}
		if !visible {
			continue
		}
		for _, pt := range points {
			minX, minY = math.Min(minX, pt.X), math.Min(minY, pt.Y)
			maxX, maxY = math.Max(maxX, pt.X), math.Max(maxY, pt.Y)
		}
		if annotation.Subtype == "Highlight" {
			writeAnnotationOperation(&content, "m", a.X, a.Y)
			writeAnnotationOperation(&content, "l", b.X, b.Y)
			writeAnnotationOperation(&content, "l", c.X, c.Y)
			writeAnnotationOperation(&content, "l", d.X, d.Y)
			content.WriteString("h f\n")
			if content.Len() > contentLimit {
				return nil, fmt.Errorf("%w: text markup appearance content limit exceeded", ErrStreamLimitExceeded)
			}
			continue
		}
		writeAnnotationOperation(&content, "w", width)
		pad = math.Max(pad, width)
		if annotation.Subtype == "StrikeOut" {
			adx, ady, bcx, bcy := d.X-a.X, d.Y-a.Y, c.X-b.X, c.Y-b.Y
			a, b = Point{a.X + adx/2, a.Y + ady/2}, Point{b.X + bcx/2, b.Y + bcy/2}
			for _, n := range [8]float64{adx, ady, bcx, bcy, a.X, a.Y, b.X, b.Y} {
				if math.IsNaN(n) || math.IsInf(n, 0) {
					return nil, fmt.Errorf("invalid text markup dimensions")
				}
			}
		}
		writeAnnotationOperation(&content, "m", a.X, a.Y)
		if annotation.Subtype == "Squiggly" {
			steps := math.Ceil(length / (2 * width))
			if math.IsInf(steps, 0) || steps > float64(maxSquigglyWaves-totalWaves) {
				return nil, fmt.Errorf("%w: text markup wave count exceeds limit", ErrStreamLimitExceeded)
			}
			count := int(steps)
			totalWaves += count
			for j := 1; j < count; j++ {
				if j&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				distance := float64(j) * length / steps
				offset := float64(j%2) * 2 * width
				writeAnnotationOperation(&content, "l", a.X+(distance*dx-offset*dy)/length, a.Y+(distance*dy+offset*dx)/length)
				if content.Len() > contentLimit {
					return nil, fmt.Errorf("%w: text markup appearance content limit exceeded", ErrStreamLimitExceeded)
				}
			}
		}
		writeAnnotationOperation(&content, "l S", b.X, b.Y)
		if content.Len() > contentLimit {
			return nil, fmt.Errorf("%w: text markup appearance content limit exceeded", ErrStreamLimitExceeded)
		}
	}
	if visible {
		annotation.Rect = annotationExpandedBounds(minX, minY, maxX, maxY, pad, annotation.Rect)
	}
	return r.annotationAppearance(annotation, content.String(), nil)
}

// shapeAppearanceContext 在取消上下文和内容流上限内按图形边界或顶点、笔画和内部颜色生成外观
// 入参: ctx 取消上下文, annotation 图形注解
// 返回: *Stream 外观流, error 属性、超限、取消或不支持的边框效果错误
func (r *Reader) shapeAppearanceContext(ctx context.Context, annotation Annotation) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	border, err := r.readAnnotationBorder(annotation)
	if err != nil {
		return nil, err
	}
	cloud := 0.0
	if annotation.Subtype != "PolyLine" {
		cloud, err = r.annotationBorderEffect(annotation.Dictionary["BE"])
		if err != nil {
			return nil, err
		}
	}
	if cloud == 0 && (border.style == "B" || border.style == "I" || border.style == "U") {
		return nil, &UnsupportedError{Feature: "shape border style " + string(border.style)}
	}
	box := annotation.Rect
	inner := box
	if annotation.Subtype == "Square" || annotation.Subtype == "Circle" {
		inner, err = r.annotationContentBounds(annotation)
		if err != nil {
			return nil, err
		}
	}
	if inner.XMin >= inner.XMax || inner.YMin >= inner.YMax {
		return nil, fmt.Errorf("empty annotation shape")
	}
	var content strings.Builder
	contentLimit := annotationRichContentLimit(r)
	stroke, err := r.writeAnnotationStroke(ctx, &content, border, contentLimit)
	if err != nil {
		return nil, err
	}
	value, err := r.Resolve(annotation.Dictionary["IC"])
	if err != nil {
		return nil, err
	}
	var fill bool
	if value != nil {
		components, ok := value.(Array)
		if !ok {
			return nil, fmt.Errorf("invalid annotation interior color")
		}
		fill, err = r.writeAnnotationColor(&content, components, false)
		if err != nil {
			return nil, err
		}
	}
	if content.Len() > contentLimit {
		return nil, fmt.Errorf("%w: shape appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	if stroke {
		dx, dy := math.Min(border.width/2, (inner.XMax-inner.XMin)/2), math.Min(border.width/2, (inner.YMax-inner.YMin)/2)
		inner.XMin += dx
		inner.XMax -= dx
		inner.YMin += dy
		inner.YMax -= dy
	}
	x0, y0, x1, y1 := inner.XMin, inner.YMin, inner.XMax, inner.YMax
	var vertices []float64
	if annotation.Subtype == "Polygon" || annotation.Subtype == "PolyLine" {
		value, err := r.Resolve(annotation.Dictionary["Vertices"])
		if err != nil {
			return nil, err
		}
		points, ok := value.(Array)
		minimum := 4
		if annotation.Subtype == "Polygon" {
			minimum = 6
		}
		if !ok || len(points) < minimum || len(points)%2 != 0 {
			return nil, fmt.Errorf("invalid annotation vertices")
		}
		remaining := contentLimit - content.Len()
		if cloud == 0 && (remaining < 6 || len(points)/2 > remaining/6) || cloud > 0 && len(points)/2 > contentLimit {
			return nil, fmt.Errorf("%w: shape appearance content limit exceeded", ErrStreamLimitExceeded)
		}
		vertices = make([]float64, len(points))
		for i, item := range points {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			n, err := r.number(item)
			if err != nil {
				return nil, err
			}
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return nil, fmt.Errorf("invalid annotation vertices")
			}
			vertices[i] = n
		}
		pathValue, err := r.Resolve(annotation.Dictionary["Path"])
		if err != nil {
			return nil, err
		}
		if pathValue != nil {
			return nil, &UnsupportedError{Feature: "annotation curved path"}
		}
		if cloud > 0 {
			if err := writeAnnotationCloud(ctx, &content, vertices, 3*cloud, contentLimit); err != nil {
				return nil, err
			}
		} else {
			writeAnnotationOperation(&content, "m", vertices[0], vertices[1])
			if content.Len() > contentLimit {
				return nil, fmt.Errorf("%w: shape appearance content limit exceeded", ErrStreamLimitExceeded)
			}
			for j := 2; j < len(vertices); j += 2 {
				if j&511 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				writeAnnotationOperation(&content, "l", vertices[j], vertices[j+1])
				if content.Len() > contentLimit {
					return nil, fmt.Errorf("%w: shape appearance content limit exceeded", ErrStreamLimitExceeded)
				}
			}
			if annotation.Subtype == "Polygon" {
				content.WriteString("h\n")
			} else {
				fill = false
			}
		}
	} else if cloud > 0 {
		if err := writeAnnotationCloudFrameContext(ctx, &content, inner, cloud, annotation.Subtype == "Circle", contentLimit); err != nil {
			return nil, err
		}
	} else if annotation.Subtype == "Square" {
		sw, sh := x1-x0, y1-y0
		if math.IsNaN(sw) || math.IsInf(sw, 0) || math.IsNaN(sh) || math.IsInf(sh, 0) {
			return nil, fmt.Errorf("invalid annotation shape dimensions")
		}
		writeAnnotationOperation(&content, "re", x0, y0, sw, sh)
	} else {
		rx, ry := (x1-x0)/2, (y1-y0)/2
		cx, cy := x0+rx, y0+ry
		k := 4 * (math.Sqrt2 - 1) / 3
		krx, kry := k*rx, k*ry
		for _, n := range [10]float64{rx, ry, cx, cy, krx, kry, cx + krx, cx - krx, cy + kry, cy - kry} {
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return nil, fmt.Errorf("invalid annotation shape dimensions")
			}
		}
		writeAnnotationOperation(&content, "m", x1, cy)
		writeAnnotationOperation(&content, "c", x1, cy+kry, cx+krx, y1, cx, y1)
		writeAnnotationOperation(&content, "c", cx-krx, y1, x0, cy+kry, x0, cy)
		writeAnnotationOperation(&content, "c", x0, cy-kry, cx-krx, y0, cx, y0)
		writeAnnotationOperation(&content, "c h", cx+krx, y0, x1, cy-kry, x1, cy)
	}
	switch {
	case fill && stroke:
		content.WriteString("B\n")
	case fill:
		content.WriteString("f\n")
	case stroke:
		content.WriteString("S\n")
	default:
		content.WriteString("n\n")
	}
	if annotation.Subtype == "PolyLine" {
		if err := r.writeAnnotationEndings(&content, annotation, border, vertices, stroke); err != nil {
			return nil, err
		}
	}
	if (annotation.Subtype == "Polygon" || annotation.Subtype == "PolyLine") && (stroke || fill) {
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for j := 0; j < len(vertices); j += 2 {
			minX, minY = math.Min(minX, vertices[j]), math.Min(minY, vertices[j+1])
			maxX, maxY = math.Max(maxX, vertices[j]), math.Max(maxY, vertices[j+1])
		}
		pad := 0.0
		if stroke {
			pad = border.width
			if annotation.Subtype == "PolyLine" && annotation.Dictionary["LE"] != nil {
				pad = math.Max(pad, 4.5*border.width)
			}
		}
		if cloud > 0 {
			pad = math.Max(pad, 6*cloud+border.width)
		}
		annotation.Rect = annotationExpandedBounds(minX, minY, maxX, maxY, pad, annotation.Rect)
	}
	if content.Len() > contentLimit {
		return nil, fmt.Errorf("%w: shape appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.annotationAppearance(annotation, content.String(), nil)
}

// annotationBorderEffect 读取云线强度，普通效果忽略强度字段
// 入参: object 边框效果字典或引用
// 返回: float64 云线强度, error 属性错误
func (r *Reader) annotationBorderEffect(object Object) (float64, error) {
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return 0, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return 0, fmt.Errorf("invalid annotation border effect")
	}
	value, err = r.Resolve(dict["S"])
	if err != nil {
		return 0, err
	}
	switch value {
	case nil, Name("S"):
		return 0, nil
	case Name("C"):
		intensity := 0.0
		value, err := r.Resolve(dict["I"])
		if err != nil {
			return 0, err
		}
		if value != nil {
			intensity, err = r.number(value)
			if err != nil || math.IsNaN(intensity) || intensity < 0 || intensity > 2 {
				return 0, fmt.Errorf("invalid annotation border intensity")
			}
		}
		return intensity, nil
	default:
		return 0, fmt.Errorf("invalid annotation border effect style")
	}
}

// writeAnnotationEndings 按端点切线方向绘制标准线端样式，闭合样式使用IC内部颜色
// 入参: content 外观内容, annotation 注解, border 笔画样式, points 顶点坐标, stroke 是否可见
// 返回: error 样式或端点错误
func (r *Reader) writeAnnotationEndings(content *strings.Builder, annotation Annotation, border *annotationBorder, points []float64, stroke bool) error {
	value, err := r.Resolve(annotation.Dictionary["LE"])
	if err != nil {
		return err
	}
	if value == nil {
		return nil
	}
	endings, ok := value.(Array)
	if !ok || len(endings) != 2 {
		return fmt.Errorf("invalid annotation line endings")
	}
	for index, item := range endings {
		value, err := r.Resolve(item)
		if err != nil {
			return err
		}
		style, ok := value.(Name)
		if !ok {
			return fmt.Errorf("invalid annotation line ending")
		}
		switch style {
		case "None":
			continue
		case "Square", "Circle", "Diamond", "OpenArrow", "ClosedArrow", "Butt", "ROpenArrow", "RClosedArrow", "Slash":
		default:
			return &UnsupportedError{Feature: "annotation line ending " + string(style)}
		}
		if !stroke {
			continue
		}
		start, step := 0, 2
		if index == 1 {
			start, step = len(points)-2, -2
		}
		x, y := points[start], points[start+1]
		if math.IsInf(x, 0) || math.IsNaN(x) || math.IsInf(y, 0) || math.IsNaN(y) {
			return fmt.Errorf("annotation line ending coordinate overflow")
		}
		dx, dy := 0.0, 0.0
		for j := start + step; j >= 0 && j < len(points); j += step {
			dx, dy = points[j]-x, points[j+1]-y
			if dx != 0 || dy != 0 {
				break
			}
		}
		length := math.Hypot(dx, dy)
		if length == 0 {
			return fmt.Errorf("annotation line ending has no direction")
		}
		if math.IsInf(length, 0) || math.IsNaN(length) {
			return fmt.Errorf("annotation line ending length overflow")
		}
		dx, dy = dx/length, dy/length
		size, closed := 3*border.width, false
		if math.IsInf(size, 0) {
			return fmt.Errorf("annotation line ending size overflow")
		}
		content.WriteString("q [] 0 d ")
		writeAnnotationOperation(content, "cm", dx, dy, -dy, dx, x, y)
		fill := false
		value, err = r.Resolve(annotation.Dictionary["IC"])
		if err != nil {
			return err
		}
		if value != nil {
			components, ok := value.(Array)
			if !ok {
				return fmt.Errorf("invalid annotation interior color")
			}
			fill, err = r.writeAnnotationColor(content, components, false)
			if err != nil {
				return err
			}
		}
		switch style {
		case "Square":
			writeAnnotationOperation(content, "re", -size/2, -size/2, size, size)
			closed = true
		case "Diamond":
			writeAnnotationOperation(content, "m", -size/2, 0)
			writeAnnotationOperation(content, "l", 0, size/2)
			writeAnnotationOperation(content, "l", size/2, 0)
			writeAnnotationOperation(content, "l h", 0, -size/2)
			closed = true
		case "Circle":
			radius := size / 2
			k := 4 * (math.Sqrt2 - 1) / 3 * radius
			writeAnnotationOperation(content, "m", radius, 0)
			writeAnnotationOperation(content, "c", radius, k, k, radius, 0, radius)
			writeAnnotationOperation(content, "c", -k, radius, -radius, k, -radius, 0)
			writeAnnotationOperation(content, "c", -radius, -k, -k, -radius, 0, -radius)
			writeAnnotationOperation(content, "c h", k, -radius, radius, -k, radius, 0)
			closed = true
		case "OpenArrow", "ClosedArrow", "ROpenArrow", "RClosedArrow":
			x := size
			if style == "ROpenArrow" || style == "RClosedArrow" {
				x = -x
			}
			writeAnnotationOperation(content, "m", x, size/2)
			writeAnnotationOperation(content, "l", 0, 0)
			writeAnnotationOperation(content, "l", x, -size/2)
			closed = style == "ClosedArrow" || style == "RClosedArrow"
			if closed {
				content.WriteString("h\n")
			}
		case "Butt":
			writeAnnotationOperation(content, "m", 0, -size/2)
			writeAnnotationOperation(content, "l", 0, size/2)
		case "Slash":
			sx, sy := size/4, (size/4)*math.Sqrt(3)
			writeAnnotationOperation(content, "m", -sx, -sy)
			writeAnnotationOperation(content, "l", sx, sy)
		}
		if closed && fill {
			content.WriteString("B Q\n")
		} else {
			content.WriteString("S Q\n")
		}
	}
	return nil
}

// annotationContentBounds 按矩形差值取得注解内部绘制区域
// 入参: annotation 注解
// 返回: Rectangle 内部区域, error 差值或边界错误
func (r *Reader) annotationContentBounds(annotation Annotation) (Rectangle, error) {
	box := annotation.Rect
	rd, err := r.Resolve(annotation.Dictionary["RD"])
	if err != nil {
		return Rectangle{}, err
	}
	if rd != nil {
		inset, err := r.numberArray(rd, 4)
		if err != nil {
			return Rectangle{}, err
		}
		for _, value := range inset {
			if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
				return Rectangle{}, fmt.Errorf("invalid annotation inset")
			}
		}
		box.XMin += inset[0]
		box.YMin += inset[1]
		box.XMax -= inset[2]
		box.YMax -= inset[3]
	}
	if box.XMin >= box.XMax || box.YMin >= box.YMax || math.IsNaN(box.XMin) || math.IsInf(box.XMin, 0) || math.IsNaN(box.YMin) || math.IsInf(box.YMin, 0) || math.IsNaN(box.XMax) || math.IsInf(box.XMax, 0) || math.IsNaN(box.YMax) || math.IsInf(box.YMax, 0) {
		return Rectangle{}, fmt.Errorf("empty annotation content bounds")
	}
	return box, nil
}

// annotationAppearance 将组合图形的不透明度应用一次，避免填充和描边重叠变暗
// 入参: annotation 注解, content 外观绘制内容, resources 外观资源
// 返回: *Stream 外观流, error 不透明度错误
func (r *Reader) annotationAppearance(annotation Annotation, content string, resources Dictionary) (*Stream, error) {
	box := annotation.Rect
	bbox := Array{Real(box.XMin), Real(box.YMin), Real(box.XMax), Real(box.YMax)}
	body := &Stream{Dictionary: Dictionary{"Subtype": Name("Form"), "BBox": bbox}, Data: []byte(content), reader: r, cache: r.cache, hasWarning: r.warning != nil}
	if resources != nil {
		body.Dictionary["Resources"] = resources
	}
	ca, err := r.Resolve(annotation.Dictionary["CA"])
	if err != nil {
		return nil, err
	}
	if ca == nil && annotation.Subtype != "Highlight" {
		return body, nil
	}
	alpha := 1.0
	if ca != nil {
		alpha, err = r.number(ca)
		if err != nil || alpha < 0 || alpha > 1 || math.IsNaN(alpha) {
			return nil, fmt.Errorf("invalid annotation opacity")
		}
	}
	if alpha == 1 && annotation.Subtype != "Highlight" {
		return body, nil
	}
	body.Dictionary["Group"] = Dictionary{"S": Name("Transparency"), "I": Boolean(true)}
	state := Dictionary{"CA": Real(alpha), "ca": Real(alpha)}
	if annotation.Subtype == "Highlight" {
		state["BM"] = Name("Multiply")
	}
	resources = Dictionary{"XObject": Dictionary{"Shape": body}, "ExtGState": Dictionary{"Opacity": state}}
	return &Stream{Dictionary: Dictionary{"Subtype": Name("Form"), "BBox": bbox, "Resources": resources}, Data: []byte("/Opacity gs /Shape Do"), reader: r, cache: r.cache, hasWarning: r.warning != nil}, nil
}

// writeAnnotationPushButton 生成按钮正常图标及标题，组合区域等分属于排版选择
// 入参: ctx 取消上下文, annotation 控件, mk 外观属性, frame 内框, border 边框, resources 外观资源, content 内容
// 返回: error 图标、布局或文字错误
func (r *Reader) writeAnnotationPushButton(ctx context.Context, annotation Annotation, mk Dictionary, frame Rectangle, border *annotationBorder, resources Dictionary, content *strings.Builder) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	position := Integer(0)
	value, err := r.Resolve(mk["TP"])
	if err != nil {
		return err
	}
	if value != nil {
		var ok bool
		position, ok = value.(Integer)
		if !ok || position < 0 || position > 6 {
			return fmt.Errorf("invalid button text position")
		}
	}
	caption := ""
	hasCaption := false
	if position != 1 {
		caption, err = r.readAnnotationText(ctx, Annotation{Dictionary: mk}, "CA", nil)
		if err != nil {
			if ctx.Err() != nil || isFatalReaderError(err) {
				return err
			}
			caValue, resolveErr := r.Resolve(mk["CA"])
			if resolveErr != nil {
				return resolveErr
			}
			raw, ok := annotationRawSingleByte(caValue)
			if !ok {
				return err
			}
			if len(raw) > annotationRichContentLimit(r) {
				return fmt.Errorf("%w: annotation text limit exceeded", ErrStreamLimitExceeded)
			}
			daValue, resolveErr := r.Resolve(annotation.Dictionary["DA"])
			if resolveErr != nil {
				return resolveErr
			}
			if daValue == nil {
				return err
			}
			p, _, _, stateErr := r.annotationTextState(ctx, annotation.Dictionary["DA"], resources)
			if stateErr != nil {
				return stateErr
			}
			if p.state.font == nil || p.state.font.Name != "ZapfDingbats" {
				return err
			}
			if _, letterErr := annotationZapfDingbatsLetters(ctx, p.state.font, raw); letterErr != nil {
				return letterErr
			}
			hasCaption = true
		} else {
			hasCaption = caption != ""
		}
	}
	var icon *Stream
	fit := annotationIconFit{when: "A", kind: "P", x: .5, y: .5}
	if position != 0 && mk["I"] != nil {
		value, err := r.Resolve(mk["I"])
		if err != nil {
			return err
		}
		if value != nil {
			if _, ok := mk["I"].(Reference); !ok {
				return fmt.Errorf("invalid button icon reference")
			}
			var ok bool
			icon, ok = value.(*Stream)
			if !ok || icon == nil {
				return fmt.Errorf("invalid button icon form")
			}
			kind, err := r.Resolve(icon.Dictionary["Subtype"])
			if err != nil {
				return err
			}
			if kind != Name("Form") {
				return fmt.Errorf("invalid button icon form")
			}
			fit, err = r.readAnnotationIconFit(mk["IF"])
			if err != nil {
				return err
			}
		}
	}
	textFrame, iconFrame := frame, frame
	if icon != nil && hasCaption {
		x, y := frame.XMin+(frame.XMax-frame.XMin)/2, frame.YMin+(frame.YMax-frame.YMin)/2
		switch position {
		case 2:
			textFrame.YMax, iconFrame.YMin = y, y
		case 3:
			textFrame.YMin, iconFrame.YMax = y, y
		case 4:
			textFrame.XMin, iconFrame.XMax = x, x
		case 5:
			textFrame.XMax, iconFrame.XMin = x, x
		}
	}
	if icon != nil {
		if !fit.full {
			inset := math.Min(border.width, math.Min(iconFrame.XMax-iconFrame.XMin, iconFrame.YMax-iconFrame.YMin)/2)
			iconFrame.XMin += inset
			iconFrame.YMin += inset
			iconFrame.XMax -= inset
			iconFrame.YMax -= inset
		}
		if err := r.writeAnnotationButtonIcon(icon, fit, iconFrame, resources, content); err != nil {
			return err
		}
	}
	if hasCaption {
		return r.writeAnnotationButtonCaption(ctx, annotation, mk, caption, nil, textFrame, border, resources, content)
	}
	return nil
}

// writeAnnotationToggleButton 恢复缺失外观的复选框及单选框，显式AS优先，自定义标题作为选中标记
// 入参: ctx 取消上下文, annotation 控件, mk 外观属性, flags 标志, frame 内框, border 边框, resources 外观资源, content 内容, bordered 是否已有边框
// 返回: error 状态、标题、字体、超限或取消错误
func (r *Reader) writeAnnotationToggleButton(ctx context.Context, annotation Annotation, mk Dictionary, flags Integer, frame Rectangle, border *annotationBorder, resources Dictionary, content *strings.Builder, bordered bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	field := annotation.Dictionary
	state, err := r.annotationButtonState(ctx, annotation, flags)
	if err != nil {
		return err
	}
	w, h := frame.XMax-frame.XMin, frame.YMax-frame.YMin
	radio := flags&(1<<15) != 0
	bc, err := r.Resolve(mk["BC"])
	if err != nil {
		return err
	}
	bs, err := r.Resolve(field["BS"])
	if err != nil {
		return err
	}
	rawBorder, err := r.Resolve(field["Border"])
	if err != nil {
		return err
	}
	defaultBorder := bc == nil && bs == nil && rawBorder == nil
	radius := math.Max(0, math.Min(w, h)/2-1)
	if radio && (bordered || defaultBorder) {
		if defaultBorder {
			content.WriteString("0 G 1 w\n")
		}
		writeAnnotationCircle(content, w/2, h/2, radius)
		content.WriteString("S\n")
	} else if !radio && defaultBorder {
		content.WriteString("0 G 1 w\n")
		writeAnnotationOperation(content, "re S", .5, .5, math.Max(0, w-1), math.Max(0, h-1))
	}
	if state == "" || state == "Off" {
		return nil
	}
	caption, err := r.Resolve(mk["CA"])
	if err != nil {
		return err
	}
	if caption != nil {
		if raw, ok := annotationRawSingleByte(caption); ok {
			if len(raw) > annotationRichContentLimit(r) {
				return fmt.Errorf("%w: annotation text limit exceeded", ErrStreamLimitExceeded)
			}
			return r.writeAnnotationButtonCaption(ctx, annotation, mk, "", raw, frame, border, resources, content)
		}
		if _, ok := caption.(String); !ok {
			return fmt.Errorf("invalid annotation CA: expected text string")
		}
		text, err := r.annotationTextStringValue(ctx, caption)
		if err != nil || text == "" {
			return err
		}
		return r.writeAnnotationButtonCaption(ctx, annotation, mk, text, nil, frame, border, resources, content)
	}
	if radio {
		content.WriteString("0 g\n")
		writeAnnotationCircle(content, w/2, h/2, radius*.5)
		content.WriteString("f\n")
	} else {
		content.WriteString("0 G [] 0 d\n")
		writeAnnotationOperation(content, "w", math.Max(1, math.Min(w, h)*.08))
		content.WriteString("1 J 1 j\n")
		writeAnnotationOperation(content, "m", w*.2, h*.5)
		writeAnnotationOperation(content, "l", w*.43, h*.25)
		writeAnnotationOperation(content, "l S", w*.8, h*.78)
	}
	return nil
}

// annotationButtonState 读取当前按钮状态，Opt存在时按Kids中的零基位置区分控件
// 入参: ctx 取消上下文, annotation 已合并字段的控件, flags 字段标志
// 返回: Name 当前状态, error 状态、控件归属、超限或取消错误
func (r *Reader) annotationButtonState(ctx context.Context, annotation Annotation, flags Integer) (Name, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	field := annotation.Dictionary
	value, err := r.Resolve(field["AS"])
	if err != nil {
		return "", err
	}
	if value != nil {
		state, ok := value.(Name)
		if !ok {
			return "", fmt.Errorf("invalid button appearance state")
		}
		return state, nil
	}
	value, err = r.Resolve(field["V"])
	if err != nil {
		return "", err
	}
	state, ok := value.(Name)
	if value != nil && !ok {
		return "", fmt.Errorf("invalid button field value")
	}
	if state == "" || state == "Off" {
		return "Off", nil
	}
	value, err = r.Resolve(field["Opt"])
	if err != nil {
		return "", err
	}
	if value != nil {
		options, ok := value.(Array)
		if !ok {
			return "", fmt.Errorf("invalid button options")
		}
		budget := newTextStringBudget(r)
		for _, object := range options {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			ref, value, err := r.resolveIndirect(object)
			if err != nil {
				return "", err
			}
			text, ok := value.(String)
			if !ok {
				return "", fmt.Errorf("invalid button option text")
			}
			if _, err := budget.decodeString(ref, text, "button option"); err != nil {
				return "", err
			}
		}
		widgets, err := r.Resolve(field["Kids"])
		if err != nil {
			return "", err
		}
		parentValue, err := r.Resolve(field["Parent"])
		if err != nil {
			return "", err
		}
		mergedField := false
		if widgets == nil && parentValue != nil {
			ownName, err := r.Resolve(field["T"])
			if err != nil {
				return "", err
			}
			mergedField = ownName != nil
			if !mergedField {
				parent, ok := parentValue.(Dictionary)
				if !ok {
					return "", fmt.Errorf("invalid button parent")
				}
				widgets, err = r.Resolve(parent["Kids"])
				if err != nil {
					return "", err
				}
			}
		}
		index := -1
		if widgets == nil && (parentValue == nil || mergedField) && len(options) == 1 {
			index = 0
		} else {
			kids, ok := widgets.(Array)
			if !ok || len(kids) != len(options) {
				return "", fmt.Errorf("invalid button option widgets")
			}
			for i, object := range kids {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				ref, ok := object.(Reference)
				if !ok {
					return "", fmt.Errorf("invalid button widget reference")
				}
				if ref == annotation.Reference && ref != (Reference{}) {
					if index >= 0 {
						return "", fmt.Errorf("duplicate button widget reference")
					}
					index = i
				}
			}
		}
		if index < 0 {
			return "", &UnsupportedError{Feature: "button widget without option position"}
		}
		if state != Name(strconv.Itoa(index)) {
			return "Off", nil
		}
		return state, nil
	}
	if flags&(1<<15) != 0 {
		parentValue, err := r.Resolve(field["Parent"])
		if err != nil {
			return "", err
		}
		if parentValue != nil {
			ownName, err := r.Resolve(field["T"])
			if err != nil {
				return "", err
			}
			if ownName == nil {
				return "", &UnsupportedError{Feature: "radio widget without appearance state"}
			}
		}
	}
	return state, nil
}

// writeAnnotationButtonCaption 绘制按钮标题，未声明DA时选择可编码字体并自动适配字号
// 入参: ctx 取消上下文, annotation 控件, mk 外观属性, caption 标题, rawCaption 开关按钮原始单字节标题, frame 内框, border 边框, resources 外观资源, content 内容
// 返回: error 标题、字体或布局错误
func (r *Reader) writeAnnotationButtonCaption(ctx context.Context, annotation Annotation, mk Dictionary, caption string, rawCaption String, frame Rectangle, border *annotationBorder, resources Dictionary, content *strings.Builder) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w, h := frame.XMax-frame.XMin, frame.YMax-frame.YMin
	inset := math.Min(math.Max(1, border.width)+1, math.Min(w, h)/2)
	if w <= 2*inset || h <= 2*inset {
		return nil
	}
	value, err := r.Resolve(annotation.Dictionary["DA"])
	if err != nil {
		return err
	}
	if value == nil {
		var fontObject Object
		if len(rawCaption) > 0 {
			zapf := Dictionary{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("ZapfDingbats")}
			font, err := r.ReadFontContext(ctx, zapf)
			if err != nil {
				return err
			}
			if _, err := annotationZapfDingbatsLetters(ctx, font, rawCaption); err == nil {
				fontObject = zapf
			} else if isFatalReaderError(err) {
				return err
			}
		}
		if fontObject == nil {
			if len(rawCaption) > 0 {
				caption, err = r.annotationTextStringValue(ctx, rawCaption)
				if err != nil {
					return err
				}
			}
			caption = annotationButtonCaptionReplacer.Replace(caption)
			encoded, err := r.annotationCaptionFont(ctx, resources, caption)
			if err != nil {
				return err
			}
			fontObject = encoded.object
		}
		value, err := r.Resolve(resources["Font"])
		if err != nil {
			return err
		}
		fonts, ok := value.(Dictionary)
		if value != nil && !ok {
			return fmt.Errorf("invalid button font resources")
		}
		fonts = maps.Clone(fonts)
		if fonts == nil {
			fonts = Dictionary{}
		}
		name := Name("ButtonCaption")
		for i := 1; fonts[name] != nil; i++ {
			name = Name(fmt.Sprintf("ButtonCaption%d", i))
		}
		fonts[name] = fontObject
		resources["Font"] = fonts
		annotation.Dictionary = maps.Clone(annotation.Dictionary)
		annotation.Dictionary["DA"] = String("/" + escapeAnnotationName(name) + " 0 Tf 0 g")
	}
	return r.writeAnnotationText(ctx, annotation, mk, 0, frame, border, resources, content)
}

// readAnnotationIconFit 读取标准图标适配规则，拉伸时忽略仅适用于等比的对齐数组
// 入参: object 适配字典
// 返回: annotationIconFit 缩放规则, error 属性错误
func (r *Reader) readAnnotationIconFit(object Object) (annotationIconFit, error) {
	fit := annotationIconFit{when: "A", kind: "P", x: .5, y: .5}
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return fit, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return fit, fmt.Errorf("invalid button icon fit dictionary")
	}
	for _, field := range []struct {
		key     Name
		out     *Name
		allowed string
	}{{"SW", &fit.when, "ABSN"}, {"S", &fit.kind, "AP"}} {
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return fit, err
		}
		if value == nil {
			continue
		}
		name, ok := value.(Name)
		if !ok || len(name) != 1 || !strings.ContainsRune(field.allowed, rune(name[0])) {
			return fit, fmt.Errorf("invalid button icon fit %s", field.key)
		}
		*field.out = name
	}
	if fit.kind == "P" {
		value, err := r.Resolve(dict["A"])
		if err != nil {
			return fit, err
		}
		if value != nil {
			values, err := r.numberArray(value, 2)
			if err != nil {
				return fit, err
			}
			if !finiteFloats(values) || values[0] < 0 || values[0] > 1 || values[1] < 0 || values[1] > 1 {
				return fit, fmt.Errorf("invalid button icon alignment")
			}
			fit.x, fit.y = values[0], values[1]
		}
	}
	value, err = r.Resolve(dict["FB"])
	if err != nil {
		return fit, err
	}
	if value != nil {
		full, ok := value.(Boolean)
		if !ok {
			return fit, fmt.Errorf("invalid button icon fit bounds")
		}
		fit.full = bool(full)
	}
	return fit, nil
}

// writeAnnotationButtonIcon 按变换后的图标范围缩放，保留源表单及独立资源
// 入参: icon 图标表单, fit 适配规则, frame 可用范围, resources 外观资源, content 内容
// 返回: error 范围、矩阵或资源错误
func (r *Reader) writeAnnotationButtonIcon(icon *Stream, fit annotationIconFit, frame Rectangle, resources Dictionary, content *strings.Builder) error {
	w, h := frame.XMax-frame.XMin, frame.YMax-frame.YMin
	if w <= 0 || h <= 0 {
		return nil
	}
	box, err := r.rectangle(icon.Dictionary["BBox"])
	if err != nil {
		return err
	}
	matrix := Identity()
	matrixValue, err := r.Resolve(icon.Dictionary["Matrix"])
	if err != nil {
		return err
	}
	if matrixValue != nil {
		values, err := r.numberArray(matrixValue, 6)
		if err != nil {
			return err
		}
		matrix = Matrix(values)
	}
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, point := range [4]Point{{box.XMin, box.YMin}, {box.XMax, box.YMin}, {box.XMax, box.YMax}, {box.XMin, box.YMax}} {
		point = matrix.Apply(point)
		minX, minY = math.Min(minX, point.X), math.Min(minY, point.Y)
		maxX, maxY = math.Max(maxX, point.X), math.Max(maxY, point.Y)
	}
	iw, ih := maxX-minX, maxY-minY
	if math.IsNaN(iw) || math.IsNaN(ih) || math.IsInf(iw, 0) || math.IsInf(ih, 0) {
		return fmt.Errorf("invalid transformed button icon bounds")
	}
	if iw == 0 || ih == 0 {
		return nil
	}
	sx, sy := 1.0, 1.0
	if fit.when == "A" || fit.when == "B" && (iw > w || ih > h) || fit.when == "S" && iw < w && ih < h {
		sx, sy = w/iw, h/ih
		if fit.kind == "P" {
			sx = math.Min(sx, sy)
			sy = sx
		}
	}
	x, y := frame.XMin+(w-iw*sx)*fit.x-minX*sx, frame.YMin+(h-ih*sy)*fit.y-minY*sy
	for _, n := range [4]float64{sx, sy, x, y} {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("invalid button icon fit matrix")
		}
	}
	value, err := r.Resolve(resources["XObject"])
	if err != nil {
		return err
	}
	objects, ok := value.(Dictionary)
	if value != nil && !ok {
		return fmt.Errorf("invalid button appearance XObject resources")
	}
	objects = maps.Clone(objects)
	if objects == nil {
		objects = Dictionary{}
	}
	name := Name("ButtonIcon")
	for i := 1; objects[name] != nil; i++ {
		name = Name(fmt.Sprintf("ButtonIcon%d", i))
	}
	objects[name] = icon
	resources["XObject"] = objects
	content.WriteString("q\n0 g 0 G 1 w [] 0 d\n")
	writeAnnotationOperation(content, "re W n", frame.XMin, frame.YMin, w, h)
	writeAnnotationOperation(content, "cm", sx, 0, 0, sy, x, y)
	content.WriteString("/" + escapeAnnotationName(name) + " Do\nQ\n")
	return nil
}

// freeTextAppearance 按文字内框、背景及引出线生成自由文本外观
// 入参: ctx 取消上下文, page 所在页面, annotation 自由文本注解
// 返回: *Stream 外观流, error 属性、字体、排版、超限或取消错误
func (r *Reader) freeTextAppearance(ctx context.Context, page *Page, annotation Annotation) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dict := annotation.Dictionary
	value, err := r.Resolve(dict["IT"])
	if err != nil {
		return nil, err
	}
	switch value {
	case nil, Name("FreeText"), Name("FreeTextTypeWriter"), Name("FreeTextCallout"):
	default:
		return nil, fmt.Errorf("invalid free text intent")
	}
	callout := value == Name("FreeTextCallout")
	cloud, err := r.annotationBorderEffect(dict["BE"])
	if err != nil {
		return nil, err
	}
	box := annotation.Rect
	w, h := box.XMax-box.XMin, box.YMax-box.YMin
	for _, n := range []float64{box.XMin, box.YMin, box.XMax, box.YMax, w, h} {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("invalid free text bounds")
		}
	}
	frame, err := r.annotationContentBounds(annotation)
	if err != nil {
		return nil, err
	}
	frame.XMin, frame.XMax = frame.XMin-box.XMin, frame.XMax-box.XMin
	frame.YMin, frame.YMax = frame.YMin-box.YMin, frame.YMax-box.YMin
	resources, err := r.freeTextResources(page.Resources)
	if err != nil {
		return nil, err
	}
	color, nonDevice, err := r.annotationDefaultColor(ctx, dict["DA"], resources)
	if err != nil {
		return nil, err
	}
	borderAnnotation := annotation
	borderAnnotation.Dictionary = maps.Clone(dict)
	borderAnnotation.Dictionary["C"] = color
	border, err := r.readAnnotationBorder(borderAnnotation)
	if err != nil {
		return nil, err
	}
	if nonDevice && border.width > 0 {
		return nil, &UnsupportedError{Feature: "generated free text non-device border color"}
	}
	var content strings.Builder
	contentLimit := annotationRichContentLimit(r)
	stroke, err := r.writeAnnotationStroke(ctx, &content, border, contentLimit)
	if err != nil {
		return nil, err
	}
	if callout {
		if err := r.writeFreeTextCallout(&content, annotation, border, stroke); err != nil {
			return nil, err
		}
	}
	fw, fh := frame.XMax-frame.XMin, frame.YMax-frame.YMin
	value, err = r.Resolve(dict["C"])
	if err != nil {
		return nil, err
	}
	fill := false
	if value != nil {
		components, ok := value.(Array)
		if !ok {
			return nil, fmt.Errorf("invalid annotation background color")
		}
		fill, err = r.writeAnnotationColor(&content, components, false)
		if err != nil {
			return nil, err
		}
		if fill && cloud == 0 {
			writeAnnotationOperation(&content, "re f", frame.XMin, frame.YMin, fw, fh)
		}
	}
	if cloud > 0 {
		outline := frame
		if stroke {
			inset := math.Min(border.width/2, math.Min(fw, fh)/2)
			outline = Rectangle{frame.XMin + inset, frame.YMin + inset, frame.XMax - inset, frame.YMax - inset}
		}
		if err := writeAnnotationCloudFrameContext(ctx, &content, outline, cloud, false, contentLimit); err != nil {
			return nil, err
		}
		switch {
		case fill && stroke:
			content.WriteString("B\n")
		case fill:
			content.WriteString("f\n")
		case stroke:
			content.WriteString("S\n")
		default:
			content.WriteString("n\n")
		}
	} else if stroke {
		inset := math.Min(border.width/2, math.Min(fw, fh)/2)
		switch border.style {
		case "S", "D":
			writeAnnotationOperation(&content, "re S", frame.XMin+inset, frame.YMin+inset, fw-2*inset, fh-2*inset)
		case "U":
			writeAnnotationOperation(&content, "m", frame.XMin, frame.YMin+inset)
			writeAnnotationOperation(&content, "l S", frame.XMax, frame.YMin+inset)
		case "B", "I":
			if err := r.writeAnnotationRelief(&content, border, frame); err != nil {
				return nil, err
			}
		default:
			return nil, &UnsupportedError{Feature: "generated free text border style " + string(border.style)}
		}
	}
	if err := r.writeAnnotationText(ctx, annotation, nil, 0, frame, border, resources, &content); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if content.Len() > contentLimit {
		return nil, fmt.Errorf("%w: free text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	local := annotation
	local.Rect = Rectangle{0, 0, w, h}
	return r.annotationAppearance(local, content.String(), resources)
}

// freeTextResources 合并表单默认资源与页面资源，深层子字典保留页面覆盖优先
// 入参: pageResources 页面资源字典
// 返回: Dictionary 合并后的资源字典, error 资源解析或类型错误
func (r *Reader) freeTextResources(pageResources Dictionary) (Dictionary, error) {
	var defaultResources Dictionary
	defaults, err := r.formDefaults()
	if err != nil {
		return nil, err
	}
	if value, err := r.Resolve(defaults["DR"]); err != nil {
		return nil, err
	} else if value != nil {
		var ok bool
		defaultResources, ok = value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid form default resources")
		}
	}
	if len(defaultResources) == 0 {
		resources := maps.Clone(pageResources)
		if resources == nil {
			return Dictionary{}, nil
		}
		return resources, nil
	}
	resources := maps.Clone(defaultResources)
	for key, pageValue := range pageResources {
		if resources[key] == nil {
			resources[key] = pageValue
			continue
		}
		defObj, err := r.Resolve(resources[key])
		if err != nil {
			return nil, err
		}
		pageObj, err := r.Resolve(pageValue)
		if err != nil {
			return nil, err
		}
		if defDict, ok := defObj.(Dictionary); ok {
			if pageDict, ok := pageObj.(Dictionary); ok {
				merged := maps.Clone(defDict)
				maps.Copy(merged, pageDict)
				resources[key] = merged
				continue
			}
		}
		if pageObj != nil {
			resources[key] = pageValue
		}
	}
	return resources, nil
}

// writeFreeTextCallout 按页面坐标绘制折线，端部样式只作用于起点
// 入参: content 外观内容, annotation 自由文本注解, border 笔画样式, stroke 是否可见
// 返回: error 引出线坐标或端部样式错误
func (r *Reader) writeFreeTextCallout(content *strings.Builder, annotation Annotation, border *annotationBorder, stroke bool) error {
	value, err := r.Resolve(annotation.Dictionary["CL"])
	if err != nil || value == nil {
		return err
	}
	array, ok := value.(Array)
	if !ok || len(array) != 4 && len(array) != 6 {
		return fmt.Errorf("invalid free text callout coordinates")
	}
	points, err := r.numberArray(array, len(array))
	if err != nil {
		return err
	}
	for i := range points {
		origin := annotation.Rect.XMin
		if i%2 != 0 {
			origin = annotation.Rect.YMin
		}
		points[i] -= origin
		if math.IsNaN(points[i]) || math.IsInf(points[i], 0) {
			return fmt.Errorf("invalid free text callout coordinate")
		}
	}
	if stroke {
		writeAnnotationOperation(content, "m", points[0], points[1])
		for i := 2; i < len(points); i += 2 {
			writeAnnotationOperation(content, "l", points[i], points[i+1])
		}
		content.WriteString("S\n")
	}
	ending, err := r.Resolve(annotation.Dictionary["LE"])
	if err != nil {
		return err
	}
	if ending == nil {
		return nil
	}
	if _, ok := ending.(Name); !ok {
		return fmt.Errorf("invalid free text callout ending")
	}
	line := Annotation{Dictionary: Dictionary{"LE": Array{ending, Name("None")}, "IC": annotation.Dictionary["C"]}}
	return r.writeAnnotationEndings(content, line, border, points, stroke)
}

// lineAppearance 按引线端点、偏移和标题生成直线注解外观
// 入参: ctx 取消上下文, page 所在页面, annotation 直线注解, warning 容错诊断
// 返回: *Stream 外观流, error 属性、字体、排版、超限或取消错误
func (r *Reader) lineAppearance(ctx context.Context, page *Page, annotation Annotation, warning func(Diagnostic)) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	points, err := r.numberArray(annotation.Dictionary["L"], 4)
	if err != nil {
		return nil, err
	}
	border, err := r.readAnnotationBorder(annotation)
	if err != nil {
		return nil, err
	}
	if border.style == "B" || border.style == "I" || border.style == "U" {
		return nil, &UnsupportedError{Feature: "line border style " + string(border.style)}
	}
	var leader [3]float64
	for i, key := range []Name{"LL", "LLE", "LLO"} {
		value, err := r.Resolve(annotation.Dictionary[key])
		if err != nil {
			return nil, err
		}
		if value == nil {
			continue
		}
		if key == "LLE" {
			ll, err := r.Resolve(annotation.Dictionary["LL"])
			if err != nil {
				return nil, err
			}
			if ll == nil {
				return nil, fmt.Errorf("annotation leader extension requires LL")
			}
		}
		n, err := r.number(value)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || (i != 0 && n < 0) {
			return nil, fmt.Errorf("invalid annotation leader length")
		}
		leader[i] = n
	}
	for _, n := range points {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("invalid annotation line coordinate")
		}
	}
	dx, dy := points[2]-points[0], points[3]-points[1]
	length := math.Hypot(dx, dy)
	if math.IsInf(length, 0) {
		return nil, fmt.Errorf("annotation line length overflow")
	}
	caption, err := r.readLineCaption(ctx, page, annotation, warning)
	if err != nil {
		return nil, err
	}
	if length == 0 && (leader[0] != 0 || caption != nil) {
		return nil, fmt.Errorf("annotation line has no direction")
	}
	ux, uy := 0.0, 0.0
	if length != 0 {
		ux, uy = dx/length, dy/length
	}
	var main [4]float64
	copy(main[:], points)
	var content strings.Builder
	contentLimit := annotationRichContentLimit(r)
	stroke, err := r.writeAnnotationStroke(ctx, &content, border, contentLimit)
	if err != nil {
		return nil, err
	}
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	extendBounds := func(px, py float64) {
		minX, minY = math.Min(minX, px), math.Min(minY, py)
		maxX, maxY = math.Max(maxX, px), math.Max(maxY, py)
	}
	if leader[0] != 0 {
		sign := math.Copysign(1, leader[0])
		shift := leader[0] + sign*leader[2]
		extension := shift + sign*leader[1]
		if math.IsInf(extension, 0) {
			return nil, fmt.Errorf("annotation leader length overflow")
		}
		for i := 0; i < len(points); i += 2 {
			main[i], main[i+1] = points[i]-uy*shift, points[i+1]+ux*shift
			x0, y0 := points[i]-uy*sign*leader[2], points[i+1]+ux*sign*leader[2]
			x1, y1 := points[i]-uy*extension, points[i+1]+ux*extension
			for _, n := range []float64{main[i], main[i+1], x0, y0, x1, y1} {
				if math.IsNaN(n) || math.IsInf(n, 0) {
					return nil, fmt.Errorf("annotation leader coordinate overflow")
				}
			}
			if stroke {
				extendBounds(x0, y0)
				extendBounds(x1, y1)
				writeAnnotationOperation(&content, "m", x0, y0)
				writeAnnotationOperation(&content, "l S", x1, y1)
			}
		}
	}
	if stroke {
		extendBounds(main[0], main[1])
		extendBounds(main[2], main[3])
	}
	gap0, gap1 := length, length
	if caption != nil && !caption.top {
		padding := math.Max(1, border.width)
		if math.Abs(caption.offset[1]) <= caption.height/2+padding {
			gap0 = math.Max(0, length/2+caption.offset[0]-caption.width/2-padding)
			gap1 = math.Min(length, length/2+caption.offset[0]+caption.width/2+padding)
			if gap0 >= gap1 {
				gap0, gap1 = length, length
			}
		}
	}
	if stroke {
		if gap0 == gap1 {
			writeAnnotationOperation(&content, "m", main[0], main[1])
			writeAnnotationOperation(&content, "l S", main[2], main[3])
		} else {
			if gap0 > 0 {
				writeAnnotationOperation(&content, "m", main[0], main[1])
				writeAnnotationOperation(&content, "l S", main[0]+ux*gap0, main[1]+uy*gap0)
			}
			if gap1 < length {
				if len(border.dash) != 0 {
					if err := r.writeAnnotationDash(ctx, &content, border.dash, gap1, contentLimit); err != nil {
						return nil, err
					}
				}
				writeAnnotationOperation(&content, "m", main[0]+ux*gap1, main[1]+uy*gap1)
				writeAnnotationOperation(&content, "l S", main[2], main[3])
			}
		}
	}
	if err := r.writeAnnotationEndings(&content, annotation, border, main[:], stroke); err != nil {
		return nil, err
	}
	var resources Dictionary
	if caption != nil {
		x, y := caption.offset[0], caption.offset[1]
		if caption.top {
			y += caption.height/2 + math.Max(1, border.width)
		}
		cx, cy := main[0]+ux*(length/2+x)-uy*y, main[1]+uy*(length/2+x)+ux*y
		if math.IsNaN(cx) || math.IsInf(cx, 0) || math.IsNaN(cy) || math.IsInf(cy, 0) {
			return nil, fmt.Errorf("annotation caption coordinate overflow")
		}
		hw, hh := caption.width/2, caption.height/2
		for _, sx := range [2]float64{-hw, hw} {
			for _, sy := range [2]float64{-hh, hh} {
				extendBounds(cx+ux*sx-uy*sy, cy+uy*sx+ux*sy)
			}
		}
		content.WriteString("q\n")
		writeAnnotationOperation(&content, "cm", ux, uy, -uy, ux, cx, cy)
		if caption.rich != nil {
			resources = caption.resources
			if err := writeRichLineCaption(ctx, &content, caption, contentLimit); err != nil {
				return nil, err
			}
		} else {
			resources = Dictionary{"Font": Dictionary{"CaptionFont": caption.font}}
			if caption.shaper != nil {
				actual, err := EncodeTextString(caption.shaper.input)
				if err != nil {
					return nil, err
				}
				if len(actual)*2+len("/Span << /ActualText <> >> BDC\n") > contentLimit-content.Len() {
					return nil, fmt.Errorf("%w: line appearance content limit exceeded", ErrStreamLimitExceeded)
				}
				fmt.Fprintf(&content, "/Span << /ActualText <%x> >> BDC\n", []byte(actual))
			}
			content.WriteString("BT\n/CaptionFont ")
			writeAnnotationOperation(&content, "Tf", annotationCaptionSize)
			content.WriteString("0 g\n")
			if content.Len() > contentLimit {
				return nil, fmt.Errorf("%w: line appearance content limit exceeded", ErrStreamLimitExceeded)
			}
			baseline := caption.height/2 - (caption.height - float64(len(caption.widths)-1)*annotationCaptionLeading) - caption.descent
			for i := range caption.widths {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if caption.shaper != nil {
					if err := caption.shaper.writeLine(&content, caption.shaper.paragraphs[i].line, newDefaultGraphicsState(Identity()), annotationCaptionSize, Identity(), -caption.widths[i]/2, baseline-float64(i)*annotationCaptionLeading); err != nil {
						return nil, err
					}
					continue
				}
				tx, ty := -caption.widths[i]/2, baseline-float64(i)*annotationCaptionLeading
				if math.IsNaN(tx) || math.IsInf(tx, 0) || math.IsNaN(ty) || math.IsInf(ty, 0) {
					return nil, fmt.Errorf("annotation caption text position overflow")
				}
				writeAnnotationOperation(&content, "Tm", 1, 0, 0, 1, tx, ty)
				content.WriteByte('<')
				for j, letter := range caption.lines[i] {
					if j&255 == 0 {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
					}
					fmt.Fprintf(&content, "%x", letter.code)
					if content.Len() > contentLimit {
						return nil, fmt.Errorf("%w: line appearance content limit exceeded", ErrStreamLimitExceeded)
					}
				}
				content.WriteString("> Tj\n")
				if content.Len() > contentLimit {
					return nil, fmt.Errorf("%w: line appearance content limit exceeded", ErrStreamLimitExceeded)
				}
			}
			content.WriteString("ET\n")
			if caption.shaper != nil {
				content.WriteString("EMC\n")
			}
		}
		content.WriteString("Q\n")
	}
	if content.Len() > contentLimit {
		return nil, fmt.Errorf("%w: line appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if stroke || caption != nil {
		pad := 0.0
		if stroke {
			pad = border.width / 2
			if annotation.Dictionary["LE"] != nil {
				pad = math.Max(pad, 4.5*border.width)
			}
		}
		annotation.Rect = annotationExpandedBounds(minX, minY, maxX, maxY, pad, annotation.Rect)
	}
	return r.annotationAppearance(annotation, content.String(), resources)
}

// readLineCaption 读取标题及相对偏移，缺省外观采用12点字体
// 入参: ctx 取消上下文, page 所在页面, annotation 直线注解, warning 容错诊断
// 返回: *annotationLineCaption 标题或空值, error 属性、排版、超限或取消错误
func (r *Reader) readLineCaption(ctx context.Context, page *Page, annotation Annotation, warning func(Diagnostic)) (*annotationLineCaption, error) {
	value, err := r.Resolve(annotation.Dictionary["Cap"])
	if err != nil {
		return nil, err
	}
	if value == nil || value == Boolean(false) {
		return nil, nil
	}
	if value != Boolean(true) {
		return nil, fmt.Errorf("invalid annotation caption flag")
	}
	caption := &annotationLineCaption{}
	value, err = r.Resolve(annotation.Dictionary["CP"])
	if err != nil {
		return nil, err
	}
	switch value {
	case nil, Name("Inline"):
	case Name("Top"):
		caption.top = true
	default:
		return nil, fmt.Errorf("invalid annotation caption position")
	}
	value, err = r.Resolve(annotation.Dictionary["CO"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		offset, err := r.numberArray(value, 2)
		if err != nil {
			return nil, err
		}
		for i, n := range offset {
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return nil, fmt.Errorf("invalid annotation caption offset")
			}
			caption.offset[i] = n
		}
	}
	value, err = r.Resolve(annotation.Dictionary["RC"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		return r.readRichLineCaption(ctx, page, value, caption)
	}
	text, err := r.readAnnotationText(ctx, annotation, "Contents", warning)
	if err != nil || text == "" {
		return nil, err
	}
	text = annotationLineCaptionReplacer.Replace(text)
	encoded, err := r.annotationCaptionFont(ctx, page.Resources, text)
	if err != nil {
		return nil, err
	}
	caption.font, caption.shaper = encoded.object, encoded.shaper
	state := newDefaultGraphicsState(Identity())
	if caption.shaper != nil {
		caption.widths = make([]float64, len(caption.shaper.paragraphs))
		for i, paragraph := range caption.shaper.paragraphs {
			caption.widths[i] = paragraph.line.width(state, annotationCaptionSize)
		}
	} else {
		caption.lines, err = annotationLines(ctx, encoded.letters, state, annotationCaptionSize, math.Inf(1), true)
		if err != nil {
			return nil, err
		}
		caption.widths = make([]float64, len(caption.lines))
		for i, line := range caption.lines {
			caption.widths[i] = annotationLineWidth(line, state, annotationCaptionSize)
		}
	}
	for i := range caption.widths {
		caption.width = math.Max(caption.width, caption.widths[i])
	}
	ascent, descent := annotationCaptionSize*.8, -annotationCaptionSize*.2
	if box := encoded.font.BoundingBox; box != nil && box.YMin < box.YMax {
		ascent, descent = box.YMax*annotationCaptionSize/1000, box.YMin*annotationCaptionSize/1000
	}
	caption.descent = descent
	caption.height = ascent - descent + float64(len(caption.widths)-1)*annotationCaptionLeading
	if math.IsNaN(caption.width) || math.IsInf(caption.width, 0) || math.IsNaN(caption.height) || math.IsInf(caption.height, 0) {
		return nil, fmt.Errorf("annotation caption dimensions overflow")
	}
	return caption, nil
}

// readRichLineCaption 读取直线富文本标题，共用字符编码及混合字体排版
// 入参: ctx 取消上下文, page 所在页面, object 富文本, caption 标题位置
// 返回: *annotationLineCaption 标题或空值, error 富文本、资源或字体错误
func (r *Reader) readRichLineCaption(ctx context.Context, page *Page, object Object, caption *annotationLineCaption) (*annotationLineCaption, error) {
	paragraphs, err := r.readAnnotationRich(ctx, object, nil, 1)
	if err != nil {
		return nil, err
	}
	var plain strings.Builder
	visible, requested := false, false
	for _, paragraph := range paragraphs {
		for _, run := range paragraph.runs {
			if run.style.size != nil && *run.style.size == 0 || run.text == "" {
				continue
			}
			if annotationNeedsShaping(run.text) {
				return nil, &UnsupportedError{Feature: "generated complex-script rich text"}
			}
			visible = true
			requested = requested || len(run.style.families) != 0 || run.style.weight != 0 || run.style.italic != nil || run.style.stretch != 0
			if len(run.style.families) == 0 {
				plain.WriteString(run.text)
			}
		}
	}
	if !visible {
		return nil, nil
	}
	encoded, err := r.annotationCaptionFont(ctx, page.Resources, plain.String())
	if err != nil {
		return nil, err
	}
	fonts := Dictionary{}
	if requested {
		value, err := r.Resolve(page.Resources["Font"])
		if err != nil {
			return nil, err
		}
		if value != nil {
			pageFonts, ok := value.(Dictionary)
			if !ok {
				return nil, fmt.Errorf("invalid page font resources")
			}
			fonts = maps.Clone(pageFonts)
		}
	}
	name := Name("CaptionFont")
	for fonts[name] != nil {
		name += "_"
	}
	fonts[name] = encoded.object
	resources := Dictionary{"Font": fonts}
	selector, err := r.newAnnotationRichFonts(ctx, resources, encoded.font, name, paragraphs)
	if err != nil {
		return nil, err
	}
	glyphs, err := annotationRichGlyphs(ctx, selector, paragraphs, false)
	if err != nil {
		return nil, err
	}
	caption.rich, caption.height, err = annotationRichLayout(ctx, glyphs, paragraphs, newDefaultGraphicsState(Identity()), annotationCaptionSize, math.Inf(1), true)
	if err != nil {
		return nil, err
	}
	for _, line := range caption.rich {
		caption.width = max(caption.width, line.width)
	}
	if math.IsNaN(caption.width) || math.IsInf(caption.width, 0) || math.IsNaN(caption.height) || math.IsInf(caption.height, 0) {
		return nil, fmt.Errorf("annotation caption dimensions overflow")
	}
	caption.resources = resources
	return caption, nil
}

// line 整形单行并验证簇与编码，不以缺省字形补齐缺字
// 入参: text 行原文, rtl 段落方向
// 返回: *annotationShapedLine 整行结果, error 字形、编码或取消错误
func (s *annotationShaper) line(text string, rtl bool) (*annotationShapedLine, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	key := annotationShapeKey{text, rtl}
	if line := s.cache[key]; line != nil {
		return line, nil
	}
	line := &annotationShapedLine{runes: []rune(text)}
	if text == "" {
		s.cache[key] = line
		return line, nil
	}
	if !utf8.ValidString(text) {
		return nil, fmt.Errorf("invalid shaping text")
	}
	glyphs, err := s.shape(s.ctx, s.font, text, rtl)
	if err != nil {
		return nil, err
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if len(glyphs) == 0 || glyphs[0].Cluster != 0 {
		return nil, fmt.Errorf("missing shaped text clusters")
	}
	line.glyphs = slices.Clone(glyphs)
	if s.widths == nil {
		s.widths = make(map[uint16]float64)
	}
	wanted := make(map[uint16]int)
	for _, glyph := range line.glyphs {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		if glyph.ID == 0 || glyph.Cluster < 0 || glyph.Cluster >= len(line.runes) || math.IsNaN(glyph.X) || math.IsInf(glyph.X, 0) || math.IsNaN(glyph.Y) || math.IsInf(glyph.Y, 0) || math.IsNaN(glyph.Advance) || math.IsInf(glyph.Advance, 0) {
			return nil, fmt.Errorf("invalid shaped glyph or position")
		}
		if previous, exists := s.widths[glyph.ID]; math.IsNaN(glyph.Width) || math.IsInf(glyph.Width, 0) || exists && previous != glyph.Width {
			return nil, fmt.Errorf("invalid or inconsistent shaped glyph width")
		}
		s.widths[glyph.ID] = glyph.Width
		if _, ok := s.entries[glyph.ID]; !ok {
			wanted[glyph.ID]++
		}
		if len(line.clusters) == 0 || glyph.Cluster != line.clusters[len(line.clusters)-1].start {
			if len(line.clusters) != 0 {
				previous := &line.clusters[len(line.clusters)-1]
				if glyph.Cluster < previous.start {
					return nil, fmt.Errorf("unordered shaped clusters")
				}
				previous.end = glyph.Cluster
			}
			line.clusters = append(line.clusters, annotationShapedCluster{start: glyph.Cluster, end: len(line.runes), visual: glyph.VisualOrder})
		}
		cluster := &line.clusters[len(line.clusters)-1]
		if cluster.visual != glyph.VisualOrder {
			return nil, fmt.Errorf("inconsistent shaped cluster order")
		}
		cluster.advance += glyph.Advance
	}
	if len(wanted) != 0 {
		entries, err := s.font.glyphLookup(s.ctx, wanted)
		if err != nil {
			return nil, err
		}
		for id := range wanted {
			entry, ok := entries[id]
			if !ok {
				if s.resourceIDs == nil {
					s.resourceIDs, _, _, err = s.font.glyphResourceMapping(s.ctx)
					if err != nil {
						return nil, err
					}
				}
				if int(id) >= len(s.resourceIDs) {
					return nil, fmt.Errorf("shaped glyph exceeds font program")
				}
			}
			s.entries[id] = entry
		}
	}
	seen := make([]bool, len(line.clusters))
	for _, cluster := range line.clusters {
		if cluster.visual < 0 || cluster.visual >= len(seen) || seen[cluster.visual] || math.IsNaN(cluster.advance) || math.IsInf(cluster.advance, 0) {
			return nil, fmt.Errorf("invalid shaped cluster order or advance")
		}
		seen[cluster.visual] = true
	}
	cluster := 0
	for _, glyph := range line.glyphs {
		if glyph.Cluster != line.clusters[cluster].start {
			cluster++
		}
		if s.entries[glyph.ID].glyph.WordSpace {
			line.clusters[cluster].words++
		}
	}
	for _, cluster := range line.clusters {
		line.advance += cluster.advance
		if cluster.visual+1 < len(line.clusters) {
			line.words += cluster.words
		}
	}
	if math.IsNaN(line.advance) || math.IsInf(line.advance, 0) {
		return nil, fmt.Errorf("shaped line advance exceeds coordinate range")
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	units := len(line.runes) + len(line.glyphs)
	if units > annotationShapeCacheLimit-s.cacheSize {
		clear(s.cache)
		s.cacheSize = 0
	}
	s.cacheSize += units
	s.cache[key] = line
	return line, nil
}

// fontResource 为源编码未覆盖的整形字形建立独立字体，保留原单词间距语义
// 返回: *Font 新字体，无需替换时为空, error 字体、编码或取消错误
func (s *annotationShaper) fontResource() (*Font, error) {
	if s.resourceIDs == nil {
		return nil, s.ctx.Err()
	}
	widths := make([]GlyphWidth, 0, len(s.entries))
	wanted := make(map[uint16]int, len(s.entries))
	for id := range s.entries {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		widths = append(widths, GlyphWidth{ID: id, Width: s.widths[id]})
		wanted[id] = 1
	}
	font, err := s.font.GlyphFontContext(s.ctx, widths)
	if err != nil {
		return nil, err
	}
	entries, err := font.glyphLookup(s.ctx, wanted)
	if err != nil {
		return nil, err
	}
	for id, previous := range s.entries {
		entry, exists := entries[id]
		if !exists {
			return nil, fmt.Errorf("missing generated glyph encoding")
		}
		entry.glyph.WordSpace = previous.glyph.WordSpace
		entries[id] = entry
	}
	s.entries = entries
	return font, s.ctx.Err()
}

// width 计算整行推进量，视觉末簇后不追加字符或单词间距
// 入参: state 文字状态, size 字号
// 返回: float64 行宽
func (l *annotationShapedLine) width(state graphicsState, size float64) float64 {
	ex := state.readExtra()
	return (l.advance*size/1000 + float64(max(0, len(l.clusters)-1))*ex.spacing + float64(l.words)*ex.wordSpacing) * ex.hscale
}

// prepare 保留本次原文的段落整形，避免自动字号计算反复处理完整段落
// 入参: text 原文
// 返回: []annotationShapedParagraph 各段结果, error 整形、超限或取消错误
func (s *annotationShaper) prepare(text string) ([]annotationShapedParagraph, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if s.paragraphs != nil && s.input == text {
		return s.paragraphs, nil
	}
	if strings.Count(text, "\n") >= maxAnnotationRichLines {
		return nil, fmt.Errorf("%w: shaped text line limit exceeded", ErrStreamLimitExceeded)
	}
	parts := strings.Split(text, "\n")
	paragraphs := make([]annotationShapedParagraph, len(parts))
	for i, part := range parts {
		rtl := annotationParagraphRTL(part)
		line, err := s.line(part, rtl)
		if err != nil {
			return nil, err
		}
		paragraphs[i] = annotationShapedParagraph{line: line, rtl: rtl}
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	s.input, s.paragraphs = text, paragraphs
	return paragraphs, nil
}

// lines 按逻辑簇和空白边界折行，断行后重新整形并保留段落方向
// 入参: text 原文, state 文字状态, size 字号, width 行宽, multiline 是否多行
// 返回: []*annotationShapedLine 各行结果, error 整形、超限或取消错误
func (s *annotationShaper) lines(text string, state graphicsState, size, width float64, multiline bool) ([]*annotationShapedLine, error) {
	paragraphs, err := s.prepare(text)
	if err != nil {
		return nil, err
	}
	ex := state.readExtra()
	var lines []*annotationShapedLine
	for _, paragraph := range paragraphs {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		full, rtl := paragraph.line, paragraph.rtl
		if !multiline || len(full.clusters) == 0 || full.width(state, size) <= width {
			if len(lines) >= maxAnnotationRichLines {
				return nil, fmt.Errorf("%w: shaped text line limit exceeded", ErrStreamLimitExceeded)
			}
			lines = append(lines, full)
			continue
		}
		for start := 0; start < len(full.clusters); {
			if len(lines) >= maxAnnotationRichLines {
				return nil, fmt.Errorf("%w: shaped text line limit exceeded", ErrStreamLimitExceeded)
			}
			end, lastBreak := start, start
			advance := 0.0
			for end < len(full.clusters) {
				if err := s.ctx.Err(); err != nil {
					return nil, err
				}
				next := full.clusters[end].advance * size / 1000
				if end > start {
					next += ex.spacing + float64(full.clusters[end-1].words)*ex.wordSpacing
				}
				if (advance+next)*ex.hscale > width && end > start {
					break
				}
				advance += next
				last := full.runes[full.clusters[end].end-1]
				end++
				if unicode.IsSpace(last) && last != '\u00a0' && last != '\u2007' && last != '\u202f' {
					lastBreak = end
				}
			}
			if end < len(full.clusters) && lastBreak > start {
				end = lastBreak
			}
			var line *annotationShapedLine
			for {
				line, err = s.line(string(full.runes[full.clusters[start].start:full.clusters[end-1].end]), rtl)
				if err != nil {
					return nil, err
				}
				if end == start+1 || line.width(state, size) <= width {
					break
				}
				end--
			}
			lines = append(lines, line)
			start = end
		}
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	return lines, nil
}

// write 生成带字形定位和ActualText的横排外观，不改变源字体编码
// 入参: ctx 取消上下文, shape 整形后端, p 默认文字状态, resources 外观资源, content 外观内容
// 返回: error 整形、布局、超限或取消错误
func (v annotationShapedText) write(ctx context.Context, shape TextShaper, p *pageInterpreter, resources Dictionary, content *strings.Builder) error {
	limit := annotationRichContentLimit(p.reader)
	s := annotationShaper{ctx: ctx, shape: shape, font: p.state.font, cache: make(map[annotationShapeKey]*annotationShapedLine), entries: make(map[uint16]fontEncodedGlyph), maxBytes: limit}
	state := p.state
	ex := state.readExtra()
	width, height := v.frame.XMax-v.frame.XMin, v.frame.YMax-v.frame.YMin
	size := state.fontSize
	list := v.choice != nil && !v.choice.Combo
	if list && size == 0 {
		size = min(12, height)
	}
	if size == 0 {
		low, high := 0.0, height
		for range 32 {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidate := low + (high-low)/2
			lines, err := s.lines(v.text, state, candidate, width, v.multiline)
			if err != nil {
				return err
			}
			leading := ex.leading
			if leading <= 0 {
				leading = candidate * 1.2
			}
			fits := float64(len(lines)-1)*leading+candidate <= height
			for _, line := range lines {
				fits = fits && line.width(state, candidate) <= width
			}
			if fits {
				low = candidate
			} else {
				high = candidate
			}
		}
		size = low
		if size == 0 {
			size = min(12, height)
		}
	}
	if size <= 0 || math.IsNaN(size) || math.IsInf(size, 0) {
		return fmt.Errorf("invalid shaped font size")
	}
	leading := ex.leading
	if leading <= 0 {
		leading = size * 1.2
	}
	if leading <= 0 || math.IsNaN(leading) || math.IsInf(leading, 0) {
		return fmt.Errorf("invalid shaped text line spacing")
	}
	text := v.text
	if list {
		var err error
		text, err = annotationChoiceVisibleText(ctx, text, state, height)
		if err != nil {
			return err
		}
	}
	lines, err := s.lines(text, state, size, width, v.multiline && !list)
	if err != nil {
		return err
	}
	actual, err := EncodeTextString(text)
	if err != nil {
		return err
	}
	font, err := s.fontResource()
	if err != nil {
		return err
	}
	if font != nil {
		value, err := s.font.reader.Resolve(resources["Font"])
		if err != nil {
			return err
		}
		fonts, ok := value.(Dictionary)
		if value != nil && !ok {
			return fmt.Errorf("invalid shaped font resources")
		}
		fonts = maps.Clone(fonts)
		if fonts == nil {
			fonts = Dictionary{}
		}
		v.font = "Shaped"
		for i := 1; fonts[v.font] != nil; i++ {
			v.font = Name(fmt.Sprintf("Shaped%d", i))
		}
		fonts[v.font] = font.Dictionary
		resources["Font"] = fonts
	}
	content.WriteString("q\n")
	writeAnnotationOperation(content, "re W n", v.clip.XMin, v.clip.YMin, v.clip.XMax-v.clip.XMin, v.clip.YMax-v.clip.YMin)
	if list {
		content.WriteString("q\n")
		writeAnnotationOperation(content, "cm", v.matrix[:]...)
		for _, selected := range v.choice.Selected {
			if err := ctx.Err(); err != nil {
				return err
			}
			row := selected - v.choice.TopIndex
			if row >= 0 && row < len(lines) {
				top := v.frame.YMax - float64(row+1)*leading
				if !finiteFloats([]float64{v.frame.XMin, top, width, leading}) {
					return fmt.Errorf("shaped list selection background exceeds coordinate range")
				}
				content.WriteString("q 0.153 0.392 0.714 rg\n")
				writeAnnotationOperation(content, "re f Q", v.frame.XMin, top, width, leading)
				if content.Len() > limit {
					return fmt.Errorf("%w: shaped text appearance content limit exceeded", ErrStreamLimitExceeded)
				}
			}
		}
		content.WriteString("Q\n")
	}
	if !v.free {
		content.WriteString("/Tx BMC\n")
	}
	fmt.Fprintf(content, "/Span << /ActualText <%x> >> BDC\nBT\n0 g 0 G 1 w [] 0 d\n%s\n/%s ", []byte(actual), v.defaults, escapeAnnotationName(v.font))
	writeAnnotationOperation(content, "Tf", size)
	if content.Len() > limit {
		return fmt.Errorf("%w: shaped text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	baseline := v.frame.YMin + (height-size)/2 + size*.2 - ex.rise
	if v.multiline {
		baseline = v.frame.YMax - size - ex.rise
	}
	for i, line := range lines {
		if err := ctx.Err(); err != nil {
			return err
		}
		if list {
			content.WriteString("0 g\n" + v.defaults)
			fmt.Fprintf(content, "/%s ", escapeAnnotationName(v.font))
			writeAnnotationOperation(content, "Tf", size)
			if _, selected := slices.BinarySearch(v.choice.Selected, v.choice.TopIndex+i); selected {
				content.WriteString("1 g\n")
			}
			if content.Len() > limit {
				return fmt.Errorf("%w: shaped text appearance content limit exceeded", ErrStreamLimitExceeded)
			}
		}
		left := v.frame.XMin + float64(v.align)*(width-line.width(state, size))/2
		if err := s.writeLine(content, line, state, size, v.matrix, left, baseline-float64(i)*leading); err != nil {
			return err
		}
	}
	content.WriteString("ET\nEMC\n")
	if !v.free {
		content.WriteString("EMC\n")
	}
	content.WriteString("Q\n")
	if content.Len() > limit {
		return fmt.Errorf("%w: shaped text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	return ctx.Err()
}

// writeLine 按视觉位置写入整形字形，保留间距、偏移与原始文字矩阵
// 入参: content 外观内容, line 整形行, state 文字状态, size 字号, matrix 定位矩阵, left 左边界, baseline 基线
// 返回: error 定位、超限或取消错误
func (s *annotationShaper) writeLine(content *strings.Builder, line *annotationShapedLine, state graphicsState, size float64, matrix Matrix, left, baseline float64) error {
	ex := state.readExtra()
	extra := make([]float64, len(line.clusters))
	for _, cluster := range line.clusters {
		extra[cluster.visual] = ex.spacing + float64(cluster.words)*ex.wordSpacing
	}
	shift := 0.0
	for order, spacing := range extra {
		extra[order] = shift
		shift += spacing
	}
	for i, glyph := range line.glyphs {
		if i&255 == 0 {
			if err := s.ctx.Err(); err != nil {
				return err
			}
		}
		x := left + (glyph.X*size/1000+extra[glyph.VisualOrder])*ex.hscale
		y := baseline + glyph.Y*size/1000
		if err := writeAnnotationTextMatrix(content, matrix, x, y); err != nil {
			return err
		}
		fmt.Fprintf(content, "<%x> Tj\n", s.entries[glyph.ID].code)
		if s.maxBytes > 0 && content.Len() > s.maxBytes {
			return fmt.Errorf("%w: shaped text appearance content limit exceeded", ErrStreamLimitExceeded)
		}
	}
	return s.ctx.Err()
}
