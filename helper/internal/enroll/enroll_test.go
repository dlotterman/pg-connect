package enroll

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// readyBinding is the shape of a Ready managed-network-v1 binding as seen in
// production on 2026-12-16 (docs/research/connect-findings.md).
const readyBinding = `{
 "metadata": {"generation": 1},
 "spec": {"connectorRef": "db1", "gatewayRef": "gw", "networkRef": "default"},
 "status": {
  "observedGeneration": 1,
  "conditions": [{"type": "Ready", "status": "True", "reason": "Authorized"}],
  "location": "us-central-1",
  "networkPlan": {"expectedPrefix": "fd12:3456:789a::5:0:0/96", "destinationPrefixes": ["fd12:3456:789a::/48", "fd53::53/128"], "mtu": 1280},
  "transport": {"type": "masque.connect.datum.net/v1", "authority": "gw-1.masque.datumconnect.net",
   "vpcSelector": "ns-1/default-us-central-1", "transports": ["h3", "h2"]}
 }}`

func TestSettingsFromReadyBinding(t *testing.T) {
	var b Binding
	if err := json.Unmarshal([]byte(readyBinding), &b); err != nil {
		t.Fatal(err)
	}
	s, err := b.Settings()
	if err != nil {
		t.Fatal(err)
	}
	if s.Address.String() != "fd12:3456:789a::5:0:1" || s.Prefix.String() != "fd12:3456:789a::5:0:0/96" ||
		s.Authority != "gw-1.masque.datumconnect.net" || s.VPC != "ns-1/default-us-central-1" ||
		s.MTU != 1280 || len(s.Routes) != 2 || s.Location != "us-central-1" {
		t.Fatalf("%+v", s)
	}
	conf := s.Conf("/srv/pgc/key", "line one\nline two")
	for _, want := range []string{"# line one\n# line two\n", "pg_connect.key_file = '/srv/pgc/key'\n",
		"pg_connect.authority = 'gw-1.masque.datumconnect.net'\n", "pg_connect.vpc = 'ns-1/default-us-central-1'\n"} {
		if !strings.Contains(conf, want) {
			t.Errorf("conf lacks %q:\n%s", want, conf)
		}
	}
	if got, want := s.SQL("line one\nline two"), "-- line one\n-- line two\n"+
		"SELECT pg_connect_configure(authority => 'gw-1.masque.datumconnect.net', vpc => 'ns-1/default-us-central-1');\n"; got != want {
		t.Errorf("SQL:\n%s\nwant:\n%s", got, want)
	}
	s.VPC = "o'brien/x"
	if got := s.SQL(""); !strings.Contains(got, "vpc => 'o''brien/x'") {
		t.Errorf("quote not doubled:\n%s", got)
	}
}

func TestSettingsRefusals(t *testing.T) {
	mut := func(f func(*Binding)) *Binding {
		var b Binding
		if err := json.Unmarshal([]byte(readyBinding), &b); err != nil {
			t.Fatal(err)
		}
		f(&b)
		return &b
	}
	for name, b := range map[string]*Binding{
		"not ready":    mut(func(b *Binding) { b.Status.Conditions[0].Status = "False" }),
		"no condition": mut(func(b *Binding) { b.Status.Conditions = nil }),
		"no prefix":    mut(func(b *Binding) { b.Status.NetworkPlan.ExpectedPrefix = "" }),
		"v4 prefix":    mut(func(b *Binding) { b.Status.NetworkPlan.ExpectedPrefix = "10.0.0.0/24" }),
		"bad vpc":      mut(func(b *Binding) { b.Status.Transport.VPCSelector = "novpcslash" }),
		"quote":        mut(func(b *Binding) { b.Status.Transport.Authority = "a'b" }),
		"other type":   mut(func(b *Binding) { b.Status.Transport.Type = "iroh" }),
	} {
		if _, err := b.Settings(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var empty Binding
	if !empty.Unreconciled() {
		t.Error("a binding with no status should be unreconciled")
	}
}

func TestNewKeyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "key")
	pub, err := NewKeyFile(p)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	b, _ := os.ReadFile(p)
	seed, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatalf("key file is not 64 hex characters")
	}
	if !ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey).Equal(pub) {
		t.Fatal("public key does not match the seed")
	}
	if _, err := NewKeyFile(p); err == nil {
		t.Fatal("overwrote an existing key file")
	}
	if PublicKeyHex(pub) != strings.ToLower(PublicKeyHex(pub)) || len(PublicKeyHex(pub)) != 64 {
		t.Fatal("public key hex")
	}
}

func TestManifests(t *testing.T) {
	var c, g, b map[string]any
	pub := make(ed25519.PublicKey, 32)
	json.Unmarshal(ConnectorManifest("default", "db1", pub), &c)
	json.Unmarshal(GatewayManifest("default", "gw", "default"), &g)
	json.Unmarshal(BindingManifest("default", "db1", "db1", "gw", "default"), &b)
	if c["kind"] != "Connector" || c["spec"].(map[string]any)["classRef"] != ConnectorClass ||
		c["apiVersion"] != "connect.datumapis.com/v1alpha1" {
		t.Errorf("connector %v", c)
	}
	if g["spec"].(map[string]any)["contractVersion"] != GatewayContract {
		t.Errorf("gateway %v", g)
	}
	bs := b["spec"].(map[string]any)
	if bs["connectorRef"] != "db1" || bs["gatewayRef"] != "gw" || bs["networkRef"] != "default" {
		t.Errorf("binding %v", b)
	}
}

// contractFile reads a file that the SQL functions are tested against too
// (test/contract, mounted at PGC_CONTRACT_DIR in the test container).
func contractFile(t *testing.T, name string, v any) {
	t.Helper()
	dir := os.Getenv("PGC_CONTRACT_DIR")
	if dir == "" {
		dir = filepath.Join("..", "..", "..", "test", "contract")
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("contract file: %v", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// The manifests pg_connect_registration() makes must stay the ones register makes.
func TestRegistrationContract(t *testing.T) {
	var c struct {
		Args struct {
			Name, Gateway, Network, Namespace string
			PublicKey                         string `json:"public_key"`
		}
		Objects []map[string]any
	}
	contractFile(t, "registration.json", &c)
	pub, err := ParsePublicKey(c.Args.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	a := c.Args
	for i, m := range [][]byte{ConnectorManifest(a.Namespace, a.Name, pub), BindingManifest(a.Namespace, a.Name, a.Name, a.Gateway, a.Network)} {
		var got map[string]any
		if err := json.Unmarshal(m, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, c.Objects[i]) {
			t.Errorf("object %d:\n got %v\nwant %v", i, got, c.Objects[i])
		}
	}
}

// register and pg_connect_configure_from() read the same settings from a binding.
func TestBindingContract(t *testing.T) {
	var c struct {
		Binding  json.RawMessage
		Settings struct{ Authority, VPC, Address string }
	}
	contractFile(t, "binding-ready.json", &c)
	var b Binding
	if err := json.Unmarshal(c.Binding, &b); err != nil {
		t.Fatal(err)
	}
	s, err := b.Settings()
	if err != nil {
		t.Fatal(err)
	}
	if s.Authority != c.Settings.Authority || s.VPC != c.Settings.VPC || s.Address.String() != c.Settings.Address {
		t.Errorf("got %+v, want %+v", s, c.Settings)
	}
}
