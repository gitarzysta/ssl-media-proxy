build:
	go build -trimpath -buildvcs=false -ldflags "-X main.version=$$(packaging/version.sh)" -o ssl-media-proxy .

test:
	go vet ./...
	go test ./...

# The release files for every platform, into dist/ (needs zip and nfpm, see packaging/build.sh)
dist:
	packaging/build.sh "$$(packaging/version.sh)"

# Installs this build on this machine the way the packages do, and (re)starts the service
install: build
	sudo install -m 755 ssl-media-proxy /usr/bin/ssl-media-proxy
	sudo install -m 644 packaging/ssl-media-proxy.service /lib/systemd/system/ssl-media-proxy.service
	sudo install -d /etc/ssl-media-proxy
	test -e /etc/ssl-media-proxy/ssl-media-proxy.env || sudo install -m 644 packaging/ssl-media-proxy.env /etc/ssl-media-proxy/ssl-media-proxy.env
	sudo systemctl daemon-reload
	sudo systemctl enable ssl-media-proxy
	sudo systemctl restart ssl-media-proxy

.PHONY: build test dist install
