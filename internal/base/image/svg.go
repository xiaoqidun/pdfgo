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

package image

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/xiaoqidun/gfxgo"
)

// svgHexDigits 提供十六进制颜色编码查表，避免fmt格式化分配
const svgHexDigits = "0123456789abcdef"

// xmlEscaper 提供共享只读XML属性转义器，避免热路径重复构造
var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")

// SVGOptions 配置SVG导出尺寸、精度、背景与局部光栅回退参数
type SVGOptions struct {
	Width       float64
	Height      float64
	Transform   gfxgo.Matrix
	Background  *gfxgo.Color
	Precision   int
	FallbackDPI float64
}

// svgMaskKey 按掩码表面ID与染色RGBA值唯一标识可复用的掩码Data URI
type svgMaskKey struct {
	id   uint64
	rgba uint32
}

// svgGlyphKey 按字体面唯一ID与字形编号唯一标识复用的SVG字形路径定义
type svgGlyphKey struct {
	fontID uint64
	gid    uint32
}

// svgCtxWriter 在PNG编码写入分块时检查上下文取消
type svgCtxWriter struct {
	ctx context.Context
	w   io.Writer
}

// svgTarget 实现gfxgo.Target与gfxgo.GlyphRunTarget将绘图指令序列化为纯矢量SVG元素与defs定义
type svgTarget struct {
	ctx         context.Context
	rootMat     gfxgo.Matrix
	width       float64
	height      float64
	precision   int
	fallbackDPI float64
	defs        bytes.Buffer
	body        bytes.Buffer
	idGen       *int
	pngEnc      *gfxgo.PNGEncoder
	imageURIs   map[uint64]string
	maskURIs    map[svgMaskKey]string
	glyphDefs   map[svgGlyphKey]string
	layerStack  []bool
	tagStack    []bool
}

// ExportSVG 将不可变gfxgo.Scene流式导出为标准SVG文档
// 入参: ctx 取消上下文, scene 场景, w 目标输出流, opts 导出选项
// 返回: error 导出或写入错误
func ExportSVG(ctx context.Context, scene *gfxgo.Scene, w io.Writer, opts SVGOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if scene == nil || w == nil || opts.Width <= 0 || opts.Height <= 0 {
		return fmt.Errorf("invalid SVG export arguments")
	}
	prec := opts.Precision
	if prec <= 0 {
		prec = 3
	}
	dpi := opts.FallbackDPI
	if dpi <= 0 {
		dpi = 150
	}
	rootMat := opts.Transform
	if rootMat.IsZero() {
		rootMat = gfxgo.Identity()
	}
	idGen := 0
	t := &svgTarget{
		ctx:         ctx,
		rootMat:     rootMat,
		width:       opts.Width,
		height:      opts.Height,
		precision:   prec,
		fallbackDPI: dpi,
		idGen:       &idGen,
		pngEnc:      gfxgo.NewPNGEncoder(),
		imageURIs:   make(map[uint64]string),
		maskURIs:    make(map[svgMaskKey]string),
		glyphDefs:   make(map[svgGlyphKey]string),
	}
	if opts.Background != nil && opts.Background.A > 0 {
		t.body.WriteString(`<rect width="`)
		t.writeNum(&t.body, opts.Width)
		t.body.WriteString(`" height="`)
		t.writeNum(&t.body, opts.Height)
		t.body.WriteString(`" fill="`)
		a := writeHexColor(&t.body, *opts.Background)
		if a < 1 {
			t.body.WriteString(`" fill-opacity="`)
			t.writeNum(&t.body, a)
		}
		t.body.WriteString(`"/>`)
	}
	if err := scene.Play(ctx, t); err != nil {
		return err
	}
	for len(t.layerStack) > 0 {
		_ = t.PopLayer()
	}
	for len(t.tagStack) > 0 {
		_ = t.PopTag()
	}
	bw := bufio.NewWriterSize(w, 64<<10)
	var header bytes.Buffer
	header.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<svg xmlns=\"http://www.w3.org/2000/svg\" xmlns:xlink=\"http://www.w3.org/1999/xlink\" width=\"")
	t.writeNum(&header, opts.Width)
	header.WriteString(`" height="`)
	t.writeNum(&header, opts.Height)
	header.WriteString(`" viewBox="0 0 `)
	t.writeNum(&header, opts.Width)
	header.WriteByte(' ')
	t.writeNum(&header, opts.Height)
	header.WriteString(`">`)
	if _, err := bw.Write(header.Bytes()); err != nil {
		return err
	}
	if t.defs.Len() > 0 {
		if _, err := bw.WriteString(`<defs>`); err != nil {
			return err
		}
		if _, err := bw.Write(t.defs.Bytes()); err != nil {
			return err
		}
		if _, err := bw.WriteString(`</defs>`); err != nil {
			return err
		}
	}
	if _, err := bw.Write(t.body.Bytes()); err != nil {
		return err
	}
	if _, err := bw.WriteString(`</svg>`); err != nil {
		return err
	}
	return bw.Flush()
}

// buildCompactMaskImage 将单色Alpha掩码编码为1-bit二色或紧凑调色板图像，避免32-bit RGBA膨胀
// 入参: ctx 取消Context, mask 掩码表面, r8/g8/b8 填充颜色, baseA 基础不透明度
// 返回: image.Image 紧凑调色板图像, error 取消错误
func buildCompactMaskImage(ctx context.Context, mask *gfxgo.Surface, r8, g8, b8 uint8, baseA float64) (image.Image, error) {
	w, h := mask.Width, mask.Height
	isAlpha8 := mask.Format == gfxgo.PixelAlpha8
	var alphaLUT [256]uint8
	for i := range 256 {
		if baseA >= 1 {
			alphaLUT[i] = uint8(i)
		} else {
			alphaLUT[i] = uint8(math.Round(float64(i) * baseA))
		}
	}
	var used [256]bool
	var idxMap [256]uint8
	var palColors color.Palette
	pal := image.NewPaletted(image.Rect(0, 0, w, h), nil)
	for y := 0; y < h; y++ {
		if y&31 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		dstRow := pal.Pix[y*pal.Stride:]
		if isAlpha8 {
			srcRow := mask.Data[y*mask.Stride:]
			for x := 0; x < w; x++ {
				a := alphaLUT[srcRow[x]]
				if !used[a] {
					used[a] = true
					idxMap[a] = uint8(len(palColors))
					if a == 0 {
						palColors = append(palColors, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
					} else {
						palColors = append(palColors, color.NRGBA{R: r8, G: g8, B: b8, A: a})
					}
				}
				dstRow[x] = idxMap[a]
			}
		} else {
			for x := 0; x < w; x++ {
				a := uint8(math.Round(clamp01(float64(mask.PixelPremulAt(x, y).A)*baseA) * 255))
				if !used[a] {
					used[a] = true
					idxMap[a] = uint8(len(palColors))
					if a == 0 {
						palColors = append(palColors, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
					} else {
						palColors = append(palColors, color.NRGBA{R: r8, G: g8, B: b8, A: a})
					}
				}
				dstRow[x] = idxMap[a]
			}
		}
	}
	if len(palColors) == 0 {
		palColors = color.Palette{color.NRGBA{}}
	}
	pal.Palette = palColors
	return pal, nil
}

// encodeSurfacePNGDataURI 使用gfxgo.PNGEncoder高速编码base64 Data URI，对1-bit表面启用紧凑编码
// 入参: ctx 取消Context, pngEnc 可复用PNG编码器, surf 像素表面
// 返回: string Data URI字符串, error 编码或取消错误
func encodeSurfacePNGDataURI(ctx context.Context, pngEnc *gfxgo.PNGEncoder, surf *gfxgo.Surface) (string, error) {
	if surf.Format == gfxgo.PixelGray1 {
		if bits, stride, inv := surf.Packed1Bit(); bits != nil {
			pal := color.Palette{color.Gray{Y: 0}, color.Gray{Y: 255}}
			if inv {
				pal = color.Palette{color.Gray{Y: 255}, color.Gray{Y: 0}}
			}
			img := image.NewPaletted(image.Rect(0, 0, surf.Width, surf.Height), pal)
			for y := 0; y < surf.Height; y++ {
				if y&31 == 0 {
					if err := ctx.Err(); err != nil {
						return "", err
					}
				}
				srcRow := bits[y*stride:]
				dstRow := img.Pix[y*img.Stride:]
				for x := 0; x < surf.Width; x++ {
					dstRow[x] = (srcRow[x>>3] >> uint(7-(x&7))) & 1
				}
			}
			return encodeImagePNGDataURI(ctx, pngEnc, img, true)
		}
	}
	return encodeImagePNGDataURI(ctx, pngEnc, surf.ToImage(), surf.Opaque)
}

// encodeImagePNGDataURI 使用gfxgo.PNGEncoder将标准图像高速流式编码为PNG base64 Data URI并响应取消
// 入参: ctx 取消Context, pngEnc 可复用PNG编码器, img 源图像, knownOpaque 是否已知全不透明
// 返回: string Data URI字符串, error 编码或取消错误
func encodeImagePNGDataURI(ctx context.Context, pngEnc *gfxgo.PNGEncoder, img image.Image, knownOpaque bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var out bytes.Buffer
	out.WriteString("data:image/png;base64,")
	enc := base64.NewEncoder(base64.StdEncoding, svgCtxWriter{ctx: ctx, w: &out})
	if err := gfxgo.EncodePNGContext(ctx, enc, img, gfxgo.PNGEncodeOptions{
		CompressionLevel: 1,
		Encoder:          pngEnc,
		KnownOpaque:      knownOpaque,
	}); err != nil {
		_ = enc.Close()
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return out.String(), nil
}

// needsRasterFallback 判断着色器是否超出原生SVG表达范围需要局部光栅回退
// 入参: paint 着色器
// 返回: bool 是否需要光栅回退
func needsRasterFallback(paint gfxgo.Paint) bool {
	switch paint.Kind {
	case gfxgo.PaintMesh, gfxgo.PaintShader, gfxgo.PaintSweep:
		return true
	case gfxgo.PaintLinear, gfxgo.PaintRadial:
		if paint.Gradient != nil && (paint.Gradient.Background != nil || paint.Gradient.ExtendStart != paint.Gradient.ExtendEnd) {
			return true
		}
	}
	return false
}

// hexColorBytes 将非预乘颜色编码为7字节#rrggbb数组，避免堆分配
// 入参: c 颜色值
// 返回: [7]byte 十六进制字节数组
func hexColorBytes(c gfxgo.Color) [7]byte {
	r, g, b := clampByte(c.R), clampByte(c.G), clampByte(c.B)
	return [7]byte{
		'#',
		svgHexDigits[r>>4], svgHexDigits[r&0x0F],
		svgHexDigits[g>>4], svgHexDigits[g&0x0F],
		svgHexDigits[b>>4], svgHexDigits[b&0x0F],
	}
}

// writeHexColor 将颜色以零分配方式写入#rrggbb并返回不透明度
// 入参: buf 输出缓冲, c 颜色值
// 返回: float64 不透明度[0,1]
func writeHexColor(buf *bytes.Buffer, c gfxgo.Color) float64 {
	hex := hexColorBytes(c)
	buf.Write(hex[:])
	return clamp01(float64(c.A))
}

// formatHexColor 将非预乘颜色格式化为#rrggbb字符串
// 入参: c 颜色值
// 返回: string 十六进制颜色字符串
func formatHexColor(c gfxgo.Color) string {
	hex := hexColorBytes(c)
	return string(hex[:])
}

// clampByte 将[0,1]浮点分量转换为8位无符号字节
// 入参: v 浮点分量
// 返回: uint8 8位分量
func clampByte(v float32) uint8 {
	return uint8(math.Round(clamp01(float64(v)) * 255))
}

// clamp01 将浮点数限制到[0,1]区间
// 入参: v 浮点数
// 返回: float64 钳制后的值
func clamp01(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

// isUniformMatrix 判断仿射矩阵是否为等比相似变换
// 入参: m 变换矩阵
// 返回: bool 是否等比
func isUniformMatrix(m gfxgo.Matrix) bool {
	if !m.IsAffine() {
		return false
	}
	p := m.AffineParams()
	len1 := math.Hypot(p[0], p[1])
	len2 := math.Hypot(p[2], p[3])
	dot := p[0]*p[2] + p[1]*p[3]
	if len1 == 0 || len2 == 0 {
		return false
	}
	return math.Abs(len1-len2) <= 1e-4*math.Max(len1, len2) && math.Abs(dot) <= 1e-4*len1*len2
}

// svgSpreadMode 映射渐变延展模式到SVG属性值
// 入参: m 延展模式
// 返回: string SVG属性名
func svgSpreadMode(m gfxgo.SpreadMode) string {
	switch m {
	case gfxgo.SpreadReflect:
		return "reflect"
	case gfxgo.SpreadRepeat:
		return "repeat"
	default:
		return ""
	}
}

// svgBlendMode 映射GFXGo混合模式到CSS mix-blend-mode名称
// 入参: m 混合模式
// 返回: string CSS名称，Normal返回空
func svgBlendMode(m gfxgo.BlendMode) string {
	switch m {
	case gfxgo.BlendMultiply:
		return "multiply"
	case gfxgo.BlendScreen:
		return "screen"
	case gfxgo.BlendOverlay:
		return "overlay"
	case gfxgo.BlendDarken:
		return "darken"
	case gfxgo.BlendLighten:
		return "lighten"
	case gfxgo.BlendColorDodge:
		return "color-dodge"
	case gfxgo.BlendColorBurn:
		return "color-burn"
	case gfxgo.BlendHardLight:
		return "hard-light"
	case gfxgo.BlendSoftLight:
		return "soft-light"
	case gfxgo.BlendDifference:
		return "difference"
	case gfxgo.BlendExclusion:
		return "exclusion"
	case gfxgo.BlendHue:
		return "hue"
	case gfxgo.BlendSaturation:
		return "saturation"
	case gfxgo.BlendColor:
		return "color"
	case gfxgo.BlendLuminosity:
		return "luminosity"
	default:
		return ""
	}
}

// Fill 导出矢量路径填充
// 入参: path 路径, rule 填充规则, matrix 局部变换, paint 着色器
// 返回: error 导出错误
func (t *svgTarget) Fill(path gfxgo.Path, rule gfxgo.FillRule, matrix gfxgo.Matrix, paint gfxgo.Paint) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if path.Empty() {
		return nil
	}
	totalMat := t.rootMat.Mul(matrix)
	devPath := path.Transform(totalMat)
	if devPath.Empty() {
		return nil
	}
	if needsRasterFallback(paint) {
		return t.rasterizeFillFallback(devPath, rule, totalMat, paint)
	}
	fillVal, fillOp, ok, err := t.encodePaint(paint, totalMat)
	if err != nil {
		return err
	}
	if !ok {
		return t.rasterizeFillFallback(devPath, rule, totalMat, paint)
	}
	t.body.WriteString(`<path d="`)
	t.body.WriteString(devPath.ToSVG(t.precision))
	t.body.WriteString(`" fill="`)
	t.body.WriteString(fillVal)
	t.body.WriteByte('"')
	if fillOp < 1 {
		t.body.WriteString(` fill-opacity="`)
		t.writeNum(&t.body, fillOp)
		t.body.WriteByte('"')
	}
	if rule == gfxgo.FillEvenOdd {
		t.body.WriteString(` fill-rule="evenodd"`)
	}
	t.body.WriteString(`/>`)
	return nil
}

// Stroke 导出矢量路径描边
// 入参: path 路径, style 描边样式, matrix 局部变换, paint 着色器
// 返回: error 导出错误
func (t *svgTarget) Stroke(path gfxgo.Path, style gfxgo.StrokeStyle, matrix gfxgo.Matrix, paint gfxgo.Paint) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if path.Empty() {
		return nil
	}
	totalMat := t.rootMat.Mul(matrix)
	if !isUniformMatrix(totalMat) || style.Align != gfxgo.AlignCenter || (!style.PenMatrix.IsZero() && !style.PenMatrix.IsIdentity()) {
		expanded, err := gfxgo.StrokePath(path, style)
		if err != nil {
			return nil
		}
		return t.Fill(expanded, gfxgo.FillNonZero, matrix, paint)
	}
	devPath := path.Transform(totalMat)
	if devPath.Empty() {
		return nil
	}
	scale := totalMat.MaxScale()
	strokeW := style.Width * scale
	if style.Hairline || strokeW <= 0 {
		strokeW = 1
	}
	var strokeVal string
	var strokeOp float64
	ok := !needsRasterFallback(paint)
	if ok {
		var err error
		strokeVal, strokeOp, ok, err = t.encodePaint(paint, totalMat)
		if err != nil {
			return err
		}
	}
	if !ok {
		expanded, err := gfxgo.StrokePath(path, style)
		if err != nil {
			return nil
		}
		return t.rasterizeFillFallback(expanded.Transform(totalMat), gfxgo.FillNonZero, totalMat, paint)
	}
	t.body.WriteString(`<path d="`)
	t.body.WriteString(devPath.ToSVG(t.precision))
	t.body.WriteString(`" fill="none" stroke="`)
	t.body.WriteString(strokeVal)
	t.body.WriteString(`" stroke-width="`)
	t.writeNum(&t.body, strokeW)
	t.body.WriteByte('"')
	if strokeOp < 1 {
		t.body.WriteString(` stroke-opacity="`)
		t.writeNum(&t.body, strokeOp)
		t.body.WriteByte('"')
	}
	switch style.Cap {
	case gfxgo.CapRound:
		t.body.WriteString(` stroke-linecap="round"`)
	case gfxgo.CapSquare:
		t.body.WriteString(` stroke-linecap="square"`)
	}
	switch style.Join {
	case gfxgo.JoinRound:
		t.body.WriteString(` stroke-linejoin="round"`)
	case gfxgo.JoinBevel:
		t.body.WriteString(` stroke-linejoin="bevel"`)
	}
	if style.MiterLimit != nil && *style.MiterLimit > 0 && *style.MiterLimit != 4 {
		t.body.WriteString(` stroke-miterlimit="`)
		t.writeNum(&t.body, *style.MiterLimit)
		t.body.WriteByte('"')
	}
	if len(style.Dashes) > 0 {
		t.body.WriteString(` stroke-dasharray="`)
		for i, d := range style.Dashes {
			if i > 0 {
				t.body.WriteByte(' ')
			}
			t.writeNum(&t.body, d*scale)
		}
		t.body.WriteByte('"')
		if style.DashOffset != 0 {
			t.body.WriteString(` stroke-dashoffset="`)
			t.writeNum(&t.body, style.DashOffset*scale)
			t.body.WriteByte('"')
		}
	}
	t.body.WriteString(`/>`)
	return nil
}

// DrawGlyphRun 按字形编号复用defs纯矢量路径定义，以use元素紧凑输出定位字形序列
// 入参: run 定位字形序列, matrix 局部变换, paint 填充着色器
// 返回: error 导出错误
func (t *svgTarget) DrawGlyphRun(run gfxgo.GlyphRun, matrix gfxgo.Matrix, paint gfxgo.Paint) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if len(run.Glyphs) == 0 || run.Outline == nil {
		return nil
	}
	fm := run.FontMatrix
	if fm.IsZero() {
		fm = gfxgo.Identity()
	}
	fp := fm.AffineParams()
	pureScale := fm.IsAffine() && fp[1] == 0 && fp[2] == 0 && fp[4] == 0 && fp[5] == 0 && fp[0] != 0 && fp[3] != 0
	totalMat := t.rootMat.Mul(matrix)
	if run.FontID == 0 || !pureScale || needsRasterFallback(paint) {
		var pb gfxgo.PathBuilder
		for _, g := range run.Glyphs {
			p, ok := run.Outline(g.GID)
			if !ok || p.Empty() {
				continue
			}
			pb.AddPath(p, gfxgo.Translate(g.X, g.Y).Mul(fm))
		}
		return t.Fill(pb.Build(), run.Rule, matrix, paint)
	}
	fillVal, fillOp, ok, err := t.encodePaint(paint, totalMat)
	if err != nil {
		return err
	}
	if !ok {
		var pb gfxgo.PathBuilder
		for _, g := range run.Glyphs {
			p, ok := run.Outline(g.GID)
			if !ok || p.Empty() {
				continue
			}
			pb.AddPath(p, gfxgo.Translate(g.X, g.Y).Mul(fm))
		}
		return t.rasterizeFillFallback(pb.Build().Transform(totalMat), run.Rule, totalMat, paint)
	}
	sx, sy := fp[0], fp[3]
	invSX := 1000.0 / sx
	invSY := 1000.0 / sy
	groupMat := totalMat.Mul(gfxgo.Scale(sx*0.001, sy*0.001))
	opened := false
	for i, g := range run.Glyphs {
		if i&255 == 0 {
			if err := t.ctx.Err(); err != nil {
				return err
			}
		}
		key := svgGlyphKey{fontID: run.FontID, gid: g.GID}
		gidStr, exists := t.glyphDefs[key]
		if !exists {
			outline, has := run.Outline(g.GID)
			if has && !outline.Empty() {
				scaled := outline.Transform(gfxgo.Scale(1000, 1000))
				if !scaled.Empty() {
					gidStr = t.allocID("g")
					t.defs.WriteString(`<path id="`)
					t.defs.WriteString(gidStr)
					t.defs.WriteString(`" d="`)
					t.defs.WriteString(scaled.ToSVG(t.precision))
					t.defs.WriteString(`"/>`)
				}
			}
			t.glyphDefs[key] = gidStr
		}
		if gidStr == "" {
			continue
		}
		if !opened {
			t.body.WriteString(`<g fill="`)
			t.body.WriteString(fillVal)
			t.body.WriteByte('"')
			if fillOp < 1 {
				t.body.WriteString(` fill-opacity="`)
				t.writeNum(&t.body, fillOp)
				t.body.WriteByte('"')
			}
			if run.Rule == gfxgo.FillEvenOdd {
				t.body.WriteString(` fill-rule="evenodd"`)
			}
			if !groupMat.IsIdentity() {
				t.body.WriteString(` transform="`)
				t.writeMatrixAttr(&t.body, groupMat)
				t.body.WriteByte('"')
			}
			t.body.WriteByte('>')
			opened = true
		}
		t.body.WriteString(`<use href="#`)
		t.body.WriteString(gidStr)
		t.body.WriteByte('"')
		ux := g.X * invSX
		uy := g.Y * invSY
		if math.Abs(ux) >= 1e-9 {
			t.body.WriteString(` x="`)
			t.writeNum(&t.body, ux)
			t.body.WriteByte('"')
		}
		if math.Abs(uy) >= 1e-9 {
			t.body.WriteString(` y="`)
			t.writeNum(&t.body, uy)
			t.body.WriteByte('"')
		}
		t.body.WriteString(`/>`)
	}
	if opened {
		t.body.WriteString(`</g>`)
	}
	return nil
}

// DrawImage 导出内联PNG位图图像，同ID表面共享编码缓存
// 入参: surface 像素表面, dst 局部目标矩形, matrix 局部变换, filter 采样模式, opacity 不透明度
// 返回: error 导出错误
func (t *svgTarget) DrawImage(surface *gfxgo.Surface, dst gfxgo.Rect, matrix gfxgo.Matrix, filter gfxgo.FilterMode, opacity float32) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if surface == nil || surface.Width <= 0 || surface.Height <= 0 || dst.Empty() || opacity <= 0 {
		return nil
	}
	uri, err := t.surfaceDataURI(surface)
	if err != nil {
		return err
	}
	t.emitImageElement(uri, dst, matrix, filter, opacity)
	return nil
}

// DrawMask 导出Alpha掩码染色图像
// 入参: mask 掩码表面, dst 局部目标矩形, matrix 局部变换, filter 重采样模式, paint 填充着色器
// 返回: error 导出错误
func (t *svgTarget) DrawMask(mask *gfxgo.Surface, dst gfxgo.Rect, matrix gfxgo.Matrix, filter gfxgo.FilterMode, paint gfxgo.Paint) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if mask == nil || mask.Width <= 0 || mask.Height <= 0 || dst.Empty() {
		return nil
	}
	if paint.Kind == gfxgo.PaintSolid {
		r8 := clampByte(paint.Color.R)
		g8 := clampByte(paint.Color.G)
		b8 := clampByte(paint.Color.B)
		a8 := clampByte(paint.Color.A)
		key := svgMaskKey{id: mask.ID, rgba: uint32(r8)<<24 | uint32(g8)<<16 | uint32(b8)<<8 | uint32(a8)}
		uri := ""
		if mask.ID != 0 {
			uri = t.maskURIs[key]
		}
		if uri == "" {
			maskImg, err := buildCompactMaskImage(t.ctx, mask, r8, g8, b8, clamp01(float64(paint.Color.A)))
			if err != nil {
				return err
			}
			uri, err = encodeImagePNGDataURI(t.ctx, t.pngEnc, maskImg, false)
			if err != nil {
				return err
			}
			if mask.ID != 0 {
				t.maskURIs[key] = uri
			}
		}
		t.emitImageElement(uri, dst, matrix, filter, 1)
		return nil
	}
	var pb gfxgo.PathBuilder
	pb.AddRect(dst)
	rec := gfxgo.NewRecorder()
	rec.SetMatrix(t.rootMat.Mul(matrix))
	rec.DrawMask(mask, dst, filter, paint)
	return t.rasterizeSceneFallback(rec.Finish(), pb.Build().Transform(t.rootMat.Mul(matrix)).Bounds())
}

// DrawScene 递归回放子场景
// 入参: sub 子场景, matrix 局部变换, opacity 不透明度
// 返回: error 导出错误
func (t *svgTarget) DrawScene(sub *gfxgo.Scene, matrix gfxgo.Matrix, opacity float32) error {
	if sub == nil || sub.Empty() || opacity <= 0 {
		return nil
	}
	prev := t.rootMat
	t.rootMat = t.rootMat.Mul(matrix)
	opened := opacity < 1
	if opened {
		t.body.WriteString(`<g opacity="`)
		t.writeNum(&t.body, float64(opacity))
		t.body.WriteString(`">`)
	}
	err := sub.Play(t.ctx, t)
	if opened {
		t.body.WriteString(`</g>`)
	}
	t.rootMat = prev
	return err
}

// PushLayer 开启SVG合成图层（裁剪、软蒙版、透明度与混合模式）
// 入参: spec 图层规格, matrix 图层变换矩阵
// 返回: error 导出错误
func (t *svgTarget) PushLayer(spec gfxgo.LayerSpec, matrix gfxgo.Matrix) error {
	if err := t.ctx.Err(); err != nil {
		return err
	}
	totalMat := t.rootMat.Mul(matrix)
	var attrs bytes.Buffer
	if !spec.Clip.Empty() {
		clipPath := spec.Clip.Transform(totalMat)
		if !clipPath.Empty() {
			cid := t.allocID("c")
			t.defs.WriteString(`<clipPath id="`)
			t.defs.WriteString(cid)
			t.defs.WriteString(`"><path d="`)
			t.defs.WriteString(clipPath.ToSVG(t.precision))
			t.defs.WriteByte('"')
			if spec.ClipRule == gfxgo.FillEvenOdd {
				t.defs.WriteString(` clip-rule="evenodd"`)
			}
			t.defs.WriteString(`/></clipPath>`)
			attrs.WriteString(` clip-path="url(#`)
			attrs.WriteString(cid)
			attrs.WriteString(`)"`)
		}
	}
	if spec.Mask != nil {
		mid, err := t.defineSoftMask(spec.Mask, totalMat)
		if err != nil {
			return err
		}
		if mid != "" {
			attrs.WriteString(` mask="url(#`)
			attrs.WriteString(mid)
			attrs.WriteString(`)"`)
		}
	}
	if spec.Opacity != nil && *spec.Opacity < 1 {
		attrs.WriteString(` opacity="`)
		t.writeNum(&attrs, clamp01(float64(*spec.Opacity)))
		attrs.WriteByte('"')
	}
	bm := svgBlendMode(spec.Blend)
	if bm != "" || spec.Isolated {
		attrs.WriteString(` style="`)
		if bm != "" {
			attrs.WriteString("mix-blend-mode:")
			attrs.WriteString(bm)
		}
		if spec.Isolated {
			if bm != "" {
				attrs.WriteByte(';')
			}
			attrs.WriteString("isolation:isolate")
		}
		attrs.WriteByte('"')
	}
	if attrs.Len() == 0 {
		t.layerStack = append(t.layerStack, false)
		return nil
	}
	t.body.WriteString(`<g`)
	t.body.Write(attrs.Bytes())
	t.body.WriteByte('>')
	t.layerStack = append(t.layerStack, true)
	return nil
}

// PopLayer 关闭最近开启的SVG图层
// 返回: error 导出错误
func (t *svgTarget) PopLayer() error {
	if len(t.layerStack) == 0 {
		return nil
	}
	opened := t.layerStack[len(t.layerStack)-1]
	t.layerStack = t.layerStack[:len(t.layerStack)-1]
	if opened {
		t.body.WriteString(`</g>`)
	}
	return nil
}

// PushTag 开启语义分组标签
// 入参: tag 标签信息
// 返回: error 导出错误
func (t *svgTarget) PushTag(tag gfxgo.Tag) error {
	if tag.Name == "" && tag.ID == "" {
		t.tagStack = append(t.tagStack, false)
		return nil
	}
	t.body.WriteString(`<g`)
	if tag.ID != "" {
		t.body.WriteString(` id="`)
		t.body.WriteString(xmlEscaper.Replace(tag.ID))
		t.body.WriteByte('"')
	}
	if tag.Name != "" {
		t.body.WriteString(` data-tag="`)
		t.body.WriteString(xmlEscaper.Replace(tag.Name))
		t.body.WriteByte('"')
	}
	t.body.WriteByte('>')
	t.tagStack = append(t.tagStack, true)
	return nil
}

// PopTag 关闭语义分组标签
// 返回: error 导出错误
func (t *svgTarget) PopTag() error {
	if len(t.tagStack) == 0 {
		return nil
	}
	opened := t.tagStack[len(t.tagStack)-1]
	t.tagStack = t.tagStack[:len(t.tagStack)-1]
	if opened {
		t.body.WriteString(`</g>`)
	}
	return nil
}

// emitImageElement 向SVG主体输出带变换、透明度与采样提示的内联image元素
// 入参: uri 图像Data URI, dst 局部目标矩形, matrix 局部变换, filter 采样模式, opacity 不透明度
func (t *svgTarget) emitImageElement(uri string, dst gfxgo.Rect, matrix gfxgo.Matrix, filter gfxgo.FilterMode, opacity float32) {
	totalMat := t.rootMat.Mul(matrix)
	t.body.WriteString(`<image x="`)
	t.writeNum(&t.body, dst.Min.X)
	t.body.WriteString(`" y="`)
	t.writeNum(&t.body, dst.Min.Y)
	t.body.WriteString(`" width="`)
	t.writeNum(&t.body, dst.Width())
	t.body.WriteString(`" height="`)
	t.writeNum(&t.body, dst.Height())
	t.body.WriteString(`" preserveAspectRatio="none"`)
	if !totalMat.IsIdentity() {
		t.body.WriteString(` transform="`)
		t.writeMatrixAttr(&t.body, totalMat)
		t.body.WriteByte('"')
	}
	if opacity < 1 {
		t.body.WriteString(` opacity="`)
		t.writeNum(&t.body, float64(opacity))
		t.body.WriteByte('"')
	}
	if filter == gfxgo.FilterNearest {
		t.body.WriteString(` image-rendering="pixelated"`)
	}
	t.body.WriteString(` href="`)
	t.body.WriteString(uri)
	t.body.WriteString(`"/>`)
}

// allocID 分配全局唯一的SVG元素ID
// 入参: prefix 名称前缀
// 返回: string 唯一ID
func (t *svgTarget) allocID(prefix string) string {
	*t.idGen++
	return prefix + strconv.Itoa(*t.idGen)
}

// surfaceDataURI 编码并按表面ID缓存PNG Data URI
// 入参: surf 像素表面
// 返回: string Data URI字符串, error 编码错误
func (t *svgTarget) surfaceDataURI(surf *gfxgo.Surface) (string, error) {
	if surf.ID != 0 {
		if uri, ok := t.imageURIs[surf.ID]; ok {
			return uri, nil
		}
	}
	uri, err := encodeSurfacePNGDataURI(t.ctx, t.pngEnc, surf)
	if err != nil {
		return "", err
	}
	if surf.ID != 0 {
		t.imageURIs[surf.ID] = uri
	}
	return uri, nil
}

// defineSoftMask 在defs中生成软蒙版定义
// 入参: sm 软蒙版配置, layerMat 当前图层矩阵
// 返回: string 蒙版ID, error 导出错误
func (t *svgTarget) defineSoftMask(sm *gfxgo.SoftMask, layerMat gfxgo.Matrix) (string, error) {
	if sm.Scene == nil && sm.Surface == nil {
		return "", nil
	}
	mid := t.allocID("m")
	t.defs.WriteString(`<mask id="`)
	t.defs.WriteString(mid)
	t.defs.WriteString(`" maskUnits="userSpaceOnUse"`)
	if sm.Mode == gfxgo.MaskAlpha {
		t.defs.WriteString(` style="mask-type:alpha"`)
	}
	t.defs.WriteByte('>')
	maskMat := layerMat
	if !sm.Matrix.IsZero() {
		maskMat = layerMat.Mul(sm.Matrix)
	}
	if sm.Scene != nil && sm.Transfer == nil {
		sub := &svgTarget{
			ctx:         t.ctx,
			rootMat:     maskMat,
			width:       t.width,
			height:      t.height,
			precision:   t.precision,
			fallbackDPI: t.fallbackDPI,
			idGen:       t.idGen,
			pngEnc:      t.pngEnc,
			imageURIs:   t.imageURIs,
			maskURIs:    t.maskURIs,
			glyphDefs:   t.glyphDefs,
		}
		if sm.Backdrop.A > 0 {
			sub.body.WriteString(`<rect width="`)
			sub.writeNum(&sub.body, t.width)
			sub.body.WriteString(`" height="`)
			sub.writeNum(&sub.body, t.height)
			sub.body.WriteString(`" fill="`)
			a := writeHexColor(&sub.body, sm.Backdrop)
			if a < 1 {
				sub.body.WriteString(`" fill-opacity="`)
				sub.writeNum(&sub.body, a)
			}
			sub.body.WriteString(`"/>`)
		}
		if err := sm.Scene.Play(t.ctx, sub); err != nil {
			return "", err
		}
		for len(sub.layerStack) > 0 {
			_ = sub.PopLayer()
		}
		for len(sub.tagStack) > 0 {
			_ = sub.PopTag()
		}
		t.defs.Write(sub.defs.Bytes())
		t.defs.Write(sub.body.Bytes())
	} else {
		rec := gfxgo.NewRecorder()
		var pb gfxgo.PathBuilder
		if inv, ok := layerMat.Invert(); ok {
			pb.AddRect(gfxgo.RectXYWH(0, 0, t.width, t.height).Transform(inv))
		} else {
			pb.AddRect(gfxgo.RectXYWH(0, 0, t.width, t.height))
		}
		rec.PushLayer(gfxgo.LayerSpec{Mask: sm})
		rec.Fill(pb.Build(), gfxgo.FillNonZero, gfxgo.Solid(gfxgo.White))
		rec.PopLayer()
		const maxDim = 4096
		scale := 1.0
		if t.width > maxDim || t.height > maxDim {
			scale = math.Min(float64(maxDim)/t.width, float64(maxDim)/t.height)
		}
		pxW := max(1, int(math.Ceil(t.width*scale)))
		pxH := max(1, int(math.Ceil(t.height*scale)))
		renderMat := layerMat
		if scale != 1.0 {
			renderMat = gfxgo.Scale(scale, scale).Mul(layerMat)
		}
		img, err := gfxgo.RenderImage(t.ctx, rec.Finish(), pxW, pxH, gfxgo.RenderOptions{Transform: renderMat})
		if err != nil {
			return "", err
		}
		if img != nil {
			uri, uerr := encodeImagePNGDataURI(t.ctx, t.pngEnc, img, false)
			if uerr != nil {
				return "", uerr
			}
			t.defs.WriteString(`<image width="`)
			t.writeNum(&t.defs, t.width)
			t.defs.WriteString(`" height="`)
			t.writeNum(&t.defs, t.height)
			t.defs.WriteString(`" href="`)
			t.defs.WriteString(uri)
			t.defs.WriteString(`"/>`)
		}
	}
	t.defs.WriteString(`</mask>`)
	return mid, nil
}

// encodePaint 将着色器编码为SVG颜色或defs引用
// 入参: paint 着色器, totalMat 设备变换矩阵
// 返回: string SVG属性取值, float64 附加不透明度, bool 是否可原生矢量编码, error 导出或取消错误
func (t *svgTarget) encodePaint(paint gfxgo.Paint, totalMat gfxgo.Matrix) (string, float64, bool, error) {
	switch paint.Kind {
	case gfxgo.PaintSolid:
		return formatHexColor(paint.Color), clamp01(float64(paint.Color.A)), true, nil
	case gfxgo.PaintLinear:
		if paint.Gradient == nil {
			return "none", 0, true, nil
		}
		return "url(#" + t.defineLinearGradient(paint.Gradient, totalMat) + ")", 1, true, nil
	case gfxgo.PaintRadial:
		if paint.Gradient == nil {
			return "none", 0, true, nil
		}
		return "url(#" + t.defineRadialGradient(paint.Gradient, totalMat) + ")", 1, true, nil
	case gfxgo.PaintPattern:
		if paint.Pattern == nil || paint.Pattern.XStep <= 0 || paint.Pattern.YStep <= 0 {
			return "", 0, false, nil
		}
		id, ok, err := t.definePattern(paint.Pattern, totalMat)
		if err != nil || !ok {
			return "", 0, false, err
		}
		return "url(#" + id + ")", 1, true, nil
	default:
		return "", 0, false, nil
	}
}

// defineLinearGradient 在defs中写入SVG线性渐变定义
// 入参: g 渐变配置, totalMat 设备变换矩阵
// 返回: string 渐变ID
func (t *svgTarget) defineLinearGradient(g *gfxgo.GradientSpec, totalMat gfxgo.Matrix) string {
	id := t.allocID("lg")
	mat := totalMat
	if !g.Matrix.IsZero() {
		mat = totalMat.Mul(g.Matrix)
	}
	t.defs.WriteString(`<linearGradient id="`)
	t.defs.WriteString(id)
	t.defs.WriteString(`" gradientUnits="userSpaceOnUse" x1="`)
	t.writeNum(&t.defs, g.Start.X)
	t.defs.WriteString(`" y1="`)
	t.writeNum(&t.defs, g.Start.Y)
	t.defs.WriteString(`" x2="`)
	t.writeNum(&t.defs, g.End.X)
	t.defs.WriteString(`" y2="`)
	t.writeNum(&t.defs, g.End.Y)
	t.defs.WriteByte('"')
	if !mat.IsIdentity() {
		t.defs.WriteString(` gradientTransform="`)
		t.writeMatrixAttr(&t.defs, mat)
		t.defs.WriteByte('"')
	}
	if sm := svgSpreadMode(g.Spread); sm != "" {
		t.defs.WriteString(` spreadMethod="`)
		t.defs.WriteString(sm)
		t.defs.WriteByte('"')
	}
	t.defs.WriteByte('>')
	t.writeGradientStops(g)
	t.defs.WriteString(`</linearGradient>`)
	return id
}

// defineRadialGradient 在defs中写入SVG双圆径向渐变定义
// 入参: g 渐变配置, totalMat 设备变换矩阵
// 返回: string 渐变ID
func (t *svgTarget) defineRadialGradient(g *gfxgo.GradientSpec, totalMat gfxgo.Matrix) string {
	id := t.allocID("rg")
	mat := totalMat
	if !g.Matrix.IsZero() {
		mat = totalMat.Mul(g.Matrix)
	}
	t.defs.WriteString(`<radialGradient id="`)
	t.defs.WriteString(id)
	t.defs.WriteString(`" gradientUnits="userSpaceOnUse" fx="`)
	t.writeNum(&t.defs, g.Start.X)
	t.defs.WriteString(`" fy="`)
	t.writeNum(&t.defs, g.Start.Y)
	t.defs.WriteString(`" fr="`)
	t.writeNum(&t.defs, g.R0)
	t.defs.WriteString(`" cx="`)
	t.writeNum(&t.defs, g.End.X)
	t.defs.WriteString(`" cy="`)
	t.writeNum(&t.defs, g.End.Y)
	t.defs.WriteString(`" r="`)
	t.writeNum(&t.defs, g.R1)
	t.defs.WriteByte('"')
	if !mat.IsIdentity() {
		t.defs.WriteString(` gradientTransform="`)
		t.writeMatrixAttr(&t.defs, mat)
		t.defs.WriteByte('"')
	}
	if sm := svgSpreadMode(g.Spread); sm != "" {
		t.defs.WriteString(` spreadMethod="`)
		t.defs.WriteString(sm)
		t.defs.WriteByte('"')
	}
	t.defs.WriteByte('>')
	t.writeGradientStops(g)
	t.defs.WriteString(`</radialGradient>`)
	return id
}

// writeGradientStops 写入渐变色标，函数采样渐变按均匀采样点展开
// 入参: g 渐变配置
func (t *svgTarget) writeGradientStops(g *gfxgo.GradientSpec) {
	stops := g.Stops
	if len(stops) == 0 && g.Sample != nil {
		const samples = 32
		stops = make([]gfxgo.ColorStop, samples+1)
		for i := 0; i <= samples; i++ {
			pos := float64(i) / samples
			stops[i] = gfxgo.ColorStop{Offset: pos, Color: g.Sample(pos)}
		}
	}
	for _, st := range stops {
		t.defs.WriteString(`<stop offset="`)
		t.writeNum(&t.defs, clamp01(st.Offset)*100)
		t.defs.WriteString(`%" stop-color="`)
		a := writeHexColor(&t.defs, st.Color)
		t.defs.WriteByte('"')
		if a < 1 {
			t.defs.WriteString(` stop-opacity="`)
			t.writeNum(&t.defs, a)
			t.defs.WriteByte('"')
		}
		t.defs.WriteString(`/>`)
	}
}

// definePattern 在defs中生成SVG平铺图案定义
// 入参: pat 图案配置, totalMat 设备变换矩阵
// 返回: string 图案ID, bool 是否成功编码, error 导出或取消错误
func (t *svgTarget) definePattern(pat *gfxgo.PatternSpec, totalMat gfxgo.Matrix) (string, bool, error) {
	if pat.Scene == nil && pat.Surface == nil {
		return "", false, nil
	}
	if pat.Bounds.Width() > pat.XStep+1e-3 || pat.Bounds.Height() > pat.YStep+1e-3 {
		return "", false, nil
	}
	id := t.allocID("p")
	mat := totalMat
	if !pat.Matrix.IsZero() {
		mat = totalMat.Mul(pat.Matrix)
	}
	sub := &svgTarget{
		ctx:         t.ctx,
		rootMat:     gfxgo.Translate(-pat.Bounds.Min.X, -pat.Bounds.Min.Y),
		width:       pat.XStep,
		height:      pat.YStep,
		precision:   t.precision,
		fallbackDPI: t.fallbackDPI,
		idGen:       t.idGen,
		pngEnc:      t.pngEnc,
		imageURIs:   t.imageURIs,
		maskURIs:    t.maskURIs,
		glyphDefs:   t.glyphDefs,
	}
	if pat.Scene != nil {
		if err := pat.Scene.Play(t.ctx, sub); err != nil {
			return "", false, err
		}
	} else {
		if err := sub.DrawImage(pat.Surface, pat.Bounds, gfxgo.Identity(), pat.Filter, 1); err != nil {
			return "", false, err
		}
	}
	for len(sub.layerStack) > 0 {
		_ = sub.PopLayer()
	}
	for len(sub.tagStack) > 0 {
		_ = sub.PopTag()
	}
	if sub.defs.Len() > 0 {
		t.defs.Write(sub.defs.Bytes())
	}
	t.defs.WriteString(`<pattern id="`)
	t.defs.WriteString(id)
	t.defs.WriteString(`" patternUnits="userSpaceOnUse" x="`)
	t.writeNum(&t.defs, pat.Bounds.Min.X)
	t.defs.WriteString(`" y="`)
	t.writeNum(&t.defs, pat.Bounds.Min.Y)
	t.defs.WriteString(`" width="`)
	t.writeNum(&t.defs, pat.XStep)
	t.defs.WriteString(`" height="`)
	t.writeNum(&t.defs, pat.YStep)
	t.defs.WriteByte('"')
	if !mat.IsIdentity() {
		t.defs.WriteString(` patternTransform="`)
		t.writeMatrixAttr(&t.defs, mat)
		t.defs.WriteByte('"')
	}
	t.defs.WriteByte('>')
	t.defs.Write(sub.body.Bytes())
	t.defs.WriteString(`</pattern>`)
	return id, true, nil
}

// rasterizeFillFallback 将SVG不支持的复杂着色器局部光栅化为裁切位图嵌入SVG
// 入参: devPath 设备空间路径, rule 填充规则, totalMat 设备变换矩阵, paint 复杂着色器
// 返回: error 导出错误
func (t *svgTarget) rasterizeFillFallback(devPath gfxgo.Path, rule gfxgo.FillRule, totalMat gfxgo.Matrix, paint gfxgo.Paint) error {
	bounds := devPath.Bounds().Intersect(gfxgo.RectXYWH(0, 0, t.width, t.height))
	if bounds.Empty() {
		return nil
	}
	inv, ok := totalMat.Invert()
	if !ok {
		return nil
	}
	rec := gfxgo.NewRecorder()
	rec.SetMatrix(totalMat)
	rec.Fill(devPath.Transform(inv), rule, paint)
	return t.rasterizeSceneFallback(rec.Finish(), bounds)
}

// rasterizeSceneFallback 在指定设备包围盒内光栅化子场景并以内联PNG嵌入SVG
// 入参: scene 子场景, bounds 设备坐标区域
// 返回: error 导出错误
func (t *svgTarget) rasterizeSceneFallback(scene *gfxgo.Scene, bounds gfxgo.Rect) error {
	if bounds.Empty() {
		return nil
	}
	scale := max(1.0, t.fallbackDPI/72.0)
	pxW := int(math.Ceil(bounds.Width() * scale))
	pxH := int(math.Ceil(bounds.Height() * scale))
	if pxW <= 0 || pxH <= 0 {
		return nil
	}
	const maxDim = 4096
	if pxW > maxDim || pxH > maxDim {
		shrink := math.Min(float64(maxDim)/float64(pxW), float64(maxDim)/float64(pxH))
		scale *= shrink
		pxW = max(1, int(math.Ceil(bounds.Width()*scale)))
		pxH = max(1, int(math.Ceil(bounds.Height()*scale)))
	}
	xf := gfxgo.Scale(scale, scale).Mul(gfxgo.Translate(-bounds.Min.X, -bounds.Min.Y))
	img, err := gfxgo.RenderImage(t.ctx, scene, pxW, pxH, gfxgo.RenderOptions{Transform: xf})
	if err != nil {
		return err
	}
	uri, err := encodeImagePNGDataURI(t.ctx, t.pngEnc, img, false)
	if err != nil {
		return err
	}
	t.body.WriteString(`<image x="`)
	t.writeNum(&t.body, bounds.Min.X)
	t.body.WriteString(`" y="`)
	t.writeNum(&t.body, bounds.Min.Y)
	t.body.WriteString(`" width="`)
	t.writeNum(&t.body, bounds.Width())
	t.body.WriteString(`" height="`)
	t.writeNum(&t.body, bounds.Height())
	t.body.WriteString(`" preserveAspectRatio="none" href="`)
	t.body.WriteString(uri)
	t.body.WriteString(`"/>`)
	return nil
}

// writeNum 以零分配栈缓冲写出精简小数格式的浮点数
// 入参: buf 输出缓冲, v 浮点数
func (t *svgTarget) writeNum(buf *bytes.Buffer, v float64) {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) < 1e-9 {
		buf.WriteByte('0')
		return
	}
	var tmp [32]byte
	b := strconv.AppendFloat(tmp[:0], v, 'f', t.precision, 64)
	if bytes.IndexByte(b, '.') >= 0 {
		for len(b) > 0 && b[len(b)-1] == '0' {
			b = b[:len(b)-1]
		}
		if len(b) > 0 && b[len(b)-1] == '.' {
			b = b[:len(b)-1]
		}
	}
	if len(b) == 0 || (len(b) == 2 && b[0] == '-' && b[1] == '0') {
		buf.WriteByte('0')
		return
	}
	buf.Write(b)
}

// writeMatrixAttr 写出SVG matrix(...) 变换属性值
// 入参: buf 输出缓冲, m 变换矩阵
func (t *svgTarget) writeMatrixAttr(buf *bytes.Buffer, m gfxgo.Matrix) {
	p := m.AffineParams()
	buf.WriteString("matrix(")
	for i, v := range p {
		if i > 0 {
			buf.WriteByte(' ')
		}
		t.writeNum(buf, v)
	}
	buf.WriteByte(')')
}

// Write 检查Context取消后将编码块写入底层输出流
// 入参: p 待写字节切片
// 返回: int 已写字节数, error 写入或取消错误
func (c svgCtxWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}
