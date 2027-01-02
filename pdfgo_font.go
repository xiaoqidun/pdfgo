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
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf16"
	"unicode/utf8"
)

// 字体常驻与流式缓存容量阈值
const (
	maxFontCacheEntries             = 256
	maxFontCacheBytes         int64 = 128 << 20
	streamingFontCacheEntries       = 64
	streamingFontCacheBytes   int64 = 24 << 20
)

// maxType3CharProcCacheBytes 限制单个Type3字体常驻缓存的CharProc解压字节上限
const maxType3CharProcCacheBytes int64 = 8 << 20

// 预定义Unicode官方CMap编码类型枚举
const (
	predefinedUnicodeUnset uint8 = iota
	predefinedUnicodeNone
	predefinedUnicodeUTF16
	predefinedUnicodeUTF8
	predefinedUnicodeUTF32
)

// errFontCmapUnavailable 表示缺少适用字符表，非符号字体可改用名称表
var errFontCmapUnavailable = errors.New("TrueType cmap unavailable")

// errRecoveredCmapGlyphUnavailable 表示恢复字符表与名称表均未提供实际字形
var errRecoveredCmapGlyphUnavailable = errors.New("recovered cmap has no valid glyph mapping")

// coreFontResources 保存标准14种字体的原始度量资源及授权文件
// https://github.com/apache/pdfbox/tree/trunk/pdfbox/src/main/resources/org/apache/pdfbox/resources/afm
//
//go:embed assets/afm
var coreFontResources embed.FS

// adobeGlyphResources 保存Adobe字形映射、命名资源及授权文件
// https://github.com/adobe-type-tools/agl-aglfn
//
//go:embed assets/glyph/agl-aglfn
var adobeGlyphResources embed.FS

// coreFontSlots 为标准14种字体分别维护独立的sync.Once懒加载槽，避免触发单字体时解析全部14个AFM
var coreFontSlots = [14]coreFontSlot{
	{name: "Courier"},
	{name: "Courier-Bold"},
	{name: "Courier-Oblique"},
	{name: "Courier-BoldOblique"},
	{name: "Helvetica"},
	{name: "Helvetica-Bold"},
	{name: "Helvetica-Oblique"},
	{name: "Helvetica-BoldOblique"},
	{name: "Times-Roman"},
	{name: "Times-Bold"},
	{name: "Times-Italic"},
	{name: "Times-BoldItalic"},
	{name: "Symbol"},
	{name: "ZapfDingbats"},
}

// adobeGlyphTable、dingbatGlyphTable与macPostNames惰性初始化槽位
var (
	adobeGlyphTableOnce   sync.Once
	adobeGlyphTableVal    glyphNameTable
	dingbatGlyphTableOnce sync.Once
	dingbatGlyphTableVal  glyphNameTable
	macPostNamesOnce      sync.Once
	macPostNamesVal       [258]string
)

// FontDescriptor 保存PDF字体描述符中的字体族、字重、标志位与垂直度量信息
type FontDescriptor struct {
	FontFamily  string
	FontName    string
	FontWeight  float64
	Flags       int64
	ItalicAngle float64
	Ascent      float64
	Descent     float64
	CapHeight   float64
	XHeight     float64
	StemV       float64
	FixedPitch  bool
	Serif       bool
	Italic      bool
	ForceBold   bool
	Symbolic    bool
}

// Font 保存PDF字体程序、字符映射及字宽（不依赖渲染后端），可由阅读器缓存共享，所有字段及切片均只读
// Vertical为true时采用竖排度量（字形仍以横排原点描述）；Recovered表示已诊断恢复，Dictionary仍保留原始声明
// MissingWidths表示非复合未内嵌且非标准核心字体缺失Widths与默认字宽并在诊断模式按标准回退；BoundingBox为非Type3描述符边界，FallbackBoundingBox为未内嵌标准字体AFM保守边界（千分之一文字空间，不用于排版）
type Font struct {
	Name                 string
	Subtype              Name
	Program              []byte
	ProgramType          Name
	Dictionary           Dictionary
	Descriptor           *FontDescriptor
	BoundingBox          *Rectangle
	FallbackBoundingBox  *Rectangle
	Unicode              UnicodeMap
	Vertical             bool
	Recovered            bool
	MissingWidths        bool
	widths               [256]float64
	widthMask            [4]uint64
	widthCount           uint16
	defaultWidth         float64
	defaultWidthDeclared bool
	descriptorRef        Reference
	programRef           Reference
	toUnicodeObject      Object
	programMetrics       *fontProgramMetrics
	ttfMetrics           *ttfFontMetrics
	coreName             string
	cidWidths            cidMetrics[float64]
	verticals            cidMetrics[VerticalMetrics]
	defaultVertical      [2]float64
	composite            bool
	cidType2             bool
	encoding             Name
	predefinedUnicode    uint8
	cidMap               *cidCMap
	cidUnicodeCompact    *compactUnicodeMap
	cidUnicodeName       Name
	glyphMap             []byte
	glyphCount           uint32
	simpleCmap           []byte
	cmapEncoding         Name
	cmapRecovered        bool
	symbolic             bool
	post                 *fontPostMapping
	cffGlyphs            map[uint32]uint16
	cffNames             map[uint32]string
	differences          map[uint32]string
	type3Matrix          Matrix
	type3Bounds          *Rectangle
	type3Procs           Dictionary
	type3ProcState       map[Name]uint8
	type3Resources       Dictionary
	runtime              *fontRuntimeCache
	reader               *Reader
	cache                *objectCache
	hasWarning           bool
}

// fontRuntimeCache 将字体运行时并发缓存收敛到堆对象中，避免值拷贝Font时触发锁拷贝告警
type fontRuntimeCache struct {
	encode          atomic.Pointer[fontEncodeCache]
	type3Stream     atomic.Pointer[type3CharProcCache]
	decode          atomic.Pointer[fontDecodeFastTable]
	simpleRender    atomic.Pointer[simpleFontDecodeTable]
	simpleText      atomic.Pointer[simpleFontDecodeTable]
	reverseUnicode  atomic.Pointer[fontReverseUnicodeTable]
	programHashOnce sync.Once
	programHash     [32]byte
	unicodeMu       sync.Mutex
	unicodeLoaded   atomic.Bool
	unicodeMap      atomic.Pointer[UnicodeMap]
	compactU1       *compactUnicodeMap
	compactU2       *compactUnicodeMap
	unicodeErr      error
	unicodeWarn     string
}

// simpleFontDecodeTable 缓存非复合简单字体0..255单字节码的扁平只读解码结果
type simpleFontDecodeTable struct {
	glyphs [256]Glyph
	ready  [256]bool
}

// fontReverseUnicodeTable 惰性缓存内嵌TrueType/OpenType字体的GID到Unicode反查映射
type fontReverseUnicodeTable struct {
	gidToRune map[uint16]rune
	gidToText map[uint16]string
}

// fontDecodeFastTable 以零指针compactUnicodeMap缓存1至2字节字符码查找表，消除第二份含指针大map与逐字符string堆分配
type fontDecodeFastTable struct {
	c1     *compactUnicodeMap
	c2     *compactUnicodeMap
	uOther bool
}

// sfntTableEntry 保存单次扫描SFNT目录提取的单张表切片及越界或重复状态
type sfntTableEntry struct {
	data      []byte
	present   bool
	invalid   bool
	duplicate bool
}

// sfntDirectory 保存单次遍历SFNT字体表目录提取的核心表索引，消除多遍重复扫描
type sfntDirectory struct {
	ready bool
	err   error
	cmap  sfntTableEntry
	maxp  sfntTableEntry
	post  sfntTableEntry
	cff   sfntTableEntry
	head  sfntTableEntry
	hhea  sfntTableEntry
	hmtx  sfntTableEntry
}

// type3CharProcEntry 保存已解压的只读Type3字形CharProc流数据与d0/d1分类标记
type type3CharProcEntry struct {
	stream *Stream
	data   []byte
	kind   uint8
}

// type3CharProcCache 并发安全缓存单个Type3字体的CharProc解压流，消除高频字形重复Flate解压
type type3CharProcCache struct {
	mu      sync.RWMutex
	entries map[Name]type3CharProcEntry
	bytes   int64
}

// Glyph 保存原始字符码、Unicode文本、字形名称、编号和千分之一字宽
// 缺少Unicode映射但具有字形编号或未定义字形时，Text为空，不推测字符含义
// CID保留复合字体字符标识，只有可确定内嵌字形编号时HasID才为true
// Vertical仅在竖排字体中有效，Width始终保留横排字宽
type Glyph struct {
	Name      string
	Code      uint32
	Text      string
	CID       uint16
	ID        uint16
	HasID     bool
	Width     float64
	Vertical  VerticalMetrics
	WordSpace bool
}

// coreFontMetrics 保存标准字体的缺省编码、字宽及整体边界
type coreFontMetrics struct {
	names  [256]string
	widths map[string]float64
	bounds *Rectangle
}

// coreFontSlot 保存单个标准14字体的按需懒加载槽位
type coreFontSlot struct {
	name    string
	once    sync.Once
	metrics *coreFontMetrics
	err     error
}

// glyphNameEntry 保存按名称排序的紧凑字形到Unicode条目
type glyphNameEntry struct {
	name  string
	value string
}

// glyphNameTable 以紧凑排序切片保存只读字形名映射，二分查找免大map分配
type glyphNameTable struct {
	entries []glyphNameEntry
}

// fontPostMapping 延迟解析只读名称表，字体副本共用映射而不复制同步状态
type fontPostMapping struct {
	program []byte
	mu      sync.RWMutex
	ready   bool
	glyphs  map[string]uint16
	err     error
}

// TextShaper 使用源字体整形单行文字，包括脚本分段和双向排列，不替换字体或修改源数据
// 字形编号须对应Font.Program；rightToLeft指定段落方向，断行后保持该方向
// 入参: ctx 取消上下文, font 源字体, text 单行原文, rightToLeft 段落是否从右向左
// 返回: []ShapedGlyph 逻辑簇顺序的定位字形, error 整形或取消错误
type TextShaper func(ctx context.Context, font *Font, text string, rightToLeft bool) ([]ShapedGlyph, error)

// ShapedGlyph 保存整形后的字形编号、原文簇及千分之一字号的定位与推进量
// Cluster为原文的Unicode码点索引，VisualOrder为簇从左到右的零起始连续序号，同簇字形共用序号
// X和Y相对行起点及基线，横轴向右、纵轴向上，Advance为横向推进量
// Width为字体程序的横向字宽，不含整形调整，同一字形须保持一致
type ShapedGlyph struct {
	ID            uint16
	Cluster       int
	VisualOrder   int
	X, Y, Advance float64
	Width         float64
}

// adobeGlyphTable 按需懒加载紧凑排序通用Adobe字形映射表
// 返回: glyphNameTable 字形映射表
func adobeGlyphTable() glyphNameTable {
	adobeGlyphTableOnce.Do(func() {
		adobeGlyphTableVal = loadGlyphNameTable("glyphlist.txt")
	})
	return adobeGlyphTableVal
}

// dingbatGlyphTable 按需懒加载ZapfDingbats专用小表，未命中再回退adobeGlyphTable免复制主表
// 返回: glyphNameTable 字形映射表
func dingbatGlyphTable() glyphNameTable {
	dingbatGlyphTableOnce.Do(func() {
		dingbatGlyphTableVal = loadGlyphNameTable("zapfdingbats.txt")
	})
	return dingbatGlyphTableVal
}

// initMacPostNames 填充TrueType标准Macintosh 258项字形名表
func initMacPostNames() {
	macPostNamesVal[0] = ".notdef"
	macPostNamesVal[1] = ".null"
	macPostNamesVal[2] = "nonmarkingreturn"
	copy(macPostNamesVal[3:98], pdfMacRomanNames[32:127])
	copy(macPostNamesVal[98:226], pdfMacRomanNames[128:256])
	macPostNamesVal[172] = "nonbreakingspace"
	extra := [32]string{
		"Lslash", "lslash", "Scaron", "scaron", "Zcaron", "zcaron", "brokenbar", "Eth",
		"eth", "Yacute", "yacute", "Thorn", "thorn", "minus", "multiply", "onesuperior",
		"twosuperior", "threesuperior", "onehalf", "onequarter", "threequarters", "franc", "Gbreve", "gbreve",
		"Idotaccent", "Scedilla", "scedilla", "Cacute", "cacute", "Ccaron", "ccaron", "dcroat",
	}
	copy(macPostNamesVal[226:], extra[:])
}

// macPostNames 按需懒加载TrueType标准Macintosh 258项字形名表，返回只读指针避免4KiB数组拷贝
// 返回: *[258]string 标准字形名数组指针
func macPostNames() *[258]string {
	macPostNamesOnce.Do(initMacPostNames)
	return &macPostNamesVal
}

// coreFontSlotIndex 返回标准14字体在coreFontSlots中的下标，非标准字体返回-1
// 入参: name 字体名称
// 返回: int 槽位下标或-1
func coreFontSlotIndex(name string) int {
	switch name {
	case "Courier":
		return 0
	case "Courier-Bold":
		return 1
	case "Courier-Oblique":
		return 2
	case "Courier-BoldOblique":
		return 3
	case "Helvetica":
		return 4
	case "Helvetica-Bold":
		return 5
	case "Helvetica-Oblique":
		return 6
	case "Helvetica-BoldOblique":
		return 7
	case "Times-Roman":
		return 8
	case "Times-Bold":
		return 9
	case "Times-Italic":
		return 10
	case "Times-BoldItalic":
		return 11
	case "Symbol":
		return 12
	case "ZapfDingbats":
		return 13
	default:
		return -1
	}
}

// loadCoreFontMetrics 按单字体名称独立懒加载对应的标准14字体AFM度量
// 入参: name 字体名称
// 返回: *coreFontMetrics 字体度量（非标准字体返回nil）, error 解析错误
func loadCoreFontMetrics(name string) (*coreFontMetrics, error) {
	idx := coreFontSlotIndex(name)
	if idx < 0 {
		return nil, nil
	}
	slot := &coreFontSlots[idx]
	slot.once.Do(func() {
		data, err := coreFontResources.ReadFile("assets/afm/" + slot.name + ".afm")
		if err != nil {
			slot.err = err
			return
		}
		metrics, err := parseCoreFontMetrics(data)
		if err != nil {
			slot.err = fmt.Errorf("font %s: %w", slot.name, err)
			return
		}
		slot.metrics = metrics
	})
	return slot.metrics, slot.err
}

// classifyPredefinedUnicode 预判定以Unicode编码命名的官方CMap枚举，避免逐字符扫描字符串
// 入参: name 官方编码名称
// 返回: uint8 预定义编码枚举值
func classifyPredefinedUnicode(name Name) uint8 {
	encoding := string(name)
	if !strings.HasPrefix(encoding, "Uni") {
		return predefinedUnicodeNone
	}
	if strings.Contains(encoding, "-UCS2-") || strings.Contains(encoding, "-UTF16-") {
		return predefinedUnicodeUTF16
	}
	if strings.Contains(encoding, "-UTF8-") {
		return predefinedUnicodeUTF8
	}
	if strings.Contains(encoding, "-UTF32-") {
		return predefinedUnicodeUTF32
	}
	return predefinedUnicodeNone
}

// decodePredefinedUnicode 按预判定枚举将官方Unicode CMap字符码转为Unicode文本
// 入参: kind 预判定编码枚举, name 官方编码名称, raw 字符码
// 返回: string Unicode文本, bool 是否为有效Unicode编码
func decodePredefinedUnicode(kind uint8, name Name, raw []byte) (string, bool) {
	switch kind {
	case predefinedUnicodeUnset:
		return predefinedCodeUnicode(name, raw)
	case predefinedUnicodeNone:
		return "", false
	case predefinedUnicodeUTF16:
		value, err := unicodeBytes(raw)
		return value, err == nil
	case predefinedUnicodeUTF8:
		return string(raw), utf8.Valid(raw)
	case predefinedUnicodeUTF32:
		if len(raw) != 4 {
			return "", false
		}
		value := rune(codeNumber(raw))
		return string(value), utf8.ValidRune(value)
	default:
		return predefinedCodeUnicode(name, raw)
	}
}

// predefinedCodeUnicode 还原以Unicode编码命名的官方CMap字符，不推测其他编码
// 入参: name 官方编码名称, raw 字符码
// 返回: string Unicode文本, bool 是否为有效Unicode编码
func predefinedCodeUnicode(name Name, raw []byte) (string, bool) {
	return decodePredefinedUnicode(classifyPredefinedUnicode(name), name, raw)
}

// isPredefinedUnicodeCMap 判断名称是否属于以Unicode编码命名的官方CMap
// 入参: name 官方编码名称
// 返回: bool 是否为预定义Unicode CMap
func isPredefinedUnicodeCMap(name Name) bool {
	encoding := string(name)
	return strings.HasPrefix(encoding, "Uni") && (strings.Contains(encoding, "-UCS2-") || strings.Contains(encoding, "-UTF16-") || strings.Contains(encoding, "-UTF8-") || strings.Contains(encoding, "-UTF32-"))
}

// predefinedUnicodeCode 将单字符按以Unicode编码命名的官方CMap反向编码为原始字符码
// 入参: name 官方编码名称, ch Unicode字符
// 返回: string 原始字符码, bool 是否为有效Unicode编码
func predefinedUnicodeCode(name Name, ch rune) (string, bool) {
	if !utf8.ValidRune(ch) {
		return "", false
	}
	encoding := string(name)
	if !strings.HasPrefix(encoding, "Uni") {
		return "", false
	}
	if strings.Contains(encoding, "-UCS2-") {
		if ch > 0xFFFF {
			return "", false
		}
		return string([]byte{byte(ch >> 8), byte(ch)}), true
	}
	if strings.Contains(encoding, "-UTF16-") {
		if ch <= 0xFFFF {
			return string([]byte{byte(ch >> 8), byte(ch)}), true
		}
		r1, r2 := utf16.EncodeRune(ch)
		return string([]byte{byte(r1 >> 8), byte(r1), byte(r2 >> 8), byte(r2)}), true
	}
	if strings.Contains(encoding, "-UTF8-") {
		var buf [utf8.UTFMax]byte
		n := utf8.EncodeRune(buf[:], ch)
		return string(buf[:n]), true
	}
	if strings.Contains(encoding, "-UTF32-") {
		return string([]byte{byte(ch >> 24), byte(ch >> 16), byte(ch >> 8), byte(ch)}), true
	}
	return "", false
}

// classifyType3CharProc 扫描CharProc首条度量指令以区分d0有色(1)与d1无色(2)，未命中返回0
// 入参: data 解压后的CharProc字节流
// 返回: uint8 0未知/1有色d0/2无色d1
func classifyType3CharProc(data []byte) uint8 {
	p := objectParser{data: data, content: true}
	limit := min(len(data), 512)
	for steps := 0; p.pos < limit && steps < 32; steps++ {
		p.skipSpace()
		if p.pos >= limit {
			break
		}
		b := data[p.pos]
		if b == '/' || b == '(' || b == '<' || b == '[' || b == '+' || b == '-' || b == '.' || (b >= '0' && b <= '9') {
			if b == '(' || b == '<' || b == '[' {
				return 0
			}
			if b == '/' {
				p.pos++
			}
			for p.pos < len(data) && !isDelimiter(data[p.pos]) {
				p.pos++
			}
			continue
		}
		raw := p.tokenBytes()
		if len(raw) == 2 && raw[0] == 'd' {
			if raw[1] == '0' {
				return 1
			}
			if raw[1] == '1' {
				return 2
			}
		}
		return 0
	}
	return 0
}

// fontMemoryBytes 估算单个已解析字体对象的近似常驻内存字节数，排除全局共享不可变CMap
// 入参: f 字体资源
// 返回: int64 估算字节数
func fontMemoryBytes(f *Font) int64 {
	if f == nil {
		return 0
	}
	cost := int64(512) + int64(len(f.Name)) + int64(len(f.Subtype)) + int64(len(f.Program)) + int64(len(f.ProgramType)) + int64(len(f.coreName)) + int64(len(f.encoding)) + int64(len(f.cmapEncoding)) + int64(len(f.glyphMap)) + int64(len(f.simpleCmap))
	cost += int64(len(f.Dictionary)+len(f.type3Procs)+len(f.type3Resources)) * 64
	cost += int64(f.widthCount)*8 + int64(len(f.type3ProcState))*24 + int64(len(f.cidWidths.ranges))*24 + int64(len(f.verticals.ranges))*40 + int64(len(f.cffGlyphs))*16
	for k, v := range f.Unicode {
		cost += 64 + int64(len(k)) + int64(len(v))
	}
	if f.cidUnicodeName == "" && f.cidUnicodeCompact != nil {
		cost += int64(len(f.cidUnicodeCompact.ranges))*8 + int64(len(f.cidUnicodeCompact.special))*12 + int64(len(f.cidUnicodeCompact.specialText))
	}
	for _, name := range f.cffNames {
		cost += 48 + int64(len(name))
	}
	for _, name := range f.differences {
		cost += 48 + int64(len(name))
	}
	for current := f.cidMap; current != nil && !current.shared; current = current.base {
		cost += 512 + int64(len(current.ranges))*32 + int64(len(current.spaces))*16 + int64(len(current.notdef))*32 + int64(len(current.registry)) + int64(len(current.ordering))
		for _, bucket := range current.spaceByFirst {
			cost += int64(len(bucket)) * 2
		}
		if current.spaceSecondMask != nil {
			cost += 8192
		}
		for _, sb := range current.spaceSecond {
			if sb == nil {
				continue
			}
			cost += 6144
			for _, sub := range sb.bySecond {
				cost += int64(len(sub)) * 2
			}
		}
	}
	if f.ttfMetrics != nil {
		cost += 64 + int64(len(f.ttfMetrics.hmtx))
	}
	if f.post != nil {
		f.post.mu.RLock()
		cost += 64 + int64(len(f.post.glyphs))*48
		f.post.mu.RUnlock()
	}
	if f.programMetrics != nil {
		cost += 128
	}
	return cost
}

// scanSFNTDirectoryContext 单次扫描SFNT字体表目录并提取核心表索引，消除多表重复遍历
// 入参: ctx 取消上下文, data 字体数据
// 返回: sfntDirectory 表目录索引
func scanSFNTDirectoryContext(ctx context.Context, data []byte) sfntDirectory {
	var dir sfntDirectory
	dir.ready = true
	if err := ctx.Err(); err != nil {
		dir.err = err
		return dir
	}
	if len(data) < 12 {
		dir.err = fmt.Errorf("truncated SFNT font")
		return dir
	}
	count := int(binary.BigEndian.Uint16(data[4:6]))
	if count > (len(data)-12)/16 {
		dir.err = fmt.Errorf("invalid SFNT directory")
		return dir
	}
	dataLen := uint64(len(data))
	recordTable := func(dst *sfntTableEntry, rec []byte) {
		if dst.invalid {
			return
		}
		offset, length := uint64(binary.BigEndian.Uint32(rec[8:])), uint64(binary.BigEndian.Uint32(rec[12:]))
		if offset+length > dataLen {
			dst.invalid = true
			return
		}
		if dst.present {
			dst.duplicate = true
			return
		}
		dst.data = data[offset : offset+length]
		dst.present = true
	}
	for n := 0; n < count; n++ {
		if n&255 == 0 {
			if err := ctx.Err(); err != nil {
				dir.err = err
				return dir
			}
		}
		rec := data[12+n*16:]
		switch binary.BigEndian.Uint32(rec[:4]) {
		case 0x636d6170:
			recordTable(&dir.cmap, rec)
		case 0x6d617870:
			recordTable(&dir.maxp, rec)
		case 0x706f7374:
			recordTable(&dir.post, rec)
		case 0x43464620:
			recordTable(&dir.cff, rec)
		case 0x68656164:
			recordTable(&dir.head, rec)
		case 0x68686561:
			recordTable(&dir.hhea, rec)
		case 0x686d7478:
			recordTable(&dir.hmtx, rec)
		}
	}
	if err := ctx.Err(); err != nil {
		dir.err = err
	}
	return dir
}

// fontTable 读取SFNT字体的指定表并校验目录与数据范围
// 入参: data 字体数据, tag 表标签
// 返回: []byte 表数据或空值, error 解析错误
func fontTable(data []byte, tag string) ([]byte, error) {
	return fontTableContext(context.Background(), data, tag)
}

// fontTableContext 读取字体表目录并响应本次取消
// 入参: ctx 取消上下文, data 字体数据, tag 表标签
// 返回: []byte 表数据或空值, error 解析或取消错误
func fontTableContext(ctx context.Context, data []byte, tag string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) < 12 {
		return nil, fmt.Errorf("truncated SFNT font")
	}
	count := int(binary.BigEndian.Uint16(data[4:6]))
	if count > (len(data)-12)/16 {
		return nil, fmt.Errorf("invalid SFNT directory")
	}
	var table []byte
	for n := 0; n < count; n++ {
		if n&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		record := data[12+n*16:]
		if string(record[:4]) != tag {
			continue
		}
		offset, length := uint64(binary.BigEndian.Uint32(record[8:])), uint64(binary.BigEndian.Uint32(record[12:]))
		if offset+length > uint64(len(data)) {
			return nil, fmt.Errorf("invalid SFNT %s table", tag)
		}
		if table != nil {
			return nil, fmt.Errorf("duplicate SFNT %s table", tag)
		}
		table = data[offset : offset+length]
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return table, nil
}

// fontCmapFromTableContext 从已提取的cmap表切片选择并校验TrueType字符表
// 入参: ctx 取消上下文, cmap 原始cmap表数据, symbolic 是否为符号字体, warning 独立候选恢复诊断
// 返回: []byte 已校验字符表, Name 映射编码, error 解析或取消错误
func fontCmapFromTableContext(ctx context.Context, cmap []byte, symbolic bool, warning func(Diagnostic)) ([]byte, Name, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if len(cmap) == 0 {
		return nil, "", errFontCmapUnavailable
	}
	if len(cmap) < 4 {
		return nil, "", fmt.Errorf("truncated TrueType cmap")
	}
	entries := int(binary.BigEndian.Uint16(cmap[2:]))
	if entries > (len(cmap)-4)/8 {
		return nil, "", fmt.Errorf("invalid cmap directory")
	}
	type candidate struct {
		index, priority int
		offset          uint32
		encoding        Name
	}
	var candidates []candidate
	for n := 0; n < entries; n++ {
		if n&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, "", err
			}
		}
		record := cmap[4+n*8:]
		offset := binary.BigEndian.Uint32(record[4:])
		platform, encoding := binary.BigEndian.Uint16(record), binary.BigEndian.Uint16(record[2:])
		priority := -1
		if symbolic {
			if entries == 1 {
				priority = 1
			}
			if platform == 1 && encoding == 0 {
				priority = 2
			}
			if platform == 3 && encoding == 0 {
				priority = 3
			}
		} else {
			if platform == 1 && encoding == 0 {
				priority = 0
			}
			if platform == 0 && encoding != 5 {
				priority = 1
				if encoding == 4 {
					priority = 2
				}
			}
			if platform == 3 && encoding == 1 {
				priority = 3
			}
			if platform == 3 && encoding == 10 {
				priority = 4
			}
		}
		if priority >= 0 {
			encodingName := Name("Unicode")
			if platform == 3 && encoding == 0 {
				encodingName = "Symbol"
			} else if platform == 1 && encoding == 0 {
				encodingName = "MacRomanEncoding"
			}
			candidates = append(candidates, candidate{n, priority, offset, encodingName})
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if len(candidates) == 0 {
		return nil, "", errFontCmapUnavailable
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].priority > candidates[j].priority })
	if warning == nil {
		candidates = candidates[:1]
	}
	var firstErr error
	var failedOffsets map[uint32]bool
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if failedOffsets[candidate.offset] {
			continue
		}
		var table []byte
		var err error
		if uint64(candidate.offset) < uint64(4+entries*8) {
			err = fmt.Errorf("invalid cmap offset")
		} else {
			table, err = fontCmapSubtableContext(ctx, cmap, uint64(candidate.offset))
		}
		if cancelled := ctx.Err(); cancelled != nil {
			return nil, "", cancelled
		}
		if err != nil {
			if warning == nil {
				return nil, "", err
			}
			if firstErr == nil {
				firstErr = err
			}
			if failedOffsets == nil {
				failedOffsets = make(map[uint32]bool)
			}
			failedOffsets[candidate.offset] = true
			continue
		}
		if firstErr != nil {
			warning(Diagnostic{Message: fmt.Sprintf("PDF font cmap preferred subtable unavailable: %v; independent subtable %d (%s) retained", firstErr, candidate.index, candidate.encoding)})
			if err := ctx.Err(); err != nil {
				return nil, "", err
			}
		}
		return table, candidate.encoding, nil
	}
	return nil, "", firstErr
}

// fontCmapSubtableContext 校验独立子表声明的完整范围及内部映射，不修补原始字节
// 入参: ctx 取消上下文, cmap 字符表可用范围, offset 子表起点
// 返回: []byte 已校验子表, error 解析或取消错误
func fontCmapSubtableContext(ctx context.Context, cmap []byte, offset uint64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset+2 > uint64(len(cmap)) {
		return nil, fmt.Errorf("invalid cmap offset")
	}
	table := cmap[offset:]
	format := binary.BigEndian.Uint16(table)
	var length uint64
	switch format {
	case 0, 2, 4, 6:
		if len(table) < 4 {
			return nil, fmt.Errorf("truncated cmap")
		}
		length = uint64(binary.BigEndian.Uint16(table[2:]))
	case 8, 10, 12, 13:
		if len(table) < 8 {
			return nil, fmt.Errorf("truncated cmap")
		}
		length = uint64(binary.BigEndian.Uint32(table[4:]))
	default:
		return nil, &UnsupportedError{Feature: fmt.Sprintf("TrueType cmap format %d", format)}
	}
	if length < 4 || length > uint64(len(table)) {
		return nil, fmt.Errorf("invalid cmap length")
	}
	table = table[:length]
	if err := validateFontCmap(ctx, table); err != nil {
		return nil, err
	}
	return table, nil
}

// validateFontCmap 校验字符表范围、分段顺序及字形数组，不展开字符集合
// 入参: ctx 取消上下文, table 已截取的字符表
// 返回: error 字符表或取消错误
func validateFontCmap(ctx context.Context, table []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(table) < 4 {
		return fmt.Errorf("truncated cmap")
	}
	u16 := func(n int) uint16 { return binary.BigEndian.Uint16(table[n:]) }
	format := u16(0)
	switch format {
	case 0:
		if len(table) < 262 {
			return fmt.Errorf("truncated cmap format 0")
		}
	case 2:
		if len(table) < 526 {
			return fmt.Errorf("truncated cmap format 2")
		}
		maximum := 0
		for index := range 256 {
			key := int(u16(6 + 2*index))
			if key%8 != 0 || key > len(table)-526 {
				return fmt.Errorf("invalid cmap subheader")
			}
			maximum = max(maximum, key)
		}
		for key := 0; key <= maximum; key += 8 {
			if key&2047 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			address := 518 + key
			first, count, offset := int(u16(address)), int(u16(address+2)), int(u16(address+6))
			if first+count > 256 || offset%2 != 0 || count != 0 && (address+6+offset < 526+maximum || count*2 > len(table)-address-6-offset) {
				return fmt.Errorf("invalid cmap subheader glyph range")
			}
		}
	case 4:
		if len(table) < 16 {
			return fmt.Errorf("truncated cmap format 4")
		}
		count := int(u16(6)) / 2
		if u16(6)%2 != 0 || count == 0 || count > (len(table)-16)/8 {
			return fmt.Errorf("invalid cmap segments")
		}
		for index := range count {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			end, start := int(u16(14+index*2)), int(u16(16+count*2+index*2))
			if start > end || index != 0 && start <= int(u16(12+index*2)) {
				return fmt.Errorf("invalid cmap segment order")
			}
			address := 16 + count*6 + index*2
			offset := int(u16(address))
			terminal := index == count-1 && start == 65535 && end == 65535
			if offset != 0 && !terminal && (offset%2 != 0 || address+offset < 16+count*8 || 2*(end-start+1) > len(table)-address-offset) {
				return fmt.Errorf("invalid cmap glyph offset")
			}
		}
	case 6:
		if len(table) < 10 {
			return fmt.Errorf("truncated cmap format 6")
		}
		first, count := int(u16(6)), int(u16(8))
		if first+count > 65536 || count > (len(table)-10)/2 {
			return fmt.Errorf("invalid cmap glyph range")
		}
	case 10:
		if len(table) < 20 {
			return fmt.Errorf("truncated cmap format 10")
		}
		first, count := uint64(binary.BigEndian.Uint32(table[12:])), uint64(binary.BigEndian.Uint32(table[16:]))
		if first+count > 1<<32 || count > uint64((len(table)-20)/2) {
			return fmt.Errorf("invalid cmap glyph range")
		}
	case 8, 12, 13:
		offset := 16
		if format == 8 {
			offset = 8208
		}
		if len(table) < offset {
			return fmt.Errorf("truncated cmap format %d", format)
		}
		count := uint64(binary.BigEndian.Uint32(table[offset-4:]))
		if count > uint64((len(table)-offset)/12) {
			return fmt.Errorf("invalid cmap groups")
		}
		var previous uint32
		for index := uint64(0); index < count; index++ {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			group := table[offset+int(index)*12:]
			start, end, glyph := binary.BigEndian.Uint32(group), binary.BigEndian.Uint32(group[4:]), uint64(binary.BigEndian.Uint32(group[8:]))
			if start > end || index != 0 && start <= previous {
				return fmt.Errorf("invalid cmap group order")
			}
			previous = end
			if format != 13 {
				glyph += uint64(end) - uint64(start)
			}
			if glyph > 65535 {
				return fmt.Errorf("glyph index overflow")
			}
			if format == 8 {
				if start <= 65535 && end > 65535 {
					return fmt.Errorf("mixed cmap character range")
				}
				first, last := start, end
				wide := start > 65535
				if wide {
					first, last = start>>16, end>>16
				}
				for word := first; word <= last; word++ {
					if (word-first)&255 == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					if (table[12+word/8]&(1<<(7-word%8)) != 0) != wide {
						return fmt.Errorf("invalid cmap character width")
					}
				}
			}
		}
	default:
		return &UnsupportedError{Feature: fmt.Sprintf("TrueType cmap format %d", format)}
	}
	return ctx.Err()
}

// cmapUnicodeGlyph 查询Unicode字符，格式8按声明的宽字符前缀匹配编码值
// 入参: table 已校验字符表, code Unicode字符
// 返回: uint16 字形编号, error 映射或编码冲突错误
func cmapUnicodeGlyph(table []byte, code uint32) (uint16, error) {
	id, err := cmapGlyph(table, code)
	if err != nil || len(table) < 2 || binary.BigEndian.Uint16(table) != 8 || code <= 65535 || code > utf8.MaxRune {
		return id, err
	}
	high, low := utf16.EncodeRune(rune(code))
	packed, err := cmapGlyph(table, uint32(high)<<16|uint32(low))
	if err != nil {
		return 0, err
	}
	if id != 0 && packed != 0 && id != packed {
		return 0, fmt.Errorf("ambiguous cmap Unicode character")
	}
	if packed != 0 {
		return packed, nil
	}
	return id, nil
}

// cmapGlyph 从已校验的字符表查询字形编号，分段映射使用二分查找
// 入参: table 字符映射表, code 字符编码
// 返回: uint16 字形编号, error 解析错误
func cmapGlyph(table []byte, code uint32) (uint16, error) {
	if len(table) < 4 {
		return 0, fmt.Errorf("truncated cmap")
	}
	u16 := func(n int) uint16 { return binary.BigEndian.Uint16(table[n:]) }
	switch u16(0) {
	case 0:
		if len(table) < 262 {
			return 0, fmt.Errorf("truncated cmap format 0")
		}
		if code < 256 {
			return uint16(table[6+code]), nil
		}
	case 6:
		if len(table) < 10 {
			return 0, fmt.Errorf("truncated cmap format 6")
		}
		first, count := uint32(u16(6)), uint32(u16(8))
		if uint64(10)+uint64(count)*2 > uint64(len(table)) {
			return 0, fmt.Errorf("truncated cmap glyphs")
		}
		if code >= first && code-first < count {
			return u16(10 + int(code-first)*2), nil
		}
	case 2:
		if len(table) < 526 {
			return 0, fmt.Errorf("truncated cmap format 2")
		}
		if code > 65535 {
			return 0, nil
		}
		key := int(u16(6 + int(code>>8)*2))
		if code < 256 {
			if u16(6+int(code)*2) != 0 {
				return 0, nil
			}
			key = 0
		} else if key == 0 {
			return 0, nil
		}
		if key%8 != 0 || 526+key > len(table) {
			return 0, fmt.Errorf("invalid cmap subheader")
		}
		address := 518 + key
		first, count := uint32(u16(address)), uint32(u16(address+2))
		if first+count > 256 {
			return 0, fmt.Errorf("invalid cmap byte range")
		}
		low := code & 255
		if low < first || low-first >= count {
			return 0, nil
		}
		offset := address + 6 + int(u16(address+6)) + int(low-first)*2
		if offset+2 > len(table) {
			return 0, fmt.Errorf("invalid cmap glyph offset")
		}
		glyph := u16(offset)
		if glyph != 0 {
			glyph += u16(address + 4)
		}
		return glyph, nil
	case 10:
		if len(table) < 20 {
			return 0, fmt.Errorf("truncated cmap format 10")
		}
		first := uint64(binary.BigEndian.Uint32(table[12:]))
		count := uint64(binary.BigEndian.Uint32(table[16:]))
		if count > uint64((len(table)-20)/2) || first+count > 1<<32 {
			return 0, fmt.Errorf("invalid cmap glyph range")
		}
		if uint64(code) >= first && uint64(code)-first < count {
			return u16(20 + int(uint64(code)-first)*2), nil
		}
	case 4:
		if len(table) < 16 {
			return 0, fmt.Errorf("truncated cmap format 4")
		}
		count := int(u16(6)) / 2
		if count == 0 || 16+count*8 > len(table) {
			return 0, fmt.Errorf("invalid cmap segments")
		}
		if code > 65535 {
			return 0, nil
		}
		low, high := 0, count
		for low < high {
			middle := low + (high-low)/2
			if uint32(u16(14+middle*2)) < code {
				low = middle + 1
			} else {
				high = middle
			}
		}
		if n := low; n < count {
			start := uint32(u16(16 + count*2 + n*2))
			if code < start {
				return 0, nil
			}
			delta := u16(16 + count*4 + n*2)
			address := 16 + count*6 + n*2
			offset := u16(address)
			if offset == 0 {
				return uint16(code) + delta, nil
			}
			glyphAddress := address + int(offset) + int(code-start)*2
			if offset%2 != 0 || glyphAddress < 16+count*8 || glyphAddress+2 > len(table) {
				return 0, fmt.Errorf("invalid cmap glyph offset")
			}
			glyph := u16(glyphAddress)
			if glyph != 0 {
				glyph += delta
			}
			return glyph, nil
		}
	case 8, 12, 13:
		format, offset := u16(0), 16
		if format == 8 {
			offset = 8208
		}
		if len(table) < offset {
			return 0, fmt.Errorf("truncated cmap format %d", format)
		}
		count := uint64(binary.BigEndian.Uint32(table[offset-4:]))
		if count > uint64((len(table)-offset)/12) {
			return 0, fmt.Errorf("invalid cmap groups")
		}
		if format == 8 {
			word := code
			if code > 65535 {
				word >>= 16
			}
			if (table[12+word/8]&(1<<(7-word%8)) != 0) != (code > 65535) {
				return 0, nil
			}
		}
		low, high := 0, int(count)
		for low < high {
			middle := low + (high-low)/2
			if binary.BigEndian.Uint32(table[offset+middle*12+4:]) < code {
				low = middle + 1
			} else {
				high = middle
			}
		}
		if low < int(count) {
			group := table[offset+low*12:]
			start, end, glyph := binary.BigEndian.Uint32(group), binary.BigEndian.Uint32(group[4:]), binary.BigEndian.Uint32(group[8:])
			if start > end {
				return 0, fmt.Errorf("reversed cmap range")
			}
			if code >= start && code <= end {
				id := uint64(glyph)
				if format != 13 {
					id += uint64(code - start)
				}
				if id > 65535 {
					return 0, fmt.Errorf("glyph index overflow")
				}
				return uint16(id), nil
			}
		}
	default:
		return 0, &UnsupportedError{Feature: fmt.Sprintf("TrueType cmap format %d", u16(0))}
	}
	return 0, nil
}

// coreFontAlias 匹配明确的Base14度量兼容名称，不将任意外部字体替换为标准字体
// 入参: name 原始字体名称
// 返回: string 对应Base14名称，未匹配时为空
func coreFontAlias(name string) string {
	switch name {
	case "Arial", "ArialMT":
		return "Helvetica"
	case "Arial,Bold", "Arial-BoldMT":
		return "Helvetica-Bold"
	case "Arial,Italic", "Arial-ItalicMT":
		return "Helvetica-Oblique"
	case "Arial,BoldItalic", "Arial-BoldItalicMT":
		return "Helvetica-BoldOblique"
	case "TimesNewRoman", "TimesNewRomanPSMT":
		return "Times-Roman"
	case "TimesNewRoman,Bold", "TimesNewRomanPS-BoldMT":
		return "Times-Bold"
	case "TimesNewRoman,Italic", "TimesNewRomanPS-ItalicMT":
		return "Times-Italic"
	case "TimesNewRoman,BoldItalic", "TimesNewRomanPS-BoldItalicMT":
		return "Times-BoldItalic"
	case "CourierNew", "CourierNewPSMT":
		return "Courier"
	case "CourierNew,Bold", "CourierNewPS-BoldMT":
		return "Courier-Bold"
	case "CourierNew,Italic", "CourierNewPS-ItalicMT":
		return "Courier-Oblique"
	case "CourierNew,BoldItalic", "CourierNewPS-BoldItalicMT":
		return "Courier-BoldOblique"
	}
	return ""
}

// parseCoreFontMetrics 读取内置AFM资源中的字符编码、名称、横向字宽及边界
// 入参: data 原始AFM资源
// 返回: *coreFontMetrics 标准字体度量, error 无效字符度量
func parseCoreFontMetrics(data []byte) (*coreFontMetrics, error) {
	metrics := &coreFontMetrics{widths: make(map[string]float64)}
	remaining := -1
	boundsFound := false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "StartCharMetrics" {
			if len(fields) != 2 || remaining != -1 {
				return nil, fmt.Errorf("invalid AFM character count")
			}
			var err error
			remaining, err = strconv.Atoi(fields[1])
			if err != nil || remaining <= 0 {
				return nil, fmt.Errorf("invalid AFM character count")
			}
			continue
		}
		if fields[0] == "EndCharMetrics" {
			if remaining != 0 {
				return nil, fmt.Errorf("AFM character count mismatch")
			}
			return metrics, nil
		}
		if remaining < 0 && fields[0] == "FontBBox" {
			if len(fields) != 5 || boundsFound {
				return nil, fmt.Errorf("invalid AFM font bounds")
			}
			boundsFound = true
			var values [4]float64
			for index := range values {
				value, err := strconv.ParseFloat(fields[index+1], 64)
				if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
					return nil, fmt.Errorf("invalid AFM font bounds")
				}
				values[index] = value
			}
			bounds := Rectangle{values[0], values[1], values[2], values[3]}
			if bounds.XMin > bounds.XMax || bounds.YMin > bounds.YMax {
				return nil, fmt.Errorf("invalid AFM font bounds")
			}
			if bounds.XMin < bounds.XMax && bounds.YMin < bounds.YMax {
				metrics.bounds = &bounds
			}
		}
		if remaining < 0 || fields[0] == "Comment" {
			continue
		}
		code, name, width, hasWidth := -2, "", float64(0), false
		for _, field := range strings.Split(line, ";") {
			values := strings.Fields(field)
			if len(values) == 0 {
				continue
			}
			switch values[0] {
			case "C":
				if len(values) != 2 {
					return nil, fmt.Errorf("invalid AFM character code")
				}
				var err error
				code, err = strconv.Atoi(values[1])
				if err != nil || code < -1 || code > 255 {
					return nil, fmt.Errorf("invalid AFM character code")
				}
			case "N":
				if len(values) != 2 {
					return nil, fmt.Errorf("invalid AFM glyph name")
				}
				name = values[1]
			case "WX":
				if len(values) != 2 {
					return nil, fmt.Errorf("invalid AFM glyph width")
				}
				var err error
				width, err = strconv.ParseFloat(values[1], 64)
				if err != nil || math.IsNaN(width) || math.IsInf(width, 0) {
					return nil, fmt.Errorf("invalid AFM glyph width")
				}
				hasWidth = true
			}
		}
		if remaining == 0 || code == -2 || name == "" || !hasWidth {
			return nil, fmt.Errorf("invalid AFM character metrics")
		}
		if _, exists := metrics.widths[name]; exists || code >= 0 && metrics.names[code] != "" {
			return nil, fmt.Errorf("duplicate AFM character metrics")
		}
		metrics.widths[name] = width
		if code >= 0 {
			metrics.names[code] = name
		}
		remaining--
	}
	return nil, fmt.Errorf("missing AFM character metrics terminator")
}

// loadGlyphNameTable 加载并排序内置字形映射表
// 入参: name 内置映射文件名
// 返回: glyphNameTable 有序紧凑映射表
func loadGlyphNameTable(name string) glyphNameTable {
	data, err := adobeGlyphResources.ReadFile("assets/glyph/agl-aglfn/" + name)
	if err != nil {
		panic(err)
	}
	return parseGlyphNameTable(data)
}

// parseGlyphNameTable 读取Adobe字形列表并构建紧凑排序切片，按后写覆盖去重
// 入参: data 字形列表资源
// 返回: glyphNameTable 有序紧凑映射表
func parseGlyphNameTable(data []byte) glyphNameTable {
	lines := strings.Count(string(data), "\n") + 1
	entries := make([]glyphNameEntry, 0, lines)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		name, codes, ok := strings.Cut(line, ";")
		if !ok {
			continue
		}
		var value strings.Builder
		for _, code := range strings.Fields(codes) {
			n, err := strconv.ParseUint(code, 16, 32)
			if err != nil {
				continue
			}
			value.WriteRune(rune(n))
		}
		entries = append(entries, glyphNameEntry{name: name, value: value.String()})
	}
	slices.SortStableFunc(entries, func(a, b glyphNameEntry) int {
		return strings.Compare(a.name, b.name)
	})
	out := entries[:0]
	for _, e := range entries {
		if n := len(out); n > 0 && out[n-1].name == e.name {
			out[n-1].value = e.value
			continue
		}
		out = append(out, e)
	}
	return glyphNameTable{entries: slices.Clip(out)}
}

// glyphNameUnicode 按Adobe字形名称规则取得Unicode文本
// 入参: name 字形名称
// 返回: string Unicode文本, bool 是否有明确映射
func glyphNameUnicode(name string) (string, bool) {
	return glyphNameUnicodeLookup(name, false)
}

// glyphNameUnicodeDingbat 优先查ZapfDingbats表并回退Adobe通用字形表解析Unicode文本
// 入参: name 字形名称
// 返回: string Unicode文本, bool 是否有明确映射
func glyphNameUnicodeDingbat(name string) (string, bool) {
	return glyphNameUnicodeLookup(name, true)
}

// glyphNameUnicodeLookup 按紧凑排序表解析字形名称、后缀及组合字形
// 入参: name 字形名称, dingbat 是否优先查询ZapfDingbats表
// 返回: string Unicode文本, bool 是否有明确映射
func glyphNameUnicodeLookup(name string, dingbat bool) (string, bool) {
	name, _, _ = strings.Cut(name, ".")
	if dingbat {
		if value, ok := dingbatGlyphTable().lookup(name); ok {
			return value, true
		}
	}
	if value, ok := adobeGlyphTable().lookup(name); ok {
		return value, true
	}
	if strings.Contains(name, "_") {
		var value strings.Builder
		for _, part := range strings.Split(name, "_") {
			text, ok := glyphNameUnicodeLookup(part, dingbat)
			if !ok {
				return "", false
			}
			value.WriteString(text)
		}
		return value.String(), true
	}
	if strings.HasPrefix(name, "uni") && len(name) > 3 && (len(name)-3)%4 == 0 && isUpperHex(name[3:]) {
		var value strings.Builder
		for i := 3; i < len(name); i += 4 {
			n, err := strconv.ParseUint(name[i:i+4], 16, 16)
			if err != nil || n >= 0xD800 && n <= 0xDFFF {
				return "", false
			}
			value.WriteRune(rune(n))
		}
		return value.String(), true
	}
	if strings.HasPrefix(name, "u") && len(name) >= 5 && len(name) <= 7 && isUpperHex(name[1:]) {
		n, err := strconv.ParseUint(name[1:], 16, 32)
		if err == nil && n <= 0x10FFFF && (n < 0xD800 || n > 0xDFFF) {
			return string(rune(n)), true
		}
	}
	return "", false
}

// isUpperHex 判断字符串是否全部由大写十六进制数字组成
// 入参: text 待检字符串
// 返回: bool 是否全为大写十六进制数字
func isUpperHex(text string) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return len(text) != 0
}

// fontPostGlyphsContext 解析字形名称表，检查数组及名称展开的取消
// 入参: ctx 取消上下文, data SFNT字体数据
// 返回: map[string]uint16 完整名称映射, error 解析或取消错误
func fontPostGlyphsContext(ctx context.Context, data []byte) (map[string]uint16, error) {
	dir := scanSFNTDirectoryContext(ctx, data)
	return fontPostGlyphsFromTablesContext(ctx, &dir)
}

// fontPostGlyphsFromTablesContext 使用已扫描SFNT表目录解析字形名称表，避免重复扫描目录
// 入参: ctx 取消上下文, dir 已扫描的SFNT表目录
// 返回: map[string]uint16 完整名称映射, error 解析或取消错误
func fontPostGlyphsFromTablesContext(ctx context.Context, dir *sfntDirectory) (map[string]uint16, error) {
	table, err := dir.table("post")
	if err != nil || len(table) == 0 {
		return nil, err
	}
	if len(table) < 32 {
		return nil, fmt.Errorf("truncated TrueType post header")
	}
	format := binary.BigEndian.Uint32(table)
	if format == 0x30000 {
		return nil, nil
	}
	maxp, err := dir.table("maxp")
	if err != nil {
		return nil, err
	}
	if len(maxp) < 6 {
		return nil, fmt.Errorf("missing TrueType post glyph count")
	}
	count := int(binary.BigEndian.Uint16(maxp[4:]))
	result := make(map[string]uint16)
	add := func(index int, name string) {
		if name != "" && name != ".notdef" {
			if _, exists := result[name]; !exists {
				result[name] = uint16(index)
			}
		}
	}
	macNames := macPostNames()
	switch format {
	case 0x10000:
		if count != len(macNames) {
			return nil, fmt.Errorf("invalid TrueType post standard glyph count")
		}
		for index, name := range macNames {
			add(index, name)
		}
	case 0x20000, 0x25000:
		if len(table) < 34 || int(binary.BigEndian.Uint16(table[32:])) != count {
			return nil, fmt.Errorf("invalid TrueType post glyph count")
		}
		if format == 0x25000 {
			if count > len(table)-34 {
				return nil, fmt.Errorf("truncated TrueType post offsets")
			}
			for index, offset := range table[34 : 34+count] {
				if index&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				nameIndex := index + int(int8(offset))
				if nameIndex < 0 || nameIndex >= len(macNames) {
					return nil, fmt.Errorf("invalid TrueType post name offset")
				}
				add(index, macNames[nameIndex])
			}
			break
		}
		if count > (len(table)-34)/2 {
			return nil, fmt.Errorf("truncated TrueType post indices")
		}
		customCount := 0
		for index := range count {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			name := int(binary.BigEndian.Uint16(table[34+index*2:]))
			customCount = max(customCount, name-len(macNames)+1)
		}
		position := 34 + count*2
		if customCount > len(table)-position {
			return nil, fmt.Errorf("truncated TrueType post names")
		}
		custom := make([]string, customCount)
		for index := range custom {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if position >= len(table) {
				return nil, fmt.Errorf("truncated TrueType post name")
			}
			length := int(table[position])
			position++
			if length > len(table)-position {
				return nil, fmt.Errorf("truncated TrueType post name")
			}
			custom[index] = string(table[position : position+length])
			position += length
		}
		for index := range count {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			name := int(binary.BigEndian.Uint16(table[34+index*2:]))
			if name < len(macNames) {
				add(index, macNames[name])
			} else {
				add(index, custom[name-len(macNames)])
			}
		}
	case 0x40000:
		if count > (len(table)-32)/2 {
			return nil, fmt.Errorf("truncated TrueType post character codes")
		}
		for index := range count {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			code := binary.BigEndian.Uint16(table[32+index*2:])
			if code != 0xffff {
				add(index, fmt.Sprintf("a%04X", code))
			}
		}
	default:
		return nil, &UnsupportedError{Feature: fmt.Sprintf("TrueType post format %#x", format)}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// reverseUnicodeRank 计算Unicode码点在多码点共享同一GID时的标准择优等级，常规码点优先于兼容区与私用区
// 入参: r 合法Unicode码点
// 返回: uint8 优先级等级（越小越优先）
func reverseUnicodeRank(r rune) uint8 {
	if r >= 0xE000 && r <= 0xF8FF || r >= 0xF0000 && r <= 0x10FFFF {
		return 2
	}
	if r < 0x20 || r >= 0x7F && r <= 0x9F || r >= 0xF900 && r <= 0xFAFF || r >= 0x2F800 && r <= 0x2FA1F {
		return 1
	}
	return 0
}

// recordReverseUnicode 依据标准Unicode分区优先级将合法码点记录到GID反查表
// 入参: dst 目标GID到码点映射, gid 字形编号, glyphCount 字体总字形数（0表示未限制）, r Unicode码点
func recordReverseUnicode(dst map[uint16]rune, gid uint16, glyphCount uint32, r rune) {
	if gid == 0 || !utf8.ValidRune(r) || glyphCount != 0 && uint32(gid) >= glyphCount {
		return
	}
	if prev, exists := dst[gid]; exists {
		prevRank, curRank := reverseUnicodeRank(prev), reverseUnicodeRank(r)
		if curRank > prevRank || curRank == prevRank && r >= prev {
			return
		}
	}
	dst[gid] = r
}

// populateReverseUnicodeFromCmap 解析单个已校验Unicode cmap子表并反向填充GID到Unicode码点映射
// 入参: ctx 取消上下文, table 已校验cmap子表, glyphCount 字体总字形数, dst 目标映射
// 返回: error 取消错误
func populateReverseUnicodeFromCmap(ctx context.Context, table []byte, glyphCount uint32, dst map[uint16]rune) error {
	u16 := func(n int) uint16 { return binary.BigEndian.Uint16(table[n:]) }
	steps := 0
	switch u16(0) {
	case 0:
		for c := range 256 {
			recordReverseUnicode(dst, uint16(table[6+c]), glyphCount, rune(c))
		}
	case 4:
		count := int(u16(6)) / 2
		endOff := 14
		startOff := endOff + count*2 + 2
		deltaOff := startOff + count*2
		rangeOff := deltaOff + count*2
		for s := range count {
			if s&63 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			endCode := uint32(u16(endOff + s*2))
			startCode := uint32(u16(startOff + s*2))
			if startCode == 0xFFFF && endCode == 0xFFFF {
				continue
			}
			delta := int32(int16(u16(deltaOff + s*2)))
			rOff := int(u16(rangeOff + s*2))
			rAddr := rangeOff + s*2
			for c := startCode; c <= endCode; c++ {
				steps++
				if steps&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				var gid uint16
				if rOff == 0 {
					gid = uint16(int32(c) + delta)
				} else {
					pos := rAddr + rOff + int(c-startCode)*2
					if pos+2 <= len(table) {
						v := u16(pos)
						if v != 0 {
							gid = uint16(int32(v) + delta)
						}
					}
				}
				recordReverseUnicode(dst, gid, glyphCount, rune(c))
			}
		}
	case 6:
		first, count := uint32(u16(6)), uint32(u16(8))
		for i := uint32(0); i < count; i++ {
			steps++
			if steps&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			recordReverseUnicode(dst, u16(10+int(i)*2), glyphCount, rune(first+i))
		}
	case 10:
		first, count := binary.BigEndian.Uint32(table[12:]), binary.BigEndian.Uint32(table[16:])
		for i := uint32(0); i < count; i++ {
			steps++
			if steps&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			recordReverseUnicode(dst, u16(20+int(i)*2), glyphCount, rune(first+i))
		}
	case 12:
		count := binary.BigEndian.Uint32(table[12:])
		for i := uint32(0); i < count; i++ {
			if i&63 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			group := table[16+int(i)*12:]
			start := binary.BigEndian.Uint32(group)
			end := binary.BigEndian.Uint32(group[4:])
			startGID := binary.BigEndian.Uint32(group[8:])
			if start > utf8.MaxRune {
				break
			}
			if end > utf8.MaxRune {
				end = utf8.MaxRune
			}
			for c := start; c <= end; c++ {
				steps++
				if steps&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				gid := startGID + (c - start)
				if gid > 65535 {
					break
				}
				recordReverseUnicode(dst, uint16(gid), glyphCount, rune(c))
			}
		}
	}
	return ctx.Err()
}

// table 从单次扫描的SFNT表目录按标签O(1)返回表数据或标准格式错误
// 入参: tag 四字节表标签
// 返回: []byte 表数据或nil, error 目录、越界或重复表错误
func (d *sfntDirectory) table(tag string) ([]byte, error) {
	if d.err != nil {
		return nil, d.err
	}
	var entry sfntTableEntry
	switch tag {
	case "cmap":
		entry = d.cmap
	case "maxp":
		entry = d.maxp
	case "post":
		entry = d.post
	case "CFF ":
		entry = d.cff
	case "head":
		entry = d.head
	case "hhea":
		entry = d.hhea
	case "hmtx":
		entry = d.hmtx
	default:
		return nil, nil
	}
	if entry.invalid {
		return nil, fmt.Errorf("invalid SFNT %s table", tag)
	}
	if entry.duplicate {
		return nil, fmt.Errorf("duplicate SFNT %s table", tag)
	}
	if !entry.present {
		return nil, nil
	}
	return entry.data, nil
}

// lookup 在有序字形表中二分查找字形名称对应的Unicode文本
// 入参: name 字形名称
// 返回: string Unicode文本, bool 是否命中
func (t glyphNameTable) lookup(name string) (string, bool) {
	lo, hi := 0, len(t.entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if t.entries[mid].name < name {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(t.entries) && t.entries[lo].name == name {
		return t.entries[lo].value, true
	}
	return "", false
}

// ReadFont 读取字体资源及嵌入程序
// 入参: object 字体字典或引用
// 返回: *Font 字体资源, error 错误信息
func (r *Reader) ReadFont(object Object) (*Font, error) {
	return r.ReadFontContext(context.Background(), object)
}

// ReadFontContext 读取字体及映射，解码和度量展开使用本次取消上下文并跨Fork共享已解析字体
// 入参: ctx 取消上下文, object 字体字典或引用
// 返回: *Font 完整字体资源, error 读取或取消错误
func (r *Reader) ReadFontContext(ctx context.Context, object Object) (*Font, error) {
	return r.readFontContext(ctx, object, false)
}

// fontCacheLimits 返回当前缓存策略生效的字体最大缓存条数与总字节预算
// 返回: int 最大条数, int64 最大字节预算
func (r *Reader) fontCacheLimits() (int, int64) {
	if r != nil && r.cachePolicy == CacheStreaming {
		return streamingFontCacheEntries, streamingFontCacheBytes
	}
	return maxFontCacheEntries, maxFontCacheBytes
}

// fontCacheLimits 返回共享缓存生效的字体最大缓存条数与总字节预算
// 返回: int 最大条数, int64 最大字节预算
func (s *readerSharedCache) fontCacheLimits() (int, int64) {
	if s != nil && s.streaming {
		return streamingFontCacheEntries, streamingFontCacheBytes
	}
	return maxFontCacheEntries, maxFontCacheBytes
}

// readFontForRender 面向内部渲染路径读取字体，按需挂起ToUnicode供零指针compactUnicodeMap直解
// 入参: ctx 取消上下文, object 字体字典或引用
// 返回: *Font 字体资源, error 读取或取消错误
func (r *Reader) readFontForRender(ctx context.Context, object Object) (*Font, error) {
	return r.readFontContext(ctx, object, true)
}

// readFontContext 读取字体及映射，按需控制是否延迟解析ToUnicode CMap
// 入参: ctx 取消上下文, object 字体字典或引用, lazyToUnicode 是否延迟解析ToUnicode
// 返回: *Font 字体资源, error 读取或取消错误
func (r *Reader) readFontContext(ctx context.Context, object Object, lazyToUnicode bool) (*Font, error) {
	if r == nil || ctx == nil {
		return nil, fmt.Errorf("invalid font context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	ref, indirect := object.(Reference)
	if !indirect {
		return r.readFontUncached(ctx, object, lazyToUnicode)
	}
	if r.shared == nil {
		if font := r.fonts[ref]; font != nil {
			r.touchLocalFont(ref)
			if !lazyToUnicode && font.toUnicodePending() {
				materialized, err := font.materializeUnicode(ctx, r)
				if err != nil {
					return nil, err
				}
				r.cacheFont(ref, materialized)
				return materialized, nil
			}
			return font, nil
		}
		font, err := r.readFontUncached(ctx, object, lazyToUnicode)
		if err != nil {
			return nil, err
		}
		r.cacheFont(ref, font)
		return font, nil
	}
	key := fontCacheKey{ref: ref, lenient: r.warning != nil}
	r.shared.fontMu.RLock()
	node := r.shared.fonts[key]
	if node != nil {
		if node.refBit.Load() == 0 {
			node.refBit.Store(1)
		}
		cached := node.entry
		r.shared.fontMu.RUnlock()
		if !lazyToUnicode && cached.font.toUnicodePending() {
			materialized, warnMsg, err := cached.font.materializeUnicodeWithWarning(ctx, r)
			if err != nil {
				return nil, err
			}
			warnings := cached.warnings
			if warnMsg != "" {
				warnings = append(slices.Clone(warnings), Diagnostic{Message: warnMsg})
			}
			if r.owner != nil {
				materialized.reader = r.owner
			}
			materialized.hasWarning = key.lenient
			r.storeSharedFont(key, cachedFont{font: materialized, warnings: warnings})
			if r.warning != nil {
				for _, w := range warnings {
					r.warning(w)
				}
			}
			return materialized, nil
		}
		if r.warning != nil {
			for _, w := range cached.warnings {
				r.warning(w)
			}
		}
		return cached.font, nil
	}
	r.shared.fontMu.RUnlock()
	if r.loadingFonts[ref] {
		return r.readFontUncached(ctx, object, lazyToUnicode)
	}
	loaded, err := r.shared.fontFlight.do(ctx, key, func() (cachedFont, error) {
		r.shared.fontMu.RLock()
		if existing := r.shared.fonts[key]; existing != nil {
			if existing.refBit.Load() == 0 {
				existing.refBit.Store(1)
			}
			entry := existing.entry
			r.shared.fontMu.RUnlock()
			return entry, nil
		}
		r.shared.fontMu.RUnlock()
		if r.loadingFonts == nil {
			r.loadingFonts = make(map[Reference]bool)
		}
		r.loadingFonts[ref] = true
		defer delete(r.loadingFonts, ref)
		var warnings []Diagnostic
		origWarning := r.warning
		if origWarning != nil {
			r.warning = func(d Diagnostic) {
				warnings = append(warnings, d)
			}
			defer func() { r.warning = origWarning }()
		}
		font, parseErr := r.readFontUncached(ctx, object, lazyToUnicode)
		if parseErr != nil {
			if origWarning != nil {
				for _, w := range warnings {
					origWarning(w)
				}
			}
			return cachedFont{}, parseErr
		}
		if r.owner != nil {
			font.reader = r.owner
		}
		font.hasWarning = key.lenient
		entry := cachedFont{font: font, warnings: warnings}
		r.storeSharedFont(key, entry)
		return entry, nil
	})
	if err != nil {
		return nil, err
	}
	if !lazyToUnicode && loaded.font.toUnicodePending() {
		materialized, warnMsg, merr := loaded.font.materializeUnicodeWithWarning(ctx, r)
		if merr != nil {
			return nil, merr
		}
		warnings := loaded.warnings
		if warnMsg != "" {
			warnings = append(slices.Clone(warnings), Diagnostic{Message: warnMsg})
		}
		if r.owner != nil {
			materialized.reader = r.owner
		}
		materialized.hasWarning = key.lenient
		r.storeSharedFont(key, cachedFont{font: materialized, warnings: warnings})
		if r.warning != nil {
			for _, w := range warnings {
				r.warning(w)
			}
		}
		return materialized, nil
	}
	if r.warning != nil {
		for _, w := range loaded.warnings {
			r.warning(w)
		}
	}
	return loaded.font, nil
}

// storeSharedFont 按当前缓存策略条目数与总字节上限逐个淘汰旧项并将已解析字体存入共享Clock缓存
// 入参: key 字体缓存键, entry 缓存条目
func (r *Reader) storeSharedFont(key fontCacheKey, entry cachedFont) {
	s := r.shared
	maxEntries, maxBytes := s.fontCacheLimits()
	cost := fontMemoryBytes(entry.font)
	if cost > maxBytes {
		return
	}
	s.fontMu.Lock()
	defer s.fontMu.Unlock()
	if r.isClosed() {
		return
	}
	if s.fonts == nil {
		s.fonts = make(map[fontCacheKey]*sharedFontNode)
	}
	var node *sharedFontNode
	if existing, ok := s.fonts[key]; ok {
		s.fontCacheBytes -= existing.cost
		existing.entry = entry
		existing.cost = cost
		existing.refBit.Store(1)
		s.fontCacheBytes += cost
		node = existing
	} else {
		node = &sharedFontNode{key: key, entry: entry, cost: cost}
		node.refBit.Store(1)
		s.fonts[key] = node
		s.linkSharedFontLocked(node)
		s.fontCacheBytes += cost
	}
	syncLocal := r.isUnsharedRoot()
	for len(s.fonts) > maxEntries || s.fontCacheBytes > maxBytes {
		evictedKey, ok := s.evictOneSharedFontLocked(node)
		if !ok {
			break
		}
		if syncLocal && r.fonts != nil {
			delete(r.fonts, evictedKey.ref)
		}
	}
	if syncLocal {
		if r.fonts == nil {
			r.fonts = make(map[Reference]*Font)
		}
		r.fonts[key.ref] = entry.font
		r.fontCacheBytes = s.fontCacheBytes
	}
}

// readFontUncached 解析字体字典、映射与内嵌字体程序，不读写缓存
// 入参: ctx 取消上下文, object 字体字典或引用, lazyToUnicode 是否延迟解析ToUnicode
// 返回: *Font 解析后的字体资源, error 读取或取消错误
func (r *Reader) readFontUncached(ctx context.Context, object Object, lazyToUnicode bool) (*Font, error) {
	object, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	dict, ok := object.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid font dictionary")
	}
	value, err := r.Resolve(dict["Subtype"])
	if err != nil {
		return nil, err
	}
	subtype, ok := value.(Name)
	if !ok {
		return nil, fmt.Errorf("missing font subtype")
	}
	font := &Font{Dictionary: dict, Subtype: subtype, runtime: &fontRuntimeCache{}, reader: r, cache: r.cache, hasWarning: r.warning != nil}
	value, err = r.Resolve(dict["BaseFont"])
	if err != nil {
		return nil, err
	}
	invalidName := false
	if value != nil {
		name, ok := value.(Name)
		if !ok {
			if r.warning == nil {
				return nil, fmt.Errorf("invalid base font name")
			}
			invalidName = true
		}
		font.Name = string(name)
	}
	var descriptor Object
	var descriptorFlags int64
	boundsDeclared := false
	ignoreEncoding := false
	if subtype == "TrueType" {
		descriptor, err = r.Resolve(dict["FontDescriptor"])
		if err != nil {
			return nil, err
		}
		if descriptor != nil {
			d, ok := descriptor.(Dictionary)
			if !ok {
				return nil, fmt.Errorf("invalid font descriptor")
			}
			descriptorFlags, err = r.fontFlags(d)
			if err != nil {
				return nil, err
			}
			font.symbolic = descriptorFlags&4 != 0
			if font.symbolic {
				for _, key := range []Name{"FontFile2", "FontFile3", "FontFile"} {
					value, err := r.resolveStreamUncached(d[key])
					if err != nil {
						return nil, err
					}
					ignoreEncoding = ignoreEncoding || value != nil
				}
			}
		}
	}
	metrics := dict
	var cidSubtype Name
	invalidGIDMap := false
	noEncoding := false
	if subtype == Name("Type0") {
		font.composite = true
		encoding, err := r.Resolve(dict["Encoding"])
		if err != nil {
			return nil, err
		}
		font.encoding, _ = encoding.(Name)
		font.cidMap, err = r.readCIDCMapContext(ctx, dict["Encoding"])
		if err != nil {
			return nil, err
		}
		font.Vertical = font.cidMap.vertical
		font.Recovered = font.cidMap.recovered
		descendants, err := r.Resolve(dict["DescendantFonts"])
		if err != nil {
			return nil, err
		}
		array, ok := descendants.(Array)
		if !ok || len(array) != 1 {
			return nil, fmt.Errorf("invalid descendant fonts")
		}
		child, err := r.Resolve(array[0])
		if err != nil {
			return nil, err
		}
		metrics, ok = child.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid descendant font")
		}
		value, err := r.Resolve(metrics["Subtype"])
		if err != nil {
			return nil, err
		}
		cidSubtype, _ = value.(Name)
		if cidSubtype != Name("CIDFontType2") && cidSubtype != Name("CIDFontType0") {
			return nil, &UnsupportedError{Feature: "CID font subtype"}
		}
		font.defaultWidth = 1000
		value, err = r.Resolve(metrics["DW"])
		if err != nil {
			return nil, err
		}
		if value != nil {
			font.defaultWidth, err = r.number(value)
			if err != nil {
				return nil, err
			}
		}
		widths, err := r.Resolve(metrics["W"])
		if err != nil {
			return nil, err
		}
		if widths != nil {
			array, ok := widths.(Array)
			if !ok {
				return nil, fmt.Errorf("invalid CID widths")
			}
			var builder cidMetricBuilder[float64]
			for n := 0; n < len(array); {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				value, err := r.Resolve(array[n])
				if err != nil {
					return nil, err
				}
				start, ok := value.(Integer)
				if !ok || start < 0 || start > 65535 || n+1 >= len(array) {
					return nil, fmt.Errorf("invalid CID width range")
				}
				n++
				values, err := r.Resolve(array[n])
				if err != nil {
					return nil, err
				}
				n++
				if widths, ok := values.(Array); ok {
					if int64(len(widths))+int64(start) > 65536 {
						return nil, fmt.Errorf("excessive CID width range")
					}
					for j, value := range widths {
						if j&255 == 0 {
							if err := ctx.Err(); err != nil {
								return nil, err
							}
						}
						width, err := r.number(value)
						if err != nil {
							return nil, err
						}
						builder.add(uint32(start)+uint32(j), uint32(start)+uint32(j), width)
					}
				} else {
					end, ok := values.(Integer)
					if !ok || end < start || end > 65535 || n >= len(array) {
						return nil, fmt.Errorf("invalid CID width range")
					}
					width, err := r.number(array[n])
					if err != nil {
						return nil, err
					}
					n++
					builder.add(uint32(start), uint32(end), width)
				}
			}
			font.cidWidths, err = builder.finish(ctx)
			if err != nil {
				return nil, err
			}
		}
		if font.Vertical {
			if err := r.readVerticalMetricsContext(ctx, font, metrics); err != nil {
				return nil, err
			}
		}
		gidMap, err := r.Resolve(metrics["CIDToGIDMap"])
		if err != nil {
			return nil, err
		}
		_, gidStream := gidMap.(*Stream)
		if gidMap != nil && gidMap != Name("Identity") && !gidStream && r.warning != nil && cidSubtype == "CIDFontType2" {
			invalidGIDMap = true
		} else if gidMap != nil && gidMap != Name("Identity") {
			stream, ok := gidMap.(*Stream)
			if !ok || stream == nil {
				return nil, fmt.Errorf("invalid CIDToGIDMap")
			}
			font.glyphMap, err = r.DecodeStreamContext(ctx, stream)
			if err != nil {
				return nil, err
			}
			if len(font.glyphMap)%2 != 0 {
				return nil, fmt.Errorf("invalid CIDToGIDMap length")
			}
			if font.glyphMap == nil {
				font.glyphMap = []byte{}
			}
		}
	} else if subtype == Name("TrueType") || (subtype == Name("Type1") || subtype == Name("MMType1")) || subtype == Name("Type3") {
		var encoding Object
		if !ignoreEncoding {
			encoding, err = r.Resolve(dict["Encoding"])
			if err != nil {
				return nil, err
			}
		}
		noEncoding = encoding == nil
		if encoding != nil {
			switch value := encoding.(type) {
			case Name:
				font.encoding = value
			case Dictionary:
				base, err := r.Resolve(value["BaseEncoding"])
				if err != nil {
					return nil, err
				}
				if base != nil {
					name, ok := base.(Name)
					if !ok {
						return nil, fmt.Errorf("invalid font base encoding")
					}
					font.encoding = name
				}
				array, err := r.Resolve(value["Differences"])
				if err != nil {
					return nil, err
				}
				entries, ok := array.(Array)
				if array != nil && !ok {
					return nil, fmt.Errorf("invalid font encoding differences")
				}
				font.differences = map[uint32]string{}
				code := 256
				for _, entry := range entries {
					entry, err := r.Resolve(entry)
					if err != nil {
						return nil, err
					}
					switch v := entry.(type) {
					case Integer:
						if v < 0 || v > 255 {
							return nil, fmt.Errorf("invalid font difference code")
						}
						code = int(v)
					case Name:
						if code > 255 {
							return nil, fmt.Errorf("invalid font difference code")
						}
						font.differences[uint32(code)] = string(v)
						code++
					default:
						return nil, fmt.Errorf("invalid font encoding differences")
					}
				}
			default:
				return nil, fmt.Errorf("invalid font encoding")
			}
		}
		widths, err := r.Resolve(dict["Widths"])
		if err != nil {
			return nil, err
		}
		if widths != nil {
			array, ok := widths.(Array)
			if !ok {
				return nil, fmt.Errorf("invalid font widths")
			}
			first, err := r.number(dict["FirstChar"])
			if err != nil {
				return nil, err
			}
			if first < 0 || first > 255 || first != float64(int(first)) {
				return nil, fmt.Errorf("invalid simple font width range")
			}
			if int(first)+len(array) > 256 {
				if r.warning == nil {
					return nil, fmt.Errorf("invalid simple font width range")
				}
				array = array[:256-int(first)]
				font.Recovered = true
				r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q Widths exceeds 256 entries; truncated to 256", font.Name)})
			}
			for n, value := range array {
				width, err := r.number(value)
				if err != nil {
					return nil, err
				}
				font.setSimpleWidth(uint32(first)+uint32(n), width)
			}
		}
		if subtype == Name("Type3") {
			matrix, err := r.Resolve(dict["FontMatrix"])
			if err != nil {
				return nil, err
			}
			values, ok := matrix.(Array)
			if !ok || len(values) != 6 {
				return nil, fmt.Errorf("invalid Type3 font matrix")
			}
			for index, value := range values {
				font.type3Matrix[index], err = r.number(value)
				if err != nil {
					return nil, err
				}
			}
			boxValue, err := r.Resolve(dict["FontBBox"])
			if err != nil {
				if r.warning == nil || isFatalReaderError(err) {
					return nil, err
				}
				font.Recovered = true
				r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid FontBBox ignored: %v", font.Name, err)})
			} else if boxValue != nil {
				box, err := r.rectangle(boxValue)
				if err != nil {
					if r.warning == nil || isFatalReaderError(err) {
						return nil, err
					}
					font.Recovered = true
					r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid FontBBox ignored: %v", font.Name, err)})
				} else {
					font.type3Bounds = &box
				}
			}
			procs, err := r.Resolve(dict["CharProcs"])
			if err != nil {
				return nil, err
			}
			font.type3Procs, ok = procs.(Dictionary)
			if !ok {
				return nil, fmt.Errorf("invalid Type3 character procedures")
			}
			resources, err := r.Resolve(dict["Resources"])
			if err != nil {
				return nil, err
			}
			if resources != nil {
				font.type3Resources, ok = resources.(Dictionary)
				if !ok {
					return nil, fmt.Errorf("invalid Type3 resources")
				}
			}
		}
	} else {
		return nil, &UnsupportedError{Feature: "font subtype " + string(subtype)}
	}
	if subtype != "TrueType" {
		descriptor, err = r.Resolve(metrics["FontDescriptor"])
		if err != nil {
			return nil, err
		}
	}
	if descriptor != nil {
		d, ok := descriptor.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid font descriptor")
		}
		if _, isRef := metrics["FontDescriptor"].(Reference); isRef {
			if normRef, nerr := r.resolveIndirectReference(metrics["FontDescriptor"]); nerr == nil {
				font.descriptorRef = normRef
			}
		}
		if subtype != "TrueType" {
			descriptorFlags, err = r.fontFlags(d)
			if err != nil {
				return nil, err
			}
			font.symbolic = descriptorFlags&4 != 0
		}
		font.Descriptor = r.parseFontDescriptor(d, descriptorFlags)
		boxObject := d["FontBBox"]
		if subtype == "Type3" {
			boxObject = nil
		}
		value, err := r.Resolve(boxObject)
		if err != nil {
			if r.warning == nil || isFatalReaderError(err) {
				return nil, err
			}
			font.Recovered = true
			r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid FontBBox ignored: %v", font.Name, err)})
		}
		if subtype != "Type3" && value != nil {
			array, ok := value.(Array)
			if !ok || len(array) != 4 {
				if r.warning == nil {
					return nil, fmt.Errorf("invalid font bounding box")
				}
				font.Recovered = true
				r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid FontBBox ignored", font.Name)})
			} else {
				var values [4]float64
				var boxErr error
				for i, value := range array {
					values[i], boxErr = r.number(value)
					if boxErr != nil {
						break
					}
				}
				if boxErr != nil {
					if r.warning == nil || isFatalReaderError(boxErr) {
						return nil, fmt.Errorf("font bounding box: %w", boxErr)
					}
					font.Recovered = true
					r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid FontBBox ignored: %v", font.Name, boxErr)})
				} else {
					boundsDeclared = true
					bounds := Rectangle{min(values[0], values[2]), min(values[1], values[3]), max(values[0], values[2]), max(values[1], values[3])}
					if bounds.XMin < bounds.XMax && bounds.YMin < bounds.YMax {
						font.BoundingBox = &bounds
					}
				}
			}
		}
		missingWidth := d["MissingWidth"]
		if font.composite {
			missingWidth = nil
		}
		value, err = r.Resolve(missingWidth)
		if err != nil {
			return nil, err
		}
		if !font.composite && value != nil {
			font.defaultWidthDeclared = true
			font.defaultWidth, err = r.number(value)
			if err != nil {
				return nil, err
			}
		}
		for _, key := range []Name{"FontFile2", "FontFile3", "FontFile"} {
			value, err := r.resolveStreamUncached(d[key])
			if err != nil {
				return nil, err
			}
			if value == nil {
				continue
			}
			stream, ok := value.(*Stream)
			if !ok || stream == nil {
				return nil, fmt.Errorf("invalid font program")
			}
			font.ProgramType = key
			if key == Name("FontFile3") {
				value, err := r.Resolve(stream.Dictionary["Subtype"])
				if err != nil {
					return nil, err
				}
				font.ProgramType, ok = value.(Name)
				if !ok {
					return nil, fmt.Errorf("invalid font program subtype")
				}
			}
			font.Program, err = r.DecodeStreamContext(ctx, stream)
			if err != nil {
				return nil, err
			}
			if pRef, ok := d[key].(Reference); ok {
				font.programRef = pRef
			}
			break
		}
	}
	if dict["ToUnicode"] != nil {
		if lazyToUnicode {
			font.toUnicodeObject = dict["ToUnicode"]
		} else {
			font.Unicode, err = r.readUnicodeCMapContext(ctx, dict["ToUnicode"], nil, nil)
			if err != nil {
				if cause := ctx.Err(); cause != nil {
					return nil, cause
				}
				if r.warning == nil || isFatalReaderError(err) {
					return nil, err
				}
				font.Unicode = nil
				font.Recovered = true
				r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q ToUnicode unavailable: %v; glyph mapping retained", font.Name, err)})
			}
		}
	}
	if len(font.Program) >= 4 && font.Program[0] == 1 && font.Program[1] == 0 && font.Program[2] >= 4 && font.Program[3] >= 1 && font.Program[3] <= 4 {
		font.ProgramType = "Type1C"
		if font.composite {
			font.ProgramType = "CIDFontType0C"
		}
	}
	var sfnt sfntDirectory
	ensureSFNT := func() *sfntDirectory {
		if !sfnt.ready {
			sfnt = scanSFNTDirectoryContext(ctx, font.Program)
		}
		return &sfnt
	}
	if len(font.Program) >= 12 && (string(font.Program[:4]) == "OTTO" || string(font.Program[:4]) == "\x00\x01\x00\x00" || string(font.Program[:4]) == "true") {
		actual := Name("FontFile2")
		if string(font.Program[:4]) == "OTTO" {
			actual = "OpenType"
		}
		mismatch := font.ProgramType != actual && !(actual == "FontFile2" && font.ProgramType == "OpenType") || font.composite && cidSubtype == "CIDFontType0" && actual == "FontFile2"
		if mismatch {
			if r.warning == nil {
				return nil, fmt.Errorf("font program container differs from declared subtype")
			}
			if _, err := ensureSFNT().table("maxp"); err != nil {
				return nil, err
			}
			font.ProgramType, font.Recovered = actual, true
			if font.composite && actual == "FontFile2" {
				cidSubtype = "CIDFontType2"
			}
			r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q program container recovered as %s; original glyph IDs retained", font.Name, actual)})
		}
	}
	if invalidName {
		if len(font.Program) == 0 || subtype == "Type3" {
			return nil, fmt.Errorf("invalid base font name without embedded glyph program")
		}
		font.Recovered = true
		r.warning(Diagnostic{Message: "invalid PDF base font name; embedded glyph program retained"})
	}
	if (subtype == Name("Type1") || subtype == Name("MMType1")) && font.ProgramType == "FontFile" && font.encoding == "" {
		builtIn, err := type1BuiltInEncoding(ctx, font.Program)
		if err != nil {
			return nil, err
		}
		for code, name := range font.differences {
			builtIn[code] = name
		}
		font.differences = builtIn
	}
	if (subtype == "Type1" || subtype == "MMType1") && font.ProgramType == "FontFile" {
		font.programMetrics = &fontProgramMetrics{program: font.Program, type1: true}
	}
	var cffProgram []byte
	if font.ProgramType == "Type1C" || font.ProgramType == "CIDFontType0C" {
		cffProgram = font.Program
	} else if font.ProgramType == "OpenType" && len(font.Program) >= 4 && string(font.Program[:4]) == "OTTO" {
		cffProgram, err = ensureSFNT().table("CFF ")
		if err != nil {
			return nil, err
		}
		if len(cffProgram) == 0 {
			return nil, &UnsupportedError{Feature: "OpenType font without CFF table"}
		}
	}
	trueTypeContainer := font.Subtype == Name("TrueType") || font.ProgramType == Name("FontFile2") || font.ProgramType == Name("OpenType") && len(font.Program) >= 12 && (string(font.Program[:4]) == "\x00\x01\x00\x00" || string(font.Program[:4]) == "true")
	if !font.composite && font.Subtype != Name("Type3") && len(font.Program) > 0 && cffProgram == nil && trueTypeContainer {
		if font.Subtype == Name("TrueType") {
			font.symbolic = font.symbolic || noEncoding
		}
		cmapWarning := r.warning
		if cmapWarning != nil {
			cmapWarning = func(d Diagnostic) {
				font.Recovered = true
				font.cmapRecovered = true
				r.warning(d)
			}
		}
		dir := ensureSFNT()
		cmapTable, cmapErr := dir.table("cmap")
		if cmapErr != nil {
			err = cmapErr
		} else {
			font.simpleCmap, font.cmapEncoding, err = fontCmapFromTableContext(ctx, cmapTable, font.symbolic, cmapWarning)
		}
		if errors.Is(err, errFontCmapUnavailable) && !font.symbolic {
			glyphs, readErr := fontPostGlyphsFromTablesContext(ctx, dir)
			if readErr != nil {
				return nil, readErr
			}
			if len(glyphs) != 0 {
				font.post = &fontPostMapping{program: font.Program, glyphs: glyphs, ready: true}
				err = nil
			} else if noEncoding {
				symCmap, symEnc, symErr := fontCmapFromTableContext(ctx, cmapTable, true, cmapWarning)
				if symErr == nil {
					font.symbolic = true
					font.simpleCmap, font.cmapEncoding, err = symCmap, symEnc, nil
				} else if cause := ctx.Err(); cause != nil {
					return nil, cause
				}
			}
		}
		if err != nil {
			return nil, err
		}
		if !font.symbolic && font.post == nil {
			font.post = &fontPostMapping{program: font.Program}
		}
	}
	if cffProgram != nil {
		if !font.composite && font.encoding != "" && font.encoding != "WinAnsiEncoding" && font.encoding != "MacRomanEncoding" && font.encoding != "MacExpertEncoding" && font.encoding != "StandardEncoding" {
			return nil, &UnsupportedError{Feature: "external CFF encoding"}
		}
		font.cffGlyphs, font.cffNames, err = cffFontMappingWithGlyphMap(ctx, cffProgram, font.composite, font.encoding, font.differences, font.ProgramType, font.glyphMap)
		if err != nil {
			return nil, err
		}
		if !font.composite && font.widthCount == 0 && !font.defaultWidthDeclared {
			font.programMetrics = &fontProgramMetrics{program: cffProgram}
		}
	}
	if (font.composite && cidSubtype == "CIDFontType2" || font.simpleCmap != nil || font.post != nil) && len(font.Program) != 0 && cffProgram == nil {
		maxp, err := ensureSFNT().table("maxp")
		if err != nil {
			return nil, err
		}
		if maxp != nil {
			if len(maxp) < 6 {
				return nil, fmt.Errorf("truncated TrueType maximum profile")
			}
			font.glyphCount = uint32(binary.BigEndian.Uint16(maxp[4:6]))
			if font.glyphCount == 0 {
				return nil, fmt.Errorf("invalid TrueType glyph count")
			}
		}
	}
	if !font.composite && len(font.Program) != 0 && cffProgram == nil && font.ProgramType != "FontFile" && (font.simpleCmap != nil || font.post != nil) && font.widthCount == 0 && !font.defaultWidthDeclared && r.warning != nil {
		metrics, err := readTTFFontMetricsFromTables(ctx, ensureSFNT())
		if cause := ctx.Err(); cause != nil {
			return nil, cause
		}
		if err == nil {
			font.ttfMetrics = metrics
			font.Recovered = true
			r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q missing Widths; using embedded TrueType hmtx metrics", font.Name)})
		}
	}
	if font.composite && len(font.Program) != 0 && cidSubtype == Name("CIDFontType0") && font.cffGlyphs == nil {
		return nil, &UnsupportedError{Feature: "CID CFF glyph mapping without CFF program"}
	}
	font.cidType2 = font.composite && cidSubtype == Name("CIDFontType2")
	if invalidGIDMap {
		font.Recovered = true
		r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid non-stream CIDToGIDMap; default Identity mapping retained", font.Name)})
	}
	collectionMismatch := false
	if font.composite && metrics["CIDSystemInfo"] != nil {
		hasEmbeddedCID := len(font.Program) != 0 && (font.cffGlyphs != nil || font.glyphCount != 0)
		value, err := r.Resolve(metrics["CIDSystemInfo"])
		if err != nil {
			if r.warning == nil || !hasEmbeddedCID || isFatalReaderError(err) {
				return nil, err
			}
			font.Recovered = true
			r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid CIDSystemInfo ignored: %v; embedded CID glyph mapping retained", font.Name, err)})
		}
		if value != nil {
			info, ok := value.(Dictionary)
			if !ok {
				if r.warning == nil || !hasEmbeddedCID {
					return nil, fmt.Errorf("invalid CID system information")
				}
				font.Recovered = true
				r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid CIDSystemInfo ignored; embedded CID glyph mapping retained", font.Name)})
			} else {
				registry, regErr := r.Resolve(info["Registry"])
				if regErr != nil && (r.warning == nil || !hasEmbeddedCID || isFatalReaderError(regErr)) {
					return nil, regErr
				}
				ordering, ordErr := r.Resolve(info["Ordering"])
				if ordErr != nil && (r.warning == nil || !hasEmbeddedCID || isFatalReaderError(ordErr)) {
					return nil, ordErr
				}
				if regErr != nil || ordErr != nil {
					font.Recovered = true
					r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid CIDSystemInfo ignored; embedded CID glyph mapping retained", font.Name)})
				} else {
					reg, regOK := registry.(String)
					ord, ordOK := ordering.(String)
					if !regOK || !ordOK {
						if r.warning == nil || !hasEmbeddedCID {
							return nil, fmt.Errorf("invalid CID character collection")
						}
						font.Recovered = true
						r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid CID character collection ignored; embedded CID glyph mapping retained", font.Name)})
					} else {
						mismatch := font.cidMap.ordering != "" && font.cidMap.ordering != "Identity" && (font.cidMap.ordering != string(ord) || font.cidMap.registry != string(reg))
						if mismatch {
							collectionMismatch = true
							if r.warning == nil || !hasEmbeddedCID {
								return nil, fmt.Errorf("CMap and font character collections differ")
							}
							font.Recovered = true
							r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q CMap and font character collections differ; embedded CID glyph mapping retained without collection Unicode inference", font.Name)})
						}
						if !mismatch && string(reg) == "Adobe" {
							index, err := cmapResourceIndex()
							if err != nil {
								return nil, err
							}
							name := Name("Adobe-" + string(ord) + "-UCS2")
							if _, exists := index[name]; exists {
								font.cidUnicodeCompact, err = loadCompactUnicodeCMapContext(ctx, name)
								if err != nil {
									return nil, err
								}
								font.cidUnicodeName = name
							}
						}
					}
				}
			}
		} else if err == nil {
			if r.warning == nil || !hasEmbeddedCID {
				return nil, fmt.Errorf("invalid CID system information")
			}
			font.Recovered = true
			r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q invalid CIDSystemInfo ignored; embedded CID glyph mapping retained", font.Name)})
		}
	}
	if font.composite && font.cidUnicodeCompact == nil && !collectionMismatch && font.cidMap != nil && font.cidMap.registry == "Adobe" && font.cidMap.ordering != "" && font.cidMap.ordering != "Identity" {
		index, err := cmapResourceIndex()
		if err != nil {
			return nil, err
		}
		name := Name("Adobe-" + font.cidMap.ordering + "-UCS2")
		if _, exists := index[name]; exists {
			font.cidUnicodeCompact, err = loadCompactUnicodeCMapContext(ctx, name)
			if err != nil {
				return nil, err
			}
			font.cidUnicodeName = name
		}
	}
	if !font.composite && len(font.Program) == 0 && font.widthCount == 0 && !font.defaultWidthDeclared && r.warning != nil {
		if name := coreFontAlias(font.Name); name != "" {
			font.coreName, font.Recovered = name, true
			r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q missing widths recovered from existing Base14 %s metrics; source font name retained", font.Name, name)})
		}
		isCore := false
		if font.Subtype == "Type1" || font.coreName != "" {
			name := font.Name
			if font.coreName != "" {
				name = font.coreName
			}
			metrics, err := loadCoreFontMetrics(name)
			if err != nil {
				return nil, err
			}
			isCore = metrics != nil
		}
		if !isCore {
			font.MissingWidths = true
			font.Recovered = true
			r.warning(Diagnostic{Message: fmt.Sprintf("PDF font %q missing Widths without embedded program; standard MissingWidth=0 used", font.Name)})
		}
	}
	if (font.Subtype == "Type1" || font.coreName != "") && len(font.Program) == 0 && !boundsDeclared {
		name := font.Name
		if font.coreName != "" {
			name = font.coreName
		}
		metrics, err := loadCoreFontMetrics(name)
		if err != nil {
			return nil, err
		}
		if metrics != nil && metrics.bounds != nil {
			bounds := *metrics.bounds
			font.FallbackBoundingBox = &bounds
		}
	}
	if font.Subtype == Name("Type3") && len(font.type3Procs) != 0 {
		state := make(map[Name]uint8)
		var checked map[Name]bool
		for code := 0; code < 256; code++ {
			name := Name(font.simpleGlyphName(uint32(code), nil))
			if name == "" || name == ".notdef" || checked[name] {
				continue
			}
			if checked == nil {
				checked = make(map[Name]bool)
			}
			checked[name] = true
			proc := font.type3Procs[name]
			if proc == nil {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			resolved, err := r.Resolve(proc)
			if err != nil {
				if isFatalReaderError(err) {
					return nil, err
				}
				state[name] = 2
				continue
			}
			if resolved == nil {
				continue
			}
			if stream, ok := resolved.(*Stream); ok && stream != nil {
				state[name] = 1
			} else {
				state[name] = 2
			}
		}
		if len(state) != 0 {
			font.type3ProcState = state
		}
	}
	font.predefinedUnicode = classifyPredefinedUnicode(font.encoding)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return font, nil
}

// touchLocalFont 将本地字体LRU节点移动至表头
// 入参: ref 字体间接引用
func (r *Reader) touchLocalFont(ref Reference) {
	node := r.fontNodes[ref]
	if node == nil || node == r.fontLRUHead {
		return
	}
	if node.prev != nil {
		node.prev.next = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		r.fontLRUTail = node.prev
	}
	node.prev = nil
	node.next = r.fontLRUHead
	if r.fontLRUHead != nil {
		r.fontLRUHead.prev = node
	} else {
		r.fontLRUTail = node
	}
	r.fontLRUHead = node
}

// cacheFont 在当前缓存策略条目数与总字节上限内按LRU逐个淘汰并缓存已解析字体
// 入参: ref 字体间接引用, font 已解析字体
func (r *Reader) cacheFont(ref Reference, font *Font) {
	maxEntries, maxBytes := r.fontCacheLimits()
	cost := fontMemoryBytes(font)
	if cost > maxBytes {
		return
	}
	if r.fonts == nil {
		r.fonts = make(map[Reference]*Font)
		r.fontNodes = make(map[Reference]*localFontNode)
	}
	if node, ok := r.fontNodes[ref]; ok {
		r.fontCacheBytes -= node.cost
		node.cost = cost
		r.fonts[ref] = font
		r.fontCacheBytes += cost
		r.touchLocalFont(ref)
	} else {
		node = &localFontNode{ref: ref, cost: cost, next: r.fontLRUHead}
		if r.fontLRUHead != nil {
			r.fontLRUHead.prev = node
		} else {
			r.fontLRUTail = node
		}
		r.fontLRUHead = node
		r.fontNodes[ref] = node
		r.fonts[ref] = font
		r.fontCacheBytes += cost
	}
	for (len(r.fonts) > maxEntries || r.fontCacheBytes > maxBytes) && r.fontLRUTail != nil && r.fontLRUTail.ref != ref {
		victim := r.fontLRUTail
		r.fontLRUTail = victim.prev
		if r.fontLRUTail != nil {
			r.fontLRUTail.next = nil
		} else {
			r.fontLRUHead = nil
		}
		victim.prev = nil
		victim.next = nil
		delete(r.fontNodes, victim.ref)
		delete(r.fonts, victim.ref)
		r.fontCacheBytes -= victim.cost
	}
}

// fontFlags 读取字体描述符的整数标志，支持间接对象
// 入参: descriptor 字体描述符
// 返回: int64 标志值, error 引用或类型错误
func (r *Reader) fontFlags(descriptor Dictionary) (int64, error) {
	value, err := r.Resolve(descriptor["Flags"])
	if err != nil || value == nil {
		return 0, err
	}
	flags, ok := value.(Integer)
	if !ok {
		return 0, fmt.Errorf("Flags is not an integer")
	}
	return int64(flags), nil
}

// parseFontDescriptor 解析PDF字体描述符中的字体族、字重、斜体角与垂直度量并拆解标志位
// 入参: descriptor 字体描述符字典, flags 已解析的Flags位掩码
// 返回: *FontDescriptor 字体描述符快照
func (r *Reader) parseFontDescriptor(descriptor Dictionary, flags int64) *FontDescriptor {
	fd := &FontDescriptor{
		Flags:      flags,
		FixedPitch: flags&1 != 0,
		Serif:      flags&2 != 0,
		Symbolic:   flags&4 != 0,
		Italic:     flags&64 != 0,
		ForceBold:  flags&(1<<18) != 0,
	}
	if v, err := r.Resolve(descriptor["FontFamily"]); err == nil && v != nil {
		switch s := v.(type) {
		case String:
			if decoded, derr := DecodeTextString(s); derr == nil {
				fd.FontFamily = decoded
			} else {
				fd.FontFamily = string(s)
			}
		case Name:
			fd.FontFamily = string(s)
		}
	}
	if v, err := r.Resolve(descriptor["FontName"]); err == nil && v != nil {
		switch s := v.(type) {
		case Name:
			fd.FontName = string(s)
		case String:
			if decoded, derr := DecodeTextString(s); derr == nil {
				fd.FontName = decoded
			} else {
				fd.FontName = string(s)
			}
		}
	}
	readOptNum := func(key Name) float64 {
		if descriptor[key] == nil {
			return 0
		}
		n, err := r.number(descriptor[key])
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return 0
		}
		return n
	}
	fd.FontWeight = readOptNum("FontWeight")
	fd.ItalicAngle = readOptNum("ItalicAngle")
	fd.Ascent = readOptNum("Ascent")
	fd.Descent = readOptNum("Descent")
	fd.CapHeight = readOptNum("CapHeight")
	fd.XHeight = readOptNum("XHeight")
	fd.StemV = readOptNum("StemV")
	return fd
}

// DescriptorRef 返回字体描述符的规范化间接对象引用，未声明或为直接字典时返回零值
// 返回: Reference 描述符对象引用
func (f *Font) DescriptorRef() Reference {
	if f == nil {
		return Reference{}
	}
	return f.descriptorRef
}

// ProgramRef 返回内嵌字体程序流的间接对象引用，未内嵌或为直接流时返回零值
// 返回: Reference 字体程序流引用
func (f *Font) ProgramRef() Reference {
	if f == nil {
		return Reference{}
	}
	return f.programRef
}

// getType3Cache 无锁按需初始化并返回Type3字形内容流缓存
// 返回: *type3CharProcCache 字形内容流缓存
func (f *Font) getType3Cache() *type3CharProcCache {
	if f.runtime == nil {
		return &type3CharProcCache{}
	}
	if c := f.runtime.type3Stream.Load(); c != nil {
		return c
	}
	created := &type3CharProcCache{}
	if f.runtime.type3Stream.CompareAndSwap(nil, created) {
		return created
	}
	return f.runtime.type3Stream.Load()
}

// decodeType3CharProc 按字形名称并发安全缓存解压后的Type3 CharProc流及d0/d1分类标记
// 入参: ctx 取消上下文, r 阅读器, glyphName 字形名称, stream CharProc流对象
// 返回: []byte 解压后的只读内容流, uint8 d0/d1分类标记, error 解码错误
func (f *Font) decodeType3CharProc(ctx context.Context, r *Reader, glyphName Name, stream *Stream) ([]byte, uint8, error) {
	if f == nil || stream == nil {
		return nil, 0, fmt.Errorf("missing Type3 character procedure")
	}
	cache := f.getType3Cache()
	cache.mu.RLock()
	if entry, ok := cache.entries[glyphName]; ok && entry.stream == stream {
		cache.mu.RUnlock()
		return entry.data, entry.kind, nil
	}
	cache.mu.RUnlock()
	data, err := r.DecodeStreamContext(ctx, stream)
	if err != nil {
		return nil, 0, err
	}
	kind := classifyType3CharProc(data)
	size := int64(len(data)) + 128
	if size <= maxType3CharProcCacheBytes {
		cache.mu.Lock()
		if cache.entries == nil {
			cache.entries = make(map[Name]type3CharProcEntry, 32)
		}
		var prevSize int64
		if prev, exists := cache.entries[glyphName]; exists {
			prevSize = int64(len(prev.data)) + 128
		}
		if cache.bytes-prevSize+size <= maxType3CharProcCacheBytes {
			cache.entries[glyphName] = type3CharProcEntry{stream: stream, data: data, kind: kind}
			cache.bytes = cache.bytes - prevSize + size
		}
		cache.mu.Unlock()
	}
	return data, kind, nil
}

// simpleWidth 从定长256项数组零哈希查找简单字体字宽
// 入参: code 字符码
// 返回: float64 字符宽度, bool 是否声明
func (f *Font) simpleWidth(code uint32) (float64, bool) {
	if code < 256 && f.widthMask[code>>6]&(1<<(code&63)) != 0 {
		return f.widths[code], true
	}
	return 0, false
}

// setSimpleWidth 在定长256项数组中记录简单字体字宽并置位掩码
// 入参: code 字符码, width 字符宽度
func (f *Font) setSimpleWidth(code uint32, width float64) {
	if code >= 256 {
		return
	}
	bit := uint64(1) << (code & 63)
	if f.widthMask[code>>6]&bit == 0 {
		f.widthMask[code>>6] |= bit
		f.widthCount++
	}
	f.widths[code] = width
}

// programFingerprint 按需计算并缓存内嵌字体程序字节的SHA-256内容指纹
// 返回: [32]byte 内容指纹
func (f *Font) programFingerprint() [32]byte {
	if f.runtime == nil {
		return sha256.Sum256(f.Program)
	}
	f.runtime.programHashOnce.Do(func() {
		f.runtime.programHash = sha256.Sum256(f.Program)
	})
	return f.runtime.programHash
}

// toUnicodePending 判断字体是否持有尚未解析的延迟ToUnicode对象
// 返回: bool 是否待解析
func (f *Font) toUnicodePending() bool {
	return f != nil && f.toUnicodeObject != nil && f.Unicode == nil
}

// loadLazyUnicodeFast 线程安全地按需将内嵌1至2字节ToUnicode CMap直接编译入零指针compactUnicodeMap，复杂CMap自动回退UnicodeMap
// 入参: ctx 取消上下文, r 可选阅读器
// 返回: *fontDecodeFastTable 零指针快速查找表, UnicodeMap 仅在非1至2字节或需要完整映射时非空, string 可选诊断警告, error 解析错误
func (f *Font) loadLazyUnicodeFast(ctx context.Context, r *Reader) (*fontDecodeFastTable, UnicodeMap, string, error) {
	if f == nil {
		return nil, nil, "", nil
	}
	if f.Unicode != nil {
		return f.decodeFastTable(f.Unicode), f.Unicode, "", nil
	}
	if f.toUnicodeObject == nil {
		return nil, nil, "", nil
	}
	if f.runtime == nil {
		uni, warn, err := f.loadLazyUnicode(ctx, r)
		if err != nil {
			return nil, nil, warn, err
		}
		return f.buildDecodeFastTable(uni), uni, warn, nil
	}
	if f.runtime.unicodeLoaded.Load() {
		ft := f.runtime.decode.Load()
		if ft != nil && !ft.uOther {
			return ft, nil, f.runtime.unicodeWarn, f.runtime.unicodeErr
		}
		var uni UnicodeMap
		if p := f.runtime.unicodeMap.Load(); p != nil {
			uni = *p
		}
		if ft == nil && uni != nil {
			ft = f.decodeFastTable(uni)
		}
		return ft, uni, f.runtime.unicodeWarn, f.runtime.unicodeErr
	}
	f.runtime.unicodeMu.Lock()
	defer f.runtime.unicodeMu.Unlock()
	if f.runtime.unicodeLoaded.Load() {
		ft := f.runtime.decode.Load()
		if ft != nil && !ft.uOther {
			return ft, nil, f.runtime.unicodeWarn, f.runtime.unicodeErr
		}
		var uni UnicodeMap
		if p := f.runtime.unicodeMap.Load(); p != nil {
			uni = *p
		}
		if ft == nil && uni != nil {
			ft = f.decodeFastTable(uni)
		}
		return ft, uni, f.runtime.unicodeWarn, f.runtime.unicodeErr
	}
	reader := r
	if reader == nil {
		reader = f.reader
	}
	if reader == nil {
		f.runtime.unicodeLoaded.Store(true)
		return nil, nil, "", nil
	}
	if r == nil && reader.isShared() {
		var opts ForkOptions
		if f.hasWarning {
			opts.Warning = func(Diagnostic) {}
		}
		tmp := reader.Fork(opts)
		defer tmp.Close()
		reader = tmp
	}
	var c1, c2 *compactUnicodeMap
	var uni UnicodeMap
	var err error
	fastOK := false
	resolved, resErr := reader.Resolve(f.toUnicodeObject)
	if resErr != nil {
		err = resErr
	} else if stream, isStream := resolved.(*Stream); isStream && stream != nil {
		useRaw := stream.Dictionary["UseCMap"]
		var base Object
		if useRaw != nil {
			base, err = reader.Resolve(useRaw)
		}
		if err == nil && base == nil {
			pooled, data, derr := reader.decodeStreamPooled(ctx, stream)
			if derr != nil {
				err = derr
			} else {
				c1, c2, fastOK, err = parseCompactToUnicodeFast(ctx, data)
				releaseStreamBuffer(pooled)
			}
		}
	}
	if err == nil && !fastOK {
		uni, err = reader.readUnicodeCMapContext(ctx, f.toUnicodeObject, nil, nil)
	}
	if err != nil {
		if cause := ctx.Err(); cause != nil {
			return nil, nil, "", cause
		}
		if (reader.warning == nil && !f.hasWarning) || isFatalReaderError(err) {
			return nil, nil, "", err
		}
		f.runtime.unicodeMap.Store(nil)
		f.runtime.compactU1 = nil
		f.runtime.compactU2 = nil
		f.runtime.unicodeWarn = fmt.Sprintf("PDF font %q ToUnicode unavailable: %v; glyph mapping retained", f.Name, err)
		f.runtime.unicodeErr = nil
		f.runtime.unicodeLoaded.Store(true)
		return nil, nil, f.runtime.unicodeWarn, nil
	}
	var ft *fontDecodeFastTable
	if fastOK {
		f.runtime.compactU1 = c1
		f.runtime.compactU2 = c2
		if c1 != nil || c2 != nil {
			ft = &fontDecodeFastTable{c1: c1, c2: c2}
			f.runtime.decode.Store(ft)
		}
	} else {
		if uni != nil {
			m := uni
			f.runtime.unicodeMap.Store(&m)
		} else {
			f.runtime.unicodeMap.Store(nil)
		}
		if len(uni) > 0 {
			ft = f.buildDecodeFastTable(uni)
			f.runtime.decode.Store(ft)
		}
	}
	f.runtime.unicodeErr = nil
	f.runtime.unicodeWarn = ""
	f.runtime.unicodeLoaded.Store(true)
	if ft != nil && !ft.uOther {
		return ft, nil, "", nil
	}
	return ft, uni, "", nil
}

// loadLazyUnicode 线程安全地按需解析延迟挂起的ToUnicode CMap，必要时从零指针紧凑表展开为UnicodeMap
// 入参: ctx 取消上下文, r 可选阅读器
// 返回: UnicodeMap 映射表, string 可选诊断警告, error 解析错误
func (f *Font) loadLazyUnicode(ctx context.Context, r *Reader) (UnicodeMap, string, error) {
	if f == nil || f.toUnicodeObject == nil {
		return f.Unicode, "", nil
	}
	if f.Unicode != nil {
		return f.Unicode, "", nil
	}
	if f.runtime == nil {
		reader := r
		if reader == nil {
			reader = f.reader
		}
		if reader == nil {
			return nil, "", nil
		}
		if r == nil && reader.isShared() {
			var opts ForkOptions
			if f.hasWarning {
				opts.Warning = func(Diagnostic) {}
			}
			tmp := reader.Fork(opts)
			defer tmp.Close()
			reader = tmp
		}
		uni, err := reader.readUnicodeCMapContext(ctx, f.toUnicodeObject, nil, nil)
		return uni, "", err
	}
	_, uni, warn, err := f.loadLazyUnicodeFast(ctx, r)
	if err != nil || warn != "" || uni != nil {
		return uni, warn, err
	}
	if p := f.runtime.unicodeMap.Load(); p != nil {
		return *p, f.runtime.unicodeWarn, f.runtime.unicodeErr
	}
	f.runtime.unicodeMu.Lock()
	defer f.runtime.unicodeMu.Unlock()
	if p := f.runtime.unicodeMap.Load(); p != nil {
		return *p, f.runtime.unicodeWarn, f.runtime.unicodeErr
	}
	if f.runtime.compactU1 != nil || f.runtime.compactU2 != nil {
		expanded := expandCompactToUnicodeMap(f.runtime.compactU1, f.runtime.compactU2)
		f.runtime.unicodeMap.Store(&expanded)
		return expanded, f.runtime.unicodeWarn, f.runtime.unicodeErr
	}
	return nil, f.runtime.unicodeWarn, f.runtime.unicodeErr
}

// materializeUnicodeWithWarning 按需加载延迟ToUnicode并返回不可变字体浅拷贝及诊断消息
// 入参: ctx 取消上下文, r 阅读器
// 返回: *Font 加载后的字体拷贝, string 诊断消息, error 解析错误
func (f *Font) materializeUnicodeWithWarning(ctx context.Context, r *Reader) (*Font, string, error) {
	uni, warnMsg, err := f.loadLazyUnicode(ctx, r)
	if err != nil {
		return nil, "", err
	}
	cloned := *f
	cloned.Unicode = uni
	cloned.toUnicodeObject = nil
	if warnMsg != "" {
		cloned.Recovered = true
	}
	return &cloned, warnMsg, nil
}

// materializeUnicode 按需加载延迟ToUnicode并在存在警告回调时发出诊断
// 入参: ctx 取消上下文, r 阅读器
// 返回: *Font 加载后的字体拷贝, error 解析错误
func (f *Font) materializeUnicode(ctx context.Context, r *Reader) (*Font, error) {
	cloned, warnMsg, err := f.materializeUnicodeWithWarning(ctx, r)
	if err != nil {
		return nil, err
	}
	if warnMsg != "" && r != nil && r.warning != nil {
		r.warning(Diagnostic{Message: warnMsg})
	}
	return cloned, nil
}

// effectiveUnicodeMap 返回当前字体可用的UnicodeMap（必要时惰性解析延迟ToUnicode）
// 入参: ctx 取消上下文, r 可选阅读器
// 返回: UnicodeMap 映射表, error 解析或取消错误
func (f *Font) effectiveUnicodeMap(ctx context.Context, r *Reader) (UnicodeMap, error) {
	if f.Unicode != nil {
		return f.Unicode, nil
	}
	if f.toUnicodeObject == nil {
		return nil, nil
	}
	uni, _, err := f.loadLazyUnicode(ctx, r)
	return uni, err
}

// Decode 解码文字串，未知Unicode映射不会以猜测文本替代
// 入参: data 原始文字字节
// 返回: []Glyph 字符信息, error 错误信息
func (f *Font) Decode(data []byte) ([]Glyph, error) {
	return f.DecodeContext(context.Background(), data)
}

// buildDecodeFastTable 将UnicodeMap中的1至2字节条目编译入零指针compactUnicodeMap，彻底消除第二份含指针大map
// 入参: unicodeMap 源Unicode映射表
// 返回: *fontDecodeFastTable 零指针快速查找表
func (f *Font) buildDecodeFastTable(unicodeMap UnicodeMap) *fontDecodeFastTable {
	c1, c2, uOther := compactPairFromUnicodeMap(unicodeMap)
	return &fontDecodeFastTable{c1: c1, c2: c2, uOther: uOther}
}

// decodeFastTable 获取或惰性构建字体的零指针Unicode查找表
// 入参: unicodeMap 源Unicode映射表
// 返回: *fontDecodeFastTable 快速查找表
func (f *Font) decodeFastTable(unicodeMap UnicodeMap) *fontDecodeFastTable {
	if f.runtime == nil {
		return nil
	}
	if t := f.runtime.decode.Load(); t != nil {
		return t
	}
	t := f.buildDecodeFastTable(unicodeMap)
	if f.runtime.decode.CompareAndSwap(nil, t) {
		return t
	}
	return f.runtime.decode.Load()
}

// lookupUnicodeFast 无分配查找原始字符码与CID对应的Unicode字符串，优先查询零指针compactUnicodeMap
// 入参: ft 快速查找表, unicodeMap 源Unicode映射表（可为nil）, raw 原始字符码字节, cid 映射后的CID
// 返回: string Unicode文本, bool 是否命中
func (f *Font) lookupUnicodeFast(ft *fontDecodeFastTable, unicodeMap UnicodeMap, raw []byte, cid uint32) (string, bool) {
	if ft != nil {
		switch len(raw) {
		case 1:
			if ft.c1 != nil {
				if text, ok := ft.c1.lookup(uint16(raw[0])); ok {
					return text, true
				}
			}
		case 2:
			if ft.c2 != nil {
				if text, ok := ft.c2.lookup(uint16(raw[0])<<8 | uint16(raw[1])); ok {
					return text, true
				}
			}
		default:
			if ft.uOther && unicodeMap != nil {
				if text, ok := unicodeMap[string(raw)]; ok {
					return text, true
				}
			}
		}
		if f.cidUnicodeCompact != nil {
			return f.cidUnicodeCompact.lookup(uint16(cid))
		}
		return "", false
	}
	var text string
	var ok bool
	if unicodeMap != nil {
		text, ok = unicodeMap[string(raw)]
	}
	if !ok && f.cidUnicodeCompact != nil {
		text, ok = f.cidUnicodeCompact.lookup(uint16(cid))
	}
	return text, ok
}

// DecodeContext 解码文字串并检查取消，不返回不完整的字形列表
// 入参: ctx 取消上下文, data 原始文字字节
// 返回: []Glyph 字符信息, error 解码或取消错误
func (f *Font) DecodeContext(ctx context.Context, data []byte) ([]Glyph, error) {
	return f.DecodeInto(ctx, data, nil)
}

// DecodeInto 解码文字串并追加到目标Glyph切片，复用调用方缓冲并零分配查表
// 入参: ctx 取消上下文, data 原始文字字节, dst 可选目标Glyph切片
// 返回: []Glyph 追加后的字符信息切片, error 解码或取消错误
func (f *Font) DecodeInto(ctx context.Context, data []byte, dst []Glyph) ([]Glyph, error) {
	return f.decodeIntoInternal(ctx, nil, data, dst, true)
}

// decodeIntoRender 面向渲染路径解码文字串，内嵌字体免解析ToUnicode与文本反查
// 入参: ctx 取消上下文, r 可选阅读器, data 原始文字字节, dst 可选目标Glyph切片
// 返回: []Glyph 追加后的字符信息切片, error 解码或取消错误
func (f *Font) decodeIntoRender(ctx context.Context, r *Reader, data []byte, dst []Glyph) ([]Glyph, error) {
	return f.decodeIntoInternal(ctx, r, data, dst, false)
}

// simpleDecodeTable 惰性构建并原子缓存非复合简单字体的256槽扁平解码表，取消时中止且不写入残缺表
// 入参: ctx 取消上下文, core 标准字体度量, ft 零指针快速Unicode表, unicodeMap 回退Unicode映射, skipText 是否跳过文本填充
// 返回: *simpleFontDecodeTable 只读扁平解码表, error 取消错误
func (f *Font) simpleDecodeTable(ctx context.Context, core *coreFontMetrics, ft *fontDecodeFastTable, unicodeMap UnicodeMap, skipText bool) (*simpleFontDecodeTable, error) {
	slot := &f.runtime.simpleText
	if skipText {
		slot = &f.runtime.simpleRender
	}
	if cached := slot.Load(); cached != nil {
		return cached, nil
	}
	tbl := new(simpleFontDecodeTable)
	type3Scale := 0.0
	isType3 := f.Subtype == Name("Type3")
	if isType3 {
		if f.type3Matrix[1] != 0 {
			type3Scale = math.Hypot(f.type3Matrix[0], f.type3Matrix[1]) * 1000
		} else {
			type3Scale = f.type3Matrix[0] * 1000
		}
	}
	isType1 := f.Subtype == Name("Type1") || f.Subtype == Name("MMType1")
	var rawBuf [1]byte
	for code := uint32(0); code < 256; code++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rawBuf[0] = byte(code)
		var text string
		var ok bool
		explicitUnicode := false
		if !skipText {
			text, ok = f.lookupUnicodeFast(ft, unicodeMap, rawBuf[:], code)
			explicitUnicode = ok
		}
		name := ""
		if !(f.simpleCmap != nil && f.symbolic) {
			name = f.simpleGlyphName(code, core)
		}
		if !skipText && !ok && name != "" && name != ".notdef" {
			if f.Name == "ZapfDingbats" {
				text, ok = glyphNameUnicodeDingbat(name)
			} else {
				text, ok = glyphNameUnicode(name)
			}
		}
		if core != nil && name != "" {
			if _, exists := core.widths[name]; !exists {
				name = ".notdef"
			}
		}
		if name == ".notdef" {
			ok = true
		}
		if !ok && f.cffGlyphs != nil {
			ok = true
		}
		if !ok && isType1 && len(f.Program) != 0 {
			ok = true
		}
		if !ok && (f.simpleCmap != nil || f.post != nil) {
			ok = true
		}
		if !ok {
			if skipText {
				continue
			}
			if isType3 {
				text = ""
			} else {
				continue
			}
		}
		var glyphID uint16
		if f.ttfMetrics != nil {
			id, err := f.resolvedSimpleGlyphContext(ctx, code, name)
			if err != nil {
				if cause := ctx.Err(); cause != nil {
					return nil, cause
				}
				continue
			}
			glyphID = id
		}
		width, widthOK := f.simpleWidth(code)
		if !widthOK {
			width = f.defaultWidth
			if f.ttfMetrics != nil {
				width, widthOK = f.ttfMetrics.glyphWidth(glyphID), true
			}
			if f.widthCount == 0 && core != nil {
				if standardWidth, found := core.widths[name]; found {
					width = standardWidth
					widthOK = true
				}
			}
		}
		if isType3 {
			width *= type3Scale
		}
		if !widthOK && width == 0 && f.widthCount == 0 && !f.defaultWidthDeclared && !f.MissingWidths && (core == nil || name != ".notdef") {
			continue
		}
		glyph := Glyph{Code: code, Text: text, Width: width, WordSpace: code == 32}
		if f.Vertical {
			var vOK bool
			glyph.Vertical, vOK = f.verticals.get(code)
			if !vOK {
				glyph.Vertical = VerticalMetrics{Advance: f.defaultVertical[1], Origin: Point{width / 2, f.defaultVertical[0]}}
			}
		}
		if isType1 || isType3 {
			glyph.Name = name
		}
		if f.ttfMetrics != nil {
			glyph.ID, glyph.HasID = glyphID, true
		} else if f.simpleCmap != nil || f.post != nil {
			id, err := f.resolvedSimpleGlyphContext(ctx, code, name)
			if err != nil {
				if cause := ctx.Err(); cause != nil {
					return nil, cause
				}
				continue
			}
			glyph.ID, glyph.HasID = id, true
		}
		if f.cffGlyphs != nil {
			glyph.ID, glyph.HasID = f.cffGlyphs[code], true
			if mapped, found := f.cffNames[code]; found {
				glyph.Name = mapped
			} else {
				glyph.Name = name
			}
		}
		if !skipText && !explicitUnicode && glyph.Text == "" && name != ".notdef" {
			if glyph.HasID && glyph.ID != 0 && len(f.Program) >= 12 {
				continue
			}
			if glyph.Name != "" && glyph.Name != ".notdef" {
				if f.Name == "ZapfDingbats" {
					if revText, revOK := glyphNameUnicodeDingbat(glyph.Name); revOK {
						glyph.Text = revText
					}
				} else if revText, revOK := glyphNameUnicode(glyph.Name); revOK {
					glyph.Text = revText
				}
			}
		}
		tbl.glyphs[code] = glyph
		tbl.ready[code] = true
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if slot.CompareAndSwap(nil, tbl) {
		return tbl, nil
	}
	return slot.Load(), nil
}

// decodeIntoInternal 执行文字串解码并按needText控制是否解析和填充Unicode文本
// 入参: ctx 取消上下文, r 可选阅读器, data 原始文字字节, dst 可选目标Glyph切片, needText 是否需要Unicode文本
// 返回: []Glyph 追加后的字符信息切片, error 解码或取消错误
func (f *Font) decodeIntoInternal(ctx context.Context, r *Reader, data []byte, dst []Glyph, needText bool) ([]Glyph, error) {
	if f == nil || ctx == nil {
		return dst, fmt.Errorf("invalid font context")
	}
	if err := ctx.Err(); err != nil {
		return dst, err
	}
	if len(data) == 0 {
		return dst, nil
	}
	var type1Metrics *type1FontMetrics
	var cffMetrics *cffFontMetrics
	if f.programMetrics != nil && f.widthCount == 0 && !f.defaultWidthDeclared {
		var err error
		type1Metrics, cffMetrics, err = f.programMetrics.load(ctx)
		if err != nil {
			return dst, err
		}
	}
	var core *coreFontMetrics
	if (f.Subtype == "Type1" || f.coreName != "") && len(f.Program) == 0 {
		name := f.Name
		if f.coreName != "" {
			name = f.coreName
		}
		var err error
		core, err = loadCoreFontMetrics(name)
		if err != nil {
			return dst, err
		}
	}
	step := 1
	if f.composite {
		step = 2
	}
	if f.cidMap == nil && len(data)%step != 0 {
		return dst, fmt.Errorf("incomplete font character code")
	}
	skipText := !needText && len(f.Program) > 0
	var unicodeMap UnicodeMap
	var ft *fontDecodeFastTable
	if !skipText {
		var warnMsg string
		var err error
		ft, unicodeMap, warnMsg, err = f.loadLazyUnicodeFast(ctx, r)
		if err != nil {
			return nil, err
		}
		if warnMsg != "" && r != nil && r.warning != nil {
			r.warning(Diagnostic{Message: warnMsg})
		}
	}
	need := len(dst) + len(data)/step
	if cap(dst) < need {
		grown := make([]Glyph, len(dst), need)
		copy(grown, dst)
		dst = grown
	}
	glyphs := dst
	startPos := 0
	if !f.composite && f.cidMap == nil && f.runtime != nil && type1Metrics == nil && cffMetrics == nil {
		st, err := f.simpleDecodeTable(ctx, core, ft, unicodeMap, skipText)
		if err != nil {
			return nil, err
		}
		for i, b := range data {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if !st.ready[b] {
				startPos = i
				goto slowLoop
			}
			glyphs = append(glyphs, st.glyphs[b])
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return glyphs, nil
	}
slowLoop:
	identity2 := f.cidMap != nil && f.cidMap.identity2
	for n := startPos; n < len(data); n += step {
		if len(glyphs)&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		valid := true
		var raw []byte
		var code, cid uint32
		if identity2 {
			if n+2 <= len(data) {
				step = 2
				raw = data[n : n+2]
				code = uint32(raw[0])<<8 | uint32(raw[1])
				cid = code
			} else {
				step = 1
				valid = false
				raw = data[n : n+1]
				code = uint32(raw[0])
				cid = 0
			}
		} else {
			if f.cidMap != nil {
				var err error
				step, valid, err = f.cidMap.nextWithSteps(ctx, data[n:])
				if err != nil {
					return nil, err
				}
			}
			raw = data[n : n+step]
			code = uint32(codeNumber(raw))
			cid = code
			if f.cidMap != nil {
				cid16, err := f.cidMap.lookupValidated(raw, valid)
				if err != nil {
					return nil, err
				}
				cid = uint32(cid16)
			}
		}
		if f.composite && len(f.Program) != 0 && !f.hasCIDGlyph(cid) {
			if f.cidMap != nil && !identity2 {
				cid = uint32(f.cidMap.undefined(raw))
			} else {
				cid = 0
			}
			if !f.hasCIDGlyph(cid) {
				cid = 0
			}
		}
		var text string
		var ok bool
		explicitUnicode := false
		if !skipText {
			if identity2 && step == 2 && ft != nil {
				if ft.c2 != nil {
					text, ok = ft.c2.lookup(uint16(code))
				}
				if !ok && f.cidUnicodeCompact != nil {
					text, ok = f.cidUnicodeCompact.lookup(uint16(cid))
				}
			} else {
				text, ok = f.lookupUnicodeFast(ft, unicodeMap, raw, cid)
			}
			explicitUnicode = ok
		}
		name := ""
		if !f.composite && !(f.simpleCmap != nil && f.symbolic) {
			name = f.simpleGlyphName(code, core)
		}
		if type1Metrics != nil {
			if _, exists := type1Metrics.glyphs[name]; !exists {
				name = ".notdef"
			}
		}
		if !skipText {
			if !ok && valid && f.cidMap != nil {
				text, ok = decodePredefinedUnicode(f.predefinedUnicode, f.encoding, raw)
			}
			if !ok && !f.composite {
				if name != "" && name != ".notdef" {
					if f.Name == "ZapfDingbats" {
						text, ok = glyphNameUnicodeDingbat(name)
					} else {
						text, ok = glyphNameUnicode(name)
					}
				}
			}
		}
		if core != nil && name != "" {
			if _, exists := core.widths[name]; !exists {
				name = ".notdef"
			}
		}
		if name == ".notdef" && !f.composite {
			ok = true
		}
		if !ok && f.cffGlyphs != nil {
			ok = true
		}
		if !ok && (f.Subtype == "Type1" || f.Subtype == "MMType1") && len(f.Program) != 0 {
			ok = true
		}
		if !ok && (f.simpleCmap != nil || f.post != nil) {
			ok = true
		}
		if !ok && f.composite && len(f.Program) != 0 && f.cffGlyphs == nil {
			ok = true
		}
		if !ok && f.composite && f.cidType2 && (f.hasWarning || f.reader != nil && !f.reader.isShared() && f.reader.warning != nil) {
			ok = true
		}
		if !ok && skipText {
			var err error
			ft, unicodeMap, _, err = f.loadLazyUnicodeFast(ctx, r)
			if err != nil {
				return nil, err
			}
			text, ok = f.lookupUnicodeFast(ft, unicodeMap, raw, cid)
			explicitUnicode = ok
			if !ok && valid && f.cidMap != nil {
				text, ok = decodePredefinedUnicode(f.predefinedUnicode, f.encoding, raw)
			}
			if !ok && !f.composite && name != "" && name != ".notdef" {
				if f.Name == "ZapfDingbats" {
					text, ok = glyphNameUnicodeDingbat(name)
				} else {
					text, ok = glyphNameUnicode(name)
				}
			}
		}
		if !ok {
			if f.composite {
				return nil, &UnsupportedError{Feature: "CID without Unicode mapping"}
			}
			if f.Subtype == Name("Type3") {
				text = ""
			} else {
				return nil, &UnsupportedError{Feature: "unmapped simple font character"}
			}
		}
		var glyphID uint16
		if f.ttfMetrics != nil {
			var err error
			glyphID, err = f.resolvedSimpleGlyphContext(ctx, code, name)
			if err != nil {
				return nil, err
			}
		}
		var width float64
		if f.composite {
			width, ok = f.cidWidths.get(cid)
		} else {
			width, ok = f.simpleWidth(cid)
		}
		if !ok {
			width = f.defaultWidth
			if type1Metrics != nil {
				embeddedWidth, err := type1Metrics.glyphWidth(ctx, name)
				if err != nil {
					return nil, err
				}
				width, ok = embeddedWidth, true
			}
			if cffMetrics != nil {
				embeddedWidth, err := cffMetrics.glyphWidth(ctx, f.cffGlyphs[cid])
				if err != nil {
					return nil, err
				}
				width, ok = embeddedWidth, true
			}
			if f.ttfMetrics != nil {
				width, ok = f.ttfMetrics.glyphWidth(glyphID), true
			}
			if f.widthCount == 0 && core != nil {
				if standardWidth, found := core.widths[name]; found {
					width = standardWidth
					ok = true
				}
			}
		}
		if f.Subtype == Name("Type3") {
			if f.type3Matrix[1] != 0 {
				width *= math.Hypot(f.type3Matrix[0], f.type3Matrix[1]) * 1000
			} else {
				width *= f.type3Matrix[0] * 1000
			}
		}
		if !ok && width == 0 && f.widthCount == 0 && !f.composite && !f.defaultWidthDeclared && !f.MissingWidths && (core == nil || name != ".notdef") {
			if len(f.Program) != 0 {
				return nil, &UnsupportedError{Feature: "embedded font metrics"}
			}
			return nil, &UnsupportedError{Feature: "unembedded standard font metrics"}
		}
		glyph := Glyph{Code: code, Text: text, Width: width, WordSpace: step == 1 && code == 32}
		if f.Vertical {
			var vOK bool
			glyph.Vertical, vOK = f.verticals.get(cid)
			if !vOK {
				glyph.Vertical = VerticalMetrics{Advance: f.defaultVertical[1], Origin: Point{width / 2, f.defaultVertical[0]}}
			}
		}
		if f.composite {
			glyph.CID = uint16(cid)
		}
		if f.Subtype == Name("Type1") || f.Subtype == Name("MMType1") {
			glyph.Name = name
		}
		if f.Subtype == Name("Type3") {
			glyph.Name = name
		}
		if f.ttfMetrics != nil {
			glyph.ID, glyph.HasID = glyphID, true
		} else if f.simpleCmap != nil || f.post != nil {
			id, err := f.resolvedSimpleGlyphContext(ctx, code, name)
			if err != nil {
				return nil, err
			}
			glyph.ID, glyph.HasID = id, true
		}
		if f.composite && len(f.Program) != 0 {
			glyph.HasID = true
			glyph.ID = uint16(cid)
			if f.glyphMap != nil {
				if int(cid)*2+1 >= len(f.glyphMap) {
					glyph.ID = 0
				} else {
					glyph.ID = uint16(f.glyphMap[cid*2])<<8 | uint16(f.glyphMap[cid*2+1])
				}
			}
			if !f.hasCIDGlyph(cid) {
				glyph.ID = 0
			}
		}
		if f.cffGlyphs != nil {
			glyph.ID, glyph.HasID = f.cffGlyphs[cid], true
			if mapped, ok := f.cffNames[cid]; ok {
				glyph.Name = mapped
			} else if !f.composite {
				glyph.Name = name
			}
		}
		if !skipText && !explicitUnicode && glyph.Text == "" && (f.composite || name != ".notdef") {
			if glyph.HasID && glyph.ID != 0 && len(f.Program) >= 12 {
				revText, revOK, revErr := f.lookupReverseUnicodeContext(ctx, glyph.ID)
				if revErr != nil {
					return nil, revErr
				}
				if revOK {
					glyph.Text = revText
				}
			}
			if glyph.Text == "" && glyph.Name != "" && glyph.Name != ".notdef" {
				if f.Name == "ZapfDingbats" {
					if revText, revOK := glyphNameUnicodeDingbat(glyph.Name); revOK {
						glyph.Text = revText
					}
				} else if revText, revOK := glyphNameUnicode(glyph.Name); revOK {
					glyph.Text = revText
				}
			}
		}
		glyphs = append(glyphs, glyph)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return glyphs, nil
}

// simpleGlyphName 解析非符号简单字体字符码对应的字形名称，未知外部编码返回空字符串
// 入参: code 字符码, core 标准14字体度量，可为空
// 返回: string 字形名称
func (f *Font) simpleGlyphName(code uint32, core *coreFontMetrics) string {
	name, mapped := f.differences[code]
	if f.cffNames != nil {
		name, mapped = f.cffNames[code]
	}
	if !mapped && f.encoding == "" && (f.cffNames != nil || f.Subtype == "Type3") {
		return ".notdef"
	}
	if mapped {
		return name
	}
	encoding := pdfStandardNames[:]
	if core != nil && f.encoding == "" {
		encoding = core.names[:]
	}
	switch f.encoding {
	case Name("WinAnsiEncoding"):
		encoding = pdfWinAnsiNames[:]
	case Name("MacRomanEncoding"):
		encoding = pdfMacRomanNames[:]
	case Name("MacExpertEncoding"):
		encoding = pdfMacExpertNames[:]
	case "", Name("StandardEncoding"):
	default:
		encoding = nil
	}
	if int(code) < len(encoding) {
		name = encoding[code]
	}
	if encoding != nil && name == "" {
		return ".notdef"
	}
	return name
}

// resolvedSimpleGlyphContext 查找并校验简单TrueType字体的字形编号，越界编号归一为.notdef
// 入参: ctx 取消上下文, code 字符码, name 字形名称
// 返回: uint16 有效字形编号, error 映射、恢复校验或取消错误
func (f *Font) resolvedSimpleGlyphContext(ctx context.Context, code uint32, name string) (uint16, error) {
	id, err := f.simpleGlyphContext(ctx, code, name)
	if err != nil {
		return 0, err
	}
	if f.cmapRecovered {
		undefined := !f.symbolic && (name == "" || name == ".notdef")
		blank := !f.symbolic && (name == "space" || name == "nonbreakingspace")
		if id == 0 && !undefined && !blank || f.glyphCount != 0 && uint32(id) >= f.glyphCount {
			return 0, fmt.Errorf("font %q %w for character code %#x (%q)", f.Name, errRecoveredCmapGlyphUnavailable, code, name)
		}
	}
	if f.glyphCount != 0 && uint32(id) >= f.glyphCount {
		return 0, nil
	}
	return id, nil
}

// CIDGlyphID 按CIDFont字形映射表解析字符标识对应的字形编号，不依赖内嵌字体程序
// 入参: cid 复合字体字符标识
// 返回: uint16 字形编号, bool 字体是否提供确定CID到GID映射
func (f *Font) CIDGlyphID(cid uint16) (uint16, bool) {
	if f == nil || !f.composite {
		return 0, false
	}
	if f.cffGlyphs != nil {
		gid, ok := f.cffGlyphs[uint32(cid)]
		return gid, ok
	}
	if !f.cidType2 {
		return 0, false
	}
	if f.glyphMap != nil {
		if int(cid)*2+1 >= len(f.glyphMap) {
			return 0, true
		}
		return binary.BigEndian.Uint16(f.glyphMap[int(cid)*2:]), true
	}
	return cid, true
}

// hasCIDGlyph 检查内嵌字体是否提供指定CID的有效字形
// 入参: cid 字符标识
// 返回: bool 是否提供字形
func (f *Font) hasCIDGlyph(cid uint32) bool {
	if f.cffGlyphs != nil {
		_, ok := f.cffGlyphs[cid]
		return ok
	}
	if f.glyphMap != nil {
		if int(cid)*2+1 >= len(f.glyphMap) {
			return false
		}
		id := uint32(binary.BigEndian.Uint16(f.glyphMap[cid*2:]))
		return id != 0 && (f.glyphCount == 0 || id < f.glyphCount)
	}
	return f.glyphCount == 0 || cid < f.glyphCount
}

// simpleGlyphContext 按字符表或字形名称选择字形，名称解析响应本次取消
// 入参: ctx 取消上下文, code 原始字符码, name 编码名称
// 返回: uint16 字形编号, error 映射或取消错误
func (f *Font) simpleGlyphContext(ctx context.Context, code uint32, name string) (uint16, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if f.symbolic {
		id, err := cmapGlyph(f.simpleCmap, code)
		if err != nil || f.cmapEncoding != "Symbol" {
			return id, err
		}
		for _, base := range [...]uint32{0xF000, 0xF100, 0xF200} {
			candidate, err := cmapGlyph(f.simpleCmap, base+code)
			if err != nil {
				return 0, err
			}
			if candidate != 0 {
				if id != 0 && id != candidate {
					return 0, fmt.Errorf("ambiguous symbol cmap")
				}
				id = candidate
			}
		}
		return id, nil
	}
	if name == "" || name == ".notdef" {
		return 0, nil
	}
	if f.simpleCmap == nil {
		return f.post.lookupContext(ctx, name)
	}
	var codepoint uint32
	mapped := false
	if f.cmapEncoding == "MacRomanEncoding" {
		for index, glyphName := range pdfMacRomanNames {
			if index == 219 {
				glyphName = "Euro"
			}
			if glyphName == name {
				codepoint, mapped = uint32(index), true
				break
			}
		}
	} else {
		text, found := glyphNameUnicode(name)
		character, size := utf8.DecodeRuneInString(text)
		if found && size == len(text) && size != 0 {
			codepoint, mapped = uint32(character), true
		}
	}
	if mapped {
		id, err := cmapUnicodeGlyph(f.simpleCmap, codepoint)
		if err != nil || id != 0 {
			return id, err
		}
	}
	return f.post.lookupContext(ctx, name)
}

// lookupReverseUnicodeContext 按ISO 32000-1第9.10.2节从内嵌TrueType/OpenType字体cmap与post表惰性反查GID对应的Unicode文本
// 入参: ctx 取消上下文, gid 非零字形编号
// 返回: string Unicode文本, bool 是否命中, error 取消错误
func (f *Font) lookupReverseUnicodeContext(ctx context.Context, gid uint16) (string, bool, error) {
	if gid == 0 || len(f.Program) < 12 {
		return "", false, nil
	}
	var table *fontReverseUnicodeTable
	if f.runtime != nil {
		table = f.runtime.reverseUnicode.Load()
	}
	if table == nil {
		var err error
		table, err = f.buildReverseUnicodeTableContext(ctx)
		if err != nil {
			return "", false, err
		}
		if f.runtime != nil {
			if !f.runtime.reverseUnicode.CompareAndSwap(nil, table) {
				table = f.runtime.reverseUnicode.Load()
			}
		}
	}
	if r, ok := table.gidToRune[gid]; ok {
		return string(r), true, nil
	}
	if text, ok := table.gidToText[gid]; ok {
		return text, true, nil
	}
	return "", false, nil
}

// buildReverseUnicodeTableContext 从内嵌SFNT字体的Unicode cmap子表与post字形名表构建GID到Unicode反查表
// 入参: ctx 取消上下文
// 返回: *fontReverseUnicodeTable 只读反查表, error 取消错误
func (f *Font) buildReverseUnicodeTableContext(ctx context.Context) (*fontReverseUnicodeTable, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res := &fontReverseUnicodeTable{}
	if len(f.Program) < 12 {
		return res, nil
	}
	tag := string(f.Program[:4])
	if tag != "\x00\x01\x00\x00" && tag != "true" && tag != "OTTO" {
		return res, nil
	}
	gidToRune := map[uint16]rune{}
	dir := scanSFNTDirectoryContext(ctx, f.Program)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	cmap, err := dir.table("cmap")
	if err != nil {
		cmap = nil
	}
	if len(cmap) >= 4 {
		entries := int(binary.BigEndian.Uint16(cmap[2:]))
		if entries <= (len(cmap)-4)/8 {
			type uniSub struct {
				priority int
				offset   uint32
			}
			var subs []uniSub
			for n := range entries {
				if n&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				rec := cmap[4+n*8:]
				platform, encoding := binary.BigEndian.Uint16(rec), binary.BigEndian.Uint16(rec[2:])
				offset := binary.BigEndian.Uint32(rec[4:])
				priority := -1
				if platform == 3 && encoding == 10 {
					priority = 4
				} else if platform == 0 && encoding == 4 {
					priority = 3
				} else if platform == 3 && encoding == 1 {
					priority = 2
				} else if platform == 0 && encoding != 5 {
					priority = 1
				}
				if priority > 0 && uint64(offset) >= uint64(4+entries*8) {
					subs = append(subs, uniSub{priority: priority, offset: offset})
				}
			}
			sort.SliceStable(subs, func(i, j int) bool { return subs[i].priority > subs[j].priority })
			seen := map[uint32]bool{}
			for _, sub := range subs {
				if seen[sub.offset] {
					continue
				}
				seen[sub.offset] = true
				table, terr := fontCmapSubtableContext(ctx, cmap, uint64(sub.offset))
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if terr != nil {
					continue
				}
				if err := populateReverseUnicodeFromCmap(ctx, table, f.glyphCount, gidToRune); err != nil {
					return nil, err
				}
				if len(gidToRune) > 0 {
					break
				}
			}
		}
	}
	var postGlyphs map[string]uint16
	if f.post != nil {
		f.post.mu.RLock()
		if f.post.ready && f.post.err == nil {
			postGlyphs = f.post.glyphs
		}
		f.post.mu.RUnlock()
	}
	if postGlyphs == nil {
		parsed, perr := fontPostGlyphsFromTablesContext(ctx, &dir)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if perr == nil {
			postGlyphs = parsed
		}
	}
	var gidToText map[uint16]string
	if len(postGlyphs) > 0 {
		dingbat := f.Name == "ZapfDingbats"
		n := 0
		for name, gid := range postGlyphs {
			n++
			if n&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if gid == 0 || f.glyphCount != 0 && uint32(gid) >= f.glyphCount {
				continue
			}
			if _, exists := gidToRune[gid]; exists {
				continue
			}
			text, ok := glyphNameUnicodeLookup(name, dingbat)
			if !ok || text == "" {
				continue
			}
			if r, size := utf8.DecodeRuneInString(text); size == len(text) && r != utf8.RuneError {
				recordReverseUnicode(gidToRune, gid, f.glyphCount, r)
				continue
			}
			if gidToText == nil {
				gidToText = map[uint16]string{}
			}
			if prev, exists := gidToText[gid]; !exists || text < prev {
				gidToText[gid] = text
			}
		}
	}
	if len(gidToRune) > 0 {
		res.gidToRune = gidToRune
	}
	if len(gidToText) > 0 {
		res.gidToText = gidToText
	}
	return res, nil
}

// linkSharedFontLocked 将共享字体缓存节点插入Clock循环链表，调用方须持有fontMu写锁
// 入参: node 待插入节点
func (s *readerSharedCache) linkSharedFontLocked(node *sharedFontNode) {
	if s.fontHand == nil {
		node.prev = node
		node.next = node
		s.fontHand = node
		return
	}
	prev := s.fontHand.prev
	node.prev = prev
	node.next = s.fontHand
	prev.next = node
	s.fontHand.prev = node
}

// unlinkSharedFontLocked 将共享字体缓存节点从Clock循环链表摘除，调用方须持有fontMu写锁
// 入参: node 待摘除节点
func (s *readerSharedCache) unlinkSharedFontLocked(node *sharedFontNode) {
	if node.next == node {
		s.fontHand = nil
	} else {
		node.prev.next = node.next
		node.next.prev = node.prev
		if s.fontHand == node {
			s.fontHand = node.next
		}
	}
	node.prev = nil
	node.next = nil
}

// evictOneSharedFontLocked 按Clock算法逐个淘汰共享字体缓存中一个旧条目，调用方须持有fontMu写锁
// 入参: skip 保留不淘汰的新插入节点
// 返回: fontCacheKey 被淘汰键, bool 是否成功淘汰
func (s *readerSharedCache) evictOneSharedFontLocked(skip *sharedFontNode) (fontCacheKey, bool) {
	if s.fontHand == nil {
		return fontCacheKey{}, false
	}
	maxSteps := len(s.fonts)*2 + 2
	for range maxSteps {
		cur := s.fontHand
		if cur == nil {
			return fontCacheKey{}, false
		}
		if cur == skip {
			if cur.next == cur {
				return fontCacheKey{}, false
			}
			s.fontHand = cur.next
			continue
		}
		if cur.refBit.Load() != 0 {
			cur.refBit.Store(0)
			s.fontHand = cur.next
			continue
		}
		s.unlinkSharedFontLocked(cur)
		delete(s.fonts, cur.key)
		s.fontCacheBytes -= cur.cost
		return cur.key, true
	}
	return fontCacheKey{}, false
}

// lookupContext 查询字形名称，取消的解析不进入共用缓存
// 入参: ctx 取消上下文, name 字形名称
// 返回: uint16 字形编号, error 名称表或取消错误
func (p *fontPostMapping) lookupContext(ctx context.Context, name string) (uint16, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if p == nil {
		return 0, nil
	}
	p.mu.RLock()
	if p.ready {
		glyph, err := p.glyphs[name], p.err
		p.mu.RUnlock()
		if cancelled := ctx.Err(); cancelled != nil {
			return 0, cancelled
		}
		return glyph, err
	}
	p.mu.RUnlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !p.ready {
		glyphs, err := fontPostGlyphsContext(ctx, p.program)
		if cancelled := ctx.Err(); cancelled != nil {
			return 0, cancelled
		}
		p.glyphs, p.err, p.ready = glyphs, err, true
	}
	return p.glyphs[name], p.err
}
