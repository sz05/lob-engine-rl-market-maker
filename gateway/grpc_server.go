package gateway

import (
	"context"
	"time"

	"github.com/sz05/trading_engine/engine"
	"github.com/sz05/trading_engine/gateway/pb"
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
// This streams the first symbol's book as the canonical observation source for
// the single-instrument RL environment. OFI and Kyle's lambda are currently
// zero-stubbed: wiring the models package (which needs a rolling event history
// the actor does not yet expose) is deferred. Spread / mid_price / timestamp are
// live. Inventory and time_remaining are owned by the RL env, not the engine, so
// they are left at zero here and filled in by the agent side.
func (g *GRPCServer) StreamMarket(_ *pb.Empty, stream pb.LOBGateway_StreamMarketServer) error {
	if len(g.srv.symbols) == 0 {
		return nil
	}
	actor := g.srv.books[g.srv.symbols[0]]

	ticker := time.NewTicker(g.streamPeriod)
	defer ticker.Stop()

	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			md := buildMarketData(actor)
			if err := stream.Send(md); err != nil {
				return err
			}
		}
	}
}

// buildMarketData assembles an observation from a book snapshot. Prices stay in
// fixed-point cents. OFI / Kyle lambda are zero-stubbed (see StreamMarket doc).
func buildMarketData(actor *engine.BookActor) *pb.MarketData {
	snap := actor.Snapshot(10)

	var mid, spread uint64
	if len(snap.Bids) > 0 && len(snap.Asks) > 0 {
		bestBid := snap.Bids[0].Price
		bestAsk := snap.Asks[0].Price
		mid = (bestBid + bestAsk) / 2
	}
	if snap.HasSpread {
		spread = snap.Spread
	}

	return &pb.MarketData{
		Ofi:           0, // TODO: wire models.OFI once actor exposes level deltas
		KyleLambda:    0, // TODO: wire models.Kyle rolling regression
		Spread:        spread,
		MidPrice:      mid,
		Inventory:     0, // owned by the RL env, not the engine
		TimeRemaining: 0, // owned by the RL env, not the engine
		TimestampNs:   time.Now().UnixNano(),
	}
}
