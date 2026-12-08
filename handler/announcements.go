// Package handler — announcements.go: company announcements feed.
//
// The feed shows birthdays, work anniversaries, appreciation posts and
// achievements. Birthday/work-anniversary entries are auto-posted by the
// daily scheduler (services/anniversaries.go); anyone can post
// appreciation/achievement entries from the Announcements page. Admin
// (super_admin / hr_admin) edits the reminder configuration.
package handler

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"notification/services"
)

var announcementTypes = map[string]bool{
	"birthday": true, "work_anniversary": true,
	"appreciation": true, "achievement": true,
}

type announcementRow struct {
	ID            uuid.UUID  `json:"id"`
	Type          string     `json:"type"`
	Title         string     `json:"title"`
	Message       string     `json:"message"`
	SubjectUserID *uuid.UUID `json:"subject_user_id"`
	SubjectName   *string    `json:"subject_name"`
	PostedBy      *uuid.UUID `json:"posted_by"`
	PostedByName  *string    `json:"posted_by_name"`
	CreatedAt     time.Time  `json:"created_at"`
}

// List returns the announcements feed for the caller's workspace, newest
// first. ?type= filters to one kind; ?upcoming=7 additionally returns the
// next 7 days of birthdays/anniversaries (for the dashboard widget).
func (h *Handler) ListAnnouncements(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	pg := services.ParsePage(r)
	filterType := r.URL.Query().Get("type")

	rows, err := h.DB.Query(r.Context(), `
		SELECT a.id, a.type::text, a.title, a.message, a.subject_user_id,
		       su.name, a.posted_by, pu.name, a.created_at
		FROM announcements a
		LEFT JOIN users su ON su.id = a.subject_user_id
		LEFT JOIN users pu ON pu.id = a.posted_by
		WHERE a.workspace_id = client_workspace_id($1) AND a.is_active
		  AND ($2 = '' OR a.type::text = $2)
		ORDER BY a.created_at DESC
		LIMIT $3 OFFSET $4`,
		p.OrgID, filterType, pg.Limit, pg.Offset)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []announcementRow{}
	for rows.Next() {
		var a announcementRow
		var subjectName, postedByName *string
		if err := rows.Scan(&a.ID, &a.Type, &a.Title, &a.Message,
			&a.SubjectUserID, &subjectName, &a.PostedBy, &postedByName, &a.CreatedAt); err != nil {
			services.Error(w, r, err)
			return
		}
		a.SubjectName, a.PostedByName = subjectName, postedByName
		out = append(out, a)
	}

	resp := map[string]any{"data": out}
	if r.URL.Query().Get("upcoming") != "" {
		resp["upcoming"] = h.upcomingEvents(r, p.OrgID)
	}
	services.JSON(w, http.StatusOK, resp)
}

// upcomingEvents returns birthdays/work anniversaries falling in the next N
// days (used by the dashboard widget and page banner).
func (h *Handler) upcomingEvents(r *http.Request, workspaceID uuid.UUID) []map[string]any {
	rows, err := h.DB.Query(r.Context(), `
		WITH params AS (SELECT current_date AS today)
		SELECT u.id, u.name, 'birthday' AS type, u.date_of_birth AS event_date
		FROM users u, params
		WHERE u.workspace_id = client_workspace_id($1) AND u.is_active AND u.date_of_birth IS NOT NULL
		UNION ALL
		SELECT u.id, u.name, 'work_anniversary', u.date_of_joining
		FROM users u, params
		WHERE u.workspace_id = client_workspace_id($1) AND u.is_active AND u.date_of_joining IS NOT NULL
		ORDER BY 4`, workspaceID)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	type ev struct {
		id   uuid.UUID
		name string
		typ  string
		d    time.Time
	}
	all := []ev{}
	for rows.Next() {
		var e ev
		if err := rows.Scan(&e.id, &e.name, &e.typ, &e.d); err == nil {
			all = append(all, e)
		}
	}
	out := []map[string]any{}
	today := time.Now()
	for _, e := range all {
		next := time.Date(today.Year(), e.d.Month(), e.d.Day(), 0, 0, 0, 0, time.Local)
		if next.Before(time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.Local)) {
			next = next.AddDate(1, 0, 0) // already passed this year
		}
		days := int(next.Sub(today).Hours() / 24)
		if days <= 7 {
			age := today.Year() - e.d.Year()
			if days > 0 {
				age-- // completing this year
			}
			out = append(out, map[string]any{
				"user_id": e.id, "name": e.name, "type": e.typ,
				"event_date": next.Format("2006-01-02"), "days_until": days, "turns": age,
			})
		}
	}
	return out
}

type createAnnouncementRequest struct {
	Type          string     `json:"type"`
	Title         string     `json:"title"`
	Message       string     `json:"message"`
	SubjectUserID *uuid.UUID `json:"subject_user_id"`
}

// Create posts an appreciation or achievement entry to the feed.
func (h *Handler) CreateAnnouncement(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req createAnnouncementRequest
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Type != "appreciation" && req.Type != "achievement" {
		services.Error(w, r, services.BadRequest("only appreciation and achievement posts can be created manually"))
		return
	}
	if len(req.Message) == 0 || len(req.Message) > 1000 {
		services.Error(w, r, services.BadRequest("message is required (max 1000 characters)"))
		return
	}
	if len(req.Title) > 200 {
		services.Error(w, r, services.BadRequest("title too long (max 200 characters)"))
		return
	}
	var id uuid.UUID
	err := h.DB.QueryRow(r.Context(), `
		INSERT INTO announcements (workspace_id, org_id, type, title, message, subject_user_id, posted_by, auto_key)
		VALUES (client_workspace_id($1), $1, $2, $3, $4, $5, $6, 'manual-' || gen_random_uuid())
		RETURNING id`,
		p.OrgID, req.Type, req.Title, req.Message, req.SubjectUserID, p.UserID).Scan(&id)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusCreated, map[string]any{"data": map[string]any{"id": id}})
}

type announcementSettings struct {
	BirthdayEnabled        bool `json:"birthday_enabled"`
	WorkAnniversaryEnabled bool `json:"work_anniversary_enabled"`
	RemindHour             int  `json:"remind_hour"`
}

// GetAnnouncementSettings returns the workspace reminder configuration,
// creating the default row on first read.
func (h *Handler) GetAnnouncementSettings(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	if _, err := h.DB.Exec(r.Context(), `
		INSERT INTO announcement_settings (workspace_id) VALUES (client_workspace_id($1))
		ON CONFLICT (workspace_id) DO NOTHING`, p.OrgID); err != nil {
		services.Error(w, r, err)
		return
	}
	var s announcementSettings
	err := h.DB.QueryRow(r.Context(), `
		SELECT birthday_enabled, work_anniversary_enabled, remind_hour
		FROM announcement_settings WHERE workspace_id = client_workspace_id($1)`, p.OrgID).
		Scan(&s.BirthdayEnabled, &s.WorkAnniversaryEnabled, &s.RemindHour)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": s})
}

// UpdateAnnouncementSettings saves the reminder configuration (admin only —
// enforced by the route wrapper).
func (h *Handler) UpdateAnnouncementSettings(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req announcementSettings
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.RemindHour < 0 || req.RemindHour > 23 {
		services.Error(w, r, services.BadRequest("remind_hour must be 0-23"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `
		INSERT INTO announcement_settings (workspace_id, birthday_enabled, work_anniversary_enabled, remind_hour, updated_at)
		VALUES (client_workspace_id($1), $2, $3, $4, now())
		ON CONFLICT (workspace_id) DO UPDATE SET
		  birthday_enabled = EXCLUDED.birthday_enabled,
		  work_anniversary_enabled = EXCLUDED.work_anniversary_enabled,
		  remind_hour = EXCLUDED.remind_hour,
		  updated_at = now()`,
		p.OrgID, req.BirthdayEnabled, req.WorkAnniversaryEnabled, req.RemindHour)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	_ = tag
	services.JSON(w, http.StatusOK, map[string]any{"data": req})
}
