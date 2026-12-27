package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// KeyPairStore keeps the key pairs of users. Nobody reads or changes another's, also no admin.
type KeyPairStore interface {
	ListKeyPairs(ctx context.Context, userID string) ([]domain.KeyPair, error)
	CreateKeyPair(ctx context.Context, userID string, key domain.KeyPair) (domain.KeyPair, error)
	// DeleteKeyPair says the name of what it deleted.
	DeleteKeyPair(ctx context.Context, userID, id string) (string, error)
}

const keyPairsPath = "/api/v1/key-pairs"

func (a *accounts) registerKeyPairs(router chi.Router) {
	router.Get(keyPairsPath, a.listKeyPairs)
	router.Post(keyPairsPath, a.createKeyPair)
	router.Delete(keyPairsPath+"/{keyPairID}", a.deleteKeyPair)
}

func (a *accounts) listKeyPairs(w http.ResponseWriter, r *http.Request) {
	user, _ := CurrentUser(r.Context())
	list, err := a.store.ListKeyPairs(r.Context(), user.ID)
	if err != nil {
		accountsUnavailable(w, "list key pairs", err)
		return
	}
	if list == nil {
		list = []domain.KeyPair{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": list})
}

// createKeyPair saves a public key. A new pair is made in the browser and comes the same way, so there is no field for
// a private key, and one in the wrong field is neither kept nor repeated in the answer.
func (a *accounts) createKeyPair(w http.ResponseWriter, r *http.Request) {
	user, _ := CurrentUser(r.Context())
	var request struct {
		Name      string `json:"name"`
		PublicKey string `json:"publicKey"`
	}
	if !readAccountBody(w, r, &request) {
		return
	}
	key, err := domain.ReadKeyPair(request.Name, request.PublicKey)
	if err != nil {
		writeKeyError(w, err)
		return
	}
	made, err := a.store.CreateKeyPair(r.Context(), user.ID, key)
	var same storepkg.KeyPairExistsError
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, map[string]any{"data": made})
	case errors.Is(err, storepkg.ErrKeyPairNameTaken):
		writeError(w, http.StatusConflict, "KEY_PAIR_NAME_TAKEN", err.Error())
	case errors.As(err, &same):
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "KEY_PAIR_EXISTS", "message": err.Error(), "name": same.Name}})
	case errors.Is(err, storepkg.ErrTooManyKeyPairs):
		writeError(w, http.StatusConflict, "TOO_MANY_KEY_PAIRS", err.Error())
	case errors.Is(err, storepkg.ErrNotFound): // the user was deleted since the request came
		writeError(w, http.StatusUnauthorized, "LOGIN_REQUIRED", "log in first")
	default:
		accountsUnavailable(w, "create key pair", err)
	}
}

// writeKeyError answers for a key that domain could not read.
func writeKeyError(w http.ResponseWriter, err error) {
	var bad domain.SSHKeyLineError
	if errors.As(err, &bad) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "INVALID_SSH_KEY", "message": bad.Error(), "line": bad.Line}})
		return
	}
	for refused, code := range map[error]string{
		domain.ErrKeyPairName: "INVALID_KEY_PAIR_NAME", domain.ErrKeyPairOneKey: "KEY_PAIR_ONE_KEY",
		domain.ErrKeyPairOptions: "KEY_PAIR_OPTIONS", domain.ErrKeyPairType: "KEY_PAIR_TYPE", domain.ErrPrivateKey: "PRIVATE_KEY_SENT",
	} {
		if errors.Is(err, refused) {
			writeError(w, http.StatusBadRequest, code, err.Error())
			return
		}
	}
	writeError(w, http.StatusBadRequest, "INVALID_SSH_KEY", "the public key cannot be read")
}

func (a *accounts) deleteKeyPair(w http.ResponseWriter, r *http.Request) {
	user, _ := CurrentUser(r.Context())
	name, err := a.store.DeleteKeyPair(r.Context(), user.ID, chi.URLParam(r, "keyPairID"))
	if errors.Is(err, storepkg.ErrNotFound) {
		writeError(w, http.StatusNotFound, "KEY_PAIR_NOT_FOUND", "key pair was not found")
		return
	}
	if err != nil {
		accountsUnavailable(w, "delete key pair", err)
		return
	}
	auditName(w, name)
	w.WriteHeader(http.StatusNoContent)
}
