# Decisions Made (autonomous build log)

Decisions taken while building Phase 1 without stopping to ask. Each lists the options,
tradeoffs, and what I chose + why. Review at leisure; tell me which to revisit.

---

## 1. UI ↔ engine transport: REST HTTP gateway (not gRPC yet)
- **Options:** (a) REST/JSON HTTP server now; (b) jump straight to the Phase 3 gRPC gateway; (c) WebSocket streaming.
- **Tradeoffs:** gRPC is the planned Phase 3 bridge but needs protoc codegen + a Python/JS client; overkill just to click buttons in a React dev UI. WebSocket is nicer for live push but more moving parts.
- **Chosen:** (a) plain `net/http` JSON gateway with 1s polling from the UI. Fast to build, trivial for React `fetch`. gRPC still happens in Phase 3 for the RL agent — this REST layer is additive, not a replacement.

## 2. Price at the API boundary: decimal dollars in JSON, uint64 cents inside
- **Options:** (a) JSON carries dollar floats (150.25), gateway converts to fixed-point 15025; (b) JSON carries integer cents.
- **Tradeoffs:** floats in JSON are ergonomic for the UI but reintroduce float rounding at the edge; integer cents is stricter but clunky in the UI.
- **Chosen:** (a). Conversion `uint64(math.Round(dollars*100))` happens once at the gateway; the **engine stays pure uint64**. Float never enters the engine, honoring the hard rule. Rounding risk is confined to the display boundary.

## 3. sync.Pool lifecycle: Get on the hot path, but Trades/resting Orders are not Put back
- **Options:** (a) strict pooling — Put every Order/Trade when done; (b) pool on Get, retain returned objects (trades in history, resting orders in book), never Put.
- **Tradeoffs:** strict pooling maximises reuse but Trades are handed to the caller and kept in the in-memory history → Put would alias live memory (use-after-free style bug). Resting orders live in the book until filled/cancelled.
- **Chosen:** (b) for now. `GetTrade`/`GetOrder` satisfy the "use sync.Pool" rule; objects that escape (trades, resting orders) are simply not returned. **This means the pool is under-utilised** — a Phase 4 refactor (flat index-based arena, see workflow deferred notes) is the real fix. Filled/cancelled orders could be Put back later.

## 4. Iceberg orders treated as plain Limit (for now)
- **Options:** (a) implement visible/reserve replenish logic; (b) treat as Limit.
- **Tradeoffs:** Iceberg is listed in the OrderType enum but is NOT in the Phase 1 required tests. Full iceberg needs peak-replenish on fill.
- **Chosen:** (b). Iceberg rests like a Limit. Flagged for a later step. PostOnly IS implemented (reject on cross).

## 5. Snapshot / RecentTrades run on the actor goroutine
- **Options:** (a) read book state directly from the caller goroutine; (b) marshal a closure onto the command channel so it executes on the owning goroutine.
- **Tradeoffs:** (a) is racy — violates the "only one goroutine touches the book" rule and would fail `-race`. (b) costs one channel round-trip per read.
- **Chosen:** (b). Correctness > a few hundred ns. Reads serialise behind order flow (head-of-line), acceptable at our scale.

## 6. Order ID assignment in the actor (local counter)
- **Options:** (a) `a.nextID++` inside the single actor goroutine; (b) global `atomic.Uint64`.
- **Chosen:** (a). Only one goroutine mutates it, so no atomic needed. IDs are per-symbol, monotonic. If a global unique ID space is ever required, switch to atomic.

## 7. command as `func()` closure vs typed struct
- **Chosen:** closure. One `command{fn func()}` type handles place/cancel/snapshot/trades uniformly and is trivially extensible. Slight allocation per command (closure) — acceptable; revisit if it shows up in profiles.

## 8. Market/IOC/FOK remainder → status "cancelled"; PostOnly/FOK-kill → "rejected"
- Market or IOC that can't fully fill: the unfilled remainder is dropped, reported as `cancelled`.
- PostOnly that would cross, or FOK that can't fully fill: nothing happens, reported as `rejected`.
- Rationale: gives the UI a clear, distinct signal per outcome.

## 9. Trade history: in-memory ring, cap 1000, no persistence
- **Chosen:** actor keeps the last 1000 trades in a slice for the `/api/trades` endpoint. No disk journal yet — mmap persistence is Phase 4.1. Restart loses history.

## 10. Symbols: hardcoded list
- **Chosen:** AAPL, MSFT, GOOG, TSLA, AMZN, each its own `BookActor`. No dynamic listing/registry. Add a create-symbol endpoint later if needed.

## 11. randomLevel uses the global math/rand/v2 (non-deterministic)
- **Options:** (a) global RNG; (b) injectable seeded source per Skiplist.
- **Tradeoffs:** global is simplest but makes skiplist structure non-reproducible across runs (fine functionally, annoying for a structural test). CLAUDE.md suggested a fixed seed in tests.
- **Chosen:** (a) for now. Tests assert on *ordering/behaviour*, not exact node heights, so determinism isn't required for correctness. If a structural test needs it, add a seeded `rand.Source` to the Skiplist struct.

## 12. Spread on a crossed book returns 0 (not negative)
- uint64 can't hold negatives; a crossed book (bid ≥ ask) returns `(0, true)`. Callers can detect crossing via BestBid ≥ BestAsk if needed.

---

# PHASE 1 COMPLETE (2026-08-14)

Engine (skiplist/matching/pool/actor) + HTTP gateway + React UI + 35 tests (race-clean) + benchmarks. All committed on branch `dev`.

Server port moved to **8090** (env `PORT` overrides); 8080 is held by the dual-graph MCP server on this machine. Vite proxy repointed to 8090.

---

# PHASE 2 DECISIONS (in progress)

## 13. Math models use float64 (analytics), NOT a violation of the price rule
- The "never float64" hard rule governs the **matching engine price path**. Volatility, OFI, Kyle λ, and Avellaneda-Stoikov are statistical/analytics models that inherently need real-valued math. uint64 prices are converted to float64 dollars at the model boundary. The engine itself never sees a float.
