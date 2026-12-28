package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pg-connect/helper/internal/enroll"
)

// fakeAPI is an in-memory Connect API with a tiny controller: each get moves
// objects towards Ready as directed by the test.
type fakeAPI struct {
	mu      sync.Mutex
	objs    map[string]map[string]any // res/name -> object
	applies []string
	deletes []string
	// bindingReadyAfter is how many gets of a fresh binding return no status.
	bindingReadyAfter int
	bindingGets       int
	neverReconcile    bool
	// staleGets is how many gets keep showing the status of an older
	// generation after a spec change, before the controller catches up.
	staleGets int
	// gatewayStatus overrides authority and prefix per gateway.
	gatewayStatus map[string][2]string
}

func genOf(o map[string]any) int64 {
	m, _ := o["metadata"].(map[string]any)
	g, _ := m["generation"].(float64)
	if g == 0 {
		gi, _ := m["generation"].(int64)
		return gi
	}
	return int64(g)
}

// ready is the status the controller writes for the binding's current spec.
func (f *fakeAPI) ready(o map[string]any) map[string]any {
	var st map[string]any
	json.Unmarshal([]byte(readyStatus), &st)
	if g := genOf(o); g > 0 {
		st["observedGeneration"] = g
	}
	gwName, _ := o["spec"].(map[string]any)["gatewayRef"].(string)
	if v, ok := f.gatewayStatus[gwName]; ok {
		st["transport"].(map[string]any)["authority"] = v[0]
		st["networkPlan"].(map[string]any)["expectedPrefix"] = v[1]
	}
	return st
}

func newFake() *fakeAPI { return &fakeAPI{objs: map[string]map[string]any{}} }

func key(res, name string) string { return res + "/" + name }

func (f *fakeAPI) put(res, name string, o map[string]any) { f.objs[key(res, name)] = o }

func (f *fakeAPI) Get(_ context.Context, res, name string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objs[key(res, name)]
	if !ok {
		return nil, false, nil
	}
	switch res {
	case enroll.ConnectorRes:
		o["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	case enroll.BindingRes:
		st, _ := o["status"].(map[string]any)
		if st == nil && !f.neverReconcile {
			f.bindingGets++
			if f.bindingGets > f.bindingReadyAfter {
				o["status"] = f.ready(o)
			}
		} else if st != nil && !f.neverReconcile {
			og, _ := st["observedGeneration"].(float64)
			if ogi, ok := st["observedGeneration"].(int64); ok {
				og = float64(ogi)
			}
			if g := genOf(o); g > 0 && int64(og) < g {
				if f.staleGets > 0 {
					f.staleGets--
				} else {
					o["status"] = f.ready(o)
				}
			}
		}
	}
	b, _ := json.Marshal(o)
	return b, true, nil
}

const readyStatus = `{"observedGeneration": 1, "location": "us-central-1",
 "conditions": [{"type": "Ready", "status": "True", "reason": "Authorized"}],
 "networkPlan": {"expectedPrefix": "fd12:3456:789a::5:0:0/96", "destinationPrefixes": ["fd12:3456:789a::/48", "fd53::53/128"], "mtu": 1280},
 "transport": {"type": "masque.connect.datum.net/v1", "authority": "gw-1.masque.datumconnect.net", "vpcSelector": "ns-1/default-us-central-1"}}`

func (f *fakeAPI) List(_ context.Context, res string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var items []any
	for k, o := range f.objs {
		if strings.HasPrefix(k, res+"/") {
			items = append(items, o)
		}
	}
	return json.Marshal(map[string]any{"items": items})
}

func (f *fakeAPI) Apply(_ context.Context, res, name string, m []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var o map[string]any
	if err := json.Unmarshal(m, &o); err != nil {
		return err
	}
	wantRes := map[string]string{"Connector": enroll.ConnectorRes, "ConnectNetworkBinding": enroll.BindingRes,
		"ConnectGateway": enroll.GatewayRes, "DNSRecordSet": enroll.RecordSetRes}[o["kind"].(string)]
	if wantName := o["metadata"].(map[string]any)["name"].(string); res != wantRes || name != wantName {
		return fmt.Errorf("apply to %s/%s of a manifest for %s/%s", res, name, wantRes, wantName)
	}
	f.applies = append(f.applies, key(res, name))
	gen := int64(1)
	if cur, ok := f.objs[key(res, name)]; ok { // apply keeps status; a spec change bumps the generation
		o["status"] = cur["status"]
		gen = genOf(cur)
		if a, b := mustJSONString(cur["spec"]), mustJSONString(o["spec"]); a != b || gen == 0 {
			gen++
		}
	}
	o["metadata"].(map[string]any)["generation"] = gen
	f.objs[key(res, name)] = o
	return nil
}

func mustJSONString(v any) string { b, _ := json.Marshal(v); return string(b) }

func (f *fakeAPI) Delete(_ context.Context, res, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, key(res, name))
	delete(f.objs, key(res, name))
	return nil
}

func gw(name, network string) map[string]any {
	return map[string]any{"metadata": map[string]any{"name": name},
		"spec": map[string]any{"contractVersion": enroll.GatewayContract, "networkRef": network}}
}

func newReg(f *fakeAPI) (*registrar, *bytes.Buffer) {
	var log bytes.Buffer
	return &registrar{dc: f, namespace: "default", log: &log,
		poll: time.Millisecond, stall: 20 * time.Millisecond}, &log
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestRegisterFresh(t *testing.T) {
	f := newFake()
	f.put(enroll.GatewayRes, "gw", gw("gw", "default"))
	f.bindingReadyAfter = 3
	r, log := newReg(f)
	kf := filepath.Join(t.TempDir(), "key")
	s, err := r.run(ctx(t), "db1", kf, nil, "", "default", false)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if s.Address.String() != "fd12:3456:789a::5:0:1" || s.Authority != "gw-1.masque.datumconnect.net" {
		t.Fatalf("%+v", s)
	}
	if fi, err := os.Stat(kf); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	want := []string{key(enroll.ConnectorRes, "db1"), key(enroll.BindingRes, "db1")}
	if fmt.Sprint(f.applies) != fmt.Sprint(want) {
		t.Fatalf("applies %v", f.applies)
	}
	// The binding names the chosen gateway; the key never appears in the log.
	b := f.objs[key(enroll.BindingRes, "db1")]["spec"].(map[string]any)
	if b["gatewayRef"] != "gw" || b["connectorRef"] != "db1" {
		t.Fatalf("binding spec %v", b)
	}
	seed, _ := os.ReadFile(kf)
	if strings.Contains(log.String(), strings.TrimSpace(string(seed))) {
		t.Fatal("the key seed was logged")
	}

	// A second run is idempotent: same key, nothing recreated, same settings.
	f.applies = nil
	r2, _ := newReg(f)
	s2, err := r2.run(ctx(t), "db1", kf, nil, "gw", "default", false)
	if err != nil || s2.Address != s.Address || s2.Authority != s.Authority {
		t.Fatalf("rerun: %+v %v", s2, err)
	}
	if len(f.deletes) != 0 {
		t.Fatalf("rerun deleted %v", f.deletes)
	}
}

func TestRegisterRefusesForeignConnector(t *testing.T) {
	f := newFake()
	f.put(enroll.GatewayRes, "gw", gw("gw", "default"))
	f.put(enroll.ConnectorRes, "db1", map[string]any{"spec": map[string]any{"publicKey": strings.Repeat("ab", 32)}})
	r, _ := newReg(f)
	_, err := r.run(ctx(t), "db1", filepath.Join(t.TempDir(), "key"), nil, "", "default", false)
	if err == nil || !strings.Contains(err.Error(), "different public key") {
		t.Fatalf("err %v", err)
	}
	if len(f.applies) != 0 {
		t.Fatalf("applied %v", f.applies)
	}
}

func TestRegisterRecreatesStaleBinding(t *testing.T) {
	f := newFake()
	f.put(enroll.GatewayRes, "gw", gw("gw", "default"))
	f.put(enroll.BindingRes, "db1", map[string]any{
		"spec":   map[string]any{"connectorRef": "db1", "gatewayRef": "gw", "networkRef": "default"},
		"status": map[string]any{"observedGeneration": 1, "conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "ConnectorNotFound"}}},
	})
	r, log := newReg(f)
	s, err := r.run(ctx(t), "db1", filepath.Join(t.TempDir(), "key"), nil, "gw", "default", false)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if fmt.Sprint(f.deletes) != fmt.Sprint([]string{key(enroll.BindingRes, "db1")}) || !s.Address.IsValid() {
		t.Fatalf("deletes %v settings %+v", f.deletes, s)
	}
}

func TestRegisterGatewayChoice(t *testing.T) {
	f := newFake()
	r, _ := newReg(f)
	kf := filepath.Join(t.TempDir(), "key")
	if _, err := r.run(ctx(t), "db1", kf, nil, "", "default", false); err == nil || !strings.Contains(err.Error(), "no managed-network-v1 gateway") {
		t.Fatalf("no gateway: %v", err)
	}
	f.put(enroll.GatewayRes, "a", gw("a", "default"))
	f.put(enroll.GatewayRes, "b", gw("b", "default"))
	f.put(enroll.GatewayRes, "c", gw("c", "other"))
	if _, err := r.run(ctx(t), "db1", kf, nil, "", "default", false); err == nil || !strings.Contains(err.Error(), "several gateways") {
		t.Fatalf("two gateways: %v", err)
	}
	if _, err := r.run(ctx(t), "db1", kf, nil, "c", "default", false); err == nil || !strings.Contains(err.Error(), "serves network") {
		t.Fatalf("wrong network: %v", err)
	}
	if _, err := r.run(ctx(t), "db1", kf, nil, "new", "default", false); err == nil || !strings.Contains(err.Error(), "--create-gateway") {
		t.Fatalf("missing gateway: %v", err)
	}
	if _, err := r.run(ctx(t), "db1", kf, nil, "new", "default", true); err != nil {
		t.Fatalf("create gateway: %v", err)
	}
	if _, ok := f.objs[key(enroll.GatewayRes, "new")]; !ok {
		t.Fatal("gateway not created")
	}
}

func TestRegisterReportsUnreconciledBinding(t *testing.T) {
	f := newFake()
	f.put(enroll.GatewayRes, "gw", gw("gw", "default"))
	f.neverReconcile = true
	r, log := newReg(f)
	c, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := r.run(c, "db1", filepath.Join(t.TempDir(), "key"), nil, "", "default", false)
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for binding db1") {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(log.String(), "has no status after") || strings.Count(log.String(), "has no status after") != 1 {
		t.Fatalf("log:\n%s", log)
	}
}

func TestRegisterFlags(t *testing.T) {
	var out, errb bytes.Buffer
	if register([]string{"--project", "p", "--name", "n"}, &out, &errb) != exitConfig {
		t.Fatal("missing --key-file accepted")
	}
	if register([]string{"--project", "p", "--name", "n", "--key-file", "rel/key"}, &out, &errb) != exitConfig {
		t.Fatal("relative --key-file accepted")
	}
	if register([]string{"--project", "p", "--name", "n", "--key-file", "/a'b"}, &out, &errb) != exitConfig {
		t.Fatal("quoted --key-file accepted")
	}
	pub := strings.Repeat("ab", 32)
	errb.Reset()
	if register([]string{"--project", "p", "--name", "n", "--public-key", pub, "--conf-out", "/tmp/x.conf"}, &out, &errb) != exitConfig ||
		!strings.Contains(errb.String(), "--conf-out needs --key-file") {
		t.Fatalf("--conf-out without --key-file accepted: %s", errb.String())
	}
	// --public-key alone passes the flag checks and stops at the missing credential.
	errb.Reset()
	if register([]string{"--project", "p", "--name", "n", "--public-key", pub}, &out, &errb) != exitConfig ||
		!strings.Contains(errb.String(), "give one Datum credential") {
		t.Fatalf("--public-key without --key-file: %s", errb.String())
	}
}

func zone(name, network, domain string) map[string]any {
	return map[string]any{"metadata": map[string]any{"name": name, "labels": map[string]any{enroll.NetworkLabel: network}},
		"spec": map[string]any{"domainName": domain, "visibility": "Private"}}
}

func TestPublishName(t *testing.T) {
	f := newFake()
	f.put(enroll.ZoneRes, "managed-1", zone("managed-1", "default", "datum.internal"))
	f.put(enroll.ZoneRes, "other", zone("other", "net2", "datum.internal"))
	r, log := newReg(f)
	s := enroll.Settings{Address: netip.MustParseAddr("fd12:3456:789a::5:0:1")}
	fqdn, err := r.publishName(ctx(t), "db1", "db1.pg", "default", s)
	if err != nil || fqdn != "db1.pg.datum.internal" {
		t.Fatalf("%q %v\n%s", fqdn, err, log)
	}
	o := f.objs[key(enroll.RecordSetRes, "pg-connect-db1")]
	spec := o["spec"].(map[string]any)
	rec := spec["records"].([]any)[0].(map[string]any)
	if spec["dnsZoneRef"].(map[string]any)["name"] != "managed-1" || spec["recordType"] != "AAAA" ||
		rec["name"] != "db1.pg" || rec["aaaa"].(map[string]any)["content"] != "fd12:3456:789a::5:0:1" {
		t.Fatalf("record set %v", o)
	}
	// Re-running with a new address updates our own record set.
	s.Address = netip.MustParseAddr("fd12:3456:789a::9:0:1")
	if _, err := r.publishName(ctx(t), "db1", "db1.pg", "default", s); err != nil {
		t.Fatal(err)
	}
	rec = f.objs[key(enroll.RecordSetRes, "pg-connect-db1")]["spec"].(map[string]any)["records"].([]any)[0].(map[string]any)
	if rec["aaaa"].(map[string]any)["content"] != "fd12:3456:789a::9:0:1" {
		t.Fatalf("not updated: %v", rec)
	}
}

func TestPublishNameRefusals(t *testing.T) {
	s := enroll.Settings{Address: netip.MustParseAddr("fd12:3456:789a::5:0:1")}
	f := newFake()
	r, _ := newReg(f)
	if _, err := r.publishName(ctx(t), "db1", "db1", "default", s); err == nil || !strings.Contains(err.Error(), "no private DNS zone") {
		t.Fatalf("no zone: %v", err)
	}
	f.put(enroll.ZoneRes, "managed-1", zone("managed-1", "default", "datum.internal"))
	for _, bad := range []string{"db1.datum.internal", "DB1", "db_1", "db1.", "-db1", ""} {
		if _, err := r.publishName(ctx(t), "db1", bad, "default", s); err == nil {
			t.Errorf("accepted name %q", bad)
		}
	}
	// A record set of that name that is not ours.
	f.put(enroll.RecordSetRes, "pg-connect-db1", map[string]any{"metadata": map[string]any{"name": "pg-connect-db1"},
		"spec": map[string]any{"dnsZoneRef": map[string]any{"name": "managed-1"}}})
	if _, err := r.publishName(ctx(t), "db1", "db1", "default", s); err == nil || !strings.Contains(err.Error(), "not made by pg-connect") {
		t.Fatalf("foreign record set: %v", err)
	}
	// Someone else already publishes the name.
	f2 := newFake()
	f2.put(enroll.ZoneRes, "managed-1", zone("managed-1", "default", "datum.internal"))
	f2.put(enroll.RecordSetRes, "theirs", map[string]any{"metadata": map[string]any{"name": "theirs"},
		"spec": map[string]any{"dnsZoneRef": map[string]any{"name": "managed-1"}, "records": []any{map[string]any{"name": "db1"}}}})
	r2, _ := newReg(f2)
	if _, err := r2.publishName(ctx(t), "db1", "db1", "default", s); err == nil || !strings.Contains(err.Error(), "already published") {
		t.Fatalf("taken name: %v", err)
	}
}

// A gateway move: the binding is still Ready from its old generation, with the
// old gateway's authority and address. register must wait for the new status.
func TestRegisterWaitsForStatusOfTheCurrentSpec(t *testing.T) {
	f := newFake()
	f.put(enroll.GatewayRes, "old", gw("old", "default"))
	f.put(enroll.GatewayRes, "new", gw("new", "default"))
	f.gatewayStatus = map[string][2]string{
		"old": {"gw-old.masque.datumconnect.net", "fd12:3456:789a::5:0:0/96"},
		"new": {"gw-new.masque.datumconnect.net", "fd12:3456:789a::b:0:0/96"},
	}
	r, log := newReg(f)
	kf := filepath.Join(t.TempDir(), "key")
	s, err := r.run(ctx(t), "db1", kf, nil, "old", "default", false)
	if err != nil || s.Authority != "gw-old.masque.datumconnect.net" {
		t.Fatalf("first: %+v %v\n%s", s, err, log)
	}
	f.staleGets = 3
	s, err = r.run(ctx(t), "db1", kf, nil, "new", "default", false)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if s.Authority != "gw-new.masque.datumconnect.net" || s.Address.String() != "fd12:3456:789a::b:0:1" {
		t.Fatalf("took the old gateway's status: %+v", s)
	}
	if !strings.Contains(log.String(), "status not yet updated for the current spec") {
		t.Fatalf("log:\n%s", log)
	}

	// A controller that never catches up: a timeout, not the old settings.
	f.staleGets = 1 << 30
	c, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := r.run(c, "db1", kf, nil, "old", "default", false); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("stale status accepted: %v", err)
	}
}

func TestBindingCurrent(t *testing.T) {
	var b enroll.Binding
	if !b.Current() {
		t.Fatal("no generation: want current")
	}
	b.Metadata.Generation = 2
	if b.Current() {
		t.Fatal("generation 2, nothing observed: want not current")
	}
	b.Status.ObservedGeneration = 1
	if b.Current() {
		t.Fatal("observed 1 of 2: want not current")
	}
	b.Status.Conditions = []enroll.Condition{{Type: "Ready", Status: "True", ObservedGeneration: 2}}
	if !b.Current() {
		t.Fatal("Ready condition observed 2: want current")
	}
}

func TestConfOutNeverTouchesTheKey(t *testing.T) {
	d := t.TempDir()
	kf := filepath.Join(d, "key")
	if err := os.WriteFile(kf, []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(d, "link.conf")
	os.Symlink(kf, link)
	hard := filepath.Join(d, "hard.conf")
	os.Link(kf, hard)
	for _, bad := range []string{kf, filepath.Join(d, ".", "key"), filepath.Join(d, "x", "..", "key"), link, hard, d} {
		if err := checkConfOut(bad, kf); err == nil {
			t.Errorf("accepted --conf-out %s", bad)
		}
		if err := writeConf(bad, kf, "pg_connect.authority = 'x'\n"); err == nil {
			t.Errorf("wrote --conf-out %s", bad)
		}
	}
	if b, _ := os.ReadFile(kf); string(b) != "seed\n" {
		t.Fatal("key changed")
	}
	// A relative path that names the key, from its directory.
	wd, _ := os.Getwd()
	os.Chdir(d)
	err := checkConfOut("key", kf)
	os.Chdir(wd)
	if err == nil {
		t.Error("accepted relative --conf-out naming the key")
	}
	// A normal write, then a rewrite: replaced whole, mode 0644, no temp files left.
	conf := filepath.Join(d, "pg-connect.conf")
	for _, body := range []string{"one\n", "two\n"} {
		if err := writeConf(conf, kf, body); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(conf); string(b) != body {
			t.Fatalf("conf %q", b)
		}
	}
	if fi, _ := os.Stat(conf); fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", fi.Mode())
	}
	ents, _ := os.ReadDir(d)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}
	// register refuses before creating anything (no credential is given either).
	var out, errb bytes.Buffer
	nk := filepath.Join(d, "new.key")
	if rc := register([]string{"--project", "p", "--name", "n", "--key-file", nk, "--conf-out", nk}, &out, &errb); rc != exitConfig {
		t.Fatalf("rc %d: %s", rc, errb.String())
	}
	if _, err := os.Stat(nk); err == nil {
		t.Fatal("key created although --conf-out was refused")
	}
}

func TestPublishNameConflictForms(t *testing.T) {
	s := enroll.Settings{Address: netip.MustParseAddr("fd12:3456:789a::5:0:1")}
	for _, existing := range []string{"db1", "DB1", "db1.", "db1.datum.internal", "DB1.Datum.Internal.", "db1.datum.internal."} {
		f := newFake()
		f.put(enroll.ZoneRes, "managed-1", zone("managed-1", "default", "datum.internal"))
		f.put(enroll.RecordSetRes, "theirs", map[string]any{"metadata": map[string]any{"name": "theirs"},
			"spec": map[string]any{"dnsZoneRef": map[string]any{"name": "managed-1"}, "records": []any{map[string]any{"name": existing}}}})
		r, _ := newReg(f)
		if _, err := r.publishName(ctx(t), "db1", "db1", "default", s); err == nil || !strings.Contains(err.Error(), "already published") {
			t.Errorf("existing %q: %v", existing, err)
		}
		if _, ok := f.objs[key(enroll.RecordSetRes, "pg-connect-db1")]; ok {
			t.Errorf("existing %q: record set applied anyway", existing)
		}
	}
	// A record list that does not decode is an error, not "no conflict".
	f := newFake()
	f.put(enroll.ZoneRes, "managed-1", zone("managed-1", "default", "datum.internal"))
	bad := &badListAPI{fakeAPI: f}
	r, _ := newReg(f)
	r.dc = bad
	if _, err := r.publishName(ctx(t), "db1", "db1", "default", s); err == nil || !strings.Contains(err.Error(), "list DNS record sets") {
		t.Fatalf("undecodable list: %v", err)
	}
	if _, ok := f.objs[key(enroll.RecordSetRes, "pg-connect-db1")]; ok {
		t.Fatal("applied after an undecodable list")
	}
}

type badListAPI struct{ *fakeAPI }

func (b *badListAPI) List(c context.Context, res string) ([]byte, error) {
	if res == enroll.RecordSetRes {
		return []byte(`{"items": "not a list"}`), nil
	}
	return b.fakeAPI.List(c, res)
}

// A public key from keygen enrolls the device, and register neither reads nor
// creates the key file, which is on another machine.
func TestRegisterWithPublicKey(t *testing.T) {
	kf := filepath.Join(t.TempDir(), "key")
	var out, errb bytes.Buffer
	if rc := keygen([]string{"--key-file", kf}, &out, &errb); rc != exitOK {
		t.Fatalf("keygen: rc %d: %s", rc, errb.String())
	}
	hexKey := strings.TrimSpace(out.String())
	pub, err := enroll.ParsePublicKey(hexKey)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if rc := keygen([]string{"--key-file", kf}, &out, &errb); rc != exitOK || strings.TrimSpace(out.String()) != hexKey {
		t.Fatalf("second keygen: rc %d, key changed", rc)
	}
	seed, _ := os.ReadFile(kf)
	if strings.Contains(out.String()+errb.String(), strings.TrimSpace(string(seed))) {
		t.Fatal("keygen printed the private key")
	}
	f := newFake()
	f.put(enroll.GatewayRes, "gw", gw("gw", "default"))
	r, _ := newReg(f)
	elsewhere := filepath.Join(t.TempDir(), "absent")
	if _, err := r.run(ctx(t), "db1", elsewhere, pub, "", "default", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(elsewhere); err == nil {
		t.Fatal("register created a key file")
	}
	if got := f.objs[key(enroll.ConnectorRes, "db1")]["spec"].(map[string]any)["publicKey"]; got != hexKey {
		t.Fatalf("registered %v", got)
	}
}

func TestDatumCredentialFlags(t *testing.T) {
	d := t.TempDir()
	file := func(name, text string, mode os.FileMode) string {
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := file("token", "abc.def\n", 0o600)
	open := file("open", "abc.def\n", 0o644)
	for _, c := range []struct{ cred, token, stdin, want string }{
		{"", "", "", "give one Datum credential"},
		{good, good, "", "give one Datum credential"},
		{"", open, "", "want 0600"},
		{good, "", "", "--credentials-file: not a JSON"},
		{"", "-", "\n", "is empty"},
		{"", "-", "SECRET a", "holds a space"},
		{"", "-", "abc\n", ""},
		{"", good, "", ""},
	} {
		_, err := (&datumLogin{credFile: c.cred, tokenFile: c.token}).client("p", "default", strings.NewReader(c.stdin))
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: %v", c, err)
		}
		if err != nil && strings.Contains(err.Error(), "SECRET") {
			t.Errorf("error shows the token: %v", err)
		}
	}
	// A refused credential or public key leaves no key file behind.
	nk := filepath.Join(d, "new.key")
	for _, extra := range [][]string{nil, {"--token-file", good, "--public-key", "xyz"}} {
		var out, errb bytes.Buffer
		if rc := register(append([]string{"--project", "p", "--name", "n", "--key-file", nk}, extra...), &out, &errb); rc != exitConfig {
			t.Errorf("%v: rc %d: %s", extra, rc, errb.String())
		}
		if _, err := os.Lstat(nk); err == nil {
			t.Errorf("%v: key created", extra)
		}
	}
}

func TestUnregister(t *testing.T) {
	setup := func() *fakeAPI {
		f := newFake()
		f.put(enroll.GatewayRes, "gw", gw("gw", "default"))
		r, _ := newReg(f)
		if _, err := r.run(ctx(t), "db1", filepath.Join(t.TempDir(), "key"), nil, "", "default", false); err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := setup()
	r, _ := newReg(f)
	if err := r.remove(ctx(t), "db1"); err != nil {
		t.Fatal(err)
	}
	if want := []string{key(enroll.BindingRes, "db1"), key(enroll.ConnectorRes, "db1")}; fmt.Sprint(f.deletes) != fmt.Sprint(want) {
		t.Fatalf("deleted %v", f.deletes)
	}
	if _, ok := f.objs[key(enroll.GatewayRes, "gw")]; !ok {
		t.Fatal("the gateway was deleted")
	}
	if err := r.remove(ctx(t), "db1"); err != nil { // nothing left: not an error
		t.Fatal(err)
	}
	// One object that is not ours stops it before any deletion.
	f = setup()
	delete(f.objs[key(enroll.ConnectorRes, "db1")]["metadata"].(map[string]any), "labels")
	r, _ = newReg(f)
	if err := r.remove(ctx(t), "db1"); err == nil || !strings.Contains(err.Error(), "not made by pg-connect") || len(f.deletes) != 0 {
		t.Fatalf("%v, deleted %v", err, f.deletes)
	}
}

// keygen --key-file - hands the key to pg_connect, which stores it.
func TestKeygenToStdout(t *testing.T) {
	var out, errs bytes.Buffer
	if code := keygen([]string{"--key-file", "-"}, &out, &errs); code != exitOK || errs.Len() != 0 {
		t.Fatalf("exit %d: %s", code, &errs)
	}
	f := strings.Fields(out.String())
	if len(f) != 2 {
		t.Fatal("want a seed and a public key")
	}
	seed, err := hex.DecodeString(f[0])
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatal("bad seed")
	}
	if pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey); hex.EncodeToString(pub) != f[1] {
		t.Fatal("the public key belongs to another seed")
	}
}

// status shows the binding, the address and the gateway's session.
func TestStatus(t *testing.T) {
	f := newFake()
	f.put(enroll.GatewayRes, "gw", gw("gw", "default"))
	r, _ := newReg(f)
	if _, err := r.run(ctx(t), "db1", filepath.Join(t.TempDir(), "key"), nil, "", "default", false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := r.status(ctx(t), "db1", &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"binding:  Ready=True", "address:  ", "gateway:  not reported"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, &out)
		}
	}
	// A binding from Connect 0.3: its own address, and a session over h3.
	b := f.objs[key(enroll.BindingRes, "db1")]
	st := b["status"].(map[string]any)
	pfx := st["networkPlan"].(map[string]any)["expectedPrefix"].(string)
	p := netip.MustParsePrefix(pfx)
	addr := p.Addr().Next().Next()
	st["assignedAddress"] = addr.String()
	st["session"] = map[string]any{"transport": "h3", "since": "2026-12-24T10:00:00Z"}
	st["conditions"] = append(st["conditions"].([]any), map[string]any{"type": "Connected", "status": "True", "reason": "SessionOpen"})
	out.Reset()
	if err := r.status(ctx(t), "db1", &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"address:  " + addr.String() + "\n", "gateway:  connected over h3 since 2026-12-24T10:00:00Z"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, &out)
		}
	}
	st["conditions"].([]any)[len(st["conditions"].([]any))-1] = map[string]any{"type": "Connected", "status": "False", "reason": "NoSession"}
	out.Reset()
	if err := r.status(ctx(t), "db1", &out); err != nil || !strings.Contains(out.String(), "gateway:  not connected (NoSession)") {
		t.Errorf("%v:\n%s", err, &out)
	}
	if err := r.status(ctx(t), "nope", &out); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing binding: %v", err)
	}
	// The gateway's hostname was retired: status says so.
	retire(f.objs[key(enroll.GatewayRes, "gw")])
	out.Reset()
	if err := r.status(ctx(t), "db1", &out); err != nil || !strings.Contains(out.String(), "gateway:  gateway gw can never be ready") {
		t.Errorf("%v:\n%s", err, &out)
	}
}

// retire marks a gateway as Connect does when its hostname was retired.
func retire(g map[string]any) {
	g["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": "Ready", "status": "False", "reason": "HostnameRetired",
			"message": "the hostname was retired; recreate the gateway"},
		map[string]any{"type": "Progressing", "status": "False", "reason": "HostnameRetired"},
	}}
}

// A gateway whose hostname was retired can never be ready: register refuses
// it by name and passes over it when it picks a gateway.
func TestRegisterRetiredGateway(t *testing.T) {
	f := newFake()
	r, log := newReg(f)
	kf := filepath.Join(t.TempDir(), "key")
	old := gw("old", "default")
	retire(old)
	f.put(enroll.GatewayRes, "old", old)
	_, err := r.run(ctx(t), "db1", kf, nil, "old", "default", false)
	if err == nil || !strings.Contains(err.Error(), "gateway old can never be ready") || !strings.Contains(err.Error(), "recreate the gateway") {
		t.Fatalf("named retired gateway: %v", err)
	}
	if _, err := r.run(ctx(t), "db1", kf, nil, "", "default", false); err == nil || !strings.Contains(err.Error(), "retired hostnames") || !strings.Contains(err.Error(), "(old)") {
		t.Fatalf("only a retired gateway: %v", err)
	}
	if _, ok := f.objs[key(enroll.BindingRes, "db1")]; ok {
		t.Fatal("a binding was made to a retired gateway")
	}
	f.put(enroll.GatewayRes, "new", gw("new", "default"))
	if _, err := r.run(ctx(t), "db1", kf, nil, "", "default", false); err != nil {
		t.Fatalf("pick past the retired gateway: %v", err)
	}
	if !strings.Contains(log.String(), "using gateway new") {
		t.Fatalf("log:\n%s", log)
	}
}
