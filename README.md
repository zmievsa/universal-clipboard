# UClip

Sync new plain-text copies up to 256 KiB between Wayland desktops and a trusted iPhone with one unified `uclip` daemon (`uclip.service`) and no cloud relay or iPhone app.

## Architecture

One `uclip` process runs an in-memory clipboard hub connected to:

- **Wayland** (`internal/clipboard`): reads local copies (skipping password-manager hints) and publishes incoming copies marked with `x-kde-passwordManagerHint`.
- **iPhone** (`internal/iphone`): native Wi-Fi RemotePairing or USB CoreDevice pasteboard bridge.
- **Paired desktop** (`internal/desktop`): mutual TLS 1.3 over LAN mDNS (`_deskclip._tcp`) or a fixed address.

When two desktops are connected over `uclip/2` (negotiated via TLS ALPN), copies flow across all three devices (`iPhone ↔ Desktop A ↔ Desktop B`) without echo loops. The listening desktop prefers the active iPhone bridge; the connecting desktop stands down its own iPhone session while the listener bridges the phone, and automatically takes over if the listener loses the phone or the desktops disconnect. Older v1 `deskclip` peers still interoperate in direct desktop-only mode.

Credentials live under `~/.config/uclip/{iphone,desktop}/`. Existing `~/.config/phoneclip` and `~/.config/deskclip` configs are automatically copied on first run (leaving originals intact for rollback).

## Pair iPhone (USB + Wi-Fi)

Install Go 1.26+ (or run `mise install` with the repo's `mise.toml`), Make, `usbmuxd`, Avahi (`avahi-daemon`), and `uv`. From a Wayland session with the unlocked phone attached by USB, run:

```sh
make test
make setup-phone
journalctl --user -u uclip.service -f
```

`make setup-phone` builds and installs `uclip`, pairs over USB, enrolls Wi-Fi RemotePairing while the cable stays connected, enables `uclip.service`, and prints `uclip status`.

For USB-only without Wi-Fi enrollment, run `make install`, `~/.local/bin/uclip pair iphone`, and `systemctl --user enable --now uclip.service`.

Accept Trust only on your own computer. If prompted, enable Developer Mode under Settings → Privacy & Security, restart and confirm, then rerun pairing. To disable the legacy wireless lockdown protocol on an already-paired iPhone, run `uclip disable-legacy-wifi`.

## Pair two Wayland desktops

Prerequisites for automatic LAN discovery: install Avahi and enable `avahi-daemon` on both desktops.

On each desktop, install `uclip` and generate a local Ed25519 identity once:

```sh
make install
~/.local/bin/uclip desktop init
```

Exchange only `~/.config/uclip/desktop/cert.pem` over a trusted channel (keep `key.pem` private). Then pair each side:

```sh
# Listener desktop (advertises _deskclip._tcp over Avahi on port 47158)
~/.local/bin/uclip desktop pair --role listen --peer /path/to/other-cert.pem

# Allow TCP port 47158 from your LAN in the listener's firewall (UFW example)
for s in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7 fe80::/10; do
  sudo ufw allow in from "$s" to any port 47158 proto tcp comment 'uclip lan'
done
systemctl --user enable --now uclip.service
```

```sh
# Connector desktop (discovers the listener via mDNS and verifies its certificate)
~/.local/bin/uclip desktop pair --role connect --peer /path/to/listener-cert.pem
systemctl --user enable --now uclip.service
```

For hub-less peer-to-peer mesh across three or more machines (so any subset syncs on a cafe LAN or hotspot even when the main listener is absent), pair each peer with `--role peer`, add additional trusted peer certificates with `uclip desktop add-peer --peer /path/to/other-cert.pem`, and allow TCP port 47158 from the LAN.

To pin a fixed address instead of mDNS (for example over Tailscale), pass `--addr 100.64.0.1:47158` to `uclip desktop pair` on both machines.

## Status & transport control

```sh
~/.local/bin/uclip status
~/.local/bin/uclip disable iphone
~/.local/bin/uclip enable iphone
```

`uclip status` shows service state, which machine currently bridges the iPhone (`local`, `peer`, or `none`), and per-transport state (`connected`, `waiting`, `standby`, `disabled`, `unconfigured`, or `error`).

## Troubleshooting

- **`UserDeniedPairing` returns immediately:** iOS caches a previous denial until the USB connection resets. Unplug and reconnect the unlocked iPhone (or run `sudo usbreset 05ac:12a8`), then rerun `uclip pair iphone` and tap Trust.
- **`idevice_id -l` is empty or `usbmuxd` fails to list the phone:** Run `sudo systemctl restart usbmuxd`, wait a moment, and confirm `idevice_id -l` prints the UDID before retrying.
- **Migrating from legacy `phoneclip.service` + `deskclip.service`:** Run `make install`, `uclip migrate`, `systemctl --user disable --now phoneclip.service deskclip.service`, and `systemctl --user enable --now uclip.service`.

## Privacy and protocol

- Treat `~/.config/uclip/iphone/wireless.json` and `~/.config/uclip/desktop/key.pem` as private keys.
- [Wireless transport](internal/iphone/remote.go) checks the Bonjour authentication tag, then verifies an Ed25519 signature covering both ephemeral keys before sending the encrypted host proof over a [TLS-PSK tunnel](https://github.com/danielpaulus/go-ios/tree/v1.3.2/ios/tunnel/tlspsk).
- [Computer trust](https://support.apple.com/en-us/109054) and Developer Mode grant capabilities beyond clipboard access. Setup may fetch a [hash-checked developer disk image](internal/iphone/sign.go) from GitHub and request personalization from Apple.
- Reconnecting skips pre-existing clipboard contents. Clearing one clipboard does not clear the others. Omarchy recognizes `x-kde-passwordManagerHint` attached to imports; unmarked secrets can transfer.

## Tests

`make test` runs race tests across all packages. With Sway and wl-clipboard installed, `PHONECLIP_TEST_SWAY=1 make test` also exercises a headless Wayland display.

For a live iPhone wireless round trip, stop `uclip.service` and run (saves/restores existing clipboards when possible):

```sh
PHONECLIP_LIVE=1 PHONECLIP_TEST_COPY=1 go test -count=1 -race -v ./internal/iphone -run TestWirelessPasteboard
```
