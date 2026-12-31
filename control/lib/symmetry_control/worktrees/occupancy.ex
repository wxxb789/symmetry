defmodule SymmetryControl.Worktrees.Occupancy do
  @moduledoc """
  Sole owner of physical writer occupancy: the Writer Lock (`worktree_claims`) and the
  immutable stop facts that release it.

  At most one `:writer` Run holds a `(instance_id, worktree_id)` claim. Admission takes a
  free claim (`lock_free!/2`) and binds the daemon-minted `claim_id` (`bind!/3`) in its
  own transaction. Occupancy ends only through a release cause, and every cause stays
  distinct (ADR 0005 D3 and the NoLaunchStop clarification):

  | Cause | Function | Fact recorded | Claim effect |
  | --- | --- | --- | --- |
  | `:wait_stopped` | `release/1` | OS Stop Proof | clears the same Run's ownership |
  | `:no_launch` | `release/1` | NoLaunchStop | clears matching, unfenced ownership |
  | `:switch_stop` | `release!/1` | OS Stop Proof | clears ownership, keeps the switch fence |
  | `:switch_complete` | `release!/1` | none | clears the switch fence |
  | `:admin_stop` | `release!/1` | administrative stop (writers without a Stop Proof) | clears fields naming the Run or its switches |

  Only the two Stop Proof causes are OS evidence. NoLaunchStop and the administrative
  stop never write `run_stops` and never satisfy switch I4.

  Claim rows are written only here. `Execution.Fence` touches them twice: the lock-free
  stream preview check (`verify_stream!/3`) and the forfeiture batch locks
  of `lock_instance_scope!/2`, which keeps that lock order in one place.

  Every claim update is a compare-and-swap on `lock_version` under the caller's row lock;
  a lost swap rolls back with `ownership_lost`.

  `release/1`, the `holds?/3` predicate and the reads (`owner/2`, `stop_facts/1`, `claim_intact?/1`, `held_claims/1`,
  `admin_stops/1`, `reserved?/3`, `switch_fenced?/2`) stand alone. Every other function
  runs inside the caller's transaction. Derived occupancy reads over the SQL views live in
  `SymmetryControl.Predicates`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.RunEnd
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Worktrees.Occupancy.StopFacts
  alias SymmetryControl.Worktrees.StopProof

  @owner_fields [:owner_run_id, :owner_fence, :fenced_until_stop_of_run_id]

  @type claim_view :: %{
          instance_id: String.t(),
          worktree_id: String.t(),
          owner_run_id: String.t() | nil,
          owner_fence: map() | nil,
          active_switch_id: String.t() | nil,
          fenced_until_stop_of_run_id: String.t() | nil,
          lock_version: integer()
        }

  @typedoc "`wait_stopped?` is OS evidence; `no_launch` is not."
  @type stop_facts :: %{wait_stopped?: boolean(), no_launch: map() | nil}

  @typedoc "Causes authenticated by the owning instance; `worktree_id` is the registered row."
  @type daemon_cause ::
          {:wait_stopped, %{credential: Credential.t(), worktree_id: String.t(), stop_proof: term()}}
          | {:no_launch,
             %{
               credential: Credential.t(),
               worktree_id: String.t(),
               run_id: term(),
               claim_id: term(),
               local_worktree_id: term()
             }}

  @typedoc "Causes settled inside a caller's transaction. `claim` is the caller's locked view."
  @type transaction_cause ::
          {:switch_stop,
           %{claim: claim_view() | nil, switch_id: String.t(), run_id: String.t(), from_fence: map(), proof: map()}}
          | {:switch_complete, %{claim: claim_view() | nil, switch_id: String.t()}}
          | {:admin_stop,
             %{
               instance_id: String.t(),
               revoke_epoch: non_neg_integer(),
               run: map(),
               switch_ids: [String.t()],
               recorded_at: DateTime.t()
             }}

  @type receipt :: %{released: true, replayed: boolean(), run_id: String.t(), lock_version: integer()}

  # ---------------------------------------------------------------------------
  # Reads
  # ---------------------------------------------------------------------------

  @doc "The claim on one worktree; `nil` when no claim row exists or an id is malformed."
  @spec owner(term(), term()) :: claim_view() | nil
  def owner(instance_id, worktree_id) do
    with {:ok, instance_uuid} <- UUID.cast(instance_id),
         {:ok, worktree_uuid} <- UUID.cast(worktree_id) do
      instance_uuid |> claim_query(worktree_uuid) |> Repo.one() |> view()
    else
      :error -> nil
    end
  end

  @doc "The daemon-reported stop facts of a Run."
  @spec stop_facts(String.t()) :: stop_facts()
  def stop_facts(run_id) do
    %{
      wait_stopped?: StopFacts.wait_stopped?(run_id),
      no_launch: StopFacts.no_launch(run_id)
    }
  end

  @doc "True when a claim view names the Run, as owner or stop fence, under its `claim_id`."
  @spec holds?(claim_view(), String.t(), String.t()) :: boolean()
  def holds?(claim, run_id, claim_id), do: held_or_fenced_by?(claim, run_id) and bound_fence?(claim, claim_id)

  @doc """
  False when an admitted writer lost the claim it was bound to or a switch fences it. A
  reader, or a Run with no admitted worktree, was bound to no claim and has none to lose:
  `true`.
  """
  @spec claim_intact?(map()) :: boolean()
  def claim_intact?(%{access_mode: "readonly"}), do: true
  def claim_intact?(%{admission_worktree_id: nil}), do: true

  def claim_intact?(run) do
    claim = owner(run.instance_id, run.admission_worktree_id)

    not is_nil(claim) and claim.owner_run_id == run.id and bound_fence?(claim, run.claim_id) and
      is_nil(claim.active_switch_id)
  end

  @doc "Claims of an instance that still name an owner, a stop fence or a switch, in worktree order."
  @spec held_claims(term()) :: [claim_view()]
  def held_claims(instance_id) do
    from(c in claims(),
      where:
        c.instance_id == type(^instance_id, :binary_id) and
          (not is_nil(c.owner_run_id) or not is_nil(c.fenced_until_stop_of_run_id) or
             not is_nil(c.active_switch_id)),
      order_by: [asc: c.worktree_id]
    )
    |> Repo.all()
    |> Enum.map(&view/1)
  end

  @doc "Administrative stops recorded for an instance, in Run order."
  @spec admin_stops(term()) :: [map()]
  defdelegate admin_stops(instance_id), to: StopFacts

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

  # ---------------------------------------------------------------------------
  # Locks and acquisition
  # ---------------------------------------------------------------------------

  @doc "Locks the claim row `FOR UPDATE`; `nil` when absent."
  @spec lock!(term(), term()) :: claim_view() | nil
  def lock!(instance_id, worktree_id) do
    instance_id
    |> UUID.cast!()
    |> claim_query(UUID.cast!(worktree_id))
    |> lock("FOR UPDATE")
    |> Repo.one()
    |> view()
  end

  @doc """
  Locks a claim that a new writer may take, creating the unowned row first when none
  exists. A switch fence, stop fence, owner or relay reservation refuses.
  """
  @spec lock_free!(term(), term()) :: claim_view()
  def lock_free!(instance_id, worktree_id) do
    Repo.insert_all(
      "worktree_claims",
      [%{instance_id: UUID.dump(instance_id), worktree_id: UUID.dump(worktree_id), lock_version: 1}],
      on_conflict: :nothing
    )

    claim = lock!(instance_id, worktree_id) || Repo.rollback(:worktree_not_found)

    cond do
      not is_nil(claim.active_switch_id) -> Repo.rollback(:switch_in_progress)
      not is_nil(claim.fenced_until_stop_of_run_id) -> Repo.rollback(:worktree_claimed)
      not is_nil(claim.owner_run_id) -> Repo.rollback(:worktree_claimed)
      reserved?(instance_id, worktree_id) -> Repo.rollback(:worktree_claimed)
      true -> claim
    end
  end

  @doc """
  Locks the claim and requires `run` to hold it: no active switch, no stop fence, and
  the owner and `claim_id` fence both naming the Run.
  """
  @spec require_holder!(term(), term(), map()) :: :ok
  def require_holder!(instance_id, worktree_id, run) do
    claim = lock!(instance_id, worktree_id)

    cond do
      is_nil(claim) -> Repo.rollback(:worktree_claim_not_owned)
      not is_nil(claim.active_switch_id) -> Repo.rollback(:switch_in_progress)
      not is_nil(claim.fenced_until_stop_of_run_id) -> Repo.rollback(:worktree_claim_not_owned)
      claim.owner_run_id != run.id -> Repo.rollback(:worktree_claim_not_owned)
      not bound_fence?(claim, run.claim_id) -> Repo.rollback(:ownership_lost)
      true -> :ok
    end
  end

  @doc """
  Locks the claim, if any, and refuses with `worktree_claimed` when it names an owner,
  a stop fence or a switch. Unlike `lock_free!/2` it creates no row and ignores relay
  reservations: Snapshot Relay judges those itself.
  """
  @spec require_unheld!(term(), term()) :: :ok
  def require_unheld!(instance_id, worktree_id) do
    claim = lock!(instance_id, worktree_id)

    if claim && (claim.active_switch_id || not unowned?(claim)), do: Repo.rollback(:worktree_claimed)
    :ok
  end

  @doc """
  Locks the registered `worktrees` row of an instance `FOR UPDATE`. That row serializes
  claim changes, including against the first insert of an absent claim row.
  """
  @spec lock_worktree!(term(), term()) :: %{id: binary(), local_worktree_id: String.t()}
  def lock_worktree!(instance_id, worktree_id) do
    Repo.one(
      from(w in "worktrees",
        where:
          w.id == type(^UUID.cast!(worktree_id), :binary_id) and
            w.instance_id == type(^UUID.cast!(instance_id), :binary_id),
        select: %{id: w.id, local_worktree_id: w.local_worktree_id},
        lock: "FOR UPDATE"
      )
    ) || Repo.rollback(:worktree_not_found)
  end

  @doc "Binds the `claim_id` fence to `run_id` under a claim returned by `lock_free!/2`."
  @spec bind!(claim_view(), String.t(), String.t()) :: :ok
  def bind!(claim, run_id, claim_id) do
    {updated, _rows} =
      claim
      |> current_claim_query()
      |> where([c], is_nil(c.owner_run_id))
      |> Repo.update_all(
        set: [
          owner_run_id: UUID.dump(run_id),
          owner_fence: claim_fence(claim_id),
          fenced_until_stop_of_run_id: nil,
          lock_version: claim.lock_version + 1,
          updated_at: Clock.now()
        ]
      )

    if updated == 1, do: :ok, else: Repo.rollback(:worktree_claimed)
  end

  @doc "Fences the claim for an Agent Switch handoff."
  @spec fence_for_switch!(claim_view(), String.t(), String.t()) :: :ok
  def fence_for_switch!(claim, switch_id, from_run_id) do
    update_claim!(claim,
      active_switch_id: UUID.dump(switch_id),
      fenced_until_stop_of_run_id: UUID.dump(from_run_id)
    )
  end

  @doc """
  Locks every Task bound to the worktree (plus `extra_task_ids`), then the affected
  rooms, each in id order. Returns the room ids.
  """
  @spec lock_scope!(term(), term(), [term()]) :: [String.t()]
  def lock_scope!(instance_id, worktree_id, extra_task_ids \\ []) do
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

      Fence.lock_tasks!(task_ids)

      room_ids =
        instance_id
        |> Query.room_ids_for_worktree(worktree_id)
        |> Enum.uniq()
        |> Enum.sort()

      Fence.lock_rooms!(room_ids)

      room_ids
    else
      _other -> []
    end
  end

  # ---------------------------------------------------------------------------
  # Release: daemon causes (own transaction)
  # ---------------------------------------------------------------------------

  @doc """
  Releases occupancy for the owning instance's report that a Run stopped.

  Commits the stop fact and the claim update together, bumps the affected rooms and
  notifies them after commit. Exact replay returns the original ACK without touching a
  successor.

  `:wait_stopped` requires the exact four-field Stop Proof. An invalid proof fails
  `unproven_stop`; an unknown or wrong claim `stop_proof_mismatch`; absent occupancy
  `worktree_claim_not_found`; another owner `worktree_claim_not_owned`; an active switch
  `switch_in_progress`; a different proof for an already-stopped Run `idempotency_conflict`.

  `:no_launch` requires a writer Run that Control verifies never started and has no Stop
  Proof (`unproven_stop` otherwise), on the exact admitted worktree.
  """
  @spec release(daemon_cause()) :: {:ok, receipt()} | {:error, atom()}
  def release({:wait_stopped, %{credential: %Credential{kind: :instance_token} = credential} = cause}) do
    case StopProof.normalize(cause.stop_proof) do
      {:ok, proof} -> release_wait_stopped(credential, UUID.cast!(cause.worktree_id), proof)
      :error -> {:error, :unproven_stop}
    end
  end

  def release({:no_launch, %{credential: %Credential{kind: :instance_token} = credential} = cause}) do
    worktree_id = UUID.cast!(cause.worktree_id)

    with {:ok, run_uuid} <- UUID.cast(cause.run_id),
         {:ok, claim_uuid} <- UUID.cast(cause.claim_id),
         true <- is_binary(cause.local_worktree_id) and cause.local_worktree_id != "",
         true <- admitted_on_instance?(run_uuid, claim_uuid, credential.instance_id) do
      release_no_launch(credential, worktree_id, cause)
    else
      _other -> {:error, :stop_proof_mismatch}
    end
  end

  def release(_cause), do: {:error, :unauthorized}

  defp release_wait_stopped(credential, worktree_id, %{"run_id" => run_id, "claim_id" => claim_id} = proof) do
    transaction(fn ->
      binding = task_binding(run_id)
      task_id = (binding && binding.task_id) || Repo.rollback(:stop_proof_mismatch)

      check_run! = fn run ->
        if run.claim_id != claim_id, do: Repo.rollback(:stop_proof_mismatch)

        if is_binary(run.admission_worktree_id) and run.admission_worktree_id != worktree_id do
          Repo.rollback(:stop_proof_mismatch)
        end
      end

      settle_stop_report!(credential, worktree_id, run_id, task_id, check_run!, fn run, claim ->
        case StopFacts.match_wait_stopped(worktree_id, run.id, claim_id, proof) do
          {:replay, lock_version} ->
            {:replayed, lock_version}

          :conflict ->
            Repo.rollback(:idempotency_conflict)

          :none ->
            require_releasable!(claim, run.id, claim_id)
            lock_version = claim.lock_version + 1
            StopFacts.insert_wait_stopped!(worktree_id, run.id, claim_id, proof, lock_version)
            clear!(claim, @owner_fields)
            {:cleared, lock_version}
        end
      end)
    end)
  end

  defp release_no_launch(%Credential{instance_id: instance_id} = credential, worktree_id, cause) do
    %{run_id: run_id, claim_id: claim_id, local_worktree_id: local_worktree_id} = cause

    transaction(fn ->
      binding = task_binding(run_id)

      if is_nil(binding) or binding.host_instance_id != instance_id or binding.worktree_id != worktree_id do
        Repo.rollback(:host_instance_mismatch)
      end

      check_run! = fn run ->
        if run.access_mode != "writer", do: Repo.rollback(:run_not_writer)
        if run.claim_id != claim_id, do: Repo.rollback(:stop_proof_mismatch)

        if run.admission_worktree_id != worktree_id or run.admission_local_worktree_id != local_worktree_id do
          Repo.rollback(:stop_proof_mismatch)
        end
      end

      settle_stop_report!(credential, worktree_id, run_id, binding.task_id, check_run!, fn run, claim ->
        facts = stop_facts(run.id)

        if facts.wait_stopped?, do: Repo.rollback(:unproven_stop)
        if claim && claim.active_switch_id, do: Repo.rollback(:switch_in_progress)

        case facts.no_launch do
          nil ->
            if not RunEnd.never_started?(run), do: Repo.rollback(:unproven_stop)
            {outcome, lock_version} = clear_never_started!(claim, run.id, claim_id)

            StopFacts.insert_no_launch!(%{
              run_id: run.id,
              claim_id: claim_id,
              instance_id: instance_id,
              worktree_id: worktree_id,
              local_worktree_id: local_worktree_id,
              ack_lock_version: lock_version
            })

            {outcome, lock_version}

          %{claim_id: ^claim_id, worktree_id: ^worktree_id, instance_id: ^instance_id} = fact
          when fact.local_worktree_id == local_worktree_id ->
            {:replayed, fact.ack_lock_version}

          _other ->
            Repo.rollback(:stop_proof_mismatch)
        end
      end)
    end)
  end

  # The lock and refusal order shared by both daemon causes:
  # tasks -> rooms -> worktree -> run -> instance -> claim.
  # `decide!` returns `{:cleared | :recorded | :replayed, lock_version}`; only a cleared
  # claim changes what the rooms show.
  defp settle_stop_report!(credential, worktree_id, run_id, task_id, check_run!, decide!) do
    instance_id = credential.instance_id
    room_ids = lock_scope!(instance_id, worktree_id, [task_id])
    lock_worktree!(instance_id, worktree_id)
    run = Fence.lock_stop_run!(run_id, credential)
    check_run!.(run)

    {outcome, lock_version} = decide!.(run, lock!(instance_id, worktree_id))
    changed_room_ids = if outcome == :cleared, do: room_ids, else: []
    Enum.each(changed_room_ids, &StateVersion.bump!/1)

    receipt = %{released: true, replayed: outcome == :replayed, run_id: run.id, lock_version: lock_version}
    {receipt, changed_room_ids}
  end

  defp require_releasable!(claim, run_id, claim_id) do
    cond do
      is_nil(claim) -> Repo.rollback(:worktree_claim_not_found)
      not is_nil(claim.active_switch_id) -> Repo.rollback(:switch_in_progress)
      unowned?(claim) -> Repo.rollback(:worktree_claim_not_found)
      not held_or_fenced_by?(claim, run_id) -> Repo.rollback(:worktree_claim_not_owned)
      not fenced_with?(claim, claim_id) -> Repo.rollback(:ownership_lost)
      true -> :ok
    end
  end

  defp clear_never_started!(nil, _run_id, _claim_id), do: {:recorded, 1}

  defp clear_never_started!(claim, run_id, claim_id) do
    cond do
      held_or_fenced_by?(claim, run_id) ->
        if not fenced_with?(claim, claim_id), do: Repo.rollback(:stop_proof_mismatch)
        clear!(claim, @owner_fields)
        {:cleared, claim.lock_version + 1}

      unowned?(claim) ->
        {:recorded, claim.lock_version}

      true ->
        Repo.rollback(:worktree_claim_not_owned)
    end
  end

  # ---------------------------------------------------------------------------
  # Release: causes settled in the caller's transaction
  # ---------------------------------------------------------------------------

  @doc """
  Releases occupancy inside the caller's transaction.

  `:switch_stop` accepts the source Run's Stop Proof for the active switch (the caller
  holds `worktree -> claim` and has matched the proof to its handoff). `:switch_complete`
  removes the remaining switch fence. `:admin_stop` settles one forfeited Run whose
  chain and claims the caller locked through `Fence.lock_instance_scope!/2`; it returns
  the rooms to bump and the number of administrative stops written.
  """
  @spec release!(transaction_cause()) :: :ok | %{rooms: [String.t()], recorded: non_neg_integer()}
  def release!({:switch_stop, %{claim: claim, run_id: run_id, proof: proof} = cause}) do
    require_switch_source!(claim, cause)
    claim_id = proof["claim_id"]

    case StopFacts.match_wait_stopped(claim.worktree_id, run_id, claim_id, proof) do
      :none ->
        StopFacts.insert_wait_stopped!(claim.worktree_id, run_id, claim_id, proof, claim.lock_version + 1)
        clear!(claim, @owner_fields)

      _other ->
        Repo.rollback(:idempotency_conflict)
    end
  end

  def release!({:switch_complete, %{claim: claim, switch_id: switch_id}}) do
    cond do
      is_nil(claim) -> Repo.rollback(:worktree_claim_not_found)
      not is_nil(claim.owner_run_id) -> Repo.rollback(:replacement_owner_present)
      claim.active_switch_id != switch_id -> Repo.rollback(:switch_fence_lost)
      true -> clear!(claim, [:active_switch_id | @owner_fields])
    end
  end

  def release!({:admin_stop, %{instance_id: instance_id, run: run, switch_ids: switch_ids} = cause}) do
    claims = claims_naming(instance_id, run.id, switch_ids)

    Enum.each(claims, fn claim ->
      owner_fields = if claim.owner_run_id == run.id, do: [:owner_run_id, :owner_fence], else: []
      stop_fence = if claim.fenced_until_stop_of_run_id == run.id, do: [:fenced_until_stop_of_run_id], else: []
      switch_fence = if claim.active_switch_id in switch_ids, do: [:active_switch_id], else: []
      clear!(claim, owner_fields ++ stop_fence ++ switch_fence)
    end)

    rooms = Enum.flat_map(claims, &Query.room_ids_for_worktree(instance_id, &1.worktree_id))
    recorded = if run.access_mode == "writer", do: record_admin_stop!(cause, claims), else: 0

    %{rooms: rooms, recorded: recorded}
  end

  # A real Stop Proof is never overlaid by an administrative stop.
  defp record_admin_stop!(%{instance_id: instance_id, run: run} = cause, claims) do
    if StopFacts.wait_stopped?(run.id) or StopFacts.admin_stop?(run.id) do
      0
    else
      StopFacts.insert_admin_stop!(%{
        run_id: run.id,
        instance_id: instance_id,
        revoke_epoch: cause.revoke_epoch,
        worktree_id: admin_stop_worktree(claims, run.id, instance_id),
        recorded_at: cause.recorded_at
      })
    end
  end

  defp admin_stop_worktree([claim | _], _run_id, _instance_id), do: claim.worktree_id

  defp admin_stop_worktree([], run_id, instance_id) do
    case task_binding(run_id) do
      %{host_instance_id: ^instance_id, worktree_id: worktree_id} -> worktree_id
      _other -> nil
    end
  end

  defp require_switch_source!(nil, _cause), do: Repo.rollback(:ownership_lost)

  defp require_switch_source!(claim, %{switch_id: switch_id, run_id: run_id, from_fence: from_fence, proof: proof}) do
    owner_matches? =
      if is_nil(claim.owner_run_id),
        do: claim.fenced_until_stop_of_run_id == run_id,
        else: claim.owner_run_id == run_id

    fence_matches? =
      slim_fence?(from_fence) and slim_fence?(claim.owner_fence) and same_fence?(from_fence, claim.owner_fence)

    if claim.active_switch_id == switch_id and owner_matches? and fence_matches? and
         StopProof.matches?(proof, run_id, claim.owner_fence["claim_id"]) do
      :ok
    else
      Repo.rollback(:ownership_lost)
    end
  end

  # ---------------------------------------------------------------------------
  # Claim rows
  # ---------------------------------------------------------------------------

  defp claims_naming(instance_id, run_id, switch_ids) do
    from(c in claims(),
      where:
        c.instance_id == type(^instance_id, :binary_id) and
          (c.owner_run_id == type(^run_id, :binary_id) or
             c.fenced_until_stop_of_run_id == type(^run_id, :binary_id) or
             c.active_switch_id in type(^switch_ids, {:array, :binary_id})),
      order_by: [asc: c.worktree_id]
    )
    |> Repo.all()
    |> Enum.map(&view/1)
  end

  defp claims do
    from(c in "worktree_claims",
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
  end

  defp claim_query(instance_uuid, worktree_uuid) do
    where(
      claims(),
      [c],
      c.instance_id == type(^instance_uuid, :binary_id) and c.worktree_id == type(^worktree_uuid, :binary_id)
    )
  end

  defp view(nil), do: nil

  defp view(claim) do
    %{
      claim
      | instance_id: UUID.string(claim.instance_id),
        worktree_id: UUID.string(claim.worktree_id),
        owner_run_id: UUID.string(claim.owner_run_id),
        active_switch_id: UUID.string(claim.active_switch_id),
        fenced_until_stop_of_run_id: UUID.string(claim.fenced_until_stop_of_run_id)
    }
  end

  # The update target of every claim mutation: the row as the caller locked it.
  defp current_claim_query(claim) do
    from(c in "worktree_claims",
      where:
        c.instance_id == type(^claim.instance_id, :binary_id) and
          c.worktree_id == type(^claim.worktree_id, :binary_id) and
          c.lock_version == ^claim.lock_version
    )
  end

  defp clear!(claim, fields), do: update_claim!(claim, Enum.map(fields, &{&1, nil}))

  defp update_claim!(claim, set) do
    set = set ++ [lock_version: claim.lock_version + 1, updated_at: Clock.now()]

    case Repo.update_all(current_claim_query(claim), set: set) do
      {1, _rows} -> :ok
      _other -> Repo.rollback(:ownership_lost)
    end
  end

  defp unowned?(claim), do: is_nil(claim.owner_run_id) and is_nil(claim.fenced_until_stop_of_run_id)

  defp held_or_fenced_by?(claim, run_id) do
    claim.owner_run_id == run_id or
      (is_nil(claim.owner_run_id) and claim.fenced_until_stop_of_run_id == run_id)
  end

  # The claim fence carries only claim_id (the wire has no other fence field).
  defp claim_fence(claim_id), do: %{"claim_id" => claim_id}

  defp fenced_with?(claim, claim_id), do: same_fence?(claim.owner_fence, claim_fence(claim_id))

  defp bound_fence?(%{owner_fence: %{"claim_id" => bound}}, claim_id), do: bound == claim_id
  defp bound_fence?(_claim, _claim_id), do: false

  defp same_fence?(left, right) do
    is_map(left) and is_map(right) and CanonicalJson.sha256(left) == CanonicalJson.sha256(right)
  end

  defp slim_fence?(%{"claim_id" => claim_id} = fence) when map_size(fence) == 1, do: match?({:ok, _}, UUID.cast(claim_id))

  defp slim_fence?(_fence), do: false

  # ---------------------------------------------------------------------------
  # Run, Task and worktree lookups
  # ---------------------------------------------------------------------------

  defp transaction(fun) do
    case Repo.transaction(fun) do
      {:ok, {receipt, room_ids}} ->
        Enum.each(room_ids, &Notify.room_state/1)
        {:ok, receipt}

      error ->
        error
    end
  end

  defp admitted_on_instance?(run_uuid, claim_uuid, instance_id) do
    admitted_on =
      Repo.one(
        from(r in "runs",
          where: r.id == type(^run_uuid, :binary_id) and r.claim_id == type(^claim_uuid, :binary_id),
          select: r.instance_id
        )
      )

    not is_nil(admitted_on) and UUID.string(admitted_on) == instance_id
  end

  # The Run's effective Task and that Task's binding; `nil` for an unknown Run.
  defp task_binding(run_id) do
    with {:ok, run_uuid} <- UUID.cast(run_id),
         %{} = row <-
           Repo.one(
             from(r in "runs",
               join: req in "execution_requests",
               on: req.id == r.execution_request_id,
               left_join: wr in "workrooms",
               on: wr.id == req.workroom_id,
               left_join: t in "tasks",
               on: t.id == coalesce(req.task_id, wr.task_id),
               where: r.id == type(^run_uuid, :binary_id),
               select: %{task_id: t.id, host_instance_id: t.host_instance_id, worktree_id: t.worktree_id}
             )
           ) do
      Map.new(row, fn {key, value} -> {key, UUID.string(value)} end)
    else
      _other -> nil
    end
  end
end
