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
	"context"
	"fmt"
	"math"
	"os"
	"reflect"
)

// maxStructureAttributes 限制单个结构元素属性展开的最大数量与迭代步数
const maxStructureAttributes = 65536

// maxOptionalContentSteps 限制单次可选内容可见性求值的最大步数
const maxOptionalContentSteps = 65536

// standardStructureRoles 保存PDF 1.7与PDF 2.0标准逻辑结构角色名称集合
var standardStructureRoles = map[Name]bool{
	"Document": true, "DocumentFragment": true, "Part": true, "Art": true, "Sect": true,
	"Div": true, "Aside": true, "NonStruct": true, "Title": true, "FENote": true,
	"Sub": true, "H": true, "H1": true, "H2": true, "H3": true, "H4": true, "H5": true, "H6": true,
	"P": true, "L": true, "LI": true, "Lbl": true, "LBody": true,
	"Table": true, "TR": true, "TH": true, "TD": true, "THead": true, "TBody": true, "TFoot": true,
	"Caption": true, "Figure": true, "Formula": true, "Form": true, "BlockQuote": true,
	"Index": true, "TOC": true, "TOCI": true, "Private": true, "Quote": true, "Note": true,
	"Reference": true, "BibEntry": true, "Code": true, "Link": true, "Annot": true,
	"Ruby": true, "RB": true, "RT": true, "RP": true, "Warichu": true, "WT": true, "WP": true,
	"Span": true, "Artifact": true, "Em": true, "Strong": true,
}

// StructureTree 保存逻辑结构根、角色映射和属性类，树索引及扩展信息保留在原始字典中
type StructureTree struct {
	Reference  Reference
	RoleMap    Dictionary
	ClassMap   Dictionary
	Dictionary Dictionary
}

// StructureItem 保存结构元素或内容引用，Type为StructElem、MCR或OBJR
// Tag和Revision仅用于结构元素，MCID仅用于MCR，Target仅用于OBJR
// Page对内容引用采用其自身或直属结构元素的Pg，不继承更上层元素的Pg
// Stream为空时MCR引用页面内容流，整数形式的MCR没有Dictionary
type StructureItem struct {
	Reference   Reference
	Parent      Reference
	Page        Reference
	Type        Name
	Tag         Name
	Revision    int64
	MCID        int64
	Stream      Reference
	StreamOwner Reference
	Target      Reference
	Dictionary  Dictionary
}

// StructureAttribute 保存结构属性的所属方、类名和修订号，不合并同名属性
// Class为空指针表示元素直接声明的属性，Stream非空时属性内容由调用方按需解码
type StructureAttribute struct {
	Reference  Reference
	Owner      Name
	Class      *Name
	Revision   int64
	Dictionary Dictionary
	Stream     *Stream
}

// StructureContent 保存内容引用的容器及父树索引，Stream非空时容器为数据流
// Reference对MCR为页面或独立内容流，对OBJR为目标对象
type StructureContent struct {
	Reference  Reference
	ParentKey  int64
	Dictionary Dictionary
	Stream     *Stream
}

// StructureParent 保存父树键及结构元素引用，MCID为-1表示整对象，非负值表示内容流中的标记
type StructureParent struct {
	Element Reference
	Key     int64
	MCID    int64
}

// TableAttributes 保存标准Table结构属性集中的单元格合并、表头作用域与表摘要信息
type TableAttributes struct {
	ColSpan int
	RowSpan int
	Scope   Name
	Headers []string
	Summary string
}

// ListAttributes 保存标准List结构属性集中的列表编号样式信息
type ListAttributes struct {
	ListNumbering Name
}

// LayoutAttributes 保存标准Layout结构属性集中的版面边界、书写方向与段落间距信息
type LayoutAttributes struct {
	BBox        *Rectangle
	Placement   Name
	WritingMode Name
	TextAlign   Name
	LineHeight  *float64
	StartIndent *float64
	SpaceBefore *float64
	SpaceAfter  *float64
}

// ArtifactInfo 保存标记内容序列中Artifact装饰或分页元素的类型、边界与附着位置
type ArtifactInfo struct {
	Type     Name
	Subtype  Name
	BBox     *Rectangle
	Attached []Name
}

// SemanticNode 保存经角色映射展开后的Tagged PDF逻辑结构节点、语义文本、属性及关联内容索引
type SemanticNode struct {
	Reference   Reference
	Role        Name
	OriginalTag Name
	Namespace   string
	Page        Reference
	MCIDs       []int64
	Objects     []Reference
	ActualText  string
	Alt         string
	Lang        string
	Expansion   string
	Title       string
	Table       *TableAttributes
	List        *ListAttributes
	Layout      *LayoutAttributes
	Children    []*SemanticNode
	Dictionary  Dictionary
}

// SemanticTree 保存完整Tagged PDF语义化结构树以及按页面与MCID、对象引用快速反查的索引
type SemanticTree struct {
	Reference Reference
	Roots     []*SemanticNode
	ByPage    map[Reference]map[int64]*SemanticNode
	ByObject  map[Reference]*SemanticNode
	ByRef     map[Reference]*SemanticNode
	RoleMap   Dictionary
}

// semanticNamespaceKey 标识PDF 2.0角色映射环路检测中的命名空间与角色对
type semanticNamespaceKey struct {
	nsRef Reference
	nsPtr uintptr
	nsURI string
	role  Name
}

// optionalContentKey 标识可选内容求值缓存与环路检测中的唯一对象
type optionalContentKey struct {
	ref    Reference
	kind   uint8
	ptr    uintptr
	length int
}

// optionalContentDirectEntry 保存单次求值中直接对象的强引用与可见性结果
type optionalContentDirectEntry struct {
	keep    Object
	visible bool
}

// optionalContentDictState 保存直接OCG字典的强引用与默认开关状态
type optionalContentDictState struct {
	dict Dictionary
	on   bool
}

// optionalContentEvaluator 维护可选内容求值的缓存、环路与步数状态
type optionalContentEvaluator struct {
	reader          *Reader
	ctx             context.Context
	config          Dictionary
	steps           int
	refMemo         map[Reference]bool
	directMemo      map[optionalContentKey]optionalContentDirectEntry
	active          map[optionalContentKey]bool
	intentsReady    bool
	configIntentSet map[Name]bool
	configIntentAll bool
	stateReady      bool
	baseState       bool
	groupStates     map[Reference]bool
	dictReady       bool
	dictStates      map[uintptr]optionalContentDictState
}

// ParseArtifact 从内容序列及外层祖先链解析Artifact标记及其Type、Subtype、BBox与Attached属性
// 入参: seq 绘制图元所属的内容序列
// 返回: ArtifactInfo 解析后的Artifact属性, bool 是否位于Artifact序列内
func ParseArtifact(seq *ContentSequence) (ArtifactInfo, bool) {
	for cur := seq; cur != nil; cur = cur.Parent {
		if cur.Tag != "Artifact" {
			continue
		}
		var info ArtifactInfo
		props := cur.Properties
		if props == nil {
			return info, true
		}
		resolve := func(obj Object) Object {
			if cur.Reader == nil || obj == nil {
				return obj
			}
			v, err := cur.Reader.Resolve(obj)
			if err != nil {
				return nil
			}
			return v
		}
		if v, ok := resolve(props["Type"]).(Name); ok {
			info.Type = v
		}
		if v, ok := resolve(props["Subtype"]).(Name); ok {
			info.Subtype = v
		}
		if arr, ok := resolve(props["BBox"]).(Array); ok && len(arr) == 4 {
			var nums [4]float64
			valid := true
			for idx, item := range arr {
				n, ok := numberValue(resolve(item))
				if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
					valid = false
					break
				}
				nums[idx] = n
			}
			if valid {
				rect := Rectangle{min(nums[0], nums[2]), min(nums[1], nums[3]), max(nums[0], nums[2]), max(nums[1], nums[3])}
				info.BBox = &rect
			}
		}
		switch att := resolve(props["Attached"]).(type) {
		case Name:
			info.Attached = []Name{att}
		case Array:
			for _, item := range att {
				if name, ok := resolve(item).(Name); ok {
					info.Attached = append(info.Attached, name)
				}
			}
		}
		return info, true
	}
	return ArtifactInfo{}, false
}

// isStandardStructureRole 判断结构角色名称是否属于PDF标准逻辑结构类型集合
// 入参: tag 角色名称
// 返回: bool 是否为标准结构角色
func isStandardStructureRole(tag Name) bool {
	return standardStructureRoles[tag]
}

// isStandardStructureNamespace 判断命名空间URI是否属于默认、PDF 1.7或PDF 2.0标准结构命名空间
// 入参: uri 命名空间URI字符串
// 返回: bool 是否为标准结构命名空间
func isStandardStructureNamespace(uri string) bool {
	return uri == "" || uri == "http://iso.org/pdf/ssn" || uri == "http://iso.org/pdf2/ssn"
}

// StructureContent 解析MCR或OBJR的内容容器及父树键，不展开父树或解码流
// 入参: item 内容引用
// 返回: StructureContent 内容容器, error 引用或父树键错误
func (r *Reader) StructureContent(item StructureItem) (StructureContent, error) {
	if r == nil {
		return StructureContent{}, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return StructureContent{}, os.ErrClosed
	}
	var result StructureContent
	ref, keyName, otherName := item.Target, Name("StructParent"), Name("StructParents")
	switch item.Type {
	case "MCR":
		if item.MCID < 0 {
			return result, fmt.Errorf("invalid structure marked-content identifier")
		}
		if item.Stream != (Reference{}) {
			ref, keyName, otherName = item.Stream, otherName, keyName
		} else {
			if item.Page == (Reference{}) {
				return result, fmt.Errorf("missing structure content page")
			}
			ref, keyName, otherName = item.Page, otherName, keyName
		}
	case "OBJR":
	default:
		return result, fmt.Errorf("invalid structure content reference")
	}
	if ref == (Reference{}) {
		return result, fmt.Errorf("missing structure content reference")
	}
	value, err := r.Resolve(ref)
	if err != nil {
		return result, err
	}
	switch value := value.(type) {
	case Dictionary:
		result.Dictionary = value
	case *Stream:
		if value != nil {
			result.Stream, result.Dictionary = value, value.Dictionary
		}
	}
	if result.Dictionary == nil {
		return StructureContent{}, fmt.Errorf("invalid structure content target")
	}
	if item.Type == "MCR" {
		if item.Stream != (Reference{}) {
			if result.Stream == nil {
				return StructureContent{}, fmt.Errorf("invalid structure content stream")
			}
		} else {
			kind, err := r.Resolve(result.Dictionary["Type"])
			if err != nil {
				return StructureContent{}, err
			}
			if result.Stream != nil || kind != Name("Page") {
				return StructureContent{}, fmt.Errorf("invalid structure content page")
			}
		}
	}
	key, err := r.Resolve(result.Dictionary[keyName])
	if err != nil {
		return StructureContent{}, err
	}
	parent, ok := key.(Integer)
	if !ok || parent < 0 {
		return StructureContent{}, fmt.Errorf("invalid structure content parent key")
	}
	parents, err := r.Resolve(result.Dictionary[otherName])
	if err != nil {
		return StructureContent{}, err
	}
	if parents != nil {
		return StructureContent{}, fmt.Errorf("conflicting structure parent entries")
	}
	result.Reference, result.ParentKey = ref, int64(parent)
	return result, nil
}

// StructureTree 读取逻辑结构入口，不展开属性类或改写角色映射
// 返回: *StructureTree 结构入口，未声明时为空, error 解析或类型错误
func (r *Reader) StructureTree() (*StructureTree, error) {
	catalog, err := r.catalogDictionary()
	if err != nil {
		return nil, err
	}
	value, err := r.Resolve(catalog["StructTreeRoot"])
	if err != nil || value == nil {
		return nil, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid structure tree root")
	}
	kind, err := r.Resolve(dict["Type"])
	if err != nil {
		return nil, err
	}
	if kind != Name("StructTreeRoot") {
		return nil, fmt.Errorf("invalid structure tree type")
	}
	tree := &StructureTree{Dictionary: dict}
	tree.Reference, _ = catalog["StructTreeRoot"].(Reference)
	for _, field := range []struct {
		name Name
		dest *Dictionary
	}{{"RoleMap", &tree.RoleMap}, {"ClassMap", &tree.ClassMap}} {
		value, err := r.Resolve(dict[field.name])
		if err != nil {
			return nil, err
		}
		if value != nil {
			mapping, ok := value.(Dictionary)
			if !ok {
				return nil, fmt.Errorf("invalid structure %s", field.name)
			}
			*field.dest = mapping
		}
	}
	return tree, nil
}

// ResolveStructureRole 沿角色映射查找调用方支持的角色，循环映射在重复名称处结束
// 已声明映射时先映射再识别，未匹配时仍可从结构元素保留原始标签
// 入参: ctx 取消上下文, tag 原始角色, accepts 支持的角色判断函数
// 返回: Name 匹配角色, bool 是否匹配, error 解析、类型或取消错误
func (r *Reader) ResolveStructureRole(ctx context.Context, tag Name, accepts func(Name) bool) (Name, bool, error) {
	if r == nil || ctx == nil {
		return "", false, fmt.Errorf("invalid structure context")
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if r.isClosed() {
		return "", false, os.ErrClosed
	}
	if accepts == nil {
		return "", false, fmt.Errorf("missing structure role matcher")
	}
	tree, err := r.StructureTree()
	if err != nil {
		return "", false, err
	}
	var roles Dictionary
	if tree != nil {
		roles = tree.RoleMap
	}
	seen := make(map[Name]bool)
	for {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		value, err := r.Resolve(roles[tag])
		if err != nil {
			return "", false, err
		}
		mapped := value != nil
		if mapped {
			var ok bool
			tag, ok = value.(Name)
			if !ok {
				return "", false, fmt.Errorf("invalid structure role mapping")
			}
		}
		if seen[tag] {
			return "", false, nil
		}
		seen[tag] = true
		accepted := accepts(tag)
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if accepted {
			return tag, true, nil
		}
		if !mapped {
			return "", false, nil
		}
	}
}

// WalkStructure 按K声明顺序先序访问结构元素和内容引用，根的子项从零层开始
// 原始属性和引用由调用方按需解析，不读取页面内容流
// 入参: ctx 取消上下文, visit 零基层级和结构项的访问函数
// 返回: error 解析、结构、循环、取消或访问错误
func (r *Reader) WalkStructure(ctx context.Context, visit func(int, StructureItem) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid structure context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing structure visitor")
	}
	tree, err := r.StructureTree()
	if err != nil || tree == nil {
		return err
	}
	type frame struct {
		children Array
		index    int
		parent   Reference
		page     Reference
		kRef     Reference
	}
	children, kRef, err := r.structureChildren(tree.Dictionary["K"])
	if err != nil {
		return err
	}
	activeK := make(map[Reference]bool)
	if kRef != (Reference{}) {
		activeK[kRef] = true
	}
	stack := []frame{{children: children, parent: tree.Reference, kRef: kRef}}
	seen := make(map[Reference]bool)
	seenDicts := make(map[uintptr]Dictionary)
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := &stack[len(stack)-1]
		if current.index >= len(current.children) {
			if current.kRef != (Reference{}) {
				delete(activeK, current.kRef)
			}
			stack = stack[:len(stack)-1]
			continue
		}
		object := current.children[current.index]
		current.index++
		elemRef, value, err := r.resolveIndirect(object)
		if err != nil {
			return err
		}
		item, err := r.structureItem(object, value, current.parent, current.page)
		if err != nil {
			return err
		}
		if len(stack) == 1 && item.Type != "StructElem" {
			return fmt.Errorf("structure root child is not an element")
		}
		if item.Type == "StructElem" {
			if elemRef != (Reference{}) {
				if seen[elemRef] {
					return fmt.Errorf("repeated structure element")
				}
				seen[elemRef] = true
			}
			if ptr := reflect.ValueOf(item.Dictionary).Pointer(); ptr != 0 {
				if _, exists := seenDicts[ptr]; exists {
					return fmt.Errorf("repeated structure element")
				}
				seenDicts[ptr] = item.Dictionary
			}
		}
		if err := visit(len(stack)-1, item); err != nil {
			return err
		}
		if item.Type == "StructElem" {
			children, childKRef, err := r.structureChildren(item.Dictionary["K"])
			if err != nil {
				return err
			}
			if len(children) > 0 {
				if childKRef != (Reference{}) {
					if activeK[childKRef] {
						return fmt.Errorf("cyclic structure children")
					}
					activeK[childKRef] = true
				}
				stack = append(stack, frame{children: children, parent: item.Reference, page: item.Page, kRef: childKRef})
			}
		}
	}
	return ctx.Err()
}

// StructureAttributes 展开结构元素的属性类和直接属性，类属性在前，直接属性在后
// 同名属性以直接声明为准，修订号不匹配的属性仍保留，不修改共享属性对象
// 入参: ctx 取消上下文, item 结构元素
// 返回: []StructureAttribute 属性列表, error 解析、结构、上限或取消错误
func (r *Reader) StructureAttributes(ctx context.Context, item StructureItem) ([]StructureAttribute, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid structure context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	if item.Type != "StructElem" || item.Dictionary == nil {
		return nil, fmt.Errorf("structure attributes require an element")
	}
	var result []StructureAttribute
	steps := 0
	appendAttribute := func(object Object, class *Name, revision int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		steps++
		if steps > maxStructureAttributes {
			return fmt.Errorf("%w: structure attribute limit exceeded", ErrStreamLimitExceeded)
		}
		value, err := r.Resolve(object)
		if err != nil {
			return err
		}
		attribute := StructureAttribute{Class: class, Revision: revision}
		attribute.Reference, _ = object.(Reference)
		switch value := value.(type) {
		case Dictionary:
			attribute.Dictionary = value
		case *Stream:
			if value == nil {
				return fmt.Errorf("invalid structure attribute object")
			}
			attribute.Stream, attribute.Dictionary = value, value.Dictionary
		default:
			return fmt.Errorf("invalid structure attribute object")
		}
		owner, err := r.Resolve(attribute.Dictionary["O"])
		if err != nil {
			return err
		}
		var ok bool
		attribute.Owner, ok = owner.(Name)
		if !ok {
			return fmt.Errorf("invalid structure attribute owner")
		}
		result = append(result, attribute)
		return nil
	}
	classes, err := r.Resolve(item.Dictionary["C"])
	if err != nil {
		return nil, err
	}
	if classes != nil {
		tree, err := r.StructureTree()
		if err != nil {
			return nil, err
		}
		if tree == nil {
			return nil, fmt.Errorf("missing structure class map")
		}
		err = r.walkStructureRevisions(ctx, classes, func(object Object, revision int64) error {
			value, err := r.Resolve(object)
			if err != nil {
				return err
			}
			class, ok := value.(Name)
			if !ok {
				return fmt.Errorf("invalid structure attribute class")
			}
			value, err = r.Resolve(tree.ClassMap[class])
			if err != nil {
				return err
			}
			if objects, ok := value.(Array); ok {
				if len(objects) == 0 {
					steps++
					if steps > maxStructureAttributes {
						return fmt.Errorf("%w: structure attribute limit exceeded", ErrStreamLimitExceeded)
					}
					return nil
				}
				for _, object := range objects {
					if err := appendAttribute(object, &class, revision); err != nil {
						return err
					}
				}
				return nil
			}
			return appendAttribute(tree.ClassMap[class], &class, revision)
		})
		if err != nil {
			return nil, err
		}
	}
	if err := r.walkStructureRevisions(ctx, item.Dictionary["A"], func(object Object, revision int64) error {
		return appendAttribute(object, nil, revision)
	}); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// WalkStructureIDs 按名称树顺序访问元素标识和对应结构元素，标识保留原始字节
// 校验索引名称与元素ID一致，不扫描结构层级或检查元素归属
// 入参: ctx 取消上下文, visit 标识及结构元素的访问函数
// 返回: error 名称树、元素标识、取消或访问错误
func (r *Reader) WalkStructureIDs(ctx context.Context, visit func(string, StructureItem) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid structure context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing structure visitor")
	}
	tree, err := r.StructureTree()
	if err != nil || tree == nil {
		return err
	}
	return r.WalkNameTree(ctx, tree.Dictionary["IDTree"], func(id string, object Object) error {
		resolved, err := r.Resolve(object)
		if err != nil {
			return err
		}
		item, err := r.structureItem(object, resolved, Reference{}, Reference{})
		if err != nil {
			return err
		}
		if item.Type != "StructElem" {
			return fmt.Errorf("structure identifier target is not an element")
		}
		value, err := r.Resolve(item.Dictionary["ID"])
		if err != nil {
			return err
		}
		text, ok := value.(String)
		if !ok || string(text) != id {
			return fmt.Errorf("structure identifier does not match element")
		}
		return visit(id, item)
	})
}

// WalkStructureParents 按父树键及MCID递增访问父元素引用，跳过标记数组中的空槽
// 复用数字树校验，元素层级由WalkStructure校验，不扫描页面内容或改变结构树
// 入参: ctx 取消上下文, visit 父元素引用访问函数
// 返回: error 数字树、元素引用、取消或访问错误
func (r *Reader) WalkStructureParents(ctx context.Context, visit func(StructureParent) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid structure context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing structure visitor")
	}
	tree, err := r.StructureTree()
	if err != nil || tree == nil {
		return err
	}
	root, err := r.Resolve(tree.Dictionary["ParentTree"])
	if err != nil || root == nil {
		return err
	}
	parent := func(key, mcid int64, object Object) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		ref, ok := object.(Reference)
		if !ok {
			return fmt.Errorf("structure parent is not indirect")
		}
		value, err := r.Resolve(ref)
		if err != nil {
			return fmt.Errorf("structure parent %d %d: %w", ref.Number, ref.Generation, err)
		}
		dict, ok := value.(Dictionary)
		if !ok {
			return fmt.Errorf("structure parent is not an element")
		}
		kind, err := r.Resolve(dict["Type"])
		if err != nil {
			return err
		}
		if kind != nil && kind != Name("StructElem") {
			return fmt.Errorf("structure parent is not an element")
		}
		tag, err := r.Resolve(dict["S"])
		if err != nil {
			return err
		}
		if _, ok := tag.(Name); !ok {
			return fmt.Errorf("structure parent is not an element")
		}
		if err := visit(StructureParent{Element: ref, Key: key, MCID: mcid}); err != nil {
			return err
		}
		return ctx.Err()
	}
	return r.WalkNumberTree(ctx, tree.Dictionary["ParentTree"], func(key int64, object Object) error {
		if key < 0 {
			return fmt.Errorf("invalid structure parent key")
		}
		value, err := r.Resolve(object)
		if err != nil {
			return err
		}
		if array, ok := value.(Array); ok {
			for index, element := range array {
				if err := ctx.Err(); err != nil {
					return err
				}
				value, err := r.Resolve(element)
				if err != nil {
					return err
				}
				if value == nil {
					continue
				}
				if err := parent(key, int64(index), element); err != nil {
					return err
				}
			}
			return ctx.Err()
		}
		return parent(key, -1, object)
	})
}

// walkStructureRevisions 读取属性或类名后的可选修订号，未指定时采用零
// 入参: ctx 取消上下文, object 属性或类声明, visit 属性及修订号访问函数
// 返回: error 解析、修订号或访问错误
func (r *Reader) walkStructureRevisions(ctx context.Context, object Object, visit func(Object, int64) error) error {
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return err
	}
	objects, array := value.(Array)
	if !array {
		objects = Array{object}
	}
	for i := 0; i < len(objects); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		object := objects[i]
		var revision int64
		if array && i+1 < len(objects) {
			value, err := r.Resolve(objects[i+1])
			if err != nil {
				return err
			}
			if number, ok := value.(Integer); ok {
				if number < 0 {
					return fmt.Errorf("invalid structure attribute revision")
				}
				revision = int64(number)
				i++
			}
		}
		if err := visit(object, revision); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// structureChildren 读取K的单个子项或有序数组，保留间接子项引用及间接数组引用
// 入参: object 子项声明
// 返回: Array 子项, Reference 间接数组规范化引用, error 解析错误
func (r *Reader) structureChildren(object Object) (Array, Reference, error) {
	ref, value, err := r.resolveIndirect(object)
	if err != nil || value == nil {
		return nil, Reference{}, err
	}
	if children, ok := value.(Array); ok {
		return children, ref, nil
	}
	return Array{object}, Reference{}, nil
}

// structureItem 解析结构元素、标记内容引用或对象引用
// 入参: object 原始子项, value 已解析对象, parent 直属父元素, page 父元素声明的页面
// 返回: StructureItem 结构项, error 解析或结构错误
func (r *Reader) structureItem(object, value Object, parent, page Reference) (StructureItem, error) {
	item := StructureItem{Parent: parent, Page: page}
	item.Reference, _ = object.(Reference)
	if id, ok := value.(Integer); ok {
		if id < 0 || page == (Reference{}) {
			return item, fmt.Errorf("invalid structure marked-content reference")
		}
		item.Type, item.MCID = "MCR", int64(id)
		return item, nil
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return item, fmt.Errorf("invalid structure child")
	}
	item.Dictionary = dict
	kind, err := r.Resolve(dict["Type"])
	if err != nil {
		return item, err
	}
	if kind == nil {
		kind = Name("StructElem")
	}
	item.Type, ok = kind.(Name)
	if !ok {
		return item, fmt.Errorf("invalid structure child type")
	}
	if item.Type == "StructElem" {
		item.Page = Reference{}
		tag, err := r.Resolve(dict["S"])
		if err != nil {
			return item, err
		}
		item.Tag, ok = tag.(Name)
		if !ok {
			return item, fmt.Errorf("invalid structure element tag")
		}
		item.Parent, ok = dict["P"].(Reference)
		if !ok || parent != (Reference{}) && item.Parent != parent {
			return item, fmt.Errorf("invalid structure element parent")
		}
		revision, err := r.Resolve(dict["R"])
		if err != nil {
			return item, err
		}
		if revision != nil {
			n, ok := revision.(Integer)
			if !ok || n < 0 {
				return item, fmt.Errorf("invalid structure element revision")
			}
			item.Revision = int64(n)
		}
	} else if item.Type == "MCR" {
		id, err := r.Resolve(dict["MCID"])
		if err != nil {
			return item, err
		}
		n, ok := id.(Integer)
		if !ok || n < 0 {
			return item, fmt.Errorf("invalid structure marked-content identifier")
		}
		item.MCID = int64(n)
	} else if item.Type != "OBJR" {
		return item, fmt.Errorf("invalid structure child type")
	}
	for _, field := range []struct {
		name Name
		dest *Reference
		kind Name
	}{{"Pg", &item.Page, ""}, {"Stm", &item.Stream, "MCR"}, {"StmOwn", &item.StreamOwner, "MCR"}, {"Obj", &item.Target, "OBJR"}} {
		if field.kind != "" && field.kind != item.Type {
			continue
		}
		value := dict[field.name]
		if value == nil {
			continue
		}
		ref, ok := value.(Reference)
		if !ok {
			return item, fmt.Errorf("invalid structure %s reference", field.name)
		}
		*field.dest = ref
	}
	if item.Type == "MCR" && item.Page == (Reference{}) && item.Stream == (Reference{}) {
		return item, fmt.Errorf("missing structure content page")
	}
	if item.Type == "OBJR" && item.Target == (Reference{}) {
		return item, fmt.Errorf("missing structure object reference")
	}
	return item, nil
}

// OptionalContentVisible 按文档默认配置判断可选内容的可见性，供固定版式输出使用
// 不应用交互阅读器的Usage自动状态；交互状态可通过Visitor.OptionalContent提供
// 入参: object OCG引用或OCMD字典
// 返回: bool 是否可见, error 配置、表达式或超限错误
func (r *Reader) OptionalContentVisible(object Object) (bool, error) {
	return r.optionalContentVisibleContext(context.Background(), object)
}

// newOptionalContentEvaluator 初始化文档默认配置的可选内容求值器，文档无OCProperties时返回空值
// 入参: ctx 取消上下文
// 返回: *optionalContentEvaluator 求值器, bool 文档是否声明可选内容配置, error 配置或取消错误
func (r *Reader) newOptionalContentEvaluator(ctx context.Context) (*optionalContentEvaluator, bool, error) {
	if r == nil {
		return nil, false, fmt.Errorf("invalid reader")
	}
	if ctx == nil {
		return nil, false, fmt.Errorf("invalid optional content context")
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if r.isClosed() {
		return nil, false, os.ErrClosed
	}
	root, err := r.optionalDictionary(r.Trailer["Root"])
	if err != nil {
		return nil, false, err
	}
	properties, err := r.optionalDictionary(root["OCProperties"])
	if err != nil {
		return nil, false, err
	}
	if properties == nil {
		return nil, false, nil
	}
	config, err := r.optionalDictionary(properties["D"])
	if err != nil {
		return nil, false, err
	}
	return &optionalContentEvaluator{
		reader:     r,
		ctx:        ctx,
		config:     config,
		refMemo:    map[Reference]bool{},
		directMemo: map[optionalContentKey]optionalContentDirectEntry{},
		active:     map[optionalContentKey]bool{},
	}, true, nil
}

// optionalContentVisibleContext 按文档默认配置及取消上下文判断可选内容可见性
// 入参: ctx 取消上下文, object OCG引用或OCMD字典
// 返回: bool 是否可见, error 配置、表达式、超限或取消错误
func (r *Reader) optionalContentVisibleContext(ctx context.Context, object Object) (bool, error) {
	evaluator, hasOC, err := r.newOptionalContentEvaluator(ctx)
	if err != nil || !hasOC {
		return !hasOC && err == nil, err
	}
	return evaluator.eval(object, 0)
}

// ReadSemanticTree 解析文档Tagged PDF逻辑结构树并展开RoleMap、PDF 2.0命名空间、标准属性及页/MCID映射
// 文档未声明StructTreeRoot时返回nil, nil
// 入参: ctx 取消Context
// 返回: *SemanticTree 语义化结构树, error 解析、结构或取消错误
func (r *Reader) ReadSemanticTree(ctx context.Context) (*SemanticTree, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid structure context")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	rawTree, err := r.StructureTree()
	if err != nil || rawTree == nil {
		return nil, err
	}
	sem := &SemanticTree{
		Reference: rawTree.Reference,
		ByPage:    make(map[Reference]map[int64]*SemanticNode),
		ByObject:  make(map[Reference]*SemanticNode),
		ByRef:     make(map[Reference]*SemanticNode),
		RoleMap:   rawTree.RoleMap,
	}
	var stack []*SemanticNode
	err = r.WalkStructure(ctx, func(depth int, item StructureItem) error {
		if depth < len(stack) {
			stack = stack[:depth]
		}
		switch item.Type {
		case "StructElem":
			nsRef, nsPtr, nsURI, nsRoleMap, err := r.structureNamespace(item.Dictionary["NS"])
			if err != nil {
				return err
			}
			role, err := r.resolveSemanticRole(ctx, item.Tag, nsRef, nsPtr, nsURI, nsRoleMap, rawTree.RoleMap)
			if err != nil {
				return err
			}
			node := &SemanticNode{
				Reference:   item.Reference,
				Role:        role,
				OriginalTag: item.Tag,
				Namespace:   nsURI,
				Page:        item.Page,
				ActualText:  r.structureTextField(item.Dictionary["ActualText"]),
				Alt:         r.structureTextField(item.Dictionary["Alt"]),
				Lang:        r.structureTextField(item.Dictionary["Lang"]),
				Expansion:   r.structureTextField(item.Dictionary["E"]),
				Title:       r.structureTextField(item.Dictionary["T"]),
				Dictionary:  item.Dictionary,
			}
			if item.Dictionary["A"] != nil || item.Dictionary["C"] != nil {
				attrs, aerr := r.StructureAttributes(ctx, item)
				if aerr != nil {
					return aerr
				}
				r.applySemanticAttributes(node, attrs)
			}
			if item.Reference != (Reference{}) {
				sem.ByRef[item.Reference] = node
			}
			if len(stack) == 0 {
				sem.Roots = append(sem.Roots, node)
			} else {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, node)
			}
			stack = append(stack, node)
		case "MCR":
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.MCIDs = append(parent.MCIDs, item.MCID)
				if item.Stream == (Reference{}) {
					pageRef := item.Page
					if pageRef == (Reference{}) {
						pageRef = parent.Page
					}
					if pageRef != (Reference{}) {
						byMCID := sem.ByPage[pageRef]
						if byMCID == nil {
							byMCID = make(map[int64]*SemanticNode)
							sem.ByPage[pageRef] = byMCID
						}
						byMCID[item.MCID] = parent
					}
				}
			}
		case "OBJR":
			if len(stack) > 0 && item.Target != (Reference{}) {
				parent := stack[len(stack)-1]
				parent.Objects = append(parent.Objects, item.Target)
				sem.ByObject[item.Target] = parent
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sem, ctx.Err()
}

// structureNamespace 读取PDF 2.0命名空间对象的引用标识、URI与局部RoleMapNS字典
// 入参: nsObj 命名空间字典或其间接引用
// 返回: Reference 规范化间接引用, uintptr 内联字典指针, string 命名空间URI, Dictionary 局部RoleMapNS字典, error 引用解析错误
func (r *Reader) structureNamespace(nsObj Object) (Reference, uintptr, string, Dictionary, error) {
	if nsObj == nil {
		return Reference{}, 0, "", nil, nil
	}
	ref, val, err := r.resolveIndirect(nsObj)
	if err != nil || val == nil {
		return Reference{}, 0, "", nil, err
	}
	nsDict, ok := val.(Dictionary)
	if !ok {
		return Reference{}, 0, "", nil, nil
	}
	uri := r.structureTextField(nsDict["NS"])
	var ptr uintptr
	if ref == (Reference{}) {
		ptr = reflect.ValueOf(nsDict).Pointer()
	}
	var roleMap Dictionary
	if nsDict["RoleMapNS"] != nil {
		rmVal, err := r.Resolve(nsDict["RoleMapNS"])
		if err != nil {
			return Reference{}, 0, "", nil, err
		}
		roleMap, _ = rmVal.(Dictionary)
	}
	return ref, ptr, uri, roleMap, nil
}

// resolveSemanticRole 沿PDF 2.0跨命名空间RoleMapNS与根RoleMap展开结构角色直至标准角色或链尾，防跨命名空间循环死锁
// 入参: ctx 取消Context, tag 原始角色, nsRef 命名空间间接引用, nsPtr 内联命名空间指针, nsURI 命名空间URI, nsRoles 局部角色映射, rootRoles 根角色映射
// 返回: Name 规范化角色名, error 解析或取消错误
func (r *Reader) resolveSemanticRole(ctx context.Context, tag Name, nsRef Reference, nsPtr uintptr, nsURI string, nsRoles, rootRoles Dictionary) (Name, error) {
	current := tag
	curRef, curPtr, curURI, curRoles := nsRef, nsPtr, nsURI, nsRoles
	seen := make(map[semanticNamespaceKey]bool)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		key := semanticNamespaceKey{nsRef: curRef, nsPtr: curPtr, nsURI: curURI, role: current}
		if seen[key] {
			return current, nil
		}
		seen[key] = true
		if curRoles != nil && curRoles[current] != nil {
			next, err := r.Resolve(curRoles[current])
			if err != nil {
				return "", err
			}
			if arr, ok := next.(Array); ok && len(arr) > 0 {
				roleObj, err := r.Resolve(arr[0])
				if err != nil {
					return "", err
				}
				mapped, ok := roleObj.(Name)
				if !ok {
					return current, nil
				}
				current = mapped
				if len(arr) >= 2 && arr[1] != nil {
					nextRef, nextPtr, nextURI, nextRoles, err := r.structureNamespace(arr[1])
					if err != nil {
						return "", err
					}
					curRef, curPtr, curURI, curRoles = nextRef, nextPtr, nextURI, nextRoles
				} else {
					curRef, curPtr, curURI, curRoles = Reference{}, 0, "", nil
				}
				if isStandardStructureNamespace(curURI) && isStandardStructureRole(current) {
					return current, nil
				}
				continue
			}
			mapped, ok := next.(Name)
			if !ok {
				return current, nil
			}
			current = mapped
			curRef, curPtr, curURI, curRoles = Reference{}, 0, "", nil
			if isStandardStructureRole(current) {
				return current, nil
			}
			continue
		}
		if rootRoles != nil && rootRoles[current] != nil {
			next, err := r.Resolve(rootRoles[current])
			if err != nil {
				return "", err
			}
			mapped, ok := next.(Name)
			if !ok {
				return current, nil
			}
			current = mapped
			curRef, curPtr, curURI, curRoles = Reference{}, 0, "", nil
			if isStandardStructureRole(current) {
				return current, nil
			}
			continue
		}
		return current, nil
	}
}

// structureTextField 解析结构元素中的PDF文本字符串属性为UTF-8文本
// 入参: obj 原始属性对象
// 返回: string UTF-8文本或空串
func (r *Reader) structureTextField(obj Object) string {
	if obj == nil {
		return ""
	}
	v, err := r.Resolve(obj)
	if err != nil || v == nil {
		return ""
	}
	switch s := v.(type) {
	case String:
		if decoded, derr := DecodeTextString(s); derr == nil {
			return decoded
		}
		return string(s)
	case Name:
		return string(s)
	default:
		return ""
	}
}

// applySemanticAttributes 按类属性在前、直接属性在后的覆盖顺序提取Table、List与Layout标准属性
// 入参: node 目标语义节点, attrs 已展开的属性列表
func (r *Reader) applySemanticAttributes(node *SemanticNode, attrs []StructureAttribute) {
	readFloat := func(dict Dictionary, key Name) (*float64, bool) {
		if dict[key] == nil {
			return nil, false
		}
		n, err := r.number(dict[key])
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, false
		}
		return &n, true
	}
	readName := func(dict Dictionary, key Name) (Name, bool) {
		if dict[key] == nil {
			return "", false
		}
		v, err := r.Resolve(dict[key])
		if err != nil {
			return "", false
		}
		n, ok := v.(Name)
		return n, ok
	}
	for _, attr := range attrs {
		d := attr.Dictionary
		if d == nil {
			continue
		}
		switch attr.Owner {
		case "Table":
			if node.Table == nil {
				node.Table = &TableAttributes{ColSpan: 1, RowSpan: 1}
			}
			if v, err := r.Resolve(d["ColSpan"]); err == nil {
				if n, ok := v.(Integer); ok && n > 0 && int64(n) <= int64(math.MaxInt) {
					node.Table.ColSpan = int(n)
				}
			}
			if v, err := r.Resolve(d["RowSpan"]); err == nil {
				if n, ok := v.(Integer); ok && n > 0 && int64(n) <= int64(math.MaxInt) {
					node.Table.RowSpan = int(n)
				}
			}
			if scope, ok := readName(d, "Scope"); ok {
				node.Table.Scope = scope
			}
			if v, err := r.Resolve(d["Headers"]); err == nil {
				if arr, ok := v.(Array); ok {
					headers := make([]string, 0, len(arr))
					for _, item := range arr {
						if text := r.structureTextField(item); text != "" {
							headers = append(headers, text)
						}
					}
					node.Table.Headers = headers
				}
			}
			if summary := r.structureTextField(d["Summary"]); summary != "" {
				node.Table.Summary = summary
			}
		case "List":
			if num, ok := readName(d, "ListNumbering"); ok {
				if node.List == nil {
					node.List = &ListAttributes{}
				}
				node.List.ListNumbering = num
			}
		case "Layout":
			var lay *LayoutAttributes
			ensureLayout := func() *LayoutAttributes {
				if node.Layout == nil {
					node.Layout = &LayoutAttributes{}
				}
				lay = node.Layout
				return lay
			}
			if d["BBox"] != nil {
				if rect, rerr := r.rectangle(d["BBox"]); rerr == nil {
					ensureLayout().BBox = &rect
				}
			}
			if v, ok := readName(d, "Placement"); ok {
				ensureLayout().Placement = v
			}
			if v, ok := readName(d, "WritingMode"); ok {
				ensureLayout().WritingMode = v
			}
			if v, ok := readName(d, "TextAlign"); ok {
				ensureLayout().TextAlign = v
			}
			if v, ok := readFloat(d, "LineHeight"); ok {
				ensureLayout().LineHeight = v
			}
			if v, ok := readFloat(d, "StartIndent"); ok {
				ensureLayout().StartIndent = v
			}
			if v, ok := readFloat(d, "SpaceBefore"); ok {
				ensureLayout().SpaceBefore = v
			}
			if v, ok := readFloat(d, "SpaceAfter"); ok {
				ensureLayout().SpaceAfter = v
			}
		}
	}
}

// optionalDictionary 解析可缺省的可选内容字典
// 入参: object 字典或引用
// 返回: Dictionary 字典, error 类型错误
func (r *Reader) optionalDictionary(object Object) (Dictionary, error) {
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return nil, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid optional content dictionary")
	}
	return dict, nil
}

// Lookup 按页面引用与MCID快速查找对应的语义结构节点
// 入参: page 页面间接引用, mcid 标记内容标识
// 返回: *SemanticNode 语义节点，未命中时为nil
func (t *SemanticTree) Lookup(page Reference, mcid int64) *SemanticNode {
	if t == nil || t.ByPage == nil {
		return nil
	}
	byMCID := t.ByPage[page]
	if byMCID == nil {
		return nil
	}
	return byMCID[mcid]
}

// eval 递归求解成员策略、组状态及可见性表达式，带记忆化、步数上限与环路检测
// 入参: object 组或表达式, depth 嵌套深度
// 返回: bool 是否可见, error 解析、环路、超限或取消错误
func (e *optionalContentEvaluator) eval(object Object, depth int) (bool, error) {
	if depth == 0 {
		defer clear(e.directMemo)
	}
	if err := e.ctx.Err(); err != nil {
		return false, err
	}
	e.steps++
	if e.steps > maxOptionalContentSteps {
		return false, fmt.Errorf("%w: optional content evaluation step limit exceeded", ErrStreamLimitExceeded)
	}
	if depth >= 64 {
		return false, fmt.Errorf("optional content recursion limit exceeded")
	}
	ref, value, err := e.reader.resolveIndirect(object)
	if err != nil {
		return false, err
	}
	isRef := ref != (Reference{})
	var key optionalContentKey
	hasKey := false
	if isRef {
		key, hasKey = optionalContentKey{ref: ref}, true
	} else {
		switch current := value.(type) {
		case Dictionary:
			if ptr := reflect.ValueOf(current).Pointer(); ptr != 0 {
				key, hasKey = optionalContentKey{kind: 1, ptr: ptr}, true
			}
		case Array:
			if len(current) > 0 {
				if ptr := reflect.ValueOf(current).Pointer(); ptr != 0 {
					key, hasKey = optionalContentKey{kind: 2, ptr: ptr, length: len(current)}, true
				}
			}
		}
	}
	if hasKey {
		if e.active[key] {
			return false, fmt.Errorf("cyclic optional content reference")
		}
		if isRef {
			if cached, ok := e.refMemo[ref]; ok {
				return cached, nil
			}
		} else if cached, ok := e.directMemo[key]; ok {
			return cached.visible, nil
		}
		e.active[key] = true
		defer delete(e.active, key)
	}
	result, err := e.evalValue(ref, value, depth)
	if err != nil {
		return false, err
	}
	if hasKey {
		if isRef {
			if len(e.refMemo) >= maxOptionalContentSteps {
				clear(e.refMemo)
			}
			e.refMemo[ref] = result
		} else {
			e.directMemo[key] = optionalContentDirectEntry{keep: value, visible: result}
		}
	}
	return result, nil
}

// evalValue 对已解析的可选内容数组或字典节点执行求值
// 入参: ref 规范化间接引用, value 已解析对象, depth 嵌套深度
// 返回: bool 是否可见, error 格式、策略或取消错误
func (e *optionalContentEvaluator) evalValue(ref Reference, value Object, depth int) (bool, error) {
	if expression, ok := value.(Array); ok {
		if len(expression) < 2 {
			return false, fmt.Errorf("invalid optional content expression")
		}
		opVal, err := e.reader.Resolve(expression[0])
		if err != nil {
			return false, err
		}
		op, ok := opVal.(Name)
		if !ok || op != "And" && op != "Or" && op != "Not" || op == "Not" && len(expression) != 2 {
			return false, fmt.Errorf("invalid optional content expression operator")
		}
		result := op == "And"
	expr:
		for _, operand := range expression[1:] {
			state, err := e.eval(operand, depth+1)
			if err != nil {
				return false, err
			}
			switch op {
			case "And":
				if !state {
					result = false
					break expr
				}
			case "Or":
				if state {
					result = true
					break expr
				}
			case "Not":
				result = !state
			}
		}
		return result, nil
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return false, fmt.Errorf("invalid optional content object")
	}
	kind, err := e.reader.Resolve(dict["Type"])
	if err != nil {
		return false, err
	}
	switch kind {
	case Name("OCG"):
		return e.groupState(ref, dict)
	case Name("OCMD"):
		if dict["VE"] != nil {
			ve, err := e.reader.Resolve(dict["VE"])
			if err != nil {
				return false, err
			}
			if ve != nil {
				if _, ok := ve.(Array); !ok {
					return false, fmt.Errorf("invalid optional content expression")
				}
				return e.eval(dict["VE"], depth+1)
			}
		}
		groups, err := e.reader.Resolve(dict["OCGs"])
		if err != nil {
			return false, err
		}
		if groups == nil {
			return true, nil
		}
		list, ok := groups.(Array)
		if !ok {
			list = Array{dict["OCGs"]}
		}
		if len(list) == 0 {
			return true, nil
		}
		policy, err := e.reader.Resolve(dict["P"])
		if err != nil {
			return false, err
		}
		if policy == nil {
			policy = Name("AnyOn")
		}
		if policy != Name("AnyOn") && policy != Name("AllOn") && policy != Name("AnyOff") && policy != Name("AllOff") {
			return false, fmt.Errorf("invalid optional content policy")
		}
		all := policy == Name("AllOn") || policy == Name("AllOff")
		result := all
		count := 0
		for _, group := range list {
			if err := e.ctx.Err(); err != nil {
				return false, err
			}
			resolved, err := e.reader.Resolve(group)
			if err != nil {
				return false, err
			}
			if resolved == nil {
				e.steps++
				if e.steps > maxOptionalContentSteps {
					return false, fmt.Errorf("%w: optional content evaluation step limit exceeded", ErrStreamLimitExceeded)
				}
				continue
			}
			count++
			state, err := e.eval(group, depth+1)
			if err != nil {
				return false, err
			}
			if policy == Name("AnyOff") || policy == Name("AllOff") {
				state = !state
			}
			if all {
				if !state {
					result = false
					break
				}
			} else if state {
				result = true
				break
			}
		}
		if count == 0 {
			return true, nil
		}
		return result, nil
	default:
		return false, fmt.Errorf("invalid optional content type")
	}
}

// intents 解析可选内容意图名称列表，缺省视为View
// 入参: object 意图名称或数组
// 返回: []Name 意图名称列表, error 解析、超限或取消错误
func (e *optionalContentEvaluator) intents(object Object) ([]Name, error) {
	if err := e.ctx.Err(); err != nil {
		return nil, err
	}
	value, err := e.reader.Resolve(object)
	if err != nil {
		return nil, err
	}
	if value == nil {
		return []Name{"View"}, nil
	}
	if name, ok := value.(Name); ok {
		return []Name{name}, nil
	}
	array, ok := value.(Array)
	if !ok {
		return nil, fmt.Errorf("invalid optional content intent")
	}
	if len(array) > maxOptionalContentSteps-e.steps {
		return nil, fmt.Errorf("%w: optional content evaluation step limit exceeded", ErrStreamLimitExceeded)
	}
	resolved := make([]Name, len(array))
	for i, item := range array {
		if i&255 == 0 {
			if err := e.ctx.Err(); err != nil {
				return nil, err
			}
		}
		e.steps++
		item, err := e.reader.Resolve(item)
		if err != nil {
			return nil, err
		}
		name, ok := item.(Name)
		if !ok {
			return nil, fmt.Errorf("invalid optional content intent")
		}
		resolved[i] = name
	}
	return resolved, nil
}

// loadGroupStates 懒加载默认配置的基础状态与显式开关列表，规范化间接引用链
// 返回: error 配置、超限或取消错误
func (e *optionalContentEvaluator) loadGroupStates() error {
	if e.stateReady {
		return nil
	}
	baseState, err := e.reader.Resolve(e.config["BaseState"])
	if err != nil {
		return err
	}
	state := true
	switch baseState {
	case nil, Name("ON"), Name("Unchanged"):
	case Name("OFF"):
		state = false
	default:
		return fmt.Errorf("invalid optional content base state")
	}
	groupStates := map[Reference]bool{}
	for _, key := range []Name{"ON", "OFF"} {
		value, err := e.reader.Resolve(e.config[key])
		if err != nil {
			return err
		}
		if value == nil {
			continue
		}
		list, ok := value.(Array)
		if !ok {
			return fmt.Errorf("invalid optional content state list")
		}
		if err := e.ctx.Err(); err != nil {
			return err
		}
		if len(list) > maxOptionalContentSteps-e.steps {
			return fmt.Errorf("%w: optional content evaluation step limit exceeded", ErrStreamLimitExceeded)
		}
		on := key == "ON"
		for i, item := range list {
			if i&255 == 0 {
				if err := e.ctx.Err(); err != nil {
					return err
				}
			}
			e.steps++
			if _, ok := item.(Reference); !ok {
				return fmt.Errorf("invalid optional content group reference")
			}
			ref, err := e.reader.resolveIndirectReference(item)
			if err != nil {
				return err
			}
			groupStates[ref] = on
		}
	}
	e.baseState, e.groupStates, e.stateReady = state, groupStates, true
	return nil
}

// loadDictStates 为直接传入的OCG字典按指针建立开关索引
// 返回: error 引用解析、超限或取消错误
func (e *optionalContentEvaluator) loadDictStates() error {
	if e.dictReady {
		return nil
	}
	if err := e.ctx.Err(); err != nil {
		return err
	}
	if len(e.groupStates) > maxOptionalContentSteps-e.steps {
		return fmt.Errorf("%w: optional content evaluation step limit exceeded", ErrStreamLimitExceeded)
	}
	dictStates := map[uintptr]optionalContentDictState{}
	index := 0
	for ref, on := range e.groupStates {
		if index&255 == 0 {
			if err := e.ctx.Err(); err != nil {
				return err
			}
		}
		index++
		e.steps++
		resolved, err := e.reader.Resolve(ref)
		if err != nil {
			return err
		}
		if dict, ok := resolved.(Dictionary); ok {
			if ptr := reflect.ValueOf(dict).Pointer(); ptr != 0 {
				dictStates[ptr] = optionalContentDictState{dict: dict, on: on}
			}
		}
	}
	e.dictStates, e.dictReady = dictStates, true
	return nil
}

// groupState 按配置意图、基础状态和显式开关确定组状态
// 入参: currentRef 规范化后的组引用，直接字典时为零值, group 组字典
// 返回: bool 是否可见, error 配置、超限或取消错误
func (e *optionalContentEvaluator) groupState(currentRef Reference, group Dictionary) (bool, error) {
	a, err := e.intents(group["Intent"])
	if err != nil {
		return false, err
	}
	if !e.intentsReady {
		b, err := e.intents(e.config["Intent"])
		if err != nil {
			return false, err
		}
		set := make(map[Name]bool, len(b))
		for i, y := range b {
			if i&255 == 0 {
				if err := e.ctx.Err(); err != nil {
					return false, err
				}
			}
			if y == Name("All") {
				e.configIntentAll = true
				break
			}
			set[y] = true
		}
		e.configIntentSet, e.intentsReady = set, true
	}
	match := e.configIntentAll && len(a) > 0
	if !match {
		for i, x := range a {
			if i&255 == 0 {
				if err := e.ctx.Err(); err != nil {
					return false, err
				}
			}
			e.steps++
			if e.steps > maxOptionalContentSteps {
				return false, fmt.Errorf("%w: optional content evaluation step limit exceeded", ErrStreamLimitExceeded)
			}
			if e.configIntentSet[x] || x == Name("All") && len(e.configIntentSet) > 0 {
				match = true
				break
			}
		}
	}
	if !match {
		return true, nil
	}
	if err := e.loadGroupStates(); err != nil {
		return false, err
	}
	if currentRef != (Reference{}) {
		if state, ok := e.groupStates[currentRef]; ok {
			return state, nil
		}
		return e.baseState, nil
	}
	if err := e.loadDictStates(); err != nil {
		return false, err
	}
	if ptr := reflect.ValueOf(group).Pointer(); ptr != 0 {
		if state, ok := e.dictStates[ptr]; ok {
			return state.on, nil
		}
	}
	return e.baseState, nil
}

// optionalVisible 使用调用方状态或页面级缓存的默认配置求值器判断可选内容是否绘制
// 入参: object 可选内容属性
// 返回: bool 是否可见, error 配置、超限或取消错误
func (p *pageInterpreter) optionalVisible(object Object) (bool, error) {
	if err := p.ctx.Err(); err != nil {
		return false, err
	}
	value, err := p.reader.Resolve(object)
	if err != nil {
		return false, err
	}
	if value == nil {
		return true, nil
	}
	if p.visitor.OptionalContent != nil {
		return p.visitor.OptionalContent(object)
	}
	walk := p.ensureWalkState()
	if walk.ocReader != p.reader {
		evaluator, hasOC, err := p.reader.newOptionalContentEvaluator(p.ctx)
		if err != nil {
			return false, err
		}
		walk.ocReader = p.reader
		walk.ocEvaluator = evaluator
		walk.ocNone = !hasOC
	}
	if walk.ocNone {
		return true, p.ctx.Err()
	}
	evaluator := walk.ocEvaluator
	evaluator.ctx = p.ctx
	evaluator.steps = 0
	clear(evaluator.active)
	return evaluator.eval(object, 0)
}
