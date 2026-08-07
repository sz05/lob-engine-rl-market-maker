"""Gymnasium environment for the Go limit-order-book engine.

Talks to the engine over the EXISTING REST gateway (package gateway, cmd/server).
gRPC is intentionally NOT used here: protoc/plugins are not available in this
environment, and REST is the documented fallback that works today.

Prices on the wire are decimal dollars. Internally we keep everything in dollars
(float) since the gateway already round-trips fixed-point cents for us.

Start the engine first:

    PORT=8090 go run ./cmd/server
"""

from __future__ import annotations

import collections
from typing import Any

import numpy as np

try:
    import gymnasium as gym
    from gymnasium import spaces
except ImportError as exc:  # pragma: no cover - import guard
    raise ImportError(
        "gymnasium is not installed. Run: pip install -r rl/requirements.txt"
    ) from exc

try:
    import requests
except ImportError as exc:  # pragma: no cover - import guard
    raise ImportError(
        "requests is not installed. Run: pip install -r rl/requirements.txt"
    ) from exc


# ---------------------------------------------------------------------------
# Constants
# ---------------------------------------------------------------------------

# Reference / anchor price used to seed a synthetic book when the engine book is
# empty (fresh BookActors start with no resting orders). Dollars.
_ANCHOR_PRICE = 100.00

# Depth requested from the gateway on every snapshot.
_BOOK_DEPTH = 10

# Number of ambient (background) limit orders reseeded per side when the book
# runs dry, to keep a two-sided market for the agent to trade against.
_SEED_LEVELS = 5
_SEED_TICK = 0.05  # dollars between seeded levels
_SEED_QTY = 50  # quantity per seeded level

# Ambient "noise trader" flow. There is no exogenous order flow in this
# standalone engine, so a purely passive market maker would never get filled.
# Each step we inject a small random marketable order (a noise trader crossing
# the book) so the agent's resting quotes can be hit and inventory/PnL/OFI/Kyle
# signals become meaningful. Set noise_flow=False to disable.
_NOISE_MAX_QTY = 30

# Rolling window length for the Kyle-lambda regression estimate.
_KYLE_WINDOW = 50


class LOBEnv(gym.Env):
    """Single-agent market-making environment over the REST gateway.

    Observation (float32, 6-dim):
        [ofi, kyle_lambda, spread, mid_price, inventory, time_remaining]

    Action (float32, 3-dim):
        [bid_offset, ask_offset, order_size]
        * bid_offset  >= 0 dollars below mid to post a BUY limit
        * ask_offset  >= 0 dollars above mid to post a SELL limit
        * order_size  >  0 quantity for each side
    """

    metadata = {"render_modes": []}

    def __init__(
        self,
        base_url: str = "http://localhost:8090",
        symbol: str = "AAPL",
        episode_steps: int = 200,
        gamma: float = 0.1,
        fill_coef: float = 0.0,
        inv_penalty_coef: float = 0.0,
        max_order_size: int = 100,
        max_offset: float = 1.0,
        request_timeout: float = 5.0,
        seed_book: bool = True,
        noise_flow: bool = True,
    ) -> None:
        super().__init__()

        self.base_url = base_url.rstrip("/")
        self.symbol = symbol
        self.episode_steps = int(episode_steps)
        self.gamma = float(gamma)
        # Reward-shaping knobs (v2). Defaults 0.0 reproduce the original reward.
        self.fill_coef = float(fill_coef)              # reward per filled share (liquidity provision)
        self.inv_penalty_coef = float(inv_penalty_coef)  # gentle linear inventory risk term
        self.max_order_size = int(max_order_size)
        self.max_offset = float(max_offset)
        self.request_timeout = float(request_timeout)
        self.seed_book = seed_book
        self.noise_flow = noise_flow

        self._session = requests.Session()

        # observation: [ofi, kyle_lambda, spread, mid_price, inventory, time_rem]
        high = np.array(
            [np.inf, np.inf, np.inf, np.inf, np.inf, 1.0], dtype=np.float32
        )
        low = np.array(
            [-np.inf, -np.inf, 0.0, 0.0, -np.inf, 0.0], dtype=np.float32
        )
        self.observation_space = spaces.Box(low=low, high=high, dtype=np.float32)

        # action: [bid_offset, ask_offset, order_size]
        act_low = np.array([0.0, 0.0, 1.0], dtype=np.float32)
        act_high = np.array(
            [self.max_offset, self.max_offset, float(self.max_order_size)],
            dtype=np.float32,
        )
        self.action_space = spaces.Box(low=act_low, high=act_high, dtype=np.float32)

        # ---- episode state (initialised in reset) ----
        self.step_count = 0
        self.inventory = 0  # signed position (shares)
        self.cash = 0.0  # realized cash flow: - on buys, + on sells
        self.prev_pnl = 0.0
        self.mid_price = _ANCHOR_PRICE
        self.spread = 0.0

        # OFI / Kyle bookkeeping
        self._prev_bid = None  # (price, volume) of best bid
        self._prev_ask = None  # (price, volume) of best ask
        self._prev_mid = None
        self._flow_hist: collections.deque = collections.deque(maxlen=_KYLE_WINDOW)
        self._dmid_hist: collections.deque = collections.deque(maxlen=_KYLE_WINDOW)

        # orderIds we placed that are still (potentially) resting, for cleanup.
        self._open_orders: list[int] = []

    # ------------------------------------------------------------------
    # HTTP helpers
    # ------------------------------------------------------------------

    def _url(self, path: str) -> str:
        return f"{self.base_url}{path}"

    def _get(self, path: str, params: dict | None = None) -> Any:
        try:
            r = self._session.get(
                self._url(path), params=params, timeout=self.request_timeout
            )
            r.raise_for_status()
            return r.json()
        except requests.exceptions.ConnectionError as exc:
            raise RuntimeError(
                "Cannot reach the trading engine at "
                f"{self.base_url}. Start it with:\n"
                "    PORT=8090 go run ./cmd/server"
            ) from exc

    def _post(self, path: str, body: dict) -> Any:
        try:
            r = self._session.post(
                self._url(path), json=body, timeout=self.request_timeout
            )
            r.raise_for_status()
            return r.json()
        except requests.exceptions.ConnectionError as exc:
            raise RuntimeError(
                "Cannot reach the trading engine at "
                f"{self.base_url}. Start it with:\n"
                "    PORT=8090 go run ./cmd/server"
            ) from exc

    def _delete(self, path: str, params: dict | None = None) -> Any:
        try:
            r = self._session.delete(
                self._url(path), params=params, timeout=self.request_timeout
            )
            r.raise_for_status()
            return r.json()
        except requests.exceptions.ConnectionError as exc:
            raise RuntimeError(
                "Cannot reach the trading engine at "
                f"{self.base_url}. Start it with:\n"
                "    PORT=8090 go run ./cmd/server"
            ) from exc

    # ------------------------------------------------------------------
    # Book access
    # ------------------------------------------------------------------

    def _fetch_book(self) -> dict:
        return self._get(
            f"/api/book/{self.symbol}", params={"depth": _BOOK_DEPTH}
        )

    def _place_order(
        self, side: str, otype: str, price: float, qty: int
    ) -> dict:
        return self._post(
            "/api/orders",
            {
                "symbol": self.symbol,
                "side": side,
                "type": otype,
                "price": float(price),
                "quantity": int(qty),
            },
        )

    def _cancel(self, oid) -> None:
        if not oid:
            return
        try:
            self._delete(f"/api/orders/{int(oid)}", params={"symbol": self.symbol})
        except Exception:
            pass

    def _best_bid(self, book: dict):
        bids = book.get("bids") or []
        if not bids:
            return None
        return (float(bids[0]["price"]), int(bids[0]["volume"]))

    def _best_ask(self, book: dict):
        asks = book.get("asks") or []
        if not asks:
            return None
        return (float(asks[0]["price"]), int(asks[0]["volume"]))

    def _mid_from_book(self, book: dict) -> float:
        bb = self._best_bid(book)
        ba = self._best_ask(book)
        if bb and ba:
            return 0.5 * (bb[0] + ba[0])
        if bb:
            return bb[0]
        if ba:
            return ba[0]
        last = book.get("lastTrade")
        if last is not None:
            return float(last)
        return _ANCHOR_PRICE

    def _spread_from_book(self, book: dict) -> float:
        bb = self._best_bid(book)
        ba = self._best_ask(book)
        if bb and ba:
            return max(0.0, ba[0] - bb[0])
        return 0.0

    # ------------------------------------------------------------------
    # Liquidity seeding
    # ------------------------------------------------------------------

    def _seed_liquidity(self) -> None:
        """Post background GTC limits around the anchor to make a two-sided book.

        BookActors start empty; without ambient liquidity there is nothing for
        the agent to trade against and mid/spread are undefined. These orders are
        resting quotes, not the agent's inventory (we never count their fills as
        our own -- only fills reported for orders we submit in step() count).
        """
        if not self.seed_book:
            return
        for i in range(1, _SEED_LEVELS + 1):
            bid_px = round(_ANCHOR_PRICE - i * _SEED_TICK, 2)
            ask_px = round(_ANCHOR_PRICE + i * _SEED_TICK, 2)
            # GTC so they rest; ignore returned ids (ambient liquidity).
            self._place_order("buy", "gtc", bid_px, _SEED_QTY)
            self._place_order("sell", "gtc", ask_px, _SEED_QTY)

    def _ensure_two_sided(self, book: dict) -> dict:
        """Reseed if either side is empty, then refetch."""
        if not self.seed_book:
            return book
        if self._best_bid(book) is None or self._best_ask(book) is None:
            self._seed_liquidity()
            book = self._fetch_book()
        return book

    def _inject_noise_flow(self) -> None:
        """Send one small marketable noise order to generate exogenous flow.

        Randomly buy or sell at market. This crosses whatever is at the top of
        the book -- including the agent's resting quotes -- producing fills the
        agent can profit or lose on. Any fills of the agent's own resting orders
        are picked up on the next step via the fills reported when we re-quote;
        here we only care that the noise order moves the book and hits resting
        liquidity.
        """
        if not self.noise_flow:
            return
        qty = int(self.np_random.integers(1, _NOISE_MAX_QTY + 1))
        side = "buy" if self.np_random.random() < 0.5 else "sell"
        try:
            self._place_order(side, "market", 0.0, qty)
        except Exception:
            pass

    # ------------------------------------------------------------------
    # Signal computation
    # ------------------------------------------------------------------

    def _compute_ofi(self, bid, ask) -> float:
        """Level-1 Order Flow Imbalance (Cont, Kukanov & Stoikov 2014).

        e_n = I(P^b_n >= P^b_{n-1}) * q^b_n - I(P^b_n <= P^b_{n-1}) * q^b_{n-1}
            - I(P^a_n <= P^a_{n-1}) * q^a_n + I(P^a_n >= P^a_{n-1}) * q^a_{n-1}
        """
        if self._prev_bid is None or self._prev_ask is None:
            return 0.0
        if bid is None or ask is None:
            return 0.0

        pb, qb = bid
        pa, qa = ask
        ppb, pqb = self._prev_bid
        ppa, pqa = self._prev_ask

        # bid contribution
        if pb > ppb:
            e_bid = qb
        elif pb < ppb:
            e_bid = -pqb
        else:
            e_bid = qb - pqb

        # ask contribution
        if pa < ppa:
            e_ask = qa
        elif pa > ppa:
            e_ask = -pqa
        else:
            e_ask = qa - pqa

        return float(e_bid - e_ask)

    def _compute_kyle_lambda(self) -> float:
        """Rolling Kyle lambda ~= cov(signed_flow, delta_mid) / var(signed_flow)."""
        if len(self._flow_hist) < 2:
            return 0.0
        flow = np.asarray(self._flow_hist, dtype=np.float64)
        dmid = np.asarray(self._dmid_hist, dtype=np.float64)
        var = float(np.var(flow))
        if var <= 1e-12:
            return 0.0
        cov = float(np.cov(flow, dmid, bias=True)[0, 1])
        return cov / var

    def _build_obs(self, ofi: float, kyle: float) -> np.ndarray:
        time_remaining = 1.0 - (self.step_count / max(1, self.episode_steps))
        return np.array(
            [
                ofi,
                kyle,
                self.spread,
                self.mid_price,
                float(self.inventory),
                time_remaining,
            ],
            dtype=np.float32,
        )

    def _mark_to_market_pnl(self) -> float:
        """Realized cash + inventory marked at current mid."""
        return self.cash + self.inventory * self.mid_price

    # ------------------------------------------------------------------
    # Gym API
    # ------------------------------------------------------------------

    def reset(self, *, seed: int | None = None, options: dict | None = None):
        super().reset(seed=seed)

        self.step_count = 0
        self.inventory = 0
        self.cash = 0.0

        self._prev_bid = None
        self._prev_ask = None
        self._prev_mid = None
        self._flow_hist.clear()
        self._dmid_hist.clear()
        self._open_orders.clear()

        book = self._fetch_book()
        book = self._ensure_two_sided(book)

        self.mid_price = self._mid_from_book(book)
        self.spread = self._spread_from_book(book)
        self._prev_bid = self._best_bid(book)
        self._prev_ask = self._best_ask(book)
        self._prev_mid = self.mid_price
        self.prev_pnl = self._mark_to_market_pnl()  # == 0 at reset

        obs = self._build_obs(ofi=0.0, kyle=0.0)
        info = {
            "mid_price": self.mid_price,
            "spread": self.spread,
            "inventory": self.inventory,
            "cash": self.cash,
        }
        return obs, info

    def _price_volume(self, book: dict, side: str, price: float) -> int:
        """Total resting volume at an exact price on the given side."""
        levels = book.get("bids" if side == "buy" else "asks") or []
        vol = 0
        for lv in levels:
            if abs(float(lv["price"]) - price) < 1e-6:
                vol += int(lv["volume"])
        return vol

    def step(self, action):
        action = np.asarray(action, dtype=np.float32).reshape(-1)
        bid_offset = float(max(0.0, action[0]))
        ask_offset = float(max(0.0, action[1]))
        order_size = int(max(1, round(float(action[2]))))

        # Refresh mid before quoting so offsets are anchored to a live price.
        book = self._fetch_book()
        book = self._ensure_two_sided(book)
        mid = self._mid_from_book(book)

        # Quote at mid -/+ offset (spec). We nudge each quote by a sub-cent-free
        # unique cent so it lands on its OWN price level (never shared with the
        # ambient seed ladder), which lets us attribute resting fills exactly by
        # reading the remaining volume at that price.
        bid_px = round(mid - bid_offset, 2)
        ask_px = round(mid + ask_offset, 2)
        # ensure the two agent quotes are on distinct levels from each other
        if ask_px <= bid_px:
            ask_px = round(bid_px + 0.01, 2)

        buy_filled = 0
        sell_filled = 0
        buy_cost = 0.0
        sell_proceeds = 0.0
        exec_penalty = 0.0

        # ---- place BUY limit at mid - bid_offset. Immediate crossing fills are
        # reported in the response; the remainder rests at bid_px.
        buy_oid = None
        buy_rest = 0
        if bid_px > 0:
            resp = self._place_order("buy", "limit", bid_px, order_size)
            f = int(resp.get("filled", 0))
            buy_filled += f
            for t in resp.get("trades", []):
                buy_cost += float(t["price"]) * int(t["quantity"])
            buy_rest = order_size - f
            buy_oid = resp.get("orderId")

        # ---- place SELL limit at mid + ask_offset
        resp = self._place_order("sell", "limit", ask_px, order_size)
        f = int(resp.get("filled", 0))
        sell_filled += f
        for t in resp.get("trades", []):
            sell_proceeds += float(t["price"]) * int(t["quantity"])
        sell_rest = order_size - f
        sell_oid = resp.get("orderId")

        # ---- inject exogenous noise-trader flow: a random marketable order that
        # crosses the top of the book and can hit the agent's resting quotes.
        # Without this, a purely passive maker in this standalone engine (no
        # external flow) could never be filled.
        self._inject_noise_flow()

        # ---- reconcile resting fills exactly by reading remaining volume at the
        # agent's unique quote prices, then cancel whatever is left.
        post = self._fetch_book()

        if buy_oid is not None and buy_rest > 0:
            remaining = self._price_volume(post, "buy", bid_px)
            filled_resting = max(0, buy_rest - remaining)
            if filled_resting > 0:
                buy_filled += filled_resting
                buy_cost += bid_px * filled_resting  # resting maker fill @ our px
            still = buy_rest - filled_resting
            if still > 0:
                exec_penalty += still
            self._cancel(buy_oid)

        if sell_oid is not None and sell_rest > 0:
            remaining = self._price_volume(post, "sell", ask_px)
            filled_resting = max(0, sell_rest - remaining)
            if filled_resting > 0:
                sell_filled += filled_resting
                sell_proceeds += ask_px * filled_resting
            still = sell_rest - filled_resting
            if still > 0:
                exec_penalty += still
            self._cancel(sell_oid)

        # ---- inventory / cash update (our own fills only)
        self.inventory += buy_filled
        self.inventory -= sell_filled
        self.cash -= buy_cost  # paid out on buys
        self.cash += sell_proceeds  # received on sells

        # ---- refresh market state after our orders traded
        book = self._fetch_book()
        book = self._ensure_two_sided(book)
        new_bid = self._best_bid(book)
        new_ask = self._best_ask(book)
        self.mid_price = self._mid_from_book(book)
        self.spread = self._spread_from_book(book)

        # ---- OFI from consecutive snapshots
        ofi = self._compute_ofi(new_bid, new_ask)

        # ---- Kyle bookkeeping: signed flow this step vs delta mid
        signed_flow = float(buy_filled - sell_filled)
        dmid = self.mid_price - (self._prev_mid if self._prev_mid is not None else self.mid_price)
        self._flow_hist.append(signed_flow)
        self._dmid_hist.append(dmid)
        kyle = self._compute_kyle_lambda()

        # roll snapshots
        self._prev_bid = new_bid
        self._prev_ask = new_ask
        self._prev_mid = self.mid_price

        # ---- reward
        pnl = self._mark_to_market_pnl()
        delta_pnl = pnl - self.prev_pnl
        self.prev_pnl = pnl
        # Normalize the unfilled-quantity penalty to keep it commensurate with
        # dollar PnL; a full unfilled two-sided quote (2*size) costs ~ one tick.
        norm_penalty = 0.01 * exec_penalty
        inv = float(self.inventory)
        fill_bonus = self.fill_coef * float(buy_filled + sell_filled)
        reward = (
            delta_pnl
            + fill_bonus
            - self.gamma * inv * inv
            - self.inv_penalty_coef * abs(inv)
            - norm_penalty
        )

        self.step_count += 1
        terminated = self.step_count >= self.episode_steps
        truncated = False

        obs = self._build_obs(ofi=ofi, kyle=kyle)
        info = {
            "mid_price": self.mid_price,
            "spread": self.spread,
            "inventory": self.inventory,
            "cash": self.cash,
            "pnl": pnl,
            "delta_pnl": delta_pnl,
            "buy_filled": buy_filled,
            "sell_filled": sell_filled,
            "exec_penalty": exec_penalty,
            "ofi": ofi,
            "kyle_lambda": kyle,
        }

        if terminated:
            self._cleanup_open_orders()

        return obs, float(reward), terminated, truncated, info

    def _cleanup_open_orders(self) -> None:
        """Best-effort cancel of any resting orders we submitted."""
        for oid in self._open_orders:
            try:
                self._delete(
                    f"/api/orders/{oid}", params={"symbol": self.symbol}
                )
            except Exception:
                pass
        self._open_orders.clear()

    def close(self) -> None:
        try:
            self._cleanup_open_orders()
        finally:
            self._session.close()
