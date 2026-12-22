# Worker inputs and the persistent cache

## Who decides which bytes a job may read?

| Component | Responsibility |
| --- | --- |
| Lake | Select dependencies, construct the commands, check traces, restore artifacts and signal completion. |
| Lake driver | Describe file access for distribution and order ready jobs. It needs no notification when Lake reuses or restores a file. |
| Stub on the head | Finish one successful try, install all outputs, journal them and deliver diagnostics. Only then send the producer its output ticket back. |
| Worker | Keep a per-attempt inventory. Expose the accepted outputs to peers and prevent a late producer from overwriting an input. |
| Coordinator | Suggest locations and assign work. A location can be stale. The receiving worker checks the source. |
| Persistent input cache | Reuse bytes across attempts by size and SHA-256. Off by default. |

The stub confirms a tool result before it returns to Lake. Lake can still
reject the result or fail the build. The Lake driver waits for Lake's job to
finish before it releases dependents. Peer discovery, native pack retention and
final cache publication are separate operations.

## First-use verification

Before a job reads an input, for example `A.olean`, the worker needs one of
these kinds of evidence:

* **Accepted producer.** The head returned the ticket for this exact output
  set. The worker can use its own file without reading it again.
* **Fresh transfer.** When the worker lacks a copy and the persistent store
  is off, fetch the head's file or an accepted peer copy. Check the decoded
  size and install the complete file atomically. This skips SHA-256.
* **Inherited file or persistent store.** Ask the head for the current size
  and SHA-256. Verify local bytes before reuse. On a miss, verify the transfer
  against the same identity. A configured persistent store also needs this
  identity for a new entry. The head reads and hashes the file for each such
  request.

The worker remembers accepted, transferred and verified inputs for this
attempt. A failed or unconfirmed run leaves tentative outputs. Another try
may replace them. Claiming one as an input revokes the whole ticket and
forces replacement or content verification. A claim that races a running
producer fails. A lost confirmation costs an opportunity to reuse bytes.
It cannot cause a second execution of the committed job.

This contract assumes a trusted build and transport, a private workspace
per worker and one immutable value per artifact path once Lake exposes
it to consumers. A size check catches truncation and excess data. It cannot
detect same-size corruption or an external writer. A worker restart loses
the inventory. Existing files then need verification again.

The head worker shares Lake's files. Pinned sources and tools, translated
setup files, closure nodes and finalized traces have their own rules.
Workers use [output acceptance](SPEC.md#56-acceptoutputs) for new jobs.

## Enable the cache

Set the limits on `cuenca-host` and use the
[offline execution profile](SERVICE-CONTRACTS.md#offline-compiler-execution).
Any nonzero limit turns the cache on. `cuenca-host` then requires a positive
value for all three limits.

| Flag | Limit |
| --- | --- |
| `--input-cache-max-bytes` | Total raw input bytes in this cache key's store. |
| `--input-cache-max-entries` | Total raw input files in this cache key's store. |
| `--input-cache-min-free-bytes` | Free space to keep on the cache filesystem before an optional write. |

`cuenca-host` places the cache at `STATE/worker-input-cache/CACHE_KEY`. `STATE`
is its `--state` directory, and `CACHE_KEY` is the cache key of the worker's
workspace. It passes the path and limits to each worker it starts. A directly
launched `worker` takes the same limits and an `--input-cache` path that is
absolute, clean and free of symbolic links. Its free-space reserve can be 0.
It requires a workspace description with a cache key and offline
execution, and a head worker refuses the cache. The cache must not overlap the
workspace, the Lake directory, the toolchain, the executor root filesystem or
the native cache outbox.

## Reuse and retention

Only raw compiler inputs are eligible: files that end in `.olean`,
`.olean.private`, `.olean.server`, `.ilean`, `.ir`, `.irsig`, `.ir.sig`, `.c` or `.bc`.
The stub asks the worker about eligible inputs that its precheck reports
missing (`POST /input-cache`, at most 1,024 inputs and 1 MiB per lookup). The
head supplies each input's size and SHA-256 digest
([SPEC.md](SPEC.md#6-blob-endpoints-http2-cleartext)). The worker verifies both
before it restores cached bytes or installs a verified transfer. A file with
different bytes at the same path has a different cache identity.

A verified inventory rejects unknown artifact types in the import graph.
The worker installs a private reflink or independent file copy. Separate
inodes prevent hard-link aliasing between the workspace and the store. A lookup
restores at most eight inputs at the same time, the same limit as the stub's
transfers for one job. The cache survives workspace release and can serve later
builds on the same host and cache key. Misses, including corrupt entries, use
the usual peer or head transfer. A failed cache write leaves a verified
transfer usable.

## Shared transfers

Concurrent jobs can share a transfer from the head or a peer. For a fresh
transfer the key is the destination path within this attempt. A transfer
that requires verification has a separate key and can also share work
with a cache lookup. Setup files are private.

* A verified transfer is keyed by its destination path, digest and size. A
  request joins only a transfer of its exact declared identity. Another digest
  or size at the same path does not join it; the last atomic rename wins.
* The first request leads, inside its own request. It tries the persistent
  cache, then opens its own source: the upload body or the peer `GET`. It marks
  the destination fresh before the other requests resume.
* The other requests wait, each with its own cancellation. When the leader
  succeeds they report `shared`. When it fails, is cancelled or panics, one of
  them leads with its own source.
* A request with a digest waits at most one minute. After that, an upload or
  peer fetch installs from its own source, and a lookup reports a miss. Fresh
  transfers wait until completion or cancellation.
* A lookup only restores. A miss releases its turn at once and reserves
  nothing for a later upload.
* The shared transfer ends when the leader returns. The separate record
  of ready paths lasts for the attempt.

The worker's shutdown summary counts the requests and bytes of each origin:
`inputs_received`, `inputs_restored` and `inputs_shared`. The stub's job log
reports `upload_restored` and `upload_shared` uploads, whose bodies it did not
send; `bytes_up` and `upload_bytes` count only files whose bodies the worker
read. All of these, and the worker's `bytes_uploaded_in`, are logical bytes:
decoded file sizes, not the compressed bytes on the wire. Measure wire traffic
at the network interface.

`input_cache_hits` also counts lookups that joined another request's transfer,
so it is not a count of persistent cache restores; the origin counters separate
the three sources.

## Store limits

The store is divided into shards, `min(64, entries/1024, bytes/1 GiB)` of them
and at least one. Each shard has a byte and entry budget. When it needs space,
it evicts its oldest stored entries first, down to 15/16 of its budget. Reads
leave that order intact. The free-space check is advisory because other writes
can occur at the same time. Host disk admission limits apply separately.

The cache directory records its byte and entry limits when it is first opened.
Processes that share it must use those limits. A layout mismatch disables the
worker's cache and logs a warning. To change these limits, drain the workers
that use the directory and start with an empty cache.
