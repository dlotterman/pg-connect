//go:build harness

package main

import (
	"fmt"

	"go.datum.net/connect-go/masque/masquetest"
)

func endReason(p *masquetest.Provider, n uint64) string {
	p.EndSessionWithReason(n)
	return fmt.Sprintf("OK reason=%d", n)
}

func requests(p *masquetest.Provider) string {
	var out string
	for i, r := range p.Requests() {
		id := r.Header.Get("Galactic-Client-Id")
		if len(id) > 8 {
			id = id[:8]
		}
		out += fmt.Sprintf("#%d %s status=%d client=%s;", i+1, r.HTTP, r.Status, id)
	}
	return out
}
