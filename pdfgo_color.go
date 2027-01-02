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
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"image/color"
	"math"
	"os"
	"sort"
	"sync"
	"sync/atomic"
)

// IEEE-754双精度位索引sRGB编码查找表参数，覆盖[2^-13,1)共13个指数区间每区间128桶
const (
	srgbBitExpMin  = 1010
	srgbBitShift   = 45
	srgbBitBase    = uint64(srgbBitExpMin) << 52
	srgbBitBuckets = 13 * 128
)

// deviceGraySpace、deviceRGBSpace、deviceCMYKSpace为只读全局标准设备颜色空间单例
var (
	deviceGraySpace = &ColorSpace{Model: "DeviceGray"}
	deviceRGBSpace  = &ColorSpace{Model: "DeviceRGB"}
	deviceCMYKSpace = &ColorSpace{Model: "DeviceCMYK"}
)

// srgbHighPrecTable与defaultCMYKSpace惰性初始化槽位
var (
	srgbHighPrecTableOnce sync.Once
	srgbHighPrecTableVal  *srgbEncodeLUT
	defaultCMYKSpaceOnce  sync.Once
	defaultCMYKSpaceVal   *iccColorSpace
)

// defaultCMYKProfile 保存CC0公有领域CGATS TR 001印刷配置文件，用于未标定DeviceCMYK屏显
// https://github.com/saucecontrol/Compact-ICC-Profiles
//
//go:embed assets/color/CGATS001Compat-v2-micro.icc
var defaultCMYKProfile []byte

// calRGBSpace 保存校准RGB到D65白点的颜色变换参数、预乘线性sRGB矩阵、8位Gamma查找表与SIMD矩阵列
type calRGBSpace struct {
	gamma              [3]float64
	matrix             [9]float64
	adapt              [3]float64
	offset             [3]float64
	toLinearSRGB       [9]float64
	toLinearSRGBOffset [3]float64
	gamma8             [3][256]float64
	fast               atomic.Pointer[iccRGBFastLUT]
}

// labSpace 保存Lab黑白点、分量范围及预乘XYZ到线性sRGB矩阵
type labSpace struct {
	white           [3]float64
	black           [3]float64
	blackScale      [3]float64
	rangeAB         [4]float64
	adapt           [3]float64
	xyzToLinearSRGB [9]float64
}

// srgbEncodeLUT 保存两段式高精度16位与IEEE-754位索引8位线性sRGB编码查找表
type srgbEncodeLUT struct {
	low     [2049]float64
	high    [4097]float64
	bits8   [srgbBitBuckets + 1]uint8
	thresh8 [256]float64
}

// graphicsColorSpace 保存页面着色使用的校准色或索引色参数
type graphicsColorSpace struct {
	lab          *labSpace
	calRGB       *calRGBSpace
	gray         bool
	palette      *imagePalette
	displaySpace ColorSpace
}

// ColorFunction 保存单输入单输出颜色函数，解析后可独立于阅读器并发求值
type ColorFunction struct {
	function *gradientFunction
}

// ColorConversion 保存RGB转设备四色的黑版生成及底色去除函数，空值采用恒等设备默认值
type ColorConversion struct {
	BlackGeneration   *ColorFunction
	UndercolorRemoval *ColorFunction
}

// ColorConverter 保存颜色空间及预解析转换参数的只读快照，绑定直接转换闭包并支持并发分量与批量行转换
type ColorConverter struct {
	destination, source ColorSpace
	intent              Name
	conversion          ColorConversion
	same                bool
	ready               bool
	srcComp             int
	dstComp             int
	convertFn           func([]float64) ([4]float64, error)
	convertRowFn        func(dst, src []byte) error
}

// iccInverseSpace 按需读取共享逆向标签，不影响源颜色或配置身份
type iccInverseSpace struct {
	once      sync.Once
	tags      map[string][]byte
	tagBytes  int64
	initBytes int64
	ready     atomic.Bool
	lut       *iccLUTSpace
	process   [4]*iccProcessElements
	err       error
}

// iccPipeline 保存ICC.1的mAB、mBA曲线、矩阵和非均匀网格
type iccPipeline struct {
	a, b, m []iccToneCurve
	matrix  []float64
	grid    []int
	values  []float64
	input   int
	output  int
	reverse bool
}

// colorRemapKey 标识单次重映射中可复用的间接颜色空间引用及设备色替换模式
type colorRemapKey struct {
	ref   Reference
	remap bool
}

// iccAlternateKey 标识单次重映射中可复用的ICC备用颜色空间流及其替换模式
type iccAlternateKey struct {
	stream *Stream
	count  int
	remap  bool
}

// colorRemapState 保存单次颜色空间重映射的环检测与中间缓存
type colorRemapState struct {
	cache         map[colorRemapKey]Object
	active        map[colorRemapKey]bool
	defaults      map[Name]Object
	iccValid      map[iccStreamKey]bool
	iccV5         map[iccStreamKey]bool
	iccAlternates map[iccAlternateKey]Object
}

// initSRGBHighPrecTable 构建高精度两段式16位与IEEE-754位索引8位sRGB编码查找表
func initSRGBHighPrecTable() {
	t := new(srgbEncodeLUT)
	const lowCut = 0.0031308
	const midCut = 0.0625
	lowStep := (midCut - lowCut) / 2048.0
	for i := range t.low {
		v := lowCut + float64(i)*lowStep
		t.low[i] = 1.055*math.Pow(v, 1.0/2.4) - 0.055
	}
	highStep := (1.0 - midCut) / 4096.0
	for i := range t.high {
		v := midCut + float64(i)*highStep
		t.high[i] = 1.055*math.Pow(v, 1.0/2.4) - 0.055
	}
	t.high[4096] = 1
	const linearCutSRGB = 12.92 * lowCut
	for k := range 255 {
		target := (float64(k) + 0.5) / 255.0
		var v float64
		if target <= linearCutSRGB {
			v = target / 12.92
		} else {
			v = math.Pow((target+0.055)/1.055, 2.4)
		}
		for srgbExactEncode8(v) <= uint8(k) {
			v = math.Nextafter(v, 1)
		}
		for {
			prev := math.Nextafter(v, 0)
			if srgbExactEncode8(prev) <= uint8(k) {
				break
			}
			v = prev
		}
		t.thresh8[k] = v
	}
	t.thresh8[255] = math.Inf(1)
	for i := range srgbBitBuckets {
		v := math.Float64frombits(srgbBitBase + uint64(i)<<srgbBitShift)
		t.bits8[i] = srgbExactEncode8(v)
	}
	t.bits8[srgbBitBuckets] = 255
	srgbHighPrecTableVal = t
}

// srgbHighPrecTable 懒构建高精度两段式16位与IEEE-754位索引8位sRGB编码查找表
// 返回: *srgbEncodeLUT 编码查找表
func srgbHighPrecTable() *srgbEncodeLUT {
	srgbHighPrecTableOnce.Do(initSRGBHighPrecTable)
	return srgbHighPrecTableVal
}

// defaultCMYKSpace 延迟解析内置印刷CMYK色彩空间，未处理CMYK文档时不占用内存
// 返回: *iccColorSpace 内置CMYK色彩空间
func defaultCMYKSpace() *iccColorSpace {
	defaultCMYKSpaceOnce.Do(func() {
		if space, err := NewICCColorSpace(defaultCMYKProfile); err == nil {
			defaultCMYKSpaceVal = space.profile
		}
	})
	return defaultCMYKSpaceVal
}

// deviceColorSpace 返回标准设备颜色空间只读单例
// 入参: model 设备空间名称
// 返回: *ColorSpace 只读单例
func deviceColorSpace(model Name) *ColorSpace {
	switch model {
	case "DeviceGray":
		return deviceGraySpace
	case "DeviceRGB":
		return deviceRGBSpace
	case "DeviceCMYK":
		return deviceCMYKSpace
	default:
		return &ColorSpace{Model: model}
	}
}

// srgbExactTransfer 按IEC 61966-2-1精确计算单位线性分量的sRGB值
// 入参: v 线性颜色分量
// 返回: float64 单位sRGB分量
func srgbExactTransfer(v float64) float64 {
	if v <= 0.0031308 {
		return 12.92 * v
	}
	return 1.055*math.Pow(v, 1.0/2.4) - 0.055
}

// srgbExactEncode8 按IEC 61966-2-1精确计算8位舍入sRGB值
// 入参: v 线性颜色分量
// 返回: uint8 8位sRGB分量
func srgbExactEncode8(v float64) uint8 {
	if !(v > 0) {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return uint8(srgbExactTransfer(v)*255.0 + 0.5)
}

// srgbEncodeLinear 使用高精度两段式查表将线性分量映射到单位sRGB范围，误差低于0.01/65535
// 入参: t 高精度查找表, v 线性颜色分量
// 返回: float64 单位sRGB分量
func srgbEncodeLinear(t *srgbEncodeLUT, v float64) float64 {
	if !(v > 0) {
		return 0
	}
	if v >= 1 {
		return 1
	}
	if v <= 0.0031308 {
		return 12.92 * v
	}
	if v < 0.0625 {
		x := (v - 0.0031308) * (2048.0 / (0.0625 - 0.0031308))
		i := int(x)
		a := t.low[i]
		return a + (x-float64(i))*(t.low[i+1]-a)
	}
	x := (v - 0.0625) * (4096.0 / (1.0 - 0.0625))
	i := int(x)
	a := t.high[i]
	return a + (x-float64(i))*(t.high[i+1]-a)
}

// srgbEncodeLinear8 使用IEEE-754位索引紧凑表与精确单调阈值校准将线性分量映射为8位sRGB值，全定义域零偏差
// 入参: t 高精度查找表, v 线性颜色分量
// 返回: uint8 8位sRGB分量
func srgbEncodeLinear8(t *srgbEncodeLUT, v float64) uint8 {
	idx := (math.Float64bits(v) - srgbBitBase) >> srgbBitShift
	if idx < srgbBitBuckets {
		q := t.bits8[idx]
		if v >= t.thresh8[q] {
			q++
		}
		return q
	}
	if v >= 1 {
		return 255
	}
	return 0
}

// mulMat3 计算两个行主序3x3矩阵的乘积
// 入参: a 左矩阵, b 右矩阵
// 返回: [9]float64 乘积矩阵
func mulMat3(a, b [9]float64) [9]float64 {
	return [9]float64{
		a[0]*b[0] + a[1]*b[3] + a[2]*b[6], a[0]*b[1] + a[1]*b[4] + a[2]*b[7], a[0]*b[2] + a[1]*b[5] + a[2]*b[8],
		a[3]*b[0] + a[4]*b[3] + a[5]*b[6], a[3]*b[1] + a[4]*b[4] + a[5]*b[7], a[3]*b[2] + a[4]*b[5] + a[5]*b[8],
		a[6]*b[0] + a[7]*b[3] + a[8]*b[6], a[6]*b[1] + a[7]*b[4] + a[8]*b[7], a[6]*b[2] + a[7]*b[5] + a[8]*b[8],
	}
}

// buildAdaptToLinearSRGB 将Bradford白点适应链与D65到线性sRGB矩阵预乘为单个行主序3x3矩阵
// 入参: adapt 锥体响应缩放因子
// 返回: [9]float64 合并矩阵
func buildAdaptToLinearSRGB(adapt [3]float64) [9]float64 {
	mBradford := [9]float64{
		0.8951, 0.2664, -0.1614,
		-0.7502, 1.7135, 0.0367,
		0.0389, -0.0685, 1.0296,
	}
	mInvBradford := [9]float64{
		0.9869929, -0.1470543, 0.1599627,
		0.4323053, 0.5183603, 0.0492912,
		-0.0085287, 0.0400428, 0.9684867,
	}
	mD65ToSRGB := [9]float64{
		3.2404542, -1.5371385, -0.4985314,
		-0.9692660, 1.8760108, 0.0415560,
		0.0556434, -0.2040259, 1.0572252,
	}
	scaled := [9]float64{
		adapt[0] * mBradford[0], adapt[0] * mBradford[1], adapt[0] * mBradford[2],
		adapt[1] * mBradford[3], adapt[1] * mBradford[4], adapt[1] * mBradford[5],
		adapt[2] * mBradford[6], adapt[2] * mBradford[7], adapt[2] * mBradford[8],
	}
	return mulMat3(mD65ToSRGB, mulMat3(mInvBradford, scaled))
}

// finiteFloat 判断浮点数是否为有限数值
// 入参: v 浮点数
// 返回: bool 是否有限
func finiteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// finiteFloats 判断浮点数切片中的每个元素是否全部有限
// 入参: values 浮点数切片
// 返回: bool 是否全部有限
func finiteFloats(values []float64) bool {
	for _, v := range values {
		if !finiteFloat(v) {
			return false
		}
	}
	return true
}

// normalizeRenderingIntent 将未识别的渲染意图按PDF规则映射为相对色度
// 入参: intent 渲染意图名称
// 返回: Name 有效渲染意图
func normalizeRenderingIntent(intent Name) Name {
	switch intent {
	case "Perceptual", "AbsoluteColorimetric", "Saturation":
		return intent
	default:
		return "RelativeColorimetric"
	}
}

// calRGBAdapt 在锥体响应空间执行对角变换，返回未截断的XYZ分量
// 入参: xyz 源色度, scale 锥体响应比例
// 返回: [3]float64 目标色度
func calRGBAdapt(xyz, scale [3]float64) [3]float64 {
	cone := bradford(xyz)
	for i := range cone {
		cone[i] *= scale[i]
	}
	return [3]float64{.9869929*cone[0] - .1470543*cone[1] + .1599627*cone[2], .4323053*cone[0] + .5183603*cone[1] + .0492912*cone[2], -.0085287*cone[0] + .0400428*cone[1] + .9684867*cone[2]}
}

// bradford 将XYZ变换到用于白点适应的锥体响应空间
// 入参: v XYZ分量
// 返回: [3]float64 锥体响应分量
func bradford(v [3]float64) [3]float64 {
	return [3]float64{0.8951*v[0] + 0.2664*v[1] - 0.1614*v[2], -0.7502*v[0] + 1.7135*v[1] + 0.0367*v[2], 0.0389*v[0] - 0.0685*v[1] + 1.0296*v[2]}
}

// srgbComponent 使用高精度分段查表将线性分量映射到16位sRGB编码范围
// 入参: v 线性颜色分量
// 返回: uint16 16位sRGB分量
func srgbComponent(v float64) uint16 {
	return uint16(math.Round(srgbEncodeLinear(srgbHighPrecTable(), v) * 65535))
}

// DeviceCMYKToSRGB 按内置印刷配置文件将未标定CMYK分量转换为sRGB显示颜色
// 入参: c 青色分量, m 品红分量, y 黄色分量, k 黑色分量，范围均为0至1
// 返回: [3]float64 sRGB单位分量
func DeviceCMYKToSRGB(c, m, y, k float64) [3]float64 {
	values := [4]float64{
		math.Max(0, math.Min(1, c)),
		math.Max(0, math.Min(1, m)),
		math.Max(0, math.Min(1, y)),
		math.Max(0, math.Min(1, k)),
	}
	if profile := defaultCMYKSpace(); profile != nil {
		if rgb, err := profile.color(values[:], "Perceptual"); err == nil {
			return rgb
		}
	}
	return [3]float64{1 - math.Min(1, values[0]+values[3]), 1 - math.Min(1, values[1]+values[3]), 1 - math.Min(1, values[2]+values[3])}
}

// iccInverseMatrix 预计算RGB矩阵的逆向系数，不拒绝只能用于源绘制的配置
// 入参: matrix 正向色度矩阵
// 返回: [9]float64 逆向系数，不可逆时为零
func iccInverseMatrix(matrix [9]float64) [9]float64 {
	m := matrix
	inverse := [9]float64{m[4]*m[8] - m[5]*m[7], m[5]*m[6] - m[3]*m[8], m[3]*m[7] - m[4]*m[6], m[2]*m[7] - m[1]*m[8], m[0]*m[8] - m[2]*m[6], m[1]*m[6] - m[0]*m[7], m[1]*m[5] - m[2]*m[4], m[2]*m[3] - m[0]*m[5], m[0]*m[4] - m[1]*m[3]}
	determinant := m[0]*inverse[0] + m[1]*inverse[1] + m[2]*inverse[2]
	if determinant == 0 || math.IsNaN(determinant) || math.IsInf(determinant, 0) {
		return [9]float64{}
	}
	for i := range inverse {
		inverse[i] /= determinant
		if math.IsNaN(inverse[i]) || math.IsInf(inverse[i], 0) {
			return [9]float64{}
		}
	}
	return inverse
}

// iccProcessIntentIndex 选择浮点变换的渲染意图，绝对色度使用独立标签
// 入参: intent 渲染意图
// 返回: int 标签序号, error 未知意图
func iccProcessIntentIndex(intent Name) (int, error) {
	if intent == "AbsoluteColorimetric" {
		return 3, nil
	}
	return iccIntentIndex(intent)
}

// iccFloatLabXYZ 将浮点Lab色度转换为D50的XYZ，不截断负值
// 入参: lab Lab色度
// 返回: [3]float64 XYZ色度
func iccFloatLabXYZ(lab [3]float64) [3]float64 {
	y := (lab[0] + 16) / 116
	inverse := func(v float64) float64 {
		if v > 6.0/29 {
			return v * v * v
		}
		return 3 * (6.0 / 29) * (6.0 / 29) * (v - 4.0/29)
	}
	return [3]float64{.9642 * inverse(y+lab[1]/500), inverse(y), .8249 * inverse(y-lab[2]/200)}
}

// iccFloatXYZLab 将D50的XYZ转换为浮点Lab色度，不截断负值
// 入参: xyz XYZ色度
// 返回: [3]float64 Lab色度
func iccFloatXYZLab(xyz [3]float64) [3]float64 {
	f := func(v float64) float64 {
		if v > (6.0/29)*(6.0/29)*(6.0/29) {
			return math.Cbrt(v)
		}
		return v/(3*(6.0/29)*(6.0/29)) + 4.0/29
	}
	x, y, z := f(xyz[0]/.9642), f(xyz[1]), f(xyz[2]/.8249)
	return [3]float64{116*y - 16, 500 * (x - y), 200 * (y - z)}
}

// newICCInverse 保存逆向标签快照，不解码普通绘制用不到的查找表
// 入参: tags 已校验标签, components 设备分量数, pcs 连接空间
// 返回: *iccInverseSpace 延迟变换，无逆向标签时为空
func newICCInverse(tags map[string][]byte, components int, pcs string) *iccInverseSpace {
	var inverse *iccInverseSpace
	for name, data := range tags {
		if name != "B2A0" && name != "B2A1" && name != "B2A2" && name != "B2D0" && name != "B2D1" && name != "B2D2" && name != "B2D3" {
			continue
		}
		if inverse == nil {
			inverse = &iccInverseSpace{tags: make(map[string][]byte), lut: &iccLUTSpace{components: components, pcs: pcs}}
		}
		for previous, copy := range inverse.tags {
			if sameICCTag(data, tags[previous]) {
				inverse.tags[name] = copy
				break
			}
		}
		if inverse.tags[name] == nil {
			inverse.tags[name] = bytes.Clone(data)
			inverse.tagBytes += int64(len(data))
		}
	}
	return inverse
}

// sameICCTag 判断标签是否引用同一段配置数据，不比较或修改内容
// 入参: first 首个标签, second 另一个标签
// 返回: bool 是否共享数据
func sameICCTag(first, second []byte) bool {
	return len(first) > 0 && len(first) == len(second) && &first[0] == &second[0]
}

// parseICCPipeline 解析ICC.1第10.12、10.13节的多阶段查找表
// 入参: data 标签数据
// 返回: *iccLUT 颜色变换, error 格式错误
func parseICCPipeline(data []byte) (*iccLUT, error) {
	if len(data) < 32 || string(data[:4]) != "mAB " && string(data[:4]) != "mBA " {
		return nil, fmt.Errorf("invalid ICC pipeline header")
	}
	s := &iccPipeline{input: int(data[8]), output: int(data[9]), reverse: string(data[:4]) == "mBA "}
	if s.input < 1 || s.input > 4 || s.output < 1 || s.output > 4 {
		return nil, fmt.Errorf("invalid ICC pipeline channels")
	}
	var offsets [5]int
	for n := range offsets {
		value := uint64(binary.BigEndian.Uint32(data[12+4*n:]))
		if value != 0 && (value < 32 || value%4 != 0 || value >= uint64(len(data))) {
			return nil, fmt.Errorf("invalid ICC pipeline offset")
		}
		offsets[n] = int(value)
	}
	if offsets[0] == 0 || (offsets[1] == 0) != (offsets[2] == 0) || (offsets[3] == 0) != (offsets[4] == 0) || offsets[3] == 0 && s.input != s.output {
		return nil, fmt.Errorf("invalid ICC pipeline stage combination")
	}
	aCount, bCount := s.input, s.output
	if s.reverse {
		aCount, bCount = s.output, s.input
	}
	var err error
	curveSets := make(map[int][]iccToneCurve, 3)
	curveCache := make(map[int]iccToneCurve)
	curvesAt := func(offset, count int) ([]iccToneCurve, error) {
		if cached := curveSets[offset]; len(cached) >= count {
			return cached[:count], nil
		}
		end := len(data)
		for _, boundary := range []int{offsets[1], offsets[3]} {
			if boundary > offset && boundary < end {
				end = boundary
			}
		}
		curves, err := iccEmbeddedCurves(data, offset, end, count, curveCache)
		if err != nil {
			return nil, err
		}
		curveSets[offset] = curves
		return curves, nil
	}
	s.b, err = curvesAt(offsets[0], bCount)
	if err != nil {
		return nil, err
	}
	if offsets[1] != 0 {
		if bCount != 3 || len(data)-offsets[1] < 48 {
			return nil, fmt.Errorf("invalid ICC pipeline matrix")
		}
		for n, offset := range offsets {
			if n != 1 && offset >= offsets[1] && offset < offsets[1]+48 {
				return nil, fmt.Errorf("overlapping ICC pipeline matrix")
			}
		}
		s.matrix = make([]float64, 12)
		for n := range s.matrix {
			s.matrix[n] = float64(int32(binary.BigEndian.Uint32(data[offsets[1]+4*n:]))) / 65536
		}
		s.m, err = curvesAt(offsets[2], 3)
		if err != nil {
			return nil, err
		}
	}
	if offsets[3] != 0 {
		s.a, err = curvesAt(offsets[4], aCount)
		if err != nil {
			return nil, err
		}
		clut := data[offsets[3]:]
		if len(clut) < 20 || clut[16] != 1 && clut[16] != 2 {
			return nil, fmt.Errorf("invalid ICC pipeline CLUT header")
		}
		width, count := int(clut[16]), s.output
		s.grid = make([]int, s.input)
		for n := range s.grid {
			s.grid[n] = int(clut[n])
			if s.grid[n] < 2 || count > (len(clut)-20)/width/s.grid[n] {
				return nil, fmt.Errorf("invalid ICC pipeline CLUT dimensions")
			}
			count *= s.grid[n]
		}
		for n, offset := range offsets {
			if n != 3 && offset >= offsets[3] && offset < offsets[3]+20+count*width {
				return nil, fmt.Errorf("overlapping ICC pipeline CLUT")
			}
		}
		s.values = make([]float64, count)
		for n := range s.values {
			if width == 1 {
				s.values[n] = float64(clut[20+n]) / 255
			} else {
				s.values[n] = float64(binary.BigEndian.Uint16(clut[20+2*n:])) / 65535
			}
		}
	}
	return &iccLUT{input: make([][]float64, s.input), output: make([][]float64, s.output), precision: 16, pipeline: s}, nil
}

// iccEmbeddedCurves 按曲线自身长度读取四字节对齐的连续曲线并按偏移去重
// 入参: data 标签数据, offset 起始偏移, end 边界终点, count 曲线数, seen 已解析曲线偏移缓存
// 返回: []iccToneCurve 色调曲线, error 格式错误
func iccEmbeddedCurves(data []byte, offset, end, count int, seen map[int]iccToneCurve) ([]iccToneCurve, error) {
	curves := make([]iccToneCurve, count)
	pos := offset
	for n := range curves {
		cur := data[pos:end]
		if len(cur) < 12 {
			return nil, fmt.Errorf("truncated ICC embedded curve")
		}
		length := uint64(12)
		var samples uint64
		switch string(cur[:4]) {
		case "curv":
			samples = uint64(binary.BigEndian.Uint32(cur[8:]))
			if samples > uint64(len(cur)-12)/2 {
				return nil, fmt.Errorf("truncated ICC embedded curve")
			}
			length += 2 * samples
		case "para":
			counts := [...]int{1, 3, 4, 5, 7}
			kind := int(binary.BigEndian.Uint16(cur[8:]))
			if kind >= len(counts) {
				return nil, fmt.Errorf("invalid ICC embedded parametric curve")
			}
			length += uint64(4 * counts[kind])
		default:
			return nil, &UnsupportedError{Feature: "ICC embedded curve type " + string(cur[:4])}
		}
		if length > uint64(len(cur)) {
			return nil, fmt.Errorf("truncated ICC embedded curve")
		}
		curve, cached := seen[pos]
		if !cached {
			var err error
			curve, err = iccCurve(cur[:length])
			if err != nil {
				return nil, err
			}
			seen[pos] = curve
		}
		curves[n] = curve
		if n+1 < count {
			length = (length + 3) &^ 3
			if length > uint64(len(cur)) {
				return nil, fmt.Errorf("truncated ICC curve padding")
			}
			pos += int(length)
		}
	}
	return curves, nil
}

// cloneColorantDictionary 复制需重映射的属性字典，不改变共享资源
// 入参: source 源字典
// 返回: Dictionary 独立浅副本
func cloneColorantDictionary(source Dictionary) Dictionary {
	result := make(Dictionary, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

// colorSpaceFamily 取得已解析颜色空间的族名
// 入参: value 颜色空间定义
// 返回: Name 族名，定义无效时为空
func colorSpaceFamily(value Object) Name {
	if name, ok := value.(Name); ok {
		return name
	}
	if array, ok := value.(Array); ok && len(array) != 0 {
		name, _ := array[0].(Name)
		return name
	}
	return ""
}

// buildCalRGBSpace 校验校准RGB参数并构建漫反射黑白点与D50色彩变换，不依赖Reader上下文
// 入参: white XYZ白点且Y为1, black XYZ黑点, gamma 各通道解码指数, matrix 按列排列的RGB到XYZ矩阵, warn 可选兼容告警回调
// 返回: *calRGBSpace 颜色变换参数, error 参数错误
func buildCalRGBSpace(white, black, gamma [3]float64, matrix [9]float64, warn func(Diagnostic)) (*calRGBSpace, error) {
	if !finiteFloats(white[:]) || !finiteFloats(black[:]) || !finiteFloats(gamma[:]) || !finiteFloats(matrix[:]) {
		return nil, fmt.Errorf("invalid CalRGB transform")
	}
	if white[0] <= 0 || white[1] != 1 || white[2] <= 0 || gamma[0] <= 0 || gamma[1] <= 0 || gamma[2] <= 0 {
		return nil, fmt.Errorf("invalid CalRGB white point or gamma")
	}
	s := &calRGBSpace{gamma: gamma, matrix: matrix}
	compatibleBlack := false
	for n, value := range black {
		if value < 0 || value == white[n] && warn == nil {
			return nil, fmt.Errorf("invalid CalRGB black point")
		}
		compatibleBlack = compatibleBlack || warn != nil && value >= white[n]
	}
	if compatibleBlack {
		if err := s.compatibleBlackPoint(white, black); err != nil {
			return nil, err
		}
		warn(Diagnostic{Message: "CalRGB black point recovered using finite normalized luminance compensation"})
	}
	for n, value := range black {
		if compatibleBlack {
			break
		}
		if value != 0 {
			scale := white[n] / (white[n] - value)
			if !finiteFloat(scale) {
				return nil, fmt.Errorf("invalid CalRGB black point")
			}
			for column := 0; column < 3; column++ {
				s.matrix[3*column+n] *= scale
			}
			s.offset[n] = -value * scale
		}
	}
	source := bradford(white)
	target := bradford([3]float64{0.95047, 1, 1.08883})
	for n := range s.adapt {
		if !finiteFloat(source[n]) || source[n] <= 0 {
			return nil, fmt.Errorf("invalid CalRGB white point")
		}
		s.adapt[n] = target[n] / source[n]
	}
	if !finiteFloats(s.matrix[:]) || !finiteFloats(s.offset[:]) || !finiteFloats(s.adapt[:]) {
		return nil, fmt.Errorf("invalid CalRGB transform")
	}
	s.precompute()
	return s, nil
}

// paint 将页面颜色操作数转换为画刷，索引色保留基色空间分量
// 入参: values 颜色分量
// 返回: Paint 画刷, error 无效分量
func (s *graphicsColorSpace) paint(values []float64) (Paint, error) {
	count := 3
	if s.palette != nil || s.gray {
		count = 1
	}
	if len(values) != count {
		return Paint{}, fmt.Errorf("invalid color component count")
	}
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return Paint{}, fmt.Errorf("invalid color component")
		}
	}
	var c color.NRGBA64
	paint := Paint{}
	if s.palette != nil {
		paint.SourceSpace = "Indexed"
		index := int(math.Round(math.Max(0, math.Min(float64(len(s.palette.colors)-1), values[0]))))
		c = s.palette.colors[index]
		paint.Space, paint.Values = s.palette.space, s.palette.values[index]
		paint.Process = s.palette.process
		if s.palette.colorants != nil {
			paint.Colorant = newColorantPaint(s.palette.colorants, s.palette.tints[index])
		}
		if s.palette.space != nil && s.palette.space.Model == "DeviceCMYK" && s.palette.space.profile == nil {
			paint.CMYK = paint.Values
			paint.HasCMYK = true
		}
		paint.None = c.A == 0
	} else if s.lab != nil {
		paint.SourceSpace = "Lab"
		c = s.lab.color(values[0], values[1], values[2])
	} else if s.gray {
		paint.SourceSpace = "CalGray"
		v := math.Max(0, math.Min(1, values[0]))
		c = s.calRGB.color(v, v, v)
	} else {
		paint.SourceSpace = "CalRGB"
		c = s.calRGB.color(math.Max(0, math.Min(1, values[0])), math.Max(0, math.Min(1, values[1])), math.Max(0, math.Min(1, values[2])))
	}
	paint.RGB = [3]float64{float64(c.R) / 65535, float64(c.G) / 65535, float64(c.B) / 65535}
	if s.palette == nil {
		paint.Space = &s.displaySpace
		copy(paint.Values[:], paint.RGB[:])
	}
	return paint, nil
}

// readLab 读取Lab颜色空间定义
// 入参: object Lab颜色空间数组
// 返回: *labSpace 颜色变换参数, error 错误信息
func (r *Reader) readLab(object Object) (*labSpace, error) {
	a, ok := object.(Array)
	if !ok || len(a) != 2 || a[0] != Name("Lab") {
		return nil, fmt.Errorf("invalid Lab color space")
	}
	resolved, err := r.Resolve(a[1])
	if err != nil {
		return nil, err
	}
	dict, ok := resolved.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid Lab dictionary")
	}
	s := &labSpace{rangeAB: [4]float64{-100, 100, -100, 100}}
	for _, field := range []struct {
		key    Name
		values []float64
	}{{"WhitePoint", s.white[:]}, {"Range", s.rangeAB[:]}} {
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return nil, err
		}
		if value == nil && field.key == "Range" {
			continue
		}
		values, ok := value.(Array)
		if !ok || len(values) != len(field.values) {
			return nil, fmt.Errorf("invalid Lab %s", field.key)
		}
		for n, item := range values {
			field.values[n], err = r.number(item)
			if err != nil || math.IsNaN(field.values[n]) || math.IsInf(field.values[n], 0) {
				return nil, fmt.Errorf("invalid Lab %s", field.key)
			}
		}
	}
	if s.white[0] <= 0 || s.white[1] != 1 || s.white[2] <= 0 || s.rangeAB[0] > s.rangeAB[1] || s.rangeAB[2] > s.rangeAB[3] {
		return nil, fmt.Errorf("invalid Lab white point or range")
	}
	black, err := r.Resolve(dict["BlackPoint"])
	if err != nil {
		return nil, err
	}
	if black != nil {
		values, err := r.numberArray(black, 3)
		if err != nil {
			return nil, fmt.Errorf("invalid Lab black point")
		}
		for n, value := range values {
			if !finiteFloat(value) || value < 0 || value == s.white[n] {
				return nil, fmt.Errorf("invalid Lab black point")
			}
			s.black[n] = value
			if value != 0 {
				s.blackScale[n] = s.white[n] / (s.white[n] - value)
			}
		}
	}
	source := bradford(s.white)
	target := bradford([3]float64{0.95047, 1, 1.08883})
	for n := range s.adapt {
		if !finiteFloat(source[n]) || source[n] <= 0 {
			return nil, fmt.Errorf("invalid Lab white point")
		}
		s.adapt[n] = target[n] / source[n]
		if !finiteFloat(s.adapt[n]) {
			return nil, fmt.Errorf("invalid Lab white point")
		}
	}
	s.xyzToLinearSRGB = buildAdaptToLinearSRGB(s.adapt)
	return s, nil
}

// color 使用预乘矩阵与高精度sRGB查找表将Lab分量转换为16位sRGB颜色
// 入参: lightness 亮度, a 红绿分量, b 黄蓝分量
// 返回: color.NRGBA64 非预乘sRGB颜色
func (s *labSpace) color(lightness, a, b float64) color.NRGBA64 {
	lightness = math.Max(0, math.Min(100, lightness))
	a = math.Max(s.rangeAB[0], math.Min(s.rangeAB[1], a))
	b = math.Max(s.rangeAB[2], math.Min(s.rangeAB[3], b))
	fy := (lightness + 16) / 116
	fx, fz := fy+a/500, fy-b/200
	var x, y, z float64
	if fx > 6.0/29 {
		x = s.white[0] * fx * fx * fx
	} else {
		x = s.white[0] * (3 * (6.0 / 29) * (6.0 / 29) * (fx - 4.0/29))
	}
	if fy > 6.0/29 {
		y = s.white[1] * fy * fy * fy
	} else {
		y = s.white[1] * (3 * (6.0 / 29) * (6.0 / 29) * (fy - 4.0/29))
	}
	if fz > 6.0/29 {
		z = s.white[2] * fz * fz * fz
	} else {
		z = s.white[2] * (3 * (6.0 / 29) * (6.0 / 29) * (fz - 4.0/29))
	}
	if s.black[0] != 0 {
		x = (x - s.black[0]) * s.blackScale[0]
	}
	if s.black[1] != 0 {
		y = (y - s.black[1]) * s.blackScale[1]
	}
	if s.black[2] != 0 {
		z = (z - s.black[2]) * s.blackScale[2]
	}
	m := s.xyzToLinearSRGB
	t := srgbHighPrecTable()
	return color.NRGBA64{
		R: uint16(math.Round(srgbEncodeLinear(t, m[0]*x+m[1]*y+m[2]*z) * 65535)),
		G: uint16(math.Round(srgbEncodeLinear(t, m[3]*x+m[4]*y+m[5]*z) * 65535)),
		B: uint16(math.Round(srgbEncodeLinear(t, m[6]*x+m[7]*y+m[8]*z) * 65535)),
		A: 65535,
	}
}

// readCalGray 直接解析单分量校准灰度并构建等价三轴颜色变换，避免构造临时字典与重复计算幂函数
// 入参: object CalGray颜色空间数组
// 返回: *calRGBSpace 颜色变换参数, error 错误信息
func (r *Reader) readCalGray(object Object) (*calRGBSpace, error) {
	a, ok := object.(Array)
	if !ok || len(a) != 2 || a[0] != Name("CalGray") {
		return nil, fmt.Errorf("invalid CalGray color space")
	}
	resolved, err := r.Resolve(a[1])
	if err != nil {
		return nil, err
	}
	dict, ok := resolved.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid CalGray dictionary")
	}
	whiteSlice, err := r.numberArray(dict["WhitePoint"], 3)
	if err != nil || !finiteFloats(whiteSlice) || whiteSlice[0] <= 0 || whiteSlice[1] != 1 || whiteSlice[2] <= 0 {
		return nil, fmt.Errorf("invalid CalGray white point")
	}
	white := [3]float64{whiteSlice[0], whiteSlice[1], whiteSlice[2]}
	gamma := 1.0
	value, err := r.Resolve(dict["Gamma"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		gamma, err = r.number(value)
		if err != nil || gamma <= 0 || !finiteFloat(gamma) {
			return nil, fmt.Errorf("invalid CalGray gamma")
		}
	}
	var black [3]float64
	blackObj, err := r.Resolve(dict["BlackPoint"])
	if err != nil {
		return nil, err
	}
	if blackObj != nil {
		values, err := r.numberArray(blackObj, 3)
		if err != nil {
			return nil, fmt.Errorf("invalid CalGray black point")
		}
		for n, v := range values {
			if !finiteFloat(v) || v < 0 {
				return nil, fmt.Errorf("invalid CalGray black point")
			}
			black[n] = v
		}
	}
	s := &calRGBSpace{
		gamma:  [3]float64{gamma, gamma, gamma},
		matrix: [9]float64{white[0], 0, 0, 0, white[1], 0, 0, 0, white[2]},
	}
	compatibleBlack := false
	for n, v := range black {
		if v == white[n] && r.warning == nil {
			return nil, fmt.Errorf("invalid CalRGB black point")
		}
		compatibleBlack = compatibleBlack || r.warning != nil && v >= white[n]
	}
	if compatibleBlack {
		if err := s.compatibleBlackPoint(white, black); err != nil {
			return nil, err
		}
		r.warning(Diagnostic{Message: "CalRGB black point recovered using finite normalized luminance compensation"})
	}
	for n, v := range black {
		if compatibleBlack {
			break
		}
		if v != 0 {
			scale := white[n] / (white[n] - v)
			if !finiteFloat(scale) {
				return nil, fmt.Errorf("invalid CalRGB black point")
			}
			for column := 0; column < 3; column++ {
				s.matrix[3*column+n] *= scale
			}
			s.offset[n] = -v * scale
		}
	}
	source := bradford(white)
	target := bradford([3]float64{0.95047, 1, 1.08883})
	for n := range s.adapt {
		if !finiteFloat(source[n]) || source[n] <= 0 {
			return nil, fmt.Errorf("invalid CalRGB white point")
		}
		s.adapt[n] = target[n] / source[n]
	}
	if !finiteFloats(s.matrix[:]) || !finiteFloats(s.offset[:]) || !finiteFloats(s.adapt[:]) {
		return nil, fmt.Errorf("invalid CalRGB transform")
	}
	s.precompute()
	return s, nil
}

// readCalRGB 读取校准RGB参数，将漫反射黑白点映射到输出动态范围
// 入参: object CalRGB颜色空间数组
// 返回: *calRGBSpace 颜色变换参数, error 错误信息
func (r *Reader) readCalRGB(object Object) (*calRGBSpace, error) {
	a, ok := object.(Array)
	if !ok || len(a) != 2 || a[0] != Name("CalRGB") {
		return nil, &UnsupportedError{Feature: "indexed base color space"}
	}
	resolved, err := r.Resolve(a[1])
	if err != nil {
		return nil, err
	}
	dict, ok := resolved.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid CalRGB dictionary")
	}
	white := [3]float64{}
	black := [3]float64{}
	gamma := [3]float64{1, 1, 1}
	matrix := [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}
	for _, field := range []struct {
		key    Name
		values []float64
	}{{"WhitePoint", white[:]}, {"BlackPoint", black[:]}, {"Gamma", gamma[:]}, {"Matrix", matrix[:]}} {
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return nil, err
		}
		if value == nil && field.key != "WhitePoint" {
			continue
		}
		values, ok := value.(Array)
		if !ok || len(values) != len(field.values) {
			return nil, fmt.Errorf("invalid CalRGB %s", field.key)
		}
		for n, v := range values {
			number, err := r.number(v)
			if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
				return nil, fmt.Errorf("invalid CalRGB %s", field.key)
			}
			field.values[n] = number
		}
	}
	return buildCalRGBSpace(white, black, gamma, matrix, r.warning)
}

// precompute 在构造期预乘CalRGB到线性sRGB矩阵并预建8位Gamma查表，相同Gamma通道复用查表
func (s *calRGBSpace) precompute() {
	adaptToSRGB := buildAdaptToLinearSRGB(s.adapt)
	m := s.matrix
	colAsRow := [9]float64{
		m[0], m[3], m[6],
		m[1], m[4], m[7],
		m[2], m[5], m[8],
	}
	s.toLinearSRGB = mulMat3(adaptToSRGB, colAsRow)
	s.toLinearSRGBOffset = [3]float64{
		adaptToSRGB[0]*s.offset[0] + adaptToSRGB[1]*s.offset[1] + adaptToSRGB[2]*s.offset[2],
		adaptToSRGB[3]*s.offset[0] + adaptToSRGB[4]*s.offset[1] + adaptToSRGB[5]*s.offset[2],
		adaptToSRGB[6]*s.offset[0] + adaptToSRGB[7]*s.offset[1] + adaptToSRGB[8]*s.offset[2],
	}
	for c := range 3 {
		g := s.gamma[c]
		if c > 0 && g == s.gamma[0] {
			s.gamma8[c] = s.gamma8[0]
			continue
		}
		if c == 2 && g == s.gamma[1] {
			s.gamma8[2] = s.gamma8[1]
			continue
		}
		if g == 1 {
			s.gamma8[c] = inv255FloatLUT
		} else {
			for i := range 256 {
				s.gamma8[c][i] = math.Pow(inv255FloatLUT[i], g)
			}
		}
	}
}

// fastRGBLUT 懒构建CalRGB对应的3通道预乘矩阵列快速变换器以复用SIMD行内核与通道解耦快路径
// 返回: *iccRGBFastLUT 快速变换器
func (s *calRGBSpace) fastRGBLUT() *iccRGBFastLUT {
	if f := s.fast.Load(); f != nil {
		return f
	}
	m := s.toLinearSRGB
	o := s.toLinearSRGBOffset
	f := &iccRGBFastLUT{
		curves: [3]iccToneCurve{
			{parameters: []float64{s.gamma[0]}, lut8: &s.gamma8[0]},
			{parameters: []float64{s.gamma[1]}, lut8: &s.gamma8[1]},
			{parameters: []float64{s.gamma[2]}, lut8: &s.gamma8[2]},
		},
		offset: o,
		mat:    m,
		enc:    srgbHighPrecTable(),
	}
	for i := range 256 {
		vr, vg, vb := s.gamma8[0][i], s.gamma8[1][i], s.gamma8[2][i]
		f.rLin[i], f.gLin[i], f.bLin[i] = vr, vg, vb
		f.rCol[i] = [4]float64{o[0] + m[0]*vr, o[1] + m[3]*vr, o[2] + m[6]*vr, 0}
		f.gCol[i] = [4]float64{m[1] * vg, m[4] * vg, m[7] * vg, 0}
		f.bCol[i] = [4]float64{m[2] * vb, m[5] * vb, m[8] * vb, 0}
	}
	f.analyzeDecoupling()
	if s.fast.CompareAndSwap(nil, f) {
		return f
	}
	return s.fast.Load()
}

// compatibleBlackPoint 按浏览器的归一化亮度解释恢复奇异黑点，保留矩阵与仿射偏移
// 入参: white 源白点, black 有限非负黑点
// 返回: error 不可逆或非有限补偿错误
func (s *calRGBSpace) compatibleBlackPoint(white, black [3]float64) error {
	cone := bradford(white)
	d65 := [3]float64{.95047, 1, 1.08883}
	target := bradford(d65)
	var normalize, restore, scale, offset [3]float64
	for i, value := range black {
		if !finiteFloat(cone[i]) || cone[i] <= 0 {
			return fmt.Errorf("invalid CalRGB white point")
		}
		normalize[i] = 1 / white[i]
		restore[i] = cone[i] * d65[i] / target[i]
		decoded := value * 27 / 24389
		if value > 8 {
			decoded = math.Pow((value+16)/116, 3)
		}
		if decoded >= 1 {
			return fmt.Errorf("invalid CalRGB black point")
		}
		scale[i] = 1 / (1 - decoded)
		offset[i] = 1 - scale[i]
	}
	for column := 0; column < 3; column++ {
		value := calRGBAdapt([3]float64(s.matrix[3*column:3*column+3]), normalize)
		for i := range value {
			value[i] *= scale[i]
		}
		value = calRGBAdapt(value, restore)
		copy(s.matrix[3*column:3*column+3], value[:])
	}
	s.offset = calRGBAdapt(offset, restore)
	for _, values := range [][]float64{s.matrix[:], s.offset[:]} {
		for _, value := range values {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return fmt.Errorf("invalid CalRGB black point compensation")
			}
		}
	}
	return nil
}

// color 使用预乘矩阵与高精度sRGB查找表将CalRGB分量转换为16位sRGB颜色
// 入参: a 第一分量, b 第二分量, c 第三分量，各分量范围为0至1
// 返回: color.NRGBA64 非预乘sRGB颜色
func (s *calRGBSpace) color(a, b, c float64) color.NRGBA64 {
	if s.gamma[0] != 1 {
		a = math.Pow(a, s.gamma[0])
	}
	if s.gamma[1] != 1 {
		b = math.Pow(b, s.gamma[1])
	}
	if s.gamma[2] != 1 {
		c = math.Pow(c, s.gamma[2])
	}
	m := s.toLinearSRGB
	o := s.toLinearSRGBOffset
	t := srgbHighPrecTable()
	return color.NRGBA64{
		R: uint16(math.Round(srgbEncodeLinear(t, m[0]*a+m[1]*b+m[2]*c+o[0]) * 65535)),
		G: uint16(math.Round(srgbEncodeLinear(t, m[3]*a+m[4]*b+m[5]*c+o[1]) * 65535)),
		B: uint16(math.Round(srgbEncodeLinear(t, m[6]*a+m[7]*b+m[8]*c+o[2]) * 65535)),
		A: 65535,
	}
}

// color8With 使用调用方缓存的sRGB编码表将8位CalRGB像素转换为8位sRGB颜色，消除每像素惰性表查询开销
// 入参: t 高精度sRGB编码表, r 8位第一分量, g 8位第二分量, b 8位第三分量
// 返回: uint8 红, uint8 绿, uint8 蓝
func (s *calRGBSpace) color8With(t *srgbEncodeLUT, r, g, b uint8) (uint8, uint8, uint8) {
	a := s.gamma8[0][r]
	v := s.gamma8[1][g]
	c := s.gamma8[2][b]
	m := s.toLinearSRGB
	o := s.toLinearSRGBOffset
	return srgbEncodeLinear8(t, m[0]*a+m[1]*v+m[2]*c+o[0]),
		srgbEncodeLinear8(t, m[3]*a+m[4]*v+m[5]*c+o[1]),
		srgbEncodeLinear8(t, m[6]*a+m[7]*v+m[8]*c+o[2])
}

// grayLUT8 为CalGray单通道空间一次性构建256项8位sRGB查找表
// 返回: [256][3]uint8 8位sRGB查找表
func (s *calRGBSpace) grayLUT8() [256][3]uint8 {
	var lut [256][3]uint8
	t := srgbHighPrecTable()
	for i := range 256 {
		r, g, b := s.color8With(t, uint8(i), uint8(i), uint8(i))
		lut[i] = [3]uint8{r, g, b}
	}
	return lut
}

// linearXYZ 将已线性化分量变换为色度，保留黑点补偿的偏移
// 入参: a 第一分量, b 第二分量, c 第三分量
// 返回: [3]float64 色度分量
func (s *calRGBSpace) linearXYZ(a, b, c float64) [3]float64 {
	m := s.matrix
	return [3]float64{m[0]*a + m[3]*b + m[6]*c + s.offset[0], m[1]*a + m[4]*b + m[7]*c + s.offset[1], m[2]*a + m[5]*b + m[8]*c + s.offset[2]}
}

// ReadColorFunction 解析类型0、2、3及4的单分量颜色函数，不截断负输出
// 入参: object 函数字典或数据流
// 返回: *ColorFunction 已解析函数, error 引用或函数错误
func (r *Reader) ReadColorFunction(object Object) (*ColorFunction, error) {
	return r.readColorFunctionContext(context.Background(), object)
}

// readColorFunctionContext 在取消上下文内解析单分量颜色函数
// 入参: ctx 取消上下文, object 函数字典或数据流
// 返回: *ColorFunction 已解析函数, error 引用、函数或取消错误
func (r *Reader) readColorFunctionContext(ctx context.Context, object Object) (*ColorFunction, error) {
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
	switch value.(type) {
	case Dictionary, *Stream:
	default:
		return nil, fmt.Errorf("invalid color function")
	}
	function, err := r.readGradientFunctionContext(ctx, value, 1, 0)
	if err != nil {
		return nil, err
	}
	return &ColorFunction{function: function}, nil
}

// Evaluate 按函数定义域及输出范围求值，空函数为恒等函数
// 入参: value 有限输入值
// 返回: float64 函数结果, error 非有限值或计算错误
func (f *ColorFunction) Evaluate(value float64) (float64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("invalid color function input")
	}
	if f == nil || f.function == nil {
		return value, nil
	}
	result, err := f.function.evaluate(value)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(result[0]) || math.IsInf(result[0], 0) {
		return 0, fmt.Errorf("nonfinite color function result")
	}
	return result[0], nil
}

// RGBToCMYK 按PDF设备转换规则生成黑版并去除底色，最终分量裁切至单位范围
// 入参: rgb 设备RGB单位分量
// 返回: [4]float64 设备四色分量, error 无效分量或函数错误
func (c ColorConversion) RGBToCMYK(rgb [3]float64) ([4]float64, error) {
	var result [4]float64
	for _, value := range rgb {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
			return result, fmt.Errorf("invalid device RGB component")
		}
	}
	k := 1 - math.Max(rgb[0], math.Max(rgb[1], rgb[2]))
	black, err := c.BlackGeneration.Evaluate(k)
	if err != nil {
		return result, err
	}
	removed, err := c.UndercolorRemoval.Evaluate(k)
	if err != nil {
		return result, err
	}
	for i, value := range rgb {
		result[i] = math.Max(0, math.Min(1, 1-value-removed))
	}
	result[3] = math.Max(0, math.Min(1, black))
	return result, nil
}

// xyz 将颜色分量转换到D50连接空间，避免通过sRGB中转截断色域
// 入参: values 已校验的颜色分量, intent 渲染意图
// 返回: [3]float64 D50色度, error 变换错误
func (s *ColorSpace) xyz(values []float64, intent Name) ([3]float64, error) {
	if p := s.profile; p != nil {
		return p.xyz(values, intent)
	}
	rgb, err := s.SRGB(values, intent)
	if err != nil {
		return [3]float64{}, err
	}
	for i, v := range rgb {
		if v <= .04045 {
			rgb[i] = v / 12.92
		} else {
			rgb[i] = math.Pow((v+.055)/1.055, 2.4)
		}
	}
	r, g, b := rgb[0], rgb[1], rgb[2]
	cone := bradford([3]float64{.4124564*r + .3575761*g + .1804375*b, .2126729*r + .7151522*g + .0721750*b, .0193339*r + .1191920*g + .9503041*b})
	source, target := bradford([3]float64{.95047, 1, 1.08883}), bradford([3]float64{.9642, 1, .8249})
	for i := range cone {
		cone[i] *= target[i] / source[i]
	}
	return [3]float64{.9869929*cone[0] - .1470543*cone[1] + .1599627*cone[2], .4323053*cone[0] + .5183603*cone[1] + .0492912*cone[2], -.0085287*cone[0] + .0400428*cone[1] + .9684867*cone[2]}, nil
}

// xyz 按渲染意图取得ICC连接空间色度，传统绝对色度由相对色度与媒体白点换算
// 入参: values 单位分量, intent 渲染意图
// 返回: [3]float64 色度, error 变换错误
func (s *iccColorSpace) xyz(values []float64, intent Name) ([3]float64, error) {
	if s.alternate != nil {
		var input [4]float64
		copy(input[:], values)
		return s.alternateXYZ(input, intent)
	}
	device := s.deviceValues(values)
	values = device[:len(values)]
	if xyz, used, err := s.processXYZ(values, intent); used || err != nil {
		if err == nil && !finiteFloats(xyz[:]) {
			return [3]float64{}, fmt.Errorf("nonfinite ICC tristimulus value")
		}
		return xyz, err
	}
	legacy := intent
	if legacy == "AbsoluteColorimetric" {
		legacy = "RelativeColorimetric"
	}
	var xyz [3]float64
	if s.lut != nil {
		if s.lab {
			index, err := iccIntentIndex(legacy)
			if err != nil {
				return xyz, err
			}
			active := s.lut.toPCS[index]
			if active == nil {
				active = s.lut.toPCS[0]
			}
			scale := 1.0
			if active.precision == 16 && active.pipeline == nil {
				scale = 65280.0 / 65535
			}
			device[0] = device[0] / 100 * scale
			device[1], device[2] = (device[1]+128)/255*scale, (device[2]+128)/255*scale
		}
		var err error
		xyz, err = s.lut.xyz(values, legacy)
		if err != nil {
			return xyz, err
		}
	} else {
		if _, err := iccIntentIndex(legacy); err != nil {
			return xyz, err
		}
		if s.gray != nil {
			y := s.gray.curve.evaluate(values[0])
			if s.gray.lab {
				xyz = iccFloatLabXYZ([3]float64{100 * y, 0, 0})
			} else {
				xyz = s.gray.matrix.linearXYZ(y, y, y)
			}
		} else {
			xyz = s.rgb.matrix.offset
			for c, curve := range s.rgb.curves {
				v := curve.evaluate(values[c])
				for i := range xyz {
					xyz[i] += s.rgb.matrix.matrix[3*c+i] * v
				}
			}
		}
	}
	if !finiteFloats(xyz[:]) {
		return [3]float64{}, fmt.Errorf("nonfinite ICC tristimulus value")
	}
	if intent == "AbsoluteColorimetric" {
		return s.absoluteXYZ(xyz, false)
	}
	return xyz, nil
}

// absoluteXYZ 按ICC.1第6.3.2.2节在媒体相对色度与绝对色度间换算，不重复应用色适应矩阵
// 入参: xyz 连接空间色度, inverse 是否由绝对色度恢复相对色度
// 返回: [3]float64 换算色度, error 缺少或无效的媒体白点
func (s *iccColorSpace) absoluteXYZ(xyz [3]float64, inverse bool) ([3]float64, error) {
	for i, scale := range s.absoluteScale {
		if scale == 0 {
			return [3]float64{}, fmt.Errorf("invalid ICC media white point")
		}
		if inverse {
			xyz[i] /= scale
		} else {
			xyz[i] *= scale
		}
		if !finiteFloat(xyz[i]) {
			return [3]float64{}, fmt.Errorf("nonfinite ICC tristimulus value")
		}
	}
	return xyz, nil
}

// fromXYZ 将D50连接空间转换到ICC合成分量
// 入参: xyz D50色度, intent 渲染意图
// 返回: [4]float64 合成分量, error 不可逆或未支持的变换
func (s *iccColorSpace) fromXYZ(xyz [3]float64, intent Name) ([4]float64, error) {
	if !finiteFloats(xyz[:]) {
		return [4]float64{}, fmt.Errorf("nonfinite ICC tristimulus value")
	}
	if s.alternate != nil {
		return s.alternateFromXYZ(xyz, intent)
	}
	values, err := s.fromDeviceXYZ(xyz, intent)
	if err != nil {
		return values, err
	}
	count := s.components()
	if !finiteFloats(values[:count]) {
		return [4]float64{}, fmt.Errorf("nonfinite ICC converted color")
	}
	normalized := s.normalize(values[:count])
	if !finiteFloats(normalized[:count]) {
		return [4]float64{}, fmt.Errorf("nonfinite ICC converted color")
	}
	return normalized, nil
}

// fromDeviceXYZ 将连接空间转换为ICC设备单位，不混淆Lab设备值与PCS编码
// 入参: xyz D50色度, intent 渲染意图
// 返回: [4]float64 ICC设备分量, error 不可逆或未支持的变换
func (s *iccColorSpace) fromDeviceXYZ(xyz [3]float64, intent Name) ([4]float64, error) {
	lut, floating, err := s.inverseTransforms()
	if err != nil {
		return [4]float64{}, err
	}
	index, err := iccProcessIntentIndex(intent)
	if err != nil {
		return [4]float64{}, err
	}
	transform := floating[index]
	if intent == "AbsoluteColorimetric" && transform == nil {
		xyz, err = s.absoluteXYZ(xyz, true)
		if err != nil {
			return [4]float64{}, err
		}
		intent = "RelativeColorimetric"
		transform = floating[1]
	}
	if transform != nil {
		if s.processPCS == "Lab " {
			xyz = iccFloatXYZLab(xyz)
		}
		return transform.evaluate(xyz[:])
	}
	legacyIndex, err := iccIntentIndex(intent)
	if err != nil {
		return [4]float64{}, err
	}
	if s.lut != nil || lut != nil && (lut.fromPCS[legacyIndex] != nil || lut.fromPCS[0] != nil) {
		values, err := lut.fromXYZ(xyz, intent)
		if err == nil && s.lab {
			active := lut.fromPCS[legacyIndex]
			if active == nil {
				active = lut.fromPCS[0]
			}
			scale := 1.0
			if active.precision == 16 && active.pipeline == nil {
				scale = 65535.0 / 65280
			}
			values[0] = math.Min(100, values[0]*100*scale)
			values[1], values[2] = values[1]*255*scale-128, values[2]*255*scale-128
		}
		return values, err
	}
	var result [4]float64
	if s.gray != nil {
		if s.gray.lab {
			value, err := s.gray.curve.inverse(iccFloatXYZLab(xyz)[0] / 100)
			result[0] = value
			return result, err
		}
		m := &s.gray.matrix
		scale := m.matrix[1] + m.matrix[4] + m.matrix[7]
		if scale == 0 {
			return result, fmt.Errorf("singular ICC gray matrix")
		}
		linear := (xyz[1] - m.offset[1]) / scale
		if !finiteFloat(linear) {
			return result, fmt.Errorf("nonfinite ICC converted color")
		}
		value, err := s.gray.curve.inverse(linear)
		result[0] = value
		return result, err
	}
	m := s.rgb.matrix.matrix
	for n := range xyz {
		xyz[n] -= s.rgb.matrix.offset[n]
		if !finiteFloat(xyz[n]) {
			return result, fmt.Errorf("nonfinite ICC converted color")
		}
	}
	inverse := s.rgb.inverse
	if inverse == ([9]float64{}) {
		inverse = iccInverseMatrix(m)
	}
	if inverse == ([9]float64{}) {
		return result, fmt.Errorf("singular ICC colorant matrix")
	}
	for i, curve := range s.rgb.curves {
		linear := inverse[3*i]*xyz[0] + inverse[3*i+1]*xyz[1] + inverse[3*i+2]*xyz[2]
		if !finiteFloat(linear) {
			return result, fmt.Errorf("nonfinite ICC converted color")
		}
		v, err := curve.inverse(linear)
		if err != nil {
			return result, err
		}
		result[i] = v
	}
	return result, nil
}

// processXYZ 按对应浮点标签取得连接空间色度，无标签时保留原变换
// 入参: values 设备分量, intent 渲染意图
// 返回: [3]float64 色度, bool 是否使用浮点标签, error 求值错误
func (s *iccColorSpace) processXYZ(values []float64, intent Name) ([3]float64, bool, error) {
	index, err := iccProcessIntentIndex(intent)
	if err != nil {
		return [3]float64{}, false, err
	}
	transform := s.toFloat[index]
	absolute := intent == "AbsoluteColorimetric" && transform == nil
	if absolute {
		transform = s.toFloat[1]
	}
	if transform == nil {
		return [3]float64{}, false, nil
	}
	v, err := transform.evaluate(values)
	if err != nil {
		return [3]float64{}, true, err
	}
	xyz := [3]float64{v[0], v[1], v[2]}
	if s.processPCS == "Lab " {
		xyz = iccFloatLabXYZ(xyz)
	}
	if absolute {
		xyz, err = s.absoluteXYZ(xyz, false)
		return xyz, true, err
	}
	return xyz, true, nil
}

// inverse 反求单调ICC曲线，对超出曲线范围的有限值使用端点
// 入参: value 线性分量
// 返回: float64 编码分量, error 非有限值或不可逆的参数曲线
func (c iccToneCurve) inverse(value float64) (float64, error) {
	if !finiteFloat(value) {
		return 0, fmt.Errorf("nonfinite ICC tone curve input")
	}
	if len(c.parameters) > 0 {
		if c.direction == 2 || c.direction == 0 && c.evaluate(0) == c.evaluate(1) {
			return 0, fmt.Errorf("noninvertible ICC constant curve")
		}
		p := c.parameters
		if c.function >= 3 && (p[1] <= 0 || p[3] < 0) {
			return 0, fmt.Errorf("nonmonotonic ICC parametric curve")
		}
		v := value
		if c.function == 0 {
			if !(v > 0) {
				v = 0
			} else if v > 1 {
				v = 1
			}
			result := math.Pow(v, 1/p[0])
			if !finiteFloat(result) {
				return 0, fmt.Errorf("nonfinite ICC tone curve result")
			}
			return result, nil
		}
		if c.function <= 2 {
			if c.function == 2 {
				v -= p[3]
			}
			if !(v > 0) {
				v = 0
			}
			v = (math.Pow(v, 1/p[0]) - p[2]) / p[1]
		} else {
			offset, lowOffset := 0.0, 0.0
			if c.function == 4 {
				offset, lowOffset = p[5], p[6]
			}
			boundary := math.Inf(1)
			if p[4] <= 1 {
				boundary = math.Pow(p[1]*math.Max(0, p[4])+p[2], p[0]) + offset
			}
			lower := p[3]*p[4] + lowOffset
			if p[4] > 0 && p[4] < 1 && boundary < lower-1.0/65536 {
				return 0, fmt.Errorf("nonmonotonic ICC parametric curve")
			}
			if v < boundary && p[4] > 0 {
				if p[3] == 0 {
					v = 0
				} else {
					v = math.Min(p[4], (v-lowOffset)/p[3])
				}
			} else {
				base := v - offset
				if !(base > 0) {
					base = 0
				}
				v = (math.Pow(base, 1/p[0]) - p[2]) / p[1]
			}
		}
		if math.IsNaN(v) {
			return 0, fmt.Errorf("nonfinite ICC tone curve result")
		}
		if !(v > 0) {
			return 0, nil
		}
		if v > 1 {
			return 1, nil
		}
		return v, nil
	}
	if len(c.samples) > 1 {
		direction := c.direction
		if direction == 0 {
			direction = iccCurveDirection(c.samples)
		}
		if direction == 2 {
			return 0, fmt.Errorf("noninvertible ICC sampled curve")
		}
		sign := float64(direction)
		v := value * 65535 * sign
		i := sort.Search(len(c.samples), func(i int) bool { return float64(c.samples[i])*sign > v })
		if i == 0 {
			return 0, nil
		}
		if i == len(c.samples) {
			if v == float64(c.samples[i-1])*sign {
				i = sort.Search(len(c.samples), func(i int) bool { return float64(c.samples[i])*sign >= v })
				return float64(i) / float64(len(c.samples)-1), nil
			}
			return 1, nil
		}
		fraction := (v - float64(c.samples[i-1])*sign) / ((float64(c.samples[i]) - float64(c.samples[i-1])) * sign)
		return (float64(i-1) + fraction) / float64(len(c.samples)-1), nil
	}
	if !(value > 0) {
		return 0, nil
	}
	if value > 1 {
		return 1, nil
	}
	return value, nil
}

// PrepareConversion 准备源空间到当前空间的转换，在构造期预解析渲染意图并绑定直接转换闭包
// 入参: source 源空间, intent 渲染意图, conversion 设备转换函数
// 返回: ColorConverter 只读转换器, error 无效空间
func (s *ColorSpace) PrepareConversion(source *ColorSpace, intent Name, conversion ColorConversion) (ColorConverter, error) {
	dstComp := s.Components()
	srcComp := source.Components()
	if dstComp == 0 || srcComp == 0 {
		return ColorConverter{}, fmt.Errorf("invalid color conversion space")
	}
	normIntent := normalizeRenderingIntent(intent)
	dst := ColorSpace{Model: s.Model, profile: s.profile, mapped: s.mapped}
	src := ColorSpace{Model: source.Model, profile: source.profile, mapped: source.mapped}
	same := s.Equal(source)
	conv := ColorConverter{
		destination: dst,
		source:      src,
		intent:      normIntent,
		conversion:  conversion,
		same:        same,
		ready:       true,
		srcComp:     srcComp,
		dstComp:     dstComp,
	}
	conv.bindClosures()
	return conv, nil
}

// SourceComponents 返回源颜色空间的分量数量
// 返回: int 源分量数，未准备时为0
func (c *ColorConverter) SourceComponents() int {
	if c == nil || !c.ready {
		return 0
	}
	return c.srcComp
}

// DestinationComponents 返回目标颜色空间的分量数量
// 返回: int 目标分量数，未准备时为0
func (c *ColorConverter) DestinationComponents() int {
	if c == nil || !c.ready {
		return 0
	}
	return c.dstComp
}

// Convert 验证源分量并使用已准备的空间转换，不保留输入或共享求值缓冲
// 入参: values 源颜色分量
// 返回: [4]float64 目标分量, error 分量或变换错误
func (c *ColorConverter) Convert(values []float64) ([4]float64, error) {
	if c == nil || !c.ready {
		return [4]float64{}, fmt.Errorf("unprepared color converter")
	}
	if err := c.source.validate(values); err != nil {
		return [4]float64{}, err
	}
	return c.convertFn(values)
}

// ConvertSlice 批量转换连续打包的浮点颜色分量切片，每像素按源/目标通道数依次读写
// 入参: dst 目标浮点切片（长度为像素数*目标分量数）, src 源浮点切片（长度为像素数*源分量数）
// 返回: error 长度不匹配、分量越界或变换错误
func (c *ColorConverter) ConvertSlice(dst, src []float64) error {
	if c == nil || !c.ready {
		return fmt.Errorf("unprepared color converter")
	}
	if len(src)%c.srcComp != 0 {
		return fmt.Errorf("invalid source color slice length")
	}
	pixels := len(src) / c.srcComp
	if len(dst) != pixels*c.dstComp {
		return fmt.Errorf("invalid destination color slice length")
	}
	if pixels == 0 {
		return nil
	}
	fn := c.convertFn
	srcComp, dstComp := c.srcComp, c.dstComp
	for i := range pixels {
		in := src[i*srcComp : (i+1)*srcComp]
		for _, v := range in {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
				return fmt.Errorf("invalid color component")
			}
		}
		out, err := fn(in)
		if err != nil {
			return err
		}
		copy(dst[i*dstComp:(i+1)*dstComp], out[:dstComp])
	}
	return nil
}

// ConvertRow 批量转换一行连续打包的8位无符号整数字节像素，优先走预编译查表快路径
// 入参: dst 目标像素行字节（长度为像素数*目标分量数）, src 源像素行字节（长度为像素数*源分量数）
// 返回: error 长度不匹配或变换错误
func (c *ColorConverter) ConvertRow(dst, src []byte) error {
	if c == nil || !c.ready {
		return fmt.Errorf("unprepared color converter")
	}
	if len(src)%c.srcComp != 0 {
		return fmt.Errorf("invalid source color row length")
	}
	pixels := len(src) / c.srcComp
	if len(dst) != pixels*c.dstComp {
		return fmt.Errorf("invalid destination color row length")
	}
	if pixels == 0 {
		return nil
	}
	if c.convertRowFn != nil {
		return c.convertRowFn(dst, src)
	}
	fn := c.convertFn
	srcComp, dstComp := c.srcComp, c.dstComp
	var inBuf [4]float64
	in := inBuf[:srcComp]
	for i := range pixels {
		sOff := i * srcComp
		for ch := range srcComp {
			in[ch] = inv255FloatLUT[src[sOff+ch]]
		}
		out, err := fn(in)
		if err != nil {
			return err
		}
		dOff := i * dstComp
		for ch := range dstComp {
			v := out[ch]
			if !(v > 0) {
				dst[dOff+ch] = 0
			} else if v >= 1 {
				dst[dOff+ch] = 255
			} else {
				dst[dOff+ch] = uint8(math.Round(v * 255))
			}
		}
	}
	return nil
}

// bindClosures 在构造期为ColorConverter绑定无分支直接转换与批量8位行转换闭包
func (c *ColorConverter) bindClosures() {
	if c.same {
		c.convertFn = func(values []float64) ([4]float64, error) {
			var result [4]float64
			copy(result[:], values)
			return result, nil
		}
		c.convertRowFn = func(dst, src []byte) error {
			copy(dst, src)
			return nil
		}
		return
	}
	dstVal := c.destination
	srcVal := c.source
	intent := c.intent
	conversion := c.conversion
	if !dstVal.Calibrated() && dstVal.Model == "DeviceRGB" {
		if srcProfile := srcVal.profile; srcProfile != nil {
			if c.srcComp == 3 {
				if fast, ok := srcProfile.cachedRGBFastLUT(intent); ok {
					c.convertFn = func(values []float64) ([4]float64, error) {
						r, g, b := fast.evalRGBFloat(values[0], values[1], values[2])
						return [4]float64{r, g, b}, nil
					}
					c.convertRowFn = func(dstRow, srcRow []byte) error {
						fast.convertRowRGB8(dstRow, srcRow)
						return nil
					}
					return
				}
			}
			if fastLUT, ok := srcProfile.cachedLUTFast(intent); ok && fastLUT.channels == c.srcComp {
				c.convertFn = func(values []float64) ([4]float64, error) {
					rgb, err := srcProfile.color(values, intent)
					return [4]float64{rgb[0], rgb[1], rgb[2]}, err
				}
				c.convertRowFn = func(dstRow, srcRow []byte) error {
					fastLUT.convertRow8(dstRow, srcRow)
					return nil
				}
				return
			}
		} else if srcVal.Model == "DeviceGray" {
			c.convertFn = func(values []float64) ([4]float64, error) {
				v := values[0]
				return [4]float64{v, v, v}, nil
			}
			c.convertRowFn = func(dstRow, srcRow []byte) error {
				for i, y := range srcRow {
					o := i * 3
					dstRow[o], dstRow[o+1], dstRow[o+2] = y, y, y
				}
				return nil
			}
			return
		} else if srcVal.Model == "DeviceCMYK" {
			if prof := defaultCMYKSpace(); prof != nil {
				if fastLUT, ok := prof.cachedLUTFast("Perceptual"); ok && fastLUT.channels == 4 {
					c.convertFn = func(values []float64) ([4]float64, error) {
						rgb := deviceCMYKRGB(values)
						return [4]float64{rgb[0], rgb[1], rgb[2]}, nil
					}
					c.convertRowFn = func(dstRow, srcRow []byte) error {
						fastLUT.convertRow8(dstRow, srcRow)
						return nil
					}
					return
				}
			}
		}
	}
	if !dstVal.Calibrated() && !srcVal.Calibrated() {
		switch dstVal.Model {
		case "DeviceGray":
			if srcVal.Model == "DeviceRGB" {
				c.convertFn = func(values []float64) ([4]float64, error) {
					return [4]float64{0.3*values[0] + 0.59*values[1] + 0.11*values[2]}, nil
				}
				c.convertRowFn = func(dstRow, srcRow []byte) error {
					n := len(dstRow)
					for i := range n {
						o := i * 3
						dstRow[i] = uint8(math.Round(0.3*float64(srcRow[o]) + 0.59*float64(srcRow[o+1]) + 0.11*float64(srcRow[o+2])))
					}
					return nil
				}
				return
			}
		case "DeviceCMYK":
			if srcVal.Model == "DeviceRGB" && srcVal.Device() {
				c.convertFn = func(values []float64) ([4]float64, error) {
					return conversion.RGBToCMYK([3]float64{values[0], values[1], values[2]})
				}
				return
			}
		}
	}
	c.convertFn = func(values []float64) ([4]float64, error) {
		return dstVal.convert(values, &srcVal, intent, conversion, false)
	}
}

// selectColorSpaceWithInit 设置已解析的颜色空间，按需跳过初始默认颜色求值
// 入参: object 有效颜色空间, fill 是否填充色, initDefault 是否按规范计算初始默认颜色
// 返回: error 定义或初始颜色错误
func (p *pageInterpreter) selectColorSpaceWithInit(object Object, fill, initDefault bool) error {
	name := colorSpaceFamily(object)
	var profile *iccColorSpace
	var separation *separationSpace
	var deviceN *deviceNSpace
	var patternBase *patternColorSpace
	var calibrated *graphicsColorSpace
	array, _ := object.(Array)
	var err error
	switch name {
	case "DeviceGray", "DeviceRGB", "DeviceCMYK":
		if array != nil && len(array) != 1 {
			return fmt.Errorf("invalid device color space")
		}
	case "Pattern":
		if len(array) == 2 {
			patternBase, err = p.reader.readPatternColorSpaceContext(p.ctx, array[1], true)
		} else if array != nil && len(array) != 1 {
			return fmt.Errorf("invalid Pattern color space")
		}
	case "Lab", "CalRGB", "CalGray", "Indexed":
		calibrated = &graphicsColorSpace{displaySpace: ColorSpace{Model: "DeviceRGB", mapped: true}}
		switch name {
		case "Lab":
			calibrated.lab, err = p.reader.readLab(array)
		case "CalRGB":
			calibrated.calRGB, err = p.reader.readCalRGB(array)
		case "CalGray":
			calibrated.gray = true
			calibrated.calRGB, err = p.reader.readCalGray(array)
		case "Indexed":
			image := &Image{reader: p.reader, ColorSpace: array, Stream: &Stream{Dictionary: Dictionary{"Intent": p.state.readExtra().renderingIntent}}, Warning: p.visitor.Warning, effectiveColorSpace: true}
			calibrated.palette, err = image.paletteContext(p.ctx)
		}
	case "DeviceN":
		deviceN, err = p.reader.readDeviceNSpaceContext(p.ctx, array, true, 0)
	case "Separation":
		separation, err = p.reader.readSeparationSpaceContext(p.ctx, array, true, 0)
	case "ICCBased":
		profile, err = p.reader.readICCSourceSpaceContext(p.ctx, array, true)
	default:
		return &UnsupportedError{Feature: "color space " + string(name)}
	}
	if err != nil {
		return err
	}
	if !initDefault {
		ps := p.state.editPaint()
		if fill {
			ps.fillSpace, ps.fillPatternBase, ps.fillICC = name, patternBase, profile
			ps.fillICCValues = [4]float64{}
			ps.fillSeparation, ps.fillDeviceN, ps.fillColor = separation, deviceN, calibrated
		} else {
			ps.strokeSpace, ps.strokePatternBase, ps.strokeICC = name, patternBase, profile
			ps.strokeICCValues = [4]float64{}
			ps.strokeSeparation, ps.strokeDeviceN, ps.strokeColor = separation, deviceN, calibrated
		}
		return nil
	}
	intent := p.state.readExtra().renderingIntent
	paint := Paint{SourceSpace: name}
	switch {
	case name == "DeviceGray", name == "DeviceRGB":
		paint.Space = deviceColorSpace(name)
	case name == "DeviceCMYK":
		paint.CMYK = [4]float64{0, 0, 0, 1}
		paint.HasCMYK = true
		paint.Space = deviceCMYKSpace
		paint.Values = paint.CMYK
	case calibrated != nil:
		values := []float64{0, 0, 0}
		if calibrated.palette != nil || calibrated.gray {
			values = values[:1]
		}
		paint, err = calibrated.paint(values)
	case profile != nil:
		paint, err = profile.paint(make([]float64, profile.components()), intent)
	case deviceN != nil:
		values := make([]float64, deviceN.components)
		for i := range values {
			values[i] = 1
		}
		paint, err = deviceN.paint(values, intent)
	case separation != nil:
		paint, err = separation.paint(1, intent)
	}
	if err != nil {
		return err
	}
	ps := p.state.editPaint()
	if fill {
		paint.Alpha = ps.fill.Alpha
		ps.fillSpace, ps.fillPatternBase, ps.fillICC = name, patternBase, profile
		ps.fillICCValues = [4]float64{}
		ps.fillSeparation, ps.fillDeviceN, ps.fillColor = separation, deviceN, calibrated
		ps.fill = paint
		ps.fillICCValid = true
		ps.fillValidatedIntent = intent
	} else {
		paint.Alpha = ps.stroke.Alpha
		ps.strokeSpace, ps.strokePatternBase, ps.strokeICC = name, patternBase, profile
		ps.strokeICCValues = [4]float64{}
		ps.strokeSeparation, ps.strokeDeviceN, ps.strokeColor = separation, deviceN, calibrated
		ps.stroke = paint
		ps.strokeICCValid = true
		ps.strokeValidatedIntent = intent
	}
	return nil
}

// setDeviceColor 写入有限设备分量并清除先前颜色空间状态
// 入参: values 设备分量, name 设备空间, fill 是否填充色
// 返回: error 设备空间错误
func (p *pageInterpreter) setDeviceColor(values []float64, name Name, fill bool) error {
	ps := p.editPaint()
	alpha := ps.fill.Alpha
	if !fill {
		alpha = ps.stroke.Alpha
	}
	var clamped [4]float64
	for i, v := range values {
		clamped[i] = math.Max(0, math.Min(1, v))
	}
	space := deviceColorSpace(name)
	intent := p.state.readExtra().renderingIntent
	var rgb [3]float64
	switch name {
	case "DeviceGray":
		g := clamped[0]
		rgb = [3]float64{g, g, g}
	case "DeviceRGB":
		rgb = [3]float64{clamped[0], clamped[1], clamped[2]}
	default:
		var err error
		rgb, err = space.SRGB(clamped[:len(values)], intent)
		if err != nil {
			return err
		}
	}
	paint := Paint{SourceSpace: name, Alpha: alpha, Space: space, RGB: rgb, Values: clamped}
	if len(values) == 4 {
		paint.CMYK = clamped
		paint.HasCMYK = true
	}
	if fill {
		ps.fillSpace, ps.fillPatternBase, ps.fillICC = name, nil, nil
		ps.fillSeparation, ps.fillDeviceN, ps.fillColor = nil, nil, nil
		ps.fill = paint
		ps.fillICCValid = true
		ps.fillValidatedIntent = intent
	} else {
		ps.strokeSpace, ps.strokePatternBase, ps.strokeICC = name, nil, nil
		ps.strokeSeparation, ps.strokeDeviceN, ps.strokeColor = nil, nil, nil
		ps.stroke = paint
		ps.strokeICCValid = true
		ps.strokeValidatedIntent = intent
	}
	return nil
}

// validateBlending 按PDF第11.3.4节排除明度色度空间，并检查全部基础意图的逆向变换
// 返回: error 无效混合空间或不可逆的配置
func (s *iccColorSpace) validateBlending() error {
	if s.ranges != nil {
		return fmt.Errorf("invalid ICC blending component range")
	}
	if s.alternate != nil {
		if s.alternateBlending == nil {
			return fmt.Errorf("invalid ICC alternate blending space")
		}
		if s.alternateBlending.profile != nil {
			return s.alternateBlending.profile.validateBlending()
		}
		return nil
	}
	if s.lab {
		return fmt.Errorf("invalid ICC lightness-chromaticity blending space")
	}
	lut, floating, err := s.inverseTransforms()
	if err != nil {
		return err
	}
	for i := range 3 {
		if floating[i] != nil || lut != nil && (lut.fromPCS[i] != nil || lut.fromPCS[0] != nil) {
			continue
		}
		if s.lut != nil {
			return fmt.Errorf("missing ICC blending inverse for intent %d", i)
		}
		if s.gray != nil {
			m := s.gray.matrix.matrix
			if m[1]+m[4]+m[7] == 0 {
				return fmt.Errorf("singular ICC gray matrix")
			}
			_, err = s.gray.curve.inverse(.5)
		} else {
			if s.rgb.inverse == ([9]float64{}) && iccInverseMatrix(s.rgb.matrix.matrix) == ([9]float64{}) {
				return fmt.Errorf("singular ICC colorant matrix")
			}
			for _, curve := range s.rgb.curves {
				if _, err = curve.inverse(.5); err != nil {
					break
				}
			}
		}
		return err
	}
	return nil
}

// inverseTransforms 取得目标颜色需要的逆向变换，不修改共享正向配置
// 返回: *iccLUTSpace 传统变换, [4]*iccProcessElements 浮点变换, error 无效逆向信息
func (s *iccColorSpace) inverseTransforms() (*iccLUTSpace, [4]*iccProcessElements, error) {
	if s.inverse == nil {
		return s.lut, [4]*iccProcessElements{}, nil
	}
	i := s.inverse
	i.once.Do(i.initialize)
	return i.lut, i.process, i.err
}

// initialize 校验实际使用的逆向标签并释放原始快照，失败结果同样只计算一次
func (s *iccInverseSpace) initialize() {
	defer func() {
		s.tags = nil
		if s.err != nil {
			s.lut.fromPCS = [3]*iccLUT{}
			s.process = [4]*iccProcessElements{}
		}
		var size int64
		seenLUT := make(map[*iccLUT]bool, len(s.lut.fromPCS))
		for _, lut := range s.lut.fromPCS {
			if lut == nil || seenLUT[lut] {
				continue
			}
			seenLUT[lut] = true
			size += iccLUTMemoryBytes(lut)
		}
		seenProc := make(map[*iccProcessElements]bool, len(s.process))
		for _, proc := range s.process {
			if proc == nil || seenProc[proc] {
				continue
			}
			seenProc[proc] = true
			size += iccProcessMemoryBytes(proc)
		}
		s.initBytes = size
		s.ready.Store(true)
	}()
	for i := range s.lut.fromPCS {
		name := fmt.Sprintf("B2A%d", i)
		if data := s.tags[name]; data != nil {
			for j := 0; j < i; j++ {
				if sameICCTag(data, s.tags[fmt.Sprintf("B2A%d", j)]) {
					s.lut.fromPCS[i] = s.lut.fromPCS[j]
					break
				}
			}
			if s.lut.fromPCS[i] != nil {
				continue
			}
			s.lut.fromPCS[i], s.err = iccLookupTransform(data, 3, s.lut.components, s.lut.pcs, true)
			if s.err != nil {
				s.err = fmt.Errorf("ICC %s: %w", name, s.err)
				return
			}
		}
	}
	for i := range s.process {
		name := fmt.Sprintf("B2D%d", i)
		if data := s.tags[name]; data != nil {
			for j := 0; j < i; j++ {
				if sameICCTag(data, s.tags[fmt.Sprintf("B2D%d", j)]) {
					s.process[i] = s.process[j]
					break
				}
			}
			if s.process[i] != nil {
				continue
			}
			transform, err := parseICCProcessElements(data)
			var unsupported *UnsupportedError
			if errors.As(err, &unsupported) {
				continue
			}
			if err != nil {
				s.err = fmt.Errorf("ICC %s: %w", name, err)
				return
			}
			if transform.input != 3 || transform.output != s.lut.components {
				s.err = fmt.Errorf("invalid ICC %s channels", name)
				return
			}
			s.process[i] = transform
		}
	}
}

// evaluate 按mAB或mBA规定的顺序执行曲线、网格和带偏移矩阵
// 入参: values 单位输入分量
// 返回: [4]float64 单位输出分量
func (s *iccPipeline) evaluate(values []float64) [4]float64 {
	var v [4]float64
	copy(v[:], values)
	curves := func(set []iccToneCurve) {
		for n, c := range set {
			v[n] = c.evaluate(v[n])
		}
	}
	matrix := func() {
		if len(s.matrix) != 0 {
			in := v
			for n := 0; n < 3; n++ {
				v[n] = s.matrix[3*n]*in[0] + s.matrix[3*n+1]*in[1] + s.matrix[3*n+2]*in[2] + s.matrix[9+n]
			}
		}
	}
	if !s.reverse {
		curves(s.a)
		v = s.lookup(v)
		curves(s.m)
		matrix()
		curves(s.b)
	} else {
		curves(s.b)
		matrix()
		curves(s.m)
		v = s.lookup(v)
		curves(s.a)
	}
	return v
}

// lookup 对各维独立网格执行多线性插值，缺少网格时保留输入
// 入参: input 单位输入分量
// 返回: [4]float64 插值结果
func (s *iccPipeline) lookup(input [4]float64) [4]float64 {
	if len(s.grid) == 0 {
		return input
	}
	var index [4]int
	var fraction [4]float64
	for n, size := range s.grid {
		x := math.Max(0, math.Min(1, input[n])) * float64(size-1)
		index[n] = min(int(x), size-2)
		fraction[n] = x - float64(index[n])
	}
	var result [4]float64
	for corner := 0; corner < 1<<len(s.grid); corner++ {
		weight, offset := 1.0, 0
		for n, size := range s.grid {
			bit := corner >> n & 1
			offset = offset*size + index[n] + bit
			if bit == 0 {
				weight *= 1 - fraction[n]
			} else {
				weight *= fraction[n]
			}
		}
		for n := 0; n < s.output; n++ {
			result[n] += weight * s.values[offset*s.output+n]
		}
	}
	return result
}

// resourceColorSpace 解析当前资源的颜色空间及默认设备色，不修改共享定义
// 入参: value 颜色空间, resources 当前资源字典
// 返回: Object 有效颜色空间, error 引用或定义错误
func (r *Reader) resourceColorSpace(value Object, resources Dictionary) (Object, error) {
	return r.remapColorSpaceContext(context.Background(), value, resources, true)
}

// resourceColorSpaceContext 在取消上下文内解析当前资源的颜色空间及默认设备色
// 入参: ctx 取消上下文, value 颜色空间, resources 当前资源字典
// 返回: Object 有效颜色空间, error 引用、定义或取消错误
func (r *Reader) resourceColorSpaceContext(ctx context.Context, value Object, resources Dictionary) (Object, error) {
	return r.remapColorSpaceContext(ctx, value, resources, true)
}

// remapColorSpaceContext 在取消上下文内解析资源别名和底层设备色，默认空间本身不重复重映射
// 入参: ctx 取消上下文, value 颜色空间, resources 当前资源, remap 是否替换设备色
// 返回: Object 有效定义, error 引用、定义、预算或取消错误
func (r *Reader) remapColorSpaceContext(ctx context.Context, value Object, resources Dictionary, remap bool) (Object, error) {
	return r.remapColorSpaceState(ctx, value, resources, remap, 0, &colorRemapState{})
}

// remapColorSpaceState 携带环检测与间接引用记忆表执行颜色空间重映射
// 入参: ctx 取消上下文, value 颜色空间, resources 当前资源, remap 是否替换设备色, depth 嵌套深度, state 重映射状态
// 返回: Object 有效定义, error 引用、定义、循环或取消错误
func (r *Reader) remapColorSpaceState(ctx context.Context, value Object, resources Dictionary, remap bool, depth int, state *colorRemapState) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ref, isRef := value.(Reference)
	key := colorRemapKey{ref: ref, remap: remap}
	if isRef {
		if state.cache != nil {
			if cached, ok := state.cache[key]; ok {
				return cached, nil
			}
		}
		if state.active[key] {
			return nil, fmt.Errorf("cyclic color space reference")
		}
		if state.active == nil {
			state.active = make(map[colorRemapKey]bool)
		}
		state.active[key] = true
		defer delete(state.active, key)
	}
	result, err := r.remapColorSpaceNode(ctx, value, resources, remap, depth, state)
	if err != nil {
		return nil, err
	}
	if isRef {
		if state.cache == nil {
			state.cache = make(map[colorRemapKey]Object)
		}
		state.cache[key] = result
	}
	return result, nil
}

// resolveColorSpaceAlias 仅展开颜色空间资源名称别名，检测别名环路并保留末端间接引用
// 入参: ctx 取消上下文, value 颜色空间对象, resources 当前资源, depth 当前嵌套深度, state 重映射状态
// 返回: Object 保留末端引用的目标对象, Object 已解析的顶层定义, int 展开后的嵌套深度, error 引用、别名、循环或取消错误
func (r *Reader) resolveColorSpaceAlias(ctx context.Context, value Object, resources Dictionary, depth int, state *colorRemapState) (Object, Object, int, error) {
	current := value
	var seenNames map[Name]bool
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, 0, err
		}
		resolved, err := r.resolveColorSpace(current)
		if err != nil {
			return nil, nil, 0, err
		}
		name, named := resolved.(Name)
		if array, ok := resolved.(Array); ok && len(array) == 1 {
			name, named = array[0].(Name)
		}
		if !named || name == "DeviceGray" || name == "DeviceRGB" || name == "DeviceCMYK" || name == "Pattern" {
			return current, resolved, depth, nil
		}
		if seenNames[name] {
			return nil, nil, 0, fmt.Errorf("cyclic color space alias %q", name)
		}
		if seenNames == nil {
			seenNames = make(map[Name]bool, 4)
		}
		seenNames[name] = true
		object, err := r.Resolve(resources["ColorSpace"])
		if err != nil {
			return nil, nil, 0, err
		}
		spaces, ok := object.(Dictionary)
		if object != nil && !ok {
			return nil, nil, 0, fmt.Errorf("invalid color space resources")
		}
		target := spaces[name]
		resolvedTarget, err := r.Resolve(target)
		if err != nil {
			return nil, nil, 0, err
		}
		if resolvedTarget == nil {
			if r.warning == nil {
				return nil, nil, 0, fmt.Errorf("missing color space resource %q", name)
			}
			r.warning(Diagnostic{Message: fmt.Sprintf("missing named color space %q; PDF viewer DeviceGray default used", name)})
			return Name("DeviceGray"), Name("DeviceGray"), depth, nil
		}
		current = target
		depth++
	}
}

// remapColorSpaceNode 解析单个颜色空间节点并按需替换默认设备色
// 入参: ctx 取消上下文, value 颜色空间, resources 当前资源, remap 是否替换设备色, depth 嵌套深度, state 重映射状态
// 返回: Object 有效定义, error 引用、定义、预算或取消错误
func (r *Reader) remapColorSpaceNode(ctx context.Context, value Object, resources Dictionary, remap bool, depth int, state *colorRemapState) (Object, error) {
	value, err := r.resolveColorSpace(value)
	if err != nil {
		return nil, err
	}
	name, named := value.(Name)
	array, indexed := value.(Array)
	if indexed && len(array) == 1 {
		name, named = array[0].(Name)
	}
	if named {
		key := Name("")
		count := 0
		switch name {
		case "DeviceGray":
			key, count = "DefaultGray", 1
		case "DeviceRGB":
			key, count = "DefaultRGB", 3
		case "DeviceCMYK":
			key, count = "DefaultCMYK", 4
		case "Pattern":
			return value, nil
		}
		if count != 0 && !remap {
			return name, nil
		}
		object, err := r.Resolve(resources["ColorSpace"])
		if err != nil {
			return nil, err
		}
		spaces, ok := object.(Dictionary)
		if object != nil && !ok {
			return nil, fmt.Errorf("invalid color space resources")
		}
		if count == 0 {
			target := spaces[name]
			resolved, err := r.Resolve(target)
			if err != nil {
				return nil, err
			}
			if resolved == nil {
				if r.warning == nil {
					return nil, fmt.Errorf("missing color space resource %q", name)
				}
				r.warning(Diagnostic{Message: fmt.Sprintf("missing named color space %q; PDF viewer DeviceGray default used", name)})
				return Name("DeviceGray"), nil
			}
			return r.remapColorSpaceState(ctx, target, resources, remap, depth+1, state)
		}
		if state.defaults != nil {
			if cached, ok := state.defaults[key]; ok {
				return cached, nil
			}
		}
		defaultTarget := spaces[key]
		defaultValue, err := r.Resolve(defaultTarget)
		if err != nil {
			return nil, err
		}
		if defaultValue == nil {
			result := Object(name)
			if profile := r.deviceProfile; profile != nil && profile.Dictionary["N"] == Integer(count) {
				result = Array{Name("ICCBased"), profile}
			}
			if state.defaults == nil {
				state.defaults = make(map[Name]Object)
			}
			state.defaults[key] = result
			return result, nil
		}
		defaultValue, err = r.remapColorSpaceState(ctx, defaultTarget, resources, false, depth+1, state)
		if err != nil {
			return nil, err
		}
		family := colorSpaceFamily(defaultValue)
		if family == "Lab" || family == "Indexed" || family == "Pattern" {
			return nil, fmt.Errorf("invalid %s color space %q", key, family)
		}
		base, err := r.readPatternBaseContext(ctx, defaultValue)
		if err != nil {
			return nil, err
		}
		if base.components != count {
			return nil, fmt.Errorf("invalid %s component count", key)
		}
		if state.defaults == nil {
			state.defaults = make(map[Name]Object)
		}
		state.defaults[key] = defaultValue
		return defaultValue, nil
	}
	if !indexed || len(array) == 0 {
		return value, nil
	}
	if array[0] == Name("ICCBased") {
		return r.remapICCAlternate(ctx, array, resources, remap, depth, state)
	}
	base := -1
	switch array[0] {
	case Name("Pattern"):
		if len(array) == 2 {
			base = 1
		}
	case Name("Indexed"):
		if len(array) == 4 {
			base = 1
		}
	case Name("Separation"):
		if len(array) == 4 {
			colorant, err := r.Resolve(array[1])
			if err != nil {
				return nil, err
			}
			if colorant != Name("All") && colorant != Name("None") {
				base = 2
			}
		}
	case Name("DeviceN"):
		if len(array) == 4 || len(array) == 5 {
			_, none, err := r.deviceNColorants(array)
			if err != nil {
				return nil, err
			}
			if !none {
				base = 2
			}
		}
	}
	if base < 0 {
		return value, nil
	}
	target := array[base]
	nextDepth := depth + 1
	if base == 2 {
		var original Object
		target, original, nextDepth, err = r.resolveColorSpaceAlias(ctx, target, resources, nextDepth, state)
		if err != nil {
			return nil, err
		}
		switch colorSpaceFamily(original) {
		case "DeviceGray", "DeviceRGB", "DeviceCMYK", "CalGray", "CalRGB", "Lab", "ICCBased":
		default:
			return nil, fmt.Errorf("invalid alternate color space")
		}
	}
	resolved, err := r.remapColorSpaceState(ctx, target, resources, remap, nextDepth, state)
	if err != nil {
		return nil, err
	}
	array = append(Array(nil), array...)
	array[base] = resolved
	if array[0] == Name("DeviceN") && len(array) == 5 {
		return r.remapNChannelAttributes(ctx, array, resources, remap, depth+1, state)
	}
	return array, nil
}

// remapNChannelAttributes 解析过程空间别名与所用专色备用色，忽略未用和过程色的同名专色定义
// 入参: ctx 取消上下文, space 多色定义, resources 当前资源, remap 是否替换设备备用色, depth 嵌套深度, state 重映射状态
// 返回: Object 独立属性副本, error 引用、定义、预算或取消错误
func (r *Reader) remapNChannelAttributes(ctx context.Context, space Array, resources Dictionary, remap bool, depth int, state *colorRemapState) (Object, error) {
	value, err := r.Resolve(space[4])
	if err != nil {
		return nil, err
	}
	attrs, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid DeviceN attributes")
	}
	subtype, err := r.Resolve(attrs["Subtype"])
	if err != nil || subtype != Name("NChannel") {
		return space, err
	}
	attrs = cloneColorantDictionary(attrs)
	processNames := map[Name]bool{}
	value, err = r.Resolve(attrs["Process"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		process, ok := value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid NChannel process dictionary")
		}
		process = cloneColorantDictionary(process)
		process["ColorSpace"], err = r.remapColorSpaceState(ctx, process["ColorSpace"], resources, false, depth, state)
		if err != nil {
			return nil, err
		}
		family := colorSpaceFamily(process["ColorSpace"])
		if family != "DeviceGray" && family != "DeviceRGB" && family != "DeviceCMYK" && family != "CalGray" && family != "CalRGB" && family != "Lab" && family != "ICCBased" {
			return nil, fmt.Errorf("invalid NChannel process color space")
		}
		output, _, err := r.readDeviceNAlternateContext(ctx, process["ColorSpace"])
		if err != nil {
			return nil, err
		}
		components, err := r.Resolve(process["Components"])
		if err != nil {
			return nil, err
		}
		array, ok := components.(Array)
		if !ok {
			return nil, fmt.Errorf("invalid NChannel process components")
		}
		for _, component := range array {
			name, err := r.Resolve(component)
			if err != nil {
				return nil, err
			}
			if name, ok := name.(Name); ok {
				processNames[name] = true
			}
		}
		if output.Model == "DeviceCMYK" {
			for _, name := range [...]Name{"Cyan", "Magenta", "Yellow", "Black"} {
				processNames[name] = true
			}
		}
		attrs["Process"] = process
	}
	names, _, err := r.deviceNColorants(space)
	if err != nil {
		return nil, err
	}
	var colorants Dictionary
	for _, name := range names {
		if processNames[name] {
			continue
		}
		if colorants == nil {
			value, err := r.Resolve(attrs["Colorants"])
			if err != nil {
				return nil, err
			}
			dictionary, ok := value.(Dictionary)
			if !ok {
				return nil, fmt.Errorf("missing NChannel spot colorants")
			}
			colorants = cloneColorantDictionary(dictionary)
		}
		target, resolved, nextDepth, err := r.resolveColorSpaceAlias(ctx, colorants[name], resources, depth, state)
		if err != nil {
			return nil, err
		}
		definition, ok := resolved.(Array)
		if !ok || len(definition) != 4 || definition[0] != Name("Separation") {
			return nil, fmt.Errorf("invalid NChannel spot colorant %q", name)
		}
		colorants[name], err = r.remapColorSpaceState(ctx, target, resources, remap, nextDepth, state)
		if err != nil {
			return nil, err
		}
	}
	if colorants != nil {
		attrs["Colorants"] = colorants
	}
	space[4] = attrs
	return space, nil
}

// resourceBlendingSpaceContext 在取消上下文内解析当前资源中的混合空间及默认设备色
// 入参: ctx 取消上下文, value 混合空间, resources 当前资源字典
// 返回: *ColorSpace 混合空间, error 定义、双向变换或取消错误
func (r *Reader) resourceBlendingSpaceContext(ctx context.Context, value Object, resources Dictionary) (*ColorSpace, error) {
	value, err := r.resourceColorSpaceContext(ctx, value, resources)
	if err != nil {
		return nil, err
	}
	return r.readBlendingSpaceContext(ctx, value)
}
