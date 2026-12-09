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
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/wso2/fhir-server/internal/index"
)

// StringValue is an extracted string search value.
type StringValue struct {
	Exact string
	Lower string
}

// TokenValue is an extracted token search value.
type TokenValue struct {
	System  string
	Code    string
	Display string
}

// DateValue is an extracted date or Period range [Low, High].
type DateValue struct {
	Low  time.Time
	High time.Time
}

// NumberValue is an extracted number precision range [Low, High].
type NumberValue struct {
	Value float64
	Low   float64
	High  float64
}

// QuantityValue is an extracted quantity precision range with optional unit.
type QuantityValue struct {
	Value  float64
	Low    float64
	High   float64
	System string
	Code   string
}

// ReferenceValue is an extracted reference target and/or logical identifier.
type ReferenceValue struct {
	TargetType       string
	TargetID         string
	IdentifierSystem string
	IdentifierValue  string
}

// CompositeTokenQuantityValue is one per-element token+quantity composite pair.
type CompositeTokenQuantityValue struct {
	System    string
	Code      string
	Value     float64
	Low       float64
	High      float64
	QtySystem string
	QtyCode   string
}

// Values holds the typed search values extracted from one resource, matching
// the rows indexed into sp_* plus _id and _lastUpdated.
type Values struct {
	ID          string
	LastUpdated time.Time

	Strings    map[string][]StringValue
	Tokens     map[string][]TokenValue
	Dates      map[string][]DateValue
	Numbers    map[string][]NumberValue
	Quantities map[string][]QuantityValue
	URIs       map[string][]string
	References map[string][]ReferenceValue
	Composites map[string][]CompositeTokenQuantityValue

	// TokenQuantityComposites marks composite params materialized into Composites
	// (true = token$quantity, false = quantity$token).
	TokenQuantityComposites map[string]bool
	// CompositeDefs holds resolved metadata for all composite params on the
	// resource type (both materialized token+quantity and component pairs).
	CompositeDefs map[string]index.CompositeParam
}

// ExtractValues runs ext.Extract into a RowSet and converts it into Values.
func ExtractValues(ext *index.Extractor, resourceType, resourceID string, resource map[string]any, lastUpdated time.Time) Values {
	rs := index.NewRowSet("", 0)
	ext.Extract(rs, resourceType, resourceID, resource, lastUpdated)
	v := ValuesFromRowSet(resourceID, lastUpdated, rs, ext.TokenQuantityComposites(resourceType))
	v.CompositeDefs = ext.CompositeParams(resourceType)
	return v
}

// ExtractEventValues decodes ev.Resource and extracts its typed search values.
func ExtractEventValues(ext *index.Extractor, ev MatchEvent) (Values, error) {
	var body map[string]any
	if err := json.Unmarshal(ev.Resource, &body); err != nil {
		return Values{}, fmt.Errorf("decode match event resource: %w", err)
	}
	id := ev.ID
	if id == "" {
		id, _ = body["id"].(string)
	}
	lu := ev.LastUpdated
	if lu.IsZero() {
		if meta, ok := body["meta"].(map[string]any); ok {
			if raw, _ := meta["lastUpdated"].(string); raw != "" {
				if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
					lu = parsed
				}
			}
		}
	}
	return ExtractValues(ext, ev.ResourceType, id, body, lu), nil
}

// ValuesFromRowSet builds Values from an already-populated RowSet, applying the
// same 6-dp numeric quantization and microsecond timestamp truncation as Postgres.
func ValuesFromRowSet(resourceID string, lastUpdated time.Time, rs *index.RowSet, tokenQtyComposites map[string]bool) Values {
	v := Values{
		ID:                      resourceID,
		TokenQuantityComposites: tokenQtyComposites,
	}
	if !lastUpdated.IsZero() {
		v.LastUpdated = truncMicro(lastUpdated)
	}
	if rs == nil {
		return v
	}

	if rows := rs.Strings(); len(rows) > 0 {
		v.Strings = make(map[string][]StringValue)
		for _, r := range rows {
			v.Strings[r.ParamName] = append(v.Strings[r.ParamName], StringValue{
				Exact: r.ValueExact,
				Lower: r.ValueLower,
			})
		}
	}
	if rows := rs.Tokens(); len(rows) > 0 {
		v.Tokens = make(map[string][]TokenValue)
		for _, r := range rows {
			v.Tokens[r.ParamName] = append(v.Tokens[r.ParamName], TokenValue{
				System:  r.System,
				Code:    r.Code,
				Display: r.Display,
			})
		}
	}
	if rows := rs.Dates(); len(rows) > 0 {
		v.Dates = make(map[string][]DateValue)
		for _, r := range rows {
			v.Dates[r.ParamName] = append(v.Dates[r.ParamName], DateValue{
				Low:  truncMicro(r.Low),
				High: truncMicro(r.High),
			})
		}
	}
	if rows := rs.Numbers(); len(rows) > 0 {
		v.Numbers = make(map[string][]NumberValue)
		for _, r := range rows {
			v.Numbers[r.ParamName] = append(v.Numbers[r.ParamName], NumberValue{
				Value: roundPgDecimal6(r.Value),
				Low:   roundPgDecimal6(r.Low),
				High:  roundPgDecimal6(r.High),
			})
		}
	}
	if rows := rs.Quantities(); len(rows) > 0 {
		v.Quantities = make(map[string][]QuantityValue)
		for _, r := range rows {
			v.Quantities[r.ParamName] = append(v.Quantities[r.ParamName], QuantityValue{
				Value:  roundPgDecimal6(r.Value),
				Low:    roundPgDecimal6(r.Low),
				High:   roundPgDecimal6(r.High),
				System: r.System,
				Code:   r.Code,
			})
		}
	}
	if rows := rs.URIs(); len(rows) > 0 {
		v.URIs = make(map[string][]string)
		for _, r := range rows {
			v.URIs[r.ParamName] = append(v.URIs[r.ParamName], r.Value)
		}
	}
	if rows := rs.References(); len(rows) > 0 {
		v.References = make(map[string][]ReferenceValue)
		for _, r := range rows {
			v.References[r.ParamName] = append(v.References[r.ParamName], ReferenceValue{
				TargetType:       r.TargetType,
				TargetID:         r.TargetID,
				IdentifierSystem: r.IdentifierSystem,
				IdentifierValue:  r.IdentifierValue,
			})
		}
	}
	if rows := rs.CompositeTokenQuantities(); len(rows) > 0 {
		v.Composites = make(map[string][]CompositeTokenQuantityValue)
		for _, r := range rows {
			v.Composites[r.ParamName] = append(v.Composites[r.ParamName], CompositeTokenQuantityValue{
				System:    r.System,
				Code:      r.Code,
				Value:     roundPgDecimal6(r.Value),
				Low:       roundPgDecimal6(r.Low),
				High:      roundPgDecimal6(r.High),
				QtySystem: r.QtySystem,
				QtyCode:   r.QtyCode,
			})
		}
	}
	return v
}

// quantizeBand rounds a search precision bound to 6 dp, matching store/search.go.
func quantizeBand(x float64) float64 { return math.Round(x*1e6) / 1e6 }

// roundPgDecimal6 converts a float64 the same way pgx -> PostgreSQL DECIMAL(20,6)
// stores it: pgx encodes via strconv.FormatFloat(x, 'f', -1, 64) and PostgreSQL
// rounds the decimal half away from zero to 6 fractional digits.
func roundPgDecimal6(x float64) float64 {
	if x == 0 {
		return 0
	}
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	s := strconv.FormatFloat(x, 'f', -1, 64)
	neg := false
	if s[0] == '-' {
		neg = true
		s = s[1:]
	}
	dot := strings.IndexByte(s, '.')
	if dot < 0 || len(s)-dot-1 <= 6 {
		return x
	}
	roundUp := s[dot+7] >= '5'
	var stack [64]byte
	var buf []byte
	if dot+7+2 <= len(stack) {
		buf = stack[:dot+7]
	} else {
		buf = make([]byte, dot+7)
	}
	copy(buf, s[:dot+7])
	if roundUp {
		carry := true
		for i := len(buf) - 1; i >= 0 && carry; i-- {
			if buf[i] == '.' {
				continue
			}
			if buf[i] < '9' {
				buf[i]++
				carry = false
			} else {
				buf[i] = '0'
			}
		}
		if carry {
			buf = append([]byte{'1'}, buf...)
		}
	}
	if neg {
		buf = append([]byte{'-'}, buf...)
	}
	out, err := strconv.ParseFloat(string(buf), 64)
	if err != nil {
		return x
	}
	if out == 0 {
		return 0
	}
	return out
}

// truncMicro floors t to Postgres TIMESTAMPTZ microsecond resolution, matching pgx.
func truncMicro(t time.Time) time.Time {
	return time.UnixMicro(t.Unix()*1_000_000 + int64(t.Nanosecond())/1000).UTC()
}
