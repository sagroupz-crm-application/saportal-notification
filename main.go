// Notification service: in-app, SendGrid email and Karix WhatsApp delivery.
// Standalone microservice — build and host independently.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"notification/config"
	"notification/handler"
	"notification/routes"
	"notification/services"
)

func main() {
	cfg := config.Load("notification")
	if cfg.Env == "prod" && strings.TrimSpace(cfg.NotificationEncryptionKey) == "" {
		slog.Error("NOTIFICATION_ENCRYPTION_KEY is required in production")
		os.Exit(1)
	}
	ctx := context.Background()
	pool, err := services.Connect(ctx, cfg.DataServiceURL, cfg.InternalToken)
	if err != nil {
		slog.Error("dataservice connect failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	jwtm := services.NewManager(cfg.JWTSecret, cfg.JWTAccessTTL, cfg.JWTRefreshTTL)
	configs := services.NewProviderStore(pool, cfg.NotificationEncryptionKey, cfg.JWTSecret)
	actions := services.NewActionService(pool, jwtm, cfg.JWTSecret)
	actions.IdentityURL = cfg.IdentityURL
	actions.ProjectURL = cfg.ProjectURL
	actions.TrackingURL = cfg.TrackingURL
	actions.ExpenseURL = cfg.ExpenseURL
	actions.LeavesURL = cfg.LeavesURL
	actions.PublicGatewayURL = cfg.NotificationPublicAPIURL
	actions.ApprovalTTL = cfg.NotificationApprovalTTL
	providers := services.NewHTTPProviders(strings.Split(cfg.KarixAllowedHosts, ","))
	dispatcher := &services.Dispatcher{
		DB: pool, Providers: providers, Configs: configs, Actions: actions,
		PublicAppURL: cfg.NotificationPublicAppURL,
		BatchSize:    cfg.NotificationBatchSize, MaxAttempts: cfg.NotificationMaxAttempts,
	}
	h := &handler.Handler{DB: pool, Dispatcher: dispatcher, Configs: configs, Actions: actions}
	if cfg.BlobBucket != "" {
		b, err := services.NewBlob(ctx, services.BlobConfig{
			Endpoint: cfg.BlobEndpoint, Bucket: cfg.BlobBucket, Region: cfg.BlobRegion,
			AccessKey: cfg.BlobAccessKey, SecretKey: cfg.BlobSecretKey,
		})
		if err != nil {
			slog.Error("blob client failed", "err", err)
			os.Exit(1)
		}
		h.Blob = b
	}
	stop := dispatcher.Start(ctx, 15*time.Second)
	defer stop()
	scheduler := &services.AnniversaryScheduler{DB: pool}
	stopAnniv := scheduler.Start(ctx, 5*time.Minute)
	defer stopAnniv()

	srv := &http.Server{
		Addr: cfg.Addr(), Handler: routes.New(h, jwtm), ReadHeaderTimeout: 5 * time.Second,
	}
	slog.Info("notification listening", "addr", cfg.Addr())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("serve failed", "err", err)
		os.Exit(1)
	}
}
