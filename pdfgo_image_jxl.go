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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"sync"

	"github.com/xiaoqidun/jxlgo"
)

// jxlDecoderSlot 并发安全缓存同一JXL码流的已解析解码器、头信息与无损检测结果
type jxlDecoderSlot struct {
	mu            sync.Mutex
	decoder       *jxlgo.Decoder
	stream        []byte
	maxBytes      int64
	workers       int
	infoKnown     bool
	info          jxlgo.Info
	losslessKnown bool
	lossless      bool
	maxBits       int
}

// wrapJXLError 将jxlgo资源上限错误统一映射为包装ErrStreamLimitExceeded的错误
// 入参: err 原始错误
// 返回: error 映射后的错误
func wrapJXLError(err error) error {
	if errors.Is(err, jxlgo.ErrLimit) {
		return fmt.Errorf("JXL %w: %w", ErrStreamLimitExceeded, err)
	}
	return err
}

// jxlLimits 按生效流解压预算构造jxlgo资源上限，非正值显式放开，正值严格遵循配置预算
// 入参: maxBytes 生效流解压字节上限（非正值表示不限制）
// 返回: jxlgo.Limits 资源上限配置
func jxlLimits(maxBytes int64) jxlgo.Limits {
	if maxBytes <= 0 {
		return jxlgo.Limits{
			MaxInputBytes:  jxlgo.LimitsUnlimited,
			MaxPixels:      jxlgo.LimitsUnlimited,
			MaxMemoryBytes: jxlgo.LimitsUnlimited,
		}
	}
	platformLimit := uint64(imageBufferLimit())
	limit := min(platformLimit, uint64(imageCompositeBudget(maxBytes)))
	maxPixels := min(limit, max(uint64(maxBytes), uint64(64<<20)))
	maxMemory := limit
	if uint64(maxBytes) <= math.MaxUint64/2 {
		maxMemory = min(limit, max(uint64(maxBytes)*2, uint64(64<<20)))
	}
	return jxlgo.Limits{
		MaxInputBytes:  limit,
		MaxPixels:      maxPixels,
		MaxMemoryBytes: maxMemory,
	}
}

// jxlBitDepth 将JXL位深映射为PDF兼容的分量位深
// 入参: bd JXL通道位深描述
// 返回: int 映射后的分量位深（1至16）
func jxlBitDepth(bd jxlgo.BitDepth) int {
	if bd.FloatSample || bd.BitsPerSample > 16 {
		return 16
	}
	if bd.BitsPerSample >= 1 {
		return int(bd.BitsPerSample)
	}
	return 8
}

// jxlInfoMaxBitDepth 返回JXL图像主通道及有效扩展通道的最大位深
// 入参: info JXL元信息
// 返回: int 最大分量位深
func jxlInfoMaxBitDepth(info jxlgo.Info) int {
	maxBits := jxlBitDepth(info.BitDepth)
	for _, ec := range info.ExtraChannels {
		if ec.Type == jxlgo.ExtraChannelAlpha || ec.Type == jxlgo.ExtraChannelBlack {
			maxBits = max(maxBits, jxlBitDepth(ec.BitDepth))
		}
	}
	return maxBits
}

// jxlInfoAlphaIndex 返回JXL元信息中首个Alpha扩展通道索引，不存在时返回-1
// 入参: info JXL元信息
// 返回: int Alpha扩展通道索引
func jxlInfoAlphaIndex(info jxlgo.Info) int {
	for idx, ec := range info.ExtraChannels {
		if ec.Type == jxlgo.ExtraChannelAlpha {
			return idx
		}
	}
	return -1
}

// jxlInfoHasBlack 判断JXL元信息是否包含CMYK黑色扩展通道
// 入参: info JXL元信息
// 返回: bool 是否含黑色扩展通道
func jxlInfoHasBlack(info jxlgo.Info) bool {
	for _, ec := range info.ExtraChannels {
		if ec.Type == jxlgo.ExtraChannelBlack {
			return true
		}
	}
	return false
}

// jxlIsStandardSRGB 判断枚举色彩编码是否为标准sRGB或标准sRGB灰度
// 入参: ce JXL色彩编码
// 返回: bool 是否标准sRGB空间
func jxlIsStandardSRGB(ce jxlgo.ColorEncoding) bool {
	if ce.WantICC || ce.HaveGamma {
		return false
	}
	if ce.WhitePoint != 0 && ce.WhitePoint != jxlgo.WhitePointD65 {
		return false
	}
	if ce.TransferFunction != 0 && ce.TransferFunction != jxlgo.TransferSRGB && ce.TransferFunction != jxlgo.TransferUnknown {
		return false
	}
	if ce.ColorSpace == jxlgo.ColorSpaceGray {
		return true
	}
	return ce.ColorSpace == jxlgo.ColorSpaceRGB && (ce.Primaries == 0 || ce.Primaries == jxlgo.PrimariesSRGB)
}

// jxlIsHDRTransfer 判断枚举色彩编码是否使用PQ或HLG高动态范围传递函数
// 入参: ce JXL色彩编码
// 返回: bool 是否为HDR传递函数
func jxlIsHDRTransfer(ce jxlgo.ColorEncoding) bool {
	return !ce.WantICC && !ce.HaveGamma && (ce.TransferFunction == jxlgo.TransferPQ || ce.TransferFunction == jxlgo.TransferHLG)
}

// jxlEncodedDimensions 仅读取单层JXL图像头返回显示宽高，不解码像素
// 入参: ctx 取消Context, data JXL编码字节, maxBytes 流解压字节上限
// 返回: int 显示宽度, int 显示高度, error 解析、预算或取消错误
func jxlEncodedDimensions(ctx context.Context, data []byte, maxBytes int64) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	info, err := jxlgo.DecodeInfoBytes(ctx, data, &jxlgo.DecodeOptions{Limits: jxlLimits(maxBytes), SkipPreview: true})
	if err != nil {
		return 0, 0, wrapJXLError(err)
	}
	pixelLimit := imageRecoveryPixelLimit(maxBytes)
	if info.Width <= 0 || info.Height <= 0 || int64(info.Width) > pixelLimit/int64(info.Height) {
		return 0, 0, fmt.Errorf("JXL dimension recovery exceeds sample budget")
	}
	return info.Width, info.Height, ctx.Err()
}

// jxlReduction 计算满足期望像素尺寸的JXL最大降采样倍率，仅解析头部不解码像素
// 入参: ctx 取消Context, data JXL编码数据, size 目标像素尺寸, maxBytes 流解压字节上限
// 返回: int 推荐降采样倍率（1表示原尺寸）, error 解析或取消错误
func jxlReduction(ctx context.Context, data []byte, size image.Point, maxBytes int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	if size.X <= 0 || size.Y <= 0 {
		return 1, nil
	}
	decoder, err := jxlgo.NewDecoderBytes(ctx, data, &jxlgo.DecodeOptions{Limits: jxlLimits(maxBytes), SkipPreview: true})
	if err != nil {
		return 1, wrapJXLError(err)
	}
	defer func() { _ = decoder.Close() }()
	ds, err := decoder.Reduction(size)
	if err != nil {
		return 1, wrapJXLError(err)
	}
	return ds, nil
}

// jxlFloatToUint8 将归一化浮点样本钳位并舍入为8位无符号整数
// 入参: v 浮点样本值
// 返回: uint8 8位样本
func jxlFloatToUint8(v float32) uint8 {
	if v <= 0 || v != v {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return uint8(float64(v)*255 + 0.5)
}

// jxlFloatToUint16 将归一化浮点样本钳位并舍入为16位无符号整数
// 入参: v 浮点样本值
// 返回: uint16 16位样本
func jxlFloatToUint16(v float32) uint16 {
	if v <= 0 || v != v {
		return 0
	}
	if v >= 1 {
		return 65535
	}
	return uint16(float64(v)*65535 + 0.5)
}

// jxlIntToUint8 将原始整数样本按位深归一化并钳位为8位无符号整数
// 入参: v 整数样本, maxVal 位深最大值
// 返回: uint8 8位样本
func jxlIntToUint8(v, maxVal int32) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= maxVal {
		return 255
	}
	if maxVal == 255 {
		return uint8(v)
	}
	return uint8((int64(v)*255 + int64(maxVal)/2) / int64(maxVal))
}

// jxlRasterIntFast 对无损整型JXL光栅直出标准8位Gray/NRGBA图像，避免构建float32平面
// 入参: ctx 取消Context, r JXL光栅, count PDF期望颜色通道数, useAlpha 是否保留内嵌Alpha通道, maxBytes 流解压字节上限
// 返回: image.Image 紧凑8位图像（不适用返回nil）, error 预算或取消错误
func jxlRasterIntFast(ctx context.Context, r *jxlgo.Raster, count int, useAlpha bool, maxBytes int64) (image.Image, error) {
	if r == nil || r.ColorChannels <= 0 || r.Width <= 0 || r.Height <= 0 || len(r.Planes) > 0 || len(r.IntPlanes) < r.ColorChannels || r.BitDepth.FloatSample || r.BitDepth.BitsPerSample == 0 || r.BitDepth.BitsPerSample > 8 {
		return nil, nil
	}
	if count != 1 && count != 3 {
		return nil, nil
	}
	w, h := r.Width, r.Height
	nPix := w * h
	for c := 0; c < r.ColorChannels; c++ {
		if len(r.IntPlanes[c]) < nPix {
			return nil, nil
		}
	}
	var aPlane []int32
	aMax := int32(255)
	if useAlpha {
		alphaIdx := r.AlphaIndex()
		if alphaIdx >= 0 && r.ColorChannels+alphaIdx < len(r.IntPlanes) && len(r.IntPlanes[r.ColorChannels+alphaIdx]) >= nPix {
			ec := r.ExtraChannels[alphaIdx].BitDepth
			if ec.FloatSample || ec.BitsPerSample == 0 || ec.BitsPerSample > 8 {
				return nil, nil
			}
			aPlane = r.IntPlanes[r.ColorChannels+alphaIdx]
			aMax = int32((uint32(1) << ec.BitsPerSample) - 1)
		}
	}
	cMax := int32((uint32(1) << r.BitDepth.BitsPerSample) - 1)
	rect := image.Rect(0, 0, w, h)
	if count == 1 && aPlane == nil {
		if _, _, err := imageCompositeBufferSize(w, h, 1, maxBytes); err != nil {
			return nil, err
		}
		img := image.NewGray(rect)
		yPlane := r.IntPlanes[0]
		for y := range h {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			srcRow := yPlane[y*w : y*w+w]
			dstRow := img.Pix[y*img.Stride : y*img.Stride+w]
			if cMax == 255 {
				for x, v := range srcRow {
					if uint32(v) <= 255 {
						dstRow[x] = uint8(v)
					} else if v < 0 {
						dstRow[x] = 0
					} else {
						dstRow[x] = 255
					}
				}
			} else {
				for x, v := range srcRow {
					dstRow[x] = jxlIntToUint8(v, cMax)
				}
			}
		}
		return img, nil
	}
	if _, _, err := imageCompositeBufferSize(w, h, 4, maxBytes); err != nil {
		return nil, err
	}
	img := image.NewNRGBA(rect)
	rPlane := r.IntPlanes[0]
	gPlane, bPlane := rPlane, rPlane
	if count == 3 && r.ColorChannels >= 3 {
		gPlane, bPlane = r.IntPlanes[1], r.IntPlanes[2]
	}
	for y := range h {
		if y&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		rowOff := y * w
		rRow := rPlane[rowOff : rowOff+w]
		gRow := gPlane[rowOff : rowOff+w]
		bRow := bPlane[rowOff : rowOff+w]
		dstRow := img.Pix[y*img.Stride : y*img.Stride+w*4]
		if aPlane == nil && cMax == 255 {
			for x := range w {
				off := x * 4
				rv, gv, bv := rRow[x], gRow[x], bRow[x]
				if (uint32(rv)|uint32(gv)|uint32(bv))&^255 == 0 {
					dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = uint8(rv), uint8(gv), uint8(bv), 255
				} else {
					dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = jxlIntToUint8(rv, 255), jxlIntToUint8(gv, 255), jxlIntToUint8(bv, 255), 255
				}
			}
			continue
		}
		if aPlane == nil {
			for x := range w {
				off := x * 4
				dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = jxlIntToUint8(rRow[x], cMax), jxlIntToUint8(gRow[x], cMax), jxlIntToUint8(bRow[x], cMax), 255
			}
			continue
		}
		aRow := aPlane[rowOff : rowOff+w]
		for x := range w {
			off := x * 4
			dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = jxlIntToUint8(rRow[x], cMax), jxlIntToUint8(gRow[x], cMax), jxlIntToUint8(bRow[x], cMax), jxlIntToUint8(aRow[x], aMax)
		}
	}
	return img, nil
}

// jxlRasterToImage 将JXL高精度光栅转换为PDF标准紧凑样本图像，支持8/16位、灰度、RGB、CMYK、DeviceN及内嵌Alpha
// 入参: ctx 取消Context, r JXL光栅, count PDF期望颜色通道数, useAlpha 是否保留内嵌Alpha通道, wantCMYK 是否目标为CMYK空间, maxBytes 流解压字节上限
// 返回: image.Image 紧凑样本图像, error 通道、预算或取消错误
func jxlRasterToImage(ctx context.Context, r *jxlgo.Raster, count int, useAlpha, wantCMYK bool, maxBytes int64) (image.Image, error) {
	if r == nil || r.Width <= 0 || r.Height <= 0 || (r.ColorChannels != 1 && r.ColorChannels != 3) {
		return nil, fmt.Errorf("invalid JXL raster")
	}
	w, h := r.Width, r.Height
	if uint64(w) > uint64(^uint(0)>>1)/uint64(h) {
		return nil, fmt.Errorf("JXL image dimensions overflow")
	}
	if fastImg, err := jxlRasterIntFast(ctx, r, count, useAlpha, maxBytes); err != nil || fastImg != nil {
		return fastImg, err
	}
	nPix := w * h
	planes := r.FloatPlanes()
	if len(planes) < r.ColorChannels {
		return nil, fmt.Errorf("truncated JXL raster planes")
	}
	for c := 0; c < r.ColorChannels; c++ {
		if len(planes[c]) < nPix {
			return nil, fmt.Errorf("truncated JXL raster planes")
		}
	}
	alphaIdx := -1
	var aPlane []float32
	if useAlpha {
		alphaIdx = r.AlphaIndex()
		if alphaIdx >= 0 && r.ColorChannels+alphaIdx < len(planes) && len(planes[r.ColorChannels+alphaIdx]) >= nPix {
			aPlane = planes[r.ColorChannels+alphaIdx]
		}
	}
	blackIdx := r.BlackIndex()
	highDepth := r.BitDepth.FloatSample || r.BitDepth.BitsPerSample > 8
	if aPlane != nil && (r.ExtraChannels[alphaIdx].BitDepth.FloatSample || r.ExtraChannels[alphaIdx].BitDepth.BitsPerSample > 8) {
		highDepth = true
	}
	if count == 4 && blackIdx >= 0 && (r.ExtraChannels[blackIdx].BitDepth.FloatSample || r.ExtraChannels[blackIdx].BitDepth.BitsPerSample > 8) {
		highDepth = true
	}
	rect := image.Rect(0, 0, w, h)
	switch count {
	case 1:
		yPlane := planes[0]
		if aPlane == nil {
			if !highDepth {
				if _, _, err := imageCompositeBufferSize(w, h, 1, maxBytes); err != nil {
					return nil, err
				}
				img := image.NewGray(rect)
				for y := 0; y < h; y++ {
					if y&63 == 0 {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
					}
					srcRow := yPlane[y*w:]
					dstRow := img.Pix[y*img.Stride:]
					for x := 0; x < w; x++ {
						dstRow[x] = jxlFloatToUint8(srcRow[x])
					}
				}
				return img, nil
			}
			if _, _, err := imageCompositeBufferSize(w, h, 2, maxBytes); err != nil {
				return nil, err
			}
			img := image.NewGray16(rect)
			for y := 0; y < h; y++ {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				srcRow := yPlane[y*w:]
				dstRow := img.Pix[y*img.Stride:]
				for x := 0; x < w; x++ {
					binary.BigEndian.PutUint16(dstRow[x*2:], jxlFloatToUint16(srcRow[x]))
				}
			}
			return img, nil
		}
		if !highDepth {
			if _, _, err := imageCompositeBufferSize(w, h, 4, maxBytes); err != nil {
				return nil, err
			}
			img := image.NewNRGBA(rect)
			for y := 0; y < h; y++ {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				srcRow := yPlane[y*w:]
				aRow := aPlane[y*w:]
				dstRow := img.Pix[y*img.Stride:]
				for x := 0; x < w; x++ {
					v := jxlFloatToUint8(srcRow[x])
					off := x * 4
					dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = v, v, v, jxlFloatToUint8(aRow[x])
				}
			}
			return img, nil
		}
		if _, _, err := imageCompositeBufferSize(w, h, 8, maxBytes); err != nil {
			return nil, err
		}
		img := image.NewNRGBA64(rect)
		for y := 0; y < h; y++ {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			srcRow := yPlane[y*w:]
			aRow := aPlane[y*w:]
			dstRow := img.Pix[y*img.Stride:]
			for x := 0; x < w; x++ {
				v := jxlFloatToUint16(srcRow[x])
				a := jxlFloatToUint16(aRow[x])
				off := x * 8
				binary.BigEndian.PutUint16(dstRow[off:], v)
				binary.BigEndian.PutUint16(dstRow[off+2:], v)
				binary.BigEndian.PutUint16(dstRow[off+4:], v)
				binary.BigEndian.PutUint16(dstRow[off+6:], a)
			}
		}
		return img, nil
	case 3:
		rPlane := planes[0]
		gPlane, bPlane := rPlane, rPlane
		if r.ColorChannels >= 3 {
			gPlane, bPlane = planes[1], planes[2]
		}
		if !highDepth {
			if _, _, err := imageCompositeBufferSize(w, h, 4, maxBytes); err != nil {
				return nil, err
			}
			img := image.NewNRGBA(rect)
			for y := 0; y < h; y++ {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				rRow := rPlane[y*w:]
				gRow := gPlane[y*w:]
				bRow := bPlane[y*w:]
				dstRow := img.Pix[y*img.Stride:]
				if aPlane == nil {
					for x := 0; x < w; x++ {
						off := x * 4
						dstRow[off] = jxlFloatToUint8(rRow[x])
						dstRow[off+1] = jxlFloatToUint8(gRow[x])
						dstRow[off+2] = jxlFloatToUint8(bRow[x])
						dstRow[off+3] = 255
					}
				} else {
					aRow := aPlane[y*w:]
					for x := 0; x < w; x++ {
						off := x * 4
						dstRow[off] = jxlFloatToUint8(rRow[x])
						dstRow[off+1] = jxlFloatToUint8(gRow[x])
						dstRow[off+2] = jxlFloatToUint8(bRow[x])
						dstRow[off+3] = jxlFloatToUint8(aRow[x])
					}
				}
			}
			return img, nil
		}
		if _, _, err := imageCompositeBufferSize(w, h, 8, maxBytes); err != nil {
			return nil, err
		}
		img := image.NewNRGBA64(rect)
		for y := 0; y < h; y++ {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			rRow := rPlane[y*w:]
			gRow := gPlane[y*w:]
			bRow := bPlane[y*w:]
			dstRow := img.Pix[y*img.Stride:]
			if aPlane == nil {
				for x := 0; x < w; x++ {
					off := x * 8
					binary.BigEndian.PutUint16(dstRow[off:], jxlFloatToUint16(rRow[x]))
					binary.BigEndian.PutUint16(dstRow[off+2:], jxlFloatToUint16(gRow[x]))
					binary.BigEndian.PutUint16(dstRow[off+4:], jxlFloatToUint16(bRow[x]))
					dstRow[off+6], dstRow[off+7] = 255, 255
				}
			} else {
				aRow := aPlane[y*w:]
				for x := 0; x < w; x++ {
					off := x * 8
					binary.BigEndian.PutUint16(dstRow[off:], jxlFloatToUint16(rRow[x]))
					binary.BigEndian.PutUint16(dstRow[off+2:], jxlFloatToUint16(gRow[x]))
					binary.BigEndian.PutUint16(dstRow[off+4:], jxlFloatToUint16(bRow[x]))
					binary.BigEndian.PutUint16(dstRow[off+6:], jxlFloatToUint16(aRow[x]))
				}
			}
		}
		return img, nil
	case 4:
		var ch [4][]float32
		invertInk := false
		if blackIdx >= 0 && r.ColorChannels == 3 && 3+blackIdx < len(planes) && len(planes[3+blackIdx]) >= nPix {
			ch = [4][]float32{planes[0], planes[1], planes[2], planes[3+blackIdx]}
			invertInk = true
		} else {
			collected := jxlColorPlanes(r, planes, nPix, alphaIdx)
			if len(collected) < 4 {
				return nil, fmt.Errorf("JXL channel count mismatch")
			}
			copy(ch[:], collected[:4])
			invertInk = wantCMYK && blackIdx >= 0
		}
		if aPlane != nil {
			stride, total, err := imageCompositeBufferSize(w, h, 10, maxBytes)
			if err != nil {
				return nil, err
			}
			out := &packedCMYKAImage{data: make([]byte, total), rect: rect, stride: stride}
			for y := 0; y < h; y++ {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				rowOff := y * w
				dstRow := out.data[y*stride:]
				for x := 0; x < w; x++ {
					off := x * 10
					c0, c1, c2, c3 := jxlFloatToUint16(ch[0][rowOff+x]), jxlFloatToUint16(ch[1][rowOff+x]), jxlFloatToUint16(ch[2][rowOff+x]), jxlFloatToUint16(ch[3][rowOff+x])
					if invertInk {
						c0, c1, c2, c3 = 65535-c0, 65535-c1, 65535-c2, 65535-c3
					}
					binary.BigEndian.PutUint16(dstRow[off:], c0)
					binary.BigEndian.PutUint16(dstRow[off+2:], c1)
					binary.BigEndian.PutUint16(dstRow[off+4:], c2)
					binary.BigEndian.PutUint16(dstRow[off+6:], c3)
					binary.BigEndian.PutUint16(dstRow[off+8:], jxlFloatToUint16(aPlane[rowOff+x]))
				}
			}
			return out, nil
		}
		if !highDepth {
			if _, _, err := imageCompositeBufferSize(w, h, 4, maxBytes); err != nil {
				return nil, err
			}
			img := image.NewCMYK(rect)
			for y := 0; y < h; y++ {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				rowOff := y * w
				dstRow := img.Pix[y*img.Stride:]
				for x := 0; x < w; x++ {
					off := x * 4
					c0, c1, c2, c3 := jxlFloatToUint8(ch[0][rowOff+x]), jxlFloatToUint8(ch[1][rowOff+x]), jxlFloatToUint8(ch[2][rowOff+x]), jxlFloatToUint8(ch[3][rowOff+x])
					if invertInk {
						c0, c1, c2, c3 = 255-c0, 255-c1, 255-c2, 255-c3
					}
					dstRow[off], dstRow[off+1], dstRow[off+2], dstRow[off+3] = c0, c1, c2, c3
				}
			}
			return img, nil
		}
		stride, total, err := imageCompositeBufferSize(w, h, 8, maxBytes)
		if err != nil {
			return nil, err
		}
		out := &packedCMYKImage{data: make([]byte, total), rect: rect, stride: stride, depth: 16}
		for y := 0; y < h; y++ {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			rowOff := y * w
			dstRow := out.data[y*stride:]
			for x := 0; x < w; x++ {
				off := x * 8
				c0, c1, c2, c3 := jxlFloatToUint16(ch[0][rowOff+x]), jxlFloatToUint16(ch[1][rowOff+x]), jxlFloatToUint16(ch[2][rowOff+x]), jxlFloatToUint16(ch[3][rowOff+x])
				if invertInk {
					c0, c1, c2, c3 = 65535-c0, 65535-c1, 65535-c2, 65535-c3
				}
				binary.BigEndian.PutUint16(dstRow[off:], c0)
				binary.BigEndian.PutUint16(dstRow[off+2:], c1)
				binary.BigEndian.PutUint16(dstRow[off+4:], c2)
				binary.BigEndian.PutUint16(dstRow[off+6:], c3)
			}
		}
		return out, nil
	default:
		collected := jxlColorPlanes(r, planes, nPix, alphaIdx)
		if len(collected) < count {
			return nil, fmt.Errorf("JXL channel count mismatch")
		}
		if aPlane != nil {
			stride, total, err := imageCompositeBufferSize(w, h, (count+1)*2, maxBytes)
			if err != nil {
				return nil, err
			}
			out := &packedDeviceNAImage{data: make([]byte, total), rect: rect, stride: stride, channels: count}
			for y := 0; y < h; y++ {
				if y&63 == 0 {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
				}
				rowOff := y * w
				dstRow := out.data[y*stride:]
				for x := 0; x < w; x++ {
					off := x * (count + 1) * 2
					for c := 0; c < count; c++ {
						binary.BigEndian.PutUint16(dstRow[off+c*2:], jxlFloatToUint16(collected[c][rowOff+x]))
					}
					binary.BigEndian.PutUint16(dstRow[off+count*2:], jxlFloatToUint16(aPlane[rowOff+x]))
				}
			}
			return out, nil
		}
		stride, total, err := imageCompositeBufferSize(w, h, count*2, maxBytes)
		if err != nil {
			return nil, err
		}
		out := &packedDeviceNImage{data: make([]byte, total), rect: rect, stride: stride, depth: 16, channels: count}
		for y := 0; y < h; y++ {
			if y&63 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			rowOff := y * w
			dstRow := out.data[y*stride:]
			for x := 0; x < w; x++ {
				off := x * count * 2
				for c := 0; c < count; c++ {
					binary.BigEndian.PutUint16(dstRow[off+c*2:], jxlFloatToUint16(collected[c][rowOff+x]))
				}
			}
		}
		return out, nil
	}
}

// jxlColorPlanes 按顺序收集主颜色平面与所有非Alpha扩展通道平面
// 入参: r JXL光栅, planes 全部浮点平面, nPix 像素总数, alphaIdx 需跳过的Alpha扩展通道索引
// 返回: [][]float32 颜色通道平面切片
func jxlColorPlanes(r *jxlgo.Raster, planes [][]float32, nPix, alphaIdx int) [][]float32 {
	out := make([][]float32, 0, len(planes))
	for c := 0; c < r.ColorChannels; c++ {
		out = append(out, planes[c])
	}
	for e := range r.ExtraChannels {
		if e == alphaIdx {
			continue
		}
		idx := r.ColorChannels + e
		if idx < len(planes) && len(planes[idx]) >= nPix {
			out = append(out, planes[idx])
		}
	}
	return out
}

// jxlDefaults 在取消Context内读取JXL图像默认位深、色彩空间及初始化解码器缓存槽
// 入参: ctx 取消Context, stream 图像流, explicitSpace 已解析的显式颜色空间
// 返回: int 默认位深, Object 推导颜色空间, *jxlDecoderSlot 缓存槽, error 解析或取消错误
func (r *Reader) jxlDefaults(ctx context.Context, stream *Stream, explicitSpace Object) (int, Object, *jxlDecoderSlot, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, nil, err
	}
	filters, parameters, err := stream.filterChain(r)
	if err != nil || len(filters) == 0 || filters[len(filters)-1] != Name("JXLDecode") {
		return 0, nil, nil, err
	}
	data := stream.Data
	if len(filters) > 1 {
		data, err = r.DecodeStreamContext(ctx, &Stream{Dictionary: Dictionary{"Filter": filters[:len(filters)-1], "DecodeParms": parameters[:len(parameters)-1]}, Data: data, maxStreamBytes: stream.maxStreamBytes, maxFilterChain: stream.maxFilterChain})
		if err != nil {
			return 0, nil, nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, nil, err
	}
	maxBytes, _ := effectiveStreamLimits(r, stream)
	workers := 0
	if r != nil {
		workers = r.decodeWorkers
	}
	options := &jxlgo.DecodeOptions{
		Workers:     workers,
		Limits:      jxlLimits(maxBytes),
		SkipPreview: true,
	}
	decoder, err := jxlgo.NewDecoderBytes(ctx, data, options)
	if err != nil {
		return 0, nil, nil, wrapJXLError(err)
	}
	info := decoder.Info()
	slot := &jxlDecoderSlot{}
	slot.storeDecoder(data, maxBytes, workers, decoder, info)
	var space Object
	if explicitSpace == nil {
		space, err = r.jxlColorSpace(ctx, info)
		if err != nil {
			return 0, nil, nil, err
		}
	}
	return jxlBitDepth(info.BitDepth), space, slot, ctx.Err()
}

// jxlColorSpace 从JXL元信息推导等效PDF颜色空间，优先保留有效内嵌ICC或枚举色域ICC
// 入参: ctx 取消Context, info JXL元信息
// 返回: Object PDF颜色空间对象, error 致命读取或取消错误
func (r *Reader) jxlColorSpace(ctx context.Context, info jxlgo.Info) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	isCMYK := jxlInfoHasBlack(info) || (info.ColorEncoding.WantICC && len(info.ICCProfile) >= 20 && string(info.ICCProfile[16:20]) == "CMYK")
	if info.ColorEncoding.WantICC && len(info.ICCProfile) >= 128 && r != nil {
		model := string(info.ICCProfile[16:20])
		var components Integer
		switch model {
		case "GRAY":
			components = 1
		case "RGB ", "Lab ":
			components = 3
		case "CMYK":
			components = 4
		}
		if components != 0 {
			profile := bytes.Clone(info.ICCProfile)
			parsed, err := r.readICCProfileData(ctx, profile, int(components))
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if isFatalReaderError(err) {
					return nil, err
				}
			} else if parsed != nil {
				streamDict := Dictionary{"N": components}
				if model == "Lab " {
					streamDict["Range"] = Array{Integer(0), Integer(100), Integer(-128), Integer(127), Integer(-128), Integer(127)}
				}
				return Array{Name("ICCBased"), &Stream{Dictionary: streamDict, Data: profile, reader: r, cache: r.cache, hasWarning: r.warning != nil}}, nil
			}
		}
	}
	if !info.ColorEncoding.WantICC && !isCMYK && !jxlIsStandardSRGB(info.ColorEncoding) && !jxlIsHDRTransfer(info.ColorEncoding) && info.ColorEncoding.ColorSpace != jxlgo.ColorSpaceXYB && info.ColorEncoding.ColorSpace != jxlgo.ColorSpaceUnknown && r != nil {
		if profile, err := jxlgo.CreateICCProfile(info.ColorEncoding); err == nil && len(profile) >= 128 {
			components := Integer(3)
			if info.ColorEncoding.ColorSpace == jxlgo.ColorSpaceGray {
				components = Integer(1)
			}
			parsed, parseErr := r.readICCProfileData(ctx, profile, int(components))
			if parseErr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if isFatalReaderError(parseErr) {
					return nil, parseErr
				}
			} else if parsed != nil {
				return Array{Name("ICCBased"), &Stream{Dictionary: Dictionary{"N": components}, Data: profile, reader: r, cache: r.cache, hasWarning: r.warning != nil}}, nil
			}
		}
	}
	if isCMYK {
		return Name("DeviceCMYK"), nil
	}
	if info.ColorEncoding.ColorSpace == jxlgo.ColorSpaceGray {
		return Name("DeviceGray"), nil
	}
	return Name("DeviceRGB"), nil
}

// jxlStreamHasAlpha 仅解析JXL流头判断是否携带Alpha扩展通道
// 入参: ctx 取消Context, stream 图像流
// 返回: bool 是否含Alpha通道, error 致命读取或取消错误
func (r *Reader) jxlStreamHasAlpha(ctx context.Context, stream *Stream) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	filters, params, err := stream.filterChain(r)
	if err != nil || len(filters) == 0 || filters[len(filters)-1] != Name("JXLDecode") {
		return false, nil
	}
	data := stream.Data
	if len(filters) > 1 {
		data, err = r.DecodeStreamContext(ctx, &Stream{Dictionary: Dictionary{"Filter": filters[:len(filters)-1], "DecodeParms": params[:len(params)-1]}, Data: data, maxStreamBytes: stream.maxStreamBytes, maxFilterChain: stream.maxFilterChain})
		if err != nil {
			return false, ctx.Err()
		}
	}
	maxBytes, _ := effectiveStreamLimits(r, stream)
	info, err := jxlgo.DecodeInfoBytes(ctx, data, &jxlgo.DecodeOptions{Limits: jxlLimits(maxBytes), SkipPreview: true})
	if err != nil {
		return false, ctx.Err()
	}
	return jxlInfoAlphaIndex(info) >= 0, ctx.Err()
}

// JXLLossless 查询JXL图像流的无损编码标志及最大分量位深，仅解析头部与帧头不解码像素
// 非JXLDecode图像返回false、0和nil错误
// 返回: bool 是否无损编码, int 最大分量位深, error 容器或码流错误
func (i *Image) JXLLossless() (bool, int, error) {
	return i.JXLLosslessContext(context.Background())
}

// JXLLosslessContext 查询JXL图像流的无损编码标志及最大分量位深，仅解析头部与帧头不解码像素
// 非JXLDecode图像返回false、0和nil错误
// 入参: ctx 取消Context
// 返回: bool 是否无损编码, int 最大分量位深, error 容器、码流或取消错误
func (i *Image) JXLLosslessContext(ctx context.Context) (bool, int, error) {
	if ctx == nil {
		return false, 0, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	if i == nil || i.Stream == nil {
		return false, 0, nil
	}
	if i.reader != nil && i.reader.isClosed() {
		return false, 0, os.ErrClosed
	}
	data, _, err := i.encodedFileContext(ctx, "JXLDecode")
	if err != nil || data == nil {
		return false, 0, err
	}
	if cachedLossless, cachedBits, ok := i.jxlSlot.cachedLossless(data); ok {
		return cachedLossless, cachedBits, ctx.Err()
	}
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	options := i.jxlDecodeOptions(false, maxBytes)
	decoder := i.jxlSlot.cachedDecoder(data, maxBytes, options.Workers)
	owned := false
	if decoder == nil {
		decoder, err = jxlgo.NewDecoderBytes(ctx, data, options)
		if err != nil {
			return false, 0, wrapJXLError(err)
		}
		owned = true
	}
	retained := false
	defer func() {
		if owned && !retained {
			_ = decoder.Close()
		}
	}()
	info := decoder.Info()
	maxBitDepth := jxlInfoMaxBitDepth(info)
	lossless, err := decoder.Lossless(ctx)
	if err != nil {
		return false, 0, wrapJXLError(err)
	}
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	if owned {
		retained = i.jxlSlot.storeLossless(data, maxBytes, options.Workers, decoder, info, lossless, maxBitDepth)
	} else {
		i.jxlSlot.storeLossless(data, maxBytes, options.Workers, decoder, info, lossless, maxBitDepth)
	}
	return lossless, maxBitDepth, nil
}

// JXLFile 返回可脱离PDF字典直接显示的静态JXL数据，不适合直接复用时返回nil
// 返回: []byte 未重编码的JXL数据或空值, error 参数或编码错误
func (i *Image) JXLFile() ([]byte, error) {
	return i.JXLFileContext(context.Background())
}

// JXLFileContext 返回可直接复用的静态JXL数据，解码前置过滤器期间检查取消
// 入参: ctx 取消Context
// 返回: []byte 未重编码的JXL数据或空值, error 参数、编码或取消错误
func (i *Image) JXLFileContext(ctx context.Context) ([]byte, error) {
	if ctx == nil || i == nil || i.Stream == nil {
		return nil, fmt.Errorf("invalid image context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if i.reader != nil && i.reader.isClosed() {
		return nil, os.ErrClosed
	}
	if i.ImageMask || len(i.Decode) != 0 {
		return nil, nil
	}
	maskObj, _, err := i.maskObject()
	if err != nil || maskObj != nil {
		return nil, err
	}
	data, _, err := i.encodedFileContext(ctx, "JXLDecode")
	if err != nil || data == nil {
		return nil, err
	}
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	info, err := i.jxlInfoContext(ctx, data, maxBytes)
	if err != nil {
		return nil, err
	}
	if info.Width != i.Width || info.Height != i.Height {
		if i.Warning == nil {
			return nil, fmt.Errorf("JXL dimensions differ from image dictionary")
		}
		pixelLimit := imageRecoveryPixelLimit(maxBytes)
		if info.Width <= 0 || info.Height <= 0 || int64(info.Width) > pixelLimit/int64(info.Height) {
			return nil, fmt.Errorf("JXL dimension recovery exceeds sample budget")
		}
		i.Warning(Diagnostic{Message: fmt.Sprintf("JXL dimensions differ from image dictionary; using image data dimensions %dx%d", info.Width, info.Height)})
	}
	if info.HaveAnimation {
		return nil, nil
	}
	smaskVal, err := i.reader.resolveOptional(i.Stream.Dictionary["SMaskInData"])
	if err != nil {
		return nil, err
	}
	if smaskVal != nil {
		mode, ok := smaskVal.(Integer)
		if !ok || mode < 0 || mode > 2 {
			return nil, fmt.Errorf("invalid JXL SMaskInData")
		}
		if mode == 2 || (mode == 0 && jxlInfoAlphaIndex(info) >= 0) {
			return nil, nil
		}
	}
	if i.Stream.Dictionary["ColorSpace"] != nil {
		cs := normalizeDeviceColorSpace(i.ColorSpace)
		hasBlack := jxlInfoHasBlack(info)
		switch cs {
		case Name("DeviceGray"):
			if hasBlack || info.ColorEncoding.ColorSpace != jxlgo.ColorSpaceGray || !jxlIsStandardSRGB(info.ColorEncoding) {
				return nil, nil
			}
		case Name("DeviceRGB"):
			if hasBlack || info.ColorEncoding.ColorSpace != jxlgo.ColorSpaceRGB || !jxlIsStandardSRGB(info.ColorEncoding) {
				return nil, nil
			}
		case Name("DeviceCMYK"):
			if !hasBlack || info.ColorEncoding.WantICC {
				return nil, nil
			}
		default:
			return nil, nil
		}
	}
	return bytes.Clone(data), ctx.Err()
}

// jxlDecodeOptions 构造JXL解码选项并透传并发、预览跳过、告警及流内存预算上限
// 入参: withWarning 是否附带诊断回调, maxBytes 流解压字节上限
// 返回: *jxlgo.DecodeOptions 解码选项
func (i *Image) jxlDecodeOptions(withWarning bool, maxBytes int64) *jxlgo.DecodeOptions {
	workers := i.Workers
	if workers <= 0 && i.reader != nil {
		workers = i.reader.decodeWorkers
	}
	options := &jxlgo.DecodeOptions{
		Workers:     workers,
		Limits:      jxlLimits(maxBytes),
		SkipPreview: true,
	}
	if withWarning && i.Warning != nil {
		options.Warning = func(d jxlgo.Diagnostic) { i.Warning(Diagnostic{Offset: d.Offset, Message: d.Message}) }
	}
	return options
}

// jxlInfoContext 读取并缓存JXL图像流元信息，不解码像素
// 入参: ctx 取消Context, data JXL编码字节, maxBytes 流解压字节上限
// 返回: jxlgo.Info 元信息, error 解析或取消错误
func (i *Image) jxlInfoContext(ctx context.Context, data []byte, maxBytes int64) (jxlgo.Info, error) {
	if info, ok := i.jxlSlot.cachedInfo(data); ok {
		return info, ctx.Err()
	}
	options := i.jxlDecodeOptions(false, maxBytes)
	decoder, err := jxlgo.NewDecoderBytes(ctx, data, options)
	if err != nil {
		return jxlgo.Info{}, wrapJXLError(err)
	}
	info := decoder.Info()
	if !i.jxlSlot.storeDecoder(data, maxBytes, options.Workers, decoder, info) {
		_ = decoder.Close()
	}
	return info, ctx.Err()
}

// embeddedMaskMode 在取消Context内读取JPXDecode或JXLDecode图像的内嵌软遮罩模式
// 入参: ctx 取消Context
// 返回: int 遮罩模式（0无内嵌遮罩、1非预乘软遮罩、2预乘软遮罩）, error 参数或取消错误
func (i *Image) embeddedMaskMode(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	filters, _, err := i.Stream.filterChain(i.reader)
	if err != nil || len(filters) == 0 {
		return 0, err
	}
	switch filters[len(filters)-1] {
	case Name("JPXDecode"):
		return i.jpxMaskMode(ctx)
	case Name("JXLDecode"):
		return i.jxlMaskMode(ctx)
	}
	return 0, nil
}

// jxlMaskMode 按PDF字典与JXL码流Alpha通道确定生效的内嵌软遮罩模式
// 入参: ctx 取消Context
// 返回: int 遮罩模式（0忽略或使用外置遮罩、1应用内嵌Alpha、2按Matte预乘应用内嵌Alpha）, error 参数或取消错误
func (i *Image) jxlMaskMode(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if i.ImageMask {
		return 0, nil
	}
	filters, _, err := i.Stream.filterChain(i.reader)
	if err != nil || len(filters) == 0 || filters[len(filters)-1] != Name("JXLDecode") {
		return 0, err
	}
	value, err := i.reader.resolveOptional(i.Stream.Dictionary["SMaskInData"])
	if err != nil {
		return 0, err
	}
	if value != nil {
		mode, ok := value.(Integer)
		if !ok || mode < 0 || mode > 2 {
			return 0, fmt.Errorf("invalid JXL SMaskInData")
		}
		return int(mode), ctx.Err()
	}
	maskObj, _, err := i.maskObject()
	if err != nil || maskObj != nil {
		return 0, err
	}
	data, _, err := i.encodedFileContext(ctx, "JXLDecode")
	if err != nil || data == nil {
		return 0, err
	}
	maxBytes, _ := effectiveStreamLimits(i.reader, i.Stream)
	info, err := i.jxlInfoContext(ctx, data, maxBytes)
	if err != nil {
		return 0, err
	}
	if jxlInfoAlphaIndex(info) >= 0 {
		return 1, ctx.Err()
	}
	return 0, ctx.Err()
}

// jxlSameICCProfile 判断PDF显式ICCBased空间字节是否与JXL内嵌ICC配置一致
// 入参: ctx 取消Context, icc JXL内嵌ICC配置字节
// 返回: bool 是否为同一ICC配置
func (i *Image) jxlSameICCProfile(ctx context.Context, icc []byte) bool {
	if len(icc) == 0 || i.reader == nil {
		return false
	}
	space, ok := normalizeDeviceColorSpace(i.ColorSpace).(Array)
	if !ok || len(space) != 2 || space[0] != Name("ICCBased") {
		return false
	}
	profileStream, _, err := i.reader.iccProfileStream(space)
	if err != nil || profileStream == nil {
		return false
	}
	raw, err := i.reader.DecodeStreamContext(ctx, profileStream)
	if err != nil {
		return false
	}
	return bytes.Equal(raw, icc)
}

// jxlSamplesContext 解码JXL原始分量并按PDF颜色通道与透明度语义生成标准紧凑样本图像
// 入参: ctx 取消Context, data JXL编码数据, size 可选目标像素尺寸, maxBytes 流解压字节上限
// 返回: image.Image 原始样本图像, error 解码、超限或取消错误
func (i *Image) jxlSamplesContext(ctx context.Context, data []byte, size image.Point, maxBytes int64) (image.Image, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	streamMax, _ := effectiveStreamLimits(i.reader, i.Stream)
	if maxBytes <= 0 || streamMax > 0 && streamMax < maxBytes {
		maxBytes = streamMax
	}
	colorSpace := normalizeDeviceColorSpace(i.ColorSpace)
	count := 3
	indexed := false
	isICCBased := false
	wantCMYK := colorSpace == Name("DeviceCMYK")
	if wantCMYK {
		count = 4
	} else if colorSpace == Name("DeviceGray") || i.ImageMask {
		count = 1
	} else if space, ok := colorSpace.(Array); ok && len(space) > 0 {
		switch space[0] {
		case Name("CalGray"), Name("Separation"):
			count = 1
		case Name("Indexed"):
			count = 1
			indexed = true
		case Name("DeviceN"):
			definition, err := i.reader.readDeviceNSpaceContext(ctx, space, i.effectiveColorSpace, 0)
			if err != nil {
				return nil, err
			}
			count = definition.components
		case Name("ICCBased"):
			_, n, err := i.reader.iccProfileStream(space)
			if err != nil {
				return nil, err
			}
			count = int(n)
			isICCBased = true
		}
	}
	mode, err := i.jxlMaskMode(ctx)
	if err != nil {
		return nil, err
	}
	info, err := i.jxlInfoContext(ctx, data, maxBytes)
	if err != nil {
		return nil, err
	}
	width, height := info.Width, info.Height
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("invalid JXL dimensions")
	}
	if width != i.Width || height != i.Height {
		if i.Warning == nil {
			return nil, fmt.Errorf("JXL dimensions differ from image dictionary")
		}
		pixelLimit := imageRecoveryPixelLimit(maxBytes)
		if int64(width) > pixelLimit/int64(height) {
			return nil, fmt.Errorf("JXL dimension recovery exceeds sample budget")
		}
		i.Warning(Diagnostic{Message: fmt.Sprintf("JXL dimensions differ from image dictionary; using image data dimensions %dx%d", width, height)})
	}
	if i.ImageMask {
		if info.ColorEncoding.ColorSpace != jxlgo.ColorSpaceGray || info.BitDepth.FloatSample || info.BitDepth.BitsPerSample != 1 {
			return nil, fmt.Errorf("JXL stencil requires one one-bit channel")
		}
	}
	options := i.jxlDecodeOptions(true, maxBytes)
	alphaIdx := jxlInfoAlphaIndex(info)
	if mode == 1 && alphaIdx >= 0 && info.ExtraChannels[alphaIdx].AlphaAssociated {
		options.UnpremultiplyAlpha = true
	}
	explicitSpace := i.Stream.Dictionary["ColorSpace"] != nil
	if !indexed && !i.ImageMask && count <= 4 {
		if info.XYBEncoded && info.ColorEncoding.WantICC {
			if isICCBased && len(info.ICCProfile) > 0 && (!explicitSpace || i.jxlSameICCProfile(ctx, info.ICCProfile)) {
				options.OutputICCProfile = info.ICCProfile
				options.CMS = jxlgo.NewBuiltinCMS()
			} else if count == 1 {
				ce := jxlgo.ColorEncodingGraySRGB()
				options.OutputColorEncoding = &ce
				options.CMS = jxlgo.NewBuiltinCMS()
			} else if count == 3 {
				ce := jxlgo.ColorEncodingSRGB()
				options.OutputColorEncoding = &ce
				options.CMS = jxlgo.NewBuiltinCMS()
			} else if count == 4 && len(info.ICCProfile) > 0 {
				options.OutputICCProfile = info.ICCProfile
				options.CMS = jxlgo.NewBuiltinCMS()
			}
		} else if !explicitSpace {
			if colorSpace == Name("DeviceRGB") || colorSpace == Name("DeviceGray") {
				if info.ColorEncoding.WantICC || jxlIsHDRTransfer(info.ColorEncoding) || info.ColorEncoding.ColorSpace == jxlgo.ColorSpaceXYB || !jxlIsStandardSRGB(info.ColorEncoding) {
					if count == 1 {
						ce := jxlgo.ColorEncodingGraySRGB()
						options.OutputColorEncoding = &ce
						options.CMS = jxlgo.NewBuiltinCMS()
					} else if count == 3 {
						ce := jxlgo.ColorEncodingSRGB()
						options.OutputColorEncoding = &ce
						options.CMS = jxlgo.NewBuiltinCMS()
					}
				}
			}
		} else if colorSpace == Name("DeviceRGB") || colorSpace == Name("DeviceGray") {
			if jxlIsHDRTransfer(info.ColorEncoding) || info.ColorEncoding.ColorSpace == jxlgo.ColorSpaceXYB || (count == 1 && info.ColorEncoding.ColorSpace != jxlgo.ColorSpaceGray) {
				if count == 1 {
					ce := jxlgo.ColorEncodingGraySRGB()
					options.OutputColorEncoding = &ce
					options.CMS = jxlgo.NewBuiltinCMS()
				} else {
					ce := jxlgo.ColorEncodingSRGB()
					options.OutputColorEncoding = &ce
					options.CMS = jxlgo.NewBuiltinCMS()
				}
			}
		}
	}
	defaultOpts := !options.UnpremultiplyAlpha && options.OutputColorEncoding == nil && len(options.OutputICCProfile) == 0 && options.CMS == nil && options.Warning == nil
	var decoder *jxlgo.Decoder
	owned := false
	if defaultOpts {
		decoder = i.jxlSlot.cachedDecoder(data, maxBytes, options.Workers)
	}
	if decoder == nil {
		decoder, err = jxlgo.NewDecoderBytes(ctx, data, options)
		if err != nil {
			return nil, wrapJXLError(err)
		}
		owned = true
	}
	defer func() {
		if owned {
			_ = decoder.Close()
		}
	}()
	var raster *jxlgo.Raster
	if size.X > 0 && size.Y > 0 {
		ds, rerr := decoder.Reduction(size)
		if rerr != nil {
			return nil, wrapJXLError(rerr)
		}
		raster, err = decoder.DecodeReduced(ctx, ds)
		for err != nil && errors.Is(err, jxlgo.ErrLimit) && ds < 4096 {
			ds = max(2, ds*2)
			raster, err = decoder.DecodeReduced(ctx, ds)
			if err == nil && i.Warning != nil {
				i.Warning(Diagnostic{Message: fmt.Sprintf("JXL target size reduced to %dx%d to stay within memory budget", raster.Width, raster.Height)})
			}
		}
	} else {
		raster, err = decoder.Decode(ctx)
	}
	if err != nil {
		return nil, wrapJXLError(err)
	}
	if indexed && raster.ColorChannels != 1 {
		return nil, fmt.Errorf("JXL Indexed image requires one color channel")
	}
	return jxlRasterToImage(ctx, raster, count, mode != 0, wantCMYK, maxBytes)
}

// matchStream 判断缓存槽是否对应同一段底层JXL码流字节切片
// 入参: stream 码流切片
// 返回: bool 是否匹配
func (s *jxlDecoderSlot) matchStream(stream []byte) bool {
	if len(stream) == 0 || len(s.stream) != len(stream) {
		return false
	}
	return &s.stream[0] == &stream[0] || bytes.Equal(s.stream, stream)
}

// cachedInfo 返回同码流已缓存的JXL元信息
// 入参: stream 码流切片
// 返回: jxlgo.Info 元信息, bool 是否命中缓存
func (s *jxlDecoderSlot) cachedInfo(stream []byte) (jxlgo.Info, bool) {
	if s == nil || len(stream) == 0 {
		return jxlgo.Info{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.infoKnown || !s.matchStream(stream) {
		return jxlgo.Info{}, false
	}
	return s.info, true
}

// cachedDecoder 返回匹配当前码流与预算配置的可复用并发安全JXL解码器
// 入参: stream 码流切片, maxBytes 预算上限, workers 解码并发度
// 返回: *jxlgo.Decoder 解码器，未命中时返回nil
func (s *jxlDecoderSlot) cachedDecoder(stream []byte, maxBytes int64, workers int) *jxlgo.Decoder {
	if s == nil || len(stream) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.decoder == nil || !s.matchStream(stream) || s.maxBytes != maxBytes || s.workers != workers {
		return nil
	}
	return s.decoder
}

// storeDecoder 缓存已解析头部的JXL解码器及元信息，同配置时保留旧实例避免并发关闭竞态
// 入参: stream 码流切片, maxBytes 预算上限, workers 解码并发度, decoder 已打开解码器, info 元信息
// 返回: bool 是否已接管解码器所有权
func (s *jxlDecoderSlot) storeDecoder(stream []byte, maxBytes int64, workers int, decoder *jxlgo.Decoder, info jxlgo.Info) bool {
	if s == nil || len(stream) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.decoder != nil && s.matchStream(stream) && s.maxBytes == maxBytes && s.workers == workers {
		if !s.infoKnown {
			s.infoKnown = true
			s.info = info
		}
		return s.decoder == decoder
	}
	if !s.matchStream(stream) {
		s.losslessKnown = false
		s.lossless = false
		s.maxBits = 0
	}
	s.stream = stream
	s.maxBytes = maxBytes
	s.workers = workers
	s.infoKnown = true
	s.info = info
	s.decoder = decoder
	return decoder != nil
}

// cachedLossless 返回同码流已缓存的无损标志与最大分量位深
// 入参: stream 码流切片
// 返回: bool 是否无损, int 最大位深, bool 是否命中缓存
func (s *jxlDecoderSlot) cachedLossless(stream []byte) (bool, int, bool) {
	if s == nil || len(stream) == 0 {
		return false, 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.losslessKnown || !s.matchStream(stream) {
		return false, 0, false
	}
	return s.lossless, s.maxBits, true
}

// storeLossless 缓存无损检测结果并保留已解析解码器供复用，同配置时保留旧实例避免并发关闭竞态
// 入参: stream 码流切片, maxBytes 预算上限, workers 解码并发度, decoder 已打开解码器, info 元信息, lossless 是否无损, maxBits 最大位深
// 返回: bool 是否已接管解码器所有权
func (s *jxlDecoderSlot) storeLossless(stream []byte, maxBytes int64, workers int, decoder *jxlgo.Decoder, info jxlgo.Info, lossless bool, maxBits int) bool {
	if s == nil || len(stream) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.decoder != nil && s.matchStream(stream) && s.maxBytes == maxBytes && s.workers == workers {
		if !s.infoKnown {
			s.infoKnown = true
			s.info = info
		}
		s.losslessKnown = true
		s.lossless = lossless
		s.maxBits = maxBits
		return s.decoder == decoder
	}
	s.stream = stream
	s.maxBytes = maxBytes
	s.workers = workers
	s.infoKnown = true
	s.info = info
	s.losslessKnown = true
	s.lossless = lossless
	s.maxBits = maxBits
	s.decoder = decoder
	return decoder != nil
}
