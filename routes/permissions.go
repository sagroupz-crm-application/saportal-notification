package routes

import (
	"net/http"

	"notification/services"
)

// RequirePermission enforces workspace-configurable administration grants.
func RequirePermission(db *services.Pool, key string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := services.FromContext(r.Context())
			if !ok {
				services.Error(w, r, services.Unauthorized("unauthenticated"))
				return
			}
			allowed, err := db.HasPermission(r.Context(), principal, key)
			if err != nil {
				services.Error(w, r, err)
				return
			}
			if !allowed {
				services.Error(w, r, services.Forbidden("missing permission: "+key))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
