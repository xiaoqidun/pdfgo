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
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
)

// GradientStop 保存渐变位置、源空间分量及对应sRGB颜色
// RGB仅表示断点颜色，区间颜色应通过渐变的ColorAt方法计算
type GradientStop struct {
	Position float64
	RGB      [3]float64
	Values   [4]float64
}

// AxialGradient 保存页面坐标中的渐变轴及两端延伸方式
// Stops仅在函数可精确展开为线性分段时提供，否则通过ValuesAt或ColorAt求值
// Background及Bounds仅用于着色图案，Matrix将Bounds映射到页面
type AxialGradient struct {
	Start, End Point
	Matrix     Matrix
	Extend     [2]bool
	Stops      []GradientStop
	Space      *ColorSpace
	Intent     Name
	Background *[4]float64
	Bounds     *Rectangle
	function   *gradientFunction
	domain     [2]float64
}

// RadialGradient 保存双圆径向渐变及两端延伸方式，Matrix将渐变坐标映射到页面
// Matrix为零值时使用单位矩阵
// Stops仅在函数可精确展开为线性分段时提供，否则通过ValuesAt或ColorAt求值
// Background及Bounds仅用于着色图案，Bounds使用渐变坐标
type RadialGradient struct {
	Matrix                 Matrix
	Start, End             Point
	StartRadius, EndRadius float64
	Extend                 [2]bool
	Stops                  []GradientStop
	Space                  *ColorSpace
	Intent                 Name
	Background             *[4]float64
	Bounds                 *Rectangle
	function               *gradientFunction
	domain                 [2]float64
}

// FunctionGradient 保存二维函数着色的定义域、源颜色及坐标变换
// Matrix将定义域映射到页面，PatternMatrix将着色坐标映射到页面
// Background及Bounds仅用于着色图案，Bounds使用着色坐标
type FunctionGradient struct {
	Domain        Rectangle
	Matrix        Matrix
	PatternMatrix Matrix
	Space         *ColorSpace
	Intent        Name
	Background    *[4]float64
	Bounds        *Rectangle
	function      *coordinateFunction
	tint          *deviceNSpace
	lab           *labSpace
}

// coordinateFunction 保存二维采样或计算器函数及各分量的独立函数
type coordinateFunction struct {
	domain  [4]float64
	bounds  []float64
	outputs int
	sampled *sampledFunction
	program *calculatorFunction
	parts   []*coordinateFunction
}

// coordinateFunctionState 保存单次二维函数着色解析的节点预算、解码字节预算及间接引用记忆表
type coordinateFunctionState struct {
	nodes  int
	bytes  int64
	limit  int64
	cached map[Reference]*coordinateFunction
}

// maxGradientLinearStops 限制一维采样渐变展开为线性分段的最大断点数，超限时退回按需函数求值
const maxGradientLinearStops = 65536

// maxGradientTotalStops 限制单次渐变函数解析跨全部子节点累计保留的最大线性断点数
const maxGradientTotalStops = maxGradientLinearStops * 4

// maxGradientFunctionNodes 限制单次渐变函数解析允许访问的最大节点数，防止共享DAG指数展开
const maxGradientFunctionNodes = 4096

// gradientParseStateKey 作为上下文键传递单次颜色或着色解析共享的渐变函数预算与记忆表
type gradientParseStateKey struct{}

// gradientFunctionKey 标识单次解析中可复用的间接函数对象及通道数
type gradientFunctionKey struct {
	ref      Reference
	channels int
}

// streamFunctionKey 标识单次解析中按流指针与输入输出维度复用的函数条目
type streamFunctionKey struct {
	stream  *Stream
	inputs  int
	outputs int
}

// cachedCalculator 保存单次解析复用的多分量计算器函数与仿射快路径
type cachedCalculator struct {
	input       []float64
	output      []float64
	expressions []affineValue
	program     *calculatorFunction
}

// gradientParseState 保存单次渐变函数解析的节点、停点与解码字节预算及间接引用记忆表
type gradientParseState struct {
	nodes       int
	stops       int
	bytes       int64
	limit       int64
	functions   map[gradientFunctionKey]*gradientFunction
	vectors     map[gradientFunctionKey]*gradientVector
	sampled     map[streamFunctionKey]*sampledFunction
	calculators map[streamFunctionKey]*cachedCalculator
}

// gradientFunction 保存已解析的一维颜色函数及可精确展开的线性分段
type gradientFunction struct {
	value     func(float64) [4]float64
	calculate func(float64) ([4]float64, error)
	linear    func([2]float64) []GradientStop
	colorants *ColorantSpace
	colorant  func(float64, []float64) error
	bytes     int64
}

// ShadingPattern 保留着色图案的源画刷和内部状态，遍历时生成非隔离挖空组
// Paint及Style只读，Background使用原始背景色，不经过渐变函数
type ShadingPattern struct {
	Paint      Paint
	Style      Style
	Background *Paint
}

// shadingPatternKey 标识当前内容流作用域内可复用的着色图案结果
type shadingPatternKey struct {
	ref      Reference
	name     Name
	matrix   Matrix
	blending *ColorSpace
}

// shadingStreamKey 标识当前内容流作用域内可复用的网格着色流结果
type shadingStreamKey struct {
	stream   *Stream
	matrix   Matrix
	intent   Name
	blending *ColorSpace
}

// shadingFillKey 标识当前内容流作用域内可复用的轴向或径向着色静态定义键
type shadingFillKey struct {
	ref      Reference
	name     Name
	intent   Name
	blending *ColorSpace
	inMask   bool
}

// cachedShadingFill 保存与绘制矩阵无关的轴向或径向着色静态定义及已求值停靠点
type cachedShadingFill struct {
	none     bool
	radial   bool
	coords   [6]float64
	extend   [2]bool
	domain   [2]float64
	stops    []GradientStop
	space    *ColorSpace
	function *gradientFunction
	process  *ProcessColorants
}

// shadingPatternCache 有界缓存着色图案、直绘着色停靠点与底层网格着色结果，超大结果通过单槽复用避免重复分配
type shadingPatternCache struct {
	byPattern  map[shadingPatternKey]Paint
	byStream   map[shadingStreamKey]Paint
	byFill     map[shadingFillKey]*cachedShadingFill
	lastKey    shadingPatternKey
	lastPaint  Paint
	hasLast    bool
	lastStream shadingStreamKey
	lastMesh   Paint
	hasMesh    bool
	bytes      int64
}

// shadingByteTracker 按节点指针去重统计着色画刷及其关联状态的子对象内存
type shadingByteTracker struct {
	functions   map[*gradientFunction]bool
	vectors     map[*gradientVector]bool
	tints       map[*deviceNSpace]bool
	separations map[*separationSpace]bool
	colorants   map[*ColorantSpace]bool
	alternates  map[*tintAlternate]bool
	profiles    map[*iccColorSpace]bool
	halftones   map[*Halftone]bool
	palettes    map[*imagePalette]bool
	sampled     map[*sampledFunction]bool
	programs    map[*calculatorFunction]bool
}

// GradientPosition 保存只读渐变几何，独立于颜色函数及着色图案边界
type GradientPosition struct {
	start      Point
	dx, dy, dr float64
	radius     float64
	scale      float64
	inverse    Matrix
	extend     [2]bool
	radial     bool
}

// maxGradientVectorTotalStops 限制多分量渐变函数跨全部通道展开线性分段的总断点数
const maxGradientVectorTotalStops = maxGradientLinearStops

// gradientVector 保留任意数量渐变分量及各分量的精确线性分段
type gradientVector struct {
	scalar    *gradientFunction
	calculate func(float64, []float64) error
	parts     []*gradientFunction
	bytes     int64
}

// gradientValues 优先计算原始函数，保留非线性、定义域和边界语义
// 入参: stops 线性分段, function 原始函数, domain 着色定义域, position 归一化位置
// 返回: [4]float64 源空间分量, error 无效参数或结果
func gradientValues(stops []GradientStop, function *gradientFunction, domain [2]float64, position float64) ([4]float64, error) {
	if math.IsNaN(position) || math.IsInf(position, 0) || function == nil && len(stops) == 0 {
		return [4]float64{}, fmt.Errorf("invalid gradient evaluation")
	}
	if function == nil {
		return gradientValue(stops, position), nil
	}
	if position <= 0 {
		position = 0
	} else if position >= 1 {
		position = 1
	}
	values, err := function.evaluate(functionValue(position, domain[0], domain[1]))
	if err != nil {
		return [4]float64{}, err
	}
	for i, value := range values {
		if value > 0 && value < 1 {
			continue
		}
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return [4]float64{}, fmt.Errorf("nonfinite gradient color")
		}
		if value <= 0 {
			values[i] = 0
		} else {
			values[i] = 1
		}
	}
	return values, nil
}

// gradientRGB 保留源空间的插值语义，不在显示颜色之间近似
// 入参: values 源分量, err 分量求值错误, space 源空间, intent 渲染意图
// 返回: [3]float64 sRGB颜色, error 参数或变换错误
func gradientRGB(values [4]float64, err error, space *ColorSpace, intent Name) ([3]float64, error) {
	if err != nil {
		return [3]float64{}, err
	}
	if space == nil {
		return [3]float64{}, fmt.Errorf("invalid gradient evaluation")
	}
	return space.SRGB(values[:space.Components()], intent)
}

// shadingRectangle 将着色边界转换为页面坐标的闭合路径
// 入参: box 矩形边界, matrix 坐标变换
// 返回: Path 矩形路径
func shadingRectangle(box Rectangle, matrix Matrix) Path {
	return Path{Segments: []Segment{
		{"M", []Point{matrix.Apply(Point{box.XMin, box.YMin})}},
		{"L", []Point{matrix.Apply(Point{box.XMax, box.YMin})}},
		{"L", []Point{matrix.Apply(Point{box.XMax, box.YMax})}},
		{"L", []Point{matrix.Apply(Point{box.XMin, box.YMax})}},
		{"C", nil},
	}}
}

// shadingColorValues 将源分量转换到备用空间，保留专色和Lab转换顺序
// 入参: space 输出空间, tint 专色变换, lab Lab变换, input 源颜色分量
// 返回: [4]float64 输出分量, error 颜色错误
func shadingColorValues(space *ColorSpace, tint *deviceNSpace, lab *labSpace, input []float64) ([4]float64, error) {
	var values [4]float64
	if tint != nil {
		var err error
		values, err = tint.values(input...)
		if err != nil {
			return values, err
		}
	} else {
		if len(input) > len(values) {
			return values, fmt.Errorf("invalid shading output component count")
		}
		copy(values[:], input)
	}
	if lab != nil {
		c := lab.color(values[0], values[1], values[2])
		values = [4]float64{float64(c.R) / 65535, float64(c.G) / 65535, float64(c.B) / 65535}
	}
	if tint == nil && lab == nil && space != nil && space.profile != nil && space.profile.ranges != nil {
		for _, value := range values[:space.Components()] {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return values, fmt.Errorf("nonfinite shading color")
			}
		}
		return space.profile.normalize(values[:space.Components()]), nil
	}
	for i, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return values, fmt.Errorf("nonfinite shading color")
		}
		values[i] = math.Max(0, math.Min(1, value))
	}
	return values, nil
}

// deviceNColorFunction 组合渐变与专色变换，保留可精确展开的分段及专色分量
// 入参: source 渐变函数, tint 专色定义
// 返回: *gradientFunction 备用颜色空间函数
func deviceNColorFunction(source *gradientFunction, tint *deviceNSpace) *gradientFunction {
	baseBytes := int64(128) + source.bytes + deviceNMemoryBytes(tint)
	mapped := &gradientFunction{bytes: baseBytes, calculate: func(x float64) ([4]float64, error) {
		values, err := source.evaluate(x)
		if err != nil {
			return values, err
		}
		return tint.values(values[:tint.components]...)
	}}
	if tint.expressions != nil && tint.lab == nil && tint.nested == nil {
		mapped = iccGradientFunction(deviceNGradientFunction(source, tint.input, tint.output, tint.expressions), tint.alternate.profile)
		mapped.bytes = max(mapped.bytes, baseBytes)
	}
	if tint.transform != nil && tint.lab == nil && tint.nested == nil {
		composed := iccGradientFunction(composeGradientFunction(source, tint.transform), tint.alternate.profile)
		mapped.linear = composed.linear
		mapped.bytes = max(mapped.bytes, composed.bytes)
	}
	mapped.colorants, mapped.colorant = tint.colorants, gradientColorantFunction(source, tint.components)
	return mapped
}

// clipGradientValues 增加截断断点，无法保留边界位置时不生成分段
// 入参: stops 源分段, bounds 各分量下界与上界
// 返回: []GradientStop 截断后的分段，不可精确表达时为空
func clipGradientValues(stops []GradientStop, bounds []float64) []GradientStop {
	if len(stops) == 0 || len(stops) > maxGradientLinearStops || !finiteFloats(bounds) {
		return nil
	}
	result := make([]GradientStop, 0, len(stops))
	for i, stop := range stops {
		if !finiteFloat(stop.Position) {
			return nil
		}
		for _, value := range stop.Values {
			if !finiteFloat(value) {
				return nil
			}
		}
		if i > 0 && stops[i-1].Position < stop.Position {
			a := stops[i-1]
			var storage [8]float64
			positions := storage[:0]
			for c := 0; c < len(bounds)/2; c++ {
				if a.Values[c] == stop.Values[c] {
					continue
				}
				lower, upper := min(a.Values[c], stop.Values[c]), max(a.Values[c], stop.Values[c])
				first := functionPosition(bounds[2*c], a.Values[c], stop.Values[c])
				last := functionPosition(bounds[2*c+1], a.Values[c], stop.Values[c])
				if bounds[2*c] != bounds[2*c+1] && first == last && first > 0 && first < 1 {
					return nil
				}
				for _, bound := range bounds[c*2 : c*2+2] {
					t := functionPosition(bound, a.Values[c], stop.Values[c])
					if math.IsNaN(t) || bound > lower && bound < upper && (t <= 0 || t >= 1) {
						return nil
					}
					if t > 0 && t < 1 {
						position := gradientPosition(a.Position, stop.Position, t)
						if position <= a.Position || position >= stop.Position {
							return nil
						}
						positions = append(positions, t)
					}
				}
			}
			slices.Sort(positions)
			var previous float64
			for i, t := range slices.Compact(positions) {
				v := GradientStop{Position: gradientPosition(a.Position, stop.Position, t)}
				if i > 0 && v.Position <= previous {
					return nil
				}
				previous = v.Position
				for c := range v.Values {
					v.Values[c] = functionValue(t, a.Values[c], stop.Values[c])
				}
				if len(result) >= maxGradientLinearStops {
					return nil
				}
				result = append(result, v)
			}
		}
		if len(result) >= maxGradientLinearStops {
			return nil
		}
		result = append(result, stop)
	}
	for i := range result {
		for c := 0; c < len(bounds)/2; c++ {
			result[i].Values[c] = math.Max(bounds[2*c], math.Min(bounds[2*c+1], result[i].Values[c]))
		}
	}
	return slices.Compact(result)
}

// gradientUnitBounds 返回设备或ICC分量的单位区间
// 入参: channels 分量数
// 返回: []float64 分量上下界
func gradientUnitBounds(channels int) []float64 {
	bounds := make([]float64, channels*2)
	for i := 0; i < channels; i++ {
		bounds[i*2+1] = 1
	}
	return bounds
}

// gradientPosition 映射单位位置到有序区间，精确保留端点并限制舍入误差
// 入参: start 区间起点, end 区间终点, position 单位位置
// 返回: float64 区间位置
func gradientPosition(start, end, position float64) float64 {
	if position == 0 {
		return start
	}
	if position == 1 {
		return end
	}
	return math.Max(start, math.Min(end, functionValue(position, start, end)))
}

// gradientInterval 截取或反向映射线性分段，保留定义域外常量和不连续边界
// 入参: stops 原分段, start 起始参数, end 终止参数
// 返回: []GradientStop 归一化分段
func gradientInterval(stops []GradientStop, start, end float64) []GradientStop {
	if len(stops) == 0 {
		return nil
	}
	if start > end {
		result := gradientInterval(stops, end, start)
		slices.Reverse(result)
		for i := range result {
			result[i].Position = 1 - result[i].Position
		}
		return result
	}
	first, last := 0, 0
	if start != end {
		first, _ = slices.BinarySearchFunc(stops, start, func(stop GradientStop, position float64) int { return cmp.Compare(stop.Position, position) })
		for first < len(stops) && stops[first].Position == start {
			first++
		}
		last, _ = slices.BinarySearchFunc(stops, end, func(stop GradientStop, position float64) int { return cmp.Compare(stop.Position, position) })
		for last < len(stops) && stops[last].Position == end {
			last++
		}
	}
	result := make([]GradientStop, 1, last-first+2)
	result[0] = GradientStop{Position: 0, Values: gradientValue(stops, start)}
	if start != end {
		for _, stop := range stops[first:last] {
			stop.Position = functionPosition(stop.Position, start, end)
			result = append(result, stop)
		}
	}
	return slices.Compact(append(result, GradientStop{Position: 1, Values: gradientValue(stops, end)}))
}

// gradientValue 计算线性分段在给定位置的颜色，重复位置使用右侧分段
// 入参: stops 原分段, position 归一化位置
// 返回: [4]float64 颜色分量
func gradientValue(stops []GradientStop, position float64) [4]float64 {
	return gradientValueSide(stops, position, false)
}

// gradientValueSide 按指定侧取得重复断点处的颜色
// 入参: stops 分段, position 位置, left 是否取左极限
// 返回: [4]float64 颜色分量
func gradientValueSide(stops []GradientStop, position float64, left bool) [4]float64 {
	if len(stops) == 0 {
		return [4]float64{}
	}
	if position < stops[0].Position {
		return stops[0].Values
	}
	if math.IsNaN(position) {
		return stops[len(stops)-1].Values
	}
	var offset int
	if left && position > stops[0].Position {
		offset, _ = slices.BinarySearchFunc(stops[1:], position, func(stop GradientStop, target float64) int {
			if stop.Position < target {
				return -1
			}
			return 1
		})
	} else {
		offset, _ = slices.BinarySearchFunc(stops[1:], position, func(stop GradientStop, target float64) int {
			if stop.Position <= target {
				return -1
			}
			return 1
		})
	}
	i := offset + 1
	if i >= len(stops) {
		return stops[len(stops)-1].Values
	}
	a, b := stops[i-1], stops[i]
	t := functionPosition(position, a.Position, b.Position)
	var value [4]float64
	for c := range value {
		value[c] = functionValue(t, a.Values[c], b.Values[c])
	}
	return value
}

// ColorAt 在源颜色空间内插值，再按渲染意图转换为sRGB
// 入参: position 归一化轴位置，范围外使用端点颜色
// 返回: [3]float64 sRGB颜色, error 无效渐变或颜色变换错误
func (g *AxialGradient) ColorAt(position float64) ([3]float64, error) {
	if g == nil {
		return [3]float64{}, fmt.Errorf("invalid gradient evaluation")
	}
	values, err := g.ValuesAt(position)
	return gradientRGB(values, err, g.Space, g.Intent)
}

// ColorAt 在源颜色空间内插值，再按渲染意图转换为sRGB
// 入参: position 归一化双圆插值位置，范围外使用端点颜色
// 返回: [3]float64 sRGB颜色, error 无效渐变或颜色变换错误
func (g *RadialGradient) ColorAt(position float64) ([3]float64, error) {
	if g == nil {
		return [3]float64{}, fmt.Errorf("invalid gradient evaluation")
	}
	values, err := g.ValuesAt(position)
	return gradientRGB(values, err, g.Space, g.Intent)
}

// ValuesAt 按原始函数计算轴向渐变的源颜色分量
// 入参: position 归一化轴位置，范围外使用端点
// 返回: [4]float64 源空间分量, error 无效求值
func (g *AxialGradient) ValuesAt(position float64) ([4]float64, error) {
	if g == nil {
		return [4]float64{}, fmt.Errorf("invalid gradient evaluation")
	}
	return gradientValues(g.Stops, g.function, g.domain, position)
}

// ValuesAt 按原始函数计算径向渐变的源颜色分量
// 入参: position 归一化双圆插值位置，范围外使用端点
// 返回: [4]float64 源空间分量, error 无效求值
func (g *RadialGradient) ValuesAt(position float64) ([4]float64, error) {
	if g == nil {
		return [4]float64{}, fmt.Errorf("invalid gradient evaluation")
	}
	return gradientValues(g.Stops, g.function, g.domain, position)
}

// numberArray 解析指定长度的数值数组
// 入参: object 数组或引用, count 数组长度
// 返回: []float64 数值, error 解析错误
func (r *Reader) numberArray(object Object, count int) ([]float64, error) {
	v, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	a, ok := v.(Array)
	if !ok {
		return nil, fmt.Errorf("expected numeric array")
	}
	if len(a) != count {
		return nil, fmt.Errorf("expected %d numbers, got %d", count, len(a))
	}
	values := make([]float64, count)
	for i, item := range a {
		values[i], err = r.number(item)
		if err != nil {
			return nil, err
		}
	}
	return values, nil
}

// shadingPatternPaint 解析着色图案的渐变、背景和边界
// 入参: v 着色字典或流, m 图案坐标到页面的变换
// 返回: Paint 渐变画刷, error 不支持的图案或解析错误
func (p *pageInterpreter) shadingPatternPaint(v Object, m Matrix) (Paint, error) {
	shading, ok := v.(Dictionary)
	if stream, streamOK := v.(*Stream); streamOK {
		shading, ok = stream.Dictionary, true
	}
	if !ok {
		return Paint{}, &UnsupportedError{Feature: "shading dictionary"}
	}
	space, err := p.shadingColorSpace(shading["ColorSpace"])
	if err != nil {
		return Paint{}, err
	}
	visible, err := p.colorSpaceVisible(space)
	if err != nil {
		return Paint{}, err
	}
	if !visible {
		return Paint{None: true}, nil
	}
	backgroundValue, err := p.reader.Resolve(shading["Background"])
	if err != nil {
		return Paint{}, err
	}
	boundsValue, err := p.reader.Resolve(shading["BBox"])
	if err != nil {
		return Paint{}, err
	}
	if stream, ok := v.(*Stream); ok {
		paint, err := p.meshPaint(stream, m)
		if err != nil {
			return Paint{}, err
		}
		mesh := paint.Mesh
		if paint.None {
			return paint, nil
		}
		if backgroundValue != nil {
			components := mesh.Space.Components()
			if mesh.tint != nil {
				components = mesh.tint.components
			}
			values, err := p.reader.numberArray(backgroundValue, components)
			if err != nil {
				return Paint{}, err
			}
			background, err := mesh.colorValues(values)
			if err != nil {
				return Paint{}, err
			}
			mesh.Background = &background
		}
		if boundsValue != nil {
			box, err := p.reader.rectangle(boundsValue)
			if err != nil {
				return Paint{}, err
			}
			mesh.Bounds = &box
		}
		return paint, nil
	}
	paint, err := p.shadingPaint(shading, m)
	if err != nil {
		return Paint{}, err
	}
	var background *[4]float64
	if paint.None {
		return paint, nil
	}
	var bounds *Rectangle
	if backgroundValue != nil {
		var destination *ColorSpace
		if paint.Axial != nil {
			destination = paint.Axial.Space
		} else if paint.Radial != nil {
			destination = paint.Radial.Space
		} else {
			destination = paint.Function.Space
		}
		_, tint, lab, components, err := p.reader.readShadingColorSpaceContext(p.ctx, space, true)
		if err != nil {
			return Paint{}, err
		}
		values, err := p.reader.numberArray(backgroundValue, components)
		if err != nil {
			return Paint{}, err
		}
		if !finiteFloats(values) {
			return Paint{}, fmt.Errorf("invalid shading background")
		}
		converted, err := shadingColorValues(destination, tint, lab, values)
		if err != nil {
			return Paint{}, err
		}
		if _, err := destination.SRGB(converted[:destination.Components()], p.state.style.RenderingIntent); err != nil {
			return Paint{}, err
		}
		background = &converted
	}
	if boundsValue != nil {
		box, err := p.reader.rectangle(boundsValue)
		if err != nil {
			return Paint{}, err
		}
		bounds = &box
	}
	if paint.Axial != nil {
		paint.Axial.Background, paint.Axial.Bounds = background, bounds
	} else if paint.Radial != nil {
		paint.Radial.Background, paint.Radial.Bounds = background, bounds
	} else {
		paint.Function.Background, paint.Function.Bounds = background, bounds
	}
	return paint, nil
}

// shadingFill 按当前裁剪和图形状态直接绘制着色资源，不改变当前路径
// 入参: operands 着色资源名, offset 当前内容流中的字节位置
// 返回: error 解析或绘制错误
func (p *pageInterpreter) shadingFill(operands []Object, offset int64) error {
	if len(operands) != 1 {
		return fmt.Errorf("invalid shading operands")
	}
	name, ok := operands[0].(Name)
	if !ok {
		return fmt.Errorf("invalid shading name")
	}
	if p.hidden {
		return nil
	}
	resources, err := p.reader.Resolve(p.resources["Shading"])
	if err != nil {
		return err
	}
	dictionary, ok := resources.(Dictionary)
	if resources != nil && !ok {
		return fmt.Errorf("invalid Shading dictionary")
	}
	raw := dictionary[name]
	value, err := p.reader.Resolve(raw)
	if err != nil {
		return err
	}
	if value == nil {
		message := fmt.Sprintf("undefined Shading resource %s; shading omitted", name)
		if p.visitor.Warning == nil {
			return fmt.Errorf("%s", message)
		}
		p.visitor.Warning(Diagnostic{Offset: offset, Message: message})
		return p.ctx.Err()
	}
	dict, ok := value.(Dictionary)
	var paint Paint
	if stream, streamOK := value.(*Stream); streamOK {
		dict = stream.Dictionary
		paint, err = p.meshPaint(stream, p.state.matrix)
	} else if ok {
		ref, _ := raw.(Reference)
		key := shadingFillKey{ref: ref, name: name, intent: p.state.style.RenderingIntent, blending: p.blendingSpace, inMask: p.maskGroup != nil}
		paint, err = p.shadingFillPaint(dict, p.state.matrix, key)
	} else {
		return &UnsupportedError{Feature: "shading dictionary"}
	}
	if err != nil {
		return err
	}
	if paint.None {
		return nil
	}
	style := p.state.style
	paint.Alpha = style.Fill.Alpha
	style.Fill = paint
	boundsValue, err := p.reader.Resolve(dict["BBox"])
	if err != nil {
		return err
	}
	if boundsValue != nil {
		box, err := p.reader.rectangle(boundsValue)
		if err != nil {
			return err
		}
		clip := shadingRectangle(box, p.state.matrix)
		if !pathFinite(clip) {
			return p.operationWarning(Operation{Operator: "sh", Offset: offset}, "nonfinite shading bounds")
		}
		style.Clips = append(append([]Path(nil), style.Clips...), clip)
	}
	if p.visitor.Path == nil {
		return fmt.Errorf("path visitor missing")
	}
	if !rectFinite(p.bounds) || p.bounds.XMax <= p.bounds.XMin || p.bounds.YMax <= p.bounds.YMin {
		return fmt.Errorf("missing shading bounds")
	}
	return p.visitor.Path(PathMark{Sequence: p.sequence, Path: shadingRectangle(p.bounds, Identity()), Style: style, Fill: true})
}

// shadingFillPaint 优先复用当前内容流作用域内已求值的轴向或径向着色定义并按当前矩阵实例化
// 入参: shading 着色字典, m 着色坐标到页面的变换, key 缓存键
// 返回: Paint 渐变画刷, error 解析错误
func (p *pageInterpreter) shadingFillPaint(shading Dictionary, m Matrix, key shadingFillKey) (Paint, error) {
	if cache := p.shadingPatterns; cache != nil {
		if def := cache.byFill[key]; def != nil {
			return p.buildShadingPaintFromDef(def, m, key.intent)
		}
	}
	def, handled, paint, err := p.parseShadingDef(shading, m)
	if err != nil || !handled {
		return paint, err
	}
	if p.shadingPatterns == nil {
		p.shadingPatterns = &shadingPatternCache{}
	}
	cost := int64(len(def.stops)) * 64
	budget := int64(formCacheLimit)
	if maxBytes, _ := effectiveStreamLimits(p.reader, nil); maxBytes > 0 && maxBytes < budget {
		budget = maxBytes
	}
	if len(p.shadingPatterns.byFill) < 1024 && cost <= budget-p.shadingPatterns.bytes {
		if p.shadingPatterns.byFill == nil {
			p.shadingPatterns.byFill = make(map[shadingFillKey]*cachedShadingFill)
		}
		p.shadingPatterns.byFill[key] = def
		p.shadingPatterns.bytes += cost
	}
	return p.buildShadingPaintFromDef(def, m, key.intent)
}

// buildShadingPaintFromDef 根据缓存的静态着色定义与本次绘制矩阵实例化渐变画刷
// 入参: def 静态着色定义, m 着色坐标到页面的变换, intent 渲染意图
// 返回: Paint 渐变画刷, error 几何变换错误
func (p *pageInterpreter) buildShadingPaintFromDef(def *cachedShadingFill, m Matrix, intent Name) (Paint, error) {
	if def.none {
		return Paint{None: true}, nil
	}
	inverse, ok := m.Inverse()
	if !ok {
		if p.visitor.Warning == nil {
			return Paint{}, fmt.Errorf("singular shading transform")
		}
		p.visitor.Warning(Diagnostic{Message: "singular shading transform ignored"})
		return Paint{None: true}, p.ctx.Err()
	}
	start := Point{def.coords[0], def.coords[1]}
	paint := Paint{Process: def.process}
	if !def.radial {
		end := Point{def.coords[2], def.coords[3]}
		if start == end {
			if p.visitor.Warning == nil {
				return Paint{}, fmt.Errorf("degenerate shading axis")
			}
			p.visitor.Warning(Diagnostic{Message: "degenerate axial shading ignored"})
			return Paint{None: true}, p.ctx.Err()
		}
		dx, dy := end.X-start.X, end.Y-start.Y
		dNorm := math.Hypot(dx, dy)
		if dNorm == 0 || math.IsNaN(dNorm) || math.IsInf(dNorm, 0) {
			return Paint{}, fmt.Errorf("invalid axial shading axis")
		}
		ux, uy := dx/dNorm, dy/dNorm
		gx, gy := inverse[0]*ux+inverse[1]*uy, inverse[2]*ux+inverse[3]*uy
		gNorm := math.Hypot(gx, gy)
		if gNorm == 0 || math.IsNaN(gNorm) || math.IsInf(gNorm, 0) {
			return Paint{}, fmt.Errorf("invalid axial shading axis")
		}
		step := dNorm / gNorm
		start = m.Apply(start)
		endPoint := Point{start.X + (gx/gNorm)*step, start.Y + (gy/gNorm)*step}
		if math.IsNaN(start.X) || math.IsInf(start.X, 0) || math.IsNaN(start.Y) || math.IsInf(start.Y, 0) || math.IsNaN(endPoint.X) || math.IsInf(endPoint.X, 0) || math.IsNaN(endPoint.Y) || math.IsInf(endPoint.Y, 0) {
			return Paint{}, fmt.Errorf("invalid axial shading axis")
		}
		paint.Axial = &AxialGradient{Matrix: m, Start: start, End: endPoint, Extend: def.extend, Stops: def.stops, Space: def.space, Intent: intent, function: def.function, domain: def.domain}
		return paint, nil
	}
	end := Point{def.coords[3], def.coords[4]}
	paint.Radial = &RadialGradient{Matrix: m, Start: start, End: end, StartRadius: def.coords[2], EndRadius: def.coords[5], Extend: def.extend, Stops: def.stops, Space: def.space, Intent: intent, function: def.function, domain: def.domain}
	return paint, nil
}

// parseShadingDef 解析与绘制矩阵无关的轴向或径向着色静态定义，二维函数着色直接回退求值
// 入参: shading 着色字典, m 着色坐标到页面的变换
// 返回: *cachedShadingFill 静态定义, bool 是否为可缓存的轴向/径向定义, Paint 回退直接结果, error 解析错误
func (p *pageInterpreter) parseShadingDef(shading Dictionary, m Matrix) (*cachedShadingFill, bool, Paint, error) {
	object, err := p.shadingColorSpace(shading["ColorSpace"])
	if err != nil {
		return nil, false, Paint{}, err
	}
	visible, err := p.colorSpaceVisible(object)
	if err != nil {
		return nil, false, Paint{}, err
	}
	if !visible {
		return &cachedShadingFill{none: true}, true, Paint{}, nil
	}
	kind, err := p.reader.Resolve(shading["ShadingType"])
	if err != nil {
		return nil, false, Paint{}, err
	}
	if kind == Integer(1) {
		if _, ok := m.Inverse(); !ok {
			if p.visitor.Warning == nil {
				return nil, false, Paint{}, fmt.Errorf("singular shading transform")
			}
			p.visitor.Warning(Diagnostic{Message: "singular shading transform ignored"})
			return nil, false, Paint{None: true}, p.ctx.Err()
		}
		paint, err := p.functionShading(shading, m)
		return nil, false, paint, err
	}
	domain := [2]float64{0, 1}
	domainValue, err := p.reader.Resolve(shading["Domain"])
	if err != nil {
		return nil, false, Paint{}, err
	}
	if domainValue != nil {
		d, err := p.reader.numberArray(domainValue, 2)
		if err != nil {
			return nil, false, Paint{}, err
		}
		if !finiteFloats(d) {
			return nil, false, Paint{}, fmt.Errorf("invalid shading domain")
		}
		domain = [2]float64(d)
	}
	count := 4
	if kind == Integer(3) {
		count = 6
	} else if kind != Integer(2) {
		return nil, false, Paint{}, &UnsupportedError{Feature: "shading type"}
	}
	coords, err := p.reader.numberArray(shading["Coords"], count)
	if err != nil {
		return nil, false, Paint{}, err
	}
	if !finiteFloats(coords) {
		return nil, false, Paint{}, fmt.Errorf("invalid shading coordinates")
	}
	if count == 6 && (coords[2] < 0 || coords[5] < 0) {
		return nil, false, Paint{}, &UnsupportedError{Feature: "radial shading radius"}
	}
	def := &cachedShadingFill{radial: count == 6, domain: domain}
	copy(def.coords[:count], coords)
	extendValue, err := p.reader.Resolve(shading["Extend"])
	if err != nil {
		return nil, false, Paint{}, err
	}
	if extendValue != nil {
		a, ok := extendValue.(Array)
		if !ok || len(a) != 2 {
			return nil, false, Paint{}, fmt.Errorf("invalid shading extension")
		}
		for i, v := range a {
			v, err = p.reader.Resolve(v)
			if err != nil {
				return nil, false, Paint{}, err
			}
			b, ok := v.(Boolean)
			if !ok {
				return nil, false, Paint{}, fmt.Errorf("invalid shading extension")
			}
			def.extend[i] = bool(b)
		}
	}
	stops, space, function, err := p.shadingStops(shading["ColorSpace"], shading["Function"], domain)
	if err != nil {
		return nil, false, Paint{}, err
	}
	for i := range stops {
		if err := p.ctx.Err(); err != nil {
			return nil, false, Paint{}, err
		}
		stop := &stops[i]
		stop.RGB, err = space.SRGB(stop.Values[:space.Components()], p.state.style.RenderingIntent)
		if err != nil {
			return nil, false, Paint{}, err
		}
	}
	def.stops, def.space, def.function = stops, space, function
	if array, ok := object.(Array); ok && len(array) == 5 && array[0] == Name("DeviceN") {
		tint, err := p.reader.readDeviceNSpaceContext(p.ctx, array, true, 0)
		if err != nil {
			return nil, false, Paint{}, err
		}
		def.process = tint.process
	}
	return def, true, Paint{}, nil
}

// shadingPaint 解析轴向或径向着色的坐标及颜色函数
// 入参: shading 着色字典, m 着色坐标到页面的变换
// 返回: Paint 渐变画刷, error 解析错误
func (p *pageInterpreter) shadingPaint(shading Dictionary, m Matrix) (Paint, error) {
	def, handled, paint, err := p.parseShadingDef(shading, m)
	if err != nil || !handled {
		return paint, err
	}
	return p.buildShadingPaintFromDef(def, m, p.state.style.RenderingIntent)
}

// shadingStops 解析渐变源空间，专色按着色函数映射到备用空间
// 入参: object 颜色空间, function 渐变函数, domain 输入区间
// 返回: []GradientStop 分段, *ColorSpace 插值空间, *gradientFunction 原始函数, error 解析错误
func (p *pageInterpreter) shadingStops(object, function Object, domain [2]float64) ([]GradientStop, *ColorSpace, *gradientFunction, error) {
	object, err := p.shadingColorSpace(object)
	if err != nil {
		return nil, nil, nil, err
	}
	array, ok := object.(Array)
	if ok && len(array) > 0 && array[0] == Name("DeviceN") {
		return p.reader.readDeviceNGradientContext(p.ctx, array, function, domain, true)
	}
	if ok && len(array) > 0 && array[0] == Name("Separation") {
		separation, err := p.reader.readSeparationSpaceContext(p.ctx, array, true, 0)
		if err != nil {
			return nil, nil, nil, err
		}
		if separation.name == "None" {
			return nil, nil, nil, &UnsupportedError{Feature: "Separation None shading"}
		}
		space, lab := separation.space, separation.lab
		source, err := p.reader.readGradientFunctionContext(p.ctx, function, 1, 0)
		if err != nil {
			return nil, nil, nil, err
		}
		if separation.nested != nil {
			f := &gradientFunction{bytes: 128 + source.bytes + separationMemoryBytes(separation), calculate: func(x float64) ([4]float64, error) {
				values, err := source.evaluate(x)
				if err != nil {
					return values, err
				}
				return separation.values(values[0])
			}}
			f.colorants, f.colorant = separation.colorants, gradientColorantFunction(source, 1)
			return nil, space, f, nil
		}
		f := composeGradientFunction(source, separation.transform)
		if lab != nil {
			f = labGradientFunction(f, lab)
		} else {
			f = iccGradientFunction(f, space.profile)
		}
		f.colorants, f.colorant = separation.colorants, gradientColorantFunction(source, 1)
		var stops []GradientStop
		if f.linear != nil {
			stops = clipGradientValues(f.linear(domain), gradientUnitBounds(space.Components()))
		}
		return stops, space, f, nil
	}
	space, _, lab, channels, err := p.reader.readShadingColorSpaceContext(p.ctx, object, true)
	if err != nil {
		return nil, nil, nil, err
	}
	f, err := p.reader.readGradientFunctionContext(p.ctx, function, channels, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	if lab != nil {
		f = labGradientFunction(f, lab)
	} else {
		f = iccGradientFunction(f, space.profile)
	}
	var stops []GradientStop
	if f.linear != nil {
		stops = clipGradientValues(f.linear(domain), gradientUnitBounds(space.Components()))
	}
	return stops, space, f, nil
}

// shadingColorSpace 解析着色颜色空间、资源引用及默认设备色
// 入参: object 颜色空间
// 返回: Object 颜色空间定义, error 解析错误
func (p *pageInterpreter) shadingColorSpace(object Object) (Object, error) {
	return p.reader.resourceColorSpaceContext(p.ctx, object, p.resources)
}

// readShadingColorSpaceContext 在取消上下文内读取原始或已按资源校验的着色源空间
// 入参: ctx 取消上下文, object 颜色空间, effective 是否已按资源校验并替换
// 返回: *ColorSpace 输出空间, *deviceNSpace 专色变换, *labSpace Lab变换, int 源分量数, error 格式、能力或取消错误
func (r *Reader) readShadingColorSpaceContext(ctx context.Context, object Object, effective bool) (*ColorSpace, *deviceNSpace, *labSpace, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, 0, err
	}
	if array, ok := object.(Array); ok && len(array) > 0 {
		switch array[0] {
		case Name("DeviceN"):
			tint, err := r.readDeviceNSpaceContext(ctx, array, effective, 0)
			if err != nil {
				return nil, nil, nil, 0, err
			}
			return tint.alternate, tint, nil, tint.components, nil
		case Name("Separation"):
			separation, err := r.readSeparationSpaceContext(ctx, array, effective, 0)
			if err != nil {
				return nil, nil, nil, 0, err
			}
			if separation.name == "None" {
				return nil, nil, nil, 0, &UnsupportedError{Feature: "Separation None shading"}
			}
			space, lab := separation.space, separation.lab
			return space, &deviceNSpace{alternate: space, lab: lab, transform: separation.transform, nested: separation.nested, components: 1, colorants: separation.colorants, none: separation.none}, nil, 1, nil
		case Name("Lab"):
			lab, err := r.readLab(array)
			return &ColorSpace{Model: "DeviceRGB", mapped: true}, nil, lab, 3, err
		}
	}
	space, err := r.readEffectiveColorSpaceContext(ctx, object, effective)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	return space, nil, nil, space.Components(), nil
}

// readDeviceNGradientContext 在取消上下文内组合原始或已按资源校验的多色渐变
// 入参: ctx 取消上下文, space 多色定义, function 渐变函数, domain 输入区间, effective 是否已按资源校验并替换
// 返回: []GradientStop 分段, *ColorSpace 输出空间, *gradientFunction 颜色函数, error 定义、函数或取消错误
func (r *Reader) readDeviceNGradientContext(ctx context.Context, space Array, function Object, domain [2]float64, effective bool) ([]GradientStop, *ColorSpace, *gradientFunction, error) {
	tint, err := r.readDeviceNSpaceContext(ctx, space, effective, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	if tint.components > 4 {
		return r.deviceNWideGradientContext(ctx, function, tint, domain)
	}
	source, err := r.readGradientFunctionContext(ctx, function, tint.components, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	mapped := deviceNColorFunction(source, tint)
	var stops []GradientStop
	if mapped.linear != nil {
		stops = clipGradientValues(mapped.linear(domain), gradientUnitBounds(tint.alternate.Components()))
	}
	return stops, tint.alternate, mapped, nil
}

// gradientColorantFunction 复用已编译源函数，将常见分量写入调用方缓冲
// 入参: source 源函数, components 源分量数
// 返回: func(float64, []float64) error 原始色料求值函数
func gradientColorantFunction(source *gradientFunction, components int) func(float64, []float64) error {
	return func(x float64, out []float64) error {
		values, err := source.evaluate(x)
		copy(out, values[:components])
		return err
	}
}

// gradientColorantAt 求值原始函数，保留定义域和源浓度裁切，不反向转换备用色
// 入参: function 映射后的渐变函数, domain 定义域, position 归一化位置
// 返回: *ColorantPaint 色料快照，非色料渐变为nil, error 参数或函数错误
func gradientColorantAt(function *gradientFunction, domain [2]float64, position float64) (*ColorantPaint, error) {
	if function == nil || function.colorants == nil {
		return nil, nil
	}
	components := len(function.colorants.Names)
	var buffer [32]float64
	values := buffer[:min(components, len(buffer))]
	if components > len(buffer) {
		values = make([]float64, components)
	}
	if err := gradientColorantValues(function, domain, position, values); err != nil {
		return nil, err
	}
	return colorantSnapshot(function.colorants, values)
}

// gradientColorantValues 在源定义域求值并裁切色料浓度，不使用备用函数区间
// 入参: function 渐变函数, domain 定义域, position 归一化位置, out 浓度缓冲
// 返回: error 定义、分量或函数错误
func gradientColorantValues(function *gradientFunction, domain [2]float64, position float64, out []float64) error {
	if function == nil || function.colorants == nil || function.colorant == nil || len(out) != len(function.colorants.Names) || math.IsNaN(position) || math.IsInf(position, 0) {
		return fmt.Errorf("invalid gradient colorant evaluation")
	}
	position = math.Max(0, math.Min(1, position))
	if err := function.colorant(functionValue(position, domain[0], domain[1]), out); err != nil {
		return err
	}
	return clampColorantValues(out)
}

// clampColorantValues 检查非有限结果并裁切到单位浓度区间
// 入参: values 原始浓度及输出
// 返回: error 非有限颜色错误
func clampColorantValues(values []float64) error {
	for i, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("nonfinite gradient color")
		}
		values[i] = math.Max(0, math.Min(1, value))
	}
	return nil
}

// colorantSnapshot 核验渐变源浓度后建立独立快照，不掩盖非有限函数结果
// 入参: space 色料定义, values 原始函数或网格分量
// 返回: *ColorantPaint 浓度快照, error 分量错误
func colorantSnapshot(space *ColorantSpace, values []float64) (*ColorantPaint, error) {
	if len(values) != len(space.Names) {
		return nil, fmt.Errorf("invalid colorant component count")
	}
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("nonfinite gradient color")
		}
	}
	return newColorantPaint(space, values), nil
}

// meshFunctionInput 插值网格函数的单输入，拒绝混用颜色分量
// 入参: weights 网格权重, colors 已校验的源分量
// 返回: float64 函数输入, error 分量错误
func meshFunctionInput(weights [4]float64, colors [4][]float64) (float64, error) {
	if len(colors[0]) != 1 {
		return 0, fmt.Errorf("invalid mesh function input count")
	}
	x := 0.0
	for i, weight := range weights {
		if weight != 0 {
			x += colors[i][0] * weight
		}
	}
	return x, nil
}

// meshInterpolate 将已校验的源分量写入零值缓冲，不产生逐像素分配
// 入参: weights 网格权重, colors 源分量, out 插值缓冲
func meshInterpolate(weights [4]float64, colors [4][]float64, out []float64) {
	for i, weight := range weights {
		if weight != 0 {
			for c, value := range colors[i] {
				out[c] += value * weight
			}
		}
	}
}

// ColorantSpace 返回轴向渐变的只读原始色料定义
// 返回: *ColorantSpace 色料定义，普通颜色空间为nil
func (g *AxialGradient) ColorantSpace() *ColorantSpace {
	if g == nil || g.function == nil {
		return nil
	}
	return g.function.colorants
}

// ColorantSpace 返回径向渐变的只读原始色料定义
// 返回: *ColorantSpace 色料定义，普通颜色空间为nil
func (g *RadialGradient) ColorantSpace() *ColorantSpace {
	if g == nil || g.function == nil {
		return nil
	}
	return g.function.colorants
}

// ColorantSpace 返回函数着色的只读原始色料定义
// 返回: *ColorantSpace 色料定义，普通颜色空间为nil
func (g *FunctionGradient) ColorantSpace() *ColorantSpace {
	if g == nil || g.tint == nil {
		return nil
	}
	return g.tint.colorants
}

// ColorantSpace 返回网格着色的只读原始色料定义
// 返回: *ColorantSpace 色料定义，普通颜色空间为nil
func (g *MeshGradient) ColorantSpace() *ColorantSpace {
	if g == nil || g.tint == nil {
		return nil
	}
	return g.tint.colorants
}

// ColorantValuesAt 将轴向渐变的原始浓度写入调用方缓冲
// 入参: position 归一化轴位置, out 与色料数等长的输出缓冲
// 返回: error 非色料渐变、参数或函数错误，错误时不保证缓冲内容
func (g *AxialGradient) ColorantValuesAt(position float64, out []float64) error {
	if g == nil {
		return fmt.Errorf("invalid gradient colorant evaluation")
	}
	return gradientColorantValues(g.function, g.domain, position, out)
}

// ColorantValuesAt 将径向渐变的原始浓度写入调用方缓冲
// 入参: position 归一化双圆插值位置, out 与色料数等长的输出缓冲
// 返回: error 非色料渐变、参数或函数错误，错误时不保证缓冲内容
func (g *RadialGradient) ColorantValuesAt(position float64, out []float64) error {
	if g == nil {
		return fmt.Errorf("invalid gradient colorant evaluation")
	}
	return gradientColorantValues(g.function, g.domain, position, out)
}

// ColorantValuesAt 求值二维源函数并裁切浓度，不经过备用色变换
// 入参: point 定义域坐标, out 与色料数等长的输出缓冲
// 返回: error 非色料渐变、参数或函数错误，错误时不保证缓冲内容
func (g *FunctionGradient) ColorantValuesAt(point Point, out []float64) error {
	space := g.ColorantSpace()
	if space == nil || len(out) != len(space.Names) || g.function == nil || len(out) != g.function.outputs || math.IsNaN(point.X) || math.IsNaN(point.Y) || math.IsInf(point.X, 0) || math.IsInf(point.Y, 0) {
		return fmt.Errorf("invalid function colorant evaluation")
	}
	point.X = math.Max(g.Domain.XMin, math.Min(g.Domain.XMax, point.X))
	point.Y = math.Max(g.Domain.YMin, math.Min(g.Domain.YMax, point.Y))
	if err := g.function.evaluate([2]float64{point.X, point.Y}, out); err != nil {
		return err
	}
	return clampColorantValues(out)
}

// ColorantValuesAt 插值网格源分量并求值函数，不分配浓度快照
// 入参: patch 网格序号, u 横向参数, v 纵向参数, out 与色料数等长的输出缓冲
// 返回: error 非色料渐变、参数或函数错误，错误时不保证缓冲内容
func (g *MeshGradient) ColorantValuesAt(patch int, u, v float64, out []float64) error {
	space := g.ColorantSpace()
	if space == nil || len(out) != len(space.Names) {
		return fmt.Errorf("invalid mesh colorant component count")
	}
	weights, colors, err := g.sourceColorsAt(patch, u, v)
	if err != nil {
		return err
	}
	components := len(colors[0])
	if g.function != nil {
		components = len(g.function.parts)
	}
	if components != len(out) {
		return fmt.Errorf("invalid mesh colorant component count")
	}
	clear(out)
	if err := g.sourceValues(weights, colors, out); err != nil {
		return err
	}
	return clampColorantValues(out)
}

// ColorantAt 求值轴向渐变的源色料浓度，不使用备用色标反推浓度
// 入参: position 归一化轴位置，范围外使用端点
// 返回: *ColorantPaint 色料快照，非色料渐变为nil, error 参数或函数错误
func (g *AxialGradient) ColorantAt(position float64) (*ColorantPaint, error) {
	if g == nil {
		return nil, nil
	}
	return gradientColorantAt(g.function, g.domain, position)
}

// ColorantAt 求值径向渐变的源色料浓度，不使用备用空间分量替代源浓度
// 入参: position 归一化双圆插值位置，范围外使用端点
// 返回: *ColorantPaint 色料快照，非色料渐变为nil, error 参数或函数错误
func (g *RadialGradient) ColorantAt(position float64) (*ColorantPaint, error) {
	if g == nil {
		return nil, nil
	}
	return gradientColorantAt(g.function, g.domain, position)
}

// ColorantAt 求值二维函数渐变的原始色料，不预先转换到组混合空间
// 入参: point 定义域坐标，不含Matrix变换
// 返回: *ColorantPaint 色料快照，非色料渐变为nil, error 参数或函数错误
func (g *FunctionGradient) ColorantAt(point Point) (*ColorantPaint, error) {
	if g == nil || g.tint == nil || g.tint.colorants == nil {
		return nil, nil
	}
	components := len(g.tint.colorants.Names)
	var buffer [32]float64
	values := buffer[:min(components, len(buffer))]
	if components > len(buffer) {
		values = make([]float64, components)
	}
	if err := g.ColorantValuesAt(point, values); err != nil {
		return nil, err
	}
	return colorantSnapshot(g.tint.colorants, values)
}

// ColorantAt 先插值网格源分量并求值函数，再保留色料浓度快照
// 入参: patch 网格序号, u 横向参数或第二顶点权重, v 纵向参数或第三顶点权重
// 返回: *ColorantPaint 色料快照，非色料网格为nil, error 参数或函数错误
func (g *MeshGradient) ColorantAt(patch int, u, v float64) (*ColorantPaint, error) {
	if g == nil || g.tint == nil || g.tint.colorants == nil {
		return nil, nil
	}
	components := len(g.tint.colorants.Names)
	var buffer [32]float64
	values := buffer[:min(components, len(buffer))]
	if components > len(buffer) {
		values = make([]float64, components)
	}
	if err := g.ColorantValuesAt(patch, u, v, values); err != nil {
		return nil, err
	}
	return colorantSnapshot(g.tint.colorants, values)
}

// sourceColorsAt 核验网格参数及参与插值的源分量，保持三角形与曲面角点顺序
// 入参: patch 网格序号, u 横向参数或第二顶点权重, v 纵向参数或第三顶点权重
// 返回: [4]float64 插值权重, [4][]float64 源分量, error 参数或分量错误
func (g *MeshGradient) sourceColorsAt(patch int, u, v float64) ([4]float64, [4][]float64, error) {
	weights, colors := [4]float64{}, [4][]float64{}
	if patch < 0 || patch >= len(g.Patches)+len(g.Triangles) || math.IsNaN(u) || math.IsNaN(v) || u < 0 || u > 1 || v < 0 || v > 1 {
		return weights, colors, fmt.Errorf("invalid mesh evaluation")
	}
	corners := 4
	if patch < len(g.Patches) {
		weights = [4]float64{(1 - u) * (1 - v), (1 - u) * v, u * v, u * (1 - v)}
		colors = g.Patches[patch].Colors
	} else {
		if u+v > 1+1e-10 {
			return weights, colors, fmt.Errorf("invalid triangle evaluation")
		}
		if sum := u + v; sum > 1 {
			u, v = u/sum, v/sum
		}
		corners = 3
		weights = [4]float64{math.Max(0, 1-u-v), u, v, 0}
		copy(colors[:], g.Triangles[patch-len(g.Patches)].Colors[:])
	}
	if len(colors[0]) == 0 {
		return weights, colors, fmt.Errorf("missing mesh color components")
	}
	for i := range corners {
		if len(colors[i]) != len(colors[0]) {
			return weights, colors, fmt.Errorf("inconsistent mesh color components")
		}
		for _, value := range colors[i] {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return weights, colors, fmt.Errorf("nonfinite mesh vertex color")
			}
		}
	}
	return weights, colors, nil
}

// sourceValues 插值源色料或函数输入，不执行备用色及校准变换
// 入参: weights 网格权重, colors 已校验的源分量, out 色料缓冲
// 返回: error 函数或分量错误
func (g *MeshGradient) sourceValues(weights [4]float64, colors [4][]float64, out []float64) error {
	if g.function != nil {
		x, err := meshFunctionInput(weights, colors)
		if err != nil {
			return err
		}
		return g.function.calculate(x, out)
	}
	meshInterpolate(weights, colors, out)
	return nil
}

// ValuesAt 按定义域内坐标计算源颜色分量，定义域外使用边界坐标
// 入参: point 定义域坐标，不含Matrix变换
// 返回: [4]float64 源颜色或备用空间分量, error 坐标或求值错误
func (g *FunctionGradient) ValuesAt(point Point) ([4]float64, error) {
	if g == nil || g.function == nil || math.IsNaN(point.X) || math.IsNaN(point.Y) || math.IsInf(point.X, 0) || math.IsInf(point.Y, 0) {
		return [4]float64{}, fmt.Errorf("invalid function shading evaluation")
	}
	point.X = math.Max(g.Domain.XMin, math.Min(g.Domain.XMax, point.X))
	point.Y = math.Max(g.Domain.YMin, math.Min(g.Domain.YMax, point.Y))
	var buffer [32]float64
	values := buffer[:min(g.function.outputs, len(buffer))]
	if g.function.outputs > len(buffer) {
		values = make([]float64, g.function.outputs)
	}
	if err := g.function.evaluate([2]float64{point.X, point.Y}, values); err != nil {
		return [4]float64{}, err
	}
	return shadingColorValues(g.Space, g.tint, g.lab, values)
}

// ColorAt 计算定义域坐标的颜色，再按渲染意图转换为sRGB
// 入参: point 定义域坐标，不含Matrix变换
// 返回: [3]float64 sRGB颜色, error 坐标或颜色变换错误
func (g *FunctionGradient) ColorAt(point Point) ([3]float64, error) {
	if g == nil {
		return [3]float64{}, fmt.Errorf("invalid function shading evaluation")
	}
	values, err := g.ValuesAt(point)
	return gradientRGB(values, err, g.Space, g.Intent)
}

// evaluate 将二维函数结果写入分量缓冲区，独立分量保留各自定义域及范围
// 入参: point 二维输入, out 输出分量缓冲区
// 返回: error 计算器或非有限结果错误
func (f *coordinateFunction) evaluate(point [2]float64, out []float64) error {
	if f.parts != nil {
		for i, part := range f.parts {
			if err := part.evaluate(point, out[i:i+1]); err != nil {
				return err
			}
		}
		return nil
	}
	for i := range point {
		point[i] = math.Max(f.domain[2*i], math.Min(f.domain[2*i+1], point[i]))
	}
	if f.sampled != nil {
		f.sampled.evaluate(point[:], out)
	} else if err := f.program.evaluate(point[:], out); err != nil {
		return err
	}
	for i, value := range out {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("nonfinite coordinate function result")
		}
		out[i] = math.Max(f.bounds[2*i], math.Min(f.bounds[2*i+1], value))
	}
	return nil
}

// calculatorProgramBytes 估算已编译计算器函数指令树与条件分支的实际堆内存占用
// 入参: f 已编译计算器函数
// 返回: int64 估算字节数
func calculatorProgramBytes(f *calculatorFunction) int64 {
	if f == nil {
		return 0
	}
	size := int64(64)
	pending := [][]calculatorInstruction{f.program}
	for len(pending) > 0 {
		last := len(pending) - 1
		instructions := pending[last]
		pending = pending[:last]
		size += int64(cap(instructions)) * 64
		for i := range instructions {
			size += int64(len(instructions[i].op))
			if cap(instructions[i].branches) > 0 {
				size += int64(cap(instructions[i].branches)) * 24
				pending = append(pending, instructions[i].branches...)
			}
		}
	}
	return size
}

// coordinateFunctionBytes 估算二维函数及其去重分量的采样与计算器内存占用
// 入参: f 二维函数定义
// 返回: int64 估算字节数
func coordinateFunctionBytes(f *coordinateFunction) int64 {
	if f == nil {
		return 0
	}
	seen := make(map[*coordinateFunction]bool)
	var walk func(*coordinateFunction) int64
	walk = func(node *coordinateFunction) int64 {
		if node == nil || seen[node] {
			return 0
		}
		seen[node] = true
		size := int64(256)
		if node.sampled != nil {
			size += int64(len(node.sampled.table.samples))
		}
		if node.program != nil {
			size += calculatorProgramBytes(node.program)
		}
		for _, part := range node.parts {
			size += walk(part)
		}
		return size
	}
	return walk(f)
}

// readCoordinateFunctionContext 在本次取消上下文内读取二维函数及独立分量
// 入参: ctx 取消上下文, object 函数或函数数组, outputs 输出分量数, domain 着色定义域
// 返回: *coordinateFunction 函数定义, error 格式、解码、预算或取消错误
func (r *Reader) readCoordinateFunctionContext(ctx context.Context, object Object, outputs int, domain Rectangle) (*coordinateFunction, error) {
	limit, _ := effectiveStreamLimits(r, nil)
	return r.readCoordinateFunctionState(ctx, object, outputs, domain, true, &coordinateFunctionState{limit: limit})
}

// readCoordinateFunctionState 携带节点预算、解码预算与间接引用记忆表解析二维函数
// 入参: ctx 取消上下文, object 函数或函数数组, outputs 输出分量数, domain 着色定义域, allowArray 是否允许函数数组, state 解析状态
// 返回: *coordinateFunction 函数定义, error 格式、解码、预算或取消错误
func (r *Reader) readCoordinateFunctionState(ctx context.Context, object Object, outputs int, domain Rectangle, allowArray bool, state *coordinateFunctionState) (*coordinateFunction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state.nodes++
	if state.nodes > maxGradientFunctionNodes {
		return nil, fmt.Errorf("%w: coordinate function node limit exceeded", ErrStreamLimitExceeded)
	}
	ref, isRef := object.(Reference)
	if !allowArray && isRef {
		if cached := state.cached[ref]; cached != nil {
			return cached, nil
		}
	}
	value, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	f := &coordinateFunction{outputs: outputs}
	if array, ok := value.(Array); ok {
		if !allowArray {
			return nil, fmt.Errorf("nested coordinate function array")
		}
		if len(array) != outputs {
			return nil, fmt.Errorf("invalid coordinate function count")
		}
		f.parts = make([]*coordinateFunction, outputs)
		for i, item := range array {
			f.parts[i], err = r.readCoordinateFunctionState(ctx, item, 1, domain, false, state)
			if err != nil {
				return nil, err
			}
		}
		return f, nil
	}
	stream, ok := value.(*Stream)
	if !ok {
		return nil, fmt.Errorf("missing two-input function stream")
	}
	dict := stream.Dictionary
	values, err := r.numberArray(dict["Domain"], 4)
	if err != nil {
		return nil, err
	}
	f.domain = [4]float64(values)
	if values[0] > domain.XMin || values[1] < domain.XMax || values[2] > domain.YMin || values[3] < domain.YMax {
		return nil, fmt.Errorf("coordinate function domain excludes shading domain")
	}
	f.bounds, err = r.numberArray(dict["Range"], 2*outputs)
	if err != nil {
		return nil, err
	}
	for i := range outputs {
		if f.bounds[2*i] > f.bounds[2*i+1] {
			return nil, fmt.Errorf("invalid coordinate function range")
		}
	}
	kind, err := r.Resolve(dict["FunctionType"])
	if err != nil {
		return nil, err
	}
	switch kind {
	case Integer(0):
		if state.limit > 0 {
			if err := r.checkCoordinateSampledBudget(dict, outputs, state); err != nil {
				return nil, err
			}
		}
		f.sampled, err = r.readSampledFunctionContext(ctx, stream, 2, outputs)
		if err == nil {
			cost := int64(len(f.sampled.table.samples))
			if state.limit > 0 && cost > state.limit-state.bytes {
				return nil, fmt.Errorf("%w: coordinate function memory limit exceeded", ErrStreamLimitExceeded)
			}
			state.bytes += cost
		}
	case Integer(4):
		var data []byte
		data, err = r.DecodeStreamContext(ctx, stream)
		if err == nil {
			if state.limit > 0 && int64(len(data)) > state.limit-state.bytes {
				return nil, fmt.Errorf("%w: coordinate function memory limit exceeded", ErrStreamLimitExceeded)
			}
			f.program, err = newCalculatorFunction(data, r.warning)
			if err == nil {
				cost := max(int64(len(data)), calculatorProgramBytes(f.program))
				if state.limit > 0 && cost > state.limit-state.bytes {
					return nil, fmt.Errorf("%w: coordinate function memory limit exceeded", ErrStreamLimitExceeded)
				}
				state.bytes += cost
			}
		}
	default:
		return nil, fmt.Errorf("invalid two-input function type")
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if !allowArray && isRef {
		if state.cached == nil {
			state.cached = make(map[Reference]*coordinateFunction)
		}
		state.cached[ref] = f
	}
	return f, nil
}

// checkCoordinateSampledBudget 解码前按采样维数和位宽预检累计采样字节预算
// 入参: dict 采样函数字典, outputs 输出分量数, state 解析状态
// 返回: error 预算超限错误
func (r *Reader) checkCoordinateSampledBudget(dict Dictionary, outputs int, state *coordinateFunctionState) error {
	sizes, err := r.numberArray(dict["Size"], 2)
	if err != nil || !finiteFloats(sizes) {
		return nil
	}
	bits, err := r.number(dict["BitsPerSample"])
	if err != nil || bits != 1 && bits != 2 && bits != 4 && bits != 8 && bits != 12 && bits != 16 && bits != 24 && bits != 32 {
		return nil
	}
	remaining := uint64(state.limit - state.bytes)
	if sizes[0] < 1 || sizes[1] < 1 || sizes[0] > float64(math.MaxInt64) || sizes[1] > float64(math.MaxInt64) || math.Trunc(sizes[0]) != sizes[0] || math.Trunc(sizes[1]) != sizes[1] {
		return nil
	}
	s0, s1 := uint64(sizes[0]), uint64(sizes[1])
	limitBits := remaining * 8
	if remaining > math.MaxUint64/8 {
		limitBits = math.MaxUint64
	}
	perSample := uint64(outputs) * uint64(bits)
	if s0 > limitBits/perSample || s1 > limitBits/(s0*perSample) {
		return fmt.Errorf("%w: coordinate function memory limit exceeded", ErrStreamLimitExceeded)
	}
	needed := (s0*s1*perSample-1)/8 + 1
	if needed > remaining {
		return fmt.Errorf("%w: coordinate function memory limit exceeded", ErrStreamLimitExceeded)
	}
	return nil
}

// functionShading 解析函数着色的定义域、颜色空间及双层坐标变换
// 入参: shading 着色字典, matrix 着色坐标到页面的变换
// 返回: Paint 函数画刷, error 格式、能力、超限或取消错误
func (p *pageInterpreter) functionShading(shading Dictionary, matrix Matrix) (Paint, error) {
	g := &FunctionGradient{Domain: Rectangle{0, 0, 1, 1}, Matrix: matrix, PatternMatrix: matrix, Intent: p.state.style.RenderingIntent}
	value, err := p.reader.Resolve(shading["Domain"])
	if err != nil {
		return Paint{}, err
	}
	if value != nil {
		v, err := p.reader.numberArray(value, 4)
		if err != nil {
			return Paint{}, err
		}
		if v[0] > v[1] || v[2] > v[3] {
			return Paint{}, fmt.Errorf("invalid function shading domain")
		}
		g.Domain = Rectangle{v[0], v[2], v[1], v[3]}
	}
	value, err = p.reader.Resolve(shading["Matrix"])
	if err != nil {
		return Paint{}, err
	}
	if value != nil {
		v, err := p.reader.numberArray(value, 6)
		if err != nil {
			return Paint{}, err
		}
		g.Matrix = matrix.Mul(Matrix(v))
	}
	if _, ok := g.Matrix.Inverse(); !ok {
		if p.visitor.Warning == nil {
			return Paint{}, fmt.Errorf("singular function shading transform")
		}
		p.visitor.Warning(Diagnostic{Message: "singular function shading transform ignored"})
		return Paint{None: true}, p.ctx.Err()
	}
	object, err := p.shadingColorSpace(shading["ColorSpace"])
	if err != nil {
		return Paint{}, err
	}
	if array, ok := object.(Array); ok && len(array) > 0 && (array[0] == Name("Indexed") || array[0] == Name("Pattern")) {
		return Paint{}, fmt.Errorf("invalid function shading color space")
	}
	var components int
	g.Space, g.tint, g.lab, components, err = p.reader.readShadingColorSpaceContext(p.ctx, object, true)
	if err != nil {
		return Paint{}, err
	}
	g.function, err = p.reader.readCoordinateFunctionContext(p.ctx, shading["Function"], components, g.Domain)
	if err != nil {
		return Paint{}, err
	}
	paint := Paint{Function: g}
	if g.tint != nil {
		paint.Process = g.tint.process
	}
	return paint, nil
}

// withGradientParseBudget 在上下文中附着单次颜色或着色解析共享的渐变函数预算与记忆表
// 入参: ctx 取消上下文, r 文档阅读器
// 返回: context.Context 携带共享解析状态的上下文
func withGradientParseBudget(ctx context.Context, r *Reader) context.Context {
	if ctx == nil {
		return nil
	}
	if state, _ := ctx.Value(gradientParseStateKey{}).(*gradientParseState); state != nil {
		return ctx
	}
	limit, _ := effectiveStreamLimits(r, nil)
	return context.WithValue(ctx, gradientParseStateKey{}, &gradientParseState{limit: limit})
}

// gradientStateFromContext 复用上下文中已附着的渐变解析状态，未附着时创建局部状态
// 入参: ctx 取消上下文, r 文档阅读器
// 返回: *gradientParseState 渐变函数解析状态
func gradientStateFromContext(ctx context.Context, r *Reader) *gradientParseState {
	if ctx != nil {
		if state, _ := ctx.Value(gradientParseStateKey{}).(*gradientParseState); state != nil {
			return state
		}
	}
	limit, _ := effectiveStreamLimits(r, nil)
	return &gradientParseState{limit: limit}
}

// gradientParsedBytes 返回上下文共享解析状态已累计消耗的解码字节数
// 入参: ctx 取消上下文
// 返回: int64 已累计解码字节数
func gradientParsedBytes(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	if state, _ := ctx.Value(gradientParseStateKey{}).(*gradientParseState); state != nil {
		return state.bytes
	}
	return 0
}

// remainingStops 返回单次解析剩余允许保留的累计线性停点数
// 返回: int 剩余停点预算
func (s *gradientParseState) remainingStops() int {
	if s.stops >= maxGradientTotalStops {
		return 0
	}
	return maxGradientTotalStops - s.stops
}

// reserveStops 从单次解析总预算中扣减指定数量的线性停点
// 入参: count 新增停点数
// 返回: bool 是否在预算内并已扣减
func (s *gradientParseState) reserveStops(count int) bool {
	if count <= 0 || count > maxGradientTotalStops-s.stops {
		return false
	}
	s.stops += count
	return true
}

// reserveBytes 从单次解析总字节预算中扣减指定解码或编译堆占用
// 入参: size 新增字节数
// 返回: error 超出预算时返回包装ErrStreamLimitExceeded的错误
func (s *gradientParseState) reserveBytes(size int64) error {
	if size <= 0 {
		return nil
	}
	if s.limit > 0 && size > s.limit-s.bytes {
		return fmt.Errorf("%w: gradient function memory limit exceeded", ErrStreamLimitExceeded)
	}
	s.bytes += size
	return nil
}

// checkSampledSizesBudget 解码前按多维采样尺寸和位宽预检累计字节预算
// 入参: sizes 各维度样本数, outputs 输出分量数, bits 每样本位数, state 解析状态
// 返回: error 预算超限错误
func checkSampledSizesBudget(sizes []float64, outputs, bits int, state *gradientParseState) error {
	if state == nil || state.limit <= 0 {
		return nil
	}
	remaining := uint64(max(int64(0), state.limit-state.bytes))
	limitBits := remaining * 8
	if remaining > math.MaxUint64/8 {
		limitBits = math.MaxUint64
	}
	totalBits := uint64(outputs) * uint64(bits)
	if totalBits == 0 {
		return nil
	}
	for _, size := range sizes {
		if size < 1 || size > float64(math.MaxInt64) || math.Trunc(size) != size {
			return nil
		}
		s := uint64(size)
		if s > limitBits/totalBits {
			return fmt.Errorf("%w: gradient function memory limit exceeded", ErrStreamLimitExceeded)
		}
		totalBits *= s
	}
	if (totalBits-1)/8+1 > remaining {
		return fmt.Errorf("%w: gradient function memory limit exceeded", ErrStreamLimitExceeded)
	}
	return nil
}

// constantGradientFunction 保存单点函数的确定结果及常量分段
// 入参: values 函数结果
// 返回: *gradientFunction 常量函数
func constantGradientFunction(values [4]float64) *gradientFunction {
	return &gradientFunction{
		bytes: 256,
		value: func(float64) [4]float64 { return values },
		linear: func([2]float64) []GradientStop {
			return []GradientStop{{Position: 0, Values: values}, {Position: 1, Values: values}}
		},
	}
}

// labGradientFunction 在源函数求值后转换Lab，不将非线性颜色变换近似为线性分段
// 入参: source 源函数, lab Lab颜色参数
// 返回: *gradientFunction 显示颜色函数
func labGradientFunction(source *gradientFunction, lab *labSpace) *gradientFunction {
	return &gradientFunction{bytes: 128 + source.bytes, calculate: func(x float64) ([4]float64, error) {
		values, err := source.evaluate(x)
		if err != nil {
			return values, err
		}
		return shadingColorValues(nil, nil, lab, values[:3])
	}}
}

// iccGradientFunction 在源函数求值后裁切并归一化ICC分量，保留范围外截断语义
// 入参: source 源函数, profile ICC源空间
// 返回: *gradientFunction 合成分量函数
func iccGradientFunction(source *gradientFunction, profile *iccColorSpace) *gradientFunction {
	if profile == nil || profile.ranges == nil {
		return source
	}
	mapped := &gradientFunction{bytes: 128 + source.bytes, calculate: func(x float64) ([4]float64, error) {
		values, err := source.evaluate(x)
		if err != nil {
			return values, err
		}
		for _, value := range values[:profile.components()] {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return values, fmt.Errorf("nonfinite shading color")
			}
		}
		return profile.normalize(values[:profile.components()]), nil
	}}
	if source.linear != nil {
		mapped.linear = func(interval [2]float64) []GradientStop {
			return iccGradientStops(source.linear(interval), profile)
		}
	}
	return mapped
}

// iccGradientStops 归一化精确分段并保留源范围的截断位置，不将颜色变换近似为RGB分段
// 入参: stops 源分量分段, profile ICC源空间
// 返回: []GradientStop 合成分量分段
func iccGradientStops(stops []GradientStop, profile *iccColorSpace) []GradientStop {
	if len(stops) == 0 || len(stops) > maxGradientLinearStops {
		return nil
	}
	if profile == nil || profile.ranges == nil {
		return stops
	}
	ranges := profile.sourceRanges()
	stops = clipGradientValues(stops, ranges[:profile.components()*2])
	for i := range stops {
		stops[i].Values = profile.normalize(stops[i].Values[:profile.components()])
	}
	return stops
}

// composeGradientFunction 将单分量渐变输入着色函数，保留分段、跳变及非线性计算
// 入参: source 浓度函数, tint 着色函数
// 返回: *gradientFunction 复合颜色函数
func composeGradientFunction(source, tint *gradientFunction) *gradientFunction {
	size := int64(128) + source.bytes
	if tint != source {
		size += tint.bytes
	}
	f := &gradientFunction{bytes: size, calculate: func(x float64) ([4]float64, error) {
		values, err := source.evaluate(x)
		if err != nil {
			return [4]float64{}, err
		}
		return tint.evaluate(math.Max(0, math.Min(1, values[0])))
	}}
	if source.linear != nil && tint.linear != nil {
		f.linear = func(interval [2]float64) []GradientStop {
			stops := clipGradientValues(source.linear(interval), []float64{0, 1})
			if len(stops) == 0 {
				return nil
			}
			result := make([]GradientStop, 0, len(stops))
			for i, stop := range stops {
				if i > 0 && stops[i-1].Position < stop.Position {
					previous := stops[i-1]
					mappedStops := tint.linear([2]float64{previous.Values[0], stop.Values[0]})
					if len(mappedStops) == 0 {
						return nil
					}
					for _, mapped := range mappedStops {
						mapped.Position = gradientPosition(previous.Position, stop.Position, mapped.Position)
						if len(result) == 0 || result[len(result)-1] != mapped {
							if len(result) >= maxGradientLinearStops {
								return nil
							}
							result = append(result, mapped)
						}
					}
				} else {
					mappedStops := tint.linear([2]float64{stop.Values[0], stop.Values[0]})
					if len(mappedStops) == 0 {
						return nil
					}
					values := gradientValue(mappedStops, 0)
					mapped := GradientStop{Position: stop.Position, Values: values}
					if len(result) == 0 || result[len(result)-1] != mapped {
						if len(result) >= maxGradientLinearStops {
							return nil
						}
						result = append(result, mapped)
					}
				}
			}
			return result
		}
	}
	return f
}

// deviceNGradientFunction 在源函数后应用多色仿射映射，保留非线性和范围截断
// 入参: source 源函数, input 着色输入区间, output 着色输出区间, expressions 仿射输出表达式
// 返回: *gradientFunction 备用空间函数
func deviceNGradientFunction(source *gradientFunction, input, output []float64, expressions []affineValue) *gradientFunction {
	unit := gradientUnitBounds(len(input) / 2)
	transform := func(values [4]float64) (result [4]float64) {
		for c, expression := range expressions {
			result[c] = expression[0]
			for j, coefficient := range expression[1:] {
				result[c] += coefficient * values[j]
			}
		}
		return
	}
	f := &gradientFunction{bytes: 128 + source.bytes + int64(len(expressions))*48, calculate: func(x float64) ([4]float64, error) {
		values, err := source.evaluate(x)
		if err != nil {
			return [4]float64{}, err
		}
		values = clipGradientValue(clipGradientValue(values, unit), input)
		return clipGradientValue(transform(values), output), nil
	}}
	if source.linear != nil {
		f.linear = func(interval [2]float64) []GradientStop {
			stops := clipGradientValues(clipGradientValues(source.linear(interval), unit), input)
			for i := range stops {
				stops[i].Values = transform(stops[i].Values)
			}
			return clipGradientValues(stops, output)
		}
	}
	return f
}

// gradientDomain 将函数定义域中的分段限制或反向映射到调用区间
// 入参: stops 定义域分段, domain 定义域, interval 调用区间
// 返回: []GradientStop 调用区间分段
func gradientDomain(stops []GradientStop, domain []float64, interval [2]float64) []GradientStop {
	return gradientInterval(stops, functionPosition(interval[0], domain[0], domain[1]), functionPosition(interval[1], domain[0], domain[1]))
}

// clipGradientValue 按函数范围限制各输出分量
// 入参: values 原值, limits 分量上下界
// 返回: [4]float64 截断值
func clipGradientValue(values [4]float64, limits []float64) [4]float64 {
	for c := 0; c < len(limits)/2; c++ {
		values[c] = math.Max(limits[2*c], math.Min(limits[2*c+1], values[c]))
	}
	return values
}

// mergeGradientFunctions 合并独立分量的精确断点和跳变，超限或缺失分段时返回nil
// 入参: functions 分量函数, interval 输入区间
// 返回: []GradientStop 合并分段
func mergeGradientFunctions(functions []*gradientFunction, interval [2]float64) []GradientStop {
	parts := make([][]GradientStop, len(functions))
	positions := []float64{0, 1}
	for i, function := range functions {
		part := function.linear(interval)
		if len(part) == 0 || len(part) > maxGradientLinearStops {
			return nil
		}
		parts[i] = part
		for _, stop := range part {
			positions = append(positions, stop.Position)
		}
		if len(positions) > maxGradientLinearStops {
			slices.Sort(positions)
			positions = slices.Compact(positions)
			if len(positions) > maxGradientLinearStops {
				return nil
			}
		}
	}
	slices.Sort(positions)
	positions = slices.Compact(positions)
	stops := make([]GradientStop, 0, len(positions))
	for _, position := range positions {
		for _, left := range []bool{true, false} {
			stop := GradientStop{Position: position}
			for c, part := range parts {
				stop.Values[c] = gradientValueSide(part, position, left)[0]
			}
			if len(stops) == 0 || stops[len(stops)-1] != stop {
				if len(stops) >= maxGradientLinearStops {
					return nil
				}
				stops = append(stops, stop)
			}
		}
	}
	return stops
}

// sampledGradientPositions 提取采样函数定义域内的精确样本位置，超限、坍缩或取消时返回nil
// 入参: ctx 取消上下文, f 已解析采样函数, limit 最大断点数上限
// 返回: []float64 升序样本位置
func sampledGradientPositions(ctx context.Context, f *tintFunction, limit int) []float64 {
	if limit < 2 {
		return nil
	}
	positions := []float64{f.domain[0], f.domain[1]}
	if f.encoded[0] != f.encoded[1] {
		lo, hi := min(f.encoded[0], f.encoded[1]), max(f.encoded[0], f.encoded[1])
		start, end := 0, f.size-1
		if lo >= 0 {
			if lo >= float64(f.size-1) {
				start = f.size
			} else {
				start = int(math.Floor(lo)) + 1
			}
		}
		if hi <= float64(end) {
			if hi <= 0 {
				end = -1
			} else {
				end = int(math.Ceil(hi)) - 1
			}
		}
		if end >= start && int64(end)-int64(start)+3 > int64(limit) {
			return nil
		}
		var previous float64
		for i := start; i <= end; i++ {
			if i&255 == 0 && ctx.Err() != nil {
				return nil
			}
			x := functionValue(functionPosition(float64(i), f.encoded[0], f.encoded[1]), f.domain[0], f.domain[1])
			if !(x > f.domain[0] && x < f.domain[1]) || i > start && x == previous {
				return nil
			}
			previous = x
			positions = append(positions, x)
		}
	}
	slices.Sort(positions)
	return slices.Compact(positions)
}

// sampledGradientStops 展开采样函数的精确断点及范围截断，超限时返回nil退回按需求值
// 入参: ctx 取消上下文, f 已解析采样函数, limit 最大断点数上限
// 返回: []GradientStop 定义域中的线性分段
func sampledGradientStops(ctx context.Context, f *tintFunction, limit int) []GradientStop {
	positions := sampledGradientPositions(ctx, f, limit)
	if len(positions) == 0 {
		return nil
	}
	raw := *f
	raw.values = make([]float64, 2*f.channels)
	for i := 0; i < f.channels; i++ {
		raw.values[2*i], raw.values[2*i+1] = math.Inf(-1), math.Inf(1)
	}
	stops := make([]GradientStop, len(positions))
	for i, x := range positions {
		stops[i].Position = functionPosition(x, f.domain[0], f.domain[1])
		if i > 0 && stops[i].Position <= stops[i-1].Position {
			return nil
		}
		raw.colorInto(x, stops[i].Values[:f.channels])
	}
	stops = clipGradientValues(stops, f.values)
	if len(stops) > limit {
		return nil
	}
	return stops
}

// evaluate 计算颜色函数并传递运行时算术错误
// 入参: x 输入分量
// 返回: [4]float64 输出分量, error 求值错误
func (f *gradientFunction) evaluate(x float64) ([4]float64, error) {
	if f.calculate != nil {
		return f.calculate(x)
	}
	return f.value(x), nil
}

// readGradientFunctionContext 在取消上下文内解析采样、指数、拼接及计算器函数
// 入参: ctx 取消上下文, object 函数对象, channels 输出分量数, depth 嵌套深度
// 返回: *gradientFunction 颜色函数, error 解析、预算或取消错误
func (r *Reader) readGradientFunctionContext(ctx context.Context, object Object, channels, depth int) (*gradientFunction, error) {
	return r.readGradientFunctionState(ctx, object, channels, depth, gradientStateFromContext(ctx, r))
}

// readGradientFunctionState 携带节点、停点与字节预算及间接引用记忆表解析渐变函数
// 入参: ctx 取消上下文, object 函数对象, channels 输出分量数, depth 嵌套深度, state 解析状态
// 返回: *gradientFunction 颜色函数, error 解析、预算或取消错误
func (r *Reader) readGradientFunctionState(ctx context.Context, object Object, channels, depth int, state *gradientParseState) (*gradientFunction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if channels < 1 || channels > 4 {
		return nil, &UnsupportedError{Feature: "gradient function component count"}
	}
	if depth >= 32 {
		return nil, fmt.Errorf("gradient function recursion limit exceeded")
	}
	if ctx.Value(gradientParseStateKey{}) != state {
		ctx = context.WithValue(ctx, gradientParseStateKey{}, state)
	}
	state.nodes++
	if state.nodes > maxGradientFunctionNodes {
		return nil, fmt.Errorf("gradient function complexity limit exceeded")
	}
	ref, isRef := object.(Reference)
	key := gradientFunctionKey{ref: ref, channels: channels}
	if isRef && state.functions != nil {
		if cached := state.functions[key]; cached != nil {
			return cached, nil
		}
	}
	f, err := r.readGradientFunctionNode(ctx, object, channels, depth, state)
	if err != nil {
		return nil, err
	}
	if isRef {
		if state.functions == nil {
			state.functions = make(map[gradientFunctionKey]*gradientFunction)
		}
		state.functions[key] = f
	}
	return f, nil
}

// readGradientFunctionNode 解析单个渐变函数节点并在拼接展开超限时退回按需求值
// 入参: ctx 取消上下文, object 函数对象, channels 输出分量数, depth 嵌套深度, state 解析状态
// 返回: *gradientFunction 颜色函数, error 解析、预算或取消错误
func (r *Reader) readGradientFunctionNode(ctx context.Context, object Object, channels, depth int, state *gradientParseState) (*gradientFunction, error) {
	v, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	if array, ok := v.(Array); ok {
		if len(array) != channels {
			return nil, fmt.Errorf("invalid gradient function count")
		}
		parts := make([]*gradientFunction, channels)
		seen := make(map[*gradientFunction]bool, channels)
		size := int64(256) + int64(channels)*8
		linear := true
		for i, object := range array {
			parts[i], err = r.readGradientFunctionState(ctx, object, 1, depth+1, state)
			if err != nil {
				return nil, err
			}
			if !seen[parts[i]] {
				seen[parts[i]] = true
				size += parts[i].bytes
			}
			linear = linear && parts[i].linear != nil
		}
		f := &gradientFunction{bytes: size, calculate: func(x float64) (values [4]float64, err error) {
			for c, part := range parts {
				result, evalErr := part.evaluate(x)
				if evalErr != nil {
					return values, evalErr
				}
				values[c] = result[0]
			}
			return
		}}
		if linear {
			f.linear = func(interval [2]float64) []GradientStop { return mergeGradientFunctions(parts, interval) }
		}
		return f, nil
	}
	dict, ok := v.(Dictionary)
	if stream, streamOK := v.(*Stream); streamOK && stream != nil {
		dict, ok = stream.Dictionary, true
	}
	if !ok {
		return nil, fmt.Errorf("invalid gradient function")
	}
	kind, err := r.Resolve(dict["FunctionType"])
	if err != nil {
		return nil, err
	}
	if kind == Integer(0) || kind == Integer(2) {
		tint, err := r.readTintFunction(ctx, v, channels)
		if err != nil {
			return nil, err
		}
		f := &gradientFunction{bytes: 256 + int64(len(tint.samples)), value: func(x float64) (values [4]float64) {
			tint.colorInto(x, values[:channels])
			return
		}}
		if tint.domain[0] == tint.domain[1] {
			values := f.value(tint.domain[0])
			if !finiteFloats(values[:channels]) {
				return f, nil
			}
			return constantGradientFunction(values), nil
		}
		if tint.sampled && (tint.order != 3 || tint.size < 4) {
			if budget := min(maxGradientLinearStops, state.remainingStops()); budget > 0 {
				stops := sampledGradientStops(ctx, tint, budget)
				if state.reserveStops(len(stops)) {
					f.bytes += int64(len(stops)) * 64
					f.linear = func(interval [2]float64) []GradientStop { return gradientDomain(stops, tint.domain, interval) }
				}
			}
		} else if !tint.sampled && (tint.exponent == 0 || tint.exponent == 1) && state.remainingStops() > 0 {
			if tint.exponent == 1 {
				for c := 0; c < channels; c++ {
					if math.IsInf(tint.values[2*c+1]-tint.values[2*c], 0) {
						return f, nil
					}
				}
			}
			stops := []GradientStop{{Position: 0}, {Position: 1}}
			for i, x := range tint.domain {
				for c := 0; c < channels; c++ {
					v := functionValue(math.Pow(x, tint.exponent), tint.values[2*c], tint.values[2*c+1])
					if !finiteFloat(v) {
						return f, nil
					}
					stops[i].Values[c] = v
				}
			}
			stops = clipGradientValues(stops, tint.outputRange)
			if state.reserveStops(len(stops)) {
				f.bytes += int64(len(stops)) * 64
				f.linear = func(interval [2]float64) []GradientStop { return gradientDomain(stops, tint.domain, interval) }
			}
		}
		return f, nil
	}
	domain, err := r.numberArray(dict["Domain"], 2)
	if err != nil || !finiteFloats(domain) || domain[0] > domain[1] {
		return nil, fmt.Errorf("invalid gradient function domain")
	}
	rangeValue, err := r.Resolve(dict["Range"])
	if err != nil {
		return nil, err
	}
	var limits []float64
	if rangeValue != nil || kind == Integer(4) {
		limits, err = r.numberArray(rangeValue, 2*channels)
		if err != nil || !finiteFloats(limits) {
			return nil, fmt.Errorf("invalid gradient function range")
		}
		for i := 0; i < len(limits); i += 2 {
			if limits[i] > limits[i+1] {
				return nil, fmt.Errorf("invalid gradient function range")
			}
		}
	}
	if kind == Integer(4) {
		stream, ok := v.(*Stream)
		if !ok {
			return nil, fmt.Errorf("missing calculator function stream")
		}
		data, err := r.DecodeStreamContext(ctx, stream)
		if err != nil {
			return nil, err
		}
		if state.limit > 0 && int64(len(data)) > state.limit-state.bytes {
			return nil, fmt.Errorf("%w: gradient function memory limit exceeded", ErrStreamLimitExceeded)
		}
		program, err := newCalculatorFunction(data, r.warning)
		if err != nil {
			return nil, err
		}
		progBytes := calculatorProgramBytes(program)
		if err := state.reserveBytes(max(int64(len(data)), progBytes)); err != nil {
			return nil, err
		}
		if domain[0] == domain[1] {
			var values [4]float64
			if err := program.evaluate(domain[:1], values[:channels]); err != nil {
				return nil, err
			}
			return constantGradientFunction(clipGradientValue(values, limits)), nil
		}
		expressions, err := affineCalculator(data, 1, channels)
		if err != nil {
			return &gradientFunction{bytes: 256 + progBytes, calculate: func(x float64) (values [4]float64, err error) {
				x = math.Max(domain[0], math.Min(domain[1], x))
				err = program.evaluate([]float64{x}, values[:channels])
				if err != nil {
					return values, err
				}
				return clipGradientValue(values, limits), nil
			}}, nil
		}
		var output [4]float64
		if err := program.evaluate(domain[:1], output[:channels]); err != nil {
			return nil, err
		}
		stops := []GradientStop{{Position: 0}, {Position: 1}}
		for i, x := range domain {
			for c, expression := range expressions {
				stops[i].Values[c] = expression[0] + x*expression[1]
				if math.IsNaN(stops[i].Values[c]) || math.IsInf(stops[i].Values[c], 0) {
					return nil, fmt.Errorf("invalid gradient function result")
				}
			}
		}
		stops = clipGradientValues(stops, limits)
		if !state.reserveStops(len(stops)) {
			return &gradientFunction{bytes: 256 + progBytes, calculate: func(x float64) (values [4]float64, err error) {
				x = math.Max(domain[0], math.Min(domain[1], x))
				err = program.evaluate([]float64{x}, values[:channels])
				if err != nil {
					return values, err
				}
				return clipGradientValue(values, limits), nil
			}}, nil
		}
		return &gradientFunction{
			bytes:  256 + int64(len(stops))*64,
			value:  func(x float64) [4]float64 { return gradientValue(stops, functionPosition(x, domain[0], domain[1])) },
			linear: func(interval [2]float64) []GradientStop { return gradientDomain(stops, domain, interval) },
		}, nil
	}
	if kind != Integer(3) {
		return nil, &UnsupportedError{Feature: "gradient function type"}
	}
	v, err = r.Resolve(dict["Functions"])
	if err != nil {
		return nil, err
	}
	functions, ok := v.(Array)
	if !ok || len(functions) == 0 {
		return nil, fmt.Errorf("invalid stitching functions")
	}
	if domain[0] == domain[1] && len(functions) != 1 {
		return nil, fmt.Errorf("invalid stitching function domain")
	}
	bounds, err := r.numberArray(dict["Bounds"], len(functions)-1)
	if err != nil || !finiteFloats(bounds) {
		return nil, fmt.Errorf("invalid gradient stitching bounds")
	}
	encode, err := r.numberArray(dict["Encode"], len(functions)*2)
	if err != nil || !finiteFloats(encode) {
		return nil, fmt.Errorf("invalid gradient stitching encode")
	}
	points := append(append([]float64{domain[0]}, bounds...), domain[1])
	parts := make([]*gradientFunction, len(functions))
	seen := make(map[*gradientFunction]bool, len(functions))
	size := int64(256) + int64(len(functions))*24
	linear := true
	for i, object := range functions {
		if points[i] > points[i+1] {
			return nil, fmt.Errorf("invalid gradient stitching bounds")
		}
		parts[i], err = r.readGradientFunctionState(ctx, object, channels, depth+1, state)
		if err != nil {
			return nil, err
		}
		if !seen[parts[i]] {
			seen[parts[i]] = true
			size += parts[i].bytes
		}
		linear = linear && (points[i] == points[i+1] && i < len(functions)-1 || parts[i].linear != nil)
	}
	f := &gradientFunction{bytes: size, calculate: func(x float64) (values [4]float64, err error) {
		x = math.Max(domain[0], math.Min(domain[1], x))
		for i, part := range parts {
			if x < points[i+1] || i == len(parts)-1 {
				t := functionValue(functionPosition(x, points[i], points[i+1]), encode[2*i], encode[2*i+1])
				values, err = part.evaluate(t)
				if err != nil {
					return values, err
				}
				break
			}
		}
		return clipGradientValue(values, limits), nil
	}}
	if domain[0] == domain[1] {
		values, err := f.evaluate(domain[0])
		if err != nil {
			return nil, err
		}
		return constantGradientFunction(values), nil
	}
	budget := min(maxGradientLinearStops, state.remainingStops())
	if linear && budget > 0 {
		var stops []GradientStop
		for i, part := range parts {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if points[i] == points[i+1] {
				if i == len(parts)-1 {
					partStops := part.linear([2]float64{encode[2*i], encode[2*i]})
					if len(partStops) == 0 || len(partStops) > budget-len(stops) {
						stops = nil
						break
					}
					for _, stop := range partStops {
						stop.Position = 1
						stops = append(stops, stop)
					}
				}
				continue
			}
			partStops := part.linear([2]float64{encode[2*i], encode[2*i+1]})
			if len(partStops) == 0 || len(partStops) > budget-len(stops) {
				stops = nil
				break
			}
			if i < len(parts)-1 {
				for len(partStops) >= 2 && partStops[len(partStops)-1].Position == 1 && partStops[len(partStops)-2].Position == 1 {
					partStops = partStops[:len(partStops)-1]
				}
			}
			for _, stop := range partStops {
				position := gradientPosition(points[i], points[i+1], stop.Position)
				stop.Position = functionPosition(position, domain[0], domain[1])
				stops = append(stops, stop)
			}
		}
		if len(stops) > 0 {
			stops = clipGradientValues(stops, limits)
			if len(stops) <= budget && state.reserveStops(len(stops)) {
				f.bytes += int64(len(stops)) * 64
				f.linear = func(interval [2]float64) []GradientStop { return gradientDomain(stops, domain, interval) }
			}
		}
	}
	return f, nil
}

// Walk 在页面坐标范围内遍历背景和着色，不应用外层对象的几何或透明度
// 入参: ctx 取消上下文, bounds 求值范围, visitor 组及路径访问器
// 返回: error 参数、访问或取消错误
func (p *ShadingPattern) Walk(ctx context.Context, bounds Rectangle, visitor Visitor) error {
	if ctx == nil || p == nil || p.Paint.Shading != nil {
		return fmt.Errorf("invalid shading pattern evaluation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, value := range [4]float64{bounds.XMin, bounds.YMin, bounds.XMax, bounds.YMax} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("invalid shading pattern bounds")
		}
	}
	if bounds.XMax <= bounds.XMin || bounds.YMax <= bounds.YMin {
		return fmt.Errorf("invalid shading pattern bounds")
	}
	if visitor.Group == nil {
		return &UnsupportedError{Feature: "shading pattern group visitor missing"}
	}
	paint, clip, background, err := p.source()
	if err != nil {
		return err
	}
	style := p.Style
	if clip != nil {
		style.Clips = append(append([]Path(nil), style.Clips...), *clip)
	}
	paint.Alpha = style.Fill.Alpha
	path := shadingRectangle(bounds, Identity())
	return visitor.Group(GroupMark{Alpha: 1, Knockout: true, BlendMode: "Normal"}, func(v Visitor) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if v.Path == nil {
			return fmt.Errorf("shading pattern path visitor missing")
		}
		if background != nil {
			bg := *background
			bg.Alpha = style.Fill.Alpha
			initial := style
			initial.Fill = bg
			if err := v.Path(PathMark{Path: path, Style: initial, Fill: true}); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		shading := style
		shading.Fill = paint
		if err := v.Path(PathMark{Path: path, Style: shading, Fill: true}); err != nil {
			return err
		}
		return ctx.Err()
	})
}

// source 分离渐变的背景及边界，不修改共享的源画刷
// 返回: Paint 原始着色, *Path 独立边界, *Paint 背景, error 无效画刷
func (p *ShadingPattern) source() (Paint, *Path, *Paint, error) {
	paint := p.Paint
	var background *[4]float64
	var bounds *Rectangle
	var matrix Matrix
	var space *ColorSpace
	switch {
	case paint.Axial != nil:
		g := *paint.Axial
		background, bounds, matrix, space = g.Background, g.Bounds, g.Matrix, g.Space
		g.Background, g.Bounds = nil, nil
		paint.Axial = &g
	case paint.Radial != nil:
		g := *paint.Radial
		background, bounds, matrix, space = g.Background, g.Bounds, g.Matrix, g.Space
		g.Background, g.Bounds = nil, nil
		paint.Radial = &g
	case paint.Function != nil:
		g := *paint.Function
		background, bounds, matrix, space = g.Background, g.Bounds, g.PatternMatrix, g.Space
		g.Background, g.Bounds = nil, nil
		paint.Function = &g
	case paint.Mesh != nil:
		g := *paint.Mesh
		background, bounds, matrix, space = g.Background, g.Bounds, g.Matrix, g.Space
		g.Background, g.Bounds = nil, nil
		paint.Mesh = &g
	default:
		return Paint{}, nil, nil, fmt.Errorf("invalid shading pattern paint")
	}
	var clip *Path
	if bounds != nil {
		if matrix == (Matrix{}) {
			matrix = Identity()
		}
		path := shadingRectangle(*bounds, matrix)
		if !pathFinite(path) {
			return Paint{}, nil, nil, fmt.Errorf("nonfinite shading pattern bounds")
		}
		clip = &path
	}
	bg := p.Background
	if bg == nil && background != nil {
		bg = &Paint{Space: space, Values: *background, Alpha: 1}
	}
	return paint, clip, bg, nil
}

// shadingPaintBytes 估算着色画刷及其底层函数、专色、色彩配置和图案状态的完整内存占用
// 入参: paint 着色画刷
// 返回: int64 估算字节数
func shadingPaintBytes(paint Paint) int64 {
	return shadingPaintBytesWith(paint, &shadingByteTracker{})
}

// shadingPaintBytesWith 按去重表递归估算着色画刷内存占用
// 入参: paint 着色画刷, seen 节点去重表
// 返回: int64 估算字节数
func shadingPaintBytesWith(paint Paint, seen *shadingByteTracker) int64 {
	size := colorSpaceMemoryBytes(paint.Space, seen) + colorantPaintBytes(paint.Colorant, seen)
	if paint.Process != nil {
		size += colorSpaceMemoryBytes(paint.Process.Space, seen) + int64(len(paint.Process.Channels))*8
	}
	if paint.Shading != nil {
		size += 256 + shadingPaintBytesWith(paint.Shading.Paint, seen) + shadingStyleBytes(paint.Shading.Style, seen) + backgroundPaintBytes(paint.Shading.Background, seen)
		return size
	}
	if m := paint.Mesh; m != nil {
		size += 256
		if len(m.Triangles) > 0 {
			size += int64(len(m.Triangles)) * (144 + int64(len(m.Triangles[0].Colors[0]))*24)
		}
		if len(m.Patches) > 0 {
			size += int64(len(m.Patches)) * (400 + int64(len(m.Patches[0].Colors[0]))*32)
		}
		return size + gradientVectorMemoryBytes(m.function, seen) + tintMemoryBytes(m.tint, seen) + colorSpaceMemoryBytes(m.Space, seen)
	}
	if a := paint.Axial; a != nil {
		return size + 256 + int64(len(a.Stops))*64 + gradientFunctionMemoryBytes(a.function, seen) + colorSpaceMemoryBytes(a.Space, seen)
	}
	if r := paint.Radial; r != nil {
		return size + 256 + int64(len(r.Stops))*64 + gradientFunctionMemoryBytes(r.function, seen) + colorSpaceMemoryBytes(r.Space, seen)
	}
	if f := paint.Function; f != nil {
		return size + 256 + coordinateFunctionBytes(f.function) + tintMemoryBytes(f.tint, seen) + colorSpaceMemoryBytes(f.Space, seen)
	}
	return size + 256
}

// colorantPaintBytes 按指针去重估算专色画刷及其色料空间的内存占用
// 入参: c 专色画刷, seen 节点去重表
// 返回: int64 估算字节数
func colorantPaintBytes(c *ColorantPaint, seen *shadingByteTracker) int64 {
	if c == nil {
		return 0
	}
	size := int64(64) + colorantSpaceBytes(c.Space, seen)
	if len(c.Tints) > len(c.values) {
		size += int64(len(c.Tints)) * 8
	}
	return size
}

// backgroundPaintBytes 按指针去重估算着色背景画刷的空间、色料与过程通道内存占用
// 入参: bg 背景画刷, seen 节点去重表
// 返回: int64 估算字节数
func backgroundPaintBytes(bg *Paint, seen *shadingByteTracker) int64 {
	if bg == nil {
		return 0
	}
	size := int64(128) + colorSpaceMemoryBytes(bg.Space, seen) + colorantPaintBytes(bg.Colorant, seen)
	if bg.Process != nil {
		size += colorSpaceMemoryBytes(bg.Process.Space, seen) + int64(len(bg.Process.Channels))*8
	}
	return size
}

// shadingStyleBytes 估算着色图案状态持有的网屏、传递函数、软蒙版及颜色转换内存
// 入参: style 图案图形状态, seen 节点去重表
// 返回: int64 估算字节数
func shadingStyleBytes(style Style, seen *shadingByteTracker) int64 {
	var size int64
	if style.Halftone != nil {
		size += halftoneTreeBytes(style.Halftone, seen)
	}
	if style.Transfer != nil {
		size += 64
		for _, fn := range style.Transfer.functions {
			if fn != nil {
				size += gradientFunctionMemoryBytes(fn.function, seen)
			}
		}
	}
	if style.SoftMask != nil {
		size += 256 + int64(len(style.SoftMask.Backdrop))*8 + colorSpaceMemoryBytes(style.SoftMask.ColorSpace, seen) + gradientFunctionMemoryBytes(style.SoftMask.transfer, seen)
	}
	if style.ColorConversion.BlackGeneration != nil {
		size += gradientFunctionMemoryBytes(style.ColorConversion.BlackGeneration.function, seen)
	}
	if style.ColorConversion.UndercolorRemoval != nil {
		size += gradientFunctionMemoryBytes(style.ColorConversion.UndercolorRemoval.function, seen)
	}
	return size
}

// halftoneTreeBytes 按指针去重递归估算网屏及复合子网屏的完整内存占用
// 入参: h 网屏定义, seen 节点去重表
// 返回: int64 估算字节数
func halftoneTreeBytes(h *Halftone, seen *shadingByteTracker) int64 {
	if h == nil {
		return 0
	}
	if seen.halftones == nil {
		seen.halftones = make(map[*Halftone]bool)
	}
	if seen.halftones[h] {
		return 0
	}
	seen.halftones[h] = true
	return halftoneMemoryBytesSeen(h, seen.halftones)
}

// colorSpaceMemoryBytes 按指针去重估算颜色空间所持ICC配置及其备用空间的内存占用
// 入参: space 颜色空间, seen 节点去重表
// 返回: int64 估算字节数
func colorSpaceMemoryBytes(space *ColorSpace, seen *shadingByteTracker) int64 {
	if space == nil || space.profile == nil {
		return 0
	}
	return iccProfileMemoryBytes(space.profile, seen)
}

// imagePaletteBytes 按指针去重估算索引色调色板及其基础空间和色料定义的内存占用
// 入参: p 索引色调色板, seen 节点去重表
// 返回: int64 估算字节数
func imagePaletteBytes(p *imagePalette, seen *shadingByteTracker) int64 {
	if p == nil {
		return 0
	}
	if seen.palettes == nil {
		seen.palettes = make(map[*imagePalette]bool)
	}
	if seen.palettes[p] {
		return 0
	}
	seen.palettes[p] = true
	size := int64(128) + int64(len(p.values))*32 + int64(len(p.colors))*8 + int64(len(p.tints))*24
	for _, tint := range p.tints {
		size += int64(len(tint)) * 8
	}
	size += colorSpaceMemoryBytes(p.space, seen) + colorantSpaceBytes(p.colorants, seen)
	if p.process != nil {
		size += colorSpaceMemoryBytes(p.process.Space, seen) + int64(len(p.process.Channels))*8
	}
	return size
}

// deviceNMemoryBytes 估算专色空间及其采样表、计算器、嵌套备用与色料定义的内存占用
// 入参: tint 专色空间定义
// 返回: int64 估算字节数
func deviceNMemoryBytes(tint *deviceNSpace) int64 {
	return tintMemoryBytes(tint, &shadingByteTracker{})
}

// separationMemoryBytes 估算分色空间及其备用变换和色料定义的内存占用
// 入参: s 分色空间定义
// 返回: int64 估算字节数
func separationMemoryBytes(s *separationSpace) int64 {
	return separationSpaceBytes(s, &shadingByteTracker{})
}

// gradientFunctionMemoryBytes 按指针去重估算一维渐变函数及其关联色料空间的内存占用
// 入参: f 渐变函数, seen 节点去重表
// 返回: int64 估算字节数
func gradientFunctionMemoryBytes(f *gradientFunction, seen *shadingByteTracker) int64 {
	if f == nil {
		return 0
	}
	if seen.functions == nil {
		seen.functions = make(map[*gradientFunction]bool)
	}
	if seen.functions[f] {
		return 0
	}
	seen.functions[f] = true
	return max(int64(128), f.bytes) + colorantSpaceBytes(f.colorants, seen)
}

// gradientVectorMemoryBytes 按指针去重估算多分量渐变函数的内存占用
// 入参: v 多分量渐变函数, seen 节点去重表
// 返回: int64 估算字节数
func gradientVectorMemoryBytes(v *gradientVector, seen *shadingByteTracker) int64 {
	if v == nil {
		return 0
	}
	if seen.vectors == nil {
		seen.vectors = make(map[*gradientVector]bool)
	}
	if seen.vectors[v] {
		return 0
	}
	seen.vectors[v] = true
	size := max(int64(128), v.bytes)
	if v.scalar != nil {
		if seen.functions == nil {
			seen.functions = make(map[*gradientFunction]bool)
		}
		if !seen.functions[v.scalar] {
			seen.functions[v.scalar] = true
			if v.bytes == 0 {
				size += v.scalar.bytes
			}
			size += colorantSpaceBytes(v.scalar.colorants, seen)
		}
	}
	return size
}

// tintMemoryBytes 按指针去重估算专色空间及其采样表、计算器、嵌套备用与色料定义内存
// 入参: tint 专色空间定义, seen 节点去重表
// 返回: int64 估算字节数
func tintMemoryBytes(tint *deviceNSpace, seen *shadingByteTracker) int64 {
	if tint == nil {
		return 0
	}
	if seen.tints == nil {
		seen.tints = make(map[*deviceNSpace]bool)
	}
	if seen.tints[tint] {
		return 0
	}
	seen.tints[tint] = true
	size := int64(256) + int64(len(tint.input)+len(tint.output))*8 + int64(len(tint.processInputs))*8
	for _, expr := range tint.expressions {
		size += 24 + int64(len(expr))*8
	}
	size += colorSpaceMemoryBytes(tint.alternate, seen) + gradientFunctionMemoryBytes(tint.transform, seen)
	if tint.program != nil {
		if seen.programs == nil {
			seen.programs = make(map[*calculatorFunction]bool)
		}
		if !seen.programs[tint.program] {
			seen.programs[tint.program] = true
			size += calculatorProgramBytes(tint.program)
		}
	}
	if tint.sampled != nil {
		if seen.sampled == nil {
			seen.sampled = make(map[*sampledFunction]bool)
		}
		if !seen.sampled[tint.sampled] {
			seen.sampled[tint.sampled] = true
			size += sampledMemoryBytes(tint.sampled)
		}
	}
	if tint.process != nil {
		size += colorSpaceMemoryBytes(tint.process.Space, seen) + int64(len(tint.process.Channels))*8
	}
	return size + tintAlternateBytes(tint.nested, seen) + colorantSpaceBytes(tint.colorants, seen)
}

// separationSpaceBytes 按指针去重估算分色空间及其备用变换和色料定义内存
// 入参: s 分色空间定义, seen 节点去重表
// 返回: int64 估算字节数
func separationSpaceBytes(s *separationSpace, seen *shadingByteTracker) int64 {
	if s == nil {
		return 0
	}
	if seen.separations == nil {
		seen.separations = make(map[*separationSpace]bool)
	}
	if seen.separations[s] {
		return 0
	}
	seen.separations[s] = true
	return 256 + colorSpaceMemoryBytes(s.space, seen) + iccProfileMemoryBytes(s.icc, seen) + gradientFunctionMemoryBytes(s.transform, seen) + tintAlternateBytes(s.nested, seen) + colorantSpaceBytes(s.colorants, seen)
}

// colorantSpaceBytes 按指针去重估算色料空间及其独立过程色与专色表内存
// 入参: cs 色料空间定义, seen 节点去重表
// 返回: int64 估算字节数
func colorantSpaceBytes(cs *ColorantSpace, seen *shadingByteTracker) int64 {
	if cs == nil {
		return 0
	}
	if seen.colorants == nil {
		seen.colorants = make(map[*ColorantSpace]bool)
	}
	if seen.colorants[cs] {
		return 0
	}
	seen.colorants[cs] = true
	size := int64(128) + int64(len(cs.Names))*16
	if cs.Process != nil {
		size += colorSpaceMemoryBytes(cs.Process.Space, seen)
	}
	size += separationSpaceBytes(cs.separation, seen) + tintMemoryBytes(cs.tint, seen)
	for _, spot := range cs.spots {
		size += separationSpaceBytes(spot, seen)
	}
	return size
}

// tintAlternateBytes 按指针去重估算嵌套备用颜色空间的内存占用
// 入参: alt 嵌套备用空间, seen 节点去重表
// 返回: int64 估算字节数
func tintAlternateBytes(alt *tintAlternate, seen *shadingByteTracker) int64 {
	if alt == nil {
		return 0
	}
	if seen.alternates == nil {
		seen.alternates = make(map[*tintAlternate]bool)
	}
	if seen.alternates[alt] {
		return 0
	}
	seen.alternates[alt] = true
	return 128 + colorSpaceMemoryBytes(alt.space, seen) + separationSpaceBytes(alt.separation, seen) + tintMemoryBytes(alt.deviceN, seen)
}

// shadingPattern 读取定义时的状态，仅解释影响sh的内部参数
// 入参: name 图案资源名
// 返回: Paint 图案画刷, error 状态或着色错误
func (p *pageInterpreter) shadingPattern(name Name) (Paint, error) {
	object, err := p.resource("Pattern", name)
	if err != nil {
		return Paint{}, err
	}
	key := shadingPatternKey{name: name, matrix: p.patternMatrix, blending: p.blendingSpace}
	if ref, ok := object.(Reference); ok {
		key.ref, key.name = ref, ""
	}
	if cache := p.shadingPatterns; cache != nil {
		if cached, ok := cache.byPattern[key]; ok {
			return cached, nil
		}
		if cache.hasLast && cache.lastKey == key {
			return cache.lastPaint, nil
		}
	}
	value, err := p.reader.Resolve(object)
	if err != nil {
		return Paint{}, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return Paint{}, &UnsupportedError{Feature: "shading pattern type"}
	}
	kind, err := p.reader.Resolve(dict["PatternType"])
	if err != nil {
		return Paint{}, err
	}
	if kind != Integer(2) {
		return Paint{}, &UnsupportedError{Feature: "shading pattern type"}
	}
	child := *p
	child.ctx = withGradientParseBudget(child.ctx, child.reader)
	child.resetTransient()
	child.state = p.patternInitialState()
	matrix := p.patternMatrix
	object, err = p.reader.Resolve(dict["Matrix"])
	if err != nil {
		return Paint{}, err
	}
	if object != nil {
		values, err := p.reader.numberArray(object, 6)
		if err != nil {
			return Paint{}, err
		}
		matrix = matrix.Mul(Matrix(values))
	}
	if _, ok := matrix.Inverse(); !ok {
		return Paint{}, fmt.Errorf("singular shading pattern matrix")
	}
	child.state.matrix = matrix
	object, err = p.reader.Resolve(dict["ExtGState"])
	if err != nil {
		return Paint{}, err
	}
	beforeExt := gradientParsedBytes(child.ctx)
	if object != nil {
		state, ok := object.(Dictionary)
		if !ok {
			return Paint{}, fmt.Errorf("invalid shading pattern graphics state")
		}
		parameters := make(Dictionary)
		for key, value := range state {
			switch key {
			case "Type", "RI", "ca", "BM", "SMask", "AIS", "OP", "op", "OPM", "TR", "TR2", "BG", "BG2", "UCR", "UCR2", "HT", "HTO", "UseBlackPtComp", "SM", "AAPL:AA":
				parameters[key] = value
			}
		}
		if err := child.applyExtState(parameters); err != nil {
			return Paint{}, err
		}
	}
	extBytes := gradientParsedBytes(child.ctx) - beforeExt
	shading, err := p.reader.Resolve(dict["Shading"])
	if err != nil {
		return Paint{}, err
	}
	budget := int64(formCacheLimit)
	if maxBytes, _ := effectiveStreamLimits(p.reader, nil); maxBytes > 0 && maxBytes < budget {
		budget = maxBytes
	}
	var paint Paint
	streamHit, streamBudgeted := false, false
	var paintParsed int64
	if stream, isStream := shading.(*Stream); isStream {
		sKey := shadingStreamKey{stream: stream, matrix: matrix, intent: child.state.style.RenderingIntent, blending: child.blendingSpace}
		if cache := p.shadingPatterns; cache != nil {
			if cached, hit := cache.byStream[sKey]; hit {
				paint, streamHit, streamBudgeted = cached, true, true
			} else if cache.hasMesh && cache.lastStream == sKey {
				paint, streamHit = cache.lastMesh, true
			}
		}
		if !streamHit {
			beforePaint := gradientParsedBytes(child.ctx)
			paint, err = child.shadingPatternPaint(shading, matrix)
			if err != nil {
				return Paint{}, err
			}
			paintParsed = gradientParsedBytes(child.ctx) - beforePaint
			if !paint.None {
				if p.shadingPatterns == nil {
					p.shadingPatterns = &shadingPatternCache{}
				}
				cost := max(shadingPaintBytes(paint), paintParsed)
				if len(p.shadingPatterns.byStream) < 1024 && cost <= budget-p.shadingPatterns.bytes {
					if p.shadingPatterns.byStream == nil {
						p.shadingPatterns.byStream = make(map[shadingStreamKey]Paint)
					}
					p.shadingPatterns.byStream[sKey] = paint
					p.shadingPatterns.bytes += cost
					streamBudgeted = true
				} else {
					p.shadingPatterns.lastStream, p.shadingPatterns.lastMesh, p.shadingPatterns.hasMesh = sKey, paint, true
				}
			}
		}
	} else {
		beforePaint := gradientParsedBytes(child.ctx)
		paint, err = child.shadingPatternPaint(shading, matrix)
		if err != nil {
			return Paint{}, err
		}
		paintParsed = gradientParsedBytes(child.ctx) - beforePaint
	}
	if paint.None {
		return paint, nil
	}
	var bgParsed int64
	result := paint
	if object != nil {
		definition, ok := shading.(Dictionary)
		if stream, isStream := shading.(*Stream); isStream {
			definition, ok = stream.Dictionary, true
		}
		if !ok {
			return Paint{}, fmt.Errorf("invalid shading pattern definition")
		}
		var background *Paint
		value, err = p.reader.Resolve(definition["Background"])
		if err != nil {
			return Paint{}, err
		}
		if value != nil {
			beforeBg := gradientParsedBytes(child.ctx)
			space, err := child.shadingColorSpace(definition["ColorSpace"])
			if err != nil {
				return Paint{}, err
			}
			base, err := child.reader.readPatternColorSpaceContext(child.ctx, space, true)
			if err != nil {
				return Paint{}, err
			}
			values, err := child.reader.numberArray(value, base.components)
			if err != nil {
				return Paint{}, err
			}
			color, err := base.convert(values, child.state.style.RenderingIntent)
			if err != nil {
				return Paint{}, err
			}
			bgParsed = gradientParsedBytes(child.ctx) - beforeBg
			background = &color
		}
		result = Paint{Alpha: 1, Shading: &ShadingPattern{Paint: paint, Style: child.state.style, Background: background}}
	}
	if p.shadingPatterns == nil {
		p.shadingPatterns = &shadingPatternCache{}
	}
	cost := int64(256)
	if !streamBudgeted {
		cost = max(shadingPaintBytes(result), extBytes+paintParsed+bgParsed)
	} else if result.Shading != nil {
		seen := &shadingByteTracker{}
		cost += max(shadingStyleBytes(result.Shading.Style, seen), extBytes) + max(backgroundPaintBytes(result.Shading.Background, seen), bgParsed)
	}
	if len(p.shadingPatterns.byPattern) < 1024 && cost <= budget-p.shadingPatterns.bytes {
		if p.shadingPatterns.byPattern == nil {
			p.shadingPatterns.byPattern = make(map[shadingPatternKey]Paint)
		}
		p.shadingPatterns.byPattern[key] = result
		p.shadingPatterns.bytes += cost
	} else {
		p.shadingPatterns.lastKey, p.shadingPatterns.lastPaint, p.shadingPatterns.hasLast = key, result, true
	}
	return result, nil
}

// gradientRatio 缩放参数，避免中间乘除溢出，超出有限范围时保留端点方向
// 入参: value 参数, numerator 分子尺度, denominator 非零分母尺度
// 返回: float64 有限参数，非法参数仍返回NaN
func gradientRatio(value, numerator, denominator float64) float64 {
	if numerator == denominator {
		return gradientFinite(value)
	}
	product := value * numerator
	if product == 0 && value == 0 {
		return value
	}
	if product != 0 && !math.IsInf(product, 0) {
		if result := product / denominator; result != 0 && !math.IsInf(result, 0) {
			return result
		}
	}
	v, ve := math.Frexp(value)
	n, ne := math.Frexp(numerator)
	d, de := math.Frexp(denominator)
	return gradientFinite(math.Ldexp(v*n/d, ve+ne-de))
}

// gradientFinite 保留参数符号，确保延伸颜色可以按有限端点求值
// 入参: value 参数
// 返回: float64 参数，溢出时取同方向的最大有限值
func gradientFinite(value float64) float64 {
	if math.IsInf(value, 0) {
		return math.Copysign(math.MaxFloat64, value)
	}
	return value
}

// gradientCoordinate 缩放坐标差，跨有限端点溢出时先缩放端点
// 入参: value 坐标, origin 原点, scale 非零尺度
// 返回: float64 缩放后的坐标差
func gradientCoordinate(value, origin, scale float64) float64 {
	difference := value - origin
	if math.IsInf(difference, 0) {
		return value/scale - origin/scale
	}
	return difference / scale
}

// PreparePosition 准备轴向参数求值，不近似颜色函数或应用BBox
// 返回: GradientPosition 只读几何, error 非有限坐标
func (g *AxialGradient) PreparePosition() (GradientPosition, error) {
	if g == nil {
		return GradientPosition{}, fmt.Errorf("invalid axial gradient geometry")
	}
	p := GradientPosition{start: g.Start, dx: g.End.X - g.Start.X, dy: g.End.Y - g.Start.Y, extend: g.Extend, inverse: Identity()}
	for _, value := range [4]float64{g.Start.X, g.Start.Y, g.End.X, g.End.Y} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return GradientPosition{}, fmt.Errorf("invalid axial gradient coordinates")
		}
	}
	p.scale = math.Max(math.Abs(p.dx), math.Abs(p.dy))
	if math.IsInf(p.scale, 0) {
		p.scale = math.Max(math.Max(math.Abs(g.Start.X), math.Abs(g.Start.Y)), math.Max(math.Abs(g.End.X), math.Abs(g.End.Y)))
		p.dx, p.dy = g.End.X/p.scale-g.Start.X/p.scale, g.End.Y/p.scale-g.Start.Y/p.scale
	} else if p.scale != 0 {
		p.dx, p.dy = p.dx/p.scale, p.dy/p.scale
	}
	return p, nil
}

// PreparePosition 准备双圆参数求值，复用页面到渐变坐标的逆矩阵
// 返回: GradientPosition 只读几何, error 非法半径或矩阵
func (g *RadialGradient) PreparePosition() (GradientPosition, error) {
	if g == nil {
		return GradientPosition{}, fmt.Errorf("invalid radial gradient geometry")
	}
	p := GradientPosition{start: g.Start, dx: g.End.X - g.Start.X, dy: g.End.Y - g.Start.Y, dr: g.EndRadius - g.StartRadius, radius: g.StartRadius, extend: g.Extend, radial: true, inverse: Identity()}
	for _, value := range [6]float64{g.Start.X, g.Start.Y, g.End.X, g.End.Y, g.StartRadius, g.EndRadius} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return GradientPosition{}, fmt.Errorf("invalid radial gradient coordinates")
		}
	}
	if g.StartRadius < 0 || g.EndRadius < 0 {
		return GradientPosition{}, fmt.Errorf("invalid radial gradient radius")
	}
	if g.Matrix != (Matrix{}) {
		var ok bool
		p.inverse, ok = g.Matrix.Inverse()
		if !ok {
			return GradientPosition{}, fmt.Errorf("singular radial gradient matrix")
		}
	}
	p.scale = math.Max(math.Max(math.Abs(p.dx), math.Abs(p.dy)), math.Max(g.StartRadius, g.EndRadius))
	if math.IsInf(p.scale, 0) {
		p.scale = math.Max(math.Max(math.Abs(g.Start.X), math.Abs(g.Start.Y)), math.Max(math.Abs(g.End.X), math.Abs(g.End.Y)))
		p.dx, p.dy = g.End.X/p.scale-g.Start.X/p.scale, g.End.Y/p.scale-g.Start.Y/p.scale
	} else if p.scale != 0 {
		p.dx, p.dy = p.dx/p.scale, p.dy/p.scale
	}
	if p.scale != 0 {
		p.dr, p.radius = p.dr/p.scale, p.radius/p.scale
	}
	return p, nil
}

// PositionAt 按页面点求参数，双圆多解取半径非负且符合Extend的最大参数
// 入参: point 页面坐标
// 返回: float64 归一化参数, bool 是否处于着色范围
func (g GradientPosition) PositionAt(point Point) (float64, bool) {
	point = g.inverse.Apply(point)
	if g.scale == 0 || math.IsNaN(point.X) || math.IsNaN(point.Y) || math.IsInf(point.X, 0) || math.IsInf(point.Y, 0) {
		return 0, false
	}
	px, py := gradientCoordinate(point.X, g.start.X, g.scale), gradientCoordinate(point.Y, g.start.Y, g.scale)
	if !g.radial {
		var t float64
		if g.dy == 0 {
			t = px / g.dx
		} else if g.dx == 0 {
			t = py / g.dy
		} else {
			t = (px*g.dx + py*g.dy) / (g.dx*g.dx + g.dy*g.dy)
			if math.IsNaN(t) || math.IsInf(t, 0) {
				scale := math.Max(math.Max(math.Abs(point.X), math.Abs(point.Y)), math.Max(math.Abs(g.start.X), math.Abs(g.start.Y)))
				px, py = gradientCoordinate(point.X, g.start.X, scale), gradientCoordinate(point.Y, g.start.Y, scale)
				t = gradientRatio((px*g.dx+py*g.dy)/(g.dx*g.dx+g.dy*g.dy), scale, g.scale)
			}
		}
		t = gradientFinite(t)
		return t, g.accept(t)
	}
	scale := math.Max(1, math.Max(math.Abs(px), math.Abs(py)))
	numerator, denominator := scale, 1.0
	if math.IsInf(scale, 0) {
		scale = math.Max(math.Max(math.Abs(point.X), math.Abs(point.Y)), math.Max(math.Abs(g.start.X), math.Abs(g.start.Y)))
		px, py = gradientCoordinate(point.X, g.start.X, scale), gradientCoordinate(point.Y, g.start.Y, scale)
		numerator, denominator = scale, g.scale
	} else {
		px, py = px/scale, py/scale
	}
	radius := gradientRatio(g.radius, denominator, numerator)
	if g.dx == 0 && g.dy == 0 && g.dr != 0 {
		t := gradientRatio((math.Hypot(px, py)-radius)/g.dr, numerator, denominator)
		return t, g.accept(t)
	}
	dx, dy, dr := g.dx, g.dy, g.dr
	a, b, c := dx*dx+dy*dy-dr*dr, -2*(px*dx+py*dy+radius*dr), px*px+py*py-radius*radius
	roots := [2]float64{math.NaN(), math.NaN()}
	if a == 0 {
		if b != 0 {
			roots[0] = -c / b
		} else if c == 0 {
			t := 1.0
			if g.extend[1] && dr < 0 {
				t = math.Max(1, gradientFinite(-g.radius/dr))
			}
			return t, g.accept(t)
		}
	} else if discriminant := b*b - 4*a*c; discriminant >= 0 {
		q := -.5 * (b + math.Copysign(math.Sqrt(discriminant), b))
		if q == 0 {
			roots[0] = -b / (2 * a)
		} else {
			roots[0], roots[1] = q/a, c/q
		}
	}
	t := math.Inf(-1)
	for _, root := range roots {
		parameter := gradientRatio(root, numerator, denominator)
		if g.accept(parameter) && radius+root*dr >= 0 && parameter > t {
			t = parameter
		}
	}
	return t, g.accept(t)
}

// accept 检查有限参数及两端延伸，不裁切有效参数
// 入参: position 归一化参数
// 返回: bool 是否可着色
func (g GradientPosition) accept(position float64) bool {
	return !math.IsNaN(position) && !math.IsInf(position, 0) && (position >= 0 || g.extend[0]) && (position <= 1 || g.extend[1])
}

// projectedTintStops 单遍提取全部输出分量的精确断点，超限或非有限时返回nil退回按需求值
// 入参: ctx 取消上下文, f 着色函数, limit 跨通道总断点预算
// 返回: [][]GradientStop 各分量线性分段, int 累计断点数, error 取消错误
func projectedTintStops(ctx context.Context, f *tintFunction, limit int) ([][]GradientStop, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	var positions []float64
	if f.sampled {
		positions = sampledGradientPositions(ctx, f, min(maxGradientLinearStops, limit/f.channels))
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		if len(positions) == 0 {
			return nil, 0, nil
		}
	} else {
		if f.exponent == 1 {
			for c := 0; c < f.channels; c++ {
				if math.IsInf(f.values[2*c+1]-f.values[2*c], 0) {
					return nil, 0, nil
				}
			}
		}
		positions = []float64{f.domain[0], f.domain[1]}
	}
	if len(positions) > limit/f.channels {
		return nil, 0, nil
	}
	raw := *f
	raw.values = slices.Clone(f.values)
	raw.outputRange = nil
	if f.sampled {
		for c := 0; c < f.channels; c++ {
			raw.values[2*c], raw.values[2*c+1] = math.Inf(-1), math.Inf(1)
		}
	}
	backing := make([]GradientStop, len(positions)*f.channels)
	all := make([][]GradientStop, f.channels)
	for c := range all {
		all[c] = backing[c*len(positions) : (c+1)*len(positions)]
	}
	values := make([]float64, f.channels)
	for i, x := range positions {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		pos := functionPosition(x, f.domain[0], f.domain[1])
		if !finiteFloat(pos) || i > 0 && pos <= all[0][i-1].Position {
			return nil, 0, nil
		}
		raw.colorInto(x, values)
		for c := 0; c < f.channels; c++ {
			if !finiteFloat(values[c]) {
				return nil, 0, nil
			}
			all[c][i] = GradientStop{Position: pos, Values: [4]float64{values[c]}}
		}
	}
	limits := f.outputRange
	if f.sampled {
		limits = f.values
	}
	total := 0
	for c := range all {
		if c&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		if limits != nil {
			all[c] = clipGradientValues(all[c], limits[2*c:2*c+2])
		}
		if len(all[c]) == 0 || len(all[c]) > limit-total {
			return nil, 0, nil
		}
		total += len(all[c])
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	return all, total, nil
}

// readGradientVectorContext 在取消上下文内解析多分量采样、指数、拼接及计算器函数
// 入参: ctx 取消上下文, object 函数对象, channels 输出数量, depth 嵌套深度
// 返回: *gradientVector 分量函数, error 格式、预算、求值或取消错误
func (r *Reader) readGradientVectorContext(ctx context.Context, object Object, channels, depth int) (*gradientVector, error) {
	return r.readGradientVectorState(ctx, object, channels, depth, gradientStateFromContext(ctx, r))
}

// readGradientVectorState 携带节点预算与间接引用记忆表解析多分量渐变函数
// 入参: ctx 取消上下文, object 函数对象, channels 输出数量, depth 嵌套深度, state 解析状态
// 返回: *gradientVector 分量函数, error 格式、预算、求值或取消错误
func (r *Reader) readGradientVectorState(ctx context.Context, object Object, channels, depth int, state *gradientParseState) (*gradientVector, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if channels < 1 || depth >= 32 {
		return nil, fmt.Errorf("invalid gradient vector dimensions or recursion")
	}
	if ctx.Value(gradientParseStateKey{}) != state {
		ctx = context.WithValue(ctx, gradientParseStateKey{}, state)
	}
	if channels <= 4 {
		function, err := r.readGradientFunctionState(ctx, object, channels, depth, state)
		if err != nil {
			return nil, err
		}
		return &gradientVector{scalar: function, parts: make([]*gradientFunction, channels), bytes: 128 + function.bytes, calculate: func(x float64, out []float64) error {
			values, err := function.evaluate(x)
			copy(out, values[:channels])
			return err
		}}, nil
	}
	state.nodes++
	if state.nodes > maxGradientFunctionNodes {
		return nil, fmt.Errorf("gradient function complexity limit exceeded")
	}
	ref, isRef := object.(Reference)
	key := gradientFunctionKey{ref: ref, channels: channels}
	if isRef && state.vectors != nil {
		if cached := state.vectors[key]; cached != nil {
			return cached, nil
		}
	}
	f, err := r.readGradientVectorNode(ctx, object, channels, depth, state)
	if err != nil {
		return nil, err
	}
	if isRef {
		if state.vectors == nil {
			state.vectors = make(map[gradientFunctionKey]*gradientVector)
		}
		state.vectors[key] = f
	}
	return f, nil
}

// readGradientVectorNode 解析单个高通道渐变函数节点并在拼接展开超限时退回按需求值
// 入参: ctx 取消上下文, object 函数对象, channels 输出数量, depth 嵌套深度, state 解析状态
// 返回: *gradientVector 分量函数, error 格式、预算、求值或取消错误
func (r *Reader) readGradientVectorNode(ctx context.Context, object Object, channels, depth int, state *gradientParseState) (*gradientVector, error) {
	value, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	f := &gradientVector{parts: make([]*gradientFunction, channels)}
	if array, ok := value.(Array); ok {
		if len(array) != channels {
			return nil, fmt.Errorf("invalid gradient function count")
		}
		seen := make(map[*gradientFunction]bool, channels)
		size := int64(256) + int64(channels)*8
		for c, item := range array {
			f.parts[c], err = r.readGradientFunctionState(ctx, item, 1, depth+1, state)
			if err != nil {
				return nil, err
			}
			if !seen[f.parts[c]] {
				seen[f.parts[c]] = true
				size += f.parts[c].bytes
			}
		}
		f.bytes = size
		f.calculate = func(x float64, out []float64) error {
			for c, part := range f.parts {
				v, err := part.evaluate(x)
				if err != nil {
					return err
				}
				out[c] = v[0]
			}
			return nil
		}
		return f, nil
	}
	dict, ok := value.(Dictionary)
	stream, streamOK := value.(*Stream)
	if streamOK && stream != nil {
		dict, ok = stream.Dictionary, true
	}
	if !ok {
		return nil, fmt.Errorf("invalid gradient function")
	}
	kind, err := r.Resolve(dict["FunctionType"])
	if err != nil {
		return nil, err
	}
	domain, err := r.numberArray(dict["Domain"], 2)
	if err != nil || !finiteFloats(domain) || domain[0] > domain[1] {
		return nil, fmt.Errorf("invalid gradient function domain")
	}
	rangeValue, err := r.Resolve(dict["Range"])
	if err != nil {
		return nil, err
	}
	var limits []float64
	if rangeValue != nil || kind == Integer(0) || kind == Integer(4) {
		limits, err = r.numberArray(rangeValue, 2*channels)
		if err != nil || !finiteFloats(limits) {
			return nil, fmt.Errorf("invalid gradient function range")
		}
		for c := 0; c < channels; c++ {
			if limits[2*c] > limits[2*c+1] {
				return nil, fmt.Errorf("invalid gradient function range")
			}
		}
	}
	for c := range f.parts {
		f.parts[c] = &gradientFunction{}
	}
	budget := min(maxGradientVectorTotalStops, state.remainingStops())
	var evaluate func(float64, []float64) error
	switch kind {
	case Integer(0), Integer(2):
		tint, err := r.readTintFunction(ctx, value, channels)
		if err != nil {
			return nil, err
		}
		f.bytes = 256 + int64(len(tint.samples)) + int64(channels)*64
		evaluate = func(x float64, out []float64) error { tint.colorInto(x, out); return nil }
		if domain[0] < domain[1] && budget > 0 && (tint.sampled && (tint.order != 3 || tint.size < 4) || !tint.sampled && (tint.exponent == 0 || tint.exponent == 1)) {
			allStops, total, err := projectedTintStops(ctx, tint, budget)
			if err != nil {
				return nil, err
			}
			if len(allStops) == channels && state.reserveStops(total) {
				f.bytes += int64(total) * 64
				for c, stops := range allStops {
					f.parts[c].linear = func(interval [2]float64) []GradientStop { return gradientDomain(stops, domain, interval) }
				}
			}
		}
	case Integer(4):
		if !streamOK {
			return nil, fmt.Errorf("missing calculator function stream")
		}
		data, err := r.DecodeStreamContext(ctx, stream)
		if err != nil {
			return nil, err
		}
		if state.limit > 0 && int64(len(data)) > state.limit-state.bytes {
			return nil, fmt.Errorf("%w: gradient function memory limit exceeded", ErrStreamLimitExceeded)
		}
		program, err := newCalculatorFunction(data, r.warning)
		if err != nil {
			return nil, err
		}
		progBytes := calculatorProgramBytes(program)
		if err := state.reserveBytes(max(int64(len(data)), progBytes)); err != nil {
			return nil, err
		}
		f.bytes = 256 + progBytes + int64(channels)*64
		evaluate = func(x float64, out []float64) error { return program.evaluate([]float64{x}, out) }
		if expressions, err := affineCalculator(data, 1, channels); err == nil {
			output := make([]float64, channels)
			if err := program.evaluate(domain[:1], output); err != nil {
				return nil, err
			}
			exceeded := domain[0] == domain[1] || budget <= 0 || channels > budget/2
			var allStops [][]GradientStop
			if !exceeded {
				allStops = make([][]GradientStop, channels)
			}
			total := 0
			for c, expression := range expressions {
				if c&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				stops := []GradientStop{{Position: 0, Values: [4]float64{expression[0] + expression[1]*domain[0]}}, {Position: 1, Values: [4]float64{expression[0] + expression[1]*domain[1]}}}
				for _, stop := range stops {
					if !finiteFloat(stop.Values[0]) {
						return nil, fmt.Errorf("invalid gradient function result")
					}
				}
				if exceeded {
					continue
				}
				stops = clipGradientValues(stops, limits[2*c:2*c+2])
				if len(stops) == 0 || len(stops) > budget-total {
					exceeded = true
					allStops = nil
					continue
				}
				allStops[c] = stops
				total += len(stops)
			}
			if !exceeded && state.reserveStops(total) {
				f.bytes += int64(total) * 64
				for c, stops := range allStops {
					f.parts[c].linear = func(interval [2]float64) []GradientStop { return gradientDomain(stops, domain, interval) }
				}
			}
		}
	case Integer(3):
		value, err = r.Resolve(dict["Functions"])
		if err != nil {
			return nil, err
		}
		functions, ok := value.(Array)
		if !ok || len(functions) == 0 {
			return nil, fmt.Errorf("invalid stitching functions")
		}
		if domain[0] == domain[1] && len(functions) != 1 {
			return nil, fmt.Errorf("invalid stitching function domain")
		}
		bounds, err := r.numberArray(dict["Bounds"], len(functions)-1)
		if err != nil || !finiteFloats(bounds) {
			return nil, fmt.Errorf("invalid gradient stitching bounds")
		}
		encode, err := r.numberArray(dict["Encode"], 2*len(functions))
		if err != nil || !finiteFloats(encode) {
			return nil, fmt.Errorf("invalid gradient stitching encode")
		}
		points := append(append([]float64{domain[0]}, bounds...), domain[1])
		parts := make([]*gradientVector, len(functions))
		seen := make(map[*gradientVector]bool, len(functions))
		f.bytes = 256 + int64(len(functions))*24 + int64(channels)*64
		for i, item := range functions {
			if points[i] > points[i+1] {
				return nil, fmt.Errorf("invalid gradient stitching bounds")
			}
			parts[i], err = r.readGradientVectorState(ctx, item, channels, depth+1, state)
			if err != nil {
				return nil, err
			}
			if !seen[parts[i]] {
				seen[parts[i]] = true
				f.bytes += parts[i].bytes
			}
		}
		evaluate = func(x float64, out []float64) error {
			clear(out)
			for i, part := range parts {
				if x < points[i+1] || i == len(parts)-1 {
					return part.calculate(functionValue(functionPosition(x, points[i], points[i+1]), encode[2*i], encode[2*i+1]), out)
				}
			}
			return nil
		}
		budget = min(maxGradientVectorTotalStops, state.remainingStops())
		if domain[0] < domain[1] && budget > 0 {
			allStops := make([][]GradientStop, channels)
			total := 0
			exceeded := false
			for c := range f.parts {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				linear := true
				for i, part := range parts {
					linear = linear && (points[i] == points[i+1] && i < len(parts)-1 || part.parts[c].linear != nil)
				}
				if !linear {
					continue
				}
				var stops []GradientStop
				for i, part := range parts {
					if i&255 == 0 {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
					}
					if points[i] == points[i+1] {
						if i == len(parts)-1 {
							partStops := part.parts[c].linear([2]float64{encode[2*i], encode[2*i]})
							if len(partStops) == 0 {
								stops = nil
								break
							}
							if len(partStops) > budget-total-len(stops) {
								stops = nil
								exceeded = true
								break
							}
							for _, stop := range partStops {
								stop.Position = 1
								stops = append(stops, stop)
							}
						}
						continue
					}
					partStops := part.parts[c].linear([2]float64{encode[2*i], encode[2*i+1]})
					if len(partStops) == 0 {
						stops = nil
						break
					}
					if len(partStops) > budget-total-len(stops) {
						stops = nil
						exceeded = true
						break
					}
					for _, stop := range partStops {
						stop.Position = functionPosition(gradientPosition(points[i], points[i+1], stop.Position), domain[0], domain[1])
						stops = append(stops, stop)
					}
				}
				if exceeded {
					allStops = nil
					break
				}
				if len(stops) > 0 && limits != nil {
					stops = clipGradientValues(stops, limits[2*c:2*c+2])
				}
				if len(stops) > budget-total {
					allStops = nil
					exceeded = true
					break
				}
				if len(stops) > 0 {
					allStops[c] = stops
					total += len(stops)
				}
			}
			if !exceeded && state.reserveStops(total) {
				f.bytes += int64(total) * 64
				for c, stops := range allStops {
					if len(stops) > 0 {
						f.parts[c].linear = func(interval [2]float64) []GradientStop { return gradientDomain(stops, domain, interval) }
					}
				}
			}
		}
	default:
		return nil, &UnsupportedError{Feature: "gradient function type"}
	}
	f.calculate = func(x float64, out []float64) error {
		if err := evaluate(math.Max(domain[0], math.Min(domain[1], x)), out); err != nil {
			return err
		}
		for c, value := range out {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return fmt.Errorf("nonfinite gradient color")
			}
			if limits != nil {
				out[c] = math.Max(limits[2*c], math.Min(limits[2*c+1], value))
			}
		}
		return nil
	}
	if domain[0] == domain[1] {
		values := make([]float64, channels)
		if err := f.calculate(domain[0], values); err != nil {
			return nil, err
		}
		f.bytes = 256 + int64(channels)*128
		f.calculate = func(_ float64, out []float64) error { copy(out, values); return nil }
		for c, value := range values {
			f.parts[c] = constantGradientFunction([4]float64{value})
		}
	}
	return f, nil
}

// deviceNWideGradientContext 在取消上下文内组合多分量渐变与备用空间映射，保留精确分段
// 入参: ctx 取消上下文, function 渐变函数, tint 专色变换, domain 输入区间
// 返回: []GradientStop 备用空间分段, *ColorSpace 输出空间, *gradientFunction 求值函数, error 解析、预算或取消错误
func (r *Reader) deviceNWideGradientContext(ctx context.Context, function Object, tint *deviceNSpace, domain [2]float64) ([]GradientStop, *ColorSpace, *gradientFunction, error) {
	source, err := r.readGradientVectorContext(ctx, function, tint.components, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	mapped := &gradientFunction{bytes: 128 + source.bytes, calculate: func(x float64) ([4]float64, error) {
		var buffer [32]float64
		values := buffer[:min(tint.components, len(buffer))]
		if tint.components > len(buffer) {
			values = make([]float64, tint.components)
		}
		if err := source.calculate(x, values); err != nil {
			return [4]float64{}, err
		}
		return tint.values(values...)
	}}
	linear := tint.expressions != nil && tint.lab == nil && tint.nested == nil
	mapped.colorants, mapped.colorant = tint.colorants, source.calculate
	for _, part := range source.parts {
		linear = linear && part.linear != nil
	}
	if linear {
		mapped.linear = func(interval [2]float64) []GradientStop {
			if ctx.Err() != nil {
				return nil
			}
			parts := make([][]GradientStop, tint.components)
			var positions []float64
			totalStops := 0
			for c, part := range source.parts {
				if c&255 == 0 && ctx.Err() != nil {
					return nil
				}
				parts[c] = clipGradientValues(clipGradientValues(part.linear(interval), []float64{0, 1}), tint.input[2*c:2*c+2])
				if len(parts[c]) == 0 || len(parts[c]) > maxGradientVectorTotalStops-totalStops {
					return nil
				}
				totalStops += len(parts[c])
				for _, stop := range parts[c] {
					positions = append(positions, stop.Position)
				}
			}
			slices.Sort(positions)
			positions = slices.Compact(positions)
			if int64(len(positions))*int64(tint.components) > int64(maxGradientVectorTotalStops)*4 {
				return nil
			}
			stops := make([]GradientStop, 0, len(positions))
			values := make([]float64, tint.components)
			for i, position := range positions {
				if i&255 == 0 && ctx.Err() != nil {
					return nil
				}
				for _, left := range []bool{true, false} {
					for c, part := range parts {
						values[c] = gradientValueSide(part, position, left)[0]
					}
					stop := GradientStop{Position: position}
					for c, expression := range tint.expressions {
						stop.Values[c] = expression[0]
						for j, coefficient := range expression[1:] {
							stop.Values[c] += coefficient * values[j]
						}
					}
					if len(stops) == 0 || stops[len(stops)-1] != stop {
						if len(stops) >= maxGradientLinearStops {
							return nil
						}
						stops = append(stops, stop)
					}
				}
			}
			return iccGradientStops(clipGradientValues(stops, tint.output), tint.alternate.profile)
		}
	}
	var stops []GradientStop
	if mapped.linear != nil {
		stops = clipGradientValues(mapped.linear(domain), gradientUnitBounds(tint.alternate.Components()))
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
	}
	return stops, tint.alternate, mapped, nil
}
