package store

import (
	"context"
	"errors"
	"net/url"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CopySuffix ends the name of the copy that CopyForLooking makes. scripts/restore-db.sh deletes it.
const CopySuffix = "_look"

// CopyForLooking makes a new copy of a database, in place of an earlier one, and returns its URL. PostgreSQL refuses it
// while anything is connected to the database, so no API runs on that meanwhile.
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
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+copied+" TEMPLATE "+pgx.Identifier{name}.Sanitize()); err != nil {
		return "", err
	}
	at.Path += CopySuffix
	return at.String(), nil
}
