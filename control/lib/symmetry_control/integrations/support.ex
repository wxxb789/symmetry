defmodule SymmetryControl.Integrations.Support do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.Schemas.VersionedChangeset
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.ProjectResource

  @secret_key_names ~w(
    accesstoken
    apikey
    authorization
    clientsecret
    credential
    password
    pat
    refreshtoken
    token
  )

  def validate_provider_map(value) when is_map(value) do
    if secret_data?(value),
      do: {:error, :invalid_provider_response},
      else: {:ok, value}
  end

  def validate_provider_map(_value), do: {:error, :invalid_provider_response}

  def reject_secret_attrs(attrs) do
    if secret_data?(attrs),
      do: {:error, :invalid_request},
      else: :ok
  end

  def secret_data?(value) when is_map(value) do
    Enum.any?(value, fn {key, nested} -> secret_key?(key) or secret_data?(nested) end)
  end

  def secret_data?(value) when is_list(value), do: Enum.any?(value, &secret_data?/1)
  def secret_data?(_value), do: false

  defp secret_key?(key) when is_binary(key) or is_atom(key) do
    normalized =
      key
      |> to_string()
      |> String.downcase()
      |> String.replace(~r/[^a-z0-9]/u, "")

    normalized in @secret_key_names
  end

  defp secret_key?(_key), do: false

  def provider_call(fun) do
    case fun.() do
      {:ok, _value} = result -> result
      {:error, _reason} = result -> result
      _result -> {:error, :invalid_provider_response}
    end
  rescue
    _error -> {:error, :invalid_provider_response}
  end

  def provider_module("github") do
    configured_provider(:github, SymmetryControl.Integrations.Providers.GitHub)
  end

  def provider_module("azure_devops") do
    configured_provider(:azure_devops, SymmetryControl.Integrations.Providers.AzureDevOps)
  end

  defp configured_provider(key, default) do
    :symmetry_control
    |> Application.get_env(:integration_providers, [])
    |> Keyword.get(key, default)
  end

  def require_capability(connection, "repository"), do: require_capabilities(connection, ["repositories"])

  def require_capability(connection, "work_tracking"), do: require_capabilities(connection, ["work_items"])

  def require_capability(connection, "ci"), do: require_capabilities(connection, ["ci"])
  def require_capability(_connection, _kind), do: {:error, :unsupported_resource}

  def require_capabilities(connection, required) do
    if Enum.all?(required, &(&1 in connection.capabilities)),
      do: :ok,
      else: {:error, :capability_not_granted}
  end

  def require_active_project(%Project{status: "active"}), do: :ok
  def require_active_project(%Project{}), do: {:error, :state_conflict}
  def require_active_project(nil), do: {:error, :not_found}

  def record_resource_failure(%ProjectResource{} = resource_snapshot, reason) do
    {code, message} = failure(reason)
    record_resource_failure(resource_snapshot, code, message)
  end

  def record_resource_failure(%ProjectResource{} = resource_snapshot, code, message)
      when is_atom(code) and is_binary(message) do
    case Repo.transaction(fn ->
           project =
             Repo.one(
               from project in Project,
                 where: project.id == ^resource_snapshot.project_id,
                 lock: "FOR SHARE"
             )

           resource =
             Repo.one(
               from resource in ProjectResource,
                 where:
                   resource.id == ^resource_snapshot.id and
                     resource.project_id == ^resource_snapshot.project_id,
                 lock: "FOR UPDATE"
             )

           with :ok <- require_active_project(project),
                :ok <-
                  VersionedChangeset.matches_version(resource, resource_snapshot.lock_version),
                {:ok, degraded} <-
                  resource
                  |> ProjectResource.sync_changeset(%{
                    status: "degraded",
                    sync_status: if(code == :not_found, do: "stale", else: "failed"),
                    status_message: message,
                    last_checked_at: now()
                  })
                  |> VersionedChangeset.update_with_stale_error() do
             degraded
           else
             {:error, :stale} -> :stale
             {:error, update_reason} -> Repo.rollback(update_reason)
           end
         end) do
      {:ok, :stale} -> {:error, :stale}
      {:ok, degraded} -> {:error, code, degraded}
      {:error, update_reason} -> {:error, update_reason}
    end
  end

  def failure({:http, 401, _body}), do: {:provider_unauthorized, "Provider authentication failed"}

  def failure({:http, 403, _body}), do: {:forbidden, "Provider permission denied"}
  def failure({:http, 404, _body}), do: {:not_found, "Provider resource was not found"}

  def failure({:http, status, _body}), do: {:provider_failure, "Provider returned HTTP #{status}"}

  def failure(:not_connected), do: {:not_connected, "Resource has no external connection"}

  def failure(:capability_not_granted), do: {:capability_not_granted, "Connection capability is not granted"}

  def failure(:github_https_required), do: {:provider_failure, "GitHub CLI authentication must use HTTPS"}

  def failure(:github_oauth_required),
    do: {:provider_unauthorized, "GitHub CLI must use browser-based OAuth authentication"}

  def failure(:authentication_unavailable), do: {:provider_unauthorized, "Provider CLI is not authenticated"}

  def failure({:command_unavailable, executable}),
    do: {:provider_failure, "Required provider CLI is unavailable: #{executable}"}

  def failure({:command_failed, executable}),
    do: {:provider_unauthorized, "Provider CLI authentication failed: #{executable}"}

  def failure({:command_timeout, executable}),
    do: {:provider_failure, "Provider CLI authentication timed out: #{executable}"}

  def failure({:transport, _reason}), do: {:provider_failure, "Provider transport failed"}

  def failure(:invalid_provider_response), do: {:provider_failure, "Provider response is invalid"}

  def failure(:invalid_provider_success), do: {:provider_failure, "Provider response is invalid"}

  def failure(%Ecto.Changeset{}), do: {:provider_failure, "Provider response failed validation"}
  def failure(:forbidden), do: {:forbidden, "Provider account does not own this resource"}

  def failure(:invalid_repository_reference), do: {:invalid_request, "Repository reference is invalid"}

  def failure(:invalid_pull_request_url), do: {:invalid_request, "Pull request URL does not match the bound repository"}

  def failure(:missing_head_sha), do: {:provider_failure, "Pull request is missing a head commit"}

  def failure(:missing_commit_id), do: {:provider_failure, "Pull request is missing a source commit"}

  def failure(:missing_ci_reference), do: {:provider_failure, "Work item has no commit or branch for CI lookup"}

  def failure(:ci_history_limit), do: {:provider_failure, "CI history search exceeded the configured page limit"}

  def failure(:unsupported_resource), do: {:invalid_request, "Provider resource type is unsupported"}

  def failure(_reason), do: {:provider_failure, "Provider request failed"}

  def fetch(schema, id) when is_binary(id) do
    with {:ok, id} <- Ecto.UUID.cast(id), value when not is_nil(value) <- Repo.get(schema, id) do
      {:ok, value}
    else
      _ -> {:error, :not_found}
    end
  end

  def fetch(_schema, _id), do: {:error, :not_found}

  def unwrap_transaction({:ok, value}), do: {:ok, value}
  def unwrap_transaction({:error, reason}), do: {:error, reason}

  def attr_value(attrs, key), do: Map.get(attrs, key) || Map.get(attrs, Atom.to_string(key))

  def now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)
end
