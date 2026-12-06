// Package handler — actions.go: browser confirmation for signed approval links.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

	"notification/services"
)

type actionPage struct {
	Title      string
	Body       string
	Heading    string
	Message    string
	Token      string
	Channel    string
	ExpiresAt  string
	PortalLink string
	ShowForm   bool
	Comment    string
	Decision   string
	IsSuccess  bool
}

var actionTemplate = template.Must(template.New("notification-action").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Heading}} · SA Portal</title>
<style>
:root{color-scheme:light}*{box-sizing:border-box}body{margin:0;background:#f4f6f8;color:#17212b;font:15px/1.55 Arial,sans-serif}.wrap{max-width:650px;margin:36px auto;padding:0 16px}.brand{display:flex;align-items:center;gap:10px;font-size:20px;font-weight:700;margin-bottom:18px}.mark{display:grid;place-items:center;width:34px;height:34px;border-radius:9px;background:#b5162c;color:#fff}.card{background:#fff;border:1px solid #e1e6ea;border-radius:14px;padding:28px;box-shadow:0 8px 28px #17212b0b}.eyebrow{color:#6b7782;text-transform:uppercase;letter-spacing:.09em;font-size:11px;font-weight:700}h1{font-size:24px;line-height:1.3;margin:8px 0 18px}.request{background:#f8fafb;border:1px solid #e8edf0;border-radius:10px;padding:16px;margin:20px 0}.request strong{display:block;margin-bottom:6px}.request p{white-space:pre-wrap;margin:6px 0 0;color:#4f5d68}.meta{font-size:13px;color:#6b7782}.field{display:block;font-weight:700;margin:22px 0 7px}textarea{width:100%;min-height:104px;resize:vertical;border:1px solid #cbd4da;border-radius:8px;padding:11px;font:inherit}textarea:focus{outline:2px solid #b5162c33;border-color:#b5162c}.actions{display:flex;gap:10px;flex-wrap:wrap;margin-top:20px}button{appearance:none;border:0;border-radius:8px;padding:12px 18px;font-weight:700;font:inherit;cursor:pointer}.approve{background:#147a52;color:#fff}.reject{background:#fff;color:#a31629;border:1px solid #d7a3ab}.link{display:inline-block;margin-top:20px;color:#8f1426;font-weight:700}.notice{padding:14px 16px;border-radius:9px;background:#f0f5f3;color:#245b47}.notice.error{background:#fff4f2;color:#8b2b24}.foot{text-align:center;color:#7a858e;font-size:12px;margin-top:20px}@media(max-width:520px){.wrap{margin-top:18px}.card{padding:20px}.actions button{flex:1}}
</style></head><body><main class="wrap"><div class="brand"><span class="mark">SA</span> SA Portal</div><section class="card">
<div class="eyebrow">Secure approval</div><h1>{{.Heading}}</h1>
{{if .Message}}<div class="notice{{if not .IsSuccess}} error{{end}}">{{.Message}}</div>{{end}}
{{if .Title}}<div class="request"><strong>{{.Title}}</strong>{{if .Body}}<p>{{.Body}}</p>{{end}}</div>{{end}}
{{if .ShowForm}}<p class="meta">Review the request and confirm your decision. Rejection requires a reason.</p>
<form method="post" action="/api/v1/notification-actions/{{.Token}}"><input type="hidden" name="channel" value="{{.Channel}}">
<label class="field" for="comment">Comment <span class="meta">(required when rejecting)</span></label><textarea id="comment" name="comment" maxlength="2000" placeholder="Add context for the requester">{{.Comment}}</textarea>
<div class="actions"><button class="approve" type="submit" name="decision" value="approve">Approve request</button><button class="reject" type="submit" name="decision" value="reject">Reject request</button></div></form>
<p class="meta">This link expires {{.ExpiresAt}} and becomes invalid after a completed decision.</p>{{end}}
{{if .Decision}}<p class="notice">Recorded decision: <strong>{{.Decision}}</strong></p>{{end}}
{{if .PortalLink}}<a class="link" href="{{.PortalLink}}">Open the request in SA Portal →</a>{{end}}
</section><p class="foot">Automated business workflow · Decisions are recorded in the audit trail.</p></main></body></html>`))

func writeActionPage(w http.ResponseWriter, status int, page actionPage) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_ = actionTemplate.Execute(w, page)
}

func actionChannel(r *http.Request) string {
	channel := strings.ToLower(strings.TrimSpace(r.FormValue("channel")))
	if channel == "" {
		channel = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("channel")))
	}
	return channel
}

func unavailableAction(w http.ResponseWriter, status int, heading, message string) {
	writeActionPage(w, status, actionPage{Heading: heading, Message: message})
}

// ShowAction deliberately performs no mutation. Mail and chat security scanners
// can follow this URL without changing the underlying business record.
func (h *Handler) ShowAction(w http.ResponseWriter, r *http.Request) {
	target, err := h.Actions.LoadToken(r.Context(), r.PathValue("token"))
	if err != nil {
		unavailableAction(w, http.StatusGone, "Approval link unavailable", "This secure link is invalid or no longer available. Open SA Portal to review your current approvals.")
		return
	}
	page := actionPage{Title: target.Title, Body: target.Body, Token: r.PathValue("token"), Channel: actionChannel(r), PortalLink: target.PortalLink}
	page.ExpiresAt = target.ExpiresAt.Local().Format("2 Jan 2006, 3:04 PM MST")
	if target.UsedAt != nil {
		page.Heading = "Decision already recorded"
		page.IsSuccess = true
		if target.Decision != nil {
			page.Decision = *target.Decision
		}
		writeActionPage(w, http.StatusOK, page)
		return
	}
	if time.Now().After(target.ExpiresAt) {
		page.Heading = "Approval link expired"
		page.Message = "Open SA Portal to review and decide this request."
		writeActionPage(w, http.StatusGone, page)
		return
	}
	page.Heading = "Review approval request"
	page.ShowForm = true
	writeActionPage(w, http.StatusOK, page)
}

// DecideAction requires an explicit form POST and atomically claims the token
// before invoking the original business-service approval endpoint.
func (h *Handler) DecideAction(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil {
		unavailableAction(w, http.StatusBadRequest, "Invalid request", "The approval form could not be read. Please reopen the secure link and try again.")
		return
	}
	target, err := h.Actions.LoadToken(r.Context(), r.PathValue("token"))
	if err != nil {
		unavailableAction(w, http.StatusGone, "Approval link unavailable", "This secure link is invalid or no longer available.")
		return
	}
	decision := strings.ToLower(strings.TrimSpace(r.FormValue("decision")))
	channel := actionChannel(r)
	comment := strings.TrimSpace(r.FormValue("comment"))
	page := actionPage{Title: target.Title, Body: target.Body, Token: r.PathValue("token"), Channel: channel, PortalLink: target.PortalLink, Comment: comment, Heading: "Review approval request", ShowForm: true}
	page.ExpiresAt = target.ExpiresAt.Local().Format("2 Jan 2006, 3:04 PM MST")
	validationMessage := ""
	switch {
	case target.UsedAt != nil:
		page.Heading, page.ShowForm, page.IsSuccess = "Decision already recorded", false, true
		if target.Decision != nil {
			page.Decision = *target.Decision
		}
		writeActionPage(w, http.StatusOK, page)
		return
	case time.Now().After(target.ExpiresAt):
		page.Heading, page.ShowForm = "Approval link expired", false
		page.Message = "Open SA Portal to review and decide this request."
		writeActionPage(w, http.StatusGone, page)
		return
	case decision != "approve" && decision != "reject":
		validationMessage = "Choose Approve or Reject."
	case channel != services.ChannelEmail && channel != services.ChannelWhatsApp:
		validationMessage = "The notification channel is invalid. Reopen the original email or WhatsApp link."
	case len([]rune(comment)) > 2000:
		validationMessage = "The comment must not exceed 2,000 characters."
	case decision == "reject" && comment == "":
		validationMessage = "A reason is required when rejecting a request."
	}
	if validationMessage != "" {
		page.Message = validationMessage
		writeActionPage(w, http.StatusBadRequest, page)
		return
	}
	claimed, err := h.Actions.Claim(r.Context(), target.ID)
	if err != nil || !claimed {
		page.Heading, page.ShowForm = "Decision is being processed", false
		page.Message = "Another session is already processing this link. Refresh after a moment or open SA Portal to check the current status."
		writeActionPage(w, http.StatusConflict, page)
		return
	}
	if err := h.Actions.Execute(r.Context(), target, decision, comment); err != nil {
		h.Actions.Release(contextWithoutCancellation(r), target.ID)
		page.Message = "The decision could not be completed. No change was recorded by this link; please try again or use SA Portal."
		var apiErr *services.APIError
		if errors.As(err, &apiErr) && apiErr.Message != "" {
			page.Message = apiErr.Message
		}
		writeActionPage(w, http.StatusBadGateway, page)
		return
	}
	if err := h.Actions.Complete(r.Context(), target.ID, decision, channel); err != nil {
		page.Heading, page.ShowForm = "Decision submitted", false
		page.Message = "The business service accepted your decision. Open SA Portal to verify the current status."
		writeActionPage(w, http.StatusOK, page)
		return
	}
	details, _ := json.Marshal(map[string]string{"decision": decision, "channel": channel})
	h.DB.Audit(r.Context(), target.OrgID, target.UserID, "notification_action", target.ID, decision, string(details))
	page.Heading, page.ShowForm, page.IsSuccess = "Decision completed", false, true
	page.Message = "Your decision has been recorded successfully. You can close this page."
	page.Decision = decision
	page.Comment = ""
	writeActionPage(w, http.StatusOK, page)
}

// contextWithoutCancellation permits the short lock release to finish even if
// the browser disconnects after submitting its request.
func contextWithoutCancellation(r *http.Request) context.Context {
	return context.WithoutCancel(r.Context())
}
