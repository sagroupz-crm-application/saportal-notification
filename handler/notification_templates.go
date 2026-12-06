package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"notification/services"
)

var notificationTemplateKinds = map[string]bool{
	"all": true, "visit_decision": true, "claim_status": true, "follow_up": true,
	"mention": true, "reminder": true, "approval": true, "attendance_approval": true,
	"leave_status": true, "automation": true, "task": true,
}
var notificationTemplatePlaceholder = regexp.MustCompile(`\{\{\s*([a-z_]+)\s*\}\}`)
var notificationTemplateColor = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
var allowedNotificationPlaceholders = map[string]bool{
	"recipient_name": true, "recipient_email": true, "notification_title": true,
	"notification_body": true, "notification_kind": true, "portal_url": true,
	"approval_url": true, "channel": true,
}

type NotificationTemplate struct {
	ID          uuid.UUID                            `json:"id"`
	Channel     string                               `json:"channel"`
	Kind        string                               `json:"kind"`
	Name        string                               `json:"name"`
	Description string                               `json:"description"`
	Content     services.NotificationTemplateContent `json:"content"`
	IsDefault   bool                                 `json:"is_default"`
	IsActive    bool                                 `json:"is_active"`
	Status      string                               `json:"status"`
	Version     int                                  `json:"version"`
	CreatedAt   time.Time                            `json:"created_at"`
	UpdatedAt   time.Time                            `json:"updated_at"`
	DeletedAt   *time.Time                           `json:"deleted_at"`
	DeletedBy   *uuid.UUID                           `json:"deleted_by"`
	CreatedBy   *uuid.UUID                           `json:"created_by"`
	UpdatedBy   *uuid.UUID                           `json:"updated_by"`
	CreatorName string                               `json:"creator_name"`
	UpdaterName string                               `json:"updater_name"`
}

const notificationTemplateColumns = `id,channel,kind,name,description,subject,body_text,accent_color,header_label,footer_note,button_label,
	is_default,is_active,status,version,created_at,updated_at,deleted_at,deleted_by,created_by,updated_by,
	COALESCE((SELECT name FROM users WHERE users.id=notification_templates.created_by),''),
	COALESCE((SELECT name FROM users WHERE users.id=notification_templates.updated_by),'')`

func scanNotificationTemplate(row services.Row) (NotificationTemplate, error) {
	var t NotificationTemplate
	err := row.Scan(&t.ID, &t.Channel, &t.Kind, &t.Name, &t.Description, &t.Content.Subject,
		&t.Content.BodyText, &t.Content.AccentColor, &t.Content.HeaderLabel, &t.Content.FooterNote,
		&t.Content.ButtonLabel, &t.IsDefault, &t.IsActive, &t.Status, &t.Version, &t.CreatedAt,
		&t.UpdatedAt, &t.DeletedAt, &t.DeletedBy, &t.CreatedBy, &t.UpdatedBy, &t.CreatorName, &t.UpdaterName)
	return t, err
}

func normalizeNotificationTemplate(name, description, channel, kind string, content *services.NotificationTemplateContent) (string, string, error) {
	name, description = strings.TrimSpace(name), strings.TrimSpace(description)
	if length := utf8.RuneCountInString(name); length < 2 || length > 120 {
		return "", "", fmt.Errorf("name must contain 2–120 characters")
	}
	if utf8.RuneCountInString(description) > 500 {
		return "", "", fmt.Errorf("description must contain at most 500 characters")
	}
	if channel != services.ChannelEmail && channel != services.ChannelWhatsApp {
		return "", "", fmt.Errorf("channel must be email or whatsapp")
	}
	if !notificationTemplateKinds[kind] {
		return "", "", fmt.Errorf("select a supported notification kind")
	}
	content.Subject = strings.TrimSpace(content.Subject)
	content.BodyText = strings.TrimSpace(content.BodyText)
	content.AccentColor = strings.ToUpper(strings.TrimSpace(content.AccentColor))
	content.HeaderLabel = strings.TrimSpace(content.HeaderLabel)
	content.FooterNote = strings.TrimSpace(content.FooterNote)
	content.ButtonLabel = strings.TrimSpace(content.ButtonLabel)
	if content.AccentColor == "" {
		content.AccentColor = "#17212B"
	}
	if content.HeaderLabel == "" {
		content.HeaderLabel = "SA Portal"
	}
	if content.ButtonLabel == "" {
		content.ButtonLabel = "Open SA Portal"
	}
	if content.BodyText == "" {
		return "", "", fmt.Errorf("message body is required")
	}
	if utf8.RuneCountInString(content.Subject) > 200 || utf8.RuneCountInString(content.BodyText) > 10000 ||
		utf8.RuneCountInString(content.HeaderLabel) > 120 || utf8.RuneCountInString(content.FooterNote) > 500 ||
		utf8.RuneCountInString(content.ButtonLabel) > 80 {
		return "", "", fmt.Errorf("one or more template fields exceed their allowed length")
	}
	if strings.ContainsAny(content.Subject, "\r\n") {
		return "", "", fmt.Errorf("subject must be a single line")
	}
	if !notificationTemplateColor.MatchString(content.AccentColor) {
		return "", "", fmt.Errorf("accent_color must be a six-digit hex color such as #17212B")
	}
	for _, value := range []string{content.Subject, content.BodyText, content.FooterNote} {
		for _, match := range notificationTemplatePlaceholder.FindAllStringSubmatch(value, -1) {
			if len(match) == 2 && !allowedNotificationPlaceholders[match[1]] {
				return "", "", fmt.Errorf("unsupported placeholder: {{%s}}", match[1])
			}
		}
	}
	return name, description, nil
}

func notificationTemplateAudit(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return `{}`
	}
	return string(raw)
}

func notificationTemplateID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(services.IDFromPath(r, "id"))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, services.BadRequest("invalid notification template id")
	}
	return id, nil
}

func (h *Handler) notificationTemplateForRequest(r *http.Request, orgID uuid.UUID) (NotificationTemplate, error) {
	id, err := notificationTemplateID(r)
	if err != nil {
		return NotificationTemplate{}, err
	}
	t, err := scanNotificationTemplate(h.DB.QueryRow(r.Context(), `SELECT `+notificationTemplateColumns+`
		FROM notification_templates WHERE id=$1 AND workspace_id=client_workspace_id($2)`, id, orgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return NotificationTemplate{}, services.NotFound("notification template not found")
	}
	return t, err
}

func (h *Handler) ListNotificationTemplates(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	view := r.URL.Query().Get("view")
	if view == "" {
		view = "all"
	}
	if view != "all" && view != "active" && view != "inactive" && view != "deleted" {
		services.Error(w, r, services.BadRequest("view must be all, active, inactive, or deleted"))
		return
	}
	rows, err := h.DB.Query(r.Context(), `SELECT `+notificationTemplateColumns+`
		FROM notification_templates WHERE workspace_id=client_workspace_id($1)
		  AND (($2='deleted' AND NOT is_active) OR ($2<>'deleted' AND is_active))
		  AND ($2 NOT IN ('active','inactive') OR status=$2)
		ORDER BY channel,kind,is_default DESC,name`, p.OrgID, view)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []NotificationTemplate{}
	for rows.Next() {
		t, scanErr := scanNotificationTemplate(rows)
		if scanErr != nil {
			services.Error(w, r, scanErr)
			return
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) GetNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	t, err := h.notificationTemplateForRequest(r, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": t})
}

func (h *Handler) CreateNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var req struct {
		Name        string                               `json:"name"`
		Description string                               `json:"description"`
		Channel     string                               `json:"channel"`
		Kind        string                               `json:"kind"`
		Content     services.NotificationTemplateContent `json:"content"`
		IsDefault   bool                                 `json:"is_default"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	name, description, err := normalizeNotificationTemplate(req.Name, req.Description, req.Channel, req.Kind, &req.Content)
	if err != nil {
		services.Error(w, r, services.BadRequest(err.Error()))
		return
	}
	var id uuid.UUID
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(q services.Querier) error {
		if req.IsDefault {
			if _, err := q.Exec(r.Context(), `UPDATE notification_templates SET is_default=false,updated_by=$4,updated_at=now()
				WHERE workspace_id=client_workspace_id($1) AND channel=$2 AND kind=$3 AND is_default`,
				p.OrgID, req.Channel, req.Kind, p.UserID); err != nil {
				return err
			}
		}
		if err := q.QueryRow(r.Context(), `INSERT INTO notification_templates
			(workspace_id,channel,kind,name,description,subject,body_text,accent_color,header_label,footer_note,button_label,is_default,is_active,status,created_by,updated_by)
			VALUES(client_workspace_id($1),$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,true,'active',$13,$13) RETURNING id`,
			p.OrgID, req.Channel, req.Kind, name, description, req.Content.Subject, req.Content.BodyText,
			req.Content.AccentColor, req.Content.HeaderLabel, req.Content.FooterNote, req.Content.ButtonLabel,
			req.IsDefault, p.UserID).Scan(&id); err != nil {
			return err
		}
		_, err := q.Exec(r.Context(), `INSERT INTO notification_template_versions
			(workspace_id,template_id,version,name,description,subject,body_text,accent_color,header_label,footer_note,button_label,created_by)
			VALUES(client_workspace_id($1),$2,1,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			p.OrgID, id, name, description, req.Content.Subject, req.Content.BodyText, req.Content.AccentColor,
			req.Content.HeaderLabel, req.Content.FooterNote, req.Content.ButtonLabel, p.UserID)
		return err
	})
	if err != nil {
		if strings.Contains(err.Error(), "23505") {
			services.Error(w, r, services.Conflict("a notification template with this name or default routing already exists"))
		} else {
			services.Error(w, r, err)
		}
		return
	}
	h.DB.Audit(r.Context(), p.OrgID, p.UserID, "notification_template", id, "created",
		notificationTemplateAudit(map[string]any{"name": name, "channel": req.Channel, "kind": req.Kind, "version": 1, "is_default": req.IsDefault}))
	services.JSON(w, http.StatusCreated, map[string]any{"id": id, "version": 1})
}

func (h *Handler) UpdateNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	current, err := h.notificationTemplateForRequest(r, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	var req struct {
		Name            string                               `json:"name"`
		Description     string                               `json:"description"`
		Content         services.NotificationTemplateContent `json:"content"`
		ExpectedVersion int                                  `json:"expected_version"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	name, description, err := normalizeNotificationTemplate(req.Name, req.Description, current.Channel, current.Kind, &req.Content)
	if err != nil {
		services.Error(w, r, services.BadRequest(err.Error()))
		return
	}
	if req.ExpectedVersion < 1 {
		services.Error(w, r, services.BadRequest("expected_version is required when editing a notification template"))
		return
	}
	if !current.IsActive {
		services.Error(w, r, services.Conflict("restore this notification template before editing it"))
		return
	}
	if current.Version != req.ExpectedVersion {
		services.Error(w, r, services.Conflict("this template changed after you opened it; reload the latest version before saving"))
		return
	}
	nextVersion := current.Version + 1
	err = h.DB.OrgTx(r.Context(), p.OrgID, p.UserID, func(q services.Querier) error {
		tag, err := q.Exec(r.Context(), `UPDATE notification_templates SET
			name=$3,description=$4,subject=$5,body_text=$6,accent_color=$7,header_label=$8,footer_note=$9,button_label=$10,
			version=version+1,updated_by=$11,updated_at=now()
			WHERE id=$1 AND workspace_id=client_workspace_id($2) AND version=$12 AND is_active`,
			current.ID, p.OrgID, name, description, req.Content.Subject, req.Content.BodyText, req.Content.AccentColor,
			req.Content.HeaderLabel, req.Content.FooterNote, req.Content.ButtonLabel, p.UserID, req.ExpectedVersion)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return services.Conflict("this template changed after you opened it; reload the latest version before saving")
		}
		_, err = q.Exec(r.Context(), `INSERT INTO notification_template_versions
			(workspace_id,template_id,version,name,description,subject,body_text,accent_color,header_label,footer_note,button_label,created_by)
			VALUES(client_workspace_id($1),$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			p.OrgID, current.ID, nextVersion, name, description, req.Content.Subject, req.Content.BodyText,
			req.Content.AccentColor, req.Content.HeaderLabel, req.Content.FooterNote, req.Content.ButtonLabel, p.UserID)
		return err
	})
	if err != nil {
		if strings.Contains(err.Error(), "23505") {
			services.Error(w, r, services.Conflict("a notification template with this name or version already exists"))
		} else {
			services.Error(w, r, err)
		}
		return
	}
	h.DB.Audit(r.Context(), p.OrgID, p.UserID, "notification_template", current.ID, "updated",
		notificationTemplateAudit(map[string]any{"previous_version": current.Version, "version": nextVersion, "name": name}))
	services.JSON(w, http.StatusOK, map[string]any{"id": current.ID, "version": nextVersion})
}

func (h *Handler) PreviewNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	t, err := h.notificationTemplateForRequest(r, p.OrgID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	var req struct {
		Version int `json:"version"`
	}
	if err := services.Decode(r, &req); err != nil {
		services.Error(w, r, err)
		return
	}
	content, version := t.Content, t.Version
	if req.Version > 0 {
		version = req.Version
		err := h.DB.QueryRow(r.Context(), `SELECT subject,body_text,accent_color,header_label,footer_note,button_label
			FROM notification_template_versions WHERE template_id=$1 AND workspace_id=client_workspace_id($2) AND version=$3`,
			t.ID, p.OrgID, version).Scan(&content.Subject, &content.BodyText, &content.AccentColor,
			&content.HeaderLabel, &content.FooterNote, &content.ButtonLabel)
		if errors.Is(err, pgx.ErrNoRows) {
			services.Error(w, r, services.NotFound("notification template revision not found"))
			return
		}
		if err != nil {
			services.Error(w, r, err)
			return
		}
	}
	item := services.NotificationItem{Name: "Alex Morgan", Email: "alex@example.invalid", Kind: t.Kind,
		Title: "Leave request requires approval", Body: "A team member submitted a request for your review."}
	message := services.RenderNotificationTemplate(content, item, t.Channel,
		"https://portal.example.invalid/approvals", "https://portal.example.invalid/approval/sample-token")
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"template_id": t.ID, "version": version, "subject": message.Subject,
		"text": message.Text, "html": message.HTML, "sample": true,
	}})
}
