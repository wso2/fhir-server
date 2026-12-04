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

import "time"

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

// Strings returns all sp_string rows accumulated in rs.
func (rs *RowSet) Strings() []StringRow {
	out := make([]StringRow, len(rs.spString))
	for i, r := range rs.spString {
		out[i] = StringRow{
			ParamName:  r[3].(string),
			ValueExact: r[4].(string),
			ValueLower: r[5].(string),
		}
	}
	return out
}

// Tokens returns all sp_token rows accumulated in rs.
func (rs *RowSet) Tokens() []TokenRow {
	out := make([]TokenRow, len(rs.spToken))
	for i, r := range rs.spToken {
		out[i] = TokenRow{
			ParamName: r[3].(string),
			System:    r[4].(string),
			Code:      r[5].(string),
			Display:   r[6].(string),
		}
	}
	return out
}

// Dates returns all sp_date rows accumulated in rs.
func (rs *RowSet) Dates() []DateRow {
	out := make([]DateRow, len(rs.spDate))
	for i, r := range rs.spDate {
		out[i] = DateRow{
			ParamName: r[3].(string),
			Low:       r[4].(time.Time),
			High:      r[5].(time.Time),
		}
	}
	return out
}

// Numbers returns all sp_number rows accumulated in rs.
func (rs *RowSet) Numbers() []NumberRow {
	out := make([]NumberRow, len(rs.spNumber))
	for i, r := range rs.spNumber {
		out[i] = NumberRow{
			ParamName: r[3].(string),
			Value:     r[4].(float64),
			Low:       r[5].(float64),
			High:      r[6].(float64),
		}
	}
	return out
}

// Quantities returns all sp_quantity rows accumulated in rs.
func (rs *RowSet) Quantities() []QuantityRow {
	out := make([]QuantityRow, len(rs.spQuantity))
	for i, r := range rs.spQuantity {
		out[i] = QuantityRow{
			ParamName: r[3].(string),
			Value:     r[4].(float64),
			Low:       r[5].(float64),
			High:      r[6].(float64),
			System:    r[7].(string),
			Code:      r[8].(string),
		}
	}
	return out
}

// URIs returns all sp_uri rows accumulated in rs.
func (rs *RowSet) URIs() []URIRow {
	out := make([]URIRow, len(rs.spURI))
	for i, r := range rs.spURI {
		out[i] = URIRow{
			ParamName: r[3].(string),
			Value:     r[4].(string),
		}
	}
	return out
}

// References returns all sp_reference rows accumulated in rs.
func (rs *RowSet) References() []ReferenceRow {
	out := make([]ReferenceRow, len(rs.spReference))
	for i, r := range rs.spReference {
		out[i] = ReferenceRow{
			ParamName:        r[3].(string),
			TargetType:       r[4].(string),
			TargetID:         r[5].(string),
			IdentifierSystem: r[6].(string),
			IdentifierValue:  r[7].(string),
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
			ParamName: r[3].(string),
			System:    r[4].(string),
			Code:      r[5].(string),
			Value:     r[6].(float64),
			Low:       r[7].(float64),
			High:      r[8].(float64),
			QtySystem: r[9].(string),
			QtyCode:   r[10].(string),
		}
	}
	return out
}

// TokenQuantityComposites returns the composite search parameters on
// resourceType that the extractor materializes into sp_composite_token_quantity.
// The map value is true when component 0 is the token and component 1 is the
// quantity, and false when their order is reversed.
func (e *Extractor) TokenQuantityComposites(resourceType string) map[string]bool {
	if e == nil || e.registry == nil {
		return nil
	}
	var out map[string]bool
	for _, d := range e.registry.ForResource(resourceType) {
		if d.ParamType != "composite" || len(d.Components) < 2 {
			continue
		}
		type0 := e.componentType(resourceType, d.Components[0].Expression)
		type1 := e.componentType(resourceType, d.Components[1].Expression)
		if (type0 == "token" && type1 == "quantity") || (type0 == "quantity" && type1 == "token") {
			if out == nil {
				out = map[string]bool{}
			}
			out[d.ParamName] = type0 == "token"
		}
	}
	return out
}
