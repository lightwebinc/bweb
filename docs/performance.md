# Performance

Measured in a lab, 2026-11-23, with the USE method: the
utilization, saturation and errors of every resource on the path sampled each
second during each run.

## The setup

| Part | |
| --- | --- |
| Web node | one 8-core, 16-thread host with 16 GB and two 10G links: a reading bstore gateway on loopback and `bweb` |
| Gateway settings | `keep_fetched`, `limits.requests_per_sec` 5,000, `burst` 10,000, `reads` 64 |
| `bweb` settings | defaults: `max_reads` 24, `read_wait_ms` 2,000 |
| Load | `hey` from another host, for 20 or 40 s, a fixed number of clients |
| Content | a static site: a 193-byte page, a 1 MiB object, a 16 MiB object |

## Reads from one web node

| Object | Clients | Rate | Median | 99% | Errors | What limits it | Build |
| --- | --- | --- | --- | --- | --- | --- | --- |
| page | 64 | 5,025 reads/s | | 17.9 ms | 0 of 201,068 | CPU | bstore 0.32 |
| page | 64 | 5,006 reads/s | | 18.6 ms | 0 of 100,186 | CPU | bstore 0.32, 20 s |
| 1 MiB | 32 | 385 reads/s, 398 MB/s | 80 ms | 152 ms | 124 of 7,726 | CPU: 89% mean, memory bandwidth 76% | bstore 0.31 |
| 16 MiB | 8 | 73 reads/s, 1,230 MB/s | 103 ms | 190 ms | 0 of 1,470 | the 10G link, full | bstore 0.31 |

On bstore 0.31 the page arm ran at 3,305 reads/s and 1,924 reads/s over 40 s,
with 33 and 306 errors. The errors were the web node running out of local
ports for its header lookups, reported as failed proofs. bstore 0.32 (with
bcommon 0.38) reuses those connections and roots: the rate rose by 2.6 times
and the errors went to none. The 1 MiB arm has not been rerun on 0.32.

## Publish to serve

| Path | Result |
| --- | --- |
| Anchor returned to the new version served, on three nodes | 0 to 4 s |
| A 64 MiB object over the topic interest path, from the start of its put to a web node's provider holding it verified | 2.2 s |
| 256 MiB, the same | 3.7 s; 3.2 s after an edge fix |
| A web node with no provider, serving an object it had never read, after the anchor returned | 0.1 to 4.2 s |
| A node asked to stop receiving a site (interest withdrawn) | the next put crossed none of its pieces |

The anchor itself waits for its token to be mined: 1 to 60 s at the lab's
block times.

## Failure

| Event | Result |
| --- | --- |
| Every provider stopped | each node went on serving every object it had read before, byte for byte, from its own store; an object it had never read answered `503` until the providers returned |
| A node's gateway restarted with the providers stopped | it served the same objects from its store |

## Where the limits are

1. **Small reads: CPU, in the proofs.** Each read proves its key against the
   bucket's latest token again at the hosts. A token does not change between
   anchors, so keeping a key's proof until the next one is the next gain,
   together with a read path without S3. Both are built since these
   numbers were taken ([operations.md](operations.md#1-the-gateway) has
   the later ones).
2. **Mid-size reads: CPU and memory bandwidth** for hashing and copying, on an
   8-core host.
3. **Large reads: the link.** One 10G member was full at 1,230 MB/s.
4. **The gateway's bounds per access key.** Every reader shares `bweb`'s one
   key; the defaults (500 requests a second) are a writer's, far below what a
   web node needs ([operations.md](operations.md#1-the-gateway)).
