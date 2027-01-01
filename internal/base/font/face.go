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
	"fmt"
	"math"
	"sync/atomic"

	"github.com/xiaoqidun/gfxgo"
)

// 字体程序格式类型枚举
const (
	KindTrueType FaceKind = iota
	KindOpenTypeCFF
	KindCFF
	KindType1
)

// nextFaceID 为每个已解析字体面分配进程内唯一标识
var nextFaceID atomic.Uint64

// FaceKind 表示字体程序底层格式类型
type FaceKind uint8

// FaceInfo 描述字体或字体集合中的单个字体面元信息
type FaceInfo struct {
	Index          int
	FullName       string
	Family         string
	Style          string
	PostScriptName string
	Names          []string
	Bold           bool
	Italic         bool
}

// Face 表示并发只读安全的矢量字体面，支持无锁轮廓提取、字符映射与度量查询
type Face struct {
	ID           uint64
	Kind         FaceKind
	Data         []byte
	FaceIndex    int
	Info         FaceInfo
	unitsPerEm   float64
	ascent       float64
	descent      float64
	bbox         [4]float64
	fontMatrix   [6]float64
	numGlyphs    int
	sfnt         *sfntFace
	cff          *cffProgram
	type1        *type1Program
	outlinePages [256]atomic.Pointer[outlinePage]
}

// outlinePage 保存连续256个字形编号对应的无锁原子轮廓槽
type outlinePage struct {
	slots [256]atomic.Pointer[cachedOutline]
}

// cachedOutline 缓存单字形归一化轮廓结果
type cachedOutline struct {
	path gfxgo.Path
	ok   bool
}

// Parse 解析TrueType、OpenType、TTC、裸CFF或PostScript Type1字体数据
// 入参: data 字体原始字节, faceIndex 字体集合索引
// 返回: *Face 字体面, error 解析错误
func Parse(data []byte, faceIndex int) (*Face, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("empty font program")
	}
	var face *Face
	var err error
	switch {
	case isSFNT(data):
		face, err = parseSFNTFace(data, faceIndex)
	case isBareCFF(data):
		face, err = parseBareCFFFace(data)
	case isType1(data):
		face, err = parseType1Face(data)
	default:
		return nil, fmt.Errorf("unsupported font program format")
	}
	if err != nil {
		return nil, err
	}
	face.ID = nextFaceID.Add(1)
	return face, nil
}

// isSFNT 判断数据是否为SFNT或TTC容器
// 入参: data 字体字节
// 返回: bool 是否为SFNT或TTC
func isSFNT(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	switch string(data[:4]) {
	case "\x00\x01\x00\x00", "OTTO", "true", "ttcf":
		return true
	}
	return false
}

// isBareCFF 判断数据是否为裸CFF 1.0流
// 入参: data 字体字节
// 返回: bool 是否为裸CFF
func isBareCFF(data []byte) bool {
	return len(data) >= 4 && data[0] == 1 && data[1] == 0 && data[2] >= 4 && data[3] >= 1 && data[3] <= 4
}

// isType1 判断数据是否为PFA或PFB格式的Type1字体
// 入参: data 字体字节
// 返回: bool 是否为Type1
func isType1(data []byte) bool {
	if len(data) >= 6 && data[0] == 0x80 && (data[1] == 1 || data[1] == 2) {
		return true
	}
	for i := 0; i < len(data) && i < 64; i++ {
		if data[i] == '%' && i+1 < len(data) && data[i+1] == '!' {
			return true
		}
		if data[i] != ' ' && data[i] != '\t' && data[i] != '\r' && data[i] != '\n' {
			break
		}
	}
	return false
}

// applyFontMatrix 将字形设计坐标按字体矩阵变换到1-EM空间
// 入参: m 字体矩阵, x 横坐标, y 纵坐标
// 返回: gfxgo.Point 变换后的点
func applyFontMatrix(m [6]float64, x, y float64) gfxgo.Point {
	return gfxgo.Point{
		X: m[0]*x + m[2]*y + m[4],
		Y: m[1]*x + m[3]*y + m[5],
	}
}

// isFinite 判断浮点数是否为有限值
// 入参: v 浮点数
// 返回: bool 是否有限
func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// UnitsPerEm 返回字体每EM设计单位数
// 返回: float64 设计单位数
func (f *Face) UnitsPerEm() float64 {
	if f.unitsPerEm <= 0 {
		return 1000
	}
	return f.unitsPerEm
}

// NumGlyphs 返回字体包含的字形总数
// 返回: int 字形数量
func (f *Face) NumGlyphs() int {
	return f.numGlyphs
}

// Ascent 返回归一化到1000单位的上升高度
// 返回: float64 上升高度
func (f *Face) Ascent() float64 {
	return f.ascent
}

// Descent 返回归一化到1000单位的下降深度（通常为负值）
// 返回: float64 下降深度
func (f *Face) Descent() float64 {
	return f.descent
}

// BBox 返回归一化到1000单位的字体边界框
// 返回: [4]float64 [xmin, ymin, xmax, ymax]
func (f *Face) BBox() [4]float64 {
	return f.bbox
}

// GlyphID 查找Unicode码点对应的字形编号
// 入参: r Unicode码点
// 返回: uint16 字形编号, bool 是否存在有效映射
func (f *Face) GlyphID(r rune) (uint16, bool) {
	if f.sfnt != nil {
		if gid, ok := f.sfnt.lookupRune(r); ok {
			return gid, true
		}
	}
	if name := runeToGlyphName(r); name != "" {
		return f.GlyphByName(name)
	}
	return 0, false
}

// GlyphByName 按字形名称查找字形编号
// 入参: name Adobe或PostScript字形名称
// 返回: uint16 字形编号, bool 是否存在
func (f *Face) GlyphByName(name string) (uint16, bool) {
	if name == "" {
		return 0, false
	}
	if f.type1 != nil {
		gid, ok := f.type1.nameToGID[name]
		return gid, ok
	}
	if f.cff != nil {
		if gid, ok := f.cff.nameToGID[name]; ok {
			return gid, true
		}
	}
	if f.sfnt != nil {
		if gid, ok := f.sfnt.lookupName(name); ok {
			return gid, true
		}
	}
	return 0, false
}

// GlyphByCID 按CID查找CFF或SFNT字形编号
// 入参: cid 字符标识
// 返回: uint16 字形编号, bool 是否存在
func (f *Face) GlyphByCID(cid uint16) (uint16, bool) {
	if f.cff != nil && f.cff.cid {
		gid, ok := f.cff.cidToGID[cid]
		return gid, ok
	}
	if int(cid) < f.numGlyphs {
		return cid, true
	}
	return 0, false
}

// CIDSystemInfo 返回CID-keyed CFF字体的原始Registry/Ordering/Supplement信息
// 返回: string 注册方, string 排序集, int 增补号, bool 是否为CID-keyed CFF字体
func (f *Face) CIDSystemInfo() (string, string, int, bool) {
	if f.cff == nil || !f.cff.cid {
		return "", "", 0, false
	}
	reg, ord, supp := f.cff.rosRegistry, f.cff.rosOrdering, f.cff.rosSupplement
	if reg == "" || ord == "" {
		return "Adobe", "Identity", 0, true
	}
	return reg, ord, supp, true
}

// CIDForGlyph 按字形编号返回CID-keyed CFF对应的CID，非CID字体返回原GID
// 入参: gid 字形编号
// 返回: uint16 字符标识, bool 是否存在映射
func (f *Face) CIDForGlyph(gid uint16) (uint16, bool) {
	if f.cff != nil && f.cff.cid {
		if int(gid) < len(f.cff.gidToCID) {
			return f.cff.gidToCID[gid], true
		}
		if gid == 0 {
			return 0, true
		}
		return 0, false
	}
	if int(gid) < f.numGlyphs {
		return gid, true
	}
	return 0, false
}

// Advance 返回字形在1000单位文字空间中的水平前进宽度
// 入参: gid 字形编号
// 返回: float64 千分之一EM宽度
func (f *Face) Advance(gid uint16) float64 {
	if f.sfnt != nil {
		if adv, ok := f.sfnt.advance(gid); ok {
			return adv * 1000.0 / f.UnitsPerEm()
		}
	}
	if f.cff != nil {
		if adv, scale, ok := f.cff.advance(gid, f.fontMatrix); ok {
			return adv * scale * 1000.0
		}
	}
	if f.type1 != nil {
		if adv, ok := f.type1.advance(gid); ok {
			return adv * f.fontMatrix[0] * 1000.0
		}
	}
	return 500
}

// HasOutline 轻量探测指定字形是否可能具有可见轮廓，优先命中缓存并零分配跳过空白字形
// 入参: gid 字形编号
// 返回: bool 是否具有轮廓
func (f *Face) HasOutline(gid uint16) bool {
	if f == nil {
		return false
	}
	if page := f.outlinePages[gid>>8].Load(); page != nil {
		if cached := page.slots[gid&0xFF].Load(); cached != nil {
			return cached.ok
		}
	}
	switch f.Kind {
	case KindTrueType:
		return f.sfnt.hasOutline(gid)
	case KindOpenTypeCFF, KindCFF:
		return f.cff.hasOutline(gid)
	case KindType1:
		return f.type1.hasOutline(gid)
	default:
		return false
	}
}

// Outline 返回字形在1-EM空间（Y轴向上）的矢量轮廓路径，采用两级无锁原子数组缓存
// 入参: gid 字形编号
// 返回: gfxgo.Path 轮廓路径, bool 是否包含可见轮廓, error 解析错误
func (f *Face) Outline(gid uint16) (gfxgo.Path, bool, error) {
	hi := gid >> 8
	lo := gid & 0xFF
	page := f.outlinePages[hi].Load()
	if page != nil {
		if cached := page.slots[lo].Load(); cached != nil {
			return cached.path, cached.ok, nil
		}
	}
	var path gfxgo.Path
	var err error
	switch f.Kind {
	case KindTrueType:
		path, err = f.sfnt.outline(gid, f.fontMatrix)
	case KindOpenTypeCFF, KindCFF:
		path, err = f.cff.outline(gid, f.fontMatrix)
	case KindType1:
		path, err = f.type1.outline(gid, f.fontMatrix)
	default:
		return gfxgo.Path{}, false, fmt.Errorf("unsupported font kind")
	}
	if err != nil {
		return gfxgo.Path{}, false, err
	}
	ok := !path.Empty()
	if page == nil {
		created := &outlinePage{}
		if f.outlinePages[hi].CompareAndSwap(nil, created) {
			page = created
		} else {
			page = f.outlinePages[hi].Load()
		}
	}
	entry := &cachedOutline{path: path, ok: ok}
	if !page.slots[lo].CompareAndSwap(nil, entry) {
		if existing := page.slots[lo].Load(); existing != nil {
			return existing.path, existing.ok, nil
		}
	}
	return path, ok, nil
}
