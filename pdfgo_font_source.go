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

package pdfgo

import (
	"io/fs"
	"sync"
	"unicode"

	"github.com/xiaoqidun/gfxgo"
	basefont "github.com/xiaoqidun/pdfgo/internal/base/font"
)

// FontQuery 描述外部字体解析回调的查询条件
type FontQuery struct {
	Name   string
	Bold   bool
	Italic bool
}

// FontLookupFunc 允许调用方按名称和样式返回外部字体字节及TTC集合索引
type FontLookupFunc func(FontQuery) (data []byte, faceIndex int, err error)

// FontOptions 配置渲染与创建PDF共用的外部及系统字体查找策略
// 优先级为：PDF内嵌字体 -> Lookup回调 -> Dirs目录与FS文件系统 -> 系统字体
type FontOptions struct {
	Dirs          []string
	FS            []fs.FS
	Lookup        FontLookupFunc
	DisableSystem bool
}

// fontRegistry 缓存单个渲染器生命周期内的字体解析与字形轮廓查询
type fontRegistry struct {
	resolver *basefont.Resolver
	mu       sync.RWMutex
	faces    map[*Font]*resolvedFontFace
}

// resolvedFontFace 记录PDF字体对应的矢量字体面及是否为内嵌程序
type resolvedFontFace struct {
	face     *basefont.Face
	embedded bool
}

// newFontRegistry 按字体选项构造缓存注册表
// 入参: opts 字体查找选项
// 返回: *fontRegistry 字体注册表
func newFontRegistry(opts FontOptions) *fontRegistry {
	iopts := basefont.Options{
		Dirs:          opts.Dirs,
		FS:            opts.FS,
		DisableSystem: opts.DisableSystem,
	}
	if opts.Lookup != nil {
		lookup := opts.Lookup
		iopts.Lookup = func(q basefont.Query) ([]byte, int, error) {
			return lookup(FontQuery{Name: q.Name, Bold: q.Bold, Italic: q.Italic})
		}
	}
	return &fontRegistry{
		resolver: basefont.NewResolver(iopts),
		faces:    make(map[*Font]*resolvedFontFace),
	}
}

// resolve 为PDF字体解析可用矢量字体面，依次尝试内嵌、外部与系统来源
// 入参: f PDF字体
// 返回: *resolvedFontFace 解析结果，无可用字体时返回nil
func (reg *fontRegistry) resolve(f *Font) *resolvedFontFace {
	reg.mu.RLock()
	if res, ok := reg.faces[f]; ok {
		reg.mu.RUnlock()
		return res
	}
	reg.mu.RUnlock()
	var res *resolvedFontFace
	if len(f.Program) > 0 {
		if face, err := basefont.Parse(f.Program, 0); err == nil {
			res = &resolvedFontFace{face: face, embedded: true}
		}
	}
	if res == nil {
		bold, italic := basefont.ParseStyleFromName(f.Name)
		if face := reg.resolver.Resolve(basefont.Query{Name: f.Name, Bold: bold, Italic: italic}); face != nil {
			res = &resolvedFontFace{face: face, embedded: false}
		}
	}
	if res == nil {
		if fb := reg.resolver.Fallback(); fb != nil {
			res = &resolvedFontFace{face: fb, embedded: false}
		}
	}
	reg.mu.Lock()
	reg.faces[f] = res
	reg.mu.Unlock()
	return res
}

// outline 提取单字形在1-EM空间（Y轴向上）的矢量轮廓路径
// 入参: f PDF字体, g 解码后的字形
// 返回: gfxgo.Path 轮廓路径, bool 是否有可见轮廓
func (rf *resolvedFontFace) outline(f *Font, g Glyph) (gfxgo.Path, bool) {
	gid, ok := rf.resolveGlyphID(f, g)
	if !ok {
		return gfxgo.Path{}, false
	}
	p, hasOutline, err := rf.face.Outline(gid)
	if err != nil || !hasOutline {
		return gfxgo.Path{}, false
	}
	return p, true
}

// resolveGlyphID 精确解析字形在目标字体面中的GID，避免无轮廓空白字形误穿透到字符码兜底
// 入参: f PDF字体, g 解码后的字形
// 返回: uint16 字形编号, bool 是否匹配到确定字形
func (rf *resolvedFontFace) resolveGlyphID(f *Font, g Glyph) (uint16, bool) {
	if rf.embedded {
		if g.HasID {
			return g.ID, true
		}
		if g.Name != "" {
			if gid, ok := rf.face.GlyphByName(g.Name); ok {
				return gid, true
			}
		}
		if f.composite {
			if gid, ok := rf.face.GlyphByCID(g.CID); ok {
				return gid, true
			}
		}
		if g.Text != "" {
			for _, r := range g.Text {
				if gid, ok := rf.face.GlyphID(r); ok {
					return gid, true
				}
				if unicode.IsSpace(r) {
					return 0, false
				}
				break
			}
		}
		if g.Name == "space" || g.Name == "nbspace" || g.Code == 0x20 || g.Code == 0xA0 {
			return 0, false
		}
		if g.Code <= 0xFFFF && int(g.Code) < rf.face.NumGlyphs() {
			return uint16(g.Code), true
		}
		return 0, false
	}
	if g.Text != "" {
		for _, r := range g.Text {
			if unicode.IsSpace(r) {
				return 0, false
			}
			if gid, ok := rf.face.GlyphID(r); ok {
				return gid, true
			}
			break
		}
	}
	if g.Name != "" {
		if g.Name == "space" || g.Name == "nbspace" {
			return 0, false
		}
		if gid, ok := rf.face.GlyphByName(g.Name); ok {
			return gid, true
		}
		if mapped, ok := glyphNameUnicode(g.Name); ok {
			for _, r := range mapped {
				if unicode.IsSpace(r) {
					return 0, false
				}
				if gid, ok := rf.face.GlyphID(r); ok {
					return gid, true
				}
				break
			}
		}
	}
	if g.Code > 32 && g.Code <= 0xFFFF {
		if gid, ok := rf.face.GlyphID(rune(g.Code)); ok {
			return gid, true
		}
	}
	return 0, false
}
