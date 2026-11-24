# Changelog

All notable changes. Versions follow [semantic versioning](https://semver.org);
until 1.0, a minor release may change the configuration.

## 0.1.0 - 2026-11-24

### Added

- The `bweb` server: sites selected by `Host`, index and error documents,
  directory redirects, header rules by path, one byte range and conditional
  requests passed through, `GET` and `HEAD` only.
- A deny list (`site:`, `root:`, `sha256:`), re-read when it changes; `451`.
- The S3 store: Signature Version 4, path style, bounded reads in flight with a
  wait, one resend on a dropped idle connection, a 30 s bound on the store's
  headers.
- `/.well-known/bweb/health`.
- Documentation: quickstart, architecture, configuration, HTTP behavior,
  operations, performance, roadmap.
- Examples: a quickstart that publishes a sample site to a local bstore sandbox
  and serves it, configurations (loaded by the tests), a systemd unit, Caddy and
  NGINX fronts, a deny list.
- `siterec`, the record codec for the hosting race (site, terms,
  advertisement, outcome; `docs/spec.md`, a draft, not frozen).
- Release binaries for Linux and macOS (amd64, arm64) with `SHA256SUMS`, and a
  distroless image.
