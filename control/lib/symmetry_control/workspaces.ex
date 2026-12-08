defmodule SymmetryControl.Workspaces do
  @moduledoc """
  Project, engineering-resource, and work-item boundaries for the web portal.

  Execution remains owned by `SymmetryControl.Orchestration`; a work item links
  to one durable orchestration task whose generations retain the run history.
  """

  import Ecto.Query

  alias SymmetryControl.Orchestration
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.Schemas.VersionedChangeset
  alias SymmetryControl.Workspaces.Execution
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.Resources
  alias SymmetryControl.Workspaces.Support
  alias SymmetryControl.Workspaces.WorkItem

  @active_execution_states [
    "queued",
    "assigned",
    "claimed",
    "running",
    "paused",
    "waiting_for_input",
    "cancelling"
  ]
  @execution_defining_fields [
    :title,
    :description,
    :assignee_type,
    :assignee_name,
    :agent_profile,
    :workspace,
    :repository,
    :repository_resource_id,
    :ci_resource_id,
    :branch,
    :pull_request_url
  ]

  @spec create_project(map()) :: {:ok, Project.t()} | {:error, Ecto.Changeset.t()}
  def create_project(attrs) when is_map(attrs) do
    %Project{}
    |> Project.changeset(attrs)
    |> Repo.insert()
  end

  @spec update_project(Ecto.UUID.t(), map()) ::
          {:ok, Project.t()}
          | {:error, :not_found | :invalid_request | :stale | Ecto.Changeset.t()}
  def update_project(project_id, attrs) when is_map(attrs) do
    Support.run_uuid_transaction(project_id, fn ->
      project = Support.lock_project(project_id)

      with {:ok, attrs} <- Support.expect_version(project, attrs),
           :ok <- project_mutation_allowed(project, attrs),
           changeset = Project.update_changeset(project, attrs),
           :ok <- project_archive_allowed(project, changeset) do
        Support.update_versioned_or_rollback(changeset)
      else
        {:error, reason} -> Repo.rollback(reason)
      end
    end)
  end

  @spec create_resource(Ecto.UUID.t(), map()) ::
          {:ok, ProjectResource.t()} | {:error, :not_found | Ecto.Changeset.t()}
  defdelegate create_resource(project_id, attrs), to: Resources

  @spec update_resource(Ecto.UUID.t(), map()) ::
          {:ok, ProjectResource.t()} | {:error, :not_found | Ecto.Changeset.t()}
  defdelegate update_resource(resource_id, attrs), to: Resources

  @spec delete_resource(Ecto.UUID.t(), pos_integer()) ::
          {:ok, ProjectResource.t()} | {:error, :not_found | :invalid_request | :stale}
  defdelegate delete_resource(resource_id, expected_version), to: Resources

  @spec create_work_item(Ecto.UUID.t(), map()) ::
          {:ok, WorkItem.t()}
          | {:replayed, WorkItem.t()}
          | {:error, :not_found | :invalid_request | Ecto.Changeset.t()}
  def create_work_item(project_id, attrs) when is_map(attrs) do
    with true <- Support.valid_uuid?(project_id),
         {:ok, creation_id} <- work_item_creation_id(attrs) do
      # The project row is locked FOR UPDATE, which serializes same-project creates, so the
      # identity lookup below cannot race another create carrying the same identity.
      fn ->
        project = Support.lock_project(project_id)
        project |> Support.ensure_active_project() |> Support.require_ok!()

        case find_work_item_by_creation_id(project.id, creation_id) do
          {:replayed, existing} ->
            {:replayed, existing}

          nil ->
            attrs =
              attrs
              |> normalize_work_item_attrs(project)
              |> put_creation_id(creation_id)
              |> VersionedChangeset.put_attr(
                :position,
                next_position(project.id, work_item_status(attrs))
              )

            changeset =
              project
              |> Ecto.build_assoc(:work_items)
              |> WorkItem.changeset(attrs)
              |> validate_work_item_resources(project.id)

            {:created, changeset |> Repo.insert() |> Support.unwrap_or_rollback()}
        end
      end
      |> Repo.transaction()
      |> unwrap_creation_transaction()
    else
      false -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  @spec update_work_item(Ecto.UUID.t(), map()) ::
          {:ok, WorkItem.t()} | {:error, :not_found | Ecto.Changeset.t()}
  def update_work_item(work_item_id, attrs) when is_map(attrs) do
    if Support.valid_uuid?(work_item_id) do
      with {:ok, work_item} <- Support.fetch(WorkItem, work_item_id),
           :ok <- Support.ensure_legacy_work_item(work_item) do
        Repo.transaction(fn ->
          work_item = Support.lock_work_item_with_project(work_item_id)
          work_item.project |> Support.ensure_active_project() |> Support.require_ok!()

          with {:ok, attrs} <- Support.expect_version(work_item, attrs),
               :ok <- Support.ensure_legacy_work_item(work_item),
               changeset =
                 WorkItem.update_changeset(
                   work_item,
                   attrs
                   |> Map.drop([:project_id, "project_id"])
                   |> normalize_work_item_attrs(work_item.project, work_item)
                 ),
               :ok <- provider_owned_fields_editable(work_item, changeset),
               :ok <- execution_fields_editable(work_item, changeset) do
            changeset
            |> validate_work_item_resources(work_item.project_id)
            |> VersionedChangeset.update_with_stale_error()
            |> Support.unwrap_or_rollback()
          else
            {:error, reason} -> Repo.rollback(reason)
          end
        end)
      end
    else
      {:error, :not_found}
    end
  end

  @spec move_work_item(Ecto.UUID.t(), map()) ::
          {:ok, WorkItem.t()}
          | {:error, :not_found | :invalid_request | :stale | Ecto.Changeset.t()}
  def move_work_item(work_item_id, attrs) when is_map(attrs) do
    with {:ok, expected_version} <- VersionedChangeset.expected_version(attrs),
         {:ok, status} <- work_item_move_status(attrs),
         {:ok, before_id} <-
           optional_uuid(Support.attr_value(attrs, :before_id, nil)),
         true <- Support.valid_uuid?(work_item_id),
         {:ok, work_item} <- Support.fetch(WorkItem, work_item_id),
         :ok <- Support.ensure_legacy_work_item(work_item) do
      Repo.transaction(fn ->
        project_id = Support.work_item_project_id(work_item_id)
        project = Support.lock_project(project_id)
        project |> Support.ensure_active_project() |> Support.require_ok!()

        locked_items =
          Repo.all(
            from item in WorkItem, where: item.project_id == ^project_id, order_by: [asc: item.id], lock: "FOR UPDATE"
          )

        work_item = Enum.find(locked_items, &(&1.id == work_item_id)) || Repo.rollback(:not_found)

        work_item |> Support.ensure_legacy_work_item() |> Support.require_ok!()
        if work_item.lock_version != expected_version, do: Repo.rollback(:stale)

        items = Enum.sort_by(locked_items, &{&1.position, &1.number, &1.id})

        target_items =
          items |> Enum.filter(&(&1.status == status and &1.id != work_item.id)) |> insert_before(work_item, before_id)

        source_items =
          if work_item.status == status,
            do: [],
            else: Enum.filter(items, &(&1.status == work_item.status and &1.id != work_item.id))

        persist_positions(source_items, work_item.status)
        persist_positions(target_items, status)

        Repo.get!(WorkItem, work_item.id)
      end)
    else
      false -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  @spec workspace_snapshot(Ecto.UUID.t() | nil) :: {:ok, map()} | {:error, :not_found}
  def workspace_snapshot(selected_project_id \\ nil) do
    projects =
      Project
      |> order_by([project], asc: project.status, asc: project.name, asc: project.id)
      |> Repo.all()

    selected_project = select_project(projects, selected_project_id)

    case {projects, selected_project} do
      {[], nil} ->
        {:ok, %{projects: [], selected_project: nil, resources: [], work_items: []}}

      {_, nil} ->
        {:error, :not_found}

      {_, project} ->
        project = hydrate_project(project)
        projects = Enum.map(projects, &if(&1.id == project.id, do: project, else: &1))

        {:ok,
         %{
           projects: projects,
           selected_project: project,
           resources: project.resources,
           work_items: project.work_items
         }}
    end
  end

  @spec launch_work_item(Ecto.UUID.t()) ::
          {:ok, map(), :created | :replayed} | {:error, atom() | Ecto.Changeset.t()}
  def launch_work_item(work_item_id), do: Execution.launch_work_item(work_item_id, "server", [])

  @spec launch_work_item(Ecto.UUID.t(), String.t()) ::
          {:ok, map(), :created | :replayed} | {:error, atom() | Ecto.Changeset.t()}
  def launch_work_item(work_item_id, action_id), do: Execution.launch_work_item(work_item_id, action_id, [])

  @spec launch_work_item(Ecto.UUID.t(), String.t(), keyword()) ::
          {:ok, map(), :created | :replayed} | {:error, atom() | Ecto.Changeset.t()}
  defdelegate launch_work_item(work_item_id, action_id, opts), to: Execution

  @spec cancel_work_item(Ecto.UUID.t(), non_neg_integer(), String.t()) ::
          {:ok, map(), :created | :replayed} | {:error, atom()}
  defdelegate cancel_work_item(work_item_id, generation, action_id), to: Execution

  @spec provide_work_item_input(Ecto.UUID.t(), map(), Ecto.UUID.t(), String.t()) ::
          {:ok, map(), :created | :replayed} | {:error, atom()}
  defdelegate provide_work_item_input(work_item_id, input, waiting_transition_id, action_id),
    to: Execution

  @spec retry_work_item(Ecto.UUID.t(), non_neg_integer(), String.t()) ::
          {:ok, map(), :created | :replayed} | {:error, atom() | Ecto.Changeset.t()}
  defdelegate retry_work_item(work_item_id, generation, action_id), to: Execution

  @doc """
  The binding a retried generation is re-admitted with: the work item's (or the
  project default) agent profile and workspace plus the capability requirement
  its provider-bound resources derive, with `supervisory_control: true`
  restored when the attempt being replaced required it.

  `retry_work_item/3` rebuilds the next generation from the corrected work item
  through `execution_attrs/1`, and `retry_task/4` re-applies the same
  supervisory fence on the locked task row; a reader asking whether assignment
  could serve that generation (the served retry control, in the workspace read
  and the command responses) resolves the same values here instead of the
  failed task row's.

  A work item whose project is not loaded resolves only its own values: a blank
  agent profile or workspace then matches no runtime, so the served retry gate
  fails closed instead of raising on the missing association.
  """
  @spec retry_binding(WorkItem.t(), map() | nil) :: %{
          agent_profile: String.t() | nil,
          workspace: String.t() | nil,
          required_capabilities: map()
        }
  defdelegate retry_binding(work_item, current_required_capabilities \\ nil), to: Execution

  @doc """
  The re-admission binding a retry of `task` would apply to `work_item`: the
  work item's corrected binding (`retry_binding/2`, including the attempt's
  supervisory requirement) tagged with the task being replaced.

  The workspace read and the command responses resolve the served retry gate
  from this value, so both answer the same binding the retry would apply.
  """
  @spec retry_binding_for(Task.t(), WorkItem.t()) :: Orchestration.retry_binding()
  defdelegate retry_binding_for(task, work_item), to: Execution

  @doc """
  Loads the work item's project and provider-bound resources for the served
  execution projection.

  One connection per read: parallel preloads spawn sibling tasks that in the SQL
  sandbox queue for the caller's single owned connection, where DBConnection
  drops a checkout that waits past its queue window. Ecto only skips parallel
  preloads when `Ecto.Adapters.SQL.checked_out?/1` is true - an open transaction
  or explicit checkout - which sandbox ownership is not, so the read states the
  rule itself.
  """
  @spec preload_binding(WorkItem.t()) :: WorkItem.t()
  defdelegate preload_binding(work_item), to: Support

  @spec work_item_snapshot(Ecto.UUID.t()) :: {:ok, map()} | {:error, atom()}
  defdelegate work_item_snapshot(work_item_id), to: Execution

  @spec fetch_work_item(Ecto.UUID.t()) :: {:ok, WorkItem.t()} | {:error, :not_found}
  def fetch_work_item(work_item_id), do: Support.fetch(WorkItem, work_item_id)

  defp hydrate_project(project) do
    resources =
      from resource in ProjectResource,
        order_by: [asc: resource.inserted_at, asc: resource.id]

    work_items =
      from work_item in WorkItem,
        order_by: [asc: work_item.position, desc: work_item.updated_at, asc: work_item.number],
        preload: [:project, :repository_resource, :ci_resource, :external_work_item_resource]

    # Same one-connection rationale as work_item_snapshot/1.
    Repo.preload(project, [resources: resources, work_items: work_items], in_parallel: false)
  end

  defp select_project([], _selected_project_id), do: nil

  defp select_project(projects, nil), do: Enum.find(projects, &(&1.status == "active")) || List.first(projects)

  defp select_project(projects, selected_project_id), do: Enum.find(projects, &(&1.id == selected_project_id))

  defp project_mutation_allowed(%Project{status: "active"}, _attrs), do: :ok

  defp project_mutation_allowed(%Project{status: "archived"}, attrs) do
    keys = attrs |> Map.keys() |> MapSet.new(&to_string/1)
    requested_status = Map.get(attrs, :status) || Map.get(attrs, "status")

    if requested_status == "active" and MapSet.subset?(keys, MapSet.new(["status"])),
      do: :ok,
      else: {:error, :state_conflict}
  end

  defp project_archive_allowed(project, changeset) do
    if Ecto.Changeset.get_change(changeset, :status) == "archived" and
         project_has_active_execution?(project.id),
       do: {:error, :state_conflict},
       else: :ok
  end

  defp project_has_active_execution?(project_id) do
    legacy_execution? =
      Repo.exists?(
        from item in WorkItem,
          join: task in Task,
          on: task.id == item.orchestration_task_id,
          where: item.project_id == ^project_id and task.state in ^@active_execution_states
      )

    goal_execution? =
      Repo.exists?(
        from task in Task,
          join: goal in SymmetryControl.Goals.Goal,
          on: goal.id == task.goal_id,
          where:
            goal.project_id == ^project_id and not is_nil(task.goal_id) and
              task.state in ^@active_execution_states
      )

    legacy_execution? or goal_execution?
  end

  defp validate_work_item_resources(changeset, project_id) do
    resources =
      [:repository_resource_id, :ci_resource_id]
      |> Enum.map(&Ecto.Changeset.get_field(changeset, &1))
      |> Enum.reject(&is_nil/1)
      |> Enum.uniq()
      |> case do
        [] ->
          %{}

        ids ->
          from(resource in ProjectResource, where: resource.id in ^ids)
          |> Repo.all()
          |> Map.new(&{&1.id, &1})
      end

    changeset
    |> validate_project_resource(
      :repository_resource_id,
      project_id,
      "repository",
      "must belong to the work item's project",
      resources
    )
    |> validate_project_resource(
      :ci_resource_id,
      project_id,
      "ci",
      "must be a CI resource in the work item's project",
      resources
    )
  end

  defp validate_project_resource(changeset, field, project_id, kind, error_message, resources) do
    case Ecto.Changeset.get_field(changeset, field) do
      nil ->
        changeset

      resource_id ->
        case Map.get(resources, resource_id) do
          %ProjectResource{project_id: ^project_id, kind: ^kind} ->
            changeset

          _resource ->
            Ecto.Changeset.add_error(changeset, field, error_message)
        end
    end
  end

  defp provider_owned_fields_editable(%WorkItem{external_work_item_resource_id: resource_id}, changeset)
       when is_binary(resource_id) do
    if Enum.any?(
         Map.keys(changeset.changes),
         &WorkItem.provider_owned_field?/1
       ),
       do: {:error, :provider_owned},
       else: :ok
  end

  defp provider_owned_fields_editable(_work_item, _changeset), do: :ok

  defp execution_fields_editable(%WorkItem{orchestration_task_id: nil}, _changeset), do: :ok

  defp execution_fields_editable(work_item, changeset) do
    execution_change? =
      changeset.changes
      |> Map.keys()
      |> Enum.any?(&(&1 in @execution_defining_fields))

    if execution_change? do
      case Orchestration.fetch_task(work_item.orchestration_task_id) do
        {:ok, %{state: state}} when state in ["failed", "cancelled"] -> :ok
        {:ok, _task} -> {:error, :state_conflict}
        {:error, reason} -> {:error, reason}
      end
    else
      :ok
    end
  end

  defp work_item_status(attrs), do: Support.attr_value(attrs, :status, "backlog")

  defp next_position(project_id, status) do
    from(item in WorkItem,
      where: item.project_id == ^project_id and item.status == ^status,
      select: max(item.position)
    )
    |> Repo.one()
    |> case do
      nil -> 0
      position -> position + 1
    end
  end

  defp normalize_work_item_attrs(attrs, project, work_item \\ nil) do
    current_type = work_item && work_item.assignee_type
    type = Support.attr_value(attrs, :assignee_type, current_type || "unassigned")
    blocked = Support.attr_value(attrs, :blocked, (work_item && work_item.blocked) || false)

    attrs =
      case type do
        "agent" ->
          current_profile = work_item && work_item.agent_profile
          current_workspace = work_item && work_item.workspace

          profile =
            Support.present(Support.attr_value(attrs, :agent_profile, current_profile)) ||
              project.default_agent_profile

          workspace =
            Support.present(Support.attr_value(attrs, :workspace, current_workspace)) ||
              project.default_workspace

          assignee_name =
            cond do
              Support.attr_present?(attrs, :assignee_name) ->
                Support.present(Support.attr_value(attrs, :assignee_name, nil))

              work_item && work_item.assignee_type == "agent" ->
                Support.present(work_item.assignee_name)

              true ->
                nil
            end

          attrs
          |> VersionedChangeset.put_attr(:agent_profile, profile)
          |> VersionedChangeset.put_attr(:workspace, workspace)
          |> VersionedChangeset.put_attr(:assignee_name, assignee_name || profile)

        "human" ->
          attrs
          |> VersionedChangeset.put_attr(:agent_profile, nil)
          |> VersionedChangeset.put_attr(:workspace, nil)

        "unassigned" ->
          attrs
          |> VersionedChangeset.put_attr(:assignee_name, nil)
          |> VersionedChangeset.put_attr(:agent_profile, nil)
          |> VersionedChangeset.put_attr(:workspace, nil)

        _ ->
          attrs
      end

    if blocked == false, do: VersionedChangeset.put_attr(attrs, :blocker, nil), else: attrs
  end

  defp put_creation_id(attrs, nil), do: attrs

  defp put_creation_id(attrs, creation_id), do: VersionedChangeset.put_attr(attrs, :creation_id, creation_id)

  # A replay returns the row the first attempt created; only a real insert is `:created`.
  defp unwrap_creation_transaction({:ok, {:created, work_item}}), do: {:ok, work_item}
  defp unwrap_creation_transaction({:ok, {:replayed, work_item}}), do: {:replayed, work_item}
  defp unwrap_creation_transaction({:error, reason}), do: {:error, reason}

  defp work_item_move_status(attrs) do
    status = Support.attr_value(attrs, :status, nil)

    if status in ["backlog", "ready", "in_progress", "review", "done"],
      do: {:ok, status},
      else: {:error, :invalid_request}
  end

  defp optional_uuid(nil), do: {:ok, nil}

  defp optional_uuid(value) when is_binary(value) do
    if Support.valid_uuid?(value), do: {:ok, value}, else: {:error, :invalid_request}
  end

  defp optional_uuid(_value), do: {:error, :invalid_request}

  defp insert_before(items, work_item, nil), do: items ++ [work_item]

  defp insert_before(items, work_item, before_id) do
    case Enum.split_while(items, &(&1.id != before_id)) do
      {_before, []} -> Repo.rollback(:invalid_request)
      {before, after_items} -> before ++ [work_item | after_items]
    end
  end

  defp persist_positions(items, status) do
    items
    |> Enum.with_index()
    |> Enum.each(fn {item, position} -> persist_position(item, status, position) end)
  end

  defp persist_position(item, status, position) do
    if item.status != status or item.position != position do
      item
      |> WorkItem.move_changeset(%{status: status, position: position})
      |> Repo.update!()
    end
  end

  # The creation identity is minted by the client and replayed verbatim on retry; it follows
  # the same format rule as an action id. An absent identity keeps the plain insert path.
  defp work_item_creation_id(attrs) do
    case Support.attr_value(attrs, :creation_id, nil) do
      nil ->
        {:ok, nil}

      creation_id when is_binary(creation_id) ->
        if Support.valid_client_identity?(creation_id),
          do: {:ok, creation_id},
          else: {:error, :invalid_request}

      _other ->
        {:error, :invalid_request}
    end
  end

  defp find_work_item_by_creation_id(_project_id, nil), do: nil

  defp find_work_item_by_creation_id(project_id, creation_id) do
    case Repo.one(
           from item in WorkItem,
             where: item.project_id == ^project_id and item.creation_id == ^creation_id,
             lock: "FOR UPDATE"
         ) do
      nil -> nil
      existing -> {:replayed, existing}
    end
  end
end
