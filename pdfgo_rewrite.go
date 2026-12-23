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
	"bytes"
	"compress/zlib"
	"context"
	"encoding/hex"
	"fmt"
	"image"
	"io"
	"iter"
	"maps"
	"math"
	"mime"
	"os"
	"reflect"
	"slices"
	"strings"
)

// RewriteOptions 批量修改文档信息、图像、文字、链接、大纲、附件、动作与加密配置；Encryption为空时保留原加密配置，图像与页面引用须指向原间接对象
// Information按键更新且nil删除，文本须由调用方预先用EncodeTextString编码为String（不同步XMP），Optimization.Creator非空时覆盖Creator与Producer
// OutlineActions与LinkActions替换动作序列（空序列清除）且不可与同项Destination并用；OpenActions为nil保留、空切片清除，页级事件按页替换
// Attachments按名称树原始键增删（nil删除）；MovieAnnotations与ScreenAnnotations按页追加且同指针仅限一次，大纲标题使用UTF-8
// TextReplacements按文字对象序号整段替换，TransformContent随后逐页变换内容（返回nil保留，输入可原地改），回调Page与资源只读且须使用已有资源
type RewriteOptions struct {
	Information         Dictionary
	Images              map[Reference]image.Image
	ImageOptions        ImageWriteOptions
	LinkRegions         map[AnnotationLocation]LinkRegion
	LinkDestinations    map[AnnotationLocation]Destination
	LinkActions         map[AnnotationLocation][]NavigationAction
	OutlineDestinations map[Reference]Destination
	OutlineTitles       map[Reference]string
	OutlineActions      map[Reference][]NavigationAction
	OpenActions         []NavigationAction
	PageOpenActions     map[Reference][]NavigationAction
	PageCloseActions    map[Reference][]NavigationAction
	Attachments         map[string]*EmbeddedFile
	MovieAnnotations    map[Reference][]*MovieAnnotation
	ScreenAnnotations   map[Reference][]*ScreenAnnotation
	TextReplacements    map[Reference][]TextReplacement
	TransformContent    func(context.Context, *Page, []byte) ([]byte, error)
	Optimization        OptimizeOptions
	Encryption          *EncryptionOptions
}

// rewriteResources 保存本次写出使用的动作资源
type rewriteResources struct {
	attachments map[string]Object
	sounds      map[*SoundAction]Reference
	movies      map[*MovieAction]Dictionary
	renditions  map[*RenditionAction]Dictionary
}

// rewriteMaxIDCache 缓存在单次RewriteTo周期内复用的原始可达图最大对象编号
type rewriteMaxIDCache struct {
	ready   bool
	maxID   int64
	xrefLen int
}

// AnnotationLocation 通过页面引用和从零开始的注解索引定位页面注解
type AnnotationLocation struct {
	Page  Reference
	Index int
}

// LinkRegion 描述默认用户空间中的链接矩形和点击区域
// Rect须为非空有限矩形；Quads为逆时针凸四边形，全部顶点须位于Rect内
// Quads为空时使用整个Rect，不同四边形的点击区域取并集
type LinkRegion struct {
	Rect  Rectangle
	Quads [][4]Point
}

// EmbeddedFile 保存待写入附件，名称及说明使用UTF-8，MediaType为空时不写媒体类型
// Data为原始文件字节，调用期间须保持不变；压缩不改变内容，不自动添加时间等元数据
type EmbeddedFile struct {
	Name        string
	Description string
	MediaType   string
	Data        []byte
}

// AttachmentAction 按名称树原始键打开输出文档中的附件，不执行文件
// NewWindow为空时沿用阅读器偏好，PDF标准仅对PDF附件定义窗口行为
type AttachmentAction struct {
	Key       string
	NewWindow *bool
}

// rewriteObjectIdentity 区分共享字典、数组和流，避免展开重复对象
type rewriteObjectIdentity struct {
	kind    byte
	pointer uintptr
	length  int
}

// rewriteRefIdentity 区分源阅读器与间接对象引用，避免共享或循环大流重复展开
type rewriteRefIdentity struct {
	source *Reader
	ref    Reference
}

// rewriteObjectCopy 将资源参数复制到独立输出对象，不保留源文件引用
type rewriteObjectCopy struct {
	ctx       context.Context
	source    *Reader
	objects   map[Reference]Object
	number    *int64
	copied    map[rewriteObjectIdentity]Reference
	refCopied map[rewriteRefIdentity]Reference
	pinned    map[rewriteObjectIdentity]Object
}

// TextReplacement 为连续文字对象指定整段原文，不改变绘制操作及字体编码
// First为页面合并内容流中从零开始的BT序号，Count须大于零，不包含表单内部文字对象
// Text使用UTF-8，允许为空；区段不得重叠、跨越已有内容标记边界，也不得位于已有ActualText内部或包含已有ActualText
type TextReplacement struct {
	First int
	Count int
	Text  string
}

// rewriteInformation 校验信息字典修改并隔离调用方的数据
// 入参: ctx 取消上下文, changes 待修改字段
// 返回: Dictionary 独立修改集, error 字段或取消错误
func rewriteInformation(ctx context.Context, changes Dictionary) (Dictionary, error) {
	result := make(Dictionary, len(changes))
	for key, value := range changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !validPDFName(key) {
			return nil, fmt.Errorf("null byte in PDF name")
		}
		if value == nil {
			result[key] = nil
			continue
		}
		if key == "Trapped" {
			if value != Name("True") && value != Name("False") && value != Name("Unknown") {
				return nil, fmt.Errorf("invalid document trapping state")
			}
			result[key] = value
			continue
		}
		text, ok := value.(String)
		if !ok {
			return nil, fmt.Errorf("document information requires a text string")
		}
		decoded, err := DecodeTextString(text)
		if err != nil {
			return nil, err
		}
		if key == "CreationDate" || key == "ModDate" {
			if _, err := ParseDate(decoded); err != nil {
				return nil, err
			}
		}
		result[key] = String(slices.Clone(text))
	}
	return result, ctx.Err()
}

// compareReference 按对象编号和代号升序比较间接引用
// 入参: a 首个引用, b 第二个引用
// 返回: int 比较结果
func compareReference(a, b Reference) int {
	if a.Number < b.Number {
		return -1
	}
	if a.Number > b.Number {
		return 1
	}
	if a.Generation < b.Generation {
		return -1
	}
	if a.Generation > b.Generation {
		return 1
	}
	return 0
}

// compareAnnotationLocation 按页面引用与注解索引升序比较注解位置
// 入参: a 首个位置, b 第二个位置
// 返回: int 比较结果
func compareAnnotationLocation(a, b AnnotationLocation) int {
	if cmp := compareReference(a.Page, b.Page); cmp != 0 {
		return cmp
	}
	if a.Index < b.Index {
		return -1
	}
	if a.Index > b.Index {
		return 1
	}
	return 0
}

// appendRewriteObject 分配未被源文件及其他替换占用的对象编号
// 入参: objects 输出对象, number 已分配最大编号, value 新对象
// 返回: Reference 对象引用, error 编号越界错误
func appendRewriteObject(objects map[Reference]Object, number *int64, value Object) (Reference, error) {
	if *number >= math.MaxInt32-1024 {
		return Reference{}, fmt.Errorf("PDF object number exceeds output limit")
	}
	*number++
	ref := Reference{Number: *number}
	objects[ref] = value
	return ref, nil
}

// rewriteNameTree 按原始字节顺序构建名称树，每个节点最多保存64项
// 入参: ctx 取消Context, keys 有序键, values 名称映射, objects 输出对象, number 最大对象编号
// 返回: Dictionary 名称树根节点, error 分配或取消错误
func rewriteNameTree(ctx context.Context, keys []string, values map[string]Object, objects map[Reference]Object, number *int64) (Dictionary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(keys) <= 64 {
		pairs := make(Array, 0, len(keys)*2)
		for _, key := range keys {
			pairs = append(pairs, String(key), values[key])
		}
		return Dictionary{"Names": pairs}, nil
	}
	nodes := make([]Dictionary, 0, (len(keys)-1)/64+1)
	for start := 0; start < len(keys); start += 64 {
		end := min(start+64, len(keys))
		child, err := rewriteNameTree(ctx, keys[start:end], values, objects, number)
		if err != nil {
			return nil, err
		}
		child["Limits"] = Array{String(keys[start]), String(keys[end-1])}
		nodes = append(nodes, child)
	}
	for len(nodes) > 1 {
		parents := make([]Dictionary, 0, (len(nodes)-1)/64+1)
		for start := 0; start < len(nodes); start += 64 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+64, len(nodes))
			kids := make(Array, 0, end-start)
			for _, child := range nodes[start:end] {
				ref, err := appendRewriteObject(objects, number, child)
				if err != nil {
					return nil, err
				}
				kids = append(kids, ref)
			}
			limits := Array{nodes[start]["Limits"].(Array)[0], nodes[end-1]["Limits"].(Array)[1]}
			parents = append(parents, Dictionary{"Kids": kids, "Limits": limits})
		}
		nodes = parents
	}
	delete(nodes[0], "Limits")
	return nodes[0], nil
}

// rewriteFile 写出结构化文件说明及可选内嵌内容，不访问外部文件或添加时间信息
// 入参: ctx 取消Context, r 当前阅读器, file 文件说明, result 输出对象, number 最大对象编号
// 返回: Reference 文件说明引用, error 参数、资源复制或取消错误
func rewriteFile(ctx context.Context, r *Reader, file FileSpecification, result map[Reference]Object, number *int64) (Reference, error) {
	embedded := file.Embedded
	file.Embedded = nil
	spec, err := externalFileSpecification(file)
	if err != nil {
		return Reference{}, err
	}
	if embedded != nil {
		source := r
		if !r.ownsObject(embedded.reader, embedded.cache) {
			source = embedded.reader
		}
		if source != nil && source.isClosed() {
			return Reference{}, os.ErrClosed
		}
		copier := rewriteObjectCopy{ctx: ctx, source: source, objects: result, number: number, copied: make(map[rewriteObjectIdentity]Reference)}
		value, err := copier.copy(embedded, 0)
		if err != nil {
			return Reference{}, err
		}
		ref := value.(Reference)
		result[ref].(*Stream).Dictionary["Type"] = Name("EmbeddedFile")
		spec["EF"] = Dictionary{"F": ref, "UF": ref}
	}
	if err := ctx.Err(); err != nil {
		return Reference{}, err
	}
	return appendRewriteObject(result, number, spec)
}

// CompactText 合并相邻且显式重设文字矩阵的文字对象，不跨越内容标记、裁剪模式及外部图形状态边界
// 入参: ctx 取消Context, data 解码页面内容
// 返回: []byte 精简内容，未变化时为nil, error 解析或取消错误
func CompactText(ctx context.Context, data []byte) ([]byte, error) {
	type textCompactState struct {
		clipMode bool
		gsDirty  bool
	}
	var output bytes.Buffer
	position, endText, beginText := 0, -1, -1
	pendingEnd, pendingBegin := -1, -1
	var state textCompactState
	var stack []textCompactState
	inText, blocked := false, false
	err := walkOperationsBorrowed(ctx, data, func(op Operation) error {
		switch op.Operator {
		case "q":
			stack = append(stack, state)
		case "Q":
			if len(stack) > 0 {
				state, stack = stack[len(stack)-1], stack[:len(stack)-1]
			}
		case "gs":
			state.gsDirty = true
		case "Tr":
			state.clipMode = true
			if len(op.Operands) == 1 {
				switch v := op.Operands[0].(type) {
				case Integer:
					state.clipMode = v < 0 || v >= 4
				case Real:
					f := float64(v)
					state.clipMode = math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < 0 || f >= 4
				}
			}
		}
		if op.Operator == "BT" {
			if inText {
				pendingEnd, pendingBegin = -1, -1
			}
			inText = true
			blocked = state.clipMode || state.gsDirty
		} else if inText {
			blocked = blocked || state.clipMode || state.gsDirty
		}
		if op.Operator == "Tm" && len(op.Operands) == 6 && beginText >= 0 {
			pendingEnd, pendingBegin = endText, beginText
		}
		if op.Operator == "BT" && endText >= 0 && len(op.Operands) == 0 {
			beginText = int(op.Offset)
		} else {
			beginText = -1
			endText = -1
			if op.Operator == "ET" && len(op.Operands) == 0 {
				if !blocked {
					if pendingEnd >= 0 {
						output.Write(data[position:pendingEnd])
						position = pendingBegin + 2
					}
					endText = int(op.Offset)
				}
			}
		}
		if op.Operator == "ET" {
			inText = false
			blocked = false
			pendingEnd, pendingBegin = -1, -1
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if position == 0 {
		return nil, ctx.Err()
	}
	output.Write(data[position:])
	return output.Bytes(), ctx.Err()
}

// RewriteTo 按配置一次写出全部文档修改并保留外观与未知属性，不修改签名文件；出错须丢弃输出，调用期间源数据与替换图像须可读
// 指定目标时替换主动作（已有GoTo保留后续动作，其余整体替换）；修改大纲按实际层级修正父引用且保持顺序与样式
// 独占链接保留原引用，共享链接按页复制，带结构标记的共享链接不可单独拆分
// 入参: ctx 取消上下文, writer 输出流, options 替换配置
// 返回: OptimizeReport 写出结果, error 参数、编码或写入错误
func (r *Reader) RewriteTo(ctx context.Context, writer io.Writer, options RewriteOptions) (OptimizeReport, error) {
	if r == nil || ctx == nil {
		return OptimizeReport{}, fmt.Errorf("invalid PDF rewrite context")
	}
	if r.isClosed() {
		return OptimizeReport{}, os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return OptimizeReport{}, err
	}
	if writer == nil {
		return OptimizeReport{}, fmt.Errorf("missing output writer")
	}
	if err := options.Optimization.Compression.Validate(); err != nil {
		return OptimizeReport{}, err
	}
	information, err := rewriteInformation(ctx, options.Information)
	if err != nil {
		return OptimizeReport{}, err
	}
	baseReader := r
	baseReader.rewriteMaxID = &rewriteMaxIDCache{}
	defer func() { baseReader.rewriteMaxID = nil }()
	lazyImages, err := r.prepareImageReplacements(ctx, options.Images, options.ImageOptions)
	if err != nil {
		return OptimizeReport{}, err
	}
	replacements := make(map[Reference]Object)
	attachments, err := r.attachmentReplacements(ctx, options, replacements)
	if err != nil {
		return OptimizeReport{}, err
	}
	sounds, err := r.soundReplacements(ctx, options, replacements)
	if err != nil {
		return OptimizeReport{}, err
	}
	resources := &rewriteResources{attachments: attachments, sounds: sounds}
	movies, err := r.movieAnnotationReplacements(ctx, options.MovieAnnotations, replacements)
	if err != nil {
		return OptimizeReport{}, err
	}
	resources.movies, err = r.movieActions(ctx, options, movies)
	if err != nil {
		return OptimizeReport{}, err
	}
	screens, err := r.screenAnnotationReplacements(ctx, options.ScreenAnnotations, replacements)
	if err != nil {
		return OptimizeReport{}, err
	}
	resources.renditions, err = r.renditionActions(ctx, options, screens, replacements)
	if err != nil {
		return OptimizeReport{}, err
	}
	if err := r.screenAnnotationActions(ctx, options, screens, replacements, resources); err != nil {
		return OptimizeReport{}, err
	}
	destinations, err := r.navigationReplacements(ctx, options, replacements, resources)
	if err != nil {
		return OptimizeReport{}, err
	}
	if err := r.linkReplacements(ctx, options.LinkRegions, destinations, replacements); err != nil {
		return OptimizeReport{}, err
	}
	if err := r.lifecycleReplacements(ctx, options, replacements, resources); err != nil {
		return OptimizeReport{}, err
	}
	compressLevel := zlib.BestCompression
	if options.Optimization.Compression.Mode == CompressionUnchanged {
		compressLevel = zlib.DefaultCompression
	}
	pendingContent, textChanged, err := r.textReplacements(ctx, options.TextReplacements, replacements, options.TransformContent != nil, compressLevel)
	if err != nil {
		return OptimizeReport{}, err
	}
	if options.TransformContent != nil {
		if err := r.transformPageContent(ctx, options.TransformContent, pendingContent, replacements, compressLevel); err != nil {
			return OptimizeReport{}, err
		}
	}
	if textChanged || options.TransformContent != nil || len(replacements) != 0 {
		r = r.rewriteReader(replacements)
	}
	if textChanged {
		r.Version = max(r.Version, "1.4")
	}
	return r.rewriteTo(ctx, writer, options.Optimization, replacements, lazyImages, information, options.Encryption)
}

// isLiveXrefRef 判断间接引用是否对应交叉引用表中的有效对象
// 入参: ref 间接引用
// 返回: bool 是否为交叉引用表中的存活对象
func (r *Reader) isLiveXrefRef(ref Reference) bool {
	entry, ok := r.xrefEntry(ref.Number)
	if !ok || entry.kind == 0 {
		return false
	}
	if entry.kind == 2 {
		return ref.Generation == 0
	}
	return entry.generation == ref.Generation
}

// baseRewriteObjectID 统计交叉引用表与原始可达对象图悬空引用中的最大对象编号
// 入参: ctx 取消上下文
// 返回: int64 原始文档最大对象编号, error 取消错误
func (r *Reader) baseRewriteObjectID(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	maximum := int64(0)
	xrefSteps := 0
	var ctxErr error
	r.xrefTableView().forEach(func(id int64, _ xrefEntry) bool {
		if xrefSteps&255 == 0 {
			if err := ctx.Err(); err != nil {
				ctxErr = err
				return false
			}
		}
		xrefSteps++
		maximum = max(maximum, id)
		return true
	})
	if ctxErr != nil {
		return 0, ctxErr
	}
	if r.Trailer == nil {
		return maximum, ctx.Err()
	}
	originalCache := r.cache.snapshot()
	defer r.cache.prune(originalCache)
	originalObjectStreams := r.snapshotObjectStreams()
	defer r.restoreObjectStreams(originalObjectStreams)
	seen := make(map[Reference]bool)
	var queue []Reference
	var dangling []int64
	scanSteps := 0
	var scan func(Object, int) error
	scan = func(value Object, depth int) error {
		if depth > 256 {
			return nil
		}
		if scanSteps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		scanSteps++
		switch v := value.(type) {
		case Reference:
			if v.Number <= 0 || v.Generation < 0 || v.Generation > 65535 {
				return nil
			}
			if !r.isLiveXrefRef(v) {
				dangling = append(dangling, v.Number)
				return nil
			}
			if !seen[v] {
				seen[v] = true
				queue = append(queue, v)
			}
		case Array:
			for _, item := range v {
				if err := scan(item, depth+1); err != nil {
					return err
				}
			}
		case Dictionary:
			for _, item := range v {
				if err := scan(item, depth+1); err != nil {
					return err
				}
			}
		case *Stream:
			return scan(v.Dictionary, depth+1)
		}
		return nil
	}
	if err := scan(r.Trailer, 0); err != nil {
		return 0, err
	}
	for i := 0; i < len(queue); i++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		ref := queue[i]
		value, err := r.Object(ref)
		if !originalCache[ref] {
			r.cache.delete(ref)
		}
		if err != nil {
			continue
		}
		if err := scan(value, 0); err != nil {
			return 0, err
		}
	}
	slices.Sort(dangling)
	for i, id := range dangling {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		if id > maximum && id <= maximum+1<<20 && id < math.MaxInt32-1024 {
			maximum = id
		}
	}
	return maximum, ctx.Err()
}

// maxRewriteObjectID 统计交叉引用表、替换对象表与原始可达对象图悬空引用中的最大对象编号，并复用单次写出周期的基准扫描结果
// 入参: ctx 取消上下文, replacements 已有替换对象
// 返回: int64 最大对象编号, error 取消错误
func (r *Reader) maxRewriteObjectID(ctx context.Context, replacements map[Reference]Object) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var maximum int64
	if cache := r.rewriteMaxID; cache != nil {
		xrefLen := r.xrefTableView().len()
		if !cache.ready || cache.xrefLen != xrefLen {
			baseID, err := r.baseRewriteObjectID(ctx)
			if err != nil {
				return 0, err
			}
			cache.maxID = baseID
			cache.xrefLen = xrefLen
			cache.ready = true
		}
		maximum = cache.maxID
	} else {
		var err error
		maximum, err = r.baseRewriteObjectID(ctx)
		if err != nil {
			return 0, err
		}
	}
	steps := 0
	for ref := range replacements {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		steps++
		maximum = max(maximum, ref.Number)
	}
	return maximum, ctx.Err()
}

// rewriteReader 建立写出期间使用的替换后只读视图，不接管源文件与解密密钥，供压缩与去重读取一致对象
// 入参: replacements 替换对象
// 返回: *Reader 独立对象缓存的读取视图
func (r *Reader) rewriteReader(replacements map[Reference]Object) *Reader {
	owner := r.owner
	if owner == nil {
		owner = r
	}
	clonedXref := r.xrefTableView().clone()
	return &Reader{
		Version:         r.Version,
		Trailer:         r.Trailer,
		source:          r.source,
		size:            r.size,
		originalSource:  r.originalSource,
		originalSize:    r.originalSize,
		xref:            clonedXref,
		xrefData:        newXrefStore(clonedXref),
		shared:          newReaderSharedCache(),
		cache:           r.cache.cloneWithPinned(replacements),
		loading:         make(map[Reference]bool),
		deviceProfile:   r.deviceProfile,
		security:        r.security,
		warning:         r.warning,
		decodeWorkers:   r.decodeWorkers,
		maxStreamBytes:  r.maxStreamBytes,
		maxFilterChain:  r.maxFilterChain,
		jbig2Globals:    r.jbig2Globals,
		owner:           owner,
		ownerHasWarning: r.rootHasWarning(),
	}
}

// linkReplacements 按页面复制链接及注解数组，不影响其他页面共享的注解
// 入参: ctx 取消上下文, regions 注解位置与目标区域, destinations 链接导航修改, result 已有替换对象
// 返回: error 引用、区域或取消错误
func (r *Reader) linkReplacements(ctx context.Context, regions map[AnnotationLocation]LinkRegion, destinations map[AnnotationLocation]linkNavigation, result map[Reference]Object) error {
	if len(regions) == 0 && len(destinations) == 0 {
		return nil
	}
	selected := make(map[AnnotationLocation]struct{}, len(regions)+len(destinations))
	for location := range regions {
		selected[location] = struct{}{}
	}
	for location := range destinations {
		selected[location] = struct{}{}
	}
	uses, err := r.linkReferenceUses(ctx, selected)
	if err != nil {
		return err
	}
	maximum, err := r.maxRewriteObjectID(ctx, result)
	if err != nil {
		return err
	}
	if maximum > math.MaxInt32-int64(len(selected))-1024 {
		return fmt.Errorf("PDF object number exceeds output limit")
	}
	locations := slices.Collect(maps.Keys(selected))
	slices.SortFunc(locations, compareAnnotationLocation)
	for _, location := range locations {
		if err := ctx.Err(); err != nil {
			return err
		}
		ref := location.Page
		if ref.Number <= 0 || ref.Generation < 0 || ref.Generation > 65535 {
			return fmt.Errorf("invalid PDF page reference")
		}
		value, err := r.Object(ref)
		if err != nil {
			return err
		}
		page, ok := value.(Dictionary)
		if !ok {
			return fmt.Errorf("invalid PDF page dictionary")
		}
		kind, err := r.Resolve(page["Type"])
		if err != nil {
			return err
		}
		if kind != Name("Page") {
			return fmt.Errorf("replacement target is not a PDF page")
		}
		updated, ok := result[ref].(Dictionary)
		if !ok {
			updated = maps.Clone(page)
			value, err := r.Resolve(updated["Annots"])
			if err != nil {
				return err
			}
			array, ok := value.(Array)
			if !ok {
				return fmt.Errorf("invalid PDF page annotations")
			}
			updated["Annots"] = slices.Clone(array)
			result[ref] = updated
		}
		page = updated
		annotations, ok := page["Annots"].(Array)
		if !ok || location.Index < 0 || location.Index >= len(annotations) {
			return fmt.Errorf("PDF annotation index out of range")
		}
		annotationRef, indirect := annotations[location.Index].(Reference)
		value, err = r.Resolve(annotations[location.Index])
		if err != nil {
			return err
		}
		dict, ok := value.(Dictionary)
		if !ok {
			return fmt.Errorf("invalid PDF link dictionary")
		}
		subtype, err := r.Resolve(dict["Subtype"])
		if err != nil {
			return err
		}
		if subtype != Name("Link") {
			return fmt.Errorf("replacement object is not a PDF link")
		}
		updated = maps.Clone(dict)
		updated["Subtype"], updated["P"] = Name("Link"), ref
		if region, ok := regions[location]; ok {
			points, err := region.quadPoints(ctx)
			if err != nil {
				return err
			}
			updated["Rect"] = Array{Real(region.Rect.XMin), Real(region.Rect.YMin), Real(region.Rect.XMax), Real(region.Rect.YMax)}
			delete(updated, "QuadPoints")
			if len(points) != 0 {
				updated["QuadPoints"] = points
			}
		}
		if destination, ok := destinations[location]; ok {
			if destination.replaceActions {
				delete(updated, "Dest")
				delete(updated, "A")
				if destination.action != nil {
					updated["A"] = destination.action
				}
			} else {
				if err := r.replaceDestination(updated, destination.destination); err != nil {
					return err
				}
			}
		}
		if !indirect || uses[annotationRef] != 1 {
			if dict["StructParent"] != nil {
				return fmt.Errorf("cannot split a shared or direct tagged PDF link")
			}
			maximum++
			annotationRef = Reference{Number: maximum}
		}
		result[annotationRef] = updated
		annotations[location.Index] = annotationRef
	}
	return nil
}

// linkReferenceUses 统计待修改链接的页面引用次数，独占链接保持原结构树引用
// 入参: ctx 取消上下文, locations 待修改的注解位置
// 返回: map[Reference]int 引用次数, error 页面或引用错误
func (r *Reader) linkReferenceUses(ctx context.Context, locations map[AnnotationLocation]struct{}) (map[Reference]int, error) {
	uses := make(map[Reference]int)
	for location := range locations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := r.Object(location.Page)
		if err != nil {
			return nil, err
		}
		page, ok := value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid PDF page dictionary")
		}
		value, err = r.Resolve(page["Annots"])
		if err != nil {
			return nil, err
		}
		array, ok := value.(Array)
		if !ok || location.Index < 0 || location.Index >= len(array) {
			return nil, fmt.Errorf("PDF annotation index out of range")
		}
		if ref, ok := array[location.Index].(Reference); ok {
			uses[ref] = 0
		}
	}
	if len(uses) == 0 {
		return uses, nil
	}
	err := r.WalkPages(ctx, func(_ int, page *Page) error {
		value, err := r.Resolve(page.Dictionary["Annots"])
		if err != nil {
			return err
		}
		array, _ := value.(Array)
		for _, value := range array {
			if ref, ok := value.(Reference); ok {
				if _, wanted := uses[ref]; wanted {
					uses[ref]++
				}
			}
		}
		return nil
	})
	return uses, err
}

// attachmentReplacements 更新附件名称树，保留其他名称树及未修改的文件引用
// 入参: ctx 取消上下文, options 替换配置, result 已有替换对象
// 返回: map[string]Object 动作使用的附件引用, error 名称树、附件或取消错误
func (r *Reader) attachmentReplacements(ctx context.Context, options RewriteOptions, result map[Reference]Object) (map[string]Object, error) {
	targets := make(map[string]bool)
	for actions := range options.actionSequences() {
		for _, action := range actions {
			if action.Attachment != nil {
				targets[action.Attachment.Key] = true
			}
		}
	}
	if len(options.Attachments) == 0 && len(targets) == 0 {
		return nil, nil
	}
	catalog, err := r.catalogDictionary()
	if err != nil {
		return nil, err
	}
	value, err := r.Resolve(catalog["Names"])
	if err != nil {
		return nil, err
	}
	names := Dictionary{}
	if value != nil {
		original, ok := value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid PDF names dictionary")
		}
		names = maps.Clone(original)
	}
	files := make(map[string]Object)
	if err := r.WalkNameTree(ctx, names["EmbeddedFiles"], func(key string, value Object) error {
		files[key] = value
		return nil
	}); err != nil {
		return nil, err
	}
	for key := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, changed := options.Attachments[key]; changed {
			continue
		}
		object, exists := files[key]
		if !exists {
			return nil, fmt.Errorf("PDF attachment target not found")
		}
		file, err := r.ReadFileSpecification(object)
		if err != nil {
			return nil, err
		}
		if file.Embedded == nil {
			return nil, fmt.Errorf("PDF attachment target has no embedded data")
		}
	}
	if len(options.Attachments) == 0 {
		return files, nil
	}
	root, ok := r.Trailer["Root"].(Reference)
	if !ok || result[root] != nil {
		return nil, fmt.Errorf("invalid or conflicting PDF catalog replacement")
	}
	number, err := r.maxRewriteObjectID(ctx, result)
	if err != nil {
		return nil, err
	}
	changed := false
	for _, key := range slices.Sorted(maps.Keys(options.Attachments)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file := options.Attachments[key]
		if file == nil {
			_, exists := files[key]
			changed = changed || exists
			delete(files, key)
			continue
		}
		spec, err := externalFileSpecification(FileSpecification{Name: file.Name, Description: file.Description})
		if err != nil {
			return nil, err
		}
		dict := Dictionary{"Type": Name("EmbeddedFile"), "Params": Dictionary{"Size": Integer(len(file.Data))}}
		if file.MediaType != "" {
			mediaType, parameters, err := mime.ParseMediaType(file.MediaType)
			if err != nil || len(parameters) != 0 || !strings.Contains(mediaType, "/") {
				return nil, fmt.Errorf("invalid embedded file media type")
			}
			dict["Subtype"] = Name(mediaType)
		}
		stream, err := appendRewriteObject(result, &number, &Stream{Dictionary: dict, Data: file.Data})
		if err != nil {
			return nil, err
		}
		spec["EF"] = Dictionary{"F": stream, "UF": stream}
		ref, err := appendRewriteObject(result, &number, spec)
		if err != nil {
			return nil, err
		}
		files[key] = ref
		changed = true
	}
	if !changed {
		return files, nil
	}
	if len(files) == 0 {
		delete(names, "EmbeddedFiles")
	} else {
		tree, err := rewriteNameTree(ctx, slices.Sorted(maps.Keys(files)), files, result, &number)
		if err != nil {
			return nil, err
		}
		original, err := r.Resolve(names["EmbeddedFiles"])
		if err != nil {
			return nil, err
		}
		if dict, ok := original.(Dictionary); ok {
			updated := maps.Clone(dict)
			delete(updated, "Names")
			delete(updated, "Kids")
			delete(updated, "Limits")
			maps.Copy(updated, tree)
			tree = updated
		}
		names["EmbeddedFiles"] = tree
	}
	updated := maps.Clone(catalog)
	if len(names) == 0 {
		delete(updated, "Names")
	} else {
		updated["Names"] = names
	}
	result[root] = updated
	return files, nil
}

// textReplacements 按页写入标准替换文本，复制内容流以隔离共享资源
// 入参: ctx 取消Context, changes 页面替换区段, result 已有替换对象, deferCompress 是否延后至内容变换阶段压缩, compressLevel 流压缩级别
// 返回: map[Reference][]byte 待变换的未压缩页面内容, bool 是否修改内容, error 参数、内容或取消错误
func (r *Reader) textReplacements(ctx context.Context, changes map[Reference][]TextReplacement, result map[Reference]Object, deferCompress bool, compressLevel int) (map[Reference][]byte, bool, error) {
	if len(changes) == 0 {
		return nil, false, nil
	}
	number, err := r.maxRewriteObjectID(ctx, result)
	if err != nil {
		return nil, false, err
	}
	var pending map[Reference][]byte
	if deferCompress {
		pending = make(map[Reference][]byte, len(changes))
	}
	seen := make(map[Reference]bool)
	matched := make(map[Reference]bool, len(changes))
	changed := false
	err = r.WalkPages(ctx, func(_ int, source *Page) error {
		if source.Reference != (Reference{}) {
			if seen[source.Reference] {
				return nil
			}
			seen[source.Reference] = true
		}
		spans, exists := changes[source.Reference]
		if !exists {
			return nil
		}
		matched[source.Reference] = true
		if len(spans) == 0 {
			return nil
		}
		content, err := source.ContentContext(ctx)
		if err != nil {
			return err
		}
		data, err := r.replaceContentText(ctx, content, source.Resources, spans)
		if err != nil {
			return err
		}
		if deferCompress {
			pending[source.Reference] = data
			changed = true
			return nil
		}
		encoded, err := compressPDFBytesLevel(ctx, data, compressLevel)
		if err != nil {
			return err
		}
		ref, err := appendRewriteObject(result, &number, &Stream{Dictionary: Dictionary{"Filter": Name("FlateDecode")}, Data: encoded, compressed: compressLevel == zlib.BestCompression})
		if err != nil {
			return err
		}
		page, err := r.rewriteDictionary(source.Reference, result)
		if err != nil {
			return err
		}
		page["Contents"] = ref
		result[source.Reference] = page
		changed = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(matched) != len(changes) {
		return nil, false, fmt.Errorf("PDF text replacement page is not in the page tree")
	}
	return pending, changed, ctx.Err()
}

// replaceContentText 在完整文字区段外写入ActualText，保留原始操作字节
// 入参: ctx 取消Context, data 解码内容, resources 页面资源, changes 替换区段
// 返回: []byte 更新内容, error 范围、标记或取消错误
func (r *Reader) replaceContentText(ctx context.Context, data []byte, resources Dictionary, changes []TextReplacement) ([]byte, error) {
	spans := slices.Clone(changes)
	slices.SortFunc(spans, func(a, b TextReplacement) int {
		if a.First < b.First {
			return -1
		}
		if a.First > b.First {
			return 1
		}
		return 0
	})
	texts := make([]String, len(spans))
	for i, span := range spans {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if span.First < 0 || span.Count <= 0 || span.First+span.Count <= span.First || i > 0 && span.First < spans[i-1].First+spans[i-1].Count {
			return nil, fmt.Errorf("invalid or overlapping PDF text replacement range")
		}
		var err error
		texts[i], err = EncodeTextString(span.Text)
		if err != nil {
			return nil, err
		}
	}
	p := pageInterpreter{reader: r, ctx: ctx, resources: resources, visitor: Visitor{MarkedContent: func(MarkedContentMark) error { return nil }}}
	var result bytes.Buffer
	var frames []int64
	var gstack []int64
	position, object, current := 0, 0, 0
	inside, replacing := false, false
	var frame int64 = -1
	var gframe int64 = -1
	depth, gdepth := 0, 0
	err := walkOperations(ctx, data, func(op Operation) error {
		switch op.Operator {
		case "q":
			if len(op.Operands) != 0 {
				return fmt.Errorf("invalid PDF graphics state save")
			}
			gstack = append(gstack, op.Offset)
		case "Q":
			if len(op.Operands) != 0 || len(gstack) == 0 {
				return fmt.Errorf("invalid PDF graphics state restore")
			}
			gstack = gstack[:len(gstack)-1]
			if replacing && len(gstack) < gdepth {
				return fmt.Errorf("PDF text replacement crosses graphics state boundary")
			}
		case "BMC", "BDC", "EMC", "MP", "DP":
			if err := p.markedContent(op); err != nil {
				return err
			}
			if replacing && p.replacement != nil {
				return fmt.Errorf("PDF text replacement contains ActualText")
			}
			if op.Operator == "BMC" || op.Operator == "BDC" {
				frames = append(frames, op.Offset)
			} else if op.Operator == "EMC" {
				frames = frames[:len(frames)-1]
				if replacing && len(frames) < depth {
					return fmt.Errorf("PDF text replacement crosses marked content boundary")
				}
			}
		case "BT":
			if inside || len(op.Operands) != 0 {
				return fmt.Errorf("invalid PDF text object begin")
			}
			inside = true
			if current < len(spans) && object == spans[current].First {
				if p.replacement != nil {
					return fmt.Errorf("PDF text replacement is enclosed by ActualText")
				}
				depth, frame = len(frames), -1
				if depth > 0 {
					frame = frames[depth-1]
				}
				gdepth, gframe = len(gstack), -1
				if gdepth > 0 {
					gframe = gstack[gdepth-1]
				}
				result.Write(data[position:int(op.Offset)])
				result.WriteString("\n/Span << /ActualText <")
				result.WriteString(hex.EncodeToString(texts[current]))
				result.WriteString("> >> BDC\n")
				position, replacing = int(op.Offset), true
			}
		case "ET":
			if !inside || len(op.Operands) != 0 {
				return fmt.Errorf("invalid PDF text object end")
			}
			inside = false
			object++
			if replacing && object == spans[current].First+spans[current].Count {
				if len(frames) != depth || depth > 0 && frames[depth-1] != frame {
					return fmt.Errorf("PDF text replacement crosses marked content boundary")
				}
				if len(gstack) != gdepth || gdepth > 0 && gstack[gdepth-1] != gframe {
					return fmt.Errorf("PDF text replacement crosses graphics state boundary")
				}
				end := int(op.Offset) + len(op.Operator)
				result.Write(data[position:end])
				result.WriteString("\nEMC\n")
				position, replacing = end, false
				current++
			}
		}
		return nil
	}, func(value Object) (Object, error) { return r.resourceColorSpace(value, resources) }, nil, true)
	if err != nil {
		return nil, err
	}
	if inside || len(frames) != 0 || current != len(spans) {
		return nil, fmt.Errorf("incomplete PDF text replacement range")
	}
	result.Write(data[position:])
	return result.Bytes(), ctx.Err()
}

// transformPageContent 逐页替换内容流，独立封装共享内容并保留已有页面修改
// 入参: ctx 取消Context, transform 内容变换, pending 文字替换后的未压缩页面内容, result 本次替换对象, compressLevel 流压缩级别
// 返回: error 读取、变换、写出或取消错误
func (r *Reader) transformPageContent(ctx context.Context, transform func(context.Context, *Page, []byte) ([]byte, error), pending map[Reference][]byte, result map[Reference]Object, compressLevel int) error {
	number, err := r.maxRewriteObjectID(ctx, result)
	if err != nil {
		return err
	}
	seen := make(map[Reference]bool)
	return r.rewriteReader(result).WalkPages(ctx, func(_ int, page *Page) error {
		if page.Reference != (Reference{}) {
			if seen[page.Reference] {
				return nil
			}
			seen[page.Reference] = true
		}
		raw, hasPending := pending[page.Reference]
		var input []byte
		if hasPending {
			input = bytes.Clone(raw)
		} else {
			var err error
			input, err = page.ContentContext(ctx)
			if err != nil {
				return err
			}
		}
		data, err := transform(ctx, page, input)
		if err != nil {
			return err
		}
		if data == nil {
			if !hasPending {
				return ctx.Err()
			}
			data = raw
		}
		encoded, err := compressPDFBytesLevel(ctx, data, compressLevel)
		if err != nil {
			return err
		}
		stream := &Stream{Dictionary: Dictionary{"Filter": Name("FlateDecode")}, Data: encoded, compressed: compressLevel == zlib.BestCompression}
		ref, err := appendRewriteObject(result, &number, stream)
		if err != nil {
			return err
		}
		dict, err := r.rewriteDictionary(page.Reference, result)
		if err != nil {
			return err
		}
		dict["Contents"] = ref
		result[page.Reference] = dict
		return ctx.Err()
	})
}

// actionSequences 按确定顺序遍历待写动作序列，不改变各序列内部顺序
// 返回: iter.Seq[[]NavigationAction] 动作序列迭代器
func (o RewriteOptions) actionSequences() iter.Seq[[]NavigationAction] {
	return func(yield func([]NavigationAction) bool) {
		if !yield(o.OpenActions) {
			return
		}
		for _, group := range []map[Reference][]NavigationAction{o.OutlineActions, o.PageOpenActions, o.PageCloseActions} {
			refs := slices.Collect(maps.Keys(group))
			slices.SortFunc(refs, compareReference)
			for _, ref := range refs {
				if !yield(group[ref]) {
					return
				}
			}
		}
		locations := slices.Collect(maps.Keys(o.LinkActions))
		slices.SortFunc(locations, compareAnnotationLocation)
		for _, location := range locations {
			if !yield(o.LinkActions[location]) {
				return
			}
		}
		screenPages := slices.Collect(maps.Keys(o.ScreenAnnotations))
		slices.SortFunc(screenPages, compareReference)
		for _, pageRef := range screenPages {
			for _, annotation := range o.ScreenAnnotations[pageRef] {
				if annotation != nil && !yield(annotation.Actions) {
					return
				}
			}
		}
	}
}

// quadPoints 校验链接矩形与凸四边形，生成PDF1.6链接坐标数组
// 入参: ctx 取消Context
// 返回: Array 顶点坐标, error 非有限值、越界或方向错误
func (r LinkRegion) quadPoints(ctx context.Context) (Array, error) {
	box := r.Rect
	for _, value := range [...]float64{box.XMin, box.YMin, box.XMax, box.YMax} {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("invalid PDF link rectangle")
		}
	}
	if box.XMin >= box.XMax || box.YMin >= box.YMax {
		return nil, fmt.Errorf("empty PDF link rectangle")
	}
	var result Array
	for _, quad := range r.Quads {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for i, point := range quad {
			if math.IsNaN(point.X) || math.IsNaN(point.Y) || point.X < box.XMin || point.X > box.XMax || point.Y < box.YMin || point.Y > box.YMax {
				return nil, fmt.Errorf("PDF link vertex lies outside its rectangle")
			}
			a, b := quad[(i+1)%4], quad[(i+2)%4]
			cross := (a.X-point.X)*(b.Y-a.Y) - (a.Y-point.Y)*(b.X-a.X)
			if cross <= 0 || math.IsNaN(cross) || math.IsInf(cross, 0) {
				return nil, fmt.Errorf("PDF link quadrilateral must be convex and counterclockwise")
			}
			result = append(result, Real(point.X), Real(point.Y))
		}
	}
	return result, nil
}

// ensureMaps 惰性初始化引用与内联容器去重映射，保证值拷贝共享底层表
func (c *rewriteObjectCopy) ensureMaps() {
	if c.copied == nil {
		c.copied = make(map[rewriteObjectIdentity]Reference)
	}
	if c.refCopied == nil {
		c.refCopied = make(map[rewriteRefIdentity]Reference)
	}
	if c.pinned == nil {
		c.pinned = make(map[rewriteObjectIdentity]Object)
	}
}

// copy 保留资源图中的共享、循环及流编码，移除源文件的加密过滤器
// 入参: value 源对象, depth 直接嵌套深度
// 返回: Object 独立对象或输出引用, error 引用、类型、过滤器或取消错误
func (c *rewriteObjectCopy) copy(value Object, depth int) (Object, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	if depth > 256 {
		return nil, fmt.Errorf("excessive PDF resource nesting")
	}
	c.ensureMaps()
	sourceKey := c.source
	if sourceKey != nil && sourceKey.owner != nil {
		sourceKey = sourceKey.owner
	}
	var sourceRefs []Reference
	if ref, ok := value.(Reference); ok {
		if c.source == nil {
			return nil, fmt.Errorf("PDF resource reference has no source reader")
		}
		cur := ref
		var seen map[Reference]bool
		for {
			if err := c.ctx.Err(); err != nil {
				return nil, err
			}
			if outRef, exists := c.refCopied[rewriteRefIdentity{source: sourceKey, ref: cur}]; exists {
				for _, prev := range sourceRefs {
					c.refCopied[rewriteRefIdentity{source: sourceKey, ref: prev}] = outRef
				}
				return outRef, nil
			}
			if seen[cur] {
				return nil, fmt.Errorf("cyclic indirect reference %d %d", cur.Number, cur.Generation)
			}
			if seen == nil {
				seen = make(map[Reference]bool)
			}
			seen[cur] = true
			sourceRefs = append(sourceRefs, cur)
			resolved, err := c.source.Object(cur)
			if err != nil {
				return nil, err
			}
			next, isNextRef := resolved.(Reference)
			if !isNextRef {
				value = resolved
				break
			}
			cur = next
		}
	}
	var id rewriteObjectIdentity
	switch v := value.(type) {
	case nil, Boolean, Integer:
		return value, nil
	case Name:
		if !validPDFName(v) {
			return nil, fmt.Errorf("null byte in PDF name")
		}
		return v, nil
	case Real:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, fmt.Errorf("invalid PDF resource number")
		}
		return v, nil
	case String:
		return String(bytes.Clone(v)), nil
	case Dictionary:
		id = rewriteObjectIdentity{kind: 'd', pointer: reflect.ValueOf(v).Pointer()}
	case Array:
		id = rewriteObjectIdentity{kind: 'a', pointer: reflect.ValueOf(v).Pointer(), length: len(v)}
	case *Stream:
		if v == nil {
			return nil, fmt.Errorf("missing PDF resource stream")
		}
		id = rewriteObjectIdentity{kind: 's', pointer: reflect.ValueOf(v).Pointer()}
	default:
		return nil, fmt.Errorf("invalid PDF resource object")
	}
	if ref, exists := c.copied[id]; exists {
		for _, prev := range sourceRefs {
			c.refCopied[rewriteRefIdentity{source: sourceKey, ref: prev}] = ref
		}
		return ref, nil
	}
	ref, err := appendRewriteObject(c.objects, c.number, nil)
	if err != nil {
		return nil, err
	}
	if len(sourceRefs) > 0 {
		for _, prev := range sourceRefs {
			c.refCopied[rewriteRefIdentity{source: sourceKey, ref: prev}] = ref
		}
	} else {
		c.copied[id] = ref
		c.pinned[id] = value
	}
	switch v := value.(type) {
	case Dictionary:
		result := make(Dictionary, len(v))
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if !validPDFName(key) {
				return nil, fmt.Errorf("null byte in PDF name")
			}
			result[key], err = c.copy(v[key], depth+1)
			if err != nil {
				return nil, err
			}
		}
		c.objects[ref] = result
	case Array:
		result := make(Array, len(v))
		for i, value := range v {
			result[i], err = c.copy(value, depth+1)
			if err != nil {
				return nil, err
			}
		}
		c.objects[ref] = result
	case *Stream:
		c.objects[ref], err = c.copyStream(v, depth)
		if err != nil {
			return nil, err
		}
	}
	return ref, c.ctx.Err()
}

// copyStream 复制流编码及参数，将资源引用迁移到输出对象
// 入参: stream 源数据流, depth 直接嵌套深度
// 返回: *Stream 独立数据流, error 参数、引用或取消错误
func (c *rewriteObjectCopy) copyStream(stream *Stream, depth int) (*Stream, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	c.ensureMaps()
	dict := make(Dictionary, len(stream.Dictionary))
	nested := *c
	if !c.source.ownsObject(stream.reader, stream.cache) {
		nested.source = stream.reader
	}
	filters, parameters, err := stream.filterChain(nested.source)
	if err != nil {
		return nil, err
	}
	for i, filter := range filters {
		if name, ok := filter.(Name); ok && !validPDFName(name) {
			return nil, fmt.Errorf("null byte in PDF name")
		}
		if filter != Name("Crypt") {
			continue
		}
		param, _ := parameters[i].(Dictionary)
		if i != 0 || param["Name"] != nil && param["Name"] != Name("Identity") {
			return nil, &UnsupportedError{Feature: "stream crypt filter"}
		}
	}
	if len(filters) != 0 && filters[0] == Name("Crypt") {
		filters, parameters = filters[1:], parameters[1:]
	}
	for _, key := range slices.Sorted(maps.Keys(stream.Dictionary)) {
		if !validPDFName(key) {
			return nil, fmt.Errorf("null byte in PDF name")
		}
		if key == "Length" || key == "Filter" || key == "DecodeParms" {
			continue
		}
		dict[key], err = nested.copy(stream.Dictionary[key], depth+1)
		if err != nil {
			return nil, err
		}
	}
	if len(filters) == 1 {
		dict["Filter"] = filters[0]
		if parameters[0] != nil {
			dict["DecodeParms"], err = nested.copy(parameters[0], depth+1)
		}
	} else if len(filters) > 1 {
		dict["Filter"] = filters
		dict["DecodeParms"], err = nested.copy(parameters, depth+1)
	}
	if err != nil {
		return nil, err
	}
	return &Stream{Dictionary: dict, Data: bytes.Clone(stream.Data)}, c.ctx.Err()
}
