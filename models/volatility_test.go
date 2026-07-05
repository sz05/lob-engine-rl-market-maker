package models

import (
	"math"
	"testing"
)

func TestRollingVolatility(t *testing.T) {
	tests := []struct {
		name    string
		window  int
		prices  []uint64 // fixed-point cents
		want    float64
		wantErr float64 // tolerance
	}{
		{
			name:   "no samples returns zero",
			window: 5,
			prices: []uint64{},
			want:   0,
		},
		{
			name:   "single price no return",
			window: 5,
			prices: []uint64{10000},
			want:   0,
		},
		{
			name:   "one return still <2 samples",
			window: 5,
			prices: []uint64{10000, 10100},
			want:   0,
		},
		{
			name:   "two returns sample stddev",
			window: 5,
			// dollars: 100, 101, 102 -> r1=ln(101/100), r2=ln(102/101)
			prices:  []uint64{10000, 10100, 10200},
			want:    twoReturnStddev(100, 101, 102),
			wantErr: 1e-12,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rv := NewRollingVolatility(tt.window)
			for _, p := range tt.prices {
				rv.Update(p)
			}
			got := rv.Value()
			if math.Abs(got-tt.want) > math.Max(tt.wantErr, 1e-15) {
				t.Fatalf("Value() = %v, want %v", got, tt.want)
			}
		})
	}
}

func twoReturnStddev(a, b, c float64) float64 {
	r1 := math.Log(b / a)
	r2 := math.Log(c / b)
	mean := (r1 + r2) / 2
	// n-1 = 1 denominator
	return math.Sqrt((r1-mean)*(r1-mean) + (r2-mean)*(r2-mean))
}

func TestRollingVolatilityWindowEviction(t *testing.T) {
	// window=2: only the last 2 returns should count.
	rv := NewRollingVolatility(2)
	for _, p := range []uint64{10000, 10100, 10200, 10300} {
		rv.Update(p)
	}
	// last two returns: ln(102/101), ln(103/102)
	want := twoReturnStddev(101, 102, 103)
	got := rv.Value()
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("evicted Value() = %v, want %v", got, want)
	}
}

func TestRollingVolatilityConstantPricesZero(t *testing.T) {
	rv := NewRollingVolatility(5)
	for i := 0; i < 5; i++ {
		rv.Update(10000)
	}
	if v := rv.Value(); math.Abs(v) > 1e-15 {
		t.Fatalf("constant prices stddev = %v, want 0", v)
	}
}
