// Test-only module file: the public go.mod plus a replace that points connect-go at
// third_party/connect-go, the same pinned commit with the masquetest test hooks
// applied (patches/, fetched by fetch-deps.sh). Every build or test with the
// harness tag uses -modfile=go.harness.mod; production builds never do.
module pg-connect/helper

go 1.27.4

require (
	github.com/go-jose/go-jose/v4 v4.1.9
	go.datum.net/connect-go v0.0.0-20261210025906-a1272fbd0701
	golang.org/x/sys v0.50.0
	golang.zx2c4.com/wireguard v0.0.0-20261024220952-b3bc704ef0ee
	gvisor.dev/gvisor v0.0.0-20250503011706-39ed1f5ac29c
)

require (
	github.com/dunglas/httpsfv v1.1.1 // indirect
	github.com/google/btree v1.1.2 // indirect
	github.com/quic-go/connect-ip-go v0.8.0 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/quic-go/quic-go v0.66.0 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/crypto v0.59.0 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	golang.org/x/time v0.7.0 // indirect
	golang.zx2c4.com/wintun v0.0.0-20230126152724-0fa3db229ce2 // indirect
)

replace go.datum.net/connect-go => ./third_party/connect-go
