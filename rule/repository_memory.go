// Copyright © 2023 Ory Corp
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"context"
	"net/http"
	"net/url"
	"sync"

	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"

	"github.com/ory/x/logrusx"
	"github.com/ory/x/otelx"
	"github.com/ory/x/pagination"

	"github.com/ory/oathkeeper/driver/configuration"
	"github.com/ory/oathkeeper/helper"
)

var _ Repository = new(RepositoryMemory)

type repositoryMemoryRegistry interface {
	RuleValidator() Validator
	logrusx.Provider
	otelx.Provider
}

type RepositoryMemory struct {
	sync.RWMutex
	rules            []Rule
	invalidRules     []Rule
	matchingStrategy configuration.MatchingStrategy
	r                repositoryMemoryRegistry
}

// MatchingStrategy returns current MatchingStrategy.
func (m *RepositoryMemory) MatchingStrategy(_ context.Context) (configuration.MatchingStrategy, error) {
	m.RLock()
	defer m.RUnlock()
	return m.matchingStrategy, nil
}

// SetMatchingStrategy updates MatchingStrategy.
func (m *RepositoryMemory) SetMatchingStrategy(_ context.Context, ms configuration.MatchingStrategy) error {
	m.Lock()
	defer m.Unlock()
	m.matchingStrategy = ms
	return nil
}

func NewRepositoryMemory(r repositoryMemoryRegistry) *RepositoryMemory {
	return &RepositoryMemory{
		r:     r,
		rules: make([]Rule, 0),
	}
}

// WithRules sets rules without validation. For testing only.
func (m *RepositoryMemory) WithRules(rules []Rule) {
	m.Lock()
	m.rules = rules
	m.Unlock()
}

func (m *RepositoryMemory) Count(_ context.Context) (int, error) {
	m.RLock()
	defer m.RUnlock()

	return len(m.rules), nil
}

func (m *RepositoryMemory) List(_ context.Context, limit, offset int) ([]Rule, error) {
	m.RLock()
	defer m.RUnlock()

	start, end := pagination.Index(limit, offset, len(m.rules))
	return m.rules[start:end], nil
}

func (m *RepositoryMemory) Get(_ context.Context, id string) (*Rule, error) {
	m.RLock()
	defer m.RUnlock()

	for _, r := range m.rules {
		if r.ID == id {
			return &r, nil
		}
	}

	return nil, errors.WithStack(helper.ErrResourceNotFound())
}

func (m *RepositoryMemory) Set(_ context.Context, rules []Rule) error {
	m.Lock()
	defer m.Unlock()

	m.rules = make([]Rule, 0, len(rules))
	m.invalidRules = make([]Rule, 0)

	for _, check := range rules {
		if err := m.r.RuleValidator().Validate(&check); err != nil {
			m.r.Logger().WithError(err).WithField("rule_id", check.ID).
				Errorf("A Rule uses a malformed configuration and all URLs matching this rule will not work. You should resolve this issue now.")
			m.invalidRules = append(m.invalidRules, check)
		} else {
			m.rules = append(m.rules, check)
		}
	}

	return nil
}

func (m *RepositoryMemory) Match(ctx context.Context, method string, u *url.URL, protocol Protocol) (_ *Rule, err error) {
	ctx, span := m.r.Tracer(ctx).Tracer().Start(ctx, "RepositoryMemory.Match")
	defer otelx.End(span, &err)

	rules, err := m.MatchAll(ctx, method, u, protocol)
	if err != nil {
		return nil, err
	}

	if len(rules) == 0 {
		return nil, errors.WithStack(helper.ErrMatchesNoRule())
	} else if len(rules) != 1 {
		return nil, errors.WithStack(helper.ErrMatchesMoreThanOneRule())
	}

	span.SetAttributes(attribute.String("matched_rule_id", rules[0].ID))
	return rules[0], nil
}

// MatchAll returns every stored rule, valid or not, that matches the request.
// Match serves a request only when this returns exactly one rule.
func (m *RepositoryMemory) MatchAll(_ context.Context, method string, u *url.URL, protocol Protocol) ([]*Rule, error) {
	if u == nil {
		return nil, errors.WithStack(errors.New("nil URL provided"))
	}

	m.Lock()
	defer m.Unlock()

	rules := make([]*Rule, 0, len(m.rules)+len(m.invalidRules))
	for k := range m.rules {
		rules = append(rules, &m.rules[k])
	}
	for k := range m.invalidRules {
		rules = append(rules, &m.invalidRules[k])
	}
	return MatchAll(rules, m.matchingStrategy, method, u, protocol)
}

// MatchAll returns the rules that match the request, in order. It stops at
// the first rule that fails to match (for example a regexp timeout).
//
// Like Rule.IsMatching, it cleans u.Path in place.
func MatchAll(rules []*Rule, strategy configuration.MatchingStrategy, method string, u *url.URL, protocol Protocol) ([]*Rule, error) {
	var matched []*Rule
	for _, r := range rules {
		if ok, err := r.IsMatching(strategy, method, u, protocol); err != nil {
			return nil, errors.WithStack(err)
		} else if ok {
			matched = append(matched, r)
		}
	}
	return matched, nil
}

func (m *RepositoryMemory) ReadyChecker(r *http.Request) error {
	c, err := m.Count(r.Context())
	if err != nil {
		return err
	}
	if c == 0 {
		return errors.WithStack(helper.ErrResourceNotFound().WithReason("No rules found."))
	}
	return nil
}
