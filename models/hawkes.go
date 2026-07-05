package models

import (
	"math"
	"math/rand"
)

// HawkesParams holds the parameters of a 1-D self-exciting Hawkes process with
// an exponential kernel. Alpha < Beta is required for stationarity (a finite
// long-run event rate).
type HawkesParams struct {
	Mu    float64 // baseline intensity
	Alpha float64 // jump in intensity per event
	Beta  float64 // exponential decay rate
}

// Intensity returns lambda(t) = Mu + sum_{t_i < t} Alpha * exp(-Beta*(t - t_i)).
// Only events strictly before t contribute (an event excites future intensity).
func Intensity(t float64, history []float64, p HawkesParams) float64 {
	lambda := p.Mu
	for _, ti := range history {
		if ti < t {
			lambda += p.Alpha * math.Exp(-p.Beta*(t-ti))
		}
	}
	return lambda
}

// Simulate draws event times in [0, T] via Ogata's thinning algorithm. The
// injected *rand.Rand makes runs reproducible for a fixed seed. The returned
// slice is sorted ascending. A nil rng falls back to the global source.
func Simulate(T float64, p HawkesParams, rng *rand.Rand) []float64 {
	f64 := rand.Float64
	if rng != nil {
		f64 = rng.Float64
	}

	events := make([]float64, 0, 16)
	t := 0.0
	for t < T {
		// Upper bound on intensity on (t, ...): intensity is non-increasing
		// between events, so lambda(t+) dominates until the next event.
		lambdaBar := Intensity(t, events, p) + p.Alpha
		if lambdaBar <= 0 {
			break
		}
		// Draw next candidate time from a homogeneous Poisson of rate lambdaBar.
		u := f64()
		w := -math.Log(u) / lambdaBar
		t += w
		if t >= T {
			break
		}
		// Accept with probability lambda(t)/lambdaBar (thinning).
		d := f64()
		if d*lambdaBar <= Intensity(t, events, p) {
			events = append(events, t)
		}
	}
	return events
}
