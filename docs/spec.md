# bweb records: specification

**Draft.** Nothing here is frozen yet: the formats may change between
releases. The codec is [`siterec`](../siterec).

bweb keeps a site's settings, its hosting offers, the servers that serve it
and the results of auditing them as records on the site's own overlay topic,
`tm_bweb_<site>`, beside the bstore bucket the site serves. The hosting race
these records run is bstore's race (bstore specification sections 4.3 and 9)
applied to serving instead of holding.

## 1. Common rules

Every record is a canonical CBOR map with unsigned-integer keys, read with
bcommon's record rules:

1. At most 16 KiB.
2. Valid CBOR, a definite-length map, unsigned-integer keys.
3. Key 0 is the record's four-byte magic; the last byte is its version.
4. Then each defined key in key order: present, of its type, within its own
   rule. A record is refused for the first rule it breaks, with a fixed label
   (`siterec.Reason`).
5. Keys above the last a version defines are preserved verbatim and ignored.

One record has one encoding: an encoder refuses what the decoder refuses, and
whatever the decoder accepts re-encodes to the same bytes.

| Record | Magic | Carried as | Signed by |
| --- | --- | --- | --- |
| Site | `bws` 0x01, `bws` 0x02 (section 2.1) | a mined chain token | the bucket's owner |
| Hosting terms | `bwt` 0x01 | a mined record beside its hosting output | the publisher (the bucket's owner) |
| Serving advertisement | `bwa` 0x01 | a mined PushDrop | the host |
| Outcome | `bwo` 0x01 | an unmined carrier | whoever ran the challenge |

## 2. Site

A site's settings: the S3 website configuration of one bucket, with the
names it answers to. A site's key is its bucket owner's key, and that is
checked locally: a bstore chain is named by the pair of its owner and its
bucket id, and a token by any other owner is another chain (bstore
specification section 3.3). A site record names that pair, and its token is
admitted only when locked to and signed by `owner`. So a site can only ever
be the settings of a chain its own key owns, and no node has to ask bstore's
hosts to check it.

| Key | Name | Type | Rule |
| --- | --- | --- | --- |
| 0 | magic | bytes | `bws` 0x01 |
| 1 | site | 32 bytes | the site's identifier, fixed by its first token |
| 2 | bucket | text | a bstore bucket identifier (bstore specification section 3.1): `<name>_<10 lower-case letters>` |
| 3 | owner | 33 bytes | a key, as bstore's key rule: a canonical compressed point, not the anyone key |
| 4 | bucket id | 32 bytes | the bucket's identifier |
| 5 | seq | uint | 0 for the first token, one more for each next |
| 6 | prev | 32 bytes | the previous token's txid; all zero exactly at seq 0 |
| 7 | hosts | array of text | 1 to 16 lower-case DNS names: two labels or more, letters, digits and hyphens, a last label that is not all digits; distinct, ascending |
| 8 | index | text | the index document: an object key with no `/` |
| 9 | error | text | the error document's key, or empty for none |
| 10 | public | bool | whether the site is served |
| 11 | headers | array | up to 32 rules, each `[prefix, suffix, [[name, value], ...]]` |
| 12 | created | uint | Unix seconds, the owner's claim |
| 13 | origin | 36 bytes | the outpoint the chain's seq 0 token spent: its txid, hash byte order, then the index as four big-endian bytes; every token of the chain carries it |

`site` must be `SHA-256("bweb site id v1" || owner || origin)`. Because the
owner's key is hashed in, any token, read alone at any seq, shows that its
owner made the site: a chain under another key cannot carry the site's id.

An object key: a bstore object key (1 to 1,024 bytes, one line: no control
character U+0000 to U+001F or U+007F to U+009F, no U+2028 or U+2029), with
no leading `/` and no empty, `.` or `..` segment.

A header rule: `prefix` empty or starting with `/`; 1 to 8 headers, names
distinct and ascending without case; a value up to 1,024 bytes with no CR, LF
or NUL. A rule may not set a header that describes the bytes:
`Content-Length`, `Content-Range`, `Content-Type`, `ETag`, `Accept-Ranges`,
`Last-Modified`, `Transfer-Encoding`, `Connection` or `Date`. A rule matches
the key served with a leading `/`; for each header name the first matching
rule that sets it wins.

The next token of a site keeps keys 1 to 4 and 13 and has `seq` one more. The token
transaction spends the previous one, as a bstore bucket token does.

### 2.1 Version 2: name hashes and redirect rules

A site record of version 2 (magic `bws` 0x02) does not list its names, and
carries the site's redirects. It is the version the publisher writes from
bweb 0.20.0. Keys 1 to 6 and 8 to 13 are version 1's; key 7 and key 14
differ:

| Key | Name | Type | Rule |
| --- | --- | --- | --- |
| 7 | names | array of 32-byte strings | 1 to 16 name hashes, distinct, ascending |
| 14 | redirects | array | up to 32 rules, each `[name, prefix, target, status]`, in order |

**A name hash** is `SHA-256("bweb site name v1" || site || name)`: `site`
the record's 32-byte identifier, `name` the host name in lower case with
no trailing dot (version 1's host rule). A node folds a request's `Host`
the same way (ASCII only: a name with any other byte matches no site;
ASCII letters to lower case; at most one trailing dot off) and matches it
by hashing it under each site it holds, once a name for each table of
sites it loads. The salt is the site id, which is public: the list hides
the names from a casual reader of the topic, and a guess for one site is
no guess for another, but anyone can confirm a name they guess. It is not
secrecy. Vector: site bytes 0x00 to 0x1f, name
`www.example.com`, hash
`c6d42d16f20653ed0386e2ecf83e903d334b31af2b08d946a3fba0c38cd9710f`.

**A redirect rule:** `name` is an empty byte string (any name) or the
32-byte hash of one name the site answers to; `prefix` starts with `/`;
`target` is a path starting with `/` (never `//`) or an `https` URL to a
host name with no user, query or fragment; each of prefix and target is at
most 1,024 bytes of printable ASCII with no space and no backslash;
`status` is 301, 302,
307 or 308. A rule matches a request whose name it names (or any) and
whose path, with its leading `/`, equals `prefix`, or lies below it when
`prefix` ends in `/`. The first matching rule answers, before the store is
read: `Location` is `target`, and when both `prefix` and `target` end in
`/`, the rest of the path below `prefix` is added: taken from the path
as sent, still percent-encoded, with any byte outside the URL path
characters encoded again; a rest holding a backslash (raw or `%5C`)
matches no rule. A `Location` that is a path starts with `/` and never
with `//` or `/\`, so no browser reads it as another host. The request's
query is not carried. A target may be an `https` URL to any host: a site
owner can send readers anywhere, as a link on the site can. Redirect rules are under the site's key alone, as the rest of
the record is: a redirect is content.

**Versions in one chain.** A version 2 token may follow a version 1 token;
a version 1 token never follows a version 2 one (admission label `site`).
A record with version 2's fields under version 1's magic, or the reverse,
is not written (`version`).

**A node that does not know version 2** (bweb before 0.20.0) refuses its
token at admission with the label `magic`, as any record of an unknown
magic. It never reads the new fields as version 1 keys, so it never serves
the site under rules it cannot read. It goes on answering the last
version 1 token it admitted, as a node that missed a token would, until it
is upgraded: a site moved to version 2 is served correctly only by nodes
at 0.20.0 or later.

## 3. Hosting terms

A publisher's offer for one term of a site: "answer reads for this site, at
your advertised address, through this term". It names a hosting output, the
web counterpart of bstore's hold output: a PushDrop under the publisher's
key, with bweb's tag, spendable by that key alone, an honor escrow.

| Key | Name | Type | Rule |
| --- | --- | --- | --- |
| 0 | magic | bytes | `bwt` 0x01 |
| 1 | site | 32 bytes | |
| 2 | vout | uint | the hosting output's index in the terms' own transaction |
| 3 | satoshis | uint | 1 to 21 x 10^14: its value, paid out whole |
| 4 | t | uint | 1 to 64: servers that must pass before any is paid |
| 5 | K | uint | 1 to 64, at least `t`: servers paid, by rank |
| 6 | term | uint | 60 s to 366 days: how long a paid server stays advertised and serving |
| 7 | deadline | uint | 1 to 52,560 blocks after the output mines: then its owner may reclaim it unpaid |
| 8 | checkC | uint | 1 to 1,024: samples in a serving challenge |
| 9 | first byte | uint | 1 to 60,000 ms: the most a sample's first byte may take |
| 10 | created | uint | Unix seconds |
| 11 | owner | 33 bytes | the publisher's key, as bstore's key rule: it signs the record and locks the hosting output |

A host admits terms on their own bytes, signed by `owner`; a lookup
service counts them for a site only while `owner` is the site's owner.

## 4. Serving advertisement

A host's claim that it serves a site at an address. One per host and site;
canceled by spending it, renewed by a successor that spends it and keeps the
first's sight.

| Key | Name | Type | Rule |
| --- | --- | --- | --- |
| 0 | magic | bytes | `bwa` 0x01 |
| 1 | host | 33 bytes | the host's identity key, as bstore's key rule |
| 2 | site | 32 bytes | |
| 3 | URL | text | an origin in one spelling, at most 512 bytes: `http://` or `https://`; a host (a DNS name as key 7 of a site, a dotted IPv4 address, or a bracketed IPv6 address in its shortest lower-case form with no zone); optionally `:` and a port 1 to 65535 without leading zeros; nothing after it, not even `/` |
| 4 | Location | text | an IATA metro code: three upper-case letters |
| 5 | country | text | ISO 3166-1 alpha-2 |
| 6 | subdivision | text | ISO 3166-2 within that country (`US-CA`), or empty |
| 7 | expiry | uint | Unix seconds; after it the advertisement is no candidate |
| 8 | certificate | bytes | reserved for an address certificate: empty |

IATA codes are a CDN convention, not a standard; the ISO codes are the
standard way to describe a footprint, so both are carried.

## 5. Outcome

What one serving challenge found.

| Key | Name | Type | Rule |
| --- | --- | --- | --- |
| 0 | magic | bytes | `bwo` 0x01 |
| 1 | site | 32 bytes | |
| 2 | advertisement txid | 32 bytes | the advertisement challenged |
| 3 | advertisement vout | uint | |
| 4 | token | 32 bytes | the bucket token the samples were proven against |
| 5 | samples | uint | 1 to 1,024 |
| 6 | passed | uint | at most `samples` |
| 7 | pass | bool | true exactly when every sample passed |
| 8 | at | uint | Unix seconds, when the challenge ended |
| 9 | auditor | 33 bytes | the key of whoever ran it, as bstore's key rule |

## 6. Transactions and derivations

Everything here is bcommon's and bstore's machinery, with bweb's own values.

| What | Value |
| --- | --- |
| BRC-43 protocol of every public derivation | `[1, "bweb origin"]` (security level 1; BRC-43 protocol names are 5 characters or more) |
| Site token lock and field signature | key id `site` |
| The outputs of trees that pay for a site's first token | key id `site-chain` |
| Hosting terms record output and field signature | key id `terms` |
| Hosting output lock | key id `hosting` |
| Serving advertisement lock and field signature | key id `serve` |
| Outcome carrier record output and field signature; the trees that fund outcomes | key id `outcome` |
| A host's own coin, which pays for its advertisements (counterparty self, unlike the rows above) | key id `fund` |
| Site token tag | `62 77 01` (`"bw"` `0x01`) |
| Funding-output tag | `62 77 02` |
| Hosting-output tag | `62 77 03` |
| Serving advertisement tag | `62 77 04` |
| Hosting terms tag | `62 77 05` |

Every derivation a host or a reader checks is BRC-42 derivation with BRC-43's
`anyone` counterparty, as in bstore: the signer's wallet derives with
`forSelf = true`, and anyone derives the same public key from the identity key
alone.

**Site token.** A mined transaction with exactly one claiming output of 1
satoshi:

```text
<derive(owner, "site")> OP_CHECKSIG <62 77 01> <site record> <signature> OP_2DROP OP_DROP
```

The signature is the owner's strict low-S DER signature over
`SHA-256(field 1 || field 2)` under the locking key. A token at `seq > 0` spends the token at
`seq - 1`; a token at `seq` 0 spends exactly one output of the owner's site
chain tree (key id `site-chain`), and `origin` is that outpoint (so `site`
is `SHA-256("bweb site id v1" || owner || txid || uint32be(vout))`). A
token's output is spent only by its successor; a site whose latest token is
spent otherwise is **closed**.

**Hosting terms.** A mined transaction with a hosting output and a terms
output. The hosting output is

```text
<derive(owner, "hosting")> OP_CHECKSIG <62 77 03> OP_DROP
```

with the race's value, spendable by the owner alone until it is spent by the
settlement (section 7) or reclaimed after the deadline. The terms output, 1
satoshi, carries the terms record as a tagged PushDrop under key id `terms`
(tag `62 77 05`), and the record's `vout` names the hosting output in the
same transaction. (A record cannot name its own transaction's id, so it
names only the index.)

**Serving advertisement.** A mined PushDrop of 1 satoshi under
`derive(host, "serve")`, tag `62 77 04`, one field (the record) and the
host's signature over it. Canceled by spending; renewed by a successor that
spends it. A host may mint its advertisements for many sites in one
transaction.

**Outcome.** An unmined carrier (bcommon `carrier.Mint`, as bstore's section
13.2) whose record is the outcome, funded by the auditor's funding tree of
key id `outcome`.

## 7. The race

bstore's race, applied to serving. The arithmetic is the one bstore's
hold race runs, bcommon `race.Rank`, `TieKey`, `Payouts` and `Settle`
(bstore's `storerec` names the same functions), unchanged; the client is
`bweb race` ([configuration.md](configuration.md)).

**The commitment.** A race is bound to `C`:

```text
C = SHA-256("bweb terms v1" || terms txid, hash byte order || uint32be(terms output index))
```

`C` does not exist until the terms are built, so no server can grind an
advertisement toward it beforehand. The code is `siterec.TermsCommitment`.

**Candidates and rank.** An advertisement for the site is a candidate while
it is unspent and not expired. A host is counted once. Candidates are
ranked by first sight, the block of the first advertisement of the host's
renewal chain; a tie goes to the lower
`TieKey(first advertisement's txid, its output index, C)`. A publisher's
client verifies each advertisement itself (its proof against the client's
own headers, its lock and its signature) and reads first sight from the
chain, never from an engine: a renewal spends the advertisement it renews,
so the client follows the inputs back, each step an advertisement of the
same host for the same site with an earlier expiry, to the first, and
takes that one's proven block. An engine is anyone's and its `ad-chain`
answer (section 9) is a convenience for readers, not evidence for a race.
The client follows at most 400 renewals; a longer chain ranks by the
oldest advertisement reached.

**The serving challenge.** Candidates are challenged in rank order, each
with `checkC` reads over HTTP at its advertised URL, with one of the site's
host names in `Host`. With `checkC` of 3 or more, one read is a directory
path (`/`, which answers the index document) and one an absent key (which
answers `404` with the error document, or a plain `404` when the site names
none); the rest are keys drawn at random from the site's bucket. A read
passes when:

| Check | Rule |
| --- | --- |
| Status | `200` (`206` for a range, `404` for the absent key) |
| Validator | the `ETag` is the one the challenger's own proven read of the object carries |
| Bytes | they hash to the same SHA-256 as the challenger's own proven read. An object above 4 MiB is read as one range of 1 MiB at a drawn offset, from both |
| First byte | within the terms' bound, from the request to the first byte of the answer |

The challenger's reference is a bstore reader that proves what it answers:
for a publisher, its own gateway. A read the challenger itself could not
judge (its own store did not answer) is not a failed read: another key
is drawn in its place, and a store that serves nothing ends the challenge
with no verdict. A URL whose
address is not a public unicast address fails unread unless the challenger
allows it: loopback, private, link-local, multicast, shared (100.64.0.0/10),
"this network" (0.0.0.0/8), reserved (240.0.0.0/4, and 192.0.0.0/24 and
198.18.0.0/15 for protocols and benchmarking), documentation, and the IPv6
forms that carry an IPv4 address (NAT64 64:ff9b::/96, 6to4, Teredo).

What a passed challenge proves: at that time, the site's proven bytes were
answered from the advertised address within the first-byte bound. It does
not prove more. A challenge is made of ordinary requests and costs a
server nothing a reader does not, but a server can recognize one (its
source address, the absent-key path, the pattern of reads) and could
answer challengers by fetching from elsewhere while serving readers
differently, or not at all. Outcome records from other auditors, reading
from other places, are what bounds that; the first implementation has
only the publisher's.

A server's whole challenge is bounded in time (each read its first-byte
bound and ten seconds, five minutes at most); reads not made by then fail.
One run of a publisher's client challenges at most `3K + 8` servers and
leaves the rest to the next run, so advertisements made only to be
challenged cannot hold a race past its deadline in one run.

The challenger publishes an outcome record (section 5) for each challenge.
Its `token` is the bucket token an engine answered when the challenge ran.
A publisher's client skips, for one race, a server that failed in the
site's race before: its challenge, or its audits during that race's term
(below: the latest failed, or at least half did).

One address, one server: a host whose advertised URL is dialed at an
address and port that a host ranked before it is dialed at is not
challenged there and fails. The URL's host is resolved, and the scheme's
own port stands for one left out, so spellings of one origin are one
address. Nothing yet binds an advertised address to the key that
advertises it (the certificate field of section 4 is reserved for that),
and a copy can only come after what it copies. Not caught: one operator
with two keys on two ports or two addresses of one machine, and a host
that relays another's answers under an address of its own.

**Settlement.** Once `K` candidates have passed, or the publisher closes
the race with at least `t`, one transaction spends the hosting output:

| Part | Rule |
| --- | --- |
| Paid | the first `K` that passed, in rank order, whose latest advertisement is unspent by the chain's own word; a canceled one is dropped and the ranks below move up; nothing is paid unless at least `t` remain. A server is paid for having passed once: one that passed in an earlier run of the client is not read again at settlement, only checked to be still advertised |
| Amounts | `race.Payouts(satoshis, ranks paid)`: weights `sqrt(k - i + 1)`, the remainder to rank 1, summing to the hosting output exactly |
| Each output | P2PKH to the key BRC-29 derives for the host under the publisher's key (`owner`): derivation prefix `base64(C)`, suffix `base64(uint16be(rank))` |
| Fee | from another input of the publisher's; its change, when at or above the dust threshold, is the last output |
| Layout | the hosting output is input 0; the output of the `i`-th paid rank is output `i - 1` |

Before it builds a settlement or a reclaim the client asks the chain whether
the hosting output is unspent. When the chain answers that it is spent, the
client does not build. When the chain does not answer, the check is skipped:
the client builds, and the network's own word on the transaction decides.

A settlement or a reclaim is recorded before it is sent. One that mines
under another id (the same outpoints spent in the same order, the same
outputs made, other unlocking bytes) is the race's own all the same: the
client takes the id that mined as the one it sent, remits from a
settlement, and takes a reclaim's change into the wallet.

What the client does with a recorded transaction the network refused for
good depends on what the chain says spent the hosting output:

| The chain says | The client |
| --- | --- |
| nothing (no answer, or the spender is named and not served) | decides nothing: the transaction stays on record and the next run asks again |
| unspent | drops the transaction, returns its fee coin to the wallet, and keeps the dropped transaction beside the race |
| spent by a transaction of the same effect | adopts it, as above |
| spent by a transaction the race dropped earlier, or one of the same effect | adopts that one: a settlement settles the race and is remitted from, a reclaim ends it reclaimed. The transaction on record is given up and its fee coin returns to the wallet if the chain shows the coin unspent |
| spent by any other transaction | ends the race as **spent**: nothing is left to pay from or to reclaim, and the site may race again |

A race is never ended as spent on an answer the chain did not give. A
client keeps the last 8 transactions a race dropped, settlements and
reclaims together, and says so in the race's note when it stops keeping
one. A run that finds the hosting output spent compares the spender with
each of them before it ends the race, and adopts the one it matches by id
or by effect. A dropped transaction the client no longer keeps is not
known as the race's own if it mines. `bweb race reclaim` on a race that reads spent asks
the chain once more: when the output reads unspent (the spend left the
chain) and the deadline has come, the race is closed and reclaimed.

**Remittance.** Once the settlement has mined, the publisher's client sends
each payee a BRC-29 remittance, unicast, never on the plane: a `POST` to
`/.well-known/bweb/settle` at the URL of the advertisement the payee passed
at, as JSON:

| Field | Value |
| --- | --- |
| `site`, `race` | the site's id and the terms transaction's id, 64 hex digits each |
| `rank` | the payee's rank, 1 to `K` |
| `transaction` | the settlement, Atomic BEEF with its proof, standard base64 |
| `terms` | the terms transaction, Atomic BEEF with its proof, standard base64 |
| `outputIndex` | the payee's output in the settlement |
| `derivationPrefix`, `derivationSuffix` | `base64(C)` and `base64(uint16be(rank))` |
| `senderIdentityKey` | the publisher's key (`owner`), 66 hex digits |

A host takes it only when everything in it follows from the race: the terms
transaction is `race`, names `site`, is signed by the sender, who is the
site's owner, and is mined under the host's own headers; the prefix and the
suffix are the race's and the rank's, the rank 1 to `K`; the settlement
spends the race's hosting output, is mined under the host's own headers,
and its output `outputIndex` pays the key BRC-29 derives for the host with
them. A host takes a payment into its wallet once, ever: a remittance is
public data and stays valid after the host spends what it paid, so the host
keeps the outpoints it has taken and, for one it took before it kept them,
asks the chain whether it is spent. It answers `200` once the payment is in
its wallet (again `200` for one taken before), `202` for a transaction it
cannot check against its headers yet (no proof, or a block past its tip),
`400` for anything that does not follow, `405` for anything but a `POST`,
`413` past 256 KiB, `429` past 60 a minute from one address (counted once a
remittance's own parts agree), and `503` when what checks it (its headers,
its engine, its chain view) did not answer. The client sends again what was
held or not answered each time it runs for the race or its site, twelve
times at most.

Every part of a payee's derivation is public or its own, so a host that
missed its remittance still finds its output from the spend of the hosting
output alone: it derives its key for each rank from 1 to `K` and looks for
it in the spending transaction.

**Audits during the term.** A race pays a server once, when it first
passes; `term` is how long it is then expected to go on serving the site at
the address it advertises, counted from the settlement. While the term
runs, a publisher's client audits each server the race paid: the race's
own challenge (its `checkC` reads and first-byte bound) at the address the
server advertises then, its outcome record published as a race's are. A
server that no longer advertises the site fails unread, as does one that
advertises an address a server paid at a better rank is dialed at. An
audit the publisher's own store could not judge records nothing, and the
round goes on to the servers after it. A server
whose latest audit failed, or at least half of whose audits did, loses its
place in the site's next race; what it was paid stays paid. A server that
advertises only for open terms goes on advertising a site through every
term a race paid it for, closed as the race is. A race settled
before its client kept the settlement's time counts the term from the last
pass it paid for.

**A server's own terms.** A node may say what it asks to serve a site for
one term, at `/.well-known/bweb/terms` on its advertised URL, as a provider
answers its terms: `{"service": "bweb", "terms": 1, "hosting": {"minimum",
"perGiBDay", "largestSite", "minDepth"}, "location", "settle"}`. The
document informs a publisher deciding what to offer; what binds a node is
its own decision to advertise. A node that advertises by its terms does so
only while an open race of the site's owner meets them: the terms at least
`minDepth` blocks deep under its own headers, the site no larger than
`largestSite` bytes as its own store lists it, and the race's lowest paid
rank (`race.Payouts(satoshis, K)` at rank `K`) at least its price, the
larger of `minimum` and `perGiBDay` for each GiB of the site and day of the
term, rounded up. A challenge is reads, which a node answers as it answers
any reader, so the terms name no count of free samples.

**Reclaim.** A hosting output not spent by a settlement may be spent back
by its owner once `deadline` blocks have passed since it mined. The reclaim
is one input, the hosting output, and one output: the hosting output pays
its own fee, and only one too small for its fee takes another input of the
publisher's. Nothing on
the chain enforces the deadline: the hosting output is an honor escrow, as
bstore's hold output is, and a publisher that reclaims early is seen to.

## 8. Admission

A host admits a site's records on the site's topic, `tm_bweb_<site>`: the
first 56 lower-case hex digits of the site id (224 bits), so the name is 64
bytes, the most the plane's object format carries for a topic. A host is
told the full ids of the sites it takes (`BWEB_SITES`) and holds every
record's own `site` to them; a topic is never read back into an id. It
admits by the submission's own bytes and its own block
headers. No rule reads another record or anything the topic holds, so no
verdict depends on what arrived first. Every refusal is raised, never
returned as an empty admission, so a refused transaction can be submitted
again. The code is `siterec.Admit`; each refusal has a fixed label
(`siterec.Reason`).

A transaction claims one kind, by its outputs' first push after
`<key> OP_CHECKSIG`: the site token, terms or advertisement tag, or an
outcome record's magic. Outputs of more than one kind are refused (`shape`).

| Kind | BEEF | Rules, in order |
| --- | --- | --- |
| Site token | the token and its parent, each proven (bcommon `chaintoken` token shape), at most 192 KiB | one token output of 1 satoshi; the record; `site` is the topic's; locked to and signed by `derive(owner, "site")`; both proven; at seq 0 it spends exactly one output of the owner's site chain tree and `origin` is that outpoint, past it it spends the token at seq - 1 of the same chain, whose txid is `prev` |
| Terms | the transaction alone with its own minimal proof, at most 64 KiB | one terms output: the record, `site` the topic's, locked to and signed by `derive(owner, "terms")`; output `vout` is another output, the hosting output under `derive(owner, "hosting")` holding `satoshis`; proven. Both outputs are admitted |
| Advertisements | as terms | at most 64 advertisement outputs, each well formed and locked to and signed by `derive(host, "serve")`; those for the topic's site are admitted, at least one; proven |
| Outcome | the carrier and its funding tree (bcommon carrier shape), at most 80 KiB | bstore's carrier rules: one input, one output; the record, `site` the topic's; not mineable; one canonical signature push; the one-field PushDrop under `derive(auditor, "outcome")` and its signature; funded by a funding output under the same key carrying the same value |

Every input that spends an output the topic holds is retained, so no
admitted output is deleted when something spends it.

A host never synchronizes a bweb topic as unspent outputs: a site token is
admitted only with its parent, which such a sync does not carry. A host
takes a site's records as they are published, through interest.

A host that missed records is repaired by ordered replay: the host module
is a replayer (bcommon `module.Replayer`), which an overlay engine's
catch-up calls for each peer it is configured with. It asks the peer's
`ls_bweb` the questions of section 9 and answers what its own topic has not
applied, in the order to submit it:

1. The site's tokens, by seq (`tokens`). A host stores a token alone with
   its proof, so the replayer assembles each token's BEEF: the token and its
   parent, each with its minimal proof. The parent is the token at seq - 1,
   read from the host's own storage, or taken from the peer's answer and
   submitted first. When the peer's index no longer lists a predecessor (an
   index is rebuilt from the unspent rows at startup), the replayer asks for
   it by its outpoint (`token`), back to a token the host holds. The parent
   of the first token is the site's chain tree, which no host keeps: it
   comes from the chain source the module is configured with
   (`BWEB_ASSET_URL`, a node's asset API, or `BWEB_CHAIN`, `woc:main` or
   `woc:test` with `BWEB_WOC_KEY`).
2. The open terms (`terms`), then the advertisements (`ads`), then the
   outcomes (`outcomes`): a mined record alone with its own minimal proof,
   an outcome as the peer answered it.

Everything is held to the rules above before it is answered and is admitted
through the host's ordinary path. A token whose parent cannot be had is
counted as a gap and left out; the tokens above it are still answered, each
with the parent the peer gave, since a token is admitted on its own bytes. A
token the host did not admit stops what is built on it until the next walk.
What no question answers is not replayed: a first token when no chain
source serves its chain tree with a proof, terms that closed, an
advertisement that was spent or expired, and what an answer leaves out past
its 1,000 outputs. The publisher's `bweb site publish` still hands a host
the latest token.

## 9. Lookup

`ls_bweb` answers every site a host carries. A question is JSON:
`{"kind": ..., "site": "<hex>", "host": "<name>", "ad": "<txid>.<vout>", "token": "<txid>.<vout>"}`.

| Kind | Answer |
| --- | --- |
| `site` | the site's latest unspent token: its settings. None once its latest token is spent otherwise than by a successor (closed) |
| `tokens` | every token the host holds of the site, by seq |
| `host` | the latest token of each public site whose record names the host, by block. A name in a site record is a claim, not ownership: a server binds a name to a site by its own configuration |
| `terms` | terms whose `owner` is the site's owner, whose hosting output the host does not hold spent, and whose `deadline` has not come by the host's headers (the tip is below the output's height plus `deadline`, the height from which its owner may reclaim it): the open races as far as a host can know. A settlement or a reclaim carries no record a host admits (section 8), so a host learns that a race closed early only from the chain; a node holds each answer to its own chain view before it advertises for terms |
| `ads` | unspent advertisements for the site, not expired, by first sight |
| `outcomes` | outcomes for the site, newest first; with `ad`, of that advertisement |
| `ad-chain` | freeform: an advertisement's first in its renewals (`first`, `firstHeight`), its own block, whether it is spent and what renewed it |
| `token` | the site's token at the outpoint `token`, spent or not: one the index holds, else one read through the host's own storage. It is how a replayer asks for a predecessor that `tokens` no longer lists after a restart |

Every kind but `ad-chain` is answered as outputs the engine hydrates with
their proofs, at most 1,000. A renewal is an advertisement of the same host
and site with a later expiry in a transaction that spends the one it renews;
it keeps that one's first sight, which is the block of the first
advertisement of the chain. A host rebuilds the index from its unspent rows
at startup and reads a spent advertisement a renewal names through its own
storage.
