package engine

import "testing"

// taLevel builds a populated PriceLevel at a price with one order of given volume.
func taLevel(price, vol uint64) *PriceLevel {
	pl := newPriceLevel(price)
	pl.Enqueue(&Order{OrderID: price, Quantity: vol})
	return pl
}

func TestTickArray_InsertOrderingSell(t *testing.T) {
	// Sell side: best = lowest price. tick $0.01, range $1.00..$2.00.
	ta := NewTickArray(Sell, 1, 100, 200)
	ta.Insert(150, taLevel(150, 10))
	ta.Insert(120, taLevel(120, 20))
	ta.Insert(180, taLevel(180, 30))

	p, _, ok := ta.Best()
	if !ok || p != 120 {
		t.Fatalf("Sell Best = %d, ok=%v; want 120", p, ok)
	}
	got := ta.TopN(10)
	want := []uint64{120, 150, 180}
	if len(got) != len(want) {
		t.Fatalf("TopN len = %d; want %d", len(got), len(want))
	}
	for i, pl := range got {
		if pl.Price != want[i] {
			t.Errorf("TopN[%d].Price = %d; want %d", i, pl.Price, want[i])
		}
	}
}

func TestTickArray_InsertOrderingBuy(t *testing.T) {
	// Buy side: best = highest price.
	ta := NewTickArray(Buy, 1, 100, 200)
	ta.Insert(150, taLevel(150, 10))
	ta.Insert(120, taLevel(120, 20))
	ta.Insert(180, taLevel(180, 30))

	p, _, ok := ta.Best()
	if !ok || p != 180 {
		t.Fatalf("Buy Best = %d, ok=%v; want 180", p, ok)
	}
	got := ta.TopN(10)
	want := []uint64{180, 150, 120}
	for i, pl := range got {
		if pl.Price != want[i] {
			t.Errorf("TopN[%d].Price = %d; want %d", i, pl.Price, want[i])
		}
	}
}

func TestTickArray_GetHitMiss(t *testing.T) {
	ta := NewTickArray(Sell, 1, 100, 200)
	ta.Insert(150, taLevel(150, 10))

	if pl, ok := ta.Get(150); !ok || pl.Price != 150 {
		t.Errorf("Get(150) = %v, ok=%v; want hit", pl, ok)
	}
	if _, ok := ta.Get(151); ok {
		t.Errorf("Get(151) should miss (empty slot)")
	}
	if _, ok := ta.Get(999); ok {
		t.Errorf("Get(999) should miss (out of range)")
	}
}

func TestTickArray_DeleteBestMovesCursorSell(t *testing.T) {
	ta := NewTickArray(Sell, 1, 100, 200)
	ta.Insert(120, taLevel(120, 1))
	ta.Insert(150, taLevel(150, 1))
	ta.Insert(180, taLevel(180, 1))

	ta.Delete(120) // remove current best
	if p, _, ok := ta.Best(); !ok || p != 150 {
		t.Fatalf("after Delete(120) Best = %d; want 150", p)
	}
	ta.Delete(180) // delete a non-best; cursor unchanged
	if p, _, ok := ta.Best(); !ok || p != 150 {
		t.Fatalf("after Delete(180) Best = %d; want 150", p)
	}
	ta.Delete(150) // now empty
	if _, _, ok := ta.Best(); ok {
		t.Fatalf("Best should be empty after deleting all")
	}
}

func TestTickArray_DeleteBestMovesCursorBuy(t *testing.T) {
	ta := NewTickArray(Buy, 1, 100, 200)
	ta.Insert(120, taLevel(120, 1))
	ta.Insert(150, taLevel(150, 1))
	ta.Insert(180, taLevel(180, 1))

	ta.Delete(180) // remove current best (highest)
	if p, _, ok := ta.Best(); !ok || p != 150 {
		t.Fatalf("after Delete(180) Best = %d; want 150", p)
	}
}

func TestTickArray_OutOfRangeIgnored(t *testing.T) {
	ta := NewTickArray(Sell, 1, 100, 200)
	ta.Insert(50, taLevel(50, 1))   // below min
	ta.Insert(500, taLevel(500, 1)) // above max
	if _, _, ok := ta.Best(); ok {
		t.Fatalf("out-of-range inserts should be ignored; Best not empty")
	}
	ta.Delete(50)  // no-op, must not panic
	ta.Delete(500) // no-op
}

func TestTickArray_NonUnitTickSize(t *testing.T) {
	// tick = 5, range 100..130 -> legal: 100,105,...,130.
	ta := NewTickArray(Sell, 5, 100, 130)
	ta.Insert(110, taLevel(110, 1))
	ta.Insert(107, taLevel(107, 1)) // not on a tick -> ignored
	if _, ok := ta.Get(107); ok {
		t.Errorf("107 is not on a legal tick; should be ignored")
	}
	if p, _, ok := ta.Best(); !ok || p != 110 {
		t.Errorf("Best = %d; want 110", p)
	}
}

func TestNewOrderBookTick(t *testing.T) {
	ob := NewOrderBookTick("AAPL", 1, 100, 20000)
	if _, isTA := ob.BidSide.(*TickArray); !isTA {
		t.Fatalf("BidSide is not *TickArray")
	}
	if _, isTA := ob.AskSide.(*TickArray); !isTA {
		t.Fatalf("AskSide is not *TickArray")
	}
	ob.addToBook(&Order{OrderID: 1, Side: Sell, Price: 15025, Quantity: 100})
	ob.addToBook(&Order{OrderID: 2, Side: Buy, Price: 14900, Quantity: 50})
	if p, ok := ob.BestAsk(); !ok || p != 15025 {
		t.Errorf("BestAsk = %d; want 15025", p)
	}
	if p, ok := ob.BestBid(); !ok || p != 14900 {
		t.Errorf("BestBid = %d; want 14900", p)
	}
}

// --- Benchmarks: full TopN(100) sweep over ~100 contiguous levels ---

const sweepLevels = 100

func BenchmarkTickArraySweep(b *testing.B) {
	ta := NewTickArray(Sell, 1, 100, 100+sweepLevels)
	for i := 0; i < sweepLevels; i++ {
		p := uint64(100 + i)
		ta.Insert(p, taLevel(p, 10))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ta.TopN(sweepLevels)
	}
}

func BenchmarkSkiplistSweep(b *testing.B) {
	sl := NewSkiplist(Sell)
	for i := 0; i < sweepLevels; i++ {
		p := uint64(100 + i)
		sl.Insert(p, taLevel(p, 10))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = sl.TopN(sweepLevels)
	}
}
