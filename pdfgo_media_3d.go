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
	"crypto/md5"
	"fmt"
	"math"
	"os"
	"reflect"
	"slices"
)

// ThreeDActivation 保存3D注解的激活、停用及界面初始状态，不执行脚本
type ThreeDActivation struct {
	Activation, ActivationState     Name
	Deactivation, DeactivationState Name
	Toolbar, Navigator              bool
}

// ThreeDAnimation 保存关键帧动画方式，负播放次数表示无限重复
type ThreeDAnimation struct {
	Style          Name
	PlayCount      int64
	TimeMultiplier float64
}

// ThreeDProjection 保存相机投影参数，空裁剪距离表示自动裁剪或未限定远平面
// PerspectiveBinding为空时使用PerspectiveDiameter，正交缩放不采用透视参数
type ThreeDProjection struct {
	Subtype, Clipping                       Name
	Near, Far                               *float64
	FieldOfView                             float64
	PerspectiveBinding, OrthographicBinding Name
	PerspectiveDiameter, OrthographicScale  float64
}

// ThreeDCamera 保存相机来源，Source为空时使用模型中的视图
// Matrix仅用于M来源，Path仅用于U3D来源；PathFromRoot保留数组路径的根匹配语义，单名称为false
// CenterOfOrbit为空时由阅读器确定
type ThreeDCamera struct {
	Source        Name
	Matrix        [12]float64
	Path          []string
	PathFromRoot  bool
	CenterOfOrbit *float64
}

// ThreeDBackground 保存不透明背景，未知颜色空间保留原值且RGB为空
type ThreeDBackground struct {
	ColorSpace       Object
	Color            Object
	RGB              *[3]float64
	EntireAnnotation bool
}

// ThreeDLight 保存无限远光源，Direction表示光线发射方向，CameraAttached表示随相机转动
type ThreeDLight struct {
	Color, Direction [3]float64
	CameraAttached   bool
}

// ThreeDLighting 保存标准灯光方案，Artwork沿用模型灯光，Ambient为材质漫反射增量
type ThreeDLighting struct {
	Subtype    Name
	Lights     []ThreeDLight
	Ambient    [3]float64
	Dictionary Dictionary
}

// ThreeDPresentation 保存当前视图的绘制模式、叠加外观及节点状态，未知绘制模式按默认处理
type ThreeDPresentation struct {
	RenderMode    *ThreeDRenderMode
	Overlay       *Stream
	CrossSections []ThreeDCrossSection
	Nodes         []ThreeDNode
	ResetNodes    bool
}

// ThreeDMarkup 保存三维批注的宿主、视图及可选模型校验和，不决定激活状态
type ThreeDMarkup struct {
	Annotation    Annotation
	View          Dictionary
	ViewReference Reference
	Checksum      *[16]byte
	Dictionary    Dictionary
	reader        *Reader
}

// ThreeDMeasurement 保存三维测量及批注参数，不执行投影或重算声明的测量值
// 空指针表示字段不适用或未提供，Comment不递归展开关联批注
type ThreeDMeasurement struct {
	Subtype         Name
	Name            string
	Plane           *[3]float64
	Anchors         [4]*[3]float64
	Parts           [2]*string
	Directions      [2]*[3]float64
	TextPosition    [3]float64
	TextX           *[3]float64
	TextY           *[3]float64
	TextBox         *[2]int64
	TextSize        float64
	Color           [3]float64
	Value           *float64
	Units           *string
	Precision       int64
	UserText        string
	Degrees         bool
	ExtensionLength float64
	ShowCircle      bool
	Radius          bool
	Comment         Reference
	Dictionary      Dictionary
}

// ThreeDRenderMode 保存三维绘制参数，FaceColor为空时沿用视图背景色
// AnnotationBackground为真时改用宿主注解背景色，对应未知的面色名称
// Opacity为附加不透明度，CreaseAngle为轮廓夹角，不适用的字段保持默认值
type ThreeDRenderMode struct {
	Subtype              Name
	AuxiliaryColor       [3]float64
	FaceColor            *[3]float64
	AnnotationBackground bool
	Opacity              float64
	CreaseAngle          float64
	Dictionary           Dictionary
}

// ThreeDNode 保存PDF三维节点覆盖，空透明度和可见性沿父节点继承
// Matrix为空时保留原变换，非空时替换相对父节点的变换
type ThreeDNode struct {
	Name       string
	Opacity    *float64
	Visible    *bool
	Matrix     *[12]float64
	Dictionary Dictionary
}

// ThreeDCrossSection 保存世界坐标中的剖切面，Axis为初始法线轴索引
// Rotation按XYZ顺序旋转，Axis对应分量不参与旋转，正侧几何被裁去
type ThreeDCrossSection struct {
	Center              [3]float64
	Axis                int
	Rotation            [3]float64
	Opacity             float64
	Color               [3]float64
	IntersectionVisible bool
	IntersectionColor   [3]float64
	Dictionary          Dictionary
}

// cloneThreeDNode 复制节点的可变数值指针字段并共享不可变名称和源字典
// 入参: node 源三维节点
// 返回: ThreeDNode 克隆后的节点
func cloneThreeDNode(node ThreeDNode) ThreeDNode {
	if node.Opacity != nil {
		v := *node.Opacity
		node.Opacity = &v
	}
	if node.Visible != nil {
		v := *node.Visible
		node.Visible = &v
	}
	if node.Matrix != nil {
		v := *node.Matrix
		node.Matrix = &v
	}
	return node
}

// ReadThreeDPresentation 按PDF标准表304及表308读取生效的视图内容，不执行脚本
// 入参: object 视图字典或引用
// 返回: ThreeDPresentation 呈现参数, error 类型、引用或超限错误
func (r *Reader) ReadThreeDPresentation(object Object) (ThreeDPresentation, error) {
	return r.readThreeDPresentation(context.Background(), object)
}

// readThreeDPresentation 按取消上下文与PDF标准表304及表308读取生效的视图内容，不执行脚本
// 入参: ctx 取消上下文, object 视图字典或引用
// 返回: ThreeDPresentation 呈现参数, error 类型、引用、超限或取消错误
func (r *Reader) readThreeDPresentation(ctx context.Context, object Object) (ThreeDPresentation, error) {
	result := ThreeDPresentation{}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	dict, err := r.mediaDictionary(object, true)
	if err != nil {
		return result, err
	}
	result.RenderMode, err = r.ReadThreeDRenderMode(dict["RM"])
	if err != nil {
		return result, err
	}
	sections, err := r.mediaDictionariesContext(ctx, dict["SA"])
	if err != nil {
		return result, err
	}
	if len(sections) != 0 {
		result.CrossSections = make([]ThreeDCrossSection, len(sections))
		for i, section := range sections {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			result.CrossSections[i], err = r.ReadThreeDCrossSection(section)
			if err != nil {
				return result, err
			}
		}
	}
	reset, err := r.Resolve(dict["NR"])
	if err != nil {
		return result, err
	}
	if reset != nil {
		flag, ok := reset.(Boolean)
		if !ok {
			return result, fmt.Errorf("invalid 3D node reset")
		}
		result.ResetNodes = bool(flag)
	}
	nodes, nodeRefs, err := r.mediaDictionariesWithRefs(ctx, dict["NA"])
	if err != nil {
		return result, err
	}
	if len(nodes) != 0 {
		budget := newTextStringBudget(r)
		var nodeCache map[Reference]ThreeDNode
		result.Nodes = make([]ThreeDNode, len(nodes))
		for i, node := range nodes {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			if nodeRefs[i] != (Reference{}) {
				if cached, ok := nodeCache[nodeRefs[i]]; ok {
					if err := budget.consume(int64(len(cached.Name)), "3D node"); err != nil {
						return result, err
					}
					result.Nodes[i] = cloneThreeDNode(cached)
					continue
				}
			}
			parsed, err := r.readThreeDNode(ctx, node, &budget)
			if err != nil {
				return result, err
			}
			result.Nodes[i] = parsed
			if nodeRefs[i] != (Reference{}) {
				if nodeCache == nil {
					nodeCache = make(map[Reference]ThreeDNode)
				}
				nodeCache[nodeRefs[i]] = parsed
			}
		}
	}
	source, err := r.Resolve(dict["MS"])
	if err != nil {
		return result, err
	}
	projection, err := r.Resolve(dict["P"])
	if err != nil {
		return result, err
	}
	if source != nil && projection != nil {
		value, err := r.Resolve(dict["O"])
		if err != nil {
			return result, err
		}
		if value != nil {
			stream, ok := value.(*Stream)
			if !ok || stream == nil {
				return result, fmt.Errorf("invalid 3D view overlay")
			}
			subtype, err := r.Resolve(stream.Dictionary["Subtype"])
			if err != nil {
				return result, err
			}
			if subtype != Name("Form") {
				return result, fmt.Errorf("invalid 3D view overlay subtype")
			}
			result.Overlay = stream
		}
	}
	return result, ctx.Err()
}

// ReadThreeDLighting 按PDF标准表309及表310解析灯光，未知方案忽略并沿用模型灯光
// 入参: object 灯光字典或引用
// 返回: ThreeDLighting 灯光参数, error 类型或引用错误
func (r *Reader) ReadThreeDLighting(object Object) (ThreeDLighting, error) {
	result := ThreeDLighting{Subtype: "Artwork"}
	dict, err := r.mediaDictionary(object, true)
	if err != nil || dict == nil {
		return result, err
	}
	result.Dictionary = dict
	typeName := Name("3DLightingScheme")
	if err := r.threeDName(dict, "Type", &typeName, "3DLightingScheme"); err != nil {
		return result, err
	}
	value, err := r.Resolve(dict["Subtype"])
	if err != nil {
		return result, err
	}
	subtype, ok := value.(Name)
	if !ok {
		return result, fmt.Errorf("invalid 3D lighting subtype")
	}
	var lights [][2][3]float64
	switch subtype {
	case "Artwork", "None":
	case "White":
		lights = [][2][3]float64{{{.38, .38, .45}, {-2, -1.5, -.5}}, {{.6, .6, .67}, {2, 1.1, -2.5}}, {{.5, .5, .57}, {-.5, 0, 2}}}
	case "Day":
		lights = [][2][3]float64{{{.5, .5, .5}, {-2, -1.5, -.5}}, {{.8, .8, .9}, {2, 1.1, -2.5}}, {{.9, .9, .9}, {.02, .01, 2}}}
	case "Night":
		lights = [][2][3]float64{{{1, .75, .39}, {-2, -1.5, -.5}}, {{.31, .47, .55}, {2, 1.1, -2.5}}, {{.5, .5, 1}, {0, 0, 2}}}
	case "Hard":
		lights = [][2][3]float64{{{.5, .5, .5}, {-1.5, -1.5, -1.5}}, {{.8, .8, .9}, {1.5, 1.5, -1.5}}, {{.9, .9, .9}, {-.5, 0, 2}}}
		result.Ambient = [3]float64{.5, .5, .5}
	case "Primary":
		lights = [][2][3]float64{{{1, .2, .5}, {-2, -1.5, -.5}}, {{.2, 1, .5}, {2, 1.1, -2.5}}, {{0, 0, 1}, {0, 0, 2}}}
	case "Blue":
		lights = [][2][3]float64{{{.4, .4, .7}, {-2, -1.5, -.5}}, {{.75, .75, .95}, {2, 1.1, -2.5}}, {{.7, .7, .95}, {0, 0, 2}}}
	case "Red":
		lights = [][2][3]float64{{{.8, .3, .4}, {-2, -1.5, -.5}}, {{.95, .5, .7}, {2, 1.1, -2.5}}, {{.95, .4, .5}, {0, 0, 2}}}
	case "Cube":
		lights = [][2][3]float64{{{.4, .4, .4}, {1, .01, .01}}, {{.4, .4, .4}, {.01, 1, .01}}, {{.4, .4, .4}, {.01, .01, 1}}, {{.4, .4, .4}, {-1, .01, .01}}, {{.4, .4, .4}, {.01, -1, .01}}, {{.4, .4, .4}, {.01, .01, -1}}}
	case "CAD":
		lights = [][2][3]float64{{{.72, .72, .81}, {}}, {{.2, .2, .2}, {-2, -1.5, -.5}}, {{.32, .32, .32}, {2, 1.1, -2.5}}, {{.36, .36, .36}, {.04, .01, 2}}}
	case "Headlamp":
		lights = [][2][3]float64{{{.8, .8, .9}, {}}}
		result.Ambient = [3]float64{.1, .1, .1}
	default:
		return result, nil
	}
	result.Subtype = subtype
	if len(lights) != 0 {
		result.Lights = make([]ThreeDLight, len(lights))
		for i, light := range lights {
			result.Lights[i] = ThreeDLight{Color: light[0], Direction: light[1], CameraAttached: light[1] == ([3]float64{})}
		}
	}
	return result, nil
}

// ReadThreeDCamera 按PDF标准表304解析相机来源，仅读取该来源生效的参数
// 入参: object 视图字典或引用
// 返回: ThreeDCamera 相机参数, error 类型、数值、路径、超限或引用错误
func (r *Reader) ReadThreeDCamera(object Object) (ThreeDCamera, error) {
	return r.readThreeDCamera(context.Background(), object)
}

// readThreeDCamera 按取消上下文与PDF标准表304解析相机来源，仅读取该来源生效的参数
// 入参: ctx 取消上下文, object 视图字典或引用
// 返回: ThreeDCamera 相机参数, error 类型、数值、路径、超限、引用或取消错误
func (r *Reader) readThreeDCamera(ctx context.Context, object Object) (ThreeDCamera, error) {
	result := ThreeDCamera{}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	dict, err := r.mediaDictionary(object, true)
	if err != nil {
		return result, err
	}
	if err := r.threeDName(dict, "MS", &result.Source, "M", "U3D"); err != nil {
		return result, err
	}
	if result.Source == "" {
		return result, ctx.Err()
	}
	if result.Source == "M" {
		values, err := r.numberArray(dict["C2W"], 12)
		if err != nil {
			return result, err
		}
		for i, value := range values {
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return result, fmt.Errorf("invalid 3D camera matrix")
			}
			result.Matrix[i] = value
		}
	} else {
		rawPath := dict["U3DPath"]
		value, err := r.Resolve(rawPath)
		if err != nil {
			return result, err
		}
		path, ok := value.(Array)
		result.PathFromRoot = ok
		if _, single := value.(String); single {
			path, ok = Array{rawPath}, true
		}
		if !ok || len(path) == 0 {
			return result, fmt.Errorf("invalid 3D camera path")
		}
		budget := newTextStringBudget(r)
		result.Path = make([]string, len(path))
		for i, item := range path {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			ref, value, err := r.resolveIndirect(item)
			if err != nil {
				return result, err
			}
			text, ok := value.(String)
			if !ok {
				return result, fmt.Errorf("invalid 3D camera path component")
			}
			result.Path[i], err = budget.decodeString(ref, text, "3D camera path")
			if err != nil {
				return result, err
			}
		}
	}
	value, err := r.Resolve(dict["CO"])
	if err != nil {
		return result, err
	}
	if value == nil {
		return result, ctx.Err()
	}
	number := 0.0
	if err := r.threeDNumber(dict, "CO", &number); err != nil {
		return result, err
	}
	if number < 0 {
		return result, fmt.Errorf("invalid 3D center of orbit")
	}
	result.CenterOfOrbit = &number
	return result, ctx.Err()
}

// ReadThreeDBackground 按PDF标准表306解析背景，缺省使用白色且仅覆盖3D视口
// 入参: object 背景字典或引用
// 返回: ThreeDBackground 背景参数, error 类型、数值或引用错误
func (r *Reader) ReadThreeDBackground(object Object) (ThreeDBackground, error) {
	result := ThreeDBackground{ColorSpace: Name("DeviceRGB")}
	dict, err := r.mediaDictionary(object, true)
	if err != nil {
		return result, err
	}
	typeName, subtype := Name("3DBG"), Name("SC")
	if err := r.threeDName(dict, "Type", &typeName, "3DBG"); err != nil {
		return result, err
	}
	if err := r.threeDName(dict, "Subtype", &subtype, "SC"); err != nil {
		return result, err
	}
	value, err := r.Resolve(dict["CS"])
	if err != nil {
		return result, err
	}
	if value != nil {
		switch value.(type) {
		case Name, Array:
			result.ColorSpace = value
		default:
			return result, fmt.Errorf("invalid 3D background color space")
		}
	}
	result.Color, err = r.Resolve(dict["C"])
	if err != nil {
		return result, err
	}
	if space, ok := result.ColorSpace.(Name); ok && space == "DeviceRGB" {
		color := [3]float64{1, 1, 1}
		if result.Color != nil {
			values, err := r.numberArray(result.Color, 3)
			if err != nil {
				return result, err
			}
			for i, v := range values {
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return result, fmt.Errorf("invalid 3D background color")
				}
				color[i] = min(1, max(0, v))
			}
		}
		result.RGB = &color
	}
	value, err = r.Resolve(dict["EA"])
	if err != nil {
		return result, err
	}
	if value != nil {
		flag, ok := value.(Boolean)
		if !ok {
			return result, fmt.Errorf("invalid 3D background extent")
		}
		result.EntireAnnotation = bool(flag)
	}
	return result, nil
}

// ReadThreeDActivation 按PDF标准表299解析3D激活参数，空值采用标准默认值
// 入参: object 激活字典或引用
// 返回: ThreeDActivation 激活参数, error 字段类型、枚举或引用错误
func (r *Reader) ReadThreeDActivation(object Object) (ThreeDActivation, error) {
	result := ThreeDActivation{Activation: "XA", ActivationState: "L", Deactivation: "PI", DeactivationState: "U", Toolbar: true}
	dict, err := r.mediaDictionary(object, true)
	if err != nil {
		return result, err
	}
	for _, field := range []struct {
		key    Name
		target *Name
		values []Name
	}{
		{"A", &result.Activation, []Name{"PO", "PV", "XA"}},
		{"AIS", &result.ActivationState, []Name{"I", "L"}},
		{"D", &result.Deactivation, []Name{"PC", "PI", "XD"}},
		{"DIS", &result.DeactivationState, []Name{"U", "I", "L"}},
	} {
		if err := r.threeDName(dict, field.key, field.target, field.values...); err != nil {
			return result, err
		}
	}
	for _, field := range []struct {
		key    Name
		target *bool
	}{{"TB", &result.Toolbar}, {"NP", &result.Navigator}} {
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return result, err
		}
		if value != nil {
			flag, ok := value.(Boolean)
			if !ok {
				return result, fmt.Errorf("invalid 3D activation %s", field.key)
			}
			*field.target = bool(flag)
		}
	}
	return result, nil
}

// ReadThreeDAnimation 按PDF标准表301解析动画方式，未知方式按None处理并忽略播放参数
// 入参: object 动画字典或引用
// 返回: ThreeDAnimation 动画参数, error 字典、数值或引用错误
func (r *Reader) ReadThreeDAnimation(object Object) (ThreeDAnimation, error) {
	result := ThreeDAnimation{Style: "None", TimeMultiplier: 1}
	dict, err := r.mediaDictionary(object, true)
	if err != nil {
		return result, err
	}
	typeName := Name("3DAnimationStyle")
	if err := r.threeDName(dict, "Type", &typeName, "3DAnimationStyle"); err != nil {
		return result, err
	}
	value, err := r.Resolve(dict["Subtype"])
	if err != nil {
		return result, err
	}
	if value != nil {
		name, ok := value.(Name)
		if !ok {
			return result, fmt.Errorf("invalid 3D animation subtype")
		}
		if name == "Linear" || name == "Oscillating" {
			result.Style = name
		}
	}
	if result.Style == "None" {
		return result, nil
	}
	value, err = r.Resolve(dict["PC"])
	if err != nil {
		return result, err
	}
	if value != nil {
		count, ok := value.(Integer)
		if !ok {
			return result, fmt.Errorf("invalid 3D animation play count")
		}
		result.PlayCount = int64(count)
	}
	if err := r.threeDNumber(dict, "TM", &result.TimeMultiplier); err != nil {
		return result, err
	}
	if result.TimeMultiplier <= 0 {
		return result, fmt.Errorf("invalid 3D animation time multiplier")
	}
	return result, nil
}

// ReadThreeDProjection 按PDF标准表305解析投影，仅校验当前投影与裁剪方式生效的字段
// 入参: object 投影字典或引用，空值使用90度透视投影
// 返回: ThreeDProjection 投影参数, error 类型、数值或引用错误
func (r *Reader) ReadThreeDProjection(object Object) (ThreeDProjection, error) {
	result := ThreeDProjection{Subtype: "P", Clipping: "ANF", FieldOfView: 90, PerspectiveBinding: "W", OrthographicBinding: "Absolute", OrthographicScale: 1}
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return result, err
	}
	dict, err := r.mediaDictionary(value, false)
	if err != nil {
		return result, err
	}
	result.Subtype = ""
	if err := r.threeDName(dict, "Subtype", &result.Subtype, "P", "O"); err != nil {
		return result, err
	}
	if result.Subtype == "" {
		return result, fmt.Errorf("missing 3D projection subtype")
	}
	if err := r.threeDName(dict, "CS", &result.Clipping, "ANF", "XNF"); err != nil {
		return result, err
	}
	if result.Clipping == "XNF" {
		near, err := r.Resolve(dict["N"])
		if err != nil {
			return result, err
		}
		if near == nil && result.Subtype == "P" {
			return result, fmt.Errorf("missing 3D perspective near distance")
		}
		number := 0.0
		if err := r.threeDNumber(dict, "N", &number); err != nil {
			return result, err
		}
		if number < 0 || number == 0 && result.Subtype == "P" {
			return result, fmt.Errorf("invalid 3D projection near distance")
		}
		result.Near = &number
		far, err := r.Resolve(dict["F"])
		if err != nil {
			return result, err
		}
		if far != nil {
			number := 0.0
			if err := r.threeDNumber(dict, "F", &number); err != nil {
				return result, err
			}
			result.Far = &number
		}
	}
	if result.Subtype == "O" {
		if err := r.threeDNumber(dict, "OS", &result.OrthographicScale); err != nil {
			return result, err
		}
		if result.OrthographicScale <= 0 {
			return result, fmt.Errorf("invalid 3D orthographic scale")
		}
		if err := r.threeDName(dict, "OB", &result.OrthographicBinding, "W", "H", "Min", "Max", "Absolute"); err != nil {
			return result, err
		}
		return result, nil
	}
	fieldOfView, err := r.Resolve(dict["FOV"])
	if err != nil {
		return result, err
	}
	if fieldOfView == nil {
		return result, fmt.Errorf("missing 3D perspective field of view")
	}
	if err := r.threeDNumber(dict, "FOV", &result.FieldOfView); err != nil {
		return result, err
	}
	if result.FieldOfView < 0 || result.FieldOfView > 180 {
		return result, fmt.Errorf("invalid 3D perspective field of view")
	}
	scale, err := r.Resolve(dict["PS"])
	if err != nil || scale == nil {
		return result, err
	}
	if _, ok := scale.(Name); ok {
		if err := r.threeDName(dict, "PS", &result.PerspectiveBinding, "W", "H", "Min", "Max"); err != nil {
			return result, err
		}
	} else {
		if err := r.threeDNumber(dict, "PS", &result.PerspectiveDiameter); err != nil {
			return result, err
		}
		if result.PerspectiveDiameter <= 0 {
			return result, fmt.Errorf("invalid 3D perspective diameter")
		}
		result.PerspectiveBinding = ""
	}
	return result, nil
}

// ReadThreeDViewBox 按PDF标准表298解析以注解中心为原点的显示区域，不使用页面坐标
// 入参: annotation 3D注解
// 返回: Rectangle 显示区域, error 类型、范围或引用错误
func (r *Reader) ReadThreeDViewBox(annotation Annotation) (Rectangle, error) {
	if r == nil {
		return Rectangle{}, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return Rectangle{}, os.ErrClosed
	}
	if annotation.Subtype != "3D" {
		return Rectangle{}, fmt.Errorf("not a 3D annotation")
	}
	width := math.Abs(annotation.Rect.XMax - annotation.Rect.XMin)
	height := math.Abs(annotation.Rect.YMax - annotation.Rect.YMin)
	if math.IsNaN(width) || math.IsInf(width, 0) || math.IsNaN(height) || math.IsInf(height, 0) {
		return Rectangle{}, fmt.Errorf("invalid 3D annotation rectangle")
	}
	bounds := Rectangle{-width / 2, -height / 2, width / 2, height / 2}
	value, err := r.Resolve(annotation.Dictionary["3DB"])
	if err != nil || value == nil {
		return bounds, err
	}
	box, err := r.rectangle(value)
	if err != nil {
		return Rectangle{}, err
	}
	if box.XMin < bounds.XMin || box.YMin < bounds.YMin || box.XMax > bounds.XMax || box.YMax > bounds.YMax {
		return Rectangle{}, fmt.Errorf("3D view box outside annotation")
	}
	return box, nil
}

// threeDName 读取可选的3D枚举字段，空值保留调用方默认值
// 入参: dict 参数字典, key 字段名, target 目标值, allowed 允许的枚举
// 返回: error 类型、枚举或引用错误
func (r *Reader) threeDName(dict Dictionary, key Name, target *Name, allowed ...Name) error {
	value, err := r.Resolve(dict[key])
	if err != nil || value == nil {
		return err
	}
	name, ok := value.(Name)
	if !ok || !slices.Contains(allowed, name) {
		return fmt.Errorf("invalid 3D %s", key)
	}
	*target = name
	return nil
}

// threeDNumber 读取可选的3D有限数值字段，空值保留调用方默认值
// 入参: dict 参数字典, key 字段名, target 目标值
// 返回: error 数值或引用错误
func (r *Reader) threeDNumber(dict Dictionary, key Name, target *float64) error {
	value, err := r.Resolve(dict[key])
	if err != nil || value == nil {
		return err
	}
	number, err := r.number(value)
	if err != nil {
		return err
	}
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return fmt.Errorf("invalid 3D %s", key)
	}
	*target = number
	return nil
}

// ThreeDArtworkChecksum 在当前阅读器视图下计算三维模型数据的MD5，保留诊断回调与间接过滤器解析能力
// 校验仅用于检测模型变化，不用于安全认证
// 入参: ctx 取消上下文, stream 三维模型流
// 返回: [16]byte 校验和, error 解码、关闭或取消错误
func (r *Reader) ThreeDArtworkChecksum(ctx context.Context, stream *Stream) ([16]byte, error) {
	var result [16]byte
	if r == nil || ctx == nil {
		return result, fmt.Errorf("invalid 3D artwork checksum source")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if r.isClosed() {
		return result, os.ErrClosed
	}
	if stream == nil {
		return result, fmt.Errorf("invalid 3D artwork checksum source")
	}
	data, err := r.DecodeStreamContext(ctx, stream)
	if err != nil {
		return result, err
	}
	return threeDArtworkMD5(ctx, data)
}

// threeDArtworkMD5 分块计算三维模型解码数据的MD5摘要并响应取消
// 入参: ctx 取消上下文, data 解码后的模型字节
// 返回: [16]byte 校验和, error 哈希或取消错误
func threeDArtworkMD5(ctx context.Context, data []byte) ([16]byte, error) {
	var result [16]byte
	hash := md5.New()
	for len(data) != 0 {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		n := min(len(data), 1<<20)
		if _, err := hash.Write(data[:n]); err != nil {
			return result, err
		}
		data = data[n:]
	}
	copy(result[:], hash.Sum(nil))
	return result, ctx.Err()
}

// MatchesView 比较同一Reader内的视图对象身份，优先按引用核对缓存字典且不合并参数相同的不同视图
// 入参: view 当前选定视图
// 返回: bool 是否为绑定视图
func (m ThreeDMarkup) MatchesView(view Dictionary) bool {
	if m.View == nil || view == nil {
		return false
	}
	target := reflect.ValueOf(view).Pointer()
	if reflect.ValueOf(m.View).Pointer() == target {
		return true
	}
	if m.ViewReference != (Reference{}) && m.reader != nil && !m.reader.isClosed() {
		if resolved, err := m.reader.Object(m.ViewReference); err == nil {
			if dict, ok := resolved.(Dictionary); ok && dict != nil {
				return reflect.ValueOf(dict).Pointer() == target
			}
		}
	}
	return false
}

// MatchesViewReference 按间接对象引用比较三维批注是否绑定到指定视图，直接字典无引用时返回false
// 入参: ref 目标视图间接引用
// 返回: bool 是否为绑定视图引用
func (m ThreeDMarkup) MatchesViewReference(ref Reference) bool {
	return m.ViewReference != (Reference{}) && m.ViewReference == ref
}

// ReadThreeDMarkups 批量解析同页批注关联，按输入顺序返回，未关联项为空
// 没有三维批注时返回空列表；名称引用仅在传入的同页注解中查找
// 入参: ctx 取消上下文, annotations 同页注解
// 返回: []*ThreeDMarkup 批注关联, error 类型、引用、超限或取消错误
func (r *Reader) ReadThreeDMarkups(ctx context.Context, annotations []Annotation) ([]*ThreeDMarkup, error) {
	if ctx == nil || r == nil {
		return nil, fmt.Errorf("invalid 3D markup reader or context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	var result []*ThreeDMarkup
	var names map[string][]Annotation
	budget := newTextStringBudget(r)
	for index, annotation := range annotations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dict, err := r.mediaDictionary(annotation.Dictionary["ExData"], true)
		if err != nil {
			return nil, err
		}
		if dict == nil {
			continue
		}
		subtype, err := r.Resolve(dict["Subtype"])
		if err != nil {
			return nil, err
		}
		if subtype != Name("Markup3D") {
			continue
		}
		kind, err := r.Resolve(dict["Type"])
		if err != nil {
			return nil, err
		}
		if kind != nil && kind != Name("ExData") {
			return nil, fmt.Errorf("invalid 3D markup external data type")
		}
		viewRef, err := r.resolveIndirectReference(dict["3DV"])
		if err != nil {
			return nil, err
		}
		view, err := r.mediaDictionary(dict["3DV"], false)
		if err != nil || view == nil {
			if err == nil {
				err = fmt.Errorf("missing 3D markup view")
			}
			return nil, err
		}
		kind, err = r.Resolve(view["Type"])
		if err != nil {
			return nil, err
		}
		if kind != nil && kind != Name("3DView") {
			return nil, fmt.Errorf("invalid 3D markup view type")
		}
		hostRef, value, err := r.resolveIndirect(dict["3DA"])
		if err != nil {
			return nil, err
		}
		var host Annotation
		switch value := value.(type) {
		case String:
			name, err := budget.decodeString(hostRef, value, "3D markup")
			if err != nil {
				return nil, err
			}
			if names == nil {
				names, err = r.threeDAnnotationNames(ctx, annotations, &budget)
				if err != nil {
					return nil, err
				}
			}
			matches := names[name]
			if len(matches) != 1 {
				return nil, fmt.Errorf("missing or ambiguous 3D markup annotation name")
			}
			host = matches[0]
		case Dictionary:
			subtype, err := r.Resolve(value["Subtype"])
			if err != nil {
				return nil, err
			}
			if subtype != Name("3D") {
				return nil, fmt.Errorf("invalid 3D markup annotation subtype")
			}
			box, err := r.rectangle(value["Rect"])
			if err != nil {
				return nil, err
			}
			host = Annotation{Reference: hostRef, Subtype: "3D", Rect: box, Dictionary: value}
		default:
			return nil, fmt.Errorf("invalid 3D markup annotation")
		}
		markup := &ThreeDMarkup{Annotation: host, View: view, ViewReference: viewRef, Dictionary: dict, reader: r}
		checksum, err := r.Resolve(dict["MD5"])
		if err != nil {
			return nil, err
		}
		if checksum != nil {
			data, ok := checksum.(String)
			if !ok || len(data) != md5.Size {
				return nil, fmt.Errorf("invalid 3D markup checksum")
			}
			markup.Checksum = new([16]byte)
			copy(markup.Checksum[:], data)
		}
		if result == nil {
			result = make([]*ThreeDMarkup, len(annotations))
		}
		result[index] = markup
	}
	return result, ctx.Err()
}

// threeDAnnotationNames 为同页三维注解建立名称索引，保留重名供调用方检查
// 入参: ctx 取消上下文, annotations 同页注解, budget 文本解码预算
// 返回: map[string][]Annotation 名称索引, error 文字、引用、超限或取消错误
func (r *Reader) threeDAnnotationNames(ctx context.Context, annotations []Annotation, budget *textStringBudget) (map[string][]Annotation, error) {
	names := make(map[string][]Annotation)
	for _, annotation := range annotations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if annotation.Subtype != "3D" {
			continue
		}
		ref, value, err := r.resolveIndirect(annotation.Dictionary["NM"])
		if err != nil {
			return nil, err
		}
		if value == nil {
			continue
		}
		text, ok := value.(String)
		if !ok {
			return nil, fmt.Errorf("invalid 3D annotation name")
		}
		name, err := budget.decodeString(ref, text, "3D markup")
		if err != nil {
			return nil, err
		}
		names[name] = append(names[name], annotation)
	}
	return names, nil
}

// threeDMeasurementTextBytes 计算三维测量对象中全部已解码文本字段的总字节数
// 入参: m 三维测量参数
// 返回: int64 文本总字节数
func threeDMeasurementTextBytes(m ThreeDMeasurement) int64 {
	total := int64(len(m.Name)) + int64(len(m.UserText))
	for _, part := range m.Parts {
		if part != nil {
			total += int64(len(*part))
		}
	}
	if m.Units != nil {
		total += int64(len(*m.Units))
	}
	return total
}

// cloneThreeDMeasurement 复制三维测量对象中的指针字段并共享不可变字符串和源字典
// 入参: m 源三维测量参数
// 返回: ThreeDMeasurement 克隆后的三维测量参数
func cloneThreeDMeasurement(m ThreeDMeasurement) ThreeDMeasurement {
	if m.Plane != nil {
		v := *m.Plane
		m.Plane = &v
	}
	for i, anchor := range m.Anchors {
		if anchor != nil {
			v := *anchor
			m.Anchors[i] = &v
		}
	}
	for i, part := range m.Parts {
		if part != nil {
			v := *part
			m.Parts[i] = &v
		}
	}
	for i, dir := range m.Directions {
		if dir != nil {
			v := *dir
			m.Directions[i] = &v
		}
	}
	if m.TextX != nil {
		v := *m.TextX
		m.TextX = &v
	}
	if m.TextY != nil {
		v := *m.TextY
		m.TextY = &v
	}
	if m.TextBox != nil {
		v := *m.TextBox
		m.TextBox = &v
	}
	if m.Value != nil {
		v := *m.Value
		m.Value = &v
	}
	if m.Units != nil {
		v := *m.Units
		m.Units = &v
	}
	return m
}

// ReadThreeDMeasurements 读取视图的MA数组，取消或解析失败时不返回部分结果
// 入参: ctx 取消上下文, object 测量数组或引用，可为空
// 返回: []ThreeDMeasurement 测量数据, error 类型、参数、超限、关闭或取消错误
func (r *Reader) ReadThreeDMeasurements(ctx context.Context, object Object) ([]ThreeDMeasurement, error) {
	if ctx == nil || r == nil {
		return nil, fmt.Errorf("invalid 3D measurement reader or context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return nil, err
	}
	array, ok := value.(Array)
	if !ok {
		return nil, fmt.Errorf("invalid 3D measurement array")
	}
	budget := newTextStringBudget(r)
	var cache map[Reference]ThreeDMeasurement
	var result []ThreeDMeasurement
	for _, item := range array {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ref, _, err := r.resolveIndirect(item)
		if err != nil {
			return nil, err
		}
		if ref != (Reference{}) {
			if cached, ok := cache[ref]; ok {
				if err := budget.consume(threeDMeasurementTextBytes(cached), "3D measurement"); err != nil {
					return nil, err
				}
				result = append(result, cloneThreeDMeasurement(cached))
				continue
			}
		}
		measurement, err := r.readThreeDMeasurement(ctx, item, &budget)
		if err != nil {
			return nil, err
		}
		if ref != (Reference{}) {
			if cache == nil {
				cache = make(map[Reference]ThreeDMeasurement)
			}
			cache[ref] = measurement
		}
		result = append(result, measurement)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// ReadThreeDMeasurement 按PDF标准表326至331解析五类三维测量和批注
// 入参: object 测量字典或引用
// 返回: ThreeDMeasurement 测量参数, error 类型、参数、超限或引用错误
func (r *Reader) ReadThreeDMeasurement(object Object) (ThreeDMeasurement, error) {
	result := ThreeDMeasurement{TextSize: 12, Color: [3]float64{1, 1, 1}, Precision: 3, Degrees: true, ExtensionLength: 60, Radius: true}
	if r == nil {
		return result, fmt.Errorf("invalid 3D measurement reader")
	}
	if r.isClosed() {
		return result, os.ErrClosed
	}
	budget := newTextStringBudget(r)
	return r.readThreeDMeasurement(context.Background(), object, &budget)
}

// readThreeDMeasurement 在取消上下文和文本预算内按PDF标准表326至331解析五类三维测量和批注
// 入参: ctx 取消上下文, object 测量字典或引用, budget 文本解码预算
// 返回: ThreeDMeasurement 测量参数, error 类型、参数、超限、引用或取消错误
func (r *Reader) readThreeDMeasurement(ctx context.Context, object Object, budget *textStringBudget) (ThreeDMeasurement, error) {
	result := ThreeDMeasurement{TextSize: 12, Color: [3]float64{1, 1, 1}, Precision: 3, Degrees: true, ExtensionLength: 60, Radius: true}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	dict, err := r.mediaDictionary(object, false)
	if err != nil {
		return result, err
	}
	result.Dictionary = dict
	kind, err := r.Resolve(dict["Type"])
	if err != nil {
		return result, err
	}
	if kind != nil && kind != Name("3DMeasure") {
		return result, fmt.Errorf("invalid 3D measurement type")
	}
	value, err := r.Resolve(dict["Subtype"])
	if err != nil {
		return result, err
	}
	result.Subtype, _ = value.(Name)
	switch result.Subtype {
	case "LD3", "PD3", "AD3", "RD3", "3DC":
	default:
		return result, &UnsupportedError{Feature: "3D measurement subtype " + string(result.Subtype)}
	}
	for _, field := range []struct {
		key Name
		dst *string
	}{{"TRL", &result.Name}, {"UT", &result.UserText}} {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		text, err := r.threeDMeasureText(ctx, dict[field.key], false, budget)
		if err != nil {
			return result, fmt.Errorf("3D measurement %s: %w", field.key, err)
		}
		if text != nil {
			*field.dst = *text
		}
	}
	for _, field := range []struct {
		key      Name
		dst      **[3]float64
		active   bool
		required bool
	}{
		{"A1", &result.Anchors[0], true, true},
		{"A2", &result.Anchors[1], result.Subtype != "3DC", true},
		{"AP", &result.Plane, result.Subtype != "3DC", true},
		{"TY", &result.TextY, result.Subtype != "3DC", true},
		{"TX", &result.TextX, result.Subtype == "AD3" || result.Subtype == "RD3", true},
		{"D1", &result.Directions[0], result.Subtype == "PD3" || result.Subtype == "AD3", true},
		{"D2", &result.Directions[1], result.Subtype == "AD3", true},
		{"A3", &result.Anchors[2], result.Subtype == "RD3", false},
		{"A4", &result.Anchors[3], result.Subtype == "RD3", false},
	} {
		if field.active {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			*field.dst, err = r.threeDMeasureVector(dict[field.key], field.required)
			if err != nil {
				return result, fmt.Errorf("3D measurement %s: %w", field.key, err)
			}
		}
	}
	if (result.Anchors[2] == nil) != (result.Anchors[3] == nil) {
		return result, fmt.Errorf("incomplete 3D measurement arc")
	}
	position, err := r.threeDMeasureVector(dict["TP"], true)
	if err != nil {
		return result, fmt.Errorf("3D measurement TP: %w", err)
	}
	result.TextPosition = *position
	if result.Subtype != "RD3" {
		result.Parts[0], err = r.threeDMeasureText(ctx, dict["N1"], false, budget)
		if err != nil {
			return result, err
		}
	}
	if result.Subtype != "3DC" {
		result.Parts[1], err = r.threeDMeasureText(ctx, dict["N2"], false, budget)
		if err != nil {
			return result, err
		}
		resolved, err := r.Resolve(dict["V"])
		if err != nil {
			return result, err
		}
		value, err := r.number(resolved)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return result, fmt.Errorf("invalid 3D measurement value")
		}
		result.Value = &value
		precision, err := r.Resolve(dict["P"])
		if err != nil {
			return result, err
		}
		if precision != nil {
			n, ok := precision.(Integer)
			if !ok || n < 0 {
				return result, fmt.Errorf("invalid 3D measurement precision")
			}
			result.Precision = int64(n)
		}
		if result.Subtype != "AD3" {
			result.Units, err = r.threeDMeasureText(ctx, dict["U"], true, budget)
			if err != nil {
				return result, err
			}
		}
	}
	if err := r.threeDNumber(dict, "TS", &result.TextSize); err != nil {
		return result, err
	}
	if result.TextSize < 0 {
		return result, fmt.Errorf("invalid 3D measurement text size")
	}
	color, err := r.threeDMeasureVector(dict["C"], false)
	if err != nil {
		return result, fmt.Errorf("3D measurement C: %w", err)
	}
	if color != nil {
		for _, component := range color {
			if component < 0 || component > 1 {
				return result, fmt.Errorf("invalid 3D measurement color")
			}
		}
		result.Color = *color
	}
	for _, field := range []struct {
		key    Name
		dst    *bool
		active bool
	}{{"DR", &result.Degrees, result.Subtype == "AD3"}, {"SC", &result.ShowCircle, result.Subtype == "RD3"}, {"R", &result.Radius, result.Subtype == "RD3"}} {
		if !field.active {
			continue
		}
		value, err := r.Resolve(dict[field.key])
		if err != nil {
			return result, err
		}
		if value != nil {
			flag, ok := value.(Boolean)
			if !ok {
				return result, fmt.Errorf("invalid 3D measurement %s", field.key)
			}
			*field.dst = bool(flag)
		}
	}
	if result.Subtype == "RD3" {
		if err := r.threeDNumber(dict, "EL", &result.ExtensionLength); err != nil {
			return result, err
		}
		if result.ExtensionLength < 0 {
			return result, fmt.Errorf("invalid 3D measurement extension length")
		}
	}
	if result.Subtype == "3DC" {
		value, err := r.Resolve(dict["TB"])
		if err != nil {
			return result, err
		}
		if value != nil {
			array, ok := value.(Array)
			if !ok || len(array) != 2 {
				return result, fmt.Errorf("invalid 3D comment text box")
			}
			result.TextBox = new([2]int64)
			for i, entry := range array {
				value, err := r.Resolve(entry)
				if err != nil {
					return result, err
				}
				n, ok := value.(Integer)
				if !ok || n < 0 {
					return result, fmt.Errorf("invalid 3D comment text box size")
				}
				result.TextBox[i] = int64(n)
			}
		}
	}
	ref, comment, err := r.resolveIndirect(dict["S"])
	if err != nil {
		return result, err
	}
	if comment != nil {
		if ref == (Reference{}) {
			return result, fmt.Errorf("invalid 3D measurement comment reference")
		}
		dict, ok := comment.(Dictionary)
		if !ok {
			return result, fmt.Errorf("invalid 3D measurement comment")
		}
		subtype, err := r.Resolve(dict["Subtype"])
		if err != nil {
			return result, err
		}
		if subtype != Name("Projection") {
			return result, fmt.Errorf("invalid 3D measurement comment subtype")
		}
		result.Comment = ref
	}
	return result, ctx.Err()
}

// threeDMeasureVector 读取有限的三维坐标或向量，不归一化原始数据
// 入参: object 数组或引用, required 是否必须提供
// 返回: *[3]float64 坐标, error 类型、数值或引用错误
func (r *Reader) threeDMeasureVector(object Object, required bool) (*[3]float64, error) {
	value, err := r.Resolve(object)
	if err != nil || value == nil && !required {
		return nil, err
	}
	array, ok := value.(Array)
	if !ok || len(array) != 3 {
		return nil, fmt.Errorf("invalid 3D measurement vector")
	}
	result := new([3]float64)
	for i, object := range array {
		resolved, err := r.Resolve(object)
		if err != nil {
			return nil, err
		}
		value, err := r.number(resolved)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("invalid 3D measurement coordinate")
		}
		result[i] = value
	}
	return result, nil
}

// threeDMeasureText 在文本预算内读取测量文本字符串并复用共享引用，保留缺省与显式空字符串的区别
// 入参: ctx 取消上下文, object 文本或引用, required 是否必须提供, budget 文本解码预算
// 返回: *string 文本, error 类型、编码、超限、引用或取消错误
func (r *Reader) threeDMeasureText(ctx context.Context, object Object, required bool, budget *textStringBudget) (*string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ref, value, err := r.resolveIndirect(object)
	if err != nil || value == nil && !required {
		return nil, err
	}
	data, ok := value.(String)
	if !ok {
		return nil, fmt.Errorf("invalid 3D measurement text")
	}
	text, err := budget.decodeString(ref, data, "3D measurement")
	if err != nil {
		return nil, err
	}
	return &text, nil
}

// ReadThreeDRenderMode 按PDF标准表307及表308读取绘制模式，仅解析生效字段
// 入参: object 绘制字典或引用，空值及未知模式忽略
// 返回: *ThreeDRenderMode 绘制参数, error 类型、数值或引用错误
func (r *Reader) ReadThreeDRenderMode(object Object) (*ThreeDRenderMode, error) {
	dict, err := r.mediaDictionary(object, true)
	if err != nil || dict == nil {
		return nil, err
	}
	value, err := r.Resolve(dict["Subtype"])
	if err != nil {
		return nil, err
	}
	name, ok := value.(Name)
	if !ok {
		return nil, fmt.Errorf("invalid 3D render mode subtype")
	}
	auxiliary, face, transparent, crease := false, false, false, false
	switch name {
	case "Solid", "ShadedWireframe", "ShadedVertices":
	case "SolidWireframe", "BoundingBox", "Wireframe", "HiddenWireframe", "Vertices":
		auxiliary = true
	case "Transparent":
		transparent = true
	case "TransparentWireframe":
		auxiliary, transparent = true, true
	case "TransparentBoundingBox":
		face, transparent = true, true
	case "TransparentBoundingBoxOutline":
		auxiliary, face, transparent = true, true, true
	case "Illustration":
		auxiliary, face, crease = true, true, true
	case "SolidOutline", "ShadedIllustration":
		auxiliary, crease = true, true
	default:
		return nil, nil
	}
	typeName := Name("3DRenderMode")
	if err := r.threeDName(dict, "Type", &typeName, "3DRenderMode"); err != nil {
		return nil, err
	}
	result := &ThreeDRenderMode{Subtype: name, Opacity: .5, CreaseAngle: 45, Dictionary: dict}
	if auxiliary {
		if err := r.threeDColor(dict["AC"], &result.AuxiliaryColor); err != nil {
			return nil, err
		}
	}
	if face {
		value, err := r.Resolve(dict["FC"])
		if err != nil {
			return nil, err
		}
		if name, ok := value.(Name); ok {
			result.AnnotationBackground = name != "BG"
		}
		if _, named := value.(Name); value != nil && !named {
			array, ok := value.(Array)
			if !ok || len(array) == 0 {
				return nil, fmt.Errorf("invalid 3D face color")
			}
			space, err := r.Resolve(array[0])
			if err != nil {
				return nil, err
			}
			if name, ok := space.(Name); ok && name == "DeviceRGB" {
				color := [3]float64{}
				if err := r.threeDColor(array, &color); err != nil {
					return nil, err
				}
				result.FaceColor = &color
			}
		}
	}
	if transparent {
		if err := r.threeDNumber(dict, "O", &result.Opacity); err != nil {
			return nil, err
		}
		if result.Opacity < 0 || result.Opacity > 1 {
			return nil, fmt.Errorf("invalid 3D render opacity")
		}
	}
	if crease {
		if err := r.threeDNumber(dict, "CV", &result.CreaseAngle); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// ReadThreeDNode 按PDF标准表312读取三维节点，不修改原始字典
// 入参: object 节点字典或引用
// 返回: ThreeDNode 节点参数, error 类型、数值、超限或引用错误
func (r *Reader) ReadThreeDNode(object Object) (ThreeDNode, error) {
	budget := newTextStringBudget(r)
	return r.readThreeDNode(context.Background(), object, &budget)
}

// readThreeDNode 在取消上下文和文本预算内按PDF标准表312读取三维节点，不修改原始字典
// 入参: ctx 取消上下文, object 节点字典或引用, budget 文本解码预算
// 返回: ThreeDNode 节点参数, error 类型、数值、超限、引用或取消错误
func (r *Reader) readThreeDNode(ctx context.Context, object Object, budget *textStringBudget) (ThreeDNode, error) {
	result := ThreeDNode{}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	dict, err := r.mediaDictionary(object, false)
	if err != nil {
		return result, err
	}
	result.Dictionary = dict
	typeName := Name("3DNode")
	if err := r.threeDName(dict, "Type", &typeName, "3DNode"); err != nil {
		return result, err
	}
	nameRef, value, err := r.resolveIndirect(dict["N"])
	if err != nil {
		return result, err
	}
	name, ok := value.(String)
	if !ok {
		return result, fmt.Errorf("invalid 3D node name")
	}
	result.Name, err = budget.decodeString(nameRef, name, "3D node")
	if err != nil {
		return result, err
	}
	value, err = r.Resolve(dict["O"])
	if err != nil {
		return result, err
	}
	if value != nil {
		opacity := 0.0
		if err := r.threeDNumber(dict, "O", &opacity); err != nil {
			return result, err
		}
		if opacity < 0 || opacity > 1 {
			return result, fmt.Errorf("invalid 3D node opacity")
		}
		result.Opacity = &opacity
	}
	value, err = r.Resolve(dict["V"])
	if err != nil {
		return result, err
	}
	if value != nil {
		flag, ok := value.(Boolean)
		if !ok {
			return result, fmt.Errorf("invalid 3D node visibility")
		}
		visible := bool(flag)
		result.Visible = &visible
	}
	value, err = r.Resolve(dict["M"])
	if err != nil {
		return result, err
	}
	if value != nil {
		values, err := r.numberArray(value, 12)
		if err != nil {
			return result, err
		}
		var matrix [12]float64
		for i, v := range values {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return result, fmt.Errorf("invalid 3D node matrix")
			}
			matrix[i] = v
		}
		result.Matrix = &matrix
	}
	return result, ctx.Err()
}

// threeDBinding 计算视口或注解区域的绑定倍率
// 入参: binding 绑定方式, box 目标区域
// 返回: float64 倍率, error 方式或尺寸错误
func threeDBinding(binding Name, box Rectangle) (float64, error) {
	if binding == "Absolute" {
		return 1, nil
	}
	w, h := box.XMax-box.XMin, box.YMax-box.YMin
	if math.IsNaN(w) || math.IsNaN(h) || math.IsInf(w, 0) || math.IsInf(h, 0) || w <= 0 || h <= 0 {
		return 0, fmt.Errorf("invalid 3D binding dimensions")
	}
	switch binding {
	case "W":
		return w, nil
	case "H":
		return h, nil
	case "Min":
		return min(w, h), nil
	case "Max":
		return max(w, h), nil
	}
	return 0, fmt.Errorf("invalid 3D binding")
}

// ScaleFactor 按PDF标准表305计算投影倍率，不按模型包围盒重新适配
// 透视投影的相机坐标还需除以各自的z坐标；返回值不含视口平移
// 入参: viewBox 三维视口, annotationBox 注解区域
// 返回: float64 投影倍率, error 投影参数或尺寸错误
func (p ThreeDProjection) ScaleFactor(viewBox, annotationBox Rectangle) (float64, error) {
	var scale float64
	switch p.Subtype {
	case "P":
		if math.IsNaN(p.FieldOfView) || p.FieldOfView <= 0 || p.FieldOfView >= 180 {
			return 0, &UnsupportedError{Feature: "degenerate 3D perspective field of view"}
		}
		diameter := p.PerspectiveDiameter
		if p.PerspectiveBinding != "" {
			if p.PerspectiveBinding == "Absolute" {
				return 0, fmt.Errorf("invalid 3D perspective binding")
			}
			var err error
			diameter, err = threeDBinding(p.PerspectiveBinding, viewBox)
			if err != nil {
				return 0, err
			}
		}
		if math.IsNaN(diameter) || math.IsInf(diameter, 0) || diameter <= 0 {
			return 0, fmt.Errorf("invalid 3D perspective diameter")
		}
		scale = diameter / (2 * math.Tan(p.FieldOfView*math.Pi/360))
	case "O":
		binding, err := threeDBinding(p.OrthographicBinding, annotationBox)
		if err != nil {
			return 0, err
		}
		scale = p.OrthographicScale * binding
	default:
		return 0, fmt.Errorf("invalid 3D projection subtype")
	}
	if math.IsNaN(scale) || math.IsInf(scale, 0) || scale <= 0 {
		return 0, fmt.Errorf("invalid 3D projection scale")
	}
	return scale, nil
}

// WalkThreeDOverlay 解释选定正交视图的叠加外观，映射到页面用户空间并裁剪到三维视口
// 调用方应在激活的静态视图上最后绘制，不用于手动导航或脚本修改后的场景
// 入参: ctx 取消上下文, page 所在页面, source 三维参数, visitor 图元访问器
// 返回: error 坐标、外观、能力或访问错误
func (r *Reader) WalkThreeDOverlay(ctx context.Context, page *Page, source ThreeD, visitor Visitor) error {
	if ctx == nil {
		return fmt.Errorf("invalid 3D overlay context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("3D overlay reader unavailable")
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if page == nil || page.reader != r {
		return fmt.Errorf("3D overlay reader unavailable")
	}
	stream := source.Presentation.Overlay
	if stream == nil {
		return nil
	}
	if !r.ownsObject(stream.reader, stream.cache) {
		return fmt.Errorf("3D overlay belongs to another reader")
	}
	if source.Camera.Source != "M" && source.Camera.Source != "U3D" || source.Projection == nil {
		return fmt.Errorf("missing 3D overlay camera or projection")
	}
	if source.Projection.Subtype != "O" {
		return &UnsupportedError{Feature: "3D perspective view overlay"}
	}
	subtype, err := r.Resolve(stream.Dictionary["Subtype"])
	if err != nil {
		return err
	}
	if subtype != Name("Form") {
		return fmt.Errorf("invalid 3D view overlay subtype")
	}
	for _, box := range []Rectangle{source.AnnotationBox, source.ViewBox} {
		for _, n := range []float64{box.XMin, box.YMin, box.XMax, box.YMax} {
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return fmt.Errorf("invalid 3D overlay bounds")
			}
		}
		if box.XMin >= box.XMax || box.YMin >= box.YMax {
			return ctx.Err()
		}
		if math.IsInf(box.XMax-box.XMin, 0) || math.IsInf(box.YMax-box.YMin, 0) {
			return fmt.Errorf("invalid 3D overlay dimensions")
		}
	}
	scale, err := source.Projection.ScaleFactor(source.ViewBox, source.AnnotationBox)
	if err != nil {
		return err
	}
	a, b := source.AnnotationBox, source.ViewBox
	w, h := a.XMax-a.XMin, a.YMax-a.YMin
	if b.XMin < -w/2 || b.XMax > w/2 || b.YMin < -h/2 || b.YMax > h/2 {
		return fmt.Errorf("3D overlay viewport outside annotation")
	}
	x, y := a.XMin/2+a.XMax/2, a.YMin/2+a.YMax/2
	clip := Rectangle{XMin: x + b.XMin, YMin: y + b.YMin, XMax: x + b.XMax, YMax: y + b.YMax}
	matrix := Matrix{scale, 0, 0, scale, x + b.XMin/2 + b.XMax/2, y + b.YMin/2 + b.YMax/2}
	for _, n := range []float64{clip.XMin, clip.YMin, clip.XMax, clip.YMax, matrix[4], matrix[5]} {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("invalid 3D overlay placement")
		}
	}
	path := Path{Segments: []Segment{
		{"M", []Point{{clip.XMin, clip.YMin}}},
		{"L", []Point{{clip.XMax, clip.YMin}}},
		{"L", []Point{{clip.XMax, clip.YMax}}},
		{"L", []Point{{clip.XMin, clip.YMax}}},
		{"C", nil},
	}}
	interpreter := pageInterpreter{reader: r, page: page, resources: page.Resources, pageResources: page.Resources, visitor: visitor, ctx: ctx, textMatrix: Identity(), lineMatrix: Identity(), bounds: clip}
	interpreter.patternMatrix = Identity()
	interpreter.state = graphicsState{matrix: matrix, hscale: 1, fillSpace: "DeviceGray", strokeSpace: "DeviceGray", style: Style{Fill: Paint{SourceSpace: "DeviceGray", Alpha: 1}, Stroke: Paint{SourceSpace: "DeviceGray", Alpha: 1}, LineWidth: 1, MiterLimit: 10, BlendMode: "Normal", Clips: []Path{path}}}
	if err := interpreter.initFormDefaultColors(stream); err != nil {
		return err
	}
	return interpreter.form(stream)
}

// ReadThreeDCrossSection 按PDF标准表311读取剖切参数，不执行三维绘制
// 入参: object 剖切字典或引用
// 返回: ThreeDCrossSection 剖切参数, error 类型、方向、数值或引用错误
func (r *Reader) ReadThreeDCrossSection(object Object) (ThreeDCrossSection, error) {
	result := ThreeDCrossSection{Axis: -1, Opacity: .5, Color: [3]float64{1, 1, 1}, IntersectionColor: [3]float64{0, 1, 0}}
	dict, err := r.mediaDictionary(object, false)
	if err != nil {
		return result, err
	}
	result.Dictionary = dict
	typeName := Name("3DCrossSection")
	if err := r.threeDName(dict, "Type", &typeName, "3DCrossSection"); err != nil {
		return result, err
	}
	center, err := r.Resolve(dict["C"])
	if err != nil {
		return result, err
	}
	if center != nil {
		values, err := r.numberArray(center, 3)
		if err != nil {
			return result, err
		}
		for i, v := range values {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return result, fmt.Errorf("invalid 3D cross section center")
			}
			result.Center[i] = v
		}
	}
	value, err := r.Resolve(dict["O"])
	if err != nil {
		return result, err
	}
	orientation, ok := value.(Array)
	if !ok || len(orientation) != 3 {
		return result, fmt.Errorf("invalid 3D cross section orientation")
	}
	for i, component := range orientation {
		v, err := r.Resolve(component)
		if err != nil {
			return result, err
		}
		if v == nil {
			if result.Axis >= 0 {
				return result, fmt.Errorf("multiple 3D cross section axes")
			}
			result.Axis = i
		} else {
			number, err := r.number(v)
			if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
				return result, fmt.Errorf("invalid 3D cross section rotation")
			}
			result.Rotation[i] = number
		}
	}
	if result.Axis < 0 {
		return result, fmt.Errorf("missing 3D cross section axis")
	}
	if err := r.threeDNumber(dict, "PO", &result.Opacity); err != nil {
		return result, err
	}
	if result.Opacity < 0 || result.Opacity > 1 {
		return result, fmt.Errorf("invalid 3D cross section opacity")
	}
	if err := r.threeDColor(dict["PC"], &result.Color); err != nil {
		return result, err
	}
	value, err = r.Resolve(dict["IV"])
	if err != nil {
		return result, err
	}
	if value != nil {
		flag, ok := value.(Boolean)
		if !ok {
			return result, fmt.Errorf("invalid 3D intersection visibility")
		}
		result.IntersectionVisible = bool(flag)
	}
	if result.IntersectionVisible {
		if err := r.threeDColor(dict["IC"], &result.IntersectionColor); err != nil {
			return result, err
		}
	}
	return result, nil
}

// threeDColor 读取带颜色空间的三维颜色，未知空间保留调用方默认颜色
// 入参: object 颜色数组或引用, target 默认及输出颜色
// 返回: error 类型、分量或引用错误
func (r *Reader) threeDColor(object Object, target *[3]float64) error {
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return err
	}
	array, ok := value.(Array)
	if !ok || len(array) == 0 {
		return fmt.Errorf("invalid 3D color array")
	}
	space, err := r.Resolve(array[0])
	if err != nil {
		return err
	}
	if space != Name("DeviceRGB") {
		return nil
	}
	values, err := r.numberArray(Array(array[1:]), 3)
	if err != nil {
		return err
	}
	for i, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("invalid 3D color component")
		}
		target[i] = min(1, max(0, v))
	}
	return nil
}
