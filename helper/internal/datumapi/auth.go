package datumapi

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// TokenSource supplies the access token for each call.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	// Refused reports that the API refused tok, and returns whether the next
	// Token call can give a different one.
	Refused(tok string) bool
}

type staticToken string

// StaticToken uses one access token until it expires.
func StaticToken(s string) (TokenSource, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("the access token is empty")
	}
	for _, c := range s {
		if c <= ' ' || c > '~' {
			return nil, errors.New("the access token holds a space or a control character; want the token alone")
		}
	}
	return staticToken(s), nil
}

func (t staticToken) Token(context.Context) (string, error) { return string(t), nil }
func (staticToken) Refused(string) bool                     { return false }

const (
	serviceAccountType = "datum_service_account"
	// The portal's files leave out token_uri and api_endpoint, and carry this
	// scope. Its last part asks for the API's audience: without it the exchange
	// succeeds, but the API answers 401.
	defaultTokenURL     = "https://auth.datum.net/oauth/v2/token"
	defaultScope        = "openid profile email offline_access urn:zitadel:iam:org:project:id:328728232553618699:aud"
	assertionLifetime   = time.Minute
	refreshBeforeExpiry = time.Minute
)

// ServiceAccount exchanges a Datum service account key for access tokens
// (RFC 7523, the JWT bearer grant), and again when one is about to expire.
type ServiceAccount struct {
	APIURL string // api_endpoint of the file; may be empty

	clientID, scope  string
	tokenURL, issuer string
	signer           jose.Signer
	http             *http.Client
	now              func() time.Time

	token  string
	expiry time.Time
}

// ParseServiceAccount reads the credentials file that the Datum portal
// issues. Errors name fields, never their values. hc nil means the default client.
func ParseServiceAccount(b []byte, hc *http.Client) (*ServiceAccount, error) {
	var f struct {
		Type         string `json:"type"`
		APIEndpoint  string `json:"api_endpoint"`
		TokenURI     string `json:"token_uri"`
		Scope        string `json:"scope"`
		ClientID     string `json:"client_id"`
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
	}
	if json.Unmarshal(b, &f) != nil {
		return nil, errors.New("not a JSON credentials file")
	}
	if f.Type != serviceAccountType {
		return nil, fmt.Errorf("type is %q, want %q", clip(f.Type), serviceAccountType)
	}
	for _, r := range []struct{ name, v string }{{"client_id", f.ClientID},
		{"private_key_id", f.PrivateKeyID}, {"private_key", f.PrivateKey}} {
		if r.v == "" {
			return nil, fmt.Errorf("%s is missing", r.name)
		}
	}
	if f.TokenURI == "" {
		f.TokenURI = defaultTokenURL
	}
	if f.Scope == "" {
		if f.TokenURI != defaultTokenURL { // the audience differs outside production
			return nil, errors.New("scope is missing")
		}
		f.Scope = defaultScope
	}
	u, err := httpsURL(f.TokenURI)
	if err != nil {
		return nil, fmt.Errorf("token_uri: %w", err)
	}
	if f.APIEndpoint != "" {
		if _, err := httpsURL(f.APIEndpoint); err != nil {
			return nil, fmt.Errorf("api_endpoint: %w", err)
		}
	}
	key, err := rsaKey(f.PrivateKey)
	if err != nil {
		return nil, err
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: f.PrivateKeyID}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return nil, errors.New("private_key cannot sign RS256")
	}
	s := &ServiceAccount{APIURL: f.APIEndpoint, clientID: f.ClientID, scope: f.Scope, tokenURL: u.String(),
		issuer: u.Scheme + "://" + u.Host, signer: signer, http: httpClient(hc), now: time.Now}
	return s, nil
}

func rsaKey(s string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(s))
	if block == nil {
		return nil, errors.New("private_key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("private_key is neither PKCS #1 nor PKCS #8")
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private_key is not an RSA key")
	}
	return rk, nil
}

// Refused drops tok, so that the next call exchanges a new one.
func (s *ServiceAccount) Refused(tok string) bool {
	if tok == s.token {
		s.token = ""
	}
	return true
}

// Token returns the current access token, or exchanges a new one. Not safe
// for concurrent use; register makes one call at a time.
func (s *ServiceAccount) Token(ctx context.Context) (string, error) {
	if s.token != "" && s.now().Add(refreshBeforeExpiry).Before(s.expiry) {
		return s.token, nil
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	now := s.now()
	assertion, err := jwt.Signed(s.signer).Claims(jwt.Claims{
		Issuer: s.clientID, Subject: s.clientID, Audience: jwt.Audience{s.issuer}, ID: hex.EncodeToString(id[:]),
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(assertionLifetime)),
	}).Serialize()
	if err != nil {
		return "", errors.New("service account login: cannot sign the assertion")
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion": {assertion}, "scope": {s.scope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("service account login: %w", err)
	}
	b, err := readBody(resp)
	if err != nil {
		return "", fmt.Errorf("service account login: %w", err)
	}
	var r struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	jsonErr := json.Unmarshal(b, &r)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("service account login: HTTP %d: %s", resp.StatusCode,
			strings.TrimSpace(clip(r.Error)+" "+clip(r.Description)))
	}
	if jsonErr != nil || r.AccessToken == "" {
		return "", errors.New("service account login: the answer holds no access token")
	}
	if _, err := StaticToken(r.AccessToken); err != nil {
		return "", errors.New("service account login: the answer holds an invalid access token")
	}
	// Without expires_in the token is used once, then exchanged again.
	s.token, s.expiry = r.AccessToken, now.Add(time.Duration(r.ExpiresIn)*time.Second)
	return s.token, nil
}
