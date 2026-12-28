// Package enroll holds the pure parts of `pg-connect-helper register`: the
// device key, the Connect manifests, and reading a ConnectNetworkBinding's
// status into the settings the helper needs. Talking to the API is the
// caller's (package datumapi); nothing here does I/O except the key file.
package enroll

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"

	"pg-connect/helper/internal/config"
)

const (
	Group        = "connect.datumapis.com"
	Version      = "v1alpha1"
	ConnectorRes = "connectors." + Group
	BindingRes   = "connectnetworkbindings." + Group
	GatewayRes   = "connectgateways." + Group

	// ConnectorClass is the self-serve MASQUE class.
	ConnectorClass = "connect-masque-v1"
	// GatewayContract is the gateway contract whose bindings carry a
	// networkPlan and a transport (no assignedAddress).
	GatewayContract = "managed-network-v1"
	// Label marks every object register creates.
	Label = "app.kubernetes.io/managed-by"
	// LabelValue is the value of Label.
	LabelValue = "pg-connect"
)

// NewKeyFile creates path with a fresh Ed25519 seed as 64 hex characters and
// a newline, mode 0600, refusing to overwrite anything. The format is the one
// the helper's --key-file and Datum's connectd both read.
func NewKeyFile(path string) (ed25519.PublicKey, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(hex.EncodeToString(seed) + "\n"); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey), nil
}

// PublicKeyHex is the form Connector.spec.publicKey takes: lowercase hex.
func PublicKeyHex(pub ed25519.PublicKey) string { return hex.EncodeToString(pub) }

// ParsePublicKey reads the form PublicKeyHex writes.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("want an Ed25519 public key as 64 hex characters")
	}
	return ed25519.PublicKey(b), nil
}

type meta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace"`
	Labels    map[string]string `json:"labels,omitempty"`
}

type object struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   meta   `json:"metadata"`
	Spec       any    `json:"spec"`
}

func newObject(kind, ns, name string, spec any) object {
	return object{APIVersion: Group + "/" + Version, Kind: kind,
		Metadata: meta{Name: name, Namespace: ns, Labels: map[string]string{Label: LabelValue}}, Spec: spec}
}

// Managed reports whether an object carries the label of those we create.
func Managed(obj []byte) (bool, error) {
	var o struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(obj, &o); err != nil {
		return false, err
	}
	return o.Metadata.Labels[Label] == LabelValue, nil
}

// ConnectorManifest is the Connector for a device key.
func ConnectorManifest(ns, name string, pub ed25519.PublicKey) []byte {
	return mustJSON(newObject("Connector", ns, name, map[string]any{
		"publicKey": PublicKeyHex(pub), "classRef": ConnectorClass}))
}

// BindingManifest binds a Connector to a network through a gateway.
func BindingManifest(ns, name, connector, gateway, network string) []byte {
	return mustJSON(newObject("ConnectNetworkBinding", ns, name, map[string]any{
		"connectorRef": connector, "gatewayRef": gateway, "networkRef": network}))
}

// GatewayManifest is a managed-network gateway placed in every region, ready
// once one placement is.
func GatewayManifest(ns, name, network string) []byte {
	return mustJSON(newObject("ConnectGateway", ns, name, map[string]any{
		"contractVersion": GatewayContract,
		"networkRef":      network,
		"placement": map[string]any{
			"locationSelector": map[string]any{"matchExpressions": []any{
				map[string]any{"key": "topology.datum.net/region", "operator": "Exists"}}},
			"availability": map[string]any{"minReady": 1},
		},
	}))
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Condition is one status condition.
type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

// Connector is the part of a Connector register reads.
type Connector struct {
	Spec struct {
		PublicKey string `json:"publicKey"`
	} `json:"spec"`
	Status struct {
		Conditions []Condition `json:"conditions"`
	} `json:"status"`
}

// Gateway is the part of a ConnectGateway register reads.
type Gateway struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		ContractVersion string `json:"contractVersion"`
		NetworkRef      string `json:"networkRef"`
	} `json:"spec"`
	Status struct {
		Conditions []Condition `json:"conditions"`
	} `json:"status"`
}

// Retired reports whether Connect says the gateway can never be ready
// because its hostname was retired (Ready False, reason HostnameRetired), as
// happens when a project stops using Connect and comes back. A retired
// hostname is never reused, so only a new gateway helps. It returns the
// condition's message.
func (g *Gateway) Retired() (string, bool) {
	c := Cond(g.Status.Conditions, "Ready")
	if c == nil || c.Status != "False" || c.Reason != "HostnameRetired" {
		return "", false
	}
	return c.Message, true
}

// Binding is the part of a ConnectNetworkBinding register reads.
type Binding struct {
	Metadata struct {
		Generation int64 `json:"generation"`
	} `json:"metadata"`
	Spec struct {
		ConnectorRef string `json:"connectorRef"`
		GatewayRef   string `json:"gatewayRef"`
		NetworkRef   string `json:"networkRef"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64       `json:"observedGeneration"`
		Conditions         []Condition `json:"conditions"`
		Location           string      `json:"location"`
		// AssignedAddress is the device's address, from Connect 0.3. Older
		// releases leave it out; the address is then the plan's prefix plus one.
		AssignedAddress string `json:"assignedAddress"`
		// Session is the gateway's session for the device, from Connect 0.2:
		// its transport and when it opened. It is only shown, so it is decoded
		// late and leniently.
		Session     json.RawMessage `json:"session"`
		NetworkPlan struct {
			ExpectedPrefix      string   `json:"expectedPrefix"`
			DestinationPrefixes []string `json:"destinationPrefixes"`
			MTU                 int      `json:"mtu"`
		} `json:"networkPlan"`
		Transport struct {
			Type        string   `json:"type"`
			Authority   string   `json:"authority"`
			VPCSelector string   `json:"vpcSelector"`
			Transports  []string `json:"transports"`
		} `json:"transport"`
	} `json:"status"`
}

// Cond returns the condition of type t, or nil.
func Cond(cs []Condition, t string) *Condition {
	for i := range cs {
		if cs[i].Type == t {
			return &cs[i]
		}
	}
	return nil
}

// Unreconciled reports whether the controller has never written status for
// this binding (no conditions and no observed generation), as distinct from
// a binding that is waiting with a reason.
func (b *Binding) Unreconciled() bool {
	return b.Status.ObservedGeneration == 0 && len(b.Status.Conditions) == 0
}

// Settings is what the helper needs from a Ready binding.
type Settings struct {
	Authority string       // dck1 audience and MASQUE authority
	VPC       string       // vpcSelector, NS/NAME
	Prefix    netip.Prefix // the device's /96
	Address   netip.Addr   // the address the gateway assigns: Prefix + 1
	Routes    []string
	Location  string
	MTU       int
}

// ErrNotReady means the binding has no usable status yet.
var ErrNotReady = errors.New("binding is not Ready")

// Current reports whether the status describes the current spec: the Ready
// condition's or the status's observedGeneration reaches metadata.generation.
// An object without a generation counts as current; one with a generation but
// no observed generation does not.
func (b *Binding) Current() bool {
	if b.Metadata.Generation == 0 {
		return true
	}
	og := b.Status.ObservedGeneration
	if c := Cond(b.Status.Conditions, "Ready"); c != nil && c.ObservedGeneration > og {
		og = c.ObservedGeneration
	}
	return og >= b.Metadata.Generation
}

// Settings reads a Ready binding whose status covers its current spec, so a
// Ready left over from before a change (a gateway move) is not taken. The
// address is status.assignedAddress, which must lie in
// networkPlan.expectedPrefix; without it, as before Connect 0.3, the address
// is the first one in the prefix.
func (b *Binding) Settings() (Settings, error) {
	c := Cond(b.Status.Conditions, "Ready")
	if c == nil || c.Status != "True" || !b.Current() {
		return Settings{}, ErrNotReady
	}
	t, p := b.Status.Transport, b.Status.NetworkPlan
	if t.Type != "" && t.Type != "masque.connect.datum.net/v1" {
		return Settings{}, fmt.Errorf("binding transport type %q is not MASQUE", t.Type)
	}
	if t.Authority == "" || t.VPCSelector == "" || p.ExpectedPrefix == "" {
		return Settings{}, errors.New("Ready binding lacks transport.authority, transport.vpcSelector or networkPlan.expectedPrefix")
	}
	// The helper's own checks, so that a binding register takes is one the helper runs with;
	// no quotes, because Conf writes the values between single quotes.
	if err := config.CheckAuthority(t.Authority); err != nil || strings.ContainsAny(t.Authority, "'\"") {
		return Settings{}, fmt.Errorf("unexpected authority %q", t.Authority)
	}
	// The helper signs its token for the gateway's host name, and connect-go
	// refuses a Connector key with an IP address there.
	host := t.Authority
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return Settings{}, fmt.Errorf("transport.authority %q is an IP address; a Connector key needs the gateway's host name", t.Authority)
	}
	if err := config.CheckVPC(t.VPCSelector); err != nil || strings.ContainsAny(t.VPCSelector, "'\"") {
		return Settings{}, fmt.Errorf("unexpected vpcSelector %q", t.VPCSelector)
	}
	pfx, err := netip.ParsePrefix(p.ExpectedPrefix)
	if err != nil || !pfx.Addr().Is6() || pfx.Bits() > 127 {
		return Settings{}, fmt.Errorf("networkPlan.expectedPrefix %q is not an IPv6 prefix", p.ExpectedPrefix)
	}
	pfx = pfx.Masked()
	addr := pfx.Addr().Next()
	if a := b.Status.AssignedAddress; a != "" {
		got, err := assignedAddress(a, pfx)
		if err != nil {
			return Settings{}, err
		}
		addr = got
	}
	return Settings{Authority: t.Authority, VPC: t.VPCSelector, Prefix: pfx, Address: addr,
		Routes: p.DestinationPrefixes, Location: b.Status.Location, MTU: p.MTU}, nil
}

// Connection describes the binding's Connected condition, from Connect 0.2:
// whether the gateway holds a session for the device, and over which
// transport since when. It is empty when the binding has no such condition.
func (b *Binding) Connection() string {
	c := Cond(b.Status.Conditions, "Connected")
	if c == nil {
		return ""
	}
	if c.Status != "True" {
		if c.Reason == "" {
			return "not connected"
		}
		return "not connected (" + c.Reason + ")"
	}
	s := "connected"
	var sess struct{ Transport, Since string }
	if json.Unmarshal(b.Status.Session, &sess) == nil {
		if sess.Transport != "" {
			s += " over " + sess.Transport
		}
		if sess.Since != "" {
			s += " since " + sess.Since
		}
	}
	return s
}

// Conf renders the postgresql.conf lines for these settings. keyFile must be
// absolute and free of quotes (the caller checks).
func (s Settings) Conf(keyFile, header string) string {
	var b strings.Builder
	for _, l := range strings.Split(header, "\n") {
		fmt.Fprintf(&b, "# %s\n", l)
	}
	fmt.Fprintf(&b, "pg_connect.key_file = '%s'\n", keyFile)
	fmt.Fprintf(&b, "pg_connect.authority = '%s'\n", s.Authority)
	fmt.Fprintf(&b, "pg_connect.vpc = '%s'\n", s.VPC)
	return b.String()
}

// SQL is the statement that gives a setup made with SQL the same settings, for a
// device key that pg_connect_public_key() made.
func (s Settings) SQL(header string) string {
	var b strings.Builder
	for _, l := range strings.Split(header, "\n") {
		fmt.Fprintf(&b, "-- %s\n", l)
	}
	fmt.Fprintf(&b, "SELECT pg_connect_configure(authority => %s, vpc => %s);\n", sqlLiteral(s.Authority), sqlLiteral(s.VPC))
	return b.String()
}

// sqlLiteral quotes v as a standard SQL string literal.
func sqlLiteral(v string) string {
	return "'" + strings.ReplaceAll(v, "'", "''") + "'"
}

const (
	DNSGroup     = "dns.networking.miloapis.com"
	ZoneRes      = "dnszones." + DNSGroup
	RecordSetRes = "dnsrecordsets." + DNSGroup
	// NetworkLabel names the network a managed private zone serves.
	NetworkLabel = "networking.datumapis.com/network"
	// RecordTTL matches the platform's own instance records.
	RecordTTL = 30
)

// Zone is the part of a DNSZone register reads.
type Zone struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		DomainName string `json:"domainName"`
		Visibility string `json:"visibility"`
	} `json:"spec"`
}

// RecordSet is the part of a DNSRecordSet register reads.
type RecordSet struct {
	Metadata struct {
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		DNSZoneRef struct {
			Name string `json:"name"`
		} `json:"dnsZoneRef"`
		Records []struct {
			Name string `json:"name"`
		} `json:"records"`
	} `json:"spec"`
}

// PrivateZone picks the network's private zone from a DNSZone list: the one
// labelled for the network with visibility Private. Datum creates it with the
// network (domain datum.internal), and its resolver serves the whole gVPC.
func PrivateZone(zones []Zone, network string) (Zone, error) {
	var match []Zone
	for _, z := range zones {
		if z.Metadata.Labels[NetworkLabel] == network && z.Spec.Visibility == "Private" && z.Spec.DomainName != "" {
			match = append(match, z)
		}
	}
	switch len(match) {
	case 1:
		return match[0], nil
	case 0:
		return Zone{}, fmt.Errorf("no private DNS zone for network %q", network)
	}
	return Zone{}, fmt.Errorf("%d private DNS zones for network %q", len(match), network)
}

// CheckDNSName validates a name relative to the zone: lowercase DNS labels
// (letters, digits, hyphens), dot separated, not ending in the zone itself.
func CheckDNSName(name, domain string) error {
	if name == "" || len(name) > 200 || strings.HasSuffix(name, ".") {
		return fmt.Errorf("DNS name %q: want a relative name such as db1 or db1.pg", name)
	}
	if name == domain || strings.HasSuffix(name, "."+domain) {
		return fmt.Errorf("DNS name %q: give it relative to %s (without the zone)", name, domain)
	}
	for _, l := range strings.Split(name, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return fmt.Errorf("DNS name %q: bad label %q", name, l)
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return fmt.Errorf("DNS name %q: labels may hold only a-z, 0-9 and '-'", name)
			}
		}
	}
	return nil
}

// RecordSetManifest is an AAAA record for the device's address in a zone.
func RecordSetManifest(ns, name, zone, owner string, addr netip.Addr) []byte {
	o := object{APIVersion: DNSGroup + "/v1alpha1", Kind: "DNSRecordSet",
		Metadata: meta{Name: name, Namespace: ns, Labels: map[string]string{Label: LabelValue}},
		Spec: map[string]any{
			"dnsZoneRef": map[string]any{"name": zone},
			"recordType": "AAAA",
			"records": []any{map[string]any{"name": owner, "ttl": RecordTTL,
				"aaaa": map[string]any{"content": addr.String()}}},
		}}
	return mustJSON(o)
}

// assignedAddress reads status.assignedAddress. Connect writes it three ways:
// the address alone (a demand gateway, from 0.3), the address with /128 (a
// managed network), or, on the service on 2026-12-24, the binding's /96
// itself. An address must lie in pfx; the /96 means the first address in it,
// as the SDK contract has it.
func assignedAddress(a string, pfx netip.Prefix) (netip.Addr, error) {
	p, err := netip.ParsePrefix(a)
	if err != nil {
		var ip netip.Addr
		if ip, err = netip.ParseAddr(a); err == nil {
			p = netip.PrefixFrom(ip, ip.BitLen())
		}
	}
	if err != nil || !p.Addr().Is6() || p.Addr().Is4In6() || p.Addr().Zone() != "" {
		return netip.Addr{}, fmt.Errorf("status.assignedAddress %q is not an IPv6 address", a)
	}
	switch {
	case p.Bits() == 128 && pfx.Contains(p.Addr()):
		return p.Addr(), nil
	case p.Bits() == 128:
		return netip.Addr{}, fmt.Errorf("status.assignedAddress %s is not in networkPlan.expectedPrefix %s", p.Addr(), pfx)
	case p.Masked() == pfx:
		return pfx.Addr().Next(), nil
	}
	return netip.Addr{}, fmt.Errorf("status.assignedAddress %q is neither an address nor networkPlan.expectedPrefix %s", a, pfx)
}
