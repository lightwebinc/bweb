# The bweb server.
#   docker build -t ghcr.io/lightwebinc/bweb .
#   docker run --rm -v ./bweb.json:/etc/bweb/bweb.json:ro -p 8480:8480 ghcr.io/lightwebinc/bweb
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:cf2fc05a29c7c40e7e14c6528ed5ca016d2b82daa1104c8004d9679589c7ed4d AS builder
WORKDIR /src
ENV GOWORK=off
# git, so a module tag the public proxy cannot fetch yet (a release of our
# own minutes old) is fetched from its repository instead; go.sum still
# checks every module's hash.
RUN apk add --no-cache git
COPY . .
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=${VERSION}" -o /out/bweb ./cmd/bweb

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS bweb
USER nonroot:nonroot
COPY --from=builder /out/bweb /usr/local/bin/bweb
COPY LICENSE NOTICE LICENSE-THIRD-PARTY /usr/share/doc/bweb/
EXPOSE 8480
ENTRYPOINT ["/usr/local/bin/bweb", "-config", "/etc/bweb/bweb.json"]
