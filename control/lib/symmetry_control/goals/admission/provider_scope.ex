defmodule SymmetryControl.Goals.Admission.ProviderScope do
  @moduledoc false

  import Ecto.Query

  import SymmetryControl.Goals.Internal,
    only: [
      allowed_values: 2,
      only_known_keys?: 2,
      rollback: 1,
      valid_long_text?: 1,
      value: 2
    ]

  alias SymmetryControl.Goals.PlanContracts
  alias SymmetryControl.Integrations.ChangeAction
  alias SymmetryControl.Integrations.Connection
  alias SymmetryControl.Integrations.Providers.AzureDevOps
  alias SymmetryControl.Integrations.Providers.GitHub
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.ProjectResource

  @doc false
  def plan_item_change_target!(item, resource, revision) do
    case value(item, :change_target) do
      nil ->
        nil

      target when is_map(target) ->
        connection = provider_scope_connection!(resource, ["repositories", "changes"])

        case value(target, :kind) do
          "branches" ->
            branch_change_target!(target, revision)

          "pull_request" ->
            pull_request_change_target!(target, connection, resource, revision)

          _ ->
            rollback(:invalid_plan)
        end

      _ ->
        rollback(:invalid_plan)
    end
  end

  @doc false
  def admission_provider_scope!(_goal, revision, item, purpose) do
    resource_id = item.repository_resource_id

    if !resource_allowed?(revision.execution_policy, resource_id) do
      rollback(:resource_not_allowed)
    end

    if purpose == "implement" do
      case item.change_target do
        nil ->
          if provider_operation_allowed?(revision, "resource.sync") do
            provider_scope_resource!(resource_id, ["repositories"])
            provider_scope(resource_id, ["resource.sync"], nil)
          end

        %{"kind" => "branches"} = target ->
          if !provider_operation_allowed?(revision, "change.upsert"),
            do: rollback(:invalid_plan)

          provider_scope_resource!(resource_id, ["repositories", "changes"])
          target = branch_change_target!(target, revision)

          operations =
            if provider_operation_allowed?(revision, "change.update"),
              do: ["change.upsert", "change.update"],
              else: ["change.upsert"]

          provider_scope(resource_id, operations, target)

        %{"kind" => "pull_request"} = target ->
          if !provider_operation_allowed?(revision, "change.update"),
            do: rollback(:invalid_plan)

          {resource, connection} =
            provider_scope_resource!(resource_id, ["repositories", "changes"])

          target = pull_request_change_target!(target, connection, resource, revision)
          provider_scope(resource_id, ["change.update"], target)

        _ ->
          rollback(:invalid_plan)
      end
    end
  end

  @doc false
  def resource_allowed?(policy, resource_id) do
    case allowed_values(policy, "allowed_resource_ids") do
      [] -> true
      resource_ids -> resource_id in resource_ids
    end
  end

  @doc false
  def require_provider_access(required_capabilities, nil), do: required_capabilities

  def require_provider_access(required_capabilities, _provider_scope),
    do: Map.put(required_capabilities, "provider_access", true)

  defp branch_change_target!(target, revision) do
    source_branch = PlanContracts.required_untrimmed_string!(target, :source_branch)
    target_branch = PlanContracts.required_untrimmed_string!(target, :target_branch)

    if !(only_known_keys?(target, ["kind", "source_branch", "target_branch"]) and
           source_branch != target_branch and
           {:ok, source_branch} == ChangeAction.normalize_branch(source_branch) and
           {:ok, target_branch} == ChangeAction.normalize_branch(target_branch) and
           provider_operation_allowed?(revision, "change.upsert")) do
      rollback(:invalid_plan)
    end

    %{
      "kind" => "branches",
      "source_branch" => source_branch,
      "target_branch" => target_branch
    }
  end

  defp pull_request_change_target!(target, connection, resource, revision) do
    pull_request_url = PlanContracts.required_untrimmed_string!(target, :pull_request_url)

    if !(only_known_keys?(target, ["kind", "pull_request_url"]) and
           valid_long_text?(pull_request_url) and
           provider_operation_allowed?(revision, "change.update") and
           valid_pull_request_change_target?(connection, resource, pull_request_url)) do
      rollback(:invalid_plan)
    end

    %{"kind" => "pull_request", "pull_request_url" => pull_request_url}
  end

  defp valid_pull_request_change_target?(connection, resource, pull_request_url) do
    case resource.provider do
      "github" ->
        GitHub.validate_pull_request_url(connection, resource, pull_request_url) == :ok

      "azure_devops" ->
        AzureDevOps.validate_pull_request_url(connection, resource, pull_request_url) == :ok

      _ ->
        false
    end
  end

  defp provider_scope(resource_id, operations, change_target) do
    %{
      "resource_ids" => [resource_id],
      "operations_by_resource" => %{resource_id => operations},
      "change_target" => change_target
    }
  end

  defp provider_scope_resource!(resource_id, required_capabilities) do
    resource =
      Repo.one(from(resource in ProjectResource, where: resource.id == ^resource_id)) ||
        rollback(:resource_not_allowed)

    {resource, provider_scope_connection!(resource, required_capabilities)}
  end

  defp provider_scope_connection!(resource, required_capabilities) do
    connection =
      case resource.connection_id do
        connection_id when is_binary(connection_id) -> Repo.get(Connection, connection_id)
        _ -> nil
      end

    valid? =
      resource.kind == "repository" and resource.provider in ["github", "azure_devops"] and
        is_map(connection) and connection.provider == resource.provider and
        is_list(connection.capabilities) and
        Enum.all?(required_capabilities, &(&1 in connection.capabilities))

    if valid?, do: connection, else: rollback(:unsupported_capability)
  end

  defp provider_operation_allowed?(revision, operation) do
    operation in allowed_values(revision.authority_policy, "allowed_actions") and
      operation in allowed_values(revision.execution_policy, "allowed_actions")
  end
end
