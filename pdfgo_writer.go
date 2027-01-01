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

// batchPipelineFixedSlots 定义WriteStreamBatch复用槽位数组的固定容量上限
const batchPipelineFixedSlots = 32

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

// sha256Pool 复用流内容去重计算使用的SHA-256哈希实例
var sha256Pool sync.Pool

// batchPipelinePool 复用WriteStreamBatch定长槽位数组、压缩输出缓冲、许可通道与就绪信号
var batchPipelinePool = sync.Pool{
	New: func() any {
		st := &batchPipelineState{
			permits: make(chan struct{}, batchPipelineFixedSlots),
		}
		for i := range st.fixed {
			st.fixed[i].readySig = make(chan struct{}, 1)
		}
		return st
	},
}

// streamWriterBuffersPool 复用StreamWriter内部交叉引用与对象流临时缓冲，归还时截断超大分配
var streamWriterBuffersPool sync.Pool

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
	outWriter      streamOutputWriter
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
	rootNode       [1]streamPageTreeNode
	pageTreeNodes  []streamPageTreeNode
	objStmNums     []int
	objStmOffsets  []int
	objStmHeader   []byte
	objStmBody     []byte
	scratchBuf     []byte
	zlibBuf        sliceWriter
	zlibWriter     *gfxgo.ZlibWriter
	dedupStreams   map[[32]byte]Reference
	bufs           *streamWriterBuffers
}

// streamWriterBuffers 保存StreamWriter可跨实例复用的内部临时切片容器
type streamWriterBuffers struct {
	xref          []streamXRefEntry
	objStmNums    []int
	objStmOffsets []int
	objStmHeader  []byte
	objStmBody    []byte
	scratchBuf    []byte
	zlibBuf       []byte
}

// batchPipelineState 保存WriteStreamBatch有界流水线的定长槽位、许可信号量与原子游标状态
type batchPipelineState struct {
	fixed   [batchPipelineFixedSlots]batchSlot
	slots   []batchSlot
	permits chan struct{}
	nextIdx atomic.Int64
	stopped atomic.Bool
}

// batchSlot 保存WriteStreamBatch有界流水线中单个在飞流槽位的状态、复用缓冲与点对点就绪通道
type batchSlot struct {
	state     atomic.Int64
	readySig  chan struct{}
	compBuf   sliceWriter
	payload   []byte
	useFlate  bool
	encrypted bool
	err       error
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
	var h hash.Hash
	if v := sha256Pool.Get(); v != nil {
		h = v.(hash.Hash)
		h.Reset()
	} else {
		h = sha256.New()
	}
	var tag [1]byte
	if preencoded {
		tag[0] = 'P'
	} else {
		tag[0] = 'R'
	}
	_, _ = h.Write(tag[:])
	hashStreamDictForDedup(h, dict)
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(data)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(data)
	var sum [32]byte
	h.Sum(sum[:0])
	sha256Pool.Put(h)
	return sum
}

// hashStreamDictForDedup 确定性序列化流字典（忽略Length）写入SHA-256哈希器并统一写入结尾分隔符
// 入参: h 哈希器, dict 流字典
func hashStreamDictForDedup(h hash.Hash, dict Dictionary) {
	if len(dict) == 0 {
		var end [1]byte
		_, _ = h.Write(end[:])
		return
	}
	var keyBuf [16]Name
	keys := keyBuf[:0]
	if len(dict) > len(keyBuf) {
		keys = make([]Name, 0, len(dict))
	}
	for k := range dict {
		if k == "Length" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) > 1 {
		sortNames(keys)
	}
	var scratchBuf [256]byte
	scratch := scratchBuf[:0]
	for _, k := range keys {
		scratch = AppendObject(scratch, k)
		scratch = append(scratch, ' ')
		scratch = AppendObject(scratch, dict[k])
		scratch = append(scratch, '\n')
		if len(scratch) >= 256 {
			_, _ = h.Write(scratch)
			scratch = scratch[:0]
		}
	}
	scratch = append(scratch, 0)
	_, _ = h.Write(scratch)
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
	var bufs *streamWriterBuffers
	if v := streamWriterBuffersPool.Get(); v != nil {
		bufs = v.(*streamWriterBuffers)
	} else {
		bufs = &streamWriterBuffers{}
	}
	if cap(bufs.xref) < xrefCap {
		bufs.xref = make([]streamXRefEntry, 1, xrefCap)
	} else {
		bufs.xref = bufs.xref[:1]
	}
	bufs.xref[0] = streamXRefEntry{kind: streamXRefFree, field2: 0, field3: 65535}
	if cap(bufs.objStmNums) < streamObjStmBatchSize {
		bufs.objStmNums = make([]int, 0, streamObjStmBatchSize)
	} else {
		bufs.objStmNums = bufs.objStmNums[:0]
	}
	if cap(bufs.objStmOffsets) < streamObjStmBatchSize {
		bufs.objStmOffsets = make([]int, 0, streamObjStmBatchSize)
	} else {
		bufs.objStmOffsets = bufs.objStmOffsets[:0]
	}
	sw := &StreamWriter{
		ctx:            ctx,
		outWriter:      streamOutputWriter{ctx: ctx, writer: writer},
		compress:       compress,
		compressLevel:  level,
		legacyXRef:     opts.LegacyXRef,
		enc:            enc,
		xref:           bufs.xref,
		pagesMediaBox:  opts.PagesMediaBox,
		pagesResources: opts.PagesResources,
		pageCount:      opts.PageCount,
		objStmNums:     bufs.objStmNums,
		objStmOffsets:  bufs.objStmOffsets,
		objStmHeader:   bufs.objStmHeader[:0],
		objStmBody:     bufs.objStmBody[:0],
		scratchBuf:     bufs.scratchBuf[:0],
		zlibBuf:        sliceWriter{buf: bufs.zlibBuf[:0]},
		bufs:           bufs,
	}
	sw.out = acquireOutputBufioWriter(&sw.outWriter)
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
		n := len(v)
		if n == 0 {
			return append(dst, '<', '<', '>', '>')
		}
		if n == 1 {
			dst = append(dst, '<', '<')
			for k, val := range v {
				dst = AppendName(dst, string(k))
				if serializedObjectNeedsLeadingSpace(val) {
					dst = append(dst, ' ')
				}
				dst = AppendObject(dst, val)
			}
			return append(dst, '>', '>')
		}
		if n == 2 {
			var k0, k1 Name
			var v0, v1 Object
			i := 0
			for k, val := range v {
				if i == 0 {
					k0, v0 = k, val
				} else {
					k1, v1 = k, val
				}
				i++
			}
			if k0 > k1 {
				k0, k1 = k1, k0
				v0, v1 = v1, v0
			}
			dst = append(dst, '<', '<')
			dst = AppendName(dst, string(k0))
			if serializedObjectNeedsLeadingSpace(v0) {
				dst = append(dst, ' ')
			}
			dst = AppendObject(dst, v0)
			dst = AppendName(dst, string(k1))
			if serializedObjectNeedsLeadingSpace(v1) {
				dst = append(dst, ' ')
			}
			dst = AppendObject(dst, v1)
			return append(dst, '>', '>')
		}
		var keyBuf [16]Name
		keys := keyBuf[:0]
		if n > len(keyBuf) {
			keys = make([]Name, 0, n)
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
	n := len(dict)
	if n == 0 {
		if addFlate {
			dst = append(dst, "<</Filter/FlateDecode/Length "...)
		} else {
			dst = append(dst, "<</Length "...)
		}
		dst = strconv.AppendInt(dst, int64(length), 10)
		return append(dst, '>', '>')
	}
	if n == 1 {
		dst = append(dst, '<', '<')
		hasFilter := false
		for k, v := range dict {
			if k == "Length" {
				continue
			}
			if k == "Filter" {
				hasFilter = true
			}
			dst = AppendName(dst, string(k))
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
	var keyBuf [16]Name
	keys := keyBuf[:0]
	if n > len(keyBuf) {
		keys = make([]Name, 0, n)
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
	if len(keys) == 2 {
		if keys[0] > keys[1] {
			keys[0], keys[1] = keys[1], keys[0]
		}
	} else if len(keys) > 2 {
		sortNames(keys)
	}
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
		w.objStmBody = append(w.objStmBody, '\n')
	}
	w.objStmOffsets = append(w.objStmOffsets, len(w.objStmBody))
	w.objStmNums = append(w.objStmNums, int(ref.Number))
	w.objStmBody = AppendObject(w.objStmBody, obj)
	if len(w.objStmNums) >= streamObjStmBatchSize || len(w.objStmBody) >= streamObjStmMaxBytes {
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

// WriteStreamBatch 通过有界流水线并发压缩与加密多个PDF流对象并按序零额外拷贝写出到底层输出流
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
	window := min(len(items), max(workers*2, 4))
	st := batchPipelinePool.Get().(*batchPipelineState)
	var slots []batchSlot
	var permits chan struct{}
	if window <= batchPipelineFixedSlots {
		slots = st.fixed[:window]
		permits = st.permits
	} else {
		if cap(st.slots) < window {
			st.slots = make([]batchSlot, window)
		}
		slots = st.slots[:window]
		for i := range slots {
			if slots[i].readySig == nil {
				slots[i].readySig = make(chan struct{}, 1)
			}
		}
		permits = make(chan struct{}, window)
	}
	for {
		select {
		case <-permits:
			continue
		default:
		}
		break
	}
	for i := range slots {
		slots[i].state.Store(0)
		slots[i].payload = nil
		slots[i].err = nil
		select {
		case <-slots[i].readySig:
		default:
		}
		permits <- struct{}{}
	}
	st.nextIdx.Store(0)
	st.stopped.Store(false)
	lvl := gfxFlateLevel(normalizeFlateLevel(w.compressLevel))
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go w.runBatchWorker(st, slots, permits, items, window, lvl, &wg)
	}
	var firstErr error
	for i := range items {
		slot := &slots[i%window]
		wantReady := int64(i+1) << 1
		if slot.state.Load() != wantReady {
			for {
				cur := slot.state.Load()
				if cur == wantReady {
					break
				}
				if cur&1 == 0 {
					if !slot.state.CompareAndSwap(cur, cur|1) {
						continue
					}
				}
				<-slot.readySig
			}
		}
		if slot.err != nil {
			firstErr = slot.err
			w.err = firstErr
			break
		}
		if err := w.writeStreamBytesOpt(items[i].Ref, items[i].Dict, slot.payload, slot.useFlate, slot.encrypted); err != nil {
			firstErr = err
			break
		}
		slot.payload = nil
		if cap(slot.compBuf.buf) > 4<<20 {
			slot.compBuf.buf = nil
		}
		if i+window < len(items) {
			permits <- struct{}{}
		}
	}
	st.stopped.Store(true)
	for range workers {
		select {
		case permits <- struct{}{}:
		default:
		}
	}
	wg.Wait()
	for i := range slots {
		if cap(slots[i].compBuf.buf) > 4<<20 {
			slots[i].compBuf.buf = nil
		} else {
			slots[i].compBuf.buf = slots[i].compBuf.buf[:0]
		}
		slots[i].payload = nil
		slots[i].err = nil
	}
	if cap(st.slots) > batchPipelineFixedSlots*4 {
		st.slots = nil
	}
	batchPipelinePool.Put(st)
	return firstErr
}

// runBatchWorker 执行WriteStreamBatch单个并发工作协程，先取有界槽位许可再领取任务以保证单槽独占无竞争
// 入参: st 流水线协调状态, slots 当前窗口槽位切片, permits 槽位许可通道, items 流任务列表, window 窗口大小, lvl 压缩级别, wg 协程计数
func (w *StreamWriter) runBatchWorker(st *batchPipelineState, slots []batchSlot, permits chan struct{}, items []StreamBatchItem, window int, lvl int, wg *sync.WaitGroup) {
	defer wg.Done()
	var zw *gfxgo.ZlibWriter
	defer func() {
		if zw != nil {
			gfxgo.ReleaseZlibWriter(zw)
		}
	}()
	for {
		<-permits
		if st.stopped.Load() {
			return
		}
		idx := int(st.nextIdx.Add(1) - 1)
		if idx >= len(items) {
			return
		}
		slot := &slots[idx%window]
		readyPhase := int64(idx+1) << 1
		if err := w.ctx.Err(); err != nil {
			slot.payload = nil
			slot.err = err
			if slot.state.Swap(readyPhase)&1 != 0 {
				slot.readySig <- struct{}{}
			}
			continue
		}
		it := &items[idx]
		payload := it.Data
		useFlate := false
		if w.compress && it.AllowCompress && len(it.Data) > 0 && it.Dict["Filter"] == nil {
			slot.compBuf.buf = slot.compBuf.buf[:0]
			if est := estimateCompressedCapacity(len(it.Data)); cap(slot.compBuf.buf) < est {
				slot.compBuf.buf = make([]byte, 0, est)
			}
			if zw == nil {
				zw = gfxgo.AcquireZlibWriter(&slot.compBuf, lvl)
			} else {
				zw.Reset(&slot.compBuf)
			}
			_, writeErr := zw.Write(it.Data)
			closeErr := zw.Close()
			if writeErr != nil {
				slot.payload = nil
				slot.err = writeErr
				if slot.state.Swap(readyPhase)&1 != 0 {
					slot.readySig <- struct{}{}
				}
				continue
			}
			if closeErr != nil {
				slot.payload = nil
				slot.err = closeErr
				if slot.state.Swap(readyPhase)&1 != 0 {
					slot.readySig <- struct{}{}
				}
				continue
			}
			payload = slot.compBuf.buf
			useFlate = true
		}
		encrypted := false
		if w.enc != nil {
			filterName, ferr := w.enc.security.streamFilterForDict(it.Dict)
			if ferr != nil {
				slot.payload = nil
				slot.err = ferr
				if slot.state.Swap(readyPhase)&1 != 0 {
					slot.readySig <- struct{}{}
				}
				continue
			}
			if filterName != "Identity" {
				encPayload, eerr := w.enc.security.encryptBytes(payload, it.Ref, filterName)
				if eerr != nil {
					slot.payload = nil
					slot.err = eerr
					if slot.state.Swap(readyPhase)&1 != 0 {
						slot.readySig <- struct{}{}
					}
					continue
				}
				payload = encPayload
			}
			encrypted = true
		}
		slot.payload = payload
		slot.useFlate = useFlate
		slot.encrypted = encrypted
		slot.err = nil
		if slot.state.Swap(readyPhase)&1 != 0 {
			slot.readySig <- struct{}{}
		}
	}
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
			if err := w.writePagesNode(&w.pageTreeNodes[i]); err != nil {
				return err
			}
		}
	}
	if len(catalog) == 0 && !customPages {
		if err := w.writeSimpleCatalog(); err != nil {
			return err
		}
	} else {
		catDict := make(Dictionary, len(catalog)+2)
		maps.Copy(catDict, catalog)
		catDict["Type"] = Name("Catalog")
		if !customPages {
			catDict["Pages"] = w.pagesRootRef
		}
		if err := w.WriteObject(w.catalogRef, catDict); err != nil {
			return err
		}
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

// releaseResources 幂等归还池化的输出缓冲、zlib压缩器、内部缓冲并安全擦除加密密钥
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
	if bufs := w.bufs; bufs != nil {
		w.bufs = nil
		if cap(w.xref) <= 4096 {
			bufs.xref = w.xref[:0]
		} else {
			bufs.xref = nil
		}
		if cap(w.objStmNums) <= streamObjStmBatchSize*2 {
			bufs.objStmNums = w.objStmNums[:0]
		} else {
			bufs.objStmNums = nil
		}
		if cap(w.objStmOffsets) <= streamObjStmBatchSize*2 {
			bufs.objStmOffsets = w.objStmOffsets[:0]
		} else {
			bufs.objStmOffsets = nil
		}
		if cap(w.objStmHeader) <= 32<<10 {
			bufs.objStmHeader = w.objStmHeader[:0]
		} else {
			bufs.objStmHeader = nil
		}
		if cap(w.objStmBody) <= 256<<10 {
			bufs.objStmBody = w.objStmBody[:0]
		} else {
			bufs.objStmBody = nil
		}
		if cap(w.scratchBuf) <= 64<<10 {
			bufs.scratchBuf = w.scratchBuf[:0]
		} else {
			bufs.scratchBuf = nil
		}
		if cap(w.zlibBuf.buf) <= 256<<10 {
			bufs.zlibBuf = w.zlibBuf.buf[:0]
		} else {
			bufs.zlibBuf = nil
		}
		w.xref = nil
		w.objStmNums = nil
		w.objStmOffsets = nil
		w.objStmHeader = nil
		w.objStmBody = nil
		w.scratchBuf = nil
		w.zlibBuf.buf = nil
		streamWriterBuffersPool.Put(bufs)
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
	if pageCount == 0 {
		w.rootNode[0] = streamPageTreeNode{ref: w.pagesRootRef}
		w.pageTreeNodes = w.rootNode[:1]
		return
	}
	refs := make([]Reference, pageCount*2)
	w.pageRefs = refs[:pageCount:pageCount]
	w.pageParents = refs[pageCount : pageCount*2 : pageCount*2]
	base := int64(len(w.xref))
	need := len(w.xref) + pageCount
	if cap(w.xref) < need {
		grown := make([]streamXRefEntry, need, max(need, cap(w.xref)*2))
		copy(grown, w.xref)
		w.xref = grown
	} else {
		w.xref = w.xref[:need]
		clear(w.xref[base:need])
	}
	for i := range pageCount {
		w.pageRefs[i] = Reference{Number: base + int64(i)}
	}
	if pageCount <= streamPagesTreeDegree {
		for i := range pageCount {
			w.pageParents[i] = w.pagesRootRef
		}
		w.rootNode[0] = streamPageTreeNode{
			ref:   w.pagesRootRef,
			kids:  w.pageRefs,
			count: pageCount,
		}
		w.pageTreeNodes = w.rootNode[:1]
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

// writePagesNode 按静态预排序键序直接写出平衡页面树节点字典，免临时Dictionary与Kids切片分配
// 入参: node 页面树节点
// 返回: error 写入或取消错误
func (w *StreamWriter) writePagesNode(node *streamPageTreeNode) error {
	if err := w.checkReady(); err != nil {
		return err
	}
	ref := node.ref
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
		w.xrefMu.Lock()
		w.xref[ref.Number] = streamXRefEntry{kind: streamXRefNormal, field2: uint64(w.pos), field3: 0}
		w.xrefMu.Unlock()
		w.scratchBuf = w.scratchBuf[:0]
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, ref.Number, 10)
		w.scratchBuf = append(w.scratchBuf, " 0 obj\n"...)
		w.scratchBuf = w.appendPagesNodeDict(w.scratchBuf, node)
		w.scratchBuf = append(w.scratchBuf, "\nendobj\n"...)
		return w.writeRaw(w.scratchBuf)
	}
	if len(w.objStmNums) > 0 {
		w.objStmBody = append(w.objStmBody, '\n')
	}
	w.objStmOffsets = append(w.objStmOffsets, len(w.objStmBody))
	w.objStmNums = append(w.objStmNums, int(ref.Number))
	w.objStmBody = w.appendPagesNodeDict(w.objStmBody, node)
	if len(w.objStmNums) >= streamObjStmBatchSize || len(w.objStmBody) >= streamObjStmMaxBytes {
		return w.flushObjStm()
	}
	return nil
}

// appendPagesNodeDict 按字母序直接序列化Pages节点字典到目标切片
// 入参: dst 目标切片, node 页面树节点
// 返回: []byte 追加后的切片
func (w *StreamWriter) appendPagesNodeDict(dst []byte, node *streamPageTreeNode) []byte {
	dst = append(dst, "<</Count "...)
	dst = strconv.AppendInt(dst, int64(node.count), 10)
	dst = append(dst, "/Kids["...)
	for j, kid := range node.kids {
		if j > 0 {
			dst = append(dst, ' ')
		}
		dst = strconv.AppendInt(dst, kid.Number, 10)
		dst = append(dst, ' ')
		dst = strconv.AppendInt(dst, kid.Generation, 10)
		dst = append(dst, " R"...)
	}
	dst = append(dst, ']')
	if node.parent.Number != 0 {
		dst = append(dst, "/Parent "...)
		dst = strconv.AppendInt(dst, node.parent.Number, 10)
		dst = append(dst, ' ')
		dst = strconv.AppendInt(dst, node.parent.Generation, 10)
		dst = append(dst, " R"...)
	} else {
		if len(w.pagesMediaBox) > 0 {
			dst = append(dst, "/MediaBox"...)
			dst = AppendObject(dst, w.pagesMediaBox)
		}
		if w.pagesResources != (Reference{}) {
			dst = append(dst, "/Resources "...)
			dst = strconv.AppendInt(dst, w.pagesResources.Number, 10)
			dst = append(dst, ' ')
			dst = strconv.AppendInt(dst, w.pagesResources.Generation, 10)
			dst = append(dst, " R"...)
		}
	}
	return append(dst, "/Type/Pages>>"...)
}

// writeSimpleCatalog 按静态预排序键序直接写出无附加字段的标准Catalog字典
// 返回: error 写入或取消错误
func (w *StreamWriter) writeSimpleCatalog() error {
	if err := w.checkReady(); err != nil {
		return err
	}
	ref := w.catalogRef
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
		w.xrefMu.Lock()
		w.xref[ref.Number] = streamXRefEntry{kind: streamXRefNormal, field2: uint64(w.pos), field3: 0}
		w.xrefMu.Unlock()
		w.scratchBuf = w.scratchBuf[:0]
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, ref.Number, 10)
		w.scratchBuf = append(w.scratchBuf, " 0 obj\n<</Pages "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, w.pagesRootRef.Number, 10)
		w.scratchBuf = append(w.scratchBuf, " 0 R/Type/Catalog>>\nendobj\n"...)
		return w.writeRaw(w.scratchBuf)
	}
	if len(w.objStmNums) > 0 {
		w.objStmBody = append(w.objStmBody, '\n')
	}
	w.objStmOffsets = append(w.objStmOffsets, len(w.objStmBody))
	w.objStmNums = append(w.objStmNums, int(ref.Number))
	w.objStmBody = append(w.objStmBody, "<</Pages "...)
	w.objStmBody = strconv.AppendInt(w.objStmBody, w.pagesRootRef.Number, 10)
	w.objStmBody = append(w.objStmBody, " 0 R/Type/Catalog>>"...)
	if len(w.objStmNums) >= streamObjStmBatchSize || len(w.objStmBody) >= streamObjStmMaxBytes {
		return w.flushObjStm()
	}
	return nil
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
	w.scratchBuf = w.scratchBuf[:0]
	w.scratchBuf = strconv.AppendInt(w.scratchBuf, ref.Number, 10)
	w.scratchBuf = append(w.scratchBuf, " 0 obj\n"...)
	w.scratchBuf = AppendObject(w.scratchBuf, obj)
	w.scratchBuf = append(w.scratchBuf, "\nendobj\n"...)
	return w.writeRaw(w.scratchBuf)
}

// flushObjStm 将当前累积的非流对象按预排序静态字典打入PDF对象流并写出，避免整块载荷二次拷贝与临时字典分配
// 返回: error 压缩、加密或写入错误
func (w *StreamWriter) flushObjStm() error {
	count := len(w.objStmNums)
	if count == 0 {
		return nil
	}
	stmRef := w.AllocRef()
	w.objStmHeader = w.objStmHeader[:0]
	for i := range count {
		if i > 0 {
			w.objStmHeader = append(w.objStmHeader, ' ')
		}
		w.objStmHeader = strconv.AppendInt(w.objStmHeader, int64(w.objStmNums[i]), 10)
		w.objStmHeader = append(w.objStmHeader, ' ')
		w.objStmHeader = strconv.AppendInt(w.objStmHeader, int64(w.objStmOffsets[i]), 10)
	}
	w.objStmHeader = append(w.objStmHeader, '\n')
	header := w.objStmHeader
	body := w.objStmBody
	first := len(header)
	w.xrefMu.Lock()
	w.xref[stmRef.Number] = streamXRefEntry{kind: streamXRefNormal, field2: uint64(w.pos), field3: 0}
	w.xrefMu.Unlock()
	if w.compress {
		payload, err := w.deflateParts(header, body)
		if err != nil {
			w.err = err
			return err
		}
		if w.enc != nil && w.enc.security.streamFilter != "Identity" {
			payload, err = w.enc.security.encryptBytes(payload, stmRef, w.enc.security.streamFilter)
			if err != nil {
				w.err = err
				return err
			}
		}
		w.scratchBuf = w.scratchBuf[:0]
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, stmRef.Number, 10)
		w.scratchBuf = append(w.scratchBuf, " 0 obj\n<</Filter/FlateDecode/First "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(first), 10)
		w.scratchBuf = append(w.scratchBuf, "/Length "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(len(payload)), 10)
		w.scratchBuf = append(w.scratchBuf, "/N "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(count), 10)
		w.scratchBuf = append(w.scratchBuf, "/Type/ObjStm>>\nstream\n"...)
		if err := w.writeRaw(w.scratchBuf); err != nil {
			return err
		}
		if len(payload) > 0 {
			if err := w.writeRaw(payload); err != nil {
				return err
			}
		}
		if err := w.writeRaw(streamEndMarker); err != nil {
			return err
		}
	} else if w.enc != nil && w.enc.security.streamFilter != "Identity" {
		totalLen := len(header) + len(body)
		if cap(w.zlibBuf.buf) < totalLen {
			w.zlibBuf.buf = make([]byte, totalLen)
		} else {
			w.zlibBuf.buf = w.zlibBuf.buf[:totalLen]
		}
		copy(w.zlibBuf.buf, header)
		copy(w.zlibBuf.buf[len(header):], body)
		payload, err := w.enc.security.encryptBytes(w.zlibBuf.buf, stmRef, w.enc.security.streamFilter)
		if err != nil {
			w.err = err
			return err
		}
		w.scratchBuf = w.scratchBuf[:0]
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, stmRef.Number, 10)
		w.scratchBuf = append(w.scratchBuf, " 0 obj\n<</First "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(first), 10)
		w.scratchBuf = append(w.scratchBuf, "/Length "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(len(payload)), 10)
		w.scratchBuf = append(w.scratchBuf, "/N "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(count), 10)
		w.scratchBuf = append(w.scratchBuf, "/Type/ObjStm>>\nstream\n"...)
		if err := w.writeRaw(w.scratchBuf); err != nil {
			return err
		}
		if len(payload) > 0 {
			if err := w.writeRaw(payload); err != nil {
				return err
			}
		}
		if err := w.writeRaw(streamEndMarker); err != nil {
			return err
		}
	} else {
		w.scratchBuf = w.scratchBuf[:0]
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, stmRef.Number, 10)
		w.scratchBuf = append(w.scratchBuf, " 0 obj\n<</First "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(first), 10)
		w.scratchBuf = append(w.scratchBuf, "/Length "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(len(header)+len(body)), 10)
		w.scratchBuf = append(w.scratchBuf, "/N "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(count), 10)
		w.scratchBuf = append(w.scratchBuf, "/Type/ObjStm>>\nstream\n"...)
		if err := w.writeRaw(w.scratchBuf); err != nil {
			return err
		}
		if len(header) > 0 {
			if err := w.writeRaw(header); err != nil {
				return err
			}
		}
		if len(body) > 0 {
			if err := w.writeRaw(body); err != nil {
				return err
			}
		}
		if err := w.writeRaw(streamEndMarker); err != nil {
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
	w.objStmBody = w.objStmBody[:0]
	return nil
}

// writeLegacyXRef 流式写出传统文本交叉引用表、预排序Trailer字典与文件尾标记
// 入参: infoRef 可选文档信息对象引用, encryptRef 可选加密字典对象引用
// 返回: error 写入错误
func (w *StreamWriter) writeLegacyXRef(infoRef, encryptRef Reference) error {
	xrefOffset := w.pos
	w.xrefMu.Lock()
	entries := w.xref
	xrefSize := len(entries)
	for i := 1; i < xrefSize; i++ {
		if entries[i].kind == streamXRefNormal && entries[i].field2 > 9999999999 {
			w.xrefMu.Unlock()
			w.err = fmt.Errorf("PDF cross-reference offset exceeds classic limit")
			return w.err
		}
	}
	w.xrefMu.Unlock()
	w.scratchBuf = w.scratchBuf[:0]
	w.scratchBuf = append(w.scratchBuf, "xref\n0 "...)
	w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(xrefSize), 10)
	w.scratchBuf = append(w.scratchBuf, "\n0000000000 65535 f \n"...)
	if err := w.writeRaw(w.scratchBuf); err != nil {
		return err
	}
	var chunk [4000]byte
	pos := 0
	for i := 1; i < xrefSize; i++ {
		if pos+20 > len(chunk) {
			if err := w.writeRaw(chunk[:pos]); err != nil {
				return err
			}
			pos = 0
		}
		entry := entries[i]
		if entry.kind == streamXRefNormal {
			formatLegacyXRefEntry((*[20]byte)(chunk[pos:pos+20]), entry.field2, 0, true)
		} else {
			copy(chunk[pos:pos+20], "0000000000 65535 f \n")
		}
		pos += 20
	}
	if pos > 0 {
		if err := w.writeRaw(chunk[:pos]); err != nil {
			return err
		}
	}
	w.scratchBuf = w.scratchBuf[:0]
	w.scratchBuf = append(w.scratchBuf, "trailer\n<<"...)
	if encryptRef.Number != 0 && w.enc != nil {
		w.scratchBuf = append(w.scratchBuf, "/Encrypt "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, encryptRef.Number, 10)
		w.scratchBuf = append(w.scratchBuf, " 0 R/ID["...)
		w.scratchBuf = AppendString(w.scratchBuf, w.enc.fileID)
		w.scratchBuf = AppendString(w.scratchBuf, w.enc.fileID)
		w.scratchBuf = append(w.scratchBuf, ']')
	}
	if infoRef.Number != 0 {
		w.scratchBuf = append(w.scratchBuf, "/Info "...)
		w.scratchBuf = strconv.AppendInt(w.scratchBuf, infoRef.Number, 10)
		w.scratchBuf = append(w.scratchBuf, " 0 R"...)
	}
	w.scratchBuf = append(w.scratchBuf, "/Root "...)
	w.scratchBuf = strconv.AppendInt(w.scratchBuf, w.catalogRef.Number, 10)
	w.scratchBuf = append(w.scratchBuf, " 0 R/Size "...)
	w.scratchBuf = strconv.AppendInt(w.scratchBuf, int64(xrefSize), 10)
	w.scratchBuf = append(w.scratchBuf, ">>\nstartxref\n"...)
	w.scratchBuf = strconv.AppendInt(w.scratchBuf, xrefOffset, 10)
	w.scratchBuf = append(w.scratchBuf, "\n%%EOF\n"...)
	return w.writeRaw(w.scratchBuf)
}

// writeXRefStream 流式逐行编码并压缩写出PDF 1.5+交叉引用流与文件尾，消除整表原始缓冲峰值内存
// 入参: infoRef 可选文档信息对象引用, encryptRef 可选加密字典对象引用
// 返回: error 压缩或写入错误
func (w *StreamWriter) writeXRefStream(infoRef, encryptRef Reference) error {
	xrefRef := w.AllocRef()
	xrefOffset := w.pos
	w.xrefMu.Lock()
	w.xref[xrefRef.Number] = streamXRefEntry{kind: streamXRefNormal, field2: uint64(xrefOffset), field3: 0}
	entries := w.xref
	var maxF2 uint64
	var maxF3 uint32
	for i := 1; i < len(entries); i++ {
		if entries[i].field2 > maxF2 {
			maxF2 = entries[i].field2
		}
		if entries[i].field3 > maxF3 {
			maxF3 = entries[i].field3
		}
	}
	w2 := streamMinByteWidth(maxF2)
	w3 := streamMinByteWidth(uint64(maxF3))
	if w3 < 2 && entries[0].field3 > 255 {
		w3 = 2
	}
	cols := 1 + w2 + w3
	xrefSize := len(entries)
	w.xrefMu.Unlock()
	if w.compress {
		rowStride := 1 + cols
		w.zlibBuf.buf = w.zlibBuf.buf[:0]
		if est := estimateCompressedCapacity(xrefSize * rowStride); cap(w.zlibBuf.buf) < est {
			w.zlibBuf.buf = make([]byte, 0, est)
		}
		lvl := gfxFlateLevel(normalizeFlateLevel(w.compressLevel))
		if w.zlibWriter == nil {
			w.zlibWriter = gfxgo.AcquireZlibWriter(&w.zlibBuf, lvl)
		} else {
			w.zlibWriter.Reset(&w.zlibBuf)
		}
		var prev, cur [16]byte
		var chunk [4096]byte
		pos := 0
		for _, entry := range entries {
			if pos+rowStride > len(chunk) {
				if _, err := w.zlibWriter.Write(chunk[:pos]); err != nil {
					w.err = err
					return err
				}
				pos = 0
			}
			cur[0] = entry.kind
			streamPutBigEndian(cur[1:1+w2], entry.field2)
			streamPutBigEndian(cur[1+w2:cols], uint64(entry.field3))
			chunk[pos] = 2
			for j := range cols {
				chunk[pos+1+j] = cur[j] - prev[j]
			}
			copy(prev[:cols], cur[:cols])
			pos += rowStride
		}
		if pos > 0 {
			if _, err := w.zlibWriter.Write(chunk[:pos]); err != nil {
				w.err = err
				return err
			}
		}
		if err := w.zlibWriter.Close(); err != nil {
			w.err = err
			return err
		}
		payload := w.zlibBuf.buf
		w.scratchBuf = w.appendXRefStreamHeader(w.scratchBuf[:0], xrefRef, xrefSize, w2, w3, cols, len(payload), true, infoRef, encryptRef)
		if err := w.writeRaw(w.scratchBuf); err != nil {
			return err
		}
		if len(payload) > 0 {
			if err := w.writeRaw(payload); err != nil {
				return err
			}
		}
		if err := w.writeRaw(streamEndMarker); err != nil {
			return err
		}
	} else {
		w.scratchBuf = w.appendXRefStreamHeader(w.scratchBuf[:0], xrefRef, xrefSize, w2, w3, cols, xrefSize*cols, false, infoRef, encryptRef)
		if err := w.writeRaw(w.scratchBuf); err != nil {
			return err
		}
		var chunk [4096]byte
		pos := 0
		for _, entry := range entries {
			if pos+cols > len(chunk) {
				if err := w.writeRaw(chunk[:pos]); err != nil {
					return err
				}
				pos = 0
			}
			chunk[pos] = entry.kind
			streamPutBigEndian(chunk[pos+1:pos+1+w2], entry.field2)
			streamPutBigEndian(chunk[pos+1+w2:pos+cols], uint64(entry.field3))
			pos += cols
		}
		if pos > 0 {
			if err := w.writeRaw(chunk[:pos]); err != nil {
				return err
			}
		}
		if err := w.writeRaw(streamEndMarker); err != nil {
			return err
		}
	}
	w.scratchBuf = w.scratchBuf[:0]
	w.scratchBuf = append(w.scratchBuf, "startxref\n"...)
	w.scratchBuf = strconv.AppendInt(w.scratchBuf, xrefOffset, 10)
	w.scratchBuf = append(w.scratchBuf, "\n%%EOF\n"...)
	return w.writeRaw(w.scratchBuf)
}

// appendXRefStreamHeader 按静态字母序直接拼接XRef流对象头与字典，零临时Dictionary/Array分配
// 入参: dst 目标切片, xrefRef XRef对象引用, xrefSize 表项总数, w2 字段2字节宽, w3 字段3字节宽, cols 行字节宽, length 载荷字节长度, compressed 是否启用Flate与PNG Up预测器, infoRef 信息对象引用, encryptRef 加密字典引用
// 返回: []byte 追加后的切片
func (w *StreamWriter) appendXRefStreamHeader(dst []byte, xrefRef Reference, xrefSize, w2, w3, cols, length int, compressed bool, infoRef, encryptRef Reference) []byte {
	dst = strconv.AppendInt(dst, xrefRef.Number, 10)
	dst = append(dst, " 0 obj\n<<"...)
	if compressed {
		dst = append(dst, "/DecodeParms<</Columns "...)
		dst = strconv.AppendInt(dst, int64(cols), 10)
		dst = append(dst, "/Predictor 12>>"...)
	}
	if encryptRef.Number != 0 && w.enc != nil {
		dst = append(dst, "/Encrypt "...)
		dst = strconv.AppendInt(dst, encryptRef.Number, 10)
		dst = append(dst, " 0 R"...)
	}
	if compressed {
		dst = append(dst, "/Filter/FlateDecode"...)
	}
	if encryptRef.Number != 0 && w.enc != nil {
		dst = append(dst, "/ID["...)
		dst = AppendString(dst, w.enc.fileID)
		dst = AppendString(dst, w.enc.fileID)
		dst = append(dst, ']')
	}
	if infoRef.Number != 0 {
		dst = append(dst, "/Info "...)
		dst = strconv.AppendInt(dst, infoRef.Number, 10)
		dst = append(dst, " 0 R"...)
	}
	dst = append(dst, "/Length "...)
	dst = strconv.AppendInt(dst, int64(length), 10)
	dst = append(dst, "/Root "...)
	dst = strconv.AppendInt(dst, w.catalogRef.Number, 10)
	dst = append(dst, " 0 R/Size "...)
	dst = strconv.AppendInt(dst, int64(xrefSize), 10)
	dst = append(dst, "/Type/XRef/W[1 "...)
	dst = strconv.AppendInt(dst, int64(w2), 10)
	dst = append(dst, ' ')
	dst = strconv.AppendInt(dst, int64(w3), 10)
	return append(dst, "]>>\nstream\n"...)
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

// writeStreamBody 按已记录的偏移写出流对象字典、载荷与结束标记
// 入参: ref 流对象引用, dict 流字典, payload 流载荷, addFlate 是否补充FlateDecode过滤器
// 返回: error 写入错误
func (w *StreamWriter) writeStreamBody(ref Reference, dict Dictionary, payload []byte, addFlate bool) error {
	w.scratchBuf = w.scratchBuf[:0]
	w.scratchBuf = strconv.AppendInt(w.scratchBuf, ref.Number, 10)
	w.scratchBuf = append(w.scratchBuf, " 0 obj\n"...)
	w.scratchBuf = appendSerializedStreamDict(w.scratchBuf, dict, len(payload), addFlate)
	w.scratchBuf = append(w.scratchBuf, "\nstream\n"...)
	if err := w.writeRaw(w.scratchBuf); err != nil {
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
	w.zlibBuf.buf = w.zlibBuf.buf[:0]
	if est := estimateCompressedCapacity(len(part1) + len(part2)); cap(w.zlibBuf.buf) < est {
		w.zlibBuf.buf = make([]byte, 0, est)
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
	return w.zlibBuf.buf, nil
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
