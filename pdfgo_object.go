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
	"hash"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Object 表示PDF对象，空对象使用nil表示
type Object interface{ pdfObject() }

// Boolean 表示布尔对象
type Boolean bool

// Integer 表示整数对象
type Integer int64

// Real 表示实数对象
type Real float64

// Name 表示已解除转义的名称，不包含起始斜线
type Name string

// String 保留字符串原始字节，不预设文本编码
type String []byte

// Array 按原始顺序保存数组元素
type Array []Object

// Dictionary 保存字典条目，包括未知扩展字段
type Dictionary map[Name]Object

// Reference 标识间接对象编号及代数
type Reference struct {
	Number     int64
	Generation int64
}

// ReferenceXObject 保存引用表单的目标文件、页面选择及文件标识
// PageLabel不为nil时按文本页标签选择，否则使用从0开始的PageIndex
type ReferenceXObject struct {
	File      FileSpecification
	PageIndex int64
	PageLabel *string
	ID        []String
}

// ReferenceResolver 由调用方提供目标页面，返回nil时使用代理内容
// 目标阅读器由调用方维护，须在本次遍历及访问器回调结束前保持可用
type ReferenceResolver func(context.Context, *Reader, ReferenceXObject) (*Page, error)

// PageLabelRange 保存页标签区间的起始索引、编号格式、前缀及起始编号
type PageLabelRange struct {
	Start  int64
	Style  Name
	Prefix string
	First  int64
}

// objectCyclePair 标识成对比较中正在访问的复合对象指针，用于检测循环结构
type objectCyclePair struct {
	a, b uintptr
	kind uint8
	alen int
	blen int
}

// objectHashNode 标识摘要遍历中正在访问的复合对象指针，用于检测循环结构
type objectHashNode struct {
	ptr  uintptr
	kind uint8
	n    int
}

// EqualObject 按PDF值语义深度比较两个对象，流对象仅比较引用、字典与字节内容而不访问内部阅读器状态
// 入参: a 左侧对象, b 右侧对象
// 返回: bool 是否值等价
func EqualObject(a, b Object) bool {
	return equalObject(a, b, nil)
}

// equalObject 递归比较PDF对象值，通过活动集合检测内存环防止栈溢出
// 入参: a 左侧对象, b 右侧对象, active 活动对比集合
// 返回: bool 是否值等价
func equalObject(a, b Object, active map[objectCyclePair]struct{}) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch x := a.(type) {
	case Boolean:
		y, ok := b.(Boolean)
		return ok && x == y
	case Integer:
		y, ok := b.(Integer)
		return ok && x == y
	case Real:
		y, ok := b.(Real)
		return ok && (x == y || math.IsNaN(float64(x)) && math.IsNaN(float64(y)))
	case Name:
		y, ok := b.(Name)
		return ok && x == y
	case String:
		y, ok := b.(String)
		return ok && bytes.Equal(x, y)
	case Reference:
		y, ok := b.(Reference)
		return ok && x == y
	case Array:
		y, ok := b.(Array)
		if !ok || len(x) != len(y) {
			return false
		}
		if len(x) > 0 {
			key := objectCyclePair{a: reflect.ValueOf(x).Pointer(), b: reflect.ValueOf(y).Pointer(), kind: 1, alen: len(x), blen: len(y)}
			if _, seen := active[key]; seen {
				return false
			}
			if active == nil {
				active = make(map[objectCyclePair]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		for i := range x {
			if !equalObject(x[i], y[i], active) {
				return false
			}
		}
		return true
	case Dictionary:
		y, ok := b.(Dictionary)
		if !ok || len(x) != len(y) {
			return false
		}
		if len(x) > 0 {
			key := objectCyclePair{a: dictPointer(x), b: dictPointer(y), kind: 2}
			if _, seen := active[key]; seen {
				return false
			}
			if active == nil {
				active = make(map[objectCyclePair]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		for k, xv := range x {
			yv, exists := y[k]
			if !exists || !equalObject(xv, yv, active) {
				return false
			}
		}
		return true
	case *Stream:
		y, ok := b.(*Stream)
		if !ok {
			return false
		}
		if x == y {
			return true
		}
		if x == nil || y == nil {
			return false
		}
		return x.Reference == y.Reference && bytes.Equal(x.Data, y.Data) && equalObject(x.Dictionary, y.Dictionary, active)
	default:
		return false
	}
}

// HashObject 按PDF值语义将对象写入哈希器，流仅写引用、字典与字节内容，遇到循环结构返回false
// 入参: h 目标哈希器, value 待摘要对象
// 返回: bool 是否完成确定性摘要
func HashObject(h hash.Hash, value Object) bool {
	if h == nil {
		return false
	}
	return hashObject(h, value, nil)
}

// hashObject 递归按规范顺序写入对象内容，通过活动集合检测循环结构防止溢出
// 入参: h 目标哈希器, value 待摘要对象, active 活动对象集合
// 返回: bool 是否完成确定性摘要
func hashObject(h hash.Hash, value Object, active map[objectHashNode]struct{}) bool {
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	if value == nil {
		h.Write([]byte{'0'})
		return true
	}
	switch v := value.(type) {
	case Boolean:
		if v {
			h.Write([]byte{'B', 1})
		} else {
			h.Write([]byte{'B', 0})
		}
		return true
	case Integer:
		h.Write([]byte{'I'})
		writeU64(uint64(v))
		return true
	case Real:
		h.Write([]byte{'R'})
		f := float64(v)
		if math.IsNaN(f) {
			writeU64(0x7ff8000000000001)
		} else {
			if f == 0 {
				f = 0
			}
			writeU64(math.Float64bits(f))
		}
		return true
	case Name:
		h.Write([]byte{'N'})
		writeU64(uint64(len(v)))
		h.Write([]byte(v))
		return true
	case String:
		h.Write([]byte{'S'})
		writeU64(uint64(len(v)))
		h.Write(v)
		return true
	case Reference:
		h.Write([]byte{'X'})
		writeU64(uint64(v.Number))
		writeU64(uint64(v.Generation))
		return true
	case Array:
		if len(v) > 0 {
			key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
			if _, seen := active[key]; seen {
				return false
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		h.Write([]byte{'A'})
		writeU64(uint64(len(v)))
		for _, item := range v {
			if !hashObject(h, item, active) {
				return false
			}
		}
		return true
	case Dictionary:
		if len(v) > 0 {
			key := objectHashNode{ptr: dictPointer(v), kind: 2}
			if _, seen := active[key]; seen {
				return false
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		h.Write([]byte{'D'})
		writeU64(uint64(len(v)))
		for _, key := range slices.Sorted(maps.Keys(v)) {
			writeU64(uint64(len(key)))
			h.Write([]byte(key))
			if !hashObject(h, v[key], active) {
				return false
			}
		}
		return true
	case *Stream:
		if v == nil {
			h.Write([]byte{'m'})
			return true
		}
		h.Write([]byte{'M'})
		writeU64(uint64(v.Reference.Number))
		writeU64(uint64(v.Reference.Generation))
		writeU64(uint64(len(v.Data)))
		h.Write(v.Data)
		return hashObject(h, v.Dictionary, active)
	default:
		return false
	}
}

// copyUncoloredGraphicsState 复制无色图案或无色Type3字形需保留的全部颜色及相关图形状态
// 入参: dst 目标图形状态, src 源图形状态
func copyUncoloredGraphicsState(dst *graphicsState, src graphicsState) {
	sp := src.readPaint()
	dp := dst.editPaint()
	*dp = *sp
	se := src.readExtra()
	de := dst.editExtra()
	de.renderingIntent = se.renderingIntent
	de.blackPointCompensation = se.blackPointCompensation
	de.halftone = se.halftone
	de.halftoneOrigin = se.halftoneOrigin
	de.transfer = se.transfer
	de.colorConversion = se.colorConversion
}

// pdfObject 实现Object接口
func (Boolean) pdfObject() {}

// pdfObject 实现Object接口
func (Integer) pdfObject() {}

// pdfObject 实现Object接口
func (Real) pdfObject() {}

// pdfObject 实现Object接口
func (Name) pdfObject() {}

// pdfObject 实现Object接口
func (String) pdfObject() {}

// pdfObject 实现Object接口
func (Array) pdfObject() {}

// pdfObject 实现Object接口
func (Dictionary) pdfObject() {}

// pdfObject 实现Object接口
func (Reference) pdfObject() {}

// ReadReferenceXObject 读取引用表单的Ref字典，不访问目标文件
// 入参: object 引用字典或间接引用
// 返回: ReferenceXObject 目标说明, error 字典或选择参数错误
func (r *Reader) ReadReferenceXObject(object Object) (ReferenceXObject, error) {
	var result ReferenceXObject
	value, err := r.Resolve(object)
	if err != nil {
		return result, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return result, fmt.Errorf("invalid reference XObject dictionary")
	}
	result.File, err = r.ReadFileSpecification(dict["F"])
	if err != nil {
		return result, err
	}
	value, err = r.Resolve(dict["Page"])
	if err != nil {
		return result, err
	}
	switch page := value.(type) {
	case Integer:
		if page < 0 {
			return result, fmt.Errorf("negative reference XObject page index")
		}
		result.PageIndex = int64(page)
	case String:
		label, err := DecodeTextString(page)
		if err != nil {
			return result, err
		}
		result.PageLabel = &label
	default:
		return result, fmt.Errorf("invalid reference XObject page selector")
	}
	value, err = r.Resolve(dict["ID"])
	if err != nil || value == nil {
		return result, err
	}
	ids, ok := value.(Array)
	if !ok || len(ids) != 2 {
		return result, fmt.Errorf("invalid reference XObject file identifier")
	}
	for _, object := range ids {
		value, err := r.Resolve(object)
		if err != nil {
			return result, err
		}
		id, ok := value.(String)
		if !ok {
			return result, fmt.Errorf("invalid reference XObject identifier string")
		}
		result.ID = append(result.ID, String(bytes.Clone(id)))
	}
	return result, nil
}

// WalkPageLabelRanges 按起始页面索引访问页标签定义，不生成整本标签
// 入参: ctx 取消上下文, visit 区间访问函数
// 返回: error 数字树、标签定义或访问错误
func (r *Reader) WalkPageLabelRanges(ctx context.Context, visit func(PageLabelRange) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid page label context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing page label visitor")
	}
	catalog, err := r.catalogDictionary()
	if err != nil {
		return err
	}
	root, err := r.Resolve(catalog["PageLabels"])
	if err != nil || root == nil {
		return err
	}
	first := true
	budget := newTextStringBudget()
	err = r.WalkNumberTree(ctx, root, func(index int64, object Object) error {
		if index < 0 || first && index != 0 {
			return fmt.Errorf("invalid page label range start")
		}
		first = false
		value, err := r.Resolve(object)
		if err != nil {
			return err
		}
		dict, ok := value.(Dictionary)
		if !ok {
			return fmt.Errorf("invalid page label dictionary")
		}
		result := PageLabelRange{Start: index, First: 1}
		kind, err := r.Resolve(dict["Type"])
		if err != nil {
			return err
		}
		if kind != nil && kind != Name("PageLabel") {
			return fmt.Errorf("invalid page label type")
		}
		value, err = r.Resolve(dict["S"])
		if err != nil {
			return err
		}
		if value != nil {
			result.Style, ok = value.(Name)
			if !ok || result.Style != "D" && result.Style != "R" && result.Style != "r" && result.Style != "A" && result.Style != "a" {
				return fmt.Errorf("invalid page label style")
			}
		}
		prefixRef, value, err := r.resolveIndirect(dict["P"])
		if err != nil {
			return err
		}
		if value != nil {
			prefix, ok := value.(String)
			if !ok {
				return fmt.Errorf("invalid page label prefix")
			}
			result.Prefix, err = budget.decodeString(prefixRef, prefix)
			if err != nil {
				return err
			}
		}
		value, err = r.Resolve(dict["St"])
		if err != nil {
			return err
		}
		if value != nil {
			number, ok := value.(Integer)
			if !ok || number < 1 {
				return fmt.Errorf("invalid page label start number")
			}
			result.First = int64(number)
		}
		return visit(result)
	})
	if err != nil {
		return err
	}
	if first {
		return fmt.Errorf("missing page label range for page zero")
	}
	return ctx.Err()
}

// ResolveReferencePage 在目标文档中按索引或页标签查找引用页面
// 入参: ctx 取消上下文, reference 引用目标
// 返回: *Page 目标页面, error 页面缺失或标签结构错误
func (r *Reader) ResolveReferencePage(ctx context.Context, reference ReferenceXObject) (*Page, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid reference page context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reference.PageLabel == nil && reference.PageIndex < 0 {
		return nil, fmt.Errorf("negative reference XObject page index")
	}
	var ranges []PageLabelRange
	if reference.PageLabel != nil {
		if err := r.WalkPageLabelRanges(ctx, func(label PageLabelRange) error {
			ranges = append(ranges, label)
			return nil
		}); err != nil {
			return nil, err
		}
		if len(ranges) == 0 {
			return nil, fmt.Errorf("%w: reference XObject page label", ErrDestinationNotFound)
		}
	}
	var selected *Page
	stop := errors.New("reference page selected")
	labelIndex := 0
	err := r.WalkPages(ctx, func(index int, page *Page) error {
		match := int64(index) == reference.PageIndex
		if reference.PageLabel != nil {
			for labelIndex+1 < len(ranges) && ranges[labelIndex+1].Start <= int64(index) {
				labelIndex++
			}
			match = ranges[labelIndex].matches(int64(index), *reference.PageLabel)
		}
		if match {
			selected = page
			return stop
		}
		return nil
	})
	if err != nil && err != stop {
		return nil, err
	}
	if selected == nil {
		return nil, fmt.Errorf("%w: reference XObject page", ErrDestinationNotFound)
	}
	return selected, ctx.Err()
}

// ReferenceIDMatches 比较引用记录与目标文档的文件标识，不阻止读取已变化的文件
// 入参: reference 引用目标
// 返回: bool 文件标识相同或引用未声明标识, error 标识结构错误
func (r *Reader) ReferenceIDMatches(reference ReferenceXObject) (bool, error) {
	if r == nil {
		return false, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return false, os.ErrClosed
	}
	if len(reference.ID) == 0 {
		return true, nil
	}
	value, err := r.Resolve(r.Trailer["ID"])
	if err != nil {
		return false, err
	}
	ids, ok := value.(Array)
	if !ok || len(ids) != 2 || len(reference.ID) != 2 {
		return false, nil
	}
	for index, object := range ids {
		value, err := r.Resolve(object)
		if err != nil {
			return false, err
		}
		id, ok := value.(String)
		if !ok || !bytes.Equal(reference.ID[index], id) {
			return false, nil
		}
	}
	return true, nil
}

// referencePage 重置目标页面独立初始图形状态并绘制内容及可打印注解外观，保留引用表单的变换、裁剪及外层透明合成属性
// 入参: page 目标页面
// 返回: error 内容、注解或访问错误
func (p *pageInterpreter) referencePage(page *Page) error {
	prev := p.state
	prevExtra := prev.readExtra()
	prevPaint := prev.readPaint()
	p.state = newDefaultGraphicsState(prev.matrix)
	p.state.clips = prev.clips
	ex := p.state.editExtra()
	ex.blendMode = prevExtra.blendMode
	ex.alphaIsShape = prevExtra.alphaIsShape
	ex.softMask = prevExtra.softMask
	p.textMatrix, p.lineMatrix = Identity(), Identity()
	if p.uncoloredPattern || p.uncoloredType3 {
		copyUncoloredGraphicsState(&p.state, prev)
	} else {
		ps := p.state.editPaint()
		ps.fillSpace, ps.strokeSpace = "DeviceGray", "DeviceGray"
		ps.fill = Paint{SourceSpace: "DeviceGray", Space: deviceGraySpace, Alpha: prevPaint.fill.Alpha}
		ps.stroke = Paint{SourceSpace: "DeviceGray", Space: deviceGraySpace, Alpha: prevPaint.stroke.Alpha}
		for _, operator := range []string{"g", "G"} {
			if err := p.operation(Operation{Operator: operator, Operands: []Object{Integer(0)}}); err != nil {
				return err
			}
		}
	}
	p.state.detach()
	initial := *p
	pooled, data, err := page.readContentPooled(p.ctx)
	if err != nil {
		return err
	}
	if err := p.run(data); err != nil {
		releaseStreamBuffer(pooled)
		return err
	}
	releaseStreamBuffer(pooled)
	annotations, err := page.AnnotationsContext(p.ctx)
	if err != nil {
		return err
	}
	for _, annotation := range annotations {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		flags, err := p.reader.ReadAnnotationFlags(annotation)
		if err != nil {
			return err
		}
		if flags&4 == 0 || flags&2 != 0 || flags&1 != 0 && !annotation.IsStandard() {
			continue
		}
		value, err := p.reader.Resolve(annotation.Dictionary["AP"])
		if err != nil {
			return err
		}
		if value == nil {
			continue
		}
		if err := p.reader.walkAnnotationAppearance(p.ctx, page, annotation, p.visitor, &initial); err != nil {
			return err
		}
	}
	return p.ctx.Err()
}

// matches 按标准编号规则比较单页标签，不分配超出目标文本长度的字符串
// 入参: index 页面索引, label 目标标签
// 返回: bool 标签相同
func (r PageLabelRange) matches(index int64, label string) bool {
	suffix, ok := strings.CutPrefix(label, r.Prefix)
	if !ok || index < r.Start || index-r.Start > math.MaxInt64-r.First {
		return false
	}
	number := r.First + index - r.Start
	switch r.Style {
	case "":
		return suffix == ""
	case "D":
		return suffix == strconv.FormatInt(number, 10)
	case "A", "a":
		count := (number-1)/26 + 1
		if count != int64(len(suffix)) {
			return false
		}
		base := byte('A')
		if r.Style == "a" {
			base = 'a'
		}
		for index := range suffix {
			if suffix[index] != base+byte((number-1)%26) {
				return false
			}
		}
		return true
	case "R", "r":
		if number/1000 > int64(len(suffix)) {
			return false
		}
		var result strings.Builder
		for _, part := range []struct {
			value int64
			text  string
		}{{1000, "M"}, {900, "CM"}, {500, "D"}, {400, "CD"}, {100, "C"}, {90, "XC"}, {50, "L"}, {40, "XL"}, {10, "X"}, {9, "IX"}, {5, "V"}, {4, "IV"}, {1, "I"}} {
			count := number / part.value
			if count > int64((len(suffix)-result.Len())/len(part.text)) {
				return false
			}
			result.WriteString(strings.Repeat(part.text, int(count)))
			number %= part.value
		}
		text := result.String()
		if r.Style == "r" {
			text = strings.ToLower(text)
		}
		return suffix == text
	}
	return false
}
