// Package engine implements the core matching engine for a limit order book.
// All prices are uint64 fixed-point with 2 decimal places of precision.
// Example: $150.25 is stored as 15025. Never use float64 for prices.
package engine

// Side represents the direction of an order.
type Side uint8

const (
	Buy  Side = iota // 0
	Sell             // 1
)

// OrderType represents the execution policy of an order.
type OrderType uint8

const (
	// Limit sits in the book at a specific price until filled or cancelled.
	Limit OrderType = iota
	// Market executes immediately at the best available price, no price guarantee.
	Market
	// IOC (Immediate-Or-Cancel) fills as much as possible immediately; remainder is cancelled.
	IOC
	// FOK (Fill-Or-Kill) must fill the entire quantity immediately or the whole order is cancelled.
	FOK
	// GTC (Good-Till-Cancel) sits in the book indefinitely until explicitly cancelled.
	GTC
	// Iceberg shows only a visible portion; the reserve quantity is hidden and auto-replenishes.
	Iceberg
	// PostOnly is rejected if it would immediately match (i.e. it must rest in the book as a maker).
	PostOnly
)

// Order is a single instruction to buy or sell a quantity of a symbol at a price.
// All size and price fields are uint64 to guarantee deterministic fixed-point arithmetic.
// Timestamp is nanoseconds since Unix epoch, set by the actor when the order is received.
type Order struct {
	OrderID   uint64
	Symbol    string
	Side      Side
	Type      OrderType
	Price     uint64 // fixed-point, 2 decimal places: $150.25 → 15025
	Quantity  uint64 // total order quantity
	Filled    uint64 // quantity matched so far; Remaining() = Quantity - Filled
	Timestamp int64  // nanoseconds since Unix epoch

	// Iceberg-only: VisibleQty is the shown size; ReserveQty is the hidden remainder.
	VisibleQty uint64
	ReserveQty uint64
}

// Remaining returns the quantity still open (not yet filled).
func (o *Order) Remaining() uint64 {
	return o.Quantity - o.Filled
}

// IsFilled reports whether the order has been completely filled.
func (o *Order) IsFilled() bool {
	return o.Filled >= o.Quantity
}
