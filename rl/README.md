# RL Market Maker (Phase 3)

A Gymnasium environment + PPO agent that learns to make markets against the Go
limit-order-book engine. The RL layer talks to the engine over the **existing
REST gateway** (`gateway` package, `cmd/server`). gRPC is not used here because
`protoc` / the Go plugins are not available in this environment; REST is the
documented fallback and works today.

## Files

| File              | Purpose                                                        |
| ----------------- | ------------------------------------------------------------- |
| `lob_env.py`      | `LOBEnv` Gymnasium env (REST client, OFI + Kyle-lambda, reward)|
| `train.py`        | PPO training via stable-baselines3 -> `ppo_lob.zip`           |
| `benchmark.py`    | PPO vs classical Avellaneda-Stoikov, prints PnL/Sharpe/inv    |
| `requirements.txt`| Python deps                                                    |

## Environment spec

- **Observation** (`Box`, float32, 6-dim):
  `[ofi, kyle_lambda, spread, mid_price, inventory, time_remaining]`
- **Action** (`Box`, float32, 3-dim):
  `[bid_offset, ask_offset, order_size]` — post a BUY limit at `mid - bid_offset`
  and a SELL limit at `mid + ask_offset`, each for `order_size` shares.
- **Reward**: `delta_pnl - gamma * inventory^2 - exec_penalty`, where
  `delta_pnl` is the change in mark-to-market PnL (realized cash + inventory at
  mid), and `exec_penalty` is proportional to the unfilled quantity that rests in
  the book (encourages marketable, executing quotes).
- **OFI**: level-1 Order Flow Imbalance (Cont, Kukanov & Stoikov 2014) computed
  from consecutive book snapshots.
- **Kyle lambda**: rolling `cov(signed_flow, delta_mid) / var(signed_flow)`.

### Note on liquidity seeding

Fresh `BookActor`s start with an empty book, so there is nothing to trade
against and mid/spread are undefined. On `reset()` (and whenever a side runs dry)
`LOBEnv` posts a small ladder of ambient GTC limit orders around a $100 anchor to
create a two-sided market. These ambient quotes are **not** counted as the
agent's inventory — only fills reported for orders the agent submits in `step()`
update inventory/cash.

## Quick start

1. **Start the engine** (from the repo root):

   ```bash
   PORT=8090 go run ./cmd/server
   ```

2. **Install Python deps** (in `rl/` or repo root):

   ```bash
   pip install -r rl/requirements.txt
   ```

3. **Train PPO**:

   ```bash
   python rl/train.py                 # saves rl/ppo_lob.zip
   # options: --timesteps 50000 --episode-steps 200 --symbol AAPL
   ```

4. **Benchmark PPO vs Avellaneda-Stoikov**:

   ```bash
   python rl/benchmark.py --episodes 5
   ```

`benchmark.py` runs even without a trained model / without stable-baselines3 —
it evaluates the classical Avellaneda-Stoikov policy and clearly reports that PPO
was skipped.

## Troubleshooting

- **`RuntimeError: Cannot reach the trading engine ...`** — the Go server is not
  running. Start it with `PORT=8090 go run ./cmd/server`.
- **`stable-baselines3 not installed`** — run `pip install stable-baselines3 torch`.
  The env itself only needs `gymnasium numpy requests`.
