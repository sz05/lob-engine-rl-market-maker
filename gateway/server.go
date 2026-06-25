package gateway

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"

	"github.com/sz05/trading_engine/engine"
)

// symbols is the hardcoded universe of instruments. Each gets its own BookActor.
var symbols = []string{"AAPL", "MSFT", "GOOG", "TSLA", "AMZN"}

// Server holds one started BookActor per symbol and serves the HTTP API.
type Server struct {
	books   map[string]*engine.BookActor
	symbols []string
}

// NewServer creates and Start()s one BookActor per symbol.
func NewServer() *Server {
	s := &Server{
		books:   make(map[string]*engine.BookActor, len(symbols)),
		symbols: symbols,
	}
	for _, sym := range symbols {
		actor := engine.NewBookActor(sym)
		actor.Start()
		s.books[sym] = actor
	}
	return s
}

// ---- fixed-point helpers (prices are uint64 cents; JSON is decimal dollars) ----

func centsToDollars(cents uint64) float64 {
	return float64(cents) / 100.0
}

func dollarsToCents(dollars float64) uint64 {
	return uint64(math.Round(dollars * 100.0))
}

// ---- side / type string mapping ----

func parseSide(s string) (engine.Side, bool) {
	switch s {
	case "buy":
		return engine.Buy, true
	case "sell":
		return engine.Sell, true
	}
	return 0, false
}

func sideString(sd engine.Side) string {
	if sd == engine.Sell {
		return "sell"
	}
	return "buy"
}

func parseOrderType(t string) (engine.OrderType, bool) {
	switch t {
	case "limit":
		return engine.Limit, true
	case "market":
		return engine.Market, true
	case "ioc":
		return engine.IOC, true
	case "fok":
		return engine.FOK, true
	case "gtc":
		return engine.GTC, true
	case "postonly":
		return engine.PostOnly, true
	case "iceberg":
		return engine.Iceberg, true
	}
	return 0, false
}

// ---- JSON wire types ----

type levelJSON struct {
	Price  float64 `json:"price"`
	Volume uint64  `json:"volume"`
}

type bookJSON struct {
	Symbol    string      `json:"symbol"`
	Bids      []levelJSON `json:"bids"`
	Asks      []levelJSON `json:"asks"`
	LastTrade *float64    `json:"lastTrade"`
	Spread    float64     `json:"spread"`
}

type orderRequest struct {
	Symbol   string  `json:"symbol"`
	Side     string  `json:"side"`
	Type     string  `json:"type"`
	Price    float64 `json:"price"`
	Quantity uint64  `json:"quantity"`
}

type orderTradeJSON struct {
	Price    float64 `json:"price"`
	Quantity uint64  `json:"quantity"`
}

type orderResponse struct {
	OrderID uint64           `json:"orderId"`
	Status  string           `json:"status"`
	Filled  uint64           `json:"filled"`
	Trades  []orderTradeJSON `json:"trades"`
}

type recentTradeJSON struct {
	Price     float64 `json:"price"`
	Quantity  uint64  `json:"quantity"`
	TakerSide string  `json:"takerSide"`
	Timestamp int64   `json:"timestamp"`
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func setCORS(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type")
}

// corsMiddleware applies permissive CORS headers and short-circuits OPTIONS preflight.
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setCORS(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Handler returns the fully-routed HTTP handler (Go 1.22+ ServeMux patterns).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/symbols", s.handleSymbols)
	mux.HandleFunc("GET /api/book/{symbol}", s.handleBook)
	mux.HandleFunc("POST /api/orders", s.handlePostOrder)
	mux.HandleFunc("DELETE /api/orders/{id}", s.handleCancelOrder)
	mux.HandleFunc("GET /api/trades/{symbol}", s.handleTrades)

	return corsMiddleware(mux)
}

func (s *Server) handleSymbols(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.symbols)
}

func (s *Server) handleBook(w http.ResponseWriter, r *http.Request) {
	sym := r.PathValue("symbol")
	actor, ok := s.books[sym]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown symbol: "+sym)
		return
	}

	depth := parseIntDefault(r.URL.Query().Get("depth"), 10)
	if depth <= 0 {
		depth = 10
	}

	snap := actor.Snapshot(depth)

	resp := bookJSON{
		Symbol: snap.Symbol,
		Bids:   make([]levelJSON, 0, len(snap.Bids)),
		Asks:   make([]levelJSON, 0, len(snap.Asks)),
	}
	for _, lv := range snap.Bids {
		resp.Bids = append(resp.Bids, levelJSON{Price: centsToDollars(lv.Price), Volume: lv.Volume})
	}
	for _, lv := range snap.Asks {
		resp.Asks = append(resp.Asks, levelJSON{Price: centsToDollars(lv.Price), Volume: lv.Volume})
	}
	if snap.HasLast {
		d := centsToDollars(snap.LastTrade)
		resp.LastTrade = &d
	}
	if snap.HasSpread {
		resp.Spread = centsToDollars(snap.Spread)
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePostOrder(w http.ResponseWriter, r *http.Request) {
	var req orderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	actor, ok := s.books[req.Symbol]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown symbol: "+req.Symbol)
		return
	}

	side, ok := parseSide(req.Side)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid side: "+req.Side)
		return
	}

	otype, ok := parseOrderType(req.Type)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid type: "+req.Type)
		return
	}

	order := &engine.Order{
		Symbol:   req.Symbol,
		Side:     side,
		Type:     otype,
		Price:    dollarsToCents(req.Price),
		Quantity: req.Quantity,
	}

	res := actor.Submit(order)

	resp := orderResponse{
		OrderID: res.OrderID,
		Status:  res.Status.String(),
		Filled:  res.Filled,
		Trades:  make([]orderTradeJSON, 0, len(res.Trades)),
	}
	for _, t := range res.Trades {
		resp.Trades = append(resp.Trades, orderTradeJSON{
			Price:    centsToDollars(t.Price),
			Quantity: t.Quantity,
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCancelOrder(w http.ResponseWriter, r *http.Request) {
	sym := r.URL.Query().Get("symbol")
	actor, ok := s.books[sym]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown symbol: "+sym)
		return
	}

	idStr := r.PathValue("id")
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid order id: "+idStr)
		return
	}

	res := actor.Cancel(id)
	cancelled := res.Status.String() == "cancelled"

	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": cancelled})
}

func (s *Server) handleTrades(w http.ResponseWriter, r *http.Request) {
	sym := r.PathValue("symbol")
	actor, ok := s.books[sym]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown symbol: "+sym)
		return
	}

	limit := parseIntDefault(r.URL.Query().Get("limit"), 50)
	if limit <= 0 {
		limit = 50
	}

	trades := actor.RecentTrades(limit)
	out := make([]recentTradeJSON, 0, len(trades))
	for _, t := range trades {
		out = append(out, recentTradeJSON{
			Price:     centsToDollars(t.Price),
			Quantity:  t.Quantity,
			TakerSide: sideString(t.TakerSide),
			Timestamp: t.Timestamp,
		})
	}

	writeJSON(w, http.StatusOK, out)
}

func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
