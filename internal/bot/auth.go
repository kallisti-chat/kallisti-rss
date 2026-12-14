package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Dialer retains a password-login session only in memory across reconnects.
// Local credentials are reread on a new login; no credential files are written.
type Dialer struct {
	cfg       Config
	client    *http.Client
	mu        sync.Mutex
	token     string
	expires   time.Time
	rejected  *atomic.Bool
	nextLogin time.Time
}

func NewDialer(c Config) *Dialer { return &Dialer{cfg: c, client: serverClient()} }
func serverClient() *http.Client {
	return &http.Client{Timeout: 25 * time.Second, Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: 10 * time.Second, TLSHandshakeTimeout: 10 * time.Second, MaxResponseHeaderBytes: 32768}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("server redirects refused") }}
}

// secretPath names a configured secret file for errors: the operator path and,
// when relative, where it resolved (container working directories differ from
// the host). It never includes file contents.
func secretPath(path string) string {
	if abs, e := filepath.Abs(path); e == nil && abs != path {
		return fmt.Sprintf("%q (resolved to %q)", path, abs)
	}
	return fmt.Sprintf("%q", path)
}
func readSecret(path string) (string, error) {
	// #nosec G304 -- secret path comes only from explicit local operator configuration.
	f, e := os.Open(path)
	if e != nil {
		return "", fmt.Errorf("cannot read configured secret file %s", secretPath(path))
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 4097))
	if e != nil || len(b) > 4096 {
		return "", fmt.Errorf("invalid secret file size in %s", secretPath(path))
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if s == "" || strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("secret file %s must contain one nonempty line", secretPath(path))
	}
	return s, nil
}
func login(ctx context.Context, c Config, client *http.Client) (string, error) {
	password, e := readSecret(c.PasswordFile)
	if e != nil {
		return "", e
	}
	b, e := json.Marshal(map[string]string{"name": c.Username, "password": password})
	if e != nil || len(b) > 4096 {
		return "", errors.New("login credentials exceed server bounds")
	}
	r, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.Server, "/")+"/api/login", bytes.NewReader(b))
	if e != nil {
		return "", errors.New("invalid login endpoint")
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Kallisti-Session", "token")
	r.Header.Set("Origin", c.Origin)
	res, e := client.Do(r)
	if e != nil {
		return "", errors.New("login request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", errors.New("login refused; check account credentials and server policy")
	}
	data, e := io.ReadAll(io.LimitReader(res.Body, 32769))
	if e != nil || len(data) > 32768 {
		return "", errors.New("invalid login response")
	}
	var v struct {
		Token  string `json:"token"`
		Mumble bool   `json:"mumble"`
	}
	if json.Unmarshal(data, &v) != nil || v.Mumble || !validToken(v.Token) {
		return "", errors.New("login did not return a supported web-account session token")
	}
	return v.Token, nil
}
func validToken(s string) bool {
	return len(s) >= 16 && len(s) <= 4096 && !strings.ContainsAny(s, " \t\r\n")
}
func (d *Dialer) Connect(ctx context.Context) (*Connection, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cfg.TokenFile != "" {
		token, err := readSecret(d.cfg.TokenFile)
		if err != nil {
			return nil, err
		}
		if !validToken(token) {
			return nil, errors.New("invalid session token file")
		}
		return dialConnection(ctx, d.cfg, token, d.client)
	}
	refresh := d.rejected != nil && d.rejected.Load()
	if refresh {
		d.token = ""
	}
	now := time.Now()
	if d.token == "" || now.After(d.expires) {
		if now.Before(d.nextLogin) {
			return nil, errors.New("password login retry deferred")
		}
		token, err := login(ctx, d.cfg, d.client)
		// allow one prompt refresh, then limit further recovery attempts even if login fails.
		if refresh {
			d.nextLogin = now.Add(5 * time.Minute)
		}
		if err != nil {
			return nil, err
		}
		d.token = token
		d.expires = now.Add(29 * 24 * time.Hour)
		d.rejected = new(atomic.Bool)
	}
	conn, err := dialConnection(ctx, d.cfg, d.token, d.client)
	if errors.Is(err, errSessionRejected) {
		d.token = ""
		d.rejected.Store(true)
	} else if err == nil {
		d.rejected = conn.rejected
	}
	return conn, err
}
