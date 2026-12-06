package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func providerResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func TestSendGridPayloadAndAuthentication(t *testing.T) {
	called := false
	providers := NewHTTPProviders(nil)
	providers.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		if r.URL.String() != "https://api.eu.sendgrid.com/v3/mail/send" || r.Header.Get("Authorization") != "Bearer sg-secret" {
			t.Fatalf("unexpected SendGrid request: %s", r.URL)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["subject"] != "Approval needed" {
			t.Fatalf("unexpected payload: %#v", body)
		}
		return providerResponse(http.StatusAccepted, ""), nil
	})}
	result, err := providers.Send(context.Background(), ProviderConfig{Provider: ProviderSendGrid, Secrets: map[string]string{"api_key": "sg-secret"}, Public: map[string]string{"from_email": "no-reply@example.test", "from_name": "SA Portal", "region": "eu"}}, OutboundMessage{Recipient: "approver@example.test", RecipientName: "Approver", Subject: "Approval needed", Text: "Review", HTML: "<p>Review</p>"})
	if err != nil || !called || result.MessageID != "" {
		t.Fatalf("SendGrid result=%#v called=%v err=%v", result, called, err)
	}
}

func TestKarixPayloadAuthenticationAndRejectedStatus(t *testing.T) {
	providers := NewHTTPProviders([]string{"api.karix.io"})
	status := "queued"
	providers.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		id, token, ok := r.BasicAuth()
		if !ok || id != "auth-id" || token != "auth-token" || r.Header.Get("api-version") != "2.0" {
			t.Fatal("Karix authentication headers were not applied")
		}
		var body struct {
			Channel     string            `json:"channel"`
			Source      string            `json:"source"`
			Destination []string          `json:"destination"`
			Content     map[string]string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Channel != "whatsapp" || body.Source != "+919111111111" || len(body.Destination) != 1 || body.Destination[0] != "+919876543210" || body.Content["text"] != "Approve in SA Portal" {
			t.Fatalf("unexpected Karix payload: %#v", body)
		}
		return providerResponse(http.StatusOK, `{"objects":[{"uid":"karix-123","status":"`+status+`","error_code":"template_rejected"}]}`), nil
	})}
	config := ProviderConfig{Provider: ProviderKarix, Secrets: map[string]string{"auth_id": "auth-id", "auth_token": "auth-token"}, Public: map[string]string{"source_number": "+919111111111"}}
	message := OutboundMessage{Recipient: "+919876543210", Text: "Approve in SA Portal"}
	result, err := providers.Send(context.Background(), config, message)
	if err != nil || result.MessageID != "karix-123" {
		t.Fatalf("Karix result=%#v err=%v", result, err)
	}
	status = "failed"
	if _, err := providers.Send(context.Background(), config, message); err == nil || !strings.Contains(err.Error(), "template_rejected") {
		t.Fatalf("Karix failed object was accepted: %v", err)
	}
}

func TestProviderRejectsHTTPError(t *testing.T) {
	providers := NewHTTPProviders(nil)
	providers.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return providerResponse(http.StatusUnauthorized, `{"errors":[{"message":"invalid API key"}]}`), nil
	})}
	_, err := providers.Send(context.Background(), ProviderConfig{Provider: ProviderSendGrid, Secrets: map[string]string{"api_key": "bad"}, Public: map[string]string{"from_email": "sender@example.test"}}, OutboundMessage{Recipient: "user@example.test"})
	if err == nil || !strings.Contains(err.Error(), "invalid API key") {
		t.Fatalf("provider error was not returned: %v", err)
	}
}

func TestNormalizeE164(t *testing.T) {
	valid := map[string]string{"+919876543210": "+919876543210", "00919876543210": "+919876543210"}
	for input, want := range valid {
		if got, err := NormalizeE164(input); err != nil || got != want {
			t.Errorf("NormalizeE164(%q)=%q,%v", input, got, err)
		}
	}
	for _, input := range []string{"", "9876543210", "+123", "+91abc654321", "+0000000000000000"} {
		if _, err := NormalizeE164(input); err == nil {
			t.Errorf("NormalizeE164(%q) unexpectedly succeeded", input)
		}
	}
}

func TestProviderCredentialEncryptionAndWorkspaceBinding(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	store := NewProviderStore(nil, key, "unused")
	workspace, other := uuid.New(), uuid.New()
	ciphertext, nonce, err := store.seal(workspace, ChannelEmail, map[string]string{"api_key": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := store.open(workspace, ChannelEmail, ciphertext, nonce)
	if err != nil || opened["api_key"] != "secret" {
		t.Fatalf("round trip failed: %#v %v", opened, err)
	}
	if _, err := store.open(other, ChannelEmail, ciphertext, nonce); err == nil {
		t.Fatal("ciphertext was accepted under another workspace")
	}
	if _, err := store.open(workspace, ChannelWhatsApp, ciphertext, nonce); err == nil {
		t.Fatal("ciphertext was accepted under another channel")
	}
}

func TestActionTokenSignatureAndRequestContracts(t *testing.T) {
	actions := NewActionService(nil, nil, "signing-secret")
	target := ActionTarget{ID: uuid.New(), UserID: uuid.New(), OrgID: uuid.New(), ExpiresAt: time.Now().Add(time.Hour)}
	raw := actions.token(target)
	parts := strings.Split(raw, ".")
	if len(parts) != 2 || !actions.validSignature(target, parts[1]) || actions.validSignature(target, parts[1]+"x") {
		t.Fatal("action signature validation failed")
	}
	for _, kind := range []string{"attendance", "leave", "travel"} {
		_, body := actionRequest(ActionTarget{CallbackKind: kind}, "approve", "looks good")
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		if payload["action"] != "approve" || payload["remarks"] != "looks good" {
			t.Fatalf("%s payload=%s", kind, body)
		}
		if _, exists := payload["approve"]; exists {
			t.Fatalf("%s received an unsupported approve field: %s", kind, body)
		}
	}
	_, legacyBody := actionRequest(ActionTarget{CallbackKind: "claim", CallbackURL: "http://local/claims/id/tier1-decision"}, "reject", "policy issue")
	_, configuredBody := actionRequest(ActionTarget{CallbackKind: "claim", CallbackURL: "http://local/claims/id/workflow-decision"}, "reject", "policy issue")
	if !strings.Contains(string(legacyBody), `"approve":false`) || strings.Contains(string(legacyBody), `"action"`) || !strings.Contains(string(configuredBody), `"action":"reject"`) {
		t.Fatalf("claim contracts differ: legacy=%s configured=%s", legacyBody, configuredBody)
	}
}

func TestProviderSaveDecodesWireBase64AndRejectsBadNonce(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	var captured queryRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/exec" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"command_tag":"INSERT 0 1"}`)
	}))
	defer server.Close()

	store := NewProviderStore(&Pool{base: server.URL, hc: server.Client()}, key, "unused")
	workspace := uuid.New()
	config := ProviderConfig{WorkspaceID: workspace, Channel: ChannelEmail, Provider: ProviderSendGrid, Public: map[string]string{"from_email": "no-reply@example.test"}, Secrets: map[string]string{"api_key": "test-secret"}}
	if err := store.Save(context.Background(), config, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(captured.SQL, "decode($6,'base64')") || !strings.Contains(captured.SQL, "decode($7,'base64')") {
		t.Fatalf("bytea parameters are not explicitly decoded: %s", captured.SQL)
	}
	if len(captured.Args) != 8 {
		t.Fatalf("unexpected argument count: %d", len(captured.Args))
	}
	ciphertext, err := base64.StdEncoding.DecodeString(captured.Args[5].(string))
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := base64.StdEncoding.DecodeString(captured.Args[6].(string))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := store.open(workspace, ChannelEmail, ciphertext, nonce)
	if err != nil || opened["api_key"] != "test-secret" {
		t.Fatalf("stored credentials do not round trip: %#v %v", opened, err)
	}
	if _, err := store.open(workspace, ChannelEmail, ciphertext, make([]byte, 16)); err == nil || !strings.Contains(err.Error(), "invalid nonce length") {
		t.Fatalf("invalid nonce was not rejected safely: %v", err)
	}
}

func TestActionExecuteIssuesUserTokenAndLeavePayload(t *testing.T) {
	jwtManager := NewManager("action-test-secret", 5*time.Minute, time.Hour)
	userID, orgID := uuid.New(), uuid.New()
	var authorization string
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/leaves/requests/request-id/workflow" {
			http.NotFound(w, r)
			return
		}
		authorization = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()

	actions := NewActionService(nil, jwtManager, "action-link-secret")
	target := ActionTarget{UserID: userID, OrgID: orgID, UserEmail: "lead@example.test", UserRole: RoleLead, UserActive: true, CallbackURL: server.URL + "/api/v1/leaves/requests/request-id/workflow", CallbackKind: "leave"}
	if err := actions.Execute(context.Background(), target, "approve", "Approved from email"); err != nil {
		t.Fatal(err)
	}
	claims, err := jwtManager.Parse(authorization)
	if err != nil {
		t.Fatalf("issued bearer token is invalid: %v", err)
	}
	if claims.Subject != userID.String() || claims.OrgID != orgID || claims.Role != RoleLead || claims.Email != target.UserEmail || claims.TokenType != "access" {
		t.Fatalf("unexpected access-token claims: %#v", claims)
	}
	if payload["action"] != "approve" || payload["remarks"] != "Approved from email" || len(payload) != 2 {
		t.Fatalf("unexpected leave decision payload: %#v", payload)
	}
}
