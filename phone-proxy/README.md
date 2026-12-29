# Phone proxy

Turns an Android phone on home Wi-Fi into a residential proxy for the bot. Stores that
block data-center addresses see a request from an ordinary home connection.

```
bot containers -> phone-gateway:1080 -> SSH tunnel -> phone-exit on the phone -> store
```

The phone connects to the server, so nothing has to be opened on the home router. The
`phone-gateway` container accepts only the phone's key, and all that key can do is
publish the proxy, and the phone's own SSH server, inside the Compose network. The
program on the phone (`backend/cmd/phone-exit`) refuses private addresses, so a link
sent to the bot can't reach devices on the home Wi-Fi.

The worker checks the phone every 3 minutes. While it is offline, the bot works as it does
without a residential proxy.

## Setup

1. On the computer: `./setup.sh keys`, then `../deploy/deploy.sh`.
2. On the phone, install **Termux** from Google Play and open it once. It starts the proxy
   after a reboot by itself. Termux from F-Droid also works, but needs the separate
   **Termux:Boot** app from F-Droid for that; the two sources can't be mixed.
3. In Android settings, set Termux's battery usage to "Unrestricted" and, if the phone has
   such a setting (OPPO, Xiaomi and others), allow it to auto-launch. Otherwise Android
   stops it in the background or doesn't start it after a reboot.
4. Turn on USB debugging, connect the phone to the computer and run `./setup.sh bundle`.
5. In Termux: `sh /data/local/tmp/pricebot-phone/install.sh`. It should end with "Done".
6. On the computer: `adb shell rm -r /data/local/tmp/pricebot-phone`, which removes the
   leftover copy of the key.

Keep the phone on Wi-Fi and on a charger. On mobile data the proxy also works, but browser
renders use a lot of traffic.

## Logging in to the phone

Optional: an SSH server on the phone, for using it as a small server.

1. On the computer: `./setup.sh ssh`. It copies your public key to the phone.
2. In Termux: `sh /data/local/tmp/pricebot-phone/install-ssh.sh`. It should end with "Done".
3. On the computer: `adb shell rm -r /data/local/tmp/pricebot-phone`.

At home, connect over Wi-Fi: `ssh -p 8022 <phone's address>`. Elsewhere, go through the
server: `ssh -J root@<server> -p 22023 127.0.0.1`. The user name doesn't matter, and only
keys are accepted. Port 22023 is open only on the server itself, not to the internet.

## Problems

- Log on the phone: `cat ~/pricebot-phone/log.txt` in Termux.
- Start it by hand: `nohup ~/.termux/boot/pricebot-phone >/dev/null 2>&1 &`.
- "gateway refused to listen": the server still holds the previous connection. It clears
  within a minute.
- Android 12 and later may kill Termux's background processes. With the phone connected:
  `adb shell settings put global settings_enable_monitor_phantom_procs false`.
- To replace the key: delete `dist/phone_key` and the `PHONE_PROXY_*` lines in `.env`, then
  go through the setup again.
