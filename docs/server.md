# HTTP behavior

What a reader gets from `bweb` for each request. Settings are in
[configuration.md](configuration.md).

## Requests

| Request | Answer |
| --- | --- |
| `GET` or `HEAD` a path | the object at that key in the site's bucket |
| a path ending in `/` | the site's index document under it (`/docs/` serves `docs/index.html`) |
| a directory without its slash | `301` to the path with the slash, query kept |
| a path a redirect rule of the site's record matches (version 2 records) | the rule's status (`301`, `302`, `307` or `308`) and `Location`, before the store is read ([spec.md](spec.md) section 2.1) |
| a key not in the site | `404`, with the site's error document when it has one |
| any other method | `405`, `Allow: GET, HEAD` |
| a `Host` no site answers to, or a site not `public` | `404` |
| a path over 1,100 bytes | `414` |
| `/.well-known/bweb/health`, on any host | `200 ok`, `Cache-Control: no-store`: the server answers. It does not say a site is whole |
| `GET /.well-known/bweb/gate?domain=<name>`, from loopback | the front's question before it asks for a certificate: `200`, `403`, or `429` past the gate's bound; `404` from any other address or through a proxy ([front.md](front.md#2-the-gate)) |
| `POST /.well-known/bweb/settle`, on any host, on a node that advertises | a race's remittance ([spec.md](spec.md) section 7, [configuration.md](configuration.md#what-a-serving-node-does)) |
| `GET /.well-known/bweb/terms`, on any host, on a node that advertises | the node's own hosting terms ([configuration.md](configuration.md#the-nodes-own-terms)) |
| `GET /.well-known/bweb/operator` and `POST /.well-known/bweb/report`, on any host, on a node with an `operator` block | the operator's abuse contact, and a signed abuse report ([configuration.md](configuration.md#the-abuse-desk)) |

The `Host` header selects the site, compared without case and without a port.
The path is cleaned before it becomes a key: no `.` or `..` segment reaches
the store.

## Headers

Passed to the store: one byte range (`Range`) and the conditional headers
(`If-Match`, `If-None-Match`, `If-Modified-Since`, `If-Unmodified-Since`).

Passed back from the store, and nothing else of its answer:

| Header | |
| --- | --- |
| `Content-Type` | as the object was put |
| `Content-Length`, `Content-Range`, `Accept-Ranges` | of the bytes sent |
| `ETag` | the content's SHA-256, quoted: the same on every node |
| `Last-Modified` | the time the writer gave the entry |

Then the site's header rules are applied, by the key served
([configuration.md](configuration.md#header-rules)). So a range read answers
`206`, a matching `If-None-Match` answers `304`, and a failed precondition
`412` or `416`, as from any web server.

The node's own headers, which a site's rules never set, so no site can
pass its pages off as another's:

| Header | |
| --- | --- |
| `Bweb-Site` | the site served, on every answer for a site |
| `Bweb-Root` | the object's closure root, as the store proved it (the in-process gateway, or a gateway that names it), on an object's answer; not on the error document |

`bweb whois URL` reads them, and with `-engine` the site's records, to turn
a URL into what a report or a deny entry names
([operations.md](operations.md)).

## Refusals and failures

| Answer | When | `Retry-After` |
| --- | --- | --- |
| `451` | the site, its owner, the name asked for, the object's closure root or its content hash is on the node's deny list. With the operator's policy linked (`Link`, `rel="blocked-by"`) when the node names one | |
| `404` | a missing key whose error document is itself on the deny list: a plain `404`, the document is not served | |
| `503` | the gateway sheds load, no host proves the key now, no provider serves the bytes, or `bweb`'s own read slots stayed full past `read_wait_ms` | `1` |
| `503` | the gateway refused the object (it failed its checks), refused the request (a wrong key, `403`), answered anything else unexpected, or did not answer | `5` |

A failing store is logged at most once a second, with the count that line
stands for, so a refusing store does not flood the log.

## Time bounds

| Bound | Value |
| --- | --- |
| Reading a request's headers | 10 s |
| A kept-alive connection idle | 2 minutes |
| Request headers | 64 KiB |
| A write to a reader that takes no bytes | 30 s without progress, then the reader is dropped, so it cannot hold a read of the store open |
| The store's response headers | 30 s |
| Shutdown on `SIGTERM` or `SIGINT` | 20 s for reads in flight |

## What it does not do

No TLS, no compression, no caching, no access log: the front server an operator
already runs does those better ([operations.md](operations.md#3-the-front-server)).
No writes of any kind, and no server-side code.
