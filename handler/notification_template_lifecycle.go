package handler

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"notification/services"
)

// NotificationTemplateVersion is an immutable content snapshot. Availability,
// default routing and deletion are managed separately and create no revision.
type NotificationTemplateVersion struct {
	ID          uuid.UUID                            `json:"id"`
	TemplateID  uuid.UUID                            `json:"template_id"`
	Version     int                                  `json:"version"`
	Name        string                               `json:"name"`
	Description string                               `json:"description"`
	Content     services.NotificationTemplateContent `json:"content"`
	CreatedBy   *uuid.UUID                           `json:"created_by"`
	CreatorName string                               `json:"creator_name"`
	CreatedAt   time.Time                            `json:"created_at"`
}

func (h *Handler) UpdateNotificationTemplateStatus(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	t, err := h.notificationTemplateForRequest(r, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if !t.IsActive {
		services.Error(w, r, services.Conflict("restore this notification template before changing its status"))
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	if req.Status != "active" && req.Status != "inactive" {
		services.Error(w, r, services.BadRequest("status must be active or inactive"))
		return
	}
	if t.IsDefault && req.Status == "inactive" {
		services.Error(w, r, services.BadRequest("the default template cannot be deactivated; choose another default first"))
		return
	}
	if t.Status != req.Status {
		tag, err := h.DB.Exec(r.Context(), `UPDATE notification_templates SET status=$3,updated_by=$4,updated_at=now()
			WHERE id=$1 AND workspace_id=client_workspace_id($2) AND is_active`, t.ID, p.OrgID, req.Status, p.UserID)
		if err != nil {
			services.Error(w, r, err)
			return
		}
		if tag.RowsAffected() == 0 {
			services.Error(w, r, services.Conflict("the template lifecycle changed; reload and try again"))
			return
		}
		h.DB.Audit(r.Context(), p.OrgID, p.UserID, "notification_template", t.ID, "status_changed",
			notificationTemplateAudit(map[string]any{"previous_status": t.Status, "status": req.Status, "version": t.Version}))
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": t.ID, "status": req.Status, "version": t.Version}})
}

func (h *Handler) SetDefaultNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	t, err := h.notificationTemplateForRequest(r, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if !t.IsActive || t.Status != "active" {
		services.Error(w, r, services.Conflict("only an active notification template can be the default"))
		return
	}
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(q services.Querier) error {
		if _, err := q.Exec(r.Context(), `UPDATE notification_templates SET is_default=false,updated_by=$4,updated_at=now()
			WHERE workspace_id=client_workspace_id($1) AND channel=$2 AND kind=$3 AND is_default`,
			p.OrgID, t.Channel, t.Kind, p.UserID); err != nil {
			return err
		}
		tag, err := q.Exec(r.Context(), `UPDATE notification_templates SET is_default=true,updated_by=$3,updated_at=now()
			WHERE id=$1 AND workspace_id=client_workspace_id($2) AND is_active AND status='active'`, t.ID, p.OrgID, p.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return services.Conflict("the template lifecycle changed; reload and try again")
		}
		return nil
	})
	if err != nil {
		services.Error(w, r, err)
		return
	}
	h.DB.Audit(r.Context(), p.OrgID, p.UserID, "notification_template", t.ID, "default_changed",
		notificationTemplateAudit(map[string]any{"channel": t.Channel, "kind": t.Kind, "is_default": true, "version": t.Version}))
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": t.ID, "is_default": true}})
}

func (h *Handler) DeleteNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	t, err := h.notificationTemplateForRequest(r, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if t.IsDefault {
		services.Error(w, r, services.BadRequest("the default template cannot be deleted; choose another default first"))
		return
	}
	if !t.IsActive {
		services.Error(w, r, services.Conflict("this notification template is already in Trash"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE notification_templates SET
		is_active=false,deleted_at=now(),deleted_by=$3,updated_by=$3,updated_at=now()
		WHERE id=$1 AND workspace_id=client_workspace_id($2) AND is_active AND NOT is_default`, t.ID, p.OrgID, p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("the template lifecycle changed; reload and try again"))
		return
	}
	h.DB.Audit(r.Context(), p.OrgID, p.UserID, "notification_template", t.ID, "soft_deleted",
		notificationTemplateAudit(map[string]any{"is_active": false, "version": t.Version}))
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": t.ID, "is_active": false, "version": t.Version}})
}

func (h *Handler) RestoreNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	t, err := h.notificationTemplateForRequest(r, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if t.IsActive {
		services.Error(w, r, services.Conflict("this notification template is not in Trash"))
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE notification_templates SET
		is_active=true,status='inactive',is_default=false,deleted_at=NULL,deleted_by=NULL,updated_by=$3,updated_at=now()
		WHERE id=$1 AND workspace_id=client_workspace_id($2) AND NOT is_active`, t.ID, p.OrgID, p.UserID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.Conflict("the template lifecycle changed; reload and try again"))
		return
	}
	h.DB.Audit(r.Context(), p.OrgID, p.UserID, "notification_template", t.ID, "restored",
		notificationTemplateAudit(map[string]any{"is_active": true, "status": "inactive", "version": t.Version}))
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"id": t.ID, "is_active": true, "status": "inactive", "version": t.Version}})
}

func (h *Handler) ListNotificationTemplateVersions(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	t, err := h.notificationTemplateForRequest(r, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	rows, err := h.DB.Query(r.Context(), `SELECT v.id,v.template_id,v.version,v.name,v.description,
		v.subject,v.body_text,v.accent_color,v.header_label,v.footer_note,v.button_label,
		v.created_by,COALESCE(u.name,''),v.created_at
		FROM notification_template_versions v LEFT JOIN users u ON u.id=v.created_by
		WHERE v.template_id=$1 AND v.workspace_id=client_workspace_id($2)
		ORDER BY v.version DESC`, t.ID, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	versions := []NotificationTemplateVersion{}
	for rows.Next() {
		var v NotificationTemplateVersion
		if err := rows.Scan(&v.ID, &v.TemplateID, &v.Version, &v.Name, &v.Description,
			&v.Content.Subject, &v.Content.BodyText, &v.Content.AccentColor, &v.Content.HeaderLabel,
			&v.Content.FooterNote, &v.Content.ButtonLabel, &v.CreatedBy, &v.CreatorName, &v.CreatedAt); err != nil {
			services.Error(w, r, err)
			return
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": versions})
}
