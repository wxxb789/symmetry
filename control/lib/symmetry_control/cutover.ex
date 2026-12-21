defmodule SymmetryControl.Cutover do
  @moduledoc """
  Durable selective Control drain and authoritative affected-fleet inventory.

  Goal 0035a adds one PostgreSQL singleton row (`cutover_drain_state.id = 1`)
  shared by every Control replica and restart. `enter_drain/2` and `exit_drain/2`
  lock only that row (`FOR UPDATE`) and never touch task, worktree, run, instance,
  or claim rows, so the cutover guard acquiring `FOR SHARE` first inside any
  new-work transaction can never form a lock cycle with the canonical
  `task -> room -> worktree -> run -> lease -> claim -> instances` order.

  New-work entry points acquire `cutover_drain_state FOR SHARE` as their first
  locked statement (before locking any domain table): if drain activation holds
  the row lock they block until commit and then observe `"draining"`; if they
  already hold `FOR SHARE`, drain activation blocks until they commit and the
  resulting rows are immediately visible to the next drain inventory.

  `inventory/1` reads under one PostgreSQL `REPEATABLE READ` transaction snapshot
  and retries bounded serialization failures so `drain`, references, instances,
  and residuals can never be torn across statements.
  """

  import Ecto.Query

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Clock
  alias SymmetryControl.Cutover.Inventory
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @max_reason_length 512
  @inventory_attempts 3
  @state_columns [
    :state,
    :drain_id,
    :drain_epoch,
    :state_version,
    :reason,
    :entered_by_user_id,
    :entered_at,
    :exited_by_user_id,
    :exited_at,
    :updated_at
  ]

  @type status :: %{String.t() => term()}
  @type inventory :: %{String.t() => term()}

  @doc """
  Enters a new monotonic drain epoch, or returns the active epoch unchanged.

  Requires an operator `:user_session` credential. The PostgreSQL row lock
  serializes against every cutover-guarded transaction.
  """
  @spec enter_drain(Credential.t(), map()) :: {:ok, status()} | {:error, term()}
  def enter_drain(credential, attrs \\ %{})

  def enter_drain(%Credential{} = credential, attrs) when is_map(attrs) do
    with :ok <- authorize_operator(credential),
         {:ok, reason} <- normalize_reason(Params.get(attrs, :reason)) do
      Repo.transaction(fn ->
        case lock_row("FOR UPDATE") do
          nil ->
            Repo.rollback(:cutover_drain_state_missing)

          %{state: "draining"} = row ->
            status_map(row)

          %{state: "inactive"} = row ->
            now = Clock.now()
            drain_id = Ecto.UUID.generate()

            {1, _rows} =
              Repo.update_all(
                from(s in "cutover_drain_state", where: s.id == 1),
                set: [
                  state: "draining",
                  drain_id: UUID.dump!(drain_id),
                  drain_epoch: row.drain_epoch + 1,
                  state_version: row.state_version + 1,
                  reason: reason,
                  entered_by_user_id: UUID.dump(credential.user_id),
                  entered_at: now,
                  exited_by_user_id: nil,
                  exited_at: nil,
                  updated_at: now
                ]
              )

            status_map(drain_row())
        end
      end)
    end
  end

  def enter_drain(%Credential{}, _attrs), do: {:error, :invalid_request}
  def enter_drain(_credential, _attrs), do: {:error, :unauthorized_credential_class}

  @doc """
  Exits the active drain epoch bound to the caller-supplied `drain_id`.
  Fails closed when no drain is active or another epoch is active.
  """
  @spec exit_drain(Credential.t(), map()) :: {:ok, status()} | {:error, term()}
  def exit_drain(credential, attrs \\ %{})

  def exit_drain(%Credential{} = credential, attrs) when is_map(attrs) do
    with :ok <- authorize_operator(credential),
         {:ok, drain_id} <- normalize_drain_id(Params.get(attrs, :drain_id)) do
      Repo.transaction(fn ->
        case lock_row("FOR UPDATE") do
          nil ->
            Repo.rollback(:cutover_drain_state_missing)

          %{state: "inactive"} ->
            Repo.rollback(:cutover_drain_inactive)

          %{drain_id: ^drain_id} = row ->
            now = Clock.now()

            {1, _rows} =
              Repo.update_all(
                from(s in "cutover_drain_state", where: s.id == 1),
                set: [
                  state: "inactive",
                  exited_by_user_id: UUID.dump(credential.user_id),
                  exited_at: now,
                  state_version: row.state_version + 1,
                  updated_at: now
                ]
              )

            status_map(drain_row())

          _other ->
            Repo.rollback(:cutover_drain_mismatch)
        end
      end)
    end
  end

  def exit_drain(%Credential{}, _attrs), do: {:error, :invalid_request}
  def exit_drain(_credential, _attrs), do: {:error, :unauthorized_credential_class}

  @doc """
  Reads the durable drain state (active or inactive) for an operator session.
  """
  @spec drain_status(Credential.t()) :: {:ok, status()} | {:error, term()}
  def drain_status(%Credential{} = credential) do
    with :ok <- authorize_operator(credential) do
      case select_row() do
        nil -> {:error, :cutover_drain_state_missing}
        row -> {:ok, status_map(row)}
      end
    end
  end

  def drain_status(_credential), do: {:error, :unauthorized_credential_class}

  @doc false
  @spec lock_drain_state!() :: String.t()
  def lock_drain_state! do
    case lock_row("FOR SHARE") do
      nil -> Repo.rollback(:cutover_drain_state_missing)
      row -> row.state
    end
  end

  @doc """
  Transactional drain guard for every new-work / identity-mutation entry point.

  Must be called inside the caller's `Repo.transaction/1`. Acquires `FOR SHARE`
  on the singleton drain row for the rest of that transaction and rolls back with
  `:cutover_drain_active` while a drain epoch is active (or if the row is missing).
  """
  @spec verify_not_draining!() :: :ok
  def verify_not_draining! do
    ensure_open!(lock_drain_state!())
  end

  @doc """
  Transactional drain guard for callers that already hold the drain row `FOR SHARE`
  via `lock_drain_state!/0`.
  """
  @spec ensure_open!(String.t()) :: :ok
  def ensure_open!("inactive"), do: :ok
  def ensure_open!(_state), do: Repo.rollback(:cutover_drain_active)

  @doc """
  Returns the complete, unpaginated, multi-team affected-fleet inventory bound to
  the active drain epoch. Fails closed with `:cutover_drain_inactive` when no
  drain epoch is active.

  Every unrevoked instance across all teams is included, plus every revoked
  instance still referenced by worktrees, worktree claims, active runs, active
  switch handoffs, pausing tasks, active relay transfers, unsettled GDD intents,
  or unsettled PR reviews. Control-side residual blockers are listed separately
  and `control_drained` is true only when every residual list is empty.
  """
  @spec inventory(Credential.t()) :: {:ok, inventory()} | {:error, term()}
  def inventory(%Credential{} = credential) do
    with :ok <- authorize_operator(credential) do
      read_inventory(@inventory_attempts, true)
    end
  end

  def inventory(_credential), do: {:error, :unauthorized_credential_class}

  # ---------------------------------------------------------------------------
  # Inventory snapshot transaction
  # ---------------------------------------------------------------------------

  defp read_inventory(attempts, isolated?) do
    result =
      try do
        Repo.transaction(fn ->
          ensure_repeatable_read!(isolated?)
          lock_and_build_inventory()
        end)
      rescue
        error in Postgrex.Error -> {:error, error}
      end

    case result do
      {:ok, inventory} ->
        {:ok, inventory}

      {:error, %Postgrex.Error{} = error} ->
        cond do
          serialization_failure?(error) and attempts > 1 ->
            read_inventory(attempts - 1, isolated?)

          serialization_failure?(error) ->
            {:error, :version_conflict}

          true ->
            raise error
        end

      {:error, {:isolation_unavailable, %Postgrex.Error{} = error}} ->
        if sandbox_pool?() do
          read_inventory(attempts, false)
        else
          raise error
        end

      {:error, {:isolation_unavailable, other}} ->
        raise "cutover inventory repeatable-read setup failed: #{inspect(other)}"

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp ensure_repeatable_read!(true) do
    case Repo.query("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ") do
      {:ok, _result} -> :ok
      {:error, error} -> Repo.rollback({:isolation_unavailable, error})
    end
  end

  defp ensure_repeatable_read!(false), do: :ok

  defp lock_and_build_inventory do
    case lock_row("FOR SHARE") do
      %{state: "draining"} = drain -> Inventory.build(drain, status_map(drain))
      %{state: "inactive"} -> Repo.rollback(:cutover_drain_inactive)
      nil -> Repo.rollback(:cutover_drain_state_missing)
    end
  end

  defp serialization_failure?(%Postgrex.Error{postgres: %{code: code}}),
    do: code in [:serialization_failure, :deadlock_detected]

  defp sandbox_pool?, do: Repo.config()[:pool] == Sandbox

  # ---------------------------------------------------------------------------
  # Drain state persistence
  # ---------------------------------------------------------------------------

  defp authorize_operator(%Credential{kind: :user_session, user_id: user_id}) when is_binary(user_id), do: :ok
  defp authorize_operator(_credential), do: {:error, :unauthorized_credential_class}

  defp normalize_reason(nil), do: {:ok, nil}
  defp normalize_reason(""), do: {:ok, nil}

  defp normalize_reason(value) when is_binary(value) do
    trimmed = String.trim(value)

    cond do
      String.contains?(value, <<0>>) -> {:error, :invalid_request}
      trimmed == "" -> {:ok, nil}
      length(String.to_charlist(trimmed)) <= @max_reason_length -> {:ok, trimmed}
      true -> {:error, :invalid_request}
    end
  end

  defp normalize_reason(_value), do: {:error, :invalid_request}

  defp normalize_drain_id(value) when is_binary(value) do
    case UUID.cast(value) do
      {:ok, drain_id} -> {:ok, drain_id}
      :error -> {:error, :invalid_request}
    end
  end

  defp normalize_drain_id(_value), do: {:error, :invalid_request}

  # Re-read after a transaction-local update; the row lock is already held.
  defp drain_row, do: normalize_row(select_row())

  defp lock_row("FOR UPDATE") do
    from(s in "cutover_drain_state",
      where: s.id == 1,
      select: map(s, ^@state_columns),
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> normalize_row()
  end

  defp lock_row("FOR SHARE") do
    from(s in "cutover_drain_state",
      where: s.id == 1,
      select: map(s, ^@state_columns),
      lock: "FOR SHARE"
    )
    |> Repo.one()
    |> normalize_row()
  end

  defp select_row do
    from(s in "cutover_drain_state",
      where: s.id == 1,
      select: map(s, ^@state_columns)
    )
    |> Repo.one()
    |> normalize_row()
  end

  defp normalize_row(nil), do: nil

  defp normalize_row(row) do
    %{
      state: row.state,
      drain_id: UUID.string(row.drain_id),
      drain_epoch: row.drain_epoch,
      state_version: row.state_version,
      reason: row.reason,
      entered_by_user_id: UUID.string(row.entered_by_user_id),
      entered_at: row.entered_at,
      exited_by_user_id: UUID.string(row.exited_by_user_id),
      exited_at: row.exited_at,
      updated_at: row.updated_at
    }
  end

  defp status_map(row) do
    %{
      "state" => row.state,
      "drain_id" => row.drain_id,
      "drain_epoch" => row.drain_epoch,
      "state_version" => row.state_version,
      "reason" => row.reason,
      "entered_by_user_id" => row.entered_by_user_id,
      "entered_at" => Params.iso8601(row.entered_at),
      "exited_by_user_id" => row.exited_by_user_id,
      "exited_at" => Params.iso8601(row.exited_at),
      "updated_at" => Params.iso8601(row.updated_at)
    }
  end
end
