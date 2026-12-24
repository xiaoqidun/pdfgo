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

// cpuHasICCSIMD 记录当前CPU与操作系统是否共同支持AVX2与FMA指令集
var cpuHasICCSIMD = cpuHasAVX2FMAAsm()

// labCurveConstsF32 保存CIELAB逆变换单精度曲线阈值、斜率与偏移常量供SIMD汇编共享
var labCurveConstsF32 = [3]float32{
	6.0 / 29.0,
	3 * (6.0 / 29.0) * (6.0 / 29.0),
	4.0 / 29.0,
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

// cpuHasAVX2FMAAsm 通过CPUID与XGETBV零依赖探测OS与CPU对AVX2和FMA的完整支持
// 返回: bool 是否支持AVX2与FMA
func cpuHasAVX2FMAAsm() bool

// iccMatrixRowNRGBA8 按CPU能力分发AVX2或SSE2无分支内核转换NRGBA8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源4字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowNRGBA8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	if cpuHasICCSIMD {
		iccMatrixRowNRGBA8AVX2(dst, src, n, &f.rColF32, &f.gColF32, &f.bColF32, srcXOR)
		return
	}
	enc := f.enc
	iccMatrixRowNRGBA8SSE2(dst, src, n, &f.rCol, &f.gCol, &f.bCol, &enc.bits8, &enc.thresh8, srcXOR)
}

// iccMatrixRowRGB8 按CPU能力分发AVX2或SSE2无分支内核转换RGB8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源3字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowRGB8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	if cpuHasICCSIMD {
		iccMatrixRowRGB8AVX2(dst, src, n, &f.rColF32, &f.gColF32, &f.bColF32, srcXOR)
		return
	}
	enc := f.enc
	iccMatrixRowRGB8SSE2(dst, src, n, &f.rCol, &f.gCol, &f.bCol, &enc.bits8, &enc.thresh8, srcXOR)
}

// iccMatrixRowRGBToNRGBA8 按CPU能力分发AVX2或SSE2无分支内核转换RGB8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源3字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowRGBToNRGBA8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	if cpuHasICCSIMD {
		iccMatrixRowRGBToNRGBA8AVX2(dst, src, n, &f.rColF32, &f.gColF32, &f.bColF32, srcXOR)
		return
	}
	enc := f.enc
	iccMatrixRowRGBToNRGBA8SSE2(dst, src, n, &f.rCol, &f.gCol, &f.bCol, &enc.bits8, &enc.thresh8, srcXOR)
}

// iccMatrixRowNRGBAToRGB8 按CPU能力分发AVX2或SSE2无分支内核转换NRGBA8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源4字节行首指针, n 像素数, f 预计算矩阵查表器, srcXOR 源反相掩码
func iccMatrixRowNRGBAToRGB8(dst, src *byte, n int, f *iccRGBFastLUT, srcXOR uint64) {
	if cpuHasICCSIMD {
		iccMatrixRowNRGBAToRGB8AVX2(dst, src, n, &f.rColF32, &f.gColF32, &f.bColF32, srcXOR)
		return
	}
	enc := f.enc
	iccMatrixRowNRGBAToRGB8SSE2(dst, src, n, &f.rCol, &f.gCol, &f.bCol, &enc.bits8, &enc.thresh8, srcXOR)
}

// iccLUT4DRowCMYK 调用AVX2+FMA内核执行4D CMYK查找表行转换
// 入参: dst 目标行首指针, src 源4字节CMYK行首指针, n 像素数, p 参数结构体指针, srcXOR 源反相掩码, dstBytes 每输出像素字节数(3或4), isXYZ PCS是否为XYZ(0=Lab,1=XYZ)
func iccLUT4DRowCMYK(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, dstBytes, isXYZ int) {
	iccLUT4DRowCMYKAVX2(dst, src, n, p, srcXOR, dstBytes, isXYZ)
}

// iccLUT3DRow 调用AVX2+FMA内核执行3D查找表行转换
// 入参: dst 目标行首指针, src 源行首指针, n 像素数, p 参数结构体指针, srcXOR 源反相掩码, srcBytes 源每像素字节数(3或4), dstBytes 输出每像素字节数(3或4), isXYZ PCS是否为XYZ(0=Lab,1=XYZ)
func iccLUT3DRow(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, srcBytes, dstBytes, isXYZ int) {
	iccLUT3DRowAVX2(dst, src, n, p, srcXOR, srcBytes, dstBytes, isXYZ)
}

// iccMatrixRowNRGBA8SSE2 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换NRGBA8行至不透明sRGB NRGBA8行
//
//go:noescape
func iccMatrixRowNRGBA8SSE2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowRGB8SSE2 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换RGB8行至sRGB RGB8行
//
//go:noescape
func iccMatrixRowRGB8SSE2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowRGBToNRGBA8SSE2 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换RGB8行至不透明sRGB NRGBA8行
//
//go:noescape
func iccMatrixRowRGBToNRGBA8SSE2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowNRGBAToRGB8SSE2 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换NRGBA8行至sRGB RGB8行
//
//go:noescape
func iccMatrixRowNRGBAToRGB8SSE2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowNRGBA8AVX2 使用AVX2+FMA 4像素全算术多项式内核转换NRGBA8行至不透明sRGB NRGBA8行
//
//go:noescape
func iccMatrixRowNRGBA8AVX2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowRGB8AVX2 使用AVX2+FMA 4像素全算术多项式内核转换RGB8行至sRGB RGB8行
//
//go:noescape
func iccMatrixRowRGB8AVX2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowRGBToNRGBA8AVX2 使用AVX2+FMA 4像素全算术多项式内核转换RGB8行至不透明sRGB NRGBA8行
//
//go:noescape
func iccMatrixRowRGBToNRGBA8AVX2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowNRGBAToRGB8AVX2 使用AVX2+FMA 4像素全算术多项式内核转换NRGBA8行至sRGB RGB8行
//
//go:noescape
func iccMatrixRowNRGBAToRGB8AVX2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccLUT4DRowCMYKAVX2 使用AVX2+FMA执行双像素并行4D四线性插值与无分支Lab/XYZ到8位sRGB行转换
// 入参: dst 目标行首指针, src 源4字节CMYK行首指针, n 像素数, p 参数结构体指针, srcXOR 源反相掩码, dstBytes 每输出像素字节数(3或4), isXYZ PCS是否为XYZ(0=Lab,1=XYZ)
//
//go:noescape
func iccLUT4DRowCMYKAVX2(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, dstBytes, isXYZ int)

// iccLUT3DRowAVX2 使用AVX2+FMA执行双像素并行3D三线性插值与无分支Lab/XYZ到8位sRGB行转换
// 入参: dst 目标行首指针, src 源行首指针, n 像素数, p 参数结构体指针, srcXOR 源反相掩码, srcBytes 源每像素字节数(3或4), dstBytes 输出每像素字节数(3或4), isXYZ PCS是否为XYZ(0=Lab,1=XYZ)
//
//go:noescape
func iccLUT3DRowAVX2(dst, src *byte, n int, p *iccLUTAsmParams, srcXOR uint64, srcBytes, dstBytes, isXYZ int)
