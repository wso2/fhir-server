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

package ucum

import (
	"math"
	"testing"
)

func TestConvertClinicalEquivalents(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		v1      float64
		c1      string
		v2      float64
		c2      string
		wantDim string
	}{
		{"gram and milligram", 1, "g", 1000, "mg", "g"},
		{"kilogram and gram", 1, "kg", 1000, "g", "g"},
		{"microgram spellings", 1, "ug", 1, "µg", "g"},
		{"microgram greek mu", 1, "ug", 1, "μg", "g"},
		{"nanogram and milligram", 1e6, "ng", 1, "mg", "g"},
		{"liter and deciliter", 1, "L", 10, "dL", "L"},
		{"milliliter and microliter", 1, "mL", 1000, "uL", "L"},
		{"microliter spellings", 1, "uL", 1, "µL", "L"},
		{"meter and millimeter", 1, "m", 1000, "mm", "m"},
		{"minute and second", 1, "min", 60, "s", "s"},
		{"hour and minute", 1, "h", 60, "min", "s"},
		{"day and hour", 1, "d", 24, "h", "s"},
		{"mole and millimole", 1, "mol", 1000, "mmol", "mol"},
		{"micromole spellings", 1, "umol", 1, "µmol", "mol"},
		{"nanomole and micromole", 1000, "nmol", 1, "umol", "mol"},
		{"kilopascal and pascal", 1, "kPa", 1000, "Pa", "Pa"},
		{"hemoglobin g/dL and g/L", 13.5, "g/dL", 135, "g/L", "g/L"},
		{"hemoglobin mg/dL and g/L", 13500, "mg/dL", 135, "g/L", "g/L"},
		{"wbc 10*9/L and 10*3/uL", 7.5, "10*9/L", 7.5, "10*3/uL", "1/L"},
		{"wbc 10*9/L and per microliter", 7.5, "10*9/L", 7500, "1/uL", "1/L"},
		{"wbc per microliter slash form", 7500, "/uL", 7.5, "10*9/L", "1/L"},
		{"celsius and kelvin", 0, "Cel", 273.15, "K", "K"},
		{"body temperature C and F", 37, "Cel", 98.6, "[degF]", "K"},
		{"freezing F and C", 32, "[degF]", 0, "Cel", "K"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, d1, ok1 := Convert(tc.v1, tc.c1)
			b, d2, ok2 := Convert(tc.v2, tc.c2)
			if !ok1 || !ok2 {
				t.Fatalf("Convert(%v %q) ok=%v, Convert(%v %q) ok=%v", tc.v1, tc.c1, ok1, tc.v2, tc.c2, ok2)
			}
			if d1 != tc.wantDim || d2 != tc.wantDim {
				t.Fatalf("dimensions %q and %q, want %q", d1, d2, tc.wantDim)
			}
			if Round6(a) != Round6(b) {
				t.Fatalf("canonical %v (%s) vs %v (%s)", a, tc.c1, b, tc.c2)
			}
		})
	}
}

func TestConvertPressureSameConstant(t *testing.T) {
	t.Parallel()
	mm, dim, ok := Convert(120, "mm[Hg]")
	if !ok || dim != "Pa" {
		t.Fatalf("120 mm[Hg] = %v %q ok=%v", mm, dim, ok)
	}
	// 120 mm[Hg] = 120 * 133.322 Pa = 15.99864 kPa.
	kpa, dim2, ok2 := Convert(mm/1000, "kPa")
	if !ok2 || dim2 != "Pa" {
		t.Fatalf("equivalent kPa ok=%v dim=%q", ok2, dim2)
	}
	if Round6(mm) != Round6(kpa) {
		t.Fatalf("mm[Hg] %v Pa vs kPa %v Pa", mm, kpa)
	}
	if Round6(mm) != 15998.64 {
		t.Fatalf("120 mm[Hg] = %v Pa, want 15998.64", Round6(mm))
	}
}

func TestMolarNotMassConcentration(t *testing.T) {
	t.Parallel()
	_, mol, ok1 := Convert(5.5, "mmol/L")
	_, mass, ok2 := Convert(99, "mg/dL")
	if !ok1 || !ok2 {
		t.Fatalf("expected both codes to convert, ok=%v %v", ok1, ok2)
	}
	if mol == mass {
		t.Fatalf("mmol/L and mg/dL share dimension %q; they measure different quantities", mol)
	}
	if mol != "mol/L" || mass != "g/L" {
		t.Fatalf("dimensions %q and %q, want mol/L and g/L", mol, mass)
	}
}

func TestConvertNotConvertible(t *testing.T) {
	t.Parallel()
	for _, code := range []string{
		"", "MG", "G", "CEL", "pa", "foo", "{score}", "g/dL/h", "10*/L", "10*x/L",
		"Cel/L", "mmol/mg", "/min", "a",
	} {
		if _, _, ok := Convert(1, code); ok {
			t.Errorf("Convert(1, %q) = ok, want not convertible", code)
		}
	}
}

func TestCaseSensitive(t *testing.T) {
	t.Parallel()
	if _, dim, ok := Convert(1, "mg"); !ok || dim != "g" {
		t.Fatalf("mg: ok=%v dim=%q", ok, dim)
	}
	if _, _, ok := Convert(1, "MG"); ok {
		t.Fatal("MG must not case-fold to mg")
	}
	if _, _, ok := Convert(1, "mG"); ok {
		t.Fatal("mG must not case-fold to mg")
	}
}

func TestTemperatureBandConvertsEnds(t *testing.T) {
	t.Parallel()
	low, high, dim, ok := CanonicalBand("eq", 37, "Cel")
	if !ok || dim != "K" {
		t.Fatalf("band ok=%v dim=%q", ok, dim)
	}
	eps := 37 * 1e-7
	wantLo := Round6(37 - eps + 273.15)
	wantHi := Round6(37 + eps + 273.15)
	if low != wantLo || high != wantHi {
		t.Fatalf("band [%v, %v], want converted ends [%v, %v]", low, high, wantLo, wantHi)
	}
	center := 37 + 273.15
	wrongEps := math.Abs(center) * 1e-7
	wrongLo := Round6(center - wrongEps)
	if low == wrongLo {
		t.Fatalf("band low %v matches ±1e-7 around the converted point %v", low, wrongLo)
	}
}

func TestApproximateWidensAfterConversion(t *testing.T) {
	t.Parallel()
	low, high, dim, ok := CanonicalBand("ap", 120, "mm[Hg]")
	if !ok || dim != "Pa" {
		t.Fatalf("ap band ok=%v dim=%q", ok, dim)
	}
	center, _, _ := Convert(120, "mm[Hg]")
	if math.Abs(low/center-0.9) > 1e-6 || math.Abs(high/center-1.1) > 1e-6 {
		t.Fatalf("ap120 mm[Hg] band [%v, %v] is not ±10%% of %v", low, high, center)
	}
	// 108–132 mm[Hg], in pascals.
	wantLo, _, okLo := Convert(108, "mm[Hg]")
	wantHi, _, okHi := Convert(132, "mm[Hg]")
	if !okLo || !okHi {
		t.Fatal("expected 108 and 132 mm[Hg] to convert")
	}
	if math.Abs(low-wantLo) > 0.01 || math.Abs(high-wantHi) > 0.01 {
		t.Fatalf("band [%v, %v], want about [%v, %v]", low, high, wantLo, wantHi)
	}
}

func TestEqBandIsPrecisionNotApproximate(t *testing.T) {
	t.Parallel()
	low, high := SearchBand("eq", 120)
	eps := 120 * 1e-7
	if low != Round6(120-eps) || high != Round6(120+eps) {
		t.Fatalf("eq band [%v, %v], want precision ±1e-7", low, high)
	}
	apLo, apHi := SearchBand("ap", 120)
	if !(apLo < 108.001 && apHi > 131.999) {
		t.Fatalf("ap band [%v, %v], want about [108, 132]", apLo, apHi)
	}
}
