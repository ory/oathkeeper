// Copyright © 2026 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package authn_test

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ory/fosite"
	"github.com/ory/x/configx"

	"github.com/ory/oathkeeper/internal"
	"github.com/ory/oathkeeper/pipeline/authn"
)

func TestOAuth2IntrospectionValidateKeepsLiveCache(t *testing.T) {
	t.Parallel()
	reg := internal.NewRegistry(t, configx.WithValues(map[string]interface{}{
		"authenticators.oauth2_introspection.enabled":                  true,
		"authenticators.oauth2_introspection.config.cache.enabled":     true,
		"authenticators.oauth2_introspection.config.introspection_url": "http://localhost:8080/",
	}))
	a := authn.NewAuthenticatorOAuth2Introspection(reg)

	config, _, err := a.Config(json.RawMessage(`{"cache":{"ttl":"1h"}}`))
	require.NoError(t, err)
	a.TokenToCache(config, &authn.AuthenticatorOAuth2IntrospectionResult{Active: true}, "token", fosite.WildcardScopeStrategy)
	a.WaitForCache()

	// A shorter TTL makes Config clear the cache; Validate must not.
	require.NoError(t, a.Validate(json.RawMessage(`{"cache":{"ttl":"1m"}}`)))
	assert.NotNil(t, a.TokenFromCache(config, "token", fosite.WildcardScopeStrategy))

	for _, cfg := range []string{
		`{"cache":{"ttl":"forever"}}`,
		`{"cache":{"max_cost":-1}}`,
		`{"retry":{"max_delay":"soon"}}`,
		`{"retry":{"give_up_after":"later"}}`,
	} {
		assert.Error(t, a.Validate(json.RawMessage(cfg)), cfg)
		_, _, err := a.Config(json.RawMessage(cfg))
		assert.Error(t, err, cfg)
	}
}

func TestOAuth2ClientCredentialsCacheConfig(t *testing.T) {
	t.Parallel()
	reg := internal.NewRegistry(t, configx.WithValues(map[string]interface{}{
		"authenticators.oauth2_client_credentials.enabled":          true,
		"authenticators.oauth2_client_credentials.config.token_url": "http://localhost:8080/oauth2/token",
	}))
	a := authn.NewAuthenticatorOAuth2ClientCredentials(reg)

	t.Run("negative max_tokens is rejected", func(t *testing.T) {
		assert.Error(t, a.Validate(json.RawMessage(`{"cache":{"max_tokens":-1}}`)))
		require.NoError(t, a.Validate(json.RawMessage(`{"cache":{"max_tokens":0}}`)))
	})

	t.Run("concurrent first requests share one cache", func(t *testing.T) {
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := a.Config(nil)
				assert.NoError(t, err)
			}()
		}
		wg.Wait()
		assert.NotNil(t, a.TokenCache)
	})
}

func TestOAuth2IntrospectionConcurrentFirstRequests(t *testing.T) {
	t.Parallel()
	reg := internal.NewRegistry(t, configx.WithValues(map[string]interface{}{
		"authenticators.oauth2_introspection.enabled":                  true,
		"authenticators.oauth2_introspection.config.cache.enabled":     true,
		"authenticators.oauth2_introspection.config.introspection_url": "http://localhost:8080/",
	}))
	a := authn.NewAuthenticatorOAuth2Introspection(reg)

	// Run with -race: the first requests set up the cache concurrently.
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			config, _, err := a.Config(json.RawMessage(`{"cache":{"ttl":"1h"}}`))
			if !assert.NoError(t, err) {
				return
			}
			a.TokenToCache(config, &authn.AuthenticatorOAuth2IntrospectionResult{Active: true}, "token", fosite.WildcardScopeStrategy)
			a.TokenFromCache(config, "token", fosite.WildcardScopeStrategy)
		}()
	}
	wg.Wait()
	assert.NotNil(t, a.TokenCache)
}
