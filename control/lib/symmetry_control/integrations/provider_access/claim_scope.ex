defmodule SymmetryControl.Integrations.ProviderAccess.ClaimScope do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.GoalRevision
  alias SymmetryControl.Integrations.Connection
  alias SymmetryControl.Integrations.ProviderAccess.IntentContext
  alias SymmetryControl.Integrations.ProviderAccess.Policy
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Runtime
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.WorkItem

  @salt "provider-access-v1"
  @claim_keys ["v", "run", "task", "runtime", "runtime_epoch", "generation", "claim"]

  @spec lock_claim_scope(Ecto.UUID.t()) :: {:ok, map() | nil} | {:error, atom()}
  def lock_claim_scope(run_id) when is_binary(run_id) do
    case claim_scope_ids(run_id) do
      {:ok, %{required?: false}} ->
        {:ok, nil}

      {:ok, %{goal_id: goal_id} = scope} when is_binary(goal_id) ->
        lock_goal_claim_scope(scope)

      {:ok, scope} ->
        lock_legacy_claim_scope(scope)

      {:error, reason} ->
        {:error, reason}
    end
  end

  def lock_claim_scope(_run_id), do: {:error, :provider_access_unavailable}

  @spec exact_claim_replay?(Ecto.UUID.t(), map()) :: boolean()
  def exact_claim_replay?(run_id, request) when is_binary(run_id) and is_map(request) do
    case Repo.one(
           from run in Run,
             join: task in Task,
             on: task.id == run.task_id,
             join: runtime in Runtime,
             on: runtime.id == run.runtime_id,
             where: run.id == ^run_id,
             select: %{run: run, task: task, runtime: runtime}
         ) do
      %{run: run, task: task, runtime: runtime} ->
        run.runtime_id == claim_value(request, "runtime_id") and
          runtime.id == claim_value(request, "runtime_id") and
          runtime.connection_epoch == claim_value(request, "runtime_epoch") and
          task.current_generation == claim_value(request, "generation") and
          run.generation == claim_value(request, "generation") and
          run.state in ["claimed", "cancelling"] and
          run.claim_id == claim_value(request, "claim_id") and
          run.claimed_runtime_epoch == claim_value(request, "runtime_epoch") and
          unexpired_claim_lease?(run.lease_expires_at)

      _missing ->
        false
    end
  end

  def exact_claim_replay?(_run_id, _request), do: false

  @spec issue(map() | nil, Run.t(), Task.t()) :: {:ok, map() | nil} | {:error, atom()}
  def issue(nil, %Run{}, %Task{} = task) do
    if Policy.provider_access_required?(task),
      do: {:error, :provider_access_unavailable},
      else: {:ok, nil}
  end

  def issue(%{task_id: task_id, resources: resources} = scope, %Run{} = run, %Task{id: task_id} = task) do
    if Policy.provider_access_required?(task) do
      with {:ok, allowed_operations} <- claim_scope_operations(scope, task),
           {:ok, grants} <- Policy.build_grants(resources, task, allowed_operations),
           true <- grants != [] || {:error, :provider_access_unavailable} do
        claims = %{
          "v" => 1,
          "run" => run.id,
          "task" => task.id,
          "runtime" => run.runtime_id,
          "runtime_epoch" => run.claimed_runtime_epoch,
          "generation" => run.generation,
          "claim" => run.claim_id
        }

        {:ok, signed_access(claims, grants)}
      end
    else
      {:error, :provider_access_unavailable}
    end
  end

  def issue(_scope, %Run{}, %Task{}), do: {:error, :provider_access_unavailable}

  @spec persist_claim_access(Run.t(), map() | nil) :: {:ok, Run.t()} | {:error, atom()}
  def persist_claim_access(%Run{} = run, provider_access) when provider_access in [nil] or is_map(provider_access) do
    snapshot = claim_access_snapshot(provider_access)

    {updated, _rows} =
      Repo.update_all(
        from(current in Run,
          where:
            current.id == ^run.id and current.task_id == ^run.task_id and
              current.runtime_id == ^run.runtime_id and
              current.generation == ^run.generation and current.claim_id == ^run.claim_id and
              current.claimed_runtime_epoch == ^run.claimed_runtime_epoch and
              is_nil(current.provider_access_snapshot)
        ),
        set: [provider_access_snapshot: snapshot, updated_at: Policy.now()]
      )

    if updated == 1,
      do: {:ok, %{run | provider_access_snapshot: snapshot}},
      else: {:error, :ownership_lost}
  end

  @spec replay_claim_access(Run.t(), Task.t()) :: {:ok, map() | nil} | {:error, atom()}
  def replay_claim_access(%Run{task_id: task_id} = run, %Task{id: task_id}) do
    with {:ok, snapshot} <- parse_claim_access_snapshot(run.provider_access_snapshot) do
      claims = %{
        "v" => 1,
        "run" => run.id,
        "task" => run.task_id,
        "runtime" => run.runtime_id,
        "runtime_epoch" => run.claimed_runtime_epoch,
        "generation" => run.generation,
        "claim" => run.claim_id
      }

      case snapshot do
        :none -> {:ok, nil}
        {:granted, grants} -> {:ok, signed_access(claims, grants)}
      end
    end
  end

  def replay_claim_access(%Run{}, %Task{}), do: {:error, :ownership_lost}

  def verify_token(token) do
    with {:ok, claims} <-
           Phoenix.Token.verify(SymmetryControlWeb.Endpoint, @salt, token, max_age: :infinity),
         true <- valid_claims?(claims) do
      {:ok, claims}
    else
      _ -> {:error, :unauthenticated}
    end
  end

  defp valid_claims?(claims) when is_map(claims) do
    MapSet.new(Map.keys(claims)) == MapSet.new(@claim_keys) and
      claims["v"] == 1 and
      Policy.valid_uuid?(claims["run"]) and
      Policy.valid_uuid?(claims["task"]) and
      Policy.valid_uuid?(claims["runtime"]) and
      Policy.valid_uuid?(claims["claim"]) and
      is_integer(claims["runtime_epoch"]) and claims["runtime_epoch"] > 0 and
      is_integer(claims["generation"]) and claims["generation"] > 0
  end

  defp valid_claims?(_), do: false

  defp unexpired_claim_lease?(%DateTime{} = expiry), do: DateTime.after?(expiry, DateTime.utc_now())

  defp unexpired_claim_lease?(_expiry), do: false

  defp claim_value(request, "runtime_id"), do: Map.get(request, "runtime_id", Map.get(request, :runtime_id))

  defp claim_value(request, "runtime_epoch"), do: Map.get(request, "runtime_epoch", Map.get(request, :runtime_epoch))

  defp claim_value(request, "generation"), do: Map.get(request, "generation", Map.get(request, :generation))

  defp claim_value(request, "claim_id"), do: Map.get(request, "claim_id", Map.get(request, :claim_id))

  defp lock_legacy_claim_scope(scope) do
    project = IntentContext.lock_record(Project, scope.project_id)
    {resources, connections} = IntentContext.lock_claim_resources(scope.resource_ids)
    work_item = IntentContext.lock_record(WorkItem, scope.work_item_id)
    build_locked_claim_scope(scope, project, work_item, resources, connections)
  end

  # A Goal-aware claim is new authority. Read its Project identity before
  # locking, then keep the documented Project -> Goal order through the
  # remaining provider scope. Legacy claims retain their original order.
  defp lock_goal_claim_scope(scope) do
    with project_id when is_binary(project_id) <- scope.project_id,
         %Project{} = project <- IntentContext.lock_project_for_goal(project_id),
         %Goal{} = goal <- IntentContext.lock_record(Goal, scope.goal_id),
         {resources, connections} <- IntentContext.lock_claim_resources(scope.resource_ids),
         %WorkItem{} = work_item <- IntentContext.lock_record(WorkItem, scope.work_item_id),
         %Task{} = task <- IntentContext.lock_record(Task, scope.task_id),
         %GoalRevision{} = revision <- IntentContext.lock_goal_revision(goal),
         true <- goal_claim_scope_links?(scope, project, goal, revision, work_item, task),
         {:ok, claim_scope} <-
           build_locked_claim_scope(scope, project, work_item, resources, connections) do
      {:ok,
       Map.merge(claim_scope, %{
         goal: goal,
         revision: revision,
         work_item: work_item,
         task: task
       })}
    else
      _missing -> {:error, :provider_access_unavailable}
    end
  end

  defp goal_claim_scope_links?(scope, project, goal, revision, work_item, task) do
    project.id == scope.project_id and
      goal.project_id == project.id and
      work_item.id == scope.work_item_id and
      work_item.project_id == project.id and
      work_item.goal_id == goal.id and
      task.id == scope.task_id and
      Policy.goal_task_membership_current?(goal, revision, task, work_item)
  end

  defp build_locked_claim_scope(scope, project, work_item, resources, connections) do
    resources_by_id = Map.new(resources, &{&1.id, &1})
    connections_by_id = Map.new(connections, &{&1.id, &1})

    connected =
      Enum.flat_map(scope.resource_ids, fn resource_id ->
        with %ProjectResource{} = resource <- resources_by_id[resource_id],
             connection_id when is_binary(connection_id) <- resource.connection_id,
             %Connection{} = connection <- connections_by_id[connection_id] do
          [{resource, connection}]
        else
          _missing -> []
        end
      end)

    valid? =
      match?(%Project{status: "active"}, project) and
        match?(%WorkItem{}, work_item) and
        work_item.project_id == scope.project_id and
        Policy.work_item_belongs_to_task?(work_item, scope) and
        Enum.all?(scope.resource_ids, &(&1 in Policy.bound_resource_ids(work_item))) and
        length(connected) == length(scope.resource_ids) and
        Enum.all?(connected, fn {resource, connection} ->
          resource.project_id == scope.project_id and resource.provider == connection.provider
        end)

    if valid? do
      {:ok,
       %{
         task_id: scope.task_id,
         resources: connected
       }}
    else
      {:error, :provider_access_unavailable}
    end
  end

  defp claim_scope_operations(%{goal: goal, revision: revision, work_item: work_item, resources: resources}, task) do
    Policy.validate_goal_claim_authority(goal, revision, task, work_item, %{resources: resources})
  end

  defp claim_scope_operations(_scope, _task), do: {:ok, nil}

  defp claim_scope_ids(run_id) do
    case Repo.one(
           from run in Run,
             join: task in Task,
             on: task.id == run.task_id,
             where: run.id == ^run_id,
             select: task
         ) do
      %Task{} = task ->
        if Policy.provider_access_required?(task) do
          with %WorkItem{} = item <- Policy.task_work_item(task),
               {:ok, resource_ids} <- Policy.provider_resource_ids(task),
               true <-
                 Enum.all?(resource_ids, &(&1 in Policy.bound_resource_ids(item))) ||
                   {:error, :provider_access_unavailable} do
            {:ok,
             %{
               required?: true,
               task_id: task.id,
               work_item_id: item.id,
               membership: Policy.task_work_item_membership(task),
               goal_id: Map.get(task, :goal_id),
               project_id: item.project_id,
               resource_ids: resource_ids
             }}
          else
            _ -> {:error, :provider_access_unavailable}
          end
        else
          {:ok, %{required?: false}}
        end

      _ ->
        {:error, :provider_access_unavailable}
    end
  end

  defp signed_access(claims, grants) do
    %{
      path: "/api/v1/provider-actions",
      token: Phoenix.Token.sign(SymmetryControlWeb.Endpoint, @salt, claims),
      grants: grants
    }
  end

  # The persisted snapshot deliberately contains only the capability surface.
  # Provider credentials and the signed broker token are reconstructed locally.
  defp claim_access_snapshot(nil), do: %{"v" => 1, "kind" => "none"}

  defp claim_access_snapshot(%{grants: grants}) when is_list(grants) do
    %{
      "v" => 1,
      "kind" => "granted",
      "grants" => Enum.map(grants, &Policy.normalize_json/1)
    }
  end

  defp parse_claim_access_snapshot(%{"v" => 1, "kind" => "none"}), do: {:ok, :none}

  defp parse_claim_access_snapshot(%{"v" => 1, "kind" => "granted", "grants" => grants}) when is_list(grants) do
    if Enum.all?(grants, &valid_snapshot_grant?/1),
      do: {:ok, {:granted, grants}},
      else: {:error, :ownership_lost}
  end

  defp parse_claim_access_snapshot(_snapshot), do: {:error, :ownership_lost}

  defp valid_snapshot_grant?(%{
         "resource_id" => resource_id,
         "provider" => provider,
         "kind" => kind,
         "operations" => operations
       }) do
    Policy.valid_uuid?(resource_id) and provider in ["github", "azure_devops"] and
      kind in ["repository", "work_tracking", "ci"] and is_list(operations) and
      operations != [] and Enum.all?(operations, &(&1 in Policy.all_operations()))
  end

  defp valid_snapshot_grant?(_grant), do: false
end
