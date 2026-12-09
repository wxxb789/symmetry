defmodule SymmetryControl.Workrooms.Claims do
  @moduledoc """
  Single-writer physical worktree claims.

  Ownership is never released by prose, lease expiry, or reply publication. Only an
  explicit same-owner `WaitStopped` proof clears the owner, and an active agent switch
  keeps the row fenced so a replacement writer cannot be admitted early.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Support

  @os_mechanisms ["windows_job_object", "linux_process_group", "systemd_scope"]
  @active_run_states ["claimed", "running", "stopping"]

  @spec acquire(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def acquire(worktree_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    Repo.transaction(fn ->
      run = Support.lock_run!(fetch(attrs, :run_id, nil))
      Support.authorize_run_owner!(run, credential)

      if run.instance_id != instance_id, do: Repo.rollback(:unauthorized)
      if run.state not in @active_run_states, do: Repo.rollback(:run_not_active)

      lease = Support.lock_run_lease!(run)
      if is_nil(lease), do: Repo.rollback(:lease_expired)

      if fetch(attrs, :claim_id, run.claim_id) != run.claim_id or
           fetch(attrs, :generation, run.generation) != run.generation or
           fetch(attrs, :runtime_epoch, lease.runtime_epoch) != lease.runtime_epoch do
        Repo.rollback(:ownership_lost)
      end

      ensure_worktree_owned!(worktree_id, instance_id)
      claim = lock_or_insert_claim!(instance_id, worktree_id)
      fence = fence(attrs, run)

      cond do
        validate_fence!(fence) != :ok ->
          Repo.rollback(:invalid_fence)

        claim.active_switch_id != nil ->
          Repo.rollback(:switch_in_progress)

        is_nil(claim.owner_run_id) and is_nil(claim.fenced_until_stop_of_run_id) ->
          assign_owner!(claim, run, fence, instance_id, worktree_id)
          %{acquired: true, replayed: false, owner_run_id: run.id, claim_id: fence["claim_id"]}

        uuid_string(claim.owner_run_id) == run.id ->
          if CanonicalJson.sha256(claim.owner_fence || %{}) == CanonicalJson.sha256(fence) do
            %{acquired: true, replayed: true, owner_run_id: run.id, claim_id: fence["claim_id"]}
          else
            Repo.rollback(:worktree_claimed)
          end

        true ->
          Repo.rollback(:worktree_claimed)
      end
    end)
  end

  def acquire(_worktree_id, _credential, _attrs), do: {:error, :unauthorized}

  @spec release(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def release(worktree_id, %Credential{kind: :instance_token, instance_id: instance_id}, attrs) do
    proof = fetch(attrs, :stop_proof, nil)
    run_id = fetch(attrs, :run_id, nil)

    if valid_stop_proof?(proof) do
      Repo.transaction(fn ->
        run = Support.lock_run!(run_id)

        if run.instance_id != instance_id, do: Repo.rollback(:unauthorized)

        ensure_worktree_owned!(worktree_id, instance_id)
        claim = lock_claim!(instance_id, worktree_id)

        cond do
          is_nil(claim) ->
            Repo.rollback(:worktree_claim_not_found)

          claim.active_switch_id != nil ->
            Repo.rollback(:switch_in_progress)

          is_nil(claim.owner_run_id) and is_nil(claim.fenced_until_stop_of_run_id) ->
            if CanonicalJson.sha256(claim.last_stop_proof || %{}) == CanonicalJson.sha256(proof) do
              %{released: true, replayed: true, run_id: run.id}
            else
              Repo.rollback(:worktree_claim_not_owned)
            end

          uuid_string(claim.owner_run_id) != run.id and
              uuid_string(claim.fenced_until_stop_of_run_id) != run.id ->
            Repo.rollback(:worktree_claim_not_owned)

          not fence_matches_owner?(claim.owner_fence, attrs, run) ->
            Repo.rollback(:ownership_lost)

          true ->
            Repo.update_all(
              from(c in "worktree_claims",
                where:
                  c.instance_id == type(^instance_id, :binary_id) and
                    c.worktree_id == type(^Support.uuid!(worktree_id), :binary_id)
              ),
              set: [
                owner_run_id: nil,
                owner_fence: nil,
                fenced_until_stop_of_run_id: nil,
                last_stop_proof: proof,
                lock_version: claim.lock_version + 1,
                updated_at: Support.now()
              ]
            )

            %{released: true, replayed: false, run_id: run.id}
        end
      end)
    else
      {:error, :unproven_stop}
    end
  end

  def release(_worktree_id, _credential, _attrs), do: {:error, :unauthorized}

  @spec fetch_claim(String.t(), String.t()) :: map() | nil
  def fetch_claim(instance_id, worktree_id) do
    from(c in "worktree_claims",
      where:
        c.instance_id == type(^Support.uuid!(instance_id), :binary_id) and
          c.worktree_id == type(^Support.uuid!(worktree_id), :binary_id),
      select: %{
        instance_id: c.instance_id,
        worktree_id: c.worktree_id,
        owner_run_id: c.owner_run_id,
        owner_fence: c.owner_fence,
        active_switch_id: c.active_switch_id,
        fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
        lock_version: c.lock_version
      }
    )
    |> Repo.one()
    |> case do
      nil ->
        nil

      claim ->
        %{
          instance_id: Support.uuid_string(claim.instance_id),
          worktree_id: Support.uuid_string(claim.worktree_id),
          owner_run_id: Support.uuid_string(claim.owner_run_id),
          owner_fence: claim.owner_fence,
          active_switch_id: Support.uuid_string(claim.active_switch_id),
          fenced_until_stop_of_run_id: Support.uuid_string(claim.fenced_until_stop_of_run_id),
          lock_version: claim.lock_version
        }
    end
  end

  defp ensure_worktree_owned!(worktree_id, instance_id) do
    if is_nil(
         Repo.one(
           from(w in "worktrees",
             where:
               w.id == type(^Support.uuid!(worktree_id), :binary_id) and
                 w.instance_id == type(^instance_id, :binary_id),
             select: w.id
           )
         )
       ) do
      Repo.rollback(:worktree_not_found)
    end
  end

  defp lock_or_insert_claim!(instance_id, worktree_id) do
    Repo.insert_all(
      "worktree_claims",
      [
        %{
          instance_id: Ecto.UUID.dump!(instance_id),
          worktree_id: Ecto.UUID.dump!(Support.uuid!(worktree_id)),
          lock_version: 1
        }
      ],
      on_conflict: :nothing
    )

    lock_claim!(instance_id, worktree_id)
  end

  defp lock_claim!(instance_id, worktree_id) do
    Repo.one(
      from(c in "worktree_claims",
        where:
          c.instance_id == type(^instance_id, :binary_id) and
            c.worktree_id == type(^Support.uuid!(worktree_id), :binary_id),
        select: %{
          owner_run_id: c.owner_run_id,
          owner_fence: c.owner_fence,
          active_switch_id: c.active_switch_id,
          fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
          last_stop_proof: c.last_stop_proof,
          lock_version: c.lock_version
        },
        lock: "FOR UPDATE"
      )
    )
  end

  defp assign_owner!(claim, run, fence, instance_id, worktree_id) do
    Repo.update_all(
      from(c in "worktree_claims",
        where:
          c.instance_id == type(^instance_id, :binary_id) and
            c.worktree_id == type(^Support.uuid!(worktree_id), :binary_id) and
            c.lock_version == ^claim.lock_version and is_nil(c.owner_run_id)
      ),
      set: [
        owner_run_id: Ecto.UUID.dump!(run.id),
        owner_fence: fence,
        fenced_until_stop_of_run_id: nil,
        lock_version: claim.lock_version + 1,
        updated_at: Support.now()
      ]
    )
  end

  defp fence(attrs, run) do
    %{
      "claim_id" => fetch(attrs, :claim_id, run.claim_id),
      "generation" => fetch(attrs, :generation, run.generation),
      "runtime_epoch" => fetch(attrs, :runtime_epoch, 0)
    }
  end

  defp validate_fence!(%{"claim_id" => claim_id, "generation" => gen, "runtime_epoch" => epoch}) do
    cond do
      not match?({:ok, _}, Support.cast_uuid(claim_id)) -> :error
      not is_integer(gen) or gen < 1 -> :error
      not is_integer(epoch) or epoch < 0 -> :error
      true -> :ok
    end
  end

  defp validate_fence!(_fence), do: :error

  defp fence_matches_owner?(owner_fence, attrs, run) do
    expected = fence(attrs, run)

    validate_fence!(owner_fence) == :ok and validate_fence!(expected) == :ok and
      CanonicalJson.sha256(owner_fence) == CanonicalJson.sha256(expected)
  end

  defp valid_stop_proof?(%{"wait_stopped" => true, "os_mechanism" => mechanism}) do
    mechanism in @os_mechanisms
  end

  defp valid_stop_proof?(_proof), do: false

  defp uuid_string(nil), do: nil
  defp uuid_string(<<_::128>> = value), do: Ecto.UUID.load!(value)
  defp uuid_string(value), do: value

  defp fetch(map, key, default) when is_map(map) do
    Map.get(map, key, Map.get(map, Atom.to_string(key), default))
  end
end
