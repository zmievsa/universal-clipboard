# Phoneclip

Sync new plain-text copies up to 256 KiB between a Wayland desktop and one trusted iPhone. This fork of [UClip](https://github.com/narasaka/universal-clipboard) has no desktop peers, clipboard server, cloud relay, Tailscale integration, or iPhone app.

## Pair over USB

Install Go 1.26+, Make and usbmuxd. From a Wayland session with the unlocked phone attached by USB, run

```sh
make test
make install
~/.local/bin/phoneclip pair
systemctl --user enable --now phoneclip.service
journalctl --user -u phoneclip.service -f
```

Accept Trust only on your own computer. If prompted, enable Developer Mode under Settings → Privacy & Security, restart and confirm, then rerun pairing. Wait for the ready message and test both directions with disposable text. Stop sync with `systemctl --user disable --now phoneclip.service`.

## Add Wi-Fi

Install Avahi and start avahi-daemon. Keep the paired phone connected via USB and run this once from the checkout with uv installed.

```sh
uv run --no-project --managed-python --python 3.13 --with pymobiledevice3==11.78.1 enroll.py
systemctl --user restart phoneclip.service
journalctl --user -u phoneclip.service -n 10
```

Look for “Connected via authenticated Wi-Fi” and “Ready for native text copy and paste.” The service uses avahi-browse for local discovery. It tries Wi-Fi first when enrolled, then falls back to USB. A connection stays on its current transport until it ends or the service restarts. No per-network setup is required. Both devices must be reachable on the same link. Guest networks may block Bonjour or traffic between clients. Connect a USB cable when discovery or peer traffic is blocked.

The old wireless lockdown protocol is no longer used. If an older build enabled it solely for Phoneclip, reconnect USB and run `phoneclip disable-legacy-wifi`. To return to USB alone, stop the service, remove ~/.config/phoneclip/wireless.json and start the service. This deletes the local wireless credentials. It does not revoke trust on iOS.

## Privacy and protocol

- Treat ~/.config/phoneclip/wireless.json as a private key. The enrollment helper uses [pymobiledevice3](https://github.com/doronz88/pymobiledevice3/blob/v11.78.1/pymobiledevice3/remote/tunnel_service.py) over the trusted USB connection. It saves the phone's verification key and discovery key with a fresh host identity. It skips remote unlock setup.
- [Wireless transport](internal/iphone/remote.go) checks the Bonjour authentication tag, then verifies an Ed25519 signature covering both ephemeral keys before sending the encrypted host proof. A fresh session key authenticates the [TLS-PSK tunnel](https://github.com/danielpaulus/go-ios/tree/v1.3.2/ios/tunnel/tlspsk). Discovery metadata remains visible on the LAN. This is an experimental implementation without an independent security audit.
- [Computer trust](https://support.apple.com/en-us/109054) and Developer Mode grant capabilities beyond clipboard access. Setup may fetch a [hash-checked developer disk image](internal/iphone/sign.go) from GitHub and request personalization from Apple.
- Phoneclip skips pre-existing clipboard contents on connection. Clearing one clipboard does not clear the other. Omarchy recognizes the KDE password hint attached to imports. Other clipboard managers may retain copies. Unmarked passwords and codes can transfer in either direction.

## Tests

`make test` runs local tests. With Sway and wl-clipboard installed, `PHONECLIP_TEST_SWAY=1 make test` also exercises a headless display.

For a live wireless round trip, stop the service and run the following command. It **overwrites both clipboards** with disposable values and disables the USB path inside the test. Restart the service afterwards.

```sh
PHONECLIP_LIVE=1 PHONECLIP_TEST_COPY=1 go test -count=1 -race -v ./internal/iphone -run TestWirelessPasteboard
```
