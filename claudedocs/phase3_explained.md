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
