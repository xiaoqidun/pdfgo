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
	"fmt"
	"image"
	"image/color"
	"io"
	"io/fs"
	"math"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf16"
	"unicode/utf8"

	basefont "github.com/xiaoqidun/pdfgo/internal/base/font"
)

// 常用纸张尺寸常量（单位：PDF点，1英寸=72点）与默认生成器标识
const (
	PageA4Width      = 595.28
	PageA4Height     = 841.89
	PageLetterWidth  = 612.0
	PageLetterHeight = 792.0
	pdfProducer      = "xiaoqidun/pdfgo"
)

// symbolEncodeTable与zapfDingbatsEncodeTable惰性初始化槽位
var (
	symbolEncodeTableOnce       sync.Once
	symbolEncodeTableVal        *standardEncodingTable
	zapfDingbatsEncodeTableOnce sync.Once
	zapfDingbatsEncodeTableVal  *standardEncodingTable
)

// standardGlyphSlot 记录标准Symbol或ZapfDingbats字体的单字节编码与AFM字形名
type standardGlyphSlot struct {
	code byte
	name string
}

// standardEncodingTable 保存标准符号字体的只读Unicode反向映射表
type standardEncodingTable struct {
	byRune map[rune]standardGlyphSlot
}

// DocumentOptions 配置新建PDF文档的压缩、加密、交叉引用、并发写出、字体查找与图像编码策略
type DocumentOptions struct {
	Compress         *bool
	CompressionLevel int
	LegacyXRef       bool
	Workers          int
	Fonts            FontOptions
	TextShaper       TextShaper
	ImageOptions     ImageWriteOptions
	Encryption       *EncryptionOptions
}

// StreamDocument 提供支持逐页即时落盘、批量并发压缩与未知总页数平衡页面树的流式PDF文档构建器，默认PDF 1.7（AES-256加密时输出PDF 2.0）
type StreamDocument struct {
	ctx      context.Context
	doc      *Document
	sw       *StreamWriter
	flushed  []streamFlushedPage
	finished bool
}

// streamFlushedPage 保存已落盘页面的轻量元数据，释放原始页面内容流字节
type streamFlushedPage struct {
	width      float64
	height     float64
	cropBox    *Rectangle
	rotation   int
	contentRef Reference
	fonts      []Name
	images     []Name
	gs         []Name
}

// DocumentFont 表示已注册到Document的可复用字体句柄
type DocumentFont struct {
	doc        *Document
	resName    Name
	standard   bool
	baseName   string
	face       *basefont.Face
	usedGIDs   map[uint16]struct{}
	usedText   map[uint16]string
	usedWidths map[uint16]float64
	pdfFont    *Font
}

// Document 管理从零构建的PDF文档页面、字体、图像资源并流式写出，默认PDF 1.7（AES-256加密时输出PDF 2.0）
type Document struct {
	ctx        context.Context
	opts       DocumentOptions
	compress   bool
	info       DocumentInfo
	resolver   *basefont.Resolver
	pages      []*PageBuilder
	fonts      []*DocumentFont
	stdFonts   map[string]*DocumentFont
	images     []*docImageEntry
	imageByID  map[image.Image]*docImageEntry
	jpegByHash map[[32]byte]*docImageEntry
	extStates  []*docExtState
	gsByKey    map[docExtStateKey]Name
}

// docImageEntry 记录文档内共享复用的位图或直通JPEG图像资源
type docImageEntry struct {
	resName Name
	img     image.Image
	jpeg    *docJPEGImage
}

// docJPEGImage 保存经校验可零重编码直通嵌入的JPEG图像载荷与元信息
type docJPEGImage struct {
	data       []byte
	width      int
	height     int
	colorSpace Name
	invertCMYK bool
}

// docExtStateKey 唯一标识透明度与混合模式扩展图形状态
type docExtStateKey struct {
	fillAlpha   int
	strokeAlpha int
	blendMode   Name
}

// docExtState 保存扩展图形状态名称与键值
type docExtState struct {
	name Name
	key  docExtStateKey
}

// pageBuilderState 保存PageBuilder图形状态栈中的透明度与混合模式快照
type pageBuilderState struct {
	fillA   float64
	strokeA float64
	blend   Name
}

// PageBuilder 提供单页PDF矢量、图像、文本绘制能力（原点左下角、Y轴向上、单位pt）
type PageBuilder struct {
	doc        *Document
	width      float64
	height     float64
	cropBox    *Rectangle
	rotation   int
	buf        bytes.Buffer
	fonts      map[Name]*DocumentFont
	images     map[Name]*docImageEntry
	gs         map[Name]bool
	fillA      float64
	strokeA    float64
	blend      Name
	stateStack []pageBuilderState
	flushed    bool
	err        error
}

// preparedEmbeddedFont 保存并发子集化产出的只读字体流、宽度数组与ToUnicode CMap
type preparedEmbeddedFont struct {
	baseFontName Name
	cidSubtype   Name
	fontFileKey  Name
	fontFileDict Dictionary
	fontData     []byte
	wArray       Array
	toUnicode    []byte
}

// symbolEncodeTable 懒加载Symbol标准字体的Unicode到单字节编码反向表
// 返回: *standardEncodingTable 反向映射表
func symbolEncodeTable() *standardEncodingTable {
	symbolEncodeTableOnce.Do(func() {
		symbolEncodeTableVal = buildStandardEncodingTable("Symbol", false)
	})
	return symbolEncodeTableVal
}

// zapfDingbatsEncodeTable 懒加载ZapfDingbats标准字体的Unicode到单字节编码反向表
// 返回: *standardEncodingTable 反向映射表
func zapfDingbatsEncodeTable() *standardEncodingTable {
	zapfDingbatsEncodeTableOnce.Do(func() {
		zapfDingbatsEncodeTableVal = buildStandardEncodingTable("ZapfDingbats", true)
	})
	return zapfDingbatsEncodeTableVal
}

// NewDocument 创建新的空白PDF文档构建器
// 入参: opts 构建选项
// 返回: *Document 文档构建器
func NewDocument(opts DocumentOptions) *Document {
	compress := true
	if opts.Compress != nil {
		compress = *opts.Compress
	}
	iopts := basefont.Options{
		Dirs:          opts.Fonts.Dirs,
		FS:            opts.Fonts.FS,
		DisableSystem: opts.Fonts.DisableSystem,
	}
	if opts.Fonts.Lookup != nil {
		lookup := opts.Fonts.Lookup
		iopts.Lookup = func(q basefont.Query) ([]byte, int, error) {
			return lookup(FontQuery{Name: q.Name, Bold: q.Bold, Italic: q.Italic})
		}
	}
	return &Document{
		opts:       opts,
		compress:   compress,
		info:       DocumentInfo{Producer: pdfProducer},
		resolver:   basefont.NewResolver(iopts),
		stdFonts:   make(map[string]*DocumentFont),
		imageByID:  make(map[image.Image]*docImageEntry),
		jpegByHash: make(map[[32]byte]*docImageEntry),
		gsByKey:    make(map[docExtStateKey]Name),
	}
}

// NewStreamDocument 创建逐页即时落盘的流式PDF文档构建器，默认PDF 1.7（AES-256加密时输出PDF 2.0）
// 入参: ctx 取消上下文, w 目标输出流, opts 构建选项
// 返回: *StreamDocument 流式文档构建器, error 初始化错误
func NewStreamDocument(ctx context.Context, w io.Writer, opts DocumentOptions) (*StreamDocument, error) {
	if w == nil {
		return nil, fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	doc := NewDocument(opts)
	doc.ctx = ctx
	compress := doc.compress
	sw, err := NewStreamWriter(ctx, w, StreamWriterOptions{
		PageCount:        0,
		Compress:         &compress,
		CompressionLevel: opts.CompressionLevel,
		LegacyXRef:       opts.LegacyXRef,
		Encryption:       opts.Encryption,
	})
	if err != nil {
		return nil, err
	}
	return &StreamDocument{ctx: ctx, doc: doc, sw: sw}, nil
}

// collectDocumentUsedFonts 收集文档内全部页面使用到的字体资源名称集合
// 入参: pages 页面列表
// 返回: map[Name]bool 已用字体名集合
func collectDocumentUsedFonts(pages []*PageBuilder) map[Name]bool {
	used := make(map[Name]bool)
	for _, page := range pages {
		for name := range page.fonts {
			used[name] = true
		}
	}
	return used
}

// buildDynamicPageTree 为动态页数流式文档构造64叉平衡页面树结构
// 入参: sw 流式写出器, pageRefs 全部页面引用
// 返回: []streamPageTreeNode 内部节点列表, []Reference 各页直接父节点引用, Reference 根节点引用
func buildDynamicPageTree(sw *StreamWriter, pageRefs []Reference) ([]streamPageTreeNode, []Reference, Reference) {
	parents := make([]Reference, len(pageRefs))
	if len(pageRefs) <= streamPagesTreeDegree {
		rootRef := sw.AllocRef()
		for i := range pageRefs {
			parents[i] = rootRef
		}
		return []streamPageTreeNode{{ref: rootRef, kids: pageRefs, count: len(pageRefs)}}, parents, rootRef
	}
	var allNodes []streamPageTreeNode
	var curRefs []Reference
	var curCounts []int
	var curIdx []int
	for start := 0; start < len(pageRefs); start += streamPagesTreeDegree {
		end := min(start+streamPagesTreeDegree, len(pageRefs))
		ref := sw.AllocRef()
		for i := start; i < end; i++ {
			parents[i] = ref
		}
		idx := len(allNodes)
		allNodes = append(allNodes, streamPageTreeNode{ref: ref, kids: pageRefs[start:end], count: end - start})
		curRefs = append(curRefs, ref)
		curCounts = append(curCounts, end-start)
		curIdx = append(curIdx, idx)
	}
	for len(curRefs) > 1 {
		var nextRefs []Reference
		var nextCounts []int
		var nextIdx []int
		for start := 0; start < len(curRefs); start += streamPagesTreeDegree {
			end := min(start+streamPagesTreeDegree, len(curRefs))
			ref := sw.AllocRef()
			total := 0
			kids := make([]Reference, end-start)
			for j := start; j < end; j++ {
				allNodes[curIdx[j]].parent = ref
				kids[j-start] = curRefs[j]
				total += curCounts[j]
			}
			idx := len(allNodes)
			allNodes = append(allNodes, streamPageTreeNode{ref: ref, kids: kids, count: total})
			nextRefs = append(nextRefs, ref)
			nextCounts = append(nextCounts, total)
			nextIdx = append(nextIdx, idx)
		}
		curRefs = nextRefs
		curCounts = nextCounts
		curIdx = nextIdx
	}
	return allNodes, parents, curRefs[0]
}

// sanitizePSFontName 清洗PostScript字体名为PDF名称允许的ASCII可见字符
// 入参: name 原始字体名
// 返回: string 合法PDF名称文本
func sanitizePSFontName(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c > 0x20 && c < 0x7F && c != '/' && c != '(' && c != ')' && c != '<' && c != '>' && c != '[' && c != ']' && c != '{' && c != '}' && c != '%' && c != '#' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// subsetTag 按字体名与字形集合生成确定性6位大写子集前缀
// 入参: name 字体名, gids 已排序字形编号
// 返回: string 6位大写字母标签
func subsetTag(name string, gids []uint16) string {
	h := sha256.New()
	_, _ = h.Write([]byte(name))
	var b [2]byte
	for _, g := range gids {
		b[0], b[1] = byte(g>>8), byte(g)
		_, _ = h.Write(b[:])
	}
	sum := h.Sum(nil)
	var tag [6]byte
	for i := range tag {
		tag[i] = 'A' + (sum[i] % 26)
	}
	return string(tag[:])
}

// buildCIDWidthArray 按连续CID区段压缩构建CIDFont /W数组
// 入参: cids 已排序CID, widths 已记录宽度, face 字体面
// 返回: Array PDF /W数组
func buildCIDWidthArray(cids []uint16, widths map[uint16]float64, face *basefont.Face) Array {
	var out Array
	for i := 0; i < len(cids); {
		start := cids[i]
		var run Array
		prev := start
		for i < len(cids) {
			cur := cids[i]
			if len(run) > 0 && cur != prev+1 {
				break
			}
			w, ok := widths[cur]
			if !ok {
				if gid, found := face.GlyphByCID(cur); found {
					w = face.Advance(gid)
				} else {
					w = face.Advance(cur)
				}
			}
			run = append(run, Real(math.Round(w*100)/100))
			prev = cur
			i++
		}
		out = append(out, Integer(start), run)
	}
	return out
}

// buildToUnicodeCMap 生成标准PDF ToUnicode CMap字节流，将连续同高字节单码点区间折叠为beginbfrange以缩减体积并加速解析
// 入参: cids 已排序CID列表, texts CID到Unicode文本映射
// 返回: []byte CMap字节流
func buildToUnicodeCMap(cids []uint16, texts map[uint16]string) []byte {
	type charEntry struct {
		cid  uint16
		text string
	}
	type rangeEntry struct {
		start     uint16
		end       uint16
		startRune uint16
	}
	chars := make([]charEntry, 0, len(cids))
	var ranges []rangeEntry
	n := len(cids)
	for i := 0; i < n; {
		cid := cids[i]
		text := texts[cid]
		if text == "" {
			i++
			continue
		}
		r, sz := utf8.DecodeRuneInString(text)
		if sz == len(text) && r >= 0 && r <= 0xFFFF && (r < 0xD800 || r > 0xDFFF) {
			startCID := cid
			endCID := cid
			startU := uint16(r)
			endU := startU
			j := i + 1
			for j < n {
				nc := cids[j]
				if uint32(nc) != uint32(endCID)+1 || (nc&0xFF00) != (startCID&0xFF00) {
					break
				}
				nt := texts[nc]
				if nt == "" {
					break
				}
				nr, nsz := utf8.DecodeRuneInString(nt)
				if nsz != len(nt) || nr < 0 || nr > 0xFFFF || uint32(nr) != uint32(endU)+1 || (uint16(nr)&0xFF00) != (startU&0xFF00) {
					break
				}
				endCID = nc
				endU = uint16(nr)
				j++
			}
			if endCID > startCID {
				ranges = append(ranges, rangeEntry{start: startCID, end: endCID, startRune: startU})
				i = j
				continue
			}
		}
		chars = append(chars, charEntry{cid: cid, text: text})
		i++
	}
	var buf bytes.Buffer
	buf.Grow(256 + len(ranges)*22 + len(chars)*16)
	buf.WriteString("/CIDInit /ProcSet findresource begin\n")
	buf.WriteString("12 dict begin\n")
	buf.WriteString("begincmap\n")
	buf.WriteString("/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def\n")
	buf.WriteString("/CMapName /Adobe-Identity-UCS def\n")
	buf.WriteString("/CMapType 2 def\n")
	buf.WriteString("1 begincodespacerange\n<0000> <FFFF>\nendcodespacerange\n")
	for i := 0; i < len(ranges); i += 100 {
		end := min(i+100, len(ranges))
		buf.WriteString(strconv.Itoa(end - i))
		buf.WriteString(" beginbfrange\n")
		for _, item := range ranges[i:end] {
			buf.WriteByte('<')
			writeHexUint16(&buf, item.start)
			buf.WriteString("> <")
			writeHexUint16(&buf, item.end)
			buf.WriteString("> <")
			writeHexUint16(&buf, item.startRune)
			buf.WriteString(">\n")
		}
		buf.WriteString("endbfrange\n")
	}
	for i := 0; i < len(chars); i += 100 {
		end := min(i+100, len(chars))
		buf.WriteString(strconv.Itoa(end - i))
		buf.WriteString(" beginbfchar\n")
		for _, item := range chars[i:end] {
			buf.WriteByte('<')
			writeHexUint16(&buf, item.cid)
			buf.WriteString("> <")
			for _, u := range utf16.Encode([]rune(item.text)) {
				writeHexUint16(&buf, u)
			}
			buf.WriteString(">\n")
		}
		buf.WriteString("endbfchar\n")
	}
	buf.WriteString("endcmap\nCMapName currentdict /CMap defineresource pop\nend\nend\n")
	return buf.Bytes()
}

// writeHexUint16 将16位无符号整数以4位大写十六进制零分配写入缓冲
// 入参: buf 目标缓冲, v 16位整数
func writeHexUint16(buf *bytes.Buffer, v uint16) {
	const digits = "0123456789ABCDEF"
	buf.WriteByte(digits[(v>>12)&0xF])
	buf.WriteByte(digits[(v>>8)&0xF])
	buf.WriteByte(digits[(v>>4)&0xF])
	buf.WriteByte(digits[v&0xF])
}

// buildDocumentInfoDict 将DocumentInfo编码为PDF Info字典
// 入参: info 文档元信息
// 返回: Dictionary PDF信息字典, error 编码错误
func buildDocumentInfoDict(info DocumentInfo) (Dictionary, error) {
	dict := Dictionary{}
	setStr := func(key Name, val string) error {
		if val == "" {
			return nil
		}
		s, err := EncodeTextString(val)
		if err != nil {
			return err
		}
		dict[key] = s
		return nil
	}
	for _, item := range []struct {
		k Name
		v string
	}{
		{"Title", info.Title},
		{"Author", info.Author},
		{"Subject", info.Subject},
		{"Keywords", info.Keywords},
		{"Creator", info.Creator},
		{"Producer", info.Producer},
		{"CreationDate", info.CreationDate},
		{"ModDate", info.ModDate},
	} {
		if err := setStr(item.k, item.v); err != nil {
			return nil, err
		}
	}
	if info.Trapped != "" {
		dict["Trapped"] = info.Trapped
	}
	for k, v := range info.Custom {
		if k == "" || !validPDFName(k) {
			continue
		}
		if err := setStr(k, v); err != nil {
			return nil, err
		}
	}
	return dict, nil
}

// buildStandardEncodingTable 基于标准Symbol或ZapfDingbats AFM构建Unicode反向编码表
// 入参: fontName 标准字体名, dingbat 是否为ZapfDingbats
// 返回: *standardEncodingTable 反向编码表
func buildStandardEncodingTable(fontName string, dingbat bool) *standardEncodingTable {
	byRune := make(map[rune]standardGlyphSlot, 256)
	metrics, err := loadCoreFontMetrics(fontName)
	if err != nil || metrics == nil {
		return &standardEncodingTable{byRune: byRune}
	}
	for code, name := range metrics.names {
		if name == "" {
			continue
		}
		text, ok := glyphNameUnicodeLookup(name, dingbat)
		if !ok || text == "" {
			continue
		}
		r, size := utf8.DecodeRuneInString(text)
		if r == utf8.RuneError || size != len(text) {
			continue
		}
		if _, exists := byRune[r]; !exists {
			byRune[r] = standardGlyphSlot{code: byte(code), name: name}
		}
	}
	if !dingbat {
		for alias, canonical := range map[rune]rune{
			'\u0394': '\u2206',
			'\u2206': '\u0394',
			'\u03A9': '\u2126',
			'\u2126': '\u03A9',
			'\u03BC': '\u00B5',
			'\u00B5': '\u03BC',
			'-':      '\u2212',
			'\u00A0': ' ',
		} {
			if _, exists := byRune[alias]; !exists {
				if slot, ok := byRune[canonical]; ok {
					byRune[alias] = slot
				}
			}
		}
	}
	return &standardEncodingTable{byRune: byRune}
}

// encodeStandardFontBytes 按标准Core14字体对应的内置或WinAnsi编码将UTF-8文本编码为单字节序列
// 入参: baseName 标准字体规范名, text UTF-8字符串
// 返回: []byte 编码后的单字节序列
func encodeStandardFontBytes(baseName, text string) []byte {
	switch baseName {
	case "Symbol":
		tbl := symbolEncodeTable()
		out := make([]byte, 0, len(text))
		for _, r := range text {
			if slot, ok := tbl.byRune[r]; ok {
				out = append(out, slot.code)
			} else {
				out = append(out, '?')
			}
		}
		return out
	case "ZapfDingbats":
		tbl := zapfDingbatsEncodeTable()
		out := make([]byte, 0, len(text))
		for _, r := range text {
			if slot, ok := tbl.byRune[r]; ok {
				out = append(out, slot.code)
			} else {
				out = append(out, ' ')
			}
		}
		return out
	default:
		return encodeWinAnsiBytes(text)
	}
}

// encodeWinAnsiBytes 将UTF-8文本编码为WinAnsi单字节序列供Core14标准字体使用
// 入参: text UTF-8字符串
// 返回: []byte WinAnsi编码字节
func encodeWinAnsiBytes(text string) []byte {
	out := make([]byte, 0, len(text))
	for _, r := range text {
		if b, ok := winAnsiByte(r); ok {
			out = append(out, b)
		} else {
			out = append(out, '?')
		}
	}
	return out
}

// winAnsiByte 将常见Unicode标点与拉丁字符映射为WinAnsi单字节
// 入参: r Unicode码点
// 返回: byte WinAnsi字节, bool 是否存在映射
func winAnsiByte(r rune) (byte, bool) {
	if r >= 0x20 && r <= 0x7E {
		return byte(r), true
	}
	if r >= 0xA0 && r <= 0xFF {
		return byte(r), true
	}
	switch r {
	case 0x20AC:
		return 0x80, true
	case 0x201A:
		return 0x82, true
	case 0x0192:
		return 0x83, true
	case 0x201E:
		return 0x84, true
	case 0x2026:
		return 0x85, true
	case 0x2020:
		return 0x86, true
	case 0x2021:
		return 0x87, true
	case 0x02C6:
		return 0x88, true
	case 0x2030:
		return 0x89, true
	case 0x0160:
		return 0x8A, true
	case 0x2039:
		return 0x8B, true
	case 0x0152:
		return 0x8C, true
	case 0x017D:
		return 0x8E, true
	case 0x2018:
		return 0x91, true
	case 0x2019:
		return 0x92, true
	case 0x201C:
		return 0x93, true
	case 0x201D:
		return 0x94, true
	case 0x2022:
		return 0x95, true
	case 0x2013:
		return 0x96, true
	case 0x2014:
		return 0x97, true
	case 0x02DC:
		return 0x98, true
	case 0x2122:
		return 0x99, true
	case 0x0161:
		return 0x9A, true
	case 0x203A:
		return 0x9B, true
	case 0x0153:
		return 0x9C, true
	case 0x017E:
		return 0x9E, true
	case 0x0178:
		return 0x9F, true
	}
	return 0, false
}

// coreWinAnsiGlyphName 返回常见ASCII与标点字符在AFM中的标准字形名称
// 入参: r Unicode码点
// 返回: string AFM字形名
func coreWinAnsiGlyphName(r rune) string {
	if b, ok := winAnsiByte(r); ok && int(b) < len(pdfWinAnsiNames) {
		name := pdfWinAnsiNames[b]
		if name != ".notdef" {
			return name
		}
	}
	return ""
}

// coreFontGlyphName 按标准Core14字体类别返回Unicode码点对应的AFM字形名称
// 入参: baseName 标准字体规范名, r Unicode码点
// 返回: string AFM字形名
func coreFontGlyphName(baseName string, r rune) string {
	switch baseName {
	case "Symbol":
		if slot, ok := symbolEncodeTable().byRune[r]; ok {
			return slot.name
		}
		return ""
	case "ZapfDingbats":
		if slot, ok := zapfDingbatsEncodeTable().byRune[r]; ok {
			return slot.name
		}
		return ""
	default:
		return coreWinAnsiGlyphName(r)
	}
}

// prepareEmbeddedFont 构建单个嵌入字体的子集字节流、宽度表与ToUnicode CMap，纯计算可并发执行
// 入参: f 文档字体句柄
// 返回: preparedEmbeddedFont 预计算字体数据
func prepareEmbeddedFont(f *DocumentFont) preparedEmbeddedFont {
	gids := make([]uint16, 0, len(f.usedGIDs)+1)
	gids = append(gids, 0)
	for gid := range f.usedGIDs {
		if gid != 0 {
			gids = append(gids, gid)
		}
	}
	sort.Slice(gids, func(i, j int) bool { return gids[i] < gids[j] })
	cids := make([]uint16, 0, len(f.usedText)+1)
	cids = append(cids, 0)
	for cid := range f.usedText {
		if cid != 0 {
			cids = append(cids, cid)
		}
	}
	sort.Slice(cids, func(i, j int) bool { return cids[i] < cids[j] })
	tag := subsetTag(f.baseName, gids)
	res := preparedEmbeddedFont{
		baseFontName: Name(tag + "+" + f.baseName),
		wArray:       buildCIDWidthArray(cids, f.usedWidths, f.face),
		toUnicode:    buildToUnicodeCMap(cids, f.usedText),
	}
	if f.face.Kind == basefont.KindTrueType {
		res.cidSubtype = "CIDFontType2"
		res.fontFileKey = "FontFile2"
		sub, err := basefont.SubsetTTF(f.pdfFont.Program, 0, gids)
		if err != nil {
			sub = f.pdfFont.Program
		}
		res.fontData = sub
		res.fontFileDict = Dictionary{"Length1": Integer(len(sub))}
	} else {
		res.cidSubtype = "CIDFontType0"
		res.fontFileKey = "FontFile3"
		sub, err := basefont.SubsetCFF(f.pdfFont.Program, 0, gids)
		if err != nil {
			sub = f.pdfFont.Program
		}
		res.fontData = sub
		res.fontFileDict = Dictionary{"Subtype": Name("OpenType")}
	}
	return res
}

// SetInfo 设置文档标题、作者、时间等元信息；Producer为空且含其他字段时保留默认标识，传全零DocumentInfo{}清空全部元信息
// 入参: info 元信息
func (d *Document) SetInfo(info DocumentInfo) {
	if info.Producer == "" && (info.Title != "" || info.Author != "" || info.Subject != "" || info.Keywords != "" || info.Creator != "" || info.CreationDate != "" || info.ModDate != "" || info.Trapped != "" || len(info.Custom) > 0) {
		info.Producer = pdfProducer
	}
	d.info = info
}

// PageCount 返回当前已添加的页数
// 返回: int 页数
func (d *Document) PageCount() int {
	return len(d.pages)
}

// AddPage 向文档追加指定尺寸（单位pt）的新页面
// 入参: width 页面宽度, height 页面高度
// 返回: *PageBuilder 页面绘制构造器
func (d *Document) AddPage(width, height float64) *PageBuilder {
	if width <= 0 {
		width = PageA4Width
	}
	if height <= 0 {
		height = PageA4Height
	}
	p := &PageBuilder{
		doc:     d,
		width:   width,
		height:  height,
		fonts:   make(map[Name]*DocumentFont),
		images:  make(map[Name]*docImageEntry),
		gs:      make(map[Name]bool),
		fillA:   1,
		strokeA: 1,
		blend:   "Normal",
	}
	d.pages = append(d.pages, p)
	return p
}

// AddStandardFont 注册PDF 14种标准核心字体之一（免嵌入）
// 入参: name 标准字体名（如Helvetica、Times-Roman、Courier、Symbol、ZapfDingbats）
// 返回: *DocumentFont 字体句柄, error 不支持的名称错误
func (d *Document) AddStandardFont(name string) (*DocumentFont, error) {
	canonical := name
	if coreFontSlotIndex(canonical) < 0 {
		canonical = coreFontAlias(name)
	}
	metrics, err := loadCoreFontMetrics(canonical)
	if err != nil {
		return nil, err
	}
	if metrics == nil {
		return nil, fmt.Errorf("unknown standard PDF font %q", name)
	}
	if existing, ok := d.stdFonts[canonical]; ok {
		return existing, nil
	}
	resName := Name("F" + strconv.Itoa(len(d.fonts)+1))
	df := &DocumentFont{
		doc:      d,
		resName:  resName,
		standard: true,
		baseName: canonical,
	}
	d.fonts = append(d.fonts, df)
	d.stdFonts[canonical] = df
	return df, nil
}

// AddFont 从内存字节注册TrueType或OpenType字体（写出时自动子集嵌入）
// 入参: data 字体字节
// 返回: *DocumentFont 字体句柄, error 解析错误
func (d *Document) AddFont(data []byte) (*DocumentFont, error) {
	return d.AddFontFace(data, 0)
}

// AddFontFace 从字体或TTC集合指定索引注册嵌入字体
// 入参: data 字体或集合字节, faceIndex 零起始集合索引
// 返回: *DocumentFont 字体句柄, error 解析错误
func (d *Document) AddFontFace(data []byte, faceIndex int) (*DocumentFont, error) {
	return d.addFontFace(bytes.Clone(data), faceIndex)
}

// AddFontFile 从本地文件路径加载并注册嵌入字体
// 入参: path 字体文件路径
// 返回: *DocumentFont 字体句柄, error 读取或解析错误
func (d *Document) AddFontFile(path string) (*DocumentFont, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return d.addFontFace(data, 0)
}

// AddFontFS 从fs.FS文件系统加载并注册嵌入字体
// 入参: fsys 文件系统, name 文件路径
// 返回: *DocumentFont 字体句柄, error 读取或解析错误
func (d *Document) AddFontFS(fsys fs.FS, name string) (*DocumentFont, error) {
	if fsys == nil {
		return nil, fmt.Errorf("nil font fs")
	}
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	return d.addFontFace(data, 0)
}

// FindFont 按名称与样式从外部目录、fs.FS、回调或系统字体查找并注册嵌入字体
// 入参: query 字体查询条件
// 返回: *DocumentFont 字体句柄, error 未找到或解析错误
func (d *Document) FindFont(query FontQuery) (*DocumentFont, error) {
	face := d.resolver.Resolve(basefont.Query{Name: query.Name, Bold: query.Bold, Italic: query.Italic})
	if face == nil {
		return nil, fmt.Errorf("font %q not found", query.Name)
	}
	return d.registerParsedFace(face)
}

// WriteTo 基于流式写出器将当前构建的PDF文档序列化写入目标输出流，默认PDF 1.7（AES-256加密时输出PDF 2.0）
// 入参: ctx 取消上下文, w 输出流
// 返回: int64 写入字节总数, error 写出或取消错误
func (d *Document) WriteTo(ctx context.Context, w io.Writer) (int64, error) {
	if w == nil {
		return 0, fmt.Errorf("missing output writer")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(d.pages) == 0 {
		return 0, fmt.Errorf("document has no pages")
	}
	for _, page := range d.pages {
		if page.err != nil {
			return 0, page.err
		}
	}
	compress := d.compress
	sw, err := NewStreamWriter(ctx, w, StreamWriterOptions{
		PageCount:        len(d.pages),
		Compress:         &compress,
		CompressionLevel: d.opts.CompressionLevel,
		LegacyXRef:       d.opts.LegacyXRef,
		Encryption:       d.opts.Encryption,
	})
	if err != nil {
		return 0, err
	}
	defer sw.releaseResources()
	gsRefs, imgRefs, fontRefs, err := d.writeResources(ctx, sw, collectDocumentUsedFonts(d.pages))
	if err != nil {
		return sw.BytesWritten(), err
	}
	var contentRefs []Reference
	if d.opts.Workers > 1 && d.compress && len(d.pages) > 1 {
		contentRefs = make([]Reference, len(d.pages))
		items := make([]StreamBatchItem, len(d.pages))
		for i, page := range d.pages {
			ref := sw.AllocRef()
			contentRefs[i] = ref
			items[i] = StreamBatchItem{
				Ref:           ref,
				Dict:          Dictionary{},
				Data:          page.buf.Bytes(),
				AllowCompress: true,
			}
		}
		if err := sw.WriteStreamBatch(items, d.opts.Workers); err != nil {
			return sw.BytesWritten(), err
		}
	}
	for i, page := range d.pages {
		if err := ctx.Err(); err != nil {
			return sw.BytesWritten(), err
		}
		var contentRef Reference
		if contentRefs != nil {
			contentRef = contentRefs[i]
		} else {
			contentRef = sw.AllocRef()
			if err := sw.WriteStream(contentRef, Dictionary{}, page.buf.Bytes(), d.compress); err != nil {
				return sw.BytesWritten(), err
			}
		}
		resources := Dictionary{}
		if len(page.fonts) > 0 {
			fd := Dictionary{}
			for name := range page.fonts {
				fd[name] = fontRefs[name]
			}
			resources["Font"] = fd
		}
		if len(page.images) > 0 {
			xd := Dictionary{}
			for name := range page.images {
				xd[name] = imgRefs[name]
			}
			resources["XObject"] = xd
		}
		if len(page.gs) > 0 {
			gd := Dictionary{}
			for name := range page.gs {
				gd[name] = gsRefs[name]
			}
			resources["ExtGState"] = gd
		}
		pageDict := Dictionary{
			"Type":      Name("Page"),
			"Parent":    sw.PageParent(i),
			"MediaBox":  Array{Real(0), Real(0), Real(page.width), Real(page.height)},
			"Resources": resources,
			"Contents":  contentRef,
		}
		if page.cropBox != nil {
			pageDict["CropBox"] = Array{Real(page.cropBox.XMin), Real(page.cropBox.YMin), Real(page.cropBox.XMax), Real(page.cropBox.YMax)}
		}
		if page.rotation != 0 {
			pageDict["Rotate"] = Integer(page.rotation)
		}
		if err := sw.WriteObject(sw.PageRef(i), pageDict); err != nil {
			return sw.BytesWritten(), err
		}
	}
	infoDict, err := buildDocumentInfoDict(d.info)
	if err != nil {
		return sw.BytesWritten(), err
	}
	if err := sw.Finish(Dictionary{}, infoDict); err != nil {
		return sw.BytesWritten(), err
	}
	return sw.BytesWritten(), nil
}

// writeResources 写出文档累计的扩展图形状态、图像与已用子集化字体资源，多图与多字体在Workers>1时并发预处理并按确定性原序写出
// 入参: ctx 取消上下文, sw 流式写出器, usedFonts 已用字体名集合
// 返回: map[Name]Reference 扩展图形状态引用映射, map[Name]Reference 图像引用映射, map[Name]Reference 字体引用映射, error 写出错误
func (d *Document) writeResources(ctx context.Context, sw *StreamWriter, usedFonts map[Name]bool) (map[Name]Reference, map[Name]Reference, map[Name]Reference, error) {
	gsRefs := make(map[Name]Reference, len(d.extStates))
	for _, gs := range d.extStates {
		ref := sw.AllocRef()
		dict := Dictionary{
			"Type": Name("ExtGState"),
			"ca":   Real(float64(gs.key.fillAlpha) / 1000.0),
			"CA":   Real(float64(gs.key.strokeAlpha) / 1000.0),
			"BM":   gs.key.blendMode,
		}
		if err := sw.WriteObject(ref, dict); err != nil {
			return nil, nil, nil, err
		}
		gsRefs[gs.name] = ref
	}
	imgRefs := make(map[Name]Reference, len(d.images))
	type encodedImgRes struct {
		stream *Stream
		smask  *Stream
		err    error
	}
	var pendingImgIdx []int
	for idx, entry := range d.images {
		if entry.jpeg == nil {
			pendingImgIdx = append(pendingImgIdx, idx)
		}
	}
	var preEncodedImgs []encodedImgRes
	if d.opts.Workers > 1 && len(pendingImgIdx) > 1 {
		preEncodedImgs = make([]encodedImgRes, len(d.images))
		encCtx, cancelEnc := context.WithCancel(withInnerWorkers(ctx, 1))
		defer cancelEnc()
		workers := min(d.opts.Workers, len(pendingImgIdx))
		var cursor atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					pos := int(cursor.Add(1) - 1)
					if pos >= len(pendingImgIdx) {
						return
					}
					if err := encCtx.Err(); err != nil {
						return
					}
					imgIdx := pendingImgIdx[pos]
					st, sm, err := encodePDFImage(encCtx, d.images[imgIdx].img, d.opts.ImageOptions)
					preEncodedImgs[imgIdx] = encodedImgRes{stream: st, smask: sm, err: err}
					if err != nil {
						cancelEnc()
						return
					}
				}
			}()
		}
		wg.Wait()
	}
	for idx, entry := range d.images {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		if entry.jpeg != nil {
			imRef := sw.AllocRef()
			dict := Dictionary{
				"Type":             Name("XObject"),
				"Subtype":          Name("Image"),
				"Width":            Integer(entry.jpeg.width),
				"Height":           Integer(entry.jpeg.height),
				"ColorSpace":       entry.jpeg.colorSpace,
				"BitsPerComponent": Integer(8),
				"Filter":           Name("DCTDecode"),
			}
			if entry.jpeg.invertCMYK {
				dict["Decode"] = Array{Integer(1), Integer(0), Integer(1), Integer(0), Integer(1), Integer(0), Integer(1), Integer(0)}
			}
			if err := sw.WritePreencodedStream(imRef, dict, entry.jpeg.data); err != nil {
				return nil, nil, nil, err
			}
			imgRefs[entry.resName] = imRef
			continue
		}
		var stream, smask *Stream
		var err error
		if preEncodedImgs != nil {
			stream, smask, err = preEncodedImgs[idx].stream, preEncodedImgs[idx].smask, preEncodedImgs[idx].err
		} else {
			stream, smask, err = encodePDFImage(ctx, entry.img, d.opts.ImageOptions)
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if smask != nil {
			smRef := sw.AllocRef()
			if err := sw.WritePreencodedStream(smRef, smask.Dictionary, smask.Data); err != nil {
				return nil, nil, nil, err
			}
			stream.Dictionary["SMask"] = smRef
		}
		imRef := sw.AllocRef()
		if err := sw.WritePreencodedStream(imRef, stream.Dictionary, stream.Data); err != nil {
			return nil, nil, nil, err
		}
		imgRefs[entry.resName] = imRef
	}
	var embedFontIdx []int
	for idx, f := range d.fonts {
		if usedFonts[f.resName] && !f.standard {
			embedFontIdx = append(embedFontIdx, idx)
		}
	}
	var preFonts []preparedEmbeddedFont
	if d.opts.Workers > 1 && len(embedFontIdx) > 1 {
		preFonts = make([]preparedEmbeddedFont, len(d.fonts))
		workers := min(d.opts.Workers, len(embedFontIdx))
		var cursor atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					pos := int(cursor.Add(1) - 1)
					if pos >= len(embedFontIdx) {
						return
					}
					if ctx.Err() != nil {
						return
					}
					fIdx := embedFontIdx[pos]
					preFonts[fIdx] = prepareEmbeddedFont(d.fonts[fIdx])
				}
			}()
		}
		wg.Wait()
	}
	fontRefs := make(map[Name]Reference, len(usedFonts))
	for idx, f := range d.fonts {
		if !usedFonts[f.resName] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		var prep *preparedEmbeddedFont
		if preFonts != nil && !f.standard {
			prep = &preFonts[idx]
		}
		ref, err := d.writeFontPrepared(sw, f, prep)
		if err != nil {
			return nil, nil, nil, err
		}
		fontRefs[f.resName] = ref
	}
	return gsRefs, imgRefs, fontRefs, nil
}

// addFontFace 解析已独立持有的字体字节并登记为嵌入字体
// 入参: data 独立字体字节, faceIndex 零起始集合索引
// 返回: *DocumentFont 字体句柄, error 解析错误
func (d *Document) addFontFace(data []byte, faceIndex int) (*DocumentFont, error) {
	face, err := basefont.Parse(data, faceIndex)
	if err != nil {
		return nil, err
	}
	return d.registerParsedFace(face)
}

// effectiveContext 返回文档关联的有效上下文，未绑定时回退context.Background
// 返回: context.Context 有效上下文
func (d *Document) effectiveContext() context.Context {
	if d != nil && d.ctx != nil {
		return d.ctx
	}
	return context.Background()
}

// registerParsedFace 将已解析的矢量字体面登记为文档可嵌入字体
// 入参: face 矢量字体面
// 返回: *DocumentFont 字体句柄, error 不支持格式或提取错误
func (d *Document) registerParsedFace(face *basefont.Face) (*DocumentFont, error) {
	if face.Kind != basefont.KindTrueType && face.Kind != basefont.KindOpenTypeCFF {
		return nil, fmt.Errorf("embedding requires TrueType or OpenType font")
	}
	program := face.Data
	if len(program) >= 4 && string(program[:4]) == "ttcf" {
		extracted, err := basefont.ExtractSingleSFNT(program, face.FaceIndex)
		if err != nil {
			return nil, err
		}
		program = extracted
	}
	psName := sanitizePSFontName(face.Info.PostScriptName)
	if psName == "" {
		psName = sanitizePSFontName(face.Info.FullName)
	}
	if psName == "" {
		psName = "Font" + strconv.Itoa(len(d.fonts)+1)
	}
	resName := Name("F" + strconv.Itoa(len(d.fonts)+1))
	df := &DocumentFont{
		doc:        d,
		resName:    resName,
		baseName:   psName,
		face:       face,
		usedGIDs:   make(map[uint16]struct{}),
		usedText:   make(map[uint16]string),
		usedWidths: make(map[uint16]float64),
		pdfFont: &Font{
			Name:    psName,
			Program: program,
			runtime: &fontRuntimeCache{},
		},
	}
	d.fonts = append(d.fonts, df)
	return df, nil
}

// writeFontPrepared 将标准字体或已预计算子集嵌入字体对象写入流式PDF写出器
// 入参: sw 流式PDF写出器, f 文档字体句柄, prep 可选已预计算子集结果
// 返回: Reference 字体对象引用, error 写出错误
func (d *Document) writeFontPrepared(sw *StreamWriter, f *DocumentFont, prep *preparedEmbeddedFont) (Reference, error) {
	if f.standard {
		ref := sw.AllocRef()
		dict := Dictionary{
			"Type":     Name("Font"),
			"Subtype":  Name("Type1"),
			"BaseFont": Name(f.baseName),
		}
		if f.baseName != "Symbol" && f.baseName != "ZapfDingbats" {
			dict["Encoding"] = Name("WinAnsiEncoding")
		}
		if err := sw.WriteObject(ref, dict); err != nil {
			return Reference{}, err
		}
		return ref, nil
	}
	var local preparedEmbeddedFont
	if prep == nil {
		local = prepareEmbeddedFont(f)
		prep = &local
	}
	baseFontName := prep.baseFontName
	cidSubtype := prep.cidSubtype
	fontFileKey := prep.fontFileKey
	fontFileDict := prep.fontFileDict
	fontData := prep.fontData
	fontStreamRef := sw.AllocRef()
	if err := sw.WriteStream(fontStreamRef, fontFileDict, fontData, d.compress); err != nil {
		return Reference{}, err
	}
	bbox := f.face.BBox()
	descRef := sw.AllocRef()
	descDict := Dictionary{
		"Type":        Name("FontDescriptor"),
		"FontName":    baseFontName,
		"Flags":       Integer(32),
		"FontBBox":    Array{Real(bbox[0]), Real(bbox[1]), Real(bbox[2]), Real(bbox[3])},
		"ItalicAngle": Integer(0),
		"Ascent":      Real(f.face.Ascent()),
		"Descent":     Real(f.face.Descent()),
		"CapHeight":   Real(f.face.Ascent()),
		"StemV":       Integer(80),
		fontFileKey:   fontStreamRef,
	}
	if err := sw.WriteObject(descRef, descDict); err != nil {
		return Reference{}, err
	}
	wArray := prep.wArray
	reg, ord, supp := "Adobe", "Identity", 0
	if r, o, s, ok := f.face.CIDSystemInfo(); ok {
		reg, ord, supp = r, o, s
	}
	cidRef := sw.AllocRef()
	cidDict := Dictionary{
		"Type":     Name("Font"),
		"Subtype":  cidSubtype,
		"BaseFont": baseFontName,
		"CIDSystemInfo": Dictionary{
			"Registry":   String(reg),
			"Ordering":   String(ord),
			"Supplement": Integer(supp),
		},
		"FontDescriptor": descRef,
		"DW":             Integer(1000),
	}
	if len(wArray) > 0 {
		cidDict["W"] = wArray
	}
	if cidSubtype == "CIDFontType2" {
		cidDict["CIDToGIDMap"] = Name("Identity")
	}
	if err := sw.WriteObject(cidRef, cidDict); err != nil {
		return Reference{}, err
	}
	toUnicodeRef := sw.AllocRef()
	if err := sw.WriteStream(toUnicodeRef, Dictionary{}, prep.toUnicode, d.compress); err != nil {
		return Reference{}, err
	}
	type0Ref := sw.AllocRef()
	if err := sw.WriteObject(type0Ref, Dictionary{
		"Type":            Name("Font"),
		"Subtype":         Name("Type0"),
		"BaseFont":        baseFontName,
		"Encoding":        Name("Identity-H"),
		"DescendantFonts": Array{cidRef},
		"ToUnicode":       toUnicodeRef,
	}); err != nil {
		return Reference{}, err
	}
	return type0Ref, nil
}

// SetInfo 设置流式文档元信息
// 入参: info 元信息
func (sd *StreamDocument) SetInfo(info DocumentInfo) {
	sd.doc.SetInfo(info)
}

// PageCount 返回已落盘提交的页面总数
// 返回: int 页数
func (sd *StreamDocument) PageCount() int {
	return len(sd.flushed)
}

// BytesWritten 返回截至目前已提交给底层缓冲写入器的累计PDF字节数
// 返回: int64 字节数
func (sd *StreamDocument) BytesWritten() int64 {
	return sd.sw.BytesWritten()
}

// AddStandardFont 注册PDF 14种标准核心字体之一
// 入参: name 标准字体名
// 返回: *DocumentFont 字体句柄, error 错误
func (sd *StreamDocument) AddStandardFont(name string) (*DocumentFont, error) {
	return sd.doc.AddStandardFont(name)
}

// AddFont 从内存字节注册嵌入字体
// 入参: data 字体字节
// 返回: *DocumentFont 字体句柄, error 错误
func (sd *StreamDocument) AddFont(data []byte) (*DocumentFont, error) {
	return sd.doc.AddFont(data)
}

// AddFontFace 从字体或TTC集合指定索引注册嵌入字体
// 入参: data 字体或集合字节, faceIndex 零起始集合索引
// 返回: *DocumentFont 字体句柄, error 错误
func (sd *StreamDocument) AddFontFace(data []byte, faceIndex int) (*DocumentFont, error) {
	return sd.doc.AddFontFace(data, faceIndex)
}

// AddFontFile 从本地文件路径加载并注册嵌入字体
// 入参: path 字体文件路径
// 返回: *DocumentFont 字体句柄, error 错误
func (sd *StreamDocument) AddFontFile(path string) (*DocumentFont, error) {
	return sd.doc.AddFontFile(path)
}

// AddFontFS 从fs.FS文件系统加载并注册嵌入字体
// 入参: fsys 文件系统, name 文件路径
// 返回: *DocumentFont 字体句柄, error 错误
func (sd *StreamDocument) AddFontFS(fsys fs.FS, name string) (*DocumentFont, error) {
	return sd.doc.AddFontFS(fsys, name)
}

// FindFont 按名称与样式查找并注册嵌入字体
// 入参: query 字体查询条件
// 返回: *DocumentFont 字体句柄, error 错误
func (sd *StreamDocument) FindFont(query FontQuery) (*DocumentFont, error) {
	return sd.doc.FindFont(query)
}

// NewPage 创建绑定到当前流式文档的单页绘制构造器，绘制完成后须调用FlushPage或FlushPages落盘
// 入参: width 页面宽度(pt), height 页面高度(pt)
// 返回: *PageBuilder 页面绘制构造器
func (sd *StreamDocument) NewPage(width, height float64) *PageBuilder {
	if width <= 0 {
		width = PageA4Width
	}
	if height <= 0 {
		height = PageA4Height
	}
	return &PageBuilder{
		doc:     sd.doc,
		width:   width,
		height:  height,
		fonts:   make(map[Name]*DocumentFont),
		images:  make(map[Name]*docImageEntry),
		gs:      make(map[Name]bool),
		fillA:   1,
		strokeA: 1,
		blend:   "Normal",
	}
}

// FlushPage 将单页内容流立即压缩落盘并释放其内存缓冲区
// 入参: page 已完成绘制的页面构建器
// 返回: error 校验或写入错误
func (sd *StreamDocument) FlushPage(page *PageBuilder) error {
	if sd.finished {
		return fmt.Errorf("stream document already finished")
	}
	if page == nil || page.doc != sd.doc {
		return fmt.Errorf("page does not belong to stream document")
	}
	if page.flushed {
		return fmt.Errorf("page already flushed")
	}
	if page.err != nil {
		return page.err
	}
	if err := sd.ctx.Err(); err != nil {
		return err
	}
	contentRef := sd.sw.AllocRef()
	if err := sd.sw.WriteStream(contentRef, Dictionary{}, page.buf.Bytes(), sd.doc.compress); err != nil {
		return err
	}
	sd.recordFlushedPage(page, contentRef)
	return nil
}

// FlushPages 批量并发压缩多页内容流并严格按顺序落盘，落盘后立即释放每页内容缓冲区
// 入参: pages 已完成绘制的页面构建器列表
// 返回: error 校验、压缩或写入错误
func (sd *StreamDocument) FlushPages(pages []*PageBuilder) error {
	if sd.finished {
		return fmt.Errorf("stream document already finished")
	}
	if len(pages) == 0 {
		return nil
	}
	if err := sd.ctx.Err(); err != nil {
		return err
	}
	var seen map[*PageBuilder]struct{}
	if len(pages) > 1 {
		seen = make(map[*PageBuilder]struct{}, len(pages))
	}
	for _, page := range pages {
		if page == nil || page.doc != sd.doc {
			return fmt.Errorf("page does not belong to stream document")
		}
		if page.flushed {
			return fmt.Errorf("page already flushed")
		}
		if page.err != nil {
			return page.err
		}
		if seen != nil {
			if _, dup := seen[page]; dup {
				return fmt.Errorf("duplicate page in FlushPages")
			}
			seen[page] = struct{}{}
		}
	}
	items := make([]StreamBatchItem, len(pages))
	for i, page := range pages {
		items[i] = StreamBatchItem{
			Ref:           sd.sw.AllocRef(),
			Dict:          Dictionary{},
			Data:          page.buf.Bytes(),
			AllowCompress: sd.doc.compress,
		}
	}
	if err := sd.sw.WriteStreamBatch(items, sd.doc.opts.Workers); err != nil {
		return err
	}
	for i, page := range pages {
		sd.recordFlushedPage(page, items[i].Ref)
	}
	return nil
}

// Close 幂等释放未完成流式文档持有的底层池化资源并擦除内存加密密钥
// 返回: error 始终返回nil
func (sd *StreamDocument) Close() error {
	sd.finished = true
	if sd.sw != nil {
		return sd.sw.Close()
	}
	return nil
}

// Finish 写出全部共享资源、子集化字体、平衡页面树、目录与交叉引用结构并刷新底层输出流
// 返回: int64 写入字节总数, error 写出或取消错误
func (sd *StreamDocument) Finish() (int64, error) {
	if sd.finished {
		return sd.sw.BytesWritten(), fmt.Errorf("stream document already finished")
	}
	defer sd.sw.releaseResources()
	if len(sd.flushed) == 0 {
		return sd.sw.BytesWritten(), fmt.Errorf("document has no pages")
	}
	if err := sd.ctx.Err(); err != nil {
		return sd.sw.BytesWritten(), err
	}
	sd.finished = true
	usedFonts := make(map[Name]bool, len(sd.doc.fonts))
	for i := range sd.flushed {
		for _, name := range sd.flushed[i].fonts {
			usedFonts[name] = true
		}
	}
	gsRefs, imgRefs, fontRefs, err := sd.doc.writeResources(sd.ctx, sd.sw, usedFonts)
	if err != nil {
		return sd.sw.BytesWritten(), err
	}
	pageRefs := make([]Reference, len(sd.flushed))
	for i := range sd.flushed {
		pageRefs[i] = sd.sw.AllocRef()
	}
	nodes, parents, rootRef := buildDynamicPageTree(sd.sw, pageRefs)
	for i := range sd.flushed {
		if err := sd.ctx.Err(); err != nil {
			return sd.sw.BytesWritten(), err
		}
		fp := &sd.flushed[i]
		resources := Dictionary{}
		if len(fp.fonts) > 0 {
			fd := Dictionary{}
			for _, name := range fp.fonts {
				fd[name] = fontRefs[name]
			}
			resources["Font"] = fd
		}
		if len(fp.images) > 0 {
			xd := Dictionary{}
			for _, name := range fp.images {
				xd[name] = imgRefs[name]
			}
			resources["XObject"] = xd
		}
		if len(fp.gs) > 0 {
			gd := Dictionary{}
			for _, name := range fp.gs {
				gd[name] = gsRefs[name]
			}
			resources["ExtGState"] = gd
		}
		pageDict := Dictionary{
			"Type":      Name("Page"),
			"Parent":    parents[i],
			"MediaBox":  Array{Real(0), Real(0), Real(fp.width), Real(fp.height)},
			"Resources": resources,
			"Contents":  fp.contentRef,
		}
		if fp.cropBox != nil {
			pageDict["CropBox"] = Array{Real(fp.cropBox.XMin), Real(fp.cropBox.YMin), Real(fp.cropBox.XMax), Real(fp.cropBox.YMax)}
		}
		if fp.rotation != 0 {
			pageDict["Rotate"] = Integer(fp.rotation)
		}
		if err := sd.sw.WriteObject(pageRefs[i], pageDict); err != nil {
			return sd.sw.BytesWritten(), err
		}
	}
	for i := range nodes {
		node := &nodes[i]
		kids := make(Array, len(node.kids))
		for j, kid := range node.kids {
			kids[j] = kid
		}
		dict := Dictionary{
			"Type":  Name("Pages"),
			"Kids":  kids,
			"Count": Integer(node.count),
		}
		if node.parent.Number != 0 {
			dict["Parent"] = node.parent
		}
		if err := sd.sw.WriteObject(node.ref, dict); err != nil {
			return sd.sw.BytesWritten(), err
		}
	}
	infoDict, err := buildDocumentInfoDict(sd.doc.info)
	if err != nil {
		return sd.sw.BytesWritten(), err
	}
	if err := sd.sw.Finish(Dictionary{"Pages": rootRef}, infoDict); err != nil {
		return sd.sw.BytesWritten(), err
	}
	return sd.sw.BytesWritten(), nil
}

// recordFlushedPage 提取已落盘页面的轻量元数据并释放内容流缓冲
// 入参: page 页面构建器, contentRef 已写入内容流的对象引用
func (sd *StreamDocument) recordFlushedPage(page *PageBuilder, contentRef Reference) {
	fp := streamFlushedPage{
		width:      page.width,
		height:     page.height,
		cropBox:    page.cropBox,
		rotation:   page.rotation,
		contentRef: contentRef,
	}
	if len(page.fonts) > 0 {
		fp.fonts = make([]Name, 0, len(page.fonts))
		for name := range page.fonts {
			fp.fonts = append(fp.fonts, name)
		}
	}
	if len(page.images) > 0 {
		fp.images = make([]Name, 0, len(page.images))
		for name := range page.images {
			fp.images = append(fp.images, name)
		}
	}
	if len(page.gs) > 0 {
		fp.gs = make([]Name, 0, len(page.gs))
		for name := range page.gs {
			fp.gs = append(fp.gs, name)
		}
	}
	page.buf = bytes.Buffer{}
	page.fonts = nil
	page.images = nil
	page.gs = nil
	page.stateStack = nil
	page.flushed = true
	sd.flushed = append(sd.flushed, fp)
}

// Ascent 返回字体在指定字号下的上行高度（单位pt）
// 入参: size 字号(pt)
// 返回: float64 上行高度
func (f *DocumentFont) Ascent(size float64) float64 {
	if size <= 0 {
		return 0
	}
	if f.standard {
		return size * 0.72
	}
	return f.face.Ascent() * size / 1000
}

// Descent 返回字体在指定字号下的下行深度（通常为负值，单位pt）
// 入参: size 字号(pt)
// 返回: float64 下行深度
func (f *DocumentFont) Descent(size float64) float64 {
	if size <= 0 {
		return 0
	}
	if f.standard {
		return -size * 0.22
	}
	return f.face.Descent() * size / 1000
}

// MeasureText 测量单行UTF-8文本在指定字号下的水平排版宽度（单位pt）
// 入参: size 字号(pt), text UTF-8文本
// 返回: float64 文本宽度
func (f *DocumentFont) MeasureText(size float64, text string) float64 {
	if f == nil || f.doc == nil {
		return 0
	}
	w, err := f.MeasureTextContext(f.doc.effectiveContext(), size, text)
	if err != nil {
		return 0
	}
	return w
}

// MeasureTextContext 在取消上下文内测量单行UTF-8文本的水平排版宽度并传播文本整形错误
// 入参: ctx 取消上下文, size 字号(pt), text UTF-8文本
// 返回: float64 文本宽度, error 整形或取消错误
func (f *DocumentFont) MeasureTextContext(ctx context.Context, size float64, text string) (float64, error) {
	if f == nil || f.doc == nil {
		return 0, nil
	}
	if size <= 0 || text == "" {
		return 0, nil
	}
	if ctx == nil {
		ctx = f.doc.effectiveContext()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if f.standard {
		core, _ := loadCoreFontMetrics(f.baseName)
		var total float64
		for _, r := range text {
			w := 500.0
			if core != nil {
				if name := coreFontGlyphName(f.baseName, r); name != "" {
					if cw, ok := core.widths[name]; ok {
						w = cw
					}
				}
			}
			total += w
		}
		return total * size / 1000, nil
	}
	if f.doc.opts.TextShaper != nil {
		shaped, err := f.doc.opts.TextShaper(ctx, f.pdfFont, text, false)
		if err != nil {
			return 0, err
		}
		if len(shaped) > 0 {
			var total float64
			for _, g := range shaped {
				total += g.Advance
			}
			return total * size / 1000, nil
		}
	}
	var total float64
	for _, r := range text {
		gid, _ := f.face.GlyphID(r)
		total += f.face.Advance(gid)
	}
	return total * size / 1000, nil
}

// recordGlyphText 记录嵌入字体使用到的GID与CID映射、Unicode文本及宽度以便子集化、宽度表与ToUnicode生成
// 入参: gid 字形编号, text 对应Unicode文本, width 千分之一EM字宽
// 返回: uint16 应写入内容流的CID编号
func (f *DocumentFont) recordGlyphText(gid uint16, text string, width float64) uint16 {
	cid := gid
	if _, _, _, isCID := f.face.CIDSystemInfo(); isCID {
		if mapped, ok := f.face.CIDForGlyph(gid); ok {
			cid = mapped
		} else {
			gid = 0
			cid = 0
		}
	}
	f.usedGIDs[gid] = struct{}{}
	if prev, ok := f.usedText[cid]; !ok || (prev == "" && text != "") {
		f.usedText[cid] = text
	}
	if width <= 0 {
		width = f.face.Advance(gid)
	}
	f.usedWidths[cid] = width
	return cid
}

// SetRotation 设置页面顺时针旋转角度（自动规范化为0、90、180或270度）
// 入参: degrees 旋转角度
func (p *PageBuilder) SetRotation(degrees int) {
	if p.flushed {
		return
	}
	p.rotation = (((degrees % 360) + 360) % 360) / 90 * 90
}

// SetCropBox 设置页面裁切框
// 入参: box 裁切矩形
func (p *PageBuilder) SetCropBox(box Rectangle) {
	if p.flushed {
		return
	}
	r := normalizeRect(box)
	p.cropBox = &r
}

// Save 保存当前图形状态（q）
func (p *PageBuilder) Save() {
	if p.flushed {
		return
	}
	p.stateStack = append(p.stateStack, pageBuilderState{
		fillA:   p.fillA,
		strokeA: p.strokeA,
		blend:   p.blend,
	})
	p.buf.WriteString("q\n")
}

// Restore 恢复先前保存的图形状态（Q）
func (p *PageBuilder) Restore() {
	if p.flushed {
		return
	}
	if n := len(p.stateStack); n > 0 {
		st := p.stateStack[n-1]
		p.stateStack = p.stateStack[:n-1]
		p.fillA, p.strokeA, p.blend = st.fillA, st.strokeA, st.blend
	}
	p.buf.WriteString("Q\n")
}

// Concat 右乘附加变换矩阵到当前变换矩阵（cm）
// 入参: m 六参数仿射矩阵
func (p *PageBuilder) Concat(m Matrix) {
	if p.flushed {
		return
	}
	p.writeNums(m[0], m[1], m[2], m[3], m[4], m[5])
	p.buf.WriteString(" cm\n")
}

// SetFillGray 设置填充灰度颜色（0黑到1白）
// 入参: g 灰度分量
func (p *PageBuilder) SetFillGray(g float64) {
	if p.flushed {
		return
	}
	p.writeNum(clampUnit(g))
	p.buf.WriteString(" g\n")
}

// SetStrokeGray 设置描边灰度颜色（0黑到1白）
// 入参: g 灰度分量
func (p *PageBuilder) SetStrokeGray(g float64) {
	if p.flushed {
		return
	}
	p.writeNum(clampUnit(g))
	p.buf.WriteString(" G\n")
}

// SetFillRGB 设置填充RGB颜色（分量范围0到1）
// 入参: r 红, g 绿, b 蓝
func (p *PageBuilder) SetFillRGB(r, g, b float64) {
	if p.flushed {
		return
	}
	p.writeNums(clampUnit(r), clampUnit(g), clampUnit(b))
	p.buf.WriteString(" rg\n")
}

// SetStrokeRGB 设置描边RGB颜色（分量范围0到1）
// 入参: r 红, g 绿, b 蓝
func (p *PageBuilder) SetStrokeRGB(r, g, b float64) {
	if p.flushed {
		return
	}
	p.writeNums(clampUnit(r), clampUnit(g), clampUnit(b))
	p.buf.WriteString(" RG\n")
}

// SetFillCMYK 设置填充CMYK印刷颜色（分量范围0到1）
// 入参: c 青, m 品红, y 黄, k 黑
func (p *PageBuilder) SetFillCMYK(c, m, y, k float64) {
	if p.flushed {
		return
	}
	p.writeNums(clampUnit(c), clampUnit(m), clampUnit(y), clampUnit(k))
	p.buf.WriteString(" k\n")
}

// SetStrokeCMYK 设置描边CMYK印刷颜色（分量范围0到1）
// 入参: c 青, m 品红, y 黄, k 黑
func (p *PageBuilder) SetStrokeCMYK(c, m, y, k float64) {
	if p.flushed {
		return
	}
	p.writeNums(clampUnit(c), clampUnit(m), clampUnit(y), clampUnit(k))
	p.buf.WriteString(" K\n")
}

// SetFillColor 使用标准color.Color设置填充色及不透明度
// 入参: c 颜色值
func (p *PageBuilder) SetFillColor(c color.Color) {
	if p.flushed || c == nil {
		return
	}
	n := color.NRGBAModel.Convert(c).(color.NRGBA)
	p.SetFillRGB(float64(n.R)/255, float64(n.G)/255, float64(n.B)/255)
	if a := float64(n.A) / 255; a != p.fillA {
		p.SetOpacity(a, p.strokeA)
	}
}

// SetStrokeColor 使用标准color.Color设置描边色及不透明度
// 入参: c 颜色值
func (p *PageBuilder) SetStrokeColor(c color.Color) {
	if p.flushed || c == nil {
		return
	}
	n := color.NRGBAModel.Convert(c).(color.NRGBA)
	p.SetStrokeRGB(float64(n.R)/255, float64(n.G)/255, float64(n.B)/255)
	if a := float64(n.A) / 255; a != p.strokeA {
		p.SetOpacity(p.fillA, a)
	}
}

// SetOpacity 设置填充与描边不透明度（0到1）
// 入参: fill 填充不透明度, stroke 描边不透明度
func (p *PageBuilder) SetOpacity(fill, stroke float64) {
	if p.flushed {
		return
	}
	p.fillA = clampUnit(fill)
	p.strokeA = clampUnit(stroke)
	p.applyExtState()
}

// SetBlendMode 设置PDF混合模式名称（如Normal、Multiply、Screen）
// 入参: mode 混合模式名称
func (p *PageBuilder) SetBlendMode(mode Name) {
	if p.flushed {
		return
	}
	if mode == "" {
		mode = "Normal"
	}
	p.blend = mode
	p.applyExtState()
}

// SetLineWidth 设置描边线宽（单位pt）
// 入参: w 线宽
func (p *PageBuilder) SetLineWidth(w float64) {
	if p.flushed {
		return
	}
	p.writeNum(math.Max(0, w))
	p.buf.WriteString(" w\n")
}

// SetLineCap 设置端点线帽样式（0平头, 1圆头, 2方头）
// 入参: c 线帽枚举
func (p *PageBuilder) SetLineCap(c int) {
	if p.flushed {
		return
	}
	if c < 0 || c > 2 {
		c = 0
	}
	p.buf.WriteString(strconv.Itoa(c))
	p.buf.WriteString(" J\n")
}

// SetLineJoin 设置拐角连接样式（0斜接, 1圆角, 2斜角）
// 入参: j 连接枚举
func (p *PageBuilder) SetLineJoin(j int) {
	if p.flushed {
		return
	}
	if j < 0 || j > 2 {
		j = 0
	}
	p.buf.WriteString(strconv.Itoa(j))
	p.buf.WriteString(" j\n")
}

// SetMiterLimit 设置斜接限制比值
// 入参: limit 限制值
func (p *PageBuilder) SetMiterLimit(limit float64) {
	if p.flushed {
		return
	}
	if limit < 1 {
		limit = 1
	}
	p.writeNum(limit)
	p.buf.WriteString(" M\n")
}

// SetDash 设置虚线模式数组与起始偏移
// 入参: pattern 虚线交替长度数组, phase 起始偏移
func (p *PageBuilder) SetDash(pattern []float64, phase float64) {
	if p.flushed {
		return
	}
	p.buf.WriteByte('[')
	for i, v := range pattern {
		if i > 0 {
			p.buf.WriteByte(' ')
		}
		p.writeNum(math.Max(0, v))
	}
	p.buf.WriteString("] ")
	p.writeNum(phase)
	p.buf.WriteString(" d\n")
}

// MoveTo 开启新子路径（m）
// 入参: x 横坐标, y 纵坐标
func (p *PageBuilder) MoveTo(x, y float64) {
	if p.flushed {
		return
	}
	p.writeNums(x, y)
	p.buf.WriteString(" m\n")
}

// LineTo 添加直线段（l）
// 入参: x 终点横坐标, y 终点纵坐标
func (p *PageBuilder) LineTo(x, y float64) {
	if p.flushed {
		return
	}
	p.writeNums(x, y)
	p.buf.WriteString(" l\n")
}

// CurveTo 添加三次贝塞尔曲线段（c）
// 入参: x1/y1 控制点1, x2/y2 控制点2, x3/y3 终点
func (p *PageBuilder) CurveTo(x1, y1, x2, y2, x3, y3 float64) {
	if p.flushed {
		return
	}
	p.writeNums(x1, y1, x2, y2, x3, y3)
	p.buf.WriteString(" c\n")
}

// Rect 添加轴对齐矩形子路径（re）
// 入参: x 左下X, y 左下Y, w 宽度, h 高度
func (p *PageBuilder) Rect(x, y, w, h float64) {
	if p.flushed {
		return
	}
	p.writeNums(x, y, w, h)
	p.buf.WriteString(" re\n")
}

// ClosePath 闭合当前子路径（h）
func (p *PageBuilder) ClosePath() {
	if p.flushed {
		return
	}
	p.buf.WriteString("h\n")
}

// Fill 按非零绕数规则填充当前路径（f）
func (p *PageBuilder) Fill() {
	if p.flushed {
		return
	}
	p.buf.WriteString("f\n")
}

// FillEvenOdd 按奇偶规则填充当前路径（f*）
func (p *PageBuilder) FillEvenOdd() {
	if p.flushed {
		return
	}
	p.buf.WriteString("f*\n")
}

// Stroke 描边当前路径（S）
func (p *PageBuilder) Stroke() {
	if p.flushed {
		return
	}
	p.buf.WriteString("S\n")
}

// FillAndStroke 同时填充并描边当前路径（B）
func (p *PageBuilder) FillAndStroke() {
	if p.flushed {
		return
	}
	p.buf.WriteString("B\n")
}

// Clip 按非零规则将当前路径设为裁剪区域（W n）
func (p *PageBuilder) Clip() {
	if p.flushed {
		return
	}
	p.buf.WriteString("W n\n")
}

// ClipEvenOdd 按奇偶规则将当前路径设为裁剪区域（W* n）
func (p *PageBuilder) ClipEvenOdd() {
	if p.flushed {
		return
	}
	p.buf.WriteString("W* n\n")
}

// DrawRect 快捷绘制矩形
// 入参: x 左下X, y 左下Y, w 宽度, h 高度, fill 是否填充, stroke 是否描边
func (p *PageBuilder) DrawRect(x, y, w, h float64, fill, stroke bool) {
	if p.flushed || (!fill && !stroke) {
		return
	}
	p.Rect(x, y, w, h)
	switch {
	case fill && stroke:
		p.FillAndStroke()
	case fill:
		p.Fill()
	default:
		p.Stroke()
	}
}

// DrawLine 快捷绘制单条直线段
// 入参: x1/y1 起点, x2/y2 终点
func (p *PageBuilder) DrawLine(x1, y1, x2, y2 float64) {
	if p.flushed {
		return
	}
	p.MoveTo(x1, y1)
	p.LineTo(x2, y2)
	p.Stroke()
}

// DrawPath 绘制pdfgo.Path矢量路径
// 入参: path 路径对象, fill 是否填充, stroke 是否描边
func (p *PageBuilder) DrawPath(path Path, fill, stroke bool) {
	if p.flushed || len(path.Ops) == 0 || (!fill && !stroke) {
		return
	}
	path.ForEach(func(op PathOp, pts []Point) bool {
		switch op {
		case PathMoveTo:
			p.MoveTo(pts[0].X, pts[0].Y)
		case PathLineTo:
			p.LineTo(pts[0].X, pts[0].Y)
		case PathCurveTo:
			p.CurveTo(pts[0].X, pts[0].Y, pts[1].X, pts[1].Y, pts[2].X, pts[2].Y)
		case PathClose:
			p.ClosePath()
		}
		return true
	})
	switch {
	case fill && stroke && path.EvenOdd:
		p.buf.WriteString("B*\n")
	case fill && stroke:
		p.FillAndStroke()
	case fill && path.EvenOdd:
		p.FillEvenOdd()
	case fill:
		p.Fill()
	default:
		p.Stroke()
	}
}

// DrawImage 在指定矩形区域绘制标准Go图像（自动复用资源与保留Alpha透明通道）
// 入参: img 源图像, x 左下X, y 左下Y, w 显示宽度, h 显示高度
func (p *PageBuilder) DrawImage(img image.Image, x, y, w, h float64) {
	if p.flushed || img == nil || w <= 0 || h <= 0 {
		return
	}
	var entry *docImageEntry
	comparable := reflect.TypeOf(img).Comparable()
	if comparable {
		entry = p.doc.imageByID[img]
	}
	if entry == nil {
		entry = &docImageEntry{
			resName: Name("Im" + strconv.Itoa(len(p.doc.images)+1)),
			img:     img,
		}
		p.doc.images = append(p.doc.images, entry)
		if comparable {
			p.doc.imageByID[img] = entry
		}
	}
	p.emitImageDo(entry, x, y, w, h)
}

// DrawImageJPEG 零重编码直通嵌入原始JPEG图像数据并按内容摘要去重（支持灰度、RGB及CMYK）
// 入参: data 原始JPEG字节, x 左下X, y 左下Y, w 显示宽度, h 显示高度
// 返回: error JPEG格式、页面状态或尺寸错误
func (p *PageBuilder) DrawImageJPEG(data []byte, x, y, w, h float64) error {
	if p.flushed {
		return fmt.Errorf("page already flushed")
	}
	if len(data) == 0 || w <= 0 || h <= 0 {
		return fmt.Errorf("invalid JPEG image draw arguments")
	}
	sum := sha256.Sum256(data)
	entry := p.doc.jpegByHash[sum]
	if entry == nil {
		frame, _, tagged, err := jpegColorInfoContext(context.Background(), data)
		if err != nil {
			return err
		}
		if frame.width <= 0 || frame.height <= 0 {
			return fmt.Errorf("invalid JPEG image dimensions")
		}
		var cs Name
		switch frame.components {
		case 1:
			cs = "DeviceGray"
		case 3:
			cs = "DeviceRGB"
		case 4:
			cs = "DeviceCMYK"
		default:
			return fmt.Errorf("unsupported JPEG component count %d", frame.components)
		}
		entry = &docImageEntry{
			resName: Name("Im" + strconv.Itoa(len(p.doc.images)+1)),
			jpeg: &docJPEGImage{
				data:       bytes.Clone(data),
				width:      frame.width,
				height:     frame.height,
				colorSpace: cs,
				invertCMYK: frame.components == 4 && tagged,
			},
		}
		p.doc.images = append(p.doc.images, entry)
		p.doc.jpegByHash[sum] = entry
	}
	p.emitImageDo(entry, x, y, w, h)
	return nil
}

// DrawText 在基线坐标(x, y)以指定字体与字号绘制单行文本，整形或上下文错误将在文档写出或落盘时返回
// 入参: font 文档字体句柄, size 字号(pt), x 基线X, y 基线Y, text UTF-8文本
func (p *PageBuilder) DrawText(font *DocumentFont, size, x, y float64, text string) {
	if err := p.DrawTextContext(p.doc.effectiveContext(), font, size, x, y, text); err != nil && p.err == nil {
		p.err = err
	}
}

// DrawTextContext 在取消上下文内于基线坐标(x, y)绘制单行文本并立即传播文本整形或取消错误
// 入参: ctx 取消上下文, font 文档字体句柄, size 字号(pt), x 基线X, y 基线Y, text UTF-8文本
// 返回: error 整形或取消错误
func (p *PageBuilder) DrawTextContext(ctx context.Context, font *DocumentFont, size, x, y float64, text string) error {
	if p.flushed || font == nil || font.doc != p.doc || size <= 0 || text == "" {
		return nil
	}
	if ctx == nil {
		ctx = p.doc.effectiveContext()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p.fonts[font.resName] = font
	if font.standard {
		encoded := encodeStandardFontBytes(font.baseName, text)
		p.buf.WriteString("BT /")
		p.buf.WriteString(string(font.resName))
		p.buf.WriteByte(' ')
		p.writeNum(size)
		p.buf.WriteString(" Tf 1 0 0 1 ")
		p.writeNums(x, y)
		p.buf.WriteString(" Tm ")
		p.buf.Write(AppendString(p.buf.AvailableBuffer(), encoded))
		p.buf.WriteString(" Tj ET\n")
		return nil
	}
	if p.doc.opts.TextShaper != nil {
		shaped, err := p.doc.opts.TextShaper(ctx, font.pdfFont, text, false)
		if err != nil {
			return err
		}
		if len(shaped) > 0 {
			runes := []rune(text)
			clusters := make([]int, 0, len(shaped))
			for _, g := range shaped {
				if g.Cluster >= 0 && g.Cluster < len(runes) {
					clusters = append(clusters, g.Cluster)
				}
			}
			sort.Ints(clusters)
			unique := 0
			for _, c := range clusters {
				if unique == 0 || clusters[unique-1] != c {
					clusters[unique] = c
					unique++
				}
			}
			clusters = clusters[:unique]
			p.buf.WriteString("BT /")
			p.buf.WriteString(string(font.resName))
			p.buf.WriteByte(' ')
			p.writeNum(size)
			p.buf.WriteString(" Tf\n")
			for i, g := range shaped {
				clusterText := ""
				if g.Cluster >= 0 && g.Cluster < len(runes) && (i == 0 || shaped[i-1].Cluster != g.Cluster) {
					end := len(runes)
					if idx := sort.SearchInts(clusters, g.Cluster+1); idx < len(clusters) {
						end = clusters[idx]
					}
					clusterText = string(runes[g.Cluster:end])
				}
				cid := font.recordGlyphText(g.ID, clusterText, g.Width)
				gx := x + g.X*size/1000
				gy := y + g.Y*size/1000
				p.buf.WriteString("1 0 0 1 ")
				p.writeNums(gx, gy)
				p.buf.WriteString(" Tm <")
				writeHexUint16(&p.buf, cid)
				p.buf.WriteString("> Tj\n")
			}
			p.buf.WriteString("ET\n")
			return nil
		}
	}
	p.buf.WriteString("BT /")
	p.buf.WriteString(string(font.resName))
	p.buf.WriteByte(' ')
	p.writeNum(size)
	p.buf.WriteString(" Tf 1 0 0 1 ")
	p.writeNums(x, y)
	p.buf.WriteString(" Tm <")
	for _, r := range text {
		gid, _ := font.face.GlyphID(r)
		cid := font.recordGlyphText(gid, string(r), font.face.Advance(gid))
		writeHexUint16(&p.buf, cid)
	}
	p.buf.WriteString("> Tj ET\n")
	return nil
}

// MeasureText 测量单行文本在指定字体与字号下的水平宽度（单位pt）
// 入参: font 文档字体句柄, size 字号(pt), text UTF-8文本
// 返回: float64 文本宽度
func (p *PageBuilder) MeasureText(font *DocumentFont, size float64, text string) float64 {
	if font == nil {
		return 0
	}
	return font.MeasureText(size, text)
}

// MeasureTextContext 在取消上下文内测量单行文本水平宽度并传播文本整形错误
// 入参: ctx 取消上下文, font 文档字体句柄, size 字号(pt), text UTF-8文本
// 返回: float64 文本宽度, error 整形或取消错误
func (p *PageBuilder) MeasureTextContext(ctx context.Context, font *DocumentFont, size float64, text string) (float64, error) {
	if font == nil {
		return 0, nil
	}
	return font.MeasureTextContext(ctx, size, text)
}

// applyExtState 按当前透明度与混合模式登记并输出gs指令
func (p *PageBuilder) applyExtState() {
	key := docExtStateKey{
		fillAlpha:   int(math.Round(p.fillA * 1000)),
		strokeAlpha: int(math.Round(p.strokeA * 1000)),
		blendMode:   p.blend,
	}
	name, ok := p.doc.gsByKey[key]
	if !ok {
		name = Name("GS" + strconv.Itoa(len(p.doc.extStates)+1))
		p.doc.gsByKey[key] = name
		p.doc.extStates = append(p.doc.extStates, &docExtState{name: name, key: key})
	}
	p.gs[name] = true
	p.buf.WriteByte('/')
	p.buf.WriteString(string(name))
	p.buf.WriteString(" gs\n")
}

// emitImageDo 登记页面图像资源并写出图像定位与Do绘制指令
// 入参: entry 图像资源项, x 左下X, y 左下Y, w 宽度, h 高度
func (p *PageBuilder) emitImageDo(entry *docImageEntry, x, y, w, h float64) {
	p.images[entry.resName] = entry
	p.buf.WriteString("q ")
	p.writeNums(w, 0, 0, h, x, y)
	p.buf.WriteString(" cm /")
	p.buf.WriteString(string(entry.resName))
	p.buf.WriteString(" Do Q\n")
}

// writeNum 向内容流写入精简浮点数
// 入参: v 浮点数
func (p *PageBuilder) writeNum(v float64) {
	p.buf.Write(AppendNumber(p.buf.AvailableBuffer(), v, 4))
}

// writeNums 向内容流以空格分隔写入多个浮点数
// 入参: vals 浮点数列表
func (p *PageBuilder) writeNums(vals ...float64) {
	for i, v := range vals {
		if i > 0 {
			p.buf.WriteByte(' ')
		}
		p.buf.Write(AppendNumber(p.buf.AvailableBuffer(), v, 4))
	}
}
