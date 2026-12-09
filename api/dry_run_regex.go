// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// dryRunMaxRegexRefs bounds the distinct $ references to groups of the
// expression that regexReplaceSize measures one by one, each with one more
// pass over the source; above it, the size is estimated.
const dryRunMaxRegexRefs = 32

// regexReplaceSize returns the length of re.ReplaceAllString(s, repl), or of
// re.ReplaceAllLiteralString(s, repl) when literal is set, without building
// it. It runs the regular expression once, and once more for each distinct $
// reference in repl.
func regexReplaceSize(re *regexp.Regexp, s, repl string, literal bool) int64 {
	var count, matched int64
	// ReplaceAllStringFunc visits the matches ReplaceAllString replaces;
	// returning "" keeps its result within len(s).
	re.ReplaceAllStringFunc(s, func(m string) string {
		count++
		matched += int64(len(m))
		return ""
	})
	rest := int64(len(s)) - matched
	if literal {
		return mulAdd(count, int64(len(repl)), rest)
	}

	lit, refs := parseReplacement(repl)
	// A reference to no group of the expression expands to nothing.
	for ref := range refs {
		if !referencesGroup(re, ref) {
			delete(refs, ref)
		}
	}
	if len(refs) > dryRunMaxRegexRefs {
		// Each reference expands to a capture, which is part of its match.
		var n int64
		for _, uses := range refs {
			n += uses
		}
		return mulAdd(count, lit, mulAdd(n, matched, rest))
	}
	size := mulAdd(count, lit, rest)
	for ref, uses := range refs {
		// Replacing each match with the reference alone gives the source
		// with each match replaced by its expansion, which is no longer
		// than the match.
		expanded := int64(len(re.ReplaceAllString(s, "${"+ref+"}"))) - rest
		size = mulAdd(uses, expanded, size)
	}
	return size
}

// parseReplacement follows regexp's expansion of a replacement template
// (regexp.go, expand) and returns the number of bytes it copies as they are,
// and how many times each reference appears.
func parseReplacement(template string) (lit int64, refs map[string]int64) {
	refs = map[string]int64{}
	for len(template) > 0 {
		before, after, ok := strings.Cut(template, "$")
		if !ok {
			break
		}
		lit += int64(len(before))
		template = after
		if template != "" && template[0] == '$' {
			lit++
			template = template[1:]
			continue
		}
		name, rest, ok := extractReference(template)
		if !ok {
			lit++
			continue
		}
		template = rest
		refs[name]++
	}
	return lit + int64(len(template)), refs
}

// extractReference follows regexp's extract: it returns the name of the
// reference at the start of str, $ removed, and what follows it.
func extractReference(str string) (name, rest string, ok bool) {
	if str == "" {
		return "", "", false
	}
	brace := false
	if str[0] == '{' {
		brace = true
		str = str[1:]
	}
	i := 0
	for i < len(str) {
		r, size := utf8.DecodeRuneInString(str[i:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			break
		}
		i += size
	}
	if i == 0 {
		return "", "", false
	}
	name = str[:i]
	if brace {
		if i >= len(str) || str[i] != '}' {
			return "", "", false
		}
		i++
	}
	return name, str[i:], true
}

// referencesGroup reports whether expanding the reference name can copy a
// capture of re. As in regexp's expand, a name of digits below 1e8 without a
// leading zero is a group number, and any other name is a group name.
func referencesGroup(re *regexp.Regexp, name string) bool {
	if n, err := strconv.Atoi(name); err == nil && n >= 0 && n < 1e8 && (name == "0" || name[0] != '0') {
		return n <= re.NumSubexp()
	}
	return re.SubexpIndex(name) >= 0
}
