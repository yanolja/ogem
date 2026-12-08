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

	t.Run("unmarshal null and invalid JSON", func(t *testing.T) {
		s := SortPrice
		if err := json.Unmarshal([]byte("null"), &s); err != nil {
			t.Fatalf("UnmarshalJSON(null) unexpected error: %v", err)
		}
		if s != SortDefault {
			t.Fatalf("UnmarshalJSON(null) = %v, want SortDefault", s)
		}

		if err := json.Unmarshal([]byte("123"), &s); err == nil {
			t.Fatal("UnmarshalJSON(123) expected error, got nil")
		}
		if err := json.Unmarshal([]byte(`"bogus"`), &s); err == nil {
			t.Fatal(`UnmarshalJSON("bogus") expected error, got nil`)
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
}

func sampleCandidates() []EndpointCandidate {
	return []EndpointCandidate{
		{
			Index:             0,
			Provider:          "openai",
			Region:            "us-east",
			ZeroDataRetention: false,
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
			name:       "order with allow_fallbacks false excludes non-ordered",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Order:          []string{"anthropic", "openai"},
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{1, 0},
		},
		{
			name:       "allow_fallbacks false without order leaves all eligible",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{0, 1, 2, 3},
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
