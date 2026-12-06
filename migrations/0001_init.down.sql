-- 0001_init.down.sql
-- Reverses 0001_init.up.sql. DESTRUCTIVE: drops every ContractOps table including
-- the audit log. Dropping a table does not fire its row/TRUNCATE triggers.

DROP TABLE IF EXISTS audit_events;
DROP TABLE IF EXISTS account_leases;
DROP TABLE IF EXISTS idempotency_records;
DROP TABLE IF EXISTS operation_events;
DROP TABLE IF EXISTS operation_attempts;
DROP TABLE IF EXISTS operations;
DROP TABLE IF EXISTS deployments;
DROP TABLE IF EXISTS registry_revisions;

DROP FUNCTION IF EXISTS operations_release_lease();
DROP FUNCTION IF EXISTS operations_insert_guard();
DROP FUNCTION IF EXISTS operations_guard();
DROP FUNCTION IF EXISTS operation_attempts_guard();
DROP FUNCTION IF EXISTS idempotency_records_guard();
DROP FUNCTION IF EXISTS deployments_guard();
DROP FUNCTION IF EXISTS registry_revisions_guard();
DROP FUNCTION IF EXISTS forbid_modification();
DROP FUNCTION IF EXISTS operation_state_is_terminal(text);
DROP FUNCTION IF EXISTS operation_transition_allowed(text, text);
