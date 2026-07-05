package models

import "math"

// ASParams holds the Avellaneda-Stoikov market-maker parameters.
type ASParams struct {
	Gamma float64 // risk aversion
	Sigma float64 // volatility (per unit time, matching timeRemaining units)
	Kappa float64 // order-arrival intensity
}

// ReservationPrice is the inventory-adjusted fair value the market maker quotes
// around: r = mid - inventory * gamma * sigma^2 * timeRemaining.
// Holding positive inventory pushes the reservation price down (incentive to sell).
func ReservationPrice(mid, inventory, timeRemaining float64, p ASParams) float64 {
	return mid - inventory*p.Gamma*p.Sigma*p.Sigma*timeRemaining
}

// OptimalSpread is the total bid-ask spread the maker should post:
// delta = gamma * sigma^2 * timeRemaining + (2/gamma) * ln(1 + gamma/kappa).
func OptimalSpread(timeRemaining float64, p ASParams) float64 {
	return p.Gamma*p.Sigma*p.Sigma*timeRemaining + (2.0/p.Gamma)*math.Log(1+p.Gamma/p.Kappa)
}

// Quotes returns the optimal bid and ask, centered on the reservation price and
// separated by the optimal spread (half on each side).
func Quotes(mid, inventory, timeRemaining float64, p ASParams) (bid, ask float64) {
	r := ReservationPrice(mid, inventory, timeRemaining, p)
	d := OptimalSpread(timeRemaining, p) / 2.0
	return r - d, r + d
}
