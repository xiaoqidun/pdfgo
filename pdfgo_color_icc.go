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
	"errors"
	"fmt"
	"hash"
	"maps"
	"math"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// maxColorSpaceParseNodes 限制单次颜色空间解析允许访问的最大节点数，防止共享DAG指数展开
const maxColorSpaceParseNodes = 4096

// maxColorProfileCacheEntries 限制单个Reader常驻缓存的ICC配置最大条数
const maxColorProfileCacheEntries = 256

// maxCanonicalDigestNodes 限制颜色空间规范摘要允许遍历的最大对象节点数
const maxCanonicalDigestNodes = 4096

// maxCanonicalDigestBytes 限制颜色空间规范摘要允许参与SHA-256计算的最大总字节数
const maxCanonicalDigestBytes int64 = 4 << 20

// maxICCLUTBytes 限制单个ICC配置展开多维查找表与管线浮点网格的累计内存上限
const maxICCLUTBytes int64 = 64 << 20

// errICCSourceProfileClass 区分非源配置类别，不将设备链接或抽象变换替换为设备色
var errICCSourceProfileClass = errors.New("invalid ICC source profile class")

// iccD50ToLinearSRGB 保存D50白点经Bradford适应到D65并转线性sRGB的合并矩阵
var iccD50ToLinearSRGB = [9]float64{
	3.133782735081906, -1.616878091008565, -0.490623328209115,
	-0.978761812801972, 1.916136685826815, 0.033441008074734,
	0.071966941276779, -0.229027051584764, 1.405790510443146,
}

// canonicalDigestHashPool 复用canonicalObjectDigest的单一SHA-256哈希实例
var canonicalDigestHashPool = sync.Pool{
	New: func() any {
		return sha256.New()
	},
}

// colorParseStateKey 作为Context键传递单次颜色空间解析状态
type colorParseStateKey struct{}

// iccStreamKey 标识单次解析或重映射中按配置流与声明分量数组合的缓存条目
type iccStreamKey struct {
	stream *Stream
	count  int
}

// iccAltCacheKey 标识单次解析中按配置流、分量数与替换标志缓存的备用空间条目
type iccAltCacheKey struct {
	stream    *Stream
	count     int
	effective bool
}

// separationCacheKey 标识单次解析中可复用的间接分色对象引用及替换标志
type separationCacheKey struct {
	ref       Reference
	effective bool
}

// colorParseState 保存单次颜色空间解析的节点与ICC内存预算及配置流、备用空间与分色缓存
type colorParseState struct {
	nodes        int
	iccBytes     int64
	iccSeen      *shadingByteTracker
	iccV5        map[iccStreamKey]bool
	iccSpaces    map[iccStreamKey]*iccColorSpace
	iccAltSpaces map[iccAltCacheKey]*iccColorSpace
	iccRecover   map[iccStreamKey]bool
	separations  map[separationCacheKey]*separationSpace
}

// iccRGBSpace 保存RGB矩阵曲线配置文件到sRGB的变换
type iccRGBSpace struct {
	matrix  calRGBSpace
	curves  [3]iccToneCurve
	inverse [9]float64
}

// iccGraySpace 保存灰度曲线及XYZ或Lab连接空间到sRGB的变换
type iccGraySpace struct {
	matrix calRGBSpace
	curve  iccToneCurve
	lab    bool
}

// iccToneCurve 保存ICC采样曲线或参数曲线
type iccToneCurve struct {
	samples    []uint16
	parameters []float64
	function   uint16
	direction  int8
	lut8       *[256]float64
}

// iccFastCache 缓存按4种渲染意图懒构建的灰度、矩阵曲线与3D/4D层级线性快速变换器
type iccFastCache struct {
	mu       sync.RWMutex
	grayDone [4]bool
	gray     [4]*[256][3]uint8
	rgbDone  [4]bool
	rgb      [4]*iccRGBFastLUT
	lutDone  [4]bool
	lut      [4]*iccLUTFast
}

// iccColorSpace 统一灰度、RGB、CMYK与Lab配置文件的绘制颜色变换
type iccColorSpace struct {
	data               []byte
	rgb                *iccRGBSpace
	gray               *iccGraySpace
	lut                *iccLUTSpace
	toFloat            [4]*iccProcessElements
	processPCS         string
	absoluteScale      [3]float64
	ranges             *[8]float64
	lab                bool
	inverse            *iccInverseSpace
	signature          *[32]byte
	alternate          *patternColorSpace
	alternateBlending  *ColorSpace
	alternateCount     int
	alternateDigest    [32]byte
	hasAlternateDigest bool
	intent             Name
	exactSRGB8State    uint32
	fast               *iccFastCache
}

// canonicalMemoKey 标识内存中可共享复用的复合对象指针与长度
type canonicalMemoKey struct {
	kind   uint8
	ptr    uintptr
	length int
}

// iccLUT 保存ICC输入曲线、多维查找表及输出曲线
type iccLUT struct {
	input, output  [][]float64
	inputIdentity  bool
	outputIdentity bool
	grid           int
	values         []float64
	matrix         [9]float64
	precision      int
	pipeline       *iccPipeline
}

// iccLUTSpace 保存按渲染意图划分的设备与连接空间变换
type iccLUTSpace struct {
	components int
	pcs        string
	toPCS      [3]*iccLUT
	fromPCS    [3]*iccLUT
}

// iccRGBFastLUT 预计算8位3通道矩阵曲线ICC到线性sRGB的对齐预乘矩阵列、通道解耦1D表与sRGB恒等标记
type iccRGBFastLUT struct {
	rLin         [256]float64
	gLin         [256]float64
	bLin         [256]float64
	rCol         [256][4]float64
	gCol         [256][4]float64
	bCol         [256][4]float64
	rColF32      [256][4]float32
	gColF32      [256][4]float32
	bColF32      [256][4]float32
	lut1D        [3][256]uint8
	decoupled    [3]bool
	allDecoupled bool
	identitySRGB bool
	curves       [3]iccToneCurve
	offset       [3]float64
	mat          [9]float64
	enc          *srgbEncodeLUT
}

// iccLUTFast 保存4元素对齐float32 3D/4D层级线性查找表、预乘白点矩阵与8位轴步长表，加速CMYK与多通道ICC转换
type iccLUTFast struct {
	channels          int
	values            []float32
	strides           [4]int32
	grid              [4]int
	inIdx             [4][256]int32
	inFrac            [4][256]float32
	pipeA             []iccToneCurve
	inputCurves       [][]float64
	inputIdentity     bool
	outputCurves      [][]float64
	outputIdentity    bool
	pipeM             []iccToneCurve
	pipeMatrix        []float64
	pipeB             []iccToneCurve
	pcsXYZ            bool
	simpleLab         bool
	simpleXYZ         bool
	labScale          float64
	d50ToSRGB         [9]float64
	labXYZToSRGBF32   [24]float32
	xyzScaleToSRGBF32 [24]float32
	labParamsF32      [24]float32
	enc               *srgbEncodeLUT
}

// colorParseICCLimit 计算单次颜色空间解析允许累计驻留的ICC字节上限
// 入参: r 文档阅读器
// 返回: int64 驻留字节上限
func colorParseICCLimit(r *Reader) int64 {
	limit := maxICCLUTBytes * 2
	if maxBytes, _ := effectiveStreamLimits(r, nil); maxBytes > 0 && maxBytes < maxICCLUTBytes {
		limit = max(maxBytes*2, 4096)
	}
	return limit
}

// consumeColorParseNode 复用或建立单次颜色空间解析状态并扣减节点预算
// 入参: ctx 取消上下文
// 返回: context.Context 携带解析状态的上下文, *colorParseState 解析状态, error 取消或预算超限错误
func consumeColorParseNode(ctx context.Context) (context.Context, *colorParseState, error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	state, _ := ctx.Value(colorParseStateKey{}).(*colorParseState)
	if state == nil {
		state = &colorParseState{}
		ctx = context.WithValue(ctx, colorParseStateKey{}, state)
	}
	state.nodes++
	if state.nodes > maxColorSpaceParseNodes {
		return ctx, state, fmt.Errorf("%w: color space parse limit exceeded", ErrStreamLimitExceeded)
	}
	return ctx, state, nil
}

// NewICCColorSpace 解析独立ICC配置快照，复用PDF颜色变换，不依赖PDF阅读器
// 转换输入为单位分量，Lab映射到L[0,100]及a、b[-128,127]
// 入参: data 配置文件，支持灰度、RGB、CMYK及Lab源空间
// 返回: *ColorSpace 不保留调用方缓冲的颜色空间, error 配置或变换错误
func NewICCColorSpace(data []byte) (*ColorSpace, error) {
	if len(data) < 132 {
		return nil, fmt.Errorf("invalid ICC profile header")
	}
	count := 0
	model := Name("")
	switch string(data[16:20]) {
	case "GRAY":
		count, model = 1, "DeviceGray"
	case "RGB ", "Lab ":
		count, model = 3, "DeviceRGB"
	case "CMYK":
		count, model = 4, "DeviceCMYK"
	default:
		return nil, &UnsupportedError{Feature: "ICC source color space " + string(data[16:20])}
	}
	if err := validateICCSourceHeader(data, count); err != nil {
		return nil, err
	}
	if binary.BigEndian.Uint32(data[64:68]) > 3 {
		return nil, fmt.Errorf("invalid ICC rendering intent")
	}
	data = bytes.Clone(data)
	profile, err := parseICCColorSpace(data, count, sha256.Sum256(data))
	if err != nil {
		return nil, err
	}
	if profile.lab {
		profile.ranges = &[8]float64{0, 100, -128, 127, -128, 127}
	}
	return &ColorSpace{Model: model, profile: profile}, nil
}

// parseICCColorSpace 解析已确定分量数的配置，所有来源共用矩阵、曲线和查找表实现
// 入参: data 配置快照, count 源分量数, key 内容摘要
// 返回: *iccColorSpace 不可变颜色变换, error 配置或预算错误
func parseICCColorSpace(data []byte, count int, key [32]byte) (*iccColorSpace, error) {
	model := map[int]string{1: "GRAY", 3: "RGB ", 4: "CMYK"}[count]
	if count == 3 && len(data) >= 20 && string(data[16:20]) == "Lab " {
		model = "Lab "
	}
	tags, err := iccProfileTags(data, model)
	if err != nil {
		return nil, err
	}
	signature := key
	space := &iccColorSpace{absoluteScale: iccAbsoluteScale(tags["wtpt"]), lab: model == "Lab ", signature: &signature, fast: &iccFastCache{}}
	switch binary.BigEndian.Uint32(data[64:68]) {
	case 0:
		space.intent = "Perceptual"
	case 2:
		space.intent = "Saturation"
	case 3:
		space.intent = "AbsoluteColorimetric"
	default:
		space.intent = "RelativeColorimetric"
	}
	budget := maxICCLUTBytes
	if tags["A2B0"] != nil {
		space.lut, err = parseICCLUTSpace(data, tags, &budget)
	} else if count == 1 {
		space.gray, err = parseICCGray(data, &budget)
	} else if count == 3 && !space.lab {
		space.rgb, err = parseICCRGB(data, &budget)
	} else {
		err = fmt.Errorf("missing ICC A2B0 transform")
	}
	if err != nil {
		return nil, err
	}
	space.processPCS = string(data[20:24])
	for n := range space.toFloat {
		name := fmt.Sprintf("D2B%d", n)
		if tag := tags[name]; tag != nil {
			reused := false
			for prev := 0; prev < n; prev++ {
				if sameICCTag(tag, tags[fmt.Sprintf("D2B%d", prev)]) {
					space.toFloat[n] = space.toFloat[prev]
					reused = true
					break
				}
			}
			if reused {
				continue
			}
			elements, sized := iccProcessElementsFloatCount(tag)
			if sized && (elements > math.MaxInt64/8 || elements*8 > budget) {
				return nil, fmt.Errorf("ICC %s: %w: ICC lookup table memory limit exceeded", name, ErrStreamLimitExceeded)
			}
			transform, err := parseICCProcessElements(tag)
			var unsupported *UnsupportedError
			if errors.As(err, &unsupported) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("ICC %s: %w", name, err)
			}
			if transform.input != int(count) || transform.output != 3 {
				return nil, fmt.Errorf("invalid ICC %s channels", name)
			}
			if sized {
				if err := iccReserveLUTBytes(&budget, elements); err != nil {
					return nil, fmt.Errorf("ICC %s: %w", name, err)
				}
			}
			space.toFloat[n] = transform
		}
	}
	space.inverse = newICCInverse(tags, int(count), space.processPCS)
	space.data = data
	return space, nil
}

// iccProcessElementsFloatCount 解析前估算mpet标签中去重元素的float64数组总元素数
// 入参: data mpet标签数据
// 返回: int64 估算元素总数, bool 是否为可估算的合法mpet头结构
func iccProcessElementsFloatCount(data []byte) (int64, bool) {
	if len(data) < 16 || string(data[:4]) != "mpet" {
		return 0, false
	}
	count := uint64(binary.BigEndian.Uint32(data[12:]))
	if count > maxICCProcessElements {
		return 0, false
	}
	blocks, err := iccProcessBlocks(data, 16, count)
	if err != nil {
		return 0, false
	}
	seen := make(map[*byte]bool, len(blocks))
	var total int64
	for _, block := range blocks {
		if seen[&block[0]] {
			continue
		}
		seen[&block[0]] = true
		kind := string(block[:4])
		in := uint64(binary.BigEndian.Uint16(block[8:]))
		out := uint64(binary.BigEndian.Uint16(block[10:]))
		if in == 0 || out == 0 {
			return 0, false
		}
		var elems uint64
		switch kind {
		case "cvst":
			if in != out {
				return 0, false
			}
			curveBlocks, err := iccProcessBlocks(block, 12, in)
			if err != nil {
				return 0, false
			}
			curveSeen := make(map[*byte]bool, len(curveBlocks))
			for _, curve := range curveBlocks {
				if curveSeen[&curve[0]] {
					continue
				}
				curveSeen[&curve[0]] = true
				n, ok := iccSegmentedCurveFloatCount(curve)
				if !ok {
					return 0, false
				}
				if n > math.MaxUint64-elems {
					return math.MaxInt64, true
				}
				elems += n
			}
		case "matf":
			if len(block) < 12 || out > uint64(len(block)-12)/4/(in+1) {
				return 0, false
			}
			elems = out * (in + 1)
		case "clut":
			if in > 16 || len(block) < 28 {
				return 0, false
			}
			elems = out
			for n := uint64(0); n < in; n++ {
				g := uint64(block[12+n])
				if g < 2 || elems > uint64(len(block)-28)/4/g {
					return 0, false
				}
				elems *= g
			}
		default:
			continue
		}
		if elems > uint64(math.MaxInt64-total) {
			return math.MaxInt64, true
		}
		total += int64(elems)
	}
	return total, true
}

// iccSegmentedCurveFloatCount 估算单条curf分段曲线的float64元素总数
// 入参: data curf分段曲线数据
// 返回: uint64 估算元素总数, bool 是否为可估算的合法curf结构
func iccSegmentedCurveFloatCount(data []byte) (uint64, bool) {
	if len(data) < 12 || string(data[:4]) != "curf" {
		return 0, false
	}
	count := int(binary.BigEndian.Uint16(data[8:]))
	if count == 0 || count-1 > (len(data)-12)/4 {
		return 0, false
	}
	total := uint64(count - 1)
	seg := data[12+4*(count-1):]
	for n := 0; n < count; n++ {
		if len(seg) < 12 {
			return 0, false
		}
		var add uint64
		switch string(seg[:4]) {
		case "parf":
			fn := int(binary.BigEndian.Uint16(seg[8:]))
			counts := [...]uint64{4, 5, 5}
			if fn >= len(counts) {
				return 0, false
			}
			add = counts[fn]
		case "samf":
			if n == 0 || n == count-1 {
				return 0, false
			}
			add = uint64(binary.BigEndian.Uint32(seg[8:]))
			if add == 0 {
				return 0, false
			}
		default:
			return 0, false
		}
		if add > uint64(len(seg)-12)/4 {
			return 0, false
		}
		if add > math.MaxUint64-total {
			return math.MaxUint64, true
		}
		total += add
		seg = seg[12+4*add:]
	}
	return total, true
}

// parseICCRGB 校验ICC标签边界并读取D50矩阵和色调曲线，共享曲线标签去重并扣减内存预算
// 入参: data 配置文件数据, budget 剩余字节预算指针
// 返回: *iccRGBSpace 颜色变换, error 配置或预算错误
func parseICCRGB(data []byte, budget *int64) (*iccRGBSpace, error) {
	tags, err := iccTags(data, "RGB ")
	if err != nil {
		return nil, err
	}
	s := &iccRGBSpace{matrix: calRGBSpace{gamma: [3]float64{1, 1, 1}}}
	source, target := bradford([3]float64{0.9642, 1, 0.8249}), bradford([3]float64{0.95047, 1, 1.08883})
	var trcs [3][]byte
	for i, channel := range []string{"r", "g", "b"} {
		s.matrix.adapt[i] = target[i] / source[i]
		xyz := tags[channel+"XYZ"]
		if len(xyz) != 20 || string(xyz[:4]) != "XYZ " {
			return nil, &UnsupportedError{Feature: "ICC colorant matrix"}
		}
		for j := 0; j < 3; j++ {
			s.matrix.matrix[i*3+j] = float64(int32(binary.BigEndian.Uint32(xyz[8+4*j:]))) / 65536
		}
		trc := tags[channel+"TRC"]
		trcs[i] = trc
		reused := false
		for prev := 0; prev < i; prev++ {
			if sameICCTag(trc, trcs[prev]) {
				s.curves[i] = s.curves[prev]
				reused = true
				break
			}
		}
		if reused {
			continue
		}
		s.curves[i], err = iccCurve(trc, budget)
		if err != nil {
			return nil, err
		}
	}
	s.inverse = iccInverseMatrix(s.matrix.matrix)
	return s, nil
}

// parseICCGray 读取灰度曲线，使用ICC定义的D50连接空间并扣减内存预算
// 入参: data 配置文件数据, budget 剩余字节预算指针
// 返回: *iccGraySpace 灰度颜色变换, error 配置或预算错误
func parseICCGray(data []byte, budget *int64) (*iccGraySpace, error) {
	tags, err := iccTags(data, "GRAY")
	if err != nil {
		return nil, err
	}
	white := tags["wtpt"]
	if len(white) != 20 || string(white[:4]) != "XYZ " {
		return nil, &UnsupportedError{Feature: "ICC gray white point"}
	}
	curve, err := iccCurve(tags["kTRC"], budget)
	if err != nil {
		return nil, err
	}
	s := &iccGraySpace{curve: curve, lab: string(data[20:24]) == "Lab ", matrix: calRGBSpace{gamma: [3]float64{1, 1, 1}, matrix: [9]float64{0.9642, 0, 0, 0, 1, 0, 0, 0, 0.8249}}}
	source, target := bradford([3]float64{0.9642, 1, 0.8249}), bradford([3]float64{0.95047, 1, 1.08883})
	for i := range s.matrix.adapt {
		s.matrix.adapt[i] = target[i] / source[i]
	}
	return s, nil
}

// iccAbsoluteScale 预计算媒体白点相对于D50的比率，缺失或无效时不提供传统绝对色度变换
// 入参: data 媒体白点标签
// 返回: [3]float64 换算比率，无效时为零
func iccAbsoluteScale(data []byte) [3]float64 {
	var scale [3]float64
	if len(data) != 20 || string(data[:4]) != "XYZ " {
		return scale
	}
	for i, illuminant := range [...]float64{.9642, 1, .8249} {
		white := float64(int32(binary.BigEndian.Uint32(data[8+4*i:]))) / 65536
		if white <= 0 {
			return [3]float64{}
		}
		scale[i] = white / illuminant
	}
	return scale
}

// iccTags 校验ICC标签边界并读取指定模型的配置文件标签
// 入参: data 配置文件数据, model 颜色模型
// 返回: map[string][]byte 配置文件标签, error 错误信息
func iccTags(data []byte, model string) (map[string][]byte, error) {
	tags, err := iccProfileTags(data, model)
	if err != nil {
		return nil, err
	}
	if string(data[20:24]) != "XYZ " && (model != "GRAY" || string(data[20:24]) != "Lab ") {
		return nil, &UnsupportedError{Feature: "ICC profile connection space"}
	}
	for _, name := range []string{"A2B0", "A2B1", "A2B2"} {
		if tags[name] != nil {
			return nil, &UnsupportedError{Feature: "ICC lookup table transform"}
		}
	}
	return tags, nil
}

// iccProfileTags 校验ICC头和标签边界，不预设颜色变换类型
// 入参: data 配置文件数据, model 颜色模型
// 返回: map[string][]byte 标签数据, error 格式错误
func iccProfileTags(data []byte, model string) (map[string][]byte, error) {
	tags, err := iccProfileDirectory(data, model)
	if err != nil {
		return nil, err
	}
	if data[8] != 2 && data[8] != 4 {
		return nil, &UnsupportedError{Feature: "ICC profile version"}
	}
	return tags, nil
}

// iccProfileDirectory 校验ICC头和标签目录，不将未知版本与格式损坏混为一类
// 入参: data 配置数据, model 预期源模型
// 返回: map[string][]byte 标签数据, error 头或目录错误
func iccProfileDirectory(data []byte, model string) (map[string][]byte, error) {
	if len(data) < 132 || string(data[36:40]) != "acsp" || uint64(binary.BigEndian.Uint32(data)) != uint64(len(data)) {
		return nil, fmt.Errorf("invalid ICC profile header")
	}
	if string(data[16:20]) != model || string(data[20:24]) != "XYZ " && string(data[20:24]) != "Lab " {
		return nil, fmt.Errorf("invalid ICC profile model")
	}
	count := uint64(binary.BigEndian.Uint32(data[128:]))
	if count > uint64(len(data)-132)/12 {
		return nil, fmt.Errorf("invalid ICC tag table")
	}
	tags := make(map[string][]byte, int(count))
	for i := 0; i < int(count); i++ {
		entry := data[132+12*i:]
		offset, size := uint64(binary.BigEndian.Uint32(entry[4:])), uint64(binary.BigEndian.Uint32(entry[8:]))
		if offset < 132+12*count || offset > uint64(len(data)) || size > uint64(len(data))-offset {
			return nil, fmt.Errorf("invalid ICC tag bounds")
		}
		name := string(entry[:4])
		if tags[name] != nil {
			return nil, fmt.Errorf("duplicate ICC tag %q", name)
		}
		tags[name] = data[offset : offset+size]
	}
	return tags, nil
}

// iccCurve 在可选字节预算内读取ICC采样曲线或参数曲线并校验定义域
// 入参: data 色调曲线标签数据, budget 可选剩余字节预算指针
// 返回: iccToneCurve 色调曲线, error 格式、预算或能力错误
func iccCurve(data []byte, budget *int64) (iccToneCurve, error) {
	if len(data) < 12 {
		return iccToneCurve{}, fmt.Errorf("invalid ICC tone curve length")
	}
	if string(data[:4]) == "para" {
		curve := iccToneCurve{function: binary.BigEndian.Uint16(data[8:])}
		counts := [...]int{1, 3, 4, 5, 7}
		if int(curve.function) >= len(counts) {
			return iccToneCurve{}, &UnsupportedError{Feature: "ICC parametric curve function"}
		}
		n := counts[curve.function]
		if len(data) < 12+4*n {
			return iccToneCurve{}, fmt.Errorf("invalid ICC parametric curve length")
		}
		curve.parameters = make([]float64, n)
		for i := range curve.parameters {
			curve.parameters[i] = float64(int32(binary.BigEndian.Uint32(data[12+4*i:]))) / 65536
		}
		if curve.parameters[0] <= 0 || (curve.function == 1 || curve.function == 2) && curve.parameters[1] <= 0 {
			return iccToneCurve{}, fmt.Errorf("invalid ICC parametric curve parameters")
		}
		points := []float64{0, 1}
		if curve.function >= 3 {
			d := curve.parameters[4]
			if d >= 0 && d <= 1 {
				points = append(points, d)
			}
		}
		for _, x := range points {
			if y := curve.parametric(x); math.IsNaN(y) || math.IsInf(y, 0) {
				return iccToneCurve{}, fmt.Errorf("undefined ICC parametric curve")
			}
		}
		curve.direction = 1
		if curve.evaluate(0) == curve.evaluate(1) {
			curve.direction = 2
		}
		curve.initLUT8()
		return curve, nil
	}
	if string(data[:4]) != "curv" {
		return iccToneCurve{}, &UnsupportedError{Feature: "ICC tone curve type"}
	}
	n := uint64(binary.BigEndian.Uint32(data[8:]))
	if n > uint64(len(data)-12)/2 {
		return iccToneCurve{}, fmt.Errorf("invalid ICC tone curve length")
	}
	if n == 1 {
		gamma := binary.BigEndian.Uint16(data[12:])
		if gamma == 0 {
			return iccToneCurve{}, fmt.Errorf("invalid ICC curve gamma")
		}
		curve := iccToneCurve{parameters: []float64{float64(gamma) / 256}}
		curve.initLUT8()
		return curve, nil
	}
	if n > 1 && budget != nil {
		if err := iccReserveBytes(budget, int64(n)*2); err != nil {
			return iccToneCurve{}, err
		}
	}
	curve := make([]uint16, int(n))
	for j := range curve {
		curve[j] = binary.BigEndian.Uint16(data[12+2*j:])
	}
	return iccToneCurve{samples: curve, direction: iccCurveDirection(curve)}, nil
}

// iccCurveDirection 检查采样曲线的单调方向，常量和非单调曲线不可反求
// 入参: samples 曲线采样值
// 返回: int8 递增为1、递减为-1、不可逆为2
func iccCurveDirection(samples []uint16) int8 {
	var direction int8
	for n := 1; n < len(samples); n++ {
		step := int8(0)
		if samples[n] > samples[n-1] {
			step = 1
		} else if samples[n] < samples[n-1] {
			step = -1
		}
		if step != 0 {
			if direction != 0 && direction != step {
				return 2
			}
			direction = step
		}
	}
	if direction == 0 {
		return 2
	}
	return direction
}

// iccProfileCacheBytes 估算单个已解析ICC配置及其备用空间在缓存中占用的近似字节数
// 入参: space 已解析的ICC配置
// 返回: int64 估算字节数
func iccProfileCacheBytes(space *iccColorSpace) int64 {
	return iccProfileMemoryBytes(space, &shadingByteTracker{})
}

// iccProfileMemoryBytes 按指针去重估算ICC配置及其嵌套备用空间的近似内存占用
// 入参: space 已解析的ICC配置, seen 节点去重表
// 返回: int64 估算字节数
func iccProfileMemoryBytes(space *iccColorSpace, seen *shadingByteTracker) int64 {
	if space == nil {
		return 0
	}
	if seen.profiles == nil {
		seen.profiles = make(map[*iccColorSpace]bool)
	}
	if seen.profiles[space] {
		return 0
	}
	seen.profiles[space] = true
	size := int64(256) + int64(len(space.data))
	if space.rgb != nil {
		seenSamples := make(map[*uint16]bool, len(space.rgb.curves))
		for _, curve := range space.rgb.curves {
			if len(curve.samples) > 0 && !seenSamples[&curve.samples[0]] {
				seenSamples[&curve.samples[0]] = true
				size += int64(len(curve.samples)) * 2
			}
		}
	}
	if space.gray != nil {
		size += int64(len(space.gray.curve.samples)) * 2
	}
	if space.lut != nil {
		seenLUT := make(map[*iccLUT]bool, len(space.lut.toPCS))
		for _, lut := range space.lut.toPCS {
			if lut == nil || seenLUT[lut] {
				continue
			}
			seenLUT[lut] = true
			size += iccLUTMemoryBytes(lut)
		}
	}
	seenProc := make(map[*iccProcessElements]bool, len(space.toFloat))
	for _, proc := range space.toFloat {
		if proc == nil || seenProc[proc] {
			continue
		}
		seenProc[proc] = true
		size += iccProcessMemoryBytes(proc)
	}
	if space.inverse != nil {
		if space.inverse.ready.Load() {
			size += space.inverse.initBytes
		} else {
			size += space.inverse.tagBytes
		}
	}
	if space.alternate != nil {
		size += colorSpaceMemoryBytes(space.alternateBlending, seen) + separationSpaceBytes(space.alternate.separation, seen) + tintMemoryBytes(space.alternate.deviceN, seen) + imagePaletteBytes(space.alternate.palette, seen)
	}
	return size
}

// iccLUTMemoryBytes 估算单个ICC查找表或其多阶段管线的近似内存字节数
// 入参: lut 查找表定义
// 返回: int64 估算字节数
func iccLUTMemoryBytes(lut *iccLUT) int64 {
	var size int64
	if lut.pipeline != nil {
		p := lut.pipeline
		size += int64(len(p.values)+len(p.matrix)+len(p.grid)) * 8
		seenSamples := make(map[*uint16]bool)
		seenParams := make(map[*float64]bool)
		for _, set := range [][]iccToneCurve{p.a, p.b, p.m} {
			for _, curve := range set {
				if len(curve.samples) > 0 && !seenSamples[&curve.samples[0]] {
					seenSamples[&curve.samples[0]] = true
					size += int64(len(curve.samples)) * 2
				}
				if len(curve.parameters) > 0 && !seenParams[&curve.parameters[0]] {
					seenParams[&curve.parameters[0]] = true
					size += int64(len(curve.parameters)) * 8
				}
			}
		}
		return size
	}
	size += int64(len(lut.values)) * 8
	for _, curve := range lut.input {
		size += int64(len(curve)) * 8
	}
	for _, curve := range lut.output {
		size += int64(len(curve)) * 8
	}
	return size
}

// iccProcessMemoryBytes 估算单个ICC浮点多阶段变换去重后的近似内存字节数
// 入参: proc 浮点多阶段变换
// 返回: int64 估算字节数
func iccProcessMemoryBytes(proc *iccProcessElements) int64 {
	var size int64
	seenValues := make(map[*float64]bool)
	seenBreaks := make(map[*float64]bool)
	seenSeg := make(map[*iccCurveSegment]bool)
	for _, elem := range proc.elements {
		if len(elem.values) > 0 && !seenValues[&elem.values[0]] {
			seenValues[&elem.values[0]] = true
			size += int64(len(elem.values)) * 8
		}
		for _, curve := range elem.curves {
			if len(curve.breaks) > 0 && !seenBreaks[&curve.breaks[0]] {
				seenBreaks[&curve.breaks[0]] = true
				size += int64(len(curve.breaks)) * 8
			}
			if len(curve.segments) > 0 && !seenSeg[&curve.segments[0]] {
				seenSeg[&curve.segments[0]] = true
				for _, seg := range curve.segments {
					size += int64(len(seg.parameters)+len(seg.samples)) * 8
				}
			}
		}
	}
	return size
}

// iccIntentSlot 将规范渲染意图映射为4槽缓存下标
// 入参: intent 渲染意图
// 返回: int 槽位下标0..3, bool 是否有效
func iccIntentSlot(intent Name) (int, bool) {
	switch intent {
	case "", "RelativeColorimetric":
		return 1, true
	case "Perceptual":
		return 0, true
	case "Saturation":
		return 2, true
	case "AbsoluteColorimetric":
		return 3, true
	default:
		return 0, false
	}
}

// validateICCSourceHeader 按PDF要求校验源配置类别、模型与分量数
// 入参: data 配置数据, count PDF声明的分量数
// 返回: error 配置格式或声明冲突
func validateICCSourceHeader(data []byte, count int) error {
	if len(data) < 132 || string(data[36:40]) != "acsp" || uint64(binary.BigEndian.Uint32(data)) != uint64(len(data)) {
		return fmt.Errorf("invalid ICC profile header")
	}
	switch string(data[12:16]) {
	case "scnr", "mntr", "prtr", "spac":
	default:
		return errICCSourceProfileClass
	}
	model := string(data[16:20])
	components := map[string]int{"GRAY": 1, "RGB ": 3, "CMYK": 4, "Lab ": 3}[model]
	if components == 0 || components != count {
		return fmt.Errorf("invalid ICC source profile components")
	}
	if string(data[20:24]) != "XYZ " && string(data[20:24]) != "Lab " {
		return fmt.Errorf("invalid ICC profile connection space")
	}
	return nil
}

// iccReserveBytes 从ICC查找表预算中扣减指定字节数
// 入参: budget 剩余字节预算指针, size 新增字节数
// 返回: error 超出预算时返回包装ErrStreamLimitExceeded的错误
func iccReserveBytes(budget *int64, size int64) error {
	if size < 0 || size > *budget {
		return fmt.Errorf("%w: ICC lookup table memory limit exceeded", ErrStreamLimitExceeded)
	}
	*budget -= size
	return nil
}

// iccReserveLUTBytes 从ICC查找表预算中扣减指定数量float64元素的内存字节
// 入参: budget 剩余字节预算指针, elements 新增float64元素数
// 返回: error 超出预算时返回包装ErrStreamLimitExceeded的错误
func iccReserveLUTBytes(budget *int64, elements int64) error {
	if elements < 0 || elements > math.MaxInt64/8 {
		return fmt.Errorf("%w: ICC lookup table memory limit exceeded", ErrStreamLimitExceeded)
	}
	return iccReserveBytes(budget, elements*8)
}

// parseICCLUTSpace 读取ICC源空间的正向查找表，共享标签去重并受累计内存预算约束
// 入参: data 配置文件数据, tags 已校验的标签, budget 剩余查找表字节预算指针
// 返回: *iccLUTSpace 颜色变换, error 格式、能力或预算错误
func parseICCLUTSpace(data []byte, tags map[string][]byte, budget *int64) (*iccLUTSpace, error) {
	s := &iccLUTSpace{pcs: string(data[20:24])}
	switch string(data[16:20]) {
	case "GRAY":
		s.components = 1
	case "RGB ", "Lab ":
		s.components = 3
	case "CMYK":
		s.components = 4
	default:
		return nil, &UnsupportedError{Feature: "ICC lookup table color model"}
	}
	for i := range s.toPCS {
		name := fmt.Sprintf("A2B%d", i)
		if tag := tags[name]; tag != nil {
			for j := 0; j < i; j++ {
				if sameICCTag(tag, tags[fmt.Sprintf("A2B%d", j)]) {
					s.toPCS[i] = s.toPCS[j]
					break
				}
			}
			if s.toPCS[i] != nil {
				continue
			}
			lut, err := iccLookupTransform(tag, s.components, 3, s.pcs, false, budget)
			if err != nil {
				return nil, fmt.Errorf("ICC %s: %w", name, err)
			}
			s.toPCS[i] = lut
		}
	}
	if s.toPCS[0] == nil {
		return nil, fmt.Errorf("missing ICC A2B0 transform")
	}
	return s, nil
}

// iccLookupTransform 在给定字节预算内按变换方向校验查找表通道、PCS编码及矩阵
// 入参: data 标签数据, input 输入通道, output 输出通道, pcs 连接空间, inverse 是否逆向, budget 剩余字节预算指针
// 返回: *iccLUT 查找表, error 无效变换或预算错误
func iccLookupTransform(data []byte, input, output int, pcs string, inverse bool, budget *int64) (*iccLUT, error) {
	if len(data) >= 4 && (string(data[:4]) == "mAB " && inverse || string(data[:4]) == "mBA " && !inverse) {
		return nil, fmt.Errorf("invalid ICC lookup direction")
	}
	lut, err := parseICCLUT(data, budget)
	if err != nil {
		return nil, err
	}
	if len(lut.input) != input || len(lut.output) != output {
		return nil, fmt.Errorf("invalid ICC lookup channels")
	}
	if pcs == "XYZ " && lut.precision == 8 {
		return nil, &UnsupportedError{Feature: "8-bit ICC XYZ encoding"}
	}
	if lut.pipeline == nil && (!inverse || pcs != "XYZ ") && lut.matrix != [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1} {
		return nil, fmt.Errorf("invalid ICC lookup matrix")
	}
	return lut, nil
}

// parseICCLUT 解析ICC查找表及多阶段变换，按实际数据长度校验维数并约束展开内存
// 入参: data 标签数据, budget 剩余字节预算指针
// 返回: *iccLUT 查找表, error 格式或预算错误
func parseICCLUT(data []byte, budget *int64) (*iccLUT, error) {
	if len(data) >= 4 && (string(data[:4]) == "mAB " || string(data[:4]) == "mBA ") {
		return parseICCPipeline(data, budget)
	}
	if len(data) < 48 {
		return nil, fmt.Errorf("invalid ICC lookup table header")
	}
	s := &iccLUT{grid: int(data[10]), precision: 8}
	width, offset, input, output := 1, 48, 256, 256
	switch string(data[:4]) {
	case "mft1":
	case "mft2":
		if len(data) < 52 {
			return nil, fmt.Errorf("invalid ICC lookup table header")
		}
		width, offset, s.precision = 2, 52, 16
		input, output = int(binary.BigEndian.Uint16(data[48:])), int(binary.BigEndian.Uint16(data[50:]))
		if input < 2 || input > 4096 || output < 2 || output > 4096 {
			return nil, fmt.Errorf("invalid ICC lookup curve size")
		}
	default:
		return nil, &UnsupportedError{Feature: "ICC lookup table type " + string(data[:4])}
	}
	in, out := int(data[8]), int(data[9])
	if in < 1 || in > 4 || out < 1 || out > 4 || s.grid < 2 {
		return nil, fmt.Errorf("invalid ICC lookup dimensions")
	}
	count := out
	for i := 0; i < in; i++ {
		if count > (len(data)-offset)/width/s.grid {
			return nil, fmt.Errorf("truncated ICC lookup grid")
		}
		count *= s.grid
	}
	if input*in+count+output*out > (len(data)-offset)/width {
		return nil, fmt.Errorf("truncated ICC lookup table")
	}
	if err := iccReserveLUTBytes(budget, int64(input)*int64(in)+int64(count)+int64(output)*int64(out)); err != nil {
		return nil, err
	}
	for i := range s.matrix {
		s.matrix[i] = float64(int32(binary.BigEndian.Uint32(data[12+4*i:]))) / 65536
	}
	read := func(count int) []float64 {
		values := make([]float64, count)
		for i := range values {
			if width == 1 {
				values[i] = float64(data[offset]) / 255
			} else {
				values[i] = float64(binary.BigEndian.Uint16(data[offset:])) / 65535
			}
			offset += width
		}
		return values
	}
	s.input = make([][]float64, in)
	s.inputIdentity = true
	for i := range s.input {
		s.input[i] = read(input)
		if !iccIdentityCurve(s.input[i]) {
			s.inputIdentity = false
		}
	}
	s.values = read(count)
	s.output = make([][]float64, out)
	s.outputIdentity = true
	for i := range s.output {
		s.output[i] = read(output)
		if !iccIdentityCurve(s.output[i]) {
			s.outputIdentity = false
		}
	}
	return s, nil
}

// iccIdentityCurve 判断查找表曲线是否为恒等映射
// 入参: curve 查找表曲线
// 返回: bool 是否恒等
func iccIdentityCurve(curve []float64) bool {
	return len(curve) == 2 && curve[0] == 0 && curve[1] == 1
}

// iccLookupCurve 线性插值输入或输出表，允许非单调曲线
// 入参: curve 查找表, x 单位输入
// 返回: float64 插值结果
func iccLookupCurve(curve []float64, x float64) float64 {
	if !(x > 0) {
		return curve[0]
	}
	if x >= 1 {
		return curve[len(curve)-1]
	}
	x *= float64(len(curve) - 1)
	i := min(int(x), len(curve)-2)
	return curve[i] + (x-float64(i))*(curve[i+1]-curve[i])
}

// iccIntentIndex 选择ICC查找表的渲染意图
// 入参: intent PDF渲染意图
// 返回: int 标签序号, error 未支持的意图
func iccIntentIndex(intent Name) (int, error) {
	switch intent {
	case "", "RelativeColorimetric":
		return 1, nil
	case "Perceptual":
		return 0, nil
	case "Saturation":
		return 2, nil
	default:
		return 0, &UnsupportedError{Feature: "ICC rendering intent " + string(intent)}
	}
}

// iccXYZRGB 将D50色度适应到D65并编码为sRGB
// 入参: xyz D50色度
// 返回: [3]float64 单位sRGB分量
func iccXYZRGB(xyz [3]float64) [3]float64 {
	m := iccD50ToLinearSRGB
	table := srgbHighPrecTable()
	return [3]float64{
		srgbEncodeLinear(table, m[0]*xyz[0]+m[1]*xyz[1]+m[2]*xyz[2]),
		srgbEncodeLinear(table, m[3]*xyz[0]+m[4]*xyz[1]+m[5]*xyz[2]),
		srgbEncodeLinear(table, m[6]*xyz[0]+m[7]*xyz[1]+m[8]*xyz[2]),
	}
}

// ycbcrRowToNRGBA8 批量将一行YCbCr样本转换为不透明NRGBA8，4:4:4与4:2:x优先命中AVX2/NEON SIMD内核
// 入参: dst 目标4字节NRGBA行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, w 像素宽度, shiftX 色度水平右移位数
func ycbcrRowToNRGBA8(dst, yRow, cbRow, crRow []byte, w int, shiftX uint) {
	if w <= 0 {
		return
	}
	dst = dst[:w*4]
	yRow = yRow[:w]
	x := 0
	if shiftX == 0 {
		x = ycbcr444RowToNRGBA8SIMD(dst, yRow, cbRow, crRow, w)
		for ; x < w; x++ {
			r, g, b := ycbcrToRGB8(yRow[x], cbRow[x], crRow[x])
			off := x * 4
			dst[off], dst[off+1], dst[off+2], dst[off+3] = r, g, b, 255
		}
		return
	}
	if shiftX == 1 {
		pairs := w >> 1
		donePairs := ycbcr42xRowToNRGBA8SIMD(dst, yRow, cbRow, crRow, pairs)
		x = donePairs << 1
		for ; x < w; x++ {
			ci := x >> 1
			r, g, b := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
			off := x * 4
			dst[off], dst[off+1], dst[off+2], dst[off+3] = r, g, b, 255
		}
		return
	}
	for ; x < w; x++ {
		ci := x >> shiftX
		r, g, b := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
		off := x * 4
		dst[off], dst[off+1], dst[off+2], dst[off+3] = r, g, b, 255
	}
}

// reserveICC 将新增独立ICC配置的近似驻留内存计入单次颜色空间解析预算
// 入参: r 文档阅读器, space 已解析ICC配置
// 返回: error 超出驻留预算时返回包装ErrStreamLimitExceeded的错误
func (s *colorParseState) reserveICC(r *Reader, space *iccColorSpace) error {
	if space == nil {
		return nil
	}
	if s.iccSeen == nil {
		s.iccSeen = &shadingByteTracker{}
	}
	size := iccProfileMemoryBytes(space, s.iccSeen)
	limit := colorParseICCLimit(r)
	if size > limit-s.iccBytes {
		return fmt.Errorf("%w: ICC color space memory limit exceeded", ErrStreamLimitExceeded)
	}
	s.iccBytes += size
	return nil
}

// ICCSource 返回ICC源模型及实际分量范围，不分配配置副本
// 返回: Name GRAY、RGB、CMYK或Lab，非ICC空间为空, [8]float64 各分量的上下限
func (s *ColorSpace) ICCSource() (Name, [8]float64) {
	if s == nil || s.profile == nil || len(s.profile.data) < 132 {
		return "", [8]float64{}
	}
	var model Name
	switch string(s.profile.data[16:20]) {
	case "GRAY":
		model = "GRAY"
	case "RGB ":
		model = "RGB"
	case "CMYK":
		model = "CMYK"
	case "Lab ":
		model = "Lab"
	}
	return model, s.profile.sourceRanges()
}

// ICCProfile 导出独立配置快照，按ICC嵌入规则设置意图，不改标签与配置标识
// 入参: intent 输出渲染意图，空值或未知值按PDF规则使用相对色度
// 返回: []byte 配置快照，非ICC空间为nil
func (s *ColorSpace) ICCProfile(intent Name) []byte {
	if s == nil || s.profile == nil || len(s.profile.data) < 132 {
		return nil
	}
	data := bytes.Clone(s.profile.data)
	value := uint32(1)
	switch normalizeRenderingIntent(intent) {
	case "Perceptual":
		value = 0
	case "Saturation":
		value = 2
	case "AbsoluteColorimetric":
		value = 3
	}
	binary.BigEndian.PutUint32(data[64:68], value)
	return data
}

// iccProfileStream 解析ICC配置流及必需的分量数，支持间接引用
// 入参: object ICCBased颜色空间数组
// 返回: *Stream 配置流, Integer 分量数, error 解析或类型错误
func (r *Reader) iccProfileStream(object Array) (*Stream, Integer, error) {
	if len(object) != 2 || object[0] != Name("ICCBased") {
		return nil, 0, fmt.Errorf("invalid ICCBased color space")
	}
	value, err := r.Resolve(object[1])
	if err != nil {
		return nil, 0, err
	}
	stream, ok := value.(*Stream)
	if !ok || stream == nil {
		return nil, 0, fmt.Errorf("invalid ICC profile stream")
	}
	value, err = r.Resolve(stream.Dictionary["N"])
	if err != nil {
		return nil, 0, err
	}
	count, ok := value.(Integer)
	if !ok || count != 1 && count != 3 && count != 4 {
		return nil, 0, fmt.Errorf("invalid ICC component count")
	}
	return stream, count, nil
}

// lookupICCRef 从文档级缓存按间接引用查询已验证ICC配置或v5标记，消除重复Flate解压与SHA-256
// 入参: stream ICC流对象, count 声明通道数
// 返回: iccRefCacheEntry 缓存项, bool 是否命中
func (r *Reader) lookupICCRef(stream *Stream, count int) (iccRefCacheEntry, bool) {
	if r == nil || stream == nil || stream.Reference.Number <= 0 || !r.ownsObject(stream.reader, stream.cache) {
		return iccRefCacheEntry{}, false
	}
	key := iccRefCacheKey{ref: stream.Reference, count: count}
	if r.shared == nil {
		entry, ok := r.iccByRef[key]
		return entry, ok
	}
	r.shared.iccMu.RLock()
	entry, ok := r.shared.iccByRef[key]
	r.shared.iccMu.RUnlock()
	return entry, ok
}

// storeICCRef 将已成功验证的间接引用ICC配置写入文档级缓存
// 入参: stream ICC流对象, count 声明通道数, space 已解析配置（v5为空）, isV5 是否为v5配置文件
func (r *Reader) storeICCRef(stream *Stream, count int, space *iccColorSpace, isV5 bool) {
	if r == nil || stream == nil || stream.Reference.Number <= 0 || !r.ownsObject(stream.reader, stream.cache) {
		return
	}
	key := iccRefCacheKey{ref: stream.Reference, count: count}
	if r.shared == nil {
		if r.iccByRef == nil {
			r.iccByRef = make(map[iccRefCacheKey]iccRefCacheEntry, 8)
		} else if len(r.iccByRef) >= maxColorProfileCacheEntries {
			clear(r.iccByRef)
		}
		r.iccByRef[key] = iccRefCacheEntry{space: space, isV5: isV5}
		return
	}
	r.shared.iccMu.Lock()
	if !r.isClosed() {
		if r.shared.iccByRef == nil {
			r.shared.iccByRef = make(map[iccRefCacheKey]iccRefCacheEntry, 8)
		} else if len(r.shared.iccByRef) >= maxColorProfileCacheEntries {
			clear(r.shared.iccByRef)
		}
		r.shared.iccByRef[key] = iccRefCacheEntry{space: space, isV5: isV5}
	}
	r.shared.iccMu.Unlock()
}

// readICCSourceSpaceContext 在取消上下文内读取原始或已按资源校验的ICC源空间
// 入参: ctx 取消上下文, object ICCBased数组, effective 是否已按资源校验并替换
// 返回: *iccColorSpace 源颜色变换, error 配置、备用定义、预算或取消错误
func (r *Reader) readICCSourceSpaceContext(ctx context.Context, object Array, effective bool) (*iccColorSpace, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	ctx, state, err := consumeColorParseNode(ctx)
	if err != nil {
		return nil, err
	}
	if r.colorProfileDepth >= 64 {
		return nil, fmt.Errorf("color space recursion limit exceeded")
	}
	r.colorProfileDepth++
	defer func() { r.colorProfileDepth-- }()
	stream, count, err := r.iccProfileStream(object)
	if err != nil {
		return nil, err
	}
	ranges, err := r.iccRanges(stream.Dictionary["Range"], int(count))
	if err != nil {
		return nil, err
	}
	streamKey := iccStreamKey{stream: stream, count: int(count)}
	if cached := state.iccSpaces[streamKey]; cached != nil {
		return cached.withRanges(ranges), nil
	}
	altKey := iccAltCacheKey{stream: stream, count: int(count), effective: effective}
	if cached := state.iccAltSpaces[altKey]; cached != nil {
		return cached.withRanges(ranges), nil
	}
	cacheAlt := func(base *iccColorSpace) (*iccColorSpace, error) {
		if err := state.reserveICC(r, base); err != nil {
			return nil, err
		}
		if state.iccAltSpaces == nil {
			state.iccAltSpaces = make(map[iccAltCacheKey]*iccColorSpace)
		}
		state.iccAltSpaces[altKey] = base
		return base.withRanges(ranges), nil
	}
	loadAlt := func() (*iccColorSpace, error) {
		ctx = withGradientParseBudget(ctx, r)
		base, err := r.readICCAlternate(ctx, stream, int(count), effective)
		if err != nil {
			return nil, err
		}
		return cacheAlt(base)
	}
	if state.iccV5[streamKey] || state.iccRecover[streamKey] {
		return loadAlt()
	}
	if refEntry, ok := r.lookupICCRef(stream, int(count)); ok {
		if refEntry.isV5 {
			if state.iccV5 == nil {
				state.iccV5 = make(map[iccStreamKey]bool)
			}
			state.iccV5[streamKey] = true
			return loadAlt()
		}
		if refEntry.space != nil {
			if err := state.reserveICC(r, refEntry.space); err != nil {
				return nil, err
			}
			if state.iccSpaces == nil {
				state.iccSpaces = make(map[iccStreamKey]*iccColorSpace)
			}
			state.iccSpaces[streamKey] = refEntry.space
			return refEntry.space.withRanges(ranges), nil
		}
	}
	var space *iccColorSpace
	pooled, data, err := r.decodeStreamPooled(ctx, stream)
	if err == nil {
		space, err = r.readICCProfileData(ctx, data, int(count))
	}
	releaseStreamBuffer(pooled)
	if err != nil {
		if ctx.Err() != nil || isFatalReaderError(err) {
			return nil, err
		}
		ctx = withGradientParseBudget(ctx, r)
		base, recErr := r.recoverICCAlternate(ctx, stream, int(count), effective, err)
		if recErr != nil {
			return nil, recErr
		}
		if state.iccRecover == nil {
			state.iccRecover = make(map[iccStreamKey]bool)
		}
		state.iccRecover[streamKey] = true
		return cacheAlt(base)
	}
	if space == nil {
		r.storeICCRef(stream, int(count), nil, true)
		if state.iccV5 == nil {
			state.iccV5 = make(map[iccStreamKey]bool)
		}
		state.iccV5[streamKey] = true
		return loadAlt()
	}
	r.storeICCRef(stream, int(count), space, false)
	if err := state.reserveICC(r, space); err != nil {
		return nil, err
	}
	if state.iccSpaces == nil {
		state.iccSpaces = make(map[iccStreamKey]*iccColorSpace)
	}
	state.iccSpaces[streamKey] = space
	return space.withRanges(ranges), nil
}

// readICCProfileData 校验并缓存源配置，后续版本返回空值以选择标准备用空间
// 入参: ctx 取消上下文, data 配置数据, count PDF声明的分量数
// 返回: *iccColorSpace 配置变换，后续版本为空, error 配置、取消或预算错误
func (r *Reader) readICCProfileData(ctx context.Context, data []byte, count int) (*iccColorSpace, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := validateICCSourceHeader(data, count); err != nil {
		return nil, err
	}
	if data[8] > 4 {
		_, err := iccProfileDirectory(data, string(data[16:20]))
		return nil, err
	}
	key := sha256.Sum256(data)
	if r.shared != nil {
		r.shared.iccMu.RLock()
		cached := r.shared.colorProfiles[key]
		r.shared.iccMu.RUnlock()
		if cached != nil {
			if cached.components() != count {
				return nil, fmt.Errorf("invalid ICC component count")
			}
			return cached, nil
		}
		space, err := r.shared.iccFlight.do(ctx, key, func() (*iccColorSpace, error) {
			r.shared.iccMu.RLock()
			hit := r.shared.colorProfiles[key]
			r.shared.iccMu.RUnlock()
			if hit != nil {
				return hit, nil
			}
			parsed, parseErr := parseICCColorSpace(data, count, key)
			if parseErr != nil {
				return nil, parseErr
			}
			spaceBytes := iccProfileCacheBytes(parsed)
			r.shared.iccMu.Lock()
			if !r.isClosed() {
				if r.shared.colorProfiles == nil {
					r.shared.colorProfiles = make(map[[32]byte]*iccColorSpace)
				} else if len(r.shared.colorProfiles) >= maxColorProfileCacheEntries || r.shared.iccCacheBytes+spaceBytes > maxICCLUTBytes*2 {
					clear(r.shared.colorProfiles)
					r.shared.iccCacheBytes = 0
				}
				if spaceBytes <= maxICCLUTBytes*2 {
					r.shared.colorProfiles[key] = parsed
					r.shared.iccCacheBytes += spaceBytes
				}
				if r.isUnsharedRoot() {
					r.colorProfiles = r.shared.colorProfiles
				}
			}
			r.shared.iccMu.Unlock()
			return parsed, nil
		})
		if err != nil {
			return nil, err
		}
		if space.components() != count {
			return nil, fmt.Errorf("invalid ICC component count")
		}
		return space, nil
	}
	if cached := r.colorProfiles[key]; cached != nil {
		if cached.components() != count {
			return nil, fmt.Errorf("invalid ICC component count")
		}
		return cached, nil
	}
	space, err := parseICCColorSpace(data, count, key)
	if err != nil {
		return nil, err
	}
	spaceBytes := iccProfileCacheBytes(space)
	if r.colorProfiles == nil {
		r.colorProfiles = make(map[[32]byte]*iccColorSpace)
	} else {
		var cachedBytes int64
		for _, cached := range r.colorProfiles {
			cachedBytes += iccProfileCacheBytes(cached)
		}
		if len(r.colorProfiles) >= maxColorProfileCacheEntries || cachedBytes+spaceBytes > maxICCLUTBytes*2 {
			clear(r.colorProfiles)
		}
	}
	if spaceBytes <= maxICCLUTBytes*2 {
		r.colorProfiles[key] = space
	}
	return space, nil
}

// iccRanges 读取PDF声明的源分量范围，缺省或单位范围不分配配置副本
// 入参: object 范围数组, count 源分量数
// 返回: *[8]float64 分量范围，单位范围为nil, error 无效范围
func (r *Reader) iccRanges(object Object, count int) (*[8]float64, error) {
	object, err := r.Resolve(object)
	if err != nil || object == nil {
		return nil, err
	}
	values, err := r.numberArray(object, count*2)
	if err != nil {
		return nil, err
	}
	var ranges [8]float64
	unit := true
	for i := range count {
		low, high := values[2*i], values[2*i+1]
		if math.IsNaN(low) || math.IsNaN(high) || math.IsInf(low, 0) || math.IsInf(high, 0) || low > high {
			return nil, fmt.Errorf("invalid ICC component range")
		}
		ranges[2*i], ranges[2*i+1] = low, high
		unit = unit && low == 0 && high == 1
	}
	if unit {
		return nil, nil
	}
	return &ranges, nil
}

// withRanges 复用不可变ICC变换，为当前PDF定义保留独立分量范围
// 入参: ranges 源分量范围
// 返回: *iccColorSpace 当前定义的颜色空间
func (s *iccColorSpace) withRanges(ranges *[8]float64) *iccColorSpace {
	if ranges == nil {
		return s
	}
	copy := *s
	copy.ranges = ranges
	return &copy
}

// sourceRanges 返回PDF源分量范围，不使用PCS编码范围替代
// 返回: [8]float64 每个源分量的最小与最大值
func (s *iccColorSpace) sourceRanges() [8]float64 {
	if s.ranges != nil {
		return *s.ranges
	}
	return [8]float64{0, 1, 0, 1, 0, 1, 0, 1}
}

// normalize 将实际源分量裁切到PDF范围并映射为合成使用的单位分量
// 入参: values 实际源分量
// 返回: [4]float64 单位分量
func (s *iccColorSpace) normalize(values []float64) [4]float64 {
	var result [4]float64
	ranges := s.sourceRanges()
	for i, value := range values {
		low, high := ranges[2*i], ranges[2*i+1]
		if low != high {
			if !(value > low) {
				value = low
			} else if value > high {
				value = high
			}
			result[i] = functionPosition(value, low, high)
		}
	}
	return result
}

// deviceValues 将合成分量恢复到ICC设备单位，Lab浮点标签使用真实Lab数值
// 入参: values 单位分量
// 返回: [4]float64 ICC设备分量
func (s *iccColorSpace) deviceValues(values []float64) [4]float64 {
	var result [4]float64
	if s.ranges == nil {
		copy(result[:], values)
		return result
	}
	for i, value := range values {
		result[i] = functionValue(value, s.ranges[2*i], s.ranges[2*i+1])
	}
	return result
}

// components 返回配置文件的颜色分量数
// 返回: int 分量数
func (s *iccColorSpace) components() int {
	if s.alternate != nil {
		return s.alternateCount
	}
	if s.lut != nil {
		return s.lut.components
	}
	if s.gray != nil {
		return 1
	}
	return 3
}

// paint 保存ICC合成分量与显示颜色，避免混合时从已截断的sRGB反推颜色
// 入参: values PDF源分量, intent 渲染意图
// 返回: Paint 源空间与显示颜色, error 颜色变换错误
func (s *iccColorSpace) paint(values []float64, intent Name) (Paint, error) {
	if s.alternate != nil {
		if len(values) != s.components() {
			return Paint{}, fmt.Errorf("invalid ICC alternate input count")
		}
		var input [4]float64
		copy(input[:], values)
		return s.alternatePaint(input, intent)
	}
	if len(values) != s.components() || !finiteFloats(values) {
		return Paint{}, fmt.Errorf("invalid ICC color input")
	}
	model := map[int]Name{1: "DeviceGray", 3: "DeviceRGB", 4: "DeviceCMYK"}[s.components()]
	paint := Paint{SourceSpace: "ICCBased", Space: &ColorSpace{Model: model, profile: s}}
	paint.Values = s.normalize(values)
	var err error
	paint.RGB, err = paint.Space.SRGB(paint.Values[:s.components()], intent)
	return paint, err
}

// color 将ICC合成分量转换为sRGB
// 入参: values 单位分量, intent 渲染意图
// 返回: [3]float64 sRGB分量, error 不支持的变换
func (s *iccColorSpace) color(values []float64, intent Name) ([3]float64, error) {
	if s.alternate != nil {
		var input [4]float64
		copy(input[:], values)
		return s.alternateColor(input, intent)
	}
	xyz, err := s.xyz(values, intent)
	if err != nil {
		return [3]float64{}, err
	}
	m := iccD50ToLinearSRGB
	lr := m[0]*xyz[0] + m[1]*xyz[1] + m[2]*xyz[2]
	lg := m[3]*xyz[0] + m[4]*xyz[1] + m[5]*xyz[2]
	lb := m[6]*xyz[0] + m[7]*xyz[1] + m[8]*xyz[2]
	if !finiteFloat(lr) || !finiteFloat(lg) || !finiteFloat(lb) {
		return [3]float64{}, fmt.Errorf("nonfinite ICC RGB value")
	}
	table := srgbHighPrecTable()
	return [3]float64{
		srgbEncodeLinear(table, lr),
		srgbEncodeLinear(table, lg),
		srgbEncodeLinear(table, lb),
	}, nil
}

// cachedRGBFastLUT 按意图懒缓存并返回3通道矩阵曲线ICC的预乘单矩阵快速变换器
// 入参: intent PDF渲染意图
// 返回: *iccRGBFastLUT 快速变换器, bool 是否可用
func (s *iccColorSpace) cachedRGBFastLUT(intent Name) (*iccRGBFastLUT, bool) {
	if s == nil || s.rgb == nil || s.lut != nil || s.alternate != nil || s.ranges != nil {
		return nil, false
	}
	slot, ok := iccIntentSlot(intent)
	if !ok {
		return nil, false
	}
	if s.fast == nil {
		return s.rgbFastLUT(intent)
	}
	s.fast.mu.RLock()
	if s.fast.rgbDone[slot] {
		lut := s.fast.rgb[slot]
		s.fast.mu.RUnlock()
		return lut, lut != nil
	}
	s.fast.mu.RUnlock()
	lut, valid := s.rgbFastLUT(intent)
	s.fast.mu.Lock()
	if !s.fast.rgbDone[slot] {
		if valid {
			s.fast.rgb[slot] = lut
		}
		s.fast.rgbDone[slot] = true
	}
	res := s.fast.rgb[slot]
	s.fast.mu.Unlock()
	return res, res != nil
}

// rgbFastLUT 为3通道矩阵曲线型ICC构建单矩阵预乘快速变换器，消除每像素双重3x3矩阵乘与条件分支
// 入参: intent PDF渲染意图
// 返回: *iccRGBFastLUT 快速变换器, bool 是否满足矩阵曲线直通条件
func (s *iccColorSpace) rgbFastLUT(intent Name) (*iccRGBFastLUT, bool) {
	if s == nil || s.rgb == nil || s.lut != nil || s.alternate != nil || s.ranges != nil {
		return nil, false
	}
	for _, proc := range s.toFloat {
		if proc != nil {
			return nil, false
		}
	}
	legacy := intent
	useAbs := false
	if legacy == "AbsoluteColorimetric" {
		legacy = "RelativeColorimetric"
		useAbs = true
		for _, scale := range s.absoluteScale {
			if scale == 0 || !finiteFloat(scale) {
				return nil, false
			}
		}
	}
	if _, err := iccIntentIndex(legacy); err != nil {
		return nil, false
	}
	for _, v := range s.rgb.matrix.offset {
		if !finiteFloat(v) {
			return nil, false
		}
	}
	for _, v := range s.rgb.matrix.matrix {
		if !finiteFloat(v) {
			return nil, false
		}
	}
	col := s.rgb.matrix.matrix
	rowMat := [9]float64{
		col[0], col[3], col[6],
		col[1], col[4], col[7],
		col[2], col[5], col[8],
	}
	off := s.rgb.matrix.offset
	if useAbs {
		for r := range 3 {
			sc := s.absoluteScale[r]
			rowMat[3*r] *= sc
			rowMat[3*r+1] *= sc
			rowMat[3*r+2] *= sc
			off[r] *= sc
		}
	}
	combined := mulMat3(iccD50ToLinearSRGB, rowMat)
	combinedOff := [3]float64{
		iccD50ToLinearSRGB[0]*off[0] + iccD50ToLinearSRGB[1]*off[1] + iccD50ToLinearSRGB[2]*off[2],
		iccD50ToLinearSRGB[3]*off[0] + iccD50ToLinearSRGB[4]*off[1] + iccD50ToLinearSRGB[5]*off[2],
		iccD50ToLinearSRGB[6]*off[0] + iccD50ToLinearSRGB[7]*off[1] + iccD50ToLinearSRGB[8]*off[2],
	}
	if !finiteFloats(combined[:]) || !finiteFloats(combinedOff[:]) {
		return nil, false
	}
	f := &iccRGBFastLUT{
		curves: s.rgb.curves,
		offset: combinedOff,
		mat:    combined,
		enc:    srgbHighPrecTable(),
	}
	for i := 0; i < 256; i++ {
		v := inv255FloatLUT[i]
		vr := s.rgb.curves[0].evaluate(v)
		vg := s.rgb.curves[1].evaluate(v)
		vb := s.rgb.curves[2].evaluate(v)
		if !finiteFloat(vr) || !finiteFloat(vg) || !finiteFloat(vb) {
			return nil, false
		}
		f.rLin[i], f.gLin[i], f.bLin[i] = vr, vg, vb
		f.rCol[i] = [4]float64{combinedOff[0] + combined[0]*vr, combinedOff[1] + combined[3]*vr, combinedOff[2] + combined[6]*vr, 0}
		f.gCol[i] = [4]float64{combined[1] * vg, combined[4] * vg, combined[7] * vg, 0}
		f.bCol[i] = [4]float64{combined[2] * vb, combined[5] * vb, combined[8] * vb, 0}
	}
	f.analyzeDecoupling()
	return f, true
}

// withLinearDecode 结合图像自定义线性Decode数组与通道上下限派生新的3通道快速矩阵查找表
// 入参: ranges 各通道Decode起止值, limits 各通道合法上下限
// 返回: *iccRGBFastLUT 融合Decode后的快速查找表, bool 是否构造成功
func (f *iccRGBFastLUT) withLinearDecode(ranges, limits []float64) (*iccRGBFastLUT, bool) {
	if f == nil || len(ranges) < 6 || len(limits) < 6 {
		return nil, false
	}
	out := &iccRGBFastLUT{
		curves: f.curves,
		offset: f.offset,
		mat:    f.mat,
		enc:    f.enc,
	}
	m, o := f.mat, f.offset
	for i := range 256 {
		x := inv255FloatLUT[i]
		dr := max(limits[0], min(limits[1], functionValue(x, ranges[0], ranges[1])))
		dg := max(limits[2], min(limits[3], functionValue(x, ranges[2], ranges[3])))
		db := max(limits[4], min(limits[5], functionValue(x, ranges[4], ranges[5])))
		vr := f.curves[0].evaluate(dr)
		vg := f.curves[1].evaluate(dg)
		vb := f.curves[2].evaluate(db)
		if !finiteFloat(vr) || !finiteFloat(vg) || !finiteFloat(vb) {
			return nil, false
		}
		out.rLin[i], out.gLin[i], out.bLin[i] = vr, vg, vb
		out.rCol[i] = [4]float64{o[0] + m[0]*vr, o[1] + m[3]*vr, o[2] + m[6]*vr, 0}
		out.gCol[i] = [4]float64{m[1] * vg, m[4] * vg, m[7] * vg, 0}
		out.bCol[i] = [4]float64{m[2] * vb, m[5] * vb, m[8] * vb, 0}
	}
	out.analyzeDecoupling()
	return out, true
}

// analyzeDecoupling 在构造期同步生成float32预乘矩阵列并以O(256)区间极值夹逼严格证明全256^3空间通道解耦与8位sRGB恒等性
func (f *iccRGBFastLUT) analyzeDecoupling() {
	for i := range 256 {
		f.rColF32[i] = [4]float32{float32(f.rCol[i][0]), float32(f.rCol[i][1]), float32(f.rCol[i][2]), 1}
		f.gColF32[i] = [4]float32{float32(f.gCol[i][0]), float32(f.gCol[i][1]), float32(f.gCol[i][2]), 0}
		f.bColF32[i] = [4]float32{float32(f.bCol[i][0]), float32(f.bCol[i][1]), float32(f.bCol[i][2]), 0}
	}
	gMin0, gMax0 := f.gCol[0][0], f.gCol[0][0]
	bMin0, bMax0 := f.bCol[0][0], f.bCol[0][0]
	rMin1, rMax1 := f.rCol[0][1], f.rCol[0][1]
	bMin1, bMax1 := f.bCol[0][1], f.bCol[0][1]
	rMin2, rMax2 := f.rCol[0][2], f.rCol[0][2]
	gMin2, gMax2 := f.gCol[0][2], f.gCol[0][2]
	for i := 1; i < 256; i++ {
		if v := f.gCol[i][0]; v < gMin0 {
			gMin0 = v
		} else if v > gMax0 {
			gMax0 = v
		}
		if v := f.bCol[i][0]; v < bMin0 {
			bMin0 = v
		} else if v > bMax0 {
			bMax0 = v
		}
		if v := f.rCol[i][1]; v < rMin1 {
			rMin1 = v
		} else if v > rMax1 {
			rMax1 = v
		}
		if v := f.bCol[i][1]; v < bMin1 {
			bMin1 = v
		} else if v > bMax1 {
			bMax1 = v
		}
		if v := f.rCol[i][2]; v < rMin2 {
			rMin2 = v
		} else if v > rMax2 {
			rMax2 = v
		}
		if v := f.gCol[i][2]; v < gMin2 {
			gMin2 = v
		} else if v > gMax2 {
			gMax2 = v
		}
	}
	enc := f.enc
	d0, d1, d2 := true, true, true
	for i := range 256 {
		if d0 {
			lo := srgbEncodeLinear8(enc, (f.rCol[i][0]+gMin0)+bMin0)
			hi := srgbEncodeLinear8(enc, (f.rCol[i][0]+gMax0)+bMax0)
			if lo != hi {
				d0 = false
			} else {
				f.lut1D[0][i] = lo
			}
		}
		if d1 {
			lo := srgbEncodeLinear8(enc, (rMin1+f.gCol[i][1])+bMin1)
			hi := srgbEncodeLinear8(enc, (rMax1+f.gCol[i][1])+bMax1)
			if lo != hi {
				d1 = false
			} else {
				f.lut1D[1][i] = lo
			}
		}
		if d2 {
			lo := srgbEncodeLinear8(enc, (rMin2+gMin2)+f.bCol[i][2])
			hi := srgbEncodeLinear8(enc, (rMax2+gMax2)+f.bCol[i][2])
			if lo != hi {
				d2 = false
			} else {
				f.lut1D[2][i] = lo
			}
		}
	}
	f.decoupled = [3]bool{d0, d1, d2}
	f.allDecoupled = d0 && d1 && d2
	if f.allDecoupled {
		id := true
		for i := range 256 {
			b := byte(i)
			if f.lut1D[0][i] != b || f.lut1D[1][i] != b || f.lut1D[2][i] != b {
				id = false
				break
			}
		}
		f.identitySRGB = id
	}
}

// evalRGBFloat 使用预乘矩阵与高精度查找表将单位浮点RGB转换为单位sRGB
// 入参: r 红分量, g 绿分量, b 蓝分量
// 返回: float64 sRGB红, float64 sRGB绿, float64 sRGB蓝
func (f *iccRGBFastLUT) evalRGBFloat(r, g, b float64) (float64, float64, float64) {
	vr := f.curves[0].evaluate(r)
	vg := f.curves[1].evaluate(g)
	vb := f.curves[2].evaluate(b)
	m := f.mat
	o := f.offset
	return srgbEncodeLinear(f.enc, o[0]+m[0]*vr+m[1]*vg+m[2]*vb),
		srgbEncodeLinear(f.enc, o[1]+m[3]*vr+m[4]*vg+m[5]*vb),
		srgbEncodeLinear(f.enc, o[2]+m[6]*vr+m[7]*vg+m[8]*vb)
}

// evalRGB8 将单个8位RGB像素按预乘矩阵列快速路径转换为16位sRGB
// 入参: r 红色分量, g 绿色分量, b 蓝色分量
// 返回: uint16 红16位, uint16 绿16位, uint16 蓝16位
func (f *iccRGBFastLUT) evalRGB8(r, g, b uint8) (uint16, uint16, uint16) {
	rc, gc, bc := &f.rCol[r], &f.gCol[g], &f.bCol[b]
	sr := srgbEncodeLinear(f.enc, rc[0]+gc[0]+bc[0])
	sg := srgbEncodeLinear(f.enc, rc[1]+gc[1]+bc[1])
	sb := srgbEncodeLinear(f.enc, rc[2]+gc[2]+bc[2])
	return uint16(math.Round(sr * 65535)), uint16(math.Round(sg * 65535)), uint16(math.Round(sb * 65535))
}

// evalRGB8To8 将单个8位RGB像素按恒等、解耦1D或预乘矩阵列路径直接转换为8位sRGB
// 入参: r 红色分量, g 绿色分量, b 蓝色分量
// 返回: uint8 红8位, uint8 绿8位, uint8 蓝8位
func (f *iccRGBFastLUT) evalRGB8To8(r, g, b uint8) (uint8, uint8, uint8) {
	if f.identitySRGB {
		return r, g, b
	}
	if f.allDecoupled {
		return f.lut1D[0][r], f.lut1D[1][g], f.lut1D[2][b]
	}
	rc, gc, bc := &f.rCol[r], &f.gCol[g], &f.bCol[b]
	enc := f.enc
	var dr, dg, db uint8
	if f.decoupled[0] {
		dr = f.lut1D[0][r]
	} else {
		dr = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
	}
	if f.decoupled[1] {
		dg = f.lut1D[1][g]
	} else {
		dg = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
	}
	if f.decoupled[2] {
		db = f.lut1D[2][b]
	} else {
		db = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
	}
	return dr, dg, db
}

// convertRowRGB8 批量将一行连续8位RGB字节转换为8位sRGB字节
// 入参: dst 目标RGB行, src 源RGB行
func (f *iccRGBFastLUT) convertRowRGB8(dst, src []byte) {
	f.convertRowRGB8XOR(dst, src, len(src)/3, 0)
}

// convertRowRGB8XOR 批量将一行连续8位RGB字节经可选反相掩码转换为8位sRGB字节
// 入参: dst 目标RGB行, src 源RGB行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccRGBFastLUT) convertRowRGB8XOR(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	n := w * 3
	dst = dst[:n]
	src = src[:n]
	if f.identitySRGB {
		if srcXOR == 0 {
			copy(dst, src)
			return
		}
		i := 0
		xor64 := uint64(srcXOR) * 0x0101010101010101
		for ; i+8 <= n; i += 8 {
			binary.LittleEndian.PutUint64(dst[i:], binary.LittleEndian.Uint64(src[i:])^xor64)
		}
		for ; i < n; i++ {
			dst[i] = src[i] ^ srcXOR
		}
		return
	}
	if f.allDecoupled {
		l0, l1, l2 := &f.lut1D[0], &f.lut1D[1], &f.lut1D[2]
		if srcXOR == 0 {
			for i := 0; i < n; i += 3 {
				dst[i] = l0[src[i]]
				dst[i+1] = l1[src[i+1]]
				dst[i+2] = l2[src[i+2]]
			}
			return
		}
		for i := 0; i < n; i += 3 {
			dst[i] = l0[src[i]^srcXOR]
			dst[i+1] = l1[src[i+1]^srcXOR]
			dst[i+2] = l2[src[i+2]^srcXOR]
		}
		return
	}
	rCol, gCol, bCol, enc := &f.rCol, &f.gCol, &f.bCol, f.enc
	if !cpuHasICCSIMD && (f.decoupled[0] || f.decoupled[1] || f.decoupled[2]) {
		d0, d1, d2 := f.decoupled[0], f.decoupled[1], f.decoupled[2]
		l0, l1, l2 := &f.lut1D[0], &f.lut1D[1], &f.lut1D[2]
		for i := 0; i < n; i += 3 {
			sr, sg, sb := src[i]^srcXOR, src[i+1]^srcXOR, src[i+2]^srcXOR
			rc, gc, bc := &rCol[sr], &gCol[sg], &bCol[sb]
			if d0 {
				dst[i] = l0[sr]
			} else {
				dst[i] = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
			}
			if d1 {
				dst[i+1] = l1[sg]
			} else {
				dst[i+1] = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
			}
			if d2 {
				dst[i+2] = l2[sb]
			} else {
				dst[i+2] = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
			}
		}
		return
	}
	iccMatrixRowRGB8(&dst[0], &src[0], w, f, uint64(srcXOR))
}

// convertRowNRGBA8 批量将一行8位NRGBA像素转换为不透明8位sRGB NRGBA行
// 入参: dst 目标4字节NRGBA行, src 源4字节NRGBA行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccRGBFastLUT) convertRowNRGBA8(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	n := w * 4
	dst = dst[:n]
	src = src[:n]
	if f.identitySRGB {
		const alphaMask64 = uint64(0xFF000000FF000000)
		const alphaMask32 = uint32(0xFF000000)
		if srcXOR == 0 {
			i := 0
			for ; i+8 <= n; i += 8 {
				binary.LittleEndian.PutUint64(dst[i:], binary.LittleEndian.Uint64(src[i:])|alphaMask64)
			}
			for ; i < n; i += 4 {
				binary.LittleEndian.PutUint32(dst[i:], binary.LittleEndian.Uint32(src[i:])|alphaMask32)
			}
			return
		}
		xor32 := uint32(srcXOR) | uint32(srcXOR)<<8 | uint32(srcXOR)<<16
		xor64 := uint64(xor32) | uint64(xor32)<<32
		i := 0
		for ; i+8 <= n; i += 8 {
			binary.LittleEndian.PutUint64(dst[i:], (binary.LittleEndian.Uint64(src[i:])^xor64)|alphaMask64)
		}
		for ; i < n; i += 4 {
			binary.LittleEndian.PutUint32(dst[i:], (binary.LittleEndian.Uint32(src[i:])^xor32)|alphaMask32)
		}
		return
	}
	if f.allDecoupled {
		l0, l1, l2 := &f.lut1D[0], &f.lut1D[1], &f.lut1D[2]
		if srcXOR == 0 {
			for i := 0; i < n; i += 4 {
				dst[i] = l0[src[i]]
				dst[i+1] = l1[src[i+1]]
				dst[i+2] = l2[src[i+2]]
				dst[i+3] = 255
			}
			return
		}
		for i := 0; i < n; i += 4 {
			dst[i] = l0[src[i]^srcXOR]
			dst[i+1] = l1[src[i+1]^srcXOR]
			dst[i+2] = l2[src[i+2]^srcXOR]
			dst[i+3] = 255
		}
		return
	}
	rCol, gCol, bCol, enc := &f.rCol, &f.gCol, &f.bCol, f.enc
	if !cpuHasICCSIMD && (f.decoupled[0] || f.decoupled[1] || f.decoupled[2]) {
		d0, d1, d2 := f.decoupled[0], f.decoupled[1], f.decoupled[2]
		l0, l1, l2 := &f.lut1D[0], &f.lut1D[1], &f.lut1D[2]
		for i := 0; i < n; i += 4 {
			sr, sg, sb := src[i]^srcXOR, src[i+1]^srcXOR, src[i+2]^srcXOR
			rc, gc, bc := &rCol[sr], &gCol[sg], &bCol[sb]
			if d0 {
				dst[i] = l0[sr]
			} else {
				dst[i] = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
			}
			if d1 {
				dst[i+1] = l1[sg]
			} else {
				dst[i+1] = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
			}
			if d2 {
				dst[i+2] = l2[sb]
			} else {
				dst[i+2] = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
			}
			dst[i+3] = 255
		}
		return
	}
	iccMatrixRowNRGBA8(&dst[0], &src[0], w, f, uint64(srcXOR))
}

// convertRowNRGBAToRGB8 批量将一行8位NRGBA像素转换为连续8位sRGB RGB行
// 入参: dst 目标3字节RGB行, src 源4字节NRGBA行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccRGBFastLUT) convertRowNRGBAToRGB8(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*3]
	src = src[:w*4]
	if f.identitySRGB {
		if srcXOR == 0 {
			for si, di := 0, 0; si < len(src); si, di = si+4, di+3 {
				dst[di], dst[di+1], dst[di+2] = src[si], src[si+1], src[si+2]
			}
			return
		}
		for si, di := 0, 0; si < len(src); si, di = si+4, di+3 {
			dst[di], dst[di+1], dst[di+2] = src[si]^srcXOR, src[si+1]^srcXOR, src[si+2]^srcXOR
		}
		return
	}
	if f.allDecoupled {
		l0, l1, l2 := &f.lut1D[0], &f.lut1D[1], &f.lut1D[2]
		if srcXOR == 0 {
			for si, di := 0, 0; si < len(src); si, di = si+4, di+3 {
				dst[di], dst[di+1], dst[di+2] = l0[src[si]], l1[src[si+1]], l2[src[si+2]]
			}
			return
		}
		for si, di := 0, 0; si < len(src); si, di = si+4, di+3 {
			dst[di], dst[di+1], dst[di+2] = l0[src[si]^srcXOR], l1[src[si+1]^srcXOR], l2[src[si+2]^srcXOR]
		}
		return
	}
	rCol, gCol, bCol, enc := &f.rCol, &f.gCol, &f.bCol, f.enc
	if !cpuHasICCSIMD && (f.decoupled[0] || f.decoupled[1] || f.decoupled[2]) {
		d0, d1, d2 := f.decoupled[0], f.decoupled[1], f.decoupled[2]
		l0, l1, l2 := &f.lut1D[0], &f.lut1D[1], &f.lut1D[2]
		for si, di := 0, 0; si < len(src); si, di = si+4, di+3 {
			sr, sg, sb := src[si]^srcXOR, src[si+1]^srcXOR, src[si+2]^srcXOR
			rc, gc, bc := &rCol[sr], &gCol[sg], &bCol[sb]
			if d0 {
				dst[di] = l0[sr]
			} else {
				dst[di] = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
			}
			if d1 {
				dst[di+1] = l1[sg]
			} else {
				dst[di+1] = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
			}
			if d2 {
				dst[di+2] = l2[sb]
			} else {
				dst[di+2] = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
			}
		}
		return
	}
	iccMatrixRowNRGBAToRGB8(&dst[0], &src[0], w, f, uint64(srcXOR))
}

// convertRowRGBToNRGBA8 批量将一行连续8位RGB像素转换为不透明8位sRGB NRGBA行
// 入参: dst 目标4字节NRGBA行, src 源3字节RGB行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccRGBFastLUT) convertRowRGBToNRGBA8(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*4]
	src = src[:w*3]
	if f.identitySRGB {
		if srcXOR == 0 {
			for si, di := 0, 0; si < len(src); si, di = si+3, di+4 {
				dst[di], dst[di+1], dst[di+2], dst[di+3] = src[si], src[si+1], src[si+2], 255
			}
			return
		}
		for si, di := 0, 0; si < len(src); si, di = si+3, di+4 {
			dst[di], dst[di+1], dst[di+2], dst[di+3] = src[si]^srcXOR, src[si+1]^srcXOR, src[si+2]^srcXOR, 255
		}
		return
	}
	if f.allDecoupled {
		l0, l1, l2 := &f.lut1D[0], &f.lut1D[1], &f.lut1D[2]
		if srcXOR == 0 {
			for si, di := 0, 0; si < len(src); si, di = si+3, di+4 {
				dst[di], dst[di+1], dst[di+2], dst[di+3] = l0[src[si]], l1[src[si+1]], l2[src[si+2]], 255
			}
			return
		}
		for si, di := 0, 0; si < len(src); si, di = si+3, di+4 {
			dst[di], dst[di+1], dst[di+2], dst[di+3] = l0[src[si]^srcXOR], l1[src[si+1]^srcXOR], l2[src[si+2]^srcXOR], 255
		}
		return
	}
	rCol, gCol, bCol, enc := &f.rCol, &f.gCol, &f.bCol, f.enc
	if !cpuHasICCSIMD && (f.decoupled[0] || f.decoupled[1] || f.decoupled[2]) {
		d0, d1, d2 := f.decoupled[0], f.decoupled[1], f.decoupled[2]
		l0, l1, l2 := &f.lut1D[0], &f.lut1D[1], &f.lut1D[2]
		for si, di := 0, 0; si < len(src); si, di = si+3, di+4 {
			sr, sg, sb := src[si]^srcXOR, src[si+1]^srcXOR, src[si+2]^srcXOR
			rc, gc, bc := &rCol[sr], &gCol[sg], &bCol[sb]
			if d0 {
				dst[di] = l0[sr]
			} else {
				dst[di] = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
			}
			if d1 {
				dst[di+1] = l1[sg]
			} else {
				dst[di+1] = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
			}
			if d2 {
				dst[di+2] = l2[sb]
			} else {
				dst[di+2] = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
			}
			dst[di+3] = 255
		}
		return
	}
	iccMatrixRowRGBToNRGBA8(&dst[0], &src[0], w, f, uint64(srcXOR))
}

// convertRowYCbCrToNRGBA8 批量将一行YCbCr样本转换为不透明8位sRGB NRGBA行，先以SIMD转NRGBA8再原地走ICC汇编内核
// 入参: dst 目标4字节NRGBA行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, w 像素宽度, shiftX 色度水平右移位数, srcXOR 源分量反相掩码
func (f *iccRGBFastLUT) convertRowYCbCrToNRGBA8(dst, yRow, cbRow, crRow []byte, w int, shiftX uint, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*4]
	yRow = yRow[:w]
	if shiftX <= 10 {
		const chunkPixels = 1024
		for x := 0; x < w; x += chunkPixels {
			n := min(chunkPixels, w-x)
			subDst := dst[x*4 : (x+n)*4]
			cOff := x >> shiftX
			ycbcrRowToNRGBA8(subDst, yRow[x:x+n], cbRow[cOff:], crRow[cOff:], n, shiftX)
			if !f.identitySRGB || srcXOR != 0 {
				f.convertRowNRGBA8(subDst, subDst, n, srcXOR)
			}
		}
		return
	}
	ycbcrRowToNRGBA8(dst, yRow, cbRow, crRow, w, shiftX)
	if !f.identitySRGB || srcXOR != 0 {
		f.convertRowNRGBA8(dst, dst, w, srcXOR)
	}
}

// convertRowYCbCrToRGB8 批量将一行YCbCr样本转换为连续8位sRGB RGB行，借栈上4KiB块缓冲零分配衔接SIMD与ICC汇编内核
// 入参: dst 目标3字节RGB行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, w 像素宽度, shiftX 色度水平右移位数, srcXOR 源分量反相掩码
func (f *iccRGBFastLUT) convertRowYCbCrToRGB8(dst, yRow, cbRow, crRow []byte, w int, shiftX uint, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*3]
	yRow = yRow[:w]
	if shiftX <= 10 {
		const chunkPixels = 1024
		var tmp [chunkPixels * 4]byte
		for x := 0; x < w; x += chunkPixels {
			n := min(chunkPixels, w-x)
			cOff := x >> shiftX
			subTmp := tmp[:n*4]
			ycbcrRowToNRGBA8(subTmp, yRow[x:x+n], cbRow[cOff:], crRow[cOff:], n, shiftX)
			f.convertRowNRGBAToRGB8(dst[x*3:(x+n)*3], subTmp, n, srcXOR)
		}
		return
	}
	for x := range w {
		ci := x >> shiftX
		sr, sg, sb := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
		r, g, b := f.evalRGB8To8(sr^srcXOR, sg^srcXOR, sb^srcXOR)
		di := x * 3
		dst[di], dst[di+1], dst[di+2] = r, g, b
	}
}

// cachedGrayFastLUT 按意图懒缓存并返回1通道灰度ICC的256项8位sRGB查表
// 入参: intent PDF渲染意图
// 返回: *[256][3]uint8 8位sRGB查找表, bool 是否可用
func (s *iccColorSpace) cachedGrayFastLUT(intent Name) (*[256][3]uint8, bool) {
	if s == nil || s.components() != 1 || s.alternate != nil || s.ranges != nil || s.lab {
		return nil, false
	}
	slot, ok := iccIntentSlot(intent)
	if !ok {
		return nil, false
	}
	if s.fast != nil {
		s.fast.mu.RLock()
		if s.fast.grayDone[slot] {
			lut := s.fast.gray[slot]
			s.fast.mu.RUnlock()
			return lut, lut != nil
		}
		s.fast.mu.RUnlock()
	}
	var built [256][3]uint8
	var val [1]float64
	normIntent := normalizeRenderingIntent(intent)
	for i := range 256 {
		val[0] = inv255FloatLUT[i]
		rgb, err := s.color(val[:], normIntent)
		if err != nil {
			if s.fast != nil {
				s.fast.mu.Lock()
				s.fast.grayDone[slot] = true
				s.fast.mu.Unlock()
			}
			return nil, false
		}
		built[i] = [3]uint8{
			uint8(rgb[0]*255.0 + 0.5),
			uint8(rgb[1]*255.0 + 0.5),
			uint8(rgb[2]*255.0 + 0.5),
		}
	}
	if s.fast == nil {
		return &built, true
	}
	s.fast.mu.Lock()
	if !s.fast.grayDone[slot] {
		s.fast.gray[slot] = &built
		s.fast.grayDone[slot] = true
	}
	res := s.fast.gray[slot]
	s.fast.mu.Unlock()
	return res, res != nil
}

// evalRGB16 将单个16位RGB像素按预乘单矩阵快速路径转换为16位sRGB
// 入参: r 16位红分量, g 16位绿分量, b 16位蓝分量
// 返回: uint16 红16位, uint16 绿16位, uint16 蓝16位
func (f *iccRGBFastLUT) evalRGB16(r, g, b uint16) (uint16, uint16, uint16) {
	vr := f.curves[0].evaluate(float64(r) / 65535)
	vg := f.curves[1].evaluate(float64(g) / 65535)
	vb := f.curves[2].evaluate(float64(b) / 65535)
	m := f.mat
	o := f.offset
	sr := srgbEncodeLinear(f.enc, o[0]+m[0]*vr+m[1]*vg+m[2]*vb)
	sg := srgbEncodeLinear(f.enc, o[1]+m[3]*vr+m[4]*vg+m[5]*vb)
	sb := srgbEncodeLinear(f.enc, o[2]+m[6]*vr+m[7]*vg+m[8]*vb)
	return uint16(math.Round(sr * 65535)), uint16(math.Round(sg * 65535)), uint16(math.Round(sb * 65535))
}

// cachedLUTFast 按意图懒缓存并返回3D/4D紧凑层级线性快速变换器
// 入参: intent PDF渲染意图
// 返回: *iccLUTFast 快速查找表, bool 是否可用
func (s *iccColorSpace) cachedLUTFast(intent Name) (*iccLUTFast, bool) {
	if s == nil || s.lut == nil || s.alternate != nil || s.ranges != nil || s.lab {
		return nil, false
	}
	slot, ok := iccIntentSlot(intent)
	if !ok {
		return nil, false
	}
	if s.fast == nil {
		return s.buildLUTFast(intent)
	}
	s.fast.mu.RLock()
	if s.fast.lutDone[slot] {
		lut := s.fast.lut[slot]
		s.fast.mu.RUnlock()
		return lut, lut != nil
	}
	s.fast.mu.RUnlock()
	built, valid := s.buildLUTFast(intent)
	s.fast.mu.Lock()
	if !s.fast.lutDone[slot] {
		if valid {
			s.fast.lut[slot] = built
		}
		s.fast.lutDone[slot] = true
	}
	res := s.fast.lut[slot]
	s.fast.mu.Unlock()
	return res, res != nil
}

// buildLUTFast 为3通道或4通道CLUT构建紧凑float32层级线性快速查表器
// 入参: intent PDF渲染意图
// 返回: *iccLUTFast 快速查表器, bool 是否满足构建条件
func (s *iccColorSpace) buildLUTFast(intent Name) (*iccLUTFast, bool) {
	if s == nil || s.lut == nil || s.alternate != nil || s.ranges != nil || s.lab {
		return nil, false
	}
	for _, proc := range s.toFloat {
		if proc != nil {
			return nil, false
		}
	}
	legacy := intent
	useAbs := false
	if legacy == "AbsoluteColorimetric" {
		legacy = "RelativeColorimetric"
		useAbs = true
		for _, scale := range s.absoluteScale {
			if scale == 0 || !finiteFloat(scale) {
				return nil, false
			}
		}
	}
	idx, err := iccIntentIndex(legacy)
	if err != nil {
		return nil, false
	}
	lut := s.lut.toPCS[idx]
	if lut == nil {
		lut = s.lut.toPCS[0]
	}
	if lut == nil {
		return nil, false
	}
	d50Mat := iccD50ToLinearSRGB
	if useAbs {
		for c := range 3 {
			sc := s.absoluteScale[c]
			d50Mat[c] *= sc
			d50Mat[3+c] *= sc
			d50Mat[6+c] *= sc
		}
	}
	f := &iccLUTFast{
		pcsXYZ:    s.lut.pcs == "XYZ ",
		labScale:  1.0,
		d50ToSRGB: d50Mat,
		enc:       srgbHighPrecTable(),
	}
	initSIMDParams := func() {
		m := f.d50ToSRGB
		c00, c01, c02 := float32(m[0]*0.9642), float32(m[3]*0.9642), float32(m[6]*0.9642)
		c10, c11, c12 := float32(m[1]), float32(m[4]), float32(m[7])
		c20, c21, c22 := float32(m[2]*0.8249), float32(m[5]*0.8249), float32(m[8]*0.8249)
		f.labXYZToSRGBF32 = [24]float32{
			c00, c01, c02, 0, c00, c01, c02, 0,
			c10, c11, c12, 0, c10, c11, c12, 0,
			c20, c21, c22, 0, c20, c21, c22, 0,
		}
		const xyzScale = 65535.0 / 32768.0
		x00, x01, x02 := float32(m[0]*xyzScale), float32(m[3]*xyzScale), float32(m[6]*xyzScale)
		x10, x11, x12 := float32(m[1]*xyzScale), float32(m[4]*xyzScale), float32(m[7]*xyzScale)
		x20, x21, x22 := float32(m[2]*xyzScale), float32(m[5]*xyzScale), float32(m[8]*xyzScale)
		f.xyzScaleToSRGBF32 = [24]float32{
			x00, x01, x02, 0, x00, x01, x02, 0,
			x10, x11, x12, 0, x10, x11, x12, 0,
			x20, x21, x22, 0, x20, x21, x22, 0,
		}
		ls := f.labScale
		p0, p1, p2 := float32(1.0/ls), float32(100.0*ls/116.0), float32(16.0/116.0)
		q0, q2 := float32(255.0*ls/500.0), float32(-255.0*ls/200.0)
		o0, o2 := float32(-128.0/500.0), float32(128.0/200.0)
		f.labParamsF32 = [24]float32{
			p0, p1, p2, 0, p0, p1, p2, 0,
			q0, 0, q2, 0, q0, 0, q2, 0,
			o0, 0, o2, 0, o0, 0, o2, 0,
		}
	}
	if lut.pipeline != nil {
		p := lut.pipeline
		if p.reverse || (p.input != 3 && p.input != 4) || p.output != 3 || len(p.values) == 0 || len(p.grid) != p.input {
			return nil, false
		}
		f.channels = p.input
		f.pipeA = p.a
		f.pipeM = p.m
		f.pipeMatrix = p.matrix
		f.pipeB = p.b
		f.outputIdentity = true
		stride := int32(4)
		for d := p.input - 1; d >= 0; d-- {
			f.grid[d] = p.grid[d]
			f.strides[d] = stride
			stride *= int32(p.grid[d])
		}
		for d := range p.input {
			scale := float64(p.grid[d] - 1)
			limit := p.grid[d] - 2
			for i := range 256 {
				v := inv255FloatLUT[i]
				if d < len(p.a) {
					v = p.a[d].evaluate(v)
				}
				if !(v > 0) {
					v = 0
				} else if v > 1 {
					v = 1
				}
				x := v * scale
				gi := min(int(x), limit)
				f.inIdx[d][i] = int32(gi) * f.strides[d]
				f.inFrac[d][i] = float32(x - float64(gi))
			}
		}
		nPts := len(p.values) / 3
		f.values = make([]float32, nPts*4)
		for i := range nPts {
			f.values[i*4] = float32(p.values[i*3])
			f.values[i*4+1] = float32(p.values[i*3+1])
			f.values[i*4+2] = float32(p.values[i*3+2])
		}
		noPost := len(f.pipeM) == 0 && len(f.pipeMatrix) == 0 && len(f.pipeB) == 0
		f.simpleLab = !f.pcsXYZ && noPost
		f.simpleXYZ = f.pcsXYZ && noPost
		initSIMDParams()
		return f, true
	}
	ch := len(lut.input)
	if (ch != 3 && ch != 4) || len(lut.output) != 3 || lut.grid < 2 {
		return nil, false
	}
	if ch == 3 && lut.matrix != ([9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}) {
		return nil, false
	}
	if lut.precision == 16 {
		f.labScale = 65535.0 / 65280
	}
	f.channels = ch
	f.inputCurves = lut.input
	f.inputIdentity = lut.inputIdentity
	f.outputCurves = lut.output
	f.outputIdentity = lut.outputIdentity
	stride := int32(4)
	for d := ch - 1; d >= 0; d-- {
		f.grid[d] = lut.grid
		f.strides[d] = stride
		stride *= int32(lut.grid)
	}
	scale := float64(lut.grid - 1)
	limit := lut.grid - 2
	for d := range ch {
		for i := range 256 {
			v := inv255FloatLUT[i]
			if !lut.inputIdentity {
				v = iccLookupCurve(lut.input[d], v)
			}
			x := v * scale
			gi := min(int(x), limit)
			f.inIdx[d][i] = int32(gi) * f.strides[d]
			f.inFrac[d][i] = float32(x - float64(gi))
		}
	}
	nPts := len(lut.values) / 3
	f.values = make([]float32, nPts*4)
	for i := range nPts {
		f.values[i*4] = float32(lut.values[i*3])
		f.values[i*4+1] = float32(lut.values[i*3+1])
		f.values[i*4+2] = float32(lut.values[i*3+2])
	}
	f.simpleLab = !f.pcsXYZ && f.outputIdentity
	f.simpleXYZ = f.pcsXYZ && f.outputIdentity
	initSIMDParams()
	return f, true
}

// withLinearDecode 共享只读CLUT网格并结合图像线性Decode数组重算8位轴索引与插值小数表
// 入参: ranges 各通道Decode起止值, limits 各通道合法上下限
// 返回: *iccLUTFast 融合Decode后的快速查找表
func (f *iccLUTFast) withLinearDecode(ranges, limits []float64) *iccLUTFast {
	if f == nil || len(ranges) < f.channels*2 || len(limits) < f.channels*2 {
		return nil
	}
	out := *f
	for d := range f.channels {
		g := f.grid[d]
		if g < 2 {
			return nil
		}
		scale := float64(g - 1)
		limit := g - 2
		r0, r1 := ranges[d*2], ranges[d*2+1]
		l0, l1 := limits[d*2], limits[d*2+1]
		for i := range 256 {
			v := max(l0, min(l1, functionValue(inv255FloatLUT[i], r0, r1)))
			if len(f.pipeA) > 0 {
				if d < len(f.pipeA) {
					v = f.pipeA[d].evaluate(v)
				}
			} else if !f.inputIdentity && d < len(f.inputCurves) {
				v = iccLookupCurve(f.inputCurves[d], v)
			}
			if !(v > 0) {
				v = 0
			} else if v > 1 {
				v = 1
			}
			x := v * scale
			gi := min(int(x), limit)
			out.inIdx[d][i] = int32(gi) * f.strides[d]
			out.inFrac[d][i] = float32(x - float64(gi))
		}
	}
	return &out
}

// finishPCS 将插值所得3通道PCS分量转换为8位sRGB
// 入参: p0 第一PCS分量, p1 第二PCS分量, p2 第三PCS分量
// 返回: uint8 红8位, uint8 绿8位, uint8 蓝8位
func (f *iccLUTFast) finishPCS(p0, p1, p2 float64) (uint8, uint8, uint8) {
	if f.simpleLab {
		l := p0 * 100 * f.labScale
		if l > 100 {
			l = 100
		}
		a := p1*255*f.labScale - 128
		b := p2*255*f.labScale - 128
		fy := (l + 16) * (1.0 / 116.0)
		fx, fz := fy+a*(1.0/500.0), fy-b*(1.0/200.0)
		const cut = 6.0 / 29.0
		const slope = 3 * (6.0 / 29.0) * (6.0 / 29.0)
		const shift = 4.0 / 29.0
		var x, y, z float64
		if fx > cut {
			x = 0.9642 * fx * fx * fx
		} else {
			x = 0.9642 * slope * (fx - shift)
		}
		if fy > cut {
			y = fy * fy * fy
		} else {
			y = slope * (fy - shift)
		}
		if fz > cut {
			z = 0.8249 * fz * fz * fz
		} else {
			z = 0.8249 * slope * (fz - shift)
		}
		m := f.d50ToSRGB
		return srgbEncodeLinear8(f.enc, m[0]*x+m[1]*y+m[2]*z),
			srgbEncodeLinear8(f.enc, m[3]*x+m[4]*y+m[5]*z),
			srgbEncodeLinear8(f.enc, m[6]*x+m[7]*y+m[8]*z)
	}
	if !f.outputIdentity {
		p0 = iccLookupCurve(f.outputCurves[0], p0)
		p1 = iccLookupCurve(f.outputCurves[1], p1)
		p2 = iccLookupCurve(f.outputCurves[2], p2)
	}
	if len(f.pipeM) == 3 {
		p0 = f.pipeM[0].evaluate(p0)
		p1 = f.pipeM[1].evaluate(p1)
		p2 = f.pipeM[2].evaluate(p2)
	}
	if len(f.pipeMatrix) == 12 {
		m := f.pipeMatrix
		n0 := m[0]*p0 + m[1]*p1 + m[2]*p2 + m[9]
		n1 := m[3]*p0 + m[4]*p1 + m[5]*p2 + m[10]
		n2 := m[6]*p0 + m[7]*p1 + m[8]*p2 + m[11]
		p0, p1, p2 = n0, n1, n2
	}
	if len(f.pipeB) == 3 {
		p0 = f.pipeB[0].evaluate(p0)
		p1 = f.pipeB[1].evaluate(p1)
		p2 = f.pipeB[2].evaluate(p2)
	}
	var x, y, z float64
	if f.pcsXYZ {
		const xyzScale = 65535.0 / 32768.0
		x, y, z = p0*xyzScale, p1*xyzScale, p2*xyzScale
	} else {
		l := p0 * 100 * f.labScale
		if l > 100 {
			l = 100
		}
		a := p1*255*f.labScale - 128
		b := p2*255*f.labScale - 128
		fy := (l + 16) / 116
		fx, fz := fy+a/500, fy-b/200
		const cut = 6.0 / 29.0
		const slope = 3 * (6.0 / 29.0) * (6.0 / 29.0)
		const shift = 4.0 / 29.0
		if fx > cut {
			x = 0.9642 * fx * fx * fx
		} else {
			x = 0.9642 * slope * (fx - shift)
		}
		if fy > cut {
			y = fy * fy * fy
		} else {
			y = slope * (fy - shift)
		}
		if fz > cut {
			z = 0.8249 * fz * fz * fz
		} else {
			z = 0.8249 * slope * (fz - shift)
		}
	}
	m := f.d50ToSRGB
	return srgbEncodeLinear8(f.enc, m[0]*x+m[1]*y+m[2]*z),
		srgbEncodeLinear8(f.enc, m[3]*x+m[4]*y+m[5]*z),
		srgbEncodeLinear8(f.enc, m[6]*x+m[7]*y+m[8]*z)
}

// eval3D8 使用4元素对齐float32零分支层级三线性插值将8位3通道像素转为8位sRGB
// 入参: c0, c1, c2 三通道8位样本
// 返回: uint8 红, uint8 绿, uint8 蓝
func (f *iccLUTFast) eval3D8(c0, c1, c2 uint8) (uint8, uint8, uint8) {
	v := f.values
	p := f.inIdx[0][c0] + f.inIdx[1][c1] + f.inIdx[2][c2]
	dx, dy, dz := f.inFrac[0][c0], f.inFrac[1][c1], f.inFrac[2][c2]
	sX, sY := f.strides[0], f.strides[1]
	p1 := p + sY
	p2 := p + sX
	p3 := p2 + sY
	q0 := v[p : p+7 : p+7]
	q1 := v[p1 : p1+7 : p1+7]
	q2 := v[p2 : p2+7 : p2+7]
	q3 := v[p3 : p3+7 : p3+7]
	l00, a00, b00 := q0[0]+dz*(q0[4]-q0[0]), q0[1]+dz*(q0[5]-q0[1]), q0[2]+dz*(q0[6]-q0[2])
	l01, a01, b01 := q1[0]+dz*(q1[4]-q1[0]), q1[1]+dz*(q1[5]-q1[1]), q1[2]+dz*(q1[6]-q1[2])
	l10, a10, b10 := q2[0]+dz*(q2[4]-q2[0]), q2[1]+dz*(q2[5]-q2[1]), q2[2]+dz*(q2[6]-q2[2])
	l11, a11, b11 := q3[0]+dz*(q3[4]-q3[0]), q3[1]+dz*(q3[5]-q3[1]), q3[2]+dz*(q3[6]-q3[2])
	l0, a0, b0 := l00+dy*(l01-l00), a00+dy*(a01-a00), b00+dy*(b01-b00)
	l1, a1, b1 := l10+dy*(l11-l10), a10+dy*(a11-a10), b10+dy*(b11-b10)
	return f.finishPCS(float64(l0+dx*(l1-l0)), float64(a0+dx*(a1-a0)), float64(b0+dx*(b1-b0)))
}

// eval4D8 使用4元素对齐float32层级四线性插值将8位CMYK像素转为8位sRGB，对零小数权重跳过零权顶点保持逐bit等价
// 入参: c, m, y, k 四通道8位样本
// 返回: uint8 红, uint8 绿, uint8 蓝
func (f *iccLUTFast) eval4D8(c, m, y, k uint8) (uint8, uint8, uint8) {
	v := f.values
	p := f.inIdx[0][c] + f.inIdx[1][m] + f.inIdx[2][y] + f.inIdx[3][k]
	dc, dm, dy, dk := f.inFrac[0][c], f.inFrac[1][m], f.inFrac[2][y], f.inFrac[3][k]
	sC, sM, sY := f.strides[0], f.strides[1], f.strides[2]
	p1 := p + sY
	p2 := p + sM
	p3 := p2 + sY
	var l0, a0, b0 float32
	if dk == 0 {
		q000 := v[p : p+3 : p+3]
		q001 := v[p1 : p1+3 : p1+3]
		q010 := v[p2 : p2+3 : p2+3]
		q011 := v[p3 : p3+3 : p3+3]
		l00, a00, b00 := q000[0]+dy*(q001[0]-q000[0]), q000[1]+dy*(q001[1]-q000[1]), q000[2]+dy*(q001[2]-q000[2])
		l01, a01, b01 := q010[0]+dy*(q011[0]-q010[0]), q010[1]+dy*(q011[1]-q010[1]), q010[2]+dy*(q011[2]-q010[2])
		l0, a0, b0 = l00+dm*(l01-l00), a00+dm*(a01-a00), b00+dm*(b01-b00)
		if dc == 0 {
			return f.finishPCS(float64(l0), float64(a0), float64(b0))
		}
		pC := p + sC
		pC1 := pC + sY
		pC2 := pC + sM
		pC3 := pC2 + sY
		q100 := v[pC : pC+3 : pC+3]
		q101 := v[pC1 : pC1+3 : pC1+3]
		q110 := v[pC2 : pC2+3 : pC2+3]
		q111 := v[pC3 : pC3+3 : pC3+3]
		l10, a10, b10 := q100[0]+dy*(q101[0]-q100[0]), q100[1]+dy*(q101[1]-q100[1]), q100[2]+dy*(q101[2]-q100[2])
		l11, a11, b11 := q110[0]+dy*(q111[0]-q110[0]), q110[1]+dy*(q111[1]-q110[1]), q110[2]+dy*(q111[2]-q110[2])
		l1, a1, b1 := l10+dm*(l11-l10), a10+dm*(a11-a10), b10+dm*(b11-b10)
		return f.finishPCS(float64(l0+dc*(l1-l0)), float64(a0+dc*(a1-a0)), float64(b0+dc*(b1-b0)))
	}
	q000 := v[p : p+7 : p+7]
	q001 := v[p1 : p1+7 : p1+7]
	q010 := v[p2 : p2+7 : p2+7]
	q011 := v[p3 : p3+7 : p3+7]
	l000, a000, b000 := q000[0]+dk*(q000[4]-q000[0]), q000[1]+dk*(q000[5]-q000[1]), q000[2]+dk*(q000[6]-q000[2])
	l001, a001, b001 := q001[0]+dk*(q001[4]-q001[0]), q001[1]+dk*(q001[5]-q001[1]), q001[2]+dk*(q001[6]-q001[2])
	l010, a010, b010 := q010[0]+dk*(q010[4]-q010[0]), q010[1]+dk*(q010[5]-q010[1]), q010[2]+dk*(q010[6]-q010[2])
	l011, a011, b011 := q011[0]+dk*(q011[4]-q011[0]), q011[1]+dk*(q011[5]-q011[1]), q011[2]+dk*(q011[6]-q011[2])
	l00, a00, b00 := l000+dy*(l001-l000), a000+dy*(a001-a000), b000+dy*(b001-b000)
	l01, a01, b01 := l010+dy*(l011-l010), a010+dy*(a011-a010), b010+dy*(b011-b010)
	l0, a0, b0 = l00+dm*(l01-l00), a00+dm*(a01-a00), b00+dm*(b01-b00)
	if dc == 0 {
		return f.finishPCS(float64(l0), float64(a0), float64(b0))
	}
	pC := p + sC
	pC1 := pC + sY
	pC2 := pC + sM
	pC3 := pC2 + sY
	q100 := v[pC : pC+7 : pC+7]
	q101 := v[pC1 : pC1+7 : pC1+7]
	q110 := v[pC2 : pC2+7 : pC2+7]
	q111 := v[pC3 : pC3+7 : pC3+7]
	l100, a100, b100 := q100[0]+dk*(q100[4]-q100[0]), q100[1]+dk*(q100[5]-q100[1]), q100[2]+dk*(q100[6]-q100[2])
	l101, a101, b101 := q101[0]+dk*(q101[4]-q101[0]), q101[1]+dk*(q101[5]-q101[1]), q101[2]+dk*(q101[6]-q101[2])
	l110, a110, b110 := q110[0]+dk*(q110[4]-q110[0]), q110[1]+dk*(q110[5]-q110[1]), q110[2]+dk*(q110[6]-q110[2])
	l111, a111, b111 := q111[0]+dk*(q111[4]-q111[0]), q111[1]+dk*(q111[5]-q111[1]), q111[2]+dk*(q111[6]-q111[2])
	l10, a10, b10 := l100+dy*(l101-l100), a100+dy*(a101-a100), b100+dy*(b101-b100)
	l11, a11, b11 := l110+dy*(l111-l110), a110+dy*(a111-a110), b110+dy*(b111-b110)
	l1, a1, b1 := l10+dm*(l11-l10), a10+dm*(a11-a10), b10+dm*(b11-b10)
	return f.finishPCS(float64(l0+dc*(l1-l0)), float64(a0+dc*(a1-a0)), float64(b0+dc*(b1-b0)))
}

// buildAsmParams 在栈上组装CLUT汇编内核所需的只读参数结构体
// 返回: iccLUTAsmParams 汇编参数, int 是否XYZ连接空间
func (f *iccLUTFast) buildAsmParams() (iccLUTAsmParams, int) {
	mat := &f.labXYZToSRGBF32
	isXYZ := 0
	if f.simpleXYZ {
		mat = &f.xyzScaleToSRGBF32
		isXYZ = 1
	}
	return iccLUTAsmParams{
		values: &f.values[0],
		inIdx:  &f.inIdx,
		inFrac: &f.inFrac,
		mat:    mat,
		lab:    &f.labParamsF32,
		s0:     int64(f.strides[0]) * 4,
		s1:     int64(f.strides[1]) * 4,
		s2:     int64(f.strides[2]) * 4,
	}, isXYZ
}

// convertRowCMYKToNRGBA8 批量将一行8位CMYK像素转换为不透明8位NRGBA行，AVX2+FMA平台走矢量内核并复用相邻像素结果
// 入参: dst 目标4字节NRGBA行, src 源4字节CMYK行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccLUTFast) convertRowCMYKToNRGBA8(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*4]
	src = src[:w*4]
	if cpuHasICCSIMD && (f.simpleLab || f.simpleXYZ) && len(f.values) > 0 {
		p, isXYZ := f.buildAsmParams()
		iccLUT4DRowCMYK(&dst[0], &src[0], w, &p, uint64(srcXOR), 4, isXYZ)
		return
	}
	c0, m0, y0, k0 := src[0]^srcXOR, src[1]^srcXOR, src[2]^srcXOR, src[3]^srcXOR
	pr, pg, pb := f.eval4D8(c0, m0, y0, k0)
	dst[0], dst[1], dst[2], dst[3] = pr, pg, pb, 255
	prevKey := uint32(c0) | uint32(m0)<<8 | uint32(y0)<<16 | uint32(k0)<<24
	for x := 1; x < w; x++ {
		off := x * 4
		c, m, y, k := src[off]^srcXOR, src[off+1]^srcXOR, src[off+2]^srcXOR, src[off+3]^srcXOR
		key := uint32(c) | uint32(m)<<8 | uint32(y)<<16 | uint32(k)<<24
		if key != prevKey {
			pr, pg, pb = f.eval4D8(c, m, y, k)
			prevKey = key
		}
		dst[off], dst[off+1], dst[off+2], dst[off+3] = pr, pg, pb, 255
	}
}

// convertRow8 批量将一行8位3通道或4通道像素转换为8位sRGB字节，复用相邻像素结果消除连续纯色重复插值
// 入参: dst 目标RGB行, src 源3或4通道行
func (f *iccLUTFast) convertRow8(dst, src []byte) {
	if f.channels == 4 {
		f.convertRowCMYKToRGB8(dst, src, len(src)/4, 0)
		return
	}
	f.convertRowRGB8XOR(dst, src, len(src)/3, 0)
}

// convertRowCMYKToRGB8 批量将一行8位CMYK像素转换为连续8位sRGB RGB行
// 入参: dst 目标3字节RGB行, src 源4字节CMYK行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccLUTFast) convertRowCMYKToRGB8(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*3]
	src = src[:w*4]
	if cpuHasICCSIMD && (f.simpleLab || f.simpleXYZ) && len(f.values) > 0 {
		p, isXYZ := f.buildAsmParams()
		iccLUT4DRowCMYK(&dst[0], &src[0], w, &p, uint64(srcXOR), 3, isXYZ)
		return
	}
	c0, m0, y0, k0 := src[0]^srcXOR, src[1]^srcXOR, src[2]^srcXOR, src[3]^srcXOR
	pr, pg, pb := f.eval4D8(c0, m0, y0, k0)
	dst[0], dst[1], dst[2] = pr, pg, pb
	prevKey := uint32(c0) | uint32(m0)<<8 | uint32(y0)<<16 | uint32(k0)<<24
	for sOff, dOff := 4, 3; sOff < len(src); sOff, dOff = sOff+4, dOff+3 {
		c, m, y, k := src[sOff]^srcXOR, src[sOff+1]^srcXOR, src[sOff+2]^srcXOR, src[sOff+3]^srcXOR
		key := uint32(c) | uint32(m)<<8 | uint32(y)<<16 | uint32(k)<<24
		if key != prevKey {
			pr, pg, pb = f.eval4D8(c, m, y, k)
			prevKey = key
		}
		dst[dOff], dst[dOff+1], dst[dOff+2] = pr, pg, pb
	}
}

// convertRowRGB8XOR 批量将一行8位3通道像素经可选反相掩码转换为连续8位sRGB RGB行
// 入参: dst 目标3字节RGB行, src 源3字节行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccLUTFast) convertRowRGB8XOR(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*3]
	src = src[:w*3]
	if cpuHasICCSIMD && (f.simpleLab || f.simpleXYZ) && len(f.values) > 0 {
		p, isXYZ := f.buildAsmParams()
		iccLUT3DRow(&dst[0], &src[0], w, &p, uint64(srcXOR), 3, 3, isXYZ)
		return
	}
	r0, g0, b0 := src[0]^srcXOR, src[1]^srcXOR, src[2]^srcXOR
	pr, pg, pb := f.eval3D8(r0, g0, b0)
	dst[0], dst[1], dst[2] = pr, pg, pb
	prevKey := uint32(r0) | uint32(g0)<<8 | uint32(b0)<<16
	for off := 3; off < len(src); off += 3 {
		r, g, b := src[off]^srcXOR, src[off+1]^srcXOR, src[off+2]^srcXOR
		key := uint32(r) | uint32(g)<<8 | uint32(b)<<16
		if key != prevKey {
			pr, pg, pb = f.eval3D8(r, g, b)
			prevKey = key
		}
		dst[off], dst[off+1], dst[off+2] = pr, pg, pb
	}
}

// convertRowRGBToNRGBA8 批量将一行8位3通道像素转换为不透明8位sRGB NRGBA行
// 入参: dst 目标4字节NRGBA行, src 源3字节行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccLUTFast) convertRowRGBToNRGBA8(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*4]
	src = src[:w*3]
	if cpuHasICCSIMD && (f.simpleLab || f.simpleXYZ) && len(f.values) > 0 {
		p, isXYZ := f.buildAsmParams()
		iccLUT3DRow(&dst[0], &src[0], w, &p, uint64(srcXOR), 3, 4, isXYZ)
		return
	}
	r0, g0, b0 := src[0]^srcXOR, src[1]^srcXOR, src[2]^srcXOR
	pr, pg, pb := f.eval3D8(r0, g0, b0)
	dst[0], dst[1], dst[2], dst[3] = pr, pg, pb, 255
	prevKey := uint32(r0) | uint32(g0)<<8 | uint32(b0)<<16
	for si, di := 3, 4; si < len(src); si, di = si+3, di+4 {
		r, g, b := src[si]^srcXOR, src[si+1]^srcXOR, src[si+2]^srcXOR
		key := uint32(r) | uint32(g)<<8 | uint32(b)<<16
		if key != prevKey {
			pr, pg, pb = f.eval3D8(r, g, b)
			prevKey = key
		}
		dst[di], dst[di+1], dst[di+2], dst[di+3] = pr, pg, pb, 255
	}
}

// convertRowNRGBA8 批量将一行8位NRGBA像素转换为不透明8位sRGB NRGBA行
// 入参: dst 目标4字节NRGBA行, src 源4字节NRGBA行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccLUTFast) convertRowNRGBA8(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*4]
	src = src[:w*4]
	if cpuHasICCSIMD && (f.simpleLab || f.simpleXYZ) && len(f.values) > 0 {
		p, isXYZ := f.buildAsmParams()
		iccLUT3DRow(&dst[0], &src[0], w, &p, uint64(srcXOR), 4, 4, isXYZ)
		return
	}
	r0, g0, b0 := src[0]^srcXOR, src[1]^srcXOR, src[2]^srcXOR
	pr, pg, pb := f.eval3D8(r0, g0, b0)
	dst[0], dst[1], dst[2], dst[3] = pr, pg, pb, 255
	prevKey := uint32(r0) | uint32(g0)<<8 | uint32(b0)<<16
	for off := 4; off < len(src); off += 4 {
		r, g, b := src[off]^srcXOR, src[off+1]^srcXOR, src[off+2]^srcXOR
		key := uint32(r) | uint32(g)<<8 | uint32(b)<<16
		if key != prevKey {
			pr, pg, pb = f.eval3D8(r, g, b)
			prevKey = key
		}
		dst[off], dst[off+1], dst[off+2], dst[off+3] = pr, pg, pb, 255
	}
}

// convertRowNRGBAToRGB8 批量将一行8位NRGBA像素转换为连续8位sRGB RGB行
// 入参: dst 目标3字节RGB行, src 源4字节NRGBA行, w 像素宽度, srcXOR 源分量反相掩码
func (f *iccLUTFast) convertRowNRGBAToRGB8(dst, src []byte, w int, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*3]
	src = src[:w*4]
	if cpuHasICCSIMD && (f.simpleLab || f.simpleXYZ) && len(f.values) > 0 {
		p, isXYZ := f.buildAsmParams()
		iccLUT3DRow(&dst[0], &src[0], w, &p, uint64(srcXOR), 4, 3, isXYZ)
		return
	}
	r0, g0, b0 := src[0]^srcXOR, src[1]^srcXOR, src[2]^srcXOR
	pr, pg, pb := f.eval3D8(r0, g0, b0)
	dst[0], dst[1], dst[2] = pr, pg, pb
	prevKey := uint32(r0) | uint32(g0)<<8 | uint32(b0)<<16
	for si, di := 4, 3; si < len(src); si, di = si+4, di+3 {
		r, g, b := src[si]^srcXOR, src[si+1]^srcXOR, src[si+2]^srcXOR
		key := uint32(r) | uint32(g)<<8 | uint32(b)<<16
		if key != prevKey {
			pr, pg, pb = f.eval3D8(r, g, b)
			prevKey = key
		}
		dst[di], dst[di+1], dst[di+2] = pr, pg, pb
	}
}

// convertRowYCbCrToNRGBA8 批量将一行YCbCr样本经3D查找表转换为不透明8位sRGB NRGBA行，命中SIMD时先转NRGBA8再原地走iccLUT3DRow
// 入参: dst 目标4字节NRGBA行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, w 像素宽度, shiftX 色度水平右移位数, srcXOR 源分量反相掩码
func (f *iccLUTFast) convertRowYCbCrToNRGBA8(dst, yRow, cbRow, crRow []byte, w int, shiftX uint, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*4]
	yRow = yRow[:w]
	if cpuHasICCSIMD && (f.simpleLab || f.simpleXYZ) && len(f.values) > 0 {
		p, isXYZ := f.buildAsmParams()
		if shiftX <= 10 {
			const chunkPixels = 1024
			for x := 0; x < w; x += chunkPixels {
				n := min(chunkPixels, w-x)
				subDst := dst[x*4 : (x+n)*4]
				cOff := x >> shiftX
				ycbcrRowToNRGBA8(subDst, yRow[x:x+n], cbRow[cOff:], crRow[cOff:], n, shiftX)
				iccLUT3DRow(&subDst[0], &subDst[0], n, &p, uint64(srcXOR), 4, 4, isXYZ)
			}
			return
		}
		ycbcrRowToNRGBA8(dst, yRow, cbRow, crRow, w, shiftX)
		iccLUT3DRow(&dst[0], &dst[0], w, &p, uint64(srcXOR), 4, 4, isXYZ)
		return
	}
	r0, g0, b0 := ycbcrToRGB8(yRow[0], cbRow[0], crRow[0])
	r0, g0, b0 = r0^srcXOR, g0^srcXOR, b0^srcXOR
	pr, pg, pb := f.eval3D8(r0, g0, b0)
	dst[0], dst[1], dst[2], dst[3] = pr, pg, pb, 255
	prevKey := uint32(r0) | uint32(g0)<<8 | uint32(b0)<<16
	for x := 1; x < w; x++ {
		ci := x >> shiftX
		r, g, b := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
		r, g, b = r^srcXOR, g^srcXOR, b^srcXOR
		key := uint32(r) | uint32(g)<<8 | uint32(b)<<16
		if key != prevKey {
			pr, pg, pb = f.eval3D8(r, g, b)
			prevKey = key
		}
		off := x * 4
		dst[off], dst[off+1], dst[off+2], dst[off+3] = pr, pg, pb, 255
	}
}

// convertRowYCbCrToRGB8 批量将一行YCbCr样本经3D查找表转换为连续8位sRGB RGB行，命中SIMD时借栈上4KiB缓冲衔接iccLUT3DRow
// 入参: dst 目标3字节RGB行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, w 像素宽度, shiftX 色度水平右移位数, srcXOR 源分量反相掩码
func (f *iccLUTFast) convertRowYCbCrToRGB8(dst, yRow, cbRow, crRow []byte, w int, shiftX uint, srcXOR byte) {
	if w <= 0 {
		return
	}
	dst = dst[:w*3]
	yRow = yRow[:w]
	if cpuHasICCSIMD && (f.simpleLab || f.simpleXYZ) && len(f.values) > 0 && shiftX <= 10 {
		p, isXYZ := f.buildAsmParams()
		const chunkPixels = 1024
		var tmp [chunkPixels * 4]byte
		for x := 0; x < w; x += chunkPixels {
			n := min(chunkPixels, w-x)
			cOff := x >> shiftX
			subTmp := tmp[:n*4]
			ycbcrRowToNRGBA8(subTmp, yRow[x:x+n], cbRow[cOff:], crRow[cOff:], n, shiftX)
			iccLUT3DRow(&dst[x*3], &subTmp[0], n, &p, uint64(srcXOR), 4, 3, isXYZ)
		}
		return
	}
	r0, g0, b0 := ycbcrToRGB8(yRow[0], cbRow[0], crRow[0])
	r0, g0, b0 = r0^srcXOR, g0^srcXOR, b0^srcXOR
	pr, pg, pb := f.eval3D8(r0, g0, b0)
	dst[0], dst[1], dst[2] = pr, pg, pb
	prevKey := uint32(r0) | uint32(g0)<<8 | uint32(b0)<<16
	for x := 1; x < w; x++ {
		ci := x >> shiftX
		r, g, b := ycbcrToRGB8(yRow[x], cbRow[ci], crRow[ci])
		r, g, b = r^srcXOR, g^srcXOR, b^srcXOR
		key := uint32(r) | uint32(g)<<8 | uint32(b)<<16
		if key != prevKey {
			pr, pg, pb = f.eval3D8(r, g, b)
			prevKey = key
		}
		di := x * 3
		dst[di], dst[di+1], dst[di+2] = pr, pg, pb
	}
}

// validateRGBGroupSpaceContext 在取消上下文内检查混合空间与sRGB的偏差是否在8位量化精度内
// 入参: ctx 取消上下文, object 组颜色空间
// 返回: error 不支持的混合空间、解析或取消错误
func (r *Reader) validateRGBGroupSpaceContext(ctx context.Context, object Object) error {
	s, err := r.readBlendingSpaceContext(ctx, object)
	if err != nil {
		return err
	}
	if !s.SRGBEquivalent() {
		return &UnsupportedError{Feature: "non-sRGB group color space"}
	}
	return nil
}

// parametric 按ICC函数类型求出未截断的曲线值
// 入参: x 归一化输入
// 返回: float64 曲线值
func (c iccToneCurve) parametric(x float64) float64 {
	p := c.parameters
	if c.function == 0 {
		return math.Pow(x, p[0])
	}
	if c.function <= 2 {
		y := 0.0
		if x >= -p[2]/p[1] {
			y = math.Pow(p[1]*x+p[2], p[0])
		}
		if c.function == 2 {
			y += p[3]
		}
		return y
	}
	if x < p[4] {
		y := p[3] * x
		if c.function == 4 {
			y += p[6]
		}
		return y
	}
	y := math.Pow(p[1]*x+p[2], p[0])
	if c.function == 4 {
		y += p[5]
	}
	return y
}

// initLUT8 为参数曲线预计算256级精确8位查找表，消除8位图像逐像素math.Pow计算且保持0 ULP误差
func (c *iccToneCurve) initLUT8() {
	if len(c.parameters) == 0 {
		return
	}
	var table [256]float64
	for i := range table {
		result := c.parametric(float64(i) / 255.0)
		if !(result > 0) {
			result = 0
		} else if result > 1 {
			result = 1
		}
		table[i] = result
	}
	c.lut8 = &table
}

// exactSRGB8 检查RGB矩阵曲线ICC配置是否与标准sRGB在8位量化下零误差完全等价
// 返回: bool 是否可安全直通8位sRGB
func (s *iccColorSpace) exactSRGB8() bool {
	if s == nil || s.rgb == nil || s.alternate != nil || s.lut != nil {
		return false
	}
	for _, pe := range s.toFloat {
		if pe != nil {
			return false
		}
	}
	if cached := atomic.LoadUint32(&s.exactSRGB8State); cached != 0 {
		return cached == 2
	}
	exact := true
	check := func(r, g, b int) bool {
		in := [3]float64{float64(r) / 255.0, float64(g) / 255.0, float64(b) / 255.0}
		out, err := s.color(in[:], "RelativeColorimetric")
		if err != nil {
			return false
		}
		return int(math.Round(out[0]*255)) == r && int(math.Round(out[1]*255)) == g && int(math.Round(out[2]*255)) == b &&
			math.Abs(out[0]-in[0]) <= 0.25/255 && math.Abs(out[1]-in[1]) <= 0.25/255 && math.Abs(out[2]-in[2]) <= 0.25/255
	}
	for i := 0; i < 256 && exact; i++ {
		if !check(i, i, i) || !check(i, 0, 0) || !check(0, i, 0) || !check(0, 0, i) {
			exact = false
		}
	}
	for r := 0; r <= 255 && exact; r += 51 {
		for g := 0; g <= 255 && exact; g += 51 {
			for b := 0; b <= 255 && exact; b += 51 {
				if !check(r, g, b) {
					exact = false
				}
			}
		}
	}
	state := uint32(1)
	if exact {
		state = 2
	}
	atomic.StoreUint32(&s.exactSRGB8State, state)
	return exact
}

// evaluate 计算ICC曲线并将输入输出限制在标准单位区间
// 入参: value 编码分量
// 返回: float64 线性分量
func (c iccToneCurve) evaluate(value float64) float64 {
	v := value
	if !(v > 0) {
		v = 0
	} else if v > 1 {
		v = 1
	}
	if len(c.parameters) > 0 {
		if c.lut8 != nil {
			scaled := v * 255.0
			idx := int(scaled + 0.5)
			if uint(idx) < 256 && math.Abs(scaled-float64(idx)) < 1e-9 {
				return c.lut8[idx]
			}
		}
		result := c.parametric(v)
		if !(result > 0) {
			return 0
		}
		if result > 1 {
			return 1
		}
		return result
	}
	if len(c.samples) > 1 {
		position := v * float64(len(c.samples)-1)
		index := min(int(position), len(c.samples)-2)
		return (float64(c.samples[index]) + (position-float64(index))*(float64(c.samples[index+1])-float64(c.samples[index]))) / 65535
	}
	return v
}

// remapICCAlternate 仅重映射实际使用的备用设备色，保留原流与源范围
// 入参: ctx 取消上下文, object ICCBased数组, resources 当前资源, remap 是否替换设备色, depth 嵌套深度, state 重映射状态
// 返回: Object 有效ICC定义, error 配置、资源、预算或取消错误
func (r *Reader) remapICCAlternate(ctx context.Context, object Array, resources Dictionary, remap bool, depth int, state *colorRemapState) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, count, err := r.iccProfileStream(object)
	if err != nil {
		if r.warning != nil && len(object) == 2 {
			value, resolveErr := r.Resolve(object[1])
			if resolveErr != nil {
				return nil, resolveErr
			}
			if profile, ok := value.(*Stream); ok && profile != nil {
				value, resolveErr = r.Resolve(profile.Dictionary["N"])
				if resolveErr != nil {
					return nil, resolveErr
				}
				if value == nil {
					r.warning(Diagnostic{Message: "ICCBased color space without N; PDF viewer DeviceGray default used without inferring profile components"})
					return Name("DeviceGray"), nil
				}
			}
		}
		return nil, err
	}
	streamKey := iccStreamKey{stream: stream, count: int(count)}
	if state.iccValid[streamKey] {
		return object, nil
	}
	altKey := iccAlternateKey{stream: stream, count: int(count), remap: remap}
	if cached, ok := state.iccAlternates[altKey]; ok {
		return cached, nil
	}
	var cause error
	if !state.iccV5[streamKey] {
		if refEntry, hit := r.lookupICCRef(stream, int(count)); hit {
			if refEntry.isV5 {
				if state.iccV5 == nil {
					state.iccV5 = make(map[iccStreamKey]bool)
				}
				state.iccV5[streamKey] = true
			} else if refEntry.space != nil {
				if state.iccValid == nil {
					state.iccValid = make(map[iccStreamKey]bool)
				}
				state.iccValid[streamKey] = true
				return object, nil
			}
		} else {
			var data []byte
			data, cause = r.DecodeStreamContext(ctx, stream)
			if cause == nil {
				var profile *iccColorSpace
				profile, cause = r.readICCProfileData(ctx, data, int(count))
				if cause == nil && profile != nil {
					r.storeICCRef(stream, int(count), profile, false)
					if state.iccValid == nil {
						state.iccValid = make(map[iccStreamKey]bool)
					}
					state.iccValid[streamKey] = true
					return object, nil
				}
				if cause == nil && profile == nil {
					r.storeICCRef(stream, int(count), nil, true)
					if state.iccV5 == nil {
						state.iccV5 = make(map[iccStreamKey]bool)
					}
					state.iccV5[streamKey] = true
				}
			}
		}
	}
	if cause != nil {
		if ctx.Err() != nil || r.warning == nil || isFatalReaderError(cause) || errors.Is(cause, errICCSourceProfileClass) {
			return nil, cause
		}
		if state.iccV5 == nil {
			state.iccV5 = make(map[iccStreamKey]bool)
		}
		state.iccV5[streamKey] = true
	}
	if remap {
		if _, err := r.iccRanges(stream.Dictionary["Range"], int(count)); err != nil {
			return nil, err
		}
	}
	rawAlt := stream.Dictionary["Alternate"]
	resolvedAlt, err := r.Resolve(rawAlt)
	if err != nil {
		return nil, err
	}
	if resolvedAlt == nil {
		rawAlt = map[int]Name{1: "DeviceGray", 3: "DeviceRGB", 4: "DeviceCMYK"}[int(count)]
	}
	alternate, err := r.remapColorSpaceState(ctx, rawAlt, resources, remap, depth+1, state)
	if err != nil {
		return nil, err
	}
	if remap {
		switch colorSpaceFamily(alternate) {
		case "DeviceGray", "CalGray", "Separation", "Indexed":
			if count != 1 {
				return nil, fmt.Errorf("invalid ICC alternate component count")
			}
		case "DeviceRGB", "CalRGB", "Lab":
			if count != 3 {
				return nil, fmt.Errorf("invalid ICC alternate component count")
			}
		case "DeviceCMYK":
			if count != 4 {
				return nil, fmt.Errorf("invalid ICC alternate component count")
			}
		case "ICCBased":
			array, ok := alternate.(Array)
			if !ok {
				return nil, fmt.Errorf("invalid ICC alternate color space")
			}
			_, altCount, err := r.iccProfileStream(array)
			if err != nil {
				return nil, err
			}
			if altCount != count {
				return nil, fmt.Errorf("invalid ICC alternate component count")
			}
		case "DeviceN":
			array, ok := alternate.(Array)
			if !ok {
				return nil, fmt.Errorf("invalid ICC alternate color space")
			}
			names, _, err := r.deviceNColorants(array)
			if err != nil {
				return nil, err
			}
			if len(names) != int(count) {
				return nil, fmt.Errorf("invalid ICC alternate component count")
			}
		default:
			return nil, fmt.Errorf("invalid ICC alternate color space")
		}
	}
	copy := *stream
	copy.Dictionary = maps.Clone(stream.Dictionary)
	copy.Dictionary["Alternate"] = alternate
	result := Array{Name("ICCBased"), &copy}
	if state.iccAlternates == nil {
		state.iccAlternates = make(map[iccAlternateKey]Object)
	}
	state.iccAlternates[altKey] = result
	return result, nil
}

// recoverICCAlternate 仅在备用空间及分量范围有效时恢复损坏配置，保留原始配置
// 入参: ctx 取消上下文, stream 配置流, count 源分量数, effective 是否已重映射, cause 配置错误
// 返回: *iccColorSpace 备用变换, error 严格校验、备用空间或取消错误
func (r *Reader) recoverICCAlternate(ctx context.Context, stream *Stream, count int, effective bool, cause error) (*iccColorSpace, error) {
	if ctx.Err() != nil || r.warning == nil || isFatalReaderError(cause) || errors.Is(cause, errICCSourceProfileClass) {
		return nil, cause
	}
	space, err := r.readICCAlternate(ctx, stream, count, effective)
	if err != nil {
		if ctx.Err() != nil || isFatalReaderError(err) {
			return nil, err
		}
		return nil, fmt.Errorf("%w; ICC alternate: %v", cause, err)
	}
	r.warning(Diagnostic{Message: "invalid ICC profile recovered using valid alternate color space: " + cause.Error()})
	return space, nil
}

// iccAlternateObject 读取备用颜色空间，缺省按N选择设备空间
// 入参: stream 配置流, count 源分量数
// 返回: Object 备用定义, error 引用错误
func (r *Reader) iccAlternateObject(stream *Stream, count int) (Object, error) {
	value, err := r.Resolve(stream.Dictionary["Alternate"])
	if err != nil {
		return nil, err
	}
	if value == nil {
		value = map[int]Name{1: "DeviceGray", 3: "DeviceRGB", 4: "DeviceCMYK"}[count]
	}
	return value, nil
}

// readICCAlternate 编译同分量备用空间，不预先转换原始分量或共享配置缓存
// 入参: ctx 取消上下文, stream 配置流, count 源分量数, effective 是否已按资源校验并替换
// 返回: *iccColorSpace 备用源变换, error 定义、分量、预算或取消错误
func (r *Reader) readICCAlternate(ctx context.Context, stream *Stream, count int, effective bool) (*iccColorSpace, error) {
	object, err := r.iccAlternateObject(stream, count)
	if err != nil {
		return nil, err
	}
	alternate, err := r.readPatternColorSpaceContext(ctx, object, effective)
	if err != nil {
		return nil, err
	}
	if alternate.components != count {
		return nil, fmt.Errorf("invalid ICC alternate component count")
	}
	profile := &iccColorSpace{alternate: alternate, alternateCount: count, alternateBlending: alternate.blending}
	if alternate.blending == nil {
		profile.alternateDigest, profile.hasAlternateDigest, err = r.canonicalObjectDigest(ctx, object)
		if err != nil {
			return nil, err
		}
	}
	return profile, nil
}

// canonicalObjectDigest 在取消上下文与节点字节预算内计算颜色空间定义对象的内容摘要，复用共享内存DAG子摘要与单一SHA-256实例
// 入参: ctx 取消上下文, object 颜色空间定义对象
// 返回: [32]byte 内容摘要, bool 是否生成有效摘要, error 上下文取消错误
func (r *Reader) canonicalObjectDigest(ctx context.Context, object Object) ([32]byte, bool, error) {
	nodes := 0
	var totalBytes int64
	memo := make(map[canonicalMemoKey][32]byte)
	active := make(map[canonicalMemoKey]bool)
	refMemo := make(map[Reference][32]byte)
	refActive := make(map[Reference]bool)
	var pinned []Object
	h := canonicalDigestHashPool.Get().(hash.Hash)
	defer canonicalDigestHashPool.Put(h)
	reserveBytes := func(n int64) bool {
		if n > maxCanonicalDigestBytes-totalBytes {
			return false
		}
		totalBytes += n
		return true
	}
	writeBytes := func(data []byte) (bool, error) {
		if int64(len(data)) > maxCanonicalDigestBytes-totalBytes {
			return false, nil
		}
		for offset := 0; offset < len(data); offset += 64 << 10 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			end := min(offset+(64<<10), len(data))
			h.Write(data[offset:end])
			totalBytes += int64(end - offset)
		}
		return true, nil
	}
	writeU64 := func(v uint64) (bool, error) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], v)
		return writeBytes(buf[:])
	}
	var digest func(Object, int) ([32]byte, bool, bool, error)
	digest = func(value Object, depth int) ([32]byte, bool, bool, error) {
		if err := ctx.Err(); err != nil {
			return [32]byte{}, false, false, err
		}
		if depth > 64 {
			return [32]byte{}, false, false, nil
		}
		nodes++
		if nodes > maxCanonicalDigestNodes {
			return [32]byte{}, false, false, nil
		}
		switch v := value.(type) {
		case Reference:
			if r != nil && !refActive[v] {
				if cached, ok := refMemo[v]; ok {
					return cached, true, false, nil
				}
				refActive[v] = true
				resolved, err := r.Object(v)
				if err != nil {
					delete(refActive, v)
					return [32]byte{}, false, false, nil
				}
				sum, ok, cyclic, derr := digest(resolved, depth+1)
				delete(refActive, v)
				if ok && !cyclic {
					refMemo[v] = sum
				}
				return sum, ok, cyclic, derr
			}
			h.Reset()
			var buf [17]byte
			buf[0] = 9
			binary.LittleEndian.PutUint64(buf[1:9], uint64(v.Number))
			binary.LittleEndian.PutUint64(buf[9:17], uint64(v.Generation))
			if ok, err := writeBytes(buf[:]); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
			var sum [32]byte
			h.Sum(sum[:0])
			return sum, true, refActive[v], nil
		case Array:
			var key canonicalMemoKey
			if len(v) > 0 {
				key = canonicalMemoKey{kind: 6, ptr: reflect.ValueOf(v).Pointer(), length: len(v)}
				if active[key] {
					return [32]byte{}, false, false, nil
				}
				if cached, ok := memo[key]; ok {
					return cached, true, false, nil
				}
				active[key] = true
				defer delete(active, key)
			}
			if !reserveBytes(9) {
				return [32]byte{}, false, false, nil
			}
			var stackChildren [8][32]byte
			children := stackChildren[:0]
			if len(v) > len(stackChildren) {
				children = make([][32]byte, 0, len(v))
			}
			cyclic := false
			for _, item := range v {
				child, ok, childCyclic, err := digest(item, depth+1)
				if !ok || err != nil {
					return [32]byte{}, false, false, err
				}
				cyclic = cyclic || childCyclic
				if !reserveBytes(32) {
					return [32]byte{}, false, false, nil
				}
				children = append(children, child)
			}
			h.Reset()
			var hdr [9]byte
			hdr[0] = 6
			binary.LittleEndian.PutUint64(hdr[1:9], uint64(len(v)))
			h.Write(hdr[:])
			for i := range children {
				h.Write(children[i][:])
			}
			var sum [32]byte
			h.Sum(sum[:0])
			if len(v) > 0 && !cyclic {
				memo[key] = sum
				pinned = append(pinned, v)
			}
			return sum, true, cyclic, nil
		case Dictionary:
			var key canonicalMemoKey
			if len(v) > 0 {
				key = canonicalMemoKey{kind: 7, ptr: reflect.ValueOf(v).Pointer()}
				if active[key] {
					return [32]byte{}, false, false, nil
				}
				if cached, ok := memo[key]; ok {
					return cached, true, false, nil
				}
				active[key] = true
				defer delete(active, key)
			}
			if !reserveBytes(9) {
				return [32]byte{}, false, false, nil
			}
			keys := slices.Sorted(maps.Keys(v))
			childSums := make([][32]byte, len(keys))
			cyclic := false
			for i, name := range keys {
				if !reserveBytes(8 + int64(len(name))) {
					return [32]byte{}, false, false, nil
				}
				child, ok, childCyclic, err := digest(v[name], depth+1)
				if !ok || err != nil {
					return [32]byte{}, false, false, err
				}
				cyclic = cyclic || childCyclic
				if !reserveBytes(32) {
					return [32]byte{}, false, false, nil
				}
				childSums[i] = child
			}
			h.Reset()
			var hdr [9]byte
			hdr[0] = 7
			binary.LittleEndian.PutUint64(hdr[1:9], uint64(len(v)))
			h.Write(hdr[:])
			var lenBuf [8]byte
			for i, name := range keys {
				binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(name)))
				h.Write(lenBuf[:])
				h.Write([]byte(name))
				h.Write(childSums[i][:])
			}
			var sum [32]byte
			h.Sum(sum[:0])
			if len(v) > 0 && !cyclic {
				memo[key] = sum
				pinned = append(pinned, v)
			}
			return sum, true, cyclic, nil
		case *Stream:
			if v == nil {
				h.Reset()
				if ok, err := writeBytes([]byte{0}); !ok || err != nil {
					return [32]byte{}, false, false, err
				}
				var sum [32]byte
				h.Sum(sum[:0])
				return sum, true, false, nil
			}
			key := canonicalMemoKey{kind: 8, ptr: reflect.ValueOf(v).Pointer()}
			if active[key] {
				return [32]byte{}, false, false, nil
			}
			if cached, ok := memo[key]; ok {
				return cached, true, false, nil
			}
			active[key] = true
			defer delete(active, key)
			if !reserveBytes(1) {
				return [32]byte{}, false, false, nil
			}
			dictSum, ok, cyclic, err := digest(v.Dictionary, depth+1)
			if !ok || err != nil {
				return [32]byte{}, false, false, err
			}
			if !reserveBytes(40) {
				return [32]byte{}, false, false, nil
			}
			h.Reset()
			var hdr [41]byte
			hdr[0] = 8
			copy(hdr[1:33], dictSum[:])
			binary.LittleEndian.PutUint64(hdr[33:41], uint64(len(v.Data)))
			h.Write(hdr[:])
			if ok, err := writeBytes(v.Data); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
			var sum [32]byte
			h.Sum(sum[:0])
			if !cyclic {
				memo[key] = sum
				pinned = append(pinned, v)
			}
			return sum, true, cyclic, nil
		}
		h.Reset()
		switch v := value.(type) {
		case nil:
			if ok, err := writeBytes([]byte{0}); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
		case Boolean:
			if v {
				if ok, err := writeBytes([]byte{1, 1}); !ok || err != nil {
					return [32]byte{}, false, false, err
				}
			} else {
				if ok, err := writeBytes([]byte{1, 0}); !ok || err != nil {
					return [32]byte{}, false, false, err
				}
			}
		case Integer:
			var buf [9]byte
			buf[0] = 2
			binary.LittleEndian.PutUint64(buf[1:9], uint64(v))
			if ok, err := writeBytes(buf[:]); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
		case Real:
			f := float64(v)
			if f == 0 {
				f = 0
			}
			var buf [9]byte
			buf[0] = 3
			binary.LittleEndian.PutUint64(buf[1:9], math.Float64bits(f))
			if ok, err := writeBytes(buf[:]); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
		case Name:
			if ok, err := writeBytes([]byte{4}); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
			if ok, err := writeU64(uint64(len(v))); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
			if ok, err := writeBytes([]byte(v)); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
		case String:
			if ok, err := writeBytes([]byte{5}); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
			if ok, err := writeU64(uint64(len(v))); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
			if ok, err := writeBytes(v); !ok || err != nil {
				return [32]byte{}, false, false, err
			}
		default:
			return [32]byte{}, false, false, nil
		}
		var sum [32]byte
		h.Sum(sum[:0])
		return sum, true, false, nil
	}
	sum, ok, _, err := digest(object, 0)
	runtime.KeepAlive(pinned)
	return sum, ok, err
}

// alternateValues 裁切源范围后原样传入备用空间，不先归一化源分量
// 入参: values PDF源分量
// 返回: []float64 裁切后的分量，未超出范围时复用输入, error 数量或非有限值错误
func (s *iccColorSpace) alternateValues(values []float64) ([]float64, error) {
	if len(values) != s.components() {
		return nil, fmt.Errorf("invalid ICC alternate input count")
	}
	result := values
	ranges := s.sourceRanges()
	for i, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("invalid ICC alternate input")
		}
		clipped := math.Max(ranges[2*i], math.Min(ranges[2*i+1], value))
		if clipped != value {
			if &result[0] == &values[0] {
				result = slices.Clone(values)
			}
			result[i] = clipped
		}
	}
	return result, nil
}

// alternatePaint 从固定源分量构建备用颜色，独立保存最终输出空间
// 入参: input 实际源分量, intent 渲染意图
// 返回: Paint 备用空间结果, error 裁切或转换错误
func (s *iccColorSpace) alternatePaint(input [4]float64, intent Name) (Paint, error) {
	values, err := s.alternateValues(input[:s.components()])
	if err != nil {
		return Paint{}, err
	}
	paint, err := s.alternate.convert(values, intent)
	paint.SourceSpace = "ICCBased"
	return paint, err
}

// alternateColor 将单位源分量恢复后交给备用空间，不影响原ICC快速路径的分配
// 入参: input 单位源分量, intent 渲染意图
// 返回: [3]float64 显示颜色, error 备用转换错误
func (s *iccColorSpace) alternateColor(input [4]float64, intent Name) ([3]float64, error) {
	device := s.deviceValues(input[:s.components()])
	paint, err := s.alternatePaint(device, intent)
	return paint.RGB, err
}

// alternateXYZ 保留实际备用空间的色度计算，不先截断到显示RGB
// 入参: input 单位源分量, intent 渲染意图
// 返回: [3]float64 D50色度, error 转换错误
func (s *iccColorSpace) alternateXYZ(input [4]float64, intent Name) ([3]float64, error) {
	device := s.deviceValues(input[:s.components()])
	paint, err := s.alternatePaint(device, intent)
	if err != nil {
		return [3]float64{}, err
	}
	if paint.Space != nil {
		return paint.Space.xyz(paint.Values[:paint.Space.Components()], intent)
	}
	return (&ColorSpace{Model: "DeviceRGB"}).xyz(paint.RGB[:], intent)
}

// alternateFromXYZ 仅将合法可逆的备用混合空间用于目标转换
// 入参: xyz D50色度, intent 渲染意图
// 返回: [4]float64 目标分量, error 混合约束或逆变换错误
func (s *iccColorSpace) alternateFromXYZ(xyz [3]float64, intent Name) ([4]float64, error) {
	if err := s.validateBlending(); err != nil {
		return [4]float64{}, err
	}
	if p := s.alternateBlending.profile; p != nil {
		return p.fromXYZ(xyz, intent)
	}
	rgb := iccXYZRGB(xyz)
	return s.alternateBlending.Convert(rgb[:], &ColorSpace{Model: "DeviceRGB"}, intent)
}

// evaluate 按矩阵、输入表、多维线性插值和输出表求值
// 入参: values 单位输入分量
// 返回: [4]float64 单位输出分量
func (s *iccLUT) evaluate(values []float64) [4]float64 {
	if s.pipeline != nil {
		return s.pipeline.evaluate(values)
	}
	var input [4]float64
	copy(input[:], values)
	if len(s.input) == 3 {
		v := input
		for i := 0; i < 3; i++ {
			input[i] = s.matrix[3*i]*v[0] + s.matrix[3*i+1]*v[1] + s.matrix[3*i+2]*v[2]
		}
	}
	var index [4]int
	var fraction [4]float64
	scale := float64(s.grid - 1)
	limit := s.grid - 2
	if s.inputIdentity {
		for i := range s.input {
			v := input[i]
			if !(v > 0) {
				v = 0
			} else if v > 1 {
				v = 1
			}
			x := v * scale
			index[i] = min(int(x), limit)
			fraction[i] = x - float64(index[i])
		}
	} else {
		for i, curve := range s.input {
			x := iccLookupCurve(curve, input[i]) * scale
			index[i] = min(int(x), limit)
			fraction[i] = x - float64(index[i])
		}
	}
	var result [4]float64
	if len(s.input) == 4 && len(s.output) == 3 {
		result = s.interpolate4x3(index, fraction)
	} else if len(s.input) == 3 && len(s.output) == 3 {
		result = s.interpolate3x3(index, fraction)
	} else {
		for corner := 0; corner < 1<<len(s.input); corner++ {
			weight, offset := 1.0, 0
			for i := range s.input {
				bit := corner >> i & 1
				offset = offset*s.grid + index[i] + bit
				if bit == 0 {
					weight *= 1 - fraction[i]
				} else {
					weight *= fraction[i]
				}
			}
			for i := range s.output {
				result[i] += weight * s.values[offset*len(s.output)+i]
			}
		}
	}
	if !s.outputIdentity {
		for i, curve := range s.output {
			result[i] = iccLookupCurve(curve, result[i])
		}
	}
	return result
}

// interpolate4x3 展开四进三出查找表的层级线性插值
// 入参: index 各轴网格索引, fraction 各轴插值权重
// 返回: [4]float64 插值输出
func (s *iccLUT) interpolate4x3(index [4]int, fraction [4]float64) [4]float64 {
	v := s.values
	n := s.grid
	sY := n * 3
	sM := n * sY
	sC := n * sM
	dc, dm, dy, dk := fraction[0], fraction[1], fraction[2], fraction[3]
	p := index[0]*sC + index[1]*sM + index[2]*sY + index[3]*3
	p1 := p + sY
	p2 := p + sM
	p3 := p2 + sY
	pC := p + sC
	pC1 := pC + sY
	pC2 := pC + sM
	pC3 := pC2 + sY
	l000, a000, b000 := v[p]+dk*(v[p+3]-v[p]), v[p+1]+dk*(v[p+4]-v[p+1]), v[p+2]+dk*(v[p+5]-v[p+2])
	l001, a001, b001 := v[p1]+dk*(v[p1+3]-v[p1]), v[p1+1]+dk*(v[p1+4]-v[p1+1]), v[p1+2]+dk*(v[p1+5]-v[p1+2])
	l010, a010, b010 := v[p2]+dk*(v[p2+3]-v[p2]), v[p2+1]+dk*(v[p2+4]-v[p2+1]), v[p2+2]+dk*(v[p2+5]-v[p2+2])
	l011, a011, b011 := v[p3]+dk*(v[p3+3]-v[p3]), v[p3+1]+dk*(v[p3+4]-v[p3+1]), v[p3+2]+dk*(v[p3+5]-v[p3+2])
	l100, a100, b100 := v[pC]+dk*(v[pC+3]-v[pC]), v[pC+1]+dk*(v[pC+4]-v[pC+1]), v[pC+2]+dk*(v[pC+5]-v[pC+2])
	l101, a101, b101 := v[pC1]+dk*(v[pC1+3]-v[pC1]), v[pC1+1]+dk*(v[pC1+4]-v[pC1+1]), v[pC1+2]+dk*(v[pC1+5]-v[pC1+2])
	l110, a110, b110 := v[pC2]+dk*(v[pC2+3]-v[pC2]), v[pC2+1]+dk*(v[pC2+4]-v[pC2+1]), v[pC2+2]+dk*(v[pC2+5]-v[pC2+2])
	l111, a111, b111 := v[pC3]+dk*(v[pC3+3]-v[pC3]), v[pC3+1]+dk*(v[pC3+4]-v[pC3+1]), v[pC3+2]+dk*(v[pC3+5]-v[pC3+2])
	l00, a00, b00 := l000+dy*(l001-l000), a000+dy*(a001-a000), b000+dy*(b001-b000)
	l01, a01, b01 := l010+dy*(l011-l010), a010+dy*(a011-a010), b010+dy*(b011-b010)
	l10, a10, b10 := l100+dy*(l101-l100), a100+dy*(a101-a100), b100+dy*(b101-b100)
	l11, a11, b11 := l110+dy*(l111-l110), a110+dy*(a111-a110), b110+dy*(b111-b110)
	l0, a0, b0 := l00+dm*(l01-l00), a00+dm*(a01-a00), b00+dm*(b01-b00)
	l1, a1, b1 := l10+dm*(l11-l10), a10+dm*(a11-a10), b10+dm*(b11-b10)
	return [4]float64{l0 + dc*(l1-l0), a0 + dc*(a1-a0), b0 + dc*(b1-b0)}
}

// interpolate3x3 展开三进三出查找表的层级线性插值
// 入参: index 各轴网格索引, fraction 各轴插值权重
// 返回: [4]float64 插值输出
func (s *iccLUT) interpolate3x3(index [4]int, fraction [4]float64) [4]float64 {
	v := s.values
	n := s.grid
	sY := n * 3
	sX := n * sY
	dx, dy, dz := fraction[0], fraction[1], fraction[2]
	p := index[0]*sX + index[1]*sY + index[2]*3
	p1 := p + sY
	p2 := p + sX
	p3 := p2 + sY
	l00, a00, b00 := v[p]+dz*(v[p+3]-v[p]), v[p+1]+dz*(v[p+4]-v[p+1]), v[p+2]+dz*(v[p+5]-v[p+2])
	l01, a01, b01 := v[p1]+dz*(v[p1+3]-v[p1]), v[p1+1]+dz*(v[p1+4]-v[p1+1]), v[p1+2]+dz*(v[p1+5]-v[p1+2])
	l10, a10, b10 := v[p2]+dz*(v[p2+3]-v[p2]), v[p2+1]+dz*(v[p2+4]-v[p2+1]), v[p2+2]+dz*(v[p2+5]-v[p2+2])
	l11, a11, b11 := v[p3]+dz*(v[p3+3]-v[p3]), v[p3+1]+dz*(v[p3+4]-v[p3+1]), v[p3+2]+dz*(v[p3+5]-v[p3+2])
	l0, a0, b0 := l00+dy*(l01-l00), a00+dy*(a01-a00), b00+dy*(b01-b00)
	l1, a1, b1 := l10+dy*(l11-l10), a10+dy*(a11-a10), b10+dy*(b11-b10)
	return [4]float64{l0 + dx*(l1-l0), a0 + dx*(a1-a0), b0 + dx*(b1-b0)}
}

// xyz 将设备分量变换到D50连接空间，保持色度值而非显示亮度
// 入参: values 设备分量, intent 渲染意图
// 返回: [3]float64 D50色度, error 意图错误
func (s *iccLUTSpace) xyz(values []float64, intent Name) ([3]float64, error) {
	i, err := iccIntentIndex(intent)
	if err != nil {
		return [3]float64{}, err
	}
	lut := s.toPCS[i]
	if lut == nil {
		lut = s.toPCS[0]
	}
	v := lut.evaluate(values)
	if s.pcs == "XYZ " {
		return [3]float64{v[0] * 65535 / 32768, v[1] * 65535 / 32768, v[2] * 65535 / 32768}, nil
	}
	scale := 1.0
	if lut.precision == 16 && lut.pipeline == nil {
		scale = 65535.0 / 65280
	}
	l, a, b := math.Min(100, v[0]*100*scale), v[1]*255*scale-128, v[2]*255*scale-128
	y := (l + 16) / 116
	inverse := func(v float64) float64 {
		if v > 6.0/29 {
			return v * v * v
		}
		return 3 * (6.0 / 29) * (6.0 / 29) * (v - 4.0/29)
	}
	return [3]float64{0.9642 * inverse(y+a/500), inverse(y), 0.8249 * inverse(y-b/200)}, nil
}

// fromXYZ 按目标渲染意图将D50色度编码为PCS并执行逆向查找表
// 入参: xyz D50色度, intent 渲染意图
// 返回: [4]float64 设备分量, error 缺失或未支持的变换
func (s *iccLUTSpace) fromXYZ(xyz [3]float64, intent Name) ([4]float64, error) {
	i, err := iccIntentIndex(intent)
	if err != nil {
		return [4]float64{}, err
	}
	lut := s.fromPCS[i]
	if lut == nil {
		lut = s.fromPCS[0]
	}
	if lut == nil {
		return [4]float64{}, fmt.Errorf("missing ICC B2A0 transform")
	}
	var pcs [3]float64
	if s.pcs == "XYZ " {
		for i := range pcs {
			pcs[i] = xyz[i] * 32768 / 65535
		}
	} else {
		f := func(v float64) float64 {
			if v > (6.0/29)*(6.0/29)*(6.0/29) {
				return math.Cbrt(v)
			}
			return v/(3*(6.0/29)*(6.0/29)) + 4.0/29
		}
		x, y, z := f(xyz[0]/.9642), f(xyz[1]), f(xyz[2]/.8249)
		pcs = [3]float64{(116*y - 16) / 100, (500*(x-y) + 128) / 255, (200*(y-z) + 128) / 255}
		if lut.precision == 16 && lut.pipeline == nil {
			for i := range pcs {
				pcs[i] *= 65280.0 / 65535
			}
		}
	}
	return lut.evaluate(pcs[:]), nil
}
