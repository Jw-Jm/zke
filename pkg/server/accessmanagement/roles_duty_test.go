package accessmanagement

import (
	"errors"
	"testing"

	"yce/pkg/server/rbac"
)

func TestAuditorRoleIsReadOnlyAndSeparated(t *testing.T) {
	var auditor *rbac.BuiltinRole
	for _, role := range rbac.BuiltinRoles() {
		if role.Name == rbac.RoleAuditor {
			copied := role
			auditor = &copied
			break
		}
	}
	if auditor == nil {
		t.Fatal("auditor builtin role is missing")
	}
	permissions := make(map[rbac.Permission]struct{}, len(auditor.Permissions))
	for _, permission := range auditor.Permissions {
		permissions[permission] = struct{}{}
	}
	for _, required := range []rbac.Permission{
		rbac.PermissionAuditRead,
		rbac.PermissionUserRead,
		rbac.PermissionRBACRead,
	} {
		if _, held := permissions[required]; !held {
			t.Fatalf("auditor does not hold %s", required)
		}
	}
	for _, forbidden := range []rbac.Permission{
		rbac.PermissionUserManage,
		rbac.PermissionRBACManage,
		rbac.PermissionClusterResourceUpdate,
		rbac.PermissionClusterSecretRead,
	} {
		if _, held := permissions[forbidden]; held {
			t.Fatalf("auditor unexpectedly holds %s", forbidden)
		}
	}
}

func TestEnsureDutiesSeparated(t *testing.T) {
	if err := ensureDutiesSeparated([]string{
		string(rbac.PermissionAuditRead),
		string(rbac.PermissionClusterRead),
	}); err != nil {
		t.Fatalf("read-only audit role refused: %v", err)
	}
	for _, conflicting := range []rbac.Permission{
		rbac.PermissionRBACManage,
		rbac.PermissionUserManage,
	} {
		err := ensureDutiesSeparated([]string{
			string(rbac.PermissionAuditRead),
			string(conflicting),
		})
		if !errors.Is(err, ErrRoleDutyConflict) {
			t.Fatalf("audit.read with %s error = %v", conflicting, err)
		}
	}
}
