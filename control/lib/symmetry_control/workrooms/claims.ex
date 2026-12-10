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
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Support

  @active_run_states ["claimed", "running", "stopping"]

  @spec acquire(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def acquire(worktree_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    result =
      Repo.transaction(fn ->
        # Canonical lock ordering: task (if bound) -> worktree -> run -> claim (R2 Snapshot P1 & DB-order P2).
        run_id = Support.attr(attrs, :run_id)
        locked_task = lock_task_for_run!(run_id)
        ensure_worktree_owned!(worktree_id, instance_id)

        # R2 Control snapshot P1: Revalidate under the task + worktree locks that a task-bound
        # run is still bound to THIS exact `(instance_id, worktree_id)` (never re-claiming a
        # former worktree after a concurrent snapshot relay transfer rebounds the task!).
        if locked_task != nil and not is_nil(locked_task.worktree_id) do
          if locked_task.host_instance_id != instance_id or locked_task.worktree_id != Support.uuid!(worktree_id) do
            Repo.rollback(:worktree_claim_conflict)
          end
        end

        run = Support.lock_run!(run_id)
        Support.authorize_run_owner!(run, credential)

        if run.instance_id != instance_id, do: Repo.rollback(:unauthorized)
        if run.state not in @active_run_states, do: Repo.rollback(:run_not_active)

        lease = Support.lock_run_lease!(run)
        if is_nil(lease), do: Repo.rollback(:lease_expired)

        if Support.attr(attrs, :claim_id, run.claim_id) != run.claim_id or
             Support.attr(attrs, :generation, run.generation) != run.generation or
             Support.attr(attrs, :runtime_epoch, lease.runtime_epoch) != lease.runtime_epoch do
          Repo.rollback(:ownership_lost)
        end

        claim = lock_or_insert_claim!(instance_id, worktree_id)
        fence = fence(attrs, run)
        reserved? = Support.relay_reserved?(instance_id, worktree_id)

        cond do
          reserved? ->
            Repo.rollback(:worktree_claimed)

          validate_fence!(fence) != :ok ->
            Repo.rollback(:invalid_fence)

          claim.active_switch_id != nil ->
            Repo.rollback(:switch_in_progress)

          is_nil(claim.owner_run_id) and is_nil(claim.fenced_until_stop_of_run_id) ->
            assign_owner!(claim, run, fence, instance_id, worktree_id)
            %{acquired: true, replayed: false, owner_run_id: run.id, claim_id: fence["claim_id"]}

          Support.uuid_string(claim.owner_run_id) == run.id ->
            if CanonicalJson.sha256(claim.owner_fence || %{}) == CanonicalJson.sha256(fence) do
              %{acquired: true, replayed: true, owner_run_id: run.id, claim_id: fence["claim_id"]}
            else
              Repo.rollback(:worktree_claimed)
            end

          true ->
            Repo.rollback(:worktree_claimed)
        end
      end)

    with {:ok, receipt} <- result do
      Query.broadcast_room_state_for_worktree(instance_id, worktree_id)
      {:ok, receipt}
    end
  end

  def acquire(_worktree_id, _credential, _attrs), do: {:error, :unauthorized}

  @spec release(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def release(worktree_id, %Credential{kind: :instance_token, instance_id: instance_id}, attrs) do
    proof = Support.attr(attrs, :stop_proof)
    run_id = Support.attr(attrs, :run_id)

    if Support.valid_stop_proof?(proof) do
      result =
        Repo.transaction(fn ->
          # New P2: Lock in ONE deterministic order (`worktree -> run -> claim`) matching
          # `Claims.acquire/3` so concurrent acquire + release on the same worktree/run
          # can NEVER invert locks or deadlock!
          ensure_worktree_owned!(worktree_id, instance_id)
          run = Support.lock_run!(run_id)

          if run.instance_id != instance_id, do: Repo.rollback(:unauthorized)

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

            Support.uuid_string(claim.owner_run_id) != run.id and
                Support.uuid_string(claim.fenced_until_stop_of_run_id) != run.id ->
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

      with {:ok, receipt} <- result do
        Query.broadcast_room_state_for_worktree(instance_id, worktree_id)
        {:ok, receipt}
      end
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
             select: w.id,
             lock: "FOR UPDATE"
           )
         )
       ) do
      Repo.rollback(:worktree_not_found)
    end
  end

  defp lock_task_for_run!(run_id) do
    case Support.cast_uuid(run_id) do
      {:ok, uuid} ->
        task_id =
          Repo.one(
            from(r in "runs",
              join: req in "execution_requests",
              on: req.id == r.execution_request_id,
              left_join: wr in "workrooms",
              on: wr.id == req.workroom_id,
              where: r.id == type(^uuid, :binary_id),
              select: coalesce(req.task_id, wr.task_id)
            )
          )

        if task_id do
          from(t in "tasks",
            where: t.id == ^task_id,
            select: %{
              id: t.id,
              host_instance_id: t.host_instance_id,
              worktree_id: t.worktree_id
            },
            lock: "FOR UPDATE"
          )
          |> Repo.one()
          |> case do
            nil ->
              nil

            task ->
              %{
                id: Support.uuid_string(task.id),
                host_instance_id: Support.uuid_string(task.host_instance_id),
                worktree_id: Support.uuid_string(task.worktree_id)
              }
          end
        end

      :error ->
        nil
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
    owner_session_id =
      non_empty(Support.attr(attrs, :owner_session_id)) ||
        non_empty(run.harness_session_id) ||
        "session-" <> run.id

    launch_id =
      non_empty(Support.attr(attrs, :launch_id)) ||
        "launch-" <> run.id

    receipt_id =
      non_empty(Support.attr(attrs, :receipt_id)) ||
        "rcpt-" <> run.id

    %{
      "claim_id" => Support.attr(attrs, :claim_id, run.claim_id),
      "generation" => Support.attr(attrs, :generation, run.generation),
      "runtime_epoch" => Support.attr(attrs, :runtime_epoch, 0),
      "owner_session_id" => owner_session_id,
      "launch_id" => launch_id,
      "receipt_id" => receipt_id
    }
  end

  defp non_empty(value) when is_binary(value) and value != "", do: value
  defp non_empty(_), do: nil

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

    expected =
      if is_nil(Support.attr(attrs, :receipt_id)) and is_binary(owner_fence["receipt_id"]) do
        Map.put(expected, "receipt_id", owner_fence["receipt_id"])
      else
        expected
      end

    validate_fence!(owner_fence) == :ok and validate_fence!(expected) == :ok and
      CanonicalJson.sha256(owner_fence) == CanonicalJson.sha256(expected)
  end
end
