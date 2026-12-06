// Package services — mailer.go: unified email and WhatsApp dispatcher.
package services

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
)

type Dispatcher struct {
	DB           *Pool
	Providers    ProviderSender
	Configs      *ProviderStore
	Actions      *ActionService
	PublicAppURL string
	BatchSize    int
	MaxAttempts  int
}

func (d *Dispatcher) Start(ctx context.Context, interval time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		d.RunOnce(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.RunOnce(ctx)
			}
		}
	}()
	return cancel
}

func (d *Dispatcher) batchSize() int {
	if d.BatchSize > 0 && d.BatchSize <= 200 {
		return d.BatchSize
	}
	return 50
}

func (d *Dispatcher) maxAttempts() int {
	if d.MaxAttempts > 0 && d.MaxAttempts <= 20 {
		return d.MaxAttempts
	}
	return 5
}

// RunOnce queues newly created notifications only after a provider is first
// configured. Enabling a provider therefore never spams historical records.
func (d *Dispatcher) RunOnce(ctx context.Context) {
	if _, err := d.DB.Exec(ctx, `WITH candidates AS (
		SELECT n.id,n.org_id,n.user_id,w.id AS workspace_id,c.channel,c.provider,
			CASE WHEN c.channel='email' THEN u.email::text ELSE COALESCE(NULLIF(u.mobile,''),u.phone) END AS destination
		FROM notifications n
		JOIN users u ON u.id=n.user_id AND u.is_active
		JOIN client_workspaces w ON w.id=client_workspace_id(n.org_id)
		JOIN notification_provider_configs c ON c.workspace_id=w.id AND c.enabled AND n.created_at>=c.created_at
	)
	INSERT INTO notification_deliveries(notification_id,workspace_id,org_id,user_id,channel,provider,destination,status,last_error)
	SELECT id,workspace_id,org_id,user_id,channel,provider,destination,
		CASE WHEN NULLIF(trim(destination),'') IS NULL THEN 'skipped' ELSE 'pending' END,
		CASE WHEN NULLIF(trim(destination),'') IS NULL THEN 'recipient contact details are missing' END
	FROM candidates ON CONFLICT(notification_id,channel) DO NOTHING`); err != nil {
		slog.Warn("notification queue failed", "err", err)
		return
	}
	rows, err := d.DB.Query(ctx, `SELECT DISTINCT n.id,n.org_id,w.id,n.user_id,u.email::text,COALESCE(NULLIF(u.mobile,''),u.phone,''),u.name,u.role,
		n.kind::text,n.title,COALESCE(n.body,''),COALESCE(n.link,''),n.created_at
		FROM notification_deliveries d
		JOIN notifications n ON n.id=d.notification_id
		JOIN users u ON u.id=n.user_id AND u.is_active
		JOIN client_workspaces w ON w.id=d.workspace_id
		JOIN notification_provider_configs c ON c.workspace_id=w.id AND c.channel=d.channel AND c.enabled
		WHERE d.notification_id IS NOT NULL AND d.status IN ('pending','failed') AND d.attempts<$1 AND d.next_attempt_at<=now()
		ORDER BY n.created_at LIMIT $2`, d.maxAttempts(), d.batchSize())
	if err != nil {
		slog.Warn("notification batch query failed", "err", err)
		return
	}
	items := []NotificationItem{}
	for rows.Next() {
		var item NotificationItem
		if err := rows.Scan(&item.ID, &item.OrgID, &item.WorkspaceID, &item.UserID, &item.Email, &item.Mobile, &item.Name, &item.Role,
			&item.Kind, &item.Title, &item.Body, &item.Link, &item.CreatedAt); err == nil {
			items = append(items, item)
		}
	}
	rows.Close()
	for _, item := range items {
		d.deliver(ctx, item, ChannelEmail)
		d.deliver(ctx, item, ChannelWhatsApp)
	}
}

func (d *Dispatcher) claim(item NotificationItem, channel string) (bool, error) {
	tag, err := d.DB.Exec(context.Background(), `UPDATE notification_deliveries d SET status='processing',updated_at=now()
		WHERE d.notification_id=$1 AND d.channel=$2 AND d.status IN ('pending','failed') AND d.attempts<$3
		  AND d.next_attempt_at<=now() AND EXISTS(SELECT 1 FROM notification_provider_configs c
		    WHERE c.workspace_id=d.workspace_id AND c.channel=d.channel AND c.enabled)`, item.ID, channel, d.maxAttempts())
	return tag.RowsAffected() == 1, err
}

func (d *Dispatcher) deliver(ctx context.Context, item NotificationItem, channel string) {
	claimed, err := d.claim(item, channel)
	if err != nil || !claimed {
		return
	}
	config, err := d.Configs.Get(ctx, item.WorkspaceID, channel)
	if err != nil {
		d.fail(item.ID, channel, 0, err)
		return
	}
	actionURL := ""
	if d.Actions != nil {
		actionURL, err = d.Actions.ActionURL(ctx, item, channel)
		if err != nil {
			slog.Warn("approval action creation failed", "notification", item.ID, "err", err)
			err = nil // delivery still opens the normal portal approval inbox
		}
	}
	recipient := item.Email
	if channel == ChannelWhatsApp {
		recipient = item.Mobile
	}
	message := d.message(ctx, item, channel, recipient, actionURL)
	result, sendErr := d.Providers.Send(ctx, config, message)
	if sendErr != nil {
		var attempts int
		_ = d.DB.QueryRow(context.Background(), `SELECT attempts FROM notification_deliveries WHERE notification_id=$1 AND channel=$2`, item.ID, channel).Scan(&attempts)
		d.fail(item.ID, channel, attempts+1, sendErr)
		return
	}
	_, _ = d.DB.Exec(context.Background(), `UPDATE notification_deliveries SET status='sent',attempts=attempts+1,provider_message_id=NULLIF($3,''),last_error=NULL,sent_at=now(),updated_at=now()
		WHERE notification_id=$1 AND channel=$2`, item.ID, channel, result.MessageID)
	if channel == ChannelEmail {
		_, _ = d.DB.Exec(context.Background(), `UPDATE notifications SET emailed_at=now() WHERE id=$1`, item.ID)
	}
	slog.Info("notification accepted by provider", "channel", channel, "provider", config.Provider, "notification", item.ID)
}

func (d *Dispatcher) fail(notificationID uuid.UUID, channel string, attempts int, sendErr error) {
	if attempts < 1 {
		attempts = 1
	}
	backoff := time.Minute * time.Duration(1<<min(attempts-1, 6))
	_, _ = d.DB.Exec(context.Background(), `UPDATE notification_deliveries SET status='failed',attempts=$3,last_error=left($4,1000),next_attempt_at=now()+$5::interval,updated_at=now()
		WHERE notification_id=$1 AND channel=$2`, notificationID, channel, attempts, sendErr.Error(), backoff.String())
	slog.Warn("notification provider failed", "channel", channel, "notification", notificationID, "attempt", attempts, "err", sendErr)
}

func absolutePortalLink(base, link string) string {
	if link == "" {
		return strings.TrimRight(base, "/") + "/notifications"
	}
	if strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "http://") {
		return link
	}
	if strings.HasPrefix(link, "/") {
		return strings.TrimRight(base, "/") + link
	}
	return strings.TrimRight(base, "/")
}

func (d *Dispatcher) message(ctx context.Context, item NotificationItem, channel, recipient, actionURL string) OutboundMessage {
	portalURL := absolutePortalLink(d.PublicAppURL, item.Link)
	if content := d.matchingTemplate(ctx, item, channel); content != nil {
		message := RenderNotificationTemplate(*content, item, channel, portalURL, actionURL)
		message.Recipient = recipient
		return message
	}
	text := fmt.Sprintf("Hi %s,\n\n%s\n", item.Name, item.Title)
	if item.Body != "" {
		text += "\n" + item.Body + "\n"
	}
	if actionURL != "" {
		text += "\nReview and approve/reject securely: " + actionURL + "\n"
	} else {
		text += "\nOpen in SA Portal: " + portalURL + "\n"
	}
	text += "\nThis is an automated SA Portal notification."
	if channel == ChannelWhatsApp {
		text = limitWhatsAppText(text, actionURL)
	}
	htmlBody := ""
	if channel == ChannelEmail {
		htmlBody = renderNotificationEmail(item, portalURL, actionURL)
	}
	return OutboundMessage{Channel: channel, Recipient: recipient, RecipientName: item.Name, Subject: "SA Portal: " + item.Title, Text: text, HTML: htmlBody, ApprovalURL: actionURL}
}

func renderNotificationEmail(item NotificationItem, portalURL, actionURL string) string {
	const layout = `<!doctype html><html><body style="margin:0;background:#f4f6f8;font-family:Arial,sans-serif;color:#17212b"><div style="max-width:620px;margin:24px auto;background:#fff;border-radius:12px;overflow:hidden;border:1px solid #e3e8ed"><div style="padding:22px 28px;background:#17212b;color:#fff"><strong style="font-size:20px">SA Portal</strong><div style="font-size:12px;opacity:.75;margin-top:4px">Business workspace notification</div></div><div style="padding:28px"><p>Hi {{.Name}},</p><h1 style="font-size:22px;line-height:1.35;margin:0 0 16px">{{.Title}}</h1>{{if .Body}}<p style="white-space:pre-wrap;line-height:1.6;color:#4c5965">{{.Body}}</p>{{end}}<p style="margin:28px 0">{{if .Action}}<a href="{{.Action}}" style="display:inline-block;background:#b5162c;color:#fff;text-decoration:none;padding:13px 22px;border-radius:8px;font-weight:bold">Review approval</a>{{else}}<a href="{{.Portal}}" style="display:inline-block;background:#b5162c;color:#fff;text-decoration:none;padding:13px 22px;border-radius:8px;font-weight:bold">Open SA Portal</a>{{end}}</p>{{if .Action}}<p style="font-size:13px;color:#66737f">The secure link expires and can be used once. You will confirm the decision before anything changes.</p>{{end}}<p style="font-size:12px;color:#7a8792;border-top:1px solid #e8ecef;padding-top:18px;margin-top:28px">Automated notification from SA Portal. Please do not reply to this email.</p></div></div></body></html>`
	var output bytes.Buffer
	_ = template.Must(template.New("notification").Parse(layout)).Execute(&output, map[string]any{"Name": item.Name, "Title": item.Title, "Body": item.Body, "Portal": portalURL, "Action": actionURL})
	return output.String()
}

// SendTest uses the saved workspace provider and never exposes credentials to
// the administration UI.
func (d *Dispatcher) SendTest(ctx context.Context, config ProviderConfig, item NotificationItem, channel, recipient string) (ProviderResult, error) {
	item.Title = "SA Portal test notification"
	item.Body = "Your " + channel + " provider is configured correctly. Future notifications will use this channel."
	return d.Providers.Send(ctx, config, d.message(ctx, item, channel, recipient, ""))
}
