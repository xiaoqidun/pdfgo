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

//go:build amd64 && !purego

package pdfgo

// iccMatrixRowNRGBA8 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换NRGBA8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源4字节行首指针, n 像素数, rCol/gCol/bCol 预乘矩阵列, bits8 位索引表, thresh8 阈值表, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowNRGBA8(dst, src *byte, n int, rCol, gCol, bCol *[256][3]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowRGB8 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换RGB8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源3字节行首指针, n 像素数, rCol/gCol/bCol 预乘矩阵列, bits8 位索引表, thresh8 阈值表, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowRGB8(dst, src *byte, n int, rCol, gCol, bCol *[256][3]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowRGBToNRGBA8 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换RGB8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源3字节行首指针, n 像素数, rCol/gCol/bCol 预乘矩阵列, bits8 位索引表, thresh8 阈值表, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowRGBToNRGBA8(dst, src *byte, n int, rCol, gCol, bCol *[256][3]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowNRGBAToRGB8 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换NRGBA8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源4字节行首指针, n 像素数, rCol/gCol/bCol 预乘矩阵列, bits8 位索引表, thresh8 阈值表, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowNRGBAToRGB8(dst, src *byte, n int, rCol, gCol, bCol *[256][3]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)
