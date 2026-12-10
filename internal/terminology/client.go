// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

// Package terminology provides a lightweight client for FHIR terminology
// operations used by the repository layer (ValueSet $expand for :in/:not-in).
//
// Set FHIR_TERMINOLOGY_URL in the environment (or via config) to point at a
// running terminology server (e.g. https://tx.fhir.org/r4 for sandbox use).
// If the URL is empty, :in/:not-in searches return UnsupportedParamError.
package terminology

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// Client calls a FHIR terminology server for ValueSet expansion.
type Client struct {
	baseURL string
	http    *http.Client
	mu      sync.RWMutex
	cache   map[string]cachedExpansion
}

type cachedExpansion struct {
	codes []CodeEntry
	at    time.Time
}

// CodeEntry is one code in a ValueSet expansion.
type CodeEntry struct {
	System string
	Code   string
}

const (
	cacheTTL = 5 * time.Minute
	// maxCacheEntries bounds the expansion cache. When it is full, expired
	// entries are dropped first, then arbitrary ones.
	maxCacheEntries = 1024
	// maxErrorBody bounds how much of an error response is kept for the
	// returned error.
	maxErrorBody = 4 << 10
	// maxExpansionBody bounds the size of an $expand response.
	maxExpansionBody = 64 << 20
)

// New creates a client pointing at baseURL (the FHIR base, e.g. https://tx.fhir.org/r4).
// Returns nil if baseURL is empty.
func New(baseURL string) *Client {
	if baseURL == "" {
		return nil
	}
	return &Client{
		baseURL: baseURL,
		http:    &http.Client{Timeout: 10 * time.Second},
		cache:   make(map[string]cachedExpansion),
	}
}

// Expand returns the codes in a ValueSet identified by vsURL. Results are
// cached for cacheTTL to avoid hammering the terminology server on each search.
func (c *Client) Expand(ctx context.Context, vsURL string) ([]CodeEntry, error) {
	key := "url|" + vsURL
	if codes, ok := c.cached(key); ok {
		return codes, nil
	}

	codes, err := c.expand(ctx, vsURL)
	if err != nil {
		return nil, err
	}
	c.put(key, codes)
	return codes, nil
}

// cached returns the unexpired expansion stored under key.
func (c *Client) cached(key string) ([]CodeEntry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if e, ok := c.cache[key]; ok && time.Since(e.at) < cacheTTL {
		return e.codes, true
	}
	return nil, false
}

// put stores an expansion, keeping the cache within maxCacheEntries.
func (c *Client) put(key string, codes []CodeEntry) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.cache[key]; !ok && len(c.cache) >= maxCacheEntries {
		for k, e := range c.cache {
			if now.Sub(e.at) >= cacheTTL {
				delete(c.cache, k)
			}
		}
		for k := range c.cache {
			if len(c.cache) < maxCacheEntries {
				break
			}
			delete(c.cache, k)
		}
	}
	c.cache[key] = cachedExpansion{codes: codes, at: now}
}

// ExpandFilter expands an ad-hoc ValueSet that includes the codes from system
// selected by a filter (e.g. op="is-a" for descendants, op="generalizes" for
// ancestors of value). Used by token :below / :above. Results cached by
// (system, op, value).
func (c *Client) ExpandFilter(ctx context.Context, system, op, value string) ([]CodeEntry, error) {
	key := "filter|" + system + "|" + op + "|" + value
	if codes, ok := c.cached(key); ok {
		return codes, nil
	}

	vs := map[string]any{
		"resourceType": "ValueSet",
		"compose": map[string]any{
			"include": []any{map[string]any{
				"system": system,
				"filter": []any{map[string]any{
					"property": "concept",
					"op":       op,
					"value":    value,
				}},
			}},
		},
	}
	body, err := json.Marshal(map[string]any{
		"resourceType": "Parameters",
		"parameter":    []any{map[string]any{"name": "valueSet", "resource": vs}},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/ValueSet/$expand", bytesReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/fhir+json")
	req.Header.Set("Accept", "application/fhir+json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("terminology $expand filter %s %s %s: %w", system, op, value, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, fmt.Errorf("terminology $expand filter: HTTP %d: %s", resp.StatusCode, string(b))
	}
	codes, err := parseExpansion(resp.Body)
	if err != nil {
		return nil, err
	}
	c.put(key, codes)
	return codes, nil
}

func (c *Client) expand(ctx context.Context, vsURL string) ([]CodeEntry, error) {
	reqURL := c.baseURL + "/ValueSet/$expand?url=" + url.QueryEscape(vsURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/fhir+json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("terminology $expand %s: %w", vsURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, fmt.Errorf("terminology $expand %s: HTTP %d: %s", vsURL, resp.StatusCode, string(body))
	}

	return parseExpansion(resp.Body)
}

// parseExpansion reads a ValueSet $expand response body and returns its codes.
func parseExpansion(r io.Reader) ([]CodeEntry, error) {
	var vs map[string]any
	if err := json.NewDecoder(io.LimitReader(r, maxExpansionBody)).Decode(&vs); err != nil {
		return nil, fmt.Errorf("terminology $expand parse: %w", err)
	}
	expansion, _ := vs["expansion"].(map[string]any)
	if expansion == nil {
		return nil, fmt.Errorf("ValueSet $expand response has no expansion")
	}
	contains, _ := expansion["contains"].([]any)
	var out []CodeEntry
	for _, raw := range contains {
		c, _ := raw.(map[string]any)
		if c == nil {
			continue
		}
		system, _ := c["system"].(string)
		code, _ := c["code"].(string)
		if code != "" {
			out = append(out, CodeEntry{System: system, Code: code})
		}
	}
	return out, nil
}
