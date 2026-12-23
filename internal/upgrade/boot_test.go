package upgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/dhis2/facility-hub/internal/core"
	"github.com/dhis2/facility-hub/internal/store"
)

func markerIn(t *testing.T, dir string) (mk Marker) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "upgrade.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &mk); err != nil {
		t.Fatal(err)
	}
	return mk
}

// O-26, over the real starts: a rolled-back upgrade whose marker could not be deleted.
// The next start moved the hub's only store aside, AfterBoot deleted it, and a new,
// empty hub started in its place.
func TestHeldMarkerKeepsTheOnlyStore(t *testing.T) {
	dir := t.TempDir()
	live, marker := filepath.Join(dir, "hub.db"), filepath.Join(dir, "upgrade.json")
	mk, _ := json.Marshal(Marker{State: "rolledback", From: "0.1.0", To: "0.2.0", PrevStore: live + ".prev", Reason: "health check failed"})
	boot := func(first bool) string { // one start of the old release, as serveCtx and app.New do it
		if err := CountStart(dir, live, "0.1.0"); err != nil {
			t.Fatal(err)
		}
		if err := Recover(dir, live, "0.1.0"); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(live)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if first {
			st.SetMeta("which", "with unsent saves")
		}
		h := &core.Hub{Store: st, Version: "0.1.0"}
		h.Cfg.DataDir = dir
		(&Upgrader{H: h, StorePath: live}).AfterBoot(context.Background(), "")
		return st.Meta("which")
	}
	boot(true)
	os.WriteFile(marker, mk, 0o600) // the rollback is complete: the old store is live,
	writeStore(t, live+".next", "migrated")
	boot(false)
	if _, err := os.Stat(live + ".next"); err == nil {
		t.Error("the migrated copy stays")
	}
	os.WriteFile(marker, mk, 0o600) // deleting it failed
	if got := boot(false); got != "with unsent saves" {
		t.Errorf("the hub's store is gone: a new, empty one is in its place (%q)", got)
	}
}

// O-26, after a confirmed upgrade: its marker stayed, and the release fails a health check
// at a later start. There is no store to roll back to, so it is not checked again.
func TestHeldMarkerAfterConfirmedUpgradeRollsNothingBack(t *testing.T) {
	st := testStore(t)
	h := &core.Hub{Store: st, Version: "0.2.0"}
	h.Cfg.DataDir = t.TempDir()
	live := filepath.Join(h.Cfg.DataDir, "hub.db")
	writeMarker(filepath.Join(h.Cfg.DataDir, "upgrade.json"), Marker{State: "swapped", From: "0.1.0", To: "0.2.0", PrevStore: live + ".prev"})
	u := &Upgrader{H: h, StorePath: live, HealthFail: true, Shutdown: func() { t.Fatal("rolled back") }}
	if err := st.SetDK(bytes.Repeat([]byte{7}, 32)); err != nil { // unlocked: a check would run at once
		t.Fatal(err)
	}
	u.AfterBoot(context.Background(), "")
	if h.Upgrading.Load() {
		t.Error("saves are refused")
	}
	if exists(filepath.Join(h.Cfg.DataDir, "upgrade.json")) {
		t.Error("the marker stays although it can be deleted now")
	}
}

// A stop (a reboot, a PC shut down for the day) while the new binary migrates the store
// copy says nothing against the release: it is tried again (O-38).
func TestStopDuringMigrationIsNotHeldAgainstRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts as the new binary")
	}
	dir := t.TempDir()
	slow, next := filepath.Join(dir, "slow"), filepath.Join(dir, "hub.db.next")
	os.WriteFile(slow, []byte("#!/bin/sh\nexec sleep 10\n"), 0o755)
	os.WriteFile(next, []byte("a copy"), 0o600)
	st := testStore(t)
	u := &Upgrader{H: &core.Hub{Store: st, Version: "0.1.0"}}
	ctx, stop := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, stop)
	if err := u.migrate(ctx, slow, next, "0.2.0", nil); err == nil {
		t.Fatal("a migration cut short passed")
	}
	if s, c, r := st.Meta("upgrade_skip"), st.Meta("upgrade_cut"), st.Meta(core.MetaUpgrade); s != "" || c != "" || r != "" {
		t.Errorf("a stop is held against the release: skip %q, cut %q, recorded %s", s, c, r)
	}
	if exists(next) {
		t.Error("the store copy stays")
	}
}

// The same while the swapped-in release checks itself: it is not rolled back, and the
// start does not count as one of the few it may fail (O-38).
func TestStopDuringHealthCheckIsNotHeldAgainstRelease(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "upgrade.json")
	mk := Marker{State: "swapped", From: "0.1.0", To: "0.2.0", PrevStore: filepath.Join(dir, "hub.db.prev"), Starts: 2}
	if err := writeMarker(path, mk); err != nil {
		t.Fatal(err)
	}
	h := &core.Hub{Store: testStore(t), Version: "0.2.0"}
	h.FreezeLocalWrites()
	u := &Upgrader{H: h, Shutdown: func() { t.Fatal("rolled back") }}
	ctx, stop := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, stop)
	start := time.Now()
	u.confirm(ctx, "http://127.0.0.1:1/", path, mk)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the check went on for %v after the stop", d)
	}
	if got := markerIn(t, dir); got.State != "swapped" || got.Starts != 0 {
		t.Errorf("marker %+v, want swapped with no start counted", got)
	}
	if !h.Upgrading.Load() {
		t.Error("saves accepted before the check has passed")
	}
}

// A release that fails its health check while the marker cannot be written (a full disk,
// a file held by a virus scanner) is rolled back as soon as it can be. It stayed on that
// release, refusing every save, until someone restarted the hub (O-38).
func TestRollbackWaitsForMarker(t *testing.T) {
	defer func(d time.Duration) { markerRetry = d }(markerRetry)
	markerRetry = 50 * time.Millisecond
	dir := t.TempDir()
	path := filepath.Join(dir, "upgrade.json")
	os.MkdirAll(filepath.Join(path+".tmp", "held"), 0o755) // atomicfile cannot write next to it
	h := &core.Hub{Store: testStore(t), Version: "0.2.0"}
	h.FreezeLocalWrites()
	rolling := make(chan struct{})
	u := &Upgrader{H: h, HealthFail: true, Shutdown: func() {
		close(rolling)
		runtime.Goexit() // the store swap and re-exec are not this test's
	}}
	go u.confirm(context.Background(), "", path, Marker{State: "swapped", To: "0.2.0"})
	select {
	case <-rolling:
		t.Fatal("rolled back without its marker")
	case <-time.After(300 * time.Millisecond):
	}
	os.RemoveAll(path + ".tmp")
	select {
	case <-rolling:
	case <-time.After(5 * time.Second):
		t.Fatal("not rolled back once the marker can be written: the hub refuses every save until a restart")
	}
	if got := markerIn(t, dir); got.State != "rolledback" {
		t.Errorf("marker %+v", got)
	}
}

// What an upgrade leaves in bin (each about 30 MB) goes with its confirmation; the hub's
// own program, which runs from there on Windows and a Mac, stays (O-38).
func TestConfirmedUpgradeCleansUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0o755)
	for _, f := range []string{"hub", "hub.exe", "hub.exe.old", "hub.prev", "hub-0.1.5", "hub-0.2.0", "hub-0.2.0.exe", "hub-0.1.9.part"} {
		os.WriteFile(filepath.Join(bin, f), []byte("x"), 0o755)
	}
	path := filepath.Join(dir, "upgrade.json")
	mk := Marker{State: "swapped", To: "0.2.0", ExePath: filepath.Join(bin, "hub.exe"),
		PrevBinary: filepath.Join(bin, "hub.prev"), PrevStore: filepath.Join(dir, "hub.db.prev")}
	writeMarker(path, mk)
	h := &core.Hub{Store: testStore(t), Version: "0.2.0"}
	h.Cfg.DataDir = dir
	(&Upgrader{H: h}).confirm(context.Background(), srv.URL, path, mk)
	left, _ := filepath.Glob(filepath.Join(bin, "*"))
	if len(left) != 2 || filepath.Base(left[0]) != "hub" || filepath.Base(left[1]) != "hub.exe" {
		t.Errorf("left in bin: %v", left)
	}
}
