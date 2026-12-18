# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.25 AS build
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ARG VERSION=dev
WORKDIR /src
COPY . .
# Exactly the Go in .go-version, as the release files are built with.
RUN export GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} CGO_ENABLED=0 GOTOOLCHAIN="go$(cat .go-version)" \
 && go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/ssl-media-proxy .

# Nothing but the program and the certificate authorities it checks stations against.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/ssl-media-proxy /ssl-media-proxy
USER 65534
EXPOSE 8787 8788
ENTRYPOINT ["/ssl-media-proxy"]
