-- Task 05 follow-up: make an approval request self-describing and stop its
-- history from pinning objects that are deleted later.
--
-- An approver must decide the permission set that was proposed, not whatever
-- the role happens to carry when the approval is opened. The snapshot is
-- compared inside the approval transaction and a mismatch is refused, so an
-- edit to a custom role cannot silently widen (or narrow) a pending grant.
ALTER TABLE role_binding_approvals
    ADD COLUMN role_permissions text[];

UPDATE role_binding_approvals AS approval
SET role_permissions = COALESCE(roles.permissions, ARRAY[]::text[])
FROM roles
WHERE roles.name = approval.role;

-- COALESCE keeps this migration applicable to a database where a referenced
-- role was removed outside the product. Such a request can never be approved,
-- and an empty snapshot makes that explicit instead of failing the migration.
ALTER TABLE role_binding_approvals
    ALTER COLUMN role_permissions SET NOT NULL;

-- Approval rows are history. A foreign key from history to a role, project or
-- user makes that history permanently embargo the object: a pending or decided
-- request would refuse a later legitimate deletion of the role or project it
-- names. The request path validates the subject, requester, role and scope in
-- the same transaction that inserts the row, and every decision re-validates
-- them again before granting anything, so the constraints are not the thing
-- enforcing correctness here.
ALTER TABLE role_binding_approvals
    DROP CONSTRAINT role_binding_approvals_subject_id_fkey,
    DROP CONSTRAINT role_binding_approvals_role_fkey,
    DROP CONSTRAINT role_binding_approvals_tenant_id_fkey,
    DROP CONSTRAINT role_binding_approvals_project_scope_fk,
    DROP CONSTRAINT role_binding_approvals_requested_by_fkey,
    DROP CONSTRAINT role_binding_approvals_decided_by_fkey;

-- Pending requests are filtered by the clock, not only by the stored status:
-- a row stays `pending` until something decides it, while reads report it as
-- expired once its deadline passes. The index serves that predicate.
CREATE INDEX role_binding_approvals_pending_expiry_idx
    ON role_binding_approvals (request_expires_at, id)
    WHERE status = 'pending';
