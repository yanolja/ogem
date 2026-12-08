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
			name:       "order with allow_fallbacks false truncates to single top-ranked ordered candidate",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				Order:          []string{"anthropic", "openai"},
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{1},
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
			name:       "allow_fallbacks false without order truncates to single top-ranked candidate",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				AllowFallbacks: boolPtr(false),
			},
			wantIdx: []int{0},
		},
		{
			name:       "allow_fallbacks false without order respects sort and returns single best candidate",
			candidates: sampleCandidates(),
			prefs: ProviderPreferences{
				AllowFallbacks: boolPtr(false),
				Sort:           SortLatency,
			},
			wantIdx: []int{3},
		},
		{
			name: "allow_fallbacks false with multi-region order and sort returns single best region",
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
