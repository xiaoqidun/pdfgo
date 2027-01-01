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

//go:build (!amd64 && !arm64) || purego

package pdfgo

import (
	"unsafe"
)

// cpuHasICCSIMD 在非amd64/arm64或purego构建下恒为false
const cpuHasICCSIMD = false

// iccLUTAsmParams 占位类型，保持非amd64与purego构建编译一致
type iccLUTAsmParams struct {
	values *float32
	inIdx  *[4][256]int32
	inFrac *[4][256]float32
	mat    *[24]float32
	lab    *[24]float32
	s0     int64
	s1     int64
	s2     int64
}

// iccMatrixRowNRGBA8 在非amd64或purego构建下使用预乘矩阵列批量转换NRGBA8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源4字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowNRGBA8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice(dst, n*4)
	s := unsafe.Slice(src, n*4)
	rCol, gCol, bCol, enc := &f.rCol, &f.gCol, &f.bCol, f.enc
	xor := byte(srcXOR)
	for i := 0; i < n*4; i += 4 {
		rc, gc, bc := &rCol[s[i]^xor], &gCol[s[i+1]^xor], &bCol[s[i+2]^xor]
		d[i] = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
		d[i+1] = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
		d[i+2] = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
		d[i+3] = 255
	}
}

// iccMatrixRowRGB8 在非amd64或purego构建下使用预乘矩阵列批量转换RGB8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源3字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowRGB8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice(dst, n*3)
	s := unsafe.Slice(src, n*3)
	rCol, gCol, bCol, enc := &f.rCol, &f.gCol, &f.bCol, f.enc
	xor := byte(srcXOR)
	for i := 0; i < n*3; i += 3 {
		rc, gc, bc := &rCol[s[i]^xor], &gCol[s[i+1]^xor], &bCol[s[i+2]^xor]
		d[i] = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
		d[i+1] = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
		d[i+2] = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
	}
}

// iccMatrixRowRGBToNRGBA8 在非amd64或purego构建下使用预乘矩阵列批量转换RGB8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源3字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowRGBToNRGBA8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice(dst, n*4)
	s := unsafe.Slice(src, n*3)
	rCol, gCol, bCol, enc := &f.rCol, &f.gCol, &f.bCol, f.enc
	xor := byte(srcXOR)
	for si, di := 0, 0; si < n*3; si, di = si+3, di+4 {
		rc, gc, bc := &rCol[s[si]^xor], &gCol[s[si+1]^xor], &bCol[s[si+2]^xor]
		d[di] = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
		d[di+1] = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
		d[di+2] = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
		d[di+3] = 255
	}
}

// iccMatrixRowNRGBAToRGB8 在非amd64或purego构建下使用预乘矩阵列批量转换NRGBA8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源4字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowNRGBAToRGB8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	if n <= 0 {
		return
	}
	d := unsafe.Slice(dst, n*3)
	s := unsafe.Slice(src, n*4)
	rCol, gCol, bCol, enc := &f.rCol, &f.gCol, &f.bCol, f.enc
	xor := byte(srcXOR)
	for si, di := 0, 0; si < n*4; si, di = si+4, di+3 {
		rc, gc, bc := &rCol[s[si]^xor], &gCol[s[si+1]^xor], &bCol[s[si+2]^xor]
		d[di] = srgbEncodeLinear8(enc, rc[0]+gc[0]+bc[0])
		d[di+1] = srgbEncodeLinear8(enc, rc[1]+gc[1]+bc[1])
		d[di+2] = srgbEncodeLinear8(enc, rc[2]+gc[2]+bc[2])
	}
}

// iccLUT4DRowCMYK 非amd64/arm64或purego构建占位实现，不会在cpuHasICCSIMD为false时被调用
// 入参: dst 目标行首指针, src 源4字节CMYK行首指针, n 像素数, p 参数结构体指针, srcXOR 源反相掩码, dstBytes 每输出像素字节数(3或4), isXYZ PCS是否为XYZ(0=Lab,1=XYZ)
func iccLUT4DRowCMYK(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, dstBytes, isXYZ int) {
}

// iccLUT3DRow 非amd64/arm64或purego构建占位实现，不会在cpuHasICCSIMD为false时被调用
// 入参: dst 目标行首指针, src 源行首指针, n 像素数, p 参数结构体指针, srcXOR 源反相掩码, srcBytes 源每像素字节数(3或4), dstBytes 输出每像素字节数(3或4), isXYZ PCS是否为XYZ(0=Lab,1=XYZ)
func iccLUT3DRow(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, srcBytes, dstBytes, isXYZ int) {
}

// ycbcr444RowToNRGBA8SIMD 非amd64/arm64或purego构建下返回0以走纯Go查表路径
// 入参: dst 目标NRGBA8行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, count 像素数
// 返回: int 已转换像素数，恒为0
func ycbcr444RowToNRGBA8SIMD(dst, yRow, cbRow, crRow []byte, count int) int {
	return 0
}

// ycbcr42xRowToNRGBA8SIMD 非amd64/arm64或purego构建下返回0以走纯Go查表路径
// 入参: dst 目标NRGBA8行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, pairs 色度对数
// 返回: int 已转换色度对数，恒为0
func ycbcr42xRowToNRGBA8SIMD(dst, yRow, cbRow, crRow []byte, pairs int) int {
	return 0
}
