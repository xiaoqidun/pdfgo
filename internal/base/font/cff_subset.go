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

package font

import (
	"encoding/binary"
	"fmt"
)

// CFF子集化单字节占位指令常量
var (
	cffEmptyCharString = []byte{14}
	cffEmptySubr       = []byte{11}
)

// cffSubsetPrivate 保存子集化后的单个Private字典及其局部子程序索引
type cffSubsetPrivate struct {
	present       bool
	dictBytes     []byte
	localSubrsIdx []byte
	offset        int
}

// SubsetCFF 裁剪OpenType CFF或裸CFF 1.0字体仅保留指定字形及其子程序和复合依赖，并保持原GID不变供PDF嵌入
// 入参: data 源OTF/OTC/裸CFF字节, faceIndex 集合索引, gids 需要保留的字形编号集合
// 返回: []byte 子集字体字节, error 裁剪错误
func SubsetCFF(data []byte, faceIndex int, gids []uint16) ([]byte, error) {
	if len(data) >= 4 && data[0] == 1 && faceIndex == 0 {
		subCFF, _, _, err := subsetCFFTable(data, gids)
		return subCFF, err
	}
	tables, tag, err := fileTablesAndTag(data, faceIndex)
	if err != nil {
		return nil, err
	}
	origCFF := tables["CFF "]
	if len(origCFF) == 0 {
		return nil, fmt.Errorf("missing required CFF table for subsetting")
	}
	subCFF, keep, numGlyphs, err := subsetCFFTable(origCFF, gids)
	if err != nil {
		return nil, err
	}
	useSubset := len(subCFF) < len(origCFF)
	if !useSubset {
		subCFF = origCFF
	}
	outTables := make(map[string][]byte, 13)
	for _, name := range []string{"head", "hhea", "hmtx", "maxp", "OS/2", "name", "post", "cmap"} {
		if t, ok := tables[name]; ok && len(t) > 0 {
			outTables[name] = t
		}
	}
	if vhea, okVhea := tables["vhea"]; okVhea && len(vhea) > 0 {
		if vmtx, okVmtx := tables["vmtx"]; okVmtx && len(vmtx) > 0 {
			if useSubset {
				outTables["vhea"], outTables["vmtx"] = subsetVerticalMetricsTables(vhea, vmtx, numGlyphs, &keep)
			} else {
				outTables["vhea"], outTables["vmtx"] = vhea, vmtx
			}
		} else {
			outTables["vhea"] = vhea
		}
	} else if vmtx, okVmtx := tables["vmtx"]; okVmtx && len(vmtx) > 0 {
		outTables["vmtx"] = vmtx
	}
	if vorg, ok := tables["VORG"]; ok && len(vorg) > 0 {
		if useSubset {
			outTables["VORG"] = subsetVORGTable(vorg, &keep)
		} else {
			outTables["VORG"] = vorg
		}
	}
	outTables["CFF "] = subCFF
	if tag == 0 {
		tag = 0x4F54544F
	}
	return assembleSFNT(outTables, tag), nil
}

// subsetCFFTable 对CFF 1.0表执行合规Type2字形与子程序子集化并重新布局偏移
// 入参: data 源CFF字节, gids 需要保留的字形编号集合
// 返回: []byte 子集化后的CFF字节, [1024]uint64 保留字形位图, int 字形总数, error 格式或编码错误
func subsetCFFTable(data []byte, gids []uint16) ([]byte, [1024]uint64, int, error) {
	var emptyKeep [1024]uint64
	if len(data) < 4 || data[0] != 1 {
		return nil, emptyKeep, 0, fmt.Errorf("invalid CFF header")
	}
	hdrSize := int(data[2])
	if hdrSize < 4 || hdrSize > len(data) {
		return nil, emptyKeep, 0, fmt.Errorf("invalid CFF header size")
	}
	names, pos, err := readCFFIndex(data, hdrSize)
	if err != nil || len(names) != 1 {
		return nil, emptyKeep, 0, fmt.Errorf("unsupported CFF font count")
	}
	tops, pos, err := readCFFIndex(data, pos)
	if err != nil || len(tops) != 1 {
		return nil, emptyKeep, 0, fmt.Errorf("invalid CFF Top DICT")
	}
	stringsIdx, pos, err := readCFFIndex(data, pos)
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	globalSubrs, _, err := readCFFIndex(data, pos)
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	topDict, err := parseCFFDict(tops[0])
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	prog, err := parseCFFProgram(data)
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	numGlyphs := len(prog.charStrings)
	if numGlyphs == 0 {
		return nil, emptyKeep, 0, fmt.Errorf("empty CFF CharStrings")
	}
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
	usedGlobal := make([]bool, len(globalSubrs))
	var usedTopLocal []bool
	var usedFDLocal [][]bool
	if prog.cid {
		usedFDLocal = make([][]bool, len(prog.fontDicts))
		for i := range prog.fontDicts {
			usedFDLocal[i] = make([]bool, len(prog.fontDicts[i].private.localSubrs))
		}
	} else {
		usedTopLocal = make([]bool, len(prog.private.localSubrs))
	}
	markAll := func(dst []bool) {
		for i := range dst {
			dst[i] = true
		}
	}
	for len(queue) > 0 {
		g := queue[0]
		queue = queue[1:]
		var localSubrs [][]byte
		var usedLocal []bool
		if prog.cid {
			if int(g) < len(prog.fdSelect) {
				fd := int(prog.fdSelect[g])
				if fd >= 0 && fd < len(prog.fontDicts) {
					localSubrs = prog.fontDicts[fd].private.localSubrs
					usedLocal = usedFDLocal[fd]
				}
			}
		} else {
			localSubrs = prog.private.localSubrs
			usedLocal = usedTopLocal
		}
		vm := type2VM{
			prog:        prog,
			localSubrs:  localSubrs,
			globalSubrs: globalSubrs,
			traceOnly:   true,
			usedGlobal:  usedGlobal,
			usedLocal:   usedLocal,
			onSeacGID:   addGID,
		}
		if _, err := vm.exec(prog.charStrings[g], 0); err != nil || vm.usedRandom {
			markAll(usedGlobal)
			markAll(usedLocal)
		}
	}
	newCharStrings := make([][]byte, numGlyphs)
	for g := 0; g < numGlyphs; g++ {
		if keep[g>>6]&(uint64(1)<<(uint(g)&63)) != 0 {
			newCharStrings[g] = prog.charStrings[g]
		} else {
			newCharStrings[g] = cffEmptyCharString
		}
	}
	newGlobalSubrs := trimCFFSubrs(globalSubrs, usedGlobal)
	var charsetRaw []byte
	hasCustomCharset := false
	if v, ok := cffDictInt(topDict, 15); ok && v > 2 {
		raw, err := sliceCFFCharset(data, v, numGlyphs)
		if err != nil {
			return nil, emptyKeep, 0, err
		}
		charsetRaw = raw
		hasCustomCharset = true
	}
	var encodingRaw []byte
	hasCustomEncoding := false
	if !prog.cid {
		if v, ok := cffDictInt(topDict, 16); ok && v > 1 {
			raw, err := sliceCFFEncoding(data, v)
			if err != nil {
				return nil, emptyKeep, 0, err
			}
			encodingRaw = raw
			hasCustomEncoding = true
		}
	}
	var fdSelectRaw []byte
	hasFDSelect := false
	var fdRaw [][]byte
	var fdBases [][]byte
	var fdPrivs []cffSubsetPrivate
	hasFDArray := false
	var topPriv cffSubsetPrivate
	if prog.cid {
		if v, ok := cffDictInt(topDict, 1237); ok && v > 0 {
			raw, err := sliceCFFFDSelect(data, v, numGlyphs)
			if err != nil {
				return nil, emptyKeep, 0, err
			}
			fdSelectRaw = raw
			hasFDSelect = true
		}
		if v, ok := cffDictInt(topDict, 1236); ok && v > 0 {
			items, _, err := readCFFIndex(data, v)
			if err != nil {
				return nil, emptyKeep, 0, err
			}
			fdRaw = items
			hasFDArray = true
			fdBases = make([][]byte, len(fdRaw))
			fdPrivs = make([]cffSubsetPrivate, len(fdRaw))
			for i, entry := range fdRaw {
				base, err := stripCFFDictOps(entry, func(op int) bool { return op == 18 })
				if err != nil {
					return nil, emptyKeep, 0, err
				}
				fdBases[i] = base
				fdict, err := parseCFFDict(entry)
				if err != nil {
					return nil, emptyKeep, 0, err
				}
				var usedLocal []bool
				if i < len(usedFDLocal) {
					usedLocal = usedFDLocal[i]
				}
				priv, err := buildSubsetCFFPrivate(data, fdict, usedLocal, true)
				if err != nil {
					return nil, emptyKeep, 0, err
				}
				fdPrivs[i] = priv
			}
		}
	} else {
		priv, err := buildSubsetCFFPrivate(data, topDict, usedTopLocal, false)
		if err != nil {
			return nil, emptyKeep, 0, err
		}
		topPriv = priv
	}
	topBase, err := stripCFFDictOps(tops[0], func(op int) bool {
		switch op {
		case 15:
			return hasCustomCharset
		case 16:
			return hasCustomEncoding
		case 17, 18, 1236, 1237:
			return true
		}
		return false
	})
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	topDictLen := len(topBase) + 6
	if hasCustomCharset {
		topDictLen += 6
	}
	if hasCustomEncoding {
		topDictLen += 6
	}
	if !prog.cid && topPriv.present {
		topDictLen += 11
	}
	if prog.cid && hasFDArray {
		topDictLen += 7
	}
	if prog.cid && hasFDSelect {
		topDictLen += 7
	}
	nameIdx, err := encodeCFFIndex(names)
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	topDictIdxLen, err := encodedCFFIndexSize([]int{topDictLen})
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	strIdx, err := encodeCFFIndex(stringsIdx)
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	gsubrIdx, err := encodeCFFIndex(newGlobalSubrs)
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	charStringsIdx, err := encodeCFFIndex(newCharStrings)
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	cursor := 4 + len(nameIdx) + topDictIdxLen + len(strIdx) + len(gsubrIdx)
	newCharsetOff := 0
	if hasCustomCharset {
		newCharsetOff = cursor
		cursor += len(charsetRaw)
	}
	newEncodingOff := 0
	if hasCustomEncoding {
		newEncodingOff = cursor
		cursor += len(encodingRaw)
	}
	newFDSelectOff := 0
	if prog.cid && hasFDSelect {
		newFDSelectOff = cursor
		cursor += len(fdSelectRaw)
	}
	newCharStringsOff := cursor
	cursor += len(charStringsIdx)
	if !prog.cid && topPriv.present {
		topPriv.offset = cursor
		cursor += len(topPriv.dictBytes) + len(topPriv.localSubrsIdx)
	}
	newFDArrayOff := 0
	var fdArrayIdx []byte
	if prog.cid && hasFDArray {
		newFDArrayOff = cursor
		fdLens := make([]int, len(fdBases))
		for i := range fdBases {
			fdLens[i] = len(fdBases[i])
			if fdPrivs[i].present {
				fdLens[i] += 11
			}
		}
		fdIdxLen, err := encodedCFFIndexSize(fdLens)
		if err != nil {
			return nil, emptyKeep, 0, err
		}
		cursor += fdIdxLen
		for i := range fdPrivs {
			if fdPrivs[i].present {
				fdPrivs[i].offset = cursor
				cursor += len(fdPrivs[i].dictBytes) + len(fdPrivs[i].localSubrsIdx)
			}
		}
		fdEntries := make([][]byte, len(fdBases))
		for i := range fdBases {
			buf := make([]byte, 0, fdLens[i])
			buf = append(buf, fdBases[i]...)
			if fdPrivs[i].present {
				buf = appendCFFDictInt32(buf, len(fdPrivs[i].dictBytes))
				buf = appendCFFDictInt32(buf, fdPrivs[i].offset)
				buf = append(buf, 18)
			}
			fdEntries[i] = buf
		}
		fdArrayIdx, err = encodeCFFIndex(fdEntries)
		if err != nil {
			return nil, emptyKeep, 0, err
		}
	}
	topDictBytes := make([]byte, 0, topDictLen)
	topDictBytes = append(topDictBytes, topBase...)
	if hasCustomCharset {
		topDictBytes = appendCFFDictInt32(topDictBytes, newCharsetOff)
		topDictBytes = append(topDictBytes, 15)
	}
	if hasCustomEncoding {
		topDictBytes = appendCFFDictInt32(topDictBytes, newEncodingOff)
		topDictBytes = append(topDictBytes, 16)
	}
	topDictBytes = appendCFFDictInt32(topDictBytes, newCharStringsOff)
	topDictBytes = append(topDictBytes, 17)
	if !prog.cid && topPriv.present {
		topDictBytes = appendCFFDictInt32(topDictBytes, len(topPriv.dictBytes))
		topDictBytes = appendCFFDictInt32(topDictBytes, topPriv.offset)
		topDictBytes = append(topDictBytes, 18)
	}
	if prog.cid && hasFDArray {
		topDictBytes = appendCFFDictInt32(topDictBytes, newFDArrayOff)
		topDictBytes = append(topDictBytes, 12, 36)
	}
	if prog.cid && hasFDSelect {
		topDictBytes = appendCFFDictInt32(topDictBytes, newFDSelectOff)
		topDictBytes = append(topDictBytes, 12, 37)
	}
	topDictIdx, err := encodeCFFIndex([][]byte{topDictBytes})
	if err != nil {
		return nil, emptyKeep, 0, err
	}
	if len(topDictIdx) != topDictIdxLen {
		return nil, emptyKeep, 0, fmt.Errorf("CFF Top DICT size mismatch")
	}
	out := make([]byte, 0, cursor)
	out = append(out, 1, 0, 4, 4)
	out = append(out, nameIdx...)
	out = append(out, topDictIdx...)
	out = append(out, strIdx...)
	out = append(out, gsubrIdx...)
	if hasCustomCharset {
		out = append(out, charsetRaw...)
	}
	if hasCustomEncoding {
		out = append(out, encodingRaw...)
	}
	if prog.cid && hasFDSelect {
		out = append(out, fdSelectRaw...)
	}
	out = append(out, charStringsIdx...)
	if !prog.cid && topPriv.present {
		out = append(out, topPriv.dictBytes...)
		out = append(out, topPriv.localSubrsIdx...)
	}
	if prog.cid && hasFDArray {
		out = append(out, fdArrayIdx...)
		for i := range fdPrivs {
			if fdPrivs[i].present {
				out = append(out, fdPrivs[i].dictBytes...)
				out = append(out, fdPrivs[i].localSubrsIdx...)
			}
		}
	}
	return out, keep, numGlyphs, nil
}

// subsetVerticalMetricsTables 按保留字形位图裁剪vhea与vmtx表，完整保留子集字形的垂直度量
// 入参: vhea 原始vhea表, vmtx 原始vmtx表, numGlyphs 字形总数, keep 保留字形位图
// 返回: []byte 裁剪后vhea表, []byte 裁剪后vmtx表
func subsetVerticalMetricsTables(vhea, vmtx []byte, numGlyphs int, keep *[1024]uint64) ([]byte, []byte) {
	if len(vhea) < 36 || len(vmtx) == 0 || numGlyphs <= 0 {
		return vhea, vmtx
	}
	oldLong := int(binary.BigEndian.Uint16(vhea[34:]))
	if oldLong < 1 || oldLong > numGlyphs || len(vmtx) < oldLong*4+(numGlyphs-oldLong)*2 {
		return vhea, vmtx
	}
	maxKeep := 0
	for g := numGlyphs - 1; g > 0; g-- {
		if keep[g>>6]&(uint64(1)<<(uint(g)&63)) != 0 {
			maxKeep = g
			break
		}
	}
	newLong := min(oldLong, maxKeep+1)
	if newLong < 1 {
		newLong = 1
	}
	if newLong == oldLong {
		return vhea, vmtx
	}
	newVhea := append([]byte(nil), vhea...)
	binary.BigEndian.PutUint16(newVhea[34:], uint16(newLong))
	newVmtx := make([]byte, newLong*4+(numGlyphs-newLong)*2)
	copy(newVmtx, vmtx[:newLong*4])
	return newVhea, newVmtx
}

// subsetVORGTable 按保留字形位图裁剪OpenType CFF的VORG竖排原点表，保留默认原点及子集字形记录
// 入参: raw 原始VORG表, keep 保留字形位图
// 返回: []byte 裁剪后VORG表
func subsetVORGTable(raw []byte, keep *[1024]uint64) []byte {
	if len(raw) < 8 {
		return raw
	}
	major := binary.BigEndian.Uint16(raw[0:])
	minor := binary.BigEndian.Uint16(raw[2:])
	count := int(binary.BigEndian.Uint16(raw[6:]))
	if major != 1 || minor != 0 || len(raw) < 8+count*4 {
		return raw
	}
	kept := 0
	for i := range count {
		gid := binary.BigEndian.Uint16(raw[8+i*4:])
		if keep[gid>>6]&(uint64(1)<<(gid&63)) != 0 {
			kept++
		}
	}
	if kept == count {
		return raw
	}
	out := make([]byte, 8+kept*4)
	copy(out[:6], raw[:6])
	binary.BigEndian.PutUint16(out[6:], uint16(kept))
	pos := 8
	for i := range count {
		off := 8 + i*4
		gid := binary.BigEndian.Uint16(raw[off:])
		if keep[gid>>6]&(uint64(1)<<(gid&63)) != 0 {
			copy(out[pos:pos+4], raw[off:off+4])
			pos += 4
		}
	}
	return out
}

// buildSubsetCFFPrivate 提取并重写单个Private字典及其裁剪后的局部子程序索引
// 入参: data 完整CFF字节, ownerDict 持有Private(18)项的字典, usedLocal 局部子程序使用标记, requirePrivate 是否须强制保留Private项（CIDFont必选）
// 返回: cffSubsetPrivate 构造结果, error 格式错误
func buildSubsetCFFPrivate(data []byte, ownerDict map[int][]float64, usedLocal []bool, requirePrivate bool) (cffSubsetPrivate, error) {
	vals := ownerDict[18]
	if len(vals) < 2 {
		if requirePrivate {
			return cffSubsetPrivate{present: true}, nil
		}
		return cffSubsetPrivate{}, nil
	}
	size := int(vals[0])
	off := int(vals[1])
	if size <= 0 || off < 0 || off > len(data) || size > len(data)-off {
		if requirePrivate {
			return cffSubsetPrivate{present: true}, nil
		}
		return cffSubsetPrivate{}, nil
	}
	privRaw := data[off : off+size]
	pdict, err := parseCFFDict(privRaw)
	if err != nil {
		return cffSubsetPrivate{}, err
	}
	base, err := stripCFFDictOps(privRaw, func(op int) bool { return op == 19 })
	if err != nil {
		return cffSubsetPrivate{}, err
	}
	var localSubrs [][]byte
	if subrOff, ok := cffDictInt(pdict, 19); ok && subrOff > 0 && subrOff < len(data)-off {
		items, _, err := readCFFIndex(data, off+subrOff)
		if err != nil {
			return cffSubsetPrivate{}, err
		}
		localSubrs = items
	}
	trimmed := trimCFFSubrs(localSubrs, usedLocal)
	if len(trimmed) == 0 {
		return cffSubsetPrivate{present: true, dictBytes: base}, nil
	}
	localSubrsIdx, err := encodeCFFIndex(trimmed)
	if err != nil {
		return cffSubsetPrivate{}, err
	}
	dictLen := len(base) + 6
	dictBytes := make([]byte, 0, dictLen)
	dictBytes = append(dictBytes, base...)
	dictBytes = appendCFFDictInt32(dictBytes, dictLen)
	dictBytes = append(dictBytes, 19)
	return cffSubsetPrivate{
		present:       true,
		dictBytes:     dictBytes,
		localSubrsIdx: localSubrsIdx,
	}, nil
}

// trimCFFSubrs 裁剪未引用的CFF子程序，同时保持子程序偏置档位与已用编号不变
// 入参: subrs 原始子程序切片, used 可达标记数组
// 返回: [][]byte 裁剪后的子程序切片
func trimCFFSubrs(subrs [][]byte, used []bool) [][]byte {
	lastUsed := -1
	for i := 0; i < len(subrs) && i < len(used); i++ {
		if used[i] {
			lastUsed = i
		}
	}
	if lastUsed < 0 {
		return nil
	}
	minCount := 0
	if len(subrs) >= 33900 {
		minCount = 33900
	} else if len(subrs) >= 1240 {
		minCount = 1240
	}
	keepCount := lastUsed + 1
	if keepCount < minCount {
		keepCount = minCount
	}
	if keepCount > len(subrs) {
		keepCount = len(subrs)
	}
	out := make([][]byte, keepCount)
	for i := 0; i < keepCount; i++ {
		if i < len(used) && used[i] {
			out[i] = subrs[i]
		} else {
			out[i] = cffEmptySubr
		}
	}
	return out
}

// stripCFFDictOps 按原顺序保留CFF字典中非过滤操作码的原始编码条目
// 入参: raw 原始DICT字节, skip 过滤判定回调
// 返回: []byte 过滤后的DICT字节, error 格式错误
func stripCFFDictOps(raw []byte, skip func(op int) bool) ([]byte, error) {
	out := make([]byte, 0, len(raw))
	for pos := 0; pos < len(raw); {
		entryStart := pos
		var op int
		hasOp := false
		for pos < len(raw) {
			b := raw[pos]
			pos++
			switch {
			case b <= 21:
				op = int(b)
				if b == 12 {
					if pos >= len(raw) {
						return nil, fmt.Errorf("truncated CFF escaped operator")
					}
					op = 1200 + int(raw[pos])
					pos++
				}
				hasOp = true
			case b == 28:
				if pos+2 > len(raw) {
					return nil, fmt.Errorf("truncated CFF int16")
				}
				pos += 2
			case b == 29:
				if pos+4 > len(raw) {
					return nil, fmt.Errorf("truncated CFF int32")
				}
				pos += 4
			case b == 30:
				ended := false
				for pos < len(raw) {
					nb := raw[pos]
					pos++
					if nb>>4 == 0xF || nb&0x0F == 0xF {
						ended = true
						break
					}
				}
				if !ended {
					return nil, fmt.Errorf("unterminated CFF real")
				}
			case b >= 32 && b <= 246:
			case b >= 247 && b <= 254:
				if pos >= len(raw) {
					return nil, fmt.Errorf("truncated CFF int")
				}
				pos++
			default:
				return nil, fmt.Errorf("invalid CFF dict byte %d", b)
			}
			if hasOp {
				break
			}
		}
		if !hasOp {
			return nil, fmt.Errorf("unterminated CFF dict entry")
		}
		if !skip(op) {
			out = append(out, raw[entryStart:pos]...)
		}
	}
	return out, nil
}

// sliceCFFCharset 提取自定义CFF字符集的精确原始字节片段
// 入参: data 完整CFF字节, offset 起始偏移, numGlyphs 字形总数
// 返回: []byte 原始字节切片, error 格式越界错误
func sliceCFFCharset(data []byte, offset, numGlyphs int) ([]byte, error) {
	if offset < 0 || offset >= len(data) {
		return nil, fmt.Errorf("invalid CFF charset offset")
	}
	if numGlyphs <= 1 {
		return data[offset : offset+1], nil
	}
	format := data[offset]
	pos := offset + 1
	switch format {
	case 0:
		end := pos + (numGlyphs-1)*2
		if end > len(data) {
			return nil, fmt.Errorf("truncated CFF charset format 0")
		}
		return data[offset:end], nil
	case 1:
		for gid := 1; gid < numGlyphs; {
			if pos+3 > len(data) {
				return nil, fmt.Errorf("truncated CFF charset format 1")
			}
			gid += 1 + int(data[pos+2])
			pos += 3
		}
		return data[offset:pos], nil
	case 2:
		for gid := 1; gid < numGlyphs; {
			if pos+4 > len(data) {
				return nil, fmt.Errorf("truncated CFF charset format 2")
			}
			gid += 1 + int(binary.BigEndian.Uint16(data[pos+2:]))
			pos += 4
		}
		return data[offset:pos], nil
	default:
		return nil, fmt.Errorf("unsupported CFF charset format %d", format)
	}
}

// sliceCFFEncoding 提取自定义CFF编码表的精确原始字节片段
// 入参: data 完整CFF字节, offset 起始偏移
// 返回: []byte 原始字节切片, error 格式越界错误
func sliceCFFEncoding(data []byte, offset int) ([]byte, error) {
	if offset < 0 || offset+2 > len(data) {
		return nil, fmt.Errorf("invalid CFF encoding offset")
	}
	rawFmt := data[offset]
	baseFmt := rawFmt & 0x7F
	hasSup := rawFmt&0x80 != 0
	count := int(data[offset+1])
	pos := offset + 2
	switch baseFmt {
	case 0:
		pos += count
	case 1:
		pos += count * 2
	default:
		return nil, fmt.Errorf("unsupported CFF encoding format %d", baseFmt)
	}
	if pos > len(data) {
		return nil, fmt.Errorf("truncated CFF encoding")
	}
	if hasSup {
		if pos >= len(data) {
			return nil, fmt.Errorf("truncated CFF encoding supplement")
		}
		nSups := int(data[pos])
		pos += 1 + nSups*3
		if pos > len(data) {
			return nil, fmt.Errorf("truncated CFF encoding supplement entries")
		}
	}
	return data[offset:pos], nil
}

// sliceCFFFDSelect 提取CID字体的FDSelect精确原始字节片段
// 入参: data 完整CFF字节, offset 起始偏移, numGlyphs 字形总数
// 返回: []byte 原始字节切片, error 格式越界错误
func sliceCFFFDSelect(data []byte, offset, numGlyphs int) ([]byte, error) {
	if offset < 0 || offset >= len(data) {
		return nil, fmt.Errorf("invalid CFF FDSelect offset")
	}
	switch data[offset] {
	case 0:
		end := offset + 1 + numGlyphs
		if end > len(data) {
			return nil, fmt.Errorf("truncated CFF FDSelect format 0")
		}
		return data[offset:end], nil
	case 3:
		if offset+3 > len(data) {
			return nil, fmt.Errorf("truncated CFF FDSelect format 3 header")
		}
		nRanges := int(binary.BigEndian.Uint16(data[offset+1:]))
		end := offset + 3 + nRanges*3 + 2
		if end > len(data) {
			return nil, fmt.Errorf("truncated CFF FDSelect format 3")
		}
		return data[offset:end], nil
	default:
		return nil, fmt.Errorf("unsupported CFF FDSelect format %d", data[offset])
	}
}

// encodedCFFIndexSize 计算指定条目长度切片编码为CFF INDEX后的精确字节数
// 入参: lens 各条目字节长度
// 返回: int INDEX总字节长度, error 数量或偏移溢出错误
func encodedCFFIndexSize(lens []int) (int, error) {
	if len(lens) == 0 {
		return 2, nil
	}
	if len(lens) > 0xFFFF {
		return 0, fmt.Errorf("CFF INDEX item count %d exceeds 65535", len(lens))
	}
	var total uint64
	for _, n := range lens {
		if n < 0 {
			return 0, fmt.Errorf("negative CFF INDEX item size")
		}
		total += uint64(n)
		if total > 0xFFFFFFFF-1 {
			return 0, fmt.Errorf("CFF INDEX offset exceeds uint32 limit")
		}
	}
	offSize := cffOffSize(1 + total)
	size := 3 + uint64(len(lens)+1)*uint64(offSize) + total
	if size > uint64(int(^uint(0)>>1)) {
		return 0, fmt.Errorf("CFF INDEX size exceeds platform limit")
	}
	return int(size), nil
}

// encodeCFFIndex 将字节条目切片编码为紧凑的CFF INDEX结构
// 入参: items 条目切片
// 返回: []byte 编码后的INDEX字节, error 数量或偏移溢出错误
func encodeCFFIndex(items [][]byte) ([]byte, error) {
	count := len(items)
	if count == 0 {
		return []byte{0, 0}, nil
	}
	if count > 0xFFFF {
		return nil, fmt.Errorf("CFF INDEX item count %d exceeds 65535", count)
	}
	var total uint64
	for _, item := range items {
		total += uint64(len(item))
		if total > 0xFFFFFFFF-1 {
			return nil, fmt.Errorf("CFF INDEX offset exceeds uint32 limit")
		}
	}
	offSize := cffOffSize(1 + total)
	size := 3 + uint64(count+1)*uint64(offSize) + total
	if size > uint64(int(^uint(0)>>1)) {
		return nil, fmt.Errorf("CFF INDEX size exceeds platform limit")
	}
	out := make([]byte, int(size))
	binary.BigEndian.PutUint16(out[0:], uint16(count))
	out[2] = byte(offSize)
	off := uint64(1)
	pos := 3
	writeOff := func(v uint64) {
		for k := offSize - 1; k >= 0; k-- {
			out[pos] = byte(v >> (uint(k) * 8))
			pos++
		}
	}
	writeOff(off)
	for _, item := range items {
		off += uint64(len(item))
		writeOff(off)
	}
	for _, item := range items {
		pos += copy(out[pos:], item)
	}
	return out, nil
}

// cffOffSize 返回表示指定最大1基偏移值所需的最小字节数(1..4)
// 入参: maxOff 最大偏移值
// 返回: int 偏移字段字节宽度
func cffOffSize(maxOff uint64) int {
	switch {
	case maxOff <= 0xFF:
		return 1
	case maxOff <= 0xFFFF:
		return 2
	case maxOff <= 0xFFFFFF:
		return 3
	default:
		return 4
	}
}

// appendCFFDictInt32 以固定5字节int32格式向CFF DICT缓冲区追加整数操作数
// 入参: dst 目标切片, v 整数值
// 返回: []byte 追加后的切片
func appendCFFDictInt32(dst []byte, v int) []byte {
	var b [5]byte
	b[0] = 29
	binary.BigEndian.PutUint32(b[1:], uint32(int32(v)))
	return append(dst, b[:]...)
}
