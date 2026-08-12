# Phase 2 — Math Models & Market Microstructure

Phase 1 built the matching engine: given orders, what trades execute. Phase 2 answers the inverse question — *given the state of the book, what orders should a trader place?* — and provides the statistical machinery to describe that state. It is a Go package (`models`) plus two supporting packages (`feed` for market-data ingestion, `backtest` for strategy simulation). None of it lives on the engine hot path. That single fact drives most of the design: these are analytics, so they work in `float64` dollars, allocate freely, and favour clarity over zero-allocation discipline. Engine prices remain `uint64` fixed-point cents; conversion happens once, at the boundary, via `float64(cents)/100.0`.

The models split into three jobs. **State estimators** — Rolling Volatility, OFI, and Kyle's Lambda — consume book snapshots and order flow and emit the scalar features that will later become the RL agent's observation vector `[OFI, Kyle_λ, Spread, Mid, Inventory, Time_Remaining]` (Decision 9). **The strategy** — Avellaneda-Stoikov — is the classical market maker: it turns those features (volatility, inventory, time) into optimal bid/ask quotes and serves as the interpretable baseline the RL agent must beat (Decision 8). **The simulation layer** — the Hawkes process, the ITCH parser, and the backtest engine — provides the synthetic and historical order flow to test everything against: Hawkes for RL training (self-exciting, reacts to nobody, generates fresh distributions), ITCH replay for backtesting a fixed strategy against real data (Decision 10).

The through-line for interviews: every model here is a *deliberately simplified* view of the market. A-S assumes Gaussian prices and Poisson arrivals; Kyle assumes a linear price-impact law; volatility assumes returns are i.i.d. Each simplification is a known weakness, and each weakness is precisely the motivation for the next layer (Kyle partially fixes A-S's single-informed-trader assumption; Hawkes fixes its Poisson-arrival assumption; the RL agent fixes the Gaussian-price assumption by learning from data). Know where each model breaks and you can defend every one of them.

## Rolling Volatility

### Purpose
Estimate short-horizon price volatility σ from a trailing window of trades. σ is a direct input to Avellaneda-Stoikov (it scales both the reservation-price skew and the spread) and a feature for the RL state. "Rolling" because volatility is non-stationary — the estimate must track the current regime, not the whole day.

### The math
Volatility is the **sample standard deviation of log returns** over the last *n* observations. Given consecutive prices $p_{t-1}, p_t$ (in dollars), the log return is

$$ r_t = \ln\!\left(\frac{p_t}{p_{t-1}}\right) $$

Log returns (rather than simple returns $p_t/p_{t-1} - 1$) because they are additive across time and symmetric around zero. Over a window of the last *n* returns:

$$ \bar r = \frac{1}{n}\sum_{i=1}^{n} r_i, \qquad \sigma = \sqrt{\frac{1}{n-1}\sum_{i=1}^{n}\left(r_i - \bar r\right)^2} $$

The **n − 1 denominator** (Bessel's correction) makes this the *sample* standard deviation — an unbiased estimator of the population variance when the mean is itself estimated from the data. Intuition: σ measures how violently the price is moving. High σ means large, uncertain price swings; a market maker facing high σ must demand a wider spread to be compensated for the risk of being run over.

### How it works in code
```go
type RollingVolatility struct {
	window  int
	returns []float64 // ring buffer of the last `window` log returns
	head    int       // next write position in the ring
	count   int       // number of valid samples currently in the ring
	prevSet bool
	prevPx  float64
}

func (r *RollingVolatility) Update(priceCents uint64) {
	px := float64(priceCents) / 100.0
	if !r.prevSet { r.prevPx = px; r.prevSet = true; return }
	if px > 0 && r.prevPx > 0 {
		ret := math.Log(px / r.prevPx)
		r.returns[r.head] = ret
		r.head = (r.head + 1) % r.window
		if r.count < r.window { r.count++ }
	}
	r.prevPx = px
}
```
A fixed-size **ring buffer** holds the last `window` returns; `head` wraps modulo `window`, silently overwriting the oldest sample — O(1) amortized, no reallocation, bounded memory. The very first price only seeds `prevPx` (there is no prior to diff against). `Value()` sums the slots, computes the mean, then the corrected variance. Because standard deviation is order-independent, iterating the ring in raw slot order (not chronological order) is correct — no need to unwrap the buffer. `Value()` returns 0 when `count < 2` (a slope/variance needs at least two points). Non-positive prices skip the log step defensively (`ln` of a non-positive number is undefined).

### Design decisions & tradeoffs
- **float64, not uint64** (Decision 13): volatility is inherently real-valued (logs, square roots). The "never float64" hard rule governs the *matching engine price path* only. Prices convert to dollars at `Update`; the engine never sees a float.
- **Sample stddev (n − 1), not population (n)**: the mean is estimated, so Bessel's correction removes downward bias. Rejected: population variance (biased low for small windows).
- **Ring buffer, not a growing slice**: bounded memory and O(1) update. Rejected: keeping the full price history (unbounded, and volatility should forget old regimes anyway).
- **No EWMA**: a flat rolling window weights all *n* returns equally. An exponentially-weighted moving average would react faster to regime shifts. Chosen simple window for clarity; EWMA is the natural upgrade.

### Interview Q&A
**Q: Why log returns instead of simple returns?** Log returns are time-additive (the log return over two periods is the sum of the two single-period log returns), which makes them the natural quantity for compounding and for scaling volatility across horizons ($\sigma_{\text{daily}} \approx \sigma_{\text{step}}\sqrt{\text{steps}}$). They are also symmetric: a move up and back down gives returns that cancel.

**Q: Why n − 1?** Bessel's correction. The sample mean is fit to the same data, which slightly shrinks the sum of squared deviations; dividing by n − 1 instead of n restores an unbiased variance estimate. It matters most for small windows.

**Q: What breaks this estimator?** It assumes returns are i.i.d. with a stable variance. During a jump or a regime change the window is contaminated by two regimes at once, so σ lags. That lag is exactly why the A-S maker, which trusts this σ, can be caught out — and why RL (which does not assume constant σ) can win.

## OFI (Order Flow Imbalance)

### Purpose
Measure net buying vs. selling *pressure* from changes in the book, not from trades. Positive OFI = demand building on the bid side; negative = supply building on the ask side. OFI is one of the strongest short-horizon predictors of price direction in the microstructure literature and is a core RL state feature.

### The math
This implements the **Cont, Kukanov & Stoikov** order-flow-imbalance measure, applying the level-1 rule to each of the top *N* levels and summing. For each level, compare the current $(P, V)$ against the previous snapshot's $(P_{\text{prev}}, V_{\text{prev}})$.

**Bid contribution** $e_b$:
$$
e_b =
\begin{cases}
+V_b & P_b > P_b^{\text{prev}} \quad(\text{bid stepped up: new demand})\\
V_b - V_b^{\text{prev}} & P_b = P_b^{\text{prev}} \quad(\text{same price: volume delta})\\
-V_b^{\text{prev}} & P_b < P_b^{\text{prev}} \quad(\text{bid stepped down: demand pulled})
\end{cases}
$$

**Ask contribution** $e_a$ (mirror — for asks a *lower* price is the aggressive move):
$$
e_a =
\begin{cases}
+V_a & P_a < P_a^{\text{prev}}\\
V_a - V_a^{\text{prev}} & P_a = P_a^{\text{prev}}\\
-V_a^{\text{prev}} & P_a > P_a^{\text{prev}}
\end{cases}
$$

Then per level $\text{OFI}_{\ell} = e_b - e_a$, and total $\text{OFI} = \sum_{\ell=1}^{N} \text{OFI}_{\ell}$. Intuition: bids appearing/rising and asks disappearing/falling both push price up → positive OFI. Subtracting $e_a$ means aggressive ask behaviour (price dropping to sell) *reduces* the imbalance.

### How it works in code
```go
func sideContribution(cur, prev engine.Level, isBid bool) float64 {
	if isBid {
		switch {
		case cur.Price > prev.Price:  return float64(cur.Volume)
		case cur.Price == prev.Price: return float64(cur.Volume) - float64(prev.Volume)
		default:                      return -float64(prev.Volume)
		}
	}
	switch {
	case cur.Price < prev.Price:  return float64(cur.Volume)
	case cur.Price == prev.Price: return float64(cur.Volume) - float64(prev.Volume)
	default:                      return -float64(prev.Volume)
	}
}
```
`Update(bids, asks []engine.Level)` takes the top-N snapshot (bids highest-first, asks lowest-first — the engine's `Level{Price, Volume uint64}` type) and returns the step's OFI. The first call is **primed** (stores the snapshot, returns 0) because there is no prior to diff. Each call then loops `i = 0..N-1`, pulling `levelAt(...)` for both current and previous. A **missing level** (book side shallower than *N*) is zero-filled: `levelAt` returns `engine.Level{}` (price 0, volume 0) out of range, so every level always has a well-defined comparison. Finally `snapshot` stores a **defensive copy** (`copyLevels` allocates and `copy`s) so a later mutation of the caller's slice can't corrupt the stored `prevBids/prevAsks`.

### Design decisions & tradeoffs
- **Zero-fill missing levels** (Decision 14): treating an absent level as (0, 0) keeps the per-level rule uniform and avoids index-out-of-range branches. A book that shrinks from 5 to 3 levels correctly registers the two vanished levels as demand/supply pulled.
- **Defensive snapshot copy**: the caller owns the passed slices; OFI must survive across calls, so it copies rather than aliasing. Rejected: retaining the caller's slice (a caller reusing a scratch buffer would silently corrupt history).
- **Level-based, not trade-based**: OFI is computed from book *state changes*, capturing pressure from quote placement/cancellation — signal that pure trade prints miss. This is the whole point of the Cont-Kukanov-Stoikov measure over naive signed volume.
- **float64 return**: analytics boundary again; volumes are `uint64` but the imbalance is treated as a real-valued feature.

### Interview Q&A
**Q: Why subtract the ask contribution instead of adding it?** OFI is *net* pressure. Bid-side aggression (bids rising, volume growing) pushes price up; ask-side aggression (asks falling to hit the bid) pushes price down. They act in opposite directions, so `e_b - e_a` gives a single signed quantity where positive = up-pressure.

**Q: Why does a bid stepping *down* contribute −V_prev instead of the new volume?** When the best bid drops to a lower price, the previous bid liquidity was pulled — that resting demand disappeared. The measure books the *removed* previous volume as negative pressure; the new lower bid is a fresh, weaker level counted next tick.

**Q: OFI vs. signed trade volume?** Signed trade volume only sees executions. OFI sees the full book dynamics including cancellations and quote revisions, which precede and often predict trades. In HFT the informative action is frequently in the quotes, not the prints.

## Kyle's Lambda

### Purpose
Estimate **price impact per unit of order flow** — how much the price moves when someone trades. High λ signals *adverse selection*: informed traders are pushing the price, and providing liquidity into that flow is dangerous. It is the RL feature that warns the agent it may be getting picked off, and it partially patches A-S's single-informed-trader assumption (Decision 8).

### The math
From Kyle's (1985) model, price change is linear in signed order flow:

$$ \Delta P = \lambda \cdot Q + \varepsilon $$

where $\Delta P$ is the price change (dollars), $Q$ is signed order flow (buy volume positive, sell negative), $\varepsilon$ is noise, and $\lambda$ is the price-impact coefficient. λ is estimated as the **OLS regression slope** (with intercept) over a trailing window — which is the covariance of $x = Q$ and $y = \Delta P$ divided by the variance of $x$:

$$ \lambda = \frac{\operatorname{cov}(x, y)}{\operatorname{var}(x)} = \frac{\sum_i (x_i - \bar x)(y_i - \bar y)}{\sum_i (x_i - \bar x)^2} $$

What λ *means*: it is the slope of the price-impact line. A large λ means each unit of net order flow moves the price a lot — the market is thin and informed. A small λ means the book absorbs flow with little price movement — the market is deep and liquid. In Kyle's model λ is literally the inverse of market depth (λ = 1 / (2 × market depth)).

### How it works in code
```go
func (k *KyleEstimator) Update(deltaPriceDollars, signedFlow float64) {
	k.xs[k.head] = signedFlow
	k.ys[k.head] = deltaPriceDollars
	k.head = (k.head + 1) % k.window
	if k.count < k.window { k.count++ }
}

func (k *KyleEstimator) Lambda() float64 {
	if k.count < 2 { return 0 }
	// ... compute means mx, my over the ring ...
	var cov, varx float64
	for i := 0; i < k.count; i++ {
		dx := k.xs[i] - mx
		cov  += dx * (k.ys[i] - my)
		varx += dx * dx
	}
	if varx == 0 { return 0 }
	return cov / varx
}
```
Two parallel **ring buffers** (`xs` = signed flow, `ys` = Δprice) of length `window`, filled by `Update`. `Lambda()` does a standard two-pass OLS: first pass for the means, second for covariance and variance of x. It returns 0 in two degenerate cases: **fewer than 2 points** (no slope definable) and **`var(x) == 0`** (no variation in order flow — a vertical/undefined regression, avoids a divide-by-zero). The window is clamped to ≥ 2 in the constructor for the same reason.

### Design decisions & tradeoffs
- **OLS slope with mean-centred intercept** (Decision 14): centring on the means fits an intercept implicitly, so a systematic drift in price or flow doesn't bias the slope. Rejected: regression through the origin (would conflate a constant drift with impact).
- **Return 0 on `var(x) == 0`**: mathematically the slope is undefined; 0 is the safe "no signal" value and keeps the RL feature finite.
- **Rolling window**: λ is regime-dependent (thin at open, deep midday). A trailing window tracks the current depth. Rejected: a full-sample estimate (would smear regimes together).
- **float64**: analytics.

### Interview Q&A
**Q: What does a high Kyle lambda tell you, and what should a market maker do about it?** High λ means order flow is moving the price hard — a signature of informed trading and adverse selection. A market maker seeing high λ should *widen its spread* (demand more compensation) and *cut quote size*, because whoever trades against it is more likely to know something and leave it holding a losing position.

**Q: Why is λ the same as market depth?** λ is the price move per unit flow; depth is the flow needed to move price one unit. They are reciprocals. A deep book (lots of resting size) absorbs flow with a small price move → low λ.

**Q: Why regress Δprice on flow rather than correlate them?** Correlation is unitless and symmetric; λ is a *slope* with real units (dollars of impact per unit of flow) and a direction (impact caused by flow). A-S and the RL reward need that magnitude, not just a −1..1 association.

## Avellaneda-Stoikov

### Purpose
The classical, closed-form optimal market maker. It converts current state — mid price, inventory, time remaining, volatility — into a bid and an ask that maximize expected utility while penalizing inventory risk. Two jobs: it is a live quoting strategy, and it is the **interpretable baseline** the PPO agent is benchmarked against (Decision 8).

### The math
**Reservation price** (the inventory-adjusted fair value the maker centres quotes on):

$$ r = s - q\,\gamma\,\sigma^2\,(T - t) $$

- $s$ = mid price. $q$ = current inventory (signed). $\gamma$ = risk aversion. $\sigma$ = volatility. $(T-t)$ = time remaining in the trading horizon.

Economic reading term by term: if inventory $q$ is **positive** (long), the whole subtracted term is positive, so $r < s$ — the maker skews its quotes *down* to make its ask more attractive and offload the position. The skew scales with risk aversion $\gamma$ (more cautious → skew harder), with $\sigma^2$ (riskier market → skew harder), and with $(T-t)$ (more time left → more future risk to hedge against; near the close the skew vanishes because there's no time left for the position to hurt you).

**Optimal half-to-full spread**:

$$ \delta = \gamma\,\sigma^2\,(T - t) + \frac{2}{\gamma}\ln\!\left(1 + \frac{\gamma}{\kappa}\right) $$

- First term $\gamma\sigma^2(T-t)$: the **inventory-risk** component — widen when the market is volatile or when there is a long horizon of risk ahead. Same drivers as the skew.
- Second term $\frac{2}{\gamma}\ln(1 + \gamma/\kappa)$: the **market-microstructure / adverse-selection** component. $\kappa$ is the order-arrival intensity (how quickly quotes get filled as you move away from the mid). Deep, liquid flow (high $\kappa$) → this term shrinks (you can quote tight and still get filled). Higher risk aversion narrows the marginal contribution here because $2/\gamma$ falls.

Quotes are placed symmetrically around $r$: $\text{bid} = r - \delta/2$, $\text{ask} = r + \delta/2$.

### How it works in code
```go
type ASParams struct {
	Gamma float64 // risk aversion
	Sigma float64 // volatility
	Kappa float64 // order-arrival intensity
}

func ReservationPrice(mid, inventory, timeRemaining float64, p ASParams) float64 {
	return mid - inventory*p.Gamma*p.Sigma*p.Sigma*timeRemaining
}

func OptimalSpread(timeRemaining float64, p ASParams) float64 {
	return p.Gamma*p.Sigma*p.Sigma*timeRemaining + (2.0/p.Gamma)*math.Log(1+p.Gamma/p.Kappa)
}

func Quotes(mid, inventory, timeRemaining float64, p ASParams) (bid, ask float64) {
	r := ReservationPrice(mid, inventory, timeRemaining, p)
	d := OptimalSpread(timeRemaining, p) / 2.0
	return r - d, r + d
}
```
Deliberately stateless pure functions — the caller owns mid, inventory, and time; the maker's own belief about volatility lives in `ASParams.Sigma`. `Sigma*Sigma` is written out rather than `math.Pow(...,2)` (cheaper, exact). The whole model is ~30 lines, matching the "right level of complexity" argument (Decision 8): non-trivial enough to be worth studying, simple enough to fully understand.

### Design decisions & tradeoffs
- **A-S over alternatives** (Decision 8): rejected naive fixed-spread (no inventory management, gets picked off), Guéant-Lehalle (multi-asset, heavier), and RL-only (no interpretable baseline to evaluate against). A-S is the most-cited, analytically solvable canonical choice.
- **Known-broken assumptions kept on purpose**: arithmetic Brownian prices (fat tails ignored), Poisson arrivals (clustering ignored — this is what Hawkes fixes), constant σ. These are the reasons the RL agent should eventually win, so they are features of the narrative, not bugs.
- **Belief σ separated from true σ**: the maker's `ASParams.Sigma` is distinct from the simulated market's real volatility (see Backtest), so the model can be *deliberately mis-calibrated* to test robustness.

### Interview Q&A
**Q: Why does A-S widen the spread when volatility rises?** The first spread term is $\gamma\sigma^2(T-t)$. Higher σ means larger potential adverse price moves against any inventory the maker takes on, so it demands more spread as compensation for that risk. Quoting tight in a volatile market is how you accumulate a losing position.

**Q: What does the reservation-price skew accomplish?** It is automatic inventory management. Long inventory drags $r$ below the mid, tightening the ask and widening the bid, so the maker preferentially sells and mean-reverts its position toward flat — without any explicit "if inventory > X" rule.

**Q: What happens as T − t → 0?** Both the reservation-price skew and the first spread term vanish. Near the horizon there is no future risk to hedge, so the maker stops skewing and quotes tightly around the mid — the model's built-in end-of-day liquidation behaviour.

**Q: What is κ and where does it come from?** κ is the order-arrival intensity from the Poisson model of how fill probability decays with distance from the mid ($P(\text{fill}) \propto e^{-\kappa\,\delta}$). Higher κ = orders arrive readily even away from the mid = you can quote wider and still fill = the microstructure spread term shrinks.

## Hawkes Process

### Purpose
Simulate realistic, **clustered** order flow to train the RL agent against (Decision 10). Real order arrivals are bursty — one large order triggers a cascade — and a memoryless Poisson simulator would produce an agent that mismanages inventory the instant real bursty flow hits. Hawkes is self-exciting: each event raises the probability of the next.

### The math
A one-dimensional self-exciting Hawkes process with an exponential kernel has conditional intensity

$$ \lambda(t) = \mu + \sum_{t_i < t} \alpha\,e^{-\beta(t - t_i)} $$

- $\mu$ = baseline intensity (arrival rate in a quiet market). $\alpha$ = the jump in intensity each event causes (excitement per event). $\beta$ = the decay rate (how fast that excitement fades). $t_i$ = past event times, strictly before $t$.

Each event kicks $\lambda$ up by $\alpha$; that bump decays exponentially at rate $\beta$. The **stationarity condition** is $\alpha < \beta$ (equivalently $\alpha/\beta < 1$): the branching ratio must be below 1, or each event spawns more than one on average and $\lambda(t) \to \infty$ (the process explodes). Intuition: $\alpha/\beta$ is the expected number of "child" events triggered by each event; below 1 the cascade dies out, above 1 it runs away.

**Simulation via Ogata's thinning algorithm** (exact sampling of a point process with variable intensity):
1. At the current time $t$, compute an upper bound $\bar\lambda$ on the intensity over the interval ahead.
2. Draw a candidate inter-arrival time from a homogeneous Poisson of rate $\bar\lambda$: $w = -\ln(u)/\bar\lambda$, advance $t \mathrel{+}= w$.
3. Accept the candidate with probability $\lambda(t)/\bar\lambda$; else reject and repeat. Thinning turns the constant-rate candidate stream into one with the correct variable rate.

### How it works in code
```go
func Simulate(T float64, p HawkesParams, rng *rand.Rand) []float64 {
	f64 := rand.Float64
	if rng != nil { f64 = rng.Float64 }
	events := make([]float64, 0, 16)
	t := 0.0
	for t < T {
		lambdaBar := Intensity(t, events, p) + p.Alpha // dominating rate
		if lambdaBar <= 0 { break }
		u := f64()
		w := -math.Log(u) / lambdaBar
		t += w
		if t >= T { break }
		d := f64()
		if d*lambdaBar <= Intensity(t, events, p) { // thinning accept
			events = append(events, t)
		}
	}
	return events
}
```
The key trick for the **dominating rate**: because the exponential kernel is non-increasing *between* events, the intensity just after the current point, $\lambda(t) + \alpha$, upper-bounds the intensity everywhere on the interval until the next event fires. So `Intensity(t, events, p) + p.Alpha` is a valid $\bar\lambda$ (the `+Alpha` reserves headroom for one jump). `Intensity` iterates history with a **strict `t_i < t`** test, which makes the post-event jump observable/testable (an event exactly at $t$ has not yet excited the intensity *at* $t$). The `rng` is injected for **reproducibility** (fixed seed → identical event stream); a `nil` rng falls back to the global source.

### Design decisions & tradeoffs
- **Hawkes over Poisson** (Decision 10): homogeneous Poisson is memoryless — it cannot cluster, so an agent trained on it expects uniform flow and blows up on the first real burst. Non-homogeneous Poisson clusters only on a fixed schedule (intraday seasonality), not endogenously.
- **Hawkes over ITCH replay for *training***: replay is real data but (a) fixed → the agent memorizes the sequence, and (b) counterfactual-blind → the "market" ignores the agent's actions, which is fundamentally wrong for RL. Replay is for *backtesting* a fixed strategy, not training. (This is the clean division of labour between Hawkes and the ITCH parser below.)
- **Ogata thinning over inversion**: exact and simple for the exponential kernel; the analytic inverse-CDF is messier for a time-varying rate.
- **Exponential kernel specifically**: gives the non-increasing-between-events property that makes the dominating-rate bound trivial and cheap.

### Interview Q&A
**Q: Why Hawkes over Poisson for order flow?** Real arrivals cluster (news, stop cascades, momentum ignition). Poisson is memoryless and cannot represent that; a market maker's inventory risk is fundamentally driven by these bursts, so training on Poisson produces an agent that is catastrophically wrong exactly when it matters.

**Q: What is the stationarity condition and what happens if you violate it?** $\alpha < \beta$ (branching ratio $\alpha/\beta < 1$). Each event triggers on average $\alpha/\beta$ children; at ≥ 1 the process is critical/supercritical — the intensity diverges and `Simulate` never terminates cleanly (the mean event count is infinite).

**Q: Why is the dominating rate `Intensity(t) + Alpha`?** Between events the exponential kernel only decays, so intensity peaks right after an event. Adding one $\alpha$ reserves room for the single jump that a newly-accepted event would cause, guaranteeing $\bar\lambda$ bounds the true intensity over the next interval — the correctness requirement for thinning.

**Q: Why thinning at all — why not just draw exponential gaps at the current rate?** The rate *changes* as events accumulate. Sampling at a fixed rate and probabilistically rejecting candidates (accept with $\lambda(t)/\bar\lambda$) reshapes a constant-rate stream into one with the correct time-varying intensity, exactly and without bias.

## ITCH 5.0 Parser

### Purpose
Decode NASDAQ's real market-data feed (ITCH 5.0 binary) into typed Go structs, so historical exchange data can drive the backtester. This is the *historical* counterpart to the Hawkes *synthetic* generator: ITCH replay is the right tool for backtesting a fixed strategy against real order flow (Decision 10).

### The math / wire format
ITCH is an outbound binary protocol. There is no arithmetic, but the framing and encoding rules are the whole game:
- **2-byte length framing**: over SoupBinTCP each message is prefixed with a 2-byte **big-endian** length, followed by exactly that many body bytes. The first body byte is the message-type character. The length prefix is what lets the parser skip an unknown message without knowing its internal layout — it just consumes `length` bytes.
- **Big-endian everywhere**: all multi-byte integers are network byte order. Every field is decoded with `binary.BigEndian.*`.
- **6-byte timestamps**: nanoseconds since midnight, packed into 6 bytes (a uint48). Max ~8.64 × 10¹³ for a 24-hour day fits comfortably in a positive `int64`. Decoded by hand-shifting six bytes.
- **Prices in 1/10000 dollar**: raw prices are `uint32` in units of one ten-thousandth of a dollar. `PriceToCents(raw) = raw / 100` converts to the engine's cents (1/100 dollar). This integer division **truncates** any sub-cent remainder: 150.2549 (raw 1502549) → 15025 cents, silently dropping the 0.0049.
- **Alphanumeric fields** (stock symbols, MPIDs) are ASCII, right-padded with spaces; `trimStock` strips the trailing spaces.

**Message types modeled**: `S` SystemEvent (market-wide start/stop), `A` AddOrder (new visible limit order), `F` AddOrderMPID (AddOrder + market-participant attribution), `E` OrderExecuted (resting order executes at its price), `C` OrderExecutedWithPrice (executes at a *different* price — hidden price improvement), `X` OrderCancel (partial cancel), `D` OrderDelete (full removal), `U` OrderReplace (cancel + re-add with new ref/size/price), `P` TradeNonCross (a hidden-order trade, carries full details). Any other type falls through to **`Unknown{MsgType}`** — the framed body has already been consumed, so the stream stays aligned and decoding continues.

### How it works in code
```go
func (p *Parser) Next() (Message, error) {
	if _, err := io.ReadFull(p.r, p.lenBuf[:]); err != nil {
		if err == io.ErrUnexpectedEOF { return nil, io.ErrUnexpectedEOF }
		return nil, err // clean io.EOF at a message boundary
	}
	length := binary.BigEndian.Uint16(p.lenBuf[:])
	if length == 0 { return nil, fmt.Errorf("feed: zero-length message frame") }
	body := make([]byte, length)
	if _, err := io.ReadFull(p.r, body); err != nil {
		if err == io.EOF { return nil, io.ErrUnexpectedEOF } // truncated frame
		return nil, err
	}
	return decode(body)
}

func PriceToCents(raw uint32) uint64 { return uint64(raw) / 100 }
```
`decode` switches on `body[0]` and dispatches to a per-type decoder; each decoder `checkLen`s the body first (returning a descriptive error, never indexing past the slice) and then reads fixed offsets. The common 11-byte header — `type(1) stockLocate(2) trackingNumber(2) timestamp(6)` — puts each message's payload at offset 11. Every decoded struct satisfies the `Message` interface (`Type() byte`, `Timestamp() int64`); `Unknown.Timestamp()` returns 0 because it carries none.

### Design decisions & tradeoffs
- **Clean EOF only at a message boundary** (Decision 15): a full read failure on the length prefix is a legitimate end (`io.EOF`); a *partial* prefix or a body shorter than promised returns `io.ErrUnexpectedEOF`, so a truncated/corrupt capture is detectable rather than masquerading as a clean end.
- **Unknown fallback via the length prefix** (Decision 15): because the 2-byte prefix delimits every body, the parser needs no per-type size table to skip messages it doesn't model — it consumes `length` bytes and returns `Unknown`. The stream never desyncs.
- **Raw uint32 price retained on the struct** (Decision 15): structs keep the full 1/10000-dollar precision; truncation to cents is explicit and opt-in via `PriceToCents`, so a consumer wanting sub-cent fidelity works with `PriceRaw` directly. Rejected: pre-converting to cents at parse time (would throw away precision the engine can't hold but a research consumer might want).
- **Clarity over zero-allocation**: `Next` allocates a fresh `body` per message. This is analytics ingestion, not the hot path, so per-message allocation is fine — the opposite of the engine's `sync.Pool` discipline.

### Interview Q&A
**Q: Why is ITCH big-endian and length-framed?** Big-endian is network byte order — the convention for wire protocols so heterogeneous machines agree on integer layout. Length framing turns a raw TCP byte stream into discrete messages and, crucially, lets a consumer skip message types it doesn't understand without parsing them — forward compatibility as the exchange adds new types.

**Q: Why keep the raw price and truncate only on demand?** The engine's fixed-point model has no sub-cent representation, but the feed carries 1/10000-dollar precision. Truncating at parse time would irreversibly destroy information a research/analytics consumer might need. Keeping `PriceRaw` and offering `PriceToCents` as an explicit boundary conversion preserves precision until the caller chooses to drop it.

**Q: How does the parser stay aligned when it hits a message type it doesn't model?** The 2-byte length prefix tells it exactly how many bytes the body occupies. It reads and discards those bytes, returns `Unknown{MsgType}`, and the next `Next()` lands cleanly on the following frame — no per-type layout knowledge required.

**Q: What's the difference between `E` and `C`?** `E` (OrderExecuted) is a resting order filling at its own displayed price. `C` (OrderExecutedWithPrice) fills at a *different* price — hidden price improvement — so it carries an extra execution-price field and a printable flag.

## Backtest Engine

### Purpose
Drive the Avellaneda-Stoikov maker through a simulated market and measure how it performs — PnL, Sharpe, and max drawdown — with reproducible, seeded runs. This produces the classical baseline number that the PPO agent is later compared against (Decision 8), and it is the harness in which A-S's mis-calibration robustness is tested.

### The math
**Simulated mid path — arithmetic Brownian motion (ABM)**:

$$ dS = \sigma\sqrt{dt}\,Z, \qquad Z \sim \mathcal N(0,1) $$

Each step the mid moves by `stepStd * rng.NormFloat64()` where `stepStd = Sigma * sqrt(dt)`, clamped at 0. *Arithmetic* (additive) BM, not geometric, because A-S itself is derived under arithmetic-BM prices — using GBM would make the reservation-price algebra inconsistent with the model being tested.

**Fill model — exponential decay with distance**:

$$ P(\text{fill}) = e^{-\kappa\,\delta}, \quad \delta = \text{quote's signed distance from mid} $$

A quote at or through the mid ($\delta \le 0$) fills with probability 1; otherwise fill probability decays exponentially with distance. Each side is an independent Bernoulli draw per step → 0, 1, or 2 fills per step. On a bid hit the maker **buys** (inventory up, cash down); on an ask hit it **sells**.

**Metrics**:
- **Equity** is marked to market each step: $\text{equity} = \text{cash} + \text{inventory}\times\text{mid}$. **PnL** = final equity − initial equity.
- **Sharpe**: per-step simple equity returns $r_i = (\text{equity}_i - \text{equity}_{i-1})/|\text{equity}_{i-1}|$, then $\text{Sharpe} = \frac{\bar r}{\text{stddev}(r)}\sqrt{\text{steps}}$ (annualized-style by $\sqrt{\text{steps}}$). Guarded: a near-constant return series (std < 1e-15) returns 0 rather than blowing up.
- **Max drawdown**: track the running peak of the equity curve and the largest peak-to-trough drop; always ≥ 0.

### How it works in code
```go
stepStd := b.Cfg.Sigma * math.Sqrt(dt) // ABM step
for i := 0; i < steps; i++ {
	timeRemaining := totalTime - float64(i)*dt
	if timeRemaining <= 0 { timeRemaining = dt }
	bid, ask := models.Quotes(mid, inventory, timeRemaining, b.Params)
	bidDist := mid - bid; askDist := ask - mid
	if rng.Float64() < fillProb(bidDist, b.Cfg.FillKappa) {
		inventory += tradeSize; cash -= bid * tradeSize; numTrades++
	}
	if rng.Float64() < fillProb(askDist, b.Cfg.FillKappa) {
		inventory -= tradeSize; cash += ask * tradeSize; numTrades++
	}
	mid += stepStd * rng.NormFloat64()
	if mid < 0 { mid = 0 }
	equity = cash + inventory*mid
	// ... accumulate returns, track peak & drawdown ...
}
```
The whole run is deterministic given a seeded `*rand.Rand` (`TestRunDeterministic` asserts identical `Result` for the same seed). `fillProb` returns 1 for $\delta \le 0$ and `math.Exp(-kappa*delta)` otherwise. Zero-config knobs (`Steps`, `Dt`, `TradeSize`) are clamped to safe defaults so a degenerate config can't panic or divide by zero. Final `Sharpe`/`MaxDrawdown` are NaN/Inf-guarded before return.

### Design decisions & tradeoffs
- **Does NOT import the engine** (Decision 16): the sim is pure float64 dollars. Importing `engine` only to reuse `Side`/`Level` would be dead weight; the backtest is a self-contained analytics harness and the engine stays untouched.
- **True σ split from belief σ** (Decision 16): `Config.Sigma` is the *actual* volatility of the simulated mid path; `ASParams.Sigma` is what the *maker believes*. Keeping them separate lets you deliberately mis-calibrate the maker (e.g. it underestimates vol) and measure the cost — a realistic robustness test and useful as the RL baseline.
- **`FillKappa` separate from `ASParams.Kappa`** (Decision 16): the simulator's fill-decay rate is an environment property, independent of the maker's assumed arrival intensity. Conflating them would let the maker "know" the true fill dynamics.
- **Arithmetic BM, clamped at 0** (Decision 16): matches A-S's derivation and keeps the reservation-price math linear. GBM was rejected on that consistency ground; the ≥0 clamp is a numerical guard for the additive-noise edge case.
- **Sharpe normalized by `|prevEquity|` and guarded**: a flat start means equity begins at 0, so the per-step return base is guarded, and a near-constant series short-circuits to Sharpe 0 to avoid a giant spurious ratio.

### Interview Q&A
**Q: Why arithmetic Brownian motion instead of geometric?** Because the strategy under test — Avellaneda-Stoikov — is *derived* assuming arithmetic BM prices. Simulating with GBM would test the model on a price process it wasn't built for, contaminating the baseline. Consistency with the model's own assumptions is the point of a fair baseline.

**Q: Why split true σ from the maker's belief σ?** To test robustness and mis-calibration. In reality the maker never knows the true volatility. Separating them lets the backtest quantify how much PnL/Sharpe the maker loses when its σ estimate is wrong — and gives the RL agent a meaningful, imperfect baseline to beat.

**Q: Why the `exp(-kappa*delta)` fill model?** It encodes the microstructure fact that quotes closer to the mid fill more readily and quotes far away rarely fill, with a tunable decay. It's also exactly the Poisson-arrival fill assumption A-S uses internally (fill intensity ∝ $e^{-\kappa\delta}$), so the simulation's fill dynamics are consistent with the model's theory.

**Q: How is max drawdown computed and why does it matter?** Track the running peak of the equity curve; drawdown is the largest peak-to-trough drop (always ≥ 0). It measures worst-case capital erosion — a strategy with good PnL but huge drawdown is un-runnable in practice because it would breach risk limits mid-run.

## Gotchas & things that bite in interviews

- **"You used float64 — didn't the rules forbid that?"** The hard rule bans float64 on the *engine price path*. Everything in Phase 2 is analytics; prices convert to float64 dollars at the boundary and the engine never sees a float (Decision 13). Be ready to draw that line precisely.
- **Sample vs. population stddev.** Volatility and Sharpe both use the **n − 1** denominator (unbiased sample variance). Saying "n" is the classic slip.
- **OFI sign convention.** Bids rising and asks *falling* both mean up-pressure; the ask rule is the mirror of the bid rule, and total OFI is $e_b - e_a$. Getting the ask direction backwards inverts the signal.
- **OFI is level-based, not trade-based.** It reads book *changes* (including cancellations), which is why it leads trades. Don't describe it as signed trade volume.
- **Kyle λ degeneracies.** With no variation in order flow, `var(x) = 0` and the slope is undefined → the code returns 0. Also needs ≥ 2 points. Interviewers probe the divide-by-zero guard.
- **λ is a slope with units, not a correlation.** Dollars of impact per unit flow; it equals the inverse of market depth. Don't conflate with a −1..1 correlation.
- **A-S skew direction.** Long inventory → reservation price *below* mid → maker leans to *sell*. The sign of the $q\gamma\sigma^2(T-t)$ term trips people up.
- **Both A-S spread terms.** The full spread has an inventory-risk term *and* a microstructure/adverse-selection term $\frac{2}{\gamma}\ln(1+\gamma/\kappa)$. Forgetting the κ term is common.
- **Hawkes stationarity is $\alpha < \beta$.** Violate it and `Simulate` never terminates cleanly (intensity diverges). Know the branching-ratio intuition ($\alpha/\beta$ = expected children per event).
- **Ogata dominating rate = `Intensity(t) + Alpha`.** Valid *only because* the exponential kernel is non-increasing between events. State that justification.
- **Hawkes for training, ITCH replay for backtesting.** Replay can't be used for RL training (fixed sequence → memorization; counterfactual-blind → doesn't react to the agent). This division of labour is a favourite question.
- **ITCH EOF semantics.** Clean `io.EOF` *only* on a message boundary; a partial prefix or truncated body is `io.ErrUnexpectedEOF`. Corruption must not masquerade as a clean end.
- **`PriceToCents` truncates.** `raw / 100` silently drops the sub-cent remainder (150.2549 → 15025). It's integer division, not rounding — and it's intentional because the engine has no sub-cent representation.
- **Unknown ITCH types don't desync the stream.** The 2-byte length prefix lets the parser skip any unmodeled type and stay aligned — no per-type size table needed.
- **Backtest deliberately doesn't import the engine.** It's a standalone float64 harness (Decision 16). Someone expecting it to reuse the matching engine has the architecture wrong.
- **Two different σ's and two different κ's in the backtest.** `Config.Sigma`/`FillKappa` are the *market's* true dynamics; `ASParams.Sigma`/`Kappa` are the *maker's beliefs*. Conflating them defeats the whole mis-calibration test.
