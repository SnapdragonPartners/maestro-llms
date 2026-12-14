# 0054. `bucket`: a timed-out acquire attempt is transient before COMMIT, unknown at COMMIT

- **Status:** Accepted; amends [ADR-0025](0025-bucket-distributed-limiter.md), [ADR-0046](0046-bucket-caller-transactions.md) (a lock-blocked `Acquire`) and [ADR-0052](0052-bucket-detached-leases.md)
- **Date:** 2026-12-11

## Context

`core.Wait` polls an admission attempt until it admits, refuses for good,
or the wait ends (`MaxWait` or the caller's context). Through v1.8.0 it
also ended on the first attempt that failed for any other reason. With
`bucket/postgres`, each attempt is its own transaction bounded by
`OpTimeout` (5s by default), so one stalled round trip failed the whole
`Acquire`, even with minutes of `MaxWait` left.

buggrit hit this in production (#197). About 8.5 minutes into a wait of
about 13.75 minutes for a `MaxConcurrency: 2` bucket, one attempt failed
with `set lock_timeout: timeout: context deadline exceeded` on a round trip
through the Cloud SQL Auth Proxy. The database was healthy again moments
later.

ADR-0052 §3 already separates a failed COMMIT, whose outcome is unknown
(`core.Unknown`), from a failure that rolled back. A retry is safe only in
the second case: retrying after a COMMIT that did land would hold a second
slot while the first lease sits orphaned until its TTL, which is half the
capacity of a `MaxConcurrency: 2` bucket.

## Decision

1. **`inTx` marks an `OpTimeout` expiry before COMMIT as `core.Transient`.**
   That covers `BEGIN`, `SET LOCAL lock_timeout` and the attempt body. The
   transaction rolled back, so nothing was admitted. An error is marked only
   when it is the expiry itself:
   - `inTx`'s context, built with `context.WithTimeoutCause` and a private
     cause that only its own timer sets, has expired, **and** the error is
     that expiry as database/sql and pgx report it: it wraps
     `context.DeadlineExceeded`; it is `driver.ErrBadConn`, which pgx's
     stdlib adapter returns for a statement the expired context stopped
     before it was sent; or it is `sql.ErrTxDone`, which a statement gets
     once database/sql has rolled the transaction back itself because its
     context ended. The caller's cancellation or deadline (including
     `MaxWait`, which arrives through the caller's context) sets a
     different cause and is never transient. Without the timer,
     `ErrBadConn` is a connection failure and stays terminal.
   - Or it carries SQLSTATE `55P03`: the server-side half of the same
     budget, `lock_timeout`, which `inTx` sets to `OpTimeout`. The lock
     wait starts after the client timer, so it normally fires second, but
     when it fires first it is the same stall. The package uses no
     `NOWAIT`, so `55P03` has no other source.

   Any other error stays unmarked even when the timer had fired. A
   definitive failure that races the timer (a schema error, an unknown key,
   a failed query, a server `statement_timeout`) must still end the wait,
   not be waited out and reported as a retryable refusal when `MaxWait`
   ends during the backoff. A timeout in a shape this rule doesn't know is
   left unmarked too, which ends the wait as before this ADR, the safe
   direction. In particular SQLSTATE `57014` is not matched: it is both
   lib/pq's canceled statement and a server `statement_timeout`, which only
   the message text tells apart, so a lib/pq user's timed-out attempt still
   ends the wait.
2. **COMMIT is sent only on a live attempt context, and a sent COMMIT
   that fails is Unknown.** When the body succeeds but the attempt's
   context has already ended, `inTx` doesn't call `Commit`: the deferred
   rollback runs, so nothing committed. That is Transient when the
   attempt's own timer ended it, and an unmarked error, reported by
   `core.Wait` as the ended wait, when the caller's context did. A
   COMMIT that is sent and fails stays `core.Unknown`, even when
   `OpTimeout` fired during it, and ends the wait as before. Unknown wins
   over Transient: `core.IsTransient` is false for any error that is also
   Unknown, whichever marker is outermost.
3. **`core.Wait` waits out a transient attempt like a "doesn't fit yet"
   result**: it backs off on the same jittered schedule and polls again.
   The attempt carries no `RetryAfter` hint. An earlier refusal's hint is
   kept for an ended wait to report, but it is stale, so it doesn't cap the
   sleep after a transient attempt.
4. **`core.MaxTransient` (3) transient attempts in a row end the wait**
   with the last attempt's error, so a database that keeps timing out still
   fails within about three `OpTimeout`s plus the backoff between them,
   and the caller can fall back. Any
   other outcome (a refusal, an admission) resets the count. `MaxWait` and
   the caller's context still end the wait as a `*bucket.LimitError`,
   during a transient attempt or its backoff.
5. **Every other error still ends the wait at once**: a schema error, a
   refused connection, a failed query, an unknown key.

## Scope

- **`Adjust`, `Release`, `Ensure` and the detached-lease calls are
  unchanged.** They run through the same `inTx`, so their errors carry the
  marker, but nothing reads it outside `core.Wait`: each is still one
  attempt. `AdjustLease` is deliberately at most once (ADR-0052 §4), and a
  retried adjust faces the same unknown-outcome question; the production
  failure was in the acquire wait only.
- **`bucket/remote` is unchanged.** Its holder-side `try` marks every
  backend error that isn't a refusal `core.Unknown` (ADR-0052 §3), because
  the holder can't tell what happened on the serving side, and Unknown
  wins. So a transient stall on the serving side's database still ends the
  holder's wait. Fixing that needs `TryAcquireDetached` to report a
  pre-COMMIT timeout differently (for example as a temporary refusal, which
  the holder already retries, with its own bound on retries in a row). That
  changes the serving side's contract and is left for a separate issue.
- **`bucket/memory`** never returns a backend error, so nothing changes.
- **No API change.** `core` is internal; the marker is unexported.

## Consequences

- An `Acquire` on `bucket/postgres` survives up to two timed-out attempts
  in a row, for timeouts in a recognized shape (decision 1). A database
  that times out that way on every attempt fails the wait after about
  `3 × OpTimeout` plus backoff instead of one `OpTimeout`.
- An error returned after three transient attempts reads `3 attempts in
  a row failed: <last error>` (the last error carries its own `bucket: `
  prefix), and still unwraps to the driver's error.
- A long-held bucket row lock (for example an admin transaction holding
  `LockLimits`) now costs a waiting `Acquire` up to three `OpTimeout`s plus
  backoff, not one, before it fails, when the timeouts come back in a
  recognized shape (decision 1) and `MaxWait` or the caller's context
  doesn't end the wait sooner.

## References

- #197; ADR-0025 (the Postgres limiter and `OpTimeout`); ADR-0052 §3 (an
  unknown outcome is never a refusal).
- `bucket/internal/core` (`Transient`, `IsTransient`, `MaxTransient`,
  `countTransient`, `Wait`); `bucket/postgres` (`inTx`, `preCommit`,
  `isLockTimeout`); README "Shared limits" notes.
- Tests: `core`'s `TestWaitRetriesTransient`, `TestWaitTransientInARow`,
  `TestWaitUnknownWinsOverTransient`, `TestWaitTransientThenWaitEnds`,
  `TestWaitTransientIgnoresStaleHint`;
  `postgres`'s `TestInTxMarksOpTimeoutBeforeCommit`,
  `TestInTxCallerContextNotTransient`, `TestInTxCallerContextBeforeCommit`
  (a fake driver, no database),
  `TestAcquireOutlastsTimedOutAttempt`, `TestAcquireEndsAfterTransientInARow`.
