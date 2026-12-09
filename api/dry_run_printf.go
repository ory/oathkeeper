// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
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
		v := reflect.ValueOf(a)
		typeName := "<nil>"
		if a != nil {
			typeName = v.Type().String()
		}
		// %T prints the type name, padded to the width.
		b.used = mulAdd(u.types, int64(len(typeName)), mulAdd(1, u.typeWid, b.used))
		if u.prints == 0 {
			continue
		}
		// No verb writes more than a few times the memory a value holds,
		// plus the width and precision for each of its scalar values.
		each := mulAdd(16, valueSize(v, dryRunMaxRenderBytes), 64+int64(len(typeName)))
		b.used = mulAdd(u.prints, each, b.used)
		b.used = mulAdd(1, padding(v, u.wid, u.prec, dryRunMaxRenderBytes-b.used), b.used)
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
	if mulAdd(1, padding(reflect.ValueOf(o.v), int64(wid), int64(prec), dryRunMaxRenderBytes-b.used), b.used) > dryRunMaxRenderBytes {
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
	// prints counts the directives other than %T that print the argument,
	// and wid and prec sum their widths and precisions.
	prints, wid, prec int64
	// types counts the %T directives of the argument, and typeWid sums
	// their widths.
	types, typeWid int64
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

	// fmt looks for the ] of an argument index up to the end of the format,
	// so indexes without a near ] make it scan the format again and again.
	// nextClose is the first ] at or after the index being parsed.
	nextClose, scanned := -1, 0
	argNumber := func(argNum, i int) (int, int, bool) {
		if len(format) <= i || format[i] != '[' {
			return argNum, i, false
		}
		if nextClose < i {
			nextClose = len(format)
			if j := strings.IndexByte(format[i:], ']'); j >= 0 {
				nextClose = i + j
			}
		}
		if scanned += nextClose - i; scanned > dryRunMaxRenderBytes {
			panic(errDryRunPrintfIndexes)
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
			// fmt prints the type of a %T argument, and the type of a %p or
			// %w argument it cannot format with that verb.
			if verb == 'T' || verb == 'p' || verb == 'w' {
				u.unwrapped = true
			}
			if verb == 'T' {
				u.types++
				u.typeWid = mulAdd(1, int64(wid), u.typeWid)
			} else {
				u.prints++
				u.wid = mulAdd(1, int64(wid), u.wid)
				u.prec = mulAdd(1, int64(prec), u.prec)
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

// padding returns an upper bound of the bytes that a width and precision
// add when fmt prints v, or a value above limit. fmt pads each scalar of a
// composite value to the width, and a precision sets the minimum number of
// digits of a number; for strings and byte slices it only cuts. A value
// printed through one of its methods, and a byte slice or array printed as
// a string, is padded once as a whole, even when it is empty.
func padding(v reflect.Value, wid, prec, limit int64) int64 {
	if wid <= 0 && prec <= 0 {
		return 0
	}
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
		if v.IsValid() && v.CanInterface() {
			switch v.Interface().(type) {
			case fmt.Formatter, fmt.Stringer, fmt.GoStringer, error:
				n = mulAdd(1, wid, n)
				return
			}
		}
		switch v.Kind() {
		case reflect.Slice, reflect.Array:
			if v.Type().Elem().Kind() == reflect.Uint8 {
				// %s, %q, %x and %X print it as one string.
				n = mulAdd(1, wid, n)
			}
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
				n = mulAdd(1, wid, n)
			} else {
				walk(v.Elem(), depth+1)
			}
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
			reflect.Float32, reflect.Float64:
			n = mulAdd(1, wid+prec, n)
		case reflect.Complex64, reflect.Complex128:
			// fmt pads the real and the imaginary parts.
			n = mulAdd(2, wid+prec, n)
		default:
			n = mulAdd(1, wid, n)
		}
	}
	walk(v, 0)
	return n
}
