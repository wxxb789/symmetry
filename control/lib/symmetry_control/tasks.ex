defmodule SymmetryControl.Tasks do
  @moduledoc """
  The single creation seam for **Task** rows.

  Portal creation, workroom promotion, and external PR-review triggers all cross this
  function so numbering, room creation, contract revision, and initial room events stay
  identical regardless of origin.
  """

  import Ecto.Query

  alias SymmetryControl.Clock
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks.Task
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Workroom

  @origins [:portal, :promotion, :trigger]

  @lock_columns [
    :id,
    :project_id,
    :driver_user_id,
    :driver_revision,
    :execution_mode,
    :mode_generation,
    :worktree_id,
    :host_instance_id,
    :current_contract_rev,
    :check_policy_sha256,
    :gdd_base_branch,
    :active_bundle_revision_id,
    :pausing_until_stop_of_run_id,
    :pausing_until_stop_of_launch_id,
    :state,
    :number
  ]

  @type origin :: :portal | :promotion | :trigger
  @type receipt :: %{task: Task.t(), workroom: Workroom.t() | nil, event: map() | nil}

  @spec create!(origin(), map()) :: receipt()
  def create!(origin, attrs) when origin in @origins and is_map(attrs) do
    if Repo.in_transaction?() do
      insert!(origin, attrs)
    else
      # `next_project_task_number!/1` takes a `FOR UPDATE` lock and `attach_workroom!/2`
      # rolls back on a duplicate promotion, so a direct call must own a transaction
      # boundary instead of relying on every caller to open one.
      case Repo.transaction(fn -> insert!(origin, attrs) end) do
        {:ok, receipt} -> receipt
        {:error, reason} -> raise ArgumentError, "task creation rolled back: #{inspect(reason)}"
      end
    end
  end

  @doc """
  Locks one task row `FOR UPDATE` and returns its authority-bearing projection.

  Task locks are the head of the canonical `task -> room -> run` lock order used by
  driver changes, pause/take-over, admission, and GDD advancement.
  """
  @spec lock!(String.t()) :: map()
  def lock!(task_id) do
    uuid = UUID.cast!(task_id)

    case Repo.one(
           from(t in "tasks",
             where: t.id == type(^uuid, :binary_id),
             select: map(t, ^@lock_columns),
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:task_not_found)
      task -> normalize_locked(task)
    end
  end

  @doc """
  Allocates the next monotonic task number for `project_id` under a `FOR UPDATE`
  row lock on `projects`, preventing concurrent promotions or webhook deliveries
  from colliding on `tasks_project_id_number_index`.
  """
  @spec next_number!(String.t()) :: pos_integer()
  def next_number!(project_id) do
    project_uuid = UUID.cast!(project_id)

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

  @doc """
  True when the Task is bound to a registered physical worktree on a host instance.

  Product paths write both fields together only through an explicit driver-consented
  `Bind` or a Snapshot Relay rebind; no Bind path exists before `0047b`. Unbound Tasks
  refuse GDD resume and every writer admission with
  `binding_required` (D2/D7); read-only work retains its behavior.
  """
  @spec bound?(map() | nil) :: boolean()
  def bound?(%{host_instance_id: host_id, worktree_id: worktree_id}), do: is_binary(host_id) and is_binary(worktree_id)

  def bound?(_other), do: false

  defp insert!(origin, attrs) do
    project_id = attrs |> Params.get(:project_id) |> require_uuid!(:project_id)
    title = attrs |> Params.get(:title) |> require_title!()
    number = next_number!(project_id)

    task =
      Repo.insert!(%Task{
        id: Ecto.UUID.generate(),
        project_id: project_id,
        repository_id: optional_uuid(attrs, :repository_id),
        number: number,
        title: title,
        state: Params.get(attrs, :state, "open"),
        execution_mode: Params.get(attrs, :execution_mode, default_mode(origin)),
        mode_generation: Params.get(attrs, :mode_generation, 1),
        driver_user_id: optional_uuid(attrs, :driver_user_id),
        driver_revision: Params.get(attrs, :driver_revision, 1),
        host_instance_id: optional_uuid(attrs, :host_instance_id),
        worktree_id: optional_uuid(attrs, :worktree_id),
        current_contract_rev: Params.get(attrs, :current_contract_rev, 1),
        lock_version: 1,
        inserted_at: Clock.now(),
        updated_at: Clock.now()
      })

    insert_contract_revision!(task, attrs)

    workroom =
      case Params.get(attrs, :workroom, :create) do
        :none -> nil
        :create -> create_workroom!(task, attrs)
        {:attach, workroom_id} -> attach_workroom!(task, workroom_id)
      end

    event = append_event!(workroom, task, Params.get(attrs, :event))

    %{task: task, workroom: workroom, event: event}
  end

  defp default_mode(:trigger), do: "trigger"
  defp default_mode(_origin), do: "interactive"

  defp create_workroom!(task, attrs) do
    profile = Params.get(attrs, :default_agent_profile)

    Repo.insert!(%Workroom{
      id: Ecto.UUID.generate(),
      project_id: task.project_id,
      task_id: task.id,
      room_seq: 0,
      redaction_version: 0,
      epoch_id: 0,
      epoch_kind: "human",
      agent_hops_remaining: 3,
      max_agent_hops: 3,
      default_agent_profile: profile,
      lock_version: 1,
      inserted_at: Clock.now(),
      updated_at: Clock.now()
    })
  end

  defp attach_workroom!(task, workroom_id) do
    workroom_id = require_uuid!(workroom_id, :workroom_id)

    {count, _rows} =
      Repo.update_all(
        from(w in Workroom, where: w.id == type(^workroom_id, :binary_id) and is_nil(w.task_id)),
        set: [task_id: task.id, updated_at: Clock.now()]
      )

    if count != 1, do: Repo.rollback(:promotion_conflict)

    Repo.one!(from(w in Workroom, where: w.id == type(^workroom_id, :binary_id), lock: "FOR UPDATE"))
  end

  defp insert_contract_revision!(task, attrs) do
    case Params.get(attrs, :contract) do
      contract when is_binary(contract) and contract != "" ->
        Repo.insert_all("task_contract_revisions", [
          %{
            id: Ecto.UUID.dump!(Ecto.UUID.generate()),
            task_id: UUID.dump(task.id),
            revision: task.current_contract_rev,
            body: contract,
            authored_by_user_id: UUID.dump(Params.get(attrs, :author_user_id, Params.get(attrs, :driver_user_id))),
            inserted_at: Clock.now()
          }
        ])

      _other ->
        :ok
    end
  end

  defp append_event!(nil, _task, _event), do: nil

  defp append_event!(workroom, task, builder) when is_function(builder, 2) do
    append_event!(workroom, task, builder.(task, workroom))
  end

  defp append_event!(workroom, _task, event) when is_map(event) do
    EventLog.append!(%{id: workroom.id, room_seq: workroom.room_seq}, %{
      kind: Params.get(event, :kind, "system_notice"),
      author_kind: Params.get(event, :author_kind, "system"),
      author_user_id: Params.get(event, :author_user_id),
      payload: Params.get(event, :payload, %{})
    })
  end

  defp append_event!(_workroom, _task, _event), do: nil

  defp normalize_locked(task) do
    task
    |> Map.update!(:id, &UUID.string/1)
    |> Map.update!(:project_id, &UUID.string/1)
    |> Map.update!(:driver_user_id, &UUID.string/1)
    |> Map.update!(:worktree_id, &UUID.string/1)
    |> Map.update!(:host_instance_id, &UUID.string/1)
    |> Map.update!(:active_bundle_revision_id, &UUID.string/1)
    |> Map.update!(:pausing_until_stop_of_run_id, &UUID.string/1)
  end

  defp require_uuid!(nil, field), do: raise(ArgumentError, "missing #{field}")

  defp require_uuid!(value, field) do
    case UUID.cast(value) do
      {:ok, uuid} -> uuid
      :error -> raise ArgumentError, "invalid #{field}"
    end
  end

  defp optional_uuid(attrs, field) do
    case Params.get(attrs, field) do
      nil -> nil
      value -> require_uuid!(value, field)
    end
  end

  defp require_title!(title) when is_binary(title) do
    trimmed = String.trim(title)
    if trimmed == "", do: raise(ArgumentError, "missing title"), else: trimmed
  end

  defp require_title!(_title), do: raise(ArgumentError, "missing title")
end
