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

package index

import (
	"strings"
	"time"

	"github.com/wso2/fhir-server/internal/searchparam"
)

func colIndex(cols []string, name string) int {
	for i, c := range cols {
		if c == name {
			return i
		}
	}
	panic("index: column " + name + " not found")
}

// Column indexes derived from sp*Cols in rowset.go so readers stay in sync
// with the write layout without hard-coded positions.
var (
	strColParam = colIndex(spStringCols, "param_name")
	strColExact = colIndex(spStringCols, "value_exact")
	strColLower = colIndex(spStringCols, "value_lower")

	tokColParam   = colIndex(spTokenCols, "param_name")
	tokColSystem  = colIndex(spTokenCols, "system")
	tokColCode    = colIndex(spTokenCols, "code")
	tokColDisplay = colIndex(spTokenCols, "display")

	dateColParam = colIndex(spDateCols, "param_name")
	dateColLow   = colIndex(spDateCols, "value_low")
	dateColHigh  = colIndex(spDateCols, "value_high")

	numColParam = colIndex(spNumberCols, "param_name")
	numColValue = colIndex(spNumberCols, "value")
	numColLow   = colIndex(spNumberCols, "value_low")
	numColHigh  = colIndex(spNumberCols, "value_high")

	qtyColParam  = colIndex(spQuantityCols, "param_name")
	qtyColValue  = colIndex(spQuantityCols, "value")
	qtyColLow    = colIndex(spQuantityCols, "value_low")
	qtyColHigh   = colIndex(spQuantityCols, "value_high")
	qtyColSystem = colIndex(spQuantityCols, "system")
	qtyColCode   = colIndex(spQuantityCols, "code")

	uriColParam = colIndex(spURICols, "param_name")
	uriColValue = colIndex(spURICols, "value")

	refColParam      = colIndex(spReferenceCols, "param_name")
	refColTargetType = colIndex(spReferenceCols, "target_type")
	refColTargetID   = colIndex(spReferenceCols, "target_id")
	refColIdentSys   = colIndex(spReferenceCols, "identifier_system")
	refColIdentVal   = colIndex(spReferenceCols, "identifier_value")

	compColParam   = colIndex(spCompositeCols, "param_name")
	compColSystem  = colIndex(spCompositeCols, "system")
	compColCode    = colIndex(spCompositeCols, "code")
	compColValue   = colIndex(spCompositeCols, "value")
	compColLow     = colIndex(spCompositeCols, "value_low")
	compColHigh    = colIndex(spCompositeCols, "value_high")
	compColQtySys  = colIndex(spCompositeCols, "qty_system")
	compColQtyCode = colIndex(spCompositeCols, "qty_code")
)

// StringRow is a read-only view of one sp_string row buffered in a RowSet.
type StringRow struct {
	ParamName  string
	ValueExact string
	ValueLower string
}

// TokenRow is a read-only view of one sp_token row buffered in a RowSet.
type TokenRow struct {
	ParamName string
	System    string
	Code      string
	Display   string
}

// DateRow is a read-only view of one sp_date row buffered in a RowSet.
type DateRow struct {
	ParamName string
	Low       time.Time
	High      time.Time
}

// NumberRow is a read-only view of one sp_number row buffered in a RowSet.
type NumberRow struct {
	ParamName string
	Value     float64
	Low       float64
	High      float64
}

// QuantityRow is a read-only view of one sp_quantity row buffered in a RowSet.
type QuantityRow struct {
	ParamName string
	Value     float64
	Low       float64
	High      float64
	System    string
	Code      string
}

// URIRow is a read-only view of one sp_uri row buffered in a RowSet.
type URIRow struct {
	ParamName string
	Value     string
}

// ReferenceRow is a read-only view of one sp_reference row buffered in a RowSet.
type ReferenceRow struct {
	ParamName        string
	TargetType       string
	TargetID         string
	IdentifierSystem string
	IdentifierValue  string
}

// CompositeTokenQuantityRow is a read-only view of one
// sp_composite_token_quantity row buffered in a RowSet.
type CompositeTokenQuantityRow struct {
	ParamName string
	System    string
	Code      string
	Value     float64
	Low       float64
	High      float64
	QtySystem string
	QtyCode   string
}

// CompositeParam describes how a composite search parameter is evaluated in
// memory: either via materialized sp_composite_token_quantity rows
// (TokenQuantity == true) or via two resolved component search parameters
// mirroring store/search.go's buildCompositeExists.
type CompositeParam struct {
	TokenQuantity bool
	TokenFirst    bool
	Comp1Name     string
	Comp1Type     string
	Comp2Name     string
	Comp2Type     string
}

type compositeExtractSpec struct {
	tokenExpr string
	qtyExpr   string
}

type resourceCompositeCache struct {
	tokenQty map[string]bool
	params   map[string]CompositeParam
	extract  map[string]compositeExtractSpec
}

// Strings returns all sp_string rows accumulated in rs.
func (rs *RowSet) Strings() []StringRow {
	out := make([]StringRow, len(rs.spString))
	for i, r := range rs.spString {
		out[i] = StringRow{
			ParamName:  r[strColParam].(string),
			ValueExact: r[strColExact].(string),
			ValueLower: r[strColLower].(string),
		}
	}
	return out
}

// Tokens returns all sp_token rows accumulated in rs.
func (rs *RowSet) Tokens() []TokenRow {
	out := make([]TokenRow, len(rs.spToken))
	for i, r := range rs.spToken {
		out[i] = TokenRow{
			ParamName: r[tokColParam].(string),
			System:    r[tokColSystem].(string),
			Code:      r[tokColCode].(string),
			Display:   r[tokColDisplay].(string),
		}
	}
	return out
}

// Dates returns all sp_date rows accumulated in rs.
func (rs *RowSet) Dates() []DateRow {
	out := make([]DateRow, len(rs.spDate))
	for i, r := range rs.spDate {
		out[i] = DateRow{
			ParamName: r[dateColParam].(string),
			Low:       r[dateColLow].(time.Time),
			High:      r[dateColHigh].(time.Time),
		}
	}
	return out
}

// Numbers returns all sp_number rows accumulated in rs.
func (rs *RowSet) Numbers() []NumberRow {
	out := make([]NumberRow, len(rs.spNumber))
	for i, r := range rs.spNumber {
		out[i] = NumberRow{
			ParamName: r[numColParam].(string),
			Value:     r[numColValue].(float64),
			Low:       r[numColLow].(float64),
			High:      r[numColHigh].(float64),
		}
	}
	return out
}

// Quantities returns all sp_quantity rows accumulated in rs.
func (rs *RowSet) Quantities() []QuantityRow {
	out := make([]QuantityRow, len(rs.spQuantity))
	for i, r := range rs.spQuantity {
		out[i] = QuantityRow{
			ParamName: r[qtyColParam].(string),
			Value:     r[qtyColValue].(float64),
			Low:       r[qtyColLow].(float64),
			High:      r[qtyColHigh].(float64),
			System:    r[qtyColSystem].(string),
			Code:      r[qtyColCode].(string),
		}
	}
	return out
}

// URIs returns all sp_uri rows accumulated in rs.
func (rs *RowSet) URIs() []URIRow {
	out := make([]URIRow, len(rs.spURI))
	for i, r := range rs.spURI {
		out[i] = URIRow{
			ParamName: r[uriColParam].(string),
			Value:     r[uriColValue].(string),
		}
	}
	return out
}

// References returns all sp_reference rows accumulated in rs.
func (rs *RowSet) References() []ReferenceRow {
	out := make([]ReferenceRow, len(rs.spReference))
	for i, r := range rs.spReference {
		out[i] = ReferenceRow{
			ParamName:        r[refColParam].(string),
			TargetType:       r[refColTargetType].(string),
			TargetID:         r[refColTargetID].(string),
			IdentifierSystem: r[refColIdentSys].(string),
			IdentifierValue:  r[refColIdentVal].(string),
		}
	}
	return out
}

// CompositeTokenQuantities returns all sp_composite_token_quantity rows
// accumulated in rs.
func (rs *RowSet) CompositeTokenQuantities() []CompositeTokenQuantityRow {
	out := make([]CompositeTokenQuantityRow, len(rs.spComposite))
	for i, r := range rs.spComposite {
		out[i] = CompositeTokenQuantityRow{
			ParamName: r[compColParam].(string),
			System:    r[compColSystem].(string),
			Code:      r[compColCode].(string),
			Value:     r[compColValue].(float64),
			Low:       r[compColLow].(float64),
			High:      r[compColHigh].(float64),
			QtySystem: r[compColQtySys].(string),
			QtyCode:   r[compColQtyCode].(string),
		}
	}
	return out
}

// TokenQuantityComposites returns a read-only map of composite search
// parameters on resourceType materialized into sp_composite_token_quantity
// (true when component 0 is token and component 1 is quantity). Cached per
// registry generation; callers must not mutate the returned map.
func (e *Extractor) TokenQuantityComposites(resourceType string) map[string]bool {
	if e == nil || e.registry == nil {
		return nil
	}
	return e.compositeCacheFor(resourceType).tokenQty
}

// CompositeParams returns a read-only map of composite search parameters on
// resourceType resolved to either materialized token+quantity or component
// parameter pairs matching store/search.go. Cached per registry generation;
// callers must not mutate the returned map.
func (e *Extractor) CompositeParams(resourceType string) map[string]CompositeParam {
	if e == nil || e.registry == nil {
		return nil
	}
	return e.compositeCacheFor(resourceType).params
}

func (e *Extractor) compositeCacheFor(resourceType string) *resourceCompositeCache {
	gen := e.registry.Generation()
	e.compMu.RLock()
	if e.compLoaded && e.compGen == gen {
		if entry, ok := e.compCache[resourceType]; ok {
			e.compMu.RUnlock()
			return entry
		}
	}
	e.compMu.RUnlock()

	defs := e.registry.ForResource(resourceType)
	entry := buildResourceCompositeCache(defs)

	e.compMu.Lock()
	if !e.compLoaded || e.compGen != gen {
		e.compCache = map[string]*resourceCompositeCache{}
		e.compGen = gen
		e.compLoaded = true
	}
	e.compCache[resourceType] = entry
	e.compMu.Unlock()
	return entry
}

func buildResourceCompositeCache(defs []searchparam.Definition) *resourceCompositeCache {
	entry := &resourceCompositeCache{}
	for _, d := range defs {
		if d.ParamType != "composite" || len(d.Components) < 2 {
			continue
		}
		// Materialization routing mirrors appendComposite's componentType logic.
		extT0 := componentTypeFromDefs(defs, d.Components[0].Expression)
		extT1 := componentTypeFromDefs(defs, d.Components[1].Expression)
		switch {
		case extT0 == "token" && extT1 == "quantity":
			if entry.extract == nil {
				entry.extract = map[string]compositeExtractSpec{}
			}
			if entry.tokenQty == nil {
				entry.tokenQty = map[string]bool{}
			}
			entry.extract[d.ParamName] = compositeExtractSpec{
				tokenExpr: d.Components[0].Expression,
				qtyExpr:   d.Components[1].Expression,
			}
			entry.tokenQty[d.ParamName] = true
		case extT0 == "quantity" && extT1 == "token":
			if entry.extract == nil {
				entry.extract = map[string]compositeExtractSpec{}
			}
			if entry.tokenQty == nil {
				entry.tokenQty = map[string]bool{}
			}
			entry.extract[d.ParamName] = compositeExtractSpec{
				tokenExpr: d.Components[1].Expression,
				qtyExpr:   d.Components[0].Expression,
			}
			entry.tokenQty[d.ParamName] = false
		}

		// Search evaluation routing mirrors store/search.go's buildCompositeExists.
		c1Name, c1Type := resolveCompositeComponent(defs, d.Components[0].Expression)
		c2Name, c2Type := resolveCompositeComponent(defs, d.Components[1].Expression)
		if c1Name == "" || c2Name == "" {
			continue
		}
		if entry.params == nil {
			entry.params = map[string]CompositeParam{}
		}
		if (c1Type == "token" && c2Type == "quantity") || (c1Type == "quantity" && c2Type == "token") {
			entry.params[d.ParamName] = CompositeParam{
				TokenQuantity: true,
				TokenFirst:    c1Type == "token",
				Comp1Name:     c1Name,
				Comp1Type:     c1Type,
				Comp2Name:     c2Name,
				Comp2Type:     c2Type,
			}
		} else {
			entry.params[d.ParamName] = CompositeParam{
				Comp1Name: c1Name,
				Comp1Type: c1Type,
				Comp2Name: c2Name,
				Comp2Type: c2Type,
			}
		}
	}
	return entry
}

// resolveCompositeComponent mirrors store.resolveComponentName so in-memory
// composite matching selects the exact same component parameters as SQL search.
func resolveCompositeComponent(defs []searchparam.Definition, expr string) (name, paramType string) {
	if expr == "" || len(defs) == 0 {
		return "", ""
	}
	for _, d := range defs {
		if d.FHIRPath == expr {
			return d.ParamName, d.ParamType
		}
	}

	typeHint := ""
	plain := expr
	if i := strings.Index(plain, ".as("); i >= 0 {
		if end := strings.IndexByte(plain[i:], ')'); end >= 0 {
			typeHint = plain[i+4 : i+end]
		}
		plain = plain[:i]
	}
	if dot := strings.IndexByte(plain, '.'); dot >= 0 {
		plain = plain[dot+1:]
	}
	if plain == "" {
		plain = expr
	}

	expectedType := ""
	switch typeHint {
	case "Quantity", "SampledData":
		expectedType = "quantity"
	case "CodeableConcept":
		expectedType = "token"
	case "dateTime", "Period", "Date", "Instant":
		expectedType = "date"
	case "string", "string+":
		expectedType = "string"
	case "Reference":
		expectedType = "reference"
	}

	for _, d := range defs {
		if d.ParamName == plain {
			if expectedType == "" || d.ParamType == expectedType {
				return d.ParamName, d.ParamType
			}
		}
	}
	for _, d := range defs {
		pathMatch := strings.Contains(d.FHIRPath, "."+plain+".") ||
			strings.HasSuffix(d.FHIRPath, "."+plain) ||
			strings.HasPrefix(d.FHIRPath, plain+".") ||
			d.FHIRPath == plain
		if pathMatch {
			if expectedType == "" || d.ParamType == expectedType {
				return d.ParamName, d.ParamType
			}
		}
	}
	return "", ""
}
