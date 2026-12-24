defmodule SymmetryControl.Credentials do
  @moduledoc """
  Team provider credentials delivered to a daemon only for a live, fenced run.

  A retrieval must prove the instance token, the instance's owner team, the run
  identity, and the active lease fence before Cloak decrypts anything. The value
  is returned once and never persisted on the daemon.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Clock
  alias SymmetryControl.Credentials.TeamCredential
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Repo

  @active_run_states ["claimed", "running", "stopping"]
  @provider_key ~r/^[A-Z][A-Z0-9_]{2,63}$/

  @doc "Fetches one decrypted team credential for a fenced live run."
  @spec fetch(String.t(), String.t(), map(), Credential.t()) :: {:ok, map()} | {:error, term()}
  def fetch(instance_id, name, fence, %Credential{kind: :instance_token, instance_id: instance_id}) do
    Repo.transaction(fn ->
      with {:ok, context} <- instance_context(instance_id),
           # Global lock order across `Runs`, `Ingest`, `Credentials`, and `Quarantine`:
           # `run -> session -> credential -> lease`. Lock `run` FIRST, then `credential`,
           # then `lease` so zero cycles can form across all four paths.
           {:ok, run} <- lock_live_run(context, fence),
           {:ok, credential} <- credential_row(context.team_id, name),
           :ok <- verify_live_lease(run, fence) do
        provider_key = credential.kind

        cond do
          credential.rotation_required ->
            Repo.rollback(:credential_rotation_required)

          Regex.match?(@provider_key, provider_key || "") ->
            record_grant!(run.id, credential.id)

            %{
              "schema_version" => "symmetry.v2.harness_team_credential",
              "name" => credential.name,
              "provider_key" => provider_key,
              "value" => credential.secret
            }

          true ->
            Repo.rollback(:credential_kind_unsupported)
        end
      else
        {:error, reason} -> Repo.rollback(reason)
      end
    end)
  end

  def fetch(_instance_id, _name, _fence, _credential), do: {:error, :unauthorized}

  defp instance_context(instance_id) do
    case Ecto.UUID.cast(instance_id) do
      {:ok, instance_uuid} ->
        case Repo.one(
               from i in "instances",
                 join: u in "users",
                 on: u.id == i.owner_user_id,
                 where: i.id == type(^instance_uuid, :binary_id),
                 select: %{id: i.id, team_id: u.team_id},
                 lock: "FOR SHARE"
             ) do
          nil -> {:error, :instance_not_found}
          context -> {:ok, context}
        end

      :error ->
        {:error, :instance_not_found}
    end
  end

  # Lock the authoritative `runs` row BEFORE acquiring `team_credentials` and `leases`
  # locks to enforce the single global `run -> credential -> lease` lock hierarchy.
  defp lock_live_run(context, fence) do
    with {:ok, run_uuid} <- cast(fence["run_id"]),
         {:ok, claim_uuid} <- cast(fence["claim_id"]),
         generation when is_integer(generation) <- parse_int(fence["generation"]),
         runtime_epoch when is_integer(runtime_epoch) <- parse_int(fence["runtime_epoch"]),
         true <- runtime_epoch >= 0 do
      run =
        Repo.one(
          from r in "runs",
            where: r.id == type(^run_uuid, :binary_id) and r.instance_id == ^context.id,
            select: %{
              id: r.id,
              state: r.state,
              claim_id: r.claim_id,
              generation: r.generation,
              bundle_revision_id: r.bundle_revision_id
            },
            lock: "FOR UPDATE"
        )

      cond do
        is_nil(run) or run.state not in @active_run_states ->
          {:error, :run_fence_stale}

        run.claim_id != Ecto.UUID.dump!(claim_uuid) or run.generation != generation ->
          {:error, :run_fence_stale}

        true ->
          # Atomically bind the team's current head bundle_revision_id onto
          # runs.bundle_revision_id inside this locked launch transaction if
          # still unset, so two launches of the same run never observe different
          # bundle revisions.
          if is_nil(run.bundle_revision_id) do
            case Repo.one(
                   from b in "harness_bundle_revisions",
                     where: b.team_id == ^context.team_id and not is_nil(b.manifest_sha256),
                     order_by: [desc: b.revision],
                     limit: 1,
                     select: b.id
                 ) do
              nil ->
                :ok

              rev_id ->
                Repo.update_all(
                  from(r in "runs", where: r.id == ^run.id and is_nil(r.bundle_revision_id)),
                  set: [bundle_revision_id: rev_id, updated_at: DateTime.utc_now()]
                )
            end
          end

          {:ok, Map.merge(run, %{claim_uuid: claim_uuid, runtime_epoch: runtime_epoch})}
      end
    else
      _other -> {:error, :run_fence_stale}
    end
  end

  defp verify_live_lease(run, _fence) do
    if live_lease?(run.id, run.claim_uuid, run.runtime_epoch) do
      :ok
    else
      {:error, :run_fence_stale}
    end
  end

  defp live_lease?(run_id, claim_uuid, runtime_epoch) do
    lease =
      Repo.one(
        from l in "leases",
          where: l.run_id == ^run_id,
          select: %{claim_id: l.claim_id, runtime_epoch: l.runtime_epoch, expires_at: l.expires_at},
          lock: "FOR SHARE"
      )

    not is_nil(lease) and lease.claim_id == Ecto.UUID.dump!(claim_uuid) and lease.runtime_epoch == runtime_epoch and
      Fence.lease_live?(lease.expires_at, Clock.now())
  end

  defp credential_row(team_id, name) do
    team_uuid = Ecto.UUID.load!(team_id)

    case Repo.one(
           from c in TeamCredential,
             where: c.team_id == ^team_uuid and c.name == ^name,
             select: %{
               id: c.id,
               name: c.name,
               kind: c.kind,
               ciphertext: c.ciphertext,
               rotation_required: c.rotation_required
             },
             lock: "FOR SHARE"
         ) do
      nil -> {:error, :credential_not_found}
      row -> {:ok, Map.put(row, :secret, row.ciphertext)}
    end
  end

  defp record_grant!(run_id, credential_id) do
    Repo.query!(
      """
      INSERT INTO team_credential_grants (run_id, team_credential_id, granted_at)
      VALUES ($1::uuid, $2::uuid, now())
      ON CONFLICT (run_id, team_credential_id) DO NOTHING
      """,
      [run_id, Ecto.UUID.dump!(credential_id)]
    )
  end

  defp cast(value) when is_binary(value) do
    case Ecto.UUID.cast(value) do
      {:ok, uuid} -> {:ok, uuid}
      :error -> :error
    end
  end

  defp cast(_value), do: :error

  defp parse_int(value) when is_integer(value), do: value

  defp parse_int(value) when is_binary(value) do
    case Integer.parse(value) do
      {parsed, ""} -> parsed
      _other -> nil
    end
  end

  defp parse_int(_value), do: nil
end

defmodule SymmetryControl.Credentials.TeamCredential do
  @moduledoc false

  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: false}
  schema "team_credentials" do
    field :team_id, :binary_id
    field :name, :string
    field :kind, :string
    field :ciphertext, SymmetryControl.Vault.Binary
    field :rotation_required, :boolean, default: false
  end
end
