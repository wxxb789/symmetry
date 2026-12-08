defmodule SymmetryControl.Integrations do
  @moduledoc """
  Provider-neutral engineering connections and synchronization.

  Provider authorization comes from local CLI sessions and is never persisted
  or included in daemon protocol messages.

  In-flight synchronization markers are presentation only, not ownership or
  recovery authority. A crashed check may leave one behind; a later check can
  overwrite it without a timeout or reaper.
  """

  import Ecto.Query

  alias SymmetryControl.Integrations.Connection
  alias SymmetryControl.Integrations.DeliveryProjection
  alias SymmetryControl.Integrations.ResourceSync
  alias SymmetryControl.Integrations.Support
  alias SymmetryControl.Repo
  alias SymmetryControl.Schemas.VersionedChangeset
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.WorkItem

  def list_connections do
    Repo.all(from connection in Connection, order_by: [asc: connection.name, asc: connection.id])
  end

  @doc """
  Supported provider catalog for the connection surfaces.

  The allowed auth type and capability ids come from the connection schema, so
  the browser never restates provider policy.
  """
  def connection_providers do
    Enum.map(Connection.providers(), fn provider ->
      [auth_type] = Connection.auth_types(provider)

      %{
        id: provider,
        auth_type: auth_type,
        capabilities: Connection.capabilities()
      }
    end)
  end

  @doc """
  Bound resources grouped by connection, used by the connection reads.

  Pass `:all` for every connection or a list of connection ids to scope the
  read. Each returned resource carries its `project` association.
  """
  def list_bound_resources(connection_ids \\ :all) do
    query =
      from resource in ProjectResource,
        join: project in Project,
        on: project.id == resource.project_id,
        where: not is_nil(resource.connection_id),
        order_by: [asc: project.key, asc: resource.kind, asc: resource.name, asc: resource.id],
        preload: [project: project]

    query =
      case connection_ids do
        :all -> query
        ids -> from resource in query, where: resource.connection_id in ^ids
      end

    query
    |> Repo.all()
    |> Enum.group_by(& &1.connection_id)
  end

  def create_connection(attrs) when is_map(attrs) do
    with :ok <- Support.reject_secret_attrs(attrs),
         {:ok, auth_type} <- connection_auth_type(Support.attr_value(attrs, :provider)) do
      attrs =
        attrs
        |> VersionedChangeset.drop_attrs([:status, :status_message, :metadata, :last_checked_at])
        |> VersionedChangeset.put_attr(:auth_type, auth_type)

      changeset = Connection.changeset(%Connection{}, attrs)

      # A replay repeats exactly a valid submission, so the full input is
      # validated before the fast path: an invalid payload is refused with the
      # ordinary field errors instead of being normalized into a match.
      if changeset.valid? do
        case applied_connection(changeset) do
          {:ok, connection} ->
            {:replayed, connection}

          :error ->
            changeset
            |> Repo.insert()
            |> replay_racing_connection()
        end
      else
        {:error, changeset}
      end
    end
  end

  def update_connection(connection_id, attrs) when is_map(attrs) do
    with :ok <- Support.reject_secret_attrs(attrs),
         {:ok, expected_version} <- VersionedChangeset.expected_version(attrs),
         {:ok, connection_id} <- Ecto.UUID.cast(connection_id) do
      fn ->
        connection_snapshot =
          Repo.get(Connection, connection_id) || Repo.rollback(:not_found)

        project_ids =
          Repo.all(
            from resource in ProjectResource,
              where: resource.connection_id == ^connection_snapshot.id,
              distinct: resource.project_id,
              select: resource.project_id
          )

        Repo.all(
          from project in Project,
            where: project.id in ^project_ids,
            order_by: [asc: project.id],
            lock: "FOR UPDATE"
        )

        Repo.all(
          from resource in ProjectResource,
            where: resource.connection_id == ^connection_snapshot.id,
            order_by: [asc: resource.id],
            lock: "FOR UPDATE"
        )

        connection =
          Repo.one(
            from connection in Connection,
              where: connection.id == ^connection_id,
              lock: "FOR UPDATE"
          ) || Repo.rollback(:not_found)

        with :ok <- VersionedChangeset.matches_version(connection, expected_version),
             :ok <- connection_identity_editable(connection, attrs) do
          attrs =
            attrs
            |> VersionedChangeset.drop_attr(:version)
            |> VersionedChangeset.drop_attrs([
              :auth_type,
              :status,
              :status_message,
              :metadata,
              :last_checked_at
            ])

          changeset = Connection.update_changeset(connection, attrs)
          reset_health? = Map.has_key?(changeset.changes, :capabilities)

          changeset =
            if reset_health? do
              changeset
              |> Ecto.Changeset.put_change(:status, "unknown")
              |> Ecto.Changeset.put_change(:status_message, nil)
              |> Ecto.Changeset.put_change(:metadata, %{})
              |> Ecto.Changeset.put_change(:last_checked_at, nil)
            else
              changeset
            end

          case VersionedChangeset.update_with_stale_error(changeset) do
            {:ok, updated} ->
              if reset_health? do
                Repo.update_all(
                  from(resource in ProjectResource,
                    join: project in Project,
                    on: project.id == resource.project_id,
                    where: resource.connection_id == ^updated.id and project.status == "active"
                  ),
                  set: [
                    status: "unknown",
                    sync_status: "unknown",
                    status_message: nil,
                    last_checked_at: nil,
                    last_synced_at: nil
                  ],
                  inc: [lock_version: 1]
                )

                clear_removed_delivery_authority(connection, updated)
              end

              updated

            {:error, reason} ->
              Repo.rollback(reason)
          end
        else
          {:error, reason} -> Repo.rollback(reason)
        end
      end
      |> Repo.transaction()
      |> Support.unwrap_transaction()
    else
      :error -> {:error, :not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def delete_connection(connection_id, expected_version) do
    with {:ok, connection} <- Support.fetch(Connection, connection_id),
         :ok <- VersionedChangeset.matches_version(connection, expected_version) do
      connection
      |> Connection.delete_changeset()
      |> VersionedChangeset.delete_with_stale_error()
    end
  end

  def check_connection(connection_id) do
    with {:ok, connection} <- Support.fetch(Connection, connection_id) do
      check_connection_snapshot(connection)
    end
  end

  def validate_resource_reference(connection, kind, reference) do
    provider = Support.provider_module(connection.provider)
    provider.validate_resource_reference(connection, kind, reference)
  end

  defdelegate sync_project(project_id), to: ResourceSync
  defdelegate sync_all_resources(), to: ResourceSync
  defdelegate sync_resource(resource_id), to: ResourceSync

  @doc false
  defdelegate execute_accepted_resource_sync_unprojected(connection, resource), to: ResourceSync

  @doc false
  defdelegate project_accepted_resource_sync(connection, resource, sync_result), to: ResourceSync

  @doc false
  defdelegate unprojected_resource_sync_result(resource, sync_result), to: ResourceSync

  @doc false
  defdelegate execute_unprojected_provider_action(conn, res, item, op, input),
    to: DeliveryProjection

  @doc false
  defdelegate execute_unprojected_provider_action(conn, res, item, op, input, binding),
    to: DeliveryProjection

  @doc false
  defdelegate readback_provider_action(conn, res, op, binding), to: DeliveryProjection

  @doc false
  defdelegate project_provider_action_delivery(conn, res, item, op, delivery),
    to: DeliveryProjection

  @doc false
  defdelegate unprojected_provider_action_result(res, item, op, delivery),
    to: DeliveryProjection

  @doc false
  defdelegate project_provider_action_failure(resource, reason), to: DeliveryProjection

  defp check_connection_snapshot(%Connection{} = connection) do
    provider = Support.provider_module(connection.provider)

    with {:ok, auth} <- provider.authenticate(connection),
         {:ok, metadata} <- Support.provider_call(fn -> provider.check(connection, auth) end),
         {:ok, metadata} <- Support.validate_provider_map(metadata || %{}) do
      update_connection_health(connection, %{
        status: "healthy",
        status_message: nil,
        metadata: Map.merge(connection.metadata || %{}, metadata),
        last_checked_at: Support.now()
      })
    else
      {:error, :stale} -> {:error, :stale}
      {:error, reason} -> record_connection_failure(connection, reason)
    end
  end

  defp update_connection_health(connection, attrs) do
    connection
    |> Connection.health_changeset(attrs)
    |> VersionedChangeset.update_with_stale_error()
  end

  defp record_connection_failure(%Connection{} = connection, reason) do
    {code, message} = Support.failure(reason)

    case update_connection_health(connection, %{
           status: "degraded",
           status_message: message,
           metadata: connection.metadata || %{},
           last_checked_at: Support.now()
         }) do
      {:ok, degraded} -> {:error, code, degraded}
      {:error, update_reason} -> {:error, update_reason}
    end
  end

  defp connection_identity_editable(connection, attrs) do
    changed? =
      case Support.attr_value(attrs, :account_ref) do
        value when is_binary(value) -> String.trim(value) != connection.account_ref
        _value -> false
      end

    if changed?, do: {:error, :state_conflict}, else: :ok
  end

  defp clear_removed_delivery_authority(previous, updated) do
    removed =
      MapSet.difference(MapSet.new(previous.capabilities), MapSet.new(updated.capabilities))

    repository_ids = connection_resource_ids(updated.id, "repository")
    ci_ids = connection_resource_ids(updated.id, "ci")

    if MapSet.member?(removed, "changes") and repository_ids != [] do
      Repo.update_all(from(item in WorkItem, where: item.repository_resource_id in ^repository_ids),
        set: [
          external_pull_request_url: nil,
          external_pull_request_state: nil,
          external_review_status: nil,
          external_change_updated_at: nil,
          external_change_data: %{}
        ],
        inc: [lock_version: 1]
      )
    end

    if (MapSet.member?(removed, "changes") or MapSet.member?(removed, "ci")) and
         repository_ids != [] do
      clear_ci_authority(
        from(item in WorkItem, where: item.repository_resource_id in ^repository_ids and is_nil(item.ci_resource_id))
      )
    end

    if MapSet.member?(removed, "ci") do
      if ci_ids != [] do
        clear_ci_authority(from(item in WorkItem, where: item.ci_resource_id in ^ci_ids))
      end
    end
  end

  defp connection_resource_ids(connection_id, kind) do
    Repo.all(
      from resource in ProjectResource,
        where: resource.connection_id == ^connection_id and resource.kind == ^kind,
        select: resource.id
    )
  end

  defp clear_ci_authority(query) do
    Repo.update_all(query,
      set: [external_ci_status: nil, external_ci_updated_at: nil, external_ci_data: %{}],
      inc: [lock_version: 1]
    )
  end

  # An identical connection submission is the same intent: `[provider, name]` is
  # the natural key, so a repeat (double submit, retry after an unknown outcome)
  # returns the applied row instead of creating a second one or a duplicate-name
  # error. The comparison uses the values this submission would store
  # (`apply_changes/1`: a create that omits capabilities stores the schema
  # default), so an omitted optional field is the same intent as its default
  # instead of an unmatchable `nil`. A different payload keeps the ordinary
  # validation error. The natural key is renamable: if the applied row was
  # renamed or removed before the retry, the retry is a new submission.
  defp applied_connection(%Ecto.Changeset{} = changeset) do
    applied = Ecto.Changeset.apply_changes(changeset)

    with %Connection{} = connection <-
           Repo.get_by(Connection, provider: applied.provider, name: applied.name),
         true <- equivalent_intent?(connection, applied) do
      {:ok, connection}
    else
      _value -> :error
    end
  end

  defp equivalent_intent?(connection, applied) do
    connection.account_ref == applied.account_ref and
      normalized_capabilities(connection.capabilities) ==
        normalized_capabilities(applied.capabilities)
  end

  defp replay_racing_connection({:error, %Ecto.Changeset{} = changeset}) do
    with true <- duplicate_name?(changeset),
         {:ok, connection} <- applied_connection(changeset) do
      {:replayed, connection}
    else
      _value -> {:error, changeset}
    end
  end

  defp replay_racing_connection(result), do: result

  # Ecto attributes a composite unique-constraint error to the first field of
  # the constraint, so the `[provider, name]` index reports on `:provider`.
  # The unique-index error is recognized on any field.
  defp duplicate_name?(changeset) do
    Enum.any?(changeset.errors, fn
      {_field, {_message, options}} -> options[:constraint] == :unique
      _error -> false
    end)
  end

  defp normalized_capabilities(value) when is_list(value) do
    value |> Enum.filter(&is_binary/1) |> Enum.uniq() |> Enum.sort()
  end

  # The connection schema owns the provider→auth-type policy (`auth_types/1`);
  # a provider without exactly one auth type is an unknown provider.
  defp connection_auth_type(provider) do
    case Connection.auth_types(provider) do
      [auth_type] -> {:ok, auth_type}
      _other -> {:error, :invalid_request}
    end
  end
end
