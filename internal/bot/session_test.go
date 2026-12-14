package bot

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestSessionRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		refresh bool
	}{
		{"unauthorized", 401, true}, {"forbidden", 403, true}, {"unavailable", 503, false},
		{"reject", 0, true}, {"expired", 0, true}, {"other policy", 0, false}, {"after ready", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logins, connections atomic.Int32
			f := &Fixture{}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/login" {
					_, _ = fmt.Fprintf(w, `{"token":"fixture-session-%d"}`, logins.Add(1))
					return
				}
				attempt := connections.Add(1)
				want := 1
				if attempt >= 3 && tc.refresh {
					want = 2
				}
				if r.Header.Get("Authorization") != fmt.Sprintf("Bearer fixture-session-%d", want) {
					t.Error("unexpected session")
				}
				if attempt != 2 {
					r.Header.Set("Authorization", "Bearer fixture-only-token")
					f.Handler(w, r)
					return
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"kallisti"}})
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = ws.CloseNow() }()
				ctx := r.Context()
				if _, _, err := ws.Read(ctx); err != nil {
					t.Error(err)
					return
				}
				switch tc.name {
				case "reject":
					err = ws.Write(ctx, websocket.MessageBinary, frame(4, nil))
				case "other policy":
					err = ws.Close(websocket.StatusPolicyViolation, "other")
				default:
					if tc.name == "after ready" {
						user := intfield(intfield(nil, 1, 11), 4, 42)
						if err := ws.Write(ctx, websocket.MessageBinary, append(frame(9, user), frame(5, intfield(nil, 1, 11))...)); err != nil {
							t.Error(err)
							return
						}
						if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"ready"}`)); err != nil {
							t.Error(err)
							return
						}
					}
					err = ws.Close(websocket.StatusPolicyViolation, "session expired")
				}
				if err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			d := sessionDialer(t, srv)
			for i := 1; i <= 4; i++ {
				c, err := d.Connect(t.Context())
				if i == 2 && tc.name != "after ready" {
					if err == nil {
						c.Close()
						t.Fatal("expected failed handshake")
					}
					continue
				}
				must(t, err)
				if i == 2 {
					select {
					case <-c.Done():
					case <-time.After(3 * time.Second):
						t.Fatal("connection still open")
					}
				}
				c.Close()
			}
			if connections.Load() != 4 || logins.Load() > 2 {
				t.Fatal("unexpected retry count")
			}
		})
	}
}

func sessionDialer(t *testing.T, srv *httptest.Server) *Dialer {
	t.Helper()
	p := filepath.Join(t.TempDir(), "password")
	must(t, os.WriteFile(p, []byte("fixture-password"), 0600))
	d := NewDialer(Config{Server: srv.URL, Origin: srv.URL, Username: "fixture-bot", PasswordFile: p})
	d.client = srv.Client()
	return d
}

func TestSessionRecoveryLimit(t *testing.T) {
	for _, badPassword := range []bool{false, true} {
		var logins, upgrades atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/login" {
				if logins.Add(1) > 1 && badPassword {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = fmt.Fprint(w, `{"token":"fixture-only-token"}`)
				return
			}
			upgrades.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		d := sessionDialer(t, srv)
		for range 6 {
			if c, err := d.Connect(t.Context()); err == nil {
				c.Close()
				t.Fatal("unexpected connection")
			}
		}
		want := int32(2)
		if badPassword {
			want = 1
		}
		if logins.Load() != 2 || upgrades.Load() != want {
			t.Fatalf("bad password %v: %d logins, %d upgrades", badPassword, logins.Load(), upgrades.Load())
		}
		if time.Until(d.nextLogin) < 4*time.Minute {
			t.Fatal("missing cooldown")
		}
		d.nextLogin = time.Now().Add(-time.Second)
		if _, err := d.Connect(t.Context()); err == nil || logins.Load() != 3 {
			t.Fatal("login did not resume")
		}
		srv.Close()
	}
}

func TestRejectedTokenFileReread(t *testing.T) {
	f := &Fixture{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" {
			t.Error("unexpected password login")
		}
		f.Handler(w, r)
	}))
	defer srv.Close()
	p := filepath.Join(t.TempDir(), "token")
	must(t, os.WriteFile(p, []byte("fixture-revoked-token"), 0600))
	d := NewDialer(Config{Server: srv.URL, Origin: srv.URL, Username: "fixture-bot", TokenFile: p})
	d.client = srv.Client()
	if _, err := d.Connect(t.Context()); err == nil {
		t.Fatal("accepted revoked token")
	}
	must(t, os.WriteFile(p, []byte("fixture-only-token"), 0600))
	c, err := d.Connect(t.Context())
	must(t, err)
	c.Close()
}
