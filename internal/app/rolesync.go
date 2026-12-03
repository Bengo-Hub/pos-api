package app

import (
	"context"

	"go.uber.org/zap"

	"github.com/bengobox/pos-service/internal/ent"
	rbacmodule "github.com/bengobox/pos-service/internal/modules/rbac"
	"github.com/bengobox/pos-service/internal/rolesync"
)

// newRoleSync builds the syncer that pushes the pos role catalogue to auth-api (internal/rolesync):
// in the background at every start and after a custom role changes, retried with backoff, never
// blocking. It replaces the one-shot push cmd/seed made before the server started. Each push reads
// the catalogue from the database (rbacmodule.SSOCatalogue); a failed read is logged and waits for
// the next start or role change.
func newRoleSync(authURL, apiKey string, client *ent.Client, log *zap.Logger) *rolesync.Syncer {
	return rolesync.New(rolesync.Config{AuthURL: authURL, APIKey: apiKey, Service: rbacmodule.ServiceTag,
		Log: zapRoleSyncLog(log.Named("rolesync"))},
		func(ctx context.Context) ([]rolesync.Role, error) { return rbacmodule.SSOCatalogue(ctx, client) })
}

// zapRoleSyncLog adapts the role sync's log lines to zap.
func zapRoleSyncLog(log *zap.Logger) func(level, msg string, fields map[string]any) {
	return func(level, msg string, fields map[string]any) {
		zf := make([]zap.Field, 0, len(fields))
		for k, v := range fields {
			zf = append(zf, zap.Any(k, v))
		}
		switch level {
		case "error":
			log.Error(msg, zf...)
		case "warn":
			log.Warn(msg, zf...)
		default:
			log.Info(msg, zf...)
		}
	}
}
