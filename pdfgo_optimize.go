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
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"maps"
	"math"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf16"

	"github.com/xiaoqidun/gfxgo"
	"github.com/xiaoqidun/jbig2"
	baseimage "github.com/xiaoqidun/pdfgo/internal/base/image"
)

// pageTreeDegree 定义平衡页面树各内部节点的最大分支度
const pageTreeDegree = 64

// pdfOutputBufioPool 跨调用复用256KiB写缓冲，避免小文档反复分配与清零
var pdfOutputBufioPool sync.Pool

// embeddedFileSpecKeys 定义文件说明及EF字典中的规范文件键顺序
var embeddedFileSpecKeys = [5]Name{"UF", "F", "DOS", "Mac", "Unix"}

// OptimizeOptions 配置原生PDF重写，不经过页面渲染
// 原始模式或包含签名时保留源文件；加密文档保留原安全处理器、密码和权限
// Creator非空时设置重写结果的制作软件；OnProgress回报scan、compress、write阶段，支持取消
// Workers限制并行优化的工作Goroutine数，零值自动按处理器核数选择，WASM环境恒为单线程
// AllowVersionUpgrade为真时允许在优化模式下将低于1.5的PDF版本升级至1.5以启用对象流与交叉引用流压缩
type OptimizeOptions struct {
	Compression         CompressionOptions
	Creator             string
	Workers             int
	OnProgress          func(stage string, completed, total int) error
	AllowVersionUpgrade bool
}

// OptimizeReport 汇总原生PDF优化结果，Preserved表示源文件原样写出
type OptimizeReport struct {
	Bytes     int64
	Objects   int
	Streams   int
	Preserved bool
}

// pdfOutput 写出间接对象并累计文件偏移
type pdfOutput struct {
	ctx           context.Context
	writer        io.Writer
	reader        *Reader
	security      *standardSecurity
	reencrypt     bool
	unencrypted   map[Reference]bool
	embeddedFiles map[Reference]bool
	aliases       map[Reference]Reference
	live          map[Reference]bool
	count         int64
	ctxBytes      int
	ctxChecked    bool
	scratch       []byte
	active        map[objectHashNode]struct{}
}

// smaskOptInfo 缓存共享软遮罩的不透明与预混合检测结果
type smaskOptInfo struct {
	opaque   bool
	hasMatte bool
}

// streamOptJob 保存有界并发流优化任务的输入与输出状态
type streamOptJob struct {
	ref              Reference
	embedded         bool
	lazy             *lazyReplacementImage
	stream           *Stream
	ownedMaskRef     Reference
	ownedMaskObj     Object
	ownedHardMaskRef Reference
	compression      CompressionOptions
	mode             CompressionMode
	exactData        bool
	allowJBIG2       bool
	size             image.Point
	colorResources   Dictionary
	hasSMaskInfo     bool
	smaskInfo        smaskOptInfo
	done             chan struct{}
	outValue         Object
	outLazyMask      *Stream
	outOwnedMask     Object
	outOwnedHardMask Object
	droppedSMask     bool
	err              error
}

// balancedPageTree 保存平衡页面树重建产生的覆盖字典、移除节点与新增中间节点
type balancedPageTree struct {
	overrides map[Reference]Object
	removed   map[Reference]bool
	added     []Reference
}

// acquireOutputBufioWriter 从全局池借用256KiB写缓冲并绑定目标流
// 入参: w 目标输出流
// 返回: *bufio.Writer 绑定后的写缓冲
func acquireOutputBufioWriter(w io.Writer) *bufio.Writer {
	if v := pdfOutputBufioPool.Get(); v != nil {
		bw := v.(*bufio.Writer)
		bw.Reset(w)
		return bw
	}
	return bufio.NewWriterSize(w, streamBufferBytes)
}

// releaseOutputBufioWriter 解除目标流引用并将写缓冲归还全局池
// 入参: bw 待归还的写缓冲
func releaseOutputBufioWriter(bw *bufio.Writer) {
	if bw == nil {
		return
	}
	bw.Reset(io.Discard)
	pdfOutputBufioPool.Put(bw)
}

// optimizeWorkers 按配置与运行平台计算并行工作Goroutine数，WASM环境恒返回1
// 入参: workers 用户指定的并发数，非正数时按处理器核数自动选择
// 返回: int 有效工作Goroutine数
func optimizeWorkers(workers int) int {
	if runtime.GOOS == "js" || runtime.GOARCH == "wasm" {
		return 1
	}
	if workers > 0 {
		return workers
	}
	return max(1, runtime.GOMAXPROCS(0))
}

// syncWarning 包装可恢复诊断回调以支持多Goroutine并发上报
// 入参: warning 原始警告回调
// 返回: func(Diagnostic) 并发安全的警告回调
func syncWarning(warning func(Diagnostic)) func(Diagnostic) {
	if warning == nil {
		return nil
	}
	var mu sync.Mutex
	return func(d Diagnostic) {
		mu.Lock()
		defer mu.Unlock()
		warning(d)
	}
}

// minUintBytes 计算无符号整数大端表示所需的最小字节数
// 入参: v 非负整数
// 返回: int 所需字节数
func minUintBytes(v uint64) int {
	switch {
	case v == 0:
		return 0
	case v <= 0xff:
		return 1
	case v <= 0xffff:
		return 2
	case v <= 0xffffff:
		return 3
	case v <= 0xffffffff:
		return 4
	case v <= 0xffffffffff:
		return 5
	case v <= 0xffffffffffff:
		return 6
	case v <= 0xffffffffffffff:
		return 7
	default:
		return 8
	}
}

// putBigEndianBytes 将无符号整数按大端序写入定长目标切片
// 入参: dst 目标切片, v 无符号整数
func putBigEndianBytes(dst []byte, v uint64) {
	for i := len(dst) - 1; i >= 0; i-- {
		dst[i] = byte(v)
		v >>= 8
	}
}

// streamHasFilter 判断流字典终端过滤器是否为指定名称
// 入参: dict 流字典, target 目标过滤器名称
// 返回: bool 是否匹配
func streamHasFilter(dict Dictionary, target Name) bool {
	switch f := dict["Filter"].(type) {
	case Name:
		return f == target
	case Array:
		return len(f) > 0 && f[len(f)-1] == target
	default:
		return false
	}
}

// compressPDFBytes 以最高无损等级编码单个流
// 入参: ctx 取消上下文, data 原始数据
// 返回: []byte 压缩数据, error 压缩错误
func compressPDFBytes(ctx context.Context, data []byte) ([]byte, error) {
	return compressPDFBytesLevel(ctx, data, zlib.BestCompression)
}

// compressPDFBytesLevel 按指定zlib级别编码单个流
// 入参: ctx 取消上下文, data 原始数据, level zlib压缩级别
// 返回: []byte 压缩数据, error 压缩错误
func compressPDFBytesLevel(ctx context.Context, data []byte, level int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var result bytes.Buffer
	writer := optimizationCompressorLevel(&result, level)
	defer releaseOptimizationCompressorLevel(writer, level)
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := min(len(data), 64<<10)
		if _, err := writer.Write(data[:n]); err != nil {
			return nil, err
		}
		data = data[n:]
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result.Bytes(), nil
}

// optimizationFlateLevel 按压缩模式与预设等级梯度映射Flate压缩级别
// 入参: options 压缩配置
// 返回: int zlib压缩级别
func optimizationFlateLevel(options CompressionOptions) int {
	if options.Mode == CompressionUnchanged {
		return 6
	}
	switch options.Level {
	case CompressionStrong:
		return zlib.BestCompression
	case CompressionMedium:
		return 6
	default:
		return 4
	}
}

// recompressPDFBytesLevel 按指定zlib级别流式重压缩已有Flate编码并仅采用更小结果
// 入参: ctx 取消上下文, data 原始编码, level zlib压缩级别
// 返回: []byte 更小编码或原文, error 取消错误
func recompressPDFBytesLevel(ctx context.Context, data []byte, level int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	br := acquireBytesReader(data)
	input, err := acquireZlibReader(br)
	if err != nil {
		releaseBytesReader(br)
		return data, ctx.Err()
	}
	defer func() {
		input.Close()
		releaseZlibReader(input)
		releaseBytesReader(br)
	}()
	var result bytes.Buffer
	output := &optimizationBuffer{buffer: &result, limit: len(data)}
	encoder := optimizationCompressorLevel(output, level)
	defer releaseOptimizationCompressorLevel(encoder, level)
	_, err = io.Copy(encoder, &contextInput{ctx: ctx, reader: input})
	closeErr := encoder.Close()
	if err != nil || closeErr != nil || result.Len() >= len(data) {
		return data, ctx.Err()
	}
	return result.Bytes(), ctx.Err()
}

// validPDFName 检查PDF名称对象是否不含标准禁止的空字节
// 入参: name PDF名称对象
// 返回: bool 是否合法
func validPDFName(name Name) bool {
	return strings.IndexByte(string(name), 0) < 0
}

// fatalFilespecResolveError 过滤文件说明探测中可容忍的安全与非致命解析错误，保留致命读取与取消错误
// 入参: ctx 取消上下文, err 非空解析错误
// 返回: error 应向上传播的致命读取或取消错误，可容忍时返回空值
func fatalFilespecResolveError(ctx context.Context, err error) error {
	if cErr := ctx.Err(); cErr != nil {
		return cErr
	}
	var secErr *objectSecurityError
	if errors.As(err, &secErr) {
		return nil
	}
	if isFatalOptimizationReadError(ctx, err) {
		return err
	}
	return nil
}

// isFileSpecDictionary 判断宿主字典是否为合法文件说明字典，排除明确非Filespec类型及其他命名空间字典
// 入参: ctx 取消上下文, dict 候选字典, resolve 安全对象解析函数
// 返回: bool 是否为文件说明字典, error 致命读取或取消错误
func isFileSpecDictionary(ctx context.Context, dict Dictionary, resolve func(Object) (Object, error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if dict["EF"] == nil {
		return false, nil
	}
	if dict["Type"] != nil {
		typeVal, err := resolve(dict["Type"])
		if err != nil {
			return false, fatalFilespecResolveError(ctx, err)
		}
		if typeVal != nil {
			return typeVal == Name("Filespec"), nil
		}
	}
	for _, key := range embeddedFileSpecKeys {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if dict[key] == nil {
			continue
		}
		val, err := resolve(dict[key])
		if err != nil {
			if fatalErr := fatalFilespecResolveError(ctx, err); fatalErr != nil {
				return false, fatalErr
			}
			continue
		}
		if _, ok := val.(String); ok {
			return true, nil
		}
	}
	return false, nil
}

// isEmbeddedFileStream 判断候选流是否满足内嵌文件流特征，排除明确非附件的类型与子类型
// 入参: ctx 取消上下文, stream 候选流对象, resolve 安全对象解析函数
// 返回: bool 是否可按内嵌文件流处理, error 致命读取或取消错误
func isEmbeddedFileStream(ctx context.Context, stream *Stream, resolve func(Object) (Object, error)) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if stream.Dictionary["Type"] != nil {
		typeVal, err := resolve(stream.Dictionary["Type"])
		if err != nil {
			return false, fatalFilespecResolveError(ctx, err)
		}
		if typeName, ok := typeVal.(Name); ok && typeName != Name("EmbeddedFile") {
			return false, nil
		}
	}
	if stream.Dictionary["Subtype"] != nil {
		subVal, err := resolve(stream.Dictionary["Subtype"])
		if err != nil {
			return false, fatalFilespecResolveError(ctx, err)
		}
		if subName, ok := subVal.(Name); ok {
			switch subName {
			case Name("Image"), Name("Form"), Name("PS"), Name("Type1C"), Name("CIDFontType0C"), Name("OpenType"), Name("XML"):
				return false, nil
			}
		}
	}
	return true, nil
}

// optimizationCompressor 从gfxgo无锁池取得独占的高压缩级别编码器，每次使用后须归还
// 入参: writer 压缩数据输出
// 返回: *gfxgo.ZlibWriter 高压缩级别编码器
func optimizationCompressor(writer io.Writer) *gfxgo.ZlibWriter {
	return optimizationCompressorLevel(writer, zlib.BestCompression)
}

// releaseOptimizationCompressor 解除输出引用并归还高压缩级别编码缓冲，允许错误或取消后复用
// 入参: writer 本次独占的压缩器
func releaseOptimizationCompressor(writer *gfxgo.ZlibWriter) {
	gfxgo.ReleaseZlibWriter(writer)
}

// optimizationCompressorLevel 从gfxgo无锁池按压缩级别取得独占zlib编码器，每次使用后须归还
// 入参: writer 压缩数据输出, level zlib压缩级别
// 返回: *gfxgo.ZlibWriter 对应级别的编码器
func optimizationCompressorLevel(writer io.Writer, level int) *gfxgo.ZlibWriter {
	if level != zlib.DefaultCompression {
		level = zlib.BestCompression
	}
	return gfxgo.AcquireZlibWriter(writer, gfxFlateLevel(level))
}

// releaseOptimizationCompressorLevel 解除输出引用并归还zlib编码器至gfxgo无锁池
// 入参: writer 本次独占的压缩器, level 获取时指定的压缩级别
func releaseOptimizationCompressorLevel(writer *gfxgo.ZlibWriter, level int) {
	gfxgo.ReleaseZlibWriter(writer)
}

// buildBalancedPageTree 在页面树过宽过深时重建度为64的平衡Pages树并下推可继承属性，有外部引用或未知键时保守跳过
// 入参: ctx 取消上下文, trailer 尾字典, refs 当前可达对象, isStream 流对象标记, metadata 对象属性映射, aliases 对象别名映射, maxID 当前最大对象号指针
// 返回: *balancedPageTree 重建结果，无需或不宜重建时为nil, error 取消错误
func buildBalancedPageTree(ctx context.Context, trailer Dictionary, refs []Reference, isStream map[Reference]bool, metadata map[Reference]Object, aliases map[Reference]Reference, maxID *int64) (*balancedPageTree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolveAlias := func(ref Reference) Reference {
		if canonical, ok := aliases[ref]; ok {
			return canonical
		}
		return ref
	}
	rootRef, ok := trailer["Root"].(Reference)
	if !ok {
		return nil, nil
	}
	rootRef = resolveAlias(rootRef)
	catalog, ok := metadata[rootRef].(Dictionary)
	if !ok || isStream[rootRef] {
		return nil, nil
	}
	rootPagesRef, ok := catalog["Pages"].(Reference)
	if !ok {
		return nil, nil
	}
	rootPagesRef = resolveAlias(rootPagesRef)
	if isStream[rootPagesRef] {
		return nil, nil
	}
	rootPagesDict, ok := metadata[rootPagesRef].(Dictionary)
	if !ok || rootPagesDict["Type"] != Name("Pages") {
		return nil, nil
	}
	type inheritedAttrs struct {
		resources Object
		mediaBox  Object
		cropBox   Object
		rotation  Object
	}
	type pageEntry struct {
		ref   Reference
		dict  Dictionary
		attrs inheritedAttrs
	}
	var pages []pageEntry
	oldInternal := make(map[Reference]bool)
	seenNodes := make(map[Reference]bool)
	wide := false
	maxDepth := 0
	var walk func(ref Reference, depth int, attrs inheritedAttrs, isRoot bool) bool
	walk = func(ref Reference, depth int, attrs inheritedAttrs, isRoot bool) bool {
		if ctx.Err() != nil || seenNodes[ref] || isStream[ref] {
			return false
		}
		dict, ok := metadata[ref].(Dictionary)
		if !ok {
			return false
		}
		seenNodes[ref] = true
		if depth > maxDepth {
			maxDepth = depth
		}
		switch dict["Type"] {
		case Name("Pages"):
			if !isRoot {
				for key := range dict {
					switch key {
					case "Type", "Parent", "Kids", "Count", "Resources", "MediaBox", "CropBox", "Rotate":
					default:
						return false
					}
				}
				oldInternal[ref] = true
				if dict["Resources"] != nil {
					attrs.resources = dict["Resources"]
				}
				if dict["MediaBox"] != nil {
					attrs.mediaBox = dict["MediaBox"]
				}
				if dict["CropBox"] != nil {
					attrs.cropBox = dict["CropBox"]
				}
				if dict["Rotate"] != nil {
					attrs.rotation = dict["Rotate"]
				}
			}
			kids, ok := dict["Kids"].(Array)
			if !ok {
				return false
			}
			if len(kids) > pageTreeDegree {
				wide = true
			}
			for _, kid := range kids {
				kidRef, ok := kid.(Reference)
				if !ok {
					return false
				}
				if !walk(resolveAlias(kidRef), depth+1, attrs, false) {
					return false
				}
			}
			return true
		case Name("Page"):
			pages = append(pages, pageEntry{ref: ref, dict: dict, attrs: attrs})
			return true
		default:
			return false
		}
	}
	if !walk(rootPagesRef, 0, inheritedAttrs{}, true) {
		return nil, ctx.Err()
	}
	if len(pages) <= pageTreeDegree {
		return nil, ctx.Err()
	}
	idealDepth := 1
	for capacity := pageTreeDegree; capacity < len(pages); capacity *= pageTreeDegree {
		idealDepth++
	}
	if !wide && maxDepth <= idealDepth+2 {
		return nil, ctx.Err()
	}
	if len(oldInternal) > 0 {
		pageSet := make(map[Reference]bool, len(pages))
		for _, page := range pages {
			pageSet[page.ref] = true
		}
		var extActive map[objectHashNode]struct{}
		var hasExternalRef func(val Object) bool
		hasExternalRef = func(val Object) bool {
			switch v := val.(type) {
			case Reference:
				return oldInternal[resolveAlias(v)]
			case Array:
				if len(v) > 0 {
					key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
					if _, seen := extActive[key]; seen {
						return false
					}
					if extActive == nil {
						extActive = make(map[objectHashNode]struct{}, 8)
					}
					extActive[key] = struct{}{}
					defer delete(extActive, key)
				}
				for _, item := range v {
					if hasExternalRef(item) {
						return true
					}
				}
			case Dictionary:
				if len(v) > 0 {
					key := objectHashNode{ptr: dictPointer(v), kind: 2}
					if _, seen := extActive[key]; seen {
						return false
					}
					if extActive == nil {
						extActive = make(map[objectHashNode]struct{}, 8)
					}
					extActive[key] = struct{}{}
					defer delete(extActive, key)
				}
				for _, item := range v {
					if hasExternalRef(item) {
						return true
					}
				}
			case *Stream:
				return hasExternalRef(v.Dictionary)
			}
			return false
		}
		if hasExternalRef(trailer) {
			return nil, ctx.Err()
		}
		for _, ref := range refs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if oldInternal[ref] {
				continue
			}
			if ref == rootPagesRef {
				for key, item := range rootPagesDict {
					if key == "Kids" {
						continue
					}
					if hasExternalRef(item) {
						return nil, ctx.Err()
					}
				}
				continue
			}
			if pageSet[ref] {
				if dict, ok := metadata[ref].(Dictionary); ok {
					for key, item := range dict {
						if key == "Parent" {
							continue
						}
						if hasExternalRef(item) {
							return nil, ctx.Err()
						}
					}
				}
				continue
			}
			if hasExternalRef(metadata[ref]) {
				return nil, ctx.Err()
			}
		}
	}
	type treeNode struct {
		ref   Reference
		count int
		dict  Dictionary
	}
	overrides := make(map[Reference]Object, len(pages)+len(pages)/pageTreeDegree+2)
	current := make([]treeNode, len(pages))
	for i, page := range pages {
		cloned := maps.Clone(page.dict)
		if cloned["Resources"] == nil && page.attrs.resources != nil {
			cloned["Resources"] = page.attrs.resources
		}
		if cloned["MediaBox"] == nil && page.attrs.mediaBox != nil {
			cloned["MediaBox"] = page.attrs.mediaBox
		}
		if cloned["CropBox"] == nil && page.attrs.cropBox != nil {
			cloned["CropBox"] = page.attrs.cropBox
		}
		if cloned["Rotate"] == nil && page.attrs.rotation != nil {
			cloned["Rotate"] = page.attrs.rotation
		}
		overrides[page.ref] = cloned
		current[i] = treeNode{ref: page.ref, count: 1, dict: cloned}
	}
	var added []Reference
	for len(current) > pageTreeDegree {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next := make([]treeNode, 0, (len(current)+pageTreeDegree-1)/pageTreeDegree)
		for start := 0; start < len(current); start += pageTreeDegree {
			end := min(start+pageTreeDegree, len(current))
			*maxID++
			parentRef := Reference{Number: *maxID}
			kids := make(Array, 0, end-start)
			count := 0
			for _, child := range current[start:end] {
				child.dict["Parent"] = parentRef
				kids = append(kids, child.ref)
				count += child.count
			}
			nodeDict := Dictionary{"Type": Name("Pages"), "Kids": kids, "Count": Integer(count)}
			overrides[parentRef] = nodeDict
			added = append(added, parentRef)
			next = append(next, treeNode{ref: parentRef, count: count, dict: nodeDict})
		}
		current = next
	}
	rootDict := maps.Clone(rootPagesDict)
	delete(rootDict, "Parent")
	rootKids := make(Array, 0, len(current))
	totalCount := 0
	for _, child := range current {
		child.dict["Parent"] = rootPagesRef
		rootKids = append(rootKids, child.ref)
		totalCount += child.count
	}
	rootDict["Type"] = Name("Pages")
	rootDict["Kids"] = rootKids
	rootDict["Count"] = Integer(totalCount)
	overrides[rootPagesRef] = rootDict
	return &balancedPageTree{overrides: overrides, removed: oldInternal, added: added}, ctx.Err()
}

// compactGrayPixels 将八位灰度精确打包为一、二或四位样本，不改变归一化值
// 入参: ctx 取消上下文, pixels 已校验的灰度样本, width 宽度, height 高度
// 返回: []byte 打包结果，不能降位深时为空, int 位深, error 取消错误
func compactGrayPixels(ctx context.Context, pixels []byte, width, height int) ([]byte, int, error) {
	step := byte(255)
	bits := 1
	for i, value := range pixels {
		if i&65535 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		if value%step == 0 {
			continue
		}
		if step == 255 && value%85 == 0 {
			step, bits = 85, 2
		} else if value%17 == 0 {
			step, bits = 17, 4
		} else {
			return nil, 8, ctx.Err()
		}
	}
	row := (width*bits + 7) / 8
	packed := make([]byte, row*height)
	for y := range height {
		for x := range width {
			if x&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
			}
			packed[y*row+x*bits/8] |= (pixels[y*width+x] / step) << uint(8-bits-x*bits%8)
		}
	}
	return packed, bits, ctx.Err()
}

// hasStreamIdentityKeys 检查流字典是否包含不可合并的身份或外部引用属性
// 入参: dict 流字典
// 返回: bool 是否含受保护属性
func hasStreamIdentityKeys(dict Dictionary) bool {
	return dict["StructParent"] != nil || dict["StructParents"] != nil || dict["ID"] != nil || dict["OPI"] != nil || dict["F"] != nil || dict["Ref"] != nil
}

// hasDictIdentityKeys 检查非流字典是否包含页面、结构、交互或外部身份语义键
// 入参: dict 对象字典
// 返回: bool 是否含受保护属性
func hasDictIdentityKeys(dict Dictionary) bool {
	return hasStreamIdentityKeys(dict) || dict["Parent"] != nil || dict["Kids"] != nil || dict["Annots"] != nil || dict["P"] != nil || dict["T"] != nil || dict["V"] != nil || dict["Rect"] != nil
}

// hashLazyReplacementImage 流式计算延迟替换图像的字典、配置及像素内容摘要，不分配整图编码缓冲
// 入参: ctx 取消上下文, item 延迟替换图像, aliases 已有合并引用
// 返回: [32]byte 内容摘要, error 哈希或取消错误
func hashLazyReplacementImage(ctx context.Context, item *lazyReplacementImage, aliases map[Reference]Reference) ([32]byte, error) {
	hash := sha256.New()
	hash.Write([]byte("lazyimage\x00"))
	out := pdfOutput{ctx: ctx, writer: hash, aliases: aliases}
	if err := out.object(item.baseDict, Reference{}, false); err != nil {
		return [32]byte{}, err
	}
	var flags [2]byte
	if item.interpolate {
		flags[0] = 1
	}
	if item.options.PreblendBinary {
		flags[1] = 1
	}
	hash.Write(flags[:])
	img := unwrapImage(item.image)
	bits, channels, space, alwaysOpaque := imageEncodingSpec(img)
	var spec [6]byte
	spec[0] = byte(bits)
	spec[1] = byte(channels)
	if alwaysOpaque {
		spec[2] = 1
	}
	if img.ColorModel() == color.RGBAModel {
		spec[3] = 1
	}
	binary.BigEndian.PutUint16(spec[4:6], uint16(len(space)))
	hash.Write(spec[:])
	hash.Write([]byte(space))
	b := img.Bounds()
	var dims [12]byte
	binary.BigEndian.PutUint32(dims[0:4], uint32(b.Dx()))
	binary.BigEndian.PutUint32(dims[4:8], uint32(b.Dy()))
	switch src := img.(type) {
	case *image.RGBA:
		binary.BigEndian.PutUint32(dims[8:12], 1)
		hash.Write(dims[:])
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			off := src.PixOffset(b.Min.X, y)
			hash.Write(src.Pix[off : off+b.Dx()*4])
		}
	case *image.NRGBA:
		binary.BigEndian.PutUint32(dims[8:12], 2)
		hash.Write(dims[:])
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			off := src.PixOffset(b.Min.X, y)
			hash.Write(src.Pix[off : off+b.Dx()*4])
		}
	case *image.Gray:
		binary.BigEndian.PutUint32(dims[8:12], 3)
		hash.Write(dims[:])
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			off := src.PixOffset(b.Min.X, y)
			hash.Write(src.Pix[off : off+b.Dx()])
		}
	case *image.Gray16:
		binary.BigEndian.PutUint32(dims[8:12], 4)
		hash.Write(dims[:])
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			off := src.PixOffset(b.Min.X, y)
			hash.Write(src.Pix[off : off+b.Dx()*2])
		}
	case *image.CMYK:
		binary.BigEndian.PutUint32(dims[8:12], 5)
		hash.Write(dims[:])
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			off := src.PixOffset(b.Min.X, y)
			hash.Write(src.Pix[off : off+b.Dx()*4])
		}
	case *image.Paletted:
		binary.BigEndian.PutUint32(dims[8:12], 6)
		hash.Write(dims[:])
		var palLen [4]byte
		binary.BigEndian.PutUint32(palLen[:], uint32(len(src.Palette)))
		hash.Write(palLen[:])
		var entry [9]byte
		for _, colorEntry := range src.Palette {
			if colorEntry == nil {
				entry = [9]byte{}
			} else {
				c := imageNRGBASample(colorEntry)
				entry[0] = 1
				binary.BigEndian.PutUint16(entry[1:3], c.R)
				binary.BigEndian.PutUint16(entry[3:5], c.G)
				binary.BigEndian.PutUint16(entry[5:7], c.B)
				binary.BigEndian.PutUint16(entry[7:9], c.A)
			}
			hash.Write(entry[:])
		}
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			off := src.PixOffset(b.Min.X, y)
			hash.Write(src.Pix[off : off+b.Dx()])
		}
	default:
		if channels == 4 && space == Name("DeviceCMYK") {
			binary.BigEndian.PutUint32(dims[8:12], 8)
			hash.Write(dims[:])
			stride := 8
			if !alwaysOpaque {
				stride = 10
			}
			line := make([]byte, b.Dx()*stride)
			for y := b.Min.Y; y < b.Max.Y; y++ {
				if err := ctx.Err(); err != nil {
					return [32]byte{}, err
				}
				for x := 0; x < b.Dx(); x++ {
					var values [4]uint16
					if c, ok := imageCMYKAt(img, b.Min.X+x, y); ok {
						values = [4]uint16(c)
					} else {
						c := color.CMYKModel.Convert(img.At(b.Min.X+x, y)).(color.CMYK)
						values = [4]uint16{uint16(c.C) * 257, uint16(c.M) * 257, uint16(c.Y) * 257, uint16(c.K) * 257}
					}
					off := x * stride
					binary.BigEndian.PutUint16(line[off:off+2], values[0])
					binary.BigEndian.PutUint16(line[off+2:off+4], values[1])
					binary.BigEndian.PutUint16(line[off+4:off+6], values[2])
					binary.BigEndian.PutUint16(line[off+6:off+8], values[3])
					if !alwaysOpaque {
						_, _, _, alphaValue := img.At(b.Min.X+x, y).RGBA()
						binary.BigEndian.PutUint16(line[off+8:off+10], uint16(alphaValue))
					}
				}
				hash.Write(line)
			}
			break
		}
		binary.BigEndian.PutUint32(dims[8:12], 7)
		hash.Write(dims[:])
		line := make([]byte, b.Dx()*8)
		for y := b.Min.Y; y < b.Max.Y; y++ {
			if err := ctx.Err(); err != nil {
				return [32]byte{}, err
			}
			for x := 0; x < b.Dx(); x++ {
				c := imageNRGBA64At(img, b.Min.X+x, y)
				off := x * 8
				binary.BigEndian.PutUint16(line[off:off+2], c.R)
				binary.BigEndian.PutUint16(line[off+2:off+4], c.G)
				binary.BigEndian.PutUint16(line[off+4:off+6], c.B)
				binary.BigEndian.PutUint16(line[off+6:off+8], c.A)
			}
			hash.Write(line)
		}
	}
	var key [32]byte
	copy(key[:], hash.Sum(nil))
	return key, nil
}

// pdfPredictorFilterRow 为PDF FlateDecode PNG预测器逐行选择最小绝对残差和的滤波类型
// 入参: ctx 取消上下文, row 当前行, previous 上一行, pixelBytes 单像素字节数, filters 复用滤波缓冲
// 返回: []byte 带滤波前缀的行切片, error 取消错误
func pdfPredictorFilterRow(ctx context.Context, row, previous []byte, pixelBytes int, filters *[2][]byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if bytes.Equal(row, previous) {
		clear(filters[0])
		if !bytes.Equal(row, filters[0][1:]) {
			filters[0][0] = 2
		}
		return filters[0], ctx.Err()
	}
	filters[0][0] = 0
	copy(filters[0][1:], row)
	var score uint64
	for i, v := range row {
		if i&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		score += uint64(min(int(v), 256-int(v)))
	}
	prefix := min(pixelBytes, len(row))
	for _, kind := range [4]byte{1, 2, 3, 4} {
		if score == 0 {
			break
		}
		var candidate uint64
		filters[1][0] = kind
		out := filters[1][1:]
		for i := 0; i < prefix; i++ {
			var pred byte
			if kind == 2 || kind == 4 {
				pred = previous[i]
			} else if kind == 3 {
				pred = previous[i] >> 1
			}
			r := row[i] - pred
			out[i] = r
			candidate += uint64(min(int(r), 256-int(r)))
		}
		for i := prefix; i < len(row) && candidate < score; i++ {
			if (i-prefix)&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			var pred byte
			switch kind {
			case 1:
				pred = row[i-pixelBytes]
			case 2:
				pred = previous[i]
			case 3:
				pred = byte((uint16(row[i-pixelBytes]) + uint16(previous[i])) >> 1)
			case 4:
				pred = paeth(row[i-pixelBytes], previous[i], previous[i-pixelBytes])
			}
			r := row[i] - pred
			out[i] = r
			candidate += uint64(min(int(r), 256-int(r)))
		}
		if candidate < score {
			filters[0], filters[1] = filters[1], filters[0]
			score = candidate
		}
	}
	return filters[0], ctx.Err()
}

// OptimizeTo 重写PDF对象及资源并保留未知字典、表单、附件、导航与加密配置，无损仅改表示压缩、有损可重编可识别RGB/灰度图
// 签名文件原样交付，出错须丢弃输出，调用期间Reader须保持源数据可读
// 入参: ctx 取消上下文, writer 输出流, options 优化配置
// 返回: OptimizeReport 优化结果, error 读写错误
func (r *Reader) OptimizeTo(ctx context.Context, writer io.Writer, options OptimizeOptions) (report OptimizeReport, err error) {
	return r.rewriteTo(ctx, writer, options, nil, nil, nil, nil)
}

// rewriteTo 写出资源替换、可选优化与可选重新加密，未指定Encryption时保留原阅读器的安全配置
// 入参: ctx 取消上下文, writer 输出流, options 优化配置, replacements 替换对象, lazyImages 延迟编码替换图像, information 信息字典修改, encryption 可选新加密配置
// 返回: OptimizeReport 写出结果, error 读写错误
func (r *Reader) rewriteTo(ctx context.Context, writer io.Writer, options OptimizeOptions, replacements map[Reference]Object, lazyImages map[Reference]*lazyReplacementImage, information Dictionary, encryption *EncryptionOptions) (report OptimizeReport, err error) {
	if r == nil || ctx == nil {
		return report, fmt.Errorf("invalid PDF optimize context")
	}
	if r.isClosed() {
		return report, os.ErrClosed
	}
	if err := options.Compression.Validate(); err != nil {
		return report, err
	}
	if writer == nil {
		return report, fmt.Errorf("missing output writer")
	}
	var encState *pdfEncryptionState
	if encryption != nil {
		encState, err = buildStandardEncryption(encryption)
		if err != nil {
			return report, err
		}
		defer clear(encState.security.key)
	}
	embeddedFiles := make(map[Reference]bool)
	trackEmbedded := r.security != nil && r.security.embeddedFilter != r.security.streamFilter
	var buffered *bufio.Writer
	targetWriter := writer
	switch writer.(type) {
	case *bufio.Writer, *bytes.Buffer:
	default:
		buffered = acquireOutputBufioWriter(writer)
		defer releaseOutputBufioWriter(buffered)
		targetWriter = buffered
	}
	outSecurity := r.security
	if encState != nil {
		outSecurity = encState.security
	}
	out := &pdfOutput{ctx: ctx, writer: targetWriter, reader: r, security: outSecurity, reencrypt: encState != nil, embeddedFiles: embeddedFiles}
	defer func() { report.Bytes = out.count }()
	flushOutput := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if buffered != nil {
			if err := buffered.Flush(); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	progress := func(stage string, done, total int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if options.OnProgress != nil {
			if err := options.OnProgress(stage, done, total); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	copySource := func() error {
		report.Preserved = true
		if err := progress("write", 0, 1); err != nil {
			return err
		}
		source, size := r.originalSource, r.originalSize
		if source == nil {
			source, size = r.source, r.size
		}
		written, err := io.Copy(out, io.NewSectionReader(source, 0, size))
		if err != nil {
			return err
		}
		if written != size {
			return io.ErrUnexpectedEOF
		}
		if err := flushOutput(); err != nil {
			return err
		}
		return progress("write", 1, 1)
	}
	if options.Compression.Mode == CompressionUnchanged && len(replacements) == 0 && len(lazyImages) == 0 && len(information) == 0 && encState == nil {
		return report, copySource()
	}
	object := func(ref Reference) (Object, error) {
		if value, ok := replacements[ref]; ok {
			return value, nil
		}
		return r.object(ref, embeddedFiles[ref])
	}
	trailer := maps.Clone(r.Trailer)
	for _, name := range []Name{"Prev", "XRefStm", "Type", "W", "Index", "Length", "Filter", "DecodeParms"} {
		delete(trailer, name)
	}
	if encState != nil {
		delete(trailer, "Encrypt")
		trailer["ID"] = Array{String(encState.fileID), String(encState.fileID)}
	}
	if len(information) != 0 {
		value, err := r.Resolve(trailer["Info"])
		if err != nil {
			return report, err
		}
		info := Dictionary{}
		if value != nil {
			dict, ok := value.(Dictionary)
			if !ok {
				return report, fmt.Errorf("invalid document information dictionary")
			}
			info = maps.Clone(dict)
		}
		for key, value := range information {
			if value == nil {
				delete(info, key)
			} else {
				info[key] = value
			}
		}
		trailer["Info"] = info
	}
	seen := make(map[Reference]bool)
	isStream := make(map[Reference]bool)
	metadata := make(map[Reference]Object)
	streamHashes := make(map[Reference][32]byte)
	var refs []Reference
	var danglingIDs []int64
	var maskRoots []Object
	var maskRefs []Reference
	var noDownsampleRoots []Object
	var noDownsampleRefs []Reference
	var dataRoots []Object
	var dataRefs []Reference
	var efRoots []Dictionary
	lossless := make(map[Reference]bool)
	noDownsample := make(map[Reference]bool)
	exactData := make(map[Reference]bool)
	protecting := false
	protectingScale := false
	preservingData := false
	signed := false
	isLiveRef := func(ref Reference) bool {
		if _, ok := replacements[ref]; ok || lazyImages[ref] != nil {
			return true
		}
		return r.isLiveXrefRef(ref)
	}
	originalCache := r.cache.snapshot()
	originalObjectStreams := r.snapshotObjectStreams()
	defer r.restoreObjectStreams(originalObjectStreams)
	defer r.cache.prune(originalCache)
	resolveOptValue := func(val Object) (Object, error) {
		cur := val
		var chain map[Reference]bool
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			ref, isRef := cur.(Reference)
			if !isRef {
				return cur, nil
			}
			if chain[ref] || !isLiveRef(ref) {
				return nil, nil
			}
			if chain == nil {
				chain = make(map[Reference]bool)
			}
			chain[ref] = true
			if rep, ok := replacements[ref]; ok {
				cur = rep
				continue
			}
			if lazyImages[ref] != nil {
				return nil, nil
			}
			if !isStream[ref] {
				if cached, ok := metadata[ref]; ok {
					cur = cached
					continue
				}
			}
			resolved, readErr := r.Object(ref)
			if !originalCache[ref] {
				r.cache.delete(ref)
			}
			if readErr != nil {
				return nil, readErr
			}
			cur = resolved
		}
	}
	var collectActive map[objectHashNode]struct{}
	var collect func(Object) error
	collect = func(value Object) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch v := value.(type) {
		case Reference:
			if v.Number <= 0 || v.Generation < 0 || v.Generation > 65535 {
				return fmt.Errorf("invalid PDF reference")
			}
			if !isLiveRef(v) {
				danglingIDs = append(danglingIDs, v.Number)
				return nil
			}
			if !seen[v] {
				seen[v] = true
				refs = append(refs, v)
			}
			if protecting && !lossless[v] {
				lossless[v] = true
				maskRefs = append(maskRefs, v)
			}
			if protectingScale && !noDownsample[v] {
				noDownsample[v] = true
				noDownsampleRefs = append(noDownsampleRefs, v)
			}
			if preservingData && !exactData[v] {
				exactData[v] = true
				dataRefs = append(dataRefs, v)
			}
		case Array:
			if len(v) > 0 {
				key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
				if _, seen := collectActive[key]; seen {
					return nil
				}
				if collectActive == nil {
					collectActive = make(map[objectHashNode]struct{}, 8)
				}
				collectActive[key] = struct{}{}
				defer delete(collectActive, key)
			}
			for _, item := range v {
				if err := collect(item); err != nil {
					return err
				}
			}
		case Dictionary:
			if len(v) > 0 {
				key := objectHashNode{ptr: dictPointer(v), kind: 2}
				if _, seen := collectActive[key]; seen {
					return nil
				}
				if collectActive == nil {
					collectActive = make(map[objectHashNode]struct{}, 8)
				}
				collectActive[key] = struct{}{}
				defer delete(collectActive, key)
			}
			if ref, ok := v["SMask"].(Reference); ok && (replacements[ref] != nil || lazyImages[ref] != nil) {
				if _, original := r.xrefEntry(ref.Number); original {
					return fmt.Errorf("cannot replace a soft-mask image")
				}
			}
			if !protecting && !protectingScale && !preservingData {
				for _, key := range []Name{"JS", "EF", "Sound"} {
					if v[key] != nil {
						dataRoots = append(dataRoots, v[key])
					}
				}
				if trackEmbedded && v["EF"] != nil {
					if t, direct := v["Type"].(Name); !direct || t == Name("Filespec") {
						efRoots = append(efRoots, v)
					}
				}
			}
			if !protecting && !protectingScale && !preservingData && options.Compression.Mode == CompressionLossy {
				for _, key := range []Name{"SMask", "Mask"} {
					if v[key] != nil {
						maskRoots = append(maskRoots, v[key])
					}
				}
				if v["Alternates"] != nil {
					if v["ImageMask"] == Boolean(true) {
						maskRoots = append(maskRoots, v["Alternates"])
					} else if _, indirect := v["ImageMask"].(Reference); indirect {
						maskVal, maskErr := resolveOptValue(v["ImageMask"])
						if maskErr != nil {
							return maskErr
						}
						if maskVal == Boolean(true) {
							maskRoots = append(maskRoots, v["Alternates"])
						}
					}
				}
				if options.Compression.ImageDPI() > 0 && v["CharProcs"] != nil {
					noDownsampleRoots = append(noDownsampleRoots, v["CharProcs"])
				}
			}
			if !signed && !protecting && !protectingScale && !preservingData {
				if v["Type"] == Name("Sig") || v["Type"] == Name("DocTimeStamp") || v["ByteRange"] != nil && v["Contents"] != nil {
					signed = true
				} else if _, indirect := v["Type"].(Reference); indirect {
					dictType, typeErr := resolveOptValue(v["Type"])
					if typeErr != nil {
						return typeErr
					}
					if dictType == Name("Sig") || dictType == Name("DocTimeStamp") {
						signed = true
					}
				}
			}
			for _, item := range v {
				if err := collect(item); err != nil {
					return err
				}
			}
		case *Stream:
			return collect(v.Dictionary)
		}
		return nil
	}
	if err := collect(trailer); err != nil {
		return report, err
	}
	scanned := make(map[Reference]bool)
	scannedEmbedded := make(map[Reference]bool)
	deferredSecurity := make(map[Reference]error)
	var deferredOrder []Reference
	var reprocess []Reference
	queuedReprocess := make(map[Reference]bool)
	finishSigned := func() error {
		if len(replacements) != 0 || len(lazyImages) != 0 || len(information) != 0 || encState != nil {
			return ErrSignedDocument
		}
		return copySource()
	}
	markEmbeddedFromEF := func(host Dictionary) error {
		isSpec, specErr := isFileSpecDictionary(ctx, host, resolveOptValue)
		if specErr != nil || !isSpec {
			return specErr
		}
		cur, efErr := resolveOptValue(host["EF"])
		if efErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var secErr *objectSecurityError
			if errors.As(efErr, &secErr) {
				return nil
			}
			return efErr
		}
		efDict, ok := cur.(Dictionary)
		if !ok {
			return nil
		}
		for _, key := range embeddedFileSpecKeys {
			if err := ctx.Err(); err != nil {
				return err
			}
			entryRef, isRef := efDict[key].(Reference)
			if !isRef {
				continue
			}
			chain := make(map[Reference]bool)
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				if chain[entryRef] || embeddedFiles[entryRef] || !isLiveRef(entryRef) {
					break
				}
				chain[entryRef] = true
				var resolved Object
				if rep, ok := replacements[entryRef]; ok {
					resolved = rep
				} else if lazyImages[entryRef] != nil {
					break
				} else {
					var readErr error
					resolved, readErr = r.object(entryRef, true)
					if !originalCache[entryRef] {
						r.cache.delete(entryRef)
					}
					if readErr != nil {
						var secErr *objectSecurityError
						if errors.As(readErr, &secErr) {
							alt, altErr := r.object(entryRef, false)
							if !originalCache[entryRef] {
								r.cache.delete(entryRef)
							}
							if altErr == nil {
								if altStream, ok := alt.(*Stream); ok {
									isEF, efCheckErr := isEmbeddedFileStream(ctx, altStream, resolveOptValue)
									if efCheckErr != nil {
										return efCheckErr
									}
									if !isEF {
										break
									}
								}
							}
							if _, exists := deferredSecurity[entryRef]; !exists {
								deferredOrder = append(deferredOrder, entryRef)
							}
							deferredSecurity[entryRef] = readErr
							break
						}
						return readErr
					}
				}
				if next, ok := resolved.(Reference); ok {
					entryRef = next
					continue
				}
				if stream, isStreamObj := resolved.(*Stream); isStreamObj {
					isEF, efCheckErr := isEmbeddedFileStream(ctx, stream, resolveOptValue)
					if efCheckErr != nil {
						return efCheckErr
					}
					if !isEF {
						break
					}
					embeddedFiles[entryRef] = true
					if _, deferred := deferredSecurity[entryRef]; deferred {
						delete(deferredSecurity, entryRef)
						if !queuedReprocess[entryRef] {
							queuedReprocess[entryRef] = true
							reprocess = append(reprocess, entryRef)
						}
					} else if scanned[entryRef] && !scannedEmbedded[entryRef] && !queuedReprocess[entryRef] {
						queuedReprocess[entryRef] = true
						reprocess = append(reprocess, entryRef)
					}
				}
				break
			}
		}
		return nil
	}
	drainEF := func() error {
		for len(efRoots) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			root := efRoots[0]
			efRoots = efRoots[1:]
			if err := markEmbeddedFromEF(root); err != nil {
				return err
			}
		}
		return nil
	}
	if signed {
		return report, finishSigned()
	}
	if err := drainEF(); err != nil {
		return report, err
	}
	for i := 0; i < len(refs) || len(reprocess) > 0; {
		var ref Reference
		allowDefer := true
		if len(reprocess) > 0 {
			ref = reprocess[0]
			reprocess = reprocess[1:]
			delete(queuedReprocess, ref)
			allowDefer = false
		} else {
			if err := progress("scan", i, len(refs)); err != nil {
				return report, err
			}
			ref = refs[i]
			i++
		}
		var value Object
		if lazy := lazyImages[ref]; lazy != nil {
			value = lazy.baseDict
		} else {
			value, err = object(ref)
			if err != nil {
				var secErr *objectSecurityError
				if allowDefer && trackEmbedded && !embeddedFiles[ref] && errors.As(err, &secErr) {
					if _, exists := deferredSecurity[ref]; !exists {
						deferredOrder = append(deferredOrder, ref)
					}
					deferredSecurity[ref] = err
					continue
				}
				return report, err
			}
		}
		scanned[ref] = true
		if embeddedFiles[ref] {
			scannedEmbedded[ref] = true
		}
		if err = collect(value); err != nil {
			return report, err
		}
		if signed {
			if !originalCache[ref] {
				r.cache.delete(ref)
			}
			return report, finishSigned()
		}
		if err = drainEF(); err != nil {
			return report, err
		}
		if stream, ok := value.(*Stream); ok {
			isStream[ref] = true
			metadata[ref] = stream.Dictionary
			streamHashes[ref] = sha256.Sum256(stream.Data)
			streamType, typeErr := resolveObjectType(r, stream.Dictionary["Type"], ref)
			if typeErr != nil {
				return report, typeErr
			}
			if streamType == Name("EmbeddedFile") {
				dataRoots = append(dataRoots, ref)
			}
		} else {
			metadata[ref] = value
		}
		if !originalCache[ref] {
			r.cache.delete(ref)
		}
	}
	for _, ref := range deferredOrder {
		if err, exists := deferredSecurity[ref]; exists {
			return report, err
		}
	}
	for ref := range replacements {
		if !seen[ref] {
			return report, fmt.Errorf("replacement object %d is not reachable", ref.Number)
		}
	}
	for ref := range lazyImages {
		if !seen[ref] {
			return report, fmt.Errorf("replacement object %d is not reachable", ref.Number)
		}
	}
	protecting = true
	for _, root := range maskRoots {
		if err := collect(root); err != nil {
			return report, err
		}
	}
	for i := 0; i < len(maskRefs); i++ {
		if err := progress("scan", i, len(maskRefs)); err != nil {
			return report, err
		}
		var value Object
		if lazy := lazyImages[maskRefs[i]]; lazy != nil {
			value = lazy.baseDict
		} else if cached, ok := metadata[maskRefs[i]]; ok {
			value = cached
		} else {
			value, err = object(maskRefs[i])
			if err != nil {
				return report, err
			}
			if !originalCache[maskRefs[i]] {
				r.cache.delete(maskRefs[i])
			}
		}
		if err := collect(value); err != nil {
			return report, err
		}
	}
	protecting = false
	protectingScale = true
	for _, root := range noDownsampleRoots {
		if err := collect(root); err != nil {
			return report, err
		}
	}
	for i := 0; i < len(noDownsampleRefs); i++ {
		if err := progress("scan", i, len(noDownsampleRefs)); err != nil {
			return report, err
		}
		ref := noDownsampleRefs[i]
		if value, found := metadata[ref]; found {
			if err := collect(value); err != nil {
				return report, err
			}
		}
	}
	protectingScale = false
	preservingData = true
	for _, root := range dataRoots {
		if err := collect(root); err != nil {
			return report, err
		}
	}
	for i := 0; i < len(dataRefs); i++ {
		if err := progress("scan", i, len(dataRefs)); err != nil {
			return report, err
		}
		ref := dataRefs[i]
		if replacements[ref] != nil || lazyImages[ref] != nil {
			if _, original := r.xrefEntry(ref.Number); original {
				return report, fmt.Errorf("cannot replace a stream shared with original file data")
			}
		}
		value, found := metadata[ref]
		if !found {
			return report, fmt.Errorf("missing PDF optimization object metadata")
		}
		if err := collect(value); err != nil {
			return report, err
		}
	}
	var imageSizes map[Reference]image.Point
	var fontGlyphs map[Reference][]uint16
	var imageColorResources map[Reference]Dictionary
	var colorConflicts map[Reference]bool
	workers := optimizeWorkers(options.Workers)
	protectedAliases := make(map[Reference]bool)
	for _, key := range []Name{"Root", "Encrypt", "Info"} {
		if ref, ok := trailer[key].(Reference); ok {
			protectedAliases[ref] = true
		}
	}
	if encState == nil && (r.security != nil || trailer["Encrypt"] != nil) {
		out.unencrypted, err = collectUnencryptedRefs(trailer, func(ref Reference) (Object, error) {
			if value, ok := metadata[ref]; ok {
				if isStream[ref] {
					return &Stream{Dictionary: value.(Dictionary)}, nil
				}
				return value, nil
			}
			return object(ref)
		})
		if err != nil {
			return report, err
		}
		for ref := range out.unencrypted {
			protectedAliases[ref] = true
		}
	}
	for ref := range embeddedFiles {
		protectedAliases[ref] = true
	}
	if options.Compression.Mode != CompressionUnchanged {
		if err := progress("compress", 0, 0); err != nil {
			return report, err
		}
		imageSizes, err = r.imageOutputSizes(ctx, options.Compression.ImageDPI())
		if err != nil {
			return report, err
		}
		fontGlyphs, err = r.optimizationFontGlyphs(ctx, metadata, originalCache)
		if err != nil {
			return report, err
		}
		out.aliases, err = r.optimizationAliases(ctx, refs, isStream, metadata, streamHashes, lazyImages, protectedAliases, false)
		if err != nil {
			return report, err
		}
	} else {
		out.aliases, err = r.optimizationAliases(ctx, refs, isStream, metadata, streamHashes, lazyImages, protectedAliases, true)
		if err != nil {
			return report, err
		}
	}
	for ref, canonical := range out.aliases {
		if len(fontGlyphs[canonical]) > 0 && len(fontGlyphs[ref]) > 0 {
			fontGlyphs[canonical] = append(fontGlyphs[canonical], fontGlyphs[ref]...)
			slices.Sort(fontGlyphs[canonical])
			fontGlyphs[canonical] = slices.Compact(fontGlyphs[canonical])
		} else {
			delete(fontGlyphs, canonical)
		}
		delete(fontGlyphs, ref)
		lossless[canonical] = lossless[canonical] || lossless[ref]
		noDownsample[canonical] = noDownsample[canonical] || noDownsample[ref]
		exactData[canonical] = exactData[canonical] || exactData[ref]
		a, b := imageSizes[canonical], imageSizes[ref]
		if imageSizes != nil {
			if a.X == 0 || a.Y == 0 || b.X == 0 || b.Y == 0 {
				imageSizes[canonical] = image.Point{}
			} else {
				imageSizes[canonical] = image.Pt(max(a.X, b.X), max(a.Y, b.Y))
			}
		}
	}
	for ref := range noDownsample {
		if noDownsample[ref] {
			delete(imageSizes, ref)
		}
	}
	for ref := range exactData {
		if exactData[ref] {
			delete(fontGlyphs, ref)
		}
	}
	refs = slices.DeleteFunc(refs, func(ref Reference) bool { return out.aliases[ref].Number != 0 })
	var fontUpdates map[Reference]*Stream
	var fontTags map[Reference]string
	if options.Compression.Mode != CompressionUnchanged {
		fontUpdates, fontTags, err = r.optimizationFontUpdates(ctx, fontGlyphs, originalCache, workers)
		if err != nil {
			return report, err
		}
	}
	ownedSMask := make(map[Reference]Reference)
	ownedHardMask := make(map[Reference]Reference)
	deferredSMask := make(map[Reference]bool)
	smaskCache := make(map[Reference]smaskOptInfo)
	if options.Compression.Mode == CompressionLossy {
		imageColorResources, colorConflicts, err = r.imageDefaultColorResources(ctx, refs, metadata, out.aliases)
		if err != nil {
			return report, err
		}
		refCounts := make(map[Reference]int)
		var countActive map[objectHashNode]struct{}
		var countRefs func(Object)
		countRefs = func(val Object) {
			switch v := val.(type) {
			case Reference:
				if canonical, ok := out.aliases[v]; ok {
					v = canonical
				}
				refCounts[v]++
			case Array:
				if len(v) > 0 {
					key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
					if _, seen := countActive[key]; seen {
						return
					}
					if countActive == nil {
						countActive = make(map[objectHashNode]struct{}, 8)
					}
					countActive[key] = struct{}{}
					defer delete(countActive, key)
				}
				for _, item := range v {
					countRefs(item)
				}
			case Dictionary:
				if len(v) > 0 {
					key := objectHashNode{ptr: dictPointer(v), kind: 2}
					if _, seen := countActive[key]; seen {
						return
					}
					if countActive == nil {
						countActive = make(map[objectHashNode]struct{}, 8)
					}
					countActive[key] = struct{}{}
					defer delete(countActive, key)
				}
				for _, item := range v {
					countRefs(item)
				}
			}
		}
		countRefs(trailer)
		for _, ref := range refs {
			countRefs(metadata[ref])
		}
		for _, ref := range refs {
			if !isStream[ref] || lossless[ref] || colorConflicts[ref] || exactData[ref] || protectedAliases[ref] || lazyImages[ref] != nil || replacements[ref] != nil || fontUpdates[ref] != nil {
				continue
			}
			dict, ok := metadata[ref].(Dictionary)
			if !ok || dict["Subtype"] != Name("Image") || dict["SMask"] == nil {
				continue
			}
			var ownedSMaskRef Reference
			if smaskRef, ok := dict["SMask"].(Reference); ok {
				if canonical, aliased := out.aliases[smaskRef]; aliased {
					smaskRef = canonical
				}
				if smaskRef != ref && isStream[smaskRef] && refCounts[smaskRef] == 1 && !exactData[smaskRef] && lazyImages[smaskRef] == nil && replacements[smaskRef] == nil && fontUpdates[smaskRef] == nil {
					if smaskDict, ok := metadata[smaskRef].(Dictionary); ok && smaskDict["Subtype"] == Name("Image") && smaskDict["SMask"] == nil {
						ownedSMask[ref] = smaskRef
						deferredSMask[smaskRef] = true
						ownedSMaskRef = smaskRef
					}
				}
			}
			if maskRef, ok := dict["Mask"].(Reference); ok {
				if canonical, aliased := out.aliases[maskRef]; aliased {
					maskRef = canonical
				}
				if maskRef != ref && maskRef != ownedSMaskRef && !deferredSMask[maskRef] && isLiveRef(maskRef) && refCounts[maskRef] == 1 && !protectedAliases[maskRef] && !exactData[maskRef] && lazyImages[maskRef] == nil && replacements[maskRef] == nil && fontUpdates[maskRef] == nil {
					ownedHardMask[ref] = maskRef
					deferredSMask[maskRef] = true
				}
			}
		}
	}
	slices.SortFunc(refs, compareReference)
	filteredRefs := refs[:0]
	for i := 0; i < len(refs); {
		j := i + 1
		for j < len(refs) && refs[j].Number == refs[i].Number {
			j++
		}
		liveCount := 0
		var liveRef Reference
		for _, candidate := range refs[i:j] {
			if isLiveRef(candidate) {
				liveCount++
				liveRef = candidate
			}
		}
		if liveCount > 1 {
			return report, fmt.Errorf("conflicting PDF object generations")
		}
		if liveCount == 1 {
			filteredRefs = append(filteredRefs, liveRef)
		}
		i = j
	}
	refs = filteredRefs
	maxID := int64(0)
	for _, ref := range refs {
		maxID = max(maxID, ref.Number)
	}
	limit := int64(math.MaxInt64) - int64(len(lazyImages)) - int64(len(refs)/32) - 1024
	if maxID > limit {
		return report, fmt.Errorf("PDF object number exceeds output limit")
	}
	r.xrefTableView().forEach(func(id int64, _ xrefEntry) bool {
		if id > maxID && id <= limit {
			maxID = id
		}
		return true
	})
	slices.Sort(danglingIDs)
	for _, id := range danglingIDs {
		if id > maxID && id <= maxID+1<<20 && id <= limit {
			maxID = id
		}
	}
	var pageTreeOverrides map[Reference]Object
	if balanced, treeErr := buildBalancedPageTree(ctx, trailer, refs, isStream, metadata, out.aliases, &maxID); treeErr != nil {
		return report, treeErr
	} else if balanced != nil {
		pageTreeOverrides = balanced.overrides
		if len(balanced.removed) != 0 {
			refs = slices.DeleteFunc(refs, func(ref Reference) bool { return balanced.removed[ref] })
		}
		refs = append(refs, balanced.added...)
	}
	report.Objects = len(refs)
	infoRef, _ := trailer["Info"].(Reference)
	var newInfo Dictionary
	if options.Creator != "" || len(information) != 0 {
		value, resolveErr := r.Resolve(trailer["Info"])
		if resolveErr != nil {
			return report, resolveErr
		}
		if dict, ok := value.(Dictionary); ok {
			newInfo = maps.Clone(dict)
		} else {
			newInfo = Dictionary{}
		}
		if options.Creator != "" {
			encoded := []byte{0xfe, 0xff}
			for _, unit := range utf16.Encode([]rune(options.Creator)) {
				encoded = binary.BigEndian.AppendUint16(encoded, unit)
			}
			newInfo["Creator"], newInfo["Producer"] = String(encoded), String(encoded)
		}
		if infoRef.Number == 0 || !isLiveRef(infoRef) {
			maxID++
			infoRef = Reference{Number: maxID}
			refs = append(refs, infoRef)
			report.Objects++
			trailer["Info"] = infoRef
		}
	}
	var encryptRef Reference
	if encState != nil {
		maxID++
		encryptRef = Reference{Number: maxID}
		trailer["Encrypt"] = encryptRef
		if out.unencrypted == nil {
			out.unencrypted = make(map[Reference]bool, 1)
		}
		out.unencrypted[encryptRef] = true
		report.Objects++
	}
	out.live = make(map[Reference]bool, len(refs)+len(lazyImages)+1)
	for _, ref := range refs {
		out.live[ref] = true
	}
	if encryptRef.Number != 0 {
		out.live[encryptRef] = true
	}
	version := r.Version
	if newInfo != nil && version < "1.2" {
		version = "1.2"
	}
	for _, value := range replacements {
		if dict, ok := value.(Dictionary); ok {
			if dict["Subtype"] == Name("Movie") {
				version = max(version, "1.2")
			}
			if dict["Subtype"] == Name("Screen") || dict["Type"] == Name("Rendition") {
				version = max(version, "1.5")
			}
			if dict["Type"] == Name("Filespec") && dict["UF"] != nil {
				version = max(version, "1.7")
			}
			if title, ok := dict["Title"].(String); ok && bytes.HasPrefix(title, []byte{0xfe, 0xff}) && version < "1.2" {
				version = "1.2"
			}
			dest, _ := dict["Dest"].(Array)
			for _, key := range []Name{"A", "OpenAction"} {
				if key == "A" && dict["Subtype"] == Name("Movie") {
					continue
				}
				if _, ok := dict[key].(Dictionary); !ok {
					continue
				}
				required, err := r.navigationVersion(ctx, dict[key])
				if err != nil {
					return report, err
				}
				version = max(version, required)
			}
			pageVersion, err := r.pageActionVersion(ctx, dict)
			if err != nil {
				return report, err
			}
			version = max(version, pageVersion)
			if action, ok := dict["A"].(Dictionary); ok && action["S"] == Name("GoTo") {
				dest, _ = action["D"].(Array)
			}
			if len(dest) >= 2 && version < "1.1" && (dest[1] == Name("FitB") || dest[1] == Name("FitBH") || dest[1] == Name("FitBV")) {
				version = "1.1"
			}
		}
		if dict, ok := value.(Dictionary); ok && dict["Subtype"] == Name("Link") && dict["QuadPoints"] != nil && version < "1.6" {
			version = "1.6"
		}
		if stream, ok := value.(*Stream); ok {
			if stream.Dictionary["SMask"] != nil && version < "1.4" {
				version = "1.4"
			}
			if stream.Dictionary["BitsPerComponent"] == Integer(16) && version < "1.5" {
				version = "1.5"
			}
			version = max(version, r.streamFilterVersion(stream.Dictionary))
		}
	}
	for ref := range isStream {
		if dict, ok := metadata[ref].(Dictionary); ok {
			version = max(version, r.streamFilterVersion(dict))
		}
	}
	for _, stream := range fontUpdates {
		if stream != nil {
			version = max(version, r.streamFilterVersion(stream.Dictionary))
		}
	}
	if len(lazyImages) > 0 && version < "1.2" {
		version = "1.2"
	}
	if options.Compression.Mode != CompressionUnchanged && len(isStream) > 0 && version < "1.2" {
		version = "1.2"
	}
	if options.AllowVersionUpgrade && options.Compression.Mode != CompressionUnchanged && version < "1.5" {
		version = "1.5"
	}
	version, err = replacementImageVersion(ctx, version, lazyImages)
	if err != nil {
		return report, err
	}
	if encState != nil && encState.pdfVersion > version {
		version = encState.pdfVersion
	}
	if !validPDFVersion(version) {
		return report, fmt.Errorf("invalid PDF output version %q", version)
	}
	if _, err := fmt.Fprintf(out, "%%PDF-%s\n%%\xE2\xE3\xCF\xD3\n", version); err != nil {
		return report, err
	}
	streamCompressLevel := optimizationFlateLevel(options.Compression)
	type entry struct {
		kind       byte
		position   int64
		generation int64
	}
	entries := map[int64]entry{0: {0, 0, 65535}}
	packed := version >= "1.5" && (out.security == nil || out.security.stringFilter == out.security.streamFilter)
	var group []Reference
	var values [][]byte
	groupSize := 0
	writeObject := func(ref Reference, value Object) error {
		entries[ref.Number] = entry{1, out.count, ref.Generation}
		out.scratch = strconv.AppendInt(out.scratch, ref.Number, 10)
		out.scratch = append(out.scratch, ' ')
		out.scratch = strconv.AppendInt(out.scratch, ref.Generation, 10)
		out.scratch = append(out.scratch, " obj\n"...)
		if err := out.appendObject(value, ref, true); err != nil {
			out.resetScratch()
			return err
		}
		out.scratch = append(out.scratch, "\nendobj\n"...)
		return out.flushScratch()
	}
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		var header, body bytes.Buffer
		for i, ref := range group {
			header.Write(strconv.AppendInt(header.AvailableBuffer(), ref.Number, 10))
			header.WriteByte(' ')
			header.Write(strconv.AppendInt(header.AvailableBuffer(), int64(body.Len()), 10))
			header.WriteByte(' ')
			body.Write(values[i])
			body.WriteByte('\n')
		}
		first := header.Len()
		header.Write(body.Bytes())
		data, err := compressPDFBytesLevel(ctx, header.Bytes(), streamCompressLevel)
		if err != nil {
			return err
		}
		maxID++
		ref := Reference{Number: maxID}
		for i, item := range group {
			entries[item.Number] = entry{2, ref.Number, int64(i)}
		}
		stream := &Stream{Dictionary: Dictionary{"Type": Name("ObjStm"), "N": Integer(len(group)), "First": Integer(first), "Filter": Name("FlateDecode")}, Data: data}
		err = writeObject(ref, stream)
		group, values = nil, nil
		groupSize = 0
		return err
	}
	lookupSMaskInfo := func(smaskVal Object) (smaskOptInfo, error) {
		var info smaskOptInfo
		var seenMask map[Reference]bool
		var chainRefs []Reference
		cur := smaskVal
		for {
			if err := ctx.Err(); err != nil {
				return info, err
			}
			sRef, isRef := cur.(Reference)
			if !isRef {
				break
			}
			if canonical, aliased := out.aliases[sRef]; aliased {
				sRef = canonical
			}
			if cachedInfo, ok := smaskCache[sRef]; ok {
				for _, rRef := range chainRefs {
					smaskCache[rRef] = cachedInfo
				}
				return cachedInfo, nil
			}
			if seenMask[sRef] {
				info.hasMatte = true
				return info, nil
			}
			if seenMask == nil {
				seenMask = make(map[Reference]bool)
			}
			seenMask[sRef] = true
			chainRefs = append(chainRefs, sRef)
			sObj, sErr := object(sRef)
			if !originalCache[sRef] {
				r.cache.delete(sRef)
			}
			if sErr != nil {
				if isFatalOptimizationReadError(ctx, sErr) {
					return info, sErr
				}
				info.hasMatte = true
				return info, nil
			}
			cur = sObj
		}
		sStream, ok := cur.(*Stream)
		if !ok || sStream == nil {
			info.hasMatte = true
			return info, nil
		}
		opaque, sCheckErr := r.isSMaskOpaque(ctx, sStream)
		if sCheckErr != nil {
			return info, sCheckErr
		}
		info.opaque = opaque
		if !info.opaque {
			matteVal, matteErr := r.optimizationValue(sStream.Dictionary["Matte"])
			if matteErr != nil {
				if isFatalOptimizationReadError(ctx, matteErr) {
					return info, matteErr
				}
				info.hasMatte = true
			} else if matteVal != nil {
				info.hasMatte = true
			}
		}
		for _, rRef := range chainRefs {
			smaskCache[rRef] = info
		}
		return info, nil
	}
	buildStreamJob := func(ref Reference) (*streamOptJob, error) {
		if deferredSMask[ref] {
			return nil, nil
		}
		lazy := lazyImages[ref]
		if lazy == nil && (!isStream[ref] || options.Compression.Mode == CompressionUnchanged || fontUpdates[ref] != nil) {
			return nil, nil
		}
		compression := options.Compression
		if lossless[ref] || colorConflicts[ref] {
			compression.Mode = CompressionLossless
		}
		job := &streamOptJob{
			ref:            ref,
			embedded:       embeddedFiles[ref],
			lazy:           lazy,
			compression:    compression,
			mode:           options.Compression.Mode,
			exactData:      exactData[ref],
			allowJBIG2:     version >= "1.4",
			size:           imageSizes[ref],
			colorResources: imageColorResources[ref],
		}
		if lazy == nil {
			if rep, ok := replacements[ref]; ok {
				if s, ok := rep.(*Stream); ok {
					job.stream = s
				} else {
					return nil, nil
				}
			}
			if hardMaskRef, hasHard := ownedHardMask[ref]; hasHard && compression.Mode == CompressionLossy {
				job.ownedHardMaskRef = hardMaskRef
			}
			if smaskRef, hasOwned := ownedSMask[ref]; hasOwned && compression.Mode == CompressionLossy {
				job.ownedMaskRef = smaskRef
				if rep, ok := replacements[smaskRef]; ok {
					job.ownedMaskObj = rep
				}
			} else if compression.Mode == CompressionLossy && !exactData[ref] {
				if dict, ok := metadata[ref].(Dictionary); ok && dict["SMask"] != nil && dict["Subtype"] == Name("Image") {
					info, infoErr := lookupSMaskInfo(dict["SMask"])
					if infoErr != nil {
						return nil, infoErr
					}
					job.hasSMaskInfo = true
					job.smaskInfo = info
				}
			}
		}
		return job, nil
	}
	useParallel := workers > 1 && (options.Compression.Mode != CompressionUnchanged || len(lazyImages) > 1)
	var workCtx context.Context
	var workCancel context.CancelFunc
	var taskCh chan *streamOptJob
	var wg sync.WaitGroup
	var pendingJobs map[int]*streamOptJob
	var firstErrOnce sync.Once
	var firstErr atomic.Pointer[error]
	prefetchCursor := 0
	windowLimit := workers * 2
	if useParallel {
		origWarning := r.warning
		sharedWarning := syncWarning(origWarning)
		r.warning = sharedWarning
		wasShared := false
		wasUnshared := false
		if r.cache != nil {
			wasUnshared = r.cache.unshared.Swap(false)
			wasShared = r.cache.shared.Swap(true)
		}
		r.ensureShared()
		workCtx, workCancel = context.WithCancel(withInnerWorkers(ctx, 1))
		taskCh = make(chan *streamOptJob, windowLimit)
		pendingJobs = make(map[int]*streamOptJob, windowLimit)
		wg.Add(workers)
		for range workers {
			wr := r.workerReader(sharedWarning)
			go func() {
				defer wg.Done()
				defer wr.clearSecurityKey()
				for job := range taskCh {
					wr.executeStreamJob(workCtx, job)
					if job.err != nil {
						if ctx.Err() == nil && !errors.Is(job.err, context.Canceled) {
							errCopy := job.err
							firstErrOnce.Do(func() { firstErr.Store(&errCopy) })
						}
						workCancel()
					}
					close(job.done)
				}
			}()
		}
		defer func() {
			workCancel()
			close(taskCh)
			wg.Wait()
			if r.cache != nil && !wasShared {
				r.cache.shared.Store(false)
				if wasUnshared {
					r.cache.unshared.Store(true)
				}
			}
			r.warning = origWarning
			r.cache.pruneObjectsIfOver(originalCache, 0)
		}()
	}
	fillPrefetch := func(current int) error {
		if !useParallel {
			return nil
		}
		if prefetchCursor < current {
			prefetchCursor = current
		}
		scanLimit := min(len(refs), current+windowLimit*8)
		for len(pendingJobs) < windowLimit && prefetchCursor < scanLimit {
			idx := prefetchCursor
			prefetchCursor++
			job, jobErr := buildStreamJob(refs[idx])
			if jobErr != nil {
				return jobErr
			}
			if job == nil {
				continue
			}
			job.done = make(chan struct{})
			pendingJobs[idx] = job
			taskCh <- job
		}
		return nil
	}
	plain := pdfOutput{
		ctx:           out.ctx,
		reader:        out.reader,
		unencrypted:   out.unencrypted,
		embeddedFiles: out.embeddedFiles,
		aliases:       out.aliases,
		live:          out.live,
	}
	for i, ref := range refs {
		if err := progress("write", i, len(refs)); err != nil {
			return report, err
		}
		if deferredSMask[ref] {
			continue
		}
		if err := fillPrefetch(i); err != nil {
			return report, err
		}
		var value Object
		var maskStream *Stream
		var maskRef Reference
		var ownedMaskOut Object
		var ownedMaskRef Reference
		var ownedHardMaskOut Object
		var ownedHardMaskRef Reference
		var job *streamOptJob
		resolved := false
		if pending, ok := pendingJobs[i]; ok {
			delete(pendingJobs, i)
			if err := fillPrefetch(i + 1); err != nil {
				return report, err
			}
			<-pending.done
			if pending.err != nil {
				err := pending.err
				if errors.Is(err, context.Canceled) && ctx.Err() == nil {
					if root := firstErr.Load(); root != nil {
						err = *root
					}
				}
				return report, err
			}
			job = pending
		} else if ref == infoRef && newInfo != nil {
			value = newInfo
			resolved = true
		} else if override, ok := pageTreeOverrides[ref]; ok {
			value = override
			resolved = true
		} else if !useParallel {
			var jobErr error
			job, jobErr = buildStreamJob(ref)
			if jobErr != nil {
				return report, jobErr
			}
			if job != nil {
				r.executeStreamJob(withInnerWorkers(ctx, workers), job)
				if job.err != nil {
					return report, job.err
				}
			}
		}
		if job != nil {
			value = job.outValue
			maskStream = job.outLazyMask
			ownedMaskOut = job.outOwnedMask
			if job.ownedMaskRef.Number > 0 {
				if job.droppedSMask {
					delete(out.live, job.ownedMaskRef)
					report.Objects--
				} else {
					ownedMaskRef = job.ownedMaskRef
				}
				if !originalCache[job.ownedMaskRef] {
					r.cache.delete(job.ownedMaskRef)
				}
			}
			if job.ownedHardMaskRef.Number > 0 {
				if job.droppedSMask {
					delete(out.live, job.ownedHardMaskRef)
					report.Objects--
				} else {
					ownedHardMaskRef = job.ownedHardMaskRef
					ownedHardMaskOut = job.outOwnedHardMask
				}
				if !originalCache[job.ownedHardMaskRef] {
					r.cache.delete(job.ownedHardMaskRef)
				}
			}
			if maskStream != nil {
				maxID++
				maskRef = Reference{Number: maxID}
				out.live[maskRef] = true
				if mainStream, ok := value.(*Stream); ok {
					updated := *mainStream
					updated.Dictionary = maps.Clone(mainStream.Dictionary)
					updated.Dictionary["SMask"] = maskRef
					value = &updated
				}
			}
			resolved = true
		} else if !resolved {
			if optimized := fontUpdates[ref]; optimized != nil {
				value = optimized
			} else if !isStream[ref] {
				if cached, ok := metadata[ref]; ok {
					value = cached
				} else {
					value, err = object(ref)
					if err != nil {
						return report, err
					}
				}
			} else {
				value, err = object(ref)
				if err != nil {
					return report, err
				}
			}
		}
		if _, isStreamVal := value.(*Stream); isStreamVal && (job != nil || !resolved) {
			report.Streams++
			if options.Compression.Mode != CompressionUnchanged {
				if err := progress("compress", report.Streams, 0); err != nil {
					return report, err
				}
			}
		}
		value = r.optimizedFontNames(value, fontTags, out.aliases)
		if _, stream := value.(*Stream); packed && !stream && ref.Generation == 0 && !out.unencrypted[ref] {
			plain.resetScratch()
			if err := plain.appendObject(value, ref, false); err != nil {
				return report, err
			}
			group = append(group, ref)
			values = append(values, bytes.Clone(plain.scratch))
			groupSize += len(plain.scratch)
			plain.resetScratch()
			if len(group) >= 100 || groupSize >= 1<<20 {
				if err := flush(); err != nil {
					return report, err
				}
			}
		} else if err := writeObject(ref, value); err != nil {
			return report, err
		}
		if ownedMaskRef.Number > 0 {
			if err := writeObject(ownedMaskRef, ownedMaskOut); err != nil {
				return report, err
			}
			if _, isMaskStream := ownedMaskOut.(*Stream); isMaskStream {
				report.Streams++
				if options.Compression.Mode != CompressionUnchanged {
					if err := progress("compress", report.Streams, 0); err != nil {
						return report, err
					}
				}
			}
		}
		if ownedHardMaskRef.Number > 0 {
			if err := writeObject(ownedHardMaskRef, ownedHardMaskOut); err != nil {
				return report, err
			}
			if _, isMaskStream := ownedHardMaskOut.(*Stream); isMaskStream {
				report.Streams++
				if options.Compression.Mode != CompressionUnchanged {
					if err := progress("compress", report.Streams, 0); err != nil {
						return report, err
					}
				}
			}
		}
		if maskStream != nil {
			if err := writeObject(maskRef, maskStream); err != nil {
				return report, err
			}
			report.Objects++
			report.Streams++
			if options.Compression.Mode != CompressionUnchanged {
				if err := progress("compress", report.Streams, 0); err != nil {
					return report, err
				}
			}
		}
		if !originalCache[ref] && (!useParallel || !isStream[ref]) {
			r.cache.delete(ref)
		}
		if useParallel && (i&127 == 127) {
			r.cache.pruneObjectsIfOver(originalCache, 1024)
		}
	}
	if err := flush(); err != nil {
		return report, err
	}
	if encState != nil {
		if err := writeObject(encryptRef, encState.encryptDict); err != nil {
			return report, err
		}
	}
	offset := out.count
	if packed {
		maxID++
		entries[maxID] = entry{1, offset, 0}
		ids := slices.Sorted(maps.Keys(entries))
		maxPos, maxGen := uint64(0), uint64(0)
		for _, id := range ids {
			item := entries[id]
			if uint64(item.position) > maxPos {
				maxPos = uint64(item.position)
			}
			if uint64(item.generation) > maxGen {
				maxGen = uint64(item.generation)
			}
		}
		offsetBytes := max(1, minUintBytes(maxPos))
		genBytes := max(1, minUintBytes(maxGen))
		stride := 1 + offsetBytes + genBytes
		index := Array{}
		var data bytes.Buffer
		data.Grow(len(ids) * (stride + 1))
		curr := make([]byte, stride)
		prev := make([]byte, stride)
		row := make([]byte, stride+1)
		row[0] = 2
		for i := 0; i < len(ids); {
			j := i + 1
			for j < len(ids) && ids[j] == ids[j-1]+1 {
				j++
			}
			index = append(index, Integer(ids[i]), Integer(j-i))
			for _, id := range ids[i:j] {
				item := entries[id]
				curr[0] = item.kind
				putBigEndianBytes(curr[1:1+offsetBytes], uint64(item.position))
				putBigEndianBytes(curr[1+offsetBytes:stride], uint64(item.generation))
				for k := range stride {
					row[k+1] = curr[k] - prev[k]
				}
				copy(prev, curr)
				data.Write(row)
			}
			i = j
		}
		trailer["Type"], trailer["W"], trailer["Index"], trailer["Size"] = Name("XRef"), Array{Integer(1), Integer(offsetBytes), Integer(genBytes)}, index, Integer(maxID+1)
		encoded, err := compressPDFBytesLevel(ctx, data.Bytes(), streamCompressLevel)
		if err != nil {
			return report, err
		}
		trailer["Filter"] = Name("FlateDecode")
		trailer["DecodeParms"] = Dictionary{"Predictor": Integer(12), "Columns": Integer(stride)}
		if err := writeObject(Reference{Number: maxID}, &Stream{Dictionary: trailer, Data: encoded}); err != nil {
			return report, err
		}
	} else {
		ids := slices.Sorted(maps.Keys(entries))
		var xrefBuf bytes.Buffer
		xrefBuf.Grow(4096)
		flushXref := func() error {
			if xrefBuf.Len() == 0 {
				return nil
			}
			_, err := out.Write(xrefBuf.Bytes())
			xrefBuf.Reset()
			return err
		}
		var line [20]byte
		if maxID+1 > max(int64(len(entries))*4+1024, 65536) {
			if _, err := io.WriteString(out, "xref\n0 1\n0000000000 65535 f \n"); err != nil {
				return report, err
			}
			for i := 1; i < len(ids); {
				j := i + 1
				for j < len(ids) && ids[j] == ids[j-1]+1 {
					j++
				}
				xrefBuf.Write(strconv.AppendInt(xrefBuf.AvailableBuffer(), ids[i], 10))
				xrefBuf.WriteByte(' ')
				xrefBuf.Write(strconv.AppendInt(xrefBuf.AvailableBuffer(), int64(j-i), 10))
				xrefBuf.WriteByte('\n')
				for k := i; k < j; k++ {
					if k&4095 == 0 {
						if err := ctx.Err(); err != nil {
							return report, err
						}
					}
					item := entries[ids[k]]
					if item.position > 9999999999 {
						return report, fmt.Errorf("PDF cross-reference offset exceeds classic limit")
					}
					formatLegacyXRefEntry(&line, uint64(item.position), uint32(item.generation), true)
					xrefBuf.Write(line[:])
					if xrefBuf.Len() >= 4096 {
						if err := flushXref(); err != nil {
							return report, err
						}
					}
				}
				i = j
			}
		} else {
			if _, err := fmt.Fprintf(out, "xref\n0 %d\n", maxID+1); err != nil {
				return report, err
			}
			freeNext := func(after int64, idx int) int64 {
				cand := after + 1
				for idx < len(ids) && ids[idx] < cand {
					idx++
				}
				for idx < len(ids) && ids[idx] == cand {
					cand++
					idx++
				}
				if cand > maxID {
					return 0
				}
				return cand
			}
			idx := 1
			for id := int64(0); id <= maxID; id++ {
				if id&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return report, err
					}
				}
				if id == 0 {
					formatLegacyXRefEntry(&line, uint64(freeNext(0, 1)), 65535, false)
					xrefBuf.Write(line[:])
				} else if idx < len(ids) && ids[idx] == id {
					item := entries[id]
					idx++
					if item.position > 9999999999 {
						return report, fmt.Errorf("PDF cross-reference offset exceeds classic limit")
					}
					formatLegacyXRefEntry(&line, uint64(item.position), uint32(item.generation), true)
					xrefBuf.Write(line[:])
				} else {
					formatLegacyXRefEntry(&line, uint64(freeNext(id, idx)), 65535, false)
					xrefBuf.Write(line[:])
				}
				if xrefBuf.Len() >= 4096 {
					if err := flushXref(); err != nil {
						return report, err
					}
				}
			}
		}
		if err := flushXref(); err != nil {
			return report, err
		}
		trailer["Size"] = Integer(maxID + 1)
		if _, err := io.WriteString(out, "trailer\n"); err != nil {
			return report, err
		}
		if err := out.object(trailer, Reference{}, false); err != nil {
			return report, err
		}
	}
	out.scratch = append(out.scratch, "\nstartxref\n"...)
	out.scratch = strconv.AppendInt(out.scratch, offset, 10)
	out.scratch = append(out.scratch, "\n%%EOF\n"...)
	if err := out.flushScratch(); err != nil {
		return report, err
	}
	if err := flushOutput(); err != nil {
		return report, err
	}
	return report, progress("write", len(refs), len(refs))
}

// clearSecurityKey 安全擦除工作阅读器克隆的文件加密主密钥
func (r *Reader) clearSecurityKey() {
	if r != nil && r.security != nil {
		clear(r.security.key)
	}
}

// workerReader 创建共享底层数据与安全缓存的工作阅读器副本，共享无锁xref快照并固定解码并发为1以防竞态与过度订阅
// 入参: warning 并发安全的警告回调
// 返回: *Reader 独立工作阅读器
func (r *Reader) workerReader(warning func(Diagnostic)) *Reader {
	owner := r.owner
	if owner == nil {
		owner = r
	}
	var security *standardSecurity
	if r.security != nil {
		copied := *r.security
		copied.key = bytes.Clone(r.security.key)
		security = &copied
	}
	return &Reader{
		Version:         r.Version,
		Trailer:         r.Trailer,
		source:          r.source,
		size:            r.size,
		originalSource:  r.originalSource,
		originalSize:    r.originalSize,
		xref:            r.xrefTableView(),
		xrefData:        r.xrefData,
		shared:          r.shared,
		cache:           r.cache,
		loading:         make(map[Reference]bool),
		deviceProfile:   r.deviceProfile,
		security:        security,
		warning:         warning,
		decodeWorkers:   1,
		cachePolicy:     r.cachePolicy,
		jbig2Globals:    r.jbig2Globals,
		owner:           owner,
		ownerHasWarning: r.rootHasWarning(),
	}
}

// executeStreamJob 在独占阅读器实例中执行单个流或延迟图像的编码与压缩优化
// 入参: ctx 取消上下文, job 待执行任务
func (r *Reader) executeStreamJob(ctx context.Context, job *streamOptJob) {
	if err := ctx.Err(); err != nil {
		job.err = err
		return
	}
	defer func() {
		if job.ownedHardMaskRef.Number == 0 || job.droppedSMask || job.err != nil {
			return
		}
		if err := ctx.Err(); err != nil {
			job.err = err
			return
		}
		hardObj, hardErr := r.Object(job.ownedHardMaskRef)
		if hardErr != nil {
			job.err = hardErr
			return
		}
		if hardStream, ok := hardObj.(*Stream); ok {
			hardComp := job.compression
			hardComp.Mode = CompressionLossless
			optHard, optErr := r.optimizeStreamSizeWithJBIG2(ctx, hardStream, hardComp, image.Point{}, nil, false, job.allowJBIG2)
			if optErr != nil {
				job.err = optErr
				return
			}
			job.outOwnedHardMask = optHard
		} else {
			job.outOwnedHardMask = hardObj
		}
	}()
	var stream *Stream
	var maskStream *Stream
	if job.lazy != nil {
		var err error
		stream, maskStream, err = encodeReplacementImage(ctx, job.lazy)
		if err != nil {
			job.err = err
			return
		}
		if maskStream != nil {
			stream.Dictionary["SMask"] = maskStream
		}
	} else if job.stream != nil {
		stream = job.stream
	} else {
		val, err := r.object(job.ref, job.embedded)
		if err != nil {
			job.err = err
			return
		}
		var ok bool
		stream, ok = val.(*Stream)
		if !ok {
			job.outValue = val
			return
		}
	}
	if job.mode == CompressionUnchanged {
		job.outValue = stream
		job.outLazyMask = maskStream
		return
	}
	var value Object = stream
	var err error
	if job.exactData {
		value, err = r.optimizeDataStreamLevel(ctx, stream, optimizationFlateLevel(job.compression))
	} else if maskStream != nil && job.compression.Mode == CompressionLossy {
		optMain, optSMask, dropped, optErr := r.optimizeStreamWithOwnedSMaskWithJBIG2(ctx, stream, maskStream, job.compression, job.size, job.colorResources, job.allowJBIG2)
		if optErr != nil {
			job.err = optErr
			return
		}
		value = optMain
		if dropped {
			maskStream = nil
		} else {
			maskStream = optSMask
		}
		job.outValue = value
		job.outLazyMask = maskStream
		return
	} else if job.ownedMaskRef.Number > 0 && job.compression.Mode == CompressionLossy {
		smaskObj := job.ownedMaskObj
		if smaskObj == nil {
			smaskObj, err = r.Object(job.ownedMaskRef)
			if err != nil {
				job.err = err
				return
			}
		}
		if smaskStream, ok := smaskObj.(*Stream); ok {
			optMain, optSMask, dropped, optErr := r.optimizeStreamWithOwnedSMaskWithJBIG2(ctx, stream, smaskStream, job.compression, job.size, job.colorResources, job.allowJBIG2)
			if optErr != nil {
				job.err = optErr
				return
			}
			job.outValue = optMain
			job.droppedSMask = dropped
			if !dropped {
				job.outOwnedMask = optSMask
			}
			return
		}
		job.outValue = stream
		job.outOwnedMask = smaskObj
		return
	} else if job.hasSMaskInfo {
		if job.smaskInfo.opaque {
			hasEmbeddedMask, maskErr := r.hasNonZeroSMaskInData(ctx, stream.Dictionary)
			if maskErr != nil {
				job.err = maskErr
				return
			}
			if hasEmbeddedMask {
				losslessComp := job.compression
				losslessComp.Mode = CompressionLossless
				value, err = r.optimizeStreamSizeWithJBIG2(ctx, stream, losslessComp, image.Point{}, job.colorResources, false, job.allowJBIG2)
			} else {
				stripped := *stream
				stripped.Dictionary = maps.Clone(stream.Dictionary)
				delete(stripped.Dictionary, "SMask")
				delete(stripped.Dictionary, "Mask")
				cand, optErr := r.optimizeStreamSizeWithJBIG2(ctx, &stripped, job.compression, job.size, job.colorResources, false, job.allowJBIG2)
				if optErr != nil {
					job.err = optErr
					return
				}
				if pdfStreamByteSize(ctx, cand) < pdfStreamByteSize(ctx, stream) {
					value = cand
					job.droppedSMask = true
				} else {
					value, err = r.optimizeStreamSizeWithJBIG2(ctx, stream, job.compression, image.Point{}, job.colorResources, false, job.allowJBIG2)
				}
			}
		} else if job.smaskInfo.hasMatte {
			losslessComp := job.compression
			losslessComp.Mode = CompressionLossless
			value, err = r.optimizeStreamSizeWithJBIG2(ctx, stream, losslessComp, image.Point{}, job.colorResources, false, job.allowJBIG2)
		} else {
			value, err = r.optimizeStreamSizeWithJBIG2(ctx, stream, job.compression, image.Point{}, job.colorResources, true, job.allowJBIG2)
		}
	} else {
		value, err = r.optimizeStreamSizeWithJBIG2(ctx, stream, job.compression, job.size, job.colorResources, false, job.allowJBIG2)
	}
	if err != nil {
		job.err = err
		return
	}
	if maskStream != nil {
		maskCompression := job.compression
		maskCompression.Mode = CompressionLossless
		optMask, maskErr := r.optimizeStreamSizeWithJBIG2(ctx, maskStream, maskCompression, image.Point{}, nil, false, job.allowJBIG2)
		if maskErr != nil {
			job.err = maskErr
			return
		}
		maskStream = optMask
	}
	job.outValue = value
	job.outLazyMask = maskStream
}

// optimizeStreamSizeWithJBIG2 结合版本约束、压缩等级与像素策略优化单个流，对1-bit图支持JBIG2/CCITT G4/Predictor择小
// 入参: ctx 取消上下文, s 原始流, options 压缩配置, size 像素上限, colorResources 可选默认颜色空间资源, ignoreSMask 是否忽略外部软遮罩, allowJBIG2 是否允许输出JBIG2Decode
// 返回: *Stream 输出流, error 优化错误
func (r *Reader) optimizeStreamSizeWithJBIG2(ctx context.Context, s *Stream, options CompressionOptions, size image.Point, colorResources Dictionary, ignoreSMask, allowJBIG2 bool) (*Stream, error) {
	encoded, err := r.optimizeStreamEncoding(ctx, s, options, size, colorResources, ignoreSMask, allowJBIG2)
	if err != nil {
		return nil, err
	}
	if streamHasFilter(encoded.Dictionary, Name("DCTDecode")) {
		return encoded, nil
	}
	if ew, ok1 := encoded.Dictionary["Width"].(Integer); ok1 {
		if sw, ok2 := s.Dictionary["Width"].(Integer); ok2 && ew < sw {
			return encoded, nil
		}
	}
	if eh, ok1 := encoded.Dictionary["Height"].(Integer); ok1 {
		if sh, ok2 := s.Dictionary["Height"].(Integer); ok2 && eh < sh {
			return encoded, nil
		}
	}
	if options.Mode == CompressionLossy && encoded != s && len(encoded.Data)*4 <= len(s.Data)*3 {
		return encoded, nil
	}
	compacted, err := r.optimizeImagePixelsWithOptions(ctx, s, optimizationFlateLevel(options), allowJBIG2)
	if err != nil {
		return nil, err
	}
	if compacted != s && pdfStreamByteSize(ctx, compacted) < pdfStreamByteSize(ctx, encoded) {
		return compacted, nil
	}
	return encoded, nil
}

// optimizeStreamEncoding 优化通用流和有损图片编码，未变小时返回原始流以保留间接引用
// 入参: ctx 取消上下文, s 原始流, options 压缩配置, size 像素需求, colorResources 可选默认颜色空间资源, ignoreSMask 是否忽略外部软遮罩, allowJBIG2 是否允许输出JBIG2Decode
// 返回: *Stream 输出流, error 编码错误
func (r *Reader) optimizeStreamEncoding(ctx context.Context, s *Stream, options CompressionOptions, size image.Point, colorResources Dictionary, ignoreSMask, allowJBIG2 bool) (*Stream, error) {
	dict, err := r.optimizationImageDictionary(s)
	if err != nil {
		return s, ctx.Err()
	}
	if dict["F"] != nil {
		return s, nil
	}
	filters, params, err := s.filterChain(r)
	if err != nil {
		if isFatalOptimizationReadError(ctx, err) {
			return nil, err
		}
		return s, ctx.Err()
	}
	if len(filters) > 1 && (filters[len(filters)-1] == Name("DCTDecode") || filters[len(filters)-1] == Name("JPXDecode") || filters[len(filters)-1] == Name("JXLDecode")) {
		inner, err := r.unwrapImageStream(ctx, s, filters, params)
		if err != nil {
			return nil, err
		}
		if inner != nil {
			optimized, err := r.optimizeStreamSizeWithJBIG2(ctx, inner, options, size, colorResources, ignoreSMask, allowJBIG2)
			if err != nil {
				return nil, err
			}
			if pdfStreamByteSize(ctx, optimized) < pdfStreamByteSize(ctx, s) {
				return optimized, nil
			}
		}
	}
	if len(filters) == 1 && filters[0] == Name("JPXDecode") && dict["Subtype"] == Name("Image") {
		return r.optimizeJPXImage(ctx, s, options, size, colorResources, ignoreSMask)
	}
	if len(filters) == 1 && filters[0] == Name("JXLDecode") && dict["Subtype"] == Name("Image") {
		return r.optimizeJXLImage(ctx, s, options, size, colorResources, ignoreSMask)
	}
	if len(filters) == 1 && filters[0] == Name("DCTDecode") {
		dctParams, _ := params[0].(Dictionary)
		return r.optimizePDFDCTImage(ctx, s, dict, dctParams, options, size, colorResources, ignoreSMask)
	}
	if options.Mode == CompressionLossy && dict["Subtype"] == Name("Image") {
		cand, err := r.optimizePDFPixelImage(ctx, s, dict, filters, params, options, size, colorResources, ignoreSMask)
		if err != nil {
			return nil, err
		}
		if cand != nil {
			return cand, nil
		}
	}
	return r.optimizeDataStreamLevel(ctx, s, optimizationFlateLevel(options))
}

// optimizeDataStreamLevel 按指定Flate级别优化通用流编码，支持剥离ASCII包装的Flate流并保留原始未优化流
// 入参: ctx 取消上下文, s 原始流, level zlib压缩级别
// 返回: *Stream 输出流, error 取消或编码错误
func (r *Reader) optimizeDataStreamLevel(ctx context.Context, s *Stream, level int) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.Dictionary["F"] != nil {
		return s, nil
	}
	filters, params, err := s.filterChain(r)
	if err != nil {
		return s, ctx.Err()
	}
	if len(filters) > 0 && filters[0] == Name("FlateDecode") {
		if s.compressed {
			return s, nil
		}
		encoded, e := recompressPDFBytesLevel(ctx, s.Data, level)
		if e != nil {
			return nil, e
		}
		if len(encoded) < len(s.Data) {
			result := *s
			result.Dictionary = maps.Clone(s.Dictionary)
			result.Data = encoded
			return &result, nil
		}
		return s, nil
	}
	if len(filters) == 0 {
		data, e := compressPDFBytesLevel(ctx, s.Data, level)
		if e != nil {
			return nil, e
		}
		if len(data)+40 < len(s.Data) {
			return r.reencodedStream(s, data, Name("FlateDecode"))
		}
		return s, nil
	}
	if len(filters) > 1 && filters[len(filters)-1] == Name("FlateDecode") {
		asciiPrefix := true
		for _, filter := range filters[:len(filters)-1] {
			if filter != Name("ASCII85Decode") && filter != Name("ASCIIHexDecode") {
				asciiPrefix = false
				break
			}
		}
		if asciiPrefix {
			data := s.Data
			decodeOK := true
			for _, filter := range filters[:len(filters)-1] {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				var decodeErr error
				if filter == Name("ASCII85Decode") {
					data, decodeErr = decodeASCII85Context(ctx, data, nil)
				} else {
					data, decodeErr = decodeASCIIHexContext(ctx, data, nil)
				}
				if decodeErr != nil {
					decodeOK = false
					break
				}
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if decodeOK {
				encoded, e := recompressPDFBytesLevel(ctx, data, level)
				if e != nil {
					return nil, e
				}
				if len(encoded) < len(data) {
					data = encoded
				}
				cand := *s
				cand.Dictionary = maps.Clone(s.Dictionary)
				cand.Data = data
				cand.Dictionary["Filter"] = Name("FlateDecode")
				lastParam := params[len(params)-1]
				if lastParam != nil {
					cand.Dictionary["DecodeParms"] = lastParam
				} else {
					delete(cand.Dictionary, "DecodeParms")
				}
				if err := r.applyExplicitCryptFilter(s, &cand); err == nil && pdfStreamByteSize(ctx, &cand) < pdfStreamByteSize(ctx, s) {
					return &cand, nil
				}
			}
			return s, ctx.Err()
		}
	}
	for _, filter := range filters {
		if filter != Name("LZWDecode") && filter != Name("ASCII85Decode") && filter != Name("ASCIIHexDecode") && filter != Name("RunLengthDecode") {
			return s, nil
		}
	}
	data, e := r.DecodeStreamContext(ctx, s)
	if e != nil {
		return s, ctx.Err()
	}
	encoded, e := compressPDFBytesLevel(ctx, data, level)
	if e != nil {
		return nil, e
	}
	if len(encoded)+40 < len(s.Data) {
		return r.reencodedStream(s, encoded, Name("FlateDecode"))
	}
	return s, nil
}

// streamFilterVersion 根据流类型与过滤器链返回所需的最低PDF版本
// 入参: dict 流字典
// 返回: string 最低PDF版本号，无额外要求时为空字符串
func (r *Reader) streamFilterVersion(dict Dictionary) string {
	if dict == nil {
		return ""
	}
	required := ""
	if kind, err := r.Resolve(dict["Type"]); err == nil && (kind == Name("ObjStm") || kind == Name("XRef")) {
		required = max(required, "1.5")
	}
	filterObj, err := r.Resolve(dict["Filter"])
	if err != nil || filterObj == nil {
		return required
	}
	check := func(item Object) {
		resolved, err := r.Resolve(item)
		if err != nil {
			return
		}
		name, ok := resolved.(Name)
		if !ok {
			return
		}
		switch name {
		case "FlateDecode":
			required = max(required, "1.2")
		case "JBIG2Decode":
			required = max(required, "1.4")
		case "JPXDecode":
			required = max(required, "1.5")
		case "BrotliDecode", "JXLDecode":
			required = max(required, "2.0")
		}
	}
	if array, ok := filterObj.(Array); ok {
		for _, item := range array {
			check(item)
		}
	} else {
		check(filterObj)
	}
	return required
}

// applyExplicitCryptFilter 在V4及以上且原流显式声明Crypt时为目标流前置加密过滤器，保持数组扁平
// 入参: source 原始流, dst 目标流
// 返回: error 加密过滤器解析错误
func (r *Reader) applyExplicitCryptFilter(source, dst *Stream) error {
	if !source.decrypted || r.security == nil {
		return nil
	}
	name, explicit, err := r.security.explicitStreamCryptFilter(source, r)
	if err != nil {
		return err
	}
	if explicit {
		cryptParms := Dictionary{"Name": name}
		switch existing := dst.Dictionary["Filter"].(type) {
		case nil:
			dst.Dictionary["Filter"] = Name("Crypt")
			dst.Dictionary["DecodeParms"] = cryptParms
		case Array:
			filters := make(Array, 0, len(existing)+1)
			filters = append(filters, Name("Crypt"))
			filters = append(filters, existing...)
			dst.Dictionary["Filter"] = filters
			parms := make(Array, len(filters))
			parms[0] = cryptParms
			switch existingParms := dst.Dictionary["DecodeParms"].(type) {
			case Array:
				copy(parms[1:], existingParms)
			case Dictionary:
				if len(existing) == 1 {
					parms[1] = existingParms
				}
			}
			dst.Dictionary["DecodeParms"] = parms
		default:
			dst.Dictionary["Filter"] = Array{Name("Crypt"), existing}
			dst.Dictionary["DecodeParms"] = Array{cryptParms, dst.Dictionary["DecodeParms"]}
		}
	}
	return nil
}

// reencodedStream 替换流编码，仅在V4及以上且原流显式声明Crypt时保留加密过滤器
// 入参: source 原始流, data 输出编码, filter 输出过滤器
// 返回: *Stream 输出流, error 加密过滤器解析错误
func (r *Reader) reencodedStream(source *Stream, data []byte, filter Name) (*Stream, error) {
	result := *source
	result.Dictionary = maps.Clone(source.Dictionary)
	result.Data = data
	result.Dictionary["Filter"] = filter
	delete(result.Dictionary, "DecodeParms")
	if err := r.applyExplicitCryptFilter(source, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// encodeLosslessPixels 编码降采样后的线稿，避免JPEG引入边缘振铃
// 入参: ctx 取消上下文, source 待编码属性流, cryptSource 原始加密策略流, img 图片, channels 通道数
// 返回: *Stream 输出流, error 编码错误
func (r *Reader) encodeLosslessPixels(ctx context.Context, source, cryptSource *Stream, img image.Image, channels int) (*Stream, error) {
	b := img.Bounds()
	_, total, err := imageBufferSize(b.Dx(), b.Dy(), channels)
	if err != nil {
		return nil, err
	}
	pixels := make([]byte, total)
	for y := 0; y < b.Dy(); y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for x := 0; x < b.Dx(); x++ {
			c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			i := (y*b.Dx() + x) * channels
			pixels[i] = c.R
			if channels == 3 {
				pixels[i+1], pixels[i+2] = c.G, c.B
			}
		}
	}
	if cryptSource == nil {
		cryptSource = source
	}
	result := *source
	result.Dictionary = maps.Clone(source.Dictionary)
	result.Data = pixels
	result.Dictionary["Width"], result.Dictionary["Height"] = Integer(b.Dx()), Integer(b.Dy())
	delete(result.Dictionary, "Filter")
	delete(result.Dictionary, "DecodeParms")
	result.decrypted = false
	best, err := r.optimizeImagePixels(ctx, &result)
	if err != nil {
		return nil, err
	}
	if best == &result {
		encoded, err := compressPDFBytes(ctx, pixels)
		if err != nil {
			return nil, err
		}
		result.Data = encoded
		result.Dictionary["Filter"] = Name("FlateDecode")
	}
	if err := r.applyExplicitCryptFilter(cryptSource, best); err != nil {
		return nil, err
	}
	if cryptSource.decrypted && r.security != nil {
		best.decrypted = true
	}
	return best, nil
}

// optimizeImagePixels 比较预测编码、精确灰度与索引色，保留颜色解释和透明蒙版
// 入参: ctx 取消上下文, stream 原始图片流
// 返回: *Stream 更小的流, error 取消或编码错误
func (r *Reader) optimizeImagePixels(ctx context.Context, stream *Stream) (*Stream, error) {
	return r.optimizeImagePixelsWithOptions(ctx, stream, zlib.BestCompression, false)
}

// optimizeImagePixelsWithOptions 对1-bit及多比特无损图像尝试PNG Predictor+Flate及JBIG2/CCITT G4择小
// 入参: ctx 取消上下文, stream 原始图片流, level Flate压缩级别, allowJBIG2 是否允许JBIG2Decode输出
// 返回: *Stream 更小的流, error 取消或编码错误
func (r *Reader) optimizeImagePixelsWithOptions(ctx context.Context, stream *Stream, level int, allowJBIG2 bool) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d, err := r.optimizationImageDictionary(stream)
	if err != nil {
		return stream, ctx.Err()
	}
	if d["Subtype"] != Name("Image") || d["F"] != nil {
		return stream, nil
	}
	bpcObj := d["BitsPerComponent"]
	isMask := d["ImageMask"] == Boolean(true)
	bits := 0
	if bpc, ok := bpcObj.(Integer); ok {
		bits = int(bpc)
	} else if isMask && bpcObj == nil {
		bits = 1
	}
	if bits == 1 {
		return r.optimizeBilevelImage(ctx, stream, d, level, allowJBIG2)
	}
	if isMask || (bits != 2 && bits != 4 && bits != 8 && bits != 16) {
		return stream, nil
	}
	space := d["ColorSpace"]
	if arr, ok := space.(Array); ok && len(arr) == 1 {
		resolved, err := r.optimizationValue(arr[0])
		if err != nil {
			return stream, ctx.Err()
		}
		space = resolved
	}
	channels := 0
	switch space {
	case Name("DeviceRGB"):
		channels = 3
	case Name("DeviceGray"):
		channels = 1
	case Name("DeviceCMYK"):
		channels = 4
	default:
		return stream, nil
	}
	w, _ := d["Width"].(Integer)
	h, _ := d["Height"].(Integer)
	if w <= 0 || h <= 0 || int64(int(w)) != int64(w) || int64(int(h)) != int64(h) {
		return stream, nil
	}
	rowBytes, expected, err := imageSampleSize(int(w), int(h), channels, bits)
	if err != nil || expected <= 0 {
		return stream, nil
	}
	filters, params, err := stream.filterChain(r)
	if err != nil {
		if isFatalOptimizationReadError(ctx, err) {
			return nil, err
		}
		return stream, ctx.Err()
	}
	for _, f := range filters {
		if f != Name("FlateDecode") && f != Name("LZWDecode") && f != Name("ASCII85Decode") && f != Name("ASCIIHexDecode") && f != Name("RunLengthDecode") {
			return stream, nil
		}
	}
	var pixels []byte
	if len(filters) == 0 {
		pixels = stream.Data
	} else if len(filters) == 1 && filters[0] == Name("FlateDecode") {
		br := acquireBytesReader(stream.Data)
		input, err := acquireZlibReader(br)
		if err != nil {
			releaseBytesReader(br)
			return stream, nil
		}
		pixels, err = readAllEstimated(&contextInput{ctx: ctx, reader: input}, estimateFlateCapacityHint(len(stream.Data), int64(expected)))
		input.Close()
		releaseZlibReader(input)
		releaseBytesReader(br)
		if err != nil {
			return stream, ctx.Err()
		}
		dict, _ := params[0].(Dictionary)
		pixels, err = restorePredictorContext(ctx, pixels, dict)
		if err != nil {
			return stream, ctx.Err()
		}
	} else {
		pixels, err = r.DecodeStreamContext(ctx, stream)
		if err != nil {
			return stream, ctx.Err()
		}
	}
	if len(pixels) != expected {
		return stream, nil
	}
	best := stream
	bestSize := pdfStreamByteSize(ctx, best)
	encode := func(data []byte, row, bpp, outBits, colors int, cs Object) error {
		var buffer bytes.Buffer
		limitBuf := &optimizationBuffer{buffer: &buffer, limit: len(best.Data) + 256}
		zw := optimizationCompressorLevel(limitBuf, level)
		defer releaseOptimizationCompressorLevel(zw, level)
		prior := make([]byte, row)
		rowFilters := [2][]byte{make([]byte, row+1), make([]byte, row+1)}
		for start := 0; start < len(data); start += row {
			if err := ctx.Err(); err != nil {
				return err
			}
			line := data[start : start+row]
			selected, err := pdfPredictorFilterRow(ctx, line, prior, bpp, &rowFilters)
			if err != nil {
				return err
			}
			if _, err := zw.Write(selected); err != nil {
				zw.Close()
				if limitBuf.exceeded {
					return ctx.Err()
				}
				return err
			}
			prior = line
		}
		if err := zw.Close(); err != nil {
			if limitBuf.exceeded {
				return ctx.Err()
			}
			return err
		}
		result := *stream
		result.Dictionary = maps.Clone(stream.Dictionary)
		result.Data = buffer.Bytes()
		if cs != nil {
			result.Dictionary["ColorSpace"] = cs
			delete(result.Dictionary, "Decode")
		}
		result.Dictionary["BitsPerComponent"] = Integer(outBits)
		parameters := Dictionary{"Predictor": Integer(15), "Colors": Integer(colors), "BitsPerComponent": Integer(outBits), "Columns": w}
		result.Dictionary["Filter"] = Name("FlateDecode")
		result.Dictionary["DecodeParms"] = parameters
		if err := r.applyExplicitCryptFilter(stream, &result); err != nil {
			return nil
		}
		candSize := pdfStreamByteSize(ctx, &result)
		if candSize < bestSize {
			best = &result
			bestSize = candSize
		}
		return nil
	}
	bpp := max(1, (channels*bits+7)/8)
	if err := encode(pixels, rowBytes, bpp, bits, channels, nil); err != nil {
		return nil, err
	}
	if bits != 8 {
		return best, ctx.Err()
	}
	if channels == 1 && d["Mask"] == nil {
		packed, outBits, err := compactGrayPixels(ctx, pixels, int(w), int(h))
		if err != nil {
			return nil, err
		}
		if packed != nil {
			if err := encode(packed, (int(w)*outBits+7)/8, 1, outBits, 1, nil); err != nil {
				return nil, err
			}
		}
	}
	if channels == 3 && r.isIdentityDecode(d["Decode"], 3) && d["Mask"] == nil && d["SMask"] == nil {
		palette := make(map[uint32]byte)
		var table []byte
		for i := 0; i < len(pixels); i += 3 {
			if i%65536 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			key := uint32(pixels[i]) | uint32(pixels[i+1])<<8 | uint32(pixels[i+2])<<16
			_, ok := palette[key]
			if !ok {
				if len(palette) == 256 {
					return best, ctx.Err()
				}
				palette[key] = byte(len(palette))
				table = append(table, pixels[i:i+3]...)
			}
		}
		outBits := 8
		if len(palette) <= 2 {
			outBits = 1
		} else if len(palette) <= 4 {
			outBits = 2
		} else if len(palette) <= 16 {
			outBits = 4
		}
		row := (int(w)*outBits + 7) / 8
		packed := make([]byte, row*int(h))
		for y := 0; y < int(h); y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for x := 0; x < int(w); x++ {
				i := (y*int(w) + x) * 3
				key := uint32(pixels[i]) | uint32(pixels[i+1])<<8 | uint32(pixels[i+2])<<16
				packed[y*row+x*outBits/8] |= palette[key] << uint(8-outBits-x*outBits%8)
			}
		}
		if err := encode(packed, row, 1, outBits, 1, Array{Name("Indexed"), space, Integer(len(palette) - 1), String(table)}); err != nil {
			return nil, err
		}
	}
	return best, ctx.Err()
}

// optimizeBilevelImage 对1-bit二值图像流在PNG Predictor+Flate、CCITT Group 4与JBIG2之间无损择小
// 入参: ctx 取消上下文, stream 原始图像流, d 解析后的图像字典, level Flate压缩级别, allowJBIG2 是否允许JBIG2输出
// 返回: *Stream 更小的无损流或原始流, error 取消或编码错误
func (r *Reader) optimizeBilevelImage(ctx context.Context, stream *Stream, d Dictionary, level int, allowJBIG2 bool) (*Stream, error) {
	isMask := d["ImageMask"] == Boolean(true)
	if !isMask {
		space := d["ColorSpace"]
		if arr, ok := space.(Array); ok && len(arr) == 1 {
			resolved, err := r.optimizationValue(arr[0])
			if err != nil {
				return stream, ctx.Err()
			}
			space = resolved
		}
		if space != Name("DeviceGray") {
			return stream, nil
		}
	}
	w, _ := d["Width"].(Integer)
	h, _ := d["Height"].(Integer)
	if w <= 0 || h <= 0 || int64(int(w)) != int64(w) || int64(int(h)) != int64(h) {
		return stream, nil
	}
	rowBytes, expected, err := imageSampleSize(int(w), int(h), 1, 1)
	if err != nil || expected <= 0 {
		return stream, nil
	}
	filters, _, err := stream.filterChain(r)
	if err != nil {
		if isFatalOptimizationReadError(ctx, err) {
			return nil, err
		}
		return stream, ctx.Err()
	}
	for _, f := range filters {
		if f != Name("FlateDecode") && f != Name("LZWDecode") && f != Name("ASCII85Decode") && f != Name("ASCIIHexDecode") && f != Name("RunLengthDecode") && f != Name("CCITTFaxDecode") {
			return stream, nil
		}
	}
	pixels, err := r.DecodeStreamContext(ctx, stream)
	if err != nil || len(pixels) != expected {
		return stream, ctx.Err()
	}
	best := stream
	bestSize := pdfStreamByteSize(ctx, best)
	tryCandidate := func(filter Name, parms Dictionary, encoded []byte) {
		cand := *stream
		cand.Dictionary = maps.Clone(stream.Dictionary)
		cand.Data = encoded
		cand.Dictionary["Filter"] = filter
		if parms != nil {
			cand.Dictionary["DecodeParms"] = parms
		} else {
			delete(cand.Dictionary, "DecodeParms")
		}
		if err := r.applyExplicitCryptFilter(stream, &cand); err != nil {
			return
		}
		if sz := pdfStreamByteSize(ctx, &cand); sz < bestSize {
			best = &cand
			bestSize = sz
		}
	}
	var predBuf bytes.Buffer
	predLimit := &optimizationBuffer{buffer: &predBuf, limit: len(best.Data) + 256}
	zw := optimizationCompressorLevel(predLimit, level)
	prior := make([]byte, rowBytes)
	rowFilters := [2][]byte{make([]byte, rowBytes+1), make([]byte, rowBytes+1)}
	predOK := true
	for start := 0; start < len(pixels); start += rowBytes {
		if err := ctx.Err(); err != nil {
			_ = zw.Close()
			releaseOptimizationCompressorLevel(zw, level)
			return nil, err
		}
		line := pixels[start : start+rowBytes]
		selected, ferr := pdfPredictorFilterRow(ctx, line, prior, 1, &rowFilters)
		if ferr != nil {
			_ = zw.Close()
			releaseOptimizationCompressorLevel(zw, level)
			return nil, ferr
		}
		if _, werr := zw.Write(selected); werr != nil {
			predOK = false
			break
		}
		prior = line
	}
	if cerr := zw.Close(); cerr != nil {
		predOK = false
	}
	releaseOptimizationCompressorLevel(zw, level)
	if predOK && !predLimit.exceeded {
		tryCandidate(Name("FlateDecode"), Dictionary{"Predictor": Integer(15), "Colors": Integer(1), "BitsPerComponent": Integer(1), "Columns": w}, predBuf.Bytes())
	}
	if g4, gerr := baseimage.EncodeFaxGroup4(ctx, pixels, int(w), int(h)); gerr == nil && len(g4) > 0 {
		tryCandidate(Name("CCITTFaxDecode"), Dictionary{"K": Integer(-1), "Columns": w, "Rows": h}, g4)
	} else if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if allowJBIG2 {
		if _, _, berr := imageBufferSize(int(w), int(h), 1); berr == nil {
			gray := image.NewGray(image.Rect(0, 0, int(w), int(h)))
			for y := 0; y < int(h); y++ {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				srcRow := pixels[y*rowBytes : (y+1)*rowBytes]
				dstRow := gray.Pix[y*gray.Stride : y*gray.Stride+int(w)]
				for x := 0; x < int(w); x++ {
					if srcRow[x>>3]&(0x80>>uint(x&7)) != 0 {
						dstRow[x] = 255
					}
				}
			}
			var jbBuf bytes.Buffer
			if jerr := jbig2.EncodeEmbeddedContext(ctx, &jbBuf, gray, nil); jerr == nil && jbBuf.Len() > 0 {
				tryCandidate(Name("JBIG2Decode"), nil, jbBuf.Bytes())
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	}
	return best, ctx.Err()
}

// optimizationAliases 复用扫描流摘要合并完全一致的图片、字体、流、资源与替换图像，同时维持对象身份与语义边界
// 入参: ctx 取消上下文, refs 可达对象, isStream 流对象标记, metadata 已读取的对象属性, streamHashes 已计算的流内容摘要, skip 延迟编码替换图像集合, protected 不可合并的根级保护引用, lightOnly 是否仅执行轻量流与替换图去重
// 返回: map[Reference]Reference 重复引用映射, error 哈希或取消错误
func (r *Reader) optimizationAliases(ctx context.Context, refs []Reference, isStream map[Reference]bool, metadata map[Reference]Object, streamHashes map[Reference][32]byte, skip map[Reference]*lazyReplacementImage, protected map[Reference]bool, lightOnly bool) (map[Reference]Reference, error) {
	aliases := make(map[Reference]Reference)
	fonts := make(map[Reference]bool)
	contents := make(map[Reference]bool)
	toUnicode := make(map[Reference]bool)
	extGStates := make(map[Reference]bool)
	resources := make(map[Reference]bool)
	var aliasActive map[objectHashNode]struct{}
	var collect func(Object)
	collect = func(value Object) {
		switch v := value.(type) {
		case Array:
			if len(v) > 0 {
				key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
				if _, seen := aliasActive[key]; seen {
					return
				}
				if aliasActive == nil {
					aliasActive = make(map[objectHashNode]struct{}, 8)
				}
				aliasActive[key] = struct{}{}
				defer delete(aliasActive, key)
			}
			for _, item := range v {
				collect(item)
			}
		case *Stream:
			collect(v.Dictionary)
		case Dictionary:
			if len(v) > 0 {
				key := objectHashNode{ptr: dictPointer(v), kind: 2}
				if _, seen := aliasActive[key]; seen {
					return
				}
				if aliasActive == nil {
					aliasActive = make(map[objectHashNode]struct{}, 8)
				}
				aliasActive[key] = struct{}{}
				defer delete(aliasActive, key)
			}
			if v["Type"] == Name("FontDescriptor") {
				for _, key := range []Name{"FontFile", "FontFile2", "FontFile3"} {
					if ref, ok := v[key].(Reference); ok {
						fonts[ref] = true
					}
				}
			}
			if v["Type"] == Name("Page") {
				switch c := v["Contents"].(type) {
				case Reference:
					contents[c] = true
				case Array:
					for _, item := range c {
						if ref, ok := item.(Reference); ok {
							contents[ref] = true
						}
					}
				}
			}
			if ref, ok := v["ToUnicode"].(Reference); ok {
				toUnicode[ref] = true
			}
			if ref, ok := v["Resources"].(Reference); ok {
				resources[ref] = true
			}
			if gs, ok := v["ExtGState"].(Dictionary); ok {
				for _, item := range gs {
					if ref, ok := item.(Reference); ok {
						extGStates[ref] = true
					}
				}
			}
			for _, item := range v {
				collect(item)
			}
		}
	}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		collect(metadata[ref])
	}
	canonicalOf := func(ref Reference) Reference {
		for range 8 {
			next, ok := aliases[ref]
			if !ok || next == ref {
				break
			}
			ref = next
		}
		return ref
	}
	dedupStream := func(tag string, match func(Reference, Dictionary) bool) error {
		seen := make(map[[32]byte]Reference)
		hash := sha256.New()
		out := pdfOutput{ctx: ctx, writer: hash, aliases: aliases}
		var key [32]byte
		for _, ref := range refs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if aliases[ref].Number != 0 || protected[ref] || skip[ref] != nil || !isStream[ref] {
				continue
			}
			dict, ok := metadata[ref].(Dictionary)
			if !ok || !match(ref, dict) || hasStreamIdentityKeys(dict) {
				continue
			}
			dataHash, ok := streamHashes[ref]
			if !ok {
				continue
			}
			hash.Reset()
			hash.Write([]byte(tag))
			out.resetScratch()
			if err := out.appendDictionary(dict, Reference{}, false, -2); err != nil {
				return err
			}
			if err := out.flushScratch(); err != nil {
				return err
			}
			hash.Write(dataHash[:])
			hash.Sum(key[:0])
			if first, ok := seen[key]; ok {
				aliases[ref] = canonicalOf(first)
			} else {
				seen[key] = ref
			}
		}
		return nil
	}
	if err := dedupStream("font\x00", func(ref Reference, _ Dictionary) bool { return fonts[ref] }); err != nil {
		return nil, err
	}
	if err := dedupStream("image\x00", func(ref Reference, dict Dictionary) bool { return !fonts[ref] && dict["Subtype"] == Name("Image") }); err != nil {
		return nil, err
	}
	if err := dedupStream("tounicode\x00", func(ref Reference, dict Dictionary) bool {
		return toUnicode[ref] && !fonts[ref] && dict["Subtype"] == nil
	}); err != nil {
		return nil, err
	}
	if err := dedupStream("contents\x00", func(ref Reference, dict Dictionary) bool {
		return contents[ref] && !fonts[ref] && !toUnicode[ref] && dict["Type"] == nil && dict["Subtype"] == nil
	}); err != nil {
		return nil, err
	}
	if len(skip) > 1 {
		seenLazy := make(map[[32]byte]Reference)
		for _, ref := range refs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			lazy := skip[ref]
			if lazy == nil || protected[ref] || hasStreamIdentityKeys(lazy.baseDict) {
				continue
			}
			key, err := hashLazyReplacementImage(ctx, lazy, aliases)
			if err != nil {
				return nil, err
			}
			if first, ok := seenLazy[key]; ok {
				aliases[ref] = canonicalOf(first)
			} else {
				seenLazy[key] = ref
			}
		}
	}
	if !lightOnly {
		dedupDict := func(tag string, match func(Reference, Dictionary) bool) error {
			seen := make(map[[32]byte]Reference)
			hash := sha256.New()
			out := pdfOutput{ctx: ctx, writer: hash, aliases: aliases}
			var key [32]byte
			for _, ref := range refs {
				if err := ctx.Err(); err != nil {
					return err
				}
				if aliases[ref].Number != 0 || protected[ref] || skip[ref] != nil || isStream[ref] {
					continue
				}
				dict, ok := metadata[ref].(Dictionary)
				if !ok || !match(ref, dict) || hasDictIdentityKeys(dict) {
					continue
				}
				hash.Reset()
				hash.Write([]byte(tag))
				if err := out.object(dict, Reference{}, false); err != nil {
					return err
				}
				hash.Sum(key[:0])
				if first, ok := seen[key]; ok {
					aliases[ref] = canonicalOf(first)
				} else {
					seen[key] = ref
				}
			}
			return nil
		}
		if err := dedupDict("extgstate\x00", func(ref Reference, dict Dictionary) bool {
			return extGStates[ref] && (dict["Type"] == nil || dict["Type"] == Name("ExtGState"))
		}); err != nil {
			return nil, err
		}
		if err := dedupDict("resources\x00", func(ref Reference, dict Dictionary) bool {
			return resources[ref] && dict["Type"] == nil
		}); err != nil {
			return nil, err
		}
	}
	if err := dedupStream("form\x00", func(ref Reference, dict Dictionary) bool {
		return !fonts[ref] && dict["Subtype"] == Name("Form")
	}); err != nil {
		return nil, err
	}
	if !lightOnly {
		seenRes := make(map[[32]byte]Reference)
		hash := sha256.New()
		out := pdfOutput{ctx: ctx, writer: hash, aliases: aliases}
		var key [32]byte
		for _, ref := range refs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if aliases[ref].Number != 0 || protected[ref] || skip[ref] != nil || isStream[ref] || !resources[ref] {
				continue
			}
			dict, ok := metadata[ref].(Dictionary)
			if !ok || dict["Type"] != nil || hasDictIdentityKeys(dict) {
				continue
			}
			hash.Reset()
			hash.Write([]byte("resources2\x00"))
			if err := out.object(dict, Reference{}, false); err != nil {
				return nil, err
			}
			hash.Sum(key[:0])
			if first, ok := seenRes[key]; ok {
				aliases[ref] = canonicalOf(first)
			} else {
				seenRes[key] = ref
			}
		}
	}
	for ref, target := range aliases {
		aliases[ref] = canonicalOf(target)
	}
	return aliases, nil
}

// Write 按块级节流检查取消并写出字节，保留写入及短写错误
// 入参: data 待写数据
// 返回: int 已写字节数, error 写入错误
func (w *pdfOutput) Write(data []byte) (int, error) {
	if w.ctx != nil && (!w.ctxChecked || w.ctxBytes >= 64<<10) {
		w.ctxChecked = true
		w.ctxBytes = 0
		if err := w.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := w.writer.Write(data)
	w.count += int64(n)
	w.ctxBytes += n
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

// flushScratch 将暂存字节块一次性写出并重置切片，超大缓冲自动释放
// 返回: error 写入错误
func (w *pdfOutput) flushScratch() error {
	if len(w.scratch) == 0 {
		return nil
	}
	_, err := w.Write(w.scratch)
	w.resetScratch()
	return err
}

// resetScratch 重置暂存切片，容量超过1MiB时交由GC回收
func (w *pdfOutput) resetScratch() {
	if cap(w.scratch) > 1<<20 {
		w.scratch = nil
		return
	}
	w.scratch = w.scratch[:0]
}

// object 编码PDF对象到复用缓冲并一次性写出，保留aliases、live及加密语义
// 入参: value 对象, ref 所属间接对象, encrypt 是否加密
// 返回: error 编码或写入错误
func (w *pdfOutput) object(value Object, ref Reference, encrypt bool) error {
	if err := w.appendObject(value, ref, encrypt); err != nil {
		w.resetScratch()
		return err
	}
	return w.flushScratch()
}

// appendObject 将PDF对象零分配追加到暂存缓冲，超大复合对象分段刷出并通过活动指针集防循环引用
// 入参: value 对象, ref 所属间接对象, encrypt 是否加密
// 返回: error 编码或写入错误
func (w *pdfOutput) appendObject(value Object, ref Reference, encrypt bool) error {
	if w.unencrypted[ref] {
		encrypt = false
	}
	if w.writer != nil && len(w.scratch) >= 64<<10 {
		if err := w.flushScratch(); err != nil {
			return err
		}
	}
	switch v := value.(type) {
	case nil:
		w.scratch = append(w.scratch, "null"...)
	case Boolean:
		if v {
			w.scratch = append(w.scratch, "true"...)
		} else {
			w.scratch = append(w.scratch, "false"...)
		}
	case Integer:
		w.scratch = strconv.AppendInt(w.scratch, int64(v), 10)
	case Real:
		fv := float64(v)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return fmt.Errorf("invalid PDF real")
		}
		w.scratch = AppendNumber(w.scratch, fv, -1)
	case Name:
		if !validPDFName(v) {
			return fmt.Errorf("null byte in PDF name")
		}
		w.scratch = AppendName(w.scratch, string(v))
	case String:
		data := []byte(v)
		if encrypt && w.security != nil {
			var err error
			data, err = w.security.encryptBytes(data, ref, w.security.stringFilter)
			if err != nil {
				return err
			}
		}
		w.scratch = append(w.scratch, '<')
		w.scratch = hex.AppendEncode(w.scratch, data)
		w.scratch = append(w.scratch, '>')
	case Reference:
		if canonical, ok := w.aliases[v]; ok {
			v = canonical
		}
		if w.live != nil && !w.live[v] {
			w.scratch = append(w.scratch, "null"...)
			return nil
		}
		w.scratch = strconv.AppendInt(w.scratch, v.Number, 10)
		w.scratch = append(w.scratch, ' ')
		w.scratch = strconv.AppendInt(w.scratch, v.Generation, 10)
		w.scratch = append(w.scratch, " R"...)
	case Array:
		if len(v) > 0 {
			key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
			if _, seen := w.active[key]; seen {
				return fmt.Errorf("cyclic PDF object reference")
			}
			if w.active == nil {
				w.active = make(map[objectHashNode]struct{}, 8)
			}
			w.active[key] = struct{}{}
			defer delete(w.active, key)
		}
		w.scratch = append(w.scratch, '[')
		for i, item := range v {
			if i > 0 {
				w.scratch = append(w.scratch, ' ')
			}
			if err := w.appendObject(item, ref, encrypt); err != nil {
				return err
			}
		}
		w.scratch = append(w.scratch, ']')
	case Dictionary:
		return w.appendDictionary(v, ref, encrypt, -1)
	case *Stream:
		data := v.Data
		dict := v.Dictionary
		var streamType Name
		if w.reader != nil {
			var err error
			streamType, err = resolveObjectType(w.reader, dict["Type"], ref)
			if err != nil {
				return err
			}
		} else {
			streamType, _ = dict["Type"].(Name)
		}
		if streamType == Name("XRef") {
			encrypt = false
		}
		if encrypt && w.security != nil {
			var name Name
			var err error
			if w.reencrypt {
				dict, err = stripLeadingCryptFilter(w.reader, dict)
				if err != nil {
					return err
				}
				if dict["F"] != nil || (streamType == Name("Metadata") && !w.security.encryptMetadata) {
					name = "Identity"
				} else {
					name = w.security.streamFilter
				}
			} else {
				name, err = w.security.outputStreamFilter(v, w.reader, streamType, w.embeddedFiles[ref])
				if err != nil {
					return err
				}
			}
			data, err = w.security.encryptBytes(data, ref, name)
			if err != nil {
				return err
			}
		}
		if err := w.appendDictionary(dict, ref, encrypt, len(data)); err != nil {
			return err
		}
		w.scratch = append(w.scratch, "\nstream\n"...)
		if err := w.flushScratch(); err != nil {
			return err
		}
		if len(data) > 0 {
			if _, err := w.Write(data); err != nil {
				return err
			}
		}
		w.scratch = append(w.scratch, "\nendstream"...)
	default:
		return fmt.Errorf("unsupported PDF object %T", value)
	}
	return nil
}

// appendDictionary 将字典按键序写入暂存缓冲，streamLength非负时原地覆盖Length键避免克隆字典
// 入参: dict PDF字典, ref 所属间接对象, encrypt 是否加密, streamLength 流长度或负值
// 返回: error 编码或写入错误
func (w *pdfOutput) appendDictionary(dict Dictionary, ref Reference, encrypt bool, streamLength int) error {
	if len(dict) > 0 {
		key := objectHashNode{ptr: dictPointer(dict), kind: 2}
		if _, seen := w.active[key]; seen {
			return fmt.Errorf("cyclic PDF object reference")
		}
		if w.active == nil {
			w.active = make(map[objectHashNode]struct{}, 8)
		}
		w.active[key] = struct{}{}
		defer delete(w.active, key)
	}
	var keyBuf [16]Name
	keys := keyBuf[:0]
	need := len(dict)
	if streamLength >= 0 {
		need++
	}
	if need > len(keyBuf) {
		keys = make([]Name, 0, need)
	}
	hasLength := false
	for k := range dict {
		if k == "Length" {
			if streamLength == -2 {
				continue
			}
			hasLength = true
		}
		keys = append(keys, k)
	}
	if streamLength >= 0 && !hasLength {
		keys = append(keys, "Length")
	}
	sortNames(keys)
	w.scratch = append(w.scratch, '<', '<')
	for _, key := range keys {
		if !validPDFName(key) {
			return fmt.Errorf("null byte in PDF name")
		}
		w.scratch = AppendName(w.scratch, string(key))
		w.scratch = append(w.scratch, ' ')
		if streamLength >= 0 && key == "Length" {
			w.scratch = strconv.AppendInt(w.scratch, int64(streamLength), 10)
		} else if err := w.appendObject(dict[key], ref, encrypt); err != nil {
			return err
		}
		w.scratch = append(w.scratch, '\n')
	}
	w.scratch = append(w.scratch, '>', '>')
	return nil
}

// explicitStreamCryptFilter 提取V4及以上原流显式声明的Crypt过滤器名称
// 入参: stream 原始流, r 阅读器
// 返回: Name 过滤器名称, bool 是否显式声明, error 解析错误
func (s *standardSecurity) explicitStreamCryptFilter(stream *Stream, r *Reader) (Name, bool, error) {
	if s == nil || s.info.Revision < 4 {
		return "", false, nil
	}
	copy := *stream
	copy.decrypted = false
	filters, params, err := copy.filterChain(r)
	if err != nil {
		return "", false, err
	}
	if len(filters) == 0 || filters[0] != Name("Crypt") {
		return "", false, nil
	}
	name := Name("Identity")
	if dict, ok := params[0].(Dictionary); ok && dict["Name"] != nil {
		var valid bool
		name, valid = dict["Name"].(Name)
		if !valid {
			return "", false, fmt.Errorf("invalid stream crypt filter")
		}
	}
	return name, true, nil
}

// outputStreamFilter 获取原流的加密过滤器，保留显式Identity、流类型及内嵌文件策略
// 入参: stream 原始流, r 阅读器, streamType 已解析的流类型, embedded 是否属于内嵌文件流
// 返回: Name 过滤器名称, error 解析错误
func (s *standardSecurity) outputStreamFilter(stream *Stream, r *Reader, streamType Name, embedded bool) (Name, error) {
	if stream.Dictionary["F"] != nil {
		return "Identity", nil
	}
	name := s.streamFilter
	if embedded || streamType == Name("EmbeddedFile") {
		name = s.embeddedFilter
	}
	if streamType == Name("Metadata") && !s.encryptMetadata {
		name = "Identity"
	}
	if explicitName, explicit, err := s.explicitStreamCryptFilter(stream, r); err != nil {
		return "", err
	} else if explicit {
		return explicitName, nil
	}
	return name, nil
}
