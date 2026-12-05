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
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"strings"
)

// ErrDestinationNotFound 表示命名目标在文档目标表中不存在
var ErrDestinationNotFound = errors.New("destination not found")

// ErrInvalidDestination 表示目标结构或参数不符合标准，不包含读取和取消错误
var ErrInvalidDestination = errors.New("invalid destination")

// ErrInvalidAnnotationAppearance 表示所选注解外观结构无效，不包含读取和取消错误
var ErrInvalidAnnotationAppearance = errors.New("invalid annotation appearance stream")

// Annotation 保存注解类型、区域及原始字典，不执行动作
type Annotation struct {
	Reference  Reference
	Subtype    Name
	Rect       Rectangle
	Dictionary Dictionary
}

// PopupAnnotation 保存弹出批注及其父批注引用，Dictionary中的文字信息已按父批注覆盖
type PopupAnnotation struct {
	Annotation
	Parent Reference
	Open   bool
}

// Destination 保存文档内目标，空参数表示保持阅读器当前值
type Destination struct {
	Page       Reference
	Mode       Name
	Parameters Array
}

// IsStandard 判断注解类型是否由PDF标准定义，不表示交互能力已实现
// 返回: bool 标准类型
func (a Annotation) IsStandard() bool {
	switch a.Subtype {
	case "Text", "Link", "FreeText", "Line", "Square", "Circle", "Polygon", "PolyLine", "Highlight", "Underline", "Squiggly", "StrikeOut", "Caret", "Ink", "Stamp", "Popup", "FileAttachment", "Sound", "Movie", "Widget", "Screen", "PrinterMark", "TrapNet", "Watermark", "3D", "Redact", "RichMedia", "Projection":
		return true
	}
	return false
}

// ReadAnnotationFlags 读取非负注解标志，未提供或空值按零处理
// 入参: annotation 注解信息
// 返回: int64 标志位, error 类型或引用错误
func (r *Reader) ReadAnnotationFlags(annotation Annotation) (int64, error) {
	value, err := r.Resolve(annotation.Dictionary["F"])
	if err != nil || value == nil {
		return 0, err
	}
	flags, ok := value.(Integer)
	if !ok || flags < 0 {
		return 0, fmt.Errorf("invalid annotation flags")
	}
	return int64(flags), nil
}

// ReadPopupAnnotation 读取弹出批注，继承父批注的Contents、M、C和T，不执行界面操作
// 入参: object 弹出批注字典或间接引用
// 返回: PopupAnnotation 弹出批注信息, error 解析错误
func (r *Reader) ReadPopupAnnotation(object Object) (PopupAnnotation, error) {
	var popup PopupAnnotation
	value, err := r.Resolve(object)
	if err != nil {
		return popup, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return popup, fmt.Errorf("invalid popup annotation")
	}
	subtype, err := r.Resolve(dict["Subtype"])
	if err != nil {
		return popup, err
	}
	if subtype != Name("Popup") {
		return popup, fmt.Errorf("invalid popup annotation")
	}
	popup.Reference, _ = object.(Reference)
	popup.Subtype = "Popup"
	popup.Rect, err = r.annotationRectangle(dict, "Popup")
	if err != nil {
		return popup, err
	}
	popup.Dictionary = maps.Clone(dict)
	if value, err = r.Resolve(dict["Open"]); err != nil {
		return popup, err
	} else if value != nil {
		open, ok := value.(Boolean)
		if !ok {
			return popup, fmt.Errorf("invalid popup open state")
		}
		popup.Open = bool(open)
	}
	if dict["Parent"] != nil {
		parent, ok := dict["Parent"].(Reference)
		if !ok {
			return popup, fmt.Errorf("invalid popup parent reference")
		}
		value, err = r.Resolve(parent)
		if err != nil {
			return popup, err
		}
		if value == nil {
			return popup, nil
		}
		parentDict, ok := value.(Dictionary)
		if !ok {
			return popup, fmt.Errorf("invalid popup parent annotation")
		}
		subtype, err := r.Resolve(parentDict["Subtype"])
		if err != nil {
			return popup, err
		}
		if subtype == Name("Popup") {
			return popup, fmt.Errorf("invalid popup parent annotation")
		}
		if _, ok := subtype.(Name); !ok {
			return popup, fmt.Errorf("invalid popup parent subtype")
		}
		popup.Parent = parent
		for _, key := range []Name{"Contents", "M", "C", "T"} {
			delete(popup.Dictionary, key)
			if value := parentDict[key]; value != nil {
				popup.Dictionary[key] = value
			}
		}
	}
	return popup, nil
}

// Annotations 按页面顺序读取注解，外观和动作由调用方解释
// 返回: []Annotation 注解信息, error 错误信息
func (p *Page) Annotations() ([]Annotation, error) {
	return p.AnnotationsContext(context.Background())
}

// AnnotationsContext 按页面顺序读取注解，取消或解析失败时不返回部分结果
// 入参: ctx 取消上下文
// 返回: []Annotation 注解信息, error 错误信息
func (p *Page) AnnotationsContext(ctx context.Context) ([]Annotation, error) {
	if p == nil || p.reader == nil || ctx == nil {
		return nil, fmt.Errorf("invalid annotation context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.reader.isClosed() {
		return nil, os.ErrClosed
	}
	value, err := p.reader.Resolve(p.Dictionary["Annots"])
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if value == nil {
		return nil, nil
	}
	array, ok := value.(Array)
	if !ok {
		return nil, fmt.Errorf("invalid page annotations")
	}
	result := make([]Annotation, 0, len(array))
	for _, object := range array {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := p.reader.Resolve(object)
		if err != nil {
			return nil, err
		}
		dict, ok := value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid annotation dictionary")
		}
		value, err = p.reader.Resolve(dict["Subtype"])
		if err != nil {
			return nil, err
		}
		subtype, ok := value.(Name)
		if !ok {
			return nil, fmt.Errorf("missing annotation subtype")
		}
		box, err := p.reader.annotationRectangle(dict, subtype)
		if err != nil {
			return nil, err
		}
		reference, _ := object.(Reference)
		result = append(result, Annotation{Reference: reference, Subtype: subtype, Rect: box, Dictionary: dict})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// annotationRectangle 读取注解矩形，诊断模式保留缺少区域的非可视弹窗
// 入参: dict 原始注解字典, subtype 已解析的注解类型
// 返回: Rectangle 注解区域，缺失弹窗区域时为空, error 矩形或引用错误
func (r *Reader) annotationRectangle(dict Dictionary, subtype Name) (Rectangle, error) {
	value, err := r.Resolve(dict["Rect"])
	if err != nil {
		return Rectangle{}, err
	}
	if value == nil && subtype == "Popup" && r.warning != nil {
		r.warning(Diagnostic{Message: "PDF Popup annotation has no Rect; nonvisual popup data retained without a display region"})
		return Rectangle{}, nil
	}
	return r.rectangle(value)
}

// ReadAnnotationAppearance 读取已有的正常外观，按AS选择状态，不生成或解码外观
// 入参: annotation 注解
// 返回: *Stream 表单外观，未提供或状态不存在时为空, error 类型或引用错误
func (r *Reader) ReadAnnotationAppearance(annotation Annotation) (*Stream, error) {
	value, err := r.Resolve(annotation.Dictionary["AP"])
	if err != nil || value == nil {
		return nil, err
	}
	appearance, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("%w: dictionary", ErrInvalidAnnotationAppearance)
	}
	stream, err := r.annotationAppearanceStream(appearance, annotation.Dictionary["AS"])
	if err != nil || stream == nil {
		return nil, err
	}
	subtype, err := r.Resolve(stream.Dictionary["Subtype"])
	if err != nil {
		return nil, err
	}
	if subtype != Name("Form") {
		return nil, fmt.Errorf("%w: subtype", ErrInvalidAnnotationAppearance)
	}
	return stream, nil
}

// annotationAppearanceStream 从正常外观字典选择状态，不解码流内容
// 入参: appearance 外观字典, selected 当前状态
// 返回: *Stream 已选流，状态不存在时为空, error 类型或引用错误
func (r *Reader) annotationAppearanceStream(appearance Dictionary, selected Object) (*Stream, error) {
	value, err := r.Resolve(appearance["N"])
	if err != nil {
		return nil, err
	}
	if states, ok := value.(Dictionary); ok {
		selected, err := r.Resolve(selected)
		if err != nil {
			return nil, err
		}
		state, ok := selected.(Name)
		if !ok {
			return nil, fmt.Errorf("%w: missing state", ErrInvalidAnnotationAppearance)
		}
		value, err = r.Resolve(states[state])
		if err != nil || value == nil {
			return nil, err
		}
	}
	stream, ok := value.(*Stream)
	if !ok || stream == nil {
		return nil, ErrInvalidAnnotationAppearance
	}
	return stream, nil
}

// annotationAppearanceTransform 校验外观流边界与矩阵并计算映射到注解区域的变换与包围盒
// 入参: stream 外观流, rect 注解区域, noRotate 是否应用页面逆向旋转补偿, rotation 页面旋转角度
// 返回: Matrix 页面映射变换, Rectangle 变换后包围盒, error 读取或无效外观错误
func (r *Reader) annotationAppearanceTransform(stream *Stream, rect Rectangle, noRotate bool, rotation int) (Matrix, Rectangle, error) {
	if rect.XMin > rect.XMax {
		rect.XMin, rect.XMax = rect.XMax, rect.XMin
	}
	if rect.YMin > rect.YMax {
		rect.YMin, rect.YMax = rect.YMax, rect.YMin
	}
	bboxValue, err := r.Resolve(stream.Dictionary["BBox"])
	if err != nil {
		return Matrix{}, Rectangle{}, err
	}
	box, err := r.rectangle(bboxValue)
	if err != nil {
		if isFatalReaderError(err) {
			return Matrix{}, Rectangle{}, err
		}
		return Matrix{}, Rectangle{}, fmt.Errorf("%w: invalid appearance bounds", ErrInvalidAnnotationAppearance)
	}
	matrix := Identity()
	value, err := r.Resolve(stream.Dictionary["Matrix"])
	if err != nil {
		return Matrix{}, Rectangle{}, err
	}
	if value != nil {
		values, err := r.numberArray(value, 6)
		if err != nil {
			if isFatalReaderError(err) {
				return Matrix{}, Rectangle{}, err
			}
			return Matrix{}, Rectangle{}, fmt.Errorf("%w: invalid appearance matrix", ErrInvalidAnnotationAppearance)
		}
		matrix = Matrix(values)
	}
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, point := range []Point{{box.XMin, box.YMin}, {box.XMax, box.YMin}, {box.XMax, box.YMax}, {box.XMin, box.YMax}} {
		point = matrix.Apply(point)
		minX, minY = math.Min(minX, point.X), math.Min(minY, point.Y)
		maxX, maxY = math.Max(maxX, point.X), math.Max(maxY, point.Y)
	}
	if math.IsInf(minX, 0) || math.IsInf(minY, 0) || math.IsInf(maxX, 0) || math.IsInf(maxY, 0) || math.IsNaN(minX) || math.IsNaN(minY) || math.IsNaN(maxX) || math.IsNaN(maxY) || minX == maxX || minY == maxY {
		return Matrix{}, Rectangle{}, fmt.Errorf("%w: invalid appearance bounds", ErrInvalidAnnotationAppearance)
	}
	target := rect
	bounds := rect
	var compensate Matrix
	rotated := false
	if noRotate {
		w, h := rect.XMax-rect.XMin, rect.YMax-rect.YMin
		switch (rotation%360 + 360) % 360 {
		case 90:
			target = Rectangle{0, 0, w, h}
			compensate = Matrix{0, 1, -1, 0, rect.XMin + h, rect.YMax}
			bounds = Rectangle{rect.XMin, rect.YMax, rect.XMin + h, rect.YMax + w}
			rotated = true
		case 180:
			target = Rectangle{0, 0, w, h}
			compensate = Matrix{-1, 0, 0, -1, rect.XMin, rect.YMax + h}
			bounds = Rectangle{rect.XMin - w, rect.YMax, rect.XMin, rect.YMax + h}
			rotated = true
		case 270:
			target = Rectangle{0, 0, w, h}
			compensate = Matrix{0, -1, 1, 0, rect.XMin - h, rect.YMax}
			bounds = Rectangle{rect.XMin - h, rect.YMax - w, rect.XMin, rect.YMax}
			rotated = true
		}
	}
	scaleX, scaleY := (target.XMax-target.XMin)/(maxX-minX), (target.YMax-target.YMin)/(maxY-minY)
	tx, ty := target.XMin-minX*scaleX, target.YMin-minY*scaleY
	if math.IsInf(scaleX, 0) || math.IsNaN(scaleX) || scaleX == 0 || math.IsInf(scaleY, 0) || math.IsNaN(scaleY) || scaleY == 0 || math.IsInf(tx, 0) || math.IsNaN(tx) || math.IsInf(ty, 0) || math.IsNaN(ty) {
		return Matrix{}, Rectangle{}, fmt.Errorf("%w: invalid appearance transform", ErrInvalidAnnotationAppearance)
	}
	transform := Matrix{scaleX, 0, 0, scaleY, tx, ty}
	if rotated {
		transform = compensate.Mul(transform)
		if !matrixFinite(transform) || !rectFinite(bounds) {
			return Matrix{}, Rectangle{}, fmt.Errorf("%w: invalid appearance transform", ErrInvalidAnnotationAppearance)
		}
	}
	return transform, bounds, nil
}

// WalkAnnotationAppearance 解释注解当前外观并映射到页面用户空间
// Warning非空时按控件属性恢复结构无效的外观，保留原始字典并报告原因
// 入参: ctx 取消上下文, page 所在页面, annotation 注解, visitor 图元访问器
// 返回: error 外观缺失、解析或访问错误
func (r *Reader) WalkAnnotationAppearance(ctx context.Context, page *Page, annotation Annotation, visitor Visitor) error {
	return r.walkAnnotationAppearance(ctx, page, annotation, visitor, nil)
}

// walkAnnotationAppearance 在页面或引用表单坐标中解释注解外观
// 入参: ctx 取消上下文, page 所在页面, annotation 注解, visitor 图元访问器, parent 引用表单状态，可为空
// 返回: error 外观或访问错误
func (r *Reader) walkAnnotationAppearance(ctx context.Context, page *Page, annotation Annotation, visitor Visitor, parent *pageInterpreter) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid annotation context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if page == nil || page.reader != r {
		return fmt.Errorf("page belongs to another reader")
	}
	flags, err := r.ReadAnnotationFlags(annotation)
	if err != nil {
		return err
	}
	if !annotation.IsStandard() && flags&1 != 0 {
		return ctx.Err()
	}
	optional, err := r.Resolve(annotation.Dictionary["OC"])
	if err != nil {
		return err
	}
	if optional != nil {
		object := annotation.Dictionary["OC"]
		var show bool
		if visitor.OptionalContent != nil {
			show, err = visitor.OptionalContent(object)
		} else {
			show, err = r.optionalContentVisibleContext(ctx, object)
		}
		if err != nil || !show {
			return err
		}
	}
	if annotation.Rect.XMin == annotation.Rect.XMax || annotation.Rect.YMin == annotation.Rect.YMax {
		return ctx.Err()
	}
	if annotation.Subtype == "Popup" {
		_, err := r.ReadPopupAnnotation(annotation.Dictionary)
		return err
	}
	if annotation.Subtype == "Projection" {
		if _, err := r.ReadProjectionAnnotation(annotation); err != nil {
			return err
		}
		appearance, err := r.ReadAnnotationAppearance(annotation)
		if err != nil || appearance == nil {
			return err
		}
	}
	value, err := r.Resolve(annotation.Dictionary["AP"])
	if err != nil {
		return err
	}
	if value == nil && !annotation.IsStandard() {
		return ctx.Err()
	}
	targetRect := annotation.Rect
	if value == nil {
		var stream *Stream
		var synthErr error
		synthesized := true
		switch annotation.Subtype {
		case "Stamp":
			stream, synthErr = r.stampAppearance(annotation)
		case "Widget":
			stream, synthErr = r.widgetAppearance(ctx, page, annotation)
		case "FreeText":
			var text string
			text, synthErr = r.readAnnotationText(ctx, annotation, "Contents", visitor.Warning)
			if synthErr == nil {
				annotation.Dictionary = maps.Clone(annotation.Dictionary)
				annotation.Dictionary["Contents"] = String("\xef\xbb\xbf" + text)
				stream, synthErr = r.variableTextAppearance(ctx, page, annotation)
			}
		case "Link":
			stream, synthErr = r.linkAppearanceContext(ctx, annotation)
		case "Text", "FileAttachment", "Sound", "Caret":
			stream, synthErr = r.iconAppearance(annotation)
		case "Ink":
			stream, synthErr = r.inkAppearance(ctx, annotation)
		case "Line":
			stream, synthErr = r.lineAppearance(ctx, page, annotation, visitor.Warning)
		case "Redact":
			stream, synthErr = r.redactionAppearance(ctx, annotation)
		case "Highlight", "Underline", "StrikeOut", "Squiggly":
			stream, synthErr = r.textMarkupAppearance(ctx, annotation)
		case "Square", "Circle", "Polygon", "PolyLine":
			stream, synthErr = r.shapeAppearanceContext(ctx, annotation)
		case "Screen":
			return ctx.Err()
		case "Movie":
			var movie Movie
			movie, synthErr = r.ReadMovie(annotation.Dictionary["Movie"])
			if synthErr == nil {
				if movie.Poster == Boolean(true) {
					synthErr = &UnsupportedError{Feature: "poster extraction from movie"}
				} else {
					poster, ok := movie.Poster.(*Stream)
					if !ok || poster == nil {
						return ctx.Err()
					}
					stream = &Stream{Dictionary: Dictionary{"Subtype": Name("Form"), "BBox": Array{Integer(0), Integer(0), Integer(1), Integer(1)}, "Resources": Dictionary{"XObject": Dictionary{"Poster": poster}}}, Data: []byte("/Poster Do"), reader: r, cache: r.cache, hasWarning: r.warning != nil}
				}
			}
		default:
			synthesized = false
		}
		if synthErr != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if visitor.Warning == nil || isFatalReaderError(synthErr) {
				return synthErr
			}
			visitor.Warning(Diagnostic{Message: fmt.Sprintf("PDF %s annotation appearance synthesis failed: %v; omitted", annotation.Subtype, synthErr)})
			return ctx.Err()
		}
		if synthesized {
			value = Dictionary{"N": stream}
			switch annotation.Subtype {
			case "Text", "Highlight", "Underline", "StrikeOut", "Squiggly", "Ink", "Polygon", "PolyLine", "Line", "Redact":
				if stream != nil {
					if bbox, err := r.rectangle(stream.Dictionary["BBox"]); err == nil && bbox.XMax > bbox.XMin && bbox.YMax > bbox.YMin {
						targetRect = bbox
					}
				}
			}
		}
	}
	appearance, ok := value.(Dictionary)
	if !ok {
		if visitor.Warning != nil {
			visitor.Warning(Diagnostic{Message: "PDF annotation has no usable static appearance"})
			return ctx.Err()
		}
		return &UnsupportedError{Feature: "annotation appearance"}
	}
	noRotate := parent == nil && page.Rotation != 0 && (flags&16 != 0 || annotation.Subtype == "Text")
	var transform Matrix
	var bounds Rectangle
	stream, err := r.annotationAppearanceStream(appearance, annotation.Dictionary["AS"])
	if err == nil && stream != nil {
		transform, bounds, err = r.annotationAppearanceTransform(stream, targetRect, noRotate, page.Rotation)
	}
	if errors.Is(err, ErrInvalidAnnotationAppearance) && annotation.Subtype == "Widget" && visitor.Warning != nil {
		recovered, synthErr := r.widgetAppearance(ctx, page, annotation)
		if synthErr != nil {
			if cancelErr := ctx.Err(); cancelErr != nil {
				return cancelErr
			}
			if isFatalReaderError(synthErr) {
				return synthErr
			}
			visitor.Warning(Diagnostic{Message: "PDF Widget annotation appearance synthesis failed: " + synthErr.Error() + "; omitted"})
			return ctx.Err()
		}
		if recovered != nil {
			transform, bounds, err = r.annotationAppearanceTransform(recovered, annotation.Rect, noRotate, page.Rotation)
			if err == nil {
				stream = recovered
				visitor.Warning(Diagnostic{Message: "invalid PDF widget appearance replaced from field properties"})
			}
		}
	}
	if errors.Is(err, ErrInvalidAnnotationAppearance) && visitor.Warning != nil {
		visitor.Warning(Diagnostic{Message: "PDF annotation has no usable static appearance: " + err.Error()})
		return ctx.Err()
	}
	if err != nil || stream == nil {
		return err
	}
	subtype, err := r.Resolve(stream.Dictionary["Subtype"])
	if err != nil {
		return err
	}
	if subtype != Name("Form") {
		if visitor.Warning == nil {
			return &UnsupportedError{Feature: "annotation appearance stream"}
		}
		visitor.Warning(Diagnostic{Message: "PDF annotation appearance has invalid Form subtype; form appearance retained"})
	}
	source := stream
	if visitor.Group != nil {
		group, err := r.Resolve(stream.Dictionary["Group"])
		if err != nil {
			return err
		}
		if group == nil {
			copy := *stream
			copy.Dictionary = maps.Clone(stream.Dictionary)
			copy.Dictionary["Group"] = Dictionary{"S": Name("Transparency")}
			stream = &copy
		}
	}
	interpreter := pageInterpreter{reader: r, page: page, resources: page.Resources, pageResources: page.Resources, visitor: visitor, ctx: ctx, textMatrix: Identity(), lineMatrix: Identity(), bounds: bounds}
	interpreter.patternMatrix = Identity()
	interpreter.state = graphicsState{matrix: transform, hscale: 1, fillSpace: "DeviceGray", strokeSpace: "DeviceGray", style: Style{Fill: Paint{SourceSpace: "DeviceGray", Alpha: 1}, Stroke: Paint{SourceSpace: "DeviceGray", Alpha: 1}, LineWidth: 1, MiterLimit: 10, BlendMode: "Normal"}}
	if parent != nil {
		interpreter.sequence = parent.sequence
		interpreter.bounds = parent.bounds
		interpreter.depth = parent.depth
		interpreter.patternMatrix = parent.patternMatrix
		interpreter.formStreams = parent.formStreams
		interpreter.glyphStreams = parent.glyphStreams
		interpreter.patternStreams = parent.patternStreams
		interpreter.walk = parent.walk
		interpreter.opaqueGroup = parent.opaqueGroup
		interpreter.blendingSpace = parent.blendingSpace
		interpreter.maskGroup = parent.maskGroup
		interpreter.uncoloredPattern = parent.uncoloredPattern
		interpreter.uncoloredType3 = parent.uncoloredType3
		interpreter.replacement = parent.replacement
		interpreter.state.matrix = parent.state.matrix.Mul(transform)
		interpreter.state.style.Clips = append([]Path(nil), parent.state.style.Clips...)
		interpreter.state.style.BlendMode = parent.state.style.BlendMode
		interpreter.state.style.AlphaIsShape = parent.state.style.AlphaIsShape
		interpreter.state.style.SoftMask = parent.state.style.SoftMask
	}
	if parent != nil && (parent.uncoloredPattern || parent.uncoloredType3) {
		copyUncoloredGraphicsState(&interpreter.state, parent.state)
	} else {
		if err := interpreter.initFormDefaultColors(stream); err != nil {
			return err
		}
		if parent != nil {
			interpreter.state.style.Fill.Alpha = parent.state.style.Fill.Alpha
			interpreter.state.style.Stroke.Alpha = parent.state.style.Stroke.Alpha
		}
	}
	if annotation.Reference != (Reference{}) && annotation.Dictionary["StructParent"] != nil {
		interpreter.sequence = &ContentSequence{Reader: r, Page: page, Stream: source, Object: annotation.Reference, Parent: interpreter.sequence}
	}
	return interpreter.formContent(stream, source)
}

// ReadField 读取控件字段并补齐可继承属性，不修改原始注解字典
// 入参: annotation 表单控件
// 返回: Dictionary 字段属性, error 字段或继承链错误
func (r *Reader) ReadField(annotation Annotation) (Dictionary, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	if annotation.Subtype != "Widget" {
		return nil, fmt.Errorf("annotation is not a widget")
	}
	result := make(Dictionary, len(annotation.Dictionary))
	for key, value := range annotation.Dictionary {
		result[key] = value
	}
	inherited := []Name{"FT", "Ff", "V", "DV", "DA", "Q", "MaxLen", "RV", "DS", "Opt", "I", "TI"}
	for _, key := range inherited {
		delete(result, key)
	}
	seen := map[Reference]bool{}
	current := annotation.Dictionary
	for current != nil {
		for _, key := range inherited {
			if result[key] == nil {
				value, err := r.Resolve(current[key])
				if err != nil {
					return nil, err
				}
				if value != nil {
					result[key] = value
				}
			}
		}
		parent := current["Parent"]
		if parent == nil {
			break
		}
		ref, ok := parent.(Reference)
		if !ok || seen[ref] {
			return nil, fmt.Errorf("invalid field parent chain")
		}
		seen[ref] = true
		value, err := r.Resolve(parent)
		if err != nil {
			return nil, err
		}
		if value == nil {
			break
		}
		current, ok = value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid field parent")
		}
	}
	defaults, err := r.formDefaults()
	if err != nil {
		return nil, err
	}
	flags, _ := result["Ff"].(Integer)
	if result["FT"] != Name("Btn") || flags&(1<<16) != 0 {
		for _, key := range []Name{"DA", "Q"} {
			if result[key] == nil {
				result[key], err = r.Resolve(defaults[key])
				if err != nil {
					return nil, err
				}
			}
		}
	}
	return result, nil
}

// BaseURI 读取文档声明的链接基准地址，不访问外部资源
// 返回: string 基准地址，未声明时为空, error 错误信息
func (r *Reader) BaseURI() (string, error) {
	if r == nil {
		return "", fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return "", os.ErrClosed
	}
	root, err := r.Resolve(r.Trailer["Root"])
	if err != nil {
		return "", err
	}
	catalog, ok := root.(Dictionary)
	if !ok {
		return "", fmt.Errorf("invalid catalog")
	}
	value, err := r.Resolve(catalog["URI"])
	if err != nil || value == nil {
		return "", err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return "", fmt.Errorf("invalid URI dictionary")
	}
	value, err = r.Resolve(dict["Base"])
	if err != nil || value == nil {
		return "", err
	}
	base, ok := value.(String)
	if !ok {
		return "", fmt.Errorf("invalid base URI")
	}
	return string(base), nil
}

// ReadDestination 解析直接目标或名称树中的命名目标，保留名称对象与名称树的区别，不跳转页面
// 入参: ctx 取消上下文, object 目标数组、名称、字符串或引用
// 返回: Destination 跳转目标, error 错误信息
func (r *Reader) ReadDestination(ctx context.Context, object Object) (Destination, error) {
	if ctx == nil {
		return Destination{}, fmt.Errorf("invalid destination context")
	}
	if err := ctx.Err(); err != nil {
		return Destination{}, err
	}
	value, err := r.Resolve(object)
	if err != nil {
		return Destination{}, err
	}
	var name string
	named, legacy := false, false
	switch v := value.(type) {
	case Name:
		name = string(v)
		named, legacy = true, true
	case String:
		name = string(v)
		named = true
	}
	if named {
		if err := r.readDestinations(ctx); err != nil {
			return Destination{}, err
		}
		target := r.destinations[name]
		if legacy {
			target = r.legacyDestinations[Name(name)]
		}
		if target == nil {
			return Destination{}, fmt.Errorf("%w: %q", ErrDestinationNotFound, name)
		}
		value, err = r.Resolve(target)
		if err != nil {
			return Destination{}, err
		}
	}
	if dict, ok := value.(Dictionary); ok {
		value, err = r.Resolve(dict["D"])
		if err != nil {
			return Destination{}, err
		}
	}
	array, ok := value.(Array)
	if !ok || len(array) < 2 {
		return Destination{}, fmt.Errorf("%w: missing array", ErrInvalidDestination)
	}
	if _, ok := array[0].(Reference); !ok {
		return Destination{}, fmt.Errorf("%w: page reference", ErrInvalidDestination)
	}
	page, err := r.resolveIndirectReference(array[0])
	if err != nil {
		return Destination{}, err
	}
	mode, parameters, err := r.destinationParameters(array)
	if err != nil {
		return Destination{}, err
	}
	return Destination{Page: page, Mode: mode, Parameters: parameters}, nil
}

// destinationParameters 解析显式目标的显示模式与可空参数，不解释首项页标识
// 入参: array 完整目标数组
// 返回: Name 显示模式, Array 已解析参数, error 模式或参数错误
func (r *Reader) destinationParameters(array Array) (Name, Array, error) {
	modeValue, err := r.Resolve(array[1])
	if err != nil {
		return "", nil, err
	}
	mode, ok := modeValue.(Name)
	count, known := destinationParameterCount(mode)
	if !ok || !known || len(array) != count+2 {
		return "", nil, fmt.Errorf("%w: mode or parameter count", ErrInvalidDestination)
	}
	parameters := make(Array, count)
	var coordinates [4]float64
	for n, v := range array[2:] {
		parameters[n], err = r.Resolve(v)
		if err != nil {
			return "", nil, err
		}
		if parameters[n] == nil && mode == "FitR" {
			return "", nil, fmt.Errorf("%w: null rectangle parameter", ErrInvalidDestination)
		}
		if parameters[n] != nil {
			var value float64
			switch number := parameters[n].(type) {
			case Integer:
				value = float64(number)
			case Real:
				value = float64(number)
			default:
				return "", nil, fmt.Errorf("%w: numeric parameter", ErrInvalidDestination)
			}
			if math.IsNaN(value) || math.IsInf(value, 0) || mode == "XYZ" && n == 2 && value < 0 {
				return "", nil, fmt.Errorf("%w: parameter range", ErrInvalidDestination)
			}
			coordinates[n] = value
		}
	}
	if mode == "FitR" && (coordinates[0] == coordinates[2] || coordinates[1] == coordinates[3]) {
		return "", nil, fmt.Errorf("%w: empty rectangle", ErrInvalidDestination)
	}
	return mode, parameters, nil
}

// readDestinations 缓存旧式目标字典和名称树，检测递归引用
// 入参: ctx 取消上下文
// 返回: error 错误信息
func (r *Reader) readDestinations(ctx context.Context) error {
	if r.destinations != nil {
		return nil
	}
	root, err := r.Resolve(r.Trailer["Root"])
	if err != nil {
		return err
	}
	catalog, ok := root.(Dictionary)
	if !ok {
		return fmt.Errorf("invalid catalog")
	}
	result := map[string]Object{}
	var legacy Dictionary
	value, err := r.Resolve(catalog["Dests"])
	if err != nil {
		return err
	}
	if value != nil {
		dict, ok := value.(Dictionary)
		if !ok {
			return fmt.Errorf("invalid destinations dictionary")
		}
		legacy = dict
	}
	names, err := r.Resolve(catalog["Names"])
	if err != nil {
		return err
	}
	if names != nil {
		dict, ok := names.(Dictionary)
		if !ok {
			return fmt.Errorf("invalid names dictionary")
		}
		if err := r.WalkNameTree(ctx, dict["Dests"], func(name string, value Object) error {
			result[name] = value
			return nil
		}); err != nil {
			return err
		}
	}
	r.destinations = result
	r.legacyDestinations = legacy
	return nil
}

// writeAnnotationRelief 在内框中生成凸起或凹陷边框，明暗比例属于外观实现选择
// 入参: content 外观内容, border 已校验笔画, frame 边框范围
// 返回: error 颜色分量错误
func (r *Reader) writeAnnotationRelief(content *strings.Builder, border *annotationBorder, frame Rectangle) error {
	width := math.Min(border.width, math.Min(frame.XMax-frame.XMin, frame.YMax-frame.YMin)/2)
	if width <= 0 {
		return nil
	}
	var values [4]float64
	for i, component := range border.color {
		value, err := r.number(component)
		if err != nil {
			return err
		}
		values[i] = value
	}
	x0, y0, x1, y1 := frame.XMin, frame.YMin, frame.XMax, frame.YMax
	paths := [2][6]Point{
		{{x0, y0}, {x0, y1}, {x1, y1}, {x1 - width, y1 - width}, {x0 + width, y1 - width}, {x0 + width, y0 + width}},
		{{x0, y0}, {x1, y0}, {x1, y1}, {x1 - width, y1 - width}, {x1 - width, y0 + width}, {x0 + width, y0 + width}},
	}
	content.WriteString("q\n")
	for side, path := range paths {
		light := (side == 0) == (border.style == "B")
		var color [4]float64
		for i, value := range values[:len(border.color)] {
			if len(border.color) == 4 {
				if light {
					value *= .25
				} else if i == 3 {
					value = .5 + value*.5
				}
			} else if light {
				value = .75 + value*.25
			} else {
				value *= .5
			}
			color[i] = value
		}
		switch len(border.color) {
		case 1:
			writeAnnotationOperation(content, "g", color[:1]...)
		case 3:
			writeAnnotationOperation(content, "rg", color[:3]...)
		case 4:
			writeAnnotationOperation(content, "k", color[:4]...)
		}
		for i, point := range path {
			op := "l"
			if i == 0 {
				op = "m"
			}
			writeAnnotationOperation(content, op, point.X, point.Y)
		}
		content.WriteString("h f\n")
	}
	content.WriteString("Q\n")
	return nil
}

// writeAnnotationCloudFrameContext 在取消上下文与字节上限内生成矩形或椭圆云线轮廓，不改变笔画和颜色
// 入参: ctx 取消上下文, content 外观内容, frame 内框, intensity 云线强度, ellipse 是否为椭圆, limit 内容流字节上限
// 返回: error 非有限边界、超限或取消错误
func writeAnnotationCloudFrameContext(ctx context.Context, content *strings.Builder, frame Rectangle, intensity float64, ellipse bool, limit int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w, h := frame.XMax-frame.XMin, frame.YMax-frame.YMin
	for _, value := range []float64{frame.XMin, frame.YMin, frame.XMax, frame.YMax, w, h} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("invalid annotation cloud bounds")
		}
	}
	if w <= 0 || h <= 0 {
		writeAnnotationOperation(content, "re", frame.XMin, frame.YMin, w, h)
		if content.Len() > limit {
			return fmt.Errorf("%w: cloud appearance content limit exceeded", ErrStreamLimitExceeded)
		}
		return nil
	}
	radius := math.Min(3*intensity, math.Min(w, h)/4)
	if radius == 0 {
		writeAnnotationOperation(content, "re", frame.XMin, frame.YMin, w, h)
		if content.Len() > limit {
			return fmt.Errorf("%w: cloud appearance content limit exceeded", ErrStreamLimitExceeded)
		}
		return nil
	}
	x0, y0, x1, y1 := frame.XMin+radius, frame.YMin+radius, frame.XMax-radius, frame.YMax-radius
	if !ellipse {
		return writeAnnotationCloud(ctx, content, []float64{x0, y0, x1, y0, x1, y1, x0, y1}, radius, limit)
	}
	cx, cy := frame.XMin+w/2, frame.YMin+h/2
	rx, ry := w/2-radius, h/2-radius
	count := int(math.Min(2048, math.Max(16, math.Ceil(math.Pi*math.Hypot(rx, ry)/radius))))
	points := make([]float64, 2*count)
	for i := range count {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		angle := 2 * math.Pi * float64(i) / float64(count)
		points[2*i], points[2*i+1] = cx+rx*math.Cos(angle), cy+ry*math.Sin(angle)
	}
	return writeAnnotationCloud(ctx, content, points, radius, limit)
}

// writeAnnotationCloud 沿闭合顶点轮廓生成外凸云瓣，按环绕方向确定外侧
// 入参: ctx 取消上下文, content 外观内容, points 顶点坐标, radius 云瓣幅度, limit 内容流字节上限
// 返回: error 非有限坐标、周长、超限或取消错误
func writeAnnotationCloud(ctx context.Context, content *strings.Builder, points []float64, radius float64, limit int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	x0, y0, x1, y1 := points[0], points[1], points[0], points[1]
	perimeter := 0.0
	for i := 0; i < len(points); i += 2 {
		if i&511 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		x, y := points[i], points[i+1]
		if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
			return fmt.Errorf("invalid annotation cloud vertex")
		}
		x0, y0, x1, y1 = math.Min(x0, x), math.Min(y0, y), math.Max(x1, x), math.Max(y1, y)
		j := (i + 2) % len(points)
		perimeter += math.Hypot(points[j]-x, points[j+1]-y)
	}
	if math.IsInf(perimeter, 0) {
		return fmt.Errorf("invalid annotation cloud perimeter")
	}
	scale, area := math.Max(x1-x0, y1-y0), 0.0
	if scale > 0 {
		for i := 0; i < len(points); i += 2 {
			if i&511 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			j := (i + 2) % len(points)
			area += (points[i]-x0)/scale*((points[j+1]-y0)/scale) - (points[j]-x0)/scale*((points[i+1]-y0)/scale)
		}
	}
	side := 1.0
	if area < 0 {
		side = -1
	}
	spacing := math.Max(2*radius, perimeter/2048)
	k := 4 * (math.Sqrt2 - 1) / 3
	writeAnnotationOperation(content, "m", points[0], points[1])
	if content.Len() > limit {
		return fmt.Errorf("%w: cloud appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	for i := 0; i < len(points); i += 2 {
		if err := ctx.Err(); err != nil {
			return err
		}
		j := (i + 2) % len(points)
		x, y, dx, dy := points[i], points[i+1], points[j]-points[i], points[j+1]-points[i+1]
		length := math.Hypot(dx, dy)
		if length == 0 {
			continue
		}
		count := max(1, int(math.Ceil(length/spacing)))
		remaining := limit - content.Len()
		if remaining < 24 || count > remaining/24 {
			return fmt.Errorf("%w: cloud appearance content limit exceeded", ErrStreamLimitExceeded)
		}
		half, height := length/float64(count)/2, math.Min(radius, length/float64(count)/2)
		ux, uy := dx/length, dy/length
		nx, ny := side*uy, -side*ux
		for n := range count {
			if n&63 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			endX, endY := points[i]+dx*(float64(n+1)/float64(count)), points[i+1]+dy*(float64(n+1)/float64(count))
			mx, my := x+(endX-x)/2, y+(endY-y)/2
			writeAnnotationOperation(content, "c", x+nx*k*height, y+ny*k*height, mx-ux*k*half+nx*height, my-uy*k*half+ny*height, mx+nx*height, my+ny*height)
			writeAnnotationOperation(content, "c", mx+ux*k*half+nx*height, my+uy*k*half+ny*height, endX+nx*k*height, endY+ny*k*height, endX, endY)
			if content.Len() > limit {
				return fmt.Errorf("%w: cloud appearance content limit exceeded", ErrStreamLimitExceeded)
			}
			x, y = endX, endY
		}
	}
	content.WriteString("h\n")
	if content.Len() > limit {
		return fmt.Errorf("%w: cloud appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	return ctx.Err()
}

// textAnnotationIconSize 定义无AP便签注解的标准图标边长，textAnnotationMinRectSize 区分点状微框与显式小图标框
const (
	textAnnotationIconSize    = 20.0
	textAnnotationMinRectSize = 12.0
)

// annotationIcons 保存标准和附加注解名称对应的矢量图标，不依赖外部字体
var annotationIcons = map[Name]string{
	"Note":         "2 2 12 12 re B 4 11 m 12 11 l 4 8 m 12 8 l 4 5 m 9 5 l S",
	"Comment":      "2 5 m 2 14 l 14 14 l 14 5 l 7 5 l 3 2 l 3 5 l h B",
	"Key":          "6 9 m 2 9 2 14 6 14 c 10 14 10 9 6 9 c h B 8 9 m 14 3 l 12 1 l 10 3 l 11 4 l 9 6 l S",
	"Help":         "5 11 m 5 15 12 15 12 11 c 12 8 8 9 8 6 c S 7.5 2 1 1 re f",
	"Paragraph":    "9 2 m 9 14 l 5 14 l 1 14 1 8 5 8 c 9 8 l S 12 14 m 12 2 l S",
	"NewParagraph": "9 2 m 9 14 l 5 14 l 1 14 1 8 5 8 c 9 8 l S 12 14 m 12 2 l 2 4 m 6 4 l 4 2 m 4 6 l S",
	"Insert":       "2 3 m 8 13 l 14 3 l S",
	"Check":        "1 8 m 4 11 l 7 7 l 12 14 l 15 12 l 7 2 l h B",
	"Circle":       "2 8 m 2 11.3 4.7 14 8 14 c 11.3 14 14 11.3 14 8 c 14 4.7 11.3 2 8 2 c 4.7 2 2 4.7 2 8 c h B",
	"Cross":        "2 4 m 4 2 l 8 6 l 12 2 l 14 4 l 10 8 l 14 12 l 12 14 l 8 10 l 4 14 l 2 12 l 6 8 l h B",
	"Star":         "8 15 m 9.8 10 l 15 10 l 11 6.6 l 12.4 1.5 l 8 4.4 l 3.6 1.5 l 5 6.6 l 1 10 l 6.2 10 l h B",
	"RightArrow":   "1 6 m 9 6 l 9 2 l 15 8 l 9 14 l 9 10 l 1 10 l h B",
	"RightPointer": "3 2 m 14 8 l 3 14 l h B",
	"UpArrow":      "6 1 m 6 9 l 2 9 l 8 15 l 14 9 l 10 9 l 10 1 l h B",
	"UpLeftArrow":  "2 7 m 2 14 l 9 14 l 7 12 l 14 5 l 11 2 l 4 9 l h B",
	"CrossHairs":   "3 8 m 3 10.8 5.2 13 8 13 c 10.8 13 13 10.8 13 8 c 13 5.2 10.8 3 8 3 c 5.2 3 3 5.2 3 8 c h B 1 8 m 15 8 l 8 1 m 8 15 l S",
	"Graph":        "2 14 m 2 2 l 14 2 l 4 4 m 7 8 l 10 6 l 14 12 l S",
	"PushPin":      "5 14 m 11 14 l 10 10 l 13 7 l 3 7 l 6 10 l h B 8 7 m 8 1 l S",
	"Paperclip":    "11 5 m 5 11 l 7 13 10 13 12 11 c 16 7 10 1 6 3 c 1 6 2 10 5 13 c 8 16 l S",
	"Tag":          "2 2 m 2 9 l 8 15 l 15 8 l 9 2 l h B 7 11 1 1 re f",
	"Speaker":      "2 6 m 5 6 l 10 2 l 10 14 l 5 10 l 2 10 l h B 12 5 m 15 8 15 8 12 11 c S",
	"Mic":          "5 8 m 5 15 11 15 11 8 c 11 3 5 3 5 8 c h B 3 8 m 3 1 13 1 13 8 c 8 3 m 8 1 l 5 1 m 11 1 l S",
}

// iconAppearance 为便笺、附件、声音和插入标记生成缺省外观
// 入参: annotation 注解
// 返回: *Stream 矢量外观, error 边界、图标或颜色错误
func (r *Reader) iconAppearance(annotation Annotation) (*Stream, error) {
	key, name := Name("Name"), Name("Note")
	switch annotation.Subtype {
	case "FileAttachment":
		name = "PushPin"
	case "Sound":
		name = "Speaker"
	case "Caret":
		key, name = "Sy", "None"
	}
	value, err := r.Resolve(annotation.Dictionary[key])
	if err != nil {
		return nil, err
	}
	if value != nil {
		var ok bool
		name, ok = value.(Name)
		if !ok {
			return nil, fmt.Errorf("invalid annotation icon name")
		}
	}
	if annotation.Subtype == "Caret" {
		switch name {
		case "None":
			name = "Insert"
		case "P":
			name = "Paragraph"
		default:
			return nil, &UnsupportedError{Feature: "caret symbol " + string(name)}
		}
	}
	path, ok := annotationIcons[name]
	if !ok {
		return nil, &UnsupportedError{Feature: "annotation icon " + string(name)}
	}
	border, err := r.readAnnotationBorder(annotation)
	if err != nil {
		return nil, err
	}
	box := annotation.Rect
	if annotation.Subtype == "Caret" {
		box, err = r.annotationContentBounds(annotation)
		if err != nil {
			return nil, err
		}
	}
	x, y := box.XMin, box.YMin
	width, height := box.XMax-box.XMin, box.YMax-box.YMin
	if width <= 0 || height <= 0 || math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) || math.IsNaN(width) || math.IsInf(width, 0) || math.IsNaN(height) || math.IsInf(height, 0) {
		return nil, fmt.Errorf("invalid annotation icon bounds")
	}
	if annotation.Subtype == "Text" {
		if width < textAnnotationMinRectSize || height < textAnnotationMinRectSize {
			width, height = textAnnotationIconSize, textAnnotationIconSize
		} else {
			width, height = min(width, textAnnotationIconSize), min(height, textAnnotationIconSize)
		}
		y = box.YMax - height
		annotation.Rect = Rectangle{XMin: x, YMin: y, XMax: x + width, YMax: box.YMax}
	}
	var content strings.Builder
	writeAnnotationOperation(&content, "cm", width/16, 0, 0, height/16, x, y)
	content.WriteString("1 w 1 J 1 j 0 G\n")
	if annotation.Subtype == "Text" {
		color, err := r.Resolve(annotation.Dictionary["C"])
		if err != nil {
			return nil, err
		}
		if color == nil {
			border.color = Array{Integer(1), Integer(1), Integer(0)}
		}
	}
	visible, err := r.writeAnnotationColor(&content, border.color, false)
	if err != nil {
		return nil, err
	}
	if !visible {
		path = strings.ReplaceAll(path, " B", " S")
	}
	if annotation.Subtype == "Caret" {
		if !visible {
			return r.annotationAppearance(annotation, "", nil)
		}
		if _, err := r.writeAnnotationColor(&content, border.color, true); err != nil {
			return nil, err
		}
	}
	content.WriteString(path)
	return r.annotationAppearance(annotation, content.String(), nil)
}

// ProjectionAnnotation 保存依赖运行环境的批注及其可选三维测量关联
// Measurement为空不代表无效，其他运行环境可不提供ExData或使用其他子类型
type ProjectionAnnotation struct {
	Measurement  *ThreeDMeasurement
	ExternalData Dictionary
	Dictionary   Dictionary
}

// ReadProjectionAnnotation 解析投影批注，不要求静态外观或递归展开测量的回指
// 入参: annotation 投影批注
// 返回: ProjectionAnnotation 关联数据, error 类型、参数或引用错误
func (r *Reader) ReadProjectionAnnotation(annotation Annotation) (ProjectionAnnotation, error) {
	result := ProjectionAnnotation{Dictionary: annotation.Dictionary}
	if r == nil {
		return result, fmt.Errorf("invalid projection annotation")
	}
	if r.isClosed() {
		return result, os.ErrClosed
	}
	if annotation.Subtype != "Projection" {
		return result, fmt.Errorf("invalid projection annotation")
	}
	dict, err := r.mediaDictionary(annotation.Dictionary["ExData"], true)
	if err != nil || dict == nil {
		return result, err
	}
	result.ExternalData = dict
	kind, err := r.Resolve(dict["Type"])
	if err != nil {
		return result, err
	}
	if kind != nil && kind != Name("ExData") {
		return result, fmt.Errorf("invalid projection external data type")
	}
	value, err := r.Resolve(dict["Subtype"])
	if err != nil {
		return result, err
	}
	subtype, ok := value.(Name)
	if !ok || subtype == "" {
		return result, fmt.Errorf("invalid projection external data subtype")
	}
	if subtype != "3DM" {
		return result, nil
	}
	ref, ok := dict["M3DREF"].(Reference)
	if !ok {
		return result, fmt.Errorf("invalid projection measurement reference")
	}
	measurement, err := r.ReadThreeDMeasurement(ref)
	if err != nil {
		return result, err
	}
	result.Measurement = &measurement
	return result, nil
}

// Redaction 保存待删改区域和移除内容后使用的覆盖属性，不表示内容已安全移除
// Regions使用页面默认用户坐标，Overlay存在时其余覆盖属性不读取
type Redaction struct {
	Regions           [][4]Point
	Overlay           *Stream
	InteriorColor     *[3]float64
	OverlayText       string
	Repeat            bool
	DefaultAppearance String
	Alignment         int
}

// annotationQuadrilateral 校验逆时针凸四边形，兼容既有文字标记的Z序坐标
// 入参: points 原始顶点
// 返回: [4]Point 逆时针顶点, error 坐标或几何错误
func annotationQuadrilateral(points [4]Point) ([4]Point, error) {
	for _, point := range points {
		if math.IsNaN(point.X) || math.IsNaN(point.Y) || math.IsInf(point.X, 0) || math.IsInf(point.Y, 0) {
			return points, fmt.Errorf("invalid annotation quadrilateral coordinates")
		}
	}
	cross := func(a, b, c Point) float64 { return (b.X-a.X)*(c.Y-a.Y) - (b.Y-a.Y)*(c.X-a.X) }
	if cross(points[0], points[1], points[2]) < 0 && cross(points[1], points[2], points[3]) > 0 {
		points = [4]Point{points[2], points[3], points[1], points[0]}
	}
	for i := range points {
		turn := cross(points[i], points[(i+1)%4], points[(i+2)%4])
		if turn <= 0 || math.IsNaN(turn) || math.IsInf(turn, 0) {
			return points, fmt.Errorf("invalid annotation quadrilateral")
		}
	}
	return points, nil
}

// ReadRedaction 读取删改注解的区域及覆盖属性，不执行内容移除或覆盖绘制
// 入参: ctx 取消上下文, annotation 删改注解
// 返回: Redaction 删改信息, error 类型、区域或覆盖属性错误
func (r *Reader) ReadRedaction(ctx context.Context, annotation Annotation) (Redaction, error) {
	var redaction Redaction
	var err error
	redaction.Regions, err = r.ReadRedactionRegions(ctx, annotation)
	if err != nil {
		return redaction, err
	}
	value, err := r.Resolve(annotation.Dictionary["RO"])
	if err != nil {
		return redaction, err
	}
	if value != nil {
		stream, ok := value.(*Stream)
		if !ok || stream == nil {
			return redaction, fmt.Errorf("invalid redaction overlay form")
		}
		subtype, err := r.Resolve(stream.Dictionary["Subtype"])
		if err != nil {
			return redaction, err
		}
		if subtype != Name("Form") {
			return redaction, fmt.Errorf("invalid redaction overlay form")
		}
		redaction.Overlay = stream
		return redaction, nil
	}
	value, err = r.Resolve(annotation.Dictionary["IC"])
	if err != nil {
		return redaction, err
	}
	if value != nil {
		array, ok := value.(Array)
		if !ok || len(array) != 3 {
			return redaction, fmt.Errorf("invalid redaction interior color")
		}
		var color [3]float64
		for i, component := range array {
			color[i], err = r.number(component)
			if err != nil || math.IsNaN(color[i]) || color[i] < 0 || color[i] > 1 {
				return redaction, fmt.Errorf("invalid redaction interior component")
			}
		}
		redaction.InteriorColor = &color
	}
	value, err = r.Resolve(annotation.Dictionary["OverlayText"])
	if err != nil {
		return redaction, err
	}
	if value != nil {
		text, ok := value.(String)
		if !ok {
			return redaction, fmt.Errorf("invalid redaction overlay text")
		}
		redaction.OverlayText, err = DecodeTextString(text)
		if err != nil {
			return redaction, err
		}
		appearance, err := r.Resolve(annotation.Dictionary["DA"])
		if err != nil {
			return redaction, err
		}
		redaction.DefaultAppearance, ok = appearance.(String)
		if !ok {
			return redaction, fmt.Errorf("missing redaction overlay default appearance")
		}
		redaction.DefaultAppearance = append(String(nil), redaction.DefaultAppearance...)
	}
	value, err = r.Resolve(annotation.Dictionary["Repeat"])
	if err != nil {
		return redaction, err
	}
	if value != nil {
		repeat, ok := value.(Boolean)
		if !ok {
			return redaction, fmt.Errorf("invalid redaction repeat flag")
		}
		redaction.Repeat = bool(repeat)
	}
	value, err = r.Resolve(annotation.Dictionary["Q"])
	if err != nil {
		return redaction, err
	}
	if value != nil {
		alignment, ok := value.(Integer)
		if !ok || alignment < 0 || alignment > 2 {
			return redaction, fmt.Errorf("invalid redaction overlay justification")
		}
		redaction.Alignment = int(alignment)
	}
	return redaction, nil
}

// ReadRedactionRegions 读取删改区域，QuadPoints优先于Rect，保留空数组所表示的空区域
// 入参: ctx 取消上下文, annotation 删改注解
// 返回: [][4]Point 逆时针四边形, error 类型或几何错误
func (r *Reader) ReadRedactionRegions(ctx context.Context, annotation Annotation) ([][4]Point, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	if ctx == nil {
		return nil, fmt.Errorf("invalid redaction context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if annotation.Subtype != "Redact" {
		return nil, fmt.Errorf("annotation is not a redaction")
	}
	value, err := r.Resolve(annotation.Dictionary["QuadPoints"])
	if err != nil {
		return nil, err
	}
	if value == nil {
		box := annotation.Rect
		if box.XMin == box.XMax || box.YMin == box.YMax {
			return nil, nil
		}
		quad, err := annotationQuadrilateral([4]Point{{box.XMin, box.YMin}, {box.XMax, box.YMin}, {box.XMax, box.YMax}, {box.XMin, box.YMax}})
		if err != nil {
			return nil, err
		}
		return [][4]Point{quad}, nil
	}
	array, ok := value.(Array)
	if !ok || len(array)%8 != 0 {
		return nil, fmt.Errorf("invalid redaction quadrilaterals")
	}
	regions := make([][4]Point, 0, len(array)/8)
	for i := 0; i < len(array); i += 8 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var points [4]Point
		for j := range points {
			points[j].X, err = r.number(array[i+2*j])
			if err != nil {
				return nil, err
			}
			points[j].Y, err = r.number(array[i+2*j+1])
			if err != nil {
				return nil, err
			}
		}
		quad, err := annotationQuadrilateral(points)
		if err != nil {
			return nil, err
		}
		regions = append(regions, quad)
	}
	return regions, nil
}

// redactionAppearance 生成待删改区域的笔画预览，不使用应用删改后的覆盖属性
// 入参: ctx 取消上下文, annotation 删改注解
// 返回: *Stream 待删改外观, error 取消、超限、区域或笔画错误
func (r *Reader) redactionAppearance(ctx context.Context, annotation Annotation) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	regions, err := r.ReadRedactionRegions(ctx, annotation)
	if err != nil {
		return nil, err
	}
	border, err := r.readAnnotationBorder(Annotation{Dictionary: Dictionary{"C": annotation.Dictionary["C"], "Border": annotation.Dictionary["Border"]}})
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
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, region := range regions {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for _, point := range region {
				minX, minY = math.Min(minX, point.X), math.Min(minY, point.Y)
				maxX, maxY = math.Max(maxX, point.X), math.Max(maxY, point.Y)
			}
			writeAnnotationOperation(&content, "m", region[0].X, region[0].Y)
			for _, point := range region[1:] {
				writeAnnotationOperation(&content, "l", point.X, point.Y)
			}
			content.WriteString("h S\n")
			if content.Len() > contentLimit {
				return nil, fmt.Errorf("%w: redaction appearance content limit exceeded", ErrStreamLimitExceeded)
			}
		}
		if minX <= maxX && minY <= maxY {
			annotation.Rect = annotationExpandedBounds(minX, minY, maxX, maxY, border.width/2, annotation.Rect)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.annotationAppearance(annotation, content.String(), nil)
}

// annotationStampLabels 保存标准图章名称对应的缺省标题，图形样式由阅读器定义
var annotationStampLabels = map[Name]string{
	"Approved":            "APPROVED",
	"Experimental":        "EXPERIMENTAL",
	"NotApproved":         "NOT APPROVED",
	"AsIs":                "AS IS",
	"Expired":             "EXPIRED",
	"NotForPublicRelease": "NOT FOR PUBLIC RELEASE",
	"Confidential":        "CONFIDENTIAL",
	"Final":               "FINAL",
	"Sold":                "SOLD",
	"Departmental":        "DEPARTMENTAL",
	"ForComment":          "FOR COMMENT",
	"TopSecret":           "TOP SECRET",
	"Draft":               "DRAFT",
	"ForPublicRelease":    "FOR PUBLIC RELEASE",
}

// stampAppearance 为十四种标准橡皮图章生成缺省外观，标题按字体度量居中并缩放
// 入参: annotation 图章注解
// 返回: *Stream 矢量与标题外观, error 名称、颜色或尺寸错误
func (r *Reader) stampAppearance(annotation Annotation) (*Stream, error) {
	value, err := r.Resolve(annotation.Dictionary["Name"])
	if err != nil {
		return nil, err
	}
	name := Name("Draft")
	if value != nil {
		var ok bool
		name, ok = value.(Name)
		if !ok {
			return nil, fmt.Errorf("invalid stamp icon name")
		}
	}
	label, ok := annotationStampLabels[name]
	if !ok {
		return nil, &UnsupportedError{Feature: "stamp icon " + string(name)}
	}
	box := annotation.Rect
	w, h := box.XMax-box.XMin, box.YMax-box.YMin
	if w <= 0 || h <= 0 || math.IsInf(w, 0) || math.IsInf(h, 0) || math.IsNaN(w) || math.IsNaN(h) {
		return nil, fmt.Errorf("invalid stamp bounds")
	}
	fontObject := Dictionary{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name("Helvetica-Bold"), "Encoding": Name("WinAnsiEncoding")}
	font, err := r.ReadFont(fontObject)
	if err != nil {
		return nil, err
	}
	glyphs, err := font.Decode([]byte(label))
	if err != nil {
		return nil, err
	}
	advance := 0.0
	for _, glyph := range glyphs {
		advance += glyph.Width
	}
	ascent, descent := .8, -.2
	if bounds := font.BoundingBox; bounds != nil && bounds.YMax > bounds.YMin {
		ascent, descent = bounds.YMax/1000, bounds.YMin/1000
	}
	margin := math.Min(w, h) * .08
	size := math.Min((w-4*margin)/(advance/1000), (h-4*margin)/(ascent-descent))
	x := box.XMin + (w-advance/1000*size)/2
	y := box.YMin + (h-(ascent-descent)*size)/2 - descent*size
	if size <= 0 || math.IsNaN(size) || math.IsInf(size, 0) || math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
		return nil, fmt.Errorf("invalid stamp text position")
	}
	var content strings.Builder
	color := Array{Real(.95)}
	value, err = r.Resolve(annotation.Dictionary["C"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		color, ok = value.(Array)
		if !ok {
			return nil, fmt.Errorf("invalid stamp color")
		}
	}
	fill, err := r.writeAnnotationColor(&content, color, false)
	if err != nil {
		return nil, err
	}
	foreground := 0.0
	if fill {
		space, err := r.readColorSpace(map[int]Name{1: "DeviceGray", 3: "DeviceRGB", 4: "DeviceCMYK"}[len(color)])
		if err != nil {
			return nil, err
		}
		values := make([]float64, len(color))
		for index, component := range color {
			values[index], err = r.number(component)
			if err != nil {
				return nil, err
			}
		}
		light, err := space.Luminosity(values, "")
		if err != nil {
			return nil, err
		}
		if light < .5 {
			foreground = 1
		}
	}
	writeAnnotationOperation(&content, "w", math.Min(w, h)*.03)
	writeAnnotationOperation(&content, "G", foreground)
	writeAnnotationOperation(&content, "re", box.XMin+margin, box.YMin+margin, w-2*margin, h-2*margin)
	if fill {
		content.WriteString("B\n")
	} else {
		content.WriteString("S\n")
	}
	writeAnnotationOperation(&content, "g", foreground)
	content.WriteString("BT\n/StampFont ")
	writeAnnotationOperation(&content, "Tf", size)
	writeAnnotationOperation(&content, "Tm", 1, 0, 0, 1, x, y)
	fmt.Fprintf(&content, "<%X> Tj\nET\n", []byte(label))
	resources := Dictionary{"Font": Dictionary{"StampFont": fontObject}}
	return r.annotationAppearance(annotation, content.String(), resources)
}

// annotationRewrittenGS 保存图形状态剥离字体覆盖后的资源名映射
type annotationRewrittenGS struct {
	font  Name
	state Name
}

// annotationGraphicsStateCache 保存单次外观生成的资源写时拷贝与图形状态复用缓存
type annotationGraphicsStateCache struct {
	cloned    map[Name]bool
	nextIndex map[Name]int
	rewritten map[Name]annotationRewrittenGS
}

// annotationTextGraphicsState 分离已生效的字体覆盖，避免重放状态时覆盖排版字号并复用重复图形状态
// 入参: p 默认外观解释器, op 已验证并执行的gs操作, cache 本次外观资源缓存
// 返回: Name 覆盖字体名，未覆盖时为空, Operation 重放操作, error 资源错误
func (r *Reader) annotationTextGraphicsState(p *pageInterpreter, op Operation, cache *annotationGraphicsStateCache) (Name, Operation, error) {
	orig := op.Operands[0].(Name)
	if entry, ok := cache.rewritten[orig]; ok {
		op.Operands = []Object{entry.state}
		return entry.font, op, nil
	}
	value, err := r.Resolve(p.resources["ExtGState"])
	if err != nil {
		return "", op, err
	}
	states, ok := value.(Dictionary)
	if !ok {
		return "", op, fmt.Errorf("invalid default appearance graphics resources")
	}
	value, err = r.Resolve(states[orig])
	if err != nil {
		return "", op, err
	}
	state, ok := value.(Dictionary)
	if !ok {
		return "", op, fmt.Errorf("invalid default appearance graphics state")
	}
	font, err := r.Resolve(state["Font"])
	if err != nil {
		return "", op, err
	}
	if cache.rewritten == nil {
		cache.rewritten = make(map[Name]annotationRewrittenGS)
	}
	if font == nil {
		cache.rewritten[orig] = annotationRewrittenGS{state: orig}
		return "", op, nil
	}
	name, err := r.addAnnotationResource(p.resources, "Font", p.state.font.Dictionary, cache)
	if err != nil {
		return "", op, err
	}
	state = maps.Clone(state)
	delete(state, "Font")
	key, err := r.addAnnotationResource(p.resources, "ExtGState", state, cache)
	if err != nil {
		return "", op, err
	}
	cache.rewritten[orig] = annotationRewrittenGS{font: name, state: key}
	op.Operands = []Object{key}
	return name, op, nil
}

// addAnnotationResource 向本次外观资源添加独立名称，按类别首次写入时克隆以不修改源资源子字典
// 入参: resources 本次外观资源, category 资源类别, object 资源对象, cache 本次外观资源缓存
// 返回: Name 新资源名, error 资源字典错误
func (r *Reader) addAnnotationResource(resources Dictionary, category Name, object Object, cache *annotationGraphicsStateCache) (Name, error) {
	var entries Dictionary
	if cache.cloned[category] {
		entries = resources[category].(Dictionary)
	} else {
		value, err := r.Resolve(resources[category])
		if err != nil {
			return "", err
		}
		var ok bool
		entries, ok = value.(Dictionary)
		if value != nil && !ok {
			return "", fmt.Errorf("invalid annotation %s resources", category)
		}
		entries = maps.Clone(entries)
		if entries == nil {
			entries = Dictionary{}
		}
		resources[category] = entries
		if cache.cloned == nil {
			cache.cloned = make(map[Name]bool)
		}
		cache.cloned[category] = true
	}
	if cache.nextIndex == nil {
		cache.nextIndex = make(map[Name]int)
	}
	index := cache.nextIndex[category]
	if index < len(entries) {
		index = len(entries)
	}
	for ; ; index++ {
		name := Name(fmt.Sprintf("DA%d", index))
		if _, exists := entries[name]; exists {
			continue
		}
		entries[name] = object
		cache.nextIndex[category] = index + 1
		return name, nil
	}
}

// ReadAnnotationTriggers 读取注解生效事件，主动作优先于U，焦点事件仅适用于Widget
// 未知事件不激活；返回字典为只读视图，动作链可交给WalkActions遍历
// 入参: ctx 取消上下文, annotation 注解
// 返回: []ActionTrigger 按标准表顺序排列的事件, error 字典、引用或取消错误
func (r *Reader) ReadAnnotationTriggers(ctx context.Context, annotation Annotation) ([]ActionTrigger, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid annotation trigger context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, err := r.Resolve(annotation.Dictionary["AA"])
	if err != nil || value == nil {
		return nil, err
	}
	additional, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid annotation additional-actions dictionary")
	}
	var result []ActionTrigger
	for _, event := range []Name{"E", "X", "D", "U", "Fo", "Bl", "PO", "PC", "PV", "PI"} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if (event == "Fo" || event == "Bl") && annotation.Subtype != "Widget" {
			continue
		}
		if additional[event] == nil {
			continue
		}
		if event == "U" {
			primary, err := r.Resolve(annotation.Dictionary["A"])
			if err != nil {
				return nil, err
			}
			if primary != nil {
				continue
			}
		}
		trigger, err := r.readActionTrigger(ctx, event, additional[event])
		if err != nil {
			return nil, err
		}
		if trigger != nil {
			result = append(result, *trigger)
		}
	}
	return result, ctx.Err()
}
