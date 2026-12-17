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

package subscription

import (
	"bytes"
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/wso2/fhir-server/internal/searchparam"
)

func testRegistry() *searchparam.Registry {
	r := searchparam.NewRegistry()
	for _, d := range []searchparam.Definition{
		{ResourceType: "Observation", ParamName: "status", ParamType: "token"},
		{ResourceType: "Observation", ParamName: "code", ParamType: "token"},
		{ResourceType: "Observation", ParamName: "category", ParamType: "token"},
		{ResourceType: "Observation", ParamName: "subject", ParamType: "reference", Targets: []string{"Patient", "Group"}},
		{ResourceType: "Observation", ParamName: "date", ParamType: "date"},
		{ResourceType: "Observation", ParamName: "value-quantity", ParamType: "quantity"},
		{ResourceType: "Observation", ParamName: "code-value-quantity", ParamType: "composite"},
		{ResourceType: "Patient", ParamName: "name", ParamType: "string"},
		{ResourceType: "Patient", ParamName: "gender", ParamType: "token"},
		{ResourceType: "Patient", ParamName: "organization", ParamType: "reference", Targets: []string{"Organization"}},
		{ResourceType: "Organization", ParamName: "name", ParamType: "string"},
		{ResourceType: "Provenance", ParamName: "target", ParamType: "reference"},
		{ResourceType: "Observation", ParamName: "patient", ParamType: "reference", Targets: []string{"Group", "Patient"}},
		{ResourceType: "Provenance", ParamName: "agent", ParamType: "reference"},
	} {
		r.Upsert(d)
	}
	return r
}

func mustParse(t testing.TB, reg *searchparam.Registry, criteria string) Criteria {
	t.Helper()
	c, err := ParseCriteria(criteria, reg)
	if err != nil {
		t.Fatalf("ParseCriteria(%q): %v", criteria, err)
	}
	return c
}

func TestParseCriteria(t *testing.T) {
	reg := testRegistry()
	c := mustParse(t, reg, "Observation?code=b,a&date=ge2020-01-01&date=le2021-01-01&status:not=final&subject:Patient.name=x&_has:Provenance:target:agent=y&_format=json")
	if c.ResourceType != "Observation" {
		t.Fatalf("resource type = %q", c.ResourceType)
	}
	if got := c.Preds["code"]; !reflect.DeepEqual(got.Terms, []Term{{Clauses: [][]string{{"a", "b"}}}}) || got.Hashable {
		t.Errorf("code = %+v, want one OR clause [a b], not hashable", got)
	}
	if got := c.Preds["date"]; !reflect.DeepEqual(got.Terms, []Term{{Clauses: [][]string{{"ge2020-01-01"}, {"le2021-01-01"}}}}) {
		t.Errorf("date = %+v, want two AND clauses", got)
	}
	if got := c.Preds["status"]; len(got.Terms) != 1 || got.Terms[0].Modifier != "not" || got.Hashable {
		t.Errorf("status = %+v, want modifier not, not hashable", got)
	}
	if _, ok := c.Preds["subject:Patient.name"]; !ok || c.Types["subject:Patient.name"] != "reference" {
		t.Errorf("chain not kept as its own reference level: %+v", c.Types)
	}
	if _, ok := c.Preds["_has:Provenance:target:agent"]; !ok {
		t.Errorf("_has not kept as its own level")
	}
	if _, ok := c.Preds["_format"]; ok {
		t.Errorf("_format should be ignored")
	}
	if !mustParse(t, reg, "Observation?status=final").Preds["status"].Hashable {
		t.Errorf("single exact token should be hashable")
	}
	// Comma always splits OR values (parity with store/search.go combinedExists).
	if got := mustParse(t, reg, `Patient?name=a\,b`).Preds["name"].Terms[0].Clauses; !reflect.DeepEqual(got, [][]string{{`a\`, "b"}}) {
		t.Errorf("comma split: %v", got)
	}
	// One param with two modifiers is one compound predicate on one level.
	mixed := mustParse(t, reg, "Observation?code=a&code:not=b").Preds["code"]
	if want := []Term{{Clauses: [][]string{{"a"}}}, {Modifier: "not", Clauses: [][]string{{"b"}}}}; !reflect.DeepEqual(mixed.Terms, want) || mixed.Hashable {
		t.Errorf("code=a&code:not=b = %+v, want terms %+v", mixed, want)
	}
	// Query decoding matches HTTP url.ParseQuery: '+' is space, %2B is '+', %3B is ';'.
	q := mustParse(t, reg, "Observation?date=ge2020-01-01T00:00:00%2B10:00&code=a%3Bb&subject=https://example.org/fhir/Patient/1/_history/2&status=%20final%20")
	if got := q.Preds["date"].Terms[0].Clauses[0][0]; got != "ge2020-01-01T00:00:00+10:00" {
		t.Errorf("date = %q, want %%2B decoded to '+'", got)
	}
	if got := q.Preds["code"].Terms[0].Clauses[0][0]; got != "a;b" {
		t.Errorf("code = %q, want 'a;b'", got)
	}
	if got := q.Preds["subject"].Terms[0].Clauses[0][0]; got != "Patient/1" {
		t.Errorf("subject = %q, want normalized Patient/1", got)
	}
	if got := q.Preds["status"].Terms[0].Clauses[0][0]; got != "final" {
		t.Errorf("status = %q, want trimmed 'final'", got)
	}
	if got := mustParse(t, reg, "Patient?name=de+Souza").Preds["name"].Terms[0].Clauses[0][0]; got != "de Souza" {
		t.Errorf("name = %q, want '+' decoded as space", got)
	}
}

func TestParseCriteriaValidModifiersAndChains(t *testing.T) {
	reg := testRegistry()
	for _, c := range []string{
		"Observation?code:not=x", "Observation?code:text=x", "Observation?code:missing=true",
		"Observation?subject:Patient=Patient/1", "Observation?subject:identifier=a|b",
		"Patient?name:exact=x", "Patient?name:contains=x",
		"Observation?subject:Patient.organization.name=x", "Observation?subject:Patient.name:exact=x",
		"Patient?_has:Observation:subject:code=x",
		// search infers patient -> Patient even with two targets
		"Observation?patient.name=x",
	} {
		mustParse(t, reg, c)
	}
}

func TestParseCriteriaErrors(t *testing.T) {
	reg := testRegistry()
	for _, c := range []string{"", "?status=final", "Nope?status=final", "Observation?nope=1", "Observation?code=%zz", "Observation?code=a;b",
		// modifiers R4 does not define for the type
		"Observation?code:bogus=x", "Observation?code:exact=x", "Observation?date:not=2020", "Patient?name:not=x",
		// empty values
		"Observation?code=", "Observation?code=%20", "Observation?code=a,,b", "Observation?code:missing=maybe",
		// chains and _has naming params or targets that do not exist
		"Observation?subject:Patient.foo=x", "Observation?subject:Organization.name=x", "Observation?subject.name=x",
		"Observation?status.name=x", "Observation?subject:Patient.organization.foo=x",
		// a type modifier outside the param's targets
		"Observation?subject:Medication=123",
		"Observation?_has:Provenance:target:foo=x", "Observation?_has:Provenance:nope:agent=x", "Observation?_has:Nope:target:agent=x",
		"Observation?_has:Provenance=x",
		// reverse-chain forms the SQL fallback cannot evaluate
		"Observation?_has:Provenance:target:agent:identifier=urn:example|A1",
		"Observation?_has:Provenance:target:_has:Observation:subject:code=x"} {
		if _, err := ParseCriteria(c, reg); err == nil {
			t.Errorf("ParseCriteria(%q): want error", c)
		}
	}
}

func TestOrder(t *testing.T) {
	reg := testRegistry()
	tr := New("Observation")
	tr.Put("1", mustParse(t, reg, "Observation?code=a&status=final&date=ge2020&subject=Patient/1"))
	tr.Put("2", mustParse(t, reg, "Observation?code=b&status=final&code-value-quantity=x$1"))
	tr.Put("3", mustParse(t, reg, "Observation?code=c"))
	var got []string
	for _, l := range tr.Levels {
		got = append(got, l.Key)
	}
	// tokens by distinct count (status 1 < code 3), then reference, date, composite last.
	want := []string{"status", "code", "subject", "date", "code-value-quantity"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("levels = %v, want %v", got, want)
	}
}

// TestCollapse checks the Section 5 rule: no node is left with only a * edge.
func TestCollapse(t *testing.T) {
	reg := testRegistry()
	tr := New("Observation")
	tr.Put("a", mustParse(t, reg, "Observation?code=x&date=ge2020"))
	tr.Put("b", mustParse(t, reg, "Observation?code=x&subject=Patient/1"))
	tr.Put("c", mustParse(t, reg, "Observation?status=final"))
	checkInvariants(t, tr)
	// code=x node: b goes to subject, a skips subject straight to date.
	if tr.Levels[tr.Root.Level].Key != "code" {
		t.Fatalf("root should test code, got %s", tr.Levels[tr.Root.Level].Key)
	}
	x := tr.Root.Eq[mustParse(t, reg, "Observation?code=x").Preds["code"].EqKey("code", "token")]
	if x == nil || tr.Levels[x.Level].Key != "subject" || x.Star == nil || tr.Levels[x.Star.Level].Key != "date" {
		t.Fatalf("unexpected shape under code=x: %+v", x)
	}
	tr.Remove("b")
	checkInvariants(t, tr)
	x = tr.Root.Eq[mustParse(t, reg, "Observation?code=x").Preds["code"].EqKey("code", "token")]
	if x == nil || tr.Levels[x.Level].Key != "date" {
		t.Fatalf("subject node should be collapsed away after removing b: %+v", x)
	}
}

func checkInvariants(t *testing.T, tr *Tree) {
	t.Helper()
	leaf := len(tr.Levels)
	var walk func(n *Node, min int)
	walk = func(n *Node, min int) {
		if n == nil {
			return
		}
		if n.Level < min || n.Level > leaf {
			t.Fatalf("node level %d outside [%d,%d]", n.Level, min, leaf)
		}
		if n.Level == leaf {
			if len(n.Subs) == 0 || n.Star != nil || len(n.Eq)+len(n.Scan) != 0 {
				t.Fatalf("bad leaf %+v", n)
			}
			return
		}
		if len(n.Eq)+len(n.Scan) == 0 {
			t.Fatalf("node at level %d has only a * edge", n.Level)
		}
		for _, c := range n.Eq {
			walk(c, n.Level+1)
		}
		for _, c := range n.Scan {
			walk(c, n.Level+1)
		}
		walk(n.Star, n.Level+1)
	}
	walk(tr.Root, 0)
}

// TestIncrementalMatchesRebuild drives random puts and removes and checks the
// incrementally maintained tree is identical to one built from scratch.
func TestIncrementalMatchesRebuild(t *testing.T) {
	reg := testRegistry()
	rng := rand.New(rand.NewSource(1))
	tr := New("Observation")
	for i := 0; i < 2000; i++ {
		id := fmt.Sprint(rng.Intn(60))
		if rng.Intn(3) == 0 {
			tr.Remove(id)
		} else {
			tr.Put(id, mustParse(t, reg, randomCriteria(rng)))
		}
		checkInvariants(t, tr)
		fresh := New("Observation")
		fresh.Subs = tr.Subs
		fresh.Levels = fresh.Order()
		fresh.rebuild()
		a, _ := MarshalProto(tr)
		b, _ := MarshalProto(fresh)
		if !bytes.Equal(a, b) {
			t.Fatalf("step %d: incremental tree differs from rebuild", i)
		}
	}
}

func randomCriteria(rng *rand.Rand) string {
	parts := []string{}
	add := func(p string, vals ...string) {
		if rng.Intn(2) == 0 {
			parts = append(parts, p+"="+vals[rng.Intn(len(vals))])
		}
	}
	add("status", "final", "amended", "final,amended")
	add("code", "a", "b", "c", "d", "e")
	add("category", "vital", "lab")
	add("subject", "Patient/1", "Patient/2", "Patient/3")
	add("date", "ge2020", "lt2021", "2020-05")
	add("value-quantity", "gt5", "le10")
	add("status:not", "cancelled")
	q := ""
	for i, p := range parts {
		if i > 0 {
			q += "&"
		}
		q += p
	}
	if containsParam(parts, "status=") && containsParam(parts, "status:not=") {
		q = "status:not=cancelled"
	}
	return "Observation?" + q
}

func containsParam(parts []string, prefix string) bool {
	for _, p := range parts {
		if len(p) >= len(prefix) && p[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

func TestCodecRoundTrip(t *testing.T) {
	reg := testRegistry()
	rng := rand.New(rand.NewSource(2))
	tr := New("Observation")
	for i := 0; i < 200; i++ {
		tr.Put(fmt.Sprint(i), mustParse(t, reg, randomCriteria(rng)))
	}
	want, err := MarshalProto(tr)
	if err != nil {
		t.Fatal(err)
	}
	p, err := UnmarshalProto("Observation", want)
	if err != nil {
		t.Fatal(err)
	}
	s, err := MarshalJSONBase64(tr)
	if err != nil {
		t.Fatal(err)
	}
	j, err := UnmarshalJSONBase64("Observation", s)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]*Tree{"proto": p, "json": j} {
		b, _ := MarshalProto(got)
		if !bytes.Equal(b, want) {
			t.Errorf("%s round trip changed the tree", name)
		}
		checkInvariants(t, got)
	}
	// A decoded tree must accept further incremental writes.
	p.Put("new", mustParse(t, reg, "Observation?code=zz"))
	p.Remove("0")
	checkInvariants(t, p)
}
