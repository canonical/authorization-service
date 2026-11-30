// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

//go:generate mockgen -build_flags=--mod=mod -package=mocks -destination=mocks/mock_repo.go github.com/canonical/authorization-service/internal/repository RuleRepository
//go:generate mockgen -build_flags=--mod=mod -package=mocks -destination=mocks/mock_rules.go . RuleMatcherInterface,TupleResolverInterface

package rules

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/canonical/authorization-service/internal/model/rules"
	"github.com/canonical/authorization-service/internal/service/rules/mocks"
)

func TestRuleMatcher_Match(t *testing.T) {
	candidates := []*rules.RuleWithTuples{
		{Id: "rule1", PathRegex: "^/users/([^/]+)$"},
		{Id: "rule2", PathRegex: "^/groups/([^/]+)$"},
		{Id: "rule3", PathRegex: "^/groups/([^/]+)/members$"},
	}

	testCases := []struct {
		name          string
		path          string
		candidates    []*rules.RuleWithTuples
		expectedRule  *rules.RuleWithTuples
		expectedError string
	}{
		{
			name:         "first rule matches",
			path:         "/users/123",
			candidates:   candidates,
			expectedRule: candidates[0],
		},
		{
			name:         "second rule matches",
			path:         "/groups/456",
			candidates:   candidates,
			expectedRule: candidates[1],
		},
		{
			name:         "third rule matches",
			path:         "/groups/456/members",
			candidates:   candidates,
			expectedRule: candidates[2],
		},
		{
			name:         "no rule matches",
			path:         "/other/path",
			candidates:   candidates,
			expectedRule: nil,
		},
		{
			name:          "invalid regex",
			path:          "/any",
			candidates:    []*rules.RuleWithTuples{{Id: "rule-invalid", PathRegex: "[invalid"}},
			expectedError: `invalid path regex "[invalid" for rule rule-invalid: error parsing regexp: missing closing ]: ` + "`" + `[invalid` + "`" + ``,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			matcher := NewRuleMatcher()
			matchedRule, err := matcher.Match(tc.candidates, tc.path)

			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Equal(t, tc.expectedError, err.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectedRule, matchedRule)
			}
		})
	}
}

func TestTupleResolver_Resolve(t *testing.T) {
	ruleWithTuples := &rules.RuleWithTuples{
		Id: "rule1",
		RuleTuples: []*rules.RuleTuple{
			{Id: "tuple1", UserResourceType: "user", Permission: "view", ObjectResourceType: "group", ObjectResourceId: "{groupId}"},
		},
	}

	ruleWithMultipleTuples := &rules.RuleWithTuples{
		Id: "rule2",
		RuleTuples: []*rules.RuleTuple{
			{Id: "tuple1", UserResourceType: "user", Permission: "view", ObjectResourceType: "team", ObjectResourceId: "{teamId}"},
			{Id: "tuple2", UserResourceType: "user", Permission: "view", ObjectResourceType: "member", ObjectResourceId: "{memberId}"},
		},
	}

	testCases := []struct {
		name          string
		userID        string
		rule          *rules.RuleWithTuples
		matches       rules.RegexMatches
		expected      []*rules.Tuple
		expectedError string
	}{
		{
			name:    "successful resolution",
			userID:  "user123",
			rule:    ruleWithTuples,
			matches: rules.RegexMatches{"groupId": "group456"},
			expected: []*rules.Tuple{
				{User: "user:user123", Relation: "view", Object: "group:group456", RuleTupleRef: "0"},
			},
		},
		{
			name:   "successful resolution with multiple capture groups",
			userID: "user123",
			rule:   ruleWithMultipleTuples,
			matches: rules.RegexMatches{
				"teamId":   "team789",
				"memberId": "member012",
			},
			expected: []*rules.Tuple{
				{User: "user:user123", Relation: "view", Object: "team:team789", RuleTupleRef: "0"},
				{User: "user:user123", Relation: "view", Object: "member:member012", RuleTupleRef: "1"},
			},
		},
		{
			name:          "rule with no tuples",
			userID:        "user123",
			rule:          &rules.RuleWithTuples{Id: "rule-no-tuples"},
			matches:       nil,
			expectedError: "rule rule-no-tuples has no tuples",
		},
		{
			name:          "failed to resolve dynamic object ID",
			userID:        "user123",
			rule:          ruleWithTuples,
			matches:       rules.RegexMatches{"wrongId": "group456"},
			expectedError: `failed to resolve dynamic object resource ID for rule rule1: capture group "groupId" not found in regex matches`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := NewTupleResolver()
			tuples, err := resolver.Resolve(tc.userID, tc.rule, tc.matches)

			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Equal(t, tc.expectedError, err.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expected, tuples)
			}
		})
	}
}

func TestExtractDynamicObjectID(t *testing.T) {
	testCases := []struct {
		name          string
		objectID      string
		matches       rules.RegexMatches
		expected      string
		expectedError string
	}{
		{
			name:     "static object ID",
			objectID: "static-id",
			matches:  nil,
			expected: "static-id",
		},
		{
			name:     "dynamic object ID with matching group",
			objectID: "{groupId}",
			matches:  rules.RegexMatches{"groupId": "group123"},
			expected: "group123",
		},
		{
			name:     "dynamic object ID picks correct group from multiple",
			objectID: "{memberId}",
			matches:  rules.RegexMatches{"teamId": "team1", "memberId": "member2"},
			expected: "member2",
		},
		{
			name:          "dynamic object ID with no matches",
			objectID:      "{groupId}",
			matches:       nil,
			expectedError: "rule requires a regex capture group but no regex matches were provided",
		},
		{
			name:          "dynamic object ID with missing group",
			objectID:      "{groupId}",
			matches:       rules.RegexMatches{"wrongId": "group123"},
			expectedError: `capture group "groupId" not found in regex matches`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := extractDynamicObjectID(tc.objectID, tc.matches)
			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Equal(t, tc.expectedError, err.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expected, result)
			}
		})
	}
}

func TestResourceMapper_Map(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockRepo := mocks.NewMockRuleRepository(ctrl)
	mockMatcher := mocks.NewMockRuleMatcherInterface(ctrl)
	mockResolver := mocks.NewMockTupleResolverInterface(ctrl)

	ctx := context.Background()
	userID := "user123"
	method := "GET"
	path := "/groups/group456"

	candidates := []*rules.RuleWithTuples{{Id: "rule1"}}
	matchedRule := candidates[0]
	resolvedTuples := []*rules.Tuple{{User: "user:user123", Relation: "view", Object: "group:group456", RuleTupleRef: "0"}}

	testCases := []struct {
		name          string
		setupMocks    func()
		expected      []client.ClientBatchCheckItem
		expectedError string
	}{
		{
			name: "successful mapping",
			setupMocks: func() {
				mockRepo.EXPECT().FindCandidates(ctx, method, path).Return(candidates, nil)
				mockMatcher.EXPECT().Match(candidates, path).Return(matchedRule, nil)
				mockMatcher.EXPECT().ExtractMatches(matchedRule.PathRegex, path).Return(rules.RegexMatches{"groupId": "group456"}, nil)
				mockResolver.EXPECT().Resolve(userID, matchedRule, rules.RegexMatches{"groupId": "group456"}).Return(resolvedTuples, nil)
			},
			expected: []client.ClientBatchCheckItem{
				{User: "user:user123", Relation: "view", Object: "group:group456", CorrelationId: "0"},
			},
		},
		{
			name: "FindCandidates fails",
			setupMocks: func() {
				mockRepo.EXPECT().FindCandidates(ctx, method, path).Return(nil, errors.New("db error"))
			},
			expectedError: "failed to find rule candidates: db error",
		},
		{
			name: "no candidates found",
			setupMocks: func() {
				mockRepo.EXPECT().FindCandidates(ctx, method, path).Return(nil, nil)
			},
			expected: nil,
		},
		{
			name: "Match fails",
			setupMocks: func() {
				mockRepo.EXPECT().FindCandidates(ctx, method, path).Return(candidates, nil)
				mockMatcher.EXPECT().Match(candidates, path).Return(nil, errors.New("match error"))
			},
			expectedError: "failed to match rule: match error",
		},
		{
			name: "no rule matched",
			setupMocks: func() {
				mockRepo.EXPECT().FindCandidates(ctx, method, path).Return(candidates, nil)
				mockMatcher.EXPECT().Match(candidates, path).Return(nil, nil)
			},
			expected: nil,
		},
		{
			name: "Resolve fails",
			setupMocks: func() {
				mockRepo.EXPECT().FindCandidates(ctx, method, path).Return(candidates, nil)
				mockMatcher.EXPECT().Match(candidates, path).Return(matchedRule, nil)
				mockMatcher.EXPECT().ExtractMatches(matchedRule.PathRegex, path).Return(nil, nil)
				mockResolver.EXPECT().Resolve(userID, matchedRule, gomock.Any()).Return(nil, errors.New("resolve error"))
			},
			expectedError: "failed to resolve tuples: resolve error",
		},
		{
			name: "extractRegexMatch fails",
			setupMocks: func() {
				mockRepo.EXPECT().FindCandidates(ctx, method, path).Return(candidates, nil)
				matchedRule.PathRegex = "[invalid"
				mockMatcher.EXPECT().Match(candidates, path).Return(matchedRule, nil)
				mockMatcher.EXPECT().ExtractMatches("[invalid", path).Return(nil, fmt.Errorf("invalid path regex %q: %w", "[invalid", errors.New("error parsing regexp: missing closing ]: `[invalid`")))
			},
			expectedError: `failed to extract regex match: invalid path regex "[invalid": error parsing regexp: missing closing ]: ` + "`" + `[invalid` + "`" + ``,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Reset regex for other tests
			matchedRule.PathRegex = ""
			tc.setupMocks()
			mapper := NewResourceMapper(mockRepo, mockMatcher, mockResolver)
			result, matched, err := mapper.Map(ctx, userID, method, path)

			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Equal(t, tc.expectedError, err.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expected, result)
				if tc.expected != nil {
					assert.Equal(t, matchedRule, matched)
				} else {
					assert.Nil(t, matched)
				}
			}
		})
	}
}

func TestExtractRegexMatches(t *testing.T) {
	testCases := []struct {
		name          string
		pathRegex     string
		path          string
		expected      rules.RegexMatches
		expectedError string
	}{
		{
			name:      "regex with named capture group",
			pathRegex: `^/groups/(?P<groupId>[^/]+)$`,
			path:      "/groups/group123",
			expected:  rules.RegexMatches{"groupId": "group123"},
		},
		{
			name:      "regex with multiple named capture groups",
			pathRegex: `^/api/teams/(?P<teamId>[^/]+)/members/(?P<memberId>[^/]+)$`,
			path:      "/api/teams/team1/members/member2",
			expected:  rules.RegexMatches{"teamId": "team1", "memberId": "member2"},
		},
		{
			name:      "regex with no named capture group",
			pathRegex: `^/groups/([^/]+)$`,
			path:      "/groups/group123",
			expected:  nil,
		},
		{
			name:      "no match",
			pathRegex: `^/users/(?P<userId>[^/]+)$`,
			path:      "/groups/group123",
			expected:  nil,
		},
		{
			name:          "invalid regex",
			pathRegex:     "[invalid",
			path:          "/any",
			expectedError: `invalid path regex "[invalid": error parsing regexp: missing closing ]: ` + "`" + `[invalid` + "`" + ``,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			matcher := NewRuleMatcher()
			result, err := matcher.ExtractMatches(tc.pathRegex, tc.path)
			if tc.expectedError != "" {
				require.Error(t, err)
				assert.Equal(t, tc.expectedError, err.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expected, result)
			}
		})
	}
}

func TestRuleMatcher_SharedCacheColdConcurrentMatchAndExtract(t *testing.T) {
	matcher := NewRuleMatcher()

	validPattern := `^/api/v1/teams/(?P<teamId>[^/]+)/members/(?P<memberId>[^/]+)$`
	invalidPattern := `[unclosed`

	var validCompiles atomic.Int32
	var invalidCompiles atomic.Int32

	matcher.cache.compile = func(pattern string) (*regexp.Regexp, error) {
		switch pattern {
		case validPattern:
			validCompiles.Add(1)
		case invalidPattern:
			invalidCompiles.Add(1)
		}
		return regexp.Compile(pattern)
	}

	validCandidates := []*rules.RuleWithTuples{
		{Id: "rule-valid", PathRegex: validPattern},
	}
	invalidCandidates := []*rules.RuleWithTuples{
		{Id: "rule-invalid", PathRegex: invalidPattern},
	}
	path := "/api/v1/teams/team-42/members/user-99"

	const workers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers * 4)

	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			matched, err := matcher.Match(validCandidates, path)
			require.NoError(t, err)
			require.Equal(t, validCandidates[0], matched)
		}()
		go func() {
			defer wg.Done()
			<-start
			matches, err := matcher.ExtractMatches(validPattern, path)
			require.NoError(t, err)
			require.Equal(t, rules.RegexMatches{"teamId": "team-42", "memberId": "user-99"}, matches)
		}()
		go func() {
			defer wg.Done()
			<-start
			matched, err := matcher.Match(invalidCandidates, path)
			require.Error(t, err)
			require.Nil(t, matched)
			assert.Contains(t, err.Error(), `invalid path regex "[unclosed" for rule rule-invalid:`)
		}()
		go func() {
			defer wg.Done()
			<-start
			matches, err := matcher.ExtractMatches(invalidPattern, path)
			require.Error(t, err)
			require.Nil(t, matches)
			assert.Contains(t, err.Error(), `invalid path regex "[unclosed":`)
		}()
	}

	close(start)
	wg.Wait()

	assert.Equal(t, int32(1), validCompiles.Load(), "valid pattern should be compiled exactly once across cold concurrent Match and ExtractMatches calls")
	assert.Equal(t, int32(1), invalidCompiles.Load(), "invalid pattern should be compiled exactly once across cold concurrent Match and ExtractMatches calls")
}

func TestRuleMatcher_SeparateInstancesAreIsolated(t *testing.T) {
	pattern := `^/groups/(?P<groupId>[^/]+)$`
	candidates := []*rules.RuleWithTuples{{Id: "rule-1", PathRegex: pattern}}

	matcherA := NewRuleMatcher()
	matcherB := NewRuleMatcher()
	require.NotSame(t, matcherA.cache, matcherB.cache)

	var compilesA, compilesB atomic.Int32
	matcherA.cache.compile = func(p string) (*regexp.Regexp, error) {
		compilesA.Add(1)
		return regexp.Compile(p)
	}
	matcherB.cache.compile = func(p string) (*regexp.Regexp, error) {
		compilesB.Add(1)
		return regexp.Compile(p)
	}

	_, err := matcherA.Match(candidates, "/groups/g1")
	require.NoError(t, err)
	assert.Equal(t, int32(1), compilesA.Load())
	assert.Equal(t, int32(0), compilesB.Load())

	_, err = matcherB.ExtractMatches(pattern, "/groups/g1")
	require.NoError(t, err)
	assert.Equal(t, int32(1), compilesA.Load())
	assert.Equal(t, int32(1), compilesB.Load())
}

type staticCandidateRepo struct {
	candidates []*rules.RuleWithTuples
}

func (r *staticCandidateRepo) FindCandidates(_ context.Context, _, _ string) ([]*rules.RuleWithTuples, error) {
	return r.candidates, nil
}

func TestResourceMapper_Map_FullPipelineSharesMatcherCache(t *testing.T) {
	candidates := []*rules.RuleWithTuples{
		{
			Id:        "rule-non-matching",
			PathRegex: `^/api/v1/other/(?P<otherId>[^/]+)$`,
			RuleTuples: []*rules.RuleTuple{
				{Id: "t0", UserResourceType: "user", Permission: "view", ObjectResourceType: "other", ObjectResourceId: "{otherId}"},
			},
		},
		{
			Id:        "rule-matching",
			PathRegex: `^/api/v1/groups/(?P<groupId>[^/]+)$`,
			RuleTuples: []*rules.RuleTuple{
				{Id: "t1", UserResourceType: "user", Permission: "view", ObjectResourceType: "group", ObjectResourceId: "{groupId}"},
				{Id: "t2", UserResourceType: "user", Permission: "access", ObjectResourceType: "service", ObjectResourceId: "groups-service"},
			},
		},
	}

	repo := &staticCandidateRepo{candidates: candidates}
	matcher := NewRuleMatcher()
	var compileCount atomic.Int32
	matcher.cache.compile = func(pattern string) (*regexp.Regexp, error) {
		compileCount.Add(1)
		return regexp.Compile(pattern)
	}
	resolver := NewTupleResolver()
	mapper := NewResourceMapper(repo, matcher, resolver)

	items, matchedRule, err := mapper.Map(context.Background(), "alice", "GET", "/api/v1/groups/eng")
	require.NoError(t, err)
	require.Equal(t, candidates[1], matchedRule)
	require.Equal(t, []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "view", Object: "group:eng", CorrelationId: "0"},
		{User: "user:alice", Relation: "access", Object: "service:groups-service", CorrelationId: "1"},
	}, items)
	// First Map call compiles the 2 candidate patterns once each; ExtractMatches reuses the second pattern from matcher.cache.
	assert.Equal(t, int32(2), compileCount.Load())

	// Second Map call reuses both cached patterns with zero additional compilations.
	items2, matchedRule2, err := mapper.Map(context.Background(), "bob", "GET", "/api/v1/groups/ops")
	require.NoError(t, err)
	require.Equal(t, candidates[1], matchedRule2)
	require.Len(t, items2, 2)
	assert.Equal(t, int32(2), compileCount.Load())
}

func BenchmarkResourceMapperMap(b *testing.B) {
	candidates := []*rules.RuleWithTuples{
		{
			Id:        "rule1",
			PathRegex: `^/api/v1/teams/(?P<teamId>[^/]+)/projects/(?P<projectId>[^/]+)$`,
			RuleTuples: []*rules.RuleTuple{
				{Id: "t1", UserResourceType: "user", Permission: "view", ObjectResourceType: "project", ObjectResourceId: "{projectId}"},
			},
		},
		{
			Id:        "rule2",
			PathRegex: `^/api/v1/teams/(?P<teamId>[^/]+)/members/(?P<memberId>[^/]+)$`,
			RuleTuples: []*rules.RuleTuple{
				{Id: "t2", UserResourceType: "user", Permission: "view", ObjectResourceType: "team", ObjectResourceId: "{teamId}"},
				{Id: "t3", UserResourceType: "user", Permission: "view", ObjectResourceType: "member", ObjectResourceId: "{memberId}"},
			},
		},
	}

	repo := &staticCandidateRepo{candidates: candidates}
	matcher := NewRuleMatcher()
	resolver := NewTupleResolver()
	mapper := NewResourceMapper(repo, matcher, resolver)
	ctx := context.Background()
	path := "/api/v1/teams/team-123/members/member-456"

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		items, matched, err := mapper.Map(ctx, "user-1", "GET", path)
		if err != nil || matched == nil || len(items) != 2 {
			b.Fatalf("unexpected result: items=%v matched=%v err=%v", items, matched, err)
		}
	}
}


