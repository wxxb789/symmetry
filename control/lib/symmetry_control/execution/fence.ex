defmodule SymmetryControl.Execution.Fence do
  @moduledoc """
  The Run Fence: the single owner of run lock order, locked column lists and fence
  verification for the control plane.

  Callers that mutate a run chain ask, inside `Repo.transaction/1`, for one *lock profile*
  and receive a locked, verified chain. Credential fetch, harness bundle fetch, quarantine
  and ingest do not use a profile: they lock the rows themselves, without the
  `task -> workroom` head. Harness bundle fetch locks the run only; credential fetch
  locks `instances (FOR SHARE) -> run -> credential -> lease`.

  ## Canonical lock order

      task -> workroom -> run -> instances (FOR SHARE) -> execution_request
        -> collected_sessions -> lease -> approval_requests

  Every run profile takes a subsequence of that chain. Paths that also lock other
  tables order them as follows. All but worktree register/heartbeat hold the
  `task -> workroom` head first, which serializes the ones that order `runs` and
  `worktree_claims` differently:

    * writer stop facts: `worktree -> run -> instances -> claim` (`lock_stop_run!/2`)
    * switch Stop proof: `worktree -> claim -> instances -> handoff -> run -> request`
    * writer admission (no run yet): `request -> worktree -> claim -> instances`
    * turn start: `lease -> turn_receipt -> claim`
    * snapshot transfer: `transfer -> worktrees (sorted) -> claims (sorted)`
    * worktree register/heartbeat: `worktrees (sorted) -> instances`
    * instance forfeiture: see `lock_instance_scope!/2`

  Settlement, ingest, credential fetch and quarantine share
  `run -> session -> credential -> lease`, so sessions are always locked before the lease.

  ## Profiles

  | Profile | Admits |
  | --- | --- |
  | `lock_live!/3` | a mutation by the holder of a live lease |
  | `lock_holder!/3` | the same holder, lease expiry not yet judged (`require_live!/1`) |
  | `lock_prompt_request!/5` | an approval prompt, or its exact-ID replay |
  | `lock_terminal!/4` | terminal settlement or replay, within the grace window |
  | `lock_expiry!/1` | the reaper, strictly beyond the grace window |
  | `lock_instance!/4` | a server-internal write on behalf of the owning instance |
  | `lock_admission_replay!/3` | an admission replay (`bind_lease!/1`) |

  Under a head the caller already holds: `lock_execution!/1`, `lock_prompts!/3`,
  `lock_pending_approvals!/2` and `lock_stop_run!/2`. A head spanning several Tasks is
  locked with `lock_tasks!/1` then `lock_rooms!/1`, both in id order. Instance forfeiture locks its
  whole batch, head included, through `lock_instance_scope!/2`.

  `verify_stream!/3` is the lock-light preview check: on a cache miss it re-reads the
  run and lease under `FOR KEY SHARE` and checks any task-bound writer claim without
  locking it. Cached preview chunks do not call the verifier.

  Every rejection rolls the caller's transaction back with a closed catalog code.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence.Caller
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs.Run
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Query

  @lease_ttl_seconds 600
  @terminal_grace_seconds 480
  @active_states Run.active_states()

  @enforce_keys [:run]
  defstruct [:task, :room, :run, :request, :lease, session_ids: [], approvals: []]

  @typedoc "A locked chain. Fields a profile does not lock stay `nil` or empty."
  @type t :: %__MODULE__{
          task: map() | nil,
          room: map() | nil,
          run: map(),
          request: map() | nil,
          lease: map() | nil,
          session_ids: [binary()],
          approvals: [map()]
        }

  @doc "Lease TTL in seconds minted at admission and extended by a live Renew."
  @spec lease_ttl_seconds() :: pos_integer()
  def lease_ttl_seconds, do: @lease_ttl_seconds

  @doc "Bounded late-terminal grace window in seconds after lease expiry."
  @spec terminal_grace_seconds() :: pos_integer()
  def terminal_grace_seconds, do: @terminal_grace_seconds

  @run_columns [
    :id,
    :execution_request_id,
    :instance_id,
    :generation,
    :claim_id,
    :access_mode,
    :epoch_id,
    :active_turn_id,
    :active_turn_steer_mode,
    :observed_room_seq,
    :started_room_seq,
    :seed_room_seq,
    :seed_sha256,
    :seed_redaction_version,
    :dispatched_turn_id,
    :dispatched_redaction_version,
    :dispatched_at,
    :state,
    :last_turn_id,
    :harness_session_id,
    :observed_native_session_id,
    :terminal_transition_id,
    :terminal_body_sha256,
    :terminal_body,
    :terminal_accepted_at
  ]

  # Mutation callers additionally read the frozen subject and bundle they gate receipts on.
  # Preview authorization on a stream cache miss only needs the core run fields.
  @run_mutation_columns @run_columns ++
                          [
                            :subject_commit_oid,
                            :bundle_revision_id,
                            :admit_request_sha256,
                            :admission_seed_payload,
                            :admission_canonical_seed_json,
                            :admission_local_worktree_id,
                            :admission_worktree_id
                          ]

  # ---------------------------------------------------------------------------
  # Lock profiles
  # ---------------------------------------------------------------------------

  @doc """
  Locks the chain for a mutating run call and verifies the whole fence.

  `attrs` must carry the mandatory `claim_id` fence field; generation and runtime_epoch
  remain database-internal only.
  """
  @spec lock_live!(String.t(), Credential.t(), map()) :: t()
  def lock_live!(run_id, credential, attrs) do
    run_id |> lock_authorized!(credential) |> verify_live!(attrs, credential)
  end

  @doc """
  `lock_live!/3` without judging lease expiry, for calls that replay committed facts
  (or settle an observed expiry) after the lease lapsed. Call `require_live!/1` before
  any first acceptance.
  """
  @spec lock_holder!(String.t(), Credential.t(), map()) :: t()
  def lock_holder!(run_id, credential, attrs) do
    run_id
    |> lock_authorized!(credential)
    |> verify_identity!(attrs)
    |> verify_lease_binding!()
    |> verify_lease_token!(credential)
  end

  @doc """
  Locks the chain and, when `approval_id` already exists in any status, that approval.

  A run outside `workroom_id` is rejected first. An existing approval is returned as
  `{:replay, fence, row}` after only ownership and token checks, so a prompt that
  expired on switch or settlement still replays. Otherwise the whole live fence is
  verified and `{:new, fence}` returned.
  """
  @spec lock_prompt_request!(String.t(), Credential.t(), map(), String.t(), String.t() | nil) ::
          {:new, t()} | {:replay, t(), map()}
  def lock_prompt_request!(run_id, credential, attrs, workroom_id, approval_id) do
    fence = lock_authorized!(run_id, credential)

    if fence.request.workroom_id != UUID.cast!(workroom_id), do: Repo.rollback(:workroom_mismatch)

    case approval_id && lock_approval(approval_id) do
      nil -> {:new, verify_live!(fence, attrs, credential)}
      row -> {:replay, verify_lease_token!(fence, credential), row}
    end
  end

  @doc """
  Locks the chain for terminal settlement of `transition_id`.

  A stored transition with the same id is `{:replay, fence}`; a different one is
  `:terminal_already_settled`. A first settlement verifies the fence within the bounded
  grace window and also locks the run's collected sessions when `attrs["state"]` is an
  outcome they inherit.
  """
  @spec lock_terminal!(String.t(), Credential.t(), String.t(), map()) :: {:replay | :settle, t()}
  def lock_terminal!(run_id, credential, transition_id, attrs) do
    fence = lock_owned!(run_id, credential)

    cond do
      fence.run.terminal_transition_id == transition_id ->
        {:replay, fence |> put_lease() |> verify_lease_token!(credential)}

      not is_nil(fence.run.terminal_transition_id) ->
        Repo.rollback(:terminal_already_settled)

      true ->
        {:settle,
         fence
         |> put_request()
         |> verify_identity!(attrs)
         |> put_sessions(attrs["state"])
         |> put_lease()
         |> verify_lease_binding!()
         |> verify_lease_token!(credential)
         |> verify_grace!()}
    end
  end

  @doc """
  Locks the chain of a run the reaper wants to fail. No credential is involved.

  `{:overdue, fence}` is returned only strictly beyond the terminal grace window.
  """
  @spec lock_expiry!(String.t()) :: :already_settled | :not_expired | {:overdue, t()}
  def lock_expiry!(run_id) do
    fence = lock_head_and_run!(run_id)

    if is_nil(fence.run.terminal_transition_id) do
      fence = fence |> put_request() |> put_sessions("failed") |> put_lease()
      if grace_elapsed?(fence.lease), do: {:overdue, fence}, else: :not_expired
    else
      :already_settled
    end
  end

  @doc """
  Locks the chain of a run owned by `instance_id`, for internal authority paths that
  carry a verified instance identity (GDD subject freezing, admitted-run verification).

  `proof` is either the wire fence attrs (claim id and request binding) or `:admitted`
  for a run already bound to its intent at admission, where only the request-generation
  binding is re-checked. Anything else is `:ownership_lost`. Lease expiry is left to
  the caller. Pass `:credential` to bind the check to the caller's instance token.
  """
  @spec lock_instance!(String.t(), String.t(), term(), keyword()) :: t()
  def lock_instance!(run_id, instance_id, proof, opts \\ []) do
    fence = lock_head_and_run!(run_id)

    case Caller.authorize_instance(fence.run, instance_id, Keyword.get(opts, :credential)) do
      :ok -> :ok
      {:error, reason} -> Repo.rollback(reason)
    end

    fence = fence |> put_request() |> put_lease()

    case proof do
      %{} -> fence |> verify_identity!(proof) |> verify_lease_binding!()
      :admitted -> fence |> verify_request_binding!() |> verify_lease_binding!()
      _ -> Repo.rollback(:ownership_lost)
    end
  end

  @doc """
  Locks the chain up to the request for an admission replay.

  `accept` judges the locked run before the caller's instance is verified, so a
  replay mismatch is reported ahead of credential state. The lease is locked only
  by `bind_lease!/1`, on the branches that still answer with a receipt.
  """
  @spec lock_admission_replay!(String.t(), Credential.t(), (map() -> :ok | {:error, atom()})) :: t()
  def lock_admission_replay!(run_id, credential, accept) do
    fence = lock_head_and_run!(run_id)

    case accept.(fence.run) do
      :ok -> :ok
      {:error, reason} -> Repo.rollback(reason)
    end

    verify_instance_active!(credential)
    put_request(fence)
  end

  @doc "Completes `lock_admission_replay!/3` with the lease bound to the run's claim."
  @spec bind_lease!(t()) :: t()
  def bind_lease!(%__MODULE__{} = fence) do
    fence |> put_lease(:lease_expired) |> verify_lease_binding!()
  end

  @doc "Locks `run -> execution_request` under a head the caller already holds."
  @spec lock_execution!(String.t()) :: t()
  def lock_execution!(run_id), do: put_request(%__MODULE__{run: lock_run!(run_id)})

  @doc """
  Locks `run -> lease -> approval_requests` under a held head. `which` selects one
  approval of the workroom by id (any status) or all pending prompts of the run.
  """
  @spec lock_prompts!(String.t(), String.t(), {:id, String.t()} | :pending) :: t()
  def lock_prompts!(run_id, workroom_id, which) do
    fence = put_lease(%__MODULE__{run: lock_run!(run_id)})

    approvals =
      case which do
        {:id, approval_id} -> approval_id |> lock_approval(workroom_id) |> List.wrap()
        :pending -> lock_pending_approvals!(workroom_id, run_id)
      end

    %{fence | approvals: approvals}
  end

  @doc "Locks the run's pending approvals in id order; the run must already be locked."
  @spec lock_pending_approvals!(String.t(), String.t()) :: [map()]
  def lock_pending_approvals!(workroom_id, run_id) do
    Repo.all(
      from(a in "approval_requests",
        where:
          a.workroom_id == type(^workroom_id, :binary_id) and a.run_id == type(^UUID.cast!(run_id), :binary_id) and
            a.status == "pending",
        order_by: [asc: a.id],
        select: %{id: a.id, turn_id: a.turn_id},
        lock: "FOR UPDATE"
      )
    )
  end

  @doc """
  Locks the run named by a writer stop fact and verifies it belongs to the caller's
  instance. Under a held task, workroom and worktree head; the claim follows.
  """
  @spec lock_stop_run!(String.t(), Credential.t()) :: map()
  def lock_stop_run!(run_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential) do
    run = run_id |> UUID.cast!() |> lock_run!(:stop_proof_mismatch)

    if run.instance_id != instance_id, do: Repo.rollback(:unauthorized)
    verify_instance_active!(credential)
    run
  end

  @doc """
  Locks the `task -> workroom` head of one room: the first step of every room mutation
  and run profile. The task is `nil` for a room not yet promoted to one.
  """
  @spec lock_head!(String.t()) :: {map() | nil, map()}
  def lock_head!(workroom_id), do: {lock_task!(workroom_id), lock_room!(workroom_id)}

  @doc "Locks one workroom row `FOR UPDATE`, under a held Task or for a room-only write."
  @spec lock_room!(String.t()) :: map()
  def lock_room!(workroom_id) do
    room_uuid = UUID.cast!(workroom_id)

    from(w in "workrooms",
      where: w.id == type(^room_uuid, :binary_id),
      select: map(w, ^Query.room_columns()),
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> Repo.rollback(:workroom_not_found)
      room -> Query.normalize_room(room)
    end
  end

  @doc "Locks Tasks `FOR UPDATE` in id order: the first step of a multi-Task head."
  @spec lock_tasks!([String.t()]) :: [binary()]
  def lock_tasks!([]), do: []

  def lock_tasks!(task_ids) do
    task_bins = dump_sorted(task_ids)

    Repo.all(
      from(t in "tasks",
        where: t.id in ^task_bins,
        order_by: [asc: t.id],
        select: t.id,
        lock: "FOR UPDATE"
      )
    )
  end

  @doc "Locks workrooms `FOR UPDATE` in id order, after their Tasks; returns them by id."
  @spec lock_rooms!([String.t()]) :: %{String.t() => map()}
  def lock_rooms!([]), do: %{}

  def lock_rooms!(room_ids) do
    room_bins = dump_sorted(room_ids)

    from(w in "workrooms",
      where: w.id in ^room_bins,
      order_by: [asc: w.id],
      select: map(w, ^Query.room_columns()),
      lock: "FOR UPDATE"
    )
    |> Repo.all()
    |> Enum.map(&Query.normalize_room/1)
    |> Map.new(&{&1.id, &1})
  end

  @doc """
  Locks everything an instance forfeiture settles, each table in id order:
  `tasks -> workrooms -> worktrees -> instance (FOR SHARE) -> runs -> handoffs
  (FOR SHARE) -> execution_requests -> leases -> claims`.

  `scope` is the caller's unlocked snapshot of `run_ids`, `task_ids`, `room_ids` and
  `worktree_ids` (strings); `instance_uuid` is the dumped binary id.
  """
  @spec lock_instance_scope!(binary(), map()) :: %{
          instance: map() | nil,
          rooms: %{String.t() => map()},
          runs: [map()],
          handoffs: [map()],
          requests: %{String.t() => map()}
        }
  def lock_instance_scope!(instance_uuid, scope) do
    lock_tasks!(scope.task_ids)
    rooms = lock_rooms!(scope.room_ids)
    lock_worktrees(scope.worktree_ids, instance_uuid)

    instance =
      Repo.one(
        from(i in "instances",
          where: i.id == ^instance_uuid,
          select: %{owner_user_id: i.owner_user_id, revoked_at: i.revoked_at, revoke_epoch: i.revoke_epoch},
          lock: "FOR SHARE"
        )
      )

    runs = scope.run_ids |> Enum.sort() |> Enum.map(&lock_run!/1)
    run_ids = Enum.map(runs, & &1.id)
    handoffs = lock_handoffs(run_ids)

    requests =
      runs
      |> Enum.map(& &1.execution_request_id)
      |> Enum.uniq()
      |> Enum.sort()
      |> Enum.map(&lock_request!/1)
      |> Map.new(&{&1.id, &1})

    lock_leases(run_ids)
    lock_claims(instance_uuid, run_ids, Enum.map(handoffs, & &1.switch_id))

    %{instance: instance, rooms: rooms, runs: runs, handoffs: handoffs, requests: requests}
  end

  # ---------------------------------------------------------------------------
  # Predicates and verification
  # ---------------------------------------------------------------------------

  @doc "Pure predicate checking the claim_id fence against `run` and `lease`."
  @spec matches?(map(), map() | nil, map() | nil) :: boolean()
  def matches?(run, lease, attrs) when is_map(run) and is_map(lease) and is_map(attrs) do
    claim_id = attr(attrs, :claim_id, nil)
    run_claim_id = UUID.string(run.claim_id)
    lease_claim_id = UUID.string(lease.claim_id)

    is_binary(run_claim_id) and lease_claim_id == run_claim_id and
      is_binary(claim_id) and claim_id == run_claim_id
  end

  def matches?(_run, _lease, _attrs), do: false

  @doc "A run lease is live through its exact expiry instant."
  @spec lease_live?(DateTime.t(), DateTime.t()) :: boolean()
  def lease_live?(expires_at, now), do: DateTime.compare(now, expires_at) != :gt

  @doc "SQL counterpart of `lease_live?/2` for Ecto query predicates."
  defmacro live_lease_where(expires_at, now) do
    quote do: unquote(expires_at) >= unquote(now)
  end

  @doc "Rejects `:lease_expired` unless the locked lease is still live."
  @spec require_live!(t()) :: t()
  def require_live!(%__MODULE__{lease: lease} = fence) do
    if lease_live?(lease.expires_at, Clock.now()), do: fence, else: Repo.rollback(:lease_expired)
  end

  @doc """
  Authorizes a realtime preview stream inside the caller's short transaction.

  Holds `FOR KEY SHARE` on the run and lease. `:workroom_id` binds the run's
  request to a room, `:turn_id` requires that exact active turn, and `:task_id`
  verifies writer ownership of a bound worktree without locking the claim.

  Returns the lease expiry so the channel can reject cached previews as soon as
  the lease expires without another database read.
  """
  @spec verify_stream!(String.t(), Credential.t(), keyword()) ::
          {:ok, %{run: map(), lease_expires_at: DateTime.t()}} | {:error, atom()}
  def verify_stream!(run_id, credential, opts \\ []) do
    workroom_id = Keyword.get(opts, :workroom_id)

    with {:ok, uuid} <- UUID.cast(run_id),
         %{} = run <- stream_run(uuid, workroom_id),
         :ok <- Caller.authorize(run, credential),
         %{} = lease <- stream_lease(uuid),
         true <- token_matches?(lease, credential) || {:error, :unauthorized},
         :ok <- verify_stream_binding(run, lease, opts),
         :ok <- verify_stream_writer_claim(run, stream_task_id(workroom_id, opts)) do
      {:ok, %{run: run, lease_expires_at: lease.expires_at}}
    else
      nil -> {:error, :run_not_found}
      :error -> {:error, :run_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  defp stream_task_id(nil, opts), do: Keyword.get(opts, :task_id)

  defp stream_task_id(workroom_id, _opts) do
    case Query.room(workroom_id) do
      %{task_id: task_id} -> task_id
      nil -> nil
    end
  end

  @doc "Instance id that owns the run, for frame routing decisions."
  @spec run_instance_id(String.t()) :: String.t() | nil
  def run_instance_id(run_id) do
    case UUID.cast(run_id) do
      {:ok, uuid} ->
        from(r in "runs", where: r.id == type(^uuid, :binary_id), select: r.instance_id)
        |> Repo.one()
        |> UUID.string()

      :error ->
        nil
    end
  end

  defp verify_stream_binding(run, lease, opts) do
    turn_id = Keyword.get(opts, :turn_id)
    fence_attrs = Keyword.get(opts, :fence)
    state? = run.state in @active_states
    turn? = is_nil(turn_id) or run.active_turn_id == turn_id

    cond do
      not matches?(run, lease, fence_attrs) -> {:error, :ownership_lost}
      not lease_live?(lease.expires_at, Clock.now()) -> {:error, :lease_expired}
      not state? -> {:error, :turn_not_active}
      not turn? -> {:error, :turn_not_active}
      true -> :ok
    end
  end

  defp verify_stream_writer_claim(%{access_mode: "writer"} = run, task_id) when is_binary(task_id) do
    # Stop-proof settlement takes the claim before the run. Locking the claim here
    # after locking the run would invert that order.
    authorized? =
      Repo.one(
        from(t in "tasks",
          left_join: c in "worktree_claims",
          on: c.worktree_id == t.worktree_id and c.instance_id == type(^run.instance_id, :binary_id),
          where: t.id == type(^task_id, :binary_id),
          select:
            is_nil(t.worktree_id) or
              (c.owner_run_id == type(^run.id, :binary_id) and is_nil(c.active_switch_id) and
                 is_nil(c.fenced_until_stop_of_run_id))
        )
      )

    if authorized? == true, do: :ok, else: {:error, :ownership_lost}
  end

  defp verify_stream_writer_claim(_run, _task_id), do: :ok

  defp stream_run(uuid, nil) do
    from(r in "runs",
      where: r.id == type(^uuid, :binary_id),
      select: map(r, ^@run_columns),
      lock: "FOR KEY SHARE"
    )
    |> Repo.one()
    |> normalize_run()
  end

  defp stream_run(uuid, workroom_id) do
    case UUID.cast(workroom_id) do
      {:ok, room_uuid} ->
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          where: r.id == type(^uuid, :binary_id) and e.workroom_id == type(^room_uuid, :binary_id),
          select: map(r, ^@run_columns),
          lock: "FOR KEY SHARE OF r0"
        )
        |> Repo.one()
        |> normalize_run()

      :error ->
        nil
    end
  end

  defp stream_lease(uuid), do: uuid |> lease_query() |> lock("FOR KEY SHARE") |> Repo.one() |> normalize_lease()

  @doc """
  Serializes an instance-scoped transaction against `Accounts.revoke_instance/2` and
  re-enrollment token rotation by taking `FOR SHARE` on the `instances` row.
  """
  @spec verify_instance_active!(Credential.t()) :: :ok
  defdelegate verify_instance_active!(credential), to: Caller, as: :verify_active!

  # ---------------------------------------------------------------------------
  # Chain steps, in canonical order
  # ---------------------------------------------------------------------------

  # task -> workroom -> run -> caller and run instance ownership
  defp lock_owned!(run_id, credential) do
    fence = lock_head_and_run!(run_id)

    case Caller.authorize(fence.run, credential) do
      :ok -> fence
      {:error, reason} -> Repo.rollback(reason)
    end
  end

  defp lock_authorized!(run_id, credential) do
    run_id |> lock_owned!(credential) |> put_request() |> put_lease()
  end

  defp lock_head_and_run!(run_id) do
    run_id = UUID.cast!(run_id)

    workroom_id =
      Repo.one(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          where: r.id == type(^run_id, :binary_id),
          select: e.workroom_id
        )
      ) || Repo.rollback(:run_not_found)

    {task, room} = lock_head!(UUID.string(workroom_id))
    %__MODULE__{task: task, room: room, run: lock_run!(run_id)}
  end

  defp put_request(%__MODULE__{run: run} = fence), do: %{fence | request: lock_request!(run.execution_request_id)}

  defp put_sessions(%__MODULE__{run: run} = fence, state) when state in ["succeeded", "failed"] do
    %{rows: rows} =
      Repo.query!(
        """
        WITH target_sessions AS (
          SELECT DISTINCT s.id
          FROM collected_sessions s
          JOIN run_session_segments rss ON rss.session_id = s.id
          WHERE rss.run_id = $1::uuid
          ORDER BY s.id ASC
        )
        SELECT s.id
        FROM collected_sessions s
        JOIN target_sessions ts ON ts.id = s.id
        ORDER BY s.id ASC
        FOR UPDATE
        """,
        [Ecto.UUID.dump!(run.id)]
      )

    %{fence | session_ids: List.flatten(rows)}
  end

  defp put_sessions(fence, _state), do: fence

  # A missing lease reads as `:terminal_grace_expired` except on admission replay.
  defp put_lease(%__MODULE__{run: run} = fence, missing_error \\ :terminal_grace_expired) do
    case run.id |> lease_query() |> lock("FOR UPDATE") |> Repo.one() do
      nil -> Repo.rollback(missing_error)
      lease -> %{fence | lease: normalize_lease(lease)}
    end
  end

  defp lease_query(run_id) do
    from(l in "leases",
      where: l.run_id == type(^run_id, :binary_id),
      select: %{
        claim_id: l.claim_id,
        lease_token_sha256: l.lease_token_sha256,
        runtime_epoch: l.runtime_epoch,
        expires_at: l.expires_at
      }
    )
  end

  defp normalize_lease(nil), do: nil
  defp normalize_lease(lease), do: Map.update!(lease, :claim_id, &UUID.string/1)

  defp lock_task!(workroom_id) do
    room_uuid = UUID.cast!(workroom_id)

    task_id =
      Repo.one(from(w in "workrooms", where: w.id == type(^room_uuid, :binary_id), select: w.task_id))

    case task_id do
      nil ->
        nil

      task_id ->
        SymmetryControl.Tasks.lock!(UUID.string(task_id))
    end
  end

  defp lock_run!(run_uuid, missing_error \\ :run_not_found) do
    from(r in "runs",
      where: r.id == type(^run_uuid, :binary_id),
      select: map(r, ^@run_mutation_columns),
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> Repo.rollback(missing_error)
      run -> normalize_run(run)
    end
  end

  defp lock_request!(request_id) do
    from(e in "execution_requests",
      where: e.id == type(^request_id, :binary_id),
      select: %{
        id: e.id,
        workroom_id: e.workroom_id,
        task_id: e.task_id,
        root_request_id: e.root_request_id,
        kind: e.kind,
        stage: e.stage,
        disposition: e.disposition,
        access_mode: e.access_mode,
        target_agent_profile: e.target_agent_profile,
        cause_event_seq: e.cause_event_seq,
        epoch_id: e.epoch_id,
        reconcile_attempt: e.reconcile_attempt,
        current_generation: e.current_generation,
        seed_payload: e.seed_payload,
        state: e.state
      },
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil ->
        Repo.rollback(:run_not_found)

      request ->
        request
        |> Map.update!(:id, &UUID.string/1)
        |> Map.update!(:workroom_id, &UUID.string/1)
        |> Map.update!(:task_id, &UUID.string/1)
        |> Map.update!(:root_request_id, &UUID.string/1)
    end
  end

  defp lock_approval(approval_id) do
    Repo.one(from(a in approval_query(approval_id), lock: "FOR UPDATE"))
  end

  defp lock_approval(approval_id, workroom_id) do
    Repo.one(
      from(a in approval_query(approval_id),
        where: a.workroom_id == type(^workroom_id, :binary_id),
        lock: "FOR UPDATE"
      )
    )
  end

  defp approval_query(approval_id) do
    from(a in "approval_requests",
      where: a.id == type(^UUID.cast!(approval_id), :binary_id),
      select: %{
        id: a.id,
        workroom_id: a.workroom_id,
        run_id: a.run_id,
        turn_id: a.turn_id,
        status: a.status,
        payload: a.payload
      }
    )
  end

  # ---------------------------------------------------------------------------
  # Fence checks
  # ---------------------------------------------------------------------------

  defp verify_live!(fence, attrs, credential) do
    fence
    |> verify_identity!(attrs)
    |> verify_lease_binding!()
    |> require_live!()
    |> verify_lease_token!(credential)
  end

  # Claim id and the database request-generation binding.
  defp verify_identity!(%__MODULE__{run: run} = fence, attrs) do
    claim_id = attr(attrs, :claim_id, nil)

    if is_binary(claim_id) and claim_id == run.claim_id,
      do: verify_request_binding!(fence),
      else: Repo.rollback(:ownership_lost)
  end

  defp verify_request_binding!(%__MODULE__{run: run, request: request} = fence) do
    cond do
      request.current_generation != run.generation -> Repo.rollback(:ownership_lost)
      run.execution_request_id != request.id -> Repo.rollback(:ownership_lost)
      true -> fence
    end
  end

  defp verify_lease_binding!(%__MODULE__{run: run, lease: lease} = fence) do
    if lease.claim_id == run.claim_id, do: fence, else: Repo.rollback(:ownership_lost)
  end

  defp verify_grace!(%__MODULE__{lease: lease} = fence) do
    if grace_elapsed?(lease), do: Repo.rollback(:terminal_grace_expired), else: fence
  end

  defp grace_elapsed?(lease) do
    DateTime.after?(Clock.now(), DateTime.shift(lease.expires_at, second: @terminal_grace_seconds))
  end

  # Re-verifies a run credential against the locked lease, so post-auth token rotation or
  # revocation can never slip through between authentication and the locked mutation.
  defp verify_lease_token!(%__MODULE__{lease: lease} = fence, credential) do
    if token_matches?(lease, credential), do: fence, else: Repo.rollback(:unauthorized)
  end

  # Only a run token is bound to the lease; other classes were judged by `Caller`.
  defp token_matches?(lease, %Credential{kind: :run_token, raw_token: raw_token}) do
    is_binary(raw_token) and is_binary(lease.lease_token_sha256) and lease.lease_token_sha256 != "" and
      Token.secure_compare(lease.lease_token_sha256, Token.hash(raw_token))
  end

  defp token_matches?(_lease, _credential), do: true

  # ---------------------------------------------------------------------------
  # Forfeiture batch steps
  # ---------------------------------------------------------------------------

  defp lock_worktrees([], _instance_uuid), do: []

  defp lock_worktrees(worktree_ids, instance_uuid) do
    worktree_bins = dump_sorted(worktree_ids)

    Repo.all(
      from(w in "worktrees",
        where: w.id in ^worktree_bins and w.instance_id == ^instance_uuid,
        order_by: [asc: w.id],
        select: w.id,
        lock: "FOR UPDATE"
      )
    )
  end

  defp lock_handoffs([]), do: []

  defp lock_handoffs(run_ids) do
    run_bins = dump_sorted(run_ids)

    Repo.all(
      from(h in "agent_switch_handoffs",
        where: h.from_run_id in ^run_bins,
        order_by: [asc: h.switch_id],
        select: %{
          switch_id: h.switch_id,
          from_run_id: h.from_run_id,
          worktree_id: h.worktree_id,
          task_id: h.task_id
        },
        lock: "FOR SHARE"
      )
    )
  end

  defp lock_leases([]), do: []

  defp lock_leases(run_ids) do
    run_bins = dump_sorted(run_ids)

    Repo.all(
      from(l in "leases",
        where: l.run_id in ^run_bins,
        order_by: [asc: l.run_id],
        select: l.run_id,
        lock: "FOR UPDATE"
      )
    )
  end

  # Lock only: `Worktrees.Occupancy` reads and updates these rows.
  defp lock_claims(_instance_uuid, [], _switch_ids), do: []

  defp lock_claims(instance_uuid, run_ids, switch_ids) do
    run_bins = dump_sorted(run_ids)

    condition =
      dynamic(
        [c],
        c.instance_id == ^instance_uuid and
          (c.owner_run_id in ^run_bins or c.fenced_until_stop_of_run_id in ^run_bins or
             c.active_switch_id in ^switch_ids)
      )

    Repo.all(
      from(c in "worktree_claims",
        where: ^condition,
        order_by: [asc: c.worktree_id],
        select: c.worktree_id,
        lock: "FOR UPDATE"
      )
    )
  end

  defp dump_sorted(ids), do: ids |> Enum.map(&UUID.dump!/1) |> Enum.sort()

  defp normalize_run(nil), do: nil

  defp normalize_run(run) do
    normalized = %{
      run
      | id: UUID.string(run.id),
        execution_request_id: UUID.string(run.execution_request_id),
        instance_id: UUID.string(run.instance_id),
        claim_id: UUID.string(run.claim_id)
    }

    if Map.has_key?(normalized, :admission_worktree_id) do
      Map.update!(normalized, :admission_worktree_id, &UUID.string/1)
    else
      normalized
    end
  end

  defp attr(map, key, default), do: Map.get(map, key, Map.get(map, Atom.to_string(key), default))
end
