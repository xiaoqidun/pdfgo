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
	"image"
	"maps"
	"math"
	"math/bits"
	"os"
	"slices"
	"sort"
)

// maxHalftoneThresholdBytes 限制单次半色调解析展开为16位阈值表的累计总字节上限
const maxHalftoneThresholdBytes int64 = 64 << 20

// maxHalftoneCacheEntries 限制单个Reader常驻缓存的网屏最大条数
const maxHalftoneCacheEntries = 256

// maxHalftoneCacheBytes 限制单个Reader常驻缓存的网屏总字节上限
const maxHalftoneCacheBytes int64 = maxHalftoneThresholdBytes * 2

// errMissingHalftoneThreshold 标识缺失阈值流，不混淆引用、网屏类型或解码错误
var errMissingHalftoneThreshold = errors.New("missing halftone threshold stream")

// halftoneCacheEntry 保存单次Type 5解析中按间接引用复用的子网屏结果
type halftoneCacheEntry struct {
	halftone *Halftone
	used     bool
}

// halftoneReadState 保存单次半色调解析的累计阈值与完整内存预算及子网屏去重表
type halftoneReadState struct {
	limit          int64
	bytes          int64
	thresholdLimit int64
	thresholdBytes int64
	cached         map[Reference]halftoneCacheEntry
}

// Halftone 保存设备空间半色调定义，连续色调显示不需要网屏化
// Thresholds保持标准中的数组顺序，类型16使用高位优先的16位阈值
type Halftone struct {
	Type                           int
	Name                           []byte
	Dictionary                     Dictionary
	Frequency, Angle               float64
	SpotFunction                   Object
	TransferFunction               Object
	AccurateScreens                bool
	Width, Height, Width2, Height2 int
	Xsquare, Ysquare               int
	Thresholds                     []uint16
	Components                     map[Name]*Halftone
	reader                         *Reader
	cache                          *objectCache
}

// HalftoneOptions 保存设备网屏参数，分量值采用黑零白一的加色形式
// Origin指定设备像素原点，不自动换算用户坐标或分辨率
type HalftoneOptions struct {
	Resolution    float64
	Bits          int
	Colorant      Name
	Transfer      Object
	Named         map[string]*Halftone
	MaxCellPixels int
	Origin        image.Point
}

// HalftoneScreen 保存独立于阅读器的设备网屏，编译后可并发读取
type HalftoneScreen struct {
	width, height int
	width2        int
	height2       int
	xsign, ysign  int
	originX       uint64
	originY       uint64
	originKey     [2]uint64
	levels        uint64
	thresholds    []uint16
	tiled         map[[2]uint64]uint16
	transfer      []uint16
}

// SpotFunction 保存预定义或自定义的二维网点函数，编译后不依赖阅读器
type SpotFunction struct {
	value func(float64, float64) (float64, error)
	cost  int
}

// halftoneMemoryBytes 估算单个网屏定义的完整内存占用，包含阈值表、名称、字典键值、分量网屏及固定开销
// 入参: h 网屏定义
// 返回: int64 估算字节数
func halftoneMemoryBytes(h *Halftone) int64 {
	return halftoneMemoryBytesSeen(h, nil)
}

// halftoneMemoryBytesSeen 递归估算网屏及其分量占用的近似字节数，跳过已统计的共享或循环引用
// 入参: h 网屏定义, seen 已统计网屏指针集合
// 返回: int64 估算字节数
func halftoneMemoryBytesSeen(h *Halftone, seen map[*Halftone]bool) int64 {
	if h == nil {
		return 0
	}
	cost := int64(256) + int64(len(h.Name)) + int64(len(h.Thresholds))*2
	for key, value := range h.Dictionary {
		cost += 64 + int64(len(key))
		switch v := value.(type) {
		case Name:
			cost += int64(len(v))
		case String:
			cost += int64(len(v))
		}
	}
	if len(h.Components) == 0 {
		return cost
	}
	if seen == nil {
		seen = map[*Halftone]bool{h: true}
	}
	for key, part := range h.Components {
		cost += 64 + int64(len(key))
		if part != nil && !seen[part] {
			seen[part] = true
			cost += halftoneMemoryBytesSeen(part, seen)
		}
	}
	return cost
}

// cloneHalftoneContext 在取消上下文内深拷贝网屏的可变字段，隔离内部缓存与外部修改
// 入参: ctx 取消上下文, h 源网屏定义
// 返回: *Halftone 独立副本, error 取消错误
func cloneHalftoneContext(ctx context.Context, h *Halftone) (*Halftone, error) {
	if h == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cloned := *h
	cloned.Name = bytes.Clone(h.Name)
	if h.Dictionary != nil {
		cloned.Dictionary = make(Dictionary, len(h.Dictionary))
		steps := 0
		for key, value := range h.Dictionary {
			if steps&255 == 255 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			cloned.Dictionary[key] = value
			steps++
		}
	}
	cloned.Thresholds = slices.Clone(h.Thresholds)
	if h.Components != nil {
		cloned.Components = make(map[Name]*Halftone, len(h.Components))
		for key, part := range h.Components {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			copied, err := cloneHalftoneContext(ctx, part)
			if err != nil {
				return nil, err
			}
			cloned.Components[key] = copied
		}
	}
	return &cloned, nil
}

// halftonePhase 从坐标余数扣除原点相位，避免有符号坐标相减溢出
// 入参: value 坐标余数, origin 原点余数, period 网格周期
// 返回: uint64 平移后的非负余数
func halftonePhase(value, origin, period uint64) uint64 {
	if value < origin {
		return value + period - origin
	}
	return value - origin
}

// halftoneModulo 计算有符号设备坐标的非负余数
// 入参: value 设备坐标, modulus 网格周期
// 返回: uint64 非负余数
func halftoneModulo(value int, modulus uint64) uint64 {
	v := value % int(modulus)
	if v < 0 {
		v += int(modulus)
	}
	return uint64(v)
}

// halftoneProduct 计算格点乘积的余数，不截断大坐标乘积
// 入参: a 第一因子, b 第二因子, modulus 周期
// 返回: uint64 乘积余数
func halftoneProduct(a, b, modulus uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	_, remainder := bits.Div64(hi, lo, modulus)
	return remainder
}

// predefinedSpot 按ISO32000-1表128定义预置网点，不引入资源文件
// 入参: name 标准网点名称
// 返回: func(float64, float64) float64 网点函数, error 未知名称
func predefinedSpot(name Name) (func(float64, float64) float64, error) {
	switch name {
	case "SimpleDot":
		return func(x, y float64) float64 { return 1 - x*x - y*y }, nil
	case "InvertedSimpleDot":
		return func(x, y float64) float64 { return x*x + y*y - 1 }, nil
	case "DoubleDot":
		return func(x, y float64) float64 { return (math.Sin(2*math.Pi*x) + math.Sin(2*math.Pi*y)) / 2 }, nil
	case "InvertedDoubleDot":
		return func(x, y float64) float64 { return -(math.Sin(2*math.Pi*x) + math.Sin(2*math.Pi*y)) / 2 }, nil
	case "CosineDot":
		return func(x, y float64) float64 { return (math.Cos(math.Pi*x) + math.Cos(math.Pi*y)) / 2 }, nil
	case "Double":
		return func(x, y float64) float64 { return (math.Sin(math.Pi*x) + math.Sin(2*math.Pi*y)) / 2 }, nil
	case "InvertedDouble":
		return func(x, y float64) float64 { return -(math.Sin(math.Pi*x) + math.Sin(2*math.Pi*y)) / 2 }, nil
	case "Line":
		return func(x, y float64) float64 { return -math.Abs(y) }, nil
	case "LineX":
		return func(x, y float64) float64 { return x }, nil
	case "LineY":
		return func(x, y float64) float64 { return y }, nil
	case "Round":
		return func(x, y float64) float64 {
			x, y = math.Abs(x), math.Abs(y)
			if x+y <= 1 {
				return 1 - x*x - y*y
			}
			return (x-1)*(x-1) + (y-1)*(y-1) - 1
		}, nil
	case "Ellipse":
		return func(x, y float64) float64 {
			x, y = math.Abs(x), math.Abs(y)
			w := 3*x + 4*y - 3
			if w < 0 {
				return 1 - (x*x+y*y/(0.75*0.75))/4
			}
			if w > 1 {
				return ((1-x)*(1-x)+(1-y)*(1-y)/(0.75*0.75))/4 - 1
			}
			return 0.5 - w
		}, nil
	case "EllipseA":
		return func(x, y float64) float64 { return 1 - x*x - 0.9*y*y }, nil
	case "InvertedEllipseA":
		return func(x, y float64) float64 { return x*x + 0.9*y*y - 1 }, nil
	case "EllipseB":
		return func(x, y float64) float64 { return 1 - math.Sqrt(x*x+5*y*y/8) }, nil
	case "EllipseC":
		return func(x, y float64) float64 { return 1 - 0.9*x*x - y*y }, nil
	case "InvertedEllipseC":
		return func(x, y float64) float64 { return 0.9*x*x + y*y - 1 }, nil
	case "Square":
		return func(x, y float64) float64 { return -math.Max(math.Abs(x), math.Abs(y)) }, nil
	case "Cross":
		return func(x, y float64) float64 { return -math.Min(math.Abs(x), math.Abs(y)) }, nil
	case "Rhomboid":
		return func(x, y float64) float64 { return (0.9*math.Abs(x) + math.Abs(y)) / 2 }, nil
	case "Diamond":
		return func(x, y float64) float64 {
			x, y = math.Abs(x), math.Abs(y)
			if x+y <= 0.75 {
				return 1 - x*x - y*y
			}
			if x+y <= 1.23 {
				return 1 - 0.85*x - y
			}
			return (x-1)*(x-1) + (y-1)*(y-1) - 1
		}, nil
	}
	return nil, &UnsupportedError{Feature: "spot function " + string(name)}
}

// newHalftoneReadState 创建受生效流限制约束的单次半色调解析状态
// 返回: *halftoneReadState 解析状态
func (r *Reader) newHalftoneReadState() *halftoneReadState {
	thresholdLimit := maxHalftoneThresholdBytes
	limit := maxHalftoneThresholdBytes
	if maxBytes, _ := effectiveStreamLimits(r, nil); maxBytes > 0 {
		if maxBytes < thresholdLimit {
			thresholdLimit = maxBytes
		}
		if maxBytes < limit {
			limit = max(maxBytes, 4096)
		}
	}
	return &halftoneReadState{limit: limit, thresholdLimit: thresholdLimit}
}

// cacheHalftone 在条目数与总字节上限内缓存已解析网屏，超限时清空旧缓存
// 入参: ref 网屏间接引用, h 已解析网屏
// 返回: bool 是否已写入缓存
func (r *Reader) cacheHalftone(ref Reference, h *Halftone) bool {
	cost := halftoneMemoryBytes(h)
	if cost > maxHalftoneCacheBytes {
		return false
	}
	if r.halftones == nil {
		r.halftones = make(map[Reference]*Halftone)
	} else {
		oldCost := int64(0)
		entries := len(r.halftones)
		if old, exists := r.halftones[ref]; exists {
			oldCost = halftoneMemoryBytes(old)
		} else {
			entries++
		}
		if entries > maxHalftoneCacheEntries || cost > maxHalftoneCacheBytes-(r.halftoneCacheBytes-oldCost) {
			clear(r.halftones)
			r.halftoneCacheBytes = 0
			oldCost = 0
		}
		r.halftoneCacheBytes -= oldCost
	}
	r.halftones[ref] = h
	r.halftoneCacheBytes += cost
	return true
}

// reserveMemory 从半色调解析内存预算中扣减指定字节数
// 入参: cost 待扣减字节数
// 返回: error 超出预算时返回包装ErrStreamLimitExceeded的错误
func (s *halftoneReadState) reserveMemory(cost int64) error {
	if cost < 0 || cost > s.limit-s.bytes {
		return fmt.Errorf("%w: halftone memory limit exceeded", ErrStreamLimitExceeded)
	}
	s.bytes += cost
	return nil
}

// ReadHalftone 读取类型1、5、6、10和16的网屏定义，Default返回空值
// 入参: ctx 取消上下文, object 半色调字典、数据流、Default或间接引用
// 返回: *Halftone 网屏参数, error 类型、尺寸、阈值数据、预算或取消错误
func (r *Reader) ReadHalftone(ctx context.Context, object Object) (*Halftone, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid halftone context")
	}
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	ref, indirect := object.(Reference)
	if indirect {
		if cached, ok := r.halftones[ref]; ok {
			return cloneHalftoneContext(ctx, cached)
		}
	}
	h, err := r.readHalftone(ctx, object, false, nil, nil, r.newHalftoneReadState())
	if err == nil && indirect && r.cacheHalftone(ref, h) {
		return cloneHalftoneContext(ctx, h)
	}
	return h, err
}

// ReadHalftoneForDevice 优先选择设备命名网屏，未匹配时解析文件中的备用定义
// 入参: ctx 取消上下文, object 网屏对象, named 只读设备网屏，匹配后不解析其他字段或阈值流
// 返回: *Halftone 有效网屏, error 名称、备用定义、预算或取消错误
func (r *Reader) ReadHalftoneForDevice(ctx context.Context, object Object, named map[string]*Halftone) (*Halftone, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid halftone context")
	}
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	if len(named) == 0 {
		return r.ReadHalftone(ctx, object)
	}
	ref, indirect := object.(Reference)
	if indirect {
		if cached, ok := r.halftones[ref]; ok && !cached.namedOverride(named) {
			return cloneHalftoneContext(ctx, cached)
		}
	}
	used := false
	h, err := r.readHalftone(ctx, object, false, named, &used, r.newHalftoneReadState())
	if err == nil && indirect && !used && r.cacheHalftone(ref, h) {
		return cloneHalftoneContext(ctx, h)
	}
	return h, err
}

// namedOverride 检查缓存定义及其单层分量是否被设备名称覆盖
// 入参: named 只读设备命名网屏
// 返回: bool 是否存在名称匹配
func (h *Halftone) namedOverride(named map[string]*Halftone) bool {
	if h == nil {
		return false
	}
	if h.Name != nil && named[string(h.Name)] != nil {
		return true
	}
	for _, part := range h.Components {
		if part != nil && part.Name != nil && named[string(part.Name)] != nil {
			return true
		}
	}
	return false
}

// displayHalftone 在连续色调解释中容忍无效或不支持的网屏定义并记录诊断
// 入参: object 网屏定义
// 返回: *Halftone 网屏或连续色调缺省, error 严格校验、读取、解密、认证、关闭或取消错误
func (p *pageInterpreter) displayHalftone(object Object) (*Halftone, error) {
	h, cause := p.reader.ReadHalftoneForDevice(p.ctx, object, p.visitor.Halftones)
	if cause == nil || p.visitor.Warning == nil {
		return h, cause
	}
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if isFatalReaderError(cause) {
		return nil, cause
	}
	if errors.Is(cause, errMissingHalftoneThreshold) {
		value, err := p.reader.Resolve(object)
		if err != nil {
			if isFatalReaderError(err) {
				return nil, err
			}
		} else if dict, ok := value.(Dictionary); ok {
			kind, err := p.reader.Resolve(dict["HalftoneType"])
			if err != nil {
				if isFatalReaderError(err) {
					return nil, err
				}
			} else if kind == Integer(6) || kind == Integer(10) || kind == Integer(16) {
				transfer, err := p.reader.Resolve(dict["TransferFunction"])
				if err != nil {
					if isFatalReaderError(err) {
						return nil, err
					}
				} else {
					candidate := &Halftone{Type: int(kind.(Integer)), Dictionary: dict, TransferFunction: transfer, reader: p.reader, cache: p.reader.cache}
					identity, err := candidate.identityTransferContext(p.ctx, p.reader)
					if err != nil {
						if isFatalReaderError(err) {
							return nil, err
						}
					} else if identity {
						p.visitor.Warning(Diagnostic{Message: "missing halftone threshold stream unused by continuous-tone display; identity transfer retained"})
						return nil, p.ctx.Err()
					}
				}
			}
		}
	}
	p.visitor.Warning(Diagnostic{Message: "invalid or unsupported halftone ignored: " + cause.Error()})
	return nil, p.ctx.Err()
}

// readHalftone 读取单色或分量网屏，禁止嵌套类型5
// 入参: ctx 取消上下文, object 网屏对象, component 是否为分量网屏, named 只读设备命名网屏, used 记录名称匹配, state 解析预算与去重状态
// 返回: *Halftone 网屏参数, error 定义、预算或取消错误
func (r *Reader) readHalftone(ctx context.Context, object Object, component bool, named map[string]*Halftone, used *bool, state *halftoneReadState) (*Halftone, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	if value == Name("Default") && !component {
		return nil, nil
	}
	dict, ok := value.(Dictionary)
	stream, isStream := value.(*Stream)
	if isStream && stream != nil {
		dict, ok = stream.Dictionary, true
	}
	if !ok {
		return nil, fmt.Errorf("invalid halftone dictionary")
	}
	value, err = r.Resolve(dict["HalftoneName"])
	if err != nil {
		return nil, err
	}
	var name []byte
	if value != nil {
		raw, ok := value.(String)
		if !ok {
			return nil, fmt.Errorf("invalid halftone name")
		}
		if device := named[string(raw)]; device != nil {
			if component && device.Type == 5 {
				return nil, fmt.Errorf("invalid component halftone type")
			}
			*used = true
			return device, nil
		}
		name = append([]byte{}, raw...)
	}
	owner := r.owner
	if owner == nil {
		owner = r
	}
	h := &Halftone{Dictionary: dict, Name: name, reader: owner, cache: r.cache}
	value, err = r.Resolve(dict["HalftoneType"])
	if err != nil {
		return nil, err
	}
	kind, ok := value.(Integer)
	if !ok && !(value == nil && h.Name != nil) {
		return nil, fmt.Errorf("invalid halftone type")
	}
	h.Type = int(kind)
	value, err = r.Resolve(dict["Type"])
	if err != nil {
		return nil, err
	}
	if value != nil && value != Name("Halftone") {
		return nil, fmt.Errorf("invalid halftone object type")
	}
	if !ok {
		if err := state.reserveMemory(halftoneMemoryBytes(h)); err != nil {
			return nil, err
		}
		return h, nil
	}
	if kind == 5 {
		if component || isStream {
			return nil, fmt.Errorf("invalid component halftone type")
		}
		if err := state.reserveMemory(halftoneMemoryBytes(h)); err != nil {
			return nil, err
		}
		h.Components = make(map[Name]*Halftone)
		for _, key := range slices.Sorted(maps.Keys(dict)) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if key == "Type" || key == "HalftoneType" || key == "HalftoneName" {
				continue
			}
			item := dict[key]
			ref, isRef := item.(Reference)
			if isRef {
				if cached, hit := state.cached[ref]; hit {
					if cached.used {
						*used = true
						h.Components[key] = cached.halftone
						continue
					}
					thresholdCost := int64(len(cached.halftone.Thresholds)) * 2
					if thresholdCost > state.thresholdLimit-state.thresholdBytes {
						return nil, fmt.Errorf("%w: halftone threshold memory limit exceeded", ErrStreamLimitExceeded)
					}
					memCost := halftoneMemoryBytes(cached.halftone)
					if err := state.reserveMemory(memCost); err != nil {
						return nil, err
					}
					state.thresholdBytes += thresholdCost
					copied, err := cloneHalftoneContext(ctx, cached.halftone)
					if err != nil {
						return nil, err
					}
					h.Components[key] = copied
					continue
				}
			}
			partUsed := false
			var usedPtr *bool
			if used != nil {
				usedPtr = &partUsed
			}
			part, err := r.readHalftone(ctx, item, true, named, usedPtr, state)
			if err != nil {
				return nil, err
			}
			if partUsed {
				*used = true
			}
			if isRef {
				if state.cached == nil {
					state.cached = make(map[Reference]halftoneCacheEntry)
				}
				state.cached[ref] = halftoneCacheEntry{halftone: part, used: partUsed}
			}
			h.Components[key] = part
		}
		if h.Components["Default"] == nil {
			return nil, fmt.Errorf("missing default component halftone")
		}
		return h, nil
	}
	h.TransferFunction, err = r.Resolve(dict["TransferFunction"])
	if err != nil {
		return nil, err
	}
	if kind == 1 {
		if isStream {
			return nil, fmt.Errorf("invalid spot halftone stream")
		}
		h.Frequency, err = r.number(dict["Frequency"])
		if err != nil || h.Frequency <= 0 || math.IsInf(h.Frequency, 0) || math.IsNaN(h.Frequency) {
			return nil, fmt.Errorf("invalid screen frequency")
		}
		h.Angle, err = r.number(dict["Angle"])
		if err != nil || math.IsInf(h.Angle, 0) || math.IsNaN(h.Angle) {
			return nil, fmt.Errorf("invalid screen angle")
		}
		h.SpotFunction, err = r.Resolve(dict["SpotFunction"])
		if err != nil {
			return nil, err
		}
		switch h.SpotFunction.(type) {
		case Name, Dictionary, *Stream:
		default:
			return nil, fmt.Errorf("invalid spot function")
		}
		value, err = r.Resolve(dict["AccurateScreens"])
		if err != nil {
			return nil, err
		}
		if value != nil {
			flag, ok := value.(Boolean)
			if !ok {
				return nil, fmt.Errorf("invalid accurate screens flag")
			}
			h.AccurateScreens = bool(flag)
		}
		if err := state.reserveMemory(halftoneMemoryBytes(h)); err != nil {
			return nil, err
		}
		return h, nil
	}
	if kind != 6 && kind != 10 && kind != 16 {
		return nil, &UnsupportedError{Feature: fmt.Sprintf("halftone type %d", kind)}
	}
	if !isStream {
		return nil, errMissingHalftoneThreshold
	}
	fields := []struct {
		key    Name
		target *int
	}{{"Width", &h.Width}, {"Height", &h.Height}}
	if kind == 10 {
		fields = []struct {
			key    Name
			target *int
		}{{"Xsquare", &h.Xsquare}, {"Ysquare", &h.Ysquare}}
	}
	if kind == 16 {
		width2, err := r.Resolve(dict["Width2"])
		if err != nil {
			return nil, err
		}
		height2, err := r.Resolve(dict["Height2"])
		if err != nil {
			return nil, err
		}
		if width2 != nil || height2 != nil {
			fields = append(fields, struct {
				key    Name
				target *int
			}{"Width2", &h.Width2}, struct {
				key    Name
				target *int
			}{"Height2", &h.Height2})
		}
	}
	for _, field := range fields {
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return nil, err
		}
		n, ok := value.(Integer)
		if !ok || n <= 0 || uint64(n) > uint64(^uint(0)>>1) {
			return nil, fmt.Errorf("invalid halftone %s", field.key)
		}
		*field.target = int(n)
	}
	pairs := [][2]int{{h.Width, h.Height}, {h.Width2, h.Height2}}
	if kind == 10 {
		pairs = [][2]int{{h.Xsquare, h.Xsquare}, {h.Ysquare, h.Ysquare}}
	}
	if err := state.reserveMemory(halftoneMemoryBytes(h)); err != nil {
		return nil, err
	}
	var count uint64
	remainingBytes := min(state.thresholdLimit-state.thresholdBytes, state.limit-state.bytes)
	remainingPixels := uint64(remainingBytes / 2)
	for _, pair := range pairs {
		if pair[0] == 0 {
			continue
		}
		if uint64(pair[1]) > remainingPixels/uint64(pair[0]) {
			return nil, fmt.Errorf("%w: halftone threshold memory limit exceeded", ErrStreamLimitExceeded)
		}
		area := uint64(pair[0]) * uint64(pair[1])
		if area > remainingPixels-count {
			return nil, fmt.Errorf("%w: halftone threshold memory limit exceeded", ErrStreamLimitExceeded)
		}
		count += area
	}
	data, err := r.DecodeStreamContext(ctx, stream)
	if err != nil {
		return nil, err
	}
	width := uint64(1)
	if kind == 16 {
		width = 2
	}
	limit := uint64(len(data)) / width
	if count > limit {
		return nil, fmt.Errorf("truncated halftone thresholds")
	}
	if count != limit || uint64(len(data))%width != 0 {
		return nil, fmt.Errorf("invalid halftone threshold length")
	}
	thresholdCost := int64(count) * 2
	state.thresholdBytes += thresholdCost
	state.bytes += thresholdCost
	h.Thresholds = make([]uint16, int(count))
	for i := range h.Thresholds {
		if kind == 16 {
			h.Thresholds[i] = binary.BigEndian.Uint16(data[2*i:])
		} else {
			h.Thresholds[i] = uint16(data[i]) * 257
		}
	}
	return h, nil
}

// IdentityTransfer 判断网屏是否仅使用恒等传递函数，分量网屏逐项检查，nil接收者返回true和nil
// 入参: reader 同源Fork视图或备用阅读器，同源时优先使用以保证并发安全
// 返回: bool 是否恒等, error 函数解析或关闭错误
func (h *Halftone) IdentityTransfer(reader *Reader) (bool, error) {
	return h.identityTransferContext(context.Background(), reader)
}

// identityTransferContext 在取消上下文内检查网屏及其分量是否仅使用恒等传递函数
// 入参: ctx 取消上下文, reader 备用阅读器
// 返回: bool 是否恒等, error 引用、递归、关闭或取消错误
func (h *Halftone) identityTransferContext(ctx context.Context, reader *Reader) (bool, error) {
	var check func(*Halftone, *Reader, int) (bool, error)
	check = func(node *Halftone, r *Reader, depth int) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if node == nil {
			return true, nil
		}
		if depth >= 32 {
			return false, fmt.Errorf("halftone recursion limit exceeded")
		}
		if !r.ownsObject(node.reader, node.cache) {
			forked := node.reader.Fork(ForkOptions{})
			defer forked.Close()
			r = forked
		}
		if r == nil {
			return false, fmt.Errorf("missing halftone reader")
		}
		if r.isClosed() {
			return false, os.ErrClosed
		}
		if node.TransferFunction != nil {
			function, _, err := r.halftoneTransferContext(ctx, node)
			if err != nil {
				return false, err
			}
			if function != nil {
				return false, nil
			}
		}
		for _, part := range node.Components {
			identity, err := check(part, r, depth+1)
			if err != nil || !identity {
				return identity, err
			}
		}
		return true, nil
	}
	return check(h, reader, 0)
}

// component 选择原生分量网屏，缺省使用Default且禁止嵌套类型5
// 入参: colorant 原生分量名称
// 返回: *Halftone 分量网屏, error 定义错误
func (h *Halftone) component(colorant Name) (*Halftone, error) {
	if h == nil || h.Type != 5 {
		return h, nil
	}
	if h.Components["Default"] == nil || h.Components["Default"].Type == 5 {
		return nil, fmt.Errorf("invalid default halftone component")
	}
	part := h.Components[colorant]
	if part == nil {
		part = h.Components["Default"]
	}
	if part == nil || part.Type == 5 {
		return nil, fmt.Errorf("invalid halftone component")
	}
	return part, nil
}

// CompileHalftone 编译类型1、5、6、10和16网屏，名称优先匹配设备定义
// 入参: ctx 取消上下文, h 网屏定义, options 设备参数，默认单比特及百万像素网屏上限
// 返回: *HalftoneScreen 设备网屏，默认网屏返回空值, error 参数或函数错误
func (r *Reader) CompileHalftone(ctx context.Context, h *Halftone, options HalftoneOptions) (*HalftoneScreen, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid halftone context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	if h == nil {
		return nil, nil
	}
	if named := options.Named[string(h.Name)]; h.Name != nil && named != nil {
		h = named
	}
	if h.Type == 0 {
		return nil, nil
	}
	compound := h.Type == 5
	_, primary := transferChannel(options.Colorant)
	requireTransfer := compound && !primary && options.Colorant != ""
	if requireTransfer {
		if err := r.defaultColorantTransfer(ctx, h, options.Named); err != nil {
			return nil, err
		}
	}
	var err error
	h, err = h.component(options.Colorant)
	if err != nil {
		return nil, err
	}
	if compound {
		if named := options.Named[string(h.Name)]; h.Name != nil && named != nil {
			h = named
		}
	}
	if requireTransfer && h.Type != 0 && h.TransferFunction == nil {
		return nil, fmt.Errorf("missing nonprimary halftone transfer function")
	}
	transferReader := r
	if !r.ownsObject(h.reader, h.cache) {
		forked := h.reader.Fork(ForkOptions{})
		defer forked.Close()
		r = forked
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	return r.compileHalftone(ctx, h, options, transferReader, requireTransfer)
}

// compileHalftone 编译单分量阈值及传递函数，不保留阅读器或函数数据流
// 入参: ctx 取消上下文, h 单分量网屏, options 设备参数, transferReader 图形状态函数所属阅读器, requireTransfer 是否必需传递函数
// 返回: *HalftoneScreen 网屏, error 定义或计算错误
func (r *Reader) compileHalftone(ctx context.Context, h *Halftone, options HalftoneOptions, transferReader *Reader, requireTransfer bool) (*HalftoneScreen, error) {
	if h == nil || h.Type == 0 {
		return nil, nil
	}
	depth := options.Bits
	if depth == 0 {
		depth = 1
	}
	if depth < 1 || depth > 16 {
		return nil, fmt.Errorf("invalid halftone output depth")
	}
	limit := options.MaxCellPixels
	if limit == 0 {
		limit = 1 << 20
	}
	if limit < 1 {
		return nil, fmt.Errorf("invalid halftone cell limit")
	}
	s := &HalftoneScreen{width: h.Width, height: h.Height, width2: h.Width2, height2: h.Height2, xsign: 1, ysign: 1, levels: (1 << depth) - 1}
	if h.Type == 1 {
		if err := r.spotThresholds(ctx, s, h, options.Resolution, limit); err != nil {
			return nil, err
		}
	} else {
		if h.Type == 10 {
			s.width, s.height, s.width2, s.height2 = h.Xsquare, h.Xsquare, h.Ysquare, h.Ysquare
		} else if h.Type != 6 && h.Type != 16 {
			return nil, &UnsupportedError{Feature: fmt.Sprintf("halftone screen type %d", h.Type)}
		}
		if s.width < 1 || s.height < 1 {
			return nil, fmt.Errorf("invalid halftone first rectangle")
		}
		count, err := s.cellPixels(limit)
		if err != nil {
			return nil, err
		}
		if count != len(h.Thresholds) {
			return nil, fmt.Errorf("invalid halftone threshold count")
		}
		s.thresholds = append([]uint16(nil), h.Thresholds...)
	}
	for i, threshold := range s.thresholds {
		if threshold == 0 {
			s.thresholds[i] = 1
			if h.Type == 6 || h.Type == 10 {
				s.thresholds[i] = 257
			}
		}
	}
	if s.width2 != 0 {
		s.tiled = make(map[[2]uint64]uint16, len(s.thresholds))
		index := 0
		for _, rect := range [][3]int{{s.width, s.height, 0}, {s.width2, s.height2, s.height}} {
			for y := 0; y < rect[1]; y++ {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				for x := 0; x < rect[0]; x++ {
					if index&255 == 0 {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
					}
					s.tiled[s.tileKey(x, y+rect[2])] = s.thresholds[index]
					index++
				}
			}
		}
		if len(s.tiled) != len(s.thresholds) {
			return nil, fmt.Errorf("invalid halftone tiling")
		}
		s.thresholds = nil
	}
	if s.tiled != nil {
		n := uint64(s.width*s.height + s.width2*s.height2)
		x, y := halftoneModulo(options.Origin.X, n), halftoneModulo(options.Origin.Y, n)
		if s.xsign < 0 {
			x = halftonePhase(0, x, n)
		}
		if s.ysign < 0 {
			y = halftonePhase(0, y, n)
		}
		s.originKey = s.tileResidues(x, y)
	} else {
		s.originX, s.originY = halftoneModulo(options.Origin.X, uint64(s.width)), halftoneModulo(options.Origin.Y, uint64(s.height))
		if s.xsign < 0 {
			s.originX = halftonePhase(0, s.originX, uint64(s.width))
		}
		if s.ysign < 0 {
			s.originY = halftonePhase(0, s.originY, uint64(s.height))
		}
	}
	var value Object
	var err error
	overridden := false
	if h.TransferFunction != nil {
		value, err = r.Resolve(h.TransferFunction)
		if err != nil {
			return nil, err
		}
		overridden = value != nil
	}
	if !overridden && requireTransfer {
		return nil, fmt.Errorf("missing nonprimary halftone transfer function")
	}
	if overridden {
		transferReader = r
	} else {
		value, err = transferReader.Resolve(options.Transfer)
		if err != nil {
			return nil, err
		}
	}
	if functions, ok := value.(Array); ok {
		if overridden {
			return nil, fmt.Errorf("invalid halftone transfer function")
		}
		if len(functions) != 4 {
			return nil, fmt.Errorf("invalid transfer function count")
		}
		channel, _ := transferChannel(options.Colorant)
		value, err = transferReader.Resolve(functions[channel])
		if err != nil {
			return nil, err
		}
		if value == nil || value == Name("Default") {
			return nil, fmt.Errorf("invalid transfer function component")
		}
		if _, ok := value.(Array); ok {
			return nil, fmt.Errorf("invalid transfer function component")
		}
	}
	if value == Name("Default") && !overridden {
		value = nil
	}
	function, err := transferReader.readTransferFunctionContext(ctx, value)
	if err != nil {
		return nil, err
	}
	if function != nil {
		s.transfer = make([]uint16, 1<<16)
		for i := range s.transfer {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			value, err := function.Evaluate(float64(i)/65535, 0)
			if err != nil {
				return nil, fmt.Errorf("invalid halftone transfer result: %w", err)
			}
			s.transfer[i] = uint16(math.Round(value * 65535))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s, nil
}

// cellPixels 验证双矩形尺寸并在乘法前检查设备容量
// 入参: limit 最大像素数
// 返回: int 像素数, error 尺寸或容量错误
func (s *HalftoneScreen) cellPixels(limit int) (int, error) {
	count := 0
	for _, rect := range [][2]int{{s.width, s.height}, {s.width2, s.height2}} {
		if rect == [2]int{} {
			continue
		}
		if rect[0] < 1 || rect[1] < 1 || rect[0] > (limit-count)/rect[1] {
			return 0, fmt.Errorf("invalid or oversized halftone cell")
		}
		count += rect[0] * rect[1]
	}
	if count == 0 {
		return 0, fmt.Errorf("empty halftone cell")
	}
	return count, nil
}

// tileKey 将设备坐标映射到双矩形网格的整数格点商，避免斜角和负坐标接缝
// 入参: x 横向设备坐标, y 纵向设备坐标
// 返回: [2]uint64 格点标识
func (s *HalftoneScreen) tileKey(x, y int) [2]uint64 {
	n := uint64(s.width*s.height + s.width2*s.height2)
	xm, ym := halftoneModulo(x, n), halftoneModulo(y, n)
	return s.tileResidues(xm, ym)
}

// tileResidues 将坐标余数映射到双矩形格点商
// 入参: xm 横向余数, ym 纵向余数
// 返回: [2]uint64 格点标识
func (s *HalftoneScreen) tileResidues(xm, ym uint64) [2]uint64 {
	n := uint64(s.width*s.height + s.width2*s.height2)
	a := halftoneProduct(uint64(s.height)%n, xm, n)
	b := halftoneProduct(uint64(s.width2)%n, ym, n)
	u := (a + n - b) % n
	v := (halftoneProduct(uint64(s.height2)%n, xm, n) + halftoneProduct(uint64(s.width)%n, ym, n)) % n
	return [2]uint64{u, v}
}

// valid 判断网屏是否已完整编译且可用于安全量化
// 返回: bool 是否有效
func (s *HalftoneScreen) valid() bool {
	if s == nil || s.levels == 0 {
		return false
	}
	if s.tiled != nil {
		return s.width*s.height+s.width2*s.height2 > 0
	}
	return s.width > 0 && s.height > 0 && len(s.thresholds) >= s.width*s.height
}

// Quantize 在设备像素坐标量化单个加色分量，零值或无效网屏原样返回输入分量
// 入参: value 16位加色分量, x 设备横坐标, y 设备纵坐标
// 返回: uint16 量化后的16位设备分量
func (s *HalftoneScreen) Quantize(value uint16, x, y int) uint16 {
	if !s.valid() {
		return value
	}
	if s.xsign < 0 {
		x = ^x
	}
	if s.ysign < 0 {
		y = ^y
	}
	var threshold uint16
	if s.tiled != nil {
		key := s.tileKey(x, y)
		if s.originKey != [2]uint64{} {
			n := uint64(s.width*s.height + s.width2*s.height2)
			key[0], key[1] = halftonePhase(key[0], s.originKey[0], n), halftonePhase(key[1], s.originKey[1], n)
		}
		threshold = s.tiled[key]
	} else {
		xm, ym := halftoneModulo(x, uint64(s.width)), halftoneModulo(y, uint64(s.height))
		xm, ym = halftonePhase(xm, s.originX, uint64(s.width)), halftonePhase(ym, s.originY, uint64(s.height))
		threshold = s.thresholds[int(ym)*s.width+int(xm)]
	}
	return s.quantize(value, threshold)
}

// quantize 应用传递函数并按指定阈值选择设备等级
// 入参: value 加色分量, threshold 设备像素阈值
// 返回: uint16 归一化设备分量
func (s *HalftoneScreen) quantize(value, threshold uint16) uint16 {
	if s.transfer != nil {
		value = s.transfer[value]
	}
	scaled := uint64(value) * s.levels
	level, fraction := scaled/65535, scaled%65535
	if fraction >= uint64(threshold) {
		level++
	}
	return uint16((level*65535 + s.levels/2) / s.levels)
}

// QuantizeRow 量化一行加色分量，支持重叠缓冲区且不分配像素内存
// 入参: ctx 取消上下文, out 输出分量, values 源分量, x 起始设备横坐标, y 设备纵坐标
// 返回: error 取消、尺寸或坐标错误，取消时输出可能已部分更新
func (s *HalftoneScreen) QuantizeRow(ctx context.Context, out, values []uint16, x, y int) error {
	if ctx == nil {
		return fmt.Errorf("invalid halftone context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.valid() {
		return fmt.Errorf("missing halftone screen")
	}
	if len(out) != len(values) {
		return fmt.Errorf("invalid halftone row length")
	}
	if len(out) > 0 && x > math.MaxInt-(len(out)-1) {
		return fmt.Errorf("halftone row coordinate overflow")
	}
	copy(out, values)
	if s.tiled != nil {
		for i, value := range out {
			if i%256 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			out[i] = s.Quantize(value, x+i, y)
		}
		return ctx.Err()
	}
	if s.xsign < 0 {
		x = ^x
	}
	if s.ysign < 0 {
		y = ^y
	}
	xm := int(halftonePhase(halftoneModulo(x, uint64(s.width)), s.originX, uint64(s.width)))
	ym := int(halftonePhase(halftoneModulo(y, uint64(s.height)), s.originY, uint64(s.height)))
	row := s.thresholds[ym*s.width : (ym+1)*s.width]
	for i, value := range out {
		if i%256 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		out[i] = s.quantize(value, row[xm])
		xm += s.xsign
		if xm < 0 {
			xm = s.width - 1
		} else if xm == s.width {
			xm = 0
		}
	}
	return ctx.Err()
}

// Apply 对单个加色分量进行网屏化，保持原始设备坐标及子图边界
// 入参: ctx 取消上下文, source 16位连续分量图像
// 返回: *image.Gray16 网屏化图像, error 取消或空图像错误
func (s *HalftoneScreen) Apply(ctx context.Context, source *image.Gray16) (*image.Gray16, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid halftone context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, fmt.Errorf("missing halftone source")
	}
	if !s.valid() {
		return nil, fmt.Errorf("missing halftone screen")
	}
	width, height := source.Rect.Dx(), source.Rect.Dy()
	if source.Rect.Max.X < source.Rect.Min.X || source.Rect.Max.Y < source.Rect.Min.Y || width < 0 || height < 0 || width > math.MaxInt/2 || source.Stride < 0 || source.Stride < width*2 {
		return nil, fmt.Errorf("invalid halftone source layout")
	}
	if width > 0 && height > 0 && (len(source.Pix) < width*2 || height-1 > (len(source.Pix)-width*2)/source.Stride) {
		return nil, fmt.Errorf("truncated halftone source pixels")
	}
	result := image.NewGray16(source.Bounds())
	if width == 0 || height == 0 {
		return result, nil
	}
	for y := source.Rect.Min.Y; y < source.Rect.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sourceOffset, outputOffset := source.PixOffset(source.Rect.Min.X, y), result.PixOffset(result.Rect.Min.X, y)
		for x := source.Rect.Min.X; x < source.Rect.Max.X; x++ {
			value := binary.BigEndian.Uint16(source.Pix[sourceOffset:])
			binary.BigEndian.PutUint16(result.Pix[outputOffset:], s.Quantize(value, x, y))
			sourceOffset += 2
			outputOffset += 2
		}
	}
	return result, nil
}

// ReadSpotFunction 读取标准预定义名称、类型0采样或类型4计算器网点函数
// 入参: object 网点函数名称、数据流或间接引用
// 返回: *SpotFunction 网点函数, error 定义错误
func (r *Reader) ReadSpotFunction(object Object) (*SpotFunction, error) {
	return r.readSpotFunctionContext(context.Background(), object)
}

// readSpotFunctionContext 在取消上下文内读取预定义、采样或计算器网点函数
// 入参: ctx 取消上下文, object 网点函数名称、数据流或间接引用
// 返回: *SpotFunction 网点函数, error 定义或取消错误
func (r *Reader) readSpotFunctionContext(ctx context.Context, object Object) (*SpotFunction, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	if name, ok := value.(Name); ok {
		function, err := predefinedSpot(name)
		if err != nil {
			return nil, err
		}
		return &SpotFunction{value: func(x, y float64) (float64, error) { return function(x, y), nil }, cost: 1}, nil
	}
	stream, ok := value.(*Stream)
	if !ok || stream == nil {
		return nil, fmt.Errorf("invalid spot function stream")
	}
	kind, err := r.Resolve(stream.Dictionary["FunctionType"])
	if err != nil {
		return nil, err
	}
	if kind == Integer(0) {
		function, err := r.readSampledFunctionContext(ctx, stream, 2, 1)
		if err != nil {
			return nil, err
		}
		return &SpotFunction{value: func(x, y float64) (float64, error) {
			var result [1]float64
			function.evaluate([]float64{x, y}, result[:])
			return result[0], nil
		}, cost: 16}, nil
	}
	if kind != Integer(4) {
		return nil, fmt.Errorf("invalid two-input spot function type")
	}
	domain, err := r.numberArray(stream.Dictionary["Domain"], 4)
	if err != nil {
		return nil, err
	}
	rangeValues, err := r.numberArray(stream.Dictionary["Range"], 2)
	if err != nil {
		return nil, err
	}
	if !finiteFloats(domain) || !finiteFloats(rangeValues) || domain[0] > domain[1] || domain[2] > domain[3] || rangeValues[0] > rangeValues[1] {
		return nil, fmt.Errorf("invalid spot function bounds")
	}
	data, err := r.DecodeStreamContext(ctx, stream)
	if err != nil {
		return nil, err
	}
	program, err := compileCalculator(data)
	if err != nil {
		return nil, err
	}
	return &SpotFunction{value: func(x, y float64) (float64, error) {
		input := [2]float64{math.Max(domain[0], math.Min(domain[1], x)), math.Max(domain[2], math.Min(domain[3], y))}
		var output [1]float64
		if err := evaluateCalculator(program, input[:], output[:]); err != nil {
			return 0, err
		}
		return math.Max(rangeValues[0], math.Min(rangeValues[1], output[0])), nil
	}, cost: max(len(data), 16)}, nil
}

// Evaluate 求值网点函数，输入及输出限制到标准网点区间
// 入参: x 横向网点坐标, y 纵向网点坐标
// 返回: float64 网点排序值, error 非有限值或计算错误
func (f *SpotFunction) Evaluate(x, y float64) (float64, error) {
	if f == nil || f.value == nil {
		return 0, fmt.Errorf("missing spot function")
	}
	if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(y) || math.IsInf(y, 0) {
		return 0, fmt.Errorf("nonfinite spot coordinates")
	}
	value, err := f.value(math.Max(-1, math.Min(1, x)), math.Max(-1, math.Min(1, y)))
	if err != nil {
		return 0, err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("nonfinite spot result")
	}
	return math.Max(-1, math.Min(1, value)), nil
}

// spotThresholds 按网点函数排序设备像素，精确模式使用16倍边长的超网格
// 入参: ctx 取消上下文, s 输出网屏, h 网点定义, resolution 设备分辨率, limit 像素上限
// 返回: error 设备参数、容量或函数错误
func (r *Reader) spotThresholds(ctx context.Context, s *HalftoneScreen, h *Halftone, resolution float64, limit int) error {
	if resolution <= 0 || math.IsInf(resolution, 0) || math.IsNaN(resolution) || h.Frequency <= 0 || math.IsInf(h.Frequency, 0) || math.IsNaN(h.Frequency) || math.IsInf(h.Angle, 0) || math.IsNaN(h.Angle) {
		return fmt.Errorf("invalid spot screen device parameters")
	}
	factor := 1.0
	if h.AccurateScreens {
		factor = 16
	}
	angle := math.Mod(h.Angle, 360) * math.Pi / 180
	length := resolution / h.Frequency * factor
	a, b := math.Round(length*math.Cos(angle)), math.Round(length*math.Sin(angle))
	if math.IsInf(length, 0) || math.Abs(a) > math.Sqrt(float64(limit)) || math.Abs(b) > math.Sqrt(float64(limit)) {
		return fmt.Errorf("oversized spot screen cell")
	}
	s.width, s.height = int(math.Abs(a)), int(math.Abs(a))
	s.width2, s.height2 = int(math.Abs(b)), int(math.Abs(b))
	count, err := s.cellPixels(limit)
	if err != nil {
		return err
	}
	if a < 0 || a == 0 && b > 0 {
		s.xsign = -1
	}
	if b > 0 || b == 0 && a < 0 {
		s.ysign = -1
	}
	function, err := r.readSpotFunctionContext(ctx, h.SpotFunction)
	if err != nil {
		return err
	}
	samples := make([]struct {
		index int
		value float64
	}, 0, count)
	stepCost := max(function.cost, 1)
	work := 0
	for _, rect := range [][3]int{{s.width, s.height, 0}, {s.width2, s.height2, s.height}} {
		for y := 0; y < rect[1]; y++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			for x := 0; x < rect[0]; x++ {
				if work >= 256 {
					work = 0
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				px, py := float64(x)+0.5, float64(y+rect[2])+0.5
				u := (float64(s.width)*px - float64(s.width2)*py) / float64(count) * factor
				v := (float64(s.width2)*px + float64(s.width)*py) / float64(count) * factor * float64(s.xsign*s.ysign)
				u, v = u-math.Floor(u), v-math.Floor(v)
				value, err := function.Evaluate(2*u-1, 2*v-1)
				if err != nil {
					return err
				}
				samples = append(samples, struct {
					index int
					value float64
				}{len(samples), value})
				work += stepCost
			}
		}
	}
	sort.Slice(samples, func(i, j int) bool {
		if samples[i].value == samples[j].value {
			return samples[i].index < samples[j].index
		}
		return samples[i].value < samples[j].value
	})
	s.thresholds = make([]uint16, count)
	for rank, sample := range samples {
		hi, lo := bits.Mul64(uint64(rank+1), 65535)
		value, remainder := bits.Div64(hi, lo, uint64(count))
		if remainder != 0 {
			value++
		}
		s.thresholds[sample.index] = uint16(value)
	}
	return nil
}
