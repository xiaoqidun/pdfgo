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
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rc4"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"sync"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// 标准PDF加密写出算法名称常量
const (
	EncryptionAES256 = "AES-256"
	EncryptionAES128 = "AES-128"
)

// defaultEncryptionPermissions 表示ISO 32000全权限允许的P字段默认值，不施加打印、复制或编辑限制
const defaultEncryptionPermissions uint32 = 0xFFFFFFFC

// ErrPassword 表示需要提供正确的PDF用户或所有者密码
var ErrPassword = errors.New("PDF password required or incorrect")

// passwordPadding 保存PDF标准安全处理器的密码填充字节
var passwordPadding = [32]byte{0x28, 0xbf, 0x4e, 0x5e, 0x4e, 0x75, 0x8a, 0x41, 0x64, 0x00, 0x4e, 0x56, 0xff, 0xfa, 0x01, 0x08, 0x2e, 0x2e, 0x00, 0xb6, 0xd0, 0x68, 0x3e, 0x80, 0x2f, 0x0c, 0xa9, 0xfe, 0x64, 0x53, 0x69, 0x7a}

// passwordUnassigned 保存RFC3454的Unicode3.2未分配字符区间
var passwordUnassigned = [][2]rune{
	{0x221, 0x221},
	{0x234, 0x24f},
	{0x2ae, 0x2af},
	{0x2ef, 0x2ff},
	{0x350, 0x35f},
	{0x370, 0x373},
	{0x376, 0x379},
	{0x37b, 0x37d},
	{0x37f, 0x383},
	{0x38b, 0x38b},
	{0x38d, 0x38d},
	{0x3a2, 0x3a2},
	{0x3cf, 0x3cf},
	{0x3f7, 0x3ff},
	{0x487, 0x487},
	{0x4cf, 0x4cf},
	{0x4f6, 0x4f7},
	{0x4fa, 0x4ff},
	{0x510, 0x530},
	{0x557, 0x558},
	{0x560, 0x560},
	{0x588, 0x588},
	{0x58b, 0x590},
	{0x5a2, 0x5a2},
	{0x5ba, 0x5ba},
	{0x5c5, 0x5cf},
	{0x5eb, 0x5ef},
	{0x5f5, 0x60b},
	{0x60d, 0x61a},
	{0x61c, 0x61e},
	{0x620, 0x620},
	{0x63b, 0x63f},
	{0x656, 0x65f},
	{0x6ee, 0x6ef},
	{0x6ff, 0x6ff},
	{0x70e, 0x70e},
	{0x72d, 0x72f},
	{0x74b, 0x77f},
	{0x7b2, 0x900},
	{0x904, 0x904},
	{0x93a, 0x93b},
	{0x94e, 0x94f},
	{0x955, 0x957},
	{0x971, 0x980},
	{0x984, 0x984},
	{0x98d, 0x98e},
	{0x991, 0x992},
	{0x9a9, 0x9a9},
	{0x9b1, 0x9b1},
	{0x9b3, 0x9b5},
	{0x9ba, 0x9bb},
	{0x9bd, 0x9bd},
	{0x9c5, 0x9c6},
	{0x9c9, 0x9ca},
	{0x9ce, 0x9d6},
	{0x9d8, 0x9db},
	{0x9de, 0x9de},
	{0x9e4, 0x9e5},
	{0x9fb, 0xa01},
	{0xa03, 0xa04},
	{0xa0b, 0xa0e},
	{0xa11, 0xa12},
	{0xa29, 0xa29},
	{0xa31, 0xa31},
	{0xa34, 0xa34},
	{0xa37, 0xa37},
	{0xa3a, 0xa3b},
	{0xa3d, 0xa3d},
	{0xa43, 0xa46},
	{0xa49, 0xa4a},
	{0xa4e, 0xa58},
	{0xa5d, 0xa5d},
	{0xa5f, 0xa65},
	{0xa75, 0xa80},
	{0xa84, 0xa84},
	{0xa8c, 0xa8c},
	{0xa8e, 0xa8e},
	{0xa92, 0xa92},
	{0xaa9, 0xaa9},
	{0xab1, 0xab1},
	{0xab4, 0xab4},
	{0xaba, 0xabb},
	{0xac6, 0xac6},
	{0xaca, 0xaca},
	{0xace, 0xacf},
	{0xad1, 0xadf},
	{0xae1, 0xae5},
	{0xaf0, 0xb00},
	{0xb04, 0xb04},
	{0xb0d, 0xb0e},
	{0xb11, 0xb12},
	{0xb29, 0xb29},
	{0xb31, 0xb31},
	{0xb34, 0xb35},
	{0xb3a, 0xb3b},
	{0xb44, 0xb46},
	{0xb49, 0xb4a},
	{0xb4e, 0xb55},
	{0xb58, 0xb5b},
	{0xb5e, 0xb5e},
	{0xb62, 0xb65},
	{0xb71, 0xb81},
	{0xb84, 0xb84},
	{0xb8b, 0xb8d},
	{0xb91, 0xb91},
	{0xb96, 0xb98},
	{0xb9b, 0xb9b},
	{0xb9d, 0xb9d},
	{0xba0, 0xba2},
	{0xba5, 0xba7},
	{0xbab, 0xbad},
	{0xbb6, 0xbb6},
	{0xbba, 0xbbd},
	{0xbc3, 0xbc5},
	{0xbc9, 0xbc9},
	{0xbce, 0xbd6},
	{0xbd8, 0xbe6},
	{0xbf3, 0xc00},
	{0xc04, 0xc04},
	{0xc0d, 0xc0d},
	{0xc11, 0xc11},
	{0xc29, 0xc29},
	{0xc34, 0xc34},
	{0xc3a, 0xc3d},
	{0xc45, 0xc45},
	{0xc49, 0xc49},
	{0xc4e, 0xc54},
	{0xc57, 0xc5f},
	{0xc62, 0xc65},
	{0xc70, 0xc81},
	{0xc84, 0xc84},
	{0xc8d, 0xc8d},
	{0xc91, 0xc91},
	{0xca9, 0xca9},
	{0xcb4, 0xcb4},
	{0xcba, 0xcbd},
	{0xcc5, 0xcc5},
	{0xcc9, 0xcc9},
	{0xcce, 0xcd4},
	{0xcd7, 0xcdd},
	{0xcdf, 0xcdf},
	{0xce2, 0xce5},
	{0xcf0, 0xd01},
	{0xd04, 0xd04},
	{0xd0d, 0xd0d},
	{0xd11, 0xd11},
	{0xd29, 0xd29},
	{0xd3a, 0xd3d},
	{0xd44, 0xd45},
	{0xd49, 0xd49},
	{0xd4e, 0xd56},
	{0xd58, 0xd5f},
	{0xd62, 0xd65},
	{0xd70, 0xd81},
	{0xd84, 0xd84},
	{0xd97, 0xd99},
	{0xdb2, 0xdb2},
	{0xdbc, 0xdbc},
	{0xdbe, 0xdbf},
	{0xdc7, 0xdc9},
	{0xdcb, 0xdce},
	{0xdd5, 0xdd5},
	{0xdd7, 0xdd7},
	{0xde0, 0xdf1},
	{0xdf5, 0xe00},
	{0xe3b, 0xe3e},
	{0xe5c, 0xe80},
	{0xe83, 0xe83},
	{0xe85, 0xe86},
	{0xe89, 0xe89},
	{0xe8b, 0xe8c},
	{0xe8e, 0xe93},
	{0xe98, 0xe98},
	{0xea0, 0xea0},
	{0xea4, 0xea4},
	{0xea6, 0xea6},
	{0xea8, 0xea9},
	{0xeac, 0xeac},
	{0xeba, 0xeba},
	{0xebe, 0xebf},
	{0xec5, 0xec5},
	{0xec7, 0xec7},
	{0xece, 0xecf},
	{0xeda, 0xedb},
	{0xede, 0xeff},
	{0xf48, 0xf48},
	{0xf6b, 0xf70},
	{0xf8c, 0xf8f},
	{0xf98, 0xf98},
	{0xfbd, 0xfbd},
	{0xfcd, 0xfce},
	{0xfd0, 0xfff},
	{0x1022, 0x1022},
	{0x1028, 0x1028},
	{0x102b, 0x102b},
	{0x1033, 0x1035},
	{0x103a, 0x103f},
	{0x105a, 0x109f},
	{0x10c6, 0x10cf},
	{0x10f9, 0x10fa},
	{0x10fc, 0x10ff},
	{0x115a, 0x115e},
	{0x11a3, 0x11a7},
	{0x11fa, 0x11ff},
	{0x1207, 0x1207},
	{0x1247, 0x1247},
	{0x1249, 0x1249},
	{0x124e, 0x124f},
	{0x1257, 0x1257},
	{0x1259, 0x1259},
	{0x125e, 0x125f},
	{0x1287, 0x1287},
	{0x1289, 0x1289},
	{0x128e, 0x128f},
	{0x12af, 0x12af},
	{0x12b1, 0x12b1},
	{0x12b6, 0x12b7},
	{0x12bf, 0x12bf},
	{0x12c1, 0x12c1},
	{0x12c6, 0x12c7},
	{0x12cf, 0x12cf},
	{0x12d7, 0x12d7},
	{0x12ef, 0x12ef},
	{0x130f, 0x130f},
	{0x1311, 0x1311},
	{0x1316, 0x1317},
	{0x131f, 0x131f},
	{0x1347, 0x1347},
	{0x135b, 0x1360},
	{0x137d, 0x139f},
	{0x13f5, 0x1400},
	{0x1677, 0x167f},
	{0x169d, 0x169f},
	{0x16f1, 0x16ff},
	{0x170d, 0x170d},
	{0x1715, 0x171f},
	{0x1737, 0x173f},
	{0x1754, 0x175f},
	{0x176d, 0x176d},
	{0x1771, 0x1771},
	{0x1774, 0x177f},
	{0x17dd, 0x17df},
	{0x17ea, 0x17ff},
	{0x180f, 0x180f},
	{0x181a, 0x181f},
	{0x1878, 0x187f},
	{0x18aa, 0x1dff},
	{0x1e9c, 0x1e9f},
	{0x1efa, 0x1eff},
	{0x1f16, 0x1f17},
	{0x1f1e, 0x1f1f},
	{0x1f46, 0x1f47},
	{0x1f4e, 0x1f4f},
	{0x1f58, 0x1f58},
	{0x1f5a, 0x1f5a},
	{0x1f5c, 0x1f5c},
	{0x1f5e, 0x1f5e},
	{0x1f7e, 0x1f7f},
	{0x1fb5, 0x1fb5},
	{0x1fc5, 0x1fc5},
	{0x1fd4, 0x1fd5},
	{0x1fdc, 0x1fdc},
	{0x1ff0, 0x1ff1},
	{0x1ff5, 0x1ff5},
	{0x1fff, 0x1fff},
	{0x2053, 0x2056},
	{0x2058, 0x205e},
	{0x2064, 0x2069},
	{0x2072, 0x2073},
	{0x208f, 0x209f},
	{0x20b2, 0x20cf},
	{0x20eb, 0x20ff},
	{0x213b, 0x213c},
	{0x214c, 0x2152},
	{0x2184, 0x218f},
	{0x23cf, 0x23ff},
	{0x2427, 0x243f},
	{0x244b, 0x245f},
	{0x24ff, 0x24ff},
	{0x2614, 0x2615},
	{0x2618, 0x2618},
	{0x267e, 0x267f},
	{0x268a, 0x2700},
	{0x2705, 0x2705},
	{0x270a, 0x270b},
	{0x2728, 0x2728},
	{0x274c, 0x274c},
	{0x274e, 0x274e},
	{0x2753, 0x2755},
	{0x2757, 0x2757},
	{0x275f, 0x2760},
	{0x2795, 0x2797},
	{0x27b0, 0x27b0},
	{0x27bf, 0x27cf},
	{0x27ec, 0x27ef},
	{0x2b00, 0x2e7f},
	{0x2e9a, 0x2e9a},
	{0x2ef4, 0x2eff},
	{0x2fd6, 0x2fef},
	{0x2ffc, 0x2fff},
	{0x3040, 0x3040},
	{0x3097, 0x3098},
	{0x3100, 0x3104},
	{0x312d, 0x3130},
	{0x318f, 0x318f},
	{0x31b8, 0x31ef},
	{0x321d, 0x321f},
	{0x3244, 0x3250},
	{0x327c, 0x327e},
	{0x32cc, 0x32cf},
	{0x32ff, 0x32ff},
	{0x3377, 0x337a},
	{0x33de, 0x33df},
	{0x33ff, 0x33ff},
	{0x4db6, 0x4dff},
	{0x9fa6, 0x9fff},
	{0xa48d, 0xa48f},
	{0xa4c7, 0xabff},
	{0xd7a4, 0xd7ff},
	{0xfa2e, 0xfa2f},
	{0xfa6b, 0xfaff},
	{0xfb07, 0xfb12},
	{0xfb18, 0xfb1c},
	{0xfb37, 0xfb37},
	{0xfb3d, 0xfb3d},
	{0xfb3f, 0xfb3f},
	{0xfb42, 0xfb42},
	{0xfb45, 0xfb45},
	{0xfbb2, 0xfbd2},
	{0xfd40, 0xfd4f},
	{0xfd90, 0xfd91},
	{0xfdc8, 0xfdcf},
	{0xfdfd, 0xfdff},
	{0xfe10, 0xfe1f},
	{0xfe24, 0xfe2f},
	{0xfe47, 0xfe48},
	{0xfe53, 0xfe53},
	{0xfe67, 0xfe67},
	{0xfe6c, 0xfe6f},
	{0xfe75, 0xfe75},
	{0xfefd, 0xfefe},
	{0xff00, 0xff00},
	{0xffbf, 0xffc1},
	{0xffc8, 0xffc9},
	{0xffd0, 0xffd1},
	{0xffd8, 0xffd9},
	{0xffdd, 0xffdf},
	{0xffe7, 0xffe7},
	{0xffef, 0xfff8},
	{0x10000, 0x102ff},
	{0x1031f, 0x1031f},
	{0x10324, 0x1032f},
	{0x1034b, 0x103ff},
	{0x10426, 0x10427},
	{0x1044e, 0x1cfff},
	{0x1d0f6, 0x1d0ff},
	{0x1d127, 0x1d129},
	{0x1d1de, 0x1d3ff},
	{0x1d455, 0x1d455},
	{0x1d49d, 0x1d49d},
	{0x1d4a0, 0x1d4a1},
	{0x1d4a3, 0x1d4a4},
	{0x1d4a7, 0x1d4a8},
	{0x1d4ad, 0x1d4ad},
	{0x1d4ba, 0x1d4ba},
	{0x1d4bc, 0x1d4bc},
	{0x1d4c1, 0x1d4c1},
	{0x1d4c4, 0x1d4c4},
	{0x1d506, 0x1d506},
	{0x1d50b, 0x1d50c},
	{0x1d515, 0x1d515},
	{0x1d51d, 0x1d51d},
	{0x1d53a, 0x1d53a},
	{0x1d53f, 0x1d53f},
	{0x1d545, 0x1d545},
	{0x1d547, 0x1d549},
	{0x1d551, 0x1d551},
	{0x1d6a4, 0x1d6a7},
	{0x1d7ca, 0x1d7cd},
	{0x1d800, 0x1fffd},
	{0x2a6d7, 0x2f7ff},
	{0x2fa1e, 0x2fffd},
	{0x30000, 0x3fffd},
	{0x40000, 0x4fffd},
	{0x50000, 0x5fffd},
	{0x60000, 0x6fffd},
	{0x70000, 0x7fffd},
	{0x80000, 0x8fffd},
	{0x90000, 0x9fffd},
	{0xa0000, 0xafffd},
	{0xb0000, 0xbfffd},
	{0xc0000, 0xcfffd},
	{0xd0000, 0xdfffd},
	{0xe0000, 0xe0000},
	{0xe0002, 0xe001f},
	{0xe0080, 0xefffd},
}

// passwordMapped 保存RFC3454的Unicode3.2忽略字符区间
var passwordMapped = [][2]rune{
	{0xad, 0xad},
	{0x34f, 0x34f},
	{0x1806, 0x1806},
	{0x180b, 0x180d},
	{0x200b, 0x200d},
	{0x2060, 0x2060},
	{0xfe00, 0xfe0f},
	{0xfeff, 0xfeff},
}

// passwordSpace 保存RFC3454的Unicode3.2空白字符区间
var passwordSpace = [][2]rune{
	{0xa0, 0xa0},
	{0x1680, 0x1680},
	{0x2000, 0x200b},
	{0x202f, 0x202f},
	{0x205f, 0x205f},
	{0x3000, 0x3000},
}

// passwordProhibited 保存RFC3454的Unicode3.2禁止字符区间
var passwordProhibited = [][2]rune{
	{0x0, 0x1f},
	{0x7f, 0xa0},
	{0x340, 0x341},
	{0x6dd, 0x6dd},
	{0x70f, 0x70f},
	{0x1680, 0x1680},
	{0x180e, 0x180e},
	{0x2000, 0x200f},
	{0x2028, 0x202f},
	{0x205f, 0x2063},
	{0x206a, 0x206f},
	{0x2ff0, 0x2ffb},
	{0x3000, 0x3000},
	{0xd800, 0xf8ff},
	{0xfdd0, 0xfdef},
	{0xfeff, 0xfeff},
	{0xfff9, 0xffff},
	{0x1d173, 0x1d17a},
	{0x1fffe, 0x1ffff},
	{0x2fffe, 0x2ffff},
	{0x3fffe, 0x3ffff},
	{0x4fffe, 0x4ffff},
	{0x5fffe, 0x5ffff},
	{0x6fffe, 0x6ffff},
	{0x7fffe, 0x7ffff},
	{0x8fffe, 0x8ffff},
	{0x9fffe, 0x9ffff},
	{0xafffe, 0xaffff},
	{0xbfffe, 0xbffff},
	{0xcfffe, 0xcffff},
	{0xdfffe, 0xdffff},
	{0xe0001, 0xe0001},
	{0xe0020, 0xe007f},
	{0xefffe, 0x10ffff},
}

// passwordRandal 保存RFC3454的Unicode3.2右向字符区间
var passwordRandal = [][2]rune{
	{0x5be, 0x5be},
	{0x5c0, 0x5c0},
	{0x5c3, 0x5c3},
	{0x5d0, 0x5ea},
	{0x5f0, 0x5f4},
	{0x61b, 0x61b},
	{0x61f, 0x61f},
	{0x621, 0x63a},
	{0x640, 0x64a},
	{0x66d, 0x66f},
	{0x671, 0x6d5},
	{0x6dd, 0x6dd},
	{0x6e5, 0x6e6},
	{0x6fa, 0x6fe},
	{0x700, 0x70d},
	{0x710, 0x710},
	{0x712, 0x72c},
	{0x780, 0x7a5},
	{0x7b1, 0x7b1},
	{0x200f, 0x200f},
	{0xfb1d, 0xfb1d},
	{0xfb1f, 0xfb28},
	{0xfb2a, 0xfb36},
	{0xfb38, 0xfb3c},
	{0xfb3e, 0xfb3e},
	{0xfb40, 0xfb41},
	{0xfb43, 0xfb44},
	{0xfb46, 0xfbb1},
	{0xfbd3, 0xfd3d},
	{0xfd50, 0xfd8f},
	{0xfd92, 0xfdc7},
	{0xfdf0, 0xfdfc},
	{0xfe70, 0xfe74},
	{0xfe76, 0xfefc},
}

// passwordLeft 保存RFC3454的Unicode3.2左向字符区间
var passwordLeft = [][2]rune{
	{0x41, 0x5a},
	{0x61, 0x7a},
	{0xaa, 0xaa},
	{0xb5, 0xb5},
	{0xba, 0xba},
	{0xc0, 0xd6},
	{0xd8, 0xf6},
	{0xf8, 0x220},
	{0x222, 0x233},
	{0x250, 0x2ad},
	{0x2b0, 0x2b8},
	{0x2bb, 0x2c1},
	{0x2d0, 0x2d1},
	{0x2e0, 0x2e4},
	{0x2ee, 0x2ee},
	{0x37a, 0x37a},
	{0x386, 0x386},
	{0x388, 0x38a},
	{0x38c, 0x38c},
	{0x38e, 0x3a1},
	{0x3a3, 0x3ce},
	{0x3d0, 0x3f5},
	{0x400, 0x482},
	{0x48a, 0x4ce},
	{0x4d0, 0x4f5},
	{0x4f8, 0x4f9},
	{0x500, 0x50f},
	{0x531, 0x556},
	{0x559, 0x55f},
	{0x561, 0x587},
	{0x589, 0x589},
	{0x903, 0x903},
	{0x905, 0x939},
	{0x93d, 0x940},
	{0x949, 0x94c},
	{0x950, 0x950},
	{0x958, 0x961},
	{0x964, 0x970},
	{0x982, 0x983},
	{0x985, 0x98c},
	{0x98f, 0x990},
	{0x993, 0x9a8},
	{0x9aa, 0x9b0},
	{0x9b2, 0x9b2},
	{0x9b6, 0x9b9},
	{0x9be, 0x9c0},
	{0x9c7, 0x9c8},
	{0x9cb, 0x9cc},
	{0x9d7, 0x9d7},
	{0x9dc, 0x9dd},
	{0x9df, 0x9e1},
	{0x9e6, 0x9f1},
	{0x9f4, 0x9fa},
	{0xa05, 0xa0a},
	{0xa0f, 0xa10},
	{0xa13, 0xa28},
	{0xa2a, 0xa30},
	{0xa32, 0xa33},
	{0xa35, 0xa36},
	{0xa38, 0xa39},
	{0xa3e, 0xa40},
	{0xa59, 0xa5c},
	{0xa5e, 0xa5e},
	{0xa66, 0xa6f},
	{0xa72, 0xa74},
	{0xa83, 0xa83},
	{0xa85, 0xa8b},
	{0xa8d, 0xa8d},
	{0xa8f, 0xa91},
	{0xa93, 0xaa8},
	{0xaaa, 0xab0},
	{0xab2, 0xab3},
	{0xab5, 0xab9},
	{0xabd, 0xac0},
	{0xac9, 0xac9},
	{0xacb, 0xacc},
	{0xad0, 0xad0},
	{0xae0, 0xae0},
	{0xae6, 0xaef},
	{0xb02, 0xb03},
	{0xb05, 0xb0c},
	{0xb0f, 0xb10},
	{0xb13, 0xb28},
	{0xb2a, 0xb30},
	{0xb32, 0xb33},
	{0xb36, 0xb39},
	{0xb3d, 0xb3e},
	{0xb40, 0xb40},
	{0xb47, 0xb48},
	{0xb4b, 0xb4c},
	{0xb57, 0xb57},
	{0xb5c, 0xb5d},
	{0xb5f, 0xb61},
	{0xb66, 0xb70},
	{0xb83, 0xb83},
	{0xb85, 0xb8a},
	{0xb8e, 0xb90},
	{0xb92, 0xb95},
	{0xb99, 0xb9a},
	{0xb9c, 0xb9c},
	{0xb9e, 0xb9f},
	{0xba3, 0xba4},
	{0xba8, 0xbaa},
	{0xbae, 0xbb5},
	{0xbb7, 0xbb9},
	{0xbbe, 0xbbf},
	{0xbc1, 0xbc2},
	{0xbc6, 0xbc8},
	{0xbca, 0xbcc},
	{0xbd7, 0xbd7},
	{0xbe7, 0xbf2},
	{0xc01, 0xc03},
	{0xc05, 0xc0c},
	{0xc0e, 0xc10},
	{0xc12, 0xc28},
	{0xc2a, 0xc33},
	{0xc35, 0xc39},
	{0xc41, 0xc44},
	{0xc60, 0xc61},
	{0xc66, 0xc6f},
	{0xc82, 0xc83},
	{0xc85, 0xc8c},
	{0xc8e, 0xc90},
	{0xc92, 0xca8},
	{0xcaa, 0xcb3},
	{0xcb5, 0xcb9},
	{0xcbe, 0xcbe},
	{0xcc0, 0xcc4},
	{0xcc7, 0xcc8},
	{0xcca, 0xccb},
	{0xcd5, 0xcd6},
	{0xcde, 0xcde},
	{0xce0, 0xce1},
	{0xce6, 0xcef},
	{0xd02, 0xd03},
	{0xd05, 0xd0c},
	{0xd0e, 0xd10},
	{0xd12, 0xd28},
	{0xd2a, 0xd39},
	{0xd3e, 0xd40},
	{0xd46, 0xd48},
	{0xd4a, 0xd4c},
	{0xd57, 0xd57},
	{0xd60, 0xd61},
	{0xd66, 0xd6f},
	{0xd82, 0xd83},
	{0xd85, 0xd96},
	{0xd9a, 0xdb1},
	{0xdb3, 0xdbb},
	{0xdbd, 0xdbd},
	{0xdc0, 0xdc6},
	{0xdcf, 0xdd1},
	{0xdd8, 0xddf},
	{0xdf2, 0xdf4},
	{0xe01, 0xe30},
	{0xe32, 0xe33},
	{0xe40, 0xe46},
	{0xe4f, 0xe5b},
	{0xe81, 0xe82},
	{0xe84, 0xe84},
	{0xe87, 0xe88},
	{0xe8a, 0xe8a},
	{0xe8d, 0xe8d},
	{0xe94, 0xe97},
	{0xe99, 0xe9f},
	{0xea1, 0xea3},
	{0xea5, 0xea5},
	{0xea7, 0xea7},
	{0xeaa, 0xeab},
	{0xead, 0xeb0},
	{0xeb2, 0xeb3},
	{0xebd, 0xebd},
	{0xec0, 0xec4},
	{0xec6, 0xec6},
	{0xed0, 0xed9},
	{0xedc, 0xedd},
	{0xf00, 0xf17},
	{0xf1a, 0xf34},
	{0xf36, 0xf36},
	{0xf38, 0xf38},
	{0xf3e, 0xf47},
	{0xf49, 0xf6a},
	{0xf7f, 0xf7f},
	{0xf85, 0xf85},
	{0xf88, 0xf8b},
	{0xfbe, 0xfc5},
	{0xfc7, 0xfcc},
	{0xfcf, 0xfcf},
	{0x1000, 0x1021},
	{0x1023, 0x1027},
	{0x1029, 0x102a},
	{0x102c, 0x102c},
	{0x1031, 0x1031},
	{0x1038, 0x1038},
	{0x1040, 0x1057},
	{0x10a0, 0x10c5},
	{0x10d0, 0x10f8},
	{0x10fb, 0x10fb},
	{0x1100, 0x1159},
	{0x115f, 0x11a2},
	{0x11a8, 0x11f9},
	{0x1200, 0x1206},
	{0x1208, 0x1246},
	{0x1248, 0x1248},
	{0x124a, 0x124d},
	{0x1250, 0x1256},
	{0x1258, 0x1258},
	{0x125a, 0x125d},
	{0x1260, 0x1286},
	{0x1288, 0x1288},
	{0x128a, 0x128d},
	{0x1290, 0x12ae},
	{0x12b0, 0x12b0},
	{0x12b2, 0x12b5},
	{0x12b8, 0x12be},
	{0x12c0, 0x12c0},
	{0x12c2, 0x12c5},
	{0x12c8, 0x12ce},
	{0x12d0, 0x12d6},
	{0x12d8, 0x12ee},
	{0x12f0, 0x130e},
	{0x1310, 0x1310},
	{0x1312, 0x1315},
	{0x1318, 0x131e},
	{0x1320, 0x1346},
	{0x1348, 0x135a},
	{0x1361, 0x137c},
	{0x13a0, 0x13f4},
	{0x1401, 0x1676},
	{0x1681, 0x169a},
	{0x16a0, 0x16f0},
	{0x1700, 0x170c},
	{0x170e, 0x1711},
	{0x1720, 0x1731},
	{0x1735, 0x1736},
	{0x1740, 0x1751},
	{0x1760, 0x176c},
	{0x176e, 0x1770},
	{0x1780, 0x17b6},
	{0x17be, 0x17c5},
	{0x17c7, 0x17c8},
	{0x17d4, 0x17da},
	{0x17dc, 0x17dc},
	{0x17e0, 0x17e9},
	{0x1810, 0x1819},
	{0x1820, 0x1877},
	{0x1880, 0x18a8},
	{0x1e00, 0x1e9b},
	{0x1ea0, 0x1ef9},
	{0x1f00, 0x1f15},
	{0x1f18, 0x1f1d},
	{0x1f20, 0x1f45},
	{0x1f48, 0x1f4d},
	{0x1f50, 0x1f57},
	{0x1f59, 0x1f59},
	{0x1f5b, 0x1f5b},
	{0x1f5d, 0x1f5d},
	{0x1f5f, 0x1f7d},
	{0x1f80, 0x1fb4},
	{0x1fb6, 0x1fbc},
	{0x1fbe, 0x1fbe},
	{0x1fc2, 0x1fc4},
	{0x1fc6, 0x1fcc},
	{0x1fd0, 0x1fd3},
	{0x1fd6, 0x1fdb},
	{0x1fe0, 0x1fec},
	{0x1ff2, 0x1ff4},
	{0x1ff6, 0x1ffc},
	{0x200e, 0x200e},
	{0x2071, 0x2071},
	{0x207f, 0x207f},
	{0x2102, 0x2102},
	{0x2107, 0x2107},
	{0x210a, 0x2113},
	{0x2115, 0x2115},
	{0x2119, 0x211d},
	{0x2124, 0x2124},
	{0x2126, 0x2126},
	{0x2128, 0x2128},
	{0x212a, 0x212d},
	{0x212f, 0x2131},
	{0x2133, 0x2139},
	{0x213d, 0x213f},
	{0x2145, 0x2149},
	{0x2160, 0x2183},
	{0x2336, 0x237a},
	{0x2395, 0x2395},
	{0x249c, 0x24e9},
	{0x3005, 0x3007},
	{0x3021, 0x3029},
	{0x3031, 0x3035},
	{0x3038, 0x303c},
	{0x3041, 0x3096},
	{0x309d, 0x309f},
	{0x30a1, 0x30fa},
	{0x30fc, 0x30ff},
	{0x3105, 0x312c},
	{0x3131, 0x318e},
	{0x3190, 0x31b7},
	{0x31f0, 0x321c},
	{0x3220, 0x3243},
	{0x3260, 0x327b},
	{0x327f, 0x32b0},
	{0x32c0, 0x32cb},
	{0x32d0, 0x32fe},
	{0x3300, 0x3376},
	{0x337b, 0x33dd},
	{0x33e0, 0x33fe},
	{0x3400, 0x4db5},
	{0x4e00, 0x9fa5},
	{0xa000, 0xa48c},
	{0xac00, 0xd7a3},
	{0xd800, 0xfa2d},
	{0xfa30, 0xfa6a},
	{0xfb00, 0xfb06},
	{0xfb13, 0xfb17},
	{0xff21, 0xff3a},
	{0xff41, 0xff5a},
	{0xff66, 0xffbe},
	{0xffc2, 0xffc7},
	{0xffca, 0xffcf},
	{0xffd2, 0xffd7},
	{0xffda, 0xffdc},
	{0x10300, 0x1031e},
	{0x10320, 0x10323},
	{0x10330, 0x1034a},
	{0x10400, 0x10425},
	{0x10428, 0x1044d},
	{0x1d000, 0x1d0f5},
	{0x1d100, 0x1d126},
	{0x1d12a, 0x1d166},
	{0x1d16a, 0x1d172},
	{0x1d183, 0x1d184},
	{0x1d18c, 0x1d1a9},
	{0x1d1ae, 0x1d1dd},
	{0x1d400, 0x1d454},
	{0x1d456, 0x1d49c},
	{0x1d49e, 0x1d49f},
	{0x1d4a2, 0x1d4a2},
	{0x1d4a5, 0x1d4a6},
	{0x1d4a9, 0x1d4ac},
	{0x1d4ae, 0x1d4b9},
	{0x1d4bb, 0x1d4bb},
	{0x1d4bd, 0x1d4c0},
	{0x1d4c2, 0x1d4c3},
	{0x1d4c5, 0x1d505},
	{0x1d507, 0x1d50a},
	{0x1d50d, 0x1d514},
	{0x1d516, 0x1d51c},
	{0x1d51e, 0x1d539},
	{0x1d53b, 0x1d53e},
	{0x1d540, 0x1d544},
	{0x1d546, 0x1d546},
	{0x1d54a, 0x1d550},
	{0x1d552, 0x1d6a3},
	{0x1d6a8, 0x1d7c9},
	{0x20000, 0x2a6d6},
	{0x2f800, 0x2fa1d},
	{0xf0000, 0xffffd},
	{0x100000, 0x10fffd},
}

// aesIVSource 为AES加密提供并发安全的4KiB CSPRNG批量IV缓存，将随机IV系统调用降至每256块一次
var aesIVSource = aesIVBuffer{pos: 4096}

// EncryptionInfo 保存标准安全处理器版本、用户权限位和所有者认证状态
// Permissions采用ISO32000的P字段位定义，Owner为true时不受用户权限限制
// 阅读器只解析数据，权限控制由调用方实施
type EncryptionInfo struct {
	Revision    int
	Permissions uint32
	Owner       bool
}

// EncryptionOptions 配置标准PDF密码加密写出参数
// Algorithm为空时默认采用ISO 32000-2 AES-256（V=5,R=6），可选EncryptionAES128（V=4,R=4）
// Permissions为nil时默认允许全部权限，绝不默认施加打印、复制或编辑限制
// EncryptMetadata为nil时默认加密元数据流，为false时符合EncryptMetadata=false规范
type EncryptionOptions struct {
	UserPassword    []byte
	OwnerPassword   []byte
	Algorithm       string
	Permissions     *uint32
	EncryptMetadata *bool
}

// aesIVBuffer 批量缓冲密码学安全随机字节用于按16字节分配AES CBC初始向量
type aesIVBuffer struct {
	mu  sync.Mutex
	buf [4096]byte
	pos int
}

// derivedObjectKey 保存单个间接对象按ref派生一次的复用加密方法、对象密钥及预建AES块
type derivedObjectKey struct {
	ready  bool
	method Name
	keyBuf [16]byte
	keyLen int
	block  cipher.Block
}

// standardSecurity 保存认证后的文件密钥、加密过滤器及并发安全预建AES-256块
type standardSecurity struct {
	info            EncryptionInfo
	key             []byte
	aes256Block     cipher.Block
	filters         Dictionary
	streamFilter    Name
	stringFilter    Name
	embeddedFilter  Name
	encryptMetadata bool
	unencrypted     map[Reference]bool
}

// pdfEncryptionState 保存加密写出阶段生成的文件密钥、Encrypt字典、文件标识与目标PDF版本
type pdfEncryptionState struct {
	security    *standardSecurity
	encryptDict Dictionary
	fileID      []byte
	pdfVersion  string
}

// buildStandardEncryption 按ISO 32000标准安全处理器规范构造写出加密状态与Encrypt字典
// 入参: opts 加密写出配置
// 返回: *pdfEncryptionState 加密写出状态, error 算法、密码编码或随机数错误
func buildStandardEncryption(opts *EncryptionOptions) (*pdfEncryptionState, error) {
	if opts == nil {
		return nil, nil
	}
	alg := opts.Algorithm
	if alg == "" {
		alg = EncryptionAES256
	}
	if alg != EncryptionAES256 && alg != EncryptionAES128 {
		return nil, fmt.Errorf("unsupported PDF encryption algorithm %q", opts.Algorithm)
	}
	perms := defaultEncryptionPermissions
	if opts.Permissions != nil {
		perms = (*opts.Permissions &^ uint32(0x3)) | uint32(0xFFFFF0C0)
	}
	encryptMetadata := true
	if opts.EncryptMetadata != nil {
		encryptMetadata = *opts.EncryptMetadata
	}
	fileID := make([]byte, 16)
	if _, err := rand.Read(fileID); err != nil {
		return nil, err
	}
	userPass := opts.UserPassword
	ownerPass := opts.OwnerPassword
	if len(ownerPass) == 0 {
		ownerPass = userPass
	}
	if alg == EncryptionAES256 {
		return buildAES256Encryption(userPass, ownerPass, perms, encryptMetadata, fileID)
	}
	return buildAES128Encryption(userPass, ownerPass, perms, encryptMetadata, fileID)
}

// buildAES256Encryption 按ISO 32000-2 V=5 R=6规范计算U/UE/O/OE/Perms并生成加密状态
// 入参: userPass 用户口令, ownerPass 所有者口令, perms 权限位, encryptMetadata 是否加密元数据, fileID 16字节文件标识
// 返回: *pdfEncryptionState 加密状态, error 口令准备或随机数错误
func buildAES256Encryption(userPass, ownerPass []byte, perms uint32, encryptMetadata bool, fileID []byte) (*pdfEncryptionState, error) {
	uPass, err := preparePassword(userPass)
	if err != nil {
		return nil, fmt.Errorf("invalid UTF-8 user password for AES-256 encryption")
	}
	defer clear(uPass)
	oPass, err := preparePassword(ownerPass)
	if err != nil {
		return nil, fmt.Errorf("invalid UTF-8 owner password for AES-256 encryption")
	}
	defer clear(oPass)
	fileKey := make([]byte, 32)
	if _, err := rand.Read(fileKey); err != nil {
		return nil, err
	}
	var salts [36]byte
	if _, err := rand.Read(salts[:]); err != nil {
		clear(fileKey)
		return nil, err
	}
	uValSalt := salts[0:8]
	uKeySalt := salts[8:16]
	oValSalt := salts[16:24]
	oKeySalt := salts[24:32]
	uHash := aes256PasswordHash(uPass, uValSalt, nil, 6)
	uEntry := make([]byte, 48)
	copy(uEntry[0:32], uHash)
	copy(uEntry[32:40], uValSalt)
	copy(uEntry[40:48], uKeySalt)
	clear(uHash)
	uWrap := aes256PasswordHash(uPass, uKeySalt, nil, 6)
	uBlock, _ := aes.NewCipher(uWrap)
	clear(uWrap)
	ueEntry := make([]byte, 32)
	var zeroIV [aes.BlockSize]byte
	cipher.NewCBCEncrypter(uBlock, zeroIV[:]).CryptBlocks(ueEntry, fileKey)
	oHash := aes256PasswordHash(oPass, oValSalt, uEntry, 6)
	oEntry := make([]byte, 48)
	copy(oEntry[0:32], oHash)
	copy(oEntry[32:40], oValSalt)
	copy(oEntry[40:48], oKeySalt)
	clear(oHash)
	oWrap := aes256PasswordHash(oPass, oKeySalt, uEntry, 6)
	oBlock, _ := aes.NewCipher(oWrap)
	clear(oWrap)
	oeEntry := make([]byte, 32)
	cipher.NewCBCEncrypter(oBlock, zeroIV[:]).CryptBlocks(oeEntry, fileKey)
	var permsPlain [16]byte
	binary.LittleEndian.PutUint32(permsPlain[0:4], perms)
	permsPlain[4], permsPlain[5], permsPlain[6], permsPlain[7] = 0xFF, 0xFF, 0xFF, 0xFF
	if encryptMetadata {
		permsPlain[8] = 'T'
	} else {
		permsPlain[8] = 'F'
	}
	permsPlain[9], permsPlain[10], permsPlain[11] = 'a', 'd', 'b'
	copy(permsPlain[12:16], salts[32:36])
	keyBlock, _ := aes.NewCipher(fileKey)
	var permsEnc [16]byte
	keyBlock.Encrypt(permsEnc[:], permsPlain[:])
	clear(permsPlain[:])
	stdCF := Dictionary{
		"Type":      Name("CryptFilter"),
		"AuthEvent": Name("DocOpen"),
		"CFM":       Name("AESV3"),
		"Length":    Integer(32),
	}
	encryptDict := Dictionary{
		"Filter": Name("Standard"),
		"V":      Integer(5),
		"R":      Integer(6),
		"Length": Integer(256),
		"CF":     Dictionary{"StdCF": stdCF},
		"StmF":   Name("StdCF"),
		"StrF":   Name("StdCF"),
		"O":      String(oEntry),
		"OE":     String(oeEntry),
		"U":      String(uEntry),
		"UE":     String(ueEntry),
		"P":      Integer(int32(perms)),
		"Perms":  String(bytes.Clone(permsEnc[:])),
	}
	if !encryptMetadata {
		encryptDict["EncryptMetadata"] = Boolean(false)
	}
	sec := &standardSecurity{
		info:            EncryptionInfo{Revision: 6, Permissions: perms, Owner: true},
		key:             fileKey,
		aes256Block:     keyBlock,
		filters:         Dictionary{"StdCF": stdCF},
		streamFilter:    "StdCF",
		stringFilter:    "StdCF",
		embeddedFilter:  "StdCF",
		encryptMetadata: encryptMetadata,
	}
	return &pdfEncryptionState{
		security:    sec,
		encryptDict: encryptDict,
		fileID:      fileID,
		pdfVersion:  "2.0",
	}, nil
}

// buildAES128Encryption 按ISO 32000-1 V=4 R=4规范计算O/U/文件密钥并生成加密状态
// 入参: userPass 用户口令, ownerPass 所有者口令, perms 权限位, encryptMetadata 是否加密元数据, fileID 16字节文件标识
// 返回: *pdfEncryptionState 加密状态, error 口令编码或随机数错误
func buildAES128Encryption(userPass, ownerPass []byte, perms uint32, encryptMetadata bool, fileID []byte) (*pdfEncryptionState, error) {
	uPass, err := encodePasswordForRevision(userPass, 4)
	if err != nil {
		return nil, fmt.Errorf("user password unsupported by AES-128 encryption; use AES-256 for Unicode passwords")
	}
	defer clear(uPass)
	oPass, err := encodePasswordForRevision(ownerPass, 4)
	if err != nil {
		return nil, fmt.Errorf("owner password unsupported by AES-128 encryption; use AES-256 for Unicode passwords")
	}
	defer clear(oPass)
	paddedO := padPassword(oPass)
	oDigest := md5.Sum(paddedO)
	clear(paddedO)
	for range 50 {
		oDigest = md5.Sum(oDigest[:])
	}
	defer clear(oDigest[:])
	oEntry := padPassword(uPass)
	for i := range 20 {
		k := bytes.Clone(oDigest[:16])
		for j := range k {
			k[j] ^= byte(i)
		}
		c, _ := rc4.NewCipher(k)
		clear(k)
		c.XORKeyStream(oEntry, oEntry)
	}
	h := md5.New()
	paddedU := padPassword(uPass)
	h.Write(paddedU)
	clear(paddedU)
	h.Write(oEntry)
	var pBytes [4]byte
	binary.LittleEndian.PutUint32(pBytes[:], perms)
	h.Write(pBytes[:])
	h.Write(fileID)
	if !encryptMetadata {
		h.Write([]byte{0xFF, 0xFF, 0xFF, 0xFF})
	}
	digest := h.Sum(nil)
	defer clear(digest)
	for range 50 {
		sum := md5.Sum(digest[:16])
		copy(digest[:16], sum[:])
		clear(sum[:])
	}
	fileKey := bytes.Clone(digest[:16])
	h.Reset()
	h.Write(passwordPadding[:])
	h.Write(fileID)
	uPrefix := h.Sum(nil)
	for i := range 20 {
		k := bytes.Clone(fileKey)
		for j := range k {
			k[j] ^= byte(i)
		}
		c, _ := rc4.NewCipher(k)
		clear(k)
		c.XORKeyStream(uPrefix, uPrefix)
	}
	uEntry := make([]byte, 32)
	copy(uEntry[:16], uPrefix)
	if _, err := rand.Read(uEntry[16:32]); err != nil {
		clear(fileKey)
		return nil, err
	}
	stdCF := Dictionary{
		"Type":      Name("CryptFilter"),
		"AuthEvent": Name("DocOpen"),
		"CFM":       Name("AESV2"),
		"Length":    Integer(16),
	}
	encryptDict := Dictionary{
		"Filter": Name("Standard"),
		"V":      Integer(4),
		"R":      Integer(4),
		"Length": Integer(128),
		"CF":     Dictionary{"StdCF": stdCF},
		"StmF":   Name("StdCF"),
		"StrF":   Name("StdCF"),
		"O":      String(oEntry),
		"U":      String(uEntry),
		"P":      Integer(int32(perms)),
	}
	if !encryptMetadata {
		encryptDict["EncryptMetadata"] = Boolean(false)
	}
	sec := &standardSecurity{
		info:            EncryptionInfo{Revision: 4, Permissions: perms, Owner: true},
		key:             fileKey,
		filters:         Dictionary{"StdCF": stdCF},
		streamFilter:    "StdCF",
		stringFilter:    "StdCF",
		embeddedFilter:  "StdCF",
		encryptMetadata: encryptMetadata,
	}
	return &pdfEncryptionState{
		security:    sec,
		encryptDict: encryptDict,
		fileID:      fileID,
		pdfVersion:  "1.7",
	}, nil
}

// stripLeadingCryptFilter 剥离流字典中来自旧加密方案的首层Crypt过滤器及对应参数，先解析间接引用且不修改调用方字典
// 入参: r 可选阅读器用于解析间接Filter或DecodeParms引用, dict 原始流字典
// 返回: Dictionary 剥离后的流字典, error 解析错误
func stripLeadingCryptFilter(r *Reader, dict Dictionary) (Dictionary, error) {
	if dict == nil {
		return nil, nil
	}
	resolveObj := func(obj Object) (Object, error) {
		if r == nil || obj == nil {
			return obj, nil
		}
		return r.Resolve(obj)
	}
	filterObj, err := resolveObj(dict["Filter"])
	if err != nil {
		return nil, err
	}
	switch f := filterObj.(type) {
	case Name:
		if f != Name("Crypt") {
			return dict, nil
		}
		cloned := maps.Clone(dict)
		delete(cloned, "Filter")
		delete(cloned, "DecodeParms")
		return cloned, nil
	case Array:
		if len(f) == 0 {
			return dict, nil
		}
		first, err := resolveObj(f[0])
		if err != nil {
			return nil, err
		}
		if first != Name("Crypt") {
			return dict, nil
		}
		cloned := maps.Clone(dict)
		rest := f[1:]
		if len(rest) == 0 {
			delete(cloned, "Filter")
			delete(cloned, "DecodeParms")
			return cloned, nil
		}
		if len(rest) == 1 {
			cloned["Filter"] = rest[0]
		} else {
			cloned["Filter"] = slices.Clone(rest)
		}
		parmsObj, err := resolveObj(dict["DecodeParms"])
		if err != nil {
			return nil, err
		}
		if parms, ok := parmsObj.(Array); ok && len(parms) > 1 {
			rem := parms[1:]
			if len(rest) == 1 {
				rem0, err := resolveObj(rem[0])
				if err != nil {
					return nil, err
				}
				if rem0 == nil {
					delete(cloned, "DecodeParms")
				} else {
					cloned["DecodeParms"] = rem[0]
				}
			} else {
				cloned["DecodeParms"] = slices.Clone(rem)
			}
		} else {
			delete(cloned, "DecodeParms")
		}
		return cloned, nil
	default:
		return dict, nil
	}
}

// collectUnencryptedRefs 递归收集Trailer中Encrypt与ID可达的全部非流间接引用
// 入参: trailer 文件尾字典, fetch 对象读取函数
// 返回: map[Reference]bool 豁免加密及对象流打包的引用集合, error 读取或嵌套错误
func collectUnencryptedRefs(trailer Dictionary, fetch func(Reference) (Object, error)) (map[Reference]bool, error) {
	if trailer == nil || (trailer["Encrypt"] == nil && trailer["ID"] == nil) {
		return nil, nil
	}
	unencrypted := make(map[Reference]bool)
	visited := make(map[Reference]bool)
	var active map[objectHashNode]struct{}
	var walk func(Object) error
	walk = func(value Object) error {
		if value == nil {
			return nil
		}
		switch v := value.(type) {
		case Reference:
			if visited[v] {
				return nil
			}
			visited[v] = true
			obj, err := fetch(v)
			if err != nil {
				return err
			}
			if _, isStream := obj.(*Stream); isStream {
				return nil
			}
			unencrypted[v] = true
			return walk(obj)
		case Array:
			if len(v) > 0 {
				key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
				if _, seen := active[key]; seen {
					return nil
				}
				if active == nil {
					active = make(map[objectHashNode]struct{}, 8)
				}
				active[key] = struct{}{}
				defer delete(active, key)
			}
			for _, item := range v {
				if err := walk(item); err != nil {
					return err
				}
			}
		case Dictionary:
			if len(v) > 0 {
				key := objectHashNode{ptr: dictPointer(v), kind: 2}
				if _, seen := active[key]; seen {
					return nil
				}
				if active == nil {
					active = make(map[objectHashNode]struct{}, 8)
				}
				active[key] = struct{}{}
				defer delete(active, key)
			}
			for _, item := range v {
				if err := walk(item); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if trailer["Encrypt"] != nil {
		if err := walk(trailer["Encrypt"]); err != nil {
			return nil, err
		}
	}
	if trailer["ID"] != nil {
		if err := walk(trailer["ID"]); err != nil {
			return nil, err
		}
	}
	if len(unencrypted) == 0 {
		return nil, nil
	}
	return unencrypted, nil
}

// padPassword 截断或填充密码为32字节
// 入参: password 密码字节
// 返回: []byte 填充后的密码
func padPassword(password []byte) []byte {
	data := make([]byte, 32)
	n := copy(data, password)
	copy(data[n:], passwordPadding[:])
	return data
}

// resolveObjectType 安全解析字典Type字段的直接或间接名称，避免自引用循环
// 入参: r 阅读器, value Type字段值, ref 当前对象引用
// 返回: Name 对象类型名称, error 引用读取错误
func resolveObjectType(r *Reader, value Object, ref Reference) (Name, error) {
	if name, ok := value.(Name); ok {
		return name, nil
	}
	target, ok := value.(Reference)
	if !ok {
		return "", nil
	}
	seen := map[Reference]bool{ref: true}
	for {
		if seen[target] || r.loading[target] {
			return "", nil
		}
		seen[target] = true
		resolved, err := r.Object(target)
		if err != nil {
			return "", err
		}
		if name, ok := resolved.(Name); ok {
			return name, nil
		}
		target, ok = resolved.(Reference)
		if !ok {
			return "", nil
		}
	}
}

// aes256PasswordHash 按R5或算法2.B派生密码摘要
// 入参: password 截断后的密码, salt 盐, user 所有者认证使用的U条目, revision 版本
// 返回: []byte 32字节摘要
func aes256PasswordHash(password, salt, user []byte, revision int) []byte {
	h := sha256.New()
	h.Write(password)
	h.Write(salt)
	h.Write(user)
	key := h.Sum(nil)
	if revision == 5 {
		return key
	}
	buffer := make([]byte, 64*(len(password)+64+len(user)))
	defer clear(buffer)
	for round, last := 0, 0; round < 64 || last > round-32; round++ {
		size := len(password) + len(key) + len(user)
		copy(buffer, password)
		copy(buffer[len(password):], key)
		copy(buffer[len(password)+len(key):], user)
		for i := 1; i < 64; i++ {
			copy(buffer[i*size:], buffer[:size])
		}
		data := buffer[:size*64]
		block, _ := aes.NewCipher(key[:16])
		cipher.NewCBCEncrypter(block, key[16:32]).CryptBlocks(data, data)
		selector := 0
		for _, b := range data[:16] {
			selector += int(b)
		}
		switch selector % 3 {
		case 0:
			sum := sha256.Sum256(data)
			key = append(key[:0], sum[:]...)
		case 1:
			sum := sha512.Sum384(data)
			key = append(key[:0], sum[:]...)
		case 2:
			sum := sha512.Sum512(data)
			key = append(key[:0], sum[:]...)
		}
		last = int(data[len(data)-1])
	}
	result := bytes.Clone(key[:32])
	clear(key)
	return result
}

// preparePassword 执行RFC4013的查询字符串准备及Unicode3.2双向文字检查
// 入参: password UTF-8密码
// 返回: []byte SASLprep结果, error 准备错误
func preparePassword(password []byte) ([]byte, error) {
	if !utf8.Valid(password) {
		return nil, ErrPassword
	}
	mapped := make([]byte, 0, len(password))
	defer func() { clear(mapped) }()
	for _, c := range string(password) {
		if passwordRangeContains(passwordMapped, c) {
			continue
		}
		if passwordRangeContains(passwordSpace, c) {
			c = ' '
		}
		switch c {
		case 194664:
			c = 0x2136a
		case 194676:
			c = 0x5f33
		case 194847:
			c = 0x43ab
		case 194911:
			c = 0x7aae
		case 195007:
			c = 0x4d57
		}
		mapped = utf8.AppendRune(mapped, c)
	}
	result := make([]byte, 0, len(mapped))
	defer func() { clear(result) }()
	start := 0
	for offset, c := range string(mapped) {
		if !passwordRangeContains(passwordUnassigned, c) {
			continue
		}
		result = append(result, norm.NFKC.Bytes(mapped[start:offset])...)
		result = utf8.AppendRune(result, c)
		start = offset + utf8.RuneLen(c)
	}
	result = append(result, norm.NFKC.Bytes(mapped[start:])...)
	randal, left := false, false
	for _, c := range string(result) {
		if passwordRangeContains(passwordProhibited, c) {
			return nil, ErrPassword
		}
		randal = randal || passwordRangeContains(passwordRandal, c)
		left = left || passwordRangeContains(passwordLeft, c)
	}
	first, _ := utf8.DecodeRune(result)
	last, _ := utf8.DecodeLastRune(result)
	if randal && (left || !passwordRangeContains(passwordRandal, first) || !passwordRangeContains(passwordRandal, last)) {
		return nil, ErrPassword
	}
	return bytes.Clone(result[:min(len(result), 127)]), nil
}

// passwordRangeContains 在RFC3454的Unicode3.2区间表中查找字符
// 入参: ranges 有序闭区间, value 字符
// 返回: bool 是否包含
func passwordRangeContains(ranges [][2]rune, value rune) bool {
	i := sort.Search(len(ranges), func(i int) bool { return ranges[i][1] >= value })
	return i < len(ranges) && ranges[i][0] <= value
}

// encodePasswordForRevision 按已校验的加密修订版转换UTF-8密码，不改变调用方的密码字节
// 入参: password UTF-8密码, revision 标准安全处理器修订号
// 返回: []byte 已编码密码, error 编码或准备错误
func encodePasswordForRevision(password []byte, revision int) ([]byte, error) {
	if revision >= 5 {
		return preparePassword(password)
	}
	if !utf8.Valid(password) {
		return nil, ErrPassword
	}
	result := make([]byte, 0, len(password))
	for _, c := range string(password) {
		found := false
		for code := 0; code < 256; code++ {
			if code < 0x18 && code != '\t' && code != '\n' && code != '\r' {
				continue
			}
			decoded := rune(code)
			if mapped, ok := pdfDocCharacters[byte(code)]; ok {
				if mapped == 0 {
					continue
				}
				decoded = mapped
			}
			if decoded == c {
				result = append(result, byte(code))
				found = true
				break
			}
		}
		if !found {
			clear(result)
			return nil, ErrPassword
		}
	}
	return result, nil
}

// readIV 并发安全读取16字节密码学安全随机IV并即时清零已消费缓冲
// 入参: dst 长度至少为aes.BlockSize的目标切片
// 返回: error 随机数生成错误
func (b *aesIVBuffer) readIV(dst []byte) error {
	b.mu.Lock()
	if b.pos+aes.BlockSize > len(b.buf) {
		if _, err := rand.Read(b.buf[:]); err != nil {
			b.mu.Unlock()
			return err
		}
		b.pos = 0
	}
	copy(dst[:aes.BlockSize], b.buf[b.pos:b.pos+aes.BlockSize])
	clear(b.buf[b.pos : b.pos+aes.BlockSize])
	b.pos += aes.BlockSize
	b.mu.Unlock()
	return nil
}

// Encryption 返回加密信息副本，未加密文档返回nil
// 返回: *EncryptionInfo 加密信息
func (r *Reader) Encryption() *EncryptionInfo {
	if r == nil || r.isClosed() || r.security == nil {
		return nil
	}
	info := r.security.info
	return &info
}

// openSecurity 解析加密字典并认证用户或所有者密码
// 入参: password 用户或所有者密码, utf8Password 是否按修订版编码UTF-8密码
// 返回: error 认证或加密参数错误
func (r *Reader) openSecurity(password []byte, utf8Password bool) error {
	if r.Trailer["Encrypt"] == nil {
		return nil
	}
	cached := r.cache.snapshot()
	unencrypted, err := collectUnencryptedRefs(r.Trailer, r.Object)
	if err != nil {
		r.cache.prune(cached)
		return err
	}
	for ref := range unencrypted {
		cached[ref] = true
	}
	r.cache.prune(cached)
	object, err := r.Resolve(r.Trailer["Encrypt"])
	if err != nil || object == nil {
		return err
	}
	dict, ok := object.(Dictionary)
	if !ok {
		return fmt.Errorf("invalid encryption dictionary")
	}
	filterObj, err := r.Resolve(dict["Filter"])
	if err != nil {
		return err
	}
	if filterObj != Name("Standard") {
		return &UnsupportedError{Feature: "PDF security handler"}
	}
	vObj, err := r.Resolve(dict["V"])
	if err != nil {
		return err
	}
	rObj, err := r.Resolve(dict["R"])
	if err != nil {
		return err
	}
	v, vok := vObj.(Integer)
	revision, rok := rObj.(Integer)
	aes256 := vok && rok && v == 5 && (revision == 5 || revision == 6)
	if !aes256 && (!vok || !rok || !(v == 1 && (revision == 2 || revision == 3) || v == 2 && revision == 3 || v == 4 && revision == 4)) {
		return &UnsupportedError{Feature: "PDF encryption revision"}
	}
	if utf8Password {
		encoded, err := encodePasswordForRevision(password, int(revision))
		if err != nil {
			return err
		}
		defer clear(encoded)
		password = encoded
	}
	if aes256 {
		return r.openAES256Security(dict, password, int(revision), unencrypted)
	}
	s := &standardSecurity{info: EncryptionInfo{Revision: int(revision)}, encryptMetadata: true, streamFilter: "V2", stringFilter: "V2", embeddedFilter: "V2", unencrypted: unencrypted}
	if v == 4 {
		metaObj, err := r.Resolve(dict["EncryptMetadata"])
		if err != nil {
			return err
		}
		if metaObj != nil {
			b, ok := metaObj.(Boolean)
			if !ok {
				return fmt.Errorf("invalid EncryptMetadata")
			}
			s.encryptMetadata = bool(b)
		}
		filters, err := r.securityFilters(dict["CF"])
		if err != nil {
			return err
		}
		s.filters = filters
		for _, entry := range []struct {
			name  Name
			value *Name
		}{{"StmF", &s.streamFilter}, {"StrF", &s.stringFilter}} {
			*entry.value = "Identity"
			value, err := r.Resolve(dict[entry.name])
			if err != nil {
				return err
			}
			if value != nil {
				filterName, ok := value.(Name)
				if !ok {
					return fmt.Errorf("invalid %s crypt filter", entry.name)
				}
				*entry.value = filterName
			}
		}
		s.embeddedFilter = s.streamFilter
		effObj, err := r.Resolve(dict["EFF"])
		if err != nil {
			return err
		}
		if effObj != nil {
			effName, ok := effObj.(Name)
			if !ok {
				return fmt.Errorf("invalid embedded file crypt filter")
			}
			s.embeddedFilter = effName
		}
	}
	lengthObj, err := r.Resolve(dict["Length"])
	if err != nil {
		return err
	}
	length := int64(40)
	if lengthObj != nil {
		n, ok := lengthObj.(Integer)
		if !ok {
			return fmt.Errorf("Length is not an integer")
		}
		length = int64(n)
	} else if v == 4 {
		length = 128
		for _, name := range []Name{s.streamFilter, s.stringFilter, s.embeddedFilter} {
			if name == "Identity" {
				continue
			}
			cf, ok := s.filters[name].(Dictionary)
			if !ok {
				continue
			}
			method, _ := cf["CFM"].(Name)
			if cf["CFM"] == nil || method == "None" {
				continue
			}
			if cfLenObj := cf["Length"]; cfLenObj != nil {
				cfLen, ok := cfLenObj.(Integer)
				if !ok {
					return fmt.Errorf("invalid crypt filter key length")
				}
				if cfLen >= 40 && cfLen <= 128 && cfLen%8 == 0 {
					length = int64(cfLen)
					break
				}
				if cfLen < 5 || cfLen > 16 {
					return fmt.Errorf("invalid encryption key length")
				}
				length = int64(cfLen) * 8
				break
			}
			if method == "AESV2" {
				break
			}
		}
	}
	if length < 40 || length > 128 || length%8 != 0 || v == 1 && length != 40 {
		return fmt.Errorf("invalid encryption key length")
	}
	ownerObj, err := r.Resolve(dict["O"])
	if err != nil {
		return err
	}
	userObj, err := r.Resolve(dict["U"])
	if err != nil {
		return err
	}
	permObj, err := r.Resolve(dict["P"])
	if err != nil {
		return err
	}
	owner, ook := ownerObj.(String)
	user, uok := userObj.(String)
	permissions, pok := permObj.(Integer)
	idObject, err := r.Resolve(r.Trailer["ID"])
	if err != nil {
		return err
	}
	ids, _ := idObject.(Array)
	if !ook || !uok || len(owner) != 32 || len(user) != 32 || !pok || permissions < -1<<31 || permissions > 1<<32-1 || len(ids) != 2 {
		return fmt.Errorf("invalid standard encryption parameters")
	}
	firstID, err := r.Resolve(ids[0])
	if err != nil {
		return err
	}
	id, ok := firstID.(String)
	if !ok {
		return fmt.Errorf("invalid encryption file identifier")
	}
	s.info.Permissions = uint32(permissions)
	n := int(length / 8)
	key := s.authenticateUser(password, owner, user, id, n)
	paddedPass := padPassword(password)
	ownerKey := md5.Sum(paddedPass)
	clear(paddedPass)
	if revision >= 3 {
		for range 50 {
			ownerKey = md5.Sum(ownerKey[:])
		}
	}
	defer clear(ownerKey[:])
	decoded := bytes.Clone(owner)
	defer clear(decoded)
	for i := 0; i == 0 || revision >= 3 && i < 20; i++ {
		k := bytes.Clone(ownerKey[:n])
		if revision >= 3 {
			for j := range k {
				k[j] ^= byte(19 - i)
			}
		}
		c, _ := rc4.NewCipher(k)
		clear(k)
		c.XORKeyStream(decoded, decoded)
	}
	if ownerKey := s.authenticateUser(decoded, owner, user, id, n); ownerKey != nil {
		clear(key)
		key, s.info.Owner = ownerKey, true
	}
	if key == nil {
		return ErrPassword
	}
	s.key = key
	defer func() {
		if r.security != s {
			clear(s.key)
		}
	}()
	for _, name := range []Name{s.streamFilter, s.stringFilter, s.embeddedFilter} {
		if _, err := s.cryptMethod(name); err != nil {
			return err
		}
	}
	r.security = s
	return nil
}

// securityFilters 在认证前解析加密过滤器的间接字典，不改变原始加密参数
// 入参: object CF字典或间接引用
// 返回: Dictionary 已解析的字典, error 引用或类型错误
func (r *Reader) securityFilters(object Object) (Dictionary, error) {
	if object == nil {
		return nil, nil
	}
	value, err := r.Resolve(object)
	if err != nil {
		return nil, err
	}
	dict, ok := value.(Dictionary)
	if !ok {
		return nil, fmt.Errorf("invalid crypt filter dictionary")
	}
	result := make(Dictionary, len(dict))
	for name, entry := range dict {
		value, err := r.Resolve(entry)
		if err != nil {
			return nil, err
		}
		filter, ok := value.(Dictionary)
		if !ok {
			return nil, fmt.Errorf("invalid crypt filter %s dictionary", name)
		}
		copied := make(Dictionary, len(filter))
		for key, item := range filter {
			resolved, err := r.Resolve(item)
			if err != nil {
				return nil, err
			}
			copied[key] = resolved
		}
		if r.warning != nil {
			if length, ok := copied["Length"].(Integer); ok && ((copied["CFM"] == Name("AESV2") && length == 128) || (copied["CFM"] == Name("AESV3") && length == 256)) {
				copied["Length"] = length / 8
				r.warning(Diagnostic{Message: fmt.Sprintf("crypt filter %s Length is in bits; equivalent byte length retained", name)})
			}
		}
		result[name] = copied
	}
	return result, nil
}

// openAES256Security 认证R5/R6密码并校验AES-256文件密钥和权限
// 入参: dict 加密字典, password 已编码密码, revision 安全处理器版本, unencrypted 豁免加密引用集合
// 返回: error 认证或参数错误
func (r *Reader) openAES256Security(dict Dictionary, password []byte, revision int, unencrypted map[Reference]bool) error {
	lengthObj, err := r.Resolve(dict["Length"])
	if err != nil {
		return err
	}
	length := int64(256)
	if lengthObj != nil {
		n, ok := lengthObj.(Integer)
		if !ok {
			return fmt.Errorf("invalid AES-256 key length")
		}
		length = int64(n)
	}
	if length != 256 {
		return fmt.Errorf("invalid AES-256 key length")
	}
	values := make(map[Name][]byte, 5)
	for _, field := range []struct {
		name Name
		size int
	}{{"U", 48}, {"UE", 32}, {"Perms", 16}, {"O", 48}, {"OE", 32}} {
		name, size := field.name, field.size
		resolved, err := r.Resolve(dict[name])
		if err != nil {
			return err
		}
		value, ok := resolved.(String)
		if r.warning != nil && ok && (name == "O" || name == "U") && len(value) > size {
			r.warning(Diagnostic{Message: fmt.Sprintf("AES-256 %s entry has trailing bytes; authenticating the first %d bytes", name, size)})
			value = value[:size]
		}
		if !ok || len(value) != size {
			if r.warning != nil && (name == "O" || name == "OE") {
				values[name] = nil
				continue
			}
			return fmt.Errorf("invalid AES-256 %s entry", name)
		}
		values[name] = value
	}
	permObj, err := r.Resolve(dict["P"])
	if err != nil {
		return err
	}
	permissions, ok := permObj.(Integer)
	if !ok || permissions < -1<<31 || permissions > 1<<32-1 {
		return fmt.Errorf("invalid AES-256 permissions")
	}
	s := &standardSecurity{info: EncryptionInfo{Revision: revision, Permissions: uint32(permissions)}, encryptMetadata: true, streamFilter: "Identity", stringFilter: "Identity", embeddedFilter: "Identity", unencrypted: unencrypted}
	metaObj, err := r.Resolve(dict["EncryptMetadata"])
	if err != nil {
		return err
	}
	if metaObj != nil {
		flag, ok := metaObj.(Boolean)
		if !ok {
			return fmt.Errorf("invalid EncryptMetadata")
		}
		s.encryptMetadata = bool(flag)
	}
	filters, err := r.securityFilters(dict["CF"])
	if err != nil {
		return err
	}
	s.filters = filters
	for _, entry := range []struct {
		name   Name
		target *Name
	}{{"StmF", &s.streamFilter}, {"StrF", &s.stringFilter}} {
		value, err := r.Resolve(dict[entry.name])
		if err != nil {
			return err
		}
		if value != nil {
			*entry.target, ok = value.(Name)
			if !ok {
				return fmt.Errorf("invalid %s crypt filter", entry.name)
			}
		}
	}
	s.embeddedFilter = s.streamFilter
	effObj, err := r.Resolve(dict["EFF"])
	if err != nil {
		return err
	}
	if effObj != nil {
		s.embeddedFilter, ok = effObj.(Name)
		if !ok {
			return fmt.Errorf("invalid embedded file crypt filter")
		}
	}
	password = password[:min(len(password), 127)]
	user, owner := values["U"], values["O"]
	ownerValid := false
	if len(owner) == 48 && len(values["OE"]) == 32 {
		validation := aes256PasswordHash(password, owner[32:40], user, revision)
		ownerValid = subtle.ConstantTimeCompare(validation, owner[:32]) == 1
		clear(validation)
	}
	entry, encrypted, extra := owner, values["OE"], user
	if ownerValid {
		s.info.Owner = true
	} else {
		validation := aes256PasswordHash(password, user[32:40], nil, revision)
		userValid := subtle.ConstantTimeCompare(validation, user[:32]) == 1
		clear(validation)
		if !userValid {
			return ErrPassword
		}
		entry, encrypted, extra = user, values["UE"], nil
		if len(owner) != 48 || len(values["OE"]) != 32 {
			r.warning(Diagnostic{Message: "invalid AES-256 owner entries unused after successful user authentication"})
		}
	}
	wrapping := aes256PasswordHash(password, entry[40:48], extra, revision)
	defer clear(wrapping)
	block, _ := aes.NewCipher(wrapping)
	s.key = make([]byte, 32)
	cipher.NewCBCDecrypter(block, make([]byte, aes.BlockSize)).CryptBlocks(s.key, encrypted)
	valid := false
	defer func() {
		if !valid {
			clear(s.key)
		}
	}()
	block, _ = aes.NewCipher(s.key)
	var plain [16]byte
	block.Decrypt(plain[:], values["Perms"])
	defer clear(plain[:])
	metadata := byte('F')
	if s.encryptMetadata {
		metadata = 'T'
	}
	if binary.LittleEndian.Uint32(plain[:4]) != s.info.Permissions || !bytes.Equal(plain[4:8], []byte{255, 255, 255, 255}) || plain[8] != metadata || string(plain[9:12]) != "adb" {
		return fmt.Errorf("invalid AES-256 permissions authentication")
	}
	s.aes256Block = block
	for _, name := range []Name{s.streamFilter, s.stringFilter, s.embeddedFilter} {
		if _, err := s.cryptMethod(name); err != nil {
			return err
		}
	}
	r.security = s
	valid = true
	return nil
}

// deriveObjectKey 零堆分配派生指定间接对象与过滤器的密钥并复用AES块，AESV3直接复用预建aes256Block
// 入参: ref 对象引用, name 加密过滤器名称, out 输出派生结果
// 返回: error 过滤器或密钥派生错误
func (s *standardSecurity) deriveObjectKey(ref Reference, name Name, out *derivedObjectKey) error {
	method, err := s.cryptMethod(name)
	if err != nil {
		return err
	}
	out.method = method
	if method == "Identity" {
		out.ready = true
		return nil
	}
	if method == "AESV3" {
		blk := s.aes256Block
		if blk == nil {
			blk, err = aes.NewCipher(s.key)
			if err != nil {
				return err
			}
		}
		out.block = blk
		out.ready = true
		return nil
	}
	var seedBuf [32]byte
	var seed []byte
	need := len(s.key) + 5
	if method == "AESV2" {
		need += 4
	}
	if need <= len(seedBuf) {
		seed = seedBuf[:need]
	} else {
		seed = make([]byte, need)
	}
	n := copy(seed, s.key)
	seed[n] = byte(ref.Number)
	seed[n+1] = byte(ref.Number >> 8)
	seed[n+2] = byte(ref.Number >> 16)
	seed[n+3] = byte(ref.Generation)
	seed[n+4] = byte(ref.Generation >> 8)
	n += 5
	if method == "AESV2" {
		seed[n], seed[n+1], seed[n+2], seed[n+3] = 's', 'A', 'l', 'T'
	}
	sum := md5.Sum(seed)
	clear(seed)
	out.keyLen = min(len(s.key)+5, 16)
	copy(out.keyBuf[:out.keyLen], sum[:out.keyLen])
	clear(sum[:])
	if method == "AESV2" {
		blk, err := aes.NewCipher(out.keyBuf[:out.keyLen])
		if err != nil {
			clear(out.keyBuf[:out.keyLen])
			return err
		}
		out.block = blk
	}
	out.ready = true
	return nil
}

// encryptWithDerived 使用已派生的对象密钥或预建AES块加密数据，复用4KiB随机IV缓冲
// 入参: data 原始数据, dk 已派生对象密钥
// 返回: []byte 加密数据, error 加密错误
func (s *standardSecurity) encryptWithDerived(data []byte, dk *derivedObjectKey) ([]byte, error) {
	if dk.method == "Identity" {
		return data, nil
	}
	if dk.method == "V2" {
		c, err := rc4.NewCipher(dk.keyBuf[:dk.keyLen])
		if err != nil {
			return nil, err
		}
		result := make([]byte, len(data))
		c.XORKeyStream(result, data)
		return result, nil
	}
	padding := aes.BlockSize - len(data)%aes.BlockSize
	result := make([]byte, aes.BlockSize+len(data)+padding)
	if err := aesIVSource.readIV(result[:aes.BlockSize]); err != nil {
		return nil, err
	}
	copy(result[aes.BlockSize:], data)
	for i := aes.BlockSize + len(data); i < len(result); i++ {
		result[i] = byte(padding)
	}
	cipher.NewCBCEncrypter(dk.block, result[:aes.BlockSize]).CryptBlocks(result[aes.BlockSize:], result[aes.BlockSize:])
	return result, nil
}

// decryptWithDerived 使用已派生的对象密钥或预建AES块解密数据并验证PKCS#7填充
// 入参: data 加密数据, dk 已派生对象密钥
// 返回: []byte 解密数据, error 解密错误
func (s *standardSecurity) decryptWithDerived(data []byte, dk *derivedObjectKey) ([]byte, error) {
	if dk.method == "Identity" {
		return data, nil
	}
	if dk.method == "V2" {
		c, err := rc4.NewCipher(dk.keyBuf[:dk.keyLen])
		if err != nil {
			return nil, err
		}
		out := make([]byte, len(data))
		c.XORKeyStream(out, data)
		return out, nil
	}
	if len(data) == 0 {
		return nil, nil
	}
	if len(data) < 2*aes.BlockSize || len(data)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("invalid AES encrypted data length")
	}
	out := make([]byte, len(data)-aes.BlockSize)
	cipher.NewCBCDecrypter(dk.block, data[:aes.BlockSize]).CryptBlocks(out, data[aes.BlockSize:])
	padding := int(out[len(out)-1])
	if padding == 0 || padding > aes.BlockSize {
		return nil, fmt.Errorf("invalid AES padding")
	}
	for _, b := range out[len(out)-padding:] {
		if int(b) != padding {
			return nil, fmt.Errorf("invalid AES padding")
		}
	}
	return out[:len(out)-padding], nil
}

// encryptBytes 使用文件密钥与对象引用加密输出数据，并发安全且每次独立生成随机AES IV
// 入参: data 原始数据, ref 对象引用, name 加密过滤器名称
// 返回: []byte 加密数据, error 加密错误
func (s *standardSecurity) encryptBytes(data []byte, ref Reference, name Name) ([]byte, error) {
	var dk derivedObjectKey
	if err := s.deriveObjectKey(ref, name, &dk); err != nil {
		return nil, err
	}
	defer clear(dk.keyBuf[:dk.keyLen])
	return s.encryptWithDerived(data, &dk)
}

// streamFilterForDict 按ISO 32000流字典规则确定流加密过滤器名称，自动豁免XRef、外部文件流及未加密Metadata流
// 入参: dict 流字典
// 返回: Name 有效加密过滤器名称, error 过滤器参数错误
func (s *standardSecurity) streamFilterForDict(dict Dictionary) (Name, error) {
	if s == nil || dict == nil {
		return "Identity", nil
	}
	if dict["Type"] == Name("XRef") || dict["F"] != nil {
		return "Identity", nil
	}
	if dict["Type"] == Name("Metadata") && !s.encryptMetadata {
		return "Identity", nil
	}
	if s.info.Revision >= 4 {
		switch f := dict["Filter"].(type) {
		case Name:
			if f == Name("Crypt") {
				if dp, ok := dict["DecodeParms"].(Dictionary); ok && dp["Name"] != nil {
					if name, ok := dp["Name"].(Name); ok {
						return name, nil
					}
					return "", fmt.Errorf("invalid stream crypt filter")
				}
				return "Identity", nil
			}
		case Array:
			if len(f) > 0 && f[0] == Name("Crypt") {
				if dpArr, ok := dict["DecodeParms"].(Array); ok && len(dpArr) > 0 {
					if dp, ok := dpArr[0].(Dictionary); ok && dp["Name"] != nil {
						if name, ok := dp["Name"].(Name); ok {
							return name, nil
						}
						return "", fmt.Errorf("invalid stream crypt filter")
					}
				}
				return "Identity", nil
			}
		}
	}
	return s.streamFilter, nil
}

// encryptObjectStrings 按写时复制递归加密PDF对象中的直接字符串，绝不修改调用方原始容器并豁免签名值
// 入参: value PDF对象, ref 所属间接对象引用
// 返回: Object 加密后的对象, error 加密错误
func (s *standardSecurity) encryptObjectStrings(value Object, ref Reference) (Object, error) {
	if s == nil || s.stringFilter == "Identity" || value == nil {
		return value, nil
	}
	var dk derivedObjectKey
	defer clear(dk.keyBuf[:dk.keyLen])
	enc, _, err := s.encryptObjectStringsRec(value, ref, &dk, nil)
	return enc, err
}

// encryptObjectStringsRec 递归加密PDF对象树中的全部直接字符串并复用按ref派生一次的密钥块，通过活动指针集防循环引用
// 入参: value PDF对象, ref 所属间接对象引用, dk 懒派生对象密钥槽, active 活动容器集合
// 返回: Object 加密后的对象, bool 对象或其子树是否发生变更, error 加密或循环引用错误
func (s *standardSecurity) encryptObjectStringsRec(value Object, ref Reference, dk *derivedObjectKey, active map[objectHashNode]struct{}) (Object, bool, error) {
	switch v := value.(type) {
	case String:
		if !dk.ready {
			if err := s.deriveObjectKey(ref, s.stringFilter, dk); err != nil {
				return nil, false, err
			}
		}
		enc, err := s.encryptWithDerived([]byte(v), dk)
		if err != nil {
			return nil, false, err
		}
		return String(enc), true, nil
	case Array:
		if len(v) > 0 {
			key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
			if _, seen := active[key]; seen {
				return nil, false, fmt.Errorf("cyclic PDF object reference")
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		var cloned Array
		for i, item := range v {
			enc, changed, err := s.encryptObjectStringsRec(item, ref, dk, active)
			if err != nil {
				return nil, false, err
			}
			if changed {
				if cloned == nil {
					cloned = slices.Clone(v)
				}
				cloned[i] = enc
			}
		}
		if cloned != nil {
			return cloned, true, nil
		}
		return v, false, nil
	case Dictionary:
		if len(v) > 0 {
			key := objectHashNode{ptr: dictPointer(v), kind: 2}
			if _, seen := active[key]; seen {
				return nil, false, fmt.Errorf("cyclic PDF object reference")
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		skipContents := false
		if v["Contents"] != nil {
			if (v["ByteRange"] != nil && v["Filter"] != nil) || v["Type"] == Name("Sig") || v["Type"] == Name("DocTimeStamp") {
				skipContents = true
			}
		}
		var cloned Dictionary
		for key, item := range v {
			if key == "Contents" && skipContents {
				continue
			}
			enc, changed, err := s.encryptObjectStringsRec(item, ref, dk, active)
			if err != nil {
				return nil, false, err
			}
			if changed {
				if cloned == nil {
					cloned = maps.Clone(v)
				}
				cloned[key] = enc
			}
		}
		if cloned != nil {
			return cloned, true, nil
		}
		return v, false, nil
	default:
		return value, false, nil
	}
}

// authenticateUser 按标准安全处理器算法2、4、5验证用户密码并派生文件密钥
// 入参: password 密码, owner 所有者条目, user 用户条目, id 文件标识, n 密钥字节数
// 返回: []byte 文件密钥，认证失败时为nil
func (s *standardSecurity) authenticateUser(password, owner, user, id []byte, n int) []byte {
	h := md5.New()
	padded := padPassword(password)
	h.Write(padded)
	clear(padded)
	h.Write(owner)
	var p [4]byte
	binary.LittleEndian.PutUint32(p[:], s.info.Permissions)
	h.Write(p[:])
	h.Write(id)
	if s.info.Revision >= 4 && !s.encryptMetadata {
		h.Write([]byte{255, 255, 255, 255})
	}
	digest := h.Sum(nil)
	defer clear(digest)
	if s.info.Revision >= 3 {
		for range 50 {
			sum := md5.Sum(digest[:n])
			copy(digest[:len(sum)], sum[:])
			clear(sum[:])
		}
	}
	key := bytes.Clone(digest[:n])
	check := bytes.Clone(passwordPadding[:])
	if s.info.Revision >= 3 {
		h.Reset()
		h.Write(check)
		h.Write(id)
		check = h.Sum(nil)
	}
	for i := 0; i == 0 || s.info.Revision >= 3 && i < 20; i++ {
		k := bytes.Clone(key)
		for j := range k {
			k[j] ^= byte(i)
		}
		c, _ := rc4.NewCipher(k)
		clear(k)
		c.XORKeyStream(check, check)
	}
	if subtle.ConstantTimeCompare(check, user[:len(check)]) != 1 {
		clear(key)
		return nil
	}
	return key
}

// cryptMethod 解析命名加密过滤器并检查密钥长度
// 入参: name 过滤器名称
// 返回: Name 加密方法, error 过滤器错误
func (s *standardSecurity) cryptMethod(name Name) (Name, error) {
	if name == "Identity" {
		return name, nil
	}
	if s.info.Revision < 4 {
		if name != "V2" {
			return "", fmt.Errorf("unsupported crypt filter %s for encryption revision %d", name, s.info.Revision)
		}
		return "V2", nil
	}
	dict, ok := s.filters[name].(Dictionary)
	if !ok {
		return "", fmt.Errorf("missing crypt filter %s", name)
	}
	method, ok := dict["CFM"].(Name)
	if dict["CFM"] == nil || method == "None" {
		return "Identity", nil
	}
	if !ok || method != "V2" && method != "AESV2" && method != "AESV3" {
		return "", &UnsupportedError{Feature: "crypt filter method"}
	}
	if (s.info.Revision >= 5) != (method == "AESV3") {
		return "", fmt.Errorf("crypt filter does not match encryption revision")
	}
	length, err := integerDefault(dict, "Length", int64(len(s.key)))
	if err == nil && length == int64(len(s.key))*8 {
		length = int64(len(s.key))
	}
	if err != nil || length != int64(len(s.key)) || method == "AESV2" && length != 16 || method == "AESV3" && length != 32 {
		return "", fmt.Errorf("invalid crypt filter key length")
	}
	return method, nil
}

// decryptBytes 按对象编号和代数解密RC4或AES数据并验证填充
// 入参: data 加密数据, ref 所属对象, name 过滤器名称
// 返回: []byte 解密数据, error 解密错误
func (s *standardSecurity) decryptBytes(data []byte, ref Reference, name Name) ([]byte, error) {
	var dk derivedObjectKey
	if err := s.deriveObjectKey(ref, name, &dk); err != nil {
		return nil, err
	}
	defer clear(dk.keyBuf[:dk.keyLen])
	return s.decryptWithDerived(data, &dk)
}

// decryptObject 解密直接字符串与流，保留签名值和交叉引用流
// 入参: r 阅读器, value 对象, ref 所属间接引用, embedded 是否按内嵌文件流过滤器解密
// 返回: Object 解密对象, error 解密错误
func (s *standardSecurity) decryptObject(r *Reader, value Object, ref Reference, embedded bool) (Object, error) {
	var dk derivedObjectKey
	defer clear(dk.keyBuf[:dk.keyLen])
	return s.decryptObjectRec(r, value, ref, embedded, &dk, nil)
}

// decryptObjectRec 递归解密直接字符串与流并复用按ref派生一次的密钥块，保留签名值和交叉引用流并通过活动指针集防循环引用
// 入参: r 阅读器, value 对象, ref 所属间接引用, embedded 是否按内嵌文件流过滤器解密, dk 懒派生对象密钥槽, active 活动容器集合
// 返回: Object 解密对象, error 解密错误
func (s *standardSecurity) decryptObjectRec(r *Reader, value Object, ref Reference, embedded bool, dk *derivedObjectKey, active map[objectHashNode]struct{}) (Object, error) {
	switch v := value.(type) {
	case String:
		if !dk.ready {
			if err := s.deriveObjectKey(ref, s.stringFilter, dk); err != nil {
				return nil, err
			}
		}
		data, err := s.decryptWithDerived(v, dk)
		return String(data), err
	case Array:
		if len(v) > 0 {
			key := objectHashNode{ptr: reflect.ValueOf(v).Pointer(), kind: 1, n: len(v)}
			if _, seen := active[key]; seen {
				return nil, fmt.Errorf("decrypt object %d %d: cyclic object reference", ref.Number, ref.Generation)
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		for i, item := range v {
			decoded, err := s.decryptObjectRec(r, item, ref, false, dk, active)
			if err != nil {
				return nil, err
			}
			v[i] = decoded
		}
	case Dictionary:
		if len(v) > 0 {
			key := objectHashNode{ptr: dictPointer(v), kind: 2}
			if _, seen := active[key]; seen {
				return nil, fmt.Errorf("decrypt object %d %d: cyclic object reference", ref.Number, ref.Generation)
			}
			if active == nil {
				active = make(map[objectHashNode]struct{}, 8)
			}
			active[key] = struct{}{}
			defer delete(active, key)
		}
		skipContents := false
		if v["Contents"] != nil {
			if v["ByteRange"] != nil && v["Filter"] != nil {
				skipContents = true
			} else if v["Type"] != nil {
				dictType, err := resolveObjectType(r, v["Type"], ref)
				if err != nil {
					return nil, fmt.Errorf("decrypt object %d %d /Type: %w", ref.Number, ref.Generation, err)
				}
				skipContents = dictType == Name("Sig") || dictType == Name("DocTimeStamp")
			}
		}
		for name, item := range v {
			if name == "Contents" && skipContents {
				continue
			}
			decoded, err := s.decryptObjectRec(r, item, ref, false, dk, active)
			if err != nil {
				return nil, fmt.Errorf("decrypt object %d %d /%s: %w", ref.Number, ref.Generation, name, err)
			}
			v[name] = decoded
		}
	case *Stream:
		streamType, err := resolveObjectType(r, v.Dictionary["Type"], ref)
		if err != nil {
			return nil, fmt.Errorf("decrypt stream %d %d /Type: %w", ref.Number, ref.Generation, err)
		}
		if streamType == Name("XRef") {
			return v, nil
		}
		if _, err := s.decryptObjectRec(r, v.Dictionary, ref, false, dk, active); err != nil {
			return nil, err
		}
		name := s.streamFilter
		if embedded || streamType == Name("EmbeddedFile") {
			name = s.embeddedFilter
		}
		if streamType == Name("Metadata") && !s.encryptMetadata {
			name = "Identity"
		}
		filters, params, err := v.filterChain(r)
		if err != nil {
			return nil, err
		}
		for i, filter := range filters {
			if filter != Name("Crypt") {
				continue
			}
			if s.info.Revision < 4 {
				return nil, fmt.Errorf("Crypt stream filter requires encryption revision 4 or higher")
			}
			if i != 0 {
				return nil, fmt.Errorf("Crypt must be the first stream filter")
			}
			name = "Identity"
			if dict, ok := params[i].(Dictionary); ok && dict["Name"] != nil {
				name, ok = dict["Name"].(Name)
				if !ok {
					return nil, fmt.Errorf("invalid Crypt filter name")
				}
			}
		}
		if v.Dictionary["F"] != nil {
			name = "Identity"
		}
		if len(v.Data) == aes.BlockSize && r.warning != nil {
			method, err := s.cryptMethod(name)
			if err != nil {
				return nil, fmt.Errorf("decrypt stream %d %d: %w", ref.Number, ref.Generation, err)
			}
			if method == "AESV2" || method == "AESV3" {
				r.warning(Diagnostic{Message: fmt.Sprintf("authenticated IV-only AES stream %d %d decoded as empty without changing source bytes", ref.Number, ref.Generation)})
				v.Data = nil
				v.decrypted = true
				return v, nil
			}
		}
		if name == s.stringFilter && dk.ready {
			v.Data, err = s.decryptWithDerived(v.Data, dk)
		} else {
			v.Data, err = s.decryptBytes(v.Data, ref, name)
		}
		if err != nil {
			return nil, fmt.Errorf("decrypt stream %d %d: %w", ref.Number, ref.Generation, err)
		}
		v.decrypted = true
	}
	return value, nil
}
