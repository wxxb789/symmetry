defmodule SymmetryControl.Tasks do
  @moduledoc """
  The single creation seam for **Task** rows.

  Portal creation, workroom promotion, and external PR-review triggers all cross this
  function so numbering, room creation, contract revision, and initial room events stay
  identical regardless of origin.
  """

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks.Task
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support
  alias SymmetryControl.Workrooms.Workroom

  @origins [:portal, :promotion, :trigger]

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

  defp insert!(origin, attrs) do
    project_id = attrs |> Support.attr(:project_id) |> require_uuid!(:project_id)
    title = attrs |> Support.attr(:title) |> require_title!()
    number = Support.next_project_task_number!(project_id)

    task =
      Repo.insert!(%Task{
        id: Ecto.UUID.generate(),
        project_id: project_id,
        repository_id: optional_uuid(attrs, :repository_id),
        number: number,
        title: title,
        state: Support.attr(attrs, :state, "open"),
        execution_mode: Support.attr(attrs, :execution_mode, default_mode(origin)),
        mode_generation: Support.attr(attrs, :mode_generation, 1),
        driver_user_id: optional_uuid(attrs, :driver_user_id),
        driver_revision: Support.attr(attrs, :driver_revision, 1),
        host_instance_id: optional_uuid(attrs, :host_instance_id),
        worktree_id: optional_uuid(attrs, :worktree_id),
        current_contract_rev: Support.attr(attrs, :current_contract_rev, 1),
        lock_version: 1,
        inserted_at: Support.now(),
        updated_at: Support.now()
      })

    insert_contract_revision!(task, attrs)

    workroom =
      case Support.attr(attrs, :workroom, :create) do
        :none -> nil
        :create -> create_workroom!(task, attrs)
        {:attach, workroom_id} -> attach_workroom!(task, workroom_id)
      end

    event = append_event!(workroom, task, Support.attr(attrs, :event))

    %{task: task, workroom: workroom, event: event}
  end

  defp default_mode(:trigger), do: "trigger"
  defp default_mode(_origin), do: "interactive"

  defp create_workroom!(task, attrs) do
    profile = Support.attr(attrs, :default_agent_profile)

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
      inserted_at: Support.now(),
      updated_at: Support.now()
    })
  end

  defp attach_workroom!(task, workroom_id) do
    workroom_id = require_uuid!(workroom_id, :workroom_id)

    {count, _rows} =
      Repo.update_all(
        from(w in Workroom, where: w.id == type(^workroom_id, :binary_id) and is_nil(w.task_id)),
        set: [task_id: task.id, updated_at: Support.now()]
      )

    if count != 1, do: Repo.rollback(:promotion_conflict)

    Repo.one!(from(w in Workroom, where: w.id == type(^workroom_id, :binary_id), lock: "FOR UPDATE"))
  end

  defp insert_contract_revision!(task, attrs) do
    case Support.attr(attrs, :contract) do
      contract when is_binary(contract) and contract != "" ->
        Repo.insert_all("task_contract_revisions", [
          %{
            id: Ecto.UUID.dump!(Ecto.UUID.generate()),
            task_id: UUID.dump(task.id),
            revision: task.current_contract_rev,
            body: contract,
            authored_by_user_id:
              UUID.dump(Support.attr(attrs, :author_user_id, Support.attr(attrs, :driver_user_id))),
            inserted_at: Support.now()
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
      kind: Support.attr(event, :kind, "system_notice"),
      author_kind: Support.attr(event, :author_kind, "system"),
      author_user_id: Support.attr(event, :author_user_id),
      payload: Support.attr(event, :payload, %{})
    })
  end

  defp append_event!(_workroom, _task, _event), do: nil

  defp require_uuid!(nil, field), do: raise(ArgumentError, "missing #{field}")

  defp require_uuid!(value, field) do
    case UUID.cast(value) do
      {:ok, uuid} -> uuid
      :error -> raise ArgumentError, "invalid #{field}"
    end
  end

  defp optional_uuid(attrs, field) do
    case Support.attr(attrs, field) do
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
