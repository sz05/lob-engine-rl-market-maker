package backtest

import (
	"math"
	"math/rand"
	"testing"

	"github.com/sz05/trading_engine/models"
)

func defaultBacktester() *Backtester {
	return New(
		models.ASParams{Gamma: 0.1, Sigma: 2.0, Kappa: 1.5},
		100.0,
		Config{
			Steps:     500,
			Dt:        0.002,
			Sigma:     0.5,
			FillKappa: 1.0,
			TradeSize: 1.0,
		},
	)
}

func TestRunDeterministic(t *testing.T) {
	b := defaultBacktester()

	r1 := b.Run(rand.New(rand.NewSource(42)))
	r2 := b.Run(rand.New(rand.NewSource(42)))

	if r1 != r2 {
		t.Fatalf("same seed produced different results:\n r1=%+v\n r2=%+v", r1, r2)
	}
}

func TestRunDifferentSeeds(t *testing.T) {
	b := defaultBacktester()

	r1 := b.Run(rand.New(rand.NewSource(1)))
	r2 := b.Run(rand.New(rand.NewSource(2)))

	// Extremely unlikely to be identical across every field with different seeds.
	if r1 == r2 {
		t.Fatalf("different seeds produced identical results: %+v", r1)
	}
}

func TestResultInvariants(t *testing.T) {
	tests := []struct {
		name string
		seed int64
	}{
		{"seed-1", 1},
		{"seed-7", 7},
		{"seed-100", 100},
		{"seed-2026", 2026},
	}

	b := defaultBacktester()

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := b.Run(rand.New(rand.NewSource(tc.seed)))

			if r.NumTrades <= 0 {
				t.Errorf("NumTrades = %d, want > 0", r.NumTrades)
			}
			if r.MaxDrawdown < 0 {
				t.Errorf("MaxDrawdown = %f, want >= 0", r.MaxDrawdown)
			}
			if math.IsNaN(r.Sharpe) || math.IsInf(r.Sharpe, 0) {
				t.Errorf("Sharpe = %f, want finite", r.Sharpe)
			}
			if math.IsNaN(r.PnL) || math.IsInf(r.PnL, 0) {
				t.Errorf("PnL = %f, want finite", r.PnL)
			}
			if math.IsNaN(r.FinalInventory) || math.IsInf(r.FinalInventory, 0) {
				t.Errorf("FinalInventory = %f, want finite", r.FinalInventory)
			}
		})
	}
}

func TestFillProb(t *testing.T) {
	tests := []struct {
		name  string
		delta float64
		kappa float64
		want  float64
	}{
		{"through-mid-negative", -0.5, 1.0, 1.0},
		{"at-mid-zero", 0.0, 1.0, 1.0},
		{"unit-distance", 1.0, 1.0, math.Exp(-1.0)},
		{"far-distance-low-prob", 5.0, 2.0, math.Exp(-10.0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := fillProb(tc.delta, tc.kappa)
			if math.Abs(got-tc.want) > 1e-12 {
				t.Errorf("fillProb(%f, %f) = %f, want %f", tc.delta, tc.kappa, got, tc.want)
			}
			if got < 0 || got > 1 {
				t.Errorf("fillProb out of [0,1]: %f", got)
			}
		})
	}
}

func TestComputeSharpeGuards(t *testing.T) {
	tests := []struct {
		name    string
		returns []float64
		steps   int
		want    float64
	}{
		{"empty", nil, 100, 0},
		{"single", []float64{0.1}, 100, 0},
		{"near-constant-noise-std", []float64{0.05, 0.05, 0.05}, 100, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := computeSharpe(tc.returns, tc.steps)
			if got != tc.want {
				t.Errorf("computeSharpe(%v, %d) = %f, want %f", tc.returns, tc.steps, got, tc.want)
			}
			if math.IsNaN(got) || math.IsInf(got, 0) {
				t.Errorf("computeSharpe not finite: %f", got)
			}
		})
	}
}

func TestZeroConfigDefaults(t *testing.T) {
	// Steps=0, Dt=0, TradeSize=0 should be clamped and not panic/divide-by-zero.
	b := New(models.ASParams{Gamma: 0.1, Sigma: 1.0, Kappa: 1.0}, 50.0, Config{
		Steps: 0, Dt: 0, Sigma: 0.1, FillKappa: 1.0, TradeSize: 0,
	})
	r := b.Run(rand.New(rand.NewSource(1)))
	if math.IsNaN(r.Sharpe) || math.IsInf(r.Sharpe, 0) {
		t.Errorf("Sharpe not finite with zero config: %f", r.Sharpe)
	}
	if r.MaxDrawdown < 0 {
		t.Errorf("MaxDrawdown negative: %f", r.MaxDrawdown)
	}
}
