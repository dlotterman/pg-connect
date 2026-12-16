//go:build !testhooks

package oauth

// allowHTTP is false in production builds: the issuer and jwks_uri must be
// https. The testhooks build allows http for local fake issuers.
const allowHTTP = false
