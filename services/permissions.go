package services

import (
	"context"
	"strings"
)

func legacyPermission(role Role, key string) bool {
	if role == RoleSuperAdmin {
		return true
	}
	parts := strings.SplitN(key, ".", 2)
	if len(parts) != 2 {
		return false
	}
	module, action := parts[0], parts[1]
	if action == "view" {
		return true
	}
	if role == RoleMD {
		return module == "settings" && action == "edit"
	}
	return role == RoleHRAdmin && (module == "settings" || module == "workspace" || module == "labels") && action == "edit"
}

// HasPermission resolves the current workspace role rather than trusting stale
// role claims in a long-lived access token.
func (p *Pool) HasPermission(ctx context.Context, principal Principal, key string) (bool, error) {
	var currentRole Role
	var granted, configured bool
	err := p.QueryRow(ctx, `SELECT u.role,
		EXISTS(SELECT 1 FROM role_permissions rp WHERE rp.role_id=u.role_id AND rp.workspace_id=u.workspace_id AND rp.permission_key=$2),
		EXISTS(SELECT 1 FROM role_permissions rp WHERE rp.role_id=u.role_id AND rp.workspace_id=u.workspace_id)
		FROM users u WHERE u.id=$1 AND u.workspace_id=client_workspace_id($3) AND u.is_active`, principal.UserID, key, principal.OrgID).
		Scan(&currentRole, &granted, &configured)
	if err != nil {
		return false, err
	}
	if currentRole == RoleSuperAdmin {
		return true, nil
	}
	if configured {
		return granted, nil
	}
	return legacyPermission(currentRole, key), nil
}
