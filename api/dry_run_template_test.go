// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api

import (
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

func TestPrintfWidths(t *testing.T) {
	for format, expected := range map[string]int64{
		"plain":                  0,
		"%d %s %%":               0,
		"%5d|%-10s":              15,
		"%8.3f":                  11,
		"%[2]*[1]d":              1<<63 - 1,
		"%*d":                    1<<63 - 1,
		"%99999999999999999999d": 1<<63 - 1,
	} {
		assert.Equal(t, expected, printfWidths(format), format)
	}
}
