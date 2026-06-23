# Workflow: Phase 1 — Core Matching Engine

**Generated:** 2026-08-14 · **Updated:** 2026-08-14 (re-synced to current CLAUDE.md)
**Scope:** Phase 1 (Steps 1.1 → 1.7) of the LOB build plan
**Output:** Implementation plan only. Execute later via `/sc:implement`.

> **Sync note.** CLAUDE.md was edited: the *Communication Style (caveman)*, *Git Protocol*,
> *Teaching Protocol*, and *Rules of Engagement / READING_MAP gate* sections were removed.
> This workflow now derives gates only from what remains in CLAUDE.md. Teaching-loop and
> per-step commit reminders are retained below as **optional** (they still live in saved
> user preferences) — promote them back to hard gates only if you re-add them to CLAUDE.md.

---

## Governing Constraints (current CLAUDE.md — Hard Rules + inline checkpoints)

Every step inherits these. Not optional, not restated per step.

1. **`uint64` fixed-point prices only.** Never `float64` anywhere in the engine ($150.25 = 15025).
2. **No `sync.Mutex` in the matching hot path.**
3. **No shared state across symbol order books.**
4. **Actor model, not goroutine-per-order** (one goroutine per OrderBook).
5. **`sync.Pool` for `*Order` and `*Trade`** to defeat the GC.
6. **`go test -race`** before any concurrent component is called done.
7. **Table-driven tests must pass** before advancing to the next step.
8. **Benchmark efficiency-sensitive code; log run times to a file** for perf auditing. `RunParallel` where concurrency matters.
9. **Context7 for current docs** before using any external library.
10. **LEARNING CHECKPOINT** items are still embedded inline in Steps 1.1/1.2/1.3/1.7 — study the named resource before that step's code.

**Optional (from saved preferences, no longer in CLAUDE.md):**
- *Teaching loop* — state function purpose, user writes it, AI reviews/fixes in place.
- *Atomic commit per step* — one commit, only that step's files.
- *Caveman comms style.*

---

## State Assessment (where we are now)

| Step | Component | File | Status |
|---|---|---|---|
| 1.1 | Order struct | `engine/order.go` | ✅ committed (`e7f4302`) |
| 1.2 | PriceLevel DLL | `engine/pricelevel.go` | ✅ committed (`76fc61b`), local edits pending |
| 1.3 | Skiplist | `engine/skiplist.go` | 🔨 in progress (untracked) |
| 1.4 | OrderBook | `engine/orderbook.go` | ⬜ not started |
| 1.5 | Matching | `engine/matching.go` | ⬜ not started |
| 1.6 | Object pooling | `engine/pool.go` | ⬜ not started |
| 1.7 | Actor wrapper | `engine/actor.go` | ⬜ not started |

**Entry point for execution: finish Step 1.3.**

---

## Dependency Graph

```
1.1 Order ──┬──> 1.2 PriceLevel ──> 1.3 Skiplist ──> 1.4 OrderBook ──> 1.5 Matching ──> 1.7 Actor
            │                                              │                  │
            └──────────────────────────────────────────────┴──> 1.6 Pool ────┘
```

- 1.4 needs 1.2 (holds PriceLevels) + 1.3 (bid/ask ladders).
- 1.5 needs 1.4 (reads/writes both sides).
- 1.6 (Pool) integrates into 1.5's hot path — sequence after 1.5 correctness is proven, then wire pooling in.
- 1.7 wraps a complete 1.5 engine. Last.
- Steps are sequential. Parallelism lives only *inside* a step (write tests alongside implementation).

---

## Step 1.3 — Skiplist  `engine/skiplist.go`  (RESUME HERE)

**Goal:** Sorted `uint64 price → *PriceLevel`. Implements `PriceLadder`. maxLevel=16, p=0.5. Bid `Best()`=highest, Ask `Best()`=lowest.

**LEARNING CHECKPOINT:** Pugh 1990 "Skip Lists" (first 3 pages).

**Functions:**
1. `skiplistNode` struct — `price`, `pl *PriceLevel`, `forward []*skiplistNode`.
2. `Skiplist` struct — `head`, `height`, `side Side`, `best *skiplistNode`.
3. `NewSkiplist(side Side) *Skiplist`.
4. `randomLevel() int` — geometric, capped at maxLevel. **Fixed seed in tests** for determinism.
5. `findPredecessors(price) [maxLevel]*skiplistNode` — top-down walk; side-aware ordering (Ask: `next < price`; Bid: `next > price`). Stack array, not `make`.
6. `Insert(price) *PriceLevel` — splice up to randomLevel; update `best` if new extreme.
7. `Delete(price)` — rewire predecessors; update `best` if extreme removed.
8. `Get(price) *PriceLevel` — point lookup.
9. `Best() *PriceLevel` — O(1) cached.
10. Interface assertion: `var _ PriceLadder = (*Skiplist)(nil)`.

**`PriceLadder` interface** (define here or `orderbook.go`; referenced by Skiplist + future TickArray): `Insert`, `Delete`, `Get`, `Best`, iterate-top-N.

**Tests (`engine/skiplist_test.go`, table-driven):**
- Insert ascending / descending / random → base level `forward[0]` fully sorted.
- Bid `Best()` = max; Ask `Best()` = min.
- Delete extreme updates `best`; delete middle preserves order.
- Delete non-existent = no-op. `Get` hit / miss.
- Duplicate price insert returns existing level (no dup node).
- Determinism: fixed seed → reproducible structure.

**Benchmark:** `BenchmarkInsert`, `BenchmarkBestSweep` (walk top-N). Log to `benchmarks/skiplist.txt`.

**Gate to advance:** all tests green, benchmark logged.
**(optional) commit:** `git add engine/skiplist.go engine/skiplist_test.go && git commit -m 'step 1.3: skiplist price ladder'`

---

## Step 1.4 — OrderBook  `engine/orderbook.go`

**Goal:** Container holding both ladders + global cancel index.

**Fields:** `BidSide PriceLadder`, `AskSide PriceLadder` (interface-typed for Step 4.0 swap), `OrderIndex map[uint64]*Order`.

**Functions:**
1. `NewOrderBook() *OrderBook`.
2. `BestBid() (price, ok)` / `BestAsk() (price, ok)`.
3. `Spread() (uint64, ok)` — ask − bid; guard empty side.
4. `Depth(n int)` — top-N snapshot both sides.
5. `addToBook(*Order)` — insert-or-append into correct ladder + register in `OrderIndex`.
6. `removeFromBook(orderID)` — O(1) via index → PriceLevel cancel → drop empty level.

**Tests (table-driven):**
- Empty book: `BestBid/BestAsk` return `ok=false`.
- Add bids/asks → best reflects extremes.
- `Spread` correct; empty-side guarded.
- `Depth(n)` ≤ n levels, correct order + volumes.
- Cancel by ID removes order, empties level, drops level from ladder.

**Gate:** tests green.
**(optional) commit:** `git add engine/orderbook.go engine/orderbook_test.go && git commit -m 'step 1.4: orderbook container'`

---

## Step 1.5 — Matching Logic  `engine/matching.go`  ⚠️ CRITICAL

**Goal:** Price-time priority matching. Heart of the engine.

**Functions:**
1. `Match(*Order) []*Trade` — cross incoming against opposite side while prices cross and qty remains.
2. `crosses(incoming, resting) bool` — side-aware (buy: `bid >= ask`; sell: `ask <= bid`).
3. `executeAt(level, incoming) []*Trade` — FIFO drain within a PriceLevel; **trade price = resting (maker) price** (improvement goes to taker).
4. Residual: unfilled Limit → rest in book; Market/IOC → cancel remainder; FOK → all-or-nothing pre-check.

**MUST-PASS tests (CLAUDE.md, table-driven):**
- **T1 No match:** sell @101 → rests.
- **T2 Full:** sell @101 + buy @101 → both gone.
- **T3 Partial:** sell 100@101 + buy 60@101 → 40 remain.
- **T4 Price improvement:** sell @98 + buy @102 → trade at **98**.
- **T5 Price-time:** Alice sell100@101, Bob sell50@102, Carol sell100@101, Dave buy200 mkt → Dave fills 100 Alice + 100 Carol, Bob untouched.
- **T6 Multi-level sweep.**

**PHASE 1 COMPLETION TEST** (must pass, zero race conditions):
> Alice sell100@101, Bob sell50@102, Carol sell100@101, Dave buy200 mkt → Dave buys 100 Alice + 100 Carol, fully filled, Bob untouched. Final book: one ask level (Bob 50@102), bid side empty.

**Benchmark:** `BenchmarkMatch` single + multi-level sweep. Log to `benchmarks/matching.txt`.

**Gate:** all 6 + completion test green.
**(optional) commit:** `git add engine/matching.go engine/matching_test.go && git commit -m 'step 1.5: price-time matching'`

---

## Step 1.6 — Object Pooling  `engine/pool.go`

**Goal:** `sync.Pool` for `*Order`/`*Trade`. Kill GC pressure on the hot path.

**Functions:**
1. `OrderPool` / `TradePool` — `sync.Pool` with `New`.
2. `GetOrder()` / `PutOrder(*Order)` — **zero-on-Put** (`*o = Order{}`) to prevent data leak between reuse.
3. `GetTrade()` / `PutTrade(*Trade)`.
4. Wire `GetOrder`/`GetTrade` into the matching path; `Put` on fill/cancel completion.

**Tests:**
- Put→Get returns zeroed struct (no stale fields).
- Reuse cycle: N Get/Put loops, no data bleed.

**Verification (Hard Rule + CLAUDE.md `pprof`):**
```
go test -bench=. -benchmem ./engine/...
# before pool: high allocs/op ; after pool: near-zero allocs/op
```
Log before/after allocs to `benchmarks/pool.txt`. `pprof` heap diff to confirm GC pressure drop.

**Gate:** allocs/op near-zero, no data-bleed failures.
**(optional) commit:** `git add engine/pool.go engine/pool_test.go && git commit -m 'step 1.6: sync.Pool for order/trade'`

---

## Step 1.7 — Actor Model Wrapper  `engine/actor.go`  ⚠️ CONCURRENCY

**Goal:** `BookActor` owns exactly one `OrderBook`. Single goroutine, no locks in hot path.

**LEARNING CHECKPOINT:** Cox-Buday "Concurrency in Go" ch 1–4 (channels vs locks).

**Functions:**
1. `BookActor` struct — `book *OrderBook`, `orderCh chan *Order` (size 10000), reply mechanism.
2. `NewBookActor() *BookActor`.
3. `Run()` — single goroutine: `for order := range orderCh { match; reply }`. **Only this goroutine touches the book.**
4. `Submit(*Order)` — external send onto channel; backpressure when full.
5. `Stop()` — clean channel close + drain.

**Tests:**
- Serial submit → correct matches via actor.
- Concurrent submit from N goroutines → deterministic final book state, no lost orders.
- Channel-full backpressure (sender blocks, no drop).
- **`go test -race ./engine/...` — MUST be clean.** Non-negotiable.

**Benchmark:** `BenchmarkActorThroughput` + **`RunParallel`** (multi-producer submit). Log to `benchmarks/actor.txt`.

**Gate:** `-race` clean, throughput logged.
**(optional) commit:** `git add engine/actor.go engine/actor_test.go && git commit -m 'step 1.7: actor model wrapper'`

---

## Phase 1 Exit Criteria (all must hold)

- [ ] Steps 1.3–1.7 complete.
- [ ] All 6 matching tests + Phase 1 completion test green.
- [ ] `go test -race ./engine/...` clean.
- [ ] Benchmarks logged: `skiplist.txt`, `matching.txt`, `pool.txt`, `actor.txt`.
- [ ] Zero `float64` in engine. Zero `sync.Mutex` in hot path. Actor model confirmed. No cross-symbol shared state.
- [ ] Pool shows near-zero allocs/op in hot path.

---

## Deferred (logged here so they don't get lost — NOT Phase 1)

- **GC pointer-scan jitter fix** → Phase 4: replace `*Order`/`*listNode`/`*PriceLevel` pointers with `uint32` indices into flat pointer-free arrays. GC skips scanning. Same idea as TickArray. Benchmark-gated.
- **RL latency-awareness** → Phase 3: add `staleness_ns`, `queue_depth`, `inventory_in_flight` to state space; simulate gRPC delay in training. Not an engine concern.

---

## Next Action

Execute Step 1.3 via `/sc:implement`. First: study the skiplist LEARNING CHECKPOINT (Pugh 1990, first 3 pages), then write `engine/skiplist.go`.
