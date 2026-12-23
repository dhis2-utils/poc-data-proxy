package upgrade

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/config"
	"github.com/dhis2/facility-hub/internal/core"
	"github.com/dhis2/facility-hub/internal/store"
)

func testStore(t *testing.T) *store.Store {
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// Review R-12: a signature file that could not be fetched (a timeout, a 404 while the
// release is uploaded) is tried again at the next check. Only a fetched signature that
// does not verify refuses the release.
func TestSignatureNotFetchedIsNotRefused(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	manifest := []byte(`{"version":"0.2.0"}`)
	sig := "" // "" answers 404
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0.2.0/release.json":
			w.Write(manifest)
		case "/v0.2.0/release.json.sig":
			if sig == "" {
				http.NotFound(w, r)
				return
			}
			w.Write([]byte(sig))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	st := testStore(t)
	u := &Upgrader{H: &core.Hub{Store: st, Version: "0.1.0"}, Base: srv.URL, Key: base64.StdEncoding.EncodeToString(pub)}
	ctx := context.Background()

	if m, err := u.fetchManifest(ctx, "0.2.0"); err == nil || m != nil {
		t.Fatalf("signature missing: manifest %v, err %v; want an error", m, err)
	}
	if got := st.Meta("upgrade_refused"); got != "" {
		t.Fatalf("signature missing: refused %q", got)
	}

	sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(`{"version":"9.9.9"}`)))
	if m, err := u.fetchManifest(ctx, "0.2.0"); err != nil || m != nil {
		t.Fatalf("bad signature: manifest %v, err %v; want neither", m, err)
	}
	if got := st.Meta("upgrade_refused"); got != "0.2.0" {
		t.Fatalf("bad signature: refused %q, want 0.2.0", got)
	}

	sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, manifest))
	if m, err := u.fetchManifest(ctx, "0.2.0"); err != nil || m == nil || m.Version != "0.2.0" {
		t.Fatalf("good signature: manifest %v, err %v", m, err)
	}
}

// Review R-13: a migration that runs out of time is tried once more, and skipped after
// a second time; one that fails is skipped at once.
func TestMigrationTimeoutIsTriedOnceMore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts as the new binary")
	}
	defer func(d time.Duration) { migrateTimeout = d }(migrateTimeout)
	migrateTimeout = 200 * time.Millisecond
	dir := t.TempDir()
	slow, bad := filepath.Join(dir, "slow"), filepath.Join(dir, "bad")
	os.WriteFile(slow, []byte("#!/bin/sh\nexec sleep 10\n"), 0o755)
	os.WriteFile(bad, []byte("#!/bin/sh\necho no such table\nexit 1\n"), 0o755)
	st := testStore(t)
	u := &Upgrader{H: &core.Hub{Store: st, Version: "0.1.0"}}
	ctx, next := context.Background(), filepath.Join(dir, "hub.db.next")

	if err := u.migrate(ctx, slow, next, "0.2.0", nil); err == nil {
		t.Fatal("a migration that ran out of time passed")
	}
	if skip := st.Meta("upgrade_skip"); skip != "" {
		t.Fatalf("skipped after one time-out: %q", skip)
	}
	if err := u.migrate(ctx, slow, next, "0.2.0", nil); err == nil || st.Meta("upgrade_skip") != "0.2.0" {
		t.Fatalf("not skipped after a second time-out: %v, skip %q", err, st.Meta("upgrade_skip"))
	}

	if err := u.migrate(ctx, bad, next, "0.3.0", nil); err == nil || st.Meta("upgrade_skip") != "0.3.0" {
		t.Fatalf("a failed migration is not skipped: %v, skip %q", err, st.Meta("upgrade_skip"))
	}
}

// upgradeReady is an upgrader on a hub that has downloaded the release central chose:
// its next check copies the store. The release's program runs no migrations.
func upgradeReady(t *testing.T) *Upgrader {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	program := []byte("#!/bin/sh\nexit 1\n")
	sum := sha256.Sum256(program)
	plat := runtime.GOOS + "/" + runtime.GOARCH
	manifest, _ := json.Marshal(Manifest{Version: "0.2.0", Files: map[string]string{plat: "hub"},
		SHA256: map[string]string{plat: hex.EncodeToString(sum[:])}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/dataStore/facility-hub-admin/release":
			w.Write([]byte(`{"version":"0.2.0","percent":100}`))
		case "/v0.2.0/release.json":
			w.Write(manifest)
		case "/v0.2.0/release.json.sig":
			w.Write([]byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, manifest))))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SetDK(bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.DataDir, cfg.CentralURL = dir, srv.URL
	h := core.New(cfg, "0.1.0", st)
	os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
	os.WriteFile(filepath.Join(dir, "bin", binaryName("0.2.0", runtime.GOOS)), program, 0o755)
	return &Upgrader{H: h, Base: srv.URL, Key: base64.StdEncoding.EncodeToString(pub), StorePath: filepath.Join(dir, "hub.db"),
		Drain:    func(context.Context) (int, error) { return 0, nil },
		Shutdown: func() { t.Fatal("swapped") }}
}

// O-24: a copy of the store that does not fit is not begun. It filled the disk, stayed
// there, and offline saves then failed, again at every cycle. The heartbeat says why,
// once, and the release is taken when there is room.
func TestUpgradeNeedsDiskSpace(t *testing.T) {
	defer func(f func(string) (uint64, bool)) { diskSpace = f }(diskSpace)
	u := upgradeReady(t)
	next := u.StorePath + ".next"
	diskSpace = func(string) (uint64, bool) { return 100 << 20, true }
	for range 2 {
		if err := u.check(context.Background()); err == nil || !strings.Contains(err.Error(), "free") {
			t.Fatalf("with 100 MB free: %v", err)
		}
		if exists(next) || exists(store.DataPath(next)) {
			t.Fatal("the store was copied")
		}
		if u.H.Upgrading.Load() {
			t.Fatal("saves are refused")
		}
		var r Result
		if json.Unmarshal([]byte(u.H.Store.Meta(core.MetaUpgrade)), &r); r.Result != "failed" || r.To != "0.2.0" || !strings.Contains(r.Reason, "free") {
			t.Fatalf("recorded %+v", r)
		}
		u.H.Store.SetMeta(core.MetaUpgrade, strings.Replace(u.H.Store.Meta(core.MetaUpgrade), r.At, "first", 1))
	}
	if !strings.Contains(u.H.Store.Meta(core.MetaUpgrade), "first") {
		t.Error("recorded again at the second cycle")
	}
	diskSpace = func(string) (uint64, bool) { return 1 << 40, true }
	if err := u.check(context.Background()); err == nil || !strings.Contains(err.Error(), "migration") {
		t.Fatalf("with room: %v, want the attempt to reach the migration", err)
	}
}

// A store copy that fails part way (a disk that fills all the same) is removed (O-24).
func TestFailedStoreCopyRemoved(t *testing.T) {
	u := upgradeReady(t)
	next := u.StorePath + ".next"
	os.MkdirAll(filepath.Join(next, "in the way"), 0o755) // the data file is copied, then the key file fails
	if err := u.check(context.Background()); err == nil || !strings.Contains(err.Error(), "store copy") {
		t.Fatalf("%v, want a failed copy", err)
	}
	if exists(store.DataPath(next)) {
		t.Error("the half-made copy stays")
	}
	if u.H.Upgrading.Load() {
		t.Error("saves are refused after the failure")
	}
}

// Until an upgrade is confirmed, a sync cycle that finds the next release leaves the
// previous store alone: a rollback needs it.
func TestCheckKeepsStoreOfUnconfirmedUpgrade(t *testing.T) {
	u := upgradeReady(t)
	prev := u.StorePath + ".prev"
	writeStore(t, prev, "old")
	u.H.FreezeLocalWrites() // as app.New does (Unconfirmed)
	if err := u.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	storeIs(t, prev, "old", "after a check")
	if !u.H.Upgrading.Load() {
		t.Error("saves are accepted before the upgrade is confirmed")
	}
}
