# TLS sorted-set benchmarks

This implements the client integration for [issue 17](https://github.com/redis-performance/redis-zbench-go/issues/17).
Build with Go 1.25 or later. The binary uses Go's `crypto/tls`, not the server's
OpenSSL installation; Radix remains pinned to v3.8.1.

## Transport options

| Option | Meaning |
| --- | --- |
| `--tls` | Enable certificate and hostname verification. Without it, the existing plaintext Radix dial path is used. |
| `--cacert FILE` | PEM trust roots; defaults to system roots. |
| `--cert FILE --key FILE` | Optional mTLS client identity; both files are required together. |
| `--tls-groups X25519` | Offer only classical X25519. |
| `--tls-groups X25519MLKEM768` | Offer only hybrid X25519MLKEM768; no classical fallback. |
| `--tls-version TLSv1.3` | Set both minimum and maximum protocol to TLS 1.3. |
| `--tls-ciphersuites TLS_AES_128_GCM_SHA256` | Reject a different negotiated TLS 1.3 suite before AUTH or workload commands. This is a check, not a Go TLS 1.3 preference setting. |
| `--tls-percentiles 50,99,99.9` | Requested successful-handshake latency percentiles, in microseconds. The default is `50,99,99.9`. |
| `--server-metadata TEXT` | Operator-supplied server build, TLS library/provider, architecture and other experiment metadata. |

TLS-specific options require `--tls`. The common module validates groups, exact
versions, suite names and percentile values before dialing. Explicit groups or
an expected suite imply exact TLS 1.3 when no version is supplied. Group lists
separated by commas or colons are accepted, but **use one group per comparison
run**: offering both allows negotiation of either and is not a strict hybrid run.
Ordinary `--tls` with empty settings keeps Go's protocol and group defaults while
still recording every handshake. Optional mTLS does not replace server hostname
verification. For clusters, every address advertised by `CLUSTER SLOTS` must be
reachable and covered by its server certificate's DNS/IP SANs.

## Matched commands against an existing server

Use a dedicated benchmark keyspace. These commands connect to an existing
endpoint; they do not start, reconfigure or flush the server. `load` writes keys
named `zbench:{slot-tag}:number`. Prepare authorization, credentials and capacity
for those writes before running it.

The endpoint must have TLS 1.3, the same classical server certificate and one
fixed suite for both runs. Its configured groups must allow both X25519 and
X25519MLKEM768. For a compatible Redis/OpenSSL build, the relevant server settings
are `tls-protocols TLSv1.3`, `tls-ciphersuites TLS_AES_128_GCM_SHA256`, and
`tls-groups X25519MLKEM768:X25519`. Confirm support in the deployed server rather
than assuming a Redis version alone implies hybrid support.

Inspect an existing endpoint with its TLS-capable `redis-cli`:

```bash
redis-cli -h redis.example.net -p 6379 --tls --cacert ca.pem \
  --cert client.pem --key client.key INFO server
redis-cli -h redis.example.net -p 6379 --tls --cacert ca.pem \
  --cert client.pem --key client.key CONFIG GET \
  tls-protocols tls-ciphersuites tls-groups tls-auth-clients
```

If ACLs prohibit CONFIG/INFO, obtain equivalent evidence from the operator.
Record the exact Redis commit/build and its linked TLS library/provider on the
**server host** (for example `redis-server --version`, the matching
`openssl version -a` and `openssl list -providers`). An unrelated OpenSSL binary
on the client is not evidence of the server's crypto stack.

The following Bash commands keep the endpoint, verified ECDSA/RSA certificate,
AEAD, workload, seed, pool sizes and request count fixed. Substitute actual
operator-confirmed metadata. Omit the client certificate/key pair only if the
server does not require mTLS. Add `-a "$REDIS_PASSWORD"` to `common` if needed;
the benchmark does not print that password.

```bash
common=(-h redis.example.net -p 6379
  --tls --cacert ca.pem --cert client.pem --key client.key
  --tls-version TLSv1.3 --tls-ciphersuites TLS_AES_128_GCM_SHA256
  --tls-percentiles 50,99,99.9,100
  --server-metadata 'Redis commit=<commit>; OpenSSL=<linked version>; provider=<provider>; arch=<server architecture>'
  -r 100000 -r-start 0 -c 10 -pipeline 10 -random-seed 12345)

# Populate once, then use the same data for both query runs.
./redis-zbench-go "${common[@]}" --tls-groups X25519 \
  -mode load -key-elements-min 100 -key-elements-max 101 -d 16

for group in X25519 X25519MLKEM768; do
  ./redis-zbench-go "${common[@]}" --tls-groups "$group" \
    -mode query -query zrange-byscore -n 100000 -print-histogram \
    > "query-${group}.log" 2>&1
done
```

Repeat the pair in alternating order and compare handshake statistics separately
from pipeline latency and completed commands/second. No performance conclusion
should be drawn from these example runs alone.

## Workload-specific scenarios

* **Load:** run the same `-mode load` command once per group against an identically
  restored starting dataset. Repeated ZADD on an already populated keyspace is an
  update workload, not a fresh insertion workload. On an existing server without
  snapshot reset, first populate once and then compare matched update passes
  with the same seed. Do not silently compare first insertion with later updates.
* **Score queries:** use the prepopulation above, then compare `zrange-byscore`
  and `zrange-byscore-rev` in separate matched pairs. Both return all members with
  scores in `[0,1]`, the range generated by this loader.
* **Lex queries:** use `-query zrevrangebylex` on a separately prepared dataset
  whose members all have the same score. Redis lex ordering is only meaningful
  for equal scores; the default loader uses random scores. The query chooses a
  seeded letter as its inclusive maximum and `-` as its minimum.
* **Transactions:** add `-multi` to both query commands. Each pipeline uses one
  MULTI/EXEC transaction and reports actual EXEC replies. MULTI/EXEC control
  commands are excluded from sorted-set operation counts. `-multi` applies to
  query mode, as before.
* **Pipelining:** compare both groups with the same `-pipeline` and `-c`. Final
  batches are shortened to hit the exact requested count. Cluster queries keep
  each batch within one hash slot. Cluster loads visit keys in slot order and
  shorten batches at slot boundaries; the configured pipeline is a maximum,
  and a keyspace with fewer than 16,384 keys has one key per slot.
* **OSS cluster:** append `--oss-cluster` to the shared arguments and use a
  reachable seed node. Set the same protocol, certificate policy, suite and
  supported groups on **every node**, including replicas. The client factory
  covers discovery, per-node pools, topology updates and socket replacement.
  `-c` is the pool size per node, not a global physical connection count.
* **Connection churn:** on a disposable deployment, an operator can close a
  known benchmark socket using `CLIENT KILL ID <id>` through a separate admin
  connection. Radix can refill it through the same measured factory. An in-flight
  command may fail, in which case this tool terminates and prints partial
  statistics; it does not silently replay ambiguous writes. The integration
  tests deliberately kill identified sockets, recover each pool, and check its
  replacement handshake before continuing commands.

For a matched query transaction pair against the already populated server:

```bash
for group in X25519 X25519MLKEM768; do
  ./redis-zbench-go "${common[@]}" --tls-groups "$group" \
    -mode query -query zrange-byscore-rev -multi -n 100003 \
    > "transaction-${group}.log" 2>&1
done
```

For matched **update** load passes, after prepopulation with the same element
range and size:

```bash
for group in X25519 X25519MLKEM768; do
  ./redis-zbench-go "${common[@]}" --tls-groups "$group" \
    -mode load -key-elements-min 100 -key-elements-max 101 -d 16 \
    > "load-update-${group}.log" 2>&1
done
```

## What the reports mean

The recorder wraps TLS exactly once, between TCP dialing and Radix `NewConn`.
Authentication and Redis commands follow the measured handshake. It retains
Radix's ten-second connect/read/write timeout defaults. Plaintext uses
`radix.Dial` unchanged. One recorder is shared across all pools for a run.

Requested settings are printed separately from the **first** negotiated
protocol, suite, group and server certificate public-key algorithm. Go 1.25
exposes the actual group through `tls.ConnectionState.CurveID`; unavailable
values are explicitly labelled by the module. The client disables session
caching by default, so normal runs use full handshakes. The recorder still
separates full and resumed outcomes. A hybrid exchange does not make the
classical certificate post-quantum authenticated.

Handshake latency excludes TCP connect and Redis commands. TCP failures,
handshake failures and negotiated-suite mismatches have separate counters.
Successful-handshake percentiles include full and resumed handshakes; failed
handshakes are counted without contributing latency samples. A suite mismatch
is a completed handshake plus a suite-validation failure, not a TLS protocol
failure. With TLS 1.3, server rejection of a missing/untrusted mTLS identity may
arrive on the first Redis read even when the client's handshake returned
success; the ensuing connection/AUTH error is still fatal.

The total report and bounded one-second completion buckets come from the common
module. Buckets are relative to recorder initialization, retain up to 60 seconds
of outcomes, and show omitted earlier outcomes separately. They are emitted at
completion, not streamed live. Sparse buckets do not imply a continuous
connection rate. Pool startup, expansion and refills all count as **physical
handshakes**. Extra handshakes are not labelled as logical reconnects: pool
expansion alone can create them. The program does not invent a reconnect count.

`N/A` means too few successful observations for a requested percentile. For
example p99 requires 100 observations and p99.9 requires 1,000; a ten-connection
pool cannot support either tail. `max` is the observed maximum; p100 uses the
histogram's quantized percentile. Command samples do not increase the handshake
sample count. Configure `--tls-percentiles` to suit the actual number of
connections, rather than reporting unsupported tails as precise values.

Workload latency is per completed pipeline, not per handshake or per individual
command. Issued counts include submitted sorted-set operations; completed counts
include fully successful batches. An errored pipeline may have partially
executed on Redis, so the exact server-side completion count is unknown in that
case. Redis/action errors are counted per failed batch. Workers stop on a
terminal error or cancellation; pools are closed before final TLS statistics
are printed, and the fatal error is printed afterward. No handler can report
after SIGKILL or process termination that bypasses Go cleanup.

Client toolchain, architecture, Radix version, session policy and workload
parameters are printed. INFO provides server version/build/architecture when
permitted. Standard Redis INFO does not reliably expose the linked TLS library
or provider, so these must be supplied with `--server-metadata`; unavailable
metadata is explicitly noted. Measurements aggregate all endpoints, and the
negotiated summary describes only the first connection. For heterogeneous
clusters, capture per-node server configuration and independent evidence as
well as this report.

## Integration tests

Use the existing `make test` target and Go's standard `testing` package:

```bash
REDIS_SERVER=/absolute/path/to/redis-server make test
make build
```

Tests create per-run CA, ECDSA server and client certificates and launch isolated
Redis processes on ephemeral loopback ports. No existing database or port 6379
is used. `redis-server` on PATH is used if `REDIS_SERVER` is unset; integration
tests explicitly skip when neither is available. An explicitly configured but
incompatible executable fails the tests. The TLS module's Go handshake tests
run without Redis.

The workflow builds OpenSSL 3.5.4 and Redis commit
`58954a2c900ad7456b1e65365e450a059faee9e4` with TLS enabled from checksum-pinned
source archives. This Redis revision supports `tls-groups`; the released 8.6
source does not. No Redis source changes are required. The server-side group,
protocol and suite are independently verified with CONFIG GET in the tests.

Coverage includes both single-group endpoints with the same CA/certificate,
standalone and three-primary cluster load/query phases, score and lex commands,
transactions, pipelining, sorted-set results and exact counts, authenticated
plaintext, ordinary TLS, per-node forced socket replacement, incompatible
groups, invalid settings, CA/hostname/mTLS failures, suite mismatch, TCP failure,
Redis errors, cancellation, and partial statistics preceding an actual fatal
CLI exit. It does not claim production latency measurements, replica failover,
slot migration under active writes, or a full deployment compatibility matrix.

Use `--tls-json-out PATH` to save the aggregate handshake report, observed
negotiation, and per-second buckets on success or a workload error. Nullable
percentiles are JSON `null` when their row has too few observations.
