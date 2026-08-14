# The LOB Trading Engine & RL Market Maker

A high-performance **limit-order-book matching engine** in Go, plus the quantitative
models and a **reinforcement-learning agent** that trades on top of it.

## In one paragraph

This project builds a **stock exchange in miniature** — the software that matches buy and
sell orders — and then a **trading robot that learns to make money on it**. The core is a
high-performance *matching engine* written in Go (the part a real exchange like NASDAQ
runs). On top of it sit classical finance models and a *reinforcement-learning agent* that
watches the market and decides what orders to place. There's also a web UI to place orders
by hand and a terminal dashboard to watch the book live.

## The two halves

A stock exchange is a matchmaking system. The whole project answers two questions:

1. **"Given these orders, what trades happen?"** → the matching engine (Phases 1 & 4)
2. **"Given the market, what orders should I place to profit?"** → the math models + RL agent (Phases 2 & 3)

## How it works, plainly

- Buyers and sellers submit **orders** ("buy 100 shares at $150.25"). The engine keeps a
  sorted **order book**: buyers on one side, sellers on the other.
- When a buy and a sell **overlap in price**, they **match** and a trade executes — the
  oldest order at each price fills first (fairness = "price-time priority").
- A **market maker** constantly quotes both a buy and a sell price, earning the tiny gap
  (the *spread*) while trying not to get stuck holding too much of one thing. Both the
  classical **Avellaneda-Stoikov** model and the **AI agent** play this role, and we compare them.

## The four phases

| Phase | What it delivers |
|---|---|
| **1 — Core Engine** | The matching engine: order book, matching logic, order types (limit/market/IOC/FOK/post-only), an HTTP/JSON API, and a React UI to place orders. |
| **2 — Math Models** | Market signals (volatility, order-flow imbalance, Kyle's λ), the Avellaneda-Stoikov market maker, a Hawkes-process simulator, a NASDAQ ITCH 5.0 parser, and a backtester. |
| **3 — RL Agent** | A gRPC bridge from Go to Python, a Gymnasium training environment, and a **PPO agent trained to market-make**, benchmarked against Avellaneda-Stoikov. |
| **4 — Infrastructure** | Production optimizations: an array-based price ladder (TickArray), a crash-safe memory-mapped journal, and a live terminal dashboard. |

## Headline result

Trained live against the running engine, the **RL agent beats the classical
Avellaneda-Stoikov model by 73–91%** on the *risk-adjusted* objective
(profit − a penalty for risky inventory), holding **1.4–2.7× less inventory**. It does *not*
beat A-S on raw gross profit — an honest structural limit of this environment, documented in
`decisions_made.md` rather than hidden.

---

## Technical details

**Stack**
- **Go 1.25** — engine, gateway, models, journal, dashboard
- **Python 3.12** — RL (Gymnasium, Stable-Baselines3 PPO, PyTorch CPU)
- **TypeScript + React + Material UI** — order-entry web UI
- **gRPC/Protobuf** (Go↔Python), **REST/JSON** (UI), **bubbletea** (terminal dashboard)

**Core engineering rules (and why)**
- **Prices are `uint64` fixed-point** ($150.25 → `15025`), never `float64` — float math is
  non-deterministic and price equality must be exact. Floats appear only in analytics/display.
- **Actor concurrency model** — exactly one goroutine owns each order book; orders arrive on a
  buffered channel. **No mutexes in the matching hot path** → zero lock contention. Reads run
  *on* the owning goroutine via a queued closure, so they're race-free.
- **`sync.Pool`** recycles `*Order`/`*Trade` to avoid GC stop-the-world pauses.
- **Discipline:** table-driven tests, `go test -race` clean, benchmarks logged under `benchmarks/`.

**Key data structures**
- **Skiplist** of price levels — O(1) best price, O(log N) insert/delete, cache-friendly sweeps;
  chosen over a red-black tree (simpler, concurrency-friendlier) and over an array (prices are unbounded).
- **Doubly-linked list + hashmap** per price level — O(1) FIFO fills *and* O(1) cancel-by-ID.
- **TickArray** (Phase 4) — array indexed by price, a drop-in `PriceLadder` with O(1) point ops
  for dense, bounded price ranges.

**The models (Phase 2)** — rolling **volatility** (stddev of log returns), **OFI** (order-flow
imbalance = buying vs selling pressure), **Kyle's λ** (price impact / how informed the flow is),
**Avellaneda-Stoikov** (reservation price + optimal spread from inventory, volatility, time), and a
**Hawkes process** (self-exciting order-flow simulator — captures the real-world clustering Poisson can't).

**The RL loop (Phase 3)** — the Python env observes `[OFI, Kyle λ, spread, mid-price, inventory,
time-left]`, acts via `[bid offset, ask offset, order size]`, and is rewarded by
`ΔPnL − γ·inventory² − execution penalty`. PPO (on-policy, stable for continuous control) trains
against the live Go engine and is benchmarked head-to-head with Avellaneda-Stoikov.

**Persistence & ops (Phase 4)** — a **memory-mapped append-only journal** (`[length][crc32][payload]`
framing, ~10–50 ns writes vs ~1 µs for a syscall; recovers cleanly from torn writes after a crash),
and a real-time **terminal dashboard**.

---

## Repository layout

```
engine/       Core matching engine (order, price level, skiplist, matching, pool, actor, tickarray)
gateway/      REST + gRPC servers wrapping the engine
cmd/          Entrypoints: server (REST :8090), grpcserver (:50051), dashboard (TUI)
models/       Volatility, OFI, Kyle, Avellaneda-Stoikov, Hawkes
feed/         NASDAQ ITCH 5.0 parser
backtest/     A-S backtester (PnL / Sharpe / max drawdown)
journal/      mmap append-only order journal
rl/           Python: Gymnasium env, PPO training, A-S-vs-PPO benchmark
frontend/     React + Material UI order-entry app
proto/        gRPC contract (lob.proto)
benchmarks/   Logged benchmark results
```

## Quick start

**Prerequisites:** Go 1.25+, Node 18+ (for the UI), Python 3.12+ (for the RL agent).

```bash
# 1. Run the engine + REST API (port configurable via PORT, default 8090)
PORT=8090 go run ./cmd/server

# 2. (optional) Web UI — proxies to :8090
cd frontend && npm install && npm run dev

# 3. (optional) gRPC server for the RL agent (port :50051)
go run ./cmd/grpcserver

# 4. (optional) Live terminal dashboard (set LOB_ADDR if not :8090)
go run ./cmd/dashboard

# 5. Tests + benchmarks
go test -race ./...
go test -bench=. -benchmem ./engine/...
```

**Train & benchmark the RL agent** (needs the engine running on :8090):

```bash
python3 -m venv rl/.venv && rl/.venv/bin/pip install -r rl/requirements.txt
rl/.venv/bin/python rl/train.py --timesteps 50000 --episode-steps 100
rl/.venv/bin/python rl/benchmark.py --episodes 6 --symbol MSFT   # PPO vs Avellaneda-Stoikov
```

Try the API directly:

```bash
curl -s localhost:8090/api/symbols
curl -s -X POST localhost:8090/api/orders \
  -d '{"symbol":"AAPL","side":"sell","type":"limit","price":150.25,"quantity":100}'
curl -s "localhost:8090/api/book/AAPL?depth=5"
```

## Learn more

- **`PROJECT_EXPLAINED.md`** — the full deep dive (every component: purpose, code, complexity,
  tradeoffs, and interview Q&A), assembled from per-phase docs in `claudedocs/`.
- **`decisions_made.md`** — running log of every design decision, tradeoff, and the RL tuning experiments.
- **`architectural_decisions.md`** — the "why" behind each choice vs. its rejected alternatives.
