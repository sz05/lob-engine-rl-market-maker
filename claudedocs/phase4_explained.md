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
