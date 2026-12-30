-- Schema that InitDB created on an empty database before alignLegacySchema
-- existed (commit 70fed231, pg_dump -s -O -x). It is a record of installed
-- databases: do not update it when the schema changes.
CREATE FUNCTION public.require_backup_format_check() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
				BEGIN
					IF NOT NEW.format_checked AND EXISTS (SELECT 1 FROM backup_jobs j WHERE j.id = NEW.backup_job_id AND j.format_version > 1) THEN
						RAISE EXCEPTION 'this worker version cannot run encrypted backups; upgrade it';
					END IF;
					RETURN NEW;
				END;
				$$;
CREATE FUNCTION public.update_updated_at_column() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.updated_at = CURRENT_TIMESTAMP;
    RETURN NEW;
END;
$$;
CREATE TABLE public.audit_log (
    id bigint NOT NULL,
    user_id uuid,
    action character varying(64) NOT NULL,
    target character varying(255) DEFAULT ''::character varying NOT NULL,
    ip character varying(64) DEFAULT ''::character varying NOT NULL,
    details jsonb,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP
);
CREATE SEQUENCE public.audit_log_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE public.audit_log_id_seq OWNED BY public.audit_log.id;
CREATE TABLE public.backup_blocks (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    backup_job_id uuid NOT NULL,
    sha256 bytea NOT NULL,
    plaintext_size integer NOT NULL,
    backup_pack_id uuid NOT NULL,
    payload_offset bigint NOT NULL,
    payload_length integer NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    pack_block_id bytea,
    data_key_id uuid,
    CONSTRAINT backup_blocks_pack_block_id_check CHECK ((octet_length(pack_block_id) = 16)),
    CONSTRAINT backup_blocks_payload_offset_check CHECK ((payload_offset >= 0)),
    CONSTRAINT backup_blocks_plaintext_size_check CHECK (((plaintext_size >= 1) AND (plaintext_size <= 4194304))),
    CONSTRAINT backup_blocks_sha256_check CHECK ((octet_length(sha256) = 32)),
    CONSTRAINT chk_backup_blocks_encryption CHECK (((pack_block_id IS NULL) = (data_key_id IS NULL))),
    CONSTRAINT chk_backup_blocks_payload_length CHECK (((payload_length >= 1) AND (payload_length <= 4194332)))
);
CREATE TABLE public.backup_data_keys (
    id uuid NOT NULL,
    backup_job_id uuid NOT NULL,
    backup_run_id uuid,
    wrapped_key bytea NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);
CREATE TABLE public.backup_jobs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    lock_id bigint NOT NULL,
    source_profile_id uuid,
    target_profile_id uuid,
    source_url text NOT NULL,
    source_username text NOT NULL,
    source_password_encrypted text NOT NULL,
    source_refresh_token_encrypted text,
    source_token_expires_at timestamp with time zone,
    source_mega_session_id_encrypted text,
    source_mega_master_key_encrypted text,
    target_url text NOT NULL,
    target_username text NOT NULL,
    target_password_encrypted text NOT NULL,
    target_refresh_token_encrypted text,
    target_token_expires_at timestamp with time zone,
    target_mega_session_id_encrypted text,
    target_mega_master_key_encrypted text,
    source_provider text NOT NULL,
    target_provider text NOT NULL,
    selected_paths jsonb DEFAULT '[]'::jsonb NOT NULL,
    target_dir text NOT NULL,
    repository_id uuid DEFAULT gen_random_uuid() NOT NULL,
    repository_root text NOT NULL,
    format_version integer DEFAULT 1 NOT NULL,
    cron_expression text NOT NULL,
    timezone text NOT NULL,
    retention_count integer DEFAULT 30 NOT NULL,
    threads integer DEFAULT 8 NOT NULL,
    status text DEFAULT 'IDLE'::text NOT NULL,
    run_generation integer DEFAULT 0 NOT NULL,
    last_run_at timestamp with time zone,
    last_run_status text,
    total_files integer DEFAULT 0 NOT NULL,
    total_bytes bigint DEFAULT 0 NOT NULL,
    processed_files integer DEFAULT 0 NOT NULL,
    processed_bytes bigint DEFAULT 0 NOT NULL,
    deduplicated_bytes bigint DEFAULT 0 NOT NULL,
    failed_files integer DEFAULT 0 NOT NULL,
    error_code text,
    deletion_state text DEFAULT 'ACTIVE'::text NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    catalog_copy_sequence bigint DEFAULT 0 NOT NULL,
    catalog_copied_at timestamp with time zone,
    imported boolean DEFAULT false NOT NULL,
    import_copies jsonb,
    catalog_copy_hash bytea,
    catalog_copy_omitted integer DEFAULT 0 NOT NULL,
    catalog_copy_outdated_at timestamp with time zone,
    import_size bigint DEFAULT 0 NOT NULL,
    source_account_id text,
    target_account_id text,
    encryption_public_key bytea,
    encrypted_private_key bytea,
    private_key_salt bytea,
    private_key_kdf_time integer,
    private_key_kdf_memory_kib integer,
    private_key_kdf_threads integer,
    CONSTRAINT backup_jobs_catalog_copy_omitted_check CHECK ((catalog_copy_omitted >= 0)),
    CONSTRAINT backup_jobs_catalog_copy_sequence_check CHECK ((catalog_copy_sequence >= 0)),
    CONSTRAINT backup_jobs_deduplicated_bytes_check CHECK ((deduplicated_bytes >= 0)),
    CONSTRAINT backup_jobs_deletion_state_check CHECK ((deletion_state = ANY (ARRAY['ACTIVE'::text, 'REQUESTED'::text, 'DELETING'::text, 'DELETED'::text]))),
    CONSTRAINT backup_jobs_failed_files_check CHECK ((failed_files >= 0)),
    CONSTRAINT backup_jobs_format_version_check CHECK ((format_version >= 1)),
    CONSTRAINT backup_jobs_import_size_check CHECK ((import_size >= 0)),
    CONSTRAINT backup_jobs_private_key_kdf_memory_kib_check CHECK ((private_key_kdf_memory_kib > 0)),
    CONSTRAINT backup_jobs_private_key_kdf_threads_check CHECK (((private_key_kdf_threads >= 1) AND (private_key_kdf_threads <= 255))),
    CONSTRAINT backup_jobs_private_key_kdf_time_check CHECK ((private_key_kdf_time > 0)),
    CONSTRAINT backup_jobs_processed_bytes_check CHECK ((processed_bytes >= 0)),
    CONSTRAINT backup_jobs_processed_files_check CHECK ((processed_files >= 0)),
    CONSTRAINT backup_jobs_retention_count_check CHECK ((retention_count >= 1)),
    CONSTRAINT backup_jobs_run_generation_check CHECK ((run_generation >= 0)),
    CONSTRAINT backup_jobs_status_check CHECK ((status = ANY (ARRAY['IDLE'::text, 'QUEUED'::text, 'SCANNING'::text, 'RUNNING'::text, 'VERIFYING'::text, 'PAUSED'::text, 'FAILED'::text, 'DELETING'::text, 'IMPORTING'::text, 'IMPORTED'::text, 'IMPORT_FAILED'::text]))),
    CONSTRAINT backup_jobs_threads_check CHECK (((threads >= 1) AND (threads <= 16))),
    CONSTRAINT backup_jobs_total_bytes_check CHECK ((total_bytes >= 0)),
    CONSTRAINT backup_jobs_total_files_check CHECK ((total_files >= 0)),
    CONSTRAINT chk_backup_jobs_encryption_keys CHECK ((num_nonnulls(encryption_public_key, encrypted_private_key, private_key_salt, private_key_kdf_time, private_key_kdf_memory_kib, private_key_kdf_threads) =
CASE
    WHEN (format_version = 1) THEN 0
    ELSE 6
END))
);
CREATE SEQUENCE public.backup_jobs_lock_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE public.backup_jobs_lock_id_seq OWNED BY public.backup_jobs.lock_id;
CREATE TABLE public.backup_maintenance (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    backup_job_id uuid NOT NULL,
    kind text NOT NULL,
    state text DEFAULT 'PENDING'::text NOT NULL,
    byte_budget bigint,
    claim_deadline timestamp with time zone,
    cursor jsonb DEFAULT '{}'::jsonb NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_retry_at timestamp with time zone,
    error_code text,
    verify_mode text,
    processed_bytes bigint DEFAULT 0 NOT NULL,
    total_packs integer DEFAULT 0 NOT NULL,
    checked_packs integer DEFAULT 0 NOT NULL,
    missing_packs integer DEFAULT 0 NOT NULL,
    damaged_packs integer DEFAULT 0 NOT NULL,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    coordinator_generation integer DEFAULT 0 NOT NULL,
    coordinator_lease_until timestamp with time zone,
    worker_hash text,
    CONSTRAINT backup_maintenance_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT backup_maintenance_byte_budget_check CHECK (((byte_budget IS NULL) OR (byte_budget > 0))),
    CONSTRAINT backup_maintenance_checked_packs_check CHECK ((checked_packs >= 0)),
    CONSTRAINT backup_maintenance_damaged_packs_check CHECK ((damaged_packs >= 0)),
    CONSTRAINT backup_maintenance_kind_check CHECK ((kind = ANY (ARRAY['RETENTION'::text, 'COMPACTION'::text, 'DELETE_REPOSITORY'::text, 'VERIFY'::text, 'IMPORT'::text]))),
    CONSTRAINT backup_maintenance_missing_packs_check CHECK ((missing_packs >= 0)),
    CONSTRAINT backup_maintenance_processed_bytes_check CHECK ((processed_bytes >= 0)),
    CONSTRAINT backup_maintenance_state_check CHECK ((state = ANY (ARRAY['PENDING'::text, 'RUNNING'::text, 'RETRY_WAIT'::text, 'CANCELLING'::text, 'CANCELLED'::text, 'COMPLETED'::text, 'FAILED'::text]))),
    CONSTRAINT backup_maintenance_total_packs_check CHECK ((total_packs >= 0)),
    CONSTRAINT backup_maintenance_verify_mode_check CHECK (((verify_mode IS NULL) OR (verify_mode = ANY (ARRAY['METADATA'::text, 'BUDGETED'::text, 'FULL'::text])))),
    CONSTRAINT chk_backup_maintenance_verify_mode CHECK ((((kind = 'VERIFY'::text) AND (((verify_mode = ANY (ARRAY['METADATA'::text, 'FULL'::text])) AND (byte_budget IS NULL)) OR ((verify_mode = 'BUDGETED'::text) AND ((byte_budget >= 67108864) AND (byte_budget <= '1099511627776'::bigint))))) OR ((kind <> 'VERIFY'::text) AND (verify_mode IS NULL))))
);
CREATE TABLE public.backup_packs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    backup_job_id uuid NOT NULL,
    remote_rel_path text NOT NULL,
    sha256 bytea NOT NULL,
    size_bytes bigint NOT NULL,
    state text DEFAULT 'UPLOADING'::text NOT NULL,
    generation integer DEFAULT 0 NOT NULL,
    last_checked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT backup_packs_generation_check CHECK ((generation >= 0)),
    CONSTRAINT backup_packs_sha256_check CHECK ((octet_length(sha256) = 32)),
    CONSTRAINT backup_packs_size_bytes_check CHECK ((size_bytes >= 0)),
    CONSTRAINT backup_packs_state_check CHECK ((state = ANY (ARRAY['UPLOADING'::text, 'READY'::text, 'REPLACING'::text, 'DELETE_PENDING'::text, 'DELETED'::text, 'DAMAGED'::text])))
);
CREATE TABLE public.backup_runs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    backup_job_id uuid NOT NULL,
    generation integer NOT NULL,
    trigger text NOT NULL,
    scheduled_local_key text,
    state text DEFAULT 'QUEUED'::text NOT NULL,
    total_files integer DEFAULT 0 NOT NULL,
    total_bytes bigint DEFAULT 0 NOT NULL,
    processed_files integer DEFAULT 0 NOT NULL,
    processed_bytes bigint DEFAULT 0 NOT NULL,
    deduplicated_bytes bigint DEFAULT 0 NOT NULL,
    failed_files integer DEFAULT 0 NOT NULL,
    error_code text,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    format_checked boolean DEFAULT false NOT NULL,
    CONSTRAINT backup_runs_deduplicated_bytes_check CHECK ((deduplicated_bytes >= 0)),
    CONSTRAINT backup_runs_failed_files_check CHECK ((failed_files >= 0)),
    CONSTRAINT backup_runs_generation_check CHECK ((generation > 0)),
    CONSTRAINT backup_runs_processed_bytes_check CHECK ((processed_bytes >= 0)),
    CONSTRAINT backup_runs_processed_files_check CHECK ((processed_files >= 0)),
    CONSTRAINT backup_runs_state_check CHECK ((state = ANY (ARRAY['QUEUED'::text, 'SCANNING'::text, 'RUNNING'::text, 'VERIFYING'::text, 'COMPLETED'::text, 'PARTIAL'::text, 'FAILED'::text, 'CANCELLED'::text]))),
    CONSTRAINT backup_runs_total_bytes_check CHECK ((total_bytes >= 0)),
    CONSTRAINT backup_runs_total_files_check CHECK ((total_files >= 0)),
    CONSTRAINT backup_runs_trigger_check CHECK ((trigger = ANY (ARRAY['manual'::text, 'schedule'::text, 'catch_up'::text])))
);
CREATE TABLE public.backup_snapshot_item_blocks (
    backup_snapshot_item_id uuid NOT NULL,
    ordinal integer NOT NULL,
    backup_block_id uuid NOT NULL,
    CONSTRAINT backup_snapshot_item_blocks_ordinal_check CHECK ((ordinal >= 0))
);
CREATE TABLE public.backup_snapshot_items (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    backup_snapshot_id uuid NOT NULL,
    relative_path text NOT NULL,
    is_dir boolean NOT NULL,
    size_bytes bigint DEFAULT 0 NOT NULL,
    mtime timestamp with time zone,
    metadata jsonb,
    file_sha256 bytea,
    state text DEFAULT 'AVAILABLE'::text NOT NULL,
    error_code text,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT backup_snapshot_items_check CHECK (((is_dir AND (size_bytes = 0) AND (file_sha256 IS NULL)) OR ((NOT is_dir) AND (file_sha256 IS NOT NULL)))),
    CONSTRAINT backup_snapshot_items_file_sha256_check CHECK (((file_sha256 IS NULL) OR (octet_length(file_sha256) = 32))),
    CONSTRAINT backup_snapshot_items_size_bytes_check CHECK ((size_bytes >= 0)),
    CONSTRAINT backup_snapshot_items_state_check CHECK ((state = ANY (ARRAY['AVAILABLE'::text, 'UNSTABLE'::text, 'ERROR'::text])))
);
CREATE TABLE public.backup_snapshots (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    backup_job_id uuid NOT NULL,
    backup_run_id uuid NOT NULL,
    state text DEFAULT 'PUBLISHING'::text NOT NULL,
    selected_roots jsonb DEFAULT '[]'::jsonb NOT NULL,
    total_files integer DEFAULT 0 NOT NULL,
    total_dirs integer DEFAULT 0 NOT NULL,
    total_bytes bigint DEFAULT 0 NOT NULL,
    omitted_unstable_count integer DEFAULT 0 NOT NULL,
    omitted_error_count integer DEFAULT 0 NOT NULL,
    integrity_state text DEFAULT 'UNKNOWN'::text NOT NULL,
    expires_at timestamp with time zone,
    deletion_started_at timestamp with time zone,
    deleted_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT backup_snapshots_integrity_state_check CHECK ((integrity_state = ANY (ARRAY['UNKNOWN'::text, 'VALID'::text, 'DAMAGED'::text]))),
    CONSTRAINT backup_snapshots_omitted_error_count_check CHECK ((omitted_error_count >= 0)),
    CONSTRAINT backup_snapshots_omitted_unstable_count_check CHECK ((omitted_unstable_count >= 0)),
    CONSTRAINT backup_snapshots_state_check CHECK ((state = ANY (ARRAY['PUBLISHING'::text, 'READY'::text, 'PARTIAL'::text, 'EXPIRED'::text, 'DELETING'::text, 'DAMAGED'::text]))),
    CONSTRAINT backup_snapshots_total_bytes_check CHECK ((total_bytes >= 0)),
    CONSTRAINT backup_snapshots_total_dirs_check CHECK ((total_dirs >= 0)),
    CONSTRAINT backup_snapshots_total_files_check CHECK ((total_files >= 0))
);
CREATE TABLE public.backup_verify_targets (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    backup_maintenance_id uuid NOT NULL,
    backup_pack_id uuid,
    pack_remote_path text NOT NULL,
    pack_sha256 bytea NOT NULL,
    pack_size_bytes bigint NOT NULL,
    state text DEFAULT 'PENDING'::text NOT NULL,
    bytes_read bigint DEFAULT 0 NOT NULL,
    error_code text,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    claim_epoch bigint DEFAULT 0 NOT NULL,
    claim_deadline timestamp with time zone,
    worker_hash text,
    cursor jsonb DEFAULT '{}'::jsonb NOT NULL,
    CONSTRAINT backup_verify_targets_bytes_read_check CHECK ((bytes_read >= 0)),
    CONSTRAINT backup_verify_targets_pack_sha256_check CHECK ((octet_length(pack_sha256) = 32)),
    CONSTRAINT backup_verify_targets_pack_size_bytes_check CHECK ((pack_size_bytes > 0)),
    CONSTRAINT backup_verify_targets_state_check CHECK ((state = ANY (ARRAY['PENDING'::text, 'RUNNING'::text, 'COMPLETED'::text, 'MISSING'::text, 'DAMAGED'::text, 'FAILED'::text, 'CANCELLED'::text])))
);
CREATE TABLE public.connection_profiles (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    name character varying(255) NOT NULL,
    provider character varying(64) NOT NULL,
    url character varying(512) DEFAULT ''::character varying NOT NULL,
    username character varying(255) DEFAULT ''::character varying NOT NULL,
    password_encrypted text DEFAULT ''::text NOT NULL,
    refresh_token_encrypted text DEFAULT ''::text NOT NULL,
    token_expires_at timestamp with time zone,
    oauth_user character varying(255) DEFAULT ''::character varying NOT NULL,
    oauth_scopes text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    mega_session_id_encrypted text,
    mega_master_key_encrypted text
);
CREATE TABLE public.email_change_tokens (
    token_hash character varying(64) NOT NULL,
    user_id uuid NOT NULL,
    new_email character varying(255) NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    used boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    new_token_hash text,
    current_confirmed boolean DEFAULT false NOT NULL,
    new_confirmed boolean DEFAULT false NOT NULL
);
CREATE TABLE public.indexing_errors (
    id bigint NOT NULL,
    migration_id uuid NOT NULL,
    resource_type character varying(32) DEFAULT 'files'::character varying NOT NULL,
    path text NOT NULL,
    error_message text DEFAULT ''::text NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP
);
CREATE SEQUENCE public.indexing_errors_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE public.indexing_errors_id_seq OWNED BY public.indexing_errors.id;
CREATE TABLE public.instance_oauth_providers (
    provider character varying(32) NOT NULL,
    client_id text NOT NULL,
    client_secret_encrypted text NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE public.instance_smtp_settings (
    id smallint DEFAULT 1 NOT NULL,
    smtp_host character varying(255) NOT NULL,
    smtp_port integer DEFAULT 587 NOT NULL,
    smtp_username character varying(255) DEFAULT ''::character varying NOT NULL,
    smtp_password_encrypted text DEFAULT ''::text NOT NULL,
    smtp_from_email character varying(255) DEFAULT ''::character varying NOT NULL,
    smtp_from_name character varying(255) DEFAULT ''::character varying NOT NULL,
    smtp_encryption character varying(16) DEFAULT 'tls'::character varying NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT instance_smtp_settings_id_check CHECK ((id = 1)),
    CONSTRAINT instance_smtp_settings_smtp_encryption_check CHECK (((smtp_encryption)::text = ANY ((ARRAY['tls'::character varying, 'starttls'::character varying])::text[])))
);
CREATE TABLE public.migration_path_reservations (
    migration_id uuid NOT NULL,
    path_hash bytea NOT NULL,
    task_id uuid NOT NULL,
    CONSTRAINT migration_path_reservations_path_hash_check CHECK ((octet_length(path_hash) = 32))
);
CREATE TABLE public.migrations (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid,
    source_url character varying(512) DEFAULT ''::character varying,
    source_username character varying(255) DEFAULT ''::character varying,
    source_password_encrypted text DEFAULT ''::text,
    source_provider character varying(64) DEFAULT 'nextcloud'::character varying NOT NULL,
    target_url character varying(512),
    target_username character varying(255),
    target_password_encrypted text,
    target_provider character varying(64) DEFAULT 'nextcloud'::character varying NOT NULL,
    target_dir character varying(512) DEFAULT '/'::character varying NOT NULL,
    status character varying(32) DEFAULT 'PENDING'::character varying NOT NULL,
    conflict_strategy character varying(32) DEFAULT 'SKIP'::character varying NOT NULL,
    total_files integer DEFAULT 0 NOT NULL,
    total_bytes bigint DEFAULT 0 NOT NULL,
    processed_files integer DEFAULT 0 NOT NULL,
    processed_bytes bigint DEFAULT 0 NOT NULL,
    live_bytes bigint DEFAULT 0 NOT NULL,
    skipped_files integer DEFAULT 0 NOT NULL,
    failed_files integer DEFAULT 0 NOT NULL,
    threads integer DEFAULT 8 NOT NULL,
    bandwidth_limit_mbps integer DEFAULT 0 NOT NULL,
    indexing_lease_until timestamp with time zone,
    email_sent boolean DEFAULT false NOT NULL,
    error_message text,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    source_refresh_token_encrypted text,
    source_token_expires_at timestamp with time zone,
    target_refresh_token_encrypted text,
    target_token_expires_at timestamp with time zone,
    source_mega_session_id_encrypted text,
    source_mega_master_key_encrypted text,
    target_mega_session_id_encrypted text,
    target_mega_master_key_encrypted text,
    picker_session_id text,
    selected_paths jsonb,
    selected_calendars jsonb,
    selected_contacts jsonb,
    verification_generation integer DEFAULT 0 NOT NULL,
    verification_lease_until timestamp with time zone,
    verified_files integer DEFAULT 0 NOT NULL,
    failed_retry_done boolean DEFAULT false NOT NULL,
    discovery_complete boolean DEFAULT false NOT NULL,
    discovery_generation bigint DEFAULT 1 NOT NULL,
    source_profile_id uuid,
    target_profile_id uuid,
    notification_generation integer DEFAULT 0 NOT NULL,
    CONSTRAINT chk_migrations_conflict_strategy CHECK (((conflict_strategy)::text = ANY ((ARRAY['SKIP'::character varying, 'OVERWRITE'::character varying, 'RENAME'::character varying])::text[])))
);
CREATE TABLE public.notification_channels (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    type text NOT NULL,
    enabled boolean DEFAULT false NOT NULL,
    config_encrypted text NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT notification_channels_type_check CHECK ((type = ANY (ARRAY['email'::text, 'gotify'::text, 'ntfy'::text, 'telegram'::text, 'discord'::text])))
);
CREATE TABLE public.notification_deliveries (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    event_id uuid NOT NULL,
    channel_type text NOT NULL,
    config_encrypted text NOT NULL,
    state text DEFAULT 'PENDING'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    next_retry_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    last_error_code text,
    sent_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT notification_deliveries_channel_type_check CHECK ((channel_type = ANY (ARRAY['email'::text, 'gotify'::text, 'ntfy'::text, 'telegram'::text, 'discord'::text]))),
    CONSTRAINT notification_deliveries_state_check CHECK ((state = ANY (ARRAY['PENDING'::text, 'RUNNING'::text, 'SENT'::text, 'FAILED'::text])))
);
CREATE TABLE public.notification_events (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    kind text NOT NULL,
    migration_id uuid,
    run_generation integer DEFAULT 0 NOT NULL,
    sync_job_id uuid,
    run_at timestamp with time zone NOT NULL,
    payload jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    restore_run_id uuid,
    backup_run_id uuid,
    CONSTRAINT chk_notification_events_kind CHECK ((kind = ANY (ARRAY['migration'::text, 'sync'::text, 'restore'::text, 'backup'::text]))),
    CONSTRAINT chk_notification_events_parent CHECK (((num_nonnulls(migration_id, sync_job_id, restore_run_id, backup_run_id) = 1) AND (((kind = 'migration'::text) AND (migration_id IS NOT NULL)) OR ((kind = 'sync'::text) AND (sync_job_id IS NOT NULL)) OR ((kind = 'restore'::text) AND (restore_run_id IS NOT NULL)) OR ((kind = 'backup'::text) AND (backup_run_id IS NOT NULL)))))
);
CREATE TABLE public.oauth_token_rotations (
    user_id uuid NOT NULL,
    provider text NOT NULL,
    token_hash text NOT NULL,
    rotated_token_hash text NOT NULL,
    rotated_refresh_token_encrypted text NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);
CREATE TABLE public.password_reset_tokens (
    token_hash character varying(64) NOT NULL,
    user_id uuid NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    used boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE public.refresh_tokens (
    token_hash character varying(64) NOT NULL,
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    user_agent text DEFAULT ''::text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE public.restore_item_blocks (
    restore_item_id uuid NOT NULL,
    ordinal integer NOT NULL,
    pack_remote_path text NOT NULL,
    pack_sha256 bytea NOT NULL,
    pack_size_bytes bigint NOT NULL,
    payload_offset bigint NOT NULL,
    payload_length integer NOT NULL,
    block_sha256 bytea NOT NULL,
    plaintext_size integer NOT NULL,
    pack_block_id bytea,
    data_key_id uuid,
    CONSTRAINT chk_restore_item_blocks_encryption CHECK (((pack_block_id IS NULL) = (data_key_id IS NULL))),
    CONSTRAINT chk_restore_item_blocks_payload_length CHECK (((payload_length >= 1) AND (payload_length <= 4194332))),
    CONSTRAINT restore_item_blocks_block_sha256_check CHECK ((octet_length(block_sha256) = 32)),
    CONSTRAINT restore_item_blocks_ordinal_check CHECK ((ordinal >= 0)),
    CONSTRAINT restore_item_blocks_pack_block_id_check CHECK ((octet_length(pack_block_id) = 16)),
    CONSTRAINT restore_item_blocks_pack_sha256_check CHECK ((octet_length(pack_sha256) = 32)),
    CONSTRAINT restore_item_blocks_pack_size_bytes_check CHECK ((pack_size_bytes > 0)),
    CONSTRAINT restore_item_blocks_payload_offset_check CHECK ((payload_offset >= 0)),
    CONSTRAINT restore_item_blocks_plaintext_size_check CHECK (((plaintext_size >= 1) AND (plaintext_size <= 4194304)))
);
CREATE TABLE public.restore_items (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    restore_run_id uuid NOT NULL,
    parent_item_id uuid,
    snapshot_relative_path text NOT NULL,
    is_dir boolean NOT NULL,
    size_bytes bigint DEFAULT 0 NOT NULL,
    file_sha256 bytea,
    source_mtime timestamp with time zone,
    source_metadata jsonb,
    target_path text NOT NULL,
    resolved_target_path text,
    status text DEFAULT 'PENDING'::text NOT NULL,
    verification_kind text,
    outcome_code text,
    attempts integer DEFAULT 0 NOT NULL,
    next_retry_at timestamp with time zone,
    error_code text,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    claim_epoch bigint DEFAULT 0 NOT NULL,
    worker_hash text,
    claim_deadline timestamp with time zone,
    CONSTRAINT restore_items_attempts_check CHECK ((attempts >= 0)),
    CONSTRAINT restore_items_file_sha256_check CHECK (((file_sha256 IS NULL) OR (octet_length(file_sha256) = 32))),
    CONSTRAINT restore_items_size_bytes_check CHECK ((size_bytes >= 0)),
    CONSTRAINT restore_items_status_check CHECK ((status = ANY (ARRAY['PENDING'::text, 'RUNNING'::text, 'COMPLETED'::text, 'SKIPPED'::text, 'WARNING'::text, 'FAILED'::text, 'CANCELLED'::text]))),
    CONSTRAINT restore_items_verification_kind_check CHECK (((verification_kind IS NULL) OR (verification_kind = ANY (ARRAY['HASH_VERIFIED'::text, 'SIZE_VERIFIED'::text]))))
);
CREATE TABLE public.restore_jobs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    backup_job_id uuid,
    backup_snapshot_id uuid,
    source_backup_ref uuid NOT NULL,
    source_snapshot_ref uuid NOT NULL,
    target_profile_id uuid,
    selected_paths jsonb DEFAULT '[]'::jsonb NOT NULL,
    target_provider text NOT NULL,
    target_root text NOT NULL,
    conflict_strategy text NOT NULL,
    threads integer DEFAULT 8 NOT NULL,
    bandwidth_mbps integer DEFAULT 0 NOT NULL,
    config_fingerprint bytea NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    target_url text DEFAULT ''::text NOT NULL,
    target_username text DEFAULT ''::text NOT NULL,
    target_connection_identity text DEFAULT ''::text NOT NULL,
    CONSTRAINT restore_jobs_bandwidth_mbps_check CHECK (((bandwidth_mbps >= 0) AND (bandwidth_mbps <= 1000))),
    CONSTRAINT restore_jobs_config_fingerprint_check CHECK ((octet_length(config_fingerprint) = 32)),
    CONSTRAINT restore_jobs_conflict_strategy_check CHECK ((conflict_strategy = ANY (ARRAY['SKIP'::text, 'OVERWRITE'::text, 'RENAME'::text]))),
    CONSTRAINT restore_jobs_threads_check CHECK (((threads >= 1) AND (threads <= 16)))
);
CREATE TABLE public.restore_pack_pins (
    restore_run_id uuid NOT NULL,
    backup_pack_id uuid NOT NULL
);
CREATE TABLE public.restore_path_reservations (
    restore_run_id uuid NOT NULL,
    canonical_path text NOT NULL,
    restore_item_id uuid NOT NULL
);
CREATE TABLE public.restore_previews (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    backup_job_id uuid NOT NULL,
    backup_snapshot_id uuid NOT NULL,
    target_profile_id uuid,
    selected_paths jsonb DEFAULT '[]'::jsonb NOT NULL,
    target_provider text NOT NULL,
    target_root text NOT NULL,
    conflict_strategy text DEFAULT 'RENAME'::text NOT NULL,
    threads integer DEFAULT 8 NOT NULL,
    bandwidth_mbps integer DEFAULT 0 NOT NULL,
    config_fingerprint bytea NOT NULL,
    status text DEFAULT 'QUEUED'::text NOT NULL,
    total_files integer DEFAULT 0 NOT NULL,
    total_bytes bigint DEFAULT 0 NOT NULL,
    error_code text,
    ready_at timestamp with time zone,
    expires_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    retry_restore_job_id uuid,
    target_url text DEFAULT ''::text NOT NULL,
    target_username text DEFAULT ''::text NOT NULL,
    target_password_encrypted text,
    target_refresh_token_encrypted text,
    target_token_expires_at timestamp with time zone,
    target_mega_session_id_encrypted text,
    target_mega_master_key_encrypted text,
    target_connection_identity text DEFAULT ''::text NOT NULL,
    total_directories integer DEFAULT 0 NOT NULL,
    existing_file_conflicts integer DEFAULT 0 NOT NULL,
    mergeable_directories integer DEFAULT 0 NOT NULL,
    type_conflicts integer DEFAULT 0 NOT NULL,
    unavailable_items integer DEFAULT 0 NOT NULL,
    expected_skips integer DEFAULT 0 NOT NULL,
    expected_renames integer DEFAULT 0 NOT NULL,
    metadata_warnings integer DEFAULT 0 NOT NULL,
    conflict_examples jsonb DEFAULT '[]'::jsonb NOT NULL,
    coordinator_generation integer DEFAULT 0 NOT NULL,
    coordinator_lease_until timestamp with time zone,
    worker_hash text,
    CONSTRAINT restore_previews_bandwidth_mbps_check CHECK (((bandwidth_mbps >= 0) AND (bandwidth_mbps <= 1000))),
    CONSTRAINT restore_previews_config_fingerprint_check CHECK ((octet_length(config_fingerprint) = 32)),
    CONSTRAINT restore_previews_conflict_strategy_check CHECK ((conflict_strategy = ANY (ARRAY['SKIP'::text, 'OVERWRITE'::text, 'RENAME'::text]))),
    CONSTRAINT restore_previews_status_check CHECK ((status = ANY (ARRAY['QUEUED'::text, 'RUNNING'::text, 'READY'::text, 'FAILED'::text, 'EXPIRED'::text, 'CONSUMED'::text, 'CANCELLED'::text]))),
    CONSTRAINT restore_previews_threads_check CHECK (((threads >= 1) AND (threads <= 16))),
    CONSTRAINT restore_previews_total_bytes_check CHECK ((total_bytes >= 0)),
    CONSTRAINT restore_previews_total_files_check CHECK ((total_files >= 0))
);
CREATE TABLE public.restore_runs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    restore_job_id uuid NOT NULL,
    generation integer NOT NULL,
    status text DEFAULT 'QUEUED'::text NOT NULL,
    total_files integer DEFAULT 0 NOT NULL,
    total_bytes bigint DEFAULT 0 NOT NULL,
    processed_files integer DEFAULT 0 NOT NULL,
    processed_bytes bigint DEFAULT 0 NOT NULL,
    failed_files integer DEFAULT 0 NOT NULL,
    error_code text,
    started_at timestamp with time zone,
    finished_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    data_keys_encrypted jsonb,
    threads integer DEFAULT 8 NOT NULL,
    bandwidth_mbps integer DEFAULT 0 NOT NULL,
    target_password_encrypted text,
    target_refresh_token_encrypted text,
    target_token_expires_at timestamp with time zone,
    target_mega_session_id_encrypted text,
    target_mega_master_key_encrypted text,
    coordinator_generation integer DEFAULT 0 NOT NULL,
    coordinator_lease_until timestamp with time zone,
    worker_hash text,
    CONSTRAINT restore_runs_failed_files_check CHECK ((failed_files >= 0)),
    CONSTRAINT restore_runs_generation_check CHECK ((generation > 0)),
    CONSTRAINT restore_runs_processed_bytes_check CHECK ((processed_bytes >= 0)),
    CONSTRAINT restore_runs_processed_files_check CHECK ((processed_files >= 0)),
    CONSTRAINT restore_runs_status_check CHECK ((status = ANY (ARRAY['QUEUED'::text, 'PLANNING'::text, 'RUNNING'::text, 'VERIFYING'::text, 'CANCELLING'::text, 'COMPLETED'::text, 'PARTIAL'::text, 'FAILED'::text, 'CANCELLED'::text]))),
    CONSTRAINT restore_runs_total_bytes_check CHECK ((total_bytes >= 0)),
    CONSTRAINT restore_runs_total_files_check CHECK ((total_files >= 0))
);
CREATE TABLE public.schedules (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    task_type character varying(32) DEFAULT 'migration'::character varying NOT NULL,
    task_id uuid NOT NULL,
    cron_expression character varying(64),
    run_at timestamp with time zone,
    next_run_at timestamp with time zone,
    is_active boolean DEFAULT true NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chk_schedules_task_type CHECK (((task_type)::text = ANY ((ARRAY['migration'::character varying, 'sync'::character varying, 'backup'::character varying])::text[])))
);
CREATE TABLE public.settings (
    key character varying(128) NOT NULL,
    value text DEFAULT ''::text NOT NULL,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE public.sync_jobs (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    user_id uuid NOT NULL,
    source_profile_id uuid,
    target_profile_id uuid,
    source_url text NOT NULL,
    source_username text NOT NULL,
    source_password_encrypted text NOT NULL,
    source_refresh_token_encrypted text,
    source_token_expires_at timestamp with time zone,
    target_url text NOT NULL,
    target_username text NOT NULL,
    target_password_encrypted text NOT NULL,
    target_refresh_token_encrypted text,
    target_token_expires_at timestamp with time zone,
    source_provider text DEFAULT 'nextcloud'::text NOT NULL,
    target_provider text DEFAULT 'nextcloud'::text NOT NULL,
    direction text DEFAULT 'one_way'::text NOT NULL,
    conflict_strategy text DEFAULT 'OVERWRITE'::text NOT NULL,
    delete_propagation boolean DEFAULT false NOT NULL,
    interval_minutes integer DEFAULT 15 NOT NULL,
    threads integer DEFAULT 8 NOT NULL,
    bandwidth_limit_mbps integer DEFAULT 0 NOT NULL,
    status text DEFAULT 'IDLE'::text NOT NULL,
    run_generation integer DEFAULT 0 NOT NULL,
    verification_generation integer DEFAULT 0 NOT NULL,
    verification_lease_until timestamp with time zone,
    target_dir text DEFAULT '/'::text NOT NULL,
    selected_paths jsonb,
    last_run_at timestamp with time zone,
    last_run_status text,
    error_message text,
    total_files integer DEFAULT 0 NOT NULL,
    total_bytes bigint DEFAULT 0 NOT NULL,
    processed_files integer DEFAULT 0 NOT NULL,
    processed_bytes bigint DEFAULT 0 NOT NULL,
    live_bytes bigint DEFAULT 0 NOT NULL,
    verified_files integer DEFAULT 0 NOT NULL,
    changed_files integer DEFAULT 0 NOT NULL,
    deleted_files integer DEFAULT 0 NOT NULL,
    failed_files integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    source_mega_session_id_encrypted text,
    source_mega_master_key_encrypted text,
    target_mega_session_id_encrypted text,
    target_mega_master_key_encrypted text,
    CONSTRAINT sync_jobs_conflict_strategy_check CHECK ((conflict_strategy = ANY (ARRAY['OVERWRITE'::text, 'SKIP'::text, 'RENAME'::text]))),
    CONSTRAINT sync_jobs_direction_check CHECK ((direction = ANY (ARRAY['one_way'::text, 'two_way'::text])))
);
CREATE TABLE public.sync_state (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    sync_job_id uuid NOT NULL,
    side text NOT NULL,
    rel_path text NOT NULL,
    size bigint DEFAULT 0 NOT NULL,
    mtime timestamp with time zone,
    source_hash text,
    target_hash text,
    etag text,
    target_path text,
    CONSTRAINT sync_state_side_check CHECK ((side = ANY (ARRAY['source'::text, 'target'::text])))
);
CREATE TABLE public.tasks (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    migration_id uuid,
    file_path text NOT NULL,
    resolved_target_path text,
    file_size bigint DEFAULT 0 NOT NULL,
    source_hash text,
    target_hash text,
    status character varying(32) DEFAULT 'PENDING'::character varying NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    error_message text,
    next_retry_at timestamp with time zone,
    worker_hash character varying(64),
    prerequisite_task_id uuid,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    resource_type character varying(32) DEFAULT 'files'::character varying NOT NULL,
    metadata jsonb,
    sync_job_id uuid,
    checksum_verified boolean DEFAULT false NOT NULL,
    claim_epoch bigint DEFAULT 0 NOT NULL,
    pass_generation integer DEFAULT 0 NOT NULL,
    CONSTRAINT chk_task_job_type CHECK ((((migration_id IS NOT NULL) AND (sync_job_id IS NULL)) OR ((migration_id IS NULL) AND (sync_job_id IS NOT NULL))))
);
CREATE TABLE public.users (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    email character varying(255) NOT NULL,
    password_hash character varying(255) NOT NULL,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP,
    display_name character varying(255) DEFAULT ''::character varying NOT NULL,
    language character varying(8) DEFAULT 'en'::character varying NOT NULL,
    role character varying(32) DEFAULT 'USER'::character varying NOT NULL,
    active boolean DEFAULT true NOT NULL,
    must_change_password boolean DEFAULT false NOT NULL,
    avatar bytea,
    avatar_mime character varying(64),
    totp_enabled boolean DEFAULT false NOT NULL,
    totp_secret_enc text,
    totp_backup_codes jsonb,
    totp_failed_attempts integer DEFAULT 0 NOT NULL,
    totp_locked_until timestamp with time zone,
    totp_last_used_step bigint DEFAULT 0 NOT NULL,
    token_version bigint DEFAULT 0 NOT NULL,
    login_failed_attempts integer DEFAULT 0 NOT NULL,
    login_locked_until timestamp with time zone,
    last_login_at timestamp with time zone
);
ALTER TABLE ONLY public.audit_log ALTER COLUMN id SET DEFAULT nextval('public.audit_log_id_seq'::regclass);
ALTER TABLE ONLY public.backup_jobs ALTER COLUMN lock_id SET DEFAULT nextval('public.backup_jobs_lock_id_seq'::regclass);
ALTER TABLE ONLY public.indexing_errors ALTER COLUMN id SET DEFAULT nextval('public.indexing_errors_id_seq'::regclass);
ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.backup_blocks
    ADD CONSTRAINT backup_blocks_backup_job_id_id_key UNIQUE (backup_job_id, id);
ALTER TABLE ONLY public.backup_blocks
    ADD CONSTRAINT backup_blocks_backup_job_id_sha256_key UNIQUE (backup_job_id, sha256);
ALTER TABLE ONLY public.backup_blocks
    ADD CONSTRAINT backup_blocks_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.backup_data_keys
    ADD CONSTRAINT backup_data_keys_backup_job_id_id_key UNIQUE (backup_job_id, id);
ALTER TABLE ONLY public.backup_jobs
    ADD CONSTRAINT backup_jobs_lock_id_key UNIQUE (lock_id);
ALTER TABLE ONLY public.backup_jobs
    ADD CONSTRAINT backup_jobs_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.backup_maintenance
    ADD CONSTRAINT backup_maintenance_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.backup_packs
    ADD CONSTRAINT backup_packs_backup_job_id_id_key UNIQUE (backup_job_id, id);
ALTER TABLE ONLY public.backup_packs
    ADD CONSTRAINT backup_packs_backup_job_id_remote_rel_path_key UNIQUE (backup_job_id, remote_rel_path);
ALTER TABLE ONLY public.backup_packs
    ADD CONSTRAINT backup_packs_backup_job_id_sha256_key UNIQUE (backup_job_id, sha256);
ALTER TABLE ONLY public.backup_packs
    ADD CONSTRAINT backup_packs_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.backup_runs
    ADD CONSTRAINT backup_runs_backup_job_id_generation_key UNIQUE (backup_job_id, generation);
ALTER TABLE ONLY public.backup_runs
    ADD CONSTRAINT backup_runs_backup_job_id_id_key UNIQUE (backup_job_id, id);
ALTER TABLE ONLY public.backup_runs
    ADD CONSTRAINT backup_runs_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.backup_snapshot_item_blocks
    ADD CONSTRAINT backup_snapshot_item_blocks_pkey PRIMARY KEY (backup_snapshot_item_id, ordinal);
ALTER TABLE ONLY public.backup_snapshot_items
    ADD CONSTRAINT backup_snapshot_items_backup_snapshot_id_relative_path_key UNIQUE (backup_snapshot_id, relative_path);
ALTER TABLE ONLY public.backup_snapshot_items
    ADD CONSTRAINT backup_snapshot_items_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.backup_snapshots
    ADD CONSTRAINT backup_snapshots_backup_job_id_backup_run_id_key UNIQUE (backup_job_id, backup_run_id);
ALTER TABLE ONLY public.backup_snapshots
    ADD CONSTRAINT backup_snapshots_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.backup_verify_targets
    ADD CONSTRAINT backup_verify_targets_backup_maintenance_id_pack_remote_pat_key UNIQUE (backup_maintenance_id, pack_remote_path);
ALTER TABLE ONLY public.backup_verify_targets
    ADD CONSTRAINT backup_verify_targets_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.connection_profiles
    ADD CONSTRAINT connection_profiles_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.connection_profiles
    ADD CONSTRAINT connection_profiles_user_id_name_key UNIQUE (user_id, name);
ALTER TABLE ONLY public.email_change_tokens
    ADD CONSTRAINT email_change_tokens_pkey PRIMARY KEY (token_hash);
ALTER TABLE ONLY public.indexing_errors
    ADD CONSTRAINT indexing_errors_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.instance_oauth_providers
    ADD CONSTRAINT instance_oauth_providers_pkey PRIMARY KEY (provider);
ALTER TABLE ONLY public.instance_smtp_settings
    ADD CONSTRAINT instance_smtp_settings_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.migration_path_reservations
    ADD CONSTRAINT migration_path_reservations_pkey PRIMARY KEY (migration_id, path_hash);
ALTER TABLE ONLY public.migrations
    ADD CONSTRAINT migrations_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.notification_channels
    ADD CONSTRAINT notification_channels_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.notification_channels
    ADD CONSTRAINT notification_channels_user_id_type_key UNIQUE (user_id, type);
ALTER TABLE ONLY public.notification_deliveries
    ADD CONSTRAINT notification_deliveries_event_id_channel_type_key UNIQUE (event_id, channel_type);
ALTER TABLE ONLY public.notification_deliveries
    ADD CONSTRAINT notification_deliveries_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.notification_events
    ADD CONSTRAINT notification_events_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.notification_events
    ADD CONSTRAINT notification_events_sync_job_id_run_at_key UNIQUE (sync_job_id, run_at);
ALTER TABLE ONLY public.oauth_token_rotations
    ADD CONSTRAINT oauth_token_rotations_pkey PRIMARY KEY (user_id, provider, token_hash);
ALTER TABLE ONLY public.password_reset_tokens
    ADD CONSTRAINT password_reset_tokens_pkey PRIMARY KEY (token_hash);
ALTER TABLE ONLY public.refresh_tokens
    ADD CONSTRAINT refresh_tokens_pkey PRIMARY KEY (token_hash);
ALTER TABLE ONLY public.restore_item_blocks
    ADD CONSTRAINT restore_item_blocks_pkey PRIMARY KEY (restore_item_id, ordinal);
ALTER TABLE ONLY public.restore_items
    ADD CONSTRAINT restore_items_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.restore_items
    ADD CONSTRAINT restore_items_restore_run_id_id_key UNIQUE (restore_run_id, id);
ALTER TABLE ONLY public.restore_items
    ADD CONSTRAINT restore_items_restore_run_id_snapshot_relative_path_key UNIQUE (restore_run_id, snapshot_relative_path);
ALTER TABLE ONLY public.restore_items
    ADD CONSTRAINT restore_items_run_id_uniq UNIQUE (restore_run_id, id);
ALTER TABLE ONLY public.restore_jobs
    ADD CONSTRAINT restore_jobs_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.restore_pack_pins
    ADD CONSTRAINT restore_pack_pins_pkey PRIMARY KEY (restore_run_id, backup_pack_id);
ALTER TABLE ONLY public.restore_path_reservations
    ADD CONSTRAINT restore_path_reservations_pkey PRIMARY KEY (restore_run_id, canonical_path);
ALTER TABLE ONLY public.restore_path_reservations
    ADD CONSTRAINT restore_path_reservations_restore_run_id_restore_item_id_key UNIQUE (restore_run_id, restore_item_id);
ALTER TABLE ONLY public.restore_previews
    ADD CONSTRAINT restore_previews_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.restore_runs
    ADD CONSTRAINT restore_runs_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.restore_runs
    ADD CONSTRAINT restore_runs_restore_job_id_generation_key UNIQUE (restore_job_id, generation);
ALTER TABLE ONLY public.schedules
    ADD CONSTRAINT schedules_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.settings
    ADD CONSTRAINT settings_pkey PRIMARY KEY (key);
ALTER TABLE ONLY public.sync_jobs
    ADD CONSTRAINT sync_jobs_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.sync_state
    ADD CONSTRAINT sync_state_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.sync_state
    ADD CONSTRAINT sync_state_sync_job_id_side_rel_path_key UNIQUE (sync_job_id, side, rel_path);
ALTER TABLE ONLY public.tasks
    ADD CONSTRAINT tasks_pkey PRIMARY KEY (id);
ALTER TABLE ONLY public.users
    ADD CONSTRAINT users_email_key UNIQUE (email);
ALTER TABLE ONLY public.users
    ADD CONSTRAINT users_pkey PRIMARY KEY (id);
CREATE INDEX idx_audit_log_action ON public.audit_log USING btree (action);
CREATE INDEX idx_audit_log_created ON public.audit_log USING btree (created_at DESC);
CREATE INDEX idx_audit_log_user_id ON public.audit_log USING btree (user_id);
CREATE INDEX idx_backup_blocks_data_key ON public.backup_blocks USING btree (data_key_id) WHERE (data_key_id IS NOT NULL);
CREATE INDEX idx_backup_blocks_job_pack ON public.backup_blocks USING btree (backup_job_id, backup_pack_id);
CREATE INDEX idx_backup_data_keys_run ON public.backup_data_keys USING btree (backup_run_id);
CREATE UNIQUE INDEX idx_backup_jobs_imported_repository ON public.backup_jobs USING btree (user_id, repository_id) WHERE imported;
CREATE UNIQUE INDEX idx_backup_jobs_repository ON public.backup_jobs USING btree (repository_id) WHERE (NOT imported);
CREATE INDEX idx_backup_jobs_status ON public.backup_jobs USING btree (status);
CREATE INDEX idx_backup_jobs_user_created ON public.backup_jobs USING btree (user_id, created_at DESC);
CREATE UNIQUE INDEX idx_backup_maintenance_active_verify ON public.backup_maintenance USING btree (backup_job_id) WHERE ((kind = 'VERIFY'::text) AND (state = ANY (ARRAY['PENDING'::text, 'RUNNING'::text, 'RETRY_WAIT'::text, 'CANCELLING'::text])));
CREATE INDEX idx_backup_maintenance_job ON public.backup_maintenance USING btree (backup_job_id, created_at DESC);
CREATE INDEX idx_backup_maintenance_pending ON public.backup_maintenance USING btree (next_retry_at, created_at) WHERE ((state = ANY (ARRAY['PENDING'::text, 'RETRY_WAIT'::text])) AND (kind <> 'VERIFY'::text));
CREATE INDEX idx_backup_packs_delete_pending ON public.backup_packs USING btree (backup_job_id) WHERE (state = 'DELETE_PENDING'::text);
CREATE INDEX idx_backup_packs_job_state ON public.backup_packs USING btree (backup_job_id, state);
CREATE INDEX idx_backup_runs_job_created ON public.backup_runs USING btree (backup_job_id, created_at DESC);
CREATE INDEX idx_backup_runs_queued ON public.backup_runs USING btree (created_at) WHERE (state = 'QUEUED'::text);
CREATE UNIQUE INDEX idx_backup_runs_scheduled_local_key ON public.backup_runs USING btree (backup_job_id, scheduled_local_key) WHERE (scheduled_local_key IS NOT NULL);
CREATE INDEX idx_backup_snapshot_item_blocks_block ON public.backup_snapshot_item_blocks USING btree (backup_block_id);
CREATE INDEX idx_backup_snapshot_items_snapshot ON public.backup_snapshot_items USING btree (backup_snapshot_id, relative_path);
CREATE INDEX idx_backup_snapshots_job_created ON public.backup_snapshots USING btree (backup_job_id, created_at DESC);
CREATE INDEX idx_backup_snapshots_visible ON public.backup_snapshots USING btree (backup_job_id, created_at DESC) WHERE (state = ANY (ARRAY['READY'::text, 'PARTIAL'::text, 'DAMAGED'::text]));
CREATE INDEX idx_backup_verify_targets_claim ON public.backup_verify_targets USING btree (backup_maintenance_id, state);
CREATE INDEX idx_conn_profiles_user ON public.connection_profiles USING btree (user_id);
CREATE UNIQUE INDEX idx_email_change_tokens_new_token_hash ON public.email_change_tokens USING btree (new_token_hash);
CREATE INDEX idx_indexing_errors_migration_id ON public.indexing_errors USING btree (migration_id);
CREATE INDEX idx_migration_path_reservations_task ON public.migration_path_reservations USING btree (task_id);
CREATE INDEX idx_migrations_indexing_lease ON public.migrations USING btree (indexing_lease_until) WHERE ((status)::text = 'INDEXING'::text);
CREATE INDEX idx_migrations_source_profile_id ON public.migrations USING btree (source_profile_id);
CREATE INDEX idx_migrations_status ON public.migrations USING btree (status);
CREATE INDEX idx_migrations_target_profile_id ON public.migrations USING btree (target_profile_id);
CREATE INDEX idx_migrations_user_id ON public.migrations USING btree (user_id);
CREATE INDEX idx_notification_channels_user ON public.notification_channels USING btree (user_id);
CREATE INDEX idx_notification_deliveries_pending ON public.notification_deliveries USING btree (state, next_retry_at);
CREATE UNIQUE INDEX idx_notification_events_backup_uniq ON public.notification_events USING btree (backup_run_id) WHERE (backup_run_id IS NOT NULL);
CREATE UNIQUE INDEX idx_notification_events_migration_uniq ON public.notification_events USING btree (migration_id, run_generation) WHERE (migration_id IS NOT NULL);
CREATE UNIQUE INDEX idx_notification_events_restore_uniq ON public.notification_events USING btree (restore_run_id) WHERE (restore_run_id IS NOT NULL);
CREATE UNIQUE INDEX idx_notification_events_sync_uniq ON public.notification_events USING btree (sync_job_id, run_at) WHERE (sync_job_id IS NOT NULL);
CREATE INDEX idx_oauth_token_rotations_updated_at ON public.oauth_token_rotations USING btree (updated_at);
CREATE UNIQUE INDEX idx_refresh_tokens_id ON public.refresh_tokens USING btree (id);
CREATE INDEX idx_refresh_tokens_user_expires_at ON public.refresh_tokens USING btree (user_id, expires_at DESC);
CREATE INDEX idx_restore_item_blocks_data_key ON public.restore_item_blocks USING btree (data_key_id) WHERE (data_key_id IS NOT NULL);
CREATE INDEX idx_restore_items_retry ON public.restore_items USING btree (next_retry_at) WHERE ((status = 'PENDING'::text) AND (next_retry_at IS NOT NULL));
CREATE INDEX idx_restore_items_run_status ON public.restore_items USING btree (restore_run_id, status, created_at);
CREATE INDEX idx_restore_jobs_owner ON public.restore_jobs USING btree (user_id, created_at DESC);
CREATE INDEX idx_restore_previews_claim ON public.restore_previews USING btree (created_at) WHERE (status = 'QUEUED'::text);
CREATE INDEX idx_restore_previews_owner ON public.restore_previews USING btree (user_id, created_at DESC);
CREATE UNIQUE INDEX idx_restore_runs_active ON public.restore_runs USING btree (restore_job_id) WHERE (status = ANY (ARRAY['QUEUED'::text, 'PLANNING'::text, 'RUNNING'::text, 'VERIFYING'::text, 'CANCELLING'::text]));
CREATE INDEX idx_restore_runs_claim ON public.restore_runs USING btree (created_at) WHERE (status = 'QUEUED'::text);
CREATE INDEX idx_schedules_next_run ON public.schedules USING btree (next_run_at) WHERE (is_active = true);
CREATE INDEX idx_schedules_task ON public.schedules USING btree (task_type, task_id);
CREATE INDEX idx_schedules_user_id ON public.schedules USING btree (user_id);
CREATE INDEX idx_sync_jobs_source_profile_id ON public.sync_jobs USING btree (source_profile_id);
CREATE INDEX idx_sync_jobs_status ON public.sync_jobs USING btree (status);
CREATE INDEX idx_sync_jobs_target_profile_id ON public.sync_jobs USING btree (target_profile_id);
CREATE INDEX idx_sync_jobs_user_id ON public.sync_jobs USING btree (user_id);
CREATE INDEX idx_sync_state_job ON public.sync_state USING btree (sync_job_id, side);
CREATE INDEX idx_tasks_migration_id ON public.tasks USING btree (migration_id);
CREATE INDEX idx_tasks_migration_status ON public.tasks USING btree (migration_id, status);
CREATE INDEX idx_tasks_migration_verifying ON public.tasks USING btree (migration_id, updated_at) WHERE (((status)::text = 'COMPLETED'::text) AND (checksum_verified = false));
CREATE INDEX idx_tasks_pending ON public.tasks USING btree (status, created_at) WHERE ((status)::text = 'PENDING'::text);
CREATE INDEX idx_tasks_prerequisite_pending ON public.tasks USING btree (prerequisite_task_id) WHERE (((status)::text = 'PENDING'::text) AND (prerequisite_task_id IS NOT NULL));
CREATE INDEX idx_tasks_retry ON public.tasks USING btree (status, next_retry_at) WHERE (((status)::text = 'FAILED'::text) AND (next_retry_at IS NOT NULL));
CREATE INDEX idx_tasks_status ON public.tasks USING btree (status);
CREATE INDEX idx_tasks_sync_gen_status ON public.tasks USING btree (sync_job_id, pass_generation, status);
CREATE INDEX idx_tasks_sync_verifying ON public.tasks USING btree (sync_job_id, pass_generation, updated_at) WHERE (((status)::text = 'COMPLETED'::text) AND (checksum_verified = false));
CREATE INDEX idx_users_last_login_at ON public.users USING btree (last_login_at);
CREATE TRIGGER require_backup_runs_format_check BEFORE UPDATE OF state ON public.backup_runs FOR EACH ROW WHEN (((old.state = 'QUEUED'::text) AND (new.state = 'SCANNING'::text))) EXECUTE FUNCTION public.require_backup_format_check();
CREATE TRIGGER update_backup_blocks_updated_at BEFORE UPDATE ON public.backup_blocks FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_backup_jobs_updated_at BEFORE UPDATE ON public.backup_jobs FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_backup_maintenance_updated_at BEFORE UPDATE ON public.backup_maintenance FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_backup_packs_updated_at BEFORE UPDATE ON public.backup_packs FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_backup_runs_updated_at BEFORE UPDATE ON public.backup_runs FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_backup_snapshot_items_updated_at BEFORE UPDATE ON public.backup_snapshot_items FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_backup_snapshots_updated_at BEFORE UPDATE ON public.backup_snapshots FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_instance_oauth_providers_updated_at BEFORE UPDATE ON public.instance_oauth_providers FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_instance_smtp_settings_updated_at BEFORE UPDATE ON public.instance_smtp_settings FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_notification_deliveries_updated_at BEFORE UPDATE ON public.notification_deliveries FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_oauth_token_rotations_updated_at BEFORE UPDATE ON public.oauth_token_rotations FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_restore_items_updated_at BEFORE UPDATE ON public.restore_items FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_restore_jobs_updated_at BEFORE UPDATE ON public.restore_jobs FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_restore_previews_updated_at BEFORE UPDATE ON public.restore_previews FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
CREATE TRIGGER update_restore_runs_updated_at BEFORE UPDATE ON public.restore_runs FOR EACH ROW EXECUTE FUNCTION public.update_updated_at_column();
ALTER TABLE ONLY public.audit_log
    ADD CONSTRAINT audit_log_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.backup_blocks
    ADD CONSTRAINT backup_blocks_backup_job_id_backup_pack_id_fkey FOREIGN KEY (backup_job_id, backup_pack_id) REFERENCES public.backup_packs(backup_job_id, id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.backup_data_keys
    ADD CONSTRAINT backup_data_keys_backup_job_id_fkey FOREIGN KEY (backup_job_id) REFERENCES public.backup_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_data_keys
    ADD CONSTRAINT backup_data_keys_backup_run_id_fkey FOREIGN KEY (backup_run_id) REFERENCES public.backup_runs(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.backup_jobs
    ADD CONSTRAINT backup_jobs_source_profile_id_fkey FOREIGN KEY (source_profile_id) REFERENCES public.connection_profiles(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.backup_jobs
    ADD CONSTRAINT backup_jobs_target_profile_id_fkey FOREIGN KEY (target_profile_id) REFERENCES public.connection_profiles(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.backup_jobs
    ADD CONSTRAINT backup_jobs_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_maintenance
    ADD CONSTRAINT backup_maintenance_backup_job_id_fkey FOREIGN KEY (backup_job_id) REFERENCES public.backup_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_packs
    ADD CONSTRAINT backup_packs_backup_job_id_fkey FOREIGN KEY (backup_job_id) REFERENCES public.backup_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_runs
    ADD CONSTRAINT backup_runs_backup_job_id_fkey FOREIGN KEY (backup_job_id) REFERENCES public.backup_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_snapshot_item_blocks
    ADD CONSTRAINT backup_snapshot_item_blocks_backup_block_id_fkey FOREIGN KEY (backup_block_id) REFERENCES public.backup_blocks(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.backup_snapshot_item_blocks
    ADD CONSTRAINT backup_snapshot_item_blocks_backup_snapshot_item_id_fkey FOREIGN KEY (backup_snapshot_item_id) REFERENCES public.backup_snapshot_items(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_snapshot_items
    ADD CONSTRAINT backup_snapshot_items_backup_snapshot_id_fkey FOREIGN KEY (backup_snapshot_id) REFERENCES public.backup_snapshots(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_snapshots
    ADD CONSTRAINT backup_snapshots_backup_job_id_backup_run_id_fkey FOREIGN KEY (backup_job_id, backup_run_id) REFERENCES public.backup_runs(backup_job_id, id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_snapshots
    ADD CONSTRAINT backup_snapshots_backup_job_id_fkey FOREIGN KEY (backup_job_id) REFERENCES public.backup_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_verify_targets
    ADD CONSTRAINT backup_verify_targets_backup_maintenance_id_fkey FOREIGN KEY (backup_maintenance_id) REFERENCES public.backup_maintenance(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.connection_profiles
    ADD CONSTRAINT connection_profiles_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.email_change_tokens
    ADD CONSTRAINT email_change_tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.backup_blocks
    ADD CONSTRAINT fk_backup_blocks_data_key FOREIGN KEY (backup_job_id, data_key_id) REFERENCES public.backup_data_keys(backup_job_id, id);
ALTER TABLE ONLY public.backup_verify_targets
    ADD CONSTRAINT fk_backup_verify_targets_live_pack FOREIGN KEY (backup_pack_id) REFERENCES public.backup_packs(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.restore_items
    ADD CONSTRAINT fk_restore_items_parent FOREIGN KEY (restore_run_id, parent_item_id) REFERENCES public.restore_items(restore_run_id, id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_previews
    ADD CONSTRAINT fk_restore_previews_retry_job FOREIGN KEY (retry_restore_job_id) REFERENCES public.restore_jobs(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.indexing_errors
    ADD CONSTRAINT indexing_errors_migration_id_fkey FOREIGN KEY (migration_id) REFERENCES public.migrations(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.migration_path_reservations
    ADD CONSTRAINT migration_path_reservations_migration_id_fkey FOREIGN KEY (migration_id) REFERENCES public.migrations(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.migration_path_reservations
    ADD CONSTRAINT migration_path_reservations_task_id_fkey FOREIGN KEY (task_id) REFERENCES public.tasks(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.migrations
    ADD CONSTRAINT migrations_source_profile_id_fkey FOREIGN KEY (source_profile_id) REFERENCES public.connection_profiles(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.migrations
    ADD CONSTRAINT migrations_target_profile_id_fkey FOREIGN KEY (target_profile_id) REFERENCES public.connection_profiles(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.migrations
    ADD CONSTRAINT migrations_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.notification_channels
    ADD CONSTRAINT notification_channels_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.notification_deliveries
    ADD CONSTRAINT notification_deliveries_event_id_fkey FOREIGN KEY (event_id) REFERENCES public.notification_events(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.notification_events
    ADD CONSTRAINT notification_events_backup_run_id_fkey FOREIGN KEY (backup_run_id) REFERENCES public.backup_runs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.notification_events
    ADD CONSTRAINT notification_events_migration_id_fkey FOREIGN KEY (migration_id) REFERENCES public.migrations(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.notification_events
    ADD CONSTRAINT notification_events_restore_run_id_fkey FOREIGN KEY (restore_run_id) REFERENCES public.restore_runs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.notification_events
    ADD CONSTRAINT notification_events_sync_job_id_fkey FOREIGN KEY (sync_job_id) REFERENCES public.sync_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.notification_events
    ADD CONSTRAINT notification_events_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.oauth_token_rotations
    ADD CONSTRAINT oauth_token_rotations_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.password_reset_tokens
    ADD CONSTRAINT password_reset_tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.refresh_tokens
    ADD CONSTRAINT refresh_tokens_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_item_blocks
    ADD CONSTRAINT restore_item_blocks_restore_item_id_fkey FOREIGN KEY (restore_item_id) REFERENCES public.restore_items(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_items
    ADD CONSTRAINT restore_items_restore_run_id_fkey FOREIGN KEY (restore_run_id) REFERENCES public.restore_runs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_items
    ADD CONSTRAINT restore_items_restore_run_id_parent_item_id_fkey FOREIGN KEY (restore_run_id, parent_item_id) REFERENCES public.restore_items(restore_run_id, id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_jobs
    ADD CONSTRAINT restore_jobs_backup_job_id_fkey FOREIGN KEY (backup_job_id) REFERENCES public.backup_jobs(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.restore_jobs
    ADD CONSTRAINT restore_jobs_backup_snapshot_id_fkey FOREIGN KEY (backup_snapshot_id) REFERENCES public.backup_snapshots(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.restore_jobs
    ADD CONSTRAINT restore_jobs_target_profile_id_fkey FOREIGN KEY (target_profile_id) REFERENCES public.connection_profiles(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.restore_jobs
    ADD CONSTRAINT restore_jobs_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_pack_pins
    ADD CONSTRAINT restore_pack_pins_backup_pack_id_fkey FOREIGN KEY (backup_pack_id) REFERENCES public.backup_packs(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.restore_pack_pins
    ADD CONSTRAINT restore_pack_pins_restore_run_id_fkey FOREIGN KEY (restore_run_id) REFERENCES public.restore_runs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_path_reservations
    ADD CONSTRAINT restore_path_reservations_restore_item_id_fkey FOREIGN KEY (restore_item_id) REFERENCES public.restore_items(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_path_reservations
    ADD CONSTRAINT restore_path_reservations_restore_run_id_fkey FOREIGN KEY (restore_run_id) REFERENCES public.restore_runs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_previews
    ADD CONSTRAINT restore_previews_backup_job_id_fkey FOREIGN KEY (backup_job_id) REFERENCES public.backup_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_previews
    ADD CONSTRAINT restore_previews_backup_snapshot_id_fkey FOREIGN KEY (backup_snapshot_id) REFERENCES public.backup_snapshots(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_previews
    ADD CONSTRAINT restore_previews_target_profile_id_fkey FOREIGN KEY (target_profile_id) REFERENCES public.connection_profiles(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.restore_previews
    ADD CONSTRAINT restore_previews_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.restore_runs
    ADD CONSTRAINT restore_runs_restore_job_id_fkey FOREIGN KEY (restore_job_id) REFERENCES public.restore_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.schedules
    ADD CONSTRAINT schedules_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.sync_jobs
    ADD CONSTRAINT sync_jobs_source_profile_id_fkey FOREIGN KEY (source_profile_id) REFERENCES public.connection_profiles(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.sync_jobs
    ADD CONSTRAINT sync_jobs_target_profile_id_fkey FOREIGN KEY (target_profile_id) REFERENCES public.connection_profiles(id) ON DELETE SET NULL;
ALTER TABLE ONLY public.sync_jobs
    ADD CONSTRAINT sync_jobs_user_id_fkey FOREIGN KEY (user_id) REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.sync_state
    ADD CONSTRAINT sync_state_sync_job_id_fkey FOREIGN KEY (sync_job_id) REFERENCES public.sync_jobs(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.tasks
    ADD CONSTRAINT tasks_migration_id_fkey FOREIGN KEY (migration_id) REFERENCES public.migrations(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.tasks
    ADD CONSTRAINT tasks_prerequisite_task_id_fkey FOREIGN KEY (prerequisite_task_id) REFERENCES public.tasks(id);
ALTER TABLE ONLY public.tasks
    ADD CONSTRAINT tasks_sync_job_id_fkey FOREIGN KEY (sync_job_id) REFERENCES public.sync_jobs(id) ON DELETE CASCADE;
