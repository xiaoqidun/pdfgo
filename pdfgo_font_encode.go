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
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// pdfWinAnsiNames 保存PDF标准WinAnsiEncoding的字形名称
var pdfWinAnsiNames = [256]string{
	".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	"space", "exclam", "quotedbl", "numbersign", "dollar", "percent", "ampersand", "quotesingle", "parenleft", "parenright", "asterisk", "plus", "comma", "hyphen", "period", "slash",
	"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "colon", "semicolon", "less", "equal", "greater", "question",
	"at", "A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N", "O",
	"P", "Q", "R", "S", "T", "U", "V", "W", "X", "Y", "Z", "bracketleft", "backslash", "bracketright", "asciicircum", "underscore",
	"grave", "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o",
	"p", "q", "r", "s", "t", "u", "v", "w", "x", "y", "z", "braceleft", "bar", "braceright", "asciitilde", "bullet",
	"Euro", "bullet", "quotesinglbase", "florin", "quotedblbase", "ellipsis", "dagger", "daggerdbl", "circumflex", "perthousand", "Scaron", "guilsinglleft", "OE", "bullet", "Zcaron", "bullet",
	"bullet", "quoteleft", "quoteright", "quotedblleft", "quotedblright", "bullet", "endash", "emdash", "tilde", "trademark", "scaron", "guilsinglright", "oe", "bullet", "zcaron", "Ydieresis",
	"space", "exclamdown", "cent", "sterling", "currency", "yen", "brokenbar", "section", "dieresis", "copyright", "ordfeminine", "guillemotleft", "logicalnot", "hyphen", "registered", "macron",
	"degree", "plusminus", "twosuperior", "threesuperior", "acute", "mu", "paragraph", "periodcentered", "cedilla", "onesuperior", "ordmasculine", "guillemotright", "onequarter", "onehalf", "threequarters", "questiondown",
	"Agrave", "Aacute", "Acircumflex", "Atilde", "Adieresis", "Aring", "AE", "Ccedilla", "Egrave", "Eacute", "Ecircumflex", "Edieresis", "Igrave", "Iacute", "Icircumflex", "Idieresis",
	"Eth", "Ntilde", "Ograve", "Oacute", "Ocircumflex", "Otilde", "Odieresis", "multiply", "Oslash", "Ugrave", "Uacute", "Ucircumflex", "Udieresis", "Yacute", "Thorn", "germandbls",
	"agrave", "aacute", "acircumflex", "atilde", "adieresis", "aring", "ae", "ccedilla", "egrave", "eacute", "ecircumflex", "edieresis", "igrave", "iacute", "icircumflex", "idieresis",
	"eth", "ntilde", "ograve", "oacute", "ocircumflex", "otilde", "odieresis", "divide", "oslash", "ugrave", "uacute", "ucircumflex", "udieresis", "yacute", "thorn", "ydieresis",
}

// pdfMacRomanNames 保存PDF标准MacRomanEncoding的字形名称
var pdfMacRomanNames = [256]string{
	".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	"space", "exclam", "quotedbl", "numbersign", "dollar", "percent", "ampersand", "quotesingle", "parenleft", "parenright", "asterisk", "plus", "comma", "hyphen", "period", "slash",
	"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "colon", "semicolon", "less", "equal", "greater", "question",
	"at", "A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N", "O",
	"P", "Q", "R", "S", "T", "U", "V", "W", "X", "Y", "Z", "bracketleft", "backslash", "bracketright", "asciicircum", "underscore",
	"grave", "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o",
	"p", "q", "r", "s", "t", "u", "v", "w", "x", "y", "z", "braceleft", "bar", "braceright", "asciitilde", ".notdef",
	"Adieresis", "Aring", "Ccedilla", "Eacute", "Ntilde", "Odieresis", "Udieresis", "aacute", "agrave", "acircumflex", "adieresis", "atilde", "aring", "ccedilla", "eacute", "egrave",
	"ecircumflex", "edieresis", "iacute", "igrave", "icircumflex", "idieresis", "ntilde", "oacute", "ograve", "ocircumflex", "odieresis", "otilde", "uacute", "ugrave", "ucircumflex", "udieresis",
	"dagger", "degree", "cent", "sterling", "section", "bullet", "paragraph", "germandbls", "registered", "copyright", "trademark", "acute", "dieresis", "notequal", "AE", "Oslash",
	"infinity", "plusminus", "lessequal", "greaterequal", "yen", "mu", "partialdiff", "summation", "product", "pi", "integral", "ordfeminine", "ordmasculine", "Omega", "ae", "oslash",
	"questiondown", "exclamdown", "logicalnot", "radical", "florin", "approxequal", "Delta", "guillemotleft", "guillemotright", "ellipsis", "space", "Agrave", "Atilde", "Otilde", "OE", "oe",
	"endash", "emdash", "quotedblleft", "quotedblright", "quoteleft", "quoteright", "divide", "lozenge", "ydieresis", "Ydieresis", "fraction", "currency", "guilsinglleft", "guilsinglright", "fi", "fl",
	"daggerdbl", "periodcentered", "quotesinglbase", "quotedblbase", "perthousand", "Acircumflex", "Ecircumflex", "Aacute", "Edieresis", "Egrave", "Iacute", "Icircumflex", "Idieresis", "Igrave", "Oacute", "Ocircumflex",
	"apple", "Ograve", "Uacute", "Ucircumflex", "Ugrave", "dotlessi", "circumflex", "tilde", "macron", "breve", "dotaccent", "ring", "cedilla", "hungarumlaut", "ogonek", "caron",
}

// pdfMacExpertNames 按PDF32000-1附录D.4保存MacExpertEncoding，与CFFExpertEncoding区分
var pdfMacExpertNames = [256]string{
	0o040: "space",
	0o041: "exclamsmall",
	0o042: "Hungarumlautsmall",
	0o043: "centoldstyle",
	0o044: "dollaroldstyle",
	0o045: "dollarsuperior",
	0o046: "ampersandsmall",
	0o047: "Acutesmall",
	0o050: "parenleftsuperior",
	0o051: "parenrightsuperior",
	0o052: "twodotenleader",
	0o053: "onedotenleader",
	0o054: "comma",
	0o055: "hyphen",
	0o056: "period",
	0o057: "fraction",
	0o060: "zerooldstyle",
	0o061: "oneoldstyle",
	0o062: "twooldstyle",
	0o063: "threeoldstyle",
	0o064: "fouroldstyle",
	0o065: "fiveoldstyle",
	0o066: "sixoldstyle",
	0o067: "sevenoldstyle",
	0o070: "eightoldstyle",
	0o071: "nineoldstyle",
	0o072: "colon",
	0o073: "semicolon",
	0o075: "threequartersemdash",
	0o077: "questionsmall",
	0o104: "Ethsmall",
	0o107: "onequarter",
	0o110: "onehalf",
	0o111: "threequarters",
	0o112: "oneeighth",
	0o113: "threeeighths",
	0o114: "fiveeighths",
	0o115: "seveneighths",
	0o116: "onethird",
	0o117: "twothirds",
	0o126: "ff",
	0o127: "fi",
	0o130: "fl",
	0o131: "ffi",
	0o132: "ffl",
	0o133: "parenleftinferior",
	0o135: "parenrightinferior",
	0o136: "Circumflexsmall",
	0o137: "hypheninferior",
	0o140: "Gravesmall",
	0o141: "Asmall",
	0o142: "Bsmall",
	0o143: "Csmall",
	0o144: "Dsmall",
	0o145: "Esmall",
	0o146: "Fsmall",
	0o147: "Gsmall",
	0o150: "Hsmall",
	0o151: "Ismall",
	0o152: "Jsmall",
	0o153: "Ksmall",
	0o154: "Lsmall",
	0o155: "Msmall",
	0o156: "Nsmall",
	0o157: "Osmall",
	0o160: "Psmall",
	0o161: "Qsmall",
	0o162: "Rsmall",
	0o163: "Ssmall",
	0o164: "Tsmall",
	0o165: "Usmall",
	0o166: "Vsmall",
	0o167: "Wsmall",
	0o170: "Xsmall",
	0o171: "Ysmall",
	0o172: "Zsmall",
	0o173: "colonmonetary",
	0o174: "onefitted",
	0o175: "rupiah",
	0o176: "Tildesmall",
	0o201: "asuperior",
	0o202: "centsuperior",
	0o207: "Aacutesmall",
	0o210: "Agravesmall",
	0o211: "Acircumflexsmall",
	0o212: "Adieresissmall",
	0o213: "Atildesmall",
	0o214: "Aringsmall",
	0o215: "Ccedillasmall",
	0o216: "Eacutesmall",
	0o217: "Egravesmall",
	0o220: "Ecircumflexsmall",
	0o221: "Edieresissmall",
	0o222: "Iacutesmall",
	0o223: "Igravesmall",
	0o224: "Icircumflexsmall",
	0o225: "Idieresissmall",
	0o226: "Ntildesmall",
	0o227: "Oacutesmall",
	0o230: "Ogravesmall",
	0o231: "Ocircumflexsmall",
	0o232: "Odieresissmall",
	0o233: "Otildesmall",
	0o234: "Uacutesmall",
	0o235: "Ugravesmall",
	0o236: "Ucircumflexsmall",
	0o237: "Udieresissmall",
	0o241: "eightsuperior",
	0o242: "fourinferior",
	0o243: "threeinferior",
	0o244: "sixinferior",
	0o245: "eightinferior",
	0o246: "seveninferior",
	0o247: "Scaronsmall",
	0o251: "centinferior",
	0o252: "twoinferior",
	0o254: "Dieresissmall",
	0o256: "Caronsmall",
	0o257: "osuperior",
	0o260: "fiveinferior",
	0o262: "commainferior",
	0o263: "periodinferior",
	0o264: "Yacutesmall",
	0o266: "dollarinferior",
	0o271: "Thornsmall",
	0o273: "nineinferior",
	0o274: "zeroinferior",
	0o275: "Zcaronsmall",
	0o276: "AEsmall",
	0o277: "Oslashsmall",
	0o300: "questiondownsmall",
	0o301: "oneinferior",
	0o302: "Lslashsmall",
	0o311: "Cedillasmall",
	0o317: "OEsmall",
	0o320: "figuredash",
	0o321: "hyphensuperior",
	0o326: "exclamdownsmall",
	0o330: "Ydieresissmall",
	0o332: "onesuperior",
	0o333: "twosuperior",
	0o334: "threesuperior",
	0o335: "foursuperior",
	0o336: "fivesuperior",
	0o337: "sixsuperior",
	0o340: "sevensuperior",
	0o341: "ninesuperior",
	0o342: "zerosuperior",
	0o344: "esuperior",
	0o345: "rsuperior",
	0o346: "tsuperior",
	0o351: "isuperior",
	0o352: "ssuperior",
	0o353: "dsuperior",
	0o361: "lsuperior",
	0o362: "Ogoneksmall",
	0o363: "Brevesmall",
	0o364: "Macronsmall",
	0o365: "bsuperior",
	0o366: "nsuperior",
	0o367: "msuperior",
	0o370: "commasuperior",
	0o371: "periodsuperior",
	0o372: "Dotaccentsmall",
	0o373: "Ringsmall",
}

// pdfStandardNames 保存PDF标准StandardEncoding的字形名称
var pdfStandardNames = [256]string{
	".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	"space", "exclam", "quotedbl", "numbersign", "dollar", "percent", "ampersand", "quoteright", "parenleft", "parenright", "asterisk", "plus", "comma", "hyphen", "period", "slash",
	"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "colon", "semicolon", "less", "equal", "greater", "question",
	"at", "A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N", "O",
	"P", "Q", "R", "S", "T", "U", "V", "W", "X", "Y", "Z", "bracketleft", "backslash", "bracketright", "asciicircum", "underscore",
	"quoteleft", "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o",
	"p", "q", "r", "s", "t", "u", "v", "w", "x", "y", "z", "braceleft", "bar", "braceright", "asciitilde", ".notdef",
	".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	".notdef", "exclamdown", "cent", "sterling", "fraction", "yen", "florin", "section", "currency", "quotesingle", "quotedblleft", "guillemotleft", "guilsinglleft", "guilsinglright", "fi", "fl",
	".notdef", "endash", "dagger", "daggerdbl", "periodcentered", ".notdef", "paragraph", "bullet", "quotesinglbase", "quotedblbase", "quotedblright", "guillemotright", "ellipsis", "perthousand", ".notdef", "questiondown",
	".notdef", "grave", "acute", "circumflex", "tilde", "macron", "breve", "dotaccent", "dieresis", ".notdef", "ring", "cedilla", ".notdef", "hungarumlaut", "ogonek", "caron",
	"emdash", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef", ".notdef",
	".notdef", "AE", ".notdef", "ordfeminine", ".notdef", ".notdef", ".notdef", ".notdef", "Lslash", "Oslash", "OE", "ordmasculine", ".notdef", ".notdef", ".notdef", ".notdef",
	".notdef", "ae", ".notdef", ".notdef", ".notdef", "dotlessi", ".notdef", ".notdef", "lslash", "oslash", "oe", "germandbls", ".notdef", ".notdef", ".notdef", ".notdef",
}

// singleByteCodeStrings 静态缓存全部256个单字节字符码字符串，消除非复合字体编码时的重复堆分配
var singleByteCodeStrings = func() [256]string {
	var table [256]string
	for i := range 256 {
		table[i] = string([]byte{byte(i)})
	}
	return table
}()

// fontEncodeCache 保存按需懒构建的反向Unicode索引与已验证字符编码缓存，支持跨Fork并发读取
type fontEncodeCache struct {
	mu                  sync.RWMutex
	reverseReady        bool
	unicodeSingle       map[rune][]string
	unicodeMulti        map[string][]string
	unicodeMultiByFirst map[rune][]string
	cidRev              *unicodeCIDReverse
	single              map[rune]fontEncodedGlyph
	miss                map[rune]struct{}
	simpleBuilt         bool
}

// fontEncodedGlyph 保存源字体字符码及对应字形，不改变字体资源
type fontEncodedGlyph struct {
	code  string
	glyph Glyph
}

// fontEncodingNode 按Unicode字符索引源字体的多字符映射
type fontEncodingNode struct {
	children map[rune]*fontEncodingNode
	entry    *fontEncodedGlyph
}

// type1EncodingScanner 按词项读取Type1字体明文段
type type1EncodingScanner struct {
	ctx  context.Context
	data []byte
	pos  int
}

// GlyphWidth 指定内嵌字形及其字体程序字宽，单位为千分之一字号
// Width不含字距、字偶调整或整形偏移，不以整形后的推进量代替
type GlyphWidth struct {
	ID    uint16
	Width float64
}

// encodeFontSequence 选择可完整覆盖原文的编码，不在连字匹配失败时丢弃字符
// 入参: ctx 取消上下文, text 原文, lookup 单字符编码, sequences 多字符编码
// 返回: []*fontEncodedGlyph 只读编码与字形, error 缺字或取消错误
func encodeFontSequence(ctx context.Context, text string, lookup map[rune]fontEncodedGlyph, sequences map[string]fontEncodedGlyph) ([]*fontEncodedGlyph, error) {
	singles := make(map[rune]*fontEncodedGlyph, len(lookup))
	for ch, entry := range lookup {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		singles[ch] = &entry
	}
	root := fontEncodingNode{}
	for value, entry := range sequences {
		node := &root
		for _, ch := range value {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if node.children == nil {
				node.children = make(map[rune]*fontEncodingNode)
			}
			if node.children[ch] == nil {
				node.children[ch] = &fontEncodingNode{}
			}
			node = node.children[ch]
		}
		node.entry = &entry
	}
	runes := []rune(text)
	next := make([]int, len(runes))
	entries := make([]*fontEncodedGlyph, len(runes))
	for i := len(runes) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i+1 == len(runes) || next[i+1] != 0 {
			if entry, ok := singles[runes[i]]; ok {
				entries[i], next[i] = entry, i+1
				continue
			}
		}
		node := &root
		for j := i; j < len(runes); j++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			node = node.children[runes[j]]
			if node == nil {
				break
			}
			if node.entry != nil && (j+1 == len(runes) || next[j+1] != 0) {
				entries[i], next[i] = node.entry, j+1
			}
		}
	}
	result := entries[:0]
	for i := 0; i < len(runes); i = next[i] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if next[i] == 0 {
			return nil, &UnsupportedError{Feature: fmt.Sprintf("font cannot encode text at U+%04X", runes[i])}
		}
		result = append(result, entries[i])
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clear(entries[len(result):])
	return result, nil
}

// ignorableEncodingGlyphError 判断单候选字符码的解码错误是否仅表示该槽位无可用字形
// 入参: err 解码错误
// 返回: bool 是否可跳过该候选码
func ignorableEncodingGlyphError(err error) bool {
	if errors.Is(err, errRecoveredCmapGlyphUnavailable) {
		return true
	}
	var unsupported *UnsupportedError
	return errors.As(err, &unsupported) && (unsupported.Feature == "unmapped simple font character" || unsupported.Feature == "CID without Unicode mapping")
}

// type1BuiltInEncoding 读取嵌入Type1字体明文段中的内建编码表
// 入参: ctx 取消上下文, program PFA或PFB字体数据
// 返回: map[uint32]string 字码与字形名称, error 错误或取消信息
func type1BuiltInEncoding(ctx context.Context, program []byte) (map[uint32]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(program) >= 6 && program[0] == 0x80 && program[1] == 1 {
		length := binary.LittleEndian.Uint32(program[2:6])
		if uint64(length) > uint64(len(program)-6) {
			return nil, fmt.Errorf("truncated PFB header")
		}
		header, rest := program[6:6+length], program[6+length:]
		if len(rest) >= 2 && rest[0] == 0x80 && rest[1] == 1 {
			header = bytes.Clone(header)
			for steps := 0; len(rest) >= 2 && rest[0] == 0x80 && rest[1] == 1; steps++ {
				if steps&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				if len(rest) < 6 {
					return nil, fmt.Errorf("truncated PFB header")
				}
				length = binary.LittleEndian.Uint32(rest[2:6])
				if uint64(length) > uint64(len(rest)-6) {
					return nil, fmt.Errorf("truncated PFB header")
				}
				header = append(header, rest[6:6+length]...)
				rest = rest[6+length:]
			}
		}
		program = header
	}
	scanner := type1EncodingScanner{ctx: ctx, data: program}
	dictDepth := 0
	for steps := 0; ; steps++ {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		token := scanner.next()
		if token == "" {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			break
		}
		if token == "eexec" {
			break
		}
		if token == "<<" {
			dictDepth++
			continue
		}
		if token == ">>" {
			if dictDepth > 0 {
				dictDepth--
			}
			continue
		}
		if token != "/Encoding" {
			continue
		}
		switch scanner.next() {
		case "StandardEncoding":
			names := make(map[uint32]string, 256)
			for code, name := range pdfStandardNames {
				names[uint32(code)] = name
			}
			return names, ctx.Err()
		case "256":
			if scanner.next() != "array" {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return nil, fmt.Errorf("invalid Type1 encoding array")
			}
			names := make(map[uint32]string, 256)
			for code := 0; code < 256; code++ {
				names[uint32(code)] = ".notdef"
			}
			braceDepth := 0
			for entrySteps := 0; ; entrySteps++ {
				if entrySteps&255 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				token := scanner.next()
				if token == "" {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					break
				}
				if token == "eexec" {
					break
				}
				if token == "{" {
					braceDepth++
					continue
				}
				if token == "}" {
					if braceDepth > 0 {
						braceDepth--
					}
					continue
				}
				if braceDepth > 0 {
					continue
				}
				if token == "def" {
					return names, ctx.Err()
				}
				if dictDepth > 0 && (token == ">>" || token[0] == '/') {
					return names, ctx.Err()
				}
				if token != "dup" {
					continue
				}
				code, err := strconv.Atoi(scanner.next())
				if err != nil || code < 0 || code > 255 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					return nil, fmt.Errorf("invalid Type1 encoding code")
				}
				name := scanner.next()
				if len(name) < 2 || name[0] != '/' || scanner.next() != "put" {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					return nil, fmt.Errorf("invalid Type1 encoding entry")
				}
				names[uint32(code)] = name[1:]
			}
			return nil, fmt.Errorf("incomplete Type1 encoding")
		default:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, &UnsupportedError{Feature: "Type1 built-in encoding"}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("Type1 font has no built-in encoding")
}

// type1EncodingSpace 判断PostScript空白字节
// 入参: value 待检查的字节
// 返回: bool 是否为空白字节
func type1EncodingSpace(value byte) bool {
	return value == ' ' || value == '\t' || value == '\r' || value == '\n' || value == '\f' || value == 0
}

// type1EexecSpace 判断Type1规范7.2节允许在eexec后跳过的前导空白字节
// 入参: value 待检查的字节
// 返回: bool 是否为eexec前导空白字节
func type1EexecSpace(value byte) bool {
	return value == ' ' || value == '\t' || value == '\r' || value == '\n'
}

// glyphResourceCMap 生成仅包含所需CID的双字节横排编码，未列出的字符映射到缺省字形
// 入参: ctx 取消上下文, cids 有序CID, info 字符集标识
// 返回: *Stream 编码流, error 取消错误
func glyphResourceCMap(ctx context.Context, cids []uint16, info Dictionary) (*Stream, error) {
	var content strings.Builder
	content.WriteString("/CIDInit /ProcSet findresource begin\n12 dict begin\nbegincmap\n")
	fmt.Fprintf(&content, "/CIDSystemInfo << /Registry <%X> /Ordering <%X> /Supplement %d >> def\n", []byte(info["Registry"].(String)), []byte(info["Ordering"].(String)), info["Supplement"])
	content.WriteString("/CMapName /Glyph-H def\n/CMapType 1 def\n/WMode 0 def\n1 begincodespacerange\n<0000> <FFFF>\nendcodespacerange\n")
	for start := 0; start < len(cids); start += 100 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		part := cids[start:min(start+100, len(cids))]
		fmt.Fprintf(&content, "%d begincidchar\n", len(part))
		for _, cid := range part {
			fmt.Fprintf(&content, "<%04X> %d\n", cid, cid)
		}
		content.WriteString("endcidchar\n")
	}
	content.WriteString("endcmap\nCMapName currentdict /CMap defineresource pop\nend\nend\n")
	return &Stream{Data: []byte(content.String()), Dictionary: Dictionary{"Type": Name("CMap"), "CMapName": Name("Glyph-H"), "CIDSystemInfo": maps.Clone(info), "WMode": Integer(0)}}, nil
}

// Encode 将Unicode文本编码为源字体字符码，不执行整形、换行或字体替换
// 优先使用可完整编码的单字符序列；缺少映射或字形时返回错误，不返回部分结果
// 入参: text Unicode文本
// 返回: []byte 可用于该字体文字显示操作的字符码, error 编码错误
func (f *Font) Encode(text string) ([]byte, error) {
	return f.EncodeContext(context.Background(), text)
}

// EncodeContext 将Unicode文本编码为源字体字符码，编码过程可取消
// 入参: ctx 取消上下文, text Unicode文本
// 返回: []byte 可用于该字体文字显示操作的字符码, error 编码或取消错误
func (f *Font) EncodeContext(ctx context.Context, text string) ([]byte, error) {
	if ctx == nil || f == nil {
		return nil, fmt.Errorf("missing font or encoding context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !utf8.ValidString(text) {
		return nil, fmt.Errorf("invalid UTF-8 font text")
	}
	if text == "" {
		return nil, nil
	}
	ec := f.getEncodeCache()
	ec.mu.RLock()
	if len(ec.single) > 0 {
		allCached := true
		totalBytes := 0
		for _, ch := range text {
			if err := ctx.Err(); err != nil {
				ec.mu.RUnlock()
				return nil, err
			}
			entry, ok := ec.single[ch]
			if !ok {
				allCached = false
				break
			}
			totalBytes += len(entry.code)
		}
		if allCached {
			result := make([]byte, 0, totalBytes)
			for _, ch := range text {
				if err := ctx.Err(); err != nil {
					ec.mu.RUnlock()
					return nil, err
				}
				result = append(result, ec.single[ch].code...)
			}
			ec.mu.RUnlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return result, nil
		}
	}
	ec.mu.RUnlock()
	wanted := make(map[rune]bool)
	for _, ch := range text {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		wanted[ch] = true
	}
	lookup, err := f.characterLookup(ctx, wanted)
	if err != nil {
		return nil, err
	}
	var result []byte
	complete := true
	for _, ch := range text {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, ok := lookup[ch]
		if !ok {
			complete = false
			break
		}
		result = append(result, entry.code...)
	}
	if complete {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return result, nil
	}
	sequences, err := f.sequenceLookup(ctx, text)
	if err != nil {
		return nil, err
	}
	entries, err := encodeFontSequence(ctx, text, lookup, sequences)
	if err != nil {
		return nil, err
	}
	result = nil
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result = append(result, entry.code...)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// getEncodeCache 无锁按需初始化并返回字体关联的编码反向缓存
// 返回: *fontEncodeCache 编码缓存实例
func (f *Font) getEncodeCache() *fontEncodeCache {
	if f.runtime == nil {
		return &fontEncodeCache{}
	}
	if cached := f.runtime.encode.Load(); cached != nil {
		return cached
	}
	created := &fontEncodeCache{}
	if f.runtime.encode.CompareAndSwap(nil, created) {
		return created
	}
	return f.runtime.encode.Load()
}

// ensureReverseIndex 在首次编码查询时懒构建f.Unicode与f.cidUnicode的反向映射索引
// 入参: ctx 取消上下文, ec 字体编码缓存
// 返回: error 取消错误
func (f *Font) ensureReverseIndex(ctx context.Context, ec *fontEncodeCache) error {
	ec.mu.RLock()
	ready := ec.reverseReady
	ec.mu.RUnlock()
	if ready {
		return nil
	}
	uni, err := f.effectiveUnicodeMap(ctx, nil)
	if err != nil {
		return err
	}
	var unicodeSingle map[rune][]string
	var unicodeMulti map[string][]string
	var unicodeMultiByFirst map[rune][]string
	if len(uni) > 0 {
		unicodeSingle = make(map[rune][]string, len(uni))
		step := 0
		for code, value := range uni {
			if step&255 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			step++
			if value == "" {
				continue
			}
			ch, n := utf8.DecodeRuneInString(value)
			if n == len(value) && utf8.ValidString(value) {
				unicodeSingle[ch] = append(unicodeSingle[ch], code)
			} else if n < len(value) && utf8.ValidString(value) {
				if unicodeMulti == nil {
					unicodeMulti = make(map[string][]string)
					unicodeMultiByFirst = make(map[rune][]string)
				}
				if _, exists := unicodeMulti[value]; !exists {
					unicodeMultiByFirst[ch] = append(unicodeMultiByFirst[ch], value)
				}
				unicodeMulti[value] = append(unicodeMulti[value], code)
			}
		}
		for ch, list := range unicodeSingle {
			if len(list) > 1 {
				slices.Sort(list)
				unicodeSingle[ch] = slices.Compact(list)
			}
		}
		for seq, list := range unicodeMulti {
			if len(list) > 1 {
				slices.Sort(list)
				unicodeMulti[seq] = slices.Compact(list)
			}
		}
	}
	var cidRev *unicodeCIDReverse
	if f.composite && f.cidUnicodeCompact != nil && f.cidUnicodeCompact.len() > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.cidUnicodeName != "" {
			cidRev = loadUnicodeCIDReverseCompact(f.cidUnicodeName, f.cidUnicodeCompact)
		} else {
			cidRev = buildUnicodeCIDReverseCompact(f.cidUnicodeCompact)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ec.mu.Lock()
	if !ec.reverseReady {
		ec.unicodeSingle = unicodeSingle
		ec.unicodeMulti = unicodeMulti
		ec.unicodeMultiByFirst = unicodeMultiByFirst
		ec.cidRev = cidRev
		ec.reverseReady = true
	}
	ec.mu.Unlock()
	return nil
}

// characterCodesIndexed 使用懒构建反向索引为目标字符集合收集有序候选字符码
// 入参: ctx 取消上下文, ec 已就绪的反向缓存, wanted 所需字符集
// 返回: []string 候选字符码, int 显式Unicode映射前缀长度, error 取消错误
func (f *Font) characterCodesIndexed(ctx context.Context, ec *fontEncodeCache, uni UnicodeMap, wanted map[rune]bool) ([]string, int, error) {
	var codes []string
	if ec.unicodeSingle != nil {
		for ch := range wanted {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			codes = append(codes, ec.unicodeSingle[ch]...)
		}
		if len(codes) > 1 {
			slices.Sort(codes)
			codes = slices.Compact(codes)
		}
	}
	explicitCount := len(codes)
	if !f.composite {
		codes = append(codes, singleByteCodeStrings[:]...)
	} else if ec.cidRev != nil {
		var extra []string
		var cids []uint16
		for ch := range wanted {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			for _, cid := range ec.cidRev.single[ch] {
				if len(f.Program) == 0 || f.hasCIDGlyph(uint32(cid)) {
					cids = append(cids, cid)
				}
			}
		}
		if len(cids) > 1 {
			slices.Sort(cids)
			cids = slices.Compact(cids)
		}
		if len(cids) > 0 {
			if f.cidMap != nil {
				var err error
				extra, err = f.cidMap.characterCodes(ctx, cids, uni)
				if err != nil {
					return nil, 0, err
				}
			} else {
				extra = make([]string, len(cids))
				for i, cid := range cids {
					extra[i] = string([]byte{byte(cid >> 8), byte(cid)})
				}
			}
		}
		if len(extra) > 1 {
			slices.Sort(extra)
			extra = slices.Compact(extra)
		}
		codes = append(codes, extra...)
	}
	if f.composite && f.cidMap != nil && isPredefinedUnicodeCMap(f.encoding) {
		var predefined []string
		for ch := range wanted {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			code, ok := predefinedUnicodeCode(f.encoding, ch)
			if !ok {
				continue
			}
			if _, overridden := uni[code]; overridden {
				continue
			}
			cid, mapped, err := f.cidMap.mappedCID(ctx, []byte(code))
			if err != nil {
				return nil, 0, err
			}
			if !mapped || len(f.Program) != 0 && !f.hasCIDGlyph(uint32(cid)) {
				continue
			}
			predefined = append(predefined, code)
		}
		if len(predefined) > 1 {
			slices.Sort(predefined)
		}
		codes = append(codes, predefined...)
	}
	return codes, explicitCount, ctx.Err()
}

// encodingCodes 收集符合条件的字符码，复合字体沿标准字符集反查CID
// 入参: ctx 取消上下文, accept Unicode映射筛选, simple 是否包含简单字体字符码
// 返回: []string 候选字符码, error 取消错误
func (f *Font) encodingCodes(ctx context.Context, accept func(string) bool, simple bool) ([]string, error) {
	uni, err := f.effectiveUnicodeMap(ctx, nil)
	if err != nil {
		return nil, err
	}
	var codes []string
	for code, value := range uni {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if accept(value) {
			codes = append(codes, code)
		}
	}
	slices.Sort(codes)
	codes = slices.Compact(codes)
	var extra []string
	if simple {
		for i := 0; i < 256; i++ {
			extra = append(extra, string([]byte{byte(i)}))
		}
	}
	if f.composite {
		var cids []uint16
		var walkErr error
		if f.cidUnicodeCompact != nil {
			step := 0
			f.cidUnicodeCompact.forEach(func(cid uint16, value string) bool {
				if step&255 == 0 {
					if err := ctx.Err(); err != nil {
						walkErr = err
						return false
					}
				}
				step++
				if accept(value) && (len(f.Program) == 0 || f.hasCIDGlyph(uint32(cid))) {
					cids = append(cids, cid)
				}
				return true
			})
		}
		if walkErr != nil {
			return nil, walkErr
		}
		slices.Sort(cids)
		if f.cidMap != nil {
			var err error
			extra, err = f.cidMap.characterCodes(ctx, cids, uni)
			if err != nil {
				return nil, err
			}
		} else {
			for _, cid := range cids {
				extra = append(extra, string([]byte{byte(cid >> 8), byte(cid)}))
			}
		}
	}
	slices.Sort(extra)
	codes = append(codes, slices.Compact(extra)...)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return codes, nil
}

// characterLookup 查找单字符的原始编码，保留字体字宽和书写方向度量并按需缓存验证结果
// 入参: ctx 取消上下文, wanted 所需字符
// 返回: map[rune]fontEncodedGlyph 编码与字形, error 解码或取消错误
func (f *Font) characterLookup(ctx context.Context, wanted map[rune]bool) (map[rune]fontEncodedGlyph, error) {
	ec := f.getEncodeCache()
	lookup := make(map[rune]fontEncodedGlyph, len(wanted))
	var missing map[rune]bool
	ec.mu.RLock()
	for ch := range wanted {
		if entry, ok := ec.single[ch]; ok {
			lookup[ch] = entry
			continue
		}
		if ec.simpleBuilt && !f.composite {
			continue
		}
		if _, missed := ec.miss[ch]; missed {
			continue
		}
		if missing == nil {
			missing = make(map[rune]bool, len(wanted)-len(lookup))
		}
		missing[ch] = true
	}
	ec.mu.RUnlock()
	if len(missing) == 0 {
		return lookup, ctx.Err()
	}
	uni, err := f.effectiveUnicodeMap(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := f.ensureReverseIndex(ctx, ec); err != nil {
		return nil, err
	}
	codes, explicitCount, err := f.characterCodesIndexed(ctx, ec, uni, missing)
	if err != nil {
		return nil, err
	}
	foundForCache := make(map[rune]fontEncodedGlyph, len(missing))
	resolvedMissing := 0
	brokeEarly := false
	for idx, code := range codes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.isUnassignedWinAnsiFallback(code, uni) {
			continue
		}
		glyph, ok, err := f.encodingGlyph(ctx, code)
		if err != nil {
			if ignorableEncodingGlyphError(err) {
				continue
			}
			return nil, err
		}
		if !ok || utf8.RuneCountInString(glyph.Text) != 1 {
			continue
		}
		ch, _ := utf8.DecodeRuneInString(glyph.Text)
		entry := fontEncodedGlyph{code: code, glyph: glyph}
		nbspSpace := glyph.Name == "space" || glyph.Name == "" && f.Subtype == "TrueType" && (f.differences[0xa0] == "" || f.differences[0xa0] == "space")
		if !f.composite && f.encoding == "WinAnsiEncoding" && code == "\xa0" && nbspSpace && glyph.Text == " " && uni[code] == "" {
			if missing['\u00a0'] {
				if _, ok := lookup['\u00a0']; !ok {
					lookup['\u00a0'] = entry
					resolvedMissing++
				}
				if _, ok := foundForCache['\u00a0']; !ok {
					foundForCache['\u00a0'] = entry
				}
			} else if len(ec.unicodeSingle['\u00a0']) == 0 {
				if _, ok := foundForCache['\u00a0']; !ok {
					foundForCache['\u00a0'] = entry
				}
			}
		}
		if missing[ch] {
			if _, ok := lookup[ch]; !ok {
				lookup[ch] = entry
				resolvedMissing++
			}
			if _, ok := foundForCache[ch]; !ok {
				foundForCache[ch] = entry
			}
		} else if !f.composite && idx >= explicitCount && len(ec.unicodeSingle[ch]) == 0 {
			if _, ok := foundForCache[ch]; !ok {
				foundForCache[ch] = entry
			}
		}
		if resolvedMissing == len(missing) {
			brokeEarly = true
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ec.mu.Lock()
	if len(foundForCache) > 0 {
		if ec.single == nil {
			ec.single = make(map[rune]fontEncodedGlyph, len(foundForCache))
		}
		for ch, entry := range foundForCache {
			if _, exists := ec.single[ch]; !exists {
				ec.single[ch] = entry
			}
		}
	}
	if !brokeEarly {
		if ec.miss == nil {
			ec.miss = make(map[rune]struct{})
		}
		for ch := range missing {
			if _, ok := lookup[ch]; !ok {
				ec.miss[ch] = struct{}{}
			}
		}
		if !f.composite && len(ec.unicodeSingle) == 0 {
			ec.simpleBuilt = true
		}
	}
	ec.mu.Unlock()
	return lookup, nil
}

// sequenceLookup 收集原文可能使用的多字符编码，借助反向索引避免全表扫描
// 入参: ctx 取消上下文, text Unicode原文
// 返回: map[string]fontEncodedGlyph 多字符编码, error 解码或取消错误
func (f *Font) sequenceLookup(ctx context.Context, text string) (map[string]fontEncodedGlyph, error) {
	wanted := make(map[rune]bool)
	for _, ch := range text {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		wanted[ch] = true
	}
	accept := func(value string) bool {
		ch, n := utf8.DecodeRuneInString(value)
		return len(value) <= len(text) && n < len(value) && wanted[ch] && utf8.ValidString(value)
	}
	ec := f.getEncodeCache()
	uni, err := f.effectiveUnicodeMap(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := f.ensureReverseIndex(ctx, ec); err != nil {
		return nil, err
	}
	var codes []string
	if ec.unicodeMultiByFirst != nil {
		for ch := range wanted {
			for _, seq := range ec.unicodeMultiByFirst[ch] {
				if len(seq) <= len(text) {
					codes = append(codes, ec.unicodeMulti[seq]...)
				}
			}
		}
		if len(codes) > 1 {
			slices.Sort(codes)
			codes = slices.Compact(codes)
		}
	}
	var extra []string
	if !f.composite {
		extra = make([]string, 256)
		for i := range 256 {
			extra[i] = string([]byte{byte(i)})
		}
	} else if ec.cidRev != nil && len(ec.cidRev.multi) > 0 {
		var cids []uint16
		for seq, list := range ec.cidRev.multi {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !accept(seq) {
				continue
			}
			for _, cid := range list {
				if len(f.Program) == 0 || f.hasCIDGlyph(uint32(cid)) {
					cids = append(cids, cid)
				}
			}
		}
		if len(cids) > 1 {
			slices.Sort(cids)
			cids = slices.Compact(cids)
		}
		if len(cids) > 0 {
			if f.cidMap != nil {
				var err error
				extra, err = f.cidMap.characterCodes(ctx, cids, uni)
				if err != nil {
					return nil, err
				}
			} else {
				extra = make([]string, len(cids))
				for i, cid := range cids {
					extra[i] = string([]byte{byte(cid >> 8), byte(cid)})
				}
			}
		}
	}
	if len(extra) > 1 {
		slices.Sort(extra)
		extra = slices.Compact(extra)
	}
	codes = append(codes, extra...)
	lookup := make(map[string]fontEncodedGlyph)
	for _, code := range codes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.isUnassignedWinAnsiFallback(code, uni) {
			continue
		}
		glyph, ok, err := f.encodingGlyph(ctx, code)
		if err != nil {
			if ignorableEncodingGlyphError(err) {
				continue
			}
			return nil, err
		}
		if !ok || !accept(glyph.Text) {
			continue
		}
		if _, ok := lookup[glyph.Text]; !ok {
			lookup[glyph.Text] = fontEncodedGlyph{code: code, glyph: glyph}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return lookup, nil
}

// isUnassignedWinAnsiFallback 判断单字节字符码是否为未显式声明的WinAnsi未分配回退槽位
// 入参: code 候选字符码, uni 有效Unicode映射
// 返回: bool 是否应在编码路径中跳过
func (f *Font) isUnassignedWinAnsiFallback(code string, uni UnicodeMap) bool {
	if f.composite || f.simpleCmap != nil && f.symbolic || f.encoding != "WinAnsiEncoding" || len(code) != 1 {
		return false
	}
	b := code[0]
	if b != 0x7f && b != 0x81 && b != 0x8d && b != 0x8f && b != 0x90 && b != 0x9d {
		return false
	}
	if _, overridden := f.differences[uint32(b)]; overridden {
		return false
	}
	_, overridden := uni[code]
	return !overridden
}

// encodingGlyph 验证候选字符码对应单个已定义字形，不使用缺省字形代替原文
// 入参: ctx 取消上下文, code 字符码
// 返回: Glyph 原字形, bool 是否可用于编码, error 解码错误
func (f *Font) encodingGlyph(ctx context.Context, code string) (Glyph, bool, error) {
	if f.cidMap == nil && (f.composite && len(code) != 2 || !f.composite && len(code) != 1) {
		return Glyph{}, false, nil
	}
	if f.cidMap != nil {
		if cid, mapped, err := f.cidMap.mappedCID(ctx, []byte(code)); err != nil || !mapped || len(f.Program) != 0 && !f.hasCIDGlyph(uint32(cid)) {
			return Glyph{}, false, err
		}
	}
	glyphs, err := f.DecodeContext(ctx, []byte(code))
	if err != nil {
		return Glyph{}, false, err
	}
	if len(glyphs) != 1 || glyphs[0].HasID && glyphs[0].ID == 0 || glyphs[0].Name == ".notdef" {
		return Glyph{}, false, nil
	}
	if !glyphs[0].HasID && f.Subtype == Name("TrueType") {
		var core *coreFontMetrics
		if f.coreName != "" {
			var err error
			core, err = loadCoreFontMetrics(f.coreName)
			if err != nil {
				return Glyph{}, false, err
			}
		}
		name := f.simpleGlyphName(glyphs[0].Code, core)
		if name == ".notdef" {
			return Glyph{}, false, nil
		}
		if core != nil && name != "" {
			if _, exists := core.widths[name]; !exists {
				return Glyph{}, false, nil
			}
		}
	}
	if f.programMetrics != nil && f.programMetrics.type1 {
		type1Metrics, _, err := f.programMetrics.load(ctx)
		if err != nil {
			return Glyph{}, false, err
		}
		if _, exists := type1Metrics.glyphs[glyphs[0].Name]; !exists {
			return Glyph{}, false, nil
		}
	}
	if f.Subtype == Name("Type3") {
		state := f.type3ProcState[Name(glyphs[0].Name)]
		if state == 2 {
			return Glyph{}, false, nil
		}
		if state == 0 {
			_, hasW := f.simpleWidth(glyphs[0].Code)
			if (glyphs[0].Name != "space" && glyphs[0].Name != "nonbreakingspace") || (!hasW && !f.defaultWidthDeclared) {
				return Glyph{}, false, nil
			}
		}
	}
	return glyphs[0], true, nil
}

// EncodeGlyphs 将内嵌字体的字形编号转换为源字体字符码，不修改字体资源
// 字形须由源编码直接访问，不使用缺省字形；原文语义和字形定位由调用方保留
// 入参: glyphs 字形编号序列
// 返回: []byte 文字显示操作的字符码, error 缺少编码或字形错误
func (f *Font) EncodeGlyphs(glyphs []uint16) ([]byte, error) {
	return f.EncodeGlyphsContext(context.Background(), glyphs)
}

// EncodeGlyphsContext 按源字体编码字形序列，失败或取消时不返回部分结果
// 入参: ctx 取消上下文, glyphs 字形编号序列
// 返回: []byte 文字显示操作的字符码, error 编码或取消错误
func (f *Font) EncodeGlyphsContext(ctx context.Context, glyphs []uint16) ([]byte, error) {
	if f == nil || ctx == nil {
		return nil, fmt.Errorf("missing font or encoding context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(glyphs) == 0 {
		return nil, nil
	}
	if len(f.Program) == 0 {
		return nil, &UnsupportedError{Feature: "glyph encoding without embedded font"}
	}
	wanted := make(map[uint16]int)
	for _, glyph := range glyphs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if glyph == 0 {
			return nil, fmt.Errorf("cannot encode undefined font glyph")
		}
		wanted[glyph]++
	}
	lookup, err := f.glyphLookup(ctx, wanted)
	if err != nil {
		return nil, err
	}
	size := 0
	for glyph, count := range wanted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, ok := lookup[glyph]
		if !ok {
			return nil, &UnsupportedError{Feature: fmt.Sprintf("source font encoding for glyph %d", glyph)}
		}
		if count > (math.MaxInt-size)/len(entry.code) {
			return nil, fmt.Errorf("font encoding exceeds byte range")
		}
		size += count * len(entry.code)
	}
	result := make([]byte, 0, size)
	for _, glyph := range glyphs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result = append(result, lookup[glyph].code...)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// glyphLookup 反查字形可用的源字符码及度量，优先选择较短且字节序较小的编码
// 入参: ctx 取消上下文, wanted 字形计数
// 返回: map[uint16]fontEncodedGlyph 编码与字形, error 取消错误
func (f *Font) glyphLookup(ctx context.Context, wanted map[uint16]int) (map[uint16]fontEncodedGlyph, error) {
	var codes []string
	if f.programMetrics != nil && f.programMetrics.type1 {
		return nil, ctx.Err()
	}
	if f.composite {
		cids, err := f.glyphCIDs(ctx, wanted)
		if err != nil {
			return nil, err
		}
		if f.cidMap != nil {
			codes, err = f.cidMap.characterCodes(ctx, cids, nil)
			if err != nil {
				return nil, err
			}
		} else {
			for _, cid := range cids {
				codes = append(codes, string([]byte{byte(cid >> 8), byte(cid)}))
			}
		}
	} else {
		for code := 0; code < 256; code++ {
			codes = append(codes, string([]byte{byte(code)}))
		}
	}
	lookup := make(map[uint16]fontEncodedGlyph, len(wanted))
	uni, err := f.effectiveUnicodeMap(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, code := range codes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.isUnassignedWinAnsiFallback(code, uni) {
			continue
		}
		glyph, ok, err := f.encodingGlyph(ctx, code)
		if err != nil {
			if ignorableEncodingGlyphError(err) {
				continue
			}
			return nil, err
		}
		if !ok || !glyph.HasID || wanted[glyph.ID] == 0 {
			continue
		}
		previous, exists := lookup[glyph.ID]
		if !exists || len(code) < len(previous.code) || len(code) == len(previous.code) && code < previous.code {
			lookup[glyph.ID] = fontEncodedGlyph{code: code, glyph: glyph}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return lookup, nil
}

// glyphCIDs 收集可直接访问所需字形的CID，不将未定义字符映射作为候选
// 入参: ctx 取消上下文, wanted 字形计数
// 返回: []uint16 升序CID, error 取消错误
func (f *Font) glyphCIDs(ctx context.Context, wanted map[uint16]int) ([]uint16, error) {
	var cids []uint16
	switch {
	case f.cffGlyphs != nil:
		for cid, glyph := range f.cffGlyphs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if cid != 0 && cid <= 65535 && wanted[glyph] != 0 {
				cids = append(cids, uint16(cid))
			}
		}
	case f.glyphMap != nil:
		for cid := 1; cid < min(65536, len(f.glyphMap)/2); cid++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if wanted[binary.BigEndian.Uint16(f.glyphMap[cid*2:])] != 0 && f.hasCIDGlyph(uint32(cid)) {
				cids = append(cids, uint16(cid))
			}
		}
	default:
		for glyph := range wanted {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if glyph != 0 && f.hasCIDGlyph(uint32(glyph)) {
				cids = append(cids, glyph)
			}
		}
	}
	slices.Sort(cids)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return cids, nil
}

// GlyphFont 复用内嵌程序建立横排复合字体，使指定字形不受源字符编码限制
// 返回字体仅编码指定字形，Dictionary可作为同一阅读器中的字体资源，原文语义和定位由调用方保留
// 不修改源字典、字符映射或字体程序；调用方提供的字宽须与字体程序一致
// 入参: glyphs 所需字形与字宽
// 返回: *Font 新字体, error 字体或度量错误
func (f *Font) GlyphFont(glyphs []GlyphWidth) (*Font, error) {
	return f.GlyphFontContext(context.Background(), glyphs)
}

// GlyphFontContext 构造可直接编码指定字形的字体，失败或取消时不返回部分资源
// 入参: ctx 取消上下文, glyphs 所需字形与字宽
// 返回: *Font 新字体, error 字体、度量或取消错误
func (f *Font) GlyphFontContext(ctx context.Context, glyphs []GlyphWidth) (*Font, error) {
	if f == nil || ctx == nil || f.reader == nil {
		return nil, fmt.Errorf("missing font reader or glyph resource context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.reader.isClosed() {
		return nil, os.ErrClosed
	}
	if len(f.Program) == 0 || len(glyphs) == 0 {
		return nil, fmt.Errorf("missing embedded program or glyph widths")
	}
	ids, info, subtype, err := f.glyphResourceMapping(ctx)
	if err != nil {
		return nil, err
	}
	widths := make(map[uint16]float64, len(glyphs))
	for _, glyph := range glyphs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if glyph.ID == 0 || int(glyph.ID) >= len(ids) || math.IsNaN(glyph.Width) || math.IsInf(glyph.Width, 0) {
			return nil, fmt.Errorf("invalid glyph resource index or width")
		}
		cid := ids[glyph.ID]
		if previous, ok := widths[cid]; ok && previous != glyph.Width {
			return nil, fmt.Errorf("inconsistent glyph resource width")
		}
		widths[cid] = glyph.Width
	}
	cids := make([]uint16, 0, len(widths))
	for cid := range widths {
		cids = append(cids, cid)
	}
	slices.Sort(cids)
	var w Array
	for start := 0; start < len(cids); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start + 1
		for end < len(cids) && uint32(cids[end-1])+1 == uint32(cids[end]) {
			end++
		}
		values := make(Array, end-start)
		for i, cid := range cids[start:end] {
			values[i] = Real(widths[cid])
		}
		w = append(w, Integer(cids[start]), values)
		start = end
	}
	var forkOpts ForkOptions
	if f.hasWarning {
		if f.reader.cache != nil && f.reader.cache.shared.Load() {
			forkOpts.Warning = func(Diagnostic) {}
		} else {
			forkOpts.Warning = f.reader.warning
		}
	}
	reader := f.reader.Fork(forkOpts)
	source := f.Dictionary
	if f.composite {
		value, err := reader.Resolve(source["DescendantFonts"])
		if err != nil {
			return nil, err
		}
		children, ok := value.(Array)
		if !ok || len(children) != 1 {
			return nil, fmt.Errorf("invalid source descendant font")
		}
		value, err = reader.Resolve(children[0])
		if err != nil {
			return nil, err
		}
		source, ok = value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid source descendant font")
		}
	}
	value, err := reader.Resolve(source["BaseFont"])
	if err != nil {
		return nil, err
	}
	baseName, ok := value.(Name)
	if !ok || baseName == "" {
		return nil, fmt.Errorf("missing source base font name")
	}
	value, err = reader.Resolve(source["FontDescriptor"])
	if err != nil {
		return nil, err
	}
	descriptor, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("missing source font descriptor")
	}
	descriptor = maps.Clone(descriptor)
	for _, key := range []Name{"FontFile", "FontFile2", "FontFile3", "CIDSet", "CharSet"} {
		delete(descriptor, key)
	}
	program := &Stream{Data: f.Program, Dictionary: Dictionary{}, reader: reader, cache: reader.cache, hasWarning: f.hasWarning}
	if subtype == "CIDFontType2" && f.ProgramType != "OpenType" {
		program.Dictionary["Length1"] = Integer(len(f.Program))
		descriptor["FontFile2"] = program
	} else {
		kind := Name("CIDFontType0C")
		if f.ProgramType == "OpenType" {
			kind = "OpenType"
		}
		program.Dictionary["Subtype"] = kind
		descriptor["FontFile3"] = program
	}
	child := Dictionary{"Type": Name("Font"), "Subtype": subtype, "BaseFont": baseName, "CIDSystemInfo": info, "FontDescriptor": descriptor, "W": w}
	if subtype == "CIDFontType2" {
		child["CIDToGIDMap"] = Name("Identity")
	}
	encoding, err := glyphResourceCMap(ctx, cids, info)
	if err != nil {
		return nil, err
	}
	name := string(baseName)
	if subtype == "CIDFontType0" {
		name += "-Glyph-H"
	}
	resource := Dictionary{"Type": Name("Font"), "Subtype": Name("Type0"), "BaseFont": Name(name), "Encoding": encoding, "DescendantFonts": Array{child}}
	return reader.ReadFontContext(ctx, resource)
}

// glyphResourceMapping 按字体程序建立GID到CID映射，不沿用原PDF字符编码
// 入参: ctx 取消上下文
// 返回: []uint16 字形对应CID, Dictionary 字符集标识, Name 后代字体类型, error 字体程序或取消错误
func (f *Font) glyphResourceMapping(ctx context.Context) ([]uint16, Dictionary, Name, error) {
	info := Dictionary{"Registry": String("Adobe"), "Ordering": String("Identity"), "Supplement": Integer(0)}
	var cff []byte
	switch f.ProgramType {
	case "Type1C", "CIDFontType0C":
		cff = f.Program
	case "OpenType":
		var err error
		cff, err = fontTableContext(ctx, f.Program, "CFF ")
		if err != nil {
			return nil, nil, "", err
		}
	case "FontFile2":
	default:
		return nil, nil, "", &UnsupportedError{Feature: "glyph resource font program " + string(f.ProgramType)}
	}
	if len(cff) == 0 {
		if f.glyphCount == 0 {
			return nil, nil, "", fmt.Errorf("invalid glyph resource TrueType count")
		}
		ids := make([]uint16, int(f.glyphCount))
		for i := range ids {
			if err := ctx.Err(); err != nil {
				return nil, nil, "", err
			}
			ids[i] = uint16(i)
		}
		return ids, info, "CIDFontType2", nil
	}
	dict, stringsIndex, chars, err := cffFontData(ctx, cff)
	if err != nil {
		return nil, nil, "", err
	}
	ids := make([]uint16, len(chars))
	if ros, cid := dict[1230]; cid {
		if len(ros) != 3 || ros[2] < 0 || ros[2] > math.MaxInt32 || math.Trunc(ros[2]) != ros[2] {
			return nil, nil, "", fmt.Errorf("invalid glyph resource CFF character collection")
		}
		for i, key := range []Name{"Registry", "Ordering"} {
			sid := ros[i]
			if sid < 0 || sid >= float64(len(cffStandardNames)+len(stringsIndex)) || math.Trunc(sid) != sid {
				return nil, nil, "", fmt.Errorf("invalid glyph resource CFF string")
			}
			if int(sid) < len(cffStandardNames) {
				info[key] = String(cffStandardNames[int(sid)])
			} else {
				info[key] = String(stringsIndex[int(sid)-len(cffStandardNames)])
			}
		}
		info["Supplement"] = Integer(ros[2])
		ids, err = cffCharset(ctx, cff, dict, len(chars))
		if err != nil {
			return nil, nil, "", err
		}
	} else {
		for operator := 1231; operator <= 1238; operator++ {
			if _, exists := dict[operator]; exists {
				return nil, nil, "", fmt.Errorf("missing glyph resource CFF character collection")
			}
		}
		for i := range ids {
			ids[i] = uint16(i)
		}
	}
	seen := make(map[uint16]bool, len(ids))
	for i, cid := range ids {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", err
		}
		if seen[cid] || i == 0 && cid != 0 {
			return nil, nil, "", fmt.Errorf("invalid glyph resource CFF charset")
		}
		seen[cid] = true
	}
	return ids, info, "CIDFontType0", nil
}

// GlyphMap 汇总Unicode单字符到内嵌字体字形编号的映射，不拆分多字符映射
// 无法确定字形编号的字符不纳入结果，返回的映射可由调用方独立修改
// 返回: map[rune]uint16 字符与字形编号, error 映射错误
func (f *Font) GlyphMap() (map[rune]uint16, error) {
	return f.GlyphMapContext(context.Background())
}

// GlyphMapContext 按取消上下文汇总单字符字形映射，显式ToUnicode优先
// 入参: ctx 取消上下文
// 返回: map[rune]uint16 独立字形映射, error 映射或取消错误
func (f *Font) GlyphMapContext(ctx context.Context) (map[rune]uint16, error) {
	if f == nil || ctx == nil {
		return nil, fmt.Errorf("missing font or mapping context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(f.Program) == 0 || f.programMetrics != nil && f.programMetrics.type1 {
		return make(map[rune]uint16), nil
	}
	codes, err := f.encodingCodes(ctx, func(value string) bool {
		return utf8.ValidString(value) && utf8.RuneCountInString(value) == 1
	}, !f.composite)
	if err != nil {
		return nil, err
	}
	mapping := make(map[rune]uint16)
	for _, code := range codes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		glyph, ok, err := f.encodingGlyph(ctx, code)
		if errors.Is(err, errRecoveredCmapGlyphUnavailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !ok || !glyph.HasID || !utf8.ValidString(glyph.Text) || utf8.RuneCountInString(glyph.Text) != 1 {
			continue
		}
		ch, _ := utf8.DecodeRuneInString(glyph.Text)
		if _, exists := mapping[ch]; !exists {
			mapping[ch] = glyph.ID
		}
	}
	if f.composite && f.cidMap != nil && isPredefinedUnicodeCMap(f.encoding) {
		if err := f.fillPredefinedGlyphMap(ctx, mapping); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return mapping, nil
}

// fillPredefinedGlyphMap 补充预定义Unicode编码复合字体的单字符字形映射，保留显式ToUnicode与字符集映射优先
// 入参: ctx 取消上下文, mapping 已收集的字符到字形编号映射
// 返回: error 取消错误
func (f *Font) fillPredefinedGlyphMap(ctx context.Context, mapping map[rune]uint16) error {
	uni, err := f.effectiveUnicodeMap(ctx, nil)
	if err != nil {
		return err
	}
	validCIDs, maxCID, err := f.validCIDRange(ctx)
	if err != nil {
		return err
	}
	return f.cidMap.walkValidCIDs(ctx, validCIDs, maxCID, func(raw []byte, cid uint16) error {
		if len(uni) != 0 {
			if _, overridden := uni[string(raw)]; overridden {
				return nil
			}
		}
		if f.cidUnicodeCompact != nil {
			if _, overridden := f.cidUnicodeCompact.lookup(cid); overridden {
				return nil
			}
		}
		text, ok := predefinedCodeUnicode(f.encoding, raw)
		if !ok {
			return nil
		}
		ch, size := utf8.DecodeRuneInString(text)
		if size != len(text) {
			return nil
		}
		if _, exists := mapping[ch]; exists {
			return nil
		}
		id := cid
		if f.cffGlyphs != nil {
			id = f.cffGlyphs[uint32(cid)]
		} else if f.glyphMap != nil {
			id = binary.BigEndian.Uint16(f.glyphMap[int(cid)*2:])
		}
		mapping[ch] = id
		return nil
	})
}

// validCIDRange 提取内嵌复合字体的有效非零CID集合或连续上界，避免枚举无效CID区间
// 入参: ctx 取消上下文
// 返回: []uint16 升序有效CID（nil表示使用1至maxCID连续区间）, uint16 连续上界, error 取消错误
func (f *Font) validCIDRange(ctx context.Context) ([]uint16, uint16, error) {
	if f.cffGlyphs != nil {
		cids := make([]uint16, 0, len(f.cffGlyphs))
		index := 0
		for cid, gid := range f.cffGlyphs {
			if index&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
			}
			index++
			if cid != 0 && cid <= 65535 && gid != 0 {
				cids = append(cids, uint16(cid))
			}
		}
		slices.Sort(cids)
		return cids, 0, ctx.Err()
	}
	if f.glyphMap != nil {
		limit := min(65536, len(f.glyphMap)/2)
		cids := make([]uint16, 0, min(limit, 256))
		for cid := 1; cid < limit; cid++ {
			if cid&255 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
			}
			id := binary.BigEndian.Uint16(f.glyphMap[cid*2:])
			if id != 0 && (f.glyphCount == 0 || uint32(id) < f.glyphCount) {
				cids = append(cids, uint16(cid))
			}
		}
		return cids, 0, ctx.Err()
	}
	if f.glyphCount == 0 {
		return nil, 65535, ctx.Err()
	}
	if f.glyphCount <= 1 {
		return nil, 0, ctx.Err()
	}
	return nil, uint16(min(uint32(65535), f.glyphCount-1)), ctx.Err()
}

// next 读取Type1明文段的下一个PostScript词项
// 返回: string 词项
func (s *type1EncodingScanner) next() string {
	for steps := 0; s.pos < len(s.data); steps++ {
		if steps&4095 == 0 && s.ctx != nil && s.ctx.Err() != nil {
			return ""
		}
		c := s.data[s.pos]
		if type1EncodingSpace(c) {
			s.pos++
			continue
		}
		if c == '%' {
			for commentSteps := 0; s.pos < len(s.data) && s.data[s.pos] != '\r' && s.data[s.pos] != '\n'; commentSteps++ {
				if commentSteps&4095 == 0 && s.ctx != nil && s.ctx.Err() != nil {
					return ""
				}
				s.pos++
			}
			continue
		}
		break
	}
	if s.pos == len(s.data) {
		return ""
	}
	start := s.pos
	if s.data[s.pos] == '(' {
		depth := 1
		s.pos++
		for steps := 0; s.pos < len(s.data) && depth > 0; steps++ {
			if steps&4095 == 0 && s.ctx != nil && s.ctx.Err() != nil {
				return ""
			}
			switch s.data[s.pos] {
			case '\\':
				if s.pos+1 < len(s.data) {
					s.pos++
				}
			case '(':
				depth++
			case ')':
				depth--
			}
			s.pos++
		}
		return string(s.data[start:s.pos])
	}
	if s.pos+1 < len(s.data) && (s.data[s.pos] == '<' && s.data[s.pos+1] == '<' || s.data[s.pos] == '>' && s.data[s.pos+1] == '>') {
		s.pos += 2
		return string(s.data[start:s.pos])
	}
	if s.data[s.pos] == '<' {
		for steps := 0; s.pos < len(s.data) && s.data[s.pos] != '>'; steps++ {
			if steps&4095 == 0 && s.ctx != nil && s.ctx.Err() != nil {
				return ""
			}
			s.pos++
		}
		if s.pos < len(s.data) {
			s.pos++
		}
		return string(s.data[start:s.pos])
	}
	if bytes.IndexByte([]byte("[]{}()<>"), s.data[s.pos]) >= 0 {
		s.pos++
		return string(s.data[start:s.pos])
	}
	if s.data[s.pos] == '/' {
		s.pos++
	}
	for steps := 0; s.pos < len(s.data) && !type1EncodingSpace(s.data[s.pos]) && bytes.IndexByte([]byte("[]{}%()/<>"), s.data[s.pos]) < 0; steps++ {
		if steps&4095 == 0 && s.ctx != nil && s.ctx.Err() != nil {
			return ""
		}
		s.pos++
	}
	return string(s.data[start:s.pos])
}
