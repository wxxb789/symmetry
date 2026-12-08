defmodule SymmetryControl.Workspaces.Resources do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Integrations.Connection
  alias SymmetryControl.Orchestration.Runtime
  alias SymmetryControl.Repo
  alias SymmetryControl.Schemas.VersionedChangeset
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.Support
  alias SymmetryControl.Workspaces.WorkItem

  @spec create_resource(Ecto.UUID.t(), map()) ::
          {:ok, ProjectResource.t()} | {:error, :not_found | Ecto.Changeset.t()}
  def create_resource(project_id, attrs) when is_map(attrs) do
    Support.run_uuid_transaction(project_id, fn ->
      project = Support.lock_project(project_id)
      project |> Support.ensure_active_project() |> Support.require_ok!()
      attrs = attrs |> prepare_resource_attrs() |> Support.unwrap_or_rollback()

      project
      |> Ecto.build_assoc(:resources)
      |> ProjectResource.changeset(attrs)
      |> validate_registered_reference()
      |> Repo.insert()
      |> Support.unwrap_or_rollback()
    end)
  end

  @spec update_resource(Ecto.UUID.t(), map()) ::
          {:ok, ProjectResource.t()} | {:error, :not_found | Ecto.Changeset.t()}
  def update_resource(resource_id, attrs) when is_map(attrs) do
    Support.run_uuid_transaction(resource_id, fn ->
      resource = Support.lock_resource_with_project(resource_id)
      resource.project |> Support.ensure_active_project() |> Support.require_ok!()

      with {:ok, attrs} <- Support.expect_version(resource, attrs),
           {:ok, attrs} <- prepare_resource_attrs(attrs, resource),
           changeset =
             resource
             |> ProjectResource.update_changeset(Map.drop(attrs, [:project_id, "project_id"]))
             |> validate_registered_reference(),
           :ok <- resource_identity_change_allowed(resource, changeset) do
        Support.update_versioned_or_rollback(changeset)
      else
        {:error, reason} -> Repo.rollback(reason)
      end
    end)
  end

  @spec delete_resource(Ecto.UUID.t(), pos_integer()) ::
          {:ok, ProjectResource.t()} | {:error, :not_found | :invalid_request | :stale}
  def delete_resource(resource_id, expected_version) do
    Support.run_uuid_transaction(resource_id, fn ->
      resource = Support.lock_resource_with_project(resource_id)

      with :ok <- Support.ensure_active_project(resource.project),
           :ok <- ensure_resource_unreferenced(resource),
           :ok <- VersionedChangeset.matches_version(resource, expected_version) do
        resource
        |> ProjectResource.delete_changeset()
        |> VersionedChangeset.delete_with_stale_error()
        |> Support.unwrap_or_rollback()
      else
        {:error, reason} -> Repo.rollback(reason)
      end
    end)
  end

  defp ensure_resource_unreferenced(resource) do
    work_item_reference? =
      Repo.exists?(
        from item in WorkItem,
          where:
            item.repository_resource_id == ^resource.id or
              item.ci_resource_id == ^resource.id or
              item.external_work_item_resource_id == ^resource.id
      )

    runtime_reference? =
      Repo.exists?(from runtime in Runtime, where: runtime.repository_resource_id == ^resource.id)

    if work_item_reference? or runtime_reference?,
      do: {:error, :state_conflict},
      else: :ok
  end

  defp resource_identity_change_allowed(resource, changeset) do
    if Enum.any?(
         [:kind, :provider, :connection_id, :external_ref],
         &Map.has_key?(changeset.changes, &1)
       ),
       do: ensure_resource_unreferenced(resource),
       else: :ok
  end

  defp ensure_connection_capability(connection, kind) do
    capability =
      case kind do
        "repository" -> "repositories"
        "work_tracking" -> "work_items"
        "ci" -> "ci"
        _ -> nil
      end

    cond do
      is_nil(capability) -> {:error, :invalid_request}
      capability in connection.capabilities -> :ok
      true -> {:error, :capability_not_granted}
    end
  end

  defp prepare_resource_attrs(attrs, resource \\ nil) do
    connection_id =
      if Support.attr_present?(attrs, :connection_id),
        do: Support.present(Support.attr_value(attrs, :connection_id, nil)),
        else: resource && resource.connection_id

    case connection_id do
      nil ->
        attrs =
          if resource && resource.connection_id do
            attrs
            |> VersionedChangeset.put_attr(:connection_id, nil)
            |> VersionedChangeset.put_attr(:provider, nil)
            |> VersionedChangeset.put_attr(:status, "unknown")
            |> VersionedChangeset.put_attr(:sync_status, "unknown")
            |> VersionedChangeset.put_attr(:status_message, nil)
            |> VersionedChangeset.put_attr(:last_checked_at, nil)
            |> VersionedChangeset.put_attr(:last_synced_at, nil)
          else
            attrs
          end

        {:ok, attrs}

      id ->
        with {:ok, connection_id} <- Ecto.UUID.cast(id),
             %Connection{} = connection <-
               Repo.one(
                 from connection in Connection,
                   where: connection.id == ^connection_id,
                   lock: "FOR SHARE"
               ) do
          kind = Support.attr_value(attrs, :kind, resource && resource.kind)
          connection |> ensure_connection_capability(kind) |> Support.require_ok!()

          connection
          |> SymmetryControl.Integrations.validate_resource_reference(
            kind,
            Support.attr_value(attrs, :external_ref, resource && resource.external_ref)
          )
          |> Support.require_ok!()

          reset? =
            is_nil(resource) or resource.connection_id != connection.id or
              kind != resource.kind or
              (Support.attr_present?(attrs, :external_ref) and
                 Support.present(Support.attr_value(attrs, :external_ref, nil)) !=
                   resource.external_ref)

          attrs =
            attrs
            |> VersionedChangeset.drop_attrs([
              :provider,
              :url,
              :status,
              :sync_status,
              :status_message,
              :metadata,
              :last_checked_at,
              :last_synced_at
            ])
            |> VersionedChangeset.put_attr(:connection_id, connection.id)
            |> VersionedChangeset.put_attr(:provider, connection.provider)

          attrs =
            if reset? do
              attrs
              |> VersionedChangeset.put_attr(:url, nil)
              |> VersionedChangeset.put_attr(:status, "unknown")
              |> VersionedChangeset.put_attr(:sync_status, "unknown")
              |> VersionedChangeset.put_attr(:status_message, nil)
              |> VersionedChangeset.put_attr(:metadata, %{})
              |> VersionedChangeset.put_attr(:last_checked_at, nil)
              |> VersionedChangeset.put_attr(:last_synced_at, nil)
            else
              attrs
            end

          {:ok, attrs}
        else
          _ -> {:error, :not_found}
        end
    end
  end

  defp validate_registered_reference(changeset) do
    kind = Ecto.Changeset.get_field(changeset, :kind)
    external_ref = Ecto.Changeset.get_field(changeset, :external_ref)

    cond do
      not changeset.valid? or kind not in ["agent", "runtime"] ->
        changeset

      kind == "runtime" and
          (not Support.valid_uuid?(external_ref) or
             not Repo.exists?(from runtime in Runtime, where: runtime.id == ^external_ref)) ->
        Ecto.Changeset.add_error(changeset, :external_ref, "must reference a registered runtime")

      kind == "agent" and
          not Repo.exists?(from runtime in Runtime, where: runtime.agent_profile == ^external_ref) ->
        Ecto.Changeset.add_error(
          changeset,
          :external_ref,
          "must reference a registered agent profile"
        )

      true ->
        changeset
    end
  end
end
