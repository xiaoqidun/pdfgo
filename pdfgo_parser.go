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
	"io"
	"math"
	"strconv"
	"strings"
)

// pdfCharClass 256字节静态词法分类表，位0表示空白，位1表示分隔符(含空白)，位2表示十进制数字
const (
	pdfCharSpace uint8 = 1 << iota
	pdfCharDelim
	pdfCharDigit
)

// fastPow10 保存float64精确可表示的10的0..22次幂查找表，保证快速浮点解析逐bit等价于strconv.ParseFloat
var fastPow10 = [23]float64{
	1e0, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7,
	1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15,
	1e16, 1e17, 1e18, 1e19, 1e20, 1e21, 1e22,
}

// hexNibbleTable 保存十六进制字符到半字节值的映射，非法字符为-1
var hexNibbleTable = func() [256]int8 {
	var t [256]int8
	for i := range t {
		t[i] = -1
	}
	for c := byte('0'); c <= '9'; c++ {
		t[c] = int8(c - '0')
	}
	for c := byte('a'); c <= 'f'; c++ {
		t[c] = int8(c - 'a' + 10)
	}
	for c := byte('A'); c <= 'F'; c++ {
		t[c] = int8(c - 'A' + 10)
	}
	return t
}()

// pdfCharTable 静态初始化PDF词法标志查找表，单次查表替代多分支判断
var pdfCharTable = func() [256]uint8 {
	var t [256]uint8
	for _, b := range []byte{0, 9, 10, 12, 13, 32} {
		t[b] |= pdfCharSpace | pdfCharDelim
	}
	for _, b := range []byte{'(', ')', '<', '>', '[', ']', '{', '}', '/', '%'} {
		t[b] |= pdfCharDelim
	}
	for b := byte('0'); b <= '9'; b++ {
		t[b] |= pdfCharDigit
	}
	return t
}()

// objectParser 维护解析位置及试探读取或流式增量补给状态
type objectParser struct {
	data      []byte
	pos       int
	base      int64
	discarded int64
	exhausted bool
	final     bool
	content   bool
	warning   func(Diagnostic)
	src       io.Reader
	srcAt     io.ReaderAt
	srcOff    int64
	srcRem    int64
	srcChunk  int
	scratch   *[]byte
	readErr   error
	readOff   int64
}

// readAtFull 直接从io.ReaderAt按偏移完整填满dst，语义等价于io.ReadFull(io.NewSectionReader(...))且零堆分配
// 入参: src 随机数据源, dst 目标字节切片, offset 起始偏移
// 返回: int 实际读取字节数, error 读取或截断错误
func readAtFull(src io.ReaderAt, dst []byte, offset int64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	total := 0
	for total < len(dst) {
		n, err := src.ReadAt(dst[total:], offset+int64(total))
		total += n
		if total == len(dst) {
			return total, nil
		}
		if err != nil {
			if err == io.EOF {
				if total > 0 {
					return total, io.ErrUnexpectedEOF
				}
				return 0, io.EOF
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	return total, nil
}

// internPDFName 将高频标准PDF字典键与名称值映射到静态常量，消除对象解析中的重复字符串堆分配
// 入参: raw 无转义原始名称字节
// 返回: Name 规范PDF名称
func internPDFName(raw []byte) Name {
	switch string(raw) {
	case "Type":
		return "Type"
	case "Subtype":
		return "Subtype"
	case "Page":
		return "Page"
	case "Pages":
		return "Pages"
	case "Kids":
		return "Kids"
	case "Count":
		return "Count"
	case "Parent":
		return "Parent"
	case "Resources":
		return "Resources"
	case "MediaBox":
		return "MediaBox"
	case "CropBox":
		return "CropBox"
	case "BleedBox":
		return "BleedBox"
	case "TrimBox":
		return "TrimBox"
	case "ArtBox":
		return "ArtBox"
	case "Contents":
		return "Contents"
	case "Rotate":
		return "Rotate"
	case "UserUnit":
		return "UserUnit"
	case "Font":
		return "Font"
	case "XObject":
		return "XObject"
	case "ExtGState":
		return "ExtGState"
	case "ColorSpace":
		return "ColorSpace"
	case "Pattern":
		return "Pattern"
	case "Shading":
		return "Shading"
	case "Properties":
		return "Properties"
	case "ProcSet":
		return "ProcSet"
	case "Filter":
		return "Filter"
	case "FlateDecode":
		return "FlateDecode"
	case "DCTDecode":
		return "DCTDecode"
	case "LZWDecode":
		return "LZWDecode"
	case "ASCII85Decode":
		return "ASCII85Decode"
	case "ASCIIHexDecode":
		return "ASCIIHexDecode"
	case "RunLengthDecode":
		return "RunLengthDecode"
	case "CCITTFaxDecode":
		return "CCITTFaxDecode"
	case "JPXDecode":
		return "JPXDecode"
	case "JBIG2Decode":
		return "JBIG2Decode"
	case "Crypt":
		return "Crypt"
	case "DecodeParms":
		return "DecodeParms"
	case "Length":
		return "Length"
	case "Length1":
		return "Length1"
	case "Length2":
		return "Length2"
	case "Length3":
		return "Length3"
	case "Width":
		return "Width"
	case "Height":
		return "Height"
	case "BitsPerComponent":
		return "BitsPerComponent"
	case "Image":
		return "Image"
	case "Form":
		return "Form"
	case "ImageMask":
		return "ImageMask"
	case "Interpolate":
		return "Interpolate"
	case "Decode":
		return "Decode"
	case "Intent":
		return "Intent"
	case "RelativeColorimetric":
		return "RelativeColorimetric"
	case "Perceptual":
		return "Perceptual"
	case "DeviceRGB":
		return "DeviceRGB"
	case "DeviceGray":
		return "DeviceGray"
	case "DeviceCMYK":
		return "DeviceCMYK"
	case "ICCBased":
		return "ICCBased"
	case "Indexed":
		return "Indexed"
	case "CalRGB":
		return "CalRGB"
	case "CalGray":
		return "CalGray"
	case "Lab":
		return "Lab"
	case "Separation":
		return "Separation"
	case "DeviceN":
		return "DeviceN"
	case "BaseFont":
		return "BaseFont"
	case "FontName":
		return "FontName"
	case "Encoding":
		return "Encoding"
	case "Differences":
		return "Differences"
	case "ToUnicode":
		return "ToUnicode"
	case "FontDescriptor":
		return "FontDescriptor"
	case "FontFile":
		return "FontFile"
	case "FontFile2":
		return "FontFile2"
	case "FontFile3":
		return "FontFile3"
	case "FontBBox":
		return "FontBBox"
	case "Flags":
		return "Flags"
	case "Ascent":
		return "Ascent"
	case "Descent":
		return "Descent"
	case "CapHeight":
		return "CapHeight"
	case "ItalicAngle":
		return "ItalicAngle"
	case "StemV":
		return "StemV"
	case "Widths":
		return "Widths"
	case "FirstChar":
		return "FirstChar"
	case "LastChar":
		return "LastChar"
	case "DescendantFonts":
		return "DescendantFonts"
	case "CIDSystemInfo":
		return "CIDSystemInfo"
	case "CIDToGIDMap":
		return "CIDToGIDMap"
	case "Registry":
		return "Registry"
	case "Ordering":
		return "Ordering"
	case "Supplement":
		return "Supplement"
	case "Identity":
		return "Identity"
	case "DW":
		return "DW"
	case "DW2":
		return "DW2"
	case "W2":
		return "W2"
	case "Type0":
		return "Type0"
	case "Type1":
		return "Type1"
	case "Type3":
		return "Type3"
	case "TrueType":
		return "TrueType"
	case "CIDFontType0":
		return "CIDFontType0"
	case "CIDFontType2":
		return "CIDFontType2"
	case "Identity-H":
		return "Identity-H"
	case "Identity-V":
		return "Identity-V"
	case "WinAnsiEncoding":
		return "WinAnsiEncoding"
	case "MacRomanEncoding":
		return "MacRomanEncoding"
	case "StandardEncoding":
		return "StandardEncoding"
	case "ObjStm":
		return "ObjStm"
	case "XRef":
		return "XRef"
	case "Prev":
		return "Prev"
	case "Index":
		return "Index"
	case "N":
		return "N"
	case "First":
		return "First"
	case "W":
		return "W"
	case "Size":
		return "Size"
	case "Root":
		return "Root"
	case "Info":
		return "Info"
	case "ID":
		return "ID"
	case "Encrypt":
		return "Encrypt"
	case "BBox":
		return "BBox"
	case "Matrix":
		return "Matrix"
	case "Group":
		return "Group"
	case "Transparency":
		return "Transparency"
	case "CS":
		return "CS"
	case "I":
		return "I"
	case "K":
		return "K"
	case "SMask":
		return "SMask"
	case "Mask":
		return "Mask"
	case "Predictor":
		return "Predictor"
	case "Columns":
		return "Columns"
	case "Colors":
		return "Colors"
	case "EarlyChange":
		return "EarlyChange"
	case "Rows":
		return "Rows"
	case "BlackIs1":
		return "BlackIs1"
	case "EndOfBlock":
		return "EndOfBlock"
	case "EndOfLine":
		return "EndOfLine"
	case "EncodedByteAlign":
		return "EncodedByteAlign"
	case "Annots":
		return "Annots"
	case "Annot":
		return "Annot"
	case "Link":
		return "Link"
	case "Widget":
		return "Widget"
	case "Rect":
		return "Rect"
	case "Border":
		return "Border"
	case "A":
		return "A"
	case "S":
		return "S"
	case "F":
		return "F"
	case "P":
		return "P"
	case "V":
		return "V"
	case "R":
		return "R"
	case "O":
		return "O"
	case "U":
		return "U"
	case "T":
		return "T"
	case "AP":
		return "AP"
	case "AS":
		return "AS"
	case "DA":
		return "DA"
	case "FT":
		return "FT"
	case "URI":
		return "URI"
	case "GoTo":
		return "GoTo"
	case "Dest":
		return "Dest"
	case "Name":
		return "Name"
	case "Catalog":
		return "Catalog"
	case "Metadata":
		return "Metadata"
	case "XML":
		return "XML"
	case "Outlines":
		return "Outlines"
	case "AcroForm":
		return "AcroForm"
	case "Fields":
		return "Fields"
	case "StructTreeRoot":
		return "StructTreeRoot"
	case "StructParents":
		return "StructParents"
	case "StructParent":
		return "StructParent"
	case "MarkInfo":
		return "MarkInfo"
	case "Marked":
		return "Marked"
	case "CA":
		return "CA"
	case "ca":
		return "ca"
	case "BM":
		return "BM"
	case "Normal":
		return "Normal"
	case "OP":
		return "OP"
	case "op":
		return "op"
	case "OPM":
		return "OPM"
	case "AIS":
		return "AIS"
	case "SA":
		return "SA"
	case "SM":
		return "SM"
	case "ShadingType":
		return "ShadingType"
	case "Function":
		return "Function"
	case "FunctionType":
		return "FunctionType"
	case "Domain":
		return "Domain"
	case "Range":
		return "Range"
	case "Coords":
		return "Coords"
	case "Extend":
		return "Extend"
	case "C0":
		return "C0"
	case "C1":
		return "C1"
	case "PatternType":
		return "PatternType"
	case "PaintType":
		return "PaintType"
	case "TilingType":
		return "TilingType"
	case "XStep":
		return "XStep"
	case "YStep":
		return "YStep"
	case "F0":
		return "F0"
	case "F1":
		return "F1"
	case "F2":
		return "F2"
	case "F3":
		return "F3"
	case "F4":
		return "F4"
	case "F5":
		return "F5"
	case "Im0":
		return "Im0"
	case "Im1":
		return "Im1"
	case "Im2":
		return "Im2"
	case "GS0":
		return "GS0"
	case "GS1":
		return "GS1"
	case "GS2":
		return "GS2"
	}
	return Name(raw)
}

// parseNonNegIntBytes 直接按字节解析非负十进制整数，避免字符串分配与strconv开销
// 入参: raw 词法原始字节
// 返回: int64 整数值, bool 是否解析成功
func parseNonNegIntBytes(raw []byte) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	i := 0
	if raw[0] == '+' {
		i = 1
		if i == len(raw) {
			return 0, false
		}
	}
	var val uint64
	for ; i < len(raw); i++ {
		b := raw[i]
		if b < '0' || b > '9' {
			return 0, false
		}
		d := uint64(b - '0')
		if val > (math.MaxInt64-d)/10 {
			return 0, false
		}
		val = val*10 + d
	}
	return int64(val), true
}

// isSpace 判断PDF空白字节
// 入参: b 待检查的字节
// 返回: bool 是否为空白字节
func isSpace(b byte) bool {
	return pdfCharTable[b]&pdfCharSpace != 0
}

// isDelimiter 判断PDF空白字节或对象分隔符
// 入参: b 待检查的字节
// 返回: bool 是否为词法边界
func isDelimiter(b byte) bool {
	return pdfCharTable[b]&pdfCharDelim != 0
}

// parseFastInt 无分配解析常见十进制整数，超长或非纯整数交由通用路径处理
// 入参: raw 原始词法字节
// 返回: int64 整数值, bool 是否快速解析成功
func parseFastInt(raw []byte) (int64, bool) {
	if len(raw) == 0 || len(raw) > 18 {
		return 0, false
	}
	i, neg := 0, false
	if raw[0] == '-' {
		neg = true
		i = 1
	} else if raw[0] == '+' {
		i = 1
	}
	if i == len(raw) {
		return 0, false
	}
	var value int64
	for ; i < len(raw); i++ {
		b := raw[i]
		if b < '0' || b > '9' {
			return 0, false
		}
		value = value*10 + int64(b-'0')
	}
	if neg {
		value = -value
	}
	return value, true
}

// parseFastReal 无分配精确解析常见ASCII十进制小数，仅在IEEE 754单次除法逐bit等价于strconv.ParseFloat范围内生效
// 入参: raw 原始词法字节
// 返回: float64 浮点值, bool 是否快速解析成功
func parseFastReal(raw []byte) (float64, bool) {
	if len(raw) == 0 || len(raw) > 24 {
		return 0, false
	}
	i, neg := 0, false
	if raw[0] == '-' {
		neg = true
		i = 1
	} else if raw[0] == '+' {
		i = 1
	}
	if i == len(raw) {
		return 0, false
	}
	var mantissa uint64
	digits := 0
	sigDigits := 0
	fracDigits := 0
	sawDot := false
	for ; i < len(raw); i++ {
		b := raw[i]
		if b >= '0' && b <= '9' {
			digits++
			d := uint64(b - '0')
			if mantissa != 0 || d != 0 {
				sigDigits++
				if sigDigits > 15 {
					return 0, false
				}
				mantissa = mantissa*10 + d
			}
			if sawDot {
				fracDigits++
			}
			continue
		}
		if b == '.' && !sawDot {
			sawDot = true
			continue
		}
		return 0, false
	}
	if !sawDot || digits == 0 || fracDigits > 22 {
		return 0, false
	}
	if mantissa == 0 {
		if neg {
			return math.Copysign(0, -1), true
		}
		return 0, true
	}
	value := float64(mantissa) / fastPow10[fracDigits]
	if neg {
		value = -value
	}
	return value, true
}

// parseGeneration 解析间接引用中的非负代数，支持任意前导零并避免常见场景分配
// 入参: raw 原始词法字节
// 返回: int64 代数值, bool 是否为合法代数
func parseGeneration(raw []byte) (int64, bool) {
	if generation, ok := parseFastInt(raw); ok {
		return generation, generation >= 0 && generation <= 65535
	}
	if len(raw) == 0 {
		return 0, false
	}
	s := string(raw)
	if !validNumber(s) || strings.ContainsRune(s, '.') {
		return 0, false
	}
	generation, err := strconv.ParseInt(s, 10, 64)
	return generation, err == nil && generation >= 0 && generation <= 65535
}

// validNumber 检查不含指数形式的PDF数字语法
// 入参: s 数字文本
// 返回: bool 是否符合数字语法
func validNumber(s string) bool {
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	digits, dots := 0, 0
	for _, b := range []byte(s) {
		if b >= '0' && b <= '9' {
			digits++
		} else if b == '.' {
			dots++
		} else {
			return false
		}
	}
	return digits > 0 && dots <= 1
}

// validScientificNumber 识别有限十进制指数语法，不允许NaN、Inf和非十进制形式
// 入参: s 数字文本
// 返回: bool 是否为十进制指数语法
func validScientificNumber(s string) bool {
	for i, b := range []byte(s) {
		if b != 'e' && b != 'E' {
			continue
		}
		if !validNumber(s[:i]) {
			return false
		}
		exponent := s[i+1:]
		if len(exponent) > 0 && (exponent[0] == '+' || exponent[0] == '-') {
			exponent = exponent[1:]
		}
		if exponent == "" {
			return false
		}
		for _, digit := range []byte(exponent) {
			if digit < '0' || digit > '9' {
				return false
			}
		}
		return true
	}
	return false
}

// fontNamePart 限定可恢复的未转义字体名称片段，不接收PDF结构关键字
// 入参: part 空白分隔的名称片段
// 返回: bool 是否为普通字体标识符
func fontNamePart(part string) bool {
	switch part {
	case "obj", "endobj", "stream", "endstream", "xref", "trailer", "startxref", "true", "false", "null", "R":
		return false
	}
	for _, b := range []byte(part) {
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_' || b == '+' || b == ',' || b == '.' {
			continue
		}
		return false
	}
	return part != ""
}

// hasSource 判断解析器是否绑定增量底层数据源
// 返回: bool 是否可按需增量补给
func (p *objectParser) hasSource() bool {
	return p.src != nil || p.srcAt != nil
}

// readSource 从流式或随机读底层数据源完整读取至dst，消除io.SectionReader堆分配
// 入参: dst 目标字节切片
// 返回: int 实际读取字节数, error 读取或EOF错误
func (p *objectParser) readSource(dst []byte) (int, error) {
	if p.src != nil {
		return io.ReadFull(p.src, dst)
	}
	if p.srcAt != nil {
		n, err := readAtFull(p.srcAt, dst, p.srcOff)
		p.srcOff += int64(n)
		return n, err
	}
	return 0, io.EOF
}

// offset 返回相对当前解析起点的已消费字节偏移
// 返回: int64 字节偏移
func (p *objectParser) offset() int64 {
	return p.discarded + int64(p.pos)
}

// baseOffset 返回相对文档基址的绝对字节偏移
// 入参: pos 当前缓冲位置
// 返回: int64 绝对偏移
func (p *objectParser) baseOffset(pos int) int64 {
	return p.base + p.discarded + int64(pos)
}

// refill 按需从流式数据源增量补充字节，避免从头重复扫描
// 返回: bool 是否成功读入新字节
func (p *objectParser) refill() bool {
	if !p.hasSource() || p.srcRem <= 0 || p.readErr != nil {
		p.exhausted = true
		return false
	}
	chunk := p.srcChunk
	if chunk <= 0 {
		chunk = 4096
	}
	want := int(min(p.srcRem, int64(chunk)))
	oldLen := len(p.data)
	if cap(p.data)-oldLen < want {
		nextCap := max(cap(p.data)*2, oldLen+want)
		var buf []byte
		if nextCap <= parseAtPoolMaxBytes && p.scratch != nil {
			if cap(*p.scratch) >= nextCap {
				buf = (*p.scratch)[:oldLen]
			} else {
				buf = make([]byte, oldLen, nextCap)
				*p.scratch = buf
			}
		} else {
			buf = make([]byte, oldLen, nextCap)
		}
		copy(buf, p.data)
		p.data = buf
	}
	dst := p.data[oldLen : oldLen+want]
	n, err := p.readSource(dst)
	if err != nil {
		p.readErr = err
		p.readOff = p.discarded + int64(oldLen+n)
		p.exhausted = true
		return false
	}
	p.data = p.data[:oldLen+n]
	p.srcRem -= int64(n)
	if p.srcChunk < 65536 {
		p.srcChunk = min(p.srcChunk*2, 65536)
	}
	return n > 0
}

// atEOF 判断是否已到达输入末尾，流式模式下自动尝试增量补给
// 返回: bool 是否已到末尾
func (p *objectParser) atEOF() bool {
	return p.pos >= len(p.data) && !p.refill()
}

// ensure 确保当前位置起至少有n字节可读
// 入参: n 所需字节数
// 返回: bool 是否满足长度要求
func (p *objectParser) ensure(n int) bool {
	for len(p.data)-p.pos < n {
		if !p.refill() {
			return false
		}
	}
	return true
}

// compact 丢弃流式解析器中已安全消费的前缀字节，将峰值内存固定在窗口大小内
func (p *objectParser) compact() {
	if !p.hasSource() || p.pos == 0 {
		return
	}
	rem := copy(p.data, p.data[p.pos:])
	p.discarded += int64(p.pos)
	p.data = p.data[:rem]
	p.pos = 0
}

// parseNonNegIntToken 直接按字节扫描非负十进制整数，避免字符串分配与strconv开销
// 返回: int64 整数值, bool 是否解析成功
func (p *objectParser) parseNonNegIntToken() (int64, bool) {
	return parseNonNegIntBytes(p.tokenBytes())
}

// skipSpace 跳过空白与注释
func (p *objectParser) skipSpace() {
	for !p.atEOF() {
		if isSpace(p.data[p.pos]) {
			p.pos++
		} else if p.data[p.pos] == '%' {
			for !p.atEOF() && p.data[p.pos] != '\r' && p.data[p.pos] != '\n' {
				p.pos++
			}
		} else {
			return
		}
	}
}

// fail 创建当前偏移位置的语法错误
// 入参: message 错误描述
// 返回: error 包含字节偏移的语法错误
func (p *objectParser) fail(message string) error {
	return &SyntaxError{Offset: p.baseOffset(p.pos), Message: message}
}

// tokenBytes 读取非分隔符组成的词法单元原始切片，不分配字符串
// 返回: []byte 词法单元切片，遇到分隔符或输入末尾时为空
func (p *objectParser) tokenBytes() []byte {
	p.skipSpace()
	start := p.pos
	for !p.atEOF() && !isDelimiter(p.data[p.pos]) {
		p.pos++
	}
	return p.data[start:p.pos]
}

// token 读取非分隔符组成的词法单元
// 返回: string 词法单元，遇到分隔符或输入末尾时为空
func (p *objectParser) token() string {
	return string(p.tokenBytes())
}

// streamDataStart 校验流头换行，诊断模式允许单独CR或换行前的水平空白
// 返回: bool 是否找到明确的数据起点
func (p *objectParser) streamDataStart() bool {
	start := p.pos
	if p.warning != nil {
		for !p.atEOF() && (p.data[p.pos] == ' ' || p.data[p.pos] == '\t' || p.data[p.pos] == 0 || p.data[p.pos] == '\f') {
			p.pos++
		}
	}
	if p.atEOF() {
		return false
	}
	if p.data[p.pos] == '\r' {
		p.pos++
		if p.atEOF() {
			return false
		}
		if p.data[p.pos] != '\n' {
			if p.warning == nil {
				return false
			}
			p.warning(Diagnostic{Offset: p.baseOffset(start), Message: "stream line ending recovered from CR"})
			return true
		}
	}
	if p.data[p.pos] != '\n' {
		return false
	}
	p.pos++
	if p.warning != nil && p.pos-start > 1 && p.data[start] != '\r' {
		p.warning(Diagnostic{Offset: p.baseOffset(start), Message: "horizontal whitespace before stream line ending"})
	}
	return true
}

// object 读取单个PDF对象
// 返回: Object 对象，null对应nil, error 语法错误
func (p *objectParser) object() (Object, error) {
	return p.objectContext(nil)
}

// objectContext 在可选取消上下文内读取单个PDF对象并在复合对象长循环中响应取消，标量热路径零Defer开销
// 入参: ctx 可选取消上下文，nil表示不检查取消
// 返回: Object 对象，null对应nil, error 语法或取消错误
func (p *objectParser) objectContext(ctx context.Context) (Object, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	p.skipSpace()
	if p.atEOF() {
		return nil, p.fail("unexpected end of object")
	}
	switch p.data[p.pos] {
	case '/':
		return p.name(ctx)
	case '(':
		return p.literalString(ctx)
	case '<':
		if p.ensure(2) && p.data[p.pos+1] == '<' {
			return p.dictionary(ctx)
		}
		return p.hexString(ctx)
	case '[':
		p.pos++
		var stack [8]Object
		n := 0
		var values Array
		for steps := 0; ; steps++ {
			if ctx != nil && steps&255 == 255 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			p.skipSpace()
			if p.atEOF() && p.final && p.warning != nil {
				p.warning(Diagnostic{Offset: p.baseOffset(p.pos), Message: "array closed at source EOF; parsed elements retained"})
				if values != nil {
					return values, nil
				}
				if n == 0 {
					return Array{}, nil
				}
				out := make(Array, n)
				copy(out, stack[:n])
				return out, nil
			}
			if !p.atEOF() && p.data[p.pos] == ']' {
				p.pos++
				if values != nil {
					return values, nil
				}
				if n == 0 {
					return Array{}, nil
				}
				out := make(Array, n)
				copy(out, stack[:n])
				return out, nil
			}
			value, err := p.objectContext(ctx)
			if err != nil {
				return nil, err
			}
			if values != nil {
				values = append(values, value)
			} else if n < len(stack) {
				stack[n] = value
				n++
			} else {
				values = make(Array, n+1, 16)
				copy(values, stack[:n])
				values[n] = value
			}
		}
	}
	raw := p.tokenBytes()
	if value, ok := parseFastInt(raw); ok {
		return p.integerOrReference(value), nil
	}
	if value, ok := parseFastReal(raw); ok {
		return Real(value), nil
	}
	if len(raw) == 4 && bytes.Equal(raw, []byte("true")) {
		return Boolean(true), nil
	}
	if len(raw) == 5 && bytes.Equal(raw, []byte("false")) {
		return Boolean(false), nil
	}
	if len(raw) == 4 && bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	token := string(raw)
	if p.content && p.warning != nil {
		token = p.contentNumber(token)
	}
	if !p.content && p.warning != nil {
		if prefix, ok := strings.CutSuffix(token, "endobj"); ok && validNumber(prefix) {
			token = prefix
			p.pos -= len("endobj")
			p.warning(Diagnostic{Offset: p.baseOffset(p.pos), Message: "numeric object adjacent to endobj; numeric value retained"})
		}
	}
	valid := validNumber(token)
	scientific := !valid && p.warning != nil && validScientificNumber(token)
	if !valid && !scientific {
		return nil, p.fail("invalid object token")
	}
	if scientific {
		p.warning(Diagnostic{Offset: p.baseOffset(p.pos - len(token)), Message: "non-standard scientific numeric notation"})
	}
	if !strings.ContainsAny(token, ".eE") {
		if value, err := strconv.ParseInt(token, 10, 64); err == nil {
			return p.integerOrReference(value), nil
		}
	}
	value, err := strconv.ParseFloat(token, 64)
	if err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
		return nil, p.fail("number out of range")
	}
	return Real(value), nil
}

// integerOrReference 通过单字节前瞻快速将已解析整数按上下文组合为间接引用，非引用场景立即回退免3遍扫描
// 入参: value 整数值
// 返回: Object 间接引用、整数或空对象
func (p *objectParser) integerOrReference(value int64) Object {
	if p.content || value < 0 || (value == 0 && p.warning == nil) {
		return Integer(value)
	}
	saved := p.pos
	p.skipSpace()
	if p.atEOF() {
		p.pos = saved
		return Integer(value)
	}
	b := p.data[p.pos]
	if pdfCharTable[b]&pdfCharDigit == 0 && b != '+' {
		p.pos = saved
		return Integer(value)
	}
	if b == '+' {
		p.pos++
		if p.atEOF() || pdfCharTable[p.data[p.pos]]&pdfCharDigit == 0 {
			p.pos = saved
			return Integer(value)
		}
	}
	var generation int64
	for !p.atEOF() {
		c := p.data[p.pos]
		if pdfCharTable[c]&pdfCharDigit != 0 {
			if generation <= 65535 {
				generation = generation*10 + int64(c-'0')
			}
			p.pos++
			continue
		}
		if pdfCharTable[c]&pdfCharDelim == 0 {
			p.pos = saved
			return Integer(value)
		}
		break
	}
	if generation > 65535 {
		p.pos = saved
		return Integer(value)
	}
	p.skipSpace()
	if !p.atEOF() && p.data[p.pos] == 'R' {
		p.pos++
		if p.atEOF() || pdfCharTable[p.data[p.pos]]&pdfCharDelim != 0 {
			if value == 0 {
				p.warning(Diagnostic{Offset: p.baseOffset(saved), Message: "zero object number in indirect reference treated as null"})
				return nil
			}
			return Reference{Number: value, Generation: generation}
		}
	}
	p.pos = saved
	return Integer(value)
}

// name 读取名称并解除十六进制转义
// 入参: ctx 可选取消上下文
// 返回: Object 名称对象, error 语法或取消错误
func (p *objectParser) name(ctx context.Context) (Object, error) {
	p.pos++
	start := p.pos
	for steps := 0; !p.atEOF() && !isDelimiter(p.data[p.pos]) && p.data[p.pos] != '#'; steps++ {
		if ctx != nil && steps&1023 == 1023 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		p.pos++
	}
	if p.pos == len(p.data) || isDelimiter(p.data[p.pos]) {
		return internPDFName(p.data[start:p.pos]), nil
	}
	value := append([]byte(nil), p.data[start:p.pos]...)
	for steps := 0; !p.atEOF() && !isDelimiter(p.data[p.pos]); steps++ {
		if ctx != nil && steps&255 == 255 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		b := p.data[p.pos]
		p.pos++
		if b == '#' {
			if !p.ensure(2) {
				return nil, p.fail("incomplete name escape")
			}
			hi, lo := hexNibbleTable[p.data[p.pos]], hexNibbleTable[p.data[p.pos+1]]
			if hi < 0 || lo < 0 {
				return nil, p.fail("invalid name escape")
			}
			b = byte(hi<<4 | lo)
			p.pos += 2
		}
		if b == 0 {
			return nil, p.fail("null byte in name")
		}
		value = append(value, b)
	}
	return Name(value), nil
}

// literalString 读取括号字符串并处理嵌套与转义，普通无转义串走单次切片复制快路径
// 入参: ctx 可选取消上下文
// 返回: Object 字符串对象, error 语法或取消错误
func (p *objectParser) literalString(ctx context.Context) (Object, error) {
	p.pos++
	start := p.pos
	for !p.atEOF() {
		if ctx != nil && (p.pos-start)&4095 == 4095 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		b := p.data[p.pos]
		if b == ')' {
			res := make(String, p.pos-start)
			copy(res, p.data[start:p.pos])
			p.pos++
			return res, nil
		}
		if b == '\\' || b == '(' || b == '\r' {
			break
		}
		p.pos++
	}
	if p.pos == len(p.data) {
		if p.final && p.warning != nil {
			res := make(String, p.pos-start)
			copy(res, p.data[start:p.pos])
			p.warning(Diagnostic{Offset: p.baseOffset(p.pos), Message: "literal string terminated at source EOF; decoded bytes retained"})
			return res, nil
		}
		return nil, p.fail("unterminated literal string")
	}
	level := 1
	value := make(String, p.pos-start, (p.pos-start)+16)
	copy(value, p.data[start:p.pos])
	for steps := 0; !p.atEOF(); steps++ {
		if ctx != nil && steps&255 == 255 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		b := p.data[p.pos]
		p.pos++
		switch b {
		case '(':
			level++
		case ')':
			level--
			if level == 0 {
				return value, nil
			}
		case '\r':
			if !p.atEOF() && p.data[p.pos] == '\n' {
				p.pos++
			}
			b = '\n'
		case '\\':
			if p.atEOF() {
				return nil, p.fail("incomplete string escape")
			}
			b = p.data[p.pos]
			p.pos++
			switch b {
			case 'n':
				b = '\n'
			case 'r':
				b = '\r'
			case 't':
				b = '\t'
			case 'b':
				b = '\b'
			case 'f':
				b = '\f'
			case '\n':
				continue
			case '\r':
				if !p.atEOF() && p.data[p.pos] == '\n' {
					p.pos++
				}
				continue
			default:
				if b >= '0' && b <= '7' {
					v := int(b - '0')
					for n := 1; n < 3 && !p.atEOF() && p.data[p.pos] >= '0' && p.data[p.pos] <= '7'; n++ {
						v = v*8 + int(p.data[p.pos]-'0')
						p.pos++
					}
					b = byte(v)
				}
			}
		}
		value = append(value, b)
	}
	if p.final && p.warning != nil {
		p.warning(Diagnostic{Offset: p.baseOffset(p.pos), Message: "literal string terminated at source EOF; decoded bytes retained"})
		return value, nil
	}
	return nil, p.fail("unterminated literal string")
}

// hexString 单遍解码十六进制字符串，短串复用栈缓冲避免中间切片分配
// 入参: ctx 可选取消上下文
// 返回: Object 字符串对象, error 语法或取消错误
func (p *objectParser) hexString(ctx context.Context) (Object, error) {
	p.pos++
	var stackBuf [64]byte
	out := stackBuf[:0]
	onHeap := false
	var high byte
	haveHigh := false
	warnedInvalid := false
	hasInvalid := false
	for steps := 0; !p.atEOF(); steps++ {
		if ctx != nil && steps&255 == 255 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		b := p.data[p.pos]
		p.pos++
		if b == '>' {
			if hasInvalid {
				return nil, p.fail("invalid hex string")
			}
			if haveHigh {
				out = append(out, high<<4)
			}
			if !onHeap && len(out) <= len(stackBuf) {
				res := make(String, len(out))
				copy(res, out)
				return res, nil
			}
			return String(out), nil
		}
		if isSpace(b) {
			continue
		}
		nib := hexNibbleTable[b]
		if nib < 0 {
			if p.warning != nil {
				if !warnedInvalid {
					p.warning(Diagnostic{Offset: p.baseOffset(p.pos - 1), Message: "invalid hex string digits ignored; valid nibbles retained"})
					warnedInvalid = true
				}
				continue
			}
			hasInvalid = true
			continue
		}
		if !haveHigh {
			high = byte(nib)
			haveHigh = true
			continue
		}
		if !onHeap && len(out) == len(stackBuf) {
			heapBuf := make([]byte, len(out), len(stackBuf)*2)
			copy(heapBuf, out)
			out = heapBuf
			onHeap = true
		}
		out = append(out, high<<4|byte(nib))
		haveHigh = false
	}
	if p.final && p.warning != nil {
		if haveHigh {
			out = append(out, high<<4)
		}
		var res String
		if !onHeap && len(out) <= len(stackBuf) {
			res = make(String, len(out))
			copy(res, out)
		} else {
			res = String(out)
		}
		p.warning(Diagnostic{Offset: p.baseOffset(p.pos), Message: "hex string terminated at source EOF; decoded bytes retained"})
		return res, nil
	}
	return nil, p.fail("unterminated hex string")
}

// dictionary 读取字典并拒绝有歧义的重复键
// 入参: ctx 可选取消上下文
// 返回: Object 字典对象, error 语法或取消错误
func (p *objectParser) dictionary(ctx context.Context) (Object, error) {
	p.pos += 2
	value := Dictionary{}
	for steps := 0; ; steps++ {
		if ctx != nil && steps&255 == 255 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		p.skipSpace()
		if p.atEOF() && p.final && p.warning != nil {
			p.warning(Diagnostic{Offset: p.baseOffset(p.pos), Message: "dictionary closed at source EOF; parsed entries retained"})
			return value, nil
		}
		if p.ensure(2) && p.data[p.pos] == '>' && p.data[p.pos+1] == '>' {
			p.pos += 2
			return value, nil
		}
		if p.atEOF() || p.data[p.pos] != '/' {
			return nil, p.fail("expected dictionary key")
		}
		key, err := p.name(ctx)
		if err != nil {
			return nil, err
		}
		name := key.(Name)
		if _, exists := value[name]; exists {
			if p.warning == nil {
				return nil, p.fail("duplicate dictionary key")
			}
			p.warning(Diagnostic{Offset: p.baseOffset(p.pos), Message: "duplicate dictionary key " + string(name) + "; last value retained"})
		}
		entry, err := p.objectContext(ctx)
		if err != nil {
			return nil, err
		}
		if font, ok := entry.(Name); ok && p.warning != nil && (name == "BaseFont" || name == "FontName") {
			for count := 0; count < 8; count++ {
				saved := p.pos
				part := p.token()
				if part == "" {
					p.pos = saved
					break
				}
				if !fontNamePart(part) || len(font)+len(part) > 2048 {
					return nil, p.fail("invalid unescaped font name")
				}
				font += Name(" " + part)
				p.warning(Diagnostic{Offset: p.baseOffset(saved), Message: "unescaped space in font name; complete name retained"})
			}
			entry = font
		}
		value[name] = entry
	}
}
