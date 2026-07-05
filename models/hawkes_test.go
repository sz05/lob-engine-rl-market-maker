package models

import (
	"math"
	"math/rand"
	"sort"
	"testing"
)

func TestIntensity(t *testing.T) {
	p := HawkesParams{Mu: 0.5, Alpha: 1.0, Beta: 2.0}

	// No history -> baseline mu.
	if got := Intensity(1.0, nil, p); math.Abs(got-0.5) > 1e-12 {
		t.Fatalf("Intensity no history = %v, want %v", got, 0.5)
	}

	// One event at t=1, evaluate at t=2: mu + alpha*exp(-beta*1).
	hist := []float64{1.0}
	want := 0.5 + 1.0*math.Exp(-2.0*1.0)
	if got := Intensity(2.0, hist, p); math.Abs(got-want) > 1e-12 {
		t.Fatalf("Intensity = %v, want %v", got, want)
	}

	// Events at or after t do not contribute (strictly-before rule).
	if got := Intensity(1.0, []float64{1.0, 2.0}, p); math.Abs(got-0.5) > 1e-12 {
		t.Fatalf("Intensity with future events = %v, want %v", got, 0.5)
	}
}

func TestIntensityJumpsAfterEvent(t *testing.T) {
	p := HawkesParams{Mu: 0.5, Alpha: 1.0, Beta: 2.0}
	hist := []float64{1.0}
	before := Intensity(1.0-1e-9, nil, p) // no event yet
	after := Intensity(1.0+1e-9, hist, p) // event just fired
	if !(after > before) {
		t.Fatalf("intensity should jump up after event: before=%v after=%v", before, after)
	}
}

func TestSimulateReproducibleAndValid(t *testing.T) {
	p := HawkesParams{Mu: 1.0, Alpha: 0.5, Beta: 1.5} // Alpha<Beta stationary
	T := 50.0

	rng1 := rand.New(rand.NewSource(42))
	ev1 := Simulate(T, p, rng1)

	rng2 := rand.New(rand.NewSource(42))
	ev2 := Simulate(T, p, rng2)

	// Reproducible for the same seed.
	if len(ev1) != len(ev2) {
		t.Fatalf("non-reproducible length: %d vs %d", len(ev1), len(ev2))
	}
	for i := range ev1 {
		if ev1[i] != ev2[i] {
			t.Fatalf("non-reproducible event %d: %v vs %v", i, ev1[i], ev2[i])
		}
	}

	// Positive event count (with mu=1 over T=50 this is overwhelmingly likely).
	if len(ev1) == 0 {
		t.Fatalf("expected positive event count")
	}

	// Sorted and within [0, T].
	if !sort.Float64sAreSorted(ev1) {
		t.Fatalf("event times not sorted: %v", ev1)
	}
	for _, e := range ev1 {
		if e < 0 || e > T {
			t.Fatalf("event %v outside [0, %v]", e, T)
		}
	}
}
