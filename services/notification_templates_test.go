package services

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
)

func TestNotificationTemplatePlaceholdersAndEscapedHTML(t *testing.T) {
	item := NotificationItem{Name: `<Alex & "Team">`, Email: "alex@example.test", Kind: "approval",
		Title: "Review <request>", Body: "Amount <b>₹500</b>"}
	content := NotificationTemplateContent{
		Subject: "Action: {{notification_title}}", BodyText: "Hello {{recipient_name}}\n{{notification_body}}\n<script>alert(1)</script>",
		AccentColor: "#164E63", HeaderLabel: "SA Portal", ButtonLabel: "Review safely",
	}
	message := RenderNotificationTemplate(content, item, ChannelEmail, "https://portal.example.test/approvals", "https://api.example.test/action/secure-token")
	if !strings.Contains(message.Subject, "Review <request>") || !strings.Contains(message.Text, item.Name) || !strings.Contains(message.Text, item.Body) {
		t.Fatalf("whitelisted values were not rendered: %#v", message)
	}
	if !strings.Contains(message.Text, "https://api.example.test/action/secure-token") || message.ApprovalURL == "" {
		t.Fatal("secure approval action was not preserved")
	}
	if strings.Contains(message.HTML, "<script>") || strings.Contains(message.HTML, "<b>₹500</b>") || !strings.Contains(message.HTML, "&lt;script&gt;") {
		t.Fatalf("untrusted HTML was not escaped: %s", message.HTML)
	}
	if !strings.Contains(message.HTML, "<br>") || !strings.Contains(message.HTML, "Review safely") {
		t.Fatalf("email formatting or CTA is missing: %s", message.HTML)
	}
}

func TestNotificationTemplateFallbackWithoutDatabase(t *testing.T) {
	dispatcher := Dispatcher{PublicAppURL: "https://portal.example.test"}
	item := NotificationItem{WorkspaceID: uuid.New(), Name: "Alex", Title: "Original title", Body: "Original body", Link: "/notifications"}
	message := dispatcher.message(context.Background(), item, ChannelEmail, "alex@example.test", "")
	if message.Subject != "SA Portal: Original title" || !strings.Contains(message.Text, "Original body") || !strings.Contains(message.HTML, "Original title") {
		t.Fatalf("built-in fallback changed: %#v", message)
	}
}

func TestNotificationTemplateWhatsAppLengthPreservesApprovalURL(t *testing.T) {
	action := "https://api.example.test/api/v1/notification-actions/a-secure-single-use-token"
	content := NotificationTemplateContent{BodyText: strings.Repeat("🙂 Unicode body ", 1000), AccentColor: "#17212B"}
	message := RenderNotificationTemplate(content, NotificationItem{Name: "Alex", Kind: "approval"}, ChannelWhatsApp, "https://portal.example.test", action)
	if count := utf8.RuneCountInString(message.Text); count > 3500 {
		t.Fatalf("WhatsApp body has %d runes", count)
	}
	if !strings.HasSuffix(message.Text, action) || !strings.Contains(message.Text, "…") {
		t.Fatal("truncation did not preserve the complete approval URL")
	}
	if message.HTML != "" {
		t.Fatal("WhatsApp messages must not contain email HTML")
	}
}

func TestNotificationTemplateUnknownPlaceholderIsNotEvaluated(t *testing.T) {
	content := NotificationTemplateContent{BodyText: "Hello {{recipient_name}} {{dangerous_call}}"}
	message := RenderNotificationTemplate(content, NotificationItem{Name: "Alex"}, ChannelWhatsApp, "https://portal.example.test", "")
	if !strings.Contains(message.Text, "Hello Alex {{dangerous_call}}") {
		t.Fatalf("unknown placeholder was unexpectedly evaluated: %s", message.Text)
	}
}

func TestNotificationTemplateUnsafeAccentFallsBack(t *testing.T) {
	content := NotificationTemplateContent{BodyText: "Hello", AccentColor: `red;background:url(https://invalid.example)`}
	message := RenderNotificationTemplate(content, NotificationItem{}, ChannelEmail, "https://portal.example.test", "")
	if !strings.Contains(message.HTML, "background:#17212B") || strings.Contains(message.HTML, "invalid.example") {
		t.Fatalf("unsafe accent was rendered: %s", message.HTML)
	}
}
