# 0055. `mcpserver.BoundedVerifier`: bound what bogus tokens can cost

- **Status:** Accepted; extends [ADR-0050](0050-mcp-server.md) §7
- **Date:** 2026-12-19

## Context

`mcpserver` calls the app's `TokenVerifier` for every request that carries a
bearer token, and anyone on the internet can send one. When checking a token
costs a call to an identity provider or a database, a flood of made-up
tokens spends that capacity. gateway-mcp built the bounds into its Google
verifier (its ADR-0003 decision 3). Morris (morris#939) needs them for
tokens it checks in its own Postgres (#216).

The two want opposite caching. The gateway caches an accepted token until
it expires, because Google is the only place it can be revoked. Morris
revokes grants itself, and a revoked grant or suspended user must be cut off
on the next call, so it wants accepted tokens looked up every time.

That breaks the gateway's design as written. It rate-limits every cache
miss. With no cache every call is a miss, so either the limit is set high
enough for all real traffic, and no longer bounds a flood, or a flood uses
it up and locks out the users already connected.

## Decision

```go
func BoundedVerifier(lookup TokenLookup, opts BoundOptions) TokenVerifier

type TokenLookup func(ctx context.Context, token string) (TokenInfo, error)
```

1. **Tokens accepted before skip the limits.** The verifier remembers which
   tokens the lookup has accepted, until each one's `Expiration`. One
   without an expiration (`Auth.AllowMissingExpiration`) stays known for an
   hour after its last lookup, or for `AcceptedTTL` if that is longer. Their
   lookups don't count against the rate or the number in flight; every other
   token's do. A made-up token can't be among them, so the limits bound
   exactly the traffic that is unproven. Lookups for known tokens are still
   bounded by the merging below: at most one in flight per token.
2. **Accepted tokens are looked up on every request by default**
   (`AcceptedTTL` zero). Being known is not being accepted: it spares a
   token the limits, never the lookup. An app that prefers fewer lookups
   sets `AcceptedTTL`, which is then the longest a revoked token keeps
   working, and never runs past the token's own expiry. It counts from when
   the lookup started, since the answer may be that old.
3. **Rejected tokens are remembered for `RejectedTTL`**, one minute by
   default, so repeating one costs nothing. Only an error wrapping
   `ErrInvalidToken` counts as a rejection. Any other error is the server's
   and is never remembered. The gateway used five minutes; a shorter time
   limits the harm when a lookup wrongly rejects a token that has only just
   been issued.
4. **Limits fail fast.** A lookup refused by the rate (20 at once, then 10
   a second) or by the number in flight (8) returns `ErrVerifierBusy`,
   which `mcpserver` answers with a 500 and reports to `OnError`. A 401
   would tell a client to throw away a token that may be good. A token over
   4 KiB is rejected without a lookup. A lookup gets 5 seconds, and no
   request waits longer than that for one, even if it ignores its context.
   Its late answer is then discarded, and it keeps its slot, and its token's
   single lookup, until it returns, so stuck lookups can't pile up.
5. **Simultaneous requests with one token share a lookup.** It runs without
   any caller's cancellation, so one caller leaving doesn't fail the
   others, and a caller that leaves returns at once. Because the result is
   shared, the lookup is not given a request: `TokenLookup` differs from
   `TokenVerifier` (which #216 proposed) for that reason. A request that
   joins a lookup already running gets its answer, so a revocation made in
   that moment shows on the request after.
6. **Rejections go to `OnReject`** as a `*RejectedError` with a fixed
   reason. The lookup's error text is dropped, since it might quote the
   token; a lookup that wants a reason reported returns a `RejectedError`
   itself. The app limits how often it logs them.
7. **A panic in the lookup** is raised again in each waiting request's
   goroutine, where net/http recovers it, as it does for a plain
   `TokenVerifier`. On the lookup's own goroutine it would end the process.
   Its text carries the type of the panic's value and the stack, never the
   value: net/http logs it, and the value might quote the token.
8. **One place handles what the lookup hands back.** Classifying its error
   and describing its panic can run the app's own methods (`Is`, `As`,
   `Error`), which can panic or contradict themselves. All of it happens
   once, on the shared lookup's goroutine, behind the recovery. The requests
   waiting for it get a plain result. A server error reaches them, and
   `OnError`, as a new error with its text, which doesn't unwrap to the
   app's: requests share it, and anything that walks an error's chain would
   call those methods again, from several requests at once. A lookup that
   needs the error's type handles it itself. An error is the token's fault only if
   `errors.Is` finds `ErrInvalidToken`.

Tokens are kept only as SHA-256 hashes. Each table holds at most 4,096
entries; a full one drops its expired entries, then an arbitrary one.

## Consequences

- Morris uses the defaults with a lookup against its grants: a revocation
  shows on the next call. gateway-mcp's verifier becomes a lookup with its
  Google policy, and sets a long `AcceptedTTL`.
- The state is per process. On several instances the limits multiply by
  the instance count. After a restart no token is known, so the first
  request of each counts against the limits, and a flood at that moment can
  fail it with a 500 until it gets through once.
- During a flood a newly issued token can be refused the same way. The
  clients already connected are not affected.
- A token the lookup accepts but `mcpserver` then refuses (wrong audience,
  say) still becomes known. Only the app's own issuer can produce one, and
  its lookups are still merged.
- With `AcceptedTTL` unset, every request costs a lookup.
- `golang.org/x/time` becomes a direct dependency of the `mcp` module. It was
  already in its graph through the go-sdk.

Rejected alternatives:

- **One limit on every lookup**, as #216 describes. See the context.
- **`golang.org/x/sync/singleflight`**, which gateway-mcp uses. Its `DoChan`
  keeps a channel for every caller until the lookup returns, so requests
  joining a stuck lookup grow memory even after they leave, and it rethrows
  a panic on a goroutine of its own. Here the callers share one channel, and
  whether to look up, join or refuse is decided under one lock.
- **Cache accepted tokens by default.** It would make delayed revocation
  something an app has to notice and turn off.
- **Wait for a slot instead of failing.** A flood would then hold
  connections and goroutines, the cost this is meant to bound.
- **Limit by client address.** Behind a proxy the address is the proxy's or
  comes from a header the client can set. That belongs to the app or its
  load balancer, in front of `Handler`.
- **Hold the state in shared storage.** It would add the database call the
  bounds exist to avoid.

## References

- #216; morris#939; ADR-0050 §7 (the resource server and `TokenVerifier`);
  gateway-mcp's ADR-0003 decision 3 (the bounds this generalizes).
- `mcp/mcpserver/bounded.go`: `BoundedVerifier`, `TokenLookup`,
  `BoundOptions`, `RejectedError`, `ErrVerifierBusy`; `mcp/mcpserver/auth.go`
  (`TokenVerifier`, `ErrInvalidToken`).
- Tests: `mcp/mcpserver/bounded_test.go`, notably `TestBoundedFlood` and
  `TestBoundedRevocation` (decisions 1 and 2), `TestBoundedStuckLookup` (4),
  `TestBoundedMerged` (5), `TestBoundedPanic` (7) and
  `TestBoundedErrorInspectedOnce` (8).
