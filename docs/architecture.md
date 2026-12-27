# Architecture

bweb turns bstore buckets into websites. This document describes the parts as
they are built today, the path of a read and of a publish, and where the next
steps change them ([roadmap.md](roadmap.md)).

## The parts

| Part | Runs where | Role |
| --- | --- | --- |
| Publisher | anywhere | writes a site's files with any S3 tool; the bucket owner anchors each version |
| Writing gateway | the publisher's storage node | `bstore s3d`: takes puts, mints the entries and pieces, hands them to the plane |
| Overlay hosts | the bstore network | keep each bucket's token chain and entries, and answer lookups |
| Multicast plane | the network | carries every record and piece once to every subscribed node |
| Web node | any operator | a bstore replica (gateway, optionally a provider) plus the `bweb` server |
| Front server | beside `bweb` | TLS and compression, from the release's fixed Caddy or NGINX file ([front.md](front.md)) |

A web node is two processes on one host:

| Process | Listens | Does |
| --- | --- | --- |
| bstore gateway (`bstore s3d`) | loopback | verifies every answer against the token chain and every byte against its hash; serves from its own store first, then from advertising providers; keeps what it fetched |
| `bweb` | the front server's upstream | maps a request to a site and a key; reads through the gateway; answers `GET` and `HEAD` |

They are one process or two. With `store.gateway`, `bweb` opens the
gateway in its own process (bstore's `gateway` package) and a read is a
call. With `store.endpoint` the gateway is `bstore s3d run` beside it and
they speak S3 (Signature Version 4, path style) over loopback. The checks
are the same code either way; the diagrams below show the S3 form.

A node that also answers DNS for a site (bdns's renderer) runs a third,
`bweb check`, on loopback: the renderer asks it whether an address serves
the site, and it answers with the serving challenge, run from this node
against what this node's gateway proves ([check.md](check.md)). bdns
imports no bweb code; the two meet at that HTTP contract.

## A read

```mermaid
sequenceDiagram
  autonumber
  participant R as Reader
  participant F as Front (TLS)
  participant B as bweb
  participant G as bstore gateway
  participant H as Overlay hosts
  participant P as Providers
  R->>F: GET https://www.example.com/docs/
  F->>B: GET /docs/ (Host: www.example.com)
  B->>B: site by Host, deny list (site), key docs/index.html
  B->>G: S3 GetObject site-bucket/docs/index.html
  G->>H: the bucket's latest token, the key's entry
  H-->>G: token, proof into its map, entry
  G->>G: token chain verified, entry proven, writer named by the owner
  alt bytes held locally
    G->>G: read from the node's own store
  else not held
    G->>P: blobs from advertisers, latest expiry first
    P-->>G: blobs
    G->>G: keep them (keep_fetched)
  end
  G->>G: every blob held to its hash
  G-->>B: 200, ETag = content SHA-256
  B->>B: deny list (root, sha256), header rules
  B-->>F: 200
  F-->>R: 200
```

What a reader can rely on:

- No byte reaches `bweb` that the gateway has not held to its hash. A range
  read checks each blob it needs; a whole read also checks the content hash.
- The key is proven into the bucket's latest token, so a host cannot answer an
  old version or invent a file.
- The `ETag` is the content's SHA-256, so it is the same on every node that
  serves the site.

What fails, and how it is answered:

| Failure | Answer |
| --- | --- |
| No host proves the key now; no provider serves its bytes; the header source does not answer; the gateway sheds load | the gateway answers `503`; `bweb` answers `503` with `Retry-After: 1` |
| `bweb`'s own read slots stay full past `read_wait_ms` | `503` with `Retry-After: 1` |
| The key is absent from the latest token | `404`, the site's error document |
| An entry or its content fails its checks (the gateway refuses the object with `500`), the gateway does not answer, or it refuses `bweb`'s request (a wrong key answers `403`) | `503` with `Retry-After: 5`: the object is never served |
| The site, the object's root or its content hash is on the node's deny list | `451` |

## A publish

```mermaid
sequenceDiagram
  autonumber
  participant P as Publisher
  participant W as Writing gateway
  participant N as Multicast plane
  participant H as Overlay hosts
  participant V as Providers on web nodes
  participant O as Bucket owner
  P->>W: S3 PutObject (each file)
  W->>N: entry, pieces (once)
  N->>H: entry
  N->>V: pieces, entry
  V->>V: closure verified, advertisement minted
  V->>H: advertisement
  O->>H: anchor: a token naming every change
  Note over H,V: the new version is served once the token is mined
```

A file is written when its put returns and part of the site when the owner's
next token names it. Until then every node serves the previous version, the
same on every node.

## How a node asks for a site

A web node subscribes to a bucket's two topics: its records and its pieces.
On the 1BSV network it asks for them through the topic interest protocol: its
bridge announces the topics, and the edge serves them within the consumer's
interest quota. No account change and no restart of the hosts is needed:

```mermaid
flowchart LR
  E["Edge<br/>interest quota"] -->|"site topics, only if asked"| BR["Node's bridge"]
  BR -->|"records"| EN["Overlay engine"]
  BR -->|"pieces"| PR["Provider"]
  PR --- GW["bstore gateway"] --> BW["bweb"]
  BR -. "announces the topics" .-> E
```

Measured on the lab network: [performance.md](performance.md).

## Public packages

Other programs import these; everything under `internal/` is bweb's own.

| Package | Does |
| --- | --- |
| `siterec` | the codec of a site topic's four records, and their admission |
| `challenge` | the serving challenge ([spec.md](spec.md) section 7): given a site, a reference store, a sample count and an HTTP client, reads a server at its advertised URL and answers how many samples passed. `bweb race` runs it, and so can any other auditor |
| `module` | bweb's overlay module (`tm_bweb_<site>`, `ls_bweb`), mounted by a Go overlay host. Its lookup service is also the topic's replayer: a host that missed records of a site is repaired from its peers by the engine's catch-up ([spec.md](spec.md), section 8) |

## Trust and authority

| Question | Answer |
| --- | --- |
| Who decides what a site contains | the bucket's owner: only entries a token anchors are served, and only writers the owner names |
| Who may set a site's behavior | the bucket owner: a site's key is the bucket owner's key (its site record, on the site's own topic; a node may still keep a site's settings in its own file) |
| Who decides what a node serves | its operator: which sites it configures, and its deny list |
| What a reader must trust | nothing on the node: every byte is held to a hash the owner's token commits to |
| Whether the publisher is anonymous | no: pseudonymous, as any Bitcoin key. Every version is a mined transaction under the owner's key |

## Limits today

- Static sites. `GET` and `HEAD` only; no server-side code.
- Reads are free. A paid site keeps its private content behind its own
  traditional paywall, on its own origin.
- A node serves the sites its configuration names, with settings from each
  site's record or from the file ([configuration.md](configuration.md)). The
  node advertises the sites it serves. A site's owner pays servers through
  a hosting race, run with `bweb race`: terms, serving challenges made of
  ordinary reads, outcome records, and a settlement by rank
  ([spec.md](spec.md) section 7).
- Names are ordinary DNS records an operator sets, or a
  [bdns](https://github.com/lightwebinc/bdns) zone: its owner binds a name
  to a site, and a renderer answers it only with servers that pass
  `bweb check` on its own node.
