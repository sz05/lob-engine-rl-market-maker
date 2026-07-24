package gateway

import (
	"context"
	"time"

	"github.com/sz05/trading_engine/engine"
	"github.com/sz05/trading_engine/gateway/pb"
	"github.com/sz05/trading_engine/models"
)

// GRPCServer is the Phase 3 IPC bridge. It wraps the SAME map[string]*engine.BookActor
// that the REST Server owns, so gRPC and REST share one set of matching engines.
//
// Unlike the REST gateway, the gRPC wire carries prices in fixed-point cents
// (uint64) end-to-end — matching the engine's internal representation — so there
// is no float rounding between the RL agent and the book.
type GRPCServer struct {
	pb.UnimplementedLOBGatewayServer

	srv          *Server
	streamPeriod time.Duration
}

// NewGRPCServer builds a gRPC server backed by the given REST Server's actors.
// Pass the same *Server used by the HTTP handler to share engine state.
func NewGRPCServer(srv *Server) *GRPCServer {
	return &GRPCServer{
		srv:          srv,
		streamPeriod: 100 * time.Millisecond,
	}
}

// PlaceOrder submits an order to the matching engine. Price is fixed-point cents.
func (g *GRPCServer) PlaceOrder(_ context.Context, req *pb.OrderRequest) (*pb.OrderResponse, error) {
	actor, ok := g.srv.books[req.GetSymbol()]
	if !ok {
		return &pb.OrderResponse{Status: "unknown_symbol"}, nil
	}

	side, ok := parseSide(req.GetSide())
	if !ok {
		return &pb.OrderResponse{Status: "invalid_side"}, nil
	}
	otype, ok := parseOrderType(req.GetType())
	if !ok {
		return &pb.OrderResponse{Status: "invalid_type"}, nil
	}

	order := &engine.Order{
		Symbol:   req.GetSymbol(),
		Side:     side,
		Type:     otype,
		Price:    req.GetPrice(), // already fixed-point cents on the gRPC wire
		Quantity: req.GetQuantity(),
	}

	res := actor.Submit(order)

	resp := &pb.OrderResponse{
		OrderId: res.OrderID,
		Status:  res.Status.String(),
		Filled:  res.Filled,
		Fills:   make([]*pb.Fill, 0, len(res.Trades)),
	}
	for _, t := range res.Trades {
		resp.Fills = append(resp.Fills, &pb.Fill{
			Price:    t.Price,
			Quantity: t.Quantity,
		})
	}
	return resp, nil
}

// CancelOrder removes a resting order by ID.
func (g *GRPCServer) CancelOrder(_ context.Context, req *pb.CancelRequest) (*pb.CancelResponse, error) {
	actor, ok := g.srv.books[req.GetSymbol()]
	if !ok {
		return &pb.CancelResponse{Cancelled: false}, nil
	}
	res := actor.Cancel(req.GetOrderId())
	return &pb.CancelResponse{Cancelled: res.Status.String() == "cancelled"}, nil
}

// StreamMarket pushes MarketData snapshots on a fixed cadence until the client
// disconnects or the server context is cancelled.
//
// It streams the first symbol's book as the canonical observation source for the
// single-instrument RL environment. OFI and Kyle's lambda are computed live from
// rolling calculators (models package) fed by successive snapshots and the trade
// tape — the calculators live here in the gateway rather than the engine because
// models imports engine (importing it back into engine would cycle). Spread /
// mid_price / timestamp are live. Inventory and time_remaining are owned by the
// RL env, not the engine, so they are left at zero here.
func (g *GRPCServer) StreamMarket(_ *pb.Empty, stream pb.LOBGateway_StreamMarketServer) error {
	if len(g.srv.symbols) == 0 {
		return nil
	}
	ms := newMarketStream(g.srv.books[g.srv.symbols[0]])

	ticker := time.NewTicker(g.streamPeriod)
	defer ticker.Stop()

	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := stream.Send(ms.build()); err != nil {
				return err
			}
		}
	}
}

// marketStream holds the rolling analytics state for one StreamMarket client so
// OFI/Kyle are computed over that stream's observation history.
type marketStream struct {
	actor   *engine.BookActor
	ofi     *models.OFICalculator
	kyle    *models.KyleEstimator
	prevMid uint64
	lastTs  int64 // timestamp cursor into the trade tape
}

func newMarketStream(actor *engine.BookActor) *marketStream {
	return &marketStream{
		actor: actor,
		ofi:   models.NewOFICalculator(5),
		kyle:  models.NewKyleEstimator(50),
	}
}

// build assembles a live observation. Prices stay in fixed-point cents.
func (ms *marketStream) build() *pb.MarketData {
	snap := ms.actor.Snapshot(10)

	var mid, spread uint64
	if len(snap.Bids) > 0 && len(snap.Asks) > 0 {
		mid = (snap.Bids[0].Price + snap.Asks[0].Price) / 2
	}
	if snap.HasSpread {
		spread = snap.Spread
	}

	// OFI over the top-N book deltas since the last tick.
	ofi := ms.ofi.Update(snap.Bids, snap.Asks)

	// Net signed aggressor volume on the tape since the last tick (buy +, sell -).
	var signedFlow float64
	newMax := ms.lastTs
	for _, t := range ms.actor.RecentTrades(200) {
		if t.Timestamp <= ms.lastTs {
			continue
		}
		if t.TakerSide == engine.Buy {
			signedFlow += float64(t.Quantity)
		} else {
			signedFlow -= float64(t.Quantity)
		}
		if t.Timestamp > newMax {
			newMax = t.Timestamp
		}
	}
	ms.lastTs = newMax

	// Kyle lambda: regress mid moves (dollars) on signed order flow.
	if mid > 0 {
		if ms.prevMid != 0 {
			dMid := (float64(mid) - float64(ms.prevMid)) / 100.0
			ms.kyle.Update(dMid, signedFlow)
		}
		ms.prevMid = mid
	}

	return &pb.MarketData{
		Ofi:           ofi,
		KyleLambda:    ms.kyle.Lambda(),
		Spread:        spread,
		MidPrice:      mid,
		Inventory:     0, // owned by the RL env, not the engine
		TimeRemaining: 0, // owned by the RL env, not the engine
		TimestampNs:   time.Now().UnixNano(),
	}
}
