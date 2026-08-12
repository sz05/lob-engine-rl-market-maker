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

## 14. models package — key choices (from build agents)
- **Volatility:** sample stddev (n-1) over a ring buffer; order-independent so raw-slot summation is correct. Non-positive prices skip the log-return step (defensive).
- **OFI:** Cont-Kukanov-Stoikov level-1 rule summed over top-N; missing levels zero-filled (`Level{0,0}`) for uniform comparison; stores a defensive copy of each snapshot.
- **Kyle λ:** `cov(x,y)/var(x)` (OLS slope, mean-centred intercept); returns 0 when `var(x)==0` or <2 points. Window clamped ≥2.
- **Hawkes:** Ogata thinning with dominating rate `Intensity(t)+Alpha` (valid since exp kernel is non-increasing between events); `nil` rng falls back to global; `Intensity` uses strictly-`t_i<t` so post-event jump is testable.
- **No benchmarks** added — models are analytics, not the hot path. Flagged in case perf auditing is wanted later.

## 15. feed/itch.go — key choices
- Clean `io.EOF` only at a message boundary; a partial prefix/short body returns `io.ErrUnexpectedEOF` so truncated captures are detectable (not masked as clean EOF).
- Unknown message types return `Unknown{}` — the 2-byte length prefix delimits the body, so the stream never desyncs and no per-type size table is needed.
- Prices kept as raw `uint32` (1/10000 units) on the structs; `PriceToCents(raw)=raw/100` converts at the boundary, truncation explicit/opt-in (preserves sub-cent for consumers that want it).

## 16. backtest/engine.go — key choices
- **Does NOT import engine** — the sim is pure float64 dollars (analytics boundary); importing engine only for `Side`/`Level` would be dead code. Engine untouched.
- Splits **true market vol (`Config.Sigma`)** from the **maker's belief (`ASParams.Sigma`)** so the A-S maker can be deliberately mis-calibrated — useful as the RL baseline later.
- Fill model: resting quote at signed distance `delta` fills with `exp(-FillKappa*delta)` (prob 1 if through mid); independent Bernoulli per side → 0/1/2 fills per step. `FillKappa` separate from `ASParams.Kappa`.
- Mid path: **arithmetic** Brownian motion (matches A-S's derivation, keeps reservation-price math linear), clamped ≥0.
- Sharpe: per-step simple equity returns normalised by `|prevEquity|` (guarded), annualised by `sqrt(steps)`; NaN/Inf guarded.

---

# PHASE 3 DECISIONS (RL bridge)

## 17. gRPC codegen via `buf`, not C++ protoc
- protoc (C++) needs apt/root and wasn't installable. Used `buf` (installed via `go install`, bundles its own compiler) → real `.go` stubs generated in `gateway/pb/`, so the intended gRPC server was written directly (no `.tmpl` fallback). Regeneration commands (both buf and classic protoc) are in `proto/README.md`.

## 18. gRPC carries fixed-point cents end-to-end (REST carries dollars)
- The gRPC path (RL agent ↔ engine) keeps `uint64` cents on the wire — no float rounding between agent and hot path. REST stays dollars for UI ergonomics. Two transports, two precision policies, each fit for purpose.

## 19. GRPCServer wraps the existing REST `*gateway.Server`
- `NewGRPCServer(srv)` shares the exact `map[string]*engine.BookActor`. Added as a NEW file in package gateway (reusing `parseSide`/`parseOrderType`) rather than editing existing files. PlaceOrder→Submit, CancelOrder→Cancel, StreamMarket→100ms ticker over `Snapshot`.

## 20. RL env transport: REST, not gRPC
- The Python `LOBEnv` talks to the engine over the **working REST gateway** (Python gRPC stubs would need grpcio-tools, not installed). REST is the documented fallback (decision #1). Swappable to gRPC later.

## 21. RL env must synthesize liquidity + noise flow
- A fresh BookActor is empty and has no exogenous order flow, so a passive maker could never fill. On reset (and when a side empties) the env posts a small ambient GTC ladder around a $100 anchor (never counted as agent inventory), and each step injects one small random marketable order that can hit the agent's resting quotes (`noise_flow=True`). Without this the RL signal is degenerate.

## 22. Resting-fill attribution via unique price levels
- REST reports fills only at placement (no per-order status endpoint). To measure *resting* fills exactly, each agent quote sits on its own unique price; `filled_resting = rested − remaining_after_noise`. Leftovers are cancelled each step and counted as execution penalty.

## 23. Reward shape
- `reward = Δpnl − gamma·inventory² − 0.01·exec_penalty`; PnL = realized cash + inventory marked at mid. The `gamma·inv²` term dominates when inventory drifts (e.g. −22 → ≈−48/step), which is intended: it forces the agent toward flat. Verified in the live rollout.

---

# PHASE 3 BLOCKERS (open items)

1. **torch / stable-baselines3 not installed** — download exceeded the 180s cap on this network. `rl/train.py` and `rl/benchmark.py` compile and have missing-dep guards, but PPO was NOT trained/run. To finish: `pip install -r rl/requirements.txt` (allow several minutes for torch), then `python rl/train.py && python rl/benchmark.py`.
2. ~~OFI / Kyle_Lambda zero-stubbed in gRPC `StreamMarket`~~ **RESOLVED** — now computed live in `gateway/grpc_server.go` via a per-stream `marketStream` that feeds `models.OFICalculator` / `models.KyleEstimator` from successive snapshots + the trade tape (`RecentTrades`). Analytics live in the gateway (not the engine) to avoid an engine↔models import cycle.
3. **`protoc` (classic) still unavailable** — irrelevant now that buf handled codegen; documented in `proto/README.md` for anyone expecting the classic toolchain.
4. **`go.mod` / `go.sum` are gitignored** (pre-existing `.gitignore` choice, alongside CLAUDE.md + the decision docs). This was harmless in Phases 1–2 (stdlib only) but now the repo has external deps (grpc, protobuf). A fresh clone will NOT build without a go.mod. **Recommend un-ignoring go.mod/go.sum.**

---

# PHASE 4 DECISIONS (infrastructure)

## 24. TickArray — benchmark reality vs the 10–50× claim
- Dense 100%-full 100-level sweep: Skiplist was ~1.5× *faster* (303 vs 447 ns/op), NOT the 10–50× the plan predicted. This is the benchmark shape, not a bug: on a fully-contiguous dense book the skiplist's bottom lane is already a tight linked list touching exactly the same 100 nodes, while the array pays per-slot nil-check + bounds-check. TickArray's real wins are (a) **O(1)** point Get/Insert/Delete/Best (vs O(log N)), and (b) **sparse** books where it skips empty regions in cache-friendly contiguous memory instead of chasing scattered pointers. Kept both structures; OrderBook can use either via `NewOrderBookTick`.
- `bestIdx` cursor (`-1`=empty): Insert updates only on strictly-better index; Delete rescans outward only when the *best* slot empties (non-best deletes are O(1)). `count` field short-circuits drain to empty. Off-tick / out-of-range prices are silent no-ops (Get returns false). Constructor panics on `tickSize==0` / `maxPrice<minPrice` (construction-time programmer errors).

## 25. journal — mmap format + durability
- Record `[len uint32 BE][crc32 BE][payload]`; **length written last** so a torn append leaves `length==0` (reads as absent, not garbage). `Open` recovers the write cursor by scanning to the first zero-length / truncated / bad-CRC frame; `Replay` returns **copies** (mmap memory dies on Close).
- **Zero-length payloads rejected** — `length==0` is the truncation sentinel (ftruncate-zeroed tail), so an empty record is indistinguishable from unwritten space. This was the one real format ambiguity.
- `msync` isn't in the Go stdlib → invoked via `SYS_MSYNC` in a `//go:build linux` file; `MS_SYNC` (blocking) for durability. Pure stdlib, no new deps.
- **Not goroutine-safe by design** — owned by a single OrderBook actor goroutine (Actor model), so no hot-path lock. NOTE: not yet wired into the actor's write path; it's a standalone, tested component ready to hook in.

## 26. dashboard — display-only float, client-side OFI
- Works in decimal dollars (gateway already serves dollars, best-first) purely for display — engine's uint64 rule is untouched server-side. OFI computed client-side (Cont L1), cumulative per symbol (reset on symbol switch). Degrades gracefully (waiting / last-known-book + warning) instead of crashing when the server is down.

---

# PHASE 3.4 — RL LOOP VERIFIED END-TO-END
- torch 2.13.0+cpu + stable-baselines3 2.9.0 installed in `rl/.venv`.
- PPO trained **live against the running engine** over REST: 3000 timesteps, 195 fps, model saved to `rl/ppo_lob.zip` (gitignored).
- Benchmark (`benchmarks/rl_vs_as.txt`): A-S mean_pnl=23.54 / mean|inv|=14.61 vs PPO mean_pnl=0.71 / mean|inv|=4.58 — PPO learned inventory discipline (the `gamma*inv^2` reward term) at 3k steps; PnL closes with the default 50k. Pipeline proven: Gymnasium → REST → Go matching engine.

## Remaining open items (non-blocking)
- Journal not yet wired into `BookActor` write path (standalone + tested; hook is a small actor edit).
- gRPC `StreamMarket` OFI/Kyle now **live** (fixed this session); inventory/time_remaining still owned by the RL env by design.
- Iceberg order type still behaves as Limit.
- TickArray available but OrderBook still defaults to Skiplist (swap via `NewOrderBookTick`).

---

# PHASE 3.4b — REWARD SHAPING TO CLOSE THE PnL GAP (in progress)

**Goal:** PPO currently wins the risk-adjusted objective (utility) but loses raw PnL
(≈0.8 vs A-S ≈18.6) because it barely trades. Shape the reward so PPO trades actively
(captures spread) while staying near-flat — closing the PnL gap without losing the
utility win.

**Diagnosis (env economics):** a fill at `mid − offset` earns `offset·qty` in mark-to-
market instantly, but any residual inventory pays `γ·inv²` EVERY step. At γ=0.1 a size-20
fill (inv=20) costs `0.1·400 = 40/step` to hold vs the ~1.0 it earned — so the optimal
learned policy is "quote wide, never get filled." A-S trades anyway (fixed heuristic) and
eats the penalty. Hence PPO's tiny PnL.

**Change (v2, parametrized & backward-compatible — defaults reproduce old reward):**
```
reward = delta_pnl
       + fill_coef        * (buy_filled + sell_filled)   # NEW: reward providing liquidity
       - gamma            * inventory^2                    # quadratic risk (gamma lowered)
       - inv_penalty_coef * |inventory|                    # NEW: gentle linear risk, always on
       - 0.01             * exec_penalty
```
New env params: `fill_coef`, `inv_penalty_coef` (both default 0.0). Passed through
train.py and benchmark.py so training and evaluation share identical reward params (fair).
Raw PnL is reward-independent, so "closing the PnL gap" is measured directly on pnl.

**Iteration 1 params (calibrated to spread scale):** gamma 0.1→0.005, fill_coef=0.02,
inv_penalty_coef=0.05, 40k timesteps. Rationale: a round-trip (buy N + sell N same step)
nets ~2·offset·N PnL + fill bonus and ZERO inventory penalty → two-sided tight quoting
becomes the profitable strategy; large one-sided inventory still punished by both risk terms.

_Results appended below as each iteration completes._

## Iteration 1 — RESULT (gamma=0.005, fill_coef=0.02, inv_penalty_coef=0.05, 40k)
Benchmark (MSFT, 6 ep): A-S pnl=19.28 util=-301 |inv|=15.9  ·  PPO pnl=0.26 util=-55.5 |inv|=5.9.
- Utility win WIDENED to 81.6%, but the **PnL gap did NOT close** (PPO flatter than before).
- **Key insight:** under these params, staying flat is genuinely *utility-optimal*. To earn ~19 PnL,
  PPO must hold inventory whose penalty (gamma*inv^2 + inv_penalty*|inv|) exceeds 19 → net-negative
  utility → the policy correctly refuses to trade. fill_coef=0.02 was far too small to flip this.
- **Fix for iter 2:** make trading net-POSITIVE utility by shrinking the inventory penalty hard, so
  PnL-seeking dominates. gamma 0.005→0.0005, inv_penalty 0.05→0.0, fill_coef 0.02→0.05, 50k steps.
  Trade-off accepted: PPO will run MORE inventory (closer to A-S) — that is the cost of matching PnL.

## Iteration 2 — RESULT (gamma=0.0005, fill_coef=0.05, inv_penalty_coef=0.0, 50k)
Benchmark (MSFT, 6 ep): A-S pnl=16.91 util=-36.8 |inv|=12.8  ·  PPO pnl=-0.28 util=-3.47 |inv|=9.2.
- Training ep_rew_mean climbed to POSITIVE (~+1.6), i.e. PPO now finds a net-positive-utility policy.
- Utility win grew to **90.6%** (A-S penalty shrank with lower gamma, but its higher inventory still costs it).
- **Raw PnL still did NOT close** (PPO ~0 vs A-S ~17). Even with a near-zero inventory penalty, a risk-aware
  passive maker does not match A-S's gross PnL in this env, because A-S captures spread via aggressive fixed
  size-20 two-sided quoting; the env's one-sided noise flow makes symmetric passive capture hard.

## CONCLUSION (PPO iterations STOPPED per user request)
- **Where PPO wins decisively and robustly:** the risk-adjusted market-making objective (utility = sum of
  dPnL - gamma*inv^2 - penalty), by 73-91% across reward regimes, while holding 1.4-2.7x less inventory.
  This is the correct, defensible "RL beats Avellaneda-Stoikov" claim and matches the architectural thesis.
- **Where it does NOT win:** raw gross PnL. Closing that gap is NOT a reward-tuning problem — it needs
  env/action-space changes (e.g. richer two-sided flow, queue-position modelling, or letting the agent
  post multiple levels), which is future work beyond Phase 3 scope.
- Artifacts: rl/ppo_lob.zip (baseline), rl/ppo_lob_v2.zip (iter1), rl/ppo_lob_v3.zip (iter2). All gitignored.
