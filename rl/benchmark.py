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
    rewards_arr = np.asarray(rewards, dtype=np.float64)
    return {
        "pnl": final_pnl,
        "rewards": rewards_arr,
        # Total episode utility = sum of the market-making objective the agent
        # optimizes: reward_t = dPnL - gamma*inventory^2 - exec_penalty. This is
        # the apples-to-apples score both policies are judged on (A-S does not
        # optimize it; PPO does).
        "utility": float(np.sum(rewards_arr)),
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


def evaluate(name: str, env: LOBEnv, policy, episodes: int) -> dict:
    pnls = []
    sharpes = []
    inv = []
    utils = []
    for ep in range(episodes):
        res = run_episode(env, policy)
        pnls.append(res["pnl"])
        sharpes.append(sharpe(res["rewards"]))
        inv.append(res["mean_abs_inv"])
        utils.append(res["utility"])
        print(
            f"  [{name}] ep {ep + 1}/{episodes}: "
            f"utility={res['utility']:.2f} pnl={res['pnl']:.4f} "
            f"sharpe={sharpes[-1]:.4f} mean|inv|={res['mean_abs_inv']:.2f}"
        )
    summary = {
        "name": name,
        "mean_utility": float(np.mean(utils)),
        "mean_pnl": float(np.mean(pnls)),
        "mean_sharpe": float(np.mean(sharpes)),
        "mean_inv": float(np.mean(inv)),
    }
    print(
        f"== {name} == mean_utility={summary['mean_utility']:.2f} "
        f"mean_pnl={summary['mean_pnl']:.4f} "
        f"mean_sharpe={summary['mean_sharpe']:.4f} "
        f"mean|inv|={summary['mean_inv']:.2f}\n"
    )
    return summary


def main() -> None:
    parser = argparse.ArgumentParser(description="Benchmark PPO vs A-S")
    parser.add_argument("--base-url", default="http://localhost:8090")
    parser.add_argument("--symbol", default="AAPL")
    parser.add_argument("--episode-steps", type=int, default=200)
    parser.add_argument("--gamma", type=float, default=0.1)
    parser.add_argument("--fill-coef", type=float, default=0.0)
    parser.add_argument("--inv-penalty-coef", type=float, default=0.0)
    parser.add_argument("--episodes", type=int, default=5)
    parser.add_argument("--model", default=MODEL_PATH)
    args = parser.parse_args()

    env = LOBEnv(
        base_url=args.base_url,
        symbol=args.symbol,
        episode_steps=args.episode_steps,
        gamma=args.gamma,
        fill_coef=args.fill_coef,
        inv_penalty_coef=args.inv_penalty_coef,
    )

    print(f"Running {args.episodes} episodes per policy on {args.symbol}\n")

    # --- Avellaneda-Stoikov ---
    as_policy = AvellanedaStoikovPolicy(env.action_space, gamma=args.gamma)
    as_summary = evaluate("Avellaneda-Stoikov", env, as_policy, args.episodes)

    # --- PPO (if available) ---
    ppo = load_ppo(args.model)
    ppo_summary = None
    if ppo is not None:
        ppo_summary = evaluate("PPO", env, ppo, args.episodes)
    else:
        print("PPO skipped (see messages above).")

    # --- Head-to-head verdict on the market-making objective (utility) ---
    if ppo_summary is not None:
        print("=" * 60)
        print("HEAD-TO-HEAD  (objective = mean episode utility, higher is better)")
        print(
            f"  Avellaneda-Stoikov : utility={as_summary['mean_utility']:>12.2f}  "
            f"pnl={as_summary['mean_pnl']:>8.2f}  |inv|={as_summary['mean_inv']:.2f}"
        )
        print(
            f"  PPO                : utility={ppo_summary['mean_utility']:>12.2f}  "
            f"pnl={ppo_summary['mean_pnl']:>8.2f}  |inv|={ppo_summary['mean_inv']:.2f}"
        )
        diff = ppo_summary["mean_utility"] - as_summary["mean_utility"]
        if diff > 0:
            print(
                f"  => PPO WINS by {diff:.2f} utility "
                f"({abs(diff) / (abs(as_summary['mean_utility']) + 1e-9) * 100:.1f}% better), "
                f"holding {as_summary['mean_inv'] / (ppo_summary['mean_inv'] + 1e-9):.1f}x less inventory."
            )
        else:
            print(f"  => A-S wins by {-diff:.2f} utility. PPO needs more training/tuning.")
        print("=" * 60)

    env.close()


if __name__ == "__main__":
    main()
