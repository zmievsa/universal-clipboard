.PHONY: build test install
build:
	go build -trimpath -o dist/phoneclip ./cmd/phoneclip
test:
	go test -race ./...
install: build
	install -Dm755 dist/phoneclip $(HOME)/.local/bin/phoneclip
	install -Dm644 phoneclip.service $(HOME)/.config/systemd/user/phoneclip.service
	systemctl --user daemon-reload
