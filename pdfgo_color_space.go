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
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sync/atomic"
)

// ColorSpace 保存设备或校准颜色空间，区分源分量、空间转换与sRGB显示
// Model为DeviceGray、DeviceRGB或DeviceCMYK，校准色保留对应模型与颜色变换
type ColorSpace struct {
	Model     Name
	profile   *iccColorSpace
	srgbState uint32
	blending  uint32
	mapped    bool
}

// ColorantSpace 保存不可变分色定义，Names与Process切片只读，不持有Reader
// NChannel保留独立过程空间和专色变换，普通DeviceN使用整体备用变换
type ColorantSpace struct {
	Names      []Name
	NChannel   bool
	Process    *ProcessColorants
	separation *separationSpace
	tint       *deviceNSpace
	spots      []*separationSpace
	lab        *labSpace
	none       bool
}

// ColorantPaint 保存只读源浓度快照，普通四分量内嵌保存，避免独立浓度缓冲分配
type ColorantPaint struct {
	Space  *ColorantSpace
	Tints  []float64
	values [4]float64
}

// ColorantDevice 保存输出设备的原生过程空间与额外色料
// 原生过程空间仅接受设备色，额外色料仅用于减色设备，不代表屏幕备用颜色
type ColorantDevice struct {
	space *ColorSpace
	spots []Name
	index map[Name]int
}

// ColorantResult 分别保存设备过程色、设备专色与不可用色料的备用画刷
// ProcessMask与SpotMask区分未指定通道和显式零值，Spots按输出设备顺序保存
// Alternates不预先混合，调用方须按输出设备及透明组规则合成，不将近似RGB当作原生色料
type ColorantResult struct {
	Process     *Paint
	ProcessMask [4]bool
	Spots       []float64
	SpotMask    []bool
	Alternates  []Paint
}

// deviceNSpace 保存专色分量、备用空间及着色函数
type deviceNSpace struct {
	alternate     *ColorSpace
	process       *ProcessColorants
	colorants     *ColorantSpace
	lab           *labSpace
	transform     *gradientFunction
	components    int
	none          bool
	input, output []float64
	expressions   []affineValue
	processInputs []int
	program       *calculatorFunction
	sampled       *sampledFunction
	nested        *tintAlternate
}

// ProcessColorants 保存过程空间及源分量对应的过程通道，专色通道为-1，Channels切片只读
type ProcessColorants struct {
	Space    *ColorSpace
	Channels []int
}

// separationSpace 保存分色名、备用空间及着色变换
type separationSpace struct {
	name      Name
	space     *ColorSpace
	lab       *labSpace
	icc       *iccColorSpace
	transform *gradientFunction
	nested    *tintAlternate
	none      bool
	colorants *ColorantSpace
}

// tintFunction 保存单输入函数的定义及采样数据
type tintFunction struct {
	domain, values, decode, outputRange []float64
	samples                             []byte
	size, bits, channels, order         int
	exponent                            float64
	encoded                             [2]float64
	sampled                             bool
}

// tintAlternate 保存默认设备色替换后的输入分量和最终备用空间
type tintAlternate struct {
	space      *ColorSpace
	lab        *labSpace
	separation *separationSpace
	deviceN    *deviceNSpace
	components int
	none       bool
}

// NewDeviceColorSpace 创建标准设备颜色空间
// 入参: model 设备颜色模型，仅接受DeviceGray、DeviceRGB或DeviceCMYK
// 返回: *ColorSpace 设备颜色空间, error 不支持的模型错误
func NewDeviceColorSpace(model Name) (*ColorSpace, error) {
	switch model {
	case "DeviceGray", "DeviceRGB", "DeviceCMYK":
		return &ColorSpace{Model: model}, nil
	default:
		return nil, fmt.Errorf("invalid device color space %q", model)
	}
}

// NewCalRGBColorSpace 以校准参数建立独立源空间，不生成或声明ICC配置
// 入参: white XYZ白点且Y为1, black XYZ黑点, gamma 各通道解码指数, matrix 按列排列的RGB到XYZ矩阵
// 返回: *ColorSpace 校准空间, error 参数错误
func NewCalRGBColorSpace(white, black, gamma [3]float64, matrix [9]float64) (*ColorSpace, error) {
	dict := Dictionary{}
	for _, field := range []struct {
		key    Name
		values []float64
	}{{"WhitePoint", white[:]}, {"BlackPoint", black[:]}, {"Gamma", gamma[:]}, {"Matrix", matrix[:]}} {
		values := make(Array, len(field.values))
		for n, value := range field.values {
			values[n] = Real(value)
		}
		dict[field.key] = values
	}
	return (&Reader{}).readCalibratedSpace(Array{Name("CalRGB"), dict})
}

// deviceCMYKRGB 按内置印刷配置文件将未标定CMYK分量转换为sRGB
// 入参: values CMYK单位分量
// 返回: [3]float64 RGB单位分量
func deviceCMYKRGB(values []float64) [3]float64 {
	return DeviceCMYKToSRGB(values[0], values[1], values[2], values[3])
}

// equalICCProfile 按不可变定义字段比较两个ICC或校准颜色配置，不访问逆向懒加载与函数字段
// 入参: a 首个配置, b 对比配置
// 返回: bool 是否相同
func equalICCProfile(a, b *iccColorSpace) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.lab != b.lab || a.intent != b.intent || a.absoluteScale != b.absoluteScale || !equalICCRanges(a.ranges, b.ranges) {
		return false
	}
	if (a.signature != nil) != (b.signature != nil) {
		return false
	}
	if a.signature != nil {
		return *a.signature == *b.signature && bytes.Equal(a.data, b.data)
	}
	if (a.alternate != nil) != (b.alternate != nil) {
		return false
	}
	if a.alternate != nil {
		if a.alternateCount != b.alternateCount || a.alternate.components != b.alternate.components || a.alternate.invisible != b.alternate.invisible {
			return false
		}
		if a.alternateBlending != nil || b.alternateBlending != nil {
			return a.alternateBlending.Equal(b.alternateBlending)
		}
		return a.hasAlternateDigest && b.hasAlternateDigest && a.alternateDigest == b.alternateDigest
	}
	return equalICCGray(a.gray, b.gray) && equalICCRGB(a.rgb, b.rgb)
}

// equalICCRanges 比较两个可选分量范围指针的内容是否相等
// 入参: a 首个范围, b 对比范围
// 返回: bool 是否相等
func equalICCRanges(a, b *[8]float64) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// equalICCGray 比较两个不可变灰度校准配置是否相同
// 入参: a 首个配置, b 对比配置
// 返回: bool 是否相同
func equalICCGray(a, b *iccGraySpace) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.lab == b.lab && a.matrix == b.matrix && equalICCToneCurve(a.curve, b.curve)
}

// equalICCRGB 比较两个不可变RGB校准配置是否相同
// 入参: a 首个配置, b 对比配置
// 返回: bool 是否相同
func equalICCRGB(a, b *iccRGBSpace) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.matrix != b.matrix || a.inverse != b.inverse {
		return false
	}
	for i := range a.curves {
		if !equalICCToneCurve(a.curves[i], b.curves[i]) {
			return false
		}
	}
	return true
}

// equalICCToneCurve 比较两条不可变色调响应曲线定义是否相同
// 入参: a 首条曲线, b 对比曲线
// 返回: bool 是否相同
func equalICCToneCurve(a, b iccToneCurve) bool {
	return a.function == b.function && a.direction == b.direction && slices.Equal(a.samples, b.samples) && slices.Equal(a.parameters, b.parameters)
}

// calibratedSpaceFrom 由已解析的calRGBSpace直接构造D50矩阵曲线ColorSpace，避免重复解析字典与计算幂表
// 入参: calibrated 已解析校准空间, gray 是否为单通道CalGray
// 返回: *ColorSpace 颜色变换, error 矩阵有效性错误
func calibratedSpaceFrom(calibrated *calRGBSpace, gray bool) (*ColorSpace, error) {
	d65 := bradford([3]float64{.95047, 1, 1.08883})
	d50 := bradford([3]float64{.9642, 1, .8249})
	var adapt [3]float64
	for i := range adapt {
		adapt[i] = d65[i] / d50[i]
	}
	var mat [9]float64
	for c := 0; c < 3; c++ {
		cone := bradford([3]float64(calibrated.matrix[c*3 : c*3+3]))
		for i := range cone {
			cone[i] *= calibrated.adapt[i] * d50[i] / d65[i]
		}
		mat[c*3] = .9869929*cone[0] - .1470543*cone[1] + .1599627*cone[2]
		mat[c*3+1] = .4323053*cone[0] + .5183603*cone[1] + .0492912*cone[2]
		mat[c*3+2] = -.0085287*cone[0] + .0400428*cone[1] + .9684867*cone[2]
	}
	cone := bradford(calibrated.offset)
	for i := range cone {
		cone[i] *= calibrated.adapt[i] * d50[i] / d65[i]
	}
	offset := [3]float64{.9869929*cone[0] - .1470543*cone[1] + .1599627*cone[2], .4323053*cone[0] + .5183603*cone[1] + .0492912*cone[2], -.0085287*cone[0] + .0400428*cone[1] + .9684867*cone[2]}
	if !finiteFloats(mat[:]) || !finiteFloats(offset[:]) {
		return nil, fmt.Errorf("invalid calibrated color space matrix")
	}
	profile := &iccColorSpace{absoluteScale: [3]float64{1, 1, 1}}
	model := Name("DeviceRGB")
	if gray {
		profile.gray = &iccGraySpace{
			matrix: calRGBSpace{gamma: [3]float64{1, 1, 1}, matrix: mat, adapt: adapt, offset: offset},
			curve:  iccToneCurve{parameters: []float64{calibrated.gamma[0]}},
		}
		model = "DeviceGray"
	} else {
		profile.rgb = &iccRGBSpace{
			matrix:  calRGBSpace{gamma: [3]float64{1, 1, 1}, matrix: mat, adapt: adapt, offset: offset},
			inverse: iccInverseMatrix(mat),
		}
		for i, gamma := range calibrated.gamma {
			profile.rgb.curves[i] = iccToneCurve{parameters: []float64{gamma}}
		}
	}
	return &ColorSpace{Model: model, profile: profile}, nil
}

// NewColorantDevice 建立只读输出设备定义，复制色料列表并拒绝保留名称和重复色料
// 入参: space 原生设备空间，nil使用设备RGB, spots 额外减色色料
// 返回: *ColorantDevice 输出设备, error 设备或色料错误
func NewColorantDevice(space *ColorSpace, spots []Name) (*ColorantDevice, error) {
	if space == nil {
		space = &ColorSpace{Model: "DeviceRGB"}
	}
	if !space.Device() || len(spots) != 0 && space.Model != "DeviceCMYK" {
		return nil, fmt.Errorf("invalid native colorant device")
	}
	device := &ColorantDevice{space: space, spots: append([]Name(nil), spots...), index: make(map[Name]int, len(spots))}
	for i, name := range spots {
		if _, exists := device.index[name]; exists || name == "" || name == "All" || name == "None" || nChannelCMYKComponent(name) >= 0 {
			return nil, fmt.Errorf("invalid device spot colorant %q", name)
		}
		device.index[name] = i
	}
	return device, nil
}

// colorantProcessPaint 建立原生过程画刷，保留单位分量与设备四色
// 入参: values 过程分量, space 过程空间, intent 渲染意图
// 返回: Paint 原生画刷, error 颜色变换错误
func colorantProcessPaint(values [4]float64, space *ColorSpace, intent Name) (Paint, error) {
	rgb, err := space.SRGB(values[:space.Components()], intent)
	if err != nil {
		return Paint{}, err
	}
	paint := Paint{SourceSpace: space.Model, Space: space, Values: values, RGB: rgb, Alpha: 1}
	if space.Device() && space.Model == "DeviceCMYK" {
		paint.CMYK = values
		paint.HasCMYK = true
	}
	return paint, nil
}

// newColorantPaint 复制已裁切的源浓度，不使用备用函数区间替代源浓度
// 入参: space 色料定义, tints 源浓度
// 返回: *ColorantPaint 独立浓度快照
func newColorantPaint(space *ColorantSpace, tints []float64) *ColorantPaint {
	if space == nil {
		return nil
	}
	result := &ColorantPaint{Space: space}
	if len(tints) <= len(result.values) {
		result.Tints = result.values[:len(tints)]
	} else {
		result.Tints = make([]float64, len(tints))
	}
	for i, value := range tints {
		result.Tints[i] = math.Max(0, math.Min(1, value))
	}
	return result
}

// affineExpressionsFinite 验证多输入仿射表达式在有效定义域内的累计上下界均不溢出为非有限值
// 入参: expressions 仿射表达式列表, input 函数定义域边界
// 返回: bool 是否可安全使用仿射快速路径
func affineExpressionsFinite(expressions []affineValue, input []float64) bool {
	for _, expression := range expressions {
		lowSum, highSum := expression[0], expression[0]
		if math.IsNaN(lowSum) || math.IsInf(lowSum, 0) {
			return false
		}
		for j, coefficient := range expression[1:] {
			lo := math.Max(input[2*j], math.Min(input[2*j+1], 0))
			hi := math.Max(input[2*j], math.Min(input[2*j+1], 1))
			a, b := coefficient*lo, coefficient*hi
			if math.IsNaN(a) || math.IsInf(a, 0) || math.IsNaN(b) || math.IsInf(b, 0) {
				return false
			}
			lowSum += min(a, b)
			highSum += max(a, b)
			if math.IsNaN(lowSum) || math.IsInf(lowSum, 0) || math.IsNaN(highSum) || math.IsInf(highSum, 0) {
				return false
			}
		}
	}
	return true
}

// nChannelCMYKComponent 返回保留过程色的标准分量位置
// 入参: name 色料名称
// 返回: int 分量序号，非保留名称为-1
func nChannelCMYKComponent(name Name) int {
	switch name {
	case "Cyan":
		return 0
	case "Magenta":
		return 1
	case "Yellow":
		return 2
	case "Black":
		return 3
	}
	return -1
}

// Device 判断分量是否属于原始设备空间，不将校准色的RGB显示结果视为设备源色
// 返回: bool 是否原始设备空间
func (s *ColorSpace) Device() bool {
	return s != nil && s.profile == nil && !s.mapped && s.Components() != 0
}

// Calibrated 判断颜色空间是否含校准参数
// 返回: bool 是否校准
func (s *ColorSpace) Calibrated() bool { return s != nil && s.profile != nil }

// DefaultIntent 返回ICC头建议的渲染意图，不替代PDF内容流指定的意图
// 返回: Name 配置默认意图，设备及其他校准空间为相对色度
func (s *ColorSpace) DefaultIntent() Name {
	if s != nil && s.profile != nil {
		return normalizeRenderingIntent(s.profile.intent)
	}
	return "RelativeColorimetric"
}

// Equal 判断颜色模型、配置定义与分量范围是否相同，仅比较不可变定义字段且不访问懒加载状态
// 入参: other 待比较空间
// 返回: bool 是否相同
func (s *ColorSpace) Equal(other *ColorSpace) bool {
	if s == nil || other == nil || s.Model != other.Model || s.mapped != other.mapped {
		return false
	}
	return equalICCProfile(s.profile, other.profile)
}

// Digest 返回颜色空间配置的确定性摘要，仅规范模型及含原始签名或配置数据的空间返回true，无原始数据的CalGray/CalRGB与复合空间返回false，nil接收者返回零值与true
// 返回: [32]byte 内容摘要, bool 是否生成确定性摘要
func (s *ColorSpace) Digest() ([32]byte, bool) {
	var zero [32]byte
	if s == nil {
		return zero, true
	}
	h := sha256.New()
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	writeFloat := func(v float64) {
		if v == 0 {
			v = 0
		}
		writeU64(math.Float64bits(v))
	}
	writeU64(uint64(len(s.Model)))
	h.Write([]byte(s.Model))
	if s.mapped {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	if s.profile == nil {
		h.Write([]byte{0})
		var sum [32]byte
		h.Sum(sum[:0])
		return sum, true
	}
	if s.profile.alternate != nil || s.profile.alternateBlending != nil {
		return zero, false
	}
	h.Write([]byte{1})
	if s.profile.signature != nil {
		h.Write([]byte{1})
		h.Write(s.profile.signature[:])
	} else if len(s.profile.data) != 0 {
		h.Write([]byte{2})
		writeU64(uint64(len(s.profile.data)))
		h.Write(s.profile.data)
	} else {
		return zero, false
	}
	if s.profile.lab {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	writeU64(uint64(len(s.profile.intent)))
	h.Write([]byte(s.profile.intent))
	if s.profile.ranges != nil {
		h.Write([]byte{1})
		for _, v := range *s.profile.ranges {
			writeFloat(v)
		}
	} else {
		h.Write([]byte{0})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}

// SRGBEquivalent 检查混合空间与sRGB的偏差是否在8位量化精度内
// 返回: bool 是否等价
func (s *ColorSpace) SRGBEquivalent() bool {
	if s == nil || s.Model != "DeviceRGB" {
		return false
	}
	if s.profile == nil {
		return true
	}
	if cached := atomic.LoadUint32(&s.srgbState); cached != 0 {
		return cached == 2
	}
	equivalent := s.srgbEquivalent()
	cached := uint32(1)
	if equivalent {
		cached = 2
	}
	atomic.StoreUint32(&s.srgbState, cached)
	return equivalent
}

// srgbEquivalent 核对不可变校准变换的轴向与三维采样，不改变颜色分量
// 返回: bool 是否在8位量化精度内等价
func (s *ColorSpace) srgbEquivalent() bool {
	if s.profile.rgb == nil {
		return false
	}
	check := func(input [3]float64) bool {
		output, err := s.SRGB(input[:], "RelativeColorimetric")
		if err != nil {
			return false
		}
		for j := range output {
			if math.Abs(output[j]-input[j]) > 1.0/255 {
				return false
			}
		}
		return true
	}
	for channel := 0; channel < 3; channel++ {
		for i := 0; i <= 256; i++ {
			input := [3]float64{}
			input[channel] = float64(i) / 256
			if !check(input) {
				return false
			}
		}
	}
	for red := 0; red <= 4; red++ {
		for green := 0; green <= 4; green++ {
			for blue := 0; blue <= 4; blue++ {
				if !check([3]float64{float64(red) / 4, float64(green) / 4, float64(blue) / 4}) {
					return false
				}
			}
		}
	}
	return true
}

// Components 返回颜色空间的分量数
// 返回: int 分量数
func (s *ColorSpace) Components() int {
	if s == nil {
		return 0
	}
	switch s.Model {
	case "DeviceGray":
		return 1
	case "DeviceCMYK":
		return 4
	case "DeviceRGB":
		return 3
	}
	return 0
}

// SRGB 将颜色空间分量转换为sRGB显示颜色
// 入参: values 单位分量, intent 渲染意图
// 返回: [3]float64 sRGB颜色, error 分量或变换错误
func (s *ColorSpace) SRGB(values []float64, intent Name) ([3]float64, error) {
	if err := s.validate(values); err != nil {
		return [3]float64{}, err
	}
	return s.srgb(values, intent)
}

// SRGBRow8 批量将一行紧凑8位源像素转换为8位3通道sRGB字节，常见设备色与ICC空间直走无装箱查找表快路径
// 入参: dst 目标3字节交错RGB行, src 源分量行, intent 渲染意图
// 返回: error 空间或切片长度错误
func (s *ColorSpace) SRGBRow8(dst, src []byte, intent Name) error {
	if s == nil {
		return fmt.Errorf("invalid source color space")
	}
	comp := s.Components()
	if comp <= 0 {
		return &UnsupportedError{Feature: "source color space " + string(s.Model)}
	}
	if len(src)%comp != 0 {
		return fmt.Errorf("invalid source row length %d for %d components", len(src), comp)
	}
	nPix := len(src) / comp
	if len(dst) != nPix*3 {
		return fmt.Errorf("invalid destination row length %d, want %d", len(dst), nPix*3)
	}
	if nPix == 0 {
		return nil
	}
	normIntent := normalizeRenderingIntent(intent)
	if s.profile != nil {
		if comp == 1 {
			if lut, ok := s.profile.cachedGrayFastLUT(normIntent); ok {
				for i := range nPix {
					c := lut[src[i]]
					off := i * 3
					dst[off], dst[off+1], dst[off+2] = c[0], c[1], c[2]
				}
				return nil
			}
		} else if comp == 3 {
			if normIntent != "AbsoluteColorimetric" && s.profile.exactSRGB8() {
				copy(dst, src)
				return nil
			}
			if lut, ok := s.profile.cachedRGBFastLUT(normIntent); ok {
				lut.convertRowRGB8(dst, src)
				return nil
			}
			if lut, ok := s.profile.cachedLUTFast(normIntent); ok && lut.channels == 3 {
				lut.convertRow8(dst, src)
				return nil
			}
		} else if comp == 4 {
			if lut, ok := s.profile.cachedLUTFast(normIntent); ok && lut.channels == 4 {
				lut.convertRow8(dst, src)
				return nil
			}
		}
		var vals [4]float64
		for i := range nPix {
			sOff := i * comp
			for c := range comp {
				vals[c] = inv255FloatLUT[src[sOff+c]]
			}
			rgb, err := s.profile.color(vals[:comp], normIntent)
			if err != nil {
				return err
			}
			dOff := i * 3
			dst[dOff] = uint8(rgb[0]*255.0 + 0.5)
			dst[dOff+1] = uint8(rgb[1]*255.0 + 0.5)
			dst[dOff+2] = uint8(rgb[2]*255.0 + 0.5)
		}
		return nil
	}
	switch s.Model {
	case "DeviceGray":
		for i := range nPix {
			v := src[i]
			off := i * 3
			dst[off], dst[off+1], dst[off+2] = v, v, v
		}
		return nil
	case "DeviceRGB":
		copy(dst, src)
		return nil
	case "DeviceCMYK":
		if prof := defaultCMYKSpace(); prof != nil {
			if lut, ok := prof.cachedLUTFast("Perceptual"); ok && lut.channels == 4 {
				lut.convertRow8(dst, src)
				return nil
			}
		}
		var vals [4]float64
		for i := range nPix {
			sOff := i * 4
			vals[0] = inv255FloatLUT[src[sOff]]
			vals[1] = inv255FloatLUT[src[sOff+1]]
			vals[2] = inv255FloatLUT[src[sOff+2]]
			vals[3] = inv255FloatLUT[src[sOff+3]]
			rgb := deviceCMYKRGB(vals[:4])
			dOff := i * 3
			dst[dOff] = uint8(rgb[0]*255.0 + 0.5)
			dst[dOff+1] = uint8(rgb[1]*255.0 + 0.5)
			dst[dOff+2] = uint8(rgb[2]*255.0 + 0.5)
		}
		return nil
	default:
		return &UnsupportedError{Feature: "source color space " + string(s.Model)}
	}
}

// srgb 转换已验证的源分量，不重复检查分量数量及范围
// 入参: values 源分量, intent 渲染意图
// 返回: [3]float64 sRGB颜色, error 变换错误
func (s *ColorSpace) srgb(values []float64, intent Name) ([3]float64, error) {
	return s.srgbNormalized(values, normalizeRenderingIntent(intent))
}

// srgbNormalized 转换已验证的源分量并复用已规范化的渲染意图，避免像素内循环重复归一化与校验
// 入参: values 源分量, normIntent 已规范化的渲染意图
// 返回: [3]float64 sRGB颜色, error 变换错误
func (s *ColorSpace) srgbNormalized(values []float64, normIntent Name) ([3]float64, error) {
	if s.profile != nil {
		return s.profile.color(values, normIntent)
	}
	switch s.Model {
	case "DeviceGray":
		return [3]float64{values[0], values[0], values[0]}, nil
	case "DeviceRGB":
		return [3]float64(values), nil
	case "DeviceCMYK":
		return deviceCMYKRGB(values), nil
	}
	return [3]float64{}, &UnsupportedError{Feature: "source color space " + string(s.Model)}
}

// Convert 将源空间分量转换到当前颜色空间，相同校准空间保留原值
// DeviceRGB转DeviceCMYK采用恒等黑版生成及底色去除函数
// 入参: values 源分量, source 源空间, intent 渲染意图
// 返回: [4]float64 目标分量, error 无效分量或未支持的目标变换
func (s *ColorSpace) Convert(values []float64, source *ColorSpace, intent Name) ([4]float64, error) {
	return s.ConvertWith(values, source, intent, ColorConversion{})
}

// ConvertWith 在设备RGB转设备四色时应用指定函数，不改变灰度、校准色及同空间转换
// 入参: values 源分量, source 源空间, intent 渲染意图, conversion 设备转换函数
// 返回: [4]float64 目标分量, error 无效分量或变换错误
func (s *ColorSpace) ConvertWith(values []float64, source *ColorSpace, intent Name, conversion ColorConversion) ([4]float64, error) {
	var result [4]float64
	if s == nil {
		return result, fmt.Errorf("invalid destination color space")
	}
	if err := source.validate(values); err != nil {
		return result, err
	}
	return s.convert(values, source, normalizeRenderingIntent(intent), conversion, s.Equal(source))
}

// convert 转换已验证的分量，复用相同空间判定
// 入参: values 源分量, source 源空间, intent 渲染意图, conversion 设备转换函数, same 是否同空间
// 返回: [4]float64 目标分量, error 变换错误
func (s *ColorSpace) convert(values []float64, source *ColorSpace, intent Name, conversion ColorConversion, same bool) ([4]float64, error) {
	var result [4]float64
	if same {
		copy(result[:], values)
		return result, nil
	}
	if s.Calibrated() {
		xyz, err := source.xyz(values, intent)
		if err != nil {
			return result, err
		}
		return s.profile.fromXYZ(xyz, intent)
	}
	rgb, err := source.srgb(values, intent)
	if err != nil {
		return result, err
	}
	switch s.Model {
	case "DeviceGray":
		result[0] = .3*rgb[0] + .59*rgb[1] + .11*rgb[2]
	case "DeviceRGB":
		copy(result[:], rgb[:])
	case "DeviceCMYK":
		if source.Model == "DeviceRGB" && source.Device() {
			return conversion.RGBToCMYK(rgb)
		}
		black := 1 - math.Max(rgb[0], math.Max(rgb[1], rgb[2]))
		for c := range rgb {
			result[c] = math.Max(0, 1-rgb[c]-black)
		}
		result[3] = black
	default:
		return result, &UnsupportedError{Feature: "destination color space " + string(s.Model)}
	}
	return result, nil
}

// Luminosity 按PDF蒙版规则计算感知亮度，校准空间先映射至sRGB再按标准权重求值
// 入参: values 已合成的颜色分量, intent 渲染意图
// 返回: float64 单位亮度, error 分量或变换错误
func (s *ColorSpace) Luminosity(values []float64, intent Name) (float64, error) {
	if err := s.validate(values); err != nil {
		return 0, err
	}
	if s.profile != nil {
		rgb, err := s.srgb(values, intent)
		if err != nil {
			return 0, err
		}
		return math.Max(0, math.Min(1, .3*rgb[0]+.59*rgb[1]+.11*rgb[2])), nil
	}
	switch s.Model {
	case "DeviceGray":
		return values[0], nil
	case "DeviceRGB":
		return .3*values[0] + .59*values[1] + .11*values[2], nil
	case "DeviceCMYK":
		return (.3*(1-values[0]) + .59*(1-values[1]) + .11*(1-values[2])) * (1 - values[3]), nil
	}
	return 0, &UnsupportedError{Feature: "luminosity color space " + string(s.Model)}
}

// validate 检查颜色分量数与单位范围
// 入参: values 颜色分量
// 返回: error 无效颜色
func (s *ColorSpace) validate(values []float64) error {
	components := s.Components()
	if components == 0 || len(values) != components {
		return fmt.Errorf("invalid color component count")
	}
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
			return fmt.Errorf("invalid color component")
		}
	}
	return nil
}

// readBlendingSpaceContext 在取消上下文内解析设备或可双向变换的ICC混合空间
// 入参: ctx 取消上下文, value 颜色空间定义
// 返回: *ColorSpace 混合空间, error 格式、能力或取消错误
func (r *Reader) readBlendingSpaceContext(ctx context.Context, value Object) (*ColorSpace, error) {
	s, err := r.readEffectiveColorSpaceContext(ctx, value, false)
	if err != nil {
		return nil, err
	}
	for s.profile != nil {
		if err := s.profile.validateBlending(); err != nil {
			return nil, err
		}
		if s.profile.alternate != nil {
			s = s.profile.alternateBlending
			continue
		}
		break
	}
	return s, nil
}

// resolveColorSpace 解析颜色空间及数组首项的间接引用，不修改共享数组
// 入参: value 颜色空间对象
// 返回: Object 已解析定义, error 引用或类型错误
func (r *Reader) resolveColorSpace(value Object) (Object, error) {
	value, err := r.Resolve(value)
	if err != nil {
		return nil, err
	}
	array, ok := value.(Array)
	if !ok || len(array) == 0 {
		return value, nil
	}
	if _, ok := array[0].(Name); ok {
		return value, nil
	}
	head, err := r.Resolve(array[0])
	if err != nil {
		return nil, err
	}
	if _, ok := head.(Name); !ok {
		return nil, fmt.Errorf("invalid color space family")
	}
	array = append(Array(nil), array...)
	array[0] = head
	return array, nil
}

// readColorSpace 解析设备、校准或ICC颜色空间，普通着色不要求逆变换
// 入参: value 颜色空间定义
// 返回: *ColorSpace 颜色空间, error 格式或能力错误
func (r *Reader) readColorSpace(value Object) (*ColorSpace, error) {
	return r.readEffectiveColorSpace(value, false)
}

// readEffectiveColorSpace 读取原始或已按资源校验的设备及校准空间
// 入参: value 颜色定义, effective 是否已按资源校验并替换
// 返回: *ColorSpace 源空间, error 定义或配置错误
func (r *Reader) readEffectiveColorSpace(value Object, effective bool) (*ColorSpace, error) {
	return r.readEffectiveColorSpaceContext(context.Background(), value, effective)
}

// readEffectiveColorSpaceContext 在取消上下文内读取原始或已按资源校验的设备及校准空间
// 入参: ctx 取消上下文, value 颜色定义, effective 是否已按资源校验并替换
// 返回: *ColorSpace 源空间, error 定义、配置或取消错误
func (r *Reader) readEffectiveColorSpaceContext(ctx context.Context, value Object, effective bool) (*ColorSpace, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, err := r.resolveColorSpace(value)
	if err != nil {
		return nil, err
	}
	if name, ok := value.(Name); ok {
		if name == "DeviceGray" || name == "DeviceRGB" || name == "DeviceCMYK" {
			return &ColorSpace{Model: name}, nil
		}
	}
	if array, ok := value.(Array); ok && len(array) == 1 {
		if name, ok := array[0].(Name); ok && (name == "DeviceGray" || name == "DeviceRGB" || name == "DeviceCMYK") {
			return &ColorSpace{Model: name}, nil
		}
	}
	if array, ok := value.(Array); ok && len(array) == 2 && (array[0] == Name("CalRGB") || array[0] == Name("CalGray")) {
		return r.readCalibratedSpace(array)
	}
	if array, ok := value.(Array); ok && len(array) == 2 && array[0] == Name("ICCBased") {
		profile, err := r.readICCSourceSpaceContext(ctx, array, effective)
		if err != nil {
			return nil, err
		}
		model := map[int]Name{1: "DeviceGray", 3: "DeviceRGB", 4: "DeviceCMYK"}[profile.components()]
		return &ColorSpace{Model: model, profile: profile}, nil
	}
	return nil, &UnsupportedError{Feature: "color space"}
}

// readCalibratedSpace 将校准色转换为D50矩阵曲线，复用双向混合运算
// 入参: array 校准颜色空间
// 返回: *ColorSpace 颜色变换, error 参数错误
func (r *Reader) readCalibratedSpace(array Array) (*ColorSpace, error) {
	var calibrated *calRGBSpace
	var err error
	gray := array[0] == Name("CalGray")
	if gray {
		calibrated, err = r.readCalGray(array)
	} else {
		calibrated, err = r.readCalRGB(array)
	}
	if err != nil {
		return nil, err
	}
	return calibratedSpaceFrom(calibrated, gray)
}

// Space 返回输出设备的原生过程空间
// 返回: *ColorSpace 原生过程空间，空设备返回nil
func (d *ColorantDevice) Space() *ColorSpace {
	if d == nil {
		return nil
	}
	return d.space
}

// Spots 返回输出设备的额外色料列表副本
// 返回: []Name 额外色料副本，空设备返回nil
func (d *ColorantDevice) Spots() []Name {
	if d == nil {
		return nil
	}
	return slices.Clone(d.spots)
}

// CompositeOpaque 按不透明分色套印规则合成原生通道，显式零值仍标记命名通道
// 入参: out 输出缓冲，可与backdrop相同, backdrop 过程色及专色背景, source 已求值的原生色料, overprint 是否保留未标记通道
// 返回: error 分量错误或仍需合成备用色，错误时不修改输出
func (d *ColorantDevice) CompositeOpaque(out, backdrop []float64, source ColorantResult, overprint bool) error {
	components, marked, err := d.validateComposite(out, backdrop, source, 1, 1, false)
	if err != nil {
		return err
	}
	if !marked || overprint {
		copy(out, backdrop)
	} else {
		clear(out)
		if d.space.Model != "DeviceCMYK" {
			for c := 0; c < components; c++ {
				out[c] = 1
			}
		}
	}
	for c := 0; c < components; c++ {
		if source.ProcessMask[c] {
			out[c] = source.Process.Values[c]
		}
	}
	for c, mask := range source.SpotMask {
		if mask {
			out[components+c] = source.Spots[c]
		}
	}
	return nil
}

// Composite 按PDF透明模型分别合成过程色和原生专色，未指定通道按无色料计算，不执行套印
// 入参: out 输出缓冲，可与backdrop相同, backdrop 非预乘过程色及专色背景, source 原生源色料, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 标准混合模式
// 返回: float64 结果透明度, error 定义错误或仍需合成备用色，错误时不修改输出
func (d *ColorantDevice) Composite(out, backdrop []float64, source ColorantResult, backdropAlpha, sourceAlpha float64, mode Name) (float64, error) {
	return d.composite(out, backdrop, source, backdropAlpha, sourceAlpha, mode, false)
}

// CompositeOverprint 按兼容套印和当前混合模式合成原生色料，源掩码须已按套印模式选择
// 入参: out 输出缓冲，可与backdrop相同, backdrop 非预乘背景, source 原生源色料, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 当前混合模式
// 返回: float64 结果透明度, error 定义错误或仍需合成备用色，错误时不修改输出
func (d *ColorantDevice) CompositeOverprint(out, backdrop []float64, source ColorantResult, backdropAlpha, sourceAlpha float64, mode Name) (float64, error) {
	return d.composite(out, backdrop, source, backdropAlpha, sourceAlpha, mode, true)
}

// composite 统一原生透明合成，兼容套印先计算未标记通道的隐式组贡献
// 入参: out 输出缓冲, backdrop 背景分量, source 原生源色料, backdropAlpha 背景透明度, sourceAlpha 源透明度, mode 混合模式, overprint 是否兼容套印
// 返回: float64 结果透明度, error 定义或数值错误
func (d *ColorantDevice) composite(out, backdrop []float64, source ColorantResult, backdropAlpha, sourceAlpha float64, mode Name, overprint bool) (float64, error) {
	if d == nil || d.space == nil || !d.space.Device() {
		return 0, fmt.Errorf("invalid native colorant device")
	}
	group := ColorantGroup{Space: d.space, Device: d}
	return group.composite(out, backdrop, source, backdropAlpha, sourceAlpha, mode, overprint)
}

// validateComposite 校验输出缓冲和原生通道，零透明度不读取未定义颜色
// 入参: out 输出缓冲, backdrop 背景分量, source 源色料, backdropAlpha 背景透明度, sourceAlpha 源透明度, overprint 是否忽略未标记源分量
// 返回: int 过程分量数, bool 是否指定色料, error 定义或数值错误
func (d *ColorantDevice) validateComposite(out, backdrop []float64, source ColorantResult, backdropAlpha, sourceAlpha float64, overprint bool) (int, bool, error) {
	if d == nil || d.space == nil || !d.space.Device() {
		return 0, false, fmt.Errorf("invalid native colorant device")
	}
	group := ColorantGroup{Space: d.space, Device: d}
	return group.validateComposite(out, backdrop, source, backdropAlpha, sourceAlpha, overprint)
}

// ReadColorantSpace 读取分色、多色或索引基础空间，解析资源别名及实际选用的默认备用色
// 入参: object 源颜色空间, resources 当前资源字典
// 返回: *ColorantSpace 只读色料定义，普通设备色为nil, error 定义错误
func (r *Reader) ReadColorantSpace(object Object, resources Dictionary) (*ColorantSpace, error) {
	object, err := r.resourceColorSpace(object, resources)
	if err != nil {
		return nil, err
	}
	return r.readColorantSpace(object, true)
}

// readColorantSpace 编译已解析的色料或索引基础空间，不重复替换默认色
// 入参: object 颜色空间, effective 是否已按资源校验并替换
// 返回: *ColorantSpace 色料定义，非色料空间为nil, error 定义错误
func (r *Reader) readColorantSpace(object Object, effective bool) (*ColorantSpace, error) {
	return r.readColorantDefinition(context.Background(), object, effective, 0)
}

// readColorantSpaceContext 在取消上下文内编译已解析的色料或索引基础空间
// 入参: ctx 取消上下文, object 颜色空间, effective 是否已按资源校验并替换
// 返回: *ColorantSpace 色料定义，非色料空间为nil, error 定义或取消错误
func (r *Reader) readColorantSpaceContext(ctx context.Context, object Object, effective bool) (*ColorantSpace, error) {
	return r.readColorantDefinition(ctx, object, effective, 0)
}

// readColorantDefinition 限制索引基础空间的递归深度，不重复展开源定义
// 入参: ctx 取消上下文, object 颜色空间, effective 是否已按资源校验并替换, depth 索引嵌套深度
// 返回: *ColorantSpace 色料定义，非色料空间为nil, error 定义或取消错误
func (r *Reader) readColorantDefinition(ctx context.Context, object Object, effective bool, depth int) (*ColorantSpace, error) {
	ctx, state, err := consumeColorParseNode(ctx)
	if err != nil {
		return nil, err
	}
	object, err = r.resolveColorSpace(object)
	if err != nil {
		return nil, err
	}
	array, ok := object.(Array)
	if !ok || len(array) == 0 {
		return nil, nil
	}
	if array[0] == Name("Indexed") && len(array) == 4 {
		ptr := reflect.ValueOf(array).Pointer()
		if state.activeArrays[ptr] {
			return nil, fmt.Errorf("cyclic color space")
		}
		if state.activeArrays == nil {
			state.activeArrays = make(map[uintptr]bool, 4)
		}
		state.activeArrays[ptr] = true
		defer delete(state.activeArrays, ptr)
		return r.readColorantDefinition(ctx, array[1], effective, depth+1)
	}
	if array[0] == Name("Separation") {
		separation, err := r.readSeparationSpaceContext(ctx, array, effective, depth)
		if err != nil {
			return nil, err
		}
		return separation.colorants, nil
	}
	if array[0] == Name("DeviceN") {
		tint, err := r.readDeviceNSpaceContext(ctx, array, effective, depth)
		if err != nil {
			return nil, err
		}
		return tint.colorants, nil
	}
	return nil, nil
}

// Resolve 按设备能力选择原生色料或备用画刷，NChannel逐分量处理而DeviceN整体回退
// 入参: tints 源浓度, device 输出设备，nil使用设备RGB, intent 渲染意图, softMask 是否用于软遮罩组
// 返回: ColorantResult 独立过程色、专色和备用色, error 浓度或颜色变换错误
func (s *ColorantSpace) Resolve(tints []float64, device *ColorantDevice, intent Name, softMask bool) (ColorantResult, error) {
	return s.ResolveInGroup(tints, device, nil, intent, softMask)
}

// ResolveInGroup 在指定组空间求值过程色，设备专色独立保留，软遮罩只使用备用色
// 入参: tints 源浓度, device 输出设备，nil使用设备RGB, group 组混合空间，nil继承设备, intent 渲染意图, softMask 是否用于软遮罩组
// 返回: ColorantResult 组过程色、设备专色与备用色, error 浓度或颜色变换错误
func (s *ColorantSpace) ResolveInGroup(tints []float64, device *ColorantDevice, group *ColorSpace, intent Name, softMask bool) (ColorantResult, error) {
	var result ColorantResult
	if s == nil || len(tints) != len(s.Names) || s.separation == nil && s.tint == nil {
		return result, fmt.Errorf("invalid colorant component count")
	}
	for _, value := range tints {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return result, fmt.Errorf("invalid colorant tint")
		}
	}
	if device == nil {
		device = &ColorantDevice{space: &ColorSpace{Model: "DeviceRGB"}}
	}
	if device.space == nil || !device.space.Device() {
		return result, fmt.Errorf("invalid native colorant device")
	}
	output := device.space
	if group != nil {
		definition := ColorantGroup{Space: group, Device: device}
		if err := definition.validate("Normal"); err != nil {
			return result, err
		}
		output = group
	}
	process := output.Device() && output.Equal(device.space)
	if s.separation != nil {
		name := s.Names[0]
		if name == "None" {
			return result, nil
		}
		if name == "All" {
			value := math.Max(0, math.Min(1, tints[0]))
			values := [4]float64{}
			for c := 0; c < output.Components(); c++ {
				values[c], result.ProcessMask[c] = value, true
				if output.Model != "DeviceCMYK" {
					values[c] = 1 - value
				}
			}
			if !process {
				var err error
				values, err = output.Convert([]float64{1 - value}, &ColorSpace{Model: "DeviceGray"}, intent)
				if err != nil {
					return ColorantResult{}, err
				}
			}
			paint, err := colorantProcessPaint(values, output, intent)
			if err != nil {
				return ColorantResult{}, err
			}
			result.Process = &paint
			if !softMask {
				result.Spots, result.SpotMask = make([]float64, len(device.spots)), make([]bool, len(device.spots))
				for i := range result.Spots {
					result.Spots[i], result.SpotMask[i] = value, true
				}
			}
			return result, nil
		}
		if !softMask && device.available(name, process) {
			return device.native(s.Names, tints, intent)
		}
		paint, err := s.separation.alternatePaint(tints[0], intent)
		if err != nil {
			return result, err
		}
		if !paint.None {
			paint.Alpha = 1
			result.Alternates = []Paint{paint}
		}
		return result, nil
	}
	if !s.NChannel {
		available, any := !softMask, false
		for _, name := range s.Names {
			if name != "None" {
				available, any = available && device.available(name, process), true
			}
		}
		if !any {
			return result, nil
		}
		if available {
			return device.native(s.Names, tints, intent)
		}
		paint, err := s.tint.alternatePaint(tints, intent)
		if err != nil {
			return result, err
		}
		if !paint.None {
			paint.Alpha = 1
			result.Alternates = []Paint{paint}
		}
		return result, nil
	}
	if s.Process != nil {
		values, mask := [4]float64{}, [4]bool{}
		for i, channel := range s.Process.Channels {
			if channel >= 0 {
				values[channel], mask[channel] = math.Max(0, math.Min(1, tints[i])), true
			}
		}
		if mask != ([4]bool{}) {
			space := s.Process.Space
			if s.lab != nil {
				color := s.lab.color(functionValue(values[0], 0, 100), functionValue(values[1], s.lab.rangeAB[0], s.lab.rangeAB[1]), functionValue(values[2], s.lab.rangeAB[2], s.lab.rangeAB[3]))
				values = [4]float64{float64(color.R) / 65535, float64(color.G) / 65535, float64(color.B) / 65535}
			}
			converted, err := output.Convert(values[:space.Components()], space, intent)
			if err != nil {
				return ColorantResult{}, err
			}
			if !output.Equal(space) || softMask {
				mask = [4]bool{}
				for c := 0; c < output.Components(); c++ {
					mask[c] = true
				}
			}
			paint, err := colorantProcessPaint(converted, output, intent)
			if err != nil {
				return ColorantResult{}, err
			}
			result.Process, result.ProcessMask = &paint, mask
		}
	}
	for i, name := range s.Names {
		if s.Process != nil && s.Process.Channels[i] >= 0 {
			continue
		}
		if !softMask && device.available(name, process) {
			if result.Spots == nil {
				result.Spots, result.SpotMask = make([]float64, len(device.spots)), make([]bool, len(device.spots))
			}
			index := device.index[name]
			result.Spots[index], result.SpotMask[index] = math.Max(0, math.Min(1, tints[i])), true
			continue
		}
		paint, err := s.spots[i].alternatePaint(tints[i], intent)
		if err != nil {
			return ColorantResult{}, err
		}
		if !paint.None {
			paint.Alpha = 1
			result.Alternates = append(result.Alternates, paint)
		}
	}
	return result, nil
}

// available 判断色料是否可在当前组使用，非原生组不直接访问设备四色
// 入参: name 源色料名, process 是否可访问原生过程通道
// 返回: bool 是否可直接绘制
func (d *ColorantDevice) available(name Name, process bool) bool {
	if nChannelCMYKComponent(name) >= 0 {
		return process && d.space.Model == "DeviceCMYK"
	}
	_, ok := d.index[name]
	return ok
}

// nativeAvailable 判断完全不可见的备用色是否仍有可用的设备色料，不求值备用函数
// 入参: device 输出设备, group 组混合空间
// 返回: bool 是否仍有原生输出
func (s *ColorantSpace) nativeAvailable(device *ColorantDevice, group *ColorSpace) bool {
	if s == nil || s.none || device == nil || device.space == nil || !device.space.Device() {
		return false
	}
	process := group == nil || group.Device() && group.Equal(device.space)
	if s.separation != nil {
		return s.Names[0] == "All" || device.available(s.Names[0], process)
	}
	if s.NChannel {
		if s.Process != nil {
			for _, channel := range s.Process.Channels {
				if channel >= 0 {
					return true
				}
			}
		}
		for _, name := range s.Names {
			if device.available(name, process) {
				return true
			}
		}
		return false
	}
	any := false
	for _, name := range s.Names {
		if name != "None" {
			if !device.available(name, process) {
				return false
			}
			any = true
		}
	}
	return any
}

// colorSpaceVisible 区分屏幕备用色不可见与设备原生色料仍可输出，不解码被丢弃的图像
// 入参: object 已按资源映射的颜色空间
// 返回: bool 是否有输出, error 空间定义错误
func (p *pageInterpreter) colorSpaceVisible(object Object) (bool, error) {
	none, err := p.reader.colorSpaceNoneContext(p.ctx, object, true)
	if err != nil || !none {
		return !none, err
	}
	if p.visitor.ColorantDevice == nil || p.maskGroup != nil {
		return false, nil
	}
	space, err := p.reader.readColorantSpaceContext(p.ctx, object, true)
	return space.nativeAvailable(p.visitor.ColorantDevice, p.blendingSpace), err
}

// paintVisible 保留原生色料可用的画刷，None源色料仍不参与裁剪外的着色
// 入参: paint 当前画刷
// 返回: bool 是否有备用色或原生色料输出
func (p *pageInterpreter) paintVisible(paint Paint) bool {
	return !paint.None || p.maskGroup == nil && paint.Colorant != nil && paint.Colorant.Space.nativeAvailable(p.visitor.ColorantDevice, p.blendingSpace)
}

// native 映射已确认可用的源色料，None不标记设备通道
// 入参: names 源色料名, tints 源浓度, intent 渲染意图
// 返回: ColorantResult 原生通道, error 颜色变换错误
func (d *ColorantDevice) native(names []Name, tints []float64, intent Name) (ColorantResult, error) {
	result, values := ColorantResult{}, [4]float64{}
	for i, name := range names {
		if name == "None" {
			continue
		}
		value := math.Max(0, math.Min(1, tints[i]))
		if channel := nChannelCMYKComponent(name); channel >= 0 {
			values[channel], result.ProcessMask[channel] = value, true
		} else {
			if result.Spots == nil {
				result.Spots, result.SpotMask = make([]float64, len(d.spots)), make([]bool, len(d.spots))
			}
			index := d.index[name]
			result.Spots[index], result.SpotMask[index] = value, true
		}
	}
	if result.ProcessMask != ([4]bool{}) {
		paint, err := colorantProcessPaint(values, d.space, intent)
		if err != nil {
			return ColorantResult{}, err
		}
		result.Process = &paint
	}
	return result, nil
}

// outputComponents 返回着色函数的输出数，不使用嵌套变换后的显示分量数
// 返回: int 备用空间输入数
func (s *deviceNSpace) outputComponents() int {
	if s.nested != nil {
		return s.nested.components
	}
	return s.alternate.Components()
}

// paint 按专色浓度生成备用空间颜色并保留原始分量
// 入参: tints 各分量专色浓度, intent 渲染意图
// 返回: Paint 颜色, error 颜色转换错误
func (s *deviceNSpace) paint(tints []float64, intent Name) (Paint, error) {
	paint, err := s.alternatePaint(tints, intent)
	if err == nil && s.colorants != nil && !s.colorants.none {
		paint.Colorant = newColorantPaint(s.colorants, tints)
	}
	return paint, err
}

// alternatePaint 求值备用色而不创建源浓度快照，保留原生过程分量映射
// 入参: tints 色料浓度, intent 渲染意图
// 返回: Paint 备用空间画刷, error 颜色错误
func (s *deviceNSpace) alternatePaint(tints []float64, intent Name) (Paint, error) {
	if s.none {
		_, err := s.values(tints...)
		return Paint{SourceSpace: "DeviceN", None: true}, err
	}
	values, err := s.values(tints...)
	if err != nil {
		return Paint{}, err
	}
	rgb, err := s.alternate.SRGB(values[:s.alternate.Components()], intent)
	if err != nil {
		return Paint{}, err
	}
	paint := Paint{SourceSpace: "DeviceN", RGB: rgb, Space: s.alternate, Values: values, Process: s.process}
	if s.alternate.Model == "DeviceCMYK" && !s.alternate.Calibrated() {
		paint.CMYK = values
		paint.HasCMYK = true
	}
	return paint, nil
}

// values 将专色浓度映射到备用空间的有效分量区间
// 入参: tints 各分量专色浓度
// 返回: [4]float64 备用空间分量, error 着色函数错误
func (s *deviceNSpace) values(tints ...float64) ([4]float64, error) {
	var values [4]float64
	if len(tints) != s.components {
		return values, fmt.Errorf("invalid DeviceN component count")
	}
	for _, tint := range tints {
		if math.IsNaN(tint) || math.IsInf(tint, 0) {
			return values, fmt.Errorf("invalid DeviceN tint")
		}
	}
	if s.none {
		return values, nil
	}
	if s.sampled != nil {
		var buffer [32]float64
		input := buffer[:min(s.components, len(buffer))]
		if s.components > len(buffer) {
			input = make([]float64, s.components)
		}
		for i, tint := range tints {
			input[i] = math.Max(0, math.Min(1, tint))
		}
		s.sampled.evaluate(input, values[:s.outputComponents()])
	} else if s.transform != nil {
		var err error
		values, err = s.transform.evaluate(math.Max(0, math.Min(1, tints[0])))
		if err != nil {
			return values, err
		}
	} else if s.program != nil {
		var buffer [32]float64
		input := buffer[:min(s.components, len(buffer))]
		if s.components > len(buffer) {
			input = make([]float64, s.components)
		}
		for i, value := range tints {
			input[i] = math.Max(s.input[2*i], math.Min(s.input[2*i+1], math.Max(0, math.Min(1, value))))
		}
		if err := s.program.evaluate(input, values[:s.outputComponents()]); err != nil {
			return values, err
		}
		values = clipGradientValue(values, s.output)
	} else if s.processInputs != nil {
		for c, input := range s.processInputs {
			low, high := s.output[2*c], s.output[2*c+1]
			if input < 0 {
				values[c] = low
				continue
			}
			values[c] = functionValue(math.Max(0, math.Min(1, tints[input])), low, high)
		}
		values = clipGradientValue(values, s.output)
	} else {
		for c, expression := range s.expressions {
			values[c] = expression[0]
			for j, coefficient := range expression[1:] {
				value := math.Max(s.input[2*j], math.Min(s.input[2*j+1], math.Max(0, math.Min(1, tints[j]))))
				values[c] += coefficient * value
			}
			if math.IsNaN(values[c]) || math.IsInf(values[c], 0) {
				return [4]float64{}, fmt.Errorf("nonfinite DeviceN tint result")
			}
		}
		values = clipGradientValue(values, s.output)
	}
	if s.nested != nil {
		return s.nested.values(values[:s.nested.components])
	}
	if s.lab != nil {
		color := s.lab.color(values[0], values[1], values[2])
		return [4]float64{float64(color.R) / 65535, float64(color.G) / 65535, float64(color.B) / 65535}, nil
	}
	if profile := s.alternate.profile; profile != nil && profile.ranges != nil {
		return profile.normalize(values[:s.alternate.Components()]), nil
	}
	for c := 0; c < s.alternate.Components(); c++ {
		values[c] = math.Max(0, math.Min(1, values[c]))
	}
	return values, nil
}

// readSingleDeviceN 解析单分量DeviceN颜色空间，不将专色浓度解释为设备灰度
// 入参: ctx 取消上下文, space 颜色空间数组, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: *deviceNSpace 着色定义, error 解析、未支持的分量或取消错误
func (r *Reader) readSingleDeviceN(ctx context.Context, space Array, effective bool, depth int) (*deviceNSpace, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	names, none, err := r.deviceNColorants(space)
	if err != nil {
		return nil, err
	}
	if len(names) != 1 {
		return nil, &UnsupportedError{Feature: "DeviceN component count"}
	}
	if none {
		if err := r.ignoredTintSpace(space); err != nil {
			return nil, err
		}
		return &deviceNSpace{alternate: &ColorSpace{Model: "DeviceRGB"}, components: 1, none: true}, nil
	}
	alternate, err := r.readTintAlternateContext(ctx, space[2], effective, depth+1)
	if err != nil {
		return nil, err
	}
	transform, err := r.readGradientFunctionContext(ctx, space[3], alternate.components, 0)
	if err != nil {
		return nil, err
	}
	result := &deviceNSpace{alternate: alternate.space, lab: alternate.lab, transform: transform, components: 1, none: alternate.none}
	if alternate.separation != nil || alternate.deviceN != nil {
		result.nested, result.none = alternate, alternate.none
	}
	return result, nil
}

// readDeviceNSpace 读取原始多色或已校验的默认空间替换，限制嵌套深度
// 入参: space 多色数组, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: *deviceNSpace 专色变换, error 定义或函数错误
func (r *Reader) readDeviceNSpace(space Array, effective bool, depth int) (*deviceNSpace, error) {
	return r.readDeviceNSpaceContext(context.Background(), space, effective, depth)
}

// readDeviceNSpaceContext 在取消上下文内读取原始多色或已校验的默认空间替换
// 入参: ctx 取消上下文, space 多色数组, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: *deviceNSpace 专色变换, error 定义、函数、预算或取消错误
func (r *Reader) readDeviceNSpaceContext(ctx context.Context, space Array, effective bool, depth int) (*deviceNSpace, error) {
	ctx, state, err := consumeColorParseNode(ctx)
	if err != nil {
		return nil, err
	}
	if len(space) != 4 && len(space) != 5 || space[0] != Name("DeviceN") {
		return nil, fmt.Errorf("invalid DeviceN color space")
	}
	ptr := reflect.ValueOf(space).Pointer()
	if state.activeArrays[ptr] {
		return nil, fmt.Errorf("cyclic DeviceN color space")
	}
	if state.activeArrays == nil {
		state.activeArrays = make(map[uintptr]bool, 4)
	}
	state.activeArrays[ptr] = true
	defer delete(state.activeArrays, ptr)
	ctx = withGradientParseBudget(ctx, r)
	object, err := r.Resolve(space[1])
	if err != nil {
		return nil, err
	}
	var result *deviceNSpace
	if names, ok := object.(Array); ok && len(names) == 1 {
		result, err = r.readSingleDeviceN(ctx, space, effective, depth)
	} else {
		result, err = r.readMultiDeviceN(ctx, space, effective, depth)
	}
	if err != nil {
		return nil, err
	}
	names, none, err := r.deviceNColorants(space)
	if err != nil {
		return nil, err
	}
	fallback := *result
	result.colorants = &ColorantSpace{Names: names, tint: &fallback, none: none}
	if err := r.applyNChannelProcess(ctx, space, result, effective, depth); err != nil {
		return nil, err
	}
	return result, nil
}

// readMultiDeviceN 读取多分量专色的备用空间、区间和着色函数
// 入参: ctx 取消上下文, space 多色定义, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: *deviceNSpace 专色变换, error 解析、预算或取消错误
func (r *Reader) readMultiDeviceN(ctx context.Context, space Array, effective bool, depth int) (*deviceNSpace, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	names, none, err := r.deviceNColorants(space)
	if err != nil {
		return nil, err
	}
	if none {
		if err := r.ignoredTintSpace(space); err != nil {
			return nil, err
		}
		return &deviceNSpace{alternate: &ColorSpace{Model: "DeviceRGB"}, components: len(names), none: true}, nil
	}
	alternate, err := r.readTintAlternateContext(ctx, space[2], effective, depth+1)
	if err != nil {
		return nil, err
	}
	value, err := r.Resolve(space[3])
	if err != nil {
		return nil, err
	}
	stream, ok := value.(*Stream)
	var kind Object
	if ok {
		if stream == nil {
			return nil, fmt.Errorf("invalid DeviceN tint function")
		}
		kind, err = r.Resolve(stream.Dictionary["FunctionType"])
		if err != nil {
			return nil, err
		}
	}
	if kind == Integer(0) {
		function, err := r.readSampledFunctionContext(ctx, stream, len(names), alternate.components)
		if err != nil {
			return nil, err
		}
		result := &deviceNSpace{alternate: alternate.space, lab: alternate.lab, components: len(names), sampled: function, none: alternate.none}
		if alternate.separation != nil || alternate.deviceN != nil {
			result.nested = alternate
		}
		return result, nil
	}
	if !ok || kind != Integer(4) {
		return nil, &UnsupportedError{Feature: "DeviceN tint function"}
	}
	state := gradientStateFromContext(ctx, r)
	calcKey := streamFunctionKey{stream: stream, inputs: len(names), outputs: alternate.components}
	cached := state.calculators[calcKey]
	if cached == nil {
		input, err := r.numberArray(stream.Dictionary["Domain"], 2*len(names))
		if err != nil {
			return nil, err
		}
		output, err := r.numberArray(stream.Dictionary["Range"], 2*alternate.components)
		if err != nil {
			return nil, err
		}
		if !finiteFloats(input) || !finiteFloats(output) {
			return nil, fmt.Errorf("invalid DeviceN tint bounds")
		}
		for _, bounds := range [][]float64{input, output} {
			for i := 0; i < len(bounds); i += 2 {
				if bounds[i] > bounds[i+1] {
					return nil, fmt.Errorf("invalid DeviceN tint bounds")
				}
			}
		}
		data, err := r.DecodeStreamContext(ctx, stream)
		if err != nil {
			return nil, err
		}
		program, err := newCalculatorFunction(data, r.warning)
		if err != nil {
			return nil, err
		}
		state.addBytes(max(int64(len(data)), calculatorProgramBytes(program)))
		cached = &cachedCalculator{input: input, output: output}
		expressions, err := affineCalculator(data, len(names), alternate.components)
		if err == nil && affineExpressionsFinite(expressions, input) {
			cached.expressions = expressions
		} else {
			cached.program = program
		}
		inputs := make([]float64, len(names))
		var outputs [4]float64
		for i := range names {
			inputs[i] = input[2*i]
		}
		if err := program.evaluate(inputs, outputs[:alternate.components]); err != nil {
			return nil, err
		}
		if state.calculators == nil {
			state.calculators = make(map[streamFunctionKey]*cachedCalculator)
		}
		state.calculators[calcKey] = cached
	}
	s := &deviceNSpace{alternate: alternate.space, lab: alternate.lab, components: len(names), input: cached.input, output: cached.output, expressions: cached.expressions, program: cached.program, none: alternate.none}
	if alternate.separation != nil || alternate.deviceN != nil {
		s.nested = alternate
	}
	return s, nil
}

// readDeviceNAlternateContext 在取消上下文内读取专色备用空间，Lab在着色求值后转换为RGB
// 入参: ctx 取消上下文, object 备用颜色空间
// 返回: *ColorSpace 输出空间, *labSpace Lab变换, error 解析或取消错误
func (r *Reader) readDeviceNAlternateContext(ctx context.Context, object Object) (*ColorSpace, *labSpace, error) {
	return r.readDeviceNAlternateSpaceContext(ctx, object, false)
}

// readDeviceNAlternateSpaceContext 在取消上下文内读取原始或已按资源校验的专色备用空间
// 入参: ctx 取消上下文, object 备用定义, effective 是否已按资源校验并替换
// 返回: *ColorSpace 输出空间, *labSpace Lab变换, error 定义或取消错误
func (r *Reader) readDeviceNAlternateSpaceContext(ctx context.Context, object Object, effective bool) (*ColorSpace, *labSpace, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	object, err := r.resolveColorSpace(object)
	if err != nil {
		return nil, nil, err
	}
	if array, ok := object.(Array); ok && len(array) == 2 && array[0] == Name("Lab") {
		lab, err := r.readLab(array)
		return &ColorSpace{Model: "DeviceRGB", mapped: true}, lab, err
	}
	space, err := r.readEffectiveColorSpaceContext(ctx, object, effective)
	return space, nil, err
}

// CMYKMask 返回可直接在设备四色空间绘制的过程通道
// 返回: [4]bool 参与绘制的四色通道, bool 是否为未校准设备四色
func (p *ProcessColorants) CMYKMask() ([4]bool, bool) {
	var mask [4]bool
	if p == nil || p.Space == nil || p.Space.Model != "DeviceCMYK" || p.Space.Calibrated() {
		return mask, false
	}
	for _, channel := range p.Channels {
		if channel == -1 {
			continue
		}
		if channel < 0 || channel >= len(mask) {
			return [4]bool{}, false
		}
		mask[channel] = true
	}
	return mask, true
}

// applyNChannelProcess 按过程字典映射可直接输出的过程分量，保留备用着色函数校验
// 入参: ctx 取消上下文, space 多色定义, tint 已解析的备用变换, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: error 过程定义、预算或取消错误
func (r *Reader) applyNChannelProcess(ctx context.Context, space Array, tint *deviceNSpace, effective bool, depth int) error {
	ctx, _, err := consumeColorParseNode(ctx)
	if err != nil {
		return err
	}
	if len(space) != 5 {
		return nil
	}
	value, err := r.Resolve(space[4])
	if err != nil {
		return err
	}
	attrs := value.(Dictionary)
	subtype, err := r.Resolve(attrs["Subtype"])
	if err != nil || subtype != Name("NChannel") {
		return err
	}
	tint.colorants.NChannel = true
	names, _, err := r.deviceNColorants(space)
	if err != nil {
		return err
	}
	value, err = r.Resolve(attrs["Process"])
	if err != nil {
		return err
	}
	if value == nil {
		for _, name := range names {
			if nChannelCMYKComponent(name) >= 0 {
				return fmt.Errorf("missing NChannel process dictionary")
			}
		}
		tint.colorants.spots, err = r.readNChannelSpots(ctx, attrs, names, nil, effective, depth+1)
		return err
	}
	process, ok := value.(Dictionary)
	if !ok {
		return fmt.Errorf("invalid NChannel process dictionary")
	}
	output, lab, err := r.readDeviceNAlternateContext(ctx, process["ColorSpace"])
	if err != nil {
		return err
	}
	value, err = r.Resolve(process["Components"])
	if err != nil {
		return err
	}
	components, ok := value.(Array)
	if !ok || len(components) != output.Components() {
		return fmt.Errorf("invalid NChannel process components")
	}
	channels := make(map[Name]int, len(components)+4)
	for i, component := range components {
		value, err := r.Resolve(component)
		if err != nil {
			return err
		}
		name, ok := value.(Name)
		if _, exists := channels[name]; !ok || exists {
			return fmt.Errorf("invalid NChannel process component name")
		}
		if output.Model == "DeviceCMYK" {
			if index := nChannelCMYKComponent(name); index >= 0 && index != i {
				return fmt.Errorf("invalid NChannel CMYK component order")
			}
		}
		channels[name] = i
	}
	if output.Model == "DeviceCMYK" {
		for i, name := range [...]Name{"Cyan", "Magenta", "Yellow", "Black"} {
			channels[name] = i
		}
	}
	indices := make([]int, output.Components())
	for i := range indices {
		indices[i] = -1
	}
	spots, first := false, -1
	for i, name := range names {
		if output.Model != "DeviceCMYK" && nChannelCMYKComponent(name) >= 0 {
			return fmt.Errorf("multiple NChannel process color spaces")
		}
		channel, ok := channels[name]
		if !ok {
			spots = true
			continue
		}
		if indices[channel] >= 0 {
			return fmt.Errorf("duplicate NChannel process component")
		}
		indices[channel] = i
		if first < 0 {
			first = i
		}
	}
	if output.Model != "DeviceCMYK" && first >= 0 {
		for channel, index := range indices {
			if index != first+channel {
				return fmt.Errorf("incomplete or unordered NChannel process components")
			}
		}
	}
	tint.colorants.spots, err = r.readNChannelSpots(ctx, attrs, names, channels, effective, depth+1)
	if err != nil {
		return err
	}
	tint.colorants.Process = &ProcessColorants{Space: output, Channels: make([]int, len(names))}
	tint.colorants.lab = lab
	for i, name := range names {
		tint.colorants.Process.Channels[i] = -1
		if channel, ok := channels[name]; ok {
			tint.colorants.Process.Channels[i] = channel
		}
	}
	if spots {
		return nil
	}
	tint.alternate, tint.lab = output, lab
	tint.nested, tint.none = nil, output.profile != nil && output.profile.alternate != nil && output.profile.alternate.invisible
	tint.process = &ProcessColorants{Space: output, Channels: make([]int, tint.components)}
	tint.input, tint.output = gradientUnitBounds(tint.components), gradientUnitBounds(output.Components())
	if lab != nil {
		tint.output = []float64{0, 100, lab.rangeAB[0], lab.rangeAB[1], lab.rangeAB[2], lab.rangeAB[3]}
	} else if output.profile != nil && output.profile.ranges != nil {
		ranges := output.profile.sourceRanges()
		tint.output = append([]float64(nil), ranges[:output.Components()*2]...)
	}
	tint.transform, tint.sampled, tint.program = nil, nil, nil
	tint.processInputs = nil
	expressions := make([]affineValue, output.Components())
	overflow := false
	for channel, input := range indices {
		low, high := tint.output[2*channel], tint.output[2*channel+1]
		expressions[channel] = make(affineValue, tint.components+1)
		expressions[channel][0] = low
		if input >= 0 {
			span := high - low
			if math.IsInf(span, 0) || math.IsNaN(span) {
				overflow = true
			} else {
				expressions[channel][input+1] = span
			}
			tint.process.Channels[input] = channel
		}
	}
	if overflow {
		tint.expressions = nil
		tint.processInputs = indices
	} else {
		tint.expressions = expressions
	}
	return nil
}

// readNChannelSpots 编译所用专色的独立分色定义，忽略过程分量的同名定义
// 入参: ctx 取消上下文, attrs 属性字典, names 色料名称, process 过程分量映射, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: []*separationSpace 按源分量保存的专色变换, error 专色定义、预算或取消错误
func (r *Reader) readNChannelSpots(ctx context.Context, attrs Dictionary, names []Name, process map[Name]int, effective bool, depth int) ([]*separationSpace, error) {
	ctx, state, err := consumeColorParseNode(ctx)
	if err != nil {
		return nil, err
	}
	ctx = withGradientParseBudget(ctx, r)
	var colorants Dictionary
	var spots []*separationSpace
	loaded := false
	for i, name := range names {
		if _, ok := process[name]; ok {
			continue
		}
		if !loaded {
			value, err := r.Resolve(attrs["Colorants"])
			if err != nil {
				return nil, err
			}
			var ok bool
			colorants, ok = value.(Dictionary)
			if !ok {
				return nil, fmt.Errorf("missing NChannel spot colorants")
			}
			loaded = true
			spots = make([]*separationSpace, len(names))
		}
		raw := colorants[name]
		ref, isRef := raw.(Reference)
		key := separationCacheKey{ref: ref, effective: effective}
		if isRef && state.separations != nil {
			if cached := state.separations[key]; cached != nil {
				if cached.name != name {
					return nil, fmt.Errorf("mismatched NChannel spot colorant %q", name)
				}
				spots[i] = cached
				continue
			}
		}
		value, err := r.resolveColorSpace(raw)
		if err != nil {
			return nil, err
		}
		definition, ok := value.(Array)
		if !ok || len(definition) != 4 || definition[0] != Name("Separation") {
			return nil, fmt.Errorf("invalid NChannel spot colorant %q", name)
		}
		value, err = r.Resolve(definition[1])
		if err != nil {
			return nil, err
		}
		if value != name {
			return nil, fmt.Errorf("mismatched NChannel spot colorant %q", name)
		}
		spots[i], err = r.readSeparationSpaceContext(ctx, definition, effective, depth)
		if err != nil {
			return nil, fmt.Errorf("NChannel spot colorant %q: %w", name, err)
		}
		if isRef {
			if state.separations == nil {
				state.separations = make(map[separationCacheKey]*separationSpace)
			}
			state.separations[key] = spots[i]
		}
	}
	return spots, nil
}

// deviceNColorants 读取色料名称，允许DeviceN重复None，禁止NChannel包含None
// 入参: space 多色颜色空间
// 返回: []Name 色料名称, bool 是否全部为None, error 定义错误
func (r *Reader) deviceNColorants(space Array) ([]Name, bool, error) {
	if len(space) != 4 && len(space) != 5 {
		return nil, false, fmt.Errorf("invalid DeviceN color space")
	}
	value, err := r.Resolve(space[1])
	if err != nil {
		return nil, false, err
	}
	array, ok := value.(Array)
	if !ok || len(array) == 0 {
		return nil, false, fmt.Errorf("invalid DeviceN colorants")
	}
	names, seen, none := make([]Name, len(array)), map[Name]bool{}, true
	for i, item := range array {
		value, err := r.Resolve(item)
		if err != nil {
			return nil, false, err
		}
		name, ok := value.(Name)
		if !ok || name == "All" || seen[name] && name != "None" {
			return nil, false, fmt.Errorf("invalid DeviceN colorant")
		}
		names[i], seen[name] = name, true
		none = none && name == "None"
	}
	if len(space) == 5 {
		value, err := r.Resolve(space[4])
		if err != nil {
			return nil, false, err
		}
		attrs, ok := value.(Dictionary)
		if !ok {
			return nil, false, fmt.Errorf("invalid DeviceN attributes")
		}
		subtype, err := r.Resolve(attrs["Subtype"])
		if err != nil {
			return nil, false, err
		}
		if subtype != nil && subtype != Name("DeviceN") && subtype != Name("NChannel") {
			return nil, false, fmt.Errorf("invalid DeviceN subtype")
		}
		if subtype == Name("NChannel") && seen["None"] {
			return nil, false, fmt.Errorf("invalid NChannel None colorant")
		}
	}
	return names, none, nil
}

// ignoredTintSpace 验证被忽略的备用空间和函数对象类型，不解码资源或求值
// 入参: space 分色或多色颜色空间
// 返回: error 对象类型或引用错误
func (r *Reader) ignoredTintSpace(space Array) error {
	alternate, err := r.resolveColorSpace(space[2])
	if err != nil {
		return err
	}
	switch value := normalizeDeviceColorSpace(alternate).(type) {
	case Name:
		if value != "DeviceGray" && value != "DeviceRGB" && value != "DeviceCMYK" {
			return fmt.Errorf("invalid alternate color space")
		}
	case Array:
		if len(value) == 0 || value[0] != Name("CalGray") && value[0] != Name("CalRGB") && value[0] != Name("Lab") && value[0] != Name("ICCBased") {
			return fmt.Errorf("invalid alternate color space")
		}
	default:
		return fmt.Errorf("invalid alternate color space")
	}
	function, err := r.Resolve(space[3])
	if err != nil {
		return err
	}
	switch function.(type) {
	case Dictionary, *Stream:
		return nil
	default:
		return fmt.Errorf("invalid tint function")
	}
}

// colorSpaceNoneContext 在取消上下文内判断原始或已按资源校验的空间是否完全不绘制
// 入参: ctx 取消上下文, object 颜色空间, effective 是否已按资源校验并替换
// 返回: bool 是否不产生输出, error 色料、变换或取消错误
func (r *Reader) colorSpaceNoneContext(ctx context.Context, object Object, effective bool) (bool, error) {
	return r.colorSpaceNoneDepth(ctx, object, effective, 0)
}

// colorSpaceNoneDepth 在嵌套深度上限内判断颜色空间是否完全不产生输出
// 入参: ctx 取消上下文, object 颜色空间, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: bool 是否不产生输出, error 色料、变换、递归或取消错误
func (r *Reader) colorSpaceNoneDepth(ctx context.Context, object Object, effective bool, depth int) (bool, error) {
	ctx, state, err := consumeColorParseNode(ctx)
	if err != nil {
		return false, err
	}
	object, err = r.resolveColorSpace(object)
	if err != nil {
		return false, err
	}
	array, ok := object.(Array)
	if !ok || len(array) == 0 {
		return false, nil
	}
	if array[0] == Name("Indexed") && len(array) == 4 {
		ptr := reflect.ValueOf(array).Pointer()
		if state.activeArrays[ptr] {
			return false, fmt.Errorf("cyclic color space")
		}
		if state.activeArrays == nil {
			state.activeArrays = make(map[uintptr]bool, 4)
		}
		state.activeArrays[ptr] = true
		defer delete(state.activeArrays, ptr)
		object, err = r.resolveColorSpace(array[1])
		if err != nil {
			return false, err
		}
		array, ok = object.(Array)
		if !ok || len(array) == 0 {
			return false, nil
		}
	}
	switch array[0] {
	case Name("ICCBased"):
		stream, _, err := r.iccProfileStream(array)
		if err != nil {
			return false, err
		}
		alternate, err := r.Resolve(stream.Dictionary["Alternate"])
		if err != nil {
			return false, err
		}
		family := colorSpaceFamily(alternate)
		if alternate == nil || family == "DeviceGray" || family == "DeviceRGB" || family == "DeviceCMYK" || family == "CalGray" || family == "CalRGB" || family == "Lab" {
			return false, nil
		}
		space, err := r.readICCSourceSpaceContext(ctx, array, effective)
		if err != nil {
			return false, err
		}
		return space.alternate != nil && space.alternate.invisible, nil
	case Name("Separation"):
		if len(array) != 4 {
			return false, fmt.Errorf("invalid Separation color space")
		}
		value, err := r.Resolve(array[1])
		if err != nil {
			return false, err
		}
		if value == Name("None") {
			return true, r.ignoredTintSpace(array)
		}
		alternate, err := r.resolveColorSpace(array[2])
		if err != nil {
			return false, err
		}
		if family := colorSpaceFamily(alternate); family == "ICCBased" || effective && (family == "Separation" || family == "DeviceN") {
			space, err := r.readSeparationSpaceContext(ctx, array, effective, depth)
			if err != nil {
				return false, err
			}
			return space.none, nil
		}
	case Name("DeviceN"):
		names, none, err := r.deviceNColorants(array)
		if err != nil {
			return false, err
		}
		if none {
			return true, r.ignoredTintSpace(array)
		}
		alternate, err := r.resolveColorSpace(array[2])
		if err != nil {
			return false, err
		}
		if family := colorSpaceFamily(alternate); family == "ICCBased" || effective && (family == "Separation" || family == "DeviceN") {
			space, err := r.readDeviceNSpaceContext(ctx, array, effective, depth)
			if err != nil {
				return false, err
			}
			return space.none, nil
		}
		if len(array) == 5 {
			value, err := r.Resolve(array[4])
			if err != nil {
				return false, err
			}
			if attrs, ok := value.(Dictionary); ok {
				subtype, err := r.Resolve(attrs["Subtype"])
				if err != nil {
					return false, err
				}
				if subtype == Name("NChannel") {
					procVal, err := r.Resolve(attrs["Process"])
					if err != nil {
						return false, err
					}
					if process, ok := procVal.(Dictionary); ok {
						compVal, err := r.Resolve(process["Components"])
						if err != nil {
							return false, err
						}
						if components, ok := compVal.(Array); ok {
							channels := make(map[Name]bool, len(components)+4)
							for i, item := range components {
								if i&255 == 0 {
									if err := ctx.Err(); err != nil {
										return false, err
									}
								}
								v, err := r.Resolve(item)
								if err != nil {
									return false, err
								}
								if name, ok := v.(Name); ok {
									channels[name] = true
								}
							}
							procSpace, err := r.resolveColorSpace(process["ColorSpace"])
							if err != nil {
								return false, err
							}
							cmyk := normalizeDeviceColorSpace(procSpace) == Name("DeviceCMYK")
							if !cmyk {
								if iccArr, ok := procSpace.(Array); ok && len(iccArr) == 2 && iccArr[0] == Name("ICCBased") {
									_, count, err := r.iccProfileStream(iccArr)
									if err != nil && isFatalReaderError(err) {
										return false, err
									}
									if err == nil && count == 4 {
										cmyk = true
									}
								}
							}
							if cmyk {
								for _, name := range [...]Name{"Cyan", "Magenta", "Yellow", "Black"} {
									channels[name] = true
								}
							}
							allProcess := true
							for _, name := range names {
								if !channels[name] {
									allProcess = false
									break
								}
							}
							if allProcess {
								procNone, err := r.colorSpaceNoneDepth(ctx, procSpace, false, depth+1)
								if err != nil || !procNone {
									return false, err
								}
								space, err := r.readDeviceNSpaceContext(ctx, array, effective, depth)
								if err != nil {
									return false, err
								}
								return space.none, nil
							}
						}
					}
				}
			}
		}
	}
	return false, nil
}

// readSeparationSpaceContext 在取消上下文内读取原始分色或已校验的默认空间替换
// 入参: ctx 取消上下文, space 分色数组, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: *separationSpace 分色变换, error 定义、函数或取消错误
func (r *Reader) readSeparationSpaceContext(ctx context.Context, space Array, effective bool, depth int) (*separationSpace, error) {
	result, err := r.compileSeparationSpace(ctx, space, effective, depth)
	if err != nil {
		return nil, err
	}
	result.colorants = &ColorantSpace{Names: []Name{result.name}, separation: result}
	return result, nil
}

// compileSeparationSpace 编译分色备用变换，不保留Reader或源资源字典
// 入参: ctx 取消上下文, space 分色数组, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: *separationSpace 分色变换, error 定义、函数、预算或取消错误
func (r *Reader) compileSeparationSpace(ctx context.Context, space Array, effective bool, depth int) (*separationSpace, error) {
	ctx, state, err := consumeColorParseNode(ctx)
	if err != nil {
		return nil, err
	}
	if len(space) != 4 || space[0] != Name("Separation") {
		return nil, fmt.Errorf("invalid Separation color space")
	}
	ptr := reflect.ValueOf(space).Pointer()
	if state.activeArrays[ptr] {
		return nil, fmt.Errorf("cyclic Separation color space")
	}
	if state.activeArrays == nil {
		state.activeArrays = make(map[uintptr]bool, 4)
	}
	state.activeArrays[ptr] = true
	defer delete(state.activeArrays, ptr)
	colorant, err := r.Resolve(space[1])
	if err != nil {
		return nil, err
	}
	name, ok := colorant.(Name)
	if !ok {
		return nil, fmt.Errorf("invalid Separation colorant")
	}
	if name == "All" || name == "None" {
		if err := r.ignoredTintSpace(space); err != nil {
			return nil, err
		}
		model := Name("DeviceRGB")
		var transform *gradientFunction
		if name == "All" {
			model = "DeviceCMYK"
			transform, err = r.readGradientFunctionContext(ctx, Dictionary{"FunctionType": Integer(2), "Domain": Array{Integer(0), Integer(1)}, "C0": Array{Integer(0), Integer(0), Integer(0), Integer(0)}, "C1": Array{Integer(1), Integer(1), Integer(1), Integer(1)}, "N": Integer(1)}, 4, 0)
			if err != nil {
				return nil, err
			}
		}
		return &separationSpace{name: name, space: &ColorSpace{Model: model}, transform: transform}, nil
	}
	object, err := r.resolveColorSpace(space[2])
	if err != nil {
		return nil, err
	}
	if family := colorSpaceFamily(object); family == "Separation" || family == "DeviceN" {
		nested, err := r.readTintAlternateContext(ctx, object, effective, depth+1)
		if err != nil {
			return nil, err
		}
		transform, err := r.readGradientFunctionContext(ctx, space[3], nested.components, 0)
		if err != nil {
			return nil, err
		}
		return &separationSpace{name: name, space: nested.space, nested: nested, transform: transform, none: nested.none}, nil
	}
	alternate, ok := object.(Name)
	var lab *labSpace
	var icc *iccColorSpace
	if !ok {
		array, arrayOK := object.(Array)
		if arrayOK && len(array) == 1 {
			if name, nameOK := array[0].(Name); nameOK && (name == "DeviceGray" || name == "DeviceRGB" || name == "DeviceCMYK") {
				alternate, ok = name, true
			}
		}
	}
	if !ok {
		array, arrayOK := object.(Array)
		if !arrayOK || len(array) != 2 {
			return nil, &UnsupportedError{Feature: "Separation alternate color space"}
		}
		switch array[0] {
		case Name("Lab"):
			lab, err = r.readLab(array)
			alternate = "Lab"
		case Name("ICCBased"):
			icc, err = r.readICCSourceSpaceContext(ctx, array, effective)
			alternate = "ICCBased"
		case Name("CalRGB"):
			alternate = "CalRGB"
		case Name("CalGray"):
			alternate = "CalGray"
		default:
			return nil, &UnsupportedError{Feature: "Separation alternate color space"}
		}
		if err != nil {
			return nil, err
		}
	}
	channels := 0
	switch alternate {
	case "DeviceGray", "CalGray":
		channels = 1
	case "DeviceRGB":
		channels = 3
	case "ICCBased":
		channels = icc.components()
	case "Lab", "CalRGB":
		channels = 3
	case "DeviceCMYK":
		channels = 4
	default:
		return nil, &UnsupportedError{Feature: "Separation alternate color space"}
	}
	transform, err := r.readGradientFunctionContext(ctx, space[3], channels, 0)
	if err != nil {
		return nil, err
	}
	var source *ColorSpace
	switch alternate {
	case "DeviceGray", "DeviceRGB", "DeviceCMYK":
		source = &ColorSpace{Model: alternate}
	case "Lab":
		source = &ColorSpace{Model: "DeviceRGB", mapped: true}
	case "ICCBased":
		model := map[int]Name{1: "DeviceGray", 3: "DeviceRGB", 4: "DeviceCMYK"}[channels]
		source = &ColorSpace{Model: model, profile: icc}
	default:
		source, _, err = r.readDeviceNAlternateSpaceContext(ctx, object, effective)
		if err != nil {
			return nil, err
		}
	}
	return &separationSpace{name: name, space: source, lab: lab, icc: icc, transform: transform, none: icc != nil && icc.alternate != nil && icc.alternate.invisible}, nil
}

// readTintFunction 读取一维采样或指数着色函数
// 入参: ctx 取消上下文, object 函数对象, channels 输出分量数
// 返回: *tintFunction 函数定义, error 错误信息
func (r *Reader) readTintFunction(ctx context.Context, object Object, channels int) (*tintFunction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	value, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	var dict Dictionary
	var stream *Stream
	switch v := value.(type) {
	case Dictionary:
		dict = v
	case *Stream:
		dict, stream = v.Dictionary, v
	default:
		return nil, fmt.Errorf("invalid tint function")
	}
	domain, err := r.numberArray(dict["Domain"], 2)
	if err != nil || !finiteFloats(domain) || domain[0] > domain[1] {
		return nil, fmt.Errorf("invalid tint function domain")
	}
	f := &tintFunction{domain: domain, channels: channels}
	kind, err := r.Resolve(dict["FunctionType"])
	if err != nil {
		return nil, err
	}
	switch kind {
	case Integer(0):
		if stream == nil {
			return nil, fmt.Errorf("missing sampled tint data")
		}
		sampled, err := r.readSampledFunctionContext(ctx, stream, 1, channels)
		if err != nil {
			return nil, err
		}
		f.domain, f.decode, f.values = sampled.domain, sampled.decode, sampled.bounds
		f.encoded = [2]float64{sampled.encode[0], sampled.encode[1]}
		f.size, f.bits, f.samples = sampled.sizes[0], sampled.table.bits, sampled.table.samples
		f.order, f.sampled = sampled.order, true
	case Integer(2):
		f.exponent, err = r.number(dict["N"])
		if err != nil || math.IsNaN(f.exponent) || math.IsInf(f.exponent, 0) {
			return nil, fmt.Errorf("invalid tint exponent")
		}
		if math.Trunc(f.exponent) != f.exponent && domain[0] < 0 || f.exponent < 0 && domain[0] <= 0 && domain[1] >= 0 {
			return nil, fmt.Errorf("undefined tint function domain")
		}
		f.values = make([]float64, channels*2)
		for n := 0; n < channels; n++ {
			f.values[2*n+1] = 1
		}
		for _, entry := range []struct {
			key   Name
			index int
		}{{"C0", 0}, {"C1", 1}} {
			item, err := r.Resolve(dict[entry.key])
			if err != nil {
				return nil, err
			}
			if item == nil {
				if channels != 1 {
					return nil, fmt.Errorf("invalid default tint component count")
				}
				continue
			}
			values, err := r.numberArray(item, channels)
			if err != nil {
				return nil, err
			}
			if !finiteFloats(values) {
				return nil, fmt.Errorf("invalid tint function values")
			}
			for n, v := range values {
				f.values[2*n+entry.index] = v
			}
		}
		rangeValue, err := r.Resolve(dict["Range"])
		if err != nil {
			return nil, err
		}
		if rangeValue != nil {
			f.outputRange, err = r.numberArray(rangeValue, 2*channels)
			if err != nil {
				return nil, err
			}
			if !finiteFloats(f.outputRange) {
				return nil, fmt.Errorf("invalid tint function range")
			}
			for n := 0; n < channels; n++ {
				if f.outputRange[2*n] > f.outputRange[2*n+1] {
					return nil, fmt.Errorf("invalid tint function range")
				}
			}
		}
	default:
		return nil, &UnsupportedError{Feature: "tint function type"}
	}
	return f, nil
}

// colorInto 将着色函数结果写入已有分量缓冲区
// 入参: tint 输入浓度, out 输出分量缓冲区
func (f *tintFunction) colorInto(tint float64, out []float64) {
	tint = math.Max(f.domain[0], math.Min(f.domain[1], tint))
	if !f.sampled {
		t := math.Pow(tint, f.exponent)
		for n := range out {
			out[n] = functionValue(t, f.values[2*n], f.values[2*n+1])
			if f.outputRange != nil {
				out[n] = math.Max(f.outputRange[2*n], math.Min(f.outputRange[2*n+1], out[n]))
			}
		}
		return
	}
	position := functionValue(functionPosition(tint, f.domain[0], f.domain[1]), f.encoded[0], f.encoded[1])
	position = math.Max(0, math.Min(float64(f.size-1), position))
	if math.IsNaN(position) {
		for n := range out {
			out[n] = math.NaN()
		}
		return
	}
	maxSample := float64(uint64(1)<<uint(f.bits) - 1)
	if f.order == 3 && f.size >= 4 {
		indices, weights := sampledSplineSpan(position, f.size)
		for n := range out {
			var value float64
			for i, weight := range weights {
				if weight != 0 {
					value += weight * f.sample(indices[i]*f.channels+n)
				}
			}
			value = functionValue(value/maxSample, f.decode[2*n], f.decode[2*n+1])
			out[n] = math.Max(f.values[2*n], math.Min(f.values[2*n+1], value))
		}
		return
	}
	low := int(math.Floor(position))
	high := min(low+1, f.size-1)
	weight := position - float64(low)
	for n := range out {
		a := f.sample(low*f.channels + n)
		b := f.sample(high*f.channels + n)
		v := a + weight*(b-a)
		v = functionValue(v/maxSample, f.decode[2*n], f.decode[2*n+1])
		out[n] = math.Max(f.values[2*n], math.Min(f.values[2*n+1], v))
	}
}

// sample 读取采样表中的单个高位优先分量
// 入参: index 分量索引
// 返回: float64 采样值
func (f *tintFunction) sample(index int) float64 {
	bit := uint64(index) * uint64(f.bits)
	data := f.samples[int(bit/8):]
	shift := int(bit % 8)
	switch f.bits {
	case 1, 2, 4:
		return float64(data[0] >> (8 - f.bits - shift) & byte((1<<f.bits)-1))
	case 8:
		return float64(data[0])
	case 12:
		return float64(binary.BigEndian.Uint16(data) >> (4 - shift) & 4095)
	case 16:
		return float64(binary.BigEndian.Uint16(data))
	case 24:
		return float64(uint32(data[0])<<16 | uint32(data[1])<<8 | uint32(data[2]))
	case 32:
		return float64(binary.BigEndian.Uint32(data))
	}
	return 0
}

// paint 将分色浓度映射到替代颜色空间
// 入参: tint 分色浓度, intent 渲染意图
// 返回: Paint 备用空间颜色, error 错误信息
func (s *separationSpace) paint(tint float64, intent Name) (Paint, error) {
	paint, err := s.alternatePaint(tint, intent)
	if err == nil && s.name != "None" {
		paint.Colorant = newColorantPaint(s.colorants, []float64{tint})
	}
	return paint, err
}

// alternatePaint 求值备用颜色而不分配源浓度快照，供逐像素解码及设备回退复用
// 入参: tint 分色浓度, intent 渲染意图
// 返回: Paint 备用空间画刷, error 颜色错误
func (s *separationSpace) alternatePaint(tint float64, intent Name) (Paint, error) {
	values, err := s.values(tint)
	if err != nil {
		return Paint{}, err
	}
	if s.name == "None" || s.none {
		return Paint{SourceSpace: "Separation", None: true}, nil
	}
	paint := Paint{SourceSpace: "Separation", Space: s.space, Values: values}
	paint.RGB, err = s.space.SRGB(values[:s.space.Components()], intent)
	if s.space.Device() && s.space.Model == "DeviceCMYK" {
		paint.CMYK = values
		paint.HasCMYK = true
	}
	return paint, err
}

// values 将专色浓度映射到备用空间，Lab沿用显示RGB映射
// 入参: tint 专色浓度
// 返回: [4]float64 备用空间分量, error 着色函数错误
func (s *separationSpace) values(tint float64) ([4]float64, error) {
	if math.IsNaN(tint) || math.IsInf(tint, 0) {
		return [4]float64{}, fmt.Errorf("invalid Separation tint")
	}
	tint = math.Max(0, math.Min(1, tint))
	if s.name == "All" {
		return [4]float64{tint, tint, tint, tint}, nil
	}
	if s.name == "None" {
		return [4]float64{1, 1, 1}, nil
	}
	values, err := s.transform.evaluate(tint)
	if err != nil {
		return [4]float64{}, err
	}
	if s.nested != nil {
		return s.nested.values(values[:s.nested.components])
	}
	if s.lab != nil {
		pixel := s.lab.color(values[0], values[1], values[2])
		return [4]float64{float64(pixel.R) / 65535, float64(pixel.G) / 65535, float64(pixel.B) / 65535}, nil
	}
	if s.icc != nil && s.icc.ranges != nil {
		return s.icc.normalize(values[:s.icc.components()]), nil
	}
	for i := range values {
		values[i] = math.Max(0, math.Min(1, values[i]))
	}
	return values, nil
}

// readTintAlternateContext 在取消上下文内读取备用空间，特殊嵌套只允许已校验的默认设备色替换
// 入参: ctx 取消上下文, object 备用空间, effective 是否已按资源校验并替换, depth 嵌套深度
// 返回: *tintAlternate 输入与输出定义, error 格式、变换或取消错误
func (r *Reader) readTintAlternateContext(ctx context.Context, object Object, effective bool, depth int) (*tintAlternate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	object, err := r.resolveColorSpace(object)
	if err != nil {
		return nil, err
	}
	result := &tintAlternate{}
	if array, ok := object.(Array); ok && len(array) != 0 && (array[0] == Name("Separation") || array[0] == Name("DeviceN")) {
		if !effective {
			return nil, fmt.Errorf("invalid alternate color space")
		}
		if array[0] == Name("Separation") {
			result.separation, err = r.readSeparationSpaceContext(ctx, array, true, depth+1)
			if err == nil {
				result.space, result.components = result.separation.space, 1
				result.none = result.separation.none || result.separation.name == "None"
			}
		} else {
			result.deviceN, err = r.readDeviceNSpaceContext(ctx, array, true, depth+1)
			if err == nil {
				result.space, result.components, result.none = result.deviceN.alternate, result.deviceN.components, result.deviceN.none
			}
		}
		if err == nil && (result.components < 1 || result.components > 4) {
			return nil, fmt.Errorf("invalid default alternate component count")
		}
		return result, err
	}
	result.space, result.lab, err = r.readDeviceNAlternateSpaceContext(ctx, object, effective)
	if err != nil {
		return nil, err
	}
	result.components = result.space.Components()
	result.none = result.space.profile != nil && result.space.profile.alternate != nil && result.space.profile.alternate.invisible
	return result, nil
}

// values 将备用输入转换为最终颜色分量，不混用函数输出数和显示空间分量数
// 入参: input 备用空间输入分量
// 返回: [4]float64 最终分量, error 着色错误
func (s *tintAlternate) values(input []float64) ([4]float64, error) {
	if len(input) != s.components {
		return [4]float64{}, fmt.Errorf("invalid alternate component count")
	}
	if s.separation != nil {
		return s.separation.values(input[0])
	}
	if s.deviceN != nil {
		return s.deviceN.values(input...)
	}
	return [4]float64{}, fmt.Errorf("missing nested tint transform")
}
