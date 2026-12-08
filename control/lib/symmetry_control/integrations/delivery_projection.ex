defmodule SymmetryControl.Integrations.DeliveryProjection do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Integrations.Connection
  alias SymmetryControl.Integrations.Support
  alias SymmetryControl.Repo
  alias SymmetryControl.Schemas.VersionedChangeset
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.WorkItem

  def execute_unprojected_provider_action(connection, resource, work_item, operation, input),
    do: execute_unprojected_provider_action(connection, resource, work_item, operation, input, nil)

  def execute_unprojected_provider_action(
        %Connection{} = connection,
        %ProjectResource{} = resource,
        %WorkItem{} = work_item,
        operation,
        input,
        binding
      )
      when operation in ["change.upsert", "change.update"] and is_map(input) do
    result =
      with true <- resource.kind == "repository" || {:error, :forbidden},
           true <- work_item.repository_resource_id == resource.id || {:error, :forbidden},
           true <- resource.connection_id == connection.id || {:error, :forbidden},
           :ok <- Support.require_capabilities(connection, ["repositories", "changes"]),
           provider = Support.provider_module(connection.provider),
           {:ok, auth} <- provider.authenticate(connection) do
        execute_unprojected_provider_delivery(
          provider,
          connection,
          resource,
          work_item,
          operation,
          input,
          binding,
          auth
        )
      end

    case result do
      {:ok, delivery} -> {:ok, delivery}
      {:error, reason} -> {:error, unprojected_provider_action_failure(reason)}
    end
  end

  def execute_unprojected_provider_action(_, _, _, _, _, _), do: {:error, :invalid_request}

  def readback_provider_action(connection, resource, operation, binding) when is_map(binding) do
    provider = Support.provider_module(connection.provider)

    result =
      if Code.ensure_loaded?(provider) and function_exported?(provider, :readback_action, 5) do
        with {:ok, auth} <- provider.authenticate(connection),
             {:ok, observation} <-
               Support.provider_call(fn ->
                 provider.readback_action(connection, resource, operation, binding, auth)
               end) do
          case observation do
            %{status: :confirmed, delivery: delivery} ->
              if valid_provider_action_delivery?(delivery),
                do: {:ok, observation},
                else: {:error, :invalid_provider_response}

            %{status: :unconfirmed} ->
              {:ok, observation}

            _invalid ->
              {:error, :invalid_provider_response}
          end
        end
      else
        {:ok, %{status: :unconfirmed}}
      end

    case result do
      {:error, reason} ->
        {code, _message} = Support.failure(reason)
        {:error, code}

      result ->
        result
    end
  end

  def readback_provider_action(_, _, _, _), do: {:ok, %{status: :unconfirmed}}

  def project_provider_action_delivery(
        %Connection{} = connection,
        %ProjectResource{} = resource,
        %WorkItem{} = work_item,
        operation,
        delivery
      )
      when operation in ["change.upsert", "change.update"] and is_map(delivery) do
    with true <-
           valid_provider_action_delivery?(delivery) || {:error, :invalid_provider_response},
         {:ok, attrs} <- delivery_attrs(work_item, delivery) do
      case persist_provider_action(connection, resource, work_item, attrs) do
        {:ok, persisted} ->
          {:ok,
           provider_action_result(
             operation,
             resource,
             persisted,
             provider_action_delivery(persisted),
             true
           )}

        {:error, _reason} ->
          {:ok,
           provider_action_result(
             operation,
             resource,
             work_item,
             provider_action_delivery(delivery),
             false
           )}
      end
    end
  end

  def project_provider_action_delivery(_, _, _, _, _), do: {:error, :invalid_request}

  def unprojected_provider_action_result(%ProjectResource{} = resource, %WorkItem{} = work_item, operation, delivery)
      when operation in ["change.upsert", "change.update"] and is_map(delivery) do
    provider_action_result(
      operation,
      resource,
      work_item,
      provider_action_delivery(delivery),
      false
    )
  end

  def project_provider_action_failure(%ProjectResource{} = resource, {:provider_action_failure, code, outcome, message})
      when is_atom(code) and outcome in [:definite, :ambiguous] and is_binary(message) do
    case Support.record_resource_failure(resource, code, message) do
      {:error, _code, _resource} -> :ok
      {:error, _reason} -> :error
    end
  end

  def project_provider_action_failure(%ProjectResource{} = resource, reason) do
    case Support.record_resource_failure(resource, reason) do
      {:error, _code, _resource} -> :ok
      {:error, _reason} -> :error
    end
  end

  def prepare_deliveries(deliveries) when is_list(deliveries), do: prepare_deliveries(deliveries, [])

  def prepare_deliveries(_deliveries), do: {:error, :invalid_provider_response}

  defp prepare_deliveries([], prepared), do: {:ok, Enum.reverse(prepared)}

  defp prepare_deliveries([{%WorkItem{} = item, delivery} | remaining], prepared) when is_map(delivery) do
    with {:ok, attrs} <- delivery_attrs(item, delivery) do
      prepare_deliveries(remaining, [{item, attrs} | prepared])
    end
  end

  defp prepare_deliveries(_deliveries, _prepared), do: {:error, :invalid_provider_response}

  def persist_deliveries(prepared_deliveries) do
    Enum.reduce_while(prepared_deliveries, :ok, fn {item, attrs}, :ok ->
      case item
           |> WorkItem.delivery_changeset(attrs)
           |> VersionedChangeset.update_with_stale_error() do
        {:ok, _item} ->
          {:cont, :ok}

        {:error, reason} ->
          {:halt, {:error, reason}}
      end
    end)
  end

  defp delivery_attrs(item, delivery) when is_map(delivery) do
    provider_data = Map.get(delivery, :provider_data, %{})

    with {:ok, provider_data} <- Support.validate_provider_map(provider_data) do
      attrs =
        %{}
        |> maybe_put_delivery(delivery, :pull_request_url, :external_pull_request_url)
        |> maybe_put_delivery(delivery, :pull_request_state, :external_pull_request_state)
        |> maybe_put_delivery(delivery, :ci_status, :external_ci_status)
        |> maybe_put_delivery(delivery, :review_status, :external_review_status)
        |> maybe_put_change_timestamp(delivery)
        |> maybe_put_delivery_data(item, delivery, provider_data)

      {:ok, attrs}
    end
  end

  defp unprojected_provider_action_failure({:provider_action_failure, _, _, _} = failure), do: failure

  defp unprojected_provider_action_failure(reason) do
    {code, message} = Support.failure(reason)
    {:provider_action_failure, code, mutation_failure_outcome(reason), message}
  end

  defp execute_unprojected_provider_delivery(provider, connection, resource, work_item, operation, input, binding, auth) do
    case Support.provider_call(fn ->
           if is_map(binding) do
             if Code.ensure_loaded?(provider) and function_exported?(provider, :execute_bound, 7),
               do:
                 provider.execute_bound(
                   connection,
                   resource,
                   work_item,
                   operation,
                   input,
                   binding,
                   auth
                 ),
               else: {:error, :invalid_request}
           else
             provider.execute(connection, resource, work_item, operation, input, auth)
           end
         end) do
      {:ok, delivery} ->
        with true <- valid_provider_action_delivery?(delivery),
             {:ok, _attrs} <- delivery_attrs(work_item, delivery) do
          {:ok, delivery}
        else
          _invalid -> {:error, :invalid_provider_success}
        end

      {:error, :invalid_provider_response} ->
        {:error, :invalid_provider_success}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp valid_provider_action_delivery?(delivery) when is_map(delivery) do
    case Map.get(delivery, :pull_request_url) do
      value when is_binary(value) -> String.trim(value) != ""
      _value -> false
    end
  end

  defp valid_provider_action_delivery?(_delivery), do: false

  defp mutation_failure_outcome({:http, status, _body}) when status in 400..499, do: :definite

  defp mutation_failure_outcome(reason) do
    if provider_action_error(reason) in [
         :invalid_request,
         :forbidden,
         :capability_not_granted,
         :not_found,
         :provider_unauthorized
       ],
       do: :definite,
       else: :ambiguous
  end

  defp provider_action_error(reason)
       when reason in [:invalid_request, :not_found, :forbidden, :stale, :state_conflict, :ownership_lost], do: reason

  defp provider_action_error(reason), do: reason |> Support.failure() |> elem(0)

  defp persist_provider_action(connection, resource, work_item, attrs) do
    case Repo.transaction(fn ->
           project =
             Repo.one(
               from project in Project,
                 where: project.id == ^work_item.project_id,
                 lock: "FOR SHARE"
             )

           current_resource =
             Repo.one(
               from current in ProjectResource,
                 where: current.id == ^resource.id,
                 lock: "FOR UPDATE"
             )

           current_connection =
             Repo.one(
               from current in Connection,
                 where: current.id == ^connection.id,
                 lock: "FOR UPDATE"
             )

           current_work_item =
             Repo.one(
               from current in WorkItem,
                 where: current.id == ^work_item.id,
                 lock: "FOR UPDATE"
             )

           with :ok <- Support.require_active_project(project),
                true <- match?(%ProjectResource{}, current_resource) || {:error, :stale},
                true <- match?(%Connection{}, current_connection) || {:error, :stale},
                true <- match?(%WorkItem{}, current_work_item) || {:error, :stale},
                :ok <-
                  VersionedChangeset.matches_version(current_work_item, work_item.lock_version),
                true <-
                  current_resource.project_id == current_work_item.project_id ||
                    {:error, :stale},
                true <-
                  current_resource.connection_id == current_connection.id || {:error, :stale},
                true <- same_resource_identity?(current_resource, resource) || {:error, :stale},
                true <-
                  same_connection_identity?(current_connection, connection) || {:error, :stale},
                true <-
                  current_work_item.repository_resource_id == current_resource.id ||
                    {:error, :stale},
                {:ok, persisted} <-
                  current_work_item
                  |> WorkItem.delivery_changeset(attrs)
                  |> VersionedChangeset.update_with_stale_error() do
             persisted
           else
             {:error, :stale} -> :stale
             {:error, reason} -> Repo.rollback(reason)
           end
         end) do
      {:ok, :stale} -> {:error, :stale}
      result -> Support.unwrap_transaction(result)
    end
  end

  defp same_resource_identity?(current, snapshot) do
    current.connection_id == snapshot.connection_id and current.provider == snapshot.provider and
      current.kind == snapshot.kind and current.external_ref == snapshot.external_ref
  end

  defp same_connection_identity?(current, snapshot) do
    current.provider == snapshot.provider and current.account_ref == snapshot.account_ref
  end

  defp provider_action_delivery(%WorkItem{} = work_item) do
    %{
      pull_request_url: work_item.external_pull_request_url,
      pull_request_state: work_item.external_pull_request_state,
      review_status: work_item.external_review_status,
      ci_status: work_item.external_ci_status,
      updated_at: work_item.external_change_updated_at
    }
  end

  defp provider_action_delivery(delivery) when is_map(delivery) do
    %{
      pull_request_url: Map.get(delivery, :pull_request_url),
      pull_request_state: Map.get(delivery, :pull_request_state),
      review_status: Map.get(delivery, :review_status),
      ci_status: Map.get(delivery, :ci_status),
      updated_at: Map.get(delivery, :updated_at)
    }
  end

  defp provider_action_result(operation, resource, work_item, delivery, projected) do
    %{
      operation: operation,
      resource_id: resource.id,
      work_item_id: work_item.id,
      projected: projected,
      delivery: delivery
    }
  end

  defp maybe_put_delivery(attrs, delivery, source, target) do
    if Map.has_key?(delivery, source),
      do: Map.put(attrs, target, Map.get(delivery, source)),
      else: attrs
  end

  defp maybe_put_change_timestamp(attrs, delivery) do
    attrs =
      if Map.has_key?(delivery, :pull_request_url) or Map.has_key?(delivery, :review_status),
        do: Map.put(attrs, :external_change_updated_at, Map.get(delivery, :updated_at)),
        else: attrs

    if Map.has_key?(delivery, :ci_status),
      do: Map.put(attrs, :external_ci_updated_at, Map.get(delivery, :updated_at)),
      else: attrs
  end

  defp maybe_put_delivery_data(attrs, item, delivery, provider_data) do
    attrs =
      if Map.has_key?(delivery, :pull_request_url) or Map.has_key?(delivery, :review_status) do
        Map.put(
          attrs,
          :external_change_data,
          Map.merge(item.external_change_data || %{}, Map.delete(provider_data, "ci_url"))
        )
      else
        attrs
      end

    if Map.has_key?(delivery, :ci_status) do
      Map.put(
        attrs,
        :external_ci_data,
        Map.merge(item.external_ci_data || %{}, Map.take(provider_data, ["ci_url"]))
      )
    else
      attrs
    end
  end
end
