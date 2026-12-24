module github.com/spooled-cloud/spooled-sdk-go

go 1.26.0

// v1.0.10 had release activity on more than one tag target, making its
// provenance ambiguous after the pushed tag was moved. Keep it retracted and
// use v1.0.11 or newer; never move an externally visible module tag.
retract v1.0.10

require (
	github.com/coder/websocket v1.8.17
	google.golang.org/grpc v1.86.0
	google.golang.org/protobuf v1.36.12
)

require (
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260921155816-b14227669459 // indirect
)
