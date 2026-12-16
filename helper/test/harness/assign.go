//go:build harness

package main

import (
	"net/netip"

	"go.datum.net/connect-go/masque/masquetest"
)

func assign(p *masquetest.Provider, prefix netip.Prefix) error { return p.Assign(prefix) }
