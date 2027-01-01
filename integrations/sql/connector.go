// Package sqlduckbug logs the slow queries of a database/sql pool.
package sqlduckbug

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"time"

	duckbug "github.com/duckbugio/duckbug-go"
)

const (
	defaultThreshold = time.Second
	maxQueryRunes    = 2000
)

// Option changes how slow queries are logged.
type Option func(*connector)

// WithThreshold sets how long a query runs before it is logged. The default is one second.
func WithThreshold(threshold time.Duration) Option {
	return func(c *connector) { c.threshold = threshold }
}

// NewConnector wraps a driver's connector for sql.OpenDB. The text of a slow query is logged
// with its placeholders; the values of its arguments are never read. The measured time ends
// when the driver returns, so reading the rows is not part of it.
//
// sql.Conn.Raw receives the wrapper; its Unwrap method returns the driver's own connection.
func NewConnector(duck *duckbug.Duck, next driver.Connector, options ...Option) driver.Connector {
	c := &connector{duck: duck, next: next, threshold: defaultThreshold}
	for _, option := range options {
		if option != nil {
			option(c)
		}
	}
	return c
}

type connector struct {
	duck      *duckbug.Duck
	next      driver.Connector
	threshold time.Duration
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	next, err := c.next.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &conn{Conn: next, connector: c}, nil
}

func (c *connector) Driver() driver.Driver { return c.next.Driver() }

// Close is called by sql.DB.Close.
func (c *connector) Close() error {
	if closer, ok := c.next.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// observe logs a query that took too long. database/sql runs a skipped call again.
func (c *connector) observe(ctx context.Context, query string, started time.Time, err error) {
	elapsed := time.Since(started)
	if elapsed < c.threshold || errors.Is(err, driver.ErrSkip) {
		return
	}
	details := map[string]any{"durationMs": elapsed.Milliseconds(), "thresholdMs": c.threshold.Milliseconds()}
	if err != nil {
		details["failed"] = true
	}
	c.duck.LogContext(ctx, "WARN", "Slow query: "+compact(query), details)
}

func compact(query string) string {
	text := []rune(strings.Join(strings.Fields(query), " "))
	if len(text) > maxQueryRunes {
		return string(text[:maxQueryRunes]) + "…"
	}
	return string(text)
}
