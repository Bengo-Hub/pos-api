package rbac

import (
	"context"
	"fmt"
	"strings"

	"github.com/bengobox/pos-service/internal/ent"
	"github.com/bengobox/pos-service/internal/ent/posrolev2"
	"github.com/bengobox/pos-service/internal/rolesync"
)

// ServiceTag is pos's service name and role scope in auth-api's role registry.
const ServiceTag = "pos"

// platformOwnedRoles are PLATFORM-level cross-service roles owned by auth's own seed (scope
// "platform"). They are never pushed under scope "pos", or the push would reclassify them.
var platformOwnedRoles = map[string]bool{"admin": true, "manager": true}

// SSOCatalogue is the role catalogue pos pushes to auth-api's POST /api/v1/s2s/roles/sync
// (internal/rolesync) as one complete catalogue, so auth-ui can assign the roles and auth knows
// they belong to pos. It is what pos used to push in two parts, read from the database so it can
// never drift from the seed:
//   - every global system role (tenant_id NULL) with its permission codes, as cmd/seed wrote them;
//   - every tenant's custom role, which CreateRole used to push one at a time. Auth role codes are
//     global, so a custom role is listed once, without permissions (they differ per tenant).
//
// admin and manager are left out (platformOwnedRoles). Auth records the permissions only.
func SSOCatalogue(ctx context.Context, client *ent.Client) ([]rolesync.Role, error) {
	system, err := client.POSRoleV2.Query().
		Where(posrolev2.IsSystemRole(true), posrolev2.TenantIDIsNil()).
		WithPermissions().
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("pos role catalogue: system roles: %w", err)
	}
	custom, err := client.POSRoleV2.Query().
		Where(posrolev2.IsSystemRole(false), posrolev2.TenantIDNotNil()).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("pos role catalogue: custom roles: %w", err)
	}
	return ssoCatalogueFrom(system, custom), nil
}

// ssoCatalogueFrom builds the catalogue from loaded rows: system roles first, so a custom role
// can never replace a system role of the same code.
func ssoCatalogueFrom(system, custom []*ent.POSRoleV2) []rolesync.Role {
	out := make([]rolesync.Role, 0, len(system)+len(custom))
	seen := map[string]bool{}
	for _, r := range system {
		code := strings.TrimSpace(r.RoleCode)
		if platformOwnedRoles[code] || seen[code] {
			continue
		}
		seen[code] = true
		perms := make([]string, 0, len(r.Edges.Permissions))
		for _, p := range r.Edges.Permissions {
			perms = append(perms, p.PermissionCode)
		}
		out = append(out, rolesync.Role{Code: code, Name: r.Name, Description: r.Description, Scope: ServiceTag, Permissions: perms})
	}
	for _, r := range custom {
		code := strings.TrimSpace(r.RoleCode)
		if platformOwnedRoles[code] || seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, rolesync.Role{Code: code, Name: r.Name, Description: r.Description, Scope: ServiceTag})
	}
	return out
}
