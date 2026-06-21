package engine

import "testing"

func mkOrder(id uint64, side Side, typ OrderType, price, qty uint64) *Order {
	return &Order{OrderID: id, Side: side, Type: typ, Price: price, Quantity: qty}
}

// bestAsk / bestBid helpers for assertions.
func askVol(ob *OrderBook, price uint64) uint64 {
	if lv, ok := ob.AskSide.Get(price); ok {
		return lv.TotalVolume
	}
	return 0
}
func bidVol(ob *OrderBook, price uint64) uint64 {
	if lv, ok := ob.BidSide.Get(price); ok {
		return lv.TotalVolume
	}
	return 0
}

// Test 1: No match — a lone sell rests in the book.
func TestMatch_NoMatch(t *testing.T) {
	ob := NewOrderBook("T")
	trades := ob.Match(mkOrder(1, Sell, Limit, 101, 100))
	if len(trades) != 0 {
		t.Fatalf("expected no trades, got %d", len(trades))
	}
	if got := askVol(ob, 101); got != 100 {
		t.Fatalf("expected 100 resting @101, got %d", got)
	}
}

// Test 2: Full match — sell then buy at the same price, both gone.
func TestMatch_FullMatch(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 101, 100))
	trades := ob.Match(mkOrder(2, Buy, Limit, 101, 100))
	if len(trades) != 1 || trades[0].Quantity != 100 || trades[0].Price != 101 {
		t.Fatalf("expected one trade 100@101, got %+v", trades)
	}
	if _, _, ok := ob.AskSide.Best(); ok {
		t.Fatal("ask side should be empty")
	}
	if _, _, ok := ob.BidSide.Best(); ok {
		t.Fatal("bid side should be empty")
	}
}

// Test 3: Partial fill — sell 100, buy 60, 40 remain on the ask.
func TestMatch_PartialFill(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 101, 100))
	trades := ob.Match(mkOrder(2, Buy, Limit, 101, 60))
	if len(trades) != 1 || trades[0].Quantity != 60 {
		t.Fatalf("expected one trade of 60, got %+v", trades)
	}
	if got := askVol(ob, 101); got != 40 {
		t.Fatalf("expected 40 remaining @101, got %d", got)
	}
}

// Test 4: Price improvement — resting sell @98, incoming buy @102 trades at 98.
func TestMatch_PriceImprovement(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 98, 100))
	trades := ob.Match(mkOrder(2, Buy, Limit, 102, 100))
	if len(trades) != 1 || trades[0].Price != 98 {
		t.Fatalf("expected trade at maker price 98, got %+v", trades)
	}
}

// Test 5: Price-time priority — Alice & Carol @101 fill before Bob @102; FIFO within level.
func TestMatch_PriceTimePriority(t *testing.T) {
	ob := NewOrderBook("T")
	alice := mkOrder(1, Sell, Limit, 101, 100)
	bob := mkOrder(2, Sell, Limit, 102, 50)
	carol := mkOrder(3, Sell, Limit, 101, 100)
	ob.Match(alice)
	ob.Match(bob)
	ob.Match(carol)

	dave := mkOrder(4, Buy, Market, 0, 200)
	trades := ob.Match(dave)

	if len(trades) != 2 {
		t.Fatalf("expected 2 trades, got %d: %+v", len(trades), trades)
	}
	if trades[0].MakerID != 1 || trades[0].Quantity != 100 {
		t.Fatalf("first fill should be Alice(1) x100, got maker=%d qty=%d", trades[0].MakerID, trades[0].Quantity)
	}
	if trades[1].MakerID != 3 || trades[1].Quantity != 100 {
		t.Fatalf("second fill should be Carol(3) x100, got maker=%d qty=%d", trades[1].MakerID, trades[1].Quantity)
	}
	if !dave.IsFilled() {
		t.Fatal("Dave should be fully filled")
	}
	if got := askVol(ob, 102); got != 50 {
		t.Fatalf("Bob's 50@102 should be untouched, got %d", got)
	}
	if _, ok := ob.AskSide.Get(101); ok {
		t.Fatal("101 level should be gone")
	}
}

// Test 6: Multi-level sweep — a large buy eats several ask levels in order.
func TestMatch_MultiLevelSweep(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 100, 50))
	ob.Match(mkOrder(2, Sell, Limit, 101, 50))
	ob.Match(mkOrder(3, Sell, Limit, 102, 50))

	trades := ob.Match(mkOrder(4, Buy, Limit, 102, 150))
	if len(trades) != 3 {
		t.Fatalf("expected 3 trades across levels, got %d", len(trades))
	}
	want := []uint64{100, 101, 102}
	for i, p := range want {
		if trades[i].Price != p {
			t.Fatalf("trade %d expected price %d, got %d", i, p, trades[i].Price)
		}
	}
	if _, _, ok := ob.AskSide.Best(); ok {
		t.Fatal("ask side should be swept empty")
	}
}

// IOC: fills what it can, drops the rest (does not rest).
func TestMatch_IOC(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 101, 40))
	trades := ob.Match(mkOrder(2, Buy, IOC, 101, 100))
	if len(trades) != 1 || trades[0].Quantity != 40 {
		t.Fatalf("expected one 40 fill, got %+v", trades)
	}
	if _, _, ok := ob.BidSide.Best(); ok {
		t.Fatal("IOC remainder must not rest")
	}
}

// FOK: all-or-nothing. Not enough liquidity → no trades, nothing rests.
func TestMatch_FOK_Kill(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 101, 40))
	trades := ob.Match(mkOrder(2, Buy, FOK, 101, 100))
	if len(trades) != 0 {
		t.Fatalf("FOK should not partially fill, got %+v", trades)
	}
	if got := askVol(ob, 101); got != 40 {
		t.Fatalf("resting liquidity should be untouched, got %d", got)
	}
}

// FOK: enough liquidity → fully fills.
func TestMatch_FOK_Fill(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 101, 60))
	ob.Match(mkOrder(2, Sell, Limit, 101, 60))
	trades := ob.Match(mkOrder(3, Buy, FOK, 101, 100))
	if len(trades) == 0 {
		t.Fatal("FOK should have filled")
	}
	var total uint64
	for _, tr := range trades {
		total += tr.Quantity
	}
	if total != 100 {
		t.Fatalf("FOK should fill exactly 100, got %d", total)
	}
}

// PostOnly: rejected if it would cross; rests if it would not.
func TestMatch_PostOnly(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 101, 50))

	// Would cross (buy @101 vs ask 101) → reject, nothing rests.
	trades := ob.Match(mkOrder(2, Buy, PostOnly, 101, 50))
	if len(trades) != 0 {
		t.Fatalf("PostOnly crossing should not trade, got %+v", trades)
	}
	if _, _, ok := ob.BidSide.Best(); ok {
		t.Fatal("rejected PostOnly must not rest")
	}

	// Would not cross (buy @100 vs ask 101) → rests.
	ob.Match(mkOrder(3, Buy, PostOnly, 100, 50))
	if got := bidVol(ob, 100); got != 50 {
		t.Fatalf("non-crossing PostOnly should rest, got %d", got)
	}
}

// The Phase 1 Completion Test (verbatim from CLAUDE.md).
func TestPhase1Completion(t *testing.T) {
	ob := NewOrderBook("T")
	ob.Match(mkOrder(1, Sell, Limit, 101, 100)) // Alice
	ob.Match(mkOrder(2, Sell, Limit, 102, 50))  // Bob
	ob.Match(mkOrder(3, Sell, Limit, 101, 100)) // Carol

	dave := mkOrder(4, Buy, Market, 0, 200)
	trades := ob.Match(dave)

	if len(trades) != 2 {
		t.Fatalf("Dave should generate 2 fills, got %d", len(trades))
	}
	if trades[0].MakerID != 1 || trades[1].MakerID != 3 {
		t.Fatalf("Dave should fill Alice then Carol, got makers %d,%d", trades[0].MakerID, trades[1].MakerID)
	}
	if !dave.IsFilled() {
		t.Fatal("Dave should be fully filled")
	}
	// Final book: exactly one ask level (Bob 50@102), bid side empty.
	if got := askVol(ob, 102); got != 50 {
		t.Fatalf("Bob 50@102 should remain, got %d", got)
	}
	if len(ob.AskSide.TopN(10)) != 1 {
		t.Fatalf("expected exactly one ask level, got %d", len(ob.AskSide.TopN(10)))
	}
	if _, _, ok := ob.BidSide.Best(); ok {
		t.Fatal("bid side must be empty")
	}
}
