defmodule SymmetryControl.Integrations.ProviderAccess.IntentContext do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.GoalRevision
  alias SymmetryControl.Integrations.Connection
  alias SymmetryControl.Integrations.ProviderActionIntent
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Runtime
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.WorkItem

  # One lock-order authority: the documented order is docs/design/data.md:347; the goal
  # scope locks the Project `FOR SHARE` (vs archival's `FOR UPDATE`) before the Goal.
  @link_fields [
    project_id: :project,
    work_item_id: :work_item,
    task_id: :task,
    run_id: :run,
    runtime_id: :runtime,
    resource_id: :resource,
    connection_id: :connection
  ]

  def legacy_lock(ids) do
    project = lock_record(Project, ids.project_id) || Repo.rollback(:ownership_lost)
    lock_scope_rows(%{project: project}, ids)
  end

  def goal_lock(ids, expected) do
    project_id = ids.project_id || Repo.rollback(:ownership_lost)
    project = lock_project_for_goal(project_id) || Repo.rollback(:ownership_lost)
    goal = lock_record(Goal, ids.goal_id) || Repo.rollback(:ownership_lost)

    context =
      %{project: project, goal: goal}
      |> lock_scope_rows(ids)
      |> lock_goal_revision_row()

    validate_links!(context, expected, project_id)
    context
  end

  def lock_project_for_goal(project_id) do
    Repo.one(from project in Project, where: project.id == ^project_id, lock: "FOR SHARE")
  end

  def lock_record(schema, id) do
    Repo.one(from record in schema, where: record.id == ^id, lock: "FOR UPDATE")
  end

  def lock_goal_revision(goal) do
    Repo.one(
      from revision in GoalRevision,
        where: revision.goal_id == ^goal.id and revision.revision == ^goal.current_revision
    )
  end

  def lock_claim_resources(resource_ids) do
    resources =
      Repo.all(
        from resource in ProjectResource,
          where: resource.id in ^resource_ids,
          order_by: [asc: resource.id],
          lock: "FOR UPDATE"
      )

    connection_ids =
      resources
      |> Enum.map(& &1.connection_id)
      |> Enum.reject(&is_nil/1)
      |> Enum.uniq()
      |> Enum.sort()

    connections =
      Repo.all(
        from connection in Connection,
          where: connection.id in ^connection_ids,
          order_by: [asc: connection.id],
          lock: "FOR UPDATE"
      )

    {resources, connections}
  end

  def goal_project_id(goal_id) do
    Repo.one(from goal in Goal, where: goal.id == ^goal_id, select: goal.project_id)
  end

  defp intent_goal_id(intent) do
    Repo.one(from task in Task, where: task.id == ^intent.task_id, select: task.goal_id)
  end

  def goal_managed_intent?(%ProviderActionIntent{} = intent) do
    is_binary(intent_goal_id(intent))
  end

  def goal_managed_intent?(_intent), do: false

  def lock_intent_context(intent) do
    ids = intent_ids(intent)

    case intent_goal_id(intent) do
      goal_id when is_binary(goal_id) ->
        goal_ids = %{ids | goal_id: goal_id, project_id: goal_project_id(goal_id)}
        goal_lock(goal_ids, ids)

      _legacy ->
        legacy_lock(ids)
    end
  end

  defp intent_ids(intent) do
    %{
      goal_id: nil,
      project_id: intent.project_id,
      resource_id: intent.resource_id,
      connection_id: intent.connection_id,
      work_item_id: intent.work_item_id,
      task_id: intent.task_id,
      run_id: intent.run_id,
      runtime_id: intent.runtime_id
    }
  end

  # resource -> connection -> work_item -> task -> run -> runtime: the rows
  # both scopes lock in this order and with `FOR UPDATE`.
  defp lock_scope_rows(locked, ids) do
    resource = lock_record(ProjectResource, ids.resource_id) || Repo.rollback(:forbidden)
    connection = lock_connection(ids.connection_id, resource) || Repo.rollback(:forbidden)
    work_item = lock_work_item(ids.work_item_id) || Repo.rollback(:ownership_lost)
    task = lock_record(Task, ids.task_id) || Repo.rollback(:ownership_lost)
    run = lock_record(Run, ids.run_id) || Repo.rollback(:ownership_lost)
    runtime = lock_record(Runtime, ids.runtime_id) || Repo.rollback(:ownership_lost)

    Map.merge(locked, %{
      resource: resource,
      connection: connection,
      work_item: work_item,
      task: task,
      run: run,
      runtime: runtime
    })
  end

  defp lock_connection(:from_resource, resource) do
    if is_binary(resource.connection_id), do: lock_record(Connection, resource.connection_id)
  end

  defp lock_connection(connection_id, _resource), do: lock_record(Connection, connection_id)

  defp lock_work_item(work_item_id) when is_binary(work_item_id), do: lock_record(WorkItem, work_item_id)

  defp lock_work_item(_work_item_id), do: nil

  defp lock_goal_revision_row(%{goal: goal} = context) do
    revision = lock_goal_revision(goal) || Repo.rollback(:ownership_lost)
    Map.put(context, :revision, revision)
  end

  defp validate_links!(context, expected, project_id) do
    valid? =
      goal_context_links?(context, project_id) and
        Enum.all?(@link_fields, fn {key, field} ->
          case expected do
            %{^key => id} -> Map.fetch!(context, field).id == id
            _missing -> true
          end
        end)

    if !valid?, do: Repo.rollback(:ownership_lost)
  end

  defp goal_context_links?(context, project_id) do
    # A Goal-scoped lock takes its Project from the Goal row, not the intent.
    context.project.id == project_id and
      context.goal.project_id == context.project.id and
      context.resource.project_id == context.project.id and
      context.resource.connection_id == context.connection.id and
      context.work_item.project_id == context.project.id and
      context.work_item.goal_id == context.goal.id and
      context.task.goal_id == context.goal.id and
      context.task.work_item_id == context.work_item.id and
      context.run.task_id == context.task.id and
      context.run.runtime_id == context.runtime.id
  end
end
