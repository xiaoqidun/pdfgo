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
	"fmt"
	"math"
	"sync"

	"github.com/xiaoqidun/gfxgo"
)

// FaceKind 表示字体程序底层格式类型
type FaceKind uint8

// 字体程序格式类型枚举
const (
	KindTrueType FaceKind = iota
	KindOpenTypeCFF
	KindCFF
	KindType1
)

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

// Face 表示并发只读安全的矢量字体面，支持轮廓提取、字符映射与度量查询
type Face struct {
	Kind       FaceKind
	Data       []byte
	FaceIndex  int
	Info       FaceInfo
	unitsPerEm float64
	ascent     float64
	descent    float64
	bbox       [4]float64
	fontMatrix [6]float64
	numGlyphs  int
	sfnt       *sfntFace
	cff        *cffProgram
	type1      *type1Program
	mu         sync.RWMutex
	outlines   map[uint16]cachedOutline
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
	if isSFNT(data) {
		return parseSFNTFace(data, faceIndex)
	}
	if isBareCFF(data) {
		return parseBareCFFFace(data)
	}
	if isType1(data) {
		return parseType1Face(data)
	}
	return nil, fmt.Errorf("unsupported font program format")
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

// UnitsPerEm 返回字体每EM设计单位数
// 返回: float64 设计单位数
func (f *Face) UnitsPerEm() float64 {
	if f == nil || f.unitsPerEm <= 0 {
		return 1000
	}
	return f.unitsPerEm
}

// FontMatrix 返回字形坐标到1-EM空间（Y轴向上）的仿射矩阵
// 返回: [6]float64 六参数仿射矩阵
func (f *Face) FontMatrix() [6]float64 {
	if f == nil {
		return [6]float64{0.001, 0, 0, 0.001, 0, 0}
	}
	return f.fontMatrix
}

// NumGlyphs 返回字体包含的字形总数
// 返回: int 字形数量
func (f *Face) NumGlyphs() int {
	if f == nil {
		return 0
	}
	return f.numGlyphs
}

// Ascent 返回归一化到1000单位的上升高度
// 返回: float64 上升高度
func (f *Face) Ascent() float64 {
	if f == nil {
		return 800
	}
	return f.ascent
}

// Descent 返回归一化到1000单位的下降深度（通常为负值）
// 返回: float64 下降深度
func (f *Face) Descent() float64 {
	if f == nil {
		return -200
	}
	return f.descent
}

// BBox 返回归一化到1000单位的字体边界框
// 返回: [4]float64 [xmin, ymin, xmax, ymax]
func (f *Face) BBox() [4]float64 {
	if f == nil {
		return [4]float64{0, -200, 1000, 800}
	}
	return f.bbox
}

// GlyphID 查找Unicode码点对应的字形编号
// 入参: r Unicode码点
// 返回: uint16 字形编号, bool 是否存在有效映射
func (f *Face) GlyphID(r rune) (uint16, bool) {
	if f == nil {
		return 0, false
	}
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
	if f == nil || name == "" {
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
	if f == nil {
		return 0, false
	}
	if f.cff != nil && f.cff.cid {
		gid, ok := f.cff.cidToGID[cid]
		return gid, ok
	}
	if int(cid) < f.numGlyphs {
		return cid, true
	}
	return 0, false
}

// Advance 返回字形在1000单位文字空间中的水平前进宽度
// 入参: gid 字形编号
// 返回: float64 千分之一EM宽度
func (f *Face) Advance(gid uint16) float64 {
	if f == nil {
		return 500
	}
	if f.sfnt != nil {
		if adv, ok := f.sfnt.advance(gid); ok {
			return adv * 1000.0 / f.UnitsPerEm()
		}
	}
	if f.cff != nil {
		if adv, ok := f.cff.advance(gid); ok {
			return adv * f.fontMatrix[0] * 1000.0
		}
	}
	if f.type1 != nil {
		if adv, ok := f.type1.advance(gid); ok {
			return adv * f.fontMatrix[0] * 1000.0
		}
	}
	return 500
}

// Outline 返回字形在1-EM空间（Y轴向上）的矢量轮廓路径
// 入参: gid 字形编号
// 返回: gfxgo.Path 轮廓路径, bool 是否包含可见轮廓, error 解析错误
func (f *Face) Outline(gid uint16) (gfxgo.Path, bool, error) {
	if f == nil {
		return gfxgo.Path{}, false, fmt.Errorf("nil font face")
	}
	f.mu.RLock()
	if cached, ok := f.outlines[gid]; ok {
		f.mu.RUnlock()
		return cached.path, cached.ok, nil
	}
	f.mu.RUnlock()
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
	f.mu.Lock()
	if f.outlines == nil {
		f.outlines = make(map[uint16]cachedOutline)
	}
	f.outlines[gid] = cachedOutline{path: path, ok: ok}
	f.mu.Unlock()
	return path, ok, nil
}

// OutlineByName 按字形名称返回1-EM空间矢量轮廓路径
// 入参: name 字形名称
// 返回: gfxgo.Path 轮廓路径, bool 是否存在可见轮廓, error 解析错误
func (f *Face) OutlineByName(name string) (gfxgo.Path, bool, error) {
	gid, ok := f.GlyphByName(name)
	if !ok {
		return gfxgo.Path{}, false, nil
	}
	return f.Outline(gid)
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
