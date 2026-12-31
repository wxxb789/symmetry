defmodule SymmetryControl.Repo.Migrations.TasksAndWorkrooms do
  @moduledoc """
  Schema baseline: tasks and the ordered collaboration stream of their Workrooms.

  There is no upgrade chain before 1.0 (ADR 0006): change the schema by editing this
  baseline, then run `mix ecto.reset`.
  """

  use Ecto.Migration

  @schema ~S"""
  CREATE TABLE tasks (
    id uuid DEFAULT uuidv7() NOT NULL,
    project_id uuid NOT NULL,
    repository_id uuid,
    number bigint NOT NULL,
    title varchar(255) NOT NULL,
    state varchar(255) DEFAULT 'open' NOT NULL,
    execution_mode varchar(255) DEFAULT 'interactive' NOT NULL,
    mode_generation bigint DEFAULT 1 NOT NULL,
    driver_user_id uuid,
    driver_revision bigint DEFAULT 1 NOT NULL,
    host_instance_id uuid,
    worktree_id uuid,
    current_contract_rev integer DEFAULT 1 NOT NULL,
    lock_version bigint DEFAULT 1 NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    check_policy_sha256 bytea,
    gdd_base_branch varchar(255),
    active_bundle_revision_id uuid,
    CONSTRAINT tasks_execution_mode_check CHECK ((execution_mode IN ('interactive', 'gdd', 'trigger'))),
    PRIMARY KEY (id),
    FOREIGN KEY (active_bundle_revision_id) REFERENCES harness_bundle_revisions(id) ON DELETE SET NULL,
    FOREIGN KEY (driver_user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (host_instance_id) REFERENCES instances(id) ON DELETE SET NULL,
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE RESTRICT,
    FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE SET NULL,
    FOREIGN KEY (worktree_id) REFERENCES worktrees(id) ON DELETE SET NULL
  );

  CREATE UNIQUE INDEX tasks_project_id_number_index ON tasks (project_id, number);

  CREATE TABLE task_contract_revisions (
    id uuid DEFAULT uuidv7() NOT NULL,
    task_id uuid NOT NULL,
    revision integer NOT NULL,
    body text NOT NULL,
    authored_by_user_id uuid,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (authored_by_user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX task_contract_revisions_task_id_revision_index ON task_contract_revisions (task_id, revision);

  CREATE TABLE task_plan_items (
    id uuid DEFAULT uuidv7() NOT NULL,
    task_id uuid NOT NULL,
    item_key text NOT NULL,
    title text NOT NULL,
    state varchar(255) DEFAULT 'pending' NOT NULL,
    ordinal integer DEFAULT 0 NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT task_plan_items_state_check CHECK ((state IN ('pending', 'in_progress', 'done', 'blocked'))),
    PRIMARY KEY (id),
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX task_plan_items_task_id_item_key_index ON task_plan_items (task_id, item_key);

  CREATE TABLE task_pinned_artifacts (
    id uuid DEFAULT uuidv7() NOT NULL,
    task_id uuid NOT NULL,
    artifact_key text NOT NULL,
    title text NOT NULL,
    kind varchar(255) DEFAULT 'note' NOT NULL,
    uri text,
    sha256 varchar(255),
    metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX task_pinned_artifacts_task_id_artifact_key_index ON task_pinned_artifacts (task_id, artifact_key);

  CREATE TABLE workrooms (
    id uuid DEFAULT uuidv7() NOT NULL,
    project_id uuid NOT NULL,
    task_id uuid,
    room_seq bigint DEFAULT 0 NOT NULL,
    redaction_version bigint DEFAULT 0 NOT NULL,
    epoch_id bigint DEFAULT 0 NOT NULL,
    epoch_kind varchar(255) DEFAULT 'human' NOT NULL,
    agent_hops_remaining integer DEFAULT 3 NOT NULL,
    max_agent_hops integer DEFAULT 3 NOT NULL,
    default_agent_profile varchar(255),
    lock_version bigint DEFAULT 1 NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    state_version bigint DEFAULT 0 NOT NULL,
    CONSTRAINT workrooms_epoch_kind_check CHECK ((epoch_kind IN ('human', 'automation'))),
    CONSTRAINT workrooms_hop_bound_check CHECK ((((max_agent_hops >= 0) AND (max_agent_hops <= 8)) AND (agent_hops_remaining >= 0))),
    PRIMARY KEY (id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE RESTRICT,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE SET NULL
  );

  CREATE UNIQUE INDEX workrooms_task_id_index ON workrooms (task_id);

  CREATE TABLE room_events (
    workroom_id uuid NOT NULL,
    seq bigint NOT NULL,
    id uuid DEFAULT uuidv7() NOT NULL,
    kind varchar(255) NOT NULL,
    thread_id uuid,
    client_msg_id varchar(255),
    author_kind varchar(255) NOT NULL,
    author_user_id uuid,
    author_agent_profile varchar(255),
    source_run_id uuid,
    source_turn_id text,
    archive_turn_id uuid,
    archive_session_id uuid,
    archive_incarnation_seq integer,
    archive_turn_seq integer,
    is_quarantined boolean DEFAULT false NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    occurred_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT room_events_author_kind_check CHECK ((author_kind IN ('user', 'agent', 'system'))),
    CONSTRAINT room_events_positive_archive_coords_check CHECK ((((archive_incarnation_seq IS NULL) OR (archive_incarnation_seq > 0)) AND ((archive_turn_seq IS NULL) OR (archive_turn_seq > 0)))),
    PRIMARY KEY (workroom_id, seq),
    FOREIGN KEY (author_user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (workroom_id) REFERENCES workrooms(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX room_events_id_index ON room_events (id);

  CREATE UNIQUE INDEX room_events_workroom_id_author_user_id_client_msg_id_index ON room_events (workroom_id, author_user_id, client_msg_id);

  CREATE INDEX room_events_workroom_id_occurred_at_index ON room_events (workroom_id, occurred_at);

  CREATE TABLE threads (
    id uuid DEFAULT uuidv7() NOT NULL,
    workroom_id uuid NOT NULL,
    root_event_seq bigint NOT NULL,
    title text,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (workroom_id) REFERENCES workrooms(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX threads_workroom_id_root_event_seq_index ON threads (workroom_id, root_event_seq);

  CREATE TABLE thread_subscriptions (
    thread_id uuid NOT NULL,
    user_id uuid NOT NULL,
    notified_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (thread_id, user_id),
    FOREIGN KEY (thread_id) REFERENCES threads(id) ON DELETE CASCADE,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
  );

  CREATE TABLE user_inbox_items (
    id uuid DEFAULT uuidv7() NOT NULL,
    user_id uuid NOT NULL,
    workroom_id uuid NOT NULL,
    thread_id uuid,
    event_seq bigint NOT NULL,
    kind varchar(255) DEFAULT 'thread_reply' NOT NULL,
    read_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (id),
    FOREIGN KEY (thread_id) REFERENCES threads(id) ON DELETE CASCADE,
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    FOREIGN KEY (workroom_id) REFERENCES workrooms(id) ON DELETE CASCADE
  );

  CREATE INDEX user_inbox_items_user_id_read_at_inserted_at_index ON user_inbox_items (user_id, read_at, inserted_at);

  CREATE UNIQUE INDEX user_inbox_items_user_id_workroom_id_event_seq_index ON user_inbox_items (user_id, workroom_id, event_seq);

  CREATE TABLE workroom_mutation_receipts (
    workroom_id uuid NOT NULL,
    actor_user_id uuid NOT NULL,
    command_kind varchar(255) NOT NULL,
    client_command_id varchar(255) NOT NULL,
    request_sha256 bytea NOT NULL,
    response jsonb NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (workroom_id, actor_user_id, command_kind, client_command_id),
    FOREIGN KEY (actor_user_id) REFERENCES users(id) ON DELETE CASCADE,
    FOREIGN KEY (workroom_id) REFERENCES workrooms(id) ON DELETE CASCADE
  );
  """

  def up, do: run(@schema)

  defp run(sql), do: sql |> String.split(";\n", trim: true) |> Enum.each(&execute/1)
end
