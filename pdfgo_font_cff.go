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
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
)

// maxCFFRealLength 限制单个CFF十进制浮点字面量的最大字符数，防止异常输入引发巨量分配
const maxCFFRealLength = 128

// cffExpertCharset 按CFF规范附录C保存Expert字符集的SID顺序
var cffExpertCharset = [...]uint16{
	0, 1, 229, 230, 231, 232, 233, 234, 235, 236, 237, 238, 13, 14, 15, 99,
	239, 240, 241, 242, 243, 244, 245, 246, 247, 248, 27, 28, 249, 250, 251, 252,
	253, 254, 255, 256, 257, 258, 259, 260, 261, 262, 263, 264, 265, 266, 109, 110,
	267, 268, 269, 270, 271, 272, 273, 274, 275, 276, 277, 278, 279, 280, 281, 282,
	283, 284, 285, 286, 287, 288, 289, 290, 291, 292, 293, 294, 295, 296, 297, 298,
	299, 300, 301, 302, 303, 304, 305, 306, 307, 308, 309, 310, 311, 312, 313, 314,
	315, 316, 317, 318, 158, 155, 163, 319, 320, 321, 322, 323, 324, 325, 326, 150,
	164, 169, 327, 328, 329, 330, 331, 332, 333, 334, 335, 336, 337, 338, 339, 340,
	341, 342, 343, 344, 345, 346, 347, 348, 349, 350, 351, 352, 353, 354, 355, 356,
	357, 358, 359, 360, 361, 362, 363, 364, 365, 366, 367, 368, 369, 370, 371, 372,
	373, 374, 375, 376, 377, 378,
}

// cffExpertSubsetCharset 按CFF规范附录C保存ExpertSubset字符集的SID顺序
var cffExpertSubsetCharset = [...]uint16{
	0, 1, 231, 232, 235, 236, 237, 238, 13, 14, 15, 99, 239, 240, 241, 242,
	243, 244, 245, 246, 247, 248, 27, 28, 249, 250, 251, 253, 254, 255, 256, 257,
	258, 259, 260, 261, 262, 263, 264, 265, 266, 109, 110, 267, 268, 269, 270, 272,
	300, 301, 302, 305, 314, 315, 158, 155, 163, 320, 321, 322, 323, 324, 325, 326,
	150, 164, 169, 327, 328, 329, 330, 331, 332, 333, 334, 335, 336, 337, 338, 339,
	340, 341, 342, 343, 344, 345, 346,
}

// cffExpertEncoding 按CFF规范附录B保存ExpertEncoding的字符码到SID映射
var cffExpertEncoding = [256]uint16{
	32: 1, 33: 229, 34: 230, 36: 231, 37: 232, 38: 233, 39: 234,
	40: 235, 41: 236, 42: 237, 43: 238, 44: 13, 45: 14, 46: 15, 47: 99,
	48: 239, 49: 240, 50: 241, 51: 242, 52: 243, 53: 244, 54: 245, 55: 246,
	56: 247, 57: 248, 58: 27, 59: 28, 60: 249, 61: 250, 62: 251, 63: 252,
	65: 253, 66: 254, 67: 255, 68: 256, 69: 257, 73: 258, 76: 259, 77: 260,
	78: 261, 79: 262, 82: 263, 83: 264, 84: 265, 86: 266, 87: 109, 88: 110,
	89: 267, 90: 268, 91: 269, 93: 270, 94: 271, 95: 272, 96: 273,
	97: 274, 98: 275, 99: 276, 100: 277, 101: 278, 102: 279, 103: 280,
	104: 281, 105: 282, 106: 283, 107: 284, 108: 285, 109: 286, 110: 287,
	111: 288, 112: 289, 113: 290, 114: 291, 115: 292, 116: 293, 117: 294,
	118: 295, 119: 296, 120: 297, 121: 298, 122: 299, 123: 300, 124: 301,
	125: 302, 126: 303, 161: 304, 162: 305, 163: 306, 166: 307, 167: 308,
	168: 309, 169: 310, 170: 311, 172: 312, 175: 313, 178: 314, 179: 315,
	182: 316, 183: 317, 184: 318, 188: 158, 189: 155, 190: 163, 191: 319,
	192: 320, 193: 321, 194: 322, 195: 323, 196: 324, 197: 325, 200: 326,
	201: 150, 202: 164, 203: 169, 204: 327, 205: 328, 206: 329, 207: 330,
	208: 331, 209: 332, 210: 333, 211: 334, 212: 335, 213: 336, 214: 337,
	215: 338, 216: 339, 217: 340, 218: 341, 219: 342, 220: 343, 221: 344,
	222: 345, 223: 346, 224: 347, 225: 348, 226: 349, 227: 350, 228: 351,
	229: 352, 230: 353, 231: 354, 232: 355, 233: 356, 234: 357, 235: 358,
	236: 359, 237: 360, 238: 361, 239: 362, 240: 363, 241: 364, 242: 365,
	243: 366, 244: 367, 245: 368, 246: 369, 247: 370, 248: 371, 249: 372,
	250: 373, 251: 374, 252: 375, 253: 376, 254: 377, 255: 378,
}

// cffStandardNames 按CFF标准SID顺序保存字形名称
var cffStandardNames = [391]string{
	".notdef", "space", "exclam", "quotedbl", "numbersign", "dollar", "percent", "ampersand", "quoteright", "parenleft", "parenright", "asterisk",
	"plus", "comma", "hyphen", "period", "slash", "zero", "one", "two", "three", "four", "five", "six",
	"seven", "eight", "nine", "colon", "semicolon", "less", "equal", "greater", "question", "at", "A", "B",
	"C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N",
	"O", "P", "Q", "R", "S", "T", "U", "V", "W", "X", "Y", "Z",
	"bracketleft", "backslash", "bracketright", "asciicircum", "underscore", "quoteleft", "a", "b", "c", "d", "e", "f",
	"g", "h", "i", "j", "k", "l", "m", "n", "o", "p", "q", "r",
	"s", "t", "u", "v", "w", "x", "y", "z", "braceleft", "bar", "braceright", "asciitilde",
	"exclamdown", "cent", "sterling", "fraction", "yen", "florin", "section", "currency", "quotesingle", "quotedblleft", "guillemotleft", "guilsinglleft",
	"guilsinglright", "fi", "fl", "endash", "dagger", "daggerdbl", "periodcentered", "paragraph", "bullet", "quotesinglbase", "quotedblbase", "quotedblright",
	"guillemotright", "ellipsis", "perthousand", "questiondown", "grave", "acute", "circumflex", "tilde", "macron", "breve", "dotaccent", "dieresis",
	"ring", "cedilla", "hungarumlaut", "ogonek", "caron", "emdash", "AE", "ordfeminine", "Lslash", "Oslash", "OE", "ordmasculine",
	"ae", "dotlessi", "lslash", "oslash", "oe", "germandbls", "onesuperior", "logicalnot", "mu", "trademark", "Eth", "onehalf",
	"plusminus", "Thorn", "onequarter", "divide", "brokenbar", "degree", "thorn", "threequarters", "twosuperior", "registered", "minus", "eth",
	"multiply", "threesuperior", "copyright", "Aacute", "Acircumflex", "Adieresis", "Agrave", "Aring", "Atilde", "Ccedilla", "Eacute", "Ecircumflex",
	"Edieresis", "Egrave", "Iacute", "Icircumflex", "Idieresis", "Igrave", "Ntilde", "Oacute", "Ocircumflex", "Odieresis", "Ograve", "Otilde",
	"Scaron", "Uacute", "Ucircumflex", "Udieresis", "Ugrave", "Yacute", "Ydieresis", "Zcaron", "aacute", "acircumflex", "adieresis", "agrave",
	"aring", "atilde", "ccedilla", "eacute", "ecircumflex", "edieresis", "egrave", "iacute", "icircumflex", "idieresis", "igrave", "ntilde",
	"oacute", "ocircumflex", "odieresis", "ograve", "otilde", "scaron", "uacute", "ucircumflex", "udieresis", "ugrave", "yacute", "ydieresis",
	"zcaron", "exclamsmall", "Hungarumlautsmall", "dollaroldstyle", "dollarsuperior", "ampersandsmall", "Acutesmall", "parenleftsuperior", "parenrightsuperior", "twodotenleader", "onedotenleader", "zerooldstyle",
	"oneoldstyle", "twooldstyle", "threeoldstyle", "fouroldstyle", "fiveoldstyle", "sixoldstyle", "sevenoldstyle", "eightoldstyle", "nineoldstyle", "commasuperior", "threequartersemdash", "periodsuperior",
	"questionsmall", "asuperior", "bsuperior", "centsuperior", "dsuperior", "esuperior", "isuperior", "lsuperior", "msuperior", "nsuperior", "osuperior", "rsuperior",
	"ssuperior", "tsuperior", "ff", "ffi", "ffl", "parenleftinferior", "parenrightinferior", "Circumflexsmall", "hyphensuperior", "Gravesmall", "Asmall", "Bsmall",
	"Csmall", "Dsmall", "Esmall", "Fsmall", "Gsmall", "Hsmall", "Ismall", "Jsmall", "Ksmall", "Lsmall", "Msmall", "Nsmall",
	"Osmall", "Psmall", "Qsmall", "Rsmall", "Ssmall", "Tsmall", "Usmall", "Vsmall", "Wsmall", "Xsmall", "Ysmall", "Zsmall",
	"colonmonetary", "onefitted", "rupiah", "Tildesmall", "exclamdownsmall", "centoldstyle", "Lslashsmall", "Scaronsmall", "Zcaronsmall", "Dieresissmall", "Brevesmall", "Caronsmall",
	"Dotaccentsmall", "Macronsmall", "figuredash", "hypheninferior", "Ogoneksmall", "Ringsmall", "Cedillasmall", "questiondownsmall", "oneeighth", "threeeighths", "fiveeighths", "seveneighths",
	"onethird", "twothirds", "zerosuperior", "foursuperior", "fivesuperior", "sixsuperior", "sevensuperior", "eightsuperior", "ninesuperior", "zeroinferior", "oneinferior", "twoinferior",
	"threeinferior", "fourinferior", "fiveinferior", "sixinferior", "seveninferior", "eightinferior", "nineinferior", "centinferior", "dollarinferior", "periodinferior", "commainferior", "Agravesmall",
	"Aacutesmall", "Acircumflexsmall", "Atildesmall", "Adieresissmall", "Aringsmall", "AEsmall", "Ccedillasmall", "Egravesmall", "Eacutesmall", "Ecircumflexsmall", "Edieresissmall", "Igravesmall",
	"Iacutesmall", "Icircumflexsmall", "Idieresissmall", "Ethsmall", "Ntildesmall", "Ogravesmall", "Oacutesmall", "Ocircumflexsmall", "Otildesmall", "Odieresissmall", "OEsmall", "Oslashsmall",
	"Ugravesmall", "Uacutesmall", "Ucircumflexsmall", "Udieresissmall", "Yacutesmall", "Thornsmall", "Ydieresissmall", "001.000", "001.001", "001.002", "001.003", "Black",
	"Bold", "Book", "Light", "Medium", "Regular", "Roman", "Semibold",
}

// cffIndex 读取CFF索引，返回切片及索引之后的位置
// 入参: ctx 取消上下文, data CFF数据, offset 索引起始位置
// 返回: [][]byte 索引项, int 索引结束位置, error 错误或取消信息
func cffIndex(ctx context.Context, data []byte, offset int) ([][]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if offset < 0 || offset > len(data)-2 {
		return nil, 0, fmt.Errorf("truncated CFF index")
	}
	count := int(binary.BigEndian.Uint16(data[offset:]))
	if count == 0 {
		return nil, offset + 2, nil
	}
	if offset+3 > len(data) {
		return nil, 0, fmt.Errorf("truncated CFF index header")
	}
	width := int(data[offset+2])
	if width < 1 || width > 4 || count+1 > (len(data)-offset-3)/width {
		return nil, 0, fmt.Errorf("invalid CFF index offsets")
	}
	base := offset + 3 + (count+1)*width
	readOffset := func(n int) uint64 {
		v := uint64(0)
		for _, b := range data[offset+3+n*width : offset+3+(n+1)*width] {
			v = v<<8 | uint64(b)
		}
		return v
	}
	var previous uint64
	for n := 0; n <= count; n++ {
		if n&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		v := readOffset(n)
		if v < 1 || v-1 > uint64(len(data)-base) || n > 0 && v < previous {
			return nil, 0, fmt.Errorf("invalid CFF index range")
		}
		if n == 0 && v != 1 {
			return nil, 0, fmt.Errorf("invalid first CFF index offset")
		}
		previous = v
	}
	items := make([][]byte, count)
	start := base
	for n := range items {
		if n&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
		}
		end := base + int(readOffset(n+1)-1)
		items[n] = data[start:end]
		start = end
	}
	return items, start, ctx.Err()
}

// cffDictionary 读取CFF字典数值及双字节操作符
// 入参: ctx 取消上下文, data 字典数据
// 返回: map[int][]float64 操作符及数值列表, error 错误或取消信息
func cffDictionary(ctx context.Context, data []byte) (map[int][]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := map[int][]float64{}
	var values []float64
	for p, steps := 0, 0; p < len(data); steps++ {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		b := data[p]
		p++
		var value float64
		switch {
		case b <= 21:
			op := int(b)
			if b == 12 {
				if p == len(data) {
					return nil, fmt.Errorf("truncated CFF operator")
				}
				op = 1200 + int(data[p])
				p++
			}
			if len(values) == 0 && !(op >= 6 && op <= 9 || op == 1212 || op == 1213) {
				return nil, fmt.Errorf("missing CFF dictionary operands")
			}
			result[op] = values
			values = nil
			continue
		case b == 28:
			if p+2 > len(data) {
				return nil, fmt.Errorf("truncated CFF integer")
			}
			value = float64(int16(binary.BigEndian.Uint16(data[p:])))
			p += 2
		case b == 29:
			if p+4 > len(data) {
				return nil, fmt.Errorf("truncated CFF integer")
			}
			value = float64(int32(binary.BigEndian.Uint32(data[p:])))
			p += 4
		case b == 30:
			var buf [maxCFFRealLength]byte
			size := 0
			ended := false
			for p < len(data) && !ended {
				v := data[p]
				p++
				for _, n := range [2]byte{v >> 4, v & 15} {
					switch {
					case n < 10:
						if size >= len(buf) {
							return nil, fmt.Errorf("invalid CFF real")
						}
						buf[size] = '0' + n
						size++
					case n == 10:
						if size >= len(buf) {
							return nil, fmt.Errorf("invalid CFF real")
						}
						buf[size] = '.'
						size++
					case n == 11:
						if size >= len(buf) {
							return nil, fmt.Errorf("invalid CFF real")
						}
						buf[size] = 'E'
						size++
					case n == 12:
						if size+2 > len(buf) {
							return nil, fmt.Errorf("invalid CFF real")
						}
						buf[size], buf[size+1] = 'E', '-'
						size += 2
					case n == 14:
						if size >= len(buf) {
							return nil, fmt.Errorf("invalid CFF real")
						}
						buf[size] = '-'
						size++
					case n == 15:
						ended = true
					default:
						return nil, fmt.Errorf("invalid CFF real")
					}
					if ended {
						if v>>4 == 15 && v&15 != 15 {
							return nil, fmt.Errorf("invalid CFF real padding")
						}
						break
					}
				}
			}
			var err error
			value, err = strconv.ParseFloat(string(buf[:size]), 64)
			if !ended || err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
				return nil, fmt.Errorf("invalid CFF real")
			}
		case b >= 32 && b <= 246:
			value = float64(int(b) - 139)
		case b >= 247 && b <= 254:
			if p == len(data) {
				return nil, fmt.Errorf("truncated CFF integer")
			}
			if b <= 250 {
				value = float64((int(b)-247)*256 + int(data[p]) + 108)
			} else {
				value = -float64((int(b)-251)*256 + int(data[p]) + 108)
			}
			p++
		default:
			return nil, fmt.Errorf("invalid CFF dictionary byte")
		}
		if len(values) == 48 {
			return nil, fmt.Errorf("CFF dictionary operand limit exceeded")
		}
		values = append(values, value)
	}
	if len(values) != 0 {
		return nil, fmt.Errorf("unused CFF dictionary operands")
	}
	return result, ctx.Err()
}

// cffFontMappingWithGlyphMap 读取CFF字形选择，非CID程序优先使用明确的CIDToGIDMap
// 入参: ctx 取消上下文, data CFF数据, composite 复合字体, encoding 基础编码, differences 编码差异, programType 容器类型, glyphMap 原始CID到GID表
// 返回: map[uint32]uint16 字形映射, map[uint32]string 字形名称, error 结构或取消错误
func cffFontMappingWithGlyphMap(ctx context.Context, data []byte, composite bool, encoding Name, differences map[uint32]string, programType Name, glyphMap []byte) (map[uint32]uint16, map[uint32]string, error) {
	dict, stringsIndex, chars, err := cffFontData(ctx, data)
	if err != nil {
		return nil, nil, err
	}
	if kind := dict[1206]; programType == "OpenType" && len(kind) != 0 && kind[0] != 2 {
		return nil, nil, &UnsupportedError{Feature: "OpenType CFF charstring type"}
	}
	cidKeyed := false
	for operator := 1230; operator <= 1238; operator++ {
		if _, present := dict[operator]; present {
			cidKeyed = true
			break
		}
	}
	if !composite && cidKeyed {
		return nil, nil, fmt.Errorf("CID-keyed CFF font requires composite font")
	}
	if composite && !cidKeyed {
		glyphs := make(map[uint32]uint16, len(chars))
		if glyphMap != nil {
			for cid := 0; cid < len(glyphMap)/2 && cid <= 65535; cid++ {
				if cid&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, nil, err
					}
				}
				gid := binary.BigEndian.Uint16(glyphMap[cid*2:])
				if gid != 0 && int(gid) < len(chars) {
					glyphs[uint32(cid)] = gid
				}
			}
			return glyphs, nil, ctx.Err()
		}
		for gid := range chars {
			if gid&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
			}
			glyphs[uint32(gid)] = uint16(gid)
		}
		return glyphs, nil, ctx.Err()
	}
	charset, err := cffCharset(ctx, data, dict, len(chars))
	if err != nil {
		return nil, nil, err
	}
	bySID := make(map[uint32]uint16, len(charset))
	for gid, sid := range charset {
		if gid&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
		}
		bySID[uint32(sid)] = uint16(gid)
	}
	if composite {
		if len(dict[1230]) != 3 {
			return nil, nil, fmt.Errorf("CID CFF lacks ROS")
		}
		return bySID, nil, ctx.Err()
	}
	encodingOffset := 0
	if encoding == "" {
		encodingOffset, err = cffOffset(data, dict, 16, 0)
		if err != nil {
			return nil, nil, err
		}
		if encodingOffset == 0 {
			encoding = "StandardEncoding"
		}
	}
	mapping := map[uint32]uint16{}
	if encoding == "" && encodingOffset == 1 {
		for code, sid := range cffExpertEncoding {
			if gid, ok := bySID[uint32(sid)]; ok && sid != 0 {
				mapping[uint32(code)] = gid
			}
		}
	} else if encoding == "" {
		if encodingOffset+2 > len(data) {
			return nil, nil, fmt.Errorf("truncated CFF encoding")
		}
		format, pos := data[encodingOffset], encodingOffset+1
		count := int(data[pos])
		pos++
		gid := 1
		for n := 0; n < count; n++ {
			if pos >= len(data) {
				return nil, nil, fmt.Errorf("truncated CFF encoding")
			}
			first, run := int(data[pos]), 1
			pos++
			switch format & 127 {
			case 0:
			case 1:
				if pos == len(data) {
					return nil, nil, fmt.Errorf("truncated CFF encoding range")
				}
				run += int(data[pos])
				pos++
			default:
				return nil, nil, fmt.Errorf("invalid CFF encoding format")
			}
			if first+run > 256 || gid+run > len(chars) {
				return nil, nil, fmt.Errorf("invalid CFF encoding range")
			}
			for code := first; code < first+run; code++ {
				if _, ok := mapping[uint32(code)]; ok {
					return nil, nil, fmt.Errorf("duplicate CFF character code")
				}
				mapping[uint32(code)] = uint16(gid)
				gid++
			}
		}
		if format&128 != 0 {
			if pos == len(data) {
				return nil, nil, fmt.Errorf("truncated CFF supplement")
			}
			count = int(data[pos])
			pos++
			if count > (len(data)-pos)/3 {
				return nil, nil, fmt.Errorf("truncated CFF supplements")
			}
			for n := 0; n < count; n++ {
				code := uint32(data[pos])
				sid := uint32(binary.BigEndian.Uint16(data[pos+1:]))
				pos += 3
				gid, ok := bySID[sid]
				if !ok {
					return nil, nil, fmt.Errorf("missing CFF supplement glyph")
				}
				mapping[code] = gid
			}
		}
	}
	glyphNames := map[uint32]string{}
	if encoding == "" && encodingOffset == 1 {
		for code, sid := range cffExpertEncoding {
			if sid != 0 {
				glyphNames[uint32(code)] = cffStandardNames[sid]
			}
		}
	}
	for code, gid := range mapping {
		sid := int(charset[gid])
		if sid < len(cffStandardNames) {
			glyphNames[code] = cffStandardNames[sid]
		} else {
			if sid-391 >= len(stringsIndex) {
				return nil, nil, fmt.Errorf("invalid CFF string identifier")
			}
			glyphNames[code] = string(stringsIndex[sid-391])
		}
	}
	if encoding != "" || len(differences) > 0 {
		byName := map[string]uint16{}
		for gid, sid := range charset {
			if gid&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
			}
			if int(sid) < len(cffStandardNames) {
				byName[cffStandardNames[sid]] = uint16(gid)
			} else if int(sid)-len(cffStandardNames) < len(stringsIndex) {
				byName[string(stringsIndex[int(sid)-len(cffStandardNames)])] = uint16(gid)
			} else {
				return nil, nil, fmt.Errorf("invalid CFF string identifier")
			}
		}
		if encoding != "" {
			var base []string
			switch encoding {
			case "WinAnsiEncoding":
				base = pdfWinAnsiNames[:]
			case "MacRomanEncoding":
				base = pdfMacRomanNames[:]
			case "MacExpertEncoding":
				base = pdfMacExpertNames[:]
			case "StandardEncoding":
				base = pdfStandardNames[:]
			default:
				return nil, nil, &UnsupportedError{Feature: "external CFF encoding"}
			}
			mapping = map[uint32]uint16{}
			glyphNames = map[uint32]string{}
			for code, name := range base {
				if name != "" {
					glyphNames[uint32(code)] = name
				}
				if gid, ok := byName[name]; ok && name != "" && name != ".notdef" {
					mapping[uint32(code)] = gid
				}
			}
		}
		for code, name := range differences {
			gid, ok := byName[name]
			if !ok {
				delete(mapping, code)
				glyphNames[code] = name
				continue
			}
			mapping[code] = gid
			glyphNames[code] = name
		}
	}
	return mapping, glyphNames, ctx.Err()
}

// cffFontData 读取单字体CFF的顶层字典、字符串及字形程序
// 入参: ctx 取消上下文, data CFF字体数据
// 返回: map[int][]float64 顶层字典, [][]byte 字符串, [][]byte 字形程序, error 错误或取消信息
func cffFontData(ctx context.Context, data []byte) (map[int][]float64, [][]byte, [][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if len(data) < 4 || data[0] != 1 || data[2] < 4 || data[3] < 1 || data[3] > 4 {
		return nil, nil, nil, fmt.Errorf("invalid CFF header")
	}
	names, end, err := cffIndex(ctx, data, int(data[2]))
	if err != nil {
		return nil, nil, nil, err
	}
	if len(names) != 1 {
		return nil, nil, nil, &UnsupportedError{Feature: "CFF font set"}
	}
	tops, end, err := cffIndex(ctx, data, end)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(tops) != 1 {
		return nil, nil, nil, fmt.Errorf("invalid CFF top dictionary count")
	}
	stringsIndex, _, err := cffIndex(ctx, data, end)
	if err != nil {
		return nil, nil, nil, err
	}
	dict, err := cffDictionary(ctx, tops[0])
	if err != nil {
		return nil, nil, nil, err
	}
	if matrix, ok := dict[1207]; ok {
		if len(matrix) != 6 {
			return nil, nil, nil, fmt.Errorf("invalid CFF FontMatrix length")
		}
		determinant := matrix[0]*matrix[3] - matrix[1]*matrix[2]
		if math.IsInf(determinant, 0) || math.IsNaN(determinant) || determinant == 0 {
			return nil, nil, nil, fmt.Errorf("singular CFF FontMatrix")
		}
	}
	if kind, ok := dict[1206]; ok && (len(kind) != 1 || kind[0] != 1 && kind[0] != 2) {
		return nil, nil, nil, &UnsupportedError{Feature: "CFF charstring type"}
	}
	charOffset, err := cffOffset(data, dict, 17, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	if charOffset == 0 {
		return nil, nil, nil, fmt.Errorf("missing CFF charstrings")
	}
	chars, _, err := cffIndex(ctx, data, charOffset)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(chars) == 0 {
		return nil, nil, nil, fmt.Errorf("empty CFF charstrings")
	}
	return dict, stringsIndex, chars, ctx.Err()
}

// cffOffset 读取顶层字典的预定义值或数据偏移
// 入参: data CFF数据, dict 顶层字典, op 操作符, fallback 默认值
// 返回: int 偏移或预定义值, error 错误信息
func cffOffset(data []byte, dict map[int][]float64, op, fallback int) (int, error) {
	values, ok := dict[op]
	if !ok {
		return fallback, nil
	}
	if len(values) != 1 || values[0] < 0 || values[0] > float64(len(data)) || values[0] != math.Trunc(values[0]) {
		return 0, fmt.Errorf("invalid CFF offset")
	}
	return int(values[0]), nil
}

// cffCharset 按CFF规范第13节及附录C读取字形标识
// 入参: ctx 取消上下文, data CFF数据, dict 顶层字典, count 字形数
// 返回: []uint16 SID或CID列表, error 错误或取消信息
func cffCharset(ctx context.Context, data []byte, dict map[int][]float64, count int) ([]uint16, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	offset, err := cffOffset(data, dict, 15, 0)
	if err != nil {
		return nil, err
	}
	if ros, ok := dict[1230]; ok && (len(ros) != 3 || offset <= 2) {
		return nil, fmt.Errorf("invalid CID CFF charset")
	}
	charset := make([]uint16, count)
	if offset <= 2 {
		if offset == 0 {
			if count > 229 {
				return nil, fmt.Errorf("invalid ISOAdobe charset length")
			}
			for gid := range charset {
				charset[gid] = uint16(gid)
			}
		} else {
			predefined := cffExpertCharset[:]
			if offset == 2 {
				predefined = cffExpertSubsetCharset[:]
			}
			if count > len(predefined) {
				return nil, fmt.Errorf("invalid predefined CFF charset length")
			}
			copy(charset, predefined)
		}
		return charset, ctx.Err()
	}
	if offset >= len(data) {
		return nil, fmt.Errorf("invalid CFF charset offset")
	}
	format, pos := data[offset], offset+1
	if format > 2 {
		return nil, fmt.Errorf("invalid CFF charset format")
	}
	seen := map[uint16]bool{0: true}
	for gid := 1; gid < count; {
		if gid&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if pos+2 > len(data) {
			return nil, fmt.Errorf("truncated CFF charset")
		}
		first := int(binary.BigEndian.Uint16(data[pos:]))
		pos += 2
		run := 1
		switch format {
		case 1:
			if pos == len(data) {
				return nil, fmt.Errorf("truncated CFF charset range")
			}
			run += int(data[pos])
			pos++
		case 2:
			if pos+2 > len(data) {
				return nil, fmt.Errorf("truncated CFF charset range")
			}
			run += int(binary.BigEndian.Uint16(data[pos:]))
			pos += 2
		}
		if run > count-gid || first+run > 65536 {
			return nil, fmt.Errorf("invalid CFF charset range")
		}
		for n := 0; n < run; n++ {
			if n&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			sid := uint16(first + n)
			if seen[sid] {
				return nil, fmt.Errorf("duplicate CFF charset identifier")
			}
			seen[sid] = true
			charset[gid] = sid
			gid++
		}
	}
	return charset, ctx.Err()
}
