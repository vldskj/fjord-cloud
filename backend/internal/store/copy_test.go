package store

import (
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"
)

// What an API writes in the copy is not in the database, and the next copy does not have it either.
func TestCopyForLooking(t *testing.T) {
	admin, adminURL := openStoreTestDB(t)
	ctx := context.Background()
	name := fmt.Sprintf("copy_test_%d", time.Now().UnixNano())
	if _, err := admin.pool.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, name := range []string{name, name + CopySuffix} {
			if _, err := admin.pool.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		}
	}()
	at, err := url.Parse(adminURL)
	if err != nil {
		t.Fatal(err)
	}
	at.Path = "/" + name
	query := at.Query()
	query.Set("pool_max_conns", "3")
	at.RawQuery = query.Encode()
	databaseURL := at.String()
	db, err := NewPostgres(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := CopyForLooking(ctx, databaseURL); err == nil {
		t.Error("copied a database in use")
	}
	db.Close()
	for range 2 {
		at, err := CopyForLooking(ctx, databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		copied, err := NewPostgres(at)
		if err != nil {
			t.Fatal(err)
		}
		defer copied.Close() // it stays connected: a killed API may too
		tag, err := copied.pool.Exec(ctx, `DELETE FROM projects WHERE id = 'platform'`)
		if err != nil || tag.RowsAffected() != 1 {
			t.Errorf("%v %v", tag, err)
		}
	}
}
