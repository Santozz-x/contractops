-- 0001_constraints.test.sql
-- Behavioural test for migrations/0001_init.up.sql. NOT a migration (lives in a subdirectory
-- so runners ignore it). It prints one PASS/FAIL line per check and leaves rows behind, so
-- run it only against a THROWAWAY database. Example (no password in any file):
--
--   docker run -d --name contractops-migtest --memory 256m -e POSTGRES_PASSWORD \
--     -p 127.0.0.1:55432:5432 postgres:18-alpine     # POSTGRES_PASSWORD set in your shell env only
--   docker exec -i contractops-migtest psql -U postgres -v ON_ERROR_STOP=1 -q --single-transaction < migrations/0001_init.up.sql
--   docker exec -i contractops-migtest psql -U postgres -q -X < migrations/tests/0001_constraints.test.sql 2>&1 | grep -E 'PASS|FAIL'
--   docker rm -f contractops-migtest
--
-- Contract/account/hash values below are shape-valid placeholders; the database checks
-- shape (regex), not strkey checksums (that is the artifacts parser's job).
\set ON_ERROR_STOP 0
\set QUIET 1
SET client_min_messages = notice;

CREATE FUNCTION pg_temp.expect_err(label text, stmt text, want text) RETURNS void LANGUAGE plpgsql AS $f$
BEGIN
  BEGIN
    EXECUTE stmt;
    RAISE NOTICE 'FAIL  % : statement succeeded, wanted SQLSTATE %', label, want;
  EXCEPTION WHEN OTHERS THEN
    IF SQLSTATE = want THEN RAISE NOTICE 'PASS  % (%)', label, SQLSTATE;
    ELSE RAISE NOTICE 'FAIL  % : got % (%), wanted %', label, SQLSTATE, left(SQLERRM,90), want; END IF;
  END;
END $f$;
CREATE FUNCTION pg_temp.expect_ok(label text, stmt text) RETURNS void LANGUAGE plpgsql AS $f$
BEGIN
  BEGIN
    EXECUTE stmt;
    RAISE NOTICE 'PASS  % (ok)', label;
  EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'FAIL  % : unexpected % (%)', label, SQLSTATE, left(SQLERRM,120);
  END;
END $f$;

\set CID1 '''CAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'''
\set CID2 '''CBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB'''
\set ACC  '''GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'''
\set ACC2 '''GBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB'''
\set H1 '''1111111111111111111111111111111111111111111111111111111111111111'''
\set H2 '''2222222222222222222222222222222222222222222222222222222222222222'''
\set TX1 '''aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'''
\set TX2 '''bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'''

-- ===== deployments
SELECT pg_temp.expect_ok('deployments insert gen1', format($$INSERT INTO deployments(id,network,name,contract_id,wasm_hash,generation,change_kind,state_continuity,artifact_hash,verified_ledger) VALUES ('00000000-0000-0000-0000-0000000000d1','testnet','payment_vault',%L,%L,1,'INITIAL',false,%L,100)$$, :CID1, :H1, :H1));
SELECT pg_temp.expect_err('second ACTIVE for same (network,name) -> unique', format($$INSERT INTO deployments(network,name,contract_id,wasm_hash,generation,change_kind,state_continuity,artifact_hash,verified_ledger) VALUES ('testnet','payment_vault',%L,%L,2,'IN_PLACE',true,%L,101)$$, :CID1, :H2, :H2), '23505');
SELECT pg_temp.expect_err('same ACTIVE instance under another name -> unique', format($$INSERT INTO deployments(network,name,contract_id,wasm_hash,generation,change_kind,state_continuity,artifact_hash,verified_ledger) VALUES ('testnet','other',%L,%L,1,'INITIAL',false,%L,101)$$, :CID1, :H2, :H2), '23505');
SELECT pg_temp.expect_err('bad contract_id shape', format($$INSERT INTO deployments(network,name,contract_id,wasm_hash,generation,change_kind,state_continuity,artifact_hash,verified_ledger) VALUES ('testnet','x','CABC',%L,1,'INITIAL',false,%L,1)$$, :H1,:H1), '23514');
SELECT pg_temp.expect_err('uppercase wasm_hash', format($$INSERT INTO deployments(network,name,contract_id,wasm_hash,generation,change_kind,state_continuity,artifact_hash,verified_ledger) VALUES ('testnet','x',%L,%L,1,'INITIAL',false,%L,1)$$, :CID2, repeat('A',64), :H1), '23514');
SELECT pg_temp.expect_err('continuity true on NEW_INSTANCE', format($$INSERT INTO deployments(network,name,contract_id,wasm_hash,generation,change_kind,state_continuity,artifact_hash,verified_ledger) VALUES ('testnet','payment_vault',%L,%L,2,'NEW_INSTANCE',true,%L,1)$$, :CID2,:H2,:H2), '23514');
SELECT pg_temp.expect_err('generation skips', format($$INSERT INTO deployments(network,name,contract_id,wasm_hash,generation,change_kind,state_continuity,artifact_hash,verified_ledger,status,superseded_at) VALUES ('testnet','payment_vault',%L,%L,5,'IN_PLACE',true,%L,1,'ACTIVE',NULL)$$, :CID2,:H2,:H2), 'CO003');
SELECT pg_temp.expect_err('overwrite wasm_hash', $$UPDATE deployments SET wasm_hash = repeat('3',64) WHERE name='payment_vault'$$, 'CO003');
SELECT pg_temp.expect_err('delete deployment', $$DELETE FROM deployments$$, 'CO003');
SELECT pg_temp.expect_err('truncate deployments', $$TRUNCATE deployments CASCADE$$, 'CO004');
SELECT pg_temp.expect_ok('supersede gen1', $$UPDATE deployments SET status='SUPERSEDED', superseded_at=now() WHERE generation=1$$);
SELECT pg_temp.expect_err('un-supersede', $$UPDATE deployments SET status='ACTIVE', superseded_at=NULL WHERE generation=1$$, 'CO003');
SELECT pg_temp.expect_ok('insert gen2 IN_PLACE after supersede', format($$INSERT INTO deployments(id,network,name,contract_id,wasm_hash,generation,change_kind,state_continuity,artifact_hash,verified_ledger) VALUES ('00000000-0000-0000-0000-0000000000d2','testnet','payment_vault',%L,%L,2,'IN_PLACE',true,%L,101)$$, :CID1, :H2, :H2));

-- ===== registry_revisions
SELECT pg_temp.expect_ok('revision +1', $$UPDATE registry_revisions SET revision = revision + 1$$);
SELECT pg_temp.expect_err('revision +2', $$UPDATE registry_revisions SET revision = revision + 2$$, 'CO003');
SELECT pg_temp.expect_err('revision backwards', $$UPDATE registry_revisions SET revision = revision - 1$$, 'CO003');
SELECT pg_temp.expect_err('second registry_revisions row', $$INSERT INTO registry_revisions(id,revision) VALUES (2,0)$$, '23514');
SELECT pg_temp.expect_err('delete registry_revisions', $$DELETE FROM registry_revisions$$, 'CO003');

-- ===== operations creation
SELECT pg_temp.expect_ok('create operation', $$INSERT INTO operations(id,principal,idempotency_key,network,contract_name,method,args_json,key_ref) VALUES ('00000000-0000-0000-0000-0000000000a1','agent-1','k1','testnet','payment_vault','deposit','[1,2]','treasury')$$);
SELECT pg_temp.expect_err('insert operation not RECEIVED', $$INSERT INTO operations(principal,idempotency_key,network,contract_name,method,key_ref,state) VALUES ('agent-1','k2','testnet','payment_vault','deposit','treasury','SUBMITTED')$$, 'CO001');
SELECT pg_temp.expect_err('invalid state value (trigger fires before CHECK)', $$UPDATE operations SET state='BOGUS'$$, 'CO001');
SELECT pg_temp.expect_err('bad method', $$INSERT INTO operations(principal,idempotency_key,network,contract_name,method,key_ref) VALUES ('a','k3','testnet','p','bad method!','k')$$, '23514');
SELECT pg_temp.expect_err('illegal RECEIVED->SIGNING', $$UPDATE operations SET state='SIGNING' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO001');
SELECT pg_temp.expect_err('illegal RECEIVED->CONFIRMED', $$UPDATE operations SET state='CONFIRMED' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO001');
SELECT pg_temp.expect_err('change immutable request column', $$UPDATE operations SET method='withdraw' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO003');
SELECT pg_temp.expect_ok('RECEIVED->VALIDATING', $$UPDATE operations SET state='VALIDATING' WHERE id='00000000-0000-0000-0000-0000000000a1' AND state='RECEIVED'$$);
SELECT pg_temp.expect_ok('CAS with wrong from-state updates 0 rows silently', $$UPDATE operations SET state='SIMULATING' WHERE id='00000000-0000-0000-0000-0000000000a1' AND state='RECEIVED'$$);
SELECT pg_temp.expect_err('SIMULATING without pinned deployment', $$UPDATE operations SET state='SIMULATING' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, '23514');
SELECT pg_temp.expect_ok('pin + VALIDATING->SIMULATING', format($$UPDATE operations SET state='SIMULATING', deployment_id='00000000-0000-0000-0000-0000000000d2', contract_id=%L, wasm_hash=%L, source_account=%L WHERE id='00000000-0000-0000-0000-0000000000a1'$$, :CID1, :H2, :ACC));
SELECT pg_temp.expect_ok('lease acquire', format($$INSERT INTO account_leases(account,operation_id,expires_at) VALUES (%L,'00000000-0000-0000-0000-0000000000a1', now()+interval '1 minute')$$, :ACC));
SELECT pg_temp.expect_err('second lease same account', format($$INSERT INTO account_leases(account,operation_id,expires_at) VALUES (%L,'00000000-0000-0000-0000-0000000000a1', now()+interval '1 minute')$$, :ACC), '23505');
SELECT pg_temp.expect_err('change pinned wasm_hash', format($$UPDATE operations SET wasm_hash=%L WHERE id='00000000-0000-0000-0000-0000000000a1'$$, :H1), 'CO002');
SELECT pg_temp.expect_err('tx_hash set outside SIGNING->SUBMITTED', format($$UPDATE operations SET tx_hash=%L, signed_envelope_xdr='AAAA', sequence=5, max_time=9999999999 WHERE id='00000000-0000-0000-0000-0000000000a1'$$, :TX1), 'CO002');
SELECT pg_temp.expect_ok('SIMULATING->SIGNING', $$UPDATE operations SET state='SIGNING' WHERE id='00000000-0000-0000-0000-0000000000a1'$$);
SELECT pg_temp.expect_err('SIGNING->SUBMITTED without tx data', $$UPDATE operations SET state='SUBMITTED' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, '23514');
SELECT pg_temp.expect_ok('SIGNING->SUBMITTED with tx data', format($$UPDATE operations SET state='SUBMITTED', tx_hash=%L, signed_envelope_xdr='AAAA', sequence=5, max_time=9999999999, max_ledger=0 WHERE id='00000000-0000-0000-0000-0000000000a1'$$, :TX1));
SELECT pg_temp.expect_err('overwrite tx_hash after SUBMITTED', format($$UPDATE operations SET tx_hash=%L WHERE id='00000000-0000-0000-0000-0000000000a1'$$, :TX2), 'CO002');
SELECT pg_temp.expect_err('overwrite sequence after SUBMITTED', $$UPDATE operations SET sequence=6 WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO002');
SELECT pg_temp.expect_err('overwrite envelope after SUBMITTED', $$UPDATE operations SET signed_envelope_xdr='BBBB' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO002');
SELECT pg_temp.expect_err('clear tx_hash without retry', $$UPDATE operations SET tx_hash=NULL, signed_envelope_xdr=NULL, sequence=NULL, max_time=NULL, max_ledger=NULL WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO002');
SELECT pg_temp.expect_ok('same-state update (poll count / lease) is not a transition', $$UPDATE operations SET leased_by='w1', lease_until=now()+interval '30 s', submitted_after_ledger=777 WHERE id='00000000-0000-0000-0000-0000000000a1'$$);
SELECT pg_temp.expect_err('submitted_after_ledger rewrite', $$UPDATE operations SET submitted_after_ledger=778 WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO002');

-- second operation walked to SUBMITTED with the SAME tx_hash must hit the unique index
SELECT pg_temp.expect_ok('create op 2', $$INSERT INTO operations(id,principal,idempotency_key,network,contract_name,method,key_ref) VALUES ('00000000-0000-0000-0000-0000000000a2','agent-1','k9','testnet','payment_vault','deposit','treasury')$$);
SELECT pg_temp.expect_ok('op2 -> VALIDATING', $$UPDATE operations SET state='VALIDATING' WHERE id='00000000-0000-0000-0000-0000000000a2'$$);
SELECT pg_temp.expect_ok('op2 -> SIMULATING', format($$UPDATE operations SET state='SIMULATING', deployment_id='00000000-0000-0000-0000-0000000000d2', contract_id=%L, wasm_hash=%L, source_account=%L WHERE id='00000000-0000-0000-0000-0000000000a2'$$, :CID1, :H2, :ACC2));
SELECT pg_temp.expect_ok('op2 -> SIGNING', $$UPDATE operations SET state='SIGNING' WHERE id='00000000-0000-0000-0000-0000000000a2'$$);
SELECT pg_temp.expect_err('duplicate tx_hash on another operation (unique index)', format($$UPDATE operations SET state='SUBMITTED', tx_hash=%L, signed_envelope_xdr='ZZ', sequence=9, max_time=9999999999 WHERE id='00000000-0000-0000-0000-0000000000a2'$$, :TX1), '23505');
-- attempts row created by trigger
SELECT CASE WHEN (SELECT count(*) FROM operation_attempts WHERE operation_id='00000000-0000-0000-0000-0000000000a1' AND attempt_no=1 AND tx_hash=:TX1) = 1 THEN 'PASS  attempt row auto-created' ELSE 'FAIL  attempt row missing' END;
SELECT pg_temp.expect_err('attempt tx_hash rewrite', $$UPDATE operation_attempts SET tx_hash=repeat('c',64)$$, 'CO002');
SELECT pg_temp.expect_ok('attempt outcome update', $$UPDATE operation_attempts SET send_outcome='AMBIGUOUS', send_count=1, last_sent_at=now()$$);
SELECT pg_temp.expect_err('attempt bad outcome', $$UPDATE operation_attempts SET send_outcome='WHATEVER'$$, '23514');
SELECT pg_temp.expect_err('delete attempt', $$DELETE FROM operation_attempts$$, 'CO003');

-- bad-seq retry path: SUBMITTED -> SIMULATING, attempt+1, tx cleared
SELECT pg_temp.expect_err('retry without attempt bump', $$UPDATE operations SET state='SIMULATING', tx_hash=NULL, signed_envelope_xdr=NULL, sequence=NULL, max_time=NULL, max_ledger=NULL, submitted_after_ledger=NULL WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO002');
SELECT pg_temp.expect_err('retry without clearing tx', $$UPDATE operations SET state='SIMULATING', attempt=2 WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO002');
SELECT pg_temp.expect_ok('retry SUBMITTED->SIMULATING attempt 2', $$UPDATE operations SET state='SIMULATING', attempt=2, tx_hash=NULL, signed_envelope_xdr=NULL, sequence=NULL, max_time=NULL, max_ledger=NULL, submitted_after_ledger=NULL WHERE id='00000000-0000-0000-0000-0000000000a1'$$);
SELECT pg_temp.expect_ok('SIMULATING->SIGNING (2)', $$UPDATE operations SET state='SIGNING' WHERE id='00000000-0000-0000-0000-0000000000a1'$$);
SELECT pg_temp.expect_ok('SIGNING->SUBMITTED new hash', format($$UPDATE operations SET state='SUBMITTED', tx_hash=%L, signed_envelope_xdr='CCCC', sequence=6, max_time=9999999999 WHERE id='00000000-0000-0000-0000-0000000000a1'$$, :TX2));
SELECT CASE WHEN (SELECT count(*) FROM operation_attempts WHERE operation_id='00000000-0000-0000-0000-0000000000a1') = 2 THEN 'PASS  two attempts preserved' ELSE 'FAIL  attempts not preserved' END;
SELECT pg_temp.expect_err('SUBMITTED->SIGNING illegal', $$UPDATE operations SET state='SIGNING' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO001');
SELECT pg_temp.expect_ok('SUBMITTED->PENDING_RECONCILIATION', $$UPDATE operations SET state='PENDING_RECONCILIATION' WHERE id='00000000-0000-0000-0000-0000000000a1'$$);
SELECT CASE WHEN (SELECT count(*) FROM account_leases) = 1 THEN 'PASS  lease kept during PENDING_RECONCILIATION' ELSE 'FAIL  lease lost' END;
SELECT pg_temp.expect_err('PENDING_RECONCILIATION->SIMULATING illegal', $$UPDATE operations SET state='SIMULATING', attempt=3 WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO001');
SELECT pg_temp.expect_ok('PENDING_RECONCILIATION->CONFIRMED', $$UPDATE operations SET state='CONFIRMED', result_xdr='RRRR' WHERE id='00000000-0000-0000-0000-0000000000a1'$$);
SELECT CASE WHEN (SELECT count(*) FROM account_leases) = 0 THEN 'PASS  lease auto-released on terminal' ELSE 'FAIL  lease not released' END;
SELECT CASE WHEN (SELECT completed_at IS NOT NULL FROM operations WHERE id='00000000-0000-0000-0000-0000000000a1') THEN 'PASS  completed_at set by trigger' ELSE 'FAIL  completed_at' END;
SELECT pg_temp.expect_err('CONFIRMED->FAILED', $$UPDATE operations SET state='FAILED' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO003');
SELECT pg_temp.expect_err('modify terminal row', $$UPDATE operations SET error_detail='x' WHERE id='00000000-0000-0000-0000-0000000000a1'$$, 'CO003');
SELECT pg_temp.expect_err('delete operation', $$DELETE FROM operations$$, 'CO003');

-- ===== state machine matrix: SQL function vs doc table (16 legal pairs)
SELECT CASE WHEN (SELECT count(*) FROM unnest(ARRAY['RECEIVED','VALIDATING','SIMULATING','SIGNING','SUBMITTED','PENDING_RECONCILIATION','CONFIRMED','FAILED','EXPIRED']) a, unnest(ARRAY['RECEIVED','VALIDATING','SIMULATING','SIGNING','SUBMITTED','PENDING_RECONCILIATION','CONFIRMED','FAILED','EXPIRED']) b WHERE operation_transition_allowed(a,b)) = 16 THEN 'PASS  exactly 16 legal transitions' ELSE 'FAIL  transition count' END;
SELECT CASE WHEN NOT EXISTS (SELECT 1 FROM unnest(ARRAY['CONFIRMED','FAILED','EXPIRED']) a, unnest(ARRAY['RECEIVED','VALIDATING','SIMULATING','SIGNING','SUBMITTED','PENDING_RECONCILIATION','CONFIRMED','FAILED','EXPIRED']) b WHERE operation_transition_allowed(a,b)) THEN 'PASS  nothing leaves a terminal state' ELSE 'FAIL  terminal leaks' END;

-- ===== operation_events
SELECT pg_temp.expect_ok('event creation', $$INSERT INTO operation_events(operation_id,from_state,to_state,reason_code,actor) VALUES ('00000000-0000-0000-0000-0000000000a1',NULL,'RECEIVED','CREATED','api')$$);
SELECT pg_temp.expect_ok('event legal', $$INSERT INTO operation_events(operation_id,from_state,to_state,reason_code,actor) VALUES ('00000000-0000-0000-0000-0000000000a1','RECEIVED','VALIDATING','CLAIMED','w1')$$);
SELECT pg_temp.expect_err('event illegal pair', $$INSERT INTO operation_events(operation_id,from_state,to_state,reason_code,actor) VALUES ('00000000-0000-0000-0000-0000000000a1','CONFIRMED','FAILED','X','w1')$$, '23514');
SELECT pg_temp.expect_err('event null from not RECEIVED', $$INSERT INTO operation_events(operation_id,from_state,to_state,reason_code,actor) VALUES ('00000000-0000-0000-0000-0000000000a1',NULL,'FAILED','X','w1')$$, '23514');
SELECT pg_temp.expect_err('event update', $$UPDATE operation_events SET reason_code='tamper'$$, 'CO004');
SELECT pg_temp.expect_err('event delete', $$DELETE FROM operation_events$$, 'CO004');
SELECT pg_temp.expect_err('event truncate', $$TRUNCATE operation_events$$, 'CO004');

-- ===== idempotency
SELECT pg_temp.expect_ok('idem create', $$INSERT INTO idempotency_records(principal,idempotency_key,fingerprint) VALUES ('agent-1','k1',repeat('a',64))$$);
SELECT pg_temp.expect_err('idem duplicate (principal,key)', $$INSERT INTO idempotency_records(principal,idempotency_key,fingerprint) VALUES ('agent-1','k1',repeat('b',64))$$, '23505');
SELECT pg_temp.expect_ok('idem same key other principal', $$INSERT INTO idempotency_records(principal,idempotency_key,fingerprint) VALUES ('agent-2','k1',repeat('b',64))$$);
SELECT pg_temp.expect_err('idem bad fingerprint', $$INSERT INTO idempotency_records(principal,idempotency_key,fingerprint) VALUES ('agent-1','k5','nothex')$$, '23514');
SELECT pg_temp.expect_err('idem fingerprint rewrite', $$UPDATE idempotency_records SET fingerprint=repeat('c',64) WHERE principal='agent-1'$$, 'CO003');
SELECT pg_temp.expect_ok('idem attach operation', $$UPDATE idempotency_records SET operation_id='00000000-0000-0000-0000-0000000000a1' WHERE principal='agent-1' AND idempotency_key='k1'$$);
SELECT pg_temp.expect_err('idem second record same operation', $$UPDATE idempotency_records SET operation_id='00000000-0000-0000-0000-0000000000a1' WHERE principal='agent-2'$$, '23505');
SELECT pg_temp.expect_err('idem expiry before creation', $$INSERT INTO idempotency_records(principal,idempotency_key,fingerprint,expires_at) VALUES ('agent-1','k7',repeat('a',64), now() - interval '1 day')$$, '23514');
SELECT pg_temp.expect_err('idem COMPLETED without response', $$UPDATE idempotency_records SET status='COMPLETED', completed_at=now() WHERE principal='agent-2'$$, '23514');
SELECT pg_temp.expect_ok('idem COMPLETED with snapshot', $$UPDATE idempotency_records SET status='COMPLETED', completed_at=now(), response_status=202, response_body='{"id":"x"}' WHERE principal='agent-2'$$);
SELECT pg_temp.expect_err('idem snapshot rewrite', $$UPDATE idempotency_records SET response_status=500 WHERE principal='agent-2'$$, 'CO003');
SELECT pg_temp.expect_err('idem delete unexpired', $$DELETE FROM idempotency_records WHERE principal='agent-2'$$, 'CO003');

-- ===== leases
SELECT pg_temp.expect_err('lease bad account', $$INSERT INTO account_leases(account,operation_id,expires_at) VALUES ('nope','00000000-0000-0000-0000-0000000000a1',now()+interval '1 minute')$$, '23514');

-- ===== audit
SELECT pg_temp.expect_ok('audit append', $$INSERT INTO audit_events(actor,action,details) VALUES ('watcher','registry.activate','{"change":"IN_PLACE"}')$$);
SELECT pg_temp.expect_err('audit details not object', $$INSERT INTO audit_events(actor,action,details) VALUES ('x','y','[]')$$, '23514');
SELECT pg_temp.expect_err('audit UPDATE blocked', $$UPDATE audit_events SET actor='evil'$$, 'CO004');
SELECT pg_temp.expect_err('audit DELETE blocked', $$DELETE FROM audit_events$$, 'CO004');
SELECT pg_temp.expect_err('audit TRUNCATE blocked', $$TRUNCATE audit_events$$, 'CO004');
