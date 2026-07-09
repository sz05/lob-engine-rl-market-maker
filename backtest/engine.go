// Package backtest drives a simple market simulation and runs the
// Avellaneda-Stoikov market maker against it, tracking inventory, cash, and
// mark-to-market equity.
//
// Engine prices are uint64 fixed-point cents, but this package is analytics
// (not the engine hot path), so it works entirely in float64 dollars — the same
// convention the models package uses.
package backtest

import (
	"math"
	"math/rand"

	"github.com/sz05/trading_engine/models"
)

// Result summarizes a completed backtest run.
type Result struct {
	PnL            float64 // final equity - initial equity (dollars)
	Sharpe         float64 // annualized-style Sharpe of per-step equity returns
	MaxDrawdown    float64 // largest peak-to-trough drop on the equity curve (>= 0)
	NumTrades      int     // total number of fills (buys + sells)
	FinalInventory float64 // signed inventory held at the end (units)
}

// Config holds the market-simulation and fill-model knobs for a Backtester.
type Config struct {
	Steps int     // number of simulation steps
	Dt    float64 // time increment per step (in the same units as Sigma/timeRemaining)
	// Sigma is the volatility of the simulated mid-price path (dollars per
	// sqrt-time). The A-S model has its own Sigma inside ASParams; keeping the
	// path sigma separate lets the maker be mis-calibrated on purpose.
	Sigma float64
	// FillKappa controls how fill probability decays with distance from the
	// mid: P(fill) = exp(-FillKappa * delta), where delta is the quote's
	// distance from the current mid in dollars. Larger => fewer fills.
	FillKappa float64
	// TradeSize is the quantity transacted on each fill (units).
	TradeSize float64
}

// Backtester holds the maker parameters, the starting mid-price, and the
// simulation configuration.
type Backtester struct {
	Params   models.ASParams
	StartMid float64 // starting mid-price in dollars
	Cfg      Config
}

// New builds a Backtester with the given parameters, starting mid, and config.
func New(params models.ASParams, startMid float64, cfg Config) *Backtester {
	return &Backtester{Params: params, StartMid: startMid, Cfg: cfg}
}

// fillProb returns the probability that a resting quote at signed distance
// `delta` from the mid gets hit. Negative distances (a quote already through
// the mid) fill with certainty; otherwise probability decays exponentially.
func fillProb(delta, kappa float64) float64 {
	if delta <= 0 {
		return 1.0
	}
	return math.Exp(-kappa * delta)
}

// Run executes the backtest with the supplied random source and returns the
// aggregate Result. Passing the same seeded *rand.Rand yields identical output.
func (b *Backtester) Run(rng *rand.Rand) Result {
	steps := b.Cfg.Steps
	if steps < 1 {
		steps = 1
	}
	dt := b.Cfg.Dt
	if dt <= 0 {
		dt = 1.0
	}

	mid := b.StartMid
	inventory := 0.0
	cash := 0.0
	tradeSize := b.Cfg.TradeSize
	if tradeSize <= 0 {
		tradeSize = 1.0
	}

	initialEquity := cash + inventory*mid // == 0 with a flat start, but stay general
	equity := initialEquity

	// Equity curve tracking for drawdown and per-step returns.
	peak := equity
	maxDrawdown := 0.0
	prevEquity := equity
	numTrades := 0

	// Per-step simple returns of equity (guarding against a zero base).
	returns := make([]float64, 0, steps)

	// arithmetic Brownian motion: dS = sigma * sqrt(dt) * Z
	stepStd := b.Cfg.Sigma * math.Sqrt(dt)

	totalTime := float64(steps) * dt

	for i := 0; i < steps; i++ {
		elapsed := float64(i) * dt
		timeRemaining := totalTime - elapsed
		if timeRemaining <= 0 {
			timeRemaining = dt
		}

		// A-S optimal quotes around the inventory-adjusted reservation price.
		bid, ask := models.Quotes(mid, inventory, timeRemaining, b.Params)

		// Distance of each quote from the mid (dollars). A buy resting at our
		// bid gets lifted when a seller crosses down to it; likewise our ask.
		bidDist := mid - bid
		askDist := ask - mid

		// Model fills probabilistically. A hit on our bid means we BUY
		// (inventory up, cash down); a hit on our ask means we SELL.
		if rng.Float64() < fillProb(bidDist, b.Cfg.FillKappa) {
			inventory += tradeSize
			cash -= bid * tradeSize
			numTrades++
		}
		if rng.Float64() < fillProb(askDist, b.Cfg.FillKappa) {
			inventory -= tradeSize
			cash += ask * tradeSize
			numTrades++
		}

		// Advance the mid-price path (arithmetic Brownian motion).
		mid += stepStd * rng.NormFloat64()
		if mid < 0 {
			mid = 0
		}

		// Mark-to-market equity at the new mid.
		equity = cash + inventory*mid

		// Per-step return (guard divide-by-zero on the base).
		if prevEquity != 0 {
			returns = append(returns, (equity-prevEquity)/math.Abs(prevEquity))
		} else if equity != 0 {
			returns = append(returns, equity)
		} else {
			returns = append(returns, 0)
		}
		prevEquity = equity

		// Drawdown: track running peak and the worst peak-to-trough drop.
		if equity > peak {
			peak = equity
		}
		if dd := peak - equity; dd > maxDrawdown {
			maxDrawdown = dd
		}
	}

	pnl := equity - initialEquity
	sharpe := computeSharpe(returns, steps)

	// Numerical safety: never return NaN/Inf.
	if math.IsNaN(sharpe) || math.IsInf(sharpe, 0) {
		sharpe = 0
	}
	if maxDrawdown < 0 {
		maxDrawdown = 0
	}

	return Result{
		PnL:            pnl,
		Sharpe:         sharpe,
		MaxDrawdown:    maxDrawdown,
		NumTrades:      numTrades,
		FinalInventory: inventory,
	}
}

// computeSharpe returns mean(returns)/stddev(returns) * sqrt(steps). It guards
// every divide-by-zero path so the result is always finite.
func computeSharpe(returns []float64, steps int) float64 {
	n := len(returns)
	if n < 2 {
		return 0
	}
	var sum float64
	for _, r := range returns {
		sum += r
	}
	mean := sum / float64(n)

	var sq float64
	for _, r := range returns {
		d := r - mean
		sq += d * d
	}
	std := math.Sqrt(sq / float64(n-1))
	// Guard both exact-zero and floating-point-noise-sized std so a
	// near-constant return series can't blow up into a giant Sharpe.
	if std < 1e-15 {
		return 0
	}
	return (mean / std) * math.Sqrt(float64(steps))
}
