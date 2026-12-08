// Package handler — notifications.go: in-app notification list & read.
package handler

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"notification/services"
)

// Handler bundles notification service dependencies.
type Handler struct {
	DB         *services.Pool
	Dispatcher *services.Dispatcher
	Configs    *services.ProviderStore
	Actions    *services.ActionService
	Blob       *services.Blob // optional — announcement images
}

// List returns the caller's notifications (?unread=1 to filter).
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	unreadOnly := r.URL.Query().Get("unread") == "1"
	rows, err := h.DB.Query(r.Context(), `
		SELECT id, kind::text, title, body, link, read_at, created_at
		FROM notifications
		WHERE org_id = $1 AND user_id = $2 AND (NOT $3 OR read_at IS NULL)
		ORDER BY created_at DESC LIMIT $4 OFFSET $5`,
		p.OrgID, p.UserID, unreadOnly, pg.Limit, pg.Offset)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var kind, title string
		var body, link *string
		var readAt *time.Time
		var at time.Time
		if err := rows.Scan(&id, &kind, &title, &body, &link, &readAt, &at); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "kind": kind, "title": title,
			"body": body, "link": link, "read_at": readAt, "created_at": at})
	}
	var unread int
	_ = h.DB.QueryRow(r.Context(),
		`SELECT count(*) FROM notifications WHERE user_id = $1 AND read_at IS NULL`,
		p.UserID).Scan(&unread)
	services.JSON(w, http.StatusOK, map[string]any{"data": out, "unread_count": unread})
}

// MarkRead marks one or all notifications as read.
func (h *Handler) MarkRead(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		ID  *uuid.UUID `json:"id"`
		All bool       `json:"all"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	var err error
	if req.All {
		_, err = h.DB.Exec(r.Context(),
			`UPDATE notifications SET read_at = now() WHERE user_id = $1 AND read_at IS NULL`, p.UserID)
	} else if req.ID != nil {
		_, err = h.DB.Exec(r.Context(),
			`UPDATE notifications SET read_at = now() WHERE id = $1 AND user_id = $2`, *req.ID, p.UserID)
	} else {
		services.Error(w, r, services.BadRequest("provide id or all=true"))
		return
	}
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
