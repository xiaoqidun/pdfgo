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
	"maps"
	"math"
	"os"
	"reflect"
)

// maxActionWalkSteps 限制WalkActions单次遍历最大访问步数，防止有向无环图引起指数级展开
const maxActionWalkSteps = 65536

// ErrInvalidAction 表示已识别的动作结构或参数错误，不包含资源读取和取消错误
var ErrInvalidAction = errors.New("invalid action")

// ActionInfo 保存动作类型和原始属性，不执行脚本、启动程序或访问网络
type ActionInfo struct {
	Type       Name
	Dictionary Dictionary
}

// actionFrame 保存动作链遍历位置，退出标记用于识别循环而非重复引用
type actionFrame struct {
	object   Object
	leave    uintptr
	leaveRef Reference
}

// ActionTarget 保存注解或字段的间接引用或完整字段名称，两者仅有一个有效
type ActionTarget struct {
	Reference Reference
	Name      string
}

// ResetFormAction 保存表单重置范围，不修改字段值
// AllFields表示Fields缺省，此时忽略Exclude；空数组与缺省范围不同
type ResetFormAction struct {
	Fields    []ActionTarget
	AllFields bool
	Exclude   bool
}

// ImportDataAction 保存FDF导入目标，不读取文件或修改表单
type ImportDataAction struct {
	File FileSpecification
}

// HideAction 保存注解或表单字段的显示动作，不改变可见性
type HideAction struct {
	Targets []ActionTarget
	Hide    bool
}

// RemoteDestination 保存目标文档中的零基页码或原始命名目标，不引用源文档页面
// Named仅为Name或String，非空时不使用Page、Mode和Parameters
type RemoteDestination struct {
	Named      Object
	Page       int64
	Mode       Name
	Parameters Array
}

// EmbeddedTarget 保存嵌入目标路径的一步，Relation为P或C
// Name为名称树原始键；Page为零基页码或命名目标字节串；Annotation为零基索引或文本名称
type EmbeddedTarget struct {
	Relation   Name
	Name       *String
	Page       Object
	Annotation Object
}

// ExternalGoToAction 保存GoToR或GoToE目标，不执行跳转或读取目标文件
// GoToE的File相对于源文档根文件，Target按顺序遍历；NewWindow为空时沿用阅读器偏好
type ExternalGoToAction struct {
	Type        Name
	File        *FileSpecification
	Destination RemoteDestination
	Target      []EmbeddedTarget
	NewWindow   *bool
}

// WindowsLaunchParameters 保存Windows启动参数，路径和参数保留原始字节
// Operation缺省为open，Parameters为空不代表允许执行应用程序
type WindowsLaunchParameters struct {
	File       String
	Directory  String
	Operation  string
	Parameters String
}

// LaunchAction 保存文件启动动作，不执行应用程序、打印或访问外部文件
// File为跨平台后备目标，平台参数优先；Mac和Unix保留标准未定义的只读原始值
// NewWindow为空时使用阅读器偏好，仅对PDF目标文档有效
type LaunchAction struct {
	File      *FileSpecification
	Windows   *WindowsLaunchParameters
	Mac, Unix Object
	NewWindow *bool
}

// MovieTime 保存非负视频时间，Scale为0表示使用媒体自身的时间单位
type MovieTime struct {
	Value int64
	Scale int64
}

// MovieActivation 保存视频播放参数，不播放媒体或读取外部文件
// Start为空表示从头播放，Duration为空表示播放至结尾，FloatingScale为空表示嵌入显示
type MovieActivation struct {
	Start, Duration           *MovieTime
	Rate, Volume              float64
	ShowControls, Synchronous bool
	Mode                      Name
	FloatingScale             *[2]int64
	FloatingPosition          [2]float64
}

// MovieAction 保存视频目标和播放操作，Activation中的显式值覆盖目标注解的参数
// Annotation和Title指定原有目标，Target用于写入时引用本次新增的视频注解，不可同时指定
// 未声明参数需由调用方结合目标注解解析
type MovieAction struct {
	Annotation Reference
	Target     *MovieAnnotation
	Title      string
	Operation  Name
	Activation Dictionary
}

// JavaScriptAction 保存脚本文字，不解释或执行JavaScript
type JavaScriptAction struct {
	Script string
}

// SoundAction 保存音频及有效播放参数，不解码采样或执行播放
// Volume取值范围[-1,1]，Repeat为true时忽略Synchronous
type SoundAction struct {
	Sound       Sound
	Volume      float64
	Synchronous bool
	Repeat      bool
	Mix         bool
}

// ActionTrigger 保存附加动作的事件、间接引用和只读字典，不执行动作或展开Next链
type ActionTrigger struct {
	Event     Name
	Reference Reference
	Action    Dictionary
}

// OpenAction 区分文档初始目标与打开动作，均为空时使用阅读器默认视图
type OpenAction struct {
	Destination *Destination
	Reference   Reference
	Action      Dictionary
}

// wrapActionError 将动作解析期产生的结构或参数错误统一包装为ErrInvalidAction，保留读取、认证、超限、取消、关闭及未支持错误
// 入参: err 原始错误
// 返回: error 包装后的错误
func wrapActionError(err error) error {
	if err == nil || errors.Is(err, ErrInvalidAction) || isFatalReaderError(err) {
		return err
	}
	var unsupported *UnsupportedError
	if errors.As(err, &unsupported) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrInvalidAction, err)
}

// WalkActions 按动作及Next顺序遍历动作链，允许不同分支共享动作并限制访问步数
// 入参: ctx 取消上下文, object 起始动作, visit 动作访问器
// 返回: error 类型、循环引用、步数超限或访问器错误
func (r *Reader) WalkActions(ctx context.Context, object Object, visit func(ActionInfo) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid action context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing action visitor")
	}
	resolved, err := r.Resolve(object)
	if err != nil {
		return err
	}
	if resolved == nil {
		return ctx.Err()
	}
	stack := []actionFrame{{object: object}}
	active := map[uintptr]bool{}
	activeRefs := map[Reference]bool{}
	type normalizedAction struct {
		source Dictionary
		dict   Dictionary
	}
	var normalized map[uintptr]normalizedAction
	steps := 0
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		frame := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if frame.leave != 0 || frame.leaveRef != (Reference{}) {
			if frame.leave != 0 {
				delete(active, frame.leave)
			}
			if frame.leaveRef != (Reference{}) {
				delete(activeRefs, frame.leaveRef)
			}
			continue
		}
		steps++
		if steps > maxActionWalkSteps {
			return fmt.Errorf("%w: action chain limit exceeded", ErrInvalidAction)
		}
		ref, err := r.resolveIndirectReference(frame.object)
		if err != nil {
			return wrapActionError(err)
		}
		isRef := ref != (Reference{})
		if isRef && activeRefs[ref] {
			return fmt.Errorf("%w: cyclic action chain", ErrInvalidAction)
		}
		value, err := r.Resolve(frame.object)
		if err != nil {
			return err
		}
		dict, ok := value.(Dictionary)
		if !ok || dict == nil {
			return fmt.Errorf("%w: invalid action dictionary", ErrInvalidAction)
		}
		id := reflect.ValueOf(dict).Pointer()
		if active[id] {
			return fmt.Errorf("%w: cyclic action chain", ErrInvalidAction)
		}
		dictType, err := r.Resolve(dict["Type"])
		if err != nil {
			return err
		}
		if dictType != nil && dictType != Name("Action") {
			return fmt.Errorf("%w: dictionary type", ErrInvalidAction)
		}
		kind, err := r.Resolve(dict["S"])
		if err != nil {
			return err
		}
		name, ok := kind.(Name)
		if !ok || name == "" {
			return fmt.Errorf("%w: invalid action type", ErrInvalidAction)
		}
		infoDict := dict
		if dict["S"] != name {
			if cached, exists := normalized[id]; exists {
				infoDict = cached.dict
			} else {
				infoDict = maps.Clone(dict)
				infoDict["S"] = name
				if normalized == nil {
					normalized = make(map[uintptr]normalizedAction)
				}
				normalized[id] = normalizedAction{source: dict, dict: infoDict}
			}
		}
		if err := visit(ActionInfo{Type: name, Dictionary: infoDict}); err != nil {
			return err
		}
		next, err := r.Resolve(dict["Next"])
		if err != nil {
			return err
		}
		if next == nil {
			continue
		}
		active[id] = true
		var leaveRef Reference
		if isRef {
			activeRefs[ref] = true
			leaveRef = ref
		}
		stack = append(stack, actionFrame{object: dict, leave: id, leaveRef: leaveRef})
		if list, ok := next.(Array); ok {
			if len(stack)+len(list) > maxActionWalkSteps*2 {
				return fmt.Errorf("%w: action chain limit exceeded", ErrInvalidAction)
			}
			for i := len(list) - 1; i >= 0; i-- {
				stack = append(stack, actionFrame{object: list[i]})
			}
		} else {
			stack = append(stack, actionFrame{object: dict["Next"]})
		}
	}
	return nil
}

// actionDictionary 读取指定标准动作的字典，不执行动作或访问外部资源
// 入参: ctx 取消上下文, object 动作字典或引用, kind 动作类型
// 返回: Dictionary 只读原始字典, error 类型、引用或取消错误
func (r *Reader) actionDictionary(ctx context.Context, object Object, kind Name) (Dictionary, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid action context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	value, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	dict, ok := value.(Dictionary)
	if !ok || dict == nil {
		return nil, fmt.Errorf("%w: %s dictionary", ErrInvalidAction, kind)
	}
	value, err = r.Resolve(dict["S"])
	if err != nil {
		return nil, err
	}
	if value != kind {
		return nil, fmt.Errorf("%w: %s type", ErrInvalidAction, kind)
	}
	value, err = r.Resolve(dict["Type"])
	if err != nil {
		return nil, err
	}
	if value != nil && value != Name("Action") {
		return nil, fmt.Errorf("%w: dictionary type", ErrInvalidAction)
	}
	return dict, ctx.Err()
}

// ReadResetFormAction 按PDF标准表238和表239解析重置范围及排除标志
// 入参: ctx 取消上下文, object 动作字典或引用
// 返回: ResetFormAction 重置范围, error 字段、标志、引用、超限或取消错误
func (r *Reader) ReadResetFormAction(ctx context.Context, object Object) (ResetFormAction, error) {
	var result ResetFormAction
	dict, err := r.actionDictionary(ctx, object, "ResetForm")
	if err != nil {
		return result, err
	}
	value, err := r.Resolve(dict["Flags"])
	if err != nil {
		return result, err
	}
	if value != nil {
		flags, ok := value.(Integer)
		if !ok || flags < 0 || flags&^1 != 0 {
			return result, fmt.Errorf("%w: invalid reset-form flags", ErrInvalidAction)
		}
		result.Exclude = flags&1 != 0
	}
	value, err = r.Resolve(dict["Fields"])
	if err != nil {
		return result, err
	}
	if value == nil {
		result.AllFields = true
		return result, ctx.Err()
	}
	array, ok := value.(Array)
	if !ok {
		return result, fmt.Errorf("%w: invalid reset-form fields", ErrInvalidAction)
	}
	result.Fields, err = r.actionTargets(ctx, array, false)
	return result, err
}

// ReadImportDataAction 按PDF标准表240解析FDF文件说明，不访问外部文件
// 入参: ctx 取消上下文, object 动作字典或引用
// 返回: ImportDataAction 文件信息, error 字典、文件说明或取消错误
func (r *Reader) ReadImportDataAction(ctx context.Context, object Object) (ImportDataAction, error) {
	var result ImportDataAction
	dict, err := r.actionDictionary(ctx, object, "ImportData")
	if err != nil {
		return result, err
	}
	result.File, err = r.ReadFileSpecification(dict["F"])
	if err != nil {
		return result, wrapActionError(err)
	}
	return result, ctx.Err()
}

// ReadHideAction 按PDF标准表210解析注解及字段的隐藏或显示目标
// 入参: ctx 取消上下文, object 动作字典或引用
// 返回: HideAction 目标和可见性操作, error 目标、标志、超限或取消错误
func (r *Reader) ReadHideAction(ctx context.Context, object Object) (HideAction, error) {
	result := HideAction{Hide: true}
	dict, err := r.actionDictionary(ctx, object, "Hide")
	if err != nil {
		return result, err
	}
	value, err := r.Resolve(dict["H"])
	if err != nil {
		return result, err
	}
	if value != nil {
		flag, ok := value.(Boolean)
		if !ok {
			return result, fmt.Errorf("%w: invalid hide action flag", ErrInvalidAction)
		}
		result.Hide = bool(flag)
	}
	value, err = r.Resolve(dict["T"])
	if err != nil {
		return result, err
	}
	targets, ok := value.(Array)
	if !ok {
		targets = Array{dict["T"]}
	}
	result.Targets, err = r.actionTargets(ctx, targets, true)
	return result, err
}

// actionTargets 读取动作目标，区分字段引用与注解引用，不修改源字典
// 入参: ctx 取消上下文, objects 混合目标数组, annotations 是否限定注解引用
// 返回: []ActionTarget 引用和字段名称, error 结构、文字、超限或取消错误
func (r *Reader) actionTargets(ctx context.Context, objects Array, annotations bool) ([]ActionTarget, error) {
	budget := newTextStringBudget(r)
	result := make([]ActionTarget, 0, len(objects))
	for _, object := range objects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ref, value, err := r.resolveIndirect(object)
		if err != nil {
			return nil, err
		}
		if text, ok := value.(String); ok {
			name, err := budget.decodeString(ref, text, "action target")
			if err != nil {
				return nil, wrapActionError(err)
			}
			result = append(result, ActionTarget{Name: name})
			continue
		}
		dict, valid := value.(Dictionary)
		if ref.Number <= 0 || !valid || dict == nil {
			return nil, fmt.Errorf("%w: invalid action target", ErrInvalidAction)
		}
		if annotations {
			subtype, err := r.Resolve(dict["Subtype"])
			if err != nil {
				return nil, err
			}
			if name, ok := subtype.(Name); !ok || name == "" {
				return nil, fmt.Errorf("%w: invalid hide annotation target", ErrInvalidAction)
			}
		}
		result = append(result, ActionTarget{Reference: ref})
	}
	return result, ctx.Err()
}

// ReadExternalGoToAction 解析单个跨文件或嵌入文件跳转，检测目标路径循环
// 入参: ctx 取消上下文, object 动作字典或间接引用
// 返回: ExternalGoToAction 目标信息, error 类型、必填项目、路径、超限或取消错误
func (r *Reader) ReadExternalGoToAction(ctx context.Context, object Object) (ExternalGoToAction, error) {
	if r == nil || ctx == nil {
		return ExternalGoToAction{}, fmt.Errorf("invalid action context")
	}
	if err := ctx.Err(); err != nil {
		return ExternalGoToAction{}, err
	}
	if r.isClosed() {
		return ExternalGoToAction{}, os.ErrClosed
	}
	value, err := r.Resolve(object)
	if err != nil {
		return ExternalGoToAction{}, err
	}
	dict, ok := value.(Dictionary)
	if !ok || dict == nil {
		return ExternalGoToAction{}, fmt.Errorf("%w: invalid external go-to action", ErrInvalidAction)
	}
	dictType, err := r.Resolve(dict["Type"])
	if err != nil {
		return ExternalGoToAction{}, err
	}
	if dictType != nil && dictType != Name("Action") {
		return ExternalGoToAction{}, fmt.Errorf("%w: dictionary type", ErrInvalidAction)
	}
	value, err = r.Resolve(dict["S"])
	if err != nil {
		return ExternalGoToAction{}, err
	}
	kind, ok := value.(Name)
	if !ok || kind != "GoToR" && kind != "GoToE" {
		return ExternalGoToAction{}, fmt.Errorf("%w: invalid external go-to action type", ErrInvalidAction)
	}
	result := ExternalGoToAction{Type: kind}
	value, err = r.Resolve(dict["F"])
	if err != nil {
		return result, err
	}
	if value != nil {
		file, err := r.ReadFileSpecification(value)
		if err != nil {
			return result, wrapActionError(err)
		}
		if file.Embedded != nil {
			return result, fmt.Errorf("%w: external go-to root file is embedded", ErrInvalidAction)
		}
		result.File = &file
	} else if kind == "GoToR" {
		return result, fmt.Errorf("%w: missing remote go-to file", ErrInvalidAction)
	}
	result.Destination, err = r.ReadRemoteDestination(dict["D"])
	if err != nil {
		return result, wrapActionError(err)
	}
	value, err = r.Resolve(dict["NewWindow"])
	if err != nil {
		return result, err
	}
	if value != nil {
		window, ok := value.(Boolean)
		if !ok {
			return result, fmt.Errorf("%w: invalid external go-to window flag", ErrInvalidAction)
		}
		flag := bool(window)
		result.NewWindow = &flag
	}
	if kind == "GoToR" {
		return result, ctx.Err()
	}
	rawTarget := dict["T"]
	value, err = r.Resolve(rawTarget)
	if err != nil {
		return result, err
	}
	if value == nil && result.File == nil {
		return result, fmt.Errorf("%w: missing embedded go-to target", ErrInvalidAction)
	}
	seen := map[uintptr]bool{}
	seenRefs := map[Reference]bool{}
	budget := newTextStringBudget(r)
	rawCache := map[Reference][]byte{}
	for value != nil {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if len(result.Target) >= maxActionWalkSteps {
			return result, fmt.Errorf("%w: embedded target path limit exceeded", ErrInvalidAction)
		}
		if ref, ok := rawTarget.(Reference); ok {
			if seenRefs[ref] {
				return result, fmt.Errorf("%w: cyclic embedded target path", ErrInvalidAction)
			}
			seenRefs[ref] = true
		}
		dict, ok := value.(Dictionary)
		if !ok || dict == nil {
			return result, fmt.Errorf("%w: invalid embedded target dictionary", ErrInvalidAction)
		}
		id := reflect.ValueOf(dict).Pointer()
		if seen[id] {
			return result, fmt.Errorf("%w: cyclic embedded target path", ErrInvalidAction)
		}
		seen[id] = true
		target, err := r.readEmbeddedTargetContext(ctx, dict, &budget, rawCache)
		if err != nil {
			return result, wrapActionError(err)
		}
		result.Target = append(result.Target, target)
		rawTarget = dict["T"]
		value, err = r.Resolve(rawTarget)
		if err != nil {
			return result, err
		}
	}
	return result, ctx.Err()
}

// ReadRemoteDestination 读取远程目标，不查找源文档名称树，不解释页对象引用
// 入参: object 名称、字节串或显式目标数组
// 返回: RemoteDestination 目标信息, error 页码、模式或参数错误
func (r *Reader) ReadRemoteDestination(object Object) (RemoteDestination, error) {
	value, err := r.Resolve(object)
	if err != nil {
		return RemoteDestination{}, err
	}
	switch encoded := value.(type) {
	case String:
		return RemoteDestination{Named: String(bytes.Clone(encoded))}, nil
	case Name:
		return RemoteDestination{Named: value}, nil
	}
	array, ok := value.(Array)
	if !ok || len(array) < 2 {
		return RemoteDestination{}, fmt.Errorf("invalid remote destination")
	}
	value, err = r.Resolve(array[0])
	if err != nil {
		return RemoteDestination{}, err
	}
	page, ok := value.(Integer)
	if !ok || page < 0 {
		return RemoteDestination{}, fmt.Errorf("invalid remote destination page")
	}
	mode, parameters, err := r.destinationParameters(array)
	if err != nil {
		return RemoteDestination{}, err
	}
	return RemoteDestination{Page: int64(page), Mode: mode, Parameters: parameters}, nil
}

// ResolveRemoteDestination 在目标阅读器中解析远程目标并检查页面归属
// 入参: ctx 取消上下文, remote 已解析的远程目标
// 返回: Destination 当前文档目标, error 命名目标、越界或页面树错误
func (r *Reader) ResolveRemoteDestination(ctx context.Context, remote RemoteDestination) (Destination, error) {
	if r == nil || ctx == nil {
		return Destination{}, fmt.Errorf("invalid destination context")
	}
	if err := ctx.Err(); err != nil {
		return Destination{}, err
	}
	if r.isClosed() {
		return Destination{}, os.ErrClosed
	}
	var destination Destination
	if remote.Named != nil {
		switch remote.Named.(type) {
		case Name, String:
		default:
			return destination, fmt.Errorf("invalid named remote destination")
		}
		var err error
		destination, err = r.ReadDestination(ctx, remote.Named)
		if err != nil {
			return destination, err
		}
	} else {
		array := append(Array{Integer(remote.Page), remote.Mode}, remote.Parameters...)
		parsed, err := r.ReadRemoteDestination(array)
		if err != nil {
			return destination, err
		}
		destination.Mode, destination.Parameters = parsed.Mode, parsed.Parameters
	}
	found := false
	err := r.WalkPages(ctx, func(index int, page *Page) error {
		if remote.Named != nil {
			found = found || page.Reference == destination.Page
		} else if int64(index) == remote.Page {
			destination.Page, found = page.Reference, true
		}
		return nil
	})
	if err != nil {
		return Destination{}, err
	}
	if !found {
		return Destination{}, fmt.Errorf("%w: remote page", ErrDestinationNotFound)
	}
	return destination, nil
}

// ReadEmbeddedTargetFile 定位当前文档中的子文件，不解码内容，不推测父文档
// 入参: ctx 取消上下文, target 子文件路径的一步
// 返回: FileSpecification 内嵌文件说明, error 路径、目标缺失、结构、超限或取消错误
func (r *Reader) ReadEmbeddedTargetFile(ctx context.Context, target EmbeddedTarget) (FileSpecification, error) {
	if ctx == nil {
		return FileSpecification{}, fmt.Errorf("invalid embedded target context")
	}
	if err := ctx.Err(); err != nil {
		return FileSpecification{}, err
	}
	dict := Dictionary{"R": target.Relation, "P": target.Page, "A": target.Annotation}
	if target.Name != nil {
		dict["N"] = *target.Name
	}
	budget := newTextStringBudget(r)
	target, err := r.readEmbeddedTargetContext(ctx, dict, &budget, nil)
	if err != nil {
		return FileSpecification{}, err
	}
	if target.Relation != "C" {
		return FileSpecification{}, &UnsupportedError{Feature: "parent embedded document lookup without container context"}
	}
	var object Object
	found := false
	if target.Name != nil {
		catalog, err := r.catalogDictionary()
		if err != nil {
			return FileSpecification{}, err
		}
		value, err := r.Resolve(catalog["Names"])
		if err != nil {
			return FileSpecification{}, err
		}
		if value != nil {
			names, ok := value.(Dictionary)
			if !ok {
				return FileSpecification{}, fmt.Errorf("invalid names dictionary")
			}
			err = r.WalkNameTree(ctx, names["EmbeddedFiles"], func(name string, value Object) error {
				if name == string(*target.Name) {
					object = value
					found = true
				}
				return nil
			})
			if err != nil {
				return FileSpecification{}, err
			}
		}
	} else {
		object, err = r.embeddedTargetAnnotation(ctx, target)
		if err != nil {
			return FileSpecification{}, err
		}
		found = true
	}
	if !found {
		return FileSpecification{}, fmt.Errorf("%w: embedded file", ErrDestinationNotFound)
	}
	file, err := r.ReadFileSpecification(object)
	if err != nil {
		return file, err
	}
	if file.Embedded == nil {
		return file, fmt.Errorf("embedded target has no embedded file stream")
	}
	return file, ctx.Err()
}

// readEmbeddedTargetContext 在取消上下文与文本预算内检查单步路径字段，复用共享间接字节串
// 入参: ctx 取消上下文, dict 目标字典, budget 文本解码预算, rawCache 原始字节串缓存
// 返回: EmbeddedTarget 路径一步, error 字段类型、组合、超限或取消错误
func (r *Reader) readEmbeddedTargetContext(ctx context.Context, dict Dictionary, budget *textStringBudget, rawCache map[Reference][]byte) (EmbeddedTarget, error) {
	var refs [4]Reference
	var values [4]Object
	for index, key := range []Name{"R", "N", "P", "A"} {
		if err := ctx.Err(); err != nil {
			return EmbeddedTarget{}, err
		}
		var err error
		refs[index], values[index], err = r.resolveIndirect(dict[key])
		if err != nil {
			return EmbeddedTarget{}, err
		}
	}
	relation, ok := values[0].(Name)
	if !ok || relation != "P" && relation != "C" {
		return EmbeddedTarget{}, fmt.Errorf("invalid embedded target relationship")
	}
	result := EmbeddedTarget{Relation: relation}
	if relation == "P" {
		if values[1] != nil || values[2] != nil || values[3] != nil {
			return result, fmt.Errorf("parent embedded target contains child selectors")
		}
		return result, ctx.Err()
	}
	cloneRaw := func(ref Reference, data String) String {
		if ref != (Reference{}) && rawCache != nil {
			if cached, exists := rawCache[ref]; exists {
				return String(cached)
			}
			cloned := bytes.Clone(data)
			rawCache[ref] = cloned
			return String(cloned)
		}
		return String(bytes.Clone(data))
	}
	copyRaw := func(ref Reference, data String) (String, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := budget.consume(int64(len(data)), "embedded target"); err != nil {
			return nil, err
		}
		return cloneRaw(ref, data), nil
	}
	if values[1] != nil {
		name, ok := values[1].(String)
		if !ok || values[2] != nil || values[3] != nil {
			return result, fmt.Errorf("invalid embedded file name selector")
		}
		copied, err := copyRaw(refs[1], name)
		if err != nil {
			return result, err
		}
		result.Name = &copied
		return result, ctx.Err()
	}
	for index, label := range []string{"page", "annotation"} {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		switch value := values[index+2].(type) {
		case Integer:
			if value < 0 {
				return result, fmt.Errorf("negative embedded target %s", label)
			}
		case String:
			ref := refs[index+2]
			if index == 1 {
				decoded, err := budget.decodeString(ref, value, "embedded target")
				if err != nil {
					return result, err
				}
				if extra := int64(len(value)) - int64(len(decoded)); extra > 0 {
					if err := budget.consume(extra, "embedded target"); err != nil {
						return result, err
					}
				}
				values[index+2] = cloneRaw(ref, value)
			} else {
				copied, err := copyRaw(ref, value)
				if err != nil {
					return result, err
				}
				values[index+2] = copied
			}
		default:
			return result, fmt.Errorf("invalid embedded target %s selector", label)
		}
	}
	result.Page, result.Annotation = values[2], values[3]
	return result, ctx.Err()
}

// embeddedTargetAnnotation 按原始Annots索引或NM文本名称查找附件，页名称保留原始字节
// 入参: ctx 取消上下文, target 注解选择路径
// 返回: Object 附件文件说明, error 目标缺失、结构、超限或取消错误
func (r *Reader) embeddedTargetAnnotation(ctx context.Context, target EmbeddedTarget) (Object, error) {
	var reference Reference
	if name, ok := target.Page.(String); ok {
		destination, err := r.ReadDestination(ctx, name)
		if err != nil {
			return nil, err
		}
		reference = destination.Page
	}
	var selected *Page
	err := r.WalkPages(ctx, func(index int, page *Page) error {
		if number, ok := target.Page.(Integer); ok && int64(index) == int64(number) || reference != (Reference{}) && reference == page.Reference {
			selected = page
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if selected == nil {
		return nil, fmt.Errorf("%w: embedded target page", ErrDestinationNotFound)
	}
	value, err := r.Resolve(selected.Dictionary["Annots"])
	if err != nil {
		return nil, err
	}
	annotations, ok := value.(Array)
	if !ok {
		return nil, fmt.Errorf("invalid embedded target annotations")
	}
	var chosen Object
	if index, ok := target.Annotation.(Integer); ok {
		if int64(index) >= int64(len(annotations)) {
			return nil, fmt.Errorf("%w: embedded target annotation", ErrDestinationNotFound)
		}
		chosen = annotations[index]
	} else {
		budget := newTextStringBudget(r)
		name, err := budget.decodeString(Reference{}, target.Annotation.(String), "embedded target")
		if err != nil {
			return nil, err
		}
		var seen map[Reference]bool
		for _, object := range annotations {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			ref, value, err := r.resolveIndirect(object)
			if err != nil {
				return nil, err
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
				return nil, fmt.Errorf("invalid embedded target annotation")
			}
			nameRef, value, err := r.resolveIndirect(dict["NM"])
			if err != nil {
				return nil, err
			}
			if value == nil {
				continue
			}
			text, ok := value.(String)
			if !ok {
				return nil, fmt.Errorf("invalid annotation name")
			}
			decoded, err := budget.decodeString(nameRef, text, "embedded target")
			if err != nil {
				return nil, err
			}
			if decoded == name {
				if chosen != nil {
					return nil, fmt.Errorf("duplicate embedded target annotation name")
				}
				chosen = object
			}
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("%w: embedded target annotation", ErrDestinationNotFound)
	}
	value, err = r.Resolve(chosen)
	if err != nil {
		return nil, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid embedded target annotation")
	}
	value, err = r.Resolve(dict["Subtype"])
	if err != nil {
		return nil, err
	}
	if value != Name("FileAttachment") {
		return nil, fmt.Errorf("embedded target annotation is not a file attachment")
	}
	value, err = r.Resolve(dict["FS"])
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, fmt.Errorf("missing embedded target file specification")
	}
	return value, nil
}

// ReadLaunchAction 按PDF标准表203和表204解析启动动作及平台参数
// 入参: ctx 取消上下文, object 动作字典或引用
// 返回: LaunchAction 启动信息, error 结构、参数或取消错误
func (r *Reader) ReadLaunchAction(ctx context.Context, object Object) (LaunchAction, error) {
	var result LaunchAction
	dict, err := r.actionDictionary(ctx, object, "Launch")
	if err != nil {
		return result, err
	}
	value, err := r.Resolve(dict["F"])
	if err != nil {
		return result, err
	}
	if value != nil {
		file, err := r.ReadFileSpecification(value)
		if err != nil {
			return result, wrapActionError(err)
		}
		result.File = &file
	}
	value, err = r.Resolve(dict["Win"])
	if err != nil {
		return result, err
	}
	if value != nil {
		parameters, ok := value.(Dictionary)
		if !ok || parameters == nil {
			return result, fmt.Errorf("%w: invalid Windows launch parameters", ErrInvalidAction)
		}
		windows := &WindowsLaunchParameters{Operation: "open"}
		for _, field := range []struct {
			key    Name
			target *String
		}{{"F", &windows.File}, {"D", &windows.Directory}, {"P", &windows.Parameters}} {
			value, err := r.Resolve(parameters[field.key])
			if err != nil {
				return result, err
			}
			if value == nil && field.key != "F" {
				continue
			}
			encoded, ok := value.(String)
			if !ok {
				return result, fmt.Errorf("%w: invalid Windows launch %s", ErrInvalidAction, field.key)
			}
			*field.target = String(bytes.Clone(encoded))
		}
		value, err := r.Resolve(parameters["O"])
		if err != nil {
			return result, err
		}
		if value != nil {
			operation, ok := value.(String)
			if !ok || string(operation) != "open" && string(operation) != "print" {
				return result, fmt.Errorf("%w: invalid Windows launch operation", ErrInvalidAction)
			}
			windows.Operation = string(operation)
		}
		result.Windows = windows
	}
	result.Mac, err = r.Resolve(dict["Mac"])
	if err != nil {
		return result, err
	}
	result.Unix, err = r.Resolve(dict["Unix"])
	if err != nil {
		return result, err
	}
	if result.File == nil && result.Windows == nil && result.Mac == nil && result.Unix == nil {
		return result, fmt.Errorf("%w: missing launch target", ErrInvalidAction)
	}
	value, err = r.Resolve(dict["NewWindow"])
	if err != nil {
		return result, err
	}
	if value != nil {
		window, ok := value.(Boolean)
		if !ok {
			return result, fmt.Errorf("%w: invalid launch window flag", ErrInvalidAction)
		}
		flag := bool(window)
		result.NewWindow = &flag
	}
	return result, ctx.Err()
}

// ReadMovieAction 按PDF标准表209解析视频引用、标题及播放操作
// 入参: ctx 取消上下文, object 动作字典或引用
// 返回: MovieAction 播放动作, error 目标、操作、播放参数或取消错误
func (r *Reader) ReadMovieAction(ctx context.Context, object Object) (MovieAction, error) {
	result := MovieAction{Operation: "Play", Activation: make(Dictionary)}
	dict, err := r.actionDictionary(ctx, object, "Movie")
	if err != nil {
		return result, err
	}
	ref, annotation, err := r.resolveIndirect(dict["Annotation"])
	if err != nil {
		return result, err
	}
	title, err := r.Resolve(dict["T"])
	if err != nil {
		return result, err
	}
	if (annotation == nil) == (title == nil) {
		return result, fmt.Errorf("%w: invalid movie action target", ErrInvalidAction)
	}
	if annotation != nil {
		target, valid := annotation.(Dictionary)
		if ref.Number <= 0 || !valid || target == nil {
			return result, fmt.Errorf("%w: invalid movie annotation reference", ErrInvalidAction)
		}
		kind, err := r.Resolve(target["Subtype"])
		if err != nil {
			return result, err
		}
		if kind != Name("Movie") {
			return result, fmt.Errorf("%w: invalid movie annotation type", ErrInvalidAction)
		}
		result.Annotation = ref
	} else {
		text, ok := title.(String)
		if !ok {
			return result, fmt.Errorf("%w: invalid movie action title", ErrInvalidAction)
		}
		result.Title, err = DecodeTextString(text)
		if err != nil {
			return result, wrapActionError(err)
		}
	}
	value, err := r.Resolve(dict["Operation"])
	if err != nil {
		return result, err
	}
	if value != nil {
		operation, ok := value.(Name)
		if !ok || operation != "Play" && operation != "Stop" && operation != "Pause" && operation != "Resume" {
			return result, fmt.Errorf("%w: invalid movie action operation", ErrInvalidAction)
		}
		result.Operation = operation
	}
	for _, key := range []Name{"Start", "Duration", "Rate", "Volume", "ShowControls", "Mode", "Synchronous", "FWScale", "FWPosition"} {
		value, err := r.Resolve(dict[key])
		if err != nil {
			return result, err
		}
		if value != nil {
			result.Activation[key] = value
		}
	}
	_, err = r.ReadMovieActivation(ctx, result.Activation)
	return result, wrapActionError(err)
}

// ReadMovieActivation 按PDF标准表296解析播放区间、时间单位及窗口参数
// 入参: ctx 取消上下文, object 播放字典或引用，空值采用标准默认值
// 返回: MovieActivation 播放参数, error 数值、窗口、引用或取消错误
func (r *Reader) ReadMovieActivation(ctx context.Context, object Object) (MovieActivation, error) {
	result := MovieActivation{Rate: 1, Volume: 1, Mode: "Once", FloatingPosition: [2]float64{0.5, 0.5}}
	if ctx == nil {
		return result, fmt.Errorf("invalid movie activation context")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	value, err := r.Resolve(object)
	if err != nil {
		return result, err
	}
	if value == nil {
		return result, ctx.Err()
	}
	dict, ok := value.(Dictionary)
	if !ok || dict == nil {
		return result, fmt.Errorf("invalid movie activation dictionary")
	}
	for _, field := range []struct {
		key    Name
		target **MovieTime
	}{{"Start", &result.Start}, {"Duration", &result.Duration}} {
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return result, err
		}
		if value != nil {
			time, err := r.movieTime(value)
			if err != nil {
				return result, err
			}
			*field.target = &time
		}
	}
	for _, field := range []struct {
		key    Name
		target *float64
	}{{"Rate", &result.Rate}, {"Volume", &result.Volume}} {
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return result, err
		}
		if value != nil {
			number, err := r.number(value)
			if err != nil {
				return result, err
			}
			if math.IsNaN(number) || math.IsInf(number, 0) || field.key == "Volume" && (number < -1 || number > 1) {
				return result, fmt.Errorf("invalid movie activation %s", field.key)
			}
			*field.target = number
		}
	}
	for _, field := range []struct {
		key    Name
		target *bool
	}{{"ShowControls", &result.ShowControls}, {"Synchronous", &result.Synchronous}} {
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return result, err
		}
		if value != nil {
			flag, ok := value.(Boolean)
			if !ok {
				return result, fmt.Errorf("invalid movie activation %s", field.key)
			}
			*field.target = bool(flag)
		}
	}
	value, err = r.Resolve(dict["Mode"])
	if err != nil {
		return result, err
	}
	if value != nil {
		mode, ok := value.(Name)
		if !ok || mode != "Once" && mode != "Open" && mode != "Repeat" && mode != "Palindrome" {
			return result, fmt.Errorf("invalid movie activation mode")
		}
		result.Mode = mode
	}
	for _, key := range []Name{"FWScale", "FWPosition"} {
		value, err := r.Resolve(dict[key])
		if err != nil {
			return result, err
		}
		if value == nil {
			continue
		}
		array, ok := value.(Array)
		if !ok || len(array) != 2 {
			return result, fmt.Errorf("invalid movie activation %s", key)
		}
		if key == "FWScale" {
			scale := [2]int64{}
			for index, object := range array {
				value, err := r.Resolve(object)
				if err != nil {
					return result, err
				}
				number, ok := value.(Integer)
				if !ok || number <= 0 {
					return result, fmt.Errorf("invalid movie floating scale")
				}
				scale[index] = int64(number)
			}
			result.FloatingScale = &scale
		} else {
			for index, object := range array {
				number, err := r.number(object)
				if err != nil {
					return result, err
				}
				if math.IsNaN(number) || number < 0 || number > 1 {
					return result, fmt.Errorf("invalid movie floating position")
				}
				result.FloatingPosition[index] = number
			}
		}
	}
	return result, ctx.Err()
}

// movieTime 读取非负整数或大端64位字节串及可选时间单位，不使用浮点数
// 入参: object 时间值或二元时间数组
// 返回: MovieTime 时间和单位, error 数值、长度或引用错误
func (r *Reader) movieTime(object Object) (MovieTime, error) {
	var result MovieTime
	value, err := r.Resolve(object)
	if err != nil {
		return result, err
	}
	if array, ok := value.(Array); ok {
		if len(array) != 2 {
			return result, fmt.Errorf("invalid movie time scale array")
		}
		value, err = r.Resolve(array[1])
		if err != nil {
			return result, err
		}
		scale, ok := value.(Integer)
		if !ok || scale <= 0 {
			return result, fmt.Errorf("invalid movie time scale")
		}
		result.Scale = int64(scale)
		value, err = r.Resolve(array[0])
		if err != nil {
			return result, err
		}
	}
	switch value := value.(type) {
	case Integer:
		result.Value = int64(value)
	case String:
		if len(value) != 8 {
			return result, fmt.Errorf("invalid movie time byte string")
		}
		result.Value = int64(binary.BigEndian.Uint64(value))
	default:
		return result, fmt.Errorf("invalid movie time")
	}
	if result.Value < 0 {
		return result, fmt.Errorf("negative movie time")
	}
	return result, nil
}

// ReadJavaScriptAction 按PDF标准表217读取文本串或文本流中的脚本
// 入参: ctx 取消上下文, object 动作字典或引用
// 返回: JavaScriptAction 脚本文字, error 字典、编码、流解码或取消错误
func (r *Reader) ReadJavaScriptAction(ctx context.Context, object Object) (JavaScriptAction, error) {
	var result JavaScriptAction
	dict, err := r.actionDictionary(ctx, object, "JavaScript")
	if err != nil {
		return result, err
	}
	value, err := r.Resolve(dict["JS"])
	if err != nil {
		return result, err
	}
	var encoded String
	switch value := value.(type) {
	case String:
		encoded = value
	case *Stream:
		if value == nil {
			return result, fmt.Errorf("%w: invalid JavaScript text stream", ErrInvalidAction)
		}
		data, err := r.DecodeStreamContext(ctx, value)
		if err != nil {
			return result, err
		}
		encoded = String(data)
	default:
		return result, fmt.Errorf("%w: invalid JavaScript action source", ErrInvalidAction)
	}
	result.Script, err = DecodeTextString(encoded)
	if err != nil {
		return JavaScriptAction{}, wrapActionError(err)
	}
	if err := ctx.Err(); err != nil {
		return JavaScriptAction{}, err
	}
	return result, nil
}

// ReadSoundAction 解析标准音频动作，保留原始音频对象及外部文件说明
// 入参: ctx 取消上下文, object 动作字典或间接引用
// 返回: SoundAction 音频动作, error 类型、必填字段或播放参数错误
func (r *Reader) ReadSoundAction(ctx context.Context, object Object) (SoundAction, error) {
	dict, err := r.actionDictionary(ctx, object, "Sound")
	if err != nil {
		return SoundAction{}, err
	}
	value, err := r.Resolve(dict["Sound"])
	if err != nil {
		return SoundAction{}, err
	}
	if stream, ok := value.(*Stream); !ok || stream == nil {
		return SoundAction{}, fmt.Errorf("%w: sound stream required", ErrInvalidAction)
	}
	result := SoundAction{Volume: 1}
	result.Sound, err = r.ReadSound(value)
	if err != nil {
		return result, wrapActionError(err)
	}
	value, err = r.Resolve(dict["Volume"])
	if err != nil {
		return result, err
	}
	if value != nil {
		result.Volume, err = r.number(value)
		if err != nil || math.IsNaN(result.Volume) || math.IsInf(result.Volume, 0) || result.Volume < -1 || result.Volume > 1 {
			return result, fmt.Errorf("%w: invalid sound action volume", ErrInvalidAction)
		}
	}
	for _, field := range []struct {
		key    Name
		target *bool
	}{{"Repeat", &result.Repeat}, {"Mix", &result.Mix}, {"Synchronous", &result.Synchronous}} {
		if field.key == "Synchronous" && result.Repeat {
			continue
		}
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return result, err
		}
		if value == nil {
			continue
		}
		flag, ok := value.(Boolean)
		if !ok {
			return result, fmt.Errorf("%w: invalid sound action %s", ErrInvalidAction, field.key)
		}
		*field.target = bool(flag)
	}
	return result, ctx.Err()
}

// Entry 返回供WalkActions遍历的动作入口，优先保留原始间接引用
// 返回: Object 动作引用或字典，无动作时为nil
func (t ActionTrigger) Entry() Object {
	if t.Reference != (Reference{}) {
		return t.Reference
	}
	if t.Action == nil {
		return nil
	}
	return t.Action
}

// Entry 返回供WalkActions遍历的打开动作入口，优先保留原始间接引用
// 返回: Object 动作引用或字典，无动作时为nil
func (o OpenAction) Entry() Object {
	if o.Reference != (Reference{}) {
		return o.Reference
	}
	if o.Action == nil {
		return nil
	}
	return o.Action
}

// ReadOpenAction 读取文档初始目标或打开动作，不跳转页面或执行动作
// 入参: ctx 取消上下文
// 返回: OpenAction 打开行为, error 类型、目标或取消错误
func (r *Reader) ReadOpenAction(ctx context.Context) (OpenAction, error) {
	if r == nil || ctx == nil {
		return OpenAction{}, fmt.Errorf("invalid action context")
	}
	if err := ctx.Err(); err != nil {
		return OpenAction{}, err
	}
	if r.isClosed() {
		return OpenAction{}, os.ErrClosed
	}
	catalog, err := r.catalogDictionary()
	if err != nil {
		return OpenAction{}, err
	}
	value, err := r.Resolve(catalog["OpenAction"])
	if err != nil || value == nil {
		return OpenAction{}, err
	}
	switch value.(type) {
	case Array:
		destination, err := r.ReadDestination(ctx, value)
		if err != nil {
			return OpenAction{}, err
		}
		return OpenAction{Destination: &destination}, ctx.Err()
	case Dictionary:
		action, err := r.readActionTrigger(ctx, "OpenAction", catalog["OpenAction"])
		if err != nil {
			return OpenAction{}, err
		}
		return OpenAction{Reference: action.Reference, Action: action.Action}, ctx.Err()
	default:
		return OpenAction{}, fmt.Errorf("%w: invalid document open action", ErrInvalidAction)
	}
}

// ReadDocumentTriggers 读取文档关闭、保存和打印事件，标准要求起始动作为JavaScript
// 入参: ctx 取消上下文
// 返回: []ActionTrigger 附加动作, error 类型、引用或取消错误
func (r *Reader) ReadDocumentTriggers(ctx context.Context) ([]ActionTrigger, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid action context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	catalog, err := r.catalogDictionary()
	if err != nil {
		return nil, err
	}
	triggers, err := r.readAdditionalActions(ctx, catalog["AA"], []Name{"WC", "WS", "DS", "WP", "DP"})
	if err != nil {
		return nil, err
	}
	for _, trigger := range triggers {
		if _, err := r.actionDictionary(ctx, trigger.Action, "JavaScript"); err != nil {
			return nil, err
		}
	}
	return triggers, ctx.Err()
}

// ReadPageTriggers 读取页面打开和关闭动作，不从父级页树继承AA
// 入参: ctx 取消上下文, page 页面
// 返回: []ActionTrigger 附加动作, error 类型、引用或取消错误
func (r *Reader) ReadPageTriggers(ctx context.Context, page *Page) ([]ActionTrigger, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid action context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	if page == nil {
		return nil, fmt.Errorf("missing action page")
	}
	if page.reader != r {
		return nil, fmt.Errorf("page belongs to another reader")
	}
	return r.readAdditionalActions(ctx, page.Dictionary["AA"], []Name{"O", "C"})
}

// readAdditionalActions 按给定顺序读取附加动作，忽略未知事件和空值
// 入参: ctx 取消上下文, object 附加动作字典, events 有效事件
// 返回: []ActionTrigger 附加动作, error 类型、引用或取消错误
func (r *Reader) readAdditionalActions(ctx context.Context, object Object, events []Name) ([]ActionTrigger, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid action context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return nil, err
	}
	additional, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("%w: invalid additional-actions dictionary", ErrInvalidAction)
	}
	var result []ActionTrigger
	for _, event := range events {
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

// readActionTrigger 校验单个事件的动作字典，空值表示未定义事件，保留原始引用和只读动作字典
// 入参: ctx 取消上下文, event 事件名, object 动作对象
// 返回: *ActionTrigger 动作, error 类型、引用或取消错误
func (r *Reader) readActionTrigger(ctx context.Context, event Name, object Object) (*ActionTrigger, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ref, err := r.resolveIndirectReference(object)
	if err != nil {
		return nil, err
	}
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return nil, err
	}
	action, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("%w: invalid %s action", ErrInvalidAction, event)
	}
	kind, err := r.Resolve(action["S"])
	if err != nil {
		return nil, err
	}
	name, ok := kind.(Name)
	if !ok || name == "" {
		return nil, fmt.Errorf("%w: invalid %s action type", ErrInvalidAction, event)
	}
	action, err = r.actionDictionary(ctx, action, name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", event, err)
	}
	return &ActionTrigger{Event: event, Reference: ref, Action: action}, nil
}
