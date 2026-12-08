defmodule SymmetryControl.Workspaces.Support do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.Schemas.VersionedChangeset
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.WorkItem
  alias SymmetryControl.Workspaces.WorkItemEligibility

  def fetch(schema, id) when is_binary(id) do
    with {:ok, id} <- Ecto.UUID.cast(id),
         value when not is_nil(value) <- Repo.get(schema, id) do
      {:ok, value}
    else
      _ -> {:error, :not_found}
    end
  end

  def fetch(_schema, _id), do: {:error, :not_found}

  def lock_project(project_id) do
    Repo.one(from project in Project, where: project.id == ^project_id, lock: "FOR UPDATE") ||
      Repo.rollback(:not_found)
  end

  def work_item_project_id(work_item_id) do
    Repo.one(from item in WorkItem, where: item.id == ^work_item_id, select: item.project_id) ||
      Repo.rollback(:not_found)
  end

  def lock_work_item_with_project(work_item_id) do
    project = work_item_id |> work_item_project_id() |> lock_project()

    work_item =
      Repo.one(from item in WorkItem, where: item.id == ^work_item_id, lock: "FOR UPDATE") ||
        Repo.rollback(:not_found)

    work_item
    |> Map.put(:project, project)
    |> Repo.preload([
      :ci_resource,
      :external_work_item_resource,
      repository_resource: :connection
    ])
  end

  def lock_resource_with_project(resource_id) do
    project_id =
      Repo.one(
        from resource in ProjectResource,
          where: resource.id == ^resource_id,
          select: resource.project_id
      ) || Repo.rollback(:not_found)

    project = lock_project(project_id)

    resource =
      Repo.one(
        from resource in ProjectResource,
          where: resource.id == ^resource_id,
          lock: "FOR UPDATE"
      ) || Repo.rollback(:not_found)

    Map.put(resource, :project, project)
  end

  def require_ok!(:ok), do: :ok
  def require_ok!({:error, reason}), do: Repo.rollback(reason)

  def ensure_active_project(%Project{status: "active"}), do: :ok
  def ensure_active_project(%Project{}), do: {:error, :state_conflict}

  # Goal ownership is an all-or-nothing relational invariant. Partial rows stay
  # on the legacy path until the Goals migration has made them authoritative.
  def ensure_legacy_work_item(work_item), do: WorkItemEligibility.cancel_gate(work_item)

  def valid_uuid?(id), do: match?({:ok, _}, Ecto.UUID.cast(id))

  def expect_version(record, attrs) do
    with {:ok, expected_version} <- VersionedChangeset.expected_version(attrs),
         :ok <- VersionedChangeset.matches_version(record, expected_version) do
      {:ok, VersionedChangeset.drop_attr(attrs, :version)}
    end
  end

  def unwrap_or_rollback({:ok, value}), do: value
  def unwrap_or_rollback({:error, reason}), do: Repo.rollback(reason)

  def run_uuid_transaction(id, fun) do
    if valid_uuid?(id) do
      Repo.transaction(fun)
    else
      {:error, :not_found}
    end
  end

  def update_versioned_or_rollback(changeset) do
    changeset
    |> VersionedChangeset.update_with_stale_error()
    |> unwrap_or_rollback()
  end

  def attr_present?(attrs, key), do: Map.has_key?(attrs, key) or Map.has_key?(attrs, Atom.to_string(key))

  def attr_value(attrs, key, default) do
    cond do
      Map.has_key?(attrs, key) -> Map.get(attrs, key)
      Map.has_key?(attrs, Atom.to_string(key)) -> Map.get(attrs, Atom.to_string(key))
      true -> default
    end
  end

  def present(value) when is_binary(value) do
    case String.trim(value) do
      "" -> nil
      trimmed -> trimmed
    end
  end

  def present(_value), do: nil

  # The creation identity and the action id are client-minted identifiers with
  # one format rule: 1..128 bytes with no NUL byte. The persisted column keeps
  # its own length guard in WorkItem's changeset (`workspaces/schemas.ex`).
  def valid_client_identity?(value) when is_binary(value),
    do: byte_size(value) in 1..128 and not String.contains?(value, <<0>>)

  def valid_client_identity?(_value), do: false

  def preload_binding(%WorkItem{} = work_item) do
    Repo.preload(
      work_item,
      [:project, :repository_resource, :ci_resource, :external_work_item_resource],
      in_parallel: false
    )
  end
end
