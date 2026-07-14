// Command grpcserver runs the Phase 3 gRPC IPC bridge on :50051.
//
// It shares engine state with the REST gateway by constructing the same
// gateway.Server (one BookActor per symbol). Run this alongside (or instead of)
// cmd/server to give the Python RL agent a low-latency, fixed-point wire.
package main

import (
	"log"
	"net"
	"os"

	"google.golang.org/grpc"

	"github.com/sz05/trading_engine/gateway"
	"github.com/sz05/trading_engine/gateway/pb"
)

func main() {
	addr := os.Getenv("GRPC_ADDR")
	if addr == "" {
		addr = ":50051"
	}

	lis, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("grpcserver: listen %s: %v", addr, err)
	}

	srv := gateway.NewServer() // starts one BookActor per symbol
	grpcSrv := grpc.NewServer()
	pb.RegisterLOBGatewayServer(grpcSrv, gateway.NewGRPCServer(srv))

	log.Printf("grpcserver: LOBGateway listening on %s", addr)
	if err := grpcSrv.Serve(lis); err != nil {
		log.Fatalf("grpcserver: serve: %v", err)
	}
}
