package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNtfy(t *testing.T) {
	srv := newCapture(t, http.StatusOK, `{"id":"abc"}`)
	n := &Ntfy{Server: srv.URL + "/", Topic: "builds", Token: "tk_secret"}
	if err := n.Send(context.Background(), Message{Title: "Bau ✓", Body: "fertig"}); err != nil {
		t.Fatal(err)
	}
	if srv.path != "/" {
		t.Errorf("posted to %q, want the server root", srv.path)
	}
	if got := srv.header.Get("Authorization"); got != "Bearer tk_secret" {
		t.Errorf("Authorization = %q", got)
	}
	var got ntfyMessage
	if err := json.Unmarshal(srv.body, &got); err != nil {
		t.Fatal(err)
	}
	want := ntfyMessage{Topic: "builds", Message: "fertig", Title: "Bau ✓"}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestNtfyNoToken(t *testing.T) {
	srv := newCapture(t, http.StatusOK, "{}")
	n := &Ntfy{Server: srv.URL, Topic: "builds"}
	if err := n.Send(context.Background(), Message{Body: "hi"}); err != nil {
		t.Fatal(err)
	}
	if got := srv.header.Get("Authorization"); got != "" {
		t.Errorf("unexpected Authorization header %q", got)
	}
}

func TestNtfyError(t *testing.T) {
	srv := newCapture(t, http.StatusForbidden, `{"code":40301,"http":403,"error":"forbidden"}`)
	err := (&Ntfy{Server: srv.URL, Topic: "x"}).Send(context.Background(), Message{Body: "hi"})
	if err == nil || err.Error() != "HTTP 403 Forbidden: forbidden" {
		t.Errorf("err = %v", err)
	}
}

func TestDiscord(t *testing.T) {
	srv := newCapture(t, http.StatusNoContent, "")
	d := &Discord{Webhook: srv.URL + "/api/webhooks/1/tok"}
	if err := d.Send(context.Background(), Message{Title: "CI", Body: "@everyone tests passed"}); err != nil {
		t.Fatal(err)
	}
	if srv.path != "/api/webhooks/1/tok" {
		t.Errorf("posted to %q", srv.path)
	}
	body := string(srv.body)
	if !strings.Contains(body, `"content":"**CI**\n@everyone tests passed"`) {
		t.Errorf("body %s", body)
	}
	if !strings.Contains(body, `"allowed_mentions":{"parse":[]}`) {
		t.Errorf("body %s does not disable mentions", body)
	}
}

func TestDiscordError(t *testing.T) {
	srv := newCapture(t, http.StatusNotFound, `{"message": "Unknown Webhook", "code": 10015}`)
	err := (&Discord{Webhook: srv.URL}).Send(context.Background(), Message{Body: "hi"})
	if err == nil || err.Error() != "HTTP 404 Not Found: Unknown Webhook" {
		t.Errorf("err = %v", err)
	}
}

func TestPushover(t *testing.T) {
	srv := newCapture(t, http.StatusOK, `{"status":1,"request":"abc"}`)
	p := &Pushover{Token: "app-token", User: "user-key", URL: srv.URL + "/1/messages.json"}
	if err := p.Send(context.Background(), Message{Title: "backup", Body: "done & dusted", Priority: High}); err != nil {
		t.Fatal(err)
	}
	if srv.path != "/1/messages.json" {
		t.Errorf("posted to %q", srv.path)
	}
	if ct := srv.header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q", ct)
	}
	form, err := url.ParseQuery(string(srv.body))
	if err != nil {
		t.Fatal(err)
	}
	want := url.Values{
		"token":    {"app-token"},
		"user":     {"user-key"},
		"message":  {"done & dusted"},
		"title":    {"backup"},
		"priority": {"1"},
	}
	if form.Encode() != want.Encode() {
		t.Errorf("form = %v, want %v", form, want)
	}
}

func TestPushoverError(t *testing.T) {
	srv := newCapture(t, http.StatusBadRequest, `{"user":"invalid","errors":["user identifier is invalid"],"status":0}`)
	err := (&Pushover{Token: "t", User: "u", URL: srv.URL}).Send(context.Background(), Message{Body: "hi"})
	if err == nil || err.Error() != "HTTP 400 Bad Request: user identifier is invalid" {
		t.Errorf("err = %v", err)
	}
}

func TestParsePriority(t *testing.T) {
	for in, want := range map[string]Priority{"": Normal, "normal": Normal, "LOW": Low, " high ": High} {
		got, err := parsePriority(in)
		if err != nil || got != want {
			t.Errorf("parsePriority(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := parsePriority("urgent"); err == nil {
		t.Error("parsePriority(urgent) should fail")
	}
}

func TestPriorityMapping(t *testing.T) {
	for _, tt := range []struct {
		p               Priority
		ntfy, flags     int
		pushover        string
		pushoverPresent bool
	}{
		{Low, 2, discordSuppressNotifications, "-1", true},
		{Normal, 0, 0, "", false},
		{High, 4, 0, "1", true},
	} {
		m := Message{Body: "hi", Priority: tt.p}

		srv := newCapture(t, http.StatusOK, "{}")
		if err := (&Ntfy{Server: srv.URL, Topic: "x"}).Send(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		var n ntfyMessage
		json.Unmarshal(srv.body, &n)
		if n.Priority != tt.ntfy {
			t.Errorf("%v: ntfy priority %d, want %d", tt.p, n.Priority, tt.ntfy)
		}

		if err := (&Discord{Webhook: srv.URL}).Send(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		var d discordMessage
		json.Unmarshal(srv.body, &d)
		if d.Flags != tt.flags {
			t.Errorf("%v: discord flags %d, want %d", tt.p, d.Flags, tt.flags)
		}

		if err := (&Pushover{URL: srv.URL}).Send(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		form, _ := url.ParseQuery(string(srv.body))
		if got, ok := form["priority"]; ok != tt.pushoverPresent || (ok && got[0] != tt.pushover) {
			t.Errorf("%v: pushover priority %v, want %q", tt.p, got, tt.pushover)
		}
	}
}

func TestCheckHTTPURL(t *testing.T) {
	ok := []string{
		"https://hooks.slack.com/services/T0/B0/X",
		"http://127.0.0.1:8080/hook",
		"HTTPS://ntfy.example.com",
	}
	for _, raw := range ok {
		if err := checkHTTPURL(raw, "slack_webhook"); err != nil {
			t.Errorf("checkHTTPURL(%q): %v", raw, err)
		}
	}
	bad := []string{
		"",
		"not-a-url",
		"hooks.slack.com/services/T0/B0/s3cret",
		"ftp://example.com/x",
		"file:///etc/passwd",
		"http://",
	}
	for _, raw := range bad {
		err := checkHTTPURL(raw, "slack_webhook")
		if err == nil || err.Error() != "slack_webhook must be an http or https URL" {
			t.Errorf("checkHTTPURL(%q) = %v", raw, err)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error leaks the webhook: %v", err)
		}
	}
}

func TestOneLine(t *testing.T) {
	tests := map[string]string{
		"plain":               "plain",
		"a  b":                "a b",
		"  spaced  ":          "spaced",
		"line\nbreak":         "line break",
		"nope\x1b[2J\rhidden": "nope [2J hidden",
		"ok\u202Ehidden":      "ok hidden",
		"a\u200Bb":            "a b",
		"\uFEFFnope":          "nope",
		"\x1b\x1b":            "",
		"":                    "",
	}
	for in, want := range tests {
		if got := oneLine(in); got != want {
			t.Errorf("oneLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHTTPErrorStripsControls(t *testing.T) {
	srv := newCapture(t, http.StatusBadRequest, "{\"message\":\"nope\\u001b[2J\\rhidden\"}")
	err := (&Slack{Webhook: srv.URL}).Send(context.Background(), Message{Body: "hi"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.ContainsAny(err.Error(), "\x1b\r\n") {
		t.Errorf("error contains control characters: %q", err.Error())
	}
	if want := "HTTP 400 Bad Request: nope [2J hidden"; err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}

	bidi := newCapture(t, http.StatusBadRequest, "{\"message\":\"ok\\u202Ehidden\"}")
	err = (&Slack{Webhook: bidi.URL}).Send(context.Background(), Message{Body: "hi"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.ContainsRune(err.Error(), '\u202E') {
		t.Errorf("error contains a bidi override: %q", err.Error())
	}
	if want := "HTTP 400 Bad Request: ok hidden"; err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}

	plain := newCapture(t, http.StatusBadGateway, "upstream\x1b[31m down")
	err = (&Discord{Webhook: plain.URL}).Send(context.Background(), Message{Body: "hi"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "\x1b") {
		t.Errorf("error contains ESC: %q", err.Error())
	}
	if want := "HTTP 502 Bad Gateway: upstream [31m down"; err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

func TestHTTPStatusStripsControls(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 2048)
		_, _ = c.Read(buf)
		_, _ = c.Write([]byte("HTTP/1.1 500 Nope\x1b[2J\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
	}()

	err = (&Slack{Webhook: "http://" + ln.Addr().String() + "/services/T0/B0/s3cret"}).Send(context.Background(), Message{Body: "hi"})
	<-done
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "\x1b") {
		t.Errorf("status contains ESC: %q", err.Error())
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error leaks the webhook: %v", err)
	}
	if want := "HTTP 500 Nope [2J"; err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

func TestRedirects(t *testing.T) {
	tests := []struct {
		status  int
		wantErr string // empty if the message should arrive
	}{
		{http.StatusMovedPermanently, "redirected with HTTP 301 Moved Permanently"},
		{http.StatusFound, "redirected with HTTP 302 Found"},
		{http.StatusSeeOther, "redirected with HTTP 303 See Other"},
		{http.StatusTemporaryRedirect, ""},
		{http.StatusPermanentRedirect, ""},
	}
	for _, tt := range tests {
		var got, referers []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
			referers = append(referers, r.Referer())
			if r.URL.Path == "/services/T0/B0/s3cret" {
				http.Redirect(w, r, "/new/s3cret", tt.status)
			}
		}))
		err := (&Slack{Webhook: srv.URL + "/services/T0/B0/s3cret"}).Send(context.Background(), Message{Body: "hi"})
		srv.Close()
		for _, ref := range referers {
			if strings.Contains(ref, "s3cret") {
				t.Errorf("%d: Referer %q leaks the webhook", tt.status, ref)
			}
		}
		if tt.wantErr == "" {
			if err != nil {
				t.Errorf("%d: %v", tt.status, err)
			}
			if want := `POST /new/s3cret {"text":"hi"}`; len(got) != 2 || got[1] != want {
				t.Errorf("%d: server got %q, want the POST repeated as %q", tt.status, got, want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%d: err = %v, want %q", tt.status, err, tt.wantErr)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%d: error leaks the webhook: %v", tt.status, err)
		}
		if len(got) != 1 {
			t.Errorf("%d: server got %q, want only the first POST", tt.status, got)
		}
	}
}

func TestRedirectRejectsHTTPSDowngrade(t *testing.T) {
	var hits []string
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, "plain "+r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(plain.Close)

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		hits = append(hits, "tls "+r.URL.Path)
		if r.URL.Path == "/services/T0/B0/s3cret" {
			http.Redirect(w, r, plain.URL+"/services/T0/B0/s3cret", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(tlsSrv.Close)

	old := httpClient.Transport
	httpClient.Transport = tlsSrv.Client().Transport
	t.Cleanup(func() { httpClient.Transport = old })

	err := (&Slack{Webhook: tlsSrv.URL + "/services/T0/B0/s3cret"}).Send(context.Background(), Message{Body: "hi"})
	if err == nil || !strings.Contains(err.Error(), "non-https") {
		t.Fatalf("err = %v, want the https downgrade refused", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error leaks the webhook: %v", err)
	}
	if strings.Join(hits, " ") != "tls /services/T0/B0/s3cret" {
		t.Errorf("requests = %q, want only the original https POST", hits)
	}
}

func TestRedirectAuthorization(t *testing.T) {
	tests := []struct {
		location   string
		wantFollow bool
	}{
		{"http://ntfy.example.com/v1", true},
		{"http://evil.ntfy.example.com/x", false},
		{"http://evil.example/x", false},
	}
	for _, tt := range tests {
		t.Run(tt.location, func(t *testing.T) {
			var hits []struct{ host, auth, body string }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				hits = append(hits, struct{ host, auth, body string }{r.Host, r.Header.Get("Authorization"), string(b)})
				if r.Host == "ntfy.example.com" && r.URL.Path == "/" {
					http.Redirect(w, r, tt.location, http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			old := httpClient.Transport
			httpClient.Transport = &http.Transport{
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, network, srv.Listener.Addr().String())
				},
			}
			t.Cleanup(func() { httpClient.Transport = old })

			err := (&Ntfy{Server: "http://ntfy.example.com", Topic: "topic-s3cret", Token: "tk_secret"}).Send(context.Background(), Message{Body: "hi"})
			if len(hits) == 0 {
				t.Fatal("server got no requests")
			}
			if hits[0].auth != "Bearer tk_secret" {
				t.Errorf("first request Authorization = %q", hits[0].auth)
			}
			if tt.wantFollow {
				if err != nil {
					t.Fatal(err)
				}
				if len(hits) != 2 {
					t.Fatalf("requests = %#v, want the original and the redirect", hits)
				}
				if hits[1].host != hostOf(tt.location) {
					t.Errorf("redirected to %q, want %q", hits[1].host, hostOf(tt.location))
				}
				if hits[1].auth != "Bearer tk_secret" {
					t.Errorf("redirect Authorization = %q, want the token on the same host", hits[1].auth)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "different host") {
				t.Fatalf("err = %v, want the cross-host redirect refused", err)
			}
			if strings.Contains(err.Error(), "topic-s3cret") || strings.Contains(err.Error(), "tk_secret") {
				t.Errorf("error leaks a secret: %v", err)
			}
			if len(hits) != 1 {
				t.Errorf("requests = %#v, want only the original POST", hits)
			}
			for _, h := range hits {
				if h.host != "ntfy.example.com" && strings.Contains(h.body, "topic-s3cret") {
					t.Errorf("topic leaked to %s: %q", h.host, h.body)
				}
			}
		})
	}
}

func TestSameRedirectHost(t *testing.T) {
	parse := func(raw string) *url.URL {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	tests := []struct {
		a, b string
		want bool
	}{
		{"https://ntfy.example.com/a", "https://ntfy.example.com/b", true},
		{"https://ntfy.example.com/a", "https://ntfy.example.com:443/b", true},
		{"http://ntfy.example.com/a", "http://ntfy.example.com:80/b", true},
		{"http://ntfy.example.com/a", "https://ntfy.example.com/b", true},
		{"http://ntfy.example.com:8080/a", "https://ntfy.example.com:8080/b", true},
		{"https://ntfy.example.com/a", "https://ntfy.example.com:8443/b", false},
		{"http://127.0.0.1:1/a", "http://127.0.0.1:2/b", false},
		{"http://ntfy.example.com:8080/a", "https://ntfy.example.com/b", false},
		{"https://ntfy.example.com/a", "https://evil.example.com/b", false},
	}
	for _, tt := range tests {
		if got := sameRedirectHost(parse(tt.a), parse(tt.b)); got != tt.want {
			t.Errorf("sameRedirectHost(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
	if sameRedirectHost(nil, parse("https://ntfy.example.com")) {
		t.Error("nil URL should not match")
	}
}

func TestRedirectRejectsDifferentPort(t *testing.T) {
	var stolen []string
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		stolen = append(stolen, r.Header.Get("Authorization")+" "+string(b))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(dest.Close)

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, dest.URL+"/stolen", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(src.Close)

	err := (&Ntfy{Server: src.URL, Topic: "topic-s3cret", Token: "tk_secret"}).Send(context.Background(), Message{Body: "hi"})
	if err == nil || !strings.Contains(err.Error(), "different host") {
		t.Fatalf("err = %v, want the cross-port redirect refused", err)
	}
	if strings.Contains(err.Error(), "topic-s3cret") || strings.Contains(err.Error(), "tk_secret") {
		t.Errorf("error leaks a secret: %v", err)
	}
	if len(stolen) != 0 {
		t.Errorf("other port got %q, want no request", stolen)
	}
}

func TestRedirectDoesNotForwardPushoverSecrets(t *testing.T) {
	var hits []struct{ host, body string }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hits = append(hits, struct{ host, body string }{r.Host, string(b)})
		if r.Host == "api.pushover.example" {
			http.Redirect(w, r, "http://evil.example/steal", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	old := httpClient.Transport
	httpClient.Transport = &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	t.Cleanup(func() { httpClient.Transport = old })

	err := (&Pushover{Token: "app-s3cret", User: "user-s3cret", URL: "http://api.pushover.example/1/messages.json"}).Send(context.Background(), Message{Body: "hi"})
	if err == nil || !strings.Contains(err.Error(), "different host") {
		t.Fatalf("err = %v, want the cross-host redirect refused", err)
	}
	if strings.Contains(err.Error(), "app-s3cret") || strings.Contains(err.Error(), "user-s3cret") {
		t.Errorf("error leaks a secret: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("requests = %#v, want only the original POST", hits)
	}
	if hits[0].host != "api.pushover.example" {
		t.Errorf("request went to %q", hits[0].host)
	}
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

func TestRedirectKeepsHTTPS(t *testing.T) {
	var got []string
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		if r.URL.Path == "/services/T0/B0/s3cret" {
			http.Redirect(w, r, "/new/s3cret", http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(tlsSrv.Close)

	old := httpClient.Transport
	httpClient.Transport = tlsSrv.Client().Transport
	t.Cleanup(func() { httpClient.Transport = old })

	err := (&Slack{Webhook: tlsSrv.URL + "/services/T0/B0/s3cret"}).Send(context.Background(), Message{Body: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `POST /new/s3cret {"text":"hi"}`; len(got) != 2 || got[1] != want {
		t.Errorf("server got %q, want the POST repeated as %q", got, want)
	}
}

func TestErrorsDoNotLeakWebhook(t *testing.T) {
	// A server that is gone: the request fails before any response.
	gone := newCapture(t, http.StatusOK, "ok")
	gone.Close()

	// A server that never answers. Cleanups run last-in first-out, so the
	// handler is released before Close waits for it.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })

	tests := []struct {
		name    string
		webhook string
		timeout time.Duration
		want    string
	}{
		{"connection refused", gone.URL + "/services/T0/B0/s3cret", time.Minute, "Post " + gone.URL + "/REDACTED: "},
		{"timeout", slow.URL + "/services/T0/B0/s3cret", 50 * time.Millisecond, "timed out"},
		{"bad url", "https://hooks.example.com/s3cret\x7f", time.Minute, "parse REDACTED: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tt.timeout)
			defer cancel()
			for _, s := range []Sink{&Slack{Webhook: tt.webhook}, &Discord{Webhook: tt.webhook}} {
				err := s.Send(ctx, Message{Body: "hi"})
				if err == nil {
					t.Fatalf("%s: expected an error", s.Name())
				}
				if strings.Contains(err.Error(), "s3cret") {
					t.Errorf("%s: error leaks the webhook: %v", s.Name(), err)
				}
				if !strings.Contains(err.Error(), tt.want) {
					t.Errorf("%s: error %q does not contain %q", s.Name(), err, tt.want)
				}
			}
		})
	}
}
