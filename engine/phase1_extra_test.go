package engine

import (
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// Skiplist tests (both sides)
// ---------------------------------------------------------------------------

// pricesOf extracts the Price of each level in a TopN slice for order assertions.
func pricesOf(levels []*PriceLevel) []uint64 {
	out := make([]uint64, len(levels))
	for i, pl := range levels {
		out[i] = pl.Price
	}
	return out
}

func TestSkiplist_SellSide_Ordering(t *testing.T) {
	sl := NewSkiplist(Sell)
	prices := []uint64{105, 101, 110, 102, 100}
	for _, p := range prices {
		sl.Insert(p, newPriceLevel(p))
	}

	// Best() = lowest for asks.
	bp, _, ok := sl.Best()
	if !ok || bp != 100 {
		t.Fatalf("Sell Best() expected 100, got %d ok=%v", bp, ok)
	}

	// TopN ascending.
	got := pricesOf(sl.TopN(10))
	want := []uint64{100, 101, 102, 105, 110}
	if len(got) != len(want) {
		t.Fatalf("TopN len expected %d, got %d (%v)", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Sell TopN expected %v, got %v", want, got)
		}
	}
}

func TestSkiplist_BuySide_Ordering(t *testing.T) {
	sl := NewSkiplist(Buy)
	prices := []uint64{105, 101, 110, 102, 100}
	for _, p := range prices {
		sl.Insert(p, newPriceLevel(p))
	}

	// Best() = highest for bids.
	bp, _, ok := sl.Best()
	if !ok || bp != 110 {
		t.Fatalf("Buy Best() expected 110, got %d ok=%v", bp, ok)
	}

	// TopN descending.
	got := pricesOf(sl.TopN(10))
	want := []uint64{110, 105, 102, 101, 100}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Buy TopN expected %v, got %v", want, got)
		}
	}
}

func TestSkiplist_GetHitAndMiss(t *testing.T) {
	sl := NewSkiplist(Sell)
	for _, p := range []uint64{100, 102, 104} {
		sl.Insert(p, newPriceLevel(p))
	}
	if pl, ok := sl.Get(102); !ok || pl == nil || pl.Price != 102 {
		t.Fatalf("Get(102) expected hit, got ok=%v pl=%v", ok, pl)
	}
	if _, ok := sl.Get(103); ok {
		t.Fatalf("Get(103) expected miss")
	}
}

func TestSkiplist_DeleteBestUpdatesBest(t *testing.T) {
	sl := NewSkiplist(Sell)
	for _, p := range []uint64{100, 101, 102} {
		sl.Insert(p, newPriceLevel(p))
	}
	sl.Delete(100) // delete current best
	bp, _, ok := sl.Best()
	if !ok || bp != 101 {
		t.Fatalf("after deleting best, expected new best 101, got %d ok=%v", bp, ok)
	}
	if _, ok := sl.Get(100); ok {
		t.Fatalf("deleted price 100 should be gone")
	}
}

func TestSkiplist_DeleteMiddleKeepsOrder(t *testing.T) {
	sl := NewSkiplist(Sell)
	for _, p := range []uint64{100, 101, 102, 103} {
		sl.Insert(p, newPriceLevel(p))
	}
	sl.Delete(101) // middle
	got := pricesOf(sl.TopN(10))
	want := []uint64{100, 102, 103}
	if len(got) != len(want) {
		t.Fatalf("expected %v after middle delete, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order corrupted after middle delete: expected %v, got %v", want, got)
		}
	}
}

func TestSkiplist_DuplicateInsertNoSecondNode(t *testing.T) {
	sl := NewSkiplist(Sell)
	sl.Insert(100, newPriceLevel(100))
	before := len(sl.TopN(100))
	sl.Insert(100, newPriceLevel(100)) // duplicate price
	after := len(sl.TopN(100))
	if before != 1 || after != 1 {
		t.Fatalf("duplicate insert must not add a node: before=%d after=%d", before, after)
	}
}

// ---------------------------------------------------------------------------
// OrderBook tests
// ---------------------------------------------------------------------------

func TestOrderBook_EmptyBook(t *testing.T) {
	ob := NewOrderBook("T")
	if _, ok := ob.BestBid(); ok {
		t.Fatal("empty book BestBid should be ok=false")
	}
	if _, ok := ob.BestAsk(); ok {
		t.Fatal("empty book BestAsk should be ok=false")
	}
	if _, ok := ob.Spread(); ok {
		t.Fatal("empty book Spread should be ok=false")
	}
	bids, asks := ob.Depth(5)
	if len(bids) != 0 || len(asks) != 0 {
		t.Fatalf("empty book Depth should be empty, got bids=%d asks=%d", len(bids), len(asks))
	}
}

func TestOrderBook_BestAndSpread(t *testing.T) {
	ob := NewOrderBook("T")
	// Resting, non-crossing liquidity: bids below asks.
	ob.Match(mkOrder(1, Buy, Limit, 99, 10))
	ob.Match(mkOrder(2, Buy, Limit, 98, 20))
	ob.Match(mkOrder(3, Sell, Limit, 101, 15))
	ob.Match(mkOrder(4, Sell, Limit, 102, 25))

	if bb, ok := ob.BestBid(); !ok || bb != 99 {
		t.Fatalf("BestBid expected 99, got %d ok=%v", bb, ok)
	}
	if ba, ok := ob.BestAsk(); !ok || ba != 101 {
		t.Fatalf("BestAsk expected 101, got %d ok=%v", ba, ok)
	}
	if sp, ok := ob.Spread(); !ok || sp != 2 {
		t.Fatalf("Spread expected 2, got %d ok=%v", sp, ok)
	}
}

func TestOrderBook_DepthBestFirst(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Buy, Limit, 99, 10))
	ob.Match(mkOrder(2, Buy, Limit, 98, 20))
	ob.Match(mkOrder(3, Buy, Limit, 97, 30))
	ob.Match(mkOrder(4, Sell, Limit, 101, 15))
	ob.Match(mkOrder(5, Sell, Limit, 102, 25))

	bids, asks := ob.Depth(2)
	if len(bids) != 2 || len(asks) != 2 {
		t.Fatalf("Depth(2) expected 2/2, got bids=%d asks=%d", len(bids), len(asks))
	}
	// Bids best-first = descending price.
	if bids[0].Price != 99 || bids[0].Volume != 10 || bids[1].Price != 98 || bids[1].Volume != 20 {
		t.Fatalf("bid depth wrong: %+v", bids)
	}
	// Asks best-first = ascending price.
	if asks[0].Price != 101 || asks[0].Volume != 15 || asks[1].Price != 102 || asks[1].Volume != 25 {
		t.Fatalf("ask depth wrong: %+v", asks)
	}
}

// ---------------------------------------------------------------------------
// BookActor tests
// ---------------------------------------------------------------------------

func TestActor_SerialStatuses(t *testing.T) {
	a := NewBookActor("T")
	a.Start()
	defer a.Stop()

	tests := []struct {
		name string
		ord  *Order
		want Status
	}{
		{"resting sell", &Order{Side: Sell, Type: Limit, Price: 101, Quantity: 100}, StatusResting},
		{"partial buy", &Order{Side: Buy, Type: Limit, Price: 101, Quantity: 150}, StatusPartial},
		{"filled sell into resting bid", &Order{Side: Sell, Type: Limit, Price: 101, Quantity: 50}, StatusFilled},
		{"postonly cross rejected", &Order{Side: Sell, Type: PostOnly, Price: 1, Quantity: 10}, StatusRejected},
	}
	// After test 1: 100 ask@101. Test 2 buys 150 -> fills 100, 50 rests as bid@101.
	// Test 3 sells 50 @101 -> fully fills against resting 50 bid.
	// Test 4 postonly sell @1 would cross (no bids? bid emptied) -> ensure crossing.
	// Re-seed a bid so postonly sell@1 crosses it.
	for i, tc := range tests {
		if i == 3 {
			// ensure a resting bid exists so the PostOnly sell @1 crosses it
			if r := a.Submit(&Order{Side: Buy, Type: Limit, Price: 50, Quantity: 10}); r.Status != StatusResting {
				t.Fatalf("seed bid expected resting, got %s", r.Status)
			}
		}
		r := a.Submit(tc.ord)
		if r.Status != tc.want {
			t.Fatalf("%s: expected status %s, got %s (filled=%d)", tc.name, tc.want, r.Status, r.Filled)
		}
	}
}

func TestActor_CancelSnapshotRecentTrades(t *testing.T) {
	a := NewBookActor("T")
	a.Start()
	defer a.Stop()

	// Rest an ask, then cancel it.
	r := a.Submit(&Order{Side: Sell, Type: Limit, Price: 105, Quantity: 40})
	if r.Status != StatusResting {
		t.Fatalf("expected resting, got %s", r.Status)
	}
	if c := a.Cancel(r.OrderID); c.Status != StatusCancelOK {
		t.Fatalf("cancel expected cancelled, got %s", c.Status)
	}
	if c := a.Cancel(99999); c.Status != StatusNotFound {
		t.Fatalf("cancel of missing id expected not_found, got %s", c.Status)
	}

	// Generate a trade: rest a sell, cross it with a buy.
	a.Submit(&Order{Side: Sell, Type: Limit, Price: 100, Quantity: 30})
	rb := a.Submit(&Order{Side: Buy, Type: Limit, Price: 100, Quantity: 30})
	if rb.Status != StatusFilled || rb.Filled != 30 {
		t.Fatalf("expected filled 30, got %s filled=%d", rb.Status, rb.Filled)
	}

	snap := a.Snapshot(5)
	if !snap.HasLast || snap.LastTrade != 100 {
		t.Fatalf("snapshot LastTrade expected 100, got %d hasLast=%v", snap.LastTrade, snap.HasLast)
	}

	rt := a.RecentTrades(10)
	if len(rt) != 1 || rt[0].Price != 100 || rt[0].Quantity != 30 {
		t.Fatalf("RecentTrades expected one 30@100, got %+v", rt)
	}
}

// TestActor_ConcurrentSubmit fires many concurrent Submit calls against a pool of
// resting liquidity and asserts volume conservation. Meaningful under -race.
func TestActor_ConcurrentSubmit(t *testing.T) {
	a := NewBookActor("T")
	a.Start()
	defer a.Stop()

	const price = 100
	const takers = 200
	const takerQty = 5
	const totalDemand = takers * takerQty // 1000

	// Rest a single deep ask so buyers compete for it (all touch the same level).
	restQty := uint64(totalDemand)
	if r := a.Submit(&Order{Side: Sell, Type: Limit, Price: price, Quantity: restQty}); r.Status != StatusResting {
		t.Fatalf("seed ask expected resting, got %s", r.Status)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var totalFilled uint64

	for i := 0; i < takers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := a.Submit(&Order{Side: Buy, Type: Limit, Price: price, Quantity: takerQty})
			mu.Lock()
			totalFilled += r.Filled
			mu.Unlock()
		}()
	}
	wg.Wait()

	if totalFilled != restQty {
		t.Fatalf("expected total filled %d, got %d", restQty, totalFilled)
	}

	// Book invariant: ask fully consumed, no residual, no bids left resting.
	snap := a.Snapshot(10)
	if len(snap.Asks) != 0 {
		t.Fatalf("ask side should be fully consumed, got %+v", snap.Asks)
	}
	if len(snap.Bids) != 0 {
		t.Fatalf("no bids should rest (all fully filled), got %+v", snap.Bids)
	}
}

// ---------------------------------------------------------------------------
// Pool tests
// ---------------------------------------------------------------------------

func TestPutOrder_Zeroes(t *testing.T) {
	o := GetOrder()
	o.OrderID = 42
	o.Symbol = "T"
	o.Side = Sell
	o.Type = IOC
	o.Price = 15025
	o.Quantity = 100
	o.Filled = 50
	o.Timestamp = 123456789
	o.VisibleQty = 10
	o.ReserveQty = 90

	PutOrder(o) // zeroes *o in place then returns to pool
	if *o != (Order{}) {
		t.Fatalf("PutOrder should zero the order, got %+v", *o)
	}
}

func TestPutTrade_Zeroes(t *testing.T) {
	tr := GetTrade()
	tr.Symbol = "T"
	tr.Price = 100
	tr.Quantity = 25
	tr.MakerID = 1
	tr.TakerID = 2
	tr.TakerSide = Buy
	tr.Timestamp = 999

	PutTrade(tr)
	if *tr != (Trade{}) {
		t.Fatalf("PutTrade should zero the trade, got %+v", *tr)
	}
}

// ---------------------------------------------------------------------------
// Benchmarks
// ---------------------------------------------------------------------------

func BenchmarkSkiplistInsert(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		sl := NewSkiplist(Sell)
		for p := uint64(0); p < 1000; p++ {
			sl.Insert(p, newPriceLevel(p))
		}
	}
}

// BenchmarkMatch pre-populates a book each iteration and matches one crossing sweep.
func BenchmarkMatch(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		ob := NewOrderBook("T")
		var id uint64
		for p := uint64(100); p < 200; p++ {
			id++
			ob.Match(mkOrder(id, Sell, Limit, p, 10))
		}
		id++
		cross := mkOrder(id, Buy, Limit, 199, 1000) // sweeps all 100 levels
		b.StartTimer()
		ob.Match(cross)
	}
}

// BenchmarkActorThroughput measures Submit throughput under contention.
func BenchmarkActorThroughput(b *testing.B) {
	a := NewBookActor("T")
	a.Start()
	defer a.Stop()

	// Deep resting ask; buyers cross it. Reseed if it runs dry mid-run is not
	// needed because we make it far larger than any realistic b.N * qty.
	a.Submit(&Order{Side: Sell, Type: Limit, Price: 1, Quantity: 1}) // ensures a live book
	a.Submit(&Order{Side: Buy, Type: Limit, Price: 1, Quantity: 1})  // consume it, clean state

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			// Non-crossing resting bids: pure Submit path, no shared liquidity to drain.
			a.Submit(&Order{Side: Buy, Type: Limit, Price: 50, Quantity: 1})
		}
	})
}
