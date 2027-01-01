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
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxAnnotationRichNodes 限制单次富文本XML解析允许的累计元素、属性、段落和文本片段数量
const maxAnnotationRichNodes = 65536

// maxAnnotationRichCSSParts 限制单次富文本CSS属性或列表切分的最大项数
const maxAnnotationRichCSSParts = 4096

// maxAnnotationRichFamilies 限制富文本单条样式允许声明的唯一字体家族数量上限
const maxAnnotationRichFamilies = 64

// annotationRichGlyphCapacity 限制单段字形缓冲的初始容量，超出后按需增长
const annotationRichGlyphCapacity = 1 << 16

// maxAnnotationRichLines 限制单次富文本排版允许生成的最大行数或列数
const maxAnnotationRichLines = 65536

// 富文本装饰类型
const (
	annotationRichUnderline uint8 = 1 << iota
	annotationRichStrike
)

// 富文本嵌套与装饰上限
const (
	maxAnnotationRichDepth           = 64
	maxAnnotationRichDecorations     = 16
	maxAnnotationRichDecorationSpans = 65536
	maxAnnotationRichContentBytes    = 16 << 20
)

// annotationRichStyle 保存富文本继承样式，未指定字号、字体和颜色时沿用默认外观
type annotationRichStyle struct {
	families    []annotationRichFamilyName
	size        *float64
	color       *[3]float64
	weight      int
	stretch     int
	italic      *bool
	rise        float64
	align       int
	decoration  uint8
	decorations *annotationRichDecoration
}

// annotationRichFamilyName 区分字面字体名称和未加引号的通用字体族
type annotationRichFamilyName struct {
	name    string
	generic bool
}

// annotationRichRun 保存同一样式的Unicode文字
type annotationRichRun struct {
	text  string
	style annotationRichStyle
}

// annotationRichParagraph 保存独立段落及其行内文字
type annotationRichParagraph struct {
	style annotationRichStyle
	runs  []annotationRichRun
}

// annotationRichDecoration 保留声明元素的装饰样式，后代颜色和基线不改变祖先装饰
type annotationRichDecoration struct {
	parent *annotationRichDecoration
	kind   uint8
	size   *float64
	color  *[3]float64
	rise   float64
	depth  int
}

// annotationRichDecorationSpan 保存一段装饰的局部坐标及来源
type annotationRichDecorationSpan struct {
	origin            *annotationRichDecoration
	x, y, width, size float64
}

// annotationRichDecorations 合并同一来源的连续装饰，避免样式切换处出现接缝
type annotationRichDecorations struct {
	spans []annotationRichDecorationSpan
	last  map[*annotationRichDecoration]int
}

// annotationRichFont 保存外观内的字体资源、家族属性及所需字符映射
type annotationRichFont struct {
	name    Name
	font    *Font
	family  string
	weight  int
	stretch int
	italic  bool
	letters map[rune]annotationLetter
}

// annotationRichFonts 在单次外观生成中选择和复用字体，不修改源资源
type annotationRichFonts struct {
	reader  *Reader
	ctx     context.Context
	fonts   Dictionary
	entries []*annotationRichFont
	wanted  map[rune]bool
	base    *annotationRichFont
}

// annotationRichFontSelection 缓存同一样式的重复字符选字结果，字体资源增加时重新选择
type annotationRichFontSelection struct {
	source     *annotationRichFonts
	style      *annotationRichStyle
	generation int
	cache      map[rune]*annotationRichFont
}

// annotationRichGlyph 保存富文本字符及实际选用的字体和样式
type annotationRichGlyph struct {
	letter annotationLetter
	font   *annotationRichFont
	style  *annotationRichStyle
}

// annotationRichLine 保存排版行的范围、对齐及混合字体度量
type annotationRichLine struct {
	glyphs  []annotationRichGlyph
	style   *annotationRichStyle
	width   float64
	ascent  float64
	descent float64
	advance float64
}

// annotationRichStyleKey 按影响选字的样式字段复用字体选择缓存
type annotationRichStyleKey struct {
	first   *annotationRichFamilyName
	length  int
	weight  int
	stretch int
	italic  int8
}

// annotationRichVertical 保存富文本竖排的字体、段落和外观坐标
type annotationRichVertical struct {
	glyphs     [][]annotationRichGlyph
	paragraphs []annotationRichParagraph
	state      graphicsState
	defaults   string
	matrix     Matrix
	frame      Rectangle
	clip       Rectangle
	multiline  bool
	comb       int
	align      int
	maxBytes   int
	free       bool
}

// annotationRichColumn 保存混合字体列及其占用范围
type annotationRichColumn struct {
	glyphs  []annotationRichGlyph
	style   *annotationRichStyle
	bounds  Rectangle
	advance float64
}

// annotationRichVerticalDecoration 保存竖排装饰的来源和范围
type annotationRichVerticalDecoration struct {
	origin             *annotationRichDecoration
	x, y, height, size float64
}

// annotationRichCSSStyle 将CSS声明应用到元素样式，inherit取父元素而非前一条声明
// 入参: ctx 取消上下文, parent 父元素样式, style 当前元素样式, text CSS声明
// 返回: annotationRichStyle 当前样式, error 属性、数值、超限或取消错误
func annotationRichCSSStyle(ctx context.Context, parent, style annotationRichStyle, text string) (annotationRichStyle, error) {
	if err := ctx.Err(); err != nil {
		return style, err
	}
	declarations, err := splitAnnotationRichCSS(ctx, text, ';')
	if err != nil {
		return parent, err
	}
	for index, declaration := range declarations {
		if index&63 == 0 {
			if err := ctx.Err(); err != nil {
				return style, err
			}
		}
		if strings.TrimSpace(declaration) == "" {
			continue
		}
		name, value, ok := strings.Cut(declaration, ":")
		if !ok {
			return style, fmt.Errorf("invalid rich text style declaration")
		}
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if strings.EqualFold(value, "inherit") {
			switch name {
			case "font":
				style.families, style.size, style.weight, style.italic = parent.families, parent.size, parent.weight, parent.italic
				style.stretch = parent.stretch
			case "font-family":
				style.families = parent.families
			case "font-size":
				style.size = parent.size
			case "font-weight":
				style.weight = parent.weight
			case "font-style":
				style.italic = parent.italic
			case "font-stretch":
				style.stretch = parent.stretch
			case "color":
				style.color = parent.color
			case "text-align":
				style.align = parent.align
			case "vertical-align":
				style.rise = parent.rise
			case "text-decoration":
				style.decoration = parent.decoration
			default:
				return style, &UnsupportedError{Feature: "rich text style " + name}
			}
			continue
		}
		switch name {
		case "text-align":
			switch strings.ToLower(value) {
			case "left":
				style.align = 0
			case "center":
				style.align = 1
			case "right":
				style.align = 2
			default:
				return style, &UnsupportedError{Feature: "rich text alignment " + value}
			}
		case "font-size", "vertical-align":
			n, err := annotationRichPoint(value)
			if err != nil {
				return style, err
			}
			if name == "font-size" && n < 0 {
				return style, fmt.Errorf("invalid rich text %s", name)
			}
			if name == "font-size" {
				style.size = &n
			} else {
				style.rise = parent.rise + n
				if math.IsInf(style.rise, 0) {
					return style, fmt.Errorf("rich text baseline overflow")
				}
			}
		case "font-style":
			value = strings.ToLower(value)
			if value != "normal" && value != "italic" {
				return style, &UnsupportedError{Feature: "rich text font style " + value}
			}
			italic := value == "italic"
			style.italic = &italic
		case "font-weight":
			weight, err := annotationRichWeight(value)
			if err != nil {
				return style, err
			}
			style.weight = weight
		case "font-stretch":
			stretch := annotationRichStretch(strings.ToLower(value))
			if stretch == 0 {
				return style, &UnsupportedError{Feature: "rich text font stretch " + value}
			}
			style.stretch = stretch
		case "font-family":
			families, err := annotationRichFamilies(ctx, value)
			if err != nil {
				return style, err
			}
			style.families = families
		case "font":
			var tokens []string
			if err := walkAnnotationRichCSS(ctx, value, ' ', func(part string) error {
				if part != "" {
					tokens = append(tokens, part)
				}
				return nil
			}); err != nil {
				return style, err
			}
			italic := false
			style.weight, style.italic = 400, &italic
			style.stretch = 5
			pos := 0
			for pos < len(tokens) {
				lower := strings.ToLower(tokens[pos])
				if lower == "italic" {
					italic = true
					pos++
					continue
				}
				if lower == "oblique" {
					return style, &UnsupportedError{Feature: "rich text font style " + lower}
				}
				if lower == "normal" {
					pos++
					continue
				}
				if weight, werr := annotationRichWeight(lower); werr == nil {
					style.weight = weight
					pos++
					continue
				}
				break
			}
			rest := tokens[pos:]
			if len(rest) < 2 {
				return style, fmt.Errorf("invalid rich text font shorthand")
			}
			firstSize, firstErr := annotationRichPoint(rest[0])
			lastSize, lastErr := annotationRichPoint(rest[len(rest)-1])
			if (firstErr == nil) == (lastErr == nil) {
				return style, fmt.Errorf("invalid rich text font shorthand")
			}
			size, family := firstSize, strings.Join(rest[1:], " ")
			if firstErr != nil {
				size, family = lastSize, strings.Join(rest[:len(rest)-1], " ")
			}
			if size < 0 {
				return style, fmt.Errorf("invalid rich text font-size")
			}
			if strings.EqualFold(family, "inherit") {
				return style, fmt.Errorf("invalid rich text font shorthand")
			}
			families, err := annotationRichFamilies(ctx, family)
			if err != nil {
				return style, err
			}
			style.size, style.families = &size, families
		case "color":
			color, err := annotationRichColor(value)
			if err != nil {
				return style, err
			}
			style.color = &color
		case "text-decoration":
			style.decoration = 0
			var fields []string
			for i := 0; i < len(value); {
				for i < len(value) && (value[i] == ' ' || value[i] == '\t' || value[i] == '\r' || value[i] == '\n') {
					if i&255 == 0 {
						if err := ctx.Err(); err != nil {
							return style, err
						}
					}
					i++
				}
				if i == len(value) {
					break
				}
				start := i
				for i < len(value) && value[i] != ' ' && value[i] != '\t' && value[i] != '\r' && value[i] != '\n' {
					if i&255 == 0 {
						if err := ctx.Err(); err != nil {
							return style, err
						}
					}
					i++
				}
				if len(fields) >= maxAnnotationRichCSSParts {
					return style, fmt.Errorf("%w: rich text decoration part limit exceeded", ErrStreamLimitExceeded)
				}
				fields = append(fields, strings.ToLower(value[start:i]))
			}
			if len(fields) == 0 {
				return style, fmt.Errorf("invalid rich text decoration")
			}
			for _, field := range fields {
				var kind uint8
				switch field {
				case "none":
					if len(fields) != 1 {
						return style, fmt.Errorf("invalid rich text decoration combination")
					}
				case "underline":
					kind = annotationRichUnderline
				case "line-through":
					kind = annotationRichStrike
				default:
					return style, &UnsupportedError{Feature: "rich text decoration " + field}
				}
				if style.decoration&kind != 0 {
					return style, fmt.Errorf("duplicate rich text decoration")
				}
				style.decoration |= kind
			}
		default:
			return style, &UnsupportedError{Feature: "rich text style " + name}
		}
	}
	return style, ctx.Err()
}

// annotationRichStretch 读取PDF富文本允许的九种CSS字体宽度
// 入参: value 小写宽度关键字
// 返回: int 从窄到宽的类别，无效值为零
func annotationRichStretch(value string) int {
	switch value {
	case "ultra-condensed":
		return 1
	case "extra-condensed":
		return 2
	case "condensed":
		return 3
	case "semi-condensed":
		return 4
	case "normal":
		return 5
	case "semi-expanded":
		return 6
	case "expanded":
		return 7
	case "extra-expanded":
		return 8
	case "ultra-expanded":
		return 9
	}
	return 0
}

// walkAnnotationRichCSS 按引号和括号边界遍历CSS属性或列表片段并限制切分项数量
// 入参: ctx 取消上下文, text CSS内容, separator 分隔符, fn 片段回调
// 返回: error 未闭合的字符串或括号、超限、取消或回调错误
func walkAnnotationRichCSS(ctx context.Context, text string, separator byte, fn func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	start, depth, quote, parts := 0, 0, byte(0), 0
	for i := 0; i < len(text); i++ {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		ch := text[i]
		if ch == '\\' {
			if i+1 == len(text) {
				return fmt.Errorf("incomplete rich text CSS escape")
			}
			i++
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return fmt.Errorf("invalid rich text CSS parentheses")
			}
		}
		if depth == 0 && (ch == separator || separator == ' ' && (ch == '\t' || ch == '\r' || ch == '\n')) {
			parts++
			if parts >= maxAnnotationRichCSSParts {
				return fmt.Errorf("%w: rich text CSS part limit exceeded", ErrStreamLimitExceeded)
			}
			if err := fn(text[start:i]); err != nil {
				return err
			}
			start = i + 1
		}
	}
	if quote != 0 || depth != 0 {
		return fmt.Errorf("incomplete rich text CSS value")
	}
	if err := fn(text[start:]); err != nil {
		return err
	}
	return ctx.Err()
}

// splitAnnotationRichCSS 按引号和括号边界拆分CSS属性或列表并限制切分项数量
// 入参: ctx 取消上下文, text CSS内容, separator 分隔符
// 返回: []string 内容片段, error 未闭合的字符串或括号、超限或取消错误
func splitAnnotationRichCSS(ctx context.Context, text string, separator byte) ([]string, error) {
	var fields []string
	err := walkAnnotationRichCSS(ctx, text, separator, func(part string) error {
		fields = append(fields, part)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fields, nil
}

// annotationRichPoint 解析富文本的点单位数值，零允许省略单位
// 入参: value CSS数值
// 返回: float64 点数, error 单位或数值错误
func annotationRichPoint(value string) (float64, error) {
	value = strings.ToLower(value)
	if value != "0" && !strings.HasSuffix(value, "pt") {
		return 0, &UnsupportedError{Feature: "rich text length " + value}
	}
	text := strings.TrimSuffix(value, "pt")
	if strings.ContainsAny(text, "eExXpP") {
		return 0, fmt.Errorf("invalid rich text decimal")
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, fmt.Errorf("invalid rich text length")
	}
	return n, nil
}

// annotationRichWeight 解析CSS字重的标准关键字或百位数值
// 入参: value 字重
// 返回: int 字重, error 属性错误
func annotationRichWeight(value string) (int, error) {
	value = strings.ToLower(value)
	switch value {
	case "normal":
		return 400, nil
	case "bold":
		return 700, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 100 || n > 900 || n%100 != 0 {
		return 0, fmt.Errorf("invalid rich text font weight")
	}
	return n, nil
}

// annotationRichFamilies 解析有序字体名称列表，保留名称中的空格并去重限制数量
// 入参: ctx 取消上下文, value 字体列表
// 返回: []annotationRichFamilyName 字体名称, error 空名称、超限、引号或取消错误
func annotationRichFamilies(ctx context.Context, value string) ([]annotationRichFamilyName, error) {
	families := make([]annotationRichFamilyName, 0, 8)
	seen := make(map[string]bool, 8)
	err := walkAnnotationRichCSS(ctx, value, ',', func(field string) error {
		field = strings.TrimSpace(field)
		quoted := false
		if len(field) >= 2 && (field[0] == '\'' || field[0] == '"') && field[len(field)-1] == field[0] {
			quoted = true
			field = field[1 : len(field)-1]
		}
		if field == "" || strings.ContainsAny(field, "\\") {
			return &UnsupportedError{Feature: "rich text font family " + field}
		}
		generic := false
		if !quoted {
			switch strings.ToLower(field) {
			case "serif", "sans-serif", "monospace", "cursive", "fantasy":
				generic = true
			}
			field = strings.Join(strings.Fields(field), " ")
		}
		item := annotationRichFamilyName{field, generic}
		key := strings.ToLower(annotationRichFamily(item))
		if seen[key] {
			return nil
		}
		if len(families) >= maxAnnotationRichFamilies {
			return fmt.Errorf("%w: rich text font family limit exceeded", ErrStreamLimitExceeded)
		}
		seen[key] = true
		families = append(families, item)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return families, nil
}

// annotationRichColor 解析标准十六进制或RGB十进制颜色，限制到sRGB分量范围
// 入参: value CSS颜色
// 返回: [3]float64 颜色分量, error 颜色错误
func annotationRichColor(value string) ([3]float64, error) {
	value = strings.ToLower(value)
	var color [3]float64
	if len(value) == 7 && value[0] == '#' {
		for i := range color {
			n, err := strconv.ParseUint(value[1+2*i:3+2*i], 16, 8)
			if err != nil {
				return color, fmt.Errorf("invalid rich text hex color")
			}
			color[i] = float64(n) / 255
		}
		return color, nil
	}
	if !strings.HasPrefix(value, "rgb(") || !strings.HasSuffix(value, ")") {
		return color, &UnsupportedError{Feature: "rich text color " + value}
	}
	values := strings.SplitN(value[4:len(value)-1], ",", 4)
	if len(values) != 3 {
		return color, fmt.Errorf("invalid rich text RGB color")
	}
	for i, component := range values {
		if strings.ContainsAny(component, "eExXpP") {
			return color, fmt.Errorf("invalid rich text RGB decimal")
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(component), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return color, fmt.Errorf("invalid rich text RGB component")
		}
		color[i] = min(1, max(0, n/255))
	}
	return color, nil
}

// annotationRichContentLimit 计算富文本外观内容流的有效字节上限
// 入参: reader 关联阅读器
// 返回: int 内容流最大字节数
func annotationRichContentLimit(reader *Reader) int {
	limit := maxAnnotationRichContentBytes
	if maxBytes, _ := effectiveStreamLimits(reader, nil); maxBytes > 0 && maxBytes < int64(limit) {
		limit = int(maxBytes)
	}
	return limit
}

// annotationRichDecorated 判断排版文字是否需要装饰，普通文字不建立额外绘制状态
// 入参: lines 排版行
// 返回: bool 是否存在装饰
func annotationRichDecorated(lines []annotationRichLine) bool {
	for _, line := range lines {
		for _, glyph := range line.glyphs {
			if glyph.style.decorations != nil {
				return true
			}
		}
	}
	return false
}

// annotationRichDecorationDefaults 保留默认外观的填充状态，不在文字对象外重放文字操作
// 入参: ctx 取消上下文, defaults 默认外观操作
// 返回: string 默认绘制操作, error 操作或取消错误
func annotationRichDecorationDefaults(ctx context.Context, defaults string) (string, error) {
	var content strings.Builder
	content.WriteString("0 g\n")
	err := walkOperationsBorrowed(ctx, []byte(defaults), func(op Operation) error {
		switch op.Operator {
		case "g", "rg", "k", "cs", "sc", "scn", "ri", "gs", "i":
			for _, operand := range op.Operands {
				if err := writeAnnotationOperand(&content, operand); err != nil {
					return err
				}
				content.WriteByte(' ')
			}
			content.WriteString(op.Operator + "\n")
		}
		return nil
	})
	return content.String(), err
}

// writeAnnotationRichDecorations 按字号在字节上限内绘制填充装饰，保留透明度且不继承文字裁剪
// 入参: ctx 取消上下文, content 外观内容, spans 装饰片段, defaults 默认填充操作, matrix 文字变换, maxBytes 内容流字节上限
// 返回: error 取消、超限或范围溢出
func writeAnnotationRichDecorations(ctx context.Context, content *strings.Builder, spans []annotationRichDecorationSpan, defaults string, matrix Matrix, maxBytes int) error {
	if len(spans) > maxAnnotationRichDecorationSpans {
		return fmt.Errorf("%w: rich text decoration span limit exceeded", ErrStreamLimitExceeded)
	}
	for _, span := range spans {
		if err := ctx.Err(); err != nil {
			return err
		}
		content.WriteString("q\n")
		content.WriteString(defaults)
		writeAnnotationOperation(content, "cm", matrix[:]...)
		if color := span.origin.color; color != nil {
			writeAnnotationOperation(content, "rg", color[0], color[1], color[2])
		}
		thickness := .05 * span.size
		for _, line := range [...]struct {
			kind   uint8
			offset float64
		}{{annotationRichUnderline, -.1}, {annotationRichStrike, .3}} {
			if span.origin.kind&line.kind == 0 {
				continue
			}
			y := span.y + line.offset*span.size - thickness/2
			for _, n := range [...]float64{span.x, y, span.width, thickness, span.x + span.width, y + thickness} {
				if math.IsNaN(n) || math.IsInf(n, 0) {
					return fmt.Errorf("rich text decoration dimensions overflow")
				}
			}
			writeAnnotationOperation(content, "re f", span.x, y, span.width, thickness)
		}
		content.WriteString("Q\n")
		if maxBytes > 0 && content.Len() > maxBytes {
			return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
		}
	}
	return nil
}

// annotationRichStretchRank 为缺失宽度选择替代字体，窄类先向窄侧、宽类先向宽侧查找
// 入参: wanted 请求宽度, actual 可用宽度
// 返回: int 匹配优先级，数值越小越优先
func annotationRichStretchRank(wanted, actual int) int {
	if actual == 0 {
		actual = 5
	}
	if wanted <= 5 {
		if actual <= wanted {
			return wanted - actual
		}
		return actual + 9
	}
	if actual >= wanted {
		return actual - wanted
	}
	return 18 - actual
}

// annotationRichWeightRank 按CSS2字重替代顺序计算匹配优先级
// 入参: wanted 请求字重, actual 可用字重
// 返回: int 优先级，数值越小越优先
func annotationRichWeightRank(wanted, actual int) int {
	if wanted == actual {
		return 0
	}
	if wanted == 400 && actual == 500 || wanted == 500 && actual == 400 {
		return 1
	}
	if wanted <= 500 {
		if actual < wanted {
			return wanted - actual + 2
		}
		return actual + 1000
	}
	if actual > wanted {
		return actual - wanted + 2
	}
	return 1000 - actual + 1000
}

// annotationRichFamily 将通用字体族映射到当前可生成的标准字体族
// 入参: family CSS字体族
// 返回: string 字体族
func annotationRichFamily(family annotationRichFamilyName) string {
	if !family.generic {
		return family.name
	}
	switch strings.ToLower(family.name) {
	case "serif":
		return "Times"
	case "sans-serif":
		return "Helvetica"
	case "monospace":
		return "Courier"
	}
	return family.name
}

// annotationRichStandardFace 读取标准字体名称明确指定的家族和样式
// 入参: name 字体名称
// 返回: string 家族, int 字重, bool 斜体
func annotationRichStandardFace(name string) (string, int, bool) {
	switch name {
	case "Helvetica", "Helvetica-Bold", "Helvetica-Oblique", "Helvetica-BoldOblique":
		return "Helvetica", annotationRichFaceWeight(name), strings.Contains(name, "Oblique")
	case "Courier", "Courier-Bold", "Courier-Oblique", "Courier-BoldOblique":
		return "Courier", annotationRichFaceWeight(name), strings.Contains(name, "Oblique")
	case "Times-Roman", "Times-Bold", "Times-Italic", "Times-BoldItalic":
		return "Times", annotationRichFaceWeight(name), strings.Contains(name, "Italic")
	}
	return "", 0, false
}

// annotationRichFaceWeight 读取标准字体名称的常规或粗体字重
// 入参: name 标准字体名
// 返回: int 字重
func annotationRichFaceWeight(name string) int {
	if strings.Contains(name, "Bold") {
		return 700
	}
	return 400
}

// annotationRichStandardName 为标准家族选择最接近请求样式的字体
// 入参: family 家族, weight 字重, italic 斜体
// 返回: string 标准字体名，非标准家族为空
func annotationRichStandardName(family string, weight int, italic bool) string {
	var regular, bold, oblique, both string
	switch {
	case strings.EqualFold(family, "Helvetica"):
		regular, bold, oblique, both = "Helvetica", "Helvetica-Bold", "Helvetica-Oblique", "Helvetica-BoldOblique"
	case strings.EqualFold(family, "Courier"):
		regular, bold, oblique, both = "Courier", "Courier-Bold", "Courier-Oblique", "Courier-BoldOblique"
	case strings.EqualFold(family, "Times"):
		regular, bold, oblique, both = "Times-Roman", "Times-Bold", "Times-Italic", "Times-BoldItalic"
	default:
		return ""
	}
	useBold := annotationRichWeightRank(weight, 700) < annotationRichWeightRank(weight, 400)
	if italic && useBold {
		return both
	}
	if italic {
		return oblique
	}
	if useBold {
		return bold
	}
	return regular
}

// annotationRichGlyphs 按富文本样式选择源编码，分格可保留零字号字符的位置
// 入参: ctx 取消上下文, fonts 字体选择器, paragraphs 富文本, keepZero 是否保留零字号字符
// 返回: [][]annotationRichGlyph 段落字符, error 字体、编码或布局错误
func annotationRichGlyphs(ctx context.Context, fonts *annotationRichFonts, paragraphs []annotationRichParagraph, keepZero bool) ([][]annotationRichGlyph, error) {
	glyphs := make([][]annotationRichGlyph, len(paragraphs))
	selections := make(map[annotationRichStyleKey]*annotationRichFontSelection)
	for i := range paragraphs {
		capacity := 0
		for _, run := range paragraphs[i].runs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if keepZero || run.style.size == nil || *run.style.size != 0 {
				capacity += min(annotationRichGlyphCapacity-capacity, utf8.RuneCountInString(run.text))
			}
			if capacity == annotationRichGlyphCapacity {
				break
			}
		}
		if capacity != 0 {
			glyphs[i] = make([]annotationRichGlyph, 0, capacity)
		}
		for j := range paragraphs[i].runs {
			run := &paragraphs[i].runs[j]
			zero := run.style.size != nil && *run.style.size == 0
			if zero && !keepZero {
				continue
			}
			start := len(glyphs[i])
			key := annotationRichStyleKey{length: len(run.style.families), weight: run.style.weight, stretch: run.style.stretch}
			if key.length != 0 {
				key.first = &run.style.families[0]
			}
			if run.style.italic != nil {
				if *run.style.italic {
					key.italic = 2
				} else {
					key.italic = 1
				}
			}
			selection := selections[key]
			if selection == nil {
				selection = &annotationRichFontSelection{source: fonts, style: &run.style}
				if len(selections) < 256 {
					selections[key] = selection
				}
			}
			if !zero && annotationNeedsShaping(run.text) {
				return nil, &UnsupportedError{Feature: "generated complex-script rich text"}
			}
			for _, ch := range run.text {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if zero {
					glyphs[i] = append(glyphs[i], annotationRichGlyph{letter: annotationLetter{text: ch}, style: &run.style})
					continue
				}
				font, letter, err := selection.letter(ch)
				if err != nil {
					if keepZero || isFatalReaderError(err) {
						return nil, err
					}
					font, letters, err := fonts.selectText(run.style, run.text)
					if err != nil {
						return nil, err
					}
					glyphs[i] = glyphs[i][:start]
					for _, letter := range letters {
						glyphs[i] = append(glyphs[i], annotationRichGlyph{letter, font, &run.style})
					}
					break
				}
				glyphs[i] = append(glyphs[i], annotationRichGlyph{letter, font, &run.style})
			}
		}
	}
	return glyphs, nil
}

// writeAnnotationRichHorizontalRun 在横排行内定位文字，竖排字体按原点向量逐字补偿并检查内容流上限
// 入参: ctx 取消上下文, content 内容, glyphs 字符, state 默认状态, defaults 默认操作, matrix 定位矩阵, size 默认字号, x 横坐标, y 基线, contentLimit 内容流字节上限
// 返回: error 度量、超限或取消错误
func writeAnnotationRichHorizontalRun(ctx context.Context, content *strings.Builder, glyphs []annotationRichGlyph, state graphicsState, defaults string, matrix Matrix, size, x, y float64, contentLimit int) error {
	if !glyphs[0].font.font.Vertical {
		return writeAnnotationRichRun(ctx, content, glyphs, state, defaults, matrix, size, x, y, contentLimit)
	}
	for i, glyph := range glyphs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if glyph.letter.vertical == nil {
			return fmt.Errorf("missing vertical rich text metrics")
		}
		n := annotationRichSize(glyph, size) / 1000
		origin := glyph.letter.vertical.Origin
		ex := state.readExtra()
		var err error
		if i == 0 {
			err = writeAnnotationRichRun(ctx, content, glyphs[i:i+1], state, defaults, matrix, size, x+origin.X*n*ex.hscale, y+origin.Y*n, contentLimit)
		} else {
			err = writeAnnotationRichCodesLimited(ctx, content, glyphs[i:i+1], matrix, x+origin.X*n*ex.hscale, y+origin.Y*n, contentLimit)
		}
		if err != nil {
			return err
		}
		x += annotationRichAdvance(glyph, state, size, true)
	}
	return ctx.Err()
}

// writeAnnotationRichRun 在内容流字节上限内写入同一字体及样式的字符，保留原始编码和默认外观状态
// 入参: ctx 取消上下文, content 内容, glyphs 字符, state 默认状态, defaults 默认操作, matrix 定位矩阵, size 默认字号, x 横坐标, y 基线, contentLimit 内容流字节上限
// 返回: error 定位、超限或取消错误
func writeAnnotationRichRun(ctx context.Context, content *strings.Builder, glyphs []annotationRichGlyph, state graphicsState, defaults string, matrix Matrix, size, x, y float64, contentLimit int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	glyph := glyphs[0]
	fontSize := annotationRichSize(glyph, size)
	rise := state.readExtra().rise + glyph.style.rise
	if !finiteFloats([]float64{fontSize, rise}) {
		return fmt.Errorf("rich text state exceeds coordinate range")
	}
	content.WriteString("0 g 0 G 1 w [] 0 d\n" + defaults)
	fmt.Fprintf(content, "/%s ", escapeAnnotationName(glyph.font.name))
	writeAnnotationOperation(content, "Tf", fontSize)
	writeAnnotationOperation(content, "Ts", rise)
	if glyph.style.color != nil {
		color := glyph.style.color
		writeAnnotationOperation(content, "rg", color[0], color[1], color[2])
	}
	if contentLimit > 0 && content.Len() > contentLimit {
		return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	return writeAnnotationRichCodesLimited(ctx, content, glyphs, matrix, x, y, contentLimit)
}

// writeAnnotationRichCodesLimited 在内容流字节上限内写入文字位置和原始编码
// 入参: ctx 取消上下文, content 内容, glyphs 字符, matrix 定位矩阵, x 横坐标, y 基线, contentLimit 内容流字节上限
// 返回: error 定位、超限或取消错误
func writeAnnotationRichCodesLimited(ctx context.Context, content *strings.Builder, glyphs []annotationRichGlyph, matrix Matrix, x, y float64, contentLimit int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeAnnotationTextMatrix(content, matrix, x, y); err != nil {
		return err
	}
	content.WriteByte('<')
	for i, current := range glyphs {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if contentLimit > 0 && content.Len() > contentLimit {
				return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
			}
		}
		fmt.Fprintf(content, "%x", current.letter.code)
	}
	content.WriteString("> Tj\n")
	if contentLimit > 0 && content.Len() > contentLimit {
		return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	return nil
}

// annotationRichSize 读取字符的显式字号或默认外观字号
// 入参: glyph 字符, size 默认字号
// 返回: float64 字号
func annotationRichSize(glyph annotationRichGlyph, size float64) float64 {
	if glyph.style.size != nil {
		return *glyph.style.size
	}
	return size
}

// annotationRichAdvance 计算混合字号字符推进量，行末不计额外间距
// 入参: glyph 字符, state 文字状态, size 默认字号, following 后续是否有字符
// 返回: float64 推进量
func annotationRichAdvance(glyph annotationRichGlyph, state graphicsState, size float64, following bool) float64 {
	ex := state.readExtra()
	advance := glyph.letter.width / 1000 * annotationRichSize(glyph, size)
	if following {
		advance += ex.spacing
		if glyph.letter.word {
			advance += ex.wordSpacing
		}
	}
	return advance * ex.hscale
}

// annotationRichLayout 按段落、词边界及混合字号计算排版行
// 入参: ctx 取消上下文, paragraphs 段落字符, styles 段落样式, state 文字状态, size 默认字号, width 行宽, multiline 是否折行
// 返回: []annotationRichLine 排版行, float64 总高度, error 度量、超限或取消错误
func annotationRichLayout(ctx context.Context, paragraphs [][]annotationRichGlyph, styles []annotationRichParagraph, state graphicsState, size, width float64, multiline bool) ([]annotationRichLine, float64, error) {
	var lines []annotationRichLine
	for p, glyphs := range paragraphs {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		start, lastBreak, advance := 0, -1, 0.0
		for i := 0; i < len(glyphs); i++ {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			next := annotationRichAdvance(glyphs[i], state, size, false)
			if i > start {
				next += annotationRichAdvance(glyphs[i-1], state, size, true) - annotationRichAdvance(glyphs[i-1], state, size, false)
			}
			if multiline && advance+next > width && i > start {
				end := i
				if lastBreak >= start {
					end = lastBreak + 1
				}
				lineEnd := end
				for lineEnd > start && glyphs[lineEnd-1].letter.text == ' ' {
					if err := ctx.Err(); err != nil {
						return nil, 0, err
					}
					lineEnd--
				}
				if len(lines) >= maxAnnotationRichLines {
					return nil, 0, fmt.Errorf("%w: rich text line limit exceeded", ErrStreamLimitExceeded)
				}
				lines = append(lines, annotationRichLine{glyphs: glyphs[start:lineEnd], style: &styles[p].style})
				for end < len(glyphs) && glyphs[end].letter.text == ' ' {
					if err := ctx.Err(); err != nil {
						return nil, 0, err
					}
					end++
				}
				start, lastBreak, advance, i = end, -1, 0, end-1
				continue
			}
			advance += next
			if glyphs[i].letter.text == ' ' {
				lastBreak = i
			}
		}
		if len(lines) >= maxAnnotationRichLines {
			return nil, 0, fmt.Errorf("%w: rich text line limit exceeded", ErrStreamLimitExceeded)
		}
		lines = append(lines, annotationRichLine{glyphs: glyphs[start:], style: &styles[p].style})
	}
	ex := state.readExtra()
	total := 0.0
	for i := range lines {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		line := &lines[i]
		largest := size
		if line.style.size != nil {
			largest = *line.style.size
		}
		if len(line.glyphs) != 0 {
			largest = 0
		}
		for j, glyph := range line.glyphs {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			n := annotationRichSize(glyph, size)
			largest = max(largest, n)
			line.width += annotationRichAdvance(glyph, state, size, j+1 < len(line.glyphs))
			if n == 0 {
				continue
			}
			ascent, descent := .8*n, -.2*n
			if box := glyph.font.font.BoundingBox; box != nil && box.YMin < box.YMax {
				ascent, descent = box.YMax*n/1000, box.YMin*n/1000
			}
			line.ascent = max(line.ascent, ascent+ex.rise+glyph.style.rise)
			line.descent = min(line.descent, descent+ex.rise+glyph.style.rise)
		}
		if len(line.glyphs) == 0 {
			line.ascent, line.descent = .8*largest, -.2*largest
		}
		line.advance = max(line.ascent-line.descent, largest*1.2)
		if ex.leading > 0 {
			line.advance = max(line.ascent-line.descent, ex.leading)
		}
		total += line.advance
		if i+1 == len(lines) {
			total += line.ascent - line.descent - line.advance
		}
		for _, n := range []float64{line.width, line.ascent, line.descent, line.advance, total} {
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return nil, 0, fmt.Errorf("rich text dimensions overflow")
			}
		}
	}
	return lines, total, ctx.Err()
}

// annotationRichVerticalBounds 计算原字体的竖排边界，横排字体按正立字框置入单元
// 入参: glyph 字符, state 默认文字状态, size 默认字号, pen 列内位置
// 返回: Rectangle 字形边界, float64 推进量, Point 横排字体定位补偿, error 度量错误
func annotationRichVerticalBounds(glyph annotationRichGlyph, state graphicsState, size, pen float64) (Rectangle, float64, Point, error) {
	n := annotationRichSize(glyph, size)
	if n == 0 {
		return Rectangle{}, 0, Point{}, nil
	}
	state = state.detach()
	ex := state.editExtra()
	state.font, ex.rise = glyph.font.font, ex.rise+glyph.style.rise
	letter := glyph.letter
	var offset Point
	if !state.font.Vertical {
		box := Rectangle{0, -200, letter.width, 800}
		if b := state.font.BoundingBox; b != nil && b.XMin < b.XMax && b.YMin < b.YMax {
			box = *b
		}
		metrics := VerticalMetrics{Origin: Point{(box.XMin + box.XMax) / 2, box.YMax}, Advance: -max(1000, box.YMax-box.YMin)}
		letter.vertical = &metrics
		offset = Point{-metrics.Origin.X * n * ex.hscale / 1000, -metrics.Origin.Y * n / 1000}
	}
	box, advance, err := annotationVerticalBounds(letter, state, n, pen)
	return box, advance, offset, err
}

// readAnnotationRich 读取PDF文本编码的富文本XML，保留段落和行内样式
// 入参: ctx 取消上下文, object 富文本对象, defaults 默认样式字符串, align 默认对齐
// 返回: []annotationRichParagraph 段落, error XML、样式、超限、引用或取消错误
func (r *Reader) readAnnotationRich(ctx context.Context, object Object, defaults Object, align int) ([]annotationRichParagraph, error) {
	text, err := r.annotationTextString(ctx, object)
	if err != nil {
		return nil, err
	}
	style := annotationRichStyle{align: align}
	if defaults != nil {
		value, err := r.readAnnotationText(ctx, Annotation{Dictionary: Dictionary{"DS": defaults}}, "DS", nil)
		if err != nil {
			return nil, err
		}
		if len(value) > annotationRichContentLimit(r) {
			return nil, fmt.Errorf("%w: rich text default style limit exceeded", ErrStreamLimitExceeded)
		}
		style, err = annotationRichCSSStyle(ctx, style, style, value)
		if err != nil {
			return nil, err
		}
	}
	decoder := xml.NewDecoder(&contextInput{ctx: ctx, reader: strings.NewReader(text)})
	decoder.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(charset) {
		case "utf-16", "utf-16be", "utf-16le", "us-ascii":
			return input, nil
		default:
			return nil, &UnsupportedError{Feature: "rich text XML encoding " + charset}
		}
	}
	var stack []annotationRichStyle
	var paragraphs []annotationRichParagraph
	paragraph := -1
	nodes, steps := 0, 0
	root, closed := false, false
	for {
		if steps&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		steps++
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			if canceled := ctx.Err(); canceled != nil {
				return nil, canceled
			}
			return nil, fmt.Errorf("invalid rich text XML: %w", err)
		}
		switch token := token.(type) {
		case xml.StartElement:
			if closed {
				return nil, fmt.Errorf("invalid rich text document structure")
			}
			if len(stack) >= maxAnnotationRichDepth {
				return nil, fmt.Errorf("%w: rich text nesting depth limit exceeded", ErrStreamLimitExceeded)
			}
			if nodes+1+len(token.Attr) > maxAnnotationRichNodes {
				return nil, fmt.Errorf("%w: rich text node limit exceeded", ErrStreamLimitExceeded)
			}
			nodes += 1 + len(token.Attr)
			if token.Name.Space != "http://www.w3.org/1999/xhtml" {
				return nil, fmt.Errorf("invalid rich text element namespace")
			}
			current := style
			if len(stack) != 0 {
				current = stack[len(stack)-1]
			}
			parent := current
			if len(stack) == 0 {
				parent.rise = 0
			} else {
				current.decoration = 0
			}
			switch token.Name.Local {
			case "body":
				if root || len(stack) != 0 {
					return nil, fmt.Errorf("invalid rich text root")
				}
				root = true
			case "p":
				if len(stack) != 1 {
					return nil, fmt.Errorf("invalid rich text paragraph nesting")
				}
			case "b":
				current.weight = 700
			case "i":
				italic := true
				current.italic = &italic
			case "span":
			default:
				return nil, &UnsupportedError{Feature: "rich text element " + token.Name.Local}
			}
			if !root {
				return nil, fmt.Errorf("missing rich text body")
			}
			for _, attr := range token.Attr {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				switch {
				case attr.Name.Space == "" && attr.Name.Local == "style":
					current, err = annotationRichCSSStyle(ctx, parent, current, attr.Value)
					if err != nil {
						return nil, err
					}
				case attr.Name.Space == "" && attr.Name.Local == "dir":
					if strings.EqualFold(attr.Value, "rtl") {
						return nil, &UnsupportedError{Feature: "rich text direction rtl"}
					}
					if !strings.EqualFold(attr.Value, "ltr") {
						return nil, fmt.Errorf("invalid rich text direction")
					}
				case attr.Name.Space == "xmlns" || attr.Name.Local == "xmlns", (attr.Name.Space == "http://www.xfa.org/schema/xfa-data/1.0/" || attr.Name.Space == "http://www.xfa.org/schema/xfa-data/1.0") && (attr.Name.Local == "contentType" || attr.Name.Local == "APIVersion" || attr.Name.Local == "spec"):
				default:
					return nil, &UnsupportedError{Feature: "rich text attribute " + attr.Name.Local}
				}
			}
			if current.decoration != 0 {
				depth := 1
				if current.decorations != nil {
					depth = current.decorations.depth + 1
				}
				if depth > maxAnnotationRichDecorations {
					return nil, fmt.Errorf("%w: rich text decoration depth limit exceeded", ErrStreamLimitExceeded)
				}
				current.decorations = &annotationRichDecoration{parent: current.decorations, kind: current.decoration, size: current.size, color: current.color, rise: current.rise, depth: depth}
			}
			if token.Name.Local == "p" {
				paragraphs = append(paragraphs, annotationRichParagraph{style: current})
				paragraph = len(paragraphs) - 1
			}
			stack = append(stack, current)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, fmt.Errorf("invalid rich text closing element")
			}
			if token.Name.Local == "p" {
				paragraph = -1
			}
			stack = stack[:len(stack)-1]
			closed = len(stack) == 0
		case xml.CharData:
			if len(stack) == 0 {
				if strings.TrimSpace(string(token)) != "" {
					return nil, fmt.Errorf("rich text outside body")
				}
				continue
			}
			if paragraph < 0 {
				if strings.Trim(string(token), " \t\r\n") == "" {
					continue
				}
				if nodes >= maxAnnotationRichNodes {
					return nil, fmt.Errorf("%w: rich text node limit exceeded", ErrStreamLimitExceeded)
				}
				nodes++
				paragraphs = append(paragraphs, annotationRichParagraph{style: stack[0]})
				paragraph = len(paragraphs) - 1
			}
			p := &paragraphs[paragraph]
			var normalized strings.Builder
			space := len(p.runs) == 0
			if !space {
				space = strings.HasSuffix(p.runs[len(p.runs)-1].text, " ")
			}
			check := 0
			for index, ch := range string(token) {
				if index >= check {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					check = index + 256
				}
				if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
					if !space {
						normalized.WriteByte(' ')
					}
					space = true
				} else {
					normalized.WriteRune(ch)
					space = false
				}
			}
			if normalized.Len() != 0 {
				if nodes >= maxAnnotationRichNodes {
					return nil, fmt.Errorf("%w: rich text node limit exceeded", ErrStreamLimitExceeded)
				}
				nodes++
				p.runs = append(p.runs, annotationRichRun{normalized.String(), stack[len(stack)-1]})
			}
		case xml.Directive:
			return nil, &UnsupportedError{Feature: "rich text XML directive"}
		}
	}
	if !root || !closed || len(stack) != 0 {
		return nil, fmt.Errorf("incomplete rich text body")
	}
	for i := range paragraphs {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		runs := paragraphs[i].runs
		for len(runs) != 0 {
			runs[len(runs)-1].text = strings.TrimRight(runs[len(runs)-1].text, " ")
			if runs[len(runs)-1].text != "" {
				break
			}
			runs = runs[:len(runs)-1]
		}
		paragraphs[i].runs = runs
	}
	return paragraphs, ctx.Err()
}

// add 在取消上下文和片段上限内收集并合并同一来源的连续装饰，横向范围包括适用的字词间距
// 入参: ctx 取消上下文, glyph 字符, state 文字状态, size 默认字号, x 起点, y 基线, width 推进量
// 返回: error 取消或装饰数量超限错误
func (d *annotationRichDecorations) add(ctx context.Context, glyph annotationRichGlyph, state graphicsState, size, x, y, width float64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if annotationRichSize(glyph, size) == 0 || width == 0 {
		return nil
	}
	start := len(d.spans)
	for origin := glyph.style.decorations; origin != nil; origin = origin.parent {
		fontSize := size
		if origin.size != nil {
			fontSize = *origin.size
		}
		if fontSize != 0 {
			baseline := y + state.readExtra().rise + origin.rise
			if index, ok := d.last[origin]; ok {
				previous := &d.spans[index]
				if previous.y == baseline && previous.size == fontSize && previous.x+previous.width == x && previous.width*width > 0 {
					previous.width += width
					continue
				}
			}
			if len(d.spans) >= maxAnnotationRichDecorationSpans {
				return fmt.Errorf("%w: rich text decoration span limit exceeded", ErrStreamLimitExceeded)
			}
			d.spans = append(d.spans, annotationRichDecorationSpan{origin, x, baseline, width, fontSize})
		}
	}
	slices.Reverse(d.spans[start:])
	if len(d.spans) != start && d.last == nil {
		d.last = make(map[*annotationRichDecoration]int)
	}
	for i := start; i < len(d.spans); i++ {
		d.last[d.spans[i].origin] = i
	}
	return nil
}

// letter 复用当前样式的字符字体，字体资源增加时失效重选
// 入参: ch Unicode字符
// 返回: *annotationRichFont 字体, annotationLetter 编码和度量, error 字体或取消错误
func (s *annotationRichFontSelection) letter(ch rune) (*annotationRichFont, annotationLetter, error) {
	if err := s.source.ctx.Err(); err != nil {
		return nil, annotationLetter{}, err
	}
	if s.generation == len(s.source.entries) {
		if font := s.cache[ch]; font != nil {
			return font, font.letters[ch], nil
		}
	}
	font, letter, err := s.source.selectLetter(*s.style, ch)
	if s.generation != len(s.source.entries) {
		clear(s.cache)
		s.generation = len(s.source.entries)
	}
	if err == nil {
		if s.cache == nil {
			s.cache = make(map[rune]*annotationRichFont)
		}
		s.cache[ch] = font
	}
	return font, letter, err
}

// newAnnotationRichFonts 建立外观独立的字体字典及字符映射
// 入参: ctx 取消上下文, resources 外观资源, base 默认字体, name 默认字体名, paragraphs 富文本
// 返回: *annotationRichFonts 字体选择器, error 字体或资源错误
func (r *Reader) newAnnotationRichFonts(ctx context.Context, resources Dictionary, base *Font, name Name, paragraphs []annotationRichParagraph) (*annotationRichFonts, error) {
	value, err := r.Resolve(resources["Font"])
	if err != nil {
		return nil, err
	}
	fonts, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid rich text font resources")
	}
	s := &annotationRichFonts{reader: r, ctx: ctx, fonts: maps.Clone(fonts), wanted: map[rune]bool{}}
	for _, paragraph := range paragraphs {
		for _, run := range paragraph.runs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if run.style.size != nil && *run.style.size == 0 {
				continue
			}
			for _, ch := range run.text {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				s.wanted[ch] = true
			}
		}
	}
	s.wanted[' '] = true
	s.base, err = s.add(name, base)
	if err != nil {
		return nil, err
	}
	type familySliceKey struct {
		first  *annotationRichFamilyName
		length int
	}
	seenSlices := map[familySliceKey]bool{}
	families := map[string]bool{}
	for _, paragraph := range paragraphs {
		for _, run := range paragraph.runs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if run.style.size != nil && *run.style.size == 0 {
				continue
			}
			if len(run.style.families) != 0 {
				key := familySliceKey{&run.style.families[0], len(run.style.families)}
				if seenSlices[key] {
					continue
				}
				seenSlices[key] = true
				for _, family := range run.style.families {
					families[strings.ToLower(annotationRichFamily(family))] = true
				}
			} else if run.style.weight != 0 || run.style.italic != nil || run.style.stretch != 0 {
				families[strings.ToLower(s.base.family)] = true
			}
		}
	}
	if len(families) == 0 {
		resources["Font"] = s.fonts
		return s, nil
	}
	names := make([]Name, 0, len(fonts))
	for name := range fonts {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, other := range names {
		if other == name {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		family, err := r.annotationRichResourceFamily(ctx, fonts[other])
		if err != nil {
			if isFatalReaderError(err) {
				return nil, err
			}
			continue
		}
		if canceled := ctx.Err(); canceled != nil {
			return nil, canceled
		}
		if !families[strings.ToLower(family)] {
			continue
		}
		font, err := r.ReadFontContext(ctx, fonts[other])
		if err != nil {
			return nil, err
		}
		if _, err := s.add(other, font); err != nil {
			return nil, err
		}
	}
	resources["Font"] = s.fonts
	return s, nil
}

// annotationRichResourceFamily 读取字体家族元信息，不解码无关字体程序
// 入参: ctx 取消上下文, object 字体资源
// 返回: string 家族, error 字典或引用错误
func (r *Reader) annotationRichResourceFamily(ctx context.Context, object Object) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	value, err := r.Resolve(object)
	if err != nil {
		return "", err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return "", fmt.Errorf("invalid rich text font dictionary")
	}
	baseFont, err := r.Resolve(dict["BaseFont"])
	if err != nil {
		return "", err
	}
	name, _ := baseFont.(Name)
	family, _, _ := annotationRichStandardFace(string(name))
	if family == "" {
		family = string(name)
		if len(family) > 7 && family[6] == '+' && strings.Trim(family[:6], "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
			family = family[7:]
		}
	}
	subtype, err := r.Resolve(dict["Subtype"])
	if err != nil {
		return "", err
	}
	if subtype == Name("Type0") {
		value, err = r.Resolve(dict["DescendantFonts"])
		if err != nil {
			return "", err
		}
		children, ok := value.(Array)
		if !ok || len(children) != 1 {
			return "", fmt.Errorf("invalid rich text descendant fonts")
		}
		value, err = r.Resolve(children[0])
		if err != nil {
			return "", err
		}
		dict, ok = value.(Dictionary)
		if !ok {
			return "", fmt.Errorf("invalid rich text descendant font")
		}
	}
	value, err = r.Resolve(dict["FontDescriptor"])
	if err != nil {
		return "", err
	}
	if descriptor, ok := value.(Dictionary); ok {
		fontFamily, err := r.Resolve(descriptor["FontFamily"])
		if err != nil {
			return "", err
		}
		if fontFamily != nil {
			return r.readAnnotationText(ctx, Annotation{Dictionary: Dictionary{"FontFamily": fontFamily}}, "FontFamily", nil)
		}
	}
	return family, ctx.Err()
}

// add 注册可复用字体并按描述符读取家族、字重、宽度和斜体属性
// 入参: name 外观资源名, font 字体
// 返回: *annotationRichFont 字体信息, error 描述符或字符映射错误
func (s *annotationRichFonts) add(name Name, font *Font) (*annotationRichFont, error) {
	family, weight, italic := annotationRichStandardFace(font.Name)
	stretch := 5
	if family == "" {
		family, weight = font.Name, 400
		if len(family) > 7 && family[6] == '+' && strings.Trim(family[:6], "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
			family = family[7:]
		}
	}
	dict := font.Dictionary
	if font.composite {
		value, err := s.reader.Resolve(dict["DescendantFonts"])
		if err != nil {
			return nil, err
		}
		value, err = s.reader.Resolve(value.(Array)[0])
		if err != nil {
			return nil, err
		}
		dict = value.(Dictionary)
	}
	value, err := s.reader.Resolve(dict["FontDescriptor"])
	if err != nil {
		return nil, err
	}
	if descriptor, ok := value.(Dictionary); ok {
		value, err := s.reader.Resolve(descriptor["FontStretch"])
		if err != nil {
			return nil, err
		}
		if value != nil {
			switch value {
			case Name("UltraCondensed"):
				stretch = 1
			case Name("ExtraCondensed"):
				stretch = 2
			case Name("Condensed"):
				stretch = 3
			case Name("SemiCondensed"):
				stretch = 4
			case Name("Normal"):
				stretch = 5
			case Name("SemiExpanded"):
				stretch = 6
			case Name("Expanded"):
				stretch = 7
			case Name("ExtraExpanded"):
				stretch = 8
			case Name("UltraExpanded"):
				stretch = 9
			default:
				return nil, fmt.Errorf("invalid rich text font descriptor stretch")
			}
		}
		fontFamily, err := s.reader.Resolve(descriptor["FontFamily"])
		if err != nil {
			return nil, err
		}
		if fontFamily != nil {
			family, err = s.reader.readAnnotationText(s.ctx, Annotation{Dictionary: Dictionary{"FontFamily": fontFamily}}, "FontFamily", nil)
			if err != nil {
				return nil, err
			}
		}
		fontWeight, err := s.reader.Resolve(descriptor["FontWeight"])
		if err != nil {
			return nil, err
		}
		if fontWeight != nil {
			n, err := s.reader.number(fontWeight)
			if err != nil || n < 100 || n > 900 || math.IsNaN(n) {
				return nil, fmt.Errorf("invalid rich text font descriptor weight")
			}
			weight = int(n)
		}
		flagsValue, err := s.reader.Resolve(descriptor["Flags"])
		if err != nil {
			return nil, err
		}
		if flagsValue != nil {
			flags, ok := flagsValue.(Integer)
			if !ok {
				return nil, fmt.Errorf("invalid rich text font descriptor flags")
			}
			italic = flags&(1<<6) != 0
		}
	}
	letters, err := annotationLetterLookup(s.ctx, font, s.wanted)
	if err != nil {
		return nil, err
	}
	entry := &annotationRichFont{name: name, font: font, family: family, weight: weight, stretch: stretch, italic: italic, letters: letters}
	s.entries = append(s.entries, entry)
	return entry, nil
}

// selectLetter 按字体列表、样式及字形覆盖选择原始字符编码
// 入参: style 文字样式, ch 字符
// 返回: *annotationRichFont 字体, annotationLetter 编码, error 未覆盖的字体或字形
func (s *annotationRichFonts) selectLetter(style annotationRichStyle, ch rune) (*annotationRichFont, annotationLetter, error) {
	font, err := s.selectFont(style, func(entry *annotationRichFont) (bool, error) {
		_, ok := entry.letters[ch]
		return ok, nil
	})
	if err != nil {
		return nil, annotationLetter{}, err
	}
	if font == nil {
		return nil, annotationLetter{}, &UnsupportedError{Feature: fmt.Sprintf("rich text fonts have no matching face and encoding for U+%04X", ch)}
	}
	return font, font.letters[ch], nil
}

// selectText 为同一样式的文本复用完整源编码，不跨样式组合连字
// 入参: style 文字样式, text 同样式原文
// 返回: *annotationRichFont 字体, []annotationLetter 编码, error 字体、编码或取消错误
func (s *annotationRichFonts) selectText(style annotationRichStyle, text string) (*annotationRichFont, []annotationLetter, error) {
	encoded := make(map[*annotationRichFont][]annotationLetter)
	font, err := s.selectFont(style, func(entry *annotationRichFont) (bool, error) {
		letters, found := encoded[entry]
		if !found {
			var letterErr error
			letters, letterErr = annotationLetters(s.ctx, entry.font, text)
			if letterErr != nil {
				if isFatalReaderError(letterErr) {
					return false, letterErr
				}
				letters = nil
			}
			encoded[entry] = letters
		}
		return letters != nil, nil
	})
	if err != nil {
		return nil, nil, err
	}
	if canceled := s.ctx.Err(); canceled != nil {
		return nil, nil, canceled
	}
	if font == nil {
		return nil, nil, &UnsupportedError{Feature: "rich text fonts cannot encode source text"}
	}
	return font, encoded[font], nil
}

// selectFont 按字体家族、样式优先级和编码覆盖选择字体
// 入参: style 文字样式, covered 编码覆盖检查
// 返回: *annotationRichFont 匹配字体，未找到时为空, error 字体或取消错误
func (s *annotationRichFonts) selectFont(style annotationRichStyle, covered func(*annotationRichFont) (bool, error)) (*annotationRichFont, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	families := style.families
	weight, italic, stretch := style.weight, s.base.italic, style.stretch
	if weight == 0 {
		weight = s.base.weight
	}
	if style.italic != nil {
		italic = *style.italic
	}
	if stretch == 0 {
		stretch = 5
	}
	if len(families) == 0 {
		if style.weight == 0 && style.italic == nil && style.stretch == 0 {
			ok, err := covered(s.base)
			if err != nil {
				return nil, err
			}
			if ok {
				return s.base, nil
			}
			return nil, nil
		}
		families = []annotationRichFamilyName{{name: s.base.family}}
	}
	for _, requested := range families {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		family := annotationRichFamily(requested)
		if standard := annotationRichStandardName(family, weight, italic); standard != "" {
			exists := false
			for _, entry := range s.entries {
				exists = exists || entry.font.Name == standard && strings.EqualFold(entry.family, family) && entry.italic == italic
			}
			if !exists {
				object := Dictionary{"Type": Name("Font"), "Subtype": Name("Type1"), "BaseFont": Name(standard), "Encoding": Name("WinAnsiEncoding")}
				font, err := s.reader.ReadFontContext(s.ctx, object)
				if err != nil {
					return nil, err
				}
				name := Name(fmt.Sprintf("RichFont%d", len(s.fonts)))
				for s.fonts[name] != nil {
					name += "_"
				}
				if _, err := s.add(name, font); err != nil {
					return nil, err
				}
				s.fonts[name] = object
			}
		}
		var best *annotationRichFont
		bestWidth, bestWeight := 0, 0
		for _, entry := range s.entries {
			if err := s.ctx.Err(); err != nil {
				return nil, err
			}
			if !strings.EqualFold(family, entry.family) || entry.italic != italic {
				continue
			}
			widthRank := annotationRichStretchRank(stretch, entry.stretch)
			weightRank := annotationRichWeightRank(weight, entry.weight)
			if best == nil || widthRank < bestWidth || widthRank == bestWidth && weightRank < bestWeight {
				best, bestWidth, bestWeight = entry, widthRank, weightRank
			} else if widthRank == bestWidth && weightRank == bestWeight {
				bestOK, err := covered(best)
				if err != nil {
					return nil, err
				}
				if !bestOK {
					best = entry
				} else if entry.font.Vertical == s.base.font.Vertical && best.font.Vertical != s.base.font.Vertical {
					entryOK, err := covered(entry)
					if err != nil {
						return nil, err
					}
					if entryOK {
						best = entry
					}
				}
			}
		}
		if best != nil {
			ok, err := covered(best)
			if err != nil {
				return nil, err
			}
			if ok {
				return best, nil
			}
		}
	}
	return nil, nil
}

// writeAnnotationRichText 生成富文本外观，保留混合字体、颜色和基线偏移
// 入参: ctx 取消上下文, annotation 注解, object 富文本, flags 字段标志, frame 内框, border 边框, resources 外观资源, content 内容
// 返回: error 富文本、布局或字体错误
func (r *Reader) writeAnnotationRichText(ctx context.Context, annotation Annotation, object Object, flags Integer, frame Rectangle, border *annotationBorder, resources Dictionary, content *strings.Builder) error {
	dict := annotation.Dictionary
	align := Integer(0)
	if value, err := r.Resolve(dict["Q"]); err != nil {
		return err
	} else if value != nil {
		var ok bool
		align, ok = value.(Integer)
		if !ok || align < 0 || align > 2 {
			return fmt.Errorf("invalid field justification")
		}
	}
	paragraphs, err := r.readAnnotationRich(ctx, object, dict["DS"], int(align))
	if err != nil {
		return err
	}
	visible := false
	for i := range paragraphs {
		for j := range paragraphs[i].runs {
			run := &paragraphs[i].runs[j]
			if flags&(1<<13) != 0 {
				run.text = strings.Repeat("*", utf8.RuneCountInString(run.text))
			}
			visible = visible || run.text != "" && (run.style.size == nil || *run.style.size != 0)
		}
	}
	if !visible {
		return nil
	}
	comb, err := r.annotationComb(dict, flags)
	if err != nil {
		return err
	}
	w, h := frame.XMax-frame.XMin, frame.YMax-frame.YMin
	inset := math.Min(math.Max(1, border.width)+1, math.Min(w, h)/2)
	x, y, width, height := frame.XMin+inset, frame.YMin+inset, w-2*inset, h-2*inset
	if width <= 0 || height <= 0 {
		return nil
	}
	p, name, stateContent, err := r.annotationTextState(ctx, dict["DA"], resources)
	if err != nil {
		return err
	}
	if p.state.font == nil || p.state.fontSize < 0 || p.state.readExtra().hscale <= 0 {
		return fmt.Errorf("invalid rich text default font")
	}
	clipWidth, clipHeight := width, height
	matrix, width, height, err := annotationTextLayout(p.textMatrix, x, y, width, height)
	if err != nil {
		return err
	}
	fonts, err := r.newAnnotationRichFonts(ctx, resources, p.state.font, name, paragraphs)
	if err != nil {
		return err
	}
	glyphs, err := annotationRichGlyphs(ctx, fonts, paragraphs, comb > 0)
	if err != nil {
		return err
	}
	free := annotation.Subtype == "FreeText"
	multiline := free || flags&(1<<12) != 0
	if !multiline && len(paragraphs) > 1 {
		all := glyphs[0]
		for i := 1; i < len(glyphs); i++ {
			if len(glyphs[i]) != 0 && len(all) != 0 {
				style := glyphs[i][0].style
				space := annotationRichGlyph{letter: annotationLetter{text: ' '}, style: style}
				if style.size == nil || *style.size != 0 {
					space.font, space.letter, err = fonts.selectLetter(*style, ' ')
					if err != nil {
						return err
					}
				}
				all = append(all, space)
			}
			all = append(all, glyphs[i]...)
		}
		glyphs, paragraphs = [][]annotationRichGlyph{all}, paragraphs[:1]
	}
	if comb > 0 && len(glyphs[0]) > comb {
		return fmt.Errorf("field value exceeds comb length")
	}
	state := p.state.detach()
	if comb > 0 {
		ex := state.editExtra()
		ex.spacing, ex.wordSpacing = 0, 0
	}
	contentLimit := annotationRichContentLimit(r)
	if p.state.font.Vertical {
		layout := annotationRichVertical{
			glyphs: glyphs, paragraphs: paragraphs, state: state, defaults: stateContent, matrix: matrix,
			frame: Rectangle{x, y, x + width, y + height}, clip: Rectangle{x, y, x + clipWidth, y + clipHeight},
			multiline: multiline, comb: comb, align: int(align), maxBytes: contentLimit, free: free,
		}
		return layout.write(ctx, content)
	}
	size := p.state.fontSize
	if size == 0 {
		low, high := 0.0, height
		for range 32 {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidate := low + (high-low)/2
			lines, total, err := annotationRichLayout(ctx, glyphs, paragraphs, state, candidate, width, multiline)
			if err != nil {
				return err
			}
			fits := total <= height
			for _, line := range lines {
				if err := ctx.Err(); err != nil {
					return err
				}
				if comb > 0 {
					for _, glyph := range line.glyphs {
						fits = fits && annotationRichAdvance(glyph, state, candidate, false) <= width/float64(comb)
					}
				} else {
					fits = fits && line.width <= width
				}
			}
			if fits {
				low = candidate
			} else {
				high = candidate
			}
		}
		size = low
		if size == 0 {
			size = min(12, height)
		}
	}
	lines, total, err := annotationRichLayout(ctx, glyphs, paragraphs, state, size, width, multiline)
	if err != nil {
		return err
	}
	decorated := annotationRichDecorated(lines)
	var decorations annotationRichDecorations
	var decorationDefaults string
	if decorated {
		decorationDefaults, err = annotationRichDecorationDefaults(ctx, stateContent)
		if err != nil {
			return err
		}
	}
	content.WriteString("q\n")
	writeAnnotationOperation(content, "re W n", x, y, clipWidth, clipHeight)
	if !free {
		content.WriteString("/Tx BMC\n")
	}
	if decorated {
		content.WriteString("q\n")
	}
	content.WriteString("BT\n")
	top := y + height
	if !multiline {
		top = y + (height+total)/2
	}
	for _, line := range lines {
		if err := ctx.Err(); err != nil {
			return err
		}
		left := x + float64(line.style.align)*(width-line.width)/2
		baseline := top - line.ascent
		firstCell := 0
		if comb > 0 {
			if line.style.align == 1 {
				firstCell = (comb - len(line.glyphs)) / 2
			} else if line.style.align == 2 {
				firstCell = comb - len(line.glyphs)
			}
		}
		for start := 0; start < len(line.glyphs); {
			glyph := line.glyphs[start]
			end := start + 1
			for comb == 0 && end < len(line.glyphs) && line.glyphs[end].font == glyph.font && line.glyphs[end].style == glyph.style {
				if err := ctx.Err(); err != nil {
					return err
				}
				end++
			}
			fontSize := annotationRichSize(glyph, size)
			if comb > 0 {
				left = x + (float64(firstCell+start)+.5)*width/float64(comb) - annotationRichAdvance(glyph, state, size, false)/2
				if fontSize == 0 {
					start = end
					continue
				}
			}
			if err := writeAnnotationRichHorizontalRun(ctx, content, line.glyphs[start:end], p.state, stateContent, matrix, size, left, baseline, contentLimit); err != nil {
				return err
			}
			runLeft := left
			for i := start; i < end; i++ {
				left += annotationRichAdvance(line.glyphs[i], state, size, i+1 < len(line.glyphs))
			}
			if err := decorations.add(ctx, glyph, p.state, size, runLeft, baseline, left-runLeft); err != nil {
				return err
			}
			start = end
		}
		top -= line.advance
	}
	content.WriteString("ET\n")
	if decorated {
		content.WriteString("Q\n")
		if err := writeAnnotationRichDecorations(ctx, content, decorations.spans, decorationDefaults, matrix, contentLimit); err != nil {
			return err
		}
	}
	if !free {
		content.WriteString("EMC\n")
	}
	content.WriteString("Q\n")
	if content.Len() > contentLimit {
		return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	return ctx.Err()
}

// write 生成混合字体竖排外观，文字裁剪与装饰分别绘制
// 入参: ctx 取消上下文, content 外观内容
// 返回: error 布局、度量、超限或取消错误
func (v annotationRichVertical) write(ctx context.Context, content *strings.Builder) error {
	width, height := v.frame.XMax-v.frame.XMin, v.frame.YMax-v.frame.YMin
	size := v.state.fontSize
	if size == 0 {
		low, high := 0.0, height
		for range 32 {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidate := low + (high-low)/2
			columns, total, err := v.columns(ctx, candidate)
			if err != nil {
				return err
			}
			fits := total <= width
			for _, column := range columns {
				if err := ctx.Err(); err != nil {
					return err
				}
				if v.comb == 0 {
					fits = fits && column.bounds.YMax-column.bounds.YMin <= height
				} else {
					for _, glyph := range column.glyphs {
						if err := ctx.Err(); err != nil {
							return err
						}
						box, _, _, err := annotationRichVerticalBounds(glyph, v.state, candidate, 0)
						if err != nil {
							return err
						}
						fits = fits && box.YMax-box.YMin <= height/float64(v.comb)
					}
				}
			}
			if fits {
				low = candidate
			} else {
				high = candidate
			}
		}
		size = low
		if size == 0 {
			size = min(12, height)
		}
	}
	columns, total, err := v.columns(ctx, size)
	if err != nil {
		return err
	}
	decorated := false
	for _, column := range columns {
		for _, glyph := range column.glyphs {
			if err := ctx.Err(); err != nil {
				return err
			}
			decorated = decorated || glyph.style.decorations != nil
		}
	}
	var decorationDefaults string
	if decorated {
		decorationDefaults, err = annotationRichDecorationDefaults(ctx, v.defaults)
		if err != nil {
			return err
		}
	}
	content.WriteString("q\n")
	writeAnnotationOperation(content, "re W n", v.clip.XMin, v.clip.YMin, v.clip.XMax-v.clip.XMin, v.clip.YMax-v.clip.YMin)
	if !v.free {
		content.WriteString("/Tx BMC\n")
	}
	if decorated {
		content.WriteString("q\n")
	}
	content.WriteString("BT\n")
	right := v.frame.XMin + float64(v.align)*(width-total)/2 + total
	var decorations []annotationRichVerticalDecoration
	var lastDecoration map[*annotationRichDecoration]int
	if decorated {
		lastDecoration = make(map[*annotationRichDecoration]int)
	}
	for _, column := range columns {
		if err := ctx.Err(); err != nil {
			return err
		}
		ink := column.bounds.XMax - column.bounds.XMin
		x := right - column.advance + float64(column.style.align)*(column.advance-ink)/2 - column.bounds.XMin
		y := v.frame.YMax - column.bounds.YMax
		if !v.multiline {
			y = v.frame.YMin + (height-column.bounds.YMax-column.bounds.YMin)/2
		}
		pen := 0.0
		for i := 0; i < len(column.glyphs); {
			glyph := column.glyphs[i]
			if err := ctx.Err(); err != nil {
				return err
			}
			box, advance, offset, err := annotationRichVerticalBounds(glyph, v.state, size, pen)
			if err != nil {
				return err
			}
			fontSize := annotationRichSize(glyph, size)
			if fontSize == 0 {
				i++
				continue
			}
			end := i + 1
			for v.comb == 0 && glyph.font.font.Vertical && end < len(column.glyphs) && column.glyphs[end].font == glyph.font && column.glyphs[end].style == glyph.style {
				if err := ctx.Err(); err != nil {
					return err
				}
				_, next, _, err := annotationRichVerticalBounds(column.glyphs[end], v.state, size, pen+advance)
				if err != nil {
					return err
				}
				advance += next
				end++
			}
			baseline := y + pen
			if v.comb > 0 {
				baseline = v.frame.YMax - (float64(i)+.5)*height/float64(v.comb) - (box.YMin+box.YMax)/2 + pen
			}
			point := v.matrix.Apply(Point{x + offset.X, baseline + offset.Y})
			if math.IsNaN(point.X) || math.IsInf(point.X, 0) || math.IsNaN(point.Y) || math.IsInf(point.Y, 0) {
				return fmt.Errorf("vertical rich text position overflow")
			}
			if err := writeAnnotationRichRun(ctx, content, column.glyphs[i:end], v.state, v.defaults, v.matrix, size, x+offset.X, baseline+offset.Y, v.maxBytes); err != nil {
				return err
			}
			if decorated {
				start := len(decorations)
				for origin := glyph.style.decorations; origin != nil; origin = origin.parent {
					if err := ctx.Err(); err != nil {
						return err
					}
					n := size
					if origin.size != nil {
						n = *origin.size
					}
					if n == 0 {
						continue
					}
					top := baseline + v.state.readExtra().rise + origin.rise
					length := advance
					if index, ok := lastDecoration[origin]; ok {
						previous := &decorations[index]
						if previous.x == x && previous.y+previous.height == top && previous.size == n && previous.height*length > 0 {
							previous.height += length
							continue
						}
					}
					if len(decorations) >= maxAnnotationRichDecorationSpans {
						return fmt.Errorf("%w: rich text decoration span limit exceeded", ErrStreamLimitExceeded)
					}
					decorations = append(decorations, annotationRichVerticalDecoration{origin, x, top, length, n})
				}
				slices.Reverse(decorations[start:])
				for j := start; j < len(decorations); j++ {
					lastDecoration[decorations[j].origin] = j
				}
			}
			pen += advance
			i = end
		}
		right -= column.advance
	}
	content.WriteString("ET\n")
	if decorated {
		content.WriteString("Q\n")
		if err := v.decorate(ctx, content, decorations, decorationDefaults); err != nil {
			return err
		}
	}
	if !v.free {
		content.WriteString("EMC\n")
	}
	content.WriteString("Q\n")
	if content.Len() > v.maxBytes {
		return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
	}
	return ctx.Err()
}

// columns 按段落及可用高度划分混合字体列，列间距覆盖实际字形范围
// 入参: ctx 取消上下文, size 默认字号
// 返回: []annotationRichColumn 文字列, float64 总宽度, error 度量、超限或取消错误
func (v annotationRichVertical) columns(ctx context.Context, size float64) ([]annotationRichColumn, float64, error) {
	var columns []annotationRichColumn
	for p, glyphs := range v.glyphs {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		start, pen, largest := 0, 0.0, 0.0
		var bounds Rectangle
		have := false
		appendColumn := func(end int) error {
			if len(columns) >= maxAnnotationRichLines {
				return fmt.Errorf("%w: rich text column limit exceeded", ErrStreamLimitExceeded)
			}
			ex := v.state.readExtra()
			if !have {
				largest = size
				if value := v.paragraphs[p].style.size; value != nil {
					largest = *value
				}
				bounds = Rectangle{-largest * ex.hscale / 2, 0, largest * ex.hscale / 2, 0}
			}
			advance := max(bounds.XMax-bounds.XMin, largest*ex.hscale*1.2)
			if ex.leading > 0 {
				advance = max(bounds.XMax-bounds.XMin, ex.leading)
			}
			columns = append(columns, annotationRichColumn{glyphs[start:end], &v.paragraphs[p].style, bounds, advance})
			start, pen, largest, have = end, 0, 0, false
			return nil
		}
		for i, glyph := range glyphs {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			n := annotationRichSize(glyph, size)
			if n == 0 {
				continue
			}
			box, advance, _, err := annotationRichVerticalBounds(glyph, v.state, size, pen)
			if err != nil {
				return nil, 0, err
			}
			combined := box
			if have {
				combined = Rectangle{min(bounds.XMin, box.XMin), min(bounds.YMin, box.YMin), max(bounds.XMax, box.XMax), max(bounds.YMax, box.YMax)}
			}
			if v.multiline && v.comb == 0 && have && combined.YMax-combined.YMin > v.frame.YMax-v.frame.YMin {
				if err := appendColumn(i); err != nil {
					return nil, 0, err
				}
				box, advance, _, err = annotationRichVerticalBounds(glyph, v.state, size, 0)
				if err != nil {
					return nil, 0, err
				}
				combined = box
			}
			bounds, pen, largest, have = combined, pen+advance, max(largest, n), true
		}
		if err := appendColumn(len(glyphs)); err != nil {
			return nil, 0, err
		}
	}
	total := 0.0
	for _, column := range columns {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		total += column.advance
		if math.IsInf(total, 0) || math.IsNaN(total) {
			return nil, 0, fmt.Errorf("vertical rich text dimensions overflow")
		}
	}
	return columns, total, ctx.Err()
}

// decorate 绘制竖排右侧下划线和居中删除线，装饰颜色及字号取自声明元素
// 入参: ctx 取消上下文, content 外观内容, spans 装饰片段, defaults 默认填充状态
// 返回: error 范围、超限或取消错误
func (v annotationRichVertical) decorate(ctx context.Context, content *strings.Builder, spans []annotationRichVerticalDecoration, defaults string) error {
	for _, span := range spans {
		if err := ctx.Err(); err != nil {
			return err
		}
		if span.height == 0 {
			continue
		}
		content.WriteString("q\n" + defaults)
		writeAnnotationOperation(content, "cm", v.matrix[:]...)
		if c := span.origin.color; c != nil {
			writeAnnotationOperation(content, "rg", c[0], c[1], c[2])
		}
		hscale := v.state.readExtra().hscale
		thickness := span.size * hscale * .05
		for _, line := range [...]struct {
			kind   uint8
			offset float64
		}{{annotationRichUnderline, .6}, {annotationRichStrike, 0}} {
			if span.origin.kind&line.kind == 0 {
				continue
			}
			x := span.x + line.offset*span.size*hscale - thickness/2
			for _, n := range [...]float64{x, span.y, thickness, span.height, x + thickness, span.y + span.height} {
				if math.IsInf(n, 0) || math.IsNaN(n) {
					return fmt.Errorf("vertical rich text decoration dimensions overflow")
				}
			}
			writeAnnotationOperation(content, "re f", x, span.y, thickness, span.height)
		}
		content.WriteString("Q\n")
		if content.Len() > v.maxBytes {
			return fmt.Errorf("%w: rich text appearance content limit exceeded", ErrStreamLimitExceeded)
		}
	}
	return ctx.Err()
}
