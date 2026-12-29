#!/usr/bin/env bash
# Prepares the phone proxy from this computer. See README.md.
#
#   ./setup.sh keys    create the phone's key and password and add them to .env
#   ./setup.sh bundle  build dist/ for the phone (deploy the server first), and copy it to
#                      the phone if one is connected over USB
#   ./setup.sh ssh     copy the SSH server's installer and this computer's public key to the
#                      phone (SSH_PUBKEY, by default ~/.ssh/id_ed25519.pub)
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"
ENV_FILE=../.env
DIST=dist
VPS_HOST="${VPS_HOST:-84.46.254.178}"
VPS_USER="${VPS_USER:-root}"
PHONE_GATEWAY_PORT="${PHONE_GATEWAY_PORT:-22022}"
# Android apps can read this directory, so no storage permission is needed.
PHONE_DIR=/data/local/tmp/pricebot-phone

env_get() { grep -E "^$1=" "$ENV_FILE" 2>/dev/null | tail -n 1 | cut -d= -f2-; }

keys() {
  mkdir -p "$DIST" && chmod 700 "$DIST"
  if [[ -n "$(env_get PHONE_PROXY_PASSWORD)" && -f "$DIST/phone_key" ]]; then
    echo "The key and password already exist."
    return
  fi
  if [[ -n "$(env_get PHONE_PROXY_PASSWORD)$(env_get PHONE_PROXY_PUBKEY)" || -f "$DIST/phone_key" ]]; then
    echo "Found only a part of the settings. Remove $DIST/phone_key and the PHONE_PROXY_* lines from .env, then run this again." >&2
    exit 1
  fi
  ssh-keygen -q -t ed25519 -N '' -C pricebot-phone -f "$DIST/phone_key"
  # .env may lack a final newline.
  [[ -s "$ENV_FILE" && -n "$(tail -c 1 "$ENV_FILE")" ]] && echo >>"$ENV_FILE"
  {
    echo "PHONE_PROXY_PASSWORD=$(openssl rand -hex 24)"
    echo "PHONE_PROXY_PUBKEY=$(cut -d' ' -f2 "$DIST/phone_key.pub")"
  } >>"$ENV_FILE"
  echo "Added PHONE_PROXY_PASSWORD and PHONE_PROXY_PUBKEY to .env. Next: deploy/deploy.sh, then ./setup.sh bundle."
}

bundle() {
  local password host_key
  password="$(env_get PHONE_PROXY_PASSWORD || true)"
  if [[ -z "$password" || ! -f "$DIST/phone_key" ]]; then
    echo "Run ./setup.sh keys first." >&2
    exit 1
  fi
  # Read over the trusted root connection rather than with ssh-keyscan, which would accept
  # whatever key answers.
  host_key="${GATEWAY_HOST_KEY:-$(ssh "${VPS_USER}@${VPS_HOST}" docker exec pricebot-phone-gateway-1 cat /keys/ssh_host_ed25519_key.pub | cut -d' ' -f1,2)}"

  (cd ../backend && GOOS=android GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o ../phone-proxy/$DIST/phone-exit ./cmd/phone-exit)
  cp install.sh "$DIST/"
  cat >"$DIST/config.env" <<CONFIG
GATEWAY=${VPS_HOST}:${PHONE_GATEWAY_PORT}
GATEWAY_HOST_KEY='${host_key}'
KEY_FILE=phone_key
PROXY_USER=phone
PROXY_PASSWORD=${password}
CONFIG
  chmod 600 "$DIST/config.env"
  echo "Built $DIST/."

  if ! command -v adb >/dev/null || ! adb get-state >/dev/null 2>&1; then
    echo "No phone is connected over USB, so nothing was copied."
    return
  fi
  adb shell "rm -rf $PHONE_DIR && mkdir -p $PHONE_DIR"
  adb push "$DIST/phone-exit" "$DIST/phone_key" "$DIST/config.env" "$DIST/install.sh" "$PHONE_DIR/"
  adb shell "chmod 755 $PHONE_DIR && chmod 644 $PHONE_DIR/*"
  echo "Copied. In Termux on the phone, run:  sh $PHONE_DIR/install.sh"
  echo "Then remove the copy, which includes the key:  adb shell rm -r $PHONE_DIR"
}

ssh_server() {
  local pubkey="${SSH_PUBKEY:-$HOME/.ssh/id_ed25519.pub}"
  ssh-keygen -lf "$pubkey" >/dev/null
  adb shell "rm -rf $PHONE_DIR && mkdir -p $PHONE_DIR"
  adb push install-ssh.sh "$PHONE_DIR/install-ssh.sh"
  adb push "$pubkey" "$PHONE_DIR/owner.pub"
  adb shell "chmod 755 $PHONE_DIR && chmod 644 $PHONE_DIR/*"
  echo "Copied. In Termux on the phone, run:  sh $PHONE_DIR/install-ssh.sh"
}

case "${1:-}" in
  keys) keys ;;
  bundle) bundle ;;
  ssh) ssh_server ;;
  *) sed -n '2,8p' "$(basename "$0")" | sed 's/^# \{0,1\}//'; exit 1 ;;
esac
