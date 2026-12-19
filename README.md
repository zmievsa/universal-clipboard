# Phoneclip

Sync new plain-text copies up to 256 KiB between a Wayland desktop and one trusted iPhone. This fork of [UClip](https://github.com/narasaka/universal-clipboard) needs no cloud relay or iPhone app. An optional separate service (`deskclip`) pairs two Wayland desktops.

## Pair iPhone (USB + Wi-Fi)

Install Go 1.26+ (or run `mise install` with the repo's `mise.toml`), Make, `usbmuxd`, Avahi (`avahi-daemon`), and `uv`. From a Wayland session with the unlocked phone attached by USB, run:

```sh
make test
make setup-phone
journalctl --user -u phoneclip.service -f
```

`make setup-phone` builds and installs `phoneclip`, pairs over USB, enrolls Wi-Fi RemotePairing while the cable is still connected, enables `phoneclip.service`, and prints `phoneclip status`.

To run USB-only without Wi-Fi enrollment, run `make install-phoneclip`, `~/.local/bin/phoneclip pair`, and `systemctl --user enable --now phoneclip.service`.

Accept Trust only on your own computer. If prompted, enable Developer Mode under Settings → Privacy & Security, restart and confirm, then rerun pairing. Look for “Connected via authenticated Wi-Fi” and “Ready for native text copy and paste.” The service uses `avahi-browse` for local discovery, tries Wi-Fi first when enrolled, and falls back to USB. Both devices must be reachable on the same link; guest networks may block Bonjour or traffic between clients.

The old wireless lockdown protocol is no longer used. If an older build enabled it solely for Phoneclip, reconnect USB and run `phoneclip disable-legacy-wifi`. To return to USB alone, stop the service, remove `~/.config/phoneclip/wireless.json`, and start the service. Stop sync with `systemctl --user disable --now phoneclip.service`.

## Troubleshooting (Phoneclip)

- **`UserDeniedPairing` returns immediately:** iOS caches a previous denial until the USB connection resets. Unplug and reconnect the unlocked iPhone (or run `sudo usbreset 05ac:12a8`), then rerun `phoneclip pair` and tap Trust.
- **`idevice_id -l` is empty or `usbmuxd` fails to list the phone:** Run `sudo systemctl restart usbmuxd`, wait a moment, and confirm `idevice_id -l` prints the UDID before retrying.
- **`phoneclip.service` is enabled but `inactive (dead)` with an empty journal:** The unit uses `ConditionPathExists=%h/.config/phoneclip/device`, so it stays idle until pairing succeeds. Run `phoneclip status` to check pairing, Wi-Fi enrollment, Avahi, and `usbmuxd` state.

## Privacy and protocol

- Treat `~/.config/phoneclip/wireless.json` as a private key. The enrollment helper uses [pymobiledevice3](https://github.com/doronz88/pymobiledevice3/blob/v11.78.1/pymobiledevice3/remote/tunnel_service.py) over the trusted USB connection. It saves the phone's verification key and discovery key with a fresh host identity. It skips remote unlock setup.
- [Wireless transport](internal/iphone/remote.go) checks the Bonjour authentication tag, then verifies an Ed25519 signature covering both ephemeral keys before sending the encrypted host proof. A fresh session key authenticates the [TLS-PSK tunnel](https://github.com/danielpaulus/go-ios/tree/v1.3.2/ios/tunnel/tlspsk). Discovery metadata remains visible on the LAN. This is an experimental implementation without an independent security audit.
- [Computer trust](https://support.apple.com/en-us/109054) and Developer Mode grant capabilities beyond clipboard access. Setup may fetch a [hash-checked developer disk image](internal/iphone/sign.go) from GitHub and request personalization from Apple.
- Phoneclip skips pre-existing clipboard contents on connection. Clearing one clipboard does not clear the other. Omarchy recognizes the KDE password hint attached to imports. Other clipboard managers may retain copies. Unmarked passwords and codes can transfer in either direction.

## Tests

`make test` runs local tests. With Sway and wl-clipboard installed, `PHONECLIP_TEST_SWAY=1 make test` also exercises a headless display.

For a live wireless round trip, stop the service and run the following command. It tests both directions over Wi-Fi (disabling USB inside the test) and saves/restores the existing desktop and iPhone clipboard contents when possible. Restart the service afterwards.

```sh
PHONECLIP_LIVE=1 PHONECLIP_TEST_COPY=1 go test -count=1 -race -v ./internal/iphone -run TestWirelessPasteboard
```

## Pair two Wayland desktops (`deskclip`)

`deskclip` syncs new plain text up to 256 KiB directly over mutual TLS 1.3. It runs independently of `phoneclip`. Both services skip imports marked with the KDE password hint, so neither forwards the other's imports. Unmarked secrets can sync. Reconnecting skips the existing selection.

Prerequisites for automatic LAN discovery: install Avahi and enable `avahi-daemon` on both desktops.

On each desktop, install `deskclip` and generate a local Ed25519 identity once:

```sh
make install-deskclip
~/.local/bin/deskclip init
```

Exchange only `~/.config/deskclip/cert.pem` over a trusted channel (keep `key.pem` private). Then pair each side:

```sh
# Listener desktop (advertises _deskclip._tcp over Avahi on port 47158)
~/.local/bin/deskclip pair --role listen --peer /path/to/other-cert.pem

# Allow TCP port 47158 from your LAN in the listener's firewall (UFW example)
for s in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7 fe80::/10; do
  sudo ufw allow in from "$s" to any port 47158 proto tcp comment 'deskclip lan'
done
systemctl --user enable --now deskclip.service
```

```sh
# Connector desktop (discovers the listener via mDNS and verifies its certificate)
~/.local/bin/deskclip pair --role connect --peer /path/to/listener-cert.pem
systemctl --user enable --now deskclip.service
```

To pin a fixed address instead of mDNS (for example over Tailscale), pass `--addr 100.64.0.1:47158` to `deskclip pair` on both machines.

Check health on either machine with `~/.local/bin/deskclip status` and `journalctl --user -u deskclip -n 10`. To disconnect, run `systemctl --user disable --now deskclip.service`.
