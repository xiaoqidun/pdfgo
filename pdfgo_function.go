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
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// affineValue 保存常数项及各输入分量的系数
type affineValue []float64

// affineStackItem 保存符号执行栈上的仿射表达式及整型标记
type affineStackItem struct {
	value   affineValue
	integer bool
}

// affineCalculator 符号执行计算器函数，保留多输入仿射关系
// 入参: data 函数内容, inputs 输入分量数, outputs 输出分量数
// 返回: []affineValue 输出表达式, error 格式或非仿射运算错误
func affineCalculator(data []byte, inputs, outputs int) ([]affineValue, error) {
	if inputs > calculatorStackSize {
		return nil, fmt.Errorf("calculator stack overflow")
	}
	p := objectParser{data: data}
	p.skipSpace()
	if p.pos == len(data) || data[p.pos] != '{' {
		return nil, fmt.Errorf("invalid calculator procedure")
	}
	p.pos++
	stack := make([]affineStackItem, inputs)
	for i := range stack {
		stack[i].value = make(affineValue, inputs+1)
		stack[i].value[i+1] = 1
	}
	for {
		p.skipSpace()
		if p.pos == len(data) {
			return nil, fmt.Errorf("unterminated calculator procedure")
		}
		if data[p.pos] == '}' {
			p.pos++
			break
		}
		token := p.token()
		if token != "" && strings.IndexFunc(token, func(c rune) bool { return c != '+' && c != '-' && c != '.' && (c < '0' || c > '9') }) < 0 {
			if value, err := strconv.ParseFloat(token, 64); err == nil {
				if len(stack) == calculatorStackSize {
					return nil, fmt.Errorf("calculator stack overflow")
				}
				v := make(affineValue, inputs+1)
				v[0] = value
				integer := !strings.Contains(token, ".") && value >= math.MinInt32 && value <= math.MaxInt32
				stack = append(stack, affineStackItem{value: v, integer: integer})
				continue
			}
		}
		n, required := len(stack), 2
		switch token {
		case "dup", "pop", "neg", "cvr", "index", "copy":
			required = 1
		}
		if n < required {
			return nil, fmt.Errorf("calculator stack underflow")
		}
		switch token {
		case "dup":
			if n == calculatorStackSize {
				return nil, fmt.Errorf("calculator stack overflow")
			}
			stack = append(stack, stack[n-1])
		case "pop":
			stack = stack[:n-1]
		case "exch":
			stack[n-1], stack[n-2] = stack[n-2], stack[n-1]
		case "cvr":
			stack[n-1].integer = false
		case "neg":
			v := slices.Clone(stack[n-1].value)
			for i := range v {
				v[i] = -v[i]
			}
			integer := stack[n-1].integer && v[0] >= math.MinInt32 && v[0] <= math.MaxInt32
			stack[n-1] = affineStackItem{value: v, integer: integer}
		case "index", "copy":
			top := stack[n-1]
			v := top.value
			if !top.integer || v[0] < 0 || v[0] > float64(n-1) || token == "index" && v[0] == float64(n-1) {
				return nil, fmt.Errorf("invalid calculator %s operand", token)
			}
			count := int(v[0])
			stack = stack[:n-1]
			if token == "index" {
				stack = append(stack, stack[len(stack)-1-count])
			} else {
				if count > calculatorStackSize-len(stack) {
					return nil, fmt.Errorf("calculator stack overflow")
				}
				stack = append(stack, stack[len(stack)-count:]...)
			}
		case "roll":
			countItem, shiftItem := stack[n-2], stack[n-1]
			count, shift := countItem.value, shiftItem.value
			if !countItem.integer || !shiftItem.integer || count[0] < 0 || count[0] > float64(n-2) {
				return nil, fmt.Errorf("invalid calculator roll operands")
			}
			stack = stack[:n-2]
			if count[0] != 0 {
				width := int(count[0])
				offset := int(math.Mod(shift[0], count[0]))
				values := slices.Clone(stack[len(stack)-width:])
				for i, v := range values {
					stack[len(stack)-width+(i+offset+width)%width] = v
				}
			}
		case "add", "sub", "mul", "div":
			aItem, bItem := stack[n-2], stack[n-1]
			a, b := aItem.value, bItem.value
			if token == "mul" && !a.constant() && !b.constant() || token == "div" && !b.constant() {
				return nil, &UnsupportedError{Feature: "nonlinear calculator function"}
			}
			if token == "div" && b[0] == 0 {
				return nil, fmt.Errorf("calculator division by zero")
			}
			v := make(affineValue, inputs+1)
			for i := range v {
				switch token {
				case "add":
					v[i] = a[i] + b[i]
				case "sub":
					v[i] = a[i] - b[i]
				case "mul":
					if b.constant() {
						v[i] = a[i] * b[0]
					} else {
						v[i] = b[i] * a[0]
					}
				case "div":
					v[i] = a[i] / b[0]
				}
				if math.IsNaN(v[i]) || math.IsInf(v[i], 0) {
					return nil, fmt.Errorf("nonfinite calculator result")
				}
			}
			integer := token != "div" && aItem.integer && bItem.integer && v[0] >= math.MinInt32 && v[0] <= math.MaxInt32
			stack[n-2] = affineStackItem{value: v, integer: integer}
			stack = stack[:n-1]
		default:
			return nil, &UnsupportedError{Feature: "calculator operator " + token}
		}
	}
	p.skipSpace()
	if p.pos != len(data) || len(stack) != outputs {
		return nil, fmt.Errorf("invalid calculator result")
	}
	result := make([]affineValue, len(stack))
	for i, item := range stack {
		result[i] = item.value
	}
	return result, nil
}

// constant 判断表达式是否与输入无关
// 返回: bool 是否常量
func (v affineValue) constant() bool {
	for _, c := range v[1:] {
		if c != 0 {
			return false
		}
	}
	return true
}

// calculatorStackSize 采用PDF要求至少支持的百项操作数栈容量
const calculatorStackSize = 100

// maxCalculatorInstructions 限制单个计算器函数允许编译的最大指令条数
const maxCalculatorInstructions = 65536

// maxCalculatorSteps 限制单次计算器函数求值允许执行的最大步数
const maxCalculatorSteps = 65536

// 计算器操作数类型
const (
	_ uint8 = iota
	calculatorIntegerKind
	calculatorBooleanKind
)

// calculatorValue 保存实数、整数或布尔操作数，避免逐像素装箱分配
type calculatorValue struct {
	number float64
	kind   uint8
}

// calculatorInstruction 保存计算器操作及已编译的条件分支
type calculatorInstruction struct {
	op       string
	value    calculatorValue
	branches [][]calculatorInstruction
}

// calculatorFunction 保存编译代码和单次兼容诊断，不改变严格求值器的类型规则
type calculatorFunction struct {
	program []calculatorInstruction
	warning func(Diagnostic)
	once    sync.Once
}

// newCalculatorFunction 编译函数并绑定本次阅读器的兼容策略
// 入参: data 函数字节, warning 兼容诊断，空值保持严格校验
// 返回: *calculatorFunction 函数, error 语法或指令上限错误
func newCalculatorFunction(data []byte, warning func(Diagnostic)) (*calculatorFunction, error) {
	program, err := compileCalculator(data)
	if err != nil {
		return nil, err
	}
	return &calculatorFunction{program: program, warning: warning}, nil
}

// compileCalculator 按PDF语法编译计算器函数，不将条件代码块作为可操作对象
// 入参: data 函数字节
// 返回: []calculatorInstruction 指令序列, error 语法或指令上限错误
func compileCalculator(data []byte) ([]calculatorInstruction, error) {
	p := objectParser{data: data}
	p.skipSpace()
	if p.pos == len(data) || data[p.pos] != '{' {
		return nil, fmt.Errorf("invalid calculator procedure")
	}
	p.pos++
	frames := [][]calculatorInstruction{nil}
	instructions := 0
	for len(frames) != 0 {
		p.skipSpace()
		if p.pos == len(data) {
			return nil, fmt.Errorf("unterminated calculator procedure")
		}
		index := len(frames) - 1
		switch data[p.pos] {
		case '{':
			instructions++
			if instructions > maxCalculatorInstructions {
				return nil, fmt.Errorf("%w: calculator instruction limit exceeded", ErrStreamLimitExceeded)
			}
			p.pos++
			frames = append(frames, nil)
			continue
		case '}':
			p.pos++
			body := frames[index]
			for _, instruction := range body {
				if instruction.op == "{}" {
					return nil, fmt.Errorf("calculator procedure requires conditional operator")
				}
			}
			frames = frames[:index]
			if index == 0 {
				p.skipSpace()
				if p.pos != len(data) {
					return nil, fmt.Errorf("data after calculator procedure")
				}
				return body, nil
			}
			frames[index-1] = append(frames[index-1], calculatorInstruction{op: "{}", branches: [][]calculatorInstruction{body}})
			continue
		}
		instructions++
		if instructions > maxCalculatorInstructions {
			return nil, fmt.Errorf("%w: calculator instruction limit exceeded", ErrStreamLimitExceeded)
		}
		token := p.token()
		instruction := calculatorInstruction{op: token}
		switch token {
		case "if", "ifelse":
			count := 1
			if token == "ifelse" {
				count = 2
			}
			body := frames[index]
			if len(body) < count {
				return nil, fmt.Errorf("missing calculator conditional procedure")
			}
			for _, branch := range body[len(body)-count:] {
				if branch.op != "{}" {
					return nil, fmt.Errorf("invalid calculator conditional procedure")
				}
				instruction.branches = append(instruction.branches, branch.branches[0])
			}
			frames[index] = body[:len(body)-count]
		case "true", "false":
			instruction.op, instruction.value = "", calculatorBoolean(token == "true")
		case "abs", "add", "atan", "ceiling", "cos", "cvi", "cvr", "div", "exp", "floor", "idiv", "ln", "log", "mod", "mul", "neg", "round", "sin", "sqrt", "sub", "truncate", "and", "bitshift", "eq", "ge", "gt", "le", "lt", "ne", "not", "or", "xor", "copy", "dup", "exch", "index", "pop", "roll":
		default:
			if token == "" {
				return nil, fmt.Errorf("invalid calculator token")
			}
			value, err := strconv.ParseFloat(token, 64)
			if err != nil || strings.IndexFunc(token, func(c rune) bool { return c != '+' && c != '-' && c != '.' && (c < '0' || c > '9') }) >= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, &UnsupportedError{Feature: "calculator operator " + token}
			}
			instruction.op, instruction.value = "", calculatorValue{number: value}
			if !strings.Contains(token, ".") && value >= math.MinInt32 && value <= math.MaxInt32 {
				instruction.value = calculatorInteger(int64(value))
			}
		}
		frames[index] = append(frames[index], instruction)
	}
	return nil, fmt.Errorf("invalid calculator procedure")
}

// evaluateCalculator 执行已编译函数，保持整数、实数及布尔类型
// 入参: program 指令序列, input 输入值, output 输出缓冲区
// 返回: error 类型、算术、栈或步数上限错误
func evaluateCalculator(program []calculatorInstruction, input, output []float64) error {
	return evaluateCalculatorRecovery(program, input, output, false, nil)
}

// evaluateCalculatorRecovery 执行计算器，兼容时仅接纳范围内整数值及多余的底层栈项
// 入参: program 指令, input 输入, output 输出, compatible 是否兼容, recovered 恢复诊断
// 返回: error 类型、算术、栈或步数上限错误
func evaluateCalculatorRecovery(program []calculatorInstruction, input, output []float64, compatible bool, recovered func()) error {
	if len(input) > calculatorStackSize {
		return fmt.Errorf("calculator stack overflow")
	}
	var initial [calculatorStackSize]calculatorValue
	stack := initial[:0]
	for _, value := range input {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("invalid calculator input")
		}
		stack = append(stack, calculatorValue{number: value})
	}
	var execution [16][]calculatorInstruction
	pending := execution[:1]
	pending[0] = program
	steps := 0
	for len(pending) != 0 {
		last := len(pending) - 1
		if len(pending[last]) == 0 {
			pending = pending[:last]
			continue
		}
		steps++
		if steps > maxCalculatorSteps {
			return fmt.Errorf("%w: calculator step limit exceeded", ErrStreamLimitExceeded)
		}
		instruction := pending[last][0]
		pending[last] = pending[last][1:]
		if instruction.op == "" {
			if len(stack) == calculatorStackSize {
				return fmt.Errorf("calculator stack overflow")
			}
			stack = append(stack, instruction.value)
			continue
		}
		op := instruction.op
		n, required := len(stack), 2
		switch op {
		case "abs", "ceiling", "cos", "cvi", "cvr", "floor", "ln", "log", "neg", "round", "sin", "sqrt", "truncate", "not", "copy", "dup", "index", "pop", "if", "ifelse":
			required = 1
		}
		if n < required {
			return fmt.Errorf("calculator stack underflow: %s", op)
		}
		switch op {
		case "if", "ifelse":
			flag, ok := stack[n-1].number != 0, stack[n-1].kind == calculatorBooleanKind
			if !ok {
				return fmt.Errorf("invalid calculator condition")
			}
			stack = stack[:n-1]
			if flag {
				pending = append(pending, instruction.branches[0])
			} else if op == "ifelse" {
				pending = append(pending, instruction.branches[1])
			}
		case "dup":
			if n == calculatorStackSize {
				return fmt.Errorf("calculator stack overflow")
			}
			stack = append(stack, stack[n-1])
		case "pop":
			stack = stack[:n-1]
		case "exch":
			stack[n-1], stack[n-2] = stack[n-2], stack[n-1]
		case "copy", "index":
			count, ok := int64(stack[n-1].number), stack[n-1].kind == calculatorIntegerKind
			if !ok || count < 0 || count > int64(n-1) || op == "index" && count == int64(n-1) {
				return fmt.Errorf("invalid calculator %s operand", op)
			}
			stack = stack[:n-1]
			if op == "copy" && int(count) > calculatorStackSize-len(stack) {
				return fmt.Errorf("calculator stack overflow")
			}
			if op == "copy" {
				stack = append(stack, stack[len(stack)-int(count):]...)
			} else {
				stack = append(stack, stack[len(stack)-1-int(count)])
			}
		case "roll":
			count, ok := int64(stack[n-2].number), stack[n-2].kind == calculatorIntegerKind
			shift, shiftOK := int64(stack[n-1].number), stack[n-1].kind == calculatorIntegerKind
			if !ok || !shiftOK || count < 0 || count > int64(n-2) {
				return fmt.Errorf("invalid calculator roll operands")
			}
			stack = stack[:n-2]
			if count != 0 {
				values := stack[len(stack)-int(count):]
				offset := int((shift%count + count) % count)
				slices.Reverse(values)
				slices.Reverse(values[:offset])
				slices.Reverse(values[offset:])
			}
		default:
			operands := stack[n-required:]
			if compatible && (op == "mod" || op == "idiv") {
				valid, changed := true, false
				for _, value := range operands {
					valid = valid && value.kind != calculatorBooleanKind && value.number >= math.MinInt32 && value.number <= math.MaxInt32 && value.number == math.Trunc(value.number)
					changed = changed || value.kind != calculatorIntegerKind
				}
				if valid && changed {
					for i := range operands {
						operands[i] = calculatorInteger(int64(operands[i].number))
					}
					recovered()
				}
			}
			value, err := calculatorOperation(op, operands)
			if err != nil {
				return err
			}
			stack = append(stack[:n-required], value)
		}
	}
	if len(stack) < len(output) || !compatible && len(stack) != len(output) {
		return fmt.Errorf("invalid calculator result count")
	}
	if len(stack) > len(output) {
		stack = stack[len(stack)-len(output):]
		recovered()
	}
	for i, value := range stack {
		n, ok := calculatorNumber(value)
		if !ok {
			return fmt.Errorf("invalid calculator result type")
		}
		output[i] = n
	}
	return nil
}

// calculatorNumber 取得整数或实数，不将布尔量隐式转换为数字
// 入参: value 栈值
// 返回: float64 数值, bool 是否数字
func calculatorNumber(value calculatorValue) (float64, bool) {
	return value.number, value.kind != calculatorBooleanKind
}

// calculatorInteger 构造整数操作数
// 入参: value 整数值
// 返回: calculatorValue 整数操作数
func calculatorInteger(value int64) calculatorValue {
	return calculatorValue{number: float64(value), kind: calculatorIntegerKind}
}

// calculatorBoolean 构造布尔操作数
// 入参: value 布尔值
// 返回: calculatorValue 布尔操作数
func calculatorBoolean(value bool) calculatorValue {
	if value {
		return calculatorValue{number: 1, kind: calculatorBooleanKind}
	}
	return calculatorValue{kind: calculatorBooleanKind}
}

// calculatorOperation 执行单个算术、比较或位运算，拒绝未定义结果
// 入参: op 操作名, values 操作数
// 返回: calculatorValue 结果, error 类型或算术错误
func calculatorOperation(op string, values []calculatorValue) (calculatorValue, error) {
	a, aNumber := calculatorNumber(values[0])
	b, bNumber := 0.0, false
	if len(values) == 2 {
		b, bNumber = calculatorNumber(values[1])
	}
	ai, aInteger := int64(values[0].number), values[0].kind == calculatorIntegerKind
	var bi int64
	var bInteger bool
	if len(values) == 2 {
		bi, bInteger = int64(values[1].number), values[1].kind == calculatorIntegerKind
	}
	if op == "eq" || op == "ne" {
		equal := values[0] == values[1]
		if aNumber && bNumber {
			equal = a == b
		}
		return calculatorBoolean(equal != (op == "ne")), nil
	}
	switch op {
	case "and", "or", "xor", "not":
		if ab := values[0].number != 0; values[0].kind == calculatorBooleanKind {
			if op == "not" {
				return calculatorBoolean(!ab), nil
			}
			bb, ok := values[1].number != 0, values[1].kind == calculatorBooleanKind
			if !ok {
				return calculatorValue{}, fmt.Errorf("invalid calculator boolean operand")
			}
			switch op {
			case "and":
				return calculatorBoolean(ab && bb), nil
			case "or":
				return calculatorBoolean(ab || bb), nil
			default:
				return calculatorBoolean(ab != bb), nil
			}
		}
		if !aInteger || op != "not" && !bInteger {
			return calculatorValue{}, fmt.Errorf("invalid calculator bitwise operand")
		}
		switch op {
		case "and":
			return calculatorInteger(int64(int32(ai) & int32(bi))), nil
		case "or":
			return calculatorInteger(int64(int32(ai) | int32(bi))), nil
		case "xor":
			return calculatorInteger(int64(int32(ai) ^ int32(bi))), nil
		default:
			return calculatorInteger(int64(^int32(ai))), nil
		}
	case "bitshift":
		if !aInteger || !bInteger {
			return calculatorValue{}, fmt.Errorf("invalid calculator shift operand")
		}
		if bi >= 32 || bi <= -32 {
			return calculatorInteger(0), nil
		}
		if bi < 0 {
			return calculatorInteger(int64(int32(uint32(ai) >> uint(-bi)))), nil
		}
		return calculatorInteger(int64(int32(uint32(ai) << uint(bi)))), nil
	}
	if !aNumber || len(values) == 2 && !bNumber {
		return calculatorValue{}, fmt.Errorf("invalid calculator numeric operand: %s", op)
	}
	result, integer := a, aInteger
	switch op {
	case "add":
		result, integer = a+b, aInteger && bInteger
	case "sub":
		result, integer = a-b, aInteger && bInteger
	case "mul":
		result, integer = a*b, aInteger && bInteger
	case "div", "idiv", "mod":
		if b == 0 {
			return calculatorValue{}, fmt.Errorf("calculator division by zero")
		}
		switch op {
		case "div":
			result, integer = a/b, false
		case "idiv":
			if !aInteger || !bInteger {
				return calculatorValue{}, fmt.Errorf("invalid calculator integer division operand")
			}
			result, integer = math.Trunc(a/b), true
			if result < math.MinInt32 || result > math.MaxInt32 {
				return calculatorValue{}, fmt.Errorf("calculator integer overflow")
			}
		case "mod":
			if !aInteger || !bInteger {
				return calculatorValue{}, fmt.Errorf("invalid calculator modulo operand")
			}
			result, integer = float64(ai%bi), true
		}
	case "abs":
		result = math.Abs(a)
	case "neg":
		result = -a
	case "ceiling":
		result = math.Ceil(a)
	case "floor":
		result = math.Floor(a)
	case "round":
		if math.Trunc(a) == a {
			result = a
		} else {
			f := math.Floor(a)
			if a-f >= 0.5 {
				result = f + 1
			} else {
				result = f
			}
		}
	case "truncate":
		result = math.Trunc(a)
	case "cvi":
		result, integer = math.Trunc(a), true
		if result < math.MinInt32 || result > math.MaxInt32 {
			return calculatorValue{}, fmt.Errorf("calculator integer overflow")
		}
	case "cvr":
		integer = false
	case "sin":
		result, integer = math.Sin(math.Mod(a, 360)*math.Pi/180), false
	case "cos":
		result, integer = math.Cos(math.Mod(a, 360)*math.Pi/180), false
	case "atan":
		if a == 0 && b == 0 {
			return calculatorValue{}, fmt.Errorf("undefined calculator angle")
		}
		result, integer = math.Atan2(a, b)*180/math.Pi, false
		if result < 0 {
			result += 360
			if result >= 360 {
				result = 0
			}
		}
	case "exp":
		result, integer = math.Pow(a, b), false
	case "sqrt":
		result, integer = math.Sqrt(a), false
	case "ln":
		result, integer = math.Log(a), false
	case "log":
		result, integer = math.Log10(a), false
	case "ge":
		return calculatorBoolean(a >= b), nil
	case "gt":
		return calculatorBoolean(a > b), nil
	case "le":
		return calculatorBoolean(a <= b), nil
	case "lt":
		return calculatorBoolean(a < b), nil
	default:
		return calculatorValue{}, &UnsupportedError{Feature: "calculator operator " + op}
	}
	if math.IsNaN(result) || math.IsInf(result, 0) {
		return calculatorValue{}, fmt.Errorf("undefined calculator result: %s", op)
	}
	if integer && result >= math.MinInt32 && result <= math.MaxInt32 {
		return calculatorInteger(int64(result)), nil
	}
	return calculatorValue{number: result}, nil
}

// evaluate 求值计算器，仅对确定的整数值和栈顶输出进行有界兼容
// 入参: input 输入值, output 输出缓冲区
// 返回: error 类型、算术或栈错误
func (f *calculatorFunction) evaluate(input, output []float64) error {
	return evaluateCalculatorRecovery(f.program, input, output, f.warning != nil, func() {
		f.once.Do(func() {
			f.warning(Diagnostic{Message: "calculator integral real operands or excess stack values recovered using declared outputs"})
		})
	})
}

// functionPosition 归一化函数区间位置，单点区间固定到编码起点
// 入参: value 已限制的输入值, lower 区间起点, upper 区间终点
// 返回: float64 区间位置
func functionPosition(value, lower, upper float64) float64 {
	if lower == upper || value == lower {
		return 0
	}
	if value == upper {
		return 1
	}
	if math.IsInf(upper-lower, 0) {
		return (value/2 - lower/2) / (upper/2 - lower/2)
	}
	return (value - lower) / (upper - lower)
}

// functionValue 映射区间位置，保留端点并避免差值溢出和次正规数中间舍入
// 入参: position 区间位置, lower 区间起点, upper 区间终点
// 返回: float64 映射值
func functionValue(position, lower, upper float64) float64 {
	if position == 0 || lower == upper {
		return lower
	}
	if position == 1 {
		return upper
	}
	span := upper - lower
	if math.IsInf(span, 0) {
		return (1-position)*lower + position*upper
	}
	if math.Abs(span) < 0x1p-1022 {
		return math.FMA(position, span, lower)
	}
	return lower + position*span
}

// maxSampledEvalPoints 限制单次多维采样插值展开的最大角点或控制点数，防止高维组合爆炸
const maxSampledEvalPoints = 4096

// sampledFunction 保存多输入采样函数及高位优先的数据表
type sampledFunction struct {
	domain, encode, decode, bounds []float64
	sizes, strides, activeDims     []int
	table                          tintFunction
	order                          int
	bytes                          int64
}

// sampledMemoryBytes 估算采样函数及其数据表占用的近似字节数
// 入参: f 采样函数
// 返回: int64 估算字节数
func sampledMemoryBytes(f *sampledFunction) int64 {
	if f == nil {
		return 0
	}
	if f.bytes > 0 {
		return f.bytes
	}
	return 256 + int64(len(f.table.samples))
}

// sampledSplineSpan 计算Catmull-Rom样条权重，边界使用线性外推的虚拟样本
// 入参: position 采样位置, size 样本数量
// 返回: [4]int 样本索引, [4]float64 插值权重
func sampledSplineSpan(position float64, size int) ([4]int, [4]float64) {
	if size <= 1 {
		return [4]int{0}, [4]float64{1}
	}
	position = math.Max(0, math.Min(float64(size-1), position))
	lower := int(position)
	t := position - float64(lower)
	if size < 4 {
		return [4]int{lower, min(lower+1, size-1)}, [4]float64{1 - t, t}
	}
	t2, t3 := t*t, t*t*t
	indices := [4]int{lower - 1, lower, lower + 1, lower + 2}
	weights := [4]float64{-.5*t + t2 - .5*t3, 1 - 2.5*t2 + 1.5*t3, .5*t + 2*t2 - 1.5*t3, -.5*t2 + .5*t3}
	if lower == 0 {
		indices[0] = 0
		weights[1] += 2 * weights[0]
		weights[2] -= weights[0]
		weights[0] = 0
	}
	if lower >= size-2 {
		indices[2], indices[3] = min(indices[2], size-1), size-1
		weights[2] += 2 * weights[3]
		weights[1] -= weights[3]
		weights[3] = 0
	}
	return indices, weights
}

// readSampledFunctionContext 在本次取消上下文内解码和验证采样函数
// 入参: ctx 取消上下文, stream 函数数据流, inputs 输入数量, outputs 输出数量
// 返回: *sampledFunction 函数, error 格式、解码、超限或取消错误
func (r *Reader) readSampledFunctionContext(ctx context.Context, stream *Stream, inputs, outputs int) (*sampledFunction, error) {
	if ctx == nil || stream == nil || inputs <= 0 || outputs <= 0 {
		return nil, fmt.Errorf("invalid sampled function evaluation")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state, _ := ctx.Value(gradientParseStateKey{}).(*gradientParseState)
	key := streamFunctionKey{stream: stream, inputs: inputs, outputs: outputs}
	if state != nil {
		if cached := state.sampled[key]; cached != nil {
			return cached, nil
		}
	}
	dict := stream.Dictionary
	f := &sampledFunction{}
	var err error
	f.domain, err = r.numberArray(dict["Domain"], 2*inputs)
	if err != nil {
		return nil, err
	}
	f.bounds, err = r.numberArray(dict["Range"], 2*outputs)
	if err != nil {
		return nil, err
	}
	if !finiteFloats(f.domain) || !finiteFloats(f.bounds) {
		return nil, fmt.Errorf("invalid sampled function bounds")
	}
	for _, ranges := range [][]float64{f.domain, f.bounds} {
		for i := 0; i < len(ranges); i += 2 {
			if ranges[i] > ranges[i+1] {
				return nil, fmt.Errorf("invalid sampled function bounds")
			}
		}
	}
	sizes, err := r.numberArray(dict["Size"], inputs)
	if err != nil {
		return nil, err
	}
	if !finiteFloats(sizes) {
		return nil, fmt.Errorf("invalid or truncated sampled function size")
	}
	bits, err := r.number(dict["BitsPerSample"])
	if err != nil || bits != 1 && bits != 2 && bits != 4 && bits != 8 && bits != 12 && bits != 16 && bits != 24 && bits != 32 {
		return nil, fmt.Errorf("invalid sampled function depth")
	}
	order, err := r.Resolve(dict["Order"])
	if err != nil {
		return nil, err
	}
	if order != nil && order != Integer(1) && order != Integer(3) {
		return nil, fmt.Errorf("invalid sampled function order")
	}
	if order == Integer(3) {
		f.order = 3
	}
	if state != nil {
		if err := checkSampledSizesBudget(sizes, outputs, int(bits), state); err != nil {
			return nil, err
		}
	}
	data, err := r.DecodeStreamContext(ctx, stream)
	if err != nil {
		return nil, err
	}
	if state != nil {
		if err := state.reserveBytes(int64(len(data))); err != nil {
			return nil, err
		}
	}
	f.table = tintFunction{samples: data, bits: int(bits), channels: outputs}
	f.sizes, f.strides = make([]int, inputs), make([]int, inputs)
	f.encode = make([]float64, 2*inputs)
	count := outputs
	evalPoints := 1
	for i, size := range sizes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if size < 1 || math.Trunc(size) != size || size >= float64(int(^uint(0)>>1))/float64(count) || size > float64(len(data))*8/(float64(count)*bits) {
			return nil, fmt.Errorf("invalid or truncated sampled function size")
		}
		f.sizes[i], f.strides[i] = int(size), count
		count *= int(size)
		f.encode[2*i+1] = size - 1
		if int(size) > 1 {
			branch := 2
			if f.order == 3 && int(size) >= 4 {
				branch = 4
			}
			if evalPoints > maxSampledEvalPoints/branch {
				return nil, fmt.Errorf("sampled function interpolation complexity exceeds limit")
			}
			evalPoints *= branch
			f.activeDims = append(f.activeDims, i)
		}
	}
	value, err := r.Resolve(dict["Encode"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		f.encode, err = r.numberArray(value, 2*inputs)
		if err != nil {
			return nil, err
		}
		if !finiteFloats(f.encode) {
			return nil, fmt.Errorf("invalid sampled function encode")
		}
	}
	f.decode = f.bounds
	customDecode := false
	value, err = r.Resolve(dict["Decode"])
	if err != nil {
		return nil, err
	}
	if value != nil {
		f.decode, err = r.numberArray(value, 2*outputs)
		if err != nil {
			return nil, err
		}
		if !finiteFloats(f.decode) {
			return nil, fmt.Errorf("invalid sampled function decode")
		}
		customDecode = true
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.bytes = 256 + int64(len(data)) + int64(len(f.domain)+len(f.encode)+len(f.bounds)+len(f.sizes)+len(f.strides)+len(f.activeDims))*8
	if customDecode {
		f.bytes += int64(len(f.decode)) * 8
	}
	if state != nil {
		if state.sampled == nil {
			state.sampled = make(map[streamFunctionKey]*sampledFunction)
		}
		state.sampled[key] = f
	}
	return f, nil
}

// evaluate 按第一维最快变化的采样顺序进行插值
// 入参: inputs 输入分量, outputs 输出缓冲区
func (f *sampledFunction) evaluate(inputs, outputs []float64) {
	if f.order == 3 {
		f.evaluateCubic(inputs, outputs)
		return
	}
	for _, v := range inputs {
		if math.IsNaN(v) {
			for c := range outputs {
				outputs[c] = math.NaN()
			}
			return
		}
	}
	active := f.activeDims
	var lowerBuffer, upperBuffer [12]int
	var weightBuffer [12]float64
	lower, upper, weights := lowerBuffer[:len(active)], upperBuffer[:len(active)], weightBuffer[:len(active)]
	for k, i := range active {
		value := math.Max(f.domain[2*i], math.Min(f.domain[2*i+1], inputs[i]))
		value = functionValue(functionPosition(value, f.domain[2*i], f.domain[2*i+1]), f.encode[2*i], f.encode[2*i+1])
		value = math.Max(0, math.Min(float64(f.sizes[i]-1), value))
		if math.IsNaN(value) {
			for c := range outputs {
				outputs[c] = math.NaN()
			}
			return
		}
		lower[k] = int(value)
		upper[k] = min(lower[k]+1, f.sizes[i]-1)
		weights[k] = value - float64(lower[k])
	}
	clear(outputs)
	steps := 0
	var accumulate func(int, int, float64)
	accumulate = func(dimension, index int, weight float64) {
		if steps >= maxSampledEvalPoints {
			return
		}
		if dimension == len(active) {
			steps++
			for c := range outputs {
				outputs[c] += weight * f.table.sample(index+c)
			}
			return
		}
		stride := f.strides[active[dimension]]
		if lower[dimension] == upper[dimension] {
			accumulate(dimension+1, index+lower[dimension]*stride, weight)
			return
		}
		if weights[dimension] != 1 {
			accumulate(dimension+1, index+lower[dimension]*stride, weight*(1-weights[dimension]))
		}
		if weights[dimension] != 0 {
			accumulate(dimension+1, index+upper[dimension]*stride, weight*weights[dimension])
		}
	}
	accumulate(0, 0, 1)
	maxSample := float64(uint64(1)<<uint(f.table.bits) - 1)
	for c, value := range outputs {
		value = functionValue(value/maxSample, f.decode[2*c], f.decode[2*c+1])
		outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
	}
}

// evaluateCubic 使用张量积三次样条，少于四个样本的维度使用线性插值
// 入参: inputs 输入分量, outputs 输出缓冲区
func (f *sampledFunction) evaluateCubic(inputs, outputs []float64) {
	for _, v := range inputs {
		if math.IsNaN(v) {
			for c := range outputs {
				outputs[c] = math.NaN()
			}
			return
		}
	}
	active := f.activeDims
	var indexBuffer [12][4]int
	var weightBuffer [12][4]float64
	indices, weights := indexBuffer[:len(active)], weightBuffer[:len(active)]
	for k, i := range active {
		value := math.Max(f.domain[2*i], math.Min(f.domain[2*i+1], inputs[i]))
		value = functionValue(functionPosition(value, f.domain[2*i], f.domain[2*i+1]), f.encode[2*i], f.encode[2*i+1])
		if math.IsNaN(value) {
			for c := range outputs {
				outputs[c] = math.NaN()
			}
			return
		}
		indices[k], weights[k] = sampledSplineSpan(value, f.sizes[i])
	}
	clear(outputs)
	steps := 0
	var accumulate func(int, int, float64)
	accumulate = func(dimension, index int, weight float64) {
		if steps >= maxSampledEvalPoints {
			return
		}
		if dimension == len(active) {
			steps++
			for c := range outputs {
				outputs[c] += weight * f.table.sample(index+c)
			}
			return
		}
		stride := f.strides[active[dimension]]
		for i, factor := range weights[dimension] {
			if factor != 0 {
				accumulate(dimension+1, index+indices[dimension][i]*stride, weight*factor)
			}
		}
	}
	accumulate(0, 0, 1)
	maxSample := float64(uint64(1)<<uint(f.table.bits) - 1)
	for c, value := range outputs {
		value = functionValue(value/maxSample, f.decode[2*c], f.decode[2*c+1])
		outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
	}
}
