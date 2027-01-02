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
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	basefont "github.com/xiaoqidun/pdfgo/internal/base/font"
)

// compactTrueType 裁剪静态TrueType轮廓、压缩尾部未用hmtx/loca冗余并移除失效点阵与辅助表，保留字形依赖与提示
// 入参: ctx 取消上下文, data 字体程序, glyphs 可寻址字形
// 返回: []byte 更小的程序或原文, error 取消错误
func compactTrueType(ctx context.Context, data []byte, glyphs []uint16) ([]byte, error) {
	if len(data) < 12 || (binary.BigEndian.Uint32(data) != 0x10000 && string(data[:4]) != "true") {
		return data, nil
	}
	n := int(binary.BigEndian.Uint16(data[4:]))
	if n == 0 || n > (len(data)-12)/16 {
		return data, nil
	}
	tables := make(map[string][]byte, n)
	for i := 0; i < n; i++ {
		record := data[12+i*16:]
		tag := string(record[:4])
		if _, exists := tables[tag]; exists {
			return data, nil
		}
		switch tag {
		case "CFF ", "CFF2", "SVG ", "COLR", "CPAL", "sbix", "CBDT", "CBLC", "fvar", "gvar", "avar", "cvar", "HVAR", "MVAR", "VVAR", "bloc", "bdat":
			return data, nil
		}
		offset := uint64(binary.BigEndian.Uint32(record[8:]))
		length := uint64(binary.BigEndian.Uint32(record[12:]))
		if offset > uint64(len(data)) || length > uint64(len(data))-offset {
			return data, nil
		}
		tables[tag] = data[offset : offset+length]
	}
	head, maxp, loca, glyf := tables["head"], tables["maxp"], tables["loca"], tables["glyf"]
	if os2 := tables["OS/2"]; len(os2) >= 10 && binary.BigEndian.Uint16(os2[8:])&0x100 != 0 {
		return data, nil
	}
	if len(head) < 54 || len(maxp) < 6 || loca == nil || glyf == nil {
		return data, nil
	}
	count := int(binary.BigEndian.Uint16(maxp[4:]))
	format := binary.BigEndian.Uint16(head[50:])
	if count == 0 || format > 1 || len(loca) < (count+1)*(2+int(format)*2) {
		return data, nil
	}
	offsets := make([]int, count+1)
	for i := range offsets {
		if format == 0 {
			offsets[i] = int(binary.BigEndian.Uint16(loca[2*i:])) * 2
		} else {
			u := uint64(binary.BigEndian.Uint32(loca[4*i:]))
			if u > uint64(len(glyf)) {
				return data, nil
			}
			offsets[i] = int(u)
		}
		if offsets[i] > len(glyf) || i > 0 && offsets[i] < offsets[i-1] {
			return data, nil
		}
	}
	keep := make([]bool, count)
	queue := append([]uint16{0}, glyphs...)
	maxKeep := 0
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := int(queue[len(queue)-1])
		queue = queue[:len(queue)-1]
		if id >= count {
			return data, nil
		}
		if keep[id] {
			continue
		}
		keep[id] = true
		if id > maxKeep {
			maxKeep = id
		}
		g := glyf[offsets[id]:offsets[id+1]]
		if len(g) == 0 {
			continue
		}
		if len(g) < 10 {
			return data, nil
		}
		if int16(binary.BigEndian.Uint16(g)) >= 0 {
			continue
		}
		for pos := 10; ; {
			if pos+4 > len(g) {
				return data, nil
			}
			flags := binary.BigEndian.Uint16(g[pos:])
			child := binary.BigEndian.Uint16(g[pos+2:])
			queue = append(queue, child)
			pos += 4
			if flags&1 != 0 {
				pos += 4
			} else {
				pos += 2
			}
			if flags&8 != 0 {
				pos += 2
			}
			if flags&64 != 0 {
				pos += 4
			}
			if flags&128 != 0 {
				pos += 8
			}
			if pos > len(g) {
				return data, nil
			}
			if flags&32 == 0 {
				break
			}
		}
	}
	canTruncateTail := maxKeep+1 < count
	if canTruncateTail {
		for tag, table := range tables {
			switch tag {
			case "head", "hhea", "hmtx", "maxp", "loca", "glyf", "cvt ", "fpgm", "prep", "gasp", "name", "OS/2",
				"DSIG", "EBDT", "EBLC", "EBSC", "hdmx", "LTSH", "VDMX", "JSTF", "MERG", "PCLT", "FFTM":
			case "post":
				if len(table) > 0 && (len(table) < 4 || binary.BigEndian.Uint32(table) != 0x00030000) {
					canTruncateTail = false
				}
			default:
				canTruncateTail = false
			}
			if !canTruncateTail {
				break
			}
		}
	}
	outCount := count
	if canTruncateTail {
		outCount = maxKeep + 1
	}
	var compact []byte
	newOffsets := make([]int, outCount+1)
	for id := 0; id <= outCount; id++ {
		newOffsets[id] = len(compact)
		if id < outCount && keep[id] {
			compact = append(compact, glyf[offsets[id]:offsets[id+1]]...)
			if len(compact)%2 != 0 {
				compact = append(compact, 0)
			}
		}
	}
	if len(compact) == 0 {
		return data, nil
	}
	newFormat := uint16(1)
	if len(compact) <= 0x1fffe {
		newFormat = 0
	}
	locations := make([]byte, 0, (outCount+1)*(2+int(newFormat)*2))
	for _, off := range newOffsets {
		if newFormat == 0 {
			locations = binary.BigEndian.AppendUint16(locations, uint16(off/2))
		} else {
			locations = binary.BigEndian.AppendUint32(locations, uint32(off))
		}
	}
	tables["glyf"], tables["loca"] = compact, locations
	if outCount != count {
		tables["maxp"] = bytes.Clone(maxp)
		binary.BigEndian.PutUint16(tables["maxp"][4:], uint16(outCount))
	}
	if hhea, hmtx := tables["hhea"], tables["hmtx"]; len(hhea) >= 36 && len(hmtx) > 0 {
		origMetrics := int(binary.BigEndian.Uint16(hhea[34:]))
		if origMetrics > 0 && origMetrics <= count && len(hmtx) >= origMetrics*4+(count-origMetrics)*2 {
			adv := make([]uint16, outCount)
			lsb := make([]int16, outCount)
			lastAdv := binary.BigEndian.Uint16(hmtx[(origMetrics-1)*4:])
			for id := 0; id < outCount; id++ {
				if id < origMetrics {
					adv[id] = binary.BigEndian.Uint16(hmtx[id*4:])
					lsb[id] = int16(binary.BigEndian.Uint16(hmtx[id*4+2:]))
				} else {
					adv[id] = lastAdv
					lsb[id] = int16(binary.BigEndian.Uint16(hmtx[origMetrics*4+(id-origMetrics)*2:]))
				}
				if !keep[id] {
					lsb[id] = 0
				}
			}
			tailAdv := adv[maxKeep]
			for id := maxKeep + 1; id < outCount; id++ {
				adv[id] = tailAdv
			}
			newMetrics := outCount
			for newMetrics > 1 && adv[newMetrics-1] == adv[newMetrics-2] {
				newMetrics--
			}
			newHMTX := make([]byte, newMetrics*4+(outCount-newMetrics)*2)
			for id := 0; id < newMetrics; id++ {
				binary.BigEndian.PutUint16(newHMTX[id*4:], adv[id])
				binary.BigEndian.PutUint16(newHMTX[id*4+2:], uint16(lsb[id]))
			}
			for id := newMetrics; id < outCount; id++ {
				binary.BigEndian.PutUint16(newHMTX[newMetrics*4+(id-newMetrics)*2:], uint16(lsb[id]))
			}
			if len(newHMTX) < len(hmtx) || outCount != count {
				tables["hmtx"] = newHMTX
				tables["hhea"] = bytes.Clone(hhea)
				binary.BigEndian.PutUint16(tables["hhea"][34:], uint16(newMetrics))
			}
		}
	}
	tables["head"] = bytes.Clone(head)
	binary.BigEndian.PutUint16(tables["head"][50:], newFormat)
	clear(tables["head"][8:12])
	for _, tag := range []string{"DSIG", "EBDT", "EBLC", "EBSC", "hdmx", "LTSH", "VDMX", "JSTF", "MERG", "PCLT", "FFTM"} {
		delete(tables, tag)
	}
	tableCount := len(tables)
	entrySelector := 0
	for 1<<(entrySelector+1) <= tableCount {
		entrySelector++
	}
	searchRange := 1 << (entrySelector + 4)
	rangeShift := tableCount*16 - searchRange
	sortedTags := slices.Sorted(maps.Keys(tables))
	headerLen := 12 + tableCount*16
	totalLen := headerLen
	for _, tag := range sortedTags {
		totalLen += (len(tables[tag]) + 3) &^ 3
	}
	out := make([]byte, totalLen)
	copy(out[:4], data[:4])
	binary.BigEndian.PutUint16(out[4:], uint16(tableCount))
	binary.BigEndian.PutUint16(out[6:], uint16(searchRange))
	binary.BigEndian.PutUint16(out[8:], uint16(entrySelector))
	binary.BigEndian.PutUint16(out[10:], uint16(rangeShift))
	headOffset := 0
	cursor := headerLen
	for i, tag := range sortedTags {
		payload := tables[tag]
		offset := cursor
		copy(out[offset:], payload)
		padded := (len(payload) + 3) &^ 3
		record := out[12+i*16:]
		copy(record[:4], tag)
		binary.BigEndian.PutUint32(record[4:], fontChecksum(out[offset:offset+padded]))
		binary.BigEndian.PutUint32(record[8:], uint32(offset))
		binary.BigEndian.PutUint32(record[12:], uint32(len(payload)))
		if tag == "head" {
			headOffset = offset
		}
		cursor += padded
	}
	binary.BigEndian.PutUint32(out[headOffset+8:], 0xb1b0afba-fontChecksum(out))
	if len(out) >= len(data) {
		return data, ctx.Err()
	}
	return out, ctx.Err()
}

// compactCFF 调用basefont.SubsetCFF对裸CFF或OpenType CFF字体执行字形与子程序子集化
// 对于CID-keyed CFF自动经Charset将CID转换为CharStrings GID后裁剪，保持原GID不变
// 入参: ctx 取消上下文, data 源CFF或OTF字节, glyphs 已使用的CID或GID列表, isCID 是否按CID寻址
// 返回: []byte 更小的子集程序或原文, error 取消错误
func compactCFF(ctx context.Context, data []byte, glyphs []uint16, isCID bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) < 4 {
		return data, nil
	}
	var cffBytes []byte
	if data[0] == 1 {
		cffBytes = data
	} else if len(data) >= 12 && string(data[:4]) == "OTTO" {
		n := int(binary.BigEndian.Uint16(data[4:]))
		if n == 0 || n > (len(data)-12)/16 {
			return data, nil
		}
		for i := 0; i < n; i++ {
			tag := string(data[12+i*16 : 16+i*16])
			switch tag {
			case "COLR", "CPAL", "SVG ", "fvar", "CFF2", "sbix", "CBDT", "CBLC", "gvar", "avar", "cvar", "HVAR", "MVAR", "VVAR", "bloc", "bdat":
				return data, nil
			}
		}
		if os2, err := fontTable(data, "OS/2"); err == nil && len(os2) >= 10 && binary.BigEndian.Uint16(os2[8:])&0x100 != 0 {
			return data, nil
		}
		table, err := fontTable(data, "CFF ")
		if err != nil || len(table) < 4 {
			return data, nil
		}
		cffBytes = table
	} else {
		return data, nil
	}
	gids := glyphs
	if isCID {
		dict, _, chars, err := cffFontData(ctx, cffBytes)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return data, nil
		}
		if _, hasROS := dict[1230]; hasROS {
			charset, err := cffCharset(ctx, cffBytes, dict, len(chars))
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return data, nil
			}
			cidToGID := make(map[uint16]uint16, len(charset))
			for gid, cid := range charset {
				cidToGID[cid] = uint16(gid)
			}
			mapped := make([]uint16, 0, len(glyphs)+1)
			mapped = append(mapped, 0)
			for _, cid := range glyphs {
				if gid, ok := cidToGID[cid]; ok {
					mapped = append(mapped, gid)
				}
			}
			gids = mapped
		}
	}
	sub, err := basefont.SubsetCFF(data, 0, gids)
	if err != nil || len(sub) >= len(data) {
		return data, ctx.Err()
	}
	return sub, ctx.Err()
}

// fontChecksum 计算四字节对齐的SFNT校验和
// 入参: data 已补齐的数据
// 返回: uint32 校验和
func fontChecksum(data []byte) uint32 {
	var sum uint32
	for i := 0; i+4 <= len(data); i += 4 {
		sum += binary.BigEndian.Uint32(data[i:])
	}
	return sum
}

// optimizationFontUpdates 准备更小的字体程序及稳定子集标识，支持有界并行并限制累计输出缓存
// 入参: ctx 取消上下文, glyphs 字体用字, cached 原有缓存, workers 并行度
// 返回: map[Reference]*Stream 字体输出, map[Reference]string 子集标识, error 读取错误
func (r *Reader) optimizationFontUpdates(ctx context.Context, glyphs map[Reference][]uint16, cached map[Reference]bool, workers int) (map[Reference]*Stream, map[Reference]string, error) {
	updates := make(map[Reference]*Stream)
	tags := make(map[Reference]string)
	if len(glyphs) == 0 {
		return updates, tags, ctx.Err()
	}
	fontRefs := slices.SortedFunc(maps.Keys(glyphs), func(a, b Reference) int {
		if a.Number < b.Number {
			return -1
		}
		if a.Number > b.Number {
			return 1
		}
		return 0
	})
	type fontResult struct {
		orig *Stream
		out  *Stream
		err  error
	}
	results := make([]fontResult, len(fontRefs))
	if workers <= 1 || len(fontRefs) == 1 {
		for idx, ref := range fontRefs {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			value, err := r.Object(ref)
			if !cached[ref] {
				r.cache.delete(ref)
			}
			if err != nil {
				return nil, nil, err
			}
			stream, ok := value.(*Stream)
			if !ok {
				continue
			}
			out, err := r.optimizeFontStream(ctx, stream, glyphs[ref])
			if err != nil {
				return nil, nil, err
			}
			results[idx] = fontResult{orig: stream, out: out}
		}
	} else {
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var firstErrOnce sync.Once
		var firstErr error
		jobs := make(chan int, len(fontRefs))
		for idx := range fontRefs {
			jobs <- idx
		}
		close(jobs)
		count := min(workers, len(fontRefs))
		sharedWarning := syncWarning(r.warning)
		wasShared := false
		wasUnshared := false
		if r.cache != nil {
			wasUnshared = r.cache.unshared.Swap(false)
			wasShared = r.cache.shared.Swap(true)
		}
		r.ensureShared()
		var wg sync.WaitGroup
		wg.Add(count)
		for range count {
			wr := r.workerReader(sharedWarning)
			go func() {
				defer wg.Done()
				defer wr.clearSecurityKey()
				for idx := range jobs {
					if err := workCtx.Err(); err != nil {
						results[idx].err = err
						continue
					}
					ref := fontRefs[idx]
					value, err := wr.Object(ref)
					if err != nil {
						results[idx].err = err
						if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
							firstErrOnce.Do(func() { firstErr = err })
						}
						cancel()
						continue
					}
					stream, ok := value.(*Stream)
					if !ok {
						continue
					}
					out, err := wr.optimizeFontStream(workCtx, stream, glyphs[ref])
					if err != nil {
						results[idx].err = err
						if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
							firstErrOnce.Do(func() { firstErr = err })
						}
						cancel()
						continue
					}
					results[idx] = fontResult{orig: stream, out: out}
				}
			}()
		}
		wg.Wait()
		if r.cache != nil && !wasShared {
			r.cache.shared.Store(false)
			if wasUnshared {
				r.cache.unshared.Store(true)
			}
		}
		for _, res := range results {
			if res.err != nil {
				if errors.Is(res.err, context.Canceled) && ctx.Err() == nil && firstErr != nil {
					return nil, nil, firstErr
				}
				return nil, nil, res.err
			}
		}
	}
	for idx, ref := range fontRefs {
		res := results[idx]
		if res.out == nil || res.out == res.orig {
			continue
		}
		updates[ref] = res.out
		hash := sha256.Sum256(res.out.Data)
		var tag [6]byte
		for i := range tag {
			tag[i] = 'A' + hash[i]%26
		}
		tags[ref] = string(tag[:]) + "+"
	}
	return updates, tags, ctx.Err()
}

// optimizedFontNames 按写时复制同步字体和描述符中的子集名称，不改资源键、字符映射及文本内容
// 入参: value 输出对象, tags 子集标识, aliases 合并引用
// 返回: Object 输出对象
func (r *Reader) optimizedFontNames(value Object, tags map[Reference]string, aliases map[Reference]Reference) Object {
	if len(tags) == 0 {
		return value
	}
	result, _ := r.optimizedFontNamesCOW(value, tags, aliases, nil)
	return result
}

// optimizedFontNamesCOW 递归改写子集字体名称，仅当当前节点或子树实际变更时才克隆容器并通过活动指针集防循环引用
// 入参: value 输出对象, tags 子集标识, aliases 合并引用, active 活动容器集合
// 返回: Object 输出对象, bool 是否发生变更
func (r *Reader) optimizedFontNamesCOW(value Object, tags map[Reference]string, aliases map[Reference]Reference, active map[objectHashNode]struct{}) (Object, bool) {
	switch v := value.(type) {
	case Array:
		if len(v) > 0 {
			key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
			if _, seen := active[key]; seen {
				return value, false
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		var out Array
		for i, item := range v {
			updated, changed := r.optimizedFontNamesCOW(item, tags, aliases, active)
			if changed {
				if out == nil {
					out = slices.Clone(v)
				}
				out[i] = updated
			}
		}
		if out != nil {
			return out, true
		}
		return value, false
	case *Stream:
		updated, changed := r.optimizedFontNamesCOW(v.Dictionary, tags, aliases, active)
		if !changed {
			return value, false
		}
		out := *v
		out.Dictionary = updated.(Dictionary)
		return &out, true
	case Dictionary:
		if len(v) > 0 {
			key := objectHashNode{ptr: dictPointer(v), kind: 2}
			if _, seen := active[key]; seen {
				return value, false
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		var out Dictionary
		for key, item := range v {
			updated, changed := r.optimizedFontNamesCOW(item, tags, aliases, active)
			if changed {
				if out == nil {
					out = maps.Clone(v)
				}
				out[key] = updated
			}
		}
		if v["BaseFont"] != nil || v["FontName"] != nil {
			font := v
			if subtype, err := r.Resolve(v["Subtype"]); err == nil && subtype == Name("Type0") {
				resolved, err := r.Resolve(v["DescendantFonts"])
				if a, ok := resolved.(Array); err == nil && ok && len(a) == 1 {
					resolved, err = r.Resolve(a[0])
					if d, ok := resolved.(Dictionary); err == nil && ok {
						font = d
					}
				}
			}
			descriptor := font
			if font["FontDescriptor"] != nil {
				if resolved, err := r.Resolve(font["FontDescriptor"]); err == nil {
					if d, ok := resolved.(Dictionary); ok {
						descriptor = d
					}
				}
			}
			ref, ok := descriptor["FontFile2"].(Reference)
			if !ok {
				ref, _ = descriptor["FontFile3"].(Reference)
			}
			if canonical, ok := aliases[ref]; ok {
				ref = canonical
			}
			if tag := tags[ref]; tag != "" {
				for _, key := range []Name{"BaseFont", "FontName"} {
					if v[key] == nil {
						continue
					}
					resolvedName, err := r.Resolve(v[key])
					if err != nil {
						continue
					}
					if name, ok := resolvedName.(Name); ok {
						text := string(name)
						if len(text) > 7 && text[6] == '+' && strings.Trim(text[:6], "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
							text = text[7:]
						}
						renamed := Name(tag + text)
						if renamed != name {
							if out == nil {
								out = maps.Clone(v)
							}
							out[key] = renamed
						}
					}
				}
			}
		}
		if out != nil {
			return out, true
		}
		return value, false
	}
	return value, false
}

// resolveOptimizationObject 解析间接引用链并检测循环引用，按需复用元数据且不污染原有对象缓存
// 入参: value PDF对象, metadata 对象属性映射(可为nil), cached 原有缓存集合
// 返回: Object 解析后的对象, Reference 最后解析的间接引用, error 循环引用或读取错误
func (r *Reader) resolveOptimizationObject(value Object, metadata map[Reference]Object, cached map[Reference]bool) (Object, Reference, error) {
	seen := make(map[Reference]bool)
	var lastRef Reference
	for {
		ref, ok := value.(Reference)
		if !ok {
			return value, lastRef, nil
		}
		if seen[ref] {
			return nil, Reference{}, fmt.Errorf("cyclic indirect reference")
		}
		seen[ref] = true
		lastRef = ref
		if metadata != nil {
			if entry, ok := metadata[ref]; ok {
				value = entry
				continue
			}
		}
		var err error
		value, err = r.Object(ref)
		if !cached[ref] {
			r.cache.delete(ref)
		}
		if err != nil {
			return nil, Reference{}, err
		}
	}
}

// classifyType0Font 判断Type0字体及其后代是否为Identity收集目标或Stream映射字体，支持CIDFontType2与CIDFontType0(CFF/OpenType)
// 入参: type0 Type0字体字典, desc 后代CIDFont字典, metadata 对象属性, cached 原有缓存
// 返回: isIdentity 是否按Identity收集, isStream 是否为CIDToGIDMap流, ok 结构及引用是否有效
func (r *Reader) classifyType0Font(type0, desc Dictionary, metadata map[Reference]Object, cached map[Reference]bool) (isIdentity, isStream, ok bool) {
	subtype, _, err := r.resolveOptimizationObject(desc["Subtype"], metadata, cached)
	if err != nil || (subtype != Name("CIDFontType2") && subtype != Name("CIDFontType0")) {
		return false, false, false
	}
	encoding, _, err := r.resolveOptimizationObject(type0["Encoding"], metadata, cached)
	if err != nil {
		return false, false, false
	}
	mapping, _, err := r.resolveOptimizationObject(desc["CIDToGIDMap"], nil, cached)
	if err != nil {
		return false, false, false
	}
	if subtype == Name("CIDFontType0") {
		if (mapping == nil || mapping == Name("Identity")) && (encoding == Name("Identity-H") || encoding == Name("Identity-V")) {
			return true, false, true
		}
		return false, false, false
	}
	if _, ok := mapping.(*Stream); ok {
		return false, true, true
	}
	if (mapping == nil || mapping == Name("Identity")) && (encoding == Name("Identity-H") || encoding == Name("Identity-V")) {
		return true, false, true
	}
	return false, false, false
}

// fontDescriptorProgramRef 返回字体描述符中可子集化的内嵌程序引用（FontFile2或合规CFF/OpenType FontFile3）
// 入参: dict 字体字典, metadata 对象属性, cached 原有缓存
// 返回: Reference 程序流引用, Name 字段名, Name 流子类型, bool 是否匹配
func (r *Reader) fontDescriptorProgramRef(dict Dictionary, metadata map[Reference]Object, cached map[Reference]bool) (Reference, Name, Name, bool) {
	descriptor, _, err := r.resolveOptimizationObject(dict["FontDescriptor"], metadata, cached)
	if err != nil {
		return Reference{}, "", "", false
	}
	descDict, ok := descriptor.(Dictionary)
	if !ok {
		return Reference{}, "", "", false
	}
	if ref, ok := descDict["FontFile2"].(Reference); ok {
		return ref, "FontFile2", "", true
	}
	if ref, ok := descDict["FontFile3"].(Reference); ok {
		subObj, _, serr := r.resolveOptimizationObject(ref, metadata, cached)
		if serr != nil {
			return Reference{}, "", "", false
		}
		var subDict Dictionary
		switch v := subObj.(type) {
		case Dictionary:
			subDict = v
		case *Stream:
			if v != nil {
				subDict = v.Dictionary
			}
		}
		if subDict == nil {
			return Reference{}, "", "", false
		}
		subVal, _, serr := r.resolveOptimizationObject(subDict["Subtype"], metadata, cached)
		if serr != nil {
			return Reference{}, "", "", false
		}
		subName, ok := subVal.(Name)
		if ok && (subName == "CIDFontType0C" || subName == "OpenType" || subName == "Type1C") {
			return ref, "FontFile3", subName, true
		}
	}
	return Reference{}, "", "", false
}

// type1CCodeToGID 解析Type1C字体字典的Encoding/Differences与内嵌CFF表建立单字节字符码到GID映射
// 入参: ctx 取消上下文, dict Type1字体字典, fontRef FontFile3流引用, metadata 对象属性, cached 原有缓存
// 返回: [256]uint16 字符码到GID映射, [256]bool 有效位图, bool 是否成功解析
func (r *Reader) type1CCodeToGID(ctx context.Context, dict Dictionary, fontRef Reference, metadata map[Reference]Object, cached map[Reference]bool) ([256]uint16, [256]bool, bool) {
	var codeGID [256]uint16
	var valid [256]bool
	var encName Name
	var diffs map[uint32]string
	if dict["Encoding"] != nil {
		encVal, _, err := r.resolveOptimizationObject(dict["Encoding"], metadata, cached)
		if err != nil {
			return codeGID, valid, false
		}
		switch v := encVal.(type) {
		case Name:
			encName = v
		case Dictionary:
			if v["BaseEncoding"] != nil {
				baseVal, _, err := r.resolveOptimizationObject(v["BaseEncoding"], metadata, cached)
				if err != nil {
					return codeGID, valid, false
				}
				if bn, ok := baseVal.(Name); ok {
					encName = bn
				} else if baseVal != nil {
					return codeGID, valid, false
				}
			}
			if v["Differences"] != nil {
				arrVal, _, err := r.resolveOptimizationObject(v["Differences"], metadata, cached)
				if err != nil {
					return codeGID, valid, false
				}
				arr, ok := arrVal.(Array)
				if !ok {
					return codeGID, valid, false
				}
				diffs = make(map[uint32]string)
				code := 256
				for _, item := range arr {
					resolved, _, err := r.resolveOptimizationObject(item, metadata, cached)
					if err != nil {
						return codeGID, valid, false
					}
					switch entry := resolved.(type) {
					case Integer:
						if entry < 0 || entry > 255 {
							return codeGID, valid, false
						}
						code = int(entry)
					case Name:
						if code > 255 {
							return codeGID, valid, false
						}
						diffs[uint32(code)] = string(entry)
						code++
					default:
						return codeGID, valid, false
					}
				}
			}
		default:
			if encVal != nil {
				return codeGID, valid, false
			}
		}
	}
	obj, err := r.Object(fontRef)
	if !cached[fontRef] {
		r.cache.delete(fontRef)
	}
	if err != nil {
		return codeGID, valid, false
	}
	stream, ok := obj.(*Stream)
	if !ok {
		return codeGID, valid, false
	}
	raw, err := r.optimizationFontData(ctx, stream)
	if err != nil {
		return codeGID, valid, false
	}
	mapping, _, err := cffFontMappingWithGlyphMap(ctx, raw, false, encName, diffs, Name("Type1C"), nil)
	if err != nil {
		return codeGID, valid, false
	}
	for code, gid := range mapping {
		if code < 256 {
			codeGID[code] = gid
			valid[code] = true
		}
	}
	return codeGID, valid, true
}

// optimizationFontGlyphs 收集CID字体(TrueType/CFF/OpenType)与Type1C字体的可寻址及内容流用字，合并共享程序，异常时保守跳过
// 入参: ctx 取消上下文, metadata 对象属性, cached 原有缓存
// 返回: map[Reference][]uint16 字体程序用字, error 读取或取消错误
func (r *Reader) optimizationFontGlyphs(ctx context.Context, metadata map[Reference]Object, cached map[Reference]bool) (map[Reference][]uint16, error) {
	used := make(map[Reference]map[uint16]bool)
	unsafe := make(map[Reference]bool)
	other := make(map[Reference]bool)
	identityFonts := make(map[Reference]bool)
	type1CFonts := make(map[Reference]bool)
	claimedCID := make(map[Reference]bool)
	needAppearances := false
	resolve := func(value Object, stream bool) (Object, error) {
		var meta map[Reference]Object
		if !stream {
			meta = metadata
		}
		obj, _, err := r.resolveOptimizationObject(value, meta, cached)
		return obj, err
	}
	fontFileRef := func(dict Dictionary) (Reference, bool) {
		ref, _, _, ok := r.fontDescriptorProgramRef(dict, metadata, cached)
		return ref, ok
	}
	var scanType0Active map[objectHashNode]struct{}
	var scanType0 func(Object)
	scanType0 = func(value Object) {
		switch v := value.(type) {
		case Array:
			if len(v) > 0 {
				key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
				if _, seen := scanType0Active[key]; seen {
					return
				}
				if scanType0Active == nil {
					scanType0Active = make(map[objectHashNode]struct{}, 8)
				}
				scanType0Active[key] = struct{}{}
				defer delete(scanType0Active, key)
			}
			for _, item := range v {
				scanType0(item)
			}
		case *Stream:
			scanType0(v.Dictionary)
		case Dictionary:
			if len(v) > 0 {
				key := objectHashNode{ptr: dictPointer(v), kind: 2}
				if _, seen := scanType0Active[key]; seen {
					return
				}
				if scanType0Active == nil {
					scanType0Active = make(map[objectHashNode]struct{}, 8)
				}
				scanType0Active[key] = struct{}{}
				defer delete(scanType0Active, key)
			}
			if v["NeedAppearances"] != nil {
				if na, err := resolve(v["NeedAppearances"], false); err != nil || na == Boolean(true) {
					needAppearances = true
				}
			}
			if v["DR"] != nil {
				if drVal, err := resolve(v["DR"], false); err == nil {
					if drDict, ok := drVal.(Dictionary); ok {
						_ = r.markResourceFontsUnsafe(drDict, metadata, cached, unsafe)
					}
				}
			}
			if subtype, err := resolve(v["Subtype"], false); err == nil {
				if subtype == Name("Type0") {
					if arrVal, err := resolve(v["DescendantFonts"], false); err == nil {
						if arr, ok := arrVal.(Array); ok && len(arr) == 1 {
							descRef, isRef := arr[0].(Reference)
							if descVal, err := resolve(arr[0], false); err == nil {
								if descDict, ok := descVal.(Dictionary); ok {
									if fontRef, keyName, fileSub, ok := r.fontDescriptorProgramRef(descDict, metadata, cached); ok {
										if used[fontRef] == nil {
											used[fontRef] = map[uint16]bool{0: true}
										}
										if keyName == "FontFile3" && fileSub == "Type1C" {
											unsafe[fontRef] = true
										} else {
											isIdentity, isStream, valid := r.classifyType0Font(v, descDict, metadata, cached)
											if !valid {
												unsafe[fontRef] = true
											} else if isIdentity {
												identityFonts[fontRef] = true
												if isRef {
													claimedCID[descRef] = true
												}
											} else if !isStream {
												unsafe[fontRef] = true
											}
										}
									}
								}
							}
						}
					}
				} else if subtype == Name("Type1") {
					if fontRef, keyName, fileSub, ok := r.fontDescriptorProgramRef(v, metadata, cached); ok && keyName == "FontFile3" && fileSub == "Type1C" {
						if used[fontRef] == nil {
							used[fontRef] = map[uint16]bool{0: true}
						}
						type1CFonts[fontRef] = true
					}
				}
			}
			for _, item := range v {
				scanType0(item)
			}
		}
	}
	for _, value := range metadata {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		scanType0(value)
	}
	for ref := range type1CFonts {
		if identityFonts[ref] {
			unsafe[ref] = true
		}
	}
	var walkActive map[objectHashNode]struct{}
	var walk func(Object, bool)
	walk = func(value Object, skipClaimed bool) {
		switch v := value.(type) {
		case Reference:
			other[v] = true
		case Array:
			if len(v) > 0 {
				key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
				if _, seen := walkActive[key]; seen {
					return
				}
				if walkActive == nil {
					walkActive = make(map[objectHashNode]struct{}, 8)
				}
				walkActive[key] = struct{}{}
				defer delete(walkActive, key)
			}
			for _, item := range v {
				walk(item, false)
			}
		case *Stream:
			walk(v.Dictionary, false)
		case Dictionary:
			if len(v) > 0 {
				key := objectHashNode{ptr: dictPointer(v), kind: 2}
				if _, seen := walkActive[key]; seen {
					return
				}
				if walkActive == nil {
					walkActive = make(map[objectHashNode]struct{}, 8)
				}
				walkActive[key] = struct{}{}
				defer delete(walkActive, key)
			}
			if !skipClaimed {
				if ref, keyName, fileSub, ok := r.fontDescriptorProgramRef(v, metadata, cached); ok {
					if used[ref] == nil {
						used[ref] = map[uint16]bool{0: true}
					}
					subtype, subErr := resolve(v["Subtype"], false)
					if subErr == nil && subtype == Name("Type1") && keyName == "FontFile3" && fileSub == "Type1C" && type1CFonts[ref] {
					} else {
						mapping, err := resolve(v["CIDToGIDMap"], true)
						stream, ok := mapping.(*Stream)
						if subErr != nil || subtype != Name("CIDFontType2") || keyName != "FontFile2" || err != nil || !ok {
							unsafe[ref] = true
						} else {
							data, err := r.optimizationFontData(ctx, stream)
							if err != nil || len(data)%2 != 0 {
								unsafe[ref] = true
							} else {
								for i := 0; i < len(data); i += 2 {
									used[ref][binary.BigEndian.Uint16(data[i:])] = true
								}
							}
						}
					}
				}
			}
			subVal, subErr := resolve(v["Subtype"], false)
			inlineType0 := subErr == nil && subVal == Name("Type0")
			for key, item := range v {
				if key == "FontFile2" || key == "FontFile3" {
					continue
				}
				if inlineType0 && key == "DescendantFonts" {
					if arr, ok := item.(Array); ok && len(arr) == 1 {
						if _, isRef := arr[0].(Reference); !isRef {
							if descDict, ok := arr[0].(Dictionary); ok {
								if fontRef, ok := fontFileRef(descDict); ok && identityFonts[fontRef] && !unsafe[fontRef] {
									if isIdentity, _, valid := r.classifyType0Font(v, descDict, metadata, cached); valid && isIdentity {
										walk(descDict, true)
										continue
									}
								}
							}
						}
					}
				}
				walk(item, false)
			}
		}
	}
	for ref, value := range metadata {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		walk(value, claimedCID[ref])
	}
	if needAppearances {
		for ref := range identityFonts {
			unsafe[ref] = true
		}
		for ref := range type1CFonts {
			unsafe[ref] = true
		}
	}
	targets := make(map[Reference]bool)
	hasCandidate := false
	for ref := range used {
		if !unsafe[ref] && !other[ref] {
			hasCandidate = true
			if identityFonts[ref] || type1CFonts[ref] {
				targets[ref] = true
			}
		}
	}
	if len(targets) > 0 {
		if err := r.collectIdentityFontGlyphs(ctx, metadata, cached, targets, used, unsafe); err != nil {
			return nil, err
		}
	} else if hasCandidate {
		if err := r.protectAnnotationPageFonts(ctx, metadata, cached, used, unsafe); err != nil {
			return nil, err
		}
	}
	result := make(map[Reference][]uint16)
	for ref, glyphs := range used {
		if !unsafe[ref] && !other[ref] {
			result[ref] = slices.Sorted(maps.Keys(glyphs))
		}
	}
	return result, ctx.Err()
}

// markFontDescriptorUnsafe 将字体字典描述符中的FontFile2与FontFile3流引用标为不可裁剪
// 入参: dict 字体字典, metadata 对象属性, cached 原有缓存, unsafe 不安全集合
// 返回: error 描述符解析或引用结构异常错误
func (r *Reader) markFontDescriptorUnsafe(dict Dictionary, metadata map[Reference]Object, cached map[Reference]bool, unsafe map[Reference]bool) error {
	if dict["FontDescriptor"] == nil {
		return nil
	}
	fdVal, _, err := r.resolveOptimizationObject(dict["FontDescriptor"], metadata, cached)
	if err != nil {
		return err
	}
	if fdVal == nil {
		return nil
	}
	fdDict, ok := fdVal.(Dictionary)
	if !ok {
		return fmt.Errorf("invalid font descriptor")
	}
	for _, key := range []Name{"FontFile2", "FontFile3"} {
		if fdDict[key] != nil {
			ref, ok := fdDict[key].(Reference)
			if !ok {
				return fmt.Errorf("invalid font program reference")
			}
			unsafe[ref] = true
		}
	}
	return nil
}

// markFontObjectUnsafe 标记字体对象及其Type0后代中的全部FontFile2为不可裁剪
// 入参: value 字体对象, metadata 对象属性, cached 原有缓存, unsafe 不安全集合
// 返回: error 字体或后代结构解析异常错误
func (r *Reader) markFontObjectUnsafe(value Object, metadata map[Reference]Object, cached map[Reference]bool, unsafe map[Reference]bool) error {
	resolved, _, err := r.resolveOptimizationObject(value, metadata, cached)
	if err != nil {
		return err
	}
	if resolved == nil {
		return nil
	}
	dict, ok := resolved.(Dictionary)
	if !ok {
		return fmt.Errorf("invalid font resource")
	}
	firstErr := r.markFontDescriptorUnsafe(dict, metadata, cached, unsafe)
	record := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	subtype, _, err := r.resolveOptimizationObject(dict["Subtype"], metadata, cached)
	if err != nil {
		record(err)
		return firstErr
	}
	if subtype != Name("Type0") {
		return firstErr
	}
	arrVal, _, err := r.resolveOptimizationObject(dict["DescendantFonts"], metadata, cached)
	if err != nil {
		record(err)
		return firstErr
	}
	arr, ok := arrVal.(Array)
	if !ok {
		record(fmt.Errorf("invalid descendant fonts"))
		return firstErr
	}
	for _, item := range arr {
		descVal, _, err := r.resolveOptimizationObject(item, metadata, cached)
		if err != nil {
			record(err)
			continue
		}
		descDict, ok := descVal.(Dictionary)
		if !ok {
			record(fmt.Errorf("invalid descendant font"))
			continue
		}
		record(r.markFontDescriptorUnsafe(descDict, metadata, cached, unsafe))
	}
	return firstErr
}

// markResourceFontsUnsafe 将资源字典Font与ExtGState引用的全部FontFile2标为不可裁剪
// 入参: res 资源字典, metadata 对象属性, cached 原有缓存, unsafe 不安全集合
// 返回: error 资源字典或字体引用异常错误
func (r *Reader) markResourceFontsUnsafe(res Dictionary, metadata map[Reference]Object, cached map[Reference]bool, unsafe map[Reference]bool) error {
	if res == nil {
		return nil
	}
	var firstErr error
	record := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	if res["Font"] != nil {
		fontsVal, _, err := r.resolveOptimizationObject(res["Font"], metadata, cached)
		if err != nil {
			record(err)
		} else if fontsVal != nil {
			if fontsDict, ok := fontsVal.(Dictionary); !ok {
				record(fmt.Errorf("invalid font resources"))
			} else {
				for _, fontObj := range fontsDict {
					record(r.markFontObjectUnsafe(fontObj, metadata, cached, unsafe))
				}
			}
		}
	}
	if res["ExtGState"] == nil {
		return firstErr
	}
	gsVal, _, err := r.resolveOptimizationObject(res["ExtGState"], metadata, cached)
	if err != nil {
		record(err)
		return firstErr
	}
	if gsVal == nil {
		return firstErr
	}
	gsDict, ok := gsVal.(Dictionary)
	if !ok {
		record(fmt.Errorf("invalid graphics state resources"))
		return firstErr
	}
	for _, gsObj := range gsDict {
		stateVal, _, err := r.resolveOptimizationObject(gsObj, metadata, cached)
		if err != nil {
			record(err)
			continue
		}
		if stateVal == nil {
			continue
		}
		stateDict, ok := stateVal.(Dictionary)
		if !ok {
			record(fmt.Errorf("invalid graphics state"))
			continue
		}
		if stateDict["Font"] == nil {
			continue
		}
		fontArrVal, _, err := r.resolveOptimizationObject(stateDict["Font"], metadata, cached)
		if err != nil {
			record(err)
			continue
		}
		if fontArrVal == nil {
			continue
		}
		fontArr, ok := fontArrVal.(Array)
		if !ok {
			record(fmt.Errorf("invalid graphics state font"))
			continue
		}
		if len(fontArr) > 0 {
			record(r.markFontObjectUnsafe(fontArr[0], metadata, cached, unsafe))
		}
	}
	return firstErr
}

// annotHasText 判断注释文本字段是否非空
// 入参: value 注释文本对象, metadata 对象属性, cached 原有缓存
// 返回: bool 是否含非空文本, error 解析错误
func (r *Reader) annotHasText(value Object, metadata map[Reference]Object, cached map[Reference]bool) (bool, error) {
	if value == nil {
		return false, nil
	}
	resolved, _, err := r.resolveOptimizationObject(value, metadata, cached)
	if err != nil {
		return false, err
	}
	if resolved == nil {
		return false, nil
	}
	if s, ok := resolved.(String); ok && len(s) == 0 {
		return false, nil
	}
	return true, nil
}

// annotNeedsPageFonts 判断无正常外观的注释在合成外观时是否会使用页面资源字体
// 入参: annotDict 注释字典, metadata 对象属性, cached 原有缓存
// 返回: bool 是否依赖页面资源字体, error 解析错误
func (r *Reader) annotNeedsPageFonts(annotDict Dictionary, metadata map[Reference]Object, cached map[Reference]bool) (bool, error) {
	subtype, _, err := r.resolveOptimizationObject(annotDict["Subtype"], metadata, cached)
	if err != nil {
		return false, err
	}
	switch subtype {
	case Name("FreeText"):
	case Name("Line"):
		capVal, _, err := r.resolveOptimizationObject(annotDict["Cap"], metadata, cached)
		if err != nil {
			return false, err
		}
		if capVal != Boolean(true) {
			return false, nil
		}
	default:
		return false, nil
	}
	if has, err := r.annotHasText(annotDict["Contents"], metadata, cached); err != nil || has {
		return has, err
	}
	return r.annotHasText(annotDict["RC"], metadata, cached)
}

// annotHasNormalAP 判断注释是否携带有效的正常外观流
// 入参: annotDict 注释字典, metadata 对象属性, cached 原有缓存
// 返回: bool 是否含有效正常外观流, error 解析错误
func (r *Reader) annotHasNormalAP(annotDict Dictionary, metadata map[Reference]Object, cached map[Reference]bool) (bool, error) {
	if annotDict["AP"] == nil {
		return false, nil
	}
	apVal, _, err := r.resolveOptimizationObject(annotDict["AP"], metadata, cached)
	if err != nil {
		return false, err
	}
	apDict, ok := apVal.(Dictionary)
	if !ok || apDict["N"] == nil {
		return false, nil
	}
	entryVal, _, err := r.resolveOptimizationObject(apDict["N"], nil, cached)
	if err != nil {
		return false, err
	}
	switch v := entryVal.(type) {
	case *Stream:
		return true, nil
	case Dictionary:
		for _, stateEntry := range v {
			stateObj, _, err := r.resolveOptimizationObject(stateEntry, nil, cached)
			if err != nil {
				return false, err
			}
			if _, ok := stateObj.(*Stream); ok {
				return true, nil
			}
		}
	}
	return false, nil
}

// protectAnnotationPageFonts 在无Identity扫描目标时遍历页面注释并保护无正常外观注释引用的页面资源字体
// 入参: ctx 取消上下文, metadata 对象属性, cached 原有缓存, used 候选字体集合, unsafe 不安全集合
// 返回: error 仅返回取消错误，结构异常时保守保护全部候选字体
func (r *Reader) protectAnnotationPageFonts(ctx context.Context, metadata map[Reference]Object, cached map[Reference]bool, used map[Reference]map[uint16]bool, unsafe map[Reference]bool) error {
	cleanup := func() {
		r.cache.prune(cached)
	}
	defer cleanup()
	err := r.WalkPages(ctx, func(_ int, page *Page) error {
		defer cleanup()
		if page.Dictionary["Annots"] == nil {
			return nil
		}
		annotsVal, _, err := r.resolveOptimizationObject(page.Dictionary["Annots"], metadata, cached)
		if err != nil {
			return err
		}
		if annotsVal == nil {
			return nil
		}
		annots, ok := annotsVal.(Array)
		if !ok {
			return fmt.Errorf("invalid page annotations")
		}
		for _, item := range annots {
			annotVal, _, err := r.resolveOptimizationObject(item, metadata, cached)
			if err != nil {
				return err
			}
			annotDict, ok := annotVal.(Dictionary)
			if !ok {
				continue
			}
			needs, err := r.annotNeedsPageFonts(annotDict, metadata, cached)
			if err != nil {
				return err
			}
			if !needs {
				continue
			}
			hasNormalAP, err := r.annotHasNormalAP(annotDict, metadata, cached)
			if err != nil {
				return err
			}
			if !hasNormalAP {
				return r.markResourceFontsUnsafe(page.Resources, metadata, cached, unsafe)
			}
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		for ref := range used {
			unsafe[ref] = true
		}
	}
	return ctx.Err()
}

// collectIdentityFontGlyphs 扫描页面、表单、注释外观、图案与Type3内容流收集Identity字体的2字节CID字形
// 入参: ctx 取消上下文, metadata 对象属性, cached 原有缓存, targets 目标字体流集合, used 收集结果, unsafe 不安全集合
// 返回: error 仅返回取消错误，页面阶段异常保护全部候选字体，后续阶段异常保护目标字体
func (r *Reader) collectIdentityFontGlyphs(ctx context.Context, metadata map[Reference]Object, cached map[Reference]bool, targets map[Reference]bool, used map[Reference]map[uint16]bool, unsafe map[Reference]bool) error {
	cleanup := func() {
		r.cache.prune(cached)
	}
	defer cleanup()
	resolveMeta := func(value Object) (Object, error) {
		obj, _, err := r.resolveOptimizationObject(value, metadata, cached)
		return obj, err
	}
	type type1CMapCache struct {
		gid   [256]uint16
		valid [256]bool
		ok    bool
	}
	type1CCache := make(map[uintptr]*type1CMapCache)
	type fontState struct {
		ref     Reference
		type1C  *type1CMapCache
		unknown bool
	}
	resolveFontTarget := func(fontObj Object) (fontState, bool) {
		val, err := resolveMeta(fontObj)
		if err != nil {
			return fontState{}, false
		}
		dict, ok := val.(Dictionary)
		if !ok {
			return fontState{}, false
		}
		subtype, err := resolveMeta(dict["Subtype"])
		if err != nil {
			return fontState{}, false
		}
		if subtype == Name("Type1") {
			ref, keyName, fileSub, found := r.fontDescriptorProgramRef(dict, metadata, cached)
			if !found || keyName != "FontFile3" || fileSub != "Type1C" || !targets[ref] {
				return fontState{}, true
			}
			ptr := reflect.ValueOf(dict).Pointer()
			entry, cachedOK := type1CCache[ptr]
			if !cachedOK {
				g, v, ok := r.type1CCodeToGID(ctx, dict, ref, metadata, cached)
				entry = &type1CMapCache{gid: g, valid: v, ok: ok}
				type1CCache[ptr] = entry
			}
			if !entry.ok {
				unsafe[ref] = true
				return fontState{}, true
			}
			return fontState{ref: ref, type1C: entry}, true
		}
		if subtype != Name("Type0") {
			return fontState{}, true
		}
		arrVal, err := resolveMeta(dict["DescendantFonts"])
		if err != nil {
			return fontState{}, false
		}
		arr, ok := arrVal.(Array)
		if !ok || len(arr) != 1 {
			return fontState{}, true
		}
		descVal, err := resolveMeta(arr[0])
		if err != nil {
			return fontState{}, false
		}
		descDict, ok := descVal.(Dictionary)
		if !ok {
			return fontState{}, true
		}
		ref, _, _, found := r.fontDescriptorProgramRef(descDict, metadata, cached)
		if !found || !targets[ref] {
			return fontState{}, true
		}
		isIdentity, isStream, valid := r.classifyType0Font(dict, descDict, metadata, cached)
		if !valid {
			return fontState{}, false
		}
		if isIdentity {
			return fontState{ref: ref}, true
		}
		if isStream {
			return fontState{}, true
		}
		return fontState{}, false
	}
	type formVisitKey struct {
		form  Reference
		state fontState
	}
	type charProcVisitKey struct {
		proc Reference
		res  Reference
	}
	visitedForms := make(map[Reference]bool)
	visitedOwnForms := make(map[formVisitKey]bool)
	visitedCharProcs := make(map[charProcVisitKey]bool)
	visitedOwnType3 := make(map[Reference]bool)
	visitedOwnType3Ptr := make(map[uintptr]Dictionary)
	visitedType3Res := make(map[uintptr]Dictionary)
	visitedContextType3 := make(map[Reference]bool)
	visitedContextProcs := make(map[Reference]bool)
	activeProcs := make(map[Reference]bool)
	activeType3Dicts := make(map[uintptr]bool)
	activeForms := make(map[*Stream]bool)
	var scan func([]byte, Dictionary, fontState) error
	var scanResourcesType3 func(Dictionary) error
	var scanType3Dict func(Dictionary, Reference, Dictionary) error
	scanType3Dict = func(dict Dictionary, fontRef Reference, fallbackRes Dictionary) error {
		if fontRef.Number != 0 && visitedOwnType3[fontRef] {
			return nil
		}
		dictPtr := reflect.ValueOf(dict).Pointer()
		if dictPtr != 0 {
			if activeType3Dicts[dictPtr] {
				return nil
			}
			activeType3Dicts[dictPtr] = true
			defer delete(activeType3Dicts, dictPtr)
		}
		procsVal, err := resolveMeta(dict["CharProcs"])
		if err != nil {
			return err
		}
		procs, ok := procsVal.(Dictionary)
		if !ok {
			return nil
		}
		resDict := fallbackRes
		var resRef Reference
		resInline := false
		hasOwnRes := false
		if dict["Resources"] != nil {
			resVal, ref, err := r.resolveOptimizationObject(dict["Resources"], metadata, cached)
			if err != nil {
				return err
			}
			if resVal != nil {
				ownRes, ok := resVal.(Dictionary)
				if !ok {
					return fmt.Errorf("invalid type3 resources")
				}
				resDict = ownRes
				resRef = ref
				resInline = ref.Number == 0
				hasOwnRes = true
			}
		}
		if hasOwnRes {
			if fontRef.Number != 0 {
				visitedOwnType3[fontRef] = true
			} else if dictPtr != 0 {
				if _, seen := visitedOwnType3Ptr[dictPtr]; seen {
					return nil
				}
				visitedOwnType3Ptr[dictPtr] = dict
			}
		} else {
			if fallbackRes == nil && fontRef.Number != 0 && visitedContextType3[fontRef] {
				return nil
			}
			if fallbackRes != nil && fontRef.Number != 0 {
				visitedContextType3[fontRef] = true
			}
		}
		seenLocal := make(map[Reference]bool)
		for _, procObj := range procs {
			if err := ctx.Err(); err != nil {
				return err
			}
			objVal, procRef, err := r.resolveOptimizationObject(procObj, nil, cached)
			if err != nil {
				return err
			}
			if procRef.Number != 0 {
				if hasOwnRes {
					if resInline {
						if seenLocal[procRef] {
							continue
						}
						seenLocal[procRef] = true
					} else {
						key := charProcVisitKey{proc: procRef, res: resRef}
						if visitedCharProcs[key] {
							continue
						}
						visitedCharProcs[key] = true
					}
				} else {
					if fallbackRes == nil && fontRef.Number == 0 && visitedContextProcs[procRef] {
						continue
					}
					if activeProcs[procRef] {
						continue
					}
				}
			}
			stream, ok := objVal.(*Stream)
			if !ok {
				continue
			}
			if activeForms[stream] {
				continue
			}
			content, err := r.optimizationContentData(ctx, stream)
			if err != nil {
				return err
			}
			activeForms[stream] = true
			if !hasOwnRes && procRef.Number != 0 {
				activeProcs[procRef] = true
				if fallbackRes != nil {
					visitedContextProcs[procRef] = true
				}
			}
			scanErr := scan(content, resDict, fontState{unknown: true})
			delete(activeForms, stream)
			if !hasOwnRes && procRef.Number != 0 {
				delete(activeProcs, procRef)
			}
			if scanErr != nil {
				return scanErr
			}
		}
		if hasOwnRes {
			return scanResourcesType3(resDict)
		}
		return nil
	}
	scanResourcesType3 = func(res Dictionary) error {
		if res == nil || res["Font"] == nil {
			return nil
		}
		if ptr := reflect.ValueOf(res).Pointer(); ptr != 0 {
			if _, seen := visitedType3Res[ptr]; seen {
				return nil
			}
			visitedType3Res[ptr] = res
		}
		fontsVal, err := resolveMeta(res["Font"])
		if err != nil {
			return err
		}
		fontsDict, ok := fontsVal.(Dictionary)
		if !ok {
			return nil
		}
		for _, fontObj := range fontsDict {
			if err := ctx.Err(); err != nil {
				return err
			}
			objVal, fontRef, err := r.resolveOptimizationObject(fontObj, metadata, cached)
			if err != nil {
				return err
			}
			fontDict, ok := objVal.(Dictionary)
			if !ok {
				continue
			}
			subtype, err := resolveMeta(fontDict["Subtype"])
			if err != nil {
				return err
			}
			if subtype == Name("Type3") && fontDict["CharProcs"] != nil {
				if err := scanType3Dict(fontDict, fontRef, res); err != nil {
					return err
				}
			}
		}
		return nil
	}
	scan = func(data []byte, resources Dictionary, initial fontState) error {
		state := initial
		var stack []fontState
		recordBytes := func(raw String) error {
			if state.unknown {
				return fmt.Errorf("unknown font for text operation")
			}
			if state.ref.Number == 0 {
				return nil
			}
			glyphs := used[state.ref]
			if state.type1C != nil {
				for _, b := range raw {
					if state.type1C.valid[b] {
						glyphs[state.type1C.gid[b]] = true
					}
				}
				return nil
			}
			if len(raw)%2 != 0 {
				unsafe[state.ref] = true
				return nil
			}
			for i := 0; i < len(raw); i += 2 {
				glyphs[uint16(raw[i])<<8|uint16(raw[i+1])] = true
			}
			return nil
		}
		return walkOperationsBorrowed(ctx, data, func(op Operation) error {
			switch op.Operator {
			case "q":
				stack = append(stack, state)
			case "Q":
				if len(stack) > 0 {
					state = stack[len(stack)-1]
					stack = stack[:len(stack)-1]
				}
			case "Tf":
				if len(op.Operands) < 2 {
					state = fontState{unknown: true}
					return nil
				}
				name, ok := op.Operands[0].(Name)
				if !ok || resources == nil {
					state = fontState{unknown: true}
					return nil
				}
				fontsVal, err := resolveMeta(resources["Font"])
				if err != nil {
					return err
				}
				fontsDict, ok := fontsVal.(Dictionary)
				if !ok {
					state = fontState{unknown: true}
					return nil
				}
				fontObj, exists := fontsDict[name]
				if !exists {
					state = fontState{unknown: true}
					return nil
				}
				nextState, valid := resolveFontTarget(fontObj)
				if !valid {
					state = fontState{unknown: true}
					return nil
				}
				state = nextState
			case "gs":
				if len(op.Operands) != 1 || resources == nil {
					state = fontState{unknown: true}
					return nil
				}
				name, ok := op.Operands[0].(Name)
				if !ok {
					state = fontState{unknown: true}
					return nil
				}
				gsVal, err := resolveMeta(resources["ExtGState"])
				if err != nil {
					return err
				}
				gsDict, ok := gsVal.(Dictionary)
				if !ok {
					state = fontState{unknown: true}
					return nil
				}
				entry, exists := gsDict[name]
				if !exists {
					state = fontState{unknown: true}
					return nil
				}
				stateVal, err := resolveMeta(entry)
				if err != nil {
					return err
				}
				stateDict, ok := stateVal.(Dictionary)
				if !ok {
					state = fontState{unknown: true}
					return nil
				}
				if stateDict["Font"] == nil {
					return nil
				}
				fontArrVal, err := resolveMeta(stateDict["Font"])
				if err != nil {
					return err
				}
				fontArr, ok := fontArrVal.(Array)
				if !ok || len(fontArr) < 1 {
					state = fontState{unknown: true}
					return nil
				}
				nextState, valid := resolveFontTarget(fontArr[0])
				if !valid {
					state = fontState{unknown: true}
					return nil
				}
				state = nextState
			case "Tj", "'":
				if len(op.Operands) < 1 {
					return nil
				}
				if s, ok := op.Operands[len(op.Operands)-1].(String); ok {
					return recordBytes(s)
				}
			case "\"":
				if len(op.Operands) < 3 {
					return nil
				}
				if s, ok := op.Operands[len(op.Operands)-1].(String); ok {
					return recordBytes(s)
				}
			case "TJ":
				if len(op.Operands) < 1 {
					return nil
				}
				arr, ok := op.Operands[0].(Array)
				if !ok {
					return nil
				}
				for _, item := range arr {
					if s, ok := item.(String); ok {
						if err := recordBytes(s); err != nil {
							return err
						}
					}
				}
			case "Do":
				if resources == nil {
					return fmt.Errorf("missing resources for form operation")
				}
				if len(op.Operands) != 1 {
					return nil
				}
				name, ok := op.Operands[0].(Name)
				if !ok {
					return nil
				}
				xobjVal, err := resolveMeta(resources["XObject"])
				if err != nil {
					return err
				}
				xobjDict, ok := xobjVal.(Dictionary)
				if !ok {
					return nil
				}
				entry, exists := xobjDict[name]
				if !exists {
					return nil
				}
				objVal, formRef, err := r.resolveOptimizationObject(entry, nil, cached)
				if err != nil {
					return err
				}
				stream, ok := objVal.(*Stream)
				if !ok {
					return nil
				}
				subtype, err := resolveMeta(stream.Dictionary["Subtype"])
				if err != nil || subtype != Name("Form") {
					return err
				}
				if activeForms[stream] {
					return nil
				}
				childRes := resources
				hasOwnRes := false
				if stream.Dictionary["Resources"] != nil {
					resVal, err := resolveMeta(stream.Dictionary["Resources"])
					if err != nil {
						return err
					}
					if resVal != nil {
						resDict, ok := resVal.(Dictionary)
						if !ok {
							return fmt.Errorf("invalid form resources")
						}
						childRes = resDict
						hasOwnRes = true
					}
				}
				if hasOwnRes && formRef.Number != 0 {
					visitKey := formVisitKey{form: formRef, state: state}
					if visitedOwnForms[visitKey] {
						return nil
					}
					visitedOwnForms[visitKey] = true
				}
				if formRef.Number != 0 {
					visitedForms[formRef] = true
				}
				content, err := r.optimizationContentData(ctx, stream)
				if err != nil {
					return err
				}
				activeForms[stream] = true
				scanErr := scan(content, childRes, state)
				delete(activeForms, stream)
				if scanErr != nil {
					return scanErr
				}
				if hasOwnRes {
					return scanResourcesType3(childRes)
				}
				return nil
			}
			return nil
		})
	}
	scanAPStream := func(pageRes Dictionary, stream *Stream, apRef Reference) error {
		if activeForms[stream] {
			return nil
		}
		if apRef.Number != 0 {
			visitedForms[apRef] = true
		}
		apRes := pageRes
		hasOwnRes := false
		if stream.Dictionary["Resources"] != nil {
			resVal, err := resolveMeta(stream.Dictionary["Resources"])
			if err != nil {
				return err
			}
			if resVal != nil {
				resDict, ok := resVal.(Dictionary)
				if !ok {
					return fmt.Errorf("invalid appearance resources")
				}
				apRes = resDict
				hasOwnRes = true
			}
		}
		if hasOwnRes && apRef.Number != 0 {
			visitKey := formVisitKey{form: apRef, state: fontState{unknown: true}}
			if visitedOwnForms[visitKey] {
				return nil
			}
			visitedOwnForms[visitKey] = true
		}
		content, err := r.optimizationContentData(ctx, stream)
		if err != nil {
			return err
		}
		activeForms[stream] = true
		scanErr := scan(content, apRes, fontState{unknown: true})
		delete(activeForms, stream)
		if scanErr != nil {
			return scanErr
		}
		if hasOwnRes {
			return scanResourcesType3(apRes)
		}
		return nil
	}
	var scanType3Active map[objectHashNode]struct{}
	var scanType3 func(Object, Reference) error
	scanType3 = func(value Object, objRef Reference) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch v := value.(type) {
		case Array:
			if len(v) > 0 {
				key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
				if _, seen := scanType3Active[key]; seen {
					return nil
				}
				if scanType3Active == nil {
					scanType3Active = make(map[objectHashNode]struct{}, 8)
				}
				scanType3Active[key] = struct{}{}
				defer delete(scanType3Active, key)
			}
			for _, item := range v {
				if err := scanType3(item, Reference{}); err != nil {
					return err
				}
			}
		case *Stream:
			return scanType3(v.Dictionary, Reference{})
		case Dictionary:
			if len(v) > 0 {
				key := objectHashNode{ptr: dictPointer(v), kind: 2}
				if _, seen := scanType3Active[key]; seen {
					return nil
				}
				if scanType3Active == nil {
					scanType3Active = make(map[objectHashNode]struct{}, 8)
				}
				scanType3Active[key] = struct{}{}
				defer delete(scanType3Active, key)
			}
			subtype, err := resolveMeta(v["Subtype"])
			if err != nil {
				return err
			}
			if subtype == Name("Type3") && v["CharProcs"] != nil {
				if err := scanType3Dict(v, objRef, nil); err != nil {
					return err
				}
			}
			for _, item := range v {
				if err := scanType3(item, Reference{}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	pagesScanned := false
	run := func() error {
		if err := r.WalkPages(ctx, func(_ int, page *Page) error {
			defer cleanup()
			var content bytes.Buffer
			if _, err := page.WriteContent(ctx, &content); err != nil {
				return err
			}
			if err := scan(content.Bytes(), page.Resources, fontState{unknown: true}); err != nil {
				return err
			}
			if err := scanResourcesType3(page.Resources); err != nil {
				return err
			}
			if page.Dictionary["Annots"] != nil {
				annotsVal, err := resolveMeta(page.Dictionary["Annots"])
				if err != nil {
					return err
				}
				if annotsVal != nil {
					annots, ok := annotsVal.(Array)
					if !ok {
						return fmt.Errorf("invalid page annotations")
					}
					pageFontsUnsafe := false
					for _, item := range annots {
						annotVal, err := resolveMeta(item)
						if err != nil {
							return err
						}
						annotDict, ok := annotVal.(Dictionary)
						if !ok {
							continue
						}
						hasNormalAP := false
						if annotDict["AP"] != nil {
							apVal, err := resolveMeta(annotDict["AP"])
							if err != nil {
								return err
							}
							if apDict, ok := apVal.(Dictionary); ok {
								for _, apKey := range []Name{"N", "R", "D"} {
									if apDict[apKey] == nil {
										continue
									}
									entryVal, apRef, err := r.resolveOptimizationObject(apDict[apKey], nil, cached)
									if err != nil {
										return err
									}
									switch v := entryVal.(type) {
									case *Stream:
										if apKey == "N" {
											hasNormalAP = true
										}
										if err := scanAPStream(page.Resources, v, apRef); err != nil {
											return err
										}
									case Dictionary:
										for _, stateEntry := range v {
											stateObj, stateRef, err := r.resolveOptimizationObject(stateEntry, nil, cached)
											if err != nil {
												return err
											}
											if stateStream, ok := stateObj.(*Stream); ok {
												if apKey == "N" {
													hasNormalAP = true
												}
												if err := scanAPStream(page.Resources, stateStream, stateRef); err != nil {
													return err
												}
											}
										}
									}
								}
							}
						}
						if !hasNormalAP && !pageFontsUnsafe {
							needs, err := r.annotNeedsPageFonts(annotDict, metadata, cached)
							if err != nil {
								return err
							}
							if needs {
								if err := r.markResourceFontsUnsafe(page.Resources, metadata, cached, unsafe); err != nil {
									return err
								}
								pageFontsUnsafe = true
							}
						}
					}
				}
			}
			return nil
		}); err != nil {
			return err
		}
		pagesScanned = true
		for ref, value := range metadata {
			if err := ctx.Err(); err != nil {
				return err
			}
			if dict, ok := value.(Dictionary); ok {
				subtype, err := resolveMeta(dict["Subtype"])
				if err != nil {
					return err
				}
				patternType, err := resolveMeta(dict["PatternType"])
				if err != nil {
					return err
				}
				isForm := subtype == Name("Form")
				isPattern := patternType == Integer(1)
				if (isForm && !visitedForms[ref]) || isPattern {
					obj, err := r.Object(ref)
					if !cached[ref] {
						r.cache.delete(ref)
					}
					if err != nil {
						return err
					}
					if stream, ok := obj.(*Stream); ok {
						var resDict Dictionary
						if stream.Dictionary["Resources"] != nil {
							resVal, err := resolveMeta(stream.Dictionary["Resources"])
							if err != nil {
								return err
							}
							if resVal != nil {
								var ok bool
								resDict, ok = resVal.(Dictionary)
								if !ok {
									return fmt.Errorf("invalid form resources")
								}
							}
						}
						content, err := r.optimizationContentData(ctx, stream)
						if err != nil {
							return err
						}
						if err := scan(content, resDict, fontState{unknown: true}); err != nil {
							return err
						}
						if err := scanResourcesType3(resDict); err != nil {
							return err
						}
					}
				}
			}
			if err := scanType3(value, ref); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	if err := run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !pagesScanned {
			for ref := range used {
				unsafe[ref] = true
			}
		} else {
			for ref := range targets {
				unsafe[ref] = true
			}
		}
	}
	return ctx.Err()
}

// optimizationContentData 解码内容流并检查取消，拒绝外部流
// 入参: ctx 取消上下文, stream 内容流
// 返回: []byte 解码数据, error 解码或取消错误
func (r *Reader) optimizationContentData(ctx context.Context, stream *Stream) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if stream.Dictionary["F"] != nil {
		return nil, io.ErrShortBuffer
	}
	filters, params, err := stream.filterChain(r)
	if err != nil {
		return nil, err
	}
	data := stream.Data
	for i, filter := range filters {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := filter.(Name)
		dict, _ := params[i].(Dictionary)
		switch name {
		case "Crypt":
			if i != 0 || dict["Name"] != nil && dict["Name"] != Name("Identity") {
				return nil, &UnsupportedError{Feature: "stream crypt filter"}
			}
		case "FlateDecode":
			br := acquireBytesReader(data)
			input, err := acquireZlibReader(br)
			if err != nil {
				releaseBytesReader(br)
				return nil, err
			}
			data, err = readAllEstimated(&contextInput{ctx: ctx, reader: input}, estimateFlateCapacity(len(data)))
			closeErr := input.Close()
			releaseZlibReader(input)
			releaseBytesReader(br)
			if err == nil {
				err = closeErr
			}
			if err != nil {
				return nil, err
			}
			data, err = restorePredictorContext(ctx, data, dict)
			if err != nil {
				return nil, err
			}
		case "LZWDecode":
			early, err := integerDefault(dict, "EarlyChange", 1)
			if err != nil {
				return nil, err
			}
			data, _, err = decodeLZWBytesContext(ctx, data, early)
			if err != nil {
				return nil, err
			}
			data, err = restorePredictorContext(ctx, data, dict)
			if err != nil {
				return nil, err
			}
		case "ASCIIHexDecode":
			data, err = decodeASCIIHexContext(ctx, data, nil)
			if err != nil {
				return nil, err
			}
		case "ASCII85Decode":
			data, err = decodeASCII85Context(ctx, data, nil)
			if err != nil {
				return nil, err
			}
		case "RunLengthDecode":
			data, err = decodeRunLength(ctx, data, nil)
			if err != nil {
				return nil, err
			}
		default:
			return nil, &UnsupportedError{Feature: "stream filter " + string(name)}
		}
	}
	return data, ctx.Err()
}

// optimizationFontData 解码字体相关流，不展开未知或多重过滤器
// 入参: ctx 取消上下文, stream 字体或映射流
// 返回: []byte 解码数据, error 解码错误
func (r *Reader) optimizationFontData(ctx context.Context, stream *Stream) ([]byte, error) {
	filters, params, err := stream.filterChain(r)
	if err != nil {
		return nil, err
	}
	if stream.Dictionary["F"] != nil || len(filters) > 1 || len(filters) == 1 && filters[0] != Name("FlateDecode") {
		return nil, io.ErrUnexpectedEOF
	}
	data := stream.Data
	if len(filters) == 1 {
		br := acquireBytesReader(data)
		input, err := acquireZlibReader(br)
		if err != nil {
			releaseBytesReader(br)
			return nil, err
		}
		data, err = readAllEstimated(&contextInput{ctx: ctx, reader: input}, estimateFlateCapacity(len(data)))
		input.Close()
		releaseZlibReader(input)
		releaseBytesReader(br)
		if err != nil {
			return nil, err
		}
		parameters, _ := params[0].(Dictionary)
		data, err = restorePredictorContext(ctx, data, parameters)
		if err != nil {
			return nil, err
		}
	}
	return data, ctx.Err()
}

// optimizeFontStream 裁剪可完整确认映射的TrueType或CFF/OpenType字体，保留原流加密策略及其他属性
// 入参: ctx 取消上下文, stream 字体流, glyphs 可寻址字形
// 返回: *Stream 更小的字体流, error 取消错误
func (r *Reader) optimizeFontStream(ctx context.Context, stream *Stream, glyphs []uint16) (*Stream, error) {
	data, err := r.optimizationFontData(ctx, stream)
	if err != nil {
		return stream, ctx.Err()
	}
	subtype, _ := r.Resolve(stream.Dictionary["Subtype"])
	isCFFStream := subtype == Name("CIDFontType0C") || subtype == Name("Type1C") || subtype == Name("OpenType") && len(data) >= 4 && string(data[:4]) == "OTTO" || len(data) >= 4 && (data[0] == 1 || string(data[:4]) == "OTTO")
	var compact []byte
	if isCFFStream {
		isCID := subtype != Name("Type1C")
		compact, err = compactCFF(ctx, data, glyphs, isCID)
	} else {
		compact, err = compactTrueType(ctx, data, glyphs)
	}
	if err != nil {
		return nil, err
	}
	if len(compact) >= len(data) {
		return stream, nil
	}
	encoded, err := compressPDFBytes(ctx, compact)
	if err != nil {
		return nil, err
	}
	if len(encoded)+40 >= len(stream.Data) {
		return stream, nil
	}
	result := *stream
	result.Dictionary = maps.Clone(stream.Dictionary)
	result.Data = encoded
	result.compressed = true
	if !isCFFStream {
		result.Dictionary["Length1"] = Integer(len(compact))
	} else {
		delete(result.Dictionary, "Length1")
	}
	result.Dictionary["Filter"] = Name("FlateDecode")
	delete(result.Dictionary, "DecodeParms")
	if err := r.applyExplicitCryptFilter(stream, &result); err != nil {
		return stream, nil
	}
	return &result, nil
}
