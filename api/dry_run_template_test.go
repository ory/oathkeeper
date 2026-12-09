// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Masterminds/sprig/v3"
	"github.com/stretchr/testify/assert"
)

// TestDryRunRangesMatchSprig checks that until, untilStep and seq return what
// Sprig returns for ranges that do not wrap around.
func TestDryRunRangesMatchSprig(t *testing.T) {
	f := sprig.TxtFuncMap()
	sprigUntil := f["until"].(func(int) []int)
	sprigUntilStep := f["untilStep"].(func(int, int, int) []int)
	sprigSeq := f["seq"].(func(...int) string)
	funcs := dryRunCheckedFuncs(f)
	until := funcs["until"].(func(int) []int)

	values := []int{-7, -3, -1, 0, 1, 2, 3, 5, 8}
	for _, a := range values {
		assert.Equal(t, sprigUntil(a), until(a), "until %d", a)
		assert.Equal(t, sprigSeq(a), seq(a), "seq %d", a)
		for _, b := range values {
			assert.Equal(t, sprigSeq(a, b), seq(a, b), "seq %d %d", a, b)
			for _, c := range values {
				assert.Equal(t, sprigUntilStep(a, b, c), untilStep(a, b, c), "untilStep %d %d %d", a, b, c)
				assert.Equal(t, sprigSeq(a, b, c), seq(a, b, c), "seq %d %d %d", a, b, c)
			}
		}
	}
	assert.Equal(t, sprigSeq(), seq())
	assert.Equal(t, sprigSeq(1, 2, 3, 4), seq(1, 2, 3, 4))
}

func TestDryRunPrintfMatchesFmt(t *testing.T) {
	type point struct {
		X, Y int
		name string
	}
	var nilMap map[string]int
	argSets := [][]interface{}{
		nil,
		{"x"},
		{5, "x"},
		{-5, "x", 3.14159},
		{int8(3), uint(2), "ab"},
		{"x", 2000000, nil},
		{[]int{1, 2, 3}, map[string]interface{}{"a": []string{"b"}}, point{1, 2, "p"}, &point{3, 4, "q"}},
		{nilMap, []byte("hi"), true, 'r', complex(1, 2)},
		{errors.New("boom"), struct{}{}},
	}
	formats := []string{
		"", "plain", "%%", "%", "%!", "%d", "%s|%v", "%5d|%-3s|%%", "%*s", "%-*s|%.*f", "%[2]*[1]d",
		"%[1]s %[1]q %[1]x % x %#v", "%[3]v %[1]v", "%[0]d", "%[9]d", "%[x]d", "%[1", "%[2]2d", "%[2].2d",
		"%T %p %T", "%v %v %v %v %v %v", "%+v %#v", "%08.3f|%+d|% d", "%c %U %#U", "%5v", "%.2v", "%.*d",
		"%[1]T %[1]v", "%!z %é", "%*d", "%.*s", "%1000000s", "%3[1]d", "%w",
	}
	for _, args := range argSets {
		for _, format := range formats {
			expected := fmt.Sprintf(format, args...)
			if len(expected) > dryRunMaxRenderBytes {
				assert.Panics(t, func() { dryRunPrintf(format, args...) }, "%q %#v", format, args)
				continue
			}
			assert.Equal(t, expected, dryRunPrintf(format, args...), "%q %#v", format, args)
		}
	}
}

func TestDryRunPrintfIsBounded(t *testing.T) {
	big := strings.Repeat("x", 100000)
	for name, call := range map[string]func(){
		"repeated index": func() { dryRunPrintf(strings.Repeat("%[1]s", 30000), big) },
		"literal width":  func() { dryRunPrintf("%2000000d", 1) },
		"dynamic widths": func() { dryRunPrintf("%[1]*[2]d%[1]*[2]d", 1000000, 1) },
		"padded slice":   func() { dryRunPrintf("%100v", make([]int, 20000)) },
		"padded %T arg":  func() { dryRunPrintf("%[1]T %100[1]v", make([]int, 20000)) },
		"padded empty byte slices": func() {
			dryRunPrintf("%1000000s", []interface{}{[]byte{}, []byte{}})
		},
		"padded stringers": func() {
			dryRunPrintf("%1000000s", []interface{}{errors.New(""), errors.New("")})
		},
		"extra args": func() { dryRunPrintf("", big, big, big, big, big, big, big, big, big, big, big) },
	} {
		assert.PanicsWithValue(t, errDryRunRenderTooLarge, call, name)
	}
	assert.PanicsWithValue(t, errDryRunPrintfIndexes, func() { dryRunPrintf(strings.Repeat("%[", 100000)) })

	// Within the limit.
	assert.Equal(t, "    x", dryRunPrintf("%*s", 5, "x"))
	assert.Len(t, dryRunPrintf("%[1]s%[1]s", big), 200000)
	assert.Equal(t, "string", dryRunPrintf("%T", strings.Repeat("x", 70000)))
	assert.Equal(t, "[a b c]", dryRunPrintf("%.400000s", []string{"a", "b", "c"}))
	assert.Equal(t, fmt.Sprintf(strings.Repeat("%[1", 1000), 1), dryRunPrintf(strings.Repeat("%[1", 1000), 1))
}

func TestDryRunReplaceSize(t *testing.T) {
	funcs := newDryRunTemplateFuncs()
	replace := funcs["replace"].(func(string, string, string) string)
	regexReplaceAll := funcs["regexReplaceAll"].(func(string, string, string) string)
	regexReplaceAllLiteral := funcs["regexReplaceAllLiteral"].(func(string, string, string) string)

	// Results within the limit, whatever the size of the arguments.
	assert.Len(t, replace("z", strings.Repeat("y", 2000), strings.Repeat("x", 2000)), 2000)
	assert.Len(t, replace("a", "b", strings.Repeat("a", 600000)), 600000)
	assert.Len(t, regexReplaceAll("(a)", strings.Repeat("a", 2048), "$1"), 2048)
	assert.Len(t, regexReplaceAll("a", strings.Repeat("a", 600000), "b"), 600000)
	assert.Len(t, regexReplaceAllLiteral("a", strings.Repeat("a", 400000), "$1"), 800000)
	assert.Equal(t, "aaaa", regexReplaceAll("(a)x+", "a"+strings.Repeat("x", 300000), "$1$1$1$1"))
	assert.Len(t, regexReplaceAll(strings.Repeat("(a)", 9)+"x+", strings.Repeat("a", 9)+strings.Repeat("x", 300000), "$1$2$3$4$5$6$7$8$9"), 9)
	assert.Len(t, regexReplaceAll("(a)x+", "a"+strings.Repeat("x", 300000), "$1"+strings.Repeat("$9$z", 20)), 1)
	join := funcs["join"].(func(string, interface{}) string)
	assert.Len(t, join(strings.Repeat("x", 600000), []interface{}{"a", nil, "b"}), 600002)

	for name, call := range map[string]func(){
		"replace":                func() { replace("x", strings.Repeat("y", 2000), strings.Repeat("x", 2000)) },
		"replace empty":          func() { replace("", strings.Repeat("y", 2000), strings.Repeat("x", 2000)) },
		"regexReplaceAll":        func() { regexReplaceAll("(x+)", strings.Repeat("x", 2000), strings.Repeat("$1", 600)) },
		"regexReplaceAll empty":  func() { regexReplaceAll("", strings.Repeat("x", 2000), strings.Repeat("y", 2000)) },
		"regexReplaceAllLiteral": func() { regexReplaceAllLiteral("x", strings.Repeat("x", 2000), strings.Repeat("y", 2000)) },
		"join":                   func() { join(strings.Repeat("y", 600000), []string{"a", "b", "c"}) },
	} {
		assert.PanicsWithValue(t, errDryRunRenderTooLarge, call, name)
	}
}

func TestRegexReplaceSize(t *testing.T) {
	patterns := []string{"", "a", "(a)", "(a)x+", "(?P<n>a)(b)?", "(?P<n>x)|(?P<n>a)", "x*", "^", "\\b", "(é)", "(?P<01>a)(?P<_>x)"}
	inputs := []string{"", "a", "aaa", "abab", "axxa", "é x é", "xaxbx"}
	templates := []string{
		"", "y", "$1", "${1}", "$01", "${_}", "$100000000", "$9z", "$1$1$1$1", "$$", "$", "${", "${1", "$n", "${n}z", "$10", "$01", "$2$n",
		"é$1€", "$1x", "${1}x", "$ $", "$_", "a$$1b",
	}
	for _, p := range patterns {
		re := regexp.MustCompile(p)
		for _, s := range inputs {
			for _, tpl := range templates {
				assert.Equal(t, int64(len(re.ReplaceAllString(s, tpl))), regexReplaceSize(re, s, tpl, false), "%q %q %q", p, s, tpl)
				assert.Equal(t, int64(len(re.ReplaceAllLiteralString(s, tpl))), regexReplaceSize(re, s, tpl, true), "%q %q %q literal", p, s, tpl)
			}
			// References to groups the expression lacks expand to nothing,
			// however many there are.
			many := "$1$n"
			for i := range dryRunMaxRegexRefs + 1 {
				many += "${g" + strconv.Itoa(i) + "}"
			}
			assert.Equal(t, int64(len(re.ReplaceAllString(s, many))), regexReplaceSize(re, s, many, false), "%q %q", p, s)
		}
	}

	// More distinct references to groups than are measured: the size is an
	// upper bound.
	re := regexp.MustCompile(strings.Repeat("(a)", dryRunMaxRegexRefs+1))
	s := strings.Repeat("a", 3*(dryRunMaxRegexRefs+1))
	var many string
	for i := 1; i <= dryRunMaxRegexRefs+1; i++ {
		many += "$" + strconv.Itoa(i) + "x"
	}
	assert.GreaterOrEqual(t, regexReplaceSize(re, s, many, false), int64(len(re.ReplaceAllString(s, many))))
}
