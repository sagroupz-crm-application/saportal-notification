// Package services — actions.go: signed, expiring, single-use approval links.
package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type NotificationItem struct {
	ID          uuid.UUID
	OrgID       uuid.UUID
	WorkspaceID uuid.UUID
	UserID      uuid.UUID
	Email       string
	Mobile      string
	Name        string
	Role        Role
	Kind        string
	Title       string
	Body        string
	Link        string
	CreatedAt   time.Time
}

type ActionTarget struct {
	ID             uuid.UUID
	NotificationID uuid.UUID
	WorkspaceID    uuid.UUID
	OrgID          uuid.UUID
	UserID         uuid.UUID
	CallbackURL    string
	CallbackKind   string
	ExpiresAt      time.Time
	ProcessingAt   *time.Time
	UsedAt         *time.Time
	Decision       *string
	Title          string
	Body           string
	PortalLink     string
	UserName       string
	UserEmail      string
	UserRole       Role
	UserActive     bool
}

type ActionService struct {
	DB               *Pool
	JWT              *Manager
	secret           []byte
	HTTPClient       *http.Client
	IdentityURL      string
	ProjectURL       string
	TrackingURL      string
	ExpenseURL       string
	LeavesURL        string
	PublicGatewayURL string
	ApprovalTTL      time.Duration
}

func NewActionService(db *Pool, jwtm *Manager, secret string) *ActionService {
	digest := sha256.Sum256([]byte(secret + ":notification-action-links"))
	return &ActionService{DB: db, JWT: jwtm, secret: digest[:], HTTPClient: &http.Client{Timeout: 25 * time.Second}, ApprovalTTL: 48 * time.Hour}
}

func serviceURL(base, path string) string { return strings.TrimRight(base, "/") + path }

func actionUUID(value string) (uuid.UUID, bool) {
	id, err := uuid.Parse(value)
	return id, err == nil && id != uuid.Nil
}

func pathUUID(path, prefix string) (uuid.UUID, bool) {
	if !strings.HasPrefix(path, prefix) {
		return uuid.Nil, false
	}
	part := strings.TrimPrefix(path, prefix)
	if part == "" || strings.Contains(part, "/") {
		return uuid.Nil, false
	}
	return actionUUID(part)
}

// resolveAction finds the currently pending record. Status-only notifications
// deliberately do not acquire approval buttons.
func (s *ActionService) resolveAction(ctx context.Context, item NotificationItem) (callbackURL, kind string, ok bool, err error) {
	if item.Kind != "approval" {
		return "", "", false, nil
	}
	link, parseErr := url.Parse(item.Link)
	if parseErr != nil {
		return "", "", false, nil
	}
	query := link.Query()
	if id, valid := actionUUID(query.Get("instance")); valid {
		var taskID uuid.UUID
		err = s.DB.QueryRow(ctx, `SELECT t.id FROM workflow_task t JOIN workflow_instance i ON i.id=t.instance_id
			WHERE t.instance_id=$1 AND t.assignee_id=$2 AND t.workspace_id=$3 AND t.status='open'
			  AND i.state IN ('pending','escalated') ORDER BY t.created_at DESC LIMIT 1`, id, item.UserID, item.WorkspaceID).Scan(&taskID)
		if err == nil {
			return serviceURL(s.IdentityURL, "/api/v1/workflows/tasks/"+taskID.String()+"/decision"), "workflow", true, nil
		}
		if err != pgx.ErrNoRows {
			return "", "", false, err
		}
	}
	if id, valid := actionUUID(query.Get("highlight")); valid && link.Path == "/opportunities" {
		var pending bool
		err = s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM projects WHERE id=$1 AND org_id=$2 AND approver_id=$3 AND approval_status='pending')`, id, item.OrgID, item.UserID).Scan(&pending)
		if err != nil {
			return "", "", false, err
		}
		if pending {
			return serviceURL(s.ProjectURL, "/api/v1/opportunity-approvals/"+id.String()+"/decide"), "opportunity", true, nil
		}
	}
	if id, valid := actionUUID(query.Get("daily_log_id")); valid {
		var stage string
		err = s.DB.QueryRow(ctx, `SELECT approval::text FROM daily_logs WHERE id=$1 AND org_in_subtree(org_id,$2) AND user_id<>$3`, id, item.OrgID, item.UserID).Scan(&stage)
		if err == nil {
			if stage == "pending_lead" && (item.Role == RoleManager || item.Role == RoleLead || item.Role == RoleSuperAdmin) {
				return serviceURL(s.TrackingURL, "/api/v1/daily-logs/"+id.String()+"/lead-decision"), "attendance", true, nil
			}
			if stage == "pending_hr" && (item.Role == RoleHRAdmin || item.Role == RoleSuperAdmin) {
				return serviceURL(s.TrackingURL, "/api/v1/daily-logs/"+id.String()+"/hr-decision"), "attendance", true, nil
			}
		} else if err != pgx.ErrNoRows {
			return "", "", false, err
		}
	}
	if id, valid := actionUUID(query.Get("stage_request_id")); valid && (item.Role == RoleManager || item.Role == RoleLead || item.Role == RoleHRAdmin || item.Role == RoleSuperAdmin) {
		var pending bool
		err = s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM stage_change_requests WHERE id=$1 AND org_id=$2 AND status='pending')`, id, item.OrgID).Scan(&pending)
		if err == nil && pending {
			return serviceURL(s.ProjectURL, "/api/v1/stage-requests/"+id.String()+"/decide"), "stage", true, nil
		}
	}
	if id, valid := actionUUID(query.Get("request_id")); valid {
		var step int
		var status string
		var allowed bool
		err = s.DB.QueryRow(ctx, `SELECT workflow_step,status::text,workflow_approver_matches(org_id,'leave',workflow_step,$2,user_id)
			FROM leave_requests WHERE id=$1 AND org_in_subtree(org_id,$3) AND status IN ('pending_lead','pending_hr') AND user_id<>$2`, id, item.UserID, item.OrgID).Scan(&step, &status, &allowed)
		if err == nil {
			if step > 0 && allowed {
				return serviceURL(s.LeavesURL, "/api/v1/leaves/requests/"+id.String()+"/workflow"), "leave", true, nil
			}
			if step == 0 && status == "pending_lead" && (item.Role == RoleManager || item.Role == RoleLead) {
				return serviceURL(s.LeavesURL, "/api/v1/leaves/requests/"+id.String()+"/lead"), "leave", true, nil
			}
			if step == 0 && status == "pending_hr" && (item.Role == RoleHRAdmin || item.Role == RoleSuperAdmin) {
				return serviceURL(s.LeavesURL, "/api/v1/leaves/requests/"+id.String()+"/hr"), "leave", true, nil
			}
		} else if err != pgx.ErrNoRows {
			return "", "", false, err
		}
	}
	if id, valid := actionUUID(query.Get("trip_id")); valid {
		var step int
		var owner uuid.UUID
		var allowed bool
		err = s.DB.QueryRow(ctx, `SELECT workflow_step,user_id,workflow_approver_matches(org_id,'travel',workflow_step,$2,user_id)
			FROM travel_trips WHERE id=$1 AND org_in_subtree(org_id,$3) AND status='submitted'`, id, item.UserID, item.OrgID).Scan(&step, &owner, &allowed)
		if err == nil && owner != item.UserID && ((step > 0 && allowed) || (step == 0 && (item.Role == RoleManager || item.Role == RoleLead || item.Role == RoleHRAdmin || item.Role == RoleSuperAdmin))) {
			return serviceURL(s.ExpenseURL, "/api/v1/trips/"+id.String()+"/decision"), "travel", true, nil
		} else if err != nil && err != pgx.ErrNoRows {
			return "", "", false, err
		}
	}
	if id, valid := pathUUID(link.Path, "/claims/"); valid {
		var step int
		var status string
		var owner uuid.UUID
		var allowed bool
		err = s.DB.QueryRow(ctx, `SELECT workflow_step,status::text,user_id,workflow_approver_matches(org_id,'claim',workflow_step,$2,user_id)
			FROM claims WHERE id=$1 AND org_id=$3 AND status IN ('submitted','tier1_approved')`, id, item.UserID, item.OrgID).Scan(&step, &status, &owner, &allowed)
		if err == nil && owner != item.UserID {
			if step > 0 && allowed {
				return serviceURL(s.ExpenseURL, "/api/v1/claims/"+id.String()+"/workflow-decision"), "claim", true, nil
			}
			if step == 0 && status == "submitted" && (item.Role == RoleManager || item.Role == RoleLead || item.Role == RoleSuperAdmin) {
				return serviceURL(s.ExpenseURL, "/api/v1/claims/"+id.String()+"/tier1-decision"), "claim", true, nil
			}
			if step == 0 && status == "tier1_approved" && (item.Role == RoleHRAdmin || item.Role == RoleSuperAdmin) {
				return serviceURL(s.ExpenseURL, "/api/v1/claims/"+id.String()+"/tier2-decision"), "claim", true, nil
			}
		} else if err != nil && err != pgx.ErrNoRows {
			return "", "", false, err
		}
	}
	if id, valid := pathUUID(link.Path, "/visits/"); valid && (item.Role == RoleManager || item.Role == RoleLead || item.Role == RoleSuperAdmin) {
		var pending bool
		err = s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM visits WHERE id=$1 AND org_id=$2 AND status='pending_approval')`, id, item.OrgID).Scan(&pending)
		if err == nil && pending {
			return serviceURL(s.TrackingURL, "/api/v1/visits/"+id.String()), "visit", true, nil
		}
	}
	return "", "", false, nil
}

func (s *ActionService) token(target ActionTarget) string {
	mac := hmac.New(sha256.New, s.secret)
	_, _ = fmt.Fprintf(mac, "%s|%s|%s|%s", target.ID, target.UserID, target.OrgID, target.ExpiresAt.UTC().Format(time.RFC3339Nano))
	return target.ID.String() + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *ActionService) validSignature(target ActionTarget, signature string) bool {
	expected := strings.TrimPrefix(s.token(target), target.ID.String()+".")
	provided, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return false
	}
	wanted, err := base64.RawURLEncoding.DecodeString(expected)
	return err == nil && hmac.Equal(provided, wanted)
}

func (s *ActionService) ActionURL(ctx context.Context, item NotificationItem, channel string) (string, error) {
	callbackURL, kind, ok, err := s.resolveAction(ctx, item)
	if err != nil || !ok {
		return "", err
	}
	var id uuid.UUID
	err = s.DB.QueryRow(ctx, `INSERT INTO notification_action_tokens(notification_id,workspace_id,org_id,user_id,callback_url,callback_kind,expires_at)
		VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(notification_id) DO NOTHING RETURNING id`, item.ID, item.WorkspaceID, item.OrgID, item.UserID, callbackURL, kind, time.Now().Add(s.ApprovalTTL)).Scan(&id)
	if err == pgx.ErrNoRows {
		err = s.DB.QueryRow(ctx, `SELECT id FROM notification_action_tokens WHERE notification_id=$1`, item.ID).Scan(&id)
	}
	if err != nil {
		return "", err
	}
	target, err := s.load(ctx, id)
	if err != nil || target.UsedAt != nil || time.Now().After(target.ExpiresAt) {
		return "", err
	}
	return strings.TrimRight(s.PublicGatewayURL, "/") + "/api/v1/notification-actions/" + s.token(target) + "?channel=" + url.QueryEscape(channel), nil
}

func (s *ActionService) load(ctx context.Context, id uuid.UUID) (ActionTarget, error) {
	var target ActionTarget
	err := s.DB.QueryRow(ctx, `SELECT a.id,a.notification_id,a.workspace_id,a.org_id,a.user_id,a.callback_url,a.callback_kind,
		a.expires_at,a.processing_at,a.used_at,a.decision,n.title,COALESCE(n.body,''),COALESCE(n.link,''),u.name,u.email::text,u.role,u.is_active
		FROM notification_action_tokens a JOIN notifications n ON n.id=a.notification_id JOIN users u ON u.id=a.user_id WHERE a.id=$1`, id).
		Scan(&target.ID, &target.NotificationID, &target.WorkspaceID, &target.OrgID, &target.UserID, &target.CallbackURL, &target.CallbackKind,
			&target.ExpiresAt, &target.ProcessingAt, &target.UsedAt, &target.Decision, &target.Title, &target.Body, &target.PortalLink,
			&target.UserName, &target.UserEmail, &target.UserRole, &target.UserActive)
	return target, err
}

func (s *ActionService) LoadToken(ctx context.Context, raw string) (ActionTarget, error) {
	idText, signature, found := strings.Cut(raw, ".")
	id, err := uuid.Parse(idText)
	if !found || err != nil || len(signature) < 20 {
		return ActionTarget{}, Unauthorized("invalid approval link")
	}
	target, err := s.load(ctx, id)
	if err != nil {
		return ActionTarget{}, Unauthorized("approval link is no longer available")
	}
	if !s.validSignature(target, signature) {
		return ActionTarget{}, Unauthorized("invalid approval link signature")
	}
	return target, nil
}

// Claim atomically prevents two browser sessions from deciding the same link.
func (s *ActionService) Claim(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := s.DB.Exec(ctx, `UPDATE notification_action_tokens SET processing_at=now()
		WHERE id=$1 AND used_at IS NULL AND expires_at>now() AND (processing_at IS NULL OR processing_at<now()-interval '2 minutes')`, id)
	return tag.RowsAffected() == 1, err
}

func (s *ActionService) Release(ctx context.Context, id uuid.UUID) {
	_, _ = s.DB.Exec(ctx, `UPDATE notification_action_tokens SET processing_at=NULL WHERE id=$1 AND used_at IS NULL`, id)
}

func (s *ActionService) Complete(ctx context.Context, id uuid.UUID, decision, channel string) error {
	_, err := s.DB.Exec(ctx, `UPDATE notification_action_tokens SET used_at=now(),processing_at=NULL,decision=$2,channel=$3 WHERE id=$1 AND used_at IS NULL`, id, decision, channel)
	return err
}

func actionRequest(target ActionTarget, decision, comment string) (string, []byte) {
	url := target.CallbackURL
	var payload map[string]any
	switch target.CallbackKind {
	case "workflow":
		payload = map[string]any{"action": decision, "comment": comment}
	case "opportunity":
		payload = map[string]any{"decision": map[string]string{"approve": "approved", "reject": "rejected"}[decision], "note": comment}
	case "stage":
		payload = map[string]any{"decision": map[string]string{"approve": "approved", "reject": "rejected"}[decision]}
	case "visit":
		url += "/" + map[string]string{"approve": "approve", "reject": "reject"}[decision]
		payload = map[string]any{"remarks": comment}
	case "claim":
		if strings.HasSuffix(url, "/workflow-decision") {
			payload = map[string]any{"action": decision, "remarks": comment}
		} else {
			payload = map[string]any{"approve": decision == "approve", "remarks": comment}
		}
	default:
		payload = map[string]any{"action": decision, "remarks": comment}
	}
	raw, _ := json.Marshal(payload)
	return url, raw
}

// Execute calls the original module API with a five-minute user token. Every
// existing role, hierarchy, self-approval and status check remains authoritative.
func (s *ActionService) Execute(ctx context.Context, target ActionTarget, decision, comment string) error {
	if !target.UserActive {
		return Forbidden("the approver account is inactive")
	}
	access, err := s.JWT.IssueAccess(target.UserID, target.OrgID, target.UserRole, target.UserEmail)
	if err != nil {
		return err
	}
	callbackURL, body := actionRequest(target, decision, comment)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, callbackURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 25 * time.Second}
	}
	response, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("approval service unavailable: %w", err)
	}
	defer response.Body.Close()
	responseBody, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		message := "the business service rejected this decision"
		var payload struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(responseBody, &payload) == nil && payload.Error.Message != "" {
			message = payload.Error.Message
		}
		return &APIError{Status: response.StatusCode, Code: "approval_rejected", Message: message}
	}
	return nil
}
