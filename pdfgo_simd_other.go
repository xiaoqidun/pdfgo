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

//go:build !amd64 || purego

package pdfgo

import (
	"math"
	"unsafe"
)

// srgbEncodeLinear8Tables 使用传入的IEEE-754位索引表与阈值表将线性分量映射为8位sRGB值
// 入参: bits8 位索引表, thresh8 阈值表, v 线性颜色分量
// 返回: uint8 8位sRGB分量
func srgbEncodeLinear8Tables(bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, v float64) uint8 {
	idx := (math.Float64bits(v) - srgbBitBase) >> srgbBitShift
	if idx < srgbBitBuckets {
		q := bits8[idx]
		if v >= thresh8[q] {
			q++
		}
		return q
	}
	if v >= 1 {
		return 255
	}
	return 0
}

// iccMatrixRowNRGBA8 在非amd64或purego构建下使用预乘矩阵列批量转换NRGBA8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源4字节行首指针, n 像素数, rCol/gCol/bCol 预乘矩阵列, bits8 位索引表, thresh8 阈值表, srcXOR 源反相掩码
func iccMatrixRowNRGBA8(dst, src *byte, n int, rCol, gCol, bCol *[256][3]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice(dst, n*4)
	s := unsafe.Slice(src, n*4)
	xor := byte(srcXOR)
	for i := 0; i < n*4; i += 4 {
		rc, gc, bc := &rCol[s[i]^xor], &gCol[s[i+1]^xor], &bCol[s[i+2]^xor]
		d[i] = srgbEncodeLinear8Tables(bits8, thresh8, rc[0]+gc[0]+bc[0])
		d[i+1] = srgbEncodeLinear8Tables(bits8, thresh8, rc[1]+gc[1]+bc[1])
		d[i+2] = srgbEncodeLinear8Tables(bits8, thresh8, rc[2]+gc[2]+bc[2])
		d[i+3] = 255
	}
}

// iccMatrixRowRGB8 在非amd64或purego构建下使用预乘矩阵列批量转换RGB8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源3字节行首指针, n 像素数, rCol/gCol/bCol 预乘矩阵列, bits8 位索引表, thresh8 阈值表, srcXOR 源反相掩码
func iccMatrixRowRGB8(dst, src *byte, n int, rCol, gCol, bCol *[256][3]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice(dst, n*3)
	s := unsafe.Slice(src, n*3)
	xor := byte(srcXOR)
	for i := 0; i < n*3; i += 3 {
		rc, gc, bc := &rCol[s[i]^xor], &gCol[s[i+1]^xor], &bCol[s[i+2]^xor]
		d[i] = srgbEncodeLinear8Tables(bits8, thresh8, rc[0]+gc[0]+bc[0])
		d[i+1] = srgbEncodeLinear8Tables(bits8, thresh8, rc[1]+gc[1]+bc[1])
		d[i+2] = srgbEncodeLinear8Tables(bits8, thresh8, rc[2]+gc[2]+bc[2])
	}
}

// iccMatrixRowRGBToNRGBA8 在非amd64或purego构建下使用预乘矩阵列批量转换RGB8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源3字节行首指针, n 像素数, rCol/gCol/bCol 预乘矩阵列, bits8 位索引表, thresh8 阈值表, srcXOR 源反相掩码
func iccMatrixRowRGBToNRGBA8(dst, src *byte, n int, rCol, gCol, bCol *[256][3]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice(dst, n*4)
	s := unsafe.Slice(src, n*3)
	xor := byte(srcXOR)
	for si, di := 0, 0; si < n*3; si, di = si+3, di+4 {
		rc, gc, bc := &rCol[s[si]^xor], &gCol[s[si+1]^xor], &bCol[s[si+2]^xor]
		d[di] = srgbEncodeLinear8Tables(bits8, thresh8, rc[0]+gc[0]+bc[0])
		d[di+1] = srgbEncodeLinear8Tables(bits8, thresh8, rc[1]+gc[1]+bc[1])
		d[di+2] = srgbEncodeLinear8Tables(bits8, thresh8, rc[2]+gc[2]+bc[2])
		d[di+3] = 255
	}
}

// iccMatrixRowNRGBAToRGB8 在非amd64或purego构建下使用预乘矩阵列批量转换NRGBA8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源4字节行首指针, n 像素数, rCol/gCol/bCol 预乘矩阵列, bits8 位索引表, thresh8 阈值表, srcXOR 源反相掩码
func iccMatrixRowNRGBAToRGB8(dst, src *byte, n int, rCol, gCol, bCol *[256][3]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice(dst, n*3)
	s := unsafe.Slice(src, n*4)
	xor := byte(srcXOR)
	for si, di := 0, 0; si < n*4; si, di = si+4, di+3 {
		rc, gc, bc := &rCol[s[si]^xor], &gCol[s[si+1]^xor], &bCol[s[si+2]^xor]
		d[di] = srgbEncodeLinear8Tables(bits8, thresh8, rc[0]+gc[0]+bc[0])
		d[di+1] = srgbEncodeLinear8Tables(bits8, thresh8, rc[1]+gc[1]+bc[1])
		d[di+2] = srgbEncodeLinear8Tables(bits8, thresh8, rc[2]+gc[2]+bc[2])
	}
}
