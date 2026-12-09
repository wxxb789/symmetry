defmodule SymmetryControl.Workrooms.Support do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo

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
    :state,
    :last_turn_id
  ]

  @doc false
  def room_columns, do: @room_columns

  @spec now() :: DateTime.t()
  def now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)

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

  @spec task_id_for_room(String.t()) :: String.t() | nil
  def task_id_for_room(workroom_id) do
    from(w in "workrooms",
      where: w.id == type(^uuid!(workroom_id), :binary_id),
      select: w.task_id
    )
    |> Repo.one()
    |> uuid_string()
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

  @spec fetch_task!(String.t()) :: map()
  def fetch_task!(task_id) do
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
               state: t.state,
               number: t.number
             }
           )
         ) do
      nil -> Repo.rollback(:task_not_found)
      task -> normalize_task(task)
    end
  end

  @spec room_for_task!(String.t()) :: map()
  def room_for_task!(task_id) do
    uuid = uuid!(task_id)

    case Repo.one(
           from(w in "workrooms",
             where: w.task_id == type(^uuid, :binary_id),
             select: map(w, ^@room_columns)
           )
         ) do
      nil -> Repo.rollback(:workroom_not_found)
      room -> normalize_room(room)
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

      is_integer(Map.get(attrs, :runtime_epoch)) and Map.get(attrs, :runtime_epoch) != lease.runtime_epoch ->
        Repo.rollback(:ownership_lost)

      true ->
        :ok
    end
  end

  @spec authorize_room_member!(map(), Credential.t()) :: :ok
  def authorize_room_member!(room, %Credential{user_id: user_id}) when is_binary(user_id) do
    if room_member?(room, user_id), do: :ok, else: Repo.rollback(:unauthorized)
  end

  def authorize_room_member!(_room, _credential), do: Repo.rollback(:unauthorized)

  @spec room_member?(map(), String.t()) :: boolean()
  def room_member?(room, user_id) when is_binary(user_id) do
    team_id =
      Repo.one(
        from(p in "projects",
          where: p.id == type(^room.project_id, :binary_id),
          select: p.team_id
        )
      )

    user_team =
      Repo.one(
        from(u in "users",
          where: u.id == type(^uuid!(user_id), :binary_id),
          select: u.team_id
        )
      )

    not is_nil(team_id) and team_id == user_team
  end

  def room_member?(_room, _user_id), do: false

  @spec authorize_human!(Credential.t()) :: :ok
  def authorize_human!(%Credential{kind: :user_session}), do: :ok
  def authorize_human!(_credential), do: Repo.rollback(:unauthorized_credential_class)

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

    Repo.insert_all(
      "run_commands",
      [
        %{
          id: Ecto.UUID.dump!(id),
          run_id: Ecto.UUID.dump!(run_id),
          command_seq: seq,
          kind: kind,
          covered_room_seq: Keyword.get(opts, :covered_room_seq),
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

  defp normalize_room(room) do
    room
    |> Map.update!(:id, &uuid_string/1)
    |> Map.update!(:project_id, &uuid_string/1)
    |> Map.update!(:task_id, &uuid_string/1)
  end

  defp normalize_task(task) do
    task
    |> Map.update!(:id, &uuid_string/1)
    |> Map.update!(:project_id, &uuid_string/1)
    |> Map.update!(:driver_user_id, &uuid_string/1)
    |> Map.update!(:worktree_id, &uuid_string/1)
    |> Map.update!(:host_instance_id, &uuid_string/1)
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
