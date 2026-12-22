package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The plain-HTTP start page is off unless the image asks for it.
func TestHTTPListen(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hub.yaml")
	os.WriteFile(p, []byte("data_dir: "+t.TempDir()+"\n"), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPListen != "" {
		t.Errorf("default %q", c.HTTPListen)
	}
	os.WriteFile(p, []byte("data_dir: "+t.TempDir()+"\nlisten: \":443\"\nhttp_listen: \":80\"\n"), 0o644)
	if c, err = Load(p); err != nil || c.HTTPListen != ":80" || c.Listen != ":443" {
		t.Fatalf("%v %q %q", err, c.HTTPListen, c.Listen)
	}
}

// The hub's own dhis2.local responder is for Windows; off unless asked for.
func TestMDNS(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hub.yaml")
	os.WriteFile(p, []byte("data_dir: "+t.TempDir()+"\n"), 0o644)
	if c, _ := Load(p); c.MDNS {
		t.Fatal("on by default")
	}
	os.WriteFile(p, []byte("data_dir: "+t.TempDir()+"\nmdns: true\n"), 0o644)
	if c, err := Load(p); err != nil || !c.MDNS {
		t.Fatalf("%v %v", err, c.MDNS)
	}
}

// Review R-13: an unknown key (the specification's own release_channel, a key a newer
// release dropped, a typo) is reported for the log, not refused: a hub that exits on
// its config at every start is never rolled back.
func TestUnknownKeyIsReported(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hub.yaml")
	os.WriteFile(p, []byte("data_dir: /d\nrelease_channel: https://releases.example.org/hub/stable\nlisten: \":443\"\n"), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":443" || c.DataDir != "/d" {
		t.Errorf("known keys not read: %q %q", c.Listen, c.DataDir)
	}
	if len(c.Unknown) != 1 || c.Unknown[0] != p+":2: release_channel" {
		t.Errorf("unknown %q", c.Unknown)
	}
	// A bad value of a known key is still refused.
	os.WriteFile(p, []byte("sync_interval: often\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Error("bad duration accepted")
	}
}

// O-38: an interval of nothing or less crashed the hub at its start (or kept it busy
// without a pause). It is refused, with its line.
func TestIntervalsMustBePositive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hub.yaml")
	for _, line := range []string{"sync_interval: -5m", "sync_interval: 0s", "ping_interval: 0s", "ping_timeout: -1s",
		"key_slot_max_age: -1h", "reconnect_delay: -1m"} {
		os.WriteFile(p, []byte("tls: false\n"+line+"\n"), 0o644)
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), ":2:") {
			t.Errorf("%s: %v", line, err)
		}
	}
	os.WriteFile(p, []byte("sync_interval: 5m\nreconnect_delay: 0s\naccess_refresh_interval: 0s\n"), 0o644)
	if c, err := Load(p); err != nil || c.SyncInterval != 5*time.Minute || c.ReconnectDelay != 0 {
		t.Errorf("%v %+v", err, c)
	}
}

// O-25: a value Load refuses does not hide the rest of the file: the hub needs data_dir
// to count the failed start of an upgraded release.
func TestBadValueKeepsTheOtherSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hub.yaml")
	os.WriteFile(p, []byte("network: ifupdown\nno colon\ndata_dir: /srv/hub\n"), 0o644)
	c, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), ":1:") {
		t.Errorf("error %v, want the first bad line", err)
	}
	if c.DataDir != "/srv/hub" {
		t.Errorf("data_dir %q", c.DataDir)
	}
}
