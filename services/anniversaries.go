// Package services — anniversaries.go: daily birthday / work-anniversary
// scheduler. Runs on a ticker; during the configured reminder hour it finds
// users whose event falls on today's date, posts one announcements feed entry
// per event (auto_key makes re-runs idempotent per day) and queues an in-app
// notification for every employee in the workspace, which the Dispatcher also
// mails through the configured SendGrid provider.
package services

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// AnniversaryScheduler posts and notifies daily celebration events.
type AnniversaryScheduler struct {
	DB *Pool
}

// Start runs the scheduler on a ticker until the returned stop func is
// called. The first check fires immediately so a freshly started service
// catches today's events without waiting a full interval.
func (s *AnniversaryScheduler) Start(ctx context.Context, interval time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		s.RunOnce(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.RunOnce(ctx)
			}
		}
	}()
	return cancel
}

type anniversaryEvent struct {
	WorkspaceID uuid.UUID
	OrgID       uuid.UUID
	UserID      uuid.UUID
	Name        string
	Type        string // birthday | work_anniversary
	EventDate   time.Time
}

// RunOnce performs one pass. Idempotent per day via the announcements
// (workspace_id, type, auto_key) unique key.
func (s *AnniversaryScheduler) RunOnce(ctx context.Context) {
	events, err := s.todaysEvents(ctx)
	if err != nil {
		slog.Error("anniversary scheduler: query failed", "err", err)
		return
	}
	enabled, err := s.enabledByWorkspace(ctx)
	if err != nil {
		slog.Error("anniversary scheduler: settings query failed", "err", err)
		return
	}
	now := time.Now()
	for _, ev := range events {
		// Fire at the configured reminder hour or later, once per day
		// (the auto_key unique constraint dedupes repeat runs). This also
		// catches events when the service was down at the exact hour.
		// Workspaces without a settings row get the defaults: all types on,
		// reminder at 09:00 local.
		cfg, ok := enabled[ev.WorkspaceID]
		if !ok {
			cfg = annivSettings{birthday: true, workAnniv: true, remindHour: 9}
		}
		if now.Hour() < cfg.remindHour {
			continue
		}
		if !cfg.flag(ev.Type) {
			continue
		}
		if err := s.post(ctx, ev); err != nil {
			slog.Error("anniversary scheduler: post failed", "user", ev.UserID, "type", ev.Type, "err", err)
		}
	}
}

type annivSettings struct {
	birthday, workAnniv bool
	remindHour          int
}

func (c annivSettings) flag(typ string) bool {
	switch typ {
	case "birthday":
		return c.birthday
	case "work_anniversary":
		return c.workAnniv
	}
	return false
}

// enabledByWorkspace loads per-workspace configuration; workspaces without a
// settings row get the defaults (everything on, 09:00).
func (s *AnniversaryScheduler) enabledByWorkspace(ctx context.Context) (map[uuid.UUID]annivSettings, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT workspace_id, birthday_enabled, work_anniversary_enabled, remind_hour
		FROM announcement_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID]annivSettings{}
	for rows.Next() {
		var ws uuid.UUID
		var c annivSettings
		if err := rows.Scan(&ws, &c.birthday, &c.workAnniv, &c.remindHour); err != nil {
			return nil, err
		}
		out[ws] = c
	}
	return out, rows.Err()
}

// todaysEvents finds every active user whose birthday or work anniversary
// falls on today's calendar date (any year).
func (s *AnniversaryScheduler) todaysEvents(ctx context.Context) ([]anniversaryEvent, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT workspace_id, org_id, id, name, 'birthday', date_of_birth
		FROM users
		WHERE is_active AND date_of_birth IS NOT NULL
		  AND to_char(date_of_birth, 'MM-DD') = to_char(current_date, 'MM-DD')
		UNION ALL
		SELECT workspace_id, org_id, id, name, 'work_anniversary', date_of_joining
		FROM users
		WHERE is_active AND date_of_joining IS NOT NULL
		  AND to_char(date_of_joining, 'MM-DD') = to_char(current_date, 'MM-DD')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []anniversaryEvent{}
	for rows.Next() {
		var ev anniversaryEvent
		if err := rows.Scan(&ev.WorkspaceID, &ev.OrgID, &ev.UserID, &ev.Name, &ev.Type, &ev.EventDate); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

var anniversaryEmoji = map[string]string{
	"birthday": "🎂", "work_anniversary": "🎉",
}

// post inserts the feed entry and, when it is new for today, notifies every
// employee in the workspace. The ON CONFLICT clause makes repeat runs cheap.
func (s *AnniversaryScheduler) post(ctx context.Context, ev anniversaryEvent) error {
	today := time.Now().Format("2006-01-02")
	autoKey := fmt.Sprintf("%s:%s:%s", ev.Type, today, ev.UserID)
	years := time.Now().Year() - ev.EventDate.Year()

	var title string
	switch ev.Type {
	case "birthday":
		title = fmt.Sprintf("%s Birthday: %s turns %d", anniversaryEmoji[ev.Type], ev.Name, years)
	case "work_anniversary":
		title = fmt.Sprintf("%s Work anniversary: %s completes %d years with us", anniversaryEmoji[ev.Type], ev.Name, years)
	}

	var id uuid.UUID
	err := s.DB.QueryRow(ctx, `
		INSERT INTO announcements (workspace_id, org_id, type, title, message, subject_user_id, source, auto_key)
		VALUES ($1, $2, $3, $4, $5, $6, 'auto', $7)
		ON CONFLICT (workspace_id, type, auto_key) DO NOTHING
		RETURNING id`,
		ev.WorkspaceID, ev.OrgID, ev.Type, title, "", ev.UserID, autoKey).Scan(&id)
	if err != nil {
		// ErrNoRows means today's entry already exists — nothing to do.
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	}

	// New entry: notify every employee in the workspace.
	_, err = s.DB.Exec(ctx, `
		INSERT INTO notifications (org_id, user_id, kind, title, body, link)
		SELECT $1, id, 'reminder', $2, $3, '/announcements'
		FROM users
		WHERE workspace_id = $4 AND is_active AND email IS NOT NULL`,
		ev.OrgID, title, "See the announcements page to celebrate!", ev.WorkspaceID)
	return err
}
