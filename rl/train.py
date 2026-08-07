"""Train a PPO market maker against LOBEnv over the REST gateway.

Prereqs:
    1. Start the engine:   PORT=8090 go run ./cmd/server
    2. pip install -r rl/requirements.txt

Run:
    python rl/train.py

Saves the trained policy to rl/ppo_lob.zip.
"""

from __future__ import annotations

import argparse
import os
import sys

# ---- guarded heavy imports -------------------------------------------------
try:
    from stable_baselines3 import PPO
    from stable_baselines3.common.env_util import make_vec_env
    from stable_baselines3.common.monitor import Monitor
except ImportError:
    sys.stderr.write(
        "\n[train.py] stable-baselines3 (and torch) are required but not "
        "installed.\n"
        "Install them with:\n"
        "    pip install stable-baselines3 torch\n"
        "or:\n"
        "    pip install -r rl/requirements.txt\n\n"
    )
    sys.exit(1)

from lob_env import LOBEnv  # noqa: E402


HERE = os.path.dirname(os.path.abspath(__file__))
MODEL_PATH = os.path.join(HERE, "ppo_lob.zip")


def make_env(base_url, symbol, episode_steps, gamma, fill_coef, inv_penalty_coef):
    def _factory():
        env = LOBEnv(
            base_url=base_url,
            symbol=symbol,
            episode_steps=episode_steps,
            gamma=gamma,
            fill_coef=fill_coef,
            inv_penalty_coef=inv_penalty_coef,
        )
        return Monitor(env)

    return _factory


def main() -> None:
    parser = argparse.ArgumentParser(description="Train PPO on LOBEnv")
    parser.add_argument("--base-url", default="http://localhost:8090")
    parser.add_argument("--symbol", default="AAPL")
    parser.add_argument("--episode-steps", type=int, default=200)
    parser.add_argument("--gamma", type=float, default=0.1)
    parser.add_argument("--fill-coef", type=float, default=0.0)
    parser.add_argument("--inv-penalty-coef", type=float, default=0.0)
    parser.add_argument("--timesteps", type=int, default=50_000)
    parser.add_argument("--n-envs", type=int, default=1)
    parser.add_argument("--out", default=MODEL_PATH)
    args = parser.parse_args()

    # NOTE: the gateway is a single shared server; all vec envs hit the same
    # book. n_envs=1 is the safe default. Increase only if you understand the
    # shared-state implications.
    env = make_vec_env(
        make_env(
            args.base_url, args.symbol, args.episode_steps, args.gamma,
            args.fill_coef, args.inv_penalty_coef,
        ),
        n_envs=args.n_envs,
    )

    model = PPO(
        "MlpPolicy",
        env,
        verbose=1,
        n_steps=args.episode_steps,
        batch_size=64,
        gamma=0.99,
        gae_lambda=0.95,
        ent_coef=0.0,
    )

    print(f"[train.py] training PPO for {args.timesteps} timesteps ...")
    model.learn(total_timesteps=args.timesteps)

    model.save(args.out)
    print(f"[train.py] saved model to {args.out}")

    env.close()


if __name__ == "__main__":
    main()
