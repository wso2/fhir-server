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

// Package ucum converts the UCUM codes that show up on FHIR Quantity values
// into one canonical unit per dimension. It is not a UCUM implementation:
// codes it does not recognise return ok=false, and the caller leaves the
// canonical columns NULL.
//
// Canonical dimension keys are stable strings ("g", "g/L", "mol/L", "1/L",
// "Pa", "K", "s", "m", "L", "mol") so an indexed row and a search value land
// on the same key only when they measure the same kind of quantity. mmol/L
// (mol/L) therefore does not match mg/dL (g/L).
package ucum

import (
	"math"
	"strconv"
	"strings"
)

// mmHgToPa is one conventional millimeter of mercury in pascals.
// UCUM defines m[Hg] as 133.3220 kPa, and mm[Hg] is one thousandth of that
// (133.322 Pa). The same constant is used at index time and at search time.
const mmHgToPa = 133.322

// kelvinFromCelsius is the affine offset from Cel to K.
const kelvinFromCelsius = 273.15

// prefixes are the metric prefixes accepted on a base unit, case-sensitive.
// "u", "µ" (U+00B5) and "μ" (U+03BC) are all micro.
var prefixes = map[string]int{
	"da": 1,
	"Y":  24, "Z": 21, "E": 18, "P": 15, "T": 12, "G": 9, "M": 6, "k": 3, "h": 2,
	"d": -1, "c": -2, "m": -3,
	"u": -6, "µ": -6, "μ": -6,
	"n": -9, "p": -12, "f": -15, "a": -18, "z": -21, "y": -24,
}

// metricBases are matched longest-first so "mol" wins over a trailing "m".
var metricBases = []struct {
	base string
	dim  string
}{
	{"mol", "mol"},
	{"Pa", "Pa"},
	{"g", "g"},
	{"L", "L"},
	{"m", "m"},
	{"s", "s"},
}

// unit is a linear (or affine) map onto a canonical dimension:
// canonical = value * scale * 10^exp + offset.
type unit struct {
	dim    string
	scale  float64
	exp    int
	offset float64
}

func (u unit) apply(v float64) float64 {
	return v*u.scale*math.Pow(10, float64(u.exp)) + u.offset
}

// Convert maps value in the given UCUM code onto its canonical dimension.
// ok is false when code is not convertible. The returned canonical value is
// not rounded; callers that store DECIMAL(20,6) use Round6 and Storable.
func Convert(value float64, code string) (canonical float64, dimension string, ok bool) {
	u, ok := parse(code)
	if !ok {
		return 0, "", false
	}
	c := u.apply(value)
	if math.IsNaN(c) || math.IsInf(c, 0) {
		return 0, "", false
	}
	return c, u.dim, true
}

// Round6 rounds to the scale of the sp_* DECIMAL(20,6) value columns.
func Round6(x float64) float64 { return math.Round(x*1e6) / 1e6 }

// Storable reports whether a canonical value survives DECIMAL(20,6) without
// collapsing to zero or overflowing the 14 digits before the decimal point.
func Storable(c float64) bool {
	if math.IsNaN(c) || math.IsInf(c, 0) || math.Abs(c) >= 1e14 {
		return false
	}
	q := Round6(c)
	if math.Abs(q) >= 1e14 {
		return false
	}
	if c == 0 {
		return true
	}
	if q == 0 {
		return false
	}
	return math.Abs(q-c) <= math.Abs(c)*1e-4
}

// SearchBand is the comparison interval for a value already expressed in the
// units it will be compared in. eq (and every prefix other than ap) keeps the
// implicit precision band of ±1e-7. ap widens the stated value by 10% first
// — FHIR R4's recommended approximation — and then builds that precision band
// around the widened edges.
func SearchBand(prefix string, value float64) (low, high float64) {
	lo, hi := value, value
	if prefix == "ap" {
		delta := math.Abs(value) * 0.1
		lo, hi = value-delta, value+delta
	}
	return precisionBand(lo, hi)
}

// CanonicalBand converts value from code and returns the search interval in
// the canonical dimension. ap widens by 10% after conversion, then builds the
// precision band. Every other prefix converts the low and high of the
// original precision band, which is required for affine units (Cel, [degF]):
// putting ±1e-7 around the converted point alone is a different interval.
// ok is false when code is not convertible or the canonical value does not
// fit the DECIMAL(20,6) column.
func CanonicalBand(prefix string, value float64, code string) (low, high float64, dimension string, ok bool) {
	u, ok := parse(code)
	if !ok {
		return 0, 0, "", false
	}
	center := u.apply(value)
	if !Storable(center) {
		return 0, 0, "", false
	}
	if prefix == "ap" {
		low, high = SearchBand("ap", center)
	} else {
		eps := math.Abs(value) * 1e-7
		if eps == 0 {
			eps = 1e-7
		}
		low = Round6(u.apply(value - eps))
		high = Round6(u.apply(value + eps))
		if low > high {
			low, high = high, low
		}
	}
	if math.IsNaN(low) || math.IsNaN(high) || math.IsInf(low, 0) || math.IsInf(high, 0) {
		return 0, 0, "", false
	}
	if math.Abs(low) >= 1e14 || math.Abs(high) >= 1e14 {
		return 0, 0, "", false
	}
	return low, high, u.dim, true
}

func precisionBand(lo, hi float64) (float64, float64) {
	epsLo := math.Abs(lo) * 1e-7
	if epsLo == 0 {
		epsLo = 1e-7
	}
	epsHi := math.Abs(hi) * 1e-7
	if epsHi == 0 {
		epsHi = 1e-7
	}
	return Round6(lo - epsLo), Round6(hi + epsHi)
}

func parse(code string) (unit, bool) {
	switch strings.Count(code, "/") {
	case 0:
		return parseAtom(code)
	case 1:
		return parseRatio(code)
	default:
		return unit{}, false
	}
}

func parseRatio(code string) (unit, bool) {
	num, den, _ := strings.Cut(code, "/")
	du, ok := parseAtom(den)
	if !ok || du.offset != 0 || du.dim != "L" || du.scale == 0 {
		return unit{}, false
	}
	nu, ok := parseNumerator(num)
	if !ok || nu.offset != 0 || nu.scale == 0 {
		return unit{}, false
	}
	out := unit{
		scale: nu.scale / du.scale,
		exp:   nu.exp - du.exp,
	}
	switch nu.dim {
	case "1":
		out.dim = "1/L"
	case "g":
		out.dim = "g/L"
	case "mol":
		out.dim = "mol/L"
	default:
		return unit{}, false
	}
	return out, true
}

// parseNumerator accepts a mass or amount unit, a bare "1", an empty
// numerator ("/uL"), or the UCUM power-of-ten factor "10*N".
func parseNumerator(num string) (unit, bool) {
	if num == "" || num == "1" {
		return unit{dim: "1", scale: 1}, true
	}
	rest, ok := strings.CutPrefix(num, "10*")
	if !ok {
		return parseAtom(num)
	}
	if rest == "" {
		return unit{}, false
	}
	exp, err := strconv.Atoi(rest)
	if err != nil {
		return unit{}, false
	}
	return unit{dim: "1", scale: 1, exp: exp}, true
}

func parseAtom(code string) (unit, bool) {
	switch code {
	case "mm[Hg]":
		return unit{dim: "Pa", scale: mmHgToPa}, true
	case "Cel":
		return unit{dim: "K", scale: 1, offset: kelvinFromCelsius}, true
	case "[degF]":
		return unit{dim: "K", scale: 5.0 / 9.0, offset: kelvinFromCelsius - 32*(5.0/9.0)}, true
	case "K":
		return unit{dim: "K", scale: 1}, true
	case "min":
		return unit{dim: "s", scale: 60}, true
	case "h":
		return unit{dim: "s", scale: 3600}, true
	case "d":
		return unit{dim: "s", scale: 86400}, true
	}
	for _, b := range metricBases {
		exp, ok := metricExp(code, b.base)
		if ok {
			return unit{dim: b.dim, scale: 1, exp: exp}, true
		}
	}
	return unit{}, false
}

func metricExp(code, base string) (int, bool) {
	if code == base {
		return 0, true
	}
	if !strings.HasSuffix(code, base) || len(code) <= len(base) {
		return 0, false
	}
	exp, ok := prefixes[code[:len(code)-len(base)]]
	return exp, ok
}
