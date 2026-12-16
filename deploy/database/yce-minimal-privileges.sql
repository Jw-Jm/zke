-- Least-privilege runtime grants for a YCE Server.
--
-- Run this as the migration owner (for example yce_owner), connected to the
-- dedicated YCE database, after the Server has applied its migrations. Replace
-- yce_app with the runtime login role created for this deployment. That role
-- needs only LOGIN; it must not have SUPERUSER, CREATEDB or CREATEROLE.
--
-- The migration owner keeps DDL. The runtime role verifies the migration ledger
-- at startup but does not run DDL: a complete ledger is read without any CREATE
-- attempt, and pending migrations make the Server fail closed with a message to
-- start once as the owner. Do not give yce_app CREATE to make startup pass.
--
-- Dedicated database premise: this revokes CREATE on the schema from PUBLIC, so
-- every role in this database loses the default ability to create objects. Run
-- it only on a dedicated YCE database, not on a shared database.
--
-- The script is safe to run again after later migrations. Tables and sequences
-- created later are covered by the default privileges below.

GRANT USAGE ON SCHEMA public TO yce_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO yce_app;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO yce_app;

-- The migration ledger is read-only to the runtime role. Startup only reads it
-- to verify applied versions and checksums; a writable ledger would let the
-- runtime account forge history or hide a pending migration.
REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON TABLE yce_schema_migrations FROM yce_app;
GRANT SELECT ON TABLE yce_schema_migrations TO yce_app;

-- Audit evidence is insert-only for the runtime role. Recording a new event is
-- the only write; changing or deleting an event, a delivery row or a segment
-- record is not a product operation. The one deletion path is the SECURITY
-- DEFINER retention function, which the database checks itself.
REVOKE UPDATE, DELETE, TRUNCATE ON TABLE audit_events FROM yce_app;
REVOKE UPDATE, DELETE, TRUNCATE ON TABLE audit_archive_event_deliveries FROM yce_app;
REVOKE UPDATE, DELETE, TRUNCATE ON TABLE audit_archive_segments FROM yce_app;
-- The verifier records one verdict per segment; its identity, digest and event
-- set are not writable even by the runtime role.
GRANT UPDATE (integrity_status, verified_at) ON TABLE audit_archive_segments TO yce_app;

-- Granting EXECUTE is not the same as trusting the caller's arguments: the
-- function clamps the cutoff to six calendar months and requires a delivery row
-- plus a verified segment for every event it removes.
GRANT EXECUTE ON FUNCTION yce_purge_archived_audit_events(timestamptz) TO yce_app;

-- Keep the owner's DDL after PUBLIC loses it, then remove the default PUBLIC
-- CREATE that let any role in the database create objects in the schema.
GRANT USAGE, CREATE ON SCHEMA public TO CURRENT_USER;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;

ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO yce_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO yce_app;

-- Database-level access needs the database name, so it cannot be granted here:
--   GRANT CONNECT ON DATABASE <database> TO yce_app;
--   REVOKE CONNECT ON DATABASE <database> FROM PUBLIC;
-- Revoke PUBLIC only after every other role that must connect has been granted.
