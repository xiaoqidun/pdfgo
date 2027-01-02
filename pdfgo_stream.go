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
	"compress/flate"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/adler32"
	"io"
	"math"
	"math/bits"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/andybalholm/brotli"
	"github.com/xiaoqidun/gfxgo"
)

// 输出压缩模式：原始、无损和有损
const (
	CompressionUnchanged CompressionMode = iota
	CompressionLossless
	CompressionLossy
)

// 有损压缩预设：轻压、均衡和强压
const (
	CompressionLight CompressionLevel = iota
	CompressionMedium
	CompressionStrong
)

// 流解码双层缓冲池容量阈值与切片直通输入上限，隔离常规内容流与大尺寸图像流避免池污染
const (
	streamBufSmallLimit = 256<<10 + 4096
	streamBufLargeLimit = 8<<20 + 4096
	flateDirectMaxInput = 8 << 20
)

// streamFilterAliases 保存内联图像的标准过滤器缩写
var streamFilterAliases = map[Name]Name{
	"AHx": "ASCIIHexDecode",
	"A85": "ASCII85Decode",
	"LZW": "LZWDecode",
	"Fl":  "FlateDecode",
	"RL":  "RunLengthDecode",
	"CCF": "CCITTFaxDecode",
	"DCT": "DCTDecode",
}

// flateReaderPool 复用精确不超读的标准库zlib解码器，专用于内联图像与PNG直通边界定位
var flateReaderPool sync.Pool

// gfxZlibReaderPool 复用gfxgo高速zlib解码器错误归一化包装器
var gfxZlibReaderPool = sync.Pool{
	New: func() any {
		return new(gfxZlibReader)
	},
}

// brotliReaderPool 复用标准窗口Brotli解码器，降低高频Brotli流解压的堆分配
var brotliReaderPool sync.Pool

// brotliLargeReaderPool 复用大窗口Brotli解码器，与标准窗口缓冲池隔离
var brotliLargeReaderPool sync.Pool

// lzwScratchPool 复用LZW解码字典缓冲
var lzwScratchPool = sync.Pool{
	New: func() any {
		return new(lzwScratch)
	},
}

// streamBufPool 复用256KiB以内的常规流解码缓冲
var streamBufPool = sync.Pool{
	New: func() any {
		return new(streamBuffer)
	},
}

// streamBufLargePool 复用256KiB至8MiB的大尺寸图像流解码缓冲
var streamBufLargePool = sync.Pool{
	New: func() any {
		return new(streamBuffer)
	},
}

// bytesReaderPool 复用bytes.Reader避免每次Flate解码产生堆逃逸
var bytesReaderPool = sync.Pool{
	New: func() any {
		return new(bytes.Reader)
	},
}

// asciiHexDecodeTable 静态映射ASCIIHex单字节：0..15为十六进制值，-1为空白，-2为结束符>，-3为非法字节
var asciiHexDecodeTable = func() [256]int8 {
	var t [256]int8
	for i := range t {
		t[i] = -3
	}
	for b := '0'; b <= '9'; b++ {
		t[b] = int8(b - '0')
	}
	for b := 'a'; b <= 'f'; b++ {
		t[b] = int8(b - 'a' + 10)
	}
	for b := 'A'; b <= 'F'; b++ {
		t[b] = int8(b - 'A' + 10)
	}
	t[0], t[9], t[10], t[12], t[13], t[32] = -1, -1, -1, -1, -1, -1
	t['>'] = -2
	return t
}()

// CompressionMode 选择原始、无损或有损输出策略
type CompressionMode uint8

// CompressionLevel 选择轻压、均衡或强压，仅用于有损模式
type CompressionLevel uint8

// CompressionOptions 配置输出压缩，原始模式沿用现有输出策略，不额外优化
// Quality为有损质量1至100，0按Level使用85、60或40
// MaxDPI为图片降采样目标1至9600，0按Level使用不限、150或96，不改变页面尺寸
// SourceJPEG提示源图像为有损JPEG，允许在有损模式下跳过强边缘阈值并与PNG择小
type CompressionOptions struct {
	Mode       CompressionMode  `json:"mode"`
	Level      CompressionLevel `json:"level,omitempty"`
	Quality    int              `json:"quality,omitempty"`
	MaxDPI     int              `json:"maxDPI,omitempty"`
	SourceJPEG bool             `json:"sourceJPEG,omitempty"`
}

// Stream 保存流字典、未经解码的数据及间接对象引用
// 多工作视图并发场景应通过Reader.DecodeStreamContext解码共享流
type Stream struct {
	Dictionary Dictionary
	Data       []byte
	Reference  Reference
	reader     *Reader
	cache      *objectCache
	filterRefs map[Reference]filterRefEntry
	hasWarning bool
	decrypted  bool
	compressed bool
}

// filterRefEntry 保存过滤器间接引用的只读解析结果或原始解析错误
type filterRefEntry struct {
	value Object
	err   error
}

// lzwScratch 保存LZW解码字典、码长表与首字节表，借用sync.Pool避免高频栈清零与堆逃逸
type lzwScratch struct {
	prefixes  [4096]uint16
	lengths   [4096]uint16
	suffixes  [4096]byte
	firstByte [4096]byte
}

// contextInput 在分块读取之间检查取消
type contextInput struct {
	ctx    context.Context
	reader io.Reader
}

// emptyZlibReader 实现无状态零分配zlib头读取器与ByteReader接口，用于在归还zlib解码器时解除原输入引用
type emptyZlibReader struct{}

// streamBuffer 持有池化可复用解压字节切片，支持切片直通追加与零拷贝交接
type streamBuffer struct {
	data []byte
}

// gfxZlibReader 包装gfxgo高速流式zlib解码器并统一映射标准zlib错误哨兵
type gfxZlibReader struct {
	zr *gfxgo.ZlibReader
}

// acquireStreamBuffer 按预估容量从双层缓冲池借用流解码临时缓冲
// 入参: hint 预估字节容量
// 返回: *streamBuffer 可写切片缓冲
func acquireStreamBuffer(hint int) *streamBuffer {
	if hint > streamBufLargeLimit {
		return &streamBuffer{data: make([]byte, 0, hint)}
	}
	var sb *streamBuffer
	if hint > streamBufSmallLimit {
		sb = streamBufLargePool.Get().(*streamBuffer)
	} else {
		sb = streamBufPool.Get().(*streamBuffer)
	}
	sb.data = sb.data[:0]
	if hint > 0 && cap(sb.data) < hint {
		sb.data = make([]byte, 0, hint)
	}
	return sb
}

// releaseStreamBuffer 按容量分级将未超限的流解码缓冲归还缓冲池
// 入参: buf 待归还缓冲
func releaseStreamBuffer(buf *streamBuffer) {
	if buf == nil {
		return
	}
	c := cap(buf.data)
	if c > streamBufLargeLimit {
		buf.data = nil
		return
	}
	buf.data = buf.data[:0]
	if c > streamBufSmallLimit {
		streamBufLargePool.Put(buf)
		return
	}
	streamBufPool.Put(buf)
}

// acquireBytesReader 从对象池获取并重置bytes.Reader以消除Flate解码输入包装逃逸
// 入参: data 源字节切片
// 返回: *bytes.Reader 已重置读取器
func acquireBytesReader(data []byte) *bytes.Reader {
	r := bytesReaderPool.Get().(*bytes.Reader)
	r.Reset(data)
	return r
}

// releaseBytesReader 解除切片引用并归还bytes.Reader至对象池
// 入参: r 待归还读取器
func releaseBytesReader(r *bytes.Reader) {
	if r == nil {
		return
	}
	r.Reset(nil)
	bytesReaderPool.Put(r)
}

// isStandardStreamFilter 精确匹配PDF标准流过滤器名称，零分配短路常规路径
// 入参: name 过滤器名称
// 返回: bool 是否为标准过滤器名
func isStandardStreamFilter(name Name) bool {
	switch name {
	case "FlateDecode", "BrotliDecode", "LZWDecode", "ASCIIHexDecode", "ASCII85Decode", "RunLengthDecode", "CCITTFaxDecode", "DCTDecode", "JPXDecode", "JXLDecode", "JBIG2Decode", "Crypt":
		return true
	}
	return false
}

// dictionaryHasResolveRef 判断解码参数字典是否包含需解析的间接引用（忽略JBIG2Globals）
// 入参: dict 参数字典
// 返回: bool 是否包含间接引用
func dictionaryHasResolveRef(dict Dictionary) bool {
	for key, value := range dict {
		if key == "JBIG2Globals" {
			continue
		}
		if _, isRef := value.(Reference); isRef {
			return true
		}
	}
	return false
}

// completeFlatePayload 验证完整压缩块及截断校验尾部，不恢复截断压缩数据
// 入参: ctx 取消上下文, encoded 压缩数据, decodedLen 已解码字节长度
// 返回: bool 是否仅存在校验尾部问题
func completeFlatePayload(ctx context.Context, encoded []byte, decodedLen int64) bool {
	if len(encoded) < 2 || encoded[1]&0x20 != 0 || decodedLen < 0 || decodedLen == math.MaxInt64 {
		return false
	}
	source := bytes.NewReader(encoded[2:])
	reader := flate.NewReader(source)
	checksum := adler32.New()
	count, err := io.Copy(checksum, io.LimitReader(&contextInput{ctx: ctx, reader: reader}, decodedLen+1))
	closeErr := reader.Close()
	if err != nil || closeErr != nil || ctx.Err() != nil || count != decodedLen || source.Len() > 4 {
		return false
	}
	var expected [4]byte
	binary.BigEndian.PutUint32(expected[:], checksum.Sum32())
	if source.Len() == 4 {
		return true
	}
	return bytes.Equal(encoded[len(encoded)-source.Len():], expected[:source.Len()])
}

// decodeASCIIHexContext 解码十六进制流，补齐末尾半字节
// 入参: ctx 取消上下文, data 编码数据, warning 可恢复诊断
// 返回: []byte 解码数据, error 编码或取消错误
func decodeASCIIHexContext(ctx context.Context, data []byte, warning func(Diagnostic)) ([]byte, error) {
	pooled, out, err := decodeASCIIHexPooledContext(ctx, data, warning)
	if err != nil {
		releaseStreamBuffer(pooled)
		return nil, err
	}
	if pooled == nil {
		return out, nil
	}
	res := make([]byte, len(out))
	copy(res, out)
	releaseStreamBuffer(pooled)
	return res, nil
}

// decodeASCIIHexPooledContext 单遍借用streamBuffer池解码十六进制流，消除第一遍长度扫描与每流堆分配
// 入参: ctx 取消上下文, data 编码数据, warning 可恢复诊断
// 返回: *streamBuffer 池化缓冲句柄, []byte 解码数据视图, error 编码或取消错误
func decodeASCIIHexPooledContext(ctx context.Context, data []byte, warning func(Diagnostic)) (*streamBuffer, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	est := (len(data) + 1) / 2
	sb := acquireStreamBuffer(min(est, 4<<20))
	out := sb.data[:0]
	var hi byte
	haveHi, foundEnd, invalid := false, false, false
	tbl := &asciiHexDecodeTable
	for n, b := range data {
		if n&4095 == 0 {
			if err := ctx.Err(); err != nil {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, err
			}
		}
		v := tbl[b]
		if v >= 0 {
			if !haveHi {
				hi = byte(v) << 4
				haveHi = true
			} else {
				out = append(out, hi|byte(v))
				haveHi = false
			}
			continue
		}
		if v == -1 {
			continue
		}
		if v == -2 {
			foundEnd = true
			break
		}
		if warning == nil {
			sb.data = out
			releaseStreamBuffer(sb)
			return nil, nil, hex.InvalidByteError(b)
		}
		if !invalid {
			warning(Diagnostic{Offset: int64(n), Message: "non-hexadecimal ASCIIHex bytes ignored"})
			invalid = true
		}
	}
	if !foundEnd {
		if warning == nil {
			sb.data = out
			releaseStreamBuffer(sb)
			return nil, nil, fmt.Errorf("missing ASCIIHex terminator")
		}
		warning(Diagnostic{Offset: int64(len(data)), Message: "ASCIIHex terminator missing; encoded stream boundary retained"})
	}
	if haveHi {
		out = append(out, hi)
	}
	if err := ctx.Err(); err != nil {
		sb.data = out
		releaseStreamBuffer(sb)
		return nil, nil, err
	}
	if len(out) == 0 {
		sb.data = out
		releaseStreamBuffer(sb)
		return nil, []byte{}, nil
	}
	sb.data = out
	return sb, out, nil
}

// asciiHexSize 校验十六进制字符和结束标记，计算解码长度
// 入参: ctx 取消上下文, data 编码数据, warning 可恢复诊断
// 返回: int 结束标记位置, int 解码字节数, error 编码或取消错误
func asciiHexSize(ctx context.Context, data []byte, warning func(Diagnostic)) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	digits, invalid := 0, false
	for n, b := range data {
		if n&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, 0, err
			}
		}
		switch {
		case '0' <= b && b <= '9', 'a' <= b && b <= 'f', 'A' <= b && b <= 'F':
			digits++
		case b == '>':
			return n, digits/2 + digits%2, ctx.Err()
		case isSpace(b):
		default:
			if warning == nil {
				return 0, 0, hex.InvalidByteError(b)
			}
			if !invalid {
				warning(Diagnostic{Offset: int64(n), Message: "non-hexadecimal ASCIIHex bytes ignored"})
				invalid = true
			}
		}
	}
	if warning != nil {
		warning(Diagnostic{Offset: int64(len(data)), Message: "ASCIIHex terminator missing; encoded stream boundary retained"})
		return len(data), digits/2 + digits%2, ctx.Err()
	}
	return 0, 0, fmt.Errorf("missing ASCIIHex terminator")
}

// decodeLZWBytesContext 解码LZW并返回消费长度，使用uint64位缓冲、预分配输出与池化字典加速
// 入参: ctx 取消上下文, data 编码数据, early 提前增长标志
// 返回: []byte 解码数据, int 消费字节数, error 编码或取消错误
func decodeLZWBytesContext(ctx context.Context, data []byte, early int64) ([]byte, int, error) {
	pooled, out, consumed, err := decodeLZWPooledContext(ctx, data, early, 0)
	if err != nil {
		releaseStreamBuffer(pooled)
		return nil, 0, err
	}
	if pooled == nil {
		return out, consumed, nil
	}
	res := make([]byte, len(out))
	copy(res, out)
	releaseStreamBuffer(pooled)
	return res, consumed, nil
}

// decodeLZWPooledContext 借用streamBuffer池解码LZW，以64位批量补位并按条目长度反向直写目标切片消stack中转
// 入参: ctx 取消上下文, data 编码数据, early 提前增长标志, expectedHint 预期解码字节数
// 返回: *streamBuffer 池化缓冲句柄, []byte 解码数据视图, int 消费字节数, error 编码或取消错误
func decodeLZWPooledContext(ctx context.Context, data []byte, early, expectedHint int64) (*streamBuffer, []byte, int, error) {
	if early != 0 && early != 1 {
		return nil, nil, 0, fmt.Errorf("invalid LZW EarlyChange")
	}
	scratch := lzwScratchPool.Get().(*lzwScratch)
	defer lzwScratchPool.Put(scratch)
	prefixes := &scratch.prefixes
	lengths := &scratch.lengths
	suffixes := &scratch.suffixes
	firstBytes := &scratch.firstByte
	sb := acquireStreamBuffer(estimateFlateCapacityHint(len(data), expectedHint))
	out := sb.data[:0]
	var bits uint64
	available, position := uint(0), 0
	width, next, previous := uint(9), 258, -1
	dataLen := len(data)
	for steps := 0; ; steps++ {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, 0, err
			}
		}
		if available < width {
			if position+8 <= dataLen {
				if available == 0 {
					bits = binary.BigEndian.Uint64(data[position:])
					available = 64
					position += 8
				} else {
					n := (64 - available) >> 3
					shift := n << 3
					bits = (bits << shift) | (binary.BigEndian.Uint64(data[position:]) >> (64 - shift))
					available += shift
					position += int(n)
				}
			} else {
				if available <= 32 && position+4 <= dataLen {
					bits = (bits << 32) | uint64(binary.BigEndian.Uint32(data[position:]))
					available += 32
					position += 4
				}
				for available <= 56 && position < dataLen {
					bits = bits<<8 | uint64(data[position])
					available += 8
					position++
				}
			}
			if available < width {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, 0, io.ErrUnexpectedEOF
			}
		}
		available -= width
		code := int((bits >> available) & ((1 << width) - 1))
		if code == 256 {
			width, next, previous = 9, 258, -1
			continue
		}
		if code == 257 {
			sb.data = out
			return sb, out, position - int(available>>3), nil
		}
		if code > next || code >= 4096 || previous < 0 && code >= 256 {
			sb.data = out
			releaseStreamBuffer(sb)
			return nil, nil, 0, fmt.Errorf("invalid LZW code %d", code)
		}
		var firstChar byte
		if code < 256 {
			firstChar = byte(code)
			out = append(out, firstChar)
		} else {
			var entryLen int
			if code < next {
				entryLen = int(lengths[code])
				firstChar = firstBytes[code]
			} else if previous < 256 {
				entryLen = 2
				firstChar = byte(previous)
			} else {
				entryLen = int(lengths[previous]) + 1
				firstChar = firstBytes[previous]
			}
			oldLen := len(out)
			newLen := oldLen + entryLen
			if cap(out) < newLen {
				out = slices.Grow(out, entryLen)
			}
			out = out[:newLen]
			writePos := newLen - 1
			cur := code
			if code == next {
				out[writePos] = firstChar
				writePos--
				cur = previous
			}
			for cur >= 258 {
				out[writePos] = suffixes[cur]
				writePos--
				cur = int(prefixes[cur])
			}
			out[writePos] = byte(cur)
		}
		if previous >= 0 && next < 4096 {
			prefixes[next] = uint16(previous)
			suffixes[next] = firstChar
			if previous < 256 {
				lengths[next] = 2
				firstBytes[next] = byte(previous)
			} else {
				lengths[next] = lengths[previous] + 1
				firstBytes[next] = firstBytes[previous]
			}
			next++
			if width < 12 && next+int(early) == 1<<width {
				width++
			}
		}
		previous = code
	}
}

// measureLZWBytesContext 流式校验LZW并仅探测消费字节数，零输出缓冲分配
// 入参: ctx 取消上下文, data 编码数据, early 提前增长标志
// 返回: int 消费字节数, error 编码或取消错误
func measureLZWBytesContext(ctx context.Context, data []byte, early int64) (int, error) {
	if early != 0 && early != 1 {
		return 0, fmt.Errorf("invalid LZW EarlyChange")
	}
	scratch := lzwScratchPool.Get().(*lzwScratch)
	defer lzwScratchPool.Put(scratch)
	lengths := &scratch.lengths
	var bits uint64
	available, position := uint(0), 0
	width, next, previous := uint(9), 258, -1
	dataLen := len(data)
	for steps := 0; ; steps++ {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		if available < width {
			if position+8 <= dataLen {
				if available == 0 {
					bits = binary.BigEndian.Uint64(data[position:])
					available = 64
					position += 8
				} else {
					n := (64 - available) >> 3
					shift := n << 3
					bits = (bits << shift) | (binary.BigEndian.Uint64(data[position:]) >> (64 - shift))
					available += shift
					position += int(n)
				}
			} else {
				if available <= 32 && position+4 <= dataLen {
					bits = (bits << 32) | uint64(binary.BigEndian.Uint32(data[position:]))
					available += 32
					position += 4
				}
				for available <= 56 && position < dataLen {
					bits = bits<<8 | uint64(data[position])
					available += 8
					position++
				}
			}
			if available < width {
				return 0, io.ErrUnexpectedEOF
			}
		}
		available -= width
		code := int((bits >> available) & ((1 << width) - 1))
		if code == 256 {
			width, next, previous = 9, 258, -1
			continue
		}
		if code == 257 {
			return position - int(available>>3), nil
		}
		if code > next || code >= 4096 || previous < 0 && code >= 256 {
			return 0, fmt.Errorf("invalid LZW code %d", code)
		}
		if previous >= 0 && next < 4096 {
			prevLen := uint16(1)
			if previous >= 258 {
				prevLen = lengths[previous]
			}
			lengths[next] = prevLen + 1
			next++
			if width < 12 && next+int(early) == 1<<width {
				width++
			}
		}
		previous = code
	}
}

// decodeASCII85Context 解码ASCII85，不复制编码数据
// 入参: ctx 取消上下文, data 编码数据, warning 可恢复诊断
// 返回: []byte 独立解码数据, error 编码、溢出或取消错误
func decodeASCII85Context(ctx context.Context, data []byte, warning func(Diagnostic)) ([]byte, error) {
	pooled, out, err := decodeASCII85PooledContext(ctx, data, warning)
	if err != nil {
		releaseStreamBuffer(pooled)
		return nil, err
	}
	if pooled == nil {
		return out, nil
	}
	res := make([]byte, len(out))
	copy(res, out)
	releaseStreamBuffer(pooled)
	return res, nil
}

// decodeASCII85PooledContext 单遍借用streamBuffer池解码ASCII85，省去第一遍全量扫描与重复乘法
// 入参: ctx 取消上下文, data 编码数据, warning 可恢复诊断
// 返回: *streamBuffer 池化缓冲句柄, []byte 解码数据视图, error 编码、溢出或取消错误
func decodeASCII85PooledContext(ctx context.Context, data []byte, warning func(Diagnostic)) (*streamBuffer, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	est := (len(data)*4)/5 + 4
	sb := acquireStreamBuffer(min(est, 4<<20))
	out := sb.data[:0]
	var value uint64
	digits := 0
	foundEnd := false
	for n, b := range data {
		if n&4095 == 0 {
			if err := ctx.Err(); err != nil {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, err
			}
		}
		if isSpace(b) {
			continue
		}
		if b == '~' && n+1 < len(data) && data[n+1] == '>' {
			foundEnd = true
			break
		}
		if b == 'z' {
			if digits != 0 {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, fmt.Errorf("misplaced ASCII85 zero group")
			}
			if len(out) > int(^uint(0)>>1)-4 {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, fmt.Errorf("ASCII85 decoded length overflow")
			}
			out = append(out, 0, 0, 0, 0)
			continue
		}
		if b < '!' || b > 'u' {
			sb.data = out
			releaseStreamBuffer(sb)
			return nil, nil, fmt.Errorf("invalid ASCII85 character")
		}
		value = value*85 + uint64(b-'!')
		digits++
		if digits == 5 {
			if value > 1<<32-1 {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, fmt.Errorf("ASCII85 group overflow")
			}
			if len(out) > int(^uint(0)>>1)-4 {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, fmt.Errorf("ASCII85 decoded length overflow")
			}
			out = binary.BigEndian.AppendUint32(out, uint32(value))
			digits, value = 0, 0
		}
	}
	if !foundEnd && warning == nil {
		sb.data = out
		releaseStreamBuffer(sb)
		return nil, nil, fmt.Errorf("missing ASCII85 terminator")
	}
	if digits == 1 {
		sb.data = out
		releaseStreamBuffer(sb)
		return nil, nil, fmt.Errorf("incomplete ASCII85 group")
	}
	if digits > 1 {
		for j := digits; j < 5; j++ {
			value = value*85 + 84
		}
		if value > 1<<32-1 {
			sb.data = out
			releaseStreamBuffer(sb)
			return nil, nil, fmt.Errorf("ASCII85 group overflow")
		}
		extra := digits - 1
		if extra > int(^uint(0)>>1)-len(out) {
			sb.data = out
			releaseStreamBuffer(sb)
			return nil, nil, fmt.Errorf("ASCII85 decoded length overflow")
		}
		for n := range extra {
			out = append(out, byte(value>>uint(24-8*n)))
		}
	}
	if !foundEnd {
		warning(Diagnostic{Offset: int64(len(data)), Message: "ASCII85 terminator missing; encoded stream boundary retained"})
	}
	if err := ctx.Err(); err != nil {
		sb.data = out
		releaseStreamBuffer(sb)
		return nil, nil, err
	}
	if len(out) == 0 {
		sb.data = out
		releaseStreamBuffer(sb)
		return nil, []byte{}, nil
	}
	sb.data = out
	return sb, out, nil
}

// ascii85Size 校验ASCII85分组和结束标记，计算解码长度
// 入参: ctx 取消上下文, data 编码数据, warning 可恢复诊断
// 返回: int 结束标记位置, int 解码字节数, error 编码、溢出或取消错误
func ascii85Size(ctx context.Context, data []byte, warning func(Diagnostic)) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	var value uint64
	digits, size, end := 0, 0, -1
	for n, b := range data {
		if n&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, 0, err
			}
		}
		if isSpace(b) {
			continue
		}
		if b == '~' && n+1 < len(data) && data[n+1] == '>' {
			end = n
			break
		}
		if b == 'z' {
			if digits != 0 {
				return 0, 0, fmt.Errorf("misplaced ASCII85 zero group")
			}
		} else {
			if b < '!' || b > 'u' {
				return 0, 0, fmt.Errorf("invalid ASCII85 character")
			}
			value = value*85 + uint64(b-'!')
			digits++
			if digits < 5 {
				continue
			}
			if value > 1<<32-1 {
				return 0, 0, fmt.Errorf("ASCII85 group overflow")
			}
			digits, value = 0, 0
		}
		if size > int(^uint(0)>>1)-4 {
			return 0, 0, fmt.Errorf("ASCII85 decoded length overflow")
		}
		size += 4
	}
	if end < 0 && warning == nil {
		return 0, 0, fmt.Errorf("missing ASCII85 terminator")
	}
	if digits == 1 {
		return 0, 0, fmt.Errorf("incomplete ASCII85 group")
	}
	if digits > 1 {
		for j := digits; j < 5; j++ {
			value = value*85 + 84
		}
		if value > 1<<32-1 {
			return 0, 0, fmt.Errorf("ASCII85 group overflow")
		}
		if digits-1 > int(^uint(0)>>1)-size {
			return 0, 0, fmt.Errorf("ASCII85 decoded length overflow")
		}
		size += digits - 1
	}
	if end < 0 {
		end = len(data)
		warning(Diagnostic{Offset: int64(end), Message: "ASCII85 terminator missing; encoded stream boundary retained"})
	}
	return end, size, ctx.Err()
}

// decodeRunLength 解码游程编码流
// 入参: ctx 取消上下文, data 编码数据, warning 可恢复诊断
// 返回: []byte 解码数据, error 编码或取消错误
func decodeRunLength(ctx context.Context, data []byte, warning func(Diagnostic)) ([]byte, error) {
	pooled, out, err := decodeRunLengthPooled(ctx, data, warning)
	if err != nil {
		releaseStreamBuffer(pooled)
		return nil, err
	}
	if pooled == nil {
		return out, nil
	}
	res := make([]byte, len(out))
	copy(res, out)
	releaseStreamBuffer(pooled)
	return res, nil
}

// decodeRunLengthPooled 单遍借用streamBuffer池解码游程流，省去第一遍全量扫描与临时缓冲分配
// 入参: ctx 取消上下文, data 编码数据, warning 可恢复诊断
// 返回: *streamBuffer 池化缓冲句柄, []byte 解码数据视图, error 编码或取消错误
func decodeRunLengthPooled(ctx context.Context, data []byte, warning func(Diagnostic)) (*streamBuffer, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	est := min(len(data)*2, 4<<20)
	sb := acquireStreamBuffer(est)
	out := sb.data[:0]
	checkpoint := 0
	for i := 0; i < len(data); {
		if i >= checkpoint {
			if err := ctx.Err(); err != nil {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, err
			}
			checkpoint = i + min(4096, len(data)-i)
		}
		n := int(data[i])
		i++
		if n == 128 {
			if len(out) == 0 {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, ctx.Err()
			}
			sb.data = out
			return sb, out, ctx.Err()
		}
		if n < 128 {
			count := n + 1
			if count > len(data)-i {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, io.ErrUnexpectedEOF
			}
			if count > int(^uint(0)>>1)-len(out) {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, fmt.Errorf("RunLength decoded length overflow")
			}
			out = append(out, data[i:i+count]...)
			i += count
		} else {
			count := 257 - n
			if i == len(data) {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, io.ErrUnexpectedEOF
			}
			if count > int(^uint(0)>>1)-len(out) {
				sb.data = out
				releaseStreamBuffer(sb)
				return nil, nil, fmt.Errorf("RunLength decoded length overflow")
			}
			fill := data[i]
			i++
			oldLen := len(out)
			if cap(out)-oldLen < count {
				out = slices.Grow(out, count)
			}
			out = out[:oldLen+count]
			dst := out[oldLen:]
			for j := range dst {
				dst[j] = fill
			}
		}
	}
	if warning != nil {
		warning(Diagnostic{Offset: int64(len(data)), Message: "RunLength terminator missing; encoded stream boundary retained"})
		if len(out) == 0 {
			sb.data = out
			releaseStreamBuffer(sb)
			return nil, nil, ctx.Err()
		}
		sb.data = out
		return sb, out, ctx.Err()
	}
	sb.data = out
	releaseStreamBuffer(sb)
	return nil, nil, fmt.Errorf("missing RunLength terminator")
}

// integerDefault 读取整数属性或使用缺省值
// 入参: dict 属性字典, key 属性名称, fallback 缺省值
// 返回: int64 属性值, error 错误信息
func integerDefault(dict Dictionary, key Name, fallback int64) (int64, error) {
	v := dict[key]
	if v == nil {
		return fallback, nil
	}
	n, ok := v.(Integer)
	if !ok {
		return 0, fmt.Errorf("%s is not an integer", key)
	}
	return int64(n), nil
}

// restorePredictorContext 在独占缓冲中还原TIFF及PNG预测样本，原位移除PNG滤波字节并调用gfxgo SIMD逆滤波内核
// 入参: ctx 取消上下文, data 本次解压所得的可写缓冲, params 预测参数
// 返回: []byte 引用原缓冲的还原数据, error 参数或取消错误
func restorePredictorContext(ctx context.Context, data []byte, params Dictionary) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	predictor, err := integerDefault(params, "Predictor", 1)
	if err != nil {
		return nil, err
	}
	if predictor == 1 {
		return data, nil
	}
	if predictor != 2 && (predictor < 10 || predictor > 15) {
		return nil, fmt.Errorf("invalid predictor")
	}
	columns, err := integerDefault(params, "Columns", 1)
	if err != nil {
		return nil, err
	}
	colors, err := integerDefault(params, "Colors", 1)
	if err != nil {
		return nil, err
	}
	bits, err := integerDefault(params, "BitsPerComponent", 8)
	if err != nil {
		return nil, err
	}
	if columns <= 0 || colors <= 0 || (bits != 1 && bits != 2 && bits != 4 && bits != 8 && bits != 16) || uint64(columns) > uint64(1<<63-8)/uint64(colors)/uint64(bits) {
		return nil, fmt.Errorf("invalid predictor dimensions")
	}
	if len(data) == 0 {
		return data, nil
	}
	row := (columns*colors*bits + 7) / 8
	bpp := int((colors*bits + 7) / 8)
	if predictor == 2 {
		if int64(len(data))%row != 0 {
			return nil, io.ErrUnexpectedEOF
		}
		out := data
		rowIdx := int64(0)
		for start := int64(0); start < int64(len(out)); start += row {
			if rowIdx&31 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			rowIdx++
			line := out[start : start+row]
			if bits == 8 {
				gfxgo.UnfilterPNGRow(1, line, nil, int(colors))
				continue
			}
			for x := colors; x < columns*colors; x++ {
				if x&4095 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				value := packedSample(line, x, int(bits)) + packedSample(line, x-colors, int(bits))
				setPackedSample(line, x, int(bits), value)
			}
		}
		return out, ctx.Err()
	}
	if int64(len(data))%(row+1) != 0 {
		return nil, io.ErrUnexpectedEOF
	}
	rows := int64(len(data)) / (row + 1)
	out := data[: rows*row : rows*row]
	var previous []byte
	for y := int64(0); y < rows; y++ {
		if y&31 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		filter := data[y*(row+1)]
		if filter > 4 {
			return nil, fmt.Errorf("invalid PNG predictor")
		}
		line := out[y*row : (y+1)*row]
		src := data[y*(row+1)+1 : (y+1)*(row+1)]
		copy(line, src)
		if filter != 0 {
			gfxgo.UnfilterPNGRow(filter, line, previous, bpp)
		}
		previous = line
	}
	return out, ctx.Err()
}

// packedSample 读取按高位优先排列的图像分量
// 入参: data 行数据, index 分量索引, depth 分量位深
// 返回: uint16 分量值
func packedSample(data []byte, index int64, depth int) uint16 {
	if depth == 16 {
		return binary.BigEndian.Uint16(data[index*2:])
	}
	byteShift := uint(4 - bits.Len8(uint8(depth)))
	shift := uint(8-depth) - uint(index&int64(1<<byteShift-1))*uint(depth)
	return uint16(data[index>>byteShift]>>shift) & uint16((1<<depth)-1)
}

// setPackedSample 写入图像分量，保留同字节其他分量和行尾填充
// 入参: data 行数据, index 分量索引, depth 分量位深, value 分量值
func setPackedSample(data []byte, index int64, depth int, value uint16) {
	if depth == 16 {
		binary.BigEndian.PutUint16(data[index*2:], value)
		return
	}
	byteShift := uint(4 - bits.Len8(uint8(depth)))
	shift := uint(8-depth) - uint(index&int64(1<<byteShift-1))*uint(depth)
	mask := byte((1<<depth)-1) << shift
	data[index>>byteShift] = data[index>>byteShift]&^mask | byte(value<<shift)&mask
}

// paeth 按相邻端点区间计算PNG预测值，保持等距离时的标准选择顺序
// 入参: a 左侧样本, b 上方样本, c 左上样本
// 返回: byte 预测值
func paeth(a, b, c byte) byte {
	left, right := min(int(a), int(b)), max(int(a), int(b))
	sum, triple := int(a)+int(b), 3*int(c)
	result := int(c)
	if triple <= sum+left {
		result = right
	}
	if triple >= sum+right {
		result = left
	}
	return byte(result)
}

// normalizeGfxZlibErr 将gfxgo的zlib哨兵错误映射为标准库compress/zlib错误以保持上游errors.Is语义一致
// 入参: err 原始解压错误
// 返回: error 归一化错误
func normalizeGfxZlibErr(err error) error {
	if err == nil || err == io.EOF || err == io.ErrUnexpectedEOF {
		return err
	}
	switch err.Error() {
	case "invalid zlib checksum":
		return zlib.ErrChecksum
	case "invalid zlib header":
		return zlib.ErrHeader
	case "unsupported zlib preset dictionary":
		return zlib.ErrDictionary
	}
	return err
}

// acquireZlibReader 从gfxgo高速池借出并初始化zlib解码器，统一映射标准库zlib错误哨兵
// 入参: input 压缩数据输入流
// 返回: *gfxZlibReader 可用高速解码器, error 头部解析错误
func acquireZlibReader(input io.Reader) (*gfxZlibReader, error) {
	zr, err := gfxgo.AcquireZlibReader(input)
	if err != nil {
		return nil, normalizeGfxZlibErr(err)
	}
	w := gfxZlibReaderPool.Get().(*gfxZlibReader)
	w.zr = zr
	return w, nil
}

// releaseZlibReader 释放gfxgo高速zlib解码器与包装器至复用池
// 入参: reader 待归还的解码器
func releaseZlibReader(reader *gfxZlibReader) {
	if reader == nil {
		return
	}
	if reader.zr != nil {
		gfxgo.ReleaseZlibReader(reader.zr)
		reader.zr = nil
	}
	gfxZlibReaderPool.Put(reader)
}

// acquireExactZlibReader 从池中获取精确逐字节不超读的标准库zlib解码器，专用于定位原始字节边界
// 入参: input 压缩数据输入流
// 返回: io.ReadCloser 可用解码器, error 头部解析错误
func acquireExactZlibReader(input io.Reader) (io.ReadCloser, error) {
	if cached, ok := flateReaderPool.Get().(io.ReadCloser); ok {
		if resetter, ok := cached.(zlib.Resetter); ok {
			if err := resetter.Reset(input, nil); err != nil {
				return nil, err
			}
			return cached, nil
		}
	}
	return zlib.NewReader(input)
}

// releaseExactZlibReader 零分配清除输入引用后归还精确标准库zlib解码器到缓冲池
// 入参: reader 待归还的解码器
func releaseExactZlibReader(reader io.ReadCloser) {
	if resetter, ok := reader.(zlib.Resetter); ok {
		if resetter.Reset(emptyZlibReader{}, nil) == nil {
			flateReaderPool.Put(reader)
		}
	}
}

// acquireBrotliReaderWith 从对应池中获取并重置Brotli解码器，按需启用RFC 9841大窗口
// 入参: input 压缩数据输入流, largeWindow 是否允许大窗口扩展
// 返回: *brotli.Reader 可用解码器
func acquireBrotliReaderWith(input io.Reader, largeWindow bool) *brotli.Reader {
	pool := &brotliReaderPool
	if largeWindow {
		pool = &brotliLargeReaderPool
	}
	if cached, ok := pool.Get().(*brotli.Reader); ok {
		_ = cached.Reset(input)
		return cached
	}
	return brotli.NewReaderOptions(input, brotli.ReaderOptions{LargeWindow: largeWindow})
}

// releaseBrotliReaderWith 清除输入引用后按规模归还Brotli解码器，避免大窗口长期驻留内存
// 入参: reader 待归还的解码器, decodedBytes 已解码字节数, failed 是否发生异常或超限, largeWindow 是否为大窗口解码器
func releaseBrotliReaderWith(reader *brotli.Reader, decodedBytes int64, failed bool, largeWindow bool) {
	if failed || decodedBytes > 1<<20 {
		return
	}
	pool := &brotliReaderPool
	if largeWindow {
		pool = &brotliLargeReaderPool
	}
	if reader.Reset(bytes.NewReader(nil)) == nil {
		pool.Put(reader)
	}
}

// estimateFlateCapacity 根据压缩数据长度估算解压输出缓冲容量，忽略不可信的字典Length
// 入参: encodedLen 压缩数据长度
// 返回: int 建议初始容量
func estimateFlateCapacity(encodedLen int) int {
	return estimateFlateCapacityHint(encodedLen, 0)
}

// estimateFlateCapacityHint 根据压缩数据长度与可选预期大小估算解压输出缓冲容量
// 入参: encodedLen 压缩数据长度, expectedHint 可选精确预期解码字节数
// 返回: int 建议初始容量
func estimateFlateCapacityHint(encodedLen int, expectedHint int64) int {
	hint := 512
	if expectedHint > 0 {
		maxPossible := int64(encodedLen)*1032 + 4096
		if expectedHint > maxPossible {
			expectedHint = maxPossible
		}
		if expectedHint > 64<<20 {
			expectedHint = 64 << 20
		}
		if expectedHint > int64(hint) {
			hint = int(expectedHint)
		}
	} else {
		if encodedLen > (16<<20)/6 {
			hint = 16 << 20
		} else if encodedLen*6 > hint {
			hint = encodedLen * 6
		}
	}
	return hint
}

// readAllEstimated 按预估容量一次性读取全部数据，在缓冲满额时先探测EOF避免尾部倍增扩容
// 入参: input 数据源, hint 预估字节数
// 返回: []byte 完整数据, error 读取错误
func readAllEstimated(input io.Reader, hint int) ([]byte, error) {
	if hint < 512 {
		hint = 512
	}
	buf := make([]byte, 0, hint)
	for {
		if len(buf) == cap(buf) {
			var probe [512]byte
			n, err := input.Read(probe[:])
			if n > 0 {
				nextCap := cap(buf) * 2
				if nextCap < len(buf)+n {
					nextCap = len(buf) + n
				}
				grown := make([]byte, len(buf)+n, nextCap)
				copy(grown, buf)
				copy(grown[len(buf):], probe[:n])
				buf = grown
			}
			if err == io.EOF {
				return buf, nil
			}
			if err != nil {
				return buf, err
			}
			continue
		}
		n, err := input.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return buf, err
		}
	}
}

// readAllEstimatedPooled 使用池化临时切片读取多级过滤器数据，并在满额时先探测EOF避免尾部倍增
// 入参: input 数据源, hint 预估字节数
// 返回: *streamBuffer 池化缓冲, []byte 读取数据切片, error 读取错误
func readAllEstimatedPooled(input io.Reader, hint int) (*streamBuffer, []byte, error) {
	sb := acquireStreamBuffer(hint + 512)
	buf := sb.data[:0]
	for {
		if len(buf) == cap(buf) {
			var probe [512]byte
			n, err := input.Read(probe[:])
			if n > 0 {
				nextCap := max(cap(buf)*2, len(buf)+n)
				grown := make([]byte, len(buf)+n, nextCap)
				copy(grown, buf)
				copy(grown[len(buf):], probe[:n])
				buf = grown
			}
			if err == io.EOF {
				sb.data = buf
				return sb, buf, nil
			}
			if err != nil {
				sb.data = buf
				return sb, buf, err
			}
			continue
		}
		n, err := input.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			sb.data = buf
			return sb, buf, nil
		}
		if err != nil {
			sb.data = buf
			return sb, buf, err
		}
	}
}

// readZlibStreamPooled 零逃逸流式消费gfxgo高速zlib解码器并实时校验取消
// 入参: ctx 取消上下文, zr gfxgo流式zlib解码器, hint 预估字节容量
// 返回: *streamBuffer 池化缓冲, []byte 已解压数据切片, error 读取、校验或取消错误
func readZlibStreamPooled(ctx context.Context, zr *gfxgo.ZlibReader, hint int) (*streamBuffer, []byte, error) {
	sb := acquireStreamBuffer(hint + 1024)
	buf := sb.data[:0]
	for {
		if err := ctx.Err(); err != nil {
			sb.data = buf
			return sb, buf, err
		}
		if len(buf) == cap(buf) {
			var probe [512]byte
			n, err := zr.Read(probe[:])
			if n > 0 {
				nextCap := max(cap(buf)*2, len(buf)+n+4096)
				grown := make([]byte, len(buf)+n, nextCap)
				copy(grown, buf)
				copy(grown[len(buf):], probe[:n])
				buf = grown
			}
			if err == io.EOF {
				sb.data = buf
				return sb, buf, nil
			}
			if err != nil {
				sb.data = buf
				return sb, buf, normalizeGfxZlibErr(err)
			}
			continue
		}
		n, err := zr.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			sb.data = buf
			return sb, buf, nil
		}
		if err != nil {
			sb.data = buf
			return sb, buf, normalizeGfxZlibErr(err)
		}
	}
}

// objectContainsReference 检查过滤器和解码参数值树是否包含间接引用
// 入参: value 待检查对象
// 返回: bool 是否含间接引用
func objectContainsReference(value Object) bool {
	switch v := value.(type) {
	case Reference:
		return true
	case Array:
		for _, item := range v {
			if objectContainsReference(item) {
				return true
			}
		}
	case Dictionary:
		for key, item := range v {
			if key == "JBIG2Globals" {
				continue
			}
			if objectContainsReference(item) {
				return true
			}
		}
	}
	return false
}

// Read 写出标准RFC 1950两字节zlib头以供zlib.Resetter校验并断开原输入流引用
// 入参: p 目标字节切片
// 返回: int 写入字节数, error 恒为nil
func (emptyZlibReader) Read(p []byte) (int, error) {
	if len(p) >= 2 {
		p[0], p[1] = 0x78, 0x9c
		return 2, nil
	}
	if len(p) == 1 {
		p[0] = 0x78
		return 1, nil
	}
	return 0, nil
}

// ReadByte 实现io.ByteReader接口，阻止compress/zlib在Reset时分配4KiB bufio.Reader
// 返回: byte 零值, error io.EOF
func (emptyZlibReader) ReadByte() (byte, error) {
	return 0, io.EOF
}

// Read 从底层gfxgo流式zlib解码器读取解压数据并归一化校验和错误
// 入参: p 目标输出切片
// 返回: int 实际读取字节数, error 读取或校验错误
func (r *gfxZlibReader) Read(p []byte) (int, error) {
	n, err := r.zr.Read(p)
	if err != nil {
		return n, normalizeGfxZlibErr(err)
	}
	return n, nil
}

// WriteTo 将底层gfxgo流式zlib解码器数据零中间缓冲直写至w并归一化错误
// 入参: w 目标输出流
// 返回: int64 写入字节数, error 写入或校验错误
func (r *gfxZlibReader) WriteTo(w io.Writer) (int64, error) {
	n, err := r.zr.WriteTo(w)
	if err != nil {
		return n, normalizeGfxZlibErr(err)
	}
	return n, nil
}

// Close 关闭底层gfxgo流式zlib解码器并归一化历史错误
// 返回: error 归一化后的错误
func (r *gfxZlibReader) Close() error {
	if r == nil || r.zr == nil {
		return nil
	}
	return normalizeGfxZlibErr(r.zr.Close())
}

// decodeStreamPooled 使用当前阅读器及诊断配置借池解码流，调用方消费完毕后须调用releaseStreamBuffer
// 入参: ctx 取消上下文, stream 数据流
// 返回: *streamBuffer 可归还池化缓冲（可能为nil）, []byte 只读解码数据, error 解码、关闭或取消错误
func (r *Reader) decodeStreamPooled(ctx context.Context, stream *Stream) (*streamBuffer, []byte, error) {
	return r.decodeStreamPooledWithHint(ctx, stream, 0)
}

// decodeStreamPooledWithHint 按预期字节数借池解码流，调用方消费完毕后须调用releaseStreamBuffer
// 入参: ctx 取消上下文, stream 数据流, expectedHint 末级预期解压字节数
// 返回: *streamBuffer 可归还池化缓冲（可能为nil）, []byte 只读解码数据, error 解码、关闭或取消错误
func (r *Reader) decodeStreamPooledWithHint(ctx context.Context, stream *Stream, expectedHint int64) (*streamBuffer, []byte, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("invalid stream context")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r == nil {
		return nil, nil, fmt.Errorf("invalid stream reader")
	}
	if r.isClosed() {
		return nil, nil, os.ErrClosed
	}
	if stream == nil {
		return nil, nil, fmt.Errorf("missing stream")
	}
	if !r.ownsObject(stream.reader, stream.cache) {
		return nil, nil, fmt.Errorf("stream belongs to another reader")
	}
	return stream.decodePooledWithHint(ctx, r, r.warning, expectedHint)
}

// DecodeStreamView 零拷贝借用池化缓冲解码通用流，调用方须在使用完毕后调用返回的release回调归还缓冲且不得持有切片引用
// 入参: ctx 取消上下文, stream 数据流
// 返回: []byte 只读解码数据视图, func() 幂等归还回调, error 解码、关闭或取消错误
func (r *Reader) DecodeStreamView(ctx context.Context, stream *Stream) ([]byte, func(), error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("invalid stream context")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if r == nil {
		return nil, nil, fmt.Errorf("invalid stream reader")
	}
	if r.isClosed() {
		return nil, nil, os.ErrClosed
	}
	if stream == nil {
		return nil, nil, fmt.Errorf("missing stream")
	}
	if !r.ownsObject(stream.reader, stream.cache) {
		return nil, nil, fmt.Errorf("stream belongs to another reader")
	}
	pooled, data, err := stream.decodePooledWithHint(ctx, r, r.warning, 0)
	if err != nil {
		releaseStreamBuffer(pooled)
		return nil, nil, err
	}
	if pooled == nil {
		return data, func() {}, nil
	}
	var holder atomic.Pointer[streamBuffer]
	holder.Store(pooled)
	release := func() {
		if sb := holder.Swap(nil); sb != nil {
			releaseStreamBuffer(sb)
		}
	}
	return data, release, nil
}

// DecodeStream 使用当前阅读器及背景上下文解码通用流过滤器，支持多工作视图并发解码共享流
// 入参: stream 数据流
// 返回: []byte 独立解码数据, error 解码或关闭错误
func (r *Reader) DecodeStream(stream *Stream) ([]byte, error) {
	return r.DecodeStreamContext(context.Background(), stream)
}

// DecodeStreamContext 使用当前阅读器及诊断配置解码通用流过滤器，支持多工作视图并发解码共享流
// 入参: ctx 取消上下文, stream 数据流
// 返回: []byte 独立解码数据, error 解码、关闭或取消错误
func (r *Reader) DecodeStreamContext(ctx context.Context, stream *Stream) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid stream context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("invalid stream reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	if stream == nil {
		return nil, fmt.Errorf("missing stream")
	}
	if !r.ownsObject(stream.reader, stream.cache) {
		return nil, fmt.Errorf("stream belongs to another reader")
	}
	return stream.decodeWith(ctx, r, r.warning)
}

// Decode 解码通用流过滤器（图像专用过滤器由图像解码方法处理），手工构造流须提供直接参数；经Reader.Fork共享后不再调用原Warning回调，源阅读器关闭后返回os.ErrClosed
// 返回: []byte 解码数据, error 解码或关闭错误
func (s *Stream) Decode() ([]byte, error) {
	return s.DecodeContext(context.Background())
}

// DecodeContext 解码通用流过滤器并在处理间检查取消，经Reader.Fork共享后不再调用原Warning回调且源阅读器关闭后返回os.ErrClosed，并发场景请用Reader.DecodeStreamContext
// 入参: ctx 取消上下文
// 返回: []byte 独立解码数据, error 解码、关闭或取消错误
func (s *Stream) DecodeContext(ctx context.Context) ([]byte, error) {
	if s == nil {
		return nil, fmt.Errorf("missing stream")
	}
	if ctx == nil {
		return nil, fmt.Errorf("invalid stream context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.cache != nil && s.cache.isClosed() {
		return nil, os.ErrClosed
	}
	shared := s.cache != nil && s.cache.shared.Load()
	if s.reader != nil && !shared {
		return s.decodeWith(ctx, s.reader, s.reader.warning)
	}
	var warning func(Diagnostic)
	if shared && s.hasWarning {
		warning = func(Diagnostic) {}
	}
	return s.decodeWith(ctx, nil, warning)
}

// decodeWith 按调用方阅读器及诊断策略解码通用流
// 入参: ctx 取消上下文, reader 解析间接过滤器用的阅读器, warning 恢复诊断
// 返回: []byte 独立解码数据, error 解码或取消错误
func (s *Stream) decodeWith(ctx context.Context, reader *Reader, warning func(Diagnostic)) ([]byte, error) {
	return s.decodeWithHint(ctx, reader, warning, 0)
}

// fastSingleFilter 检查常见单标准过滤器且无间接引用参数的零分配快路径
// 入参: reader 关联阅读器
// 返回: Name 过滤器名, Dictionary 解码参数, bool 是否命中零分配快路径
func (s *Stream) fastSingleFilter(reader *Reader) (Name, Dictionary, bool) {
	if s.Dictionary == nil {
		return "", nil, true
	}
	rawFilter := s.Dictionary["Filter"]
	if rawFilter == nil {
		return "", nil, true
	}
	name, ok := rawFilter.(Name)
	if !ok || !isStandardStreamFilter(name) {
		return "", nil, false
	}
	if s.decrypted && name == Name("Crypt") {
		return "", nil, true
	}
	rawParms := s.Dictionary["DecodeParms"]
	if rawParms == nil {
		return name, nil, true
	}
	dict, ok := rawParms.(Dictionary)
	if !ok {
		return "", nil, false
	}
	if (reader != nil || s.filterRefs != nil) && dictionaryHasResolveRef(dict) {
		return "", nil, false
	}
	return name, dict, true
}

// decodeWithHint 按调用方阅读器、诊断策略与末级预期字节数解码通用流并返回独立切片，先借池解压再精确一次分配拷贝消除倍增垃圾
// 入参: ctx 取消上下文, reader 解析间接过滤器用的阅读器, warning 恢复诊断, expectedHint 末级解码预期字节数
// 返回: []byte 独立解码数据, error 解码或取消错误
func (s *Stream) decodeWithHint(ctx context.Context, reader *Reader, warning func(Diagnostic), expectedHint int64) ([]byte, error) {
	pooled, data, err := s.decodePooledWithHint(ctx, reader, warning, expectedHint)
	if err != nil {
		releaseStreamBuffer(pooled)
		return nil, err
	}
	if pooled != nil {
		if cap(pooled.data) > streamBufLargeLimit && cap(data) <= len(data)+len(data)/4+4096 {
			pooled.data = nil
			return data, nil
		}
		out := make([]byte, len(data))
		copy(out, data)
		releaseStreamBuffer(pooled)
		return out, nil
	}
	if len(data) == 0 {
		return []byte{}, nil
	}
	if len(s.Data) > 0 && &data[0] == &s.Data[0] {
		return bytes.Clone(data), nil
	}
	return data, nil
}

// decodePooledWithHint 按预期字节数借池解码通用流并返回只读视图与待归还缓冲句柄，无过滤器时零拷贝直返原始切片
// 入参: ctx 取消上下文, reader 解析间接过滤器用的阅读器, warning 恢复诊断, expectedHint 末级解码预期字节数
// 返回: *streamBuffer 待归还池化缓冲（可能为nil）, []byte 只读解码数据, error 解码或取消错误
func (s *Stream) decodePooledWithHint(ctx context.Context, reader *Reader, warning func(Diagnostic), expectedHint int64) (*streamBuffer, []byte, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("invalid stream context")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var stackFilters [1]Object
	var stackParams [1]Object
	var filters Array
	var params Array
	if singleName, singleDict, fast := s.fastSingleFilter(reader); fast {
		if singleName != "" {
			stackFilters[0] = singleName
			if singleDict != nil {
				stackParams[0] = singleDict
			}
			filters = stackFilters[:]
			params = stackParams[:]
		}
	} else {
		var err error
		filters, params, err = s.filterChainWith(reader, warning)
		if err != nil {
			return nil, nil, err
		}
	}
	return s.decodePooledChain(ctx, filters, params, reader, warning, expectedHint)
}

// decodePooledChain 按已解析过滤器链借池解码流，避免图像等已解链路径重复构造字典与解析过滤器链
// 入参: ctx 取消上下文, filters 已解析过滤器数组, params 已解析参数数组, reader 解析间接过滤器用的阅读器, warning 恢复诊断, expectedHint 末级解码预期字节数
// 返回: *streamBuffer 待归还池化缓冲（可能为nil）, []byte 只读解码数据, error 解码或取消错误
func (s *Stream) decodePooledChain(ctx context.Context, filters, params Array, reader *Reader, warning func(Diagnostic), expectedHint int64) (*streamBuffer, []byte, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("invalid stream context")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	data := s.Data
	var prevPooled *streamBuffer
	for i, filter := range filters {
		if err := ctx.Err(); err != nil {
			releaseStreamBuffer(prevPooled)
			return nil, nil, err
		}
		name := filter.(Name)
		dict, _ := params[i].(Dictionary)
		isIntermediate := i+1 < len(filters)
		var nextPooled *streamBuffer
		var err error
		switch name {
		case "Crypt":
			if i != 0 || dict["Name"] != nil && dict["Name"] != Name("Identity") {
				releaseStreamBuffer(prevPooled)
				return nil, nil, &UnsupportedError{Feature: "stream crypt filter"}
			}
		case "FlateDecode":
			encoded := data
			finalHint := int64(0)
			if !isIntermediate {
				finalHint = expectedHint
			}
			if finalHint == 0 && dict != nil && dict["Predictor"] != nil {
				if pred, perr := integerDefault(dict, "Predictor", 1); perr == nil && pred >= 10 && pred <= 15 {
					if cols, cerr := integerDefault(dict, "Columns", 1); cerr == nil && cols > 0 {
						colors, _ := integerDefault(dict, "Colors", 1)
						bitsPerComp, _ := integerDefault(dict, "BitsPerComponent", 8)
						if colors > 0 && bitsPerComp > 0 && cols <= (1<<20)/colors {
							rowBytes := (cols*colors*bitsPerComp+7)/8 + 1
							if rowBytes >= 256 {
								finalHint = min(rowBytes*256, int64(4<<20))
							}
						}
					}
				}
			}
			hint := estimateFlateCapacityHint(len(encoded), finalHint)
			directSafe := len(encoded) >= 6 && encoded[1]&0x20 == 0 && len(encoded) <= flateDirectMaxInput && (ctx.Done() == nil || len(encoded) <= 4<<20)
			if directSafe {
				nextPooled = acquireStreamBuffer(max(hint, len(encoded)*2) + 1024)
				var out []byte
				out, err = gfxgo.DecompressZlibAppend(nextPooled.data[:0], encoded)
				nextPooled.data = out
				data = out
				err = normalizeGfxZlibErr(err)
			} else {
				br := acquireBytesReader(encoded)
				var zr *gfxgo.ZlibReader
				zr, err = gfxgo.AcquireZlibReader(br)
				if err == nil {
					nextPooled, data, err = readZlibStreamPooled(ctx, zr, hint)
					closeErr := normalizeGfxZlibErr(zr.Close())
					gfxgo.ReleaseZlibReader(zr)
					releaseBytesReader(br)
					if err == nil {
						err = closeErr
					}
				} else {
					releaseBytesReader(br)
					err = normalizeGfxZlibErr(err)
				}
			}
			if err != nil && warning != nil && ctx.Err() == nil && (errors.Is(err, zlib.ErrChecksum) || err == io.ErrUnexpectedEOF && completeFlatePayload(ctx, encoded, int64(len(data)))) {
				message := "Flate checksum truncated; complete compressed data retained"
				if errors.Is(err, zlib.ErrChecksum) {
					message = "Flate checksum mismatch; complete compressed data retained"
				}
				warning(Diagnostic{Message: message})
				err = nil
			}
		case "BrotliDecode":
			encoded := data
			largeWindow := len(encoded) > 0 && encoded[0] == 0x11
			br := acquireBrotliReaderWith(&contextInput{ctx: ctx, reader: bytes.NewReader(encoded)}, largeWindow)
			finalHint := int64(0)
			if !isIntermediate {
				finalHint = expectedHint
			}
			hint := estimateFlateCapacityHint(len(encoded), finalHint)
			nextPooled, data, err = readAllEstimatedPooled(&contextInput{ctx: ctx, reader: br}, hint)
			releaseBrotliReaderWith(br, int64(len(data)), err != nil, largeWindow)
			if warning != nil && ctx.Err() == nil && err != nil && err.Error() == "brotli: excessive input" {
				warning(Diagnostic{Message: "Brotli stream has trailing bytes; complete compressed data retained"})
				err = nil
			}
		case "LZWDecode":
			var early int64
			early, err = integerDefault(dict, "EarlyChange", 1)
			if err == nil {
				finalHint := int64(0)
				if !isIntermediate {
					finalHint = expectedHint
				}
				nextPooled, data, _, err = decodeLZWPooledContext(ctx, data, early, finalHint)
			}
		case "ASCIIHexDecode":
			nextPooled, data, err = decodeASCIIHexPooledContext(ctx, data, warning)
		case "ASCII85Decode":
			nextPooled, data, err = decodeASCII85PooledContext(ctx, data, warning)
		case "RunLengthDecode":
			nextPooled, data, err = decodeRunLengthPooled(ctx, data, warning)
		default:
			releaseStreamBuffer(prevPooled)
			return nil, nil, &UnsupportedError{Feature: "stream filter " + string(name)}
		}
		if name != "Crypt" {
			releaseStreamBuffer(prevPooled)
			prevPooled = nextPooled
		}
		if canceled := ctx.Err(); canceled != nil {
			releaseStreamBuffer(prevPooled)
			return nil, nil, canceled
		}
		if err != nil {
			releaseStreamBuffer(prevPooled)
			return nil, nil, err
		}
		if name == "FlateDecode" || name == "LZWDecode" || name == "BrotliDecode" {
			data, err = restorePredictorContext(ctx, data, dict)
			if err != nil {
				releaseStreamBuffer(prevPooled)
				return nil, nil, err
			}
		}
	}
	if len(filters) == 0 || len(filters) == 1 && filters[0] == Name("Crypt") {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		return nil, data, nil
	}
	return prevPooled, data, nil
}

// pdfObject 实现Object接口
func (*Stream) pdfObject() {}

// cacheFilterRefs 在流进入共享缓存前记录过滤器与解码参数中的间接引用快照，不修改源字典
// 入参: reader 所属阅读器
func (s *Stream) cacheFilterRefs(reader *Reader) {
	if s.Dictionary == nil {
		return
	}
	filter, parms := s.Dictionary["Filter"], s.Dictionary["DecodeParms"]
	if !objectContainsReference(filter) && !objectContainsReference(parms) {
		return
	}
	refs := make(map[Reference]filterRefEntry)
	var capture func(Object)
	capture = func(value Object) {
		if value == nil {
			return
		}
		if ref, ok := value.(Reference); ok {
			if _, exists := refs[ref]; exists {
				return
			}
			resolved, err := reader.Resolve(ref)
			refs[ref] = filterRefEntry{value: resolved, err: err}
			if err != nil {
				return
			}
			value = resolved
		}
		switch v := value.(type) {
		case Array:
			for _, item := range v {
				capture(item)
			}
		case Dictionary:
			for key, item := range v {
				if key == "JBIG2Globals" {
					continue
				}
				capture(item)
			}
		}
	}
	capture(filter)
	capture(parms)
	if len(refs) != 0 {
		s.filterRefs = refs
	}
}

// filterChain 解析过滤器及解码参数的间接引用，不修改源字典
// 入参: reader 关联阅读器，nil时优先使用只读快照且不访问阅读器
// 返回: Array 过滤器, Array 对应参数, error 错误信息
func (s *Stream) filterChain(reader *Reader) (Array, Array, error) {
	var warning func(Diagnostic)
	if reader != nil {
		warning = reader.warning
	}
	return s.filterChainWith(reader, warning)
}

// filterChainWith 按指定阅读器与诊断回调解析过滤器及解码参数，不修改源字典
// 入参: reader 关联阅读器，nil时优先使用只读快照, warning 恢复诊断回调
// 返回: Array 过滤器, Array 对应参数, error 错误信息
func (s *Stream) filterChainWith(reader *Reader, warning func(Diagnostic)) (Array, Array, error) {
	resolve := func(value Object) (Object, error) {
		if reader != nil {
			return reader.Resolve(value)
		}
		if s.filterRefs != nil {
			if ref, ok := value.(Reference); ok {
				if entry, exists := s.filterRefs[ref]; exists {
					return entry.value, entry.err
				}
			}
		}
		return value, nil
	}
	filter, err := resolve(s.Dictionary["Filter"])
	if err != nil {
		return nil, nil, err
	}
	if filter == nil {
		return nil, nil, nil
	}
	parameters, err := resolve(s.Dictionary["DecodeParms"])
	if err != nil {
		return nil, nil, err
	}
	var filters Array
	switch v := filter.(type) {
	case Name:
		filters = Array{v}
	case Array:
		filters = append(Array(nil), v...)
	default:
		return nil, nil, fmt.Errorf("invalid stream filter")
	}
	params := make(Array, len(filters))
	switch v := parameters.(type) {
	case nil:
	case Dictionary:
		if len(filters) != 1 {
			return nil, nil, fmt.Errorf("invalid filter parameters")
		}
		params[0] = v
	case Array:
		if len(v) != len(filters) {
			if warning == nil {
				return nil, nil, fmt.Errorf("filter parameter count mismatch")
			}
			warning(Diagnostic{Message: "filter parameter count mismatch; positional parameters and missing defaults retained"})
		}
		copy(params, v)
	default:
		return nil, nil, fmt.Errorf("invalid filter parameters")
	}
	for i, filter := range filters {
		filters[i], err = resolve(filter)
		if err != nil {
			return nil, nil, err
		}
		filterName, ok := filters[i].(Name)
		if !ok {
			return nil, nil, fmt.Errorf("filter is not a name")
		}
		if warning != nil && !isStandardStreamFilter(filterName) {
			if name, ok := streamFilterAliases[filterName]; ok {
				warning(Diagnostic{Message: "abbreviated stream filter expanded: " + string(filterName)})
				filterName = name
				filters[i] = name
			} else {
				for _, name := range [...]Name{"FlateDecode", "BrotliDecode", "LZWDecode", "ASCIIHexDecode", "ASCII85Decode", "RunLengthDecode", "CCITTFaxDecode", "DCTDecode", "JPXDecode", "JXLDecode", "JBIG2Decode", "Crypt"} {
					if strings.EqualFold(string(filterName), string(name)) {
						warning(Diagnostic{Message: "stream filter name case normalized: " + string(filterName)})
						filters[i] = name
						break
					}
				}
			}
		}
		params[i], err = resolve(params[i])
		if err != nil {
			return nil, nil, err
		}
		if params[i] != nil {
			dict, ok := params[i].(Dictionary)
			if !ok {
				return nil, nil, fmt.Errorf("invalid decode parameters")
			}
			if (reader != nil || s.filterRefs != nil) && dictionaryHasResolveRef(dict) {
				resolved := make(Dictionary, len(dict))
				for key, value := range dict {
					if key == "JBIG2Globals" {
						resolved[key] = value
						continue
					}
					resolved[key], err = resolve(value)
					if err != nil {
						return nil, nil, err
					}
				}
				params[i] = resolved
			}
		}
	}
	if s.decrypted && len(filters) > 0 && filters[0] == Name("Crypt") {
		return filters[1:], params[1:], nil
	}
	return filters, params, nil
}

// Read 检查取消状态后读取数据
// 入参: p 数据缓冲区
// 返回: int 已读字节数, error 读取错误
func (r *contextInput) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// Validate 检查压缩档位、画质及精度范围
// 返回: error 参数错误
func (o CompressionOptions) Validate() error {
	if o.Mode > CompressionLossy || o.Level > CompressionStrong || o.Quality < 0 || o.Quality > 100 || o.MaxDPI < 0 {
		return fmt.Errorf("invalid compression options")
	}
	return nil
}

// ImageQuality 返回有损编码使用的画质
// 返回: int 编码画质
func (o CompressionOptions) ImageQuality() int {
	if o.Quality == 0 {
		switch o.Level {
		case CompressionMedium:
			return 60
		case CompressionStrong:
			return 40
		default:
			return 85
		}
	}
	return o.Quality
}

// ImageDPI 返回嵌入图片的降采样目标精度，0表示不降采样
// 返回: int 目标精度
func (o CompressionOptions) ImageDPI() int {
	if o.Mode != CompressionLossy {
		return 0
	}
	if o.MaxDPI != 0 {
		return o.MaxDPI
	}
	switch o.Level {
	case CompressionMedium:
		return 150
	case CompressionStrong:
		return 96
	default:
		return 0
	}
}
