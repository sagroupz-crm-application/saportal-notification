// Package routes — routes.go: notification service endpoint registrations.
package routes

import (
	"net/http"

	"notification/handler"
	"notification/services"
)

// New builds the HTTP mux with all notification routes wired.
func New(h *handler.Handler, jwtm *services.Manager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", Health("notification"))
	mux.HandleFunc("GET /openapi.yaml", OpenAPI)

	authed := func(next http.Handler) http.Handler {
		return Authn(jwtm)(RequireFeature(h.DB, "notifications")(next))
	}
	admin := func(next http.Handler) http.Handler {
		return authed(RequirePermission(h.DB, "settings.edit")(next))
	}
	mux.Handle("GET /api/v1/notifications", authed(http.HandlerFunc(h.List)))
	mux.Handle("POST /api/v1/notifications/read", authed(http.HandlerFunc(h.MarkRead)))
	mux.Handle("GET /api/v1/announcements", authed(http.HandlerFunc(h.ListAnnouncements)))
	mux.Handle("POST /api/v1/announcements", authed(http.HandlerFunc(h.CreateAnnouncement)))
	mux.Handle("POST /api/v1/announcements/image-sign", authed(http.HandlerFunc(h.SignAnnouncementImage)))
	mux.Handle("GET /api/v1/announcement-settings", authed(http.HandlerFunc(h.GetAnnouncementSettings)))
	mux.Handle("PUT /api/v1/announcement-settings", admin(http.HandlerFunc(h.UpdateAnnouncementSettings)))
	mux.Handle("GET /api/v1/notification-providers", admin(http.HandlerFunc(h.ListProviders)))
	mux.Handle("PUT /api/v1/notification-providers/{channel}", admin(http.HandlerFunc(h.PutProvider)))
	mux.Handle("POST /api/v1/notification-providers/test", admin(http.HandlerFunc(h.TestProvider)))
	mux.Handle("GET /api/v1/notification-templates", admin(http.HandlerFunc(h.ListNotificationTemplates)))
	mux.Handle("POST /api/v1/notification-templates", admin(http.HandlerFunc(h.CreateNotificationTemplate)))
	mux.Handle("GET /api/v1/notification-templates/{id}", admin(http.HandlerFunc(h.GetNotificationTemplate)))
	mux.Handle("PATCH /api/v1/notification-templates/{id}", admin(http.HandlerFunc(h.UpdateNotificationTemplate)))
	mux.Handle("DELETE /api/v1/notification-templates/{id}", admin(http.HandlerFunc(h.DeleteNotificationTemplate)))
	mux.Handle("POST /api/v1/notification-templates/{id}/preview", admin(http.HandlerFunc(h.PreviewNotificationTemplate)))
	mux.Handle("POST /api/v1/notification-templates/{id}/status", admin(http.HandlerFunc(h.UpdateNotificationTemplateStatus)))
	mux.Handle("POST /api/v1/notification-templates/{id}/default", admin(http.HandlerFunc(h.SetDefaultNotificationTemplate)))
	mux.Handle("POST /api/v1/notification-templates/{id}/restore", admin(http.HandlerFunc(h.RestoreNotificationTemplate)))
	mux.Handle("GET /api/v1/notification-templates/{id}/versions", admin(http.HandlerFunc(h.ListNotificationTemplateVersions)))
	mux.Handle("GET /api/v1/notification-deliveries", admin(http.HandlerFunc(h.ListDeliveries)))
	mux.Handle("POST /api/v1/notification-deliveries/{id}/retry", admin(http.HandlerFunc(h.RetryDelivery)))

	publicAction := RateLimit(2, 10)
	mux.Handle("GET /api/v1/notification-actions/{token}", publicAction(http.HandlerFunc(h.ShowAction)))
	mux.Handle("POST /api/v1/notification-actions/{token}", publicAction(http.HandlerFunc(h.DecideAction)))
	return Chain(mux, Logger, CORS)
}
