package models

import (
	"testing"

	"github.com/sz05/trading_engine/engine"
)

func lv(price, vol uint64) engine.Level { return engine.Level{Price: price, Volume: vol} }

func TestOFICalculator(t *testing.T) {
	tests := []struct {
		name string
		N    int
		// each step is (bids, asks); result asserted per step
		steps []struct {
			bids []engine.Level
			asks []engine.Level
			want float64
		}
	}{
		{
			name: "first call primes and returns zero",
			N:    1,
			steps: []struct {
				bids []engine.Level
				asks []engine.Level
				want float64
			}{
				{bids: []engine.Level{lv(100, 5)}, asks: []engine.Level{lv(101, 5)}, want: 0},
			},
		},
		{
			name: "bid price up adds full bid volume",
			N:    1,
			steps: []struct {
				bids []engine.Level
				asks []engine.Level
				want float64
			}{
				{bids: []engine.Level{lv(100, 5)}, asks: []engine.Level{lv(101, 5)}, want: 0},
				// bid price 100->101 (up): e_b=+V_b=7; ask price 101==101: e_a=(5-5)=0; OFI=7
				{bids: []engine.Level{lv(101, 7)}, asks: []engine.Level{lv(101, 5)}, want: 7},
			},
		},
		{
			name: "bid price down subtracts prev bid volume",
			N:    1,
			steps: []struct {
				bids []engine.Level
				asks []engine.Level
				want float64
			}{
				{bids: []engine.Level{lv(100, 5)}, asks: []engine.Level{lv(101, 5)}, want: 0},
				// bid 100->99 (down): e_b=-prevV_b=-5; ask 101==101: e_a=0; OFI=-5
				{bids: []engine.Level{lv(99, 8)}, asks: []engine.Level{lv(101, 5)}, want: -5},
			},
		},
		{
			name: "ask price down is negative pressure",
			N:    1,
			steps: []struct {
				bids []engine.Level
				asks []engine.Level
				want float64
			}{
				{bids: []engine.Level{lv(100, 5)}, asks: []engine.Level{lv(101, 5)}, want: 0},
				// bid same price: e_b=(5-5)=0; ask 101->100 (down): e_a=+V_a=6; OFI=0-6=-6
				{bids: []engine.Level{lv(100, 5)}, asks: []engine.Level{lv(100, 6)}, want: -6},
			},
		},
		{
			name: "same prices use volume deltas",
			N:    1,
			steps: []struct {
				bids []engine.Level
				asks []engine.Level
				want float64
			}{
				{bids: []engine.Level{lv(100, 5)}, asks: []engine.Level{lv(101, 5)}, want: 0},
				// bid 100==100: e_b=(9-5)=4; ask 101==101: e_a=(2-5)=-3; OFI=4-(-3)=7
				{bids: []engine.Level{lv(100, 9)}, asks: []engine.Level{lv(101, 2)}, want: 7},
			},
		},
		{
			name: "two levels summed",
			N:    2,
			steps: []struct {
				bids []engine.Level
				asks []engine.Level
				want float64
			}{
				{
					bids: []engine.Level{lv(100, 5), lv(99, 3)},
					asks: []engine.Level{lv(101, 5), lv(102, 3)},
					want: 0,
				},
				{
					// L1 bid up 100->101 e_b=+10; L1 ask same 101 e_a=(4-5)=-1 -> ofi1=10-(-1)=11
					// L2 bid same 99 e_b=(6-3)=3; L2 ask same 102 e_a=(3-3)=0 -> ofi2=3-0=3
					// total=14
					bids: []engine.Level{lv(101, 10), lv(99, 6)},
					asks: []engine.Level{lv(101, 4), lv(102, 3)},
					want: 14,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewOFICalculator(tt.N)
			for i, s := range tt.steps {
				got := c.Update(s.bids, s.asks)
				if got != s.want {
					t.Fatalf("step %d: Update() = %v, want %v", i, got, s.want)
				}
			}
		})
	}
}

func TestOFISnapshotIsolation(t *testing.T) {
	// Ensure the calculator copies snapshots and is not affected by caller mutation.
	c := NewOFICalculator(1)
	bids := []engine.Level{lv(100, 5)}
	asks := []engine.Level{lv(101, 5)}
	c.Update(bids, asks) // prime
	bids[0] = lv(999, 999)
	asks[0] = lv(1, 1)
	// New snapshot identical to the ORIGINAL primed one -> OFI should be 0.
	got := c.Update([]engine.Level{lv(100, 5)}, []engine.Level{lv(101, 5)})
	if got != 0 {
		t.Fatalf("snapshot not isolated: got %v want 0", got)
	}
}
