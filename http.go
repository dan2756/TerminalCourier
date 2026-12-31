package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

var httpClient = &http.Client{Timeout: timeout, CheckRedirect: checkRedirect}

// checkRedirect follows a redirect only if it keeps the method, stays on
// https, and stays on the same host and port. On a 301, 302 or 303, net/http
// would follow a POST with a GET that has no body, which loses the message
// but still gets a 2xx from most servers. A hop from https to http would
// send the webhook path, and any Authorization token, in cleartext. A 307
// or 308 to another host, including a subdomain, or to another port on the
// same host, would replay the POST body: the ntfy topic, or the Pushover
// token and user key.
func checkRedirect(req *http.Request, via []*http.Request) error {
	// net/http sets Referer to the URL we just called. For a webhook that
	// URL is the secret, so it must not be forwarded to the next host.
	req.Header.Del("Referer")
	if via[0].URL != nil && via[0].URL.Scheme == "https" && (req.URL == nil || req.URL.Scheme != "https") {
		return errors.New("refusing to follow a redirect from https to a non-https URL")
	}
	if !sameRedirectHost(via[0].URL, req.URL) {
		return errors.New("refusing to follow a redirect to a different host")
	}
	if req.Method != via[0].Method {
		return fmt.Errorf("redirected with HTTP %s, which would drop the message; use the URL it redirects to", oneLine(req.Response.Status))
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

// sameRedirectHost reports whether a and b are the same host and port. A
// redirect to another host, including a subdomain, or to another port on
// the same host, is refused so the POST body and any Authorization token
// stay with the service they were sent to. The usual http-to-https upgrade
// from port 80 to 443 is allowed.
func sameRedirectHost(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	if redirectPort(a) == redirectPort(b) {
		return true
	}
	return strings.EqualFold(a.Scheme, "http") && strings.EqualFold(b.Scheme, "https") &&
		redirectPort(a) == "80" && redirectPort(b) == "443"
}

// redirectPort returns the URL's port, or the default for its scheme.
func redirectPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// redacted stands in for secrets in --dry-run output.
const redacted = "REDACTED"

// request is an HTTP request a sink wants to make, kept as plain data so
// that --dry-run can print it instead.
type request struct {
	method string
	url    string
	header http.Header
	body   []byte
}

// jsonRequest builds a POST of v as JSON.
func jsonRequest(endpoint string, v any) (*request, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return &request{
		method: http.MethodPost,
		url:    endpoint,
		header: http.Header{"Content-Type": {"application/json"}},
		body:   bytes.TrimSuffix(buf.Bytes(), []byte("\n")),
	}, nil
}

// formRequest builds a URL-encoded form POST.
func formRequest(endpoint string, form url.Values) *request {
	return &request{
		method: http.MethodPost,
		url:    endpoint,
		header: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}},
		body:   []byte(form.Encode()),
	}
}

// String formats r for --dry-run, much as it would go over the wire.
func (r *request) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", r.method, r.url)
	for _, k := range slices.Sorted(maps.Keys(r.header)) {
		for _, v := range r.header[k] {
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	fmt.Fprintf(&b, "\n%s\n", r.body)
	return b.String()
}

// send makes the request and turns a non-2xx response into an error.
func (r *request) send(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, bytes.NewReader(r.body))
	if err != nil {
		return scrubURL(err)
	}
	for k, vs := range r.header {
		req.Header[k] = vs
	}
	req.Header.Set("User-Agent", "notify/"+versionString())
	resp, err := httpClient.Do(req)
	if err != nil {
		return scrubURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &httpError{Status: resp.Status, Detail: errorDetail(b)}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// sendRequest and previewRequest implement Sink.Send and Sink.Preview for
// sinks that make a single HTTP request.
func sendRequest(ctx context.Context, build func(Message) (*request, error), m Message) error {
	r, err := build(m)
	if err != nil {
		return err
	}
	return r.send(ctx)
}

func previewRequest(build func(Message) (*request, error), m Message) (string, error) {
	r, err := build(m)
	if err != nil {
		return "", err
	}
	return r.String(), nil
}

// scrubURL redacts the URL that net/http puts in its errors. For a webhook
// the URL is the secret, and the error ends up in scrollback and CI logs.
func scrubURL(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	if ue.Timeout() {
		return fmt.Errorf("%s %s: timed out after %v", ue.Op, redactURL(ue.URL), timeout)
	}
	return fmt.Errorf("%s %s: %w", ue.Op, redactURL(ue.URL), ue.Err)
}

// checkHTTPURL reports whether raw is an absolute http or https URL.
// The URL itself is left out of the error: for a webhook it is the secret.
func checkHTTPURL(raw, what string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s must be an http or https URL", what)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	}
	return fmt.Errorf("%s must be an http or https URL", what)
}

// redactURL keeps only the scheme and host of a webhook URL, since the
// rest of it is the secret.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return redacted
	}
	return u.Scheme + "://" + u.Host + "/" + redacted
}

// httpError is a non-2xx response from a service.
type httpError struct {
	Status string // e.g. "404 Not Found"
	Detail string // reason given in the response body, if any
}

func (e *httpError) Error() string {
	status := oneLine(e.Status)
	if e.Detail == "" {
		return "HTTP " + status
	}
	return fmt.Sprintf("HTTP %s: %s", status, oneLine(e.Detail))
}

// oneLine flattens s to a single line and drops characters that would
// change how the terminal displays it. Control characters (ESC, CR) can
// rewrite the screen; format characters such as bidi overrides can
// reorder the rest of the line.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// errorDetail pulls a short, single-line reason out of an error response.
// JSON bodies from Pushover ("errors"), Discord ("message") and ntfy
// ("error") are reduced to their reason; anything else is the body text.
func errorDetail(body []byte) string {
	var v struct {
		Errors  []string `json:"errors"`
		Message string   `json:"message"`
		Error   string   `json:"error"`
	}
	// Unmarshal fills what it can even when other fields don't match.
	_ = json.Unmarshal(body, &v)
	switch {
	case len(v.Errors) > 0:
		return oneLine(strings.Join(v.Errors, "; "))
	case v.Message != "":
		return oneLine(v.Message)
	case v.Error != "":
		return oneLine(v.Error)
	}
	return truncate(oneLine(string(body)), 200)
}
