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

package font

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/xiaoqidun/gfxgo"
)

// TrueType字形解析安全资源上限常量
const (
	ttMaxDepth      = 32
	ttMaxPoints     = 1 << 16
	ttMaxContours   = 1 << 14
	ttMaxComponents = 1024
)

// macPostNames 保存Macintosh标准258个post字形名称
var macPostNames = [...]string{
	".notdef", ".null", "nonmarkingreturn", "space", "exclam", "quotedbl", "numbersign", "dollar",
	"percent", "ampersand", "quotesingle", "parenleft", "parenright", "asterisk", "plus", "comma",
	"hyphen", "period", "slash", "zero", "one", "two", "three", "four", "five", "six", "seven",
	"eight", "nine", "colon", "semicolon", "less", "equal", "greater", "question", "at", "A", "B",
	"C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N", "O", "P", "Q", "R", "S", "T", "U",
	"V", "W", "X", "Y", "Z", "bracketleft", "backslash", "bracketright", "asciicircum", "underscore",
	"grave", "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p", "q",
	"r", "s", "t", "u", "v", "w", "x", "y", "z", "braceleft", "bar", "braceright", "asciitilde",
	"Adieresis", "Aring", "Ccedilla", "Eacute", "Ntilde", "Odieresis", "Udieresis", "aacute",
	"agrave", "acircumflex", "adieresis", "atilde", "aring", "ccedilla", "eacute", "egrave",
	"ecircumflex", "edieresis", "iacute", "igrave", "icircumflex", "idieresis", "ntilde", "oacute",
	"ograve", "ocircumflex", "odieresis", "otilde", "uacute", "ugrave", "ucircumflex", "udieresis",
	"dagger", "degree", "cent", "sterling", "section", "bullet", "paragraph", "germandbls",
	"registered", "copyright", "trademark", "acute", "dieresis", "notequal", "AE", "Oslash",
	"infinity", "plusminus", "lessequal", "greaterequal", "yen", "mu", "partialdiff", "summation",
	"product", "pi", "integral", "ordfeminine", "ordmasculine", "Omega", "ae", "oslash",
	"questiondown", "exclamdown", "logicalnot", "radical", "florin", "approxequal", "Delta",
	"guillemotleft", "guillemotright", "ellipsis", "nonbreakingspace", "Agrave", "Atilde", "Otilde",
	"OE", "oe", "endash", "emdash", "quotedblleft", "quotedblright", "quoteleft", "quoteright",
	"divide", "lozenge", "ydieresis", "Ydieresis", "fraction", "currency", "guilsinglleft",
	"guilsinglright", "fi", "fl", "daggerdbl", "periodcentered", "quotesinglbase", "quotedblbase",
	"perthousand", "Acircumflex", "Ecircumflex", "Aacute", "Edieresis", "Egrave", "Iacute",
	"Icircumflex", "Idieresis", "Igrave", "Oacute", "Ocircumflex", "apple", "Ograve", "Uacute",
	"Ucircumflex", "Ugrave", "dotlessi", "circumflex", "tilde", "macron", "breve", "dotaccent",
	"ring", "cedilla", "hungarumlaut", "ogonek", "caron", "Lslash", "lslash", "Scaron", "scaron",
	"Zcaron", "zcaron", "brokenbar", "Eth", "eth", "Yacute", "yacute", "Thorn", "thorn", "minus",
	"multiply", "onesuperior", "twosuperior", "threesuperior", "onehalf", "onequarter",
	"threequarters", "franc", "Gbreve", "gbreve", "Idotaccent", "Scedilla", "scedilla", "Cacute",
	"cacute", "Ccaron", "ccaron", "dcroat",
}

// sfntFace 保存解析后的TrueType/OpenType字体表及查找结构
type sfntFace struct {
	unitsPerEm   uint16
	numGlyphs    int
	numHMetrics  int
	glyf         []byte
	loca         []uint32
	hmtx         []byte
	cmap         []byte
	cmapSymbolic bool
	postNames    map[string]uint16
}

// ttPoint 保存TrueType轮廓原始点及是否在曲线上标志
type ttPoint struct {
	x, y    float64
	onCurve bool
}

// ttBudget 限制TrueType复合字形递归深度和总点数，使用栈数组避免简单字形堆分配
type ttBudget struct {
	points     int
	contours   int
	components int
	active     [ttMaxDepth]uint16
	activeLen  int
}

// FileCount 读取SFNT或TTC中的字体数量
// 入参: data 字体文件字节
// 返回: int 字体数量, error 格式错误
func FileCount(data []byte) (int, error) {
	if len(data) < 12 {
		return 0, fmt.Errorf("invalid font header")
	}
	switch string(data[:4]) {
	case "\x00\x01\x00\x00", "OTTO", "true":
		return 1, nil
	case "ttcf":
		version := binary.BigEndian.Uint32(data[4:])
		count := uint64(binary.BigEndian.Uint32(data[8:]))
		if (version != 0x00010000 && version != 0x00020000) || count == 0 || count > 4096 || count > uint64(len(data)-12)/4 {
			return 0, fmt.Errorf("invalid font collection header")
		}
		return int(count), nil
	default:
		return 0, fmt.Errorf("invalid SFNT header")
	}
}

// FileTables 提取SFNT或TTC指定索引字体的全部表切片
// 入参: data 字体字节, index 零起始集合索引
// 返回: map[string][]byte 表名到表字节映射, error 格式错误
func FileTables(data []byte, index int) (map[string][]byte, error) {
	tables, _, err := fileTablesAndTag(data, index)
	return tables, err
}

// ExtractSingleSFNT 从SFNT或TTC/OTC集合中提取单个可独立嵌入PDF的SFNT字体字节
// 入参: data 源SFNT或TTC/OTC字节, faceIndex 集合索引
// 返回: []byte 单字体SFNT字节, error 格式或索引错误
func ExtractSingleSFNT(data []byte, faceIndex int) ([]byte, error) {
	if len(data) < 12 {
		return nil, fmt.Errorf("truncated SFNT header")
	}
	if string(data[:4]) != "ttcf" {
		if faceIndex != 0 {
			return nil, fmt.Errorf("non-collection font index out of range")
		}
		sfntTag := string(data[:4])
		if sfntTag != "\x00\x01\x00\x00" && sfntTag != "OTTO" && sfntTag != "true" {
			return nil, fmt.Errorf("invalid SFNT signature")
		}
		return data, nil
	}
	tables, sfntTag, err := fileTablesAndTag(data, faceIndex)
	if err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("empty SFNT table directory")
	}
	return assembleSFNT(tables, sfntTag), nil
}

// ReadFaces 读取SFNT或TTC中全部字体面的元数据（不解析字形轮廓）
// 入参: data 字体字节
// 返回: []FaceInfo 字体面元信息列表, error 解析错误
func ReadFaces(data []byte) ([]FaceInfo, error) {
	count, err := FileCount(data)
	if err != nil {
		return nil, err
	}
	faces := make([]FaceInfo, 0, count)
	for i := 0; i < count; i++ {
		tables, err := FileTables(data, i)
		if err != nil {
			return nil, err
		}
		faces = append(faces, extractFaceInfo(tables, i))
	}
	return faces, nil
}

// SubsetTTF 裁剪TrueType字体仅保留指定字形及其复合组件依赖，并保持原GID不变供PDF嵌入
// 入参: data 源TTF或TTC字节, faceIndex 集合索引, gids 需要保留的字形编号集合
// 返回: []byte 独立TTF子集字节, error 裁剪错误
func SubsetTTF(data []byte, faceIndex int, gids []uint16) ([]byte, error) {
	tables, err := FileTables(data, faceIndex)
	if err != nil {
		return nil, err
	}
	head, maxp, locaRaw, glyf := tables["head"], tables["maxp"], tables["loca"], tables["glyf"]
	if len(head) < 54 || len(maxp) < 6 || len(locaRaw) == 0 || len(glyf) == 0 {
		return nil, fmt.Errorf("missing required TrueType tables for subsetting")
	}
	numGlyphs := int(binary.BigEndian.Uint16(maxp[4:]))
	locaFmt := int16(binary.BigEndian.Uint16(head[50:]))
	loca := parseLoca(locaRaw, numGlyphs, locaFmt, len(glyf))
	var keep [1024]uint64
	keep[0] = 1
	queue := make([]uint16, 1, len(gids)+1)
	addGID := func(g uint16) {
		if int(g) < numGlyphs && keep[g>>6]&(uint64(1)<<(g&63)) == 0 {
			keep[g>>6] |= uint64(1) << (g & 63)
			queue = append(queue, g)
		}
	}
	for _, g := range gids {
		addGID(g)
	}
	for len(queue) > 0 {
		g := queue[0]
		queue = queue[1:]
		if int(g)+1 >= len(loca) {
			continue
		}
		st, ed := loca[g], loca[g+1]
		if ed <= st || uint64(ed) > uint64(len(glyf)) || ed-st < 10 {
			continue
		}
		raw := glyf[st:ed]
		if int16(binary.BigEndian.Uint16(raw[:2])) >= 0 {
			continue
		}
		for pos := 10; pos+4 <= len(raw); {
			flags := binary.BigEndian.Uint16(raw[pos:])
			sub := binary.BigEndian.Uint16(raw[pos+2:])
			addGID(sub)
			pos += 4
			if flags&0x0001 != 0 {
				pos += 4
			} else {
				pos += 2
			}
			switch {
			case flags&0x0008 != 0:
				pos += 2
			case flags&0x0040 != 0:
				pos += 4
			case flags&0x0080 != 0:
				pos += 8
			}
			if flags&0x0020 == 0 {
				break
			}
		}
	}
	var totalLen uint64
	for g := 0; g < numGlyphs; g++ {
		if keep[g>>6]&(uint64(1)<<(uint(g)&63)) != 0 && g+1 < len(loca) {
			st, ed := loca[g], loca[g+1]
			if ed > st && uint64(ed) <= uint64(len(glyf)) {
				totalLen += (uint64(ed-st) + 3) &^ 3
			}
		}
	}
	bufLen := totalLen
	if bufLen == 0 {
		bufLen = 4
	}
	if bufLen > math.MaxUint32 || bufLen > uint64(math.MaxInt) {
		return nil, fmt.Errorf("TrueType subset glyf table size overflow")
	}
	newGlyf := make([]byte, bufLen)
	newOffsets := make([]uint32, numGlyphs+1)
	glyfPos := uint32(0)
	for g := 0; g < numGlyphs; g++ {
		newOffsets[g] = glyfPos
		if keep[g>>6]&(uint64(1)<<(uint(g)&63)) != 0 && g+1 < len(loca) {
			st, ed := loca[g], loca[g+1]
			if ed > st && uint64(ed) <= uint64(len(glyf)) {
				n := copy(newGlyf[glyfPos:], glyf[st:ed])
				glyfPos += uint32((n + 3) &^ 3)
			}
		}
	}
	newOffsets[numGlyphs] = glyfPos
	newHead := bytes.Clone(head)
	var newLoca []byte
	if newOffsets[numGlyphs] <= 0x1FFFE {
		newLoca = make([]byte, (numGlyphs+1)*2)
		for i, off := range newOffsets {
			binary.BigEndian.PutUint16(newLoca[i*2:], uint16(off>>1))
		}
		binary.BigEndian.PutUint16(newHead[50:], 0)
	} else {
		newLoca = make([]byte, (numGlyphs+1)*4)
		for i, off := range newOffsets {
			binary.BigEndian.PutUint32(newLoca[i*4:], off)
		}
		binary.BigEndian.PutUint16(newHead[50:], 1)
	}
	outTables := make(map[string][]byte, 13)
	for _, tag := range []string{"cvt ", "fpgm", "prep", "hhea", "hmtx", "maxp", "OS/2", "name", "post", "cmap"} {
		if t, ok := tables[tag]; ok && len(t) > 0 {
			outTables[tag] = t
		}
	}
	outTables["head"] = newHead
	outTables["loca"] = newLoca
	outTables["glyf"] = newGlyf
	return assembleSFNT(outTables, 0x00010000), nil
}

// fileTablesAndTag 提取SFNT或TTC指定索引字体的全部表切片及子字体签名
// 入参: data 字体字节, index 零起始集合索引
// 返回: map[string][]byte 表名到表字节映射, uint32 子字体签名, error 格式错误
func fileTablesAndTag(data []byte, index int) (map[string][]byte, uint32, error) {
	if len(data) < 12 {
		return nil, 0, fmt.Errorf("truncated SFNT header")
	}
	offset := 0
	if string(data[:4]) == "ttcf" {
		count, err := FileCount(data)
		if err != nil {
			return nil, 0, err
		}
		if index < 0 || index >= count {
			return nil, 0, fmt.Errorf("font collection index out of range")
		}
		off := binary.BigEndian.Uint32(data[12+index*4:])
		if uint64(off)+12 > uint64(len(data)) {
			return nil, 0, fmt.Errorf("invalid TTC face offset")
		}
		offset = int(off)
	} else if index != 0 {
		return nil, 0, fmt.Errorf("non-collection font index out of range")
	}
	sfntTagStr := string(data[offset : offset+4])
	if sfntTagStr != "\x00\x01\x00\x00" && sfntTagStr != "OTTO" && sfntTagStr != "true" {
		return nil, 0, fmt.Errorf("invalid SFNT signature")
	}
	sfntTag := binary.BigEndian.Uint32(data[offset:])
	numTables := int(binary.BigEndian.Uint16(data[offset+4:]))
	if numTables == 0 || numTables > 4096 || uint64(offset)+12+uint64(numTables)*16 > uint64(len(data)) {
		return nil, 0, fmt.Errorf("invalid SFNT table directory")
	}
	tables := make(map[string][]byte, numTables)
	for i := 0; i < numTables; i++ {
		rec := offset + 12 + i*16
		tag := string(data[rec : rec+4])
		tOff := uint64(binary.BigEndian.Uint32(data[rec+8:]))
		tLen := uint64(binary.BigEndian.Uint32(data[rec+12:]))
		if tOff > uint64(len(data)) || tLen > uint64(len(data))-tOff {
			continue
		}
		tables[tag] = data[tOff : tOff+tLen]
	}
	return tables, sfntTag, nil
}

// extractFaceInfo 从name/head/OS2表中提取字体名称和样式属性
// 入参: tables 字体表映射, index 集合索引
// 返回: FaceInfo 字体面信息
func extractFaceInfo(tables map[string][]byte, index int) FaceInfo {
	info := FaceInfo{Index: index}
	if nameTable := tables["name"]; len(nameTable) >= 6 {
		parseNameTable(nameTable, &info)
	}
	if head := tables["head"]; len(head) >= 46 {
		macStyle := binary.BigEndian.Uint16(head[44:])
		info.Bold = macStyle&1 != 0
		info.Italic = macStyle&2 != 0
	}
	if os2 := tables["OS/2"]; len(os2) >= 64 {
		fsSelection := binary.BigEndian.Uint16(os2[62:])
		weight := binary.BigEndian.Uint16(os2[4:])
		info.Bold = info.Bold || fsSelection&32 != 0 || weight >= 600
		info.Italic = info.Italic || fsSelection&1 != 0 || fsSelection&512 != 0
	}
	return info
}

// parseNameTable 解析OpenType name表并填充族名、全名、PostScript名与全部别名
// 入参: data name表字节, info 目标元数据
func parseNameTable(data []byte, info *FaceInfo) {
	count := int(binary.BigEndian.Uint16(data[2:]))
	strOff := int(binary.BigEndian.Uint16(data[4:]))
	if strOff > len(data) || 6+count*12 > len(data) {
		return
	}
	seen := make(map[string]bool)
	addName := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			info.Names = append(info.Names, s)
		}
	}
	pickScore := [7]int{}
	for i := 0; i < count; i++ {
		rec := 6 + i*12
		platform := binary.BigEndian.Uint16(data[rec:])
		encoding := binary.BigEndian.Uint16(data[rec+2:])
		lang := binary.BigEndian.Uint16(data[rec+4:])
		nameID := binary.BigEndian.Uint16(data[rec+6:])
		length := int(binary.BigEndian.Uint16(data[rec+8:]))
		offset := int(binary.BigEndian.Uint16(data[rec+10:]))
		if strOff+offset+length > len(data) {
			continue
		}
		raw := data[strOff+offset : strOff+offset+length]
		text := decodeNameRecord(platform, encoding, raw)
		if text == "" {
			continue
		}
		score := 1
		if platform == 3 && (lang == 0x0409 || lang == 0x0804) {
			score = 4
		} else if platform == 3 {
			score = 3
		} else if platform == 0 {
			score = 2
		}
		switch nameID {
		case 1:
			addName(text)
			if score > pickScore[1] {
				pickScore[1] = score
				info.Family = text
			}
		case 2:
			if score > pickScore[2] {
				pickScore[2] = score
				info.Style = text
			}
		case 4:
			addName(text)
			if score > pickScore[4] {
				pickScore[4] = score
				info.FullName = text
			}
		case 6:
			addName(text)
			if score > pickScore[6] {
				pickScore[6] = score
				info.PostScriptName = text
			}
		case 16:
			addName(text)
			if info.Family == "" {
				info.Family = text
			}
		}
	}
}

// decodeNameRecord 按平台与编码解码name表字符串
// 入参: platform 平台标识, encoding 编码标识, raw 原始字节
// 返回: string UTF-8字符串
func decodeNameRecord(platform, encoding uint16, raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if platform == 0 || (platform == 3 && (encoding == 0 || encoding == 1 || encoding == 10)) {
		if len(raw)%2 != 0 {
			return ""
		}
		u16 := make([]uint16, len(raw)/2)
		for i := range u16 {
			u16[i] = binary.BigEndian.Uint16(raw[i*2:])
		}
		return strings.TrimRight(string(utf16.Decode(u16)), "\x00")
	}
	if platform == 1 && encoding == 0 {
		buf := make([]byte, 0, len(raw))
		for _, b := range raw {
			if b == 0 {
				continue
			}
			if b < 0x80 {
				buf = append(buf, b)
			} else {
				buf = utf8.AppendRune(buf, rune(b))
			}
		}
		return string(buf)
	}
	if utf8.Valid(raw) {
		return strings.TrimRight(string(raw), "\x00")
	}
	return ""
}

// parseSFNTFace 解析TrueType或OpenType-CFF字体面
// 入参: data 字体字节, index 集合索引
// 返回: *Face 字体面, error 解析错误
func parseSFNTFace(data []byte, index int) (*Face, error) {
	tables, err := FileTables(data, index)
	if err != nil {
		return nil, err
	}
	head := tables["head"]
	unitsPerEm := uint16(1000)
	indexToLocFmt := int16(0)
	bbox := [4]float64{0, -200, 1000, 800}
	if len(head) >= 54 {
		if u := binary.BigEndian.Uint16(head[18:]); u > 0 {
			unitsPerEm = u
		}
		scale := 1000.0 / float64(unitsPerEm)
		bbox = [4]float64{
			float64(int16(binary.BigEndian.Uint16(head[36:]))) * scale,
			float64(int16(binary.BigEndian.Uint16(head[38:]))) * scale,
			float64(int16(binary.BigEndian.Uint16(head[40:]))) * scale,
			float64(int16(binary.BigEndian.Uint16(head[42:]))) * scale,
		}
		indexToLocFmt = int16(binary.BigEndian.Uint16(head[50:]))
	}
	numGlyphs := 0
	if maxp := tables["maxp"]; len(maxp) >= 6 {
		numGlyphs = int(binary.BigEndian.Uint16(maxp[4:]))
	}
	ascent, descent := 800.0, -200.0
	numHMetrics := 0
	if hhea := tables["hhea"]; len(hhea) >= 36 {
		scale := 1000.0 / float64(unitsPerEm)
		ascent = float64(int16(binary.BigEndian.Uint16(hhea[4:]))) * scale
		descent = float64(int16(binary.BigEndian.Uint16(hhea[6:]))) * scale
		numHMetrics = int(binary.BigEndian.Uint16(hhea[34:]))
	}
	sf := &sfntFace{
		unitsPerEm:  unitsPerEm,
		numGlyphs:   numGlyphs,
		numHMetrics: numHMetrics,
		hmtx:        tables["hmtx"],
	}
	if cmap := tables["cmap"]; len(cmap) >= 4 {
		sf.cmap, sf.cmapSymbolic = selectCmapSubtable(cmap)
	}
	if post := tables["post"]; len(post) >= 32 {
		sf.postNames = parsePostNames(post, numGlyphs)
	}
	info := extractFaceInfo(tables, index)
	if cffData := tables["CFF "]; len(cffData) >= 4 {
		prog, err := parseCFFProgram(cffData)
		if err != nil {
			return nil, err
		}
		if numGlyphs == 0 {
			numGlyphs = len(prog.charStrings)
			sf.numGlyphs = numGlyphs
		}
		mat := prog.fontMatrix
		if mat == ([6]float64{}) {
			inv := 1.0 / float64(unitsPerEm)
			mat = [6]float64{inv, 0, 0, inv, 0, 0}
		}
		return &Face{
			Kind:       KindOpenTypeCFF,
			Data:       data,
			FaceIndex:  index,
			Info:       info,
			unitsPerEm: float64(unitsPerEm),
			ascent:     ascent,
			descent:    descent,
			bbox:       bbox,
			fontMatrix: mat,
			numGlyphs:  numGlyphs,
			sfnt:       sf,
			cff:        prog,
		}, nil
	}
	glyf := tables["glyf"]
	locaRaw := tables["loca"]
	if len(glyf) == 0 || len(locaRaw) == 0 {
		return nil, fmt.Errorf("SFNT font lacks glyf/loca or CFF table")
	}
	if numGlyphs == 0 {
		if indexToLocFmt == 0 {
			numGlyphs = len(locaRaw)/2 - 1
		} else {
			numGlyphs = len(locaRaw)/4 - 1
		}
		if numGlyphs < 0 {
			numGlyphs = 0
		}
		sf.numGlyphs = numGlyphs
	}
	sf.glyf = glyf
	sf.loca = parseLoca(locaRaw, numGlyphs, indexToLocFmt, len(glyf))
	inv := 1.0 / float64(unitsPerEm)
	return &Face{
		Kind:       KindTrueType,
		Data:       data,
		FaceIndex:  index,
		Info:       info,
		unitsPerEm: float64(unitsPerEm),
		ascent:     ascent,
		descent:    descent,
		bbox:       bbox,
		fontMatrix: [6]float64{inv, 0, 0, inv, 0, 0},
		numGlyphs:  numGlyphs,
		sfnt:       sf,
	}, nil
}

// parseLoca 解析TrueType loca偏移表并钳制到glyf长度边界内
// 入参: locaRaw loca表字节, numGlyphs 字形数, format 偏移格式, glyfLen glyf表字节长度
// 返回: []uint32 字形偏移数组
func parseLoca(locaRaw []byte, numGlyphs int, format int16, glyfLen int) []uint32 {
	need := numGlyphs + 1
	loca := make([]uint32, need)
	if format == 0 {
		if len(locaRaw) < need*2 {
			need = len(locaRaw) / 2
			loca = loca[:need]
		}
		for i := 0; i < need; i++ {
			off := uint32(binary.BigEndian.Uint16(locaRaw[i*2:])) * 2
			if uint64(off) > uint64(glyfLen) {
				off = uint32(glyfLen)
			}
			loca[i] = off
		}
		return loca
	}
	if len(locaRaw) < need*4 {
		need = len(locaRaw) / 4
		loca = loca[:need]
	}
	for i := 0; i < need; i++ {
		off := binary.BigEndian.Uint32(locaRaw[i*4:])
		if uint64(off) > uint64(glyfLen) {
			off = uint32(glyfLen)
		}
		loca[i] = off
	}
	return loca
}

// selectCmapSubtable 按优先级挑选最佳Unicode或符号cmap子表
// 入参: cmap cmap表字节
// 返回: []byte 选中的子表切片, bool 是否为符号子表
func selectCmapSubtable(cmap []byte) ([]byte, bool) {
	if len(cmap) < 4 {
		return nil, false
	}
	numTables := int(binary.BigEndian.Uint16(cmap[2:]))
	if 4+numTables*8 > len(cmap) {
		numTables = (len(cmap) - 4) / 8
	}
	bestRank := 0
	var best []byte
	symbolic := false
	for i := 0; i < numTables; i++ {
		rec := 4 + i*8
		platform := binary.BigEndian.Uint16(cmap[rec:])
		encoding := binary.BigEndian.Uint16(cmap[rec+2:])
		off := binary.BigEndian.Uint32(cmap[rec+4:])
		if uint64(off)+2 > uint64(len(cmap)) {
			continue
		}
		sub := cmap[off:]
		format := binary.BigEndian.Uint16(sub[:2])
		if format != 0 && format != 4 && format != 6 && format != 12 {
			continue
		}
		rank := 0
		isSym := false
		switch {
		case platform == 3 && encoding == 10 && format == 12:
			rank = 10
		case platform == 0 && encoding == 4 && format == 12:
			rank = 9
		case platform == 3 && encoding == 1 && format == 4:
			rank = 8
		case platform == 0 && encoding == 3 && format == 4:
			rank = 7
		case platform == 0 && format == 12:
			rank = 6
		case platform == 0 && format == 4:
			rank = 5
		case platform == 3 && encoding == 0:
			rank = 4
			isSym = true
		case platform == 1 && encoding == 0:
			rank = 2
		default:
			rank = 1
		}
		if rank > bestRank {
			bestRank = rank
			best = sub
			symbolic = isSym
		}
	}
	return best, symbolic
}

// lookupCmapSubtable 按cmap子表格式0/4/6/12查找码点
// 入参: sub 子表字节, code Unicode码点
// 返回: uint16 字形编号, bool 是否命中
func lookupCmapSubtable(sub []byte, code uint32) (uint16, bool) {
	if len(sub) < 4 {
		return 0, false
	}
	switch binary.BigEndian.Uint16(sub[:2]) {
	case 0:
		if code < 256 && int(6+code) < len(sub) {
			return uint16(sub[6+code]), true
		}
	case 4:
		if code > 0xFFFF || len(sub) < 14 {
			return 0, false
		}
		segCount := int(binary.BigEndian.Uint16(sub[6:])) / 2
		endOff := 14
		startOff := endOff + segCount*2 + 2
		deltaOff := startOff + segCount*2
		rangeOff := deltaOff + segCount*2
		if rangeOff+segCount*2 > len(sub) {
			return 0, false
		}
		c := uint16(code)
		lo, hi := 0, segCount-1
		for lo <= hi {
			mid := (lo + hi) >> 1
			endCode := binary.BigEndian.Uint16(sub[endOff+mid*2:])
			if c > endCode {
				lo = mid + 1
				continue
			}
			startCode := binary.BigEndian.Uint16(sub[startOff+mid*2:])
			if c < startCode {
				hi = mid - 1
				continue
			}
			delta := int16(binary.BigEndian.Uint16(sub[deltaOff+mid*2:]))
			ro := int(binary.BigEndian.Uint16(sub[rangeOff+mid*2:]))
			if ro == 0 {
				return uint16(int32(c) + int32(delta)), true
			}
			glyphOff := rangeOff + mid*2 + ro + int(c-startCode)*2
			if glyphOff+2 > len(sub) {
				return 0, false
			}
			gid := binary.BigEndian.Uint16(sub[glyphOff:])
			if gid == 0 {
				return 0, false
			}
			return uint16(int32(gid) + int32(delta)), true
		}
	case 6:
		if len(sub) < 10 {
			return 0, false
		}
		first := uint32(binary.BigEndian.Uint16(sub[6:]))
		count := uint32(binary.BigEndian.Uint16(sub[8:]))
		if code >= first && code < first+count {
			off := 10 + int(code-first)*2
			if off+2 <= len(sub) {
				return binary.BigEndian.Uint16(sub[off:]), true
			}
		}
	case 12:
		if len(sub) < 16 {
			return 0, false
		}
		numGroups := uint64(binary.BigEndian.Uint32(sub[12:]))
		maxGroups := uint64(len(sub)-16) / 12
		if numGroups > maxGroups {
			numGroups = maxGroups
		}
		lo, hi := 0, int(numGroups)-1
		for lo <= hi {
			mid := (lo + hi) >> 1
			off := 16 + mid*12
			start := binary.BigEndian.Uint32(sub[off:])
			end := binary.BigEndian.Uint32(sub[off+4:])
			if code < start {
				hi = mid - 1
			} else if code > end {
				lo = mid + 1
			} else {
				startGID := binary.BigEndian.Uint32(sub[off+8:])
				delta := code - start
				if delta > 0xFFFF || startGID > 0xFFFF-delta {
					return 0, false
				}
				return uint16(startGID + delta), true
			}
		}
	}
	return 0, false
}

// decodeSimpleGlyph 解码单个TrueType简单字形的点列和轮廓终点索引，优先复用调用方栈上缓冲消除小字形堆分配
// 入参: raw 字形数据, numContours 轮廓数量, budget 资源预算, ptsBuf 可复用点缓冲, endPtsBuf 可复用终点索引缓冲
// 返回: []ttPoint 控制点列表, []int 轮廓终点索引, error 解码错误
func decodeSimpleGlyph(raw []byte, numContours int, budget *ttBudget, ptsBuf []ttPoint, endPtsBuf []int) ([]ttPoint, []int, error) {
	if numContours > ttMaxContours || budget.contours+numContours > ttMaxContours {
		return nil, nil, fmt.Errorf("TrueType contour limit exceeded")
	}
	budget.contours += numContours
	pos := 10
	if pos+numContours*2+2 > len(raw) {
		return nil, nil, fmt.Errorf("truncated TrueType contour header")
	}
	var endPts []int
	if cap(endPtsBuf) >= numContours {
		endPts = endPtsBuf[:numContours]
	} else {
		endPts = make([]int, numContours)
	}
	lastEnd := -1
	for i := 0; i < numContours; i++ {
		ep := int(binary.BigEndian.Uint16(raw[pos:]))
		pos += 2
		if ep < lastEnd {
			return nil, nil, fmt.Errorf("invalid TrueType contour endpoint")
		}
		endPts[i] = ep
		lastEnd = ep
	}
	numPoints := lastEnd + 1
	if numPoints <= 0 || numPoints > ttMaxPoints || budget.points+numPoints > ttMaxPoints {
		return nil, nil, fmt.Errorf("TrueType point limit exceeded")
	}
	budget.points += numPoints
	instrLen := int(binary.BigEndian.Uint16(raw[pos:]))
	pos += 2 + instrLen
	if pos > len(raw) {
		return nil, nil, fmt.Errorf("truncated TrueType instructions")
	}
	var stackFlags [256]byte
	var flags []byte
	if numPoints <= len(stackFlags) {
		flags = stackFlags[:numPoints]
	} else {
		flags = make([]byte, numPoints)
	}
	for i := 0; i < numPoints; {
		if pos >= len(raw) {
			return nil, nil, fmt.Errorf("truncated TrueType flags")
		}
		f := raw[pos]
		pos++
		flags[i] = f
		i++
		if f&0x08 != 0 {
			if pos >= len(raw) {
				return nil, nil, fmt.Errorf("truncated TrueType flag repeat")
			}
			rep := int(raw[pos])
			pos++
			for r := 0; r < rep && i < numPoints; r++ {
				flags[i] = f
				i++
			}
		}
	}
	var pts []ttPoint
	if cap(ptsBuf) >= numPoints {
		pts = ptsBuf[:numPoints]
	} else {
		pts = make([]ttPoint, numPoints)
	}
	var curX float64
	for i, f := range flags {
		pts[i].onCurve = f&0x01 != 0
		if f&0x02 != 0 {
			if pos >= len(raw) {
				return nil, nil, fmt.Errorf("truncated TrueType x byte")
			}
			dx := float64(raw[pos])
			pos++
			if f&0x10 == 0 {
				dx = -dx
			}
			curX += dx
		} else if f&0x10 == 0 {
			if pos+2 > len(raw) {
				return nil, nil, fmt.Errorf("truncated TrueType x word")
			}
			curX += float64(int16(binary.BigEndian.Uint16(raw[pos:])))
			pos += 2
		}
		pts[i].x = curX
	}
	var curY float64
	for i, f := range flags {
		if f&0x04 != 0 {
			if pos >= len(raw) {
				return nil, nil, fmt.Errorf("truncated TrueType y byte")
			}
			dy := float64(raw[pos])
			pos++
			if f&0x20 == 0 {
				dy = -dy
			}
			curY += dy
		} else if f&0x20 == 0 {
			if pos+2 > len(raw) {
				return nil, nil, fmt.Errorf("truncated TrueType y word")
			}
			curY += float64(int16(binary.BigEndian.Uint16(raw[pos:])))
			pos += 2
		}
		pts[i].y = curY
	}
	return pts, endPts, nil
}

// mulAffine 计算两个2x3仿射矩阵的乘积a*b
// 入参: a 外层矩阵, b 内层矩阵
// 返回: [6]float64 组合矩阵
func mulAffine(a, b [6]float64) [6]float64 {
	return [6]float64{
		a[0]*b[0] + a[2]*b[1],
		a[1]*b[0] + a[3]*b[1],
		a[0]*b[2] + a[2]*b[3],
		a[1]*b[2] + a[3]*b[3],
		a[0]*b[4] + a[2]*b[5] + a[4],
		a[1]*b[4] + a[3]*b[5] + a[5],
	}
}

// emitTrueTypeContours 将TrueType点列转换为直线与二次贝塞尔轮廓写入PathBuilder
// 入参: pb 路径构造器, pts 控制点, endPts 轮廓终点, compMat 组件矩阵, fontMat 字体矩阵
func emitTrueTypeContours(pb *gfxgo.PathBuilder, pts []ttPoint, endPts []int, compMat, fontMat [6]float64) {
	totalMat := mulAffine(fontMat, compMat)
	pureScale := totalMat[1] == 0 && totalMat[2] == 0 && totalMat[4] == 0 && totalMat[5] == 0
	sx, sy := totalMat[0], totalMat[3]
	xform := func(x, y float64) gfxgo.Point {
		if pureScale {
			return gfxgo.Point{X: x * sx, Y: y * sy}
		}
		return applyFontMatrix(totalMat, x, y)
	}
	start := 0
	for _, end := range endPts {
		n := end - start + 1
		if n < 2 {
			start = end + 1
			continue
		}
		contour := pts[start : end+1]
		start = end + 1
		var firstPt gfxgo.Point
		idx := 0
		if contour[0].onCurve {
			firstPt = xform(contour[0].x, contour[0].y)
			idx = 1
		} else if contour[n-1].onCurve {
			firstPt = xform(contour[n-1].x, contour[n-1].y)
			n--
		} else {
			mx := (contour[0].x + contour[n-1].x) * 0.5
			my := (contour[0].y + contour[n-1].y) * 0.5
			firstPt = xform(mx, my)
		}
		pb.MoveTo(firstPt)
		for idx < n {
			p := contour[idx]
			if p.onCurve {
				pb.LineTo(xform(p.x, p.y))
				idx++
				continue
			}
			ctrl := xform(p.x, p.y)
			if idx+1 < n {
				next := contour[idx+1]
				if next.onCurve {
					pb.QuadTo(ctrl, xform(next.x, next.y))
					idx += 2
				} else {
					mid := xform((p.x+next.x)*0.5, (p.y+next.y)*0.5)
					pb.QuadTo(ctrl, mid)
					idx++
				}
			} else {
				pb.QuadTo(ctrl, firstPt)
				idx++
			}
		}
		pb.Close()
	}
}

// parsePostNames 解析post表1.0/2.0的字形名称到编号映射
// 入参: post post表字节, numGlyphs 字形数
// 返回: map[string]uint16 字形名称映射
func parsePostNames(post []byte, numGlyphs int) map[string]uint16 {
	if len(post) < 32 {
		return nil
	}
	ver := binary.BigEndian.Uint32(post[:4])
	if ver == 0x00010000 {
		m := make(map[string]uint16, len(macPostNames))
		for i, name := range macPostNames {
			if numGlyphs > 0 && i >= numGlyphs {
				break
			}
			m[name] = uint16(i)
		}
		return m
	}
	if ver != 0x00020000 || len(post) < 34 {
		return nil
	}
	count := int(binary.BigEndian.Uint16(post[32:]))
	if 34+count*2 > len(post) {
		return nil
	}
	indices := make([]uint16, count)
	for i := 0; i < count; i++ {
		indices[i] = binary.BigEndian.Uint16(post[34+i*2:])
	}
	var extra []string
	for pos := 34 + count*2; pos < len(post); {
		l := int(post[pos])
		pos++
		if pos+l > len(post) {
			break
		}
		extra = append(extra, string(post[pos:pos+l]))
		pos += l
	}
	m := make(map[string]uint16, count)
	for gid, idx := range indices {
		var name string
		if int(idx) < len(macPostNames) {
			name = macPostNames[idx]
		} else if extraIdx := int(idx) - len(macPostNames); extraIdx >= 0 && extraIdx < len(extra) {
			name = extra[extraIdx]
		}
		if name != "" {
			if _, exists := m[name]; !exists {
				m[name] = uint16(gid)
			}
		}
	}
	return m
}

// assembleSFNT 预计算总长度并单次精确分配打包标准SFNT字节流，原地回填表与整文件校验和
// 入参: tables 表名到表数据映射, sfntTag 4字节SFNT签名
// 返回: []byte 标准SFNT字节流
func assembleSFNT(tables map[string][]byte, sfntTag uint32) []byte {
	tags := make([]string, 0, len(tables))
	for tag := range tables {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	numTables := len(tags)
	entrySelector := uint16(0)
	searchRange := uint16(16)
	for int(searchRange)*2 <= numTables*16 {
		searchRange *= 2
		entrySelector++
	}
	rangeShift := uint16(numTables*16) - searchRange
	headerLen := 12 + numTables*16
	totalLen := headerLen
	for _, tag := range tags {
		totalLen += (len(tables[tag]) + 3) &^ 3
	}
	out := make([]byte, totalLen)
	binary.BigEndian.PutUint32(out[0:4], sfntTag)
	binary.BigEndian.PutUint16(out[4:6], uint16(numTables))
	binary.BigEndian.PutUint16(out[6:8], searchRange)
	binary.BigEndian.PutUint16(out[8:10], entrySelector)
	binary.BigEndian.PutUint16(out[10:12], rangeShift)
	headOffset := -1
	cursor := headerLen
	for i, tag := range tags {
		t := tables[tag]
		off := cursor
		copy(out[off:], t)
		if tag == "head" && len(t) >= 12 {
			clear(out[off+8 : off+12])
			headOffset = off
		}
		recPos := 12 + i*16
		copy(out[recPos:recPos+4], tag)
		binary.BigEndian.PutUint32(out[recPos+4:recPos+8], sfntChecksum(out[off:off+len(t)]))
		binary.BigEndian.PutUint32(out[recPos+8:recPos+12], uint32(off))
		binary.BigEndian.PutUint32(out[recPos+12:recPos+16], uint32(len(t)))
		cursor += (len(t) + 3) &^ 3
	}
	if headOffset >= 0 && headOffset+12 <= len(out) {
		adj := 0xB1B0AFBA - sfntChecksum(out)
		binary.BigEndian.PutUint32(out[headOffset+8:headOffset+12], adj)
	}
	return out
}

// sfntChecksum 计算SFNT表或文件的32位大端无符号和
// 入参: data 字节切片
// 返回: uint32 校验和
func sfntChecksum(data []byte) uint32 {
	var sum uint32
	n := len(data)
	for i := 0; i < n; i += 4 {
		var v uint32
		for j := 0; j < 4; j++ {
			v <<= 8
			if i+j < n {
				v |= uint32(data[i+j])
			}
		}
		sum += v
	}
	return sum
}

// runeToGlyphName 返回常用ASCII字符对应的PostScript字形名称
// 入参: r Unicode码点
// 返回: string 字形名称，无标准名称返回空
func runeToGlyphName(r rune) string {
	if r >= 32 && r <= 126 {
		idx := int(r) - 29
		if idx >= 0 && idx < len(macPostNames) {
			return macPostNames[idx]
		}
	}
	return ""
}

// lookupRune 在cmap子表中查找Unicode码点对应的字形编号
// 入参: r Unicode码点
// 返回: uint16 字形编号, bool 是否找到非零字形
func (s *sfntFace) lookupRune(r rune) (uint16, bool) {
	if len(s.cmap) < 4 || r < 0 {
		return 0, false
	}
	if gid, ok := lookupCmapSubtable(s.cmap, uint32(r)); ok && gid != 0 && (s.numGlyphs <= 0 || int(gid) < s.numGlyphs) {
		return gid, true
	}
	if s.cmapSymbolic && r <= 0xFF {
		if gid, ok := lookupCmapSubtable(s.cmap, 0xF000+uint32(r)); ok && gid != 0 && (s.numGlyphs <= 0 || int(gid) < s.numGlyphs) {
			return gid, true
		}
	}
	return 0, false
}

// lookupName 从post表按字形名称查找字形编号
// 入参: name 字形名称
// 返回: uint16 字形编号, bool 是否存在
func (s *sfntFace) lookupName(name string) (uint16, bool) {
	if s.postNames == nil {
		return 0, false
	}
	gid, ok := s.postNames[name]
	return gid, ok
}

// advance 查询hmtx表中的字形前进宽度（设计单位）
// 入参: gid 字形编号
// 返回: float64 宽度, bool 是否有效
func (s *sfntFace) advance(gid uint16) (float64, bool) {
	if len(s.hmtx) < 4 || s.numHMetrics <= 0 {
		return 0, false
	}
	idx := int(gid)
	if idx >= s.numHMetrics {
		idx = s.numHMetrics - 1
	}
	if idx*4+2 > len(s.hmtx) {
		return 0, false
	}
	return float64(binary.BigEndian.Uint16(s.hmtx[idx*4:])), true
}

// hasOutline 零分配轻量判定TrueType字形是否包含非空轮廓
// 入参: gid 字形编号
// 返回: bool 是否包含轮廓
func (s *sfntFace) hasOutline(gid uint16) bool {
	var budget ttBudget
	return s.hasOutlineDepth(gid, 0, &budget)
}

// hasOutlineDepth 递归探测简单或复合TrueType字形是否包含有效轮廓，不解码坐标与贝塞尔路径
// 入参: gid 字形编号, depth 递归深度, budget 环检测预算
// 返回: bool 是否包含有效轮廓
func (s *sfntFace) hasOutlineDepth(gid uint16, depth int, budget *ttBudget) bool {
	if depth >= ttMaxDepth || budget.hasActive(gid) || int(gid)+1 >= len(s.loca) {
		return false
	}
	start := s.loca[gid]
	end := s.loca[gid+1]
	if end <= start || uint64(end) > uint64(len(s.glyf)) || end-start < 10 {
		return false
	}
	raw := s.glyf[start:end]
	numContours := int(int16(binary.BigEndian.Uint16(raw[0:2])))
	if numContours == 0 {
		return false
	}
	if numContours > 0 {
		if numContours > ttMaxContours || 10+numContours*2+2 > len(raw) {
			return false
		}
		prev := -1
		for i := range numContours {
			ep := int(binary.BigEndian.Uint16(raw[10+i*2:]))
			if ep < prev {
				return false
			}
			if ep-prev >= 2 {
				return true
			}
			prev = ep
		}
		return false
	}
	budget.active[budget.activeLen] = gid
	budget.activeLen++
	defer func() { budget.activeLen-- }()
	comp := raw[10:]
	pos := 0
	for pos+4 <= len(comp) {
		budget.components++
		if budget.components > ttMaxComponents {
			return false
		}
		flags := binary.BigEndian.Uint16(comp[pos:])
		child := binary.BigEndian.Uint16(comp[pos+2:])
		pos += 4
		if flags&0x0001 != 0 {
			pos += 4
		} else {
			pos += 2
		}
		if flags&0x0008 != 0 {
			pos += 2
		} else if flags&0x0040 != 0 {
			pos += 4
		} else if flags&0x0080 != 0 {
			pos += 8
		}
		if pos > len(comp) {
			return false
		}
		if s.hasOutlineDepth(child, depth+1, budget) {
			return true
		}
		if flags&0x0020 == 0 {
			break
		}
	}
	return false
}

// outline 解码TrueType字形轮廓并按字体矩阵变换到1-EM空间
// 入参: gid 字形编号, mat 字体矩阵
// 返回: gfxgo.Path 矢量轮廓, error 解码错误
func (s *sfntFace) outline(gid uint16, mat [6]float64) (gfxgo.Path, error) {
	var pb gfxgo.PathBuilder
	var budget ttBudget
	if err := s.appendGlyph(&pb, gid, [6]float64{1, 0, 0, 1, 0, 0}, mat, 0, &budget); err != nil {
		return gfxgo.Path{}, err
	}
	return pb.Build(), nil
}

// hasActive 判断字形编号是否已在当前递归调用链中
// 入参: gid 字形编号
// 返回: bool 是否存在循环引用
func (b *ttBudget) hasActive(gid uint16) bool {
	for i := 0; i < b.activeLen; i++ {
		if b.active[i] == gid {
			return true
		}
	}
	return false
}

// appendGlyph 递归展开简单或复合TrueType字形到PathBuilder
// 入参: pb 路径构造器, gid 字形编号, compMat 组件局部矩阵, fontMat 字体矩阵, depth 递归深度, budget 资源预算
// 返回: error 解码错误
func (s *sfntFace) appendGlyph(pb *gfxgo.PathBuilder, gid uint16, compMat, fontMat [6]float64, depth int, budget *ttBudget) error {
	if depth >= ttMaxDepth || budget.hasActive(gid) {
		return nil
	}
	if int(gid)+1 >= len(s.loca) {
		return nil
	}
	start := s.loca[gid]
	end := s.loca[gid+1]
	if end <= start || uint64(end) > uint64(len(s.glyf)) || end-start < 10 {
		return nil
	}
	raw := s.glyf[start:end]
	numContours := int(int16(binary.BigEndian.Uint16(raw[0:2])))
	if numContours == 0 {
		return nil
	}
	if numContours > 0 {
		var stackPts [128]ttPoint
		var stackEndPts [16]int
		pts, endPts, err := decodeSimpleGlyph(raw, numContours, budget, stackPts[:0], stackEndPts[:0])
		if err != nil {
			return err
		}
		emitTrueTypeContours(pb, pts, endPts, compMat, fontMat)
		return nil
	}
	budget.active[budget.activeLen] = gid
	budget.activeLen++
	defer func() { budget.activeLen-- }()
	return s.decodeCompositeGlyph(pb, raw[10:], compMat, fontMat, depth, budget)
}

// decodeCompositeGlyph 解码TrueType复合字形并递归绘制子组件
// 入参: pb 路径构造器, raw 组件数据区, parentMat 父组件矩阵, fontMat 字体矩阵, depth 递归深度, budget 资源预算
// 返回: error 解码错误
func (s *sfntFace) decodeCompositeGlyph(pb *gfxgo.PathBuilder, raw []byte, parentMat, fontMat [6]float64, depth int, budget *ttBudget) error {
	pos := 0
	for {
		if pos+4 > len(raw) {
			return nil
		}
		budget.components++
		if budget.components > ttMaxComponents {
			return fmt.Errorf("TrueType component limit exceeded")
		}
		flags := binary.BigEndian.Uint16(raw[pos:])
		subGID := binary.BigEndian.Uint16(raw[pos+2:])
		pos += 4
		var arg1, arg2 int
		if flags&0x0001 != 0 {
			if pos+4 > len(raw) {
				return nil
			}
			arg1 = int(int16(binary.BigEndian.Uint16(raw[pos:])))
			arg2 = int(int16(binary.BigEndian.Uint16(raw[pos+2:])))
			pos += 4
		} else {
			if pos+2 > len(raw) {
				return nil
			}
			if flags&0x0002 != 0 {
				arg1 = int(int8(raw[pos]))
				arg2 = int(int8(raw[pos+1]))
			} else {
				arg1 = int(raw[pos])
				arg2 = int(raw[pos+1])
			}
			pos += 2
		}
		m := [6]float64{1, 0, 0, 1, 0, 0}
		if flags&0x0002 != 0 {
			m[4] = float64(arg1)
			m[5] = float64(arg2)
		}
		switch {
		case flags&0x0008 != 0:
			if pos+2 > len(raw) {
				return nil
			}
			sc := float64(int16(binary.BigEndian.Uint16(raw[pos:]))) / 16384.0
			pos += 2
			m[0], m[3] = sc, sc
		case flags&0x0040 != 0:
			if pos+4 > len(raw) {
				return nil
			}
			m[0] = float64(int16(binary.BigEndian.Uint16(raw[pos:]))) / 16384.0
			m[3] = float64(int16(binary.BigEndian.Uint16(raw[pos+2:]))) / 16384.0
			pos += 4
		case flags&0x0080 != 0:
			if pos+8 > len(raw) {
				return nil
			}
			m[0] = float64(int16(binary.BigEndian.Uint16(raw[pos:]))) / 16384.0
			m[1] = float64(int16(binary.BigEndian.Uint16(raw[pos+2:]))) / 16384.0
			m[2] = float64(int16(binary.BigEndian.Uint16(raw[pos+4:]))) / 16384.0
			m[3] = float64(int16(binary.BigEndian.Uint16(raw[pos+6:]))) / 16384.0
			pos += 8
		}
		if flags&0x0800 != 0 && flags&0x0002 != 0 {
			tx, ty := m[4], m[5]
			m[4] = m[0]*tx + m[2]*ty
			m[5] = m[1]*tx + m[3]*ty
		}
		combined := mulAffine(parentMat, m)
		if err := s.appendGlyph(pb, subGID, combined, fontMat, depth+1, budget); err != nil {
			return err
		}
		if flags&0x0020 == 0 {
			break
		}
	}
	return nil
}
