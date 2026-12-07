// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"strings"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"github.com/pkg/errors"
)

const (
	// dryRunMaxRenderBytes bounds the rendered value and every string a
	// size-taking template function may build.
	dryRunMaxRenderBytes = 1 << 20
	// dryRunMaxRenderItems bounds the lists built by until, untilStep and seq.
	dryRunMaxRenderItems = 1 << 16
)

var errDryRunRenderTooLarge = errors.Errorf("the rendered value exceeds the dry-run limit of %d bytes", dryRunMaxRenderBytes)

// dryRunTemplateFuncs replaces, for dry-run rendering only, the template
// functions that read the environment of the Oathkeeper process or the
// network, and bounds the ones whose result size is an argument. A request
// cannot make the process allocate more than these limits per call.
var dryRunTemplateFuncs = func() template.FuncMap {
	sprigFuncs := sprig.TxtFuncMap()
	repeat := sprigFuncs["repeat"].(func(int, string) string)
	until := sprigFuncs["until"].(func(int) []int)
	untilStep := sprigFuncs["untilStep"].(func(int, int, int) []int)
	seq := sprigFuncs["seq"].(func(...int) string)
	indent := sprigFuncs["indent"].(func(int, string) string)
	nindent := sprigFuncs["nindent"].(func(int, string) string)
	randBytes := sprigFuncs["randBytes"].(func(int) (string, error))

	unavailable := func(name string) func(string) (string, error) {
		return func(string) (string, error) {
			return "", errors.Errorf("%s is not available in dry-run rendering", name)
		}
	}
	boundedRand := func(name string) func(int) (string, error) {
		f := sprigFuncs[name].(func(int) string)
		return func(count int) (string, error) {
			if count > dryRunMaxRenderBytes {
				return "", errDryRunRenderTooLarge
			}
			return f(count), nil
		}
	}

	return template.FuncMap{
		"env":           unavailable("env"),
		"expandenv":     unavailable("expandenv"),
		"getHostByName": unavailable("getHostByName"),

		"repeat": func(count int, s string) (string, error) {
			if len(s) > 0 && count > dryRunMaxRenderBytes/len(s) {
				return "", errDryRunRenderTooLarge
			}
			return repeat(count, s), nil
		},
		"indent": func(spaces int, s string) (string, error) {
			if err := checkIndentSize(spaces, s); err != nil {
				return "", err
			}
			return indent(spaces, s), nil
		},
		"nindent": func(spaces int, s string) (string, error) {
			if err := checkIndentSize(spaces, s); err != nil {
				return "", err
			}
			return nindent(spaces, s), nil
		},
		"randAlphaNum": boundedRand("randAlphaNum"),
		"randAlpha":    boundedRand("randAlpha"),
		"randAscii":    boundedRand("randAscii"),
		"randNumeric":  boundedRand("randNumeric"),
		"randBytes": func(count int) (string, error) {
			if count > dryRunMaxRenderBytes {
				return "", errDryRunRenderTooLarge
			}
			return randBytes(count)
		},

		"until": func(count int) ([]int, error) {
			if err := checkListLen(0, count, 1); err != nil {
				return nil, err
			}
			return until(count), nil
		},
		"untilStep": func(start, stop, step int) ([]int, error) {
			if err := checkListLen(start, stop, step); err != nil {
				return nil, err
			}
			return untilStep(start, stop, step), nil
		},
		"seq": func(params ...int) (string, error) {
			start, end, step := 1, 0, 1
			switch len(params) {
			case 1:
				end = params[0]
			case 2:
				start, end = params[0], params[1]
			case 3:
				start, step, end = params[0], params[1], params[2]
			}
			if err := checkListLen(start, end, step); err != nil {
				return "", err
			}
			return seq(params...), nil
		},
	}
}()

// checkListLen rejects a range from start to stop that would hold more than
// dryRunMaxRenderItems values for the given step. A zero step counts as one.
func checkListLen(start, stop, step int) error {
	span := uint64(stop) - uint64(start)
	if stop < start {
		span = uint64(start) - uint64(stop)
	}
	stride := uint64(1)
	if step > 0 {
		stride = uint64(step)
	} else if step < 0 {
		stride = uint64(-step)
	}
	if span/stride >= dryRunMaxRenderItems {
		return errors.Errorf("the list exceeds the dry-run limit of %d items", dryRunMaxRenderItems)
	}
	return nil
}

func checkIndentSize(spaces int, s string) error {
	if spaces <= 0 {
		return nil
	}
	lines := strings.Count(s, "\n") + 1
	if len(s) > dryRunMaxRenderBytes || spaces > (dryRunMaxRenderBytes-len(s))/lines {
		return errDryRunRenderTooLarge
	}
	return nil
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
