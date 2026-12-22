#!/usr/bin/env bash
# The facility hub on a Mac, for the DHIS2 team to try it: it runs as the logged-in user
# (a launchd agent, started at login and restarted if it stops), from a folder of its
# own, and answers https://dhis2.local like a hub in the field. Not for facilities: a
# Mac is not a hub kit (docs/DEPLOYMENT.md).
#
#   macos/install.sh                     the latest release from GitHub
#   macos/install.sh --hub ./hub         a hub binary you built (GOOS=darwin)
#   macos/install.sh --version 0.3.0     that release
#   macos/install.sh --uninstall [--remove-data]
#
# It asks for your password once, to trust the hub's certificate authority in the
# System keychain (removed again by --uninstall).
set -euo pipefail

REPO=dhis2-utils/poc-data-proxy
# The supplier's release key, as in the hub (the repository variable RELEASE_PUBLIC_KEY,
# which the release workflow compares with this line; several are separated by commas).
RELEASE_KEY="nZSivLPa2wZ+J+F69k/KLKW8PHlNaDsg6Y2gxkpS7GM="
LABEL=org.dhis2.facility-hub
DATA="$HOME/Library/Application Support/DHIS2 Facility Hub"
AGENT="$HOME/Library/LaunchAgents/$LABEL.plist"
KEYCHAIN=/Library/Keychains/System.keychain
HOSTSMARK="# DHIS2 Facility Hub"
HUB="" VERSION="" UNINSTALL=0 REMOVE_DATA=0

while [ $# -gt 0 ]; do
  case "$1" in
  --hub) HUB=$2; shift 2 ;;
  --version) VERSION=${2#v}; shift 2 ;;
  --uninstall) UNINSTALL=1; shift ;;
  --remove-data) REMOVE_DATA=1; shift ;;
  -h | --help) sed -n '2,15p' "$0"; exit 0 ;;
  *) echo "unknown option $1" >&2; exit 2 ;;
  esac
done
[ "$(uname -s)" = Darwin ] || { echo "this script is for macOS" >&2; exit 1; }

ini() { sed -n "s/^$1=//p" "$DATA/install.ini" 2>/dev/null | tr -d '\r'; }

stop_agent() {
  launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
}

if [ "$UNINSTALL" = 1 ]; then
  stop_agent
  rm -f "$AGENT"
  CA_NAME=$(ini ca_name)
  if [ -n "$CA_NAME" ]; then
    sudo security delete-certificate -c "$CA_NAME" "$KEYCHAIN" 2>/dev/null || true
  fi
  if grep -q "$HOSTSMARK" /etc/hosts; then
    sudo sed -i '' "/$HOSTSMARK/d" /etc/hosts
  fi
  if [ "$REMOVE_DATA" = 1 ]; then
    rm -rf "$DATA"
    echo "Removed the hub and its data (saves not yet sent are lost)."
  else
    echo "Removed the hub. Its data stays in: $DATA"
  fi
  exit 0
fi

# release_sum <release.json> <release.json.sig> <platform> <version>: the platform's
# checksum, once the manifest's signature verifies under RELEASE_KEY and it says it is
# that version; fails otherwise. The hub checks its own upgrades the same way. Ed25519
# (RFC 8032, section 5.1.7) is written out because Python's own modules do not have it,
# and a Mac's openssl may not either.
release_sum() {
  python3 - "$RELEASE_KEY" "$@" <<'PY'
import base64, hashlib, json, sys

P = 2**255 - 19
L = 2**252 + 27742317777372353535851937790883648493
D = -121665 * pow(121666, P - 2, P) % P

def add(a, b):
    A, B = (a[1] - a[0]) * (b[1] - b[0]) % P, (a[1] + a[0]) * (b[1] + b[0]) % P
    C, E = 2 * a[3] * b[3] * D % P, 2 * a[2] * b[2] % P
    e, f, g, h = B - A, E - C, E + C, B + A
    return e * f % P, g * h % P, f * g % P, e * h % P

def mul(s, q):
    r = (0, 1, 1, 0)
    while s:
        if s & 1:
            r = add(r, q)
        q, s = add(q, q), s >> 1
    return r

def point(b):
    y = int.from_bytes(b, "little")
    sign, y = y >> 255, y & (1 << 255) - 1
    x2 = (y * y - 1) * pow(D * y * y + 1, P - 2, P) % P
    x = pow(x2, (P + 3) // 8, P)
    if (x * x - x2) % P:
        x = x * pow(2, (P - 1) // 4, P) % P
    if y >= P or (x * x - x2) % P or (x == 0 and sign):
        raise ValueError("not a point")
    if x & 1 != sign:
        x = P - x
    return x, y, 1, x * y % P

def verify(key, msg, sig):
    if len(key) != 32 or len(sig) != 64:
        return False
    s = int.from_bytes(sig[32:], "little")
    if s >= L:
        return False
    try:
        a, r = point(key), point(sig[:32])
    except ValueError:
        return False
    h = int.from_bytes(hashlib.sha512(sig[:32] + key + msg).digest(), "little") % L
    base = point((4 * pow(5, P - 2, P) % P).to_bytes(32, "little"))
    x, y = mul(s, base), add(r, mul(h, a))
    return (x[0] * y[2] - y[0] * x[2]) % P == 0 and (x[1] * y[2] - y[1] * x[2]) % P == 0

keys, manifest, sig, platform, version = sys.argv[1:]
raw = open(manifest, "rb").read()
sig = base64.b64decode(open(sig, "rb").read())
if not any(verify(base64.b64decode(k), raw, sig) for k in keys.split(",")):
    sys.exit("the release is not signed with the supplier's key")
m = json.loads(raw)
if m["version"] != version:
    sys.exit("the release for %s says it is %s" % (version, m["version"]))
print(m["sha256"][platform])
PY
}

# The binary: one you built, or a release's, checked against the release's signed
# checksums (review R-49).
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
case "$(uname -m)" in
arm64) PLAT=darwin/arm64 ;;
x86_64) PLAT=darwin/amd64 ;;
*) echo "unsupported Mac: $(uname -m)" >&2; exit 1 ;;
esac
if [ -z "$HUB" ]; then
  if [ -z "$VERSION" ]; then
    VERSION=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p' | head -1)
    [ -n "$VERSION" ] || { echo "no release found on GitHub; use --hub" >&2; exit 1; }
  fi
  BASE="https://github.com/$REPO/releases/download/v$VERSION"
  NAME="hub-${PLAT%/*}-${PLAT#*/}"
  curl -fsSL -o "$WORK/release.json" "$BASE/release.json"
  curl -fsSL -o "$WORK/release.json.sig" "$BASE/release.json.sig"
  WANT=$(release_sum "$WORK/release.json" "$WORK/release.json.sig" "$PLAT" "$VERSION")
  curl -fsSL -o "$WORK/hub" "$BASE/$NAME"
  GOT=$(shasum -a 256 "$WORK/hub" | cut -d' ' -f1)
  [ "$WANT" = "$GOT" ] || { echo "the download does not match the release's checksum" >&2; exit 1; }
  HUB=$WORK/hub
fi
[ -f "$HUB" ] || { echo "no hub binary at $HUB" >&2; exit 1; }

# The hub runs from its own folder, so it can replace itself when it upgrades. Never put
# an older version over a newer one: it may have migrated the store already. The new hub
# compares, by release precedence: sort takes 0.2.0 for older than 0.2.0-ci.57.
mkdir -p "$DATA/bin"
chmod 700 "$DATA"
NEW=$(cp "$HUB" "$WORK/hub-new" && chmod 755 "$WORK/hub-new" && xattr -c "$WORK/hub-new" 2>/dev/null; "$WORK/hub-new" version)
if [ -x "$DATA/bin/hub" ]; then
  OLD=$("$DATA/bin/hub" version 2>/dev/null || echo 0)
  ORDER=$("$WORK/hub-new" version "$OLD")
  if [ "$ORDER" = older ]; then
    echo "Keeping the newer hub $OLD already installed (this one is $NEW)."
    NEW=$OLD
  else
    stop_agent
    cp "$WORK/hub-new" "$DATA/bin/hub"
  fi
else
  cp "$WORK/hub-new" "$DATA/bin/hub"
fi

# Settings (free ports, dhis2.local answered by the hub itself, set-up only on this Mac)
# and the hub's certificate authority; an existing hub keeps its own.
"$DATA/bin/hub" init -data "$DATA" -per-user >/dev/null
URL=$(ini url)
CA_NAME=$(ini ca_name)

# Trust the hub's authority on this Mac (limited to the hub's own names and local
# addresses, so it can vouch for nothing else), and make dhis2.local this Mac for its
# own browser, as the Windows installer does; other devices find it through the hub's
# own mDNS responder.
if ! security find-certificate -c "$CA_NAME" "$KEYCHAIN" >/dev/null 2>&1 || ! grep -q "$HOSTSMARK" /etc/hosts; then
  echo "Your password is needed once, to trust the hub's certificate and name on this Mac."
fi
if ! security find-certificate -c "$CA_NAME" "$KEYCHAIN" >/dev/null 2>&1; then
  sudo security add-trusted-cert -d -r trustRoot -k "$KEYCHAIN" "$DATA/ca.crt"
fi
if ! grep -q "$HOSTSMARK" /etc/hosts; then
  printf '127.0.0.1 dhis2.local %s\n' "$HOSTSMARK" | sudo tee -a /etc/hosts >/dev/null
  sudo dscacheutil -flushcache 2>/dev/null || true
fi

# Start at login, restart if it stops.
mkdir -p "$(dirname "$AGENT")"
cat >"$AGENT" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$LABEL</string>
  <key>ProgramArguments</key>
  <array>
    <string>$DATA/bin/hub</string><string>serve</string>
    <string>-config</string><string>$DATA/hub.yaml</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Background</string>
  <key>StandardErrorPath</key><string>$DATA/launchd.log</string>
</dict>
</plist>
EOF
stop_agent
launchctl bootstrap "gui/$(id -u)" "$AGENT"

echo "The hub $NEW runs. Set it up on this Mac: open $URL"
echo "Data and logs: $DATA"
echo "Remove it with: $0 --uninstall"
