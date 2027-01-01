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
	"os"
	"reflect"
)

// maxRichMediaInstances 限制单次读取富媒体注解允许展开的最大实例总数
const maxRichMediaInstances = 4096

// Movie 保存视频文件说明、显示参数和海报，不解码媒体或执行播放
type Movie struct {
	File          FileSpecification
	Width, Height float64
	Rotate        int
	Poster        Object
}

// Sound 保存音频采样参数和数据流，不执行播放或格式转换
// 写出时File优先，其他情况解码Stream通用过滤器并按显式采样参数写出；CP从Stream字典复制
// File按名称、说明、文件系统和内嵌内容写出，Dictionary不参与写出
type Sound struct {
	Stream      *Stream
	Rate        float64
	Channels    int
	Bits        int
	Encoding    Name
	Compression Name
	File        *FileSpecification
}

// FileSpecification 保存PDF文件说明，不读取外部文件或访问网络
type FileSpecification struct {
	Name        string
	Description string
	Embedded    *Stream
	FileSystem  Name
	Dictionary  Dictionary
}

// FileResolver 由调用方读取外部文件，库不自动访问网络或本地路径
type FileResolver func(context.Context, FileSpecification) ([]byte, error)

// ThreeD 保存3D数据、视图和激活参数，不解码模型或执行脚本
// AnnotationBackground仅在表面颜色要求宿主背景时读取，空值表示透明
// AnnotationBox使用页面用户坐标，ViewBox以注解中心为原点
type ThreeD struct {
	Stream                *Stream
	Format                Name
	Views                 []Dictionary
	ViewReferences        []Reference
	DefaultView           Object
	SelectedView          Dictionary
	SelectedViewReference Reference
	Activation            Dictionary
	ActivationPolicy      ThreeDActivation
	AnimationStyle        ThreeDAnimation
	Projection            *ThreeDProjection
	Camera                ThreeDCamera
	Background            ThreeDBackground
	AnnotationBackground  *[3]float64
	Lighting              ThreeDLighting
	Presentation          ThreeDPresentation
	Measurements          []ThreeDMeasurement
	AnnotationBox         Rectangle
	ViewBox               Rectangle
	Resources             Object
	OnInstantiate         *Stream
	Animation             Dictionary
	Interactive           bool
	Dictionary            Dictionary
}

// RichMedia 保存富媒体资源、配置、视图和播放设置，不执行脚本
type RichMedia struct {
	Assets              []MediaAsset
	Configurations      []MediaConfiguration
	Views               []Dictionary
	Settings            Dictionary
	Dictionary          Dictionary
	Activation          Dictionary
	Deactivation        Dictionary
	Presentation        Dictionary
	ActiveConfiguration int
}

// MediaAsset 保存名称树中的媒体文件及其原始文件说明
type MediaAsset struct {
	Name string
	File FileSpecification
}

// MediaConfiguration 保存媒体实例组合及其原始配置
type MediaConfiguration struct {
	Reference  Reference
	Subtype    Name
	Instances  []MediaInstance
	Dictionary Dictionary
}

// MediaInstance 保存实例类型、媒体文件和运行参数
type MediaInstance struct {
	Subtype    Name
	Asset      FileSpecification
	Parameters Dictionary
	Dictionary Dictionary
}

// Rendition 保存媒体呈现及有序候选树，不自行选择播放器或执行脚本
type Rendition struct {
	Subtype      Name
	Name         string
	Clip         *MediaClip
	Alternatives []*Rendition
	Play         Dictionary
	Screen       Dictionary
	MustHonor    Dictionary
	BestEffort   Dictionary
	Dictionary   Dictionary
}

// MediaClip 保存媒体数据、嵌套片段及必须遵守的播放约束
type MediaClip struct {
	Subtype     Name
	Name        string
	ContentType string
	File        *FileSpecification
	Form        *Stream
	Section     *MediaClip
	Permissions Dictionary
	Players     Dictionary
	MustHonor   Dictionary
	BestEffort  Dictionary
	Dictionary  Dictionary
}

// mediaReadEntry 记录已解析资源及其最大嵌套层数，空值表示正在解析
type mediaReadEntry[T any] struct {
	value  *T
	height int
}

// mediaReader 在一次解析中复用共享呈现、片段、文件说明与文本字符串，同时控制循环、嵌套深度与文本预算
type mediaReader struct {
	*Reader
	renditions   map[uintptr]mediaReadEntry[Rendition]
	clips        map[uintptr]mediaReadEntry[MediaClip]
	files        map[Reference]FileSpecification
	contentTypes map[Reference]string
	budget       textStringBudget
}

// MoviePlayback 保存动作目标、视频资源及合并后的播放参数，不读取文件或执行播放
type MoviePlayback struct {
	Annotation Annotation
	Movie      Movie
	Operation  Name
	Activation MovieActivation
}

// RenditionPlayback 保存媒体动作、屏幕归属及脚本后备操作，不执行播放或脚本
// Operation为空表示仅有脚本；同时存在时Script优先，Operation用于无法执行脚本的环境
// Page为屏幕声明的所属页，调用方可进一步检查其是否在所需页面集合中
type RenditionPlayback struct {
	Annotation Annotation
	Page       Reference
	Operation  *int64
	Rendition  *Rendition
	Script     *JavaScriptAction
}

// ReadFileData 读取内嵌文件或交给调用方解析外部文件，不改变文件编码
// 入参: ctx 取消上下文, file 文件说明, resolver 外部文件读取器，可为空
// 返回: []byte 文件数据, error 解码、取消或外部文件不可用
func (r *Reader) ReadFileData(ctx context.Context, file FileSpecification, resolver FileResolver) ([]byte, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid file data context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	var data []byte
	var err error
	if file.Embedded != nil {
		data, err = r.DecodeStreamContext(ctx, file.Embedded)
	} else if resolver != nil {
		data, err = resolver(ctx, file)
	} else {
		return nil, &UnsupportedError{Feature: "external file " + file.Name}
	}
	if err != nil {
		return nil, err
	}
	return data, ctx.Err()
}

// ReadMovie 读取视频字典，未声明尺寸时保留零值
// 入参: object 视频字典或间接引用
// 返回: Movie 视频信息, error 字典或显示参数错误
func (r *Reader) ReadMovie(object Object) (Movie, error) {
	value, err := r.Resolve(object)
	if err != nil {
		return Movie{}, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return Movie{}, fmt.Errorf("invalid movie dictionary")
	}
	file, err := r.ReadFileSpecification(dict["F"])
	if err != nil {
		return Movie{}, err
	}
	movie := Movie{File: file}
	value, err = r.Resolve(dict["Aspect"])
	if err != nil {
		return movie, err
	}
	if value != nil {
		array, ok := value.(Array)
		if !ok || len(array) != 2 {
			return movie, fmt.Errorf("invalid movie aspect")
		}
		for index, target := range []*float64{&movie.Width, &movie.Height} {
			item, err := r.Resolve(array[index])
			if err != nil {
				return movie, err
			}
			*target, err = r.number(item)
			if err != nil || *target <= 0 || math.IsInf(*target, 0) || math.IsNaN(*target) {
				return movie, fmt.Errorf("invalid movie dimension")
			}
		}
	}
	value, err = r.Resolve(dict["Rotate"])
	if err != nil {
		return movie, err
	}
	if value != nil {
		rotation, ok := value.(Integer)
		if !ok || rotation%90 != 0 {
			return movie, fmt.Errorf("invalid movie rotation")
		}
		movie.Rotate = int((rotation%360 + 360) % 360)
	}
	movie.Poster, err = r.Resolve(dict["Poster"])
	if err != nil {
		return movie, err
	}
	switch movie.Poster.(type) {
	case nil, Boolean:
	case *Stream:
		poster := movie.Poster.(*Stream)
		if poster == nil {
			return movie, fmt.Errorf("invalid movie poster image")
		}
		kind, err := r.Resolve(poster.Dictionary["Subtype"])
		if err != nil {
			return movie, err
		}
		if kind != Name("Image") {
			return movie, fmt.Errorf("invalid movie poster image")
		}
	default:
		return movie, fmt.Errorf("invalid movie poster")
	}
	return movie, nil
}

// ReadSound 读取音频对象，原始多字节样本采用大端顺序
// 入参: object 音频流或间接引用
// 返回: Sound 音频参数, error 无效对象或参数
func (r *Reader) ReadSound(object Object) (Sound, error) {
	value, err := r.Resolve(object)
	if err != nil {
		return Sound{}, err
	}
	stream, ok := value.(*Stream)
	if !ok || stream == nil {
		return Sound{}, fmt.Errorf("invalid sound stream")
	}
	result := Sound{Stream: stream, Channels: 1, Bits: 8, Encoding: "Raw"}
	if file, err := r.Resolve(stream.Dictionary["F"]); err != nil {
		return result, err
	} else if file != nil {
		specification, err := r.ReadFileSpecification(file)
		result.File = &specification
		return result, err
	}
	rate, err := r.Resolve(stream.Dictionary["R"])
	if err != nil {
		return result, err
	}
	result.Rate, err = r.number(rate)
	if err != nil || math.IsNaN(result.Rate) || math.IsInf(result.Rate, 0) || result.Rate <= 0 {
		return result, fmt.Errorf("invalid sound sampling rate")
	}
	for _, field := range []struct {
		key    Name
		target *int
	}{{"C", &result.Channels}, {"B", &result.Bits}} {
		value, err := r.Resolve(stream.Dictionary[field.key])
		if err != nil {
			return result, err
		}
		if value == nil {
			continue
		}
		n, ok := value.(Integer)
		if !ok || n <= 0 || uint64(n) > uint64(^uint(0)>>1) {
			return result, fmt.Errorf("invalid sound %s", field.key)
		}
		*field.target = int(n)
	}
	for _, field := range []struct {
		key    Name
		target *Name
	}{{"E", &result.Encoding}, {"CO", &result.Compression}} {
		value, err := r.Resolve(stream.Dictionary[field.key])
		if err != nil {
			return result, err
		}
		if value == nil {
			continue
		}
		name, ok := value.(Name)
		if !ok {
			return result, fmt.Errorf("invalid sound %s", field.key)
		}
		*field.target = name
	}
	if result.Encoding != "Raw" && result.Encoding != "Signed" && result.Encoding != "muLaw" && result.Encoding != "ALaw" {
		return result, fmt.Errorf("invalid sound encoding")
	}
	return result, nil
}

// ReadFileSpecification 解析文件名、说明和可选的内嵌数据流，优先使用Unicode文件名
// 入参: object 文件说明字典、字符串或间接引用
// 返回: FileSpecification 文件说明, error 结构或文本编码错误
func (r *Reader) ReadFileSpecification(object Object) (FileSpecification, error) {
	return r.readFileSpecificationContext(context.Background(), object, nil, "")
}

// readFileSpecificationContext 在取消上下文和可选文本预算内解析文件说明，复用共享间接文本字符串
// 入参: ctx 取消上下文, object 文件说明字典、字符串或间接引用, budget 可选文本预算，空值直接解码, label 超限错误标签
// 返回: FileSpecification 文件说明, error 结构、编码、超限或取消错误
func (r *Reader) readFileSpecificationContext(ctx context.Context, object Object, budget *textStringBudget, label string) (FileSpecification, error) {
	if err := ctx.Err(); err != nil {
		return FileSpecification{}, err
	}
	ref, value, err := r.resolveIndirect(object)
	if err != nil {
		return FileSpecification{}, err
	}
	if name, ok := value.(String); ok {
		var decoded string
		if budget != nil {
			decoded, err = budget.decodeString(ref, name, label)
		} else {
			decoded, err = DecodeTextString(name)
		}
		return FileSpecification{Name: decoded}, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return FileSpecification{}, fmt.Errorf("invalid file specification")
	}
	return r.readFileSpecificationDict(dict, budget, label)
}

// readFileSpecificationDict 解析文件说明字典字段并在配置预算时复用间接文本字符串
// 入参: dict 文件说明字典, budget 可选文本预算，空值直接解码, label 超限错误标签
// 返回: FileSpecification 文件说明, error 字段、编码或超限错误
func (r *Reader) readFileSpecificationDict(dict Dictionary, budget *textStringBudget, label string) (FileSpecification, error) {
	result := FileSpecification{Dictionary: dict}
	if value, err := r.Resolve(dict["FS"]); err != nil {
		return result, err
	} else if value != nil {
		var ok bool
		result.FileSystem, ok = value.(Name)
		if !ok {
			return result, fmt.Errorf("invalid file system")
		}
	}
	fileKeys := [...]Name{"UF", "F", "DOS", "Mac", "Unix"}
	var key Name
	var nameRef Reference
	var nameObj Object
	for _, candidate := range fileKeys {
		fieldRef, value, err := r.resolveIndirect(dict[candidate])
		if err != nil {
			return result, err
		}
		if value != nil {
			key, nameRef, nameObj = candidate, fieldRef, value
			break
		}
	}
	decodeField := func(ref Reference, value Object, target *string) error {
		if value == nil {
			return nil
		}
		encoded, ok := value.(String)
		if !ok {
			return fmt.Errorf("invalid file specification text")
		}
		var err error
		if budget != nil {
			*target, err = budget.decodeString(ref, encoded, label)
		} else {
			*target, err = DecodeTextString(encoded)
		}
		return err
	}
	if err := decodeField(nameRef, nameObj, &result.Name); err != nil {
		return result, err
	}
	descRef, descObj, err := r.resolveIndirect(dict["Desc"])
	if err != nil {
		return result, err
	}
	if err := decodeField(descRef, descObj, &result.Description); err != nil {
		return result, err
	}
	embedded, err := r.Resolve(dict["EF"])
	if err != nil {
		return result, err
	}
	if embedded == nil {
		return result, nil
	}
	files, ok := embedded.(Dictionary)
	if !ok {
		return result, fmt.Errorf("invalid embedded file dictionary")
	}
	var stream Object
	if key != "" {
		stream, err = r.resolveEmbeddedFile(files[key])
		if err != nil {
			return result, err
		}
	}
	if stream == nil {
		for _, candidate := range fileKeys {
			if candidate == key {
				continue
			}
			stream, err = r.resolveEmbeddedFile(files[candidate])
			if err != nil {
				return result, err
			}
			if stream != nil {
				break
			}
		}
	}
	if stream != nil {
		result.Embedded, ok = stream.(*Stream)
		if !ok {
			return result, fmt.Errorf("invalid embedded file stream")
		}
	}
	return result, nil
}

// mediaDictionary 读取媒体字典，保留未知扩展字段
// 入参: object 字典或引用, optional 是否允许空值
// 返回: Dictionary 字典, error 对象类型或引用错误
func (r *Reader) mediaDictionary(object Object, optional bool) (Dictionary, error) {
	value, err := r.Resolve(object)
	if err != nil || value == nil && optional {
		return nil, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid media dictionary")
	}
	return dict, nil
}

// mediaDictionariesContext 按取消上下文读取媒体字典数组，不预先解析字典内的脚本或数据流
// 入参: ctx 取消上下文, object 数组或引用
// 返回: []Dictionary 字典列表, error 数组、字典、引用或取消错误
func (r *Reader) mediaDictionariesContext(ctx context.Context, object Object) ([]Dictionary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return nil, err
	}
	array, ok := value.(Array)
	if !ok {
		return nil, fmt.Errorf("invalid media dictionary array")
	}
	result := make([]Dictionary, 0, len(array))
	for _, object := range array {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dict, err := r.mediaDictionary(object, false)
		if err != nil {
			return nil, err
		}
		result = append(result, dict)
	}
	return result, ctx.Err()
}

// resolveIndirect 解析间接引用链并返回最终间接引用与目标对象，直接对象返回零值引用与原对象
// 入参: object 原始对象或间接引用
// 返回: Reference 最终间接引用, Object 目标对象, error 引用或循环错误
func (r *Reader) resolveIndirect(object Object) (Reference, Object, error) {
	if r == nil {
		return Reference{}, nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return Reference{}, nil, os.ErrClosed
	}
	ref, ok := object.(Reference)
	if !ok {
		return Reference{}, object, nil
	}
	resolved, err := r.Object(ref)
	if err != nil {
		return Reference{}, nil, err
	}
	if _, ok := resolved.(Reference); !ok {
		return ref, resolved, nil
	}
	seen := map[Reference]bool{ref: true}
	object = resolved
	for {
		next, ok := object.(Reference)
		if !ok {
			return ref, object, nil
		}
		if seen[next] {
			return Reference{}, nil, fmt.Errorf("cyclic indirect reference %d %d", next.Number, next.Generation)
		}
		seen[next] = true
		ref = next
		resolved, err = r.Object(next)
		if err != nil {
			return Reference{}, nil, err
		}
		object = resolved
	}
}

// resolveIndirectReference 解析对象对应的最终间接引用，直接对象返回零值引用
// 入参: object 原始对象或间接引用
// 返回: Reference 最终间接引用, error 引用或循环错误
func (r *Reader) resolveIndirectReference(object Object) (Reference, error) {
	ref, _, err := r.resolveIndirect(object)
	return ref, err
}

// mediaDictionariesWithRefs 按取消上下文读取媒体字典数组及其间接引用，不预先解析字典内的脚本或数据流
// 入参: ctx 取消上下文, object 数组或引用
// 返回: []Dictionary 字典列表, []Reference 对应间接引用列表, error 数组、字典、引用或取消错误
func (r *Reader) mediaDictionariesWithRefs(ctx context.Context, object Object) ([]Dictionary, []Reference, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return nil, nil, err
	}
	array, ok := value.(Array)
	if !ok {
		return nil, nil, fmt.Errorf("invalid media dictionary array")
	}
	result := make([]Dictionary, 0, len(array))
	refs := make([]Reference, 0, len(array))
	for _, item := range array {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		ref, value, err := r.resolveIndirect(item)
		if err != nil {
			return nil, nil, err
		}
		dict, ok := value.(Dictionary)
		if !ok {
			return nil, nil, fmt.Errorf("invalid media dictionary")
		}
		result = append(result, dict)
		refs = append(refs, ref)
	}
	return result, refs, ctx.Err()
}

// ReadThreeD 解析3D注解及共享数据引用，保留模型原始编码和视图选择
// 入参: annotation 3D注解
// 返回: ThreeD 模型信息, error 类型、引用、视图或超限错误
func (r *Reader) ReadThreeD(annotation Annotation) (ThreeD, error) {
	return r.ReadThreeDContext(context.Background(), annotation)
}

// ReadThreeDContext 解析三维注解及默认视图，支持批量测量读取取消
// 入参: ctx 取消上下文, annotation 三维注解
// 返回: ThreeD 模型信息, error 类型、引用、视图、超限、关闭或取消错误
func (r *Reader) ReadThreeDContext(ctx context.Context, annotation Annotation) (ThreeD, error) {
	result := ThreeD{Interactive: true, Dictionary: annotation.Dictionary}
	if ctx == nil || r == nil {
		return result, fmt.Errorf("invalid 3D reader or context")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if r.isClosed() {
		return result, os.ErrClosed
	}
	if annotation.Subtype != "3D" {
		return result, fmt.Errorf("not a 3D annotation")
	}
	value, err := r.Resolve(annotation.Dictionary["3DD"])
	if err != nil {
		return result, err
	}
	if dict, ok := value.(Dictionary); ok {
		typeValue, typeErr := r.Resolve(dict["Type"])
		if typeErr != nil {
			return result, typeErr
		}
		if typeValue != nil && typeValue != Name("3DRef") {
			return result, fmt.Errorf("invalid 3D reference")
		}
		value, err = r.Resolve(dict["3DD"])
		if err != nil {
			return result, err
		}
	}
	stream, ok := value.(*Stream)
	if !ok || stream == nil {
		return result, fmt.Errorf("invalid 3D stream")
	}
	result.Stream = stream
	value, err = r.Resolve(stream.Dictionary["Type"])
	if err != nil {
		return result, err
	}
	if value != nil && value != Name("3D") {
		return result, fmt.Errorf("invalid 3D stream type")
	}
	value, err = r.Resolve(stream.Dictionary["Subtype"])
	if err != nil {
		return result, err
	}
	result.Format, ok = value.(Name)
	if !ok || result.Format == "" {
		return result, fmt.Errorf("invalid 3D format")
	}
	result.Views, result.ViewReferences, err = r.mediaDictionariesWithRefs(ctx, stream.Dictionary["VA"])
	if err != nil {
		return result, err
	}
	selectorRaw := annotation.Dictionary["3DV"]
	result.DefaultView, err = r.Resolve(selectorRaw)
	if err != nil {
		return result, err
	}
	if result.DefaultView == nil {
		selectorRaw = stream.Dictionary["DV"]
		result.DefaultView, err = r.Resolve(selectorRaw)
		if err != nil {
			return result, err
		}
		if result.DefaultView == nil && len(result.Views) != 0 {
			result.DefaultView = Integer(0)
			selectorRaw = Integer(0)
		}
	}
	selector := result.DefaultView
	if selector == Name("D") {
		selectorRaw = stream.Dictionary["DV"]
		selector, err = r.Resolve(selectorRaw)
		if err != nil {
			return result, err
		}
		if selector == nil && len(result.Views) != 0 {
			selector = Integer(0)
			selectorRaw = Integer(0)
		}
	}
	switch v := selector.(type) {
	case nil:
	case Dictionary:
		result.SelectedView = v
		result.SelectedViewReference, err = r.resolveIndirectReference(selectorRaw)
		if err != nil {
			return result, err
		}
	case String:
		budget := newTextStringBudget(r)
		selectorRef, err := r.resolveIndirectReference(selectorRaw)
		if err != nil {
			return result, err
		}
		name, err := budget.decodeString(selectorRef, v, "3D view")
		if err != nil {
			return result, err
		}
		for i, view := range result.Views {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			ref, value, err := r.resolveIndirect(view["IN"])
			if err != nil {
				return result, err
			}
			if value, ok := value.(String); ok {
				internal, err := budget.decodeString(ref, value, "3D view")
				if err != nil {
					return result, err
				}
				if internal == name {
					result.SelectedView = view
					result.SelectedViewReference = result.ViewReferences[i]
					break
				}
			}
		}
		if result.SelectedView == nil {
			return result, fmt.Errorf("3D view name not found")
		}
	case Integer:
		if v < 0 || uint64(v) >= uint64(len(result.Views)) {
			return result, fmt.Errorf("invalid 3D view index")
		}
		result.SelectedView = result.Views[v]
		result.SelectedViewReference = result.ViewReferences[v]
	case Name:
		if (v != "F" && v != "L") || len(result.Views) == 0 {
			return result, fmt.Errorf("invalid 3D view selector")
		}
		index := 0
		if v == "L" {
			index = len(result.Views) - 1
		}
		result.SelectedView = result.Views[index]
		result.SelectedViewReference = result.ViewReferences[index]
	default:
		return result, fmt.Errorf("invalid 3D default view")
	}
	result.Resources, err = r.Resolve(stream.Dictionary["Resources"])
	if err != nil {
		return result, err
	}
	value, err = r.Resolve(stream.Dictionary["OnInstantiate"])
	if err != nil {
		return result, err
	}
	if value != nil {
		result.OnInstantiate, ok = value.(*Stream)
		if !ok || result.OnInstantiate == nil {
			return result, fmt.Errorf("invalid 3D initialization script")
		}
	}
	result.Animation, err = r.mediaDictionary(stream.Dictionary["AN"], true)
	if err != nil {
		return result, err
	}
	result.Activation, err = r.mediaDictionary(annotation.Dictionary["3DA"], true)
	if err != nil {
		return result, err
	}
	value, err = r.Resolve(annotation.Dictionary["3DI"])
	if err != nil {
		return result, err
	}
	if value != nil {
		flag, ok := value.(Boolean)
		if !ok {
			return result, fmt.Errorf("invalid 3D interactive flag")
		}
		result.Interactive = bool(flag)
	}
	result.ActivationPolicy, err = r.ReadThreeDActivation(result.Activation)
	if err != nil {
		return result, err
	}
	result.AnimationStyle, err = r.ReadThreeDAnimation(result.Animation)
	if err != nil {
		return result, err
	}
	result.ViewBox, err = r.ReadThreeDViewBox(annotation)
	if err != nil {
		return result, err
	}
	box := annotation.Rect
	result.AnnotationBox = Rectangle{min(box.XMin, box.XMax), min(box.YMin, box.YMax), max(box.XMin, box.XMax), max(box.YMin, box.YMax)}
	if result.SelectedView != nil {
		projection, err := r.ReadThreeDProjection(result.SelectedView["P"])
		if err != nil {
			return result, err
		}
		result.Projection = &projection
	}
	result.Camera, err = r.readThreeDCamera(ctx, result.SelectedView)
	if err != nil {
		return result, err
	}
	result.Background, err = r.ReadThreeDBackground(result.SelectedView["BG"])
	if err != nil {
		return result, err
	}
	result.Lighting, err = r.ReadThreeDLighting(result.SelectedView["LS"])
	if err != nil {
		return result, err
	}
	result.Presentation, err = r.readThreeDPresentation(ctx, result.SelectedView)
	if err != nil {
		return result, err
	}
	result.Measurements, err = r.ReadThreeDMeasurements(ctx, result.SelectedView["MA"])
	if err != nil {
		return result, err
	}
	if mode := result.Presentation.RenderMode; mode != nil && mode.AnnotationBackground {
		result.AnnotationBackground, err = r.ReadAnnotationBackground(annotation)
		if err != nil {
			return result, err
		}
	}
	return result, ctx.Err()
}

// ReadRichMedia 解析资源名称树和实例配置，允许实例资源不出现在名称树中
// 入参: ctx 取消上下文, annotation 富媒体注解
// 返回: RichMedia 媒体信息, error 资源、配置、引用、超限、关闭或取消错误
func (r *Reader) ReadRichMedia(ctx context.Context, annotation Annotation) (RichMedia, error) {
	result := RichMedia{}
	if ctx == nil || r == nil {
		return result, fmt.Errorf("invalid rich media reader or context")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if r.isClosed() {
		return result, os.ErrClosed
	}
	if annotation.Subtype != "RichMedia" {
		return result, fmt.Errorf("not a rich media annotation")
	}
	dict, err := r.mediaDictionary(annotation.Dictionary["RichMediaContent"], false)
	if err != nil {
		return result, err
	}
	result.Dictionary = dict
	budget := newTextStringBudget(r)
	assets := map[Reference]FileSpecification{}
	readAsset := func(object Object) (FileSpecification, error) {
		if err := ctx.Err(); err != nil {
			return FileSpecification{}, err
		}
		ref, _, err := r.resolveIndirect(object)
		if err != nil {
			return FileSpecification{}, err
		}
		if ref != (Reference{}) {
			if cached, ok := assets[ref]; ok {
				if err := budget.consume(int64(len(cached.Name))+int64(len(cached.Description)), "rich media"); err != nil {
					return FileSpecification{}, err
				}
				return cached, nil
			}
		}
		file, err := r.readFileSpecificationContext(ctx, object, &budget, "rich media")
		if err != nil {
			return FileSpecification{}, err
		}
		if ref != (Reference{}) {
			assets[ref] = file
		}
		return file, nil
	}
	err = r.WalkNameTree(ctx, dict["Assets"], func(name string, object Object) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		file, err := readAsset(object)
		if err != nil {
			return err
		}
		decoded, err := budget.decodeString(Reference{}, String(name), "rich media")
		if err != nil {
			return err
		}
		result.Assets = append(result.Assets, MediaAsset{Name: decoded, File: file})
		return nil
	})
	if err != nil {
		return result, err
	}
	configs, configRefs, err := r.mediaDictionariesWithRefs(ctx, dict["Configurations"])
	if err != nil {
		return result, err
	}
	if len(configs) == 0 {
		return result, fmt.Errorf("missing rich media configurations")
	}
	totalInstances := 0
	for index, config := range configs {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		value, err := r.Resolve(config["Subtype"])
		if err != nil {
			return result, err
		}
		kind, ok := value.(Name)
		if value != nil && (!ok || kind == "") {
			return result, fmt.Errorf("invalid rich media configuration subtype")
		}
		converted := MediaConfiguration{Reference: configRefs[index], Subtype: kind, Dictionary: config}
		rawInstances, err := r.Resolve(config["Instances"])
		if err != nil {
			return result, err
		}
		if rawInstances != nil {
			instanceArray, ok := rawInstances.(Array)
			if !ok {
				return result, fmt.Errorf("invalid media dictionary array")
			}
			if len(instanceArray) > maxRichMediaInstances-totalInstances {
				return result, fmt.Errorf("%w: rich media instance limit exceeded", ErrStreamLimitExceeded)
			}
			converted.Instances = make([]MediaInstance, 0, len(instanceArray))
			for _, item := range instanceArray {
				if err := ctx.Err(); err != nil {
					return result, err
				}
				instance, err := r.mediaDictionary(item, false)
				if err != nil {
					return result, err
				}
				totalInstances++
				value, err := r.Resolve(instance["Subtype"])
				if err != nil {
					return result, err
				}
				subtype, ok := value.(Name)
				if !ok || subtype == "" {
					return result, fmt.Errorf("invalid rich media instance subtype")
				}
				file, err := readAsset(instance["Asset"])
				if err != nil {
					return result, err
				}
				params, err := r.mediaDictionary(instance["Params"], true)
				if err != nil {
					return result, err
				}
				converted.Instances = append(converted.Instances, MediaInstance{Subtype: subtype, Asset: file, Parameters: params, Dictionary: instance})
			}
		}
		if converted.Subtype == "" && len(converted.Instances) != 0 {
			converted.Subtype = converted.Instances[0].Subtype
		}
		result.Configurations = append(result.Configurations, converted)
	}
	result.Views, err = r.mediaDictionariesContext(ctx, dict["Views"])
	if err != nil {
		return result, err
	}
	result.Settings, err = r.mediaDictionary(annotation.Dictionary["RichMediaSettings"], true)
	if err != nil {
		return result, err
	}
	result.Activation, err = r.mediaDictionary(result.Settings["Activation"], true)
	if err != nil {
		return result, err
	}
	result.Deactivation, err = r.mediaDictionary(result.Settings["Deactivation"], true)
	if err != nil {
		return result, err
	}
	result.Presentation, err = r.mediaDictionary(result.Activation["Presentation"], true)
	if err != nil {
		return result, err
	}
	selected, err := r.Resolve(result.Activation["Configuration"])
	if err != nil {
		return result, err
	}
	if selected != nil {
		ref, err := r.resolveIndirectReference(result.Activation["Configuration"])
		if err != nil {
			return result, err
		}
		if ref == (Reference{}) {
			return result, fmt.Errorf("rich media activation configuration requires an indirect reference")
		}
		result.ActiveConfiguration = -1
		for index, config := range result.Configurations {
			if ref == config.Reference {
				result.ActiveConfiguration = index
				break
			}
		}
		if result.ActiveConfiguration < 0 {
			return result, fmt.Errorf("rich media activation configuration is not in content")
		}
	}
	return result, ctx.Err()
}

// ReadRendition 读取媒体呈现及选择器候选树，保留必须遵守与尽力处理的约束
// 入参: ctx 取消上下文, object 呈现字典或间接引用
// 返回: *Rendition 媒体呈现, error 定义、循环引用、超限或取消错误
func (r *Reader) ReadRendition(ctx context.Context, object Object) (*Rendition, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid rendition context")
	}
	state := mediaReader{Reader: r, renditions: make(map[uintptr]mediaReadEntry[Rendition]), clips: make(map[uintptr]mediaReadEntry[MediaClip]), budget: newTextStringBudget(r)}
	return state.readRendition(ctx, object, 0)
}

// readRendition 递归读取呈现树，不将未知子类型误判为可播放媒体
// 入参: ctx 取消上下文, object 呈现对象, depth 嵌套深度
// 返回: *Rendition 呈现对象, error 引用、定义、超限或取消错误
func (r *mediaReader) readRendition(ctx context.Context, object Object, depth int) (*Rendition, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth >= 32 {
		return nil, fmt.Errorf("rendition recursion limit exceeded")
	}
	dict, err := r.mediaDictionary(object, false)
	if err != nil {
		return nil, err
	}
	id := reflect.ValueOf(dict).Pointer()
	if cached, exists := r.renditions[id]; exists {
		if cached.value == nil || depth+cached.height > 32 {
			return nil, fmt.Errorf("cyclic or excessively nested rendition")
		}
		return cached.value, nil
	}
	r.renditions[id] = mediaReadEntry[Rendition]{}
	height := 1
	result := &Rendition{Dictionary: dict}
	result.Subtype, result.Name, err = r.mediaHeader(dict, "Rendition")
	if err != nil {
		return nil, err
	}
	result.MustHonor, err = r.mediaDictionary(dict["MH"], true)
	if err != nil {
		return nil, err
	}
	result.BestEffort, err = r.mediaDictionary(dict["BE"], true)
	if err != nil {
		return nil, err
	}
	if result.Subtype == "SR" {
		value, err := r.Resolve(dict["R"])
		if err != nil {
			return nil, err
		}
		array, ok := value.(Array)
		if !ok {
			return nil, fmt.Errorf("invalid selector rendition array")
		}
		for _, child := range array {
			candidate, err := r.readRendition(ctx, child, depth+1)
			if err != nil {
				return nil, err
			}
			result.Alternatives = append(result.Alternatives, candidate)
			height = max(height, 1+r.renditions[reflect.ValueOf(candidate.Dictionary).Pointer()].height)
		}
		r.renditions[id] = mediaReadEntry[Rendition]{value: result, height: height}
		return result, nil
	}
	if result.Subtype != "MR" {
		r.renditions[id] = mediaReadEntry[Rendition]{value: result, height: height}
		return result, nil
	}
	clip, err := r.Resolve(dict["C"])
	if err != nil {
		return nil, err
	}
	if clip != nil {
		result.Clip, err = r.readMediaClip(ctx, clip, 0)
		if err != nil {
			return nil, err
		}
	}
	result.Play, err = r.mediaParameters(dict["P"], "MediaPlayParams")
	if err != nil {
		return nil, err
	}
	result.Screen, err = r.mediaParameters(dict["SP"], "MediaScreenParams")
	if err != nil {
		return nil, err
	}
	if result.Clip == nil {
		players, err := r.mediaDictionary(result.Play["PL"], true)
		if err != nil {
			return nil, err
		}
		available := false
		for _, key := range []Name{"MU", "A"} {
			value, err := r.Resolve(players[key])
			if err != nil {
				return nil, err
			}
			if value != nil {
				array, ok := value.(Array)
				if !ok {
					return nil, fmt.Errorf("invalid media player array")
				}
				available = available || len(array) != 0
			}
		}
		if !available {
			return nil, fmt.Errorf("media rendition has no input or player")
		}
	}
	r.renditions[id] = mediaReadEntry[Rendition]{value: result, height: height}
	return result, ctx.Err()
}

// ReadMediaClip 读取媒体数据或连续片段，不访问外部文件或网络
// 入参: ctx 取消上下文, object 媒体片段字典或间接引用
// 返回: *MediaClip 媒体片段, error 定义、循环引用、超限或取消错误
func (r *Reader) ReadMediaClip(ctx context.Context, object Object) (*MediaClip, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid media clip context")
	}
	state := mediaReader{Reader: r, clips: make(map[uintptr]mediaReadEntry[MediaClip]), budget: newTextStringBudget(r)}
	return state.readMediaClip(ctx, object, 0)
}

// readMediaClip 读取片段链，保留时间、帧和标记偏移的原始字典
// 入参: ctx 取消上下文, object 片段对象, depth 嵌套深度
// 返回: *MediaClip 片段信息, error 引用、定义、超限或取消错误
func (r *mediaReader) readMediaClip(ctx context.Context, object Object, depth int) (*MediaClip, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth >= 32 {
		return nil, fmt.Errorf("media clip recursion limit exceeded")
	}
	dict, err := r.mediaDictionary(object, false)
	if err != nil {
		return nil, err
	}
	id := reflect.ValueOf(dict).Pointer()
	if cached, exists := r.clips[id]; exists {
		if cached.value == nil || depth+cached.height > 32 {
			return nil, fmt.Errorf("cyclic or excessively nested media clip")
		}
		return cached.value, nil
	}
	r.clips[id] = mediaReadEntry[MediaClip]{}
	result := &MediaClip{Dictionary: dict}
	result.Subtype, result.Name, err = r.mediaHeader(dict, "MediaClip")
	if err != nil {
		return nil, err
	}
	result.MustHonor, err = r.mediaDictionary(dict["MH"], true)
	if err != nil {
		return nil, err
	}
	result.BestEffort, err = r.mediaDictionary(dict["BE"], true)
	if err != nil {
		return nil, err
	}
	if result.Subtype == "MCS" {
		result.Section, err = r.readMediaClip(ctx, dict["D"], depth+1)
		if err != nil {
			return nil, err
		}
		r.clips[id] = mediaReadEntry[MediaClip]{value: result, height: 1 + r.clips[reflect.ValueOf(result.Section.Dictionary).Pointer()].height}
		return result, nil
	}
	if result.Subtype != "MCD" {
		r.clips[id] = mediaReadEntry[MediaClip]{value: result, height: 1}
		return result, nil
	}
	fileRef, value, err := r.resolveIndirect(dict["D"])
	if err != nil {
		return nil, err
	}
	if stream, ok := value.(*Stream); ok {
		if stream == nil {
			return nil, fmt.Errorf("invalid form media clip")
		}
		typeValue, err := r.Resolve(stream.Dictionary["Type"])
		if err != nil {
			return nil, err
		}
		kind, err := r.Resolve(stream.Dictionary["Subtype"])
		if err != nil {
			return nil, err
		}
		contentType, err := r.Resolve(dict["CT"])
		if err != nil {
			return nil, err
		}
		if (typeValue != nil && typeValue != Name("XObject")) || kind != Name("Form") || contentType != nil {
			return nil, fmt.Errorf("invalid form media clip")
		}
		result.Form = stream
	} else {
		fileDict, ok := value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid media dictionary")
		}
		file, err := r.readMediaFile(fileRef, fileDict)
		if err != nil {
			return nil, err
		}
		result.File = &file
		ctRef, value, err := r.resolveIndirect(dict["CT"])
		if err != nil {
			return nil, err
		}
		if value != nil {
			text, ok := value.(String)
			if !ok {
				return nil, fmt.Errorf("invalid media content type")
			}
			if cached, exists := r.contentTypes[ctRef]; ctRef != (Reference{}) && exists {
				if err := r.budget.consume(int64(len(cached)), "media content type"); err != nil {
					return nil, err
				}
				result.ContentType = cached
			} else {
				if err := r.budget.consume(int64(len(text)), "media content type"); err != nil {
					return nil, err
				}
				for _, b := range text {
					if b > 127 {
						return nil, fmt.Errorf("non-ASCII media content type")
					}
				}
				ct := string(text)
				if ctRef != (Reference{}) {
					if r.contentTypes == nil {
						r.contentTypes = make(map[Reference]string)
					}
					r.contentTypes[ctRef] = ct
				}
				result.ContentType = ct
			}
		}
	}
	result.Permissions, err = r.mediaParameters(dict["P"], "MediaPermissions")
	if err != nil {
		return nil, err
	}
	result.Players, err = r.mediaParameters(dict["PL"], "MediaPlayers")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.clips[id] = mediaReadEntry[MediaClip]{value: result, height: 1}
	return result, nil
}

// mediaParameters 验证媒体参数对象类型及约束字典，不评估设备可用性
// 入参: object 参数字典或间接引用, kind 预期对象类型
// 返回: Dictionary 参数字典, error 字段或引用错误
func (r *Reader) mediaParameters(object Object, kind Name) (Dictionary, error) {
	dict, err := r.mediaDictionary(object, true)
	if err != nil || dict == nil {
		return dict, err
	}
	value, err := r.Resolve(dict["Type"])
	if err != nil {
		return nil, err
	}
	if value != nil && value != kind {
		return nil, fmt.Errorf("invalid %s parameter type", kind)
	}
	for _, key := range []Name{"MH", "BE"} {
		if _, err := r.mediaDictionary(dict[key], true); err != nil {
			return nil, err
		}
	}
	return dict, nil
}

// readMediaFile 在文本预算内解析媒体片段文件说明，复用共享文件说明与间接文本字符串
// 入参: ref 文件说明最终间接引用, dict 文件说明字典
// 返回: FileSpecification 文件说明, error 类型、编码或超限错误
func (r *mediaReader) readMediaFile(ref Reference, dict Dictionary) (FileSpecification, error) {
	if ref != (Reference{}) {
		if cached, exists := r.files[ref]; exists {
			if err := r.budget.consume(int64(len(cached.Name))+int64(len(cached.Description)), "media clip"); err != nil {
				return FileSpecification{}, err
			}
			return cached, nil
		}
	}
	kind, err := r.Resolve(dict["Type"])
	if err != nil {
		return FileSpecification{}, err
	}
	if kind != nil && kind != Name("Filespec") {
		return FileSpecification{}, fmt.Errorf("invalid media clip file type")
	}
	result, err := r.readFileSpecificationDict(dict, &r.budget, "media clip")
	if err != nil {
		return result, err
	}
	if ref != (Reference{}) {
		if r.files == nil {
			r.files = make(map[Reference]FileSpecification)
		}
		r.files[ref] = result
	}
	return result, nil
}

// mediaHeader 读取媒体对象类型、子类型及可选文本名称，复用共享间接字符串并控制文本预算
// 入参: dict 媒体字典, kind 对象类型
// 返回: Name 子类型, string 名称, error 字段、编码或超限错误
func (r *mediaReader) mediaHeader(dict Dictionary, kind Name) (Name, string, error) {
	value, err := r.Resolve(dict["Type"])
	if err != nil {
		return "", "", err
	}
	if value != nil && value != kind {
		return "", "", fmt.Errorf("invalid %s object type", kind)
	}
	value, err = r.Resolve(dict["S"])
	if err != nil {
		return "", "", err
	}
	subtype, ok := value.(Name)
	if !ok {
		return "", "", fmt.Errorf("invalid %s subtype", kind)
	}
	ref, value, err := r.resolveIndirect(dict["N"])
	if err != nil || value == nil {
		return subtype, "", err
	}
	name, ok := value.(String)
	if !ok {
		return "", "", fmt.Errorf("invalid media name")
	}
	text, err := r.budget.decodeString(ref, name, "media")
	return subtype, text, err
}

// Select 按深度优先顺序选择首个可用呈现，单次选择只检查每个共享节点一次
// 回调也检查选择器自身的约束，同次选择应使用一致的运行环境
// 入参: ctx 取消上下文, viable 调用方对设备、播放器和必须遵守约束的检查
// 返回: *Rendition 可用媒体呈现，无匹配返回空值, error 取消或检查错误
func (m *Rendition) Select(ctx context.Context, viable func(*Rendition) (bool, error)) (*Rendition, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid rendition selection context")
	}
	if viable == nil {
		return nil, fmt.Errorf("missing rendition viability check")
	}
	return m.selectRendition(ctx, viable, 0, make(map[*Rendition]bool))
}

// selectRendition 遍历候选树，跳过不可用选择器的整个分支
// 入参: ctx 取消上下文, viable 可用性检查, depth 嵌套深度, seen 已访问节点，值为true表示检查结束
// 返回: *Rendition 可用媒体呈现, error 循环、取消或检查错误
func (m *Rendition) selectRendition(ctx context.Context, viable func(*Rendition) (bool, error), depth int, seen map[*Rendition]bool) (*Rendition, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth >= 32 {
		return nil, fmt.Errorf("rendition selection recursion limit exceeded")
	}
	if m == nil || m.Subtype != "MR" && m.Subtype != "SR" {
		return nil, nil
	}
	if complete, exists := seen[m]; exists {
		if !complete {
			return nil, fmt.Errorf("cyclic rendition selection")
		}
		return nil, nil
	}
	seen[m] = false
	ok, err := viable(m)
	if err != nil || !ok {
		seen[m] = true
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.Subtype == "MR" {
		return m, nil
	}
	for _, child := range m.Alternatives {
		selected, err := child.selectRendition(ctx, viable, depth+1, seen)
		if err != nil || selected != nil {
			return selected, err
		}
	}
	seen[m] = true
	return nil, nil
}

// ReadMoviePlayback 在指定页面内解析视频动作目标，以显式动作参数覆盖注解播放参数
// page应为执行动作时的页面；库不执行前序跳转，也不在其他页面猜测同名目标
// 入参: ctx 取消上下文, page 当前页面, object 视频动作字典或引用
// 返回: MoviePlayback 视频播放信息, error 目标、参数、引用、超限或取消错误
func (r *Reader) ReadMoviePlayback(ctx context.Context, page *Page, object Object) (MoviePlayback, error) {
	var result MoviePlayback
	if r == nil || ctx == nil {
		return result, fmt.Errorf("invalid movie playback context")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if r.isClosed() {
		return result, os.ErrClosed
	}
	if page == nil || page.reader != r {
		return result, fmt.Errorf("invalid movie playback context")
	}
	action, err := r.ReadMovieAction(ctx, object)
	if err != nil {
		return result, err
	}
	annotation, err := r.movieTarget(ctx, page, action)
	if err != nil {
		return result, err
	}
	value, err := r.Resolve(annotation.Dictionary["A"])
	if err != nil {
		return result, err
	}
	parameters := make(Dictionary)
	switch value := value.(type) {
	case nil, Boolean:
	case Dictionary:
		maps.Copy(parameters, value)
	default:
		return result, fmt.Errorf("invalid movie annotation activation")
	}
	maps.Copy(parameters, action.Activation)
	result.Activation, err = r.ReadMovieActivation(ctx, parameters)
	if err != nil {
		return result, err
	}
	result.Movie, err = r.ReadMovie(annotation.Dictionary["Movie"])
	if err != nil {
		return result, err
	}
	result.Annotation, result.Operation = annotation, action.Operation
	return result, ctx.Err()
}

// movieTarget 按引用或标题查找当前页视频注解，不解析无关注解的外观和内容
// 入参: ctx 取消上下文, page 当前页面, action 已解析的视频动作
// 返回: Annotation 唯一目标, error 页面注解、目标歧义、超限或取消错误
func (r *Reader) movieTarget(ctx context.Context, page *Page, action MovieAction) (Annotation, error) {
	var result Annotation
	value, err := r.Resolve(page.Dictionary["Annots"])
	if err != nil {
		return result, err
	}
	array, ok := value.(Array)
	if value != nil && !ok {
		return result, fmt.Errorf("invalid page annotations")
	}
	budget := newTextStringBudget(r)
	var seen map[Reference]bool
	found := false
	for _, object := range array {
		if err := ctx.Err(); err != nil {
			return Annotation{}, err
		}
		ref, value, err := r.resolveIndirect(object)
		if err != nil {
			return Annotation{}, err
		}
		if action.Annotation != (Reference{}) && ref != action.Annotation {
			continue
		}
		if ref != (Reference{}) {
			if seen[ref] {
				continue
			}
			if seen == nil {
				seen = make(map[Reference]bool)
			}
			seen[ref] = true
		}
		dict, ok := value.(Dictionary)
		if !ok {
			continue
		}
		kind, err := r.Resolve(dict["Subtype"])
		if err != nil {
			return Annotation{}, err
		}
		if kind != Name("Movie") {
			continue
		}
		if action.Annotation == (Reference{}) {
			titleRef, value, err := r.resolveIndirect(dict["T"])
			if err != nil {
				return Annotation{}, err
			}
			text, ok := value.(String)
			if !ok {
				continue
			}
			title, err := budget.decodeString(titleRef, text, "movie target")
			if err != nil {
				return Annotation{}, err
			}
			if title != action.Title {
				continue
			}
		}
		if found {
			return Annotation{}, fmt.Errorf("%w: ambiguous movie target", ErrInvalidAction)
		}
		box, err := r.rectangle(dict["Rect"])
		if err != nil {
			return Annotation{}, err
		}
		result = Annotation{Reference: ref, Subtype: "Movie", Rect: box, Dictionary: dict}
		found = true
	}
	if !found {
		return Annotation{}, fmt.Errorf("%w: movie target is not on the current page", ErrInvalidAction)
	}
	return result, ctx.Err()
}

// ReadRenditionPlayback 按PDF表214读取媒体动作，校验屏幕在所属页注解数组中的引用
// 入参: ctx 取消上下文, object 动作字典或引用
// 返回: RenditionPlayback 媒体动作, error 参数、目标、资源或取消错误
func (r *Reader) ReadRenditionPlayback(ctx context.Context, object Object) (RenditionPlayback, error) {
	var result RenditionPlayback
	if r == nil || ctx == nil {
		return result, fmt.Errorf("invalid rendition playback context")
	}
	dict, err := r.actionDictionary(ctx, object, "Rendition")
	if err != nil {
		return result, err
	}
	js, err := r.Resolve(dict["JS"])
	if err != nil {
		return result, err
	}
	if js != nil {
		script, err := r.ReadJavaScriptAction(ctx, Dictionary{"S": Name("JavaScript"), "JS": js})
		if err != nil {
			return result, err
		}
		result.Script = &script
	}
	value, err := r.Resolve(dict["OP"])
	if err != nil {
		return result, err
	}
	if value != nil {
		op, ok := value.(Integer)
		if !ok {
			return result, fmt.Errorf("%w: invalid rendition operation", ErrInvalidAction)
		}
		operation := int64(op)
		if (operation < 0 || operation > 4) && result.Script == nil {
			return result, fmt.Errorf("%w: unrecognized rendition operation", ErrInvalidAction)
		}
		result.Operation = &operation
	} else if result.Script == nil {
		return result, fmt.Errorf("%w: missing rendition operation or script", ErrInvalidAction)
	}
	value, err = r.Resolve(dict["R"])
	if err != nil {
		return result, err
	}
	if value != nil {
		result.Rendition, err = r.ReadRendition(ctx, value)
		if err != nil {
			return result, wrapActionError(err)
		}
	} else if result.Operation != nil && (*result.Operation == 0 || *result.Operation == 4) {
		return result, fmt.Errorf("%w: missing media rendition", ErrInvalidAction)
	}
	ref, value, err := r.resolveIndirect(dict["AN"])
	if err != nil {
		return result, err
	}
	if value == nil && (result.Operation == nil || *result.Operation < 0 || *result.Operation > 4) {
		return result, ctx.Err()
	}
	if ref == (Reference{}) {
		return result, fmt.Errorf("%w: missing screen annotation reference", ErrInvalidAction)
	}
	screen, ok := value.(Dictionary)
	if !ok {
		return result, fmt.Errorf("%w: invalid screen annotation", ErrInvalidAction)
	}
	kind, err := r.Resolve(screen["Subtype"])
	if err != nil {
		return result, err
	}
	if kind != Name("Screen") {
		return result, fmt.Errorf("%w: rendition target is not a screen annotation", ErrInvalidAction)
	}
	page, value, err := r.resolveIndirect(screen["P"])
	if err != nil {
		return result, err
	}
	if page == (Reference{}) {
		return result, fmt.Errorf("%w: missing screen page reference", ErrInvalidAction)
	}
	owner, ok := value.(Dictionary)
	if !ok {
		return result, fmt.Errorf("%w: invalid screen page", ErrInvalidAction)
	}
	kind, err = r.Resolve(owner["Type"])
	if err != nil {
		return result, err
	}
	if kind != Name("Page") {
		return result, fmt.Errorf("%w: invalid screen page type", ErrInvalidAction)
	}
	value, err = r.Resolve(owner["Annots"])
	if err != nil {
		return result, err
	}
	annots, ok := value.(Array)
	if !ok {
		return result, fmt.Errorf("%w: invalid screen page annotations", ErrInvalidAction)
	}
	found := false
	for _, object := range annots {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		current, err := r.resolveIndirectReference(object)
		if err != nil {
			return result, err
		}
		if current == ref {
			found = true
			break
		}
	}
	if !found {
		return result, fmt.Errorf("%w: screen annotation is not on its declared page", ErrInvalidAction)
	}
	box, err := r.rectangle(screen["Rect"])
	if err != nil {
		return result, wrapActionError(err)
	}
	result.Annotation = Annotation{Reference: ref, Subtype: "Screen", Rect: box, Dictionary: screen}
	result.Page = page
	return result, ctx.Err()
}
