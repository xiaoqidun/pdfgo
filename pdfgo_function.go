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
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
)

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

// 计算器字节码操作码
const (
	calcOpPush uint8 = iota
	calcOpIf
	calcOpIfElse
	calcOpJmp
	calcOpAbs
	calcOpAdd
	calcOpAtan
	calcOpCeiling
	calcOpCos
	calcOpCvi
	calcOpCvr
	calcOpDiv
	calcOpExp
	calcOpFloor
	calcOpIdiv
	calcOpLn
	calcOpLog
	calcOpMod
	calcOpMul
	calcOpNeg
	calcOpRound
	calcOpSin
	calcOpSqrt
	calcOpSub
	calcOpTruncate
	calcOpAnd
	calcOpBitshift
	calcOpEq
	calcOpGe
	calcOpGt
	calcOpLe
	calcOpLt
	calcOpNe
	calcOpNot
	calcOpOr
	calcOpXor
	calcOpCopy
	calcOpDup
	calcOpExch
	calcOpIndex
	calcOpPop
	calcOpRoll
)

// maxSampledEvalPoints 限制单次多维采样插值展开的最大角点或控制点数，防止高维组合爆炸
const maxSampledEvalPoints = 4096

// calcOpNames 映射计算器字节码操作码到错误诊断使用的PostScript名称
var calcOpNames = [...]string{
	calcOpIf:       "if",
	calcOpIfElse:   "ifelse",
	calcOpAbs:      "abs",
	calcOpAdd:      "add",
	calcOpAtan:     "atan",
	calcOpCeiling:  "ceiling",
	calcOpCos:      "cos",
	calcOpCvi:      "cvi",
	calcOpCvr:      "cvr",
	calcOpDiv:      "div",
	calcOpExp:      "exp",
	calcOpFloor:    "floor",
	calcOpIdiv:     "idiv",
	calcOpLn:       "ln",
	calcOpLog:      "log",
	calcOpMod:      "mod",
	calcOpMul:      "mul",
	calcOpNeg:      "neg",
	calcOpRound:    "round",
	calcOpSin:      "sin",
	calcOpSqrt:     "sqrt",
	calcOpSub:      "sub",
	calcOpTruncate: "truncate",
	calcOpAnd:      "and",
	calcOpBitshift: "bitshift",
	calcOpEq:       "eq",
	calcOpGe:       "ge",
	calcOpGt:       "gt",
	calcOpLe:       "le",
	calcOpLt:       "lt",
	calcOpNe:       "ne",
	calcOpNot:      "not",
	calcOpOr:       "or",
	calcOpXor:      "xor",
	calcOpCopy:     "copy",
	calcOpDup:      "dup",
	calcOpExch:     "exch",
	calcOpIndex:    "index",
	calcOpPop:      "pop",
	calcOpRoll:     "roll",
}

// affineValue 保存常数项及各输入分量的系数
type affineValue []float64

// affineStackItem 保存符号执行栈上的仿射表达式及整型标记
type affineStackItem struct {
	value   affineValue
	integer bool
}

// calculatorValue 保存实数、整数或布尔操作数，避免逐像素装箱分配
type calculatorValue struct {
	number float64
	kind   uint8
}

// calculatorInstruction 保存扁平化计算器字节码指令，无指针布局减少GC扫描
type calculatorInstruction struct {
	value  calculatorValue
	target int32
	op     uint8
}

// calcCompileItem 保存编译期指令、待消费代码块或已展开的条件序列
type calcCompileItem struct {
	ins  calculatorInstruction
	seq  []calculatorInstruction
	kind uint8
}

// sampledIterFrame 保存通用多维采样插值的显式遍历栈帧
type sampledIterFrame struct {
	dim    int
	index  int
	weight float64
}

// calculatorFunction 保存编译代码和单次兼容诊断，不改变严格求值器的类型规则
type calculatorFunction struct {
	program []calculatorInstruction
	warning func(Diagnostic)
	once    sync.Once
}

// sampledFunction 保存多输入采样函数及高位优先的数据表
type sampledFunction struct {
	domain, encode, decode, bounds []float64
	sizes, strides, activeDims     []int
	table                          tintFunction
	order                          int
	bytes                          int64
}

// calcOpName 返回计算器字节码操作码对应的名称
// 入参: op 字节码操作码
// 返回: string 操作名
func calcOpName(op uint8) string {
	if int(op) < len(calcOpNames) {
		return calcOpNames[op]
	}
	return ""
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

// compileCalculator 按PDF语法将计算器函数编译为扁平字节码指令序列
// 入参: data 函数字节
// 返回: []calculatorInstruction 指令序列, error 语法或指令上限错误
func compileCalculator(data []byte) ([]calculatorInstruction, error) {
	p := objectParser{data: data}
	p.skipSpace()
	if p.pos == len(data) || data[p.pos] != '{' {
		return nil, fmt.Errorf("invalid calculator procedure")
	}
	p.pos++
	frames := [][]calcCompileItem{nil}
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
			entries := frames[index]
			total := 0
			for i := range entries {
				if entries[i].kind == 1 {
					return nil, fmt.Errorf("calculator procedure requires conditional operator")
				}
				if entries[i].kind == 2 {
					total += len(entries[i].seq)
				} else {
					total++
				}
			}
			body := make([]calculatorInstruction, 0, total)
			for i := range entries {
				if entries[i].kind == 2 {
					body = append(body, entries[i].seq...)
				} else {
					body = append(body, entries[i].ins)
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
			frames[index-1] = append(frames[index-1], calcCompileItem{seq: body, kind: 1})
			continue
		}
		instructions++
		if instructions > maxCalculatorInstructions {
			return nil, fmt.Errorf("%w: calculator instruction limit exceeded", ErrStreamLimitExceeded)
		}
		token := p.token()
		switch token {
		case "if":
			entries := frames[index]
			if len(entries) < 1 {
				return nil, fmt.Errorf("missing calculator conditional procedure")
			}
			if entries[len(entries)-1].kind != 1 {
				return nil, fmt.Errorf("invalid calculator conditional procedure")
			}
			trueBlk := entries[len(entries)-1].seq
			seq := make([]calculatorInstruction, 0, 1+len(trueBlk))
			seq = append(seq, calculatorInstruction{op: calcOpIf, target: int32(len(trueBlk))})
			seq = append(seq, trueBlk...)
			frames[index] = append(entries[:len(entries)-1], calcCompileItem{seq: seq, kind: 2})
			continue
		case "ifelse":
			entries := frames[index]
			if len(entries) < 2 {
				return nil, fmt.Errorf("missing calculator conditional procedure")
			}
			if entries[len(entries)-2].kind != 1 || entries[len(entries)-1].kind != 1 {
				return nil, fmt.Errorf("invalid calculator conditional procedure")
			}
			trueBlk := entries[len(entries)-2].seq
			falseBlk := entries[len(entries)-1].seq
			var seq []calculatorInstruction
			if len(falseBlk) == 0 {
				seq = make([]calculatorInstruction, 0, 1+len(trueBlk))
				seq = append(seq, calculatorInstruction{op: calcOpIfElse, target: int32(len(trueBlk))})
				seq = append(seq, trueBlk...)
			} else {
				seq = make([]calculatorInstruction, 0, 2+len(trueBlk)+len(falseBlk))
				seq = append(seq, calculatorInstruction{op: calcOpIfElse, target: int32(len(trueBlk) + 1)})
				seq = append(seq, trueBlk...)
				seq = append(seq, calculatorInstruction{op: calcOpJmp, target: int32(len(falseBlk))})
				seq = append(seq, falseBlk...)
			}
			frames[index] = append(entries[:len(entries)-2], calcCompileItem{seq: seq, kind: 2})
			continue
		}
		var ins calculatorInstruction
		switch token {
		case "true":
			ins = calculatorInstruction{op: calcOpPush, value: calculatorBoolean(true)}
		case "false":
			ins = calculatorInstruction{op: calcOpPush, value: calculatorBoolean(false)}
		case "abs":
			ins.op = calcOpAbs
		case "add":
			ins.op = calcOpAdd
		case "atan":
			ins.op = calcOpAtan
		case "ceiling":
			ins.op = calcOpCeiling
		case "cos":
			ins.op = calcOpCos
		case "cvi":
			ins.op = calcOpCvi
		case "cvr":
			ins.op = calcOpCvr
		case "div":
			ins.op = calcOpDiv
		case "exp":
			ins.op = calcOpExp
		case "floor":
			ins.op = calcOpFloor
		case "idiv":
			ins.op = calcOpIdiv
		case "ln":
			ins.op = calcOpLn
		case "log":
			ins.op = calcOpLog
		case "mod":
			ins.op = calcOpMod
		case "mul":
			ins.op = calcOpMul
		case "neg":
			ins.op = calcOpNeg
		case "round":
			ins.op = calcOpRound
		case "sin":
			ins.op = calcOpSin
		case "sqrt":
			ins.op = calcOpSqrt
		case "sub":
			ins.op = calcOpSub
		case "truncate":
			ins.op = calcOpTruncate
		case "and":
			ins.op = calcOpAnd
		case "bitshift":
			ins.op = calcOpBitshift
		case "eq":
			ins.op = calcOpEq
		case "ge":
			ins.op = calcOpGe
		case "gt":
			ins.op = calcOpGt
		case "le":
			ins.op = calcOpLe
		case "lt":
			ins.op = calcOpLt
		case "ne":
			ins.op = calcOpNe
		case "not":
			ins.op = calcOpNot
		case "or":
			ins.op = calcOpOr
		case "xor":
			ins.op = calcOpXor
		case "copy":
			ins.op = calcOpCopy
		case "dup":
			ins.op = calcOpDup
		case "exch":
			ins.op = calcOpExch
		case "index":
			ins.op = calcOpIndex
		case "pop":
			ins.op = calcOpPop
		case "roll":
			ins.op = calcOpRoll
		default:
			if token == "" {
				return nil, fmt.Errorf("invalid calculator token")
			}
			value, err := strconv.ParseFloat(token, 64)
			if err != nil || strings.IndexFunc(token, func(c rune) bool { return c != '+' && c != '-' && c != '.' && (c < '0' || c > '9') }) >= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, &UnsupportedError{Feature: "calculator operator " + token}
			}
			ins = calculatorInstruction{op: calcOpPush, value: calculatorValue{number: value}}
			if !strings.Contains(token, ".") && value >= math.MinInt32 && value <= math.MaxInt32 {
				ins.value = calculatorInteger(int64(value))
			}
		}
		frames[index] = append(frames[index], calcCompileItem{ins: ins})
	}
	return nil, fmt.Errorf("invalid calculator procedure")
}

// evaluateCalculator 执行已编译函数，保持整数、实数及布尔类型
// 入参: program 指令序列, input 输入值, output 输出缓冲区
// 返回: error 类型、算术、栈或步数上限错误
func evaluateCalculator(program []calculatorInstruction, input, output []float64) error {
	return evaluateCalculatorRecovery(program, input, output, false, nil)
}

// evaluateCalculatorRecovery 执行扁平字节码计算器，兼容时仅接纳范围内整数值及多余的底层栈项
// 入参: program 指令, input 输入, output 输出, compatible 是否兼容, recovered 恢复诊断
// 返回: error 类型、算术、栈或步数上限错误
func evaluateCalculatorRecovery(program []calculatorInstruction, input, output []float64, compatible bool, recovered func()) error {
	if len(input) > calculatorStackSize {
		return fmt.Errorf("calculator stack overflow")
	}
	var stack [calculatorStackSize]calculatorValue
	sp := 0
	for _, value := range input {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("invalid calculator input")
		}
		stack[sp] = calculatorValue{number: value}
		sp++
	}
	steps := 0
	for pc := 0; pc >= 0 && pc < len(program); {
		ins := program[pc]
		pc++
		if ins.op == calcOpJmp {
			if ins.target <= 0 {
				steps++
				if steps > maxCalculatorSteps {
					return fmt.Errorf("%w: calculator step limit exceeded", ErrStreamLimitExceeded)
				}
			}
			pc += int(ins.target)
			continue
		}
		steps++
		if steps > maxCalculatorSteps {
			return fmt.Errorf("%w: calculator step limit exceeded", ErrStreamLimitExceeded)
		}
		if ins.op == calcOpPush {
			if sp == calculatorStackSize {
				return fmt.Errorf("calculator stack overflow")
			}
			stack[sp] = ins.value
			sp++
			continue
		}
		switch ins.op {
		case calcOpIf, calcOpIfElse:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: %s", calcOpName(ins.op))
			}
			top := stack[sp-1]
			if top.kind != calculatorBooleanKind {
				return fmt.Errorf("invalid calculator condition")
			}
			sp--
			if top.number == 0 {
				pc += int(ins.target)
			}
		case calcOpDup:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: dup")
			}
			if sp == calculatorStackSize {
				return fmt.Errorf("calculator stack overflow")
			}
			stack[sp] = stack[sp-1]
			sp++
		case calcOpPop:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: pop")
			}
			sp--
		case calcOpExch:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: exch")
			}
			stack[sp-1], stack[sp-2] = stack[sp-2], stack[sp-1]
		case calcOpCopy:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: copy")
			}
			count, ok := int64(stack[sp-1].number), stack[sp-1].kind == calculatorIntegerKind
			if !ok || count < 0 || count > int64(sp-1) {
				return fmt.Errorf("invalid calculator copy operand")
			}
			sp--
			c := int(count)
			if c > calculatorStackSize-sp {
				return fmt.Errorf("calculator stack overflow")
			}
			copy(stack[sp:sp+c], stack[sp-c:sp])
			sp += c
		case calcOpIndex:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: index")
			}
			count, ok := int64(stack[sp-1].number), stack[sp-1].kind == calculatorIntegerKind
			if !ok || count < 0 || count >= int64(sp-1) {
				return fmt.Errorf("invalid calculator index operand")
			}
			stack[sp-1] = stack[sp-2-int(count)]
		case calcOpRoll:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: roll")
			}
			count, ok := int64(stack[sp-2].number), stack[sp-2].kind == calculatorIntegerKind
			shift, shiftOK := int64(stack[sp-1].number), stack[sp-1].kind == calculatorIntegerKind
			if !ok || !shiftOK || count < 0 || count > int64(sp-2) {
				return fmt.Errorf("invalid calculator roll operands")
			}
			sp -= 2
			if count != 0 {
				values := stack[sp-int(count) : sp]
				offset := int((shift%count + count) % count)
				slices.Reverse(values)
				slices.Reverse(values[:offset])
				slices.Reverse(values[offset:])
			}
		case calcOpAdd:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: add")
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind == calculatorBooleanKind || b.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: add")
			}
			res := a.number + b.number
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: add")
			}
			if a.kind == calculatorIntegerKind && b.kind == calculatorIntegerKind && res >= math.MinInt32 && res <= math.MaxInt32 {
				stack[sp-2] = calculatorInteger(int64(res))
			} else {
				stack[sp-2] = calculatorValue{number: res}
			}
			sp--
		case calcOpSub:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: sub")
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind == calculatorBooleanKind || b.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: sub")
			}
			res := a.number - b.number
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: sub")
			}
			if a.kind == calculatorIntegerKind && b.kind == calculatorIntegerKind && res >= math.MinInt32 && res <= math.MaxInt32 {
				stack[sp-2] = calculatorInteger(int64(res))
			} else {
				stack[sp-2] = calculatorValue{number: res}
			}
			sp--
		case calcOpMul:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: mul")
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind == calculatorBooleanKind || b.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: mul")
			}
			res := a.number * b.number
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: mul")
			}
			if a.kind == calculatorIntegerKind && b.kind == calculatorIntegerKind && res >= math.MinInt32 && res <= math.MaxInt32 {
				stack[sp-2] = calculatorInteger(int64(res))
			} else {
				stack[sp-2] = calculatorValue{number: res}
			}
			sp--
		case calcOpDiv:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: div")
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind == calculatorBooleanKind || b.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: div")
			}
			if b.number == 0 {
				return fmt.Errorf("calculator division by zero")
			}
			res := a.number / b.number
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: div")
			}
			stack[sp-2] = calculatorValue{number: res}
			sp--
		case calcOpIdiv, calcOpMod:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: %s", calcOpName(ins.op))
			}
			a, b := stack[sp-2], stack[sp-1]
			if compatible && a.kind != calculatorBooleanKind && b.kind != calculatorBooleanKind && a.number >= math.MinInt32 && a.number <= math.MaxInt32 && a.number == math.Trunc(a.number) && b.number >= math.MinInt32 && b.number <= math.MaxInt32 && b.number == math.Trunc(b.number) && (a.kind != calculatorIntegerKind || b.kind != calculatorIntegerKind) {
				a = calculatorInteger(int64(a.number))
				b = calculatorInteger(int64(b.number))
				recovered()
			}
			if a.kind == calculatorBooleanKind || b.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: %s", calcOpName(ins.op))
			}
			if b.number == 0 {
				return fmt.Errorf("calculator division by zero")
			}
			if ins.op == calcOpIdiv {
				if a.kind != calculatorIntegerKind || b.kind != calculatorIntegerKind {
					return fmt.Errorf("invalid calculator integer division operand")
				}
				res := math.Trunc(a.number / b.number)
				if res < math.MinInt32 || res > math.MaxInt32 {
					return fmt.Errorf("calculator integer overflow")
				}
				if math.IsNaN(res) || math.IsInf(res, 0) {
					return fmt.Errorf("undefined calculator result: idiv")
				}
				stack[sp-2] = calculatorInteger(int64(res))
			} else {
				if a.kind != calculatorIntegerKind || b.kind != calculatorIntegerKind {
					return fmt.Errorf("invalid calculator modulo operand")
				}
				stack[sp-2] = calculatorInteger(int64(a.number) % int64(b.number))
			}
			sp--
		case calcOpAbs, calcOpNeg, calcOpCeiling, calcOpFloor, calcOpRound, calcOpTruncate:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: %s", calcOpName(ins.op))
			}
			a := stack[sp-1]
			if a.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: %s", calcOpName(ins.op))
			}
			var res float64
			switch ins.op {
			case calcOpAbs:
				res = math.Abs(a.number)
			case calcOpNeg:
				res = -a.number
			case calcOpCeiling:
				res = math.Ceil(a.number)
			case calcOpFloor:
				res = math.Floor(a.number)
			case calcOpRound:
				if math.Trunc(a.number) == a.number {
					res = a.number
				} else {
					f := math.Floor(a.number)
					if a.number-f >= 0.5 {
						res = f + 1
					} else {
						res = f
					}
				}
			case calcOpTruncate:
				res = math.Trunc(a.number)
			}
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: %s", calcOpName(ins.op))
			}
			if a.kind == calculatorIntegerKind && res >= math.MinInt32 && res <= math.MaxInt32 {
				stack[sp-1] = calculatorInteger(int64(res))
			} else {
				stack[sp-1] = calculatorValue{number: res}
			}
		case calcOpCvi:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: cvi")
			}
			a := stack[sp-1]
			if a.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: cvi")
			}
			res := math.Trunc(a.number)
			if res < math.MinInt32 || res > math.MaxInt32 {
				return fmt.Errorf("calculator integer overflow")
			}
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: cvi")
			}
			stack[sp-1] = calculatorInteger(int64(res))
		case calcOpCvr:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: cvr")
			}
			a := stack[sp-1]
			if a.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: cvr")
			}
			if math.IsNaN(a.number) || math.IsInf(a.number, 0) {
				return fmt.Errorf("undefined calculator result: cvr")
			}
			stack[sp-1] = calculatorValue{number: a.number}
		case calcOpSin, calcOpCos, calcOpSqrt, calcOpLn, calcOpLog:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: %s", calcOpName(ins.op))
			}
			a := stack[sp-1]
			if a.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: %s", calcOpName(ins.op))
			}
			var res float64
			switch ins.op {
			case calcOpSin:
				res = math.Sin(math.Mod(a.number, 360) * math.Pi / 180)
			case calcOpCos:
				res = math.Cos(math.Mod(a.number, 360) * math.Pi / 180)
			case calcOpSqrt:
				res = math.Sqrt(a.number)
			case calcOpLn:
				res = math.Log(a.number)
			case calcOpLog:
				res = math.Log10(a.number)
			}
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: %s", calcOpName(ins.op))
			}
			stack[sp-1] = calculatorValue{number: res}
		case calcOpAtan:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: atan")
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind == calculatorBooleanKind || b.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: atan")
			}
			if a.number == 0 && b.number == 0 {
				return fmt.Errorf("undefined calculator angle")
			}
			res := math.Atan2(a.number, b.number) * 180 / math.Pi
			if res < 0 {
				res += 360
				if res >= 360 {
					res = 0
				}
			}
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: atan")
			}
			stack[sp-2] = calculatorValue{number: res}
			sp--
		case calcOpExp:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: exp")
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind == calculatorBooleanKind || b.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: exp")
			}
			res := math.Pow(a.number, b.number)
			if math.IsNaN(res) || math.IsInf(res, 0) {
				return fmt.Errorf("undefined calculator result: exp")
			}
			stack[sp-2] = calculatorValue{number: res}
			sp--
		case calcOpEq, calcOpNe:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: %s", calcOpName(ins.op))
			}
			a, b := stack[sp-2], stack[sp-1]
			equal := a == b
			if a.kind != calculatorBooleanKind && b.kind != calculatorBooleanKind {
				equal = a.number == b.number
			}
			stack[sp-2] = calculatorBoolean(equal != (ins.op == calcOpNe))
			sp--
		case calcOpGe, calcOpGt, calcOpLe, calcOpLt:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: %s", calcOpName(ins.op))
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind == calculatorBooleanKind || b.kind == calculatorBooleanKind {
				return fmt.Errorf("invalid calculator numeric operand: %s", calcOpName(ins.op))
			}
			var cmp bool
			switch ins.op {
			case calcOpGe:
				cmp = a.number >= b.number
			case calcOpGt:
				cmp = a.number > b.number
			case calcOpLe:
				cmp = a.number <= b.number
			case calcOpLt:
				cmp = a.number < b.number
			}
			stack[sp-2] = calculatorBoolean(cmp)
			sp--
		case calcOpNot:
			if sp < 1 {
				return fmt.Errorf("calculator stack underflow: not")
			}
			a := stack[sp-1]
			if a.kind == calculatorBooleanKind {
				stack[sp-1] = calculatorBoolean(a.number == 0)
			} else if a.kind == calculatorIntegerKind {
				stack[sp-1] = calculatorInteger(int64(^int32(int64(a.number))))
			} else {
				return fmt.Errorf("invalid calculator bitwise operand")
			}
		case calcOpAnd, calcOpOr, calcOpXor:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: %s", calcOpName(ins.op))
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind == calculatorBooleanKind {
				if b.kind != calculatorBooleanKind {
					return fmt.Errorf("invalid calculator boolean operand")
				}
				ab, bb := a.number != 0, b.number != 0
				switch ins.op {
				case calcOpAnd:
					stack[sp-2] = calculatorBoolean(ab && bb)
				case calcOpOr:
					stack[sp-2] = calculatorBoolean(ab || bb)
				default:
					stack[sp-2] = calculatorBoolean(ab != bb)
				}
			} else {
				if a.kind != calculatorIntegerKind || b.kind != calculatorIntegerKind {
					return fmt.Errorf("invalid calculator bitwise operand")
				}
				ai, bi := int32(int64(a.number)), int32(int64(b.number))
				switch ins.op {
				case calcOpAnd:
					stack[sp-2] = calculatorInteger(int64(ai & bi))
				case calcOpOr:
					stack[sp-2] = calculatorInteger(int64(ai | bi))
				default:
					stack[sp-2] = calculatorInteger(int64(ai ^ bi))
				}
			}
			sp--
		case calcOpBitshift:
			if sp < 2 {
				return fmt.Errorf("calculator stack underflow: bitshift")
			}
			a, b := stack[sp-2], stack[sp-1]
			if a.kind != calculatorIntegerKind || b.kind != calculatorIntegerKind {
				return fmt.Errorf("invalid calculator shift operand")
			}
			ai, bi := int64(a.number), int64(b.number)
			if bi >= 32 || bi <= -32 {
				stack[sp-2] = calculatorInteger(0)
			} else if bi < 0 {
				stack[sp-2] = calculatorInteger(int64(int32(uint32(ai) >> uint(-bi))))
			} else {
				stack[sp-2] = calculatorInteger(int64(int32(uint32(ai) << uint(bi))))
			}
			sp--
		default:
			return &UnsupportedError{Feature: "calculator operator " + calcOpName(ins.op)}
		}
	}
	if sp < len(output) || !compatible && sp != len(output) {
		return fmt.Errorf("invalid calculator result count")
	}
	start := 0
	if sp > len(output) {
		start = sp - len(output)
		recovered()
	}
	for i := range output {
		n, ok := calculatorNumber(stack[start+i])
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

// evaluate 按第一维最快变化的采样顺序进行插值，对0D/1D/2D/3D的8/16位表提供无递归直读快路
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
	nActive := len(active)
	var lowerBuffer, upperBuffer [12]int
	var weightBuffer [12]float64
	lower, upper, weights := lowerBuffer[:nActive], upperBuffer[:nActive], weightBuffer[:nActive]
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
	bits := f.table.bits
	samples := f.table.samples
	if bits == 8 && nActive <= 3 {
		switch nActive {
		case 0:
			for c := range outputs {
				value := functionValue(float64(samples[c])/255, f.decode[2*c], f.decode[2*c+1])
				outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
			}
			return
		case 1:
			s0 := f.strides[active[0]]
			o0, o1, w0 := lower[0]*s0, upper[0]*s0, weights[0]
			iw0 := 1 - w0
			for c := range outputs {
				val := iw0*float64(samples[o0+c]) + w0*float64(samples[o1+c])
				value := functionValue(val/255, f.decode[2*c], f.decode[2*c+1])
				outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
			}
			return
		case 2:
			s0, s1 := f.strides[active[0]], f.strides[active[1]]
			l0, u0, w0 := lower[0]*s0, upper[0]*s0, weights[0]
			l1, u1, w1 := lower[1]*s1, upper[1]*s1, weights[1]
			iw0, iw1 := 1-w0, 1-w1
			w00, w01, w10, w11 := iw0*iw1, iw0*w1, w0*iw1, w0*w1
			o00, o01, o10, o11 := l0+l1, l0+u1, u0+l1, u0+u1
			for c := range outputs {
				val := w00*float64(samples[o00+c]) + w01*float64(samples[o01+c]) + w10*float64(samples[o10+c]) + w11*float64(samples[o11+c])
				value := functionValue(val/255, f.decode[2*c], f.decode[2*c+1])
				outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
			}
			return
		case 3:
			s0, s1, s2 := f.strides[active[0]], f.strides[active[1]], f.strides[active[2]]
			l0, u0, w0 := lower[0]*s0, upper[0]*s0, weights[0]
			l1, u1, w1 := lower[1]*s1, upper[1]*s1, weights[1]
			l2, u2, w2 := lower[2]*s2, upper[2]*s2, weights[2]
			iw0, iw1, iw2 := 1-w0, 1-w1, 1-w2
			w00, w01, w10, w11 := iw0*iw1, iw0*w1, w0*iw1, w0*w1
			w000, w001 := w00*iw2, w00*w2
			w010, w011 := w01*iw2, w01*w2
			w100, w101 := w10*iw2, w10*w2
			w110, w111 := w11*iw2, w11*w2
			o000, o001 := l0+l1+l2, l0+l1+u2
			o010, o011 := l0+u1+l2, l0+u1+u2
			o100, o101 := u0+l1+l2, u0+l1+u2
			o110, o111 := u0+u1+l2, u0+u1+u2
			for c := range outputs {
				val := w000*float64(samples[o000+c]) + w001*float64(samples[o001+c]) + w010*float64(samples[o010+c]) + w011*float64(samples[o011+c]) + w100*float64(samples[o100+c]) + w101*float64(samples[o101+c]) + w110*float64(samples[o110+c]) + w111*float64(samples[o111+c])
				value := functionValue(val/255, f.decode[2*c], f.decode[2*c+1])
				outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
			}
			return
		}
	}
	if bits == 16 && nActive <= 3 {
		switch nActive {
		case 0:
			for c := range outputs {
				off := c * 2
				s := float64(uint16(samples[off])<<8 | uint16(samples[off+1]))
				value := functionValue(s/65535, f.decode[2*c], f.decode[2*c+1])
				outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
			}
			return
		case 1:
			s0 := f.strides[active[0]]
			o0, o1, w0 := lower[0]*s0, upper[0]*s0, weights[0]
			iw0 := 1 - w0
			for c := range outputs {
				p0, p1 := (o0+c)*2, (o1+c)*2
				v0 := float64(uint16(samples[p0])<<8 | uint16(samples[p0+1]))
				v1 := float64(uint16(samples[p1])<<8 | uint16(samples[p1+1]))
				value := functionValue((iw0*v0+w0*v1)/65535, f.decode[2*c], f.decode[2*c+1])
				outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
			}
			return
		case 2:
			s0, s1 := f.strides[active[0]], f.strides[active[1]]
			l0, u0, w0 := lower[0]*s0, upper[0]*s0, weights[0]
			l1, u1, w1 := lower[1]*s1, upper[1]*s1, weights[1]
			iw0, iw1 := 1-w0, 1-w1
			w00, w01, w10, w11 := iw0*iw1, iw0*w1, w0*iw1, w0*w1
			o00, o01, o10, o11 := l0+l1, l0+u1, u0+l1, u0+u1
			for c := range outputs {
				p00, p01, p10, p11 := (o00+c)*2, (o01+c)*2, (o10+c)*2, (o11+c)*2
				v00 := float64(uint16(samples[p00])<<8 | uint16(samples[p00+1]))
				v01 := float64(uint16(samples[p01])<<8 | uint16(samples[p01+1]))
				v10 := float64(uint16(samples[p10])<<8 | uint16(samples[p10+1]))
				v11 := float64(uint16(samples[p11])<<8 | uint16(samples[p11+1]))
				val := w00*v00 + w01*v01 + w10*v10 + w11*v11
				value := functionValue(val/65535, f.decode[2*c], f.decode[2*c+1])
				outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
			}
			return
		case 3:
			s0, s1, s2 := f.strides[active[0]], f.strides[active[1]], f.strides[active[2]]
			l0, u0, w0 := lower[0]*s0, upper[0]*s0, weights[0]
			l1, u1, w1 := lower[1]*s1, upper[1]*s1, weights[1]
			l2, u2, w2 := lower[2]*s2, upper[2]*s2, weights[2]
			iw0, iw1, iw2 := 1-w0, 1-w1, 1-w2
			w00, w01, w10, w11 := iw0*iw1, iw0*w1, w0*iw1, w0*w1
			w000, w001 := w00*iw2, w00*w2
			w010, w011 := w01*iw2, w01*w2
			w100, w101 := w10*iw2, w10*w2
			w110, w111 := w11*iw2, w11*w2
			o000, o001 := l0+l1+l2, l0+l1+u2
			o010, o011 := l0+u1+l2, l0+u1+u2
			o100, o101 := u0+l1+l2, u0+l1+u2
			o110, o111 := u0+u1+l2, u0+u1+u2
			for c := range outputs {
				p000, p001 := (o000+c)*2, (o001+c)*2
				p010, p011 := (o010+c)*2, (o011+c)*2
				p100, p101 := (o100+c)*2, (o101+c)*2
				p110, p111 := (o110+c)*2, (o111+c)*2
				val := w000*float64(uint16(samples[p000])<<8|uint16(samples[p000+1])) +
					w001*float64(uint16(samples[p001])<<8|uint16(samples[p001+1])) +
					w010*float64(uint16(samples[p010])<<8|uint16(samples[p010+1])) +
					w011*float64(uint16(samples[p011])<<8|uint16(samples[p011+1])) +
					w100*float64(uint16(samples[p100])<<8|uint16(samples[p100+1])) +
					w101*float64(uint16(samples[p101])<<8|uint16(samples[p101+1])) +
					w110*float64(uint16(samples[p110])<<8|uint16(samples[p110+1])) +
					w111*float64(uint16(samples[p111])<<8|uint16(samples[p111+1]))
				value := functionValue(val/65535, f.decode[2*c], f.decode[2*c+1])
				outputs[c] = math.Max(f.bounds[2*c], math.Min(f.bounds[2*c+1], value))
			}
			return
		}
	}
	clear(outputs)
	var iterStack [26]sampledIterFrame
	iterStack[0] = sampledIterFrame{dim: 0, index: 0, weight: 1}
	sp := 1
	steps := 0
	for sp > 0 && steps < maxSampledEvalPoints {
		sp--
		fr := iterStack[sp]
		if fr.dim == nActive {
			steps++
			for c := range outputs {
				outputs[c] += fr.weight * f.table.sample(fr.index+c)
			}
			continue
		}
		stride := f.strides[active[fr.dim]]
		if lower[fr.dim] == upper[fr.dim] {
			iterStack[sp] = sampledIterFrame{dim: fr.dim + 1, index: fr.index + lower[fr.dim]*stride, weight: fr.weight}
			sp++
			continue
		}
		if weights[fr.dim] != 0 {
			iterStack[sp] = sampledIterFrame{dim: fr.dim + 1, index: fr.index + upper[fr.dim]*stride, weight: fr.weight * weights[fr.dim]}
			sp++
		}
		if weights[fr.dim] != 1 {
			iterStack[sp] = sampledIterFrame{dim: fr.dim + 1, index: fr.index + lower[fr.dim]*stride, weight: fr.weight * (1 - weights[fr.dim])}
			sp++
		}
	}
	maxSample := float64(uint64(1)<<uint(bits) - 1)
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
