package models

import (
	"math"
	"testing"
)

func TestKyleEstimator(t *testing.T) {
	tests := []struct {
		name string
		obs  []struct{ dp, flow float64 } // (deltaPrice, signedFlow)
		want float64
		tol  float64
	}{
		{
			name: "fewer than two points returns zero",
			obs:  []struct{ dp, flow float64 }{{1, 1}},
			want: 0,
		},
		{
			name: "zero flow variance returns zero",
			obs: []struct{ dp, flow float64 }{
				{1, 5}, {2, 5}, {3, 5},
			},
			want: 0,
		},
		{
			name: "perfect linear slope 2",
			// dp = 2*flow exactly -> lambda=2
			obs: []struct{ dp, flow float64 }{
				{2, 1}, {4, 2}, {6, 3}, {8, 4},
			},
			want: 2,
			tol:  1e-12,
		},
		{
			name: "slope with intercept still recovered",
			// dp = 0.5*flow + 3 -> slope 0.5 (intercept ignored by cov/var)
			obs: []struct{ dp, flow float64 }{
				{3.5, 1}, {4.0, 2}, {4.5, 3}, {5.0, 4},
			},
			want: 0.5,
			tol:  1e-12,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := NewKyleEstimator(16)
			for _, o := range tt.obs {
				k.Update(o.dp, o.flow)
			}
			got := k.Lambda()
			if math.Abs(got-tt.want) > math.Max(tt.tol, 1e-15) {
				t.Fatalf("Lambda() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestKyleWindowEviction(t *testing.T) {
	// window=2: old contradictory point must be evicted.
	k := NewKyleEstimator(2)
	k.Update(100, 1)  // noise, should be evicted
	k.Update(3, 1)    // dp=3*flow
	k.Update(6, 2)
	// remaining points: (3,1),(6,2) -> slope 3
	if got := k.Lambda(); math.Abs(got-3) > 1e-12 {
		t.Fatalf("evicted Lambda() = %v, want 3", got)
	}
}
