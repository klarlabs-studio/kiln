module go.klarlabs.de/kiln

go 1.26.0

// The language floor above is what consumers must meet. It is 1.26 because
// the fixed releases of golang.org/x/net (v0.62+) and go.opentelemetry.io/otel
// (v1.47+) declare it; staying on 1.25 meant staying on vulnerable versions.
//
// The toolchain below is what the Go command actually builds with, and it is a
// different question: a .0 release trails its patch releases, and govulncheck
// has reported reachable call paths into the standard library of an unpatched
// toolchain before (asn1.Unmarshal, tls.Conn.Write, template.Template.Execute).
//
// CI resolves the toolchain from this file, so without this line every release
// carries those vulnerabilities: kiln 0.4.1 reported go1.25.0 under
// `go version -m`. Raising the go directive instead would fix the artifact and
// raise the floor for anything importing this module, which is a cost with no
// matching benefit.
//
// The Dockerfile's build stage must use the same Go minor: the golang images
// set GOTOOLCHAIN=local, so this line does not reach into them
// (internal/arch/toolchain_test.go).
toolchain go1.27.5

require (
	filippo.io/age v1.4.0
	go.klarlabs.de/bolt v1.7.0
	go.klarlabs.de/fortify v1.10.0
	go.klarlabs.de/mcp v1.31.0
	golang.org/x/crypto v0.62.0
	golang.org/x/sys v0.51.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	filippo.io/hpke v0.4.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/gorilla/websocket v1.5.4-0.20250319132907-e064f32e3674 // indirect
	go.klarlabs.de/mote v1.31.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/otel/metric v1.48.0 // indirect
	go.opentelemetry.io/otel/sdk v1.48.0 // indirect
	go.opentelemetry.io/otel/sdk/metric v1.48.0 // indirect
	go.opentelemetry.io/otel/trace v1.48.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260630182238-925bb5da69e7 // indirect
	google.golang.org/grpc v1.83.2 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)
