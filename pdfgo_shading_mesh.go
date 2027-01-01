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
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math"
)

// maxMeshLinearPolygons 限制单个网格三角形按仿射截断边界拆分后的最大多边形及三角形数
const maxMeshLinearPolygons = 4096

// MeshPatch 保存双三次曲面控制点及四角分量，Points按u、v索引
// Colors依次对应(0,0)、(0,1)、(1,1)、(1,0)，有着色函数时仅首分量为函数输入
type MeshPatch struct {
	Points [4][4]Point
	Colors [4][]float64
}

// MeshTriangle 保存Gouraud三角形顶点及对应颜色分量
type MeshTriangle struct {
	Points [3]Point
	Colors [3][]float64
}

// MeshGradient 保存曲面或三角网格，各切片保持绘制顺序，Matrix将网格坐标映射到页面
// Background和Bounds仅用于着色图案，直接着色的边界由裁剪路径表达
type MeshGradient struct {
	Patches    []MeshPatch
	Triangles  []MeshTriangle
	Matrix     Matrix
	Space      *ColorSpace
	Intent     Name
	Background *[4]float64
	Bounds     *Rectangle
	function   *gradientVector
	tint       *deviceNSpace
	lab        *labSpace
}

// meshBits 按高位优先读取曲面网格的紧凑数值
type meshBits struct {
	data []byte
	pos  int64
}

// meshLinearVertex 保存三角形裁切顶点及归一化函数输入
type meshLinearVertex struct {
	point Point
	value float64
}

// MeshSampler 复用网格颜色函数，备用色与原始浓度各缓存最多1024项
// 使用期间网格应保持只读；并发采样应分别创建采样器
type MeshSampler struct {
	mesh      *MeshGradient
	seed      maphash.Seed
	entries   []meshSampleEntry
	colorants []meshSampleEntry
}

// meshSampleEntry 保存函数输入的位模式及成功求值的颜色分量
type meshSampleEntry struct {
	input  uint64
	values [4]float64
	valid  bool
}

// meshBernstein 计算三次伯恩斯坦基函数
// 入参: t 参数
// 返回: [4]float64 基函数值
func meshBernstein(t float64) [4]float64 {
	s := 1 - t
	return [4]float64{s * s * s, 3 * t * s * s, 3 * t * t * s, t * t * t}
}

// coonsBlend 计算双线性边界混合值，大坐标采用二次幂缩放避免可避免的中间溢出
// 入参: ru 沿u方向线性插值, rv 沿v方向线性插值, rb 角点双线性插值
// 返回: float64 混合坐标
func coonsBlend(ru, rv, rb float64) float64 {
	if math.Max(math.Abs(ru), math.Max(math.Abs(rv), math.Abs(rb))) > math.MaxFloat64/4 {
		return (0.25*ru + 0.25*rv - 0.25*rb) * 4
	}
	return ru + rv - rb
}

// meshLinearClamp 裁切三个顶点的分量，仅在整个三角形内保持线性时返回成功
// 入参: values 顶点分量, low 下界, high 上界
// 返回: [3]float64 裁切后的分量, bool 是否保持线性
func meshLinearClamp(values [3]float64, low, high float64) ([3]float64, bool) {
	lower, upper := min(values[0], values[1], values[2]), max(values[0], values[1], values[2])
	if low != high && (lower < low && upper > low || lower < high && upper > high) {
		return values, false
	}
	for i, value := range values {
		values[i] = math.Max(low, math.Min(high, value))
	}
	return values, true
}

// clipMeshLinear 沿函数输入等值线裁切凸多边形，保持顶点顺序
// 入参: dst 输出缓冲, source 原多边形, boundary 裁切值, lower 是否保留下界一侧
// 返回: []meshLinearVertex 裁切后的顶点
func clipMeshLinear(dst, source []meshLinearVertex, boundary float64, lower bool) []meshLinearVertex {
	if len(source) == 0 {
		return dst
	}
	a := source[len(source)-1]
	inside := func(value float64) bool {
		return lower && value >= boundary || !lower && value <= boundary
	}
	appendVertex := func(vertex meshLinearVertex) {
		if len(dst) == 0 || dst[len(dst)-1] != vertex {
			dst = append(dst, vertex)
		}
	}
	for _, b := range source {
		if inside(a.value) != inside(b.value) {
			left, right := a, b
			if left.value > right.value {
				left, right = right, left
			}
			t := functionPosition(boundary, left.value, right.value)
			point := Point{functionValue(t, left.point.X, right.point.X), functionValue(t, left.point.Y, right.point.Y)}
			appendVertex(meshLinearVertex{point, boundary})
		}
		if inside(b.value) {
			appendVertex(b)
		}
		a = b
	}
	if len(dst) > 1 && dst[0] == dst[len(dst)-1] {
		dst = dst[:len(dst)-1]
	}
	return dst
}

// meshTriangleValue 按重心坐标插值分量，避免有限端点相减溢出
// 入参: point 第二、第三顶点权重, a 第一顶点分量, b 第二顶点分量, c 第三顶点分量
// 返回: float64 插值结果
func meshTriangleValue(point Point, a, b, c float64) float64 {
	if point.Y == 1 {
		return c
	}
	x := math.Max(0, math.Min(1, point.X/(1-point.Y)))
	return functionValue(point.Y, functionValue(x, a, b), c)
}

// splitMeshTint 按分量等值线拆分凸多边形，未跨边界的区域直接复用
// 入参: ctx 取消上下文, polygons 原区域, boundary 截断边界, value 当前区域内的仿射分量
// 返回: [][]Point 拆分后的区域, error 非有限分量、超限或取消错误
func splitMeshTint(ctx context.Context, polygons [][]Point, boundary float64, value func(Point) float64) ([][]Point, error) {
	var result [][]Point
	var source []meshLinearVertex
	for _, polygon := range polygons {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		source = source[:0]
		low, high := math.Inf(1), math.Inf(-1)
		for _, point := range polygon {
			v := value(point)
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("nonfinite mesh vertex color")
			}
			low, high = math.Min(low, v), math.Max(high, v)
			source = append(source, meshLinearVertex{point: point, value: v})
		}
		if low >= boundary || high <= boundary {
			if len(result) >= maxMeshLinearPolygons {
				return nil, &UnsupportedError{Feature: "piecewise mesh tint complexity"}
			}
			result = append(result, polygon)
			continue
		}
		for _, lower := range [2]bool{false, true} {
			if len(result) >= maxMeshLinearPolygons {
				return nil, &UnsupportedError{Feature: "piecewise mesh tint complexity"}
			}
			clipped := clipMeshLinear(make([]meshLinearVertex, 0, len(polygon)+1), source, boundary, lower)
			points := make([]Point, len(clipped))
			for i, vertex := range clipped {
				points[i] = vertex.point
			}
			result = append(result, points)
		}
	}
	return result, nil
}

// UsesFunction 判断颜色分量是否需在插值后经过函数变换
// 返回: bool 是否使用颜色函数
func (g *MeshGradient) UsesFunction() bool {
	return g != nil && (g.function != nil || g.tint != nil || g.lab != nil || g.Space != nil && g.Space.profile != nil && (g.Space.profile.ranges != nil || g.Space.profile.alternate != nil))
}

// LinearColors 返回可直接用于线性插值的三角形顶点颜色，不改变源网格
// 入参: index 三角形索引，不计曲面数量
// 返回: [3][4]float64 Space颜色空间分量, error 参数错误或无法确认等价转换的UnsupportedError
func (g *MeshGradient) LinearColors(index int) ([3][4]float64, error) {
	var result [3][4]float64
	if g == nil || index < 0 || index >= len(g.Triangles) || g.Space == nil {
		return result, fmt.Errorf("invalid mesh triangle")
	}
	if g.lab != nil || g.Space.profile != nil && (g.Space.profile.ranges != nil || g.Space.profile.alternate != nil) {
		return result, &UnsupportedError{Feature: "nonlinear mesh color transform"}
	}
	components := g.Space.Components()
	if components < 1 || components > 4 {
		return result, fmt.Errorf("invalid mesh color component count")
	}
	inputs := components
	if g.tint != nil {
		inputs = g.tint.components
	}
	if g.function != nil {
		inputs = 1
	}
	triangle := g.Triangles[index]
	for i, values := range triangle.Colors {
		if len(values) != inputs {
			return result, fmt.Errorf("invalid mesh vertex color")
		}
		for c, value := range values {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return result, fmt.Errorf("nonfinite mesh vertex color")
			}
			if g.tint == nil {
				result[i][c] = math.Max(0, math.Min(1, value))
			}
		}
	}
	if g.function == nil && g.tint != nil && g.tint.components != 1 {
		return g.linearTintColors(triangle)
	}
	if g.function != nil || g.tint != nil {
		lower := min(triangle.Colors[0][0], triangle.Colors[1][0], triangle.Colors[2][0])
		upper := max(triangle.Colors[0][0], triangle.Colors[1][0], triangle.Colors[2][0])
		if lower != upper {
			function := g.linearFunction()
			if function == nil || function.linear == nil {
				return result, &UnsupportedError{Feature: "nonlinear mesh function"}
			}
			stops := clipGradientValues(function.linear([2]float64{lower, upper}), gradientUnitBounds(components))
			if len(stops) != 2 || stops[0].Position != 0 || stops[1].Position != 1 {
				return result, &UnsupportedError{Feature: "piecewise mesh function"}
			}
		}
	} else {
		for c := range components {
			lower := min(triangle.Colors[0][c], triangle.Colors[1][c], triangle.Colors[2][c])
			upper := max(triangle.Colors[0][c], triangle.Colors[1][c], triangle.Colors[2][c])
			if lower < 0 && upper > 0 || lower < 1 && upper > 1 {
				return result, &UnsupportedError{Feature: "clipped mesh color"}
			}
		}
		return result, nil
	}
	for i, values := range triangle.Colors {
		var err error
		if g.function != nil {
			result[i], err = g.functionValues(values[0])
		} else {
			result[i], err = g.colorValues(values)
		}
		if err != nil {
			return [3][4]float64{}, err
		}
	}
	return result, nil
}

// PointAt 计算单位参数域内的双三次曲面坐标
// 入参: u 横向参数, v 纵向参数
// 返回: Point 网格坐标
func (p MeshPatch) PointAt(u, v float64) Point {
	a, b := meshBernstein(u), meshBernstein(v)
	scaled := false
	for i := range p.Points {
		for j := range p.Points[i] {
			if math.Abs(p.Points[i][j].X) > math.MaxFloat64/16 || math.Abs(p.Points[i][j].Y) > math.MaxFloat64/16 {
				scaled = true
				break
			}
		}
		if scaled {
			break
		}
	}
	var point Point
	if scaled {
		for i := range a {
			for j := range b {
				w := a[i] * b[j]
				point.X += p.Points[i][j].X * 0.0625 * w
				point.Y += p.Points[i][j].Y * 0.0625 * w
			}
		}
		return Point{X: point.X * 16, Y: point.Y * 16}
	}
	for i := range a {
		for j := range b {
			w := a[i] * b[j]
			point.X += p.Points[i][j].X * w
			point.Y += p.Points[i][j].Y * w
		}
	}
	return point
}

// ValuesAt 插值源分量后依次执行着色函数和专色变换，三角形编号接在曲面之后
// 入参: patch 网格序号, u 横向参数或第二顶点权重, v 纵向参数或第三顶点权重
// 返回: [4]float64 Space颜色空间分量, error 参数或颜色错误
func (g *MeshGradient) ValuesAt(patch int, u, v float64) ([4]float64, error) {
	if g == nil {
		return [4]float64{}, fmt.Errorf("invalid mesh gradient")
	}
	weights, colors, err := g.sourceColorsAt(patch, u, v)
	if err != nil {
		return [4]float64{}, err
	}
	components := len(colors[0])
	if g.function != nil {
		x, err := meshFunctionInput(weights, colors)
		if err != nil {
			return [4]float64{}, err
		}
		return g.functionValues(x)
	}
	var buffer [32]float64
	input := buffer[:min(components, len(buffer))]
	if components > len(buffer) {
		input = make([]float64, components)
	}
	meshInterpolate(weights, colors, input)
	return g.colorValues(input)
}

// functionValues 求值高通道网格函数，普通分量使用独立无分配路径
// 入参: x 插值后的函数输入
// 返回: [4]float64 备用空间分量, error 函数或颜色错误
func (g *MeshGradient) functionValues(x float64) ([4]float64, error) {
	if g.function.scalar != nil {
		values, err := g.function.scalar.evaluate(x)
		if err != nil {
			return values, err
		}
		return g.colorValues(values[:len(g.function.parts)])
	}
	components := len(g.function.parts)
	var buffer [32]float64
	input := buffer[:min(components, len(buffer))]
	if components > len(buffer) {
		input = make([]float64, components)
	}
	if err := g.function.calculate(x, input); err != nil {
		return [4]float64{}, err
	}
	return g.colorValues(input)
}

// colorValues 将插值后的源分量转换为备用空间，保持专色和Lab变换顺序
// 入参: input 源空间颜色分量
// 返回: [4]float64 备用空间分量, error 颜色错误
func (g *MeshGradient) colorValues(input []float64) ([4]float64, error) {
	return shadingColorValues(g.Space, g.tint, g.lab, input)
}

// read 读取指定位数的无符号整数，对8/16/24/32位字节对齐提供直读快路径
// 入参: count 位数
// 返回: uint32 数值, error 截断错误
func (b *meshBits) read(count int) (uint32, error) {
	if int64(count) > int64(len(b.data))*8-b.pos {
		return 0, io.ErrUnexpectedEOF
	}
	if b.pos&7 == 0 {
		idx := int(b.pos >> 3)
		switch count {
		case 8:
			b.pos += 8
			return uint32(b.data[idx]), nil
		case 16:
			b.pos += 16
			return uint32(b.data[idx])<<8 | uint32(b.data[idx+1]), nil
		case 24:
			b.pos += 24
			return uint32(b.data[idx])<<16 | uint32(b.data[idx+1])<<8 | uint32(b.data[idx+2]), nil
		case 32:
			b.pos += 32
			return uint32(b.data[idx])<<24 | uint32(b.data[idx+1])<<16 | uint32(b.data[idx+2])<<8 | uint32(b.data[idx+3]), nil
		}
	}
	var value uint32
	rem := count
	for rem > 0 {
		bitOff := int(b.pos & 7)
		avail := 8 - bitOff
		take := min(rem, avail)
		shift := uint(avail - take)
		mask := byte((1 << uint(take)) - 1)
		value = value<<uint(take) | uint32((b.data[b.pos>>3]>>shift)&mask)
		b.pos += int64(take)
		rem -= take
	}
	return value, nil
}

// meshPaint 解码三角形、Coons及张量积网格，保留源颜色分量和共享边
// 入参: stream 着色流, matrix 网格到页面的变换
// 返回: Paint 曲面画刷, error 格式或能力错误
func (p *pageInterpreter) meshPaint(stream *Stream, matrix Matrix) (Paint, error) {
	d := stream.Dictionary
	kindValue, err := p.reader.Resolve(d["ShadingType"])
	if err != nil {
		return Paint{}, err
	}
	kind, ok := kindValue.(Integer)
	if !ok || kind < 4 || kind > 7 {
		return Paint{}, &UnsupportedError{Feature: "mesh shading type"}
	}
	depths := [3]int{}
	object, err := p.shadingColorSpace(d["ColorSpace"])
	if err != nil {
		return Paint{}, err
	}
	visible, err := p.colorSpaceVisible(object)
	if err != nil {
		return Paint{}, err
	}
	if !visible {
		return Paint{None: true}, nil
	}
	for i, key := range []Name{"BitsPerCoordinate", "BitsPerComponent", "BitsPerFlag"} {
		if kind == 5 && i == 2 {
			continue
		}
		v, err := p.reader.Resolve(d[key])
		if err != nil {
			return Paint{}, err
		}
		n, ok := v.(Integer)
		valid := ok && (n == 1 || n == 2 || n == 4 || n == 8 || n == 12 || n == 16 || i == 0 && (n == 24 || n == 32))
		if i == 2 {
			valid = ok && (n == 2 || n == 4 || n == 8)
		}
		if !valid {
			return Paint{}, fmt.Errorf("invalid mesh %s", key)
		}
		depths[i] = int(n)
	}
	g := &MeshGradient{Intent: p.state.readExtra().renderingIntent, Matrix: matrix}
	var components int
	g.Space, g.tint, g.lab, components, err = p.reader.readShadingColorSpaceContext(p.ctx, object, true)
	if err != nil {
		return Paint{}, err
	}
	fnValue, err := p.reader.Resolve(d["Function"])
	if err != nil {
		return Paint{}, err
	}
	if fnValue != nil {
		g.function, err = p.reader.readGradientVectorContext(p.ctx, d["Function"], components, 0)
		if err != nil {
			return Paint{}, err
		}
		components = 1
	}
	colorBounds := g.decodeColorBounds(components)
	ranges, err := p.reader.numberArray(d["Decode"], 4+components*2)
	if err != nil {
		return Paint{}, err
	}
	data, err := p.reader.DecodeStreamContext(p.ctx, stream)
	if err != nil {
		return Paint{}, err
	}
	maxBytes, _ := effectiveStreamLimits(p.reader, stream)
	var maxTriangles, maxPatches int64
	if maxBytes > 0 {
		maxMeshBudget := int64(math.MaxInt64)
		if maxBytes <= math.MaxInt64/4 {
			maxMeshBudget = maxBytes * 4
		}
		maxTriangles = maxMeshBudget / (144 + int64(components)*24)
		maxPatches = maxMeshBudget / (400 + int64(components)*32)
		if (kind == 4 || kind == 5) && maxTriangles == 0 || (kind == 6 || kind == 7) && maxPatches == 0 {
			return Paint{}, fmt.Errorf("%w: mesh shading element limit exceeded", ErrStreamLimitExceeded)
		}
	}
	if kind == 4 || kind == 5 {
		g.Triangles, err = p.meshTriangleData(d, data, depths, ranges, colorBounds, components, kind == 5, maxTriangles)
		if err != nil {
			return Paint{}, err
		}
		paint := Paint{Mesh: g}
		if g.tint != nil {
			paint.Process = g.tint.process
		}
		return paint, nil
	}
	bits := meshBits{data: data}
	pointCount := 12
	if kind == 7 {
		pointCount = 16
	}
	var previous [16]Point
	var colors [4][]float64
	coordDenom := float64(uint64(1)<<uint(depths[0]) - 1)
	compDenom := float64(uint64(1)<<uint(depths[1]) - 1)
	decodeCoord := func(index int) (float64, error) {
		value, err := bits.read(depths[0])
		return functionValue(float64(value)/coordDenom, ranges[index], ranges[index+1]), err
	}
	decodeComp := func(index int) (float64, error) {
		value, err := bits.read(depths[1])
		return functionValue(float64(value)/compDenom, ranges[index], ranges[index+1]), err
	}
	var colorArena []float64
	allocColor := func() []float64 {
		if len(colorArena) < components {
			colorArena = make([]float64, max(4096, components*64))
		}
		slice := colorArena[:components:components]
		colorArena = colorArena[components:]
		return slice
	}
	warnedFlag := false
	for bits.pos < int64(len(data))*8 {
		if err := p.ctx.Err(); err != nil {
			return Paint{}, err
		}
		if maxPatches > 0 && int64(len(g.Patches)) >= maxPatches {
			return Paint{}, fmt.Errorf("%w: mesh shading element limit exceeded", ErrStreamLimitExceeded)
		}
		flag, err := bits.read(depths[2])
		if err != nil {
			return Paint{}, err
		}
		if flag > 3 {
			if !warnedFlag && p.reader.warning != nil {
				warnedFlag = true
				p.reader.warning(Diagnostic{Message: "mesh shading flag high bits ignored"})
			}
			flag &= 3
		}
		var points [16]Point
		startPoint, startColor := 0, 0
		if flag != 0 {
			if len(g.Patches) == 0 {
				return Paint{}, fmt.Errorf("mesh shared edge without previous patch")
			}
			for i := 0; i < 4; i++ {
				points[i] = previous[(int(flag)*3+i)%12]
			}
			colors[0], colors[1] = colors[flag], colors[(flag+1)%4]
			startPoint, startColor = 4, 2
		}
		for i := startPoint; i < pointCount; i++ {
			points[i].X, err = decodeCoord(0)
			if err != nil {
				return Paint{}, err
			}
			points[i].Y, err = decodeCoord(2)
			if err != nil {
				return Paint{}, err
			}
		}
		for i := startColor; i < 4; i++ {
			colors[i] = allocColor()
			for c := 0; c < components; c++ {
				colors[i][c], err = decodeComp(4 + 2*c)
				if err != nil {
					return Paint{}, err
				}
				if colorBounds != nil {
					colors[i][c] = max(colorBounds[2*c], min(colorBounds[2*c+1], colors[i][c]))
				}
			}
		}
		bits.pos = (bits.pos + 7) &^ 7
		patch := MeshPatch{Colors: colors}
		indices := [16][2]int{{0, 0}, {0, 1}, {0, 2}, {0, 3}, {1, 3}, {2, 3}, {3, 3}, {3, 2}, {3, 1}, {3, 0}, {2, 0}, {1, 0}, {1, 1}, {1, 2}, {2, 2}, {2, 1}}
		for i, index := range indices {
			if i < pointCount {
				patch.Points[index[0]][index[1]] = points[i]
			}
		}
		if kind == 6 {
			patch.completeCoons()
		}
		for i := range patch.Points {
			for j := range patch.Points[i] {
				if !pointFinite(patch.Points[i][j]) {
					return Paint{}, fmt.Errorf("nonfinite mesh patch coordinate")
				}
			}
		}
		g.Patches = append(g.Patches, patch)
		previous = points
	}
	if len(g.Patches) == 0 {
		return Paint{}, fmt.Errorf("empty mesh shading")
	}
	paint := Paint{Mesh: g}
	if g.tint != nil {
		paint.Process = g.tint.process
	}
	return paint, nil
}

// meshTriangleData 按边标志或格点行顺序解码三角网格，保留绘制顺序
// 入参: dict 着色字典, data 解码数据, depths 数值位宽, ranges 解码区间, colorBounds 顶点颜色范围，函数参数不设此范围, components 分量数, lattice 是否为格点网格, maxTriangles 三角形数量预算，零值不限制
// 返回: []MeshTriangle 三角形, error 结构、预算或取消错误
func (p *pageInterpreter) meshTriangleData(dict Dictionary, data []byte, depths [3]int, ranges, colorBounds []float64, components int, lattice bool, maxTriangles int64) ([]MeshTriangle, error) {
	type vertex struct {
		point Point
		color []float64
	}
	stride := (depths[2] + depths[0]*2 + depths[1]*components + 7) / 8
	if len(data)%stride != 0 {
		return nil, io.ErrUnexpectedEOF
	}
	count := len(data) / stride
	bits := meshBits{data: data}
	coordDenom := float64(uint64(1)<<uint(depths[0]) - 1)
	compDenom := float64(uint64(1)<<uint(depths[1]) - 1)
	var colorBacking []float64
	if count > 0 && components > 0 && count <= math.MaxInt/components {
		colorBacking = make([]float64, count*components)
	}
	colorPos := 0
	warnedFlag := false
	read := func() (vertex, uint32, error) {
		var colorSlice []float64
		if colorPos+components <= len(colorBacking) {
			colorSlice = colorBacking[colorPos : colorPos+components : colorPos+components]
			colorPos += components
		} else {
			colorSlice = make([]float64, components)
		}
		v := vertex{color: colorSlice}
		flag, err := bits.read(depths[2])
		if err != nil {
			return v, 0, err
		}
		if flag > 3 {
			if !warnedFlag && p.reader.warning != nil {
				warnedFlag = true
				p.reader.warning(Diagnostic{Message: "mesh shading flag high bits ignored"})
			}
			flag &= 3
		}
		nx, err := bits.read(depths[0])
		if err != nil {
			return v, 0, err
		}
		v.point.X = functionValue(float64(nx)/coordDenom, ranges[0], ranges[1])
		ny, err := bits.read(depths[0])
		if err != nil {
			return v, 0, err
		}
		v.point.Y = functionValue(float64(ny)/coordDenom, ranges[2], ranges[3])
		for c := 0; c < components; c++ {
			n, err := bits.read(depths[1])
			if err != nil {
				return v, 0, err
			}
			value := functionValue(float64(n)/compDenom, ranges[(c+2)*2], ranges[(c+2)*2+1])
			if colorBounds != nil {
				value = max(colorBounds[2*c], min(colorBounds[2*c+1], value))
			}
			v.color[c] = value
		}
		bits.pos = (bits.pos + 7) &^ 7
		return v, flag, nil
	}
	var result []MeshTriangle
	appendTriangle := func(a, b, c vertex) {
		result = append(result, MeshTriangle{Points: [3]Point{a.point, b.point, c.point}, Colors: [3][]float64{a.color, b.color, c.color}})
	}
	if lattice {
		value, err := p.reader.Resolve(dict["VerticesPerRow"])
		if err != nil {
			return nil, err
		}
		columns, ok := value.(Integer)
		if !ok || columns < 2 || columns > Integer(count/2) || Integer(count)%columns != 0 {
			return nil, fmt.Errorf("invalid mesh lattice dimensions")
		}
		rows := int64(count) / int64(columns)
		cols := int64(columns)
		if maxTriangles > 0 && (rows-1 > maxTriangles/2/(cols-1) || (rows-1)*(cols-1)*2 > maxTriangles) {
			return nil, fmt.Errorf("%w: mesh shading element limit exceeded", ErrStreamLimitExceeded)
		}
		if rows-1 > int64(math.MaxInt)/2/(cols-1) {
			return nil, fmt.Errorf("%w: mesh shading element limit exceeded", ErrStreamLimitExceeded)
		}
		result = make([]MeshTriangle, 0, int((rows-1)*(cols-1)*2))
		row := make([]vertex, int(columns))
		var aboveLeft, left vertex
		for index := 0; index < count; index++ {
			if err := p.ctx.Err(); err != nil {
				return nil, err
			}
			v, _, err := read()
			if err != nil {
				return nil, err
			}
			column := index % len(row)
			above := row[column]
			if index >= len(row) && column != 0 {
				appendTriangle(aboveLeft, above, left)
				appendTriangle(above, left, v)
			}
			row[column], aboveLeft, left = v, above, v
		}
	} else {
		var previous [3]vertex
		for bits.pos < int64(len(data))*8 {
			if err := p.ctx.Err(); err != nil {
				return nil, err
			}
			if maxTriangles > 0 && int64(len(result)) >= maxTriangles {
				return nil, fmt.Errorf("%w: mesh shading element limit exceeded", ErrStreamLimitExceeded)
			}
			v, flag, err := read()
			if err != nil {
				return nil, err
			}
			switch flag {
			case 0:
				previous[0] = v
				for i := 1; i < 3; i++ {
					previous[i], _, err = read()
					if err != nil {
						return nil, err
					}
				}
			case 1, 2:
				if len(result) == 0 {
					return nil, fmt.Errorf("mesh shared edge without previous triangle")
				}
				if flag == 1 {
					previous[0] = previous[1]
				}
				previous[1], previous[2] = previous[2], v
			default:
				return nil, fmt.Errorf("invalid mesh triangle edge flag")
			}
			appendTriangle(previous[0], previous[1], previous[2])
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("empty mesh shading")
	}
	return result, nil
}

// decodeColorBounds 返回网格顶点解码后的颜色范围，着色函数的输入参数不按颜色裁切
// 入参: components 源分量数
// 返回: []float64 各分量上下界，函数参数返回nil
func (g *MeshGradient) decodeColorBounds(components int) []float64 {
	if g.function != nil {
		return nil
	}
	bounds := gradientUnitBounds(components)
	if g.tint != nil {
		return bounds
	}
	if g.lab != nil {
		bounds[1] = 100
		copy(bounds[2:], g.lab.rangeAB[:])
	} else if g.Space != nil && g.Space.profile != nil {
		ranges := g.Space.profile.sourceRanges()
		copy(bounds, ranges[:])
	}
	return bounds
}

// completeCoons 按双线性边界混合补齐Coons曲面的内部控制点
func (p *MeshPatch) completeCoons() {
	for i := 1; i < 3; i++ {
		u0, u1 := 2.0/3, 1.0/3
		if i == 2 {
			u0, u1 = 1.0/3, 2.0/3
		}
		for j := 1; j < 3; j++ {
			v0, v1 := 2.0/3, 1.0/3
			if j == 2 {
				v0, v1 = 1.0/3, 2.0/3
			}
			ruX := u0*p.Points[0][j].X + u1*p.Points[3][j].X
			rvX := v0*p.Points[i][0].X + v1*p.Points[i][3].X
			rbX := u0*(v0*p.Points[0][0].X+v1*p.Points[0][3].X) + u1*(v0*p.Points[3][0].X+v1*p.Points[3][3].X)
			ruY := u0*p.Points[0][j].Y + u1*p.Points[3][j].Y
			rvY := v0*p.Points[i][0].Y + v1*p.Points[i][3].Y
			rbY := u0*(v0*p.Points[0][0].Y+v1*p.Points[0][3].Y) + u1*(v0*p.Points[3][0].Y+v1*p.Points[3][3].Y)
			p.Points[i][j] = Point{X: coonsBlend(ruX, rvX, rbX), Y: coonsBlend(ruY, rvY, rbY)}
		}
	}
}

// LinearTriangles 将连续分段线性颜色函数及专色变换展开为三角形，不改变源网格
// 入参: index 三角形索引，不计曲面数量
// 返回: []MeshTriangle 使用Space颜色分量且无需再求值函数的三角形, error 参数错误或无法等价展开的UnsupportedError
func (g *MeshGradient) LinearTriangles(index int) ([]MeshTriangle, error) {
	return g.LinearTrianglesContext(context.Background(), index)
}

// LinearTrianglesContext 展开连续分段线性网格，取消或失败时不返回部分结果
// 入参: ctx 取消上下文, index 三角形索引，不计曲面数量
// 返回: []MeshTriangle 使用Space颜色分量的独立三角形, error 参数、转换或取消错误
func (g *MeshGradient) LinearTrianglesContext(ctx context.Context, index int) ([]MeshTriangle, error) {
	if ctx == nil || g == nil {
		return nil, fmt.Errorf("invalid mesh gradient context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	colors, err := g.LinearColors(index)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var unsupported *UnsupportedError
	if err != nil && (!errors.As(err, &unsupported) || g.lab != nil || g.Space.profile != nil && (g.Space.profile.ranges != nil || g.Space.profile.alternate != nil)) {
		return nil, err
	}
	triangle := g.Triangles[index]
	for _, point := range triangle.Points {
		if math.IsNaN(point.X) || math.IsNaN(point.Y) || math.IsInf(point.X, 0) || math.IsInf(point.Y, 0) {
			return nil, fmt.Errorf("nonfinite mesh vertex")
		}
	}
	components := g.Space.Components()
	if err == nil {
		for i := range triangle.Colors {
			triangle.Colors[i] = colors[i][:components:components]
		}
		return []MeshTriangle{triangle}, nil
	}
	if g.function == nil && g.tint != nil && g.tint.components > 1 && g.tint.expressions != nil && g.tint.lab == nil && g.tint.nested == nil {
		return g.linearTintTriangles(ctx, triangle)
	}
	function := g.linearFunction()
	if function == nil || function.linear == nil {
		return nil, err
	}
	lower := min(triangle.Colors[0][0], triangle.Colors[1][0], triangle.Colors[2][0])
	upper := max(triangle.Colors[0][0], triangle.Colors[1][0], triangle.Colors[2][0])
	stops := clipGradientValues(function.linear([2]float64{lower, upper}), gradientUnitBounds(components))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(stops) < 2 || stops[0].Position != 0 || stops[len(stops)-1].Position != 1 {
		return nil, err
	}
	for i, stop := range stops {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if math.IsNaN(stop.Position) || math.IsInf(stop.Position, 0) || i > 0 && stop.Position <= stops[i-1].Position {
			return nil, &UnsupportedError{Feature: "discontinuous mesh function"}
		}
		for _, value := range stop.Values[:components] {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, fmt.Errorf("nonfinite mesh vertex color")
			}
		}
	}
	var source [3]meshLinearVertex
	for i, point := range triangle.Points {
		source[i] = meshLinearVertex{point, functionPosition(triangle.Colors[i][0], lower, upper)}
	}
	var result []MeshTriangle
	for i := 1; i < len(stops); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		a, b := stops[i-1], stops[i]
		var first, second [6]meshLinearVertex
		polygon := clipMeshLinear(first[:0], source[:], a.Position, true)
		polygon = clipMeshLinear(second[:0], polygon, b.Position, false)
		var values [6][4]float64
		for j, vertex := range polygon {
			t := functionPosition(vertex.value, a.Position, b.Position)
			for c := range components {
				values[j][c] = functionValue(t, a.Values[c], b.Values[c])
			}
		}
		for j := 2; j < len(polygon); j++ {
			p, q, r := polygon[0].point, polygon[j-1].point, polygon[j].point
			if (q.X-p.X)*(r.Y-p.Y)-(r.X-p.X)*(q.Y-p.Y) == 0 {
				continue
			}
			result = append(result, MeshTriangle{
				Points: [3]Point{p, q, r},
				Colors: [3][]float64{values[0][:components:components], values[j-1][:components:components], values[j][:components:components]},
			})
		}
	}
	if len(result) == 0 {
		return nil, &UnsupportedError{Feature: "degenerate piecewise mesh triangle"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// linearFunction 获取包含专色变换的网格颜色函数，不近似非线性变换
// 返回: *gradientFunction 备用颜色空间函数，无法提供单输入函数时为空
func (g *MeshGradient) linearFunction() *gradientFunction {
	var function *gradientFunction
	if g.function != nil {
		function = g.function.scalar
	} else if g.tint != nil && g.tint.components == 1 {
		function = &gradientFunction{
			value: func(x float64) [4]float64 { return [4]float64{x} },
			linear: func(interval [2]float64) []GradientStop {
				return []GradientStop{{Position: 0, Values: [4]float64{interval[0]}}, {Position: 1, Values: [4]float64{interval[1]}}}
			},
		}
	}
	if function != nil && g.tint != nil {
		function = deviceNColorFunction(function, g.tint)
	}
	return function
}

// linearTintColors 展开未跨截断边界的多专色仿射变换，不改变源分量
// 入参: triangle 已校验分量数量及有限值的三角形
// 返回: [3][4]float64 备用空间顶点颜色, error 无法等价展开的错误
func (g *MeshGradient) linearTintColors(triangle MeshTriangle) ([3][4]float64, error) {
	var result [3][4]float64
	tint := g.tint
	if tint.expressions == nil || tint.lab != nil || tint.nested != nil {
		return result, &UnsupportedError{Feature: "nonlinear mesh tint transform"}
	}
	for c, expression := range tint.expressions {
		for i := range result {
			result[i][c] = expression[0]
		}
	}
	for c := range tint.components {
		values := [3]float64{triangle.Colors[0][c], triangle.Colors[1][c], triangle.Colors[2][c]}
		values, ok := meshLinearClamp(values, 0, 1)
		if !ok {
			return result, &UnsupportedError{Feature: "clipped mesh tint input"}
		}
		values, ok = meshLinearClamp(values, tint.input[2*c], tint.input[2*c+1])
		if !ok {
			return result, &UnsupportedError{Feature: "clipped mesh tint domain"}
		}
		for channel, expression := range tint.expressions {
			for i, value := range values {
				result[i][channel] += expression[c+1] * value
			}
		}
	}
	for c := range tint.expressions {
		values := [3]float64{result[0][c], result[1][c], result[2][c]}
		for _, value := range values {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return [3][4]float64{}, fmt.Errorf("nonfinite mesh vertex color")
			}
		}
		values, ok := meshLinearClamp(values, tint.output[2*c], tint.output[2*c+1])
		if !ok {
			return result, &UnsupportedError{Feature: "clipped mesh tint range"}
		}
		values, ok = meshLinearClamp(values, 0, 1)
		if !ok {
			return result, &UnsupportedError{Feature: "clipped mesh tint color"}
		}
		for i, value := range values {
			result[i][c] = value
		}
	}
	return result, nil
}

// NewSampler 创建独立的网格采样器，不修改网格或共享函数
// 返回: *MeshSampler 网格采样器
func (g *MeshGradient) NewSampler() *MeshSampler {
	return &MeshSampler{mesh: g}
}

// ValuesAt 插值网格分量并复用完全相同的函数输入，不缓存失败结果
// 入参: patch 网格序号, u 横向参数或第二顶点权重, v 纵向参数或第三顶点权重
// 返回: [4]float64 Space颜色空间分量, error 参数或颜色错误
func (s *MeshSampler) ValuesAt(patch int, u, v float64) ([4]float64, error) {
	if s == nil || s.mesh == nil {
		return [4]float64{}, fmt.Errorf("invalid mesh sampler")
	}
	g := s.mesh
	if g.function == nil {
		return g.ValuesAt(patch, u, v)
	}
	weights, colors, err := g.sourceColorsAt(patch, u, v)
	if err != nil {
		return [4]float64{}, err
	}
	x, err := meshFunctionInput(weights, colors)
	if err != nil {
		return [4]float64{}, err
	}
	if s.entries == nil {
		if s.colorants == nil {
			s.seed = maphash.MakeSeed()
		}
		s.entries = make([]meshSampleEntry, 1024)
	}
	input := math.Float64bits(x)
	entry := &s.entries[maphash.Comparable(s.seed, input)%uint64(len(s.entries))]
	if entry.valid && entry.input == input {
		return entry.values, nil
	}
	values, err := g.functionValues(x)
	if err == nil {
		*entry = meshSampleEntry{input: input, values: values, valid: true}
	}
	return values, err
}

// ColorantValuesAt 复用常见色料函数的精确输入结果，不混用备用颜色缓存
// 入参: patch 网格序号, u 横向参数, v 纵向参数, out 与色料数等长的输出缓冲
// 返回: error 非色料渐变、参数或函数错误，错误时不保证缓冲内容
func (s *MeshSampler) ColorantValuesAt(patch int, u, v float64, out []float64) error {
	if s == nil || s.mesh == nil {
		return fmt.Errorf("invalid mesh sampler")
	}
	g := s.mesh
	space := g.ColorantSpace()
	if space == nil || len(out) != len(space.Names) {
		return fmt.Errorf("invalid mesh colorant component count")
	}
	if g.function == nil || len(out) > 4 {
		return g.ColorantValuesAt(patch, u, v, out)
	}
	weights, colors, err := g.sourceColorsAt(patch, u, v)
	if err != nil {
		return err
	}
	x, err := meshFunctionInput(weights, colors)
	if err != nil {
		return err
	}
	if len(g.function.parts) != len(out) {
		return fmt.Errorf("invalid mesh colorant component count")
	}
	if s.colorants == nil {
		if s.entries == nil {
			s.seed = maphash.MakeSeed()
		}
		s.colorants = make([]meshSampleEntry, 1024)
	}
	input := math.Float64bits(x)
	entry := &s.colorants[maphash.Comparable(s.seed, input)%uint64(len(s.colorants))]
	if entry.valid && entry.input == input {
		copy(out, entry.values[:])
		return nil
	}
	if err := g.function.calculate(x, out); err != nil {
		return err
	}
	if err := clampColorantValues(out); err != nil {
		return err
	}
	*entry = meshSampleEntry{input: input, valid: true}
	copy(entry.values[:], out)
	return nil
}

// linearTintTriangles 沿多专色仿射变换的输入与输出截断边界拆分三角形
// 入参: ctx 取消上下文, triangle 已校验顶点及源分量的三角形
// 返回: []MeshTriangle 使用备用空间分量的独立三角形, error 颜色、几何或取消错误
func (g *MeshGradient) linearTintTriangles(ctx context.Context, triangle MeshTriangle) ([]MeshTriangle, error) {
	tint := g.tint
	polygons := [][]Point{{{0, 0}, {1, 0}, {0, 1}}}
	input := func(point Point, channel int) float64 {
		return meshTriangleValue(point, triangle.Colors[0][channel], triangle.Colors[1][channel], triangle.Colors[2][channel])
	}
	clipped := func(point Point, channel int) float64 {
		value := math.Max(0, math.Min(1, input(point, channel)))
		return math.Max(tint.input[2*channel], math.Min(tint.input[2*channel+1], value))
	}
	for channel := range tint.components {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		used := false
		for _, expression := range tint.expressions {
			used = used || expression[channel+1] != 0
		}
		if !used {
			continue
		}
		low, high := tint.input[2*channel], tint.input[2*channel+1]
		low, high = math.Max(low, math.Min(high, 0)), math.Max(low, math.Min(high, 1))
		if low == high {
			continue
		}
		for _, boundary := range [2]float64{low, high} {
			var err error
			polygons, err = splitMeshTint(ctx, polygons, boundary, func(point Point) float64 { return input(point, channel) })
			if err != nil {
				return nil, err
			}
		}
	}
	for channel, expression := range tint.expressions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		low := math.Max(0, math.Min(1, tint.output[2*channel]))
		high := math.Max(0, math.Min(1, tint.output[2*channel+1]))
		if low == high {
			continue
		}
		for _, boundary := range [2]float64{low, high} {
			var err error
			polygons, err = splitMeshTint(ctx, polygons, boundary, func(point Point) float64 {
				value := expression[0]
				for c, coefficient := range expression[1:] {
					value += coefficient * clipped(point, c)
				}
				return value
			})
			if err != nil {
				return nil, err
			}
		}
	}
	var result []MeshTriangle
	values := make([]float64, tint.components)
	components := g.Space.Components()
	for _, polygon := range polygons {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		points := make([]Point, len(polygon))
		colors := make([][4]float64, len(polygon))
		for i, point := range polygon {
			for c := range values {
				values[c] = input(point, c)
			}
			var err error
			colors[i], err = g.colorValues(values)
			if err != nil {
				return nil, err
			}
			a, b, c := triangle.Points[0], triangle.Points[1], triangle.Points[2]
			points[i] = Point{meshTriangleValue(point, a.X, b.X, c.X), meshTriangleValue(point, a.Y, b.Y, c.Y)}
		}
		for i := 2; i < len(points); i++ {
			a, b, c := points[0], points[i-1], points[i]
			if (b.X-a.X)*(c.Y-a.Y)-(c.X-a.X)*(b.Y-a.Y) == 0 {
				continue
			}
			if len(result) >= maxMeshLinearPolygons {
				return nil, &UnsupportedError{Feature: "piecewise mesh tint complexity"}
			}
			result = append(result, MeshTriangle{
				Points: [3]Point{a, b, c},
				Colors: [3][]float64{colors[0][:components:components], colors[i-1][:components:components], colors[i][:components:components]},
			})
		}
	}
	if len(result) == 0 {
		return nil, &UnsupportedError{Feature: "degenerate piecewise mesh triangle"}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
