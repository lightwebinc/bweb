# The bweb server.
#   docker build -t ghcr.io/lightwebinc/bweb .
#   docker run --rm -v ./bweb.json:/etc/bweb/bweb.json:ro -p 8480:8480 ghcr.io/lightwebinc/bweb
FROM --platform=$BUILDPLATFORM ghcr.io/lightwebinc/mirror/golang:1.27-alpine@sha256:cb67d552492e97d53bd3b48dd97f8dcb7c18db39fcc5d946c2e8e6524bc31253 AS builder
WORKDIR /src
ENV GOWORK=off
# git, so a module tag the public proxy cannot fetch yet (a release of our
# own minutes old) is fetched from its repository instead; go.sum still
# checks every module's hash.
RUN apk add --no-cache git
COPY . .
ARG VERSION=dev
# The platform BuildKit is building for. Declared without a value: a
# default here would replace BuildKit's value, and every platform's image
# would carry binaries for the default architecture.
ARG TARGETOS
ARG TARGETARCH
ARG TARGETPLATFORM
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=${VERSION}" -o /out/bweb ./cmd/bweb

# Refuse an image whose binaries are not for its platform: each one's ELF
# machine (bytes 18-19) must match TARGETPLATFORM, read apart from the
# TARGETARCH the build used.
RUN set -eu; \
    case "${TARGETPLATFORM}" in linux/amd64*) want='3e 00';; linux/arm64*) want='b7 00';; \
      *) echo "unsupported TARGETPLATFORM '${TARGETPLATFORM}'" >&2; exit 1;; esac; \
    for b in /out/*; do \
      got=$(od -An -tx1 -j18 -N2 "$b" | xargs); \
      [ "$got" = "$want" ] || { echo "$b: ELF machine '$got', want '$want' for ${TARGETPLATFORM}" >&2; exit 1; }; \
    done

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS bweb
USER nonroot:nonroot
COPY --from=builder /out/bweb /usr/local/bin/bweb
COPY LICENSE NOTICE LICENSE-THIRD-PARTY /usr/share/doc/bweb/
EXPOSE 8480
ENTRYPOINT ["/usr/local/bin/bweb", "-config", "/etc/bweb/bweb.json"]
