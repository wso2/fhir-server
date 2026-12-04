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
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wso2/fhir-server/internal/index"
	"github.com/wso2/fhir-server/internal/searchparam"
	"github.com/wso2/fhir-server/internal/store"
	"github.com/wso2/fhir-server/internal/subscription"
	"github.com/wso2/fhir-server/internal/tenant"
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

func searchMatchesResource(t *testing.T, ctx context.Context, s *store.Store, reg *searchparam.Registry, criteria, resourceID string) bool {
	t.Helper()
	c, err := subscription.ParseCriteria(criteria, reg)
	if err != nil {
		t.Fatalf("ParseCriteria(%q): %v", criteria, err)
	}
	params := make(map[string][]string, len(c.Query)+1)
	for k, v := range c.Query {
		cp := make([]string, len(v))
		copy(cp, v)
		params[k] = cp
	}

	// Store.Search overwrites params["_id"] when _list is present, so for _list
	// run the criteria search and check membership in Entries.
	if _, hasList := params["_list"]; hasList {
		res, err := s.Search(ctx, store.SearchParams{
			ResourceType: c.ResourceType,
			Params:       params,
			PageSize:     500,
		})
		if err != nil {
			t.Fatalf("Search(%q): %v", criteria, err)
		}
		for _, entry := range res.Entries {
			if id, _ := entry["id"].(string); id == resourceID {
				return true
			}
		}
		return false
	}

	params["_id"] = append(params["_id"], resourceID)
	res, err := s.Search(ctx, store.SearchParams{
		ResourceType: c.ResourceType,
		Params:       params,
		CountOnly:    true,
	})
	if err != nil {
		t.Fatalf("Search(%q + _id=%s): %v", criteria, resourceID, err)
	}
	return res.Total > 0
}

// TestSubscriptionMatchEquivalence loads a varied set of FHIR resources and a
// wide suite of subscriptions spanning all parameter types, modifiers,
// comparators, composites, and fallback predicates, and asserts that for every
// resource Tree.Match(...) equals the exact set of subscriptions whose criteria
// matches that resource through Store.Search.
func TestSubscriptionMatchEquivalence(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
	ext := index.New(reg)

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
	pat1 := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id":       "pat-1",
		"language": "en",
		"meta": map[string]any{
			"profile": []any{"http://hl7.org/fhir/us/core/StructureDefinition/us-core-patient"},
			"source":  "http://ehr.example.org/clinic-a",
			"tag":     []any{map[string]any{"system": "http://example.org/tags", "code": "vip"}},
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
			map[string]any{"family": "smith", "given": []any{"Jane"}},
		},
		"gender":    "female",
		"birthDate": "1992-11-03",
		"identifier": []any{map[string]any{
			"system": "http://hosp.org/mrn",
			"value":  "MRN-1002",
		}},
		"managingOrganization": map[string]any{"reference": "Organization/" + org2},
	})
	pat3 := mustCreate(t, ctx, s, "Patient", map[string]any{
		"id":                   "pat-3",
		"name":                 []any{map[string]any{"family": "José", "given": []any{"Carlos"}}},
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
		"id":     "pat-5",
		"gender": "other",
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
		"effectiveDateTime": "2020-06-15T14:30:45+02:00",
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
			"coding": []any{map[string]any{"system": "http://loinc.org", "code": "2339-0"}},
		},
		"subject":           map[string]any{"reference": "Patient/" + pat5},
		"effectiveDateTime": "2021-01-01T00:00:00Z",
		"valueQuantity":     map[string]any{"value": 120.123456, "system": "http://unitsofmeasure.org", "code": "mg/dL"},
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
	riskAssessments := []string{ra1, ra2, ra3, ra4}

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
			"Patient?name=Sm",
			"Patient?name:exact=Smith",
			"Patient?name:contains=smith",
			"Patient?name:contains=50%25_",
			"Patient?name=Jose",
			"Patient?name:missing=true",
			"Patient?name:missing=false",
			"Patient?name=John&name=Smith",
			"Patient?name=John,Jane",
			"Patient?gender=male",
			"Patient?gender:not=male,female",
			"Patient?identifier:of-type=http://terminology.hl7.org/CodeSystem/v2-0203|MR|MRN-1001",
			"Patient?identifier:of-type=MR|MRN-1001",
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
			"Patient?_security=http://terminology.hl7.org/CodeSystem/v3-Confidentiality|R",
			"Patient?_profile=http://hl7.org/fhir/us/core/StructureDefinition/us-core-patient",
			"Patient?_source:below=http://ehr.example.org/",
			"Patient?_language=en",
			"Patient?_id=" + pat1 + "," + pat4,
			"Patient?_lastUpdated=ge" + nowYear,
			"Patient?_list=" + list1,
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
			"Observation?date:missing=true",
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
			"Observation?value-quantity=gt100|http://unitsofmeasure.org|mm[Hg]",
			"Observation?value-quantity=ge65||mg/dL",
			"Observation?value-quantity=le150|http://unitsofmeasure.org|",
			"Observation?value-quantity:missing=true",
			"Observation?value-string:contains=50%25_",
			"Observation?code-value-quantity=http://loinc.org|8480-6$gt140|http://unitsofmeasure.org|mm[Hg]",
			"Observation?component-code-value-quantity=8480-6$gt140",
			"Observation?component-code-value-quantity=8462-4$gt140",
			"Observation?code-value-string=2339-0$Elevated",
			"Observation?code-value-concept=72166-2$266919005",
			"Observation?subject:Patient.name=Smith",
			"Observation?subject:Patient.organization.name=Mass",
			"Observation?_filter=status eq final and value-quantity gt 100",
			"Observation?_list=" + list1,
			"Observation?_list=" + list1 + "&status=final",
			"Observation?_id=" + obs2,
			"Observation?_tag=http://example.org/tags|critical",
			"Observation?_source:below=http://ehr.example.org/vitals",
			"Observation?_profile=http://hl7.org/fhir/us/core/StructureDefinition/us-core-blood-pressure",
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
	fallbackCriteria := map[string]bool{
		"Patient?organization.name=Mass":                                true,
		"Patient?organization.name=50%25_":                              true,
		"Patient?_has:Observation:subject:code=8480-6":                  true,
		"Patient?_list=" + list1:                                        true,
		"Observation?code-value-string=2339-0$Elevated":                 true,
		"Observation?code-value-concept=72166-2$266919005":              true,
		"Observation?subject:Patient.name=Smith":                        true,
		"Observation?subject:Patient.organization.name=Mass":            true,
		"Observation?_filter=status eq final and value-quantity gt 100": true,
		"Observation?_list=" + list1:                                    true,
		"Observation?_list=" + list1 + "&status=final":                  true,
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
				if searchMatchesResource(t, ctx, s, reg, sub.criteria, resID) {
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
}

// TestSubscriptionFallbackVersionAndLifecycle verifies REPEATABLE READ version
// gating (stale version, deleted resource, delete event), _text fallback, and
// tenant isolation.
func TestSubscriptionFallbackVersionAndLifecycle(t *testing.T) {
	pool := testutil.MustSeededDB(t)
	reg := testutil.MustRegistry(t, pool)
	s := store.New(pool, reg)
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
	_ = subB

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
