# The fixed front

`bweb` speaks plain HTTP. TLS and compression are a front server's. The
front's file is **fixed for a release**: the same bytes on every operator,
with nothing in it about any one site. A site's behavior is its record's:
`bweb` chooses the site by `Host`, the record's header rules and redirect
rules decide what is answered, and a certificate is asked for a name only
when `bweb` says this node serves it. So there is no front file for a
tenant that could drift from what the record says.

| File | What |
| --- | --- |
| [front/Caddyfile](../front/Caddyfile) | Caddy: certificates on demand through the gate, P-384 keys kept across renewals, HTTP/3. The recommended front |
| [front/nginx.conf](../front/nginx.conf) | NGINX: an http-context include; certificate paths that follow the name |
| [front/operator.caddy](../front/operator.caddy) | an example of the operator's part for Caddy |
| [front/operator-nginx/](../front/operator-nginx) | an example of the operator's part for NGINX |

`bweb front print caddy` and `bweb front print nginx` write the files of
the running release; `bweb front digest` prints their SHA-256, which the
release notes state too. Install the file as it is and check its digest.

## 1. The contract

Each line is one check of `bweb front check` (section 4).

1. `Host` reaches `bweb` unchanged; `bweb` is the only upstream.
2. `GET` and `HEAD` only: anything else is `405` with `Allow: GET, HEAD`.
3. No response header is added but `Alt-Svc`, `Server`, `Vary` and
   `Content-Encoding`; none is removed; no cookie is set. A compressed
   answer is another representation of the same bytes: its `ETag` carries
   the encoding (Caddy `"<hash>-gzip"`, NGINX `W/"<hash>"`) and it has no
   `Accept-Ranges`. A reader that verifies asks without `Accept-Encoding`.
4. Port 80 answers a redirect to `https` (`308`) and the ACME challenge,
   nothing else.
5. No cache: every answer is `bweb`'s own, revalidated by its `ETag`. (An
   NGINX cache answers a range or a conditional request with a whole `200`
   when it would not keep the object, so the file has none.)
6. Compression only for text, JavaScript, JSON, XML and SVG.
7. TLS 1.3 and 1.2. Caddy: P-384 keys (`key_type p384`), the key kept
   across renewals (`reuse_private_keys`), so a key pinned in the host
   record (bdns host record key 10) holds until the operator rolls it.
8. A certificate is asked for only through the gate (Caddy), or obtained
   by the operator's ACME client for the names `bweb front names` lists
   (NGINX).

## 2. The gate

`GET /.well-known/bweb/gate?domain=<name>` on `bweb`'s own listener is
Caddy's `on_demand_tls` question: may it ask for a certificate for this
name? `200` only when the name is one of a public site this node serves (a
name the configuration binds, or a name a site record claims, by its hash
for a version 2 record) and neither the name, the site nor its owner is on
the deny list; `403` otherwise. The name is folded first: ASCII only (any
other byte is `403`), lower case, at most one trailing dot off.

A site's names are its owner's claim. A version 2 record carries hashes
of names, and nothing in it proves the owner controls them: a tenant
whose site this node watches can list names it does not control and make
the front try certificates for them. The authority then refuses (no
`CNAME` or `A` record points at the node, or the zone's CAA set names
another), but each try costs an order with the authority and counts
against the account's rate limits. The gate throttles its `200`s to bound
this: at most 4 a name and 40 a site an hour, then `429` until the hour
turns. The gate does not resolve the name in DNS, since a front may sit
behind a CDN whose addresses are not the node's.

Only the front on the same host asks. A request from an address that is not
loopback, or one that came through a proxy (it carries `X-Forwarded-For`
or `Forwarded`), is answered `404`, so the gate tells no reader which names
the node serves. Both fixed files also answer the path `404` themselves.

The gate decides only whether this node tries. Whether the certificate
authority agrees is the zone's CAA set, which bdns renders from the
admitted members' host records: a node that is not a member is refused
there whatever its gate said. The authority and account in the operator's
part must be the host record's.

## 3. The operator's part

| Front | Where | Holds |
| --- | --- | --- |
| Caddy | `/etc/bweb/front/operator.caddy`, imported into the global options; `BWEB_UPSTREAM` in Caddy's environment (default `127.0.0.1:8480`) | `email`, `acme_ca`, `default_bind` (listening addresses), `storage`, `log` |
| NGINX | `/etc/bweb/front/nginx/`: `http.conf` (log sinks), `upstream.conf` (`server 127.0.0.1:8480;`), `listen-https.conf`, `listen-http.conf`; certificates under `/etc/bweb/front/certs/<name>/` (the TLS server name, used in the path only when it is lower-case labels of letters, digits and hyphens) | addresses, upstream, logs, certificates |

NGINX has no certificates on demand: the operator's ACME client keeps one
certificate for each name `bweb front names -config bweb.json` prints (the
names this node's configuration binds; a name a version 2 record claims is
known to the node only by its hash), with P-384 keys and the key kept
across renewals, and its challenge files under
`/var/lib/bweb-front/acme`. A name with no certificate fails its
handshake.

## 4. Drift: `bweb front check`

```bash
bweb front check -name www.example.com -dial 192.0.2.10 -textfile /var/lib/node_exporter/bweb-front.prom
```

It sends one fixed set of requests (for each `-path`, default `/`, and a
missing path: `GET`, `HEAD`, a range, a conditional request on the
`ETag`, a `POST`; and `GET /` on port 80) through the front and straight
to `bweb` (`-bweb`, default `http://127.0.0.1:8480`), and compares status,
body, every header `bweb` set and every header the front added. Each
difference is a `DIFF` line and the command exits 1; `-textfile` writes
`bweb_front_check_differences{name}` and
`bweb_front_check_timestamp_seconds{name}` for node_exporter's textfile
collector, to alert on above zero. Run it from a timer.

Both fixed files passed it on 2026-12-20 (Caddy 2.11.9, NGINX 1.30.8, a
local authority) in front of a stand-in for `bweb`; a second name needed no
edit to any file.

## 5. Two shapes, one file

| Shape | What | Suits |
| --- | --- | --- |
| Shared | one `bweb` and one front for many sites, certificates on demand | the open set, and operators of many small sites |
| One origin to a container | the same files started for one site: its own address, TLS key and host key | a front door, and the unlinkable layout |

Nothing in either shape edits the fixed file. Whether one origin to a
container becomes the recommended front-door shape waits for a measure of
its memory.
