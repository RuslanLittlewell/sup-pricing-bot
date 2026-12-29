#!/bin/sh
set -eu

# The host key lives in a volume: the phone only trusts the key it was set up with.
if [ ! -f /keys/ssh_host_ed25519_key ]; then
    ssh-keygen -q -t ed25519 -N '' -f /keys/ssh_host_ed25519_key
fi

# Just the base64 part of the public key, since .env.production can't hold spaces.
if [ -n "${PHONE_PROXY_PUBKEY:-}" ]; then
    echo "ssh-ed25519 ${PHONE_PROXY_PUBKEY}" >/etc/ssh/phone_authorized_keys
else
    echo "PHONE_PROXY_PUBKEY is not set: no phone can connect" >&2
    : >/etc/ssh/phone_authorized_keys
fi

exec /usr/sbin/sshd -D -e
