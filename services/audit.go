package services

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
)

func (p *Pool) Audit(ctx context.Context, orgID, actorID uuid.UUID, entity string, entityID uuid.UUID, action, newJSON string) {
	_, err := p.Exec(ctx, `INSERT INTO audit_logs(org_id,entity,entity_id,action,actor_id,new_val) VALUES($1,$2,$3,$4,$5,NULLIF($6,'')::jsonb)`,
		orgID, entity, entityID, action, actorID, newJSON)
	if err != nil {
		slog.Warn("audit write failed", "entity", entity, "id", entityID, "err", err)
	}
}
