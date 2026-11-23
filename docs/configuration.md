# Configuration

`bweb` reads one JSON file, named with `-config` (default `bweb.json`). It is
checked whole at start: an error names the setting and the server does not
start.

```bash
bweb -config /etc/bweb/bweb.json
bweb -version
```

## A complete example

```json
{
  "listen": "127.0.0.1:8480",
  "store": {
    "endpoint": "http://127.0.0.1:9000",
    "region": "us-east-1",
    "access_key": "WEBNODEREADKEY01",
    "secret_file": "/etc/bweb/secret",
    "max_reads": 24,
    "read_wait_ms": 2000
  },
  "deny_file": "/etc/bweb/deny.txt",
  "sites": [
    {
      "id": "docs_k3jfmxqhtp",
      "hosts": ["docs.example.com", "www.docs.example.com"],
      "bucket": "docs-k3jfmxqhtp",
      "index": "index.html",
      "error": "404.html",
      "public": true,
      "headers": [
        {"prefix": "/assets/", "set": {"Cache-Control": "public, max-age=31536000, immutable"}},
        {"suffix": ".html", "set": {"Cache-Control": "no-cache"}},
        {"set": {"X-Content-Type-Options": "nosniff"}}
      ]
    }
  ]
}
```

More in [examples/config](../examples/config).

## Server

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `listen` | yes | | the address and port `bweb` answers on. Normally loopback or a private address, with the front server in front of it |
| `deny_file` | no | none | a deny list, re-read when it changes ([below](#the-deny-list)). A file named here must exist at start, even empty |
| `sites` | no | none | the sites served. A server with none answers only its health path |

## Store

The S3 endpoint `bweb` reads from: the node's own bstore gateway. Path style,
Signature Version 4.

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `store.endpoint` | yes | | `http://127.0.0.1:9000` and the like: scheme, host and port, no path |
| `store.region` | no | `us-east-1` | the region the gateway signs with (bstore's `region`) |
| `store.access_key` | yes | | an access key of the gateway. Give `bweb` a key of its own whose identity the bucket owner has never named a writer: it can then read and never write |
| `store.secret` | one of the two | | the key's secret, inline |
| `store.secret_file` | one of the two | | a file holding the secret (whitespace trimmed); preferred, mode `0600` |
| `store.max_reads` | no | `24` | reads in flight to the store at once. Keep it under the gateway's `limits.reads` (32 by default), so a burst waits here instead of being refused there |
| `store.read_wait_ms` | no | `2000` | how long a read waits for one of those slots before it is answered `503` |

## Sites

A site is the S3 website configuration of one bucket: the names it answers to
and how its keys map to pages.

| Key | Required | Default | Meaning |
| --- | --- | --- | --- |
| `id` | yes | | the site's identifier: the bucket's bstore name (`docs_k3jfmxqhtp`). It is what `site:` entries in the deny list name |
| `hosts` | yes | | the host names the site answers to, without a port. Compared without case. A name belongs to one site only |
| `bucket` | yes | | the bucket's S3 name: the bstore name with `_` replaced by `-` |
| `index` | no | `index.html` | the index document a path ending in `/` serves. A file name, not a path |
| `error` | no | none | the key of the document served with a `404`. Without one, a plain `404` |
| `public` | no | `false` | only a public site is served; a site with `false` answers `404` as if it were absent. A switch to take a site down on this node without removing it |
| `headers` | no | none | response header rules ([below](#header-rules)) |

### Header rules

Each rule names a path prefix, a path suffix, or both (either may be empty), and
the headers it sets. Rules are tried in order; for each header name, the first
rule that matches and sets that name wins.

A rule matches the key that was served, with a leading `/`: a request for `/`
is matched as `/index.html`, `/about/` as `/about/index.html`, and a missing
page's error document as `/404.html` (its own key). Rules apply to objects
answered from the bucket (`200`, `206`, `304`, `412`, `416`, and the error document's `404`);
not to redirects, refusals, failures or a plain `404`.

```json
"headers": [
  {"prefix": "/assets/", "set": {"Cache-Control": "public, max-age=31536000, immutable"}},
  {"suffix": ".html", "set": {"Cache-Control": "no-cache"}},
  {"set": {"X-Content-Type-Options": "nosniff", "Referrer-Policy": "strict-origin-when-cross-origin"}}
]
```

A rule may not set the headers that describe the bytes: `Content-Length`,
`Content-Range`, `ETag`, `Accept-Ranges`, `Transfer-Encoding`, `Connection` or
`Date`. A configuration that tries is refused at start.

## The deny list

What this node refuses to serve, one entry a line. Blank lines and lines
starting with `#` are skipped.

| Entry | Refuses, with `451` |
| --- | --- |
| `site:<id>` | a whole site, before the store is asked |
| `root:<hex>` | an object by its closure root (the gateway's `x-amz-meta-bstore-root`) |
| `sha256:<hex>` | an object by its content hash, its `ETag` |

```text
# Refused on this node, 2026-11-23, report 41.
site:spam_qzkxwlrmbn
sha256:87610e722b958af4eaf2c697a4b2088ec51c6a52e9b626852410ea1492e8b255
```

The file is re-read when it changes; no restart. It must exist at start. A
list that cannot be read later leaves the last one in force, and an error page that is on the list is not
served either. Working with it: [operations.md](operations.md#5-the-deny-list).

## Checks at start

| Refused | Because |
| --- | --- |
| no `listen` | the server has nowhere to answer |
| no `store.endpoint`, `store.access_key` or secret | it cannot read |
| a `secret_file` or `deny_file` that cannot be read | the server would run without its key or its refusals |
| a negative `max_reads` or `read_wait_ms` | they are bounds |
| a site without `id`, `bucket` or a host | it cannot be addressed |
| an `index` with a `/` | it is a file name |
| one host name in two sites | a request must select one site |
| a rule setting a header that describes the bytes | the bytes are the gateway's, proven; a rule cannot restate them |
