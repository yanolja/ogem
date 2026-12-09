package routing

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"
)

func boolPtr(v bool) *bool { return &v }

func floatPtr(v float64) *float64 { return &v }

func TestSortOrderParseStringJSON(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		want      SortOrder
		wantStr   string
		wantError bool
	}{
		{name: "empty defaults", input: "", want: SortDefault, wantStr: ""},
		{name: "whitespace defaults", input: "   ", want: SortDefault, wantStr: ""},
		{name: "price", input: "price", want: SortPrice, wantStr: "price"},
		{name: "latency mixed case", input: "  LaTeNcY ", want: SortLatency, wantStr: "latency"},
		{name: "throughput", input: "throughput", want: SortThroughput, wantStr: "throughput"},
		{name: "unknown fails closed", input: "cheapest", wantError: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSortOrder(tc.input)
			if tc.wantError {
				if err == nil {
					t.Fatalf("ParseSortOrder(%q) expected error, got %v", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSortOrder(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("ParseSortOrder(%q) = %v, want %v", tc.input, got, tc.want)
			}
			if got.String() != tc.wantStr {
				t.Fatalf("String() = %q, want %q", got.String(), tc.wantStr)
			}

			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("MarshalJSON(%v) unexpected error: %v", got, err)
			}
			var decoded SortOrder
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("UnmarshalJSON(%s) unexpected error: %v", raw, err)
			}
			if decoded != got {
				t.Fatalf("JSON round-trip = %v, want %v", decoded, got)
			}
		})
	}

	t.Run("invalid enum string and marshal", func(t *testing.T) {
		invalid := SortOrder(99)
		if got := invalid.String(); got != "SortOrder(99)" {
			t.Fatalf("invalid String() = %q, want SortOrder(99)", got)
		}
		if _, err := json.Marshal(invalid); err == nil {
			t.Fatal("MarshalJSON on invalid SortOrder expected error, got nil")
		}
	})

	t.Run("unmarshal null, object form, and invalid JSON", func(t *testing.T) {
		s := SortPrice
		if err := json.Unmarshal([]byte("null"), &s); err != nil {
			t.Fatalf("UnmarshalJSON(null) unexpected error: %v", err)
		}
		if s != SortDefault {
			t.Fatalf("UnmarshalJSON(null) = %v, want SortDefault", s)
		}

		if err := json.Unmarshal([]byte(`{"by":"throughput","partition":"none"}`), &s); err != nil {
			t.Fatalf("UnmarshalJSON(object) unexpected error: %v", err)
		}
		if s != SortThroughput {
			t.Fatalf("UnmarshalJSON(object) = %v, want SortThroughput", s)
		}

		for _, bad := range []string{"123", `"bogus"`, `{"by":"bogus"}`, `{"by":"price","partition":"invalid"}`, `{"by":{"by":"price"}}`} {
			if err := json.Unmarshal([]byte(bad), &s); err == nil {
				t.Fatalf("UnmarshalJSON(%s) expected error, got nil", bad)
			}
		}
	})
}

func TestSortPartitionAndSortSpecJSON(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		want      SortPartition
		wantStr   string
		wantError bool
	}{
		{name: "empty defaults", input: "", want: SortPartitionDefault, wantStr: ""},
		{name: "whitespace defaults", input: "   ", want: SortPartitionDefault, wantStr: ""},
		{name: "model", input: "model", want: SortPartitionModel, wantStr: "model"},
		{name: "none mixed case", input: "  NoNe ", want: SortPartitionNone, wantStr: "none"},
		{name: "unknown fails closed", input: "provider", wantError: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSortPartition(tc.input)
			if tc.wantError {
				if err == nil {
					t.Fatalf("ParseSortPartition(%q) expected error, got %v", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSortPartition(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("ParseSortPartition(%q) = %v, want %v", tc.input, got, tc.want)
			}
			if got.String() != tc.wantStr {
				t.Fatalf("String() = %q, want %q", got.String(), tc.wantStr)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("MarshalJSON(%v) unexpected error: %v", got, err)
			}
			var decoded SortPartition
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("UnmarshalJSON(%s) unexpected error: %v", raw, err)
			}
			if decoded != got {
				t.Fatalf("JSON round-trip = %v, want %v", decoded, got)
			}
		})
	}

	t.Run("SortPartition invalid enum and JSON edge cases", func(t *testing.T) {
		invalid := SortPartition(77)
		if got := invalid.String(); got != "SortPartition(77)" {
			t.Fatalf("invalid String() = %q, want SortPartition(77)", got)
		}
		if _, err := json.Marshal(invalid); err == nil {
			t.Fatal("MarshalJSON on invalid SortPartition expected error, got nil")
		}

		p := SortPartitionNone
		if err := json.Unmarshal([]byte("null"), &p); err != nil {
			t.Fatalf("UnmarshalJSON(null) unexpected error: %v", err)
		}
		if p != SortPartitionDefault {
			t.Fatalf("UnmarshalJSON(null) = %v, want SortPartitionDefault", p)
		}
		if err := json.Unmarshal([]byte("123"), &p); err == nil {
			t.Fatal("UnmarshalJSON(123) expected error")
		}
		if err := json.Unmarshal([]byte(`"other"`), &p); err == nil {
			t.Fatal(`UnmarshalJSON("other") expected error`)
		}
	})

	t.Run("SortSpec polymorphic string and object forms", func(t *testing.T) {
		specCases := []struct {
			name    string
			raw     string
			want    SortSpec
			wantOut string
		}{
			{name: "null", raw: `null`, want: SortSpec{}, wantOut: `""`},
			{name: "string price", raw: `"price"`, want: SortSpec{By: SortPrice}, wantOut: `"price"`},
			{name: "object by and partition none", raw: `{"by":"throughput","partition":"none"}`, want: SortSpec{By: SortThroughput, Partition: SortPartitionNone}, wantOut: `{"by":"throughput","partition":"none"}`},
			{name: "object by and partition model", raw: `{"by":"latency","partition":"model"}`, want: SortSpec{By: SortLatency, Partition: SortPartitionModel}, wantOut: `{"by":"latency","partition":"model"}`},
			{name: "object by only marshals as string", raw: `{"by":"price"}`, want: SortSpec{By: SortPrice}, wantOut: `"price"`},
			{name: "object partition only", raw: `{"partition":"none"}`, want: SortSpec{Partition: SortPartitionNone}, wantOut: `{"partition":"none"}`},
			{name: "empty object", raw: `{}`, want: SortSpec{}, wantOut: `""`},
		}
		for _, tc := range specCases {
			t.Run(tc.name, func(t *testing.T) {
				var got SortSpec
				if err := json.Unmarshal([]byte(tc.raw), &got); err != nil {
					t.Fatalf("Unmarshal(%s) failed: %v", tc.raw, err)
				}
				if got != tc.want {
					t.Fatalf("Unmarshal(%s) = %+v, want %+v", tc.raw, got, tc.want)
				}
				encoded, err := json.Marshal(got)
				if err != nil {
					t.Fatalf("Marshal(%+v) failed: %v", got, err)
				}
				if string(encoded) != tc.wantOut {
					t.Fatalf("Marshal(%+v) = %s, want %s", got, encoded, tc.wantOut)
				}
			})
		}

		if _, err := json.Marshal(SortSpec{By: SortOrder(99)}); err == nil {
			t.Fatal("Marshal invalid SortSpec.By expected error")
		}
		if _, err := json.Marshal(SortSpec{By: SortPrice, Partition: SortPartition(99)}); err == nil {
			t.Fatal("Marshal invalid SortSpec.Partition expected error")
		}
		for _, bad := range []string{`{"by":123}`, `{"partition":false}`, `{"by":"bad"}`, `{"partition":"bad"}`, `[]`, `true`} {
			var got SortSpec
			if err := json.Unmarshal([]byte(bad), &got); err == nil {
				t.Fatalf("Unmarshal(%s) expected error, got %+v", bad, got)
			}
		}
	})
}

func TestDataPolicyParseStringJSON(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		want      DataPolicy
		wantStr   string
		wantError bool
	}{
		{name: "empty defaults", input: "", want: DataPolicyDefault, wantStr: ""},
		{name: "allow", input: "allow", want: DataPolicyAllow, wantStr: "allow"},
		{name: "deny uppercase", input: " DENY ", want: DataPolicyDeny, wantStr: "deny"},
		{name: "unknown fails closed", input: "opt-out", wantError: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseDataPolicy(tc.input)
			if tc.wantError {
				if err == nil {
					t.Fatalf("ParseDataPolicy(%q) expected error, got %v", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseDataPolicy(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("ParseDataPolicy(%q) = %v, want %v", tc.input, got, tc.want)
			}
			if got.String() != tc.wantStr {
				t.Fatalf("String() = %q, want %q", got.String(), tc.wantStr)
			}

			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("MarshalJSON(%v) unexpected error: %v", got, err)
			}
			var decoded DataPolicy
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("UnmarshalJSON(%s) unexpected error: %v", raw, err)
			}
			if decoded != got {
				t.Fatalf("JSON round-trip = %v, want %v", decoded, got)
			}
		})
	}

	t.Run("invalid enum and JSON edge cases", func(t *testing.T) {
		invalid := DataPolicy(42)
		if got := invalid.String(); got != "DataPolicy(42)" {
			t.Fatalf("invalid String() = %q, want DataPolicy(42)", got)
		}
		if _, err := json.Marshal(invalid); err == nil {
			t.Fatal("MarshalJSON on invalid DataPolicy expected error, got nil")
		}

		p := DataPolicyDeny
		if err := json.Unmarshal([]byte("null"), &p); err != nil {
			t.Fatalf("UnmarshalJSON(null) unexpected error: %v", err)
		}
		if p != DataPolicyDefault {
			t.Fatalf("UnmarshalJSON(null) = %v, want DataPolicyDefault", p)
		}
		if err := json.Unmarshal([]byte("true"), &p); err == nil {
			t.Fatal("UnmarshalJSON(true) expected error, got nil")
		}
		if err := json.Unmarshal([]byte(`"maybe"`), &p); err == nil {
			t.Fatal(`UnmarshalJSON("maybe") expected error, got nil`)
		}
	})
}

func TestProviderPreferencesJSONRoundTrip(t *testing.T) {
	payload := `{
		"order": ["anthropic", "openai"],
		"only": ["anthropic", "openai", "vertex"],
		"ignore": ["groq"],
		"allow_fallbacks": false,
		"sort": "latency",
		"zdr": true,
		"data_collection": "deny",
		"max_price": {"prompt": 3.5, "completion": 15.0}
	}`
	var prefs ProviderPreferences
	if err := json.Unmarshal([]byte(payload), &prefs); err != nil {
		t.Fatalf("Unmarshal ProviderPreferences failed: %v", err)
	}
	if prefs.Sort != SortLatency {
		t.Fatalf("Sort = %v, want SortLatency", prefs.Sort)
	}
	if prefs.DataCollection != DataPolicyDeny {
		t.Fatalf("DataCollection = %v, want DataPolicyDeny", prefs.DataCollection)
	}
	if !prefs.ZDR || prefs.AllowFallbacks == nil || *prefs.AllowFallbacks {
		t.Fatalf("unexpected ZDR/AllowFallbacks: %+v", prefs)
	}
	if prefs.MaxPrice == nil || prefs.MaxPrice.Prompt != 3.5 || prefs.MaxPrice.Completion != 15.0 {
		t.Fatalf("unexpected MaxPrice: %+v", prefs.MaxPrice)
	}

	encoded, err := json.Marshal(prefs)
	if err != nil {
		t.Fatalf("Marshal ProviderPreferences failed: %v", err)
	}
	var roundTrip ProviderPreferences
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatalf("Re-unmarshal failed: %v", err)
	}
	if !reflect.DeepEqual(prefs, roundTrip) {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", roundTrip, prefs)
	}

	t.Run("extended OpenRouter fields and polymorphic sort object round-trip", func(t *testing.T) {
		extPayload := `{
			"order": ["anthropic", "bedrock"],
			"allow_fallbacks": false,
			"sort": {"by": "throughput", "partition": "none"},
			"require_parameters": true,
			"quantizations": ["fp8", "bf16"],
			"max_price": {"prompt": "0.000005", "completion": 12.5, "image": "0.04", "request": 0.001},
			"preferred_min_throughput": {"p50": 80, "p90": 40},
			"preferred_max_latency": 1.5
		}`
		var ext ProviderPreferences
		if err := json.Unmarshal([]byte(extPayload), &ext); err != nil {
			t.Fatalf("Unmarshal extended ProviderPreferences failed: %v", err)
		}
		if ext.Sort != SortThroughput || ext.SortPartition != SortPartitionNone {
			t.Fatalf("Sort/SortPartition = %v/%v, want throughput/none", ext.Sort, ext.SortPartition)
		}
		if !ext.RequireParameters {
			t.Fatal("RequireParameters = false, want true")
		}
		if !reflect.DeepEqual(ext.Quantizations, []string{"fp8", "bf16"}) {
			t.Fatalf("Quantizations = %v", ext.Quantizations)
		}
		if ext.MaxPrice == nil || !ext.MaxPrice.HasPrompt || ext.MaxPrice.Prompt != 0.000005 ||
			!ext.MaxPrice.HasCompletion || ext.MaxPrice.Completion != 12.5 ||
			ext.MaxPrice.Image == nil || *ext.MaxPrice.Image != 0.04 ||
			ext.MaxPrice.Request == nil || *ext.MaxPrice.Request != 0.001 {
			t.Fatalf("unexpected MaxPrice: %+v", ext.MaxPrice)
		}
		if v, ok := ext.PreferredMinThroughput.EffectiveValue(); !ok || v != 80 {
			t.Fatalf("PreferredMinThroughput.EffectiveValue() = (%v, %v), want (80, true)", v, ok)
		}
		if v, ok := ext.PreferredMaxLatency.EffectiveValue(); !ok || v != 1.5 {
			t.Fatalf("PreferredMaxLatency.EffectiveValue() = (%v, %v), want (1.5, true)", v, ok)
		}

		raw, err := json.Marshal(ext)
		if err != nil {
			t.Fatalf("Marshal extended ProviderPreferences failed: %v", err)
		}
		var rt ProviderPreferences
		if err := json.Unmarshal(raw, &rt); err != nil {
			t.Fatalf("Re-unmarshal extended ProviderPreferences failed: %v", err)
		}
		if !reflect.DeepEqual(ext, rt) {
			t.Fatalf("extended round-trip mismatch:\ngot:  %+v\nwant: %+v", rt, ext)
		}

		// Null resets ProviderPreferences cleanly.
		if err := json.Unmarshal([]byte("null"), &rt); err != nil {
			t.Fatalf("Unmarshal null ProviderPreferences failed: %v", err)
		}
		if !reflect.DeepEqual(rt, ProviderPreferences{}) {
			t.Fatalf("Unmarshal null did not clear ProviderPreferences: %+v", rt)
		}

		// Invalid preferences fail closed on MarshalJSON and UnmarshalJSON.
		if _, err := json.Marshal(ProviderPreferences{SortPartition: SortPartition(9)}); err == nil {
			t.Fatal("Marshal invalid SortPartition expected error")
		}
		if err := json.Unmarshal([]byte(`{"sort":{"by":"price","partition":"invalid"}}`), &rt); err == nil {
			t.Fatal("Unmarshal invalid sort.partition expected error")
		}
	})
}

func sampleCandidates() []EndpointCandidate {
	return []EndpointCandidate{
		{
			Index:             0,
			Provider:          "openai",
			Region:            "us-east",
			ZeroDataRetention: false,
			HasPricing:        true,
			InputPricePer1M:   2.0,
			OutputPricePer1M:  10.0,
			Latency:           120 * time.Millisecond,
			ThroughputTPS:     85.0,
		},
		{
			Index:             1,
			Provider:          "anthropic",
			Region:            "us-west",
			ZeroDataRetention: true,
			HasPricing:        true,
			InputPricePer1M:   3.0,
			OutputPricePer1M:  15.0,
			Latency:           90 * time.Millisecond,
			ThroughputTPS:     70.0,
		},
		{
			Index:             2,
			Provider:          "vertex",
			Region:            "us-central1",
			ZeroDataRetention: true,
			HasPricing:        true,
			InputPricePer1M:   1.5,
			OutputPricePer1M:  6.0,
			Latency:           150 * time.Millisecond,
			ThroughputTPS:     110.0,
		},
		{
			Index:             3,
			Provider:          "groq",
			Region:            "us-east",
			ZeroDataRetention: false,
			HasPricing:        true,
			InputPricePer1M:   0.5,
			OutputPricePer1M:  1.0,
			Latency:           40 * time.Millisecond,
			ThroughputTPS:     350.0,
		},
	}
}

func candidateIndices(cs []EndpointCandidate) []int {
	out := make([]int, len(cs))
	for i, c := range cs {
		out[i] = c.Index
	}
	return out
}

func TestFilterAndRankCandidates(t *testing.T) {
	tests := []struct {
		name       string
		candidates []EndpointCandidate
		prefs      ProviderPreferences
		wantIdx    []int
		wantErr    error
		anyErr     bool
	}{
		{
			name:       "zero preferences preserves original order",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{},
			wantIdx:    []int{0, 1, 2, 3},
		},
		{
			name:       "only allowlist case-insensitive",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{Only: []string{"Anthropic", "VERTEX"}},
			wantIdx:    []int{1, 2},
		},
		{
			name:       "only with provider/region slug",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{Only: []string{"vertex/us-central1"}},
			wantIdx:    []int{2},
		},
		{
			name:       "ignore denylist",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{Ignore: []string{"groq", "openai"}},
			wantIdx:    []int{1, 2},
		},
		{
			name:       "only and ignore combined",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Only:   []string{"openai", "anthropic", "vertex"},
				Ignore: []string{"openai"},
			},
			wantIdx: []int{1, 2},
		},
		{
			name:       "zdr true filters out non-ZDR providers",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{ZDR: true},
			wantIdx:    []int{1, 2},
		},
		{
			name:       "data_collection deny enforces ZDR",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{DataCollection: DataPolicyDeny},
			wantIdx:    []int{1, 2},
		},
		{
			name:       "data_collection allow keeps all",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{DataCollection: DataPolicyAllow},
			wantIdx:    []int{0, 1, 2, 3},
		},
		{
			name:       "max_price prompt and completion filter",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				MaxPrice: &PriceLimit{Prompt: 2.0, Completion: 10.0},
			},
			wantIdx: []int{0, 2, 3},
		},
		{
			name:       "max_price completion only leaves prompt uncapped",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				MaxPrice: &PriceLimit{Completion: 6.0},
			},
			wantIdx: []int{2, 3},
		},
		{
			name:       "order ranks preferred first and keeps fallbacks by default",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Order: []string{"vertex", "anthropic", "vertex"}, // duplicate preserves earliest rank
			},
			wantIdx: []int{2, 1, 0, 3},
		},
		{
			name:       "order with allow_fallbacks false keeps all listed ordered providers without spilling to unlisted",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Order:          []string{"anthropic", "openai"},
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{1, 0},
		},
		{
			name:       "only with allow_fallbacks false keeps all listed only providers without spilling to unlisted",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Only:           []string{"anthropic", "vertex"},
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{1, 2},
		},
		{
			name:       "only and order with allow_fallbacks false keeps ordered intersection",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Only:           []string{"anthropic", "openai", "vertex"},
				Order:          []string{"vertex", "anthropic"},
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{2, 1},
		},
		{
			name:       "order with allow_fallbacks true keeps fallbacks",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Order:          []string{"anthropic", "openai"},
				AllowFallbacks: boolPtr(true),
			},
			wantIdx: []int{1, 0, 2, 3},
		},
		{
			name:       "order with allow_fallbacks false and no matching ordered provider fails closed",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Order:          []string{"nonexistent"},
				AllowFallbacks: boolPtr(false),
			},
			wantErr: ErrNoMatchingProvider,
		},
		{
			name:       "allow_fallbacks false without order or only truncates to single top-ranked candidate",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{0},
		},
		{
			name:       "allow_fallbacks false without order or only respects sort and returns single best candidate",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				AllowFallbacks: boolPtr(false),
				Sort:           SortLatency,
			},
			wantIdx: []int{3},
		},
		{
			name: "allow_fallbacks false with multi-region single-provider order keeps provider regions sorted without spilling to unlisted",
			candidates: []EndpointCandidate{
				{Index: 0, Provider: "openai", Region: "us-east", HasPricing: true, InputPricePer1M: 4, OutputPricePer1M: 12},
				{Index: 1, Provider: "openai", Region: "eu-west", HasPricing: true, InputPricePer1M: 2, OutputPricePer1M: 6},
				{Index: 2, Provider: "groq", Region: "us-east", HasPricing: true, InputPricePer1M: 0.5, OutputPricePer1M: 0.5},
			},
			prefs: ProviderPreferences{
				Order:          []string{"openai"},
				Sort:           SortPrice,
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{1, 0},
		},
		{
			name: "allow_fallbacks false with specific provider/region order pins to that region",
			candidates: []EndpointCandidate{
				{Index: 0, Provider: "openai", Region: "us-east", HasPricing: true, InputPricePer1M: 4, OutputPricePer1M: 12},
				{Index: 1, Provider: "openai", Region: "eu-west", HasPricing: true, InputPricePer1M: 2, OutputPricePer1M: 6},
				{Index: 2, Provider: "groq", Region: "us-east", HasPricing: true, InputPricePer1M: 0.5, OutputPricePer1M: 0.5},
			},
			prefs: ProviderPreferences{
				Order:          []string{"openai/eu-west"},
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{1},
		},
		{
			name:       "sort by price ascending",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{Sort: SortPrice},
			wantIdx:    []int{3, 2, 0, 1},
		},
		{
			name:       "sort by latency ascending",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{Sort: SortLatency},
			wantIdx:    []int{3, 1, 0, 2},
		},
		{
			name:       "sort by throughput descending",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{Sort: SortThroughput},
			wantIdx:    []int{3, 2, 0, 1},
		},
		{
			name: "order takes priority over sort, sort applies within ties and non-ordered",
			candidates: []EndpointCandidate{
				{Index: 0, Provider: "openai", Region: "us-east", InputPricePer1M: 4, OutputPricePer1M: 12, Latency: 200 * time.Millisecond},
				{Index: 1, Provider: "openai", Region: "eu-west", InputPricePer1M: 2, OutputPricePer1M: 6, Latency: 80 * time.Millisecond},
				{Index: 2, Provider: "vertex", Region: "us-central1", InputPricePer1M: 1, OutputPricePer1M: 2, Latency: 50 * time.Millisecond},
				{Index: 3, Provider: "groq", Region: "us-east", InputPricePer1M: 0.5, OutputPricePer1M: 0.5, Latency: 20 * time.Millisecond},
			},
			prefs: ProviderPreferences{
				Order: []string{"openai"},
				Sort:  SortPrice,
			},
			wantIdx: []int{1, 0, 3, 2},
		},
		{
			name: "deterministic tie-break on original Index",
			candidates: []EndpointCandidate{
				{Index: 5, Provider: "openai", Latency: 50 * time.Millisecond, ThroughputTPS: 100, InputPricePer1M: 1, OutputPricePer1M: 2},
				{Index: 2, Provider: "anthropic", Latency: 50 * time.Millisecond, ThroughputTPS: 100, InputPricePer1M: 1, OutputPricePer1M: 2},
				{Index: 9, Provider: "vertex", Latency: 50 * time.Millisecond, ThroughputTPS: 100, InputPricePer1M: 1, OutputPricePer1M: 2},
			},
			prefs:   ProviderPreferences{Sort: SortLatency},
			wantIdx: []int{2, 5, 9},
		},
		{
			name:       "empty candidates fails closed",
			candidates: nil,
			prefs:      ProviderPreferences{},
			wantErr:    ErrNoMatchingProvider,
		},
		{
			name:       "all filtered out fails closed with ErrNoMatchingProvider",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				ZDR:      true,
				MaxPrice: &PriceLimit{Prompt: 0.1},
			},
			wantErr: ErrNoMatchingProvider,
		},
		{
			name:       "only blank strings fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{Only: []string{"   "}},
			wantErr:    ErrNoMatchingProvider,
		},
		{
			name:       "invalid sort enum fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{Sort: SortOrder(9)},
			anyErr:     true,
		},
		{
			name:       "invalid sort partition enum fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{SortPartition: SortPartition(9)},
			anyErr:     true,
		},
		{
			name:       "invalid data policy enum fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{DataCollection: DataPolicy(9)},
			anyErr:     true,
		},
		{
			name:       "negative max price prompt fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{MaxPrice: &PriceLimit{Prompt: -1}},
			anyErr:     true,
		},
		{
			name:       "NaN max price completion fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{MaxPrice: &PriceLimit{Completion: math.NaN()}},
			anyErr:     true,
		},
		{
			name:       "Inf max price prompt fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{MaxPrice: &PriceLimit{Prompt: math.Inf(1)}},
			anyErr:     true,
		},
		{
			name:       "negative max price image fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{MaxPrice: &PriceLimit{Image: floatPtr(-0.1)}},
			anyErr:     true,
		},
		{
			name:       "NaN max price request fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{MaxPrice: &PriceLimit{Request: floatPtr(math.NaN())}},
			anyErr:     true,
		},
		{
			name:       "negative preferred_min_throughput fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{PreferredMinThroughput: &PercentileThreshold{Flat: floatPtr(-10)}},
			anyErr:     true,
		},
		{
			name:       "Inf preferred_max_latency fails closed",
			candidates: sampleCandidates(),
			prefs:      ProviderPreferences{PreferredMaxLatency: &PercentileThreshold{P90: floatPtr(math.Inf(1))}},
			anyErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origCopy := append([]EndpointCandidate(nil), tc.candidates...)
			got, err := FilterAndRankCandidates(tc.candidates, tc.prefs)

			// Input slice must never be mutated.
			if !reflect.DeepEqual(tc.candidates, origCopy) {
				t.Fatalf("FilterAndRankCandidates mutated caller slice")
			}

			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want errors.Is(_, %v)", err, tc.wantErr)
				}
				return
			}
			if tc.anyErr {
				if err == nil {
					t.Fatalf("expected error, got nil (result=%+v)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			gotIdx := candidateIndices(got)
			if !reflect.DeepEqual(gotIdx, tc.wantIdx) {
				t.Fatalf("ranked indices = %v, want %v", gotIdx, tc.wantIdx)
			}
		})
	}
}

func TestFilterAndRankCandidatesNaNMetricsAndProviderRegionOrder(t *testing.T) {
	candidates := []EndpointCandidate{
		{Index: 0, Provider: "openai", Region: "us-east", InputPricePer1M: math.NaN(), OutputPricePer1M: 1, ThroughputTPS: math.NaN()},
		{Index: 1, Provider: "openai", Region: "eu-west", InputPricePer1M: 1, OutputPricePer1M: 2, ThroughputTPS: 50},
		{Index: 2, Provider: "openai", Region: "ap-east", InputPricePer1M: math.NaN(), OutputPricePer1M: 1, ThroughputTPS: math.NaN()},
	}

	// NaN price fails MaxPrice ceiling (fail-closed).
	filtered, err := FilterAndRankCandidates(candidates, ProviderPreferences{
		MaxPrice: &PriceLimit{Prompt: 5.0},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(candidateIndices(filtered), []int{1}) {
		t.Fatalf("MaxPrice NaN filter = %v, want [1]", candidateIndices(filtered))
	}

	// NaN output price fails completion MaxPrice ceiling.
	nanOut := []EndpointCandidate{
		{Index: 0, Provider: "openai", InputPricePer1M: 1, OutputPricePer1M: math.NaN()},
	}
	if _, err := FilterAndRankCandidates(nanOut, ProviderPreferences{MaxPrice: &PriceLimit{Completion: 10}}); !errors.Is(err, ErrNoMatchingProvider) {
		t.Fatalf("expected ErrNoMatchingProvider for NaN output price, got %v", err)
	}

	// SortPrice puts NaN prices deterministically last, preserving Index tie-break.
	byPrice, err := FilterAndRankCandidates(candidates, ProviderPreferences{Sort: SortPrice})
	if err != nil {
		t.Fatalf("SortPrice error: %v", err)
	}
	if !reflect.DeepEqual(candidateIndices(byPrice), []int{1, 0, 2}) {
		t.Fatalf("SortPrice with NaN = %v, want [1 0 2]", candidateIndices(byPrice))
	}

	// SortThroughput puts NaN throughput deterministically last.
	byTPS, err := FilterAndRankCandidates(candidates, ProviderPreferences{Sort: SortThroughput})
	if err != nil {
		t.Fatalf("SortThroughput error: %v", err)
	}
	if !reflect.DeepEqual(candidateIndices(byTPS), []int{1, 0, 2}) {
		t.Fatalf("SortThroughput with NaN = %v, want [1 0 2]", candidateIndices(byTPS))
	}

	// Provider/region order rank takes precedence over provider-wide order rank when earlier.
	byRegionOrder, err := FilterAndRankCandidates(candidates, ProviderPreferences{
		Order: []string{"openai/ap-east", "", "openai/eu-west", "openai"},
	})
	if err != nil {
		t.Fatalf("Order error: %v", err)
	}
	if !reflect.DeepEqual(candidateIndices(byRegionOrder), []int{2, 1, 0}) {
		t.Fatalf("region order = %v, want [2 1 0]", candidateIndices(byRegionOrder))
	}
}

func TestPriceLimitZeroCeilingAndUnknownPricing(t *testing.T) {
	t.Run("NewPriceLimit nil and explicit zero", func(t *testing.T) {
		if pl := NewPriceLimit(nil, nil); pl != nil {
			t.Fatalf("NewPriceLimit(nil, nil) = %+v, want nil", pl)
		}
		pl := NewPriceLimit(floatPtr(0), nil)
		if pl == nil || !pl.HasPrompt || pl.Prompt != 0 || pl.HasCompletion {
			t.Fatalf("NewPriceLimit(&0, nil) = %+v", pl)
		}
		plBoth := NewPriceLimit(floatPtr(0), floatPtr(0))
		if plBoth == nil || !plBoth.HasPrompt || !plBoth.HasCompletion || plBoth.Prompt != 0 || plBoth.Completion != 0 {
			t.Fatalf("NewPriceLimit(&0, &0) = %+v", plBoth)
		}
	})

	t.Run("PriceLimit JSON preserves explicit zero ceilings and rejects invalid values", func(t *testing.T) {
		var prefs ProviderPreferences
		if err := json.Unmarshal([]byte(`{"max_price":{"prompt":0}}`), &prefs); err != nil {
			t.Fatalf("Unmarshal explicit zero prompt failed: %v", err)
		}
		if prefs.MaxPrice == nil || !prefs.MaxPrice.HasPrompt || prefs.MaxPrice.Prompt != 0 || prefs.MaxPrice.HasCompletion {
			t.Fatalf("unexpected MaxPrice after unmarshal: %+v", prefs.MaxPrice)
		}
		raw, err := json.Marshal(prefs)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}
		var rt ProviderPreferences
		if err := json.Unmarshal(raw, &rt); err != nil {
			t.Fatalf("Re-unmarshal failed: %v", err)
		}
		if !reflect.DeepEqual(prefs, rt) {
			t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", rt, prefs)
		}

		// Empty object imposes no ceilings.
		var emptyPL PriceLimit
		if err := json.Unmarshal([]byte(`{}`), &emptyPL); err != nil {
			t.Fatalf("Unmarshal empty PriceLimit failed: %v", err)
		}
		if emptyPL.HasPrompt || emptyPL.HasCompletion {
			t.Fatalf("empty PriceLimit should have no ceilings: %+v", emptyPL)
		}

		// Null resets cleanly.
		nonEmpty := PriceLimit{Prompt: 1.5, HasPrompt: true}
		if err := json.Unmarshal([]byte(`null`), &nonEmpty); err != nil {
			t.Fatalf("Unmarshal null PriceLimit failed: %v", err)
		}
		if nonEmpty.HasPrompt || nonEmpty.Prompt != 0 {
			t.Fatalf("null should clear PriceLimit: %+v", nonEmpty)
		}

		// Invalid JSON / negative values fail closed.
		for _, bad := range []string{`{"prompt":-1}`, `{"completion":-0.01}`, `{"prompt":"free"}`, `123`} {
			var p PriceLimit
			if err := json.Unmarshal([]byte(bad), &p); err == nil {
				t.Fatalf("Unmarshal(%s) expected error, got %+v", bad, p)
			}
		}
		if _, err := json.Marshal(PriceLimit{Prompt: -1}); err == nil {
			t.Fatal("Marshal negative prompt expected error")
		}
		if _, err := json.Marshal(PriceLimit{Completion: math.NaN()}); err == nil {
			t.Fatal("Marshal NaN completion expected error")
		}
	})

	candidates := []EndpointCandidate{
		{Index: 0, Provider: "unknown-a", Region: "us-east", HasPricing: false, InputPricePer1M: 0, OutputPricePer1M: 0},
		{Index: 1, Provider: "paid-cheap", Region: "us-east", HasPricing: true, InputPricePer1M: 0.5, OutputPricePer1M: 1.0},
		{Index: 2, Provider: "free-local", Region: "local", HasPricing: true, InputPricePer1M: 0, OutputPricePer1M: 0},
		{Index: 3, Provider: "free-prompt-paid-out", Region: "us-west", HasPricing: true, InputPricePer1M: 0, OutputPricePer1M: 4.0},
		{Index: 4, Provider: "unknown-b", Region: "eu-west", HasPricing: false, InputPricePer1M: 0, OutputPricePer1M: 0},
		{Index: 5, Provider: "legacy-paid", Region: "ap-east", HasPricing: false, InputPricePer1M: 2.0, OutputPricePer1M: 8.0},
	}

	t.Run("explicit zero prompt+completion ceiling accepts only known free endpoints", func(t *testing.T) {
		got, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			MaxPrice: NewPriceLimit(floatPtr(0), floatPtr(0)),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(got), []int{2}) {
			t.Fatalf("got %v, want [2] (only known $0/$0 endpoint)", candidateIndices(got))
		}
	})

	t.Run("explicit zero prompt ceiling leaves completion uncapped and excludes unknown pricing", func(t *testing.T) {
		var prefs ProviderPreferences
		if err := json.Unmarshal([]byte(`{"max_price":{"prompt":0}}`), &prefs); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		got, err := FilterAndRankCandidates(candidates, prefs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(got), []int{2, 3}) {
			t.Fatalf("got %v, want [2 3]", candidateIndices(got))
		}
	})

	t.Run("positive ceiling excludes unknown pricing rather than treating it as $0", func(t *testing.T) {
		got, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			MaxPrice: &PriceLimit{Prompt: 100.0, Completion: 100.0},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(got), []int{1, 2, 3, 5}) {
			t.Fatalf("got %v, want [1 2 3 5]", candidateIndices(got))
		}
	})

	t.Run("empty MaxPrice imposes no ceiling so unknown pricing survives", func(t *testing.T) {
		got, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			MaxPrice: &PriceLimit{},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(got), []int{0, 1, 2, 3, 4, 5}) {
			t.Fatalf("got %v, want [0 1 2 3 4 5]", candidateIndices(got))
		}
	})

	t.Run("SortPrice ranks known pricing ascending and places unknown pricing strictly last", func(t *testing.T) {
		got, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			Sort: SortPrice,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// Known ascending: 2 ($0), 1 ($1.5), 3 ($4), 5 ($10); unknown last by Index: 0, 4.
		if !reflect.DeepEqual(candidateIndices(got), []int{2, 1, 3, 5, 0, 4}) {
			t.Fatalf("SortPrice = %v, want [2 1 3 5 0 4]", candidateIndices(got))
		}
	})
}

func TestPercentileThresholdJSONAndEffectiveValue(t *testing.T) {
	var nilThreshold *PercentileThreshold
	if v, ok := nilThreshold.EffectiveValue(); ok || v != 0 {
		t.Fatalf("nil EffectiveValue() = (%v, %v), want (0, false)", v, ok)
	}

	empty := &PercentileThreshold{}
	if v, ok := empty.EffectiveValue(); ok || v != 0 {
		t.Fatalf("empty EffectiveValue() = (%v, %v), want (0, false)", v, ok)
	}

	t.Run("EffectiveValue precedence Flat > P50 > P75 > P90 > P99", func(t *testing.T) {
		cases := []struct {
			name string
			in   PercentileThreshold
			want float64
		}{
			{name: "flat wins", in: PercentileThreshold{Flat: floatPtr(10), P50: floatPtr(20)}, want: 10},
			{name: "p50 wins", in: PercentileThreshold{P50: floatPtr(50), P75: floatPtr(40), P90: floatPtr(30), P99: floatPtr(20)}, want: 50},
			{name: "p75 fallback", in: PercentileThreshold{P75: floatPtr(40), P90: floatPtr(30)}, want: 40},
			{name: "p90 fallback", in: PercentileThreshold{P90: floatPtr(30), P99: floatPtr(20)}, want: 30},
			{name: "p99 fallback", in: PercentileThreshold{P99: floatPtr(20)}, want: 20},
		}
		for _, tc := range cases {
			got, ok := tc.in.EffectiveValue()
			if !ok || got != tc.want {
				t.Fatalf("%s: EffectiveValue() = (%v, %v), want (%v, true)", tc.name, got, ok, tc.want)
			}
		}
	})

	t.Run("JSON round-trip for flat number, object, and null", func(t *testing.T) {
		var flat PercentileThreshold
		if err := json.Unmarshal([]byte(`75.5`), &flat); err != nil {
			t.Fatalf("Unmarshal flat failed: %v", err)
		}
		if flat.Flat == nil || *flat.Flat != 75.5 {
			t.Fatalf("unexpected flat threshold: %+v", flat)
		}
		rawFlat, err := json.Marshal(flat)
		if err != nil {
			t.Fatalf("Marshal flat failed: %v", err)
		}
		if string(rawFlat) != "75.5" {
			t.Fatalf("Marshal flat = %s, want 75.5", rawFlat)
		}

		var obj PercentileThreshold
		if err := json.Unmarshal([]byte(`{"p50":100,"p75":80,"p90":60,"p99":40}`), &obj); err != nil {
			t.Fatalf("Unmarshal object failed: %v", err)
		}
		rawObj, err := json.Marshal(obj)
		if err != nil {
			t.Fatalf("Marshal object failed: %v", err)
		}
		var objRT PercentileThreshold
		if err := json.Unmarshal(rawObj, &objRT); err != nil {
			t.Fatalf("Re-unmarshal object failed: %v", err)
		}
		if !reflect.DeepEqual(obj, objRT) {
			t.Fatalf("object round-trip mismatch:\ngot:  %+v\nwant: %+v", objRT, obj)
		}

		if err := json.Unmarshal([]byte(`null`), &objRT); err != nil {
			t.Fatalf("Unmarshal null failed: %v", err)
		}
		if _, ok := objRT.EffectiveValue(); ok {
			t.Fatalf("null should clear threshold: %+v", objRT)
		}
	})

	t.Run("invalid values fail closed", func(t *testing.T) {
		for _, bad := range []string{`-1`, `{"p50":-0.5}`, `{"p75":"fast"}`, `"50"`, `true`, `[]`} {
			var th PercentileThreshold
			if err := json.Unmarshal([]byte(bad), &th); err == nil {
				t.Fatalf("Unmarshal(%s) expected error, got %+v", bad, th)
			}
		}
		if _, err := json.Marshal(PercentileThreshold{Flat: floatPtr(-1)}); err == nil {
			t.Fatal("Marshal negative Flat expected error")
		}
		if _, err := json.Marshal(PercentileThreshold{P99: floatPtr(math.NaN())}); err == nil {
			t.Fatal("Marshal NaN P99 expected error")
		}
	})
}

func TestPriceLimitFlexibleStringsAndImageRequestCaps(t *testing.T) {
	t.Run("flexible numeric strings and image/request JSON round-trip", func(t *testing.T) {
		var pl PriceLimit
		payload := `{"prompt":"0.000005","completion":" 12.5 ","image":"0.04","request":"0"}`
		if err := json.Unmarshal([]byte(payload), &pl); err != nil {
			t.Fatalf("Unmarshal numeric strings failed: %v", err)
		}
		if !pl.HasPrompt || pl.Prompt != 0.000005 || !pl.HasCompletion || pl.Completion != 12.5 {
			t.Fatalf("unexpected token ceilings: %+v", pl)
		}
		if pl.Image == nil || *pl.Image != 0.04 || pl.Request == nil || *pl.Request != 0 {
			t.Fatalf("unexpected image/request ceilings: %+v", pl)
		}
		encoded, err := json.Marshal(pl)
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}
		var rt PriceLimit
		if err := json.Unmarshal(encoded, &rt); err != nil {
			t.Fatalf("Re-unmarshal failed: %v", err)
		}
		if !reflect.DeepEqual(pl, rt) {
			t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", rt, pl)
		}

		// Null fields leave dimensions uncapped.
		var nullFields PriceLimit
		if err := json.Unmarshal([]byte(`{"prompt":null,"completion":null,"image":null,"request":null}`), &nullFields); err != nil {
			t.Fatalf("Unmarshal null fields failed: %v", err)
		}
		if nullFields.HasPrompt || nullFields.HasCompletion || nullFields.Image != nil || nullFields.Request != nil {
			t.Fatalf("null fields should remain uncapped: %+v", nullFields)
		}

		// Invalid strings/values fail closed.
		for _, bad := range []string{
			`{"prompt":""}`,
			`{"prompt":"   "}`,
			`{"prompt":"NaN"}`,
			`{"prompt":"Inf"}`,
			`{"prompt":"-1"}`,
			`{"image":"-0.01"}`,
			`{"request":"nope"}`,
			`{"image":true}`,
			`{"request":[]}`,
		} {
			var p PriceLimit
			if err := json.Unmarshal([]byte(bad), &p); err == nil {
				t.Fatalf("Unmarshal(%s) expected error, got %+v", bad, p)
			}
		}
		if _, err := json.Marshal(PriceLimit{Image: floatPtr(-1)}); err == nil {
			t.Fatal("Marshal negative Image expected error")
		}
		if _, err := json.Marshal(PriceLimit{Request: floatPtr(math.Inf(1))}); err == nil {
			t.Fatal("Marshal Inf Request expected error")
		}
	})

	t.Run("Image and Request caps filter candidates fail-closed", func(t *testing.T) {
		candidates := []EndpointCandidate{
			{Index: 0, Provider: "unknown", HasPricing: false},
			{Index: 1, Provider: "free-img", HasPricing: true, ImagePrice: 0, RequestPrice: 0},
			{Index: 2, Provider: "cheap-img", HasPricing: false, ImagePrice: 0.02, RequestPrice: 0.005},
			{Index: 3, Provider: "expensive-img", HasPricing: true, ImagePrice: 0.08, RequestPrice: 0.02},
			{Index: 4, Provider: "nan-img", HasPricing: true, ImagePrice: math.NaN(), RequestPrice: math.NaN()},
		}

		gotImg, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			MaxPrice: &PriceLimit{Image: floatPtr(0.05)},
		})
		if err != nil {
			t.Fatalf("Image cap unexpected error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(gotImg), []int{1, 2}) {
			t.Fatalf("Image cap survivors = %v, want [1 2]", candidateIndices(gotImg))
		}

		gotReq, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			MaxPrice: &PriceLimit{Request: floatPtr(0.005)},
		})
		if err != nil {
			t.Fatalf("Request cap unexpected error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(gotReq), []int{1, 2}) {
			t.Fatalf("Request cap survivors = %v, want [1 2]", candidateIndices(gotReq))
		}

		gotZeroReq, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			MaxPrice: &PriceLimit{Request: floatPtr(0)},
		})
		if err != nil {
			t.Fatalf("Zero request cap unexpected error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(gotZeroReq), []int{1}) {
			t.Fatalf("Zero request cap survivors = %v, want [1]", candidateIndices(gotZeroReq))
		}
	})
}

func TestFilterAndRankQuantizationsCapabilitiesAndSoftPreferences(t *testing.T) {
	t.Run("quantizations filter is case-insensitive and fails closed on unset or unmatched", func(t *testing.T) {
		candidates := []EndpointCandidate{
			{Index: 0, Provider: "p0", Quantization: ""},
			{Index: 1, Provider: "p1", Quantization: "fp8"},
			{Index: 2, Provider: "p2", Quantization: " BF16 "},
			{Index: 3, Provider: "p3", Quantization: "int4"},
		}
		got, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			Quantizations: []string{"FP8", "bf16"},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(got), []int{1, 2}) {
			t.Fatalf("quantizations survivors = %v, want [1 2]", candidateIndices(got))
		}

		if _, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			Quantizations: []string{"fp32"},
		}); !errors.Is(err, ErrNoMatchingProvider) {
			t.Fatalf("expected ErrNoMatchingProvider, got %v", err)
		}

		if _, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			Quantizations: []string{"   "},
		}); !errors.Is(err, ErrNoMatchingProvider) {
			t.Fatalf("blank quantizations expected ErrNoMatchingProvider, got %v", err)
		}
	})

	t.Run("require_parameters filters candidates explicitly lacking required capabilities", func(t *testing.T) {
		candidates := []EndpointCandidate{
			{Index: 0, Provider: "full", SupportsTools: boolPtr(true), SupportsStructuredOutput: boolPtr(true), SupportsVision: boolPtr(true), SupportsReasoning: boolPtr(true)},
			{Index: 1, Provider: "no-tools", SupportsTools: boolPtr(false), SupportsStructuredOutput: boolPtr(true), SupportsVision: boolPtr(true), SupportsReasoning: boolPtr(true)},
			{Index: 2, Provider: "no-structured", SupportsTools: boolPtr(true), SupportsStructuredOutput: boolPtr(false), SupportsVision: boolPtr(true), SupportsReasoning: boolPtr(true)},
			{Index: 3, Provider: "no-vision", SupportsTools: boolPtr(true), SupportsStructuredOutput: boolPtr(true), SupportsVision: boolPtr(false), SupportsReasoning: boolPtr(true)},
			{Index: 4, Provider: "no-reasoning", SupportsTools: boolPtr(true), SupportsStructuredOutput: boolPtr(true), SupportsVision: boolPtr(true), SupportsReasoning: boolPtr(false)},
			{Index: 5, Provider: "unknown-caps"},
		}

		// RequireParameters=false ignores RequiredCaps.
		all, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			RequireParameters: false,
			RequiredCaps:      &RequiredCapabilities{Tools: true, StructuredOutput: true, Vision: true, Reasoning: true},
		})
		if err != nil || !reflect.DeepEqual(candidateIndices(all), []int{0, 1, 2, 3, 4, 5}) {
			t.Fatalf("RequireParameters=false got (%v, %v), want [0 1 2 3 4 5]", candidateIndices(all), err)
		}

		// RequireParameters=true with nil RequiredCaps keeps all candidates.
		noCaps, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			RequireParameters: true,
		})
		if err != nil || !reflect.DeepEqual(candidateIndices(noCaps), []int{0, 1, 2, 3, 4, 5}) {
			t.Fatalf("RequireParameters=true nil caps got (%v, %v), want [0 1 2 3 4 5]", candidateIndices(noCaps), err)
		}

		// Require all four capabilities: only explicitly supporting (0) and unknown (5) survive.
		strict, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			RequireParameters: true,
			RequiredCaps:      &RequiredCapabilities{Tools: true, StructuredOutput: true, Vision: true, Reasoning: true},
		})
		if err != nil || !reflect.DeepEqual(candidateIndices(strict), []int{0, 5}) {
			t.Fatalf("RequireParameters=true all caps got (%v, %v), want [0 5]", candidateIndices(strict), err)
		}

		// All explicitly unsupported fails closed.
		unsupportedOnly := []EndpointCandidate{
			{Index: 0, Provider: "no-tools", SupportsTools: boolPtr(false)},
		}
		if _, err := FilterAndRankCandidates(unsupportedOnly, ProviderPreferences{
			RequireParameters: true,
			RequiredCaps:      &RequiredCapabilities{Tools: true},
		}); !errors.Is(err, ErrNoMatchingProvider) {
			t.Fatalf("expected ErrNoMatchingProvider, got %v", err)
		}
	})

	t.Run("preferred_min_throughput and preferred_max_latency deprioritize without hard-dropping", func(t *testing.T) {
		candidates := []EndpointCandidate{
			{Index: 0, Provider: "cheap-slow", HasPricing: true, InputPricePer1M: 0.5, OutputPricePer1M: 0.5, Latency: 400 * time.Millisecond, ThroughputTPS: 40},
			{Index: 1, Provider: "mid-fast", HasPricing: true, InputPricePer1M: 3.0, OutputPricePer1M: 6.0, Latency: 120 * time.Millisecond, ThroughputTPS: 150},
			{Index: 2, Provider: "pricy-superfast", HasPricing: true, InputPricePer1M: 5.0, OutputPricePer1M: 10.0, Latency: 80 * time.Millisecond, ThroughputTPS: 250},
			{Index: 3, Provider: "unknown-metrics", HasPricing: true, InputPricePer1M: 0.1, OutputPricePer1M: 0.1, Latency: 0, ThroughputTPS: 0},
			{Index: 4, Provider: "nan-tps", HasPricing: true, InputPricePer1M: 1.0, OutputPricePer1M: 1.0, Latency: 90 * time.Millisecond, ThroughputTPS: math.NaN()},
		}

		// PreferredMinThroughput=100 + SortPrice: meeting candidates (1, 2) come first sorted by price,
		// followed by non-meeting candidates (3, 0, 4) sorted by price — none dropped!
		gotTPS, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			Sort:                   SortPrice,
			PreferredMinThroughput: &PercentileThreshold{Flat: floatPtr(100)},
		})
		if err != nil {
			t.Fatalf("PreferredMinThroughput error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(gotTPS), []int{1, 2, 3, 0, 4}) {
			t.Fatalf("PreferredMinThroughput = %v, want [1 2 3 0 4]", candidateIndices(gotTPS))
		}

		// PreferredMaxLatency=0.1s (100ms) via P90 + SortPrice:
		// Meeting (Latency > 0 && <= 100ms): 4 (90ms, $2), 2 (80ms, $15) -> sorted by price: 4, 2.
		// Non-meeting (0ms unknown or >100ms): 3 ($0.2), 0 ($1), 1 ($9) -> sorted by price: 3, 0, 1.
		gotLat, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			Sort:                SortPrice,
			PreferredMaxLatency: &PercentileThreshold{P90: floatPtr(0.1)},
		})
		if err != nil {
			t.Fatalf("PreferredMaxLatency error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(gotLat), []int{4, 2, 3, 0, 1}) {
			t.Fatalf("PreferredMaxLatency = %v, want [4 2 3 0 1]", candidateIndices(gotLat))
		}

		// Both PreferredMinThroughput=100 AND PreferredMaxLatency=0.1s + SortPrice:
		// Meets both (0 misses): 2
		// Meets one (1 miss): 4 (latency ok, tps NaN, $2), 1 (tps ok, latency 120ms, $9)
		// Meets neither (2 misses): 3 ($0.2), 0 ($1)
		gotBoth, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			Sort:                   SortPrice,
			PreferredMinThroughput: &PercentileThreshold{P50: floatPtr(100)},
			PreferredMaxLatency:    &PercentileThreshold{Flat: floatPtr(0.1)},
		})
		if err != nil {
			t.Fatalf("Combined soft preferences error: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(gotBoth), []int{2, 4, 1, 3, 0}) {
			t.Fatalf("Combined soft preferences = %v, want [2 4 1 3 0]", candidateIndices(gotBoth))
		}

		// Unreachable soft threshold does NOT fail closed — all candidates survive.
		gotUnreachable, err := FilterAndRankCandidates(candidates, ProviderPreferences{
			PreferredMinThroughput: &PercentileThreshold{Flat: floatPtr(10000)},
			PreferredMaxLatency:    &PercentileThreshold{Flat: floatPtr(0.001)},
		})
		if err != nil {
			t.Fatalf("Unreachable soft preference should not error, got: %v", err)
		}
		if !reflect.DeepEqual(candidateIndices(gotUnreachable), []int{0, 1, 2, 3, 4}) {
			t.Fatalf("Unreachable soft preference = %v, want [0 1 2 3 4]", candidateIndices(gotUnreachable))
		}
	})
}
