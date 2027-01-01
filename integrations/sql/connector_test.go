package sqlduckbug

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	duckbug "github.com/duckbugio/duckbug-go"
	"github.com/duckbugio/duckbug-go/pond"
)

type captureProvider struct {
	mu   sync.Mutex
	logs []string
}

func (p *captureProvider) CaptureEvent(_ context.Context, event duckbug.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	raw, _ := json.Marshal(event.Payload)
	p.logs = append(p.logs, string(raw))
}

// modernDriver has every context method; legacyConn has only what driver.Conn demands.
type modernDriver struct{ legacy bool }

func (d modernDriver) Connect(context.Context) (driver.Conn, error) {
	if d.legacy {
		return legacyConn{}, nil
	}
	return modernConn{}, nil
}
func (modernDriver) Driver() driver.Driver { return nil }

type legacyConn struct{}

func (legacyConn) Prepare(query string) (driver.Stmt, error) { return legacyStmt{query}, nil }
func (legacyConn) Close() error                              { return nil }
func (legacyConn) Begin() (driver.Tx, error)                 { return fakeTx{}, nil }

type legacyStmt struct{ query string }

func (legacyStmt) Close() error  { return nil }
func (legacyStmt) NumInput() int { return -1 }
func (s legacyStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(1), run(s.query)
}
func (s legacyStmt) Query([]driver.Value) (driver.Rows, error) { return fakeRows{}, run(s.query) }

type modernConn struct{ legacyConn }

func (modernConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), run(query)
}
func (modernConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	return fakeRows{}, run(query)
}

type fakeTx struct{}

func (fakeTx) Commit() error   { return nil }
func (fakeTx) Rollback() error { return nil }

type fakeRows struct{}

func (fakeRows) Columns() []string         { return []string{"id"} }
func (fakeRows) Close() error              { return nil }
func (fakeRows) Next([]driver.Value) error { return io.EOF }

var errQuery = errors.New("broken")

func run(query string) error {
	if strings.Contains(query, "slow") {
		time.Sleep(30 * time.Millisecond)
	}
	if strings.Contains(query, "broken") {
		return errQuery
	}
	return nil
}

func open(t *testing.T, legacy bool) (*sql.DB, *captureProvider) {
	t.Helper()
	provider := &captureProvider{}
	duck := duckbug.NewDuck(duckbug.Config{
		Providers: []duckbug.Provider{provider},
		Pond:      pond.New(pond.Config{EnvProvider: func() map[string]string { return nil }}),
	})
	db := sql.OpenDB(NewConnector(duck, modernDriver{legacy: legacy}, WithThreshold(20*time.Millisecond)))
	t.Cleanup(func() { _ = db.Close() })
	return db, provider
}

func TestSlowQueriesAreLoggedWithoutValues(t *testing.T) {
	t.Parallel()
	for name, legacy := range map[string]bool{"modern driver": false, "legacy driver": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, provider := open(t, legacy)
			if _, err := db.ExecContext(t.Context(), "UPDATE fast SET a = ?", "hidden"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(t.Context(), "UPDATE slow\n\t SET a = ?", "hidden"); err != nil {
				t.Fatal(err)
			}
			rows, err := db.QueryContext(t.Context(), "SELECT slow WHERE a = ?", "hidden")
			if err != nil || rows.Close() != nil || rows.Err() != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(t.Context(), "slow broken"); !errors.Is(err, errQuery) {
				t.Fatalf("driver error was lost: %v", err)
			}
			prepared, err := db.PrepareContext(t.Context(), "DELETE slow WHERE a = ?")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = prepared.Close() }()
			if _, err := prepared.ExecContext(t.Context(), "hidden"); err != nil {
				t.Fatal(err)
			}

			want := []string{"UPDATE slow SET a = ?", "SELECT slow WHERE a = ?", "slow broken", "DELETE slow WHERE a = ?"}
			if len(provider.logs) != len(want) {
				t.Fatalf("got %d logs: %v", len(provider.logs), provider.logs)
			}
			for i, query := range want {
				entry := provider.logs[i]
				if !strings.Contains(entry, `"Slow query: `+query+`"`) || !strings.Contains(entry, "durationMs") ||
					!strings.Contains(entry, "WARN") {
					t.Errorf("log %d: %s", i, entry)
				}
				if strings.Contains(entry, "hidden") {
					t.Errorf("an argument leaked: %s", entry)
				}
			}
		})
	}
}

func TestTransactionsAndRawConnection(t *testing.T) {
	t.Parallel()
	db, _ := open(t, true)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil || tx.Commit() != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true}); err == nil {
		t.Fatal("a read-only transaction must be refused when the driver cannot make one")
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	err = conn.Raw(func(raw any) error {
		if _, ok := raw.(interface{ Unwrap() driver.Conn }).Unwrap().(legacyConn); !ok {
			t.Error("the driver's own connection is out of reach")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLongQueryIsCut(t *testing.T) {
	t.Parallel()
	if got := []rune(compact(strings.Repeat("ы", maxQueryRunes+1))); len(got) != maxQueryRunes+1 || got[maxQueryRunes] != '…' {
		t.Fatalf("got %d characters", len(got))
	}
}
