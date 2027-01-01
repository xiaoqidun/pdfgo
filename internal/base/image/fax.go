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

package image

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/bits"
	"strings"
)

// 传真一维游程查表分类枚举
const (
	faxRunInvalid uint8 = iota
	faxRunTerm
	faxRunMakeUp
	faxRunExt
)

// 传真二维特殊模式编码常量
const (
	faxModeHoriz   int8 = 4
	faxModePass    int8 = 5
	faxModeUncomp  int8 = 6
	faxModeExt     int8 = 7
	faxModeInvalid int8 = 8
)

// 传真一维游程码表原始比特串常量
const (
	faxWhiteCodes = `00110101 000111 0111 1000 1011 1100 1110 1111 10011 10100 00111 01000 001000 000011 110100 110101
	101010 101011 0100111 0001100 0001000 0010111 0000011 0000100 0101000 0101011 0010011 0100100 0011000 00000010 00000011 00011010
	00011011 00010010 00010011 00010100 00010101 00010110 00010111 00101000 00101001 00101010 00101011 00101100 00101101 00000100 00000101 00001010
	00001011 01010010 01010011 01010100 01010101 00100100 00100101 01011000 01011001 01011010 01011011 01001010 01001011 00110010 00110011 00110100
	11011 10010 010111 0110111 00110110 00110111 01100100 01100101 01101000 01100111 011001100 011001101 011010010 011010011 011010100 011010101
	011010110 011010111 011011000 011011001 011011010 011011011 010011000 010011001 010011010 011000 010011011`
	faxBlackCodes = `0000110111 010 11 10 011 0011 0010 00011 000101 000100 0000100 0000101 0000111 00000100 00000111 000011000
	0000010111 0000011000 0000001000 00001100111 00001101000 00001101100 00000110111 00000101000 00000010111 00000011000 000011001010 000011001011 000011001100 000011001101 000001101000 000001101001
	000001101010 000001101011 000011010010 000011010011 000011010100 000011010101 000011010110 000011010111 000001101100 000001101101 000011011010 000011011011 000001010100 000001010101 000001010110 000001010111
	000001100100 000001100101 000001010010 000001010011 000000100100 000000110111 000000111000 000000100111 000000101000 000001011000 000001011001 000000101011 000000101100 000001011010 000001100110 000001100111
	0000001111 000011001000 000011001001 000001011011 000000110011 000000110100 000000110101 0000001101100 0000001101101 0000001001010 0000001001011 0000001001100 0000001001101 0000001110010 0000001110011 0000001110100
	0000001110101 0000001110110 0000001110111 0000001010010 0000001010011 0000001010100 0000001010101 0000001011010 0000001011011 0000001100100 0000001100101`
	faxExtCodes = ` 00000001000 00000001100 00000001101 000000010010 000000010011 000000010100 000000010101 000000010110 000000010111 000000011100 000000011101 000000011110 000000011111`
)

// faxRunTables 保存13-bit静态白/黑游程查找表，使用ITU-T T.4表2、表3的终止码、补充码和扩展补充码
var faxRunTables = [2][1 << 13]faxRunEntry{
	buildFaxRunTable(faxWhiteCodes),
	buildFaxRunTable(faxBlackCodes),
}

// faxEncTables 保存白/黑游程一维编码查找表（0..63终止码、64..90补充码、91..103扩展补充码）
var faxEncTables = [2][104]faxEncEntry{
	buildFaxEncTable(faxWhiteCodes),
	buildFaxEncTable(faxBlackCodes),
}

// faxModeTable 保存7-bit二维模式快速查找表
var faxModeTable = buildFaxModeTable()

// FaxConfig 配置ITU-T T.4/T.6传真解码参数
type FaxConfig struct {
	Source      io.Reader
	Data        []byte
	Context     context.Context
	Width       int
	Height      int
	K           int
	EndOfLine   bool
	Align       bool
	Invert      bool
	EndOfBlock  bool
	AllowDamage int
	Unsupported func(feature string) error
}

// faxNode 保存构建静态查表时使用的临时前缀树节点
type faxNode struct {
	next [2]int
	run  int
}

// faxRunEntry 保存13-bit游程查表单项结果
type faxRunEntry struct {
	run  int16
	bits uint8
	kind uint8
}

// faxEncEntry 保存一维游程霍夫曼编码值与有效位长
type faxEncEntry struct {
	code uint16
	bits uint8
}

// faxBitWriter 将T.6比特码字按MSB优先打包为字节流
type faxBitWriter struct {
	out   []byte
	acc   uint64
	count uint
}

// faxModeEntry 保存7-bit二维模式查表单项结果
type faxModeEntry struct {
	mode int8
	bits uint8
}

// faxReader 按行解码T.4与T.6编码，使用uint64位缓冲、静态查表与单调参考行游标
type faxReader struct {
	source                         io.Reader
	data                           []byte
	pos                            int
	useSlice                       bool
	ctx                            context.Context
	bits                           uint64
	available                      uint
	byteBuf                        [1]byte
	width, height, rows, offset    int
	mixed, eol, align, invert, eob bool
	group4                         bool
	directInvert                   bool
	trackZeros                     bool
	allowDamage, damage            int
	previousDamaged                bool
	resynced                       bool
	trailingZeros                  int
	done                           bool
	row, previous, whiteRow        []byte
	changes                        []int
	pending                        []int
	err                            error
	unsupported                    func(string) error
}

// buildFaxRunTable 将ITU-T T.4一维游程码表编译为13-bit直接查表
// 入参: codes 终止码和补充码字符串
// 返回: [1 << 13]faxRunEntry 静态查表
func buildFaxRunTable(codes string) [1 << 13]faxRunEntry {
	words := strings.Fields(codes + faxExtCodes)
	nodes := []faxNode{{run: -1}}
	for n, word := range words {
		index := 0
		for _, ch := range word {
			b := int(ch - '0')
			if nodes[index].next[b] == 0 {
				nodes[index].next[b] = len(nodes)
				nodes = append(nodes, faxNode{run: -1})
			}
			index = nodes[index].next[b]
		}
		run := n
		if n >= 64 && n < 91 {
			run = (n - 63) * 64
		} else if n >= 91 {
			run = 1792 + (n-91)*64
		}
		nodes[index].run = run
	}
	var table [1 << 13]faxRunEntry
	for code := 0; code < 1<<13; code++ {
		node := 0
		val := uint64(0)
		var entry faxRunEntry
		for length := 1; length <= 13; length++ {
			bit := (code >> (13 - length)) & 1
			val = val<<1 | uint64(bit)
			if node != 0 || length == 1 {
				node = nodes[node].next[bit]
			}
			if node == 0 {
				if val == 0 && length < 9 {
					continue
				}
				if val == 1 && length == 9 {
					entry = faxRunEntry{run: int16((code >> 1) & 7), bits: 9, kind: faxRunExt}
					break
				}
				entry = faxRunEntry{bits: uint8(length), kind: faxRunInvalid}
				break
			}
			if nodes[node].run >= 0 {
				kind := faxRunTerm
				if nodes[node].run >= 64 {
					kind = faxRunMakeUp
				}
				entry = faxRunEntry{run: int16(nodes[node].run), bits: uint8(length), kind: kind}
				break
			}
		}
		table[code] = entry
	}
	return table
}

// buildFaxModeTable 将ITU-T T.4/T.6二维模式码表编译为7-bit直接查表
// 返回: [1 << 7]faxModeEntry 静态查表
func buildFaxModeTable() [1 << 7]faxModeEntry {
	var table [1 << 7]faxModeEntry
	for raw := 0; raw < 1<<7; raw++ {
		code := uint64(0)
		entry := faxModeEntry{mode: faxModeInvalid, bits: 7}
		for n := 1; n <= 7; n++ {
			bit := (raw >> (7 - n)) & 1
			code = code<<1 | uint64(bit)
			switch {
			case n == 1 && code == 1:
				entry = faxModeEntry{mode: 0, bits: 1}
			case n == 3 && code == 1:
				entry = faxModeEntry{mode: faxModeHoriz, bits: 3}
			case n == 3 && code >= 2:
				entry = faxModeEntry{mode: int8(int(code)*2 - 5), bits: 3}
			case n == 4 && code == 1:
				entry = faxModeEntry{mode: faxModePass, bits: 4}
			case n == 6 && code >= 2:
				entry = faxModeEntry{mode: int8(int(code)*4 - 10), bits: 6}
			case n == 7 && code >= 2:
				entry = faxModeEntry{mode: int8(int(code)*6 - 15), bits: 7}
			case n == 7 && code == 1:
				entry = faxModeEntry{mode: faxModeExt, bits: 7}
			default:
				continue
			}
			break
		}
		table[raw] = entry
	}
	return table
}

// buildFaxEncTable 将ITU-T T.4游程码字符串编译为编码查找表
// 入参: codes 终止码和补充码字符串
// 返回: [104]faxEncEntry 编码查表
func buildFaxEncTable(codes string) [104]faxEncEntry {
	var table [104]faxEncEntry
	words := strings.Fields(codes + faxExtCodes)
	for i, word := range words {
		var code uint16
		for _, ch := range word {
			code = code<<1 | uint16(ch-'0')
		}
		table[i] = faxEncEntry{code: code, bits: uint8(len(word))}
	}
	return table
}

// faxRowChanges 提取单行按MSB打包二值图像的颜色跳变列坐标（bit 1为白、bit 0为黑），使用64位字异或与前导零批量定位并附带3个width哨兵
// 入参: row 单行字节切片, width 图像宽度, dst 可复用坐标切片
// 返回: []int 跳变坐标列表
func faxRowChanges(row []byte, width int, dst []int) []int {
	dst = dst[:0]
	color := 0
	fill := ^uint64(0)
	x := 0
	for x+64 <= width {
		w := binary.BigEndian.Uint64(row[x>>3:])
		diff := w ^ fill
		for diff != 0 {
			lz := bits.LeadingZeros64(diff)
			dst = append(dst, x+lz)
			color ^= 1
			fill = ^fill
			if lz == 63 {
				break
			}
			shift := uint(lz + 1)
			diff = ((^diff) << shift) >> shift
		}
		x += 64
	}
	for x < width {
		b := row[x>>3]
		bitOff := x & 7
		if bitOff == 0 && x+8 <= width {
			if (color == 0 && b == 0xff) || (color == 1 && b == 0x00) {
				x += 8
				continue
			}
		}
		pixel := 0
		if b&(0x80>>uint(bitOff)) == 0 {
			pixel = 1
		}
		if pixel != color {
			dst = append(dst, x)
			color = pixel
		}
		x++
	}
	return append(dst, width, width, width)
}

// EncodeFaxGroup4 将逐行MSB对齐的1-bit二值图像（bit 1为白、bit 0为黑）无损编码为ITU-T T.6 (CCITT Group 4)流
// 输出含标准EOFB结束标记，适配PDF CCITTFaxDecode默认BlackIs1=false与K=-1参数
// 入参: ctx 取消上下文, data 原始逐行对齐1-bit字节, width 图像宽度, height 图像高度
// 返回: []byte CCITT Group 4编码流, error 参数或取消错误
func EncodeFaxGroup4(ctx context.Context, data []byte, width, height int) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("invalid CCITT Group 4 image dimensions")
	}
	rowBytes := (width-1)/8 + 1
	if int64(rowBytes) > math.MaxInt64/int64(height) || int64(len(data)) != int64(rowBytes)*int64(height) {
		return nil, fmt.Errorf("invalid CCITT Group 4 image dimensions")
	}
	bw := faxBitWriter{out: make([]byte, 0, max(64, len(data)/4))}
	prev := make([]int, 3, min(width+3, 1024))
	prev[0], prev[1], prev[2] = width, width, width
	curr := make([]int, 0, min(width+3, 1024))
	for y := 0; y < height; y++ {
		if ctx != nil && y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		curr = faxRowChanges(data[y*rowBytes:(y+1)*rowBytes], width, curr)
		a0 := -1
		color := 0
		cIdx := 0
		pIdx := 0
		for a0 < width {
			for curr[cIdx] <= a0 || (cIdx&1) != color {
				cIdx++
			}
			a1 := curr[cIdx]
			if pIdx > 0 {
				pIdx--
			}
			for prev[pIdx] <= a0 || (pIdx&1) != color {
				pIdx++
			}
			b1 := prev[pIdx]
			b2 := prev[pIdx+1]
			if b2 < a1 {
				bw.write(1, 4)
				a0 = b2
				continue
			}
			d := a1 - b1
			if d >= -3 && d <= 3 {
				switch d {
				case 0:
					bw.write(1, 1)
				case 1:
					bw.write(3, 3)
				case -1:
					bw.write(2, 3)
				case 2:
					bw.write(3, 6)
				case -2:
					bw.write(2, 6)
				case 3:
					bw.write(3, 7)
				case -3:
					bw.write(2, 7)
				}
				a0 = a1
				color ^= 1
				continue
			}
			a2 := width
			if a1 < width {
				a2 = curr[cIdx+1]
			}
			start := a0
			if start < 0 {
				start = 0
			}
			bw.write(1, 3)
			bw.writeRun(color, a1-start)
			bw.writeRun(color^1, a2-a1)
			a0 = a2
		}
		prev, curr = curr, prev
	}
	bw.write(0x001001, 24)
	bw.flush()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return bw.out, nil
}

// NewFaxReader 创建按行解码T.4与T.6编码的传真流读取器
// 入参: cfg 解码配置
// 返回: io.Reader 逐行字节对齐像素流
func NewFaxReader(cfg FaxConfig) io.Reader {
	rowLen := (cfg.Width + 7) >> 3
	row := make([]byte, rowLen)
	var previous, whiteRow []byte
	if cfg.AllowDamage != 0 {
		previous = make([]byte, rowLen)
	}
	directInvert := cfg.Invert && cfg.AllowDamage == 0
	if !directInvert {
		whiteRow = make([]byte, rowLen)
		for i := range whiteRow {
			whiteRow[i] = 255
		}
	}
	useSlice := cfg.Data != nil
	changesCap := min(max(cfg.Width/4, 16), 4096)
	changes := make([]int, 1, changesCap)
	changes[0] = cfg.Width
	pending := make([]int, 0, changesCap)
	return &faxReader{
		source:       cfg.Source,
		data:         cfg.Data,
		useSlice:     useSlice,
		ctx:          cfg.Context,
		width:        cfg.Width,
		height:       cfg.Height,
		row:          row,
		previous:     previous,
		whiteRow:     whiteRow,
		offset:       rowLen,
		changes:      changes,
		pending:      pending,
		mixed:        cfg.K > 0,
		group4:       cfg.K < 0,
		eol:          cfg.EndOfLine,
		align:        cfg.Align,
		invert:       cfg.Invert,
		eob:          cfg.EndOfBlock,
		directInvert: directInvert,
		trackZeros:   cfg.AllowDamage > 0 && cfg.EndOfLine,
		allowDamage:  cfg.AllowDamage,
		unsupported:  cfg.Unsupported,
	}
}

// unsupportedErr 构造不支持传真特性的错误对象
// 入参: feature 特性描述
// 返回: error 错误信息
func (r *faxReader) unsupportedErr(feature string) error {
	if r.unsupported != nil {
		return r.unsupported(feature)
	}
	return fmt.Errorf("unsupported %s", feature)
}

// refillSlice 从内存切片尽可能向uint64高位左对齐缓冲装填最多56至64位
func (r *faxReader) refillSlice() {
	if r.available > 56 || r.pos >= len(r.data) {
		return
	}
	if r.pos+8 <= len(r.data) {
		v := binary.BigEndian.Uint64(r.data[r.pos:])
		consumed := (64 - r.available) >> 3
		clearBits := 64 - (consumed << 3)
		r.bits |= (v >> clearBits) << (clearBits - r.available)
		r.pos += int(consumed)
		r.available += consumed << 3
		return
	}
	for r.available <= 56 && r.pos < len(r.data) {
		r.bits |= uint64(r.data[r.pos]) << (56 - r.available)
		r.pos++
		r.available += 8
	}
}

// readByte 向uint64位缓冲精确补读1个字节，不越过输入边界
// 返回: error 读取或EOF错误
func (r *faxReader) readByte() error {
	if r.useSlice {
		if r.pos >= len(r.data) {
			return io.EOF
		}
		r.bits |= uint64(r.data[r.pos]) << (56 - r.available)
		r.pos++
		r.available += 8
		return nil
	}
	if _, err := io.ReadFull(r.source, r.byteBuf[:]); err != nil {
		return err
	}
	r.bits |= uint64(r.byteBuf[0]) << (56 - r.available)
	r.available += 8
	return nil
}

// consume 消费当前高位左对齐缓冲中的指定位数并在坏行恢复模式下追踪尾随零数量
// 入参: count 位数
func (r *faxReader) consume(count uint) {
	if count == 0 {
		return
	}
	if r.trackZeros {
		v := r.bits >> (64 - count)
		if v == 0 {
			r.trailingZeros = min(11, r.trailingZeros+int(count))
		} else {
			r.trailingZeros = bits.TrailingZeros64(v)
		}
	}
	r.bits <<= count
	r.available -= count
}

// peek 取得至少count位未消费编码位
// 入参: count 所需位数
// 返回: uint64 编码位, error 输入错误
func (r *faxReader) peek(count uint) (uint64, error) {
	if count == 0 {
		return 0, nil
	}
	if r.available < count {
		if r.useSlice {
			r.refillSlice()
			if r.available < count {
				return 0, io.EOF
			}
		} else {
			for r.available < count {
				if err := r.readByte(); err != nil {
					return 0, err
				}
			}
		}
	}
	return r.bits >> (64 - count), nil
}

// take 消费并返回指定数量的编码位
// 入参: count 位数
// 返回: uint64 编码值, error 输入错误
func (r *faxReader) take(count uint) (uint64, error) {
	if count == 0 {
		return 0, nil
	}
	v, err := r.peek(count)
	if err != nil {
		return 0, err
	}
	r.consume(count)
	return v, nil
}

// consumeFillToOne 消费连续填充零位直至消费紧随其后的单个1位
// 返回: error 输入或取消错误
func (r *faxReader) consumeFillToOne() error {
	for checks := 0; ; checks++ {
		if r.available == 0 {
			if r.useSlice {
				if r.ctx != nil && checks&63 == 0 {
					if err := r.ctx.Err(); err != nil {
						return err
					}
				}
				r.refillSlice()
				if r.available == 0 {
					return io.EOF
				}
			} else {
				if err := r.readByte(); err != nil {
					return err
				}
			}
		}
		if r.bits == 0 {
			r.consume(r.available)
			continue
		}
		lz := uint(bits.LeadingZeros64(r.bits))
		if lz >= r.available {
			r.consume(r.available)
			continue
		}
		r.consume(lz + 1)
		return nil
	}
}

// marker 使用单次peek(12)判定并消费可选或必需的EOL及其前导填充位
// 入参: required 是否必须存在EOL
// 返回: bool 是否读取标记, error 编码错误
func (r *faxReader) marker(required bool) (bool, error) {
	if r.useSlice {
		if r.available < 12 {
			r.refillSlice()
		}
		if r.available < 12 {
			if !required {
				return false, nil
			}
			return false, io.EOF
		}
		v := r.bits >> 52
		if v > 1 {
			if required {
				return false, fmt.Errorf("missing CCITT end-of-line marker")
			}
			return false, nil
		}
		if v == 1 {
			r.consume(12)
			return true, nil
		}
		r.consume(12)
		if err := r.consumeFillToOne(); err != nil {
			return false, err
		}
		return true, nil
	}
	if !required {
		for r.available < 12 {
			if r.available > 0 {
				check := min(r.available, uint(11))
				if r.bits>>(64-check) != 0 {
					return false, nil
				}
			}
			err := r.readByte()
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return false, nil
			}
			if err != nil {
				return false, err
			}
		}
	} else {
		for r.available < 12 {
			if err := r.readByte(); err != nil {
				return false, err
			}
		}
	}
	v := r.bits >> 52
	if v > 1 {
		if required {
			return false, fmt.Errorf("missing CCITT end-of-line marker")
		}
		return false, nil
	}
	if v == 1 {
		r.consume(12)
		return true, nil
	}
	r.consume(12)
	if err := r.consumeFillToOne(); err != nil {
		return false, err
	}
	return true, nil
}

// run 使用13-bit静态白/黑查表解码一个颜色游程，累加补充码直至终止码
// 入参: black 是否读取黑色游程, remaining 剩余像素数
// 返回: int 游程长度或未压缩模式标记-1, error 编码错误
func (r *faxReader) run(black bool, remaining int) (int, error) {
	table := &faxRunTables[0]
	if black {
		table = &faxRunTables[1]
	}
	total := 0
	for {
		var entry faxRunEntry
		if r.useSlice {
			if r.available < 13 {
				r.refillSlice()
			}
			entry = table[r.bits>>51]
			if uint(entry.bits) > r.available {
				return 0, io.EOF
			}
		} else {
			for {
				if r.available > 0 {
					entry = table[r.bits>>51]
					if uint(entry.bits) <= r.available {
						break
					}
				}
				if err := r.readByte(); err != nil {
					return 0, err
				}
			}
		}
		switch entry.kind {
		case faxRunTerm:
			r.consume(uint(entry.bits))
			n := int(entry.run)
			if n > remaining-total {
				return 0, fmt.Errorf("CCITT run exceeds row width")
			}
			return total + n, nil
		case faxRunMakeUp:
			r.consume(uint(entry.bits))
			n := int(entry.run)
			if n > remaining-total {
				return 0, fmt.Errorf("CCITT run exceeds row width")
			}
			total += n
		case faxRunExt:
			r.consume(9)
			if total != 0 {
				return 0, fmt.Errorf("invalid CCITT run code")
			}
			extension, err := r.peek(3)
			if err != nil {
				return 0, err
			}
			if extension == 7 {
				r.consume(3)
				return -1, nil
			}
			return 0, r.unsupportedErr("CCITT one-dimensional extension")
		default:
			r.consume(uint(entry.bits))
			return 0, fmt.Errorf("invalid CCITT run code")
		}
	}
}

// mode 使用7-bit静态查表解码传真二维模式，水平为4、跳过为5、未压缩为6，其余为垂直偏移
// 返回: int 模式, error 编码错误
func (r *faxReader) mode() (int, error) {
	var entry faxModeEntry
	if r.useSlice {
		if r.available < 7 {
			r.refillSlice()
		}
		entry = faxModeTable[r.bits>>57]
		if uint(entry.bits) > r.available {
			return 0, io.EOF
		}
	} else {
		for {
			if r.available > 0 {
				entry = faxModeTable[r.bits>>57]
				if uint(entry.bits) <= r.available {
					break
				}
			}
			if err := r.readByte(); err != nil {
				return 0, err
			}
		}
	}
	r.consume(uint(entry.bits))
	if entry.mode == faxModeExt {
		extension, err := r.peek(3)
		if err != nil {
			return 0, err
		}
		if extension == 7 {
			r.consume(3)
			return int(faxModeUncomp), nil
		}
		return 0, r.unsupportedErr("CCITT two-dimensional extension")
	}
	if entry.mode == faxModeInvalid {
		return 0, fmt.Errorf("invalid CCITT two-dimensional code")
	}
	return int(entry.mode), nil
}

// uncompressed 读取T.4表5的未压缩图像片段和退出颜色标记
// 入参: x 当前像素, black 当前游程颜色, changes 已解码的变化位置
// 返回: int 下一像素, bool 下一游程颜色, []int 变化位置, error 编码错误
func (r *faxReader) uncompressed(x int, black bool, changes []int) (int, bool, []int, error) {
	for {
		zeros := 0
		for {
			bit, err := r.take(1)
			if err != nil {
				return x, black, changes, err
			}
			if bit != 0 {
				break
			}
			zeros++
			if zeros > 10 {
				return x, black, changes, fmt.Errorf("invalid CCITT uncompressed code")
			}
		}
		white := zeros
		if zeros >= 6 {
			white -= 6
		}
		if white > r.width-x || zeros < 5 && white == r.width-x {
			return x, black, changes, fmt.Errorf("CCITT uncompressed data exceeds row width")
		}
		if white > 0 {
			if black {
				changes = append(changes, x)
				black = false
			}
			x += white
		}
		if zeros < 5 {
			if !black {
				changes = append(changes, x)
				black = true
			}
			r.black(x, x+1)
			x++
		}
		if zeros >= 6 {
			tag, err := r.take(1)
			if err != nil {
				return x, black, changes, err
			}
			if black != (tag != 0) {
				changes = append(changes, x)
			}
			return x, tag != 0, changes, nil
		}
	}
}

// black 将黑色游程写入逐行字节对齐的图像样本，使用字节掩码与块填充避免逐位循环
// 入参: start 起始像素, end 结束像素
func (r *faxReader) black(start, end int) {
	if start >= end {
		return
	}
	sByte := start >> 3
	eByte := end >> 3
	sOff := uint(start & 7)
	eOff := uint(end & 7)
	if r.directInvert {
		if sByte == eByte {
			r.row[sByte] |= byte(0xFF>>sOff) &^ byte(0xFF>>eOff)
			return
		}
		if sOff != 0 {
			r.row[sByte] |= byte(0xFF >> sOff)
			sByte++
		}
		for i := sByte; i < eByte; i++ {
			r.row[i] = 0xFF
		}
		if eOff != 0 {
			r.row[eByte] |= ^byte(0xFF >> eOff)
		}
		return
	}
	if sByte == eByte {
		r.row[sByte] &^= byte(0xFF>>sOff) &^ byte(0xFF>>eOff)
		return
	}
	if sOff != 0 {
		r.row[sByte] &^= byte(0xFF >> sOff)
		sByte++
	}
	clear(r.row[sByte:eByte])
	if eOff != 0 {
		r.row[eByte] &^= ^byte(0xFF >> eOff)
	}
}

// decodeRow 按一维游程或二维单调参考行游标生成当前行
// 入参: oneD 是否为一维编码
// 返回: []int 当前行变化位置, error 编码错误
func (r *faxReader) decodeRow(oneD bool) ([]int, error) {
	changes := r.pending[:0]
	x, black := 0, false
	width := r.width
	maxSteps := 2*uint64(width) + 2
	if oneD {
		for steps := uint64(0); x < width; steps++ {
			if steps > maxSteps {
				return nil, fmt.Errorf("CCITT row does not advance")
			}
			length, err := r.run(black, width-x)
			if err != nil {
				return nil, err
			}
			if length < 0 {
				x, black, changes, err = r.uncompressed(x, black, changes)
				if err != nil {
					return nil, err
				}
				continue
			}
			if black && length > 0 {
				r.black(x, x+length)
			}
			x += length
			changes = append(changes, x)
			black = !black
		}
		if len(changes) == 0 || changes[len(changes)-1] != width {
			changes = append(changes, width)
		}
		return changes, nil
	}
	refChanges := r.changes
	refLen := len(refChanges)
	refIdx := 0
	useSlice := r.useSlice && !r.trackZeros
	for steps := uint64(0); x < width; steps++ {
		if steps > maxSteps {
			return nil, fmt.Errorf("CCITT row does not advance")
		}
		if steps > 0 {
			for refIdx < refLen && refChanges[refIdx] <= x {
				refIdx++
			}
		}
		idx := refIdx
		if (idx&1 == 1) != black {
			idx++
		}
		b1, b2 := width, width
		if idx < refLen {
			b1 = refChanges[idx]
		}
		if idx+1 < refLen {
			b2 = refChanges[idx+1]
		}
		if useSlice {
			if r.available < 7 {
				r.refillSlice()
			}
			if r.available >= 1 && r.bits>>63 == 1 {
				r.bits <<= 1
				r.available--
				if b1 < x || b1 > width {
					return nil, fmt.Errorf("invalid CCITT vertical or pass position")
				}
				if black && b1 > x {
					r.black(x, b1)
				}
				x = b1
				changes = append(changes, x)
				black = !black
				continue
			}
		}
		mode, err := r.mode()
		if err != nil {
			return nil, err
		}
		switch mode {
		case int(faxModeUncomp):
			x, black, changes, err = r.uncompressed(x, black, changes)
			if err != nil {
				return nil, err
			}
			continue
		case int(faxModeHoriz):
			first, err := r.run(black, width-x)
			if err != nil {
				return nil, err
			}
			if first < 0 {
				return nil, fmt.Errorf("CCITT extension inside horizontal run")
			}
			second, err := r.run(!black, width-x-first)
			if err != nil {
				return nil, err
			}
			if second < 0 {
				return nil, fmt.Errorf("CCITT extension inside horizontal run")
			}
			if black {
				if first > 0 {
					r.black(x, x+first)
				}
			} else if second > 0 {
				r.black(x+first, x+first+second)
			}
			x += first + second
			changes = append(changes, x-second, x)
			continue
		case int(faxModePass):
			if b2 < x || b2 > width {
				return nil, fmt.Errorf("invalid CCITT vertical or pass position")
			}
			if black && b2 > x {
				r.black(x, b2)
			}
			x = b2
			continue
		default:
			end := b1 + mode
			if end < x || end > width {
				return nil, fmt.Errorf("invalid CCITT vertical or pass position")
			}
			if black && end > x {
				r.black(x, end)
			}
			x = end
			changes = append(changes, x)
			black = !black
		}
	}
	if len(changes) == 0 || changes[len(changes)-1] != width {
		changes = append(changes, width)
	}
	return changes, nil
}

// rowMode 识别行编码模式及RTC、EOFB终止标记，不越过有效编码边界
// 入参: resynced 当前行起始EOL是否已由坏行重同步消费
// 返回: bool 是否为一维编码, error 编码结束或错误
func (r *faxReader) rowMode(resynced bool) (bool, error) {
	if r.group4 {
		if r.useSlice {
			if r.available < 24 {
				r.refillSlice()
			}
			if r.available >= 11 {
				if r.bits>>53 != 0 {
					return false, nil
				}
			} else {
				if r.available > 0 && r.bits>>(64-r.available) != 0 {
					return false, nil
				}
				return false, io.ErrUnexpectedEOF
			}
			if r.available < 24 {
				return false, io.ErrUnexpectedEOF
			}
			value := r.bits >> 40
			r.consume(24)
			if value != 0x001001 {
				return false, fmt.Errorf("invalid CCITT end-of-block marker")
			}
			r.done = true
			return false, io.EOF
		}
		for r.available < 11 {
			if r.available > 0 && r.bits>>(64-r.available) != 0 {
				return false, nil
			}
			err := r.readByte()
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return false, io.ErrUnexpectedEOF
			}
			if err != nil {
				return false, err
			}
		}
		if r.bits>>53 != 0 {
			return false, nil
		}
		value, err := r.take(24)
		if err != nil {
			return false, err
		}
		if value != 0x001001 {
			return false, fmt.Errorf("invalid CCITT end-of-block marker")
		}
		r.done = true
		return false, io.EOF
	}
	marked := resynced
	if !marked {
		var err error
		marked, err = r.marker(r.eol)
		if err != nil {
			return false, err
		}
	}
	if !marked && !r.eol {
		if r.useSlice {
			if r.available < 11 {
				r.refillSlice()
			}
			if r.available < 11 && (r.available == 0 || r.bits>>(64-r.available) == 0) {
				return false, io.ErrUnexpectedEOF
			}
		} else {
			for r.available < 11 {
				if r.available > 0 && r.bits>>(64-r.available) != 0 {
					break
				}
				err := r.readByte()
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					return false, io.ErrUnexpectedEOF
				}
				if err != nil {
					return false, err
				}
			}
		}
	}
	oneD := true
	if r.mixed {
		bit, err := r.take(1)
		if err != nil {
			return false, err
		}
		oneD = bit != 0
	}
	if marked && (!r.mixed || oneD) {
		for markers := 1; markers < 6; markers++ {
			more, err := r.marker(false)
			if err != nil {
				return false, err
			}
			if !more {
				if markers != 1 {
					return false, fmt.Errorf("incomplete CCITT return-to-control marker")
				}
				break
			}
			if r.mixed {
				bit, err := r.take(1)
				if err != nil || bit != 1 {
					return false, fmt.Errorf("invalid CCITT return-to-control tag")
				}
			}
			if markers == 5 {
				r.done = true
				return false, io.EOF
			}
		}
	}
	return oneD, nil
}

// nextRow 处理行边界、结束标记和标准允许的坏行替换
// 返回: error 编码结束或错误
func (r *faxReader) nextRow() error {
	err := r.nextRowInner()
	if err == io.EOF && !r.done {
		return io.ErrUnexpectedEOF
	}
	return err
}

// nextRowInner 执行单行解码主体并在允许坏行时按EOL重同步，每64行检查一次取消上下文
// 返回: error 编码结束或错误
func (r *faxReader) nextRowInner() error {
	if r.useSlice && r.ctx != nil && r.rows&63 == 0 {
		if err := r.ctx.Err(); err != nil {
			return err
		}
	}
	if !r.eob && r.rows >= r.height {
		r.done = true
		return io.EOF
	}
	resynced := r.resynced
	if resynced {
		r.resynced = false
	} else if r.align {
		if rem := r.available & 7; rem != 0 {
			r.consume(rem)
		}
	}
	oneD, err := r.rowMode(resynced)
	if err != nil {
		return err
	}
	if r.directInvert {
		clear(r.row)
	} else {
		copy(r.row, r.whiteRow)
	}
	r.trailingZeros = 0
	changes, err := r.decodeRow(oneD)
	if err != nil {
		if !r.eol || r.damage >= r.allowDamage {
			return err
		}
		zeros := r.trailingZeros
		for steps := 0; ; steps++ {
			if r.ctx != nil && steps&63 == 63 {
				if err := r.ctx.Err(); err != nil {
					return err
				}
			}
			bit, boundaryErr := r.take(1)
			if boundaryErr != nil {
				return boundaryErr
			}
			if bit == 0 {
				if zeros < 11 {
					zeros++
				}
				continue
			}
			if zeros >= 11 {
				break
			}
			zeros = 0
		}
		r.resynced = true
		r.damage++
		if r.previousDamaged || r.rows == 0 {
			copy(r.row, r.whiteRow)
			r.changes = r.changes[:0]
			r.changes = append(r.changes, r.width)
		} else {
			copy(r.row, r.previous)
		}
		r.previousDamaged = true
	} else {
		r.previousDamaged = false
		r.pending, r.changes = r.changes, changes
	}
	if r.allowDamage != 0 {
		copy(r.previous, r.row)
	}
	if r.invert && !r.directInvert {
		for n := range r.row {
			r.row[n] = ^r.row[n]
		}
	}
	r.rows++
	r.offset = 0
	return nil
}

// decodeInto 将完整传真行直接解码至目标缓冲区，消除每行内部缓冲到调用方的冗余拷贝
// 入参: dst 目标输出缓冲区（长度至少为单行字节数）
// 返回: int 写入字节数, error 编码结束或错误
func (r *faxReader) decodeInto(dst []byte) (int, error) {
	rowLen := len(r.row)
	if rowLen == 0 || len(dst) < rowLen {
		return 0, nil
	}
	origRow := r.row
	written := 0
	for written+rowLen <= len(dst) {
		if r.err != nil {
			r.row = origRow
			r.offset = rowLen
			if written > 0 {
				return written, nil
			}
			return 0, r.err
		}
		r.row = dst[written : written+rowLen]
		err := r.nextRow()
		if err != nil {
			r.err = err
			r.row = origRow
			r.offset = rowLen
			if written > 0 {
				return written, nil
			}
			return 0, err
		}
		written += rowLen
	}
	r.row = origRow
	r.offset = rowLen
	return written, nil
}

// Read 输出逐行字节对齐的传真图像样本，目标缓冲满行时直写目标切片减少拷贝开销
// 入参: p 输出缓冲区
// 返回: int 输出字节数, error 编码结束或错误
func (r *faxReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	written := 0
	rowLen := len(r.row)
	if r.offset < rowLen {
		n := copy(p, r.row[r.offset:])
		r.offset += n
		written += n
	}
	if rowLen > 0 && len(p)-written >= rowLen {
		n, err := r.decodeInto(p[written:])
		written += n
		if err != nil {
			if written > 0 {
				return written, nil
			}
			return 0, err
		}
	}
	for written < len(p) {
		if r.offset == rowLen {
			if r.err != nil {
				if written > 0 {
					return written, nil
				}
				return 0, r.err
			}
			r.err = r.nextRow()
			if r.err != nil {
				if written > 0 {
					return written, nil
				}
				return 0, r.err
			}
		}
		n := copy(p[written:], r.row[r.offset:])
		r.offset += n
		written += n
	}
	return written, nil
}

// write 按MSB优先向比特流缓冲写入指定宽度的无符号码字
// 入参: code 码字低位对齐值, bits 位宽
func (w *faxBitWriter) write(code uint32, bits uint) {
	w.acc = (w.acc << bits) | uint64(code)
	w.count += bits
	for w.count >= 8 {
		w.count -= 8
		w.out = append(w.out, byte(w.acc>>w.count))
	}
}

// writeRun 按ITU-T T.4白/黑一维霍夫曼表写出任意非负游程长度
// 入参: color 颜色（0白、1黑）, run 像素游程长度
func (w *faxBitWriter) writeRun(color, run int) {
	table := &faxEncTables[color]
	for run >= 2560 {
		e := table[103]
		w.write(uint32(e.code), uint(e.bits))
		run -= 2560
	}
	if run >= 64 {
		idx := 63 + run/64
		e := table[idx]
		w.write(uint32(e.code), uint(e.bits))
		run &= 63
	}
	e := table[run]
	w.write(uint32(e.code), uint(e.bits))
}

// flush 将未满一字节的剩余高位比特补零写出
func (w *faxBitWriter) flush() {
	if w.count > 0 {
		w.out = append(w.out, byte(w.acc<<(8-w.count)))
		w.count = 0
		w.acc = 0
	}
}
