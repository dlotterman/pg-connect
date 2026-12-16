//go:build testhooks

package oauth

import (
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
)

// The proxy variable is set before any HTTP use: Go reads the proxy
// environment once per process. Loopback targets are never proxied by Go, so
// only the issuer.test case goes through it.
var (
	proxyMu       sync.Mutex
	proxyConnects []string
	proxyAddr     string
)

func TestMain(m *testing.M) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	proxyAddr = ln.Addr().String()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", 405)
			return
		}
		proxyMu.Lock()
		proxyConnects = append(proxyConnects, r.Host)
		target := proxyTargets[r.Host]
		proxyMu.Unlock()
		if target == "" {
			http.Error(w, "unknown target", 502)
			return
		}
		up, err := net.Dial("tcp", target)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		hj, _ := w.(http.Hijacker)
		w.WriteHeader(200)
		c, _, _ := hj.Hijack()
		go func() { io.Copy(up, c); up.Close() }()
		go func() { io.Copy(c, up); c.Close() }()
	})}
	go srv.Serve(ln)
	os.Setenv("HTTPS_PROXY", "http://"+proxyAddr)
	os.Setenv("https_proxy", "http://"+proxyAddr)
	os.Unsetenv("NO_PROXY")
	os.Unsetenv("no_proxy")
	os.Exit(m.Run())
}

var proxyTargets = map[string]string{}
