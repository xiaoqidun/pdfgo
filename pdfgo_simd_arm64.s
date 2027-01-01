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

//go:build arm64 && !purego

#include "textflag.h"

#define FADD_4S(vd, vn, vm)   WORD $(0x4E20D400 | ((vm)<<16) | ((vn)<<5) | (vd))
#define FSUB_4S(vd, vn, vm)   WORD $(0x4EA0D400 | ((vm)<<16) | ((vn)<<5) | (vd))
#define FMUL_4S(vd, vn, vm)   WORD $(0x6E20DC00 | ((vm)<<16) | ((vn)<<5) | (vd))
#define FMLA_4S(vd, vn, vm)   WORD $(0x4E20CC00 | ((vm)<<16) | ((vn)<<5) | (vd))
#define FMAXNM_4S(vd, vn, vm) WORD $(0x4E20C400 | ((vm)<<16) | ((vn)<<5) | (vd))
#define FMINNM_4S(vd, vn, vm) WORD $(0x4EA0C400 | ((vm)<<16) | ((vn)<<5) | (vd))
#define FSQRT_4S(vd, vn)      WORD $(0x6EA1F800 | ((vn)<<5) | (vd))
#define FCMGE_4S(vd, vn, vm)  WORD $(0x6E20E400 | ((vm)<<16) | ((vn)<<5) | (vd))
#define FCMGT_4S(vd, vn, vm)  WORD $(0x6EA0E400 | ((vm)<<16) | ((vn)<<5) | (vd))
#define FCVTZS_4S(vd, vn)     WORD $(0x4EA1B800 | ((vn)<<5) | (vd))
#define FMUL_4S_E(vd, vn, vm, idx) WORD $(0x4F809000 | (((idx)&1)<<21) | ((vm)<<16) | ((((idx)>>1)&1)<<11) | ((vn)<<5) | (vd))
#define FMLA_4S_E(vd, vn, vm, idx) WORD $(0x4F801000 | (((idx)&1)<<21) | ((vm)<<16) | ((((idx)>>1)&1)<<11) | ((vn)<<5) | (vd))
#define UQXTN_4H(vd, vn)      WORD $(0x2E614800 | ((vn)<<5) | (vd))
#define UQXTN2_8H(vd, vn)     WORD $(0x6E614800 | ((vn)<<5) | (vd))
#define UQXTN_8B(vd, vn)      WORD $(0x2E214800 | ((vn)<<5) | (vd))
#define UQXTN2_16B(vd, vn)    WORD $(0x6E214800 | ((vn)<<5) | (vd))
#define BSL_16B(vd, vn, vm)   WORD $(0x6E601C00 | ((vm)<<16) | ((vn)<<5) | (vd))
#define TBL_16B(vd, vn, vm)   WORD $(0x4E000000 | ((vm)<<16) | ((vn)<<5) | (vd))
#define INS_S3_S3(vd, vn)     WORD $(0x6E1C6400 | ((vn)<<5) | (vd))

DATA srgbConstBlockN<>+0(SB)/4, $0x3f800000
DATA srgbConstBlockN<>+4(SB)/4, $0x3f800000
DATA srgbConstBlockN<>+8(SB)/4, $0x3f800000
DATA srgbConstBlockN<>+12(SB)/4, $0x3f800000
DATA srgbConstBlockN<>+16(SB)/4, $0x3b4d2e1c
DATA srgbConstBlockN<>+20(SB)/4, $0x3b4d2e1c
DATA srgbConstBlockN<>+24(SB)/4, $0x3b4d2e1c
DATA srgbConstBlockN<>+28(SB)/4, $0x3b4d2e1c
DATA srgbConstBlockN<>+32(SB)/4, $0x454de99a
DATA srgbConstBlockN<>+36(SB)/4, $0x454de99a
DATA srgbConstBlockN<>+40(SB)/4, $0x454de99a
DATA srgbConstBlockN<>+44(SB)/4, $0x454de99a
DATA srgbConstBlockN<>+48(SB)/4, $0x3f000000
DATA srgbConstBlockN<>+52(SB)/4, $0x3f000000
DATA srgbConstBlockN<>+56(SB)/4, $0x3f000000
DATA srgbConstBlockN<>+60(SB)/4, $0x3f000000
DATA srgbConstBlockN<>+64(SB)/4, $0xc16bbc34
DATA srgbConstBlockN<>+68(SB)/4, $0xc16bbc34
DATA srgbConstBlockN<>+72(SB)/4, $0xc16bbc34
DATA srgbConstBlockN<>+76(SB)/4, $0xc16bbc34
DATA srgbConstBlockN<>+80(SB)/4, $0x4210cc24
DATA srgbConstBlockN<>+84(SB)/4, $0x4210cc24
DATA srgbConstBlockN<>+88(SB)/4, $0x4210cc24
DATA srgbConstBlockN<>+92(SB)/4, $0x4210cc24
DATA srgbConstBlockN<>+96(SB)/4, $0x43acb540
DATA srgbConstBlockN<>+100(SB)/4, $0x43acb540
DATA srgbConstBlockN<>+104(SB)/4, $0x43acb540
DATA srgbConstBlockN<>+108(SB)/4, $0x43acb540
DATA srgbConstBlockN<>+112(SB)/4, $0xc3527248
DATA srgbConstBlockN<>+116(SB)/4, $0xc3527248
DATA srgbConstBlockN<>+120(SB)/4, $0xc3527248
DATA srgbConstBlockN<>+124(SB)/4, $0xc3527248
DATA srgbConstBlockN<>+128(SB)/4, $0x431e5b07
DATA srgbConstBlockN<>+132(SB)/4, $0x431e5b07
DATA srgbConstBlockN<>+136(SB)/4, $0x431e5b07
DATA srgbConstBlockN<>+140(SB)/4, $0x431e5b07
DATA srgbConstBlockN<>+144(SB)/4, $0xc29610f9
DATA srgbConstBlockN<>+148(SB)/4, $0xc29610f9
DATA srgbConstBlockN<>+152(SB)/4, $0xc29610f9
DATA srgbConstBlockN<>+156(SB)/4, $0xc29610f9
DATA srgbConstBlockN<>+160(SB)/4, $0x417be040
DATA srgbConstBlockN<>+164(SB)/4, $0x417be040
DATA srgbConstBlockN<>+168(SB)/4, $0x417be040
DATA srgbConstBlockN<>+172(SB)/4, $0x417be040
GLOBL srgbConstBlockN<>(SB), (RODATA|NOPTR), $176

DATA rgbPack4MaskN<>+0(SB)/4, $0x04020100
DATA rgbPack4MaskN<>+4(SB)/4, $0x09080605
DATA rgbPack4MaskN<>+8(SB)/4, $0x0e0d0c0a
DATA rgbPack4MaskN<>+12(SB)/4, $0xffffffff
GLOBL rgbPack4MaskN<>(SB), (RODATA|NOPTR), $16

DATA rgbPack2MaskN<>+0(SB)/4, $0x04020100
DATA rgbPack2MaskN<>+4(SB)/4, $0xffff0605
DATA rgbPack2MaskN<>+8(SB)/4, $0xffffffff
DATA rgbPack2MaskN<>+12(SB)/4, $0xffffffff
GLOBL rgbPack2MaskN<>(SB), (RODATA|NOPTR), $16

DATA labShuffleMaskN<>+0(SB)/4, $0x07060504
DATA labShuffleMaskN<>+4(SB)/4, $0x03020100
DATA labShuffleMaskN<>+8(SB)/4, $0x0b0a0908
DATA labShuffleMaskN<>+12(SB)/4, $0x0f0e0d0c
GLOBL labShuffleMaskN<>(SB), (RODATA|NOPTR), $16

#define LOAD_SRGB_CONSTS(reg) \
	VEOR V20.B16, V20.B16, V20.B16; \
	MOVD $srgbConstBlockN<>(SB), reg; \
	VLD1.P 64(reg), [V21.S4, V22.S4, V23.S4, V24.S4]; \
	VLD1.P 64(reg), [V25.S4, V26.S4, V27.S4, V28.S4]; \
	VLD1 (reg), [V29.S4, V30.S4, V31.S4]

#define SRGB_ENCODE_4PIX() \
	FMAXNM_4S(0, 0, 20); \
	FMAXNM_4S(1, 1, 20); \
	FMAXNM_4S(2, 2, 20); \
	FMAXNM_4S(3, 3, 20); \
	FMINNM_4S(0, 0, 21); \
	FMINNM_4S(1, 1, 21); \
	FMINNM_4S(2, 2, 21); \
	FMINNM_4S(3, 3, 21); \
	FSQRT_4S(4, 0); \
	FSQRT_4S(5, 1); \
	FSQRT_4S(6, 2); \
	FSQRT_4S(7, 3); \
	FSQRT_4S(4, 4); \
	FSQRT_4S(5, 5); \
	FSQRT_4S(6, 6); \
	FSQRT_4S(7, 7); \
	VMOV V30.B16, V8.B16; \
	VMOV V30.B16, V9.B16; \
	VMOV V30.B16, V10.B16; \
	VMOV V30.B16, V11.B16; \
	FMLA_4S(8, 31, 4); \
	FMLA_4S(9, 31, 5); \
	FMLA_4S(10, 31, 6); \
	FMLA_4S(11, 31, 7); \
	VMOV V29.B16, V12.B16; \
	VMOV V29.B16, V13.B16; \
	VMOV V29.B16, V14.B16; \
	VMOV V29.B16, V15.B16; \
	FMLA_4S(12, 8, 4); \
	FMLA_4S(13, 9, 5); \
	FMLA_4S(14, 10, 6); \
	FMLA_4S(15, 11, 7); \
	VMOV V28.B16, V8.B16; \
	VMOV V28.B16, V9.B16; \
	VMOV V28.B16, V10.B16; \
	VMOV V28.B16, V11.B16; \
	FMLA_4S(8, 12, 4); \
	FMLA_4S(9, 13, 5); \
	FMLA_4S(10, 14, 6); \
	FMLA_4S(11, 15, 7); \
	VMOV V27.B16, V12.B16; \
	VMOV V27.B16, V13.B16; \
	VMOV V27.B16, V14.B16; \
	VMOV V27.B16, V15.B16; \
	FMLA_4S(12, 8, 4); \
	FMLA_4S(13, 9, 5); \
	FMLA_4S(14, 10, 6); \
	FMLA_4S(15, 11, 7); \
	VMOV V26.B16, V8.B16; \
	VMOV V26.B16, V9.B16; \
	VMOV V26.B16, V10.B16; \
	VMOV V26.B16, V11.B16; \
	FMLA_4S(8, 12, 4); \
	FMLA_4S(9, 13, 5); \
	FMLA_4S(10, 14, 6); \
	FMLA_4S(11, 15, 7); \
	VMOV V25.B16, V12.B16; \
	VMOV V25.B16, V13.B16; \
	VMOV V25.B16, V14.B16; \
	VMOV V25.B16, V15.B16; \
	FMLA_4S(12, 8, 4); \
	FMLA_4S(13, 9, 5); \
	FMLA_4S(14, 10, 6); \
	FMLA_4S(15, 11, 7); \
	VMOV V24.B16, V8.B16; \
	VMOV V24.B16, V9.B16; \
	VMOV V24.B16, V10.B16; \
	VMOV V24.B16, V11.B16; \
	FMLA_4S(8, 0, 23); \
	FMLA_4S(9, 1, 23); \
	FMLA_4S(10, 2, 23); \
	FMLA_4S(11, 3, 23); \
	FCMGE_4S(16, 22, 0); \
	FCMGE_4S(17, 22, 1); \
	FCMGE_4S(18, 22, 2); \
	FCMGE_4S(19, 22, 3); \
	BSL_16B(16, 8, 12); \
	BSL_16B(17, 9, 13); \
	BSL_16B(18, 10, 14); \
	BSL_16B(19, 11, 15); \
	FCVTZS_4S(0, 16); \
	FCVTZS_4S(1, 17); \
	FCVTZS_4S(2, 18); \
	FCVTZS_4S(3, 19); \
	UQXTN_4H(0, 0); \
	UQXTN2_8H(0, 1); \
	UQXTN_4H(2, 2); \
	UQXTN2_8H(2, 3); \
	UQXTN_8B(0, 0); \
	UQXTN2_16B(0, 2)

#define SRGB_ENCODE_2PIX() \
	FMAXNM_4S(0, 0, 20); \
	FMAXNM_4S(1, 1, 20); \
	FMINNM_4S(0, 0, 21); \
	FMINNM_4S(1, 1, 21); \
	INS_S3_S3(0, 21); \
	INS_S3_S3(1, 21); \
	FSQRT_4S(4, 0); \
	FSQRT_4S(5, 1); \
	FSQRT_4S(4, 4); \
	FSQRT_4S(5, 5); \
	VMOV V30.B16, V6.B16; \
	VMOV V30.B16, V7.B16; \
	FMLA_4S(6, 31, 4); \
	FMLA_4S(7, 31, 5); \
	VMOV V29.B16, V8.B16; \
	VMOV V29.B16, V9.B16; \
	FMLA_4S(8, 6, 4); \
	FMLA_4S(9, 7, 5); \
	VMOV V28.B16, V6.B16; \
	VMOV V28.B16, V7.B16; \
	FMLA_4S(6, 8, 4); \
	FMLA_4S(7, 9, 5); \
	VMOV V27.B16, V8.B16; \
	VMOV V27.B16, V9.B16; \
	FMLA_4S(8, 6, 4); \
	FMLA_4S(9, 7, 5); \
	VMOV V26.B16, V6.B16; \
	VMOV V26.B16, V7.B16; \
	FMLA_4S(6, 8, 4); \
	FMLA_4S(7, 9, 5); \
	VMOV V25.B16, V8.B16; \
	VMOV V25.B16, V9.B16; \
	FMLA_4S(8, 6, 4); \
	FMLA_4S(9, 7, 5); \
	VMOV V24.B16, V6.B16; \
	VMOV V24.B16, V7.B16; \
	FMLA_4S(6, 0, 23); \
	FMLA_4S(7, 1, 23); \
	FCMGE_4S(10, 22, 0); \
	FCMGE_4S(11, 22, 1); \
	BSL_16B(10, 6, 8); \
	BSL_16B(11, 7, 9); \
	FCVTZS_4S(0, 10); \
	FCVTZS_4S(1, 11); \
	UQXTN_4H(0, 0); \
	UQXTN2_8H(0, 1); \
	UQXTN_8B(0, 0)

#define SRGB_ENCODE_1PIX_CLUT() \
	FMAXNM_4S(0, 0, 20); \
	FMINNM_4S(0, 0, 21); \
	INS_S3_S3(0, 21); \
	FSQRT_4S(4, 0); \
	FSQRT_4S(4, 4); \
	VMOV V30.B16, V6.B16; \
	FMLA_4S(6, 31, 4); \
	VMOV V29.B16, V8.B16; \
	FMLA_4S(8, 6, 4); \
	VMOV V28.B16, V6.B16; \
	FMLA_4S(6, 8, 4); \
	VMOV V27.B16, V8.B16; \
	FMLA_4S(8, 6, 4); \
	VMOV V26.B16, V6.B16; \
	FMLA_4S(6, 8, 4); \
	VMOV V25.B16, V8.B16; \
	FMLA_4S(8, 6, 4); \
	VMOV V24.B16, V6.B16; \
	FMLA_4S(6, 0, 23); \
	FCMGE_4S(10, 22, 0); \
	BSL_16B(10, 6, 8); \
	FCVTZS_4S(0, 10); \
	UQXTN_4H(0, 0); \
	UQXTN_8B(0, 0)

#define SRGB_ENCODE_1PIX_MAT() \
	FMAXNM_4S(0, 0, 20); \
	FMINNM_4S(0, 0, 21); \
	FSQRT_4S(4, 0); \
	FSQRT_4S(4, 4); \
	VMOV V30.B16, V6.B16; \
	FMLA_4S(6, 31, 4); \
	VMOV V29.B16, V8.B16; \
	FMLA_4S(8, 6, 4); \
	VMOV V28.B16, V6.B16; \
	FMLA_4S(6, 8, 4); \
	VMOV V27.B16, V8.B16; \
	FMLA_4S(8, 6, 4); \
	VMOV V26.B16, V6.B16; \
	FMLA_4S(6, 8, 4); \
	VMOV V25.B16, V8.B16; \
	FMLA_4S(8, 6, 4); \
	VMOV V24.B16, V6.B16; \
	FMLA_4S(6, 0, 23); \
	FCMGE_4S(10, 22, 0); \
	BSL_16B(10, 6, 8); \
	FCVTZS_4S(0, 10); \
	UQXTN_4H(0, 0); \
	UQXTN_8B(0, 0)

#define LOAD_MAT_PIX(offR, offG, offB, vreg, vd) \
	MOVBU offR(R1), R7; \
	MOVBU offG(R1), R8; \
	MOVBU offB(R1), R9; \
	EOR R6, R7, R7; \
	EOR R6, R8, R8; \
	EOR R6, R9, R9; \
	ADD R7<<4, R3, R10; \
	ADD R8<<4, R4, R11; \
	ADD R9<<4, R5, R12; \
	VLD1 (R10), [vreg.S4]; \
	VLD1 (R11), [V16.S4]; \
	VLD1 (R12), [V17.S4]; \
	FADD_4S(vd, vd, 16); \
	FADD_4S(vd, vd, 17)

#define CLUT4D_INTERP(keyReg, outV) \
	AND $0xff, keyReg, R21; \
	ADD R21<<2, R8, R22; \
	MOVW (R22), R23; \
	ADD R21<<2, R9, R22; \
	VLD1R (R22), [V6.S4]; \
	LSR $8, keyReg, R21; \
	AND $0xff, R21, R21; \
	ADD $1024, R8, R22; \
	ADD R21<<2, R22, R22; \
	MOVW (R22), R24; \
	ADD R24, R23, R23; \
	ADD $1024, R9, R22; \
	ADD R21<<2, R22, R22; \
	VLD1R (R22), [V7.S4]; \
	LSR $16, keyReg, R21; \
	AND $0xff, R21, R21; \
	ADD $2048, R8, R22; \
	ADD R21<<2, R22, R22; \
	MOVW (R22), R24; \
	ADD R24, R23, R23; \
	ADD $2048, R9, R22; \
	ADD R21<<2, R22, R22; \
	VLD1R (R22), [V8.S4]; \
	LSR $24, keyReg, R21; \
	ADD $3072, R8, R22; \
	ADD R21<<2, R22, R22; \
	MOVW (R22), R24; \
	ADD R24, R23, R23; \
	ADD $3072, R9, R22; \
	ADD R21<<2, R22, R22; \
	VLD1R (R22), [V9.S4]; \
	ADD R23<<2, R7, R21; \
	ADD R12, R21, R22; \
	VLD1 (R21), [V0.S4, V1.S4]; \
	FSUB_4S(1, 1, 0); \
	FMLA_4S(0, 1, 9); \
	ADD R14, R21, R23; \
	VLD1 (R23), [V1.S4, V2.S4]; \
	FSUB_4S(2, 2, 1); \
	FMLA_4S(1, 2, 9); \
	FSUB_4S(1, 1, 0); \
	FMLA_4S(0, 1, 8); \
	ADD R13, R21, R21; \
	VLD1 (R21), [V2.S4, V3.S4]; \
	FSUB_4S(3, 3, 2); \
	FMLA_4S(2, 3, 9); \
	ADD R14, R21, R23; \
	VLD1 (R23), [V3.S4, V4.S4]; \
	FSUB_4S(4, 4, 3); \
	FMLA_4S(3, 4, 9); \
	FSUB_4S(3, 3, 2); \
	FMLA_4S(2, 3, 8); \
	FSUB_4S(2, 2, 0); \
	FMLA_4S(0, 2, 7); \
	VLD1 (R22), [V1.S4, V2.S4]; \
	FSUB_4S(2, 2, 1); \
	FMLA_4S(1, 2, 9); \
	ADD R14, R22, R23; \
	VLD1 (R23), [V2.S4, V3.S4]; \
	FSUB_4S(3, 3, 2); \
	FMLA_4S(2, 3, 9); \
	FSUB_4S(2, 2, 1); \
	FMLA_4S(1, 2, 8); \
	ADD R13, R22, R22; \
	VLD1 (R22), [V2.S4, V3.S4]; \
	FSUB_4S(3, 3, 2); \
	FMLA_4S(2, 3, 9); \
	ADD R14, R22, R23; \
	VLD1 (R23), [V3.S4, V4.S4]; \
	FSUB_4S(4, 4, 3); \
	FMLA_4S(3, 4, 9); \
	FSUB_4S(3, 3, 2); \
	FMLA_4S(2, 3, 8); \
	FSUB_4S(2, 2, 1); \
	FMLA_4S(1, 2, 7); \
	FSUB_4S(1, 1, 0); \
	FMLA_4S(0, 1, 6); \
	VMOV V0.B16, outV.B16

#define CLUT3D_INTERP(keyReg, outV) \
	AND $0xff, keyReg, R21; \
	ADD R21<<2, R8, R22; \
	MOVW (R22), R23; \
	ADD R21<<2, R9, R22; \
	VLD1R (R22), [V6.S4]; \
	LSR $8, keyReg, R21; \
	AND $0xff, R21, R21; \
	ADD $1024, R8, R22; \
	ADD R21<<2, R22, R22; \
	MOVW (R22), R24; \
	ADD R24, R23, R23; \
	ADD $1024, R9, R22; \
	ADD R21<<2, R22, R22; \
	VLD1R (R22), [V7.S4]; \
	LSR $16, keyReg, R21; \
	AND $0xff, R21, R21; \
	ADD $2048, R8, R22; \
	ADD R21<<2, R22, R22; \
	MOVW (R22), R24; \
	ADD R24, R23, R23; \
	ADD $2048, R9, R22; \
	ADD R21<<2, R22, R22; \
	VLD1R (R22), [V8.S4]; \
	ADD R23<<2, R7, R21; \
	VLD1 (R21), [V0.S4, V1.S4]; \
	FSUB_4S(1, 1, 0); \
	FMLA_4S(0, 1, 8); \
	ADD R13, R21, R22; \
	VLD1 (R22), [V1.S4, V2.S4]; \
	FSUB_4S(2, 2, 1); \
	FMLA_4S(1, 2, 8); \
	FSUB_4S(1, 1, 0); \
	FMLA_4S(0, 1, 7); \
	ADD R12, R21, R21; \
	VLD1 (R21), [V1.S4, V2.S4]; \
	FSUB_4S(2, 2, 1); \
	FMLA_4S(1, 2, 8); \
	ADD R13, R21, R22; \
	VLD1 (R22), [V2.S4, V3.S4]; \
	FSUB_4S(3, 3, 2); \
	FMLA_4S(2, 3, 8); \
	FSUB_4S(2, 2, 1); \
	FMLA_4S(1, 2, 7); \
	FSUB_4S(1, 1, 0); \
	FMLA_4S(0, 1, 6); \
	VMOV V0.B16, outV.B16

#define LAB_TO_XYZ_2PIX() \
	VLD1 (R11), [V4.S4]; \
	ADD $32, R11, R21; \
	VLD1 (R21), [V12.S4]; \
	ADD $64, R11, R21; \
	VLD1 (R21), [V13.S4]; \
	MOVD $labShuffleMaskN<>(SB), R21; \
	VLD1 (R21), [V14.B16]; \
	VDUP V4.S[0], V5.S4; \
	VDUP V4.S[1], V6.S4; \
	VDUP V4.S[2], V7.S4; \
	VDUP V0.S[0], V2.S4; \
	VDUP V1.S[0], V3.S4; \
	FMINNM_4S(2, 2, 5); \
	FMINNM_4S(3, 3, 5); \
	VMOV V7.B16, V8.B16; \
	VMOV V7.B16, V9.B16; \
	FMLA_4S(8, 2, 6); \
	FMLA_4S(9, 3, 6); \
	TBL_16B(2, 0, 14); \
	TBL_16B(3, 1, 14); \
	VMOV V13.B16, V10.B16; \
	VMOV V13.B16, V11.B16; \
	FMLA_4S(10, 12, 2); \
	FMLA_4S(11, 12, 3); \
	FADD_4S(0, 8, 10); \
	FADD_4S(1, 9, 11); \
	MOVD $·labCurveConstsF32(SB), R21; \
	VLD1 (R21), [V4.S4]; \
	VDUP V4.S[0], V5.S4; \
	VDUP V4.S[1], V6.S4; \
	VDUP V4.S[2], V7.S4; \
	FMUL_4S(2, 0, 0); \
	FMUL_4S(3, 1, 1); \
	FMUL_4S(2, 2, 0); \
	FMUL_4S(3, 3, 1); \
	FSUB_4S(8, 0, 7); \
	FSUB_4S(9, 1, 7); \
	FMUL_4S(8, 8, 6); \
	FMUL_4S(9, 9, 6); \
	FCMGT_4S(10, 0, 5); \
	FCMGT_4S(11, 1, 5); \
	BSL_16B(10, 2, 8); \
	BSL_16B(11, 3, 9); \
	VMOV V10.B16, V0.B16; \
	VMOV V11.B16, V1.B16

#define LAB_TO_XYZ_1PIX() \
	VLD1 (R11), [V4.S4]; \
	ADD $32, R11, R21; \
	VLD1 (R21), [V12.S4]; \
	ADD $64, R11, R21; \
	VLD1 (R21), [V13.S4]; \
	MOVD $labShuffleMaskN<>(SB), R21; \
	VLD1 (R21), [V14.B16]; \
	VDUP V4.S[0], V5.S4; \
	VDUP V4.S[1], V6.S4; \
	VDUP V4.S[2], V7.S4; \
	VDUP V0.S[0], V2.S4; \
	FMINNM_4S(2, 2, 5); \
	VMOV V7.B16, V8.B16; \
	FMLA_4S(8, 2, 6); \
	TBL_16B(2, 0, 14); \
	VMOV V13.B16, V10.B16; \
	FMLA_4S(10, 12, 2); \
	FADD_4S(0, 8, 10); \
	MOVD $·labCurveConstsF32(SB), R21; \
	VLD1 (R21), [V4.S4]; \
	VDUP V4.S[0], V5.S4; \
	VDUP V4.S[1], V6.S4; \
	VDUP V4.S[2], V7.S4; \
	FMUL_4S(2, 0, 0); \
	FMUL_4S(2, 2, 0); \
	FSUB_4S(8, 0, 7); \
	FMUL_4S(8, 8, 6); \
	FCMGT_4S(10, 0, 5); \
	BSL_16B(10, 2, 8); \
	VMOV V10.B16, V0.B16

#define PCS_MAT_MUL_2PIX() \
	VLD1 (R10), [V12.S4]; \
	ADD $32, R10, R21; \
	VLD1 (R21), [V13.S4]; \
	ADD $64, R10, R21; \
	VLD1 (R21), [V14.S4]; \
	FMUL_4S_E(2, 12, 0, 0); \
	FMUL_4S_E(3, 12, 1, 0); \
	FMLA_4S_E(2, 13, 0, 1); \
	FMLA_4S_E(3, 13, 1, 1); \
	FMLA_4S_E(2, 14, 0, 2); \
	FMLA_4S_E(3, 14, 1, 2); \
	VMOV V2.B16, V0.B16; \
	VMOV V3.B16, V1.B16

#define PCS_MAT_MUL_1PIX() \
	VLD1 (R10), [V12.S4]; \
	ADD $32, R10, R21; \
	VLD1 (R21), [V13.S4]; \
	ADD $64, R10, R21; \
	VLD1 (R21), [V14.S4]; \
	FMUL_4S_E(2, 12, 0, 0); \
	FMLA_4S_E(2, 13, 0, 1); \
	FMLA_4S_E(2, 14, 0, 2); \
	VMOV V2.B16, V0.B16

TEXT ·iccMatrixRowNRGBA8NEON(SB), NOSPLIT, $0-56
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	CMP $0, R2
	BLE done
	MOVD rCol+24(FP), R3
	MOVD gCol+32(FP), R4
	MOVD bCol+40(FP), R5
	MOVD srcXOR+48(FP), R6
	AND $0xff, R6, R6
	LOAD_SRGB_CONSTS(R13)
	CMP $4, R2
	BLT tail
loop4:
	LOAD_MAT_PIX(0, 1, 2, V0, 0)
	LOAD_MAT_PIX(4, 5, 6, V1, 1)
	LOAD_MAT_PIX(8, 9, 10, V2, 2)
	LOAD_MAT_PIX(12, 13, 14, V3, 3)
	SRGB_ENCODE_4PIX()
	VST1.P [V0.B16], 16(R0)
	ADD $16, R1, R1
	SUB $4, R2, R2
	CMP $4, R2
	BGE loop4
	CBZ R2, done
tail:
	LOAD_MAT_PIX(0, 1, 2, V0, 0)
	SRGB_ENCODE_1PIX_MAT()
	VMOV V0.S[0], R7
	MOVW R7, 0(R0)
	ADD $4, R1, R1
	ADD $4, R0, R0
	SUBS $1, R2, R2
	BNE tail
done:
	RET

TEXT ·iccMatrixRowRGBToNRGBA8NEON(SB), NOSPLIT, $0-56
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	CMP $0, R2
	BLE done
	MOVD rCol+24(FP), R3
	MOVD gCol+32(FP), R4
	MOVD bCol+40(FP), R5
	MOVD srcXOR+48(FP), R6
	AND $0xff, R6, R6
	LOAD_SRGB_CONSTS(R13)
	CMP $4, R2
	BLT tail
loop4:
	LOAD_MAT_PIX(0, 1, 2, V0, 0)
	LOAD_MAT_PIX(3, 4, 5, V1, 1)
	LOAD_MAT_PIX(6, 7, 8, V2, 2)
	LOAD_MAT_PIX(9, 10, 11, V3, 3)
	SRGB_ENCODE_4PIX()
	VST1.P [V0.B16], 16(R0)
	ADD $12, R1, R1
	SUB $4, R2, R2
	CMP $4, R2
	BGE loop4
	CBZ R2, done
tail:
	LOAD_MAT_PIX(0, 1, 2, V0, 0)
	SRGB_ENCODE_1PIX_MAT()
	VMOV V0.S[0], R7
	MOVW R7, 0(R0)
	ADD $3, R1, R1
	ADD $4, R0, R0
	SUBS $1, R2, R2
	BNE tail
done:
	RET

TEXT ·iccMatrixRowRGB8NEON(SB), NOSPLIT, $0-56
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	CMP $0, R2
	BLE done
	MOVD rCol+24(FP), R3
	MOVD gCol+32(FP), R4
	MOVD bCol+40(FP), R5
	MOVD srcXOR+48(FP), R6
	AND $0xff, R6, R6
	LOAD_SRGB_CONSTS(R13)
	MOVD $rgbPack4MaskN<>(SB), R14
	CMP $4, R2
	BLT tail
loop4:
	LOAD_MAT_PIX(0, 1, 2, V0, 0)
	LOAD_MAT_PIX(3, 4, 5, V1, 1)
	LOAD_MAT_PIX(6, 7, 8, V2, 2)
	LOAD_MAT_PIX(9, 10, 11, V3, 3)
	SRGB_ENCODE_4PIX()
	VLD1 (R14), [V4.B16]
	TBL_16B(0, 0, 4)
	VMOV V0.D[0], R7
	VMOV V0.S[2], R8
	MOVD R7, 0(R0)
	MOVW R8, 8(R0)
	ADD $12, R1, R1
	ADD $12, R0, R0
	SUB $4, R2, R2
	CMP $4, R2
	BGE loop4
	CBZ R2, done
tail:
	LOAD_MAT_PIX(0, 1, 2, V0, 0)
	SRGB_ENCODE_1PIX_MAT()
	VMOV V0.S[0], R7
	MOVH R7, 0(R0)
	LSR $16, R7, R7
	MOVB R7, 2(R0)
	ADD $3, R1, R1
	ADD $3, R0, R0
	SUBS $1, R2, R2
	BNE tail
done:
	RET

TEXT ·iccMatrixRowNRGBAToRGB8NEON(SB), NOSPLIT, $0-56
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	CMP $0, R2
	BLE done
	MOVD rCol+24(FP), R3
	MOVD gCol+32(FP), R4
	MOVD bCol+40(FP), R5
	MOVD srcXOR+48(FP), R6
	AND $0xff, R6, R6
	LOAD_SRGB_CONSTS(R13)
	MOVD $rgbPack4MaskN<>(SB), R14
	CMP $4, R2
	BLT tail
loop4:
	LOAD_MAT_PIX(0, 1, 2, V0, 0)
	LOAD_MAT_PIX(4, 5, 6, V1, 1)
	LOAD_MAT_PIX(8, 9, 10, V2, 2)
	LOAD_MAT_PIX(12, 13, 14, V3, 3)
	SRGB_ENCODE_4PIX()
	VLD1 (R14), [V4.B16]
	TBL_16B(0, 0, 4)
	VMOV V0.D[0], R7
	VMOV V0.S[2], R8
	MOVD R7, 0(R0)
	MOVW R8, 8(R0)
	ADD $16, R1, R1
	ADD $12, R0, R0
	SUB $4, R2, R2
	CMP $4, R2
	BGE loop4
	CBZ R2, done
tail:
	LOAD_MAT_PIX(0, 1, 2, V0, 0)
	SRGB_ENCODE_1PIX_MAT()
	VMOV V0.S[0], R7
	MOVH R7, 0(R0)
	LSR $16, R7, R7
	MOVB R7, 2(R0)
	ADD $4, R1, R1
	ADD $3, R0, R0
	SUBS $1, R2, R2
	BNE tail
done:
	RET

TEXT ·iccLUT4DRowCMYKNEON(SB), NOSPLIT, $0-56
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	CMP $0, R2
	BLE done
	MOVD p+24(FP), R3
	MOVD 0(R3), R7
	MOVD 8(R3), R8
	MOVD 16(R3), R9
	MOVD 24(R3), R10
	MOVD 32(R3), R11
	MOVD 40(R3), R12
	MOVD 48(R3), R13
	MOVD 56(R3), R14
	MOVD srcXOR+32(FP), R15
	AND $0xff, R15, R15
	MOVD $0x01010101, R21
	MUL R21, R15, R15
	MOVD dstBytes+40(FP), R5
	MOVD isXYZ+48(FP), R6
	MOVD $-1, R16
	MOVD $0, R17
	LOAD_SRGB_CONSTS(R21)
	CMP $2, R2
	BLT tail1
loop2:
	MOVWU 0(R1), R19
	MOVWU 4(R1), R20
	EOR R15, R19, R19
	EOR R15, R20, R20
	CMP R16, R19
	BNE compute2
	CMP R19, R20
	BNE compute2
	CMP $4, R5
	BNE rle_rgb3
	MOVW R17, 0(R0)
	MOVW R17, 4(R0)
	ADD $8, R0, R0
	ADD $8, R1, R1
	SUB $2, R2, R2
	CMP $2, R2
	BGE loop2
	B tail_check
rle_rgb3:
	MOVH R17, 0(R0)
	MOVH R17, 3(R0)
	LSR $16, R17, R21
	MOVB R21, 2(R0)
	MOVB R21, 5(R0)
	ADD $6, R0, R0
	ADD $8, R1, R1
	SUB $2, R2, R2
	CMP $2, R2
	BGE loop2
	B tail_check
compute2:
	CLUT4D_INTERP(R19, V15)
	CLUT4D_INTERP(R20, V1)
	VMOV V15.B16, V0.B16
	CBNZ R6, pcs_xyz2
	LAB_TO_XYZ_2PIX()
pcs_xyz2:
	PCS_MAT_MUL_2PIX()
	SRGB_ENCODE_2PIX()
	MOVD R20, R16
	VMOV V0.S[1], R17
	CMP $4, R5
	BNE write2_rgb3
	VMOV V0.D[0], R21
	MOVD R21, 0(R0)
	ADD $8, R0, R0
	ADD $8, R1, R1
	SUB $2, R2, R2
	CMP $2, R2
	BGE loop2
	B tail_check
write2_rgb3:
	MOVD $rgbPack2MaskN<>(SB), R21
	VLD1 (R21), [V4.B16]
	TBL_16B(0, 0, 4)
	VMOV V0.S[0], R21
	VMOV V0.H[2], R22
	MOVW R21, 0(R0)
	MOVH R22, 4(R0)
	ADD $6, R0, R0
	ADD $8, R1, R1
	SUB $2, R2, R2
	CMP $2, R2
	BGE loop2
tail_check:
	CBZ R2, done
tail1:
	MOVWU 0(R1), R19
	EOR R15, R19, R19
	CMP R16, R19
	BNE compute1
	MOVD R17, R21
	B write1
compute1:
	CLUT4D_INTERP(R19, V0)
	CBNZ R6, pcs_xyz1
	LAB_TO_XYZ_1PIX()
pcs_xyz1:
	PCS_MAT_MUL_1PIX()
	SRGB_ENCODE_1PIX_CLUT()
	VMOV V0.S[0], R21
write1:
	CMP $4, R5
	BNE write1_rgb3
	MOVW R21, 0(R0)
	RET
write1_rgb3:
	MOVH R21, 0(R0)
	LSR $16, R21, R21
	MOVB R21, 2(R0)
done:
	RET

TEXT ·iccLUT3DRowNEON(SB), NOSPLIT, $0-64
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	CMP $0, R2
	BLE done
	MOVD p+24(FP), R3
	MOVD 0(R3), R7
	MOVD 8(R3), R8
	MOVD 16(R3), R9
	MOVD 24(R3), R10
	MOVD 32(R3), R11
	MOVD 40(R3), R12
	MOVD 48(R3), R13
	MOVD srcXOR+32(FP), R15
	AND $0xff, R15, R15
	MOVD $0x00010101, R21
	MUL R21, R15, R15
	MOVD srcBytes+40(FP), R14
	MOVD dstBytes+48(FP), R5
	MOVD isXYZ+56(FP), R6
	MOVD $-1, R16
	MOVD $0, R17
	LOAD_SRGB_CONSTS(R21)
	CMP $2, R2
	BLT tail1
loop2:
	MOVHU 0(R1), R19
	MOVBU 2(R1), R21
	ORR R21<<16, R19, R19
	EOR R15, R19, R19
	ADD R14, R1, R22
	MOVHU 0(R22), R20
	MOVBU 2(R22), R21
	ORR R21<<16, R20, R20
	EOR R15, R20, R20
	CMP R16, R19
	BNE compute2
	CMP R19, R20
	BNE compute2
	CMP $4, R5
	BNE rle_rgb3
	MOVW R17, 0(R0)
	MOVW R17, 4(R0)
	ADD $8, R0, R0
	ADD R14<<1, R1, R1
	SUB $2, R2, R2
	CMP $2, R2
	BGE loop2
	B tail_check
rle_rgb3:
	MOVH R17, 0(R0)
	MOVH R17, 3(R0)
	LSR $16, R17, R21
	MOVB R21, 2(R0)
	MOVB R21, 5(R0)
	ADD $6, R0, R0
	ADD R14<<1, R1, R1
	SUB $2, R2, R2
	CMP $2, R2
	BGE loop2
	B tail_check
compute2:
	CLUT3D_INTERP(R19, V15)
	CLUT3D_INTERP(R20, V1)
	VMOV V15.B16, V0.B16
	CBNZ R6, pcs_xyz2
	LAB_TO_XYZ_2PIX()
pcs_xyz2:
	PCS_MAT_MUL_2PIX()
	SRGB_ENCODE_2PIX()
	MOVD R20, R16
	VMOV V0.S[1], R17
	CMP $4, R5
	BNE write2_rgb3
	VMOV V0.D[0], R21
	MOVD R21, 0(R0)
	ADD $8, R0, R0
	ADD R14<<1, R1, R1
	SUB $2, R2, R2
	CMP $2, R2
	BGE loop2
	B tail_check
write2_rgb3:
	MOVD $rgbPack2MaskN<>(SB), R21
	VLD1 (R21), [V4.B16]
	TBL_16B(0, 0, 4)
	VMOV V0.S[0], R21
	VMOV V0.H[2], R22
	MOVW R21, 0(R0)
	MOVH R22, 4(R0)
	ADD $6, R0, R0
	ADD R14<<1, R1, R1
	SUB $2, R2, R2
	CMP $2, R2
	BGE loop2
tail_check:
	CBZ R2, done
tail1:
	MOVHU 0(R1), R19
	MOVBU 2(R1), R21
	ORR R21<<16, R19, R19
	EOR R15, R19, R19
	CMP R16, R19
	BNE compute1
	MOVD R17, R21
	B write1
compute1:
	CLUT3D_INTERP(R19, V0)
	CBNZ R6, pcs_xyz1
	LAB_TO_XYZ_1PIX()
pcs_xyz1:
	PCS_MAT_MUL_1PIX()
	SRGB_ENCODE_1PIX_CLUT()
	VMOV V0.S[0], R21
write1:
	CMP $4, R5
	BNE write1_rgb3
	MOVW R21, 0(R0)
	RET
write1_rgb3:
	MOVH R21, 0(R0)
	LSR $16, R21, R21
	MOVB R21, 2(R0)
done:
	RET

TEXT ·ycbcr444RowToNRGBA8NEON(SB), NOSPLIT, $0-40
	MOVD dst+0(FP), R0
	MOVD yRow+8(FP), R1
	MOVD cbRow+16(FP), R2
	MOVD crRow+24(FP), R3
	MOVD count+32(FP), R4
	MOVD $128, R5
	VDUP R5, V24.S4
	MOVD $91881, R5
	VDUP R5, V25.S4
	MOVD $-22554, R5
	VDUP R5, V26.S4
	MOVD $-46802, R5
	VDUP R5, V27.S4
	MOVD $116130, R5
	VDUP R5, V28.S4
	VEOR V29.B16, V29.B16, V29.B16
	MOVD $255, R5
	VDUP R5, V30.B16
	MOVD $65793, R5
	VDUP R5, V31.S4
ycbcr444_neon_loop:
	CMP $8, R4
	BLT ycbcr444_neon_done
	VLD1.P 8(R1), [V0.B8]
	VLD1.P 8(R2), [V1.B8]
	VLD1.P 8(R3), [V2.B8]
	VUSHLL $0, V0.B8, V0.H8
	VUSHLL $0, V1.B8, V1.H8
	VUSHLL $0, V2.B8, V2.H8
	VUSHLL $0, V0.H4, V3.S4
	VMUL V31.S4, V3.S4, V3.S4
	VUSHLL $0, V1.H4, V4.S4
	VSUB V24.S4, V4.S4, V4.S4
	VUSHLL $0, V2.H4, V5.S4
	VSUB V24.S4, V5.S4, V5.S4
	VMUL V25.S4, V5.S4, V6.S4
	VADD V3.S4, V6.S4, V6.S4
	VSSHR $16, V6.S4, V6.S4
	VCMGT V29.S4, V6.S4, V9.S4
	VAND V9.B16, V6.B16, V6.B16
	VXTN V6.S4, V16.H4
	VMUL V26.S4, V4.S4, V7.S4
	VMLA V27.S4, V5.S4, V7.S4
	VADD V3.S4, V7.S4, V7.S4
	VSSHR $16, V7.S4, V7.S4
	VCMGT V29.S4, V7.S4, V9.S4
	VAND V9.B16, V7.B16, V7.B16
	VXTN V7.S4, V17.H4
	VMUL V28.S4, V4.S4, V8.S4
	VADD V3.S4, V8.S4, V8.S4
	VSSHR $16, V8.S4, V8.S4
	VCMGT V29.S4, V8.S4, V9.S4
	VAND V9.B16, V8.B16, V8.B16
	VXTN V8.S4, V18.H4
	VUSHLL2 $0, V0.H8, V3.S4
	VMUL V31.S4, V3.S4, V3.S4
	VUSHLL2 $0, V1.H8, V4.S4
	VSUB V24.S4, V4.S4, V4.S4
	VUSHLL2 $0, V2.H8, V5.S4
	VSUB V24.S4, V5.S4, V5.S4
	VMUL V25.S4, V5.S4, V6.S4
	VADD V3.S4, V6.S4, V6.S4
	VSSHR $16, V6.S4, V6.S4
	VCMGT V29.S4, V6.S4, V9.S4
	VAND V9.B16, V6.B16, V6.B16
	VXTN2 V6.S4, V16.H8
	VMUL V26.S4, V4.S4, V7.S4
	VMLA V27.S4, V5.S4, V7.S4
	VADD V3.S4, V7.S4, V7.S4
	VSSHR $16, V7.S4, V7.S4
	VCMGT V29.S4, V7.S4, V9.S4
	VAND V9.B16, V7.B16, V7.B16
	VXTN2 V7.S4, V17.H8
	VMUL V28.S4, V4.S4, V8.S4
	VADD V3.S4, V8.S4, V8.S4
	VSSHR $16, V8.S4, V8.S4
	VCMGT V29.S4, V8.S4, V9.S4
	VAND V9.B16, V8.B16, V8.B16
	VXTN2 V8.S4, V18.H8
	VUQXTN V16.H8, V20.B8
	VUQXTN V17.H8, V21.B8
	VUQXTN V18.H8, V22.B8
	VORR V30.B16, V30.B16, V23.B16
	VST4.P [V20.B8, V21.B8, V22.B8, V23.B8], 32(R0)
	SUB $8, R4
	CBNZ R4, ycbcr444_neon_loop
ycbcr444_neon_done:
	RET

TEXT ·ycbcr42xRowToNRGBA8NEON(SB), NOSPLIT, $0-40
	MOVD dst+0(FP), R0
	MOVD yRow+8(FP), R1
	MOVD cbRow+16(FP), R2
	MOVD crRow+24(FP), R3
	MOVD pairs+32(FP), R4
	MOVD $128, R5
	VDUP R5, V24.S4
	MOVD $91881, R5
	VDUP R5, V25.S4
	MOVD $-22554, R5
	VDUP R5, V26.S4
	MOVD $-46802, R5
	VDUP R5, V27.S4
	MOVD $116130, R5
	VDUP R5, V28.S4
	VEOR V29.B16, V29.B16, V29.B16
	MOVD $255, R5
	VDUP R5, V30.B16
	MOVD $65793, R5
	VDUP R5, V31.S4
ycbcr42x_neon_loop:
	CMP $4, R4
	BLT ycbcr42x_neon_done
	MOVWU (R2), R5
	ADD $4, R2
	VMOV R5, V1.S[0]
	VUSHLL $0, V1.B8, V1.H8
	VUSHLL $0, V1.H4, V4.S4
	VSUB V24.S4, V4.S4, V4.S4
	MOVWU (R3), R5
	ADD $4, R3
	VMOV R5, V2.S[0]
	VUSHLL $0, V2.B8, V2.H8
	VUSHLL $0, V2.H4, V5.S4
	VSUB V24.S4, V5.S4, V5.S4
	VMUL V25.S4, V5.S4, V6.S4
	VMUL V26.S4, V4.S4, V7.S4
	VMLA V27.S4, V5.S4, V7.S4
	VMUL V28.S4, V4.S4, V8.S4
	VZIP1 V6.S4, V6.S4, V10.S4
	VZIP2 V6.S4, V6.S4, V11.S4
	VZIP1 V7.S4, V7.S4, V12.S4
	VZIP2 V7.S4, V7.S4, V13.S4
	VZIP1 V8.S4, V8.S4, V14.S4
	VZIP2 V8.S4, V8.S4, V15.S4
	VLD1.P 8(R1), [V0.B8]
	VUSHLL $0, V0.B8, V0.H8
	VUSHLL $0, V0.H4, V3.S4
	VMUL V31.S4, V3.S4, V3.S4
	VADD V10.S4, V3.S4, V6.S4
	VSSHR $16, V6.S4, V6.S4
	VCMGT V29.S4, V6.S4, V9.S4
	VAND V9.B16, V6.B16, V6.B16
	VXTN V6.S4, V16.H4
	VADD V12.S4, V3.S4, V7.S4
	VSSHR $16, V7.S4, V7.S4
	VCMGT V29.S4, V7.S4, V9.S4
	VAND V9.B16, V7.B16, V7.B16
	VXTN V7.S4, V17.H4
	VADD V14.S4, V3.S4, V8.S4
	VSSHR $16, V8.S4, V8.S4
	VCMGT V29.S4, V8.S4, V9.S4
	VAND V9.B16, V8.B16, V8.B16
	VXTN V8.S4, V18.H4
	VUSHLL2 $0, V0.H8, V3.S4
	VMUL V31.S4, V3.S4, V3.S4
	VADD V11.S4, V3.S4, V6.S4
	VSSHR $16, V6.S4, V6.S4
	VCMGT V29.S4, V6.S4, V9.S4
	VAND V9.B16, V6.B16, V6.B16
	VXTN2 V6.S4, V16.H8
	VADD V13.S4, V3.S4, V7.S4
	VSSHR $16, V7.S4, V7.S4
	VCMGT V29.S4, V7.S4, V9.S4
	VAND V9.B16, V7.B16, V7.B16
	VXTN2 V7.S4, V17.H8
	VADD V15.S4, V3.S4, V8.S4
	VSSHR $16, V8.S4, V8.S4
	VCMGT V29.S4, V8.S4, V9.S4
	VAND V9.B16, V8.B16, V8.B16
	VXTN2 V8.S4, V18.H8
	VUQXTN V16.H8, V20.B8
	VUQXTN V17.H8, V21.B8
	VUQXTN V18.H8, V22.B8
	VORR V30.B16, V30.B16, V23.B16
	VST4.P [V20.B8, V21.B8, V22.B8, V23.B8], 32(R0)
	SUB $4, R4
	CBNZ R4, ycbcr42x_neon_loop
ycbcr42x_neon_done:
	RET
