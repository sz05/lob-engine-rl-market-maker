package models

import "github.com/sz05/trading_engine/engine"

// OFICalculator computes Order Flow Imbalance (Cont, Kukanov & Stoikov) across
// the top-N price levels of the book. Positive OFI indicates net buying pressure.
//
// The level-l contribution follows the standard level-1 OFI rules applied per
// level, comparing each side's (price, volume) against the previous snapshot:
//
//	bid e_b: P_b>prevP_b -> +V_b ; P_b==prevP_b -> +(V_b-prevV_b) ; P_b<prevP_b -> -prevV_b
//	ask e_a: P_a<prevP_a -> +V_a ; P_a==prevP_a -> +(V_a-prevV_a) ; P_a>prevP_a -> -prevV_a
//	OFI_level = e_b - e_a, total OFI = sum over the top N levels.
type OFICalculator struct {
	N        int
	prevBids []engine.Level
	prevAsks []engine.Level
	primed   bool
}

// NewOFICalculator returns a calculator over the top N levels. N < 1 clamps to 1.
func NewOFICalculator(n int) *OFICalculator {
	if n < 1 {
		n = 1
	}
	return &OFICalculator{N: n}
}

// Update ingests the current top-N book snapshot (bids highest-first, asks
// lowest-first) and returns the OFI for this step. The first call has no prior
// snapshot: it stores the snapshot and returns 0.
func (c *OFICalculator) Update(bids, asks []engine.Level) float64 {
	if !c.primed {
		c.snapshot(bids, asks)
		c.primed = true
		return 0
	}

	var total float64
	for i := 0; i < c.N; i++ {
		eb := sideContribution(levelAt(bids, i), levelAt(c.prevBids, i), true)
		ea := sideContribution(levelAt(asks, i), levelAt(c.prevAsks, i), false)
		total += eb - ea
	}

	c.snapshot(bids, asks)
	return total
}

// isBid selects the bid rule set; otherwise the ask rule set is applied.
func sideContribution(cur, prev engine.Level, isBid bool) float64 {
	// A missing level (empty book side) is treated as price 0, volume 0.
	if isBid {
		switch {
		case cur.Price > prev.Price:
			return float64(cur.Volume)
		case cur.Price == prev.Price:
			return float64(cur.Volume) - float64(prev.Volume)
		default: // cur.Price < prev.Price
			return -float64(prev.Volume)
		}
	}
	switch {
	case cur.Price < prev.Price:
		return float64(cur.Volume)
	case cur.Price == prev.Price:
		return float64(cur.Volume) - float64(prev.Volume)
	default: // cur.Price > prev.Price
		return -float64(prev.Volume)
	}
}

// levelAt returns the level at index i, or a zero Level if out of range.
func levelAt(levels []engine.Level, i int) engine.Level {
	if i < len(levels) {
		return levels[i]
	}
	return engine.Level{}
}

// snapshot stores a defensive copy of the current top-N levels.
func (c *OFICalculator) snapshot(bids, asks []engine.Level) {
	c.prevBids = copyLevels(bids, c.N)
	c.prevAsks = copyLevels(asks, c.N)
}

func copyLevels(levels []engine.Level, n int) []engine.Level {
	if n > len(levels) {
		n = len(levels)
	}
	out := make([]engine.Level, n)
	copy(out, levels[:n])
	return out
}
