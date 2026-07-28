package engine

// TickArray is a price-indexed array implementation of PriceLadder (Step 4.0).
// For instruments with a known, bounded price range and a fixed tick size, every
// legal price maps directly to an array slot, so lookups/inserts/deletes are O(1)
// with no pointer chasing. Sweeping levels walks contiguous memory, which the CPU
// prefetcher loves — far faster than the Skiplist's pointer-hopping bottom lane.
//
// Match order matches the Skiplist:
//   - Sell side (asks): best = lowest occupied price  = lowest occupied index.
//   - Buy side  (bids): best = highest occupied price = highest occupied index.
type TickArray struct {
	side     Side
	tickSize uint64
	minPrice uint64
	maxPrice uint64
	levels   []*PriceLevel
	count    int // number of occupied (non-nil) slots
	bestIdx  int // cached best index; -1 when empty
}

// NewTickArray builds a ladder covering [minPrice, maxPrice] inclusive in tickSize
// increments. levels has length (maxPrice-minPrice)/tickSize + 1.
func NewTickArray(side Side, tickSize, minPrice, maxPrice uint64) *TickArray {
	if tickSize == 0 {
		panic("tickSize must be > 0")
	}
	if maxPrice < minPrice {
		panic("maxPrice must be >= minPrice")
	}
	n := (maxPrice-minPrice)/tickSize + 1
	return &TickArray{
		side:     side,
		tickSize: tickSize,
		minPrice: minPrice,
		maxPrice: maxPrice,
		levels:   make([]*PriceLevel, n),
		bestIdx:  -1,
	}
}

// inRange reports whether price lands on a legal tick within [minPrice, maxPrice].
func (t *TickArray) inRange(price uint64) bool {
	if price < t.minPrice || price > t.maxPrice {
		return false
	}
	return (price-t.minPrice)%t.tickSize == 0
}

// index maps a legal price to its slot. Caller must have checked inRange.
func (t *TickArray) index(price uint64) int {
	return int((price - t.minPrice) / t.tickSize)
}

func (t *TickArray) priceAt(idx int) uint64 {
	return t.minPrice + uint64(idx)*t.tickSize
}

// isBetter reports whether index a is a better (earlier in match order) best than b.
// Sell: lower index is better. Buy: higher index is better.
func (t *TickArray) isBetter(a, b int) bool {
	if t.side == Sell {
		return a < b
	}
	return a > b
}

func (t *TickArray) Insert(price uint64, pl *PriceLevel) {
	if !t.inRange(price) {
		return // out-of-range prices are silently ignored
	}
	i := t.index(price)
	if t.levels[i] == nil {
		t.count++
	}
	t.levels[i] = pl
	if t.bestIdx == -1 || t.isBetter(i, t.bestIdx) {
		t.bestIdx = i
	}
}

func (t *TickArray) Delete(price uint64) {
	if !t.inRange(price) {
		return
	}
	i := t.index(price)
	if t.levels[i] == nil {
		return
	}
	t.levels[i] = nil
	t.count--
	if t.count == 0 {
		t.bestIdx = -1
		return
	}
	// Only rescan when we removed the current best; the cursor scans outward
	// (toward the next best in match order) to the nearest occupied slot.
	if i == t.bestIdx {
		t.bestIdx = t.scanFrom(i)
	}
}

// scanFrom finds the nearest occupied slot at or beyond from in match order.
// Returns -1 if none (should not happen when count > 0 and from is the old best).
func (t *TickArray) scanFrom(from int) int {
	if t.side == Sell {
		for j := from; j < len(t.levels); j++ {
			if t.levels[j] != nil {
				return j
			}
		}
		return -1
	}
	for j := from; j >= 0; j-- {
		if t.levels[j] != nil {
			return j
		}
	}
	return -1
}

func (t *TickArray) Get(price uint64) (*PriceLevel, bool) {
	if !t.inRange(price) {
		return nil, false
	}
	pl := t.levels[t.index(price)]
	if pl == nil {
		return nil, false
	}
	return pl, true
}

func (t *TickArray) Best() (uint64, *PriceLevel, bool) {
	if t.bestIdx == -1 {
		return 0, nil, false
	}
	return t.priceAt(t.bestIdx), t.levels[t.bestIdx], true
}

// TopN walks from best in match order collecting up to n occupied levels.
func (t *TickArray) TopN(n int) []*PriceLevel {
	if n <= 0 || t.bestIdx == -1 {
		return nil
	}
	res := make([]*PriceLevel, 0, n)
	if t.side == Sell {
		for j := t.bestIdx; j < len(t.levels) && len(res) < n; j++ {
			if t.levels[j] != nil {
				res = append(res, t.levels[j])
			}
		}
	} else {
		for j := t.bestIdx; j >= 0 && len(res) < n; j-- {
			if t.levels[j] != nil {
				res = append(res, t.levels[j])
			}
		}
	}
	return res
}

// compile-time assertion that TickArray satisfies PriceLadder.
var _ PriceLadder = (*TickArray)(nil)

// NewOrderBookTick builds an OrderBook backed by TickArray bid/ask sides for a
// known instrument. Matching logic is untouched — it only sees PriceLadder.
func NewOrderBookTick(symbol string, tickSize, minPrice, maxPrice uint64) *OrderBook {
	return &OrderBook{
		Symbol:     symbol,
		BidSide:    NewTickArray(Buy, tickSize, minPrice, maxPrice),
		AskSide:    NewTickArray(Sell, tickSize, minPrice, maxPrice),
		OrderIndex: make(map[uint64]*Order),
	}
}
