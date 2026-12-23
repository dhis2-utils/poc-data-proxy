package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/upgrade"
)

// hubYAML writes the settings of a hub on addr, with its data next to them.
func hubYAML(t *testing.T, addr string, more ...string) (path, dir string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "hub.yaml")
	lines := append([]string{"listen: \"" + addr + "\"", "tls: false", "data_dir: " + dir}, more...)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, dir
}

// portOn is a free port on ip.
func portOn(t *testing.T, ip string) string {
	t.Helper()
	l, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Skipf("no address %s here: %v", ip, err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

// swapped leaves the marker and the files of an upgrade that has just swapped in this
// version and not checked it yet.
func swapped(t *testing.T, dir string) {
	t.Helper()
	os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	for f, s := range map[string]string{"hub": "new", "bin/hub.prev": "old", "hub.db.prev": "old store"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal(upgrade.Marker{State: "swapped", From: "0.0.0-a", To: version, ExePath: filepath.Join(dir, "hub"),
		PrevBinary: filepath.Join(dir, "bin", "hub.prev"), PrevStore: filepath.Join(dir, "hub.db.prev")})
	if err := os.WriteFile(filepath.Join(dir, "upgrade.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// O-25 (the other half of R-13): a value in hub.yaml that the swapped-in release refuses
// stops it at every start. Those starts count, so the old release comes back.
func TestBadSettingRollsUpgradeBack(t *testing.T) {
	// The bad line first: data_dir comes after it.
	cfg, dir := hubYAML(t, "127.0.0.1:0")
	b, _ := os.ReadFile(cfg)
	os.WriteFile(cfg, append([]byte("network: ifupdown\n"), b...), 0o600)
	swapped(t, dir)
	for range 5 {
		if err := serveCtx(context.Background(), cfg); err == nil {
			t.Fatal("started with a bad setting")
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hub")); string(b) != "old" {
		m, _ := os.ReadFile(filepath.Join(dir, "upgrade.json"))
		t.Errorf("not rolled back after five failed starts: %s", m)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hub.db")); string(b) != "old store" {
		t.Errorf("the store is %q", b)
	}

	// The rollback itself cut short (a power cut, a held file) once its marker was
	// written: the next start finishes it, whatever hub.yaml says.
	swapped(t, dir)
	os.Remove(filepath.Join(dir, "hub.db"))
	marker := filepath.Join(dir, "upgrade.json")
	b, _ = os.ReadFile(marker)
	os.WriteFile(marker, []byte(strings.Replace(string(b), `"swapped"`, `"rolledback"`, 1)), 0o600)
	if err := serveCtx(context.Background(), cfg); err == nil {
		t.Fatal("started with a bad setting")
	}
	for f, want := range map[string]string{"hub": "old", "hub.db": "old store"} {
		if b, _ := os.ReadFile(filepath.Join(dir, f)); string(b) != want {
			t.Errorf("a rollback cut short is not finished: %s is %q", f, b)
		}
	}
}

// O-27: a hub that listens on one address checks a new release there. It asked 127.0.0.1,
// got no answer, and rolled every upgrade back.
func TestUpgradeCheckedAtTheListenAddress(t *testing.T) {
	for _, ip := range []string{"127.0.0.2", "::1", "0.0.0.0", ""} {
		cfg, dir := hubYAML(t, net.JoinHostPort(ip, portOn(t, ip)), `hub_hosts: "127.0.0.2"`)
		swapped(t, dir)
		// The data key as the old release hands it over: the check then runs at once.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(w, strings.Repeat("07", 32))
		w.Close()
		old := os.Stdin
		os.Stdin = r
		t.Setenv(upgrade.DKEnv, "stdin")
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- serveCtx(ctx, cfg) }()
		marker := filepath.Join(dir, "upgrade.json")
		for range 100 {
			if _, err = os.Stat(marker); err != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err == nil {
			t.Errorf("listening on %q: the upgrade is not confirmed", ip)
		}
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
		os.Stdin = old
		r.Close()
	}
}

// O-38: a stopped hub finishes the requests it is answering before it closes the store.
func TestStopFinishesRequests(t *testing.T) {
	addr := net.JoinHostPort("127.0.0.1", portOn(t, "127.0.0.1"))
	cfg, _ := hubYAML(t, addr)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- serveCtx(ctx, cfg) }()
	var c net.Conn
	var err error
	for range 100 {
		if c, err = net.Dial("tcp", addr); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	body := `{"username":"nurse_a","password":"x"}`
	fmt.Fprintf(c, "POST /api/auth/login HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", addr, len(body), body[:10])
	time.Sleep(300 * time.Millisecond) // the hub waits for the rest
	stop()
	select {
	case err := <-done:
		t.Fatalf("the hub ended with a request in progress (%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	io.WriteString(c, body[10:])
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("the request got no answer: %v", err)
	}
	resp.Body.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the hub does not end once its requests are answered")
	}
}
