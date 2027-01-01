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
	"compress/lzw"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
)

// contentArgKind 表示内容流值类型操作数的具体类型，消除数值、名称、字节串与TJ数组的接口装箱
const (
	contentArgObj uint8 = iota
	contentArgInt
	contentArgReal
	contentArgName
	contentArgBool
	contentArgNull
	contentArgBytes
	contentArgTJ
	contentArgMCID
)

// 内容流值类型操作数与TJ元素的内部来源与类型标记位
const (
	argFlagSrc uint8 = 1 << iota
	tjFlagNum  uint8 = 1 << 0
	tjFlagSrc  uint8 = 1 << 1
)

// inlineImageKeys 保存内联图像字典缩写键到标准PDF键名的映射
var inlineImageKeys = map[Name]Name{"BPC": "BitsPerComponent", "CS": "ColorSpace", "D": "Decode", "DP": "DecodeParms", "F": "Filter", "H": "Height", "IM": "ImageMask", "I": "Interpolate", "W": "Width"}

// inlineImageColorSpaceAliases 保存内联图像颜色空间缩写到标准名称的映射
var inlineImageColorSpaceAliases = map[Name]Name{"G": "DeviceGray", "RGB": "DeviceRGB", "CMYK": "DeviceCMYK", "I": "Indexed"}

// tjItem 表示TJ数组或数值数组中的16B零指针扁平元素，数值以bit模式存放、字节串以Arena偏移与长度索引
type tjItem struct {
	val   uint64
	flags uint8
}

// contentArgArena 集中存放单次内容流扫描或表单重放期间的字符串、TJ项与复杂对象切片
type contentArgArena struct {
	src  []byte
	str  []byte
	tj   []tjItem
	objs []Object
}

// Operation 保存内容流操作符及其操作数，不解释或执行操作
// BI操作将完整内联图像作为唯一的Stream操作数交付，字典缩写已展开
type Operation struct {
	Operator string
	Operands []Object
	Offset   int64
}

// contentImageSamples 缓存独立图像样本流及是否恢复了缺失的结束码
type contentImageSamples struct {
	stream    *Stream
	recovered bool
}

// missingColorSpaceResourceError 表示颜色空间资源字典中不存在指定名称
type missingColorSpaceResourceError struct {
	name Name
}

// inlineByteReader 限制解码器预读，避免读取内联图像后的内容操作符
type inlineByteReader struct {
	ctx  context.Context
	data []byte
	pos  int
}

// contentArg 保存内容流操作数的32B值类型表示，数值、名称、字节串与TJ数组通过Arena索引避免堆分配与指针扫描
type contentArg struct {
	name  Name
	val   uint64
	kind  uint8
	flags uint8
}

// WalkOperations 顺序解析内容操作，未知操作符交由调用方处理
// 入参: ctx 取消上下文, data 内容流, visit 操作访问函数
// 返回: error 错误信息
func WalkOperations(ctx context.Context, data []byte, visit func(Operation) error) error {
	return walkOperations(ctx, data, visit, nil, nil, false)
}

// makeIntArg 构造整数型contentArg
// 入参: iv 整数值
// 返回: contentArg 值类型操作数
func makeIntArg(iv int64) contentArg {
	return contentArg{kind: contentArgInt, val: uint64(iv)}
}

// makeRealArg 构造浮点型contentArg
// 入参: rv 浮点值
// 返回: contentArg 值类型操作数
func makeRealArg(rv float64) contentArg {
	return contentArg{kind: contentArgReal, val: math.Float64bits(rv)}
}

// makeObjArg 将复杂PDF对象写入Arena并返回索引型contentArg
// 入参: arena 当前操作数Arena, obj PDF对象
// 返回: contentArg 值类型操作数
func makeObjArg(arena *contentArgArena, obj Object) contentArg {
	idx := len(arena.objs)
	arena.objs = append(arena.objs, obj)
	return contentArg{kind: contentArgObj, val: uint64(idx)}
}

// makeTJNum 构造数值型零指针tjItem
// 入参: v 浮点数值
// 返回: tjItem 零指针元素
func makeTJNum(v float64) tjItem {
	return tjItem{val: math.Float64bits(v), flags: tjFlagNum}
}

// makeTJBytes 构造指向src或str Arena的字节串型零指针tjItem
// 入参: start 起始字节偏移, length 字节长度, fromSrc 是否直接引用原内容流切片
// 返回: tjItem 零指针元素
func makeTJBytes(start, length int, fromSrc bool) tjItem {
	flags := uint8(0)
	if fromSrc {
		flags = tjFlagSrc
	}
	return tjItem{val: uint64(uint32(start))<<32 | uint64(uint32(length)), flags: flags}
}

// contentArgsNumbersInto 将值类型操作数切片批量提取至目标float64切片，零堆分配与接口拆箱
// 入参: args 值类型操作数切片, arena 当前操作数Arena, dst 目标数值切片
// 返回: error 数量不匹配或非数字错误
func contentArgsNumbersInto(args []contentArg, arena *contentArgArena, dst []float64) error {
	if len(args) != len(dst) {
		return fmt.Errorf("expected %d operands, got %d", len(dst), len(args))
	}
	for i, arg := range args {
		switch arg.kind {
		case contentArgInt:
			dst[i] = float64(int64(arg.val))
		case contentArgReal:
			fv := math.Float64frombits(arg.val)
			if math.IsNaN(fv) || math.IsInf(fv, 0) {
				return fmt.Errorf("nonfinite operand")
			}
			dst[i] = fv
		case contentArgObj:
			v, err := numberOperand(arg.asObject(arena))
			if err != nil {
				return err
			}
			dst[i] = v
		default:
			return fmt.Errorf("nonnumeric operand")
		}
	}
	return nil
}

// contentArgFromObject 将Object接口转换为32B值类型操作数
// 入参: obj PDF对象, arena 复杂对象存储Arena
// 返回: contentArg 值类型操作数
func contentArgFromObject(obj Object, arena *contentArgArena) contentArg {
	switch v := obj.(type) {
	case nil:
		return contentArg{kind: contentArgNull}
	case Integer:
		return contentArg{kind: contentArgInt, val: uint64(v)}
	case Real:
		return contentArg{kind: contentArgReal, val: math.Float64bits(float64(v))}
	case Name:
		return contentArg{kind: contentArgName, name: v}
	case Boolean:
		if v {
			return contentArg{kind: contentArgBool, val: 1}
		}
		return contentArg{kind: contentArgBool}
	default:
		return makeObjArg(arena, obj)
	}
}

// internContentName 将高频标准PDF名称、结构标记名与常见资源名映射为静态Name常量，避免高频字符串分配
// 入参: raw 原始名称字节
// 返回: Name 规范名称
func internContentName(raw []byte) Name {
	switch len(raw) {
	case 1:
		switch raw[0] {
		case 'P':
			return "P"
		case 'H':
			return "H"
		case 'L':
			return "L"
		}
	case 2:
		switch string(raw) {
		case "OC":
			return "OC"
		case "H1":
			return "H1"
		case "H2":
			return "H2"
		case "H3":
			return "H3"
		case "H4":
			return "H4"
		case "H5":
			return "H5"
		case "H6":
			return "H6"
		case "LI":
			return "LI"
		case "TR":
			return "TR"
		case "TH":
			return "TH"
		case "TD":
			return "TD"
		case "Tx":
			return "Tx"
		case "F0":
			return "F0"
		case "F1":
			return "F1"
		case "F2":
			return "F2"
		case "F3":
			return "F3"
		case "F4":
			return "F4"
		case "F5":
			return "F5"
		case "F6":
			return "F6"
		case "F7":
			return "F7"
		case "F8":
			return "F8"
		case "F9":
			return "F9"
		case "X0":
			return "X0"
		case "X1":
			return "X1"
		case "X2":
			return "X2"
		case "X3":
			return "X3"
		case "X4":
			return "X4"
		case "P0":
			return "P0"
		case "P1":
			return "P1"
		case "P2":
			return "P2"
		case "R1":
			return "R1"
		case "R2":
			return "R2"
		case "R3":
			return "R3"
		case "R4":
			return "R4"
		case "R5":
			return "R5"
		case "R6":
			return "R6"
		case "R7":
			return "R7"
		case "R8":
			return "R8"
		case "R9":
			return "R9"
		}
	case 3:
		switch string(raw) {
		case "Div":
			return "Div"
		case "Art":
			return "Art"
		case "Alt":
			return "Alt"
		case "Lbl":
			return "Lbl"
		case "Lab":
			return "Lab"
		case "GS0":
			return "GS0"
		case "GS1":
			return "GS1"
		case "GS2":
			return "GS2"
		case "GS3":
			return "GS3"
		case "GS4":
			return "GS4"
		case "GS5":
			return "GS5"
		case "GS6":
			return "GS6"
		case "GS7":
			return "GS7"
		case "GS8":
			return "GS8"
		case "GS9":
			return "GS9"
		case "gs0":
			return "gs0"
		case "gs1":
			return "gs1"
		case "gs2":
			return "gs2"
		case "gs3":
			return "gs3"
		case "Im0":
			return "Im0"
		case "Im1":
			return "Im1"
		case "Im2":
			return "Im2"
		case "Im3":
			return "Im3"
		case "Im4":
			return "Im4"
		case "Im5":
			return "Im5"
		case "Fm0":
			return "Fm0"
		case "Fm1":
			return "Fm1"
		case "Fm2":
			return "Fm2"
		case "Fm3":
			return "Fm3"
		case "TT0":
			return "TT0"
		case "TT1":
			return "TT1"
		case "TT2":
			return "TT2"
		case "TT3":
			return "TT3"
		case "TT4":
			return "TT4"
		case "TT5":
			return "TT5"
		case "CS0":
			return "CS0"
		case "CS1":
			return "CS1"
		case "CS2":
			return "CS2"
		case "MC0":
			return "MC0"
		case "MC1":
			return "MC1"
		case "MC2":
			return "MC2"
		case "OC0":
			return "OC0"
		case "OC1":
			return "OC1"
		case "F10":
			return "F10"
		case "F11":
			return "F11"
		case "F12":
			return "F12"
		case "F13":
			return "F13"
		case "F14":
			return "F14"
		case "F15":
			return "F15"
		case "F16":
			return "F16"
		case "Sh0":
			return "Sh0"
		case "Sh1":
			return "Sh1"
		}
	case 4:
		switch string(raw) {
		case "MCID":
			return "MCID"
		case "Span":
			return "Span"
		case "Sect":
			return "Sect"
		case "Part":
			return "Part"
		case "Link":
			return "Link"
		case "Form":
			return "Form"
		case "Lang":
			return "Lang"
		case "BBox":
			return "BBox"
		case "Type":
			return "Type"
		case "C0_0":
			return "C0_0"
		case "C0_1":
			return "C0_1"
		case "C0_2":
			return "C0_2"
		case "C2_0":
			return "C2_0"
		case "C2_1":
			return "C2_1"
		case "T1_0":
			return "T1_0"
		case "T1_1":
			return "T1_1"
		case "T1_2":
			return "T1_2"
		}
	default:
		switch string(raw) {
		case "Artifact":
			return "Artifact"
		case "Figure":
			return "Figure"
		case "Table":
			return "Table"
		case "LBody":
			return "LBody"
		case "Caption":
			return "Caption"
		case "NonStruct":
			return "NonStruct"
		case "ActualText":
			return "ActualText"
		case "Subtype":
			return "Subtype"
		case "Header":
			return "Header"
		case "Footer":
			return "Footer"
		case "Layout":
			return "Layout"
		case "Pagination":
			return "Pagination"
		case "Background":
			return "Background"
		case "Watermark":
			return "Watermark"
		case "DeviceGray":
			return "DeviceGray"
		case "DeviceRGB":
			return "DeviceRGB"
		case "DeviceCMYK":
			return "DeviceCMYK"
		case "Pattern":
			return "Pattern"
		case "CalRGB":
			return "CalRGB"
		case "CalGray":
			return "CalGray"
		case "ICCBased":
			return "ICCBased"
		case "Indexed":
			return "Indexed"
		case "Separation":
			return "Separation"
		case "DeviceN":
			return "DeviceN"
		case "Normal":
			return "Normal"
		case "Multiply":
			return "Multiply"
		case "Screen":
			return "Screen"
		case "Overlay":
			return "Overlay"
		case "Darken":
			return "Darken"
		case "Lighten":
			return "Lighten"
		case "RelativeColorimetric":
			return "RelativeColorimetric"
		case "Perceptual":
			return "Perceptual"
		case "Saturation":
			return "Saturation"
		case "AbsoluteColorimetric":
			return "AbsoluteColorimetric"
		}
	}
	return Name(raw)
}

// walkOperationsBorrowed 零拷贝顺序解析内容操作，调用方不得持久化保留Operation.Operands切片
// 入参: ctx 取消上下文, data 内容流, visit 操作访问函数
// 返回: error 解析或访问错误
func walkOperationsBorrowed(ctx context.Context, data []byte, visit func(Operation) error) error {
	return walkOperations(ctx, data, visit, nil, nil, true)
}

// walkOperations 解析内容流，并在内联图像引用命名颜色空间时使用当前资源作用域
// 入参: ctx 取消上下文, data 内容流, visit 操作访问函数, resolve 颜色空间解析器, warning 可恢复诊断, borrowed 是否允许复用操作数切片
// 返回: error 解析或访问错误
func walkOperations(ctx context.Context, data []byte, visit func(Operation) error, resolve func(Object) (Object, error), warning func(Diagnostic), borrowed bool) error {
	return walkOperationsReader(ctx, data, visit, resolve, warning, borrowed, nil)
}

// walkOperationsReader 按阅读器流预算配置解析内容流，将值类型操作数转换后交付访问回调
// 入参: ctx 取消上下文, data 内容流, visit 操作访问函数, resolve 颜色空间解析器, warning 可恢复诊断, borrowed 是否允许复用操作数切片, reader 关联阅读器
// 返回: error 解析或访问错误
func walkOperationsReader(ctx context.Context, data []byte, visit func(Operation) error, resolve func(Object) (Object, error), warning func(Diagnostic), borrowed bool, reader *Reader) error {
	if visit == nil {
		return fmt.Errorf("missing operation visitor")
	}
	var objBuf []Object
	return walkContentArgsArenaReader(ctx, data, func(op string, args []contentArg, arena *contentArgArena, offset int64) error {
		var values []Object
		if len(args) != 0 {
			if borrowed {
				if cap(objBuf) < len(args) {
					objBuf = make([]Object, len(args))
				} else {
					objBuf = objBuf[:len(args)]
				}
				for i, arg := range args {
					objBuf[i] = arg.toObject(arena)
				}
				values = objBuf[:len(args):len(args)]
			} else {
				values = make([]Object, len(args))
				for i, arg := range args {
					values[i] = arg.toObject(arena)
				}
			}
		}
		err := visit(Operation{Operator: op, Operands: values, Offset: offset})
		if borrowed && len(objBuf) != 0 {
			clear(objBuf)
			objBuf = objBuf[:0]
		}
		return err
	}, resolve, warning, reader)
}

// walkContentArgsArenaReader 使用栈上32B值类型操作数切片与集中Arena单遍扫描内容流，数值、名称、字节串与TJ数组零装箱
// 入参: ctx 取消上下文, data 内容流, visit 操作回调（args与arena仅在单次回调内有效）, resolve 内联图像颜色空间解析器, warning 可恢复诊断, reader 关联阅读器
// 返回: error 解析或访问错误
func walkContentArgsArenaReader(ctx context.Context, data []byte, visit func(op string, args []contentArg, arena *contentArgArena, offset int64) error, resolve func(Object) (Object, error), warning func(Diagnostic), reader *Reader) error {
	if ctx == nil {
		return fmt.Errorf("invalid content context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if visit == nil {
		return fmt.Errorf("missing operation visitor")
	}
	maxStreamBytes, maxFilterChain := effectiveStreamLimits(reader, nil)
	p := objectParser{data: data, warning: warning, content: true}
	var argStack [16]contentArg
	args := argStack[:0]
	var tjStack [32]tjItem
	var strStack [256]byte
	var objStack [4]Object
	arena := contentArgArena{
		src:  data,
		str:  strStack[:0],
		tj:   tjStack[:0],
		objs: objStack[:0],
	}
	compatibility := 0
	dataLen := len(data)
	for steps := 0; ; steps++ {
		if steps&255 == 255 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		for p.pos < dataLen {
			b := data[p.pos]
			if isSpace(b) {
				p.pos++
			} else if b == '%' {
				for p.pos < dataLen && data[p.pos] != '\r' && data[p.pos] != '\n' {
					p.pos++
				}
			} else {
				break
			}
		}
		if p.pos == dataLen {
			if len(args) != 0 {
				if warning == nil {
					return p.fail("content ends with unused operands")
				}
				warning(Diagnostic{Offset: int64(p.pos), Message: "content ends with unused operands"})
			}
			return ctx.Err()
		}
		start := p.pos
		b := data[start]
		if b >= '0' && b <= '9' || b == '-' || b == '+' || b == '.' {
			p.pos++
			for p.pos < dataLen && !isDelimiter(data[p.pos]) {
				p.pos++
			}
			raw := data[start:p.pos]
			if iv, ok := parseFastInt(raw); ok {
				args = append(args, contentArg{kind: contentArgInt, val: uint64(iv)})
				continue
			}
			if rv, ok := parseFastReal(raw); ok {
				args = append(args, contentArg{kind: contentArgReal, val: math.Float64bits(rv)})
				continue
			}
			p.pos = start
			obj, err := p.object()
			if err != nil {
				return err
			}
			args = append(args, contentArgFromObject(obj, &arena))
			continue
		}
		if b == '/' {
			p.pos++
			nameStart := p.pos
			for p.pos < dataLen && !isDelimiter(data[p.pos]) && data[p.pos] != '#' {
				p.pos++
			}
			if p.pos == dataLen || isDelimiter(data[p.pos]) {
				args = append(args, contentArg{kind: contentArgName, name: internContentName(data[nameStart:p.pos])})
				continue
			}
			p.pos = start
			obj, err := p.name(ctx)
			if err != nil {
				return err
			}
			args = append(args, contentArg{kind: contentArgName, name: obj.(Name)})
			continue
		}
		if b == '(' || (b == '<' && (start+1 >= dataLen || data[start+1] != '<')) {
			if sStart, sLen, fromSrc, nextPos, ok := scanContentString(ctx, data, start, &arena.str); ok {
				p.pos = nextPos
				if uint64(sStart) <= math.MaxUint32 && uint64(sLen) <= math.MaxUint32 {
					flags := uint8(0)
					if fromSrc {
						flags = argFlagSrc
					}
					args = append(args, contentArg{kind: contentArgBytes, val: uint64(uint32(sStart))<<32 | uint64(uint32(sLen)), flags: flags})
				} else if fromSrc {
					args = append(args, makeObjArg(&arena, String(bytes.Clone(data[sStart:sStart+sLen]))))
				} else {
					args = append(args, makeObjArg(&arena, String(bytes.Clone(arena.str[sStart:sStart+sLen]))))
				}
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if b == '[' {
			if sIdx, eIdx, nextPos, ok := scanContentTJArray(ctx, data, start, &arena.tj, &arena.str); ok {
				p.pos = nextPos
				args = append(args, contentArg{kind: contentArgTJ, val: uint64(uint32(sIdx))<<32 | uint64(uint32(eIdx-sIdx))})
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if b == '<' && start+1 < dataLen && data[start+1] == '<' {
			if mcid, nextPos, ok := scanContentMCIDDict(data, start); ok {
				p.pos = nextPos
				args = append(args, contentArg{kind: contentArgMCID, val: uint64(mcid)})
				continue
			}
		}
		if b == '(' || b == '<' || b == '[' {
			var obj Object
			var err error
			if b == '[' && warning != nil {
				obj, err = p.contentArray(ctx)
			} else {
				obj, err = p.objectContext(ctx)
			}
			if err != nil {
				return err
			}
			args = append(args, makeObjArg(&arena, obj))
			continue
		}
		for p.pos < dataLen && !isDelimiter(data[p.pos]) {
			p.pos++
		}
		raw := data[start:p.pos]
		if len(raw) == 4 {
			if raw[0] == 't' && raw[1] == 'r' && raw[2] == 'u' && raw[3] == 'e' {
				args = append(args, contentArg{kind: contentArgBool, val: 1})
				continue
			}
			if raw[0] == 'n' && raw[1] == 'u' && raw[2] == 'l' && raw[3] == 'l' {
				args = append(args, contentArg{kind: contentArgNull})
				continue
			}
		} else if len(raw) == 5 && raw[0] == 'f' && raw[1] == 'a' && raw[2] == 'l' && raw[3] == 's' && raw[4] == 'e' {
			args = append(args, contentArg{kind: contentArgBool})
			continue
		}
		if len(raw) == 0 {
			return p.fail("invalid content operator")
		}
		op := internContentOperator(raw)
		if compatibility == 0 && op == "R" && len(args) >= 2 {
			a1, a2 := args[len(args)-2], args[len(args)-1]
			if a1.kind == contentArgInt && int64(a1.val) >= 0 && a2.kind == contentArgInt && int64(a2.val) >= 0 && int64(a2.val) <= 65535 {
				return p.fail("indirect reference in content stream")
			}
		}
		if warning != nil && compatibility == 0 && !contentOperator(op) {
			for i := 1; i < len(op); i++ {
				ch := op[i]
				if ch == '+' || ch == '-' || ch == '.' || ch >= '0' && ch <= '9' {
					if count := graphicsOperandCount(op[:i]); count >= 0 && len(args) == count {
						p.pos -= len(op) - i
						op = op[:i]
						warning(Diagnostic{Offset: int64(p.pos), Message: "missing separator after content operator " + op})
					}
					break
				}
			}
		}
		if op == "BX" {
			compatibility++
		} else if op == "EX" && compatibility > 0 {
			compatibility--
		}
		if op == "BI" {
			if len(args) != 0 {
				return p.fail("inline image has operands")
			}
			stream, err := p.inlineImage(ctx, resolve, maxStreamBytes, maxFilterChain)
			if err != nil {
				return err
			}
			args = append(args, makeObjArg(&arena, stream))
		}
		if err := visit(op, args, &arena, int64(start)); err != nil {
			return fmt.Errorf("content offset %d: %w", start, err)
		}
		clear(args)
		args = args[:0]
		if len(arena.tj) != 0 {
			if cap(arena.tj) > 4096 {
				arena.tj = tjStack[:0]
			} else {
				arena.tj = arena.tj[:0]
			}
		}
		if len(arena.str) != 0 {
			if cap(arena.str) > 65536 {
				arena.str = strStack[:0]
			} else {
				arena.str = arena.str[:0]
			}
		}
		if len(arena.objs) != 0 {
			clear(arena.objs)
			if cap(arena.objs) > 256 {
				arena.objs = objStack[:0]
			} else {
				arena.objs = arena.objs[:0]
			}
		}
	}
}

// scanContentString 零装箱解析内容流字面串或十六进制串，返回Arena或源流中的偏移范围
// 入参: ctx 取消上下文, data 内容流字节, pos 起始偏移, scratch 可复用转义解码缓冲
// 返回: int 起始字节偏移, int 字节长度, bool 是否直接引用源流data, int 结束偏移, bool 是否成功
func scanContentString(ctx context.Context, data []byte, pos int, scratch *[]byte) (int, int, bool, int, bool) {
	n := len(data)
	if pos >= n {
		return 0, 0, false, pos, false
	}
	if data[pos] == '<' {
		if pos+1 < n && data[pos+1] == '<' {
			return 0, 0, false, pos, false
		}
		i := pos + 1
		base := len(*scratch)
		buf := *scratch
		high := -1
		for i < n {
			if (i-pos)&255 == 255 && ctx != nil && ctx.Err() != nil {
				*scratch = buf[:base]
				return 0, 0, false, pos, false
			}
			c := data[i]
			i++
			if c == '>' {
				if high >= 0 {
					buf = append(buf, byte(high<<4))
				}
				*scratch = buf
				return base, len(buf) - base, false, i, true
			}
			if isSpace(c) {
				continue
			}
			var nib int
			switch {
			case c >= '0' && c <= '9':
				nib = int(c - '0')
			case c >= 'a' && c <= 'f':
				nib = int(c-'a') + 10
			case c >= 'A' && c <= 'F':
				nib = int(c-'A') + 10
			default:
				*scratch = buf[:base]
				return 0, 0, false, pos, false
			}
			if high < 0 {
				high = nib
			} else {
				buf = append(buf, byte(high<<4|nib))
				high = -1
			}
		}
		*scratch = buf[:base]
		return 0, 0, false, pos, false
	}
	if data[pos] != '(' {
		return 0, 0, false, pos, false
	}
	i := pos + 1
	for i < n {
		if (i-pos)&255 == 255 && ctx != nil && ctx.Err() != nil {
			return 0, 0, false, pos, false
		}
		c := data[i]
		if c == ')' {
			return pos + 1, i - (pos + 1), true, i + 1, true
		}
		if c == '\\' || c == '(' || c == '\r' {
			break
		}
		i++
	}
	if i >= n {
		return 0, 0, false, pos, false
	}
	base := len(*scratch)
	buf := append(*scratch, data[pos+1:i]...)
	depth := 1
	for i < n {
		if (i-pos)&255 == 255 && ctx != nil && ctx.Err() != nil {
			*scratch = buf[:base]
			return 0, 0, false, pos, false
		}
		c := data[i]
		i++
		switch c {
		case '(':
			depth++
			buf = append(buf, '(')
		case ')':
			depth--
			if depth == 0 {
				*scratch = buf
				return base, len(buf) - base, false, i, true
			}
			buf = append(buf, ')')
		case '\r':
			if i < n && data[i] == '\n' {
				i++
			}
			buf = append(buf, '\n')
		case '\\':
			if i >= n {
				*scratch = buf[:base]
				return 0, 0, false, pos, false
			}
			esc := data[i]
			i++
			switch esc {
			case 'n':
				buf = append(buf, '\n')
			case 'r':
				buf = append(buf, '\r')
			case 't':
				buf = append(buf, '\t')
			case 'b':
				buf = append(buf, '\b')
			case 'f':
				buf = append(buf, '\f')
			case '(', ')', '\\':
				buf = append(buf, esc)
			case '\r':
				if i < n && data[i] == '\n' {
					i++
				}
			case '\n':
			default:
				if esc >= '0' && esc <= '7' {
					val := int(esc - '0')
					for k := 0; k < 2 && i < n && data[i] >= '0' && data[i] <= '7'; k++ {
						val = val*8 + int(data[i]-'0')
						i++
					}
					buf = append(buf, byte(val))
				} else {
					buf = append(buf, esc)
				}
			}
		default:
			buf = append(buf, c)
		}
	}
	*scratch = buf[:base]
	return 0, 0, false, pos, false
}

// scanContentTJArray 零装箱解析仅含字符串与有限数字的PDF内容流数组，遇复杂元素或超大偏移回退通用解析
// 入参: ctx 取消上下文, data 内容流字节, pos 起始偏移, items 复用零指针元素切片, strBuf 复用字符串解码缓冲
// 返回: int 起始下标, int 结束下标, int 结束偏移, bool 是否成功
func scanContentTJArray(ctx context.Context, data []byte, pos int, items *[]tjItem, strBuf *[]byte) (int, int, int, bool) {
	n := len(data)
	if pos >= n || data[pos] != '[' {
		return 0, 0, pos, false
	}
	baseItems := len(*items)
	baseStr := len(*strBuf)
	out := *items
	i := pos + 1
	for steps := 0; ; steps++ {
		if steps&255 == 255 && ctx.Err() != nil {
			*items = out[:baseItems]
			*strBuf = (*strBuf)[:baseStr]
			return 0, 0, pos, false
		}
		for i < n {
			b := data[i]
			if isSpace(b) {
				i++
			} else if b == '%' {
				for i < n && data[i] != '\r' && data[i] != '\n' {
					i++
				}
			} else {
				break
			}
		}
		if i >= n {
			*items = out[:baseItems]
			*strBuf = (*strBuf)[:baseStr]
			return 0, 0, pos, false
		}
		b := data[i]
		if b == ']' {
			if uint64(baseItems) > math.MaxUint32 || uint64(len(out)-baseItems) > math.MaxUint32 {
				*items = out[:baseItems]
				*strBuf = (*strBuf)[:baseStr]
				return 0, 0, pos, false
			}
			*items = out
			return baseItems, len(out), i + 1, true
		}
		if b == '(' || (b == '<' && (i+1 >= n || data[i+1] != '<')) {
			sStart, sLen, fromSrc, nextPos, ok := scanContentString(ctx, data, i, strBuf)
			if !ok || uint64(sStart) > math.MaxUint32 || uint64(sLen) > math.MaxUint32 {
				*items = out[:baseItems]
				*strBuf = (*strBuf)[:baseStr]
				return 0, 0, pos, false
			}
			out = append(out, makeTJBytes(sStart, sLen, fromSrc))
			i = nextPos
			continue
		}
		if b >= '0' && b <= '9' || b == '-' || b == '+' || b == '.' {
			numStart := i
			i++
			for i < n && !isDelimiter(data[i]) {
				i++
			}
			tok := data[numStart:i]
			if iv, ok := parseFastInt(tok); ok {
				out = append(out, makeTJNum(float64(iv)))
				continue
			}
			if rv, ok := parseFastReal(tok); ok {
				out = append(out, makeTJNum(rv))
				continue
			}
			*items = out[:baseItems]
			*strBuf = (*strBuf)[:baseStr]
			return 0, 0, pos, false
		}
		*items = out[:baseItems]
		*strBuf = (*strBuf)[:baseStr]
		return 0, 0, pos, false
	}
}

// scanContentMCIDDict 零分配扫描仅含/MCID整数字段的内容流属性字典（<< /MCID n >>）
// 入参: data 内容流字节, pos 起始偏移
// 返回: int64 MCID整数值, int 结束偏移, bool 是否命中快路径
func scanContentMCIDDict(data []byte, pos int) (int64, int, bool) {
	n := len(data)
	if pos+2 > n || data[pos] != '<' || data[pos+1] != '<' {
		return 0, pos, false
	}
	i := pos + 2
	for i < n && isSpace(data[i]) {
		i++
	}
	if i+5 > n || data[i] != '/' || data[i+1] != 'M' || data[i+2] != 'C' || data[i+3] != 'I' || data[i+4] != 'D' {
		return 0, pos, false
	}
	i += 5
	if i < n && !isDelimiter(data[i]) {
		return 0, pos, false
	}
	for i < n && isSpace(data[i]) {
		i++
	}
	numStart := i
	if i < n && (data[i] == '-' || data[i] == '+') {
		i++
	}
	for i < n && data[i] >= '0' && data[i] <= '9' {
		i++
	}
	if i == numStart || (i < n && !isDelimiter(data[i])) {
		return 0, pos, false
	}
	mcid, ok := parseFastInt(data[numStart:i])
	if !ok {
		return 0, pos, false
	}
	for i < n && isSpace(data[i]) {
		i++
	}
	if i+2 > n || data[i] != '>' || data[i+1] != '>' {
		return 0, pos, false
	}
	return mcid, i + 2, true
}

// internContentOperator 将常见标准PDF内容流操作符映射为静态字符串，消除高频堆分配
// 入参: raw 原始操作符字节
// 返回: string 操作符名称
func internContentOperator(raw []byte) string {
	switch len(raw) {
	case 1:
		switch raw[0] {
		case 'q':
			return "q"
		case 'Q':
			return "Q"
		case 'm':
			return "m"
		case 'l':
			return "l"
		case 'c':
			return "c"
		case 'v':
			return "v"
		case 'y':
			return "y"
		case 'h':
			return "h"
		case 'S':
			return "S"
		case 's':
			return "s"
		case 'f':
			return "f"
		case 'F':
			return "F"
		case 'B':
			return "B"
		case 'b':
			return "b"
		case 'n':
			return "n"
		case 'W':
			return "W"
		case 'w':
			return "w"
		case 'J':
			return "J"
		case 'j':
			return "j"
		case 'M':
			return "M"
		case 'd':
			return "d"
		case 'i':
			return "i"
		case 'g':
			return "g"
		case 'G':
			return "G"
		case 'k':
			return "k"
		case 'K':
			return "K"
		case '\'':
			return "'"
		case '"':
			return "\""
		}
	case 2:
		switch uint16(raw[0])<<8 | uint16(raw[1]) {
		case uint16('c')<<8 | 'm':
			return "cm"
		case uint16('r')<<8 | 'e':
			return "re"
		case uint16('f')<<8 | '*':
			return "f*"
		case uint16('B')<<8 | '*':
			return "B*"
		case uint16('b')<<8 | '*':
			return "b*"
		case uint16('W')<<8 | '*':
			return "W*"
		case uint16('B')<<8 | 'T':
			return "BT"
		case uint16('E')<<8 | 'T':
			return "ET"
		case uint16('T')<<8 | 'f':
			return "Tf"
		case uint16('T')<<8 | 'd':
			return "Td"
		case uint16('T')<<8 | 'D':
			return "TD"
		case uint16('T')<<8 | 'm':
			return "Tm"
		case uint16('T')<<8 | 'j':
			return "Tj"
		case uint16('T')<<8 | 'J':
			return "TJ"
		case uint16('T')<<8 | 'c':
			return "Tc"
		case uint16('T')<<8 | 'w':
			return "Tw"
		case uint16('T')<<8 | 'z':
			return "Tz"
		case uint16('T')<<8 | 'L':
			return "TL"
		case uint16('T')<<8 | 'r':
			return "Tr"
		case uint16('T')<<8 | 's':
			return "Ts"
		case uint16('T')<<8 | '*':
			return "T*"
		case uint16('D')<<8 | 'o':
			return "Do"
		case uint16('g')<<8 | 's':
			return "gs"
		case uint16('r')<<8 | 'g':
			return "rg"
		case uint16('R')<<8 | 'G':
			return "RG"
		case uint16('c')<<8 | 's':
			return "cs"
		case uint16('C')<<8 | 'S':
			return "CS"
		case uint16('s')<<8 | 'c':
			return "sc"
		case uint16('S')<<8 | 'C':
			return "SC"
		case uint16('r')<<8 | 'i':
			return "ri"
		case uint16('s')<<8 | 'h':
			return "sh"
		case uint16('B')<<8 | 'I':
			return "BI"
		case uint16('B')<<8 | 'X':
			return "BX"
		case uint16('E')<<8 | 'X':
			return "EX"
		case uint16('M')<<8 | 'P':
			return "MP"
		case uint16('D')<<8 | 'P':
			return "DP"
		case uint16('d')<<8 | '0':
			return "d0"
		case uint16('d')<<8 | '1':
			return "d1"
		case uint16('I')<<8 | 'D':
			return "ID"
		case uint16('E')<<8 | 'I':
			return "EI"
		}
	case 3:
		switch string(raw) {
		case "scn":
			return "scn"
		case "SCN":
			return "SCN"
		case "BDC":
			return "BDC"
		case "BMC":
			return "BMC"
		case "EMC":
			return "EMC"
		}
	}
	return string(raw)
}

// contentOperator 限定可从相邻数字分离的标准内容操作符
// 入参: token 操作符候选
// 返回: bool 是否为已知操作符
func contentOperator(token string) bool {
	if graphicsOperandCount(token) >= 0 {
		return true
	}
	switch token {
	case "d", "ri", "i", "gs", "CS", "cs", "SC", "SCN", "sc", "scn", "sh", "Do", "BI", "Tf", "Tj", "TJ", "'", "\"", "MP", "DP", "BMC", "BDC", "EMC":
		return true
	}
	return false
}

// inlineCCITTLength 按声明行数或块结束标记解码并确定内联数据边界
// 入参: ctx 取消上下文, data 内容流余下数据, dict 图像字典, params 解码参数, resolve 颜色空间解析器, maxBytes 最大解码字节上限
// 返回: int 编码字节数, error 图像、超限、取消或编码错误
func inlineCCITTLength(ctx context.Context, data []byte, dict Dictionary, params Object, resolve func(Object) (Object, error), maxBytes int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	length, err := inlineSampleLength(dict, resolve, maxBytes)
	if err != nil {
		return 0, err
	}
	depth := dict["BitsPerComponent"]
	if depth != Integer(1) && !(depth == nil && dict["ImageMask"] == Boolean(true)) {
		return 0, fmt.Errorf("invalid CCITT component depth")
	}
	source := &inlineByteReader{ctx: ctx, data: data}
	parameters, _ := params.(Dictionary)
	reader, endOfBlock, err := ccittImageReader(source, int(dict["Width"].(Integer)), int(dict["Height"].(Integer)), parameters)
	if err != nil {
		return 0, err
	}
	reader = &contextInput{ctx: ctx, reader: reader}
	if _, err := io.CopyN(io.Discard, reader, int64(length)); err != nil {
		return 0, err
	}
	if endOfBlock {
		var extra [1]byte
		n, err := reader.Read(extra[:])
		if n != 0 {
			return 0, fmt.Errorf("CCITT dimensions differ from image dictionary")
		}
		if err != io.EOF {
			return 0, err
		}
	}
	return source.pos, ctx.Err()
}

// inlineSampleLength 计算未压缩图像逐行字节对齐后的数据长度
// 入参: dict 内联图像字典, resolve 颜色空间解析器, maxBytes 最大字节上限，非正数表示不限
// 返回: int 字节数, error 无效尺寸、颜色空间、超限或整数溢出
func inlineSampleLength(dict Dictionary, resolve func(Object) (Object, error), maxBytes int64) (int, error) {
	w, wok := dict["Width"].(Integer)
	h, hok := dict["Height"].(Integer)
	b, bok := dict["BitsPerComponent"].(Integer)
	components := 0
	space := dict["ColorSpace"]
	switch space {
	case Name("DeviceGray"):
		components = 1
	case Name("DeviceRGB"):
		components = 3
	case Name("DeviceCMYK"):
		components = 4
	}
	if array, ok := space.(Array); ok && len(array) > 0 {
		switch array[0] {
		case Name("DeviceGray"):
			if len(array) == 1 {
				components = 1
			}
		case Name("DeviceRGB"):
			if len(array) == 1 {
				components = 3
			}
		case Name("DeviceCMYK"):
			if len(array) == 1 {
				components = 4
			}
		case Name("Indexed"), Name("Separation"), Name("CalGray"):
			components = 1
		case Name("CalRGB"), Name("Lab"):
			components = 3
		case Name("ICCBased"):
			if len(array) == 2 {
				if s, ok := array[1].(*Stream); ok && s != nil {
					nValue := s.Dictionary["N"]
					if _, ok := nValue.(Reference); ok && resolve != nil {
						var err error
						nValue, err = resolve(nValue)
						if err != nil {
							return 0, err
						}
					}
					if n, ok := nValue.(Integer); ok && (n == 1 || n == 3 || n == 4) {
						components = int(n)
					}
				}
			}
		case Name("DeviceN"):
			if len(array) >= 2 {
				if names, ok := array[1].(Array); ok {
					components = len(names)
				}
			}
		}
	}
	if dict["ImageMask"] == Boolean(true) {
		components = 1
		if !bok {
			b, bok = 1, true
		}
	}
	if !wok || !hok || !bok || w <= 0 || h <= 0 || b != 1 && b != 2 && b != 4 && b != 8 && b != 16 {
		return 0, fmt.Errorf("invalid inline image dimensions or depth")
	}
	if components == 0 {
		return 0, &UnsupportedError{Feature: "inline image color space"}
	}
	limit := uint64(^uint(0) >> 1)
	if uint64(w) > (limit-7)/uint64(components)/uint64(b) {
		return 0, fmt.Errorf("inline image size overflow")
	}
	row := (uint64(w)*uint64(components)*uint64(b) + 7) / 8
	if uint64(h) > limit/row {
		return 0, fmt.Errorf("inline image size overflow")
	}
	total := row * uint64(h)
	if maxBytes > 0 && total > uint64(maxBytes) {
		return 0, fmt.Errorf("inline image %w", ErrStreamLimitExceeded)
	}
	return int(total), nil
}

// inlineFilterLength 根据首层过滤器的结束标记定位压缩数据末尾
// 入参: ctx 取消上下文, data 内容流余下数据, filter 过滤器名称, params 解码参数, warning 可恢复诊断, maxBytes 最大解码字节上限
// 返回: int 压缩字节数, error 无效、超限、取消或未支持的编码
func inlineFilterLength(ctx context.Context, data []byte, filter Name, params Object, warning func(Diagnostic), maxBytes int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	switch filter {
	case "FlateDecode":
		r := bytes.NewReader(data)
		z, err := acquireExactZlibReader(r)
		if err != nil {
			return 0, err
		}
		input := limitStreamReader(&contextInput{ctx: ctx, reader: z}, maxBytes)
		written, err := io.Copy(io.Discard, input)
		closeErr := z.Close()
		releaseExactZlibReader(z)
		if canceled := ctx.Err(); canceled != nil {
			return 0, canceled
		}
		if maxBytes > 0 && written > maxBytes {
			return 0, fmt.Errorf("inline image %w", ErrStreamLimitExceeded)
		}
		if errors.Is(err, zlib.ErrChecksum) && warning != nil {
			warning(Diagnostic{Message: "inline Flate checksum mismatch; complete compressed data retained"})
			err = nil
			if errors.Is(closeErr, zlib.ErrChecksum) {
				closeErr = nil
			}
		}
		if err != nil {
			return 0, err
		}
		return len(data) - r.Len(), closeErr
	case "LZWDecode":
		early := int64(1)
		if d, ok := params.(Dictionary); ok && d["EarlyChange"] != nil {
			n, ok := d["EarlyChange"].(Integer)
			if !ok {
				return 0, fmt.Errorf("invalid LZW EarlyChange")
			}
			early = int64(n)
		}
		n, err := measureLZWBytesLimitContext(ctx, data, early, maxBytes)
		if errors.Is(err, io.ErrShortBuffer) {
			return 0, fmt.Errorf("inline image %w", ErrStreamLimitExceeded)
		}
		return n, err
	case "ASCIIHexDecode":
		if n := bytes.IndexByte(data, '>'); n >= 0 {
			if maxBytes > 0 && int64(n/2+1) > maxBytes {
				_, size, err := asciiHexSize(ctx, data[:n+1], warning)
				if err != nil {
					return 0, err
				}
				if int64(size) > maxBytes {
					return 0, fmt.Errorf("inline image %w", ErrStreamLimitExceeded)
				}
			}
			return n + 1, ctx.Err()
		}
		return 0, io.ErrUnexpectedEOF
	case "ASCII85Decode":
		if n := bytes.Index(data, []byte("~>")); n >= 0 {
			if maxBytes > 0 && int64(n)*4 > maxBytes {
				_, size, err := ascii85Size(ctx, data[:n+2], warning)
				if err != nil {
					return 0, err
				}
				if int64(size) > maxBytes {
					return 0, fmt.Errorf("inline image %w", ErrStreamLimitExceeded)
				}
			}
			return n + 2, ctx.Err()
		}
		return 0, io.ErrUnexpectedEOF
	case "RunLengthDecode":
		var decoded int64
		for n, steps := 0, 0; n < len(data); steps++ {
			if steps&255 == 0 {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
			}
			b := int(data[n])
			n++
			if b == 128 {
				return n, ctx.Err()
			}
			if b < 128 {
				decoded += int64(b + 1)
				n += b + 1
			} else {
				decoded += int64(257 - b)
				n++
			}
			if maxBytes > 0 && decoded > maxBytes {
				return 0, fmt.Errorf("inline image %w", ErrStreamLimitExceeded)
			}
		}
		return 0, io.ErrUnexpectedEOF
	case "DCTDecode":
		return inlineJPEGLength(ctx, data)
	}
	return 0, &UnsupportedError{Feature: "inline image filter " + string(filter)}
}

// inlineJPEGLength 沿JPEG段长度与熵编码转义定位EOI，不搜索任意二进制结束串
// 入参: ctx 取消上下文, data JPEG及后续内容数据
// 返回: int JPEG字节数, error 无效段、取消或缺失结束标记
func inlineJPEGLength(ctx context.Context, data []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		return 0, fmt.Errorf("invalid inline JPEG header")
	}
	position := 2
	for steps := 0; position < len(data); steps++ {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		if data[position] != 0xff {
			return 0, fmt.Errorf("invalid inline JPEG marker")
		}
		for position < len(data) && data[position] == 0xff {
			position++
		}
		if position == len(data) {
			break
		}
		marker := data[position]
		position++
		if marker == 0xd9 {
			return position, nil
		}
		if marker == 0 || marker == 0xd8 || marker >= 0xd0 && marker <= 0xd7 {
			return 0, fmt.Errorf("invalid inline JPEG segment")
		}
		if marker == 1 {
			continue
		}
		if len(data)-position < 2 {
			break
		}
		length := int(data[position])<<8 | int(data[position+1])
		if length < 2 || length > len(data)-position {
			return 0, fmt.Errorf("invalid inline JPEG segment length")
		}
		position += length
		if marker != 0xda {
			continue
		}
		for scanSteps := 0; position < len(data); scanSteps++ {
			if scanSteps&4095 == 0 {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
			}
			if data[position] != 0xff {
				position++
				continue
			}
			start := position
			for position < len(data) && data[position] == 0xff {
				position++
			}
			if position == len(data) {
				break
			}
			if data[position] == 0 || data[position] >= 0xd0 && data[position] <= 0xd7 {
				position++
				continue
			}
			position = start
			break
		}
	}
	return 0, io.ErrUnexpectedEOF
}

// isNum 判断tjItem是否为数字调整项
// 返回: bool 是否为数字
func (t tjItem) isNum() bool {
	return t.flags&tjFlagNum != 0
}

// number 返回数值型tjItem的浮点数
// 返回: float64 浮点值
func (t tjItem) number() float64 {
	return math.Float64frombits(t.val)
}

// bytes 从Arena取出字节串型tjItem的只读字节切片
// 入参: arena 所属操作数Arena
// 返回: []byte 原始字节切片
func (t tjItem) bytes(arena *contentArgArena) []byte {
	start := uint32(t.val >> 32)
	length := uint32(t.val)
	if length == 0 {
		return nil
	}
	if t.flags&tjFlagSrc != 0 {
		return arena.src[start : start+length]
	}
	return arena.str[start : start+length]
}

// byteLen 返回字节串型tjItem的字节长度
// 返回: int 字节数
func (t tjItem) byteLen() int {
	return int(uint32(t.val))
}

// asObject 从Arena取出复杂对象操作数的原始Object值
// 入参: arena 所属操作数Arena
// 返回: Object PDF对象
func (a contentArg) asObject(arena *contentArgArena) Object {
	if a.kind != contentArgObj || arena == nil || int(a.val) >= len(arena.objs) {
		return nil
	}
	return arena.objs[a.val]
}

// asTJ 从Arena取出TJ数组操作数对应的零指针元素切片
// 入参: arena 所属操作数Arena
// 返回: []tjItem 元素切片
func (a contentArg) asTJ(arena *contentArgArena) []tjItem {
	if a.kind != contentArgTJ || arena == nil {
		return nil
	}
	start := uint32(a.val >> 32)
	length := uint32(a.val)
	if length == 0 {
		return nil
	}
	return arena.tj[start : start+length]
}

// toObject 将值类型操作数按需转换为Object接口，仅在公开API或复杂操作符路径使用
// 入参: arena 所属操作数Arena
// 返回: Object PDF对象
func (a contentArg) toObject(arena *contentArgArena) Object {
	switch a.kind {
	case contentArgInt:
		return Integer(int64(a.val))
	case contentArgReal:
		return Real(math.Float64frombits(a.val))
	case contentArgName:
		return a.name
	case contentArgBool:
		return Boolean(a.val != 0)
	case contentArgNull:
		return nil
	case contentArgBytes:
		raw, _ := a.asBytes(arena)
		if len(raw) == 0 {
			return String{}
		}
		return String(bytes.Clone(raw))
	case contentArgTJ:
		items := a.asTJ(arena)
		arr := make(Array, len(items))
		for i, item := range items {
			if item.isNum() {
				num := item.number()
				if iv := int64(num); float64(iv) == num {
					arr[i] = Integer(iv)
				} else {
					arr[i] = Real(num)
				}
			} else {
				raw := item.bytes(arena)
				if len(raw) == 0 {
					arr[i] = String{}
				} else {
					arr[i] = String(bytes.Clone(raw))
				}
			}
		}
		return arr
	case contentArgMCID:
		return Dictionary{"MCID": Integer(int64(a.val))}
	default:
		return a.asObject(arena)
	}
}

// asBytes 从值类型操作数提取原始字符串字节切片，零接口拆箱
// 入参: arena 所属操作数Arena
// 返回: []byte 字节切片, bool 是否为字符串类型
func (a contentArg) asBytes(arena *contentArgArena) ([]byte, bool) {
	if a.kind == contentArgBytes {
		start := uint32(a.val >> 32)
		length := uint32(a.val)
		if length == 0 {
			return nil, true
		}
		if a.flags&argFlagSrc != 0 {
			return arena.src[start : start+length], true
		}
		return arena.str[start : start+length], true
	}
	if a.kind == contentArgObj {
		s, ok := a.asObject(arena).(String)
		return []byte(s), ok
	}
	return nil, false
}

// number 从值类型操作数读取有限浮点数，零接口拆箱
// 入参: arena 所属操作数Arena
// 返回: float64 有限数值, error 非数字或非有限错误
func (a contentArg) number(arena *contentArgArena) (float64, error) {
	switch a.kind {
	case contentArgInt:
		return float64(int64(a.val)), nil
	case contentArgReal:
		fv := math.Float64frombits(a.val)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return 0, fmt.Errorf("nonfinite operand")
		}
		return fv, nil
	case contentArgObj:
		return numberOperand(a.asObject(arena))
	default:
		return 0, fmt.Errorf("nonnumeric operand")
	}
}

// asName 从值类型操作数提取Name对象，零接口拆箱
// 入参: arena 所属操作数Arena
// 返回: Name 名称, bool 是否为名称类型
func (a contentArg) asName(arena *contentArgArena) (Name, bool) {
	if a.kind == contentArgName {
		return a.name, true
	}
	if a.kind == contentArgObj {
		n, ok := a.asObject(arena).(Name)
		return n, ok
	}
	return "", false
}

// contentNumber 在内容流中恢复粘连的数字边界及无有效位的零，不改变结构对象语法
// 入参: token 已读取的词法单元
// 返回: string 当前数字或未经恢复的原词法单元
func (p *objectParser) contentNumber(token string) string {
	if token == "" || validNumber(token) || validScientificNumber(token) {
		return token
	}
	switch token {
	case "-", "+", ".", "-.", "+.":
		p.warning(Diagnostic{Offset: p.base + int64(p.pos-len(token)), Message: "content number without digits interpreted as zero: " + token})
		return "0"
	}
	i := 0
	if token[0] == '+' || token[0] == '-' {
		i++
	}
	dot := false
	for i < len(token) {
		b := token[i]
		if b >= '0' && b <= '9' {
			i++
		} else if b == '.' && !dot {
			dot = true
			i++
		} else {
			break
		}
	}
	if i == len(token) || !validNumber(token[:i]) {
		return token
	}
	b := token[i]
	if b != '+' && b != '-' && b != '.' && !contentOperator(token[i:]) {
		return token
	}
	p.pos -= len(token) - i
	p.warning(Diagnostic{Offset: p.base + int64(p.pos), Message: "missing separator after content number " + token[:i]})
	return token[:i]
}

// contentArray 读取内容流数组，诊断并略过其中不能作为数组元素的操作符
// 入参: ctx 取消上下文
// 返回: Array 原有有效元素, error 嵌套、语法或取消错误
func (p *objectParser) contentArray(ctx context.Context) (Array, error) {
	if p.depth >= 256 {
		return nil, p.fail("object nesting limit exceeded")
	}
	p.depth++
	defer func() { p.depth-- }()
	p.pos++
	values := Array{}
	for steps := 0; ; steps++ {
		if steps&255 == 255 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		p.skipSpace()
		if p.pos == len(p.data) {
			return nil, p.fail("unterminated content array")
		}
		b := p.data[p.pos]
		if b == ']' {
			p.pos++
			return values, nil
		}
		if b != '/' && b != '(' && b != '<' && b != '[' && b != '+' && b != '-' && b != '.' && (b < '0' || b > '9') {
			start := p.pos
			raw := p.tokenBytes()
			if len(raw) == 4 && bytes.Equal(raw, []byte("true")) {
				values = append(values, Boolean(true))
				continue
			}
			if len(raw) == 5 && bytes.Equal(raw, []byte("false")) {
				values = append(values, Boolean(false))
				continue
			}
			if len(raw) == 4 && bytes.Equal(raw, []byte("null")) {
				values = append(values, nil)
				continue
			}
			if len(raw) == 0 {
				return nil, p.fail("invalid content array element")
			}
			p.warning(Diagnostic{Offset: int64(start), Message: "operator in content array ignored: " + string(raw)})
			continue
		}
		var object Object
		var err error
		if b == '[' {
			object, err = p.contentArray(ctx)
		} else if b == '<' || b == '(' || b == '/' {
			object, err = p.objectContext(ctx)
		} else {
			object, err = p.object()
		}
		if err != nil {
			return nil, err
		}
		values = append(values, object)
	}
}

// inlineImage 读取内联图像字典并按样本长度或过滤器结束标记定位数据
// 入参: ctx 取消上下文, resolve 当前作用域颜色空间解析器, maxBytes 最大解码字节上限, maxChain 最大过滤器链深度
// 返回: *Stream 展开缩写后的图像流, error 字典、超限、取消或数据边界错误
func (p *objectParser) inlineImage(ctx context.Context, resolve func(Object) (Object, error), maxBytes int64, maxChain int) (*Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dict := Dictionary{"Subtype": Name("Image")}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.pos == len(p.data) {
			return nil, io.ErrUnexpectedEOF
		}
		if p.data[p.pos] != '/' {
			if p.token() != "ID" {
				return nil, p.fail("expected inline image data")
			}
			break
		}
		key, err := p.objectContext(ctx)
		if err != nil {
			return nil, err
		}
		name := key.(Name)
		if full, ok := inlineImageKeys[name]; ok {
			name = full
		}
		value, err := p.objectContext(ctx)
		if err != nil {
			return nil, err
		}
		dict[name] = value
	}
	if p.pos == len(p.data) || !isSpace(p.data[p.pos]) {
		return nil, p.fail("missing inline image data separator")
	}
	sep := p.pos
	p.pos++
	foldAlias := func(name Name, table map[Name]Name) (Name, bool) {
		for alias, full := range table {
			if strings.EqualFold(string(name), string(alias)) {
				return full, true
			}
		}
		return "", false
	}
	expandFilter := func(value Object) Object {
		if name, ok := value.(Name); ok {
			if full, ok := streamFilterAliases[name]; ok {
				return full
			}
			if p.warning != nil {
				if full, ok := foldAlias(name, streamFilterAliases); ok {
					p.warning(Diagnostic{Offset: int64(p.pos), Message: "inline image abbreviation case normalized: " + string(name)})
					return full
				}
			}
		}
		return value
	}
	foldColorSpace := func(name Name) (Name, bool) {
		if p.warning == nil {
			return "", false
		}
		full, ok := foldAlias(name, inlineImageColorSpaceAliases)
		if !ok {
			return "", false
		}
		p.warning(Diagnostic{Offset: int64(p.pos), Message: "inline image abbreviation case normalized: " + string(name)})
		return full, true
	}
	missingColorSpace := func(err error, name Name) bool {
		var missing missingColorSpaceResourceError
		return ctx.Err() == nil && errors.As(err, &missing) && missing.name == name
	}
	var resolveColorSpace func(Object, int, bool) (Object, error)
	resolveColorSpace = func(value Object, depth int, top bool) (Object, error) {
		if depth > 4 {
			return value, nil
		}
		if name, ok := value.(Name); ok {
			if full, ok := inlineImageColorSpaceAliases[name]; ok {
				return full, nil
			}
			if resolve != nil {
				resolved, err := resolve(name)
				if err == nil {
					if top {
						return resolved, nil
					}
					return name, nil
				}
				if !missingColorSpace(err, name) {
					return nil, err
				}
				if full, ok := foldColorSpace(name); ok {
					return full, nil
				}
				if top {
					return nil, err
				}
				return name, nil
			}
			if full, ok := foldColorSpace(name); ok {
				return full, nil
			}
			return name, nil
		}
		array, ok := value.(Array)
		if !ok || len(array) == 0 {
			if resolve != nil && top {
				return resolve(value)
			}
			return value, nil
		}
		if len(array) == 1 {
			item, err := resolveColorSpace(array[0], depth+1, top)
			if err != nil {
				return nil, err
			}
			if top {
				if _, isArr := item.(Array); isArr {
					return item, nil
				}
			}
			array = slices.Clone(array)
			array[0] = item
			return array, nil
		}
		cloned := false
		if headName, ok := array[0].(Name); ok {
			if full, ok := inlineImageColorSpaceAliases[headName]; ok {
				array = slices.Clone(array)
				cloned = true
				array[0] = full
			} else if full, ok := foldColorSpace(headName); ok {
				array = slices.Clone(array)
				cloned = true
				array[0] = full
			}
		}
		if array[0] == Name("Indexed") && len(array) >= 2 {
			base, err := resolveColorSpace(array[1], depth+1, false)
			if err != nil {
				return nil, err
			}
			if !cloned {
				array = slices.Clone(array)
				cloned = true
			}
			array[1] = base
		}
		return array, nil
	}
	if dict["Filter"] != nil {
		if array, ok := dict["Filter"].(Array); ok {
			for i := range array {
				array[i] = expandFilter(array[i])
			}
		} else {
			dict["Filter"] = expandFilter(dict["Filter"])
		}
	}
	if dict["ColorSpace"] != nil {
		value, err := resolveColorSpace(dict["ColorSpace"], 0, true)
		if err != nil {
			return nil, err
		}
		if resolve != nil {
			if array, ok := value.(Array); ok && len(array) > 0 {
				cloned := false
				if _, ok := array[0].(Reference); ok {
					head, err := resolve(array[0])
					if err != nil {
						return nil, err
					}
					array = slices.Clone(array)
					array[0] = head
					cloned = true
				}
				if (array[0] == Name("ICCBased") && len(array) == 2) || (array[0] == Name("DeviceN") && len(array) >= 2) {
					if _, ok := array[1].(Reference); ok {
						item, err := resolve(array[1])
						if err != nil {
							return nil, err
						}
						if !cloned {
							array = slices.Clone(array)
						}
						array[1] = item
					}
				}
				value = array
			}
		}
		dict["ColorSpace"] = value
	}
	stream := &Stream{Dictionary: dict, maxStreamBytes: maxBytes, maxFilterChain: maxChain}
	if maxBytes == 0 {
		stream.maxStreamBytes = -1
	}
	if maxChain == 0 {
		stream.maxFilterChain = -1
	}
	filters, params, err := stream.filterChainWith(nil, p.warning)
	if err != nil {
		return nil, err
	}
	if len(filters) != 0 && p.data[sep] == '\r' && p.pos < len(p.data) && p.data[p.pos] == '\n' {
		if filters[0] == Name("ASCIIHexDecode") || filters[0] == Name("ASCII85Decode") || (filters[0] == Name("DCTDecode") && p.pos+2 < len(p.data) && p.data[p.pos+1] == 0xff && p.data[p.pos+2] == 0xd8) {
			p.pos++
		}
	}
	data := p.data[p.pos:]
	length := 0
	if len(filters) == 0 {
		length, err = inlineSampleLength(dict, resolve, maxBytes)
	} else if filters[0] == Name("CCITTFaxDecode") {
		length, err = inlineCCITTLength(ctx, data, dict, params[0], resolve, maxBytes)
	} else {
		length, err = inlineFilterLength(ctx, data, filters[0].(Name), params[0], p.warning, maxBytes)
	}
	if err != nil {
		return nil, err
	}
	if length > len(data) {
		return nil, io.ErrUnexpectedEOF
	}
	stream.Data = bytes.Clone(data[:length])
	p.pos += length
	if p.pos == len(p.data) || !isSpace(p.data[p.pos]) {
		if p.warning == nil || !bytes.HasPrefix(p.data[p.pos:], []byte("EI")) || p.pos+2 < len(p.data) && !isDelimiter(p.data[p.pos+2]) {
			return nil, p.fail("missing inline image end separator")
		}
		p.warning(Diagnostic{Offset: int64(p.pos), Message: "inline image end separator missing; encoded data boundary retained"})
	}
	p.skipSpace()
	if p.token() != "EI" {
		return nil, p.fail("missing inline image end")
	}
	return stream, ctx.Err()
}

// Error 返回缺失颜色空间资源的描述文本
// 返回: string 错误信息
func (e missingColorSpaceResourceError) Error() string {
	return "missing ColorSpace resource " + string(e.name)
}

// recoverLZWImage 复用正常LZW解码，仅在缺失结束码且声明样本完整时恢复图像
// 入参: image 当前绘制图像，不修改原始流或字典
// 返回: error 解码、样本不足或取消错误
func (p *pageInterpreter) recoverLZWImage(image *Image) error {
	if p.visitor.Warning == nil {
		return nil
	}
	source := image.Stream
	if p.forms != nil {
		if cached, ok := p.forms.images[source]; ok {
			image.Stream = cached.stream
			if cached.recovered {
				p.visitor.Warning(Diagnostic{Message: "LZW image end code missing; complete declared image samples retained"})
			}
			return p.ctx.Err()
		}
	}
	filters, params, err := image.Stream.filterChain(p.reader)
	if err != nil {
		return err
	}
	if len(filters) != 1 || filters[0] != Name("LZWDecode") {
		return nil
	}
	parameters, _ := params[0].(Dictionary)
	early, err := integerDefault(parameters, "EarlyChange", 1)
	if err != nil || early != 0 {
		return err
	}
	predictor, err := integerDefault(parameters, "Predictor", 1)
	if err != nil || predictor != 1 {
		return err
	}
	maxBytes, _ := effectiveStreamLimits(p.reader, source)
	data, _, decodeErr := decodeLZWBytesLimitContext(p.ctx, source.Data, early, maxBytes)
	if errors.Is(decodeErr, io.ErrShortBuffer) {
		return fmt.Errorf("LZW %w", ErrStreamLimitExceeded)
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	recovered := false
	if decodeErr != nil {
		if !errors.Is(decodeErr, io.ErrUnexpectedEOF) {
			return decodeErr
		}
		decoder := lzw.NewReader(bytes.NewReader(source.Data), lzw.MSB, 8)
		input := limitStreamReader(&contextInput{ctx: p.ctx, reader: decoder}, maxBytes)
		var err error
		data, err = io.ReadAll(input)
		closeErr := decoder.Close()
		if err := p.ctx.Err(); err != nil {
			return err
		}
		if maxBytes > 0 && int64(len(data)) > maxBytes {
			return fmt.Errorf("LZW %w", ErrStreamLimitExceeded)
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) || closeErr != nil {
			return decodeErr
		}
		validation := *image
		validation.Warning = nil
		if _, err := validation.rawSamples(p.ctx, data); err != nil {
			if canceled := p.ctx.Err(); canceled != nil {
				return canceled
			}
			return decodeErr
		}
		recovered = true
	}
	stream := *source
	stream.Dictionary = maps.Clone(stream.Dictionary)
	delete(stream.Dictionary, "Filter")
	delete(stream.Dictionary, "DecodeParms")
	stream.Dictionary["Length"] = Integer(len(data))
	stream.Data = data
	stream.filterRefs = nil
	image.Stream = &stream
	if p.forms == nil {
		p.forms = &formCache{}
	}
	if len(p.forms.images) < 1024 && len(data)+256 <= formCacheLimit-p.forms.bytes {
		if p.forms.images == nil {
			p.forms.images = make(map[*Stream]contentImageSamples)
		}
		p.forms.images[source] = contentImageSamples{stream: &stream, recovered: recovered}
		p.forms.bytes += len(data) + 256
	}
	if recovered {
		p.visitor.Warning(Diagnostic{Message: "LZW image end code missing; complete declared image samples retained"})
	}
	return p.ctx.Err()
}

// Read 每次提供一个编码字节，定期检查取消并记录已消费长度
// 入参: p 目标缓冲区
// 返回: int 字节数, error 读取或取消错误
func (r *inlineByteReader) Read(p []byte) (int, error) {
	if r.ctx != nil && r.pos&255 == 0 {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.pos == len(r.data) {
		return 0, io.EOF
	}
	p[0] = r.data[r.pos]
	r.pos++
	return 1, nil
}
