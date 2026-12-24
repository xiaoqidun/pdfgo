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

//go:build arm64 && !purego

package pdfgo

// cpuHasICCSIMD 在ARM64平台恒为true，原生支持NEON与FMA指令集
const cpuHasICCSIMD = true

// labCurveConstsF32 保存CIELAB逆变换单精度曲线阈值、斜率与偏移常量供NEON汇编共享
var labCurveConstsF32 = [4]float32{
	6.0 / 29.0,
	3 * (6.0 / 29.0) * (6.0 / 29.0),
	4.0 / 29.0,
	0,
}

// iccLUTAsmParams 打包3D/4D CLUT汇编内核所需的只读表指针与字节步长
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

// iccMatrixRowNRGBA8 调用ARM64 NEON内核转换NRGBA8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源4字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowNRGBA8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	iccMatrixRowNRGBA8NEON(dst, src, n, &f.rColF32, &f.gColF32, &f.bColF32, srcXOR)
}

// iccMatrixRowRGB8 调用ARM64 NEON内核转换RGB8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源3字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowRGB8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	iccMatrixRowRGB8NEON(dst, src, n, &f.rColF32, &f.gColF32, &f.bColF32, srcXOR)
}

// iccMatrixRowRGBToNRGBA8 调用ARM64 NEON内核转换RGB8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源3字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowRGBToNRGBA8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	iccMatrixRowRGBToNRGBA8NEON(dst, src, n, &f.rColF32, &f.gColF32, &f.bColF32, srcXOR)
}

// iccMatrixRowNRGBAToRGB8 调用ARM64 NEON内核转换NRGBA8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源4字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowNRGBAToRGB8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	iccMatrixRowNRGBAToRGB8NEON(dst, src, n, &f.rColF32, &f.gColF32, &f.bColF32, srcXOR)
}

// iccLUT4DRowCMYK 调用ARM64 NEON内核执行4D CMYK查找表行转换
// 入参: dst 目标行首指针, src 源4字节CMYK行首指针, n 像素数, p 参数结构体指针, srcXOR 源反相掩码, dstBytes 每输出像素字节数(3或4), isXYZ PCS是否为XYZ(0=Lab,1=XYZ)
func iccLUT4DRowCMYK(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, dstBytes, isXYZ int) {
	iccLUT4DRowCMYKNEON(dst, src, n, p, srcXOR, dstBytes, isXYZ)
}

// iccLUT3DRow 调用ARM64 NEON内核执行3D查找表行转换
// 入参: dst 目标行首指针, src 源行首指针, n 像素数, p 参数结构体指针, srcXOR 源反相掩码, srcBytes 源每像素字节数(3或4), dstBytes 输出每像素字节数(3或4), isXYZ PCS是否为XYZ(0=Lab,1=XYZ)
func iccLUT3DRow(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, srcBytes, dstBytes, isXYZ int) {
	iccLUT3DRowNEON(dst, src, n, p, srcXOR, srcBytes, dstBytes, isXYZ)
}

// iccMatrixRowNRGBA8NEON 使用ARM64 NEON 4像素全算术多项式内核转换NRGBA8行至不透明sRGB NRGBA8行
//
//go:noescape
func iccMatrixRowNRGBA8NEON(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowRGB8NEON 使用ARM64 NEON 4像素全算术多项式内核转换RGB8行至sRGB RGB8行
//
//go:noescape
func iccMatrixRowRGB8NEON(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowRGBToNRGBA8NEON 使用ARM64 NEON 4像素全算术多项式内核转换RGB8行至不透明sRGB NRGBA8行
//
//go:noescape
func iccMatrixRowRGBToNRGBA8NEON(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowNRGBAToRGB8NEON 使用ARM64 NEON 4像素全算术多项式内核转换NRGBA8行至sRGB RGB8行
//
//go:noescape
func iccMatrixRowNRGBAToRGB8NEON(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccLUT4DRowCMYKNEON 使用ARM64 NEON执行双像素并行4D四线性插值与无分支Lab/XYZ到8位sRGB行转换
//
//go:noescape
func iccLUT4DRowCMYKNEON(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, dstBytes, isXYZ int)

// iccLUT3DRowNEON 使用ARM64 NEON执行双像素并行3D三线性插值与无分支Lab/XYZ到8位sRGB行转换
//
//go:noescape
func iccLUT3DRowNEON(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, srcBytes, dstBytes, isXYZ int)
