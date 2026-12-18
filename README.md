# Phoneclip

A Linux Wayland and iPhone fork of [UClip](https://github.com/narasaka/universal-clipboard). New plain-text copies up to 256 KiB move directly between Wayland and one trusted iPhone. No desktop peers, clipboard server, relay, or Android integration.

## USB setup

Install Go 1.26+, Make and usbmuxd. Run these from a Wayland session with the unlocked phone attached by USB.

```sh
make test
make install
~/.local/bin/phoneclip pair
systemctl --user enable --now phoneclip.service
journalctl --user -u phoneclip.service -f
```

Accept Trust only on your own computer. If prompted, enable Developer Mode under Settings → Privacy & Security, restart and confirm, then rerun pairing. Wait for the ready message and test both directions with disposable text. Stop with `systemctl --user disable --now phoneclip.service`.

## Privacy and limits

- Trust and Developer Mode give the computer capabilities beyond clipboard access. The app stores the selected device ID under ~/.config/phoneclip. Removing that file does not revoke system pairing.
- Initial setup may fetch a hash-checked developer disk image from GitHub and request personalization from Apple. See [signing code](internal/iphone/sign.go).
- Omarchy's clipboard watcher recognizes the KDE password hint attached to imports. This is advisory. Other clipboard managers can retain copies. Unmarked passwords and codes can transfer in either direction.
- The USB service does not enable wireless access. After a successful USB test, stop the service and use `phoneclip enable-wifi` while connected, then `phoneclip run-wifi` in the foreground. This enables system wireless device services. Only use a trusted network. Wireless mode is experimental and refuses services without paired TLS. Reconnect USB and run `phoneclip disable-wifi` to turn off wireless device access.
