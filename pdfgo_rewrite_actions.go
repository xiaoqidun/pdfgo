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
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// MovieAnnotation 描述新增视频注解（Rect用默认用户空间，Title为UTF-8），同Movie指针复用资源且源数据在写出期间须可读
// Activation接受nil（默认播放）、Boolean（false禁用点击）或Dictionary，其中引用须属当前文件；海报支持Boolean或图像流
// 文件说明仅按结构化字段写出，忽略Dictionary且不自动补充时间与作者
type MovieAnnotation struct {
	Rect       Rectangle
	Title      string
	Movie      *Movie
	Activation Object
}

// NavigationAction 描述导航或媒体播放动作，须且仅须指定一项，库不访问外部资源、不执行脚本或播放媒体
// URI使用UTF-8或已转义地址并转为ASCII写出；External按结构化字段写出（忽略File.Dictionary），File.Name使用路径或URL
// Sound音量零值为静音，写出期间源流及文件数据须保持可读；Rendition引用原有或新增屏幕注解
// Movie指向原有或新增视频注解（未指定Annotation和Target时按Title查找，跨页播放须先跳转），Activation仅写出显式参数且引用须属当前文件
type NavigationAction struct {
	Destination *Destination
	External    *ExternalGoToAction
	Attachment  *AttachmentAction
	Sound       *SoundAction
	Movie       *MovieAction
	Rendition   *RenditionAction
	URI         string
}

// linkNavigation 保存链接目标替换或完整动作序列替换
type linkNavigation struct {
	destination    Array
	action         Dictionary
	replaceActions bool
}

// RenditionAction 描述媒体呈现操作，Annotation和Target分别引用原有或新增屏幕注解，须指定一项
// Operation取0至4，依次表示播放并替换、停止、暂停、恢复、播放或恢复；0和4须提供Rendition
// 呈现及片段按结构化字段写出，Dictionary不参与写出；参数中的引用须属于当前文件
// 同一呈现、片段或文件指针复用输出资源，不读取外部文件，不执行播放或脚本
type RenditionAction struct {
	Annotation Reference
	Target     *ScreenAnnotation
	Operation  int
	Rendition  *Rendition
}

// renditionOutput 保存呈现、片段及文件的写出状态，复用共享资源
type renditionOutput struct {
	reader           *Reader
	copy             rewriteObjectCopy
	renditions       map[*Rendition]Reference
	clips            map[*MediaClip]Reference
	files            map[*FileSpecification]Reference
	activeRenditions map[*Rendition]bool
	activeClips      map[*MediaClip]bool
}

// ScreenAnnotation 描述媒体播放区域及点击动作，Rect使用默认用户空间，Title使用UTF-8文字
// Appearance须为表单流，空值写出空白外观；嵌套引用按流所属Reader解析
// Actions为空时不添加点击动作，不自动启动媒体，也不创建页面跳转
// Hidden隐藏静态注解并关闭其鼠标交互，不禁止外部动作在该区域播放媒体
type ScreenAnnotation struct {
	Rect       Rectangle
	Title      string
	Appearance *Stream
	Actions    []NavigationAction
	Hidden     bool
}

// externalFileSpecification 生成外部文件说明，路径使用UTF-8字节及Unicode文件名
// 入参: file 文件名称、文件系统及说明
// 返回: Dictionary 文件说明, error 名称编码或内嵌文件错误
func externalFileSpecification(file FileSpecification) (Dictionary, error) {
	if file.Name == "" || file.Embedded != nil {
		return nil, fmt.Errorf("invalid external file specification")
	}
	name, err := EncodeTextString(file.Name)
	if err != nil {
		return nil, err
	}
	dict := Dictionary{"Type": Name("Filespec"), "F": String(file.Name), "UF": name}
	if file.FileSystem != "" {
		if !validPDFName(file.FileSystem) {
			return nil, fmt.Errorf("null byte in PDF name")
		}
		dict["FS"] = file.FileSystem
	}
	if file.FileSystem == "URL" {
		uri, err := navigationURI(file.Name)
		if err != nil {
			return nil, err
		}
		dict["F"], dict["UF"] = uri, String(bytes.Clone(uri))
	}
	if file.Description != "" {
		description, err := EncodeTextString(file.Description)
		if err != nil {
			return nil, err
		}
		dict["Desc"] = description
	}
	return dict, nil
}

// rewriteMovieTime 写出非负时间，超出32位整数范围时采用大端64位字节串
// 入参: value 已校验的时间和时间单位
// 返回: Object 时间值或二元数组
func rewriteMovieTime(value MovieTime) Object {
	var time Object = Integer(value.Value)
	if value.Value > math.MaxInt32 {
		data := make(String, 8)
		binary.BigEndian.PutUint64(data, uint64(value.Value))
		time = data
	}
	if value.Scale != 0 {
		return Array{time, Integer(value.Scale)}
	}
	return time
}

// navigationURI 校验URI并将非ASCII字节及非法URI字符转换为百分号编码
// 入参: value UTF-8地址
// 返回: String ASCII地址, error 编码或地址错误
func navigationURI(value string) (String, error) {
	if !utf8.ValidString(value) {
		return nil, fmt.Errorf("invalid PDF URI encoding")
	}
	if _, err := url.PathUnescape(value); err != nil {
		return nil, fmt.Errorf("invalid PDF URI: %w", err)
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return nil, fmt.Errorf("invalid PDF URI: %w", err)
	}
	value = parsed.String()
	var result strings.Builder
	result.Grow(len(value))
	const hex = "0123456789ABCDEF"
	for i := range len(value) {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~:/?#[]@!$&'()*+,;=%", rune(c)) {
			result.WriteByte(c)
		} else {
			result.WriteByte('%')
			result.WriteByte(hex[c>>4])
			result.WriteByte(hex[c&15])
		}
	}
	return String(result.String()), nil
}

// normalizeOutlineRefs 将大纲修改映射中的间接引用链规范化为最终目录项对象引用
// 入参: r 关联阅读器, source 原始大纲修改映射
// 返回: map[Reference]T 规范化后的映射, error 引用循环或冲突错误
func normalizeOutlineRefs[T any](r *Reader, source map[Reference]T) (map[Reference]T, error) {
	if len(source) == 0 {
		return nil, nil
	}
	normalized := make(map[Reference]T, len(source))
	for ref, value := range source {
		target := ref
		if ref.Number > 0 && ref.Generation >= 0 && ref.Generation <= 65535 {
			resolved, err := r.resolveIndirectReference(ref)
			if err != nil {
				return nil, err
			}
			if resolved != (Reference{}) {
				target = resolved
			}
		}
		if _, exists := normalized[target]; exists {
			return nil, fmt.Errorf("conflicting PDF outline replacement")
		}
		normalized[target] = value
	}
	return normalized, nil
}

// rewriteSound 写出采样流或自描述音频文件，不访问外部资源或执行音频编码
// 入参: ctx 取消上下文, r 当前阅读器, sound 音频信息, result 输出对象, number 最大对象编号, ref 音频输出引用
// 返回: *Stream 独立音频流, error 参数、复制或取消错误
func rewriteSound(ctx context.Context, r *Reader, sound Sound, result map[Reference]Object, number *int64, ref Reference) (*Stream, error) {
	dict := Dictionary{"Type": Name("Sound")}
	if sound.File != nil {
		ref, err := rewriteFile(ctx, r, *sound.File, result, number)
		if err != nil {
			return nil, err
		}
		dict["F"] = ref
		return &Stream{Dictionary: dict}, ctx.Err()
	}
	if sound.Stream == nil {
		return nil, fmt.Errorf("missing sound samples")
	}
	if math.IsNaN(sound.Rate) || math.IsInf(sound.Rate, 0) || sound.Rate <= 0 {
		return nil, fmt.Errorf("invalid sound sampling rate")
	}
	channels, bits, encoding := sound.Channels, sound.Bits, sound.Encoding
	if channels == 0 {
		channels = 1
	}
	if bits == 0 {
		bits = 8
	}
	if encoding == "" {
		encoding = "Raw"
	}
	if channels < 0 || bits < 0 {
		return nil, fmt.Errorf("invalid sound sample dimensions")
	}
	if encoding != "Raw" && encoding != "Signed" && encoding != "muLaw" && encoding != "ALaw" {
		return nil, fmt.Errorf("invalid sound encoding")
	}
	dict["R"], dict["C"], dict["B"], dict["E"] = Real(sound.Rate), Integer(channels), Integer(bits), encoding
	dict["Filter"], dict["DecodeParms"] = sound.Stream.Dictionary["Filter"], sound.Stream.Dictionary["DecodeParms"]
	if sound.Compression != "" {
		dict["CO"] = sound.Compression
		if parameter := sound.Stream.Dictionary["CP"]; parameter != nil {
			dict["CP"] = parameter
		}
	}
	stream := *sound.Stream
	stream.Dictionary = dict
	source := r
	if !r.ownsObject(stream.reader, stream.cache) {
		source = stream.reader
	}
	if source != nil && source.isClosed() {
		return nil, os.ErrClosed
	}
	copier := rewriteObjectCopy{ctx: ctx, source: source, objects: result, number: number, copied: make(map[rewriteObjectIdentity]Reference)}
	copier.copied[rewriteObjectIdentity{kind: 's', pointer: reflect.ValueOf(sound.Stream).Pointer()}] = ref
	return copier.copyStream(&stream)
}

// rewriteExternalGoTo 生成跨文件跳转动作，不读取或执行目标文件
// 入参: ctx 取消上下文, action 跨文件跳转
// 返回: Dictionary 动作字典, error 文件、目标或路径错误
func (r *Reader) rewriteExternalGoTo(ctx context.Context, action ExternalGoToAction) (Dictionary, error) {
	if action.Type != "GoToR" && action.Type != "GoToE" {
		return nil, fmt.Errorf("invalid external go-to action type")
	}
	if action.Type == "GoToR" && (action.File == nil || len(action.Target) != 0) {
		return nil, fmt.Errorf("remote go-to requires a file without an embedded target")
	}
	if action.Type == "GoToE" && action.File == nil && len(action.Target) == 0 {
		return nil, fmt.Errorf("missing embedded go-to target")
	}
	destination, err := r.rewriteRemoteDestination(action.Destination)
	if err != nil {
		return nil, err
	}
	dict := Dictionary{"S": action.Type, "D": destination}
	if action.File != nil {
		file, err := externalFileSpecification(*action.File)
		if err != nil {
			return nil, err
		}
		dict["F"] = file
	}
	if action.NewWindow != nil {
		dict["NewWindow"] = Boolean(*action.NewWindow)
	}
	parent := dict
	budget := newTextStringBudget()
	for _, target := range action.Target {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		step := Dictionary{"R": target.Relation}
		if target.Name != nil {
			step["N"] = *target.Name
		}
		if target.Page != nil {
			step["P"] = target.Page
		}
		if target.Annotation != nil {
			step["A"] = target.Annotation
		}
		for _, value := range []Object{target.Page, target.Annotation} {
			switch value.(type) {
			case nil, Integer, String:
			default:
				return nil, fmt.Errorf("invalid embedded target selector")
			}
		}
		parsed, err := r.readEmbeddedTargetContext(ctx, step, &budget, nil)
		if err != nil {
			return nil, err
		}
		if parsed.Name != nil {
			step["N"] = *parsed.Name
		}
		if parsed.Page != nil {
			step["P"] = parsed.Page
			step["A"] = parsed.Annotation
		}
		parent["T"] = step
		parent = step
	}
	return dict, ctx.Err()
}

// rewriteRemoteDestination 生成远程目标，保留命名目标字节，不使用源文档页引用
// 入参: destination 远程目标
// 返回: Object 名称或显式目标, error 页码或显示参数错误
func (r *Reader) rewriteRemoteDestination(destination RemoteDestination) (Object, error) {
	if destination.Named != nil {
		switch name := destination.Named.(type) {
		case Name:
			if !validPDFName(name) {
				return nil, fmt.Errorf("null byte in PDF name")
			}
			return name, nil
		case String:
			return String(bytes.Clone(name)), nil
		default:
			return nil, fmt.Errorf("invalid named remote destination")
		}
	}
	if destination.Page < 0 {
		return nil, fmt.Errorf("invalid remote destination page")
	}
	return r.rewriteDestinationArray(Integer(destination.Page), destination.Mode, destination.Parameters)
}

// navigationVersion 按对象去重计算动作链及文件说明所需的PDF版本
// 入参: ctx 取消上下文, object 首个动作
// 返回: string 最低版本, error 动作结构或取消错误
func (r *Reader) navigationVersion(ctx context.Context, object Object) (string, error) {
	version := "1.1"
	stack := []Object{object}
	seen := make(map[uintptr]bool)
	for len(stack) != 0 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		object = stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		value, err := r.Resolve(object)
		if err != nil {
			return "", err
		}
		action, ok := value.(Dictionary)
		if !ok || action == nil {
			return "", fmt.Errorf("invalid action dictionary")
		}
		id := reflect.ValueOf(action).Pointer()
		if seen[id] {
			continue
		}
		seen[id] = true
		next, err := r.Resolve(action["Next"])
		if err != nil {
			return "", err
		}
		if next != nil {
			if list, ok := next.(Array); ok {
				stack = append(stack, list...)
			} else {
				stack = append(stack, next)
			}
		}
		if next != nil || action["NewWindow"] != nil {
			version = max(version, "1.2")
		}
		kind, err := r.Resolve(action["S"])
		if err != nil {
			return "", err
		}
		if kind == Name("GoToE") {
			version = max(version, "1.6")
		}
		if kind == Name("Rendition") {
			version = max(version, "1.5")
		}
		if kind == Name("Sound") || kind == Name("Movie") {
			version = max(version, "1.2")
		}
		if kind != Name("GoToR") && kind != Name("GoToE") {
			continue
		}
		value, err = r.Resolve(action["F"])
		if err != nil {
			return "", err
		}
		if file, ok := value.(Dictionary); ok {
			if file["UF"] != nil {
				version = max(version, "1.7")
			}
			if file["Desc"] != nil {
				version = max(version, "1.6")
			}
		}
	}
	return version, ctx.Err()
}

// lifecycleReplacements 替换文档打开及页面打开、关闭动作，不执行事件
// 入参: ctx 取消上下文, options 替换配置, result 已有替换对象, resources 动作资源
// 返回: error 页面、动作或取消错误
func (r *Reader) lifecycleReplacements(ctx context.Context, options RewriteOptions, result map[Reference]Object, resources *rewriteResources) error {
	if options.OpenActions == nil && len(options.PageOpenActions) == 0 && len(options.PageCloseActions) == 0 {
		return nil
	}
	pages := make(map[Reference]bool)
	if err := r.WalkPages(ctx, func(_ int, page *Page) error {
		pages[page.Reference] = true
		return nil
	}); err != nil {
		return err
	}
	if options.OpenActions != nil {
		action, err := r.navigationAction(ctx, options.OpenActions, pages, resources)
		if err != nil {
			return err
		}
		ref, ok := r.Trailer["Root"].(Reference)
		if !ok {
			return fmt.Errorf("PDF catalog is not indirect")
		}
		catalog, err := r.rewriteDictionary(ref, result)
		if err != nil {
			return err
		}
		delete(catalog, "OpenAction")
		if action != nil {
			catalog["OpenAction"] = action
		}
		result[ref] = catalog
	}
	for _, event := range []struct {
		name  Name
		pages map[Reference][]NavigationAction
	}{{"O", options.PageOpenActions}, {"C", options.PageCloseActions}} {
		for ref, actions := range event.pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !pages[ref] {
				return fmt.Errorf("PDF action page is not in the page tree")
			}
			action, err := r.navigationAction(ctx, actions, pages, resources)
			if err != nil {
				return err
			}
			page, err := r.rewriteDictionary(ref, result)
			if err != nil {
				return err
			}
			value, err := r.Resolve(page["AA"])
			if err != nil {
				return err
			}
			additional := make(Dictionary)
			if value != nil {
				original, ok := value.(Dictionary)
				if !ok {
					return fmt.Errorf("invalid PDF page additional actions")
				}
				additional = maps.Clone(original)
			}
			delete(additional, event.name)
			if action != nil {
				additional[event.name] = action
			}
			delete(page, "AA")
			if len(additional) != 0 {
				page["AA"] = additional
			}
			result[ref] = page
		}
	}
	return ctx.Err()
}

// pageActionVersion 计算页面打开、关闭动作所需的最低版本，不继承父级事件
// 入参: ctx 取消上下文, dict 待写字典
// 返回: string 最低版本, error 类型、动作或取消错误
func (r *Reader) pageActionVersion(ctx context.Context, dict Dictionary) (string, error) {
	version := "1.0"
	if dict["AA"] == nil {
		return version, nil
	}
	kind, err := r.Resolve(dict["Type"])
	if err != nil || kind != Name("Page") {
		return version, err
	}
	value, err := r.Resolve(dict["AA"])
	if err != nil || value == nil {
		return version, err
	}
	additional, ok := value.(Dictionary)
	if !ok {
		return "", fmt.Errorf("invalid PDF page additional actions")
	}
	for _, key := range []Name{"O", "C"} {
		if additional[key] == nil {
			continue
		}
		action, err := r.Resolve(additional[key])
		if err != nil {
			return "", err
		}
		if action == nil {
			continue
		}
		required, err := r.navigationVersion(ctx, action)
		if err != nil {
			return "", err
		}
		version = max(version, "1.2", required)
	}
	return version, ctx.Err()
}

// rewriteDictionary 复制当前替换字典或源字典，隔离后续修改
// 入参: ref 对象引用, replacements 已有替换对象
// 返回: Dictionary 字典副本, error 引用或类型错误
func (r *Reader) rewriteDictionary(ref Reference, replacements map[Reference]Object) (Dictionary, error) {
	value, exists := replacements[ref]
	if !exists {
		var err error
		value, err = r.Object(ref)
		if err != nil {
			return nil, err
		}
	}
	dict, ok := value.(Dictionary)
	if !ok || dict == nil {
		return nil, fmt.Errorf("invalid PDF replacement dictionary")
	}
	return maps.Clone(dict), nil
}

// movieActions 校验视频目标并准备独立的播放动作，不读取或播放媒体文件
// 入参: ctx 取消上下文, options 替换配置, added 新增视频注解引用
// 返回: map[*MovieAction]Dictionary 视频动作, error 目标、参数或取消错误
func (r *Reader) movieActions(ctx context.Context, options RewriteOptions, added map[*MovieAnnotation]Reference) (map[*MovieAction]Dictionary, error) {
	var result map[*MovieAction]Dictionary
	for actions := range options.actionSequences() {
		for _, action := range actions {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if action.Movie == nil {
				continue
			}
			if result == nil {
				result = make(map[*MovieAction]Dictionary)
			}
			result[action.Movie] = nil
		}
	}
	if len(result) == 0 {
		return nil, ctx.Err()
	}
	refs := make(map[Reference]bool)
	titles := make(map[string]bool)
	for action := range result {
		if action.Target != nil {
			if action.Annotation != (Reference{}) || action.Title != "" || added[action.Target] == (Reference{}) {
				return nil, fmt.Errorf("invalid new movie annotation target")
			}
		} else if action.Annotation != (Reference{}) {
			if action.Annotation.Number <= 0 || action.Annotation.Generation < 0 || action.Annotation.Generation > 65535 || action.Title != "" {
				return nil, fmt.Errorf("invalid movie annotation reference")
			}
			refs[action.Annotation] = false
		} else {
			titles[action.Title] = false
		}
	}
	var err error
	if len(refs) != 0 || len(titles) != 0 {
		budget := newTextStringBudget()
		seenTitles := make(map[Reference]bool)
		err = r.WalkPages(ctx, func(_ int, page *Page) error {
			value, err := r.Resolve(page.Dictionary["Annots"])
			if err != nil || value == nil {
				return err
			}
			annotations, ok := value.(Array)
			if !ok {
				return fmt.Errorf("invalid PDF page annotations")
			}
			for _, object := range annotations {
				if err := ctx.Err(); err != nil {
					return err
				}
				ref, indirect := object.(Reference)
				_, selected := refs[ref]
				if !selected && len(titles) == 0 {
					continue
				}
				annotRef, value, err := r.resolveIndirect(object)
				if err != nil {
					return err
				}
				dict, ok := value.(Dictionary)
				if !ok {
					continue
				}
				kind, err := r.Resolve(dict["Subtype"])
				if err != nil {
					return err
				}
				if kind != Name("Movie") {
					continue
				}
				if selected && indirect {
					refs[ref] = true
				}
				if len(titles) == 0 {
					continue
				}
				if annotRef != (Reference{}) {
					if seenTitles[annotRef] {
						continue
					}
					seenTitles[annotRef] = true
				}
				titleRef, value, err := r.resolveIndirect(dict["T"])
				if err != nil {
					return err
				}
				if text, ok := value.(String); ok {
					title, err := budget.decodeString(titleRef, text)
					if err != nil {
						return err
					}
					if _, selected := titles[title]; selected {
						titles[title] = true
					}
				}
			}
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	for action := range result {
		if action.Target == nil && (action.Annotation != (Reference{}) && !refs[action.Annotation] || action.Annotation == (Reference{}) && !titles[action.Title]) {
			return nil, fmt.Errorf("movie target is not a page annotation")
		}
		dict, err := r.rewriteMovieActivation(ctx, action.Activation)
		if err != nil {
			return nil, err
		}
		dict["S"] = Name("Movie")
		operation := action.Operation
		if operation == "" {
			operation = "Play"
		}
		if operation != "Play" && operation != "Stop" && operation != "Pause" && operation != "Resume" {
			return nil, fmt.Errorf("invalid movie action operation")
		}
		dict["Operation"] = operation
		if action.Target != nil {
			dict["Annotation"] = added[action.Target]
		} else if action.Annotation != (Reference{}) {
			dict["Annotation"] = action.Annotation
		} else {
			dict["T"], err = EncodeTextString(action.Title)
			if err != nil {
				return nil, err
			}
		}
		result[action] = dict
	}
	return result, ctx.Err()
}

// rewriteMovieActivation 解析显式播放参数并解除间接引用，不覆盖未指定的注解默认值
// 入参: ctx 取消上下文, dict 播放参数，引用须属于当前文件
// 返回: Dictionary 独立播放参数, error 参数、引用或取消错误
func (r *Reader) rewriteMovieActivation(ctx context.Context, dict Dictionary) (Dictionary, error) {
	if len(dict) == 0 {
		return make(Dictionary), ctx.Err()
	}
	activation, err := r.ReadMovieActivation(ctx, dict)
	if err != nil {
		return nil, err
	}
	result := make(Dictionary, len(dict))
	for key, object := range dict {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := r.Resolve(object)
		if err != nil {
			return nil, err
		}
		if value == nil {
			continue
		}
		switch key {
		case "Start":
			result[key] = rewriteMovieTime(*activation.Start)
		case "Duration":
			result[key] = rewriteMovieTime(*activation.Duration)
		case "Rate":
			result[key] = Real(activation.Rate)
		case "Volume":
			result[key] = Real(activation.Volume)
		case "ShowControls":
			result[key] = Boolean(activation.ShowControls)
		case "Synchronous":
			result[key] = Boolean(activation.Synchronous)
		case "Mode":
			result[key] = activation.Mode
		case "FWScale":
			result[key] = Array{Integer(activation.FloatingScale[0]), Integer(activation.FloatingScale[1])}
		case "FWPosition":
			result[key] = Array{Real(activation.FloatingPosition[0]), Real(activation.FloatingPosition[1])}
		default:
			return nil, fmt.Errorf("unknown movie activation parameter: %s", key)
		}
	}
	return result, ctx.Err()
}

// movieAnnotationReplacements 按页追加视频注解，复用视频数据并隔离原注解数组
// 入参: ctx 取消上下文, additions 页面及新增注解, result 已有替换对象
// 返回: map[*MovieAnnotation]Reference 新增注解引用, error 页面、资源或取消错误
func (r *Reader) movieAnnotationReplacements(ctx context.Context, additions map[Reference][]*MovieAnnotation, result map[Reference]Object) (map[*MovieAnnotation]Reference, error) {
	if len(additions) == 0 {
		return nil, nil
	}
	number, err := r.maxRewriteObjectID(ctx, result)
	if err != nil {
		return nil, err
	}
	refs := make(map[*MovieAnnotation]Reference)
	media := make(map[*Movie]Reference)
	visited := make(map[Reference]bool)
	err = r.WalkPages(ctx, func(_ int, source *Page) error {
		annotations, exists := additions[source.Reference]
		if !exists {
			return nil
		}
		visited[source.Reference] = true
		if len(annotations) == 0 {
			return nil
		}
		page, err := r.rewriteDictionary(source.Reference, result)
		if err != nil {
			return err
		}
		value, err := r.Resolve(page["Annots"])
		if err != nil {
			return err
		}
		var array Array
		if value != nil {
			var ok bool
			array, ok = value.(Array)
			if !ok {
				return fmt.Errorf("invalid PDF page annotations")
			}
			array = slices.Clone(array)
		}
		for _, annotation := range annotations {
			if err := ctx.Err(); err != nil {
				return err
			}
			if annotation == nil || annotation.Movie == nil || refs[annotation] != (Reference{}) {
				return fmt.Errorf("missing or repeated movie annotation")
			}
			box := annotation.Rect
			for _, value := range []float64{box.XMin, box.YMin, box.XMax, box.YMax} {
				if math.IsNaN(value) || math.IsInf(value, 0) {
					return fmt.Errorf("invalid movie annotation rectangle")
				}
			}
			if box.XMin > box.XMax || box.YMin > box.YMax {
				return fmt.Errorf("inverted movie annotation rectangle")
			}
			movie, exists := media[annotation.Movie]
			if !exists {
				movie, err = r.rewriteMovie(ctx, *annotation.Movie, result, &number)
				if err != nil {
					return err
				}
				media[annotation.Movie] = movie
			}
			title, err := EncodeTextString(annotation.Title)
			if err != nil {
				return err
			}
			dict := Dictionary{"Type": Name("Annot"), "Subtype": Name("Movie"), "P": source.Reference, "Rect": Array{Real(box.XMin), Real(box.YMin), Real(box.XMax), Real(box.YMax)}, "Movie": movie, "T": title}
			switch activation := annotation.Activation.(type) {
			case nil:
			case Boolean:
				dict["A"] = activation
			case Dictionary:
				dict["A"], err = r.rewriteMovieActivation(ctx, activation)
				if err != nil {
					return err
				}
			default:
				return fmt.Errorf("invalid movie annotation activation")
			}
			ref, err := appendRewriteObject(result, &number, dict)
			if err != nil {
				return err
			}
			refs[annotation] = ref
			array = append(array, ref)
		}
		page["Annots"] = array
		result[source.Reference] = page
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(visited) != len(additions) {
		return nil, fmt.Errorf("movie annotation page is not in the page tree")
	}
	return refs, ctx.Err()
}

// rewriteMovie 写出视频文件、显示参数及海报，海报保留编码和关联资源
// 入参: ctx 取消上下文, movie 视频信息, result 输出对象, number 最大对象编号
// 返回: Reference 视频字典引用, error 参数、资源或取消错误
func (r *Reader) rewriteMovie(ctx context.Context, movie Movie, result map[Reference]Object, number *int64) (Reference, error) {
	dict := make(Dictionary)
	if movie.Width != 0 || movie.Height != 0 {
		if movie.Width <= 0 || movie.Height <= 0 || math.IsNaN(movie.Width) || math.IsNaN(movie.Height) || math.IsInf(movie.Width, 0) || math.IsInf(movie.Height, 0) {
			return Reference{}, fmt.Errorf("invalid movie dimensions")
		}
		dict["Aspect"] = Array{Real(movie.Width), Real(movie.Height)}
	}
	if movie.Rotate%90 != 0 {
		return Reference{}, fmt.Errorf("invalid movie rotation")
	}
	if movie.Rotate != 0 {
		dict["Rotate"] = Integer((movie.Rotate%360 + 360) % 360)
	}
	switch poster := movie.Poster.(type) {
	case nil:
	case Boolean:
		dict["Poster"] = poster
	case *Stream:
		if poster == nil {
			return Reference{}, fmt.Errorf("missing movie poster")
		}
		source := r
		if !r.ownsObject(poster.reader, poster.cache) {
			source = poster.reader
		}
		if _, err := source.ReadImage(poster); err != nil {
			return Reference{}, err
		}
		copier := rewriteObjectCopy{ctx: ctx, source: source, objects: result, number: number, copied: make(map[rewriteObjectIdentity]Reference)}
		value, err := copier.copy(poster)
		if err != nil {
			return Reference{}, err
		}
		dict["Poster"] = value
	default:
		return Reference{}, fmt.Errorf("invalid movie poster")
	}
	file, err := rewriteFile(ctx, r, movie.File, result, number)
	if err != nil {
		return Reference{}, err
	}
	dict["F"] = file
	return appendRewriteObject(result, number, dict)
}

// navigationReplacements 校验导航修改并按实际层级更新大纲节点
// 入参: ctx 取消上下文, options 替换配置, result 已有替换对象, resources 动作资源
// 返回: map[AnnotationLocation]linkNavigation 链接导航修改, error 页面、目标或大纲错误
func (r *Reader) navigationReplacements(ctx context.Context, options RewriteOptions, result map[Reference]Object, resources *rewriteResources) (map[AnnotationLocation]linkNavigation, error) {
	if len(options.LinkDestinations) == 0 && len(options.LinkActions) == 0 && len(options.OutlineDestinations) == 0 && len(options.OutlineTitles) == 0 && len(options.OutlineActions) == 0 {
		return nil, nil
	}
	pages := make(map[Reference]bool)
	needsPages := len(options.LinkDestinations) != 0 || len(options.LinkActions) != 0 || len(options.OutlineDestinations) != 0
	for location := range options.LinkActions {
		if _, exists := options.LinkDestinations[location]; exists {
			return nil, fmt.Errorf("conflicting PDF link actions and destination")
		}
	}
	outlineDestinations, err := normalizeOutlineRefs(r, options.OutlineDestinations)
	if err != nil {
		return nil, err
	}
	outlineTitles, err := normalizeOutlineRefs(r, options.OutlineTitles)
	if err != nil {
		return nil, err
	}
	outlineActions, err := normalizeOutlineRefs(r, options.OutlineActions)
	if err != nil {
		return nil, err
	}
	for ref, actions := range outlineActions {
		if _, exists := outlineDestinations[ref]; exists {
			return nil, fmt.Errorf("conflicting PDF outline actions and destination")
		}
		for _, action := range actions {
			needsPages = needsPages || action.Destination != nil
		}
	}
	if needsPages {
		if err := r.WalkPages(ctx, func(_ int, page *Page) error {
			pages[page.Reference] = true
			return nil
		}); err != nil {
			return nil, err
		}
	}
	links := make(map[AnnotationLocation]linkNavigation, len(options.LinkDestinations)+len(options.LinkActions))
	for location, dest := range options.LinkDestinations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !pages[location.Page] {
			return nil, fmt.Errorf("PDF link page is not in the page tree")
		}
		array, err := r.rewriteDestination(dest, pages)
		if err != nil {
			return nil, err
		}
		links[location] = linkNavigation{destination: array}
	}
	for location, actions := range options.LinkActions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !pages[location.Page] {
			return nil, fmt.Errorf("PDF link page is not in the page tree")
		}
		action, err := r.navigationAction(ctx, actions, pages, resources)
		if err != nil {
			return nil, err
		}
		links[location] = linkNavigation{action: action, replaceActions: true}
	}
	if len(outlineDestinations) == 0 && len(outlineTitles) == 0 && len(outlineActions) == 0 {
		return links, nil
	}
	catalog, err := r.catalogDictionary()
	if err != nil {
		return nil, err
	}
	root, err := r.resolveIndirectReference(catalog["Outlines"])
	if err != nil {
		return nil, err
	}
	if root == (Reference{}) {
		return nil, fmt.Errorf("PDF outline root is not indirect")
	}
	parents := []Reference{root}
	destCount, titleCount, actionCount := 0, 0, 0
	err = r.WalkOutlines(ctx, func(level int, item OutlineItem) error {
		if level < 0 || level >= len(parents) {
			return fmt.Errorf("invalid PDF outline hierarchy")
		}
		parent := parents[level]
		parents = append(parents[:level+1], item.Reference)
		originalParent, _ := item.Dictionary["Parent"].(Reference)
		dest, changeDest := outlineDestinations[item.Reference]
		title, changeTitle := outlineTitles[item.Reference]
		actions, changeActions := outlineActions[item.Reference]
		if !changeDest && !changeTitle && !changeActions && originalParent == parent {
			return nil
		}
		if _, exists := result[item.Reference]; exists {
			return fmt.Errorf("conflicting PDF outline replacement")
		}
		updated := maps.Clone(item.Dictionary)
		updated["Parent"] = parent
		if changeDest {
			array, err := r.rewriteDestination(dest, pages)
			if err != nil {
				return err
			}
			if err := r.replaceDestination(updated, array); err != nil {
				return err
			}
			destCount++
		}
		if changeTitle {
			encoded, err := EncodeTextString(title)
			if err != nil {
				return err
			}
			updated["Title"] = encoded
			titleCount++
		}
		if changeActions {
			action, err := r.navigationAction(ctx, actions, pages, resources)
			if err != nil {
				return err
			}
			delete(updated, "Dest")
			delete(updated, "A")
			if action != nil {
				updated["A"] = action
			}
			actionCount++
		}
		result[item.Reference] = updated
		return nil
	})
	if err != nil {
		return nil, err
	}
	if destCount != len(outlineDestinations) || titleCount != len(outlineTitles) || actionCount != len(outlineActions) {
		return nil, fmt.Errorf("PDF outline replacement is not in the outline tree")
	}
	return links, nil
}

// navigationAction 按给定顺序生成导航动作链，空序列不生成动作
// 入参: ctx 取消上下文, actions 动作序列, pages 文档页面引用, resources 动作资源
// 返回: Dictionary 首个动作及后续动作, error 参数或取消错误
func (r *Reader) navigationAction(ctx context.Context, actions []NavigationAction, pages map[Reference]bool, resources *rewriteResources) (Dictionary, error) {
	if len(actions) == 0 {
		return nil, nil
	}
	list := make(Array, 0, len(actions))
	for _, action := range actions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		count := 0
		if action.Destination != nil {
			count++
		}
		if action.External != nil {
			count++
		}
		if action.Attachment != nil {
			count++
		}
		if action.Sound != nil {
			count++
		}
		if action.Movie != nil {
			count++
		}
		if action.Rendition != nil {
			count++
		}
		if action.URI != "" {
			count++
		}
		if count != 1 {
			return nil, fmt.Errorf("invalid PDF navigation action")
		}
		if action.Destination != nil {
			dest, err := r.rewriteDestination(*action.Destination, pages)
			if err != nil {
				return nil, err
			}
			list = append(list, Dictionary{"S": Name("GoTo"), "D": dest})
		} else if action.External != nil {
			external, err := r.rewriteExternalGoTo(ctx, *action.External)
			if err != nil {
				return nil, err
			}
			list = append(list, external)
		} else if action.Attachment != nil {
			if resources == nil {
				return nil, fmt.Errorf("missing PDF action resources")
			}
			file, ok := resources.attachments[action.Attachment.Key]
			if !ok {
				return nil, fmt.Errorf("PDF attachment target not found")
			}
			dict := Dictionary{"S": Name("Launch"), "F": file}
			if action.Attachment.NewWindow != nil {
				dict["NewWindow"] = Boolean(*action.Attachment.NewWindow)
			}
			list = append(list, dict)
		} else if action.Sound != nil {
			if resources == nil {
				return nil, fmt.Errorf("missing PDF action resources")
			}
			ref, ok := resources.sounds[action.Sound]
			if !ok {
				return nil, fmt.Errorf("missing PDF sound resource")
			}
			dict := Dictionary{"S": Name("Sound"), "Sound": ref, "Volume": Real(action.Sound.Volume), "Mix": Boolean(action.Sound.Mix)}
			if action.Sound.Repeat {
				dict["Repeat"] = Boolean(true)
			} else if action.Sound.Synchronous {
				dict["Synchronous"] = Boolean(true)
			}
			list = append(list, dict)
		} else if action.Movie != nil {
			if resources == nil || resources.movies[action.Movie] == nil {
				return nil, fmt.Errorf("missing PDF movie action")
			}
			list = append(list, maps.Clone(resources.movies[action.Movie]))
		} else if action.Rendition != nil {
			if resources == nil || resources.renditions[action.Rendition] == nil {
				return nil, fmt.Errorf("missing PDF rendition action")
			}
			list = append(list, maps.Clone(resources.renditions[action.Rendition]))
		} else {
			uri, err := navigationURI(action.URI)
			if err != nil {
				return nil, err
			}
			list = append(list, Dictionary{"S": Name("URI"), "URI": uri})
		}
	}
	first := list[0].(Dictionary)
	if len(list) > 1 {
		first["Next"] = list[1:]
	}
	return first, nil
}

// rewriteDestination 校验目标页和显示参数，保留空坐标及零缩放的原有语义
// 入参: dest 跳转目标, pages 文档页面引用
// 返回: Array 显式目标, error 页面或参数错误
func (r *Reader) rewriteDestination(dest Destination, pages map[Reference]bool) (Array, error) {
	if !pages[dest.Page] {
		return nil, fmt.Errorf("%w: page is not in the page tree", ErrInvalidDestination)
	}
	return r.rewriteDestinationArray(dest.Page, dest.Mode, dest.Parameters)
}

// rewriteDestinationArray 校验显示参数，分别保留本地页引用和远程页码
// 入参: page 页引用或零基页码, mode 显示模式, values 显示参数
// 返回: Array 显式目标, error 参数错误
func (r *Reader) rewriteDestinationArray(page Object, mode Name, values Array) (Array, error) {
	count, known := destinationParameterCount(mode)
	if !known || len(values) != count {
		return nil, fmt.Errorf("%w: mode or parameter count", ErrInvalidDestination)
	}
	array := append(Array{page, mode}, values...)
	mode, parameters, err := r.destinationParameters(array)
	if err != nil {
		return nil, err
	}
	if mode == "FitR" {
		values := [4]float64{}
		for i, value := range parameters {
			switch number := value.(type) {
			case Integer:
				values[i] = float64(number)
			case Real:
				values[i] = float64(number)
			}
		}
		if values[0] >= values[2] || values[1] >= values[3] {
			return nil, fmt.Errorf("%w: empty rectangle", ErrInvalidDestination)
		}
	}
	return append(Array{page, mode}, parameters...), nil
}

// replaceDestination 更新独立目标或GoTo动作，不修改共享动作及其后续动作
// 入参: dict 已复制的链接或大纲字典, destination 显式目标
// 返回: error 动作解析错误
func (r *Reader) replaceDestination(dict Dictionary, destination Array) error {
	value, err := r.Resolve(dict["A"])
	if err != nil {
		return err
	}
	if action, ok := value.(Dictionary); ok {
		kind, err := r.Resolve(action["S"])
		if err != nil {
			return err
		}
		if kind == Name("GoTo") {
			updated := maps.Clone(action)
			updated["D"] = destination
			dict["A"] = updated
			delete(dict, "Dest")
			return nil
		}
	}
	delete(dict, "A")
	dict["Dest"] = destination
	return nil
}

// renditionActions 校验屏幕归属并写出媒体动作及共享资源
// 入参: ctx 取消上下文, options 替换配置, added 新增屏幕引用, result 已有替换对象
// 返回: map[*RenditionAction]Dictionary 呈现动作, error 目标、媒体或取消错误
func (r *Reader) renditionActions(ctx context.Context, options RewriteOptions, added map[*ScreenAnnotation]Reference, result map[Reference]Object) (map[*RenditionAction]Dictionary, error) {
	prepared := make(map[*RenditionAction]Dictionary)
	refs := make(map[Reference]bool)
	for actions := range options.actionSequences() {
		for _, action := range actions {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			value := action.Rendition
			if value == nil {
				continue
			}
			if value.Operation < 0 || value.Operation > 4 || (value.Operation == 0 || value.Operation == 4) && value.Rendition == nil {
				return nil, fmt.Errorf("invalid rendition operation or missing media")
			}
			if value.Target != nil {
				if value.Annotation != (Reference{}) || added[value.Target] == (Reference{}) {
					return nil, fmt.Errorf("invalid new screen annotation target")
				}
			} else {
				if value.Annotation.Number <= 0 || value.Annotation.Generation < 0 || value.Annotation.Generation > 65535 {
					return nil, fmt.Errorf("invalid screen annotation reference")
				}
				refs[value.Annotation] = false
			}
			prepared[value] = nil
		}
	}
	if len(prepared) == 0 {
		return nil, ctx.Err()
	}
	if len(refs) != 0 {
		if err := r.WalkPages(ctx, func(_ int, page *Page) error {
			value, err := r.Resolve(page.Dictionary["Annots"])
			if err != nil || value == nil {
				return err
			}
			annotations, ok := value.(Array)
			if !ok {
				return fmt.Errorf("invalid PDF page annotations")
			}
			for _, object := range annotations {
				if err := ctx.Err(); err != nil {
					return err
				}
				ref, indirect := object.(Reference)
				if _, selected := refs[ref]; !indirect || !selected {
					continue
				}
				value, err := r.Resolve(ref)
				if err != nil {
					return err
				}
				dict, ok := value.(Dictionary)
				if !ok {
					return fmt.Errorf("invalid screen annotation")
				}
				kind, err := r.Resolve(dict["Subtype"])
				if err != nil {
					return err
				}
				if kind == Name("Screen") && dict["P"] == page.Reference {
					refs[ref] = true
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		for _, found := range refs {
			if !found {
				return nil, fmt.Errorf("rendition target has no matching page ownership")
			}
		}
	}
	number, err := r.maxRewriteObjectID(ctx, result)
	if err != nil {
		return nil, err
	}
	output := renditionOutput{
		reader:           r,
		copy:             rewriteObjectCopy{ctx: ctx, source: r, objects: result, number: &number, copied: make(map[rewriteObjectIdentity]Reference)},
		renditions:       make(map[*Rendition]Reference),
		clips:            make(map[*MediaClip]Reference),
		files:            make(map[*FileSpecification]Reference),
		activeRenditions: make(map[*Rendition]bool),
		activeClips:      make(map[*MediaClip]bool),
	}
	for actions := range options.actionSequences() {
		for _, action := range actions {
			value := action.Rendition
			if value == nil || prepared[value] != nil {
				continue
			}
			target := value.Annotation
			if value.Target != nil {
				target = added[value.Target]
			}
			dict := Dictionary{"S": Name("Rendition"), "OP": Integer(value.Operation), "AN": target}
			if value.Rendition != nil {
				ref, err := output.rendition(value.Rendition)
				if err != nil {
					return nil, err
				}
				dict["R"] = ref
			}
			prepared[value] = dict
		}
	}
	view := r.rewriteReader(result)
	validation := mediaReader{Reader: view, renditions: make(map[uintptr]mediaReadEntry[Rendition]), clips: make(map[uintptr]mediaReadEntry[MediaClip])}
	renditionRefs := slices.Collect(maps.Values(output.renditions))
	slices.SortFunc(renditionRefs, compareReference)
	for _, ref := range renditionRefs {
		if _, err := validation.readRendition(ctx, ref); err != nil {
			return nil, err
		}
	}
	return prepared, ctx.Err()
}

// rendition 写出媒体呈现或有序选择器，保持候选顺序和约束
// 入参: media 呈现数据
// 返回: Reference 呈现引用, error 类型、循环或资源错误
func (w *renditionOutput) rendition(media *Rendition) (Reference, error) {
	if err := w.copy.ctx.Err(); err != nil {
		return Reference{}, err
	}
	if media == nil || w.activeRenditions[media] {
		return Reference{}, fmt.Errorf("missing or recursively nested rendition")
	}
	if ref, ok := w.renditions[media]; ok {
		return ref, nil
	}
	w.activeRenditions[media] = true
	defer delete(w.activeRenditions, media)
	dict, err := w.header("Rendition", media.Subtype, media.Name, map[Name]Dictionary{"MH": media.MustHonor, "BE": media.BestEffort})
	if err != nil {
		return Reference{}, err
	}
	switch media.Subtype {
	case "MR":
		if len(media.Alternatives) != 0 {
			return Reference{}, fmt.Errorf("media rendition has selector alternatives")
		}
		if media.Clip != nil {
			dict["C"], err = w.clip(media.Clip)
			if err != nil {
				return Reference{}, err
			}
		}
		for _, item := range []struct {
			key   Name
			value Dictionary
		}{{"P", media.Play}, {"SP", media.Screen}} {
			if item.value != nil {
				dict[item.key], err = w.copy.copy(item.value)
				if err != nil {
					return Reference{}, err
				}
			}
		}
	case "SR":
		if media.Clip != nil || media.Play != nil || media.Screen != nil {
			return Reference{}, fmt.Errorf("selector rendition has media parameters")
		}
		array := make(Array, 0, len(media.Alternatives))
		for _, child := range media.Alternatives {
			ref, err := w.rendition(child)
			if err != nil {
				return Reference{}, err
			}
			array = append(array, ref)
		}
		dict["R"] = array
	default:
		return Reference{}, &UnsupportedError{Feature: "rendition subtype " + string(media.Subtype)}
	}
	ref, err := appendRewriteObject(w.copy.objects, w.copy.number, dict)
	if err == nil {
		w.renditions[media] = ref
	}
	return ref, err
}

// clip 写出文件、表单或嵌套片段，不展开共享媒体数据
// 入参: clip 片段数据
// 返回: Reference 片段引用, error 类型、循环或资源错误
func (w *renditionOutput) clip(clip *MediaClip) (Reference, error) {
	if err := w.copy.ctx.Err(); err != nil {
		return Reference{}, err
	}
	if clip == nil || w.activeClips[clip] {
		return Reference{}, fmt.Errorf("missing or recursively nested media clip")
	}
	if ref, ok := w.clips[clip]; ok {
		return ref, nil
	}
	w.activeClips[clip] = true
	defer delete(w.activeClips, clip)
	dict, err := w.header("MediaClip", clip.Subtype, clip.Name, map[Name]Dictionary{"MH": clip.MustHonor, "BE": clip.BestEffort})
	if err != nil {
		return Reference{}, err
	}
	switch clip.Subtype {
	case "MCS":
		if clip.File != nil || clip.Form != nil || clip.ContentType != "" || clip.Permissions != nil || clip.Players != nil {
			return Reference{}, fmt.Errorf("media clip section has data parameters")
		}
		dict["D"], err = w.clip(clip.Section)
		if err != nil {
			return Reference{}, err
		}
	case "MCD":
		if clip.Section != nil || (clip.File == nil) == (clip.Form == nil) {
			return Reference{}, fmt.Errorf("invalid media clip data source")
		}
		if clip.File != nil {
			ref, exists := w.files[clip.File]
			if !exists {
				ref, err = rewriteFile(w.copy.ctx, w.reader, *clip.File, w.copy.objects, w.copy.number)
				if err != nil {
					return Reference{}, err
				}
				w.files[clip.File] = ref
			}
			dict["D"] = ref
			if clip.ContentType != "" {
				dict["CT"] = String(clip.ContentType)
			}
		} else {
			if clip.ContentType != "" {
				return Reference{}, fmt.Errorf("form media clip has a content type")
			}
			if err := w.reader.validateMediaForm(clip.Form); err != nil {
				return Reference{}, err
			}
			dict["D"], err = w.copy.copy(clip.Form)
			if err != nil {
				return Reference{}, err
			}
		}
		for _, item := range []struct {
			key   Name
			value Dictionary
		}{{"P", clip.Permissions}, {"PL", clip.Players}} {
			if item.value != nil {
				dict[item.key], err = w.copy.copy(item.value)
				if err != nil {
					return Reference{}, err
				}
			}
		}
	default:
		return Reference{}, &UnsupportedError{Feature: "media clip subtype " + string(clip.Subtype)}
	}
	ref, err := appendRewriteObject(w.copy.objects, w.copy.number, dict)
	if err == nil {
		w.clips[clip] = ref
	}
	return ref, err
}

// header 生成媒体类型、名称和独立参数字典，不复制来源描述中的未知结构字段
// 入参: kind 对象类型, subtype 子类型, name UTF-8名称, parameters 约束字典
// 返回: Dictionary 输出字典, error 编码、引用或取消错误
func (w *renditionOutput) header(kind, subtype Name, name string, parameters map[Name]Dictionary) (Dictionary, error) {
	dict := Dictionary{"Type": kind, "S": subtype}
	if name != "" {
		text, err := EncodeTextString(name)
		if err != nil {
			return nil, err
		}
		dict["N"] = text
	}
	for _, key := range slices.Sorted(maps.Keys(parameters)) {
		if value := parameters[key]; value != nil {
			copy, err := w.copy.copy(value)
			if err != nil {
				return nil, err
			}
			dict[key] = copy
		}
	}
	return dict, w.copy.ctx.Err()
}

// screenAnnotationReplacements 追加屏幕注解并记录页面归属，不改变原注解顺序
// 入参: ctx 取消上下文, additions 页面及新增注解, result 已有替换对象
// 返回: map[*ScreenAnnotation]Reference 新增注解引用, error 页面、外观或取消错误
func (r *Reader) screenAnnotationReplacements(ctx context.Context, additions map[Reference][]*ScreenAnnotation, result map[Reference]Object) (map[*ScreenAnnotation]Reference, error) {
	if len(additions) == 0 {
		return nil, nil
	}
	number, err := r.maxRewriteObjectID(ctx, result)
	if err != nil {
		return nil, err
	}
	refs := make(map[*ScreenAnnotation]Reference)
	visited := make(map[Reference]bool)
	copier := rewriteObjectCopy{ctx: ctx, source: r, objects: result, number: &number, copied: make(map[rewriteObjectIdentity]Reference)}
	empty := &Stream{Dictionary: Dictionary{"Type": Name("XObject"), "Subtype": Name("Form"), "BBox": Array{Integer(0), Integer(0), Integer(1), Integer(1)}}}
	err = r.WalkPages(ctx, func(_ int, source *Page) error {
		annotations, exists := additions[source.Reference]
		if !exists {
			return nil
		}
		visited[source.Reference] = true
		if len(annotations) == 0 {
			return nil
		}
		page, err := r.rewriteDictionary(source.Reference, result)
		if err != nil {
			return err
		}
		value, err := r.Resolve(page["Annots"])
		if err != nil {
			return err
		}
		var array Array
		if value != nil {
			var ok bool
			array, ok = value.(Array)
			if !ok {
				return fmt.Errorf("invalid PDF page annotations")
			}
			array = slices.Clone(array)
		}
		for _, annotation := range annotations {
			if err := ctx.Err(); err != nil {
				return err
			}
			if annotation == nil || refs[annotation] != (Reference{}) {
				return fmt.Errorf("missing or repeated screen annotation")
			}
			box := annotation.Rect
			for _, value := range []float64{box.XMin, box.YMin, box.XMax, box.YMax} {
				if math.IsNaN(value) || math.IsInf(value, 0) {
					return fmt.Errorf("invalid screen annotation rectangle")
				}
			}
			if box.XMin > box.XMax || box.YMin > box.YMax {
				return fmt.Errorf("inverted screen annotation rectangle")
			}
			title, err := EncodeTextString(annotation.Title)
			if err != nil {
				return err
			}
			appearance := annotation.Appearance
			if appearance == nil {
				appearance = empty
			}
			if err := r.validateMediaForm(appearance); err != nil {
				return err
			}
			form, err := copier.copy(appearance)
			if err != nil {
				return err
			}
			dict := Dictionary{"Type": Name("Annot"), "Subtype": Name("Screen"), "P": source.Reference, "Rect": Array{Real(box.XMin), Real(box.YMin), Real(box.XMax), Real(box.YMax)}, "T": title, "AP": Dictionary{"N": form}}
			if annotation.Hidden {
				dict["F"] = Integer(2)
			}
			ref, err := appendRewriteObject(result, &number, dict)
			if err != nil {
				return err
			}
			refs[annotation] = ref
			array = append(array, ref)
		}
		page["Annots"] = array
		result[source.Reference] = page
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(visited) != len(additions) {
		return nil, fmt.Errorf("screen annotation page is not in the page tree")
	}
	return refs, ctx.Err()
}

// validateMediaForm 校验媒体表单的类型和边界，不解码内容流
// 入参: form 表单流
// 返回: error 类型、边界或引用错误
func (r *Reader) validateMediaForm(form *Stream) error {
	if form == nil {
		return fmt.Errorf("missing media form")
	}
	source := r
	if !r.ownsObject(form.reader, form.cache) {
		source = form.reader
	}
	kind, err := source.Resolve(form.Dictionary["Subtype"])
	if err != nil {
		return err
	}
	if kind != Name("Form") {
		return fmt.Errorf("invalid media form subtype")
	}
	value, err := source.Resolve(form.Dictionary["Type"])
	if err != nil {
		return err
	}
	if value != nil && value != Name("XObject") {
		return fmt.Errorf("invalid media form type")
	}
	_, err = source.rectangle(form.Dictionary["BBox"])
	return err
}

// screenAnnotationActions 在目标引用确定后绑定屏幕注解的点击动作
// 入参: ctx 取消上下文, options 替换配置, added 新增注解, result 已有替换对象, resources 动作资源
// 返回: error 动作、目标或取消错误
func (r *Reader) screenAnnotationActions(ctx context.Context, options RewriteOptions, added map[*ScreenAnnotation]Reference, result map[Reference]Object, resources *rewriteResources) error {
	if len(added) == 0 {
		return nil
	}
	pages := make(map[Reference]bool)
	if err := r.WalkPages(ctx, func(_ int, page *Page) error {
		pages[page.Reference] = true
		return nil
	}); err != nil {
		return err
	}
	for _, annotations := range options.ScreenAnnotations {
		for _, annotation := range annotations {
			action, err := r.navigationAction(ctx, annotation.Actions, pages, resources)
			if err != nil {
				return err
			}
			if action != nil {
				result[added[annotation]].(Dictionary)["A"] = action
			}
		}
	}
	return ctx.Err()
}

// soundReplacements 为动作中的音频分配输出资源，同一动作实例只写一次
// 入参: ctx 取消上下文, options 替换配置, result 已有替换对象
// 返回: map[*SoundAction]Reference 音频引用, error 参数、复制或取消错误
func (r *Reader) soundReplacements(ctx context.Context, options RewriteOptions, result map[Reference]Object) (map[*SoundAction]Reference, error) {
	var sounds map[*SoundAction]Reference
	var streams map[Sound]Reference
	number := int64(0)
	for actions := range options.actionSequences() {
		for _, action := range actions {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if action.Sound == nil {
				continue
			}
			if _, exists := sounds[action.Sound]; exists {
				continue
			}
			if sounds == nil {
				sounds = make(map[*SoundAction]Reference)
				streams = make(map[Sound]Reference)
				var err error
				number, err = r.maxRewriteObjectID(ctx, result)
				if err != nil {
					return nil, err
				}
			}
			volume := action.Sound.Volume
			if math.IsNaN(volume) || math.IsInf(volume, 0) || volume < -1 || volume > 1 {
				return nil, fmt.Errorf("invalid sound action volume")
			}
			if ref, exists := streams[action.Sound.Sound]; exists {
				sounds[action.Sound] = ref
				continue
			}
			ref, err := appendRewriteObject(result, &number, nil)
			if err != nil {
				return nil, err
			}
			stream, err := rewriteSound(ctx, r, action.Sound.Sound, result, &number, ref)
			if err != nil {
				return nil, err
			}
			result[ref] = stream
			sounds[action.Sound] = ref
			streams[action.Sound.Sound] = ref
		}
	}
	return sounds, ctx.Err()
}
