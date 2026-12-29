#!/data/data/com.termux/files/usr/bin/sh
# Runs in Termux on the phone: installs an SSH server on port 8022 that accepts only the
# owner's key, and makes it start after a reboot. "setup.sh ssh" puts this file and the key
# on the phone. Safe to run again, for example to add another computer's key.
set -eu

src=$(cd "$(dirname "$0")" && pwd)
boot="$HOME/.termux/boot"
export DEBIAN_FRONTEND=noninteractive

# Upgrade first: a new openssh doesn't start with the older libraries Termux ships with.
# Plain "upgrade" isn't enough, it holds back a new major version of OpenSSL.
apt-get update
apt-get -y -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold full-upgrade
apt-get -y install openssh

mkdir -p "$HOME/.ssh" "$boot"
chmod 700 "$HOME/.ssh"
touch "$HOME/.ssh/authorized_keys"
chmod 600 "$HOME/.ssh/authorized_keys"
grep -qxF "$(cat "$src/owner.pub")" "$HOME/.ssh/authorized_keys" ||
    cat "$src/owner.pub" >>"$HOME/.ssh/authorized_keys"
ssh-keygen -A

cat >"$boot/sshd" <<'BOOT'
#!/data/data/com.termux/files/usr/bin/sh
termux-wake-lock 2>/dev/null || true
# In the foreground: Termux keeps its service running only while a script it started is.
exec /data/data/com.termux/files/usr/bin/sshd -D -e -p 8022 \
    -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no \
    >"$HOME/.ssh/sshd.log" 2>&1
BOOT
chmod 700 "$boot/sshd"

pkill -f 'bin/sshd -D' 2>/dev/null || true
sleep 1
nohup "$boot/sshd" >/dev/null 2>&1 &
sleep 2
if grep -q 'Server listening' "$HOME/.ssh/sshd.log"; then
    echo "Done: SSH is running on port 8022."
else
    echo "SSH did not start. Log:"
    cat "$HOME/.ssh/sshd.log"
    exit 1
fi
