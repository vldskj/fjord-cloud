package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// MaxKeyPairs is how many key pairs a user may have, as many as Nova allows unless told otherwise.
const MaxKeyPairs = 100

var (
	ErrKeyPairNameTaken   = errors.New("a key pair with this name already exists")
	ErrTooManyKeyPairs    = fmt.Errorf("a user may have at most %d key pairs", MaxKeyPairs)
	ErrKeyPairNotFound    = errors.New("key pair was not found")
	ErrKeyPairUnsupported = errors.New("a key pair is put in a vm by cloud-init, which the image does not run")
	// ErrCloudInitUnsupported is returned for a user, password or key for an image that would not take them.
	ErrCloudInitUnsupported = errors.New("the image takes no user name, password or ssh key")
)

// KeyPairExistsError is for a public key the user already has, under Name.
type KeyPairExistsError struct{ Name string }

func (e KeyPairExistsError) Error() string { return "the key pair " + e.Name + " has this key" }

// A VM keeps the name and fingerprint of the key it got, also after the key pair is gone.
const keyPairSchema = `
CREATE TABLE IF NOT EXISTS key_pairs (
  id text PRIMARY KEY,
  user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name text NOT NULL,
  type text NOT NULL,
  fingerprint text NOT NULL,
  public_key text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (user_id, name),
  UNIQUE (user_id, fingerprint)
);
ALTER TABLE virtual_machines ADD COLUMN IF NOT EXISTS key_pair_name text NOT NULL DEFAULT '';
ALTER TABLE virtual_machines ADD COLUMN IF NOT EXISTS key_pair_fingerprint text NOT NULL DEFAULT '';
`

const keyPairColumns = "id, name, type, fingerprint, public_key, created_at"

func scanKeyPair(row pgx.CollectableRow) (domain.KeyPair, error) {
	var k domain.KeyPair
	err := row.Scan(&k.ID, &k.Name, &k.Type, &k.Fingerprint, &k.PublicKey, &k.CreatedAt)
	return k, err
}

func (p *Postgres) ListKeyPairs(ctx context.Context, userID string) ([]domain.KeyPair, error) {
	return listKeyPairs(ctx, p.pool, userID)
}

func listKeyPairs(ctx context.Context, q queryer, userID string) ([]domain.KeyPair, error) {
	rows, err := q.Query(ctx, `SELECT `+keyPairColumns+` FROM key_pairs WHERE user_id = $1 ORDER BY created_at DESC, name`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanKeyPair)
}

// CreateKeyPair saves a public key for a user. The same key under the same name again is the one there is: who did not
// get the answer asks again. ErrNotFound is for a user deleted meanwhile.
func (p *Postgres) CreateKeyPair(ctx context.Context, userID string, key domain.KeyPair) (domain.KeyPair, error) {
	key.ID = "key-" + strings.ToLower(rand.Text())
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		// One at a time for a user, so that the count holds.
		var id string
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, userID).Scan(&id); err != nil {
			return notFound(err)
		}
		has, err := listKeyPairs(ctx, tx, userID)
		if err != nil {
			return err
		}
		for _, other := range has {
			if other.Name == key.Name && other.Fingerprint == key.Fingerprint {
				key = other
				return nil
			}
			if other.Name == key.Name {
				return ErrKeyPairNameTaken
			}
			if other.Fingerprint == key.Fingerprint {
				return KeyPairExistsError{other.Name}
			}
		}
		if len(has) >= MaxKeyPairs {
			return ErrTooManyKeyPairs
		}
		return tx.QueryRow(ctx, `
INSERT INTO key_pairs (id, user_id, name, type, fingerprint, public_key) VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
			key.ID, userID, key.Name, key.Type, key.Fingerprint, key.PublicKey).Scan(&key.CreatedAt)
	})
	return key, err
}

// DeleteKeyPair says the name of what it deleted. VMs that got the key keep it.
func (p *Postgres) DeleteKeyPair(ctx context.Context, userID, id string) (string, error) {
	var name string
	err := p.pool.QueryRow(ctx, `DELETE FROM key_pairs WHERE id = $1 AND user_id = $2 RETURNING name`, id, userID).Scan(&name)
	return name, notFound(err)
}

// keyPairForVM reads the key pair of the user who asks for a VM, and nobody else's: also an admin has only their own.
func keyPairForVM(ctx context.Context, tx pgx.Tx, userID, id string) (domain.KeyPair, error) {
	rows, err := tx.Query(ctx, `SELECT `+keyPairColumns+` FROM key_pairs WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return domain.KeyPair{}, err
	}
	key, err := pgx.CollectExactlyOneRow(rows, scanKeyPair)
	if errors.Is(err, pgx.ErrNoRows) {
		return key, ErrKeyPairNotFound
	}
	return key, err
}
