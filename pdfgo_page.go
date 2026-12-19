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

package pdfgo

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
)

// maxRepeatedPageNodes 限制诊断模式下页面树非循环重复节点的累计重访次数，防止DAG指数展开
const maxRepeatedPageNodes = 4096

// Rectangle 表示PDF用户空间中的矩形坐标
type Rectangle struct {
	XMin, YMin, XMax, YMax float64
}

// Page 保存页面字典及继承后生效的页面属性
type Page struct {
	Reference  Reference
	Dictionary Dictionary
	Resources  Dictionary
	MediaBox   Rectangle
	CropBox    Rectangle
	Rotation   int
	UserUnit   float64
	reader     *Reader
	cache      *objectCache
}

// pageAttributes 保存页面树可继承的四项属性
type pageAttributes struct {
	resources Object
	mediaBox  Object
	cropBox   Object
	rotation  Object
}

// limitedBuffer 将写入数据缓存在内存中，超出正数字节上限时中止写入
type limitedBuffer struct {
	buf   *streamBuffer
	limit int64
}

// WalkPages 按页面顺序访问页面，不执行动作或访问外部资源
// 入参: ctx 取消上下文, visit 页面访问函数
// 返回: error 错误信息
func (r *Reader) WalkPages(ctx context.Context, visit func(int, *Page) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid page context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing page visitor")
	}
	root, err := r.Resolve(r.Trailer["Root"])
	if err != nil {
		return err
	}
	catalog, ok := root.(Dictionary)
	if !ok {
		return fmt.Errorf("invalid catalog")
	}
	seen := map[Reference]bool{}
	active := map[Reference]bool{}
	var seenDicts map[uintptr]Dictionary
	repeated := 0
	index := 0
	type frame struct {
		kids  Array
		attrs pageAttributes
		ref   Reference
	}
	stack := []frame{{kids: Array{catalog["Pages"]}}}
	for len(stack) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		current := &stack[len(stack)-1]
		if len(current.kids) == 0 {
			delete(active, current.ref)
			stack = stack[:len(stack)-1]
			continue
		}
		object, inherited := current.kids[0], current.attrs
		current.kids = current.kids[1:]
		var ref Reference
		resolved := object
		if _, ok := object.(Reference); ok {
			var err error
			ref, resolved, err = r.resolveIndirect(object)
			if err != nil {
				return err
			}
			if active[ref] || (seen[ref] && r.warning == nil) {
				return fmt.Errorf("repeated page tree node")
			}
		} else if r.warning == nil {
			return fmt.Errorf("page tree node is not indirect")
		}
		dict, ok := resolved.(Dictionary)
		if !ok {
			return fmt.Errorf("invalid page tree node")
		}
		if ref.Number == 0 {
			identity := reflect.ValueOf(dict).Pointer()
			if seenDicts == nil {
				seenDicts = map[uintptr]Dictionary{}
			}
			if _, exists := seenDicts[identity]; exists {
				repeated++
				if repeated > maxRepeatedPageNodes {
					return fmt.Errorf("%w: repeated page tree node limit exceeded", ErrStreamLimitExceeded)
				}
			} else {
				seenDicts[identity] = dict
			}
			r.warning(Diagnostic{Message: "direct dictionary in page tree retained"})
		} else {
			if seen[ref] {
				repeated++
				if repeated > maxRepeatedPageNodes {
					return fmt.Errorf("%w: repeated page tree node limit exceeded", ErrStreamLimitExceeded)
				}
				r.warning(Diagnostic{Message: "repeated non-cyclic page tree node retained"})
			}
			seen[ref] = true
		}
		attrs := inherited
		for _, attr := range [...]struct {
			key   Name
			value *Object
		}{{"Resources", &attrs.resources}, {"MediaBox", &attrs.mediaBox}, {"CropBox", &attrs.cropBox}, {"Rotate", &attrs.rotation}} {
			value, err := r.Resolve(dict[attr.key])
			if err != nil {
				return err
			}
			if value != nil {
				*attr.value = value
			}
		}
		kind, err := r.Resolve(dict["Type"])
		if err != nil {
			return err
		}
		if kind == nil && r.warning != nil {
			if dict["Kids"] != nil {
				kind = Name("Pages")
			} else if dict["Contents"] != nil || dict["MediaBox"] != nil {
				kind = Name("Page")
			}
			if kind != nil {
				r.warning(Diagnostic{Message: "missing page tree Type inferred from node structure"})
			}
		}
		switch kind {
		case Name("Pages"):
			kids, err := r.Resolve(dict["Kids"])
			if err != nil {
				return err
			}
			array, ok := kids.(Array)
			if !ok {
				return fmt.Errorf("invalid page tree kids")
			}
			if len(stack) >= 8192 {
				return fmt.Errorf("excessive page tree depth")
			}
			if ref.Number != 0 {
				active[ref] = true
			}
			stack = append(stack, frame{kids: array, attrs: attrs, ref: ref})
		case Name("Page"):
			page, err := r.readPage(ref, dict, attrs)
			if err != nil {
				return err
			}
			if err := visit(index, page); err != nil {
				return err
			}
			index++
		default:
			return fmt.Errorf("invalid page tree type")
		}
	}
	return nil
}

// Content 读取并依次连接页面内容流，保留流间的图形状态语义
// 返回: []byte 内容操作符数据, error 错误信息
func (p *Page) Content() ([]byte, error) {
	return p.ContentContext(context.Background())
}

// Write 校验累计字节上限后追加数据
// 入参: p 待写入字节
// 返回: int 已写字节数, error 超限错误
func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit > 0 && int64(len(p)) > b.limit-int64(len(b.buf.data)) {
		return 0, fmt.Errorf("page content %w", ErrStreamLimitExceeded)
	}
	b.buf.data = append(b.buf.data, p...)
	return len(p), nil
}

// readContentPooled 按生效流字节上限借池读取页面内容流，单流页面零拷贝复用缓冲池，调用方用毕须归还
// 入参: ctx 取消Context
// 返回: *streamBuffer 可归还池化缓冲（可能为nil）, []byte 只读页面内容字节, error 读取、超限、关闭或取消错误
func (p *Page) readContentPooled(ctx context.Context) (*streamBuffer, []byte, error) {
	if p == nil || p.reader == nil || ctx == nil {
		return nil, nil, fmt.Errorf("invalid page reader")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if p.reader.isClosed() {
		return nil, nil, os.ErrClosed
	}
	maxBytes, _ := effectiveStreamLimits(p.reader, nil)
	value, err := p.reader.Resolve(p.Dictionary["Contents"])
	if err != nil {
		return nil, nil, err
	}
	if value == nil {
		return nil, nil, nil
	}
	var single *Stream
	if stream, ok := value.(*Stream); ok {
		single = stream
	} else if array, ok := value.(Array); ok && len(array) == 1 {
		resolved, err := p.reader.Resolve(array[0])
		if err != nil {
			return nil, nil, err
		}
		if resolved == nil && p.reader.warning != nil {
			p.reader.warning(Diagnostic{Message: "null entry in page Contents array has no content"})
			return nil, nil, nil
		}
		stream, ok := resolved.(*Stream)
		if !ok {
			return nil, nil, fmt.Errorf("page content is not a stream")
		}
		single = stream
	}
	if single != nil {
		pooled, data, err := p.reader.decodeStreamPooled(ctx, single)
		if err != nil {
			return nil, nil, err
		}
		if err = ctx.Err(); err == nil && maxBytes > 0 && int64(len(data)) > maxBytes {
			err = fmt.Errorf("page content %w", ErrStreamLimitExceeded)
		}
		if err != nil {
			releaseStreamBuffer(pooled)
			return nil, nil, err
		}
		return pooled, data, nil
	}
	buf := acquireStreamBuffer(0)
	out := limitedBuffer{buf: buf, limit: maxBytes}
	if _, err := p.WriteContent(ctx, &out); err != nil {
		releaseStreamBuffer(buf)
		return nil, nil, err
	}
	return buf, buf.data, nil
}

// readContentBytes 按生效流字节上限读取并拼接页面内容流，返回独立字节副本
// 入参: ctx 取消Context
// 返回: []byte 页面内容字节, error 读取、超限、关闭或取消错误
func (p *Page) readContentBytes(ctx context.Context) ([]byte, error) {
	pooled, data, err := p.readContentPooled(ctx)
	if err != nil {
		return nil, err
	}
	if pooled != nil {
		out := make([]byte, len(data))
		copy(out, data)
		releaseStreamBuffer(pooled)
		return out, nil
	}
	if data == nil {
		return nil, nil
	}
	return bytes.Clone(data), nil
}

// ContentContext 按取消上下文读取并依次连接页面内容流，保留流间的图形状态语义
// 入参: ctx 取消上下文
// 返回: []byte 内容操作符数据, error 解码、关闭或取消错误
func (p *Page) ContentContext(ctx context.Context) ([]byte, error) {
	return p.readContentBytes(ctx)
}

// WriteContent 逐个解码并输出页面内容流，以换行分隔，不拼接整页内容；单个流仍完整解码
// 入参: ctx 取消上下文，在流解码及写出间检查, writer 输出流
// 返回: int64 已写字节数, error 解码或写入错误，出错时可能已有部分输出
func (p *Page) WriteContent(ctx context.Context, writer io.Writer) (int64, error) {
	if p == nil || p.reader == nil || ctx == nil || writer == nil {
		return 0, fmt.Errorf("invalid page content context")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if p.reader.isClosed() {
		return 0, os.ErrClosed
	}
	value, err := p.reader.Resolve(p.Dictionary["Contents"])
	if err != nil {
		return 0, err
	}
	if value == nil {
		return 0, nil
	}
	objects := Array{value}
	if array, ok := value.(Array); ok {
		objects = array
	}
	var written int64
	for _, object := range objects {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		resolved, err := p.reader.Resolve(object)
		if err != nil {
			return written, err
		}
		if resolved == nil && p.reader.warning != nil {
			p.reader.warning(Diagnostic{Message: "null entry in page Contents array has no content"})
			continue
		}
		stream, ok := resolved.(*Stream)
		if !ok {
			return written, fmt.Errorf("page content is not a stream")
		}
		pooled, data, err := p.reader.decodeStreamPooled(ctx, stream)
		if err != nil {
			return written, err
		}
		var n int
		err = ctx.Err()
		if err == nil {
			n, err = writer.Write(data)
		}
		releaseStreamBuffer(pooled)
		written += int64(n)
		if err != nil {
			return written, err
		}
		if n != len(data) {
			return written, io.ErrShortWrite
		}
		n, err = io.WriteString(writer, "\n")
		written += int64(n)
		if err != nil {
			return written, err
		}
		if n != 1 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// readPage 解析继承属性并检查页面尺寸
// 入参: ref 页面引用, dict 页面字典, attrs 已继承的页面属性
// 返回: *Page 页面, error 页面属性错误
func (r *Reader) readPage(ref Reference, dict Dictionary, attrs pageAttributes) (*Page, error) {
	if attrs.mediaBox == nil && r.warning != nil {
		attrs.mediaBox = Array{Integer(0), Integer(0), Integer(612), Integer(792)}
		r.warning(Diagnostic{Message: "missing MediaBox replaced by default page size"})
	}
	media, err := r.rectangle(attrs.mediaBox)
	if err != nil {
		return nil, err
	}
	if media.XMin == media.XMax || media.YMin == media.YMax {
		if r.warning == nil {
			return nil, fmt.Errorf("empty media box")
		}
		media = Rectangle{0, 0, 612, 792}
		r.warning(Diagnostic{Message: "empty MediaBox replaced by default page size"})
	}
	crop := media
	if attrs.cropBox != nil {
		crop, err = r.rectangle(attrs.cropBox)
		if err != nil {
			return nil, err
		}
		crop = Rectangle{math.Max(media.XMin, crop.XMin), math.Max(media.YMin, crop.YMin), math.Min(media.XMax, crop.XMax), math.Min(media.YMax, crop.YMax)}
		if crop.XMin >= crop.XMax || crop.YMin >= crop.YMax {
			if r.warning == nil {
				return nil, fmt.Errorf("empty crop box")
			}
			crop = media
			r.warning(Diagnostic{Message: "empty CropBox intersection replaced by MediaBox"})
		}
	}
	resourceDict, ok := attrs.resources.(Dictionary)
	if !ok && r.warning != nil {
		if stream, valid := attrs.resources.(*Stream); valid {
			resourceDict, ok = stream.Dictionary, true
			r.warning(Diagnostic{Message: "page Resources stream dictionary retained"})
		}
	}
	if !ok && attrs.resources != nil {
		return nil, fmt.Errorf("invalid page resources")
	}
	rotation := Integer(0)
	if attrs.rotation != nil {
		rotation, ok = attrs.rotation.(Integer)
		if !ok || rotation%90 != 0 {
			return nil, fmt.Errorf("invalid page rotation")
		}
	}
	unit := 1.0
	if dict["UserUnit"] != nil {
		unit, err = r.number(dict["UserUnit"])
		if err != nil {
			return nil, err
		}
		if unit <= 0 || unit > 75000 {
			return nil, fmt.Errorf("invalid page user unit")
		}
	}
	return &Page{Reference: ref, Dictionary: dict, Resources: resourceDict, MediaBox: media, CropBox: crop, Rotation: int((rotation%360 + 360) % 360), UserUnit: unit, reader: r, cache: r.cache}, nil
}

// number 解析直接或间接数字对象
// 入参: object 数字对象或间接引用
// 返回: float64 数值, error 引用或类型错误
func (r *Reader) number(object Object) (float64, error) {
	value, err := r.Resolve(object)
	if err != nil {
		return 0, err
	}
	switch n := value.(type) {
	case Integer:
		return float64(n), nil
	case Real:
		return float64(n), nil
	default:
		return 0, fmt.Errorf("expected number")
	}
}

// rectangle 读取并规范化矩形顶点顺序
// 入参: object 矩形数组或间接引用
// 返回: Rectangle 矩形, error 引用、类型或坐标错误
func (r *Reader) rectangle(object Object) (Rectangle, error) {
	value, err := r.Resolve(object)
	if err != nil {
		return Rectangle{}, err
	}
	array, ok := value.(Array)
	if !ok || len(array) != 4 {
		return Rectangle{}, fmt.Errorf("invalid rectangle")
	}
	var values [4]float64
	for i, v := range array {
		values[i], err = r.number(v)
		if err != nil {
			return Rectangle{}, err
		}
		if math.IsNaN(values[i]) || math.IsInf(values[i], 0) {
			return Rectangle{}, fmt.Errorf("invalid rectangle coordinate")
		}
	}
	rect := Rectangle{math.Min(values[0], values[2]), math.Min(values[1], values[3]), math.Max(values[0], values[2]), math.Max(values[1], values[3])}
	return rect, nil
}
