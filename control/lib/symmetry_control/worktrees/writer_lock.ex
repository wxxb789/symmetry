defmodule SymmetryControl.Worktrees.WriterLock do
  @moduledoc """
  Sole owner of the physical writer lock (`worktree_claims`).

  At most one `:writer` run holds a `(instance_id, worktree_id)` claim. Ownership is never
  released by prose, lease expiry, or reply publication: only a same-owner **Stop Proof**
  clears it, and an active **Agent Switch** keeps the row fenced so a replacement writer
  cannot be admitted early. Every acquire is fenced by the mandatory 6-tuple
  `(run_id, generation, claim_id, runtime_epoch, lease_token, instance)` re-verified under
  `task -> room -> worktree -> run -> lease -> claim` row locks. Task-scope locking
  (`lock_scope_for_worktree!/3` / `Command.run(..., lock_worktree_scope: true)`)
  serializes concurrent claim, switch, and pause transitions for a worktree.

  Every function except `fetch/2`, `view/1`, `reserved?/3`, `writer_active?/2`,
  `switch_fenced?/2`, `valid_stop_proof?/1`, `fence/1`, and `same_fence?/2` must run inside
  the caller's `Repo.transaction/1`; failures roll that transaction back.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Cutover
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.StateVersion

  @active_run_states ["claimed", "running", "stopping"]
  @stop_mechanisms ["windows_job_object", "linux_process_group", "systemd_scope"]
  @proof_text_fields [:owner_session_id, :launch_id, :receipt_id]
  @release_proof_fields [:claim_id, :generation, :runtime_epoch, :run_id, :owner_run_id] ++ @proof_text_fields
  @wire_stop_proof_keys ["wait_stopped", "os_mechanism", "launch_id", "receipt_id"]

  @type claim_view :: %{
          instance_id: String.t(),
          worktree_id: String.t(),
          owner_run_id: String.t() | nil,
          owner_fence: map() | nil,
          active_switch_id: String.t() | nil,
          fenced_until_stop_of_run_id: String.t() | nil,
          last_stop_proof: map() | nil,
          lock_version: integer()
        }

  # ---------------------------------------------------------------------------
  # Reads
  # ---------------------------------------------------------------------------

  @doc "Public claim view for API and projection reads; `nil` when no claim row exists."
  @spec fetch(term(), term()) :: claim_view() | nil
  def fetch(instance_id, worktree_id) do
    with {:ok, instance_uuid} <- UUID.cast(instance_id),
         {:ok, worktree_uuid} <- UUID.cast(worktree_id) do
      do_fetch(instance_uuid, worktree_uuid)
    else
      :error -> nil
    end
  end

  defp do_fetch(instance_uuid, worktree_uuid) do
    from(c in "worktree_claims",
      where:
        c.instance_id == type(^instance_uuid, :binary_id) and
          c.worktree_id == type(^worktree_uuid, :binary_id),
      select: %{
        instance_id: c.instance_id,
        worktree_id: c.worktree_id,
        owner_run_id: c.owner_run_id,
        owner_fence: c.owner_fence,
        active_switch_id: c.active_switch_id,
        fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
        last_stop_proof: c.last_stop_proof,
        lock_version: c.lock_version
      }
    )
    |> Repo.one()
    |> view()
  end

  @doc "Normalizes a locked or loaded claim row into the string-keyed claim view."
  @spec view(map() | nil) :: claim_view() | nil
  def view(nil), do: nil

  def view(claim) do
    %{
      instance_id: UUID.string(Map.get(claim, :instance_id)),
      worktree_id: UUID.string(Map.get(claim, :worktree_id)),
      owner_run_id: UUID.string(Map.get(claim, :owner_run_id)),
      owner_fence: Map.get(claim, :owner_fence),
      active_switch_id: UUID.string(Map.get(claim, :active_switch_id)),
      fenced_until_stop_of_run_id: UUID.string(Map.get(claim, :fenced_until_stop_of_run_id)),
      last_stop_proof: Map.get(claim, :last_stop_proof),
      lock_version: Map.get(claim, :lock_version) || 1
    }
  end

  @doc "Locks the claim row `FOR UPDATE`; `nil` when absent."
  @spec lock!(term(), term()) :: claim_view() | nil
  def lock!(instance_id, worktree_id) do
    from(c in "worktree_claims",
      where:
        c.instance_id == type(^UUID.cast!(instance_id), :binary_id) and
          c.worktree_id == type(^UUID.cast!(worktree_id), :binary_id),
      select: %{
        instance_id: c.instance_id,
        worktree_id: c.worktree_id,
        owner_run_id: c.owner_run_id,
        owner_fence: c.owner_fence,
        active_switch_id: c.active_switch_id,
        fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
        last_stop_proof: c.last_stop_proof,
        lock_version: c.lock_version
      },
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> view()
  end

  @doc "Locks the claim row, creating an unowned row first when none exists."
  @spec lock_or_create!(term(), term()) :: claim_view()
  def lock_or_create!(instance_id, worktree_id) do
    Repo.insert_all(
      "worktree_claims",
      [
        %{
          instance_id: UUID.dump(instance_id),
          worktree_id: UUID.dump(worktree_id),
          lock_version: 1
        }
      ],
      on_conflict: :nothing
    )

    case lock!(instance_id, worktree_id) do
      nil -> Repo.rollback(:worktree_not_found)
      claim -> claim
    end
  end

  @doc "True when the worktree currently has an owner or a stop-fenced run."
  @spec writer_active?(term(), term()) :: boolean()
  def writer_active?(nil, _worktree_id), do: false
  def writer_active?(_instance_id, nil), do: false

  def writer_active?(instance_id, worktree_id) do
    Repo.exists?(
      from(c in "worktree_claims",
        where:
          c.instance_id == type(^UUID.cast!(instance_id), :binary_id) and
            c.worktree_id == type(^UUID.cast!(worktree_id), :binary_id) and
            (not is_nil(c.owner_run_id) or not is_nil(c.fenced_until_stop_of_run_id))
      )
    )
  end

  @doc "True when any instance currently holds or stop-fences a claim on this worktree."
  @spec writer_active_any_instance?(term()) :: boolean()
  def writer_active_any_instance?(nil), do: false

  def writer_active_any_instance?(worktree_id) do
    Repo.exists?(
      from(c in "worktree_claims",
        where:
          c.worktree_id == type(^UUID.cast!(worktree_id), :binary_id) and
            (not is_nil(c.owner_run_id) or not is_nil(c.fenced_until_stop_of_run_id))
      )
    )
  end

  @doc "True when an Agent Switch holds the claim fenced."
  @spec switch_fenced?(term(), term()) :: boolean()
  def switch_fenced?(nil, _worktree_id), do: false
  def switch_fenced?(_instance_id, nil), do: false

  def switch_fenced?(instance_id, worktree_id) do
    Repo.exists?(
      from(c in "worktree_claims",
        where:
          c.instance_id == type(^UUID.cast!(instance_id), :binary_id) and
            c.worktree_id == type(^UUID.cast!(worktree_id), :binary_id) and
            (not is_nil(c.active_switch_id) or not is_nil(c.fenced_until_stop_of_run_id))
      )
    )
  end

  @doc """
  True while a `reserved` or `rolling_back` Snapshot Relay transfer covers this worktree.

  Reservations block writer admission and writer claims until explicitly settled, not
  merely until `expires_at`, so recovery and rollback stay fenced.
  """
  @spec reserved?(term(), term(), term()) :: boolean()
  def reserved?(instance_id, worktree_id, exclude_transfer_id \\ nil) do
    with {:ok, inst} <- UUID.cast(instance_id),
         {:ok, wt} <- UUID.cast(worktree_id) do
      query =
        from(t in "worktree_relay_transfers",
          where:
            t.state in ["reserved", "rolling_back"] and
              ((t.source_instance_id == type(^inst, :binary_id) and
                  t.source_worktree_id == type(^wt, :binary_id)) or
                 (t.target_instance_id == type(^inst, :binary_id) and
                    t.verified_target_worktree_id == type(^wt, :binary_id)))
        )

      query =
        case UUID.cast(exclude_transfer_id) do
          {:ok, transfer} -> where(query, [t], t.id != type(^transfer, :binary_id))
          :error -> query
        end

      Repo.exists?(query)
    else
      :error -> false
    end
  end

  @doc "Validates the OS Stop Proof receipt shape accepted by release and switch settlement."
  @spec valid_stop_proof?(term()) :: boolean()
  def valid_stop_proof?(%{"wait_stopped" => true, "os_mechanism" => mechanism} = proof) do
    mechanism in @stop_mechanisms and
      Enum.all?(@proof_text_fields, fn field ->
        present_or_nil?(Map.get(proof, field)) and present_or_nil?(Map.get(proof, Atom.to_string(field)))
      end)
  end

  def valid_stop_proof?(_proof), do: false

  # ---------------------------------------------------------------------------
  # Fence construction
  # ---------------------------------------------------------------------------

  @doc "Builds the six-field writer fence from explicit components, filling stable defaults."
  @spec fence(map()) :: map()
  def fence(%{} = fields) do
    run_id = Map.fetch!(fields, :run_id)

    %{
      "claim_id" => Map.fetch!(fields, :claim_id),
      "generation" => Map.fetch!(fields, :generation),
      "runtime_epoch" => Map.fetch!(fields, :runtime_epoch),
      "owner_session_id" => non_empty(Map.get(fields, :owner_session_id)) || "session-" <> run_id,
      "launch_id" => non_empty(Map.get(fields, :launch_id)) || "launch-" <> run_id,
      "receipt_id" => non_empty(Map.get(fields, :receipt_id)) || "rcpt-" <> run_id
    }
  end

  @doc "Canonical fence equality, including every incarnation field."
  @spec same_fence?(map() | nil, map() | nil) :: boolean()
  def same_fence?(left, right) do
    is_map(left) and is_map(right) and CanonicalJson.sha256(left) == CanonicalJson.sha256(right)
  end

  @doc "Validates the mandatory `(claim_id, generation, runtime_epoch)` fence triple."
  @spec valid_fence?(term(), term(), term()) :: boolean()
  def valid_fence?(claim_id, generation, runtime_epoch) do
    match?({:ok, _}, UUID.cast(claim_id)) and is_integer(generation) and generation >= 1 and
      is_integer(runtime_epoch) and runtime_epoch >= 0
  end

  # ---------------------------------------------------------------------------
  # Mutations
  # ---------------------------------------------------------------------------

  @doc """
  Acquires the writer lock for `run`, creating the claim row when absent.

  Returns `{:ok, %{acquired: boolean, replayed: boolean, state: "writer", outcome: ...,
  owner_run_id: run_id, claim_id: claim_id, lock_version: version}}`.
  """
  @spec acquire!(term(), Credential.t(), map(), keyword()) :: {:ok, map()} | {:error, atom()}
  def acquire!(worktree_id, credential, attrs, opts \\ [])

  def acquire!(worktree_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs, opts) do
    run_id = Params.get(attrs, :run_id)
    claim_id = Params.get(attrs, :claim_id)
    generation = Params.get(attrs, :generation)
    runtime_epoch = Params.get(attrs, :runtime_epoch)

    if valid_fence?(claim_id, generation, runtime_epoch) do
      result =
        Repo.transaction(fn ->
          Cutover.verify_not_draining!()
          worktree_bin = UUID.string(UUID.cast!(worktree_id))
          task_id = task_id_for_run(run_id)
          room_ids = lock_scope_for_worktree!(instance_id, worktree_bin, [task_id])
          task = fetch_task(task_id)
          worktree_bin = lock_worktree!(worktree_bin, instance_id)
          run = lock_run!(run_id, instance_id)
          lease = lock_lease!(run)
          verify_authority!(run, lease, task, worktree_bin, attrs, claim_id, generation, runtime_epoch, opts)
          claim = lock_or_create!(instance_id, worktree_bin)
          Fence.verify_instance_active!(credential)
          owner_fence = fence_for(run, attrs, claim_id, generation, runtime_epoch)

          receipt =
            cond do
              reserved?(instance_id, worktree_bin) ->
                Repo.rollback(:worktree_claimed)

              not is_nil(claim.active_switch_id) ->
                Repo.rollback(:switch_in_progress)

              is_nil(claim.owner_run_id) and is_nil(claim.fenced_until_stop_of_run_id) ->
                bind_owner!(claim, run.id, owner_fence)
                %{replayed: false, outcome: "updated", lock_version: claim.lock_version + 1}

              claim.owner_run_id == run.id and same_fence?(claim.owner_fence, owner_fence) ->
                %{replayed: true, outcome: "retained", lock_version: claim.lock_version}

              true ->
                Repo.rollback(:worktree_claimed)
            end

          room_ids = affected_rooms!(room_ids, not receipt.replayed)
          {Map.merge(receipt, %{acquired: true, state: "writer", owner_run_id: run.id, claim_id: claim_id}), room_ids}
        end)

      with {:ok, {receipt, room_ids}} <- result do
        Enum.each(room_ids, &Notify.room_state/1)
        {:ok, receipt}
      end
    else
      {:error, :invalid_fence}
    end
  end

  def acquire!(_worktree_id, _credential, _attrs, _opts), do: {:error, :unauthorized}

  @doc """
  Binds the full writer fence to `run_id` under an already-locked free claim.

  Used by run admission, which creates the run and its fence inside one transaction.
  """
  @spec bind_owner!(claim_view(), String.t(), map()) :: :ok
  def bind_owner!(claim, run_id, owner_fence) do
    {updated, _rows} =
      Repo.update_all(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^UUID.cast!(claim.instance_id), :binary_id) and
              c.worktree_id == type(^UUID.cast!(claim.worktree_id), :binary_id) and
              c.lock_version == ^claim.lock_version and is_nil(c.owner_run_id)
        ),
        set: [
          owner_run_id: UUID.dump(run_id),
          owner_fence: owner_fence,
          fenced_until_stop_of_run_id: nil,
          lock_version: claim.lock_version + 1,
          updated_at: Clock.now()
        ]
      )

    if updated == 1, do: :ok, else: Repo.rollback(:worktree_claimed)
  end

  @doc """
  Releases the writer lock only for the exact same-owner Stop Proof.

  A retained stop proof replays idempotently; a claim owned by another run, a
  stop-fenced claim, or an active Agent Switch fails closed.
  """
  @spec release!(term(), Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def release!(worktree_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    proof = Params.get(attrs, :stop_proof)

    if valid_stop_proof?(proof) do
      # Admission and release must take task locks in the same order, including
      # every pausing task in ascending id order before locking the worktree.
      fn ->
        run_id = Params.get(attrs, :run_id)
        worktree_bin = UUID.string(UUID.cast!(worktree_id))
        task_ids = pausing_task_ids(run_id) ++ [task_id_for_run(run_id)]
        room_ids = lock_scope_for_worktree!(instance_id, worktree_bin, task_ids)
        worktree_bin = lock_worktree!(worktree_bin, instance_id)
        run = lock_run!(run_id, instance_id)
        claim_id = Params.get(attrs, :claim_id, run.claim_id)
        generation = Params.get(attrs, :generation, run.generation)
        # A missing epoch must fail closed exactly like `acquire!/4`; defaulting to 0 would
        # silently match an epoch-0 claim instead of proving the caller's own incarnation.
        runtime_epoch = Params.get(attrs, :runtime_epoch)

        if not valid_fence?(claim_id, generation, runtime_epoch) do
          Repo.rollback(:invalid_fence)
        end

        claim = lock!(instance_id, worktree_bin)
        Fence.verify_instance_active!(credential)

        release_fence = run |> fence_for(attrs, claim_id, generation, runtime_epoch) |> put_proof_receipt(attrs, proof)
        proof = validate_release_proof!(proof, attrs, release_fence, run.id)

        # Both direct release and switch completion persist this shared authenticated
        # release representation so an exact replay matches idempotently across paths
        # without turning cleared `owner_fence` rows into bare-proof wildcards.
        release = authenticated_release(run.id, release_fence, proof)

        receipt =
          cond do
            is_nil(claim) ->
              Repo.rollback(:worktree_claim_not_owned)

            (same_fence?(claim.last_stop_proof, release) or
               verified_handoff_release?(worktree_bin, run.id, release)) and
                claim.owner_run_id != run.id and claim.fenced_until_stop_of_run_id != run.id ->
              %{released: true, replayed: true, run_id: run.id, lock_version: claim.lock_version}

            is_nil(claim.owner_run_id) and is_nil(claim.fenced_until_stop_of_run_id) ->
              Repo.rollback(:worktree_claim_not_owned)

            not is_nil(claim.active_switch_id) ->
              Repo.rollback(:switch_in_progress)

            claim.owner_run_id != run.id and claim.fenced_until_stop_of_run_id != run.id ->
              Repo.rollback(:worktree_claim_not_owned)

            not same_fence?(claim.owner_fence, release_fence) ->
              Repo.rollback(:ownership_lost)

            true ->
              release_columns(claim, [], last_stop_proof: release)
              clear_pausing_tasks!(run.id)
              %{released: true, replayed: false, run_id: run.id, lock_version: claim.lock_version + 1}
          end

        {receipt, affected_rooms!(room_ids, receipt.released and not receipt.replayed)}
      end
      |> Repo.transaction()
      |> case do
        {:ok, {receipt, room_ids}} ->
          Enum.each(room_ids, &Notify.room_state/1)
          {:ok, receipt}

        error ->
          error
      end
    else
      {:error, :unproven_stop}
    end
  end

  def release!(_worktree_id, _credential, _attrs), do: {:error, :unauthorized}

  defp affected_rooms!(room_ids, changed?) do
    if changed?, do: Enum.each(room_ids, &StateVersion.bump!/1)
    room_ids
  end

  @doc false
  @spec lock_scope_for_worktree!(term(), term(), [term()]) :: [String.t()]
  def lock_scope_for_worktree!(instance_id, worktree_id, extra_task_ids \\ []) do
    with {:ok, inst_uuid} <- UUID.cast(instance_id),
         {:ok, wt_uuid} <- UUID.cast(worktree_id) do
      bound_task_ids =
        Repo.all(
          from t in "tasks",
            where:
              t.host_instance_id == type(^inst_uuid, :binary_id) and
                t.worktree_id == type(^wt_uuid, :binary_id),
            select: t.id
        )
        |> Enum.map(&UUID.string/1)

      task_ids =
        (bound_task_ids ++ Enum.reject(extra_task_ids, &is_nil/1))
        |> Enum.map(&UUID.string/1)
        |> Enum.uniq()
        |> Enum.sort()

      if task_ids != [] do
        task_bins = Enum.map(task_ids, &UUID.dump!/1)

        Repo.all(
          from t in "tasks",
            where: t.id in ^task_bins,
            order_by: [asc: t.id],
            select: t.id,
            lock: "FOR UPDATE"
        )
      end

      room_ids =
        instance_id
        |> Query.room_ids_for_worktree(worktree_id)
        |> Enum.uniq()
        |> Enum.sort()

      if room_ids != [] do
        room_bins = Enum.map(room_ids, &UUID.dump!/1)

        Repo.all(
          from w in "workrooms",
            where: w.id in ^room_bins,
            order_by: [asc: w.id],
            select: w.id,
            lock: "FOR UPDATE"
        )
      end

      room_ids
    else
      _other -> []
    end
  end

  @doc "Fences the claim for an Agent Switch handoff and clears any pausing barrier later."
  @spec fence_for_switch!(claim_view(), String.t(), String.t()) :: :ok
  def fence_for_switch!(claim, switch_id, from_run_id) do
    Repo.update_all(
      from(c in "worktree_claims",
        where:
          c.instance_id == type(^UUID.cast!(claim.instance_id), :binary_id) and
            c.worktree_id == type(^UUID.cast!(claim.worktree_id), :binary_id)
      ),
      set: [
        active_switch_id: UUID.dump(switch_id),
        fenced_until_stop_of_run_id: UUID.dump(from_run_id),
        lock_version: claim.lock_version + 1,
        updated_at: Clock.now()
      ]
    )

    :ok
  end

  @doc """
  Clears the claim after a verified Stop Proof and releases every task pausing on that run.

  `active_switch_id` intentionally survives: an Agent Switch handoff still owns the
  fence until its completion receipt settles it through `clear_on_switch_complete!/4`.
  Persisting the canonical authenticated release envelope here ensures both the
  `stop_proven` pause seam and exact release replay recognize the verified stop
  immediately inside the same transaction.
  """
  @spec clear_on_stop_proof!(claim_view(), String.t(), map(), map()) :: :ok
  def clear_on_stop_proof!(claim, run_id, %{} = owner_fence, %{} = stop_proof) do
    release = authenticated_release(run_id, owner_fence, stop_proof)
    set = release_columns(claim, [], last_stop_proof: release)

    clear_pausing_tasks!(run_id)

    if set == 1, do: :ok, else: Repo.rollback(:worktree_claim_not_found)
  end

  def clear_on_stop_proof!(_claim, _run_id, _owner_fence, _stop_proof), do: Repo.rollback(:ownership_lost)

  @doc """
  Builds the canonical authenticated release envelope persisted in
  `worktree_claims.last_stop_proof` by both direct `release!/3` and Agent Switch
  completion.

  `stop_proof` is normalized to the canonical wire stop-proof projection so a
  direct daemon `worktree-claims/release` replay matches a claim released through
  switch completion with the exact same `(run_id, owner_fence, wire stop_proof)`
  while rejecting any mismatched fence or proof field.
  """
  @spec authenticated_release(String.t(), map(), map()) :: map()
  def authenticated_release(run_id, %{} = owner_fence, %{} = stop_proof) when is_binary(run_id) do
    %{
      "run_id" => run_id,
      "fence" => owner_fence,
      "stop_proof" => canonical_wire_stop_proof(stop_proof, owner_fence)
    }
  end

  @doc "Clears the claim once an Agent Switch completion receipt settles its fence."
  @spec clear_on_switch_complete!(claim_view(), String.t(), map(), map()) :: :ok
  def clear_on_switch_complete!(claim, run_id, %{} = owner_fence, %{} = stop_proof) do
    release = authenticated_release(run_id, owner_fence, stop_proof)
    set = release_columns(claim, [active_switch_id: nil], last_stop_proof: release)
    clear_pausing_tasks!(run_id)
    if set == 1, do: :ok, else: Repo.rollback(:worktree_claim_not_found)
  end

  def clear_on_switch_complete!(_claim, _run_id, _owner_fence, _stop_proof), do: Repo.rollback(:ownership_lost)

  @doc """
  Returns the physical run ID that still requires a verified OS Stop Proof before
  pause/takeover can consider the worktree stopped, or `nil` when the authoritative
  `worktree_claims` row already proves no unreleased/fenced physical writer remains.

  Must run inside the caller's transaction after locking the canonical
  `task -> room` scope (`lock_worktree_scope: true`). Locks `worktrees` and
  `worktree_claims` in canonical `task -> room -> worktree -> claim` order.
  """
  @spec pausing_run_id_for_worktree!(term(), term(), [String.t()]) :: String.t() | nil
  def pausing_run_id_for_worktree!(_instance_id, nil, [first | _]), do: first
  def pausing_run_id_for_worktree!(_instance_id, nil, []), do: nil
  def pausing_run_id_for_worktree!(nil, _worktree_id, [first | _]), do: first
  def pausing_run_id_for_worktree!(nil, _worktree_id, []), do: nil

  def pausing_run_id_for_worktree!(instance_id, worktree_id, active_writer_run_ids) do
    case lock_worktree_if_present(worktree_id, instance_id) do
      nil ->
        List.first(active_writer_run_ids)

      worktree_bin ->
        claim = lock!(instance_id, worktree_bin)

        cond do
          is_nil(claim) ->
            List.first(active_writer_run_ids)

          is_binary(claim.owner_run_id) ->
            claim.owner_run_id

          is_binary(claim.fenced_until_stop_of_run_id) ->
            claim.fenced_until_stop_of_run_id

          true ->
            Enum.find(active_writer_run_ids, fn run_id ->
              not verified_stop_for_run?(claim.last_stop_proof, run_id)
            end)
        end
    end
  end

  defp pausing_task_ids(nil), do: []

  defp pausing_task_ids(run_id) do
    case UUID.cast(run_id) do
      {:ok, run_uuid} ->
        Repo.all(
          from t in "tasks",
            where: t.pausing_until_stop_of_run_id == type(^run_uuid, :binary_id),
            select: t.id
        )
        |> Enum.map(&UUID.string/1)

      :error ->
        []
    end
  end

  @doc "Clears `tasks.pausing_until_stop_of_run_id` for every task waiting on `run_id`."
  @spec clear_pausing_tasks!(String.t()) :: :ok
  def clear_pausing_tasks!(run_id) do
    Repo.update_all(
      from(t in "tasks", where: t.pausing_until_stop_of_run_id == type(^UUID.cast!(run_id), :binary_id)),
      set: [pausing_until_stop_of_run_id: nil, updated_at: Clock.now()]
    )

    :ok
  end

  # ---------------------------------------------------------------------------
  # Internals
  # ---------------------------------------------------------------------------

  # Shared claim-clearing write: every release path nulls the owner and increments the
  # version in one statement, and only the switch/stop variants add their own columns.
  defp release_columns(claim, extra_set, extra_keys) do
    set =
      [
        owner_run_id: nil,
        owner_fence: nil,
        fenced_until_stop_of_run_id: nil,
        lock_version: claim.lock_version + 1,
        updated_at: Clock.now()
      ] ++ extra_set ++ extra_keys

    from(c in "worktree_claims",
      where:
        c.instance_id == type(^UUID.cast!(claim.instance_id), :binary_id) and
          c.worktree_id == type(^UUID.cast!(claim.worktree_id), :binary_id)
    )
    |> Repo.update_all(set: set)
    |> elem(0)
  end

  defp task_id_for_run(run_id) do
    case UUID.cast(run_id) do
      {:ok, run_uuid} ->
        Repo.one(
          from r in "runs",
            join: req in "execution_requests",
            on: req.id == r.execution_request_id,
            left_join: wr in "workrooms",
            on: wr.id == req.workroom_id,
            where: r.id == type(^run_uuid, :binary_id),
            select: coalesce(req.task_id, wr.task_id)
        )
        |> UUID.string()

      :error ->
        nil
    end
  end

  defp fetch_task(nil), do: nil

  defp fetch_task(task_id) do
    task_uuid = UUID.string(task_id)

    from(t in "tasks",
      where: t.id == type(^task_uuid, :binary_id),
      select: %{id: t.id, host_instance_id: t.host_instance_id, worktree_id: t.worktree_id}
    )
    |> Repo.one()
    |> case do
      nil ->
        nil

      task ->
        %{
          id: UUID.string(task.id),
          host_instance_id: UUID.string(task.host_instance_id),
          worktree_id: UUID.string(task.worktree_id)
        }
    end
  end

  defp lock_worktree!(worktree_id, instance_id) do
    case lock_worktree_if_present(worktree_id, instance_id) do
      nil -> Repo.rollback(:worktree_not_found)
      id -> id
    end
  end

  defp lock_worktree_if_present(worktree_id, instance_id) do
    with {:ok, worktree_uuid} <- UUID.cast(worktree_id),
         {:ok, instance_uuid} <- UUID.cast(instance_id),
         id when not is_nil(id) <-
           Repo.one(
             from(w in "worktrees",
               where: w.id == type(^worktree_uuid, :binary_id) and w.instance_id == type(^instance_uuid, :binary_id),
               select: w.id,
               lock: "FOR UPDATE"
             )
           ) do
      UUID.string(id)
    else
      _ -> nil
    end
  end

  defp lock_run!(run_id, instance_id) do
    run_uuid = UUID.cast!(run_id)

    run =
      Repo.one(
        from(r in "runs",
          where: r.id == type(^run_uuid, :binary_id),
          select: %{
            id: r.id,
            instance_id: r.instance_id,
            state: r.state,
            access_mode: r.access_mode,
            harness_session_id: r.harness_session_id,
            claim_id: r.claim_id,
            generation: r.generation
          },
          lock: "FOR UPDATE"
        )
      )

    cond do
      is_nil(run) -> Repo.rollback(:run_not_found)
      UUID.string(run.instance_id) != instance_id -> Repo.rollback(:unauthorized)
      true -> normalize_run(run)
    end
  end

  defp lock_lease!(run) do
    from(l in "leases",
      where: l.run_id == type(^run.id, :binary_id),
      select: %{claim_id: l.claim_id, runtime_epoch: l.runtime_epoch, expires_at: l.expires_at},
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> nil
      lease -> Map.update!(lease, :claim_id, &UUID.string/1)
    end
  end

  defp verify_authority!(run, lease, task, worktree_bin, attrs, claim_id, generation, runtime_epoch, opts) do
    attrs_session = non_empty(Params.get(attrs, :owner_session_id))
    run_session = non_empty(run.harness_session_id)

    cond do
      run.state not in @active_run_states ->
        Repo.rollback(:run_not_active)

      run.access_mode != "writer" ->
        Repo.rollback(:run_not_writer)

      is_nil(lease) ->
        Repo.rollback(:lease_expired)

      lease.claim_id != run.claim_id ->
        Repo.rollback(:worktree_claimed)

      not DateTime.after?(lease.expires_at, Clock.now()) ->
        Repo.rollback(:lease_expired)

      claim_id != run.claim_id ->
        Repo.rollback(:ownership_lost)

      generation != run.generation ->
        Repo.rollback(:ownership_lost)

      runtime_epoch != lease.runtime_epoch ->
        Repo.rollback(:ownership_lost)

      not task_binding_matches?(task, worktree_bin, run, Keyword.get(opts, :require_task_worktree, false)) ->
        Repo.rollback(:worktree_claim_conflict)

      not is_nil(run_session) and not is_nil(attrs_session) and run_session != attrs_session ->
        Repo.rollback(:worktree_claim_conflict)

      true ->
        bind_run_session!(run, run_session, attrs_session)
        :ok
    end
  end

  # A daemon writer claim must name the task's authoritative worktree. Internal callers
  # acting on a room without a bound task keep the physical-claim semantics.
  defp task_binding_matches?(nil, _worktree_bin, _run, true), do: false
  defp task_binding_matches?(nil, _worktree_bin, _run, false), do: true

  defp task_binding_matches?(task, worktree_bin, run, require_bound?) do
    cond do
      is_nil(task.worktree_id) -> not require_bound?
      task.worktree_id != UUID.string(worktree_bin) -> false
      is_nil(task.host_instance_id) -> true
      task.host_instance_id != run.instance_id -> false
      true -> true
    end
  end

  defp bind_run_session!(run, nil, attrs_session) when is_binary(attrs_session) do
    Repo.update_all(
      from(r in "runs", where: r.id == type(^run.id, :binary_id) and is_nil(r.harness_session_id)),
      set: [harness_session_id: attrs_session, updated_at: Clock.now()]
    )

    :ok
  end

  defp bind_run_session!(_run, _run_session, _attrs_session), do: :ok

  defp fence_for(run, attrs, claim_id, generation, runtime_epoch) do
    fence(%{
      run_id: run.id,
      claim_id: claim_id,
      generation: generation,
      runtime_epoch: runtime_epoch,
      owner_session_id: non_empty(Params.get(attrs, :owner_session_id)) || non_empty(run.harness_session_id),
      launch_id: non_empty(Params.get(attrs, :launch_id)),
      receipt_id: non_empty(Params.get(attrs, :receipt_id))
    })
  end

  defp canonical_wire_stop_proof(stop_proof, owner_fence) do
    stop_proof
    |> Map.take(@wire_stop_proof_keys)
    |> maybe_put_proof_field("launch_id", Map.get(owner_fence, "launch_id"))
    |> maybe_put_proof_field("receipt_id", Map.get(owner_fence, "receipt_id"))
    |> Enum.reject(fn {_k, v} -> is_nil(v) end)
    |> Map.new()
  end

  defp maybe_put_proof_field(proof, key, fallback) do
    case Map.get(proof, key) do
      v when is_binary(v) and v != "" -> proof
      _ -> Map.put(proof, key, fallback)
    end
  end

  defp verified_stop_for_run?(%{"run_id" => stopped_run_id, "fence" => %{} = fence, "stop_proof" => %{} = proof}, run_id) do
    stopped_run_id == run_id and valid_stop_proof?(proof) and
      valid_fence?(fence["claim_id"], fence["generation"], fence["runtime_epoch"])
  end

  defp verified_stop_for_run?(_last_stop_proof, _run_id), do: false

  # Reconciles an exact authenticated release replay against Control's durable
  # `agent_switch_handoffs` history when `last_stop_proof` was either written in
  # legacy bare format prior to envelope cutover or overwritten by a successor
  # writer. Never reads `last_stop_proof` as a bare-proof wildcard: requires a
  # settled handoff (`stop_proven`, `completed`, or `aborted`) on the same
  # `(worktree_id, from_run_id)` whose authoritative `(from_fence, stop_proof)`
  # builds the exact same canonical authenticated release envelope.
  defp verified_handoff_release?(worktree_id, run_id, release) do
    worktree_uuid = UUID.cast!(worktree_id)
    run_uuid = UUID.cast!(run_id)

    from(h in "agent_switch_handoffs",
      where:
        h.worktree_id == type(^worktree_uuid, :binary_id) and
          h.from_run_id == type(^run_uuid, :binary_id) and
          h.state in ["stop_proven", "completed", "aborted"] and
          not is_nil(h.from_fence) and not is_nil(h.stop_proof),
      select: %{from_fence: h.from_fence, stop_proof: h.stop_proof}
    )
    |> Repo.all()
    |> Enum.any?(fn %{from_fence: from_fence, stop_proof: stop_proof} ->
      is_map(from_fence) and is_map(stop_proof) and valid_stop_proof?(stop_proof) and
        valid_fence?(from_fence["claim_id"], from_fence["generation"], from_fence["runtime_epoch"]) and
        same_fence?(authenticated_release(run_id, from_fence, stop_proof), release)
    end)
  end

  defp validate_release_proof!(proof, attrs, fence, run_id) do
    Enum.reduce(@release_proof_fields, proof, fn field, proof ->
      key = Atom.to_string(field)
      expected = if field in [:run_id, :owner_run_id], do: run_id, else: Map.fetch!(fence, key)
      attr = Params.get(attrs, field)
      text_field? = field in @proof_text_fields

      attr_expected =
        cond do
          field == :run_id -> attr
          text_field? and attr in [nil, ""] -> attr
          true -> expected
        end

      # Optional text fields may be nil, but nil cannot override a value under the other spelling.
      proof_expected = if text_field? and is_nil(Params.get(proof, field)), do: nil, else: expected

      if not field_matches?(attrs, field, key, attr_expected) or
           not field_matches?(proof, field, key, proof_expected) do
        Repo.rollback(:ownership_lost)
      end

      # Persist one JSON member when both spellings agree; JSONB cannot retain duplicate keys.
      case :maps.take(field, proof) do
        {value, proof} -> Map.put(proof, key, value)
        :error -> proof
      end
    end)
  end

  defp field_matches?(map, field, key, expected) do
    Map.get(map, field, expected) === expected and Map.get(map, key, expected) === expected
  end

  # The HTTP release contract carries `receipt_id` only inside `stop_proof`, so the fence the
  # claim was written with can only be rebuilt from the submitted proof receipt: a proof that
  # names any other receipt is not the incarnation the owner fence binds and must fail closed.
  # (Substituting the *stored* receipt here let a matching launch_id clear a claim it never
  # proved, clearing the physical writer claim and the task pausing barrier.)
  defp put_proof_receipt(expected, attrs, proof) do
    proof_receipt = Params.get(proof, :receipt_id)

    if is_nil(non_empty(Params.get(attrs, :receipt_id))) and is_binary(proof_receipt) do
      Map.put(expected, "receipt_id", proof_receipt)
    else
      expected
    end
  end

  defp normalize_run(run) do
    %{
      run
      | id: UUID.string(run.id),
        instance_id: UUID.string(run.instance_id),
        claim_id: UUID.string(run.claim_id)
    }
  end

  defp present_or_nil?(nil), do: true
  defp present_or_nil?(value), do: is_binary(value) and value != ""

  defp non_empty(value) when is_binary(value) and value != "", do: value
  defp non_empty(_), do: nil
end
