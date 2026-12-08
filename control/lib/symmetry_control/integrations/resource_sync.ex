defmodule SymmetryControl.Integrations.ResourceSync do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Integrations.Connection
  alias SymmetryControl.Integrations.DeliveryProjection
  alias SymmetryControl.Integrations.Support
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.RunEvent
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.Schemas.VersionedChangeset
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.WorkItem

  def sync_project(project_id) do
    with {:ok, project} <- Support.fetch(Project, project_id),
         :ok <- Support.require_active_project(project) do
      resources =
        Repo.all(
          from resource in ProjectResource,
            where: resource.project_id == ^project.id and not is_nil(resource.connection_id),
            order_by: [asc: resource.inserted_at, asc: resource.id]
        )

      results = Enum.map(resources, fn resource -> {resource.id, sync_resource(resource.id)} end)

      if Enum.all?(results, fn {_id, result} -> match?({:ok, _}, result) end),
        do: {:ok, results},
        else: {:error, results}
    end
  end

  def sync_all_resources do
    results =
      from(resource in ProjectResource,
        join: project in Project,
        on: project.id == resource.project_id,
        where: project.status == "active" and not is_nil(resource.connection_id),
        order_by: [asc: resource.inserted_at, asc: resource.id]
      )
      |> Repo.all()
      |> Enum.map(fn resource -> {resource.id, sync_resource(resource.id)} end)

    %{
      synced: Enum.count(results, fn {_id, result} -> match?({:ok, _}, result) end),
      failed: Enum.count(results, fn {_id, result} -> not match?({:ok, _}, result) end),
      results: results
    }
  end

  def sync_resource(resource_id) do
    with {:ok, resource} <- Support.fetch(ProjectResource, resource_id),
         {:ok, project} <- Support.fetch(Project, resource.project_id),
         :ok <- Support.require_active_project(project) do
      sync_connected_resource(resource)
    end
  end

  def execute_accepted_resource_sync_unprojected(%Connection{} = connection, %ProjectResource{} = resource) do
    provider = Support.provider_module(connection.provider)

    with {:ok, auth} <- provider.authenticate(connection),
         {:ok, result} <-
           Support.provider_call(fn -> provider.sync_resource(connection, resource, auth) end),
         {:ok, deliveries} <-
           Support.provider_call(fn ->
             delivery_updates(provider, connection, delivery_resource(resource, result), auth)
           end),
         {:ok, _resource_attrs} <- provider_resource_attrs(result, resource),
         {:ok, _work_items} <- provider_work_items(result),
         {:ok, _prepared_deliveries} <- DeliveryProjection.prepare_deliveries(deliveries) do
      {:ok, %{provider_result: result, deliveries: deliveries}}
    end
  end

  def execute_accepted_resource_sync_unprojected(_, _), do: {:error, :invalid_request}

  def project_accepted_resource_sync(%Connection{} = connection, %ProjectResource{} = resource, %{
        provider_result: result,
        deliveries: deliveries
      }) do
    case persist_sync(connection, resource, result, deliveries) do
      {:ok, synced} -> {:ok, accepted_sync_result(synced, true, result)}
      {:error, _reason} -> {:ok, accepted_sync_result(resource, false, result)}
    end
  end

  def unprojected_resource_sync_result(%ProjectResource{} = resource, %{provider_result: result}) do
    accepted_sync_result(resource, false, result)
  end

  defp sync_connected_resource(resource) do
    with {:ok, {previous, syncing}} <- mark_resource_syncing(resource) do
      case sync_marked_resource(syncing) do
        {:error, :state_conflict} ->
          case update_sync_marker(syncing,
                 sync_status: previous.sync_status,
                 last_checked_at: previous.last_checked_at
               ) do
            {:ok, _restored} -> {:error, :state_conflict}
            {:error, reason} -> {:error, reason}
          end

        result ->
          result
      end
    end
  end

  defp mark_resource_syncing(resource) do
    Repo.transaction(fn ->
      project =
        Repo.one(
          from project in Project,
            where: project.id == ^resource.project_id,
            lock: "FOR SHARE"
        )

      with :ok <- Support.require_active_project(project),
           locked =
             Repo.one(
               from current in ProjectResource,
                 where: current.id == ^resource.id,
                 lock: "FOR UPDATE"
             ),
           :ok <- VersionedChangeset.matches_version(locked, resource.lock_version),
           {:ok, syncing} <-
             update_sync_marker(locked, sync_status: "syncing", last_checked_at: Support.now()) do
        {locked, syncing}
      else
        {:error, reason} -> Repo.rollback(reason)
      end
    end)
  end

  defp update_sync_marker(resource, attrs) do
    query =
      from current in ProjectResource,
        where: current.id == ^resource.id and current.lock_version == ^resource.lock_version

    # Commit only presentation fields without consuming the edit/finalization
    # version. The CAS still prevents a marker or rollback from overwriting a
    # newer edit or finalized check, and provider calls run after this commit.
    case Repo.update_all(query, set: attrs) do
      {1, _} -> {:ok, struct(resource, attrs)}
      {0, _} -> {:error, :stale}
    end
  end

  defp sync_marked_resource(resource) do
    with true <- is_binary(resource.connection_id) || {:error, :not_connected},
         connection = Repo.get!(Connection, resource.connection_id),
         :ok <- Support.require_capability(connection, resource.kind),
         provider = Support.provider_module(connection.provider),
         {:ok, auth} <- provider.authenticate(connection),
         {:ok, result} <-
           Support.provider_call(fn -> provider.sync_resource(connection, resource, auth) end),
         {:ok, deliveries} <-
           Support.provider_call(fn ->
             delivery_updates(provider, connection, delivery_resource(resource, result), auth)
           end),
         {:ok, synced} <- persist_sync(connection, resource, result, deliveries) do
      {:ok, synced}
    else
      {:error, :stale} -> {:error, :stale}
      {:error, :state_conflict} -> {:error, :state_conflict}
      {:error, reason} -> Support.record_resource_failure(resource, reason)
      false -> Support.record_resource_failure(resource, :not_connected)
    end
  end

  defp delivery_resource(resource, result) when is_map(result) do
    provider_metadata = result |> Map.get(:resource, %{}) |> Map.get(:metadata, %{})
    %{resource | metadata: Map.merge(resource.metadata || %{}, provider_metadata || %{})}
  end

  defp delivery_resource(resource, _result), do: resource

  defp delivery_updates(provider, connection, %{kind: kind} = resource, auth) when kind == "repository" do
    items =
      Repo.all(
        from item in WorkItem,
          where:
            item.repository_resource_id == ^resource.id and
              (not is_nil(item.pull_request_url) or
                 not is_nil(item.external_pull_request_url) or
                 not is_nil(item.orchestration_task_id)),
          order_by: [asc: item.id]
      )

    pull_requests = latest_pull_requests(items)

    Enum.reduce_while(items, {:ok, []}, fn item, {:ok, updates} ->
      item = with_effective_pull_request(item, pull_requests)

      case maybe_sync_delivery(provider, connection, resource, item, auth) do
        {:ok, nil} -> {:cont, {:ok, updates}}
        {:ok, delivery} -> {:cont, {:ok, [{item, delivery} | updates]}}
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
  end

  defp delivery_updates(provider, connection, %{kind: "ci"} = resource, auth) do
    from(item in WorkItem,
      where: item.ci_resource_id == ^resource.id,
      order_by: [asc: item.id]
    )
    |> Repo.all()
    |> Enum.reduce_while({:ok, []}, fn item, {:ok, updates} ->
      case provider.sync_ci(connection, resource, item, auth) do
        {:ok, delivery} -> {:cont, {:ok, [{item, delivery} | updates]}}
        {:error, :missing_ci_reference} -> {:cont, {:ok, updates}}
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
  end

  defp delivery_updates(_provider, _connection, _resource, _auth), do: {:ok, []}

  defp maybe_sync_delivery(_provider, _connection, _resource, %{pull_request_url: nil}, _auth), do: {:ok, nil}

  defp maybe_sync_delivery(provider, connection, resource, item, auth) do
    if "changes" in connection.capabilities do
      connection =
        if is_binary(item.ci_resource_id),
          do: %{connection | capabilities: List.delete(connection.capabilities, "ci")},
          else: connection

      provider.sync_delivery(connection, resource, item, auth)
    else
      {:ok, nil}
    end
  end

  defp with_effective_pull_request(%WorkItem{pull_request_url: url} = item, _pull_requests)
       when is_binary(url) and url != "", do: item

  defp with_effective_pull_request(%WorkItem{orchestration_task_id: nil} = item, _pull_requests),
    do: with_cached_pull_request(item)

  defp with_effective_pull_request(item, pull_requests) do
    case pull_requests[item.orchestration_task_id] do
      url when is_binary(url) and url != "" -> %{item | pull_request_url: url}
      _ -> with_cached_pull_request(item)
    end
  end

  defp with_cached_pull_request(%WorkItem{external_pull_request_url: url} = item) when is_binary(url) and url != "",
    do: %{item | pull_request_url: url}

  defp with_cached_pull_request(item), do: item

  defp latest_pull_requests(items) do
    task_ids = items |> Enum.map(& &1.orchestration_task_id) |> Enum.reject(&is_nil/1)

    if task_ids == [] do
      %{}
    else
      from(event in RunEvent,
        join: run in Run,
        on: run.id == event.run_id,
        join: task in Task,
        on: task.id == run.task_id and task.attempt_generation == run.generation,
        where: task.id in ^task_ids and event.kind == "pull_request",
        distinct: task.id,
        order_by: [asc: task.id, desc: event.sequence, desc: event.inserted_at, desc: event.id],
        select: {task.id, event.payload}
      )
      |> Repo.all()
      |> Map.new(fn {task_id, payload} -> {task_id, payload["url"] || payload[:url]} end)
    end
  end

  defp persist_sync(connection, resource, result, deliveries) do
    with {:ok, resource_attrs} <- provider_resource_attrs(result, resource),
         {:ok, work_items} <- provider_work_items(result),
         {:ok, prepared_deliveries} <- DeliveryProjection.prepare_deliveries(deliveries) do
      case Repo.transaction(fn ->
             synced_at = Support.now()

             project =
               Repo.one(
                 from project in Project,
                   where: project.id == ^resource.project_id,
                   lock: "FOR SHARE"
               )

             case Support.require_active_project(project) do
               :ok ->
                 case resource
                      |> ProjectResource.sync_changeset(
                        Map.merge(resource_attrs, %{
                          provider: connection.provider,
                          status: "healthy",
                          sync_status: "synced",
                          status_message: nil,
                          last_checked_at: synced_at,
                          last_synced_at: synced_at
                        })
                      )
                      |> VersionedChangeset.update_with_stale_error() do
                   {:ok, synced_resource} ->
                     case persist_sync_work_items(
                            synced_resource,
                            connection,
                            work_items,
                            prepared_deliveries
                          ) do
                       :ok -> synced_resource
                       {:error, reason} -> Repo.rollback(reason)
                     end

                   {:error, :stale} ->
                     :stale

                   {:error, reason} ->
                     Repo.rollback(reason)
                 end

               {:error, reason} ->
                 Repo.rollback(reason)
             end
           end) do
        {:ok, :stale} -> {:error, :stale}
        result -> result
      end
    end
  end

  defp provider_resource_attrs(result, resource) when is_map(result) do
    case Map.get(result, :resource, %{}) do
      attrs when is_map(attrs) ->
        case Map.get(attrs, :metadata, %{}) do
          metadata when is_map(metadata) ->
            with {:ok, metadata} <- Support.validate_provider_map(metadata) do
              {:ok, Map.put(attrs, :metadata, Map.merge(resource.metadata || %{}, metadata))}
            end

          _metadata ->
            {:error, :invalid_provider_response}
        end

      _attrs ->
        {:error, :invalid_provider_response}
    end
  end

  defp provider_resource_attrs(_result, _resource), do: {:error, :invalid_provider_response}

  defp provider_work_items(result) do
    if is_map(result) do
      case Map.get(result, :work_items, []) do
        items when is_list(items) ->
          with true <- Enum.all?(items, &is_map/1),
               :ok <- validate_work_item_provider_data(items) do
            {:ok, items}
          else
            _invalid -> {:error, :invalid_provider_response}
          end

        _items ->
          {:error, :invalid_provider_response}
      end
    else
      {:error, :invalid_provider_response}
    end
  end

  defp validate_work_item_provider_data(items) do
    Enum.reduce_while(items, :ok, fn item, :ok ->
      case Support.validate_provider_map(Map.get(item, :provider_data, %{})) do
        {:ok, _provider_data} -> {:cont, :ok}
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
  end

  defp accepted_sync_result(resource, projected, provider_result) do
    result = %{
      operation: "resource.sync",
      resource_id: resource.id,
      projected: projected,
      resource: %{
        provider: resource.provider,
        kind: resource.kind,
        status: resource.status,
        sync_status: resource.sync_status,
        last_synced_at: resource.last_synced_at
      }
    }

    case readback_status(provider_result) do
      status when status in ["applied", "unconfirmed", "not_applied"] ->
        Map.put(result, :readback, status)

      _status ->
        result
    end
  end

  defp readback_status(provider_result) when is_map(provider_result) do
    provider_result
    |> Map.get(
      :readback,
      Map.get(
        provider_result,
        "readback",
        Map.get(provider_result, :readback_status, Map.get(provider_result, "readback_status"))
      )
    )
    |> case do
      %{status: status} -> status
      %{"status" => status} -> status
      status -> status
    end
    |> case do
      status when is_atom(status) -> Atom.to_string(status)
      status -> status
    end
  end

  defp readback_status(_provider_result), do: nil

  defp persist_sync_work_items(resource, connection, items, prepared_deliveries) do
    repository_id = matching_repository(resource)

    with {:ok, items} <- prepare_provider_work_items(resource, connection, repository_id, items) do
      external_ids = Enum.map(items, &Map.fetch!(&1, :external_id))
      delivery_ids = Enum.map(prepared_deliveries, fn {item, _attrs} -> item.id end)

      # Include missing available items: the import marks those unavailable after its upserts.
      Repo.all(
        from item in WorkItem,
          where:
            (item.external_work_item_resource_id == ^resource.id and
               (item.external_id in ^external_ids or item.external_available == true)) or
              item.id in ^delivery_ids,
          order_by: [asc: item.id],
          lock: "FOR UPDATE",
          select: item.id
      )

      with :ok <- do_upsert_work_items(resource, connection, repository_id, items, external_ids) do
        DeliveryProjection.persist_deliveries(prepared_deliveries)
      end
    end
  end

  defp do_upsert_work_items(resource, connection, repository_id, items, external_ids) do
    existing =
      from(item in WorkItem,
        where:
          item.external_work_item_resource_id == ^resource.id and
            item.external_id in ^external_ids
      )
      |> Repo.all()
      |> Map.new(&{&1.external_id, &1})

    positions =
      from(item in WorkItem,
        where: item.project_id == ^resource.project_id,
        group_by: item.status,
        select: {item.status, max(item.position)}
      )
      |> Repo.all()
      |> Map.new()

    result =
      Enum.reduce_while(items, {:ok, positions}, fn item, {:ok, current_positions} ->
        attrs = provider_work_item_attrs(resource, connection, item)

        case existing[Map.get(item, :external_id)] do
          nil ->
            status = Map.get(item, :status)
            position = Map.get(current_positions, status, -1) + 1

            insert_result =
              %WorkItem{}
              |> WorkItem.provider_changeset(
                Map.merge(attrs, %{
                  repository_resource_id: repository_id,
                  status: status,
                  assignee_type: "unassigned",
                  blocked: false,
                  position: position
                })
              )
              |> Repo.insert()

            case insert_result do
              {:ok, _item} -> {:cont, {:ok, Map.put(current_positions, status, position)}}
              {:error, reason} -> {:halt, {:error, reason}}
            end

          work_item ->
            attrs =
              if is_nil(work_item.orchestration_task_id) and
                   is_nil(work_item.repository_resource_id) and is_binary(repository_id),
                 do: Map.put(attrs, :repository_resource_id, repository_id),
                 else: attrs

            case update_provider_work_item(work_item, attrs) do
              {:ok, _item} -> {:cont, {:ok, current_positions}}
              {:error, reason} -> {:halt, {:error, reason}}
            end
        end
      end)

    case result do
      {:ok, _positions} -> mark_missing_work_items_unavailable(resource.id, external_ids)
      {:error, reason} -> {:error, reason}
    end
  end

  defp prepare_provider_work_items(resource, connection, repository_id, items) do
    items
    |> Enum.reduce_while({:ok, [], %{}}, fn item, {:ok, order, by_id} ->
      with :ok <- validate_provider_revision(connection.provider, item),
           {:ok, item} <-
             validate_provider_work_item(resource, connection, repository_id, item) do
        external_id = Map.get(item, :external_id)

        case by_id[external_id] do
          nil ->
            {:cont, {:ok, [external_id | order], Map.put(by_id, external_id, item)}}

          existing ->
            case provider_item_order(connection.provider, item, existing) do
              :newer ->
                {:cont, {:ok, order, Map.put(by_id, external_id, item)}}

              :older ->
                {:cont, {:ok, order, by_id}}

              :same ->
                if provider_item_snapshot(item) == provider_item_snapshot(existing),
                  do: {:cont, {:ok, order, by_id}},
                  else: {:halt, {:error, :invalid_provider_response}}
            end
        end
      else
        {:error, reason} -> {:halt, {:error, reason}}
      end
    end)
    |> case do
      {:ok, order, by_id} -> {:ok, order |> Enum.reverse() |> Enum.map(&Map.fetch!(by_id, &1))}
      {:error, reason} -> {:error, reason}
    end
  end

  defp validate_provider_revision("azure_devops", item) do
    case item |> Map.get(:provider_data, %{}) |> provider_revision() do
      revision when is_integer(revision) and revision > 0 -> :ok
      _revision -> {:error, :invalid_provider_response}
    end
  end

  defp validate_provider_revision(_provider, _item), do: :ok

  defp validate_provider_work_item(resource, connection, repository_id, item) do
    attrs =
      resource
      |> provider_work_item_attrs(connection, item)
      |> Map.merge(%{
        repository_resource_id: repository_id,
        status: Map.get(item, :status),
        assignee_type: "unassigned",
        blocked: false,
        position: 0
      })

    changeset = WorkItem.provider_changeset(%WorkItem{}, attrs)

    if changeset.valid? do
      normalized = Ecto.Changeset.apply_changes(changeset)

      {:ok,
       %{
         external_id: normalized.external_id,
         external_url: normalized.external_url,
         external_state: normalized.external_state,
         external_updated_at: normalized.external_updated_at,
         external_assignee_name: normalized.external_assignee_name,
         labels: normalized.labels,
         provider_data: normalized.external_data,
         title: normalized.title,
         description: normalized.description,
         status: normalized.status,
         priority: normalized.priority
       }}
    else
      {:error, changeset}
    end
  end

  defp provider_item_order("azure_devops", incoming, stored) do
    case {provider_revision(incoming.provider_data), provider_revision(stored.provider_data)} do
      {incoming_revision, stored_revision}
      when is_integer(incoming_revision) and is_integer(stored_revision) ->
        compare(incoming_revision, stored_revision)

      {nil, stored_revision} when is_integer(stored_revision) ->
        :older

      {_incoming_revision, nil} ->
        provider_item_order("timestamp", incoming, stored)
    end
  end

  defp provider_item_order(_provider, incoming, stored) do
    incoming.external_updated_at
    |> DateTime.compare(stored.external_updated_at)
    |> compare_result()
  end

  defp provider_item_snapshot(item) do
    Map.take(item, [
      :external_url,
      :external_state,
      :external_updated_at,
      :external_assignee_name,
      :labels,
      :provider_data,
      :title,
      :description,
      :status,
      :priority
    ])
  end

  defp update_provider_work_item(work_item, attrs) do
    changeset = WorkItem.provider_update_changeset(work_item, attrs)

    if changeset.valid? do
      candidate = Ecto.Changeset.apply_changes(changeset)

      case provider_snapshot_order(candidate, work_item) do
        :newer ->
          VersionedChangeset.update_with_stale_error(changeset)

        :older ->
          restore_provider_availability(work_item, attrs)

        :same ->
          if provider_snapshot(candidate) == provider_snapshot(work_item),
            do: restore_provider_availability(work_item, attrs),
            else: {:error, :invalid_provider_response}
      end
    else
      {:error, changeset}
    end
  end

  defp restore_provider_availability(work_item, attrs) do
    availability_attrs =
      attrs
      |> Map.take([:repository_resource_id])
      |> Map.put(:external_available, true)

    work_item
    |> WorkItem.provider_update_changeset(availability_attrs)
    |> VersionedChangeset.update_with_stale_error()
  end

  defp provider_snapshot_order(
         %{external_provider: "azure_devops"} = candidate,
         %{external_provider: "azure_devops"} = current
       ) do
    case {provider_revision(candidate.external_data), provider_revision(current.external_data)} do
      {incoming, stored} when is_integer(incoming) and is_integer(stored) ->
        compare(incoming, stored)

      {_incoming, stored} when is_integer(stored) ->
        :older

      _revisions ->
        compare_external_timestamp(candidate, current)
    end
  end

  defp provider_snapshot_order(%{external_provider: "github"} = candidate, %{external_provider: "github"} = current) do
    case compare_external_timestamp(candidate, current) do
      :same -> :newer
      order -> order
    end
  end

  defp provider_snapshot_order(candidate, current), do: compare_external_timestamp(candidate, current)

  defp compare_external_timestamp(%{external_updated_at: %DateTime{} = incoming}, %{
         external_updated_at: %DateTime{} = stored
       }), do: incoming |> DateTime.compare(stored) |> compare_result()

  defp compare_external_timestamp(%{external_updated_at: %DateTime{}}, _current), do: :newer
  defp compare_external_timestamp(_candidate, _current), do: :older

  defp provider_snapshot(item) do
    Map.take(item, [
      :external_url,
      :external_state,
      :external_updated_at,
      :external_assignee_name,
      :labels,
      :external_data,
      :title,
      :description,
      :priority
    ])
  end

  defp compare(left, right) when left > right, do: :newer
  defp compare(left, right) when left < right, do: :older
  defp compare(_left, _right), do: :same

  defp compare_result(:gt), do: :newer
  defp compare_result(:lt), do: :older
  defp compare_result(:eq), do: :same

  defp provider_revision(data) when is_map(data) do
    case Map.get(data, "revision", Map.get(data, :revision)) do
      revision when is_integer(revision) and revision >= 0 -> revision
      _revision -> nil
    end
  end

  defp provider_revision(_data), do: nil

  defp mark_missing_work_items_unavailable(resource_id, external_ids) do
    query =
      from item in WorkItem,
        where: item.external_work_item_resource_id == ^resource_id and item.external_available == true

    query =
      if external_ids == [],
        do: query,
        else: from(item in query, where: item.external_id not in ^external_ids)

    Repo.update_all(query,
      set: [external_available: false, updated_at: Support.now()],
      inc: [lock_version: 1]
    )

    :ok
  end

  defp provider_work_item_attrs(resource, connection, item) do
    %{
      project_id: resource.project_id,
      external_work_item_resource_id: resource.id,
      external_provider: connection.provider,
      external_id: Map.get(item, :external_id),
      external_url: Map.get(item, :external_url),
      external_state: Map.get(item, :external_state),
      external_updated_at: Map.get(item, :external_updated_at),
      external_available: true,
      external_assignee_name: Map.get(item, :external_assignee_name),
      external_data: Map.get(item, :provider_data, %{}),
      labels: Map.get(item, :labels, []),
      title: Map.get(item, :title),
      description: Map.get(item, :description),
      priority: Map.get(item, :priority)
    }
  end

  defp matching_repository(%{provider: "github", external_ref: reference} = resource) when is_binary(reference) do
    reference = String.downcase(reference)

    Repo.one(
      from repository in ProjectResource,
        where:
          repository.project_id == ^resource.project_id and
            repository.connection_id == ^resource.connection_id and
            repository.kind == "repository" and
            fragment("lower(?)", repository.external_ref) == ^reference,
        select: repository.id,
        limit: 1
    )
  end

  defp matching_repository(_resource), do: nil
end
