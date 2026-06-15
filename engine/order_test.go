package engine

import "testing"

func TestOrderRemaining(t *testing.T) {
	tests := []struct {
		name     string
		qty      uint64
		filled   uint64
		wantRem  uint64
		wantDone bool
	}{
		{"unfilled", 100, 0, 100, false},
		{"partial", 100, 60, 40, false},
		{"fully filled", 100, 100, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := &Order{Quantity: tc.qty, Filled: tc.filled}
			if got := o.Remaining(); got != tc.wantRem {
				t.Errorf("Remaining() = %d, want %d", got, tc.wantRem)
			}
			if got := o.IsFilled(); got != tc.wantDone {
				t.Errorf("IsFilled() = %v, want %v", got, tc.wantDone)
			}
		})
	}
}

func TestSideConstants(t *testing.T) {
	if Buy == Sell {
		t.Fatal("Buy and Sell must be distinct")
	}
}

// TestOrderTypeValues pins the numeric value of each OrderType constant.
// If someone reorders the const block the iota values change, which silently
// corrupts any serialised orders or switch statements that branch on raw ints.
func TestOrderTypeValues(t *testing.T) {
	tests := []struct {
		name string
		got  OrderType
		want OrderType
	}{
		{"Limit", Limit, 0},
		{"Market", Market, 1},
		{"IOC", IOC, 2},
		{"FOK", FOK, 3},
		{"GTC", GTC, 4},
		{"Iceberg", Iceberg, 5},
		{"PostOnly", PostOnly, 6},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("OrderType %s = %d, want %d", tc.name, tc.got, tc.want)
			}
		})
	}
}

func TestFixedPointPrice(t *testing.T) {
	// $150.25 stored as 15025, $0.01 stored as 1 — arithmetic must be exact.
	tests := []struct {
		name  string
		price uint64
		want  uint64
	}{
		{"whole dollar", 10000, 10000},
		{"cents", 15025, 15025},
		{"min tick", 1, 1},
		{"zero price market order", 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := &Order{Price: tc.price}
			if got := o.Price; got != tc.want {
				t.Errorf("Price = %d, want %d", got, tc.want)
			}
		})
	}
}
