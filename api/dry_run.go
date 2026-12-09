// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"

	"github.com/pkg/errors"

	"github.com/ory/herodot"
	"github.com/ory/x/httprouterx"
	"github.com/ory/x/httpx"

	"github.com/ory/oathkeeper/driver/configuration"
	"github.com/ory/oathkeeper/pipeline/authn"
	"github.com/ory/oathkeeper/rule"
	"github.com/ory/oathkeeper/x"
)

const (
	DryRunValidatePath = "/rules/validate"
	DryRunMatchPath    = "/rules/match"
	DryRunRenderPath   = "/templates/render"

	// Verdicts of POST /rules/match, named after what the proxy does.
	MatchVerdictOne      = "one"      // the proxy serves the request with this rule
	MatchVerdictNone     = "none"     // the proxy answers 404
	MatchVerdictMultiple = "multiple" // the proxy answers 500
	MatchVerdictError    = "error"    // a rule failed to match; the proxy answers 500

	dryRunMaxBodyBytes = 1 << 20
)

// DryRunHandler serves endpoints that run access rules and templates sent in
// the request through the same code as the proxy. They never load a rule,
// never call an authenticator, authorizer or mutator, and make no outbound
// request. They are served only when serve.api.dry_run.enabled is true.
type DryRunHandler struct {
	r dryRunHandlerRegistry
}

type dryRunHandlerRegistry interface {
	httpx.WriterProvider
	rule.Registry
}

func NewDryRunHandler(r dryRunHandlerRegistry) *DryRunHandler {
	return &DryRunHandler{r: r}
}

func (h *DryRunHandler) SetRoutes(r httprouterx.Router) {
	r.POST(DryRunValidatePath, h.validateRules)
	r.POST(DryRunMatchPath, h.matchRules)
	r.POST(DryRunRenderPath, h.renderTemplate)
}

// Validate Access Rules Request
//
// swagger:model validateRulesRequest
type ValidateRulesRequest struct {
	// Access rules, in the same format as a rules file.
	Rules []json.RawMessage `json:"rules"`
}

// Validate Access Rules Response
//
// swagger:model validateRulesResponse
type ValidateRulesResponse struct {
	Rules []RuleValidation `json:"rules"`
}

// swagger:model ruleValidation
type RuleValidation struct {
	// The rule's ID, when the rule could be decoded.
	ID string `json:"id"`
	// Whether this Oathkeeper would serve the rule.
	Valid bool `json:"valid"`
	// Why it would not.
	Error string `json:"error,omitempty"`
}

// swagger:parameters validateRules
type validateRulesParameters struct { //nolint:unused // read by the swagger generator
	// in: body
	Body ValidateRulesRequest
}

// swagger:route POST /rules/validate api validateRules
//
// # Validate Access Rules
//
// Checks access rules without loading them: each rule is decoded like a rules file, its match URL is compiled with
// the configured matching strategy, and its handlers are checked against this instance's configuration, as when
// rules are loaded. A rule that fails here is one the proxy logs as malformed.
//
// Served only when `serve.api.dry_run.enabled` is true.
//
//	Consumes:
//	- application/json
//
//	Produces:
//	- application/json
//
//	Schemes: http, https
//
//	Responses:
//	  200: validateRulesResponse
//	  400: genericError
//	  500: genericError
func (h *DryRunHandler) validateRules(w http.ResponseWriter, r *http.Request) {
	var req ValidateRulesRequest
	if err := decodeDryRunBody(w, r, &req); err != nil {
		h.r.Writer().WriteError(w, r, err)
		return
	}

	strategy, err := h.r.RuleRepository().MatchingStrategy(r.Context())
	if err != nil {
		h.r.Writer().WriteError(w, r, err)
		return
	}

	res := ValidateRulesResponse{Rules: make([]RuleValidation, 0, len(req.Rules))}
	for _, raw := range req.Rules {
		var rl rule.Rule
		if err := json.Unmarshal(raw, &rl); err != nil {
			res.Rules = append(res.Rules, RuleValidation{Error: err.Error()})
			continue
		}
		v := RuleValidation{ID: rl.ID, Valid: true}
		if err := validateRule(&rl, strategy, h.r.RuleValidator()); err != nil {
			v.Valid, v.Error = false, errorWithReason(err)
		}
		res.Rules = append(res.Rules, v)
	}

	h.r.Writer().Write(w, r, &res)
}

func validateRule(rl *rule.Rule, strategy configuration.MatchingStrategy, v rule.Validator) error {
	if rl.Match == nil {
		return errors.New("match is required")
	}
	// An empty pattern leaves the matching engines without a compiled
	// pattern, so it must not reach the probe.
	if rl.Match.GetURL() == "" {
		return errors.New("match.url is required")
	}
	// Compile the pattern: IsMatching compiles it before matching, whatever
	// the URL. The probe copies the pattern so rl keeps no compiled state.
	probe := &rule.Rule{Match: &rule.Match{URL: rl.Match.GetURL(), Methods: []string{http.MethodGet}}}
	if _, err := probe.IsMatching(strategy, http.MethodGet, &url.URL{Scheme: "http", Host: "localhost", Path: "/"}, rule.ProtocolHTTP); err != nil {
		return errors.Wrap(err, "match.url")
	}
	return v.Validate(rl)
}

// Match Access Rules Request
//
// swagger:model matchRulesRequest
type MatchRulesRequest struct {
	// The request method.
	//
	// required: true
	Method string `json:"method"`
	// The absolute request URL, as the proxy sees it (scheme://host/path). The query takes no part in matching.
	//
	// required: true
	URL string `json:"url"`
	// Access rules to match against, in the same format as a rules file. When omitted, the loaded rules are used.
	// Each rule must pass the validation of POST /rules/validate, otherwise the request fails with 400.
	Rules []json.RawMessage `json:"rules,omitempty"`
}

// Match Access Rules Response
//
// swagger:model matchRulesResponse
type MatchRulesResponse struct {
	// The URL the rules were matched against, after the proxy's path normalisation.
	URL string `json:"url"`
	// The IDs of the matching rules, in order.
	Matched []string `json:"matched"`
	// one: exactly one rule matched, and the proxy handles the request with it; none: it answers 404; multiple: it
	// answers 500; error: a rule failed to match (for example a regular expression timeout) and it answers 500.
	// The verdict is about matching only: a loaded rule that failed validation still matches, and the proxy then
	// rejects the request when it runs the rule's handlers.
	Verdict string `json:"verdict"`
	// The rule's capture groups, as mutators see them in .MatchContext.RegexpCaptureGroups. Set when the verdict is
	// one and the matching strategy is regexp.
	CaptureGroups []string `json:"capture_groups,omitempty"`
	// Set when the verdict is error.
	Error string `json:"error,omitempty"`
}

// swagger:parameters matchRules
type matchRulesParameters struct { //nolint:unused // read by the swagger generator
	// in: body
	Body MatchRulesRequest
}

// swagger:route POST /rules/match api matchRules
//
// # Match a Request Against Access Rules
//
// Returns every rule that matches a request, using the proxy's own matcher and the configured matching strategy,
// either against the rules in the request body or against the loaded rules. No handler runs.
//
// Served only when `serve.api.dry_run.enabled` is true.
//
//	Consumes:
//	- application/json
//
//	Produces:
//	- application/json
//
//	Schemes: http, https
//
//	Responses:
//	  200: matchRulesResponse
//	  400: genericError
//	  500: genericError
func (h *DryRunHandler) matchRules(w http.ResponseWriter, r *http.Request) {
	var req MatchRulesRequest
	if err := decodeDryRunBody(w, r, &req); err != nil {
		h.r.Writer().WriteError(w, r, err)
		return
	}
	if req.Method == "" {
		h.r.Writer().WriteError(w, r, herodot.ErrBadRequest().WithReason("method is required"))
		return
	}
	u, err := parseDryRunURL(req.URL)
	if err != nil {
		h.r.Writer().WriteError(w, r, err)
		return
	}
	// The query takes no part in matching. Clean the path as Rule.IsMatching
	// does, so that the response shows it even when no rule compares URLs.
	u.RawQuery = ""
	if u.Path != "" {
		u.Path = path.Clean(u.Path)
	}

	strategy, err := h.r.RuleRepository().MatchingStrategy(r.Context())
	if err != nil {
		h.r.Writer().WriteError(w, r, err)
		return
	}

	var matched []*rule.Rule
	if req.Rules == nil {
		matched, err = h.r.RuleRepository().MatchAll(r.Context(), req.Method, u, rule.ProtocolHTTP)
	} else {
		rules := make([]*rule.Rule, len(req.Rules))
		for i, raw := range req.Rules {
			rules[i] = new(rule.Rule)
			if err := json.Unmarshal(raw, rules[i]); err != nil {
				h.r.Writer().WriteError(w, r, herodot.ErrBadRequest().WithReasonf("rules[%d]: %s", i, err))
				return
			}
			// The proxy does not load a rule that fails validation, so
			// such a rule must not get the verdict one.
			if err := validateRule(rules[i], strategy, h.r.RuleValidator()); err != nil {
				h.r.Writer().WriteError(w, r, herodot.ErrBadRequest().WithReasonf("rules[%d] (%s): %s", i, rules[i].ID, errorWithReason(err)))
				return
			}
		}
		matched, err = rule.MatchAll(rules, strategy, req.Method, u, rule.ProtocolHTTP)
	}

	res := MatchRulesResponse{URL: u.String(), Matched: []string{}}
	switch {
	case err != nil:
		res.Verdict, res.Error = MatchVerdictError, err.Error()
	case len(matched) == 0:
		res.Verdict = MatchVerdictNone
	case len(matched) == 1:
		res.Verdict = MatchVerdictOne
		if groups, err := matched[0].ExtractRegexGroups(strategy, u); err == nil {
			res.CaptureGroups = groups
		}
	default:
		res.Verdict = MatchVerdictMultiple
	}
	for _, m := range matched {
		res.Matched = append(res.Matched, m.ID)
	}

	h.r.Writer().Write(w, r, &res)
}

// Render Template Request
//
// swagger:model renderTemplateRequest
type RenderTemplateRequest struct {
	// A template as written in a header, cookie, id_token or remote_json handler configuration.
	//
	// required: true
	Template string `json:"template"`
	// The authentication session the template is executed against.
	Session RenderTemplateSession `json:"session"`
}

// swagger:model renderTemplateSession
type RenderTemplateSession struct {
	Subject      string                 `json:"subject"`
	Extra        map[string]interface{} `json:"extra"`
	Header       http.Header            `json:"header"`
	MatchContext struct {
		// Use the capture_groups returned by POST /rules/match.
		RegexpCaptureGroups []string `json:"regexp_capture_groups"`
		// Use the url returned by POST /rules/match, with the request's query if the template reads it.
		URL    string      `json:"url"`
		Method string      `json:"method"`
		Header http.Header `json:"header"`
	} `json:"match_context"`
}

// Render Template Response
//
// swagger:model renderTemplateResponse
type RenderTemplateResponse struct {
	// The rendered template.
	Value string `json:"value"`
	// Why the template failed to parse or to execute. The handler would fail the request the same way.
	Error string `json:"error,omitempty"`
}

// swagger:parameters renderTemplate
type renderTemplateParameters struct { //nolint:unused // read by the swagger generator
	// in: body
	Body RenderTemplateRequest
}

// swagger:route POST /templates/render api renderTemplate
//
// # Render a Template
//
// Executes a template against an authentication session with the template engine and functions the header, cookie,
// id_token and remote_json handlers use, except env, expandenv and getHostByName, which fail here so that the endpoint
// does not disclose the environment of the Oathkeeper process or reach the network. Every value a function takes or
// returns, and the rendered value, is limited to 1 MiB, the values the functions of one render return to 16 MiB in
// total, and the lists until, untilStep and seq build to 65536 items.
//
// These limits bound memory, not CPU time: a template that loops without producing output runs until it ends, and
// the render cannot be cancelled. Serve this API to trusted callers only, or run the dry-run endpoints on a separate
// instance with CPU limits and no proxy traffic.
//
// Served only when `serve.api.dry_run.enabled` is true.
//
//	Consumes:
//	- application/json
//
//	Produces:
//	- application/json
//
//	Schemes: http, https
//
//	Responses:
//	  200: renderTemplateResponse
//	  400: genericError
//	  500: genericError
func (h *DryRunHandler) renderTemplate(w http.ResponseWriter, r *http.Request) {
	var req RenderTemplateRequest
	if err := decodeDryRunBody(w, r, &req); err != nil {
		h.r.Writer().WriteError(w, r, err)
		return
	}

	s := req.Session
	session := &authn.AuthenticationSession{
		Subject: s.Subject,
		Extra:   s.Extra,
		Header:  s.Header,
		MatchContext: authn.MatchContext{
			RegexpCaptureGroups: s.MatchContext.RegexpCaptureGroups,
			Method:              s.MatchContext.Method,
			Header:              s.MatchContext.Header,
		},
	}
	if s.MatchContext.URL != "" {
		u, err := parseDryRunURL(s.MatchContext.URL)
		if err != nil {
			h.r.Writer().WriteError(w, r, err)
			return
		}
		session.MatchContext.URL = u
	}

	var res RenderTemplateResponse
	t, err := x.NewTemplate("dry_run").Funcs(newDryRunTemplateFuncs()).Parse(req.Template)
	if err != nil {
		res.Error = err.Error()
		h.r.Writer().Write(w, r, &res)
		return
	}
	b := limitedBuffer{max: dryRunMaxRenderBytes}
	if err := t.Execute(&b, session); err != nil {
		res.Error = err.Error()
		h.r.Writer().Write(w, r, &res)
		return
	}
	res.Value = b.String()

	h.r.Writer().Write(w, r, &res)
}

// errorWithReason appends the reason of a herodot error, which carries the
// detail (for example which handler is disabled) that Error() leaves out.
func errorWithReason(err error) string {
	var rc interface{ Reason() string }
	if errors.As(err, &rc) && rc.Reason() != "" {
		return err.Error() + ": " + rc.Reason()
	}
	return err.Error()
}

func decodeDryRunBody(w http.ResponseWriter, r *http.Request, dest interface{}) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, dryRunMaxBodyBytes))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return errors.WithStack(herodot.ErrBadRequest().WithReasonf("invalid request body: %s", err))
	}
	// Reject trailing data, which also makes the size limit apply to the whole body.
	if err := d.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.WithStack(herodot.ErrBadRequest().WithReason("invalid request body: unexpected data after the JSON value"))
	}
	return nil
}

func parseDryRunURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.WithStack(herodot.ErrBadRequest().WithReasonf("url: %s", err))
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, errors.WithStack(herodot.ErrBadRequest().WithReason(fmt.Sprintf("url %q must be absolute (scheme://host/path)", raw)))
	}
	u.Fragment, u.RawFragment = "", ""
	return u, nil
}
