// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"github.com/pkg/errors"
)

const (
	// dryRunMaxRenderBytes bounds the rendered value and every value a
	// template function takes or returns.
	dryRunMaxRenderBytes = 1 << 20
	// dryRunMaxRenderItems bounds the lists built by until, untilStep and seq.
	dryRunMaxRenderItems = 1 << 16
	// dryRunMaxRenderTotal bounds the total size of the values that the
	// function calls of one render return, and so the memory the render can
	// hold on to.
	dryRunMaxRenderTotal = 16 << 20
	// dryRunMaxValueDepth bounds how deeply nested a value may be. A value
	// that refers to itself, such as a dict set into itself, exceeds it.
	dryRunMaxValueDepth = 64
)

var (
	errDryRunRenderTooLarge = errors.Errorf("a value exceeds the dry-run limit of %d bytes", dryRunMaxRenderBytes)
	errDryRunRenderBudget   = errors.Errorf("the template functions returned more than the dry-run limit of %d bytes in total", dryRunMaxRenderTotal)
	errDryRunListTooLong    = errors.Errorf("the list exceeds the dry-run limit of %d items", dryRunMaxRenderItems)
)

// newDryRunTemplateFuncs returns, for one dry-run render, the template
// functions with these changes:
//
//   - env, expandenv and getHostByName, which read the environment of the
//     Oathkeeper process or the network, fail;
//   - until, untilStep and seq build at most dryRunMaxRenderItems values, and
//     the functions whose result size is an argument (repeat, indent, rand...,
//     printf widths) or a product of their arguments (join, replace, wrapWith,
//     regexReplaceAll...) check that size before they build the value;
//   - every function, the text/template builtins that build strings
//     included, fails when an argument or its result exceeds
//     dryRunMaxRenderBytes, or when the results of the render's calls exceed
//     dryRunMaxRenderTotal in total.
//
// A function that fails panics with the error: text/template turns the panic
// into the error of the call, which keeps the functions' signatures.
func newDryRunTemplateFuncs() template.FuncMap {
	sprigFuncs := sprig.TxtFuncMap()
	funcs := template.FuncMap{
		// The text/template builtins that build strings. x.NewTemplate
		// replaces print.
		"printf":   fmt.Sprintf,
		"println":  fmt.Sprintln,
		"html":     template.HTMLEscaper,
		"js":       template.JSEscaper,
		"urlquery": template.URLQueryEscaper,
	}
	for name, f := range sprigFuncs {
		funcs[name] = f
	}
	for name, f := range dryRunCheckedFuncs(sprigFuncs) {
		funcs[name] = f
	}

	b := new(renderBudget)
	for name, f := range funcs {
		funcs[name] = b.bound(f)
	}
	return funcs
}

func dryRunCheckedFuncs(sprigFuncs template.FuncMap) template.FuncMap {
	repeat := sprigFuncs["repeat"].(func(int, string) string)
	indent := sprigFuncs["indent"].(func(int, string) string)
	nindent := sprigFuncs["nindent"].(func(int, string) string)
	join := sprigFuncs["join"].(func(string, interface{}) string)
	wrapWith := sprigFuncs["wrapWith"].(func(int, string, string) string)
	replace := sprigFuncs["replace"].(func(string, string, string) string)
	randBytes := sprigFuncs["randBytes"].(func(int) (string, error))

	unavailable := func(name string) func(string) string {
		return func(string) string {
			panic(errors.Errorf("%s is not available in dry-run rendering", name))
		}
	}
	boundedRand := func(name string) func(int) string {
		f := sprigFuncs[name].(func(int) string)
		return func(count int) string {
			checkSize(int64(count))
			return f(count)
		}
	}
	// The result of a replacement is at most the source with the
	// replacement inserted at each of its len(s)+1 positions, and a
	// replacement expands each $ reference to at most the whole source.
	regexReplace := func(name string, literal bool) interface{} {
		bound := func(s, repl string) {
			n := int64(len(repl))
			if !literal {
				n += int64(strings.Count(repl, "$")) * int64(len(s))
			}
			checkSize(mulAdd(int64(len(s))+1, n, int64(len(s))))
		}
		switch f := sprigFuncs[name].(type) {
		case func(string, string, string) string:
			return func(regex, s, repl string) string { bound(s, repl); return f(regex, s, repl) }
		case func(string, string, string) (string, error):
			return func(regex, s, repl string) (string, error) { bound(s, repl); return f(regex, s, repl) }
		default:
			panic(fmt.Sprintf("unexpected signature for %s: %T", name, f))
		}
	}

	return template.FuncMap{
		"env":           unavailable("env"),
		"expandenv":     unavailable("expandenv"),
		"getHostByName": unavailable("getHostByName"),

		"printf": func(format string, args ...interface{}) string {
			checkSize(printfWidths(format))
			return fmt.Sprintf(format, args...)
		},
		"repeat": func(count int, s string) string {
			checkSize(mulAdd(int64(count), int64(len(s)), 0))
			return repeat(count, s)
		},
		"indent": func(spaces int, s string) string {
			checkIndentSize(spaces, s)
			return indent(spaces, s)
		},
		"nindent": func(spaces int, s string) string {
			checkIndentSize(spaces, s)
			return nindent(spaces, s)
		},
		"join": func(sep string, v interface{}) string {
			if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
				checkSize(mulAdd(int64(rv.Len()), int64(len(sep)), 0))
			}
			return join(sep, v)
		},
		// wrapWith inserts sep at most once for each character of str.
		"wrapWith": func(l int, sep, str string) string {
			checkSize(mulAdd(int64(len(str))+1, int64(len(sep)), int64(len(str))))
			return wrapWith(l, sep, str)
		},
		"replace": func(old, new, src string) string {
			checkSize(mulAdd(int64(len(src))+1, int64(len(new)), int64(len(src))))
			return replace(old, new, src)
		},
		"regexReplaceAll":            regexReplace("regexReplaceAll", false),
		"mustRegexReplaceAll":        regexReplace("mustRegexReplaceAll", false),
		"regexReplaceAllLiteral":     regexReplace("regexReplaceAllLiteral", true),
		"mustRegexReplaceAllLiteral": regexReplace("mustRegexReplaceAllLiteral", true),
		"randAlphaNum":               boundedRand("randAlphaNum"),
		"randAlpha":                  boundedRand("randAlpha"),
		"randAscii":                  boundedRand("randAscii"),
		"randNumeric":                boundedRand("randNumeric"),
		"randBytes": func(count int) (string, error) {
			checkSize(int64(count))
			return randBytes(count)
		},

		// Sprig's until, untilStep and seq loop on a counter that can wrap
		// around, so these count the values first and compute each one.
		"until": func(count int) []int {
			step := 1
			if count < 0 {
				step = -1
			}
			return untilStep(0, count, step)
		},
		"untilStep": untilStep,
		"seq":       seq,
	}
}

// untilStep returns the values from start, by step, that are before stop in
// the direction of step, as Sprig's untilStep does for ranges that do not
// wrap around.
func untilStep(start, stop, step int) []int {
	var span, stride uint64
	switch {
	case stop > start && step > 0:
		span, stride = uint64(stop)-uint64(start), uint64(step)
	case stop < start && step < 0:
		span, stride = uint64(start)-uint64(stop), -uint64(step)
	default:
		return []int{}
	}
	n := span / stride
	if span%stride != 0 {
		n++
	}
	if n > dryRunMaxRenderItems {
		panic(errDryRunListTooLong)
	}
	v := make([]int, n)
	for i := range v {
		// Every value lies between start and stop, so the wrapping
		// arithmetic gives the exact result.
		v[i] = start + i*step
	}
	return v
}

// seq is Sprig's seq on top of untilStep, failing where Sprig's end+1 or
// end-1 would wrap around.
func seq(params ...int) string {
	var step int
	start, end, increment := 1, 0, 1
	switch len(params) {
	case 1:
		end = params[0]
		if end < start {
			increment = -1
		}
		step = increment
	case 2:
		start, end = params[0], params[1]
		if end < start {
			increment = -1
		}
		step = increment
	case 3:
		start, step, end = params[0], params[1], params[2]
		if end < start {
			increment = -1
			if step > 0 {
				return ""
			}
		}
	default:
		return ""
	}
	if (increment > 0 && end == math.MaxInt) || (increment < 0 && end == math.MinInt) {
		panic(errDryRunListTooLong)
	}
	values := untilStep(start, end+increment, step)
	s := make([]string, len(values))
	for i, n := range values {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, " ")
}

func checkSize(n int64) {
	if n > dryRunMaxRenderBytes {
		panic(errDryRunRenderTooLarge)
	}
}

// mulAdd returns a*b+c for non-negative values, or math.MaxInt64 when that
// overflows. Negative values count as zero.
func mulAdd(a, b, c int64) int64 {
	a, b, c = max(a, 0), max(b, 0), max(c, 0)
	if b != 0 && a > (math.MaxInt64-c)/b {
		return math.MaxInt64
	}
	return a*b + c
}

func checkIndentSize(spaces int, s string) {
	lines := int64(strings.Count(s, "\n")) + 1
	checkSize(mulAdd(int64(spaces), lines, int64(len(s))))
}

// printfWidths returns the sum of the widths and precisions in a printf
// format, the padding the format can add, or math.MaxInt64 when a width or
// precision comes from an argument.
func printfWidths(format string) int64 {
	var total int64
directives:
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		for i++; i < len(format); i++ {
			c := format[i]
			switch {
			case c == '*':
				return math.MaxInt64
			case c >= '0' && c <= '9':
				j := i
				for j < len(format) && format[j] >= '0' && format[j] <= '9' {
					j++
				}
				n, err := strconv.ParseInt(format[i:j], 10, 64)
				if err != nil {
					return math.MaxInt64
				}
				total = mulAdd(1, total, n)
				i = j - 1
			case strings.IndexByte("+-# .[]", c) >= 0:
			default:
				// The verb ends the directive; %% prints a percent sign.
				continue directives
			}
		}
	}
	return total
}

// renderBudget counts the bytes that the function calls of one render
// return.
type renderBudget struct {
	used int64
}

// bound wraps a template function so that it fails when an argument or its
// result exceeds dryRunMaxRenderBytes, or when the results of the render's
// calls exceed dryRunMaxRenderTotal.
func (b *renderBudget) bound(f interface{}) interface{} {
	fv := reflect.ValueOf(f)
	ft := fv.Type()
	return reflect.MakeFunc(ft, func(args []reflect.Value) []reflect.Value {
		var in int64
		for _, a := range args {
			in += valueSize(a, dryRunMaxRenderBytes-in)
			checkSize(in)
		}
		var out []reflect.Value
		if ft.IsVariadic() {
			out = fv.CallSlice(args)
		} else {
			out = fv.Call(args)
		}
		if len(out) == 2 && !out[1].IsNil() {
			return out
		}
		n := valueSize(out[0], dryRunMaxRenderBytes)
		checkSize(n)
		if b.used += n; b.used > dryRunMaxRenderTotal {
			panic(errDryRunRenderBudget)
		}
		return out
	}).Interface()
}

// valueSize estimates the memory that v refers to, counting every reference
// to a shared value again. It stops counting once the size exceeds limit.
func valueSize(v reflect.Value, limit int64) int64 {
	s := sizer{limit: limit}
	s.add(v, 0)
	return s.n
}

type sizer struct {
	n, limit int64
}

func (s *sizer) add(v reflect.Value, depth int) {
	if s.n > s.limit || !v.IsValid() {
		return
	}
	if depth > dryRunMaxValueDepth {
		s.n = math.MaxInt64
		return
	}
	switch v.Kind() {
	case reflect.String:
		s.n += int64(v.Len())
	case reflect.Slice, reflect.Array:
		elem := v.Type().Elem()
		s.n = mulAdd(int64(v.Len()), int64(elem.Size()), s.n)
		if holdsReferences(elem.Kind()) {
			for i := 0; i < v.Len() && s.n <= s.limit; i++ {
				s.add(v.Index(i), depth+1)
			}
		}
	case reflect.Map:
		s.n = mulAdd(int64(v.Len()), int64(v.Type().Key().Size()+v.Type().Elem().Size()), s.n)
		for it := v.MapRange(); it.Next() && s.n <= s.limit; {
			s.add(it.Key(), depth+1)
			s.add(it.Value(), depth+1)
		}
	case reflect.Interface, reflect.Pointer:
		if !v.IsNil() {
			s.add(v.Elem(), depth+1)
		}
	case reflect.Struct:
		// Unexported fields hold the internals of a type, such as the
		// location of a time.Time, which the template cannot change.
		s.n += int64(v.Type().Size())
		for i := 0; i < v.NumField() && s.n <= s.limit; i++ {
			if v.Type().Field(i).IsExported() && holdsReferences(v.Field(i).Kind()) {
				s.add(v.Field(i), depth+1)
			}
		}
	default:
		s.n += int64(v.Type().Size())
	}
}

func holdsReferences(k reflect.Kind) bool {
	switch k {
	case reflect.String, reflect.Slice, reflect.Array, reflect.Map, reflect.Interface, reflect.Pointer, reflect.Struct:
		return true
	}
	return false
}

// limitedBuffer fails the write that would grow it past max bytes, which
// stops the template execution.
type limitedBuffer struct {
	bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, errDryRunRenderTooLarge
	}
	return b.Buffer.Write(p)
}
