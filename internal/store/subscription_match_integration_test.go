//go:build integration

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

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wso2/fhir-server/internal/handler"
	"github.com/wso2/fhir-server/internal/index"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
	"github.com/wso2/fhir-server/internal/terminology"
	"github.com/wso2/fhir-server/internal/testutil"
)

func loadStoredTree(t *testing.T, pool *pgxpool.Pool, tenantID, resourceType string) *subscription.Tree {
	t.Helper()
	var raw []byte
	err := pool.QueryRow(context.Background(),
		`SELECT tree FROM subscription_trees WHERE tenant_id = $1 AND resource_type = $2`,
		tenantID, resourceType).Scan(&raw)
	if err != nil {
		t.Fatalf("load stored tree %s/%s: %v", tenantID, resourceType, err)
	}
	tr, err := subscription.UnmarshalProto(resourceType, raw)
	if err != nil {
		t.Fatalf("unmarshal stored tree %s/%s: %v", tenantID, resourceType, err)
	}
	return tr
}

func loadMatchEvent(t *testing.T, pool *pgxpool.Pool, tenantID, resourceType, resourceID string) subscription.MatchEvent {
	t.Helper()
	var raw []byte
	var versionID int64
	var lastUpdated time.Time
	err := pool.QueryRow(context.Background(),
		`SELECT resource_json, version_id, last_updated FROM resources
		 WHERE tenant_id = $1 AND resource_type = $2 AND fhir_id = $3`,
		tenantID, resourceType, resourceID,
	).Scan(&raw, &versionID, &lastUpdated)
	if err != nil {
		t.Fatalf("load stored resource %s/%s: %v", resourceType, resourceID, err)
	}
	return subscription.MatchEvent{
		Tenant:       tenantID,
		ResourceType: resourceType,
		ID:           resourceID,
		VersionID:    versionID,
		Op:           subscription.OpCreate,
		Resource:     json.RawMessage(raw),
		LastUpdated:  lastUpdated,
	}
}

func mustCreate(t *testing.T, ctx context.Context, s *store.Store, rt string, body map[string]any) string {
	t.Helper()
	res, err := s.Create(ctx, rt, body)
	if err != nil {
		t.Fatalf("Create %s: %v", rt, err)
	}
	return res["id"].(string)
}

// httpSearchMatchesResource sends criteria verbatim to the real HTTP FHIR
// router with &_id=<resourceID> (without going through subscription.ParseCriteria)
// and reports whether the resource is returned and the HTTP status code.
func httpSearchMatchesResource(t *testing.T, router http.Handler, tenantID, criteria, resourceID string) (hit bool, status int) {
	t.Helper()
	rt, rawQuery, hasQ := strings.Cut(strings.TrimSpace(criteria), "?")
	base := "/fhir/r4/" + rt
	if tenantID != "" && tenantID != "default" {
		base = "/t/" + tenantID + base
	}
	// Pre-existing Store.Search bug: _list overwrites _id when both are present,
	// so for _list queries without _id, fetch the list results and check membership.
	var target string
	hasList := hasQ && (strings.HasPrefix(rawQuery, "_list=") || strings.Contains(rawQuery, "&_list="))
	if hasList {
		target = base + "?" + rawQuery + "&_count=500"
	} else if hasQ && rawQuery != "" {
		target = base + "?" + rawQuery + "&_id=" + url.QueryEscape(resourceID) + "&_total=accurate"
	} else {
		target = base + "?_id=" + url.QueryEscape(resourceID) + "&_total=accurate"
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return false, rec.Code
	}
	var bundle struct {
		Entry []struct {
			Resource struct {
				ID string `json:"id"`
			} `json:"resource"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bundle); err != nil {
		t.Fatalf("decode HTTP search response for %q: %v\nbody: %s", target, err, rec.Body.String())
	}
	for _, e := range bundle.Entry {
		if e.Resource.ID == resourceID {
			return true, rec.Code
		}
	}
	return false, rec.Code
}

// TestSubscriptionMatchEquivalence loads a varied set of FHIR resources and a
// wide suite of subscriptions spanning all parameter types, modifiers,
// comparators, composites, multi-level criteria, and fallback predicates, and
// asserts that for every resource Tree.Match(...) equals the exact set of
// subscriptions returned by raw HTTP GET requests against the real router.
func TestSubscriptionMatchEquivalence(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg, subscriptionsEnabled)
	ext := index.New(reg)
	router := handler.NewRouter(s, pool, reg, "http://example.org/fhir/r4", nil)

	const tenantID = "equiv-tenant"
	ctx := tenant.WithTenant(context.Background(), tenantID)

	// ── Organizations ────────────────────────────────────────────────────────
	org1 := mustCreate(t, ctx, s, "Organization", map[string]any{
		"id":   "org-1",
		"name": "Massachusetts General Hospital",
	})
	org2 := mustCreate(t, ctx, s, "Organization", map[string]any{
		"id":   "org-2",
		"name": "50%_Clinics & Care",
	})

	// ── Patients ─────────────────────────────────────────────────────────────
	// Note: Patient.name search is broken server-wide by a pre-existing extractor
	// bug (asString formats HumanName with %v), so positive string checks use
	// family and given.
	pat1 := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id":       "pat-1",
		"language": "en",
		"meta": map[string]any{
			"profile": []any{"http://hl7.org/fhir/us/core/StructureDefinition/us-core-patient"},
			"source":  "http://ehr.example.org/clinic-a",
			"tag":     []any{map[string]any{"system": "http://example.org/tags", "code": "vip", "display": "VIP Patient"}},
			"security": []any{map[string]any{
				"system": "http://terminology.hl7.org/CodeSystem/v3-Confidentiality",
				"code":   "R",
			}},
		},
		"active": true,
		"name": []any{
			map[string]any{"family": "Smith", "given": []any{"John", "Robert"}},
		},
		"gender":    "male",
		"birthDate": "1980-05-15",
		"identifier": []any{map[string]any{
			"system": "http://hosp.org/mrn",
			"value":  "MRN-1001",
			"type": map[string]any{
				"coding": []any{map[string]any{
					"system": "http://terminology.hl7.org/CodeSystem/v2-0203",
					"code":   "MR",
				}},
			},
		}},
		"managingOrganization": map[string]any{"reference": "Organization/" + org1},
	})
	pat2 := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id":       "pat-2",
		"language": "fr",
		"active":   true,
		"name": []any{
			map[string]any{"family": "de Souza", "given": []any{"Jane", "Smith"}},
		},
		"gender":    "female",
		"birthDate": "1992-11-03",
		"identifier": []any{
			map[string]any{"system": "http://hosp.org/mrn", "value": "MRN-1002"},
			// Pipe inside code: exercises A1 token Eq key collision guard.
			map[string]any{"system": "urn:other", "value": "urn:test|demo"},
		},
		"managingOrganization": map[string]any{"reference": "Organization/" + org2},
	})
	pat3 := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id":                   "pat-3",
		"name":                 []any{map[string]any{"family": "García", "given": []any{"Carlos"}}},
		"gender":               "male",
		"birthDate":            "1975-06",
		"managingOrganization": map[string]any{"reference": "Organization/" + org1},
	})
	pat4 := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id":        "pat-4",
		"name":      []any{map[string]any{"family": "O'Brien-Smith", "given": []any{"Mary"}}},
		"gender":    "female",
		"birthDate": "2000",
	})
	pat5 := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id": "pat-5",
	})
	pat6 := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id":        "pat-6",
		"name":      []any{map[string]any{"family": "50%_Test", "given": []any{"Wild_Card"}}},
		"gender":    "unknown",
		"birthDate": "1980-05-15",
	})
	patients := []string{pat1, pat2, pat3, pat4, pat5, pat6}

	// ── Encounters ───────────────────────────────────────────────────────────
	enc1 := mustCreate(t, ctx, s, "Encounter", map[string]any{
		"id":      "enc-1",
		"status":  "finished",
		"class":   map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB"},
		"subject": map[string]any{"reference": "Patient/" + pat1},
		"period":  map[string]any{"start": "2020-06-01", "end": "2020-06-30"},
	})
	enc2 := mustCreate(t, ctx, s, "Encounter", map[string]any{
		"id":      "enc-2",
		"status":  "in-progress",
		"class":   map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "IMP"},
		"subject": map[string]any{"reference": "Patient/" + pat2},
		"period":  map[string]any{"start": "2020-06-15T10:00:00Z"},
	})
	enc3 := mustCreate(t, ctx, s, "Encounter", map[string]any{
		"id":      "enc-3",
		"status":  "cancelled",
		"class":   map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB"},
		"subject": map[string]any{"reference": "Patient/" + pat1},
		"period":  map[string]any{"start": "2020-06-15T08:00:00Z", "end": "2020-06-15T09:30:00Z"},
	})
	enc4 := mustCreate(t, ctx, s, "Encounter", map[string]any{
		"id":     "enc-4",
		"status": "finished",
		"class":  map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB"},
		"subject": map[string]any{
			"identifier": map[string]any{"system": "http://hosp.org/mrn", "value": "MRN-1001"},
		},
	})
	encounters := []string{enc1, enc2, enc3, enc4}

	// ── Observations ─────────────────────────────────────────────────────────
	obs1 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":       "obs-1",
		"language": "en",
		"meta": map[string]any{
			"profile": []any{"http://hl7.org/fhir/us/core/StructureDefinition/us-core-blood-pressure"},
			"source":  "http://ehr.example.org/vitals/bed-1",
			"tag":     []any{map[string]any{"system": "http://example.org/tags", "code": "critical"}},
		},
		"status": "final",
		"category": []any{map[string]any{
			"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/observation-category", "code": "vital-signs"}},
		}},
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6", "display": "Systolic blood pressure"}},
		},
		"subject":           map[string]any{"reference": "Patient/" + pat1},
		"encounter":         map[string]any{"reference": "Encounter/" + enc1},
		"effectiveDateTime": "2020-06-15T12:00:00Z",
		"valueQuantity":     map[string]any{"value": 145.0, "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
		"identifier": []any{map[string]any{
			"system": "http://lab.example.org/obs",
			"value":  "OBS-1",
			"type": map[string]any{
				"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v2-0203", "code": "FILL"}},
			},
		}},
	})
	obs2 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-2",
		"status": "final",
		"category": []any{map[string]any{
			"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/observation-category", "code": "laboratory"}},
		}},
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "2339-0", "display": "Glucose [Mass/volume] in Blood"}},
		},
		"subject":           map[string]any{"reference": "Patient/" + pat1},
		"effectiveDateTime": "2020-06-15T12:00:00.500Z",
		"valueQuantity":     map[string]any{"value": 65.0, "system": "http://unitsofmeasure.org", "code": "mg/dL"},
	})
	obs3 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-3",
		"status": "preliminary",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "1975-2", "display": "Bilirubin.total"}},
		},
		"subject":           map[string]any{"reference": "https://example.org/fhir/Patient/" + pat2},
		"effectiveDateTime": "2020-06-14T23:59:59Z",
		"valueQuantity":     map[string]any{"value": 0.0, "system": "http://unitsofmeasure.org", "code": "mg/dL"},
	})
	obs4 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-4",
		"status": "amended",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "85354-9", "display": "Blood pressure panel"}},
		},
		"subject":         map[string]any{"reference": "Patient/" + pat2},
		"effectivePeriod": map[string]any{"start": "2020-06-10", "end": "2020-06-20"},
		"component": []any{
			map[string]any{
				"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6"}}},
				"valueQuantity": map[string]any{"value": 155.0, "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
			},
			map[string]any{
				"code":          map[string]any{"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8462-4"}}},
				"valueQuantity": map[string]any{"value": 82.0, "system": "http://unitsofmeasure.org", "code": "mm[Hg]"},
			},
		},
	})
	obs5 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-5",
		"status": "cancelled",
		"code": map[string]any{
			"coding": []any{
				map[string]any{"system": "http://loinc.org", "code": "2339-0", "display": "Glucose"},
				map[string]any{"system": "http://snomed.info/sct", "code": "33747003", "display": "Glucose measurement"},
			},
		},
		"subject":           map[string]any{"reference": "Patient/" + pat3},
		"effectiveDateTime": "2020-06-16T00:00:00Z",
		"valueString":       "Elevated 50%_high",
	})
	obs6 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-6",
		"status": "entered-in-error",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8480-6"}},
		},
		"subject":           map[string]any{"reference": "Patient/" + pat4},
		"effectiveDateTime": "2020-06-15T14:30:00Z",
		"valueQuantity":     map[string]any{"value": -5.25, "system": "http://unitsofmeasure.org", "code": "degC"},
	})
	obs7 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-7",
		"status": "final",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "29463-7", "display": "Body Weight"}},
		},
		"subject": map[string]any{
			"reference":  "Patient/" + pat1 + "/_history/1",
			"identifier": map[string]any{"system": "http://hosp.org/mrn", "value": "MRN-1001"},
		},
		"effectiveDateTime": "2021-03-14T13:00:00.1234567+05:30",
		"valueQuantity":     map[string]any{"value": 70.5, "system": "http://unitsofmeasure.org", "code": "kg"},
	})
	obs8 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-8",
		"status": "final",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "8867-4", "display": "Heart rate"}},
		},
	})
	obs9 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-9",
		"status": "final",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "urn:test", "code": "demo"}},
		},
		"subject":           map[string]any{"reference": "Patient/" + pat5},
		"effectiveDateTime": "2021-01-01T00:00:00Z",
		// Exercises A2 6-dp DECIMAL(20,6) rounding boundary.
		"valueQuantity": map[string]any{"value": 0.00012450001245000123, "system": "http://unitsofmeasure.org", "code": "mg/dL"},
	})
	obs10 := mustCreate(t, ctx, s, "Observation", map[string]any{
		"id":     "obs-10",
		"status": "final",
		"code": map[string]any{
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "72166-2", "display": "Tobacco smoking status"}},
		},
		"subject": map[string]any{"reference": "Patient/" + pat1},
		"valueCodeableConcept": map[string]any{
			"coding": []any{map[string]any{"system": "http://snomed.info/sct", "code": "266919005"}},
		},
	})
	observations := []string{obs1, obs2, obs3, obs4, obs5, obs6, obs7, obs8, obs9, obs10}
	obs7LastUpdated := loadMatchEvent(t, pool, tenantID, "Observation", obs7).LastUpdated.UTC()

	// ── CarePlan (canonical reference with '|version') ───────────────────────
	care1 := mustCreate(t, ctx, s, "CarePlan", map[string]any{
		"id":                    "canon-1",
		"status":                "active",
		"intent":                "plan",
		"subject":               map[string]any{"reference": "Patient/" + pat1},
		"instantiatesCanonical": []any{"https://example.org/PlanDefinition/plan|2.1"},
	})
	carePlans := []string{care1}

	// ── RiskAssessments (number param: probability) ──────────────────────────
	ra1 := mustCreate(t, ctx, s, "RiskAssessment", map[string]any{
		"id":         "ra-1",
		"status":     "final",
		"subject":    map[string]any{"reference": "Patient/" + pat1},
		"prediction": []any{map[string]any{"probabilityDecimal": 0.0}},
	})
	ra2 := mustCreate(t, ctx, s, "RiskAssessment", map[string]any{
		"id":         "ra-2",
		"status":     "final",
		"subject":    map[string]any{"reference": "Patient/" + pat1},
		"prediction": []any{map[string]any{"probabilityDecimal": 65.0}},
	})
	ra3 := mustCreate(t, ctx, s, "RiskAssessment", map[string]any{
		"id":         "ra-3",
		"status":     "final",
		"subject":    map[string]any{"reference": "Patient/" + pat2},
		"prediction": []any{map[string]any{"probabilityDecimal": 0.42}},
	})
	ra4 := mustCreate(t, ctx, s, "RiskAssessment", map[string]any{
		"id":      "ra-4",
		"status":  "preliminary",
		"subject": map[string]any{"reference": "Patient/" + pat2},
	})
	ra5 := mustCreate(t, ctx, s, "RiskAssessment", map[string]any{
		"id":         "ra-5",
		"status":     "final",
		"subject":    map[string]any{"reference": "Patient/" + pat2},
		"prediction": []any{map[string]any{"probabilityDecimal": 0.00012450001245000123}},
	})
	riskAssessments := []string{ra1, ra2, ra3, ra4, ra5}

	// ── ValueSets (uri param: url) ───────────────────────────────────────────
	vs1 := mustCreate(t, ctx, s, "ValueSet", map[string]any{
		"id":     "vs-1",
		"status": "active",
		"url":    "http://example.org/fhir/ValueSet/vitals",
	})
	vs2 := mustCreate(t, ctx, s, "ValueSet", map[string]any{
		"id":     "vs-2",
		"status": "active",
		"url":    "http://example.org/fhir/ValueSet/vitals/bp",
	})
	vs3 := mustCreate(t, ctx, s, "ValueSet", map[string]any{
		"id":     "vs-3",
		"status": "draft",
	})
	valueSets := []string{vs1, vs2, vs3}

	// ── List (for _list fallback) ────────────────────────────────────────────
	list1 := mustCreate(t, ctx, s, "List", map[string]any{
		"id":     "list-1",
		"status": "current",
		"mode":   "working",
		"entry": []any{
			map[string]any{"item": map[string]any{"reference": "Patient/" + pat1}},
			map[string]any{"item": map[string]any{"reference": "Patient/" + pat3}},
			map[string]any{"item": map[string]any{"reference": "Observation/" + obs1}},
			map[string]any{"item": map[string]any{"reference": "Observation/" + obs4}},
		},
	})

	// ── Subscriptions across all types, modifiers, comparators, fallbacks ────
	nowYear := time.Now().UTC().Format("2006")
	criteriaByType := map[string][]string{
		"Patient": {
			"Patient",
			// Positive string cases via family/given (prefix, exact, contains, +, %20, comma split, accents, LIKE metachars).
			"Patient?family=Sm",
			"Patient?family:exact=Smith",
			"Patient?family:contains=smith",
			"Patient?family:contains=50%25_",
			"Patient?family=de+Souza",
			"Patient?family=de%20Souza",
			"Patient?given:exact=Nobody%5C,Smith",
			"Patient?given:exact=Nobody,Smith",
			"Patient?family=GARC%C3%8D",
			"Patient?family=Garci",
			"Patient?family:contains=rc%C3%AD",
			"Patient?family:exact=Garc%C3%ADa",
			"Patient?family:exact=GARC%C3%8DA",
			"Patient?family:missing=true",
			"Patient?family:missing=false",
			"Patient?given=John&family=Smith",
			"Patient?given=John,Jane",
			// Token Eq collision (A1), whitespace trimming (A4/Opus #2), case sensitivity, multi-:not.
			"Patient?gender=male",
			"Patient?gender=Female",
			"Patient?gender=%20female%20",
			"Patient?gender=%20female%20,male",
			"Patient?gender:missing=true",
			"Patient?gender:missing=false",
			"Patient?gender:not=male,other&gender:not=unknown",
			"Patient?gender=female&gender:not=male,other",
			"Patient?gender:not=female,male&gender:not=other",
			"Patient?identifier=urn:test|demo",
			"Patient?identifier=urn:test|demo,absent",
			"Patient?identifier:not=urn:test|demo",
			"Patient?identifier=|urn:test|demo",
			"Patient?identifier=urn:other|urn:test|demo",
			"Patient?identifier=urn:other|",
			"Patient?identifier:of-type=http://terminology.hl7.org/CodeSystem/v2-0203|MR|MRN-1001",
			"Patient?identifier:of-type=MR|MRN-1001",
			// Dates, references, chains, _has, universal meta params + :missing.
			"Patient?birthdate=1980-05-15",
			"Patient?birthdate=ge1980&birthdate=le2000",
			"Patient?birthdate=lt1980-05-15",
			"Patient?birthdate=ap1975-06-15",
			"Patient?birthdate:missing=true",
			"Patient?organization=Organization/" + org1,
			"Patient?organization:missing=true",
			"Patient?organization.name=Mass",
			"Patient?organization.name=50%25_",
			"Patient?_has:Observation:subject:code=8480-6",
			"Patient?_tag=http://example.org/tags|vip",
			"Patient?_tag:missing=true",
			"Patient?_tag:missing=false",
			"Patient?_tag:text=vip",
			"Patient?_security=http://terminology.hl7.org/CodeSystem/v3-Confidentiality|R",
			"Patient?_profile=http://hl7.org/fhir/us/core/StructureDefinition/us-core-patient",
			"Patient?_profile=%20http://hl7.org/fhir/us/core/StructureDefinition/us-core-patient%20",
			"Patient?_profile:below=http://hl7.org/fhir/us/core",
			"Patient?_profile:above=http://hl7.org/fhir/us/core/StructureDefinition/us-core-patient/v2",
			"Patient?_profile:missing=true",
			"Patient?_profile:missing=false",
			"Patient?_source:below=http://ehr.example.org/",
			"Patient?_language=en",
			"Patient?_id=" + pat1 + "," + pat4,
			"Patient?_id=%20" + pat2 + "%20",
			"Patient?_id:text=" + pat1,
			"Patient?_lastUpdated=ge" + nowYear,
			"Patient?_list=" + list1,
			// Multi-level criteria combining Go levels, star skips, and a fallback chain.
			"Patient?gender=male&birthdate=ge1970&organization.name=Mass",
			"Patient?gender=male&family=Smith&_has:Observation:subject:code=8480-6",
		},
		"Encounter": {
			"Encounter?date=eq2020-06-15",
			"Encounter?date=ne2020-06-15",
			"Encounter?date=gt2020-06-15",
			"Encounter?date=lt2020-06-15",
			"Encounter?date=ge2020-06-15",
			"Encounter?date=le2020-06-15",
			"Encounter?date=sa2020-06-15",
			"Encounter?date=eb2020-06-15",
			"Encounter?date=ap2020-06-15",
			"Encounter?date:missing=true",
			"Encounter?subject:identifier=http://hosp.org/mrn|MRN-1001",
			"Encounter?subject:identifier=MRN-1001",
		},
		"Observation": {
			"Observation",
			"Observation?status=final",
			"Observation?status=Final",
			"Observation?status=final,amended",
			"Observation?status:not=cancelled,entered-in-error",
			"Observation?code=http://loinc.org|2339-0",
			"Observation?code=|2339-0",
			"Observation?code=http://snomed.info/sct|",
			"Observation?code=2339-0&code:not=http://snomed.info/sct|33747003",
			"Observation?code:text=glucose",
			"Observation?identifier:of-type=FILL|OBS-1",
			"Observation?subject=Patient/" + pat1,
			"Observation?subject=" + pat1,
			"Observation?subject=https://example.org/fhir/Patient/" + pat1,
			"Observation?subject=Patient/" + pat1 + "/_history/1",
			"Observation?subject:Patient=" + pat1,
			"Observation?subject:Group=" + pat1,
			"Observation?subject=Patient/" + pat1 + ",Patient/" + pat2,
			"Observation?subject:identifier=http://hosp.org/mrn|MRN-1001",
			"Observation?subject:missing=true",
			"Observation?date=eq2020-06-15",
			"Observation?date=ne2020-06-15",
			"Observation?date=gt2020-06-15",
			"Observation?date=lt2020-06-15",
			"Observation?date=ge2020-06-15",
			"Observation?date=le2020-06-15",
			"Observation?date=sa2020-06-15",
			"Observation?date=eb2020-06-15",
			"Observation?date=ap2020-06-15",
			"Observation?date=2020-06-15T14:30",
			"Observation?date=ge2020-06-15T12:00:00Z&date=le2020-06-15T12:00:00Z",
			// Timezone-offset dates & microsecond truncation (%2B -> '+').
			"Observation?date=2021-03-14T07:30:00.123456Z",
			"Observation?date=2021-03-14T13:00:00.123456%2B05:30",
			"Observation?date=ge2021-03-14&date=lt2022",
			"Observation?date:missing=true",
			// _lastUpdated across all comparators at microsecond resolution.
			"Observation?_lastUpdated=eq" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=ne" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=gt" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=lt" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=ge" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=le" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=sa" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=eb" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=ap" + obs7LastUpdated.Format(time.RFC3339Nano),
			"Observation?_lastUpdated=gt" + obs7LastUpdated.Add(time.Second).Format(time.RFC3339Nano),
			"Observation?_lastUpdated=lt" + obs7LastUpdated.Add(-time.Second).Format(time.RFC3339Nano),
			// Quantity & 6-dp DECIMAL(20,6) rounding parity (A2).
			"Observation?value-quantity=eq65",
			"Observation?value-quantity=ne65",
			"Observation?value-quantity=gt65",
			"Observation?value-quantity=lt65",
			"Observation?value-quantity=ge65",
			"Observation?value-quantity=le65",
			"Observation?value-quantity=sa65",
			"Observation?value-quantity=eb65",
			"Observation?value-quantity=ap65",
			"Observation?value-quantity=eq0",
			"Observation?value-quantity=lt0",
			"Observation?value-quantity=0.000124",
			"Observation?value-quantity=0.000125",
			"Observation?value-quantity=gt100|http://unitsofmeasure.org|mm[Hg]",
			"Observation?value-quantity=ge65||mg/dL",
			"Observation?value-quantity=le150|http://unitsofmeasure.org|",
			"Observation?value-quantity:missing=true",
			"Observation?value-string:contains=50%25_",
			// Materialized and non-materialized composites (all Go-decidable, A7).
			"Observation?code-value-quantity=http://loinc.org|8480-6$gt140|http://unitsofmeasure.org|mm[Hg]",
			"Observation?code-value-quantity=demo$0.000124",
			"Observation?code-value-quantity=demo$0.000125",
			"Observation?component-code-value-quantity=8480-6$gt140",
			"Observation?component-code-value-quantity=8462-4$gt140",
			"Observation?code-value-string=2339-0$Elevated",
			"Observation?code-value-concept=72166-2$266919005",
			// Chains, _filter, _list, multi-level Go + fallback.
			"Observation?subject:Patient.family=Smith",
			"Observation?subject:Patient.organization.name=Mass",
			"Observation?status=final&code=http://loinc.org|8480-6&subject:Patient.family=Smith&date=ge2020-06-01&value-quantity=gt100",
			"Observation?_filter=status%20eq%20final%20and%20value-quantity%20gt%20100",
			"Observation?_list=" + list1,
			"Observation?_list=" + list1 + "&status=final",
			"Observation?_id=" + obs2,
			"Observation?_id:text=" + obs1,
			"Observation?_tag=http://example.org/tags|critical",
			"Observation?_source:below=http://ehr.example.org/vitals",
			"Observation?_profile=http://hl7.org/fhir/us/core/StructureDefinition/us-core-blood-pressure",
		},
		"CarePlan": {
			"CarePlan?instantiates-canonical=https://example.org/PlanDefinition/plan%7C2.1",
			"CarePlan?instantiates-canonical=https://example.org/PlanDefinition/plan",
			"CarePlan?instantiates-canonical=PlanDefinition/plan%7C2.1",
		},
		"RiskAssessment": {
			"RiskAssessment?probability=eq65",
			"RiskAssessment?probability=ne65",
			"RiskAssessment?probability=gt65",
			"RiskAssessment?probability=lt65",
			"RiskAssessment?probability=ge65",
			"RiskAssessment?probability=le65",
			"RiskAssessment?probability=sa65",
			"RiskAssessment?probability=eb65",
			"RiskAssessment?probability=ap65",
			"RiskAssessment?probability=eq0",
			"RiskAssessment?probability=eq0.4",
			"RiskAssessment?probability=eq0.42",
			"RiskAssessment?probability=0.000124",
			"RiskAssessment?probability=0.000125",
			"RiskAssessment?probability=ap0.00013",
			"RiskAssessment?probability=gt0&probability=lt1",
			"RiskAssessment?probability:missing=true",
			"RiskAssessment?probability:missing=false",
		},
		"ValueSet": {
			"ValueSet?url=http://example.org/fhir/ValueSet/vitals",
			"ValueSet?url:below=http://example.org/fhir/ValueSet/vitals",
			"ValueSet?url:above=http://example.org/fhir/ValueSet/vitals/bp/sub",
			"ValueSet?url:missing=true",
			"ValueSet?url:missing=false",
		},
	}

	type subRec struct {
		id       string
		criteria string
	}
	// Only chains, _has, _filter, _list may route to DB fallback; non-materialized
	// composites (code-value-string, code-value-concept) and _id:text are Go-decidable.
	fallbackCriteria := map[string]bool{
		"Patient?organization.name=Mass":                                        true,
		"Patient?organization.name=50%25_":                                      true,
		"Patient?_has:Observation:subject:code=8480-6":                          true,
		"Patient?_list=" + list1:                                                true,
		"Patient?gender=male&birthdate=ge1970&organization.name=Mass":           true,
		"Patient?gender=male&family=Smith&_has:Observation:subject:code=8480-6": true,
		"Observation?subject:Patient.family=Smith":                              true,
		"Observation?subject:Patient.name:exact=Smith":                          true,
		"Observation?subject:Patient.organization.name=Mass":                    true,
		"Observation?status=final&code=http://loinc.org|8480-6&subject:Patient.family=Smith&date=ge2020-06-01&value-quantity=gt100": true,
		"Observation?_filter=status%20eq%20final%20and%20value-quantity%20gt%20100":                                                 true,
		"Observation?_list=" + list1:                   true,
		"Observation?_list=" + list1 + "&status=final": true,
	}
	subsByType := map[string][]subRec{}
	allowedFallbackIDs := map[string]bool{}
	for rt, crits := range criteriaByType {
		for _, crit := range crits {
			id := mustCreate(t, ctx, s, "Subscription", newSubscription("requested", crit))
			subsByType[rt] = append(subsByType[rt], subRec{id: id, criteria: crit})
			if fallbackCriteria[crit] {
				allowedFallbackIDs[id] = true
			}
		}
	}

	resourcesByType := map[string][]string{
		"Patient":        patients,
		"Encounter":      encounters,
		"Observation":    observations,
		"CarePlan":       carePlans,
		"RiskAssessment": riskAssessments,
		"ValueSet":       valueSets,
	}

	for rt, resIDs := range resourcesByType {
		tree := loadStoredTree(t, pool, tenantID, rt)
		subs := subsByType[rt]
		for _, resID := range resIDs {
			ev := loadMatchEvent(t, pool, tenantID, rt, resID)
			vals, err := subscription.ExtractEventValues(ext, ev)
			if err != nil {
				t.Fatalf("ExtractEventValues(%s/%s): %v", rt, resID, err)
			}

			realFB := s.NewSubscriptionFallback(ev)
			fbCalls := 0
			spyFB := subscription.FallbackFunc(func(ctx context.Context, ids []string) ([]string, error) {
				fbCalls++
				for _, id := range ids {
					if !allowedFallbackIDs[id] {
						t.Errorf("%s/%s: Go-decidable subscription %s unexpectedly sent to DB fallback", rt, resID, id)
					}
				}
				return realFB.Check(ctx, ids)
			})

			got, err := tree.Match(ctx, vals, spyFB)
			if err != nil {
				t.Fatalf("Match(%s/%s): %v", rt, resID, err)
			}
			if fbCalls > 1 {
				t.Errorf("%s/%s: Fallback.Check called %d times, want <= 1", rt, resID, fbCalls)
			}

			var want []string
			for _, sub := range subs {
				hit, status := httpSearchMatchesResource(t, router, tenantID, sub.criteria, resID)
				if status != http.StatusOK {
					t.Fatalf("HTTP GET for %q on %s/%s returned status %d", sub.criteria, rt, resID, status)
				}
				if hit {
					want = append(want, sub.id)
				}
			}
			sort.Strings(want)

			if len(got) == 0 && len(want) == 0 {
				continue
			}
			if !reflect.DeepEqual(got, want) {
				byID := map[string]string{}
				for _, sub := range subs {
					byID[sub.id] = sub.criteria
				}
				gotSet := map[string]bool{}
				for _, id := range got {
					gotSet[id] = true
				}
				wantSet := map[string]bool{}
				for _, id := range want {
					wantSet[id] = true
				}
				for _, id := range got {
					if !wantSet[id] {
						t.Errorf("%s/%s: FALSE POSITIVE sub %s (%s)", rt, resID, id, byID[id])
					}
				}
				for _, id := range want {
					if !gotSet[id] {
						t.Errorf("%s/%s: FALSE NEGATIVE sub %s (%s)", rt, resID, id, byID[id])
					}
				}
			}
		}
	}

	// Criteria that HTTP search rejects with 400 (e.g. unescaped '+' in a date
	// timezone offset, malformed date/number/quantity) must be rejected by
	// Subscription creation and must never match in Tree.Match.
	rejectedCriteria := []string{
		"Observation?date=2021-03-14T13:00:00.123456+05:30",
		"Observation?date=not-a-date",
		"Observation?value-quantity=not-a-number",
		"Observation?_lastUpdated=bogus",
	}
	evObs7 := loadMatchEvent(t, pool, tenantID, "Observation", obs7)
	valsObs7, err := subscription.ExtractEventValues(ext, evObs7)
	if err != nil {
		t.Fatalf("ExtractEventValues obs7: %v", err)
	}
	for _, crit := range rejectedCriteria {
		hit, status := httpSearchMatchesResource(t, router, tenantID, crit, obs7)
		if hit || status != http.StatusBadRequest {
			t.Errorf("HTTP search %q: hit=%v status=%d, want hit=false status=400", crit, hit, status)
		}
		if _, err := s.Create(ctx, "Subscription", newSubscription("requested", crit)); err == nil {
			t.Errorf("Create Subscription(%q): expected error for search-rejected criteria", crit)
		}
		// Even if parsed directly into a Tree (bypassing Store validation), Match must never match.
		if parsed, err := subscription.ParseCriteria(crit, reg); err == nil {
			tr := subscription.New("Observation")
			tr.Put("rejected", parsed)
			matched, err := tr.Match(ctx, valsObs7, nil)
			if err != nil || len(matched) != 0 {
				t.Errorf("Tree.Match(%q) = %v, %v; want empty (search rejects)", crit, matched, err)
			}
		}
	}
}

// TestSubscriptionFallbackTerminologyErrors verifies that terminology :in and
// :below match when the terminology server is healthy, propagate transient
// TerminologyError (HTTP 503) so the event is redelivered rather than silently
// dropped, and skip cleanly when no terminology server is configured.
func TestSubscriptionFallbackTerminologyErrors(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	ctx := tenant.WithTenant(context.Background(), "default")
	ext := index.New(reg)

	var txStatus atomic.Int32
	txStatus.Store(http.StatusOK)
	tx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(txStatus.Load()))
		_, _ = fmt.Fprint(w, `{"expansion":{"contains":[{"system":"urn:test","code":"demo"}]}}`)
	}))
	defer tx.Close()

	s := store.New(pool, reg, subscriptionsEnabled, store.WithTerminology(terminology.New(tx.URL)))
	patID := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id":   "term-pat",
		"meta": map[string]any{"tag": []any{map[string]any{"system": "urn:test", "code": "demo"}}},
	})
	subIn := mustCreate(t, ctx, s, "Subscription", newSubscription("requested", "Patient?_tag:in=urn:demo-values"))
	subBelow := mustCreate(t, ctx, s, "Subscription", newSubscription("requested", "Patient?_tag:below=urn:test|parent"))

	ev := loadMatchEvent(t, pool, "default", "Patient", patID)
	vals, err := subscription.ExtractEventValues(ext, ev)
	if err != nil {
		t.Fatalf("ExtractEventValues: %v", err)
	}
	tree := loadStoredTree(t, pool, "default", "Patient")

	// Healthy terminology server -> both :in and :below match.
	matched, err := tree.Match(ctx, vals, s.NewSubscriptionFallback(ev))
	if err != nil {
		t.Fatalf("healthy terminology Match: %v", err)
	}
	want := []string{subIn, subBelow}
	sort.Strings(want)
	if !reflect.DeepEqual(matched, want) {
		t.Fatalf("healthy terminology Match = %v, want %v", matched, want)
	}

	// Terminology outage (HTTP 503) on a fresh uncached client -> must return *store.TerminologyError.
	txStatus.Store(http.StatusServiceUnavailable)
	for name, subID := range map[string]string{"in": subIn, "below": subBelow} {
		outageStore := store.New(pool, reg, subscriptionsEnabled, store.WithTerminology(terminology.New(tx.URL)))
		_, fbErr := outageStore.NewSubscriptionFallback(ev).Check(ctx, []string{subID})
		var termErr *store.TerminologyError
		if !errors.As(fbErr, &termErr) {
			t.Errorf("terminology 503 (%s): err = %v, want *store.TerminologyError", name, fbErr)
		}
	}

	// Unconfigured terminology client (permanent error) -> skipped with nil error.
	noTermStore := store.New(pool, reg, subscriptionsEnabled)
	gotNoTerm, err := noTermStore.NewSubscriptionFallback(ev).Check(ctx, []string{subIn, subBelow})
	if err != nil || len(gotNoTerm) != 0 {
		t.Fatalf("unconfigured terminology Check = %v, %v; want empty, nil", gotNoTerm, err)
	}
}

// TestSubscriptionFallbackTenantIsolationRLS verifies chain, _has, non-materialized
// composite, _id:text, and delete semantics across tenants under a NOSUPERUSER
// NOBYPASSRLS Postgres role so RLS policies are genuinely enforced.
func TestSubscriptionFallbackTenantIsolationRLS(t *testing.T) {
	admin := testutil.MustSeededDB(t)
	for _, stmt := range []string{
		`CREATE ROLE sub_match_rls_app LOGIN PASSWORD 'test' NOSUPERUSER NOBYPASSRLS`,
		`GRANT USAGE ON SCHEMA public TO sub_match_rls_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO sub_match_rls_app`,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO sub_match_rls_app`,
	} {
		if _, err := admin.Exec(context.Background(), stmt); err != nil {
			t.Fatalf("setup RLS role (%s): %v", stmt, err)
		}
	}
	cfg := admin.Config().Copy()
	cfg.ConnConfig.User = "sub_match_rls_app"
	cfg.ConnConfig.Password = "test"
	cfg.AfterConnect = nil
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect as RLS role: %v", err)
	}
	defer app.Close()

	var super, bypass bool
	if err := app.QueryRow(context.Background(),
		"SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user",
	).Scan(&super, &bypass); err != nil || super || bypass {
		t.Fatalf("expected NOSUPERUSER NOBYPASSRLS role, got super=%v bypass=%v err=%v", super, bypass, err)
	}

	reg := testutil.MustRegistry(t, app)
	s := store.New(app, reg, subscriptionsEnabled)
	ext := index.New(reg)

	for _, site := range []string{"north", "south"} {
		ctx := tenant.WithTenant(context.Background(), site)
		mustCreate(t, ctx, s, "Patient", map[string]any{
			"id":   "p",
			"name": []any{map[string]any{"family": site}},
		})
		mustCreate(t, ctx, s, "Observation", map[string]any{
			"id":          "obs",
			"subject":     map[string]any{"reference": "Patient/p"},
			"code":        map[string]any{"coding": []any{map[string]any{"code": "demo"}}},
			"valueString": "ready",
			"meta":        map[string]any{"profile": []any{"urn:test:profile"}},
		})
		for id, q := range map[string]string{
			"direct":    "code=demo",
			"chain":     "subject:Patient.family=north",
			"composite": "code-value-string=demo$ready",
			"uri":       "_profile:below=urn:test",
			"idmod":     "_id:text=obs",
		} {
			sub := newSubscription("requested", "Observation?"+q)
			sub["id"] = id
			mustCreate(t, ctx, s, "Subscription", sub)
		}
		subHas := newSubscription("requested", "Patient?_has:Observation:subject:code=demo")
		subHas["id"] = "has-obs"
		mustCreate(t, ctx, s, "Subscription", subHas)
	}

	for _, site := range []string{"north", "south"} {
		ctx := tenant.WithTenant(context.Background(), site)
		ev := loadMatchEvent(t, admin, site, "Observation", "obs")
		tree := loadStoredTree(t, admin, site, "Observation")
		vals, err := subscription.ExtractEventValues(ext, ev)
		if err != nil {
			t.Fatalf("ExtractEventValues(%s): %v", site, err)
		}

		runMatch := func(e subscription.MatchEvent) ([]string, []string) {
			var fbIDs []string
			calls := 0
			fb := s.NewSubscriptionFallback(e)
			matched, err := tree.Match(ctx, vals, subscription.FallbackFunc(func(ctx context.Context, candidates []string) ([]string, error) {
				calls++
				fbIDs = append(fbIDs, candidates...)
				return fb.Check(ctx, candidates)
			}))
			if err != nil {
				t.Fatalf("%s %s Match: %v", site, e.Op, err)
			}
			if calls != 1 {
				t.Fatalf("%s %s fallback calls = %d, want 1 (only chain)", site, e.Op, calls)
			}
			return matched, fbIDs
		}

		// Live create: only "chain" goes to fallback; composite & idmod are Go-decidable.
		live, liveFB := runMatch(ev)
		if !slices.Equal(liveFB, []string{"chain"}) {
			t.Errorf("%s create fallback candidates = %v, want [chain]", site, liveFB)
		}
		wantLive := []string{"composite", "direct", "idmod", "uri"}
		if site == "north" {
			wantLive = []string{"chain", "composite", "direct", "idmod", "uri"}
		}
		if !slices.Equal(live, wantLive) {
			t.Errorf("%s create matches = %v, want %v", site, live, wantLive)
		}

		// Patient _has fallback stays tenant-isolated under RLS.
		patEv := loadMatchEvent(t, admin, site, "Patient", "p")
		patTree := loadStoredTree(t, admin, site, "Patient")
		patVals, err := subscription.ExtractEventValues(ext, patEv)
		if err != nil {
			t.Fatalf("ExtractEventValues Patient(%s): %v", site, err)
		}
		patMatched, err := patTree.Match(ctx, patVals, s.NewSubscriptionFallback(patEv))
		if err != nil || !slices.Equal(patMatched, []string{"has-obs"}) {
			t.Errorf("%s Patient _has match = %v, %v; want [has-obs]", site, patMatched, err)
		}

		// Delete: Go-decidable subscriptions (including composite and _id:text) still match; chain skips.
		if err := s.Delete(ctx, "Observation", "obs"); err != nil {
			t.Fatalf("Delete(%s): %v", site, err)
		}
		delEv := ev
		delEv.Op = subscription.OpDelete
		delEv.VersionID++
		deleted, _ := runMatch(delEv)
		wantDeleted := []string{"composite", "direct", "idmod", "uri"}
		if !slices.Equal(deleted, wantDeleted) {
			t.Errorf("%s delete matches = %v, want %v", site, deleted, wantDeleted)
		}

		// After deleting south's Observation, south's Patient _has must NOT see north's Observation.
		patAfterDel, err := patTree.Match(ctx, patVals, s.NewSubscriptionFallback(patEv))
		if err != nil || len(patAfterDel) != 0 {
			t.Errorf("%s Patient _has after Observation delete = %v, %v; want empty (RLS isolation)", site, patAfterDel, err)
		}
	}
}

// TestSubscriptionFallbackVersionAndLifecycle verifies REPEATABLE READ version
// gating (stale version, deleted resource, delete event), _text fallback, and
// tenant isolation.
func TestSubscriptionFallbackVersionAndLifecycle(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg, subscriptionsEnabled)
	ext := index.New(reg)

	ctxA := tenant.WithTenant(context.Background(), "tenant-a")
	ctxB := tenant.WithTenant(context.Background(), "tenant-b")

	patA := mustCreate(t, ctxA, s, "Patient", map[string]any{
		"id":   "p-fb",
		"name": []any{map[string]any{"family": "Cardiology"}},
	})
	// Populate search_text so _text fallback matches via PostgreSQL tsvector.
	if _, err := pool.Exec(context.Background(),
		`UPDATE resources SET search_text = to_tsvector('english', 'acute myocardial infarction')
		 WHERE tenant_id = 'tenant-a' AND resource_type = 'Patient' AND fhir_id = $1`, patA,
	); err != nil {
		t.Fatalf("update search_text: %v", err)
	}

	subText := mustCreate(t, ctxA, s, "Subscription", newSubscription("requested", "Patient?_text=myocardial"))
	subMiss := mustCreate(t, ctxA, s, "Subscription", newSubscription("requested", "Patient?_text=fracture"))
	_ = subMiss

	// Same subscription in tenant-b must not match tenant-a's resource.
	subB := mustCreate(t, ctxB, s, "Subscription", newSubscription("requested", "Patient?_text=myocardial"))

	treeA := loadStoredTree(t, pool, "tenant-a", "Patient")
	evV1 := loadMatchEvent(t, pool, "tenant-a", "Patient", patA)
	valsV1, err := subscription.ExtractEventValues(ext, evV1)
	if err != nil {
		t.Fatalf("ExtractEventValues: %v", err)
	}

	// Version 1 matches subText.
	got, err := treeA.Match(ctxA, valsV1, s.NewSubscriptionFallback(evV1))
	if err != nil {
		t.Fatalf("Match v1: %v", err)
	}
	if !reflect.DeepEqual(got, []string{subText}) {
		t.Fatalf("Match v1 = %v, want [%s]", got, subText)
	}

	// Tenant-b fallback must not see tenant-a's resource.
	evWrongTenant := evV1
	evWrongTenant.Tenant = "tenant-b"
	gotB, err := s.NewSubscriptionFallback(evWrongTenant).Check(ctxB, []string{subB})
	if err != nil {
		t.Fatalf("tenant-b Check: %v", err)
	}
	if len(gotB) != 0 {
		t.Fatalf("tenant-b matched tenant-a resource: %v", gotB)
	}

	// Update resource to version 2: stale event v1 must be skipped by fallback.
	if _, err := s.Update(ctxA, "Patient", patA, map[string]any{
		"name": []any{map[string]any{"family": "Cardiology-Updated"}},
	}, -1); err != nil {
		t.Fatalf("Update patient: %v", err)
	}
	gotStale, err := treeA.Match(ctxA, valsV1, s.NewSubscriptionFallback(evV1))
	if err != nil {
		t.Fatalf("Match stale v1: %v", err)
	}
	if len(gotStale) != 0 {
		t.Fatalf("stale v1 fallback = %v, want empty (version moved to 2)", gotStale)
	}

	// Delete event: fallback skips cleanly.
	evDel := loadMatchEvent(t, pool, "tenant-a", "Patient", patA)
	evDel.Op = subscription.OpDelete
	gotDelOp, err := s.NewSubscriptionFallback(evDel).Check(ctxA, []string{subText})
	if err != nil {
		t.Fatalf("delete-op Check: %v", err)
	}
	if len(gotDelOp) != 0 {
		t.Fatalf("delete-op fallback = %v, want empty", gotDelOp)
	}

	// Soft-delete resource: even with matching version, deleted resource is skipped.
	if err := s.Delete(ctxA, "Patient", patA); err != nil {
		t.Fatalf("Delete patient: %v", err)
	}
	evAfterDel := loadMatchEvent(t, pool, "tenant-a", "Patient", patA)
	gotDeleted, err := s.NewSubscriptionFallback(evAfterDel).Check(ctxA, []string{subText})
	if err != nil {
		t.Fatalf("deleted Check: %v", err)
	}
	if len(gotDeleted) != 0 {
		t.Fatalf("deleted resource fallback = %v, want empty", gotDeleted)
	}
}

func TestSubscriptionWriteDuringTerminologyOutage(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	ctx := tenant.WithTenant(context.Background(), "default")

	var txStatus atomic.Int32
	txStatus.Store(http.StatusOK)
	tx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(txStatus.Load()))
		_, _ = fmt.Fprint(w, `{"expansion":{"contains":[{"system":"urn:test","code":"demo"}]}}`)
	}))
	defer tx.Close()

	s := store.New(pool, reg, subscriptionsEnabled, store.WithTerminology(terminology.New(tx.URL)))
	subIn := mustCreate(t, ctx, s, "Subscription", newSubscription("requested", "Patient?_tag:in=urn:demo-values"))
	// Simulate an upgrade: the Subscription is stored but its tree row does not exist yet.
	if _, err := pool.Exec(ctx, `DELETE FROM subscription_trees WHERE tenant_id = 'default' AND resource_type = 'Patient'`); err != nil {
		t.Fatal(err)
	}

	txStatus.Store(http.StatusServiceUnavailable)
	outage := store.New(pool, reg, subscriptionsEnabled, store.WithTerminology(terminology.New(tx.URL)))

	_, err := outage.Create(ctx, "Subscription", newSubscription("requested", "Patient?_tag:in=urn:other-values"))
	var ce store.SubscriptionInvalidError
	var te *store.TerminologyError
	if errors.As(err, &ce) || !errors.As(err, &te) {
		t.Fatalf("create during outage: err = %v, want a TerminologyError that is not a SubscriptionInvalidError", err)
	}

	subGender := mustCreate(t, ctx, outage, "Subscription", newSubscription("requested", "Patient?gender=male"))
	want := []string{subIn, subGender}
	sort.Strings(want)
	if got := treeSubs(t, pool, "default", "Patient"); !reflect.DeepEqual(got, want) {
		t.Fatalf("tree built during outage = %v, want %v", got, want)
	}
}
