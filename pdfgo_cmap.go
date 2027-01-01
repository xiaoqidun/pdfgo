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
	"cmp"
	"context"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

// maxCMapEntries 限制展开为字符映射表时的最大总条目数，防止大范围区间展开耗尽内存
const maxCMapEntries uint64 = 262144

// maxCMapTargetBytes 限制单个Unicode映射目标编码的最大字节数
const maxCMapTargetBytes = 4096

// maxCMapTotalBytes 限制Unicode映射表累计展开与保存的最大总字节数
const maxCMapTotalBytes uint64 = 8 << 20

// maxCMapStreamDepth 限制CMap流级UseCMap的最大继承深度
const maxCMapStreamDepth = 64

// maxCMapCodespaceRanges 限制单条CID CMap继承链去重后的最大编码范围条数
const maxCMapCodespaceRanges = 4096

// maxCIDReverseSteps 限制CID到字符码反查允许检验的最大候选步数，防止重复覆盖区间耗尽CPU
const maxCIDReverseSteps = 1 << 20

// maxSpaceSecondBucketEntries 限制编码范围二级分桶索引允许分配的最大槽位总数
const maxSpaceSecondBucketEntries = 65536

// maxPredefinedCMapCache 限制全局预定义CMap与反向索引缓存的最大驻留条目数
const maxPredefinedCMapCache = 16

// errInvalidUnicodeSurrogate 表示Unicode映射中的代理项配对无效
var errInvalidUnicodeSurrogate = errors.New("invalid Unicode surrogate")

// errNotCMapString 标识当前词法对象不是十六进制或字面量字符串
var errNotCMapString = errors.New("not a CMap string")

// cmapResources 保存Adobe官方原始映射，按上游目录区分编码和Unicode资源
// https://github.com/adobe-type-tools/cmap-resources
// https://github.com/adobe-type-tools/mapping-resources-pdf
//
//go:embed assets/cmap/cmap-resources assets/cmap/mapping-resources-pdf
var cmapResources embed.FS

// cmapResourceIndex 延迟索引资源名称，不在启动时解析全部映射
var cmapResourceIndex = sync.OnceValues(func() (map[Name]string, error) {
	index := map[Name]string{}
	err := fs.WalkDir(cmapResources, "assets/cmap", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !strings.Contains(name, "/CMap/") && !strings.Contains(name, "/pdf2unicode/") && !strings.Contains(name, "/pdf2other/") {
			return nil
		}
		key := Name(path.Base(name))
		if _, exists := index[key]; exists {
			return fmt.Errorf("duplicate CMap resource %s", key)
		}
		index[key] = name
		return nil
	})
	return index, err
})

// predefinedCIDMaps 有界LRU复用只读编码映射，竖排资源共享横排基础映射
var predefinedCIDMaps = newBoundedCache[Name, *cidCMap](maxPredefinedCMapCache)

// predefinedUnicodeMaps 有界LRU复用只读Unicode映射
var predefinedUnicodeMaps = newBoundedCache[Name, UnicodeMap](maxPredefinedCMapCache)

// predefinedCompactUnicodeMaps 有界LRU复用紧凑区间表示的只读预定义Unicode映射
var predefinedCompactUnicodeMaps = newBoundedCache[Name, *compactUnicodeMap](maxPredefinedCMapCache)

// predefinedUnicodeReverse 有界LRU复用预定义Adobe-*-UCS2的只读反向Unicode到CID映射表
var predefinedUnicodeReverse = newBoundedCache[Name, *unicodeCIDReverse](maxPredefinedCMapCache)

// UnicodeMap 保存字符码到Unicode文本的映射，不将字符码等同于字形编号
type UnicodeMap map[string]string

// CIDMap 保存字符码到CID的映射
type CIDMap map[string]uint16

// cidCodeRange 保存逐字节判定的字符码范围
type cidCodeRange struct {
	first [4]byte
	last  [4]byte
	size  uint8
}

// cidNotdefRange 保存未定义字符到单个替代CID的映射
type cidNotdefRange struct {
	first uint64
	last  uint64
	cid   uint16
	order int
}

// cidCMapBudget 跟踪单条CID CMap继承链的累计条目预算
type cidCMapBudget struct {
	spaces       uint64
	uniqueSpaces map[cidCodeRange]struct{}
	notdef       uint64
	ranges       uint64
}

// cidMappedRange 保留连续CID区间及定义顺序，避免展开大量逐字符映射
type cidMappedRange struct {
	first   uint64
	last    uint64
	cid     uint16
	order   int
	invalid bool
}

// cidSecondBucket 保存大首字节桶按次字节划分的有序范围索引
type cidSecondBucket struct {
	bySecond [256][]uint16
}

// cidCMap 保存编码范围、字形选择和只读继承关系
type cidCMap struct {
	ranges          []cidMappedRange
	spaces          []cidCodeRange
	spaceByFirst    [256][]uint16
	spaceMinByFirst [256]uint8
	spaceSingle     [256]uint16
	spaceSecondMask *[256][4]uint64
	spaceSecond     map[byte]*cidSecondBucket
	minSpace        uint8
	notdef          []cidNotdefRange
	notdefFlat      bool
	registry        string
	ordering        string
	vertical        bool
	modeSet         bool
	use             Name
	base            *cidCMap
	recovered       bool
	shared          bool
}

// unicodeCIDReverse 保存只读Unicode到CID的反向索引，按字符与多字符序列分组并升序排列
type unicodeCIDReverse struct {
	single map[rune][]uint16
	multi  map[string][]uint16
}

// boundedCacheNode 保存并发安全有界LRU缓存的双向链表节点
type boundedCacheNode[K comparable, V any] struct {
	key        K
	value      V
	prev, next *boundedCacheNode[K, V]
}

// boundedCache 实现零依赖并发安全有界LRU缓存，避免长驻进程预定义CMap无限驻留
type boundedCache[K comparable, V any] struct {
	mu       sync.Mutex
	capacity int
	items    map[K]*boundedCacheNode[K, V]
	head     *boundedCacheNode[K, V]
	tail     *boundedCacheNode[K, V]
}

// compactUnicodeRange 保存连续单码点CID到Unicode区间，无指针以规避GC扫描
type compactUnicodeRange struct {
	start     uint16
	end       uint16
	startRune rune
}

// compactUnicodeSpecial 保存零指针特例字符码映射索引，指向聚合specialText切片范围
type compactUnicodeSpecial struct {
	cid    uint16
	offset uint32
	length uint32
}

// compactUnicodeMap 以排序区间与零指针特例表紧凑保存1或2字节字符码到Unicode映射
type compactUnicodeMap struct {
	ranges      []compactUnicodeRange
	special     []compactUnicodeSpecial
	specialText string
	count       int
}

// compactRangeSeq 保存带写入序号的CID单码点区间，用于O(N log N)后写覆盖前写消解
type compactRangeSeq struct {
	start     uint16
	end       uint16
	startRune rune
	seq       uint32
}

// compactSpecialSeq 保存带写入序号的特例CID映射
type compactSpecialSeq struct {
	cid  uint16
	text string
	seq  uint32
}

// compactUnicodeBuilder 收集并规范化CID区间与特例条目，按后写覆盖前写去重合并
type compactUnicodeBuilder struct {
	ranges       []compactRangeSeq
	special      map[uint16]compactSpecialSeq
	seq          uint32
	ordered      bool
	lastWasRange bool
}

// newBoundedCache 构造指定容量的并发安全LRU缓存
// 入参: capacity 最大缓存条目数
// 返回: *boundedCache 缓存实例
func newBoundedCache[K comparable, V any](capacity int) *boundedCache[K, V] {
	return &boundedCache[K, V]{capacity: capacity}
}

// isStrictlyDisjointOrdered 检查区间切片是否已按start严格递增且互不重叠
// 入参: items 区间切片
// 返回: bool 是否严格有序无重叠
func isStrictlyDisjointOrdered(items []compactRangeSeq) bool {
	for i := 1; i < len(items); i++ {
		if items[i].start <= items[i-1].end {
			return false
		}
	}
	return true
}

// ParseUnicodeMap 读取ToUnicode映射中的字符与范围定义
// 入参: data 已解码的CMap数据
// 返回: UnicodeMap 字符映射, error 错误信息
func ParseUnicodeMap(data []byte) (UnicodeMap, error) {
	return ParseUnicodeMapContext(context.Background(), data)
}

// ParseUnicodeMapContext 读取Unicode映射，在解析、展开及继承时检查取消
// 入参: ctx 取消上下文, data 已解码的CMap数据
// 返回: UnicodeMap 完整映射, error 解析或取消错误
func ParseUnicodeMapContext(ctx context.Context, data []byte) (UnicodeMap, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid CMap context")
	}
	return parseUnicodeMapContext(ctx, data, nil)
}

// buildUnicodeCIDReverseCompact 从紧凑区间表构建有序Unicode到CID反向索引
// 入参: mapping 只读紧凑CID-Unicode映射
// 返回: *unicodeCIDReverse 反向索引
func buildUnicodeCIDReverseCompact(mapping *compactUnicodeMap) *unicodeCIDReverse {
	rev := &unicodeCIDReverse{
		single: make(map[rune][]uint16, mapping.len()),
	}
	for _, r := range mapping.ranges {
		for cid := uint32(r.start); cid <= uint32(r.end); cid++ {
			ch := r.startRune + rune(cid-uint32(r.start))
			rev.single[ch] = append(rev.single[ch], uint16(cid))
		}
	}
	for _, e := range mapping.special {
		text := mapping.specialText[e.offset : e.offset+e.length]
		if text == "" {
			continue
		}
		ch, n := utf8.DecodeRuneInString(text)
		if n == len(text) && utf8.ValidString(text) {
			rev.single[ch] = append(rev.single[ch], e.cid)
		} else {
			if rev.multi == nil {
				rev.multi = make(map[string][]uint16)
			}
			rev.multi[text] = append(rev.multi[text], e.cid)
		}
	}
	for ch, list := range rev.single {
		if len(list) > 1 {
			slices.Sort(list)
			rev.single[ch] = slices.Compact(list)
		}
	}
	for seq, list := range rev.multi {
		if len(list) > 1 {
			slices.Sort(list)
			rev.multi[seq] = slices.Compact(list)
		}
	}
	return rev
}

// loadUnicodeCIDReverseCompact 获取并有界缓存预定义Adobe-*-UCS2的反向Unicode到CID索引
// 入参: name 预定义Unicode CMap名称, mapping 紧凑映射表
// 返回: *unicodeCIDReverse 只读反向索引
func loadUnicodeCIDReverseCompact(name Name, mapping *compactUnicodeMap) *unicodeCIDReverse {
	if cached, ok := predefinedUnicodeReverse.get(name); ok {
		return cached
	}
	rev := buildUnicodeCIDReverseCompact(mapping)
	return predefinedUnicodeReverse.getOrPut(name, rev)
}

// unicodeMapBytes 统计Unicode映射表已占用的键与文本总字节数，超限时返回错误
// 入参: ctx 取消上下文, mapping 字符映射
// 返回: uint64 总字节数, error 超限或取消错误
func unicodeMapBytes(ctx context.Context, mapping UnicodeMap) (uint64, error) {
	var total uint64
	index := 0
	for code, text := range mapping {
		if index&255 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		index++
		added := uint64(len(code) + len(text))
		if added > maxCMapTotalBytes-total {
			return 0, fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
		}
		total += added
	}
	return total, ctx.Err()
}

// parseUnicodeMapContext 读取映射及命名继承，取消时不返回部分结果
// 入参: ctx 取消上下文, data 映射数据, active 当前命名继承链
// 返回: UnicodeMap 独立映射, error 解析或取消错误
func parseUnicodeMapContext(ctx context.Context, data []byte, active map[Name]bool) (UnicodeMap, error) {
	result := UnicodeMap{}
	if err := parseUnicodeMapIntoContext(ctx, result, data, active, ""); err != nil {
		return nil, err
	}
	return result, nil
}

// appendCMapString 直接从CMap解析器解码<hex>或(...)字符串并追加至dst，常规<hex>使用hexNibbleTable零分配零装箱
// 入参: ctx 取消上下文, p 对象解析器, dst 目标字节切片
// 返回: []byte 追加解码结果后的切片, error 语法、类型不匹配或取消错误
func appendCMapString(ctx context.Context, p *objectParser, dst []byte) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return dst, err
		}
	}
	p.skipSpace()
	if p.pos >= len(p.data) {
		return dst, p.fail("unexpected end of object")
	}
	b := p.data[p.pos]
	if b == '<' {
		if p.pos+1 < len(p.data) && p.data[p.pos+1] == '<' {
			return dst, errNotCMapString
		}
		p.pos++
		high := int8(-1)
		steps := 0
		for p.pos < len(p.data) {
			if ctx != nil && steps&4095 == 4095 {
				if err := ctx.Err(); err != nil {
					return dst, err
				}
			}
			steps++
			c := p.data[p.pos]
			p.pos++
			if c == '>' {
				if high >= 0 {
					dst = append(dst, byte(high<<4))
				}
				return dst, nil
			}
			if isSpace(c) {
				continue
			}
			n := hexNibbleTable[c]
			if n < 0 {
				return dst, p.fail("invalid hex string")
			}
			if high < 0 {
				high = n
			} else {
				dst = append(dst, byte(high<<4|n))
				high = -1
			}
		}
		return dst, p.fail("unterminated hex string")
	}
	if b == '(' {
		obj, err := p.literalString(ctx)
		if err != nil {
			return dst, err
		}
		return append(dst, obj.(String)...), nil
	}
	return dst, errNotCMapString
}

// parseUnicodeMapIntoContext 读取映射并增量写入目标表，跳过已由流字典UseCMap加载的同名父流继承
// 入参: ctx 取消上下文, target 目标映射, data 映射数据, active 当前命名继承链, baseStreamName 已由流字典UseCMap加载的父流CMapName
// 返回: error 解析、超限或取消错误
func parseUnicodeMapIntoContext(ctx context.Context, target UnicodeMap, data []byte, active map[Name]bool, baseStreamName Name) error {
	p := objectParser{data: data}
	var inherited UnicodeMap
	var localWritten map[string]bool
	trackLocal := len(target) > 0
	hasUseCMap := false
	wroteLocal := false
	var expanded uint64
	totalBytes, err := unicodeMapBytes(ctx, target)
	if err != nil {
		return err
	}
	var prevBytes []byte
	var name Name
	var fromBuf [8]byte
	var lastBuf [8]byte
	var toStack [64]byte
	toBuf := toStack[:0]
	var scratchStack [64]byte
	scratchBuf := scratchStack[:0]
	var arrBytes []byte
	var arrEnds []int
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p.skipSpace()
		if p.pos == len(data) {
			index := 0
			for code, text := range inherited {
				if index&255 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				index++
				if trackLocal {
					if localWritten[code] {
						continue
					}
					old, exists := target[code]
					if !exists && uint64(len(target)) >= maxCMapEntries {
						return fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
					}
					add := uint64(len(code) + len(text))
					if exists {
						if len(text) > len(old) {
							add = uint64(len(text) - len(old))
						} else {
							add = 0
						}
					}
					if add > maxCMapTotalBytes-totalBytes {
						return fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
					}
					totalBytes += add
					target[code] = text
					continue
				}
				if _, exists := target[code]; !exists {
					if uint64(len(target)) >= maxCMapEntries {
						return fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
					}
					add := uint64(len(code) + len(text))
					if add > maxCMapTotalBytes-totalBytes {
						return fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
					}
					totalBytes += add
					target[code] = text
				}
			}
			return ctx.Err()
		}
		if b := p.data[p.pos]; b == '/' || b == '(' || b == '<' || b == '[' {
			object, err := p.objectContext(ctx)
			if err != nil {
				return err
			}
			name, _ = object.(Name)
			prevBytes = nil
			continue
		}
		tok := p.tokenBytes()
		if len(tok) == 0 {
			p.pos++
			prevBytes = nil
			continue
		}
		if string(tok) == "usecmap" {
			if name == "" || hasUseCMap {
				return p.fail("invalid ToUnicode CMap inheritance")
			}
			hasUseCMap = true
			if baseStreamName != "" && name == baseStreamName {
				name = ""
				continue
			}
			loaded, err := loadUnicodeCMapContext(ctx, name, active)
			if err != nil {
				return err
			}
			if !wroteLocal {
				totalBytes, err = copyUnicodeMapContext(ctx, target, loaded)
				if err != nil {
					return err
				}
			} else {
				inherited = loaded
			}
			name = ""
			continue
		}
		isRange := false
		if string(tok) == "beginbfrange" {
			isRange = true
		} else if string(tok) != "beginbfchar" {
			prevBytes = tok
			name = ""
			continue
		}
		count64, ok := parseNonNegIntBytes(prevBytes)
		if !ok || count64 > 65536 {
			return p.fail("invalid CMap mapping count")
		}
		count := int(count64)
		for index := range count {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			first, err := appendCMapString(ctx, &p, fromBuf[:0])
			if err != nil {
				if errors.Is(err, errNotCMapString) {
					return p.fail("invalid CMap source code")
				}
				return err
			}
			if len(first) == 0 || len(first) > 4 {
				return p.fail("invalid CMap source code")
			}
			if !isRange {
				str, err := appendCMapString(ctx, &p, toBuf[:0])
				if err != nil {
					if errors.Is(err, errNotCMapString) {
						return p.fail("invalid CMap Unicode value")
					}
					return err
				}
				toBuf = str
				if len(str) > maxCMapTargetBytes {
					return fmt.Errorf("%w: unicode cmap value limit exceeded", ErrStreamLimitExceeded)
				}
				if expanded >= maxCMapEntries {
					return fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
				}
				expanded++
				rawBytes := uint64(len(first) + len(str))
				if rawBytes > maxCMapTotalBytes-totalBytes {
					return fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
				}
				totalBytes += rawBytes
				value, err := unicodeBytes(str)
				if err != nil {
					return err
				}
				if len(value) > len(str) {
					extra := uint64(len(value) - len(str))
					if extra > maxCMapTotalBytes-totalBytes {
						return fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
					}
					totalBytes += extra
				}
				var key string
				if len(first) == 1 {
					key = singleByteCodeStrings[first[0]]
				} else {
					key = string(first)
				}
				if _, exists := target[key]; !exists && uint64(len(target)) >= maxCMapEntries {
					return fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
				}
				target[key] = value
				if trackLocal {
					if localWritten == nil {
						localWritten = map[string]bool{}
					}
					localWritten[key] = true
				}
				wroteLocal = true
			} else {
				last, err := appendCMapString(ctx, &p, lastBuf[:0])
				if err != nil {
					if errors.Is(err, errNotCMapString) {
						return p.fail("invalid CMap source range")
					}
					return err
				}
				if len(last) != len(first) {
					return p.fail("invalid CMap source range")
				}
				a, b := codeNumber(first), codeNumber(last)
				if b < a || b-a > 65535 {
					return p.fail("excessive CMap source range")
				}
				span := b - a + 1
				if span > maxCMapEntries-expanded {
					return fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
				}
				expanded += span
				p.skipSpace()
				if p.pos >= len(p.data) {
					return p.fail("unexpected end of object")
				}
				var baseTarget []byte
				var scratch []byte
				var baseRune rune
				hasSurrogateTail := false
				isArray := false
				if p.data[p.pos] == '[' {
					isArray = true
					p.pos++
					arrBytes = arrBytes[:0]
					arrEnds = arrEnds[:0]
					for steps := 0; ; steps++ {
						if steps&255 == 255 {
							if err := ctx.Err(); err != nil {
								return err
							}
						}
						p.skipSpace()
						if p.pos >= len(p.data) {
							return p.fail("unexpected end of object")
						}
						if p.data[p.pos] == ']' {
							p.pos++
							break
						}
						elemStart := len(arrBytes)
						arrBytes, err = appendCMapString(ctx, &p, arrBytes)
						if err != nil {
							if errors.Is(err, errNotCMapString) {
								return p.fail("invalid CMap destination")
							}
							return err
						}
						if len(arrBytes)-elemStart > maxCMapTargetBytes {
							return fmt.Errorf("%w: unicode cmap value limit exceeded", ErrStreamLimitExceeded)
						}
						arrEnds = append(arrEnds, len(arrBytes))
					}
					if uint64(len(arrEnds)) != span {
						return p.fail("CMap destination count mismatch")
					}
				} else {
					baseTarget, err = appendCMapString(ctx, &p, toBuf[:0])
					if err != nil {
						if errors.Is(err, errNotCMapString) {
							return p.fail("invalid CMap destination")
						}
						return err
					}
					toBuf = baseTarget
					if len(baseTarget) > maxCMapTargetBytes {
						return fmt.Errorf("%w: unicode cmap value limit exceeded", ErrStreamLimitExceeded)
					}
					if cap(scratchBuf) < len(baseTarget) {
						scratchBuf = make([]byte, len(baseTarget))
					}
					scratch = scratchBuf[:len(baseTarget)]
					if len(baseTarget) >= 4 && len(baseTarget)%2 == 0 {
						hi := binary.BigEndian.Uint16(baseTarget[len(baseTarget)-4:])
						lo := binary.BigEndian.Uint16(baseTarget[len(baseTarget)-2:])
						if hi >= 0xD800 && hi <= 0xDBFF && lo >= 0xDC00 && lo <= 0xDFFF {
							baseRune = utf16.DecodeRune(rune(hi), rune(lo))
							hasSurrogateTail = true
							copy(scratch, baseTarget)
						}
					}
				}
				arrPrev := 0
				for code := a; code <= b; code++ {
					if (code-a)&255 == 0 {
						if err := ctx.Err(); err != nil {
							return err
						}
					}
					var targetCode []byte
					if !isArray {
						if hasSurrogateTail {
							delta := code - a
							if delta > uint64(utf8.MaxRune-baseRune) {
								return p.fail("CMap destination overflow")
							}
							r1, r2 := utf16.EncodeRune(baseRune + rune(delta))
							binary.BigEndian.PutUint16(scratch[len(scratch)-4:], uint16(r1))
							binary.BigEndian.PutUint16(scratch[len(scratch)-2:], uint16(r2))
						} else {
							copy(scratch, baseTarget)
							carry := code - a
							for n := len(scratch) - 1; n >= 0 && carry != 0; n-- {
								carry += uint64(scratch[n])
								scratch[n] = byte(carry)
								carry >>= 8
							}
							if carry != 0 {
								return p.fail("CMap destination overflow")
							}
						}
						targetCode = scratch
					} else {
						endPos := arrEnds[code-a]
						targetCode = arrBytes[arrPrev:endPos]
						arrPrev = endPos
					}
					rawBytes := uint64(len(first) + len(targetCode))
					if rawBytes > maxCMapTotalBytes-totalBytes {
						return fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
					}
					totalBytes += rawBytes
					value, err := unicodeBytes(targetCode)
					if err != nil {
						if errors.Is(err, errInvalidUnicodeSurrogate) {
							continue
						}
						return err
					}
					if len(value) > len(targetCode) {
						extra := uint64(len(value) - len(targetCode))
						if extra > maxCMapTotalBytes-totalBytes {
							return fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
						}
						totalBytes += extra
					}
					var key string
					if len(first) == 1 {
						key = singleByteCodeStrings[byte(code)]
					} else {
						var raw [4]byte
						keyBytes := raw[:len(first)]
						v := code
						for n := len(keyBytes) - 1; n >= 0; n-- {
							keyBytes[n] = byte(v)
							v >>= 8
						}
						key = string(keyBytes)
					}
					if _, exists := target[key]; !exists && uint64(len(target)) >= maxCMapEntries {
						return fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
					}
					target[key] = value
					if trackLocal {
						if localWritten == nil {
							localWritten = map[string]bool{}
						}
						localWritten[key] = true
					}
					wroteLocal = true
				}
			}
		}
		end := "endbfchar"
		if isRange {
			end = "endbfrange"
		}
		if string(p.tokenBytes()) != end {
			return p.fail("missing CMap block terminator")
		}
		prevBytes = nil
	}
}

// codeNumber 将最多4字节的字符码解释为无符号整数
// 入参: code 高位字节在前的字符码
// 返回: uint64 字符码数值
func codeNumber(code []byte) uint64 {
	var value uint64
	for _, b := range code {
		value = value<<8 | uint64(b)
	}
	return value
}

// unicodeBytes 严格解析CMap使用的UTF-16BE文本，短序列使用栈缓冲避免多余分配
// 入参: data UTF-16BE编码数据
// 返回: string Unicode文本, error 编码错误
func unicodeBytes(data []byte) (string, error) {
	if len(data)%2 != 0 {
		return "", fmt.Errorf("invalid UTF-16BE mapping")
	}
	count := len(data) / 2
	if count == 0 {
		return "", nil
	}
	var unitBuf [8]uint16
	values := unitBuf[:0]
	if count > len(unitBuf) {
		values = make([]uint16, 0, count)
	}
	for n := range count {
		values = append(values, binary.BigEndian.Uint16(data[n*2:]))
	}
	var outBuf [32]byte
	out := outBuf[:0]
	if count*3 > len(outBuf) {
		out = make([]byte, 0, count*3)
	}
	for n := 0; n < len(values); n++ {
		v := values[n]
		if v >= 0xD800 && v <= 0xDBFF {
			if n+1 == len(values) || values[n+1] < 0xDC00 || values[n+1] > 0xDFFF {
				return "", errInvalidUnicodeSurrogate
			}
			out = utf8.AppendRune(out, utf16.DecodeRune(rune(v), rune(values[n+1])))
			n++
		} else if v >= 0xDC00 && v <= 0xDFFF {
			return "", errInvalidUnicodeSurrogate
		} else {
			out = utf8.AppendRune(out, rune(v))
		}
	}
	return string(out), nil
}

// makeCIDCodeRange 将原始编码范围压缩为固定字节值类型以便去重和比较
// 入参: first 起始字节序列, last 结束字节序列
// 返回: cidCodeRange 压缩后的编码范围
func makeCIDCodeRange(first, last []byte) cidCodeRange {
	var entry cidCodeRange
	entry.size = uint8(len(first))
	copy(entry.first[:], first)
	copy(entry.last[:], last)
	return entry
}

// ParseCIDMap 读取CMap中的字符码到CID的直接映射及连续范围
// 入参: data CMap数据
// 返回: CIDMap 字符映射, error 错误信息
func ParseCIDMap(data []byte) (CIDMap, error) {
	return ParseCIDMapContext(context.Background(), data)
}

// ParseCIDMapContext 读取并展开CID映射，继承及范围展开可取消
// 入参: ctx 取消上下文, data CMap数据
// 返回: CIDMap 完整字符映射, error 解析或取消错误
func ParseCIDMapContext(ctx context.Context, data []byte) (CIDMap, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid CMap context")
	}
	mapping, err := parseCIDCMapContext(ctx, data)
	if err != nil {
		return nil, err
	}
	if mapping.use != "" {
		mapping.base, err = loadCIDCMapContext(ctx, mapping.use, nil)
		if err != nil {
			return nil, err
		}
	}
	result := CIDMap{}
	var expanded uint64
	for current := mapping; current != nil; current = current.base {
		for _, entry := range current.ranges {
			if entry.last < entry.first {
				continue
			}
			span := entry.last - entry.first + 1
			if span > maxCMapEntries-expanded {
				return nil, fmt.Errorf("CMap mapping entries exceed limit")
			}
			expanded += span
			for code := entry.first; code <= entry.last; code++ {
				if (code-entry.first)&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				raw := make([]byte, code>>32)
				for n := range raw {
					raw[len(raw)-n-1] = byte(code >> (n * 8))
				}
				if _, exists := result[string(raw)]; !exists {
					cid, _ := current.mapped(raw)
					result[string(raw)] = cid
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// parseCIDCMapContext 解析CID元数据和范围，取消时不保留部分映射
// 入参: ctx 取消上下文, data CMap数据
// 返回: *cidCMap 本层映射, error 格式、超限或取消错误
func parseCIDCMapContext(ctx context.Context, data []byte) (*cidCMap, error) {
	return parseCIDCMapBudgetIndexContext(ctx, data, nil, nil, true)
}

// parseCIDCMapBudgetIndexContext 在共享条目预算内解析单层CID映射，按需延迟首字节索引构建，使用readCompactHex消除临时切片与字符串分配
// 入参: ctx 取消上下文, data CMap数据, warning 恢复诊断，空值严格校验, budget 跨继承链条目预算, buildIndex 是否立即构建首字节分桶索引
// 返回: *cidCMap 本层映射, error 格式、超限或取消错误
func parseCIDCMapBudgetIndexContext(ctx context.Context, data []byte, warning func(Diagnostic), budget *cidCMapBudget, buildIndex bool) (*cidCMap, error) {
	if budget == nil {
		budget = &cidCMapBudget{}
	}
	if budget.uniqueSpaces == nil {
		budget.uniqueSpaces = make(map[cidCodeRange]struct{})
	}
	p := objectParser{data: data}
	result := &cidCMap{}
	seenSpaces := make(map[cidCodeRange]struct{})
	var prevBytes []byte
	var name Name
	var hexBuf1 [8]byte
	var hexBuf2 [8]byte
	var hexBuf3 [8]byte
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.pos == len(data) {
			ranges, err := normalizeCIDMappedRanges(ctx, result.ranges)
			if err != nil {
				return nil, err
			}
			result.ranges = ranges
			notdef, err := normalizeCIDNotdefRanges(ctx, result.notdef)
			if err != nil {
				return nil, err
			}
			result.notdef = notdef
			if buildIndex {
				if err := result.buildSpaceIndex(ctx); err != nil {
					return nil, err
				}
			}
			return result, nil
		}
		if b := p.data[p.pos]; b == '/' || b == '(' || b == '<' || b == '[' {
			object, err := p.objectContext(ctx)
			if err != nil {
				return nil, err
			}
			name, _ = object.(Name)
			if name == "WMode" || name == "Registry" || name == "Ordering" || name == "CMapType" {
				value, err := p.objectContext(ctx)
				if err != nil {
					return nil, err
				}
				switch name {
				case "WMode":
					if value != Integer(0) && value != Integer(1) {
						return nil, p.fail("invalid CMap writing mode")
					}
					result.vertical, result.modeSet = value == Integer(1), true
				case "Registry", "Ordering":
					text, ok := value.(String)
					if !ok {
						return nil, p.fail("invalid CMap character collection")
					}
					if name == "Registry" {
						result.registry = string(text)
					} else {
						result.ordering = string(text)
					}
				case "CMapType":
					if value != Integer(1) {
						if warning == nil || value != Integer(0) {
							return nil, p.fail("invalid CID CMap type")
						}
						result.recovered = true
						warning(Diagnostic{Offset: int64(p.pos), Message: "CID CMap declares type zero; explicit CID operators retained"})
					}
				}
			}
			if info, ok := object.(Dictionary); ok {
				if registry, ok := info["Registry"].(String); ok {
					result.registry = string(registry)
				}
				if ordering, ok := info["Ordering"].(String); ok {
					result.ordering = string(ordering)
				}
			}
			prevBytes = nil
			continue
		}
		tok := p.tokenBytes()
		if len(tok) == 0 {
			p.pos++
			prevBytes = nil
			continue
		}
		if string(tok) == "usecmap" {
			if name == "" || result.use != "" {
				return nil, p.fail("invalid CMap inheritance")
			}
			result.use = name
			name = ""
			continue
		}
		var opKind uint8
		var isRange bool
		var endTok string
		switch string(tok) {
		case "usefont":
			if string(prevBytes) != "0" {
				return nil, &UnsupportedError{Feature: "CID CMap operator usefont"}
			}
			prevBytes = tok
			name = ""
			continue
		case "beginbfrange", "beginrearrangedfont", "beginusematrix":
			return nil, &UnsupportedError{Feature: "CID CMap operator " + string(tok)}
		case "beginbfchar":
			if warning == nil {
				return nil, &UnsupportedError{Feature: "CID CMap operator beginbfchar"}
			}
			opKind = 4
			endTok = "endbfchar"
		case "begincidchar":
			opKind = 1
			endTok = "endcidchar"
		case "begincidrange":
			opKind = 1
			isRange = true
			endTok = "endcidrange"
		case "begincodespacerange":
			opKind = 2
			isRange = true
			endTok = "endcodespacerange"
		case "beginnotdefchar":
			opKind = 3
			endTok = "endnotdefchar"
		case "beginnotdefrange":
			opKind = 3
			isRange = true
			endTok = "endnotdefrange"
		default:
			prevBytes = tok
			name = ""
			continue
		}
		count64, okCount := parseNonNegIntBytes(prevBytes)
		if !okCount || count64 > int64(^uint(0)>>1) {
			return nil, p.fail("invalid CMap mapping count")
		}
		count := int(count64)
		if opKind == 4 {
			result.recovered = true
			warning(Diagnostic{Offset: int64(p.pos), Message: "CID CMap uses bfchar; bounded binary CID destinations retained, not Unicode"})
		}
		for index := range count {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			var first []byte
			if rawFrom, ok := readCompactHex(&p, hexBuf1[:]); ok {
				first = rawFrom
			} else {
				from, err := p.objectContext(ctx)
				if err != nil {
					return nil, err
				}
				s, ok := from.(String)
				if !ok {
					return nil, p.fail("invalid CMap source code")
				}
				first = s
			}
			if len(first) == 0 || len(first) > 4 {
				return nil, p.fail("invalid CMap source code")
			}
			last := first
			if isRange {
				if rawTo, ok := readCompactHex(&p, hexBuf2[:]); ok {
					last = rawTo
				} else {
					to, err := p.objectContext(ctx)
					if err != nil {
						return nil, err
					}
					s, ok := to.(String)
					if !ok {
						return nil, p.fail("invalid CMap source range")
					}
					last = s
				}
				if len(last) != len(first) {
					return nil, p.fail("invalid CMap source range")
				}
			}
			start, end := codeNumber(first), codeNumber(last)
			if end < start {
				return nil, p.fail("invalid CMap source range")
			}
			if opKind == 2 {
				for i := range first {
					if first[i] > last[i] {
						return nil, p.fail("invalid CMap codespace range")
					}
				}
				if budget.spaces >= maxCMapEntries {
					return nil, fmt.Errorf("%w: CID CMap codespace limit exceeded", ErrStreamLimitExceeded)
				}
				budget.spaces++
				entry := makeCIDCodeRange(first, last)
				if _, exists := budget.uniqueSpaces[entry]; !exists {
					if len(budget.uniqueSpaces) >= maxCMapCodespaceRanges {
						return nil, fmt.Errorf("%w: CID CMap codespace limit exceeded", ErrStreamLimitExceeded)
					}
					budget.uniqueSpaces[entry] = struct{}{}
				}
				if _, exists := seenSpaces[entry]; !exists {
					seenSpaces[entry] = struct{}{}
					result.spaces = append(result.spaces, entry)
				}
				continue
			}
			var cid Integer
			var cidOK bool
			if opKind == 4 {
				if rawCID, ok := readCompactHex(&p, hexBuf3[:]); ok {
					if len(rawCID) == 0 || len(rawCID) > 2 {
						return nil, p.fail("invalid binary CMap CID")
					}
					cid, cidOK = Integer(codeNumber(rawCID)), true
				} else {
					value, err := p.objectContext(ctx)
					if err != nil {
						return nil, err
					}
					bs, valid := value.(String)
					if !valid || len(bs) == 0 || len(bs) > 2 {
						return nil, p.fail("invalid binary CMap CID")
					}
					cid, cidOK = Integer(codeNumber(bs)), true
				}
			} else {
				p.skipSpace()
				if p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
					saved := p.pos
					if v, ok := p.parseNonNegIntToken(); ok {
						cid, cidOK = Integer(v), true
					} else {
						p.pos = saved
					}
				}
				if !cidOK {
					value, err := p.objectContext(ctx)
					if err != nil {
						return nil, err
					}
					cid, cidOK = value.(Integer)
				}
			}
			if !cidOK {
				return nil, p.fail("invalid CMap CID")
			}
			invalid := cid < 0 || cid > 65535
			if opKind == 3 {
				if invalid {
					return nil, p.fail("invalid CMap CID")
				}
				if budget.notdef >= maxCMapEntries {
					return nil, fmt.Errorf("%w: CID CMap notdef limit exceeded", ErrStreamLimitExceeded)
				}
				budget.notdef++
				size := uint64(len(first)) << 32
				result.notdef = append(result.notdef, cidNotdefRange{first: size | start, last: size | end, cid: uint16(cid), order: len(result.notdef)})
				continue
			}
			invalid = invalid || uint64(cid)+end-start > 65535
			if invalid {
				if warning == nil {
					return nil, p.fail("invalid CMap CID range")
				}
				result.recovered = true
				warning(Diagnostic{Offset: int64(p.pos), Message: "out-of-range CMap CID destination retained as invalid; use is rejected"})
			}
			if budget.ranges >= maxCMapEntries {
				return nil, fmt.Errorf("%w: CID CMap range limit exceeded", ErrStreamLimitExceeded)
			}
			budget.ranges++
			size := uint64(len(first)) << 32
			result.ranges = append(result.ranges, cidMappedRange{first: size | start, last: size | end, cid: uint16(cid), order: len(result.ranges), invalid: invalid})
		}
		if string(p.tokenBytes()) != endTok {
			return nil, p.fail("missing CMap block terminator")
		}
		prevBytes = nil
	}
}

// normalizeCIDNotdefRanges 将可能重叠的未定义字符区间按后定义覆盖先定义规范化为有序互不相交区间
// 入参: ctx 取消上下文, ranges 原始未定义区间列表
// 返回: []cidNotdefRange 规范化区间列表, error 取消错误
func normalizeCIDNotdefRanges(ctx context.Context, ranges []cidNotdefRange) ([]cidNotdefRange, error) {
	if len(ranges) <= 1 {
		return ranges, ctx.Err()
	}
	slices.SortFunc(ranges, func(a, b cidNotdefRange) int {
		if d := cmp.Compare(a.first, b.first); d != 0 {
			return d
		}
		return cmp.Compare(b.order, a.order)
	})
	var heap []cidNotdefRange
	push := func(entry cidNotdefRange) {
		heap = append(heap, entry)
		for idx := len(heap) - 1; idx > 0; {
			parent := (idx - 1) / 2
			if heap[parent].order >= heap[idx].order {
				break
			}
			heap[parent], heap[idx] = heap[idx], heap[parent]
			idx = parent
		}
	}
	pop := func() {
		last := len(heap) - 1
		heap[0] = heap[last]
		heap = heap[:last]
		for idx := 0; ; {
			left := idx*2 + 1
			if left >= len(heap) {
				break
			}
			best := left
			if right := left + 1; right < len(heap) && heap[right].order > heap[left].order {
				best = right
			}
			if heap[idx].order >= heap[best].order {
				break
			}
			heap[idx], heap[best] = heap[best], heap[idx]
			idx = best
		}
	}
	out := make([]cidNotdefRange, 0, len(ranges))
	var pos uint64
	i, steps := 0, 0
	for i < len(ranges) || len(heap) > 0 {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		steps++
		if len(heap) == 0 {
			pos = ranges[i].first
		}
		for i < len(ranges) && ranges[i].first == pos {
			push(ranges[i])
			i++
		}
		for len(heap) > 0 && heap[0].last < pos {
			pop()
		}
		if len(heap) == 0 {
			continue
		}
		top := heap[0]
		segEnd := top.last
		if i < len(ranges) && ranges[i].first <= segEnd {
			segEnd = ranges[i].first - 1
		}
		if n := len(out); n > 0 && out[n-1].first>>32 == pos>>32 && out[n-1].last+1 == pos && out[n-1].cid == top.cid {
			out[n-1].last = segEnd
		} else {
			out = append(out, cidNotdefRange{first: pos, last: segEnd, cid: top.cid})
		}
		if segEnd == top.last {
			pop()
		}
		pos = segEnd + 1
	}
	return out, ctx.Err()
}

// normalizeCIDMappedRanges 将可能重叠的CID区间按后定义覆盖先定义规范化为有序互不相交区间
// 入参: ctx 取消上下文, ranges 原始CID区间列表
// 返回: []cidMappedRange 规范化区间列表, error 取消错误
func normalizeCIDMappedRanges(ctx context.Context, ranges []cidMappedRange) ([]cidMappedRange, error) {
	if len(ranges) <= 1 {
		return ranges, ctx.Err()
	}
	slices.SortFunc(ranges, func(a, b cidMappedRange) int {
		if d := cmp.Compare(a.first, b.first); d != 0 {
			return d
		}
		return cmp.Compare(b.order, a.order)
	})
	var heap []cidMappedRange
	push := func(entry cidMappedRange) {
		heap = append(heap, entry)
		for idx := len(heap) - 1; idx > 0; {
			parent := (idx - 1) / 2
			if heap[parent].order >= heap[idx].order {
				break
			}
			heap[parent], heap[idx] = heap[idx], heap[parent]
			idx = parent
		}
	}
	pop := func() {
		last := len(heap) - 1
		heap[0] = heap[last]
		heap = heap[:last]
		for idx := 0; ; {
			left := idx*2 + 1
			if left >= len(heap) {
				break
			}
			best := left
			if right := left + 1; right < len(heap) && heap[right].order > heap[left].order {
				best = right
			}
			if heap[idx].order >= heap[best].order {
				break
			}
			heap[idx], heap[best] = heap[best], heap[idx]
			idx = best
		}
	}
	out := make([]cidMappedRange, 0, len(ranges))
	var pos uint64
	i, steps := 0, 0
	for i < len(ranges) || len(heap) > 0 {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		steps++
		if len(heap) == 0 {
			pos = ranges[i].first
		}
		for i < len(ranges) && ranges[i].first == pos {
			push(ranges[i])
			i++
		}
		for len(heap) > 0 && heap[0].last < pos {
			pop()
		}
		if len(heap) == 0 {
			continue
		}
		top := heap[0]
		segEnd := top.last
		if i < len(ranges) && ranges[i].first <= segEnd {
			segEnd = ranges[i].first - 1
		}
		var segCID uint16
		if !top.invalid {
			segCID = top.cid + uint16(pos-top.first)
		}
		if n := len(out); n > 0 && out[n-1].first>>32 == pos>>32 && out[n-1].last+1 == pos && out[n-1].invalid == top.invalid && (top.invalid || uint64(out[n-1].cid)+(pos-out[n-1].first) == uint64(segCID)) {
			out[n-1].last = segEnd
		} else {
			out = append(out, cidMappedRange{first: pos, last: segEnd, cid: segCID, invalid: top.invalid})
		}
		if segEnd == top.last {
			pop()
		}
		pos = segEnd + 1
	}
	return out, ctx.Err()
}

// copyUnicodeMapContext 合并独立映射，在复制期间检查取消、总条目数及总字节上限
// 入参: ctx 取消上下文, target 目标映射, source 源映射
// 返回: uint64 合并后总字节数, error 取消或超限错误
func copyUnicodeMapContext(ctx context.Context, target, source UnicodeMap) (uint64, error) {
	totalBytes, err := unicodeMapBytes(ctx, target)
	if err != nil {
		return 0, err
	}
	index := 0
	for code, text := range source {
		if index&255 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		index++
		old, exists := target[code]
		if !exists && uint64(len(target)) >= maxCMapEntries {
			return 0, fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
		}
		add := uint64(len(code) + len(text))
		if exists {
			if len(text) > len(old) {
				add = uint64(len(text) - len(old))
			} else {
				add = 0
			}
		}
		if add > maxCMapTotalBytes-totalBytes {
			return 0, fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
		}
		totalBytes += add
		target[code] = text
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return totalBytes, nil
}

// addCIDCMapBudget 将预定义基础映射的编码范围、未定义区间与映射区间计入继承链总预算
// 入参: mapping 预定义映射, budget 继承链条目预算
// 返回: error 超限错误
func addCIDCMapBudget(mapping *cidCMap, budget *cidCMapBudget) error {
	if uint64(len(mapping.spaces)) > maxCMapEntries-budget.spaces {
		return fmt.Errorf("%w: CID CMap codespace limit exceeded", ErrStreamLimitExceeded)
	}
	budget.spaces += uint64(len(mapping.spaces))
	if budget.uniqueSpaces == nil {
		budget.uniqueSpaces = make(map[cidCodeRange]struct{}, len(mapping.spaces))
	}
	for _, space := range mapping.spaces {
		if _, exists := budget.uniqueSpaces[space]; !exists {
			if len(budget.uniqueSpaces) >= maxCMapCodespaceRanges {
				return fmt.Errorf("%w: CID CMap codespace limit exceeded", ErrStreamLimitExceeded)
			}
			budget.uniqueSpaces[space] = struct{}{}
		}
	}
	for current := mapping; current != nil; current = current.base {
		if uint64(len(current.notdef)) > maxCMapEntries-budget.notdef {
			return fmt.Errorf("%w: CID CMap notdef limit exceeded", ErrStreamLimitExceeded)
		}
		budget.notdef += uint64(len(current.notdef))
		if uint64(len(current.ranges)) > maxCMapEntries-budget.ranges {
			return fmt.Errorf("%w: CID CMap range limit exceeded", ErrStreamLimitExceeded)
		}
		budget.ranges += uint64(len(current.ranges))
	}
	return nil
}

// finalizeCIDCMapChain 一次性按派生优先去重合并继承链的编码范围并规范化未定义区间，释放中间层冗余拷贝
// 入参: ctx 取消上下文, mapping 顶层映射, owned 本次流解析新建的节点列表
// 返回: error 超限或取消错误
func finalizeCIDCMapChain(ctx context.Context, mapping *cidCMap, owned []*cidCMap) error {
	ownedSet := make(map[*cidCMap]bool, len(owned))
	for _, node := range owned {
		ownedSet[node] = true
	}
	var chain []*cidCMap
	for current := mapping; current != nil; current = current.base {
		chain = append(chain, current)
	}
	seenSpaces := make(map[cidCodeRange]struct{})
	var mergedSpaces []cidCodeRange
	for _, node := range chain {
		for i, space := range node.spaces {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if _, exists := seenSpaces[space]; !exists {
				if len(mergedSpaces) >= maxCMapCodespaceRanges {
					return fmt.Errorf("%w: CID CMap codespace limit exceeded", ErrStreamLimitExceeded)
				}
				seenSpaces[space] = struct{}{}
				mergedSpaces = append(mergedSpaces, space)
			}
		}
		if !ownedSet[node] {
			break
		}
	}
	var totalNotdef uint64
	notdefLimit := len(chain)
	for i, node := range chain {
		if uint64(len(node.notdef)) > maxCMapEntries-totalNotdef {
			return fmt.Errorf("%w: CID CMap notdef limit exceeded", ErrStreamLimitExceeded)
		}
		totalNotdef += uint64(len(node.notdef))
		if node.notdefFlat {
			notdefLimit = i + 1
			break
		}
	}
	if notdefLimit > 1 && totalNotdef > 0 {
		allNotdef := make([]cidNotdefRange, 0, totalNotdef)
		for i := notdefLimit - 1; i >= 0; i-- {
			for j, entry := range chain[i].notdef {
				if j&255 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				entry.order = len(allNotdef)
				allNotdef = append(allNotdef, entry)
			}
		}
		normalized, err := normalizeCIDNotdefRanges(ctx, allNotdef)
		if err != nil {
			return err
		}
		mapping.notdef = normalized
	}
	mapping.spaces = mergedSpaces
	mapping.notdefFlat = true
	if err := mapping.buildSpaceIndex(ctx); err != nil {
		return err
	}
	for _, node := range owned {
		if node != mapping {
			node.spaces = nil
			node.spaceByFirst = [256][]uint16{}
			node.spaceMinByFirst = [256]uint8{}
			node.spaceSingle = [256]uint16{}
			node.spaceSecondMask = nil
			node.spaceSecond = nil
			node.notdef = nil
		}
	}
	return ctx.Err()
}

// cmapResource 读取命名资源，不将资源名解释为文件系统路径
// 入参: name 资源名称
// 返回: []byte 原始资源, string 上游相对路径, error 读取错误
func cmapResource(name Name) ([]byte, string, error) {
	index, err := cmapResourceIndex()
	if err != nil {
		return nil, "", err
	}
	file, ok := index[name]
	if !ok {
		return nil, "", &UnsupportedError{Feature: "predefined CMap " + string(name)}
	}
	data, err := cmapResources.ReadFile(file)
	return data, file, err
}

// loadCIDCMapContext 读取只读编码资源，缓存命中及继承过程仍检查取消
// 入参: ctx 取消上下文, name 资源名称, active 当前继承链
// 返回: *cidCMap 完整映射, error 读取、继承或取消错误
func loadCIDCMapContext(ctx context.Context, name Name, active map[Name]bool) (*cidCMap, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if active[name] {
		return nil, fmt.Errorf("cyclic CMap inheritance")
	}
	if cached, ok := predefinedCIDMaps.get(name); ok {
		return cached, nil
	}
	data, file, err := cmapResource(name)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(file, "/cmap-resources/") {
		return nil, fmt.Errorf("CMap %s is not a CID encoding", name)
	}
	if active == nil {
		active = map[Name]bool{}
	}
	active[name] = true
	defer delete(active, name)
	mapping, err := parseCIDCMapContext(ctx, data)
	if err != nil {
		return nil, err
	}
	if mapping.use != "" {
		mapping.base, err = loadCIDCMapContext(ctx, mapping.use, active)
		if err != nil {
			return nil, err
		}
	}
	mapping.inherit()
	if len(mapping.spaces) == 0 {
		return nil, fmt.Errorf("missing CMap codespace")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mapping.shared = true
	return predefinedCIDMaps.getOrPut(name, mapping), nil
}

// loadUnicodeCMapContext 读取命名Unicode资源，仅缓存解析完整的映射
// 入参: ctx 取消上下文, name 资源名称, active 当前继承链
// 返回: UnicodeMap 只读映射, error 读取、继承或取消错误
func loadUnicodeCMapContext(ctx context.Context, name Name, active map[Name]bool) (UnicodeMap, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if active[name] {
		return nil, fmt.Errorf("cyclic ToUnicode CMap inheritance")
	}
	if cached, ok := predefinedUnicodeMaps.get(name); ok {
		return cached, nil
	}
	data, file, err := cmapResource(name)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(file, "/pdf2unicode/") && !(strings.Contains(file, "/pdf2other/") && (strings.HasSuffix(string(name), "-UCS2") || strings.HasSuffix(string(name), "-UCS2C"))) {
		return nil, fmt.Errorf("CMap %s is not a Unicode mapping", name)
	}
	if active == nil {
		active = map[Name]bool{}
	}
	active[name] = true
	defer delete(active, name)
	mapping, err := parseUnicodeMapContext(ctx, data, active)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return predefinedUnicodeMaps.getOrPut(name, mapping), nil
}

// compactPairFromUnicodeMap 将UnicodeMap中的1字节与2字节条目分别编译入零指针compactUnicodeMap，消除第二份含指针大map
// 入参: mapping 标准Unicode映射
// 返回: *compactUnicodeMap 1字节紧凑表, *compactUnicodeMap 2字节紧凑表, bool 是否存在3至4字节长键
func compactPairFromUnicodeMap(mapping UnicodeMap) (*compactUnicodeMap, *compactUnicodeMap, bool) {
	if len(mapping) == 0 {
		return nil, nil, false
	}
	type pair struct {
		code uint16
		text string
	}
	var items1, items2 []pair
	hasOther := false
	for raw, text := range mapping {
		switch len(raw) {
		case 1:
			items1 = append(items1, pair{code: uint16(raw[0]), text: text})
		case 2:
			items2 = append(items2, pair{code: uint16(raw[0])<<8 | uint16(raw[1]), text: text})
		default:
			hasOther = true
		}
	}
	buildOne := func(items []pair) *compactUnicodeMap {
		if len(items) == 0 {
			return nil
		}
		slices.SortFunc(items, func(a, b pair) int {
			return int(a.code) - int(b.code)
		})
		b := compactUnicodeBuilder{ordered: true}
		for _, it := range items {
			ch, n := utf8.DecodeRuneInString(it.text)
			if n == len(it.text) && n > 0 && utf8.ValidString(it.text) {
				b.addRange(it.code, it.code, ch)
			} else {
				b.addSpecial(it.code, it.text)
			}
		}
		return b.build()
	}
	return buildOne(items1), buildOne(items2), hasOther
}

// expandCompactToUnicodeMap 按需将1字节与2字节零指针紧凑表展开为标准UnicodeMap
// 入参: c1 1字节紧凑映射表, c2 2字节紧凑映射表
// 返回: UnicodeMap 展开后的标准Unicode映射
func expandCompactToUnicodeMap(c1, c2 *compactUnicodeMap) UnicodeMap {
	total := c1.len() + c2.len()
	out := make(UnicodeMap, total)
	if c1 != nil {
		var buf [1]byte
		c1.forEach(func(code uint16, text string) bool {
			buf[0] = byte(code)
			out[string(buf[:])] = text
			return true
		})
	}
	if c2 != nil {
		var buf [2]byte
		c2.forEach(func(code uint16, text string) bool {
			buf[0] = byte(code >> 8)
			buf[1] = byte(code)
			out[string(buf[:])] = text
			return true
		})
	}
	return out
}

// skipCMapObject 零分配跳过CMap头部与非映射区的名称、字符串、字典与数组对象，消除解析无关元数据时的堆分配
// 入参: ctx 取消上下文, p 词法解析器
// 返回: error 语法或取消错误
func skipCMapObject(ctx context.Context, p *objectParser) error {
	p.skipSpace()
	if p.pos >= len(p.data) {
		return p.fail("unexpected end of object")
	}
	if p.depth >= 256 {
		return p.fail("object nesting limit exceeded")
	}
	switch p.data[p.pos] {
	case '/':
		p.pos++
		for p.pos < len(p.data) && !isDelimiter(p.data[p.pos]) {
			p.pos++
		}
		return nil
	case '(':
		p.pos++
		nest := 1
		for p.pos < len(p.data) && nest > 0 {
			b := p.data[p.pos]
			p.pos++
			if b == '\\' {
				if p.pos < len(p.data) {
					p.pos++
				}
			} else if b == '(' {
				nest++
			} else if b == ')' {
				nest--
			}
		}
		if nest != 0 {
			return p.fail("unterminated literal string")
		}
		return nil
	case '<':
		if p.pos+1 < len(p.data) && p.data[p.pos+1] == '<' {
			p.pos += 2
			p.depth++
			for steps := 0; ; steps++ {
				if ctx != nil && steps&255 == 255 {
					if err := ctx.Err(); err != nil {
						p.depth--
						return err
					}
				}
				p.skipSpace()
				if p.pos+1 < len(p.data) && p.data[p.pos] == '>' && p.data[p.pos+1] == '>' {
					p.pos += 2
					p.depth--
					return nil
				}
				if p.pos >= len(p.data) {
					p.depth--
					return p.fail("unterminated dictionary")
				}
				if err := skipCMapObject(ctx, p); err != nil {
					p.depth--
					return err
				}
			}
		}
		p.pos++
		for p.pos < len(p.data) && p.data[p.pos] != '>' {
			p.pos++
		}
		if p.pos >= len(p.data) {
			return p.fail("unterminated hex string")
		}
		p.pos++
		return nil
	case '[':
		p.pos++
		p.depth++
		for steps := 0; ; steps++ {
			if ctx != nil && steps&255 == 255 {
				if err := ctx.Err(); err != nil {
					p.depth--
					return err
				}
			}
			p.skipSpace()
			if p.pos < len(p.data) && p.data[p.pos] == ']' {
				p.pos++
				p.depth--
				return nil
			}
			if p.pos >= len(p.data) {
				p.depth--
				return p.fail("unterminated array")
			}
			if err := skipCMapObject(ctx, p); err != nil {
				p.depth--
				return err
			}
		}
	default:
		tok := p.tokenBytes()
		if len(tok) == 0 {
			p.pos++
		}
		return nil
	}
}

// readCompactHexBuf 零堆分配将<hex>解码入调用方固定栈数组并返回解码字节长度，未命中时保持解析位置不变
// 入参: p 词法解析器, dst 固定16字节栈缓冲指针
// 返回: int 解码字节数, bool 是否命中快路径
func readCompactHexBuf(p *objectParser, dst *[16]byte) (int, bool) {
	data := p.data
	n := len(data)
	pos := p.pos
	for pos < n {
		b := data[pos]
		if pdfCharTable[b]&pdfCharSpace != 0 {
			pos++
		} else if b == '%' {
			for pos < n && data[pos] != '\r' && data[pos] != '\n' {
				pos++
			}
		} else {
			break
		}
	}
	if pos >= n || data[pos] != '<' {
		p.pos = pos
		return 0, false
	}
	if pos+5 < n && data[pos+5] == '>' {
		h0, h1, h2, h3 := hexNibbleTable[data[pos+1]], hexNibbleTable[data[pos+2]], hexNibbleTable[data[pos+3]], hexNibbleTable[data[pos+4]]
		if (h0|h1|h2|h3) >= 0 {
			dst[0] = byte(h0<<4 | h1)
			dst[1] = byte(h2<<4 | h3)
			p.pos = pos + 6
			return 2, true
		}
	}
	if pos+3 < n && data[pos+3] == '>' {
		h0, h1 := hexNibbleTable[data[pos+1]], hexNibbleTable[data[pos+2]]
		if (h0|h1) >= 0 {
			dst[0] = byte(h0<<4 | h1)
			p.pos = pos + 4
			return 1, true
		}
	}
	if pos+1 < n && data[pos+1] == '<' {
		p.pos = pos
		return 0, false
	}
	cur := pos + 1
	outLen := 0
	var high byte
	hasHigh := false
	for cur < n {
		b := data[cur]
		cur++
		if b == '>' {
			if hasHigh {
				if outLen >= len(dst) {
					p.pos = pos
					return 0, false
				}
				dst[outLen] = high << 4
				outLen++
			}
			p.pos = cur
			return outLen, true
		}
		if pdfCharTable[b]&pdfCharSpace != 0 {
			continue
		}
		nib := hexNibbleTable[b]
		if nib < 0 {
			p.pos = pos
			return 0, false
		}
		if !hasHigh {
			high = byte(nib)
			hasHigh = true
		} else {
			if outLen >= len(dst) {
				p.pos = pos
				return 0, false
			}
			dst[outLen] = high<<4 | byte(nib)
			outLen++
			hasHigh = false
		}
	}
	p.pos = pos
	return 0, false
}

// parseCompactToUnicodeFast 将1至2字节内嵌ToUnicode CMap直接编译入零指针compactUnicodeMap，零map分配并严格执行条目与字节上限
// 入参: ctx 取消上下文, data 原始ToUnicode CMap字节
// 返回: *compactUnicodeMap 1字节紧凑表, *compactUnicodeMap 2字节紧凑表, bool 是否命中快路径, error 超限、格式或取消错误
func parseCompactToUnicodeFast(ctx context.Context, data []byte) (*compactUnicodeMap, *compactUnicodeMap, bool, error) {
	p := objectParser{data: data}
	b1 := compactUnicodeBuilder{ordered: true}
	b2 := compactUnicodeBuilder{ordered: true}
	var hexBuf1 [16]byte
	var hexBuf2 [16]byte
	var hexBuf3 [16]byte
	var prevBytes []byte
	var expanded uint64
	var totalBytes uint64
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		p.skipSpace()
		if p.pos >= len(p.data) {
			var c1, c2 *compactUnicodeMap
			if len(b1.ranges) > 0 || len(b1.special) > 0 {
				c1 = b1.build()
			}
			if len(b2.ranges) > 0 || len(b2.special) > 0 {
				c2 = b2.build()
			}
			return c1, c2, true, nil
		}
		if ch := p.data[p.pos]; ch == '/' || ch == '(' || ch == '<' || ch == '[' {
			if err := skipCMapObject(ctx, &p); err != nil {
				return nil, nil, false, err
			}
			prevBytes = nil
			continue
		}
		tok := p.tokenBytes()
		if len(tok) == 0 {
			p.pos++
			prevBytes = nil
			continue
		}
		if string(tok) == "usecmap" {
			return nil, nil, false, nil
		}
		isRange := false
		if string(tok) == "beginbfrange" {
			isRange = true
		} else if string(tok) != "beginbfchar" {
			prevBytes = tok
			continue
		}
		count64, okCount := parseNonNegIntBytes(prevBytes)
		if !okCount || count64 > 65536 {
			return nil, nil, false, nil
		}
		count := int(count64)
		for index := range count {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, nil, false, err
				}
			}
			var rawFrom []byte
			if n, ok := readCompactHexBuf(&p, &hexBuf1); ok {
				rawFrom = hexBuf1[:n]
			} else {
				fromObj, err := p.objectContext(ctx)
				if err != nil {
					return nil, nil, false, err
				}
				first, ok := fromObj.(String)
				if !ok {
					return nil, nil, false, nil
				}
				rawFrom = first
			}
			codeLen := len(rawFrom)
			if codeLen != 1 && codeLen != 2 {
				return nil, nil, false, nil
			}
			var a uint16
			var targetBuilder *compactUnicodeBuilder
			if codeLen == 1 {
				a = uint16(rawFrom[0])
				targetBuilder = &b1
			} else {
				a = uint16(rawFrom[0])<<8 | uint16(rawFrom[1])
				targetBuilder = &b2
			}
			if !isRange {
				var rawTo []byte
				if n, ok := readCompactHexBuf(&p, &hexBuf2); ok {
					rawTo = hexBuf2[:n]
				} else {
					toObj, err := p.objectContext(ctx)
					if err != nil {
						return nil, nil, false, err
					}
					str, ok := toObj.(String)
					if !ok {
						return nil, nil, false, nil
					}
					rawTo = str
				}
				if len(rawTo) > maxCMapTargetBytes {
					return nil, nil, false, fmt.Errorf("%w: unicode cmap value limit exceeded", ErrStreamLimitExceeded)
				}
				if expanded >= maxCMapEntries {
					return nil, nil, false, fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
				}
				expanded++
				if r, single := decodeCompactSingleRune(rawTo); single {
					uLen := utf8.RuneLen(r)
					entryBytes := uint64(codeLen) + uint64(max(len(rawTo), uLen))
					if entryBytes > maxCMapTotalBytes-totalBytes {
						return nil, nil, false, fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
					}
					totalBytes += entryBytes
					targetBuilder.addRange(a, a, r)
					continue
				}
				val, err := unicodeBytes(rawTo)
				if err != nil {
					if errors.Is(err, errInvalidUnicodeSurrogate) {
						return nil, nil, false, nil
					}
					return nil, nil, false, err
				}
				entryBytes := uint64(codeLen) + uint64(max(len(rawTo), len(val)))
				if entryBytes > maxCMapTotalBytes-totalBytes {
					return nil, nil, false, fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
				}
				totalBytes += entryBytes
				ch, n := utf8.DecodeRuneInString(val)
				if n == len(val) && n > 0 && utf8.ValidString(val) {
					targetBuilder.addRange(a, a, ch)
				} else {
					targetBuilder.addSpecial(a, val)
				}
				continue
			}
			var rawLast []byte
			if n, ok := readCompactHexBuf(&p, &hexBuf3); ok {
				rawLast = hexBuf3[:n]
			} else {
				lastObj, err := p.objectContext(ctx)
				if err != nil {
					return nil, nil, false, err
				}
				last, ok := lastObj.(String)
				if !ok {
					return nil, nil, false, nil
				}
				rawLast = last
			}
			if len(rawLast) != codeLen {
				return nil, nil, false, nil
			}
			var end uint16
			if codeLen == 1 {
				end = uint16(rawLast[0])
			} else {
				end = uint16(rawLast[0])<<8 | uint16(rawLast[1])
			}
			if end < a {
				return nil, nil, false, nil
			}
			span := uint64(end-a) + 1
			if span > maxCMapEntries-expanded {
				return nil, nil, false, fmt.Errorf("%w: unicode cmap entry limit exceeded", ErrStreamLimitExceeded)
			}
			expanded += span
			p.skipSpace()
			if p.pos >= len(p.data) {
				return nil, nil, false, nil
			}
			if p.data[p.pos] == '[' {
				p.pos++
				var offset uint64
				for steps := 0; ; steps++ {
					if steps&255 == 255 {
						if err := ctx.Err(); err != nil {
							return nil, nil, false, err
						}
					}
					p.skipSpace()
					if p.pos >= len(p.data) {
						return nil, nil, false, nil
					}
					if p.data[p.pos] == ']' {
						p.pos++
						break
					}
					if offset >= span {
						return nil, nil, false, nil
					}
					var elem []byte
					if n, ok := readCompactHexBuf(&p, &hexBuf2); ok {
						elem = hexBuf2[:n]
					} else {
						elemObj, err := p.objectContext(ctx)
						if err != nil {
							return nil, nil, false, err
						}
						str, ok := elemObj.(String)
						if !ok {
							return nil, nil, false, nil
						}
						elem = str
					}
					if len(elem) > maxCMapTargetBytes {
						return nil, nil, false, fmt.Errorf("%w: unicode cmap value limit exceeded", ErrStreamLimitExceeded)
					}
					cid := uint16(uint32(a) + uint32(offset))
					offset++
					if r, single := decodeCompactSingleRune(elem); single {
						uLen := utf8.RuneLen(r)
						entryBytes := uint64(codeLen) + uint64(max(len(elem), uLen))
						if entryBytes > maxCMapTotalBytes-totalBytes {
							return nil, nil, false, fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
						}
						totalBytes += entryBytes
						targetBuilder.addRange(cid, cid, r)
						continue
					}
					val, err := unicodeBytes(elem)
					if err != nil {
						if errors.Is(err, errInvalidUnicodeSurrogate) {
							continue
						}
						return nil, nil, false, err
					}
					entryBytes := uint64(codeLen) + uint64(max(len(elem), len(val)))
					if entryBytes > maxCMapTotalBytes-totalBytes {
						return nil, nil, false, fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
					}
					totalBytes += entryBytes
					ch, n := utf8.DecodeRuneInString(val)
					if n == len(val) && n > 0 && utf8.ValidString(val) {
						targetBuilder.addRange(cid, cid, ch)
					} else {
						targetBuilder.addSpecial(cid, val)
					}
				}
				if offset != span {
					return nil, nil, false, nil
				}
				continue
			}
			var rawTo []byte
			if n, ok := readCompactHexBuf(&p, &hexBuf2); ok {
				rawTo = hexBuf2[:n]
			} else {
				toObj, err := p.objectContext(ctx)
				if err != nil {
					return nil, nil, false, err
				}
				str, ok := toObj.(String)
				if !ok {
					return nil, nil, false, nil
				}
				rawTo = str
			}
			if len(rawTo) > maxCMapTargetBytes {
				return nil, nil, false, fmt.Errorf("%w: unicode cmap value limit exceeded", ErrStreamLimitExceeded)
			}
			if len(rawTo) == 1 {
				base := uint32(rawTo[0])
				if base+uint32(span)-1 <= 0xFF {
					perEntry := uint64(codeLen) + 2
					if span > (maxCMapTotalBytes-totalBytes)/perEntry {
						return nil, nil, false, nil
					}
					totalBytes += span * perEntry
					targetBuilder.addRange(a, end, rune(base))
					continue
				}
			} else if len(rawTo) == 2 {
				base := uint32(rawTo[0])<<8 | uint32(rawTo[1])
				lastCode := base + uint32(span) - 1
				if lastCode <= 0xFFFF && (lastCode < 0xD800 || base > 0xDFFF) {
					perEntry := uint64(codeLen) + 3
					if span > (maxCMapTotalBytes-totalBytes)/perEntry {
						return nil, nil, false, nil
					}
					totalBytes += span * perEntry
					targetBuilder.addRange(a, end, rune(base))
					continue
				}
			} else if len(rawTo) == 4 {
				hi := binary.BigEndian.Uint16(rawTo[0:2])
				lo := binary.BigEndian.Uint16(rawTo[2:4])
				if hi >= 0xD800 && hi <= 0xDBFF && lo >= 0xDC00 && lo <= 0xDFFF {
					baseRune := utf16.DecodeRune(rune(hi), rune(lo))
					if uint32(baseRune)+uint32(span)-1 <= uint32(utf8.MaxRune) {
						perEntry := uint64(codeLen) + 4
						if span > (maxCMapTotalBytes-totalBytes)/perEntry {
							return nil, nil, false, fmt.Errorf("%w: unicode cmap byte limit exceeded", ErrStreamLimitExceeded)
						}
						totalBytes += span * perEntry
						targetBuilder.addRange(a, end, baseRune)
						continue
					}
				}
			}
			return nil, nil, false, nil
		}
		endTok := "endbfchar"
		if isRange {
			endTok = "endbfrange"
		}
		if string(p.tokenBytes()) != endTok {
			return nil, nil, false, p.fail("missing CMap block terminator")
		}
		prevBytes = nil
	}
}

// compactFromUnicodeMap 将标准UnicodeMap压缩为排序区间与特例表示
// 入参: mapping 标准Unicode映射
// 返回: *compactUnicodeMap 紧凑映射表
func compactFromUnicodeMap(mapping UnicodeMap) *compactUnicodeMap {
	type pair struct {
		cid  uint16
		text string
	}
	items := make([]pair, 0, len(mapping))
	for raw, text := range mapping {
		if len(raw) == 2 {
			items = append(items, pair{cid: uint16(raw[0])<<8 | uint16(raw[1]), text: text})
		}
	}
	slices.SortFunc(items, func(a, b pair) int {
		return int(a.cid) - int(b.cid)
	})
	b := compactUnicodeBuilder{ordered: true}
	for _, it := range items {
		ch, n := utf8.DecodeRuneInString(it.text)
		if n == len(it.text) && n > 0 && utf8.ValidString(it.text) {
			b.addRange(it.cid, it.cid, ch)
		} else {
			b.addSpecial(it.cid, it.text)
		}
	}
	return b.build()
}

// readCompactHex 在不分配堆内存的前提下从当前解析位置读取简短十六进制PDF字符串
// 入参: p 对象解析器, dst 栈缓冲切片
// 返回: []byte 解码字节切片, bool 是否命中十六进制串快路径（未命中时解析器位置不变）
func readCompactHex(p *objectParser, dst []byte) ([]byte, bool) {
	p.skipSpace()
	if p.pos >= len(p.data) || p.data[p.pos] != '<' || (p.pos+1 < len(p.data) && p.data[p.pos+1] == '<') {
		return nil, false
	}
	start := p.pos
	pos := start + 1
	out := dst[:0]
	high := byte(0)
	hasHigh := false
	for pos < len(p.data) {
		b := p.data[pos]
		pos++
		if b == '>' {
			if hasHigh {
				if len(out) >= cap(dst) {
					return nil, false
				}
				out = append(out, high<<4)
			}
			p.pos = pos
			return out, true
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == 0 {
			continue
		}
		var nib byte
		switch {
		case b >= '0' && b <= '9':
			nib = b - '0'
		case b >= 'A' && b <= 'F':
			nib = b - 'A' + 10
		case b >= 'a' && b <= 'f':
			nib = b - 'a' + 10
		default:
			return nil, false
		}
		if !hasHigh {
			high = nib
			hasHigh = true
		} else {
			if len(out) >= cap(dst) {
				return nil, false
			}
			out = append(out, high<<4|nib)
			hasHigh = false
		}
	}
	return nil, false
}

// decodeCompactSingleRune 尝试将UTF-16BE字节直接解码为单个合法Unicode码点，避免string堆分配
// 入参: raw UTF-16BE字节
// 返回: rune 码点, bool 是否为单个合法Unicode码点
func decodeCompactSingleRune(raw []byte) (rune, bool) {
	if len(raw) == 2 {
		v := binary.BigEndian.Uint16(raw)
		if v < 0xD800 || v > 0xDFFF {
			return rune(v), true
		}
		return 0, false
	}
	if len(raw) == 4 {
		hi := binary.BigEndian.Uint16(raw[0:2])
		lo := binary.BigEndian.Uint16(raw[2:4])
		if hi >= 0xD800 && hi <= 0xDBFF && lo >= 0xDC00 && lo <= 0xDFFF {
			return utf16.DecodeRune(rune(hi), rune(lo)), true
		}
	}
	return 0, false
}

// parseCompactUnicodeCMapFast 直接按区间解析纯2字节预定义Unicode CMap，避免展开为大map
// 入参: ctx 取消上下文, data 原始CMap字节
// 返回: *compactUnicodeMap 紧凑映射表, bool 是否命中快路径, error 取消或格式错误
func parseCompactUnicodeCMapFast(ctx context.Context, data []byte) (*compactUnicodeMap, bool, error) {
	p := objectParser{data: data}
	b := compactUnicodeBuilder{ordered: true}
	var hexBuf1 [16]byte
	var hexBuf2 [16]byte
	previous := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		p.skipSpace()
		if p.pos >= len(p.data) {
			return b.build(), true, nil
		}
		if ch := p.data[p.pos]; ch == '/' || ch == '(' || ch == '<' || ch == '[' {
			if _, err := p.objectContext(ctx); err != nil {
				return nil, false, err
			}
			previous = ""
			continue
		}
		token := p.token()
		if token == "" {
			p.pos++
			previous = ""
			continue
		}
		if token == "usecmap" {
			return nil, false, nil
		}
		if token != "beginbfchar" && token != "beginbfrange" {
			previous = token
			continue
		}
		count, err := strconv.Atoi(previous)
		if err != nil || count < 0 || count > 65536 {
			return nil, false, nil
		}
		for index := range count {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
			}
			var a uint16
			if rawFrom, ok := readCompactHex(&p, hexBuf1[:]); ok {
				if len(rawFrom) != 2 {
					return nil, false, nil
				}
				a = binary.BigEndian.Uint16(rawFrom)
			} else {
				fromObj, err := p.objectContext(ctx)
				if err != nil {
					return nil, false, err
				}
				first, ok := fromObj.(String)
				if !ok || len(first) != 2 {
					return nil, false, nil
				}
				a = uint16(first[0])<<8 | uint16(first[1])
			}
			if token == "beginbfchar" {
				if rawTo, ok := readCompactHex(&p, hexBuf2[:]); ok {
					if r, single := decodeCompactSingleRune(rawTo); single {
						b.addRange(a, a, r)
						continue
					}
					val, err := unicodeBytes(rawTo)
					if err != nil {
						if errors.Is(err, errInvalidUnicodeSurrogate) {
							return nil, false, nil
						}
						return nil, false, err
					}
					ch, n := utf8.DecodeRuneInString(val)
					if n == len(val) && n > 0 && utf8.ValidString(val) {
						b.addRange(a, a, ch)
					} else {
						b.addSpecial(a, val)
					}
					continue
				}
				toObj, err := p.objectContext(ctx)
				if err != nil {
					return nil, false, err
				}
				str, ok := toObj.(String)
				if !ok {
					return nil, false, nil
				}
				val, err := unicodeBytes(str)
				if err != nil {
					if errors.Is(err, errInvalidUnicodeSurrogate) {
						return nil, false, nil
					}
					return nil, false, err
				}
				ch, n := utf8.DecodeRuneInString(val)
				if n == len(val) && n > 0 && utf8.ValidString(val) {
					b.addRange(a, a, ch)
				} else {
					b.addSpecial(a, val)
				}
				continue
			}
			var end uint16
			if rawLast, ok := readCompactHex(&p, hexBuf1[:]); ok {
				if len(rawLast) != 2 {
					return nil, false, nil
				}
				end = binary.BigEndian.Uint16(rawLast)
			} else {
				lastObj, err := p.objectContext(ctx)
				if err != nil {
					return nil, false, err
				}
				last, ok := lastObj.(String)
				if !ok || len(last) != 2 {
					return nil, false, nil
				}
				end = uint16(last[0])<<8 | uint16(last[1])
			}
			if end < a {
				return nil, false, nil
			}
			span := uint32(end-a) + 1
			if rawTo, ok := readCompactHex(&p, hexBuf2[:]); ok {
				if len(rawTo) == 2 {
					base := uint32(rawTo[0])<<8 | uint32(rawTo[1])
					lastCode := base + span - 1
					if lastCode <= 0xFFFF && (lastCode < 0xD800 || base > 0xDFFF) {
						b.addRange(a, end, rune(base))
						continue
					}
				} else if len(rawTo) == 4 {
					hi := binary.BigEndian.Uint16(rawTo[0:2])
					lo := binary.BigEndian.Uint16(rawTo[2:4])
					if hi >= 0xD800 && hi <= 0xDBFF && lo >= 0xDC00 && lo <= 0xDFFF {
						baseRune := utf16.DecodeRune(rune(hi), rune(lo))
						if uint32(baseRune)+span-1 <= uint32(utf8.MaxRune) {
							b.addRange(a, end, baseRune)
							continue
						}
					}
				}
				return nil, false, nil
			}
			toObj, err := p.objectContext(ctx)
			if err != nil {
				return nil, false, err
			}
			switch v := toObj.(type) {
			case String:
				if len(v) == 2 {
					base := uint32(v[0])<<8 | uint32(v[1])
					lastCode := base + span - 1
					if lastCode <= 0xFFFF && (lastCode < 0xD800 || base > 0xDFFF) {
						b.addRange(a, end, rune(base))
						continue
					}
				} else if len(v) == 4 {
					hi := binary.BigEndian.Uint16(v[0:2])
					lo := binary.BigEndian.Uint16(v[2:4])
					if hi >= 0xD800 && hi <= 0xDBFF && lo >= 0xDC00 && lo <= 0xDFFF {
						baseRune := utf16.DecodeRune(rune(hi), rune(lo))
						if uint32(baseRune)+span-1 <= uint32(utf8.MaxRune) {
							b.addRange(a, end, baseRune)
							continue
						}
					}
				}
				return nil, false, nil
			case Array:
				if uint32(len(v)) != span {
					return nil, false, nil
				}
				for offset, elem := range v {
					str, ok := elem.(String)
					if !ok {
						return nil, false, nil
					}
					val, err := unicodeBytes(str)
					if err != nil {
						if errors.Is(err, errInvalidUnicodeSurrogate) {
							continue
						}
						return nil, false, err
					}
					cid := uint16(uint32(a) + uint32(offset))
					ch, n := utf8.DecodeRuneInString(val)
					if n == len(val) && n > 0 && utf8.ValidString(val) {
						b.addRange(cid, cid, ch)
					} else {
						b.addSpecial(cid, val)
					}
				}
			default:
				return nil, false, nil
			}
		}
		end := "endbfchar"
		if token == "beginbfrange" {
			end = "endbfrange"
		}
		if p.token() != end {
			return nil, false, p.fail("missing CMap block terminator")
		}
		previous = ""
	}
}

// loadCompactUnicodeCMapContext 按有界LRU加载预定义Unicode资源的紧凑区间表示，免展开为大map
// 入参: ctx 取消上下文, name 资源名称
// 返回: *compactUnicodeMap 只读紧凑映射表, error 读取或取消错误
func loadCompactUnicodeCMapContext(ctx context.Context, name Name) (*compactUnicodeMap, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cached, ok := predefinedCompactUnicodeMaps.get(name); ok {
		return cached, nil
	}
	data, file, err := cmapResource(name)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(file, "/pdf2unicode/") && !(strings.Contains(file, "/pdf2other/") && (strings.HasSuffix(string(name), "-UCS2") || strings.HasSuffix(string(name), "-UCS2C"))) {
		return nil, fmt.Errorf("CMap %s is not a Unicode mapping", name)
	}
	compact, fastOK, err := parseCompactUnicodeCMapFast(ctx, data)
	if err != nil {
		return nil, err
	}
	if !fastOK {
		full, err := loadUnicodeCMapContext(ctx, name, nil)
		if err != nil {
			return nil, err
		}
		compact = compactFromUnicodeMap(full)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return predefinedCompactUnicodeMaps.getOrPut(name, compact), nil
}

// get 查询缓存并命中时提升到队头
// 入参: key 缓存键
// 返回: V 缓存值, bool 是否命中
func (c *boundedCache[K, V]) get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero V
	if c.items == nil {
		return zero, false
	}
	node := c.items[key]
	if node == nil {
		return zero, false
	}
	c.moveToFront(node)
	return node.value, true
}

// getOrPut 查询已有缓存或插入新值，超容时淘汰最久未用条目
// 入参: key 缓存键, value 待存入值
// 返回: V 最终生效的只读共享值
func (c *boundedCache[K, V]) getOrPut(key K, value V) V {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[K]*boundedCacheNode[K, V], c.capacity)
	}
	if node := c.items[key]; node != nil {
		c.moveToFront(node)
		return node.value
	}
	node := &boundedCacheNode[K, V]{key: key, value: value}
	c.items[key] = node
	c.pushFront(node)
	for len(c.items) > c.capacity && c.tail != nil {
		evict := c.tail
		c.remove(evict)
		delete(c.items, evict.key)
	}
	return value
}

// pushFront 将新节点插入链表头部
// 入参: node 目标节点
func (c *boundedCache[K, V]) pushFront(node *boundedCacheNode[K, V]) {
	node.prev = nil
	node.next = c.head
	if c.head != nil {
		c.head.prev = node
	} else {
		c.tail = node
	}
	c.head = node
}

// remove 从链表摘除指定节点
// 入参: node 目标节点
func (c *boundedCache[K, V]) remove(node *boundedCacheNode[K, V]) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		c.head = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		c.tail = node.prev
	}
	node.prev, node.next = nil, nil
}

// moveToFront 将已存在节点移至链表头部
// 入参: node 目标节点
func (c *boundedCache[K, V]) moveToFront(node *boundedCacheNode[K, V]) {
	if c.head == node {
		return
	}
	c.remove(node)
	c.pushFront(node)
}

// len 返回映射覆盖的有效CID总数
// 返回: int 映射条目数
func (m *compactUnicodeMap) len() int {
	if m == nil {
		return 0
	}
	return m.count
}

// lookup 按二分查找返回指定CID对应的Unicode字符串
// 入参: cid 16位字符编号
// 返回: string Unicode文本, bool 是否命中
func (m *compactUnicodeMap) lookup(cid uint16) (string, bool) {
	if m == nil {
		return "", false
	}
	if len(m.special) != 0 {
		lo, hi := 0, len(m.special)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if m.special[mid].cid < cid {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < len(m.special) && m.special[lo].cid == cid {
			e := m.special[lo]
			return m.specialText[e.offset : e.offset+e.length], true
		}
	}
	lo, hi := 0, len(m.ranges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if m.ranges[mid].end < cid {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(m.ranges) && cid >= m.ranges[lo].start {
		r := m.ranges[lo]
		return string(r.startRune + rune(cid-r.start)), true
	}
	return "", false
}

// forEach 按CID顺序遍历全部映射，回调返回false提前终止
// 入参: fn 遍历回调函数
func (m *compactUnicodeMap) forEach(fn func(cid uint16, text string) bool) {
	if m == nil {
		return
	}
	for _, r := range m.ranges {
		for cid := uint32(r.start); cid <= uint32(r.end); cid++ {
			if !fn(uint16(cid), string(r.startRune+rune(cid-uint32(r.start)))) {
				return
			}
		}
	}
	for _, e := range m.special {
		if !fn(e.cid, m.specialText[e.offset:e.offset+e.length]) {
			return
		}
	}
}

// addRange 追加一个单码点连续区间，保持相邻可合并时即时压缩
// 入参: start 起始CID, end 结束CID, startRune 起始Unicode码点
func (b *compactUnicodeBuilder) addRange(start, end uint16, startRune rune) {
	b.seq++
	if n := len(b.ranges); n > 0 {
		last := &b.ranges[n-1]
		if b.lastWasRange && uint32(last.end)+1 == uint32(start) && last.startRune+rune(last.end-last.start)+1 == startRune {
			last.end = end
			last.seq = b.seq
			return
		}
		if start <= last.end {
			b.ordered = false
		}
	}
	b.ranges = append(b.ranges, compactRangeSeq{start: start, end: end, startRune: startRune, seq: b.seq})
	b.lastWasRange = true
}

// addSpecial 记录多字符或特例映射
// 入参: cid 字符编号, text Unicode字符串
func (b *compactUnicodeBuilder) addSpecial(cid uint16, text string) {
	b.seq++
	if b.special == nil {
		b.special = make(map[uint16]compactSpecialSeq)
	}
	b.special[cid] = compactSpecialSeq{cid: cid, text: text, seq: b.seq}
	b.lastWasRange = false
}

// build 生成无重叠、按CID升序排列的只读零指针紧凑映射表
// 返回: *compactUnicodeMap 紧凑映射表
func (b *compactUnicodeBuilder) build() *compactUnicodeMap {
	if !b.ordered && len(b.ranges) > 1 {
		b.resolveRangeOverlaps()
	}
	var special []compactUnicodeSpecial
	var specialText string
	if len(b.special) > 0 {
		special, specialText = b.reconcileSpecials()
	}
	merged := make([]compactUnicodeRange, 0, len(b.ranges))
	total := len(special)
	for _, r := range b.ranges {
		if n := len(merged); n > 0 {
			last := &merged[n-1]
			if uint32(last.end)+1 == uint32(r.start) && last.startRune+rune(last.end-last.start)+1 == r.startRune {
				last.end = r.end
				total += int(r.end-r.start) + 1
				continue
			}
		}
		merged = append(merged, compactUnicodeRange{start: r.start, end: r.end, startRune: r.startRune})
		total += int(r.end-r.start) + 1
	}
	return &compactUnicodeMap{
		ranges:      slices.Clip(merged),
		special:     slices.Clip(special),
		specialText: specialText,
		count:       total,
	}
}

// resolveRangeOverlaps 按后写覆盖前写语义O(N log N)排序并用扫描线大顶堆拆解重叠区间
func (b *compactUnicodeBuilder) resolveRangeOverlaps() {
	if isStrictlyDisjointOrdered(b.ranges) {
		return
	}
	slices.SortFunc(b.ranges, func(a, c compactRangeSeq) int {
		if a.start != c.start {
			return int(a.start) - int(c.start)
		}
		if a.seq > c.seq {
			return -1
		}
		if a.seq < c.seq {
			return 1
		}
		return 0
	})
	if isStrictlyDisjointOrdered(b.ranges) {
		return
	}
	items := b.ranges
	out := make([]compactRangeSeq, 0, len(items))
	var heapBuf []compactRangeSeq
	pushHeap := func(v compactRangeSeq) {
		heapBuf = append(heapBuf, v)
		idx := len(heapBuf) - 1
		for idx > 0 {
			parent := (idx - 1) >> 1
			if heapBuf[parent].seq >= heapBuf[idx].seq {
				break
			}
			heapBuf[parent], heapBuf[idx] = heapBuf[idx], heapBuf[parent]
			idx = parent
		}
	}
	popHeap := func() {
		last := len(heapBuf) - 1
		heapBuf[0] = heapBuf[last]
		heapBuf = heapBuf[:last]
		idx := 0
		for {
			left := idx*2 + 1
			if left >= last {
				break
			}
			best := left
			if right := left + 1; right < last && heapBuf[right].seq > heapBuf[left].seq {
				best = right
			}
			if heapBuf[idx].seq >= heapBuf[best].seq {
				break
			}
			heapBuf[idx], heapBuf[best] = heapBuf[best], heapBuf[idx]
			idx = best
		}
	}
	i := 0
	var curX int32
	for {
		if len(heapBuf) == 0 {
			if i >= len(items) {
				break
			}
			curX = int32(items[i].start)
		}
		for i < len(items) && int32(items[i].start) <= curX {
			pushHeap(items[i])
			i++
		}
		for len(heapBuf) > 0 && int32(heapBuf[0].end) < curX {
			popHeap()
		}
		if len(heapBuf) == 0 {
			continue
		}
		top := heapBuf[0]
		segEnd := int32(top.end)
		if i < len(items) && int32(items[i].start)-1 < segEnd {
			segEnd = int32(items[i].start) - 1
		}
		out = append(out, compactRangeSeq{
			start:     uint16(curX),
			end:       uint16(segEnd),
			startRune: top.startRune + rune(curX-int32(top.start)),
			seq:       top.seq,
		})
		curX = segEnd + 1
		if curX > 0xFFFF {
			break
		}
	}
	b.ranges = out
}

// reconcileSpecials 按写入序号双指针协调特例映射与有序无重叠区间，返回零指针有序特例索引表与聚合文本
// 返回: []compactUnicodeSpecial 零指针有序特例表, string 聚合特例文本
func (b *compactUnicodeBuilder) reconcileSpecials() ([]compactUnicodeSpecial, string) {
	specials := make([]compactSpecialSeq, 0, len(b.special))
	for _, sp := range b.special {
		specials = append(specials, sp)
	}
	slices.SortFunc(specials, func(a, c compactSpecialSeq) int {
		return int(a.cid) - int(c.cid)
	})
	var textBuf strings.Builder
	appendSpecial := func(kept []compactUnicodeSpecial, sp compactSpecialSeq) []compactUnicodeSpecial {
		off := uint32(textBuf.Len())
		textBuf.WriteString(sp.text)
		return append(kept, compactUnicodeSpecial{cid: sp.cid, offset: off, length: uint32(len(sp.text))})
	}
	if len(b.ranges) == 0 {
		out := make([]compactUnicodeSpecial, 0, len(specials))
		for _, sp := range specials {
			out = appendSpecial(out, sp)
		}
		return out, textBuf.String()
	}
	kept := make([]compactUnicodeSpecial, 0, len(specials))
	outRanges := make([]compactRangeSeq, 0, len(b.ranges))
	spIdx := 0
	for _, r := range b.ranges {
		for spIdx < len(specials) && specials[spIdx].cid < r.start {
			kept = appendSpecial(kept, specials[spIdx])
			spIdx++
		}
		curStart := int32(r.start)
		rEnd := int32(r.end)
		for spIdx < len(specials) && int32(specials[spIdx].cid) <= rEnd {
			sp := specials[spIdx]
			spIdx++
			if sp.seq < r.seq {
				continue
			}
			kept = appendSpecial(kept, sp)
			spCID := int32(sp.cid)
			if spCID > curStart {
				outRanges = append(outRanges, compactRangeSeq{
					start:     uint16(curStart),
					end:       uint16(spCID - 1),
					startRune: r.startRune + rune(curStart-int32(r.start)),
					seq:       r.seq,
				})
			}
			curStart = spCID + 1
		}
		if curStart <= rEnd {
			outRanges = append(outRanges, compactRangeSeq{
				start:     uint16(curStart),
				end:       r.end,
				startRune: r.startRune + rune(curStart-int32(r.start)),
				seq:       r.seq,
			})
		}
	}
	for spIdx < len(specials) {
		kept = appendSpecial(kept, specials[spIdx])
		spIdx++
	}
	b.ranges = outRanges
	return kept, textBuf.String()
}

// buildSpaceIndex 重建分桶索引、最小编码长度及大桶二级次字节索引，加速范围匹配与剪枝
// 入参: ctx 取消上下文
// 返回: error 取消错误
func (c *cidCMap) buildSpaceIndex(ctx context.Context) error {
	c.spaceByFirst = [256][]uint16{}
	c.spaceMinByFirst = [256]uint8{}
	c.spaceSingle = [256]uint16{}
	c.spaceSecondMask = nil
	c.spaceSecond = nil
	c.minSpace = 0
	if len(c.spaces) == 0 {
		return ctx.Err()
	}
	var counts [256]int
	total := 0
	for i, space := range c.spaces {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if c.minSpace == 0 || space.size < c.minSpace {
			c.minSpace = space.size
		}
		lo, hi := int(space.first[0]), int(space.last[0])
		total += hi - lo + 1
		for b := lo; b <= hi; b++ {
			counts[b]++
			if c.spaceMinByFirst[b] == 0 || space.size < c.spaceMinByFirst[b] {
				c.spaceMinByFirst[b] = space.size
			}
			if space.size == 1 && c.spaceSingle[b] == 0 {
				c.spaceSingle[b] = uint16(i + 1)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	backing := make([]uint16, total)
	offset := 0
	for b, n := range counts {
		if n > 0 {
			c.spaceByFirst[b] = backing[offset : offset : offset+n]
			offset += n
		}
	}
	for i, space := range c.spaces {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		idx := uint16(i)
		for b := int(space.first[0]); b <= int(space.last[0]); b++ {
			c.spaceByFirst[b] = append(c.spaceByFirst[b], idx)
		}
	}
	secondUsed := 0
	for b0, bucket := range c.spaceByFirst {
		if len(bucket) <= 16 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.spaceSecondMask == nil {
			c.spaceSecondMask = new([256][4]uint64)
		}
		var secCounts [256]int
		secTotal := 0
		for i, idx := range bucket {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			space := c.spaces[idx]
			if space.size < 2 {
				continue
			}
			lo, hi := int(space.first[1]), int(space.last[1])
			secTotal += hi - lo + 1
			for b1 := lo; b1 <= hi; b1++ {
				c.spaceSecondMask[b0][b1>>6] |= 1 << (b1 & 63)
				secCounts[b1]++
			}
		}
		if secTotal == 0 || secTotal > maxSpaceSecondBucketEntries-secondUsed {
			continue
		}
		if c.spaceSecond == nil {
			c.spaceSecond = make(map[byte]*cidSecondBucket)
		}
		secBacking := make([]uint16, secTotal)
		sb := &cidSecondBucket{}
		secOffset := 0
		for b1, n := range secCounts {
			if n > 0 {
				sb.bySecond[b1] = secBacking[secOffset : secOffset : secOffset+n]
				secOffset += n
			}
		}
		for i, idx := range bucket {
			if i&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			space := c.spaces[idx]
			if space.size < 2 {
				continue
			}
			for b1 := int(space.first[1]); b1 <= int(space.last[1]); b1++ {
				sb.bySecond[b1] = append(sb.bySecond[b1], idx)
			}
		}
		c.spaceSecond[byte(b0)] = sb
		secondUsed += secTotal
	}
	return ctx.Err()
}

// inherit 补齐基础映射的编码范围、字符集及书写方向
func (c *cidCMap) inherit() {
	if c.base == nil {
		return
	}
	c.recovered = c.recovered || c.base.recovered
	if len(c.base.spaces) != 0 {
		if len(c.spaces) == 0 {
			c.spaces = c.base.spaces
			c.spaceByFirst = c.base.spaceByFirst
			c.spaceMinByFirst = c.base.spaceMinByFirst
			c.spaceSingle = c.base.spaceSingle
			c.spaceSecondMask = c.base.spaceSecondMask
			c.spaceSecond = c.base.spaceSecond
			c.minSpace = c.base.minSpace
		} else {
			seen := make(map[cidCodeRange]struct{}, len(c.spaces)+len(c.base.spaces))
			merged := make([]cidCodeRange, 0, len(c.spaces)+len(c.base.spaces))
			for _, space := range c.spaces {
				if _, exists := seen[space]; !exists {
					seen[space] = struct{}{}
					merged = append(merged, space)
				}
			}
			for _, space := range c.base.spaces {
				if _, exists := seen[space]; !exists {
					seen[space] = struct{}{}
					merged = append(merged, space)
				}
			}
			c.spaces = merged
			_ = c.buildSpaceIndex(context.Background())
		}
	}
	if c.registry == "" {
		c.registry = c.base.registry
	}
	if c.ordering == "" {
		c.ordering = c.base.ordering
	}
	if !c.modeSet {
		c.vertical = c.base.vertical
	}
}

// nextContext 按编码范围取出字符并检查取消，防止大编码表长时间阻塞
// 入参: ctx 取消上下文, data 剩余字符串
// 返回: int 字节数, bool 是否有效字符码, error 取消错误
func (c *cidCMap) nextContext(ctx context.Context, data []byte) (int, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	return c.nextWithSteps(ctx, data, nil, 0)
}

// nextWithSteps 按一二级分桶与位图剪枝匹配字符码，长桶扫描周期性检查取消并可选累计步数上限
// 入参: ctx 取消上下文, data 剩余字符串, steps 累计步数计数器，可为空, limit 最大步数上限
// 返回: int 字节数, bool 是否有效字符码, error 超限或取消错误
func (c *cidCMap) nextWithSteps(ctx context.Context, data []byte, steps *int, limit int) (int, bool, error) {
	if len(data) == 0 {
		return 0, false, ctx.Err()
	}
	b0 := data[0]
	bucket := c.spaceByFirst[b0]
	if len(bucket) == 0 {
		if c.minSpace != 0 {
			return min(int(c.minSpace), len(data)), false, nil
		}
		return min(5, len(data)), false, nil
	}
	singleIdx := int(c.spaceSingle[b0]) - 1
	if len(data) == 1 {
		if singleIdx >= 0 {
			return 1, true, nil
		}
		return 1, false, nil
	}
	if c.spaceSecondMask != nil && len(bucket) > 16 {
		b1 := data[1]
		if c.spaceSecondMask[b0][b1>>6]&(1<<(b1&63)) == 0 {
			if singleIdx >= 0 {
				return 1, true, nil
			}
			return min(int(c.spaceMinByFirst[b0]), len(data)), false, nil
		}
		if sb := c.spaceSecond[b0]; sb != nil {
			sub := sb.bySecond[b1]
			length, longest := 5, -1
			for i, idx := range sub {
				if i&255 == 255 {
					if err := ctx.Err(); err != nil {
						return 0, false, err
					}
				}
				if singleIdx >= 0 && int(idx) > singleIdx {
					return 1, true, nil
				}
				if i > 0 && steps != nil {
					*steps++
					if *steps > limit {
						return 0, false, fmt.Errorf("%w: CID CMap reverse lookup limit exceeded", ErrStreamLimitExceeded)
					}
				}
				space := c.spaces[idx]
				size := int(space.size)
				matched := 2
				for matched < size && matched < len(data) && data[matched] >= space.first[matched] && data[matched] <= space.last[matched] {
					matched++
				}
				if matched == size {
					return matched, true, nil
				}
				if matched > longest || matched == longest && size < length {
					length, longest = size, matched
				}
			}
			if singleIdx >= 0 {
				return 1, true, nil
			}
			return min(length, len(data)), false, nil
		}
	}
	length, longest := 5, -1
	for i, idx := range bucket {
		if i&255 == 255 {
			if err := ctx.Err(); err != nil {
				return 0, false, err
			}
		}
		if i > 0 && steps != nil {
			*steps++
			if *steps > limit {
				return 0, false, fmt.Errorf("%w: CID CMap reverse lookup limit exceeded", ErrStreamLimitExceeded)
			}
		}
		space := c.spaces[idx]
		size := int(space.size)
		matched := 1
		for matched < size && matched < len(data) && data[matched] >= space.first[matched] && data[matched] <= space.last[matched] {
			matched++
		}
		if matched == size {
			return matched, true, nil
		}
		if matched > longest || matched == longest && size < length {
			length, longest = size, matched
		}
	}
	return min(length, len(data)), false, nil
}

// lookupValidated 单次二分完成CID范围有效性校验与查找，未定义字符回退notdef或CID零
// 入参: raw 字符码, valid 是否匹配编码范围
// 返回: uint16 字符标识, error 无效目标错误
func (c *cidCMap) lookupValidated(raw []byte, valid bool) (uint16, error) {
	if valid {
		code := uint64(len(raw))<<32 | codeNumber(raw)
		for current := c; current != nil; current = current.base {
			if entry := current.mappedRangeCode(code); entry != nil {
				if entry.invalid {
					return 0, fmt.Errorf("invalid CMap CID destination for character %x", raw)
				}
				return entry.cid + uint16(uint32(code)-uint32(entry.first)), nil
			}
		}
	}
	return c.undefined(raw), nil
}

// lookup 按派生优先规则查找CID，未定义字符使用notdef或CID零
// 入参: raw 字符码, valid 是否匹配编码范围
// 返回: uint16 字符标识
func (c *cidCMap) lookup(raw []byte, valid bool) uint16 {
	if valid {
		code := uint64(len(raw))<<32 | codeNumber(raw)
		for current := c; current != nil; current = current.base {
			if entry := current.mappedRangeCode(code); entry != nil {
				if entry.invalid {
					return 0
				}
				return entry.cid + uint16(uint32(code)-uint32(entry.first))
			}
		}
	}
	return c.undefined(raw)
}

// mapped 二分查找当前层的编码区间，重叠定义以后出现者为准
// 入参: raw 字符码
// 返回: uint16 字符标识, bool 是否存在映射
func (c *cidCMap) mapped(raw []byte) (uint16, bool) {
	code := uint64(len(raw))<<32 | codeNumber(raw)
	entry := c.mappedRangeCode(code)
	if entry == nil {
		return 0, false
	}
	if entry.invalid {
		return 0, true
	}
	return entry.cid + uint16(uint32(code)-uint32(entry.first)), true
}

// mappedRangeCode 无闭包二分查找规范化后的匹配范围，不将无效目标回退到父映射
// 入参: code 含字节长度前缀的规范化字符码
// 返回: *cidMappedRange 范围项，未匹配时为空
func (c *cidCMap) mappedRangeCode(code uint64) *cidMappedRange {
	ranges := c.ranges
	lo, hi := 0, len(ranges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if ranges[mid].last < code {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(ranges) && ranges[lo].first <= code {
		return &ranges[lo]
	}
	return nil
}

// mappedRange 二分查找规范化后的匹配范围，不将无效目标回退到父映射
// 入参: raw 原始字符码
// 返回: *cidMappedRange 范围项，未匹配时为空
func (c *cidCMap) mappedRange(raw []byte) *cidMappedRange {
	return c.mappedRangeCode(uint64(len(raw))<<32 | codeNumber(raw))
}

// validateCode 拒绝实际使用的无效CID范围，未引用的异常条目不影响已知字形
// 入参: raw 字符码, valid 是否匹配编码范围
// 返回: error 无效目标错误
func (c *cidCMap) validateCode(raw []byte, valid bool) error {
	if valid {
		code := uint64(len(raw))<<32 | codeNumber(raw)
		for current := c; current != nil; current = current.base {
			if entry := current.mappedRangeCode(code); entry != nil {
				if entry.invalid {
					return fmt.Errorf("invalid CMap CID destination for character %x", raw)
				}
				return nil
			}
		}
	}
	return nil
}

// characterCodes 反查指定CID的最优有效字符码并跳过已显式覆写的字符码
// 入参: ctx 取消上下文, cids 升序排列的字符标识, skip 需跳过的显式Unicode映射，可为空
// 返回: []string 确定顺序的最优字符码, error 超限或取消错误
func (c *cidCMap) characterCodes(ctx context.Context, cids []uint16, skip UnicodeMap) ([]string, error) {
	if len(cids) == 0 {
		return nil, ctx.Err()
	}
	dup := false
	for i := 1; i < len(cids); i++ {
		if cids[i] == cids[i-1] {
			dup = true
			break
		}
	}
	if dup {
		cids = slices.Compact(slices.Clone(cids))
	}
	var validFirst [5][256]bool
	for _, space := range c.spaces {
		if space.size >= 1 && space.size <= 4 {
			for b := int(space.first[0]); b <= int(space.last[0]); b++ {
				validFirst[space.size][b] = true
			}
		}
	}
	best := make(map[uint16]uint64, min(len(cids), 256))
	var worstBest uint64
	steps := 0
	var layerCIDs []uint16
	var layerDone []bool
	for current := c; current != nil; current = current.base {
		if len(current.ranges) == 0 {
			continue
		}
		minFirst := current.ranges[0].first
		if len(best) == len(cids) && worstBest <= minFirst {
			continue
		}
		layerCIDs = layerCIDs[:0]
		if len(best) == 0 {
			layerCIDs = append(layerCIDs, cids...)
		} else {
			for _, cid := range cids {
				if prev, ok := best[cid]; !ok || minFirst < prev {
					layerCIDs = append(layerCIDs, cid)
				}
			}
		}
		if len(layerCIDs) == 0 {
			continue
		}
		if cap(layerDone) < len(layerCIDs) {
			layerDone = make([]bool, len(layerCIDs))
		} else {
			layerDone = layerDone[:len(layerCIDs)]
			clear(layerDone)
		}
		doneCount := 0
		improved := false
		for _, entry := range current.ranges {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if entry.invalid {
				continue
			}
			if len(best) == len(cids) && entry.first >= worstBest {
				break
			}
			size := int(entry.first >> 32)
			if size < 1 || size > 4 {
				continue
			}
			shift := uint((size - 1) * 8)
			firstB0, lastB0 := int(byte(entry.first>>shift)), int(byte(entry.last>>shift))
			hasValidFirst := false
			for b := firstB0; b <= lastB0; b++ {
				if validFirst[size][b] {
					hasValidFirst = true
					break
				}
			}
			if !hasValidFirst {
				continue
			}
			start, _ := slices.BinarySearch(layerCIDs, entry.cid)
			last := uint64(entry.cid) + entry.last - entry.first
			for idx := start; idx < len(layerCIDs); idx++ {
				cid := layerCIDs[idx]
				if uint64(cid) > last {
					break
				}
				if layerDone[idx] {
					continue
				}
				code := entry.first + uint64(cid-entry.cid)
				if prev, ok := best[cid]; ok && code >= prev {
					layerDone[idx] = true
					doneCount++
					continue
				}
				if steps&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				steps++
				if steps > maxCIDReverseSteps {
					return nil, fmt.Errorf("%w: CID CMap reverse lookup limit exceeded", ErrStreamLimitExceeded)
				}
				if !validFirst[size][byte(code>>shift)] {
					continue
				}
				var raw [4]byte
				for i := 0; i < size; i++ {
					raw[size-i-1] = byte(code >> (i * 8))
				}
				data := raw[:size]
				if len(skip) != 0 {
					if _, overridden := skip[string(data)]; overridden {
						continue
					}
				}
				n, valid, err := c.nextWithSteps(ctx, data, &steps, maxCIDReverseSteps)
				if err != nil {
					return nil, err
				}
				if valid && n == size && c.validateCode(data, true) == nil && c.lookup(data, true) == cid {
					_, existed := best[cid]
					best[cid] = code
					improved = true
					layerDone[idx] = true
					doneCount++
					if !existed && len(best) == len(cids) {
						worstBest = 0
						for _, found := range best {
							if found > worstBest {
								worstBest = found
							}
						}
					}
				}
			}
			if doneCount > 0 && doneCount*2 >= len(layerCIDs) {
				kept := 0
				for i, cid := range layerCIDs {
					if !layerDone[i] {
						layerCIDs[kept] = cid
						kept++
					}
				}
				layerCIDs = layerCIDs[:kept]
				if len(layerCIDs) == 0 {
					break
				}
				layerDone = layerDone[:kept]
				clear(layerDone)
				doneCount = 0
			}
		}
		if improved && len(best) == len(cids) {
			worstBest = 0
			for _, found := range best {
				if found > worstBest {
					worstBest = found
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	codes := make([]string, 0, len(best))
	for _, cid := range cids {
		code, ok := best[cid]
		if !ok {
			continue
		}
		var raw [4]byte
		size := int(code >> 32)
		for i := 0; i < size; i++ {
			raw[size-i-1] = byte(code >> (i * 8))
		}
		codes = append(codes, string(raw[:size]))
	}
	return codes, nil
}

// undefined 二分查找未定义字符的替代标识，合并链仅查询一次
// 入参: raw 字符码
// 返回: uint16 替代标识，未提供时为零
func (c *cidCMap) undefined(raw []byte) uint16 {
	code := uint64(len(raw))<<32 | codeNumber(raw)
	for current := c; current != nil; current = current.base {
		index := sort.Search(len(current.notdef), func(i int) bool { return current.notdef[i].last >= code })
		if index < len(current.notdef) && current.notdef[index].first <= code {
			return current.notdef[index].cid
		}
		if current.notdefFlat {
			break
		}
	}
	return 0
}

// readCIDCMapContext 读取文档编码并沿用本次上下文解析继承流
// 入参: ctx 取消上下文, object 编码对象
// 返回: *cidCMap 完整映射, error 解析、环路、超限或取消错误
func (r *Reader) readCIDCMapContext(ctx context.Context, object Object) (*cidCMap, error) {
	var owned []*cidCMap
	mapping, _, err := r.readCIDCMapChainContext(ctx, object, nil, nil, 0, &cidCMapBudget{}, &owned)
	if err != nil {
		return nil, err
	}
	if len(owned) != 0 {
		if err := finalizeCIDCMapChain(ctx, mapping, owned); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return mapping, nil
}

// readCIDCMapChainContext 在共享预算内递归解析CID CMap流继承链，不在中间层重复拼接编码范围
// 入参: ctx 取消上下文, object 编码对象, activeRefs 当前流引用继承链, activeStreams 当前流指针继承链, depth 当前流继承深度, budget 跨继承链条目预算, owned 本次新建流节点列表
// 返回: *cidCMap 当前层映射, bool 当前层或基底是否含编码范围, error 解析、环路、超限或取消错误
func (r *Reader) readCIDCMapChainContext(ctx context.Context, object Object, activeRefs map[Reference]bool, activeStreams map[*Stream]bool, depth int, budget *cidCMapBudget, owned *[]*cidCMap) (*cidCMap, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	ref, err := r.resolveIndirectReference(object)
	if err != nil {
		return nil, false, err
	}
	if ref != (Reference{}) && activeRefs[ref] {
		return nil, false, fmt.Errorf("cyclic CMap stream inheritance")
	}
	value, err := r.Resolve(object)
	if err != nil {
		return nil, false, err
	}
	if name, ok := value.(Name); ok {
		loaded, err := loadCIDCMapContext(ctx, name, nil)
		if err != nil {
			return nil, false, err
		}
		if err := addCIDCMapBudget(loaded, budget); err != nil {
			return nil, false, err
		}
		return loaded, len(loaded.spaces) > 0, nil
	}
	stream, ok := value.(*Stream)
	if !ok || stream == nil {
		return nil, false, fmt.Errorf("invalid composite font encoding")
	}
	if activeStreams[stream] {
		return nil, false, fmt.Errorf("cyclic CMap stream inheritance")
	}
	if depth >= maxCMapStreamDepth {
		return nil, false, fmt.Errorf("%w: CMap stream inheritance depth limit exceeded", ErrStreamLimitExceeded)
	}
	if activeRefs == nil {
		activeRefs = map[Reference]bool{}
	}
	if activeStreams == nil {
		activeStreams = map[*Stream]bool{}
	}
	if ref != (Reference{}) {
		activeRefs[ref] = true
		defer delete(activeRefs, ref)
	}
	activeStreams[stream] = true
	defer delete(activeStreams, stream)
	pooled, data, err := r.decodeStreamPooled(ctx, stream)
	if err != nil {
		return nil, false, err
	}
	mapping, err := parseCIDCMapBudgetIndexContext(ctx, data, r.warning, budget, false)
	releaseStreamBuffer(pooled)
	if err != nil {
		return nil, false, err
	}
	useRaw := stream.Dictionary["UseCMap"]
	base, err := r.Resolve(useRaw)
	if err != nil {
		return nil, false, err
	}
	var next Object
	if base != nil {
		next = useRaw
	} else if mapping.use != "" {
		next = mapping.use
	}
	baseHasSpace := false
	if next != nil {
		mapping.base, baseHasSpace, err = r.readCIDCMapChainContext(ctx, next, activeRefs, activeStreams, depth+1, budget, owned)
		if err != nil {
			return nil, false, err
		}
	}
	if mode, err := r.Resolve(stream.Dictionary["WMode"]); err != nil {
		return nil, false, err
	} else if mode != nil {
		if mode != Integer(0) && mode != Integer(1) {
			return nil, false, fmt.Errorf("invalid CMap writing mode")
		}
		mapping.vertical, mapping.modeSet = mode == Integer(1), true
	}
	if mapping.base != nil {
		mapping.recovered = mapping.recovered || mapping.base.recovered
		if mapping.registry == "" {
			mapping.registry = mapping.base.registry
		}
		if mapping.ordering == "" {
			mapping.ordering = mapping.base.ordering
		}
		if !mapping.modeSet {
			mapping.vertical = mapping.base.vertical
		}
	}
	hasSpace := len(mapping.spaces) > 0 || baseHasSpace
	if !hasSpace {
		return nil, false, fmt.Errorf("missing CMap codespace")
	}
	*owned = append(*owned, mapping)
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return mapping, true, nil
}

// readUnicodeCMapContext 读取独立Unicode映射，流继承及合并均检查取消与安全上限
// 入参: ctx 取消上下文, object 映射对象, activeRefs 当前流引用继承链, activeStreams 当前流指针继承链, depth 当前流继承深度
// 返回: UnicodeMap 完整映射, error 解析、环路、超限或取消错误
func (r *Reader) readUnicodeCMapContext(ctx context.Context, object Object, activeRefs map[Reference]bool, activeStreams map[*Stream]bool, depth int) (UnicodeMap, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ref, err := r.resolveIndirectReference(object)
	if err != nil {
		return nil, err
	}
	if ref != (Reference{}) && activeRefs[ref] {
		return nil, fmt.Errorf("cyclic ToUnicode stream inheritance")
	}
	value, err := r.Resolve(object)
	if err != nil || value == nil {
		return nil, err
	}
	if name, ok := value.(Name); ok {
		mapping, err := loadUnicodeCMapContext(ctx, name, nil)
		if err != nil {
			return nil, err
		}
		result := make(UnicodeMap, len(mapping))
		if _, err := copyUnicodeMapContext(ctx, result, mapping); err != nil {
			return nil, err
		}
		return result, nil
	}
	stream, ok := value.(*Stream)
	if !ok || stream == nil {
		return nil, fmt.Errorf("invalid ToUnicode")
	}
	if activeStreams[stream] {
		return nil, fmt.Errorf("cyclic ToUnicode stream inheritance")
	}
	if depth >= maxCMapStreamDepth {
		return nil, fmt.Errorf("%w: ToUnicode stream inheritance depth limit exceeded", ErrStreamLimitExceeded)
	}
	if activeRefs == nil {
		activeRefs = map[Reference]bool{}
	}
	if activeStreams == nil {
		activeStreams = map[*Stream]bool{}
	}
	if ref != (Reference{}) {
		activeRefs[ref] = true
		defer delete(activeRefs, ref)
	}
	activeStreams[stream] = true
	defer delete(activeStreams, stream)
	useRaw := stream.Dictionary["UseCMap"]
	base, err := r.Resolve(useRaw)
	if err != nil {
		return nil, err
	}
	var mapping UnicodeMap
	var baseStreamName Name
	if base != nil {
		if baseStream, ok := base.(*Stream); ok && baseStream != nil {
			nameVal, err := r.Resolve(baseStream.Dictionary["CMapName"])
			if err != nil {
				return nil, err
			}
			if name, ok := nameVal.(Name); ok {
				baseStreamName = name
			}
		}
		mapping, err = r.readUnicodeCMapContext(ctx, useRaw, activeRefs, activeStreams, depth+1)
		if err != nil {
			return nil, err
		}
	} else {
		mapping = UnicodeMap{}
	}
	pooled, data, err := r.decodeStreamPooled(ctx, stream)
	if err != nil {
		return nil, err
	}
	err = parseUnicodeMapIntoContext(ctx, mapping, data, nil, baseStreamName)
	releaseStreamBuffer(pooled)
	if err != nil {
		return nil, err
	}
	return mapping, nil
}

// mappedCID 检查原始字符码在编码范围内是否映射到有效非零CID，不回退未定义替代
// 入参: ctx 取消上下文, raw 原始字符码
// 返回: uint16 有效非零CID, bool 是否存在有效映射, error 取消错误
func (c *cidCMap) mappedCID(ctx context.Context, raw []byte) (uint16, bool, error) {
	n, valid, err := c.nextContext(ctx, raw)
	if err != nil || !valid || n != len(raw) {
		return 0, false, err
	}
	for current := c; current != nil; current = current.base {
		if cid, found := current.mapped(raw); found {
			return cid, cid != 0, nil
		}
	}
	return 0, false, nil
}

// walkValidCIDs 按派生优先顺序遍历有效非零CID对应的合法字符码，跳过被子层覆盖或超出编码范围的条目
// 入参: ctx 取消上下文, validCIDs 升序有效CID列表（nil表示使用1至maxCID连续区间）, maxCID 连续有效CID上界, fn 回调函数
// 返回: error 回调或取消错误
func (c *cidCMap) walkValidCIDs(ctx context.Context, validCIDs []uint16, maxCID uint16, fn func(raw []byte, cid uint16) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if validCIDs != nil && len(validCIDs) == 0 || validCIDs == nil && maxCID == 0 {
		return nil
	}
	var validFirst [5][256]bool
	for _, space := range c.spaces {
		if space.size >= 1 && space.size <= 4 {
			for b := int(space.first[0]); b <= int(space.last[0]); b++ {
				validFirst[space.size][b] = true
			}
		}
	}
	var upper []*cidCMap
	steps := 0
	for current := c; current != nil; current = current.base {
		for _, entry := range current.ranges {
			if steps&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			steps++
			if entry.invalid {
				continue
			}
			size := int(entry.first >> 32)
			if size < 1 || size > 4 {
				continue
			}
			shift := uint((size - 1) * 8)
			firstB0, lastB0 := int(byte(entry.first>>shift)), int(byte(entry.last>>shift))
			hasValidFirst := false
			for b := firstB0; b <= lastB0; b++ {
				if validFirst[size][b] {
					hasValidFirst = true
					break
				}
			}
			if !hasValidFirst {
				continue
			}
			entryStart := uint32(entry.cid)
			entryEnd := entryStart + uint32(entry.last-entry.first)
			emit := func(cid uint16) error {
				if steps&255 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				steps++
				code := entry.first + uint64(cid-entry.cid)
				if !validFirst[size][byte(code>>shift)] {
					return nil
				}
				var rawBuf [4]byte
				for i := 0; i < size; i++ {
					rawBuf[size-i-1] = byte(code >> (i * 8))
				}
				raw := rawBuf[:size]
				for _, parent := range upper {
					if parent.mappedRange(raw) != nil {
						return nil
					}
				}
				n, valid, err := c.nextContext(ctx, raw)
				if err != nil || !valid || n != size {
					return err
				}
				return fn(raw, cid)
			}
			if validCIDs != nil {
				start, _ := slices.BinarySearch(validCIDs, max(entry.cid, 1))
				for idx := start; idx < len(validCIDs); idx++ {
					cid := validCIDs[idx]
					if uint32(cid) > entryEnd {
						break
					}
					if err := emit(cid); err != nil {
						return err
					}
				}
			} else {
				lo := max(entryStart, 1)
				hi := min(entryEnd, uint32(maxCID))
				for cid := lo; cid <= hi; cid++ {
					if err := emit(uint16(cid)); err != nil {
						return err
					}
				}
			}
		}
		upper = append(upper, current)
	}
	return ctx.Err()
}
