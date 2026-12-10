defmodule SymmetryControl.Accounts.AutomationGrants do
  @moduledoc """
  Explicit operator-granted capabilities on active automation instances:
  dedicated PR review poster authorization and isolated VCS custody attestation
  bound to `(provider, principal)` and optional credential fingerprint.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Repo

  @providers ["github", "azure_devops"]

  @spec authorize_dedicated_poster(String.t(), String.t(), map()) :: {:ok, Instance.t()} | {:error, term()}
  def authorize_dedicated_poster(instance_id, operator_user_id, attrs) do
    enabled = Map.get(attrs, :enabled, true) == true
    provider = Map.get(attrs, :provider)
    actor = Map.get(attrs, :actor)

    with {:ok, inst_uuid} <- Ecto.UUID.cast(instance_id),
         {:ok, user_uuid} <- Ecto.UUID.cast(operator_user_id),
         true <- not enabled or (provider in @providers and is_binary(actor) and String.trim(actor) != "") do
      update_team_automation_instance(inst_uuid, user_uuid, :poster_principal_required, fn instance ->
        if enabled do
          %{
            dedicated_poster: true,
            poster_provider: provider,
            poster_actor: String.trim(actor),
            last_heartbeat_at: instance.last_heartbeat_at || DateTime.utc_now()
          }
        else
          %{dedicated_poster: false, poster_provider: nil, poster_actor: nil}
        end
      end)
    else
      :error -> {:error, :not_found}
      false -> {:error, :invalid_poster_authorization}
    end
  end

  @spec attest_isolated_vcs_custody(String.t(), String.t(), boolean() | map()) ::
          {:ok, Instance.t()} | {:error, term()}
  def attest_isolated_vcs_custody(instance_id, operator_user_id, verified) when is_boolean(verified) do
    attest_isolated_vcs_custody(instance_id, operator_user_id, %{verified: verified})
  end

  def attest_isolated_vcs_custody(instance_id, operator_user_id, attrs) when is_map(attrs) do
    verified =
      cond do
        is_boolean(Map.get(attrs, :verified)) -> Map.get(attrs, :verified)
        is_boolean(Map.get(attrs, "isolated_vcs_custody_verified")) -> Map.get(attrs, "isolated_vcs_custody_verified")
        true -> :invalid
      end

    provider = Map.get(attrs, :provider) || Map.get(attrs, "provider") || Map.get(attrs, "isolated_vcs_provider")
    principal = Map.get(attrs, :principal) || Map.get(attrs, "principal") || Map.get(attrs, "isolated_vcs_principal")

    fingerprint =
      Map.get(attrs, :credential_fingerprint) ||
        Map.get(attrs, "credential_fingerprint") ||
        Map.get(attrs, "isolated_vcs_credential_fingerprint")

    trimmed_principal = if is_binary(principal), do: String.trim(principal)
    trimmed_fp = if is_binary(fingerprint) and String.trim(fingerprint) != "", do: String.trim(fingerprint)

    valid_grant? =
      is_boolean(verified) and
        (not verified or
           (provider in @providers and is_binary(trimmed_principal) and trimmed_principal != ""))

    with {:ok, inst_uuid} <- Ecto.UUID.cast(instance_id),
         {:ok, user_uuid} <- Ecto.UUID.cast(operator_user_id),
         true <- valid_grant? do
      update_team_automation_instance(inst_uuid, user_uuid, :automation_instance_required, fn _instance ->
        if verified do
          %{
            isolated_vcs_custody_verified: true,
            isolated_vcs_provider: provider,
            isolated_vcs_principal: trimmed_principal,
            isolated_vcs_credential_fingerprint: trimmed_fp
          }
        else
          %{
            isolated_vcs_custody_verified: false,
            isolated_vcs_provider: nil,
            isolated_vcs_principal: nil,
            isolated_vcs_credential_fingerprint: nil
          }
        end
      end)
    else
      :error -> {:error, :not_found}
      false -> {:error, :invalid_custody_attestation}
    end
  end

  defp update_team_automation_instance(inst_uuid, user_uuid, kind_error, changes_fn) do
    Repo.transaction(fn ->
      operator = Repo.get(User, user_uuid)
      if is_nil(operator), do: Repo.rollback(:unauthorized)

      instance =
        Repo.one(
          from i in Instance,
            join: u in User,
            on: u.id == i.owner_user_id,
            where: i.id == ^inst_uuid and u.team_id == ^operator.team_id,
            lock: "FOR UPDATE"
        )

      cond do
        is_nil(instance) ->
          Repo.rollback(:not_found)

        instance.instance_kind != "automation" or not is_nil(instance.revoked_at) or instance.status != "active" ->
          Repo.rollback(kind_error)

        true ->
          instance
          |> Ecto.Changeset.change(changes_fn.(instance))
          |> Repo.update!()
      end
    end)
  end
end
