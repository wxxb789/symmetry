defmodule SymmetryControl.Repo.Migrations.Archive do
  @moduledoc """
  Schema baseline: collected sessions and turns, recall, Team Dreaming memory and quarantine.

  There is no upgrade chain before 1.0 (ADR 0006): change the schema by editing this
  baseline, then run `mix ecto.reset`.
  """

  use Ecto.Migration

  @schema ~S"""
  CREATE TABLE collected_sessions (
    id uuid DEFAULT uuidv7() NOT NULL,
    instance_id uuid NOT NULL,
    user_id uuid NOT NULL,
    origin_kind varchar(255) NOT NULL,
    project_id uuid NOT NULL,
    repository_id uuid,
    task_id uuid,
    harness_kind varchar(255) NOT NULL,
    harness_version varchar(255),
    native_session_id varchar(255) NOT NULL,
    current_incarnation_seq integer DEFAULT 1 NOT NULL,
    seeded_from_session_id uuid,
    seeded_from_incarnation_seq integer,
    seeded_up_to_turn_seq integer,
    origin varchar(255) NOT NULL,
    git_branch varchar(255),
    head_oid varchar(255),
    title varchar(255),
    summary_sketch jsonb,
    turn_count integer DEFAULT 0 NOT NULL,
    max_committed_turn_seq integer DEFAULT 0 NOT NULL,
    total_input_tokens bigint DEFAULT 0 NOT NULL,
    total_output_tokens bigint DEFAULT 0 NOT NULL,
    cost_microusd bigint DEFAULT 0 NOT NULL,
    is_quarantined boolean DEFAULT false NOT NULL,
    outcome varchar(255),
    started_at timestamptz NOT NULL,
    last_activity_at timestamptz NOT NULL,
    CONSTRAINT collected_sessions_origin_check CHECK ((origin IN ('symmetry_run', 'local_adhoc'))),
    CONSTRAINT collected_sessions_origin_kind_check CHECK ((origin_kind IN ('human', 'automation'))),
    CONSTRAINT collected_sessions_outcome_check CHECK (((outcome IS NULL) OR (outcome IN ('active', 'succeeded', 'failed', 'aborted', 'unknown')))),
    PRIMARY KEY (id),
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE RESTRICT,
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE RESTRICT,
    FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE RESTRICT,
    FOREIGN KEY (seeded_from_session_id) REFERENCES collected_sessions(id) ON DELETE SET NULL,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE SET NULL,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX collected_sessions_instance_id_harness_kind_native_session_id_i ON collected_sessions (instance_id, harness_kind, native_session_id);

  CREATE INDEX collected_sessions_project_id_last_activity_at_index ON collected_sessions (project_id, last_activity_at);

  CREATE INDEX collected_sessions_repository_id_last_activity_at_index ON collected_sessions (repository_id, last_activity_at);

  CREATE TABLE collected_session_incarnations (
    session_id uuid NOT NULL,
    source_incarnation_seq integer NOT NULL,
    control_incarnation_seq integer NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT collected_session_incarnations_pos_check CHECK (((source_incarnation_seq > 0) AND (control_incarnation_seq > 0))),
    PRIMARY KEY (session_id, source_incarnation_seq),
    FOREIGN KEY (session_id) REFERENCES collected_sessions(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX collected_session_incarnations_control_unique_idx ON collected_session_incarnations (session_id, control_incarnation_seq);

  CREATE TABLE collected_turns (
    id uuid DEFAULT uuidv7() NOT NULL,
    session_id uuid NOT NULL,
    incarnation_seq integer DEFAULT 1 NOT NULL,
    turn_seq integer NOT NULL,
    native_entry_id text,
    parent_entry_id text,
    is_imported_seed boolean DEFAULT false NOT NULL,
    is_quarantined boolean DEFAULT false NOT NULL,
    payload_expired_at timestamptz,
    dream_committed_at timestamptz,
    role varchar(255) NOT NULL,
    model varchar(255),
    tool_name varchar(255),
    files_touched text[] DEFAULT '{}'::text[] NOT NULL,
    files_touched_text text DEFAULT ''::text NOT NULL,
    content_text text NOT NULL,
    content_sha256 bytea NOT NULL,
    structured_payload jsonb,
    occurred_at timestamptz NOT NULL,
    ingested_at timestamptz DEFAULT now() NOT NULL,
    search_tsv tsvector GENERATED ALWAYS AS (((setweight(to_tsvector('simple'::regconfig, "left"(files_touched_text, 4096)), 'A'::"char") || setweight(to_tsvector('english'::regconfig, COALESCE("left"((tool_name)::text, 256), ''::text)), 'B'::"char")) || setweight(to_tsvector('english'::regconfig, "left"(content_text, 32768)), 'C'::"char"))) STORED,
    content_truncated boolean DEFAULT false NOT NULL,
    omitted_bytes integer DEFAULT 0 NOT NULL,
    CONSTRAINT collected_turns_content_check CHECK (((octet_length(content_text) <= 32768) AND (octet_length(content_sha256) = 32))),
    CONSTRAINT collected_turns_files_check CHECK (((array_length(files_touched, 1) IS NULL) OR (array_length(files_touched, 1) <= 128))),
    CONSTRAINT collected_turns_files_text_check CHECK ((octet_length(files_touched_text) <= 4096)),
    CONSTRAINT collected_turns_omitted_bytes_check CHECK ((omitted_bytes >= 0)),
    CONSTRAINT collected_turns_payload_check CHECK (((structured_payload IS NULL) OR (octet_length((structured_payload)::text) <= 16384))),
    CONSTRAINT collected_turns_positive_coords_check CHECK (((incarnation_seq > 0) AND (turn_seq > 0))),
    CONSTRAINT collected_turns_role_check CHECK ((role IN ('user', 'assistant', 'tool_call', 'tool_result', 'compaction'))),
    PRIMARY KEY (id),
    FOREIGN KEY (session_id) REFERENCES collected_sessions(id) ON DELETE CASCADE
  );

  CREATE INDEX collected_turns_files_gin ON collected_turns USING gin (files_touched) WHERE (NOT is_quarantined);

  CREATE UNIQUE INDEX collected_turns_id_session_id_incarnation_seq_turn_seq_index ON collected_turns (id, session_id, incarnation_seq, turn_seq);

  CREATE INDEX collected_turns_search_tsv_gin ON collected_turns USING gin (search_tsv) WHERE ((NOT is_quarantined) AND (NOT is_imported_seed));

  CREATE UNIQUE INDEX collected_turns_session_id_incarnation_seq_turn_seq_index ON collected_turns (session_id, incarnation_seq, turn_seq);

  CREATE INDEX collected_turns_session_id_turn_seq_index ON collected_turns (session_id, turn_seq);

  CREATE INDEX collected_turns_uncommitted_idx ON collected_turns (dream_committed_at) WHERE ((dream_committed_at IS NULL) AND (NOT is_quarantined) AND (NOT is_imported_seed));

  ALTER TABLE room_events ADD CONSTRAINT room_events_archive_turn_fkey FOREIGN KEY (archive_turn_id, archive_session_id, archive_incarnation_seq, archive_turn_seq) REFERENCES collected_turns(id, session_id, incarnation_seq, turn_seq) MATCH FULL ON DELETE SET NULL;

  CREATE TABLE collected_ingest_receipts (
    instance_id uuid NOT NULL,
    batch_id uuid NOT NULL,
    request_body_sha256 bytea NOT NULL,
    response_json jsonb NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT collected_ingest_receipts_sha_check CHECK ((octet_length(request_body_sha256) = 32)),
    PRIMARY KEY (instance_id, batch_id),
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE
  );

  CREATE TABLE run_session_segments (
    run_id uuid NOT NULL,
    session_id uuid NOT NULL,
    incarnation_seq integer NOT NULL,
    from_turn_seq integer NOT NULL,
    to_turn_seq integer NOT NULL,
    PRIMARY KEY (run_id, session_id, incarnation_seq),
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE,
    FOREIGN KEY (session_id) REFERENCES collected_sessions(id) ON DELETE CASCADE
  );

  CREATE TABLE dream_batch_claims (
    id uuid DEFAULT uuidv7() NOT NULL,
    project_id uuid NOT NULL,
    claim_owner varchar(255) NOT NULL,
    claim_attempt_id uuid DEFAULT uuidv7() NOT NULL,
    lease_expires_at timestamptz NOT NULL,
    retry_count integer DEFAULT 0 NOT NULL,
    state varchar(255) DEFAULT 'claimed' NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT dream_batch_claims_retry_check CHECK ((retry_count <= 2)),
    CONSTRAINT dream_batch_claims_state_check CHECK ((state IN ('claimed', 'succeeded', 'failed', 'abandoned'))),
    PRIMARY KEY (id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX dream_batch_one_active_per_project ON dream_batch_claims (project_id) WHERE (state = 'claimed');

  CREATE TABLE dream_claim_attempts (
    claim_attempt_id uuid DEFAULT uuidv7() NOT NULL,
    dream_batch_id uuid NOT NULL,
    claim_owner varchar(255) NOT NULL,
    reserved_budget_microusd bigint NOT NULL,
    actual_spend_microusd bigint DEFAULT 0 NOT NULL,
    input_bytes integer DEFAULT 0 NOT NULL,
    started_at timestamptz DEFAULT now() NOT NULL,
    finished_at timestamptz,
    dispatch_state varchar(255) DEFAULT 'claimed' NOT NULL,
    dispatched_at timestamptz,
    admitted_at timestamptz,
    CONSTRAINT dream_claim_attempts_dispatch_state_check CHECK ((dispatch_state IN ('claimed', 'dispatching', 'in_flight', 'quarantine_pending_abort', 'revoked', 'completed'))),
    PRIMARY KEY (claim_attempt_id),
    FOREIGN KEY (dream_batch_id) REFERENCES dream_batch_claims(id) ON DELETE CASCADE
  );

  CREATE TABLE dream_attempt_inputs (
    claim_attempt_id uuid NOT NULL,
    turn_id uuid NOT NULL,
    session_id uuid NOT NULL,
    input_kind varchar(255) NOT NULL,
    CONSTRAINT dream_attempt_inputs_kind_check CHECK ((input_kind IN ('gathered', 'orient_transitive'))),
    PRIMARY KEY (claim_attempt_id, turn_id),
    FOREIGN KEY (claim_attempt_id) REFERENCES dream_claim_attempts(claim_attempt_id) ON DELETE CASCADE,
    FOREIGN KEY (session_id) REFERENCES collected_sessions(id) ON DELETE CASCADE,
    FOREIGN KEY (turn_id) REFERENCES collected_turns(id) ON DELETE RESTRICT
  );

  CREATE INDEX dream_attempt_inputs_turn_id_index ON dream_attempt_inputs (turn_id);

  CREATE TABLE memory_notes (
    id uuid DEFAULT uuidv7() NOT NULL,
    project_id uuid NOT NULL,
    slug varchar(255) NOT NULL,
    category varchar(255) NOT NULL,
    state varchar(255) DEFAULT 'active' NOT NULL,
    current_revision_id uuid,
    superseded_by_note_id uuid,
    pinned_by_user_id uuid,
    lock_version bigint DEFAULT 1 NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT memory_notes_category_check CHECK ((category IN ('architecture_decision', 'repo_gotcha', 'verification_recipe', 'team_workflow', 'domain_glossary'))),
    CONSTRAINT memory_notes_state_check CHECK ((state IN ('active', 'proposed_conflict', 'superseded', 'archived'))),
    PRIMARY KEY (id),
    FOREIGN KEY (pinned_by_user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    FOREIGN KEY (superseded_by_note_id) REFERENCES memory_notes(id) ON DELETE SET NULL
  );

  CREATE UNIQUE INDEX memory_notes_project_id_slug_index ON memory_notes (project_id, slug);

  CREATE INDEX memory_notes_project_id_state_index ON memory_notes (project_id, state);

  CREATE TABLE memory_revisions (
    id uuid DEFAULT uuidv7() NOT NULL,
    note_id uuid NOT NULL,
    project_id uuid NOT NULL,
    revision integer NOT NULL,
    title text NOT NULL,
    summary_line text NOT NULL,
    body_markdown text NOT NULL,
    authored_by_kind varchar(255) NOT NULL,
    authored_by_user_id uuid,
    human_verified boolean DEFAULT false NOT NULL,
    is_quarantined boolean DEFAULT false NOT NULL,
    dream_batch_id uuid,
    claim_attempt_id uuid,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    disposition varchar(255) DEFAULT 'proposed' NOT NULL,
    CONSTRAINT memory_revisions_authored_check CHECK ((authored_by_kind IN ('dream_worker', 'human'))),
    CONSTRAINT memory_revisions_body_check CHECK ((octet_length(body_markdown) <= 8192)),
    CONSTRAINT memory_revisions_disposition_check CHECK ((disposition IN ('proposed', 'approved', 'rejected', 'superseded'))),
    CONSTRAINT memory_revisions_summary_check CHECK ((char_length(summary_line) <= 200)),
    CONSTRAINT memory_revisions_title_check CHECK ((char_length(title) <= 120)),
    PRIMARY KEY (id),
    FOREIGN KEY (authored_by_user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (claim_attempt_id) REFERENCES dream_claim_attempts(claim_attempt_id) ON DELETE SET NULL,
    FOREIGN KEY (dream_batch_id) REFERENCES dream_batch_claims(id) ON DELETE SET NULL,
    FOREIGN KEY (note_id) REFERENCES memory_notes(id) ON DELETE CASCADE,
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX memory_revisions_note_id_revision_index ON memory_revisions (note_id, revision);

  CREATE INDEX memory_revisions_project_id_is_quarantined_index ON memory_revisions (project_id, is_quarantined);

  ALTER TABLE memory_notes ADD CONSTRAINT memory_notes_current_revision_id_fkey FOREIGN KEY (current_revision_id) REFERENCES memory_revisions(id) ON DELETE SET NULL;

  CREATE TABLE memory_revision_inputs (
    revision_id uuid NOT NULL,
    turn_id uuid NOT NULL,
    PRIMARY KEY (revision_id, turn_id),
    FOREIGN KEY (revision_id) REFERENCES memory_revisions(id) ON DELETE CASCADE,
    FOREIGN KEY (turn_id) REFERENCES collected_turns(id) ON DELETE RESTRICT
  );

  CREATE INDEX memory_revision_inputs_turn_id_index ON memory_revision_inputs (turn_id);

  CREATE TABLE memory_citations (
    revision_id uuid NOT NULL,
    turn_id uuid NOT NULL,
    session_id uuid NOT NULL,
    incarnation_seq integer NOT NULL,
    turn_seq integer NOT NULL,
    is_quarantined boolean DEFAULT false NOT NULL,
    excerpt text NOT NULL,
    CONSTRAINT memory_citations_excerpt_check CHECK ((char_length(excerpt) <= 400)),
    PRIMARY KEY (revision_id, turn_id),
    FOREIGN KEY (revision_id) REFERENCES memory_revisions(id) ON DELETE CASCADE,
    CONSTRAINT memory_citations_turn_coordinates_fkey FOREIGN KEY (turn_id, session_id, incarnation_seq, turn_seq) REFERENCES collected_turns(id, session_id, incarnation_seq, turn_seq) ON DELETE RESTRICT,
    FOREIGN KEY (turn_id) REFERENCES collected_turns(id) ON DELETE RESTRICT
  );

  CREATE INDEX memory_citations_turn_id_index ON memory_citations (turn_id);

  CREATE TABLE quarantine_remediations (
    id uuid NOT NULL,
    team_id uuid NOT NULL,
    affected_project_ids uuid[] DEFAULT ARRAY[]::uuid[] NOT NULL,
    turn_ids uuid[] DEFAULT ARRAY[]::uuid[] NOT NULL,
    credential_ids uuid[] DEFAULT ARRAY[]::uuid[] NOT NULL,
    status varchar(255) DEFAULT 'pending' NOT NULL,
    flagged_credential_ids uuid[] DEFAULT ARRAY[]::uuid[] NOT NULL,
    revoked_lease_count integer DEFAULT 0 NOT NULL,
    completed_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT quarantine_remediations_status_check CHECK ((status IN ('pending', 'completed'))),
    PRIMARY KEY (id)
  );

  CREATE INDEX quarantine_remediations_pending_idx ON quarantine_remediations (status, inserted_at) WHERE (status = 'pending');
  """

  def up, do: run(@schema)

  defp run(sql), do: sql |> String.split(";\n", trim: true) |> Enum.each(&execute/1)
end
