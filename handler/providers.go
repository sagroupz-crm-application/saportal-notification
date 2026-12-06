// Package handler — providers.go: workspace provider administration and logs.
package handler

import (
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"notification/services"
)

type providerInput struct {
	Enabled      bool   `json:"enabled"`
	APIKey       string `json:"api_key,omitempty"`
	FromEmail    string `json:"from_email,omitempty"`
	FromName     string `json:"from_name,omitempty"`
	Region       string `json:"region,omitempty"`
	AuthID       string `json:"auth_id,omitempty"`
	AuthToken    string `json:"auth_token,omitempty"`
	SourceNumber string `json:"source_number,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
}

func (h *Handler) workspace(r *http.Request) (uuid.UUID, error) {
	p, _ := services.FromContext(r.Context())
	var id uuid.UUID
	err := h.DB.QueryRow(r.Context(), `SELECT client_workspace_id($1)`, p.OrgID).Scan(&id)
	return id, err
}

func providerOutput(config services.ProviderConfig) map[string]any {
	return map[string]any{
		"channel": config.Channel, "provider": config.Provider, "enabled": config.Enabled,
		"public_config": config.Public, "credentials_configured": config.Configured, "updated_at": config.UpdatedAt,
	}
}

func (h *Handler) ListProviders(w http.ResponseWriter, r *http.Request) {
	workspaceID, err := h.workspace(r)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	email, err := h.Configs.ConfiguredOrDefault(r.Context(), workspaceID, services.ChannelEmail, services.ProviderSendGrid)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	whatsapp, err := h.Configs.ConfiguredOrDefault(r.Context(), workspaceID, services.ChannelWhatsApp, services.ProviderKarix)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"email": providerOutput(email), "whatsapp": providerOutput(whatsapp)}})
}

func mergedSecrets(existing map[string]string, updates map[string]string) map[string]string {
	result := map[string]string{}
	for key, value := range existing {
		result[key] = value
	}
	for key, value := range updates {
		if strings.TrimSpace(value) != "" {
			result[key] = value
		}
	}
	return result
}

func validateProvider(config services.ProviderConfig) error {
	if config.Channel == services.ChannelEmail {
		if config.Enabled && strings.TrimSpace(config.Secrets["api_key"]) == "" {
			return services.BadRequest("SendGrid API key is required before enabling email")
		}
		from := strings.TrimSpace(config.Public["from_email"])
		if config.Enabled && from == "" {
			return services.BadRequest("A SendGrid verified sender email is required")
		}
		if from != "" {
			address, err := mail.ParseAddress(from)
			if err != nil || address.Address != from {
				return services.BadRequest("Enter a valid sender email without a display-name wrapper")
			}
		}
		if config.Public["region"] != "" && config.Public["region"] != "global" && config.Public["region"] != "eu" {
			return services.BadRequest("SendGrid region must be global or eu")
		}
		return nil
	}
	if config.Enabled {
		if strings.TrimSpace(config.Secrets["auth_id"]) == "" || strings.TrimSpace(config.Secrets["auth_token"]) == "" {
			return services.BadRequest("Karix auth ID and auth token are required before enabling WhatsApp")
		}
		if _, err := services.NormalizeE164(config.Public["source_number"]); err != nil {
			return services.BadRequest("Karix source number: " + err.Error())
		}
	}
	if endpoint := strings.TrimSpace(config.Public["endpoint"]); endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return services.BadRequest("Karix endpoint must be a valid HTTPS URL without credentials, query or fragment")
		}
	}
	return nil
}

func (h *Handler) PutProvider(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	channel := r.PathValue("channel")
	if channel != services.ChannelEmail && channel != services.ChannelWhatsApp {
		services.Error(w, r, services.NotFound("unknown notification channel"))
		return
	}
	var input providerInput
	if err := services.Decode(r, &input); err != nil {
		services.Error(w, r, err)
		return
	}
	if len(input.APIKey) > 4096 || len(input.AuthToken) > 4096 || len(input.AuthID) > 512 || len(input.Endpoint) > 2048 || len(input.FromName) > 200 {
		services.Error(w, r, services.BadRequest("provider configuration exceeds the allowed size"))
		return
	}
	workspaceID, err := h.workspace(r)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	provider := services.ProviderSendGrid
	if channel == services.ChannelWhatsApp {
		provider = services.ProviderKarix
	}
	existing, err := h.Configs.ConfiguredOrDefault(r.Context(), workspaceID, channel, provider)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	secrets := map[string]string{}
	if input.APIKey != "" {
		secrets["api_key"] = strings.TrimSpace(input.APIKey)
	}
	if input.AuthID != "" {
		secrets["auth_id"] = strings.TrimSpace(input.AuthID)
	}
	if input.AuthToken != "" {
		secrets["auth_token"] = strings.TrimSpace(input.AuthToken)
	}
	config := services.ProviderConfig{WorkspaceID: workspaceID, Channel: channel, Provider: provider, Enabled: input.Enabled, Public: map[string]string{}, Secrets: secrets}
	if channel == services.ChannelEmail {
		config.Public["from_email"] = strings.TrimSpace(input.FromEmail)
		config.Public["from_name"] = strings.TrimSpace(input.FromName)
		config.Public["region"] = input.Region
		if config.Public["region"] == "" {
			config.Public["region"] = "global"
		}
	} else {
		config.Public["source_number"] = strings.TrimSpace(input.SourceNumber)
		config.Public["endpoint"] = strings.TrimSpace(input.Endpoint)
		if config.Public["endpoint"] == "" {
			config.Public["endpoint"] = "https://api.karix.io/message/"
		}
	}
	config.Secrets = mergedSecrets(existing.Secrets, secrets)
	if err := validateProvider(config); err != nil {
		services.Error(w, r, err)
		return
	}
	if err := h.Configs.Save(r.Context(), config, p.UserID); err != nil {
		services.Error(w, r, err)
		return
	}
	h.DB.Audit(r.Context(), p.OrgID, p.UserID, "notification_provider", workspaceID, "update", fmt.Sprintf(`{"channel":%q,"provider":%q,"enabled":%t}`, channel, provider, input.Enabled))
	h.ListProviders(w, r)
}

func (h *Handler) TestProvider(w http.ResponseWriter, r *http.Request) {
	p, _ := services.FromContext(r.Context())
	var input struct {
		Channel   string `json:"channel"`
		Recipient string `json:"recipient"`
	}
	if err := services.Decode(r, &input); err != nil {
		services.Error(w, r, err)
		return
	}
	if input.Channel != services.ChannelEmail && input.Channel != services.ChannelWhatsApp {
		services.Error(w, r, services.BadRequest("channel must be email or whatsapp"))
		return
	}
	workspaceID, err := h.workspace(r)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	provider := services.ProviderSendGrid
	if input.Channel == services.ChannelWhatsApp {
		provider = services.ProviderKarix
	}
	config, err := h.Configs.ConfiguredOrDefault(r.Context(), workspaceID, input.Channel, provider)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	var name, email, mobile string
	var role services.Role
	_ = h.DB.QueryRow(r.Context(), `SELECT name,email::text,COALESCE(NULLIF(mobile,''),phone,''),role FROM users WHERE id=$1`, p.UserID).Scan(&name, &email, &mobile, &role)
	recipient := strings.TrimSpace(input.Recipient)
	if recipient == "" && input.Channel == services.ChannelEmail {
		recipient = email
	} else if recipient == "" {
		recipient = mobile
	}
	if input.Channel == services.ChannelEmail {
		if address, parseErr := mail.ParseAddress(recipient); parseErr != nil || address.Address != recipient {
			services.Error(w, r, services.BadRequest("enter a valid test email address"))
			return
		}
	} else if _, err := services.NormalizeE164(recipient); err != nil {
		services.Error(w, r, services.BadRequest(err.Error()))
		return
	}
	item := services.NotificationItem{OrgID: p.OrgID, WorkspaceID: workspaceID, UserID: p.UserID, Name: name, Email: email, Mobile: mobile, Role: role, Link: "/settings"}
	result, sendErr := h.Dispatcher.SendTest(r.Context(), config, item, input.Channel, recipient)
	status := "sent"
	errorMessage := ""
	if sendErr != nil {
		status, errorMessage = "failed", sendErr.Error()
	}
	var deliveryID uuid.UUID
	_ = h.DB.QueryRow(r.Context(), `INSERT INTO notification_deliveries(workspace_id,org_id,user_id,channel,provider,destination,status,attempts,provider_message_id,last_error,sent_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,1,NULLIF($8,''),NULLIF($9,''),CASE WHEN $7='sent' THEN now() END RETURNING id`, workspaceID, p.OrgID, p.UserID, input.Channel, provider, recipient, status, result.MessageID, errorMessage).Scan(&deliveryID)
	if sendErr != nil {
		services.JSON(w, http.StatusBadGateway, map[string]any{"error": map[string]string{"code": "provider_test_failed", "message": sendErr.Error()}, "delivery_id": deliveryID})
		return
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"status": status, "delivery_id": deliveryID, "provider_message_id": result.MessageID}})
}

func maskDestination(channel, destination string) string {
	if destination == "" {
		return ""
	}
	if channel == services.ChannelEmail {
		parts := strings.SplitN(destination, "@", 2)
		if len(parts) == 2 {
			prefix := parts[0]
			if len(prefix) > 2 {
				prefix = prefix[:2]
			}
			return prefix + "***@" + parts[1]
		}
	}
	if len(destination) > 4 {
		return "***" + destination[len(destination)-4:]
	}
	return "***"
}

func (h *Handler) ListDeliveries(w http.ResponseWriter, r *http.Request) {
	workspaceID, err := h.workspace(r)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	pg := services.ParsePage(r)
	channel, status := r.URL.Query().Get("channel"), r.URL.Query().Get("status")
	rows, err := h.DB.Query(r.Context(), `SELECT d.id,d.notification_id,d.channel,d.provider,COALESCE(d.destination,''),d.status,d.attempts,
		COALESCE(d.provider_message_id,''),COALESCE(d.last_error,''),d.next_attempt_at,d.sent_at,d.created_at,COALESCE(n.title,'Provider connection test')
		FROM notification_deliveries d LEFT JOIN notifications n ON n.id=d.notification_id
		WHERE d.workspace_id=$1 AND ($2='' OR d.channel=$2) AND ($3='' OR d.status=$3)
		ORDER BY d.created_at DESC LIMIT $4 OFFSET $5`, workspaceID, channel, status, pg.Limit, pg.Offset)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id uuid.UUID
		var notificationID *uuid.UUID
		var channel, provider, destination, status, providerID, lastError, title string
		var attempts int
		var nextAttempt time.Time
		var sentAt *time.Time
		var createdAt time.Time
		if err := rows.Scan(&id, &notificationID, &channel, &provider, &destination, &status, &attempts, &providerID, &lastError, &nextAttempt, &sentAt, &createdAt, &title); err != nil {
			services.Error(w, r, err)
			return
		}
		out = append(out, map[string]any{"id": id, "notification_id": notificationID, "channel": channel, "provider": provider,
			"destination": maskDestination(channel, destination), "status": status, "attempts": attempts, "provider_message_id": providerID,
			"last_error": lastError, "next_attempt_at": nextAttempt, "sent_at": sentAt, "created_at": createdAt, "title": title})
	}
	services.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) RetryDelivery(w http.ResponseWriter, r *http.Request) {
	workspaceID, err := h.workspace(r)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	tag, err := h.DB.Exec(r.Context(), `UPDATE notification_deliveries SET status='pending',attempts=0,last_error=NULL,next_attempt_at=now(),updated_at=now()
		WHERE id=$1 AND workspace_id=$2 AND status='failed' AND notification_id IS NOT NULL`, r.PathValue("id"), workspaceID)
	if err != nil {
		services.Error(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		services.Error(w, r, services.NotFound("failed notification delivery not found"))
		return
	}
	services.JSON(w, http.StatusOK, map[string]string{"status": "pending"})
}
