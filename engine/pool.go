package engine

import "sync"

// Hard rule: reuse *Order and *Trade via sync.Pool to keep the matching hot path
// allocation-free and starve the GC. Always zero on Put so no field leaks into the
// next use.

var orderPool = sync.Pool{New: func() any { return new(Order) }}
var tradePool = sync.Pool{New: func() any { return new(Trade) }}

// GetOrder returns a zeroed *Order from the pool.
func GetOrder() *Order {
	return orderPool.Get().(*Order)
}

// PutOrder zeroes and returns an *Order to the pool. Never touch o after Put.
func PutOrder(o *Order) {
	*o = Order{}
	orderPool.Put(o)
}

// GetTrade returns a zeroed *Trade from the pool.
func GetTrade() *Trade {
	return tradePool.Get().(*Trade)
}

// PutTrade zeroes and returns a *Trade to the pool.
func PutTrade(t *Trade) {
	*t = Trade{}
	tradePool.Put(t)
}
