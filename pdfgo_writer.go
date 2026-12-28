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
	"bufio"
	"bytes"
	"cmp"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/xiaoqidun/gfxgo"
)

// 流式PDF写出器的结构与缓冲参数
const (
	streamPagesTreeDegree = 64
	streamObjStmBatchSize = 512
	streamObjStmMaxBytes  = 512 << 10
	streamBufferBytes     = 256 << 10
)

// 交叉引用流条目类型常量
const (
	streamXRefFree       uint8 = 0
	streamXRefNormal     uint8 = 1
	streamXRefCompressed uint8 = 2
	streamXRefPending    uint8 = 3
)

// pdfDigits200 预计算00..99两位十进制字符查找表以加速整数与定点小数直写
const pdfDigits200 = "00010203040506070809101112131415161718192021222324252627282930313233343536373839404142434445464748495051525354555657585960616263646566676869707172737475767778798081828384858687888990919293949596979899"

// streamPDFHeader 为PDF 1.7标准文件头与二进制标记注释
var streamPDFHeader = []byte("%PDF-1.7\n%\xE2\xE3\xCF\xD3\n")

// streamPDF20Header 为PDF 2.0标准文件头与二进制标记注释
var streamPDF20Header = []byte("%PDF-2.0\n%\xE2\xE3\xCF\xD3\n")

// streamEndMarker 为PDF流对象结束标记
var streamEndMarker = []byte("\nendstream\nendobj\n")

// pdfNameEscapeTable 预计算PDF名称对象需要#XX十六进制转义的字节集合
var pdfNameEscapeTable = func() [256]bool {
	var t [256]bool
	for i := range 256 {
		c := byte(i)
		if c < 0x21 || c > 0x7E || c == '#' || c == '/' || c == '%' || c == '(' || c == ')' || c == '<' || c == '>' || c == '[' || c == ']' || c == '{' || c == '}' {
			t[i] = true
		}
	}
	return t
}()

// pdfStringEscapeTable 预计算PDF字面量字符串需要反斜杠转义的映射表，0表示无需转义
var pdfStringEscapeTable = [256]byte{
	'\\': '\\',
	'(':  '(',
	')':  ')',
	'\n': 'n',
	'\r': 'r',
	'\t': 't',
	'\b': 'b',
	'\f': 'f',
}

// pdfPow10Float 预计算0..9位小数对应的精确浮点十进制缩放因子
var pdfPow10Float = [10]float64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9}

// pdfPow10Uint 预计算0..9位小数对应的整数十进制缩放因子
var pdfPow10Uint = [10]uint64{1, 10, 100, 1000, 10000, 100000, 1000000, 10000000, 100000000, 1000000000}

// flateScratchPool 复用无外部目标切片时的临时压缩输出缓冲，避免重复扩容与过度预分配
var flateScratchPool sync.Pool

// flateSliceWriterPool 复用CompressFlateInto借用的sliceWriter句柄以实现复用切片时的零分配压缩
var flateSliceWriterPool sync.Pool

// StreamWriterOptions 配置底层流式PDF写出器的页面树、压缩、加密与交叉引用格式
type StreamWriterOptions struct {
	PageCount        int
	PagesMediaBox    Array
	PagesResources   Reference
	Compress         *bool
	CompressionLevel int
	LegacyXRef       bool
	Encryption       *EncryptionOptions
}

// StreamBatchItem 描述批量并发压缩并按序写出的单个PDF流对象
type StreamBatchItem struct {
	Ref           Reference
	Dict          Dictionary
	Data          []byte
	AllowCompress bool
}

// StreamWriter 提供支持平衡页面树、对象流分批压缩与预测器交叉引用流的PDF流式写出器，默认PDF 1.7（AES-256加密时输出PDF 2.0）
type StreamWriter struct {
	ctx            context.Context
	out            *bufio.Writer
	pos            int64
	err            error
	finished       bool
	compress       bool
	compressLevel  int
	legacyXRef     bool
	enc            *pdfEncryptionState
	xrefMu         sync.Mutex
	xref           []streamXRefEntry
	catalogRef     Reference
	pagesRootRef   Reference
	pagesMediaBox  Array
	pagesResources Reference
	pageCount      int
	pageRefs       []Reference
	pageParents    []Reference
	pageTreeNodes  []streamPageTreeNode
	objStmNums     []int
	objStmOffsets  []int
	objStmHeader   bytes.Buffer
	objStmBody     bytes.Buffer
	scratchBuf     bytes.Buffer
	zlibBuf        bytes.Buffer
	zlibWriter     *gfxgo.ZlibWriter
	dedupStreams   map[[32]byte]Reference
}

// sliceWriter 将压缩输出零拷贝追加到目标字节切片
type sliceWriter struct {
	buf []byte
}

// streamOutputWriter 在写出分块前后检查Context取消，保留底层IO错误
type streamOutputWriter struct {
	ctx    context.Context
	writer io.Writer
}

// streamXRefEntry 记录单个间接对象的交叉引用定位信息
type streamXRefEntry struct {
	kind   uint8
	field2 uint64
	field3 uint32
}

// streamPageTreeNode 保存64叉平衡页面树中的内部节点信息
type streamPageTreeNode struct {
	ref    Reference
	parent Reference
	kids   []Reference
	count  int
}

// streamDedupKey 计算流字典（排除Length）与载荷字节的SHA-256内容去重指纹
// 入参: dict 流字典, data 流字节, preencoded 是否已预编码
// 返回: [32]byte 去重内容哈希
func streamDedupKey(dict Dictionary, data []byte, preencoded bool) [32]byte {
	h := sha256.New()
	if preencoded {
		_, _ = h.Write([]byte{'P'})
	} else {
		_, _ = h.Write([]byte{'R'})
	}
	hashStreamDictForDedup(h, dict)
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(data)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(data)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

// hashStreamDictForDedup 确定性序列化流字典（忽略Length）写入SHA-256哈希器并统一写入结尾分隔符
// 入参: h 哈希器, dict 流字典
func hashStreamDictForDedup(h hash.Hash, dict Dictionary) {
	var keyBuf [16]Name
	keys := keyBuf[:0]
	for k := range dict {
		if k == "Length" {
			continue
		}
		keys = append(keys, k)
	}
	sortNames(keys)
	var scratchBuf [256]byte
	scratch := scratchBuf[:0]
	for _, k := range keys {
		scratch = scratch[:0]
		scratch = AppendObject(scratch, k)
		scratch = append(scratch, ' ')
		scratch = AppendObject(scratch, dict[k])
		scratch = append(scratch, '\n')
		_, _ = h.Write(scratch)
	}
	var end [1]byte
	_, _ = h.Write(end[:])
}

// NewStreamWriter 创建PDF流式写出器并预分配目录、平衡页面树及全部页面引用，默认PDF 1.7（AES-256加密时输出PDF 2.0）
// 入参: ctx 取消上下文, writer 目标输出流, opts 写出配置
// 返回: *StreamWriter 流式写出器, error 参数、写入或取消错误
func NewStreamWriter(ctx context.Context, writer io.Writer, opts StreamWriterOptions) (*StreamWriter, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if writer == nil {
		return nil, fmt.Errorf("missing output writer")
	}
	if opts.PageCount < 0 {
		return nil, fmt.Errorf("invalid PDF page count %d", opts.PageCount)
	}
	var enc *pdfEncryptionState
	if opts.Encryption != nil {
		var err error
		enc, err = buildStandardEncryption(opts.Encryption)
		if err != nil {
			return nil, err
		}
	}
	compress := true
	if opts.Compress != nil {
		compress = *opts.Compress
	}
	level := opts.CompressionLevel
	if level == 0 || level < zlib.HuffmanOnly || level > zlib.BestCompression {
		level = zlib.DefaultCompression
	}
	xrefCap := max(16, opts.PageCount*3+16)
	xref := make([]streamXRefEntry, 1, xrefCap)
	xref[0] = streamXRefEntry{kind: streamXRefFree, field2: 0, field3: 65535}
	sw := &StreamWriter{
		ctx:            ctx,
		out:            acquireOutputBufioWriter(streamOutputWriter{ctx: ctx, writer: writer}),
		compress:       compress,
		compressLevel:  level,
		legacyXRef:     opts.LegacyXRef,
		enc:            enc,
		xref:           xref,
		pagesMediaBox:  opts.PagesMediaBox,
		pagesResources: opts.PagesResources,
		pageCount:      opts.PageCount,
		objStmNums:     make([]int, 0, streamObjStmBatchSize),
		objStmOffsets:  make([]int, 0, streamObjStmBatchSize),
	}
	sw.catalogRef = sw.AllocRef()
	sw.pagesRootRef = sw.AllocRef()
	sw.initPageTree(opts.PageCount)
	header := streamPDFHeader
	if enc != nil && enc.pdfVersion == "2.0" {
		header = streamPDF20Header
	}
	if err := sw.writeRaw(header); err != nil {
		sw.releaseResources()
		return nil, err
	}
	return sw, nil
}

// CompressFlate 复用zlib写入器与缓冲区压缩PDF流数据并返回独立切片副本
// zw为nil时使用gfxgo高速池化编码器并返回nil；传入非nil时复用调用方写入器并原样返回
// 入参: zw 可复用zlib写入器（为nil时走内部池）, buf 可复用临时缓冲（可为nil）, level zlib压缩级别, data 原始字节
// 返回: []byte 压缩后的独立副本, *zlib.Writer 调用方传入的写入器或nil, error 压缩错误
func CompressFlate(zw *zlib.Writer, buf *bytes.Buffer, level int, data []byte) ([]byte, *zlib.Writer, error) {
	level = normalizeFlateLevel(level)
	if zw == nil && buf == nil {
		out, err := CompressFlateInto(nil, level, data)
		return out, nil, err
	}
	if zw == nil {
		buf.Reset()
		if est := estimateCompressedCapacity(len(data)); buf.Cap() < est {
			buf.Grow(est)
		}
		lvl := gfxFlateLevel(level)
		gzw := gfxgo.AcquireZlibWriter(buf, lvl)
		_, writeErr := gzw.Write(data)
		closeErr := gzw.Close()
		gfxgo.ReleaseZlibWriter(gzw)
		if writeErr != nil {
			return nil, nil, writeErr
		}
		if closeErr != nil {
			return nil, nil, closeErr
		}
		out := make([]byte, buf.Len())
		copy(out, buf.Bytes())
		return out, nil, nil
	}
	ownBuf := buf == nil
	if ownBuf {
		buf = &bytes.Buffer{}
		if est := estimateCompressedCapacity(len(data)); est > 0 {
			buf.Grow(est)
		}
	} else {
		buf.Reset()
	}
	zw.Reset(buf)
	if _, err := zw.Write(data); err != nil {
		return nil, zw, err
	}
	if err := zw.Close(); err != nil {
		return nil, zw, err
	}
	var out []byte
	if ownBuf {
		out = buf.Bytes()
	} else {
		out = make([]byte, buf.Len())
		copy(out, buf.Bytes())
	}
	return out, zw, nil
}

// CompressFlateInto 使用gfxgo无锁池化zlib编码器将原始数据压缩为标准RFC 1950 PDF FlateDecode字节并追加到目标切片
// 入参: dst 可复用目标切片（新数据追加在len(dst)之后）, level zlib压缩级别, data 原始字节
// 返回: []byte 追加压缩数据后的切片, error 压缩错误
func CompressFlateInto(dst []byte, level int, data []byte) ([]byte, error) {
	lvl := gfxFlateLevel(normalizeFlateLevel(level))
	if dst == nil {
		var scratch *sliceWriter
		if v := flateScratchPool.Get(); v != nil {
			scratch = v.(*sliceWriter)
			scratch.buf = scratch.buf[:0]
		} else {
			scratch = &sliceWriter{buf: make([]byte, 0, 512)}
		}
		zw := gfxgo.AcquireZlibWriter(scratch, lvl)
		_, writeErr := zw.Write(data)
		closeErr := zw.Close()
		gfxgo.ReleaseZlibWriter(zw)
		if writeErr != nil || closeErr != nil {
			if cap(scratch.buf) <= 256<<10 {
				scratch.buf = scratch.buf[:0]
				flateScratchPool.Put(scratch)
			}
			if writeErr != nil {
				return nil, writeErr
			}
			return nil, closeErr
		}
		out := make([]byte, len(scratch.buf))
		copy(out, scratch.buf)
		if cap(scratch.buf) <= 256<<10 {
			scratch.buf = scratch.buf[:0]
			flateScratchPool.Put(scratch)
		}
		return out, nil
	}
	var sw *sliceWriter
	if v := flateSliceWriterPool.Get(); v != nil {
		sw = v.(*sliceWriter)
		sw.buf = dst
	} else {
		sw = &sliceWriter{buf: dst}
	}
	zw := gfxgo.AcquireZlibWriter(sw, lvl)
	_, writeErr := zw.Write(data)
	closeErr := zw.Close()
	gfxgo.ReleaseZlibWriter(zw)
	out := sw.buf
	sw.buf = nil
	flateSliceWriterPool.Put(sw)
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

// AppendObject 按ISO 32000-2语法将任意PDF对象序列化并追加到目标字节切片
// 入参: dst 目标切片, obj PDF对象
// 返回: []byte 追加后的切片
func AppendObject(dst []byte, obj Object) []byte {
	switch v := obj.(type) {
	case nil:
		return append(dst, "null"...)
	case Boolean:
		if v {
			return append(dst, "true"...)
		}
		return append(dst, "false"...)
	case Integer:
		return strconv.AppendInt(dst, int64(v), 10)
	case Real:
		fv := float64(v)
		if fv != 0 && math.Abs(fv) < 1e-4 && math.Abs(fv) >= 1e-12 {
			return AppendNumber(dst, fv, -1)
		}
		return AppendNumber(dst, fv, 6)
	case Name:
		return AppendName(dst, string(v))
	case String:
		return AppendString(dst, []byte(v))
	case Reference:
		dst = strconv.AppendInt(dst, v.Number, 10)
		dst = append(dst, ' ')
		dst = strconv.AppendInt(dst, v.Generation, 10)
		return append(dst, " R"...)
	case Array:
		dst = append(dst, '[')
		for i, item := range v {
			if i > 0 && serializedObjectNeedsLeadingSpace(item) {
				dst = append(dst, ' ')
			}
			dst = AppendObject(dst, item)
		}
		return append(dst, ']')
	case Dictionary:
		var keyBuf [16]Name
		keys := keyBuf[:0]
		if len(v) > len(keyBuf) {
			keys = make([]Name, 0, len(v))
		}
		for k := range v {
			keys = append(keys, k)
		}
		sortNames(keys)
		dst = append(dst, '<', '<')
		for _, k := range keys {
			dst = AppendName(dst, string(k))
			val := v[k]
			if serializedObjectNeedsLeadingSpace(val) {
				dst = append(dst, ' ')
			}
			dst = AppendObject(dst, val)
		}
		return append(dst, '>', '>')
	default:
		return append(dst, "null"...)
	}
}

// AppendName 按PDF名称转义规则序列化名称对象并按安全段批量追加到目标字节切片
// 入参: dst 目标切片, name 名称文本
// 返回: []byte 追加后的切片
func AppendName(dst []byte, name string) []byte {
	dst = append(dst, '/')
	last := 0
	for i := 0; i < len(name); i++ {
		c := name[i]
		if pdfNameEscapeTable[c] {
			if i > last {
				dst = append(dst, name[last:i]...)
			}
			const hex = "0123456789ABCDEF"
			dst = append(dst, '#', hex[c>>4], hex[c&0x0F])
			last = i + 1
		}
	}
	if last < len(name) {
		dst = append(dst, name[last:]...)
	}
	return dst
}

// AppendString 按PDF字面量字符串规则转义原始字节并按安全段批量追加到目标字节切片
// 入参: dst 目标切片, data 原始字节
// 返回: []byte 追加后的切片
func AppendString(dst []byte, data []byte) []byte {
	dst = append(dst, '(')
	last := 0
	for i, c := range data {
		if esc := pdfStringEscapeTable[c]; esc != 0 {
			if i > last {
				dst = append(dst, data[last:i]...)
			}
			dst = append(dst, '\\', esc)
			last = i + 1
		}
	}
	if last < len(data) {
		dst = append(dst, data[last:]...)
	}
	return append(dst, ')')
}

// AppendNumber 将有限浮点数以精简PDF实数格式零分配追加到目标字节切片，常规范围走FMA精确整数直写快路径，省略尾随零与前导零
// 入参: dst 目标切片, value 浮点值, prec 最大小数位数
// 返回: []byte 追加后的切片
func AppendNumber(dst []byte, value float64, prec int) []byte {
	if math.IsNaN(value) || math.IsInf(value, 0) || value == 0 {
		return append(dst, '0')
	}
	if value >= -9007199254740992 && value <= 9007199254740992 && math.Trunc(value) == value {
		neg := value < 0
		var u uint64
		if neg {
			u = uint64(-value)
		} else {
			u = uint64(value)
		}
		var buf [20]byte
		i := len(buf)
		for u >= 100 {
			q := u / 100
			r := (u - q*100) * 2
			i -= 2
			buf[i] = pdfDigits200[r]
			buf[i+1] = pdfDigits200[r+1]
			u = q
		}
		if u >= 10 {
			r := u * 2
			i -= 2
			buf[i] = pdfDigits200[r]
			buf[i+1] = pdfDigits200[r+1]
		} else {
			i--
			buf[i] = byte('0' + u)
		}
		if neg {
			i--
			buf[i] = '-'
		}
		return append(dst, buf[i:]...)
	}
	if prec >= 0 && prec <= 9 {
		neg := value < 0
		absVal := value
		if neg {
			absVal = -absVal
		}
		scale := pdfPow10Float[prec]
		s := absVal * scale
		if s < 2251799813685248 {
			fl := math.Floor(s)
			n := uint64(fl)
			diff := math.FMA(absVal, scale, -(fl + 0.5))
			if diff > 0 || (diff == 0 && n&1 != 0) {
				n++
			}
			if n == 0 {
				return append(dst, '0')
			}
			scaleInt := pdfPow10Uint[prec]
			intPart := n / scaleInt
			fracPart := n - intPart*scaleInt
			var buf [32]byte
			pos := 20
			if intPart > 0 {
				u := intPart
				for u >= 100 {
					q := u / 100
					r := (u - q*100) * 2
					pos -= 2
					buf[pos] = pdfDigits200[r]
					buf[pos+1] = pdfDigits200[r+1]
					u = q
				}
				if u >= 10 {
					r := u * 2
					pos -= 2
					buf[pos] = pdfDigits200[r]
					buf[pos+1] = pdfDigits200[r+1]
				} else {
					pos--
					buf[pos] = byte('0' + u)
				}
			}
			if neg {
				pos--
				buf[pos] = '-'
			}
			end := 20
			if fracPart > 0 {
				buf[end] = '.'
				end++
				fEnd := end + prec
				u := fracPart
				j := fEnd
				for j >= end+2 {
					q := u / 100
					r := (u - q*100) * 2
					j -= 2
					buf[j] = pdfDigits200[r]
					buf[j+1] = pdfDigits200[r+1]
					u = q
				}
				if j > end {
					buf[end] = byte('0' + u)
				}
				for fEnd > end && buf[fEnd-1] == '0' {
					fEnd--
				}
				end = fEnd
			}
			return append(dst, buf[pos:end]...)
		}
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, value, 'f', prec, 64)
	if dot := bytes.IndexByte(dst[start:], '.'); dot >= 0 {
		end := len(dst)
		for end > start+dot+1 && dst[end-1] == '0' {
			end--
		}
		if end == start+dot+1 {
			end--
		}
		dst = dst[:end]
	}
	s := dst[start:]
	if len(s) == 2 && s[0] == '-' && s[1] == '0' {
		return append(dst[:start], '0')
	}
	if len(s) > 2 && s[0] == '0' && s[1] == '.' {
		copy(dst[start:], s[1:])
		return dst[:len(dst)-1]
	}
	if len(s) > 3 && s[0] == '-' && s[1] == '0' && s[2] == '.' {
		dst[start+1] = '.'
		copy(dst[start+2:], s[3:])
		return dst[:len(dst)-1]
	}
	return dst
}

// normalizeFlateLevel 将任意压缩级别规范化到zlib有效区间[-2..9]
// 入参: level 输入压缩级别
// 返回: int 合法压缩级别
func normalizeFlateLevel(level int) int {
	if level < zlib.HuffmanOnly || level > zlib.BestCompression {
		return zlib.DefaultCompression
	}
	return level
}

// gfxFlateLevel 将PDF压缩级别映射到gfxgo高速zlib级别，默认级别使用6保证高压缩率与高速零分配
// 入参: level 已规范化的压缩级别[-2..9]
// 返回: int gfxgo压缩级别[0..9]
func gfxFlateLevel(level int) int {
	if level == zlib.DefaultCompression {
		return 6
	}
	if level == zlib.HuffmanOnly {
		return gfxgo.FlateBestSpeed
	}
	return level
}

// estimateCompressedCapacity 根据原始数据长度估算Flate输出初始容量以减少扩容
// 入参: rawLen 原始字节长度
// 返回: int 建议输出容量
func estimateCompressedCapacity(rawLen int) int {
	if rawLen <= 0 {
		return 32
	}
	est := rawLen/2 + 64
	if rawLen < 256 {
		est = rawLen + 32
	}
	if est > 4<<20 {
		est = 4 << 20
	}
	return est
}

// sortNames 对PDF字典键切片执行字典序排序，小切片使用无额外开销的插入排序
// 入参: keys 键切片
func sortNames(keys []Name) {
	if len(keys) <= 16 {
		for i := 1; i < len(keys); i++ {
			cur := keys[i]
			j := i - 1
			for j >= 0 && keys[j] > cur {
				keys[j+1] = keys[j]
				j--
			}
			keys[j+1] = cur
		}
		return
	}
	slices.SortFunc(keys, func(a, b Name) int { return cmp.Compare(a, b) })
}

// formatLegacyXRefEntry 按ISO 32000-2传统交叉引用表定长20字节格式填充条目
// 入参: dst 20字节目标数组, offset 对象偏移或空闲链表项, gen 代数, inUse 是否在用
func formatLegacyXRefEntry(dst *[20]byte, offset uint64, gen uint32, inUse bool) {
	v := offset
	for i := 9; i >= 0; i-- {
		dst[i] = byte('0' + v%10)
		v /= 10
	}
	dst[10] = ' '
	g := gen
	for i := 15; i >= 11; i-- {
		dst[i] = byte('0' + g%10)
		g /= 10
	}
	dst[16] = ' '
	if inUse {
		dst[17] = 'n'
	} else {
		dst[17] = 'f'
	}
	dst[18] = ' '
	dst[19] = '\n'
}

// appendSerializedStreamDict 序列化流字典并追加Length与可选FlateDecode，不修改调用方字典
// 入参: dst 目标切片, dict 流字典, length 载荷长度, addFlate 是否补充FlateDecode
// 返回: []byte 追加后的切片
func appendSerializedStreamDict(dst []byte, dict Dictionary, length int, addFlate bool) []byte {
	if len(dict) == 0 {
		if addFlate {
			dst = append(dst, "<</Filter/FlateDecode/Length "...)
		} else {
			dst = append(dst, "<</Length "...)
		}
		dst = strconv.AppendInt(dst, int64(length), 10)
		return append(dst, '>', '>')
	}
	var keyBuf [16]Name
	keys := keyBuf[:0]
	if len(dict) > len(keyBuf) {
		keys = make([]Name, 0, len(dict))
	}
	hasFilter := false
	for k := range dict {
		if k == "Length" {
			continue
		}
		if k == "Filter" {
			hasFilter = true
		}
		keys = append(keys, k)
	}
	sortNames(keys)
	dst = append(dst, '<', '<')
	for _, k := range keys {
		dst = AppendName(dst, string(k))
		v := dict[k]
		if serializedObjectNeedsLeadingSpace(v) {
			dst = append(dst, ' ')
		}
		dst = AppendObject(dst, v)
	}
	if addFlate && !hasFilter {
		dst = append(dst, "/Filter/FlateDecode"...)
	}
	dst = append(dst, "/Length "...)
	dst = strconv.AppendInt(dst, int64(length), 10)
	return append(dst, '>', '>')
}

// serializedObjectNeedsLeadingSpace 判断对象序列化前是否需要空格分隔
// 入参: obj PDF对象
// 返回: bool 是否需要前置空格
func serializedObjectNeedsLeadingSpace(obj Object) bool {
	switch obj.(type) {
	case Name, String, Array, Dictionary:
		return false
	default:
		return true
	}
}

// streamMinByteWidth 计算大端无符号整数所需的最小字节宽度
// 入参: v 无符号整数
// 返回: int 最小字节数
func streamMinByteWidth(v uint64) int {
	w := 1
	for v >>= 8; v != 0; v >>= 8 {
		w++
	}
	return w
}

// streamPutBigEndian 按切片长度以大端序写入无符号整数
// 入参: dst 目标切片, v 无符号整数
func streamPutBigEndian(dst []byte, v uint64) {
	for i := len(dst) - 1; i >= 0; i-- {
		dst[i] = byte(v)
		v >>= 8
	}
}

// PageCount 返回预分配的页面总数
// 返回: int 页面数量
func (w *StreamWriter) PageCount() int {
	return w.pageCount
}

// PageRef 返回指定零基页码的预分配页面对象引用
// 入参: index 零基页码
// 返回: Reference 页面对象引用
func (w *StreamWriter) PageRef(index int) Reference {
	return w.pageRefs[index]
}

// PageParent 返回指定零基页码在平衡页面树中的直接父节点引用
// 入参: index 零基页码
// 返回: Reference 父节点引用
func (w *StreamWriter) PageParent(index int) Reference {
	return w.pageParents[index]
}

// PageRefs 返回全部预分配页面对象引用切片
// 返回: []Reference 页面引用列表
func (w *StreamWriter) PageRefs() []Reference {
	return w.pageRefs
}

// PagesRoot 返回平衡页面树根节点引用
// 返回: Reference 页面树根引用
func (w *StreamWriter) PagesRoot() Reference {
	return w.pagesRootRef
}

// SetPagesResources 设置写入根Pages字典的可继承公共Resources引用，Finish时注入供子页面按ISO 32000-2继承
// 入参: ref 公共资源字典间接引用（零值表示取消设置）
func (w *StreamWriter) SetPagesResources(ref Reference) {
	w.pagesResources = ref
}

// BytesWritten 返回截至目前已提交给缓冲写入器的累计PDF字节数
// 返回: int64 已写出字节数
func (w *StreamWriter) BytesWritten() int64 {
	return w.pos
}

// AllocRef 线程安全地分配下一个PDF间接对象引用
// 返回: Reference 新对象引用
func (w *StreamWriter) AllocRef() Reference {
	w.xrefMu.Lock()
	num := int64(len(w.xref))
	w.xref = append(w.xref, streamXRefEntry{kind: streamXRefFree})
	w.xrefMu.Unlock()
	return Reference{Number: num}
}

// WriteObject 写出非流间接对象，默认打入对象流分批压缩并在满额时刷出，传统模式直接写出
// 入参: ref 目标对象引用, obj PDF对象值
// 返回: error 参数、写入或取消错误
func (w *StreamWriter) WriteObject(ref Reference, obj Object) error {
	if err := w.checkReady(); err != nil {
		return err
	}
	w.xrefMu.Lock()
	valid := ref.Number > 0 && ref.Generation == 0 && int(ref.Number) < len(w.xref)
	dup := valid && w.xref[ref.Number].kind != streamXRefFree
	if valid && !dup && !w.legacyXRef {
		w.xref[ref.Number].kind = streamXRefPending
	}
	w.xrefMu.Unlock()
	if !valid {
		return fmt.Errorf("invalid PDF object reference %d %d", ref.Number, ref.Generation)
	}
	if dup {
		return fmt.Errorf("duplicate PDF object reference %d", ref.Number)
	}
	if w.legacyXRef {
		return w.writeDirectObject(ref, obj, true)
	}
	if len(w.objStmNums) > 0 {
		w.objStmBody.WriteByte('\n')
	}
	w.objStmOffsets = append(w.objStmOffsets, w.objStmBody.Len())
	w.objStmNums = append(w.objStmNums, int(ref.Number))
	w.objStmBody.Write(AppendObject(w.objStmBody.AvailableBuffer(), obj))
	if len(w.objStmNums) >= streamObjStmBatchSize || w.objStmBody.Len() >= streamObjStmMaxBytes {
		return w.flushObjStm()
	}
	return nil
}

// WriteStream 写出PDF流对象并在启用压缩且无既有过滤器时执行Flate压缩
// 入参: ref 流对象引用, dict 流字典, data 原始流字节, allowCompress 是否允许Flate压缩
// 返回: error 压缩、写入或取消错误
func (w *StreamWriter) WriteStream(ref Reference, dict Dictionary, data []byte, allowCompress bool) error {
	if err := w.checkReady(); err != nil {
		return err
	}
	payload := data
	useFlate := allowCompress && w.compress && len(data) > 0 && dict["Filter"] == nil
	if useFlate {
		compressed, err := w.deflate(data)
		if err != nil {
			w.err = err
			return err
		}
		payload = compressed
	}
	return w.writeStreamBytes(ref, dict, payload, useFlate)
}

// WritePreencodedStream 直接写出已完成压缩或编码的PDF流对象，避免重复压缩
// 入参: ref 流对象引用, dict 流字典, data 已编码流字节
// 返回: error 写入或取消错误
func (w *StreamWriter) WritePreencodedStream(ref Reference, dict Dictionary, data []byte) error {
	if err := w.checkReady(); err != nil {
		return err
	}
	return w.writeStreamBytes(ref, dict, data, false)
}

// WriteDeduplicatedStream 按规范化字典属性与内容SHA-256去重写出PDF流对象，重复时直接复用已有对象引用
// 入参: ctx 取消上下文, dict 流字典, data 原始流字节
// 返回: Reference 复用的或新分配的流对象引用, error 压缩、写入或取消错误
func (w *StreamWriter) WriteDeduplicatedStream(ctx context.Context, dict Dictionary, data []byte) (Reference, error) {
	if err := w.checkReady(); err != nil {
		return Reference{}, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			w.err = err
			return Reference{}, err
		}
	}
	key := streamDedupKey(dict, data, false)
	if ref, exists := w.dedupStreams[key]; exists {
		return ref, nil
	}
	ref := w.AllocRef()
	if err := w.WriteStream(ref, dict, data, true); err != nil {
		return Reference{}, err
	}
	if w.dedupStreams == nil {
		w.dedupStreams = make(map[[32]byte]Reference)
	}
	w.dedupStreams[key] = ref
	return ref, nil
}

// WriteDeduplicatedPreencodedStream 按规范化字典属性与已编码载荷SHA-256去重写出预编码PDF流对象，重复时复用已有引用
// 入参: ctx 取消上下文, dict 流字典, data 已编码流字节
// 返回: Reference 复用的或新分配的流对象引用, error 写入或取消错误
func (w *StreamWriter) WriteDeduplicatedPreencodedStream(ctx context.Context, dict Dictionary, data []byte) (Reference, error) {
	if err := w.checkReady(); err != nil {
		return Reference{}, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			w.err = err
			return Reference{}, err
		}
	}
	key := streamDedupKey(dict, data, true)
	if ref, exists := w.dedupStreams[key]; exists {
		return ref, nil
	}
	ref := w.AllocRef()
	if err := w.WritePreencodedStream(ref, dict, data); err != nil {
		return Reference{}, err
	}
	if w.dedupStreams == nil {
		w.dedupStreams = make(map[[32]byte]Reference)
	}
	w.dedupStreams[key] = ref
	return ref, nil
}

// WriteStreamBatch 批量并发压缩与加密多个PDF流对象并严格按输入顺序写出到底层输出流
// 入参: items 待写出流条目列表, workers 并发工作Goroutine数（<=1时按串行执行）
// 返回: error 压缩、加密、写入或取消错误
func (w *StreamWriter) WriteStreamBatch(items []StreamBatchItem, workers int) error {
	if err := w.checkReady(); err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	if (!w.compress && w.enc == nil) || len(items) == 1 || workers <= 1 {
		for i := range items {
			it := &items[i]
			if err := w.WriteStream(it.Ref, it.Dict, it.Data, it.AllowCompress); err != nil {
				return err
			}
		}
		return nil
	}
	if workers > len(items) {
		workers = len(items)
	}
	type batchResult struct {
		payload   []byte
		useFlate  bool
		encrypted bool
		err       error
	}
	results := make([]batchResult, len(items))
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for g := 0; g < workers; g++ {
		go func() {
			defer wg.Done()
			var zw *gfxgo.ZlibWriter
			var buf sliceWriter
			lvl := gfxFlateLevel(normalizeFlateLevel(w.compressLevel))
			defer func() {
				if zw != nil {
					gfxgo.ReleaseZlibWriter(zw)
				}
			}()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(items) {
					return
				}
				if err := w.ctx.Err(); err != nil {
					results[idx].err = err
					return
				}
				it := &items[idx]
				payload := it.Data
				useFlate := false
				if w.compress && it.AllowCompress && len(it.Data) > 0 && it.Dict["Filter"] == nil {
					buf.buf = buf.buf[:0]
					if est := estimateCompressedCapacity(len(it.Data)); cap(buf.buf) < est {
						buf.buf = make([]byte, 0, est)
					}
					if zw == nil {
						zw = gfxgo.AcquireZlibWriter(&buf, lvl)
					} else {
						zw.Reset(&buf)
					}
					_, writeErr := zw.Write(it.Data)
					closeErr := zw.Close()
					if writeErr != nil {
						results[idx] = batchResult{err: writeErr}
						continue
					}
					if closeErr != nil {
						results[idx] = batchResult{err: closeErr}
						continue
					}
					out := make([]byte, len(buf.buf))
					copy(out, buf.buf)
					payload = out
					useFlate = true
				}
				encrypted := false
				if w.enc != nil {
					filterName, ferr := w.enc.security.streamFilterForDict(it.Dict)
					if ferr != nil {
						results[idx] = batchResult{err: ferr}
						continue
					}
					if filterName != "Identity" {
						encPayload, eerr := w.enc.security.encryptBytes(payload, it.Ref, filterName)
						if eerr != nil {
							results[idx] = batchResult{err: eerr}
							continue
						}
						payload = encPayload
					}
					encrypted = true
				}
				results[idx] = batchResult{payload: payload, useFlate: useFlate, encrypted: encrypted}
			}
		}()
	}
	wg.Wait()
	for i := range items {
		if results[i].err != nil {
			w.err = results[i].err
			return results[i].err
		}
		if err := w.writeStreamBytesOpt(items[i].Ref, items[i].Dict, results[i].payload, results[i].useFlate, results[i].encrypted); err != nil {
			return err
		}
	}
	return nil
}

// Finish 写出平衡页面树、文档目录、信息字典、剩余对象流与交叉引用结构并刷新底层流
// 入参: catalog 文档目录附加字段（不修改调用方字典）, info 可选文档信息字典
// 返回: error 写入、刷新或取消错误
func (w *StreamWriter) Finish(catalog Dictionary, info Dictionary) (retErr error) {
	defer func() {
		if retErr != nil && w.err == nil && !w.finished {
			w.err = retErr
		}
		w.releaseResources()
	}()
	if err := w.checkReady(); err != nil {
		return err
	}
	customPages := w.pageCount == 0 && catalog["Pages"] != nil
	if !customPages {
		if w.pagesResources != (Reference{}) {
			if err := w.validateRef(w.pagesResources); err != nil {
				return err
			}
		}
		for i := range w.pageTreeNodes {
			node := &w.pageTreeNodes[i]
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
			} else {
				if len(w.pagesMediaBox) > 0 {
					dict["MediaBox"] = w.pagesMediaBox
				}
				if w.pagesResources != (Reference{}) {
					dict["Resources"] = w.pagesResources
				}
			}
			if err := w.WriteObject(node.ref, dict); err != nil {
				return err
			}
		}
	}
	catDict := make(Dictionary, len(catalog)+2)
	maps.Copy(catDict, catalog)
	catDict["Type"] = Name("Catalog")
	if !customPages {
		catDict["Pages"] = w.pagesRootRef
	}
	if err := w.WriteObject(w.catalogRef, catDict); err != nil {
		return err
	}
	var infoRef Reference
	if len(info) != 0 {
		infoRef = w.AllocRef()
		if err := w.WriteObject(infoRef, info); err != nil {
			return err
		}
	}
	if !w.legacyXRef {
		if err := w.flushObjStm(); err != nil {
			return err
		}
	}
	var encryptRef Reference
	if w.enc != nil {
		encryptRef = w.AllocRef()
		if err := w.writeDirectObject(encryptRef, w.enc.encryptDict, false); err != nil {
			return err
		}
	}
	if w.legacyXRef {
		if err := w.writeLegacyXRef(infoRef, encryptRef); err != nil {
			return err
		}
	} else {
		if err := w.writeXRefStream(infoRef, encryptRef); err != nil {
			return err
		}
	}
	if err := w.out.Flush(); err != nil {
		w.err = err
		return err
	}
	w.finished = true
	return w.ctx.Err()
}

// Close 幂等释放写出器持有的池化缓冲、压缩器并擦除内存加密密钥
// 返回: error 始终返回nil
func (w *StreamWriter) Close() error {
	w.finished = true
	w.releaseResources()
	return nil
}

// releaseResources 幂等归还池化的输出缓冲、zlib压缩器并安全擦除加密密钥
func (w *StreamWriter) releaseResources() {
	if w.out != nil {
		releaseOutputBufioWriter(w.out)
		w.out = nil
	}
	if w.zlibWriter != nil {
		gfxgo.ReleaseZlibWriter(w.zlibWriter)
		w.zlibWriter = nil
	}
	if w.enc != nil && w.enc.security != nil {
		clear(w.enc.security.key)
		w.enc = nil
	}
}

// checkReady 校验写出器未出错、未结束且Context未取消
// 返回: error 状态或取消错误
func (w *StreamWriter) checkReady() error {
	if w.err != nil {
		return w.err
	}
	if w.finished {
		return fmt.Errorf("PDF stream writer already finished")
	}
	if err := w.ctx.Err(); err != nil {
		w.err = err
		return err
	}
	return nil
}

// validateRef 校验间接对象引用是否已由当前写出器合法分配
// 入参: ref 待校验引用
// 返回: error 非法引用错误
func (w *StreamWriter) validateRef(ref Reference) error {
	w.xrefMu.Lock()
	valid := ref.Number > 0 && ref.Generation == 0 && int(ref.Number) < len(w.xref)
	w.xrefMu.Unlock()
	if !valid {
		return fmt.Errorf("invalid PDF object reference %d %d", ref.Number, ref.Generation)
	}
	return nil
}

// initPageTree 自底向上构建度为64的平衡页面树并预分配全部页面及内部节点引用
// 入参: pageCount 总页数
func (w *StreamWriter) initPageTree(pageCount int) {
	w.pageRefs = make([]Reference, pageCount)
	w.pageParents = make([]Reference, pageCount)
	for i := range pageCount {
		w.pageRefs[i] = w.AllocRef()
	}
	if pageCount <= streamPagesTreeDegree {
		for i := range pageCount {
			w.pageParents[i] = w.pagesRootRef
		}
		w.pageTreeNodes = []streamPageTreeNode{{
			ref:   w.pagesRootRef,
			kids:  w.pageRefs,
			count: pageCount,
		}}
		return
	}
	type levelItem struct {
		ref   Reference
		count int
		node  int
	}
	current := make([]levelItem, pageCount)
	for i, ref := range w.pageRefs {
		current[i] = levelItem{ref: ref, count: 1, node: -1}
	}
	for len(current) > 1 {
		groups := (len(current) + streamPagesTreeDegree - 1) / streamPagesTreeDegree
		next := make([]levelItem, 0, groups)
		isRoot := groups == 1
		for g := range groups {
			start := g * streamPagesTreeDegree
			end := min(start+streamPagesTreeDegree, len(current))
			nodeRef := w.pagesRootRef
			if !isRoot {
				nodeRef = w.AllocRef()
			}
			kids := make([]Reference, end-start)
			total := 0
			for j := start; j < end; j++ {
				kids[j-start] = current[j].ref
				total += current[j].count
				if current[j].node < 0 {
					w.pageParents[j] = nodeRef
				} else {
					w.pageTreeNodes[current[j].node].parent = nodeRef
				}
			}
			idx := len(w.pageTreeNodes)
			w.pageTreeNodes = append(w.pageTreeNodes, streamPageTreeNode{ref: nodeRef, kids: kids, count: total})
			next = append(next, levelItem{ref: nodeRef, count: total, node: idx})
		}
		current = next
	}
}

// writeDirectObject 以传统间接对象格式写出非流对象并登记字节偏移，按需加密对象内直接字符串
// 入参: ref 对象引用, obj PDF对象, encrypt 是否对对象内直接字符串加密
// 返回: error 加密或写入错误
func (w *StreamWriter) writeDirectObject(ref Reference, obj Object, encrypt bool) error {
	if encrypt && w.enc != nil {
		var err error
		obj, err = w.enc.security.encryptObjectStrings(obj, ref)
		if err != nil {
			w.err = err
			return err
		}
	}
	w.xrefMu.Lock()
	w.xref[ref.Number] = streamXRefEntry{kind: streamXRefNormal, field2: uint64(w.pos), field3: 0}
	w.xrefMu.Unlock()
	w.scratchBuf.Reset()
	w.scratchBuf.Write(strconv.AppendInt(w.scratchBuf.AvailableBuffer(), ref.Number, 10))
	w.scratchBuf.WriteString(" 0 obj\n")
	w.scratchBuf.Write(AppendObject(w.scratchBuf.AvailableBuffer(), obj))
	w.scratchBuf.WriteString("\nendobj\n")
	return w.writeRaw(w.scratchBuf.Bytes())
}

// flushObjStm 将当前累积的非流对象打入PDF对象流并写出，避免整块载荷二次拷贝
// 返回: error 压缩或写入错误
func (w *StreamWriter) flushObjStm() error {
	count := len(w.objStmNums)
	if count == 0 {
		return nil
	}
	stmRef := w.AllocRef()
	w.objStmHeader.Reset()
	for i := range count {
		if i > 0 {
			w.objStmHeader.WriteByte(' ')
		}
		w.objStmHeader.Write(strconv.AppendInt(w.objStmHeader.AvailableBuffer(), int64(w.objStmNums[i]), 10))
		w.objStmHeader.WriteByte(' ')
		w.objStmHeader.Write(strconv.AppendInt(w.objStmHeader.AvailableBuffer(), int64(w.objStmOffsets[i]), 10))
	}
	w.objStmHeader.WriteByte('\n')
	header := w.objStmHeader.Bytes()
	body := w.objStmBody.Bytes()
	dict := Dictionary{
		"Type":  Name("ObjStm"),
		"N":     Integer(count),
		"First": Integer(len(header)),
	}
	if w.compress {
		compressed, err := w.deflateParts(header, body)
		if err != nil {
			w.err = err
			return err
		}
		dict["Filter"] = Name("FlateDecode")
		if err := w.writeStreamBytes(stmRef, dict, compressed, false); err != nil {
			return err
		}
	} else if w.enc != nil {
		merged := make([]byte, len(header)+len(body))
		copy(merged, header)
		copy(merged[len(header):], body)
		if err := w.writeStreamBytes(stmRef, dict, merged, false); err != nil {
			return err
		}
	} else {
		if err := w.writeStreamParts(stmRef, dict, header, body); err != nil {
			return err
		}
	}
	w.xrefMu.Lock()
	for i, objNum := range w.objStmNums {
		w.xref[objNum] = streamXRefEntry{kind: streamXRefCompressed, field2: uint64(stmRef.Number), field3: uint32(i)}
	}
	w.xrefMu.Unlock()
	w.objStmNums = w.objStmNums[:0]
	w.objStmOffsets = w.objStmOffsets[:0]
	w.objStmBody.Reset()
	return nil
}

// writeLegacyXRef 写出传统文本交叉引用表、Trailer字典与文件尾标记
// 入参: infoRef 可选文档信息对象引用, encryptRef 可选加密字典对象引用
// 返回: error 写入错误
func (w *StreamWriter) writeLegacyXRef(infoRef, encryptRef Reference) error {
	xrefOffset := w.pos
	w.xrefMu.Lock()
	xrefSize := len(w.xref)
	w.scratchBuf.Reset()
	w.scratchBuf.Grow(xrefSize*20 + 128)
	w.scratchBuf.WriteString("xref\n0 ")
	w.scratchBuf.Write(strconv.AppendInt(w.scratchBuf.AvailableBuffer(), int64(xrefSize), 10))
	w.scratchBuf.WriteString("\n0000000000 65535 f \n")
	var line [20]byte
	for i := 1; i < xrefSize; i++ {
		entry := w.xref[i]
		if entry.kind == streamXRefNormal {
			if entry.field2 > 9999999999 {
				w.xrefMu.Unlock()
				w.err = fmt.Errorf("PDF cross-reference offset exceeds classic limit")
				return w.err
			}
			formatLegacyXRefEntry(&line, entry.field2, 0, true)
			w.scratchBuf.Write(line[:])
		} else {
			w.scratchBuf.WriteString("0000000000 65535 f \n")
		}
	}
	w.xrefMu.Unlock()
	trailer := Dictionary{
		"Size": Integer(xrefSize),
		"Root": w.catalogRef,
	}
	if infoRef.Number != 0 {
		trailer["Info"] = infoRef
	}
	if encryptRef.Number != 0 && w.enc != nil {
		trailer["Encrypt"] = encryptRef
		trailer["ID"] = Array{String(w.enc.fileID), String(w.enc.fileID)}
	}
	w.scratchBuf.WriteString("trailer\n")
	w.scratchBuf.Write(AppendObject(w.scratchBuf.AvailableBuffer(), trailer))
	w.scratchBuf.WriteString("\nstartxref\n")
	w.scratchBuf.Write(strconv.AppendInt(w.scratchBuf.AvailableBuffer(), xrefOffset, 10))
	w.scratchBuf.WriteString("\n%%EOF\n")
	return w.writeRaw(w.scratchBuf.Bytes())
}

// writeXRefStream 写出PDF 1.5+交叉引用流与文件尾，压缩模式下启用PNG Up预测器与Flate压缩
// 入参: infoRef 可选文档信息对象引用, encryptRef 可选加密字典对象引用
// 返回: error 压缩或写入错误
func (w *StreamWriter) writeXRefStream(infoRef, encryptRef Reference) error {
	xrefRef := w.AllocRef()
	xrefOffset := w.pos
	w.xrefMu.Lock()
	w.xref[xrefRef.Number] = streamXRefEntry{kind: streamXRefNormal, field2: uint64(xrefOffset), field3: 0}
	var maxF2 uint64
	var maxF3 uint32
	for i := 1; i < len(w.xref); i++ {
		if w.xref[i].field2 > maxF2 {
			maxF2 = w.xref[i].field2
		}
		if w.xref[i].field3 > maxF3 {
			maxF3 = w.xref[i].field3
		}
	}
	w2 := streamMinByteWidth(maxF2)
	w3 := streamMinByteWidth(uint64(maxF3))
	if w3 < 2 && w.xref[0].field3 > 255 {
		w3 = 2
	}
	cols := 1 + w2 + w3
	xrefSize := len(w.xref)
	var raw []byte
	if w.compress {
		rowStride := 1 + cols
		w.objStmHeader.Reset()
		w.objStmHeader.Grow(xrefSize * rowStride)
		raw = w.objStmHeader.AvailableBuffer()[:xrefSize*rowStride]
		var prev, cur [16]byte
		for i, entry := range w.xref {
			cur[0] = entry.kind
			streamPutBigEndian(cur[1:1+w2], entry.field2)
			streamPutBigEndian(cur[1+w2:cols], uint64(entry.field3))
			dst := raw[i*rowStride:]
			dst[0] = 2
			for j := range cols {
				dst[1+j] = cur[j] - prev[j]
			}
			copy(prev[:cols], cur[:cols])
		}
	} else {
		w.objStmHeader.Reset()
		w.objStmHeader.Grow(xrefSize * cols)
		raw = w.objStmHeader.AvailableBuffer()[:xrefSize*cols]
		for i, entry := range w.xref {
			dst := raw[i*cols:]
			dst[0] = entry.kind
			streamPutBigEndian(dst[1:1+w2], entry.field2)
			streamPutBigEndian(dst[1+w2:cols], uint64(entry.field3))
		}
	}
	w.xrefMu.Unlock()
	dict := Dictionary{
		"Type": Name("XRef"),
		"Size": Integer(xrefSize),
		"Root": w.catalogRef,
		"W":    Array{Integer(1), Integer(w2), Integer(w3)},
	}
	payload := raw
	if w.compress {
		compressed, err := w.deflate(raw)
		if err != nil {
			w.err = err
			return err
		}
		payload = compressed
		dict["Filter"] = Name("FlateDecode")
		dict["DecodeParms"] = Dictionary{
			"Predictor": Integer(12),
			"Columns":   Integer(cols),
		}
	}
	if infoRef.Number != 0 {
		dict["Info"] = infoRef
	}
	if encryptRef.Number != 0 && w.enc != nil {
		dict["Encrypt"] = encryptRef
		dict["ID"] = Array{String(w.enc.fileID), String(w.enc.fileID)}
	}
	if err := w.writeStreamBody(xrefRef, dict, payload, false); err != nil {
		return err
	}
	w.scratchBuf.Reset()
	w.scratchBuf.WriteString("startxref\n")
	w.scratchBuf.Write(strconv.AppendInt(w.scratchBuf.AvailableBuffer(), xrefOffset, 10))
	w.scratchBuf.WriteString("\n%%EOF\n")
	return w.writeRaw(w.scratchBuf.Bytes())
}

// writeStreamBytes 写出流对象头、载荷数据与结束标记并记录字节偏移，启用加密时透明加密字典字符串与载荷
// 入参: ref 流对象引用, dict 流字典, payload 流载荷, addFlate 是否补充FlateDecode过滤器
// 返回: error 加密或写入错误
func (w *StreamWriter) writeStreamBytes(ref Reference, dict Dictionary, payload []byte, addFlate bool) error {
	return w.writeStreamBytesOpt(ref, dict, payload, addFlate, false)
}

// writeStreamBytesOpt 按需加密并写出流对象，payloadEncrypted为真时跳过流载荷二次加密
// 入参: ref 流对象引用, dict 流字典, payload 流载荷, addFlate 是否补充FlateDecode过滤器, payloadEncrypted 载荷是否已完成并发加密
// 返回: error 加密或写入错误
func (w *StreamWriter) writeStreamBytesOpt(ref Reference, dict Dictionary, payload []byte, addFlate, payloadEncrypted bool) error {
	w.xrefMu.Lock()
	valid := ref.Number > 0 && ref.Generation == 0 && int(ref.Number) < len(w.xref)
	dup := valid && w.xref[ref.Number].kind != streamXRefFree
	if valid && !dup {
		w.xref[ref.Number] = streamXRefEntry{kind: streamXRefNormal, field2: uint64(w.pos), field3: 0}
	}
	w.xrefMu.Unlock()
	if !valid {
		return fmt.Errorf("invalid PDF object reference %d %d", ref.Number, ref.Generation)
	}
	if dup {
		return fmt.Errorf("duplicate PDF object reference %d", ref.Number)
	}
	if w.enc != nil {
		if !payloadEncrypted {
			filterName, err := w.enc.security.streamFilterForDict(dict)
			if err != nil {
				w.err = err
				return err
			}
			if filterName != "Identity" {
				payload, err = w.enc.security.encryptBytes(payload, ref, filterName)
				if err != nil {
					w.err = err
					return err
				}
			}
		}
		if len(dict) > 0 {
			encObj, err := w.enc.security.encryptObjectStrings(dict, ref)
			if err != nil {
				w.err = err
				return err
			}
			dict = encObj.(Dictionary)
		}
	}
	return w.writeStreamBody(ref, dict, payload, addFlate)
}

// writeStreamParts 分两段写出流对象载荷并登记偏移，避免合并复制
// 入参: ref 流对象引用, dict 流字典, part1 前段载荷, part2 后段载荷
// 返回: error 写入错误
func (w *StreamWriter) writeStreamParts(ref Reference, dict Dictionary, part1, part2 []byte) error {
	w.xrefMu.Lock()
	valid := ref.Number > 0 && ref.Generation == 0 && int(ref.Number) < len(w.xref)
	dup := valid && w.xref[ref.Number].kind != streamXRefFree
	if valid && !dup {
		w.xref[ref.Number] = streamXRefEntry{kind: streamXRefNormal, field2: uint64(w.pos), field3: 0}
	}
	w.xrefMu.Unlock()
	if !valid {
		return fmt.Errorf("invalid PDF object reference %d %d", ref.Number, ref.Generation)
	}
	if dup {
		return fmt.Errorf("duplicate PDF object reference %d", ref.Number)
	}
	w.scratchBuf.Reset()
	w.scratchBuf.Write(strconv.AppendInt(w.scratchBuf.AvailableBuffer(), ref.Number, 10))
	w.scratchBuf.WriteString(" 0 obj\n")
	w.scratchBuf.Write(appendSerializedStreamDict(w.scratchBuf.AvailableBuffer(), dict, len(part1)+len(part2), false))
	w.scratchBuf.WriteString("\nstream\n")
	if err := w.writeRaw(w.scratchBuf.Bytes()); err != nil {
		return err
	}
	if len(part1) > 0 {
		if err := w.writeRaw(part1); err != nil {
			return err
		}
	}
	if len(part2) > 0 {
		if err := w.writeRaw(part2); err != nil {
			return err
		}
	}
	return w.writeRaw(streamEndMarker)
}

// writeStreamBody 按已记录的偏移写出流对象字典、载荷与结束标记
// 入参: ref 流对象引用, dict 流字典, payload 流载荷, addFlate 是否补充FlateDecode过滤器
// 返回: error 写入错误
func (w *StreamWriter) writeStreamBody(ref Reference, dict Dictionary, payload []byte, addFlate bool) error {
	w.scratchBuf.Reset()
	w.scratchBuf.Write(strconv.AppendInt(w.scratchBuf.AvailableBuffer(), ref.Number, 10))
	w.scratchBuf.WriteString(" 0 obj\n")
	w.scratchBuf.Write(appendSerializedStreamDict(w.scratchBuf.AvailableBuffer(), dict, len(payload), addFlate))
	w.scratchBuf.WriteString("\nstream\n")
	if err := w.writeRaw(w.scratchBuf.Bytes()); err != nil {
		return err
	}
	if len(payload) > 0 {
		if err := w.writeRaw(payload); err != nil {
			return err
		}
	}
	return w.writeRaw(streamEndMarker)
}

// deflate 复用内部zlib写入器压缩字节切片并返回视图
// 入参: data 原始字节
// 返回: []byte 压缩视图, error 压缩错误
func (w *StreamWriter) deflate(data []byte) ([]byte, error) {
	return w.deflateParts(data, nil)
}

// deflateParts 复用内部gfxgo无锁zlib写入器零分配分段压缩字节切片并返回RFC 1950视图
// 入参: part1 前段字节, part2 后段字节
// 返回: []byte 压缩视图, error 压缩错误
func (w *StreamWriter) deflateParts(part1, part2 []byte) ([]byte, error) {
	w.zlibBuf.Reset()
	if est := estimateCompressedCapacity(len(part1) + len(part2)); w.zlibBuf.Cap() < est {
		w.zlibBuf.Grow(est)
	}
	lvl := gfxFlateLevel(normalizeFlateLevel(w.compressLevel))
	if w.zlibWriter == nil {
		w.zlibWriter = gfxgo.AcquireZlibWriter(&w.zlibBuf, lvl)
	} else {
		w.zlibWriter.Reset(&w.zlibBuf)
	}
	if len(part1) > 0 {
		if _, err := w.zlibWriter.Write(part1); err != nil {
			return nil, err
		}
	}
	if len(part2) > 0 {
		if _, err := w.zlibWriter.Write(part2); err != nil {
			return nil, err
		}
	}
	if err := w.zlibWriter.Close(); err != nil {
		return nil, err
	}
	return w.zlibBuf.Bytes(), nil
}

// writeRaw 写入原始字节并累计文件字节偏移
// 入参: data 字节切片
// 返回: error 写入错误
func (w *StreamWriter) writeRaw(data []byte) error {
	n, err := w.out.Write(data)
	w.pos += int64(n)
	if err != nil {
		w.err = err
		return err
	}
	return nil
}

// Write 将字节切片追加到底层缓冲
// 入参: p 待追加字节
// 返回: int 写入字节数, error 错误（恒为nil）
func (w *sliceWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	return len(p), nil
}

// Write 将当前缓冲块写入底层io.Writer并检查Context取消
// 入参: data 待写字节切片
// 返回: int 已写字节数, error 写入或取消错误
func (w streamOutputWriter) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.writer.Write(data)
	if err == nil {
		err = w.ctx.Err()
	}
	return n, err
}
