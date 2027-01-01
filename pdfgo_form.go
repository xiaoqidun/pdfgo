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
	"context"
	"fmt"
	"os"
	"strings"
)

// FormField 保存AcroForm终端表单字段的全限定名、类型、值及定位信息
// Name按字段树父子层级以点号拼接，Selected仅在数组值字段非空，Dictionary保存合并继承属性后的字典副本
type FormField struct {
	Reference    Reference
	Name         string
	Type         Name
	Flags        int64
	Value        string
	DefaultValue string
	Selected     []string
	Page         Reference
	Rect         Rectangle
	Dictionary   Dictionary
}

// Signature 保存PDF数字签名字典的核心元数据与原始签名字节
// ByteRange保存签名覆盖字节区间，Contents保留原始签名字节副本，Dictionary保存原始签名字典
type Signature struct {
	Reference   Reference
	FieldName   string
	Filter      Name
	SubFilter   Name
	Name        string
	SignTime    string
	Reason      string
	Location    string
	ContactInfo string
	ByteRange   []int64
	Contents    []byte
	Page        Reference
	Rect        Rectangle
	Dictionary  Dictionary
}

// formInherited 保存AcroForm字段树递归继承的属性
type formInherited struct {
	name  string
	ft    Name
	flags int64
	v     Object
	dv    Object
}

// WalkFormFields 遍历文档AcroForm字段树中的全部终端字段
// 入参: ctx 取消上下文, visit 字段访问回调
// 返回: error 字段树解析、取消或访问错误
func (r *Reader) WalkFormFields(ctx context.Context, visit func(FormField) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid form fields context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing form fields visitor")
	}
	fields, err := r.acroFormFields()
	if err != nil || len(fields) == 0 {
		return err
	}
	seen := make(map[Reference]bool)
	for _, item := range fields {
		if err := r.walkFormFieldNode(ctx, item, formInherited{}, seen, visit); err != nil {
			return err
		}
	}
	return nil
}

// WalkSignatures 遍历文档AcroForm中的全部已签署数字签名
// 入参: ctx 取消上下文, visit 签名访问回调
// 返回: error 签名字典解析、取消或访问错误
func (r *Reader) WalkSignatures(ctx context.Context, visit func(Signature) error) error {
	if r == nil || ctx == nil {
		return fmt.Errorf("invalid signatures context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.isClosed() {
		return os.ErrClosed
	}
	if visit == nil {
		return fmt.Errorf("missing signatures visitor")
	}
	return r.WalkFormFields(ctx, func(field FormField) error {
		if field.Type != "Sig" {
			return nil
		}
		sigVal, err := r.Resolve(field.Dictionary["V"])
		if err != nil || sigVal == nil {
			return err
		}
		sigDict, ok := sigVal.(Dictionary)
		if !ok {
			return nil
		}
		sig, err := r.readSignatureDict(ctx, field, sigDict)
		if err != nil {
			return err
		}
		return visit(sig)
	})
}

// acroFormFields 读取文档目录中AcroForm的顶层Fields数组
// 返回: Array 顶层字段数组，未声明时为空, error 目录或字段引用解析错误
func (r *Reader) acroFormFields() (Array, error) {
	catalog, err := r.catalogDictionary()
	if err != nil {
		return nil, err
	}
	acroObj, err := r.Resolve(catalog["AcroForm"])
	if err != nil || acroObj == nil {
		return nil, err
	}
	acroDict, ok := acroObj.(Dictionary)
	if !ok {
		return nil, nil
	}
	fieldsObj, err := r.Resolve(acroDict["Fields"])
	if err != nil || fieldsObj == nil {
		return nil, err
	}
	fields, ok := fieldsObj.(Array)
	if !ok {
		return nil, nil
	}
	return fields, nil
}

// walkFormFieldNode 递归遍历单个表单字段节点并派发终端字段
// 入参: ctx 取消上下文, obj 字段节点对象, parent 继承属性, seen 当前路径已访问引用集合, visit 终端字段访问回调
// 返回: error 字段解析、取消或访问错误
func (r *Reader) walkFormFieldNode(ctx context.Context, obj Object, parent formInherited, seen map[Reference]bool, visit func(FormField) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ref, resolved, err := r.resolveIndirect(obj)
	if err != nil || resolved == nil {
		return err
	}
	if ref != (Reference{}) {
		if seen[ref] {
			return nil
		}
		seen[ref] = true
		defer delete(seen, ref)
	}
	dict, ok := resolved.(Dictionary)
	if !ok {
		return nil
	}
	cur := parent
	if tObj, err := r.Resolve(dict["T"]); err != nil {
		return err
	} else if tStr, ok := tObj.(String); ok {
		part, decErr := DecodeTextString(tStr)
		if decErr != nil {
			part = string(tStr)
		}
		if cur.name == "" {
			cur.name = part
		} else if part != "" {
			cur.name += "." + part
		}
	}
	if ftObj, err := r.Resolve(dict["FT"]); err != nil {
		return err
	} else if ft, ok := ftObj.(Name); ok {
		cur.ft = ft
	}
	if ffObj, err := r.Resolve(dict["Ff"]); err != nil {
		return err
	} else if ff, ok := ffObj.(Integer); ok {
		cur.flags = int64(ff)
	}
	if dict["V"] != nil {
		cur.v = dict["V"]
	}
	if dict["DV"] != nil {
		cur.dv = dict["DV"]
	}
	var kids Array
	if kidsObj, err := r.Resolve(dict["Kids"]); err != nil {
		return err
	} else if arr, ok := kidsObj.(Array); ok {
		kids = arr
	}
	hasNamedChild := false
	var firstWidgetDict Dictionary
	for _, kid := range kids {
		_, kv, kerr := r.resolveIndirect(kid)
		if kerr != nil {
			return kerr
		}
		kd, ok := kv.(Dictionary)
		if !ok {
			continue
		}
		if kd["T"] != nil || kd["Kids"] != nil {
			hasNamedChild = true
		} else if firstWidgetDict == nil {
			firstWidgetDict = kd
		}
	}
	if hasNamedChild {
		for _, kid := range kids {
			if err := r.walkFormFieldNode(ctx, kid, cur, seen, visit); err != nil {
				return err
			}
		}
		return nil
	}
	merged := make(Dictionary, len(dict)+4)
	for k, v := range dict {
		merged[k] = v
	}
	if cur.ft != "" && merged["FT"] == nil {
		merged["FT"] = cur.ft
	}
	if merged["V"] == nil && cur.v != nil {
		merged["V"] = cur.v
	}
	if merged["DV"] == nil && cur.dv != nil {
		merged["DV"] = cur.dv
	}
	val, selected, err := r.readFormFieldValue(ctx, cur.ft, merged["V"])
	if err != nil {
		return err
	}
	defVal, _, err := r.readFormFieldValue(ctx, cur.ft, merged["DV"])
	if err != nil {
		return err
	}
	pageRef, rect := r.readFieldLocation(dict, firstWidgetDict)
	return visit(FormField{
		Reference:    ref,
		Name:         cur.name,
		Type:         cur.ft,
		Flags:        cur.flags,
		Value:        val,
		DefaultValue: defVal,
		Selected:     selected,
		Page:         pageRef,
		Rect:         rect,
		Dictionary:   merged,
	})
}

// readFormFieldValue 解码字段值对象为可读文本及多选列表
// 入参: ctx 取消上下文, ft 字段类型名称, obj 字段值对象
// 返回: string 解码文本值, []string 多选值列表, error 对象解析、流解码或取消错误
func (r *Reader) readFormFieldValue(ctx context.Context, ft Name, obj Object) (string, []string, error) {
	if obj == nil || ft == "Sig" {
		return "", nil, nil
	}
	val, err := r.Resolve(obj)
	if err != nil || val == nil {
		return "", nil, err
	}
	switch v := val.(type) {
	case String:
		s, decErr := DecodeTextString(v)
		if decErr != nil {
			s = string(v)
		}
		return s, nil, nil
	case Name:
		return string(v), nil, nil
	case Array:
		out := make([]string, 0, len(v))
		for _, elem := range v {
			ev, err := r.Resolve(elem)
			if err != nil {
				return "", nil, err
			}
			switch sv := ev.(type) {
			case String:
				s, decErr := DecodeTextString(sv)
				if decErr != nil {
					s = string(sv)
				}
				out = append(out, s)
			case Name:
				out = append(out, string(sv))
			}
		}
		return strings.Join(out, ", "), out, nil
	case *Stream:
		data, err := r.DecodeStreamContext(ctx, v)
		if err != nil {
			return "", nil, err
		}
		s, decErr := DecodeTextString(String(data))
		if decErr != nil {
			s = string(data)
		}
		return s, nil, nil
	default:
		return "", nil, nil
	}
}

// readFieldLocation 提取表单字段或其首个纯外观Widget的页引用与矩形框
// 入参: dict 字段字典, widget 首个纯外观子字典
// 返回: Reference 所在页引用, Rectangle 字段位置矩形
func (r *Reader) readFieldLocation(dict, widget Dictionary) (Reference, Rectangle) {
	src := dict
	if src["Rect"] == nil && widget != nil {
		src = widget
	}
	var pageRef Reference
	if p, ok := src["P"].(Reference); ok {
		pageRef = p
	} else if widget != nil {
		if p, ok := widget["P"].(Reference); ok {
			pageRef = p
		}
	}
	var rect Rectangle
	if src["Rect"] != nil {
		if parsed, err := r.rectangle(src["Rect"]); err == nil {
			rect = parsed
		}
	}
	return pageRef, rect
}

// readSignatureDict 解析PDF数字签名字典字段
// 入参: ctx 取消上下文, field 所属签名表单字段, dict 签名字典
// 返回: Signature 解析后的数字签名信息, error 签名字典解析或取消错误
func (r *Reader) readSignatureDict(ctx context.Context, field FormField, dict Dictionary) (Signature, error) {
	if err := ctx.Err(); err != nil {
		return Signature{}, err
	}
	sig := Signature{
		Reference:  field.Reference,
		FieldName:  field.Name,
		Page:       field.Page,
		Rect:       field.Rect,
		Dictionary: dict,
	}
	if v, err := r.Resolve(dict["Filter"]); err != nil {
		return sig, err
	} else if n, ok := v.(Name); ok {
		sig.Filter = n
	}
	if v, err := r.Resolve(dict["SubFilter"]); err != nil {
		return sig, err
	} else if n, ok := v.(Name); ok {
		sig.SubFilter = n
	}
	readText := func(key Name) (string, error) {
		v, err := r.Resolve(dict[key])
		if err != nil || v == nil {
			return "", err
		}
		s, ok := v.(String)
		if !ok {
			return "", nil
		}
		decoded, decErr := DecodeTextString(s)
		if decErr != nil {
			return string(s), nil
		}
		return decoded, nil
	}
	var err error
	if sig.Name, err = readText("Name"); err != nil {
		return sig, err
	}
	if sig.SignTime, err = readText("M"); err != nil {
		return sig, err
	}
	if sig.Reason, err = readText("Reason"); err != nil {
		return sig, err
	}
	if sig.Location, err = readText("Location"); err != nil {
		return sig, err
	}
	if sig.ContactInfo, err = readText("ContactInfo"); err != nil {
		return sig, err
	}
	if v, err := r.Resolve(dict["ByteRange"]); err != nil {
		return sig, err
	} else if arr, ok := v.(Array); ok {
		sig.ByteRange = make([]int64, 0, len(arr))
		for _, elem := range arr {
			ev, err := r.Resolve(elem)
			if err != nil {
				return sig, err
			}
			if n, ok := ev.(Integer); ok {
				sig.ByteRange = append(sig.ByteRange, int64(n))
			}
		}
	}
	if v, err := r.Resolve(dict["Contents"]); err != nil {
		return sig, err
	} else if s, ok := v.(String); ok && len(s) > 0 {
		sig.Contents = append([]byte(nil), []byte(s)...)
	}
	return sig, nil
}
