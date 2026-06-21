package engine

// Level is a flat (price, volume) pair for depth snapshots.
type Level struct {
	Price  uint64
	Volume uint64
}

// OrderBook holds both sides of the book plus a global index for O(1) cancel by ID.
// BidSide/AskSide are the PriceLadder interface so a TickArray (Step 4.0) can be
// swapped in without touching matching logic.
type OrderBook struct {
	Symbol     string
	BidSide    PriceLadder
	AskSide    PriceLadder
	OrderIndex map[uint64]*Order
}

func NewOrderBook(symbol string) *OrderBook {
	return &OrderBook{
		Symbol:     symbol,
		BidSide:    NewSkiplist(Buy),
		AskSide:    NewSkiplist(Sell),
		OrderIndex: make(map[uint64]*Order),
	}
}

// ladder returns the resting side for an order of the given side.
func (ob *OrderBook) ladder(side Side) PriceLadder {
	if side == Buy {
		return ob.BidSide
	}
	return ob.AskSide
}

// addToBook inserts a resting order into its side, creating the price level if needed.
func (ob *OrderBook) addToBook(o *Order) {
	l := ob.ladder(o.Side)
	level, ok := l.Get(o.Price)
	if !ok {
		level = newPriceLevel(o.Price)
		l.Insert(o.Price, level)
	}
	level.Enqueue(o)
	ob.OrderIndex[o.OrderID] = o
}

// removeFromBook cancels a resting order by ID, dropping the price level if it empties.
func (ob *OrderBook) removeFromBook(orderID uint64) bool {
	o, ok := ob.OrderIndex[orderID]
	if !ok {
		return false
	}
	l := ob.ladder(o.Side)
	if level, ok := l.Get(o.Price); ok {
		level.Cancel(orderID)
		if level.Len() == 0 {
			l.Delete(o.Price)
		}
	}
	delete(ob.OrderIndex, orderID)
	return true
}

func (ob *OrderBook) BestBid() (uint64, bool) {
	p, _, ok := ob.BidSide.Best()
	return p, ok
}

func (ob *OrderBook) BestAsk() (uint64, bool) {
	p, _, ok := ob.AskSide.Best()
	return p, ok
}

// Spread returns ask-bid. ok=false if either side is empty; returns 0 on a crossed book.
func (ob *OrderBook) Spread() (uint64, bool) {
	bid, okb := ob.BestBid()
	ask, oka := ob.BestAsk()
	if !okb || !oka {
		return 0, false
	}
	if ask < bid {
		return 0, true
	}
	return ask - bid, true
}

// Depth returns up to n price levels per side, best first.
func (ob *OrderBook) Depth(n int) (bids, asks []Level) {
	for _, pl := range ob.BidSide.TopN(n) {
		bids = append(bids, Level{Price: pl.Price, Volume: pl.TotalVolume})
	}
	for _, pl := range ob.AskSide.TopN(n) {
		asks = append(asks, Level{Price: pl.Price, Volume: pl.TotalVolume})
	}
	return bids, asks
}
