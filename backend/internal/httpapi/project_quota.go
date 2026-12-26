package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

const quotaExceeded = "QUOTA_EXCEEDED"

// asQuotaError gives the answer for an error that is about a quota, and nil for any other.
func asQuotaError(err error) *apiError {
	var quota *storepkg.QuotaError
	if !errors.As(err, &quota) {
		return nil
	}
	return &apiError{http.StatusConflict, quotaExceeded, quota}
}

// writeQuotaError answers when err is about a quota, and says whether it was.
func writeQuotaError(w http.ResponseWriter, err error) bool {
	var quota *storepkg.QuotaError
	if !errors.As(err, &quota) {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
		"code": quotaExceeded, "message": quota.Error(), "exceeded": quota.Exceeded,
	}})
	return true
}

type projectUsageStore interface {
	GetProjectUsage(ctx context.Context, projectID string) (domain.ProjectUsage, error)
}

func registerProjectUsage(router chi.Router, store projectUsageStore) {
	router.Get("/api/v1/projects/{projectID}/usage", func(w http.ResponseWriter, r *http.Request) {
		usage, err := store.GetProjectUsage(r.Context(), chi.URLParam(r, "projectID"))
		if errors.Is(err, storepkg.ErrNotFound) {
			writeError(w, http.StatusNotFound, "PROJECT_NOT_FOUND", "project was not found")
			return
		}
		if err != nil {
			log.Printf("read usage of project %s: %v", chi.URLParam(r, "projectID"), err)
			writeError(w, http.StatusInternalServerError, "PROJECT_USAGE_UNAVAILABLE", "failed to read the project's usage")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": usage})
	})
}
