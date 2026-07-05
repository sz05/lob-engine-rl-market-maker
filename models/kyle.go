package models

// KyleEstimator estimates Kyle's lambda via a rolling ordinary-least-squares
// regression of price impact on signed order flow:
//
//	delta_price = lambda * signed_order_flow + noise
//
// Lambda is the OLS slope (with intercept) over the trailing window:
// cov(x, y) / var(x). A high lambda signals informed trading (large price
// impact per unit of order flow).
type KyleEstimator struct {
	window int
	xs     []float64 // ring buffer of signed order flow
	ys     []float64 // ring buffer of delta price (dollars)
	head   int
	count  int
}

// NewKyleEstimator creates an estimator over the last `window` observations.
// A window < 2 is clamped to 2 (need at least 2 points for a slope).
func NewKyleEstimator(window int) *KyleEstimator {
	if window < 2 {
		window = 2
	}
	return &KyleEstimator{
		window: window,
		xs:     make([]float64, window),
		ys:     make([]float64, window),
	}
}

// Update records one (signedFlow, deltaPriceDollars) observation.
func (k *KyleEstimator) Update(deltaPriceDollars, signedFlow float64) {
	k.xs[k.head] = signedFlow
	k.ys[k.head] = deltaPriceDollars
	k.head = (k.head + 1) % k.window
	if k.count < k.window {
		k.count++
	}
}

// Lambda returns the OLS slope cov(x,y)/var(x) over the window. Returns 0 if
// there are fewer than 2 points or var(x) is 0 (no variation in order flow).
func (k *KyleEstimator) Lambda() float64 {
	if k.count < 2 {
		return 0
	}
	n := float64(k.count)
	var sx, sy float64
	for i := 0; i < k.count; i++ {
		sx += k.xs[i]
		sy += k.ys[i]
	}
	mx := sx / n
	my := sy / n

	var cov, varx float64
	for i := 0; i < k.count; i++ {
		dx := k.xs[i] - mx
		cov += dx * (k.ys[i] - my)
		varx += dx * dx
	}
	if varx == 0 {
		return 0
	}
	return cov / varx
}
