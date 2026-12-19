.PHONY: build build-phoneclip build-deskclip test install install-phoneclip install-deskclip setup-phone

build: build-phoneclip build-deskclip

build-phoneclip:
	go build -trimpath -o dist/phoneclip ./cmd/phoneclip

build-deskclip:
	go build -trimpath -o dist/deskclip ./cmd/deskclip

test:
	go test -race ./...

install: install-phoneclip install-deskclip

install-phoneclip: build-phoneclip
	install -Dm755 dist/phoneclip $(HOME)/.local/bin/phoneclip
	install -Dm644 phoneclip.service $(HOME)/.config/systemd/user/phoneclip.service
	systemctl --user daemon-reload

install-deskclip: build-deskclip
	install -Dm755 dist/deskclip $(HOME)/.local/bin/deskclip
	install -Dm644 deskclip.service $(HOME)/.config/systemd/user/deskclip.service
	systemctl --user daemon-reload

setup-phone: install-phoneclip
	$(HOME)/.local/bin/phoneclip pair
	uv run --no-project --managed-python --python 3.13 --with pymobiledevice3==11.78.1 enroll.py
	systemctl --user enable --now phoneclip.service
	systemctl --user restart phoneclip.service
	$(HOME)/.local/bin/phoneclip status
