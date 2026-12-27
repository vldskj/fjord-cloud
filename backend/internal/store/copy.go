package store

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CopySuffix ends the name of the copy that CopyForLooking makes. scripts/restore-db.sh deletes it.
const CopySuffix = "_look"

// copyWait is how long a copy waits for others to leave the database, within the 5 minutes that restore-db.sh gives the
// API to start. PostgreSQL waits 5 seconds of its own each time.
var copyWait, copyPause = 2 * time.Minute, 2 * time.Second

// CopyForLooking makes a new copy of a database, in place of an earlier one, and returns its URL. PostgreSQL refuses it
// while anything is connected to the database, so no API runs on that meanwhile. Others, such as a backup, are waited
// for; the error names who stays.
func CopyForLooking(ctx context.Context, databaseURL string) (string, error) {
	at, err := url.Parse(databaseURL)
	if err != nil || len(at.Path) < 2 {
		return "", errors.New("the database URL names no database") // the error could hold the password
	}
	name := at.Path[1:]
	pool, err := pgxpool.ParseConfig(databaseURL) // which knows the options of the pool, too
	if err != nil {
		return "", errors.New("the database URL cannot be read")
	}
	pool.ConnConfig.Database = "postgres"
	conn, err := pgx.ConnectConfig(ctx, pool.ConnConfig)
	if err != nil {
		return "", err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	copied := pgx.Identifier{name + CopySuffix}.Sanitize()
	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+copied+" WITH (FORCE)"); err != nil {
		return "", err
	}
	for until := time.Now().Add(copyWait); ; {
		_, err := conn.Exec(ctx, "CREATE DATABASE "+copied+" TEMPLATE "+pgx.Identifier{name}.Sanitize())
		if err == nil {
			break
		}
		var refused *pgconn.PgError
		if !errors.As(err, &refused) || refused.Code != "55006" { // object_in_use
			return "", err
		}
		var who string
		if err := conn.QueryRow(ctx, `SELECT coalesce(string_agg(format('pid %s, %s, since %s UTC', pid,
			coalesce(nullif(application_name, ''), 'no name'), to_char(backend_start AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS')), '; '), 'nobody any more')
			FROM pg_stat_activity WHERE datname = $1`, name).Scan(&who); err != nil {
			return "", err
		}
		if time.Now().After(until) {
			return "", fmt.Errorf("%w; connected: %s", err, who)
		}
		log.Printf("the database cannot be copied while others are connected to it, waiting: %s", who)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(copyPause):
		}
	}
	at.Path += CopySuffix
	return at.String(), nil
}
