// pg-connect-helper: the unprivileged helper of the pg_connect PostgreSQL
// extension. It joins a Datum gVPC with connect-go, runs a userspace gVisor
// TCP/IP stack on the assigned IPv6 address, admits connections on
// [addr]:port at SYN time by peer policy, and splices each to the local
// PostgreSQL from a loopback source chosen by that policy.
//
//	pg-connect-helper pgc-supervised-v2 --status-fd 3 --config-fd 4   (supervised)
//	pg-connect-helper run [flags]                                     (by hand)
//
// The interface to the supervisor is docs/helper-contract.md.
package main

import (
	"fmt"
	"os"

	"pg-connect/helper/internal/config"
)

func main() { os.Exit(run(os.Args)) }

const usage = `usage:
  pg-connect-helper --version
  pg-connect-helper pgc-supervised-v2 --status-fd 3 --config-fd 4
                                           (launched by the pg_connect worker, which sends the
                                            settings over descriptor 4)
  pg-connect-helper run --authority H[:P] --vpc NS/NAME --policy FILE
        (--key-file FILE | --grant-file FILE) [--endpoint H:P] [--server-name NAME] [--ca-file FILE]
        [--backend 127.0.0.1:5432] [--listen-port 5432] [--http auto|h3|h2] [--require-tls off|on]
        [--sandbox on|off]
        [--max-connections 64] [--max-pending 16] [--max-connections-per-peer 8]
        [--setup-timeout-ms 10000] [--drain-timeout-ms 10000] [--keepalive-ms 5000]
        [--oauth-issuer URL --oauth-audience AUD --oauth-socket PATH
         [--oauth-identity-claim email|sub] [--oauth-ca-file FILE]]
        [--log-level info]                 (manual testing; no status channel)
  pg-connect-helper oauth-serve --oauth-issuer URL --oauth-audience AUD --oauth-socket PATH
        [--oauth-identity-claim email|sub] [--oauth-ca-file FILE] [--log-level info]
                                           (the OAuth verifier alone, no tunnel)
  pg-connect-helper keygen --key-file FILE|-
                                           (create the device key and print its public half;
                                            with -, print the private key first and store nothing)
  pg-connect-helper register --project P --name NAME (--key-file FILE [--public-key HEX] | --public-key HEX)
        (--credentials-file FILE | --token-file FILE|-) [--api-url URL]
        [--gateway G [--create-gateway]] [--network default] [--namespace default]
        [--conf-out FILE] [--dns-name NAME] [--timeout 5m]
                                           (one-time enrollment with the Datum API: key, Connector,
                                            binding; prints the pg_connect settings, or with
                                            --public-key alone the pg_connect_configure() statement)
  pg-connect-helper unregister --project P --name NAME (--credentials-file FILE | --token-file FILE|-)
        [--api-url URL] [--namespace default] [--timeout 2m]
                                           (delete the Connector, binding and DNS name that register made)
  pg-connect-helper status --project P --name NAME (--credentials-file FILE | --token-file FILE|-)
        [--api-url URL] [--namespace default] [--timeout 30s]
                                           (show the binding, the address, and whether the gateway
                                            holds a session for the device)
`

func run(args []string) int {
	// The launch word is checked before anything else, and before fd 3 or 4
	// is touched: a wrong word exits 2 without writing to the status channel.
	if len(args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		return exitConfig
	}
	switch args[1] {
	case "--version", "version":
		fmt.Println("pg-connect-helper", version)
		return exitOK
	case config.LaunchWord:
		return serve(args[2:], true)
	case "run":
		return serve(args[2:], false)
	case "oauth-serve":
		return serveOAuth(args[2:])
	case "keygen":
		return keygen(args[2:], os.Stdout, os.Stderr)
	case "unregister":
		return unregister(args[2:], os.Stdin, os.Stderr)
	case "register":
		return register(args[2:], os.Stdout, os.Stderr)
	case "status":
		return bindingStatus(args[2:], os.Stdin, os.Stdout, os.Stderr)
	}
	fmt.Fprintf(os.Stderr, "pg-connect-helper: first argument must be %s (got %q)\n", config.LaunchWord, args[1])
	return exitConfig
}
