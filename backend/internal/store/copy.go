package store

import (
	"context"
	"fmt"
	"net/url"

	"github.com/jackc/pgx/v5"
)

// CopySuffix ends the name of the copy that CopyForLooking makes. scripts/restore-db.sh deletes it.
const CopySuffix = "_look"

// CopyForLooking makes a new copy of a database, in place of an earlier one, and returns its URL. PostgreSQL refuses it
// while anything is connected to the database, so no API runs on that meanwhile.
func CopyForLooking(ctx context.Context, databaseURL string) (string, error) {
	at, err := url.Parse(databaseURL)
	if err != nil || len(at.Path) < 2 {
		return "", fmt.Errorf("the database URL names no database") // the error could hold the password
	}
	name := at.Path[1:]
	admin := *at
	admin.Path = "/postgres"
	conn, err := pgx.Connect(ctx, admin.String())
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
