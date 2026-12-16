// Package oauth verifies OAuth access tokens (RS256/ES256 compact JWS) for the
// pg_connect_oauth PostgreSQL validator module, and serves the validator's
// Unix-socket protocol. It holds the only crypto and the only HTTP client of
// the feature; the PostgreSQL side delegates to it. Contract: docs/helper-contract.md,
// "OAuth verification".
//
// Tokens are never logged. Reasons are fixed strings; the only token-derived
// value that may appear in a log is a short hash of the jti of a token whose
// signature verified.
package oauth
