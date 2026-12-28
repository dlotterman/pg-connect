package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pg-connect/helper/internal/config"
	"pg-connect/helper/internal/datumapi"
	"pg-connect/helper/internal/enroll"
)

// register enrolls this database as a Connect device, once, at setup time:
// it creates (or reuses) the key file, the Connector and the binding, waits
// for the binding to be Ready, and prints (or writes) the pg_connect settings
// it implies. With --public-key and no --key-file it prints the
// pg_connect_configure() statement instead, for a key that pg_connect keeps in
// a table. It calls the Datum API itself, with a service account file or an
// access token; the running helper never needs Datum API access. With
// --public-key it can run on any machine, and the database server then holds
// no Datum credential at all.
func register(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("register", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "Datum project (required)")
	name := fs.String("name", "", "name of the Connector and its binding (required)")
	keyFile := fs.String("key-file", "", "absolute path of the device key on the database server; created (0600) if missing, unless --public-key is set (required without --public-key)")
	publicKey := fs.String("public-key", "", "register this device key (64 hex characters, from pg_connect_public_key() or keygen) instead of reading --key-file; without --key-file, print SQL")
	gateway := fs.String("gateway", "", "ConnectGateway to bind through; default: the only gateway for the network")
	createGW := fs.Bool("create-gateway", false, "create --gateway if it does not exist (counts against the gateway quota)")
	network := fs.String("network", "default", "network to join")
	namespace := fs.String("namespace", "default", "namespace of the Connect objects")
	confOut := fs.String("conf-out", "", "write the pg_connect settings to this file (include it from postgresql.conf)")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long to wait for the binding to be Ready")
	cred := loginFlags(fs)
	dnsName := fs.String("dns-name", "", "publish an AAAA record for the device under this name in the network's private zone (e.g. db1 -> db1.datum.internal)")
	if err := fs.Parse(args); err != nil {
		return exitConfig
	}
	if fs.NArg() != 0 || *project == "" || *name == "" || (*keyFile == "" && *publicKey == "") {
		fmt.Fprintln(stderr, "register: --project, --name and --key-file or --public-key are required, and nothing else")
		return exitConfig
	}
	// Without a key file, the key is in pg_connect's table: print SQL, not settings.
	sqlSetup := *keyFile == ""
	if sqlSetup && *confOut != "" {
		fmt.Fprintln(stderr, "register: --conf-out needs --key-file; without it, register prints SQL to run")
		return exitConfig
	}
	if !sqlSetup && (!filepath.IsAbs(*keyFile) || strings.ContainsAny(*keyFile, "'\\\n")) {
		fmt.Fprintln(stderr, "register: --key-file must be an absolute path without quotes or backslashes")
		return exitConfig
	}
	if *confOut != "" {
		if err := checkConfOut(*confOut, *keyFile); err != nil {
			fmt.Fprintln(stderr, "register: --conf-out:", err)
			return exitConfig
		}
	}
	var pub ed25519.PublicKey
	if *publicKey != "" {
		var err error
		if pub, err = enroll.ParsePublicKey(*publicKey); err != nil {
			fmt.Fprintln(stderr, "register: --public-key:", err)
			return exitConfig
		}
	}
	dc, err := cred.client(*project, *namespace, os.Stdin)
	if err != nil {
		fmt.Fprintln(stderr, "register:", err)
		return exitConfig
	}
	r := &registrar{
		dc:        dc,
		namespace: *namespace,
		log:       stderr,
		poll:      3 * time.Second,
		stall:     90 * time.Second,
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	s, err := r.run(ctx, *name, *keyFile, pub, *gateway, *network, *createGW)
	if err != nil {
		fmt.Fprintln(stderr, "register:", err)
		return exitSetup
	}
	fqdn := ""
	if *dnsName != "" {
		if fqdn, err = r.publishName(ctx, *name, *dnsName, *network, s); err != nil {
			fmt.Fprintln(stderr, "register: DNS name:", err)
			return exitSetup
		}
	}
	header := fmt.Sprintf("pg_connect settings for Connect device %s/%s (project %s), written by pg-connect-helper register %s.\n"+
		"The address is %s (%s, %s). Re-run register if the gateway or its placement changes.",
		*namespace, *name, *project, time.Now().UTC().Format(time.RFC3339), s.Address, s.Prefix, s.Location)
	if fqdn != "" {
		header += fmt.Sprintf("\nPrivate DNS name: %s (AAAA %s); the server certificate needs it as a subject alternative name.", fqdn, s.Address)
	}
	if sqlSetup {
		fmt.Fprint(stdout, s.SQL(header))
		fmt.Fprintf(stderr, "register: Ready: address %s, routes %s; run the statement in pg_connect.database, then admit peers with pg_connect_allow()\n",
			s.Address, strings.Join(s.Routes, ","))
		if fqdn != "" {
			fmt.Fprintf(stderr, "register: clients in the network can use host=%s (put it in the server certificate)\n", fqdn)
		}
		return exitOK
	}
	conf := s.Conf(*keyFile, header)
	if *confOut != "" {
		if err := writeConf(*confOut, *keyFile, conf); err != nil {
			fmt.Fprintln(stderr, "register: --conf-out:", err)
			return exitSetup
		}
		fmt.Fprintf(stdout, "wrote %s\n", *confOut)
	} else {
		fmt.Fprint(stdout, conf)
	}
	fmt.Fprintf(stderr, "register: Ready: address %s, routes %s; set pg_connect.policy_file for the peers you admit\n",
		s.Address, strings.Join(s.Routes, ","))
	if fqdn != "" {
		fmt.Fprintf(stderr, "register: clients in the network can use host=%s (put it in the server certificate)\n", fqdn)
	}
	return exitOK
}

// datumLogin is how register and unregister log in to the Datum API.
type datumLogin struct{ apiURL, credFile, tokenFile string }

func loginFlags(fs *flag.FlagSet) *datumLogin {
	c := &datumLogin{}
	fs.StringVar(&c.credFile, "credentials-file", "", "absolute path of a Datum service account file (mode 0600)")
	fs.StringVar(&c.tokenFile, "token-file", "", "absolute path of a file that holds a Datum access token (mode 0600), or - for standard input")
	fs.StringVar(&c.apiURL, "api-url", "", "Datum API; default: the service account file's api_endpoint, else "+datumapi.DefaultURL)
	return c
}

// client builds the API client from exactly one credential.
func (c *datumLogin) client(project, namespace string, stdin io.Reader) (*datumapi.Client, error) {
	apiURL, credFile, tokenFile := c.apiURL, c.credFile, c.tokenFile
	if (credFile == "") == (tokenFile == "") {
		return nil, errors.New("give one Datum credential: --credentials-file or --token-file")
	}
	var tokens datumapi.TokenSource
	if credFile != "" {
		b, err := config.ReadFile(credFile, true)
		if err != nil {
			return nil, fmt.Errorf("--credentials-file: %w", err)
		}
		sa, err := datumapi.ParseServiceAccount(b, nil)
		if err != nil {
			return nil, fmt.Errorf("--credentials-file: %w", err)
		}
		if apiURL == "" {
			apiURL = sa.APIURL
		}
		tokens = sa
	} else {
		var b []byte
		var err error
		if tokenFile == "-" {
			b, err = io.ReadAll(io.LimitReader(stdin, config.MaxFileSize))
		} else {
			b, err = config.ReadFile(tokenFile, true)
		}
		if err == nil {
			tokens, err = datumapi.StaticToken(string(b))
		}
		if err != nil {
			return nil, fmt.Errorf("--token-file: %w", err)
		}
	}
	if apiURL == "" {
		apiURL = datumapi.DefaultURL
	}
	return datumapi.New(apiURL, project, namespace, tokens, nil)
}

// keygen creates the device key and prints its public half, for a later
// register --public-key on another machine. An existing key is reused. With
// --key-file - the new key goes to stdout before the public half, and nowhere
// else: pg_connect keeps it in a table.
func keygen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keyFile := fs.String("key-file", "", "absolute path of the device key; created (0600) if missing, or - to print a new key (required)")
	if err := fs.Parse(args); err != nil {
		return exitConfig
	}
	if fs.NArg() == 0 && *keyFile == "-" {
		pub, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			fmt.Fprintln(stderr, "keygen:", err)
			return exitSetup
		}
		fmt.Fprintf(stdout, "%x %s\n", key.Seed(), enroll.PublicKeyHex(pub))
		return exitOK
	}
	if fs.NArg() != 0 || !filepath.IsAbs(*keyFile) {
		fmt.Fprintln(stderr, "keygen: --key-file with an absolute path is required, and nothing else")
		return exitConfig
	}
	pub, err := (&registrar{log: stderr, prefix: "keygen"}).key(*keyFile)
	if err != nil {
		fmt.Fprintln(stderr, "keygen:", err)
		return exitSetup
	}
	fmt.Fprintln(stdout, enroll.PublicKeyHex(pub))
	return exitOK
}

// unregister deletes what register created for a device: the private DNS
// name, the binding and the Connector. That cuts the device off.
func unregister(args []string, stdin io.Reader, stderr io.Writer) int {
	fs := flag.NewFlagSet("unregister", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "Datum project (required)")
	name := fs.String("name", "", "name of the Connector and its binding (required)")
	namespace := fs.String("namespace", "default", "namespace of the Connect objects")
	timeout := fs.Duration("timeout", 2*time.Minute, "how long to wait for the deletions")
	cred := loginFlags(fs)
	if err := fs.Parse(args); err != nil {
		return exitConfig
	}
	if fs.NArg() != 0 || *project == "" || *name == "" {
		fmt.Fprintln(stderr, "unregister: --project and --name are required, and nothing else")
		return exitConfig
	}
	dc, err := cred.client(*project, *namespace, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "unregister:", err)
		return exitConfig
	}
	r := &registrar{dc: dc, namespace: *namespace, log: stderr, prefix: "unregister", poll: 3 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if err := r.remove(ctx, *name); err != nil {
		fmt.Fprintln(stderr, "unregister:", err)
		return exitSetup
	}
	return exitOK
}

// bindingStatus prints what Connect reports for a device: whether its binding is
// Ready, its address, and whether the gateway holds a session for it.
func bindingStatus(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "Datum project (required)")
	name := fs.String("name", "", "name of the Connector and its binding (required)")
	namespace := fs.String("namespace", "default", "namespace of the Connect objects")
	timeout := fs.Duration("timeout", 30*time.Second, "how long to wait for the Datum API")
	cred := loginFlags(fs)
	if err := fs.Parse(args); err != nil {
		return exitConfig
	}
	if fs.NArg() != 0 || *project == "" || *name == "" {
		fmt.Fprintln(stderr, "status: --project and --name are required, and nothing else")
		return exitConfig
	}
	dc, err := cred.client(*project, *namespace, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "status:", err)
		return exitConfig
	}
	r := &registrar{dc: dc, namespace: *namespace, log: stderr, prefix: "status"}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if err := r.status(ctx, *name, stdout); err != nil {
		fmt.Fprintln(stderr, "status:", err)
		return exitSetup
	}
	return exitOK
}

func (r *registrar) status(ctx context.Context, name string, w io.Writer) error {
	raw, found, err := r.dc.Get(ctx, enroll.BindingRes, name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("binding %s does not exist", name)
	}
	var b enroll.Binding
	if err := json.Unmarshal(raw, &b); err != nil {
		return fmt.Errorf("binding %s: %w", name, err)
	}
	fmt.Fprintf(w, "binding:  %s\n", describeBinding(&b))
	if s, err := b.Settings(); err == nil {
		fmt.Fprintf(w, "address:  %s\n", s.Address)
		if s.Location != "" {
			fmt.Fprintf(w, "location: %s\n", s.Location)
		}
	} else if !errors.Is(err, enroll.ErrNotReady) {
		fmt.Fprintf(w, "address:  unusable: %v\n", err)
	}
	conn := b.Connection()
	if conn == "" {
		conn = "not reported (Connect before 0.2, or gateways that don't report sessions)"
	}
	if gw := b.Spec.GatewayRef; gw != "" {
		if raw, found, err := r.dc.Get(ctx, enroll.GatewayRes, gw); err == nil && found {
			var g enroll.Gateway
			if json.Unmarshal(raw, &g) == nil {
				if _, ok := g.Retired(); ok {
					conn = "gateway " + gw + " can never be ready: Connect retired its hostname; delete it and create it again"
				}
			}
		}
	}
	fmt.Fprintf(w, "gateway:  %s\n", conn)
	return nil
}

// remove deletes the device's objects and waits until they are gone. It
// checks all of them first, and deletes nothing if one was not made by
// pg-connect. The gateway stays, because other devices can use it.
func (r *registrar) remove(ctx context.Context, name string) error {
	type ref struct{ kind, res, name string }
	var found []ref
	for _, o := range []ref{
		{"DNSRecordSet", enroll.RecordSetRes, recordSetName(name)},
		{"binding", enroll.BindingRes, name},
		{"connector", enroll.ConnectorRes, name},
	} {
		b, ok, err := r.dc.Get(ctx, o.res, o.name)
		if err != nil {
			return err
		}
		if !ok {
			r.logf("%s %s does not exist", o.kind, o.name)
			continue
		}
		ours, err := enroll.Managed(b)
		if err != nil {
			return fmt.Errorf("%s %s: %w", o.kind, o.name, err)
		}
		if !ours {
			return fmt.Errorf("%s %s was not made by pg-connect; nothing was deleted", o.kind, o.name)
		}
		found = append(found, o)
	}
	for _, o := range found {
		if err := r.dc.Delete(ctx, o.res, o.name); err != nil {
			return err
		}
		if err := r.waitGone(ctx, o.res, o.name); err != nil {
			return err
		}
		r.logf("deleted %s %s", o.kind, o.name)
	}
	return nil
}

func recordSetName(device string) string { return "pg-connect-" + device }

// checkConfOut refuses a --conf-out that is, or leads to, the key file: writing
// the settings there would destroy the device key. It compares the cleaned
// paths, and file identity when both exist (a symlink or hard link).
func checkConfOut(confOut, keyFile string) error {
	abs, err := filepath.Abs(confOut)
	if err != nil {
		return err
	}
	if filepath.Clean(abs) == filepath.Clean(keyFile) {
		return errors.New("is the key file")
	}
	ci, err := os.Stat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !ci.Mode().IsRegular() {
		return errors.New("is not a regular file")
	}
	if ki, err := os.Stat(keyFile); err == nil && os.SameFile(ci, ki) {
		return errors.New("is the key file (through a link)")
	}
	return nil
}

// writeConf writes the settings next to the destination and renames them into
// place, so a failed write leaves the old file whole and a symlink at the
// destination is replaced, not followed. The key check runs again, because the
// key may have been created since the first one.
func writeConf(confOut, keyFile, conf string) error {
	if err := checkConfOut(confOut, keyFile); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(confOut), "."+filepath.Base(confOut)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	if _, err := f.WriteString(conf); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, confOut)
}

// publishName creates or updates an AAAA record for the device's address in
// the network's private zone and returns the full name. The record set is
// named after the device and labelled as ours; one we did not create is never
// changed. Private-zone record sets report Accepted but never Programmed, and
// in tests they resolved within seconds, so nothing waits here.
func (r *registrar) publishName(ctx context.Context, device, rel, network string, s enroll.Settings) (string, error) {
	b, err := r.dc.List(ctx, enroll.ZoneRes)
	if err != nil {
		return "", err
	}
	var l struct{ Items []enroll.Zone }
	if err := json.Unmarshal(b, &l); err != nil {
		return "", fmt.Errorf("list DNS zones: %w", err)
	}
	z, err := enroll.PrivateZone(l.Items, network)
	if err != nil {
		return "", err
	}
	domain := strings.TrimSuffix(z.Spec.DomainName, ".")
	if err := enroll.CheckDNSName(rel, domain); err != nil {
		return "", err
	}
	setName := recordSetName(device)
	cur, found, err := r.dc.Get(ctx, enroll.RecordSetRes, setName)
	if err != nil {
		return "", err
	}
	if found {
		var rs enroll.RecordSet
		if err := json.Unmarshal(cur, &rs); err != nil {
			return "", err
		}
		if rs.Metadata.Labels[enroll.Label] != enroll.LabelValue {
			return "", fmt.Errorf("DNSRecordSet %s exists and was not made by pg-connect; not changing it", setName)
		}
	}
	// Another record set in the zone already owning this name would make the answer ambiguous.
	all, err := r.dc.List(ctx, enroll.RecordSetRes)
	if err != nil {
		return "", err
	}
	var sets struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			enroll.RecordSet
		}
	}
	if err := json.Unmarshal(all, &sets); err != nil {
		return "", fmt.Errorf("list DNS record sets: %w", err)
	}
	// DNS names are case-insensitive, and a record may be relative or absolute (with or without the trailing dot).
	short, full := strings.ToLower(rel), strings.ToLower(rel+"."+domain)
	for _, it := range sets.Items {
		if it.Metadata.Name == setName || it.Spec.DNSZoneRef.Name != z.Metadata.Name {
			continue
		}
		for _, rec := range it.Spec.Records {
			if n := strings.ToLower(strings.TrimSuffix(rec.Name, ".")); n == short || n == full {
				return "", fmt.Errorf("the name %s is already published by DNSRecordSet %s", rel+"."+domain, it.Metadata.Name)
			}
		}
	}
	if err := r.dc.Apply(ctx, enroll.RecordSetRes, setName, enroll.RecordSetManifest(r.namespace, setName, z.Metadata.Name, rel, s.Address)); err != nil {
		return "", err
	}
	fqdn := rel + "." + domain
	r.logf("published %s AAAA %s (DNSRecordSet %s, zone %s)", fqdn, s.Address, setName, z.Metadata.Name)
	return fqdn, nil
}

// api is what register needs from the Connect API.
type api interface {
	// Get fetches one object as JSON; found is false for NotFound.
	Get(ctx context.Context, res, name string) (obj []byte, found bool, err error)
	List(ctx context.Context, res string) ([]byte, error)
	Apply(ctx context.Context, res, name string, manifest []byte) error
	Delete(ctx context.Context, res, name string) error
}

type registrar struct {
	dc          api
	namespace   string
	log         io.Writer
	prefix      string // of log lines; "register" if empty
	poll, stall time.Duration
}

func (r *registrar) logf(f string, a ...any) {
	p := r.prefix
	if p == "" {
		p = "register"
	}
	fmt.Fprintf(r.log, p+": "+f+"\n", a...)
}

func (r *registrar) run(ctx context.Context, name, keyFile string, pub ed25519.PublicKey, gateway, network string, createGW bool) (enroll.Settings, error) {
	if pub == nil {
		var err error
		if pub, err = r.key(keyFile); err != nil {
			return enroll.Settings{}, err
		}
	}
	gw, err := r.gateway(ctx, gateway, network, createGW)
	if err != nil {
		return enroll.Settings{}, err
	}
	if err := r.ensureConnector(ctx, name, pub); err != nil {
		return enroll.Settings{}, err
	}
	return r.binding(ctx, name, gw, network)
}

// key loads the device key, or creates it. The key never leaves the file.
func (r *registrar) key(path string) (ed25519.PublicKey, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		pub, err := enroll.NewKeyFile(path)
		if err != nil {
			return nil, fmt.Errorf("create key file: %w", err)
		}
		r.logf("created a new device key in %s (0600)", path)
		return pub, nil
	}
	k, err := (&config.Config{KeyFile: path}).SigningKey() // the helper's own file rules
	if err != nil {
		return nil, err
	}
	r.logf("using the existing device key in %s", path)
	return k.Public().(ed25519.PublicKey), nil
}

func (r *registrar) gateway(ctx context.Context, name, network string, create bool) (string, error) {
	if name != "" {
		b, found, err := r.dc.Get(ctx, enroll.GatewayRes, name)
		if err != nil {
			return "", err
		}
		if !found {
			if !create {
				return "", fmt.Errorf("gateway %q does not exist (pass --create-gateway to create it)", name)
			}
			r.logf("creating gateway %s for network %s", name, network)
			return name, r.dc.Apply(ctx, enroll.GatewayRes, name, enroll.GatewayManifest(r.namespace, name, network))
		}
		var g enroll.Gateway
		if err := json.Unmarshal(b, &g); err != nil {
			return "", fmt.Errorf("gateway %s: %w", name, err)
		}
		if g.Spec.NetworkRef != network || g.Spec.ContractVersion != enroll.GatewayContract {
			return "", fmt.Errorf("gateway %s serves network %q with contract %q, want %q and %q",
				name, g.Spec.NetworkRef, g.Spec.ContractVersion, network, enroll.GatewayContract)
		}
		if msg, ok := g.Retired(); ok {
			return "", retiredError(name, msg)
		}
		return name, nil
	}
	b, err := r.dc.List(ctx, enroll.GatewayRes)
	if err != nil {
		return "", err
	}
	var l struct{ Items []enroll.Gateway }
	if err := json.Unmarshal(b, &l); err != nil {
		return "", fmt.Errorf("list gateways: %w", err)
	}
	var match, retired []string
	for _, g := range l.Items {
		if g.Spec.NetworkRef != network || g.Spec.ContractVersion != enroll.GatewayContract {
			continue
		}
		if _, ok := g.Retired(); ok {
			retired = append(retired, g.Metadata.Name)
			continue
		}
		match = append(match, g.Metadata.Name)
	}
	switch len(match) {
	case 1:
		r.logf("using gateway %s", match[0])
		return match[0], nil
	case 0:
		if len(retired) > 0 {
			return "", fmt.Errorf("the only %s gateways for network %q have retired hostnames and can never be ready (%s); "+
				"pass --gateway NEW --create-gateway, or delete one and create it again", enroll.GatewayContract, network, strings.Join(retired, ", "))
		}
		return "", fmt.Errorf("no %s gateway for network %q; pass --gateway NAME --create-gateway", enroll.GatewayContract, network)
	}
	return "", fmt.Errorf("several gateways serve network %q (%s); pass --gateway", network, strings.Join(match, ", "))
}

func retiredError(name, msg string) error {
	if msg != "" {
		msg = " (" + msg + ")"
	}
	return fmt.Errorf("gateway %s can never be ready: Connect retired its hostname%s. Delete the gateway and create it "+
		"again, or pass --gateway NEW --create-gateway, then run register again", name, msg)
}

// ensureConnector waits for the device to become ready. Never replace a
// connector registered with a different key, even if its name matches.
func (r *registrar) ensureConnector(ctx context.Context, name string, pub ed25519.PublicKey) error {
	b, found, err := r.dc.Get(ctx, enroll.ConnectorRes, name)
	if err != nil {
		return err
	}
	if found {
		var c enroll.Connector
		if err := json.Unmarshal(b, &c); err != nil {
			return fmt.Errorf("connector %s: %w", name, err)
		}
		if !strings.EqualFold(c.Spec.PublicKey, enroll.PublicKeyHex(pub)) {
			return fmt.Errorf("connector %s exists with a different public key; pick another --name or the key file it was made from", name)
		}
		r.logf("connector %s exists with this key", name)
	} else {
		r.logf("creating connector %s", name)
		if err := r.dc.Apply(ctx, enroll.ConnectorRes, name, enroll.ConnectorManifest(r.namespace, name, pub)); err != nil {
			return err
		}
	}
	for {
		b, found, err := r.dc.Get(ctx, enroll.ConnectorRes, name)
		if err != nil {
			return err
		}
		var c enroll.Connector
		if found {
			if err := json.Unmarshal(b, &c); err != nil {
				return err
			}
			if rc := enroll.Cond(c.Status.Conditions, "Ready"); rc != nil && rc.Status == "True" {
				return nil
			}
		}
		if err := r.sleep(ctx, "connector "+name+" to be Ready"); err != nil {
			return err
		}
	}
}

// binding creates the binding if needed and waits until it is Ready. Two
// Connect behaviours seen in production (2026-12-16) are handled:
//   - a binding left at ConnectorNotFound after its Connector was deleted and
//     recreated never recovered; it is deleted and created again. On
//     2026-12-28 such a binding recovered by itself within 20 s, and a new
//     one was Ready in 9 s, so recreating it is still the quicker path;
//   - a new binding sometimes gets no status at all for many minutes; that is
//     reported, since nothing on our side fixes it.
func (r *registrar) binding(ctx context.Context, name, gateway, network string) (enroll.Settings, error) {
	want := enroll.BindingManifest(r.namespace, name, name, gateway, network)
	b, found, err := r.dc.Get(ctx, enroll.BindingRes, name)
	if err != nil {
		return enroll.Settings{}, err
	}
	if found {
		var cur enroll.Binding
		if err := json.Unmarshal(b, &cur); err != nil {
			return enroll.Settings{}, err
		}
		switch {
		case cur.Spec.ConnectorRef != name || cur.Spec.NetworkRef != network:
			return enroll.Settings{}, fmt.Errorf("binding %s exists for connector %q and network %q; pick another --name",
				name, cur.Spec.ConnectorRef, cur.Spec.NetworkRef)
		case connectorMissing(&cur):
			r.logf("binding %s is stuck at ConnectorNotFound (its connector was recreated); deleting and recreating it", name)
			if err := r.dc.Delete(ctx, enroll.BindingRes, name); err != nil {
				return enroll.Settings{}, err
			}
			if err := r.waitGone(ctx, enroll.BindingRes, name); err != nil {
				return enroll.Settings{}, err
			}
			found = false
		case cur.Spec.GatewayRef != gateway:
			r.logf("binding %s moves from gateway %s to %s", name, cur.Spec.GatewayRef, gateway)
		default:
			r.logf("binding %s exists", name)
		}
	}
	if !found {
		r.logf("creating binding %s (gateway %s, network %s)", name, gateway, network)
	}
	if err := r.dc.Apply(ctx, enroll.BindingRes, name, want); err != nil {
		return enroll.Settings{}, err
	}
	return r.waitForBinding(ctx, name, gateway, network)
}

// waitForBinding waits for both the requested spec and its matching status.
// A gateway move can leave the previous gateway's Ready condition visible.
func (r *registrar) waitForBinding(ctx context.Context, name, gateway, network string) (enroll.Settings, error) {
	start := time.Now()
	var last string
	warned := false
	for {
		b, found, err := r.dc.Get(ctx, enroll.BindingRes, name)
		if err != nil {
			return enroll.Settings{}, err
		}
		if found {
			var cur enroll.Binding
			if err := json.Unmarshal(b, &cur); err != nil {
				return enroll.Settings{}, err
			}
			if cur.Spec.ConnectorRef != name || cur.Spec.GatewayRef != gateway || cur.Spec.NetworkRef != network {
				// Our apply is not visible yet, or someone changed the binding: its status is not ours to use.
				if err := r.sleep(ctx, "binding "+name+" to show gateway "+gateway); err != nil {
					return enroll.Settings{}, err
				}
				continue
			}
			s, err := cur.Settings()
			if err == nil {
				if last == "" {
					r.logf("binding %s is Ready", name)
				} else {
					r.logf("binding %s Ready after %.0f s", name, time.Since(start).Seconds())
				}
				return s, nil
			}
			if !errors.Is(err, enroll.ErrNotReady) {
				return enroll.Settings{}, err
			}
			if st := describeBinding(&cur); st != last {
				r.logf("binding %s: %s", name, st)
				last = st
			}
			if connectorMissing(&cur) && time.Since(start) > r.stall {
				return enroll.Settings{}, fmt.Errorf("binding %s stays at ConnectorNotFound although connector %s exists", name, name)
			}
			if cur.Unreconciled() && time.Since(start) > r.stall && !warned {
				warned = true
				r.logf("binding %s has no status after %.0f s: Connect has not reconciled it yet. This was seen in production "+
					"and can last many minutes; waiting until --timeout. Deleting and recreating the binding later may help.",
					name, time.Since(start).Seconds())
			}
		}
		if err := r.sleep(ctx, "binding "+name+" to be Ready (last: "+last+")"); err != nil {
			return enroll.Settings{}, err
		}
	}
}

func connectorMissing(b *enroll.Binding) bool {
	c := enroll.Cond(b.Status.Conditions, "Ready")
	return c != nil && c.Status == "False" && c.Reason == "ConnectorNotFound"
}

func describeBinding(b *enroll.Binding) string {
	if b.Unreconciled() {
		return "no status yet"
	}
	if !b.Current() {
		return "status not yet updated for the current spec"
	}
	c := enroll.Cond(b.Status.Conditions, "Ready")
	if c == nil {
		return "no Ready condition"
	}
	return fmt.Sprintf("Ready=%s reason=%s", c.Status, c.Reason)
}

func (r *registrar) waitGone(ctx context.Context, res, name string) error {
	for {
		_, found, err := r.dc.Get(ctx, res, name)
		if err != nil || !found {
			return err
		}
		if err := r.sleep(ctx, name+" to be deleted"); err != nil {
			return err
		}
	}
}

func (r *registrar) sleep(ctx context.Context, what string) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("timed out waiting for %s", what)
	case <-time.After(r.poll):
		return nil
	}
}
