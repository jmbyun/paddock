#!/bin/sh
set -eu

BASE_URL=${PADDOCK_INSTALL_BASE_URL:-https://paddock.byun.me}
BIN_DIR=${PADDOCK_BIN_DIR:-"$HOME/.local/bin"}
BIN_PATH="$BIN_DIR/paddock"

say() { printf '%s\n' "paddock: $*"; }
fail() { say "$*" >&2; exit 1; }
command_exists() { command -v "$1" >/dev/null 2>&1; }

detect_target() {
  kernel=$(uname -s)
  machine=$(uname -m)
  case "$kernel" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) fail "unsupported operating system: $kernel" ;;
  esac
  case "$machine" in
    x86_64|amd64) arch=amd64 ;;
    arm64|aarch64) arch=arm64 ;;
    *) fail "unsupported architecture: $machine" ;;
  esac
  target="paddock-$os-$arch"
}

stop_service() {
  case "$(uname -s)" in
    Linux)
      if command_exists systemctl; then
        systemctl --user disable --now paddock.service >/dev/null 2>&1 || true
      fi
      ;;
    Darwin)
      launchctl bootout "gui/$(id -u)/me.byun.paddock" >/dev/null 2>&1 || true
      ;;
  esac
}

uninstall() {
  stop_service
  rm -f "$HOME/.config/systemd/user/paddock.service"
  rm -f "$HOME/Library/LaunchAgents/me.byun.paddock.plist"
  rm -f "$BIN_PATH"
  if command_exists systemctl; then systemctl --user daemon-reload >/dev/null 2>&1 || true; fi
  say "uninstalled"
}

install_linux_service() {
  command_exists systemctl || fail "systemd user services are required on Linux"
  service_dir="$HOME/.config/systemd/user"
  mkdir -p "$service_dir"
  cat >"$service_dir/paddock.service" <<EOF
[Unit]
Description=paddock ACP Engine

[Service]
ExecStart=$BIN_PATH daemon
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
EOF
  systemctl --user daemon-reload
  systemctl --user enable --now paddock.service
}

xml_escape() {
  printf '%s' "$1" | sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g; s/"/\&quot;/g'
}

install_macos_service() {
  agent_dir="$HOME/Library/LaunchAgents"
  log_dir="$HOME/Library/Logs"
  mkdir -p "$agent_dir" "$log_dir"
  plist="$agent_dir/me.byun.paddock.plist"
  escaped_bin=$(xml_escape "$BIN_PATH")
  escaped_log=$(xml_escape "$log_dir/paddock.log")
  cat >"$plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>me.byun.paddock</string>
  <key>ProgramArguments</key><array><string>$escaped_bin</string><string>daemon</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>StandardOutPath</key><string>$escaped_log</string>
  <key>StandardErrorPath</key><string>$escaped_log</string>
</dict></plist>
EOF
  launchctl bootout "gui/$(id -u)/me.byun.paddock" >/dev/null 2>&1 || true
  launchctl bootstrap "gui/$(id -u)" "$plist"
}

if [ "${1:-}" = "--uninstall" ]; then uninstall; exit 0; fi

detect_target
command_exists curl || fail "curl is required"
command_exists sha256sum || command_exists shasum || fail "sha256sum or shasum is required"

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/paddock-install.XXXXXX")
trap 'rm -rf "$tmp_dir"' EXIT INT TERM

curl -fsSL "$BASE_URL/downloads/$target" -o "$tmp_dir/paddock"
curl -fsSL "$BASE_URL/downloads/$target.sha256" -o "$tmp_dir/paddock.sha256"
expected=$(awk '{print $1}' "$tmp_dir/paddock.sha256")
if command_exists sha256sum; then
  actual=$(sha256sum "$tmp_dir/paddock" | awk '{print $1}')
else
  actual=$(shasum -a 256 "$tmp_dir/paddock" | awk '{print $1}')
fi
[ "$actual" = "$expected" ] || fail "checksum verification failed"

mkdir -p "$BIN_DIR"
chmod 755 "$tmp_dir/paddock"
mv "$tmp_dir/paddock" "$BIN_PATH"

case "$os" in
  linux) install_linux_service ;;
  darwin) install_macos_service ;;
esac

say "installed $($BIN_PATH version)"
say "binary: $BIN_PATH"
case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) say "add $BIN_DIR to PATH to use the paddock command" ;;
esac

