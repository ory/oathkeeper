// Copyright © 2023 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"context"
	"crypto/md5" //nolint:gosec
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/ristretto/v2"
	"github.com/pkg/errors"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/ory/fosite"
	"github.com/ory/oathkeeper/helper"
	"github.com/ory/oathkeeper/pipeline"
	"github.com/ory/oathkeeper/x/header"
	"github.com/ory/x/httpx"
	"github.com/ory/x/otelx"
)

type AuthenticatorOAuth2IntrospectionConfiguration struct {
	Scopes                      []string                                              `json:"required_scope"`
	Audience                    []string                                              `json:"target_audience"`
	Issuers                     []string                                              `json:"trusted_issuers"`
	PreAuth                     *AuthenticatorOAuth2IntrospectionPreAuthConfiguration `json:"pre_authorization"`
	ScopeStrategy               string                                                `json:"scope_strategy"`
	IntrospectionURL            string                                                `json:"introspection_url"`
	PreserveHost                bool                                                  `json:"preserve_host"`
	BearerTokenLocation         *helper.BearerTokenLocation                           `json:"token_from"`
	Prefix                      string                                                `json:"prefix"`
	IntrospectionRequestHeaders map[string]string                                     `json:"introspection_request_headers"`
	Retry                       *AuthenticatorOAuth2IntrospectionRetryConfiguration   `json:"retry"`
	Cache                       cacheConfig                                           `json:"cache"`
}

type AuthenticatorOAuth2IntrospectionPreAuthConfiguration struct {
	Enabled      bool     `json:"enabled"`
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	Audience     string   `json:"audience"`
	Scope        []string `json:"scope"`
	TokenURL     string   `json:"token_url"`
}

type AuthenticatorOAuth2IntrospectionRetryConfiguration struct {
	Timeout string `json:"max_delay"`
	MaxWait string `json:"give_up_after"`
}

type cacheConfig struct {
	Enabled bool   `json:"enabled"`
	TTL     string `json:"ttl"`
	MaxCost int    `json:"max_cost"`
}

type AuthenticatorOAuth2Introspection struct {
	d dependencies

	clientMap map[string]*http.Client
	mu        sync.RWMutex

	// cacheMu guards TokenCache and cacheTTL, which the first requests
	// authenticated with a rule set up concurrently.
	cacheMu    sync.Mutex
	TokenCache *ristretto.Cache[string, []byte]
	cacheTTL   *time.Duration
}

func NewAuthenticatorOAuth2Introspection(d dependencies) *AuthenticatorOAuth2Introspection {
	return &AuthenticatorOAuth2Introspection{d: d, clientMap: make(map[string]*http.Client)}
}

func (a *AuthenticatorOAuth2Introspection) GetID() string { return "oauth2_introspection" }

func (a *AuthenticatorOAuth2Introspection) WaitForCache() {
	if cache, _ := a.cache(); cache != nil {
		cache.Wait()
	}
}

// cache returns the token cache and its TTL.
func (a *AuthenticatorOAuth2Introspection) cache() (*ristretto.Cache[string, []byte], *time.Duration) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	return a.TokenCache, a.cacheTTL
}

type Audience []string

type AuthenticatorOAuth2IntrospectionResult struct {
	Active    bool                   `json:"active"`
	Extra     map[string]interface{} `json:"ext"`
	Subject   string                 `json:"sub,omitempty"`
	Username  string                 `json:"username"`
	Audience  Audience               `json:"aud,omitempty"`
	TokenType string                 `json:"token_type"`
	Issuer    string                 `json:"iss"`
	ClientID  string                 `json:"client_id,omitempty"`
	Scope     string                 `json:"scope,omitempty"`
	Expires   int64                  `json:"exp"`
	TokenUse  string                 `json:"token_use"`
}

func (a *Audience) UnmarshalJSON(b []byte) error {
	errUnsupportedType := errors.New("Unsupported aud type, only string or []string are allowed")

	var jsonObject interface{}
	err := json.Unmarshal(b, &jsonObject)
	if err != nil {
		return err
	}

	switch o := jsonObject.(type) {
	case string:
		*a = Audience{o}
		return nil
	case []interface{}:
		s := make(Audience, 0, len(o))
		for _, v := range o {
			value, ok := v.(string)
			if !ok {
				return errUnsupportedType
			}
			s = append(s, value)
		}
		*a = s
		return nil
	}

	return errUnsupportedType
}

func TokenCacheKey(token, endpoint string) string {
	return fmt.Sprintf("%s|%s", token, endpoint)
}

func (a *AuthenticatorOAuth2Introspection) TokenFromCache(config *AuthenticatorOAuth2IntrospectionConfiguration, token string, ss fosite.ScopeStrategy) *AuthenticatorOAuth2IntrospectionResult {
	if !config.Cache.Enabled {
		return nil
	}

	if ss == nil && len(config.Scopes) > 0 {
		return nil
	}

	key := TokenCacheKey(token, config.IntrospectionURL)
	cache, _ := a.cache()
	i, found := cache.Get(key)
	if !found {
		return nil
	}

	var v AuthenticatorOAuth2IntrospectionResult
	if err := json.Unmarshal(i, &v); err != nil {
		return nil
	}
	return &v
}

func (a *AuthenticatorOAuth2Introspection) TokenToCache(config *AuthenticatorOAuth2IntrospectionConfiguration, i *AuthenticatorOAuth2IntrospectionResult, token string, ss fosite.ScopeStrategy) {
	if !config.Cache.Enabled {
		return
	}

	if ss == nil && len(config.Scopes) > 0 {
		return
	}

	key := TokenCacheKey(token, config.IntrospectionURL)
	v, err := json.Marshal(i)
	if err != nil {
		return
	}

	cache, ttl := a.cache()
	if ttl != nil {
		cache.SetWithTTL(key, v, 1, *ttl)
	} else {
		cache.Set(key, v, 1)
	}
}

func (a *AuthenticatorOAuth2Introspection) Authenticate(r *http.Request, session *AuthenticationSession, config json.RawMessage, _ pipeline.Rule) (err error) {
	tp := trace.SpanFromContext(r.Context()).TracerProvider()
	ctx, span := tp.Tracer("oauthkeeper/pipeline/authn").Start(r.Context(), "pipeline.authn.AuthenticatorOAuth2Introspection.Authenticate")
	defer otelx.End(span, &err)
	r = r.WithContext(ctx)

	cf, client, err := a.Config(config)
	if err != nil {
		return err
	}

	token := helper.BearerTokenFromRequest(r, cf.BearerTokenLocation)
	if token == "" || !strings.HasPrefix(token, cf.Prefix) {
		return errors.WithStack(ErrAuthenticatorNotResponsible)
	}

	ss := a.d.Config().ToScopeStrategy(cf.ScopeStrategy, "authenticators.oauth2_introspection.config.scope_strategy")

	i := a.TokenFromCache(cf, token, ss)
	inCache := i != nil

	// If the token can not be found, and the scope strategy is nil, and the required scope list
	// is not empty, then we can not use the cache.
	if !inCache {
		body := url.Values{"token": {token}}
		if ss == nil {
			body.Add("scope", strings.Join(cf.Scopes, " "))
		}

		introspectReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cf.IntrospectionURL, strings.NewReader(body.Encode()))
		if err != nil {
			return errors.WithStack(err)
		}

		for key, value := range cf.IntrospectionRequestHeaders {
			introspectReq.Header.Set(key, value)
		}
		// set/override the content-type header
		introspectReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		if cf.PreserveHost {
			introspectReq.Header.Set(header.XForwardedHost, r.Host)
		}

		resp, err := client.Do(introspectReq)
		if err != nil {
			return errors.WithStack(err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode == http.StatusTooManyRequests {
			return errors.WithStack(helper.NewErrTooManyRequestsWithHeaders(resp))
		} else if resp.StatusCode != http.StatusOK {
			return errors.Errorf("Introspection returned status code %d but expected %d", resp.StatusCode, http.StatusOK)
		}

		if err := json.NewDecoder(resp.Body).Decode(&i); err != nil {
			return errors.WithStack(err)
		}
	}

	if i.TokenUse != "" && i.TokenUse != "access_token" {
		return errors.WithStack(helper.ErrForbidden().WithReason(fmt.Sprintf("Use of introspected token is not an access token but %q", i.TokenUse)))
	}

	if !i.Active {
		return errors.WithStack(helper.ErrUnauthorized().WithReason("Access token is not active"))
	}

	if i.Expires > 0 && time.Unix(i.Expires, 0).Before(time.Now()) {
		return errors.WithStack(helper.ErrUnauthorized().WithReason("Access token expired"))
	}

	for _, audience := range cf.Audience {
		if !slices.Contains(i.Audience, audience) {
			return errors.WithStack(helper.ErrForbidden().WithReason(fmt.Sprintf("Token audience is not intended for target audience %s", audience)))
		}
	}

	if len(cf.Issuers) > 0 {
		if !slices.Contains(cf.Issuers, i.Issuer) {
			return errors.WithStack(helper.ErrForbidden().WithReason("Token issuer does not match any trusted issuer"))
		}
	}

	if ss != nil {
		for _, scope := range cf.Scopes {
			if !ss(strings.Split(i.Scope, " "), scope) {
				return errors.WithStack(helper.ErrForbidden().WithReason(fmt.Sprintf("Scope %s was not granted", scope)))
			}
		}
	}

	if !inCache {
		a.TokenToCache(cf, i, token, ss)
	}

	if len(i.Extra) == 0 {
		i.Extra = map[string]interface{}{}
	}

	i.Extra["username"] = i.Username
	i.Extra["client_id"] = i.ClientID
	i.Extra["scope"] = i.Scope

	if len(i.Audience) != 0 {
		i.Extra["aud"] = i.Audience
	}

	session.Subject = i.Subject
	session.Extra = i.Extra

	return nil
}

func (a *AuthenticatorOAuth2Introspection) Validate(config json.RawMessage) error {
	if !a.d.Config().AuthenticatorIsEnabled(a.GetID()) {
		return NewErrAuthenticatorNotEnabled(a)
	}

	// Do not call Config: it adds an HTTP client to clientMap and can clear
	// the token cache and change its TTL, which requests being
	// authenticated use.
	_, err := a.parseConfig(config)
	return err
}

// parseConfig decodes and checks the configuration, failing on the values
// Config would reject, without changing the authenticator.
func (a *AuthenticatorOAuth2Introspection) parseConfig(config json.RawMessage) (*AuthenticatorOAuth2IntrospectionConfiguration, error) {
	var c AuthenticatorOAuth2IntrospectionConfiguration
	if err := a.d.Config().AuthenticatorConfig(a.GetID(), config, &c); err != nil {
		return nil, NewErrAuthenticatorMisconfigured(a, err)
	}
	if c.Retry != nil {
		for _, d := range []string{c.Retry.Timeout, c.Retry.MaxWait} {
			if d == "" {
				continue
			}
			if _, err := time.ParseDuration(d); err != nil {
				return nil, errors.WithStack(err)
			}
		}
	}
	if c.Cache.TTL != "" {
		if _, err := time.ParseDuration(c.Cache.TTL); err != nil {
			return nil, err
		}
	}
	if c.Cache.MaxCost < 0 {
		return nil, NewErrAuthenticatorMisconfigured(a, errors.New("cache.max_cost must not be negative"))
	}
	return &c, nil
}

func (a *AuthenticatorOAuth2Introspection) Config(config json.RawMessage) (*AuthenticatorOAuth2IntrospectionConfiguration, *http.Client, error) {
	pc, err := a.parseConfig(config)
	if err != nil {
		return nil, nil, err
	}
	c := *pc

	rawKey, err := json.Marshal(&c)
	if err != nil {
		return nil, nil, errors.WithStack(err)
	}

	clientKey := fmt.Sprintf("%x", md5.Sum(rawKey)) //nolint:gosec
	a.mu.RLock()
	client, ok := a.clientMap[clientKey]
	a.mu.RUnlock()

	if !ok || client == nil {
		a.d.Logger().Debug("Initializing http client")
		var rt http.RoundTripper
		if c.PreAuth != nil && c.PreAuth.Enabled {
			var ep url.Values

			if c.PreAuth.Audience != "" {
				ep = url.Values{"audience": {c.PreAuth.Audience}}
			}

			rt = (&clientcredentials.Config{
				ClientID:       c.PreAuth.ClientID,
				ClientSecret:   c.PreAuth.ClientSecret,
				Scopes:         c.PreAuth.Scope,
				EndpointParams: ep,
				TokenURL:       c.PreAuth.TokenURL,
			}).Client(context.Background()).Transport
		}

		if c.Retry == nil {
			c.Retry = &AuthenticatorOAuth2IntrospectionRetryConfiguration{Timeout: "500ms", MaxWait: "1s"}
		} else {
			if c.Retry.Timeout == "" {
				c.Retry.Timeout = "500ms"
			}
			if c.Retry.MaxWait == "" {
				c.Retry.MaxWait = "1s"
			}
		}
		duration, err := time.ParseDuration(c.Retry.Timeout)
		if err != nil {
			return nil, nil, errors.WithStack(err)
		}
		timeout := time.Millisecond * duration

		maxWait, err := time.ParseDuration(c.Retry.MaxWait)
		if err != nil {
			return nil, nil, errors.WithStack(err)
		}

		client = httpx.NewResilientClient(
			httpx.ResilientClientWithMaxRetryWait(maxWait),
			httpx.ResilientClientWithConnectionTimeout(timeout),
		).StandardClient()
		client.Transport = otelhttp.NewTransport(rt, otelhttp.WithTracerProvider(a.d.Tracer(context.Background()).Provider()))
		a.mu.Lock()
		a.clientMap[clientKey] = client
		a.mu.Unlock()
	}

	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()

	if c.Cache.TTL != "" {
		cacheTTL, err := time.ParseDuration(c.Cache.TTL)
		if err != nil {
			return nil, nil, err
		}

		// clear cache if previous ttl was longer (or none)
		if a.TokenCache != nil {
			if a.cacheTTL == nil || (a.cacheTTL != nil && a.cacheTTL.Seconds() > cacheTTL.Seconds()) {
				a.TokenCache.Clear()
			}
		}

		a.cacheTTL = &cacheTTL
	}

	if a.TokenCache == nil {
		cost := int64(c.Cache.MaxCost)
		if cost == 0 {
			cost = 100000000
		}
		a.d.Logger().Debugf("Creating cache with max cost: %d", c.Cache.MaxCost)
		cache, err := ristretto.NewCache(&ristretto.Config[string, []byte]{
			// This will hold about 1000 unique mutation responses.
			NumCounters: cost * 10,
			// Allocate a max
			MaxCost: cost,
			// This is a best-practice value.
			BufferItems: 64,
			Cost: func(value []byte) int64 {
				return 1
			},
			IgnoreInternalCost: true,
		})
		if err != nil {
			return nil, nil, err
		}

		a.TokenCache = cache
	}

	return &c, client, nil
}
