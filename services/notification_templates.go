package services

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"log/slog"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NotificationTemplateContent contains presentation data only. Provider
// credentials, approval tokens and business records are deliberately excluded.
type NotificationTemplateContent struct {
	Subject     string `json:"subject"`
	BodyText    string `json:"body_text"`
	AccentColor string `json:"accent_color"`
	HeaderLabel string `json:"header_label"`
	FooterNote  string `json:"footer_note"`
	ButtonLabel string `json:"button_label"`
}

var notificationPlaceholder = regexp.MustCompile(`\{\{\s*([a-z_]+)\s*\}\}`)
var notificationAccent = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

func notificationValues(item NotificationItem, portalURL, actionURL, channel string) map[string]string {
	return map[string]string{
		"recipient_name":     item.Name,
		"recipient_email":    item.Email,
		"notification_title": item.Title,
		"notification_body":  item.Body,
		"notification_kind":  item.Kind,
		"portal_url":         portalURL,
		"approval_url":       actionURL,
		"channel":            channel,
	}
}

// renderNotificationPlaceholders supports an explicit data whitelist. Unknown
// placeholders stay visible for correction; no arbitrary template code runs.
func renderNotificationPlaceholders(input string, values map[string]string) string {
	return notificationPlaceholder.ReplaceAllStringFunc(input, func(match string) string {
		parts := notificationPlaceholder.FindStringSubmatch(match)
		if len(parts) != 2 {
			return match
		}
		if value, ok := values[parts[1]]; ok {
			return value
		}
		return match
	})
}

func limitRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if limit < 2 {
		return ""
	}
	return string(runes[:limit-1]) + "…"
}

// limitWhatsAppText preserves a complete secure action URL even when the
// configured message body is exceptionally long.
func limitWhatsAppText(text, actionURL string) string {
	if len([]rune(text)) <= 3500 {
		return text
	}
	if actionURL != "" {
		suffix := "\nSecure approval: " + actionURL
		available := 3500 - len([]rune(suffix))
		if available > 1 {
			return limitRunes(text, available) + suffix
		}
	}
	return limitRunes(text, 3500)
}

func (d *Dispatcher) matchingTemplate(ctx context.Context, item NotificationItem, channel string) *NotificationTemplateContent {
	if d.DB == nil || item.WorkspaceID == uuid.Nil {
		return nil
	}
	var content NotificationTemplateContent
	err := d.DB.QueryRow(ctx, `SELECT subject,body_text,accent_color,header_label,footer_note,button_label
		FROM notification_templates
		WHERE workspace_id=$1 AND channel=$2 AND kind IN ($3,'all')
		  AND is_default AND is_active AND status='active'
		ORDER BY CASE WHEN kind=$3 THEN 0 ELSE 1 END,updated_at DESC LIMIT 1`,
		item.WorkspaceID, channel, item.Kind).Scan(&content.Subject, &content.BodyText, &content.AccentColor,
		&content.HeaderLabel, &content.FooterNote, &content.ButtonLabel)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			// A content customization must never prevent core notification delivery.
			slog.Warn("notification template lookup failed; using built-in content", "channel", channel, "kind", item.Kind)
		}
		return nil
	}
	return &content
}

// RenderNotificationTemplate renders a saved content revision using the same
// deterministic path as outbound delivery. HTML values are always escaped.
func RenderNotificationTemplate(content NotificationTemplateContent, item NotificationItem, channel, portalURL, actionURL string) OutboundMessage {
	values := notificationValues(item, portalURL, actionURL, channel)
	subject := strings.TrimSpace(renderNotificationPlaceholders(content.Subject, values))
	if subject == "" {
		subject = "SA Portal: " + item.Title
	}
	body := strings.TrimSpace(renderNotificationPlaceholders(content.BodyText, values))
	link := portalURL
	linkLabel := "Open in SA Portal"
	if actionURL != "" {
		link = actionURL
		linkLabel = "Review and approve/reject securely"
	}
	text := body + "\n\n" + linkLabel + ": " + link
	if footer := strings.TrimSpace(renderNotificationPlaceholders(content.FooterNote, values)); footer != "" {
		text += "\n\n" + footer
	}
	text += "\n\nThis is an automated SA Portal notification."
	if channel == ChannelWhatsApp {
		text = limitWhatsAppText(text, actionURL)
	}
	htmlBody := ""
	if channel == ChannelEmail {
		htmlBody = renderCustomNotificationEmail(content, item, subject, body, portalURL, actionURL)
	}
	return OutboundMessage{Channel: channel, RecipientName: item.Name, Subject: subject, Text: text, HTML: htmlBody, ApprovalURL: actionURL}
}

func renderCustomNotificationEmail(content NotificationTemplateContent, item NotificationItem, subject, body, portalURL, actionURL string) string {
	const layout = `<!doctype html><html><body style="margin:0;background:#f4f6f8;font-family:Arial,sans-serif;color:#17212b"><div style="max-width:620px;margin:24px auto;background:#fff;border-radius:12px;overflow:hidden;border:1px solid #e3e8ed"><div style="padding:22px 28px;background:{{.Accent}};color:#fff"><strong style="font-size:20px">{{.Header}}</strong><div style="font-size:12px;opacity:.78;margin-top:4px">Business workspace notification</div></div><div style="padding:28px"><h1 style="font-size:22px;line-height:1.35;margin:0 0 16px">{{.Subject}}</h1><div style="line-height:1.65;color:#4c5965">{{.Body}}</div><p style="margin:28px 0">{{if .Action}}<a href="{{.Action}}" style="display:inline-block;background:{{.Accent}};color:#fff;text-decoration:none;padding:13px 22px;border-radius:8px;font-weight:bold">{{.Button}}</a>{{else}}<a href="{{.Portal}}" style="display:inline-block;background:{{.Accent}};color:#fff;text-decoration:none;padding:13px 22px;border-radius:8px;font-weight:bold">{{.Button}}</a>{{end}}</p>{{if .Action}}<p style="font-size:13px;color:#66737f">The secure link expires and can be used once. You will confirm the decision before anything changes.</p>{{end}}{{if .Footer}}<p style="font-size:12px;color:#7a8792;border-top:1px solid #e8ecef;padding-top:18px;margin-top:28px">{{.Footer}}</p>{{end}}<p style="font-size:12px;color:#7a8792">Automated notification from SA Portal. Please do not reply to this email.</p></div></div></body></html>`
	accent := strings.ToUpper(strings.TrimSpace(content.AccentColor))
	if !notificationAccent.MatchString(accent) {
		accent = "#17212B"
	}
	header := strings.TrimSpace(content.HeaderLabel)
	if header == "" {
		header = "SA Portal"
	}
	button := strings.TrimSpace(content.ButtonLabel)
	if button == "" {
		button = "Open SA Portal"
		if actionURL != "" {
			button = "Review approval"
		}
	}
	safeBody := strings.ReplaceAll(template.HTMLEscapeString(body), "\n", "<br>")
	var output bytes.Buffer
	_ = template.Must(template.New("custom-notification").Parse(layout)).Execute(&output, map[string]any{
		"Accent": accent, "Header": header, "Subject": subject, "Body": template.HTML(safeBody),
		"Portal": portalURL, "Action": actionURL, "Button": button,
		"Footer": renderNotificationPlaceholders(content.FooterNote, notificationValues(item, portalURL, actionURL, ChannelEmail)),
	})
	return output.String()
}
