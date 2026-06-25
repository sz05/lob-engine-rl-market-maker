package main

import (
	"log"
	"net/http"
	"os"

	"github.com/sz05/trading_engine/gateway"
)

func main() {
	// Port is configurable via PORT env. Default 8090 (8080 is often taken by
	// local dev tooling, e.g. the dual-graph MCP server).
	port := os.Getenv("PORT")
	if port == "" {
		port = "8090"
	}
	addr := ":" + port

	srv := gateway.NewServer()
	log.Printf("listening on %s", addr)
	if err := http.ListenAndServe(addr, srv.Handler()); err != nil {
		log.Fatal(err)
	}
}
