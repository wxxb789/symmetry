defmodule SymmetryControl.Workrooms.Support do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo

  @active_agent_run_states ["claimed", "running", "stopping"]
  @agent_run_kinds ["gdd_stage", "gate_check", "external_effect"]

  @room_columns [
    :id,
    :project_id,
    :task_id,
    :room_seq,
    :redaction_version,
    :epoch_id,
    :epoch_kind,
    :agent_hops_remaining,
    :max_agent_hops,
    :default_agent_profile,
    :lock_version
  ]

  @run_columns [
    :id,
    :execution_request_id,
    :instance_id,
    :generation,
    :claim_id,
    :access_mode,
    :epoch_id,
    :active_turn_id,
    :active_turn_steer_mode,
    :observed_room_seq,
    :started_room_seq,
    :seed_room_seq,
    :seed_sha256,
    :seed_redaction_version,
    :dispatched_turn_id,
    :dispatched_redaction_version,
    :dispatched_at,
    :state,
    :last_turn_id,
    :harness_session_id,
    :observed_native_session_id
  ]

  @doc false
  def room_columns, do: @room_columns

  @doc false
  def normalize_room(room) do
    room
    |> Map.update!(:id, &uuid_string/1)
    |> Map.update!(:project_id, &uuid_string/1)
    |> Map.update!(:task_id, &uuid_string/1)
  end

  @spec now() :: DateTime.t()
  def now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)

  @spec attr(map(), atom(), term()) :: term()
  def attr(map, key, default \\ nil) when is_map(map) do
    Map.get(map, key, Map.get(map, Atom.to_string(key), default))
  end

  @spec valid_stop_proof?(term()) :: boolean()
  def valid_stop_proof?(%{"wait_stopped" => true, "os_mechanism" => mechanism} = proof) do
    mechanism in ["windows_job_object", "linux_process_group", "systemd_scope"] and
      (is_nil(proof["launch_id"]) or (is_binary(proof["launch_id"]) and proof["launch_id"] != "")) and
      (is_nil(proof["receipt_id"]) or (is_binary(proof["receipt_id"]) and proof["receipt_id"] != "")) and
      (is_nil(proof["owner_session_id"]) or
         (is_binary(proof["owner_session_id"]) and proof["owner_session_id"] != ""))
  end

  def valid_stop_proof?(_proof), do: false

  @spec uuid!(String.t()) :: Ecto.UUID.t()
  def uuid!(value) do
    case Ecto.UUID.cast(value) do
      {:ok, uuid} -> uuid
      :error -> raise ArgumentError, "invalid UUID #{inspect(value)}"
    end
  end

  @spec cast_uuid(String.t()) :: {:ok, Ecto.UUID.t()} | :error
  def cast_uuid(value), do: Ecto.UUID.cast(value)

  @spec uuid_string(term()) :: term()
  def uuid_string(<<_::128>> = value), do: Ecto.UUID.load!(value)
  def uuid_string(value), do: value

  @spec dump_uuid(term()) :: term()
  def dump_uuid(nil), do: nil
  def dump_uuid(<<_::128>> = value), do: value
  def dump_uuid(value), do: Ecto.UUID.dump!(value)

  @spec truncate_utf8_bytes(String.t(), non_neg_integer()) :: String.t()
  def truncate_utf8_bytes(text, limit) when byte_size(text) <= limit, do: text

  def truncate_utf8_bytes(text, limit) do
    text
    |> String.to_charlist()
    |> Enum.reduce_while({[], 0}, fn char, {acc, used} ->
      size = byte_size(<<char::utf8>>)

      if used + size > limit do
        {:halt, {acc, used}}
      else
        {:cont, {[char | acc], used + size}}
      end
    end)
    |> elem(0)
    |> Enum.reverse()
    |> IO.iodata_to_binary()
  end

  @spec lock_room!(String.t()) :: map()
  def lock_room!(workroom_id) do
    uuid = uuid!(workroom_id)

    case Repo.one(
           from(w in "workrooms",
             where: w.id == type(^uuid, :binary_id),
             select: map(w, ^@room_columns),
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:workroom_not_found)
      room -> normalize_room(room)
    end
  end

  @doc """
  Acquires row locks in canonical domain order: `task` (if bound) -> `workroom` (New P2).

  Using one strict lock order across Admission, Steering, Messages, Switches,
  Driver, Approvals, Redaction, and SnapshotRelay eliminates PostgreSQL lock-inversion
  deadlocks under concurrent operator actions.
  """
  @spec lock_task_and_room!(String.t()) :: {map() | nil, map()}
  def lock_task_and_room!(workroom_id) do
    room_peek = fetch_room!(workroom_id)
    task = if room_peek.task_id, do: lock_task!(room_peek.task_id)
    room = lock_room!(room_peek.id)
    {task, room}
  end

  @spec lock_task_and_room_by_task!(String.t()) :: {map(), map()}
  def lock_task_and_room_by_task!(task_id) do
    task = lock_task!(task_id)
    room = lock_room!(room_id_for_task!(task.id))
    {task, room}
  end

  @spec lock_task_and_room_for_run!(String.t()) :: {map() | nil, map()}
  def lock_task_and_room_for_run!(run_id) do
    case Repo.one(
           from(r in "runs",
             join: e in "execution_requests",
             on: e.id == r.execution_request_id,
             where: r.id == type(^uuid!(run_id), :binary_id),
             select: e.workroom_id
           )
         ) do
      nil -> Repo.rollback(:run_not_found)
      workroom_id -> lock_task_and_room!(uuid_string(workroom_id))
    end
  end

  @spec fetch_room!(String.t()) :: map()
  def fetch_room!(workroom_id) do
    uuid = uuid!(workroom_id)

    case Repo.one(from(w in "workrooms", where: w.id == type(^uuid, :binary_id), select: map(w, ^@room_columns))) do
      nil -> Repo.rollback(:workroom_not_found)
      room -> normalize_room(room)
    end
  end

  @spec get_room(String.t()) :: map() | nil
  def get_room(workroom_id) do
    case cast_uuid(workroom_id) do
      {:ok, uuid} ->
        from(w in "workrooms", where: w.id == type(^uuid, :binary_id), select: map(w, ^@room_columns))
        |> Repo.one()
        |> case do
          nil -> nil
          room -> normalize_room(room)
        end

      :error ->
        nil
    end
  end

  @spec room_id_for_task!(String.t()) :: String.t()
  def room_id_for_task!(task_id) do
    uuid = uuid!(task_id)

    case Repo.one(from(w in "workrooms", where: w.task_id == type(^uuid, :binary_id), select: w.id)) do
      nil -> Repo.rollback(:workroom_not_found)
      id -> uuid_string(id)
    end
  end

  @spec lock_task!(String.t()) :: map()
  def lock_task!(task_id) do
    uuid = uuid!(task_id)

    case Repo.one(
           from(t in "tasks",
             where: t.id == type(^uuid, :binary_id),
             select: %{
               id: t.id,
               project_id: t.project_id,
               driver_user_id: t.driver_user_id,
               driver_revision: t.driver_revision,
               execution_mode: t.execution_mode,
               mode_generation: t.mode_generation,
               worktree_id: t.worktree_id,
               host_instance_id: t.host_instance_id,
               current_contract_rev: t.current_contract_rev,
               check_policy_sha256: t.check_policy_sha256,
               gdd_base_branch: t.gdd_base_branch,
               active_bundle_revision_id: t.active_bundle_revision_id,
               pausing_until_stop_of_run_id: t.pausing_until_stop_of_run_id,
               state: t.state,
               number: t.number
             },
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:task_not_found)
      task -> normalize_task(task)
    end
  end

  @spec lock_run!(String.t()) :: map()
  def lock_run!(run_id) do
    uuid = uuid!(run_id)

    case Repo.one(
           from(r in "runs",
             where: r.id == type(^uuid, :binary_id),
             select: map(r, ^@run_columns),
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:run_not_found)
      run -> normalize_run(run)
    end
  end

  @spec lock_request_of_run!(map()) :: map()
  def lock_request_of_run!(run) do
    case Repo.one(
           from(e in "execution_requests",
             where: e.id == type(^run.execution_request_id, :binary_id),
             select: %{
               id: e.id,
               workroom_id: e.workroom_id,
               task_id: e.task_id,
               root_request_id: e.root_request_id,
               kind: e.kind,
               disposition: e.disposition,
               access_mode: e.access_mode,
               target_agent_profile: e.target_agent_profile,
               cause_event_seq: e.cause_event_seq,
               epoch_id: e.epoch_id,
               reconcile_attempt: e.reconcile_attempt,
               current_generation: e.current_generation,
               seed_payload: e.seed_payload,
               state: e.state
             },
             lock: "FOR UPDATE"
           )
         ) do
      nil ->
        Repo.rollback(:run_not_found)

      request ->
        request
        |> Map.update!(:id, &uuid_string/1)
        |> Map.update!(:workroom_id, &uuid_string/1)
        |> Map.update!(:task_id, &uuid_string/1)
        |> Map.update!(:root_request_id, &uuid_string/1)
    end
  end

  @spec lock_run_lease!(map()) :: map() | nil
  def lock_run_lease!(run) do
    from(l in "leases",
      where: l.run_id == type(^run.id, :binary_id),
      select: %{claim_id: l.claim_id, runtime_epoch: l.runtime_epoch, expires_at: l.expires_at},
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> nil
      lease -> Map.update!(lease, :claim_id, &uuid_string/1)
    end
  end

  @spec authorize_run_owner!(map(), Credential.t()) :: :ok
  def authorize_run_owner!(run, %Credential{kind: :instance_token, instance_id: instance_id}) do
    if run.instance_id == instance_id, do: :ok, else: Repo.rollback(:unauthorized)
  end

  def authorize_run_owner!(run, %Credential{kind: :run_token, id: run_id}) do
    if run.id == run_id, do: :ok, else: Repo.rollback(:unauthorized)
  end

  def authorize_run_owner!(_run, _credential), do: Repo.rollback(:unauthorized)

  @doc """
  Verifies the daemon's durable run fence inside the current transaction.

  A stale claim id, superseded generation, or expired lease never writes room state.
  """
  @spec authorize_fence!(map(), map(), map(), map()) :: :ok
  def authorize_fence!(run, request, lease, attrs) do
    claim_id = Map.get(attrs, :claim_id, run.claim_id)
    generation = Map.get(attrs, :generation, run.generation)

    cond do
      claim_id != run.claim_id ->
        Repo.rollback(:ownership_lost)

      generation != run.generation ->
        Repo.rollback(:ownership_lost)

      request.current_generation != run.generation ->
        Repo.rollback(:ownership_lost)

      run.execution_request_id != request.id ->
        Repo.rollback(:ownership_lost)

      is_nil(lease) or lease.claim_id != run.claim_id ->
        Repo.rollback(:ownership_lost)

      DateTime.after?(now(), lease.expires_at) ->
        Repo.rollback(:lease_expired)

      is_integer(Map.get(attrs, :runtime_epoch)) and Map.get(attrs, :runtime_epoch) != lease.runtime_epoch ->
        Repo.rollback(:ownership_lost)

      true ->
        :ok
    end
  end

  @spec authorize_room_member!(map(), Credential.t()) :: :ok
  def authorize_room_member!(room, credential) do
    if room_credential_authorized?(room, credential), do: :ok, else: Repo.rollback(:unauthorized)
  end

  @spec room_credential_authorized?(map(), Credential.t()) :: boolean()
  def room_credential_authorized?(room, %Credential{kind: :user_session, user_id: user_id}) when is_binary(user_id) do
    room_member?(room, user_id)
  end

  def room_credential_authorized?(room, %Credential{kind: :instance_token, instance_id: instance_id, user_id: user_id})
      when is_binary(instance_id) and is_binary(user_id) do
    room_member?(room, user_id) and instance_active_for_room?(room, instance_id)
  end

  def room_credential_authorized?(room, %Credential{kind: :run_token, id: run_id, user_id: user_id})
      when is_binary(run_id) and is_binary(user_id) do
    room_member?(room, user_id) and run_belongs_to_room?(room.id, run_id)
  end

  # Recall MCP tokens are strictly scoped to read-only MCP recall, never Workroom Channel or mutations.
  def room_credential_authorized?(_room, _credential), do: false

  defp instance_active_for_room?(room, instance_id) do
    # An instance token may join a room in its team when it is the task's host instance,
    # owns a run in the room, or belongs to the same team (for initial writer admission).
    if is_binary(room.task_id) do
      case Repo.one(from(t in "tasks", where: t.id == type(^room.task_id, :binary_id), select: t.host_instance_id)) do
        nil ->
          true

        host_id ->
          uuid_string(host_id) == instance_id or
            Repo.exists?(
              from(r in "runs",
                join: e in "execution_requests",
                on: e.id == r.execution_request_id,
                where:
                  e.workroom_id == type(^room.id, :binary_id) and
                    r.instance_id == type(^instance_id, :binary_id)
              )
            )
      end
    else
      true
    end
  end

  defp run_belongs_to_room?(room_id, run_id) do
    case cast_uuid(run_id) do
      {:ok, uuid} ->
        Repo.exists?(
          from(r in "runs",
            join: e in "execution_requests",
            on: e.id == r.execution_request_id,
            where: r.id == type(^uuid, :binary_id) and e.workroom_id == type(^room_id, :binary_id)
          )
        )

      :error ->
        false
    end
  end

  @spec room_member?(map(), String.t()) :: boolean()
  def room_member?(%{project_id: project_id}, user_id) when is_binary(user_id) do
    project_member?(project_id, user_id)
  end

  def room_member?(_room, _user_id), do: false

  @spec project_member?(String.t(), String.t()) :: boolean()
  def project_member?(project_id, user_id) when is_binary(project_id) and is_binary(user_id) do
    Repo.exists?(
      from(p in "projects",
        join: u in "users",
        on: u.team_id == p.team_id,
        where: p.id == type(^project_id, :binary_id) and u.id == type(^uuid!(user_id), :binary_id)
      )
    )
  end

  def project_member?(_project_id, _user_id), do: false

  @doc """
  Shared authority check for active snapshot relay reservations (R3 New P1).

  Any `reserved` or `rolling_back` transfer on either source or target worktree blocks writer
  admission and writer claims until explicitly settled (`transferred` / `aborted`)
  — NOT merely until `expires_at`, so recovery/rollback stays fenced!
  """
  @spec relay_reserved?(String.t() | binary(), String.t() | binary(), String.t() | nil) :: boolean()
  def relay_reserved?(instance_id, worktree_id, exclude_transfer_id \\ nil) do
    inst_bin = dump_uuid(instance_id)
    wt_bin = dump_uuid(worktree_id)

    query =
      from(t in "worktree_relay_transfers",
        where:
          t.state in ["reserved", "rolling_back"] and
            ((t.source_instance_id == ^inst_bin and t.source_worktree_id == ^wt_bin) or
               (t.target_instance_id == ^inst_bin and t.verified_target_worktree_id == ^wt_bin))
      )

    query =
      if is_binary(exclude_transfer_id) and exclude_transfer_id != "" do
        where(query, [t], t.id != ^dump_uuid(exclude_transfer_id))
      else
        query
      end

    Repo.exists?(query)
  end

  @spec authorize_driver!(map() | nil, Credential.t()) :: :ok
  def authorize_driver!(nil, _credential), do: :ok

  def authorize_driver!(%{driver_user_id: driver_user_id}, %Credential{user_id: user_id}) do
    if driver_user_id == user_id, do: :ok, else: Repo.rollback(:driver_required)
  end

  @doc """
  Authorizes a GDD intent producer for `task`: the instance must belong to the
  task's project team and either host the task or own an active agent run on it.
  """
  @spec authorize_task_instance!(map(), Credential.t()) :: :ok
  def authorize_task_instance!(task, %Credential{kind: :instance_token, instance_id: instance_id})
      when is_binary(instance_id) do
    cond do
      not instance_member_of_task_team?(task, instance_id) -> Repo.rollback(:unauthorized)
      task.host_instance_id == instance_id -> :ok
      owns_active_agent_run?(task.id, instance_id) -> :ok
      true -> Repo.rollback(:unauthorized)
    end
  end

  def authorize_task_instance!(_task, _credential), do: Repo.rollback(:unauthorized_credential_class)

  defp instance_member_of_task_team?(task, instance_id) do
    Repo.exists?(
      from(p in "projects",
        join: u in "users",
        on: u.team_id == p.team_id,
        join: i in "instances",
        on: i.owner_user_id == u.id,
        where: p.id == type(^task.project_id, :binary_id) and i.id == type(^instance_id, :binary_id)
      )
    )
  end

  defp owns_active_agent_run?(task_id, instance_id) do
    Repo.exists?(
      from(r in "runs",
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where:
          e.task_id == type(^task_id, :binary_id) and r.instance_id == type(^instance_id, :binary_id) and
            e.kind in ^@agent_run_kinds and r.state in ^@active_agent_run_states
      )
    )
  end

  @spec next_command_seq!(String.t()) :: integer()
  def next_command_seq!(run_id) do
    current =
      Repo.one(
        from(c in "run_commands",
          where: c.run_id == type(^uuid!(run_id), :binary_id),
          select: max(c.command_seq)
        )
      )

    (current || 0) + 1
  end

  @spec insert_command!(String.t(), String.t(), keyword()) :: map()
  def insert_command!(run_id, kind, opts) do
    id = Ecto.UUID.generate()
    seq = next_command_seq!(run_id)
    target_turn_id = Keyword.get(opts, :target_turn_id)

    Repo.insert_all(
      "run_commands",
      [
        %{
          id: Ecto.UUID.dump!(id),
          run_id: Ecto.UUID.dump!(run_id),
          command_seq: seq,
          kind: kind,
          covered_room_seq: Keyword.get(opts, :covered_room_seq),
          target_turn_id: target_turn_id,
          payload: Keyword.get(opts, :payload, %{}),
          state: "pending"
        }
      ],
      returning: [:id, :command_seq]
    )

    %{
      id: id,
      run_id: run_id,
      command_seq: seq,
      kind: kind,
      covered_room_seq: Keyword.get(opts, :covered_room_seq),
      target_turn_id: target_turn_id,
      payload: Keyword.get(opts, :payload, %{})
    }
  end

  @spec insert_request!(map()) :: String.t()
  def insert_request!(attrs) do
    id = Ecto.UUID.generate()

    Repo.insert_all(
      "execution_requests",
      [
        %{
          id: Ecto.UUID.dump!(id),
          workroom_id: Ecto.UUID.dump!(attrs.workroom_id),
          task_id: dump_uuid(attrs[:task_id]),
          root_request_id: dump_uuid(attrs[:root_request_id]),
          kind: attrs.kind,
          stage: attrs[:stage],
          disposition: attrs.disposition,
          access_mode: Map.get(attrs, :access_mode, "writer"),
          target_agent_profile: attrs[:target_agent_profile],
          cause_event_seq: attrs.cause_event_seq,
          epoch_id: attrs.epoch_id,
          reconcile_attempt: Map.get(attrs, :reconcile_attempt, 0),
          seed_payload: attrs[:seed_payload],
          state: Map.get(attrs, :state, "pending")
        }
      ],
      on_conflict: :nothing,
      returning: [:id]
    )

    case Repo.one(
           from(e in "execution_requests",
             where:
               e.workroom_id == type(^attrs.workroom_id, :binary_id) and
                 e.cause_event_seq == ^attrs.cause_event_seq and
                 e.target_agent_profile == ^attrs[:target_agent_profile] and
                 e.reconcile_attempt == ^Map.get(attrs, :reconcile_attempt, 0),
             select: e.id
           )
         ) do
      nil -> id
      <<_::128>> = stored -> uuid_string(stored)
    end
  end

  @spec active_writer_run(map(), String.t() | nil) :: map() | nil
  def active_writer_run(room, target) do
    scope =
      from(r in "runs",
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where:
          e.workroom_id == type(^room.id, :binary_id) and r.state in ["claimed", "running", "stopping"] and
            r.access_mode == "writer" and not is_nil(r.active_turn_id),
        order_by: [desc: r.inserted_at],
        limit: 1,
        select: %{
          id: r.id,
          instance_id: r.instance_id,
          claim_id: r.claim_id,
          generation: r.generation,
          active_turn_id: r.active_turn_id,
          active_turn_steer_mode: r.active_turn_steer_mode,
          target_agent_profile: e.target_agent_profile,
          request_id: e.id,
          current_generation: e.current_generation
        }
      )

    scope
    |> maybe_target(target)
    |> Repo.one()
    |> case do
      nil ->
        nil

      run ->
        run
        |> Map.update!(:id, &uuid_string/1)
        |> Map.update!(:instance_id, &uuid_string/1)
        |> Map.update!(:claim_id, &uuid_string/1)
        |> Map.update!(:request_id, &uuid_string/1)
    end
  end

  defp maybe_target(query, nil), do: query
  defp maybe_target(query, target), do: where(query, [r, e], e.target_agent_profile == ^target)

  @spec update_run!(String.t(), keyword()) :: :ok
  def update_run!(run_id, changes) do
    Repo.update_all(
      from(r in "runs", where: r.id == type(^uuid!(run_id), :binary_id)),
      set: Keyword.put(changes, :updated_at, now())
    )

    :ok
  end

  @spec update_request!(String.t(), keyword()) :: :ok
  def update_request!(request_id, changes) do
    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^uuid!(request_id), :binary_id)),
      set: Keyword.put(changes, :updated_at, now())
    )

    :ok
  end

  @spec lookup_mutation_receipt(String.t(), String.t(), String.t(), String.t() | nil, binary()) ::
          :none | {:replay, map()} | :conflict
  def lookup_mutation_receipt(_workroom_id, _user_id, _kind, nil, _digest), do: :none
  def lookup_mutation_receipt(_workroom_id, _user_id, _kind, "", _digest), do: :none

  def lookup_mutation_receipt(workroom_id, user_id, kind, client_command_id, digest) when is_binary(client_command_id) do
    case Repo.one(
           from(m in "workroom_mutation_receipts",
             where:
               m.workroom_id == type(^uuid!(workroom_id), :binary_id) and
                 m.actor_user_id == type(^uuid!(user_id), :binary_id) and
                 m.command_kind == ^kind and
                 m.client_command_id == ^client_command_id,
             select: %{request_sha256: m.request_sha256, response: m.response},
             lock: "FOR UPDATE"
           )
         ) do
      nil ->
        :none

      %{request_sha256: stored, response: response} ->
        if byte_size(stored) == byte_size(digest) and
             SymmetryControl.Accounts.Token.secure_compare(stored, digest) do
          {:replay, response}
        else
          :conflict
        end
    end
  end

  @spec store_mutation_receipt!(String.t(), String.t(), String.t(), String.t() | nil, binary(), map()) :: :ok
  def store_mutation_receipt!(_workroom_id, _user_id, _kind, nil, _digest, _response), do: :ok
  def store_mutation_receipt!(_workroom_id, _user_id, _kind, "", _digest, _response), do: :ok

  def store_mutation_receipt!(workroom_id, user_id, kind, client_command_id, digest, response)
      when is_binary(client_command_id) do
    Repo.insert_all(
      "workroom_mutation_receipts",
      [
        %{
          workroom_id: Ecto.UUID.dump!(uuid!(workroom_id)),
          actor_user_id: Ecto.UUID.dump!(uuid!(user_id)),
          command_kind: kind,
          client_command_id: client_command_id,
          request_sha256: digest,
          response: response
        }
      ],
      on_conflict: :nothing
    )

    :ok
  end

  @spec exact_integer(term(), integer()) :: {:ok, integer()} | :error
  def exact_integer(value, min) when is_integer(value) and value >= min and value <= 9_007_199_254_740_991 do
    {:ok, value}
  end

  def exact_integer(value, min) when is_float(value) do
    truncated = trunc(value)

    if truncated == value and truncated >= min and truncated <= 9_007_199_254_740_991 do
      {:ok, truncated}
    else
      :error
    end
  end

  def exact_integer(_value, _min), do: :error

  defp normalize_task(task) do
    task
    |> Map.update!(:id, &uuid_string/1)
    |> Map.update!(:project_id, &uuid_string/1)
    |> Map.update!(:driver_user_id, &uuid_string/1)
    |> Map.update!(:worktree_id, &uuid_string/1)
    |> Map.update!(:host_instance_id, &uuid_string/1)
    |> Map.update!(:active_bundle_revision_id, &uuid_string/1)
    |> Map.update!(:pausing_until_stop_of_run_id, &uuid_string/1)
  end

  @doc """
  Allocates the next monotonic task number for `project_id` under a `FOR UPDATE`
  row lock on `projects`, preventing concurrent promotions or webhook deliveries
  from colliding on `tasks_project_id_number_index`.
  """
  @spec next_project_task_number!(String.t()) :: pos_integer()
  def next_project_task_number!(project_id) do
    project_uuid = uuid!(project_id)

    project =
      Repo.one(
        from(p in "projects",
          where: p.id == type(^project_uuid, :binary_id),
          select: %{id: p.id},
          lock: "FOR UPDATE"
        )
      )

    if is_nil(project), do: Repo.rollback(:project_not_found)

    from(t in "tasks",
      where: t.project_id == type(^project_uuid, :binary_id),
      select: max(t.number)
    )
    |> Repo.one()
    |> Kernel.||(0)
    |> Kernel.+(1)
  end

  defp normalize_run(run) do
    %{
      run
      | id: uuid_string(run.id),
        execution_request_id: uuid_string(run.execution_request_id),
        instance_id: uuid_string(run.instance_id),
        claim_id: uuid_string(run.claim_id)
    }
  end
end
