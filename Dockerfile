# syntax=docker/dockerfile:1
# Pinned by digest: the same commit then gives the same image, certificate authorities
# included. Move it forward with a release now and then (docker buildx imagetools inspect golang:1.25).
FROM --platform=$BUILDPLATFORM golang:1.25@sha256:699337d620559a59b4a2bb298ad59611e535d2ee755a34cf2d2a98f37578dc80 AS build
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ARG VERSION=dev
WORKDIR /src
COPY . .
# Exactly the Go in .go-version and the flags of packaging/build.sh: the program in the
# image is byte for byte the one in the release archive of the same platform.
RUN export GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} CGO_ENABLED=0 GOTOOLCHAIN="go$(cat .go-version)" \
 && go build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=${VERSION}" -o /out/ssl-media-proxy .

# Nothing but the program and the certificate authorities it checks stations against.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/ssl-media-proxy /ssl-media-proxy
USER 65534
EXPOSE 8787
ENTRYPOINT ["/ssl-media-proxy"]
