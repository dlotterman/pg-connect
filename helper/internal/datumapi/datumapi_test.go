package datumapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	widgets = "widgets.example.com"
	base    = "/apis/resourcemanager.miloapis.com/v1alpha1/projects/p1/control-plane/apis/example.com/v1alpha1/namespaces/default/widgets"
)

func client(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	tok, err := StaticToken("tok\n")
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(s.URL, "p1", "default", tok, s.Client())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRequests(t *testing.T) {
	var got []string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("authorization %q", r.Header.Get("Authorization"))
		}
		got = append(got, fmt.Sprintf("%s %s %s %s", r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), b))
		io.WriteString(w, `{"ok":true}`)
	})
	ctx := context.Background()
	if b, found, err := c.Get(ctx, widgets, "a"); err != nil || !found || string(b) != `{"ok":true}` {
		t.Fatalf("get: %s %v %v", b, found, err)
	}
	if _, err := c.List(ctx, widgets); err != nil {
		t.Fatal(err)
	}
	if err := c.Apply(ctx, widgets, "a", []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, widgets, "a"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"GET " + base + "/a  ", "GET " + base + "  ",
		"PATCH " + base + "/a?fieldManager=pg-connect&force=true application/apply-patch+yaml {\"x\":1}",
		"DELETE " + base + "/a  ",
	}
	if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	// Names that would change the URL never leave the process.
	for _, n := range []string{"../x", "a/b", "a?b", "A", ""} {
		if err := c.Delete(ctx, widgets, n); err == nil {
			t.Errorf("delete %q accepted", n)
		}
	}
	if len(got) != 4 {
		t.Fatalf("a bad name was sent: %q", got[4:])
	}
}

func TestNotFound(t *testing.T) {
	msg := ""
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, msg)
	})
	ctx := context.Background()
	msg = `{"message":"widgets.example.com \"a\" not found"}`
	if _, found, err := c.Get(ctx, widgets, "a"); found || err != nil {
		t.Fatalf("missing object: %v %v", found, err)
	}
	if err := c.Delete(ctx, widgets, "a"); err != nil {
		t.Fatalf("delete of a missing object: %v", err)
	}
	// The API group itself is missing: not "create it", but an error.
	for _, msg = range []string{"404 page not found", `{"message":"the server could not find the requested resource"}`} {
		if _, _, err := c.Get(ctx, widgets, "a"); err == nil {
			t.Fatalf("%s: no error", msg)
		}
	}
}

func TestErrors(t *testing.T) {
	code, body := 0, ""
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if code == 307 {
			w.Header().Set("Location", "https://elsewhere.invalid/")
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	})
	for _, x := range []struct {
		code       int
		body, want string
	}{
		{403, `{"message":"no"}`, "HTTP 403: no (check the project"},
		{401, `{}`, "may have expired"},
		{502, "<html>proxy</html>", "HTTP 502"},
		{307, "", "HTTP 307"}, // not followed
	} {
		code, body = x.code, x.body
		_, err := c.List(context.Background(), widgets)
		if err == nil || !strings.Contains(err.Error(), x.want) || strings.Contains(err.Error(), "tok ") || strings.Contains(err.Error(), "<html>") {
			t.Errorf("%d: %v", x.code, err)
		}
	}
}

func TestNewRefuses(t *testing.T) {
	tok, _ := StaticToken("t")
	for _, x := range [][3]string{{"http://h", "p", "d"}, {"https://u:p@h", "p", "d"}, {"https://h?x=1", "p", "d"}, {"h", "p", "d"},
		{"https://h", "../p", "d"}, {"https://h", "", "d"}, {"https://h", "p", "a/b"}} {
		if _, err := New(x[0], x[1], x[2], tok, nil); err == nil {
			t.Errorf("%v accepted", x)
		}
	}
}

func saFile(t *testing.T, key any, over map[string]string) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{"type": serviceAccountType, "api_endpoint": "https://api.example.com", "token_uri": "https://auth.example.com/token",
		"scope": "s", "client_id": "cid", "private_key_id": "kid1", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}
	for k, v := range over {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func TestServiceAccount(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	exchanges, refuse := 0, ""
	ids := map[string]bool{}
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			if r.Header.Get("Authorization") == "Bearer "+refuse {
				w.WriteHeader(401)
				return
			}
			io.WriteString(w, r.Header.Get("Authorization"))
			return
		}
		r.ParseForm()
		if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || r.Form.Get("scope") != "s1 s2" {
			t.Errorf("form %v %v", r.Form.Get("grant_type"), r.Form.Get("scope"))
		}
		a, err := jwt.ParseSigned(r.Form.Get("assertion"), []jose.SignatureAlgorithm{jose.RS256})
		if err != nil {
			t.Error(err)
			return
		}
		var cl jwt.Claims
		if err := a.Claims(&key.PublicKey, &cl); err != nil {
			t.Error(err)
		}
		if a.Headers[0].KeyID != "kid1" || cl.Issuer != "cid" || cl.Subject != "cid" || !cl.Audience.Contains(srv.URL) || len(cl.Audience) != 1 ||
			cl.Expiry.Time().Sub(cl.IssuedAt.Time()) != time.Minute || ids[cl.ID] {
			t.Errorf("claims %+v header %+v", cl, a.Headers[0])
		}
		ids[cl.ID] = true
		exchanges++
		fmt.Fprintf(w, `{"access_token":"t%d","expires_in":3600}`, exchanges)
	}))
	defer srv.Close()
	sa, err := ParseServiceAccount(saFile(t, key, map[string]string{"token_uri": srv.URL + "/token", "scope": "s1 s2"}), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	sa.now = func() time.Time { return now }
	c, err := New(srv.URL, "p1", "default", sa, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		b, err := c.List(context.Background(), widgets)
		if err != nil || string(b) != "Bearer "+want {
			t.Fatalf("got %q %v, want %s", b, err, want)
		}
	}
	check("t1")
	check("t1") // reused
	now = now.Add(59*time.Minute + time.Second)
	check("t2") // about to expire
	refuse = "t2"
	check("t3") // refused: exchanged once more
}

// The portal's file has no token_uri and no api_endpoint.
func TestServiceAccountPortalFile(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	sa, err := ParseServiceAccount(saFile(t, key, map[string]string{"token_uri": "", "api_endpoint": "", "scope": ""}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if sa.tokenURL != defaultTokenURL || sa.issuer != "https://auth.datum.net" || sa.scope != defaultScope || sa.APIURL != "" {
		t.Fatalf("%s %s %s %s", sa.tokenURL, sa.issuer, sa.scope, sa.APIURL)
	}
}

func TestServiceAccountRefuses(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	for name, b := range map[string][]byte{
		"type":             saFile(t, key, map[string]string{"type": "connector"}),
		"client_id":        saFile(t, key, map[string]string{"client_id": ""}),
		"token_uri":        saFile(t, key, map[string]string{"token_uri": "http://auth.example.com/token", "scope": "s"}),
		"api_endpoint":     saFile(t, key, map[string]string{"api_endpoint": "http://api.example.com", "token_uri": ""}),
		"scope is missing": saFile(t, key, map[string]string{"scope": ""}), // not production, so no default
		"not PEM":          saFile(t, key, map[string]string{"private_key": "SECRET"}),
		"not an RSA key":   saFile(t, ec, nil),
		"JSON credential":  []byte("SECRET"),
	} {
		_, err := ParseServiceAccount(b, nil)
		if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", name, err)
		}
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":"invalid_grant","error_description":"unknown key"}`)
	}))
	defer srv.Close()
	sa, err := ParseServiceAccount(saFile(t, key, map[string]string{"token_uri": srv.URL, "scope": "s"}), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sa.Token(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 400: invalid_grant unknown key") {
		t.Fatal(err)
	}
}
