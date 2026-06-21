package engine

import "math/rand/v2"

const (
	maxLevel    = 16
	probability = 0.5
)

// PriceLadder is a sorted container of price levels. The Skiplist (Step 1.3) and
// the future TickArray (Step 4.0) both implement it, so OrderBook can swap the
// backing structure without touching matching logic.
type PriceLadder interface {
	Insert(price uint64, pl *PriceLevel)
	Delete(price uint64)
	Get(price uint64) (*PriceLevel, bool)
	Best() (uint64, *PriceLevel, bool)
	// TopN returns up to n price levels in match order (best first).
	TopN(n int) []*PriceLevel
}

type skiplistNode struct {
	price   uint64
	pl      *PriceLevel
	forward []*skiplistNode
}

// Skiplist keeps price levels sorted in match order:
//   - Sell side (asks): ascending, so Best() = lowest price.
//   - Buy side  (bids): descending, so Best() = highest price.
//
// The bottom level (forward[0]) is a fully sorted linked list — walking it is the
// O(1)-per-hop market-order sweep. Higher levels are express lanes for O(log N) search.
type Skiplist struct {
	head   *skiplistNode
	side   Side
	height int
}

func NewSkiplist(side Side) *Skiplist {
	return &Skiplist{
		head:   &skiplistNode{forward: make([]*skiplistNode, maxLevel)},
		side:   side,
		height: 0,
	}
}

func randomLevel() int {
	level := 1
	for level < maxLevel && rand.Float64() < probability {
		level++
	}
	return level
}

// before reports whether price a sorts before target on this side.
// Ask side is ascending (lower first); bid side is descending (higher first).
func (sl *Skiplist) before(a, target uint64) bool {
	if sl.side == Sell {
		return a < target
	}
	return a > target
}

// findPredecessors returns, for each level, the node whose forward pointer must be
// rewired to splice in (or unlink) a node at price. Top-down walk = O(log N).
func (sl *Skiplist) findPredecessors(price uint64) [maxLevel]*skiplistNode {
	var update [maxLevel]*skiplistNode
	cur := sl.head
	for i := sl.height - 1; i >= 0; i-- {
		for cur.forward[i] != nil && sl.before(cur.forward[i].price, price) {
			cur = cur.forward[i]
		}
		update[i] = cur
	}
	return update
}

// candidate returns the node at price (if present) using the level-0 predecessor.
func (sl *Skiplist) candidate(update [maxLevel]*skiplistNode) *skiplistNode {
	pred0 := sl.head
	if sl.height > 0 {
		pred0 = update[0]
	}
	return pred0.forward[0]
}

func (sl *Skiplist) Insert(price uint64, pl *PriceLevel) {
	update := sl.findPredecessors(price)

	// Already present — do not create a duplicate node.
	if c := sl.candidate(update); c != nil && c.price == price {
		return
	}

	lvl := randomLevel()
	if lvl > sl.height {
		for i := sl.height; i < lvl; i++ {
			update[i] = sl.head
		}
		sl.height = lvl
	}

	node := &skiplistNode{price: price, pl: pl, forward: make([]*skiplistNode, lvl)}
	for i := 0; i < lvl; i++ {
		node.forward[i] = update[i].forward[i]
		update[i].forward[i] = node
	}
}

func (sl *Skiplist) Delete(price uint64) {
	update := sl.findPredecessors(price)
	target := sl.candidate(update)
	if target == nil || target.price != price {
		return
	}
	for i := 0; i < sl.height; i++ {
		if update[i].forward[i] != target {
			break
		}
		update[i].forward[i] = target.forward[i]
	}
	// Shrink height if the top levels are now empty.
	for sl.height > 0 && sl.head.forward[sl.height-1] == nil {
		sl.height--
	}
}

func (sl *Skiplist) Get(price uint64) (*PriceLevel, bool) {
	update := sl.findPredecessors(price)
	if c := sl.candidate(update); c != nil && c.price == price {
		return c.pl, true
	}
	return nil, false
}

func (sl *Skiplist) Best() (uint64, *PriceLevel, bool) {
	n := sl.head.forward[0]
	if n == nil {
		return 0, nil, false
	}
	return n.price, n.pl, true
}

func (sl *Skiplist) TopN(n int) []*PriceLevel {
	res := make([]*PriceLevel, 0, n)
	for cur := sl.head.forward[0]; cur != nil && len(res) < n; cur = cur.forward[0] {
		res = append(res, cur.pl)
	}
	return res
}

// compile-time assertion that Skiplist satisfies PriceLadder.
var _ PriceLadder = (*Skiplist)(nil)
