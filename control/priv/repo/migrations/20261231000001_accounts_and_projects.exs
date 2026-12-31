defmodule SymmetryControl.Repo.Migrations.AccountsAndProjects do
  @moduledoc """
  Schema baseline: teams, people, instances, sessions, projects, team configuration and background jobs.

  There is no upgrade chain before 1.0 (ADR 0006): change the schema by editing this
  baseline, then run `mix ecto.reset`.
  """

  use Ecto.Migration

  @schema ~S"""
  CREATE TABLE teams (
    id uuid DEFAULT uuidv7() NOT NULL,
    slug varchar(255) NOT NULL,
    name varchar(255) NOT NULL,
    allowed_tenant_ids varchar(255)[] DEFAULT '{}'::text[] NOT NULL,
    required_group_id varchar(255),
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id)
  );

  CREATE UNIQUE INDEX teams_slug_index ON teams (slug);

  CREATE TABLE users (
    id uuid DEFAULT uuidv7() NOT NULL,
    team_id uuid NOT NULL,
    entra_tid varchar(255) NOT NULL,
    entra_oid varchar(255) NOT NULL,
    email text,
    display_name text,
    disabled_at timestamptz,
    group_verified_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX users_entra_tid_entra_oid_index ON users (entra_tid, entra_oid);

  CREATE TABLE instances (
    id uuid DEFAULT uuidv7() NOT NULL,
    owner_user_id uuid NOT NULL,
    instance_kind varchar(255) NOT NULL,
    hostname varchar(255) NOT NULL,
    os varchar(255) NOT NULL,
    arch varchar(255) NOT NULL,
    machine_fingerprint text NOT NULL,
    token_sha256 bytea NOT NULL,
    token_expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    group_verified_at timestamptz,
    status varchar(255) DEFAULT 'active' NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    dedicated_poster boolean DEFAULT false NOT NULL,
    poster_provider varchar(255),
    poster_actor varchar(255),
    last_heartbeat_at timestamptz,
    isolated_vcs_custody_verified boolean DEFAULT false NOT NULL,
    isolated_vcs_provider varchar(255),
    isolated_vcs_principal varchar(255),
    isolated_vcs_credential_fingerprint varchar(255),
    revoke_epoch bigint DEFAULT 0 NOT NULL,
    CONSTRAINT instances_isolated_vcs_provider_check CHECK (((isolated_vcs_provider IS NULL) OR (isolated_vcs_provider IN ('github', 'azure_devops')))),
    CONSTRAINT instances_kind_check CHECK ((instance_kind IN ('member', 'automation'))),
    CONSTRAINT instances_poster_provider_check CHECK (((poster_provider IS NULL) OR (poster_provider IN ('github', 'azure_devops')))),
    CONSTRAINT instances_revoke_epoch_check CHECK ((revoke_epoch >= 0)),
    PRIMARY KEY (id),
    FOREIGN KEY (owner_user_id) REFERENCES users(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX instances_owner_user_id_machine_fingerprint_index ON instances (owner_user_id, machine_fingerprint);

  CREATE UNIQUE INDEX instances_token_sha256_index ON instances (token_sha256);

  CREATE TABLE instance_forfeits (
    instance_id uuid NOT NULL,
    revoke_epoch bigint NOT NULL,
    authority_user_id uuid NOT NULL,
    declared_lost boolean DEFAULT false NOT NULL,
    forfeited_runs integer NOT NULL,
    administrative_stops integer NOT NULL,
    preserved_terminals integer NOT NULL,
    recorded_at timestamptz NOT NULL,
    settled_at timestamptz,
    CONSTRAINT instance_forfeits_revoke_epoch_check CHECK ((revoke_epoch >= 0)),
    PRIMARY KEY (instance_id, revoke_epoch),
    FOREIGN KEY (authority_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE RESTRICT
  );

  CREATE TABLE instance_harness_status (
    instance_id uuid NOT NULL,
    bundle_revision_id uuid,
    manifest_sha256 varchar(255),
    drift jsonb DEFAULT '{}'::jsonb NOT NULL,
    provenance jsonb DEFAULT '{"entries": []}'::jsonb NOT NULL,
    harnesses jsonb DEFAULT '{"reports": []}'::jsonb NOT NULL,
    generated_at timestamptz,
    reported_at timestamptz DEFAULT now() NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (instance_id),
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE
  );

  CREATE TABLE user_sessions (
    id uuid DEFAULT uuidv7() NOT NULL,
    user_id uuid NOT NULL,
    token_sha256 bytea NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz DEFAULT now() NOT NULL,
    last_verified_at timestamptz,
    revoked_at timestamptz,
    PRIMARY KEY (id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX user_sessions_token_sha256_index ON user_sessions (token_sha256);

  CREATE INDEX user_sessions_user_id_index ON user_sessions (user_id);

  CREATE TABLE auth_login_transactions (
    id uuid DEFAULT uuidv7() NOT NULL,
    state_hash bytea NOT NULL,
    nonce_hash bytea NOT NULL,
    browser_binding_hash bytea NOT NULL,
    code_challenge varchar(255) NOT NULL,
    return_to text,
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id)
  );

  CREATE UNIQUE INDEX auth_login_transactions_state_hash_index ON auth_login_transactions (state_hash);

  CREATE TABLE enrollment_receipts (
    id uuid DEFAULT uuidv7() NOT NULL,
    proof_sha256 bytea NOT NULL,
    enrolling_user_id uuid NOT NULL,
    instance_id uuid NOT NULL,
    issued_token_ciphertext bytea NOT NULL,
    proof_expires_at timestamptz NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (enrolling_user_id) REFERENCES users(id) ON DELETE CASCADE,
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE
  );

  CREATE INDEX enrollment_receipts_enrolling_user_id_inserted_at_index ON enrollment_receipts (enrolling_user_id, inserted_at);

  CREATE UNIQUE INDEX enrollment_receipts_proof_sha256_index ON enrollment_receipts (proof_sha256);

  CREATE TABLE projects (
    id uuid DEFAULT uuidv7() NOT NULL,
    team_id uuid NOT NULL,
    name varchar(255) NOT NULL,
    slug varchar(255) NOT NULL,
    lock_version bigint DEFAULT 1 NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX projects_team_id_slug_index ON projects (team_id, slug);

  CREATE TABLE repositories (
    id uuid DEFAULT uuidv7() NOT NULL,
    project_id uuid NOT NULL,
    provider varchar(255) NOT NULL,
    external_id varchar(255),
    full_name varchar(255) NOT NULL,
    default_branch varchar(255),
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX repositories_project_id_provider_full_name_index ON repositories (project_id, provider, full_name);

  CREATE TABLE worktrees (
    id uuid DEFAULT uuidv7() NOT NULL,
    instance_id uuid NOT NULL,
    repository_id uuid,
    git_dir_fs_id varchar(255) NOT NULL,
    toplevel_fs_id varchar(255) NOT NULL,
    git_common_dir_fs_id varchar(255) NOT NULL,
    display_path varchar(255),
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    local_worktree_id varchar(255),
    read_only jsonb DEFAULT '{}'::jsonb NOT NULL,
    reported_at timestamptz,
    diff_projection jsonb,
    PRIMARY KEY (id),
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE,
    FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE SET NULL
  );

  CREATE UNIQUE INDEX worktrees_instance_id_git_dir_fs_id_index ON worktrees (instance_id, git_dir_fs_id);

  CREATE UNIQUE INDEX worktrees_instance_id_id_index ON worktrees (instance_id, id);

  CREATE UNIQUE INDEX worktrees_instance_id_toplevel_fs_id_index ON worktrees (instance_id, toplevel_fs_id);

  CREATE UNIQUE INDEX worktrees_instance_local_identity ON worktrees (instance_id, local_worktree_id) WHERE (local_worktree_id IS NOT NULL);

  CREATE TABLE recall_tokens (
    id uuid DEFAULT uuidv7() NOT NULL,
    user_id uuid NOT NULL,
    parent_instance_id uuid,
    parent_session_id uuid,
    project_scope_id uuid,
    token_sha256 bytea NOT NULL,
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT recall_tokens_single_parent CHECK ((num_nonnulls(parent_instance_id, parent_session_id) = 1)),
    PRIMARY KEY (id),
    FOREIGN KEY (parent_instance_id) REFERENCES instances(id) ON DELETE RESTRICT,
    FOREIGN KEY (parent_session_id) REFERENCES user_sessions(id) ON DELETE RESTRICT,
    FOREIGN KEY (project_scope_id) REFERENCES projects(id) ON DELETE RESTRICT,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX recall_tokens_token_sha256_index ON recall_tokens (token_sha256);

  CREATE TABLE team_credentials (
    id uuid DEFAULT uuidv7() NOT NULL,
    team_id uuid NOT NULL,
    project_id uuid,
    name varchar(255) NOT NULL,
    kind varchar(255) NOT NULL,
    ciphertext bytea NOT NULL,
    rotation_required boolean DEFAULT false NOT NULL,
    lock_version bigint DEFAULT 1 NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE RESTRICT,
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX team_credentials_team_id_name_index ON team_credentials (team_id, name);

  CREATE TABLE harness_bundle_revisions (
    id uuid DEFAULT uuidv7() NOT NULL,
    team_id uuid NOT NULL,
    project_id uuid,
    revision bigint NOT NULL,
    bundle_oid varchar(255) NOT NULL,
    manifest jsonb DEFAULT '{}'::jsonb NOT NULL,
    approved_by_user_id uuid,
    approved_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    manifest_sha256 varchar(255),
    origin varchar(255) DEFAULT 'git' NOT NULL,
    note text,
    executable_change boolean DEFAULT false NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (approved_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE RESTRICT,
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX harness_bundle_revisions_team_id_revision_index ON harness_bundle_revisions (team_id, revision);

  CREATE UNIQUE INDEX harness_bundle_revisions_team_manifest ON harness_bundle_revisions (team_id, manifest_sha256) WHERE (manifest_sha256 IS NOT NULL);

  CREATE TABLE harness_artifact_approvals (
    id uuid DEFAULT uuidv7() NOT NULL,
    team_id uuid NOT NULL,
    artifact_id varchar(255) NOT NULL,
    content_sha256 varchar(255) NOT NULL,
    approved_by_user_id uuid NOT NULL,
    approved_at timestamptz DEFAULT now() NOT NULL,
    revoked_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (approved_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX harness_artifact_approvals_team_id_artifact_id_content_sha256_i ON harness_artifact_approvals (team_id, artifact_id, content_sha256);

  CREATE TABLE harness_merge_proposals (
    id uuid DEFAULT uuidv7() NOT NULL,
    team_id uuid NOT NULL,
    instance_id uuid NOT NULL,
    proposal_id varchar(255) NOT NULL,
    artifact_id varchar(255) NOT NULL,
    target_path text NOT NULL,
    bundle_revision_id uuid,
    manifest_sha256 varchar(255) NOT NULL,
    content_sha256 varchar(255) NOT NULL,
    base_content_sha256 varchar(255) DEFAULT '' NOT NULL,
    unified_diff text NOT NULL,
    managed_keys varchar(255)[] DEFAULT ARRAY[]::varchar[] NOT NULL,
    state varchar(255) DEFAULT 'pending' NOT NULL,
    consented_by_user_id uuid,
    consented_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    managed_patch text DEFAULT ''::text NOT NULL,
    preview_sha256 varchar(255) DEFAULT '' NOT NULL,
    apply_admitted_preview_sha256 varchar(255),
    apply_attempt_id varchar(255),
    applied_at timestamptz,
    CONSTRAINT harness_merge_proposals_state CHECK ((state IN ('pending', 'consented', 'applied', 'superseded'))),
    PRIMARY KEY (id),
    FOREIGN KEY (consented_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE,
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX harness_merge_proposals_instance_id_proposal_id_index ON harness_merge_proposals (instance_id, proposal_id);

  CREATE INDEX harness_merge_proposals_team_id_state_index ON harness_merge_proposals (team_id, state);

  CREATE INDEX harness_merge_proposals_team_instance_proposal ON harness_merge_proposals (team_id, instance_id, proposal_id);

  CREATE TABLE operator_alerts (
    id uuid DEFAULT uuidv7() NOT NULL,
    team_id uuid NOT NULL,
    project_id uuid,
    kind varchar(255) NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE SET NULL,
    FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE CASCADE
  );

  CREATE INDEX operator_alerts_team_id_inserted_at_index ON operator_alerts (team_id, inserted_at);
  """

  def up do
    run(@schema)

    execute(
      "CREATE TABLE schema_identity (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), fingerprint text NOT NULL)"
    )

    execute(
      "INSERT INTO schema_identity (fingerprint) VALUES ('#{SymmetryControl.SchemaIdentity.fingerprint()}')"
    )

    Oban.Migration.up()
  end

  defp run(sql), do: sql |> String.split(";\n", trim: true) |> Enum.each(&execute/1)
end
