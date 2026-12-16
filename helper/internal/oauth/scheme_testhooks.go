//go:build testhooks

package oauth

// allowHTTP lets test builds talk to a plain-http fake issuer. It is a
// compile-time constant, so production binaries cannot be switched into it.
const allowHTTP = true
