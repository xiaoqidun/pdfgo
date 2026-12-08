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

package image

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
)

// jpegUnscaledQuant 保存ITU-T T.81 Annex K.1亮度和色度基础量化表（zigzag顺序）
var jpegUnscaledQuant = [2][64]uint8{
	{
		16, 11, 12, 14, 12, 10, 16, 14,
		13, 14, 18, 17, 16, 19, 24, 40,
		26, 24, 22, 22, 24, 49, 35, 37,
		29, 40, 58, 51, 61, 60, 57, 51,
		56, 55, 64, 72, 92, 78, 64, 68,
		87, 69, 55, 56, 80, 109, 81, 87,
		95, 98, 103, 104, 103, 62, 77, 113,
		121, 112, 100, 120, 92, 101, 103, 99,
	},
	{
		17, 18, 18, 24, 21, 24, 47, 26,
		26, 47, 99, 66, 56, 66, 99, 99,
		99, 99, 99, 99, 99, 99, 99, 99,
		99, 99, 99, 99, 99, 99, 99, 99,
		99, 99, 99, 99, 99, 99, 99, 99,
		99, 99, 99, 99, 99, 99, 99, 99,
		99, 99, 99, 99, 99, 99, 99, 99,
		99, 99, 99, 99, 99, 99, 99, 99,
	},
}

// jpegHuffman 保存规范霍夫曼表、10位主查表及反向编码
type jpegHuffman struct {
	counts [16]byte
	values []byte
	codes  [256]uint16
	length [256]uint8
	lookup [1024]uint16
	min    [17]int
	max    [17]int
	base   [17]int
}

// jpegEntropy 以64位缓冲读取转义后的JPEG扫描位流
type jpegEntropy struct {
	data []byte
	pos  int
	bits uint64
	n    uint
}

// jpegBitWriter 直写本地字节切片的JPEG扫描位流及字节转义器，按需限制候选体积
type jpegBitWriter struct {
	buf      []byte
	bits     uint64
	n        uint
	limit    int
	exceeded bool
}

// jpegScan 保存单扫描顺序JPEG的组件、重启间隔及原始扫描头片段
type jpegScan struct {
	header  [][]byte
	sos     int
	start   int
	mcus    int
	restart int
	blocks  []int
	tables  [8]jpegHuffman
}

// jpegQualityComponent 关联顺序JPEG分量与量化表
type jpegQualityComponent struct{ id, table byte }

// JPEGAdobeMarker 构建四通道CMYK或YCCK的Adobe APP14标记
// 入参: transform 是否采用YCCK颜色变换
// 返回: []byte 16字节APP14标记段
func JPEGAdobeMarker(transform bool) []byte {
	marker := []byte{0xff, 0xee, 0, 14, 'A', 'd', 'o', 'b', 'e', 0, 100, 0, 0, 0, 0, 0}
	if transform {
		marker[15] = 2
	}
	return marker
}

// OptimizeJPEG 在不改变量化、尺寸与元数据下优化单扫描顺序霍夫曼JPEG熵编码（其余或无收益返回原数据），结果可能共享输入内存须只读，取消或损坏返回错误
// 入参: ctx 取消上下文, data JPEG原始数据
// 返回: []byte 优化数据, error 编码错误
func OptimizeJPEG(ctx context.Context, data []byte) ([]byte, error) {
	if ctx == nil {
		return nil, fmt.Errorf("invalid JPEG context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scan, err := readJPEGScan(ctx, data)
	if err != nil {
		return nil, err
	}
	if scan == nil {
		return data, nil
	}
	frequencies, bitCount, end, err := scan.countFrequencies(ctx, data)
	if err != nil {
		return nil, err
	}
	var tables [8]jpegHuffman
	var dhtBuf [2048]byte
	dht := dhtBuf[:0]
	for i := range frequencies {
		table := optimalJPEGHuffman(frequencies[i])
		tables[i] = table
		if len(table.values) == 0 {
			continue
		}
		dht = append(dht, byte(i%4)|byte(i/4)<<4)
		dht = append(dht, table.counts[:]...)
		dht = append(dht, table.values...)
		for _, symbol := range table.values {
			bitCount += frequencies[i][symbol] * uint64(table.length[symbol])
		}
	}
	prefix := 4 + len(dht) + (scan.start - scan.sos)
	for _, part := range scan.header {
		prefix += len(part)
	}
	entropyLimit := end - prefix - 1
	if entropyLimit <= 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return data, nil
	}
	tailLen := len(data) - end
	maxEntropy := 2 * ((bitCount + 7) / 8)
	if scan.restart > 0 {
		maxEntropy += 4 * uint64((scan.mcus-1)/scan.restart)
	}
	totalCap := uint64(prefix) + min(uint64(entropyLimit), maxEntropy) + uint64(tailLen)
	if totalCap > uint64(len(data)-1) {
		totalCap = uint64(len(data) - 1)
	}
	buf := make([]byte, 0, int(totalCap))
	for _, part := range scan.header {
		buf = append(buf, part...)
	}
	dhtLen := len(dht) + 2
	buf = append(buf, 0xff, 0xc4, byte(dhtLen>>8), byte(dhtLen))
	buf = append(buf, dht...)
	buf = append(buf, data[scan.sos:scan.start]...)
	output := jpegBitWriter{buf: buf, limit: prefix + entropyLimit}
	if _, err = scan.writeOptimized(ctx, data, &tables, &output); err != nil {
		return nil, err
	}
	output.flush()
	if output.exceeded {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return data, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output.buf = append(output.buf, data[end:]...)
	return output.buf, nil
}

// JPEGQualitySufficient 判断单扫描灰度或标准YCbCr的JPEG量化是否已达目标以避免重复有损编码
// 入参: ctx 取消上下文, data JPEG数据, quality 目标画质
// 返回: bool 无需继续量化, error 扫描头或取消错误
func JPEGQualitySufficient(ctx context.Context, data []byte, quality int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	scan, err := readJPEGScan(ctx, data)
	if err != nil || scan == nil {
		return false, err
	}
	tables, components, ok := jpegQualityTables(ctx, data[:scan.sos])
	if !ok || len(components) != 1 && len(components) != 3 {
		return false, ctx.Err()
	}
	if quality < 1 {
		quality = 1
	} else if quality > 100 {
		quality = 100
	}
	var scale int
	if quality < 50 {
		scale = 5000 / quality
	} else {
		scale = 200 - quality*2
	}
	var target [2][64]uint16
	for t := range 2 {
		for i := range 64 {
			q := (int(jpegUnscaledQuant[t][i])*scale + 50) / 100
			if q < 1 {
				q = 1
			} else if q > 255 {
				q = 255
			}
			target[t][i] = uint16(q)
		}
	}
	var ids byte
	for _, component := range components {
		table := 0
		if len(components) == 3 {
			if component.id < 1 || component.id > 3 || ids&(1<<component.id) != 0 {
				return false, nil
			}
			ids |= 1 << component.id
			if component.id != 1 {
				table = 1
			}
		}
		for index, value := range tables[component.table] {
			if value == 0 || value < target[table][index] {
				return false, nil
			}
		}
	}
	return true, ctx.Err()
}

// readJPEGScan 读取可优化的扫描头，其他合法JPEG编码留给原始字节直通
// 入参: ctx 取消上下文, data JPEG数据
// 返回: *jpegScan 扫描配置，nil表示无需优化, error 解析或取消错误
func readJPEGScan(ctx context.Context, data []byte) (*jpegScan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return nil, fmt.Errorf("invalid JPEG header")
	}
	s := &jpegScan{}
	headerStart := 0
	type component struct{ id, h, v byte }
	var components []component
	width, height, maxH, maxV := 0, 0, 0, 0
	for pos := 2; pos+4 <= len(data); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		begin := pos
		if data[pos] != 0xff {
			return nil, fmt.Errorf("invalid JPEG marker")
		}
		for pos < len(data) && data[pos] == 0xff {
			if pos&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			pos++
		}
		if pos+3 > len(data) {
			break
		}
		marker := data[pos]
		length := int(binary.BigEndian.Uint16(data[pos+1:]))
		stop := pos + 1 + length
		if length < 2 || stop > len(data) {
			return nil, fmt.Errorf("invalid JPEG segment")
		}
		value := data[pos+3 : stop]
		switch marker {
		case 0xc0:
			if len(value) < 6 || value[0] != 8 || len(value) != 6+3*int(value[5]) || value[5] == 0 {
				return nil, nil
			}
			height, width = int(binary.BigEndian.Uint16(value[1:])), int(binary.BigEndian.Uint16(value[3:]))
			for i := 6; i < len(value); i += 3 {
				c := component{value[i], value[i+1] >> 4, value[i+1] & 15}
				if c.h == 0 || c.v == 0 || c.h > 4 || c.v > 4 {
					return nil, fmt.Errorf("invalid JPEG sampling")
				}
				components = append(components, c)
				maxH, maxV = max(maxH, int(c.h)), max(maxV, int(c.v))
			}
		case 0xc4:
			if headerStart < begin {
				s.header = append(s.header, data[headerStart:begin])
			}
			headerStart = stop
			for len(value) > 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if len(value) < 17 || value[0]&0xec != 0 {
					return nil, fmt.Errorf("invalid JPEG Huffman table")
				}
				index := int(value[0]&3) + int(value[0]>>4)*4
				table := jpegHuffman{}
				copy(table.counts[:], value[1:17])
				n := 0
				for _, count := range table.counts {
					n += int(count)
				}
				if n > 256 || len(value) < 17+n {
					return nil, fmt.Errorf("invalid JPEG Huffman symbols")
				}
				table.values = bytes.Clone(value[17 : 17+n])
				if err := table.prepare(); err != nil {
					return nil, err
				}
				s.tables[index] = table
				value = value[17+n:]
			}
		case 0xdd:
			if len(value) != 2 {
				return nil, fmt.Errorf("invalid JPEG restart interval")
			}
			s.restart = int(binary.BigEndian.Uint16(value))
		case 0xda:
			if len(value) < 4 || len(value) != 4+2*int(value[0]) || int(value[0]) != len(components) || width == 0 || height == 0 {
				return nil, nil
			}
			if !bytes.Equal(value[len(value)-3:], []byte{0, 63, 0}) {
				return nil, nil
			}
			for i := 0; i < int(value[0]); i++ {
				found := false
				for _, c := range components {
					if c.id != value[1+2*i] {
						continue
					}
					selector := value[2+2*i]
					if selector>>4 > 3 || selector&15 > 3 {
						return nil, fmt.Errorf("invalid JPEG table selector")
					}
					blocks := int(c.h) * int(c.v)
					if len(components) == 1 {
						blocks, maxH, maxV = 1, 1, 1
					}
					for range blocks {
						s.blocks = append(s.blocks, int(selector>>4), int(selector&15)+4)
					}
					found = true
					break
				}
				if !found {
					return nil, fmt.Errorf("missing JPEG component")
				}
			}
			s.mcus = ((width + maxH*8 - 1) / (maxH * 8)) * ((height + maxV*8 - 1) / (maxV * 8))
			s.start = stop
			s.sos = begin
			if headerStart < begin {
				s.header = append(s.header, data[headerStart:begin])
			}
			return s, nil
		default:
			if marker >= 0xc1 && marker <= 0xcf && marker != 0xc4 {
				return nil, nil
			}
		}
		pos = stop
	}
	return nil, fmt.Errorf("missing JPEG scan")
}

// jpegScanTail 校验最后扫描至结束标记之间的表、应用及注释片段，不丢弃原字节
// 入参: ctx 取消上下文, data JPEG编码, pos 扫描后偏移
// 返回: error 片段或取消错误
func jpegScanTail(ctx context.Context, data []byte, pos int) error {
	for pos < len(data) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if data[pos] != 255 {
			return fmt.Errorf("invalid JPEG scan tail")
		}
		for pos < len(data) && data[pos] == 255 {
			if pos&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			pos++
		}
		if pos == len(data) {
			break
		}
		marker := data[pos]
		pos++
		if marker == 0xd9 {
			return ctx.Err()
		}
		if marker == 1 {
			continue
		}
		if !(marker >= 0xe0 && marker <= 0xef || marker == 0xfe || marker == 0xc4 || marker == 0xcc || marker == 0xdb || marker == 0xdd) {
			return fmt.Errorf("invalid JPEG scan tail marker")
		}
		if pos+2 > len(data) {
			break
		}
		size := int(binary.BigEndian.Uint16(data[pos:]))
		if size < 2 || size > len(data)-pos {
			return fmt.Errorf("invalid JPEG scan tail length")
		}
		pos += size
	}
	return fmt.Errorf("missing JPEG end marker")
}

// optimalJPEGHuffman 以双队列O(N log N)算法构造最优霍夫曼树，限制码长至16位并预留全1填充码
// 入参: frequency 符号频数
// 返回: jpegHuffman 优化码表
func optimalJPEGHuffman(frequency [256]uint64) jpegHuffman {
	var weights [513]uint64
	var parents [513]int
	var leafBuf [257]int
	var symBuf [256]int
	leaves := leafBuf[:0]
	symbols := symBuf[:0]
	for i, count := range frequency {
		if count > 0 {
			weights[i] = count
			leaves = append(leaves, i)
			symbols = append(symbols, i)
		}
	}
	if len(symbols) == 0 {
		return jpegHuffman{}
	}
	weights[256] = 1
	leaves = append(leaves, 256)
	slices.SortFunc(leaves, func(a, b int) int {
		if weights[a] < weights[b] {
			return -1
		}
		if weights[a] > weights[b] {
			return 1
		}
		return b - a
	})
	var q2 [257]int
	i1, n1 := 0, len(leaves)
	i2, n2 := 0, 0
	next := 257
	for (n1-i1)+(n2-i2) > 1 {
		var a int
		if i1 < n1 && (i2 >= n2 || weights[leaves[i1]] < weights[q2[i2]]) {
			a = leaves[i1]
			i1++
		} else {
			a = q2[i2]
			i2++
		}
		var b int
		if i1 < n1 && (i2 >= n2 || weights[leaves[i1]] < weights[q2[i2]]) {
			b = leaves[i1]
			i1++
		} else {
			b = q2[i2]
			i2++
		}
		weights[next] = weights[a] + weights[b]
		parents[a], parents[b] = next, next
		q2[n2] = next
		n2++
		next++
	}
	var counts [257]int
	for _, symbol := range leaves {
		depth := 0
		cur := symbol
		for parents[cur] != 0 {
			depth++
			cur = parents[cur]
		}
		counts[depth]++
	}
	for i := 256; i > 16; i-- {
		for counts[i] > 0 {
			j := i - 2
			for counts[j] == 0 {
				j--
			}
			counts[i] -= 2
			counts[i-1]++
			counts[j+1] += 2
			counts[j]--
		}
	}
	for i := 16; i > 0; i-- {
		if counts[i] > 0 {
			counts[i]--
			break
		}
	}
	slices.SortFunc(symbols, func(a, b int) int {
		if frequency[a] > frequency[b] {
			return -1
		}
		if frequency[a] < frequency[b] {
			return 1
		}
		return a - b
	})
	h := jpegHuffman{values: make([]byte, len(symbols))}
	for i := 1; i <= 16; i++ {
		h.counts[i-1] = byte(counts[i])
	}
	for i, symbol := range symbols {
		h.values[i] = byte(symbol)
	}
	_ = h.prepare()
	return h
}

// prepare 构造霍夫曼编解码索引与10位主查表
// 返回: error 码表错误
func (h *jpegHuffman) prepare() error {
	code, index := 0, 0
	for length, count := range h.counts {
		n := int(count)
		h.min[length+1], h.max[length+1], h.base[length+1] = code, code+n-1, index
		if code+n > 1<<(length+1) {
			return fmt.Errorf("oversubscribed JPEG Huffman table")
		}
		for range n {
			symbol := h.values[index]
			if h.length[symbol] != 0 {
				return fmt.Errorf("duplicate JPEG Huffman symbol")
			}
			h.codes[symbol], h.length[symbol] = uint16(code), uint8(length+1)
			if length < 10 {
				start := code << (9 - length)
				entry := uint16(symbol)<<8 | uint16(length+1)
				for suffix := range 1 << (9 - length) {
					h.lookup[start+suffix] = entry
				}
			}
			code++
			index++
		}
		code <<= 1
	}
	return nil
}

// fill 尽量填满64位缓冲直至遇到非转义标记或流尾，无0xff字节时按64位批量装载
func (r *jpegEntropy) fill() {
	data := r.data
	pos := r.pos
	bits := r.bits
	n := r.n
	if n <= 56 && pos+8 <= len(data) {
		u := binary.BigEndian.Uint64(data[pos:])
		if ((^u)-0x0101010101010101)&u&0x8080808080808080 == 0 {
			k := (64 - n) >> 3
			shift := k << 3
			if shift == 64 {
				bits = u
			} else {
				bits = bits<<shift | (u >> (64 - shift))
			}
			r.pos = pos + int(k)
			r.bits = bits
			r.n = n + shift
			return
		}
	}
	for n <= 56 && pos < len(data) {
		b := data[pos]
		if b == 0xff {
			if pos+1 >= len(data) || data[pos+1] != 0 {
				break
			}
			pos += 2
			bits = bits<<8 | 0xff
			n += 8
			continue
		}
		pos++
		bits = bits<<8 | uint64(b)
		n += 8
	}
	r.pos = pos
	r.bits = bits
	r.n = n
}

// unreadBytes 在重启点或扫描结束时将预读的未消费整字节精确退回源偏移
func (r *jpegEntropy) unreadBytes() {
	for r.n >= 8 {
		b := byte(r.bits)
		r.bits >>= 8
		r.n -= 8
		if b == 0xff {
			r.pos -= 2
		} else {
			r.pos--
		}
	}
}

// take 读取n位扫描数据并消费FF转义
// 入参: n 位数
// 返回: uint32 编码值, error 读取错误
func (r *jpegEntropy) take(n uint) (uint32, error) {
	if n == 0 {
		return 0, nil
	}
	if r.n < n {
		r.fill()
		if r.n < n {
			if r.pos >= len(r.data) {
				return 0, fmt.Errorf("truncated JPEG scan")
			}
			return 0, fmt.Errorf("unexpected JPEG scan marker")
		}
	}
	r.n -= n
	return uint32(r.bits>>r.n) & ((1 << n) - 1), nil
}

// skip 跳过n位扫描数据，用于仅统计频数阶段
// 入参: n 位数
// 返回: error 读取错误
func (r *jpegEntropy) skip(n uint) error {
	if n == 0 {
		return nil
	}
	if r.n < n {
		r.fill()
		if r.n < n {
			if r.pos >= len(r.data) {
				return fmt.Errorf("truncated JPEG scan")
			}
			return fmt.Errorf("unexpected JPEG scan marker")
		}
	}
	r.n -= n
	return nil
}

// symbol 使用10位主查表与64位缓冲解码霍夫曼符号，不提前消费标记
// 入参: h 霍夫曼码表
// 返回: byte 符号, error 解码错误
func (r *jpegEntropy) symbol(h *jpegHuffman) (byte, error) {
	if len(h.values) == 0 {
		return 0, fmt.Errorf("missing JPEG Huffman table")
	}
	if r.n < 16 {
		r.fill()
	}
	if r.n >= 10 {
		entry := h.lookup[(r.bits>>(r.n-10))&1023]
		if n := uint(entry & 255); n != 0 {
			r.n -= n
			return byte(entry >> 8), nil
		}
		if r.n >= 16 {
			code := int((r.bits >> (r.n - 10)) & 1023)
			r.n -= 10
			for length := 11; length <= 16; length++ {
				r.n--
				code = code<<1 | int((r.bits>>r.n)&1)
				if code <= h.max[length] && h.min[length] <= code {
					return h.values[h.base[length]+code-h.min[length]], nil
				}
			}
			return 0, fmt.Errorf("invalid JPEG Huffman code")
		}
	}
	code := 0
	for length := 1; length <= 16; length++ {
		if r.n == 0 {
			r.fill()
			if r.n == 0 {
				if r.pos >= len(r.data) {
					return 0, fmt.Errorf("truncated JPEG scan")
				}
				return 0, fmt.Errorf("unexpected JPEG scan marker")
			}
		}
		r.n--
		code = code<<1 | int((r.bits>>r.n)&1)
		if code <= h.max[length] && h.min[length] <= code {
			return h.values[h.base[length]+code-h.min[length]], nil
		}
	}
	return 0, fmt.Errorf("invalid JPEG Huffman code")
}

// consumeRestart 校验并消费扫描中的重启标记
// 入参: r 位流读取器, data 完整JPEG数据, restart 预期重启序号
// 返回: error 标记错误
func consumeRestart(r *jpegEntropy, data []byte, restart byte) error {
	r.unreadBytes()
	r.n = 0
	for r.pos+1 < len(data) && data[r.pos] == 0xff && data[r.pos+1] == 0xff {
		r.pos++
	}
	if r.pos+2 > len(data) || data[r.pos] != 0xff || data[r.pos+1] != 0xd0+restart {
		return fmt.Errorf("invalid JPEG restart marker")
	}
	r.pos += 2
	return nil
}

// countFrequencies 无闭包遍历扫描系数并统计各霍夫曼表符号频数与附加位数
// 入参: ctx 取消Context, data JPEG数据
// 返回: [8][256]uint64 符号频数, uint64 附加位数总计, int 扫描尾偏移, error 扫描或取消错误
func (s *jpegScan) countFrequencies(ctx context.Context, data []byte) ([8][256]uint64, uint64, int, error) {
	var frequencies [8][256]uint64
	var bitCount uint64
	r := jpegEntropy{data: data, pos: s.start}
	restart := byte(0)
	blocks := s.blocks
	for mcu := 0; mcu < s.mcus; mcu++ {
		if mcu&255 == 0 {
			if err := ctx.Err(); err != nil {
				return frequencies, 0, 0, err
			}
		}
		if mcu > 0 && s.restart > 0 && mcu%s.restart == 0 {
			if err := consumeRestart(&r, data, restart); err != nil {
				return frequencies, 0, 0, err
			}
			restart = (restart + 1) & 7
		}
		for i := 0; i < len(blocks); i += 2 {
			dcTable := blocks[i]
			dcHuff := &s.tables[dcTable]
			if r.n < 27 {
				r.fill()
			}
			var symbol byte
			var err error
			if r.n >= 27 {
				if entry := dcHuff.lookup[(r.bits>>(r.n-10))&1023]; entry&255 != 0 {
					symbol = byte(entry >> 8)
					if symbol > 11 {
						return frequencies, 0, 0, fmt.Errorf("invalid JPEG DC coefficient")
					}
					r.n -= uint(entry&255) + uint(symbol)
					frequencies[dcTable][symbol]++
					bitCount += uint64(symbol)
					goto decodeACCount
				}
			}
			symbol, err = r.symbol(dcHuff)
			if err != nil || symbol > 11 {
				return frequencies, 0, 0, fmt.Errorf("invalid JPEG DC coefficient")
			}
			if err := r.skip(uint(symbol)); err != nil {
				return frequencies, 0, 0, err
			}
			frequencies[dcTable][symbol]++
			bitCount += uint64(symbol)
		decodeACCount:
			acTable := blocks[i+1]
			acHuff := &s.tables[acTable]
			acFreq := &frequencies[acTable]
			for k := 1; k < 64; {
				if r.n < 26 {
					r.fill()
				}
				var n uint
				if r.n >= 26 {
					if entry := acHuff.lookup[(r.bits>>(r.n-10))&1023]; entry&255 != 0 {
						symbol = byte(entry >> 8)
						n = uint(symbol & 15)
						if n > 10 || n == 0 && symbol != 0 && symbol != 0xf0 {
							return frequencies, 0, 0, fmt.Errorf("invalid JPEG AC coefficient")
						}
						r.n -= uint(entry&255) + n
						acFreq[symbol]++
						bitCount += uint64(n)
						if symbol == 0 {
							break
						}
						k += int(symbol>>4) + 1
						if k > 64 {
							return frequencies, 0, 0, fmt.Errorf("invalid JPEG coefficient run")
						}
						continue
					}
				}
				symbol, err = r.symbol(acHuff)
				if err != nil {
					return frequencies, 0, 0, err
				}
				n = uint(symbol & 15)
				if n > 10 || n == 0 && symbol != 0 && symbol != 0xf0 {
					return frequencies, 0, 0, fmt.Errorf("invalid JPEG AC coefficient")
				}
				if err := r.skip(n); err != nil {
					return frequencies, 0, 0, err
				}
				acFreq[symbol]++
				bitCount += uint64(n)
				if symbol == 0 {
					break
				}
				k += int(symbol>>4) + 1
				if k > 64 {
					return frequencies, 0, 0, fmt.Errorf("invalid JPEG coefficient run")
				}
			}
		}
	}
	r.unreadBytes()
	if err := jpegScanTail(ctx, data, r.pos); err != nil {
		return frequencies, 0, 0, err
	}
	return frequencies, bitCount, r.pos, nil
}

// writeOptimized 无闭包按最优霍夫曼表重写扫描熵数据，超限时提前结束
// 入参: ctx 取消Context, data JPEG数据, tables 优化码表, output 位写入器
// 返回: int 扫描尾偏移, error 扫描或取消错误
func (s *jpegScan) writeOptimized(ctx context.Context, data []byte, tables *[8]jpegHuffman, output *jpegBitWriter) (int, error) {
	r := jpegEntropy{data: data, pos: s.start}
	restart := byte(0)
	blocks := s.blocks
	for mcu := 0; mcu < s.mcus; mcu++ {
		if output.exceeded {
			return 0, ctx.Err()
		}
		if mcu&255 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		if mcu > 0 && s.restart > 0 && mcu%s.restart == 0 {
			if err := consumeRestart(&r, data, restart); err != nil {
				return 0, err
			}
			output.flush()
			output.writeMarker(0xd0 + restart)
			restart = (restart + 1) & 7
		}
		for i := 0; i < len(blocks); i += 2 {
			dcTable := blocks[i]
			dcIn := &s.tables[dcTable]
			dcOut := &tables[dcTable]
			if r.n < 27 {
				r.fill()
			}
			var symbol byte
			var bits uint32
			var err error
			if r.n >= 27 {
				if entry := dcIn.lookup[(r.bits>>(r.n-10))&1023]; entry&255 != 0 {
					symbol = byte(entry >> 8)
					if symbol > 11 {
						return 0, fmt.Errorf("invalid JPEG DC coefficient")
					}
					r.n -= uint(entry & 255)
					if symbol != 0 {
						r.n -= uint(symbol)
						bits = uint32(r.bits>>r.n) & ((1 << uint(symbol)) - 1)
					}
					output.put(uint64(dcOut.codes[symbol])<<uint(symbol)|uint64(bits), uint(dcOut.length[symbol])+uint(symbol))
					goto decodeACWrite
				}
			}
			symbol, err = r.symbol(dcIn)
			if err != nil || symbol > 11 {
				return 0, fmt.Errorf("invalid JPEG DC coefficient")
			}
			bits, err = r.take(uint(symbol))
			if err != nil {
				return 0, err
			}
			output.put(uint64(dcOut.codes[symbol])<<uint(symbol)|uint64(bits), uint(dcOut.length[symbol])+uint(symbol))
		decodeACWrite:
			acTable := blocks[i+1]
			acIn := &s.tables[acTable]
			acOut := &tables[acTable]
			for k := 1; k < 64; {
				if r.n < 26 {
					r.fill()
				}
				var n uint
				if r.n >= 26 {
					if entry := acIn.lookup[(r.bits>>(r.n-10))&1023]; entry&255 != 0 {
						symbol = byte(entry >> 8)
						n = uint(symbol & 15)
						if n > 10 || n == 0 && symbol != 0 && symbol != 0xf0 {
							return 0, fmt.Errorf("invalid JPEG AC coefficient")
						}
						r.n -= uint(entry & 255)
						if n != 0 {
							r.n -= n
							bits = uint32(r.bits>>r.n) & ((1 << n) - 1)
						} else {
							bits = 0
						}
						output.put(uint64(acOut.codes[symbol])<<n|uint64(bits), uint(acOut.length[symbol])+n)
						if symbol == 0 {
							break
						}
						k += int(symbol>>4) + 1
						if k > 64 {
							return 0, fmt.Errorf("invalid JPEG coefficient run")
						}
						continue
					}
				}
				symbol, err = r.symbol(acIn)
				if err != nil {
					return 0, err
				}
				n = uint(symbol & 15)
				if n > 10 || n == 0 && symbol != 0 && symbol != 0xf0 {
					return 0, fmt.Errorf("invalid JPEG AC coefficient")
				}
				bits, err = r.take(n)
				if err != nil {
					return 0, err
				}
				output.put(uint64(acOut.codes[symbol])<<n|uint64(bits), uint(acOut.length[symbol])+n)
				if symbol == 0 {
					break
				}
				k += int(symbol>>4) + 1
				if k > 64 {
					return 0, fmt.Errorf("invalid JPEG coefficient run")
				}
			}
		}
	}
	r.unreadBytes()
	if err := jpegScanTail(ctx, data, r.pos); err != nil {
		return 0, err
	}
	return r.pos, nil
}

// put 写入高位优先的编码位，满32位且无0xff时按4字节批量输出
// 入参: value 编码值, n 位数
func (w *jpegBitWriter) put(value uint64, n uint) {
	if w.exceeded {
		return
	}
	w.bits = w.bits<<n | (value & ((uint64(1) << n) - 1))
	w.n += n
	if w.n >= 32 {
		u := uint32(w.bits >> (w.n - 32))
		if ((^u)-0x01010101)&u&0x80808080 == 0 && (w.limit == 0 || 4 <= w.limit-len(w.buf)) {
			w.buf = append(w.buf, byte(u>>24), byte(u>>16), byte(u>>8), byte(u))
			w.n -= 32
			return
		}
		w.flushBytes()
	}
}

// flushBytes 将当前位缓冲中全部整字节按FF转义写出
func (w *jpegBitWriter) flushBytes() {
	for w.n >= 8 {
		w.n -= 8
		b := byte(w.bits >> w.n)
		size := 1
		if b == 0xff {
			size = 2
		}
		if w.limit > 0 && size > w.limit-len(w.buf) {
			w.exceeded = true
			return
		}
		w.buf = append(w.buf, b)
		if b == 0xff {
			w.buf = append(w.buf, 0)
		}
	}
}

// writeMarker 写入两字节未转义的重启标记，超出候选上限时停止输出
// 入参: code 标记第二字节
func (w *jpegBitWriter) writeMarker(code byte) {
	if w.exceeded {
		return
	}
	if w.limit > 0 && 2 > w.limit-len(w.buf) {
		w.exceeded = true
		return
	}
	w.buf = append(w.buf, 0xff, code)
}

// flush 排空缓冲内全部整字节并用全1位补齐最后一个字节
func (w *jpegBitWriter) flush() {
	if !w.exceeded {
		w.flushBytes()
		if w.n > 0 && !w.exceeded {
			w.bits = w.bits<<(8-w.n) | ((uint64(1) << (8 - w.n)) - 1)
			w.n = 8
			w.flushBytes()
		}
	}
	w.bits = 0
}

// jpegQualityTables 读取扫描前的量化表与基线分量，保留表内原始顺序
// 入参: ctx 取消上下文, data JPEG数据或扫描头
// 返回: [4][64]uint16 量化表, []jpegQualityComponent 分量, bool 可安全比较
func jpegQualityTables(ctx context.Context, data []byte) ([4][64]uint16, []jpegQualityComponent, bool) {
	var tables [4][64]uint16
	var components []jpegQualityComponent
	if len(data) < 2 || data[0] != 255 || data[1] != 216 {
		return tables, nil, false
	}
	for pos := 2; pos < len(data); {
		if ctx.Err() != nil {
			return tables, nil, false
		}
		if data[pos] != 255 {
			return tables, nil, false
		}
		for pos < len(data) && data[pos] == 255 {
			if pos&4095 == 0 && ctx.Err() != nil {
				return tables, nil, false
			}
			pos++
		}
		if len(data)-pos < 3 {
			return tables, nil, false
		}
		marker := data[pos]
		length := int(binary.BigEndian.Uint16(data[pos+1:]))
		if length < 2 || length > len(data)-pos-1 {
			return tables, nil, false
		}
		value := data[pos+3 : pos+1+length]
		switch marker {
		case 0xdb:
			for len(value) != 0 {
				if len(value) < 65 || value[0] > 3 {
					return tables, nil, false
				}
				for index, q := range value[1:65] {
					if q == 0 {
						return tables, nil, false
					}
					tables[value[0]][index] = uint16(q)
				}
				value = value[65:]
			}
		case 0xc0:
			if components != nil || len(value) < 6 || value[0] != 8 || len(value) != 6+3*int(value[5]) {
				return tables, nil, false
			}
			for index := 6; index < len(value); index += 3 {
				if value[index+2] > 3 {
					return tables, nil, false
				}
				components = append(components, jpegQualityComponent{value[index], value[index+2]})
			}
		case 0xda:
			return tables, components, len(components) != 0
		}
		pos += 1 + length
	}
	return tables, components, len(components) != 0
}
