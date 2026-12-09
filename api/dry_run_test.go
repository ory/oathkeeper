// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ory/x/configx"
	"github.com/ory/x/httprouterx"

	"github.com/ory/oathkeeper/api"
	"github.com/ory/oathkeeper/driver/configuration"
	"github.com/ory/oathkeeper/internal"
	"github.com/ory/oathkeeper/rule"
)

func newDryRunServer(t *testing.T) (*httptest.Server, rule.Repository) {
	reg := internal.NewRegistry(t, configx.WithValues(map[string]any{
		configuration.APIDryRunEnabled:                true,
		configuration.AccessRuleMatchingStrategy:      "regexp",
		configuration.AuthenticatorAnonymousIsEnabled: true,
		configuration.AuthorizerAllowIsEnabled:        true,
		configuration.AuthorizerDenyIsEnabled:         false,
		configuration.MutatorNoopIsEnabled:            true,
	}))
	require.True(t, reg.Config().APIDryRunEnabled())

	router := httprouterx.NewRouter()
	api.NewDryRunHandler(reg).SetRoutes(router)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server, reg.RuleRepository()
}

func postJSON(t *testing.T, server *httptest.Server, path, body string, dest any) int {
	res, err := server.Client().Post(server.URL+path, "application/json", strings.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	if dest != nil && res.StatusCode == http.StatusOK {
		require.NoError(t, json.NewDecoder(res.Body).Decode(dest))
	}
	return res.StatusCode
}

func rawRule(id, url string, methods ...string) string {
	if methods == nil {
		methods = []string{"GET"}
	}
	m, _ := json.Marshal(methods)
	return `{"id":"` + id + `","match":{"url":"` + url + `","methods":` + string(m) + `},` +
		`"authenticators":[{"handler":"anonymous"}],"authorizer":{"handler":"allow"},"mutators":[{"handler":"noop"}]}`
}

func TestDryRunDisabledByDefault(t *testing.T) {
	reg := internal.NewRegistry(t)
	assert.False(t, reg.Config().APIDryRunEnabled())
}

func TestDryRunValidateRules(t *testing.T) {
	server, _ := newDryRunServer(t)

	var res api.ValidateRulesResponse
	require.Equal(t, http.StatusOK, postJSON(t, server, api.DryRunValidatePath, `{"rules":[`+
		rawRule("ok", "https://example.com/<[a-z]+>")+`,`+
		rawRule("bad-pattern", "https://example.com/<[a-z>")+`,`+
		`{"id":"disabled-handler","match":{"url":"https://example.com/","methods":["GET"]},"authenticators":[{"handler":"anonymous"}],"authorizer":{"handler":"deny"},"mutators":[{"handler":"noop"}]},`+
		`{"id":"no-match","authenticators":[{"handler":"anonymous"}],"authorizer":{"handler":"allow"},"mutators":[{"handler":"noop"}]},`+
		`{"id":42},`+
		rawRule("empty-url", "", "POST")+
		`]}`, &res))

	require.Len(t, res.Rules, 6)
	assert.Equal(t, api.RuleValidation{ID: "ok", Valid: true}, res.Rules[0])

	assert.Equal(t, "bad-pattern", res.Rules[1].ID)
	assert.False(t, res.Rules[1].Valid)
	assert.Contains(t, res.Rules[1].Error, "match.url")

	assert.Equal(t, "disabled-handler", res.Rules[2].ID)
	assert.False(t, res.Rules[2].Valid)
	assert.Contains(t, res.Rules[2].Error, "deny")

	assert.False(t, res.Rules[3].Valid)
	assert.Contains(t, res.Rules[3].Error, "match is required")

	assert.False(t, res.Rules[4].Valid)
	assert.NotEmpty(t, res.Rules[4].Error)

	assert.Equal(t, api.RuleValidation{ID: "empty-url", Error: "match.url is required"}, res.Rules[5])
}

func TestDryRunMatchRules(t *testing.T) {
	server, repo := newDryRunServer(t)

	inline := `[` + rawRule("pub", "https://example.com/pub/<.*>") + `,` +
		rawRule("admin", "https://example.com/admin/<[a-z]+>") + `,` +
		rawRule("any", "https://example.com/<.*>", "POST") + `,` +
		rawRule("any-dup", "https://example.com/<.*>", "POST") + `]`

	for _, tc := range []struct {
		name, method, url string
		expected          api.MatchRulesResponse
	}{
		{
			name: "one rule", method: "GET", url: "https://example.com/admin/users?x=1",
			expected: api.MatchRulesResponse{URL: "https://example.com/admin/users", Matched: []string{"admin"}, Verdict: api.MatchVerdictOne, CaptureGroups: []string{"users"}},
		},
		{
			name: "path is cleaned like the proxy does", method: "GET", url: "https://example.com/pub/../admin/users",
			expected: api.MatchRulesResponse{URL: "https://example.com/admin/users", Matched: []string{"admin"}, Verdict: api.MatchVerdictOne, CaptureGroups: []string{"users"}},
		},
		{
			name: "path is cleaned when no rule compares URLs", method: "PATCH", url: "https://example.com/a/../b",
			expected: api.MatchRulesResponse{URL: "https://example.com/b", Matched: []string{}, Verdict: api.MatchVerdictNone},
		},
		{
			name: "no rule", method: "DELETE", url: "https://example.com/admin/users",
			expected: api.MatchRulesResponse{URL: "https://example.com/admin/users", Matched: []string{}, Verdict: api.MatchVerdictNone},
		},
		{
			name: "several rules", method: "post", url: "https://example.com/x",
			expected: api.MatchRulesResponse{URL: "https://example.com/x", Matched: []string{"any", "any-dup"}, Verdict: api.MatchVerdictMultiple},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var res api.MatchRulesResponse
			require.Equal(t, http.StatusOK, postJSON(t, server, api.DryRunMatchPath,
				`{"method":"`+tc.method+`","url":"`+tc.url+`","rules":`+inline+`}`, &res))
			assert.Equal(t, tc.expected, res)
		})
	}

	t.Run("loaded rules", func(t *testing.T) {
		var rules []rule.Rule
		require.NoError(t, json.Unmarshal([]byte(inline), &rules))
		require.NoError(t, repo.Set(t.Context(), rules))

		var res api.MatchRulesResponse
		require.Equal(t, http.StatusOK, postJSON(t, server, api.DryRunMatchPath, `{"method":"GET","url":"https://example.com/pub/a"}`, &res))
		assert.Equal(t, []string{"pub"}, res.Matched)
		assert.Equal(t, api.MatchVerdictOne, res.Verdict)
	})

	for _, body := range []string{
		`{"url":"https://example.com/"}`,
		`{"method":"GET","url":"/relative"}`,
		`{"method":"GET","url":"https://example.com/","unknown":true}`,
		`{"method":"GET","url":"https://example.com/","rules":[{"id":"no-match"}]}`,
		// A rule that fails to compile, or whose handlers fail validation, is not loaded by the proxy.
		`{"method":"GET","url":"https://example.com/","rules":[` + rawRule("bad", "https://example.com/<[a-z>") + `]}`,
		`{"method":"GET","url":"https://example.com/","rules":[` + strings.Replace(rawRule("denied", "https://example.com/<.*>"), `"allow"`, `"deny"`, 1) + `]}`,
		`{"method":"GET","url":"https://example.com/","rules":[` + rawRule("empty-url", "", "POST") + `]}`,
		`{"method":"GET","url":"https://example.com/","rules":[{"id":"no-handlers","match":{"url":"https://example.com/<.*>","methods":["GET"]}}]}`,
		`not json`,
		`{"method":"GET","url":"https://example.com/"} {"method":"POST"}`,
		`{"method":"GET","url":"https://example.com/"}` + strings.Repeat(" ", 1<<20),
	} {
		assert.Equal(t, http.StatusBadRequest, postJSON(t, server, api.DryRunMatchPath, body, nil), truncate(body))
	}
}

func TestDryRunRenderTemplate(t *testing.T) {
	server, _ := newDryRunServer(t)
	t.Setenv("DRY_RUN_TEST_SECRET", "secret")

	session := `{"subject":"alice","extra":{"org":"acme"},"match_context":{"url":"https://example.com/orgs/acme/projects/42?page=2#top","method":"GET","regexp_capture_groups":["acme","42"]}}`

	for _, tc := range []struct {
		name, template string
		expected       api.RenderTemplateResponse
	}{
		{
			name:     "session fields",
			template: `{{ .Subject }} {{ print .Extra.org }} {{ .MatchContext.URL.Path }} {{ index .MatchContext.RegexpCaptureGroups 1 }}`,
			expected: api.RenderTemplateResponse{Value: "alice acme /orgs/acme/projects/42 42"},
		},
		{
			name:     "query is kept",
			template: `{{ .MatchContext.URL.RawQuery }}|{{ .MatchContext.URL.Fragment }}`,
			expected: api.RenderTemplateResponse{Value: "page=2|"},
		},
		{
			name:     "size-taking functions within the limits",
			template: `{{ repeat 3 "ab" }} {{ len (until 5) }} {{ seq 3 }} {{ len (randAlpha 4) }}{{ indent 2 "x" }}`,
			expected: api.RenderTemplateResponse{Value: "ababab 5 1 2 3 4  x"},
		},
		{
			name:     "sprig functions",
			template: `{{ .Subject | upper }}`,
			expected: api.RenderTemplateResponse{Value: "ALICE"},
		},
		{
			name:     "ranges as sprig builds them",
			template: `{{ untilStep 5 10 ` + maxInt + ` }} {{ untilStep 0 -10 -3 }} {{ until -2 }} {{ untilStep 3 1 1 }} {{ seq 3 1 }}|{{ seq 0 2 5 }}|{{ seq 5 1 0 }}`,
			expected: api.RenderTemplateResponse{Value: "[5] [0 -3 -6 -9] [0 -1] [] 3 2 1|0 2 4|"},
		},
		{
			name:     "string functions within the limits",
			template: `{{ $l := list }}{{ range until 3 }}{{ $l = append $l "a" }}{{ end }}{{ join "," $l }} {{ replace "o" "0" "foo" }} {{ printf "%5.2f|%-3s|%%|%*s" 3.14159 "a" 3 "b" }} {{ regexReplaceAll "(o)" "foo" "[$1]" }} {{ wrapWith 2 "/" "abcd" }} {{ urlquery "a b" }}`,
			expected: api.RenderTemplateResponse{Value: "a,a,a f00  3.14|a  |%|  b f[o][o] ab/cd a+b"},
		},
		{
			name:     "session data as an argument",
			template: `{{ .Extra | toJson }}`,
			expected: api.RenderTemplateResponse{Value: `{"org":"acme"}`},
		},
		{
			name:     "missing key",
			template: `{{ .Extra.missing }}`,
			expected: api.RenderTemplateResponse{Value: "<no value>"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var res api.RenderTemplateResponse
			require.Equal(t, http.StatusOK, postJSON(t, server, api.DryRunRenderPath,
				`{"template":`+mustJSON(t, tc.template)+`,"session":`+session+`}`, &res))
			assert.Equal(t, tc.expected, res)
		})
	}

	for _, tpl := range []string{`{{ env "DRY_RUN_TEST_SECRET" }}`, `{{ expandenv "$DRY_RUN_TEST_SECRET" }}`, `{{ getHostByName "localhost" }}`} {
		t.Run("environment and network are not reachable: "+tpl, func(t *testing.T) {
			var res api.RenderTemplateResponse
			require.Equal(t, http.StatusOK, postJSON(t, server, api.DryRunRenderPath, `{"template":`+mustJSON(t, tpl)+`}`, &res))
			assert.Empty(t, res.Value)
			assert.Contains(t, res.Error, "not available in dry-run rendering")
			assert.NotContains(t, res.Error, "secret")
		})
	}

	for _, tpl := range []string{
		`{{ repeat 1073741824 "x" }}`,
		`{{ until 1000000000 }}`,
		`{{ untilStep 0 1000000000 1 }}`,
		`{{ seq -1000000000 1000000000 }}`,
		`{{ indent 1073741824 "x" }}`,
		`{{ nindent 600000 "a\nb" }}`,
		`{{ randAlpha 1073741824 }}`,
		`{{ randBytes 1073741824 }}`,
		`{{ range until 60000 }}{{ repeat 1000 "x" }}{{ end }}`,
		// Ranges whose span overflows int: the step gives about 2^17 values.
		`{{ untilStep ` + minInt + ` ` + maxInt + ` ` + strconv.Itoa(math.MaxInt>>16) + ` }}`,
		`{{ seq ` + maxInt + ` }}`,
		// Values a render keeps without writing them.
		`{{ range until 100 }}{{ $_ := repeat 1000000 "x" }}{{ end }}`,
		`{{ $l := list }}{{ range until 4096 }}{{ $l = append $l (repeat 1000000 "x") }}{{ end }}`,
		`{{ $d := dict }}{{ range $i := until 64 }}{{ $_ := set $d (toString $i) (repeat 1000000 "x") }}{{ end }}`,
		`{{ $d := dict }}{{ $_ := set $d "self" $d }}`,
		// Results that are a product of the arguments.
		`{{ join (repeat 1000 "x") (until 60000) }}`,
		`{{ replace "" (repeat 2000 "y") (repeat 2000 "x") }}`,
		`{{ regexReplaceAll "" (repeat 2000 "x") (repeat 2000 "y") }}`,
		`{{ regexReplaceAllLiteral "x" (repeat 2000 "x") (repeat 2000 "y") }}`,
		`{{ wrapWith 1 (repeat 2000 "y") (repeat 2000 "x") }}`,
		`{{ printf "%2000000d" 1 }}`,
		`{{ printf "%[1]*[2]d%[1]*[2]d" 1000000 1 }}`,
		`{{ printf (repeat 30000 "%[1]s") (repeat 100000 "x") }}`,
		`{{ printf (repeat 100000 "%[") }}`,
	} {
		t.Run("size is bounded: "+tpl, func(t *testing.T) {
			var res api.RenderTemplateResponse
			require.Equal(t, http.StatusOK, postJSON(t, server, api.DryRunRenderPath, `{"template":`+mustJSON(t, tpl)+`}`, &res))
			assert.Empty(t, res.Value)
			assert.Contains(t, res.Error, "dry-run limit")
		})
	}

	t.Run("parse error", func(t *testing.T) {
		var res api.RenderTemplateResponse
		require.Equal(t, http.StatusOK, postJSON(t, server, api.DryRunRenderPath, `{"template":"{{ .Subject "}`, &res))
		assert.NotEmpty(t, res.Error)
	})

	assert.Equal(t, http.StatusBadRequest, postJSON(t, server, api.DryRunRenderPath,
		`{"template":"x","session":{"match_context":{"url":"/relative"}}}`, nil))
}

var (
	minInt = strconv.Itoa(math.MinInt)
	maxInt = strconv.Itoa(math.MaxInt)
)

func truncate(s string) string {
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

func mustJSON(t *testing.T, v any) string {
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
