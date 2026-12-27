defmodule SymmetryControl.Worktrees.WriterLock do
  @moduledoc """
  Sole owner of the physical writer lock (`worktree_claims`).

  At most one `:writer` Run holds a `(instance_id, worktree_id)` claim. Admission binds
  the daemon-minted `claim_id` into the claim in the admission transaction. Only a
  matching immutable same-Run stop fact (`StopProof` or verified `NoLaunchStop`) clears
  it; Forfeit clears administrative occupancy without fabricating WaitStopped evidence.
  An active Agent Switch keeps the row fenced until its own stop proof and completion.

  Every function except the read helpers (`fetch/2`, `view/1`, `reserved?/3`,
  `writer_active?/2`, `writer_active_any_instance?/1`, `switch_fenced?/2`,
  `valid_stop_proof?/1`, `fence/1`, `same_fence?/2`, `valid_fence?/1`,
  `pause_target!/3`) runs inside the caller's transaction or fenced `Repo.transaction/1`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Worktrees.RunStops

  @type claim_view :: %{
          instance_id: String.t(),
          worktree_id: String.t(),
          owner_run_id: String.t() | nil,
          owner_fence: map() | nil,
          active_switch_id: String.t() | nil,
          fenced_until_stop_of_run_id: String.t() | nil,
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

  Reservations block writer admission until explicitly settled, not merely until
  `expires_at`, so recovery and rollback stay fenced.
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

  @doc "Validates the exact four-field OS Stop Proof accepted by release and switch settlement."
  @spec valid_stop_proof?(term()) :: boolean()
  def valid_stop_proof?(proof), do: RunStops.valid_proof?(proof)

  # ---------------------------------------------------------------------------
  # Claim fence (the wire carries only claim_id)
  # ---------------------------------------------------------------------------

  @doc "Builds the slim immutable claim fence stored on worktree_claims and switch handoffs."
  @spec fence(String.t() | map()) :: map()
  def fence(claim_id) when is_binary(claim_id), do: %{"claim_id" => claim_id}
  def fence(%{} = fields), do: %{"claim_id" => Params.get(fields, :claim_id)}

  @doc "Canonical claim fence equality."
  @spec same_fence?(map() | nil, map() | nil) :: boolean()
  def same_fence?(left, right) do
    is_map(left) and is_map(right) and CanonicalJson.sha256(left) == CanonicalJson.sha256(right)
  end

  @doc "Validates a claim identity UUID."
  @spec valid_fence?(term()) :: boolean()
  def valid_fence?(claim_id), do: match?({:ok, _}, UUID.cast(claim_id))

  # ---------------------------------------------------------------------------
  # Mutations
  # ---------------------------------------------------------------------------

  @doc """
  Binds the slim `claim_id` fence to `run_id` under an already-locked free claim.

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
  Releases the writer lock only for the exact same-Run four-field StopProof.

  Exact replay returns the original ACK without touching a successor. Unknown/wrong
  claims fail `stop_proof_mismatch`; absent occupancy fails `worktree_claim_not_found`;
  another owner fails `worktree_claim_not_owned`; an active switch fails
  `switch_in_progress`; a different proof for an already-stopped Run fails
  `idempotency_conflict`.
  """
  @spec release!(term(), Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def release!(worktree_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    case RunStops.normalize_proof(Params.get(attrs, :stop_proof)) do
      {:ok, proof} ->
        run_id = proof["run_id"]
        claim_id = proof["claim_id"]
        worktree_bin = UUID.string(UUID.cast!(worktree_id))

        fn ->
          task_id =
            case task_id_for_run(run_id) do
              nil -> Repo.rollback(:stop_proof_mismatch)
              task -> task
            end

          room_ids = lock_scope_for_worktree!(instance_id, worktree_bin, [task_id])
          worktree_bin = lock_worktree!(worktree_bin, instance_id)
          run = lock_run!(run_id, instance_id)
          Fence.verify_instance_active!(credential)

          if run.claim_id != claim_id do
            Repo.rollback(:stop_proof_mismatch)
          end

          if is_binary(run.admission_worktree_id) and run.admission_worktree_id != worktree_bin do
            Repo.rollback(:stop_proof_mismatch)
          end

          claim = lock!(instance_id, worktree_bin)

          {receipt, changed_room_ids} =
            case RunStops.match_stop(worktree_bin, run.id, claim_id, proof) do
              {:replay, lock_version} ->
                {%{released: true, replayed: true, run_id: run.id, lock_version: lock_version}, []}

              :conflict ->
                Repo.rollback(:idempotency_conflict)

              :none ->
                cond do
                  is_nil(claim) ->
                    Repo.rollback(:worktree_claim_not_found)

                  not is_nil(claim.active_switch_id) ->
                    Repo.rollback(:switch_in_progress)

                  is_nil(claim.owner_run_id) and is_nil(claim.fenced_until_stop_of_run_id) ->
                    Repo.rollback(:worktree_claim_not_found)

                  not owner_matches?(claim, run.id) ->
                    Repo.rollback(:worktree_claim_not_owned)

                  not same_fence?(claim.owner_fence, fence(claim_id)) ->
                    Repo.rollback(:ownership_lost)

                  true ->
                    lock_version = claim.lock_version + 1
                    RunStops.insert_stop!(worktree_bin, run.id, claim_id, proof, lock_version)
                    clear_claim!(claim, [])

                    {%{released: true, replayed: false, run_id: run.id, lock_version: lock_version},
                     affected_rooms!(room_ids, true)}
                end
            end

          {receipt, changed_room_ids}
        end
        |> run_transaction()
      :error ->
        {:error, :unproven_stop}
    end
  end

  def release!(_worktree_id, _credential, _attrs), do: {:error, :unauthorized}

  @doc """
  Records a verified never-started attempt's separate immutable `NoLaunchStop` fact
  and clears only matching occupancy. Never writes `run_stops` or satisfies switch I4.
  """
  @spec no_launch_stop!(term(), Credential.t(), map()) :: {:ok, map()} | {:error, atom()}
  def no_launch_stop!(worktree_id, credential, attrs)

  def no_launch_stop!(worktree_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    run_id = Params.get(attrs, :run_id)
    claim_id = Params.get(attrs, :claim_id)
    local_worktree_id = Params.get(attrs, :local_worktree_id)
    worktree_bin = UUID.string(UUID.cast!(worktree_id))

    with {:ok, run_uuid} <- UUID.cast(run_id),
         {:ok, claim_uuid} <- UUID.cast(claim_id),
         true <- is_binary(local_worktree_id) and local_worktree_id != "" do
      preview =
        Repo.one(
          from(r in "runs",
            where: r.id == type(^run_uuid, :binary_id) and r.claim_id == type(^claim_uuid, :binary_id),
            select: %{id: r.id, instance_id: r.instance_id}
          )
        )

      cond do
        is_nil(preview) or UUID.string(preview.instance_id) != instance_id ->
          {:error, :stop_proof_mismatch}

        true ->
          fn ->
            task_binding = task_binding_for_run(run_id)
            task_id = task_binding && task_binding.task_id

            if is_nil(task_binding) or task_binding.host_instance_id != instance_id or
                 task_binding.worktree_id != worktree_bin do
              Repo.rollback(:host_instance_mismatch)
            end

            room_ids = lock_scope_for_worktree!(instance_id, worktree_bin, [task_id])
            worktree_bin = lock_worktree!(worktree_bin, instance_id)
            run = lock_run!(run_id, instance_id)
            Fence.verify_instance_active!(credential)

            if run.access_mode != "writer" do
              Repo.rollback(:run_not_writer)
            end

            if run.claim_id != claim_id do
              Repo.rollback(:stop_proof_mismatch)
            end

            if run.admission_worktree_id != worktree_bin or
                 run.admission_local_worktree_id != local_worktree_id do
              Repo.rollback(:stop_proof_mismatch)
            end

            if RunStops.stopped?(run.id) do
              Repo.rollback(:unproven_stop)
            end

            claim = lock!(instance_id, worktree_bin)

            if claim && not is_nil(claim.active_switch_id) do
              Repo.rollback(:switch_in_progress)
            end

            existing = RunStops.no_launch_stop(run.id)

            cond do
              not is_nil(existing) ->
                if existing.claim_id == claim_id and existing.worktree_id == worktree_bin and
                     existing.instance_id == instance_id and existing.local_worktree_id == local_worktree_id do
                  {%{released: true, replayed: true, run_id: run.id, lock_version: existing.ack_lock_version}, []}
                else
                  Repo.rollback(:stop_proof_mismatch)
                end

              not never_started?(run) ->
                Repo.rollback(:unproven_stop)

              true ->
                {lock_version, cleared?} = clear_no_launch_claim!(claim, run.id, claim_id)

                RunStops.insert_no_launch_stop!(%{
                  run_id: run.id,
                  claim_id: claim_id,
                  instance_id: instance_id,
                  worktree_id: worktree_bin,
                  local_worktree_id: local_worktree_id,
                  ack_lock_version: lock_version
                })

                rooms = if cleared?, do: affected_rooms!(room_ids, true), else: []
                {%{released: true, replayed: false, run_id: run.id, lock_version: lock_version}, rooms}
            end
          end
          |> run_transaction()
      end
    else
      _other -> {:error, :stop_proof_mismatch}
    end
  end

  def no_launch_stop!(_worktree_id, _credential, _attrs), do: {:error, :unauthorized}

  defp clear_no_launch_claim!(nil, _run_id, _claim_id), do: {1, false}

  defp clear_no_launch_claim!(claim, run_id, claim_id) do
    cond do
      not is_nil(claim.active_switch_id) ->
        Repo.rollback(:switch_in_progress)

      owner_matches?(claim, run_id) ->
        if not same_fence?(claim.owner_fence, fence(claim_id)), do: Repo.rollback(:stop_proof_mismatch)
        lock_version = claim.lock_version + 1
        clear_claim!(claim, [])
        {lock_version, true}

      is_nil(claim.owner_run_id) and is_nil(claim.fenced_until_stop_of_run_id) ->
        {claim.lock_version, false}

      true ->
        Repo.rollback(:worktree_claim_not_owned)
    end
  end

  @doc """
  Reports whether Control has verified that this admitted writer attempt never
  launched its OS process tree. A deterministic prelaunch End proves the daemon
  settled before launch; an expired Run with no turn evidence proves no Start
  or turn was ever recorded before Control ended it. Claimed or failed Runs
  without one of these terminal facts are unproven (GDD writers do not use
  StartTurn, so absence of turn rows alone is insufficient).
  """
  def never_started?(run) do
    prelaunch_id =
      "prelaunch-" <>
        binary_part(:sha256 |> :crypto.hash(run.id) |> Base.encode16(case: :lower), 0, 32)

    prelaunch_terminal? =
      run.state == "failed" and run.terminal_transition_id == prelaunch_id and is_nil(run.last_turn_id)

    expired_terminal? =
      run.state == "failed" and run.terminal_transition_id == "expire-" <> run.id and
        is_nil(run.subject_commit_oid) and
        not Repo.exists?(
          from(i in "gdd_stage_intents",
            where: i.admitted_run_id == type(^run.id, :binary_id)
          )
        )

    no_turn_receipt? =
      not Repo.exists?(
        from(t in "turn_receipts", where: t.run_id == type(^run.id, :binary_id))
      )

    no_turn_evidence? =
      no_turn_receipt? and is_nil(run.active_turn_id) and is_nil(run.last_turn_id) and
        is_nil(run.start_turn_receipt)

    prelaunch_terminal? or (expired_terminal? and no_turn_evidence?)
  end

  defp run_transaction(fun) do
    fun
    |> Repo.transaction()
    |> case do
      {:ok, {receipt, room_ids}} ->
        Enum.each(room_ids, &Notify.room_state/1)
        {:ok, receipt}

      error ->
        error
    end
  end

  @doc false
  @spec lock_scope_for_worktree!(term(), term(), [term()]) :: [String.t()]
  def lock_scope_for_worktree!(instance_id, worktree_id, extra_task_ids \\ []) do
    with {:ok, inst_uuid} <- UUID.cast(instance_id),
         {:ok, wt_uuid} <- UUID.cast(worktree_id) do
      bound_task_ids =
        from(t in "tasks",
          where:
            t.host_instance_id == type(^inst_uuid, :binary_id) and
              t.worktree_id == type(^wt_uuid, :binary_id),
          select: t.id
        )
        |> Repo.all()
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

  @doc "Fences the claim for an Agent Switch handoff."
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

  @doc "Clears physical ownership after stop proof; the active switch fence stays in place."
  def clear_on_stop_proof!(claim), do: clear_claim!(claim, [])

  @doc "Clears the remaining switch fence after completion."
  def clear_on_switch_complete!(claim), do: clear_claim!(claim, active_switch_id: nil)

  @doc """
  Returns the `(run_id, claim_id)` physical target selected by the locked writer claim,
  or a run-only target when a writer has no persisted physical binding.
  """
  @spec pause_target!(term(), term(), [String.t()]) :: {String.t() | nil, String.t() | nil}
  def pause_target!(instance_id, worktree_id, active_writer_run_ids) do
    with worktree when not is_nil(worktree) <- lock_worktree_if_present(worktree_id, instance_id),
         claim when not is_nil(claim) <- lock!(instance_id, worktree) do
      case claim.owner_run_id || claim.fenced_until_stop_of_run_id do
        nil ->
          {Enum.find(active_writer_run_ids, &(not RunStops.stopped_on_worktree?(&1, worktree))), nil}

        run_id ->
          case claim.owner_fence do
            %{"claim_id" => claim_id} when is_binary(claim_id) and claim_id != "" -> {run_id, claim_id}
            _ -> Repo.rollback(:ownership_lost)
          end
      end
    else
      nil -> {List.first(active_writer_run_ids), nil}
    end
  end

  # ---------------------------------------------------------------------------
  # Internals
  # ---------------------------------------------------------------------------

  defp owner_matches?(claim, run_id) do
    run_string = UUID.string(run_id)

    claim.owner_run_id == run_string or
      (is_nil(claim.owner_run_id) and claim.fenced_until_stop_of_run_id == run_string)
  end

  defp affected_rooms!(room_ids, changed?) do
    if changed?, do: Enum.each(room_ids, &StateVersion.bump!/1)
    room_ids
  end

  defp clear_claim!(claim, extra_set) do
    set =
      [
        owner_run_id: nil,
        owner_fence: nil,
        fenced_until_stop_of_run_id: nil,
        lock_version: claim.lock_version + 1,
        updated_at: Clock.now()
      ] ++ extra_set

    {count, _} =
      Repo.update_all(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^claim.instance_id, :binary_id) and
              c.worktree_id == type(^claim.worktree_id, :binary_id)
        ),
        set: set
      )

    if count == 1, do: :ok, else: Repo.rollback(:worktree_claim_not_found)
  end

  defp task_id_for_run(run_id) do
    case task_binding_for_run(run_id) do
      nil -> nil
      binding -> binding.task_id
    end
  end

  defp task_binding_for_run(run_id) do
    case UUID.cast(run_id) do
      {:ok, run_uuid} ->
        from(r in "runs",
          join: req in "execution_requests",
          on: req.id == r.execution_request_id,
          left_join: wr in "workrooms",
          on: wr.id == req.workroom_id,
          left_join: t in "tasks",
          on: t.id == coalesce(req.task_id, wr.task_id),
          where: r.id == type(^run_uuid, :binary_id),
          select: %{
            task_id: t.id,
            host_instance_id: t.host_instance_id,
            worktree_id: t.worktree_id
          }
        )
        |> Repo.one()
        |> case do
          nil ->
            nil

          row ->
            %{
              task_id: UUID.string(row.task_id),
              host_instance_id: UUID.string(row.host_instance_id),
              worktree_id: UUID.string(row.worktree_id)
            }
        end

      :error ->
        nil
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
            execution_request_id: r.execution_request_id,
            state: r.state,
            access_mode: r.access_mode,
            harness_session_id: r.harness_session_id,
            claim_id: r.claim_id,
            generation: r.generation,
            admission_worktree_id: r.admission_worktree_id,
            admission_local_worktree_id: r.admission_local_worktree_id,
            active_turn_id: r.active_turn_id,
            last_turn_id: r.last_turn_id,
            start_turn_receipt: r.start_turn_receipt,
            subject_commit_oid: r.subject_commit_oid,
            terminal_transition_id: r.terminal_transition_id
          },
          lock: "FOR UPDATE"
        )
      )

    cond do
      is_nil(run) -> Repo.rollback(:stop_proof_mismatch)
      UUID.string(run.instance_id) != instance_id -> Repo.rollback(:unauthorized)
      true -> normalize_run(run)
    end
  end

  defp normalize_run(run) do
    %{
      run
      | id: UUID.string(run.id),
        instance_id: UUID.string(run.instance_id),
        execution_request_id: UUID.string(run.execution_request_id),
        claim_id: UUID.string(run.claim_id),
        admission_worktree_id: UUID.string(run.admission_worktree_id)
    }
  end
end
