-- 0001_init.up.sql
-- ContractOps initial schema (PostgreSQL 14+; validated on 18).
--
-- Aligned with docs/interfaces.md section 7 (storage) and section 9 (state machine).
-- Plain SQL, no extensions (gen_random_uuid() is built in since PostgreSQL 13).
-- Do not wrap in BEGIN/COMMIT: migration runners run each file in a transaction;
-- with psql use --single-transaction -v ON_ERROR_STOP=1.
--
-- Custom SQLSTATE values raised by the guard triggers (so Go can map them):
--   CO001  illegal operation state transition (not in the section 9.1 table)
--   CO002  write-once column changed after it was set
--   CO003  immutable row / immutable column modified
--   CO004  append-only table: UPDATE / DELETE / TRUNCATE refused
--
-- Notes on what the database can and cannot guarantee:
--   * Triggers stop the application role. A superuser or the table owner can still
--     disable them or drop the tables. Run the services with a role that owns nothing
--     and has only INSERT/SELECT/UPDATE (no DELETE/TRUNCATE/TRIGGER) where applicable.
--   * No secret ever belongs in any column here. key_ref is a LOGICAL key name.

-- ---------------------------------------------------------------------------
-- Shared helpers
-- ---------------------------------------------------------------------------

-- Single source of truth (SQL side) for the table in interfaces.md section 9.1.
-- internal/execution/operation.CanTransition must agree; a Go test should compare
-- the two over the full state x state matrix.
CREATE FUNCTION operation_transition_allowed(from_state text, to_state text)
RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$
    SELECT COALESCE((from_state, to_state) IN (
        ('RECEIVED',               'VALIDATING'),
        ('RECEIVED',               'FAILED'),
        ('VALIDATING',             'SIMULATING'),
        ('VALIDATING',             'FAILED'),
        ('SIMULATING',             'SIGNING'),
        ('SIMULATING',             'FAILED'),
        ('SIGNING',                'SUBMITTED'),
        ('SIGNING',                'FAILED'),
        ('SUBMITTED',              'CONFIRMED'),
        ('SUBMITTED',              'FAILED'),
        ('SUBMITTED',              'PENDING_RECONCILIATION'),
        ('SUBMITTED',              'EXPIRED'),
        ('SUBMITTED',              'SIMULATING'),   -- only after a definitive tx_bad_seq, attempt + 1
        ('PENDING_RECONCILIATION', 'CONFIRMED'),
        ('PENDING_RECONCILIATION', 'FAILED'),
        ('PENDING_RECONCILIATION', 'EXPIRED')
    ), false)
$$;

CREATE FUNCTION operation_state_is_terminal(s text)
RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$ SELECT s IN ('CONFIRMED', 'FAILED', 'EXPIRED') $$;

CREATE FUNCTION forbid_modification()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION '% is append-only: % is not allowed', TG_TABLE_NAME, TG_OP
        USING ERRCODE = 'CO004';
END
$$;

-- ---------------------------------------------------------------------------
-- registry_revisions: one row, one monotonic counter (architecture.md section 4)
-- ---------------------------------------------------------------------------

CREATE TABLE registry_revisions (
    id         smallint    PRIMARY KEY DEFAULT 1,
    revision   bigint      NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT registry_revisions_single_row CHECK (id = 1),
    CONSTRAINT registry_revisions_nonneg     CHECK (revision >= 0)
);
INSERT INTO registry_revisions (id, revision) VALUES (1, 0);

CREATE FUNCTION registry_revisions_guard()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'registry_revisions: DELETE is not allowed' USING ERRCODE = 'CO003';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.revision <> OLD.revision + 1 THEN
        RAISE EXCEPTION 'registry_revisions: revision may only advance by exactly 1'
            USING ERRCODE = 'CO003';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END
$$;
CREATE TRIGGER registry_revisions_guard
    BEFORE UPDATE OR DELETE ON registry_revisions
    FOR EACH ROW EXECUTE FUNCTION registry_revisions_guard();
CREATE TRIGGER registry_revisions_no_truncate
    BEFORE TRUNCATE ON registry_revisions
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- ---------------------------------------------------------------------------
-- deployments: immutable facts; at most one ACTIVE per (network, name)
-- ---------------------------------------------------------------------------
-- A row is never overwritten. The only allowed UPDATE is ACTIVE -> SUPERSEDED
-- (setting superseded_at). To activate a new generation the repository must first
-- supersede the old ACTIVE row and then insert the new one, in one transaction
-- (the partial unique index below is not deferrable).

CREATE TABLE deployments (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    network          text        NOT NULL,
    name             text        NOT NULL,   -- logical contract name, e.g. payment_vault
    contract_id      text        NOT NULL,
    wasm_hash        text        NOT NULL,
    generation       bigint      NOT NULL,
    change_kind      text        NOT NULL,
    state_continuity boolean     NOT NULL,
    status           text        NOT NULL DEFAULT 'ACTIVE',
    artifact_hash    text        NOT NULL,   -- artifacts.Snapshot.ContentHash that produced it
    verified_ledger  bigint      NOT NULL,   -- ledger at which the on-chain wasm hash was checked
    activated_at     timestamptz NOT NULL DEFAULT now(),
    superseded_at    timestamptz,
    CONSTRAINT deployments_network_shape  CHECK (network ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    CONSTRAINT deployments_name_shape     CHECK (name ~ '^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$'),
    CONSTRAINT deployments_contract_id    CHECK (contract_id ~ '^C[A-Z2-7]{55}$'),
    CONSTRAINT deployments_wasm_hash      CHECK (wasm_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT deployments_artifact_hash  CHECK (artifact_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT deployments_generation     CHECK (generation >= 1),
    CONSTRAINT deployments_change_kind    CHECK (change_kind IN ('INITIAL', 'IN_PLACE', 'NEW_INSTANCE')),
    CONSTRAINT deployments_initial_gen1   CHECK ((change_kind = 'INITIAL') = (generation = 1)),
    -- state carries over only for an in-place upgrade (same instance, new code)
    CONSTRAINT deployments_continuity     CHECK (state_continuity = (change_kind = 'IN_PLACE')),
    CONSTRAINT deployments_status         CHECK (status IN ('ACTIVE', 'SUPERSEDED')),
    CONSTRAINT deployments_ledger_range   CHECK (verified_ledger BETWEEN 0 AND 4294967295),
    CONSTRAINT deployments_superseded     CHECK ((status = 'SUPERSEDED') = (superseded_at IS NOT NULL)),
    CONSTRAINT deployments_time_order     CHECK (superseded_at IS NULL OR superseded_at >= activated_at),
    CONSTRAINT deployments_generation_uq  UNIQUE (network, name, generation)
);

-- THE rule: a single ACTIVE deployment per logical contract on a network.
CREATE UNIQUE INDEX deployments_one_active_per_name
    ON deployments (network, name) WHERE status = 'ACTIVE';
-- And one logical name per live instance.
CREATE UNIQUE INDEX deployments_one_active_per_instance
    ON deployments (network, contract_id) WHERE status = 'ACTIVE';
CREATE INDEX deployments_history_idx  ON deployments (network, name, generation DESC);
CREATE INDEX deployments_instance_idx ON deployments (network, contract_id);

CREATE FUNCTION deployments_guard()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    prev_max bigint;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'deployments: history is never deleted' USING ERRCODE = 'CO003';
    ELSIF TG_OP = 'INSERT' THEN
        SELECT COALESCE(max(generation), 0) INTO prev_max
          FROM deployments WHERE network = NEW.network AND name = NEW.name;
        IF NEW.generation <> prev_max + 1 THEN
            RAISE EXCEPTION 'deployments: generation must be previous generation + 1'
                USING ERRCODE = 'CO003';
        END IF;
        IF NEW.status <> 'ACTIVE' THEN
            RAISE EXCEPTION 'deployments: a new row must be ACTIVE' USING ERRCODE = 'CO003';
        END IF;
        RETURN NEW;
    END IF;

    -- UPDATE: only ACTIVE -> SUPERSEDED, only superseded_at/status change.
    IF OLD.status <> 'ACTIVE' OR NEW.status <> 'SUPERSEDED'
       OR (NEW.id, NEW.network, NEW.name, NEW.contract_id, NEW.wasm_hash, NEW.generation,
           NEW.change_kind, NEW.state_continuity, NEW.artifact_hash, NEW.verified_ledger,
           NEW.activated_at)
          IS DISTINCT FROM
          (OLD.id, OLD.network, OLD.name, OLD.contract_id, OLD.wasm_hash, OLD.generation,
           OLD.change_kind, OLD.state_continuity, OLD.artifact_hash, OLD.verified_ledger,
           OLD.activated_at)
    THEN
        RAISE EXCEPTION 'deployments: rows are immutable; the only change allowed is ACTIVE -> SUPERSEDED'
            USING ERRCODE = 'CO003';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER deployments_guard
    BEFORE INSERT OR UPDATE OR DELETE ON deployments
    FOR EACH ROW EXECUTE FUNCTION deployments_guard();
CREATE TRIGGER deployments_no_truncate
    BEFORE TRUNCATE ON deployments
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- ---------------------------------------------------------------------------
-- operations: the work queue and the state machine row
-- ---------------------------------------------------------------------------
-- `state` is plain text with a CHECK so transitions are ordinary compare-and-swap
-- UPDATEs:  UPDATE operations SET state = $to ... WHERE id = $1 AND state = $from
-- (0 rows affected => ErrStateConflict). A BEFORE UPDATE trigger rejects any
-- transition outside section 9.1 and enforces the write-once rules of section 7.

CREATE TABLE operations (
    id                    uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    principal             text        NOT NULL,   -- authenticated caller identity
    idempotency_key       text        NOT NULL,
    state                 text        NOT NULL DEFAULT 'RECEIVED',
    network               text        NOT NULL,
    contract_name         text        NOT NULL,   -- logical name requested
    method                text        NOT NULL,
    args_json             jsonb       NOT NULL DEFAULT '[]'::jsonb,
    key_ref               text        NOT NULL,   -- LOGICAL signing key name, never key material
    attempt               integer     NOT NULL DEFAULT 1,

    -- pinned at VALIDATING (write-once)
    deployment_id         uuid REFERENCES deployments (id) ON DELETE RESTRICT,
    contract_id           text,
    wasm_hash             text,

    -- source account: known before the lease is taken (VALIDATING -> SIMULATING), write-once
    source_account        text,

    -- written exactly once, in the SIGNING -> SUBMITTED commit (cleared only by the
    -- bad-sequence retry SUBMITTED -> SIMULATING, which also bumps attempt)
    tx_hash               text,
    signed_envelope_xdr   text,
    sequence              bigint,
    max_time              bigint,
    max_ledger            bigint,
    -- latest ledger known when the tx was sent; used by the reconciler retention check
    submitted_after_ledger bigint,

    result_xdr            text,
    error_code            text,
    error_detail          text,

    -- worker lease for ClaimNext (FOR UPDATE SKIP LOCKED)
    leased_by             text,
    lease_until           timestamptz,

    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    state_entered_at      timestamptz NOT NULL DEFAULT now(),
    completed_at          timestamptz,

    CONSTRAINT operations_principal_len  CHECK (length(principal) BETWEEN 1 AND 255),
    CONSTRAINT operations_idem_len       CHECK (length(idempotency_key) BETWEEN 1 AND 255),
    CONSTRAINT operations_state          CHECK (state IN (
        'RECEIVED', 'VALIDATING', 'SIMULATING', 'SIGNING', 'SUBMITTED',
        'PENDING_RECONCILIATION', 'CONFIRMED', 'FAILED', 'EXPIRED')),
    CONSTRAINT operations_network_shape  CHECK (network ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    CONSTRAINT operations_name_shape     CHECK (contract_name ~ '^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$'),
    CONSTRAINT operations_method_shape   CHECK (method ~ '^[A-Za-z_][A-Za-z0-9_]{0,31}$'),  -- Soroban symbol, <= 32 chars
    CONSTRAINT operations_args_type      CHECK (jsonb_typeof(args_json) IN ('array', 'object')),
    CONSTRAINT operations_key_ref_len    CHECK (length(key_ref) BETWEEN 1 AND 128),
    CONSTRAINT operations_attempt        CHECK (attempt >= 1),
    CONSTRAINT operations_contract_id    CHECK (contract_id IS NULL OR contract_id ~ '^C[A-Z2-7]{55}$'),
    CONSTRAINT operations_wasm_hash      CHECK (wasm_hash IS NULL OR wasm_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT operations_tx_hash        CHECK (tx_hash IS NULL OR tx_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT operations_source_account CHECK (source_account IS NULL OR source_account ~ '^G[A-Z2-7]{55}$'),
    CONSTRAINT operations_sequence       CHECK (sequence IS NULL OR sequence > 0),
    CONSTRAINT operations_max_time       CHECK (max_time IS NULL OR max_time > 0),
    CONSTRAINT operations_max_ledger     CHECK (max_ledger IS NULL OR max_ledger BETWEEN 0 AND 4294967295),
    CONSTRAINT operations_sub_ledger     CHECK (submitted_after_ledger IS NULL OR submitted_after_ledger BETWEEN 0 AND 4294967295),
    CONSTRAINT operations_lease_pair     CHECK ((leased_by IS NULL) = (lease_until IS NULL)),
    -- the four mandatory tx columns travel together
    CONSTRAINT operations_tx_together    CHECK (
        (tx_hash IS NULL) = (signed_envelope_xdr IS NULL)
        AND (tx_hash IS NULL) = (sequence IS NULL)
        AND (tx_hash IS NULL) = (max_time IS NULL)),
    -- hash before send: nothing is signed/persisted before SUBMITTED, and from SUBMITTED on
    -- (except a terminal FAILED/EXPIRED that never got that far) the tx is fully recorded.
    CONSTRAINT operations_tx_by_state    CHECK (
        CASE
            WHEN state IN ('RECEIVED', 'VALIDATING', 'SIMULATING', 'SIGNING')
                THEN tx_hash IS NULL AND submitted_after_ledger IS NULL
            WHEN state IN ('SUBMITTED', 'PENDING_RECONCILIATION', 'CONFIRMED')
                THEN tx_hash IS NOT NULL AND source_account IS NOT NULL
            ELSE true
        END),
    -- the deployment is pinned from SIMULATING on
    CONSTRAINT operations_pinned_by_state CHECK (
        CASE
            WHEN state IN ('SIMULATING', 'SIGNING', 'SUBMITTED', 'PENDING_RECONCILIATION', 'CONFIRMED')
                THEN deployment_id IS NOT NULL AND contract_id IS NOT NULL AND wasm_hash IS NOT NULL
            ELSE true
        END),
    CONSTRAINT operations_pinned_together CHECK (
        (deployment_id IS NULL) = (contract_id IS NULL) AND (deployment_id IS NULL) = (wasm_hash IS NULL)),
    CONSTRAINT operations_completed      CHECK (operation_state_is_terminal(state) = (completed_at IS NOT NULL))
);

-- tx_hash: nullable, unique when set (task requirement; also R-07 guard)
CREATE UNIQUE INDEX operations_tx_hash_uq ON operations (tx_hash) WHERE tx_hash IS NOT NULL;
-- ClaimNext: runnable, non-terminal work whose lease is free or expired
CREATE INDEX operations_claim_idx
    ON operations (state, lease_until NULLS FIRST, created_at)
    WHERE state NOT IN ('CONFIRMED', 'FAILED', 'EXPIRED');
-- ListStale(state, olderThan)
CREATE INDEX operations_stale_idx ON operations (state, state_entered_at);
CREATE INDEX operations_principal_idx  ON operations (principal, created_at DESC);
CREATE INDEX operations_deployment_idx ON operations (deployment_id) WHERE deployment_id IS NOT NULL;
CREATE INDEX operations_contract_idx   ON operations (network, contract_name, created_at DESC);
CREATE INDEX operations_idem_idx       ON operations (principal, idempotency_key);

-- ---------------------------------------------------------------------------
-- operation_attempts: one row per transmitted transaction (hash) of an operation
-- ---------------------------------------------------------------------------
-- Rows for the attempt being submitted are inserted by the operations guard trigger
-- in the SIGNING -> SUBMITTED commit, so the hash can never be lost. The repository
-- only UPDATEs the outcome columns afterwards.

CREATE TABLE operation_attempts (
    id                    bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    operation_id          uuid        NOT NULL REFERENCES operations (id) ON DELETE RESTRICT,
    attempt_no            integer     NOT NULL,
    source_account        text        NOT NULL,
    tx_hash               text        NOT NULL,
    signed_envelope_xdr   text        NOT NULL,
    sequence              bigint      NOT NULL,
    max_time              bigint      NOT NULL,
    max_ledger            bigint,
    -- submitter.Outcome of the last sendTransaction for this tx; NULL = not sent yet / unknown
    send_outcome          text,
    send_error_xdr        text,
    send_count            integer     NOT NULL DEFAULT 0,
    created_at            timestamptz NOT NULL DEFAULT now(),
    last_sent_at          timestamptz,
    CONSTRAINT operation_attempts_no       CHECK (attempt_no >= 1),
    CONSTRAINT operation_attempts_hash     CHECK (tx_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT operation_attempts_account  CHECK (source_account ~ '^G[A-Z2-7]{55}$'),
    CONSTRAINT operation_attempts_seq      CHECK (sequence > 0),
    CONSTRAINT operation_attempts_ledger   CHECK (max_ledger IS NULL OR max_ledger BETWEEN 0 AND 4294967295),
    CONSTRAINT operation_attempts_outcome  CHECK (send_outcome IS NULL OR send_outcome IN
        ('ACCEPTED', 'DUPLICATE', 'TRY_AGAIN_LATER', 'REJECTED', 'AMBIGUOUS')),
    CONSTRAINT operation_attempts_sendcnt  CHECK (send_count >= 0),
    CONSTRAINT operation_attempts_op_no_uq UNIQUE (operation_id, attempt_no)
);
CREATE UNIQUE INDEX operation_attempts_tx_hash_uq ON operation_attempts (tx_hash);

CREATE FUNCTION operation_attempts_guard()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'operation_attempts: rows are never deleted' USING ERRCODE = 'CO003';
    END IF;
    IF (NEW.id, NEW.operation_id, NEW.attempt_no, NEW.source_account, NEW.tx_hash,
        NEW.signed_envelope_xdr, NEW.sequence, NEW.max_time, NEW.max_ledger, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.operation_id, OLD.attempt_no, OLD.source_account, OLD.tx_hash,
        OLD.signed_envelope_xdr, OLD.sequence, OLD.max_time, OLD.max_ledger, OLD.created_at)
    THEN
        RAISE EXCEPTION 'operation_attempts: transaction columns are write-once' USING ERRCODE = 'CO002';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER operation_attempts_guard
    BEFORE UPDATE OR DELETE ON operation_attempts
    FOR EACH ROW EXECUTE FUNCTION operation_attempts_guard();
CREATE TRIGGER operation_attempts_no_truncate
    BEFORE TRUNCATE ON operation_attempts
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- ---------------------------------------------------------------------------
-- operations guard trigger: transition table + write-once rules + bookkeeping
-- ---------------------------------------------------------------------------

CREATE FUNCTION operations_guard()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    state_changed boolean := NEW.state IS DISTINCT FROM OLD.state;
    sending       boolean := OLD.state = 'SIGNING'   AND NEW.state = 'SUBMITTED';
    retry_reset   boolean := OLD.state = 'SUBMITTED' AND NEW.state = 'SIMULATING';
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'operations: rows are never deleted' USING ERRCODE = 'CO003';
    END IF;

    -- Terminal rows are frozen.
    IF operation_state_is_terminal(OLD.state) THEN
        RAISE EXCEPTION 'operations: % is terminal and cannot be modified', OLD.state
            USING ERRCODE = 'CO003';
    END IF;

    -- Identity columns never change.
    IF (NEW.id, NEW.principal, NEW.idempotency_key, NEW.network, NEW.contract_name,
        NEW.method, NEW.args_json, NEW.key_ref, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.principal, OLD.idempotency_key, OLD.network, OLD.contract_name,
        OLD.method, OLD.args_json, OLD.key_ref, OLD.created_at)
    THEN
        RAISE EXCEPTION 'operations: request columns are immutable' USING ERRCODE = 'CO003';
    END IF;

    -- State machine.
    IF state_changed AND NOT operation_transition_allowed(OLD.state, NEW.state) THEN
        RAISE EXCEPTION 'operations: illegal transition % -> %', OLD.state, NEW.state
            USING ERRCODE = 'CO001';
    END IF;

    -- Pinned deployment and source account: set once, never changed.
    IF (OLD.deployment_id IS NOT NULL AND NEW.deployment_id IS DISTINCT FROM OLD.deployment_id)
       OR (OLD.contract_id IS NOT NULL AND NEW.contract_id IS DISTINCT FROM OLD.contract_id)
       OR (OLD.wasm_hash   IS NOT NULL AND NEW.wasm_hash   IS DISTINCT FROM OLD.wasm_hash)
       OR (OLD.source_account IS NOT NULL AND NEW.source_account IS DISTINCT FROM OLD.source_account)
    THEN
        RAISE EXCEPTION 'operations: pinned deployment columns are write-once' USING ERRCODE = 'CO002';
    END IF;

    -- Attempt counter: constant, except +1 on the bad-sequence retry.
    IF retry_reset THEN
        IF NEW.attempt <> OLD.attempt + 1 THEN
            RAISE EXCEPTION 'operations: SUBMITTED -> SIMULATING must increment attempt by 1'
                USING ERRCODE = 'CO002';
        END IF;
    ELSIF NEW.attempt <> OLD.attempt THEN
        RAISE EXCEPTION 'operations: attempt may only change on SUBMITTED -> SIMULATING'
            USING ERRCODE = 'CO002';
    END IF;

    -- Write-once transaction columns (interfaces.md section 7/9).
    IF (NEW.tx_hash, NEW.signed_envelope_xdr, NEW.sequence, NEW.max_time, NEW.max_ledger)
       IS DISTINCT FROM
       (OLD.tx_hash, OLD.signed_envelope_xdr, OLD.sequence, OLD.max_time, OLD.max_ledger)
    THEN
        IF sending THEN
            -- first and only write for this attempt: columns were all NULL (CHECK) and the
            -- four mandatory ones must now be present
            IF NEW.tx_hash IS NULL OR NEW.signed_envelope_xdr IS NULL
               OR NEW.sequence IS NULL OR NEW.max_time IS NULL OR NEW.source_account IS NULL THEN
                RAISE EXCEPTION 'operations: SIGNING -> SUBMITTED requires tx_hash, signed_envelope_xdr, sequence, max_time and source_account'
                    USING ERRCODE = 'CO002';
            END IF;
            INSERT INTO operation_attempts
                (operation_id, attempt_no, source_account, tx_hash, signed_envelope_xdr,
                 sequence, max_time, max_ledger)
            VALUES
                (NEW.id, NEW.attempt, NEW.source_account, NEW.tx_hash, NEW.signed_envelope_xdr,
                 NEW.sequence, NEW.max_time, NEW.max_ledger)
            ON CONFLICT (operation_id, attempt_no) DO NOTHING;
        ELSIF retry_reset THEN
            -- the previous transaction must be preserved in operation_attempts, and every
            -- tx column cleared so the new attempt writes them once more
            IF NEW.tx_hash IS NOT NULL OR NEW.signed_envelope_xdr IS NOT NULL
               OR NEW.sequence IS NOT NULL OR NEW.max_time IS NOT NULL OR NEW.max_ledger IS NOT NULL
               OR NEW.submitted_after_ledger IS NOT NULL THEN
                RAISE EXCEPTION 'operations: retry must clear the transaction columns' USING ERRCODE = 'CO002';
            END IF;
            IF NOT EXISTS (SELECT 1 FROM operation_attempts a
                            WHERE a.operation_id = OLD.id AND a.attempt_no = OLD.attempt
                              AND a.tx_hash = OLD.tx_hash) THEN
                RAISE EXCEPTION 'operations: previous transaction is not recorded in operation_attempts'
                    USING ERRCODE = 'CO002';
            END IF;
        ELSE
            RAISE EXCEPTION 'operations: transaction columns are write-once'
                USING ERRCODE = 'CO002';
        END IF;
    ELSIF retry_reset AND OLD.tx_hash IS NOT NULL THEN
        RAISE EXCEPTION 'operations: retry must clear the transaction columns' USING ERRCODE = 'CO002';
    END IF;

    IF OLD.submitted_after_ledger IS NOT NULL
       AND NEW.submitted_after_ledger IS DISTINCT FROM OLD.submitted_after_ledger
       AND NOT retry_reset THEN
        RAISE EXCEPTION 'operations: submitted_after_ledger is write-once' USING ERRCODE = 'CO002';
    END IF;

    -- Bookkeeping.
    NEW.updated_at := now();
    IF state_changed THEN
        NEW.state_entered_at := now();
        IF operation_state_is_terminal(NEW.state) AND NEW.completed_at IS NULL THEN
            NEW.completed_at := now();
        END IF;
    ELSE
        NEW.state_entered_at := OLD.state_entered_at;
        NEW.completed_at := OLD.completed_at;
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER operations_guard
    BEFORE UPDATE OR DELETE ON operations
    FOR EACH ROW EXECUTE FUNCTION operations_guard();
CREATE TRIGGER operations_no_truncate
    BEFORE TRUNCATE ON operations
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- INSERT: a new operation always starts as RECEIVED with nothing pinned or signed.
CREATE FUNCTION operations_insert_guard()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.state <> 'RECEIVED' OR NEW.attempt <> 1 THEN
        RAISE EXCEPTION 'operations: new rows must be RECEIVED with attempt 1' USING ERRCODE = 'CO001';
    END IF;
    NEW.state_entered_at := now();
    NEW.updated_at := now();
    RETURN NEW;
END
$$;
CREATE TRIGGER operations_insert_guard
    BEFORE INSERT ON operations
    FOR EACH ROW EXECUTE FUNCTION operations_insert_guard();

-- ---------------------------------------------------------------------------
-- operation_events: append-only transition log (interfaces.md section 9.2 rule 8)
-- ---------------------------------------------------------------------------

CREATE TABLE operation_events (
    id            bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    operation_id  uuid        NOT NULL REFERENCES operations (id) ON DELETE RESTRICT,
    from_state    text,                       -- NULL only for the creation event
    to_state      text        NOT NULL,
    attempt       integer     NOT NULL DEFAULT 1,
    reason_code   text        NOT NULL,
    detail        text,
    actor         text        NOT NULL,       -- worker id / "api" / "reconciler"
    occurred_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT operation_events_states CHECK (
        (from_state IS NULL AND to_state = 'RECEIVED')
        OR operation_transition_allowed(from_state, to_state)),
    CONSTRAINT operation_events_reason CHECK (length(reason_code) BETWEEN 1 AND 128),
    CONSTRAINT operation_events_actor  CHECK (length(actor) BETWEEN 1 AND 255),
    CONSTRAINT operation_events_attempt CHECK (attempt >= 1)
);
CREATE INDEX operation_events_op_idx ON operation_events (operation_id, id);
CREATE INDEX operation_events_time_idx ON operation_events (occurred_at);
CREATE TRIGGER operation_events_append_only
    BEFORE UPDATE OR DELETE ON operation_events
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER operation_events_no_truncate
    BEFORE TRUNCATE ON operation_events
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();

-- ---------------------------------------------------------------------------
-- idempotency_records: request-level idempotency, UNIQUE (principal, key)
-- ---------------------------------------------------------------------------
-- Same key + same fingerprint => same operation. Same key + different fingerprint =>
-- the caller compares `fingerprint` and answers ErrFingerprintMismatch.
-- Never backed by Redis.

CREATE TABLE idempotency_records (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    principal        text        NOT NULL,
    idempotency_key  text        NOT NULL,
    fingerprint      text        NOT NULL,   -- hex SHA-256 of the canonical request
    operation_id     uuid        REFERENCES operations (id) ON DELETE RESTRICT,
    status           text        NOT NULL DEFAULT 'PENDING',
    response_status  smallint,               -- HTTP status of the stored response snapshot
    response_body    jsonb,
    created_at       timestamptz NOT NULL DEFAULT now(),
    completed_at     timestamptz,
    expires_at       timestamptz NOT NULL DEFAULT (now() + interval '24 hours'),
    CONSTRAINT idempotency_principal_key_uq UNIQUE (principal, idempotency_key),
    CONSTRAINT idempotency_operation_uq     UNIQUE (operation_id),
    CONSTRAINT idempotency_principal_len    CHECK (length(principal) BETWEEN 1 AND 255),
    CONSTRAINT idempotency_key_len          CHECK (length(idempotency_key) BETWEEN 1 AND 255),
    CONSTRAINT idempotency_fingerprint      CHECK (fingerprint ~ '^[0-9a-f]{64}$'),
    CONSTRAINT idempotency_status           CHECK (status IN ('PENDING', 'COMPLETED')),
    CONSTRAINT idempotency_response_status  CHECK (response_status IS NULL OR response_status BETWEEN 100 AND 599),
    CONSTRAINT idempotency_completed        CHECK (
        (status = 'COMPLETED') = (completed_at IS NOT NULL)
        AND (status <> 'COMPLETED' OR response_status IS NOT NULL)),
    CONSTRAINT idempotency_expiry           CHECK (expires_at > created_at)
);
CREATE INDEX idempotency_expires_idx ON idempotency_records (expires_at);

CREATE FUNCTION idempotency_records_guard()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        -- only expired records may be purged
        IF OLD.expires_at > now() THEN
            RAISE EXCEPTION 'idempotency_records: only expired records can be deleted'
                USING ERRCODE = 'CO003';
        END IF;
        RETURN OLD;
    END IF;
    IF (NEW.id, NEW.principal, NEW.idempotency_key, NEW.fingerprint, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.principal, OLD.idempotency_key, OLD.fingerprint, OLD.created_at)
    THEN
        RAISE EXCEPTION 'idempotency_records: key and fingerprint are immutable' USING ERRCODE = 'CO003';
    END IF;
    IF OLD.operation_id IS NOT NULL AND NEW.operation_id IS DISTINCT FROM OLD.operation_id THEN
        RAISE EXCEPTION 'idempotency_records: operation_id is write-once' USING ERRCODE = 'CO002';
    END IF;
    IF OLD.status = 'COMPLETED' AND (NEW.status, NEW.response_status, NEW.response_body)
                                    IS DISTINCT FROM (OLD.status, OLD.response_status, OLD.response_body) THEN
        RAISE EXCEPTION 'idempotency_records: a completed response snapshot is immutable' USING ERRCODE = 'CO003';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER idempotency_records_guard
    BEFORE UPDATE OR DELETE ON idempotency_records
    FOR EACH ROW EXECUTE FUNCTION idempotency_records_guard();

-- ---------------------------------------------------------------------------
-- account_leases: one in-flight transaction per source account
-- ---------------------------------------------------------------------------
-- PRIMARY KEY (account) is the mutual exclusion: INSERT, or take over a row whose
-- expires_at has passed (INSERT ... ON CONFLICT (account) DO UPDATE ... WHERE
-- account_leases.expires_at <= now()).
-- IMPORTANT (interfaces.md rule 5): the lease must be KEPT while an operation is
-- PENDING_RECONCILIATION, so the reconciler must keep renewing it; an expired lease
-- of an unresolved SUBMITTED/PENDING_RECONCILIATION operation can race its sequence.
-- A lease is deleted automatically when its operation reaches a terminal state.

CREATE TABLE account_leases (
    account       text        PRIMARY KEY,
    operation_id  uuid        NOT NULL REFERENCES operations (id) ON DELETE RESTRICT,
    acquired_at   timestamptz NOT NULL DEFAULT now(),
    renewed_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    CONSTRAINT account_leases_account CHECK (account ~ '^G[A-Z2-7]{55}$'),
    CONSTRAINT account_leases_expiry  CHECK (expires_at > acquired_at),
    CONSTRAINT account_leases_op_uq   UNIQUE (operation_id)
);
CREATE INDEX account_leases_expires_idx ON account_leases (expires_at);

CREATE FUNCTION operations_release_lease()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    DELETE FROM account_leases WHERE operation_id = NEW.id;
    RETURN NULL;
END
$$;
CREATE TRIGGER operations_release_lease
    AFTER UPDATE OF state ON operations
    FOR EACH ROW
    WHEN (NEW.state IN ('CONFIRMED', 'FAILED', 'EXPIRED') AND OLD.state IS DISTINCT FROM NEW.state)
    EXECUTE FUNCTION operations_release_lease();

-- ---------------------------------------------------------------------------
-- audit_events: append-only
-- ---------------------------------------------------------------------------

CREATE TABLE audit_events (
    id            bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at   timestamptz NOT NULL DEFAULT now(),
    actor         text        NOT NULL,
    action        text        NOT NULL,       -- e.g. registry.activate, registry.reject, sign.request
    entity_type   text,
    entity_id     text,
    principal     text,
    operation_id  uuid,                        -- deliberately no FK: audit must outlive anything
    details       jsonb       NOT NULL DEFAULT '{}'::jsonb,
    CONSTRAINT audit_actor_len   CHECK (length(actor) BETWEEN 1 AND 255),
    CONSTRAINT audit_action_len  CHECK (length(action) BETWEEN 1 AND 128),
    CONSTRAINT audit_details_obj CHECK (jsonb_typeof(details) = 'object')
);
CREATE INDEX audit_events_time_idx   ON audit_events (occurred_at);
CREATE INDEX audit_events_action_idx ON audit_events (action, occurred_at);
CREATE INDEX audit_events_entity_idx ON audit_events (entity_type, entity_id) WHERE entity_id IS NOT NULL;
CREATE INDEX audit_events_op_idx     ON audit_events (operation_id) WHERE operation_id IS NOT NULL;
CREATE TRIGGER audit_events_append_only
    BEFORE UPDATE OR DELETE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION forbid_modification();
CREATE TRIGGER audit_events_no_truncate
    BEFORE TRUNCATE ON audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_modification();
