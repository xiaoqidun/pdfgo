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
	"strconv"
	"sync/atomic"

	"github.com/xiaoqidun/gfxgo"
)

// type1StandardEncoding 保存Adobe Standard Encoding 256字节到字形名称映射
var type1StandardEncoding = func() [256]string {
	var names [256]string
	copy(names[32:127], cffStandardStrings[1:96])
	for code, name := range map[byte]string{
		161: "exclamdown", 162: "cent", 163: "sterling", 164: "fraction", 165: "yen", 166: "florin",
		167: "section", 168: "currency", 169: "quotesingle", 170: "quotedblleft", 171: "guillemotleft",
		172: "guilsinglleft", 173: "guilsinglright", 174: "fi", 175: "fl", 177: "endash", 178: "dagger",
		179: "daggerdbl", 180: "periodcentered", 182: "paragraph", 183: "bullet", 184: "quotesinglbase",
		185: "quotedblbase", 186: "quotedblright", 187: "guillemotright", 188: "ellipsis",
		189: "perthousand", 191: "questiondown", 193: "grave", 194: "acute", 195: "circumflex",
		196: "tilde", 197: "macron", 198: "breve", 199: "dotaccent", 200: "dieresis", 202: "ring",
		203: "cedilla", 205: "hungarumlaut", 206: "ogonek", 207: "caron", 208: "emdash", 225: "AE",
		227: "ordfeminine", 232: "Lslash", 233: "Oslash", 234: "OE", 235: "ordmasculine", 241: "ae",
		245: "dotlessi", 248: "lslash", 249: "oslash", 250: "oe", 251: "germandbls",
	} {
		names[code] = name
	}
	return names
}()

// type1Program 保存Type1字形原始密文与并发安全按需懒解密缓存
type type1Program struct {
	name       string
	fontMatrix [6]float64
	lenIV      int
	rawGlyphs  [][]byte
	glyphs     []atomic.Pointer[[]byte]
	nameToGID  map[string]uint16
	rawSubrs   [][]byte
	subrs      []atomic.Pointer[[]byte]
}

// t1Scanner 读取Type1 PostScript词项和定长二进制块
type t1Scanner struct {
	data []byte
	pos  int
}

// type1VM 执行Type1字形字节码（含Flex与seac）
type type1VM struct {
	prog        *type1Program
	mat         [6]float64
	pb          gfxgo.PathBuilder
	stack       [64]float64
	n           int
	psStack     []float64
	flexMode    bool
	flexStartX  float64
	flexStartY  float64
	flexPoints  [][2]float64
	x, y        float64
	sbx, sby    float64
	width       float64
	hasWidth    bool
	widthOnly   bool
	open        bool
	seacDepth   int
	activeSubrs []int
}

// parseType1Face 解析PFA/PFB格式Type1字体并构造Face
// 入参: data Type1字节
// 返回: *Face 字体面, error 解析错误
func parseType1Face(data []byte) (*Face, error) {
	prog, err := parseType1Program(data)
	if err != nil {
		return nil, err
	}
	upm := 1000.0
	if prog.fontMatrix[0] > 0 {
		upm = math.Round(1.0 / prog.fontMatrix[0])
		if upm <= 0 {
			upm = 1000
		}
	}
	return &Face{
		Kind:       KindType1,
		Data:       data,
		Info:       FaceInfo{FullName: prog.name, PostScriptName: prog.name},
		unitsPerEm: upm,
		ascent:     800,
		descent:    -200,
		bbox:       [4]float64{0, -200, 1000, 800},
		fontMatrix: prog.fontMatrix,
		numGlyphs:  len(prog.glyphs),
		type1:      prog,
	}, nil
}

// parseType1Program 展平PFB、单遍原地解密eexec并对CharStrings与Subrs采用按需懒解密
// 入参: data PFA或PFB数据
// 返回: *type1Program 解密后的程序, error 格式错误
func parseType1Program(data []byte) (*type1Program, error) {
	flat := flattenPFB(data)
	fontName, mat, start, err := readType1Header(flat)
	if err != nil {
		return nil, err
	}
	for start < len(flat) && t1Space(flat[start]) {
		start++
	}
	if start >= len(flat) {
		return nil, fmt.Errorf("empty Type1 eexec data")
	}
	encrypted := flat[start:]
	var decrypted []byte
	if t1IsHex(encrypted) {
		if end := bytes.Index(encrypted, []byte("cleartomark")); end >= 0 {
			encrypted = encrypted[:end]
		}
		buf := make([]byte, 0, (len(encrypted)+1)/2)
		r := uint16(55665)
		var hi byte
		hasHi := false
		for _, ch := range encrypted {
			if t1Space(ch) {
				continue
			}
			nib, ok := t1HexNibble(ch)
			if !ok {
				break
			}
			if !hasHi {
				hi = nib << 4
				hasHi = true
			} else {
				c := hi | nib
				buf = append(buf, c^byte(r>>8))
				r = (uint16(c)+r)*52845 + 22719
				hasHi = false
			}
		}
		if hasHi {
			c := hi
			buf = append(buf, c^byte(r>>8))
		}
		if len(buf) < 4 {
			return nil, fmt.Errorf("truncated Type1 eexec")
		}
		decrypted = buf[4:]
	} else {
		if len(encrypted) < 4 {
			return nil, fmt.Errorf("truncated Type1 eexec")
		}
		decrypted = t1Decrypt(encrypted, 55665)[4:]
	}
	sc := t1Scanner{data: decrypted}
	lenIV := 4
	var rawSubrs [][]byte
	var rawGlyphs []struct {
		name string
		raw  []byte
	}
	section := ""
	for {
		tok := sc.next()
		if tok == "" || tok == "closefile" {
			break
		}
		switch tok {
		case "/lenIV":
			if v, err := strconv.Atoi(sc.next()); err == nil && v >= -1 {
				lenIV = v
			}
		case "/Subrs":
			section = "subrs"
		case "/CharStrings":
			section = "glyphs"
		case "def", "ND", "|-":
			if section == "subrs" {
				section = ""
			}
		case "dup":
			if section != "subrs" {
				continue
			}
			idx, err1 := strconv.Atoi(sc.next())
			length, err2 := strconv.Atoi(sc.next())
			if err1 != nil || err2 != nil || idx < 0 || idx > 65535 || length < 0 {
				continue
			}
			if !t1BinStart(sc.next()) {
				continue
			}
			raw, err := sc.binary(length)
			if err != nil {
				continue
			}
			for len(rawSubrs) <= idx {
				rawSubrs = append(rawSubrs, nil)
			}
			rawSubrs[idx] = raw
		default:
			if section != "glyphs" || len(tok) < 2 || tok[0] != '/' {
				continue
			}
			name := tok[1:]
			length, err := strconv.Atoi(sc.next())
			if err != nil || length < 0 {
				continue
			}
			if !t1BinStart(sc.next()) {
				continue
			}
			raw, err := sc.binary(length)
			if err != nil {
				continue
			}
			rawGlyphs = append(rawGlyphs, struct {
				name string
				raw  []byte
			}{name: name, raw: raw})
		}
	}
	if len(rawGlyphs) == 0 {
		return nil, fmt.Errorf("Type1 font has no glyphs")
	}
	if len(rawGlyphs) > 65535 {
		return nil, fmt.Errorf("Type1 glyph count exceeds 65535")
	}
	prog := &type1Program{
		name:       fontName,
		fontMatrix: mat,
		lenIV:      lenIV,
		rawGlyphs:  make([][]byte, len(rawGlyphs)),
		glyphs:     make([]atomic.Pointer[[]byte], len(rawGlyphs)),
		nameToGID:  make(map[string]uint16, len(rawGlyphs)),
		rawSubrs:   rawSubrs,
		subrs:      make([]atomic.Pointer[[]byte], len(rawSubrs)),
	}
	for i, g := range rawGlyphs {
		prog.rawGlyphs[i] = g.raw
		if _, exists := prog.nameToGID[g.name]; !exists {
			prog.nameToGID[g.name] = uint16(i)
		}
	}
	return prog, nil
}

// t1HexNibble 将单个ASCII十六进制字符解码为4位数值
// 入参: c 输入字节
// 返回: byte 半字节值, bool 是否合法十六进制字符
func t1HexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// flattenPFB 展平PFB分段格式，非PFB直接返回原文
// 入参: data 原始Type1数据
// 返回: []byte 连续字节流
func flattenPFB(data []byte) []byte {
	if len(data) < 6 || data[0] != 0x80 {
		return data
	}
	var out bytes.Buffer
	for pos := 0; pos+2 <= len(data) && data[pos] == 0x80; {
		kind := data[pos+1]
		if kind == 3 {
			break
		}
		if pos+6 > len(data) || (kind != 1 && kind != 2) {
			break
		}
		n := uint64(binary.LittleEndian.Uint32(data[pos+2:]))
		pos += 6
		if n > uint64(len(data)-pos) {
			out.Write(data[pos:])
			break
		}
		out.Write(data[pos : pos+int(n)])
		pos += int(n)
	}
	if out.Len() == 0 {
		return data
	}
	return out.Bytes()
}

// readType1Header 读取明文头中的FontName、FontMatrix与eexec偏移
// 入参: data 展平后的Type1数据
// 返回: string 字体名, [6]float64 字体矩阵, int eexec偏移, error 格式错误
func readType1Header(data []byte) (string, [6]float64, int, error) {
	sc := t1Scanner{data: data}
	mat := [6]float64{0.001, 0, 0, 0.001, 0, 0}
	var fontName string
	for {
		tok := sc.next()
		switch tok {
		case "":
			return "", mat, 0, fmt.Errorf("Type1 font lacks eexec")
		case "eexec":
			return fontName, mat, sc.pos, nil
		case "/FontName":
			if next := sc.next(); len(next) > 1 && next[0] == '/' {
				fontName = next[1:]
			}
		case "/FontMatrix":
			open := sc.next()
			if open != "[" && open != "{" {
				continue
			}
			var vals [6]float64
			ok := true
			for i := 0; i < 6; i++ {
				v, err := strconv.ParseFloat(sc.next(), 64)
				if err != nil || !isFinite(v) {
					ok = false
					break
				}
				vals[i] = v
			}
			if ok {
				mat = vals
			}
		}
	}
}

// t1Decrypt 执行Adobe Type1标准流密码解密
// 入参: data 密文, key 初始密钥
// 返回: []byte 明文
func t1Decrypt(data []byte, key uint16) []byte {
	out := make([]byte, len(data))
	r := key
	for i, c := range data {
		out[i] = c ^ byte(r>>8)
		r = (uint16(c)+r)*52845 + 22719
	}
	return out
}

// t1CharString 按lenIV解密单个Type1 CharString
// 入参: raw 密文, lenIV 前导随机字节数
// 返回: []byte 解密后的字节码
func t1CharString(raw []byte, lenIV int) []byte {
	if lenIV < 0 {
		return raw
	}
	dec := t1Decrypt(raw, 4330)
	if lenIV >= len(dec) {
		return nil
	}
	return dec[lenIV:]
}

// t1IsHex 判断eexec数据前缀是否为ASCII十六进制编码
// 入参: data eexec载荷
// 返回: bool 是否十六进制编码
func t1IsHex(data []byte) bool {
	seen := 0
	for i := 0; i < len(data) && seen < 8; i++ {
		if t1Space(data[i]) {
			continue
		}
		if !t1HexDigit(data[i]) {
			return false
		}
		seen++
	}
	return seen >= 4
}

// t1HexDigit 判断字节是否为十六进制字符
// 入参: b 字节
// 返回: bool 是否十六进制字符
func t1HexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// t1Space 判断字节是否为PostScript空白字符
// 入参: b 字节
// 返回: bool 是否空白
func t1Space(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == 0
}

// t1BinStart 判断是否为Type1二进制段开始标记
// 入参: tok 词项
// 返回: bool 是否为RD或-|
func t1BinStart(tok string) bool {
	return tok == "RD" || tok == "-|"
}

// t1Delim 判断字节是否为PostScript词法分隔符
// 入参: b 字节值
// 返回: bool 是否为分隔符
func t1Delim(b byte) bool {
	switch b {
	case '[', ']', '{', '}', '%', '(', ')', '/', '<', '>':
		return true
	}
	return false
}

// glyphCode 按需并发安全懒解密并返回指定字形的明文CharString
// 入参: gid 字形编号
// 返回: []byte 解密后的字节码
func (p *type1Program) glyphCode(gid uint16) []byte {
	if int(gid) >= len(p.rawGlyphs) {
		return nil
	}
	if cached := p.glyphs[gid].Load(); cached != nil {
		return *cached
	}
	dec := t1CharString(p.rawGlyphs[gid], p.lenIV)
	p.glyphs[gid].Store(&dec)
	return dec
}

// subrCode 按需并发安全懒解密并返回指定编号的Type1子程序
// 入参: idx 子程序编号
// 返回: []byte 解密后的子程序字节码
func (p *type1Program) subrCode(idx int) []byte {
	if idx < 0 || idx >= len(p.rawSubrs) || p.rawSubrs[idx] == nil {
		return nil
	}
	if cached := p.subrs[idx].Load(); cached != nil {
		return *cached
	}
	dec := t1CharString(p.rawSubrs[idx], p.lenIV)
	p.subrs[idx].Store(&dec)
	return dec
}

// next 读取下一个PostScript词项
// 返回: string 词项
func (s *t1Scanner) next() string {
	for s.pos < len(s.data) {
		if t1Space(s.data[s.pos]) {
			s.pos++
			continue
		}
		if s.data[s.pos] == '%' {
			for s.pos < len(s.data) && s.data[s.pos] != '\n' && s.data[s.pos] != '\r' {
				s.pos++
			}
			continue
		}
		break
	}
	if s.pos >= len(s.data) {
		return ""
	}
	start := s.pos
	c := s.data[s.pos]
	if c == '(' {
		depth := 1
		s.pos++
		for s.pos < len(s.data) && depth > 0 {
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
	if c == '[' || c == ']' || c == '{' || c == '}' || c == '<' || c == '>' {
		s.pos++
		return string(s.data[start:s.pos])
	}
	if c == '/' {
		s.pos++
	}
	for s.pos < len(s.data) && !t1Space(s.data[s.pos]) && !t1Delim(s.data[s.pos]) {
		s.pos++
	}
	return string(s.data[start:s.pos])
}

// binary 跳过单个空白后读取指定长度二进制数据
// 入参: length 数据长度
// 返回: []byte 数据切片, error 越界错误
func (s *t1Scanner) binary(length int) ([]byte, error) {
	if s.pos >= len(s.data) || !t1Space(s.data[s.pos]) {
		return nil, fmt.Errorf("missing Type1 binary delimiter")
	}
	if s.data[s.pos] == '\r' && s.pos+1 < len(s.data) && s.data[s.pos+1] == '\n' {
		s.pos += 2
	} else {
		s.pos++
	}
	if length < 0 || length > len(s.data)-s.pos {
		return nil, fmt.Errorf("truncated Type1 binary block")
	}
	out := s.data[s.pos : s.pos+length]
	s.pos += length
	return out, nil
}

// advance 执行Type1字形前导指令取得水平字宽
// 入参: gid 字形编号
// 返回: float64 设计单位字宽, bool 是否有效
func (p *type1Program) advance(gid uint16) (float64, bool) {
	if int(gid) >= len(p.rawGlyphs) {
		return 0, false
	}
	vm := type1VM{prog: p, mat: p.fontMatrix, widthOnly: true}
	_, _ = vm.exec(p.glyphCode(gid))
	return vm.width, vm.hasWidth
}

// hasOutline 轻量探测Type1字形是否包含非空字节码，无需触发解密
// 入参: gid 字形编号
// 返回: bool 是否包含轮廓
func (p *type1Program) hasOutline(gid uint16) bool {
	if int(gid) >= len(p.rawGlyphs) {
		return false
	}
	raw := p.rawGlyphs[gid]
	if p.lenIV >= 0 {
		return len(raw) > p.lenIV
	}
	return len(raw) > 0
}

// outline 执行Type1字形字节码输出1-EM空间矢量轮廓
// 入参: gid 字形编号, mat 字体矩阵
// 返回: gfxgo.Path 轮廓路径, error 执行错误
func (p *type1Program) outline(gid uint16, mat [6]float64) (gfxgo.Path, error) {
	if int(gid) >= len(p.rawGlyphs) {
		return gfxgo.Path{}, nil
	}
	vm := type1VM{prog: p, mat: mat}
	if _, err := vm.exec(p.glyphCode(gid)); err != nil {
		return gfxgo.Path{}, err
	}
	if vm.open {
		vm.pb.Close()
	}
	return vm.pb.Build(), nil
}

// push 压入操作数到Type1栈
// 入参: v 数值
func (vm *type1VM) push(v float64) {
	if vm.n < len(vm.stack) {
		vm.stack[vm.n] = v
		vm.n++
	}
}

// moveTo 移动到相对点（Flex模式下记录中间控制点）
// 入参: dx X偏移, dy Y偏移
func (vm *type1VM) moveTo(dx, dy float64) {
	vm.x += dx
	vm.y += dy
	if vm.flexMode {
		vm.flexPoints = append(vm.flexPoints, [2]float64{vm.x, vm.y})
		return
	}
	if vm.open {
		vm.pb.Close()
	}
	vm.pb.MoveTo(applyFontMatrix(vm.mat, vm.x, vm.y))
	vm.open = true
}

// lineTo 绘制相对直线
// 入参: dx X偏移, dy Y偏移
func (vm *type1VM) lineTo(dx, dy float64) {
	if !vm.open {
		vm.pb.MoveTo(applyFontMatrix(vm.mat, vm.x, vm.y))
		vm.open = true
	}
	vm.x += dx
	vm.y += dy
	vm.pb.LineTo(applyFontMatrix(vm.mat, vm.x, vm.y))
}

// curveTo 绘制相对三次贝塞尔曲线
// 入参: dx1 控制点1X增量, dy1 控制点1Y增量, dx2 控制点2X增量, dy2 控制点2Y增量, dx3 终点X增量, dy3 终点Y增量
func (vm *type1VM) curveTo(dx1, dy1, dx2, dy2, dx3, dy3 float64) {
	if !vm.open {
		vm.pb.MoveTo(applyFontMatrix(vm.mat, vm.x, vm.y))
		vm.open = true
	}
	x1, y1 := vm.x+dx1, vm.y+dy1
	x2, y2 := x1+dx2, y1+dy2
	x3, y3 := x2+dx3, y2+dy3
	vm.x, vm.y = x3, y3
	vm.pb.CubicTo(
		applyFontMatrix(vm.mat, x1, y1),
		applyFontMatrix(vm.mat, x2, y2),
		applyFontMatrix(vm.mat, x3, y3),
	)
}

// hasActiveSubr 检查子程序编号是否已在当前调用栈中
// 入参: idx 子程序编号
// 返回: bool 是否存在循环调用
func (vm *type1VM) hasActiveSubr(idx int) bool {
	for _, k := range vm.activeSubrs {
		if k == idx {
			return true
		}
	}
	return false
}

// exec 解释执行Type1字节码
// 入参: code 字节码切片
// 返回: bool 是否遇到endchar, error 执行错误
func (vm *type1VM) exec(code []byte) (bool, error) {
	for pc := 0; pc < len(code); {
		b := code[pc]
		pc++
		if b >= 32 {
			var v float64
			switch {
			case b <= 246:
				v = float64(int(b) - 139)
			case b <= 250:
				if pc >= len(code) {
					return false, fmt.Errorf("truncated Type1 pos int")
				}
				v = float64((int(b)-247)*256 + int(code[pc]) + 108)
				pc++
			case b <= 254:
				if pc >= len(code) {
					return false, fmt.Errorf("truncated Type1 neg int")
				}
				v = float64(-(int(b)-251)*256 - int(code[pc]) - 108)
				pc++
			default:
				if pc+4 > len(code) {
					return false, fmt.Errorf("truncated Type1 int32")
				}
				v = float64(int32(binary.BigEndian.Uint32(code[pc:])))
				pc += 4
			}
			vm.push(v)
			continue
		}
		switch b {
		case 1, 3:
			vm.n = 0
		case 4:
			if vm.n >= 1 {
				vm.moveTo(0, vm.stack[0])
			}
			vm.n = 0
		case 5:
			if vm.n >= 2 {
				vm.lineTo(vm.stack[0], vm.stack[1])
			}
			vm.n = 0
		case 6:
			if vm.n >= 1 {
				vm.lineTo(vm.stack[0], 0)
			}
			vm.n = 0
		case 7:
			if vm.n >= 1 {
				vm.lineTo(0, vm.stack[0])
			}
			vm.n = 0
		case 8:
			if vm.n >= 6 {
				vm.curveTo(vm.stack[0], vm.stack[1], vm.stack[2], vm.stack[3], vm.stack[4], vm.stack[5])
			}
			vm.n = 0
		case 9:
			if vm.open {
				vm.pb.Close()
				vm.open = false
			}
			vm.n = 0
		case 10:
			if vm.n >= 1 {
				vm.n--
				idx := int(vm.stack[vm.n])
				if subr := vm.prog.subrCode(idx); subr != nil {
					if vm.hasActiveSubr(idx) {
						return false, fmt.Errorf("cyclic Type1 subroutine")
					}
					vm.activeSubrs = append(vm.activeSubrs, idx)
					done, err := vm.exec(subr)
					vm.activeSubrs = vm.activeSubrs[:len(vm.activeSubrs)-1]
					if err != nil || done {
						return done, err
					}
				}
			}
		case 11:
			return false, nil
		case 13:
			if vm.n >= 2 {
				vm.sbx, vm.sby = vm.stack[0], 0
				vm.x, vm.y = vm.sbx, 0
				vm.width = vm.stack[1]
				vm.hasWidth = true
			}
			vm.n = 0
			if vm.widthOnly {
				return true, nil
			}
		case 14:
			vm.n = 0
			return true, nil
		case 21:
			if vm.n >= 2 {
				vm.moveTo(vm.stack[0], vm.stack[1])
			}
			vm.n = 0
		case 22:
			if vm.n >= 1 {
				vm.moveTo(vm.stack[0], 0)
			}
			vm.n = 0
		case 30:
			if vm.n >= 4 {
				vm.curveTo(0, vm.stack[0], vm.stack[1], vm.stack[2], vm.stack[3], 0)
			}
			vm.n = 0
		case 31:
			if vm.n >= 4 {
				vm.curveTo(vm.stack[0], 0, vm.stack[1], vm.stack[2], 0, vm.stack[3])
			}
			vm.n = 0
		case 12:
			if pc >= len(code) {
				return false, fmt.Errorf("truncated Type1 escape")
			}
			esc := code[pc]
			pc++
			if vm.execEscape(esc) {
				return true, nil
			}
		default:
			vm.n = 0
		}
	}
	return false, nil
}

// execEscape 执行Type1 12前缀转义指令
// 入参: esc 转义码
// 返回: bool 是否终止字形
func (vm *type1VM) execEscape(esc byte) bool {
	switch esc {
	case 0, 1, 2:
		vm.n = 0
	case 6:
		if vm.n >= 5 && vm.seacDepth == 0 {
			asb, adx, ady := vm.stack[0], vm.stack[1], vm.stack[2]
			bchar, achar := int(vm.stack[3]), int(vm.stack[4])
			vm.n = 0
			vm.runSeac(asb, adx, ady, bchar, achar)
			return true
		}
		vm.n = 0
		return true
	case 7:
		if vm.n >= 4 {
			vm.sbx, vm.sby = vm.stack[0], vm.stack[1]
			vm.x, vm.y = vm.sbx, vm.sby
			vm.width = vm.stack[2]
			vm.hasWidth = true
		}
		vm.n = 0
		if vm.widthOnly {
			return true
		}
	case 12:
		if vm.n >= 2 {
			vm.n--
			if vm.stack[vm.n] != 0 {
				vm.stack[vm.n-1] /= vm.stack[vm.n]
			} else {
				vm.stack[vm.n-1] = 0
			}
		}
	case 16:
		if vm.n < 2 {
			vm.n = 0
			return false
		}
		other := int(vm.stack[vm.n-1])
		nArgs := int(vm.stack[vm.n-2])
		vm.n -= 2
		if nArgs < 0 || nArgs > vm.n {
			nArgs = vm.n
		}
		args := make([]float64, nArgs)
		copy(args, vm.stack[vm.n-nArgs:vm.n])
		vm.n -= nArgs
		vm.psStack = vm.psStack[:0]
		switch other {
		case 1:
			vm.flexMode = true
			vm.flexStartX, vm.flexStartY = vm.x, vm.y
			vm.flexPoints = vm.flexPoints[:0]
		case 2:
		case 0:
			vm.flexMode = false
			if len(vm.flexPoints) >= 7 {
				pts := vm.flexPoints[len(vm.flexPoints)-6:]
				if !vm.open {
					vm.pb.MoveTo(applyFontMatrix(vm.mat, vm.flexStartX, vm.flexStartY))
					vm.open = true
				}
				vm.pb.CubicTo(
					applyFontMatrix(vm.mat, pts[0][0], pts[0][1]),
					applyFontMatrix(vm.mat, pts[1][0], pts[1][1]),
					applyFontMatrix(vm.mat, pts[2][0], pts[2][1]),
				)
				vm.pb.CubicTo(
					applyFontMatrix(vm.mat, pts[3][0], pts[3][1]),
					applyFontMatrix(vm.mat, pts[4][0], pts[4][1]),
					applyFontMatrix(vm.mat, pts[5][0], pts[5][1]),
				)
				vm.x, vm.y = pts[5][0], pts[5][1]
			}
			vm.flexPoints = vm.flexPoints[:0]
			if len(args) >= 3 {
				vm.psStack = append(vm.psStack, args[2], args[1])
			}
		case 3:
			vm.psStack = append(vm.psStack, 3)
		default:
			for i := len(args) - 1; i >= 0; i-- {
				vm.psStack = append(vm.psStack, args[i])
			}
		}
	case 17:
		if len(vm.psStack) > 0 {
			v := vm.psStack[len(vm.psStack)-1]
			vm.psStack = vm.psStack[:len(vm.psStack)-1]
			vm.push(v)
		} else {
			vm.push(0)
		}
	case 33:
		if vm.n >= 2 {
			vm.x, vm.y = vm.stack[0], vm.stack[1]
		}
		vm.n = 0
	}
	return false
}

// runSeac 合成Type1标准编码复合字形
// 入参: asb 附加字形左边界, adx X偏移, ady Y偏移, bchar 基础字符码, achar 附加字符码
func (vm *type1VM) runSeac(asb, adx, ady float64, bchar, achar int) {
	if bchar < 0 || bchar >= 256 || achar < 0 || achar >= 256 {
		return
	}
	vm.seacDepth++
	defer func() { vm.seacDepth-- }()
	bName := type1StandardEncoding[bchar]
	aName := type1StandardEncoding[achar]
	if gid, ok := vm.prog.nameToGID[bName]; ok {
		sub := type1VM{prog: vm.prog, mat: vm.mat, seacDepth: vm.seacDepth}
		if _, err := sub.exec(vm.prog.glyphCode(gid)); err == nil {
			if sub.open {
				sub.pb.Close()
			}
			vm.pb.AddPath(sub.pb.Build(), gfxgo.Identity())
		}
	}
	if gid, ok := vm.prog.nameToGID[aName]; ok {
		dx := adx - asb + vm.sbx
		shiftMat := mulAffine(vm.mat, [6]float64{1, 0, 0, 1, dx, ady + vm.sby})
		sub := type1VM{prog: vm.prog, mat: shiftMat, seacDepth: vm.seacDepth}
		if _, err := sub.exec(vm.prog.glyphCode(gid)); err == nil {
			if sub.open {
				sub.pb.Close()
			}
			vm.pb.AddPath(sub.pb.Build(), gfxgo.Identity())
		}
	}
}
