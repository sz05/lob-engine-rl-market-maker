package engine

// opposite returns the ladder an incoming order matches against.
func (ob *OrderBook) opposite(side Side) PriceLadder {
	if side == Buy {
		return ob.AskSide
	}
	return ob.BidSide
}

// crosses reports whether the incoming order is willing to trade at restingPrice.
// Market orders always cross. Buys cross when they bid at or above the ask; sells
// cross when they ask at or below the bid.
func (ob *OrderBook) crosses(o *Order, restingPrice uint64) bool {
	if o.Type == Market {
		return true
	}
	if o.Side == Buy {
		return o.Price >= restingPrice
	}
	return o.Price <= restingPrice
}

// canFullyFill reports whether o can be completely filled against opp right now.
// Used by FOK before any state is mutated.
func (ob *OrderBook) canFullyFill(o *Order, opp PriceLadder) bool {
	need := o.Remaining()
	for _, lv := range opp.TopN(1 << 30) {
		if !ob.crosses(o, lv.Price) {
			break
		}
		if lv.TotalVolume >= need {
			return true
		}
		need -= lv.TotalVolume
	}
	return false
}

// Match runs an incoming order against the book with strict price-time priority and
// returns the executed trades (maker price wins — price improvement goes to the taker).
// Unfilled remainder is handled per order type: Limit/GTC/PostOnly/Iceberg rest in the
// book; Market/IOC/FOK remainders are dropped.
func (ob *OrderBook) Match(o *Order) []*Trade {
	opp := ob.opposite(o.Side)

	// PostOnly must never take liquidity: reject outright if it would cross.
	if o.Type == PostOnly {
		if price, _, ok := opp.Best(); ok && ob.crosses(o, price) {
			return nil
		}
	}

	// FOK is all-or-nothing: kill before touching the book if it can't fully fill.
	if o.Type == FOK && !ob.canFullyFill(o, opp) {
		return nil
	}

	var trades []*Trade
	for o.Remaining() > 0 {
		price, level, ok := opp.Best()
		if !ok || !ob.crosses(o, price) {
			break
		}

		// Drain this level FIFO (price-time priority).
		for o.Remaining() > 0 {
			resting := level.Front()
			if resting == nil {
				break
			}
			qty := min(o.Remaining(), resting.Remaining())

			o.Filled += qty
			resting.Filled += qty
			level.TotalVolume -= qty

			t := GetTrade()
			t.Symbol = ob.Symbol
			t.Price = resting.Price
			t.Quantity = qty
			t.MakerID = resting.OrderID
			t.TakerID = o.OrderID
			t.TakerSide = o.Side
			t.Timestamp = o.Timestamp
			trades = append(trades, t)

			if resting.IsFilled() {
				// Remaining() is now 0, so Cancel's volume adjustment is a no-op.
				level.Cancel(resting.OrderID)
				delete(ob.OrderIndex, resting.OrderID)
			}
		}

		if level.Len() == 0 {
			opp.Delete(price)
		}
	}

	if o.Remaining() > 0 {
		switch o.Type {
		case Limit, GTC, PostOnly, Iceberg:
			ob.addToBook(o)
			// Market, IOC, FOK: remainder is dropped.
		}
	}
	return trades
}
