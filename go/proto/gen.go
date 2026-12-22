// Package proto holds the .proto source. Generated Go code lives in
// proto/cuencapb. Run `go generate ./proto` after editing cuenca.proto.
//
// Requires: protoc, protoc-gen-go, protoc-gen-go-grpc on $PATH.
package proto

//go:generate sh -c "cd .. && protoc --go_out=. --go_opt=module=github.com/mathlib-initiative/cuenca/go --go-grpc_out=. --go-grpc_opt=module=github.com/mathlib-initiative/cuenca/go proto/cuenca.proto"
