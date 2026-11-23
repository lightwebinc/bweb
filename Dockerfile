# The bweb server.
#   docker build -t ghcr.io/lightwebinc/bweb .
#   docker run --rm -v ./bweb.json:/etc/bweb/bweb.json:ro -p 8480:8480 ghcr.io/lightwebinc/bweb
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder
WORKDIR /src
ENV GOWORK=off
COPY . .
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=${VERSION}" -o /out/bweb ./cmd/bweb

FROM gcr.io/distroless/static:nonroot@sha256:aafe993665bf6200db38a02c11a9351e782a84b6a45e7f33b6695638c88e3931 AS bweb
USER nonroot:nonroot
COPY --from=builder /out/bweb /usr/local/bin/bweb
COPY LICENSE NOTICE LICENSE-THIRD-PARTY /usr/share/doc/bweb/
EXPOSE 8480
ENTRYPOINT ["/usr/local/bin/bweb", "-config", "/etc/bweb/bweb.json"]
