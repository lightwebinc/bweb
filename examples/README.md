# Examples

| Path | What |
| --- | --- |
| [quickstart/](quickstart) | `quickstart.sh`: a site published to a local bstore sandbox and served by `bweb`, end to end, with checks ([docs/quickstart.md](../docs/quickstart.md)) |
| [static-site/](static-site) | the sample site the quickstart publishes: pages, a directory index, an error page, assets |
| [config/single-site.json](config/single-site.json) | one site, two names, cache and security headers by path |
| [config/multi-site.json](config/multi-site.json) | three sites on one node, one of them held back (`public: false`), raised read bounds |
| [config/record-site.json](config/record-site.json) | two sites read from their records through the node's engine, one with names bound by the node |
| [deny/deny.txt](deny/deny.txt) | the deny list's three entry kinds |
| [systemd/bweb.service](systemd/bweb.service) | a hardened unit: an unprivileged user, a read-only system |
| [caddy/Caddyfile](caddy/Caddyfile) | Caddy in front: automatic TLS, compression, health checks |
| [nginx/bweb.conf](nginx/bweb.conf) | NGINX in front: TLS, a cache revalidated by `ETag` |

The configurations are loaded by the tests (`internal/web`), so an example that
stops being valid fails CI. Names and keys in them are placeholders.
