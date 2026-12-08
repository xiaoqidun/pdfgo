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
	"math"
	"os"
)

// TilingPattern 保存平铺图案的单元几何及独立内容流
type TilingPattern struct {
	BBox           Rectangle
	Matrix         Matrix
	XStep          float64
	YStep          float64
	PaintType      int
	reader         *Reader
	page           *Page
	stream         *Stream
	resources      Dictionary
	pageResources  Dictionary
	data           []byte
	depth          int
	glyphStreams   []*Stream
	formStreams    []*Stream
	patternStreams []*Stream
	initial        graphicsState
	blendingSpace  *ColorSpace
	maskGroup      *Stream
	halftones      map[string]*Halftone
	empty          bool
}

// tilingPatternCache 按名称和流有界复用平铺图案，大流通过单槽共享避免重复解压与常驻滞留
type tilingPatternCache struct {
	byName   map[Name]*TilingPattern
	byStream map[*Stream]*TilingPattern
	last     *TilingPattern
	bytes    int64
}

// patternColorSpace 保存无色图案的底层分量数和颜色变换
type patternColorSpace struct {
	components int
	convert    func([]float64, Name) (Paint, error)
	invisible  bool
	blending   *ColorSpace
	separation *separationSpace
	deviceN    *deviceNSpace
	palette    *imagePalette
}

// SoftMask 保存透明度或亮度蒙版及其传递函数
type SoftMask struct {
	Subtype     Name
	ColorSpace  *ColorSpace
	Backdrop    []float64
	transfer    *gradientFunction
	interpreter pageInterpreter
	stream      *Stream
}

// patternBaseColorArgs 按底层颜色空间直接从值类型操作数解释无色图案的颜色分量，由调用方提供栈缓冲避免逃逸
// 入参: paint 当前画刷, space 底层色空间, args 颜色分量值类型操作数, intent 渲染意图, buf 调用方栈缓冲
// 返回: []float64 解析后的底层分量, error 分量或颜色转换错误
func patternBaseColorArgs(paint *Paint, space *patternColorSpace, args []contentArg, intent Name, buf *[8]float64) ([]float64, error) {
	var values []float64
	if buf != nil && space.components <= len(buf) {
		values = buf[:space.components]
	} else {
		values = make([]float64, space.components)
	}
	if err := contentArgsNumbersInto(args, values); err != nil {
		return nil, err
	}
	base, err := space.convert(values, intent)
	if err != nil {
		return nil, err
	}
	base.Alpha = paint.Alpha
	*paint = base
	return values, nil
}

// Walk 独立解释图案单元内容，保留图案边界与无色图案的基色
// 入参: ctx 取消上下文, base 无色图案基色, visitor 绘制访问器
// 返回: error 解析或访问错误
func (p *TilingPattern) Walk(ctx context.Context, base Paint, visitor Visitor) error {
	if p == nil || ctx == nil || p.reader == nil {
		return fmt.Errorf("invalid tiling pattern evaluation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.reader.isClosed() {
		return os.ErrClosed
	}
	if p.empty {
		return nil
	}
	for _, active := range p.patternStreams {
		if active == p.stream {
			if visitor.Warning == nil {
				return fmt.Errorf("recursive tiling pattern")
			}
			visitor.Warning(Diagnostic{Message: "recursive tiling pattern ignored"})
			return ctx.Err()
		}
	}
	if p.depth > 64 {
		return &UnsupportedError{Feature: "nested pattern depth"}
	}
	if visitor.Halftones == nil {
		visitor.Halftones = p.halftones
	}
	box := p.BBox
	clip := Path{Segments: []Segment{{"M", []Point{{box.XMin, box.YMin}}}, {"L", []Point{{box.XMax, box.YMin}}}, {"L", []Point{{box.XMax, box.YMax}}}, {"L", []Point{{box.XMin, box.YMax}}}, {"C", nil}}}
	child := pageInterpreter{reader: p.reader, page: p.page, stream: p.stream, resources: p.resources, pageResources: p.pageResources, visitor: visitor, ctx: ctx, textMatrix: Identity(), lineMatrix: Identity(), depth: p.depth, uncoloredPattern: p.PaintType == 2, patternMatrix: Identity(), bounds: box}
	child.glyphStreams = p.glyphStreams
	child.formStreams = p.formStreams
	child.patternStreams = append(append([]*Stream(nil), p.patternStreams...), p.stream)
	child.blendingSpace, child.maskGroup = p.blendingSpace, p.maskGroup
	child.state = p.initial
	child.state.matrix = Identity()
	child.state.style.Clips = []Path{clip}
	if p.PaintType == 2 {
		base.Tiling, base.Axial, base.Radial, base.Mesh, base.Function, base.Shading = nil, nil, nil, nil, nil, nil
		base.Alpha = 1
		child.state.style.Fill, child.state.style.Stroke = base, base
		child.state.fillSpace, child.state.strokeSpace = "DeviceRGB", "DeviceRGB"
		child.state.fillICC, child.state.strokeICC = nil, nil
		child.state.fillICCValues, child.state.strokeICCValues = [4]float64{}, [4]float64{}
		child.state.fillSeparation, child.state.strokeSeparation = nil, nil
		child.state.fillDeviceN, child.state.strokeDeviceN = nil, nil
		child.state.fillColor, child.state.strokeColor = nil, nil
		child.state.fillPatternBase, child.state.strokePatternBase = nil, nil
	}
	return child.run(p.data)
}

// patternInitialState 继承父内容流初始状态，透明参数使用组默认值
// 返回: graphicsState 图案初始状态
func (p *pageInterpreter) patternInitialState() graphicsState {
	state := graphicsState{matrix: Identity(), hscale: 1, fillSpace: "DeviceGray", strokeSpace: "DeviceGray", style: Style{Fill: Paint{SourceSpace: "DeviceGray", Alpha: 1}, Stroke: Paint{SourceSpace: "DeviceGray", Alpha: 1}, LineWidth: 1, MiterLimit: 10}}
	if p.patternState != nil {
		state = *p.patternState
	}
	state.style.Fill.Alpha, state.style.Stroke.Alpha = 1, 1
	state.style.BlendMode = "Normal"
	state.style.SoftMask = nil
	state.style.AlphaIsShape = false
	return state
}

// tilingPattern 在当前内容流内复用平铺图案，着色图案交由shadingPattern处理
// 入参: name 图案资源名
// 返回: *TilingPattern 平铺图案, error 解析错误
func (p *pageInterpreter) tilingPattern(name Name) (*TilingPattern, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if p.reader.isClosed() {
		return nil, os.ErrClosed
	}
	if p.tilings != nil {
		if pattern := p.tilings.byName[name]; pattern != nil {
			return pattern, nil
		}
	}
	object, err := p.resource("Pattern", name)
	if err != nil {
		return nil, err
	}
	value, err := p.reader.Resolve(object)
	if err != nil {
		return nil, err
	}
	var dict Dictionary
	if stream, ok := value.(*Stream); ok {
		dict = stream.Dictionary
	} else if v, ok := value.(Dictionary); ok {
		dict = v
	} else {
		return nil, fmt.Errorf("invalid pattern resource")
	}
	kind, err := p.reader.Resolve(dict["PatternType"])
	if err != nil {
		return nil, err
	}
	if kind == Integer(2) {
		return nil, nil
	}
	stream, ok := value.(*Stream)
	if !ok || kind != Integer(1) {
		return nil, &UnsupportedError{Feature: "pattern type"}
	}
	value, err = p.reader.Resolve(dict["PaintType"])
	if err != nil {
		return nil, err
	}
	paintType, ok := value.(Integer)
	if !ok || paintType != 1 && paintType != 2 {
		return nil, fmt.Errorf("invalid tiling pattern paint type")
	}
	for _, active := range p.patternStreams {
		if active == stream {
			if p.visitor.Warning == nil {
				return nil, fmt.Errorf("recursive tiling pattern")
			}
			p.visitor.Warning(Diagnostic{Message: "recursive tiling pattern ignored"})
			if err := p.ctx.Err(); err != nil {
				return nil, err
			}
			return &TilingPattern{Matrix: Identity(), XStep: 1, YStep: 1, PaintType: int(paintType), reader: p.reader, page: p.page, stream: stream, depth: p.depth + 1, glyphStreams: p.glyphStreams, formStreams: p.formStreams, patternStreams: p.patternStreams, empty: true}, nil
		}
	}
	if p.tilings != nil {
		if cached := p.tilings.byStream[stream]; cached != nil {
			if len(p.tilings.byName) < 1024 {
				if p.tilings.byName == nil {
					p.tilings.byName = make(map[Name]*TilingPattern)
				}
				p.tilings.byName[name] = cached
			}
			return cached, nil
		}
		if p.tilings.last != nil && p.tilings.last.stream == stream {
			return p.tilings.last, nil
		}
	}
	value, err = p.reader.Resolve(dict["TilingType"])
	if err != nil {
		return nil, err
	}
	if tiling, ok := value.(Integer); !ok || tiling < 1 || tiling > 3 {
		return nil, fmt.Errorf("invalid tiling pattern type")
	}
	box, err := p.reader.rectangle(dict["BBox"])
	if err != nil {
		return nil, err
	}
	xstep, err := p.reader.number(dict["XStep"])
	if err != nil {
		return nil, err
	}
	ystep, err := p.reader.number(dict["YStep"])
	if err != nil {
		return nil, err
	}
	empty := false
	if (xstep == 0 || ystep == 0) && (box.XMin == box.XMax || box.YMin == box.YMax) && p.visitor.Warning != nil && !math.IsNaN(xstep) && !math.IsNaN(ystep) && !math.IsInf(xstep, 0) && !math.IsInf(ystep, 0) {
		empty = true
		xstep, ystep = 1, 1
		p.visitor.Warning(Diagnostic{Message: "zero-step tiling pattern with empty bounding box retained as empty paint"})
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
	}
	if xstep == 0 || ystep == 0 || math.IsNaN(xstep) || math.IsNaN(ystep) || math.IsInf(xstep, 0) || math.IsInf(ystep, 0) {
		return nil, fmt.Errorf("invalid tiling pattern step")
	}
	matrix := Identity()
	value, err = p.reader.Resolve(dict["Matrix"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		values, err := p.reader.numberArray(value, 6)
		if err != nil {
			return nil, err
		}
		matrix = Matrix(values)
	}
	matrix = p.patternMatrix.Mul(matrix)
	for _, value := range matrix {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("invalid tiling pattern matrix")
		}
	}
	resources, err := p.reader.Resolve(dict["Resources"])
	if err != nil {
		return nil, err
	}
	var resourceDict Dictionary
	if resources != nil {
		resourceDict, ok = resources.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid tiling pattern resources")
		}
	}
	var data []byte
	if !empty {
		data, _, err = p.formData(stream)
		if err != nil {
			return nil, err
		}
	}
	pattern := &TilingPattern{BBox: box, Matrix: matrix, XStep: xstep, YStep: ystep, PaintType: int(paintType), reader: p.reader, resources: resourceDict, pageResources: p.pageResources, data: data, depth: p.depth + 1, glyphStreams: p.glyphStreams, formStreams: p.formStreams, patternStreams: p.patternStreams, initial: p.patternInitialState(), blendingSpace: p.blendingSpace, maskGroup: p.maskGroup, halftones: p.visitor.Halftones, empty: empty}
	pattern.page, pattern.stream = p.page, stream
	if p.tilings == nil {
		p.tilings = &tilingPatternCache{}
	}
	budget := int64(formCacheLimit)
	if maxBytes, _ := effectiveStreamLimits(p.reader, nil); maxBytes > 0 && maxBytes < budget {
		budget = maxBytes
	}
	cost := int64(len(data)) + 256
	if len(p.tilings.byStream) < 1024 && cost <= budget-p.tilings.bytes {
		if p.tilings.byStream == nil {
			p.tilings.byStream = make(map[*Stream]*TilingPattern)
		}
		p.tilings.byStream[stream] = pattern
		p.tilings.bytes += cost
		if len(p.tilings.byName) < 1024 {
			if p.tilings.byName == nil {
				p.tilings.byName = make(map[Name]*TilingPattern)
			}
			p.tilings.byName[name] = pattern
		}
	} else {
		p.tilings.last = pattern
	}
	return pattern, nil
}

// readPatternBaseContext 在取消上下文内读取无色图案的设备、校准、索引或专色空间
// 入参: ctx 取消上下文, object 底层颜色空间
// 返回: *patternColorSpace 颜色变换, error 解析或取消错误
func (r *Reader) readPatternBaseContext(ctx context.Context, object Object) (*patternColorSpace, error) {
	return r.readPatternColorSpaceContext(ctx, object, false)
}

// readPatternColorSpaceContext 在取消上下文内读取原始或已按资源校验的图案基础空间
// 入参: ctx 取消上下文, object 基础空间, effective 是否已按资源校验并替换
// 返回: *patternColorSpace 分量数及颜色变换, error 颜色空间或取消错误
func (r *Reader) readPatternColorSpaceContext(ctx context.Context, object Object, effective bool) (*patternColorSpace, error) {
	ctx, _, err := consumeColorParseNode(ctx)
	if err != nil {
		return nil, err
	}
	object, err = r.resolveColorSpace(object)
	if err != nil {
		return nil, err
	}
	if array, ok := object.(Array); ok && len(array) > 0 {
		switch array[0] {
		case Name("Separation"):
			space, err := r.readSeparationSpaceContext(ctx, array, effective, r.colorProfileDepth)
			if err != nil {
				return nil, err
			}
			return &patternColorSpace{
				components: 1,
				convert: func(values []float64, intent Name) (Paint, error) {
					paint, err := space.paint(values[0], intent)
					paint.Alpha = 1
					return paint, err
				},
				invisible:  space.name == "None" || space.none,
				separation: space,
			}, nil
		case Name("DeviceN"):
			space, err := r.readDeviceNSpaceContext(ctx, array, effective, r.colorProfileDepth)
			if err != nil {
				return nil, err
			}
			return &patternColorSpace{
				components: space.components,
				convert: func(values []float64, intent Name) (Paint, error) {
					paint, err := space.paint(values, intent)
					paint.Alpha = 1
					return paint, err
				},
				invisible: space.none,
				deviceN:   space,
			}, nil
		case Name("Lab"):
			lab, err := r.readLab(array)
			if err != nil {
				return nil, err
			}
			space := &graphicsColorSpace{lab: lab, displaySpace: ColorSpace{Model: "DeviceRGB", mapped: true}}
			return &patternColorSpace{
				components: 3,
				convert: func(values []float64, _ Name) (Paint, error) {
					paint, err := space.paint(values)
					paint.Alpha = 1
					return paint, err
				},
			}, nil
		case Name("Indexed"):
			image := &Image{reader: r, ColorSpace: array, Stream: &Stream{Dictionary: Dictionary{}}, Warning: r.warning, effectiveColorSpace: effective}
			palette, err := image.paletteContext(ctx)
			if err != nil {
				return nil, err
			}
			return &patternColorSpace{
				components: 1,
				convert: func(values []float64, intent Name) (Paint, error) {
					index := int(math.Round(math.Max(0, math.Min(float64(len(palette.colors)-1), values[0]))))
					color := palette.colors[index]
					paint := Paint{SourceSpace: "Indexed", RGB: [3]float64{float64(color.R) / 65535, float64(color.G) / 65535, float64(color.B) / 65535}, Alpha: float64(color.A) / 65535, None: color.A == 0, Space: palette.space, Values: palette.values[index], Process: palette.process}
					if palette.colorants != nil {
						paint.Colorant = newColorantPaint(palette.colorants, palette.tints[index])
					}
					if palette.space != nil {
						if palette.space.Model == "DeviceCMYK" && palette.space.profile == nil {
							cmyk := paint.Values
							paint.CMYK = &cmyk
						}
						var err error
						paint.RGB, err = palette.space.SRGB(paint.Values[:palette.space.Components()], intent)
						return paint, err
					}
					return paint, nil
				},
				invisible: palette.colors[0].A == 0,
				palette:   palette,
			}, nil
		}
	}
	space, err := r.readEffectiveColorSpaceContext(ctx, object, effective)
	if err != nil {
		return nil, err
	}
	source := space.Model
	if array, ok := object.(Array); ok && len(array) != 0 {
		source, _ = array[0].(Name)
	}
	return &patternColorSpace{
		components: space.Components(),
		convert: func(values []float64, intent Name) (Paint, error) {
			if space.profile != nil && space.profile.alternate != nil {
				paint, err := space.profile.paint(values, intent)
				paint.Alpha = 1
				return paint, err
			}
			paint := Paint{SourceSpace: source, Space: space, Alpha: 1}
			if space.profile != nil {
				paint.Values = space.profile.normalize(values)
			} else {
				for i, value := range values {
					paint.Values[i] = math.Max(0, math.Min(1, value))
				}
			}
			var err error
			paint.RGB, err = space.SRGB(paint.Values[:space.Components()], intent)
			if space.Model == "DeviceCMYK" && !space.Calibrated() {
				values := paint.Values
				paint.CMYK = &values
			}
			return paint, err
		},
		invisible: space.profile != nil && space.profile.alternate != nil && space.profile.alternate.invisible,
		blending:  space,
	}, nil
}

// HasTransfer 返回蒙版是否定义了自定义传递函数
// 返回: bool 存在自定义传递函数时为真
func (m *SoftMask) HasTransfer() bool {
	return m != nil && m.transfer != nil
}

// Transfer 将蒙版透明度或亮度映射到最终不透明度
// 入参: value 蒙版采样值
// 返回: float64 限定在零至一之间的不透明度, error 传递函数错误
func (m *SoftMask) Transfer(value float64) (float64, error) {
	if m == nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("invalid mask transfer input")
	}
	value = math.Max(0, math.Min(1, value))
	if m.transfer == nil {
		return value, nil
	}
	values, err := m.transfer.evaluate(value)
	if err != nil {
		return 0, err
	}
	value = values[0]
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("invalid mask transfer result")
	}
	return math.Max(0, math.Min(1, value)), nil
}

// Walk 使用取消上下文访问蒙版图元，坐标与引用蒙版的页面一致，不修改原始解析状态
// 入参: ctx 取消上下文, visitor 蒙版图元访问器
// 返回: error 解析、访问或取消错误
func (m *SoftMask) Walk(ctx context.Context, visitor Visitor) error {
	if ctx == nil {
		return fmt.Errorf("invalid soft mask context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m == nil || m.stream == nil || m.interpreter.reader == nil {
		return fmt.Errorf("invalid soft mask group")
	}
	if m.interpreter.reader.isClosed() {
		return os.ErrClosed
	}
	p := m.interpreter
	p.ctx = ctx
	if visitor.MarkedContent == nil {
		visitor.MarkedContent = p.visitor.MarkedContent
	}
	if visitor.OptionalContent == nil {
		visitor.OptionalContent = p.visitor.OptionalContent
	}
	if visitor.Reference == nil {
		visitor.Reference = p.visitor.Reference
	}
	if visitor.ColorantDevice == nil {
		visitor.ColorantDevice = p.visitor.ColorantDevice
	}
	if visitor.Halftones == nil {
		visitor.Halftones = p.visitor.Halftones
	}
	if visitor.PostScript == nil {
		visitor.PostScript = p.visitor.PostScript
	}
	if visitor.Warning == nil {
		visitor.Warning = p.visitor.Warning
	}
	p.visitor = visitor
	p.maskGroup = m.stream
	if err := p.initFormDefaultColors(m.stream); err != nil {
		return err
	}
	return p.form(m.stream)
}

// readSoftMask 读取蒙版颜色空间、背景及图形并在同次遍历作用域内按规范键复用不可变SoftMask实例
// 入参: value 蒙版字典
// 返回: *SoftMask 蒙版信息, error 错误信息
func (p *pageInterpreter) readSoftMask(value Object) (*SoftMask, error) {
	dict, ok := value.(Dictionary)
	if !ok {
		return nil, &UnsupportedError{Feature: "soft mask subtype"}
	}
	v, err := p.reader.Resolve(dict["S"])
	if err != nil {
		return nil, err
	}
	subtype, ok := v.(Name)
	if !ok || subtype != Name("Luminosity") && subtype != Name("Alpha") {
		return nil, &UnsupportedError{Feature: "soft mask subtype"}
	}
	v, err = p.reader.Resolve(dict["G"])
	if err != nil {
		return nil, err
	}
	stream, ok := v.(*Stream)
	if !ok || stream == nil {
		return nil, fmt.Errorf("invalid soft mask group")
	}
	walk := p.ensureWalkState()
	dictPtr := pinWalkDict(walk, dict)
	pageResPtr := pinWalkDict(walk, p.pageResources)
	cacheKey := softMaskCacheKey{
		reader:           p.reader,
		dictPtr:          dictPtr,
		stream:           stream,
		subtype:          subtype,
		matrix:           p.state.matrix,
		bounds:           p.bounds,
		pageResPtr:       pageResPtr,
		blendingSpace:    p.blendingSpace,
		maskGroup:        p.maskGroup,
		opaqueGroup:      p.opaqueGroup,
		uncoloredPattern: p.uncoloredPattern,
		uncoloredType3:   p.uncoloredType3,
		depth:            p.depth,
		hasWarning:       p.visitor.Warning != nil,
	}
	canCache := dictPtr != 0 && len(p.formStreams) == 0 && len(p.glyphStreams) == 0 && len(p.patternStreams) == 0
	if canCache && walk.softMasks != nil {
		if cached := walk.softMasks[cacheKey]; cached != nil {
			return cached, nil
		}
	}
	v, err = p.reader.Resolve(stream.Dictionary["Subtype"])
	if err != nil {
		return nil, err
	}
	if v != Name("Form") {
		return nil, fmt.Errorf("invalid soft mask group")
	}
	v, err = p.reader.Resolve(stream.Dictionary["Group"])
	if err != nil {
		return nil, err
	}
	group, ok := v.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid soft mask transparency group")
	}
	v, err = p.reader.Resolve(group["S"])
	if err != nil {
		return nil, err
	}
	if v != Name("Transparency") {
		return nil, fmt.Errorf("invalid soft mask transparency group")
	}
	m := &SoftMask{Subtype: subtype, interpreter: *p, stream: stream}
	m.interpreter.resetTransient()
	m.interpreter.state = graphicsState{
		matrix:      p.state.matrix,
		hscale:      1,
		fillSpace:   "DeviceGray",
		strokeSpace: "DeviceGray",
		style: Style{
			Fill:       Paint{SourceSpace: "DeviceGray", Space: &ColorSpace{Model: "DeviceGray"}, Alpha: 1},
			Stroke:     Paint{SourceSpace: "DeviceGray", Space: &ColorSpace{Model: "DeviceGray"}, Alpha: 1},
			LineWidth:  1,
			MiterLimit: 10,
			BlendMode:  "Normal",
		},
	}
	v, err = p.reader.Resolve(group["CS"])
	if err != nil {
		return nil, err
	}
	if v != nil {
		resources := p.pageResources
		object, err := p.reader.Resolve(stream.Dictionary["Resources"])
		if err != nil {
			return nil, err
		}
		if object != nil {
			var ok bool
			resources, ok = object.(Dictionary)
			if !ok {
				return nil, fmt.Errorf("invalid soft mask resources")
			}
		}
		m.ColorSpace, err = p.reader.resourceBlendingSpaceContext(p.ctx, v, resources)
		if err != nil {
			return nil, err
		}
	} else if m.Subtype == "Luminosity" {
		return nil, fmt.Errorf("missing luminosity mask color space")
	}
	if m.ColorSpace != nil {
		m.Backdrop = make([]float64, m.ColorSpace.Components())
		if m.ColorSpace.Model == "DeviceCMYK" {
			m.Backdrop[3] = 1
		}
		if profile := m.ColorSpace.profile; profile != nil {
			values := profile.normalize(m.Backdrop)
			copy(m.Backdrop, values[:])
		}
	}
	if m.Subtype == "Luminosity" {
		v, err := p.reader.Resolve(dict["BC"])
		if err != nil {
			return nil, err
		}
		if v != nil {
			n, err := p.reader.numberArray(v, m.ColorSpace.Components())
			if err != nil {
				return nil, err
			}
			if profile := m.ColorSpace.profile; profile != nil {
				ranges := profile.sourceRanges()
				for i, value := range n {
					if math.IsNaN(value) || math.IsInf(value, 0) || value < ranges[2*i] || value > ranges[2*i+1] {
						return nil, fmt.Errorf("invalid soft mask backdrop")
					}
				}
				values := profile.normalize(n)
				copy(n, values[:])
			}
			if m.ColorSpace.validate(n) != nil {
				return nil, fmt.Errorf("invalid soft mask backdrop")
			}
			m.Backdrop = n
		}
	}
	transfer, err := p.reader.Resolve(dict["TR"])
	if err != nil {
		return nil, err
	}
	if transfer != nil && transfer != Name("Identity") {
		m.transfer, err = p.reader.readGradientFunctionContext(p.ctx, transfer, 1, 0)
		if err != nil {
			return nil, err
		}
	}
	if canCache && len(walk.softMasks) < 256 {
		if walk.softMasks == nil {
			walk.softMasks = make(map[softMaskCacheKey]*SoftMask, 8)
		}
		walk.softMasks[cacheKey] = m
	}
	return m, nil
}
