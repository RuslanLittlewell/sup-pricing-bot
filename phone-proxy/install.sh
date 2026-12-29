#!/data/data/com.termux/files/usr/bin/sh
# Runs in Termux on the phone: installs the proxy, starts it, and makes it start again
# after a reboot. Works in Termux from Google Play, which runs ~/.termux/boot itself, and
# from F-Droid, which needs the Termux:Boot app for that. setup.sh puts this file and its
# neighbours on the phone. Safe to run again to update.
set -eu

src=$(cd "$(dirname "$0")" && pwd)
dir="$HOME/pricebot-phone"
boot="$HOME/.termux/boot"

mkdir -p "$dir" "$boot"
chmod 700 "$dir"
# By command line, not by name: Termux from Google Play starts programs through Android's
# linker, so the process is called linker64.
pkill -f /phone-exit 2>/dev/null || true

# rm first: a running program's file can't be overwritten.
rm -f "$dir/phone-exit"
cp "$src/phone-exit" "$src/phone_key" "$src/config.env" "$dir/"
chmod 700 "$dir/phone-exit"
chmod 600 "$dir/phone_key" "$dir/config.env"

cat >"$boot/pricebot-phone" <<'BOOT'
#!/data/data/com.termux/files/usr/bin/sh
# The wake lock keeps the connection alive while the screen is off.
termux-wake-lock 2>/dev/null || true
cd "$HOME/pricebot-phone" || exit 1
set -a
. ./config.env
set +a
# In the foreground: Termux keeps its service running only while a script it started is.
exec ./phone-exit >log.txt 2>&1
BOOT
chmod 700 "$boot/pricebot-phone"

rm -f "$dir/log.txt"
nohup "$boot/pricebot-phone" >/dev/null 2>&1 &

echo "Connecting..."
for _ in 1 2 3 4 5 6 7 8 9 10; do
    if grep -q ' connected to ' "$dir/log.txt" 2>/dev/null; then
        echo "Done: the phone is connected and the bot can use it."
        exit 0
    fi
    sleep 1
done
echo "Not connected yet. Log:"
cat "$dir/log.txt"
exit 1
