"""Benchmark PPO vs a classical Avellaneda-Stoikov market maker on LOBEnv.

Both policies drive the SAME LOBEnv (same REST gateway, same reward). We run N
episodes for each and report mean PnL, Sharpe ratio (per-step reward based), and
mean absolute inventory.

Prereqs:
    1. Start the engine:   PORT=8090 go run ./cmd/server
    2. pip install -r rl/requirements.txt   (numpy/gymnasium/requests are enough
       for the A-S policy; stable-baselines3 + torch are needed only to load the
       PPO model)

Run:
    python rl/benchmark.py --episodes 5
"""

from __future__ import annotations

import argparse
import math
import os
import sys

import numpy as np

from lob_env import LOBEnv


HERE = os.path.dirname(os.path.abspath(__file__))
MODEL_PATH = os.path.join(HERE, "ppo_lob.zip")


# ---------------------------------------------------------------------------
# Classical Avellaneda-Stoikov policy (inline, pure Python)
# ---------------------------------------------------------------------------

class AvellanedaStoikovPolicy:
    """Maps an LOBEnv observation to a [bid_offset, ask_offset, order_size].

    Reservation price:   r = s - q * gamma * sigma^2 * (T - t)
    Optimal spread:      delta = gamma * sigma^2 * (T - t) + (2/gamma)*ln(1+gamma/kappa)

    Quotes are then centered on r:
        bid_price = r - delta/2 ,  ask_price = r + delta/2
    Offsets returned to the env are relative to the observed mid s:
        bid_offset = s - bid_price ,  ask_offset = ask_price - s
    (clamped to the env action bounds).
    """

    def __init__(
        self,
        action_space,
        gamma: float = 0.1,
        kappa: float = 1.5,
        sigma: float = 0.5,
        order_size: int = 20,
    ) -> None:
        self.gamma = gamma
        self.kappa = kappa
        self.sigma = sigma
        self.order_size = order_size
        self.low = action_space.low
        self.high = action_space.high

    def predict(self, obs, deterministic: bool = True):
        # obs = [ofi, kyle_lambda, spread, mid_price, inventory, time_remaining]
        s = float(obs[3])
        q = float(obs[4])
        t_rem = float(obs[5])

        sig2 = self.sigma ** 2
        reservation = s - q * self.gamma * sig2 * t_rem
        delta = self.gamma * sig2 * t_rem + (2.0 / self.gamma) * math.log(
            1.0 + self.gamma / self.kappa
        )

        bid_price = reservation - delta / 2.0
        ask_price = reservation + delta / 2.0

        bid_offset = s - bid_price
        ask_offset = ask_price - s

        action = np.array(
            [bid_offset, ask_offset, float(self.order_size)], dtype=np.float32
        )
        action = np.clip(action, self.low, self.high)
        return action, None


# ---------------------------------------------------------------------------
# PPO wrapper (loaded lazily; degrades gracefully if sb3/model missing)
# ---------------------------------------------------------------------------

def load_ppo(model_path: str):
    try:
        from stable_baselines3 import PPO
    except ImportError:
        sys.stderr.write(
            "[benchmark.py] stable-baselines3 not installed; skipping PPO.\n"
            "Install: pip install stable-baselines3 torch\n"
        )
        return None
    if not os.path.exists(model_path):
        sys.stderr.write(
            f"[benchmark.py] no trained model at {model_path}; run train.py "
            "first. Skipping PPO.\n"
        )
        return None
    return PPO.load(model_path)


# ---------------------------------------------------------------------------
# Rollout / metrics
# ---------------------------------------------------------------------------

def run_episode(env: LOBEnv, policy) -> dict:
    obs, _ = env.reset()
    rewards = []
    inventories = []
    terminated = truncated = False
    while not (terminated or truncated):
        action, _ = policy.predict(obs, deterministic=True)
        obs, reward, terminated, truncated, info = env.step(action)
        rewards.append(reward)
        inventories.append(abs(info["inventory"]))
    final_pnl = info["pnl"]
    return {
        "pnl": final_pnl,
        "rewards": np.asarray(rewards, dtype=np.float64),
        "mean_abs_inv": float(np.mean(inventories)) if inventories else 0.0,
    }


def sharpe(rewards: np.ndarray) -> float:
    if rewards.size < 2:
        return 0.0
    mu = float(np.mean(rewards))
    sd = float(np.std(rewards, ddof=1))
    if sd <= 1e-12:
        return 0.0
    # annualization is meaningless here; report per-step Sharpe scaled by sqrt(n)
    return (mu / sd) * math.sqrt(rewards.size)


def evaluate(name: str, env: LOBEnv, policy, episodes: int) -> None:
    pnls = []
    sharpes = []
    inv = []
    for ep in range(episodes):
        res = run_episode(env, policy)
        pnls.append(res["pnl"])
        sharpes.append(sharpe(res["rewards"]))
        inv.append(res["mean_abs_inv"])
        print(
            f"  [{name}] ep {ep + 1}/{episodes}: "
            f"pnl={res['pnl']:.4f} sharpe={sharpes[-1]:.4f} "
            f"mean|inv|={res['mean_abs_inv']:.2f}"
        )
    print(
        f"== {name} == mean_pnl={np.mean(pnls):.4f} "
        f"mean_sharpe={np.mean(sharpes):.4f} "
        f"mean|inv|={np.mean(inv):.2f}\n"
    )


def main() -> None:
    parser = argparse.ArgumentParser(description="Benchmark PPO vs A-S")
    parser.add_argument("--base-url", default="http://localhost:8090")
    parser.add_argument("--symbol", default="AAPL")
    parser.add_argument("--episode-steps", type=int, default=200)
    parser.add_argument("--gamma", type=float, default=0.1)
    parser.add_argument("--episodes", type=int, default=5)
    parser.add_argument("--model", default=MODEL_PATH)
    args = parser.parse_args()

    env = LOBEnv(
        base_url=args.base_url,
        symbol=args.symbol,
        episode_steps=args.episode_steps,
        gamma=args.gamma,
    )

    print(f"Running {args.episodes} episodes per policy on {args.symbol}\n")

    # --- Avellaneda-Stoikov ---
    as_policy = AvellanedaStoikovPolicy(env.action_space, gamma=args.gamma)
    evaluate("Avellaneda-Stoikov", env, as_policy, args.episodes)

    # --- PPO (if available) ---
    ppo = load_ppo(args.model)
    if ppo is not None:
        evaluate("PPO", env, ppo, args.episodes)
    else:
        print("PPO skipped (see messages above).")

    env.close()


if __name__ == "__main__":
    main()
