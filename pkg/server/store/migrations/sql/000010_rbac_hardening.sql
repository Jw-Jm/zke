-- Task 05 hardening: expiring grants, second-person approval for privileged
-- global grants, and an append-only audit trail.
--
-- Nothing here rewrites an existing row. Bindings created before this migration
-- keep expires_at NULL, which means "no expiry", exactly as they behaved before;
-- adding a cutoff in a migration would silently revoke access an operator never
-- agreed to lose.

ALTER TABLE role_bindings ADD COLUMN expires_at timestamptz;
ALTER TABLE role_bindings ADD CONSTRAINT role_bindings_expiry_after_creation
    CHECK (expires_at IS NULL OR expires_at > created_at);

-- The authorization read filters live bindings. The partial index keeps that
-- predicate from turning into a full scan of every expired grant an install has
-- ever issued.
CREATE INDEX role_bindings_expiry_idx
    ON role_bindings (expires_at)
    WHERE expires_at IS NOT NULL;

-- A request to grant a role that needs a second administrator's approval.
--
-- The row holds the whole proposed grant, including its expiry, so the approver
-- approves the thing that will actually be written rather than re-entering it
-- and hoping the two agree. Nothing is granted until a different global
-- administrator approves it; the requester cannot decide their own request.
CREATE TABLE role_binding_approvals (
    id uuid PRIMARY KEY,
    subject_id uuid NOT NULL REFERENCES users (id),
    role text NOT NULL REFERENCES roles (name),
    scope_type text NOT NULL CHECK (scope_type IN ('global', 'tenant', 'project')),
    tenant_id uuid REFERENCES tenants (id),
    project_id uuid,
    -- How long the grant will last once approved. NULL means no expiry.
    grant_expires_at timestamptz,
    -- How long the request itself may sit undecided. Approval after this is
    -- refused, not silently treated as fresh.
    request_expires_at timestamptz NOT NULL,
    status text NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'approved', 'rejected', 'expired')),
    requested_by uuid NOT NULL REFERENCES users (id),
    reason text NOT NULL DEFAULT '' CHECK (octet_length(reason) <= 1024),
    decided_by uuid REFERENCES users (id),
    decided_at timestamptz,
    -- The binding an approval produced. Retained after the binding is revoked so
    -- the decision and the grant can still be read together.
    role_binding_id uuid,
    request_id text NOT NULL CHECK (length(btrim(request_id)) > 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT role_binding_approvals_project_scope_fk
        FOREIGN KEY (tenant_id, project_id) REFERENCES projects (tenant_id, id),
    CONSTRAINT role_binding_approvals_scope_shape CHECK (
        (scope_type = 'global' AND tenant_id IS NULL AND project_id IS NULL)
        OR (scope_type = 'tenant' AND tenant_id IS NOT NULL AND project_id IS NULL)
        OR (scope_type = 'project' AND tenant_id IS NOT NULL AND project_id IS NOT NULL)
    ),
    CONSTRAINT role_binding_approvals_decision_shape CHECK (
        (status = 'pending' AND decided_by IS NULL AND decided_at IS NULL)
        OR (status IN ('approved', 'rejected')
            AND decided_by IS NOT NULL AND decided_at IS NOT NULL)
        OR (status = 'expired')
    ),
    CONSTRAINT role_binding_approvals_grant_expiry_shape CHECK (
        grant_expires_at IS NULL OR grant_expires_at > created_at
    )
);

-- Idempotent retries of the same request return the row they already made.
CREATE UNIQUE INDEX role_binding_approvals_request_id_idx
    ON role_binding_approvals (request_id);
CREATE INDEX role_binding_approvals_status_idx
    ON role_binding_approvals (status, created_at, id);
CREATE INDEX role_binding_approvals_requester_idx
    ON role_binding_approvals (requested_by, created_at DESC);

-- Audit events are evidence. The product has no update or delete route, and
-- this makes the database say the same thing to a caller that reaches it by
-- another path. TRUNCATE is deliberately still allowed: it is the schema-reset
-- and test-fixture operation, not a way to change one record while keeping the
-- rest, and it takes an explicit owner action rather than an UPDATE grant.
CREATE FUNCTION audit_events_reject_mutation() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'audit_events are append-only';
END;
$$;

CREATE TRIGGER audit_events_append_only
BEFORE UPDATE OR DELETE ON audit_events
FOR EACH ROW EXECUTE FUNCTION audit_events_reject_mutation();
