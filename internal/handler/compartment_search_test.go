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

package handler_test

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/wso2/fhir-server/internal/store"
)

// chartObs is one Observation in a patient chart. subject and performer are
// reference strings ("Patient/p1"); empty means that element is absent.
type chartObs struct {
	id        string
	subject   string
	performer string
	status    string
}

func (o chartObs) reference(param string) string {
	switch param {
	case "subject":
		return o.subject
	case "performer":
		return o.performer
	default:
		return ""
	}
}

// chartMatches applies caller parameters (AND) and, when set, the compartment
// reference disjunction (OR). It honors Page/PageSize the way SQL LIMIT/OFFSET
// does, so a handler that asks for the first 1000 rows cannot see row 1001.
func chartMatches(o chartObs, sp store.SearchParams) bool {
	for key, values := range sp.Params {
		if strings.HasPrefix(key, "_") || len(values) == 0 {
			continue
		}
		switch key {
		case "subject", "performer":
			if !stringIn(values, o.reference(key)) {
				return false
			}
		case "status":
			if !stringIn(values, o.status) {
				return false
			}
		default:
			return false
		}
	}
	if len(sp.ReferenceAny) > 0 {
		for _, name := range sp.ReferenceAny {
			if name != "" && o.reference(name) == sp.ReferenceTarget {
				return true
			}
		}
		return false
	}
	_, subject := sp.Params["subject"]
	_, performer := sp.Params["performer"]
	return subject || performer
}

func pageChart(obs []chartObs, sp store.SearchParams) store.SearchResult {
	matched := make([]chartObs, 0, len(obs))
	for _, o := range obs {
		if chartMatches(o, sp) {
			matched = append(matched, o)
		}
	}
	// Stable id order so page 51 is a specific row.
	sort.Slice(matched, func(i, j int) bool { return matched[i].id < matched[j].id })
	page := sp.Page
	if page <= 0 {
		page = 1
	}
	size := sp.PageSize
	if size <= 0 {
		size = 20
	}
	start := (page - 1) * size
	if start > len(matched) {
		start = len(matched)
	}
	end := start + size
	if end > len(matched) {
		end = len(matched)
	}
	entries := make([]map[string]any, 0, end-start)
	for _, o := range matched[start:end] {
		entries = append(entries, map[string]any{
			"resourceType": "Observation",
			"id":           o.id,
			"status":       o.status,
		})
	}
	return store.SearchResult{Total: len(matched), Entries: entries, PageSize: size}
}

func stringIn(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func chartStore(t *testing.T, obs []chartObs) (*mockStore, *[]store.SearchParams) {
	t.Helper()
	var calls []store.SearchParams
	ms := &mockStore{
		searchFn: func(_ context.Context, sp store.SearchParams) (store.SearchResult, error) {
			calls = append(calls, sp)
			return pageChart(obs, sp), nil
		},
	}
	return ms, &calls
}

func assertOneCompartmentSearch(t *testing.T, calls []store.SearchParams, page, pageSize int, target string, params []string) {
	t.Helper()
	if len(calls) != 1 {
		t.Fatalf("compartment search issued %d store searches, want 1", len(calls))
	}
	sp := calls[0]
	if sp.ResourceType != "Observation" {
		t.Errorf("resource type %q, want Observation", sp.ResourceType)
	}
	if sp.Page != page || sp.PageSize != pageSize {
		t.Errorf("page=%d size=%d, want page %d size %d", sp.Page, sp.PageSize, page, pageSize)
	}
	if sp.ReferenceTarget != target {
		t.Errorf("reference target %q, want %q", sp.ReferenceTarget, target)
	}
	if len(sp.ReferenceAny) != len(params) {
		t.Fatalf("reference params %v, want %v", sp.ReferenceAny, params)
	}
	for i, p := range params {
		if sp.ReferenceAny[i] != p {
			t.Errorf("reference params %v, want %v", sp.ReferenceAny, params)
			break
		}
	}
}

func bundleTotal(t *testing.T, body map[string]any) int {
	t.Helper()
	total, ok := body["total"].(float64)
	if !ok {
		t.Fatalf("bundle total = %#v, want a number", body["total"])
	}
	return int(total)
}

func bundleIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, _ := body["entry"].([]any)
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		entry, _ := item.(map[string]any)
		res, _ := entry["resource"].(map[string]any)
		id, _ := res["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// TestCompartmentSearch_PagePastFirstThousand is the chart that used to vanish.
// 1001 Observations, page size 20: page 51 is the last row, and Bundle.total
// is 1001. A handler that fetches 1000 per reference parameter and paginates
// that slice returns an empty page and a total of 1000.
func TestCompartmentSearch_PagePastFirstThousand(t *testing.T) {
	const n = 1001
	obs := make([]chartObs, n)
	for i := 1; i <= n; i++ {
		obs[i-1] = chartObs{
			id:      obsID(i),
			subject: "Patient/p1",
			status:  "final",
		}
	}
	ms, calls := chartStore(t, obs)
	w := do(t, newRouter(ms), http.MethodGet, "/fhir/r4/Patient/p1/Observation?_count=20&_page=51", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if got := bundleTotal(t, body); got != n {
		t.Errorf("total = %d, want %d", got, n)
	}
	ids := bundleIDs(t, body)
	if len(ids) != 1 || ids[0] != obsID(n) {
		t.Fatalf("page 51 ids = %v, want [%s]", ids, obsID(n))
	}
	assertOneCompartmentSearch(t, *calls, 51, 20, "Patient/p1", []string{"subject", "performer"})
}

// TestCompartmentSearch_DedupAndPerformerOnly counts a resource that is both
// the subject and the performer once, and still returns a resource that
// matches only the later compartment parameter.
func TestCompartmentSearch_DedupAndPerformerOnly(t *testing.T) {
	obs := []chartObs{
		{id: "both", subject: "Patient/p1", performer: "Patient/p1", status: "final"},
		{id: "performer-only", performer: "Patient/p1", status: "final"},
		{id: "someone-else", subject: "Patient/p2", status: "final"},
	}
	ms, calls := chartStore(t, obs)
	w := do(t, newRouter(ms), http.MethodGet, "/fhir/r4/Patient/p1/Observation", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if got := bundleTotal(t, body); got != 2 {
		t.Errorf("total = %d, want 2 (the overlapping observation counted once)", got)
	}
	ids := bundleIDs(t, body)
	if len(ids) != 2 || !stringIn(ids, "both") || !stringIn(ids, "performer-only") || stringIn(ids, "someone-else") {
		t.Fatalf("ids = %v, want both and performer-only", ids)
	}
	seen := map[string]int{}
	for _, id := range ids {
		seen[id]++
	}
	if seen["both"] != 1 {
		t.Errorf("overlapping observation appears %d times, want 1", seen["both"])
	}
	assertOneCompartmentSearch(t, *calls, 1, 20, "Patient/p1", []string{"subject", "performer"})
}

// TestCompartmentSearch_ANDsCallerParams applies a caller parameter on top of
// compartment membership. status=final must not return the preliminary row.
func TestCompartmentSearch_ANDsCallerParams(t *testing.T) {
	obs := []chartObs{
		{id: "final", subject: "Patient/p1", status: "final"},
		{id: "preliminary", subject: "Patient/p1", status: "preliminary"},
	}
	ms, calls := chartStore(t, obs)
	w := do(t, newRouter(ms), http.MethodGet, "/fhir/r4/Patient/p1/Observation?status=final", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if got := bundleTotal(t, body); got != 1 {
		t.Errorf("total = %d, want 1", got)
	}
	ids := bundleIDs(t, body)
	if len(ids) != 1 || ids[0] != "final" {
		t.Fatalf("ids = %v, want [final]", ids)
	}
	assertOneCompartmentSearch(t, *calls, 1, 20, "Patient/p1", []string{"subject", "performer"})
	if len(*calls) == 1 && !stringIn((*calls)[0].Params["status"], "final") {
		t.Errorf("caller status param was not forwarded: %#v", (*calls)[0].Params)
	}
}

func TestCompartmentSearch_UnknownAndOutsideStayErrors(t *testing.T) {
	ms := &mockStore{
		searchFn: func(context.Context, store.SearchParams) (store.SearchResult, error) {
			t.Fatal("search must not run for an unknown compartment or a type outside it")
			return store.SearchResult{}, nil
		},
	}
	h := newRouter(ms)

	unknown := do(t, h, http.MethodGet, "/fhir/r4/Medication/some-id/Observation", nil)
	if unknown.Code != http.StatusNotFound {
		t.Errorf("unknown compartment type: want 404, got %d: %s", unknown.Code, unknown.Body.String())
	}
	outside := do(t, h, http.MethodGet, "/fhir/r4/Patient/p1/Medication", nil)
	if outside.Code != http.StatusBadRequest {
		t.Errorf("type outside compartment: want 400, got %d: %s", outside.Code, outside.Body.String())
	}
}

func TestCompartmentSearch_SelfReferenceReadsOwner(t *testing.T) {
	ms := &mockStore{
		readFn: func(_ context.Context, rt, id string) (map[string]any, error) {
			return map[string]any{"resourceType": rt, "id": id}, nil
		},
		searchFn: func(context.Context, store.SearchParams) (store.SearchResult, error) {
			t.Fatal("self-reference compartment must read the owner, not search")
			return store.SearchResult{}, nil
		},
	}
	w := do(t, newRouter(ms), http.MethodGet, "/fhir/r4/Encounter/enc-1/Encounter", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	body := decodeJSON(t, w)
	if got := bundleTotal(t, body); got != 1 {
		t.Errorf("total = %d, want 1", got)
	}
	ids := bundleIDs(t, body)
	if len(ids) != 1 || ids[0] != "enc-1" {
		t.Fatalf("ids = %v, want [enc-1]", ids)
	}
}

func obsID(n int) string {
	// Zero-padded so lexicographic order matches numeric order through 1001.
	return fmt.Sprintf("obs-%04d", n)
}
