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
	"math"
	"os"
	"reflect"
	"slices"
)

// OutlineItem 保存目录标题、显示样式及原始跳转声明，不执行动作
type OutlineItem struct {
	Reference   Reference
	Title       string
	Expanded    bool
	Bold        bool
	Italic      bool
	Color       [3]float64
	Destination Object
	Action      Object
	Dictionary  Dictionary
}

// DestinationTarget 保存左上原点、向右向下坐标中的目标，不依赖窗口或界面
// KeepLeft、KeepTop和KeepZoom保留目标中的空值语义，坐标单位由变换矩阵确定
type DestinationTarget struct {
	Mode                           Name
	Left, Top, Right, Bottom, Zoom float64
	KeepLeft, KeepTop, KeepZoom    bool
}

// DestinationView 保存视口左上位置和缩放率，位置使用未缩放的页面坐标
type DestinationView struct {
	Left, Top, Zoom float64
}

// DestinationViewport 提供目标计算所需的窗口尺寸、当前视图和页面范围
// Width和Height与目标坐标采用相同单位，Zoom为1时不缩放；不包含工具栏或页间距
// PageBounds为变换后的CropBox，不使用MediaBox或界面外框代替
// ContentBounds须由调用方度量，使用变换后的页面坐标，FitB系列不以整页冒充内容范围
type DestinationViewport struct {
	Width, Height float64
	Current       DestinationView
	PageBounds    Rectangle
	ContentBounds *Rectangle
}

// textStringBudget 在单次批量读取中缓存共享间接文本字符串并限制累计解码字节数
type textStringBudget struct {
	limit int64
	used  int64
	cache map[Reference]string
}

// ChoiceOption 保存选择字段的导出值和显示文字
type ChoiceOption struct {
	Value string
	Label string
}

// ChoiceField 保存选择字段当前状态，Options保持文档顺序，Selected为零基索引
type ChoiceField struct {
	Options     []ChoiceOption
	Values      []string
	Selected    []int
	TopIndex    int
	Combo       bool
	Editable    bool
	MultiSelect bool
}

// destinationParameterCount 返回标准显式目标的参数数量
// 入参: mode 目标模式
// 返回: int 参数数量, bool 是否为标准模式
func destinationParameterCount(mode Name) (int, bool) {
	switch mode {
	case "Fit", "FitB":
		return 0, true
	case "FitH", "FitV", "FitBH", "FitBV":
		return 1, true
	case "XYZ":
		return 3, true
	case "FitR":
		return 4, true
	}
	return 0, false
}

// destinationRectangle 检查目标矩形的有限坐标和正面积
// 入参: box 目标矩形
// 返回: bool 范围是否有效
func destinationRectangle(box Rectangle) bool {
	return destinationFinite(box.XMin) && destinationFinite(box.YMin) && destinationFinite(box.XMax) && destinationFinite(box.YMax) && box.XMax > box.XMin && box.YMax > box.YMin && destinationFinite(box.XMax-box.XMin) && destinationFinite(box.YMax-box.YMin)
}

// destinationFinite 检查目标计算数值是否有限
// 入参: value 数值
// 返回: bool 是否为有限值
func destinationFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// newTextStringBudget 创建受流解压上限和十六兆字节双重约束的文本解码预算
// 入参: reader 关联阅读器
// 返回: textStringBudget 文本解码预算
func newTextStringBudget(reader *Reader) textStringBudget {
	return textStringBudget{limit: int64(annotationRichContentLimit(reader))}
}

// WalkOutlines 按先序访问文档目录，包括折叠节点的子项，不限制层级
// 配置Warning时跳过损坏、循环或格式异常的目录根及目录项，保留可访问条目并记录诊断
// 入参: ctx 取消上下文, visit 零基层级和目录项的访问函数
// 返回: error 目录结构、文本、循环、超限、读取、解密、认证或访问错误
func (r *Reader) WalkOutlines(ctx context.Context, visit func(int, OutlineItem) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid outline context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing outline visitor")
	}
	catalog, err := r.catalogDictionary()
	if err != nil {
		return err
	}
	rootRef, value, err := r.resolveIndirect(catalog["Outlines"])
	if err != nil {
		if !r.recoverAuxiliary(err) {
			return err
		}
		return ctx.Err()
	}
	if value == nil {
		return nil
	}
	outlines, ok := value.(Dictionary)
	if !ok || outlines == nil {
		err := fmt.Errorf("invalid outlines dictionary")
		if !r.recoverAuxiliary(err) {
			return err
		}
		return ctx.Err()
	}
	type entry struct {
		object Object
		level  int
	}
	stack := []entry{{outlines["First"], 0}}
	seenRefs := map[Reference]bool{}
	seenDicts := map[uintptr]Dictionary{}
	if rawRoot, ok := catalog["Outlines"].(Reference); ok {
		seenRefs[rawRoot] = true
	}
	if rootRef != (Reference{}) {
		seenRefs[rootRef] = true
	}
	if id := reflect.ValueOf(outlines).Pointer(); id != 0 {
		seenDicts[id] = outlines
	}
	budget := newTextStringBudget(r)
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		next := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if next.object == nil {
			continue
		}
		ref, ok := next.object.(Reference)
		if !ok {
			err := fmt.Errorf("outline item is not indirect")
			if !r.recoverAuxiliary(err) {
				return err
			}
			continue
		}
		if seenRefs[ref] {
			err := fmt.Errorf("repeated outline item")
			if !r.recoverAuxiliary(err) {
				return err
			}
			continue
		}
		seenRefs[ref] = true
		targetRef, value, err := r.resolveIndirect(ref)
		if err != nil {
			if !r.recoverAuxiliary(err) {
				return err
			}
			continue
		}
		if targetRef != ref && seenRefs[targetRef] {
			err := fmt.Errorf("repeated outline item")
			if !r.recoverAuxiliary(err) {
				return err
			}
			continue
		}
		seenRefs[targetRef] = true
		if value == nil {
			continue
		}
		dict, ok := value.(Dictionary)
		if !ok || dict == nil {
			err := fmt.Errorf("invalid outline item")
			if !r.recoverAuxiliary(err) {
				return err
			}
			continue
		}
		if id := reflect.ValueOf(dict).Pointer(); id != 0 {
			if _, exists := seenDicts[id]; exists {
				err := fmt.Errorf("repeated outline item")
				if !r.recoverAuxiliary(err) {
					return err
				}
				continue
			}
			seenDicts[id] = dict
		}
		titleRef, title, err := r.resolveIndirect(dict["Title"])
		if err != nil {
			if !r.recoverAuxiliary(err) {
				return err
			}
			stack = append(stack, entry{dict["Next"], next.level})
			continue
		}
		text, ok := title.(String)
		if !ok {
			err := fmt.Errorf("invalid outline title")
			if !r.recoverAuxiliary(err) {
				return err
			}
			stack = append(stack, entry{dict["Next"], next.level})
			continue
		}
		item := OutlineItem{Reference: targetRef, Dictionary: dict, Destination: dict["Dest"], Action: dict["A"]}
		item.Title, err = budget.decodeString(titleRef, text, "outline")
		if err != nil {
			if !r.recoverAuxiliary(err) {
				return err
			}
			stack = append(stack, entry{dict["Next"], next.level})
			continue
		}
		count, err := r.Resolve(dict["Count"])
		if err != nil {
			if !r.recoverAuxiliary(err) {
				return err
			}
		}
		if count != nil {
			n, ok := count.(Integer)
			if !ok {
				err := fmt.Errorf("invalid outline count")
				if !r.recoverAuxiliary(err) {
					return err
				}
			} else {
				item.Expanded = n > 0
			}
		}
		flags, err := r.Resolve(dict["F"])
		if err != nil {
			if !r.recoverAuxiliary(err) {
				return err
			}
		}
		if flags != nil {
			n, ok := flags.(Integer)
			if !ok || n < 0 {
				err := fmt.Errorf("invalid outline flags")
				if !r.recoverAuxiliary(err) {
					return err
				}
			} else {
				item.Italic, item.Bold = n&1 != 0, n&2 != 0
			}
		}
		color, err := r.Resolve(dict["C"])
		if err != nil {
			if !r.recoverAuxiliary(err) {
				return err
			}
		}
		if color != nil {
			values, err := r.numberArray(color, 3)
			if err != nil {
				if !r.recoverAuxiliary(err) {
					return err
				}
			} else {
				var rgb [3]float64
				valid := true
				for i, v := range values {
					if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
						err := fmt.Errorf("invalid outline color")
						if !r.recoverAuxiliary(err) {
							return err
						}
						valid = false
						break
					}
					rgb[i] = v
				}
				if valid {
					item.Color = rgb
				}
			}
		}
		if err := visit(next.level, item); err != nil {
			return err
		}
		stack = append(stack, entry{dict["Next"], next.level}, entry{dict["First"], next.level + 1})
	}
	return ctx.Err()
}

// Transform 变换已解析的目标坐标，保留空坐标和缩放语义
// 入参: matrix 到新页面坐标的轴对齐可逆变换
// 返回: DestinationTarget 新目标, error 目标或变换错误
func (d DestinationTarget) Transform(matrix Matrix) (DestinationTarget, error) {
	value := func(number float64, keep bool) Object {
		if keep {
			return nil
		}
		return Real(number)
	}
	source := Destination{Mode: d.Mode}
	switch d.Mode {
	case "XYZ":
		source.Parameters = Array{value(d.Left, d.KeepLeft), value(d.Top, d.KeepTop), value(d.Zoom, d.KeepZoom)}
	case "FitH", "FitBH":
		source.Parameters = Array{value(d.Top, d.KeepTop)}
	case "FitV", "FitBV":
		source.Parameters = Array{value(d.Left, d.KeepLeft)}
	case "FitR":
		source.Parameters = Array{Real(d.Left), Real(d.Top), Real(d.Right), Real(d.Bottom)}
	}
	return source.Transform(matrix)
}

// Constrain 将视图限制在目标页面的可展示范围，不修改原始目标
// 页面小于视口时居中；这是调用方选择的显示边界策略，不属于PDF目标语义
// 入参: viewport 与视图采用相同坐标单位的窗口及页面范围
// 返回: DestinationView 限定后的视图, error 无效范围或缩放
func (v DestinationView) Constrain(viewport DestinationViewport) (DestinationView, error) {
	if !destinationRectangle(viewport.PageBounds) || !destinationFinite(viewport.Width) || !destinationFinite(viewport.Height) || viewport.Width <= 0 || viewport.Height <= 0 || !destinationFinite(v.Left) || !destinationFinite(v.Top) || !destinationFinite(v.Zoom) || v.Zoom <= 0 {
		return DestinationView{}, fmt.Errorf("%w: display bounds", ErrInvalidDestination)
	}
	width, height := viewport.Width/v.Zoom, viewport.Height/v.Zoom
	if !destinationFinite(width) || !destinationFinite(height) {
		return DestinationView{}, fmt.Errorf("%w: display extent overflow", ErrInvalidDestination)
	}
	limit := func(position, minimum, maximum, extent float64) float64 {
		if maximum-minimum <= extent {
			return minimum + (maximum-minimum-extent)/2
		}
		return math.Max(minimum, math.Min(maximum-extent, position))
	}
	v.Left = limit(v.Left, viewport.PageBounds.XMin, viewport.PageBounds.XMax, width)
	v.Top = limit(v.Top, viewport.PageBounds.YMin, viewport.PageBounds.YMax, height)
	if !destinationFinite(v.Left) || !destinationFinite(v.Top) {
		return DestinationView{}, fmt.Errorf("%w: display position overflow", ErrInvalidDestination)
	}
	return v, nil
}

// Transform 将PDF目标转换到左上原点坐标，支持缩放、平移和直角旋转，保留空值
// 入参: matrix 从PDF默认用户空间到目标页面坐标的轴对齐可逆变换
// 返回: DestinationTarget 变换后的目标, error 模式、参数或变换错误
func (d Destination) Transform(matrix Matrix) (DestinationTarget, error) {
	count, ok := destinationParameterCount(d.Mode)
	if !ok || len(d.Parameters) != count {
		return DestinationTarget{}, fmt.Errorf("%w: mode or parameter count", ErrInvalidDestination)
	}
	for _, value := range matrix {
		if !destinationFinite(value) {
			return DestinationTarget{}, fmt.Errorf("%w: nonfinite transform", ErrInvalidDestination)
		}
	}
	swapped := matrix[0] == 0 && matrix[3] == 0 && matrix[1] != 0 && matrix[2] != 0
	if !swapped && !(matrix[1] == 0 && matrix[2] == 0 && matrix[0] != 0 && matrix[3] != 0) {
		return DestinationTarget{}, fmt.Errorf("%w: nonorthogonal transform", ErrInvalidDestination)
	}
	var values [4]float64
	var retained [4]bool
	for index, object := range d.Parameters {
		switch value := object.(type) {
		case nil:
			if d.Mode == "FitR" {
				return DestinationTarget{}, fmt.Errorf("%w: null rectangle parameter", ErrInvalidDestination)
			}
			retained[index] = true
		case Integer:
			values[index] = float64(value)
		case Real:
			values[index] = float64(value)
		default:
			return DestinationTarget{}, fmt.Errorf("%w: numeric parameter", ErrInvalidDestination)
		}
		if !destinationFinite(values[index]) || d.Mode == "XYZ" && index == 2 && values[index] < 0 {
			return DestinationTarget{}, fmt.Errorf("%w: parameter range", ErrInvalidDestination)
		}
	}
	result := DestinationTarget{Mode: d.Mode}
	switch d.Mode {
	case "XYZ":
		point := matrix.Apply(Point{X: values[0], Y: values[1]})
		result.Left, result.Top, result.Zoom = point.X, point.Y, values[2]
		result.KeepLeft, result.KeepTop, result.KeepZoom = retained[0], retained[1], retained[2] || values[2] == 0
		if swapped {
			result.KeepLeft, result.KeepTop = retained[1], retained[0]
		}
	case "FitH", "FitV", "FitBH", "FitBV":
		horizontal := d.Mode == "FitH" || d.Mode == "FitBH"
		point := Point{X: values[0]}
		if horizontal {
			point = Point{Y: values[0]}
		}
		point = matrix.Apply(point)
		if swapped {
			switch d.Mode {
			case "FitH":
				result.Mode = "FitV"
			case "FitV":
				result.Mode = "FitH"
			case "FitBH":
				result.Mode = "FitBV"
			case "FitBV":
				result.Mode = "FitBH"
			}
			horizontal = !horizontal
		}
		if horizontal {
			result.Top, result.KeepTop = point.Y, retained[0]
		} else {
			result.Left, result.KeepLeft = point.X, retained[0]
		}
	case "FitR":
		a := matrix.Apply(Point{X: values[0], Y: values[1]})
		b := matrix.Apply(Point{X: values[2], Y: values[3]})
		result.Left, result.Top = math.Min(a.X, b.X), math.Min(a.Y, b.Y)
		result.Right, result.Bottom = math.Max(a.X, b.X), math.Max(a.Y, b.Y)
	}
	for _, value := range []float64{result.Left, result.Top, result.Right, result.Bottom} {
		if !destinationFinite(value) {
			return DestinationTarget{}, fmt.Errorf("%w: transformed coordinate overflow", ErrInvalidDestination)
		}
	}
	return result, nil
}

// View 按PDF目标语义计算定位与缩放，不限制滚动范围或执行跳转
// 入参: viewport 当前窗口、视图和内容度量
// 返回: DestinationView 新视图, error 无效范围、缺少内容度量或计算溢出
func (d DestinationTarget) View(viewport DestinationViewport) (DestinationView, error) {
	if _, ok := destinationParameterCount(d.Mode); !ok {
		return DestinationView{}, fmt.Errorf("%w: unknown mode", ErrInvalidDestination)
	}
	for _, value := range []float64{viewport.Width, viewport.Height, viewport.Current.Left, viewport.Current.Top, viewport.Current.Zoom, d.Left, d.Top, d.Right, d.Bottom, d.Zoom} {
		if !destinationFinite(value) {
			return DestinationView{}, fmt.Errorf("%w: nonfinite viewport", ErrInvalidDestination)
		}
	}
	if viewport.Width <= 0 || viewport.Height <= 0 || viewport.Current.Zoom <= 0 || d.Zoom < 0 || !destinationRectangle(viewport.PageBounds) {
		return DestinationView{}, fmt.Errorf("%w: viewport range", ErrInvalidDestination)
	}
	box := viewport.PageBounds
	if d.Mode == "FitB" || d.Mode == "FitBH" || d.Mode == "FitBV" {
		if viewport.ContentBounds == nil || !destinationRectangle(*viewport.ContentBounds) {
			return DestinationView{}, fmt.Errorf("%w: content bounds required", ErrInvalidDestination)
		}
		content := *viewport.ContentBounds
		box = Rectangle{math.Max(box.XMin, content.XMin), math.Max(box.YMin, content.YMin), math.Min(box.XMax, content.XMax), math.Min(box.YMax, content.YMax)}
		if !destinationRectangle(box) {
			return DestinationView{}, fmt.Errorf("%w: empty visible content bounds", ErrInvalidDestination)
		}
	} else if d.Mode == "FitR" {
		box = Rectangle{d.Left, d.Top, d.Right, d.Bottom}
		if !destinationRectangle(box) {
			return DestinationView{}, fmt.Errorf("%w: empty target rectangle", ErrInvalidDestination)
		}
	}
	result := viewport.Current
	switch d.Mode {
	case "XYZ":
		if !d.KeepLeft {
			result.Left = d.Left
		}
		if !d.KeepTop {
			result.Top = d.Top
		}
		if !d.KeepZoom && d.Zoom != 0 {
			result.Zoom = d.Zoom
		}
	case "FitH", "FitBH":
		result.Zoom, result.Left = viewport.Width/(box.XMax-box.XMin), box.XMin
		if !d.KeepTop {
			result.Top = d.Top
		}
	case "FitV", "FitBV":
		result.Zoom, result.Top = viewport.Height/(box.YMax-box.YMin), box.YMin
		if !d.KeepLeft {
			result.Left = d.Left
		}
	default:
		result.Zoom = math.Min(viewport.Width/(box.XMax-box.XMin), viewport.Height/(box.YMax-box.YMin))
		result.Left = box.XMin + ((box.XMax-box.XMin)-viewport.Width/result.Zoom)/2
		result.Top = box.YMin + ((box.YMax-box.YMin)-viewport.Height/result.Zoom)/2
	}
	if !destinationFinite(result.Left) || !destinationFinite(result.Top) || !destinationFinite(result.Zoom) || result.Zoom <= 0 {
		return DestinationView{}, fmt.Errorf("%w: viewport calculation overflow", ErrInvalidDestination)
	}
	return result, nil
}

// WalkNameTree 按节点顺序访问名称树，名称保留原始字节，值不预先解析
// 配置Warning时诊断直接子字典、重复键及重复节点，重复节点仅访问一次
// 入参: ctx 取消上下文, root 名称树根, visit 名称和值的访问函数
// 返回: error 结构、重复名称、循环或访问错误
func (r *Reader) WalkNameTree(ctx context.Context, root Object, visit func(string, Object) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid name tree context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing name tree visitor")
	}
	if root == nil {
		return nil
	}
	seen := map[Reference]bool{}
	dictionaries := map[uintptr]Dictionary{}
	names := map[string]bool{}
	stack := []Array{{root}}
	isRoot := true
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		top := &stack[len(stack)-1]
		if len(*top) == 0 {
			stack = stack[:len(stack)-1]
			continue
		}
		object := (*top)[0]
		*top = (*top)[1:]
		if ref, ok := object.(Reference); ok {
			if seen[ref] {
				err := fmt.Errorf("repeated name tree node")
				if !r.recoverAuxiliary(err) {
					return err
				}
				continue
			}
			seen[ref] = true
		}
		value, err := r.Resolve(object)
		if err != nil {
			return err
		}
		if isRoot {
			isRoot = false
			if value == nil {
				return nil
			}
		}
		node, ok := value.(Dictionary)
		if !ok {
			return fmt.Errorf("invalid name tree node")
		}
		identity := reflect.ValueOf(node).Pointer()
		if _, seen := dictionaries[identity]; seen {
			err := fmt.Errorf("repeated name tree node")
			if !r.recoverAuxiliary(err) {
				return err
			}
			continue
		}
		dictionaries[identity] = node
		value, err = r.Resolve(node["Names"])
		if err != nil {
			return err
		}
		if value != nil {
			pairs, ok := value.(Array)
			if !ok || len(pairs)%2 != 0 {
				return fmt.Errorf("invalid name tree pairs")
			}
			for i := 0; i < len(pairs); i += 2 {
				if err := ctx.Err(); err != nil {
					return err
				}
				value, err := r.Resolve(pairs[i])
				if err != nil {
					return err
				}
				name, ok := value.(String)
				if !ok {
					return fmt.Errorf("invalid name tree key")
				}
				key := string(name)
				if names[key] {
					err := fmt.Errorf("duplicate name tree key")
					if !r.recoverAuxiliary(err) {
						return err
					}
				}
				names[key] = true
				if err := visit(key, pairs[i+1]); err != nil {
					return err
				}
			}
		}
		value, err = r.Resolve(node["Kids"])
		if err != nil {
			return err
		}
		if value != nil {
			kids, ok := value.(Array)
			if !ok {
				return fmt.Errorf("invalid name tree children")
			}
			for _, kid := range kids {
				if _, ok := kid.(Reference); !ok {
					err := fmt.Errorf("name tree child is not indirect")
					if _, direct := kid.(Dictionary); !direct || !r.recoverAuxiliary(err) {
						return err
					}
				}
			}
			stack = append(stack, kids)
		}
	}
	return ctx.Err()
}

// WalkNumberTree 按节点顺序访问数字树并验证键递增，值不预先解析
// 配置Warning时诊断直接子字典、键顺序和Limits错误，保留访问顺序及所有键值
// 入参: ctx 取消上下文, root 数字树根, visit 数字键和值的访问函数
// 返回: error 结构、重复键、循环或访问错误
func (r *Reader) WalkNumberTree(ctx context.Context, root Object, visit func(int64, Object) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid number tree context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing number tree visitor")
	}
	if root == nil {
		return nil
	}
	type frame struct {
		object      Object
		kids        Array
		next        int
		entered     bool
		first       int64
		last        int64
		hasKeys     bool
		limits      [2]int64
		validLimits bool
	}
	stack := []frame{{object: root}}
	seen := make(map[Reference]bool)
	dictionaries := make(map[uintptr]Dictionary)
	var previous int64
	hasPrevious := false
	isRoot := true
	for len(stack) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := &stack[len(stack)-1]
		if current.entered {
			if current.next < len(current.kids) {
				object := current.kids[current.next]
				current.next++
				if _, ok := object.(Reference); !ok {
					err := fmt.Errorf("number tree child is not indirect")
					if _, direct := object.(Dictionary); !direct || !r.recoverAuxiliary(err) {
						return err
					}
				}
				stack = append(stack, frame{object: object})
				continue
			}
			if len(stack) > 1 {
				if !current.hasKeys || current.validLimits && current.limits != [2]int64{current.first, current.last} {
					err := fmt.Errorf("number tree limits do not match keys")
					if !r.recoverAuxiliary(err) {
						return err
					}
				}
				parent := &stack[len(stack)-2]
				if current.hasKeys {
					if !parent.hasKeys {
						parent.first, parent.hasKeys = current.first, true
					}
					parent.last = current.last
				}
			}
			stack = stack[:len(stack)-1]
			continue
		}
		object := current.object
		if ref, ok := object.(Reference); ok {
			if seen[ref] {
				err := fmt.Errorf("repeated number tree node")
				if !r.recoverAuxiliary(err) {
					return err
				}
				stack = stack[:len(stack)-1]
				continue
			}
			seen[ref] = true
		}
		value, err := r.Resolve(object)
		if err != nil {
			return err
		}
		if isRoot {
			isRoot = false
			if value == nil {
				return nil
			}
		}
		node, ok := value.(Dictionary)
		if !ok {
			return fmt.Errorf("invalid number tree node")
		}
		identity := reflect.ValueOf(node).Pointer()
		if _, seen := dictionaries[identity]; seen {
			err := fmt.Errorf("repeated number tree node")
			if !r.recoverAuxiliary(err) {
				return err
			}
			stack = stack[:len(stack)-1]
			continue
		}
		dictionaries[identity] = node
		value, err = r.Resolve(node["Limits"])
		if err != nil {
			return err
		}
		if len(stack) == 1 {
			if value != nil {
				err := fmt.Errorf("number tree root contains limits")
				if !r.recoverAuxiliary(err) {
					return err
				}
			}
		} else {
			limits, ok := value.(Array)
			if !ok || len(limits) != 2 {
				err := fmt.Errorf("invalid number tree limits")
				if !r.recoverAuxiliary(err) {
					return err
				}
				limits = nil
			}
			current.validLimits = len(limits) == 2
			for index, object := range limits {
				value, err := r.Resolve(object)
				if err != nil {
					return err
				}
				key, ok := value.(Integer)
				if !ok {
					err := fmt.Errorf("invalid number tree limit key")
					if !r.recoverAuxiliary(err) {
						return err
					}
					current.validLimits = false
					continue
				}
				current.limits[index] = int64(key)
			}
			if current.validLimits && current.limits[0] > current.limits[1] {
				err := fmt.Errorf("invalid number tree limits order")
				if !r.recoverAuxiliary(err) {
					return err
				}
				current.validLimits = false
			}
		}
		pairs, err := r.Resolve(node["Nums"])
		if err != nil {
			return err
		}
		kids, err := r.Resolve(node["Kids"])
		if err != nil {
			return err
		}
		if (pairs == nil) == (kids == nil) {
			return fmt.Errorf("number tree node requires pairs or children")
		}
		if pairs != nil {
			array, ok := pairs.(Array)
			if !ok || len(array)%2 != 0 {
				return fmt.Errorf("invalid number tree pairs")
			}
			for i := 0; i < len(array); i += 2 {
				if err := ctx.Err(); err != nil {
					return err
				}
				value, err := r.Resolve(array[i])
				if err != nil {
					return err
				}
				key, ok := value.(Integer)
				if !ok {
					return fmt.Errorf("invalid number tree key")
				}
				if hasPrevious && int64(key) <= previous {
					err := fmt.Errorf("invalid number tree key order")
					if !r.recoverAuxiliary(err) {
						return err
					}
				}
				previous, hasPrevious = int64(key), true
				if !current.hasKeys {
					current.first, current.hasKeys = int64(key), true
				}
				current.last = int64(key)
				if err := visit(int64(key), array[i+1]); err != nil {
					return err
				}
			}
		}
		if kids != nil {
			array, ok := kids.(Array)
			if !ok {
				return fmt.Errorf("invalid number tree children")
			}
			current.kids = array
		}
		current.entered = true
	}
	return ctx.Err()
}

// LookupNumberTree 按整数键在数字树中二分查找对应条目，值不预先解析
// 遵循ISO 32000升序Nums与Limits剪枝，兼容邻接重叠Limits及命中无Limits子节点回退
// 配置Warning时跳过重复节点，并在探测到键序或Limits违序、无效键或损坏子树时记录诊断并回退顺序查找
// 入参: ctx 取消上下文, root 数字树根, key 目标整数键
// 返回: Object 命中值, bool 是否命中, error 结构、循环或取消错误
func (r *Reader) LookupNumberTree(ctx context.Context, root Object, key int64) (Object, bool, error) {
	if r == nil || ctx == nil {
		return nil, false, fmt.Errorf("invalid number tree context")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if r.isClosed() {
		return nil, false, os.ErrClosed
	}
	seenRefs := make(map[Reference]bool)
	seenDicts := make(map[uintptr]Dictionary)
	return r.lookupNumberTreeNode(ctx, root, key, 0, seenRefs, seenDicts)
}

// lookupNumberTreeNode 递归查找数字树节点，优先按Limits剪枝与二分定位
// 入参: ctx 取消上下文, node 当前节点对象, key 目标整数键, depth 递归深度, seenRefs 已访问引用, seenDicts 已访问字典
// 返回: Object 命中值, bool 是否命中, error 结构、循环或取消错误
func (r *Reader) lookupNumberTreeNode(ctx context.Context, node Object, key int64, depth int, seenRefs map[Reference]bool, seenDicts map[uintptr]Dictionary) (Object, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if depth > 64 {
		return nil, false, fmt.Errorf("number tree depth exceeded")
	}
	if ref, ok := node.(Reference); ok {
		if seenRefs[ref] {
			err := fmt.Errorf("repeated number tree node")
			if !r.recoverAuxiliary(err) {
				return nil, false, err
			}
			return nil, false, nil
		}
		seenRefs[ref] = true
	}
	resolved, err := r.Resolve(node)
	if err != nil {
		return nil, false, err
	}
	if resolved == nil {
		return nil, false, nil
	}
	dict, ok := resolved.(Dictionary)
	if !ok {
		return nil, false, fmt.Errorf("invalid number tree node")
	}
	identity := reflect.ValueOf(dict).Pointer()
	if _, exists := seenDicts[identity]; exists {
		err := fmt.Errorf("repeated number tree node")
		if !r.recoverAuxiliary(err) {
			return nil, false, err
		}
		return nil, false, nil
	}
	seenDicts[identity] = dict
	var nodeLo, nodeHi int64
	nodeHasLimits := false
	if depth > 0 {
		var err error
		nodeLo, nodeHi, nodeHasLimits, err = r.numberTreeLimits(dict["Limits"])
		if err != nil {
			return nil, false, err
		}
		if nodeHasLimits && (key < nodeLo || key > nodeHi) {
			return nil, false, nil
		}
	}
	if numsObj := dict["Nums"]; numsObj != nil {
		numsVal, err := r.Resolve(numsObj)
		if err != nil {
			return nil, false, err
		}
		if numsVal != nil {
			nums, ok := numsVal.(Array)
			if !ok || len(nums)%2 != 0 {
				return nil, false, fmt.Errorf("invalid number tree pairs")
			}
			if pairs := len(nums) / 2; pairs > 0 {
				low, high := 0, pairs-1
				var lowerKey, upperKey int64
				hasLower, hasUpper := false, false
				ordered, orderViolation := true, false
				for low <= high {
					if err := ctx.Err(); err != nil {
						return nil, false, err
					}
					mid := (low + high) / 2
					keyVal, err := r.Resolve(nums[mid*2])
					if err != nil {
						if !r.recoverAuxiliary(err) {
							return nil, false, err
						}
						ordered = false
						break
					}
					keyInt, ok := keyVal.(Integer)
					if !ok {
						if err := fmt.Errorf("invalid number tree key"); !r.recoverAuxiliary(err) {
							return nil, false, err
						}
						ordered = false
						break
					}
					current := int64(keyInt)
					if r.warning != nil && (hasLower && current <= lowerKey || hasUpper && current >= upperKey || nodeHasLimits && (current < nodeLo || current > nodeHi)) {
						ordered, orderViolation = false, true
						break
					}
					if current == key {
						return nums[mid*2+1], true, nil
					}
					if current < key {
						lowerKey, hasLower = current, true
						low = mid + 1
					} else {
						upperKey, hasUpper = current, true
						high = mid - 1
					}
				}
				if ordered && r.warning != nil && pairs > 1 {
					probes := [8]int{0, 1, high - 1, high, low, low + 1, pairs - 2, pairs - 1}
					var prev int64
					hasPrev, lastIdx := false, -1
					for _, idx := range probes {
						if idx < 0 || idx >= pairs || idx <= lastIdx {
							continue
						}
						lastIdx = idx
						if err := ctx.Err(); err != nil {
							return nil, false, err
						}
						keyVal, err := r.Resolve(nums[idx*2])
						if err != nil {
							if isFatalReaderError(err) {
								return nil, false, err
							}
							continue
						}
						keyInt, ok := keyVal.(Integer)
						if !ok {
							r.recoverAuxiliary(fmt.Errorf("invalid number tree key"))
							ordered = false
							break
						}
						current := int64(keyInt)
						if hasPrev && current <= prev || nodeHasLimits && (current < nodeLo || current > nodeHi) {
							ordered, orderViolation = false, true
							break
						}
						prev, hasPrev = current, true
						if current == key {
							r.recoverAuxiliary(fmt.Errorf("invalid number tree key order"))
							return nums[idx*2+1], true, nil
						}
					}
				}
				if !ordered {
					var previous int64
					hasPrevious, reportedOrder := false, orderViolation
					if reportedOrder {
						r.recoverAuxiliary(fmt.Errorf("invalid number tree key order"))
					}
					for i := 0; i+1 < len(nums); i += 2 {
						if err := ctx.Err(); err != nil {
							return nil, false, err
						}
						keyVal, err := r.Resolve(nums[i])
						if err != nil {
							if isFatalReaderError(err) {
								return nil, false, err
							}
							continue
						}
						keyInt, ok := keyVal.(Integer)
						if !ok {
							continue
						}
						current := int64(keyInt)
						if hasPrevious && current <= previous && !reportedOrder {
							r.recoverAuxiliary(fmt.Errorf("invalid number tree key order"))
							reportedOrder = true
						}
						previous, hasPrevious = current, true
						if current == key {
							return nums[i+1], true, nil
						}
					}
				}
			}
		}
	}
	if kidsObj := dict["Kids"]; kidsObj != nil {
		kidsVal, err := r.Resolve(kidsObj)
		if err != nil {
			return nil, false, err
		}
		if kidsVal != nil {
			kids, ok := kidsVal.(Array)
			if !ok {
				return nil, false, fmt.Errorf("invalid number tree children")
			}
			if len(kids) != 0 {
				low, high := 0, len(kids)-1
				var lowerLo, lowerHi, upperLo, upperHi, probedLo, probedHi int64
				hasLower, hasUpper := false, false
				ordered, orderViolation := true, false
				probed := -1
				var tried map[int]bool
				markTried := func(idx int) {
					if tried == nil {
						tried = make(map[int]bool)
					}
					tried[idx] = true
				}
				for low <= high {
					if err := ctx.Err(); err != nil {
						return nil, false, err
					}
					mid := (low + high) / 2
					kidVal, err := r.Resolve(kids[mid])
					if err != nil {
						if !r.recoverAuxiliary(err) {
							return nil, false, err
						}
						ordered = false
						break
					}
					kidDict, ok := kidVal.(Dictionary)
					if !ok {
						ordered = false
						break
					}
					lo, hi, hasLimits, err := r.numberTreeLimits(kidDict["Limits"])
					if err != nil {
						if !r.recoverAuxiliary(err) {
							return nil, false, err
						}
						ordered = false
						break
					}
					if !hasLimits {
						ordered = false
						break
					}
					if r.warning != nil && (hasLower && (lo < lowerLo || hi < lowerHi) || hasUpper && (lo > upperLo || hi > upperHi) || nodeHasLimits && (lo < nodeLo || hi > nodeHi)) {
						ordered, orderViolation = false, true
						break
					}
					if key < lo {
						upperLo, upperHi, hasUpper = lo, hi, true
						high = mid - 1
					} else if key > hi {
						lowerLo, lowerHi, hasLower = lo, hi, true
						low = mid + 1
					} else {
						probed, probedLo, probedHi = mid, lo, hi
						markTried(mid)
						val, found, err := r.lookupNumberTreeNode(ctx, kids[mid], key, depth+1, seenRefs, seenDicts)
						if found {
							return val, true, nil
						}
						if err != nil {
							if !r.recoverAuxiliary(err) {
								return nil, false, err
							}
							ordered = false
						}
						break
					}
				}
				if ordered {
					leftEnd := high
					refLo, refHi, hasRef := upperLo, upperHi, hasUpper
					if probed >= 0 {
						leftEnd = probed - 1
						refLo, refHi, hasRef = probedLo, probedHi, true
					}
					for i := leftEnd; i >= 0; i-- {
						if err := ctx.Err(); err != nil {
							return nil, false, err
						}
						sibVal, err := r.Resolve(kids[i])
						if err != nil {
							if !r.recoverAuxiliary(err) {
								return nil, false, err
							}
							ordered = false
							break
						}
						sibDict, ok := sibVal.(Dictionary)
						if !ok {
							ordered = false
							break
						}
						slo, shi, has, err := r.numberTreeLimits(sibDict["Limits"])
						if err != nil {
							if !r.recoverAuxiliary(err) {
								return nil, false, err
							}
							ordered = false
							break
						}
						if !has {
							ordered = false
							break
						}
						if r.warning != nil && (hasRef && (slo > refLo || shi > refHi) || nodeHasLimits && (slo < nodeLo || shi > nodeHi)) {
							ordered, orderViolation = false, true
							break
						}
						refLo, refHi, hasRef = slo, shi, true
						if key > shi {
							break
						}
						if key >= slo {
							markTried(i)
							val, found, err := r.lookupNumberTreeNode(ctx, kids[i], key, depth+1, seenRefs, seenDicts)
							if found {
								return val, true, nil
							}
							if err != nil {
								if !r.recoverAuxiliary(err) {
									return nil, false, err
								}
								ordered = false
								break
							}
						}
					}
				}
				if ordered && probed >= 0 {
					refLo, refHi := probedLo, probedHi
					for i := probed + 1; i < len(kids); i++ {
						if err := ctx.Err(); err != nil {
							return nil, false, err
						}
						sibVal, err := r.Resolve(kids[i])
						if err != nil {
							if !r.recoverAuxiliary(err) {
								return nil, false, err
							}
							ordered = false
							break
						}
						sibDict, ok := sibVal.(Dictionary)
						if !ok {
							ordered = false
							break
						}
						slo, shi, has, err := r.numberTreeLimits(sibDict["Limits"])
						if err != nil {
							if !r.recoverAuxiliary(err) {
								return nil, false, err
							}
							ordered = false
							break
						}
						if !has {
							ordered = false
							break
						}
						if r.warning != nil && (slo < refLo || shi < refHi || nodeHasLimits && (slo < nodeLo || shi > nodeHi)) {
							ordered, orderViolation = false, true
							break
						}
						refLo, refHi = slo, shi
						if key < slo {
							break
						}
						if key <= shi {
							markTried(i)
							val, found, err := r.lookupNumberTreeNode(ctx, kids[i], key, depth+1, seenRefs, seenDicts)
							if found {
								return val, true, nil
							}
							if err != nil {
								if !r.recoverAuxiliary(err) {
									return nil, false, err
								}
								ordered = false
								break
							}
						}
					}
				}
				if ordered && r.warning != nil && len(kids) > 1 {
					anchor := high
					if probed >= 0 {
						anchor = probed
					}
					probes := [8]int{0, 1, anchor - 1, anchor, anchor + 1, anchor + 2, len(kids) - 2, len(kids) - 1}
					var prevLo, prevHi int64
					hasPrev, lastIdx := false, -1
					for _, idx := range probes {
						if idx < 0 || idx >= len(kids) || idx <= lastIdx {
							continue
						}
						lastIdx = idx
						if err := ctx.Err(); err != nil {
							return nil, false, err
						}
						kidVal, err := r.Resolve(kids[idx])
						if err != nil {
							if isFatalReaderError(err) {
								return nil, false, err
							}
							continue
						}
						kidDict, ok := kidVal.(Dictionary)
						if !ok {
							continue
						}
						lo, hi, has, err := r.numberTreeLimits(kidDict["Limits"])
						if err != nil {
							if isFatalReaderError(err) {
								return nil, false, err
							}
							continue
						}
						if !has {
							ordered = false
							break
						}
						if hasPrev && (lo < prevLo || hi < prevHi) || nodeHasLimits && (lo < nodeLo || hi > nodeHi) || !tried[idx] && key >= lo && key <= hi {
							ordered, orderViolation = false, true
							break
						}
						prevLo, prevHi, hasPrev = lo, hi, true
					}
				}
				if !ordered {
					if r.warning == nil {
						for i, kid := range kids {
							if tried[i] {
								continue
							}
							val, found, err := r.lookupNumberTreeNode(ctx, kid, key, depth+1, seenRefs, seenDicts)
							if err != nil || found {
								return val, found, err
							}
						}
					} else {
						var prevLo, prevHi int64
						hasPrev, reportedOrder := false, orderViolation
						if reportedOrder {
							r.recoverAuxiliary(fmt.Errorf("invalid number tree key order"))
						}
						for i, kid := range kids {
							if err := ctx.Err(); err != nil {
								return nil, false, err
							}
							kidVal, err := r.Resolve(kid)
							if err != nil {
								if isFatalReaderError(err) {
									return nil, false, err
								}
								continue
							}
							kidDict, ok := kidVal.(Dictionary)
							if !ok {
								continue
							}
							lo, hi, has, err := r.numberTreeLimits(kidDict["Limits"])
							if err != nil {
								if isFatalReaderError(err) {
									return nil, false, err
								}
								continue
							}
							if has {
								if hasPrev && (lo < prevLo || hi < prevHi) && !reportedOrder {
									r.recoverAuxiliary(fmt.Errorf("invalid number tree key order"))
									reportedOrder = true
								}
								prevLo, prevHi, hasPrev = lo, hi, true
								if key < lo || key > hi {
									continue
								}
							}
							if tried[i] {
								continue
							}
							val, found, err := r.lookupNumberTreeNode(ctx, kid, key, depth+1, seenRefs, seenDicts)
							if err != nil {
								if isFatalReaderError(err) {
									return nil, false, err
								}
								continue
							}
							if found {
								return val, true, nil
							}
						}
					}
				}
			}
		}
	}
	return nil, false, nil
}

// numberTreeLimits 解析数字树节点的Limits上下界
// 入参: obj Limits对象
// 返回: int64 下界, int64 上界, bool 是否有效, error 解析错误
func (r *Reader) numberTreeLimits(obj Object) (int64, int64, bool, error) {
	if obj == nil {
		return 0, 0, false, nil
	}
	val, err := r.Resolve(obj)
	if err != nil {
		return 0, 0, false, err
	}
	arr, ok := val.(Array)
	if !ok || len(arr) != 2 {
		return 0, 0, false, nil
	}
	loVal, err := r.Resolve(arr[0])
	if err != nil {
		return 0, 0, false, err
	}
	hiVal, err := r.Resolve(arr[1])
	if err != nil {
		return 0, 0, false, err
	}
	lo, okLo := loVal.(Integer)
	hi, okHi := hiVal.(Integer)
	if !okLo || !okHi || lo > hi {
		return 0, 0, false, nil
	}
	return int64(lo), int64(hi), true, nil
}

// WalkEmbeddedFiles 枚举文档名称树中的附件，不解码数据、不读取外部文件
// 入参: ctx 取消上下文, visit 名称树原始键和文件说明的访问函数
// 返回: error 名称树、文件说明、超限或访问错误
func (r *Reader) WalkEmbeddedFiles(ctx context.Context, visit func(string, FileSpecification) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid embedded files context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing embedded files visitor")
	}
	catalog, err := r.catalogDictionary()
	if err != nil {
		return err
	}
	value, err := r.Resolve(catalog["Names"])
	if err != nil || value == nil {
		return err
	}
	names, ok := value.(Dictionary)
	if !ok {
		return fmt.Errorf("invalid names dictionary")
	}
	budget := newTextStringBudget(r)
	return r.WalkNameTree(ctx, names["EmbeddedFiles"], func(name string, object Object) error {
		file, err := r.readFileSpecificationContext(ctx, object, &budget, "embedded file")
		if err != nil {
			return err
		}
		return visit(name, file)
	})
}

// catalogDictionary 读取目录字典，不执行目录中的动作
// 返回: Dictionary 目录, error 结构错误
func (r *Reader) catalogDictionary() (Dictionary, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	value, err := r.Resolve(r.Trailer["Root"])
	if err != nil {
		return nil, err
	}
	catalog, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid catalog")
	}
	return catalog, nil
}

// consume 累计逻辑文本字节数，超过上限时返回超限错误
// 入参: size 新增字节数, label 场景描述
// 返回: error 超限错误
func (b *textStringBudget) consume(size int64, label string) error {
	if size < 0 || size > b.limit-b.used {
		return fmt.Errorf("%w: %s text size limit exceeded", ErrStreamLimitExceeded, label)
	}
	b.used += size
	return nil
}

// decodeString 按间接引用复用已解码文本字符串并执行字节预算控制
// 入参: ref 文本对象最终间接引用, data 原始PDF字符串, label 场景描述
// 返回: string 解码文本, error 解码或超限错误
func (b *textStringBudget) decodeString(ref Reference, data String, label string) (string, error) {
	if ref != (Reference{}) {
		if cached, ok := b.cache[ref]; ok {
			if err := b.consume(int64(len(cached)), label); err != nil {
				return "", err
			}
			return cached, nil
		}
	}
	if len(data) > 3 && int64((len(data)-3)/2) > b.limit-b.used {
		return "", fmt.Errorf("%w: %s text size limit exceeded", ErrStreamLimitExceeded, label)
	}
	text, err := DecodeTextString(data)
	if err != nil {
		return "", err
	}
	if err := b.consume(int64(len(text)), label); err != nil {
		return "", err
	}
	if ref != (Reference{}) {
		if b.cache == nil {
			b.cache = make(map[Reference]string)
		}
		b.cache[ref] = text
	}
	return text, nil
}

// ReadChoiceField 读取选择字段，区分显示文字和导出值，不执行交互动作
// 入参: annotation 字段控件
// 返回: ChoiceField 选择状态, error 字段、选项或超限错误
func (r *Reader) ReadChoiceField(annotation Annotation) (ChoiceField, error) {
	field, err := r.ReadField(annotation)
	if err != nil {
		return ChoiceField{}, err
	}
	return r.readChoiceFieldContext(context.Background(), field)
}

// readChoiceFieldContext 在取消上下文和文本预算内解码已合并继承属性的选择字段
// 入参: ctx 取消上下文, field 字段属性
// 返回: ChoiceField 选择状态, error 数据不一致、超限或取消错误
func (r *Reader) readChoiceFieldContext(ctx context.Context, field Dictionary) (ChoiceField, error) {
	var result ChoiceField
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if field["FT"] != Name("Ch") {
		return result, fmt.Errorf("not a choice field")
	}
	flags := Integer(0)
	if value := field["Ff"]; value != nil {
		var ok bool
		flags, ok = value.(Integer)
		if !ok || flags < 0 {
			return result, fmt.Errorf("invalid choice field flags")
		}
	}
	result.Combo = flags&(1<<17) != 0
	result.Editable = result.Combo && flags&(1<<18) != 0
	result.MultiSelect = !result.Combo && flags&(1<<21) != 0
	value, err := r.Resolve(field["Opt"])
	if err != nil {
		return result, err
	}
	options, ok := value.(Array)
	if value != nil && !ok {
		return result, fmt.Errorf("invalid choice options")
	}
	budget := newTextStringBudget(r)
	var pairCache map[Reference]ChoiceOption
	result.Options = make([]ChoiceOption, 0, len(options))
	byValue := make(map[string]int, len(options))
	for i, object := range options {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		ref, value, err := r.resolveIndirect(object)
		if err != nil {
			return result, err
		}
		if ref != (Reference{}) {
			if cached, exists := pairCache[ref]; exists {
				if err := budget.consume(int64(len(cached.Value))+int64(len(cached.Label)), "choice field"); err != nil {
					return result, err
				}
				result.Options = append(result.Options, cached)
				if _, seen := byValue[cached.Value]; seen {
					byValue[cached.Value] = -1
				} else {
					byValue[cached.Value] = i
				}
				continue
			}
		}
		var export, label string
		pair, isPair := value.(Array)
		if isPair {
			if len(pair) != 2 {
				return result, fmt.Errorf("invalid choice option pair")
			}
			export, err = r.choiceString(ctx, pair[0], &budget)
			if err != nil {
				return result, err
			}
			label, err = r.choiceString(ctx, pair[1], &budget)
			if err != nil {
				return result, err
			}
			if ref != (Reference{}) {
				if pairCache == nil {
					pairCache = make(map[Reference]ChoiceOption)
				}
				pairCache[ref] = ChoiceOption{export, label}
			}
		} else {
			text, ok := value.(String)
			if !ok {
				return result, fmt.Errorf("invalid choice text string")
			}
			export, err = budget.decodeString(ref, text, "choice field")
			if err != nil {
				return result, err
			}
			label = export
		}
		result.Options = append(result.Options, ChoiceOption{export, label})
		if _, exists := byValue[export]; exists {
			byValue[export] = -1
		} else {
			byValue[export] = i
		}
	}
	rawValue := field["V"]
	value, err = r.Resolve(rawValue)
	if err != nil {
		return result, err
	}
	hasValue := value != nil
	if value != nil {
		values, array := value.(Array)
		if !array {
			values = Array{rawValue}
		}
		if len(values) > 1 && !result.MultiSelect {
			return result, fmt.Errorf("multiple values in single choice field")
		}
		for _, object := range values {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			text, err := r.choiceString(ctx, object, &budget)
			if err != nil {
				return result, err
			}
			result.Values = append(result.Values, text)
		}
	}
	value, err = r.Resolve(field["I"])
	if err != nil {
		return result, err
	}
	resolveFromValues := value == nil
	if value != nil {
		var selected []int
		var selectedValues []string
		valid := false
		if indices, ok := value.(Array); ok && (len(indices) <= 1 || result.MultiSelect) {
			previous := Integer(-1)
			selected = make([]int, 0, len(indices))
			selectedValues = make([]string, 0, len(indices))
			valid = true
			for _, object := range indices {
				if err := ctx.Err(); err != nil {
					return result, err
				}
				item, err := r.Resolve(object)
				if err != nil {
					if !hasValue || isFatalReaderError(err) {
						return result, err
					}
					valid = false
					break
				}
				index, ok := item.(Integer)
				if !ok || index <= previous || index < 0 || index >= Integer(len(options)) {
					valid = false
					break
				}
				previous = index
				selected = append(selected, int(index))
				selectedValues = append(selectedValues, result.Options[index].Value)
			}
		} else if !hasValue {
			if _, ok := value.(Array); !ok {
				return result, fmt.Errorf("invalid choice selection indices")
			}
			return result, fmt.Errorf("multiple indices in single choice field")
		}
		if !valid {
			if !hasValue {
				return result, fmt.Errorf("invalid choice selection index")
			}
			resolveFromValues = true
		} else if hasValue {
			values := slices.Clone(result.Values)
			expected := slices.Clone(selectedValues)
			slices.Sort(values)
			slices.Sort(expected)
			if slices.Equal(values, expected) {
				result.Selected = selected
			} else {
				resolveFromValues = true
			}
		} else {
			result.Selected = selected
			result.Values = selectedValues
		}
	}
	if resolveFromValues {
		for _, text := range result.Values {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			index, found := byValue[text]
			if !found {
				if text == "" || result.Editable {
					continue
				}
				return result, fmt.Errorf("choice value not found in options")
			}
			if index < 0 {
				return result, fmt.Errorf("ambiguous choice value without selection index")
			}
			result.Selected = append(result.Selected, index)
		}
		slices.Sort(result.Selected)
		for i := 1; i < len(result.Selected); i++ {
			if result.Selected[i] == result.Selected[i-1] {
				return result, fmt.Errorf("duplicate choice selection")
			}
		}
	}
	value, err = r.Resolve(field["TI"])
	if err != nil {
		return result, err
	}
	if value != nil {
		top, ok := value.(Integer)
		if !ok || top < 0 || top >= Integer(max(1, len(options))) {
			return result, fmt.Errorf("invalid choice top index")
		}
		result.TopIndex = int(top)
	}
	return result, ctx.Err()
}

// choiceString 在文本预算内解码选择字段中的文本字符串并复用共享引用
// 入参: ctx 取消上下文, object 字符串或引用, budget 文本解码预算
// 返回: string Unicode文字, error 类型、编码、超限或取消错误
func (r *Reader) choiceString(ctx context.Context, object Object, budget *textStringBudget) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ref, value, err := r.resolveIndirect(object)
	if err != nil {
		return "", err
	}
	text, ok := value.(String)
	if !ok {
		return "", fmt.Errorf("invalid choice text string")
	}
	return budget.decodeString(ref, text, "choice field")
}
