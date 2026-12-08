defmodule SymmetryControl.Workspaces.Execution do
  @moduledoc false

  alias SymmetryControl.Integrations.ChangeAction
  alias SymmetryControl.Integrations.Connection
  alias SymmetryControl.Orchestration
  alias SymmetryControl.Orchestration.Notifier
  alias SymmetryControl.Orchestration.Scheduler
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.Support
  alias SymmetryControl.Workspaces.WorkItem
  alias SymmetryControl.Workspaces.WorkItemEligibility

  @spec launch_work_item(Ecto.UUID.t(), String.t(), keyword()) ::
          {:ok, map(), :created | :replayed} | {:error, atom() | Ecto.Changeset.t()}
  def launch_work_item(work_item_id, action_id, opts) when is_binary(action_id) and is_list(opts) do
    with :ok <- validate_action_id(action_id),
         true <- Support.valid_uuid?(work_item_id),
         {:ok, work_item} <- Support.fetch(WorkItem, work_item_id),
         :ok <- Support.ensure_legacy_work_item(work_item) do
      result =
        Repo.transaction(fn ->
          work_item = Support.lock_work_item_with_project(work_item_id)
          work_item |> Support.ensure_legacy_work_item() |> Support.require_ok!()
          work_item.project |> Support.ensure_active_project() |> Support.require_ok!()

          launch_locked_work_item(work_item, opts)
        end)

      case result do
        {:ok, {snapshot, disposition, should_wake?}} ->
          if should_wake? and Keyword.get(opts, :notify, true), do: Scheduler.wake()
          {:ok, snapshot, disposition}

        {:error, reason} ->
          {:error, reason}
      end
    else
      false -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def launch_work_item(_, _, _), do: {:error, :invalid_request}

  @spec cancel_work_item(Ecto.UUID.t(), non_neg_integer(), String.t()) ::
          {:ok, map(), :created | :replayed} | {:error, atom()}
  def cancel_work_item(work_item_id, generation, action_id)
      when is_integer(generation) and generation >= 0 and is_binary(action_id) do
    with :ok <- validate_action_id(action_id),
         {:ok, work_item} <- Support.fetch(WorkItem, work_item_id),
         :ok <- Support.ensure_legacy_work_item(work_item),
         work_item = Support.preload_binding(work_item),
         task_id when is_binary(task_id) <- work_item.orchestration_task_id,
         {:ok, command, disposition} <-
           Orchestration.create_command(
             task_id,
             "cancel",
             %{},
             control_idempotency_key("cancel", work_item.id, generation, nil, action_id),
             expected_generation: generation
           ),
         {:ok, task} <- Orchestration.task_snapshot(task_id) do
      notify_command(command, disposition)

      {:ok, %{work_item: work_item, task: task, command: command}, disposition}
    else
      nil -> {:error, :state_conflict}
      {:error, reason} -> {:error, reason}
    end
  end

  def cancel_work_item(_, _, _), do: {:error, :invalid_request}

  @spec provide_work_item_input(Ecto.UUID.t(), map(), Ecto.UUID.t(), String.t()) ::
          {:ok, map(), :created | :replayed} | {:error, atom()}
  def provide_work_item_input(work_item_id, input, waiting_transition_id, action_id)
      when is_map(input) and is_binary(waiting_transition_id) and is_binary(action_id) do
    with :ok <- validate_action_id(action_id),
         {:ok, work_item} <- Support.fetch(WorkItem, work_item_id),
         :ok <- Support.ensure_legacy_work_item(work_item),
         work_item = Support.preload_binding(work_item),
         task_id when is_binary(task_id) <- work_item.orchestration_task_id,
         {:ok, task_before} <- Orchestration.task_snapshot(task_id),
         {:ok, command, disposition} <-
           Orchestration.provide_input(
             task_id,
             input,
             control_idempotency_key(
               "input",
               work_item.id,
               task_before.task.current_generation,
               waiting_transition_id,
               action_id
             ),
             expected_waiting_transition_id: waiting_transition_id
           ),
         {:ok, task} <- Orchestration.task_snapshot(task_id) do
      notify_command(command, disposition)

      {:ok, %{work_item: work_item, task: task, command: command}, disposition}
    else
      nil -> {:error, :state_conflict}
      {:error, reason} -> {:error, reason}
    end
  end

  def provide_work_item_input(_, _, _, _), do: {:error, :invalid_request}

  @spec retry_work_item(Ecto.UUID.t(), non_neg_integer(), String.t()) ::
          {:ok, map(), :created | :replayed} | {:error, atom() | Ecto.Changeset.t()}
  def retry_work_item(work_item_id, generation, action_id)
      when is_integer(generation) and generation >= 0 and is_binary(action_id) do
    with :ok <- validate_action_id(action_id),
         true <- Support.valid_uuid?(work_item_id),
         {:ok, work_item} <- Support.fetch(WorkItem, work_item_id),
         :ok <- Support.ensure_legacy_work_item(work_item) do
      result =
        Repo.transaction(fn ->
          work_item = Support.lock_work_item_with_project(work_item_id)
          work_item |> WorkItemEligibility.retry_gate() |> Support.require_ok!()

          task_id = work_item.orchestration_task_id || Repo.rollback(:state_conflict)

          task_attrs = execution_attrs(work_item)

          case Orchestration.retry_task(
                 task_id,
                 task_attrs,
                 control_idempotency_key(
                   "retry",
                   work_item.id,
                   generation,
                   nil,
                   action_id
                 ),
                 expected_generation: generation
               ) do
            {:ok, _task, command, :replayed} ->
              {:ok, task_snapshot} = Orchestration.task_snapshot(task_id)
              {%{work_item: work_item, task: task_snapshot, command: command}, :replayed, false}

            {:ok, _task, command, :created} ->
              work_item =
                work_item
                |> WorkItem.execution_changeset(%{
                  orchestration_task_id: task_id,
                  status: "in_progress"
                })
                |> Repo.update!()

              {:ok, task_snapshot} = Orchestration.task_snapshot(task_id)
              {%{work_item: work_item, task: task_snapshot, command: command}, :created, true}

            {:error, reason} ->
              Repo.rollback(reason)
          end
        end)

      case result do
        {:ok, {snapshot, disposition, should_wake?}} ->
          if should_wake?, do: Scheduler.wake()
          {:ok, snapshot, disposition}

        {:error, reason} ->
          {:error, reason}
      end
    else
      false -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def retry_work_item(_, _, _), do: {:error, :invalid_request}

  @spec retry_binding(WorkItem.t(), map() | nil) :: %{
          agent_profile: String.t() | nil,
          workspace: String.t() | nil,
          required_capabilities: map()
        }
  def retry_binding(%WorkItem{} = work_item, current_required_capabilities \\ nil) do
    # The project's defaults need the association; without it the item's own
    # values stand alone, and a blank one matches no runtime.
    project = if Ecto.assoc_loaded?(work_item.project), do: work_item.project
    default_profile = project && project.default_agent_profile
    default_workspace = project && project.default_workspace

    %{
      agent_profile: Support.present(work_item.agent_profile) || default_profile,
      workspace: Support.present(work_item.workspace) || default_workspace,
      required_capabilities:
        Orchestration.retry_required_capabilities(
          required_capabilities(provider_resource_ids(work_item)),
          current_required_capabilities
        )
    }
  end

  @spec retry_binding_for(Task.t(), WorkItem.t()) :: Orchestration.retry_binding()
  def retry_binding_for(%Task{} = task, %WorkItem{} = work_item) do
    Map.merge(%{task_id: task.id}, retry_binding(work_item, task.required_capabilities))
  end

  @spec work_item_snapshot(Ecto.UUID.t()) :: {:ok, map()} | {:error, atom()}
  def work_item_snapshot(work_item_id) do
    with {:ok, work_item} <- Support.fetch(WorkItem, work_item_id) do
      work_item = Support.preload_binding(work_item)

      case work_item.orchestration_task_id do
        nil ->
          {:ok, %{work_item: work_item, task: nil, timeline: [], next_before: nil}}

        task_id ->
          with {:ok, task} <- Orchestration.task_snapshot(task_id),
               {:ok, page} <- Orchestration.task_timeline(task_id, limit: 100) do
            {:ok,
             %{
               work_item: work_item,
               task: task,
               timeline: page.entries,
               next_before: page.next_before
             }}
          end
      end
    end
  end

  defp launch_locked_work_item(%WorkItem{orchestration_task_id: task_id} = work_item, opts) when is_binary(task_id) do
    case Orchestration.task_snapshot(task_id) do
      {:ok, task} ->
        required = required_capabilities_for(work_item, opts)

        if !(is_map(required) and
               Enum.all?(required, fn {key, value} ->
                 Map.get(task.task.required_capabilities, to_string(key)) == value
               end)),
           do: Repo.rollback(:idempotency_conflict)

        {%{work_item: work_item, task: task}, :replayed, false}

      {:error, reason} ->
        Repo.rollback(reason)
    end
  end

  defp launch_locked_work_item(%WorkItem{project: project} = work_item, opts) do
    work_item |> WorkItemEligibility.start() |> Support.require_ok!()

    agent_profile = Support.present(work_item.agent_profile) || project.default_agent_profile
    workspace = Support.present(work_item.workspace) || project.default_workspace

    attrs = execution_attrs(work_item, agent_profile, workspace)
    required = required_capabilities_for(work_item, opts)
    if !is_map(required), do: Repo.rollback(:invalid_request)
    attrs = Map.update!(attrs, :required_capabilities, &Map.merge(required, &1))

    case Orchestration.submit_task(attrs, "portal-work-item-#{work_item.id}") do
      {:ok, task, disposition} ->
        changeset =
          WorkItem.execution_changeset(work_item, %{
            orchestration_task_id: task.id,
            status: "in_progress",
            assignee_type: "agent",
            assignee_name: agent_profile,
            agent_profile: agent_profile,
            workspace: workspace
          })

        with {:ok, work_item} <- Repo.update(changeset),
             {:ok, task_snapshot} <- Orchestration.task_snapshot(task.id) do
          {%{work_item: work_item, task: task_snapshot}, disposition, disposition == :created}
        else
          {:error, reason} -> Repo.rollback(reason)
        end

      {:error, reason} ->
        Repo.rollback(reason)
    end
  end

  # `required_capabilities` is a map, or a one-argument function of the locked
  # work item returning one. The function form is evaluated by the launch
  # transaction, after `lock_work_item_with_project/1`, so a requirement derived
  # from the work item's execution binding reads the row the launch commits
  # against: a concurrent profile, project or runtime-registry change between an
  # earlier read and the lock cannot make the stored requirement disagree with
  # the locked row it came from.
  defp required_capabilities_for(work_item, opts) do
    case Keyword.get(opts, :required_capabilities, %{}) do
      derive when is_function(derive, 1) -> derive.(work_item)
      required -> required
    end
  end

  defp execution_attrs(work_item) do
    binding = retry_binding(work_item)
    execution_attrs(work_item, binding.agent_profile, binding.workspace)
  end

  defp execution_attrs(work_item, agent_profile, workspace) do
    project = work_item.project
    provider_resource_ids = provider_resource_ids(work_item)

    repository =
      case work_item.repository_resource do
        %ProjectResource{} = resource -> Support.present(resource.external_ref) || resource.name
        _not_loaded_or_missing -> work_item.repository
      end

    input =
      %{
        "project_id" => project.id,
        "project_key" => project.key,
        "provider_resource_ids" => provider_resource_ids,
        "repository" => repository,
        "repository_resource_id" => work_item.repository_resource_id,
        "work_item_id" => work_item.id,
        "work_item_key" => work_item_key(project, work_item)
      }
      |> maybe_put_ci_resource(work_item)
      |> maybe_put_external_work_item(work_item)
      |> maybe_put_change_scope(work_item)
      |> Support.unwrap_or_rollback()

    %{
      goal: execution_goal(work_item),
      agent_profile: agent_profile,
      workspace: workspace,
      input: input,
      required_capabilities: required_capabilities(provider_resource_ids)
    }
  end

  defp required_capabilities([]), do: %{}
  defp required_capabilities(_provider_resource_ids), do: %{"provider_access" => true}

  defp provider_resource_ids(work_item) do
    [
      work_item.external_work_item_resource,
      work_item.repository_resource,
      work_item.ci_resource
    ]
    |> Enum.flat_map(fn
      %ProjectResource{id: id, connection_id: connection_id} when is_binary(connection_id) ->
        [id]

      _manual_or_missing ->
        []
    end)
    |> Enum.uniq()
  end

  defp maybe_put_change_scope(
         input,
         %WorkItem{
           repository_resource: %ProjectResource{
             connection_id: connection_id,
             connection: %Connection{capabilities: capabilities}
           }
         } = work_item
       )
       when is_binary(connection_id) do
    if "changes" in capabilities do
      with {:ok, source_branch} <- ChangeAction.normalize_branch(work_item.branch),
           {:ok, target_branch} <-
             ChangeAction.normalize_branch(work_item.repository_resource.metadata["default_branch"]) do
        input =
          input
          |> Map.put("source_branch", source_branch)
          |> Map.put("target_branch", target_branch)
          |> maybe_put_linked_pull_request(ChangeAction.linked_pull_request_url(work_item))

        {:ok, input}
      else
        {:error, :invalid_request} -> {:error, :state_conflict}
      end
    else
      {:ok, input}
    end
  end

  defp maybe_put_change_scope(input, _work_item), do: {:ok, input}

  defp maybe_put_linked_pull_request(input, pull_request_url) do
    case Support.present(pull_request_url) do
      nil -> input
      url -> Map.put(input, "pull_request_url", url)
    end
  end

  defp maybe_put_external_work_item(input, %WorkItem{external_work_item_resource_id: nil}), do: input

  defp maybe_put_external_work_item(input, work_item) do
    Map.put(input, "external_work_item", %{
      "provider" => work_item.external_provider,
      "id" => work_item.external_id,
      "url" => work_item.external_url,
      "state" => work_item.external_state,
      "resource_id" => work_item.external_work_item_resource_id
    })
  end

  defp maybe_put_ci_resource(input, %WorkItem{ci_resource_id: nil}), do: input

  defp maybe_put_ci_resource(input, work_item), do: Map.put(input, "ci_resource_id", work_item.ci_resource_id)

  defp execution_goal(%WorkItem{description: description, title: title}) do
    case Support.present(description) do
      nil -> title
      detail -> title <> "\n\n" <> detail
    end
  end

  defp work_item_key(project, work_item), do: "#{project.key}-#{work_item.number}"

  defp notify_command(command, :created) do
    Notifier.command_available(command)
    Scheduler.wake()
  end

  defp notify_command(_command, _disposition), do: :ok

  defp validate_action_id(action_id) do
    if Support.valid_client_identity?(action_id),
      do: :ok,
      else: {:error, :invalid_request}
  end

  defp control_idempotency_key(kind, work_item_id, generation, transition_id, action_id) do
    ["portal", kind, work_item_id, Integer.to_string(generation), transition_id, action_id]
    |> Enum.reject(&is_nil/1)
    |> Enum.join(":")
  end
end
