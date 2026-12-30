#!/bin/bash
# Runs as root on every boot of the spot VM (GCE startup-script).
# Mounts the persistent /data disk, adds swap, installs toolchains on first boot,
# and installs the idle watchdog. Writes /run/spot/ready when done.
set -euo pipefail
# tee -p keeps logging to the file when the console pipe breaks (journald restarts).
exec > >(tee -p -a /var/log/spot-startup.log) 2>&1
echo "spot startup $(date -Is)"

# Publish the SSH host keys as guest attributes on every boot; spot reads
# them through the authenticated Compute API and pins them. The guest agent
# only publishes keys it generates itself, on an instance's first boot.
for f in /etc/ssh/ssh_host_*_key.pub; do
  read -r type key _ < "$f"
  curl -sf -X PUT -H Metadata-Flavor:Google --data "$key" \
    "http://metadata.google.internal/computeMetadata/v1/instance/guest-attributes/hostkeys/$type" || echo "publish $type failed"
done

# The user owns sessions; the guest agent adds its SSH key from metadata.
id spot >/dev/null 2>&1 || useradd -m -s /bin/bash -G sudo spot
echo 'spot ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/spot

# /data: worktrees, git mirrors, build caches and Docker data survive stop,
# preemption and recreating the VM (the disk is not auto-deleted).
dev=/dev/disk/by-id/google-data
# Format only a disk that blkid positively reports as empty (exit 2), never
# one it failed to read.
if blkid -p "$dev" >/dev/null 2>&1; then :; else
  rc=$?; if [ "$rc" -eq 2 ]; then mkfs.ext4 -q -m 0 -E lazy_itable_init=0,discard "$dev"; fi
fi
mkdir -p /data
grep -q ' /data ' /etc/fstab || echo "$dev /data ext4 discard,defaults,nofail 0 2" >> /etc/fstab
mountpoint -q /data || mount /data
mkdir -p /data/git /data/work /data/cache /data/docker
chown spot:spot /data/git /data/work /data/cache
chmod 700 /data/git /data/work /data/cache

# swap: 16 GB that absorb memory spikes, so parallel builds and browser tests do
# not get agents killed. Made anew on every boot, which discards the pages of the
# last one. Without enough free space (16 GB and 10 GB to spare) the VM runs without.
swap=/data/swapfile
if ! grep -qxF "$swap" <<< "$(swapon --show=NAME --noheadings)"; then
  rm -f "$swap"
  if [ "$(df --output=avail -k /data | tail -1)" -lt $((26 << 20)) ]; then
    echo "no swap: less than 26 GB free on /data"
  else
    { (umask 077; fallocate -l 16G "$swap") && mkswap "$swap" && swapon "$swap"; } || { echo "swap failed"; rm -f "$swap"; }
  fi
fi

# tmux runs each pane in a systemd scope of its own. By default systemd stops the
# whole scope, and the harness with it, when the kernel kills any process in it
# for lack of memory, such as a test browser.
mkdir -p /etc/systemd/user/tmux-spawn-.scope.d
printf '[Scope]\nOOMPolicy=continue\n' > /etc/systemd/user/tmux-spawn-.scope.d/oom.conf

# The GitHub token and the secrets live here: a tmpfs of its own, since pages of
# /run may be swapped out to /data.
[ -d /run/spot ] || { mkdir /run/spot; mount -t tmpfs -o noswap,nosuid,nodev,size=20%,mode=700 tmpfs /run/spot; }
install -d -o spot -g spot -m 700 /run/spot
install -d -m 1777 /run/spot/jobs
date +%s > /run/spot/last-active

# Until this script reaches the end (and the idle watchdog is installed), a
# failed install must not leave the VM running and billing.
systemd-run --unit=spot-boot-deadline --on-active=45min /bin/systemctl poweroff

version=8
set -o pipefail
if [[ $(cat /var/lib/spot/installed 2>/dev/null) != "$version" ]]; then
  # needrestart would restart journald and the guest agent in the middle of this script.
  export DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1
  apt-get update -q
  apt-get install -y -q git tmux build-essential python3 python3-venv jq unzip zstd ripgrep \
    docker.io docker-compose-v2 docker-buildx protobuf-compiler gh libxi6
  mkdir -p /etc/docker
  echo '{"data-root":"/data/docker","log-opts":{"max-size":"20m","max-file":"2"}}' > /etc/docker/daemon.json
  systemctl restart docker
  usermod -aG docker spot

  gover=$(curl -fsS 'https://go.dev/dl/?mode=json' | jq -r '.[0].version')
  rm -rf /usr/local/go
  curl -fsSL "https://go.dev/dl/$gover.linux-amd64.tar.gz" | tar -xz -C /usr/local

  nodever=$(curl -fsS https://nodejs.org/dist/latest-v24.x/SHASUMS256.txt | grep -o 'node-v[0-9.]*-linux-x64.tar.xz' | head -1)
  rm -rf /opt/node && mkdir -p /opt/node
  curl -fsSL "https://nodejs.org/dist/latest-v24.x/$nodever" | tar -xJ -C /opt/node --strip-components=1
  PATH=/opt/node/bin:$PATH npm install -g --prefix /opt/node @openai/codex

  sudo -u spot -H bash -c 'curl -fsSL https://claude.ai/install.sh | bash'
  sudo -u spot -H bash -c 'curl -fsSL https://antigravity.google/cli/install.sh | bash' || echo "agy install failed"

  cat > /etc/sysctl.d/90-spot.conf <<'EOF'
fs.inotify.max_user_watches=1048576
fs.inotify.max_user_instances=1024
EOF
  sysctl --system >/dev/null
  missing=""
  for b in /usr/local/go/bin/go /opt/node/bin/node /opt/node/bin/codex /home/spot/.local/bin/claude /home/spot/.local/bin/agy \
    /usr/bin/docker /usr/bin/tmux /usr/bin/gh /usr/bin/jq; do
    [ -x "$b" ] || missing="$missing $b"
  done
  # Without the marker the next boot installs again.
  if [ -z "$missing" ]; then mkdir -p /var/lib/spot && echo "$version" > /var/lib/spot/installed
  else echo "install incomplete, missing:$missing"; fi
fi
# Outside the install above, so a VM installed before opencode gets it too.
[ -x /opt/node/bin/opencode ] || PATH=/opt/node/bin:$PATH npm install -g --prefix /opt/node @opencode/cli || echo "opencode install failed"
# Codex and opencode update themselves with npm as spot; root's install would refuse them.
chown -R spot:spot /opt/node

# Images pasted with Ctrl-V: the harnesses read the X clipboard, so a
# headless X server holds it, and an attached spot terminal puts the Mac
# clipboard's images there with xclip.
if ! command -v Xvfb >/dev/null || ! command -v xclip >/dev/null; then
  DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get update -q
  DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get install -y -q --no-install-recommends xvfb xclip || echo "xvfb install failed"
fi
cat > /etc/systemd/system/spot-xvfb.service <<'EOF'
[Unit]
Description=Headless X server holding the clipboard for spot sessions

[Service]
User=spot
ExecStart=/usr/bin/Xvfb :99 -screen 0 1x1x24 -nolisten tcp
Restart=always

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now spot-xvfb.service || echo "spot-xvfb failed to start"

# Remote forwards of the Mac's sockets replace stale socket files.
# Connections whose Mac side vanished (sleep, network loss) are dropped
# after 45 seconds, and with them their forwards into the Mac.
printf 'StreamLocalBindUnlink yes\nClientAliveInterval 15\nClientAliveCountMax 3\n' > /etc/ssh/sshd_config.d/00-spot.conf
systemctl try-reload-or-restart ssh

# cua-driver does not start without libXtst, and spot then reinstalls it on
# every connect. Outside the install above, so existing VMs get it too.
if ! dpkg -s libxtst6 >/dev/null 2>&1; then
  { apt-get update -q &&
    DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1 apt-get install -y -q --no-install-recommends libxtst6; } || echo "libxtst6 install failed"
fi

# cua-driver's installer verifies release signatures only when cosign is on
# PATH. Without cosign it still checks the sha256, so a failure here is not fatal.
cosignver=v3.1.6
cosignsum=318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6
if ! echo "$cosignsum  /usr/local/bin/cosign" | sha256sum -c --status 2>/dev/null; then
  { curl -fsSL --connect-timeout 10 --max-time 120 -o /usr/local/bin/cosign.new "https://github.com/sigstore/cosign/releases/download/$cosignver/cosign-linux-amd64" &&
    echo "$cosignsum  /usr/local/bin/cosign.new" | sha256sum -c --status &&
    install -m 755 /usr/local/bin/cosign.new /usr/local/bin/cosign; } || echo "cosign install failed"
  rm -f /usr/local/bin/cosign.new
fi

# The harnesses reach the Mac's desktop and browser through cua-driver: its
# MCP server on the VM talks to the Mac's daemon socket, which an attached
# spot terminal forwards to /run/spot/cua-driver.sock.
sudo -u spot -H bash <<'EOF' || echo "cua-driver setup failed"
set -e
export PATH=/opt/node/bin:$HOME/.local/bin:$PATH
# The installer registers a local driver (the VM has no desktop); point
# every harness at the Mac's daemon instead, on every boot.
# spot installs the Mac's version on connect; this is the first-boot default.
[ -x ~/.local/bin/cua-driver ] || curl -fsSL https://cua.ai/driver/install.sh | CUA_DRIVER_NO_CONNECT=1 CUA_DRIVER_NO_TEST=1 bash
cua=$HOME/.local/bin/cua-driver
claude mcp remove -s user cua-driver >/dev/null 2>&1 || true
claude mcp add -s user cua-driver -- "$cua" mcp --socket /run/spot/cua-driver.sock >/dev/null
mkdir -p ~/.codex && touch ~/.codex/config.toml
python3 - "$cua" <<'PY'
import os, re, sys
p = os.path.expanduser("~/.codex/config.toml")
s = re.sub(r'\n*\[mcp_servers\.cua-driver\]\n(?:[^\[\n].*\n?)*', '\n', open(p).read())
s = s.rstrip("\n") + '\n\n[mcp_servers.cua-driver]\ncommand = "%s"\nargs = ["mcp", "--socket", "/run/spot/cua-driver.sock"]\n' % sys.argv[1]
open(p, "w").write(s.lstrip("\n"))
PY
mkdir -p ~/.gemini/config
f=~/.gemini/config/mcp_config.json
[ -s "$f" ] || echo '{}' > "$f"
# Agent guidance: a separate browser profile unless the task needs the
# user's own signed-in Chrome. Files that do not start with the marker are
# the user's and stay untouched.
guide='<!-- spot: managed -->
# Browser on the Mac (cua-driver)

For browser work, open pages in a separate driver-owned Chrome profile:
`browser_prepare` with `allow_launch: true` and `profile: {"mode": "isolated_named", "name": "spot"}`.
Use the user'"'"'s own signed-in Chrome profile (`strategy: {"kind": "existing_profile"}`) only when the task
needs their logged-in sessions, and say why before attaching to it.
Ports listening on this VM are forwarded to the Mac, so `http://localhost:<port>` works in that browser.

# Running on spot

You run on a GCP VM that spot manages, in a git worktree of your own session; the user'"'"'s Mac terminal is attached to it.
- `spot-info` shows this session (name, branch, VM, your conversation ID) and the earlier sessions of this repository
  with their conversation IDs and transcripts: use it to find previous work. The `SPOT_*` environment variables hold the same.
- When you exit, your commits reach the user'"'"'s Mac as the branch `spot/<session>`.
- Files the user drops onto the terminal arrive under `$SPOT_UPLOADS`.
- To give the user a file ("copy it to the host", "send it to my Mac"), run `spot-send <path>...`:
  it copies each file, and each folder as a zip, to `~/Downloads/spot/<repo>/<session>/` on the user'"'"'s Mac.
  Zip several files into one archive first when the user asks for one.
- When you want the user to read a file you wrote (a plan, a report), print its path on a line of its own:
  a Cmd-click on it in their terminal copies the file to their Mac and opens it. They cannot open VM paths any other way.
- The user may run other harnesses or shells in this same worktree, next to you:
  expect changes you did not make, and do not revert them.
- API keys and other secrets the user stored with `spot secret` are exported as environment variables;
  `$SPOT_SECRETS` lists their names (also in `spot-info`). Use them instead of asking for keys or looking for `.env` files.
  The user may add some while you run: `. /etc/profile.d/spot.sh` reloads them into your shell.
  Never print their values or write them into files that could be committed; when a tool needs a `.env` file, keep it git-ignored.
  When a key is missing, ask the user to run `spot secret set <NAME>` on the Mac in this repository
  (with `--global` for every session).
- Other sessions share this VM and its ports. Before starting a server, check that its port is free (`ss -ltnp`),
  and pick another port if another session holds it; never stop another session'"'"'s processes.
- The disks are small and shared; when one is full, every agent on the VM crashes. Clean up as you go:
  once a step is done, and before you finish, delete the build outputs, test binaries, logs, downloads, clones, extra worktrees
  and Docker volumes you made for it. Put temporary files in one directory of your own, so that you can delete it whole.
  `spot-disk` lists what takes the space, and `spot-disk free` empties old caches.
  A hook of spot'"'"'s tells you when a disk runs low ("spot: the disk ..."): act on it before you go on.'
for g in ~/.claude/CLAUDE.md ~/.codex/AGENTS.md ~/.gemini/GEMINI.md ~/.config/opencode/AGENTS.md; do
  mkdir -p "$(dirname "$g")"
  # spot sync-config puts the user's own instructions from the Mac in
  # ~/.spot/user-guides/; they follow spot's.
  u=~/.spot/user-guides/${g#"$HOME"/}
  if [ ! -s "$g" ] || head -1 "$g" | grep -q '^<!-- spot: managed -->$'; then
    { printf '%s\n<!-- spot: end -->\n' "$guide"; if [ -s "$u" ]; then echo; cat "$u"; fi; } > "$g"
  fi
done
jq --arg c "$cua" '.mcpServers["cua-driver"] = {command: $c, args: ["mcp", "--socket", "/run/spot/cua-driver.sock"]}' "$f" > "$f.tmp" && mv "$f.tmp" "$f"
# Before each tool call (agy: model call) spot-disk tells the agent when a
# disk runs low. Codex has its hook in /etc/codex/requirements.toml.
c=~/.claude/settings.json
[ -s "$c" ] || echo '{}' > "$c"
jq '.hooks.PreToolUse = [(.hooks.PreToolUse // [])[] | select(any(.hooks[]?; .command == "/usr/local/bin/spot-disk hook claude") | not)]
  + [{matcher: "*", hooks: [{type: "command", command: "/usr/local/bin/spot-disk hook claude", timeout: 10}]}]' "$c" > "$c.tmp" && mv "$c.tmp" "$c"
h=~/.gemini/config/hooks.json
[ -s "$h" ] || echo '{}' > "$h"
jq '.["spot-disk"] = {PreInvocation: [{type: "command", command: "/usr/local/bin/spot-disk hook agy", timeout: 10}]}' "$h" > "$h.tmp" && mv "$h.tmp" "$h"
o=~/.config/opencode/opencode.json
[ -s "$o" ] || echo '{}' > "$o"
jq --arg c "$cua" '.mcp.servers["cua-driver"] = {type: "local", command: [$c, "mcp", "--socket", "/run/spot/cua-driver.sock"]}' "$o" > "$o.tmp" && mv "$o.tmp" "$o"
EOF

# Environment for login shells (tmux sessions) and spot-exec (spot run).
cat > /etc/profile.d/spot.sh <<'EOF'
export PATH=/usr/local/go/bin:/data/cache/gopath/bin:/opt/node/bin:$HOME/.local/bin:$PATH
export GOPATH=/data/cache/gopath GOMODCACHE=/data/cache/gomod GOCACHE=/data/cache/go-build
# Without -trimpath Go keys its build cache by each package's absolute
# directory, so every worktree would compile and store the repository again.
export GOFLAGS=-trimpath
export GOLANGCI_LINT_CACHE=/data/cache/golangci-lint npm_config_cache=/data/cache/npm
export DISPLAY=:99
[ -r /run/spot/gh-token ] && export GH_TOKEN=$(cat /run/spot/gh-token)
# Secrets (spot secret), which the Mac forwards into /run (RAM): the global
# ones, then the repository's, found by the session's SPOT_REPO, else by a
# working directory under /data/work/<repo>/ (spot ssh <session>, spot run).
# Each file's first line names its secrets; SPOT_SECRETS lists them all.
spot_repo=${SPOT_REPO:-}
case $PWD in /data/work/*/*) [ -n "$spot_repo" ] || { spot_repo=${PWD#/data/work/}; spot_repo=${spot_repo%%/*}; } ;; esac
spot_names=
for spot_f in /run/spot/env/global ${spot_repo:+"/run/spot/env/$spot_repo"}; do
  [ -r "$spot_f" ] || continue
  . "$spot_f"
  spot_names="$spot_names $(head -n1 "$spot_f" | sed 's/^# spot secrets://')"
done
# shellcheck disable=SC2086 # the names split on purpose
SPOT_SECRETS=$(printf '%s\n' $spot_names | sort -u | paste -sd' ' -)
SPOT_SECRETS=${SPOT_SECRETS# }
if [ -n "$SPOT_SECRETS" ]; then export SPOT_SECRETS; else unset SPOT_SECRETS; fi
unset spot_repo spot_names spot_f
EOF

# Browser requests go back through an attached terminal's SSH connection.
cat > /usr/local/bin/spot-browser <<'EOF'
#!/usr/bin/python3
import glob
import socket
import sys

if len(sys.argv) != 2:
    sys.exit("usage: spot-browser <url>")
url = sys.argv[1].encode()
if not url or len(url) > 8192 or b"\n" in url or b"\r" in url:
    sys.exit("spot-browser: invalid web url")

for path in sorted(glob.glob("/run/spot/web-*.sock")):
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as conn:
        conn.settimeout(8)
        try:
            conn.connect(path)
            conn.sendall(url + b"\n")
            with conn.makefile("rb") as response:
                reply = response.readline(256)
        except OSError:
            continue
        if reply == b"ok\n":
            sys.exit(0)
        if reply:
            sys.exit("spot-browser: " + reply.decode().rstrip())
sys.exit("spot-browser: attach a spot terminal on the Mac to open this url")
EOF
chmod 755 /usr/local/bin/spot-browser
# The terminal opens only the first line of a link that a program wrapped,
# such as agy's sign-in link. A plain click opens those whole. Only the pane and the position come in as arguments: text from the
# screen must not pass through tmux's shell command.
cat > /usr/local/bin/spot-click <<'EOF'
#!/usr/bin/python3
# spot-click PANE X Y: opens the wrapped web link at that position on the Mac.
import re
import subprocess
import sys
import unicodedata

URL_CHARS = r"[A-Za-z0-9\-._~:/?#\[\]@!$&'()*+,;=%]"
START = re.compile(r"https?://" + URL_CHARS + "+")
REST = re.compile(URL_CHARS + "+")
# Programs that wrap a URL themselves leave a small margin on the right.
MARGIN = 4


def tmux(*args):
    return subprocess.run(["tmux", *args], check=True, stdout=subprocess.PIPE).stdout.decode("utf-8", "replace")


def width(char):
    if unicodedata.combining(char):
        return 0
    return 2 if unicodedata.east_asian_width(char) in "WF" else 1


def parse(screen):
    """Returns each line's text and the column of each character."""
    rows = []
    for line in screen.split("\n"):
        columns, column = [], 0
        for char in line:
            columns.append(column)
            column += width(char)
        rows.append((line, columns))
    return rows


def trim(url):
    while url:
        last = url[-1]
        unpaired = last in ")]" and url.count(last) > url.count("(" if last == ")" else "[")
        if last not in ".,;:!?'" and not unpaired:
            break
        url = url[:-1]
    return url


def wrapped_url_at(rows, row, index, pane_width):
    for first in range(row + 1):
        text = rows[first][0]
        indent = len(text) - len(text.lstrip(" "))
        for match in START.finditer(text):
            url, spans = match.group(), [(first, match.start(), match.end())]
            while True:
                at, _, end = spans[-1]
                text, columns = rows[at]
                if end < len(text.rstrip()) or columns[end - 1] + 1 < pane_width - MARGIN or at + 1 == len(rows):
                    break
                following = rows[at + 1][0]
                start = len(following) - len(following.lstrip(" "))
                rest = REST.match(following, start)
                full = columns[end - 1] + 1 == pane_width
                if not rest or START.match(following, start) or not (start == indent or full and start == 0):
                    break
                url += rest.group()
                spans.append((at + 1, start, rest.end()))
            if len(spans) > 1 and any(r == row and start <= index < end for r, start, end in spans):
                return trim(url)
    return ""


def main():
    pane, x, y = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
    info = tmux("display-message", "-p", "-t", pane, "#{pane_width} #{pane_height} #{history_size} #{scroll_position}").split()
    pane_width, height, history = map(int, info[:3])
    scrolled = int(info[3]) if len(info) > 3 else 0
    # A URL can start above the visible part.
    above = min(20, history - scrolled)
    rows = parse(tmux("capture-pane", "-p", "-t", pane, "-S", str(-scrolled - above), "-E", str(height - 1 - scrolled)))
    row = y + above
    if row >= len(rows):
        return
    text, columns = rows[row]
    index = next((i for i, char in enumerate(text) if columns[i] <= x < columns[i] + width(char)), None)
    if index is None:
        return
    url = wrapped_url_at(rows, row, index, pane_width)
    if not url:
        return
    result = subprocess.run(["spot-browser", url], stderr=subprocess.PIPE)
    if result.returncode:
        tmux("display-message", "-l", "-t", pane, result.stderr.decode("utf-8", "replace").strip())


if __name__ == "__main__":
    main()
EOF
chmod 755 /usr/local/bin/spot-click
cat > /etc/profile.d/spot-browser.sh <<'EOF'
export BROWSER=${BROWSER:-/usr/local/bin/spot-browser}
EOF

# Git asks for GitHub credentials with the token the Mac forwards into /run (RAM).
git config --system credential.https://github.com.helper \
  '!f() { test "$1" = get && echo username=x-access-token && echo "password=$(cat /run/spot/gh-token)"; }; f'

# Harness notifications: see spot-term. tmux passes wrapped sequences only
# with allow-passthrough.
cat > /usr/local/bin/spot-term <<'EOF'
#!/usr/bin/python3
# spot-term CMD...: runs CMD in a pty of its own and carries its terminal
# notifications through tmux to the terminal on the Mac. tmux drops OSC
# sequences it does not know: the program status reports of OSC 7501 and the
# notifications of OSC 9, 99 and 777 go out wrapped in tmux passthrough
# (allow-passthrough on). tmux also answers terminal queries itself, so the
# OSC 7501 support query is answered here, before tmux's device attributes.
# The harness's last reported state goes to /run/spot/agents/<pane> for the
# idle watchdog: a harness redraws its screen even while it waits. While it
# works, <tmux session>.working next to its conversation record says so on
# /data, so that spot tells it to continue when the VM stops under it.
import errno, fcntl, os, pty, re, select, signal, struct, subprocess, sys, termios, tty

ESC = b"\x1b"
WRAP = (b"7501;", b"9;", b"99;", b"777;")
QUERY = b"7501;?"


def wrap(seq):
    return ESC + b"Ptmux;" + seq.replace(ESC, ESC + ESC) + ESC + b"\\"


def file_link(seq):
    """Makes a link to a file (OSC 8) one that iTerm2 hands to spot link:
    without a host, which iTerm2 would ask to copy from with scp, and with a
    fragment, without which macOS looks for the file on the Mac."""
    m = re.fullmatch(rb"(\x1b\]8;[^;]*;file://)[^/]*(/[^#\x07\x1b]*)(#[^\x07\x1b]*)?(\x07|\x1b\\)", seq)
    return m[1] + m[2] + (m[3] or b"#spot") + m[4] if m else seq


def osc_end(buf, i):
    """End of the OSC starting at buf[i] (ESC ]), or -1 when incomplete."""
    j = i + 2
    while j < len(buf):
        if buf[j] == 7:
            return j + 1
        if buf[j] == 0x1B:
            if j + 1 == len(buf):
                return -1
            return j + 2 if buf[j + 1] == ord("\\") else j
        j += 1
    return -1


def dcs_end(buf, i):
    """End of the DCS starting at buf[i] (ESC P), or -1 when incomplete.
    Inside tmux passthrough an ESC is doubled."""
    j = i + 2
    while j < len(buf):
        if buf[j] == 0x1B:
            if j + 1 == len(buf):
                return -1
            if buf[j + 1] == ord("\\"):
                return j + 2
            j += 2
            continue
        j += 1
    return -1


def filter_out(buf, answer, report):
    """Returns what to write to tmux and what to keep for the next read."""
    out, i = bytearray(), 0
    while True:
        k = buf.find(ESC, i)
        if k < 0 or k + 1 >= len(buf):
            if k < 0:
                out += buf[i:]
                return bytes(out), b""
            out += buf[i:k]
            return bytes(out), buf[k:]
        out += buf[i:k]
        kind = buf[k + 1]
        if kind not in (ord("]"), ord("P")):
            out += buf[k:k + 2]
            i = k + 2
            continue
        end = osc_end(buf, k) if kind == ord("]") else dcs_end(buf, k)
        if end < 0:
            if len(buf) - k > 8192:  # not a sequence we can wait for
                out += buf[k:]
                return bytes(out), b""
            return bytes(out), buf[k:]
        seq = buf[k:end]
        body = seq[2:]
        if kind == ord("]") and body.startswith(QUERY):
            answer()
        elif kind == ord("]") and body.startswith(WRAP):
            if body.startswith(b"7501;state="):
                report(body[len(b"7501;state="):].split(b":")[0].rstrip(b"\x07\x1b\\"))
            out += wrap(seq)
        elif kind == ord("]") and body.startswith(b"8;"):
            out += file_link(seq)
        else:
            out += seq
        i = end


def output(*cmd):
    try:
        return subprocess.run(cmd, capture_output=True, text=True).stdout.strip()
    except OSError:
        return ""


def marker():
    """The path that says this harness is working, or nothing outside spot."""
    repo, pane = os.environ.get("SPOT_REPO"), os.environ.get("TMUX_PANE")
    session = output("tmux", "display-message", "-p", "-t", pane, "#{session_name}") if repo and pane else ""
    return f"/data/work/{repo}/.spot/conversations/{session}.working" if session else ""


def mark(path, working):
    """A harness that the VM's shutdown ends reports that it stopped working:
    the mark stays then."""
    try:
        if working:
            os.makedirs(os.path.dirname(path), exist_ok=True)
            open(path, "w").close()
        elif os.path.exists(path) and output("systemctl", "is-system-running") != "stopping":
            os.remove(path)
    except OSError:
        pass


def main():
    working = marker()
    mark(working, False)  # of an earlier run; spot has read it
    pid, fd = pty.fork()
    if pid == 0:
        os.execvp(sys.argv[1], sys.argv[1:])

    def resize(*_):
        try:
            ws = fcntl.ioctl(0, termios.TIOCGWINSZ, b"\0" * 8)
            fcntl.ioctl(fd, termios.TIOCSWINSZ, ws)
            os.kill(pid, signal.SIGWINCH)
        except OSError:
            pass

    resize()
    signal.signal(signal.SIGWINCH, resize)
    for s in (signal.SIGHUP, signal.SIGTERM, signal.SIGINT):
        signal.signal(s, lambda n, _: os.kill(pid, n))
    old = termios.tcgetattr(0) if os.isatty(0) else None
    if old:
        tty.setraw(0)
    pending = b""

    pane = os.environ.get("TMUX_PANE", "").lstrip("%")
    state_file = "/run/spot/agents/" + pane if pane.isdigit() else ""
    reported = [False]

    def report(state):
        if not state_file:
            return
        reported[0] = True
        mark(working, state == b"working")
        try:
            os.makedirs("/run/spot/agents", exist_ok=True)
            with open(state_file + ".tmp", "wb") as f:
                f.write(state + b"\n")
            os.replace(state_file + ".tmp", state_file)
        except OSError:
            pass

    def answer():
        os.write(fd, ESC + b"]" + QUERY + ESC + b"\\")
        # The harness reports its state from now on; until its first report
        # it waits for input.
        if not reported[0]:
            report(b"idle")

    try:
        fds = [0, fd]
        while fd in fds:
            try:
                r, _, _ = select.select(fds, [], [])
            except InterruptedError:
                continue
            if 0 in r:
                data = os.read(0, 65536)
                if data:
                    os.write(fd, data)
                else:
                    fds.remove(0)
            if fd in r:
                try:
                    data = os.read(fd, 65536)
                except OSError as e:
                    if e.errno != errno.EIO:
                        raise
                    data = b""
                if not data:
                    if pending:
                        os.write(1, pending)
                    break
                out, pending = filter_out(pending + data, answer, report)
                if out:
                    os.write(1, out)
    finally:
        if old:
            termios.tcsetattr(0, termios.TCSADRAIN, old)
        if state_file:
            try:
                os.remove(state_file)
            except OSError:
                pass
    while True:
        try:
            _, status = os.waitpid(pid, 0)
            break
        except InterruptedError:
            continue
    code = 128 + os.WTERMSIG(status) if os.WIFSIGNALED(status) else os.WEXITSTATUS(status)
    if code < 128:  # it quit by itself
        mark(working, False)
    sys.exit(code)


if __name__ == "__main__":
    main()
EOF
chmod 755 /usr/local/bin/spot-term
# The status line shows the whole session name, and the pane title only
# when a harness set one (it defaults to the host name). The terminal tab
# shows that title too, as it would locally, and the session name until the
# harness sets one.
cat > /etc/tmux.conf <<'EOF'
set -g allow-passthrough on
# Keys reach the harness as typed on the Mac: modified keys without a
# classic encoding (Shift+Enter, Ctrl+Enter) go through as CSI u instead of
# being dropped, and Escape is not held back half a second.
set -s extended-keys always
set -as terminal-features 'xterm*:extkeys'
set -s escape-time 10
# Ctrl-] instead of Ctrl-b, which Claude Code uses (background a command).
# More harnesses open as terminal splits and tabs on the Mac, not as tmux
# windows, so the prefix is rarely needed: Ctrl-] d detaches.
set -g prefix C-]
unbind-key C-b
bind-key C-] send-prefix
# Mouse mode lets the wheel scroll the pane's history: without it the
# terminal turns the wheel into arrow keys, which harnesses read as their
# input history.
set -g mouse on
# A click on a wrapped web link opens it on the Mac, unless the program
# handles the mouse itself.
bind-key -T root MouseUp1Pane if-shell -F -t = '#{mouse_any_flag}' { send-keys -M } { run-shell -b -t = '/usr/local/bin/spot-click #{pane_id} #{mouse_x} #{mouse_y}' }
bind-key -T copy-mode MouseUp1Pane run-shell -b -t = '/usr/local/bin/spot-click #{pane_id} #{mouse_x} #{mouse_y}'
bind-key -T copy-mode-vi MouseUp1Pane run-shell -b -t = '/usr/local/bin/spot-click #{pane_id} #{mouse_x} #{mouse_y}'
set -g history-limit 50000
set -g set-titles on
set -g set-titles-string '#{?#{==:#{pane_title},#{host}},#S,#T}'
set -g status-left-length 40
set -g status-right-length 60
set -g status-right '#{?#{==:#{pane_title},#{host}},,"#{=40:pane_title}" }%H:%M'
EOF
rm -f /etc/tmux-spot-menu.conf

# spot-harness runs a harness next to the session's own (helpers.go), with
# the flags spot launches it with (yoloMode in session.go).
cat > /usr/local/bin/spot-harness <<'EOF'
#!/bin/bash -l
# spot-harness claude|codex|agy|opencode|shell [ARGS...]: runs the harness
# without permission prompts (the VM is the sandbox), or a shell.
h=${1:?usage: spot-harness claude|codex|agy|opencode|shell [args...]}
shift
case $h in
claude | agy) set -- "$h" --dangerously-skip-permissions "$@" ;;
opencode) set -- opencode --standalone --dangerously-skip-permissions "$@" ;;
codex) set -- codex --dangerously-bypass-approvals-and-sandbox "$@" ;;
shell) set -- bash -l "$@" ;;
*) echo "spot-harness: unknown harness $h" >&2; exit 2 ;;
esac
exec spot-term "$@"
EOF
chmod 755 /usr/local/bin/spot-harness

# The conversation each harness has open, so that it comes back to it after
# the VM stopped (resumeSession in session.go). None of what it reads is a
# documented interface.
cat > /usr/local/bin/spot-conversations <<'EOF'
#!/usr/bin/python3
# spot-conversations: records the ID of the conversation open in each tmux
# session of spot in /data/work/<repo>/.spot/conversations/<tmux session>.
# A session whose conversation is not known (yet) keeps its last record.
import json, os, re, subprocess

UUID = r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"


def read(path):
    try:
        with open(path, errors="replace") as f:
            return f.read()
    except OSError:
        return ""


def processes():
    """Names and children of all processes, by pid."""
    names, children = {}, {}
    for pid in filter(str.isdigit, os.listdir("/proc")):
        m = re.fullmatch(r"\d+ \((.*)\) \S (\d+) .*", read(f"/proc/{pid}/stat"), re.S)
        if m:
            names[pid] = m[1]
            children.setdefault(m[2], []).append(pid)
    return names, children


def find(pid, name, names, children):
    """The process called name closest to pid: a harness may run others, or
    itself, for its subagents."""
    level = [pid]
    while level:
        for p in level:
            if names.get(p) == name:
                return p
        level = [c for p in level for c in children.get(p, [])]
    return None


def open_files(pid):
    files = []
    try:
        for fd in os.listdir(f"/proc/{pid}/fd"):
            try:
                files.append(os.readlink(f"/proc/{pid}/fd/{fd}"))
            except OSError:
                pass
    except OSError:
        pass
    return files


def claude(pid, files):
    try:
        return json.loads(read(os.path.expanduser(f"~/.claude/sessions/{pid}.json")))["sessionId"]
    except (ValueError, KeyError, TypeError):
        return ""


def codex(pid, files):
    # Subagents have rollouts of their own, whose source is an object.
    found = []
    for path in files:
        m = re.search(rf"/rollout-[^/]*-({UUID})\.jsonl$", path)
        if not m:
            continue
        try:
            with open(path) as f:
                if isinstance(json.loads(f.readline())["payload"]["source"], str):
                    found.append(m[1])
        except (OSError, ValueError, KeyError, TypeError):
            pass
    return max(found, default="")  # version 7 UUIDs sort by time


def agy(pid, files):
    for path in files:
        m = re.search(rf"/presence/({UUID})\.lock$", path)
        if m:
            return m[1]
    return ""


def main():
    r = subprocess.run(["tmux", "list-panes", "-a", "-F", "#{session_name} #{pane_id} #{pane_pid}"], capture_output=True, text=True)
    # The harness runs in the session's first pane.
    panes = {}
    for line in r.stdout.splitlines():
        session, pane, pid = line.rsplit(" ", 2)
        first = (int(pane[1:]), pid)
        panes[session] = min(panes.get(session, first), first)
    names, children = processes()
    for session, (_, pid) in panes.items():
        env = dict(v.split("=", 1) for v in read(f"/proc/{pid}/environ").split("\0") if "=" in v)
        repo, name = env.get("SPOT_REPO"), env.get("SPOT_HARNESS")
        lookup = {"claude": claude, "codex": codex, "agy": agy}.get(name)
        harness = repo and lookup and find(pid, name, names, children)
        cid = harness and lookup(harness, open_files(harness))
        if not cid or not re.fullmatch(UUID, cid):
            continue
        path = f"/data/work/{repo}/.spot/conversations/{session}"
        if read(path).strip() == cid:
            continue
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path + ".tmp", "w") as f:
            f.write(cid + "\n")
        os.replace(path + ".tmp", path)


if __name__ == "__main__":
    main()
EOF
chmod 755 /usr/local/bin/spot-conversations

cat > /usr/local/bin/spot-info <<'EOF'
#!/usr/bin/python3
# spot-info [REPO]: this spot session (from the SPOT_* environment) and the
# sessions of the repository on this VM, earlier ones included, with the
# harness conversation IDs and transcripts that find their work again.
import glob, json, os, sys, time

env = {k: v for k, v in os.environ.items() if k.startswith("SPOT_")}
repo = sys.argv[1] if len(sys.argv) > 1 else env.get("SPOT_REPO", "")
home = os.path.expanduser("~")


def conversations(harness, worktree, sid):
    """Conversation IDs and transcript paths of a session's harness."""
    out = []
    if harness == "claude" and sid:
        out += glob.glob(f"{home}/.claude/projects/*/{sid}.jsonl") or [f"claude --resume {sid}"]
    elif harness == "opencode" and sid:
        out.append(f"opencode --session {sid}")
    elif harness == "codex":
        for f in sorted(glob.glob(f"{home}/.codex/sessions/*/*/*/rollout-*.jsonl")):
            try:
                with open(f) as fh:
                    meta = json.loads(fh.readline()).get("payload", {})
            except (OSError, ValueError):
                continue
            if meta.get("cwd") == worktree:
                out.append(f"{meta.get('id', '?')} {f}")
    elif harness == "agy":
        seen = []
        try:
            with open(f"{home}/.gemini/antigravity-cli/history.jsonl") as fh:
                for line in fh:
                    try:
                        h = json.loads(line)
                    except ValueError:
                        continue
                    c = h.get("conversationId")
                    if h.get("workspace") == worktree and c and c not in seen:
                        seen.append(c)
        except OSError:
            pass
        out += [f"{c} {home}/.gemini/antigravity-cli/conversations/{c}.db" for c in seen]
    return out


if env:
    print("This session")
    for k in sorted(env):
        print(f"  {k}={env[k]}")
if not repo:
    sys.exit(0)
spot = f"/data/work/{repo}/.spot"
sessions = {}
try:
    with open(f"{spot}/history.jsonl") as fh:
        for line in fh:
            try:
                e = json.loads(line)
            except ValueError:
                continue
            s = sessions.setdefault(e.get("session"), {})
            if e.get("event") == "start":
                s.update(e)
            else:
                s["removed"] = e.get("time")
                s["head"] = e.get("head")
except OSError:
    pass
for f in glob.glob(f"{spot}/*.json"):
    name = os.path.basename(f)[:-5]
    try:
        st = json.load(open(f))
    except (OSError, ValueError):
        continue
    s = sessions.setdefault(name, {})
    s.setdefault("session", name)
    s.setdefault("harness", st.get("harness"))
    s.setdefault("id", st.get("id", ""))
    s.setdefault("worktree", f"/data/work/{repo}/{name}")
    s.setdefault("time", time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(os.path.getmtime(f))))
    s["live"] = True
print(f"\nSessions of {repo} on this VM (oldest first)")
for name, s in sorted(sessions.items(), key=lambda kv: kv[1].get("time", "")):
    state = "live" if s.get("live") else f"removed {s.get('removed', '')}, last commit {s.get('head') or 'none'}"
    print(f"  {name}: {s.get('harness', '?')}, started {s.get('time', '?')}, branch spot/{name}, {state}")
    for c in conversations(s.get("harness"), s.get("worktree", ""), s.get("id", "")):
        print(f"    {c}")
EOF
chmod 755 /usr/local/bin/spot-info

# spot-prune frees what is safe to delete without asking. Most of a full
# disk is what agents built, cloned and downloaded, and only they know what
# is still needed: their hooks tell them when a disk runs low.
cat > /usr/local/bin/spot-disk <<'EOF'
#!/usr/bin/python3
# spot-disk: what takes the space on this VM, for the agent to clean up.
# spot-disk free: runs spot-prune now, which empties old caches.
# spot-disk hook claude|codex|agy: the harnesses' hook before a tool or model
# call; tells the agent when a disk runs low, and not again for a while.
import glob, json, os, re, subprocess, sys, time
from concurrent.futures import ThreadPoolExecutor

DISKS = ("/", "/data")
LOW, CRITICAL = 85, 95
REPEAT = {LOW: 30 * 60, CRITICAL: 5 * 60}
STATE = "/run/spot/disk"
WORK = "/data/work"
CACHE = "/data/cache"
TMP = "/tmp"
SPOT_CACHES = {"go-build", "golangci-lint", "gomod", "gopath", "npm"}


def usage(disk):
    """Used percent and free GB."""
    out = subprocess.run(["df", "--output=pcent,avail", disk], capture_output=True, text=True).stdout
    percent, avail = out.splitlines()[-1].split()
    return int(percent.rstrip("%")), int(avail) >> 20


def notice(conversation):
    """The message for this conversation, or nothing."""
    (used, free), disk = max((usage(d), d) for d in DISKS)
    if used < LOW or not re.fullmatch(r"[A-Za-z0-9_-]{1,100}", conversation):
        return ""
    level = CRITICAL if used >= CRITICAL else LOW
    path = f"{STATE}/{conversation}"
    try:
        with open(path) as f:
            told = int(f.read())
        if level <= told and time.time() - os.path.getmtime(path) < REPEAT[level]:
            return ""
    except (OSError, ValueError):
        pass
    os.makedirs(STATE, exist_ok=True)
    with open(path, "w") as f:
        f.write(str(level))
    run = "Stop what you are doing and run" if level == CRITICAL else "Run"
    return (f"spot: the disk {disk} of this VM is {used}% full ({free}G free). When it is full, builds fail and the coding agents "
            f"on this VM crash. {run} `spot-disk` now: it lists what takes the space. Delete what you created and no longer need, "
            "and generated files in your own worktree that can be made again (build outputs, test binaries, logs), whoever made them. "
            "Then go on with your task, and tell the user in your answer what you deleted and which large files you left.")


def hook(harness):
    event = json.load(sys.stdin)
    text = notice(event.get("conversationId" if harness == "agy" else "session_id") or "")
    if harness == "agy":
        print(json.dumps({"injectSteps": [{"systemMessage": {"systemMessage": text}}]} if text else {}))
    elif text:
        print(json.dumps({"hookSpecificOutput": {"hookEventName": event["hook_event_name"], "additionalContext": text}}))


def sizes(args):
    """du's (MB, path), largest first; what it found within a minute."""
    try:
        out = subprocess.run(["du", "-xm", *args], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=60).stdout
    except subprocess.TimeoutExpired as e:
        out = e.stdout or b""
    rows = [line.split("\t", 1) for line in out.decode("utf-8", "replace").splitlines() if "\t" in line]
    return sorted(((int(mb), path) for mb, path in rows), reverse=True)


def show(title, rows, skip=()):
    rows = [(mb, p) for mb, p in rows if mb >= 50 and p not in skip][:12]
    if not rows:
        return
    print(f"\n{title}")
    for mb, path in rows:
        try:
            days = int((time.time() - os.path.getmtime(path)) / 86400)
        except OSError:
            continue
        print(f"  {mb / 1024:6.1f}G  {'changed today' if days < 1 else f'unchanged for {days}d'}  {path}")


def report():
    for d in DISKS:
        used, free = usage(d)
        print(f"{d}: {used}% used, {free}G free")
    m = re.match(re.escape(WORK) + r"/([^/]+)/([^/]+)", os.getcwd())
    repo = os.environ.get("SPOT_REPO") or (m[1] if m else "")
    worktree = os.environ.get("SPOT_WORKTREE") or (m[0] if m else "")
    beside = []
    if repo:
        # Sessions have a state file; spot-gc looks after them and spot run's.
        sessions = {os.path.basename(f)[:-5] for f in glob.glob(f"{WORK}/{repo}/.spot/*.json")}
        beside = [p for p in glob.glob(f"{WORK}/{repo}/*") if os.path.basename(p) not in sessions
                  and not re.match(r"run-[0-9a-f]{8}", os.path.basename(p))]
    caches = [p for p in glob.glob(f"{CACHE}/*") if os.path.basename(p) not in SPOT_CACHES]
    jobs = {"tree": ["-d2", worktree] if worktree else None, "tmp": ["-d1", TMP],
            "beside": ["-s", *beside] if beside else None, "caches": ["-s", *caches] if caches else None}
    with ThreadPoolExecutor() as pool:
        found = {k: pool.submit(sizes, a) for k, a in jobs.items() if a}
    found = {k: f.result() for k, f in found.items()}
    show("Your worktree (generated files can go, whoever made them; never uncommitted work)", found.get("tree", []), {worktree})
    show("Shared temporary files", found["tmp"], {TMP})
    show("Next to the sessions of this repository, made by agents and cleaned up by nobody else", found.get("beside", []))
    show("In the shared cache folder, made by agents", found.get("caches", []))
    try:
        docker = subprocess.run(["docker", "system", "df"], capture_output=True, text=True, timeout=30).stdout
        if docker:
            print("\nDocker\n" + "".join(f"  {line}\n" for line in docker.splitlines()), end="")
    except subprocess.TimeoutExpired:
        pass
    print("""
Delete what you (or your subagents) created and no longer need: build outputs, test binaries, logs, dumps, downloads,
clones, extra worktrees (`git worktree remove`), and your own Docker containers, images and volumes.
In your own worktree, also delete generated files that can be made again, whoever made them, unless the user asked to keep them.
Leave everything else, even when it looks old: name it and its size to the user in your answer.
`spot-disk free` empties old build caches and other leftovers that are safe to delete.""")


def free():
    subprocess.run(["sudo", "systemctl", "start", "spot-prune.service"], check=True)
    for d in DISKS:
        used, left = usage(d)
        print(f"{d}: {used}% used, {left}G free")


def main():
    args = sys.argv[1:]
    if not args:
        report()
    elif args == ["free"]:
        free()
    elif len(args) == 2 and args[0] == "hook" and args[1] in ("claude", "codex", "agy"):
        hook(args[1])
    else:
        sys.exit("usage: spot-disk [free]")


if __name__ == "__main__":
    main()
EOF
chmod 755 /usr/local/bin/spot-disk
# Codex runs hooks from here without asking the user to trust them.
mkdir -p /etc/codex
cat > /etc/codex/requirements.toml <<'EOF'
[[hooks.PreToolUse]]
matcher = "*"

[[hooks.PreToolUse.hooks]]
type = "command"
command = "/usr/local/bin/spot-disk hook codex"
timeout = 10
EOF

cat > /usr/local/bin/spot-send <<'EOF'
#!/bin/bash
# spot-send PATH...: copy files to the user's Mac. Each file, or folder as a
# zip, goes to the session's outbox; the attached terminal downloads it to
# ~/Downloads/spot/<repo>/<session>/ and removes it here.
set -euo pipefail
[ -n "${SPOT_OUTBOX:-}" ] || { echo "spot-send: run it inside a spot session (SPOT_OUTBOX is unset)" >&2; exit 2; }
[ $# -gt 0 ] || { echo "usage: spot-send PATH..." >&2; exit 2; }
mkdir -p "$SPOT_OUTBOX"
for p in "$@"; do
  p=${p%/}
  name=$(basename -- "$p")
  tmp="$SPOT_OUTBOX/.$name.$$"
  if [ -d "$p" ]; then
    name="$name.zip"
    (cd -- "$(dirname -- "$p")" && python3 -m zipfile -c "$tmp" "$(basename -- "$p")")
  elif [ -f "$p" ]; then
    cp -- "$p" "$tmp"
  else
    echo "spot-send: $p is not a file or folder" >&2; exit 1
  fi
  mv -- "$tmp" "$SPOT_OUTBOX/$name"
  echo "spot-send: $name goes to ~/Downloads/spot/$SPOT_REPO/$SPOT_SESSION/ on the Mac (now if a terminal is attached, else at the next attach)"
done
EOF
chmod 755 /usr/local/bin/spot-send

cat > /usr/local/bin/spot-exec <<'EOF'
#!/bin/bash
# spot-exec DIR CMD...: run CMD in DIR with the spot environment, marked as a
# job so the idle watchdog keeps the VM up while it runs.
dir=$1; shift
echo "$dir" > "/run/spot/jobs/$$"
trap 'rm -f /run/spot/jobs/$$' EXIT
cd "$dir" || exit 1
# After cd: the profile finds the repository's secrets by the directory.
source /etc/profile.d/spot.sh
run() { if [ $# -eq 1 ]; then bash -c "$1"; else "$@"; fi; }
[ -t 0 ] && { run "$@"; exit; }
# Without a terminal, a dropped connection sends no hangup: the command runs
# in its own process group, which is killed once this script's parent (the
# SSH session) is gone.
parent=$PPID
set -m
run "$@" <&0 &
pid=$!
set +m
# The watcher holds neither the caller's pipes nor spot-run's slot lock.
( while sleep 2; do
    [ "$(ps -o ppid= -p $$ | tr -d ' ')" = "$parent" ] && continue
    kill -TERM -- "-$pid" 2>/dev/null; sleep 10; kill -KILL -- "-$pid" 2>/dev/null; exit
  done ) </dev/null >/dev/null 2>&1 9>&- &
watcher=$!
wait "$pid"; rc=$?
kill "$watcher" 2>/dev/null
exit $rc
EOF
chmod 755 /usr/local/bin/spot-exec

cat > /usr/local/bin/spot-run <<'EOF'
#!/bin/bash
# spot-run MIRROR BASE COMMIT INCLUDES REL CMD...: runs CMD for spot run.
# Claims the first free worktree slot of the checkout (BASE, BASE-2 ...
# BASE-8) with flock and holds it until CMD ends, so overlapping runs never
# share a worktree. Checks COMMIT out there, unpacks INCLUDES (a tar file,
# or empty) and runs CMD in the subdirectory REL.
set -euo pipefail
m=$1 base=$2 commit=$3 inc=$4 rel=$5; shift 5
mkdir -p "$(dirname "$base")"
w=""
for n in "" -2 -3 -4 -5 -6 -7 -8; do
  exec 9>"$base$n.lock"
  if flock -n 9; then w=$base$n; break; fi
done
[ -n "$w" ] || { echo "spot: all run worktrees of this checkout are busy" >&2; exit 75; }
# Files the previous run's includes added go first: a file removed on the Mac
# must not linger in the slot. Tracked ones come back with the checkout.
# Only paths that still resolve inside the slot: a job may have replaced a
# directory with a symlink.
if [ -d "$w" ] && [ -f "$w.includes" ]; then
  root=$(realpath "$w")
  while IFS= read -r f; do
    p=$(realpath -ms -- "$w/$f"); dir=$(realpath -m -- "$(dirname "$p")")
    case "$dir/" in "$root"/*) [ -d "$p" ] || rm -f -- "$p";; esac
  done < "$w.includes"
elif [ -d "$w" ]; then
  # A slot from before the manifest: its ignored files are unknown.
  git -C "$w" clean -ffdxq
fi
rm -f "$w.includes"
if [ -d "$w" ]; then
  touch "$w"
  git -C "$w" checkout -q --force --detach "$commit"
  git -C "$w" clean -fdq
else
  git -C "$m" worktree add -q --detach "$w" "$commit"
fi
[ "$(git -C "$w" rev-parse HEAD)" = "$commit" ]
if [ -f "$w/.gitmodules" ]; then
  git -C "$w" submodule update -q --init --recursive --force ||
    { echo "spot: cannot check out the submodules on the VM" >&2; exit 1; }
  git -C "$w" submodule foreach -q --recursive 'git clean -ffdq'
fi
if [ -n "$inc" ]; then tar -t -f "$inc" > "$w.includes"; tar -x -C "$w" -f "$inc"; rm -f "$inc"; fi
exec /usr/local/bin/spot-exec "$w/$rel" "$@"
EOF
chmod 755 /usr/local/bin/spot-run

cat > /usr/local/bin/spot-idle <<'EOF'
#!/bin/bash
# Powers the VM off (the instance becomes TERMINATED, disks stay) after
# spot-idle-minutes without activity. Activity: a running spot-exec job, a
# harness reporting that it works, other tmux output, keystrokes, or load
# above 1.5.
md() { curl -fsS -H 'Metadata-Flavor: Google' "http://metadata.google.internal/computeMetadata/v1/$1" 2>/dev/null; }
log() { echo "$(date -Is) $*" >> /data/spot-idle.log; }
# Every minute, and so also right before an idle stop.
sudo -u spot -H /usr/local/bin/spot-conversations
idle=$(md instance/attributes/spot-idle-minutes); idle=${idle:-20}
maxh=$(md instance/attributes/spot-max-hours); maxh=${maxh:-24}
now=$(date +%s)
up=$(cut -d. -f1 /proc/uptime)
# The cua-driver link points at a socket a terminal forwards; when that
# transport died, it moves to another live one, or goes.
live() { timeout 2 python3 -c 'import socket,sys; socket.socket(socket.AF_UNIX).connect(sys.argv[1])' "$1" 2>/dev/null; }
if [ -L /run/spot/cua-driver.sock ] && ! live /run/spot/cua-driver.sock; then
  rm -f /run/spot/cua-driver.sock
  for s in /run/spot/cua-*.sock; do
    [ -S "$s" ] && live "$s" && { sudo -u spot ln -sfn "$s" /run/spot/cua-driver.sock; break; }
  done
fi
if [ -n "$(md project/attributes/spot-budget-exceeded)" ]; then
  log "budget exceeded, powering off"; systemctl poweroff; exit
fi
# A disk can fill up between the hourly runs of spot-prune.
for d in / /data; do
  use=$(df --output=pcent "$d" | tail -1 | tr -dc 0-9)
  if [ "$use" -ge 90 ] && [ -z "$(find /run/spot/last-prune -mmin -10 2>/dev/null)" ]; then
    log "$d at ${use}%, cleaning up"; systemctl start --no-block spot-prune.service; break
  fi
done
reason=""
for f in /run/spot/jobs/*; do
  [ -e "$f" ] && kill -0 "${f##*/}" 2>/dev/null && reason="job ${f##*/}" && break
  [ -e "$f" ] && rm -f "$f"
done
# Timestamps only move forward: a detaching client or a late tick must not
# make the VM look idle for longer than it was.
newest() { sort -n | tail -1; }
keep_max() { v=$(printf '%s\n%s\n' "$(cat "$1" 2>/dev/null)" "$2" | grep . | newest); [ -n "$v" ] && echo "$v" > "$1"; }
# Last keystroke from any attached terminal, remembered across detaches.
keep_max /run/spot/last-key "$(sudo -u spot tmux list-clients -F '#{client_activity} #{client_created}' 2>/dev/null | awk '$1 > $2 {print $1}' | newest)"
# A spot command from the Mac or a spot run job counts as someone being there.
keep_max /run/spot/last-key "$(cat /run/spot/presence 2>/dev/null)"
keep_max /run/spot/last-key "$(stat -c %Y /run/spot/jobs/* 2>/dev/null | newest)"
last_key=$(cat /run/spot/last-key 2>/dev/null || echo $((now - up)))
# A spot command from the Mac and the start or end of a spot run job count
# as activity too (the jobs directory changes with each).
keep_max /run/spot/last-active "$(cat /run/spot/presence 2>/dev/null)"
keep_max /run/spot/last-active "$(stat -c %Y /run/spot/jobs 2>/dev/null)"
# A harness that reports its state (see spot-term) is active while working.
# Its screen output does not count: it redraws even while it waits.
agents=" "
for f in /run/spot/agents/*; do
  [ -f "$f" ] || continue
  p=${f##*/}
  if ! sudo -u spot tmux display-message -p -t "%$p" '' >/dev/null 2>&1; then rm -f "$f"; continue; fi
  agents="$agents%$p "
  [ -z "$reason" ] && [ "$(cat "$f")" = working ] && reason="agent in pane %$p working"
done
# Other panes' output and any input count as activity at the time it happened.
keep_max /run/spot/last-active "$({ sudo -u spot tmux list-panes -a -F '#{pane_id} #{window_activity}' | while read -r p t; do
  case "$agents" in *" $p "*) ;; *) echo "$t";; esac; done; sudo -u spot tmux list-clients -F '#{client_activity}'; } 2>/dev/null | newest)"
load=$(cut -d' ' -f1 /proc/loadavg)
[ -z "$reason" ] && awk "BEGIN{exit !($load > 1.5)}" && reason="load $load"
# Safety net against anything that fakes activity forever: unattended work
# may run for spot-max-hours after the last keystroke.
if [ $((now - last_key)) -gt $((maxh * 3600)) ]; then
  log "no keystroke for ${maxh}h, powering off"; systemctl poweroff; exit
fi
[ -n "$reason" ] && echo "$now" > /run/spot/last-active
last=$(cat /run/spot/last-active 2>/dev/null || echo "$now")
if [ $((now - last)) -ge $((idle * 60)) ]; then
  log "idle ${idle}m, cleaning up and powering off"
  /usr/local/bin/spot-prune idle
  # A job may have started while pruning.
  for f in /run/spot/jobs/*; do
    [ -e "$f" ] && kill -0 "${f##*/}" 2>/dev/null && { log "job started while pruning, staying up"; exit; }
  done
  rm -f /run/spot/ready
  systemctl poweroff
fi
EOF
chmod 755 /usr/local/bin/spot-idle

cat > /etc/systemd/system/spot-idle.service <<'EOF'
[Unit]
Description=spot idle watchdog
[Service]
Type=oneshot
ExecStart=/usr/local/bin/spot-idle
EOF
cat > /etc/systemd/system/spot-idle.timer <<'EOF'
[Unit]
Description=spot idle watchdog
[Timer]
OnBootSec=2min
OnUnitActiveSec=1min
[Install]
WantedBy=timers.target
EOF

# Garbage-collects worktrees nobody will come back to. A session is removed
# when its harness is not running and it holds nothing: no uncommitted
# changes and no commits beyond its base. That applies right away when the
# harness exited (the terminal closed before spot could clean up) and after
# 7 days after spot-gc first saw the session stopped. Sessions with work stay until `spot attach`
# fetches it or `spot rm` discards it. `spot run` worktrees unused for 14 days
# are removed.
cat > /usr/local/bin/spot-gc <<'EOF'
#!/bin/bash
log() { logger -t spot-gc "$*"; }
# due: the harness exited (or the finish that claimed its exit died), or the
# session has been stopped for 7 days. A terminal finishing it now wins.
due() {
  [ -e "$spotdir/$name.finishing" ] && [ -z "$(find "$spotdir/$name.finishing" -mmin +10)" ] && return 1
  [ -e "$spotdir/$name.exit" ] || [ -e "$spotdir/$name.finishing" ] ||
    [ -n "$(find "$spotdir/$name.stopped" -mtime +7 2>/dev/null)" ]
}
# alive: the session's harness, or one next to it (<t>~<harness>-<n>), runs.
alive() { tmux ls -F '#{session_name}' 2>/dev/null | grep -qE "^$t(~|\$)"; }
for state in /data/work/*/.spot/*.json; do
  [ -e "$state" ] || continue
  spotdir=$(dirname "$state"); repodir=$(dirname "$spotdir"); repo=$(basename "$repodir")
  name=$(basename "$state" .json); w="$repodir/$name"; m="/data/git/$repo.git"
  t=$(printf %s "$repo-$name" | tr -c 'A-Za-z0-9_-' _)
  if alive; then rm -f "$spotdir/$name.stopped"; continue; fi
  [ -e "$spotdir/$name.stopped" ] || touch "$spotdir/$name.stopped"
  due || continue
  base=$(jq -r .base "$state") || continue
  # Keep anything that holds work: commits on the branch or in the worktree,
  # or changes; a failing git command counts as work.
  keep=""
  for br in "spot/$name" "spot/$name-head"; do
    if b=$(git -C "$m" rev-parse -q --verify "refs/heads/$br"); then
      n=$(git -C "$m" rev-list --count "$base..$b") && [ "$n" = 0 ] || keep=1
    fi
  done
  [ -z "$keep" ] || continue
  # The session may have been resumed during the checks.
  alive && continue
  due || continue
  if [ -d "$w" ]; then
    st=$(git -C "$w" status --porcelain --untracked-files=all) && [ -z "$st" ] || continue
    n=$(git -C "$w" rev-list --count "$base..HEAD") && [ "$n" = 0 ] || continue
    git -C "$m" worktree remove "$w" || continue
  fi
  for br in "spot/$name" "spot/$name-head"; do
    if git -C "$m" rev-parse -q --verify "refs/heads/$br" >/dev/null; then git -C "$m" branch -q -D "$br" || continue 2; fi
  done
  printf '{"event":"removed","time":"%s","session":"%s","by":"spot-gc"}\n' "$(date -u +%FT%TZ)" "$name" >> "$spotdir/history.jsonl"
  rm -f "$state" "$spotdir/$name".{exit,finishing,stopped}
  rm -rf "$spotdir/uploads/$name" "$spotdir/outbox/$name" "$spotdir/conversations/$t" "$spotdir/conversations/$t.working" "$spotdir/conversations/$t~"*
  log "removed empty session $repo/$name"
done
# Only spot run's own slots, and only while no run holds the slot's lock.
find /data/work -mindepth 2 -maxdepth 2 -type d -regextype posix-extended -regex '.*/run-[0-9a-f]{8}(-[2-8])?' -mtime +14 -print0 2>/dev/null |
while IFS= read -r -d '' w; do
  repo=$(basename "$(dirname "$w")"); key=${w##*/run-}; key=${key%%-*}
  flock -n "$w.lock" git -C "/data/git/$repo.git" worktree remove --force "$w" || continue
  rm -f "$w.lock"
  ls -d "/data/work/$repo/run-$key" "/data/work/$repo/run-$key"-? >/dev/null 2>&1 ||
    git -C "/data/git/$repo.git" update-ref -d "refs/spot/run/$key" 2>/dev/null
  log "removed unused $w"
done
for m in /data/git/*.git; do [ -d "$m" ] && git -C "$m" worktree prune; done
EOF
chmod 755 /usr/local/bin/spot-gc

# spot-prune [idle]: bounds what the disks keep. Hourly, before every idle
# power-off, and when spot-idle finds a disk 90% full, it removes empty
# sessions (spot-gc), Go build and lint cache entries and Docker images
# unused for 3 days, and the work directories killed go commands left in
# /tmp; the module and npm caches stay warm. Above 80% use of /data it drops
# older cache entries, and above 90% the whole build caches and all unused
# Docker data.
cat > /usr/local/bin/spot-prune <<'EOF'
#!/bin/bash
touch /run/spot/last-prune
use() { df --output=pcent "$1" 2>/dev/null | tail -1 | cut -d% -f1 | tr -dc 0-9; }
log() { echo "$(date -Is) $*" >> /data/spot-idle.log; }
sudo -u spot -H /usr/local/bin/spot-gc
caches=(/data/cache/go-build /data/cache/golangci-lint)
find "${caches[@]}" -type f -atime +3 -delete 2>/dev/null
# A go command removes its work directory when it ends, unless it is killed.
for d in /tmp/go-build*; do
  [ -n "$(find "$d" -maxdepth 0 -type d -mmin +120 2>/dev/null)" ] || continue
  readlink /proc/[0-9]*/exe /proc/[0-9]*/cwd 2>/dev/null | grep -qF "$d/" && continue
  rm -rf "$d"
done
docker image prune -af --filter until=72h >/dev/null 2>&1
docker builder prune -af --filter until=72h >/dev/null 2>&1
before=$(use /data)
[ "${before:-0}" -ge 80 ] || exit 0
# Go renews the time of an entry it uses once that is an hour old, so a
# running build needs none that is older than two.
for age in 1440 360 120; do
  [ "$(use /data)" -ge 80 ] || break
  find "${caches[@]}" -type f -mmin "+$age" -delete 2>/dev/null
done
log "/data at ${before}%, dropped old build cache entries, now $(use /data)%"
[ "$(use /data)" -ge 90 ] || exit 0
# Never under a running build: it would lose cache entries it is writing.
for f in /run/spot/jobs/*; do [ -e "$f" ] && kill -0 "${f##*/}" 2>/dev/null && exit 0; done
rm -rf /data/cache/go-build/* /data/cache/golangci-lint/*
docker system prune -af >/dev/null 2>&1
log "emptied the build caches, /data now $(use /data)%"
EOF
chmod 755 /usr/local/bin/spot-prune
cat > /etc/systemd/system/spot-prune.service <<'EOF'
[Unit]
Description=spot cache prune and session gc
[Service]
Type=oneshot
ExecStart=/usr/local/bin/spot-prune
EOF
cat > /etc/systemd/system/spot-prune.timer <<'EOF'
[Unit]
Description=spot cache prune and session gc
[Timer]
OnBootSec=10min
OnUnitActiveSec=1h
[Install]
WantedBy=timers.target
EOF

systemctl daemon-reload
# Idle time starts now, not before the first-boot install.
date +%s > /run/spot/last-active
systemctl enable --now spot-idle.timer spot-prune.timer
systemctl stop spot-boot-deadline.timer 2>/dev/null || true
touch /run/spot/ready
echo "spot ready $(date -Is)"
