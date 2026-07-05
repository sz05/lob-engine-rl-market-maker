package models

import (
	"math"
	"testing"
)

func TestReservationPrice(t *testing.T) {
	tests := []struct {
		name                       string
		mid, inv, tr               float64
		p                          ASParams
		want                       float64
	}{
		{
			name: "zero inventory equals mid",
			mid:  100, inv: 0, tr: 1,
			p:    ASParams{Gamma: 0.1, Sigma: 2, Kappa: 1.5},
			want: 100,
		},
		{
			name: "positive inventory lowers reservation",
			mid:  100, inv: 1, tr: 1,
			p:    ASParams{Gamma: 0.1, Sigma: 2, Kappa: 1.5},
			// 100 - 1*0.1*4*1 = 99.6
			want: 99.6,
		},
		{
			name: "negative inventory raises reservation",
			mid:  100, inv: -2, tr: 0.5,
			p:    ASParams{Gamma: 0.2, Sigma: 3, Kappa: 1},
			// 100 - (-2)*0.2*9*0.5 = 100 + 1.8 = 101.8
			want: 101.8,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ReservationPrice(tt.mid, tt.inv, tt.tr, tt.p)
			if math.Abs(got-tt.want) > 1e-12 {
				t.Fatalf("ReservationPrice = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOptimalSpread(t *testing.T) {
	p := ASParams{Gamma: 0.1, Sigma: 2, Kappa: 1.5}
	tr := 1.0
	want := 0.1*4*1 + (2.0/0.1)*math.Log(1+0.1/1.5)
	got := OptimalSpread(tr, p)
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("OptimalSpread = %v, want %v", got, want)
	}
	if got <= 0 {
		t.Fatalf("spread should be positive, got %v", got)
	}
}

func TestQuotes(t *testing.T) {
	p := ASParams{Gamma: 0.1, Sigma: 2, Kappa: 1.5}
	mid, inv, tr := 100.0, 0.0, 1.0
	bid, ask := Quotes(mid, inv, tr, p)

	r := ReservationPrice(mid, inv, tr, p)
	half := OptimalSpread(tr, p) / 2

	if math.Abs(bid-(r-half)) > 1e-12 {
		t.Fatalf("bid = %v, want %v", bid, r-half)
	}
	if math.Abs(ask-(r+half)) > 1e-12 {
		t.Fatalf("ask = %v, want %v", ask, r+half)
	}
	if ask <= bid {
		t.Fatalf("ask (%v) must exceed bid (%v)", ask, bid)
	}
	// With zero inventory, quotes are symmetric around mid.
	if math.Abs((bid+ask)/2-mid) > 1e-12 {
		t.Fatalf("midpoint of quotes = %v, want %v", (bid+ask)/2, mid)
	}
}
