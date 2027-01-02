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
	"strings"
)

// 页面只读图元树节点类型枚举
const (
	SceneNodeText SceneNodeKind = iota
	SceneNodePath
	SceneNodeImage
	SceneNodeGroup
	SceneNodeShading
)

// 矢量路径几何分类枚举
const (
	PathGeometryGeneral PathGeometryKind = iota
	PathGeometryRect
	PathGeometryHLine
	PathGeometryVLine
)

// SceneNodeKind 标识页面场景节点承载的具体图元类型
type SceneNodeKind uint8

// PathGeometryKind 标识矢量路径在页面用户空间中的几何形态分类
type PathGeometryKind uint8

// PageSceneOptions 配置单页只读图元树提取行为
// OptionalContent覆盖可选内容可见性判断，nil采用文档默认配置
// IncludeHiddenText为nil或true时保留Tr=3等隐藏文字层，为false时过滤隐藏文字节点
// Warning接收可恢复的页面内容流诊断信息
type PageSceneOptions struct {
	OptionalContent   func(Object) (bool, error)
	Reference         ReferenceResolver
	ColorantDevice    *ColorantDevice
	Halftones         map[string]*Halftone
	Warning           func(Diagnostic)
	IncludeHiddenText *bool
}

// PageScene 保存单页按精确绘制顺序组织的无过早光栅化只读图元树
type PageScene struct {
	Page     *Page
	MediaBox Rectangle
	CropBox  Rectangle
	Rotation int
	UserUnit float64
	Nodes    []*SceneNode
}

// SceneClip 保存单层裁剪路径及其几何分类、外接边界与轴对齐矩形标记
type SceneClip struct {
	Path      Path
	Geometry  PathGeometryKind
	Bounds    Rectangle
	HasBounds bool
	HasRect   bool
}

// SceneNode 表示页面图元树中的单个有序绘制节点，Kind指示对应有效载荷字段
type SceneNode struct {
	Kind     SceneNodeKind
	Order    int
	Clips    []SceneClip
	Sequence *ContentSequence
	MCID     int64
	HasMCID  bool
	Artifact *ArtifactInfo
	Text     *SceneText
	Path     *ScenePath
	Image    *SceneImage
	Group    *SceneGroup
	Shading  *SceneShading
}

// SceneText 保存文字图元的字体描述符、排版信号、定位边界与渲染样式
type SceneText struct {
	Mark       TextMark
	Descriptor *FontDescriptor
	FontName   string
	Size       float64
	RawMode    int
	Mode       int
	TextRise   float64
	Leading    float64
	CharSpace  float64
	WordSpace  float64
	Text       string
	ActualText string
	Bounds     Rectangle
	HasBounds  bool
	Hidden     bool
}

// ScenePath 保存矢量路径图元的几何分类、边界、描边矩阵与完整样式
type ScenePath struct {
	Path         Path
	Style        Style
	Fill         bool
	Stroke       bool
	StrokeMatrix Matrix
	Geometry     PathGeometryKind
	Bounds       Rectangle
	HasBounds    bool
}

// SceneImage 保存图像图元的原生Image句柄、页面变换矩阵、外接边界与绘制样式
type SceneImage struct {
	Image  *Image
	Matrix Matrix
	Style  Style
	Bounds Rectangle
}

// SceneGroup 保存透明组属性及按绘制顺序排列的子图元节点列表
type SceneGroup struct {
	Page            bool
	Alpha           float64
	AlphaIsShape    bool
	Isolated        bool
	Knockout        bool
	BlendMode       Name
	SoftMask        *SoftMask
	ColorSpace      *ColorSpace
	ColorConversion ColorConversion
	RenderingIntent Name
	Reference       Reference
	Stream          *Stream
	Bounds          Rectangle
	Matrix          Matrix
	OuterClips      int
	Children        []*SceneNode
}

// SceneShading 保存独立渐变或网格着色图元的画刷、覆盖路径、边界与样式
type SceneShading struct {
	Paint  Paint
	Path   Path
	Style  Style
	Bounds Rectangle
}

// sceneSeqMeta 保存单页内容序列的继承MCID与Artifact解析缓存
type sceneSeqMeta struct {
	mcid     int64
	hasMCID  bool
	artifact *ArtifactInfo
}

// pageSceneCollector 维护单页图元树提取过程中的全局顺序编号、裁剪链切片缓存与内容序列元数据缓存
type pageSceneCollector struct {
	order         int
	includeHidden bool
	clipCache     map[*ClipNode][]SceneClip
	seqCache      map[*ContentSequence]sceneSeqMeta
}

// classifyScenePath 计算扁平路径外接边界并识别轴对齐矩形、水平线段与垂直线段
// 入参: path 页面用户空间路径
// 返回: PathGeometryKind 几何分类, Rectangle 外接矩形, bool 是否存在有效几何点
func classifyScenePath(path Path) (PathGeometryKind, Rectangle, bool) {
	if len(path.Points) == 0 {
		return PathGeometryGeneral, Rectangle{}, false
	}
	first := path.Points[0]
	bounds := Rectangle{XMin: first.X, YMin: first.Y, XMax: first.X, YMax: first.Y}
	for _, pt := range path.Points[1:] {
		bounds.XMin = min(bounds.XMin, pt.X)
		bounds.YMin = min(bounds.YMin, pt.Y)
		bounds.XMax = max(bounds.XMax, pt.X)
		bounds.YMax = max(bounds.YMax, pt.Y)
	}
	const eps = 1e-5
	if len(path.Text) > 0 {
		return PathGeometryGeneral, bounds, true
	}
	if len(path.Points) >= 2 && (len(path.Ops) == 2 && path.Ops[0] == PathMoveTo && path.Ops[1] == PathLineTo || len(path.Ops) == 3 && path.Ops[0] == PathMoveTo && path.Ops[1] == PathLineTo && path.Ops[2] == PathClose) {
		p0, p1 := path.Points[0], path.Points[1]
		dx, dy := math.Abs(p1.X-p0.X), math.Abs(p1.Y-p0.Y)
		if dy <= eps && dx > eps {
			return PathGeometryHLine, bounds, true
		}
		if dx <= eps && dy > eps {
			return PathGeometryVLine, bounds, true
		}
		return PathGeometryGeneral, bounds, true
	}
	if bounds.XMax-bounds.XMin <= eps || bounds.YMax-bounds.YMin <= eps {
		return PathGeometryGeneral, bounds, true
	}
	isAxisAlignedRect := func(corners [4]Point) bool {
		for i := range 4 {
			a, b := corners[i], corners[(i+1)%4]
			dx, dy := math.Abs(b.X-a.X), math.Abs(b.Y-a.Y)
			if !(dx <= eps && dy > eps || dy <= eps && dx > eps) {
				return false
			}
		}
		return true
	}
	if len(path.Ops) == 5 && path.Ops[0] == PathMoveTo && path.Ops[1] == PathLineTo && path.Ops[2] == PathLineTo && path.Ops[3] == PathLineTo && path.Ops[4] == PathClose && len(path.Points) == 4 {
		if isAxisAlignedRect([4]Point{path.Points[0], path.Points[1], path.Points[2], path.Points[3]}) {
			return PathGeometryRect, bounds, true
		}
	}
	if (len(path.Ops) == 5 || len(path.Ops) == 6 && path.Ops[5] == PathClose) && path.Ops[0] == PathMoveTo && path.Ops[1] == PathLineTo && path.Ops[2] == PathLineTo && path.Ops[3] == PathLineTo && path.Ops[4] == PathLineTo && len(path.Points) == 5 {
		if math.Abs(path.Points[4].X-path.Points[0].X) <= eps && math.Abs(path.Points[4].Y-path.Points[0].Y) <= eps {
			if isAxisAlignedRect([4]Point{path.Points[0], path.Points[1], path.Points[2], path.Points[3]}) {
				return PathGeometryRect, bounds, true
			}
		}
	}
	return PathGeometryGeneral, bounds, true
}

// sceneUnitSquareBounds 将图像单位方形[0,1]x[0,1]变换为页面用户空间外接矩形
// 入参: m 单位方形到页面坐标的仿射矩阵
// 返回: Rectangle 页面空间外接矩形
func sceneUnitSquareBounds(m Matrix) Rectangle {
	corners := [4]Point{
		m.Apply(Point{0, 0}),
		m.Apply(Point{1, 0}),
		m.Apply(Point{0, 1}),
		m.Apply(Point{1, 1}),
	}
	rect := Rectangle{XMin: corners[0].X, YMin: corners[0].Y, XMax: corners[0].X, YMax: corners[0].Y}
	for _, pt := range corners[1:] {
		rect.XMin = min(rect.XMin, pt.X)
		rect.YMin = min(rect.YMin, pt.Y)
		rect.XMax = max(rect.XMax, pt.X)
		rect.YMax = max(rect.YMax, pt.Y)
	}
	return rect
}

// isSceneShadingPaint 判断画刷是否为渐变或网格着色对象
// 入参: paint 填充画刷
// 返回: bool 是否为着色画刷
func isSceneShadingPaint(paint Paint) bool {
	return paint.Axial != nil || paint.Radial != nil || paint.Function != nil || paint.Mesh != nil || paint.Shading != nil
}

// buildSceneText 组装文字节点的字体描述符、拼接文本、替换文本与聚合边界矩形
// 入参: mark 原始文字绘制标记
// 返回: *SceneText 文字场景载荷
func buildSceneText(mark TextMark) *SceneText {
	var text string
	switch len(mark.Glyphs) {
	case 0:
	case 1:
		text = mark.Glyphs[0].Text
	default:
		total := 0
		for _, g := range mark.Glyphs {
			total += len(g.Text)
		}
		if total > 0 {
			var textBuf strings.Builder
			textBuf.Grow(total)
			for _, g := range mark.Glyphs {
				if g.Text != "" {
					textBuf.WriteString(g.Text)
				}
			}
			text = textBuf.String()
		}
	}
	bounds, hasBounds := sceneTextBounds(mark)
	var desc *FontDescriptor
	fontName := ""
	if mark.Font != nil {
		desc = mark.Font.Descriptor
		fontName = mark.Font.Name
	}
	actualText := ""
	if mark.Replacement != nil {
		actualText = mark.Replacement.Text
	}
	return &SceneText{
		Mark:       mark,
		Descriptor: desc,
		FontName:   fontName,
		Size:       mark.EffectiveSize(),
		RawMode:    mark.RawMode,
		Mode:       mark.Mode,
		TextRise:   mark.TextRise,
		Leading:    mark.Leading,
		CharSpace:  mark.CharSpacing,
		WordSpace:  mark.WordSpacing,
		Text:       text,
		ActualText: actualText,
		Bounds:     bounds,
		HasBounds:  hasBounds,
		Hidden:     mark.RawMode == 3 || mark.Mode == 3,
	}
}

// sceneTextBounds 批量计算文字标记的外接边界，常规同基线或轴对齐场景合并文本空间包围盒后仅做1次4角点变换
// 入参: mark 原始文字绘制标记
// 返回: Rectangle 页面用户空间外接矩形, bool 是否存在有效边界
func sceneTextBounds(mark TextMark) (Rectangle, bool) {
	n := min(len(mark.Glyphs), len(mark.Positions))
	if n == 0 {
		return Rectangle{}, false
	}
	ascent, descent := 800.0, -200.0
	vertical := false
	if mark.Font != nil {
		vertical = mark.Font.Vertical
		if mark.Font.Descriptor != nil && (mark.Font.Descriptor.Ascent != 0 || mark.Font.Descriptor.Descent != 0) && mark.Font.Descriptor.Ascent > mark.Font.Descriptor.Descent {
			ascent, descent = mark.Font.Descriptor.Ascent, mark.Font.Descriptor.Descent
		} else if mark.Font.BoundingBox != nil && mark.Font.BoundingBox.YMax > mark.Font.BoundingBox.YMin {
			ascent, descent = mark.Font.BoundingBox.YMax, mark.Font.BoundingBox.YMin
		} else if mark.Font.FallbackBoundingBox != nil && mark.Font.FallbackBoundingBox.YMax > mark.Font.FallbackBoundingBox.YMin {
			ascent, descent = mark.Font.FallbackBoundingBox.YMax, mark.Font.FallbackBoundingBox.YMin
		} else if mark.Font.type3Bounds != nil && mark.Font.type3Bounds.YMax > mark.Font.type3Bounds.YMin {
			b := mark.Font.type3Bounds
			p0 := mark.Font.type3Matrix.Apply(Point{b.XMin, b.YMin})
			p1 := mark.Font.type3Matrix.Apply(Point{b.XMax, b.YMin})
			p2 := mark.Font.type3Matrix.Apply(Point{b.XMin, b.YMax})
			p3 := mark.Font.type3Matrix.Apply(Point{b.XMax, b.YMax})
			lo := min(min(p0.Y, p1.Y), min(p2.Y, p3.Y)) * 1000
			hi := max(max(p0.Y, p1.Y), max(p2.Y, p3.Y)) * 1000
			if hi > lo {
				ascent, descent = hi, lo
			}
		}
	}
	hscale := mark.HorizontalScale
	if hscale == 0 {
		hscale = 1
	}
	scale := mark.Size / 1000
	widthScale := scale * hscale
	descOff := descent * scale
	ascOff := ascent * scale
	m := mark.Matrix
	axisAligned := (m[1] == 0 && m[2] == 0) || (m[0] == 0 && m[3] == 0)
	firstY := mark.Positions[0].Y
	canBatch := true
	var txMin, txMax, tyMin, tyMax float64
	for idx := range n {
		pos := mark.Positions[idx]
		if !axisAligned && pos.Y != firstY {
			canBatch = false
			break
		}
		w := mark.Glyphs[idx].Width * widthScale
		if vertical && w == 0 {
			w = mark.Size * hscale
		}
		x0, x1 := pos.X, pos.X+w
		if x0 > x1 {
			x0, x1 = x1, x0
		}
		y0, y1 := pos.Y+descOff, pos.Y+ascOff
		if y0 > y1 {
			y0, y1 = y1, y0
		}
		if math.IsNaN(x0) || math.IsInf(x0, 0) || math.IsNaN(x1) || math.IsInf(x1, 0) || math.IsNaN(y0) || math.IsInf(y0, 0) || math.IsNaN(y1) || math.IsInf(y1, 0) {
			canBatch = false
			break
		}
		if idx == 0 {
			txMin, txMax, tyMin, tyMax = x0, x1, y0, y1
		} else {
			txMin = min(txMin, x0)
			txMax = max(txMax, x1)
			tyMin = min(tyMin, y0)
			tyMax = max(tyMax, y1)
		}
	}
	if canBatch {
		corners := [4]Point{
			m.Apply(Point{txMin, tyMin}),
			m.Apply(Point{txMax, tyMin}),
			m.Apply(Point{txMin, tyMax}),
			m.Apply(Point{txMax, tyMax}),
		}
		rect := Rectangle{XMin: corners[0].X, YMin: corners[0].Y, XMax: corners[0].X, YMax: corners[0].Y}
		valid := pointFinite(corners[0])
		for _, pt := range corners[1:] {
			if !pointFinite(pt) {
				valid = false
				break
			}
			rect.XMin = min(rect.XMin, pt.X)
			rect.YMin = min(rect.YMin, pt.Y)
			rect.XMax = max(rect.XMax, pt.X)
			rect.YMax = max(rect.YMax, pt.Y)
		}
		if valid && rectFinite(rect) {
			return rect, true
		}
	}
	var bounds Rectangle
	hasBounds := false
	for idx := range n {
		pos := mark.Positions[idx]
		w := mark.Glyphs[idx].Width * widthScale
		if vertical && w == 0 {
			w = mark.Size * hscale
		}
		x0, x1 := pos.X, pos.X+w
		if x0 > x1 {
			x0, x1 = x1, x0
		}
		y0, y1 := pos.Y+descOff, pos.Y+ascOff
		if y0 > y1 {
			y0, y1 = y1, y0
		}
		corners := [4]Point{
			m.Apply(Point{x0, y0}),
			m.Apply(Point{x1, y0}),
			m.Apply(Point{x0, y1}),
			m.Apply(Point{x1, y1}),
		}
		if !pointFinite(corners[0]) || !pointFinite(corners[1]) || !pointFinite(corners[2]) || !pointFinite(corners[3]) {
			continue
		}
		rect := Rectangle{
			XMin: min(min(corners[0].X, corners[1].X), min(corners[2].X, corners[3].X)),
			YMin: min(min(corners[0].Y, corners[1].Y), min(corners[2].Y, corners[3].Y)),
			XMax: max(max(corners[0].X, corners[1].X), max(corners[2].X, corners[3].X)),
			YMax: max(max(corners[0].Y, corners[1].Y), max(corners[2].Y, corners[3].Y)),
		}
		if !rectFinite(rect) {
			continue
		}
		if !hasBounds {
			bounds, hasBounds = rect, true
		} else {
			bounds.XMin = min(bounds.XMin, rect.XMin)
			bounds.YMin = min(bounds.YMin, rect.YMin)
			bounds.XMax = max(bounds.XMax, rect.XMax)
			bounds.YMax = max(bounds.YMax, rect.YMax)
		}
	}
	return bounds, hasBounds
}

// ExtractPageScene 按精确绘制顺序提取单页只读图元树，保留完整裁剪链、变换矩阵、路径几何、字体排版信号、透明组与原生Image句柄
// 入参: ctx 取消上下文, page 目标页面, opts 提取配置选项
// 返回: *PageScene 页面只读图元树, error 参数、解释或取消错误
func (r *Reader) ExtractPageScene(ctx context.Context, page *Page, opts PageSceneOptions) (*PageScene, error) {
	if r == nil || page == nil {
		return nil, fmt.Errorf("invalid page scene context")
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
	includeHidden := true
	if opts.IncludeHiddenText != nil {
		includeHidden = *opts.IncludeHiddenText
	}
	collector := &pageSceneCollector{
		includeHidden: includeHidden,
		clipCache:     make(map[*ClipNode][]SceneClip),
	}
	scene := &PageScene{
		Page:     page,
		MediaBox: page.MediaBox,
		CropBox:  page.CropBox,
		Rotation: page.Rotation,
		UserUnit: page.UserUnit,
	}
	visitor := collector.visitorFor(&scene.Nodes, opts)
	if err := r.WalkPage(ctx, page, visitor); err != nil {
		return nil, err
	}
	return scene, ctx.Err()
}

// clipsFromNode 将不可变裁剪链表按从外到内顺序转换为带几何分类的SceneClip切片并按尾节点复用缓存
// 入参: head 裁剪链表尾节点
// 返回: []SceneClip 完整裁剪链切片
func (c *pageSceneCollector) clipsFromNode(head *ClipNode) []SceneClip {
	if head == nil {
		return nil
	}
	if cached, ok := c.clipCache[head]; ok {
		return cached
	}
	var missing []*ClipNode
	var base []SceneClip
	for cur := head; cur != nil; cur = cur.Parent {
		if cached, ok := c.clipCache[cur]; ok {
			base = cached
			break
		}
		missing = append(missing, cur)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		node := missing[i]
		geom, bounds, hasBounds := classifyScenePath(node.Path)
		item := SceneClip{
			Path:      node.Path,
			Geometry:  geom,
			Bounds:    bounds,
			HasBounds: hasBounds,
			HasRect:   geom == PathGeometryRect,
		}
		next := make([]SceneClip, len(base)+1)
		copy(next, base)
		next[len(base)] = item
		c.clipCache[node] = next
		base = next
	}
	return base
}

// seqMeta 沿祖先链迭代回填内容序列的MCID与Artifact信息，避免深嵌套区段递归栈溢出与重复遍历
// 入参: seq 当前内容序列
// 返回: sceneSeqMeta 解析后的元数据快照
func (c *pageSceneCollector) seqMeta(seq *ContentSequence) sceneSeqMeta {
	if seq == nil {
		return sceneSeqMeta{}
	}
	if cached, ok := c.seqCache[seq]; ok {
		return cached
	}
	var missing []*ContentSequence
	var meta sceneSeqMeta
	for cur := seq; cur != nil; cur = cur.Parent {
		if cached, ok := c.seqCache[cur]; ok {
			meta = cached
			break
		}
		missing = append(missing, cur)
	}
	if c.seqCache == nil {
		c.seqCache = make(map[*ContentSequence]sceneSeqMeta, len(missing))
	}
	for i := len(missing) - 1; i >= 0; i-- {
		cur := missing[i]
		if cur.HasMCID {
			meta.mcid, meta.hasMCID = cur.MCID, true
		} else if cur.Properties != nil && cur.Properties["MCID"] != nil {
			val := cur.Properties["MCID"]
			if cur.Reader != nil {
				if resolved, err := cur.Reader.Resolve(val); err == nil {
					val = resolved
				} else {
					val = nil
				}
			}
			if n, ok := val.(Integer); ok && n >= 0 {
				meta.mcid, meta.hasMCID = int64(n), true
			}
		}
		if cur.Tag == "Artifact" {
			art := parseArtifactNode(cur)
			meta.artifact = &art
		}
		c.seqCache[cur] = meta
	}
	return meta
}

// newNode 构造附带全局顺序号、裁剪链、MCID与Artifact信息的场景节点框架
// 入参: kind 节点类型, seq 内容序列, clips 裁剪链表
// 返回: *SceneNode 节点基础结构
func (c *pageSceneCollector) newNode(kind SceneNodeKind, seq *ContentSequence, clips *ClipNode) *SceneNode {
	node := &SceneNode{
		Kind:     kind,
		Order:    c.order,
		Clips:    c.clipsFromNode(clips),
		Sequence: seq,
	}
	c.order++
	if seq != nil {
		meta := c.seqMeta(seq)
		if meta.hasMCID {
			node.MCID, node.HasMCID = meta.mcid, true
		}
		node.Artifact = meta.artifact
	}
	return node
}

// visitorFor 为指定目标节点列表构造页面内容访问器，递归收集透明组子节点并按序展开普通表单
// 入参: target 当前层级的输出节点列表指针, opts 页面场景提取选项
// 返回: Visitor 页面内容访问器
func (c *pageSceneCollector) visitorFor(target *[]*SceneNode, opts PageSceneOptions) Visitor {
	var v Visitor
	v = Visitor{
		OptionalContent:     opts.OptionalContent,
		Reference:           opts.Reference,
		ColorantDevice:      opts.ColorantDevice,
		Halftones:           opts.Halftones,
		Warning:             opts.Warning,
		skipMCIDProps:       true,
		ignoreUnpreservedMC: true,
		Path: func(mark PathMark) error {
			geom, bounds, hasBounds := classifyScenePath(mark.Path)
			if mark.Fill && !mark.Stroke && isSceneShadingPaint(mark.Style.Fill) {
				node := c.newNode(SceneNodeShading, mark.Sequence, mark.Style.Clips)
				node.Shading = &SceneShading{
					Paint:  mark.Style.Fill,
					Path:   mark.Path,
					Style:  mark.Style,
					Bounds: bounds,
				}
				*target = append(*target, node)
				return nil
			}
			node := c.newNode(SceneNodePath, mark.Sequence, mark.Style.Clips)
			node.Path = &ScenePath{
				Path:         mark.Path,
				Style:        mark.Style,
				Fill:         mark.Fill,
				Stroke:       mark.Stroke,
				StrokeMatrix: mark.StrokeMatrix,
				Geometry:     geom,
				Bounds:       bounds,
				HasBounds:    hasBounds,
			}
			*target = append(*target, node)
			return nil
		},
		Text: func(mark TextMark) error {
			st := buildSceneText(mark)
			if st.Hidden && !c.includeHidden {
				return nil
			}
			node := c.newNode(SceneNodeText, mark.Sequence, mark.Style.Clips)
			node.Text = st
			*target = append(*target, node)
			return nil
		},
		Image: func(mark ImageMark) error {
			node := c.newNode(SceneNodeImage, mark.Sequence, mark.Style.Clips)
			node.Image = &SceneImage{
				Image:  mark.Image,
				Matrix: mark.Matrix,
				Style:  mark.Style,
				Bounds: sceneUnitSquareBounds(mark.Matrix),
			}
			*target = append(*target, node)
			return nil
		},
		Form: func(_ FormMark, walk func(Visitor) error) error {
			return walk(v)
		},
		Group: func(mark GroupMark, walk func(Visitor) error) error {
			group := &SceneGroup{
				Page:            mark.Page,
				Alpha:           mark.Alpha,
				AlphaIsShape:    mark.AlphaIsShape,
				Isolated:        mark.Isolated,
				Knockout:        mark.Knockout,
				BlendMode:       mark.BlendMode,
				SoftMask:        mark.SoftMask,
				ColorSpace:      mark.ColorSpace,
				ColorConversion: mark.ColorConversion,
				RenderingIntent: mark.RenderingIntent,
				Reference:       mark.Reference,
				Stream:          mark.Stream,
				Bounds:          mark.Bounds,
				Matrix:          mark.Matrix,
				OuterClips:      mark.OuterClips,
			}
			node := c.newNode(SceneNodeGroup, nil, nil)
			node.Group = group
			*target = append(*target, node)
			return walk(c.visitorFor(&group.Children, opts))
		},
	}
	return v
}
