# The LOB Trading Engine & RL Market Maker — Master Explanation

> A single, in-depth walkthrough of everything built across all four phases: every
> component, every design decision, every tradeoff, and interview-ready Q&A.
> Read top to bottom for a full mental model, or jump to a phase via the contents.

---

## What this project is

A production-shaped **limit-order-book (LOB) matching engine** written in Go, plus the
quantitative and machine-learning stack that trades on top of it:

- **Phase 1 — Core Engine.** The matching engine itself: an order book with price-time
  priority, backed by a skiplist of price levels and doubly-linked FIFO queues, owned by a
  single goroutine (the Actor model), exposed over an HTTP/JSON gateway with a React UI.
- **Phase 2 — Math Models.** Market-microstructure signals (volatility, order-flow
  imbalance, Kyle's λ), the classical Avellaneda-Stoikov market-maker, a Hawkes-process
  order-flow simulator, a NASDAQ ITCH 5.0 parser, and a backtester.
- **Phase 3 — RL Market Maker.** A gRPC bridge between the Go engine and a Python
  Gymnasium environment, and a PPO agent trained to market-make — benchmarked against
  Avellaneda-Stoikov.
- **Phase 4 — Infrastructure.** A price-indexed array ladder (TickArray), an mmap-based
  order journal, and a terminal dashboard — the production optimizations real exchanges use.

## The two mental models

A stock exchange is a **matchmaking system**. Two questions drive the whole project:

1. **The engine asks:** *"Given these orders, what trades execute?"* → Phases 1 & 4.
2. **The agent asks:** *"Given the book state, what orders should I place to make money?"* → Phases 2 & 3.

## System architecture

```
                            ┌─────────────────────────────────────────┐
   React UI  ──HTTP/JSON──▶ │            GATEWAY (Go)                  │
   (MUI)     (dollars)      │   REST :8090   ·   gRPC :50051           │
                            │        │                  │  (cents)     │
   Terminal Dashboard ─────▶│        │                  │              │
   (bubbletea)              └────────┼──────────────────┼──────────────┘
                                     │                  │
                                     ▼                  ▼
                            ┌─────────────────────────────────────────┐
   Python RL Agent ──gRPC/REST──────────────▶  BookActor (1 goroutine per symbol)
   (Gymnasium + PPO)        │   OrderBook = BidSide/AskSide PriceLadder │
                            │     Skiplist  (or TickArray, Phase 4)     │
                            │       └─ PriceLevel = DLL + HashMap (FIFO) │
                            │   sync.Pool[*Order,*Trade] · mmap journal │
                            └─────────────────────────────────────────┘
        Phase 2 models (volatility, OFI, Kyle, A-S, Hawkes) feed the agent's state.
        Phase 2 feed/ (ITCH parser) + backtest/ evaluate strategies offline.
```

## Tech stack & hard rules

- **Language:** Go 1.25 (engine, gateway, models, journal, dashboard), Python 3.12 (RL), TypeScript/React + MUI (UI).
- **Prices:** `uint64` fixed-point, scale 100 ($150.25 → 15025). **Never `float64` in the engine.** Floats appear only at analytics/display boundaries.
- **Concurrency:** Actor model — one goroutine owns each `OrderBook`. **No `sync.Mutex` in the matching hot path.**
- **Allocation:** `sync.Pool` for `*Order`/`*Trade` to relieve the GC.
- **Discipline:** table-driven tests + `go test -race` before any concurrent component is "done"; benchmarks logged under `benchmarks/`.

## The decision matrix (one-line "why" per big choice)

| Component | Chosen | Beat out | Deciding factor |
|---|---|---|---|
| Price-level index | Skiplist | Sorted slice, RB-tree | O(1) best, lock-free-extensible, unbounded prices |
| Within-level order | DLL + HashMap | Ring buffer, slice | O(1) cancel by ID + O(1) FIFO |
| Concurrency | Actor (1 goroutine/book) | RWMutex, lock-free CAS | zero lock contention in the hot path |
| Price type | uint64 fixed-point | float64 | deterministic arithmetic |
| Object reuse | sync.Pool | new(T) per order | kill GC stop-the-world pauses |
| Journal | mmap | DB / write() | 20–100× lower write latency |
| IPC bridge | gRPC (cents) | raw socket | schema safety + codegen |
| Classical model | Avellaneda-Stoikov | fixed-spread MM | inventory management + canonical |
| RL algorithm | PPO (SB3) | DQN, SAC | stability for continuous control |
| RL simulator | Hawkes | Poisson / ITCH replay | order clustering, no overfit |
| Fast sparse ladder | TickArray | — | O(1) point ops, cache-contiguous sweep |

## Headline result (Phase 3)

Trained live against the running engine, **PPO beats Avellaneda-Stoikov on the
risk-adjusted market-making objective** (episode utility = Σ ΔPnL − γ·inv² − penalty) by
**73–91%** across reward regimes, holding **1.4–2.7× less inventory**. It does *not* beat
A-S on raw gross PnL — an honest finding: that gap is structural (env/action-space), not a
reward-tuning problem. Full saga in the Phase 3 § *Reward Shaping*.

## Table of contents

- [Phase 1 — Core Matching Engine](#phase-1--core-matching-engine)
- [Phase 2 — Math Models & Market Microstructure](#phase-2--math-models--market-microstructure)
- [Phase 3 — gRPC Bridge & the RL Market Maker](#phase-3--grpc-bridge--the-rl-market-maker)
- [Phase 4 — Infrastructure & Polish](#phase-4--infrastructure--polish)
- [Appendix — Cross-phase interview cheat-sheet](#appendix--cross-phase-interview-cheat-sheet)

---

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


---

# Phase 2 — Math Models & Market Microstructure

Phase 1 built the matching engine: given orders, what trades execute. Phase 2 answers the inverse question — *given the state of the book, what orders should a trader place?* — and provides the statistical machinery to describe that state. It is a Go package (`models`) plus two supporting packages (`feed` for market-data ingestion, `backtest` for strategy simulation). None of it lives on the engine hot path. That single fact drives most of the design: these are analytics, so they work in `float64` dollars, allocate freely, and favour clarity over zero-allocation discipline. Engine prices remain `uint64` fixed-point cents; conversion happens once, at the boundary, via `float64(cents)/100.0`.

The models split into three jobs. **State estimators** — Rolling Volatility, OFI, and Kyle's Lambda — consume book snapshots and order flow and emit the scalar features that will later become the RL agent's observation vector `[OFI, Kyle_λ, Spread, Mid, Inventory, Time_Remaining]` (Decision 9). **The strategy** — Avellaneda-Stoikov — is the classical market maker: it turns those features (volatility, inventory, time) into optimal bid/ask quotes and serves as the interpretable baseline the RL agent must beat (Decision 8). **The simulation layer** — the Hawkes process, the ITCH parser, and the backtest engine — provides the synthetic and historical order flow to test everything against: Hawkes for RL training (self-exciting, reacts to nobody, generates fresh distributions), ITCH replay for backtesting a fixed strategy against real data (Decision 10).

The through-line for interviews: every model here is a *deliberately simplified* view of the market. A-S assumes Gaussian prices and Poisson arrivals; Kyle assumes a linear price-impact law; volatility assumes returns are i.i.d. Each simplification is a known weakness, and each weakness is precisely the motivation for the next layer (Kyle partially fixes A-S's single-informed-trader assumption; Hawkes fixes its Poisson-arrival assumption; the RL agent fixes the Gaussian-price assumption by learning from data). Know where each model breaks and you can defend every one of them.

## Rolling Volatility

### Purpose
Estimate short-horizon price volatility σ from a trailing window of trades. σ is a direct input to Avellaneda-Stoikov (it scales both the reservation-price skew and the spread) and a feature for the RL state. "Rolling" because volatility is non-stationary — the estimate must track the current regime, not the whole day.

### The math
Volatility is the **sample standard deviation of log returns** over the last *n* observations. Given consecutive prices $p_{t-1}, p_t$ (in dollars), the log return is

$$ r_t = \ln\!\left(\frac{p_t}{p_{t-1}}\right) $$

Log returns (rather than simple returns $p_t/p_{t-1} - 1$) because they are additive across time and symmetric around zero. Over a window of the last *n* returns:

$$ \bar r = \frac{1}{n}\sum_{i=1}^{n} r_i, \qquad \sigma = \sqrt{\frac{1}{n-1}\sum_{i=1}^{n}\left(r_i - \bar r\right)^2} $$

The **n − 1 denominator** (Bessel's correction) makes this the *sample* standard deviation — an unbiased estimator of the population variance when the mean is itself estimated from the data. Intuition: σ measures how violently the price is moving. High σ means large, uncertain price swings; a market maker facing high σ must demand a wider spread to be compensated for the risk of being run over.

### How it works in code
```go
type RollingVolatility struct {
	window  int
	returns []float64 // ring buffer of the last `window` log returns
	head    int       // next write position in the ring
	count   int       // number of valid samples currently in the ring
	prevSet bool
	prevPx  float64
}

func (r *RollingVolatility) Update(priceCents uint64) {
	px := float64(priceCents) / 100.0
	if !r.prevSet { r.prevPx = px; r.prevSet = true; return }
	if px > 0 && r.prevPx > 0 {
		ret := math.Log(px / r.prevPx)
		r.returns[r.head] = ret
		r.head = (r.head + 1) % r.window
		if r.count < r.window { r.count++ }
	}
	r.prevPx = px
}
```
A fixed-size **ring buffer** holds the last `window` returns; `head` wraps modulo `window`, silently overwriting the oldest sample — O(1) amortized, no reallocation, bounded memory. The very first price only seeds `prevPx` (there is no prior to diff against). `Value()` sums the slots, computes the mean, then the corrected variance. Because standard deviation is order-independent, iterating the ring in raw slot order (not chronological order) is correct — no need to unwrap the buffer. `Value()` returns 0 when `count < 2` (a slope/variance needs at least two points). Non-positive prices skip the log step defensively (`ln` of a non-positive number is undefined).

### Design decisions & tradeoffs
- **float64, not uint64** (Decision 13): volatility is inherently real-valued (logs, square roots). The "never float64" hard rule governs the *matching engine price path* only. Prices convert to dollars at `Update`; the engine never sees a float.
- **Sample stddev (n − 1), not population (n)**: the mean is estimated, so Bessel's correction removes downward bias. Rejected: population variance (biased low for small windows).
- **Ring buffer, not a growing slice**: bounded memory and O(1) update. Rejected: keeping the full price history (unbounded, and volatility should forget old regimes anyway).
- **No EWMA**: a flat rolling window weights all *n* returns equally. An exponentially-weighted moving average would react faster to regime shifts. Chosen simple window for clarity; EWMA is the natural upgrade.

### Interview Q&A
**Q: Why log returns instead of simple returns?** Log returns are time-additive (the log return over two periods is the sum of the two single-period log returns), which makes them the natural quantity for compounding and for scaling volatility across horizons ($\sigma_{\text{daily}} \approx \sigma_{\text{step}}\sqrt{\text{steps}}$). They are also symmetric: a move up and back down gives returns that cancel.

**Q: Why n − 1?** Bessel's correction. The sample mean is fit to the same data, which slightly shrinks the sum of squared deviations; dividing by n − 1 instead of n restores an unbiased variance estimate. It matters most for small windows.

**Q: What breaks this estimator?** It assumes returns are i.i.d. with a stable variance. During a jump or a regime change the window is contaminated by two regimes at once, so σ lags. That lag is exactly why the A-S maker, which trusts this σ, can be caught out — and why RL (which does not assume constant σ) can win.

## OFI (Order Flow Imbalance)

### Purpose
Measure net buying vs. selling *pressure* from changes in the book, not from trades. Positive OFI = demand building on the bid side; negative = supply building on the ask side. OFI is one of the strongest short-horizon predictors of price direction in the microstructure literature and is a core RL state feature.

### The math
This implements the **Cont, Kukanov & Stoikov** order-flow-imbalance measure, applying the level-1 rule to each of the top *N* levels and summing. For each level, compare the current $(P, V)$ against the previous snapshot's $(P_{\text{prev}}, V_{\text{prev}})$.

**Bid contribution** $e_b$:
$$
e_b =
\begin{cases}
+V_b & P_b > P_b^{\text{prev}} \quad(\text{bid stepped up: new demand})\\
V_b - V_b^{\text{prev}} & P_b = P_b^{\text{prev}} \quad(\text{same price: volume delta})\\
-V_b^{\text{prev}} & P_b < P_b^{\text{prev}} \quad(\text{bid stepped down: demand pulled})
\end{cases}
$$

**Ask contribution** $e_a$ (mirror — for asks a *lower* price is the aggressive move):
$$
e_a =
\begin{cases}
+V_a & P_a < P_a^{\text{prev}}\\
V_a - V_a^{\text{prev}} & P_a = P_a^{\text{prev}}\\
-V_a^{\text{prev}} & P_a > P_a^{\text{prev}}
\end{cases}
$$

Then per level $\text{OFI}_{\ell} = e_b - e_a$, and total $\text{OFI} = \sum_{\ell=1}^{N} \text{OFI}_{\ell}$. Intuition: bids appearing/rising and asks disappearing/falling both push price up → positive OFI. Subtracting $e_a$ means aggressive ask behaviour (price dropping to sell) *reduces* the imbalance.

### How it works in code
```go
func sideContribution(cur, prev engine.Level, isBid bool) float64 {
	if isBid {
		switch {
		case cur.Price > prev.Price:  return float64(cur.Volume)
		case cur.Price == prev.Price: return float64(cur.Volume) - float64(prev.Volume)
		default:                      return -float64(prev.Volume)
		}
	}
	switch {
	case cur.Price < prev.Price:  return float64(cur.Volume)
	case cur.Price == prev.Price: return float64(cur.Volume) - float64(prev.Volume)
	default:                      return -float64(prev.Volume)
	}
}
```
`Update(bids, asks []engine.Level)` takes the top-N snapshot (bids highest-first, asks lowest-first — the engine's `Level{Price, Volume uint64}` type) and returns the step's OFI. The first call is **primed** (stores the snapshot, returns 0) because there is no prior to diff. Each call then loops `i = 0..N-1`, pulling `levelAt(...)` for both current and previous. A **missing level** (book side shallower than *N*) is zero-filled: `levelAt` returns `engine.Level{}` (price 0, volume 0) out of range, so every level always has a well-defined comparison. Finally `snapshot` stores a **defensive copy** (`copyLevels` allocates and `copy`s) so a later mutation of the caller's slice can't corrupt the stored `prevBids/prevAsks`.

### Design decisions & tradeoffs
- **Zero-fill missing levels** (Decision 14): treating an absent level as (0, 0) keeps the per-level rule uniform and avoids index-out-of-range branches. A book that shrinks from 5 to 3 levels correctly registers the two vanished levels as demand/supply pulled.
- **Defensive snapshot copy**: the caller owns the passed slices; OFI must survive across calls, so it copies rather than aliasing. Rejected: retaining the caller's slice (a caller reusing a scratch buffer would silently corrupt history).
- **Level-based, not trade-based**: OFI is computed from book *state changes*, capturing pressure from quote placement/cancellation — signal that pure trade prints miss. This is the whole point of the Cont-Kukanov-Stoikov measure over naive signed volume.
- **float64 return**: analytics boundary again; volumes are `uint64` but the imbalance is treated as a real-valued feature.

### Interview Q&A
**Q: Why subtract the ask contribution instead of adding it?** OFI is *net* pressure. Bid-side aggression (bids rising, volume growing) pushes price up; ask-side aggression (asks falling to hit the bid) pushes price down. They act in opposite directions, so `e_b - e_a` gives a single signed quantity where positive = up-pressure.

**Q: Why does a bid stepping *down* contribute −V_prev instead of the new volume?** When the best bid drops to a lower price, the previous bid liquidity was pulled — that resting demand disappeared. The measure books the *removed* previous volume as negative pressure; the new lower bid is a fresh, weaker level counted next tick.

**Q: OFI vs. signed trade volume?** Signed trade volume only sees executions. OFI sees the full book dynamics including cancellations and quote revisions, which precede and often predict trades. In HFT the informative action is frequently in the quotes, not the prints.

## Kyle's Lambda

### Purpose
Estimate **price impact per unit of order flow** — how much the price moves when someone trades. High λ signals *adverse selection*: informed traders are pushing the price, and providing liquidity into that flow is dangerous. It is the RL feature that warns the agent it may be getting picked off, and it partially patches A-S's single-informed-trader assumption (Decision 8).

### The math
From Kyle's (1985) model, price change is linear in signed order flow:

$$ \Delta P = \lambda \cdot Q + \varepsilon $$

where $\Delta P$ is the price change (dollars), $Q$ is signed order flow (buy volume positive, sell negative), $\varepsilon$ is noise, and $\lambda$ is the price-impact coefficient. λ is estimated as the **OLS regression slope** (with intercept) over a trailing window — which is the covariance of $x = Q$ and $y = \Delta P$ divided by the variance of $x$:

$$ \lambda = \frac{\operatorname{cov}(x, y)}{\operatorname{var}(x)} = \frac{\sum_i (x_i - \bar x)(y_i - \bar y)}{\sum_i (x_i - \bar x)^2} $$

What λ *means*: it is the slope of the price-impact line. A large λ means each unit of net order flow moves the price a lot — the market is thin and informed. A small λ means the book absorbs flow with little price movement — the market is deep and liquid. In Kyle's model λ is literally the inverse of market depth (λ = 1 / (2 × market depth)).

### How it works in code
```go
func (k *KyleEstimator) Update(deltaPriceDollars, signedFlow float64) {
	k.xs[k.head] = signedFlow
	k.ys[k.head] = deltaPriceDollars
	k.head = (k.head + 1) % k.window
	if k.count < k.window { k.count++ }
}

func (k *KyleEstimator) Lambda() float64 {
	if k.count < 2 { return 0 }
	// ... compute means mx, my over the ring ...
	var cov, varx float64
	for i := 0; i < k.count; i++ {
		dx := k.xs[i] - mx
		cov  += dx * (k.ys[i] - my)
		varx += dx * dx
	}
	if varx == 0 { return 0 }
	return cov / varx
}
```
Two parallel **ring buffers** (`xs` = signed flow, `ys` = Δprice) of length `window`, filled by `Update`. `Lambda()` does a standard two-pass OLS: first pass for the means, second for covariance and variance of x. It returns 0 in two degenerate cases: **fewer than 2 points** (no slope definable) and **`var(x) == 0`** (no variation in order flow — a vertical/undefined regression, avoids a divide-by-zero). The window is clamped to ≥ 2 in the constructor for the same reason.

### Design decisions & tradeoffs
- **OLS slope with mean-centred intercept** (Decision 14): centring on the means fits an intercept implicitly, so a systematic drift in price or flow doesn't bias the slope. Rejected: regression through the origin (would conflate a constant drift with impact).
- **Return 0 on `var(x) == 0`**: mathematically the slope is undefined; 0 is the safe "no signal" value and keeps the RL feature finite.
- **Rolling window**: λ is regime-dependent (thin at open, deep midday). A trailing window tracks the current depth. Rejected: a full-sample estimate (would smear regimes together).
- **float64**: analytics.

### Interview Q&A
**Q: What does a high Kyle lambda tell you, and what should a market maker do about it?** High λ means order flow is moving the price hard — a signature of informed trading and adverse selection. A market maker seeing high λ should *widen its spread* (demand more compensation) and *cut quote size*, because whoever trades against it is more likely to know something and leave it holding a losing position.

**Q: Why is λ the same as market depth?** λ is the price move per unit flow; depth is the flow needed to move price one unit. They are reciprocals. A deep book (lots of resting size) absorbs flow with a small price move → low λ.

**Q: Why regress Δprice on flow rather than correlate them?** Correlation is unitless and symmetric; λ is a *slope* with real units (dollars of impact per unit of flow) and a direction (impact caused by flow). A-S and the RL reward need that magnitude, not just a −1..1 association.

## Avellaneda-Stoikov

### Purpose
The classical, closed-form optimal market maker. It converts current state — mid price, inventory, time remaining, volatility — into a bid and an ask that maximize expected utility while penalizing inventory risk. Two jobs: it is a live quoting strategy, and it is the **interpretable baseline** the PPO agent is benchmarked against (Decision 8).

### The math
**Reservation price** (the inventory-adjusted fair value the maker centres quotes on):

$$ r = s - q\,\gamma\,\sigma^2\,(T - t) $$

- $s$ = mid price. $q$ = current inventory (signed). $\gamma$ = risk aversion. $\sigma$ = volatility. $(T-t)$ = time remaining in the trading horizon.

Economic reading term by term: if inventory $q$ is **positive** (long), the whole subtracted term is positive, so $r < s$ — the maker skews its quotes *down* to make its ask more attractive and offload the position. The skew scales with risk aversion $\gamma$ (more cautious → skew harder), with $\sigma^2$ (riskier market → skew harder), and with $(T-t)$ (more time left → more future risk to hedge against; near the close the skew vanishes because there's no time left for the position to hurt you).

**Optimal half-to-full spread**:

$$ \delta = \gamma\,\sigma^2\,(T - t) + \frac{2}{\gamma}\ln\!\left(1 + \frac{\gamma}{\kappa}\right) $$

- First term $\gamma\sigma^2(T-t)$: the **inventory-risk** component — widen when the market is volatile or when there is a long horizon of risk ahead. Same drivers as the skew.
- Second term $\frac{2}{\gamma}\ln(1 + \gamma/\kappa)$: the **market-microstructure / adverse-selection** component. $\kappa$ is the order-arrival intensity (how quickly quotes get filled as you move away from the mid). Deep, liquid flow (high $\kappa$) → this term shrinks (you can quote tight and still get filled). Higher risk aversion narrows the marginal contribution here because $2/\gamma$ falls.

Quotes are placed symmetrically around $r$: $\text{bid} = r - \delta/2$, $\text{ask} = r + \delta/2$.

### How it works in code
```go
type ASParams struct {
	Gamma float64 // risk aversion
	Sigma float64 // volatility
	Kappa float64 // order-arrival intensity
}

func ReservationPrice(mid, inventory, timeRemaining float64, p ASParams) float64 {
	return mid - inventory*p.Gamma*p.Sigma*p.Sigma*timeRemaining
}

func OptimalSpread(timeRemaining float64, p ASParams) float64 {
	return p.Gamma*p.Sigma*p.Sigma*timeRemaining + (2.0/p.Gamma)*math.Log(1+p.Gamma/p.Kappa)
}

func Quotes(mid, inventory, timeRemaining float64, p ASParams) (bid, ask float64) {
	r := ReservationPrice(mid, inventory, timeRemaining, p)
	d := OptimalSpread(timeRemaining, p) / 2.0
	return r - d, r + d
}
```
Deliberately stateless pure functions — the caller owns mid, inventory, and time; the maker's own belief about volatility lives in `ASParams.Sigma`. `Sigma*Sigma` is written out rather than `math.Pow(...,2)` (cheaper, exact). The whole model is ~30 lines, matching the "right level of complexity" argument (Decision 8): non-trivial enough to be worth studying, simple enough to fully understand.

### Design decisions & tradeoffs
- **A-S over alternatives** (Decision 8): rejected naive fixed-spread (no inventory management, gets picked off), Guéant-Lehalle (multi-asset, heavier), and RL-only (no interpretable baseline to evaluate against). A-S is the most-cited, analytically solvable canonical choice.
- **Known-broken assumptions kept on purpose**: arithmetic Brownian prices (fat tails ignored), Poisson arrivals (clustering ignored — this is what Hawkes fixes), constant σ. These are the reasons the RL agent should eventually win, so they are features of the narrative, not bugs.
- **Belief σ separated from true σ**: the maker's `ASParams.Sigma` is distinct from the simulated market's real volatility (see Backtest), so the model can be *deliberately mis-calibrated* to test robustness.

### Interview Q&A
**Q: Why does A-S widen the spread when volatility rises?** The first spread term is $\gamma\sigma^2(T-t)$. Higher σ means larger potential adverse price moves against any inventory the maker takes on, so it demands more spread as compensation for that risk. Quoting tight in a volatile market is how you accumulate a losing position.

**Q: What does the reservation-price skew accomplish?** It is automatic inventory management. Long inventory drags $r$ below the mid, tightening the ask and widening the bid, so the maker preferentially sells and mean-reverts its position toward flat — without any explicit "if inventory > X" rule.

**Q: What happens as T − t → 0?** Both the reservation-price skew and the first spread term vanish. Near the horizon there is no future risk to hedge, so the maker stops skewing and quotes tightly around the mid — the model's built-in end-of-day liquidation behaviour.

**Q: What is κ and where does it come from?** κ is the order-arrival intensity from the Poisson model of how fill probability decays with distance from the mid ($P(\text{fill}) \propto e^{-\kappa\,\delta}$). Higher κ = orders arrive readily even away from the mid = you can quote wider and still fill = the microstructure spread term shrinks.

## Hawkes Process

### Purpose
Simulate realistic, **clustered** order flow to train the RL agent against (Decision 10). Real order arrivals are bursty — one large order triggers a cascade — and a memoryless Poisson simulator would produce an agent that mismanages inventory the instant real bursty flow hits. Hawkes is self-exciting: each event raises the probability of the next.

### The math
A one-dimensional self-exciting Hawkes process with an exponential kernel has conditional intensity

$$ \lambda(t) = \mu + \sum_{t_i < t} \alpha\,e^{-\beta(t - t_i)} $$

- $\mu$ = baseline intensity (arrival rate in a quiet market). $\alpha$ = the jump in intensity each event causes (excitement per event). $\beta$ = the decay rate (how fast that excitement fades). $t_i$ = past event times, strictly before $t$.

Each event kicks $\lambda$ up by $\alpha$; that bump decays exponentially at rate $\beta$. The **stationarity condition** is $\alpha < \beta$ (equivalently $\alpha/\beta < 1$): the branching ratio must be below 1, or each event spawns more than one on average and $\lambda(t) \to \infty$ (the process explodes). Intuition: $\alpha/\beta$ is the expected number of "child" events triggered by each event; below 1 the cascade dies out, above 1 it runs away.

**Simulation via Ogata's thinning algorithm** (exact sampling of a point process with variable intensity):
1. At the current time $t$, compute an upper bound $\bar\lambda$ on the intensity over the interval ahead.
2. Draw a candidate inter-arrival time from a homogeneous Poisson of rate $\bar\lambda$: $w = -\ln(u)/\bar\lambda$, advance $t \mathrel{+}= w$.
3. Accept the candidate with probability $\lambda(t)/\bar\lambda$; else reject and repeat. Thinning turns the constant-rate candidate stream into one with the correct variable rate.

### How it works in code
```go
func Simulate(T float64, p HawkesParams, rng *rand.Rand) []float64 {
	f64 := rand.Float64
	if rng != nil { f64 = rng.Float64 }
	events := make([]float64, 0, 16)
	t := 0.0
	for t < T {
		lambdaBar := Intensity(t, events, p) + p.Alpha // dominating rate
		if lambdaBar <= 0 { break }
		u := f64()
		w := -math.Log(u) / lambdaBar
		t += w
		if t >= T { break }
		d := f64()
		if d*lambdaBar <= Intensity(t, events, p) { // thinning accept
			events = append(events, t)
		}
	}
	return events
}
```
The key trick for the **dominating rate**: because the exponential kernel is non-increasing *between* events, the intensity just after the current point, $\lambda(t) + \alpha$, upper-bounds the intensity everywhere on the interval until the next event fires. So `Intensity(t, events, p) + p.Alpha` is a valid $\bar\lambda$ (the `+Alpha` reserves headroom for one jump). `Intensity` iterates history with a **strict `t_i < t`** test, which makes the post-event jump observable/testable (an event exactly at $t$ has not yet excited the intensity *at* $t$). The `rng` is injected for **reproducibility** (fixed seed → identical event stream); a `nil` rng falls back to the global source.

### Design decisions & tradeoffs
- **Hawkes over Poisson** (Decision 10): homogeneous Poisson is memoryless — it cannot cluster, so an agent trained on it expects uniform flow and blows up on the first real burst. Non-homogeneous Poisson clusters only on a fixed schedule (intraday seasonality), not endogenously.
- **Hawkes over ITCH replay for *training***: replay is real data but (a) fixed → the agent memorizes the sequence, and (b) counterfactual-blind → the "market" ignores the agent's actions, which is fundamentally wrong for RL. Replay is for *backtesting* a fixed strategy, not training. (This is the clean division of labour between Hawkes and the ITCH parser below.)
- **Ogata thinning over inversion**: exact and simple for the exponential kernel; the analytic inverse-CDF is messier for a time-varying rate.
- **Exponential kernel specifically**: gives the non-increasing-between-events property that makes the dominating-rate bound trivial and cheap.

### Interview Q&A
**Q: Why Hawkes over Poisson for order flow?** Real arrivals cluster (news, stop cascades, momentum ignition). Poisson is memoryless and cannot represent that; a market maker's inventory risk is fundamentally driven by these bursts, so training on Poisson produces an agent that is catastrophically wrong exactly when it matters.

**Q: What is the stationarity condition and what happens if you violate it?** $\alpha < \beta$ (branching ratio $\alpha/\beta < 1$). Each event triggers on average $\alpha/\beta$ children; at ≥ 1 the process is critical/supercritical — the intensity diverges and `Simulate` never terminates cleanly (the mean event count is infinite).

**Q: Why is the dominating rate `Intensity(t) + Alpha`?** Between events the exponential kernel only decays, so intensity peaks right after an event. Adding one $\alpha$ reserves room for the single jump that a newly-accepted event would cause, guaranteeing $\bar\lambda$ bounds the true intensity over the next interval — the correctness requirement for thinning.

**Q: Why thinning at all — why not just draw exponential gaps at the current rate?** The rate *changes* as events accumulate. Sampling at a fixed rate and probabilistically rejecting candidates (accept with $\lambda(t)/\bar\lambda$) reshapes a constant-rate stream into one with the correct time-varying intensity, exactly and without bias.

## ITCH 5.0 Parser

### Purpose
Decode NASDAQ's real market-data feed (ITCH 5.0 binary) into typed Go structs, so historical exchange data can drive the backtester. This is the *historical* counterpart to the Hawkes *synthetic* generator: ITCH replay is the right tool for backtesting a fixed strategy against real order flow (Decision 10).

### The math / wire format
ITCH is an outbound binary protocol. There is no arithmetic, but the framing and encoding rules are the whole game:
- **2-byte length framing**: over SoupBinTCP each message is prefixed with a 2-byte **big-endian** length, followed by exactly that many body bytes. The first body byte is the message-type character. The length prefix is what lets the parser skip an unknown message without knowing its internal layout — it just consumes `length` bytes.
- **Big-endian everywhere**: all multi-byte integers are network byte order. Every field is decoded with `binary.BigEndian.*`.
- **6-byte timestamps**: nanoseconds since midnight, packed into 6 bytes (a uint48). Max ~8.64 × 10¹³ for a 24-hour day fits comfortably in a positive `int64`. Decoded by hand-shifting six bytes.
- **Prices in 1/10000 dollar**: raw prices are `uint32` in units of one ten-thousandth of a dollar. `PriceToCents(raw) = raw / 100` converts to the engine's cents (1/100 dollar). This integer division **truncates** any sub-cent remainder: 150.2549 (raw 1502549) → 15025 cents, silently dropping the 0.0049.
- **Alphanumeric fields** (stock symbols, MPIDs) are ASCII, right-padded with spaces; `trimStock` strips the trailing spaces.

**Message types modeled**: `S` SystemEvent (market-wide start/stop), `A` AddOrder (new visible limit order), `F` AddOrderMPID (AddOrder + market-participant attribution), `E` OrderExecuted (resting order executes at its price), `C` OrderExecutedWithPrice (executes at a *different* price — hidden price improvement), `X` OrderCancel (partial cancel), `D` OrderDelete (full removal), `U` OrderReplace (cancel + re-add with new ref/size/price), `P` TradeNonCross (a hidden-order trade, carries full details). Any other type falls through to **`Unknown{MsgType}`** — the framed body has already been consumed, so the stream stays aligned and decoding continues.

### How it works in code
```go
func (p *Parser) Next() (Message, error) {
	if _, err := io.ReadFull(p.r, p.lenBuf[:]); err != nil {
		if err == io.ErrUnexpectedEOF { return nil, io.ErrUnexpectedEOF }
		return nil, err // clean io.EOF at a message boundary
	}
	length := binary.BigEndian.Uint16(p.lenBuf[:])
	if length == 0 { return nil, fmt.Errorf("feed: zero-length message frame") }
	body := make([]byte, length)
	if _, err := io.ReadFull(p.r, body); err != nil {
		if err == io.EOF { return nil, io.ErrUnexpectedEOF } // truncated frame
		return nil, err
	}
	return decode(body)
}

func PriceToCents(raw uint32) uint64 { return uint64(raw) / 100 }
```
`decode` switches on `body[0]` and dispatches to a per-type decoder; each decoder `checkLen`s the body first (returning a descriptive error, never indexing past the slice) and then reads fixed offsets. The common 11-byte header — `type(1) stockLocate(2) trackingNumber(2) timestamp(6)` — puts each message's payload at offset 11. Every decoded struct satisfies the `Message` interface (`Type() byte`, `Timestamp() int64`); `Unknown.Timestamp()` returns 0 because it carries none.

### Design decisions & tradeoffs
- **Clean EOF only at a message boundary** (Decision 15): a full read failure on the length prefix is a legitimate end (`io.EOF`); a *partial* prefix or a body shorter than promised returns `io.ErrUnexpectedEOF`, so a truncated/corrupt capture is detectable rather than masquerading as a clean end.
- **Unknown fallback via the length prefix** (Decision 15): because the 2-byte prefix delimits every body, the parser needs no per-type size table to skip messages it doesn't model — it consumes `length` bytes and returns `Unknown`. The stream never desyncs.
- **Raw uint32 price retained on the struct** (Decision 15): structs keep the full 1/10000-dollar precision; truncation to cents is explicit and opt-in via `PriceToCents`, so a consumer wanting sub-cent fidelity works with `PriceRaw` directly. Rejected: pre-converting to cents at parse time (would throw away precision the engine can't hold but a research consumer might want).
- **Clarity over zero-allocation**: `Next` allocates a fresh `body` per message. This is analytics ingestion, not the hot path, so per-message allocation is fine — the opposite of the engine's `sync.Pool` discipline.

### Interview Q&A
**Q: Why is ITCH big-endian and length-framed?** Big-endian is network byte order — the convention for wire protocols so heterogeneous machines agree on integer layout. Length framing turns a raw TCP byte stream into discrete messages and, crucially, lets a consumer skip message types it doesn't understand without parsing them — forward compatibility as the exchange adds new types.

**Q: Why keep the raw price and truncate only on demand?** The engine's fixed-point model has no sub-cent representation, but the feed carries 1/10000-dollar precision. Truncating at parse time would irreversibly destroy information a research/analytics consumer might need. Keeping `PriceRaw` and offering `PriceToCents` as an explicit boundary conversion preserves precision until the caller chooses to drop it.

**Q: How does the parser stay aligned when it hits a message type it doesn't model?** The 2-byte length prefix tells it exactly how many bytes the body occupies. It reads and discards those bytes, returns `Unknown{MsgType}`, and the next `Next()` lands cleanly on the following frame — no per-type layout knowledge required.

**Q: What's the difference between `E` and `C`?** `E` (OrderExecuted) is a resting order filling at its own displayed price. `C` (OrderExecutedWithPrice) fills at a *different* price — hidden price improvement — so it carries an extra execution-price field and a printable flag.

## Backtest Engine

### Purpose
Drive the Avellaneda-Stoikov maker through a simulated market and measure how it performs — PnL, Sharpe, and max drawdown — with reproducible, seeded runs. This produces the classical baseline number that the PPO agent is later compared against (Decision 8), and it is the harness in which A-S's mis-calibration robustness is tested.

### The math
**Simulated mid path — arithmetic Brownian motion (ABM)**:

$$ dS = \sigma\sqrt{dt}\,Z, \qquad Z \sim \mathcal N(0,1) $$

Each step the mid moves by `stepStd * rng.NormFloat64()` where `stepStd = Sigma * sqrt(dt)`, clamped at 0. *Arithmetic* (additive) BM, not geometric, because A-S itself is derived under arithmetic-BM prices — using GBM would make the reservation-price algebra inconsistent with the model being tested.

**Fill model — exponential decay with distance**:

$$ P(\text{fill}) = e^{-\kappa\,\delta}, \quad \delta = \text{quote's signed distance from mid} $$

A quote at or through the mid ($\delta \le 0$) fills with probability 1; otherwise fill probability decays exponentially with distance. Each side is an independent Bernoulli draw per step → 0, 1, or 2 fills per step. On a bid hit the maker **buys** (inventory up, cash down); on an ask hit it **sells**.

**Metrics**:
- **Equity** is marked to market each step: $\text{equity} = \text{cash} + \text{inventory}\times\text{mid}$. **PnL** = final equity − initial equity.
- **Sharpe**: per-step simple equity returns $r_i = (\text{equity}_i - \text{equity}_{i-1})/|\text{equity}_{i-1}|$, then $\text{Sharpe} = \frac{\bar r}{\text{stddev}(r)}\sqrt{\text{steps}}$ (annualized-style by $\sqrt{\text{steps}}$). Guarded: a near-constant return series (std < 1e-15) returns 0 rather than blowing up.
- **Max drawdown**: track the running peak of the equity curve and the largest peak-to-trough drop; always ≥ 0.

### How it works in code
```go
stepStd := b.Cfg.Sigma * math.Sqrt(dt) // ABM step
for i := 0; i < steps; i++ {
	timeRemaining := totalTime - float64(i)*dt
	if timeRemaining <= 0 { timeRemaining = dt }
	bid, ask := models.Quotes(mid, inventory, timeRemaining, b.Params)
	bidDist := mid - bid; askDist := ask - mid
	if rng.Float64() < fillProb(bidDist, b.Cfg.FillKappa) {
		inventory += tradeSize; cash -= bid * tradeSize; numTrades++
	}
	if rng.Float64() < fillProb(askDist, b.Cfg.FillKappa) {
		inventory -= tradeSize; cash += ask * tradeSize; numTrades++
	}
	mid += stepStd * rng.NormFloat64()
	if mid < 0 { mid = 0 }
	equity = cash + inventory*mid
	// ... accumulate returns, track peak & drawdown ...
}
```
The whole run is deterministic given a seeded `*rand.Rand` (`TestRunDeterministic` asserts identical `Result` for the same seed). `fillProb` returns 1 for $\delta \le 0$ and `math.Exp(-kappa*delta)` otherwise. Zero-config knobs (`Steps`, `Dt`, `TradeSize`) are clamped to safe defaults so a degenerate config can't panic or divide by zero. Final `Sharpe`/`MaxDrawdown` are NaN/Inf-guarded before return.

### Design decisions & tradeoffs
- **Does NOT import the engine** (Decision 16): the sim is pure float64 dollars. Importing `engine` only to reuse `Side`/`Level` would be dead weight; the backtest is a self-contained analytics harness and the engine stays untouched.
- **True σ split from belief σ** (Decision 16): `Config.Sigma` is the *actual* volatility of the simulated mid path; `ASParams.Sigma` is what the *maker believes*. Keeping them separate lets you deliberately mis-calibrate the maker (e.g. it underestimates vol) and measure the cost — a realistic robustness test and useful as the RL baseline.
- **`FillKappa` separate from `ASParams.Kappa`** (Decision 16): the simulator's fill-decay rate is an environment property, independent of the maker's assumed arrival intensity. Conflating them would let the maker "know" the true fill dynamics.
- **Arithmetic BM, clamped at 0** (Decision 16): matches A-S's derivation and keeps the reservation-price math linear. GBM was rejected on that consistency ground; the ≥0 clamp is a numerical guard for the additive-noise edge case.
- **Sharpe normalized by `|prevEquity|` and guarded**: a flat start means equity begins at 0, so the per-step return base is guarded, and a near-constant series short-circuits to Sharpe 0 to avoid a giant spurious ratio.

### Interview Q&A
**Q: Why arithmetic Brownian motion instead of geometric?** Because the strategy under test — Avellaneda-Stoikov — is *derived* assuming arithmetic BM prices. Simulating with GBM would test the model on a price process it wasn't built for, contaminating the baseline. Consistency with the model's own assumptions is the point of a fair baseline.

**Q: Why split true σ from the maker's belief σ?** To test robustness and mis-calibration. In reality the maker never knows the true volatility. Separating them lets the backtest quantify how much PnL/Sharpe the maker loses when its σ estimate is wrong — and gives the RL agent a meaningful, imperfect baseline to beat.

**Q: Why the `exp(-kappa*delta)` fill model?** It encodes the microstructure fact that quotes closer to the mid fill more readily and quotes far away rarely fill, with a tunable decay. It's also exactly the Poisson-arrival fill assumption A-S uses internally (fill intensity ∝ $e^{-\kappa\delta}$), so the simulation's fill dynamics are consistent with the model's theory.

**Q: How is max drawdown computed and why does it matter?** Track the running peak of the equity curve; drawdown is the largest peak-to-trough drop (always ≥ 0). It measures worst-case capital erosion — a strategy with good PnL but huge drawdown is un-runnable in practice because it would breach risk limits mid-run.

## Gotchas & things that bite in interviews

- **"You used float64 — didn't the rules forbid that?"** The hard rule bans float64 on the *engine price path*. Everything in Phase 2 is analytics; prices convert to float64 dollars at the boundary and the engine never sees a float (Decision 13). Be ready to draw that line precisely.
- **Sample vs. population stddev.** Volatility and Sharpe both use the **n − 1** denominator (unbiased sample variance). Saying "n" is the classic slip.
- **OFI sign convention.** Bids rising and asks *falling* both mean up-pressure; the ask rule is the mirror of the bid rule, and total OFI is $e_b - e_a$. Getting the ask direction backwards inverts the signal.
- **OFI is level-based, not trade-based.** It reads book *changes* (including cancellations), which is why it leads trades. Don't describe it as signed trade volume.
- **Kyle λ degeneracies.** With no variation in order flow, `var(x) = 0` and the slope is undefined → the code returns 0. Also needs ≥ 2 points. Interviewers probe the divide-by-zero guard.
- **λ is a slope with units, not a correlation.** Dollars of impact per unit flow; it equals the inverse of market depth. Don't conflate with a −1..1 correlation.
- **A-S skew direction.** Long inventory → reservation price *below* mid → maker leans to *sell*. The sign of the $q\gamma\sigma^2(T-t)$ term trips people up.
- **Both A-S spread terms.** The full spread has an inventory-risk term *and* a microstructure/adverse-selection term $\frac{2}{\gamma}\ln(1+\gamma/\kappa)$. Forgetting the κ term is common.
- **Hawkes stationarity is $\alpha < \beta$.** Violate it and `Simulate` never terminates cleanly (intensity diverges). Know the branching-ratio intuition ($\alpha/\beta$ = expected children per event).
- **Ogata dominating rate = `Intensity(t) + Alpha`.** Valid *only because* the exponential kernel is non-increasing between events. State that justification.
- **Hawkes for training, ITCH replay for backtesting.** Replay can't be used for RL training (fixed sequence → memorization; counterfactual-blind → doesn't react to the agent). This division of labour is a favourite question.
- **ITCH EOF semantics.** Clean `io.EOF` *only* on a message boundary; a partial prefix or truncated body is `io.ErrUnexpectedEOF`. Corruption must not masquerade as a clean end.
- **`PriceToCents` truncates.** `raw / 100` silently drops the sub-cent remainder (150.2549 → 15025). It's integer division, not rounding — and it's intentional because the engine has no sub-cent representation.
- **Unknown ITCH types don't desync the stream.** The 2-byte length prefix lets the parser skip any unmodeled type and stay aligned — no per-type size table needed.
- **Backtest deliberately doesn't import the engine.** It's a standalone float64 harness (Decision 16). Someone expecting it to reuse the matching engine has the architecture wrong.
- **Two different σ's and two different κ's in the backtest.** `Config.Sigma`/`FillKappa` are the *market's* true dynamics; `ASParams.Sigma`/`Kappa` are the *maker's beliefs*. Conflating them defeats the whole mis-calibration test.


---

# Phase 3 — gRPC Bridge & the RL Market Maker

Phase 3 crosses the language boundary. Phases 1–2 built a single-process Go matching engine (skiplist book, actor concurrency, A-S baseline). Phase 3 stands up a **second process** — a Python reinforcement-learning agent (Stable Baselines3 PPO) — and connects it to the Go engine. The engine remains the source of truth: it holds the book, matches orders, and reports fills. The Python side is a *client* that observes market-microstructure state, decides where to quote, and places/cancels orders. Two processes, one shared book state, a wire protocol between them.

The wire was **designed** as gRPC and **runs** as REST. The design rationale (`architectural_decisions.md` Decision 7) is that gRPC gives protobuf codegen (no hand-written serialization bugs), a self-documenting `.proto` schema, server-push streaming for market data, and 100–500µs localhost latency — plenty for an RL loop that steps at 1–10 Hz. The `.proto` contract, a working Go gRPC server (`gateway/grpc_server.go`), and generated stubs (`gateway/pb/`) all exist and build. But the **Python environment talks REST**, not gRPC: generating Python stubs needs `grpcio-tools`, which wasn't installable in the build environment, so `LOBEnv` reuses the already-working REST gateway (`cmd/server`, `:8090`) that was built in an earlier phase. This is the honest state: gRPC is real and callable from Go; the RL training loop rides REST. They are transport-swappable — the env is a thin HTTP client that could become a gRPC client without touching the learning code.

The "wow feature" goal is to show that a learned policy (PPO) can **beat** the classical Avellaneda-Stoikov market maker. As we'll see in the Benchmark and Reward-Shaping sections, the verdict is nuanced and depends on the metric: PPO **dominates the risk-adjusted market-making objective (utility)** — it earns comparable reward while holding ~3× less inventory — but on **raw dollar PnL** the untuned A-S heuristic still wins, because A-S trades aggressively and eats the inventory penalty while PPO learned that, under the original reward, *not trading is optimal*. Closing that PnL gap is the reward-shaping saga, which is the centerpiece of this document.

---

## gRPC Contract (proto)

### Purpose

Define the language-neutral IPC contract between the Go engine and the Python agent: three RPCs (place, cancel, stream) and the message shapes. The `.proto` file *is* the API documentation — both sides generate code from it, so the schema can never silently drift.

### How it works

`proto/lob.proto` declares one service with three methods — two unary, one server-streaming:

```protobuf
service LOBGateway {
  rpc PlaceOrder  (OrderRequest) returns (OrderResponse);
  rpc CancelOrder (CancelRequest) returns (CancelResponse);
  rpc StreamMarket (Empty) returns (stream MarketData);   // server push
}
```

The critical detail is **precision on the wire**. The `OrderRequest.price` and every price in `MarketData` (`spread`, `mid_price`) are `uint64` **fixed-point cents** — `$150.25` travels as `15025`, exactly the engine's internal representation:

```protobuf
message OrderRequest {
  string symbol = 1;
  string side   = 2;   // "buy" | "sell"
  string type   = 3;   // "limit" | "market" | "ioc" | ...
  uint64 price  = 4;   // fixed-point cents ($150.25 -> 15025)
  uint64 quantity = 5;
}
```

So the gRPC path carries cents end-to-end and never touches a float between agent and hot path. (The REST path, by contrast, serves decimal dollars for UI ergonomics — see the next section.) `MarketData` is literally the RL observation vector as a message: `ofi`, `kyle_lambda`, `spread`, `mid_price`, `inventory`, `time_remaining`, plus a `timestamp_ns`. Generation uses `buf` (`buf generate`, output to `gateway/pb`), *not* the C++ `protoc` — see the design note below. Regeneration commands for both toolchains are in `proto/README.md`.

### Design decisions & tradeoffs

- **`buf` instead of C++ `protoc` (Decision 17).** The classic `protoc` compiler needs `apt`/root and wasn't installable. `buf` installs via `go install` (no sudo, bundles its own protobuf compiler); only the two Go plugins (`protoc-gen-go`, `protoc-gen-go-grpc`) need to be on `PATH`. This produced *real* `.go` stubs — the intended gRPC server was written against generated code, not a hand-rolled fallback.
- **gRPC cents vs REST dollars (Decision 18).** Two transports, two deliberately different precision policies. gRPC (agent ↔ engine) keeps `uint64` cents so there is zero float rounding on the latency-sensitive path. REST stays dollars because it also feeds the human dashboard, where dollars are the natural unit. Each transport is fit for its consumer.

### Interview Q&A

**Q: Why is `StreamMarket` a server-streaming RPC and the other two unary?**
Market data is high-frequency and server-driven — the engine pushes a fresh snapshot on a fixed cadence and the agent shouldn't have to poll. Order placement/cancellation is request/response with a definite outcome (order_id, status, fills), which is exactly the unary shape.

**Q: Why send prices as `uint64` on the wire instead of a float `double`?**
Floats are non-associative and platform-dependent — `$150.25 + $0.01` can land on `150.2600000000001`. Financial matching demands deterministic, reproducible arithmetic. Fixed-point cents (`15025`) are exact and match the engine's storage, so there's no rounding step where a float would be converted at the boundary.

---

## Go gRPC Server (+ live OFI/Kyle StreamMarket)

### Purpose

Implement the `LOBGateway` service in Go, backed by the *same* matching engines the REST server uses, and — the part that got finished this session — compute OFI and Kyle's lambda **live** on the stream rather than stubbing them to zero.

### How it works

`GRPCServer` wraps the existing REST `*gateway.Server`, so gRPC and REST share one `map[string]*engine.BookActor` — the same books, no duplicated state:

```go
func NewGRPCServer(srv *Server) *GRPCServer {
    return &GRPCServer{srv: srv, streamPeriod: 100 * time.Millisecond}
}
```

`PlaceOrder` maps the request to an `engine.Order` (price already cents), calls `actor.Submit(order)`, and copies the result's trades into `pb.Fill` entries. `CancelOrder` calls `actor.Cancel(id)`. `StreamMarket` opens a `100ms` ticker and, each tick, sends a freshly built `MarketData` until the client disconnects (`stream.Context().Done()`).

The interesting piece is `marketStream.build()`, which computes microstructure signals live from the engine's own tape and book snapshots:

```go
// Net signed aggressor volume on the tape since the last tick (buy +, sell -).
for _, t := range ms.actor.RecentTrades(200) {
    if t.Timestamp <= ms.lastTs { continue }
    if t.TakerSide == engine.Buy { signedFlow += float64(t.Quantity) } else { signedFlow -= float64(t.Quantity) }
    ...
}
// Kyle lambda: regress mid moves (dollars) on signed order flow.
dMid := (float64(mid) - float64(ms.prevMid)) / 100.0
ms.kyle.Update(dMid, signedFlow)
```

Each stream keeps its own rolling `OFICalculator(5)` and `KyleEstimator(50)` fed by successive snapshots. These calculators live in the gateway, *not* the engine, on purpose: `models` imports `engine`, so putting them in `engine` would create an import cycle. `inventory` and `time_remaining` are left at `0` here because they belong to the RL agent's episode state, not the engine's book. Prices stay in cents throughout.

### Design decisions & tradeoffs

- **Share the REST server's actors, add a new file (Decision 19).** `NewGRPCServer(srv)` reuses the exact actor map and the existing `parseSide`/`parseOrderType` helpers, added as a *new* file in package `gateway` rather than editing working REST code. `PlaceOrder→Submit`, `CancelOrder→Cancel`, `StreamMarket→Snapshot on a ticker`.
- **OFI/Kyle: zero-stub → live.** Initially these were zero-stubbed (Phase 3 blocker #2) because a naive `Snapshot` didn't expose per-level deltas or signed-flow history. The 3.4 note records they are now **live**, computed from `RecentTrades` + snapshot deltas. This never blocked RL training, because the Python env computes its *own* OFI/Kyle client-side — the gRPC stream is a parallel, Go-native observation source.

### Interview Q&A

**Q: Why do OFI/Kyle live in the gateway package and not the engine?**
The `models` package imports `engine` (it needs order/trade types). If the engine imported `models` back to compute these, Go would refuse to compile — an import cycle. The gateway sits above both, so it's the natural place to wire analytics that depend on `models`.

**Q: The gRPC stream reports `inventory=0` and `time_remaining=0`. Is that a bug?**
No — those two fields are *agent-owned* episode state. The engine has no concept of "the RL agent's net position" or "how much of the episode is left"; only the env does. The engine streams the market-observable fields (OFI, Kyle, spread, mid) and the agent fills in its own inventory/clock.

---

## The Gymnasium Environment (LOBEnv)

### Purpose

Wrap the Go engine as a standard `gymnasium.Env` so any RL algorithm (here, SB3 PPO) can `reset()`/`step()` against a live matching engine. This is where the observation space, action space, fill accounting, and reward actually live — the learning contract.

### How it works

`LOBEnv` (`rl/lob_env.py`) is an HTTP client over the REST gateway. Its spaces map directly to the spec:

- **Observation** (`Box`, float32, 6-dim): `[ofi, kyle_lambda, spread, mid_price, inventory, time_remaining]`. Prices are dollars (the gateway round-trips cents for us). `spread`/`mid` are `>= 0`; `time_remaining` is normalized `[0,1]`; OFI/Kyle/inventory are unbounded (`±inf`), inventory signed.
- **Action** (`Box`, float32, 3-dim): `[bid_offset, ask_offset, order_size]`. Post a BUY limit at `mid - bid_offset` and a SELL limit at `mid + ask_offset`, each for `order_size` shares. Offsets are clamped `>= 0` and bounded by `max_offset` (default `1.0`); size is `[1, max_order_size]`.

**reset()** zeroes inventory/cash, fetches the book, and — because a fresh `BookActor` is empty — **seeds liquidity** so there's a two-sided market. `_seed_liquidity()` posts a ladder of ambient GTC limits around a `$100.00` anchor (`_SEED_LEVELS=5` per side, `$0.05` apart, 50 shares each). These ambient quotes are explicitly **not** the agent's inventory — only fills of orders the agent submits in `step()` count.

**step(action)** is the core loop:
1. Refresh mid from the book (reseed if a side ran dry), so offsets anchor to a live price.
2. Quote a BUY at `bid_px = mid - bid_offset` and a SELL at `ask_px = mid + ask_offset`, each nudged to land on its **own unique price level** (never shared with the seed ladder or with each other). Immediate crossing fills come back in the placement response.
3. **Inject noise flow** — one random marketable order (`_inject_noise_flow`) that can cross the top of the book and hit the agent's resting quotes.
4. **Reconcile resting fills** by re-fetching the book and reading remaining volume at the agent's unique prices, then cancel leftovers.
5. Update inventory/cash from the agent's *own* fills, recompute OFI/Kyle, compute reward, advance the clock.

**Fill attribution — the subtle part.** REST reports fills only at *placement* time; there is no per-order status endpoint to poll. So the env attributes *resting* fills geometrically. Because each agent quote sits on a **unique price level** it doesn't share with anyone, the resting fill is exactly what disappeared from that level after the noise order crossed:

```python
remaining = self._price_volume(post, "buy", bid_px)   # volume left at OUR price
filled_resting = max(0, buy_rest - remaining)         # what got hit
...
still = buy_rest - filled_resting
if still > 0: exec_penalty += still                   # unfilled -> execution penalty
self._cancel(buy_oid)                                  # cancel the leftover
```

`buy_cost += bid_px * filled_resting` books the resting maker fill at the agent's own price. Whatever never filled becomes `exec_penalty` (proportional to leftover quantity) and is cancelled so it doesn't linger into the next step.

**Reward** (default form): mark-to-market PnL change minus quadratic inventory risk minus a normalized execution penalty:

```python
pnl = self.cash + self.inventory * self.mid_price      # mark-to-market
delta_pnl = pnl - self.prev_pnl
reward = (delta_pnl
          + self.fill_coef * (buy_filled + sell_filled)   # v2 knob (default 0)
          - self.gamma * inv * inv
          - self.inv_penalty_coef * abs(inv)              # v2 knob (default 0)
          - 0.01 * exec_penalty)
```

OFI is the level-1 Cont-Kukanov-Stoikov formula from consecutive best-bid/ask snapshots; Kyle lambda is a rolling `cov(signed_flow, delta_mid) / var(signed_flow)` over a 50-step window.

### Design decisions & tradeoffs

- **REST transport, not gRPC (Decision 20).** Python gRPC stubs need `grpcio-tools` (unavailable), so `LOBEnv` uses the working REST gateway — the documented fallback. Swappable to gRPC later without touching the learning code.
- **Synthesize liquidity + noise flow (Decision 21).** A standalone engine has *no exogenous order flow*. A purely passive maker would never fill and the RL signal (inventory/PnL/OFI/Kyle) would be degenerate. So the env manufactures a market: an ambient GTC ladder for depth, plus one random marketable order per step to generate fills. Set `noise_flow=False` / `seed_book=False` to disable.
- **Unique-price fill attribution (Decision 22).** With no per-order status endpoint, exact resting-fill measurement requires each quote to be on its own price level: `filled_resting = rested - remaining_after_noise`. Leftovers cancelled and counted as execution penalty each step. This is the clever workaround that makes REST viable for RL.

### Interview Q&A

**Q: How do you attribute a resting fill over REST when there's no per-order status?**
Put each of the agent's two quotes on a price level nobody else uses. Then the volume that vanished from that exact price after the noise order crossed *is* the agent's fill: `filled_resting = rested - remaining`. No status endpoint needed — the book itself is the ledger.

**Q: Why does the env need injected noise flow at all?**
This engine has no external participants generating order flow. Without an aggressor crossing the spread, a passive market maker's resting quotes are never hit — inventory stays 0, PnL stays 0, and there's nothing to learn. The random marketable order per step is the synthetic counterparty that makes the market-making problem non-trivial.

**Q: Why mark inventory to mid instead of only counting realized cash?**
A market maker holding a position has real, unrealized exposure. Marking `inventory * mid` into PnL makes the reward reflect that carried risk immediately, so the agent can't hide a growing directional bet behind "I haven't sold yet."

---

## PPO Training

### Purpose

Train a policy that maps the 6-dim observation to a 3-dim quoting action, optimizing the shaped market-making reward, using a stable on-policy algorithm.

### How it works

`rl/train.py` uses Stable Baselines3 `PPO` with an `MlpPolicy` (a plain multi-layer-perceptron actor-critic over the continuous observation) driving a `Monitor`-wrapped `LOBEnv`:

```python
model = PPO("MlpPolicy", env, verbose=1,
            n_steps=args.episode_steps,   # rollout length == one episode (200)
            batch_size=64, gamma=0.99, gae_lambda=0.95, ent_coef=0.0)
model.learn(total_timesteps=args.timesteps)   # default 50k
model.save("ppo_lob.zip")
```

PPO is **on-policy**: it collects a rollout with the current policy, then improves the policy using PPO's **clipped surrogate objective**, which caps how far each update moves the policy from the one that generated the data — preventing the catastrophic jumps that plague financial RL. Note `gamma=0.99` here is the RL *discount factor* (temporal credit assignment), a different quantity from the env's inventory-penalty `gamma`. The env's reward-shaping knobs (`gamma`, `fill_coef`, `inv_penalty_coef`) are passed through `train.py` **and** `benchmark.py` so training and evaluation share identical reward parameters — a fairness requirement.

### Design decisions & tradeoffs

- **PPO over DQN/SAC (Decision 9).** DQN is value-based and needs *discrete* actions; ours are continuous (offsets, size), so it's out unless you discretize and lose precision. SAC is more sample-efficient and would likely win with tuning, but has far more moving parts (temperature α, twin Q-nets, target nets). For a first RL implementation, PPO's stability beats SAC's peak performance.
- **On-policy has no replay buffer to tune**, and its state distribution is always fresh — valuable in a non-stationary market.
- **`n_envs=1` default.** The gateway is a single shared server; all vec-envs would hit the *same* book. Parallel envs are only safe if you understand the shared-state interference (see Gotchas).

### Interview Q&A

**Q: Why PPO over DQN or SAC here?**
DQN can't do continuous actions without lossy discretization. SAC is stronger but hyperparameter-heavy and easier to destabilize. PPO's clipped objective gives the stability that matters most when a bad update means a large inventory loss, and SB3's implementation is battle-tested, so effort goes into reward/env design rather than the algorithm.

**Q: What does the "clip" in PPO's objective actually do?**
It bounds the ratio between the new and old policy probabilities within `[1-ε, 1+ε]` for each action, so a single update can't move the policy too far from the data-generating policy. That trust-region-like constraint is what keeps training from diverging.

---

## Reward Shaping (the tuning saga)

### Purpose

Close the **raw-PnL gap** to Avellaneda-Stoikov *while keeping* PPO's risk-adjusted (utility) win. PPO wins utility but barely trades — the goal is to make it trade actively (capture spread) while staying near-flat.

### How it works — the diagnosis

The failure is economic, not algorithmic. Under the baseline reward, a fill at `mid - offset` earns `offset * qty` in mark-to-market **once**, but any residual inventory pays `gamma * inv^2` **every step**. With `gamma = 0.1`, a size-20 fill (inventory 20) costs `0.1 * 400 = 40/step` to hold, versus the ~1.0 it earned on the fill. So the *utility-optimal* learned policy is **"quote wide, never get filled."** A-S trades anyway (it's a fixed heuristic that doesn't optimize this reward) and eats the penalty — which is exactly why A-S shows big PnL and PPO shows ~0.

The v2 reward is **parametrized and backward-compatible** (defaults reproduce the original), adding two knobs so trading can be made net-positive utility:

```
reward = delta_pnl
       + fill_coef        * (buy_filled + sell_filled)   # NEW: reward providing liquidity
       - gamma            * inventory^2                    # quadratic risk (gamma tunable)
       - inv_penalty_coef * |inventory|                    # NEW: gentle linear risk
       - 0.01             * exec_penalty
```

Crucially, **raw PnL is reward-independent** — it's realized cash plus inventory-at-mid — so "closing the PnL gap" is measured directly on `pnl`, not on the reward you happened to shape.

### The iterations (actual numbers)

**Baseline (`gamma=0.1`, knobs 0, ~3k steps).** `benchmarks/rl_vs_as.txt`: A-S `mean_pnl=23.54`, `mean|inv|=14.61`; PPO `mean_pnl=0.71`, `mean|inv|=4.58`. PPO learned inventory discipline (~3× less inventory) but captured almost no PnL. On utility PPO wins by roughly 73% in the 3.4 rollout; on raw PnL A-S dominates (~23.5 vs 0.7).

**Iteration 1 (`gamma=0.005`, `fill_coef=0.02`, `inv_penalty_coef=0.05`, 40k steps).** Benchmark on MSFT, 6 episodes: A-S `pnl=19.28`, `util=-301`, `|inv|=15.9`; PPO `pnl=0.26`, `util=-55.5`, `|inv|=5.9`. The **utility win widened to 81.6%** — but the **PnL gap did NOT close** (PPO went *flatter*, not more active). The key insight: under these params, **staying flat is genuinely utility-optimal**. To earn ~19 PnL, PPO would have to hold inventory whose penalty (`gamma*inv^2 + inv_penalty*|inv|`) *exceeds* 19, making the trade net-negative utility — so the policy correctly refuses to trade. `fill_coef=0.02` was far too small to flip that sign.

**Iteration 2 (`gamma=0.0005`, `inv_penalty_coef=0.0`, `fill_coef=0.05`, 50k steps).** The fix is to make trading net-**positive** utility by shrinking the inventory penalty hard so PnL-seeking dominates: drop `gamma` another 10×, kill the linear penalty entirely, raise the fill bonus. The **trade-off is accepted explicitly** — PPO will run *more* inventory, closer to A-S. That is the price of matching PnL.

### Design decisions & tradeoffs

- **Reward = `dPnL - gamma*inv^2 - exec_penalty` (Decision 23).** The `gamma*inv^2` term is meant to dominate as inventory drifts and force the agent flat — that's the market-making-not-speculation constraint. It worked *too* well at `gamma=0.1`.
- **The fundamental tension.** There are two different optima: **utility-optimal = flat** (don't trade, avoid the quadratic penalty) and **PnL-optimal = trade + carry inventory** (capture spread, pay the risk cost). They pull in opposite directions. You cannot maximize both with a single fixed reward unless the fill incentive strictly outweighs the inventory cost per share traded. "Beating A-S" is therefore **metric-dependent**: PPO dominates risk-adjusted utility outright; matching raw PnL requires deliberately loosening the risk terms and accepting more inventory.

### Interview Q&A

**Q: Why is the inventory penalty quadratic (`inv^2`) rather than linear?**
Quadratic makes the marginal cost of inventory *grow* with position size, so small deviations are cheap but large one-sided bets are punished sharply — it mirrors A-S's risk-aversion term and strongly pins the agent toward flat. Linear (`|inv|`) is a gentler, always-on nudge; the v2 reward exposes both so you can tune the shape of the risk aversion.

**Q: PPO "wins" but makes almost no money. How is that a win?**
On the objective it optimizes — episode utility (`sum of dPnL - gamma*inv^2 - exec_penalty`) — PPO scores higher while holding ~3× less inventory. It's a *risk-adjusted* win: comparable reward at far lower directional risk. Raw PnL is a *different* metric that the untuned reward actively discouraged trading under.

**Q: Iteration 1 made the utility win bigger but PnL worse. Why did lowering gamma not help?**
Because lowering `gamma` from 0.1 to 0.005 still left the *total* inventory penalty larger than the PnL a position could earn, so trading remained net-negative utility and the policy stayed flat. The lever isn't just `gamma` — it's whether `fill_coef` (reward for trading) exceeds the per-share inventory cost. Until that sign flips, the utility-optimal policy is to not trade, and PPO faithfully finds it.

---

## Benchmark & Results

### Purpose

Score PPO against Avellaneda-Stoikov head-to-head on the *same* env, same reward, same book — the apples-to-apples comparison that the whole "wow feature" rests on.

### How it works

`rl/benchmark.py` runs an inline pure-Python A-S policy and the loaded PPO model through identical `LOBEnv` rollouts. The A-S policy computes reservation price `r = s - q*gamma*sigma^2*(T-t)` and optimal spread `delta = gamma*sigma^2*(T-t) + (2/gamma)*ln(1+gamma/kappa)`, then returns offsets relative to mid (clamped to action bounds). Both policies are judged on **episode utility = the sum of per-step rewards**:

```python
"utility": float(np.sum(rewards_arr)),   # sum of dPnL - gamma*inv^2 - exec_penalty
```

Utility is the fair objective because it *is* the market-making objective the agent optimizes — A-S does not optimize it, PPO does, so higher utility is a legitimate "better market maker" verdict. The head-to-head prints both policies' utility, PnL, and `|inv|`, then declares the winner on utility and reports the inventory ratio:

```
=> PPO WINS by <diff> utility (<pct>% better), holding <ratio>x less inventory.
```

### Results

From the recorded runs:

- **Baseline (`benchmarks/rl_vs_as.txt`, AAPL, 5×100 steps, PPO 3k):** A-S `mean_pnl=23.54`, `mean|inv|=14.61`; PPO `mean_pnl=0.71`, `mean|inv|=4.58`. PPO learned inventory discipline (~3× lower) at the cost of PnL. The file itself flags the numbers as "illustrative of the pipeline, not a tuned result."
- **Iteration 1 (MSFT, 6 ep, 40k):** A-S `pnl=19.28`, `util=-301`, `|inv|=15.9`; PPO `pnl=0.26`, `util=-55.5`, `|inv|=5.9` — **PPO utility win 81.6%**, PnL gap unclosed.

The verdict: **PPO decisively wins the risk-adjusted objective (utility) and inventory discipline; A-S wins raw PnL.** The end-to-end loop (Gymnasium → REST → Go matching engine, live PPO training, benchmark) is *proven*; the tuned PnL-parity result is the in-progress reward-shaping target (Iteration 2).

---

## Gotchas & things that bite in interviews

- **Benchmark on a different symbol than training to avoid shared-book interference.** The gateway is a *single shared server*: every env instance hits the same `map[string]*BookActor`. Iteration 1 was benchmarked on **MSFT** while other activity touched AAPL, precisely to keep the evaluation book from being contaminated by concurrent order flow on the training symbol. Vec-env parallel training (`n_envs>1`) has the same hazard — all envs share one book.
- **"PPO beats A-S" is metric-dependent, and that subtlety is the whole point.** State it precisely: PPO dominates **utility** (risk-adjusted reward) and holds far less inventory; A-S wins **raw PnL** because it trades through the inventory penalty. Whether the learned agent "won" depends entirely on which objective you name.
- **The utility-optimal policy can be "don't trade."** If the per-step inventory penalty exceeds the PnL a fill can earn, the mathematically correct policy is to quote wide and never fill. This is not a training bug — PPO *correctly* found the reward's optimum. Fixing it is a reward-design problem (make `fill_coef` outweigh per-share inventory cost), not a hyperparameter problem.
- **gRPC needs codegen, and that gated the transport choice.** The `.proto` + Go server are real, but Python stubs need `grpcio-tools` and the RL env therefore runs on REST. Don't claim "the RL agent talks gRPC" — it talks REST; gRPC is built and callable from Go, transport-swappable later.
- **Two different `gamma`s.** The env's inventory-penalty `gamma` (reward shaping) and PPO's discount factor `gamma=0.99` (temporal credit assignment) are unrelated quantities that happen to share a name — don't conflate them.
- **`go.mod`/`go.sum` are gitignored** (pre-existing choice). Harmless in stdlib-only Phases 1–2, but Phase 3 added grpc/protobuf deps, so a fresh clone won't build without them. The docs recommend un-ignoring them.
- **Resting-fill attribution depends on unique price levels.** If the agent's quote ever shared a price with the seed ladder or the other agent quote, the `rested - remaining` subtraction would over/under-count fills. The env enforces distinct, unique cents precisely to keep that ledger exact.


---

# Phase 4 — Infrastructure & Polish

Phase 4 is where the engine stops being a correct toy and starts wearing the clothes real exchanges wear. The three components here are not new matching features — matching is already done and frozen — they are the production-grade *substitutions* and *operational tooling* layered around an untouched hot path. `TickArray` is a drop-in replacement for the price-ladder data structure (the same swap CME Globex, NYSE, and NASDAQ made decades ago: a price-indexed array instead of a tree/skiplist). The `journal` package is an append-only, memory-mapped write-ahead log — the same technique LMAX uses for its entire engine (their Disruptor ring buffer is itself an mmap file). The `dashboard` is a read-only bubbletea TUI that consumes the REST gateway, giving an operator a live view of book depth, spread, mid, and order-flow imbalance without ever touching engine internals.

The unifying theme is **substitution without disturbance**. `TickArray` implements the exact same `PriceLadder` interface as `Skiplist`, so it slots into `OrderBook.BidSide`/`AskSide` with zero changes to matching logic (`NewOrderBookTick` is the only new entry point). The journal is engineered to be owned by a single actor goroutine, so it needs no locks and adds nothing to the concurrency model. The dashboard speaks only HTTP/JSON to the gateway and knows nothing about skiplists, actors, or fixed-point prices. Each piece maps onto a real-exchange technique catalogued in `architectural_decisions.md`'s appendix ("Why We Diverge From Real Exchange Methods"), and — importantly — this doc is honest about where the payoff showed up in benchmarks and where it did *not*.

The interview value of Phase 4 is disproportionate: it is where you demonstrate that you know the difference between a data structure's asymptotic Big-O and its measured constant factors, that you understand OS-level durability primitives (`mmap`, `msync`, torn writes, write ordering), and that you can name precisely which real-exchange tricks Go's runtime *cannot* replicate (core pinning, GC disabling, cache-line padding) and why. The benchmark result below is the centerpiece: it contradicts the plan's own "10–50×" prediction, and being able to explain *why* is worth more than the speedup would have been.

---

## TickArray (price-indexed ladder)

### Purpose

`TickArray` (`engine/tickarray.go`) is an alternative implementation of the `PriceLadder` interface for instruments with a **known, bounded price range and fixed tick size**. Instead of a skiplist's probabilistic sorted structure, every legal price maps directly to an array slot via `index = (price - minPrice) / tickSize`. Point operations (Get/Insert/Delete/Best) become O(1) array indexing instead of O(log N) search, and sweeping levels walks contiguous memory that the CPU prefetcher can predict, rather than chasing scattered heap-allocated skiplist nodes. It is the exact technique CME Globex, NYSE, and NASDAQ run in production.

### How it works

The struct caches a `bestIdx` cursor and an occupancy `count` so the common operations never scan:

```go
type TickArray struct {
	side     Side
	tickSize uint64
	minPrice uint64
	maxPrice uint64
	levels   []*PriceLevel
	count    int // number of occupied (non-nil) slots
	bestIdx  int // cached best index; -1 when empty
}
```

Step by step:

1. **Construction.** `NewTickArray(side, tickSize, minPrice, maxPrice)` allocates `levels` of length `(maxPrice-minPrice)/tickSize + 1` and sets `bestIdx = -1`. It **panics** on `tickSize == 0` or `maxPrice < minPrice` — these are construction-time programmer errors, not runtime conditions.
2. **Tick-aligned validation.** `inRange(price)` rejects prices outside `[minPrice, maxPrice]` *and* prices that don't land exactly on a tick (`(price-minPrice)%tickSize != 0`). Off-tick and out-of-range prices are silent no-ops on Insert/Delete and a clean miss on Get — never a panic.
3. **Insert.** Compute `i = index(price)`; if the slot was empty, bump `count`; store the level. Update `bestIdx` only when the new index is *strictly better* in match order (`isBetter`: lower index for Sell/asks, higher for Buy/bids). This makes the common case — inserting a non-best level — a pure O(1) write with no cursor rescan.
4. **Delete.** Nil the slot, decrement `count`. If `count` hits zero, reset `bestIdx = -1` (O(1) drain-to-empty). Only when you delete the *current best* does it call `scanFrom` to walk outward (in match order) to the next occupied slot. Deleting a non-best level never rescans.
5. **Best / TopN.** `Best()` is a single array read at `bestIdx`. `TopN(n)` walks from `bestIdx` in match-order direction, collecting up to `n` occupied levels.
6. **Drop-in swap.** `var _ PriceLadder = (*TickArray)(nil)` is a compile-time assertion that it satisfies the same interface (`Insert`, `Delete`, `Get`, `Best`, `TopN`) as `Skiplist`. `NewOrderBookTick(symbol, tickSize, minPrice, maxPrice)` builds an `OrderBook` with `TickArray` bid/ask sides. **The matching engine only ever sees `PriceLadder`, so it is untouched** — the test `TestNewOrderBookTick` confirms `addToBook` / `BestAsk` / `BestBid` work identically.

### Complexity & performance

| Operation | TickArray | Skiplist |
|---|---|---|
| Get / Insert / Delete (non-best) | **O(1)** | O(log N) |
| Best | O(1) | O(1) cached |
| Delete-best | O(gap to next level) | O(log N) |
| Sweep k levels | O(k) contiguous | O(k) pointer-chase |

The measured benchmark (`benchmarks/tickarray.txt`, `TopN(100)` over 100 fully-populated contiguous levels, i7-14700HX):

```
BenchmarkTickArraySweep-28    2806712    446.9 ns/op    896 B/op    1 allocs/op
BenchmarkSkiplistSweep-28     3839518    303.8 ns/op      0 B/op    0 allocs/op
```

**Honest finding: the dense sweep did NOT show the 10–50× the plan predicted — the skiplist was ~1.5× *faster* (303.8 vs 446.9 ns/op).** This is the benchmark *shape*, not a bug. A 100%-full, 100-level contiguous book is the skiplist's *best case*: its bottom lane is already a tight linked list touching exactly the same 100 nodes in order, so there's minimal pointer chasing and it does zero allocation. Meanwhile the array pays a per-slot nil-check plus bounds-check on every one of the 100 iterations, and `TopN` allocates its result slice (the 896 B / 1 alloc). The 10–50× claim assumes the array's advantages — which do not appear on a dense book:

- **O(1) point operations.** Get/Insert/Delete-non-best are constant-time index math vs the skiplist's O(log N) search. This is invisible in a pure sweep benchmark that does neither.
- **Sparse books.** Real order books are sparse — liquidity clusters near the mid with gaps. The array skips empty regions by incrementing an integer through cache-contiguous memory; the skiplist must still traverse or search across scattered heap nodes, each a potential ~100-cycle cache miss.
- **Cache-contiguous memory.** Every array slot is one prefetchable stride apart; skiplist nodes are separate heap allocations.

The correct takeaway (and the honest interview answer): keep both. `TickArray` wins on point-operation-heavy and sparse workloads for known instruments; the skiplist stays as the generic default and is actually *better* on the artificial dense-full sweep.

### Design decisions & tradeoffs

From decision 24:

- **`bestIdx` cursor semantics.** `-1` means empty. Insert updates it only on a *strictly better* index (non-best inserts stay O(1)). Delete rescans outward only when the best slot itself empties; the `count` field short-circuits the drain-to-empty case so a fully-emptied ladder resets in O(1) without scanning.
- **Off-tick / out-of-range are silent no-ops.** `inRange` gates everything. An off-tick Insert does nothing, a Get returns `(nil, false)`, a Delete of an absent price is a safe no-op. This keeps callers from having to pre-validate and mirrors how a real exchange would reject an illegal price rather than crash.
- **Constructor panics, not errors.** `tickSize==0` and `maxPrice<minPrice` are programmer mistakes made once at construction, so they panic rather than returning an error that would clutter every call site. Runtime conditions (bad prices) are handled gracefully; construction-time contract violations are loud.
- **Genericity tradeoff.** This is the deliberate divergence noted in the appendix: the default `Skiplist` accepts *any* `uint64` price with no compile-time knowledge of range or tick. `TickArray` trades that genericity for speed and is opt-in per known instrument via `NewOrderBookTick`. The `OrderBook` still defaults to `Skiplist`.

### Interview Q&A

**Q: When is an array better than a skiplist for a book, and when not?**
A: The array wins when (a) you know the price range and tick size at construction, (b) the workload is point-op heavy (frequent inserts/cancels/lookups where O(1) beats O(log N)), or (c) the book is sparse so the array skips gaps through contiguous memory while the skiplist chases scattered pointers. It *loses* on a dense, fully-populated contiguous sweep — there the skiplist's bottom lane is already a compact ordered linked list touching the same nodes with zero allocation, and the array just adds per-slot nil/bounds checks. Our own benchmark proves this: skiplist was 1.5× faster on the dense 100-level sweep.

**Q: The plan promised 10–50× and you got 0.7×. Is that a failure?**
A: No — it's a lesson about matching the benchmark to the claimed advantage. The 10–50× comes from *sparse-book cache behavior* and *O(1) point ops*, neither of which a dense full-book `TopN` exercises. The dense sweep is the skiplist's best case. The honest engineering move was to keep both structures and pick per instrument, not to fake a benchmark that flatters the array.

**Q: How does `bestIdx` stay correct across deletes without a full rescan every time?**
A: Three cases. Deleting a non-best slot leaves `bestIdx` untouched (O(1)). Deleting the last remaining slot resets `bestIdx = -1` via the `count == 0` short-circuit (O(1)). Only deleting the current best triggers `scanFrom`, which walks outward in match-order direction to the nearest occupied slot. The cost of that scan is proportional to the gap, which on a realistic near-mid book is tiny.

---

## mmap Order Journal

### Purpose

The `journal` package (`journal/journal.go`) is an append-only write-ahead log for orders, backed by a **memory-mapped file** instead of a database or buffered file I/O. The engine writes records by copying bytes directly into the mapped region at memory speed; the kernel flushes dirty pages to disk asynchronously (or synchronously on demand via `msync`). This bypasses the user→kernel syscall transition that a `write()` per record would cost on the hot path. It is the same architecture LMAX runs for its entire engine.

### How it works

Record framing, all integers big-endian:

```
[length uint32 BE][crc32 uint32 BE][payload ... length bytes]
```

The `Append` hot path writes the payload and header in a very deliberate order:

```go
off := j.cursor
// Write payload first, then crc, then LENGTH LAST.
copy(j.data[off+headerSize:off+need], payload)
binary.BigEndian.PutUint32(j.data[off+4:off+8], crc32.ChecksumIEEE(payload))
binary.BigEndian.PutUint32(j.data[off:off+4], uint32(len(payload)))
j.cursor = off + need
```

Step by step:

1. **Open.** `syscall.Open` (O_RDWR|O_CREAT), `syscall.Ftruncate` to grow the file to a fixed size (zero-filling new bytes), then `syscall.Mmap(..., PROT_READ|PROT_WRITE, MAP_SHARED)`. The mapping size is fixed for the file's lifetime.
2. **Cursor recovery.** `scanCursor` walks framed records from offset 0 and stops at the first record whose length is 0 (the zeroed mmap tail), whose payload is truncated (`end > n`), or whose CRC fails. That offset is where the next `Append` writes — so re-opening after a crash resumes cleanly past the last *valid* record.
3. **Append.** Guard against closed/empty/oversized payloads and insufficient space (`ErrFull`, leaving the cursor unchanged). Then write payload → crc → **length last**. Advance the cursor. `Append` does *not* force to disk.
4. **Torn-write safety via write ordering.** Because length is written *last*, a crash mid-`Append` leaves `length == 0` at the record start. Recovery reads that as "absent," not as a bogus length that would mis-frame the rest of the file. (Full crash-consistency still needs `msync`; this just eliminates the worst tearing case.)
5. **Replay.** Scans from offset 0 applying the same length==0 / truncation / bad-CRC stopping rules, and returns **copies** of each payload — the underlying bytes live in the mmap region and become invalid after `Close`/`munmap`, so returning slices into the map would be a use-after-free.
6. **Sync / Close.** `Sync` calls `msync` with `MS_SYNC` (blocking) for durability. Because Go's stdlib doesn't export `Msync` on Linux, `msync_linux.go` (a `//go:build linux` file) invokes `syscall.Syscall(syscall.SYS_MSYNC, ptr, len, MS_SYNC)` directly against the slice's backing array — pure stdlib, no new dependencies. `Close` msyncs, `Munmap`s, and closes the fd, and is idempotent.

### Complexity & performance

`Append` is O(payload) memcpy plus two `PutUint32`s and a CRC32 over the payload — no syscall on the write path. The entire durability cost is deferred to `Sync`/`Close`. Compared to `write()`-per-record, mmap eliminates one user→kernel round trip per order on the hot path; the kernel batches page flushes behind the scenes. `Open`/`Replay` are O(bytes-written) linear scans (bounded by the cursor, not the full file, since they stop at the first zero-length frame). Recovery is therefore proportional to how much was actually journaled, not the pre-allocated file size.

### Design decisions & tradeoffs

From decision 25:

- **Length written last (torn-write safety).** The single most important design choice. A half-completed append leaves the length prefix at 0, which recovery treats as end-of-journal rather than reading a garbage length and mis-framing everything after it.
- **Zero-length payloads rejected (`ErrEmptyPayload`).** This was the one real format ambiguity. Because `length == 0` is the truncation/EOF sentinel (the ftruncate-zeroed tail), an empty record would be indistinguishable from unwritten space. So empty payloads simply cannot be encoded.
- **CRC per record.** A flipped payload byte (even with a valid length header) fails `crc32.ChecksumIEEE` and truncates `Replay` at that point — detecting silent corruption, not just torn tails (`TestCrcValidation`).
- **Not goroutine-safe by design.** The `Journal` has no mutex. It is meant to be owned by a single `OrderBook` actor goroutine (the Actor Model), so exactly one goroutine ever writes and no hot-path lock is needed. Adding a mutex would reintroduce the contention the Actor Model exists to eliminate. (Note: it's a standalone, fully tested component and is *not yet* wired into the actor's write path — that hook is a small actor edit.)
- **`syscall` over `golang.org/x/sys`.** `msync` is done via the raw `SYS_MSYNC` syscall in a Linux build-tagged file rather than pulling in `x/sys`, keeping the dependency set to pure stdlib.

### Interview Q&A

**Q: How does mmap beat `write()` for a journal, and what does it risk?**
A: `write()` is a syscall per record — a user→kernel transition costing microseconds on the critical path. mmap makes the file appear as RAM; appending is just a `memcpy` into the mapped region at nanosecond speed, and the kernel flushes dirty pages asynchronously. The *risk* is durability: after `Append` returns, the data is in the page cache, not necessarily on disk. A power loss before the kernel flushes loses those records unless you `msync` (which reintroduces a blocking syscall — so you batch and sync at checkpoints, trading durability granularity for throughput).

**Q: How do you detect a torn record after a crash?**
A: Two mechanisms. First, write ordering: length is written *last*, so a torn append leaves `length == 0` at the record start, and recovery stops there treating it as absent. Second, per-record CRC32: if a record was partially written such that length and crc landed but the payload didn't (or the payload bit-rotted), the checksum won't match and `scanCursor`/`Replay` stop at that frame. Combined, recovery always resumes at the first zero-length, truncated, or bad-CRC frame.

**Q: Why is the journal single-owner instead of mutex-protected?**
A: Because the whole engine is built on the Actor Model — each `OrderBook` is owned by one goroutine that is the only writer. A mutex would add lock acquire/release to every append and reintroduce contention and context-switch risk on the hot path, which is exactly what the Actor Model eliminates. Single-ownership gives lock-free correctness for free; you just have to *enforce* that only the actor touches it.

**Q: Why big-endian framing?**
A: Determinism and portability of the on-disk format — big-endian ("network byte order") makes the journal readable identically regardless of the host's native endianness, so a file written on one machine replays correctly on another. It also matches the NASDAQ ITCH convention used elsewhere in the project.

---

## Terminal Dashboard

### Purpose

`cmd/dashboard/main.go` is a read-only terminal UI (bubbletea) that gives an operator a live view of a symbol's order book: depth ladder, spread, mid, last trade, a client-side order-flow-imbalance (OFI) readout, and a recent-trades count. It **never talks to the engine directly** — it speaks only HTTP/JSON to the REST gateway (default `http://localhost:8090`, override via `LOB_ADDR`), so it's fully decoupled from engine internals and degrades gracefully when the server is down.

### How it works

Classic bubbletea Elm-architecture: a `model` holds state, `Update` folds messages into new state, `View` renders. Polling is driven by a self-rescheduling tick:

```go
func tickCmd() tea.Cmd {
	return tea.Tick(pollEvery, func(time.Time) tea.Msg { return tickMsg{} })
}
```

Step by step:

1. **Init.** `Init` batches `fetchSymbolsCmd` (GET `/api/symbols`) and the first `tickCmd`.
2. **Poll loop.** Every `tickMsg` (500 ms) reschedules itself and issues a `pollCmd`, which GETs `/api/book/<symbol>?depth=10` and best-effort GETs `/api/trades/<symbol>`. A trades failure does *not* blank the book. If no symbols are known yet, the tick retries `fetchSymbolsCmd` instead — covering the "server started after the dashboard" case.
3. **Update.** Message-typed switch: `WindowSizeMsg` resizes, `KeyMsg` handles quit (`q`/`ctrl+c`) and symbol cycling (`←/→` or `n/p`, which calls `resetForSymbol` so OFI/trade stats don't bleed across instruments), `symbolsMsg` refreshes the symbol list preserving the current selection, `pollMsg` updates the book, recomputes OFI, and stamps `updatedAt`.
4. **Client-side OFI.** `updateOFI` implements the Cont et al. level-1 order-flow-imbalance rule from the previous vs current best bid/ask price+volume: `e_bid` and `e_ask` are computed by comparing top-of-book prices, and `ofi += e_bid - e_ask` accumulates cumulatively per symbol. This is done entirely in the client — the engine's fixed-point rule is untouched server-side.
5. **View / graceful states.** `View` renders a title, symbol tabs, and two lipgloss panels (book | stats) side by side, with volume bars scaled to `maxVolume`. Before any successful contact it shows `⏳ waiting for server on <addr>`; if connected but `/api/symbols` is empty it says so; if a poll fails after being ready it keeps the last-known book and shows a `⚠` warning rather than crashing or blanking.

### Complexity & performance

Not on any hot path — it's a 500 ms-cadence read-only observer. Each poll is one or two HTTP round trips with a 2 s client timeout. OFI update is O(1) (top-of-book only). Rendering is O(depth) string building. The design constraint here is *robustness*, not speed: a monitoring tool must never take down or block the thing it monitors, and this one can't — it has no engine handle at all.

### Design decisions & tradeoffs

From decision 26:

- **Display-only float.** The dashboard works in decimal dollars because the gateway already serves dollars, best-first, purely for display. The engine's `uint64` fixed-point rule is *not* violated — the conversion happens at the gateway boundary and the dashboard is a pure consumer. This is the same category as decision 13 (analytics/display may use float; the matching engine never does).
- **Client-side, cumulative OFI.** OFI is computed in the dashboard (Cont L1) and accumulated per symbol, reset on symbol switch via `resetForSymbol` so one instrument's flow doesn't contaminate another's readout.
- **Graceful degradation over crashing.** Every failure mode has a defined UI state (waiting / no-symbols / last-known-book-plus-warning). Trades are best-effort and never blank the book. A late-starting server is handled by retrying symbol fetch on each tick.
- **REST-only decoupling.** No engine imports, no shared state — the dashboard is swappable and can point at any gateway via `LOB_ADDR`.

### Interview Q&A

**Q: Why poll REST every 500 ms instead of streaming?**
A: Simplicity and decoupling for a monitoring tool. A 500 ms cadence is well below human perception limits for a dashboard and imposes trivial load. Streaming (the gRPC `StreamMarket` RPC exists elsewhere in the project) is the right choice for a *trading* client that needs every tick with minimal latency, but for a human-facing operator view, polling is simpler, statelessly recoverable (each poll is independent), and can't back-pressure the engine.

**Q: Why is it safe for the dashboard to use float64 when the engine bans it?**
A: The ban is on float in the *matching engine* — where non-associative, platform-dependent float arithmetic would break determinism and reproducibility of trades. The dashboard neither matches nor prices anything; it only renders numbers the gateway already computed. Display float is inert. The invariant is "no float touches order matching," and it holds.

---

## Real-exchange convergence (and the honest gaps)

Tying back to the appendix in `architectural_decisions.md`, Phase 4 is where our design *converges* with production exchanges — and where it structurally *can't*:

| Real Exchange Method | Our Phase 4 equivalent | Status |
|---|---|---|
| Price-indexed array (CME/NYSE/NASDAQ) | `TickArray` | ✓ Same technique, opt-in per instrument |
| mmap order journal (LMAX) | `journal` package | ✓ Same technique |
| Single-writer, no locks | Actor goroutine owns journal + book | ✓ Same model |
| LMAX Disruptor ring buffer | buffered `chan Cmd` | ~ Same *concept*, worse constants |
| Pre-allocation, GC disabled | `sync.Pool` | ✗ GC still runs |
| Core pinning (`sched_setaffinity`) | `runtime.LockOSThread()` | ✗ Binds to thread, not core |
| Huge pages (2 MB TLB entries) | standard 4 KB pages | ✗ Not configured |
| Cache-line padding (`@Contended`) | none | ✗ Go can't guarantee it |

The honest gaps are **language and hardware constraints, not laziness**:

- **Go can't pin cores.** `runtime.LockOSThread()` binds a goroutine to an OS thread but the scheduler can still migrate that thread across cores. True pinning needs `cgo` + a `sched_setaffinity` syscall.
- **Go can't disable the GC.** LMAX runs its JVM with GC off during trading (pre-allocate everything, never allocate). Go's GC is concurrent and can't be fully disabled; even `sync.Pool` only reduces pressure — the collector still scans the heap and can inject microsecond pauses.
- **Go can't guarantee cache-line padding.** Java has `@Contended`; Go has no equivalent, and manual `_ [56]byte` padding isn't guaranteed to survive the runtime's field layout — so false sharing on hot sequence counters can't be reliably eliminated.

Our `BookActor` + buffered channel is "the Disruptor with training wheels" — the same single-writer/single-reader lock-free *model*, minus the cache-line optimization and with GC overhead. `TickArray` and the mmap journal are the two Phase 4 items that genuinely reach production parity; the Disruptor-class throughput and the hardware tricks (kernel-bypass NICs, huge pages) are out of reach in pure Go without cgo or specific hardware.

---

## Gotchas & things that bite in interviews

- **The 10–50× that wasn't.** If you cite the plan's "10–50× faster sweeps" for `TickArray`, the follow-up is "did you measure it?" — and the truthful answer is the skiplist was *1.5× faster* on the dense benchmark. Know *why*: dense-contiguous is the skiplist's best case (compact bottom lane, zero alloc), and the array's real wins (O(1) point ops, sparse-book cache locality) don't show up in a full `TopN` sweep. Confusing asymptotic Big-O with measured constants is the trap.
- **Length-written-last is load-bearing.** If asked about crash recovery and you describe writing the header first, you've described a format that mis-frames the whole file after a torn write. The length prefix *must* be written last so a partial append reads as `length == 0` (absent).
- **Zero-length payload = EOF sentinel.** `length == 0` is overloaded as "end of journal" (the zeroed mmap tail), which is *why* empty records are rejected outright. Don't propose "just write an empty record as a marker" — it's indistinguishable from unwritten space.
- **Replay must copy.** Returning slices into the mmap region is a use-after-free the moment `Close`/`munmap` runs. `Replay` copies every payload for exactly this reason.
- **mmap durability is asynchronous.** "mmap is fast" is only half the story; after `Append` returns, data is in the page cache, not on disk. Durability requires `msync` (a blocking syscall) — so you don't get both max throughput *and* per-record durability; you batch syncs at checkpoints.
- **`SYS_MSYNC` because stdlib omits it.** Go's `syscall` package doesn't export `Msync` on Linux, hence the raw `syscall.Syscall(SYS_MSYNC, ...)` in a build-tagged file. Be ready to explain the `//go:build linux` tag and why this isn't portable.
- **Single-owner ≠ automatically thread-safe.** The journal has no mutex *by design*, relying on the Actor Model to guarantee one writer. If you wired it into multiple goroutines it would race — the safety is a *contract*, not a lock. (And note it isn't yet wired into the actor path — it's tested and ready, but standalone.)
- **Dashboard float is not a rule violation.** Someone may "catch" the dashboard using `float64` and claim it breaks the no-float rule. It doesn't: the ban is on float in *matching*; the dashboard is a pure display consumer of dollar values the gateway already produced.
- **`LockOSThread` is not core pinning.** The single most common HFT-Go interview misconception. It binds a goroutine to an OS *thread*; the kernel can still migrate that thread across *cores*. Real core pinning needs `sched_setaffinity`.

---

# Appendix — Cross-phase interview cheat-sheet

Rapid-fire answers to the questions this project is designed to provoke. Each links to the
phase section with the full treatment.

### Data structures & the engine

- **Why a skiplist and not a red-black tree?** Concurrency + simplicity. RB-tree rebalancing
  touches O(log N) nodes atomically (no practical lock-free version); a skiplist needs only
  local pointer swaps, its bottom lane is a cache-friendly sorted list for sweeps, and it's
  ~150 lines with no rotation/colour bugs. `Best()` is O(1) (head of the bottom lane).
- **Why a DLL + HashMap per price level?** O(1) FIFO enqueue/dequeue for price-time priority
  **and** O(1) cancel-by-ID (map → node → splice). Ring buffers overflow; tombstoned slices leak.
- **What are the two meanings of "level"?** (1) skiplist *height* (express-lane count, `maxLevel=16`,
  p=0.5); (2) `PriceLevel` — the FIFO order queue at one price. Unrelated. Conflating them is the classic trap.
- **Where does price improvement go?** To the **taker**. Trades execute at the **resting (maker)**
  price, so a buy @102 hitting a resting sell @98 trades at 98.

### Concurrency

- **Why the Actor model over mutexes?** One goroutine owns the book, so the hot path has **zero
  locks and zero contention-driven context switches**. Orders/commands arrive on a buffered
  channel (backpressure built in). Reads (snapshot/depth) are made race-free by marshalling a
  **closure onto the same channel**, so they run on the owning goroutine — no shared-memory read.
- **Why not the LMAX Disruptor?** Same single-writer concept, but Go can't pin cores, disable the
  GC, or guarantee cache-line padding like the JVM — so we use a buffered channel (the "Disruptor
  with training wheels") and note the gap honestly.

### Numerics

- **Why uint64 fixed-point?** Float arithmetic is non-associative/platform-dependent; `a == b`
  on prices must be deterministic. Integers give exact, reproducible, faster comparisons.
- **Where is float64 allowed?** Analytics only (volatility, OFI, Kyle, A-S, backtest, dashboard
  display) — never on the engine's order/price path.

### Persistence & allocation

- **How does mmap beat write() for a journal?** No user→kernel copy per write: the CPU writes to a
  mapped region at memory speed (~10–50 ns) and the kernel flushes pages async. Risk: a kernel
  panic can lose the last unsynced pages; `msync(MS_SYNC)` forces durability at ~fsync cost.
- **How do you detect a torn record after a crash?** `[len][crc32][payload]` with **length written
  last**; recovery scans to the first zero-length / truncated / bad-CRC frame. Zero-length is the
  EOF sentinel (so empty payloads are rejected).
- **Why sync.Pool and why zero-on-Put?** Reuse `*Order`/`*Trade` to avoid per-order heap allocs and
  GC STW pauses. Zero on Put so a previous order's fields never leak into the next use.

### Quant models

- **Why widen the A-S spread with volatility?** The `γσ²(T−t)` term: more uncertainty ⇒ demand more
  edge to compensate for adverse moves. The reservation price `r = s − qγσ²(T−t)` skews quotes away
  from inventory (long ⇒ quote lower to sell).
- **What does a high Kyle λ mean?** Strong price impact per unit signed flow ⇒ informed/adverse-selection
  regime ⇒ a maker should widen. Estimated as the OLS slope `cov(x,y)/var(x)`.
- **Why Hawkes over Poisson for order flow?** Real arrivals **cluster** (self-exciting); Poisson is
  memoryless and trains agents that break under bursts. Hawkes `λ(t)=μ+Σα e^{−β(t−tᵢ)}` (stationary
  when α<β), simulated by Ogata thinning.

### RL

- **Why PPO over DQN/SAC?** Continuous action space rules out DQN; PPO's clipped objective gives
  stability (a bad update = a big inventory loss), and SB3's implementation is battle-tested vs SAC's
  extra hyperparameters.
- **Why is the inventory penalty quadratic?** `−γ·inv²` mirrors A-S risk aversion and punishes large
  positions super-linearly, forcing the agent to market-make (stay flat) rather than speculate.
- **Did the RL agent beat A-S?** On the **risk-adjusted objective (utility)**, decisively (73–91%),
  with far less inventory. On **raw gross PnL**, no — and that's structural, not a reward-tuning miss:
  A-S captures gross spread via aggressive fixed-size two-sided quoting that a risk-aware passive maker
  won't match without env/action-space changes. Metric choice *is* the answer.

### Phase 4 / systems

- **When is an array ladder better than a skiplist?** Sparse books and O(1) point ops (Get/Insert/
  Delete/Best) + cache-contiguous sweeps. On a **dense, fully-contiguous** book our benchmark showed
  the skiplist ~1.5× faster — that's the skiplist's best case, and an honest result to report.
- **Why is the journal single-owner instead of mutex-protected?** It's owned by the book's actor
  goroutine, consistent with "no mutex in the hot path" — locking would reintroduce the contention the
  Actor model exists to remove.

---

*Generated per phase by dedicated agents reading the live source, then assembled. For the running
decision log with all tradeoffs and the RL tuning iterations, see `decisions_made.md`.*
