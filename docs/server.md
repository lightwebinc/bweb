# The bweb server

## What it does

- Answers `GET` and `HEAD` only. Anything else is `405`.
- The `Host` header selects the site; the path is the key in the site's bucket.
- A path ending in `/` answers the site's index document.
- A path that names a directory without its slash is redirected to it (`301`).
- A missing key answers `404` with the site's error document, when it has one.
- One byte range and the conditional request headers are passed to the store,
  and its `Content-Type`, `Content-Length`, `ETag`, `Last-Modified`,
  `Content-Range` and `Accept-Ranges` are passed back. Nothing else of the
  store's answer reaches a reader.
- Response headers can be set by path, per site. A rule may not set a header
  that describes the bytes (`ETag`, `Content-Length` and the like).
- A deny list is checked before anything is served: `451`.
- A store that fails or does not answer in time is `503` with `Retry-After`.

It supplies no TLS, compression or caching. Put the web server you already run
in front of it.

## Configuration

```json
{
  "listen": "127.0.0.1:8480",
  "store": {
    "endpoint": "http://127.0.0.1:9000",
    "region": "us-east-1",
    "access_key": "EXAMPLEKEY",
    "secret_file": "/etc/bweb/secret"
  },
  "deny_file": "/etc/bweb/deny.txt",
  "sites": [
    {
      "id": "example_site",
      "hosts": ["www.example.com"],
      "bucket": "example-site",
      "index": "index.html",
      "error": "404.html",
      "public": true,
      "headers": [
        {"prefix": "/assets/", "set": {"Cache-Control": "public, max-age=31536000, immutable"}},
        {"suffix": ".html", "set": {"Cache-Control": "no-cache"}}
      ]
    }
  ]
}
```

| Key | Meaning |
| --- | --- |
| `listen` | the address the server answers on |
| `store` | the S3 endpoint read from: a bstore gateway on the same node. Path style, Signature Version 4 |
| `deny_file` | optional; see below |
| `sites[].hosts` | the names a site answers to, without a port; a name belongs to one site |
| `sites[].bucket` | the bucket's S3 name |
| `sites[].public` | only a public site is served |
| `sites[].headers` | rules in order; for each header name the first matching rule wins |

## The deny list

One entry a line; blank lines and lines starting with `#` are skipped.

| Entry | Refuses |
| --- | --- |
| `site:<id>` | a whole site, before the store is asked |
| `root:<hex>` | an object by its closure root |
| `sha256:<hex>` | an object by its content hash |

The file is read again when it changes. A list that cannot be read leaves the
last one in force.
