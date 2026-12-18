// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"regexp"
	"sync"
)

type regexCacheEntry struct {
	re  *regexp.Regexp
	err error
}

// regexCache is a concurrency-safe compiled-pattern cache owned by a RuleMatcher instance.
type regexCache struct {
	mu      sync.RWMutex
	entries map[string]regexCacheEntry
	compile func(string) (*regexp.Regexp, error)
}

func newRegexCache() *regexCache {
	return &regexCache{
		entries: make(map[string]regexCacheEntry),
		compile: regexp.Compile,
	}
}

func (c *regexCache) getOrCompile(pattern string) (*regexp.Regexp, error) {
	c.mu.RLock()
	entry, ok := c.entries[pattern]
	c.mu.RUnlock()
	if ok {
		return entry.re, entry.err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if entry, ok := c.entries[pattern]; ok {
		return entry.re, entry.err
	}
	if c.entries == nil {
		c.entries = make(map[string]regexCacheEntry)
	}
	compileFn := c.compile
	if compileFn == nil {
		compileFn = regexp.Compile
	}
	re, err := compileFn(pattern)
	c.entries[pattern] = regexCacheEntry{re: re, err: err}
	return re, err
}
