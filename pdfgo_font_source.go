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
	"io/fs"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/xiaoqidun/gfxgo"
	basefont "github.com/xiaoqidun/pdfgo/internal/base/font"
)

// 字体面注册表有界LRU容量上限
const (
	maxFontRegistryEntries = 128
	maxFontRegistryBytes   = 128 << 20
)

// 字体面缓存键类别枚举
const (
	fontFaceKeyRef uint8 = iota + 1
	fontFaceKeyDigest
	fontFaceKeyExternal
)

// nextFontRegistryID 为每个字体面注册表分配进程内唯一标识
var nextFontRegistryID atomic.Uint64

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

// fontFaceKey 按对象引用、内容指纹或外部字体名唯一标识可复用的矢量字体面
type fontFaceKey struct {
	kind   uint8
	ref    Reference
	digest [32]byte
	name   string
	bold   bool
	italic bool
}

// fontRegistryNode 保存字体面注册表LRU双向链表节点
type fontRegistryNode struct {
	key  fontFaceKey
	res  *resolvedFontFace
	cost int64
	prev *fontRegistryNode
	next *fontRegistryNode
}

// fontRegistryFlight 合并并发解析同一字体的singleflight等待槽
type fontRegistryFlight struct {
	done chan struct{}
	res  *resolvedFontFace
}

// fontRegistry 使用有界LRU与singleflight加载缓存渲染器生命周期内的字体解析结果
type fontRegistry struct {
	id       uint64
	resolver *basefont.Resolver
	mu       sync.Mutex
	entries  map[fontFaceKey]*fontRegistryNode
	inflight map[fontFaceKey]*fontRegistryFlight
	head     *fontRegistryNode
	tail     *fontRegistryNode
	bytes    int64
}

// resolvedFontFace 记录PDF字体对应的矢量字体面及是否为内嵌程序
type resolvedFontFace struct {
	face     *basefont.Face
	embedded bool
}

// newFontRegistry 按字体选项构造有界LRU字体注册表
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
		id:       nextFontRegistryID.Add(1),
		resolver: basefont.NewResolver(iopts),
		entries:  make(map[fontFaceKey]*fontRegistryNode),
		inflight: make(map[fontFaceKey]*fontRegistryFlight),
	}
}

// fontRegistryKey 为PDF字体生成基于引用、内容指纹或外部样式的缓存键
// 入参: f PDF字体
// 返回: fontFaceKey 缓存键
func fontRegistryKey(f *Font) fontFaceKey {
	if len(f.Program) > 0 {
		if f.programRef.Number != 0 {
			return fontFaceKey{kind: fontFaceKeyRef, ref: f.programRef}
		}
		return fontFaceKey{kind: fontFaceKeyDigest, digest: f.programFingerprint()}
	}
	bold, italic := basefont.ParseStyleFromName(f.Name)
	return fontFaceKey{
		kind:   fontFaceKeyExternal,
		name:   basefont.StripSubsetPrefix(f.Name),
		bold:   bold,
		italic: italic,
	}
}

// resolve 为PDF字体解析可用矢量字体面，基于有界LRU与singleflight机制消除重复解析
// 入参: f PDF字体
// 返回: *resolvedFontFace 解析结果，无可用字体时返回nil
func (reg *fontRegistry) resolve(f *Font) *resolvedFontFace {
	if f == nil {
		return nil
	}
	key := fontRegistryKey(f)
	reg.mu.Lock()
	if node, ok := reg.entries[key]; ok {
		reg.moveToFrontLocked(node)
		res := node.res
		reg.mu.Unlock()
		return res
	}
	if flight, ok := reg.inflight[key]; ok {
		reg.mu.Unlock()
		<-flight.done
		return flight.res
	}
	flight := &fontRegistryFlight{done: make(chan struct{})}
	reg.inflight[key] = flight
	reg.mu.Unlock()
	var res *resolvedFontFace
	var cost int64 = 1024
	completed := false
	defer func() {
		flight.res = res
		reg.mu.Lock()
		delete(reg.inflight, key)
		if completed && cost <= maxFontRegistryBytes {
			if existing, ok := reg.entries[key]; ok {
				reg.bytes -= existing.cost
				existing.res = res
				existing.cost = cost
				reg.bytes += cost
				reg.moveToFrontLocked(existing)
			} else {
				node := &fontRegistryNode{key: key, res: res, cost: cost}
				reg.entries[key] = node
				reg.pushFrontLocked(node)
				reg.bytes += cost
			}
			for (len(reg.entries) > maxFontRegistryEntries || reg.bytes > maxFontRegistryBytes) && reg.tail != nil && reg.tail.key != key {
				victim := reg.tail
				reg.removeLocked(victim)
				delete(reg.entries, victim.key)
				reg.bytes -= victim.cost
			}
		}
		reg.mu.Unlock()
		close(flight.done)
	}()
	if len(f.Program) > 0 {
		if face, err := basefont.Parse(f.Program, 0); err == nil {
			res = &resolvedFontFace{face: face, embedded: true}
			cost = int64(len(f.Program)) + 4096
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
	completed = true
	return res
}

// pushFrontLocked 将新节点插入字体注册表LRU表头，调用方须持有mu锁
// 入参: node 目标节点
func (reg *fontRegistry) pushFrontLocked(node *fontRegistryNode) {
	node.prev = nil
	node.next = reg.head
	if reg.head != nil {
		reg.head.prev = node
	} else {
		reg.tail = node
	}
	reg.head = node
}

// removeLocked 从字体注册表LRU链表摘除节点，调用方须持有mu锁
// 入参: node 目标节点
func (reg *fontRegistry) removeLocked(node *fontRegistryNode) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		reg.head = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		reg.tail = node.prev
	}
	node.prev = nil
	node.next = nil
}

// moveToFrontLocked 将已存在节点移至字体注册表LRU表头，调用方须持有mu锁
// 入参: node 目标节点
func (reg *fontRegistry) moveToFrontLocked(node *fontRegistryNode) {
	if node == reg.head {
		return
	}
	reg.removeLocked(node)
	reg.pushFrontLocked(node)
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

// resolveGlyphID 精确解析字形在目标字体面中的GID，避免无轮廓空白字形误回退到字符码查找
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
