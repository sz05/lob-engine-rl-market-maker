# Phase 3 gRPC IPC Contract

`lob.proto` defines the `LOBGateway` service — the low-latency bridge between the
Go matching engine and the Python RL agent (Gymnasium env). Prices on the gRPC
wire are **fixed-point cents (uint64)**, matching the engine's internal
representation (unlike the REST gateway, which uses decimal dollars).

## Generated code

Committed Go stubs live in `../gateway/pb/`:

- `lob.pb.go` — messages
- `lob_grpc.pb.go` — service client/server interfaces

## Regenerating

The C++ `protoc` compiler is **not required**. We use [`buf`](https://buf.build),
which bundles its own protobuf compiler. Only the two Go plugins need to be on
`PATH`.

```sh
# one-time: install codegen tools (Go proxy, no sudo needed)
go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest
go install github.com/bufbuild/buf/cmd/buf@latest

# regenerate (from this proto/ directory)
export PATH="$PATH:$(go env GOPATH)/bin"
buf generate

go mod tidy
go build ./...
```

`buf.gen.yaml` writes output to `../gateway/pb` with `paths=source_relative`.

### If you prefer classic `protoc`

Install the compiler (`apt-get install -y protobuf-compiler`, needs root) plus
the same two Go plugins, then from the repo root:

```sh
protoc \
  --proto_path=proto \
  --go_out=gateway/pb --go_opt=paths=source_relative \
  --go-grpc_out=gateway/pb --go-grpc_opt=paths=source_relative \
  proto/lob.proto
```

## Server

- `gateway/grpc_server.go` — `GRPCServer` wraps the same `map[string]*engine.BookActor`
  as the REST server (`gateway.NewGRPCServer(srv)`).
- `cmd/grpcserver/main.go` — runs it on `:50051` (override with `GRPC_ADDR`).

```sh
go run ./cmd/grpcserver   # LOBGateway on :50051
```
