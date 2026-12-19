.PHONY: build test install setup-phone

build:
	go build -trimpath -o dist/uclip ./cmd/uclip

test:
	go test -race ./...

install: build
	install -Dm755 dist/uclip $(HOME)/.local/bin/uclip
	install -Dm644 uclip.service $(HOME)/.config/systemd/user/uclip.service
	systemctl --user daemon-reload

setup-phone: install
	$(HOME)/.local/bin/uclip pair iphone
	uv run --no-project --managed-python --python 3.13 --with pymobiledevice3==11.78.1 enroll.py
	systemctl --user enable --now uclip.service
	systemctl --user restart uclip.service
	$(HOME)/.local/bin/uclip status
