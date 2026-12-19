package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-llms/bucket"
	"github.com/SnapdragonPartners/maestro-llms/bucket/internal/core"
)

// These tests need no database: a fake driver stalls or fails one step of
// inTx, so every point before COMMIT, and COMMIT itself, can be timed out
// (#197).

// stallConn fails the named step: with err when set, otherwise by blocking
// until the statement's context ends (a stalled round trip) and returning
// stallErr, or the context's error when that is nil.
type stallConn struct {
	err         error
	stallErr    error
	commitErr   error         // what the driver's COMMIT returns
	step        string        // "begin" or "set"; anything else fails nothing
	commitStall time.Duration // how long the driver's COMMIT takes
	commits     atomic.Int32  // COMMITs the driver received
}

func (c *stallConn) fail(ctx context.Context) error {
	if c.err != nil {
		return c.err
	}
	<-ctx.Done()
	if c.stallErr != nil {
		return c.stallErr
	}
	return ctx.Err()
}

func (*stallConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake: no Prepare") }
func (*stallConn) Close() error                        { return nil }
func (*stallConn) Begin() (driver.Tx, error)           { return nil, errors.New("fake: use BeginTx") }

func (c *stallConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	if c.step == "begin" {
		return nil, c.fail(ctx)
	}
	return fakeTx{c}, nil
}

func (c *stallConn) ExecContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	if c.step == "set" {
		return nil, c.fail(ctx)
	}
	return driver.RowsAffected(0), nil
}

type fakeTx struct{ c *stallConn }

func (t fakeTx) Commit() error {
	t.c.commits.Add(1)
	time.Sleep(t.c.commitStall)
	return t.c.commitErr
}

func (fakeTx) Rollback() error { return nil }

type stallConnector struct{ c *stallConn }

func (s stallConnector) Connect(context.Context) (driver.Conn, error) { return s.c, nil }
func (stallConnector) Driver() driver.Driver                          { return stallDriver{} }

type stallDriver struct{}

func (stallDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fake: use the connector")
}

// sqlStateErr is a database error with a SQLSTATE, as pgx and lib/pq give.
type sqlStateErr string

func (e sqlStateErr) Error() string    { return "fake: SQLSTATE " + string(e) }
func (e sqlStateErr) SQLState() string { return string(e) }

// fakeOpTimeout leaves BEGIN and SET LOCAL ample time under -race and load,
// so only the step a case stalls can run it out.
const fakeOpTimeout = 250 * time.Millisecond

func fakeLimiter(t *testing.T, c *stallConn) *Limiter {
	t.Helper()
	db := sql.OpenDB(stallConnector{c})
	t.Cleanup(func() { _ = db.Close() })
	return &Limiter{db: db, cfg: Config{OpTimeout: fakeOpTimeout}.withDefaults()}
}

// TestInTxMarksOpTimeoutBeforeCommit: OpTimeout expiring at BEGIN, SET LOCAL
// lock_timeout or in the attempt body, or the server's lock_timeout, is
// Transient; the same expiry at COMMIT is Unknown and never Transient. A
// definitive error that comes back after the timer fired stays unmarked.
func TestInTxMarksOpTimeoutBeforeCommit(t *testing.T) {
	stallBody := func(ctx context.Context, _ Tx) error { <-ctx.Done(); return ctx.Err() }
	// afterTimer returns err once OpTimeout has fired: a reply that raced it.
	afterTimer := func(err error) func(context.Context, Tx) error {
		return func(ctx context.Context, _ Tx) error { <-ctx.Done(); return err }
	}
	ok := func(context.Context, Tx) error { return nil }
	for _, tc := range []struct {
		fn        func(context.Context, Tx) error
		conn      *stallConn
		name      string
		commits   int32
		transient bool
		unknown   bool
	}{
		{name: "begin", conn: &stallConn{step: "begin"}, fn: ok, transient: true},
		{name: "set lock_timeout", conn: &stallConn{step: "set"}, fn: ok, transient: true},
		{name: "body", conn: &stallConn{}, fn: stallBody, transient: true},
		{name: "server lock_timeout", conn: &stallConn{}, fn: func(context.Context, Tx) error {
			return sqlStateErr("55P03")
		}, transient: true},
		// The body finishes, but only after OpTimeout: COMMIT is not sent.
		{name: "timer before commit", conn: &stallConn{}, fn: func(ctx context.Context, _ Tx) error {
			<-ctx.Done()
			return nil
		}, transient: true},
		// A COMMIT that was sent and failed may have committed.
		{name: "commit fails", conn: &stallConn{commitErr: errors.New("connection reset")}, fn: ok, unknown: true, commits: 1},
		// Even when the attempt's own timer fired during it: Unknown wins.
		{name: "commit outlasts the timer", conn: &stallConn{commitStall: 2 * fakeOpTimeout, commitErr: errors.New("ack lost")},
			fn: ok, unknown: true, commits: 1},
		// pgx sends COMMIT under the attempt's context, so a sent COMMIT can
		// fail with the expiry itself. That must not read as "not sent": a
		// retry after a COMMIT that landed would hold a second lease.
		{name: "sent commit fails with the expiry", conn: &stallConn{
			commitStall: 2 * fakeOpTimeout,
			commitErr:   fmt.Errorf("timeout: %w", context.DeadlineExceeded),
		}, fn: ok, unknown: true, commits: 1},
		{name: "refused at begin", conn: &stallConn{step: "begin", err: errors.New("connection refused")}, fn: ok},
		{name: "failed query", conn: &stallConn{}, fn: func(context.Context, Tx) error {
			return sqlStateErr("42P01")
		}},
		// pgx's stdlib adapter: a statement the expired context stopped
		// before it was sent.
		{name: "bad conn after the timer", conn: &stallConn{}, fn: afterTimer(driver.ErrBadConn), transient: true},
		{name: "bad conn at set lock_timeout after the timer", conn: &stallConn{step: "set", stallErr: driver.ErrBadConn}, fn: ok, transient: true},
		{name: "bad conn without the timer", conn: &stallConn{}, fn: func(context.Context, Tx) error {
			return driver.ErrBadConn
		}},
		// database/sql rolls the transaction back itself once its context
		// ends; the body's next statement then gets sql.ErrTxDone.
		{name: "statement after database/sql's own rollback", conn: &stallConn{}, fn: func(ctx context.Context, tx Tx) error {
			<-ctx.Done()
			for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
				_, err := tx.Exec(context.WithoutCancel(ctx), "SELECT 1") // a live context: only the tx is done
				if errors.Is(err, sql.ErrTxDone) || time.Now().After(deadline) {
					return err
				}
			}
		}, transient: true},
		{name: "tx done without the timer", conn: &stallConn{}, fn: func(context.Context, Tx) error {
			return sql.ErrTxDone
		}},
		// 57014 is both lib/pq's canceled statement and a server
		// statement_timeout; it can't be told apart, so it stays terminal.
		{name: "canceled statement after the timer", conn: &stallConn{}, fn: afterTimer(sqlStateErr("57014"))},
		{name: "schema error after the timer", conn: &stallConn{}, fn: afterTimer(schemaErr(sqlStateErr("42P01")))},
		{name: "unknown key after the timer", conn: &stallConn{}, fn: afterTimer(bucket.UnknownKey("k"))},
		{name: "plain error after the timer", conn: &stallConn{}, fn: afterTimer(errors.New("bad row"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fakeLimiter(t, tc.conn).inTx(context.Background(), tc.fn)
			if err == nil {
				t.Fatal("inTx succeeded")
			}
			if core.IsTransient(err) != tc.transient || core.IsUnknown(err) != tc.unknown {
				t.Fatalf("inTx = %v: transient %v, unknown %v; want %v, %v",
					err, core.IsTransient(err), core.IsUnknown(err), tc.transient, tc.unknown)
			}
			if n := tc.conn.commits.Load(); n != tc.commits {
				t.Fatalf("driver received %d COMMITs, want %d", n, tc.commits)
			}
		})
	}
}

// TestInTxCallerContextNotTransient: an attempt ended by the caller's
// context (cancellation, or a deadline shorter than OpTimeout, like MaxWait)
// is never Transient; core.Wait reports it as the ended wait.
func TestInTxCallerContextNotTransient(t *testing.T) {
	// Each context ends while its own attempt is stalled in SET LOCAL.
	for name, newCtx := range map[string]func() (context.Context, context.CancelFunc){
		"deadline": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), fakeOpTimeout/5)
		},
		"canceled": func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(fakeOpTimeout/5, cancel)
			return ctx, cancel
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := newCtx()
			defer cancel()
			start := time.Now()
			err := fakeLimiter(t, &stallConn{step: "set"}).inTx(ctx, func(context.Context, Tx) error { return nil })
			if el := time.Since(start); el < fakeOpTimeout/10 {
				t.Fatalf("inTx returned after %v: the context ended before the attempt stalled", el)
			}
			if err == nil || core.IsTransient(err) || core.IsUnknown(err) {
				t.Fatalf("inTx = %v, want an unmarked error", err)
			}
		})
	}
}

// TestInTxCallerContextBeforeCommit: when the caller's context ends while
// the body runs, COMMIT is not sent and the error is unmarked (nothing
// committed), so core.Wait reports the ended wait as a refusal.
func TestInTxCallerContextBeforeCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &stallConn{}
	err := fakeLimiter(t, c).inTx(ctx, func(context.Context, Tx) error {
		cancel()
		return nil
	})
	if err == nil || core.IsTransient(err) || core.IsUnknown(err) || !errors.Is(err, context.Canceled) {
		t.Fatalf("inTx = %v, want an unmarked cancellation", err)
	}
	if n := c.commits.Load(); n != 0 {
		t.Fatalf("driver received %d COMMITs after the caller canceled, want 0", n)
	}
}
