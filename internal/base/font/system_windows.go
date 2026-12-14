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

//go:build windows

package font

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

// Windows注册表字体查询所需常量
const (
	winRegSZ       = 1
	winRegExpandSZ = 2
	winKeyRead     = 0x20019
	winErrNoMore   = 259
	winErrMoreData = 234
	winHKCU        = syscall.Handle(0x80000001)
	winHKLM        = syscall.Handle(0x80000002)
	winFontsSubKey = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Fonts`
)

// Windows系统DLL与注册表及环境变量展开入口
var (
	modAdvapi32                   = syscall.NewLazyDLL("advapi32.dll")
	procRegOpenKeyExW             = modAdvapi32.NewProc("RegOpenKeyExW")
	procRegEnumValueW             = modAdvapi32.NewProc("RegEnumValueW")
	procRegCloseKey               = modAdvapi32.NewProc("RegCloseKey")
	modKernel32                   = syscall.NewLazyDLL("kernel32.dll")
	procExpandEnvironmentStringsW = modKernel32.NewProc("ExpandEnvironmentStringsW")
)

// getSystemFontRefs 按需读取Windows字体注册表建立轻量名称到路径索引，不打开字体文件
var getSystemFontRefs = sync.OnceValue(func() []systemFontRef {
	win := os.Getenv("WINDIR")
	if win == "" {
		win = `C:\Windows`
	}
	sysDir := filepath.Join(win, "Fonts")
	userDir := ""
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		userDir = filepath.Join(local, "Microsoft", "Windows", "Fonts")
	}
	seen := make(map[string]bool)
	var refs []systemFontRef
	refs = appendWindowsRegFonts(refs, seen, winHKLM, sysDir)
	if userDir != "" {
		refs = appendWindowsRegFonts(refs, seen, winHKCU, userDir)
	}
	return refs
})

// appendWindowsRegFonts 枚举指定注册表根键下的Fonts表项并追加到轻量索引
// 入参: dst 结果切片, seen 已收录路径集合, root 根键句柄, defaultDir 相对路径基准目录
// 返回: []systemFontRef 追加后的索引切片
func appendWindowsRegFonts(dst []systemFontRef, seen map[string]bool, root syscall.Handle, defaultDir string) []systemFontRef {
	subKey, err := syscall.UTF16PtrFromString(winFontsSubKey)
	if err != nil {
		return dst
	}
	var key syscall.Handle
	ret, _, _ := procRegOpenKeyExW.Call(uintptr(root), uintptr(unsafe.Pointer(subKey)), 0, winKeyRead, uintptr(unsafe.Pointer(&key)))
	if ret != 0 {
		return dst
	}
	defer procRegCloseKey.Call(uintptr(key))
	nameBuf := make([]uint16, 256)
	dataBuf := make([]byte, 512)
	for index := uint32(0); ; index++ {
		nameLen := uint32(len(nameBuf))
		dataLen := uint32(len(dataBuf))
		var valType uint32
		r, _, _ := procRegEnumValueW.Call(
			uintptr(key),
			uintptr(index),
			uintptr(unsafe.Pointer(&nameBuf[0])),
			uintptr(unsafe.Pointer(&nameLen)),
			0,
			uintptr(unsafe.Pointer(&valType)),
			uintptr(unsafe.Pointer(&dataBuf[0])),
			uintptr(unsafe.Pointer(&dataLen)),
		)
		if r == winErrMoreData {
			if int(nameLen)+1 > len(nameBuf) {
				nameBuf = make([]uint16, nameLen+1)
			}
			if int(dataLen)+2 > len(dataBuf) {
				dataBuf = make([]byte, dataLen+2)
			}
			nameLen = uint32(len(nameBuf))
			dataLen = uint32(len(dataBuf))
			r, _, _ = procRegEnumValueW.Call(
				uintptr(key),
				uintptr(index),
				uintptr(unsafe.Pointer(&nameBuf[0])),
				uintptr(unsafe.Pointer(&nameLen)),
				0,
				uintptr(unsafe.Pointer(&valType)),
				uintptr(unsafe.Pointer(&dataBuf[0])),
				uintptr(unsafe.Pointer(&dataLen)),
			)
		}
		if r == winErrNoMore {
			break
		}
		if r != 0 || (valType != winRegSZ && valType != winRegExpandSZ) || dataLen < 2 {
			continue
		}
		displayName := syscall.UTF16ToString(nameBuf[:nameLen])
		u16Len := int(dataLen / 2)
		rawVal := syscall.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(&dataBuf[0])), u16Len))
		rawVal = strings.TrimSpace(rawVal)
		if valType == winRegExpandSZ {
			rawVal = strings.TrimSpace(expandWindowsEnv(rawVal))
		}
		if rawVal == "" {
			continue
		}
		fullPath := rawVal
		if !filepath.IsAbs(fullPath) {
			fullPath = filepath.Join(defaultDir, fullPath)
		}
		if !isFontFileName(fullPath) {
			continue
		}
		keyPath := strings.ToLower(fullPath)
		if seen[keyPath] {
			continue
		}
		seen[keyPath] = true
		dst = append(dst, makeSystemFontRef(displayName, fullPath))
	}
	return dst
}

// expandWindowsEnv 展开Windows注册表REG_EXPAND_SZ中的环境变量占位符
// 入参: raw 待展开字符串
// 返回: string 展开后的字符串
func expandWindowsEnv(raw string) string {
	if !strings.ContainsRune(raw, '%') {
		return raw
	}
	src, err := syscall.UTF16PtrFromString(raw)
	if err != nil {
		return raw
	}
	buf := make([]uint16, len(raw)+128)
	n, _, _ := procExpandEnvironmentStringsW.Call(uintptr(unsafe.Pointer(src)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return raw
	}
	if int(n) > len(buf) {
		buf = make([]uint16, n)
		n, _, _ = procExpandEnvironmentStringsW.Call(uintptr(unsafe.Pointer(src)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n == 0 || int(n) > len(buf) {
			return raw
		}
	}
	return syscall.UTF16ToString(buf[:n])
}

// makeSystemFontRef 从Windows注册表显示名与文件路径构造轻量匹配索引项
// 入参: displayName 注册表显示名, fullPath 完整字体路径
// 返回: systemFontRef 轻量索引项
func makeSystemFontRef(displayName, fullPath string) systemFontRef {
	clean := displayName
	if idx := strings.LastIndexByte(clean, '('); idx > 0 && strings.HasSuffix(strings.TrimSpace(clean), ")") {
		clean = strings.TrimSpace(clean[:idx])
	}
	baseLower := strings.ToLower(filepath.Base(fullPath))
	seenNorm := make(map[string]bool)
	seenBase := make(map[string]bool)
	var norms, bases []string
	add := func(s string) {
		n := normalizeFontName(s)
		if n != "" && !seenNorm[n] {
			seenNorm[n] = true
			norms = append(norms, n)
			bn := stripStyleSuffixes(n)
			if bn != "" && !seenBase[bn] {
				seenBase[bn] = true
				bases = append(bases, bn)
			}
		}
	}
	for _, part := range strings.Split(clean, "&") {
		add(part)
	}
	add(strings.TrimSuffix(baseLower, filepath.Ext(baseLower)))
	return systemFontRef{
		path:      fullPath,
		baseLower: baseLower,
		normNames: norms,
		baseNames: bases,
	}
}
