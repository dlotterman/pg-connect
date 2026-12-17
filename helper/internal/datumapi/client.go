// Package datumapi is the small part of the Datum API that `pg-connect-helper
// register` needs: get, list, apply and delete of namespaced objects in one
// project. It speaks HTTPS and JSON with the standard library, so enrollment
// needs no other program. The running helper never uses it.
package datumapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// DefaultURL is the production API.
	DefaultURL = "https://api.datum.net"
	// FieldManager owns the fields that apply sets.
	FieldManager = "pg-connect"

	apiVersion   = "v1alpha1" // of every group register uses
	maxBody      = 16 << 20
	callTimeout  = 30 * time.Second
	maxErrorText = 400
)

// segment is what may appear as one path element: a Kubernetes-style name.
var segment = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// Client calls the API of one project and namespace.
type Client struct {
	base      string // the project's control plane
	namespace string
	tokens    TokenSource
	http      *http.Client
}

// New returns a client for a project. hc nil means a default client that
// honors the standard proxy variables.
func New(apiURL, project, namespace string, tokens TokenSource, hc *http.Client) (*Client, error) {
	u, err := httpsURL(apiURL)
	if err != nil {
		return nil, fmt.Errorf("API URL: %w", err)
	}
	if !segment.MatchString(project) {
		return nil, fmt.Errorf("project %q is not a valid project name", project)
	}
	if !segment.MatchString(namespace) {
		return nil, fmt.Errorf("namespace %q is not a valid name", namespace)
	}
	return &Client{
		base: strings.TrimSuffix(u.String(), "/") + "/apis/resourcemanager.miloapis.com/v1alpha1/projects/" +
			project + "/control-plane",
		namespace: namespace, tokens: tokens, http: httpClient(hc),
	}, nil
}

// httpsURL accepts only an https URL without user info, query or fragment,
// because every request carries a credential.
func httpsURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, errors.New("not a valid URL")
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("want https://host[/path], got scheme %q host %q", u.Scheme, u.Host)
	}
	return u, nil
}

// httpClient never follows a redirect: the API and the token endpoint answer
// directly, and a credential must not travel to another place.
func httpClient(hc *http.Client) *http.Client {
	c := http.Client{}
	if hc != nil {
		c = *hc
	}
	c.Timeout = callTimeout
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// path is the collection URL of res, written resource.group.
func (c *Client) path(res, name string) (string, error) {
	plural, group, ok := strings.Cut(res, ".")
	if !ok || !segment.MatchString(plural) || !segment.MatchString(group) {
		return "", fmt.Errorf("resource %q is not resource.group", res)
	}
	p := c.base + "/apis/" + group + "/" + apiVersion + "/namespaces/" + c.namespace + "/" + plural
	if name != "" {
		if !segment.MatchString(name) {
			return "", fmt.Errorf("%q is not a valid object name", name)
		}
		p += "/" + name
	}
	return p, nil
}

// Error is a refusal by the API.
type Error struct {
	Method, What string
	Code         int
	Message      string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("Datum API: %s %s: HTTP %d", e.Method, e.What, e.Code)
	if e.Message != "" {
		s += ": " + e.Message
	}
	switch e.Code {
	case http.StatusUnauthorized:
		s += " (the access token was refused; it may have expired)"
	case http.StatusForbidden:
		s += " (check the project name and that this identity may manage it)"
	}
	return s
}

func (c *Client) do(ctx context.Context, method, u, what, contentType string, body []byte) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		tok, err := c.tokens.Token(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "pg-connect-helper")
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("Datum API: %w", err)
		}
		b, err := readBody(resp)
		if err != nil {
			return nil, fmt.Errorf("Datum API: %s %s: %w", method, what, err)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.tokens.Refused(tok) {
			continue // the source can produce a new token
		}
		if resp.StatusCode/100 != 2 {
			return nil, &Error{Method: method, What: what, Code: resp.StatusCode, Message: statusMessage(b)}
		}
		return b, nil
	}
}

func readBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBody {
		return nil, fmt.Errorf("response is larger than %d bytes", maxBody)
	}
	return b, nil
}

// statusMessage takes the message of a Kubernetes Status. Any other body (a
// proxy's HTML page) is left out.
func statusMessage(b []byte) string {
	var s struct{ Message string }
	if json.Unmarshal(b, &s) != nil {
		return ""
	}
	return clip(s.Message)
}

func clip(s string) string {
	if len(s) > maxErrorText {
		return s[:maxErrorText] + "..."
	}
	return s
}

// Get fetches one object; found is false if it does not exist.
func (c *Client) Get(ctx context.Context, res, name string) (obj []byte, found bool, err error) {
	u, err := c.path(res, name)
	if err != nil {
		return nil, false, err
	}
	b, err := c.do(ctx, http.MethodGet, u, res+"/"+name, "", nil)
	if notFound(err, name) {
		return nil, false, nil
	}
	return b, err == nil, err
}

// notFound tells a missing object from a missing API: only the former names
// the object. A project without Connect answers 404 for the whole resource.
func notFound(err error, name string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == http.StatusNotFound && strings.Contains(e.Message, `"`+name+`"`)
}

// List fetches every object of a resource in the namespace.
func (c *Client) List(ctx context.Context, res string) ([]byte, error) {
	u, err := c.path(res, "")
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodGet, u, res, "", nil) // no limit parameter, so the answer is not paged
}

// Apply creates or updates res/name with a server-side apply. It takes over
// fields that another manager set, as the caller decided that the object is ours.
func (c *Client) Apply(ctx context.Context, res, name string, manifest []byte) error {
	u, err := c.path(res, name)
	if err != nil {
		return err
	}
	if name == "" {
		return errors.New("apply needs an object name")
	}
	// JSON is YAML, so the manifest is a valid apply patch as it is.
	_, err = c.do(ctx, http.MethodPatch, u+"?fieldManager="+FieldManager+"&force=true", res+"/"+name,
		"application/apply-patch+yaml", manifest)
	return err
}

// Delete starts the deletion of one object and does not wait. An object that
// is already gone is not an error.
func (c *Client) Delete(ctx context.Context, res, name string) error {
	if name == "" {
		return errors.New("delete needs an object name") // without one, the URL is the collection
	}
	u, err := c.path(res, name)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodDelete, u, res+"/"+name, "", nil)
	if notFound(err, name) {
		return nil
	}
	return err
}
