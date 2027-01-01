defmodule SymmetryControl.Accounts.AutomationGrants do
  @moduledoc """
  Explicit operator-granted capabilities on active automation instances:
  dedicated PR review poster authorization and isolated VCS custody attestation
  bound to `(provider, principal)` and optional credential fingerprint.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo

  @providers ["github", "azure_devops"]
  # The request schema bounds, which match the `varchar(255)` columns (both count code points).
  @max_name_length 255
  @fingerprint_regex ~r/\A[0-9a-f]{64}\z/

  @spec authorize_dedicated_poster(String.t(), String.t(), map()) :: {:ok, Instance.t()} | {:error, term()}
  def authorize_dedicated_poster(instance_id, operator_user_id, attrs) do
    enabled = Map.get(attrs, :enabled, true) == true
    provider = Map.get(attrs, :provider)
    actor = Map.get(attrs, :actor)

    with {:ok, inst_uuid} <- Ecto.UUID.cast(instance_id),
         {:ok, user_uuid} <- Ecto.UUID.cast(operator_user_id),
         true <- not enabled or (provider in @providers and bounded_name?(actor)) do
      update_team_automation_instance(inst_uuid, user_uuid, :poster_principal_required, fn instance ->
        if enabled do
          %{
            dedicated_poster: true,
            poster_provider: provider,
            poster_actor: String.trim(actor),
            last_heartbeat_at: instance.last_heartbeat_at || Clock.now()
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

  @spec attest_isolated_vcs_custody(String.t(), String.t(), map()) ::
          {:ok, Instance.t()} | {:error, term()}
  def attest_isolated_vcs_custody(instance_id, operator_user_id, %{verified: verified} = attrs) do
    provider = Map.get(attrs, :provider)
    principal = Map.get(attrs, :principal)
    fingerprint = Map.get(attrs, :credential_fingerprint)

    trimmed_principal = if is_binary(principal), do: String.trim(principal)
    trimmed_fp = if is_binary(fingerprint) and String.trim(fingerprint) != "", do: String.trim(fingerprint)

    valid_grant? =
      is_boolean(verified) and
        (not verified or
           (provider in @providers and bounded_name?(principal) and
              (is_nil(trimmed_fp) or Regex.match?(@fingerprint_regex, trimmed_fp))))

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

  defp bounded_name?(value) do
    is_binary(value) and String.trim(value) != "" and
      length(String.codepoints(String.trim(value))) <= @max_name_length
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
