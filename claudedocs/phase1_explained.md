# Phase 1 — Core Matching Engine

Phase 1 delivers a complete, single-symbol limit-order-book (LOB) matching engine in Go, plus a thin REST gateway and a React UI so a human can drive it. The engine is the answer to one question: **"given the orders that have arrived, what trades execute, and what rests in the book?"** Everything else in the project (the math models, the RL agent, the persistence layer) sits on top of this core. The deliverables are eight Go files in `engine/` (`order.go`, `pricelevel.go`, `skiplist.go`, `trade.go`, `orderbook.go`, `matching.go`, `pool.go`, `actor.go`), a `gateway/server.go` HTTP layer, a `cmd/server/main.go` entrypoint, and a Vite/React/MUI frontend. It is validated by 35 race-clean tests including the verbatim Phase 1 completion scenario.

The mental model is a stack of four concentric layers. At the center is a **price ladder**: a sorted container of price levels (Skiplist). Each **price level** is a FIFO queue of orders at one price (a doubly-linked list). The **OrderBook** holds two ladders (bids and asks) plus a global `OrderID → *Order` index for O(1) cancel. The **matching engine** (`Match`) is a pure function that walks the opposite ladder best-first, drains each level FIFO, emits trades at the *maker's* price, and rests any remainder according to the order type. Wrapping all of this is the **BookActor** — one goroutine that exclusively owns one OrderBook, fed by a buffered channel of command closures. Because only that one goroutine ever touches book state, the entire hot path is lock-free by construction.

Three hard rules shape every decision below and recur throughout this document: (1) prices are **`uint64` fixed-point** (cents), never `float64` — $150.25 is stored as `15025` — so arithmetic is deterministic and comparisons are exact; (2) **no `sync.Mutex` in the matching hot path** — concurrency is handled by the Actor model, not locks; (3) `*Order` and `*Trade` are recycled through **`sync.Pool`** to relieve the garbage collector. Price-time priority (FIFO within a price) and price improvement accruing to the taker (the resting *maker's* price is the execution price) are the two invariants the matching logic guarantees.

## Order struct

### Purpose
The `Order` is the atomic instruction the engine processes: buy or sell some quantity of a symbol at a price, under an execution policy (`Type`). It must encode price and size in a form that is exact and cheap to compare, and carry enough state (`Filled`) to support partial fills without allocating new objects mid-match.

### How it works
Prices and sizes are `uint64` fixed-point; side and type are `uint8` enums built with `iota`. From `engine/order.go`:

```go
type Side uint8
const ( Buy Side = iota; Sell )

type OrderType uint8
const ( Limit OrderType = iota; Market; IOC; FOK; GTC; Iceberg; PostOnly )

type Order struct {
    OrderID   uint64
    Symbol    string
    Side      Side
    Type      OrderType
    Price     uint64 // fixed-point: $150.25 → 15025
    Quantity  uint64 // total order quantity
    Filled    uint64 // matched so far; Remaining() = Quantity - Filled
    Timestamp int64  // ns since epoch, set by the actor on receipt
    VisibleQty uint64 // Iceberg-only
    ReserveQty uint64 // Iceberg-only
}

func (o *Order) Remaining() uint64 { return o.Quantity - o.Filled }
func (o *Order) IsFilled() bool     { return o.Filled >= o.Quantity }
```

Step by step: the caller supplies `Symbol`, `Side`, `Type`, `Price`, `Quantity`. The actor assigns `OrderID` and `Timestamp` on receipt (so time-priority reflects arrival order at the book, not client clock). `Filled` starts at 0 and is incremented in place by the matcher; `Remaining()` drives every loop, and `IsFilled()` flips the order to "done."

### Complexity & data structures
The struct is a flat value type — a fixed-size run of scalar fields (three `uint64` sizes + price, one `int64`, two small enums, a string header, two iceberg `uint64`s). All accessors (`Remaining`, `IsFilled`) are O(1) arithmetic, no branches beyond a comparison. Because it is fixed-size and pointer-free in its hot fields, it is trivially poolable (see `sync.Pool`). Memory is one heap object per live order; `Symbol` is a string header (16 bytes) but the actual bytes are shared/interned in practice.

### Design decisions & tradeoffs
The load-bearing choice is `uint64` over `float64` (architectural Decision 4). `float64` was rejected because IEEE-754 arithmetic is non-associative and platform-dependent: `150.00 + 0.25` and `150.25` may not compare equal after FPU rounding, which is catastrophic in a matcher where "same price" must be exact. `decimal.Decimal` was rejected because every operation heap-allocates (backed by `big.Int`), destroying the zero-allocation hot path. `int64` was rejected for prices specifically because prices are non-negative and `uint64` lets the compiler enforce that invariant (deltas/spreads that *can* go negative use `int64` separately). Scale factor is 100 (penny precision); it is a constant, so switching to crypto's 1e8 is a one-line change. Enums use `iota` `uint8` rather than strings for cache-friendly, branch-cheap dispatch.

### Interview Q&A
**Q: Why `uint64` and not a decimal library?**
A: Determinism and allocation. A matcher must guarantee `priceA == priceB` is exact and reproducible across machines; float can't. Decimal libs are exact but allocate per op, causing GC pressure at 100k orders/sec. Fixed-point `uint64` gives exact integer comparison, no allocation, and integer compares are faster than FPU ops.

**Q: Where does the timestamp come from, and why does it matter?**
A: The actor sets `o.Timestamp = time.Now().UnixNano()` when it dequeues the order — not the client. Time-priority (the "time" in price-time) must reflect the order's arrival at the book. Trusting a client clock would let a laggy or malicious client jump the queue.

**Q: Why keep `Filled` on the order instead of shrinking `Quantity`?**
A: Auditability and partial-fill semantics. `Quantity` is the immutable original size; `Filled` is monotonic progress. `Remaining()` is derived. This lets you report "filled 60 of 100" cleanly and never lose the original intent — important for journaling and reconciliation.

## PriceLevel (Doubly-Linked List)

### Purpose
All orders resting at the *same* price form a FIFO queue: the one posted first must fill first (time priority). The `PriceLevel` implements that queue as a doubly-linked list, and pairs it with a hashmap so any order can be cancelled in O(1) by ID regardless of its position in the queue.

### How it works
From `engine/pricelevel.go`, a `PriceLevel` owns a hand-rolled DLL (`listNode` with `prev`/`next`), a `map[uint64]*listNode` index, and a running `TotalVolume`:

```go
type PriceLevel struct {
    Price       uint64
    head, tail  *listNode
    index       map[uint64]*listNode
    TotalVolume uint64
}

func (p *PriceLevel) Enqueue(o *Order) {
    node := &listNode{order: o}
    p.index[o.OrderID] = node
    p.TotalVolume += o.Remaining()
    // ... append at tail (FIFO) ...
}

func (p *PriceLevel) Cancel(orderId uint64) bool {
    node, ok := p.index[orderId]
    if !ok { return false }
    // ... splice out via prev/next, handling head/tail/single cases ...
    delete(p.index, orderId)
    p.TotalVolume -= node.order.Remaining()
    return true
}

func (p *PriceLevel) Front() *Order { /* head.order or nil */ }
func (p *PriceLevel) Len() int      { return len(p.index) }
```

Step by step: `Enqueue` always appends at the `tail` (newest at back), so `Front()` returns the oldest order — exact FIFO. `Cancel` looks up the node in O(1), then splices it out by rewiring `prev.next`/`next.prev`, with special cases for head-only, tail-only, and single-node lists. `TotalVolume` is maintained incrementally on both operations so depth snapshots never re-scan the list.

### Complexity & data structures
- `Enqueue`: O(1) — tail append + one map insert.
- `Cancel(id)`: O(1) — map lookup + constant-time pointer splice.
- `Front()`: O(1) — read `head`.
- `Len()`: O(1) — `len(index)`.
- `TotalVolume`: O(1) read (maintained incrementally).

Memory layout: each order costs one `listNode` (two 8-byte pointers + one `*Order`) plus one map bucket entry. Two pointer chases per traversal step versus one for a singly-linked list — the price paid for O(1) middle-of-queue cancel.

### Design decisions & tradeoffs
DLL + hashmap was chosen (architectural Decision 2) because O(1) cancel-by-ID is non-negotiable for any venue supporting order amendment/cancel-replace (the dominant message type in HFT). A **singly-linked list** gives O(1) enqueue but O(N) cancel (no back-pointer to splice). A **ring buffer** has the best cache behavior but fixed capacity — a burst overflows it, and dynamic doubling copies (breaks zero-alloc). A **slice with tombstones** gives O(1) ops but leaks memory under cancel-heavy quote-stuffing: dead slots are never reclaimed, the backing array grows unboundedly. A **priority queue** is pure overkill — every order at a level shares the same price, so there's nothing to sort. The honest weakness accepted here: two pointer chases per hop and a per-node heap allocation (the latter is meant to be absorbed by pooling `listNode` in a later pass). Note this file uses `container/list`-free, from-scratch nodes per the project's learning goal.

### Interview Q&A
**Q: Why a doubly-linked list and not a slice or ring buffer?**
A: O(1) cancel from the middle of the queue. A cancelled order can be anywhere in the FIFO; the map gives its node in O(1) and the DLL's back-pointer lets us splice it out in O(1). A slice would need O(N) shift or tombstones (memory leak); a ring buffer can't cancel from the middle without a scan and has fixed capacity.

**Q: How do you keep depth queries fast?**
A: `TotalVolume` is maintained incrementally — `+= Remaining()` on enqueue, `-= Remaining()` on cancel/fill. A depth snapshot reads it in O(1) instead of walking the queue.

**Q: What's the subtle bug risk in `Cancel`?**
A: The four topology cases — single node, head, tail, middle — must each rewire pointers correctly; getting head/tail special cases wrong corrupts the list. And `TotalVolume -= node.order.Remaining()` must use `Remaining()` at the moment of removal, which interacts with the matcher (see Gotchas: double-decrement avoidance).

## Skiplist (PriceLadder)

### Purpose
The book needs a container of *price levels* that stays sorted, gives the best price in O(1), lets a market order sweep from best to worst in cache-friendly order, and supports point lookup / insert / delete of a level in O(log N). The Skiplist is that container, hidden behind a `PriceLadder` interface so a price-indexed array (`TickArray`, Phase 4) can replace it with zero changes to matching.

### How it works
From `engine/skiplist.go`. `maxLevel=16`, `probability=0.5`. A node carries its price, its `*PriceLevel`, and a `forward []*skiplistNode` express-lane array. Sort direction depends on side:

```go
type PriceLadder interface {
    Insert(price uint64, pl *PriceLevel)
    Delete(price uint64)
    Get(price uint64) (*PriceLevel, bool)
    Best() (uint64, *PriceLevel, bool)
    TopN(n int) []*PriceLevel // best first
}

// before: ask side ascending (lowest best), bid side descending (highest best)
func (sl *Skiplist) before(a, target uint64) bool {
    if sl.side == Sell { return a < target }
    return a > target
}

func (sl *Skiplist) Best() (uint64, *PriceLevel, bool) {
    n := sl.head.forward[0]
    if n == nil { return 0, nil, false }
    return n.price, n.pl, true
}
```

Step by step. **Insert/Delete/Get** all call `findPredecessors(price)`: a top-down walk from `sl.height-1` to level 0, advancing right while `before(next.price, price)` holds, recording in `update[i]` the node whose `forward[i]` must be rewired. Higher levels skip large spans (O(log N)); level 0 does the fine walk. `randomLevel()` flips a coin (p=0.5) up to `maxLevel` to pick a new node's height. **`Best()`** is just `head.forward[0]` — because the list is kept sorted in *match order*, the first node at the base level is always the best price, O(1). **`TopN`/sweep** walks `forward[0]` linearly. Duplicate-price inserts are no-ops (the level already exists); `Delete` also shrinks `sl.height` when top lanes empty.

### Complexity & data structures
- `Insert`, `Delete`, `Get`: O(log N) expected (the top-down predecessor walk).
- `Best()`: **O(1)** — direct read of `forward[0]`.
- `TopN(n)` / market-order sweep: O(k) for k levels touched, walking the base level.
- `findPredecessors`: uses a stack-allocated `var update [maxLevel]*skiplistNode` (fixed array, no `make`, no heap).

Memory: each node has a `forward` slice sized to its random height; expected 2 pointers/node amortized, up to 16. `maxLevel=16` gives headroom over `log2(few thousand levels) ≈ 13`. **Two distinct meanings of "level" live here** (see Gotchas): skiplist *height* (express lanes) vs *PriceLevel* (the order queue a node points to).

### Design decisions & tradeoffs
Skiplist was chosen over a red-black tree, sorted slice, and a plain map (architectural Decision 1 + clarifications). A **map** gives O(1) point ops but *cannot* answer "best price" or "next best" without an O(N) scan / O(N log N) sort per match — fatal for sweeps. A **red-black tree** matches the Big-O but rebalancing touches O(log N) nodes and has no practical lock-free implementation, closing off future concurrency, plus rotation/color invariants are a bug surface. A **sorted slice** is actually what CME/NYSE/LMAX use and is cache-optimal, but it requires a bounded, known price range (index = price); our engine is generic over arbitrary `uint64` prices, and insert into a slice is O(N) shift — a hot-path killer under bursty flow. The skiplist wins on: O(1) best, cache-friendly base-level sweep (as predictable as an array of pointers), ~150 lines with no rotations, and a clean upgrade path to lock-free variants (Harris/Fraser) if the Actor model is ever dropped. Honest weaknesses: higher constant factor than a slice for small N, ~128 bytes of pointer overhead per tall node, and non-deterministic structure from `randomLevel` (mitigated: tests assert on ordering/behavior, not node heights, so a fixed seed isn't needed — decision #11).

### Interview Q&A
**Q: Skiplist vs red-black tree — defend it.**
A: Same asymptotics, but the skiplist gives O(1) best (read `forward[0]`), a cache-predictable linear sweep on the base level, no rotation/color bug surface, and a real lock-free upgrade path. RB-trees rebalance across O(log N) nodes and have no practical lock-free form — a dead end if we ever want concurrent readers.

**Q: Why not just a `map[uint64]*PriceLevel`?**
A: A map has no ordering. Matching must sweep price levels best-first; with a map that's an O(N) scan or O(N log N) sort *per match*. The skiplist's base level is a sorted linked list, so best-first sweep is O(1) per hop. We *do* use maps — but for O(1) point lookup (cancel by ID), not ordered iteration.

**Q: Why `maxLevel = 16` and `p = 0.5`?**
A: Each level halves visible nodes, so level k holds ~N/2^k. A liquid book has a few thousand active price levels; `log2(10000) ≈ 13.3`, so 16 gives comfortable headroom. 32 would burn cache on pointer arrays never used past ~14.

**Q: How does `Best()` stay O(1)?**
A: The list is maintained sorted in *match order* per side (asks ascending, bids descending via `before`). So `head.forward[0]` is by construction the best price — no traversal.

## OrderBook

### Purpose
The `OrderBook` is the container that ties the two sides together: a bid ladder, an ask ladder, and a global `OrderID → *Order` index for O(1) cancel across the whole book. It exposes the read-only market views (`BestBid`, `BestAsk`, `Spread`, `Depth`) and the private mutation helpers (`addToBook`, `removeFromBook`) that matching relies on.

### How it works
From `engine/orderbook.go`. The two sides are typed as the `PriceLadder` *interface*, not `*Skiplist`:

```go
type OrderBook struct {
    Symbol     string
    BidSide    PriceLadder
    AskSide    PriceLadder
    OrderIndex map[uint64]*Order
}

func (ob *OrderBook) addToBook(o *Order) {
    l := ob.ladder(o.Side)
    level, ok := l.Get(o.Price)
    if !ok { level = newPriceLevel(o.Price); l.Insert(o.Price, level) }
    level.Enqueue(o)
    ob.OrderIndex[o.OrderID] = o
}

func (ob *OrderBook) Spread() (uint64, bool) {
    bid, okb := ob.BestBid(); ask, oka := ob.BestAsk()
    if !okb || !oka { return 0, false }
    if ask < bid { return 0, true }   // crossed book → 0, not negative
    return ask - bid, true
}
```

Step by step: `ladder(side)` returns the *resting* side for an order (a buy rests on `BidSide`). `addToBook` finds-or-creates the price level, enqueues, and registers the order in the global index. `removeFromBook(id)` looks the order up in `OrderIndex` to learn its side and price, cancels it in the level, drops the level if it empties (`Len()==0 → Delete`), and deletes the index entry. `Depth(n)` reads `TopN(n)` from each side and flattens to `Level{Price, Volume}` using the cached `TotalVolume`.

### Complexity & data structures
- `BestBid`/`BestAsk`: O(1) (delegates to `Best()`).
- `Spread`: O(1).
- `Depth(n)`: O(n) per side.
- `addToBook`: O(log N) (ladder Get/Insert) + O(1) enqueue.
- `removeFromBook`: O(1) index lookup + O(1) level cancel + O(log N) only if the level empties.

Two maps and two ladders per book. The `OrderIndex` is the single source of truth for "does this ID exist and where," enabling cancel without knowing the side/price up front. `Spread` on a crossed book returns `(0, true)` because `uint64` can't be negative (decision #12) — callers detect crossing via `BestBid ≥ BestAsk`.

### Design decisions & tradeoffs
The key decision is typing `BidSide`/`AskSide` as `PriceLadder` rather than `*Skiplist`. This is the seam that lets Phase 4's `TickArray` (price-indexed array, O(1) point ops, cache-optimal sweeps for a known instrument) drop in with **zero changes to matching logic** — the matcher only ever calls `Best`, `TopN`, `Get`, `Insert`, `Delete`. The cost is one interface dispatch per call (negligible; often devirtualized). The global `OrderIndex` duplicates the per-level `index` maps, but serves a different job: per-level maps answer "cancel within this price," the global map answers "find any order by ID anywhere." Naming: the interface is `PriceLadder` not `PriceLevelIndex` (clarifications) — "index" wrongly implies a lookup table; "ladder" matches trader vocabulary (rungs in order, climb to best).

### Interview Q&A
**Q: Why is the ladder an interface?**
A: To swap the backing structure without touching matching. Phase 4's `TickArray` gives O(1) point ops and contiguous-memory sweeps for instruments with a known tick/range. Because matching only speaks the `PriceLadder` methods (`Best`/`TopN`/`Get`/`Insert`/`Delete`), the swap is a constructor change, not a rewrite.

**Q: Why keep a global `OrderIndex` when each level already has an index map?**
A: Different keys, different jobs. Cancel-by-ID arrives with only the ID — you don't know its side or price. `OrderIndex[id]` gives you the `*Order` (hence side + price) in O(1), then you go to the right level. Per-level maps can't answer "which level is this ID on."

**Q: What does `Spread` return on a crossed book, and why?**
A: `(0, true)`. Prices are `uint64` and can't be negative, so a crossed book (bid ≥ ask, which shouldn't persist post-match) is clamped to 0 rather than underflowing. Callers that care detect crossing via `BestBid ≥ BestAsk`.

## Matching

### Purpose
`Match` is the heart of the engine: a pure function that takes an incoming order, runs it against the opposite side of the book under strict **price-time priority**, emits the resulting trades at the **maker's price** (price improvement goes to the taker), and disposes of any unfilled remainder according to the order's `Type`. It also enforces the pre-checks for `PostOnly` (reject on cross) and `FOK` (kill unless fully fillable).

### How it works
From `engine/matching.go`. `crosses` decides willingness to trade; `canFullyFill` is a dry-run for FOK; `Match` is the loop:

```go
func (ob *OrderBook) crosses(o *Order, restingPrice uint64) bool {
    if o.Type == Market { return true }
    if o.Side == Buy    { return o.Price >= restingPrice }
    return o.Price <= restingPrice
}

func (ob *OrderBook) Match(o *Order) []*Trade {
    opp := ob.opposite(o.Side)
    if o.Type == PostOnly {                        // never take liquidity
        if price, _, ok := opp.Best(); ok && ob.crosses(o, price) { return nil }
    }
    if o.Type == FOK && !ob.canFullyFill(o, opp) { return nil }  // all-or-nothing

    var trades []*Trade
    for o.Remaining() > 0 {
        price, level, ok := opp.Best()
        if !ok || !ob.crosses(o, price) { break }   // best price no longer crosses
        for o.Remaining() > 0 {                      // drain this level FIFO
            resting := level.Front()
            if resting == nil { break }
            qty := min(o.Remaining(), resting.Remaining())
            o.Filled += qty; resting.Filled += qty; level.TotalVolume -= qty
            t := GetTrade()                          // from sync.Pool
            t.Price = resting.Price                  // MAKER price — taker improvement
            t.Quantity = qty; t.MakerID = resting.OrderID; t.TakerID = o.OrderID
            t.TakerSide = o.Side; t.Timestamp = o.Timestamp; t.Symbol = ob.Symbol
            trades = append(trades, t)
            if resting.IsFilled() {                  // Remaining()==0 → Cancel volume adj is a no-op
                level.Cancel(resting.OrderID); delete(ob.OrderIndex, resting.OrderID)
            }
        }
        if level.Len() == 0 { opp.Delete(price) }
    }
    if o.Remaining() > 0 {
        switch o.Type {
        case Limit, GTC, PostOnly, Iceberg: ob.addToBook(o)  // rest remainder
        // Market, IOC, FOK: remainder dropped
        }
    }
    return trades
}
```

Step by step: (1) PostOnly that would cross is rejected outright (returns `nil`, nothing rests). (2) FOK does a read-only `canFullyFill` walk across crossing levels summing `TotalVolume`; if it can't cover `Remaining()`, kill before touching any state. (3) The outer loop pulls `Best()` from the opposite side and stops the moment the best price no longer crosses. (4) The inner loop drains that level from `Front()` (oldest first = time priority), filling `min(taker remaining, maker remaining)`, incrementing both `Filled`, decrementing the level's `TotalVolume`, and emitting one `Trade` **at the resting order's price**. Fully-filled makers are removed from the level and the global index. (5) Emptied levels are `Delete`d from the ladder. (6) Whatever remains of the taker rests (Limit/GTC/PostOnly/Iceberg) or is dropped (Market/IOC/FOK).

**Order types, precisely:**
- **Limit / GTC**: cross what you can, rest the remainder.
- **Market**: `crosses` always true; sweeps until filled or book empty; remainder dropped (never rests — `Price` is meaningless).
- **IOC**: like a marketable limit but the remainder is *dropped*, never rested.
- **FOK**: all-or-nothing; `canFullyFill` gates it before any mutation, so it never partially fills.
- **PostOnly**: must be a pure maker — rejected if it would cross; otherwise rests.
- **Iceberg**: currently treated as a plain **Limit** (rests the whole remainder; no visible/reserve replenish yet — decision #4).

### Complexity & data structures
- Per fill: O(1) — `Front`, arithmetic, one pooled `Trade`, optional O(1) `Cancel`.
- A sweep touching k orders across m levels: O(k) fills + O(m) `Best`/`Delete` (each `Delete` O(log N)) → O(k + m·log N).
- `canFullyFill` (FOK only): O(m) over crossing levels, reading cached `TotalVolume`, *no mutation* — it must be side-effect-free because it runs before the real match.
- `PostOnly` cross check: O(1) (`Best` + `crosses`).

No allocation in the fill loop except appending to the returned `trades` slice; `Trade` objects come from `sync.Pool`.

### Design decisions & tradeoffs
Two invariants are deliberate. **Price improvement goes to the taker**: `t.Price = resting.Price`, always the maker's resting price, mirroring real exchanges — a buy @102 hitting a resting sell @98 executes at 98 (the taker is *improved*; the maker gets exactly what it posted). **Strict price-time priority**: outer loop = price (best `Best()` first), inner loop = time (`Front()` = oldest). FOK's design choice is a *pre-check* rather than "match then roll back," because rolling back mutated linked-list/volume state is error-prone; a read-only dry run over cached `TotalVolume` is simpler and cheaper. The remainder-disposition `switch` centralizes all type policy in one place. A subtle correctness point (see Gotchas): when a maker is fully filled, its `Remaining()` is already 0, so the subsequent `level.Cancel` — which does `TotalVolume -= node.order.Remaining()` — subtracts 0, avoiding double-decrement of volume that was already reduced inline.

### Interview Q&A
**Q: At what price does a trade execute when a $102 buy hits a resting $98 sell?**
A: $98 — the maker's resting price. `t.Price = resting.Price`. Price improvement always accrues to the taker (the aggressor), never the resting maker, which posted at 98 and gets 98. This is standard exchange behavior.

**Q: How is price-time priority enforced in the code?**
A: Two nested loops. The outer loop always takes `opp.Best()` — the best price first (price priority). The inner loop drains that level via `Front()`, which is the oldest resting order (time priority, FIFO). Newer orders at the same price wait behind older ones.

**Q: Why does FOK check `canFullyFill` first instead of matching and undoing?**
A: Undoing a partial match means restoring spliced-out linked-list nodes, `TotalVolume`, and index entries — fragile and bug-prone. `canFullyFill` is a read-only walk summing cached `TotalVolume` across crossing levels; if it can't cover the full size, we return `nil` having mutated nothing. Correctness with zero rollback.

**Q: How do Market, IOC, and FOK differ in remainder handling?**
A: All three sweep crossing liquidity. Market and IOC fill what they can and **drop** the remainder (never rest). FOK is gated up front — it either fully fills or does nothing at all, so it never leaves a remainder. Only Limit/GTC/PostOnly/Iceberg *rest* their remainder.

## sync.Pool

### Purpose
Every match potentially creates many `*Trade` objects and every submission a `*Order`; naive `new(T)` at 100k orders/sec means 100k GC-tracked allocations/sec, triggering frequent stop-the-world pauses that show up as P99 latency spikes. `sync.Pool` recycles these objects through a per-processor free list to make the hot path effectively allocation-free.

### How it works
From `engine/pool.go`:

```go
var orderPool = sync.Pool{New: func() any { return new(Order) }}
var tradePool = sync.Pool{New: func() any { return new(Trade) }}

func GetOrder() *Order { return orderPool.Get().(*Order) }
func PutOrder(o *Order) { *o = Order{}; orderPool.Put(o) } // zero, then return

func GetTrade() *Trade { return tradePool.Get().(*Trade) }
func PutTrade(t *Trade) { *t = Trade{}; tradePool.Put(t) }
```

Step by step: `Get` pulls from the calling processor's (`P`) local cache with no lock (~10–20ns), falling back to the shared pool or `New` only when empty. `Put` **zeroes the struct in place** (`*o = Order{}`) before returning it, so no field from the previous use leaks into the next — this is the one mandatory discipline. The matcher uses `GetTrade()` for every fill.

### Complexity & data structures
`Get`/`Put` are O(1), lock-free on the fast path (per-`P` local pool). Zeroing is O(1) for a fixed-size struct. Verified via `go test -benchmem` (`ReportAllocs`) and `pprof` — allocations/op drop toward zero.

### Design decisions & tradeoffs
`sync.Pool` was chosen (architectural Decision 6) as 95% of the benefit of a custom slab allocator at 5% of the complexity: it's stdlib, GC-aware, per-`P` cached, and keeps compiler-enforced memory safety. A **pre-allocated array** gives zero-alloc but needs a known bound and panics on overflow; a **custom slab/arena** is zero-GC but 100+ lines of `unsafe` with no memory safety. The **honest wrinkle here (decision #3)**: `GetTrade`/`GetOrder` satisfy the "use `sync.Pool`" rule, but objects that *escape* — trades handed to the caller and kept in the 1000-entry history ring, and resting orders that live in the book until filled/cancelled — are **not** `Put` back, because doing so would alias live memory (a use-after-free-style bug). So the pool is currently under-utilized; the real fix is a flat index-based arena in Phase 4, and filled/cancelled orders could be `Put` back later. Note also: Go's GC can't be fully disabled (unlike LMAX's JVM), so the pool *reduces* GC pressure rather than eliminating it.

### Interview Q&A
**Q: Why `sync.Pool` and not just `new`?**
A: At high order rates, per-order allocation floods the GC and each cycle risks a stop-the-world mark pause — latency spikes in P99. `sync.Pool` recycles objects from a per-processor free list (~10ns Get, no lock on the fast path), keeping the hot path near zero-allocation while staying memory-safe (unlike a hand-rolled arena).

**Q: What's the mandatory rule when returning to the pool?**
A: Zero the object first — `*o = Order{}`. Otherwise stale fields (a previous order's price/quantity) leak into the next use. And never touch the object after `Put`; it may be handed to another goroutine.

**Q: Is the pool fully utilized here? Be honest.**
A: No. Trades escape into the caller's result and the history ring; resting orders live in the book. `Put`-ing those back would alias live memory, so they aren't returned — the pool mostly helps transient objects. The proper fix is a flat arena (Phase 4); filled/cancelled orders are candidates to recycle later.

## BookActor

### Purpose
The `BookActor` is the concurrency boundary: exactly one goroutine owns exactly one `OrderBook`, and every external caller reaches the book only by sending a **command closure** on a buffered channel. Because a single goroutine is the sole mutator (and reader) of book state, the entire matching hot path needs **no locks**, and even reads (`Snapshot`, `RecentTrades`) are race-free.

### How it works
From `engine/actor.go`. A `command` is a `func()` executed on the owning goroutine; `Submit`/`Cancel`/`Snapshot`/`RecentTrades` marshal a closure and block on a reply channel:

```go
type command struct{ fn func() }

type BookActor struct {
    book      *OrderBook
    cmdCh     chan command  // buffered, size 10000
    nextID    uint64
    lastTrade uint64; hasLast bool
    history   []*Trade      // ring, cap 1000
}

func (a *BookActor) run() { for cmd := range a.cmdCh { cmd.fn() } }

func (a *BookActor) Submit(o *Order) Result {
    reply := make(chan Result, 1)
    a.cmdCh <- command{fn: func() { reply <- a.place(o) }}
    return <-reply
}

func (a *BookActor) Snapshot(n int) BookSnapshot {
    reply := make(chan BookSnapshot, 1)
    a.cmdCh <- command{fn: func() { reply <- a.snapshot(n) }}
    return <-reply
}
```

Step by step: `Start()` launches `run()`, a `for range cmdCh` loop that executes each closure serially. `Submit` builds a closure that calls `place` (which assigns `OrderID` via the local `nextID++`, stamps `Timestamp`, runs `Match`, records trades into the history ring, updates `lastTrade`, and classifies the `Status`) and pushes the result onto a buffered reply channel; the caller blocks on `<-reply`. Because the closure runs *on the actor goroutine*, it touches book state safely. `Snapshot`/`RecentTrades` do the same — they read the book on the actor goroutine and copy out a value, so no caller ever races the book. `Stop()` closes `cmdCh`; `run` drains and exits.

Status classification in `place`: `IsFilled → StatusFilled`; resting with trades → `StatusPartial`; resting, no trades → `StatusResting`; PostOnly/FOK that did nothing → `StatusRejected`; else (Market/IOC dropped remainder) → `StatusCancelled`.

### Complexity & data structures
- `Submit`/`Cancel`/`Snapshot`/`RecentTrades`: one channel round-trip + the underlying op. Channel send to a non-full buffered channel is ~50ns and doesn't context-switch.
- `place`: O(match) as above; `nextID++` is a plain increment (no atomic needed — single mutator).
- `history`: append with a slice re-slice when it exceeds `tradeHistoryCap = 1000` (keeps the newest 1000).
- Backpressure: the size-10000 buffer absorbs bursts; when full, submitters block — correct overload behavior.

### Design decisions & tradeoffs
The Actor model was chosen over locking (architectural Decision 3). A **global `RWMutex`** serializes all writers and blocks readers on every placement; under 50k orders/sec, contention burns 15–30% CPU in scheduler overhead. **Fine-grained per-level locks** risk deadlock (matching needs two levels at once) and still pay context-switch costs. **Lock-free CAS** hits the ABA problem and is ~600 lines of atomic reasoning — one subtle bug corrupts trades, unacceptable for financial code. The **LMAX Disruptor** is the same single-writer concept but needs cache-line padding and core pinning Go can't cleanly express. The actor's buffered channel *is* the Disruptor with training wheels: single reader, single logical writer per command, no locks, built-in backpressure. Specific sub-decisions: reads run *on* the actor goroutine (decision #5) — costs a channel round-trip but is the only race-free option; `nextID` is a local counter, not `atomic.Uint64` (decision #6), since only one goroutine mutates it; `command` is a `func()` closure rather than a typed union (decision #7) for uniform, extensible handling at the cost of a tiny per-command allocation. Honest ceiling: one goroutine per symbol means no multi-core scaling for a single hot symbol, and a slow command (`Depth(1000)`) head-of-line-blocks the queue — real venues shard; we don't, which is fine at this scale (ceiling ~1–2M orders/sec per symbol).

### Interview Q&A
**Q: How is the matcher lock-free if many goroutines submit orders concurrently?**
A: They don't touch the book. Every caller sends a closure on a buffered channel; the single actor goroutine executes them serially. Only that one goroutine ever reads or writes book state, so there's no shared mutable state and no lock is needed. `go test -race` is clean.

**Q: Reads too? How is `Snapshot` race-free?**
A: `Snapshot` doesn't read the book from the caller's goroutine — it marshals a closure onto the same command channel, so the read executes on the actor goroutine, in line with order flow, and copies out a value. Reading directly from the caller would race writes and fail `-race`. The cost is one channel round-trip; correctness beats a few hundred nanoseconds.

**Q: Why a local `nextID++` and not `atomic`?**
A: Only the actor goroutine ever increments it, so there's no data race and an atomic would be pure overhead. IDs are per-symbol and monotonic. If a global unique ID space were needed, switch to `atomic.Uint64`.

**Q: What happens under overload?**
A: The size-10000 channel buffer absorbs bursts; when it fills, `Submit` blocks on the send. That's correct backpressure — the system is saturated, callers should wait rather than pile unbounded work.

## REST gateway

### Purpose
The gateway (`gateway/server.go` + `cmd/server/main.go`) exposes the engine over plain HTTP/JSON so the React UI (or `curl`) can place orders, cancel, and read book/trades. It also enforces the fixed-point boundary: dollars-as-floats on the wire, `uint64` cents inside the engine — float never enters the matcher.

### How it works
`NewServer()` creates one started `BookActor` per hardcoded symbol (`AAPL, MSFT, GOOG, TSLA, AMZN`). Routes use Go 1.22 `ServeMux` patterns behind permissive CORS:

```go
mux.HandleFunc("GET /api/symbols", s.handleSymbols)
mux.HandleFunc("GET /api/book/{symbol}", s.handleBook)
mux.HandleFunc("POST /api/orders", s.handlePostOrder)
mux.HandleFunc("DELETE /api/orders/{id}", s.handleCancelOrder)
mux.HandleFunc("GET /api/trades/{symbol}", s.handleTrades)

func dollarsToCents(d float64) uint64 { return uint64(math.Round(d * 100.0)) }
func centsToDollars(c uint64) float64 { return float64(c) / 100.0 }
```

Step by step: `handlePostOrder` decodes JSON, resolves the symbol's actor, parses `side`/`type` strings to engine enums, converts price dollars → cents with `math.Round`, calls `actor.Submit`, and returns `{orderId, status, filled, trades}`. `handleBook` calls `actor.Snapshot(depth)` and maps cents → dollars for display, including `lastTrade` and `spread`. `handleCancelOrder` parses the `{id}` path value plus a `?symbol=` query and calls `actor.Cancel`. `handleTrades` returns the recent-trades ring as `{price, quantity, takerSide, timestamp}`. `main.go` listens on `:8090` (env `PORT` overrides; 8080 is taken by the dual-graph MCP locally).

### Complexity & data structures
Each handler is O(1) plus the underlying actor op (one channel round-trip). One `BookActor` per symbol in a `map[string]*engine.BookActor`. No shared engine state between symbols (hard rule). CORS is permissive (`*`) for local dev; OPTIONS is short-circuited.

### Design decisions & tradeoffs
REST/JSON was chosen over gRPC or WebSocket for Phase 1 (decision #1): gRPC is the planned Phase 3 bridge for the RL agent but needs codegen and a client — overkill just to click buttons; the REST layer is *additive*, not a replacement. The price boundary (decision #2) puts float conversion **once** at the gateway (`math.Round(dollars*100)`) so the engine stays pure `uint64` and rounding risk is confined to display. Symbols are hardcoded (decision #10) — no dynamic registry yet. Status strings give the UI a distinct signal per outcome: Market/IOC dropped remainder → `cancelled`, PostOnly-cross/FOK-kill → `rejected` (decision #8). Trade history is an in-memory ring (cap 1000, decision #9) — restart loses it; mmap persistence is Phase 4.

### Interview Q&A
**Q: Floats are on the wire — doesn't that violate the no-float rule?**
A: The rule governs the *engine price path*. The gateway converts dollars→cents exactly once (`math.Round(d*100)`) at the edge; the `uint64` cents cross into the engine and float never reaches the matcher. Rounding risk is quarantined at the display boundary. (Phase 3's gRPC path carries cents end-to-end for the RL agent.)

**Q: How is one symbol isolated from another?**
A: Each symbol gets its own `BookActor` (own goroutine, own OrderBook) in a map. No state is shared across symbols — a hard rule — so there's no cross-symbol contention or coupling.

## React UI

### Purpose
A minimal operator UI (Vite + React + MUI) to exercise the engine visually: pick a symbol, watch the order book depth and recent trades update, and submit/cancel orders. It is not the focus of Phase 1 — it just proves the gateway end-to-end.

### How it works
`src/api.ts` is a thin typed `fetch` wrapper (`getSymbols`, `getBook`, `getTrades`, `placeOrder`, `cancelOrder`) over the five REST endpoints, with TypeScript interfaces mirroring the JSON (`Book`, `Trade`, `PlaceOrderResponse`, statuses `resting|filled|partial|cancelled|rejected`). `src/App.tsx` loads symbols once, then **polls** the active symbol's book and trades every `POLL_MS = 1000` via `setInterval`, rendering three panels: `OrderEntry`, `OrderBook` (depth ladder), and `Trades`. Poll errors are swallowed as transient.

### Complexity & data structures
1-second polling (not streaming) — simple, adequate for a dev UI; a WebSocket/SSE push would be the streaming upgrade. State is plain React hooks; no client-side engine logic.

### Design decisions & tradeoffs
Polling over WebSocket was the deliberate simplicity choice paired with the REST gateway (decision #1): fewer moving parts, trivial `fetch`, good enough at human interaction rates. The UI works in decimal dollars because the gateway already serves dollars, best-first — the engine's `uint64` rule is untouched server-side.

### Interview Q&A
**Q: Why poll instead of stream?**
A: Simplicity for a dev UI at human timescales — 1s polling with plain `fetch` needs no connection lifecycle management. Streaming (WebSocket/SSE, or Phase 3's gRPC `StreamMarket`) is the upgrade when push latency matters; it wasn't worth the moving parts in Phase 1.

## The Phase 1 completion test (Alice / Bob / Carol / Dave)

This is the verbatim acceptance test (`TestPhase1Completion` in `matching_test.go`) that gates Phase 1. Setup, then trace:

1. **Alice**: `Sell 100 @ $101` → no cross (empty book), rests. Ask level 101 = {Alice 100}.
2. **Bob**: `Sell 50 @ $102` → no cross, rests. Ask levels: 101={Alice 100}, 102={Bob 50}.
3. **Carol**: `Sell 100 @ $101` → no cross, rests **behind Alice** (FIFO). Ask level 101 = {Alice 100, Carol 100}, `TotalVolume=200`.
4. **Dave**: `Buy 200 Market`. `Match` runs:
   - Outer loop, `Best()` of asks = **101** (lower than 102). `crosses` (Market) = true.
   - Inner loop drains level 101 FIFO: `Front()` = **Alice**. `qty = min(200, 100) = 100`. Dave.Filled=100, Alice.Filled=100, level 101 volume 200→100. Emit `Trade{Price:101, Qty:100, Maker:Alice(1), Taker:Dave(4)}`. Alice is filled → removed from level + index.
   - Still `Dave.Remaining()=100`. `Front()` = **Carol**. `qty = min(100,100)=100`. Dave.Filled=200, Carol.Filled=100, level volume 100→0. Emit `Trade{Price:101, Qty:100, Maker:Carol(3), Taker:Dave(4)}`. Carol filled → removed.
   - Level 101 now `Len()==0` → `AskSide.Delete(101)`.
   - Outer loop again: `Dave.Remaining()==0` → exit.
   - Dave has no remainder; nothing to rest.

**Result asserted:** exactly **2 trades**, makers in order **Alice(1) then Carol(3)** (price-time priority — Carol was behind Alice at the same price), Dave `IsFilled()`. Final book: **one ask level, Bob 50 @ 102, untouched**; **bid side empty**. Both trades executed at **101** (the makers' price), confirming taker-improvement and FIFO. This is exactly what the test checks (`askVol(ob,102)==50`, `len(AskSide.TopN(10))==1`, `BidSide.Best()` not ok).

The suite also covers: no-match, full match, partial fill (40 remain), price improvement (sell @98 + buy @102 trades @98), multi-level sweep (100/101/102 in order), IOC (fills 40, drops rest, doesn't rest), FOK kill vs FOK fill, PostOnly reject-on-cross vs rest, actor status classification, concurrent `Submit` volume conservation under `-race`, and pool zeroing. Benchmarks (`BenchmarkMatch`, `BenchmarkSkiplistInsert`, `BenchmarkActorThroughput` with `RunParallel`) log to `benchmarks/phase1.txt`.

## Gotchas & things that bite in interviews

- **Two meanings of "level."** Skiplist *height* (the random express-lane count per node, `maxLevel=16`, `p=0.5`) is completely different from a *PriceLevel* (the DLL of orders at one price that a node's `pl` field points to). `forward[k]` walks the height dimension; `Front()` walks the order queue. Confusing them is the classic misread of this codebase.

- **Skiplist over red-black tree** isn't about Big-O (both O(log N)) — it's O(1) `Best()` via `forward[0]`, cache-predictable base-level sweeps, no rotation/color bug surface, and a real lock-free upgrade path. RB-tree rebalancing touches O(log N) nodes and has no practical lock-free form.

- **Reads are race-free because commands are closures.** `Snapshot`/`RecentTrades` don't read the book from the caller — they push a `func()` onto the same channel so the read runs *on the actor goroutine*. This is why the whole thing passes `-race` with zero mutexes. Reading the book directly from an HTTP handler would be the bug.

- **`TotalVolume` double-decrement is deliberately avoided.** In the fill loop, `level.TotalVolume -= qty` happens inline as each fill occurs. When a maker becomes fully filled, `resting.Remaining()` is now 0, so the follow-up `level.Cancel(id)` — whose body does `TotalVolume -= node.order.Remaining()` — subtracts 0. If the order weren't fully filled first, `Cancel` would (correctly) subtract the live remainder. The ordering (fill then cancel) is what keeps the volume accounting exact.

- **Price improvement always goes to the taker.** `t.Price = resting.Price` — the *maker's* price is the trade price. A crossing buy @102 vs resting sell @98 trades at 98. Interviewers love to check you don't accidentally use the taker's price or a midpoint.

- **FOK is a pre-check, not a rollback.** `canFullyFill` is a read-only walk over cached `TotalVolume`; it must never mutate, because it runs *before* the real match. This is what lets FOK guarantee "fully fill or do nothing" without unwinding spliced-out list nodes.

- **Market/IOC/FOK never rest; PostOnly can reject.** The remainder `switch` only rests Limit/GTC/PostOnly/Iceberg. Market/IOC drop the remainder → status `cancelled`; PostOnly-cross and FOK-kill do nothing → status `rejected`. Distinct statuses are intentional signals to the UI.

- **Iceberg is a lie (for now).** It's in the enum and rests like a plain Limit — no visible/reserve replenishment yet (decision #4). Don't claim peak-replenish behavior in an interview about this code.

- **The pool is under-utilized on purpose.** Trades and resting orders escape (into history / the book), so they're not `Put` back — returning live-referenced memory would alias it. `sync.Pool` mainly helps transient objects here; the honest answer is "the real fix is a Phase 4 arena."

- **`Spread` clamps a crossed book to 0** because `uint64` can't be negative. Detect crossing via `BestBid ≥ BestAsk`, not a negative spread.

- **`findPredecessors` uses a stack array, not a slice.** `var update [maxLevel]*skiplistNode` — fixed-size, stack-allocated, zero heap. Using `make([]...)` there would allocate on every insert/delete/get, defeating the point.

- **One goroutine per symbol is a scaling ceiling, not a bug.** A single hot symbol can't use multiple cores, and a slow command head-of-line-blocks the queue. Real venues shard by symbol/price-range; this engine doesn't, which is a deliberate scope decision (ceiling ~1–2M orders/sec per symbol, far above what's tested).
