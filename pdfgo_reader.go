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
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
)

// objectStreamCacheSlots 限制单个Reader共享或本地缓存的对象流最大槽位数
const objectStreamCacheSlots = 64

// objStmCacheShards 定义共享对象流缓存分段锁与singleflight分片数，必须为2的幂
const objStmCacheShards = 16

// objectCacheShards 定义大文档对象缓存分段锁分片数，必须为2的幂
const objectCacheShards = 64

// objectCacheSmallShards 定义小文档对象缓存分段锁分片数，必须为2的幂
const objectCacheSmallShards = 4

// objectCacheSmallThreshold 定义启用轻量分片缓存的交叉引用条目数阈值
const objectCacheSmallThreshold = 2048

// objFlightShards 定义跨Fork非压缩对象singleflight锁分片数，必须为2的幂
const objFlightShards = 32

// objectCacheBudget 默认限制Reader常驻非流对象总字节上限
const objectCacheBudget = 16 << 20

// streamCacheBudget 默认限制Reader常驻流对象总字节上限
const streamCacheBudget = 32 << 20

// streamingObjectCacheBudget 定义流式缓存策略下的非流对象总字节上限
const streamingObjectCacheBudget = 6 << 20

// streamingStreamCacheBudget 定义流式缓存策略下的流对象总字节上限
const streamingStreamCacheBudget = 8 << 20

// smallStreamInlineLimit 定义indirect单窗口合并读取的小流字节阈值
const smallStreamInlineLimit = 32 << 10

// imageStreamCacheThreshold 定义默认模式下原始图像流允许进入streamCache的字节阈值，超出则旁路缓存直交GC
const imageStreamCacheThreshold = 256 << 10

// streamingImageStreamCacheThreshold 定义流式模式下原始图像流允许进入streamCache的字节阈值，小图标可跨页复用，大图直交GC
const streamingImageStreamCacheThreshold = 32 << 10

// objectStreamCacheLimit 默认限制多个对象流的解码缓存
const objectStreamCacheLimit = 64 << 20

// streamingObjectStreamCacheSlots 定义流式缓存策略下的对象流缓存保底槽数
const streamingObjectStreamCacheSlots = 32

// streamingObjectStreamCacheLimit 定义流式缓存策略下的对象流解码缓存字节上限
const streamingObjectStreamCacheLimit = 16 << 20

// xrefDenseMax 控制交叉引用稠密切片布局上界，超出编号自动存入稀疏表且不限制总条目数
const xrefDenseMax = 10_000_000

// parseAtInitialBytes 定义单次对象定位解析的初始预读字节数
const parseAtInitialBytes = 2048

// parseAtPoolMaxBytes 定义parseAtScratch池化复用的临时缓冲最大字节数，超出由GC即时回收
const parseAtPoolMaxBytes = 16 << 10

// 缓存策略枚举
const (
	CacheDefault CachePolicy = iota
	CacheStreaming
)

// parserBufioPool 复用流式解析器的32KiB缓冲读取器，消除大对象与XRef表重复扫描
var parserBufioPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, 32<<10)
	},
}

// parseAtScratchPool 复用单次对象定位解析状态、初始2KiB预读缓冲与中小对象临时缓冲，消除频繁parseAt堆逃逸
var parseAtScratchPool = sync.Pool{
	New: func() any {
		return new(parseAtScratch)
	},
}

// Reader 读取PDF对象，方法不可并发调用，返回对象不可并发修改
type Reader struct {
	Version            string
	Trailer            Dictionary
	source             io.ReaderAt
	size               int64
	originalSource     io.ReaderAt
	originalSize       int64
	closer             io.Closer
	xref               *xrefTable
	xrefData           *xrefStore
	shared             *readerSharedCache
	cache              *objectCache
	loading            map[Reference]bool
	loadingFonts       map[Reference]bool
	destinations       map[string]Object
	legacyDestinations Dictionary
	fonts              map[Reference]*Font
	fontNodes          map[Reference]*localFontNode
	fontLRUHead        *localFontNode
	fontLRUTail        *localFontNode
	fontCacheBytes     int64
	halftones          map[Reference]*Halftone
	halftoneCacheBytes int64
	colorProfiles      map[[32]byte]*iccProfileNode
	colorProfileHand   *iccProfileNode
	iccCacheBytes      int64
	iccByRef           map[iccRefCacheKey]*iccRefNode
	iccRefHand         *iccRefNode
	deviceProfile      *Stream
	objectStreams      [objectStreamCacheSlots]*objectStream
	security           *standardSecurity
	warning            func(Diagnostic)
	textShaper         TextShaper
	decodeWorkers      int
	cachePolicy        CachePolicy
	jbig2Globals       *jbig2GlobalsCache
	owner              *Reader
	ownerHasWarning    bool
	closed             bool
	recoveryIndex      map[int64]xrefEntry
	recoveryTried      bool
	rewriteMaxID       *rewriteMaxIDCache
}

// CachePolicy 控制阅读器的对象与流缓存内存策略
type CachePolicy uint8

// ReaderOptions 配置密码编码、结构诊断、文字整形、默认设备色ICC、解码并发及缓存策略
// Warning非空时诊断并恢复可确定的结构、字体及解码声明（不改源数据，IO/取消/认证错仍返回；绘制诊断由Visitor.Warning控制）
// ShapeText用于横排文本字段、选项及注释标题（nil不生成需整形的外观）；DeviceColorProfile仅作用于同通道未标定设备色，不覆盖显式或Default空间
// Workers控制图像解码并发（0自动，外层并发建议设为1）
// CachePolicy控制默认或流式低内存缓存；ObjectCacheBytes与StreamCacheBytes为0时按策略默认，负值禁用对应常规缓存
type ReaderOptions struct {
	Password           []byte
	PasswordUTF8       bool
	Warning            func(Diagnostic)
	ShapeText          TextShaper
	DeviceColorProfile []byte
	Workers            int
	CachePolicy        CachePolicy
	ObjectCacheBytes   int64
	StreamCacheBytes   int64
}

// objectStream 保存对象流索引、解码数据及实际缓存字节数
type objectStream struct {
	reference   Reference
	data        []byte
	ids         []int64
	indicesOnce sync.Once
	indices     map[int64]int64
	offsets     []int64
	bytes       int64
}

// xrefEntry 保存交叉引用类型、文件偏移或对象流索引，紧凑16字节纯值无指针以规避GC扫描
type xrefEntry struct {
	position   int64
	generation uint32
	kind       uint8
	present    bool
}

// xrefTable 采用连续无指针切片存储稠密对象号，超界稀疏对象号回退辅助map
type xrefTable struct {
	dense  []xrefEntry
	sparse map[int64]xrefEntry
	count  int
}

// objectSecurityError 标记对象解密失败，防止上层边界恢复替换安全错误
type objectSecurityError struct {
	err error
}

// streamCacheKey 区分普通流与按内嵌文件过滤器解密的流缓存条目
type streamCacheKey struct {
	ref      Reference
	embedded bool
}

// objectValueEntry 保存受字节预算控制的非流对象Clock环节点
type objectValueEntry struct {
	key    Reference
	value  Object
	size   int64
	refBit atomic.Uint32
	prev   *objectValueEntry
	next   *objectValueEntry
}

// objectCacheEntry 保存受字节预算控制的流缓存Clock环节点
type objectCacheEntry struct {
	key    streamCacheKey
	value  *Stream
	size   int64
	refBit atomic.Uint32
	prev   *objectCacheEntry
	next   *objectCacheEntry
}

// flightCall 表示正在执行中的去重加载调用
type flightCall[V any] struct {
	done chan struct{}
	val  V
	err  error
}

// singleFlight 为跨Fork并发读取提供泛型去重防惊群调用控制
type singleFlight[K comparable, V any] struct {
	mu    sync.Mutex
	calls map[K]*flightCall[V]
}

// xrefStore 通过原子快照与写时复制支持无锁并发读取交叉引用表
type xrefStore struct {
	mu   sync.Mutex
	curr atomic.Pointer[xrefTable]
}

// fontCacheKey 区分字体引用与宽松恢复模式
type fontCacheKey struct {
	ref     Reference
	lenient bool
}

// cachedFont 保存只读已解析字体及其解析诊断
type cachedFont struct {
	font     *Font
	warnings []Diagnostic
}

// objStmKey 区分对象流引用与宽松恢复模式
type objStmKey struct {
	ref     Reference
	lenient bool
}

// cachedObjStm 保存解压后的只读对象流及其解析诊断
type cachedObjStm struct {
	stream   *objectStream
	warnings []Diagnostic
}

// localFontNode 保存非共享阅读器本地字体LRU链表节点
type localFontNode struct {
	ref  Reference
	cost int64
	prev *localFontNode
	next *localFontNode
}

// sharedFontNode 保存跨Fork共享字体缓存Clock环节点
type sharedFontNode struct {
	key    fontCacheKey
	entry  cachedFont
	cost   int64
	refBit atomic.Uint32
	prev   *sharedFontNode
	next   *sharedFontNode
}

// objStmCacheNode 保存跨Fork共享对象流缓存Clock环节点
type objStmCacheNode struct {
	key    objStmKey
	entry  *cachedObjStm
	refBit atomic.Uint32
	prev   *objStmCacheNode
	next   *objStmCacheNode
}

// objStmSnapSlot 保存对象流分片不可变只读原子快照中的单个条目
type objStmSnapSlot struct {
	key  objStmKey
	node *objStmCacheNode
}

// objStmCacheShard 管理单个对象流缓存分片的原子只读快照、Clock环与singleflight去重状态
type objStmCacheShard struct {
	mu     sync.RWMutex
	items  map[objStmKey]*objStmCacheNode
	hand   *objStmCacheNode
	used   int64
	snap   atomic.Pointer[[]objStmSnapSlot]
	flight singleFlight[objStmKey, *cachedObjStm]
	_      [56]byte
}

// parseAtScratch 池化单次对象定位解析器状态、2KiB初始预读缓冲与中小对象临时缓冲
type parseAtScratch struct {
	parser  objectParser
	initial [parseAtInitialBytes]byte
	extra   []byte
}

// iccRefCacheKey 标识文档内间接引用ICC流的缓存键
type iccRefCacheKey struct {
	ref   Reference
	count int
}

// iccRefCacheEntry 保存间接引用ICC流的已解析结果或v5标记
type iccRefCacheEntry struct {
	space *iccColorSpace
	isV5  bool
}

// iccProfileNode 保存ICC配置Clock缓存循环链表节点
type iccProfileNode struct {
	key    [32]byte
	space  *iccColorSpace
	cost   int64
	refBit atomic.Uint32
	prev   *iccProfileNode
	next   *iccProfileNode
}

// iccRefNode 保存间接引用ICC配置Clock缓存循环链表节点
type iccRefNode struct {
	key    iccRefCacheKey
	entry  iccRefCacheEntry
	refBit atomic.Uint32
	prev   *iccRefNode
	next   *iccRefNode
}

// objFlightShard 为跨Fork非压缩对象加载提供独立分片singleflight，补齐64B缓存行消除伪共享
type objFlightShard struct {
	flight singleFlight[streamCacheKey, Object]
	_      [48]byte
}

// readerSharedCache 保存可跨Fork安全共享的字体、分片对象流、ICC配置缓存及诊断回调互斥锁
type readerSharedCache struct {
	streaming         bool
	warnMu            sync.Mutex
	fontMu            sync.RWMutex
	fonts             map[fontCacheKey]*sharedFontNode
	fontHand          *sharedFontNode
	fontCacheBytes    int64
	fontFlight        singleFlight[fontCacheKey, cachedFont]
	objStmShards      [objStmCacheShards]objStmCacheShard
	objStmSlots       atomic.Int64
	objStmUsed        atomic.Int64
	objStmEvictCursor atomic.Uint32
	iccMu             sync.RWMutex
	colorProfiles     map[[32]byte]*iccProfileNode
	colorProfileHand  *iccProfileNode
	iccByRef          map[iccRefCacheKey]*iccRefNode
	iccRefHand        *iccRefNode
	iccCacheBytes     int64
	iccFlight         singleFlight[[32]byte, *iccColorSpace]
	objFlights        [objFlightShards]objFlightShard
	jbig2Mu           sync.Mutex
	jbig2Globals      atomic.Pointer[jbig2GlobalsCache]
}

// objectCacheShard 管理单个对象缓存分片的读写锁、非流对象Clock环及流Clock环，补齐64B缓存行消除伪共享
type objectCacheShard struct {
	mu      sync.RWMutex
	objects map[Reference]*objectValueEntry
	objHand *objectValueEntry
	objUsed int64
	pinned  map[Reference]Object
	streams map[streamCacheKey]*objectCacheEntry
	hand    *objectCacheEntry
	used    int64
	_       [48]byte
}

// objectCache 使用动态分段锁与抽样Clock算法管理非流对象与流对象有界缓存，实现无写锁读命中
type objectCache struct {
	lifeMu         sync.Mutex
	shared         atomic.Bool
	unshared       atomic.Bool
	closed         atomic.Bool
	origin         *objectCache
	budget         int64
	objBudget      int64
	used           atomic.Int64
	objUsed        atomic.Int64
	objCount       atomic.Int64
	evictCursor    atomic.Uint32
	objEvictCursor atomic.Uint32
	shardMask      uint32
	shards         []objectCacheShard
}

// objStmSnapshotEntry 保存共享对象流缓存快照中的单个条目
type objStmSnapshotEntry struct {
	key    objStmKey
	entry  *cachedObjStm
	refBit uint32
}

// objectStreamSnapshot 保存对象流缓存状态供重写或扫描后恢复
type objectStreamSnapshot struct {
	local  [objectStreamCacheSlots]*objectStream
	shared []objStmSnapshotEntry
}

// Open 打开PDF文件并读取交叉引用
// 入参: path 文件路径
// 返回: *Reader 阅读器, error 错误信息
func Open(path string) (*Reader, error) {
	return OpenWithPassword(path, nil)
}

// OpenWithPassword 使用已编码密码打开PDF，编码规则见NewReaderWithPassword
// 入参: path 文件路径, password 用户或所有者密码，nil表示空密码
// 返回: *Reader 阅读器, error 错误信息
func OpenWithPassword(path string, password []byte) (*Reader, error) {
	return OpenWithOptions(path, ReaderOptions{Password: password})
}

// OpenWithUTF8Password 自动按安全处理器版本转换UTF-8密码并打开PDF文件
// 入参: path 文件路径, password 用户或所有者密码的UTF-8字节，nil表示空密码
// 返回: *Reader 阅读器, error 错误信息
func OpenWithUTF8Password(path string, password []byte) (*Reader, error) {
	return OpenWithOptions(path, ReaderOptions{Password: password, PasswordUTF8: true})
}

// OpenWithOptions 按读取选项打开PDF文件并读取交叉引用
// 入参: path 文件路径, options 读取及外观选项
// 返回: *Reader 阅读器, error 错误信息
func OpenWithOptions(path string, options ReaderOptions) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	r, err := NewReaderWithOptions(f, info.Size(), options)
	if err != nil {
		f.Close()
		return nil, err
	}
	r.closer = f
	return r, nil
}

// NewReader 从随机读取器读取PDF，源读取器仍由调用方管理
// 按交叉引用读取对象，源读取器须在使用期间保持可读
// 入参: source 随机读取器, size 文件字节数
// 返回: *Reader 阅读器, error 错误信息
func NewReader(source io.ReaderAt, size int64) (*Reader, error) {
	return NewReaderWithPassword(source, size, nil)
}

// NewReaderWithPassword 使用密码读取PDF，源读取器仍由调用方管理
// 支持RC4、AES-128和AES-256；R2至R4使用PDFDocEncoding，R5/R6使用经SASLprep处理的UTF-8
// 入参: source 随机读取器, size 文件字节数, password 用户或所有者密码
// 返回: *Reader 阅读器, error 错误信息
func NewReaderWithPassword(source io.ReaderAt, size int64, password []byte) (*Reader, error) {
	return NewReaderWithOptions(source, size, ReaderOptions{Password: password})
}

// NewReaderWithUTF8Password 自动按安全处理器版本转换UTF-8密码并读取PDF
// 入参: source 随机读取器, size 文件字节数, password 用户或所有者密码的UTF-8字节
// 返回: *Reader 阅读器, error 错误信息
func NewReaderWithUTF8Password(source io.ReaderAt, size int64, password []byte) (*Reader, error) {
	return NewReaderWithOptions(source, size, ReaderOptions{Password: password, PasswordUTF8: true})
}

// NewReaderWithOptions 按读取选项打开PDF，源读取器仍由调用方管理
// 入参: source 随机读取器, size 文件字节数, options 读取及外观选项
// 返回: *Reader 阅读器, error 错误信息
func NewReaderWithOptions(source io.ReaderAt, size int64, options ReaderOptions) (*Reader, error) {
	if source == nil {
		return nil, fmt.Errorf("nil source")
	}
	if size < 8 {
		return nil, fmt.Errorf("invalid file size")
	}
	deviceProfile, err := buildDeviceColorProfile(options.DeviceColorProfile)
	if err != nil {
		return nil, err
	}
	data := make([]byte, min(size, 1024))
	if _, err := io.ReadFull(io.NewSectionReader(source, 0, size), data); err != nil {
		return nil, err
	}
	header := bytes.Index(data, []byte("%PDF-"))
	if header < 0 {
		if options.Warning == nil || !bytes.HasPrefix(data, []byte("%")) {
			return nil, fmt.Errorf("missing PDF header")
		}
		header = 0
		options.Warning(Diagnostic{Message: "missing PDF header; validating document structure"})
	}
	data = data[header:]
	end := bytes.IndexAny(data[:min(len(data), 32)], "\r\n")
	if end < 0 {
		return nil, fmt.Errorf("invalid PDF header")
	}
	version := "1.7"
	if end >= 5 && bytes.HasPrefix(data, []byte("%PDF-")) {
		version = string(bytes.Trim(data[5:end], "\x00\t\n\f\r "))
	}
	if !validPDFVersion(version) {
		if options.Warning == nil {
			return nil, &UnsupportedError{Feature: "PDF version " + version}
		}
		options.Warning(Diagnostic{Message: "invalid PDF version " + version + "; using 1.7"})
		version = "1.7"
	}
	objBudget, streamBudget := resolveCacheBudgets(options)
	r := &Reader{Version: version, source: io.NewSectionReader(source, int64(header), size-int64(header)), size: size - int64(header), loading: map[Reference]bool{}, deviceProfile: deviceProfile, cachePolicy: options.CachePolicy}
	r.originalSource, r.originalSize = source, size
	r.warning = options.Warning
	r.textShaper = options.ShapeText
	if options.Workers > 0 {
		r.decodeWorkers = options.Workers
	}
	err = r.loadCrossReferences()
	if err != nil {
		if options.Warning == nil || !readerStructuralError(err) {
			return nil, err
		}
		index, trailer, scanErr := r.scanCrossReferences()
		if scanErr != nil {
			return nil, scanErr
		}
		r.xref, r.Trailer = buildXrefTable(index), trailer
		r.warning(Diagnostic{Message: "rebuilt cross-reference from validated object boundaries: " + err.Error()})
	}
	r.xrefData = newXrefStore(r.xref)
	shardCount := objectCacheSmallShards
	if r.xref.len() >= objectCacheSmallThreshold {
		shardCount = objectCacheShards
	}
	r.cache = newObjectCacheWithOptions(streamBudget, objBudget, shardCount)
	r.cache.unshared.Store(true)
	if err := r.openSecurity(options.Password, options.PasswordUTF8); err != nil {
		return nil, err
	}
	root, err := r.Resolve(r.Trailer["Root"])
	if err != nil {
		r.Close()
		return nil, err
	}
	catalog, ok := root.(Dictionary)
	if ok && catalog["Type"] == nil && catalog["Pages"] != nil && r.warning != nil {
		r.warning(Diagnostic{Message: "missing catalog Type inferred from trailer Root and Pages"})
	} else if !ok || catalog["Type"] != Name("Catalog") {
		r.Close()
		return nil, fmt.Errorf("missing document catalog")
	}
	if versionObj, err := r.Resolve(catalog["Version"]); err != nil {
		r.Close()
		return nil, err
	} else if versionObj != nil {
		v, ok := versionObj.(Name)
		if !ok || !validPDFVersion(string(v)) {
			if r.warning == nil {
				r.Close()
				return nil, fmt.Errorf("invalid catalog PDF version")
			}
			r.warning(Diagnostic{Message: "invalid catalog Version ignored"})
		} else if string(v) > r.Version {
			r.Version = string(v)
		}
	}
	return r, nil
}

// buildXrefTable 从临时交叉引用映射构建稠密无指针表，降低大文档内存与GC扫描开销
// 入参: entries 临时交叉引用映射
// 返回: *xrefTable 紧凑交叉引用表
func buildXrefTable(entries map[int64]xrefEntry) *xrefTable {
	t := &xrefTable{}
	if len(entries) == 0 {
		return t
	}
	denseCap := max(int64(len(entries))*2, 1024)
	if denseCap > xrefDenseMax {
		denseCap = xrefDenseMax
	}
	maxDense := int64(-1)
	for id := range entries {
		if id >= 0 && id < denseCap && id > maxDense {
			maxDense = id
		}
	}
	if maxDense >= 0 {
		t.dense = make([]xrefEntry, maxDense+1)
	}
	for id, entry := range entries {
		entry.present = true
		if id >= 0 && id < int64(len(t.dense)) {
			t.dense[id] = entry
		} else {
			if t.sparse == nil {
				t.sparse = make(map[int64]xrefEntry)
			}
			t.sparse[id] = entry
		}
	}
	t.count = len(entries)
	return t
}

// newXrefStore 使用初始交叉引用表创建无锁只读快照存储
// 入参: table 紧凑交叉引用表
// 返回: *xrefStore 快照存储
func newXrefStore(table *xrefTable) *xrefStore {
	s := &xrefStore{}
	if table == nil {
		table = &xrefTable{}
	}
	s.curr.Store(table)
	return s
}

// newReaderSharedCache 创建跨Fork共享的并发安全解析缓存
// 返回: *readerSharedCache 共享缓存实例
func newReaderSharedCache() *readerSharedCache {
	return &readerSharedCache{}
}

// objFlightShardIndex 计算非压缩对象singleflight键对应的分片下标
// 入参: key 对象去重键
// 返回: uint32 分片下标
func objFlightShardIndex(key streamCacheKey) uint32 {
	h := uint64(key.ref.Number)*0x9e3779b97f4a7c15 ^ uint64(key.ref.Generation)*0xbf58476d1ce4e5b9
	if key.embedded {
		h ^= 0x94d049bb133111eb
	}
	return uint32(h^(h>>32)) & (objFlightShards - 1)
}

// streamingObjStmSlots 返回流式策略下按当前并发核数自适应的对象流缓存槽数，覆盖多核活跃窗口且不超过上限
// 返回: int64 生效槽数
func streamingObjStmSlots() int64 {
	return min(int64(objectStreamCacheSlots), max(int64(streamingObjectStreamCacheSlots), int64(runtime.GOMAXPROCS(0))*2))
}

// objStmCacheLimits 返回当前缓存策略生效的对象流最大槽数与总字节预算
// 返回: int64 最大槽数, int64 最大字节预算
func (r *Reader) objStmCacheLimits() (int64, int64) {
	if r != nil && r.cachePolicy == CacheStreaming {
		return streamingObjStmSlots(), streamingObjectStreamCacheLimit
	}
	return objectStreamCacheSlots, objectStreamCacheLimit
}

// objStmCacheLimits 返回共享缓存生效的对象流最大槽数与总字节预算
// 返回: int64 最大槽数, int64 最大字节预算
func (s *readerSharedCache) objStmCacheLimits() (int64, int64) {
	if s != nil && s.streaming {
		return streamingObjStmSlots(), streamingObjectStreamCacheLimit
	}
	return objectStreamCacheSlots, objectStreamCacheLimit
}

// objStmShardIndex 计算对象流缓存键对应的分片下标
// 入参: key 对象流缓存键
// 返回: uint32 分片下标
func objStmShardIndex(key objStmKey) uint32 {
	h := uint64(key.ref.Number)*0x9e3779b97f4a7c15 ^ uint64(key.ref.Generation)*0xbf58476d1ce4e5b9
	if key.lenient {
		h ^= 0x94d049bb133111eb
	}
	return uint32(h^(h>>32)) & (objStmCacheShards - 1)
}

// wrapParseSyntaxError 在解析失败时将相对语法错误偏移平移到文档绝对偏移
// 入参: offset 起始绝对偏移, err 原始错误
// 返回: error 修正偏移后的错误
func wrapParseSyntaxError(offset int64, err error) error {
	var syntax *SyntaxError
	if errors.As(err, &syntax) {
		return &SyntaxError{Offset: offset + syntax.Offset, Message: syntax.Message}
	}
	return err
}

// parseAtWithWarnings 在启用诊断回调时收集并重放平移偏移后的解析诊断，避免常规无诊断路径产生闭包逃逸
// 入参: r PDF阅读器, p 解析器实例, offset 起始绝对偏移, parse 解析回调
// 返回: error 解析错误
func parseAtWithWarnings(r *Reader, p *objectParser, offset int64, parse func(*objectParser) error) error {
	var warnings []Diagnostic
	p.warning = func(d Diagnostic) {
		d.Offset += offset
		warnings = append(warnings, d)
	}
	err := parse(p)
	if p.readErr != nil {
		return &ReadError{Offset: offset + p.readOff, Err: p.readErr}
	}
	for _, warning := range warnings {
		r.warning(warning)
	}
	if err != nil {
		return wrapParseSyntaxError(offset, err)
	}
	return nil
}

// resolveCacheBudgets 按缓存策略与显式覆写值计算非流对象与流对象的字节预算
// 入参: options 阅读器选项
// 返回: int64 非流对象预算（负值禁用）, int64 流对象预算（负值禁用）
func resolveCacheBudgets(options ReaderOptions) (int64, int64) {
	objBudget := int64(objectCacheBudget)
	streamBudget := int64(streamCacheBudget)
	if options.CachePolicy == CacheStreaming {
		objBudget = streamingObjectCacheBudget
		streamBudget = streamingStreamCacheBudget
	}
	if options.ObjectCacheBytes != 0 {
		objBudget = options.ObjectCacheBytes
	}
	if options.StreamCacheBytes != 0 {
		streamBudget = options.StreamCacheBytes
	}
	return objBudget, streamBudget
}

// newObjectCacheWithOptions 创建带非流对象与流双预算及可配置分片数的分段锁缓存
// 入参: streamBudget 流缓存字节上限（负值禁用）, objBudget 非流对象字节上限（负值禁用）, shardCount 分片数（须为2的幂）
// 返回: *objectCache 对象缓存
func newObjectCacheWithOptions(streamBudget, objBudget int64, shardCount int) *objectCache {
	if shardCount <= 0 || shardCount&(shardCount-1) != 0 {
		shardCount = objectCacheShards
	}
	cache := &objectCache{
		budget:    streamBudget,
		objBudget: objBudget,
		shardMask: uint32(shardCount - 1),
		shards:    make([]objectCacheShard, shardCount),
	}
	cache.origin = cache
	return cache
}

// estimateObjectBytes 深度受限地估算非流PDF对象的堆占用字节数
// 入参: v PDF对象, depth 当前递归深度
// 返回: int64 估算字节数
func estimateObjectBytes(v Object, depth int) int64 {
	if depth >= 3 {
		return 64
	}
	switch x := v.(type) {
	case nil, Boolean, Integer, Real, Reference:
		return 48
	case Name:
		return 48 + int64(len(x))
	case String:
		return 48 + int64(len(x))
	case Array:
		size := int64(64) + int64(len(x))*24
		limit := min(len(x), 64)
		for i := range limit {
			size += estimateObjectBytes(x[i], depth+1)
		}
		return size
	case Dictionary:
		size := int64(96) + int64(len(x))*48
		count := 0
		for k, val := range x {
			size += int64(len(k)) + estimateObjectBytes(val, depth+1)
			count++
			if count >= 64 {
				break
			}
		}
		return size
	default:
		return 128
	}
}

// sameObjectCache 判断两个对象缓存是否同源，兼容共享视图与写回视图副本
// 入参: a 首个对象缓存, b 对比对象缓存
// 返回: bool 是否同源
func sameObjectCache(a, b *objectCache) bool {
	return a != nil && b != nil && a.origin == b.origin
}

// buildDeviceColorProfile 校验默认设备色ICC配置文件并构造内部流对象，nil表示清除配置
// 入参: profile ICC配置文件字节
// 返回: *Stream 设备色配置流, error 校验错误
func buildDeviceColorProfile(profile []byte) (*Stream, error) {
	if profile == nil {
		return nil, nil
	}
	space, err := NewICCColorSpace(profile)
	if err != nil {
		return nil, err
	}
	if space.profile == nil || space.profile.lab {
		return nil, fmt.Errorf("invalid device color profile")
	}
	return &Stream{Dictionary: Dictionary{"N": Integer(space.Components())}, Data: bytes.Clone(profile)}, nil
}

// validPDFVersion 判断版本字符串是否为ISO 32000允许的PDF版本格式
// 入参: version 版本号文本
// 返回: bool 是否为合法版本
func validPDFVersion(version string) bool {
	return version == "2.0" || (len(version) == 3 && version[0] == '1' && version[1] == '.' && version[2] >= '0' && version[2] <= '7')
}

// readerStructuralError 排除源读取、取消、关闭和安全错误，限定结构恢复范围
// 入参: err 原始错误
// 返回: bool 是否可以尝试结构恢复
func readerStructuralError(err error) bool {
	var read *ReadError
	var unsupported *UnsupportedError
	var security *objectSecurityError
	return err != nil && !errors.As(err, &read) && !errors.As(err, &unsupported) && !errors.As(err, &security) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, ErrPassword)
}

// streamEndTypo 识别endstream关键字仅缺失一个字母的拼写，不匹配任意词
// 入参: token 实际流尾关键字
// 返回: bool 是否为单字母缺失
func streamEndTypo(token string) bool {
	const keyword = "endstream"
	if len(token) != len(keyword)-1 {
		return false
	}
	for i := range keyword {
		if token == keyword[:i]+keyword[i+1:] {
			return true
		}
	}
	return false
}

// ensureShared 在需要跨视图共享或并发渲染时惰性初始化readerSharedCache并迁移已有本地缓存
// 返回: *readerSharedCache 共享缓存实例，已关闭时返回nil
func (r *Reader) ensureShared() *readerSharedCache {
	if r == nil {
		return nil
	}
	cache := r.cache
	if cache != nil {
		cache.lifeMu.Lock()
		defer cache.lifeMu.Unlock()
	}
	if r.isClosed() {
		return nil
	}
	return r.ensureSharedLocked()
}

// ensureSharedLocked 在调用方持有cache.lifeMu锁的前提下惰性创建readerSharedCache并迁移单线程本地缓存
// 返回: *readerSharedCache 共享缓存实例
func (r *Reader) ensureSharedLocked() *readerSharedCache {
	if r.shared != nil {
		return r.shared
	}
	s := newReaderSharedCache()
	s.streaming = r.cachePolicy == CacheStreaming
	lenient := r.warning != nil
	_, fontMaxBytes := r.fontCacheLimits()
	if len(r.fonts) > 0 {
		s.fonts = make(map[fontCacheKey]*sharedFontNode, len(r.fonts))
		for ref, font := range r.fonts {
			if font == nil {
				continue
			}
			cost := fontMemoryBytes(font)
			if cost > fontMaxBytes {
				continue
			}
			key := fontCacheKey{ref: ref, lenient: lenient}
			node := &sharedFontNode{key: key, entry: cachedFont{font: font}, cost: cost}
			node.refBit.Store(1)
			s.fonts[key] = node
			s.linkSharedFontLocked(node)
			s.fontCacheBytes += cost
		}
	}
	var totalSlots, totalUsed int64
	for _, stm := range r.objectStreams {
		if stm == nil {
			continue
		}
		key := objStmKey{ref: stm.reference, lenient: lenient}
		sh := &s.objStmShards[objStmShardIndex(key)]
		if sh.items == nil {
			sh.items = make(map[objStmKey]*objStmCacheNode, 4)
		}
		if _, exists := sh.items[key]; exists {
			continue
		}
		node := &objStmCacheNode{key: key, entry: &cachedObjStm{stream: stm}}
		node.refBit.Store(1)
		sh.items[key] = node
		sh.linkLocked(node)
		sh.used += stm.bytes
		totalSlots++
		totalUsed += stm.bytes
	}
	if totalSlots > 0 {
		for i := range s.objStmShards {
			if len(s.objStmShards[i].items) > 0 {
				s.objStmShards[i].publishSnapLocked()
			}
		}
		s.objStmSlots.Store(totalSlots)
		s.objStmUsed.Store(totalUsed)
	}
	if len(r.colorProfiles) > 0 {
		s.colorProfiles = r.colorProfiles
		s.colorProfileHand = r.colorProfileHand
		s.iccCacheBytes = r.iccCacheBytes
	}
	if len(r.iccByRef) > 0 {
		s.iccByRef = r.iccByRef
		s.iccRefHand = r.iccRefHand
	}
	if r.jbig2Globals != nil {
		s.jbig2Globals.Store(r.jbig2Globals)
	}
	r.shared = s
	return s
}

// ensureJBIG2Globals 按需惰性创建或获取跨Fork共享的JBIG2全局字典缓存，无JBIG2流的文档零分配
// 返回: *jbig2GlobalsCache 全局字典缓存实例，阅读器关闭时返回nil
func (r *Reader) ensureJBIG2Globals() *jbig2GlobalsCache {
	if r == nil || r.isClosed() {
		return nil
	}
	if r.jbig2Globals != nil {
		return r.jbig2Globals
	}
	if r.shared != nil {
		if g := r.shared.jbig2Globals.Load(); g != nil {
			r.jbig2Globals = g
			return g
		}
		r.shared.jbig2Mu.Lock()
		g := r.shared.jbig2Globals.Load()
		if g == nil && !r.isClosed() {
			g = newJBIG2GlobalsCache()
			r.shared.jbig2Globals.Store(g)
		}
		r.shared.jbig2Mu.Unlock()
		r.jbig2Globals = g
		return g
	}
	g := newJBIG2GlobalsCache()
	r.jbig2Globals = g
	return g
}

// ownsObject 判断已归属阅读器的对象是否属于当前阅读器或同源视图，不访问对象原阅读器字段
// 入参: objReader 对象原阅读器, objCache 对象构造时缓存
// 返回: bool 是否属于当前阅读器
func (r *Reader) ownsObject(objReader *Reader, objCache *objectCache) bool {
	if objReader == nil {
		return true
	}
	if r == nil {
		return false
	}
	return objReader == r || sameObjectCache(objCache, r.cache)
}

// rootHasWarning 返回根阅读器是否配置诊断回调，子视图读取不可变副本避免并发竞态
// 返回: bool 根阅读器是否启用诊断
func (r *Reader) rootHasWarning() bool {
	if r == nil {
		return false
	}
	if r.owner != nil {
		return r.ownerHasWarning
	}
	return r.warning != nil
}

// isUnsharedRoot 判断阅读器是否为未派生并发视图的根阅读器
// 返回: bool 是否为独占根阅读器
func (r *Reader) isUnsharedRoot() bool {
	return r != nil && r.owner == nil && (r.cache == nil || !r.cache.shared.Load())
}

// isShared 判断阅读器是否处于跨Fork共享状态
// 返回: bool 是否已共享
func (r *Reader) isShared() bool {
	return r != nil && (r.owner != nil || r.cache != nil && r.cache.shared.Load())
}

// xrefTableView 无锁获取当前只读交叉引用表快照
// 返回: *xrefTable 只读交叉引用表
func (r *Reader) xrefTableView() *xrefTable {
	if r == nil {
		return nil
	}
	if r.xrefData != nil {
		if t := r.xrefData.curr.Load(); t != nil {
			return t
		}
	}
	return r.xref
}

// xrefEntry 无锁读取单个交叉引用条目
// 入参: number 对象编号
// 返回: xrefEntry 交叉引用条目, bool 是否存在
func (r *Reader) xrefEntry(number int64) (xrefEntry, bool) {
	return r.xrefTableView().get(number)
}

// setXrefEntry 通过写时复制并发安全更新单个交叉引用条目，不阻塞正常只读路径
// 入参: number 对象编号, entry 交叉引用条目
func (r *Reader) setXrefEntry(number int64, entry xrefEntry) {
	if r.xrefData == nil {
		if r.xref == nil {
			r.xref = &xrefTable{}
		}
		r.xref.set(number, entry)
		return
	}
	r.xrefData.mu.Lock()
	next := r.xrefData.curr.Load().clone()
	next.set(number, entry)
	r.xrefData.curr.Store(next)
	if r.isUnsharedRoot() {
		r.xref = next
	}
	r.xrefData.mu.Unlock()
}

// SetDeviceColorProfile 就地更新默认设备色ICC配置文件并清理颜色空间缓存，传nil清除配置，校验失败时保持原配置不变
// 入参: profile ICC配置文件字节，nil表示清除配置
// 返回: error 校验或阅读器关闭错误
func (r *Reader) SetDeviceColorProfile(profile []byte) error {
	if r == nil {
		return fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	nextProfile, err := buildDeviceColorProfile(profile)
	if err != nil {
		return err
	}
	cache := r.cache
	if cache != nil {
		cache.lifeMu.Lock()
		defer cache.lifeMu.Unlock()
		if r.closed || cache.isClosed() {
			return os.ErrClosed
		}
	}
	r.deviceProfile = nextProfile
	if r.shared != nil {
		r.shared.iccMu.Lock()
		clear(r.shared.colorProfiles)
		r.shared.colorProfiles = nil
		r.shared.colorProfileHand = nil
		clear(r.shared.iccByRef)
		r.shared.iccByRef = nil
		r.shared.iccRefHand = nil
		r.shared.iccCacheBytes = 0
		r.shared.iccMu.Unlock()
	}
	r.colorProfiles = nil
	r.colorProfileHand = nil
	r.iccCacheBytes = 0
	r.iccByRef = nil
	r.iccRefHand = nil
	return nil
}

// isClosed 判断阅读器自身或共享源缓存是否已关闭，支持派生视图并发安全检查
// 返回: bool 是否已关闭
func (r *Reader) isClosed() bool {
	return r != nil && (r.closed || r.cache != nil && r.cache.isClosed())
}

// Close 释放源数据、缓存与解密密钥并关闭Open持有的文件（不关闭NewReader外部源，可重复调用），关闭后读取方法、关联流及派生Fork视图均返回os.ErrClosed
// 返回: error 关闭错误
func (r *Reader) Close() error {
	if r == nil {
		return nil
	}
	cache := r.cache
	if cache != nil {
		cache.lifeMu.Lock()
	}
	if r.closed {
		if cache != nil {
			cache.lifeMu.Unlock()
		}
		return nil
	}
	closer := r.closer
	if r.owner == nil && cache != nil {
		cache.closeAll()
		r.shared.clear()
	}
	if r.security != nil {
		clear(r.security.key)
	}
	r.Version = ""
	r.Trailer = nil
	r.source = nil
	r.size = 0
	r.originalSource = nil
	r.originalSize = 0
	r.closer = nil
	r.xref = nil
	r.xrefData = nil
	r.shared = nil
	r.loading = nil
	r.loadingFonts = nil
	r.destinations = nil
	r.legacyDestinations = nil
	r.fonts = nil
	r.fontNodes = nil
	r.fontLRUHead = nil
	r.fontLRUTail = nil
	r.fontCacheBytes = 0
	r.halftones = nil
	r.halftoneCacheBytes = 0
	r.colorProfiles = nil
	r.colorProfileHand = nil
	r.iccCacheBytes = 0
	r.iccByRef = nil
	r.iccRefHand = nil
	r.deviceProfile = nil
	r.objectStreams = [objectStreamCacheSlots]*objectStream{}
	r.security = nil
	r.warning = nil
	r.textShaper = nil
	r.decodeWorkers = 0
	r.cachePolicy = CacheDefault
	r.jbig2Globals = nil
	r.owner = nil
	r.ownerHasWarning = false
	r.closed = true
	r.recoveryIndex = nil
	r.recoveryTried = false
	r.rewriteMaxID = nil
	if cache != nil {
		cache.lifeMu.Unlock()
	}
	if closer != nil {
		return closer.Close()
	}
	return nil
}

// Resolve 解析间接引用，直接对象原样返回
// 入参: object 待解析对象
// 返回: Object 解析后的对象, error 错误信息
func (r *Reader) Resolve(object Object) (Object, error) {
	return r.resolve(object, false)
}

// resolveStreamUncached 解析可能指向大流或一次性流的间接引用，读取结果旁路streamCache直交GC，保留循环引用检测
// 入参: object 待解析对象
// 返回: Object 解析后的对象, error 错误信息
func (r *Reader) resolveStreamUncached(object Object) (Object, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	ref, ok := object.(Reference)
	if !ok {
		return object, nil
	}
	object, err := r.readObject(ref, false, false)
	if err != nil {
		return nil, err
	}
	if _, ok := object.(Reference); !ok {
		return object, nil
	}
	seen := map[Reference]bool{ref: true}
	for {
		ref, ok := object.(Reference)
		if !ok {
			return object, nil
		}
		if seen[ref] {
			return nil, fmt.Errorf("cyclic indirect reference")
		}
		seen[ref] = true
		var err error
		object, err = r.readObject(ref, false, false)
		if err != nil {
			return nil, err
		}
	}
}

// resolveEmbeddedFile 解析文件说明中的内嵌文件流引用，在EFF与StmF不同时按内嵌文件过滤器解密
// 入参: object 内嵌文件对象或间接引用
// 返回: Object 解析后的对象, error 错误信息
func (r *Reader) resolveEmbeddedFile(object Object) (Object, error) {
	return r.resolve(object, true)
}

// resolve 解析间接引用链并检测循环引用，支持按内嵌文件流过滤器解密
// 入参: object 待解析对象, embedded 是否按内嵌文件流过滤器解密
// 返回: Object 解析后的对象, error 错误信息
func (r *Reader) resolve(object Object, embedded bool) (Object, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	ref, ok := object.(Reference)
	if !ok {
		return object, nil
	}
	object, err := r.object(ref, embedded)
	if err != nil {
		return nil, err
	}
	if _, ok := object.(Reference); !ok {
		return object, nil
	}
	seen := map[Reference]bool{ref: true}
	for {
		ref, ok := object.(Reference)
		if !ok {
			return object, nil
		}
		if seen[ref] {
			return nil, fmt.Errorf("cyclic indirect reference")
		}
		seen[ref] = true
		var err error
		object, err = r.object(ref, embedded)
		if err != nil {
			return nil, err
		}
	}
}

// resolveOptional 在绑定阅读器时解析对象，未绑定阅读器时原样返回直接对象
// 入参: object 待解析对象
// 返回: Object 解析后的对象, error 阅读器状态或引用错误
func (r *Reader) resolveOptional(object Object) (Object, error) {
	if r != nil {
		return r.Resolve(object)
	}
	if _, ok := object.(Reference); ok {
		return nil, fmt.Errorf("invalid reader")
	}
	return object, nil
}

// Object 按编号与代数读取间接对象
// 不存在或已释放的引用按PDF规则返回空对象
// 入参: ref 间接引用
// 返回: Object 对象, error 错误信息
func (r *Reader) Object(ref Reference) (Object, error) {
	return r.object(ref, false)
}

// object 按编号与代数读取间接对象，支持为内嵌文件流指定EFF解密及独立流缓存
// 入参: ref 间接引用, embedded 是否按内嵌文件流过滤器解密
// 返回: Object 对象, error 错误信息
func (r *Reader) object(ref Reference, embedded bool) (Object, error) {
	return r.readObject(ref, embedded, true)
}

// readObject 读取间接对象并按cacheResult控制是否写入对象缓存，顶层共享非压缩重对象启用无死锁singleflight合并
// 入参: ref 间接引用, embedded 是否按内嵌文件流过滤器解密, cacheResult 是否写入对象缓存
// 返回: Object 对象, error 错误信息
func (r *Reader) readObject(ref Reference, embedded bool, cacheResult bool) (Object, error) {
	if r == nil {
		return nil, fmt.Errorf("invalid reader")
	}
	if r.isClosed() {
		return nil, os.ErrClosed
	}
	useEmbedded := embedded && r.security != nil && r.security.embeddedFilter != r.security.streamFilter
	if value, ok := r.cache.get(ref, useEmbedded); ok {
		return value, nil
	}
	entry, ok := r.xrefEntry(ref.Number)
	if !ok && r.warning != nil && ref.Number > 0 {
		index := r.recoveryIndex
		if !r.recoveryTried {
			var err error
			index, _, err = r.scanCrossReferences()
			if err != nil && !readerStructuralError(err) {
				return nil, err
			}
		}
		if recovered, exists := index[ref.Number]; exists && int64(recovered.generation) == ref.Generation && recovered.kind == 1 {
			entry, ok = recovered, true
			r.setXrefEntry(ref.Number, entry)
			r.warning(Diagnostic{Offset: entry.position, Message: fmt.Sprintf("missing cross-reference entry recovered for object %d %d", ref.Number, ref.Generation)})
		}
	}
	if !ok || entry.kind == 0 || (entry.kind == 1 && int64(entry.generation) != ref.Generation) || (entry.kind == 2 && ref.Generation != 0) {
		return nil, nil
	}
	if cacheResult && r.shared != nil && entry.kind == 1 && len(r.loading) == 0 && r.warning == nil {
		key := streamCacheKey{ref: ref, embedded: useEmbedded}
		return r.shared.objFlights[objFlightShardIndex(key)].flight.do(nil, key, func() (Object, error) {
			if value, hit := r.cache.get(ref, useEmbedded); hit {
				return value, nil
			}
			return r.loadObjectUncached(ref, entry, useEmbedded, true)
		})
	}
	return r.loadObjectUncached(ref, entry, useEmbedded, cacheResult)
}

// loadObjectUncached 解析单个未命中缓存的间接或压缩对象并按需写入缓存
// 入参: ref 间接引用, entry 交叉引用条目, useEmbedded 是否使用内嵌流过滤器, cacheResult 是否写入对象缓存
// 返回: Object 解析结果, error 读取或解析错误
func (r *Reader) loadObjectUncached(ref Reference, entry xrefEntry, useEmbedded bool, cacheResult bool) (Object, error) {
	if r.loading[ref] {
		return nil, fmt.Errorf("cyclic object dependency")
	}
	r.loading[ref] = true
	defer delete(r.loading, ref)
	var value Object
	var err error
	if entry.kind == 2 {
		value, err = r.compressedObject(ref, entry)
	} else {
		var actual Reference
		actual, value, err = r.indirect(entry.position)
		if err == nil && actual != ref {
			err = fmt.Errorf("cross-reference object mismatch")
		}
		if err != nil && r.warning != nil && readerStructuralError(err) {
			position, found, localErr := r.recoverObjectOffset(ref, entry.position)
			if localErr != nil {
				return nil, localErr
			}
			if found {
				actual, value, err = r.indirect(position)
				if err == nil && actual == ref {
					r.setXrefEntry(ref.Number, xrefEntry{kind: 1, position: position, generation: uint32(ref.Generation)})
					r.warning(Diagnostic{Offset: position, Message: fmt.Sprintf("nearby cross-reference offset recovered for object %d %d", ref.Number, ref.Generation)})
				} else if err == nil {
					err = fmt.Errorf("recovered cross-reference object mismatch")
				}
			}
		}
		if err != nil && r.warning != nil && readerStructuralError(err) {
			index, _, scanErr := r.scanCrossReferences()
			if scanErr != nil && !readerStructuralError(scanErr) {
				return nil, scanErr
			}
			if recovered, ok := index[ref.Number]; ok && recovered.kind == 1 && int64(recovered.generation) == ref.Generation && recovered.position != entry.position {
				actual, value, err = r.indirect(recovered.position)
				if err == nil && actual != ref {
					err = fmt.Errorf("recovered cross-reference object mismatch")
				}
				if err == nil {
					r.setXrefEntry(ref.Number, recovered)
					r.warning(Diagnostic{Offset: recovered.position, Message: fmt.Sprintf("recovered cross-reference offset for object %d %d", ref.Number, ref.Generation)})
				}
			}
		}
		if err == nil && r.security != nil && !r.security.unencrypted[ref] {
			value, err = r.security.decryptObject(r, value, ref, useEmbedded)
			if err != nil {
				err = &objectSecurityError{err: err}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if stream, ok := value.(*Stream); ok {
		stream.cacheFilterRefs(r)
		if r.owner != nil {
			stream.reader = r.owner
			stream.hasWarning = r.ownerHasWarning
		}
		if cacheResult && stream.Dictionary["Subtype"] == Name("Image") {
			limit := imageStreamCacheThreshold
			if r.cachePolicy == CacheStreaming {
				limit = streamingImageStreamCacheThreshold
			}
			if len(stream.Data) > limit {
				cacheResult = false
			}
		}
	}
	if cacheResult {
		r.cache.set(ref, value, useEmbedded)
	}
	return value, nil
}

// recoverObjectOffset 检查错误偏移附近唯一且完整的同编号对象，不接受多候选
// 入参: ref 目标引用, expected 声明的文件偏移
// 返回: int64 实际偏移, bool 是否找到唯一对象, error 源读取错误
func (r *Reader) recoverObjectOffset(ref Reference, expected int64) (int64, bool, error) {
	if expected < 0 || expected >= r.size {
		return 0, false, nil
	}
	start, stop := max(int64(0), expected-1024), min(r.size, expected+1024)
	data, err := r.readRange(start, stop-start)
	if err != nil {
		return 0, false, err
	}
	candidate := int64(-1)
	attempts := 0
	for pos, b := range data {
		if b < '1' || b > '9' || (pos > 0 && data[pos-1] != '\r' && data[pos-1] != '\n') {
			continue
		}
		p := objectParser{data: data[pos:min(len(data), pos+128)]}
		number, e1 := strconv.ParseInt(p.token(), 10, 64)
		generation, e2 := strconv.ParseInt(p.token(), 10, 64)
		if e1 != nil || e2 != nil || number != ref.Number || generation != ref.Generation || p.token() != "obj" {
			continue
		}
		at := start + int64(pos)
		if at == expected {
			continue
		}
		inside, err := r.insideIndexedStream(at, ref)
		if err != nil {
			return 0, false, err
		}
		if inside {
			continue
		}
		actual, _, err := r.indirect(at)
		attempts++
		if attempts > 256 {
			return 0, false, nil
		}
		if err != nil {
			if !readerStructuralError(err) {
				return 0, false, err
			}
			continue
		}
		if actual != ref {
			continue
		}
		if candidate >= 0 {
			return 0, false, nil
		}
		candidate = at
	}
	return candidate, candidate >= 0, nil
}

// insideIndexedStream 防止邻近偏移恢复误取已有流长度范围内的伪对象头
// 入参: offset 候选偏移, target 待恢复引用
// 返回: bool 是否落在已索引流内, error 源读取错误
func (r *Reader) insideIndexedStream(offset int64, target Reference) (bool, error) {
	previous := int64(-1)
	r.xrefTableView().forEach(func(number int64, entry xrefEntry) bool {
		if number != target.Number && entry.kind == 1 && entry.position >= 0 && entry.position < offset {
			previous = max(previous, entry.position)
		}
		return true
	})
	if previous < 0 {
		return false, nil
	}
	var dict Dictionary
	var start int64
	err := r.parseAt(previous, func(p *objectParser) error {
		if _, err := strconv.ParseInt(p.token(), 10, 64); err != nil {
			return err
		}
		if _, err := strconv.ParseInt(p.token(), 10, 64); err != nil || p.token() != "obj" {
			return p.fail("invalid containing object header")
		}
		object, err := p.object()
		if err != nil {
			return err
		}
		dict, _ = object.(Dictionary)
		if p.token() == "stream" && dict != nil && p.streamDataStart() {
			start = previous + p.offset()
		}
		return nil
	})
	if err != nil {
		if readerStructuralError(err) {
			return false, nil
		}
		return false, err
	}
	if start == 0 || offset < start {
		return false, nil
	}
	lengthObject, err := r.Resolve(dict["Length"])
	if err != nil {
		if readerStructuralError(err) {
			return true, nil
		}
		return false, err
	}
	length, ok := lengthObject.(Integer)
	return !ok || length < 0 || offset-start < int64(length), nil
}

// loadCrossReferences 按文件尾声明读取交叉引用链并保留最新条目
// 返回: error 声明、读取或交叉引用错误
func (r *Reader) loadCrossReferences() error {
	length := min(r.size, int64(4096))
	var data []byte
	var err error
	for {
		data, err = r.readRange(r.size-length, length)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte("startxref")) || length == r.size {
			break
		}
		if length > r.size/2 {
			length = r.size
		} else {
			length *= 2
		}
	}
	start := bytes.LastIndex(data, []byte("startxref"))
	if start < 0 {
		return fmt.Errorf("missing startxref")
	}
	p := objectParser{data: data, pos: start + 9, base: r.size - length}
	offset, err := strconv.ParseInt(p.token(), 10, 64)
	if err != nil {
		return p.fail("invalid startxref offset")
	}
	if !bytes.Equal(bytes.Trim(data[p.pos:], "\x00\t\n\f\r "), []byte("%%EOF")) {
		if r.warning == nil {
			return p.fail("missing final EOF marker")
		}
		r.warning(Diagnostic{Offset: p.base + int64(p.pos), Message: "missing final EOF marker or trailing data after EOF"})
	}
	visited := map[int64]bool{}
	var merged *xrefTable
	var rebaseBase int64
	for {
		if visited[offset] {
			if r.warning != nil && r.Trailer != nil {
				r.warning(Diagnostic{Offset: offset, Message: "cyclic previous cross-reference; latest entries retained"})
				break
			}
			return fmt.Errorf("cyclic cross-reference chain")
		}
		visited[offset] = true
		trailer, entries, actual, rebased, err := r.readXref(offset, rebaseBase == 0)
		if err != nil {
			return err
		}
		if rebased > 0 {
			rebaseBase = rebased
		} else if rebaseBase > 0 {
			if err := r.applyXrefBase(rebaseBase, trailer, entries); err != nil {
				return err
			}
		}
		if actual != offset {
			if visited[actual] {
				if r.warning != nil && r.Trailer != nil {
					r.warning(Diagnostic{Offset: actual, Message: "cyclic previous cross-reference; latest entries retained"})
					break
				}
				return fmt.Errorf("cyclic cross-reference chain")
			}
			visited[actual] = true
		}
		if hybridObj := trailer["XRefStm"]; hybridObj != nil {
			hybrid, ok := hybridObj.(Integer)
			if !ok || hybrid < 0 {
				return fmt.Errorf("invalid hybrid cross-reference offset")
			}
			if visited[int64(hybrid)] {
				return fmt.Errorf("cyclic hybrid cross-reference")
			}
			visited[int64(hybrid)] = true
			_, supplement, err := r.readXrefStream(int64(hybrid))
			if err != nil {
				return err
			}
			if rebaseBase > 0 {
				if err := r.applyXrefBase(rebaseBase, nil, supplement); err != nil {
					return err
				}
			}
			entries.mergeHybrid(supplement)
		}
		if merged == nil {
			merged = entries
		} else {
			merged.mergeOlder(entries)
		}
		if r.Trailer == nil {
			r.Trailer = trailer
		}
		previous := trailer["Prev"]
		if previous == nil {
			break
		}
		prev, ok := previous.(Integer)
		if !ok {
			return fmt.Errorf("invalid previous cross-reference offset")
		}
		if r.warning != nil && prev == 0 {
			r.warning(Diagnostic{Message: "zero previous cross-reference offset treated as end of chain"})
			break
		}
		offset = int64(prev)
	}
	size, ok := r.Trailer["Size"].(Integer)
	if !ok || size <= 0 {
		return fmt.Errorf("invalid trailer size")
	}
	if merged == nil {
		merged = &xrefTable{}
	}
	if merged.trimAbove(int64(size), r.warning == nil) && r.warning != nil {
		r.warning(Diagnostic{Message: "cross-reference entries exceed trailer Size; existing entries retained"})
	}
	r.xref = merged
	return nil
}

// scanCrossReferences 顺序验证对象封装后重建索引，不搜索流内容中的伪对象头
// 返回: map[int64]xrefEntry 对象索引, Dictionary 尾字典, error 边界或读取错误
func (r *Reader) scanCrossReferences() (map[int64]xrefEntry, Dictionary, error) {
	if r.recoveryTried {
		if r.recoveryIndex == nil {
			return nil, nil, fmt.Errorf("cross-reference recovery unavailable")
		}
		return r.recoveryIndex, r.Trailer, nil
	}
	r.recoveryTried = true
	index := map[int64]xrefEntry{}
	trailer := Dictionary{}
	lengths, err := r.recoveryLengths()
	if err != nil {
		return nil, nil, err
	}
	seen := map[Reference]bool{}
	generations := map[int64]int64{}
	damagedStreamIndex, hasObjectStreams := false, false
	var objectStreams []Reference
	var catalog Reference
	var offset int64
	for offset < r.size {
		var token string
		var ref Reference
		var object Object
		var start, end int64
		err := r.parseAt(offset, func(p *objectParser) error {
			p.skipSpace()
			start = offset + p.offset()
			token = p.token()
			if token == "" && p.atEOF() {
				end = r.size
				return nil
			}
			if token == "xref" || token == "trailer" || token == "startxref" {
				end = offset + p.offset()
				return nil
			}
			number, e1 := strconv.ParseInt(token, 10, 64)
			generation, e2 := strconv.ParseInt(p.token(), 10, 64)
			header := p.token()
			if e1 == nil && e2 == nil && number == 0 && generation > 0 && (generation <= r.size/18 || (generation <= 65535 && header == "f")) && header != "obj" && len(index) > 0 {
				token, end = "xref", start
				return nil
			}
			if e1 != nil || e2 != nil || number <= 0 || generation < 0 || generation > 65535 || header != "obj" {
				return p.fail("ambiguous object boundary during cross-reference recovery")
			}
			ref = Reference{number, generation}
			var err error
			object, err = p.object()
			if err != nil {
				return err
			}
			token = p.token()
			if token == "stream" {
				if !p.streamDataStart() {
					return p.fail("missing stream line ending during cross-reference recovery")
				}
			} else if token != "endobj" {
				p.pos -= len(token)
				saved := p.pos
				if !p.objectBoundary() {
					return p.fail("missing endobj during cross-reference recovery")
				}
				p.pos = saved
				token = "endobj"
			}
			end = offset + p.offset()
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		if token == "" {
			break
		}
		if token == "xref" {
			xrefTrailer, entries, xrefErr := r.readXrefAt(start)
			if xrefErr != nil && !readerStructuralError(xrefErr) {
				return nil, nil, xrefErr
			}
			if xrefErr == nil {
				if xrefTrailer["XRefStm"] == nil {
					entries.forEach(func(id int64, entry xrefEntry) bool {
						if entry.kind == 0 {
							index[id] = entry
						}
						return true
					})
				}
			}
			tableStart := end
			err := r.parseAtBuffered(tableStart, true, func(p *objectParser) error {
				for {
					if p.pos >= 8192 {
						p.compact()
					}
					token := p.token()
					if token == "trailer" {
						end = tableStart + p.offset()
						return nil
					}
					if token == "n" || token == "f" {
						continue
					}
					if _, err := strconv.ParseInt(token, 10, 64); err != nil {
						return p.fail("invalid cross-reference recovery table token")
					}
				}
			})
			if err != nil {
				return nil, nil, err
			}
			token = "trailer"
			clear(seen)
		}
		if token == "trailer" {
			err = r.parseAt(end, func(p *objectParser) error {
				object, err := p.object()
				if err != nil {
					return err
				}
				dict, ok := object.(Dictionary)
				if !ok {
					return p.fail("invalid recovery trailer")
				}
				for key, value := range dict {
					trailer[key] = value
				}
				offset = end + p.offset()
				return nil
			})
			if err != nil {
				return nil, nil, err
			}
			continue
		}
		if token == "startxref" {
			err := r.parseAt(end, func(p *objectParser) error {
				if _, err := strconv.ParseInt(p.token(), 10, 64); err != nil && !p.atEOF() {
					return p.fail("invalid recovery startxref")
				}
				offset = end + p.offset()
				return nil
			})
			if err != nil {
				return nil, nil, err
			}
			continue
		}
		if seen[ref] {
			return nil, nil, fmt.Errorf("ambiguous recovery objects")
		}
		seen[ref] = true
		if generation, exists := generations[ref.Number]; exists && generation != ref.Generation {
			generations[ref.Number] = -1
		} else if !exists {
			generations[ref.Number] = ref.Generation
		}
		index[ref.Number] = xrefEntry{kind: 1, position: start, generation: uint32(ref.Generation)}
		if dict, ok := object.(Dictionary); ok {
			if dict["Type"] == Name("ObjStm") {
				hasObjectStreams = true
				objectStreams = append(objectStreams, ref)
			}
			if dict["Type"] == Name("Catalog") {
				if catalog.Number != 0 && catalog != ref {
					catalog = Reference{Number: -1}
				} else {
					catalog = ref
				}
			}
			if token == "stream" {
				length, ok := dict["Length"].(Integer)
				if !ok {
					length = -1
					if ref, ok := dict["Length"].(Reference); ok {
						if value, ok := lengths[ref]; ok {
							length = value
						}
					}
				}
				_, next, _, err := r.streamExtent(end, int64(length), ref)
				if err != nil {
					return nil, nil, err
				}
				end = next
				if dict["Type"] == Name("XRef") {
					_, entries, err := r.readXrefStream(start)
					if err != nil {
						if !readerStructuralError(err) {
							return nil, nil, err
						}
						damagedStreamIndex = true
						r.warning(Diagnostic{Offset: start, Message: "invalid xref stream index; validated uncompressed object boundaries retained"})
					}
					if entries != nil {
						entries.forEach(func(id int64, entry xrefEntry) bool {
							if entry.kind != 1 {
								index[id] = entry
							}
							return true
						})
					}
					for key, value := range dict {
						trailer[key] = value
					}
					clear(seen)
				}
			}
		}
		if end <= offset {
			return nil, nil, fmt.Errorf("non-advancing cross-reference recovery")
		}
		offset = end
	}
	if trailer["Root"] == nil && catalog.Number > 0 {
		trailer["Root"] = catalog
	}
	if trailer["Root"] == nil {
		return nil, nil, fmt.Errorf("missing recovery document catalog")
	}
	if size, ok := trailer["Size"].(Integer); !ok || size <= 0 {
		var size int64
		for id := range index {
			size = max(size, id)
		}
		if size == 1<<63-1 {
			return nil, nil, fmt.Errorf("recovery object number overflow")
		}
		trailer["Size"] = Integer(size + 1)
	}
	r.xrefTableView().forEach(func(id int64, entry xrefEntry) bool {
		if entry.kind == 0 {
			index[id] = entry
		}
		return true
	})
	if damagedStreamIndex && hasObjectStreams {
		if err := r.rebuildCompressedEntries(index, trailer, objectStreams); err != nil {
			return nil, nil, err
		}
	}
	if root, ok := trailer["Root"].(Reference); ok && root.Number == catalog.Number && root.Generation != catalog.Generation && generations[root.Number] == catalog.Generation {
		entry := index[root.Number]
		if entry.kind == 1 && int64(entry.generation) == catalog.Generation {
			trailer["Root"] = catalog
			r.warning(Diagnostic{Offset: entry.position, Message: fmt.Sprintf("stale catalog generation %d recovered as %d from unique object %d", root.Generation, catalog.Generation, catalog.Number)})
		}
	}
	r.recoveryIndex = index
	return index, trailer, nil
}

// rebuildCompressedEntries 从完整且无冲突的对象流头补回缺失索引，不覆盖显式条目或解码未认证数据
// 入参: index 已验证的索引, trailer 尾字典, containers 顺序扫描发现的对象流引用
// 返回: error 歧义、解码或读取错误
func (r *Reader) rebuildCompressedEntries(index map[int64]xrefEntry, trailer Dictionary, containers []Reference) error {
	if trailer["Encrypt"] != nil {
		return fmt.Errorf("encrypted cross-reference recovery requires compressed object index")
	}
	local := *r
	local.xref, local.Trailer = buildXrefTable(index), trailer
	local.xrefData = newXrefStore(local.xref)
	local.shared = nil
	local.cache, local.loading, local.loadingFonts = newObjectCacheWithOptions(streamCacheBudget, objectCacheBudget, objectCacheSmallShards), map[Reference]bool{}, nil
	local.recoveryIndex, local.recoveryTried = index, true
	clear(local.objectStreams[:])
	candidates := map[int64]xrefEntry{}
	seen := map[Reference]bool{}
	for _, ref := range containers {
		entry := index[ref.Number]
		if entry.kind != 1 || int64(entry.generation) != ref.Generation || seen[ref] {
			continue
		}
		seen[ref] = true
		stream, err := local.readObjectStream(ref)
		if err != nil {
			return err
		}
		for i, id := range stream.ids {
			if _, exists := index[id]; exists {
				continue
			}
			if _, exists := candidates[id]; exists {
				return fmt.Errorf("ambiguous recovered compressed object %d", id)
			}
			candidates[id] = xrefEntry{kind: 2, position: ref.Number, generation: uint32(i)}
		}
		local.cache.delete(ref)
	}
	for id, entry := range candidates {
		index[id] = entry
	}
	r.warning(Diagnostic{Message: fmt.Sprintf("rebuilt %d missing compressed cross-reference entries from unique object stream indices", len(candidates))})
	return nil
}

// recoveryLengths 收集唯一且完整的整数对象候选，仅用于验证前向流长度引用
// 返回: map[Reference]Integer 无重复候选的长度, error 读取错误
func (r *Reader) recoveryLengths() (map[Reference]Integer, error) {
	values := map[Reference]Integer{}
	positions := map[Reference]int64{}
	for offset := int64(0); offset < r.size; {
		data, err := r.readRange(offset, min(int64(65536), r.size-offset))
		if err != nil {
			return nil, err
		}
		for pos, b := range data {
			if b < '1' || b > '9' || (pos > 0 && data[pos-1] != '\n' && data[pos-1] != '\r') {
				continue
			}
			p := objectParser{data: data[pos:min(len(data), pos+128)]}
			number, e1 := strconv.ParseInt(p.token(), 10, 64)
			generation, e2 := strconv.ParseInt(p.token(), 10, 64)
			if e1 != nil || e2 != nil || number <= 0 || generation < 0 || generation > 65535 || p.token() != "obj" {
				continue
			}
			value, e3 := strconv.ParseInt(p.token(), 10, 64)
			if e3 != nil || value < 0 || p.token() != "endobj" || p.exhausted {
				continue
			}
			ref := Reference{number, generation}
			at := offset + int64(pos)
			if previous, ok := positions[ref]; ok && previous != at {
				delete(values, ref)
			} else if !ok {
				positions[ref], values[ref] = at, Integer(value)
			}
		}
		if offset+int64(len(data)) == r.size {
			break
		}
		offset += int64(len(data)) - 256
	}
	return values, nil
}

// readRange 按需读取对象片段并检查文件边界和平台整数溢出
// 入参: offset 起始字节偏移, length 读取字节数
// 返回: []byte 读取的数据, error 范围或读取错误
func (r *Reader) readRange(offset, length int64) ([]byte, error) {
	if offset < 0 || length < 0 || offset > r.size || length > r.size-offset || uint64(length) > uint64(^uint(0)>>1) {
		return nil, fmt.Errorf("invalid file range")
	}
	data := make([]byte, int(length))
	n, err := readAtFull(r.source, data, offset)
	if err != nil {
		return data, &ReadError{Offset: offset + int64(n), Err: err}
	}
	return data, nil
}

// parseAt 使用流式增量缓冲按需解析单个对象，自适应步长单遍读取且不越界预读邻近对象
// 入参: offset 对象起始字节偏移, parse 解析回调
// 返回: error 读取或解析错误
func (r *Reader) parseAt(offset int64, parse func(*objectParser) error) error {
	return r.parseAtBuffered(offset, false, parse)
}

// parseAtBuffered 执行流式增量解析，常规路径池化状态与2KiB初始缓冲并直读ReaderAt，大区段启用32KiB池化bufio.Reader
// 入参: offset 起始字节偏移, streamBufio 是否启用bufio流式预读, parse 解析回调
// 返回: error 读取或解析错误
func (r *Reader) parseAtBuffered(offset int64, streamBufio bool, parse func(*objectParser) error) error {
	if offset < 0 || offset >= r.size {
		return fmt.Errorf("object offset outside file")
	}
	remaining := r.size - offset
	scratch := parseAtScratchPool.Get().(*parseAtScratch)
	p := &scratch.parser
	*p = objectParser{final: true, scratch: &scratch.extra}
	defer func() {
		*p = objectParser{}
		if cap(scratch.extra) > parseAtPoolMaxBytes {
			scratch.extra = nil
		}
		parseAtScratchPool.Put(scratch)
	}()
	if streamBufio {
		sr := io.NewSectionReader(r.source, offset, remaining)
		br := parserBufioPool.Get().(*bufio.Reader)
		br.Reset(sr)
		defer func() {
			br.Reset(nil)
			parserBufioPool.Put(br)
		}()
		p.src = br
		p.srcRem = remaining
		p.srcChunk = 32 << 10
	} else {
		initLen := int(min(remaining, int64(len(scratch.initial))))
		if n, err := readAtFull(r.source, scratch.initial[:initLen], offset); err != nil {
			return &ReadError{Offset: offset + int64(n), Err: err}
		}
		p.data = scratch.initial[:initLen]
		if int64(initLen) < remaining {
			p.srcAt = r.source
			p.srcOff = offset + int64(initLen)
			p.srcRem = remaining - int64(initLen)
			p.srcChunk = 2048
		}
	}
	if r.warning != nil {
		return parseAtWithWarnings(r, p, offset, parse)
	}
	err := parse(p)
	if p.readErr != nil {
		return &ReadError{Offset: offset + p.readOff, Err: p.readErr}
	}
	if err != nil {
		return wrapParseSyntaxError(offset, err)
	}
	return nil
}

// indirect 从文件偏移零闭包解析完整间接对象，消除外层局部变量堆逃逸
// 入参: offset 对象起始字节偏移
// 返回: Reference 对象引用, Object 对象内容, error 读取或解析错误
func (r *Reader) indirect(offset int64) (Reference, Object, error) {
	if offset < 0 || offset >= r.size {
		return Reference{}, nil, fmt.Errorf("object offset outside file")
	}
	remaining := r.size - offset
	scratch := parseAtScratchPool.Get().(*parseAtScratch)
	p := &scratch.parser
	*p = objectParser{final: true, scratch: &scratch.extra}
	initLen := int(min(remaining, int64(len(scratch.initial))))
	if n, err := readAtFull(r.source, scratch.initial[:initLen], offset); err != nil {
		*p = objectParser{}
		if cap(scratch.extra) > parseAtPoolMaxBytes {
			scratch.extra = nil
		}
		parseAtScratchPool.Put(scratch)
		return Reference{}, nil, &ReadError{Offset: offset + int64(n), Err: err}
	}
	p.data = scratch.initial[:initLen]
	if int64(initLen) < remaining {
		p.srcAt = r.source
		p.srcOff = offset + int64(initLen)
		p.srcRem = remaining - int64(initLen)
		p.srcChunk = 2048
	}
	var warnings []Diagnostic
	if r.warning != nil {
		p.warning = func(d Diagnostic) {
			d.Offset += offset
			warnings = append(warnings, d)
		}
	}
	var ref Reference
	var value Object
	var keyword string
	var endOffset int64
	var objectEndOffset int64
	var boundary bool
	var streamStart bool
	var inlineStreamData []byte
	var inlineStreamOK bool
	var parseErr error
	number, ok1 := p.parseNonNegIntToken()
	generation, ok2 := p.parseNonNegIntToken()
	if !ok1 || !ok2 || number <= 0 || generation < 0 || generation > 65535 || string(p.tokenBytes()) != "obj" {
		parseErr = p.fail("invalid indirect object header")
	} else {
		ref = Reference{number, generation}
		value, parseErr = p.object()
		if parseErr == nil {
			objectEndPos := p.pos
			objectEndOffset = p.offset()
			keyword = p.token()
			if keyword == "" && p.final && p.atEOF() && p.warning != nil {
				p.warning(Diagnostic{Offset: p.offset(), Message: "indirect object terminated at source EOF; parsed value retained"})
				keyword = "endobj"
			}
			if keyword != "endobj" && keyword != "stream" && r.warning != nil {
				saved := p.pos
				p.pos = objectEndPos
				boundary = p.objectBoundary()
				p.pos = saved
			}
			if keyword == "stream" {
				streamStart = p.streamDataStart()
			}
			endOffset = p.offset()
			if keyword == "stream" && streamStart {
				if dict, ok := value.(Dictionary); ok {
					if rawLen, isInt := dict["Length"].(Integer); isInt && rawLen >= 0 && rawLen <= smallStreamInlineLimit {
						absStart := offset + endOffset
						if int64(rawLen) < r.size-absStart {
							length := int(rawLen)
							relStart := p.pos
							relEnd := relStart + length
							have := len(p.data) - relStart
							if have >= length+24 || (have >= length && (!p.hasSource() || p.srcRem <= 0)) {
								tail := p.data[relEnd:]
								tp := objectParser{data: tail, final: absStart+int64(have) == r.size}
								if tp.token() == "endstream" && tp.token() == "endobj" {
									if length == 0 {
										inlineStreamData = []byte{}
									} else {
										inlineStreamData = make([]byte, length)
										copy(inlineStreamData, p.data[relStart:relEnd])
									}
									inlineStreamOK = true
								}
							} else if have >= length {
								haveTail := have - length
								var tailBuf [32]byte
								copy(tailBuf[:haveTail], p.data[relEnd:])
								needTail := int(min(int64(len(tailBuf)-haveTail), p.srcRem))
								if needTail > 0 {
									n, rerr := p.readSource(tailBuf[haveTail : haveTail+needTail])
									if rerr != nil {
										p.readOff = p.base + p.discarded + int64(len(p.data)+n)
										p.readErr = rerr
										parseErr = rerr
									} else {
										p.srcRem -= int64(needTail)
										tail := tailBuf[:haveTail+needTail]
										tp := objectParser{data: tail, final: absStart+int64(length+len(tail)) == r.size}
										if tp.token() == "endstream" && tp.token() == "endobj" {
											if length == 0 {
												inlineStreamData = []byte{}
											} else {
												inlineStreamData = make([]byte, length)
												copy(inlineStreamData, p.data[relStart:relEnd])
											}
											inlineStreamOK = true
										}
									}
								}
							} else if p.hasSource() && p.srcRem >= int64(length-have) {
								remStream := length - have
								tailNeed := int(min(int64(32), p.srcRem-int64(remStream)))
								slab := make([]byte, length+tailNeed)
								copy(slab, p.data[relStart:])
								n, rerr := p.readSource(slab[have:])
								if rerr != nil {
									p.readOff = p.base + p.discarded + int64(len(p.data)+n)
									p.readErr = rerr
									parseErr = rerr
								} else {
									p.srcRem -= int64(remStream + tailNeed)
									tail := slab[length:]
									tp := objectParser{data: tail, final: absStart+int64(len(slab)) == r.size}
									if tp.token() == "endstream" && tp.token() == "endobj" {
										inlineStreamData = slab[:length:length]
										inlineStreamOK = true
									}
								}
							}
						}
					}
				}
			}
		}
	}
	readErr := p.readErr
	readOff := p.readOff
	*p = objectParser{}
	if cap(scratch.extra) > parseAtPoolMaxBytes {
		scratch.extra = nil
	}
	parseAtScratchPool.Put(scratch)
	if readErr != nil {
		return Reference{}, nil, &ReadError{Offset: offset + readOff, Err: readErr}
	}
	for _, w := range warnings {
		r.warning(w)
	}
	if parseErr != nil {
		return Reference{}, nil, wrapParseSyntaxError(offset, parseErr)
	}
	if keyword == "stream" {
		dict, ok := value.(Dictionary)
		if !ok {
			return ref, nil, &SyntaxError{Offset: offset + endOffset, Message: "stream requires dictionary"}
		}
		if !streamStart {
			return ref, nil, &SyntaxError{Offset: offset + endOffset, Message: "missing stream line ending"}
		}
		if inlineStreamOK {
			value = &Stream{Dictionary: dict, Data: inlineStreamData, Reference: ref, reader: r, cache: r.cache, hasWarning: r.warning != nil}
			return ref, value, nil
		}
		lengthObject, err := r.Resolve(dict["Length"])
		if err != nil {
			return ref, nil, err
		}
		length, ok := lengthObject.(Integer)
		start := offset + endOffset
		if (!ok || length < 0 || int64(length) > r.size-start) && r.warning == nil {
			return ref, nil, &SyntaxError{Offset: offset + endOffset, Message: "invalid stream length"}
		}
		if !ok {
			length = -1
		}
		actualLength, _, missingEndObj, err := r.streamExtent(start, int64(length), ref)
		if err != nil {
			return ref, nil, err
		}
		data, err := r.readRange(start, actualLength)
		if err != nil {
			return ref, nil, err
		}
		value = &Stream{Dictionary: dict, Data: data, Reference: ref, reader: r, cache: r.cache, hasWarning: r.warning != nil}
		if missingEndObj >= 0 && r.warning != nil {
			r.warning(Diagnostic{Offset: missingEndObj, Message: "missing endobj before the next object boundary"})
		}
		return ref, value, nil
	}
	if keyword != "endobj" {
		if boundary {
			r.warning(Diagnostic{Offset: offset + objectEndOffset, Message: "missing endobj before the next object boundary"})
			return ref, value, nil
		}
		return ref, nil, &SyntaxError{Offset: offset + endOffset, Message: "missing endobj"}
	}
	return ref, value, nil
}

// streamExtent 校验声明的流长度并返回尾部封装状态，恢复时只接受有完整结束封装的唯一候选
// 入参: start 流数据起点, length 声明长度，负值表示缺失, ref 对象引用
// 返回: int64 实际长度, int64 封装末尾, int64 缺失endobj时的偏移（完整为-1）, error 读取或边界错误
func (r *Reader) streamExtent(start, length int64, ref Reference) (int64, int64, int64, error) {
	var end int64
	missingEndObj := int64(-1)
	var original error
	if length >= 0 && length < r.size-start {
		original = r.parseAt(start+length, func(p *objectParser) error {
			missingEndObj = -1
			token := p.token()
			typo := token != "endstream" && r.warning != nil && streamEndTypo(token)
			if token != "endstream" && !typo {
				return p.fail("missing endstream")
			}
			saved := p.pos
			savedOffset := p.offset()
			if p.token() != "endobj" {
				p.pos = saved
				if r.warning == nil || typo || !p.objectBoundary() {
					return p.fail("missing endobj")
				}
				missingEndObj = start + length + savedOffset
				p.pos = saved
			}
			end = start + length + p.offset()
			if typo {
				p.warning(Diagnostic{Offset: p.offset(), Message: "misspelled endstream at declared Length with complete endobj boundary"})
			}
			return nil
		})
		if original == nil {
			return length, end, missingEndObj, nil
		}
	} else {
		original = &SyntaxError{Offset: start, Message: "invalid stream length"}
	}
	if r.warning == nil || !readerStructuralError(original) {
		return 0, 0, -1, original
	}
	limit := r.size
	base := start
	var expected Reference
	nextPosition := int64(1<<63 - 1)
	xref := r.xrefTableView()
	if entry, ok := xref.get(ref.Number); ok && entry.kind == 1 && int64(entry.generation) == ref.Generation {
		base = entry.position
	}
	xref.forEach(func(number int64, entry xrefEntry) bool {
		if entry.kind == 1 && entry.position > base && entry.position < nextPosition {
			nextPosition = entry.position
			expected = Reference{number, int64(entry.generation)}
		}
		return true
	})
	if nextPosition > start && nextPosition < limit {
		limit = min(limit, nextPosition+4096)
	}
	var candidate int64 = -1
	var candidateEnd int64
	for offset := start; offset < limit; {
		data, err := r.readRange(offset, min(int64(65536), limit-offset))
		if err != nil {
			return 0, 0, -1, err
		}
		for pos := 0; pos < len(data); {
			found := bytes.Index(data[pos:], []byte("endstream"))
			if found < 0 {
				break
			}
			found += pos
			pos = found + 9
			at := offset + int64(found)
			var next int64
			err := r.parseAt(at, func(p *objectParser) error {
				if p.token() != "endstream" || p.token() != "endobj" {
					return p.fail("invalid recovered stream boundary")
				}
				next = at + p.offset()
				p.skipSpace()
				if p.atEOF() && at+p.offset() == r.size {
					if expected.Number != 0 {
						return p.fail("expected indexed object after recovered stream")
					}
					return nil
				}
				if expected.Number == 0 && !p.objectBoundary() {
					return p.fail("invalid object after recovered stream boundary")
				}
				if expected.Number != 0 {
					number, e1 := strconv.ParseInt(p.token(), 10, 64)
					generation, e2 := strconv.ParseInt(p.token(), 10, 64)
					if e1 != nil || e2 != nil || number != expected.Number || generation != expected.Generation || p.token() != "obj" {
						return p.fail("recovered stream is not followed by the next indexed object")
					}
					object, err := p.object()
					if err != nil {
						return err
					}
					token := p.token()
					if token != "endobj" && token != "stream" {
						return p.fail("invalid next indexed object envelope")
					}
					if token == "stream" {
						dict, ok := object.(Dictionary)
						if !ok || !p.streamDataStart() {
							return p.fail("invalid next indexed stream header")
						}
						value, err := r.Resolve(dict["Length"])
						if err != nil {
							return err
						}
						length, ok := value.(Integer)
						dataStart := at + p.offset()
						if !ok || length < 0 || int64(length) >= r.size-dataStart {
							return p.fail("unverified next indexed stream length")
						}
						return r.parseAt(dataStart+int64(length), func(tail *objectParser) error {
							if tail.token() != "endstream" || tail.token() != "endobj" {
								return tail.fail("unverified next indexed stream ending")
							}
							tail.skipSpace()
							if tail.atEOF() && tail.final || tail.objectBoundary() {
								return nil
							}
							return tail.fail("unverified boundary after next indexed stream")
						})
					}
					p.skipSpace()
					if !(p.atEOF() && p.final) && !p.objectBoundary() {
						return p.fail("unverified boundary after next indexed object")
					}
				}
				return nil
			})
			if err != nil {
				if !readerStructuralError(err) {
					return 0, 0, -1, err
				}
				continue
			}
			if candidate >= 0 && candidate != at {
				return 0, 0, -1, fmt.Errorf("ambiguous recovered stream boundary")
			}
			candidate, candidateEnd = at, next
		}
		if offset+int64(len(data)) == limit {
			break
		}
		offset += int64(len(data)) - 16
	}
	if candidate < 0 {
		return 0, 0, -1, original
	}
	actual := candidate - start
	if actual > 0 {
		data, err := r.readRange(start+max(int64(0), actual-2), min(int64(2), actual))
		if err != nil {
			return 0, 0, -1, err
		}
		if data[len(data)-1] == '\n' {
			actual--
			if len(data) > 1 && data[len(data)-2] == '\r' {
				actual--
			}
		} else if data[len(data)-1] == '\r' {
			actual--
		}
	}
	r.warning(Diagnostic{Offset: start, Message: fmt.Sprintf("stream Length %d replaced by validated boundary length %d", length, actual)})
	return actual, candidateEnd, -1, nil
}

// readXref 读取传统或流式交叉引用区段，并返回实际定位的区段偏移与嵌入基址
// 入参: offset 交叉引用区段的字节偏移, allowRebase 是否允许探测嵌入PDF基址
// 返回: Dictionary 尾字典或交叉引用流字典, *xrefTable 交叉引用表, int64 实际区段偏移, int64 嵌入PDF基址, error 读取或解析错误
func (r *Reader) readXref(offset int64, allowRebase bool) (Dictionary, *xrefTable, int64, int64, error) {
	trailer, entries, original := r.readXrefAt(offset)
	if original == nil || r.warning == nil || !readerStructuralError(original) {
		return trailer, entries, offset, 0, original
	}
	start, stop := max(int64(0), offset-1024), min(r.size, offset+1024)
	if offset < 0 || offset >= r.size {
		start, stop = 0, r.size
	}
	for _, region := range []struct {
		start, stop int64
		claim       bool
	}{{start, stop, false}, {0, r.size, true}} {
		trailer, entries, candidate, err := r.findXrefOffset(offset, region.start, region.stop, region.claim)
		if err != nil {
			return nil, nil, -1, 0, err
		}
		if candidate >= 0 {
			var base int64
			if allowRebase {
				base, err = r.rebaseXrefEntries(offset, candidate, trailer, entries)
				if err != nil {
					if !readerStructuralError(err) {
						return nil, nil, -1, 0, err
					}
					continue
				}
			}
			r.warning(Diagnostic{Offset: candidate, Message: fmt.Sprintf("cross-reference offset %d recovered at %d", offset, candidate)})
			return trailer, entries, candidate, base, nil
		}
	}
	return nil, nil, -1, 0, original
}

// applyXrefBase 校验并平移相对嵌入PDF文件头的xref条目及链式偏移
// 入参: base 嵌入PDF文件头偏移, trailer 尾字典，可为空, entries 在用索引
// 返回: error 源错误或不能一致验证的偏移
func (r *Reader) applyXrefBase(base int64, trailer Dictionary, entries *xrefTable) error {
	var checkErr error
	entries.forEach(func(number int64, entry xrefEntry) bool {
		if number == 0 || entry.kind != 1 {
			return true
		}
		if entry.position < 0 || entry.position >= r.size-base {
			checkErr = fmt.Errorf("relative cross-reference entry outside file")
			return false
		}
		data, err := r.readRange(base+entry.position, min(int64(96), r.size-base-entry.position))
		if err != nil {
			checkErr = err
			return false
		}
		p := objectParser{data: data}
		id, e1 := strconv.ParseInt(p.token(), 10, 64)
		generation, e2 := strconv.ParseInt(p.token(), 10, 64)
		if e1 != nil || e2 != nil || id != number || generation != int64(entry.generation) || p.token() != "obj" {
			checkErr = fmt.Errorf("inconsistent relative cross-reference object header")
			return false
		}
		return true
	})
	if checkErr != nil {
		return checkErr
	}
	for _, key := range []Name{"Prev", "XRefStm"} {
		if value, ok := trailer[key].(Integer); ok && value > 0 {
			if int64(value) >= r.size-base {
				return fmt.Errorf("relative cross-reference chain outside file")
			}
		}
	}
	entries.shiftPositions(base)
	for _, key := range []Name{"Prev", "XRefStm"} {
		if value, ok := trailer[key].(Integer); ok && value > 0 {
			trailer[key] = value + Integer(base)
		}
	}
	return nil
}

// rebaseXrefEntries 验证嵌入PDF文件头及全部在用对象头后修正相对该文件头的xref偏移
// 入参: declared 声明xref偏移, actual 实际xref偏移, trailer 尾字典, entries 在用索引
// 返回: int64 已应用的嵌入基址, error 源错误或不能一致验证的偏移
func (r *Reader) rebaseXrefEntries(declared, actual int64, trailer Dictionary, entries *xrefTable) (int64, error) {
	if declared < 0 || actual <= declared || actual-declared > r.size-8 {
		return 0, nil
	}
	base := actual - declared
	header, err := r.readRange(base, 8)
	if err != nil {
		return 0, err
	}
	if !bytes.HasPrefix(header, []byte("%PDF-")) {
		return 0, nil
	}
	if err := r.applyXrefBase(base, trailer, entries); err != nil {
		return 0, err
	}
	r.warning(Diagnostic{Offset: base, Message: "xref offsets relative to embedded PDF header validated and rebased"})
	return base, nil
}

// findXrefOffset 在指定范围校验唯一xref候选，远距离修复须与该区段的startxref声明相互印证
// 入参: offset 错误声明偏移, start 起点, stop 终点, claim 是否要求尾部声明相符
// 返回: Dictionary 尾字典, *xrefTable 索引, int64 唯一位置或负值, error 源错误
func (r *Reader) findXrefOffset(offset, start, stop int64, claim bool) (Dictionary, *xrefTable, int64, error) {
	var trailer Dictionary
	var entries *xrefTable
	candidate := int64(-1)
	const chunkSize = int64(1 << 20)
	const overlap = int64(512)
	for cur := start; cur < stop; {
		winLen := min(chunkSize, stop-cur)
		data, err := r.readRange(cur, winLen)
		if err != nil {
			return nil, nil, -1, err
		}
		scanEnd := len(data)
		if cur+winLen < stop && scanEnd > int(overlap) {
			scanEnd -= int(overlap)
		}
		for pos := 0; pos < scanEnd; pos++ {
			b := data[pos]
			if pos > 0 && !isSpace(data[pos-1]) {
				continue
			}
			at := cur + int64(pos)
			if at == offset || (b != 'x' && (b < '1' || b > '9')) {
				continue
			}
			p := objectParser{data: data[pos:min(len(data), pos+512)]}
			token := p.token()
			if token != "xref" {
				if _, err := strconv.ParseInt(token, 10, 64); err != nil {
					continue
				}
				if _, err := strconv.ParseInt(p.token(), 10, 64); err != nil || p.token() != "obj" {
					continue
				}
				object, err := p.object()
				dict, ok := object.(Dictionary)
				if err != nil || !ok || dict["Type"] != Name("XRef") {
					continue
				}
			}
			if claim {
				matches, err := r.xrefClaimsOffset(at, offset)
				if err != nil {
					return nil, nil, -1, err
				}
				if !matches {
					continue
				}
			}
			dict, found, err := r.readXrefAt(at)
			if err != nil {
				if !readerStructuralError(err) {
					return nil, nil, -1, err
				}
				continue
			}
			if candidate >= 0 {
				return nil, nil, -1, nil
			}
			candidate, trailer, entries = at, dict, found
		}
		if cur+winLen >= stop {
			break
		}
		cur += int64(scanEnd)
	}
	return trailer, entries, candidate, nil
}

// xrefClaimsOffset 核对完整xref封装后紧接的startxref数值，不把旧版本区段误作当前尾部
// 入参: at 候选实际位置, offset 待恢复声明位置
// 返回: bool 声明是否相符, error 源读取错误
func (r *Reader) xrefClaimsOffset(at, offset int64) (bool, error) {
	var stream bool
	var start, end int64
	var ref Reference
	var length Object
	err := r.parseAt(at, func(p *objectParser) error {
		if p.token() == "xref" {
			p.pos = 0
			if _, _, err := r.classicXref(p); err != nil {
				return err
			}
			end = at + p.offset()
			return nil
		}
		p.pos = 0
		number, e1 := strconv.ParseInt(p.token(), 10, 64)
		generation, e2 := strconv.ParseInt(p.token(), 10, 64)
		if e1 != nil || e2 != nil || p.token() != "obj" {
			return p.fail("invalid candidate xref header")
		}
		ref = Reference{number, generation}
		object, err := p.object()
		dict, ok := object.(Dictionary)
		if err != nil || !ok || dict["Type"] != Name("XRef") || p.token() != "stream" || !p.streamDataStart() {
			return p.fail("invalid candidate xref stream")
		}
		stream, start, length = true, at+p.offset(), dict["Length"]
		return nil
	})
	if err == nil && stream {
		value, e := r.Resolve(length)
		if e != nil {
			err = e
		} else if length, ok := value.(Integer); ok {
			_, end, _, err = r.streamExtent(start, int64(length), ref)
		} else {
			err = fmt.Errorf("invalid candidate xref stream length")
		}
	}
	matches := false
	if err == nil {
		err = r.parseAt(end, func(p *objectParser) error {
			if p.token() != "startxref" {
				return p.fail("missing candidate xref ownership declaration")
			}
			declared, err := strconv.ParseInt(p.token(), 10, 64)
			matches = err == nil && declared == offset
			return err
		})
	}
	if err != nil && !readerStructuralError(err) {
		return false, err
	}
	return err == nil && matches, nil
}

// readXrefAt 读取指定位置的传统或流式交叉引用，不重新定位
// 入参: offset 交叉引用区段的字节偏移
// 返回: Dictionary 尾字典, *xrefTable 交叉引用表, error 读取或解析错误
func (r *Reader) readXrefAt(offset int64) (Dictionary, *xrefTable, error) {
	if offset < 0 || offset >= r.size {
		return nil, nil, fmt.Errorf("cross-reference offset outside file")
	}
	data, err := r.readRange(offset, min(16, r.size-offset))
	probe := objectParser{data: data}
	if err != nil {
		return nil, nil, err
	}
	if probe.token() != "xref" {
		return r.readXrefStream(offset)
	}
	var trailer Dictionary
	var result *xrefTable
	err = r.parseAtBuffered(offset, true, func(p *objectParser) error {
		var err error
		trailer, result, err = r.classicXref(p)
		return err
	})
	return trailer, result, err
}

// classicXref 流式解析传统交叉引用及其尾字典，直接写入无指针稠密切片并启用标准20字节行直解快路径
// 入参: p 位于xref关键字的解析器
// 返回: Dictionary 尾字典, *xrefTable 交叉引用表, error 语法错误
func (r *Reader) classicXref(p *objectParser) (Dictionary, *xrefTable, error) {
	p.tokenBytes()
	entries := &xrefTable{}
	for {
		if p.pos >= len(p.data)/2 && p.pos >= 16384 {
			p.compact()
		}
		tokenRaw := p.tokenBytes()
		if len(tokenRaw) == 7 && string(tokenRaw) == "trailer" {
			obj, err := p.object()
			if err != nil {
				return nil, nil, err
			}
			dict, ok := obj.(Dictionary)
			if !ok {
				return nil, nil, p.fail("invalid trailer")
			}
			return dict, entries, nil
		}
		first, ok1 := parseNonNegIntBytes(tokenRaw)
		count, ok2 := p.parseNonNegIntToken()
		if !ok1 || !ok2 || first < 0 || count < 0 || count > r.size/18 || first > (1<<63-1)-count {
			return nil, nil, p.fail("invalid cross-reference subsection")
		}
		remBytes := r.size - p.baseOffset(p.pos)
		if p.hasSource() {
			remBytes = min(remBytes, int64(len(p.data)-p.pos)+p.srcRem)
		} else {
			remBytes = min(remBytes, int64(len(p.data)-p.pos))
		}
		if remBytes < 0 {
			remBytes = 0
		}
		safeCount := min(count, remBytes/18)
		denseLimit := min(int64(xrefDenseMax), max(int64(entries.len())*2, 1024)+safeCount)
		if safeCount > 0 && first < denseLimit {
			needDense := min(first+safeCount, denseLimit)
			entries.growDense(int(needDense))
		}
		if count > 0 {
			p.skipSpace()
		}
		for i := int64(0); i < count; i++ {
			if p.pos >= len(p.data)/2 && p.pos >= 16384 {
				p.compact()
			}
			if len(p.data)-p.pos < 20 && p.hasSource() && p.srcRem > 0 {
				if p.pos >= len(p.data)/2 && p.pos > 0 {
					p.compact()
				}
				p.refill()
			}
			var position, generation int64
			var state byte
			fastParsed := false
			if p.pos+20 <= len(p.data) {
				line := p.data[p.pos : p.pos+20]
				if line[10] == ' ' && line[16] == ' ' && (line[17] == 'n' || line[17] == 'f') && ((line[18] == ' ' && (line[19] == '\n' || line[19] == '\r')) || (line[18] == '\r' && line[19] == '\n')) {
					var posVal, genVal int64
					digitsOK := true
					for k := range 10 {
						d := line[k] - '0'
						if d > 9 {
							digitsOK = false
							break
						}
						posVal = posVal*10 + int64(d)
					}
					if digitsOK {
						for k := 11; k < 16; k++ {
							d := line[k] - '0'
							if d > 9 {
								digitsOK = false
								break
							}
							genVal = genVal*10 + int64(d)
						}
					}
					if digitsOK {
						st := line[17]
						if first+i == 0 && st == 'f' && genVal == 65536 {
							genVal = 65535
						}
						if genVal <= 65535 {
							position, generation, state = posVal, genVal, st
							p.pos += 20
							fastParsed = true
						}
					}
				}
			}
			if !fastParsed {
				var ok1, ok2 bool
				position, ok1 = p.parseNonNegIntToken()
				generation, ok2 = p.parseNonNegIntToken()
				stateRaw := p.tokenBytes()
				if len(stateRaw) == 1 {
					state = stateRaw[0]
				}
				if first+i == 0 && state == 'f' && generation == 65536 {
					generation = 65535
				}
				if !ok1 || !ok2 || position < 0 || generation < 0 || generation > 65535 || (state != 'f' && state != 'n') {
					return nil, nil, p.fail("invalid cross-reference entry")
				}
				if i+1 < count {
					for p.pos < len(p.data) && (p.data[p.pos] == '\r' || p.data[p.pos] == '\n' || p.data[p.pos] == ' ') {
						p.pos++
					}
				}
			}
			kind := uint8(0)
			if state == 'n' {
				kind = 1
			}
			id := first + i
			if id >= 0 && id < int64(len(entries.dense)) {
				if entries.dense[id].present {
					return nil, nil, p.fail("overlapping cross-reference subsections")
				}
				entries.dense[id] = xrefEntry{kind: kind, position: position, generation: uint32(generation), present: true}
				entries.count++
			} else if !entries.setNew(id, xrefEntry{kind: kind, position: position, generation: uint32(generation)}, denseLimit) {
				return nil, nil, p.fail("overlapping cross-reference subsections")
			}
		}
	}
}

// readXrefStream 读取交叉引用流并按Size与条目数直接写入无指针稠密切片
// 入参: offset 交叉引用流对象的字节偏移
// 返回: Dictionary 交叉引用流字典, *xrefTable 交叉引用表, error 读取或解析错误
func (r *Reader) readXrefStream(offset int64) (Dictionary, *xrefTable, error) {
	ref, object, err := r.indirect(offset)
	if err != nil {
		return nil, nil, err
	}
	stream, ok := object.(*Stream)
	if !ok {
		return nil, nil, &SyntaxError{Offset: offset, Message: fmt.Sprintf("invalid cross-reference stream: object %d %d is not a stream", ref.Number, ref.Generation)}
	}
	if stream.Dictionary["Type"] == nil {
		return nil, nil, &SyntaxError{Offset: offset, Message: fmt.Sprintf("invalid cross-reference stream: object %d %d is missing /Type /XRef", ref.Number, ref.Generation)}
	}
	if stream.Dictionary["Type"] != Name("XRef") {
		return nil, nil, &SyntaxError{Offset: offset, Message: fmt.Sprintf("invalid cross-reference stream: object %d %d requires /Type /XRef", ref.Number, ref.Generation)}
	}
	dict := stream.Dictionary
	widths, ok := dict["W"].(Array)
	if !ok || len(widths) != 3 {
		return nil, nil, fmt.Errorf("invalid cross-reference widths")
	}
	var w [3]int
	for i, object := range widths {
		n, ok := object.(Integer)
		if !ok || n < 0 || n > 8 {
			return nil, nil, fmt.Errorf("invalid cross-reference field width")
		}
		w[i] = int(n)
	}
	stride := w[0] + w[1] + w[2]
	if stride == 0 {
		return nil, nil, fmt.Errorf("empty cross-reference entry")
	}
	size, ok := dict["Size"].(Integer)
	if !ok || size <= 0 {
		return nil, nil, fmt.Errorf("invalid cross-reference size")
	}
	index := Array{Integer(0), size}
	if obj := dict["Index"]; obj != nil {
		var ok bool
		index, ok = obj.(Array)
		if !ok || len(index)%2 != 0 {
			return nil, nil, fmt.Errorf("invalid cross-reference index")
		}
	}
	var total int64
	for i := 0; i < len(index); i += 2 {
		first, ok1 := index[i].(Integer)
		count, ok2 := index[i+1].(Integer)
		if !ok1 || !ok2 || first < 0 || count < 0 || first > Integer(1<<63-1)-count || int64(count) > math.MaxInt64-total {
			return nil, nil, fmt.Errorf("invalid cross-reference range")
		}
		total += int64(count)
	}
	var expectedXRef int64
	if total <= math.MaxInt64/int64(stride) {
		expectedXRef = total * int64(stride)
	}
	pooled, data, err := stream.decodePooledWithHint(context.Background(), nil, r.warning, expectedXRef)
	if err != nil {
		return nil, nil, err
	}
	defer releaseStreamBuffer(pooled)
	if total > int64(len(data)/stride) {
		return nil, nil, fmt.Errorf("invalid cross-reference range")
	}
	denseLimit := min(int64(xrefDenseMax), max(total*2, 1024))
	denseLen := min(int64(size), denseLimit)
	entries := &xrefTable{}
	if denseLen > 0 {
		entries.dense = make([]xrefEntry, int(denseLen))
	}
	w0, w1, w2 := w[0], w[1], w[2]
	fastSpec := w0 == 1 && (w1 == 2 || w1 == 3 || w1 == 4) && w2 <= 2
	pos := 0
	for i := 0; i < len(index); i += 2 {
		first := index[i].(Integer)
		count := index[i+1].(Integer)
		if int64(count) > int64((len(data)-pos)/stride) {
			return nil, nil, fmt.Errorf("invalid cross-reference range")
		}
		if count > size || first > size-count {
			if r.warning == nil {
				return nil, nil, fmt.Errorf("invalid cross-reference range")
			}
			r.warning(Diagnostic{Offset: offset, Message: "cross-reference Index exceeds Size; complete entries retained"})
		}
		if fastSpec {
			dense := entries.dense
			denseN := int64(len(dense))
			for j := Integer(0); j < count; j++ {
				kind := data[pos]
				if kind > 2 {
					kind = 0
				}
				var position int64
				switch w1 {
				case 2:
					position = int64(uint64(data[pos+1])<<8 | uint64(data[pos+2]))
				case 3:
					position = int64(uint64(data[pos+1])<<16 | uint64(data[pos+2])<<8 | uint64(data[pos+3]))
				default:
					position = int64(binary.BigEndian.Uint32(data[pos+1:]))
				}
				var generation uint32
				switch w2 {
				case 1:
					generation = uint32(data[pos+1+w1])
				case 2:
					generation = uint32(data[pos+1+w1])<<8 | uint32(data[pos+2+w1])
				}
				pos += stride
				id := int64(first + j)
				if id >= 0 && id < denseN {
					if dense[id].present {
						return nil, nil, fmt.Errorf("overlapping cross-reference index")
					}
					dense[id] = xrefEntry{kind: kind, position: position, generation: generation, present: true}
					entries.count++
				} else if !entries.setNew(id, xrefEntry{kind: kind, position: position, generation: generation}, denseLimit) {
					return nil, nil, fmt.Errorf("overlapping cross-reference index")
				}
			}
			continue
		}
		for j := Integer(0); j < count; j++ {
			kind := uint8(1)
			if w0 > 0 {
				var v uint64
				for range w0 {
					v = v<<8 | uint64(data[pos])
					pos++
				}
				if v > 1<<63-1 {
					return nil, nil, fmt.Errorf("cross-reference field overflow")
				}
				if v > 2 {
					kind = 0
				} else {
					kind = uint8(v)
				}
			}
			var position int64
			if w1 > 0 {
				var v uint64
				for range w1 {
					v = v<<8 | uint64(data[pos])
					pos++
				}
				if v > 1<<63-1 {
					return nil, nil, fmt.Errorf("cross-reference field overflow")
				}
				position = int64(v)
			}
			var generation uint32
			if w2 > 0 {
				var v uint64
				for range w2 {
					v = v<<8 | uint64(data[pos])
					pos++
				}
				if v > 1<<63-1 {
					return nil, nil, fmt.Errorf("cross-reference field overflow")
				}
				if v > math.MaxUint32 {
					generation = math.MaxUint32
				} else {
					generation = uint32(v)
				}
			}
			id := int64(first + j)
			if id >= 0 && id < int64(len(entries.dense)) {
				if entries.dense[id].present {
					return nil, nil, fmt.Errorf("overlapping cross-reference index")
				}
				entries.dense[id] = xrefEntry{kind: kind, position: position, generation: generation, present: true}
				entries.count++
			} else if !entries.setNew(id, xrefEntry{kind: kind, position: position, generation: generation}, denseLimit) {
				return nil, nil, fmt.Errorf("overlapping cross-reference index")
			}
		}
	}
	if pos != len(data) {
		return nil, nil, fmt.Errorf("excess cross-reference data")
	}
	return dict, entries, nil
}

// snapshotObjectStreams 复制当前对象流缓存状态
// 返回: objectStreamSnapshot 缓存快照
func (r *Reader) snapshotObjectStreams() objectStreamSnapshot {
	snap := objectStreamSnapshot{local: r.objectStreams}
	if r.shared != nil {
		if total := int(r.shared.objStmSlots.Load()); total > 0 {
			snap.shared = make([]objStmSnapshotEntry, 0, total)
		}
		for i := range r.shared.objStmShards {
			sh := &r.shared.objStmShards[i]
			sh.mu.RLock()
			if sh.hand != nil {
				for cur := sh.hand; ; {
					snap.shared = append(snap.shared, objStmSnapshotEntry{key: cur.key, entry: cur.entry, refBit: cur.refBit.Load()})
					cur = cur.next
					if cur == sh.hand {
						break
					}
				}
			}
			sh.mu.RUnlock()
		}
	}
	return snap
}

// restoreObjectStreams 恢复先前保存的对象流缓存状态
// 入参: snap 先前采集的快照
func (r *Reader) restoreObjectStreams(snap objectStreamSnapshot) {
	if r.shared != nil {
		s := r.shared
		for i := range s.objStmShards {
			sh := &s.objStmShards[i]
			sh.mu.Lock()
			clear(sh.items)
			sh.items = nil
			sh.hand = nil
			sh.used = 0
			sh.snap.Store(nil)
			sh.mu.Unlock()
		}
		var totalSlots, totalUsed int64
		for _, item := range snap.shared {
			sh := &s.objStmShards[objStmShardIndex(item.key)]
			sh.mu.Lock()
			if sh.items == nil {
				sh.items = make(map[objStmKey]*objStmCacheNode, 4)
			}
			node := &objStmCacheNode{key: item.key, entry: item.entry}
			node.refBit.Store(item.refBit)
			sh.items[item.key] = node
			sh.linkLocked(node)
			sh.used += item.entry.stream.bytes
			sh.publishSnapLocked()
			sh.mu.Unlock()
			totalSlots++
			totalUsed += item.entry.stream.bytes
		}
		s.objStmSlots.Store(totalSlots)
		s.objStmUsed.Store(totalUsed)
	}
	if r.isUnsharedRoot() || r.shared == nil {
		r.objectStreams = snap.local
	}
}

// syncLocalObjectStreams 在未共享根阅读器上同步本地对象流视图
func (r *Reader) syncLocalObjectStreams() {
	if !r.isUnsharedRoot() || r.shared == nil {
		return
	}
	clear(r.objectStreams[:])
	i := 0
	for idx := range r.shared.objStmShards {
		snap := r.shared.objStmShards[idx].snap.Load()
		if snap == nil {
			continue
		}
		for _, slot := range *snap {
			if i >= len(r.objectStreams) {
				return
			}
			r.objectStreams[i] = slot.node.entry.stream
			i++
		}
	}
}

// lookupSharedObjectStream 从分片只读原子快照无锁查询已解码对象流，热命中零锁零写争用
// 入参: key 缓存键
// 返回: *cachedObjStm 命中条目，未命中返回nil
func (r *Reader) lookupSharedObjectStream(key objStmKey) *cachedObjStm {
	sh := &r.shared.objStmShards[objStmShardIndex(key)]
	snap := sh.snap.Load()
	if snap == nil {
		return nil
	}
	for _, slot := range *snap {
		if slot.key == key {
			if slot.node.refBit.Load() == 0 {
				slot.node.refBit.Store(1)
			}
			return slot.node.entry
		}
	}
	return nil
}

// storeSharedObjectStream 按分片写锁、不可变节点替换与跨分片Clock淘汰将对象流写入共享缓存
// 入参: key 缓存键, entry 对象流缓存项
func (r *Reader) storeSharedObjectStream(key objStmKey, entry *cachedObjStm) {
	s := r.shared
	maxSlots, maxBytes := s.objStmCacheLimits()
	if entry.stream.bytes > maxBytes {
		return
	}
	idx := objStmShardIndex(key)
	sh := &s.objStmShards[idx]
	sh.mu.Lock()
	if r.isClosed() {
		sh.mu.Unlock()
		return
	}
	if sh.items == nil {
		sh.items = make(map[objStmKey]*objStmCacheNode, 4)
	}
	if existing, ok := sh.items[key]; ok {
		sh.unlinkLocked(existing)
		delete(sh.items, key)
		sh.used -= existing.entry.stream.bytes
		s.objStmUsed.Add(-existing.entry.stream.bytes)
		s.objStmSlots.Add(-1)
	}
	node := &objStmCacheNode{key: key, entry: entry}
	node.refBit.Store(1)
	sh.items[key] = node
	sh.linkLocked(node)
	sh.used += entry.stream.bytes
	totalSlots := s.objStmSlots.Add(1)
	totalUsed := s.objStmUsed.Add(entry.stream.bytes)
	if (totalSlots > maxSlots || totalUsed > maxBytes) && sh.used > maxBytes/objStmCacheShards {
		if freed, ok := sh.evictOneLocked(node); ok {
			totalSlots = s.objStmSlots.Add(-1)
			totalUsed = s.objStmUsed.Add(-freed)
		}
	}
	sh.publishSnapLocked()
	sh.mu.Unlock()
	if totalSlots > maxSlots || totalUsed > maxBytes {
		s.evictObjStmsAcrossShards(idx, node)
	}
	r.syncLocalObjectStreams()
}

// readObjectStreamTracked 解码对象流并记录可重放的解析诊断
// 入参: ref 对象流引用
// 返回: *cachedObjStm 解码结果及诊断, error 读取或解析错误
func (r *Reader) readObjectStreamTracked(ref Reference) (*cachedObjStm, error) {
	var warnings []Diagnostic
	origWarning := r.warning
	if origWarning != nil {
		r.warning = func(d Diagnostic) {
			warnings = append(warnings, d)
		}
		defer func() { r.warning = origWarning }()
	}
	stream, err := r.readObjectStream(ref)
	if err != nil {
		if origWarning != nil {
			for _, w := range warnings {
				origWarning(w)
			}
		}
		return nil, err
	}
	return &cachedObjStm{stream: stream, warnings: warnings}, nil
}

// compressedObject 从对象流读取指定压缩对象
// 入参: ref 对象引用, entry 对应的交叉引用条目
// 返回: Object 解压后的对象, error 读取或解析错误
func (r *Reader) compressedObject(ref Reference, entry xrefEntry) (Object, error) {
	containerEntry, ok := r.xrefEntry(entry.position)
	if !ok || containerEntry.kind != 1 {
		return nil, fmt.Errorf("invalid object stream reference")
	}
	container := Reference{entry.position, int64(containerEntry.generation)}
	var stream *objectStream
	if r.shared != nil {
		key := objStmKey{ref: container, lenient: r.warning != nil}
		cached := r.lookupSharedObjectStream(key)
		if cached == nil {
			var err error
			sh := &r.shared.objStmShards[objStmShardIndex(key)]
			cached, err = sh.flight.do(nil, key, func() (*cachedObjStm, error) {
				if hit := r.lookupSharedObjectStream(key); hit != nil {
					return hit, nil
				}
				loaded, loadErr := r.readObjectStreamTracked(container)
				if loadErr != nil {
					return nil, loadErr
				}
				r.storeSharedObjectStream(key, loaded)
				return loaded, nil
			})
			if err != nil {
				return nil, err
			}
		}
		if r.warning != nil {
			for _, w := range cached.warnings {
				r.warning(w)
			}
		}
		stream = cached.stream
	} else {
		for i, cached := range r.objectStreams {
			if cached != nil && cached.reference == container {
				stream = cached
				copy(r.objectStreams[1:i+1], r.objectStreams[:i])
				r.objectStreams[0] = stream
				break
			}
		}
		if stream == nil {
			var err error
			stream, err = r.readObjectStream(container)
			if err != nil {
				return nil, err
			}
			maxSlots, maxBytes := r.objStmCacheLimits()
			if stream.bytes <= maxBytes {
				capSlots := int(min(maxSlots, int64(len(r.objectStreams))))
				copy(r.objectStreams[1:capSlots], r.objectStreams[:capSlots-1])
				r.objectStreams[0] = stream
				used := stream.bytes
				kept := 1
				for _, cached := range r.objectStreams[1:capSlots] {
					if cached == nil {
						break
					}
					if used+cached.bytes <= maxBytes {
						r.objectStreams[kept] = cached
						kept++
						used += cached.bytes
					}
				}
				clear(r.objectStreams[kept:])
			}
		}
	}
	index := int64(entry.generation)
	if index < 0 || index >= int64(len(stream.ids)) || stream.ids[index] != ref.Number {
		if r.warning == nil {
			return nil, fmt.Errorf("object stream index mismatch")
		}
		var found bool
		index, found = stream.lookupIndex(ref.Number)
		if !found {
			return nil, fmt.Errorf("object stream index mismatch")
		}
		r.warning(Diagnostic{Message: fmt.Sprintf("object stream index %d recovered as %d for object %d in stream %d", entry.generation, index, ref.Number, container.Number)})
	}
	p := objectParser{data: stream.data[stream.offsets[index]:stream.offsets[index+1]], final: true}
	if r.warning != nil {
		p.warning = func(d Diagnostic) {
			d.Message = fmt.Sprintf("compressed object %d %d: %s", ref.Number, ref.Generation, d.Message)
			d.Offset = 0
			r.warning(d)
		}
	}
	value, err := p.object()
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.data) {
		if r.warning == nil || p.token() != "endobj" {
			return nil, fmt.Errorf("excess compressed object data")
		}
		p.skipSpace()
		if p.pos != len(p.data) {
			return nil, fmt.Errorf("excess compressed object data")
		}
		r.warning(Diagnostic{Message: fmt.Sprintf("redundant endobj in compressed object %d %d", ref.Number, ref.Generation)})
	}
	return value, nil
}

// readObjectStream 旁路原始流缓存解码对象流并校验全部索引，内容仍按引用逐项解析
// 入参: ref 对象流引用
// 返回: *objectStream 对象流数据, error 错误信息
func (r *Reader) readObjectStream(ref Reference) (*objectStream, error) {
	object, err := r.readObject(ref, false, false)
	if err != nil {
		return nil, err
	}
	stream, ok := object.(*Stream)
	if !ok || stream.Dictionary["Type"] != Name("ObjStm") {
		return nil, fmt.Errorf("missing object stream")
	}
	nObj, err := r.Resolve(stream.Dictionary["N"])
	if err != nil {
		return nil, err
	}
	firstObj, err := r.Resolve(stream.Dictionary["First"])
	if err != nil {
		return nil, err
	}
	nVal, ok1 := nObj.(Integer)
	firstVal, ok2 := firstObj.(Integer)
	count, first := int64(nVal), int64(firstVal)
	if !ok1 || !ok2 || count <= 0 || first < 0 {
		return nil, fmt.Errorf("invalid object stream header")
	}
	pooled, data, err := stream.decodePooledWithHint(context.Background(), r, r.warning, 0)
	if err != nil {
		releaseStreamBuffer(pooled)
		return nil, err
	}
	defer func() {
		releaseStreamBuffer(pooled)
	}()
	if first > int64(len(data)) || count > (first+1)/4 {
		return nil, fmt.Errorf("invalid object stream dimensions")
	}
	bodyLen := int64(len(data)) - first
	hdr := data[:first]
	hdrLen := len(hdr)
	pos := 0
	scanNonNegInt := func() (int64, bool) {
		for pos < hdrLen {
			b := hdr[pos]
			if pdfCharTable[b]&pdfCharSpace != 0 {
				pos++
			} else if b == '%' {
				for pos < hdrLen && hdr[pos] != '\r' && hdr[pos] != '\n' {
					pos++
				}
			} else {
				break
			}
		}
		if pos >= hdrLen {
			return 0, false
		}
		if hdr[pos] == '+' {
			pos++
			if pos >= hdrLen {
				return 0, false
			}
		}
		start := pos
		var val uint64
		for pos < hdrLen {
			b := hdr[pos]
			if pdfCharTable[b]&pdfCharDigit != 0 {
				d := uint64(b - '0')
				if val > (math.MaxInt64-d)/10 {
					return 0, false
				}
				val = val*10 + d
				pos++
				continue
			}
			if pdfCharTable[b]&pdfCharDelim == 0 {
				return 0, false
			}
			break
		}
		if pos == start {
			return 0, false
		}
		return int64(val), true
	}
	initial := int(min(count, int64(4096)))
	ids := make([]int64, 0, initial)
	offsets := make([]int64, 0, initial+1)
	var seenIDs map[int64]struct{}
	prevID := int64(0)
	ordered := true
	for i := int64(0); i < count; i++ {
		id, ok1 := scanNonNegInt()
		off, ok2 := scanNonNegInt()
		if !ok1 || !ok2 || id <= 0 || off < 0 || off > bodyLen || (i > 0 && off <= offsets[i-1]) {
			return nil, fmt.Errorf("invalid object stream index")
		}
		if ordered {
			if id > prevID {
				prevID = id
			} else {
				ordered = false
				seenIDs = make(map[int64]struct{}, int(count))
				for _, prev := range ids {
					seenIDs[prev] = struct{}{}
				}
				if _, exists := seenIDs[id]; exists {
					return nil, fmt.Errorf("duplicate object stream number")
				}
				seenIDs[id] = struct{}{}
			}
		} else {
			if _, exists := seenIDs[id]; exists {
				return nil, fmt.Errorf("duplicate object stream number")
			}
			seenIDs[id] = struct{}{}
		}
		ids = append(ids, id)
		offsets = append(offsets, off)
	}
	for pos < hdrLen {
		b := hdr[pos]
		if pdfCharTable[b]&pdfCharSpace != 0 {
			pos++
		} else if b == '%' {
			for pos < hdrLen && hdr[pos] != '\r' && hdr[pos] != '\n' {
				pos++
			}
		} else {
			break
		}
	}
	if pos != hdrLen {
		return nil, fmt.Errorf("object stream index mismatch")
	}
	offsets = append(offsets, bodyLen)
	var body []byte
	var bodyCap int64
	if pooled != nil && int64(cap(data)) <= bodyLen+bodyLen/4+4096 {
		body = data[first:len(data):len(data)]
		bodyCap = int64(cap(data))
		pooled.data = nil
		pooled = nil
	} else {
		body = make([]byte, bodyLen)
		copy(body, data[first:])
		bodyCap = int64(cap(body))
	}
	return &objectStream{reference: ref, data: body, ids: ids, offsets: offsets, bytes: bodyCap + 8*(count*2+1)}, nil
}

// get 查询指定对象编号的交叉引用条目
// 入参: id 对象编号
// 返回: xrefEntry 交叉引用条目, bool 是否存在
func (t *xrefTable) get(id int64) (xrefEntry, bool) {
	if t == nil {
		return xrefEntry{}, false
	}
	if id >= 0 && id < int64(len(t.dense)) {
		e := t.dense[id]
		return e, e.present
	}
	if t.sparse != nil {
		e, ok := t.sparse[id]
		return e, ok
	}
	return xrefEntry{}, false
}

// set 写入或更新单个交叉引用条目（仅在独占构建或写时复制后调用）
// 入参: id 对象编号, entry 交叉引用条目
func (t *xrefTable) set(id int64, entry xrefEntry) {
	entry.present = true
	if id >= 0 && id < int64(len(t.dense)) {
		if !t.dense[id].present {
			t.count++
		}
		t.dense[id] = entry
		return
	}
	if t.sparse == nil {
		t.sparse = make(map[int64]xrefEntry)
	}
	if _, existed := t.sparse[id]; !existed {
		t.count++
	}
	t.sparse[id] = entry
}

// len 返回交叉引用表中有效条目总数
// 返回: int 条目数
func (t *xrefTable) len() int {
	if t == nil {
		return 0
	}
	return t.count
}

// forEach 遍历全部交叉引用条目，回调返回false提前终止
// 入参: fn 遍历回调函数
func (t *xrefTable) forEach(fn func(id int64, entry xrefEntry) bool) {
	if t == nil {
		return
	}
	for id, e := range t.dense {
		if e.present {
			if !fn(int64(id), e) {
				return
			}
		}
	}
	for id, e := range t.sparse {
		if !fn(id, e) {
			return
		}
	}
}

// growDense 按需扩展稠密切片至目标长度，避免高频小幅追加导致多次重分配
// 入参: need 目标稠密长度
func (t *xrefTable) growDense(need int) {
	if need <= len(t.dense) {
		return
	}
	if need <= cap(t.dense) {
		t.dense = t.dense[:need]
		return
	}
	nextCap := need
	if len(t.dense) > 0 && nextCap < cap(t.dense)*2 {
		nextCap = min(cap(t.dense)*2, xrefDenseMax)
		if nextCap < need {
			nextCap = need
		}
	}
	grown := make([]xrefEntry, need, nextCap)
	copy(grown, t.dense)
	t.dense = grown
}

// setNew 写入尚不存在的交叉引用条目，已存在时返回false，稀疏超大编号自动落辅助map
// 入参: id 对象编号, entry 交叉引用条目, denseLimit 稠密切片允许的最大上界
// 返回: bool 是否为新条目
func (t *xrefTable) setNew(id int64, entry xrefEntry, denseLimit int64) bool {
	entry.present = true
	if id >= 0 && id < int64(len(t.dense)) {
		if t.dense[id].present {
			return false
		}
		t.dense[id] = entry
		t.count++
		return true
	}
	if id >= 0 && id < denseLimit {
		if t.sparse != nil {
			if _, exists := t.sparse[id]; exists {
				return false
			}
		}
		t.growDense(int(id) + 1)
		t.dense[id] = entry
		t.count++
		return true
	}
	if t.sparse == nil {
		t.sparse = make(map[int64]xrefEntry)
	}
	if _, exists := t.sparse[id]; exists {
		return false
	}
	t.sparse[id] = entry
	t.count++
	return true
}

// mergeHybrid 将混合交叉引用流条目合入当前区段，未定义或原为空闲项时覆盖为非空闲条目
// 入参: supplement 混合交叉引用流表
func (t *xrefTable) mergeHybrid(supplement *xrefTable) {
	if supplement == nil || supplement.count == 0 {
		return
	}
	denseLimit := min(int64(xrefDenseMax), max(int64(t.count+supplement.count)*2, 1024))
	if len(supplement.dense) > len(t.dense) && int64(len(supplement.dense)) <= denseLimit {
		t.growDense(len(supplement.dense))
	}
	supplement.forEach(func(id int64, entry xrefEntry) bool {
		existing, exists := t.get(id)
		if !exists || existing.kind == 0 && entry.kind != 0 {
			if id >= 0 && id < int64(len(t.dense)) {
				entry.present = true
				if !t.dense[id].present {
					t.count++
				}
				t.dense[id] = entry
			} else {
				t.set(id, entry)
			}
		}
		return true
	})
}

// mergeOlder 将较旧Prev区段的交叉引用条目合入当前主表，保留最新区段已有条目
// 入参: older 较旧交叉引用表
func (t *xrefTable) mergeOlder(older *xrefTable) {
	if older == nil || older.count == 0 {
		return
	}
	denseLimit := min(int64(xrefDenseMax), max(int64(t.count+older.count)*2, 1024))
	if len(older.dense) > len(t.dense) && int64(len(older.dense)) <= denseLimit {
		t.growDense(len(older.dense))
	}
	for id, entry := range older.dense {
		if !entry.present {
			continue
		}
		if id < len(t.dense) {
			if !t.dense[id].present {
				t.dense[id] = entry
				t.count++
			}
			continue
		}
		if _, exists := t.sparse[int64(id)]; !exists {
			t.set(int64(id), entry)
		}
	}
	for id, entry := range older.sparse {
		if _, exists := t.get(id); !exists {
			t.set(id, entry)
		}
	}
}

// trimAbove 检测或裁剪对象号大于等于size的越界条目
// 入参: size Trailer声明的Size上限, drop 是否删除越界条目
// 返回: bool 是否存在越界条目
func (t *xrefTable) trimAbove(size int64, drop bool) bool {
	if t == nil || size < 0 {
		return false
	}
	exceeded := false
	if size < int64(len(t.dense)) {
		for id := int(size); id < len(t.dense); id++ {
			if t.dense[id].present {
				exceeded = true
				if drop {
					t.dense[id] = xrefEntry{}
					t.count--
				} else {
					break
				}
			}
		}
		if drop {
			t.dense = t.dense[:int(size)]
		}
	}
	if len(t.sparse) > 0 {
		for id := range t.sparse {
			if id >= size {
				exceeded = true
				if drop {
					delete(t.sparse, id)
					t.count--
				}
			}
		}
	}
	return exceeded
}

// shiftPositions 将全部非零在用条目的文件偏移平移base字节
// 入参: base 嵌入PDF文件头基址
func (t *xrefTable) shiftPositions(base int64) {
	if t == nil || base == 0 {
		return
	}
	for id := 1; id < len(t.dense); id++ {
		if t.dense[id].present && t.dense[id].kind == 1 {
			t.dense[id].position += base
		}
	}
	for id, entry := range t.sparse {
		if id != 0 && entry.kind == 1 {
			entry.position += base
			t.sparse[id] = entry
		}
	}
}

// clone 复制交叉引用表供写时复制或独立重写视图使用
// 返回: *xrefTable 独立副本
func (t *xrefTable) clone() *xrefTable {
	if t == nil {
		return &xrefTable{}
	}
	out := &xrefTable{count: t.count}
	if len(t.dense) > 0 {
		out.dense = make([]xrefEntry, len(t.dense))
		copy(out.dense, t.dense)
	}
	if len(t.sparse) > 0 {
		out.sparse = maps.Clone(t.sparse)
	}
	return out
}

// lookupIndex 在异常恢复路径按需懒构建对象号到槽位映射，避免常规读取分配大map
// 入参: id 对象编号
// 返回: int64 槽位索引, bool 是否存在
func (s *objectStream) lookupIndex(id int64) (int64, bool) {
	s.indicesOnce.Do(func() {
		m := make(map[int64]int64, len(s.ids))
		for i, num := range s.ids {
			m[num] = int64(i)
		}
		s.indices = m
	})
	idx, ok := s.indices[id]
	return idx, ok
}

// do 合并相同键的并发加载，隔离调用方Context取消错误
// 入参: ctx 可选取消上下文, key 去重键, fn 实际加载函数
// 返回: V 加载结果, error 加载或取消错误
func (g *singleFlight[K, V]) do(ctx context.Context, key K, fn func() (V, error)) (V, error) {
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				var zero V
				return zero, err
			}
		}
		g.mu.Lock()
		if call, ok := g.calls[key]; ok {
			g.mu.Unlock()
			if ctx != nil {
				select {
				case <-call.done:
				case <-ctx.Done():
					var zero V
					return zero, ctx.Err()
				}
			} else {
				<-call.done
			}
			if call.err != nil && (errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded)) && (ctx == nil || ctx.Err() == nil) {
				continue
			}
			return call.val, call.err
		}
		call := &flightCall[V]{done: make(chan struct{})}
		if g.calls == nil {
			g.calls = make(map[K]*flightCall[V])
		}
		g.calls[key] = call
		g.mu.Unlock()
		val, err := g.runCall(key, call, fn)
		return val, err
	}
}

// runCall 执行实际加载回调并确保无论正常返回或异常均清理挂起项并唤醒等待者
// 入参: key 去重键, call 本次调用节点, fn 加载回调
// 返回: V 加载结果, error 加载错误
func (g *singleFlight[K, V]) runCall(key K, call *flightCall[V], fn func() (V, error)) (V, error) {
	completed := false
	defer func() {
		if !completed {
			call.err = fmt.Errorf("singleFlight callback panicked")
		}
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(call.done)
	}()
	call.val, call.err = fn()
	completed = true
	return call.val, call.err
}

// clear 释放共享缓存中保留的全部字体、分片对象流及ICC配置引用
func (s *readerSharedCache) clear() {
	if s == nil {
		return
	}
	s.fontMu.Lock()
	clear(s.fonts)
	s.fonts = nil
	s.fontHand = nil
	s.fontCacheBytes = 0
	s.fontMu.Unlock()
	for i := range s.objStmShards {
		sh := &s.objStmShards[i]
		sh.mu.Lock()
		clear(sh.items)
		sh.items = nil
		sh.hand = nil
		sh.used = 0
		sh.snap.Store(nil)
		sh.mu.Unlock()
	}
	s.objStmSlots.Store(0)
	s.objStmUsed.Store(0)
	s.iccMu.Lock()
	clear(s.colorProfiles)
	s.colorProfiles = nil
	s.colorProfileHand = nil
	clear(s.iccByRef)
	s.iccByRef = nil
	s.iccRefHand = nil
	s.iccCacheBytes = 0
	s.iccMu.Unlock()
	s.jbig2Mu.Lock()
	s.jbig2Globals.Store(nil)
	s.jbig2Mu.Unlock()
}

// evictObjStmsAcrossShards 按跨分片Clock轮询公平释放共享对象流缓存直至槽数与字节均满足预算
// 入参: skipShard 首轮跳过的新写入分片, skipNode 保留不淘汰的新写入节点
func (s *readerSharedCache) evictObjStmsAcrossShards(skipShard uint32, skipNode *objStmCacheNode) {
	maxSlots, maxBytes := s.objStmCacheLimits()
	for round := 0; s.objStmSlots.Load() > maxSlots || s.objStmUsed.Load() > maxBytes; round++ {
		progressed := false
		for step := 0; step < objStmCacheShards && (s.objStmSlots.Load() > maxSlots || s.objStmUsed.Load() > maxBytes); step++ {
			idx := s.objStmEvictCursor.Add(1) & (objStmCacheShards - 1)
			if round == 0 && idx == skipShard {
				continue
			}
			sh := &s.objStmShards[idx]
			sh.mu.Lock()
			if s.objStmSlots.Load() > maxSlots || s.objStmUsed.Load() > maxBytes {
				if freed, ok := sh.evictOneLocked(skipNode); ok {
					sh.publishSnapLocked()
					s.objStmSlots.Add(-1)
					s.objStmUsed.Add(-freed)
					progressed = true
				}
			}
			sh.mu.Unlock()
		}
		if !progressed && round > 0 {
			return
		}
	}
}

// linkLocked 将对象流缓存节点插入分片Clock循环链表，调用方须持有分片写锁
// 入参: node 待插入节点
func (sh *objStmCacheShard) linkLocked(node *objStmCacheNode) {
	if sh.hand == nil {
		node.prev = node
		node.next = node
		sh.hand = node
		return
	}
	prev := sh.hand.prev
	node.prev = prev
	node.next = sh.hand
	prev.next = node
	sh.hand.prev = node
}

// unlinkLocked 将对象流缓存节点从分片Clock循环链表摘除，调用方须持有分片写锁
// 入参: node 待摘除节点
func (sh *objStmCacheShard) unlinkLocked(node *objStmCacheNode) {
	if node.next == node {
		sh.hand = nil
	} else {
		node.prev.next = node.next
		node.next.prev = node.prev
		if sh.hand == node {
			sh.hand = node.next
		}
	}
	node.prev = nil
	node.next = nil
}

// publishSnapLocked 构造并原子发布当前分片不可变只读快照切片，调用方须持有分片写锁
func (sh *objStmCacheShard) publishSnapLocked() {
	if len(sh.items) == 0 {
		sh.snap.Store(nil)
		return
	}
	slots := make([]objStmSnapSlot, 0, len(sh.items))
	for k, node := range sh.items {
		slots = append(slots, objStmSnapSlot{key: k, node: node})
	}
	sh.snap.Store(&slots)
}

// evictOneLocked 按Clock算法在分片内淘汰一个非skip对象流节点并返回释放字节数，调用方须持有分片写锁
// 入参: skip 保留不淘汰的新插入节点
// 返回: int64 释放的字节数, bool 是否成功淘汰节点
func (sh *objStmCacheShard) evictOneLocked(skip *objStmCacheNode) (int64, bool) {
	if sh.hand == nil {
		return 0, false
	}
	maxSteps := len(sh.items)*2 + 2
	for range maxSteps {
		cur := sh.hand
		if cur == nil {
			return 0, false
		}
		if cur == skip {
			if cur.next == cur {
				return 0, false
			}
			sh.hand = cur.next
			continue
		}
		if cur.refBit.Load() != 0 {
			cur.refBit.Store(0)
			sh.hand = cur.next
			continue
		}
		sh.unlinkLocked(cur)
		delete(sh.items, cur.key)
		freed := cur.entry.stream.bytes
		sh.used -= freed
		return freed, true
	}
	return 0, false
}

// linkStreamLocked 将流缓存节点插入分片Clock循环链表，调用方须持有分片写锁
// 入参: entry 待插入节点
func (s *objectCacheShard) linkStreamLocked(entry *objectCacheEntry) {
	if s.hand == nil {
		entry.prev = entry
		entry.next = entry
		s.hand = entry
		return
	}
	prev := s.hand.prev
	entry.prev = prev
	entry.next = s.hand
	prev.next = entry
	s.hand.prev = entry
}

// unlinkStreamLocked 将流缓存节点从分片Clock循环链表摘除，调用方须持有分片写锁
// 入参: entry 待摘除节点
func (s *objectCacheShard) unlinkStreamLocked(entry *objectCacheEntry) {
	if entry.next == entry {
		s.hand = nil
	} else {
		entry.prev.next = entry.next
		entry.next.prev = entry.prev
		if s.hand == entry {
			s.hand = entry.next
		}
	}
	entry.prev = nil
	entry.next = nil
}

// evictOneClockLocked 在分片内按Clock算法淘汰一个流节点并返回释放字节数，调用方须持有分片写锁
// 入参: skip 不允许淘汰的当前节点，可为nil
// 返回: int64 释放的字节数
func (s *objectCacheShard) evictOneClockLocked(skip *objectCacheEntry) int64 {
	if s.hand == nil {
		return 0
	}
	maxSteps := len(s.streams)*2 + 2
	for range maxSteps {
		cur := s.hand
		if cur == nil {
			return 0
		}
		if cur == skip {
			if cur.next == cur {
				return 0
			}
			s.hand = cur.next
			continue
		}
		if cur.refBit.Load() != 0 {
			cur.refBit.Store(0)
			s.hand = cur.next
			continue
		}
		s.unlinkStreamLocked(cur)
		delete(s.streams, cur.key)
		s.used -= cur.size
		return cur.size
	}
	return 0
}

// linkObjectLocked 将非流对象节点插入分片Clock循环链表，调用方须持有分片写锁
// 入参: entry 待插入节点
func (s *objectCacheShard) linkObjectLocked(entry *objectValueEntry) {
	if s.objHand == nil {
		entry.prev = entry
		entry.next = entry
		s.objHand = entry
		return
	}
	prev := s.objHand.prev
	entry.prev = prev
	entry.next = s.objHand
	prev.next = entry
	s.objHand.prev = entry
}

// unlinkObjectLocked 将非流对象节点从分片Clock循环链表摘除，调用方须持有分片写锁
// 入参: entry 待摘除节点
func (s *objectCacheShard) unlinkObjectLocked(entry *objectValueEntry) {
	if entry.next == entry {
		s.objHand = nil
	} else {
		entry.prev.next = entry.next
		entry.next.prev = entry.prev
		if s.objHand == entry {
			s.objHand = entry.next
		}
	}
	entry.prev = nil
	entry.next = nil
}

// evictOneObjectClockLocked 在分片内按Clock算法淘汰一个非流对象节点并返回释放字节数，调用方须持有分片写锁
// 入参: skip 不允许淘汰的当前节点，可为nil
// 返回: int64 释放的字节数
func (s *objectCacheShard) evictOneObjectClockLocked(skip *objectValueEntry) int64 {
	if s.objHand == nil {
		return 0
	}
	maxSteps := len(s.objects)*2 + 2
	for range maxSteps {
		cur := s.objHand
		if cur == nil {
			return 0
		}
		if cur == skip {
			if cur.next == cur {
				return 0
			}
			s.objHand = cur.next
			continue
		}
		if cur.refBit.Load() != 0 {
			cur.refBit.Store(0)
			s.objHand = cur.next
			continue
		}
		s.unlinkObjectLocked(cur)
		delete(s.objects, cur.key)
		s.objUsed -= cur.size
		return cur.size
	}
	return 0
}

// shardIndex 计算对象引用在当前缓存分片数组中的下标
// 入参: ref 对象引用
// 返回: uint32 分片下标
func (c *objectCache) shardIndex(ref Reference) uint32 {
	h := uint64(ref.Number)*0x9e3779b97f4a7c15 ^ uint64(ref.Generation)*0xbf58476d1ce4e5b9
	return uint32(h^(h>>32)) & c.shardMask
}

// isClosed 检查对象缓存或其原始缓存是否已随根阅读器关闭
// 返回: bool 是否已关闭
func (c *objectCache) isClosed() bool {
	if c == nil {
		return false
	}
	if c.closed.Load() {
		return true
	}
	return c.origin != nil && c.origin != c && c.origin.closed.Load()
}

// get 按流解密模式查询缓存对象，非共享根阅读器零锁直访，跨Fork共享模式持单分片读锁
// 入参: ref 对象引用, embedded 是否按内嵌文件流模式查询
// 返回: Object 缓存对象, bool 是否命中
func (c *objectCache) get(ref Reference, embedded bool) (Object, bool) {
	if c == nil || c.isClosed() || len(c.shards) == 0 {
		return nil, false
	}
	s := &c.shards[c.shardIndex(ref)]
	locked := !c.unshared.Load()
	if locked {
		s.mu.RLock()
		if c.isClosed() {
			s.mu.RUnlock()
			return nil, false
		}
	}
	if s.pinned != nil {
		if value, ok := s.pinned[ref]; ok {
			if locked {
				s.mu.RUnlock()
			}
			return value, true
		}
	}
	if s.objects != nil {
		if entry, ok := s.objects[ref]; ok {
			if entry.refBit.Load() == 0 {
				entry.refBit.Store(1)
			}
			value := entry.value
			if locked {
				s.mu.RUnlock()
			}
			return value, true
		}
	}
	if s.streams != nil {
		if entry, ok := s.streams[streamCacheKey{ref: ref, embedded: embedded}]; ok {
			if entry.refBit.Load() == 0 {
				entry.refBit.Store(1)
			}
			value := entry.value
			if locked {
				s.mu.RUnlock()
			}
			return value, true
		}
	}
	if locked {
		s.mu.RUnlock()
	}
	return nil, false
}

// set 按流解密模式写入对象缓存，非共享根阅读器零锁直访，非流对象与流对象均受独立字节预算与Clock淘汰约束
// 入参: ref 对象引用, value 对象值, embedded 是否为内嵌文件流解密结果
func (c *objectCache) set(ref Reference, value Object, embedded bool) {
	if c == nil || c.isClosed() || len(c.shards) == 0 {
		return
	}
	idx := c.shardIndex(ref)
	s := &c.shards[idx]
	locked := !c.unshared.Load()
	if locked {
		s.mu.Lock()
		if c.isClosed() {
			s.mu.Unlock()
			return
		}
	}
	if s.pinned != nil {
		if _, ok := s.pinned[ref]; ok {
			s.pinned[ref] = value
			if locked {
				s.mu.Unlock()
			}
			return
		}
	}
	stream, isStream := value.(*Stream)
	if !isStream {
		if s.streams != nil {
			for _, mode := range [2]bool{false, true} {
				key := streamCacheKey{ref: ref, embedded: mode}
				if entry, ok := s.streams[key]; ok {
					s.unlinkStreamLocked(entry)
					delete(s.streams, key)
					s.used -= entry.size
					c.used.Add(-entry.size)
				}
			}
		}
		if s.objects != nil {
			if prev, ok := s.objects[ref]; ok {
				s.unlinkObjectLocked(prev)
				delete(s.objects, ref)
				s.objUsed -= prev.size
				c.objUsed.Add(-prev.size)
				c.objCount.Add(-1)
			}
		}
		if c.objBudget <= 0 {
			if locked {
				s.mu.Unlock()
			}
			return
		}
		size := estimateObjectBytes(value, 0) + 64
		if size > c.objBudget {
			if locked {
				s.mu.Unlock()
			}
			return
		}
		if s.objects == nil {
			s.objects = make(map[Reference]*objectValueEntry)
		}
		entry := &objectValueEntry{key: ref, value: value, size: size}
		entry.refBit.Store(1)
		s.objects[ref] = entry
		s.linkObjectLocked(entry)
		s.objUsed += size
		c.objCount.Add(1)
		totalObjUsed := c.objUsed.Add(size)
		if totalObjUsed > c.objBudget {
			if len(c.shards) <= 1 {
				for totalObjUsed > c.objBudget {
					freed := s.evictOneObjectClockLocked(entry)
					if freed == 0 {
						break
					}
					c.objCount.Add(-1)
					totalObjUsed = c.objUsed.Add(-freed)
				}
			} else if s.objUsed > c.objBudget/int64(len(c.shards)) {
				if freed := s.evictOneObjectClockLocked(entry); freed > 0 {
					c.objCount.Add(-1)
					totalObjUsed = c.objUsed.Add(-freed)
				}
			}
		}
		if locked {
			s.mu.Unlock()
		}
		if totalObjUsed > c.objBudget {
			c.evictObjectsAcrossShards(idx, entry)
		}
		return
	}
	if s.objects != nil {
		if prev, existed := s.objects[ref]; existed {
			s.unlinkObjectLocked(prev)
			delete(s.objects, ref)
			s.objUsed -= prev.size
			c.objUsed.Add(-prev.size)
			c.objCount.Add(-1)
		}
	}
	key := streamCacheKey{ref: ref, embedded: embedded}
	size := int64(len(stream.Data)) + 256
	if s.streams != nil {
		if entry, ok := s.streams[key]; ok {
			s.unlinkStreamLocked(entry)
			delete(s.streams, key)
			s.used -= entry.size
			c.used.Add(-entry.size)
		}
	}
	if c.budget <= 0 || size > c.budget {
		if locked {
			s.mu.Unlock()
		}
		return
	}
	if s.streams == nil {
		s.streams = make(map[streamCacheKey]*objectCacheEntry)
	}
	entry := &objectCacheEntry{key: key, value: stream, size: size}
	entry.refBit.Store(1)
	s.streams[key] = entry
	s.linkStreamLocked(entry)
	s.used += size
	totalUsed := c.used.Add(size)
	if totalUsed > c.budget {
		if len(c.shards) <= 1 {
			for totalUsed > c.budget {
				freed := s.evictOneClockLocked(entry)
				if freed == 0 {
					break
				}
				totalUsed = c.used.Add(-freed)
			}
		} else if s.used > c.budget/int64(len(c.shards)) {
			if freed := s.evictOneClockLocked(entry); freed > 0 {
				totalUsed = c.used.Add(-freed)
			}
		}
	}
	if locked {
		s.mu.Unlock()
	}
	if totalUsed > c.budget {
		c.evictAcrossShards(idx, entry)
	}
}

// evictObjectsAcrossShards 按跨分片Clock轮询公平释放非流对象缓存直至总字节不超过预算
// 入参: skipShard 跳过起始分片, skipEntry 不允许淘汰的新写入节点
func (c *objectCache) evictObjectsAcrossShards(skipShard uint32, skipEntry *objectValueEntry) {
	nShards := len(c.shards)
	locked := !c.unshared.Load()
	for round := 0; !c.isClosed() && c.objUsed.Load() > c.objBudget; round++ {
		progressed := false
		for step := 0; step < nShards && !c.isClosed() && c.objUsed.Load() > c.objBudget; step++ {
			idx := c.objEvictCursor.Add(1) & c.shardMask
			if round == 0 && idx == skipShard {
				continue
			}
			s := &c.shards[idx]
			if locked {
				s.mu.Lock()
				if c.isClosed() {
					s.mu.Unlock()
					return
				}
			}
			if c.objUsed.Load() > c.objBudget {
				if freed := s.evictOneObjectClockLocked(skipEntry); freed > 0 {
					c.objCount.Add(-1)
					c.objUsed.Add(-freed)
					progressed = true
				}
			}
			if locked {
				s.mu.Unlock()
			}
		}
		if !progressed && (round > 0 || nShards <= 1) {
			return
		}
	}
}

// evictAcrossShards 按跨分片Clock轮询公平释放流缓存直至总字节不超过预算
// 入参: skipShard 跳过起始分片, skipEntry 不允许淘汰的新写入节点
func (c *objectCache) evictAcrossShards(skipShard uint32, skipEntry *objectCacheEntry) {
	nShards := len(c.shards)
	locked := !c.unshared.Load()
	for round := 0; !c.isClosed() && c.used.Load() > c.budget; round++ {
		progressed := false
		for step := 0; step < nShards && !c.isClosed() && c.used.Load() > c.budget; step++ {
			idx := c.evictCursor.Add(1) & c.shardMask
			if round == 0 && idx == skipShard {
				continue
			}
			s := &c.shards[idx]
			if locked {
				s.mu.Lock()
				if c.isClosed() {
					s.mu.Unlock()
					return
				}
			}
			if c.used.Load() > c.budget {
				if freed := s.evictOneClockLocked(skipEntry); freed > 0 {
					c.used.Add(-freed)
					progressed = true
				}
			}
			if locked {
				s.mu.Unlock()
			}
		}
		if !progressed && (round > 0 || nShards <= 1) {
			return
		}
	}
}

// has 检查引用是否已在缓存中，不改变淘汰顺序
// 入参: ref 对象引用
// 返回: bool 是否已缓存
func (c *objectCache) has(ref Reference) bool {
	if c == nil || c.isClosed() || len(c.shards) == 0 {
		return false
	}
	s := &c.shards[c.shardIndex(ref)]
	s.mu.RLock()
	defer s.mu.RUnlock()
	if c.isClosed() {
		return false
	}
	if s.pinned != nil {
		if _, ok := s.pinned[ref]; ok {
			return true
		}
	}
	if s.objects != nil {
		if _, ok := s.objects[ref]; ok {
			return true
		}
	}
	if s.streams != nil {
		if _, ok := s.streams[streamCacheKey{ref: ref, embedded: false}]; ok {
			return true
		}
		if _, ok := s.streams[streamCacheKey{ref: ref, embedded: true}]; ok {
			return true
		}
	}
	return false
}

// delete 移除非固定缓存条目
// 入参: ref 对象引用
func (c *objectCache) delete(ref Reference) {
	if c == nil || len(c.shards) == 0 {
		return
	}
	s := &c.shards[c.shardIndex(ref)]
	s.mu.Lock()
	if s.objects != nil {
		if prev, existed := s.objects[ref]; existed {
			s.unlinkObjectLocked(prev)
			delete(s.objects, ref)
			s.objUsed -= prev.size
			c.objUsed.Add(-prev.size)
			c.objCount.Add(-1)
		}
	}
	if s.streams != nil {
		for _, mode := range [2]bool{false, true} {
			key := streamCacheKey{ref: ref, embedded: mode}
			if entry, ok := s.streams[key]; ok {
				s.unlinkStreamLocked(entry)
				delete(s.streams, key)
				s.used -= entry.size
				c.used.Add(-entry.size)
			}
		}
	}
	s.mu.Unlock()
}

// snapshot 复制当前全部缓存引用集合
// 返回: map[Reference]bool 已缓存引用集合
func (c *objectCache) snapshot() map[Reference]bool {
	if c == nil {
		return map[Reference]bool{}
	}
	result := make(map[Reference]bool, max(0, int(c.objCount.Load())))
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.RLock()
		for ref := range s.pinned {
			result[ref] = true
		}
		for ref := range s.objects {
			result[ref] = true
		}
		for key := range s.streams {
			result[key.ref] = true
		}
		s.mu.RUnlock()
	}
	return result
}

// pruneObjectsIfOver 当非流对象缓存超过上限时清理不在保留集合中的条目
// 入参: keep 需要保留的引用集合, limit 非流对象条目上限
func (c *objectCache) pruneObjectsIfOver(keep map[Reference]bool, limit int) {
	if c == nil || c.objCount.Load() <= int64(limit) {
		return
	}
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		if len(s.objects) > 0 {
			removed := int64(0)
			freed := int64(0)
			for ref, entry := range s.objects {
				if !keep[ref] {
					s.unlinkObjectLocked(entry)
					delete(s.objects, ref)
					s.objUsed -= entry.size
					freed += entry.size
					removed++
				}
			}
			if removed > 0 {
				c.objCount.Add(-removed)
				c.objUsed.Add(-freed)
			}
		}
		s.mu.Unlock()
	}
}

// prune 删除不在保留集合中的非固定缓存条目
// 入参: keep 需要保留的引用集合
func (c *objectCache) prune(keep map[Reference]bool) {
	if c == nil {
		return
	}
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		removedObjs := int64(0)
		freedObjs := int64(0)
		for ref, entry := range s.objects {
			if !keep[ref] {
				s.unlinkObjectLocked(entry)
				delete(s.objects, ref)
				s.objUsed -= entry.size
				freedObjs += entry.size
				removedObjs++
			}
		}
		if removedObjs > 0 {
			c.objCount.Add(-removedObjs)
			c.objUsed.Add(-freedObjs)
		}
		freedBytes := int64(0)
		for key, entry := range s.streams {
			if !keep[key.ref] {
				s.unlinkStreamLocked(entry)
				delete(s.streams, key)
				s.used -= entry.size
				freedBytes += entry.size
			}
		}
		if freedBytes > 0 {
			c.used.Add(-freedBytes)
		}
		s.mu.Unlock()
	}
}

// cloneWithPinned 复制缓存并附加不参与淘汰的固定替换对象
// 入参: pinned 固定替换对象映射
// 返回: *objectCache 独立缓存副本
func (c *objectCache) cloneWithPinned(pinned map[Reference]Object) *objectCache {
	budget := int64(streamCacheBudget)
	objBudget := int64(objectCacheBudget)
	shardCount := objectCacheShards
	if c != nil {
		budget = c.budget
		objBudget = c.objBudget
		if len(c.shards) > 0 {
			shardCount = len(c.shards)
		}
	}
	clone := newObjectCacheWithOptions(budget, objBudget, shardCount)
	for ref, value := range pinned {
		s := &clone.shards[clone.shardIndex(ref)]
		if s.pinned == nil {
			s.pinned = make(map[Reference]Object)
		}
		s.pinned[ref] = value
	}
	if c == nil {
		return clone
	}
	clone.origin = c.origin
	for i := range c.shards {
		src := &c.shards[i]
		dst := &clone.shards[i]
		src.mu.RLock()
		if len(src.pinned) > 0 {
			if dst.pinned == nil {
				dst.pinned = make(map[Reference]Object, len(src.pinned))
			}
			for ref, value := range src.pinned {
				if _, overridden := dst.pinned[ref]; !overridden {
					dst.pinned[ref] = value
				}
			}
		}
		if src.objHand != nil {
			dst.objects = make(map[Reference]*objectValueEntry, len(src.objects))
			for cur := src.objHand; ; {
				if _, overridden := dst.pinned[cur.key]; !overridden {
					item := &objectValueEntry{key: cur.key, value: cur.value, size: cur.size}
					item.refBit.Store(cur.refBit.Load())
					dst.objects[item.key] = item
					dst.linkObjectLocked(item)
					dst.objUsed += item.size
					clone.objUsed.Add(item.size)
					clone.objCount.Add(1)
				}
				cur = cur.next
				if cur == src.objHand {
					break
				}
			}
		}
		if src.hand != nil {
			dst.streams = make(map[streamCacheKey]*objectCacheEntry, len(src.streams))
			for cur := src.hand; ; {
				if _, overridden := dst.pinned[cur.key.ref]; !overridden {
					item := &objectCacheEntry{key: cur.key, value: cur.value, size: cur.size}
					item.refBit.Store(cur.refBit.Load())
					dst.streams[item.key] = item
					dst.linkStreamLocked(item)
					dst.used += item.size
					clone.used.Add(item.size)
				}
				cur = cur.next
				if cur == src.hand {
					break
				}
			}
		}
		src.mu.RUnlock()
	}
	return clone
}

// closeAll 标记缓存关闭并逐分片清空全部缓存条目
func (c *objectCache) closeAll() {
	if c == nil {
		return
	}
	c.closed.Store(true)
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		clear(s.objects)
		clear(s.pinned)
		clear(s.streams)
		s.objects = nil
		s.objHand = nil
		s.objUsed = 0
		s.pinned = nil
		s.streams = nil
		s.hand = nil
		s.used = 0
		s.mu.Unlock()
	}
	c.used.Store(0)
	c.objUsed.Store(0)
	c.objCount.Store(0)
}

// Error 返回原始对象解密错误描述
// 返回: string 错误描述
func (e *objectSecurityError) Error() string {
	return e.err.Error()
}

// Unwrap 保留原始对象解密错误供调用方检查
// 返回: error 原始错误
func (e *objectSecurityError) Unwrap() error {
	return e.err
}

// Is 使对象安全错误匹配导出哨兵错误ErrDecrypt
// 入参: target 目标错误
// 返回: bool 是否匹配ErrDecrypt
func (e *objectSecurityError) Is(target error) bool {
	return target == ErrDecrypt
}

// objectBoundary 检查后续对象头或交叉引用边界，不解析后续对象内容
// 返回: bool 是否位于明确的对象边界
func (p *objectParser) objectBoundary() bool {
	token := p.token()
	if token == "xref" || token == "trailer" || token == "startxref" {
		return true
	}
	number, err := strconv.ParseInt(token, 10, 64)
	if err != nil || number <= 0 {
		return false
	}
	generation, err := strconv.ParseInt(p.token(), 10, 64)
	return err == nil && generation >= 0 && generation <= 65535 && p.token() == "obj"
}
