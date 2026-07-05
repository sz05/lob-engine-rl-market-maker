// Package models implements Phase 2 market-microstructure math models.
//
// Engine prices are uint64 fixed-point cents ($150.25 = 15025). These models
// operate in float64 dollars; convert at the boundary via float64(cents)/100.0.
// This is analytics, not the engine hot path, so float64 is acceptable here.
package models

import "math"

// RollingVolatility computes the sample standard deviation of log returns over
// a fixed-size trailing window. Log returns are ln(p_t / p_{t-1}) using dollars.
type RollingVolatility struct {
	window  int
	returns []float64 // ring buffer of the last `window` log returns
	head    int       // next write position in the ring
	count   int       // number of valid samples currently in the ring
	prevSet bool      // whether a prior price has been seen
	prevPx  float64   // previous price in dollars
}

// NewRollingVolatility creates a RollingVolatility over the last `window` log
// returns. A window < 1 is clamped to 1.
func NewRollingVolatility(window int) *RollingVolatility {
	if window < 1 {
		window = 1
	}
	return &RollingVolatility{
		window:  window,
		returns: make([]float64, window),
	}
}

// Update feeds a new price (in fixed-point cents). The very first price has no
// prior, so it only seeds the previous-price state and records no return.
func (r *RollingVolatility) Update(priceCents uint64) {
	px := float64(priceCents) / 100.0
	if !r.prevSet {
		r.prevPx = px
		r.prevSet = true
		return
	}
	if px > 0 && r.prevPx > 0 {
		ret := math.Log(px / r.prevPx)
		r.returns[r.head] = ret
		r.head = (r.head + 1) % r.window
		if r.count < r.window {
			r.count++
		}
	}
	r.prevPx = px
}

// Value returns the sample standard deviation (n-1 denominator) of the log
// returns currently in the window. Returns 0 if fewer than 2 samples.
func (r *RollingVolatility) Value() float64 {
	if r.count < 2 {
		return 0
	}
	var sum float64
	for i := 0; i < r.count; i++ {
		sum += r.returns[i]
	}
	mean := sum / float64(r.count)
	var sq float64
	for i := 0; i < r.count; i++ {
		d := r.returns[i] - mean
		sq += d * d
	}
	return math.Sqrt(sq / float64(r.count-1))
}
