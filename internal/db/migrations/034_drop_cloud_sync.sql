-- 034_drop_cloud_sync.sql
--
-- Drops what cloud sync kept in this database: its triggers, then its tables.
-- The triggers go first, because a write fires one for as long as it is there.
-- config_write_stamp stays: it says when each shared setting was last written.

DROP TRIGGER IF EXISTS shared_outbox_config_doc_del;
DROP TRIGGER IF EXISTS shared_outbox_config_doc_ins;
DROP TRIGGER IF EXISTS shared_outbox_config_doc_upd;
DROP TRIGGER IF EXISTS sync_outbox_artifact_del;
DROP TRIGGER IF EXISTS sync_outbox_artifact_ins;
DROP TRIGGER IF EXISTS sync_outbox_artifact_upd;
DROP TRIGGER IF EXISTS sync_outbox_availability_event_ins;
DROP TRIGGER IF EXISTS sync_outbox_binding_del;
DROP TRIGGER IF EXISTS sync_outbox_binding_event_del;
DROP TRIGGER IF EXISTS sync_outbox_binding_event_ins;
DROP TRIGGER IF EXISTS sync_outbox_binding_event_upd;
DROP TRIGGER IF EXISTS sync_outbox_binding_ins;
DROP TRIGGER IF EXISTS sync_outbox_binding_record_del;
DROP TRIGGER IF EXISTS sync_outbox_binding_record_ins;
DROP TRIGGER IF EXISTS sync_outbox_binding_record_upd;
DROP TRIGGER IF EXISTS sync_outbox_binding_upd;
DROP TRIGGER IF EXISTS sync_outbox_chain_check_del;
DROP TRIGGER IF EXISTS sync_outbox_chain_check_ins;
DROP TRIGGER IF EXISTS sync_outbox_chain_check_upd;
DROP TRIGGER IF EXISTS sync_outbox_chain_event_del;
DROP TRIGGER IF EXISTS sync_outbox_chain_event_ins;
DROP TRIGGER IF EXISTS sync_outbox_chain_event_upd;
DROP TRIGGER IF EXISTS sync_outbox_chain_member_del;
DROP TRIGGER IF EXISTS sync_outbox_chain_member_ins;
DROP TRIGGER IF EXISTS sync_outbox_chain_member_upd;
DROP TRIGGER IF EXISTS sync_outbox_chains_del;
DROP TRIGGER IF EXISTS sync_outbox_chains_ins;
DROP TRIGGER IF EXISTS sync_outbox_chains_upd;
DROP TRIGGER IF EXISTS sync_outbox_event_del;
DROP TRIGGER IF EXISTS sync_outbox_event_ins;
DROP TRIGGER IF EXISTS sync_outbox_event_upd;
DROP TRIGGER IF EXISTS sync_outbox_installation_del;
DROP TRIGGER IF EXISTS sync_outbox_installation_ins;
DROP TRIGGER IF EXISTS sync_outbox_installation_upd;
DROP TRIGGER IF EXISTS sync_outbox_latency_sample_ins;
DROP TRIGGER IF EXISTS sync_outbox_mastermind_del;
DROP TRIGGER IF EXISTS sync_outbox_mastermind_ins;
DROP TRIGGER IF EXISTS sync_outbox_mastermind_upd;
DROP TRIGGER IF EXISTS sync_outbox_repo_del;
DROP TRIGGER IF EXISTS sync_outbox_repo_ins;
DROP TRIGGER IF EXISTS sync_outbox_repo_upd;
DROP TRIGGER IF EXISTS sync_outbox_round_del;
DROP TRIGGER IF EXISTS sync_outbox_round_file_del;
DROP TRIGGER IF EXISTS sync_outbox_round_file_ins;
DROP TRIGGER IF EXISTS sync_outbox_round_file_upd;
DROP TRIGGER IF EXISTS sync_outbox_round_ins;
DROP TRIGGER IF EXISTS sync_outbox_round_upd;
DROP TRIGGER IF EXISTS sync_outbox_transcript_del;
DROP TRIGGER IF EXISTS sync_outbox_transcript_ins;
DROP TRIGGER IF EXISTS sync_outbox_transcript_upd;

DROP TABLE IF EXISTS shared_applied;
DROP TABLE IF EXISTS shared_export_state;
DROP TABLE IF EXISTS shared_outbox;
DROP TABLE IF EXISTS shared_pending;
DROP TABLE IF EXISTS sync_binding_left;
DROP TABLE IF EXISTS sync_binding_term;
DROP TABLE IF EXISTS sync_epoch_cut;
DROP TABLE IF EXISTS sync_fenced_change;
DROP TABLE IF EXISTS sync_import_mark;
DROP TABLE IF EXISTS sync_outbox;
DROP TABLE IF EXISTS sync_signed_from;
DROP TABLE IF EXISTS sync_writer_after;

-- The change log of a driver relevo no longer opens its files with.
DROP TABLE IF EXISTS turso_cdc;
