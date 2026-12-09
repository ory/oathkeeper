// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"io"
	"math"
	"reflect"
	"unicode/utf8"
)

// dryRunPrintf is fmt.Sprintf with a bound on the memory it uses.
//
// fmt builds the whole result before it returns it, so the size must be
// controlled while it formats: every argument it prints as a value is wrapped
// in a printfOperand, which formats the argument itself and stops writing
// once the result would exceed dryRunMaxRenderBytes. The arguments that must
// stay as they are (width and precision operands, %T, %p and %w arguments,
// extra arguments) count with an upper bound of their output before formatting
// starts.
func dryRunPrintf(format string, args ...interface{}) string {
	fixed, uses := planPrintf(format, args)
	b := &printfBudget{used: fixed}
	call := make([]interface{}, len(args))
	for i, a := range args {
		u := uses[i]
		if !u.unwrapped {
			call[i] = printfOperand{v: a, b: b}
			continue
		}
		call[i] = a
		if u.prints == 0 {
			continue
		}
		v := reflect.ValueOf(a)
		typeName := "<nil>"
		if a != nil {
			typeName = v.Type().String()
		}
		// No verb writes more than a few times the memory a value holds,
		// plus the width and precision for each of its scalar values.
		each := mulAdd(16, valueSize(v, dryRunMaxRenderBytes), 64+int64(len(typeName)))
		b.used = mulAdd(u.prints, each, b.used)
		if u.pad > 0 {
			b.used = mulAdd(leafCount(v, dryRunMaxRenderBytes/u.pad+1), u.pad, b.used)
		}
	}
	if b.used > dryRunMaxRenderBytes {
		panic(errDryRunRenderTooLarge)
	}
	out := fmt.Sprintf(format, call...)
	if b.exceeded {
		panic(errDryRunRenderTooLarge)
	}
	return out
}

type printfBudget struct {
	used     int64
	exceeded bool
}

// printfOperand prints v as fmt would, within the budget.
type printfOperand struct {
	v interface{}
	b *printfBudget
}

func (o printfOperand) Format(s fmt.State, verb rune) {
	b := o.b
	if b.exceeded {
		return
	}
	wid, _ := s.Width()
	prec, _ := s.Precision()
	// fmt pads each scalar of a composite value.
	if pad := int64(wid) + int64(prec); pad > 0 &&
		mulAdd(leafCount(reflect.ValueOf(o.v), dryRunMaxRenderBytes/pad+1), pad, b.used) > dryRunMaxRenderBytes {
		b.exceeded = true
		return
	}
	out := fmt.Sprintf(fmt.FormatString(s, verb), o.v)
	if b.used += int64(len(out)); b.used > dryRunMaxRenderBytes {
		b.exceeded = true
		return
	}
	_, _ = io.WriteString(s, out)
}

// printfUse says how a printf format uses an argument.
type printfUse struct {
	// unwrapped is set for an argument that must reach fmt as it is: a
	// width or precision operand, an argument of %T, %p or %w, or an extra
	// argument.
	unwrapped bool
	// prints counts the directives that print the argument, and pad sums
	// their widths and precisions.
	prints, pad int64
}

// planPrintf follows fmt's parsing of format (fmt/print.go, doPrintf) and
// returns the size of the output that does not come from printing an
// argument, and how each argument is used.
func planPrintf(format string, args []interface{}) (fixed int64, uses []printfUse) {
	uses = make([]printfUse, len(args))
	end := len(format)
	argNum := 0
	afterIndex := false
	reordered := false
	goodArgNum := true

	argNumber := func(argNum, i int) (int, int, bool) {
		if len(format) <= i || format[i] != '[' {
			return argNum, i, false
		}
		reordered = true
		index, wid, ok := printfParseArgNumber(format[i:])
		if ok && 0 <= index && index < len(args) {
			return index, i + wid, true
		}
		goodArgNum = false
		return argNum, i + wid, ok
	}
	operand := func(argNum int) (int, bool, int) {
		if argNum < len(args) {
			uses[argNum].unwrapped = true
		}
		return printfIntFromArg(args, argNum)
	}

	for i := 0; i < end; {
		goodArgNum = true
		lasti := i
		for i < end && format[i] != '%' {
			i++
		}
		fixed += int64(i - lasti)
		if i >= end {
			break
		}
		i++

		for i < end && (format[i] == '#' || format[i] == '0' || format[i] == '+' || format[i] == '-' || format[i] == ' ') {
			i++
		}

		var wid, prec int
		argNum, i, afterIndex = argNumber(argNum, i)
		if i < end && format[i] == '*' {
			i++
			var ok bool
			wid, ok, argNum = operand(argNum)
			if !ok {
				fixed += int64(len("%!(BADWIDTH)"))
			}
			if wid < 0 {
				wid = -wid
			}
			afterIndex = false
		} else {
			var present bool
			wid, present, i = printfParseNum(format, i, end)
			if afterIndex && present {
				goodArgNum = false
			}
		}

		if i+1 < end && format[i] == '.' {
			i++
			if afterIndex {
				goodArgNum = false
			}
			argNum, i, afterIndex = argNumber(argNum, i)
			if i < end && format[i] == '*' {
				i++
				var ok bool
				prec, ok, argNum = operand(argNum)
				if prec < 0 {
					prec, ok = 0, false
				}
				if !ok {
					fixed += int64(len("%!(BADPREC)"))
				}
				afterIndex = false
			} else {
				prec, _, i = printfParseNum(format, i, end)
			}
		}

		if !afterIndex {
			argNum, i, _ = argNumber(argNum, i)
		}

		if i >= end {
			fixed += int64(len("%!(NOVERB)"))
			break
		}

		verb, size := utf8.DecodeRuneInString(format[i:])
		i += size

		switch {
		case verb == '%':
			fixed++
		case !goodArgNum || argNum >= len(args):
			fixed += int64(len("%!(BADINDEX)") + size)
		default:
			u := &uses[argNum]
			u.prints++
			u.pad = mulAdd(1, int64(wid)+int64(prec), u.pad)
			// fmt prints the type of a %T argument, and the type of a %p or
			// %w argument it cannot format with that verb.
			if verb == 'T' || verb == 'p' || verb == 'w' {
				u.unwrapped = true
			}
			argNum++
		}
	}

	if !reordered && argNum < len(args) {
		fixed += int64(len("%!(EXTRA )"))
		for i := argNum; i < len(args); i++ {
			uses[i].unwrapped = true
			uses[i].prints++
			fixed += int64(len(", ="))
		}
	}
	return fixed, uses
}

func printfTooLarge(x int) bool {
	const limit int = 1e6
	return x > limit || x < -limit
}

func printfParseNum(s string, start, end int) (num int, isnum bool, newi int) {
	if start >= end {
		return 0, false, end
	}
	for newi = start; newi < end && '0' <= s[newi] && s[newi] <= '9'; newi++ {
		if printfTooLarge(num) {
			return 0, false, end
		}
		num = num*10 + int(s[newi]-'0')
		isnum = true
	}
	return
}

func printfParseArgNumber(format string) (index int, wid int, ok bool) {
	if len(format) < 3 {
		return 0, 1, false
	}
	for i := 1; i < len(format); i++ {
		if format[i] == ']' {
			width, ok, newi := printfParseNum(format, 1, i)
			if !ok || newi != i {
				return 0, i + 1, false
			}
			return width - 1, i + 1, true
		}
	}
	return 0, 1, false
}

func printfIntFromArg(a []interface{}, argNum int) (num int, isInt bool, newArgNum int) {
	newArgNum = argNum
	if argNum < len(a) {
		num, isInt = a[argNum].(int)
		if !isInt {
			switch v := reflect.ValueOf(a[argNum]); v.Kind() {
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				n := v.Int()
				if int64(int(n)) == n {
					num, isInt = int(n), true
				}
			case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
				n := v.Uint()
				if int64(n) >= 0 && uint64(int(n)) == n {
					num, isInt = int(n), true
				}
			}
		}
		newArgNum = argNum + 1
		if printfTooLarge(num) {
			num, isInt = 0, false
		}
	}
	return
}

// leafCount counts the scalar values in v, which fmt pads one by one. It
// stops counting once the count exceeds limit.
func leafCount(v reflect.Value, limit int64) int64 {
	var n int64
	var walk func(v reflect.Value, depth int)
	walk = func(v reflect.Value, depth int) {
		if n > limit {
			return
		}
		if depth > dryRunMaxValueDepth {
			n = math.MaxInt64
			return
		}
		switch v.Kind() {
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len() && n <= limit; i++ {
				walk(v.Index(i), depth+1)
			}
		case reflect.Map:
			for it := v.MapRange(); it.Next() && n <= limit; {
				walk(it.Key(), depth+1)
				walk(it.Value(), depth+1)
			}
		case reflect.Struct:
			for i := 0; i < v.NumField() && n <= limit; i++ {
				walk(v.Field(i), depth+1)
			}
		case reflect.Interface, reflect.Pointer:
			if v.IsNil() {
				n++
			} else {
				walk(v.Elem(), depth+1)
			}
		default:
			n++
		}
	}
	walk(v, 0)
	return n
}
