package engine

// Trade is a single execution: one resting (maker) order matched against an
// incoming (taker) order. Price is the maker's resting price — price improvement
// always accrues to the taker. Quantity/Price are uint64 fixed-point, same scale
// as Order.Price.
type Trade struct {
	Symbol    string
	Price     uint64 // maker (resting) price, fixed-point
	Quantity  uint64
	MakerID   uint64 // resting order that was hit
	TakerID   uint64 // incoming order that crossed
	TakerSide Side   // side of the aggressor
	Timestamp int64  // ns since epoch
}
