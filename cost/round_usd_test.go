package cost

import "testing"

func TestRoundUSDDropsFloatNoise(t *testing.T) {
	for in, want := range map[float64]float64{
		0.000006800000000000001: 0.0000068,
		0.00020475000000000002:  0.00020475,
		0.000152:                0.000152,
		0:                       0,
	} {
		if got := RoundUSD(in); got != want {
			t.Errorf("RoundUSD(%v) = %v, want %v", in, got, want)
		}
	}
}
