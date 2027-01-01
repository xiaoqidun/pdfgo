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
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sort"
	"sync/atomic"
)

// maxICCProcessElements 限制ICC多阶段处理变换的最大元素数
const maxICCProcessElements = 64

// maxICCProcessBudget 限制单次ICC多阶段处理变换求值的最大运算预算，防止高维CLUT或重复阶段耗尽CPU
const maxICCProcessBudget = 4096

// ColorantGroup 保存只读组混合空间和输出设备，过程色转换不改变原生专色身份
type ColorantGroup struct {
	Space  *ColorSpace
	Device *ColorantDevice
}

// ColorantGroupCompositor 保存只读组合成参数，复用空间校验和通道布局
type ColorantGroupCompositor struct {
	components, targetComponents int
	spots                        int
	sameSpace                    bool
	mode                         Name
	converter                    ColorConverter
}

// ColorantPixel 保存非预乘过程色及专色，所有通道共用Alpha、Shape和Effect
// Effect为不含初始背景的累计透明度，隔离组使用零透明度初值
type ColorantPixel struct {
	Values []float64
	Alpha  float64
	Shape  float64
	Effect float64
}

// iccProcessElements 保存ICC浮点多阶段变换
type iccProcessElements struct {
	input, output, channels int
	elements                []iccProcessElement
}

// iccProcessElement 保存曲线组、矩阵、查找表或扩展占位元素
type iccProcessElement struct {
	kind          string
	input, output int
	curves        []iccSegmentedCurve
	values        []float64
	grid          []int
}

// iccSegmentedCurve 保存覆盖整个浮点定义域的分段曲线
type iccSegmentedCurve struct {
	breaks   []float64
	segments []iccCurveSegment
}

// iccCurveSegment 保存公式或采样段，采样起值取自前段
type iccCurveSegment struct {
	function              uint16
	parameters, samples   []float64
	lower, upper, initial float64
}

// ColorantProcess 保存完全原生的过程通道映射，不包含备用色或独立专色
// 创建后可并发复用，不持有调用方浓度缓冲
type ColorantProcess struct {
	inputs     [4]int
	components int
	complement bool
	alternate  bool
}

// transferLUT 保存TransferFunction预计算的256x3不可变RGB查找表
type transferLUT struct {
	r [256]uint8
	g [256]uint8
	b [256]uint8
}

// TransferFunction 保存红、绿、蓝及灰度的传递函数，可独立于阅读器并发求值
// 输入输出均按加色分量解释，空值表示恒等设备默认值
type TransferFunction struct {
	functions [4]*ColorFunction
	cachedLUT atomic.Pointer[transferLUT]
}

// overprintComponent 移除兼容套印隐式非隔离组的背景贡献，保留未标记通道
// 入参: backdrop 背景分量, alpha 背景透明度, white 无色料值
// 返回: float64 供当前混合模式使用的组分量
func overprintComponent(backdrop, alpha, white float64) float64 {
	if alpha == 0 {
		return white
	}
	if alpha == 1 {
		return backdrop
	}
	return alpha*backdrop + (1-alpha)*white
}

// compositeComponent 按非预乘透明公式合成一个已校验分量
// 入参: backdrop 背景值, source 源值, blend 混合值, backdropAlpha 背景透明度, sourceAlpha 源透明度, alpha 结果透明度
// 返回: float64 单位结果
func compositeComponent(backdrop, source, blend, backdropAlpha, sourceAlpha, alpha float64) float64 {
	if sourceAlpha == 1 && blend == source {
		return source
	}
	return math.Max(0, math.Min(1, ((1-sourceAlpha)*backdropAlpha*backdrop+sourceAlpha*((1-backdropAlpha)*source+backdropAlpha*blend))/alpha))
}

// blendLuminosity 计算非分离混合的加色亮度
// 入参: c 加色分量
// 返回: float64 亮度
func blendLuminosity(c [4]float64) float64 { return .3*c[0] + .59*c[1] + .11*c[2] }

// blendSaturation 计算非分离混合的加色饱和度
// 入参: c 加色分量
// 返回: float64 饱和度
func blendSaturation(c [4]float64) float64 {
	return math.Max(c[0], math.Max(c[1], c[2])) - math.Min(c[0], math.Min(c[1], c[2]))
}

// blendSetSaturation 保持分量顺序并调整饱和度
// 入参: c 加色分量, saturation 目标饱和度
// 返回: [4]float64 调整后分量
func blendSetSaturation(c [4]float64, saturation float64) [4]float64 {
	minimum := math.Min(c[0], math.Min(c[1], c[2]))
	span := blendSaturation(c)
	for i := 0; i < 3; i++ {
		if span == 0 {
			c[i] = 0
		} else {
			c[i] = (c[i] - minimum) * saturation / span
		}
	}
	return c
}

// blendSetLuminosity 调整亮度并按PDF规则压缩超界分量
// 入参: c 加色分量, luminosity 目标亮度
// 返回: [4]float64 调整后分量
func blendSetLuminosity(c [4]float64, luminosity float64) [4]float64 {
	delta := luminosity - blendLuminosity(c)
	for i := 0; i < 3; i++ {
		c[i] += delta
	}
	minimum, maximum := math.Min(c[0], math.Min(c[1], c[2])), math.Max(c[0], math.Max(c[1], c[2]))
	if minimum < 0 {
		for i := 0; i < 3; i++ {
			c[i] = luminosity + (c[i]-luminosity)*luminosity/(luminosity-minimum)
		}
	}
	if maximum > 1 {
		for i := 0; i < 3; i++ {
			c[i] = luminosity + (c[i]-luminosity)*(1-luminosity)/(maximum-luminosity)
		}
	}
	return c
}

// separableBlend 计算已校验模式的标准加色混合值
// 入参: backdrop 背景分量, source 源分量, mode 混合模式
// 返回: float64 混合分量
func separableBlend(backdrop, source float64, mode Name) float64 {
	switch mode {
	case "Multiply":
		return backdrop * source
	case "Screen":
		return backdrop + source - backdrop*source
	case "Overlay":
		if backdrop <= .5 {
			return 2 * backdrop * source
		}
		return 1 - 2*(1-backdrop)*(1-source)
	case "Darken":
		return math.Min(backdrop, source)
	case "Lighten":
		return math.Max(backdrop, source)
	case "ColorDodge":
		if backdrop == 0 {
			return 0
		}
		if source == 1 {
			return 1
		}
		return math.Min(1, backdrop/(1-source))
	case "ColorBurn":
		if backdrop == 1 {
			return 1
		}
		if source == 0 {
			return 0
		}
		return 1 - math.Min(1, (1-backdrop)/source)
	case "HardLight":
		if source <= .5 {
			return 2 * backdrop * source
		}
		return 1 - 2*(1-backdrop)*(1-source)
	case "SoftLight":
		if source <= .5 {
			return backdrop - (1-2*source)*backdrop*(1-backdrop)
		}
		d := math.Sqrt(backdrop)
		if backdrop <= .25 {
			d = ((16*backdrop-12)*backdrop + 4) * backdrop
		}
		return backdrop + (2*source-1)*(d-backdrop)
	case "Difference":
		return math.Abs(backdrop - source)
	case "Exclusion":
		return backdrop + source - 2*backdrop*source
	}
	return source
}

// NewColorantGroup 建立组混合定义，不将设备专色转换为组过程色
// 入参: space 组空间，nil继承设备或使用设备RGB, device 输出设备，nil仅处理过程色
// 返回: *ColorantGroup 组定义, error 空间或设备错误
func NewColorantGroup(space *ColorSpace, device *ColorantDevice) (*ColorantGroup, error) {
	if space == nil {
		space = &ColorSpace{Model: "DeviceRGB"}
		if device != nil {
			space = device.space
		}
	}
	group := &ColorantGroup{Space: space, Device: device}
	if err := group.validate("Normal"); err != nil {
		return nil, err
	}
	return group, nil
}

// colorantUnit 判断透明参数或色料值是否在有限单位范围
// 入参: value 待校验值
// 返回: bool 是否有效
func colorantUnit(value float64) bool {
	return value >= 0 && value <= 1
}

// colorantPremultiplied 读取预乘分量，透明颜色不参与计算
// 入参: pixel 像素, component 通道下标
// 返回: float64 预乘分量
func colorantPremultiplied(pixel ColorantPixel, component int) float64 {
	if pixel.Alpha == 0 {
		return 0
	}
	return pixel.Values[component] * pixel.Alpha
}

// colorantGroupComponent 移除初始背景贡献并还原单位组颜色
// 入参: initial 初始背景, result 累计结果, component 通道下标
// 返回: float64 组分量
func colorantGroupComponent(initial, result ColorantPixel, component int) float64 {
	if initial.Alpha == 0 && result.Alpha == result.Effect {
		return result.Values[component]
	}
	return math.Max(0, math.Min(1, (colorantPremultiplied(result, component)-colorantPremultiplied(initial, component)*(1-result.Effect))/result.Effect))
}

// colorantSpotBlend 按减色规则混合专色，指定模式按标准替换为Normal
// 入参: backdrop 背景浓度, source 源浓度, mode 过程色混合模式
// 返回: float64 专色混合浓度
func colorantSpotBlend(backdrop, source float64, mode Name) float64 {
	switch mode {
	case "", "Normal", "Compatible", "Difference", "Exclusion", "Hue", "Saturation", "Color", "Luminosity":
		return source
	}
	return 1 - separableBlend(1-backdrop, 1-source, mode)
}

// parseICCProcessElements 按ICC.1第10.16节读取浮点多阶段变换
// 入参: data 标签数据
// 返回: *iccProcessElements 变换, error 格式或类型错误
func parseICCProcessElements(data []byte) (*iccProcessElements, error) {
	if len(data) < 16 || string(data[:4]) != "mpet" {
		return nil, fmt.Errorf("invalid ICC process header")
	}
	s := &iccProcessElements{input: int(binary.BigEndian.Uint16(data[8:])), output: int(binary.BigEndian.Uint16(data[10:]))}
	if s.input == 0 || s.output == 0 {
		return nil, fmt.Errorf("invalid ICC process channels")
	}
	count := uint64(binary.BigEndian.Uint32(data[12:]))
	if count > maxICCProcessElements {
		return nil, fmt.Errorf("ICC process element count exceeds limit")
	}
	blocks, err := iccProcessBlocks(data, 16, count)
	if err != nil {
		return nil, err
	}
	channels := s.input
	s.channels = max(s.input, s.output)
	shared := make(map[*byte]iccProcessElement)
	budget := 0
	for _, block := range blocks {
		e, found := shared[&block[0]]
		if !found {
			e, err = parseICCProcessElement(block)
			if err != nil {
				return nil, err
			}
			shared[&block[0]] = e
		}
		if e.input != channels {
			return nil, fmt.Errorf("inconsistent ICC process channels")
		}
		cost := e.evalCost()
		if cost <= 0 || cost > maxICCProcessBudget-budget {
			return nil, fmt.Errorf("ICC process evaluation complexity exceeds limit")
		}
		budget += cost
		channels = e.output
		s.channels = max(s.channels, channels)
		s.elements = append(s.elements, e)
	}
	if channels != s.output {
		return nil, fmt.Errorf("inconsistent ICC process output")
	}
	return s, nil
}

// iccProcessBlocks 校验位置表和共享数据边界，拒绝部分重叠
// 入参: data 容器数据, start 位置表起点, count 数据块数
// 返回: [][]byte 顺序数据块, error 边界错误
func iccProcessBlocks(data []byte, start int, count uint64) ([][]byte, error) {
	if count == 0 || count > uint64(len(data)-start)/8 {
		return nil, fmt.Errorf("invalid ICC process position table")
	}
	end := uint64(start) + 8*count
	positions := make([][2]uint64, int(count))
	blocks := make([][]byte, int(count))
	for n := range blocks {
		entry := data[start+8*n:]
		offset, size := uint64(binary.BigEndian.Uint32(entry)), uint64(binary.BigEndian.Uint32(entry[4:]))
		if offset < end || offset%4 != 0 || offset > uint64(len(data)) || size < 12 || size > uint64(len(data))-offset {
			return nil, fmt.Errorf("invalid ICC process bounds")
		}
		positions[n] = [2]uint64{offset, offset + size}
		blocks[n] = data[offset : offset+size]
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i][0] < positions[j][0] })
	for n := 1; n < len(positions); n++ {
		if positions[n][0] < positions[n-1][1] && positions[n] != positions[n-1] {
			return nil, fmt.Errorf("overlapping ICC process data")
		}
	}
	return blocks, nil
}

// parseICCProcessElement 读取单个浮点处理元素
// 入参: data 元素数据
// 返回: iccProcessElement 元素, error 格式或类型错误
func parseICCProcessElement(data []byte) (iccProcessElement, error) {
	e := iccProcessElement{kind: string(data[:4]), input: int(binary.BigEndian.Uint16(data[8:])), output: int(binary.BigEndian.Uint16(data[10:]))}
	if e.input == 0 || e.output == 0 {
		return e, fmt.Errorf("invalid ICC process element channels")
	}
	var err error
	switch e.kind {
	case "cvst":
		if e.input != e.output {
			return e, fmt.Errorf("invalid ICC curve set channels")
		}
		blocks, err := iccProcessBlocks(data, 12, uint64(e.input))
		if err != nil {
			return e, err
		}
		e.curves = make([]iccSegmentedCurve, e.input)
		shared := make(map[*byte]iccSegmentedCurve)
		for n, block := range blocks {
			curve, found := shared[&block[0]]
			if !found {
				curve, err = parseICCSegmentedCurve(block)
				if err != nil {
					return e, err
				}
				shared[&block[0]] = curve
			}
			e.curves[n] = curve
		}
	case "matf":
		e.values, err = iccFloatNumbers(data[12:], uint64(e.output)*(uint64(e.input)+1))
	case "clut":
		if e.input > 16 || len(data) < 28 {
			return e, fmt.Errorf("invalid ICC process grid header")
		}
		count := uint64(e.output)
		e.grid = make([]int, e.input)
		for n := range e.grid {
			e.grid[n] = int(data[12+n])
			if e.grid[n] < 2 || count > uint64(len(data)-28)/4/uint64(e.grid[n]) {
				return e, fmt.Errorf("invalid ICC process grid dimensions")
			}
			count *= uint64(e.grid[n])
		}
		e.values, err = iccFloatNumbers(data[28:], count)
	case "bACS", "eACS":
		if e.input != e.output || len(data) < 16 {
			return e, fmt.Errorf("invalid ICC process expansion element")
		}
	default:
		return e, &UnsupportedError{Feature: "ICC process element " + e.kind}
	}
	return e, err
}

// iccFloatNumbers 读取有限的IEEE754单精度数据
// 入参: data 数据, count 分量数
// 返回: []float64 分量, error 长度或数值错误
func iccFloatNumbers(data []byte, count uint64) ([]float64, error) {
	if count > uint64(len(data))/4 {
		return nil, fmt.Errorf("truncated ICC floating point data")
	}
	values := make([]float64, int(count))
	for n := range values {
		values[n] = float64(math.Float32frombits(binary.BigEndian.Uint32(data[4*n:])))
		if math.IsNaN(values[n]) || math.IsInf(values[n], 0) {
			return nil, fmt.Errorf("invalid ICC floating point value")
		}
	}
	return values, nil
}

// parseICCSegmentedCurve 读取ICC浮点曲线和不递减断点
// 入参: data 曲线数据
// 返回: iccSegmentedCurve 曲线, error 格式错误
func parseICCSegmentedCurve(data []byte) (iccSegmentedCurve, error) {
	var c iccSegmentedCurve
	if len(data) < 12 || string(data[:4]) != "curf" {
		return c, fmt.Errorf("invalid ICC segmented curve header")
	}
	count := int(binary.BigEndian.Uint16(data[8:]))
	if count == 0 || count-1 > (len(data)-12)/4 {
		return c, fmt.Errorf("invalid ICC segmented curve count")
	}
	var err error
	c.breaks, err = iccFloatNumbers(data[12:], uint64(count-1))
	if err != nil {
		return c, err
	}
	for n := 1; n < len(c.breaks); n++ {
		if c.breaks[n] < c.breaks[n-1] {
			return c, fmt.Errorf("invalid ICC curve break points")
		}
	}
	data = data[12+4*(count-1):]
	for n := 0; n < count; n++ {
		if len(data) < 12 {
			return c, fmt.Errorf("truncated ICC curve segment")
		}
		s := iccCurveSegment{lower: math.Inf(-1), upper: math.Inf(1)}
		if n > 0 {
			s.lower = c.breaks[n-1]
		}
		if n < count-1 {
			s.upper = c.breaks[n]
		}
		length := 12
		switch string(data[:4]) {
		case "parf":
			s.function = binary.BigEndian.Uint16(data[8:])
			counts := [...]uint64{4, 5, 5}
			if int(s.function) >= len(counts) {
				return c, &UnsupportedError{Feature: "ICC curve segment function"}
			}
			s.parameters, err = iccFloatNumbers(data[12:], counts[s.function])
			length += 4 * int(counts[s.function])
		case "samf":
			if n == 0 || n == count-1 {
				return c, fmt.Errorf("sampled ICC curve endpoint segment")
			}
			size := uint64(binary.BigEndian.Uint32(data[8:]))
			if size == 0 {
				return c, fmt.Errorf("empty ICC curve sample segment")
			}
			s.samples, err = iccFloatNumbers(data[12:], size)
			if err == nil {
				length += 4 * int(size)
				s.initial = c.segments[n-1].evaluate(s.lower)
				if math.IsNaN(s.initial) || math.IsInf(s.initial, 0) || math.Abs(s.initial) > math.MaxFloat32 {
					return c, fmt.Errorf("undefined ICC curve sample start")
				}
			}
		default:
			return c, &UnsupportedError{Feature: "ICC curve segment " + string(data[:4])}
		}
		if err != nil {
			return c, err
		}
		c.segments = append(c.segments, s)
		data = data[length:]
	}
	return c, nil
}

// transferChannel 区分标准主色通道及非主色的灰度回退
// 入参: colorant 原生分量名称
// 返回: int 传递通道, bool 是否标准主色
func transferChannel(colorant Name) (int, bool) {
	switch colorant {
	case "Red", "Cyan":
		return 0, true
	case "Green", "Magenta":
		return 1, true
	case "Blue", "Yellow":
		return 2, true
	case "Gray", "Black":
		return 3, true
	}
	return 3, false
}

// rgbLUT 无锁懒构建并复用256x3不可变RGB查找表，消除重复求值
// 返回: *transferLUT 只读查找表指针
func (f *TransferFunction) rgbLUT() *transferLUT {
	if cached := f.cachedLUT.Load(); cached != nil {
		return cached
	}
	built := new(transferLUT)
	for i := range 256 {
		v := float64(i) / 255.0
		if out, err := f.Evaluate(v, 0); err == nil {
			built.r[i] = uint8(math.Round(clampUnit(out) * 255))
		} else {
			built.r[i] = uint8(i)
		}
		if out, err := f.Evaluate(v, 1); err == nil {
			built.g[i] = uint8(math.Round(clampUnit(out) * 255))
		} else {
			built.g[i] = uint8(i)
		}
		if out, err := f.Evaluate(v, 2); err == nil {
			built.b[i] = uint8(math.Round(clampUnit(out) * 255))
		} else {
			built.b[i] = uint8(i)
		}
	}
	if f.cachedLUT.CompareAndSwap(nil, built) {
		return built
	}
	return f.cachedLUT.Load()
}

// Blend 按PDF标准混合同空间单位分量，四色在加色补色中计算，不执行空间转换
// 入参: backdrop 背景分量, source 源分量, mode 标准混合模式
// 返回: [4]float64 混合分量, error 空间、分量或模式错误
func (s *ColorSpace) Blend(backdrop, source []float64, mode Name) ([4]float64, error) {
	if err := s.validateBlend(mode); err != nil {
		return [4]float64{}, err
	}
	if err := s.validate(backdrop); err != nil {
		return [4]float64{}, err
	}
	if err := s.validate(source); err != nil {
		return [4]float64{}, err
	}
	var b, c [4]float64
	copy(b[:], backdrop)
	copy(c[:], source)
	return s.blend(b, c, mode), nil
}

// Composite 按PDF基本透明公式合成非预乘分量，透明颜色不参与求值，不处理组挖空或套印
// 入参: backdrop 背景分量, source 源分量, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 标准混合模式
// 返回: [4]float64 结果分量, float64 结果透明度, error 空间、分量、透明度或模式错误
func (s *ColorSpace) Composite(backdrop, source []float64, backdropAlpha, sourceAlpha float64, mode Name) ([4]float64, float64, error) {
	return s.composite(backdrop, source, backdropAlpha, sourceAlpha, mode, nil)
}

// CompositeOverprint 按兼容套印的隐式组规则合成基本对象，通道选择由源空间和套印模式决定
// 入参: backdrop 背景分量, source 源分量, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 当前混合模式, marked 已按套印规则选定的通道
// 返回: [4]float64 结果分量, float64 结果透明度, error 空间、分量、透明度、模式或通道错误
func (s *ColorSpace) CompositeOverprint(backdrop, source []float64, backdropAlpha, sourceAlpha float64, mode Name, marked []bool) ([4]float64, float64, error) {
	if s == nil || len(marked) != s.Components() {
		return [4]float64{}, 0, fmt.Errorf("invalid overprint component mask")
	}
	return s.composite(backdrop, source, backdropAlpha, sourceAlpha, mode, marked)
}

// composite 统一基本透明合成和兼容套印，不将未标记通道的值作为有效源颜色
// 入参: backdrop 背景分量, source 源分量, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 混合模式, marked 套印通道，nil执行普通合成
// 返回: [4]float64 结果分量, float64 结果透明度, error 定义或数值错误
func (s *ColorSpace) composite(backdrop, source []float64, backdropAlpha, sourceAlpha float64, mode Name, marked []bool) ([4]float64, float64, error) {
	var b, c [4]float64
	if err := s.validateBlend(mode); err != nil {
		return b, 0, err
	}
	if len(backdrop) != s.Components() || len(source) != s.Components() {
		return b, 0, fmt.Errorf("invalid compositing component count")
	}
	for _, alpha := range [...]float64{backdropAlpha, sourceAlpha} {
		if math.IsNaN(alpha) || math.IsInf(alpha, 0) || alpha < 0 || alpha > 1 {
			return b, 0, fmt.Errorf("invalid compositing alpha")
		}
	}
	if backdropAlpha != 0 {
		if err := s.validate(backdrop); err != nil {
			return b, 0, err
		}
		copy(b[:], backdrop)
	}
	if sourceAlpha != 0 {
		copy(c[:], source)
		if marked != nil {
			white := 1.0
			if s.Model == "DeviceCMYK" {
				white = 0
			}
			for i, mark := range marked {
				if !mark {
					c[i] = overprintComponent(b[i], backdropAlpha, white)
				}
			}
		}
		if err := s.validate(c[:s.Components()]); err != nil {
			return [4]float64{}, 0, err
		}
	}
	if sourceAlpha == 0 {
		return b, backdropAlpha, nil
	}
	values, alpha := s.compositeValues(b, c, backdropAlpha, sourceAlpha, mode)
	return values, alpha, nil
}

// compositeValues 合成已校验的非预乘颜色，不重复校验组内逐像素分量
// 入参: backdrop 背景值, source 源值, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 已校验模式
// 返回: [4]float64 结果分量, float64 结果透明度
func (s *ColorSpace) compositeValues(backdrop, source [4]float64, backdropAlpha, sourceAlpha float64, mode Name) ([4]float64, float64) {
	if backdropAlpha == 0 {
		return source, sourceAlpha
	}
	blend := s.blend(backdrop, source, mode)
	alpha := sourceAlpha + backdropAlpha*(1-sourceAlpha)
	for i, components := 0, s.Components(); i < components; i++ {
		backdrop[i] = compositeComponent(backdrop[i], source[i], blend[i], backdropAlpha, sourceAlpha, alpha)
	}
	return backdrop, alpha
}

// validateBlend 校验标准模式和混合模型，不将源Lab或特殊备用色作为混合空间
// 入参: mode 混合模式
// 返回: error 空间或模式错误
func (s *ColorSpace) validateBlend(mode Name) error {
	if s == nil || s.Components() == 0 {
		return fmt.Errorf("invalid blending color space")
	}
	if s.profile != nil && atomic.LoadUint32(&s.blending) == 0 {
		if err := s.profile.validateBlending(); err != nil {
			return err
		}
		atomic.StoreUint32(&s.blending, 1)
	}
	switch mode {
	case "", "Normal", "Compatible", "Multiply", "Screen", "Overlay", "Darken", "Lighten", "ColorDodge", "ColorBurn", "HardLight", "SoftLight", "Difference", "Exclusion", "Hue", "Saturation", "Color", "Luminosity":
		return nil
	}
	return &UnsupportedError{Feature: "blend mode " + string(mode)}
}

// blend 计算已校验分量的混合值，灰度和四色保留标准非分离规则
// 入参: backdrop 背景分量, source 源分量, mode 混合模式
// 返回: [4]float64 混合分量
func (s *ColorSpace) blend(backdrop, source [4]float64, mode Name) [4]float64 {
	if mode == "" || mode == "Normal" || mode == "Compatible" {
		return source
	}
	nonseparable := mode == "Hue" || mode == "Saturation" || mode == "Color" || mode == "Luminosity"
	if nonseparable {
		if s.Model == "DeviceGray" {
			if mode == "Luminosity" {
				return source
			}
			return backdrop
		}
		b, c := backdrop, source
		if s.Model == "DeviceCMYK" {
			for i := 0; i < 3; i++ {
				b[i], c[i] = 1-b[i], 1-c[i]
			}
		}
		result := b
		switch mode {
		case "Hue":
			result = blendSetLuminosity(blendSetSaturation(c, blendSaturation(b)), blendLuminosity(b))
		case "Saturation":
			result = blendSetLuminosity(blendSetSaturation(b, blendSaturation(c)), blendLuminosity(b))
		case "Color":
			result = blendSetLuminosity(c, blendLuminosity(b))
		case "Luminosity":
			result = blendSetLuminosity(b, blendLuminosity(c))
		}
		if s.Model == "DeviceCMYK" {
			for i := 0; i < 3; i++ {
				result[i] = 1 - result[i]
			}
			result[3] = backdrop[3]
			if mode == "Luminosity" {
				result[3] = source[3]
			}
		}
		return result
	}
	var result [4]float64
	for i, components := 0, s.Components(); i < components; i++ {
		b, c := backdrop[i], source[i]
		if s.Model == "DeviceCMYK" {
			b, c = 1-b, 1-c
		}
		result[i] = separableBlend(b, c, mode)
		if s.Model == "DeviceCMYK" {
			result[i] = 1 - result[i]
		}
	}
	return result
}

// Components 返回组过程色及设备专色的总分量数
// 返回: int 分量数，无效定义为零
func (g *ColorantGroup) Components() int {
	if g == nil || g.Space == nil {
		return 0
	}
	return g.Space.Components() + len(g.spots())
}

// Resolve 在组空间求值源画刷，软遮罩不保留原生专色
// 入参: source 只读源色料及浓度, intent 渲染意图, softMask 是否用于软遮罩组
// 返回: ColorantResult 组过程色、原生专色及备用色, error 定义或变换错误
func (g *ColorantGroup) Resolve(source *ColorantPaint, intent Name, softMask bool) (ColorantResult, error) {
	if g == nil || g.Space == nil || source == nil {
		return ColorantResult{}, fmt.Errorf("invalid colorant group source")
	}
	return source.Space.ResolveInGroup(source.Tints, g.Device, g.Space, intent, softMask)
}

// Composite 在组空间合成过程色和独立专色，未指定通道按无色料计算
// 入参: out 输出缓冲，可与backdrop相同, backdrop 非预乘背景, source 已在组空间求值的色料, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 混合模式
// 返回: float64 结果透明度, error 定义或数值错误，错误时不修改输出
func (g *ColorantGroup) Composite(out, backdrop []float64, source ColorantResult, backdropAlpha, sourceAlpha float64, mode Name) (float64, error) {
	return g.composite(out, backdrop, source, backdropAlpha, sourceAlpha, mode, false)
}

// CompositeOverprint 在组空间应用基本对象兼容套印，不将此规则用于整组结果
// 入参: out 输出缓冲，可与backdrop相同, backdrop 非预乘背景, source 已选择套印通道的色料, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 混合模式
// 返回: float64 结果透明度, error 定义或数值错误，错误时不修改输出
func (g *ColorantGroup) CompositeOverprint(out, backdrop []float64, source ColorantResult, backdropAlpha, sourceAlpha float64, mode Name) (float64, error) {
	return g.composite(out, backdrop, source, backdropAlpha, sourceAlpha, mode, true)
}

// CompositeGroup 移除组初始背景后合成到父组，专色只参与混合而不参与空间转换
// 入参: target 父组累计结果, initial 源组初始背景, result 源组累计结果, source 源组定义, opacity 组不透明度及蒙版乘积, mode 混合模式, intent 渲染意图, conversion 设备转换函数
// 返回: error 定义或数值错误，错误时不修改输出；非隔离组须继承父空间
func (g *ColorantGroup) CompositeGroup(target *ColorantPixel, initial, result ColorantPixel, source *ColorantGroup, opacity float64, mode, intent Name, conversion ColorConversion) error {
	compositor, err := g.PrepareGroup(source, mode, intent, conversion)
	if err != nil {
		return err
	}
	return compositor.Composite(target, initial, result, opacity)
}

// PrepareGroup 校验跨组混合定义，逐像素复用过程空间和原生专色布局
// 入参: source 源组定义, mode 混合模式, intent 渲染意图, conversion 设备转换函数
// 返回: ColorantGroupCompositor 只读合成器, error 空间、模式或设备错误
func (g *ColorantGroup) PrepareGroup(source *ColorantGroup, mode, intent Name, conversion ColorConversion) (ColorantGroupCompositor, error) {
	if err := g.validate(mode); err != nil {
		return ColorantGroupCompositor{}, err
	}
	if err := source.validate("Normal"); err != nil {
		return ColorantGroupCompositor{}, err
	}
	if !g.sameDevice(source) {
		return ColorantGroupCompositor{}, fmt.Errorf("mismatched group spot colorants")
	}
	converter, err := g.Space.PrepareConversion(source.Space, intent, conversion)
	if err != nil {
		return ColorantGroupCompositor{}, err
	}
	return ColorantGroupCompositor{components: source.Space.Components(), targetComponents: g.Space.Components(), spots: len(g.spots()), sameSpace: converter.same, mode: mode, converter: converter}, nil
}

// Composite 将已准备的源组结果合成到父组，错误时不修改当前输出
// 入参: target 父组结果, initial 源组初始背景, result 源组累计结果, opacity 组不透明度及蒙版乘积
// 返回: error 分量、透明度或空间转换错误
func (c *ColorantGroupCompositor) Composite(target *ColorantPixel, initial, result ColorantPixel, opacity float64) error {
	if c == nil || !c.converter.ready {
		return fmt.Errorf("invalid group compositor")
	}
	space := &c.converter.destination
	if !colorantUnit(opacity) || target == nil {
		return fmt.Errorf("invalid group opacity or target")
	}
	if err := target.validate(c.targetComponents + c.spots); err != nil {
		return err
	}
	if err := initial.validateColor(c.components + c.spots); err != nil {
		return err
	}
	if err := result.validate(c.components + c.spots); err != nil {
		return err
	}
	if initial.Alpha != 0 && !c.sameSpace {
		return fmt.Errorf("non-isolated colorant group must inherit parent space")
	}
	alpha := result.Effect * opacity
	if alpha == 0 {
		target.Shape += result.Shape * (1 - target.Shape)
		return nil
	}
	components, parentComponents := c.components, c.targetComponents
	var process [4]float64
	for c := 0; c < components; c++ {
		process[c] = colorantGroupComponent(initial, result, c)
	}
	if !c.sameSpace {
		var err error
		process, err = c.converter.Convert(process[:components])
		if err != nil {
			return err
		}
		if err := space.validate(process[:parentComponents]); err != nil {
			return err
		}
	}
	var backdrop [4]float64
	if target.Alpha != 0 {
		copy(backdrop[:], target.Values[:parentComponents])
	}
	values, combined := space.compositeValues(backdrop, process, target.Alpha, alpha, c.mode)
	spots := c.spots
	for j := range spots {
		index := j
		if parentComponents > components {
			index = spots - j - 1
		}
		b := 0.0
		if target.Alpha != 0 {
			b = target.Values[parentComponents+index]
		}
		s := colorantGroupComponent(initial, result, components+index)
		target.Values[parentComponents+index] = compositeComponent(b, s, colorantSpotBlend(b, s, c.mode), target.Alpha, alpha, combined)
	}
	copy(target.Values[:parentComponents], values[:parentComponents])
	bounded := target.Effect <= target.Shape && result.Effect <= result.Shape
	target.Alpha = combined
	target.Effect = alpha + target.Effect*(1-alpha)
	target.Shape = result.Shape + target.Shape*(1-result.Shape)
	if bounded && target.Effect > target.Shape {
		target.Effect = target.Shape
	}
	return nil
}

// Interpolate 按形状覆盖混合预乘颜色和累计透明度，形状由调用方独立累计
// 入参: source 候选结果, shape 覆盖率
// 返回: error 分量或数值错误，错误时不修改输出
func (p *ColorantPixel) Interpolate(source ColorantPixel, shape float64) error {
	if p == nil || !colorantUnit(shape) {
		return fmt.Errorf("invalid colorant interpolation")
	}
	if err := p.validate(len(source.Values)); err != nil {
		return err
	}
	if err := source.validate(len(p.Values)); err != nil {
		return err
	}
	alpha := p.Alpha*(1-shape) + source.Alpha*shape
	if alpha != 0 {
		for c := range p.Values {
			p.Values[c] = (colorantPremultiplied(*p, c)*(1-shape) + colorantPremultiplied(source, c)*shape) / alpha
		}
	}
	p.Alpha = alpha
	p.Effect = p.Effect*(1-shape) + source.Effect*shape
	return nil
}

// Knockout 按对象形状移除之前的贡献，不将透明度当作覆盖率
// 入参: initial 组初始背景, source 已与初始背景合成的候选结果
// 返回: error 分量或数值错误，错误时不修改输出
func (p *ColorantPixel) Knockout(initial, source ColorantPixel) error {
	if p == nil {
		return fmt.Errorf("invalid knockout target")
	}
	for _, pixel := range [...]ColorantPixel{*p, initial, source} {
		if err := pixel.validate(len(p.Values)); err != nil {
			return err
		}
	}
	if source.Effect > source.Shape {
		return fmt.Errorf("invalid knockout source effect")
	}
	f := source.Shape
	if f == 0 {
		return nil
	}
	alpha := p.Alpha*(1-f) + source.Alpha - initial.Alpha*(1-f)
	if alpha > 0 {
		for c := range p.Values {
			p.Values[c] = math.Max(0, math.Min(1, (colorantPremultiplied(*p, c)*(1-f)+colorantPremultiplied(source, c)-colorantPremultiplied(initial, c)*(1-f))/alpha))
		}
	}
	p.Alpha = math.Max(0, math.Min(1, alpha))
	p.Effect = math.Max(0, math.Min(1, p.Effect*(1-f)+source.Effect))
	p.Shape = math.Max(0, math.Min(1, p.Shape*(1-f)+f))
	return nil
}

// composite 合成组过程色与原生专色，兼容套印先计算未标记通道的隐式组贡献
// 入参: out 输出缓冲, backdrop 背景分量, source 源色料, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 混合模式, overprint 是否兼容套印
// 返回: float64 结果透明度, error 定义或数值错误
func (g *ColorantGroup) composite(out, backdrop []float64, source ColorantResult, backdropAlpha, sourceAlpha float64, mode Name, overprint bool) (float64, error) {
	components, marked, err := g.validateComposite(out, backdrop, source, backdropAlpha, sourceAlpha, overprint)
	if err != nil {
		return 0, err
	}
	if err := g.Space.validateBlend(mode); err != nil {
		return 0, err
	}
	if !marked && (!overprint || source.Process == nil) || sourceAlpha == 0 {
		if backdropAlpha == 0 {
			clear(out)
		} else {
			copy(out, backdrop)
		}
		return backdropAlpha, nil
	}
	var process [4]float64
	for c := 0; c < components; c++ {
		if g.Space.Model != "DeviceCMYK" {
			process[c] = 1
		}
		if sourceAlpha != 0 && source.ProcessMask[c] {
			process[c] = source.Process.Values[c]
		}
	}
	var values [4]float64
	var alpha float64
	if overprint {
		values, alpha, err = g.Space.CompositeOverprint(backdrop[:components], process[:components], backdropAlpha, sourceAlpha, mode, source.ProcessMask[:components])
	} else {
		values, alpha, err = g.Space.Composite(backdrop[:components], process[:components], backdropAlpha, sourceAlpha, mode)
	}
	if err != nil {
		return 0, err
	}
	for c := range g.spots() {
		b, s := 0.0, 0.0
		if backdropAlpha != 0 {
			b = backdrop[components+c]
		}
		if len(source.SpotMask) != 0 && source.SpotMask[c] {
			s = source.Spots[c]
		} else if overprint {
			s = overprintComponent(b, backdropAlpha, 0)
		}
		out[components+c] = compositeComponent(b, s, colorantSpotBlend(b, s, mode), backdropAlpha, sourceAlpha, alpha)
	}
	copy(out[:components], values[:components])
	return alpha, nil
}

// validateComposite 校验组输出和独立通道，零透明度不读取未定义颜色
// 入参: out 输出缓冲, backdrop 背景分量, source 源色料, backdropAlpha 背景透明度, sourceAlpha 源透明度, overprint 是否忽略未标记源分量
// 返回: int 过程分量数, bool 是否指定色料, error 定义或数值错误
func (g *ColorantGroup) validateComposite(out, backdrop []float64, source ColorantResult, backdropAlpha, sourceAlpha float64, overprint bool) (int, bool, error) {
	if g == nil || g.Space == nil || g.Device != nil && (g.Device.space == nil || !g.Device.space.Device() || len(g.Device.spots) != 0 && g.Device.space.Model != "DeviceCMYK") {
		return 0, false, fmt.Errorf("invalid colorant group")
	}
	components := g.Space.Components()
	if components == 0 || len(out) != components+len(g.spots()) || len(backdrop) != len(out) {
		return 0, false, fmt.Errorf("invalid device colorant buffer")
	}
	if len(source.Alternates) != 0 {
		return 0, false, &UnsupportedError{Feature: "colorant alternate compositing"}
	}
	for _, alpha := range [...]float64{backdropAlpha, sourceAlpha} {
		if math.IsNaN(alpha) || math.IsInf(alpha, 0) || alpha < 0 || alpha > 1 {
			return 0, false, fmt.Errorf("invalid compositing alpha")
		}
	}
	if backdropAlpha != 0 {
		for _, value := range backdrop {
			if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
				return 0, false, fmt.Errorf("invalid device colorant backdrop")
			}
		}
	}
	if source.Process != nil {
		if !g.Space.Equal(source.Process.Space) {
			return 0, false, fmt.Errorf("mismatched native process color space")
		}
		if sourceAlpha != 0 {
			values := source.Process.Values
			if overprint {
				for c := 0; c < components; c++ {
					if !source.ProcessMask[c] {
						values[c] = 0
					}
				}
			}
			if err := g.Space.validate(values[:components]); err != nil {
				return 0, false, err
			}
		}
	}
	if len(source.Spots) != len(source.SpotMask) || len(source.Spots) != 0 && len(source.Spots) != len(g.spots()) {
		return 0, false, fmt.Errorf("invalid native spot colorants")
	}
	marked := false
	for c, mask := range source.ProcessMask {
		if mask && (c >= components || source.Process == nil) {
			return 0, false, fmt.Errorf("invalid native process mask")
		}
		marked = marked || mask
	}
	for c, value := range source.Spots {
		if sourceAlpha != 0 && (!overprint || source.SpotMask[c]) && (math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1) {
			return 0, false, fmt.Errorf("invalid native spot tint")
		}
		marked = marked || source.SpotMask[c]
	}
	return components, marked, nil
}

// validate 检查组混合空间、原生设备和当前混合模式
// 入参: mode 混合模式
// 返回: error 定义错误
func (g *ColorantGroup) validate(mode Name) error {
	if g == nil || g.Device != nil && (g.Device.space == nil || !g.Device.space.Device() || len(g.Device.spots) != 0 && g.Device.space.Model != "DeviceCMYK") {
		return fmt.Errorf("invalid colorant group")
	}
	return g.Space.validateBlend(mode)
}

// validate 检查共享透明参数，零透明度不读取未定义颜色
// 入参: components 期望分量数
// 返回: error 分量或数值错误
func (p ColorantPixel) validate(components int) error {
	if !colorantUnit(p.Shape) || !colorantUnit(p.Effect) {
		return fmt.Errorf("invalid colorant pixel")
	}
	return p.validateColor(components)
}

// validateColor 校验有效颜色，不读取不参与背景移除的形状和累计透明度
// 入参: components 期望分量数
// 返回: error 分量或数值错误
func (p ColorantPixel) validateColor(components int) error {
	if components == 0 || len(p.Values) != components || !colorantUnit(p.Alpha) {
		return fmt.Errorf("invalid colorant pixel")
	}
	if p.Alpha != 0 {
		for _, value := range p.Values {
			if !colorantUnit(value) {
				return fmt.Errorf("invalid colorant pixel component")
			}
		}
	}
	return nil
}

// spots 返回只读设备专色顺序，不为过程色组分配额外列表
// 返回: []Name 设备专色
func (g *ColorantGroup) spots() []Name {
	if g.Device == nil {
		return nil
	}
	return g.Device.spots
}

// sameDevice 检查跨组专色身份和顺序，允许没有专色的独立过程空间
// 入参: source 源组定义
// 返回: bool 专色是否匹配
func (g *ColorantGroup) sameDevice(source *ColorantGroup) bool {
	names, other := g.spots(), source.spots()
	if len(names) != len(other) {
		return false
	}
	if len(names) == 0 || g.Device == source.Device {
		return true
	}
	if !g.Device.space.Equal(source.Device.space) {
		return false
	}
	for c, name := range names {
		if name != other[c] {
			return false
		}
	}
	return true
}

// evalCost 估算单个ICC浮点处理元素的单次求值运算代价
// 返回: int 估算步数，超限时返回零
func (e iccProcessElement) evalCost() int {
	switch e.kind {
	case "clut":
		if len(e.grid) > 12 {
			return 0
		}
		corners := 1 << len(e.grid)
		if corners > maxICCProcessBudget/max(e.output, 1) {
			return 0
		}
		return corners * max(e.output, 1)
	case "matf":
		if e.input > maxICCProcessBudget/max(e.output, 1) {
			return 0
		}
		return e.input * e.output
	case "cvst":
		return e.input
	default:
		return max(e.input, 1)
	}
}

// evaluate 顺序执行浮点元素，不截断中间结果
// 入参: values 输入分量
// 返回: [4]float64 输出分量, error 求值错误
func (s *iccProcessElements) evaluate(values []float64) ([4]float64, error) {
	var result [4]float64
	if len(values) != s.input || s.output > len(result) {
		return result, fmt.Errorf("invalid ICC process component count")
	}
	var local [32]float64
	buffer := local[:]
	if s.channels > len(local)/2 {
		buffer = make([]float64, 2*s.channels)
	}
	input, output := buffer[:s.channels], buffer[s.channels:2*s.channels]
	copy(input, values)
	for _, e := range s.elements {
		switch e.kind {
		case "cvst":
			for n, curve := range e.curves {
				output[n] = curve.evaluate(input[n])
			}
		case "matf":
			for n := 0; n < e.output; n++ {
				v := e.values[e.input*e.output+n]
				for j := 0; j < e.input; j++ {
					v += e.values[n*e.input+j] * input[j]
				}
				output[n] = v
			}
		case "clut":
			if err := e.lookup(input, output); err != nil {
				return result, err
			}
		default:
			copy(output, input[:e.input])
		}
		for _, v := range output[:e.output] {
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > math.MaxFloat32 {
				return result, fmt.Errorf("undefined ICC process result")
			}
		}
		input, output = output, input
	}
	copy(result[:], input[:s.output])
	return result, nil
}

// lookup 按独立网格插值，仅将输入限制在单位区间
// 入参: input 输入分量, output 输出缓冲
// 返回: error 非法输入错误
func (e *iccProcessElement) lookup(input, output []float64) error {
	var index [16]int
	var fraction [16]float64
	for n, size := range e.grid {
		v := input[n]
		if math.IsNaN(v) {
			return fmt.Errorf("undefined ICC process input")
		}
		x := math.Max(0, math.Min(1, v)) * float64(size-1)
		index[n] = min(int(x), size-2)
		fraction[n] = x - float64(index[n])
	}
	clear(output[:e.output])
	for corner := 0; corner < 1<<len(e.grid); corner++ {
		weight, offset := 1.0, 0
		for n, size := range e.grid {
			bit := corner >> n & 1
			offset = offset*size + index[n] + bit
			if bit == 0 {
				weight *= 1 - fraction[n]
			} else {
				weight *= fraction[n]
			}
		}
		if weight == 0 {
			continue
		}
		for n := 0; n < e.output; n++ {
			output[n] += weight * e.values[offset*e.output+n]
		}
	}
	return nil
}

// evaluate 选择首个包含输入的曲线段，不截断输入输出
// 入参: value 浮点输入
// 返回: float64 曲线值
func (c *iccSegmentedCurve) evaluate(value float64) float64 {
	n := sort.Search(len(c.breaks), func(n int) bool { return value <= c.breaks[n] })
	return c.segments[n].evaluate(value)
}

// evaluate 求值公式或采样段，采样段右端包含最后一个样本
// 入参: x 浮点输入
// 返回: float64 曲线值
func (s *iccCurveSegment) evaluate(x float64) float64 {
	if len(s.samples) != 0 {
		if !(x > s.lower) {
			return s.initial
		}
		if x >= s.upper {
			return s.samples[len(s.samples)-1]
		}
		position := (x - s.lower) / (s.upper - s.lower) * float64(len(s.samples))
		n := min(int(position), len(s.samples)-1)
		from := s.initial
		if n > 0 {
			from = s.samples[n-1]
		}
		return from + (position-float64(n))*(s.samples[n]-from)
	}
	p := s.parameters
	switch s.function {
	case 0:
		return math.Pow(p[1]*x+p[2], p[0]) + p[3]
	case 1:
		return p[1]*math.Log10(p[2]*math.Pow(x, p[0])+p[3]) + p[4]
	default:
		return p[0]*math.Pow(p[1], p[2]*x+p[3]) + p[4]
	}
}

// PrepareProcess 编译无需备用变换的过程通道，不能等价映射时返回nil
// 入参: device 输出设备, group 组混合空间，nil继承设备, softMask 是否用于软遮罩
// 返回: *ColorantProcess 原生映射，需备用色或独立专色时为nil
func (s *ColorantSpace) PrepareProcess(device *ColorantDevice, group *ColorSpace, softMask bool) *ColorantProcess {
	if s == nil || device == nil || device.space == nil || !device.space.Device() || softMask || len(s.Names) == 0 {
		return nil
	}
	if group == nil {
		group = device.space
	}
	if !group.Device() || !group.Equal(device.space) {
		return nil
	}
	p := &ColorantProcess{inputs: [4]int{-1, -1, -1, -1}, components: len(s.Names)}
	if s.separation != nil && s.Names[0] == "All" {
		if len(device.spots) != 0 {
			return nil
		}
		for i := range group.Components() {
			p.inputs[i] = 0
		}
		p.complement = group.Model != "DeviceCMYK"
		p.alternate = p.matchesAlternate(s, group)
		return p
	}
	if s.NChannel {
		if s.Process == nil || s.lab != nil || !group.Equal(s.Process.Space) || len(s.Process.Channels) != len(s.Names) {
			return nil
		}
		for i, channel := range s.Process.Channels {
			if channel < 0 || channel >= group.Components() || p.inputs[channel] >= 0 {
				return nil
			}
			p.inputs[channel] = i
		}
		p.alternate = p.matchesAlternate(s, group)
		return p
	}
	if group.Model != "DeviceCMYK" || s.separation == nil && s.tint == nil {
		return nil
	}
	for i, name := range s.Names {
		if name == "None" {
			continue
		}
		channel := nChannelCMYKComponent(name)
		if channel < 0 || p.inputs[channel] >= 0 {
			return nil
		}
		p.inputs[channel] = i
	}
	p.alternate = p.matchesAlternate(s, group)
	return p
}

// AlternateEquivalent 判断是否已证明备用变换与原生过程分量完全等价
// 返回: bool 同空间且变换等价，未能证明时为false，不代表一定存在色差
func (p *ColorantProcess) AlternateEquivalent() bool {
	return p != nil && p.alternate
}

// matchesAlternate 按已编译的仿射系数或精确线性分段核对映射，不采用取样近似
// 入参: source 源色料定义, group 原生过程空间
// 返回: bool 是否证明整个浓度区间内等价
func (p *ColorantProcess) matchesAlternate(source *ColorantSpace, group *ColorSpace) bool {
	var function *gradientFunction
	if s := source.separation; s != nil {
		if !group.Equal(s.space) || !s.space.Device() || s.nested != nil || s.lab != nil || s.none {
			return false
		}
		function = s.transform
	} else if s := source.tint; s != nil {
		if !group.Equal(s.alternate) || !s.alternate.Device() || s.nested != nil || s.lab != nil || s.none || s.sampled != nil || s.program != nil {
			return false
		}
		function = s.transform
		if function == nil {
			if len(s.expressions) != group.Components() || len(s.input) != p.components*2 || len(s.output) != group.Components()*2 {
				return false
			}
			for i := range p.components {
				if s.input[2*i] > 0 || s.input[2*i+1] < 1 {
					return false
				}
			}
			for c, expression := range s.expressions {
				if len(expression) != p.components+1 || expression[0] != 0 || s.output[2*c] > 0 || s.output[2*c+1] < 1 {
					return false
				}
				for i, coefficient := range expression[1:] {
					want := 0.0
					if p.inputs[c] == i {
						want = 1
					}
					if coefficient != want {
						return false
					}
				}
			}
			return !p.complement
		}
	}
	if p.components != 1 || function == nil || function.linear == nil {
		return false
	}
	stops := clipGradientValues(function.linear([2]float64{0, 1}), gradientUnitBounds(group.Components()))
	if len(stops) < 2 || stops[0].Position != 0 || stops[len(stops)-1].Position != 1 {
		return false
	}
	for _, stop := range stops {
		values, err := p.Convert([]float64{stop.Position})
		if err != nil {
			return false
		}
		for c := range group.Components() {
			if values[c] != math.Max(0, math.Min(1, stop.Values[c])) {
				return false
			}
		}
	}
	return true
}

// Mask 返回显式指定的过程通道，零浓度仍视为已指定
// 返回: [4]bool 过程通道标记
func (p *ColorantProcess) Mask() [4]bool {
	var mask [4]bool
	if p != nil && p.components > 0 {
		for i, input := range p.inputs {
			mask[i] = input >= 0
		}
	}
	return mask
}

// Convert 将原始浓度写入原生过程分量，不执行备用颜色反推
// 入参: tints 源浓度，与色料定义等长
// 返回: [4]float64 过程空间分量, error 分量或非有限值错误
func (p *ColorantProcess) Convert(tints []float64) ([4]float64, error) {
	var values [4]float64
	if p == nil || p.components < 1 || len(tints) != p.components {
		return values, fmt.Errorf("invalid process colorant component count")
	}
	for _, value := range tints {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return values, fmt.Errorf("invalid process colorant tint")
		}
	}
	for i, input := range p.inputs {
		if input >= 0 {
			values[i] = math.Max(0, math.Min(1, tints[input]))
			if p.complement {
				values[i] = 1 - values[i]
			}
		}
	}
	return values, nil
}

// ReadTransferFunction 解析单函数或四通道数组，恒等函数返回空值
// 入参: object 传递函数定义或Identity
// 返回: *TransferFunction 已解析函数, error 引用或函数错误
func (r *Reader) ReadTransferFunction(object Object) (*TransferFunction, error) {
	return r.readTransferFunctionContext(context.Background(), object)
}

// readTransferFunctionContext 在取消上下文内解析单函数或四通道传递函数
// 入参: ctx 取消上下文, object 传递函数定义或Identity
// 返回: *TransferFunction 已解析函数, error 引用、函数或取消错误
func (r *Reader) readTransferFunctionContext(ctx context.Context, object Object) (*TransferFunction, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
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
	if value == nil || value == Name("Identity") {
		return nil, nil
	}
	objects := Array{value}
	if array, ok := value.(Array); ok {
		if len(array) != 4 {
			return nil, fmt.Errorf("invalid transfer function array")
		}
		objects = array
	}
	var result TransferFunction
	for i, object := range objects {
		object, err := r.Resolve(object)
		if err != nil {
			return nil, err
		}
		if object == Name("Identity") {
			continue
		}
		function, err := r.readColorFunctionContext(ctx, object)
		if err != nil {
			return nil, err
		}
		if function.function.linear != nil {
			stops := function.function.linear([2]float64{0, 1})
			identity := len(stops) >= 2 && stops[0].Position == 0 && stops[len(stops)-1].Position == 1
			for _, stop := range stops {
				identity = identity && stop.Values[0] == stop.Position
			}
			if identity {
				continue
			}
		}
		result.functions[i] = function
	}
	if len(objects) == 1 {
		for i := 1; i < len(result.functions); i++ {
			result.functions[i] = result.functions[0]
		}
	}
	if result.functions == ([4]*ColorFunction{}) {
		return nil, nil
	}
	return &result, nil
}

// DeviceTransfer 合并原生设备通道的网屏传递函数，网屏定义优先于图形状态
// 入参: fallback 图形状态函数, halftone 网屏定义, model 原生设备颜色空间
// 返回: *TransferFunction 有效函数, error 通道或函数错误
func (r *Reader) DeviceTransfer(fallback *TransferFunction, halftone *Halftone, model Name) (*TransferFunction, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	var colorants [4]Name
	switch model {
	case "DeviceRGB":
		colorants = [4]Name{"Red", "Green", "Blue"}
	case "DeviceCMYK":
		colorants = [4]Name{"Cyan", "Magenta", "Yellow", "Black"}
	case "DeviceGray":
		colorants[3] = "Gray"
	default:
		return nil, fmt.Errorf("invalid transfer device space %q", model)
	}
	if halftone == nil || halftone.Type == 0 {
		return fallback.deviceChannels(colorants), nil
	}
	var result *TransferFunction
	functions := make(map[*Halftone]*TransferFunction)
	for channel, colorant := range colorants {
		if colorant == "" {
			continue
		}
		part, err := halftone.component(colorant)
		if err != nil {
			return nil, err
		}
		if part.Type == 0 || part.TransferFunction == nil {
			continue
		}
		function, found := functions[part]
		if !found {
			var defined bool
			function, defined, err = r.halftoneTransferContext(context.Background(), part)
			if err != nil {
				return nil, err
			}
			if !defined {
				continue
			}
			functions[part] = function
		}
		if result == nil {
			result = &TransferFunction{}
			if fallback != nil {
				result.functions = fallback.functions
			}
		}
		result.functions[channel] = nil
		if function != nil {
			result.functions[channel] = function.functions[0]
		}
	}
	if result == nil {
		result = fallback
	}
	return result.deviceChannels(colorants), nil
}

// deviceChannels 排除设备未使用的传递通道，有效函数保持原对象
// 入参: colorants 标准设备分量及对应通道
// 返回: *TransferFunction 有效设备函数，空值为恒等
func (f *TransferFunction) deviceChannels(colorants [4]Name) *TransferFunction {
	if f != nil {
		for channel, colorant := range colorants {
			if colorant != "" && f.functions[channel] != nil {
				return f
			}
		}
	}
	return nil
}

// ColorantTransfer 选择原生色料的传递函数，非主色使用灰度回退
// 分量按加色形式求值，专色浓度在求值前后取补值
// 入参: fallback 图形状态函数, halftone 网屏定义, colorant 原生分量名称
// 返回: *TransferFunction 各通道相同的独立函数，空值为恒等, error 分量或函数错误
func (r *Reader) ColorantTransfer(fallback *TransferFunction, halftone *Halftone, colorant Name) (*TransferFunction, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	if colorant == "" || colorant == "All" || colorant == "None" || colorant == "Default" {
		return nil, fmt.Errorf("invalid transfer colorant %q", colorant)
	}
	channel, primary := transferChannel(colorant)
	part, err := halftone.component(colorant)
	if err != nil {
		return nil, err
	}
	if part != nil && part.Type != 0 {
		if halftone.Type == 5 && !primary {
			if err := r.defaultColorantTransfer(context.Background(), halftone, nil); err != nil {
				return nil, err
			}
		}
		function, defined, err := r.halftoneTransferContext(context.Background(), part)
		if err != nil {
			return nil, err
		}
		if halftone.Type == 5 && !primary && !defined {
			return nil, fmt.Errorf("missing nonprimary halftone transfer function")
		}
		if defined {
			return function, nil
		}
	}
	if fallback == nil {
		return nil, nil
	}
	function := fallback.functions[channel]
	if function == nil {
		return nil, nil
	}
	return &TransferFunction{functions: [4]*ColorFunction{function, function, function, function}}, nil
}

// defaultColorantTransfer 检查非主色设备必需的类型5默认传递函数
// 入参: ctx 取消上下文, h 分量网屏, named 设备命名网屏
// 返回: error 默认网屏、函数或取消错误
func (r *Reader) defaultColorantTransfer(ctx context.Context, h *Halftone, named map[string]*Halftone) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	part := h.Components["Default"]
	if part == nil {
		return fmt.Errorf("missing default halftone component")
	}
	if replacement := named[string(part.Name)]; part.Name != nil && replacement != nil {
		part = replacement
	}
	if part.Type == 5 {
		return fmt.Errorf("invalid default halftone component")
	}
	if part.Type == 0 {
		return nil
	}
	_, defined, err := r.halftoneTransferContext(ctx, part)
	if err != nil {
		return err
	}
	if !defined {
		return fmt.Errorf("missing nonprimary default transfer function")
	}
	return nil
}

// halftoneTransferContext 在取消上下文内读取网屏的单通道覆盖函数，跨文档网屏通过独立视图安全读取
// 入参: ctx 取消上下文, h 网屏定义
// 返回: *TransferFunction 覆盖函数, bool 是否显式定义, error 引用、函数、关闭或取消错误
func (r *Reader) halftoneTransferContext(ctx context.Context, h *Halftone) (*TransferFunction, bool, error) {
	if h == nil || h.Type == 0 || h.TransferFunction == nil {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if !r.ownsObject(h.reader, h.cache) {
		forked := h.reader.Fork(ForkOptions{})
		defer forked.Close()
		r = forked
	}
	if r == nil {
		return nil, false, fmt.Errorf("missing halftone reader")
	}
	if r.isClosed() {
		return nil, false, os.ErrClosed
	}
	value, err := r.Resolve(h.TransferFunction)
	if err != nil || value == nil {
		return nil, false, err
	}
	if _, array := value.(Array); array {
		return nil, false, fmt.Errorf("invalid halftone transfer function")
	}
	function, err := r.readTransferFunctionContext(ctx, value)
	return function, true, err
}

// SelectChannels 保留不透明通道的函数，其余通道使用恒等设备默认值
// 入参: channels 红绿蓝灰通道选择，四色设备依次对应青品黄黑
// 返回: *TransferFunction 只读函数，未改变时复用原对象，全恒等时为空
func (f *TransferFunction) SelectChannels(channels [4]bool) *TransferFunction {
	if f == nil {
		return nil
	}
	var result TransferFunction
	for i, selected := range channels {
		if selected {
			result.functions[i] = f.functions[i]
		}
	}
	if result.functions == ([4]*ColorFunction{}) {
		return nil
	}
	if result.functions == f.functions {
		return f
	}
	return &result
}

// Evaluate 计算指定通道的加色分量，输出裁切至单位范围
// 入参: value 单位输入值, channel 红绿蓝灰通道序号0至3
// 返回: float64 加色输出值, error 输入或求值错误
func (f *TransferFunction) Evaluate(value float64, channel int) (float64, error) {
	if channel < 0 || channel > 3 || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
		return 0, fmt.Errorf("invalid transfer function input")
	}
	if f == nil {
		return value, nil
	}
	value, err := f.functions[channel].Evaluate(value)
	if err != nil {
		return 0, err
	}
	return math.Max(0, math.Min(1, value)), nil
}

// Apply 对原生设备分量应用传递函数，减色分量在求值前后取补值
// 入参: values 颜色转换后的单位分量, model DeviceGray、DeviceRGB或DeviceCMYK, source 原始颜色空间族
// 返回: [4]float64 原生设备输出分量, error 分量或求值错误
func (f *TransferFunction) Apply(values []float64, model, source Name) ([4]float64, error) {
	var result [4]float64
	components := 0
	switch model {
	case "DeviceGray":
		components = 1
	case "DeviceRGB":
		components = 3
	case "DeviceCMYK":
		components = 4
	default:
		return result, fmt.Errorf("invalid transfer device space %q", model)
	}
	if len(values) != components {
		return result, fmt.Errorf("invalid transfer component count")
	}
	for i, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
			return [4]float64{}, fmt.Errorf("invalid transfer device component")
		}
		result[i] = value
		if model == "DeviceCMYK" && source == "DeviceGray" && i < 3 {
			continue
		}
		channel := i
		if model == "DeviceGray" {
			channel = 3
		}
		if model == "DeviceCMYK" {
			value = 1 - value
		}
		value, err := f.Evaluate(value, channel)
		if err != nil {
			return [4]float64{}, err
		}
		if model == "DeviceCMYK" {
			value = 1 - value
		}
		result[i] = value
	}
	return result, nil
}
