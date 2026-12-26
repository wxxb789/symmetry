defmodule SymmetryControl.Execution.Fence do
  @moduledoc """
  The single Run Fence verifier for the control plane.

  A run mutation is only ever admitted after the canonical PostgreSQL row-lock chain
  `task -> workroom -> run -> instances (FOR SHARE) -> execution_request -> lease` is
  held and the exact 6-tuple fence `(run_id, generation, claim_id, runtime_epoch,
  lease_token, instance)` re-verifies inside that transaction. Callers inside `Repo.transaction/1` use
  `lock_and_verify!/4`; callers that need one verification step at a time compose
  `lock_and_authorize!/2` with the `verify_*!` pairs.

  On a preview cache miss, `verify_stream!/3` re-reads the run and lease under
  `FOR KEY SHARE` and checks any task-bound writer claim without locking it.
  Cached preview chunks do not call the verifier.

  Every rejection rolls the caller's transaction back with a closed catalog code:
  `:credential_revoked`, `:ownership_lost`, `:lease_expired`, `:terminal_grace_expired`,
  `:unauthorized`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Query

  @lease_ttl_seconds 600
  @terminal_grace_seconds 480
  @active_states ["claimed", "running", "stopping"]

  @enforce_keys [:run]
  defstruct [:task, :room, :run, :request, :lease]

  @type t :: %__MODULE__{task: map() | nil, room: map() | nil, run: map(), request: map(), lease: map()}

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
  @run_mutation_columns @run_columns ++ [:subject_commit_oid, :bundle_revision_id, :start_turn_receipt]

  @doc """
  Locks the canonical chain and verifies the whole fence for a mutating run call.

  `attrs` must carry the mandatory `(claim_id, generation, runtime_epoch)` fence fields;
  there are no defaults or optional epochs.
  Options: `:window` (`:live` default, `:grace` for late terminal settlement, `:none`).
  """
  @spec lock_and_verify!(String.t(), Credential.t(), map(), keyword()) :: t()
  def lock_and_verify!(run_id, credential, attrs, opts \\ []) do
    fence = lock_and_authorize!(run_id, credential)

    fence
    |> verify_identity!(attrs)
    |> verify_lease_binding!()
    |> verify_lease_window!(Keyword.get(opts, :window, :live))
    |> verify_lease_token!(credential)
    |> verify_epoch!(attrs)
  end

  @doc "Locks `task -> workroom -> run -> execution_request -> lease` and checks run ownership."
  @spec lock_and_authorize!(String.t(), Credential.t()) :: t()
  def lock_and_authorize!(run_id, credential) do
    {run, task, room} = lock_head_and_run!(run_id)
    authorize_owner!(run, credential)
    lock_tail!(%__MODULE__{task: task, room: room, run: run})
  end

  @doc """
  Locks the canonical chain and requires the run to belong to the owning `instance_id`.

  Internal authority paths that carry a verified instance identity instead of a request
  credential (GDD run subject freezing, admitted-run verification) share this fence so
  lock order and owner checks never diverge from the credential paths.
  """
  @spec lock_and_authorize_instance!(String.t(), String.t(), keyword()) :: t()
  def lock_and_authorize_instance!(run_id, instance_id, opts \\ []) do
    {run, task, room} = lock_head_and_run!(run_id)
    expected_token_sha256 =
      case Keyword.get(opts, :credential) do
        %Credential{} = credential -> credential_instance_token_sha256(credential)
        _ -> nil
      end

    case authorize_run_owner(run, instance_id, expected_token_sha256, fn -> authorize_instance_owner(run, instance_id) end) do
      :ok -> lock_tail!(%__MODULE__{task: task, room: room, run: run})
      {:error, reason} -> Repo.rollback(reason)
    end
  end

  defp authorize_instance_owner(run, instance_id) do
    if run.instance_id == UUID.cast!(instance_id), do: :ok, else: {:error, :unauthorized}
  end

  defp lock_head_and_run!(run_id) do
    run_id = UUID.cast!(run_id)
    {task, room} = lock_task_and_room_for_run!(run_id)
    {lock_run!(run_id), task, room}
  end

  defp lock_tail!(%__MODULE__{} = fence) do
    %{fence | request: lock_request!(fence.run.execution_request_id), lease: lock_lease!(fence.run)}
  end

  @doc "Verifies claim id, generation, request generation, and request binding."
  @spec verify_identity!(t(), map()) :: t()
  def verify_identity!(%__MODULE__{run: run} = fence, attrs) do
    claim_id = attr(attrs, :claim_id, nil)
    generation = attr(attrs, :generation, nil)

    cond do
      not is_binary(claim_id) or claim_id != run.claim_id -> Repo.rollback(:ownership_lost)
      not is_integer(generation) or generation != run.generation -> Repo.rollback(:ownership_lost)
      true -> verify_request_binding!(fence)
    end
  end

  @doc """
  Pure predicate checking that `attrs` carries the exact `(claim_id, generation, runtime_epoch)`
  fence matching `run` and `lease` (with `lease.claim_id == run.claim_id`).
  """
  @spec matches?(map(), map() | nil, map() | nil) :: boolean()
  def matches?(run, lease, attrs) when is_map(run) and is_map(lease) and is_map(attrs) do
    claim_id = attr(attrs, :claim_id, nil)
    generation = attr(attrs, :generation, nil)
    runtime_epoch = attr(attrs, :runtime_epoch, nil)
    run_claim_id = UUID.string(run.claim_id)
    lease_claim_id = UUID.string(lease.claim_id)

    is_binary(run_claim_id) and lease_claim_id == run_claim_id and
      is_binary(claim_id) and claim_id == run_claim_id and
      is_integer(generation) and generation == run.generation and
      is_integer(lease.runtime_epoch) and lease.runtime_epoch >= 0 and
      is_integer(runtime_epoch) and runtime_epoch == lease.runtime_epoch
  end

  def matches?(_run, _lease, _attrs), do: false

  @doc """
  Verifies request-to-run generation binding on server-internal paths where the run
  was already bound to the intent (e.g. GDD effect-receipt replay after admission).
  """
  @spec verify_request_binding!(t()) :: t()
  def verify_request_binding!(%__MODULE__{run: run, request: request} = fence) do
    cond do
      request.current_generation != run.generation -> Repo.rollback(:ownership_lost)
      run.execution_request_id != request.id -> Repo.rollback(:ownership_lost)
      true -> fence
    end
  end

  @doc "Requires the locked lease to be bound to the run's authoritative claim."
  @spec verify_lease_binding!(t()) :: t()
  def verify_lease_binding!(%__MODULE__{run: run, lease: lease} = fence) do
    if is_nil(lease) or lease.claim_id != run.claim_id, do: Repo.rollback(:ownership_lost), else: fence
  end

  @doc "A run lease is live through its exact expiry instant."
  @spec lease_live?(DateTime.t(), DateTime.t()) :: boolean()
  def lease_live?(expires_at, now), do: DateTime.compare(now, expires_at) != :gt

  @doc "SQL counterpart of `lease_live?/2` for Ecto query predicates."
  defmacro live_lease_where(expires_at, now) do
    quote do: unquote(expires_at) >= unquote(now)
  end

  @doc "Requires a live lease, or one inside the bounded terminal grace window."
  @spec verify_lease_window!(t(), :live | :grace | :none) :: t()
  def verify_lease_window!(fence, :none), do: fence

  def verify_lease_window!(%__MODULE__{lease: lease} = fence, :live) do
    if lease_live?(lease.expires_at, Clock.now()), do: fence, else: Repo.rollback(:lease_expired)
  end

  def verify_lease_window!(%__MODULE__{lease: lease} = fence, :grace) do
    deadline = DateTime.shift(lease.expires_at, second: @terminal_grace_seconds)

    if DateTime.after?(Clock.now(), deadline) do
      Repo.rollback(:terminal_grace_expired)
    else
      fence
    end
  end

  @doc """
  Re-verifies a run credential against the locked lease, so post-auth token rotation or
  revocation can never slip through between authentication and the locked mutation.
  """
  @spec verify_lease_token!(t(), Credential.t()) :: t()
  def verify_lease_token!(%__MODULE__{lease: lease} = fence, %Credential{kind: :run_token, raw_token: raw_token}) do
    valid? = is_binary(raw_token) and is_binary(lease.lease_token_sha256) and lease.lease_token_sha256 != ""
    valid? = valid? and Token.secure_compare(lease.lease_token_sha256, Token.hash(raw_token))

    if valid?, do: fence, else: Repo.rollback(:unauthorized)
  end

  def verify_lease_token!(fence, _credential), do: fence

  @doc "Requires an integer lease `runtime_epoch` matching the caller's fence."
  @spec verify_epoch!(t(), map()) :: t()
  def verify_epoch!(%__MODULE__{lease: lease} = fence, attrs) do
    expected = attr(attrs, :runtime_epoch, nil)

    cond do
      not is_integer(lease.runtime_epoch) or lease.runtime_epoch < 0 -> Repo.rollback(:ownership_lost)
      not is_integer(expected) or expected != lease.runtime_epoch -> Repo.rollback(:ownership_lost)
      true -> fence
    end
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
         :ok <- authorize_credential_owner(run, credential),
         %{} = lease <- stream_lease(uuid),
         :ok <- verify_stream_lease_token(lease, credential),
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

  @doc "True when `run_id` still has `turn_id` active in `workroom_id`."
  @spec turn_active?(String.t(), String.t(), String.t()) :: boolean()
  def turn_active?(workroom_id, run_id, turn_id) do
    with {:ok, run_uuid} <- UUID.cast(run_id),
         {:ok, room_uuid} <- UUID.cast(workroom_id) do
      Repo.exists?(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          where:
            r.id == type(^run_uuid, :binary_id) and
              e.workroom_id == type(^room_uuid, :binary_id) and
              r.active_turn_id == ^turn_id and
              r.state in ^@active_states
        )
      )
    else
      _ -> false
    end
  end

  defp verify_stream_lease_token(lease, %Credential{kind: :run_token, raw_token: raw_token}) do
    valid? = is_binary(raw_token) and is_binary(lease.lease_token_sha256) and lease.lease_token_sha256 != ""

    if valid? and Token.secure_compare(lease.lease_token_sha256, Token.hash(raw_token)),
      do: :ok,
      else: {:error, :unauthorized}
  end

  defp verify_stream_lease_token(_lease, _credential), do: :ok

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

  defp stream_lease(uuid) do
    from(l in "leases",
      where: l.run_id == type(^uuid, :binary_id),
      select: %{
        claim_id: l.claim_id,
        lease_token_sha256: l.lease_token_sha256,
        runtime_epoch: l.runtime_epoch,
        expires_at: l.expires_at
      },
      lock: "FOR KEY SHARE"
    )
    |> Repo.one()
    |> case do
      nil -> nil
      lease -> Map.update!(lease, :claim_id, &UUID.string/1)
    end
  end

  @doc "Raises the closed fence rejection when `credential` does not own `run`."
  @spec authorize_owner!(map(), Credential.t()) :: :ok
  def authorize_owner!(run, credential) do
    case authorize_credential_owner(run, credential) do
      :ok -> :ok
      {:error, reason} -> Repo.rollback(reason)
    end
  end

  # Ownership vs revocation precedence shared by every fence entry point:
  # caller revocation -> ownership -> run instance revocation. Checking the owned run's
  # revocation first would leak its status to an unrevoked unrelated caller.
  defp authorize_credential_owner(run, credential) do
    authorize_run_owner(
      run,
      credential_instance_id(credential),
      credential_instance_token_sha256(credential),
      fn -> authorize_owner(run, credential) end
    )
  end

  defp authorize_run_owner(run, caller_instance_id, expected_token_sha256, ownership) do
    with :ok <- check_instance_active(caller_instance_id, expected_token_sha256),
         :ok <- ownership.(),
         :ok <-
           if(
             not is_nil(caller_instance_id) and UUID.string(caller_instance_id) == UUID.string(run.instance_id),
             do: :ok,
             else: check_instance_active(run.instance_id, nil)
           ) do
      :ok
    end
  end

  defp credential_instance_id(%Credential{instance_id: instance_id}), do: instance_id
  defp credential_instance_id(_credential), do: nil

  defp credential_instance_token_sha256(%Credential{kind: :instance_token, raw_token: raw_token})
       when is_binary(raw_token) and raw_token != "",
       do: Token.hash(raw_token)

  defp credential_instance_token_sha256(%Credential{kind: :instance_token, record: %{token_sha256: token_sha256}})
       when is_binary(token_sha256) and token_sha256 != "",
       do: token_sha256

  defp credential_instance_token_sha256(_credential), do: nil

  @doc """
  Serializes an instance-scoped transaction against `Accounts.revoke_instance/2` and
  re-enrollment token rotation by taking `FOR SHARE` on the `instances` row.
  """
  @spec verify_instance_active!(Credential.t()) :: :ok
  def verify_instance_active!(%Credential{instance_id: instance_id} = credential) when is_binary(instance_id) do
    case check_instance_active(instance_id, credential_instance_token_sha256(credential)) do
      :ok -> :ok
      {:error, reason} -> Repo.rollback(reason)
    end
  end

  def verify_instance_active!(_credential), do: :ok

  defp check_instance_active(nil, _expected_token_sha256), do: :ok

  defp check_instance_active(instance_id, expected_token_sha256) do
    case lock_instance_auth_state(instance_id) do
      %{revoked?: false, token_sha256: current_sha256} ->
        if is_nil(expected_token_sha256) or
             (is_binary(current_sha256) and byte_size(current_sha256) == byte_size(expected_token_sha256) and
                Token.secure_compare(current_sha256, expected_token_sha256)) do
          :ok
        else
          {:error, :credential_revoked}
        end

      _revoked_or_missing ->
        {:error, :credential_revoked}
    end
  end

  defp lock_instance_auth_state(instance_id) do
    case UUID.cast(instance_id) do
      {:ok, uuid} ->
        # Take a FOR SHARE lock on the instance row: Accounts.revoke_instance and
        # re-enrollment token rotation update non-key columns (FOR NO KEY UPDATE /
        # FOR UPDATE), which strictly conflicts with FOR SHARE and serializes
        # revocation and enrollment rotation against fenced mutations.
        Repo.one(
          from(i in "instances",
            where: i.id == type(^uuid, :binary_id),
            select: %{revoked?: not is_nil(i.revoked_at), token_sha256: i.token_sha256},
            lock: "FOR SHARE"
          )
        )

      :error ->
        nil
    end
  end

  defp authorize_owner(run, %Credential{kind: :instance_token, instance_id: instance_id}) do
    if run.instance_id == instance_id, do: :ok, else: {:error, :unauthorized}
  end

  defp authorize_owner(run, %Credential{kind: :run_token, id: run_id}) do
    if run.id == run_id, do: :ok, else: {:error, :unauthorized}
  end

  defp authorize_owner(_run, _credential), do: {:error, :unauthorized}

  @doc "Locks the canonical `task -> room` head of the fence for a run."
  @spec lock_task_and_room_for_run!(String.t()) :: {map() | nil, map()}
  def lock_task_and_room_for_run!(run_uuid) do
    run_uuid = UUID.cast!(run_uuid)

    case Repo.one(
           from(r in "runs",
             join: e in "execution_requests",
             on: e.id == r.execution_request_id,
             where: r.id == type(^run_uuid, :binary_id),
             select: e.workroom_id
           )
         ) do
      nil ->
        Repo.rollback(:run_not_found)

      workroom_id ->
        workroom_id = UUID.string(workroom_id)
        {lock_task!(workroom_id), lock_room!(workroom_id)}
    end
  end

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

  defp lock_room!(workroom_id) do
    from(w in "workrooms",
      where: w.id == type(^workroom_id, :binary_id),
      select: map(w, ^Query.room_columns()),
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> Repo.rollback(:workroom_not_found)
      room -> Query.normalize_room(room)
    end
  end

  @doc "Locks one run row `FOR UPDATE`, the authoritative fence subject."
  @spec lock_run!(String.t()) :: map()
  def lock_run!(run_uuid) do
    from(r in "runs",
      where: r.id == type(^run_uuid, :binary_id),
      select: map(r, ^@run_mutation_columns),
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> Repo.rollback(:run_not_found)
      run -> normalize_run(run)
    end
  end

  @doc "Locks the execution request `FOR UPDATE` and normalizes its ids."
  @spec lock_request!(String.t()) :: map()
  def lock_request!(request_id) do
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

  @doc "Locks the run lease `FOR UPDATE`, or rolls back with the caller's expiry error."
  @spec lock_lease!(map()) :: map()
  @spec lock_lease!(map(), :terminal_grace_expired | :lease_expired) :: map()
  def lock_lease!(run, missing_error \\ :terminal_grace_expired) do
    from(l in "leases",
      where: l.run_id == type(^run.id, :binary_id),
      select: %{
        claim_id: l.claim_id,
        lease_token_sha256: l.lease_token_sha256,
        runtime_epoch: l.runtime_epoch,
        expires_at: l.expires_at
      },
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> Repo.rollback(missing_error)
      lease -> Map.update!(lease, :claim_id, &UUID.string/1)
    end
  end

  defp normalize_run(nil), do: nil

  defp normalize_run(run) do
    %{
      run
      | id: UUID.string(run.id),
        execution_request_id: UUID.string(run.execution_request_id),
        instance_id: UUID.string(run.instance_id),
        claim_id: UUID.string(run.claim_id)
    }
  end

  defp attr(map, key, default), do: Map.get(map, key, Map.get(map, Atom.to_string(key), default))
end
