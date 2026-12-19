package dsm

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func testClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(server.URL, "fixture-user", "fixture-password", "", ca)
	if err != nil {
		t.Fatal(err)
	}
	return c, server
}

func TestVerifiedHTTPS(t *testing.T) {
	for _, endpoint := range []string{"http://nas.test", "https://user:password@nas.test", "https://nas.test/path", "https://nas.test?password=secret"} {
		if _, err := New(endpoint, "u", "p", "", ""); err == nil {
			t.Fatalf("accepted invalid endpoint %q", endpoint)
		}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"success":true,"data":{}}`) }))
	defer server.Close()
	c, err := New(server.URL, "u", "p", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err == nil {
		t.Fatal("accepted an untrusted TLS certificate")
	}
}

func TestRequestRedactionAndNoRetries(t *testing.T) {
	var requests atomic.Int64
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "POST" || r.URL.RawQuery != "" {
			t.Error("credentials must only be sent in a POST body")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		switch r.Form.Get("api") {
		case "SYNO.API.Info":
			fmt.Fprint(w, `{"success":true,"data":{"SYNO.API.Auth":{"path":"entry.cgi","minVersion":1,"maxVersion":7},"SYNO.Core.Share":{"path":"entry.cgi","minVersion":1,"maxVersion":1}}}`)
		case "SYNO.API.Auth":
			if r.Form.Get("passwd") != "fixture-password" {
				t.Error("password was not passed correctly")
			}
			fmt.Fprint(w, `{"success":true,"data":{"sid":"fixture-session","synotoken":"fixture-token"}}`)
		default:
			if r.Form.Get("_sid") != "fixture-session" || r.Header.Get("X-SYNO-TOKEN") != "fixture-token" {
				t.Error("session authentication missing")
			}
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "fixture-password fixture-session fixture-token")
		}
	})
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := c.WriteShare(context.Background(), "create", Share{Name: "fixture", Volume: "/volume1"})
	if err == nil {
		t.Fatal("expected failure")
	}
	for _, secret := range []string{"fixture-password", "fixture-session", "fixture-token"} {
		if strings.Contains(err.Error(), secret) || strings.Contains(fmt.Sprintf("%+v %#v", c, c), secret) {
			t.Fatal("secret leaked")
		}
	}
	if requests.Load() != 3 {
		t.Fatalf("unexpected automatic mutation retry: %d requests", requests.Load())
	}
}

func TestRedirectNeverForwardsCredentials(t *testing.T) {
	var hits atomic.Int64
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer destination.Close()
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	})
	if err := c.Connect(context.Background()); err == nil {
		t.Fatal("accepted redirect")
	}
	if hits.Load() != 0 {
		t.Fatal("forwarded credentials to redirect target")
	}
}

func TestMalformedListingDoesNotEstablishAbsence(t *testing.T) {
	for _, body := range []string{`{"success":true,"data":{}}`, `{"success":true,"data":{"shares":[],"total":1}}`, `{"success":false,"error":{"code":105}}`, `<html>fixture-secret</html>`} {
		t.Run(body, func(t *testing.T) {
			c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) })
			c.apis = map[string]Capability{"SYNO.Core.Share": {Path: "entry.cgi", Min: 1, Max: 1}}
			_, err := c.Share(context.Background(), "missing")
			if err == nil || errors.Is(err, ErrNotFound) {
				t.Fatalf("failure was treated as absence: %v", err)
			}
			if strings.Contains(err.Error(), "fixture-secret") {
				t.Fatal("response leaked")
			}
		})
	}
}

func TestPermissionSemantics(t *testing.T) {
	for _, tc := range []struct {
		p    Permission
		want string
	}{{Permission{}, "inherit"}, {Permission{Deny: true}, "deny"}, {Permission{Writable: true}, "read_write"}, {Permission{ReadOnly: true}, "read_only"}} {
		got, err := tc.p.Access()
		if err != nil || got != tc.want {
			t.Fatalf("got %q, %v; want %q", got, err, tc.want)
		}
	}
	if _, err := (Permission{Deny: true, Writable: true}).Access(); err == nil {
		t.Fatal("accepted conflicting permission flags")
	}
}

func TestNullPermissionFlagsAreRejected(t *testing.T) {
	for _, field := range []string{"is_readonly", "is_writable", "is_deny"} {
		row := map[string]json.RawMessage{"name": json.RawMessage(`"fixture"`), "is_readonly": json.RawMessage("false"), "is_writable": json.RawMessage("false"), "is_deny": json.RawMessage("false")}
		row[field] = json.RawMessage("null")
		if _, err := decodePermission(row); err == nil {
			t.Fatalf("accepted null %s", field)
		}
	}
}

func TestReadReauthenticatesExpiredSession(t *testing.T) {
	var logins, reads atomic.Int32
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Form.Get("api") + "." + r.Form.Get("method") {
		case "SYNO.API.Auth.login":
			logins.Add(1)
			fmt.Fprint(w, `{"success":true,"data":{"sid":"fresh-session","synotoken":"fresh-token"}}`)
		case "SYNO.Core.Share.list":
			if reads.Add(1) == 1 {
				fmt.Fprint(w, `{"success":false,"error":{"code":119}}`)
				return
			}
			if r.Form.Get("_sid") != "fresh-session" || r.Header.Get("X-SYNO-TOKEN") != "fresh-token" {
				t.Error("the retried read did not use the refreshed session")
			}
			fmt.Fprint(w, `{"success":true,"data":{"shares":[],"total":0}}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	client.apis = map[string]Capability{
		"SYNO.API.Auth":   {Path: "entry.cgi", Min: 1, Max: 6},
		"SYNO.Core.Share": {Path: "entry.cgi", Min: 1, Max: 1},
	}
	client.sid, client.token = "expired-session", "expired-token"
	var out struct {
		Shares []json.RawMessage `json:"shares"`
		Total  *int              `json:"total"`
	}
	if err := client.Call(t.Context(), "SYNO.Core.Share", 1, "list", nil, &out); err != nil {
		t.Fatal(err)
	}
	if logins.Load() != 1 || reads.Load() != 2 {
		t.Fatalf("logins=%d reads=%d, want 1 and 2", logins.Load(), reads.Load())
	}
}

func TestWriteDoesNotRetryExpiredSession(t *testing.T) {
	var logins, writes atomic.Int32
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Form.Get("api") + "." + r.Form.Get("method") {
		case "SYNO.API.Auth.login":
			logins.Add(1)
			fmt.Fprint(w, `{"success":true,"data":{"sid":"fresh-session"}}`)
		case "SYNO.Core.Share.set":
			writes.Add(1)
			fmt.Fprint(w, `{"success":false,"error":{"code":119}}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	client.apis = map[string]Capability{
		"SYNO.API.Auth":   {Path: "entry.cgi", Min: 1, Max: 6},
		"SYNO.Core.Share": {Path: "entry.cgi", Min: 1, Max: 1},
	}
	client.sid = "expired-session"
	err := client.Call(t.Context(), "SYNO.Core.Share", 1, "set", nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != 119 {
		t.Fatalf("error = %v, want APIError 119", err)
	}
	if logins.Load() != 0 || writes.Load() != 1 {
		t.Fatalf("logins=%d writes=%d, want 0 and 1", logins.Load(), writes.Load())
	}
}

func TestLoginReportsBlockedSource(t *testing.T) {
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Form.Get("api") == "SYNO.API.Auth" && r.Form.Get("method") == "login" {
			fmt.Fprint(w, `{"success":false,"error":{"code":499}}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	})
	client.apis = map[string]Capability{"SYNO.API.Auth": {Path: "entry.cgi", Min: 1, Max: 6}}
	err := client.login(t.Context())
	if err == nil || !strings.Contains(err.Error(), "499") || !strings.Contains(err.Error(), "session limit") {
		t.Fatalf("error = %v, want a blocked-source diagnostic", err)
	}
}

func TestAuthVersionNegotiation(t *testing.T) {
	for _, tc := range []struct{ low, high, want int }{
		{1, 6, 6}, {1, 7, 7}, {7, 8, 7}, {1, 5, 0}, {8, 9, 0},
	} {
		t.Run(fmt.Sprintf("%d-%d", tc.low, tc.high), func(t *testing.T) {
			var calls atomic.Int32
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.want == 0 || r.FormValue("version") != fmt.Sprint(tc.want) {
					t.Errorf("unexpected %s version %q", r.FormValue("method"), r.FormValue("version"))
				}
				fmt.Fprint(w, `{"success":true,"data":{"sid":"fixture"}}`)
			})
			client.apis = map[string]Capability{"SYNO.API.Auth": {Path: "entry.cgi", Min: tc.low, Max: tc.high}}
			err := client.login(t.Context())
			if tc.want == 0 {
				if err == nil || calls.Load() != 0 {
					t.Fatal("unsupported version range must fail before login")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := client.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 2 {
				t.Fatal("expected login and logout")
			}
		})
	}
}
