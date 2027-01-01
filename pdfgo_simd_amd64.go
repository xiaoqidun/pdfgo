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
// 入参: dst 目标4字节行首指针, src 源4字节行首指针, n 像素数, rCol 红通道预乘列, gCol 绿通道预乘列, bCol 蓝通道预乘列, bits8 位桶索引表, thresh8 编码阈值表, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowNRGBA8SSE2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowRGB8SSE2 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换RGB8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源3字节行首指针, n 像素数, rCol 红通道预乘列, gCol 绿通道预乘列, bCol 蓝通道预乘列, bits8 位桶索引表, thresh8 编码阈值表, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowRGB8SSE2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowRGBToNRGBA8SSE2 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换RGB8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源3字节行首指针, n 像素数, rCol 红通道预乘列, gCol 绿通道预乘列, bCol 蓝通道预乘列, bits8 位桶索引表, thresh8 编码阈值表, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowRGBToNRGBA8SSE2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowNRGBAToRGB8SSE2 使用SSE2无分支预乘矩阵列与IEEE-754位索引批量转换NRGBA8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源4字节行首指针, n 像素数, rCol 红通道预乘列, gCol 绿通道预乘列, bCol 蓝通道预乘列, bits8 位桶索引表, thresh8 编码阈值表, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowNRGBAToRGB8SSE2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float64, bits8 *[srgbBitBuckets + 1]uint8, thresh8 *[256]float64, srcXOR uint64)

// iccMatrixRowNRGBA8AVX2 使用AVX2与FMA按4像素全算术多项式内核转换NRGBA8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源4字节行首指针, n 像素数, rCol 红通道单精度列, gCol 绿通道单精度列, bCol 蓝通道单精度列, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowNRGBA8AVX2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowRGB8AVX2 使用AVX2与FMA按4像素全算术多项式内核转换RGB8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源3字节行首指针, n 像素数, rCol 红通道单精度列, gCol 绿通道单精度列, bCol 蓝通道单精度列, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowRGB8AVX2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowRGBToNRGBA8AVX2 使用AVX2与FMA按4像素全算术多项式内核转换RGB8行至不透明sRGB NRGBA8行
// 入参: dst 目标4字节行首指针, src 源3字节行首指针, n 像素数, rCol 红通道单精度列, gCol 绿通道单精度列, bCol 蓝通道单精度列, srcXOR 源反相掩码
//
//go:noescape
func iccMatrixRowRGBToNRGBA8AVX2(dst, src *byte, n int, rCol, gCol, bCol *[256][4]float32, srcXOR uint64)

// iccMatrixRowNRGBAToRGB8AVX2 使用AVX2与FMA按4像素全算术多项式内核转换NRGBA8行至sRGB RGB8行
// 入参: dst 目标3字节行首指针, src 源4字节行首指针, n 像素数, rCol 红通道单精度列, gCol 绿通道单精度列, bCol 蓝通道单精度列, srcXOR 源反相掩码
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

// ycbcr444RowToNRGBA8SIMD 使用AVX2按8像素步进批量转换4:4:4/4:4:0行至不透明NRGBA8行
// 入参: dst 目标NRGBA8行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, count 像素数
// 返回: int 已转换像素数
func ycbcr444RowToNRGBA8SIMD(dst, yRow, cbRow, crRow []byte, count int) int {
	if !cpuHasICCSIMD || count < 8 {
		return 0
	}
	n := count &^ 7
	if len(dst)>>2 < n || len(yRow) < n || len(cbRow) < n || len(crRow) < n {
		return 0
	}
	ycbcr444RowToNRGBA8AVX2(&dst[0], &yRow[0], &cbRow[0], &crRow[0], n)
	return n
}

// ycbcr42xRowToNRGBA8SIMD 使用AVX2按8色度对(16像素)步进批量转换4:2:0/4:2:2行至不透明NRGBA8行
// 入参: dst 目标NRGBA8行, yRow 亮度行, cbRow 蓝差行, crRow 红差行, pairs 色度对数
// 返回: int 已转换色度对数
func ycbcr42xRowToNRGBA8SIMD(dst, yRow, cbRow, crRow []byte, pairs int) int {
	if !cpuHasICCSIMD || pairs < 8 {
		return 0
	}
	n := pairs &^ 7
	if len(dst)>>3 < n || len(yRow)>>1 < n || len(cbRow) < n || len(crRow) < n {
		return 0
	}
	ycbcr42xRowToNRGBA8AVX2(&dst[0], &yRow[0], &cbRow[0], &crRow[0], n)
	return n
}

// ycbcr444RowToNRGBA8AVX2 使用AVX2批量将4:4:4/4:4:0 YCbCr行转为与color.YCbCrToRGB逐bit一致的NRGBA8行
// 入参: dst 目标NRGBA8行首指针, yRow 亮度行首指针, cbRow 蓝差行首指针, crRow 红差行首指针, count 像素数
//
//go:noescape
func ycbcr444RowToNRGBA8AVX2(dst, yRow, cbRow, crRow *byte, count int)

// ycbcr42xRowToNRGBA8AVX2 使用AVX2批量将4:2:0/4:2:2 YCbCr行转为与color.YCbCrToRGB逐bit一致的NRGBA8行
// 入参: dst 目标NRGBA8行首指针, yRow 亮度行首指针, cbRow 蓝差行首指针, crRow 红差行首指针, pairs 色度对数
//
//go:noescape
func ycbcr42xRowToNRGBA8AVX2(dst, yRow, cbRow, crRow *byte, pairs int)
