defmodule SymmetryControl.Cutover do
  @moduledoc """
  Durable selective Control drain and authoritative affected-fleet inventory.

  Goal 0035a adds one PostgreSQL singleton row (`cutover_drain_state.id = 1`)
  shared by every Control replica and restart. `enter_drain/2` and `exit_drain/2`
  lock only that row (`FOR UPDATE`) and never touch task, worktree, run, instance,
  or claim rows, so `verify_not_draining!/0` acquiring `FOR SHARE` inside any
  new-work transaction can never form a lock cycle with the canonical
  `task -> room -> worktree -> run -> lease -> claim -> instances` order.

  Every blocked entry point calls `verify_not_draining!/0` first inside its own
  transaction: if a drain activation holds the row lock, the entry blocks until
  commit and then observes `"draining"` and rolls back; if the entry already holds
  `FOR SHARE`, drain activation blocks until the entry commits and the resulting
  rows are immediately visible to `inventory/1` for the new drain epoch.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @active_run_states ["claimed", "running", "stopping"]
  @terminal_handoff_states ["completed", "aborted", "superseded"]
  @max_reason_length 512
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
  @inactive_status %{
    "state" => "inactive",
    "drain_id" => nil,
    "drain_epoch" => 0,
    "state_version" => 0,
    "reason" => nil,
    "entered_by_user_id" => nil,
    "entered_at" => nil,
    "exited_by_user_id" => nil,
    "exited_at" => nil,
    "updated_at" => nil
  }

  @type status :: %{String.t() => term()}
  @type inventory :: %{String.t() => term()}

  @doc """
  Enters a new monotonic drain epoch, or returns the active epoch unchanged.

  Requires an operator `:user_session` credential. The PostgreSQL row lock
  serializes against every `verify_not_draining!/0` transaction.
  """
  @spec enter_drain(Credential.t(), map()) :: {:ok, status()} | {:error, term()}
  def enter_drain(credential, attrs \\ %{})

  def enter_drain(%Credential{} = credential, attrs) when is_map(attrs) do
    with :ok <- authorize_operator(credential),
         {:ok, reason} <- normalize_reason(Params.get(attrs, :reason)) do
      Repo.transaction(fn ->
        case ensure_locked_row() do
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

            row |> drain_row() |> status_map()
        end
      end)
    end
  end

  def enter_drain(%Credential{}, _attrs), do: {:error, :invalid_request}
  def enter_drain(_credential, _attrs), do: {:error, :unauthorized_credential_class}

  @doc """
  Exits the active drain epoch. Fails closed when no drain is active.
  """
  @spec exit_drain(Credential.t(), map()) :: {:ok, status()} | {:error, term()}
  def exit_drain(credential, attrs \\ %{})

  def exit_drain(%Credential{} = credential, attrs) when is_map(attrs) do
    with :ok <- authorize_operator(credential) do
      Repo.transaction(fn ->
        case lock_row("FOR UPDATE") do
          nil ->
            Repo.rollback(:cutover_drain_inactive)

          %{state: "inactive"} ->
            Repo.rollback(:cutover_drain_inactive)

          row ->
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

            row |> drain_row() |> status_map()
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
      {:ok, drain_row() |> status_map()}
    end
  end

  def drain_status(_credential), do: {:error, :unauthorized_credential_class}

  @doc """
  Transactional drain guard for every new-work / identity-mutation entry point.

  Must be called inside the caller's `Repo.transaction/1`. Acquires `FOR SHARE`
  on the singleton drain row for the rest of that transaction and rolls back with
  `:cutover_drain_active` while a drain epoch is active (or if the row is missing).
  """
  @spec verify_not_draining!() :: :ok
  def verify_not_draining! do
    case lock_row("FOR SHARE") do
      %{state: "inactive"} -> :ok
      _other -> Repo.rollback(:cutover_drain_active)
    end
  end

  @doc """
  Returns the complete, unpaginated, multi-team affected-fleet inventory bound to
  the active drain epoch. Fails closed with `:cutover_drain_inactive` when no
  drain epoch is active.

  Every unrevoked instance across all teams is included, plus every revoked
  instance still referenced by worktrees, worktree claims, active runs, active
  switch handoffs, or pausing tasks. Control-side residual blockers are listed
  separately and `control_drained` is true only when all four lists are empty.
  """
  @spec inventory(Credential.t()) :: {:ok, inventory()} | {:error, term()}
  def inventory(%Credential{} = credential) do
    with :ok <- authorize_operator(credential) do
      Repo.transaction(fn ->
        case lock_row("FOR SHARE") do
          %{state: "draining"} = drain ->
            build_inventory(drain)

          _other ->
            Repo.rollback(:cutover_drain_inactive)
        end
      end)
    end
  end

  def inventory(_credential), do: {:error, :unauthorized_credential_class}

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
      trimmed == "" -> {:ok, nil}
      String.length(trimmed) <= @max_reason_length -> {:ok, trimmed}
      true -> {:error, :invalid_request}
    end
  end

  defp normalize_reason(_value), do: {:error, :invalid_request}

  defp ensure_locked_row do
    case lock_row("FOR UPDATE") do
      nil ->
        now = Clock.now()

        Repo.insert_all(
          "cutover_drain_state",
          [%{id: 1, state: "inactive", drain_epoch: 0, state_version: 0, inserted_at: now, updated_at: now}],
          on_conflict: :nothing
        )

        lock_row("FOR UPDATE")

      row ->
        row
    end
  end

  defp drain_row, do: normalize_row(select_row())

  # Re-read after a transaction-local update; the row lock is already held.
  defp drain_row(%{}), do: normalize_row(select_row())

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

  defp status_map(nil), do: @inactive_status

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

  # ---------------------------------------------------------------------------
  # Authoritative affected-fleet inventory
  # ---------------------------------------------------------------------------

  defp build_inventory(drain) do
    references = reference_reasons()
    instances = load_affected_instances(references)
    residuals = load_residuals()
    control_drained = Enum.all?(residuals, fn {_name, list} -> list == [] end)

    revision_body = %{
      "drain_id" => drain.drain_id,
      "drain_epoch" => drain.drain_epoch,
      "instances" => instances,
      "residuals" => residuals,
      "control_drained" => control_drained
    }

    revision = revision_body |> CanonicalJson.sha256() |> Base.encode16(case: :lower)

    %{
      "drain" => status_map(drain),
      "drain_id" => drain.drain_id,
      "drain_epoch" => drain.drain_epoch,
      "revision" => revision,
      "control_drained" => control_drained,
      "instance_count" => length(instances),
      "instances" => instances,
      "residuals" => residuals
    }
  end

  defp reference_reasons do
    %{}
    |> add_reasons(instance_ids("worktrees"), "worktree")
    |> add_reasons(instance_ids("worktree_claims"), "worktree_claim")
    |> add_reasons(active_run_instance_ids(), "active_run")
    |> add_handoff_reasons()
    |> add_pausing_task_reasons()
  end

  defp instance_ids(table) do
    Repo.all(
      from(row in table,
        distinct: true,
        select: row.instance_id
      )
    )
  end

  defp active_run_instance_ids do
    Repo.all(
      from(r in "runs",
        where: r.state in ^@active_run_states,
        distinct: true,
        select: r.instance_id
      )
    )
  end

  defp add_reasons(acc, ids, reason) do
    Enum.reduce(ids, acc, &add_reason(&2, &1, reason))
  end

  defp add_reason(acc, nil, _reason), do: acc

  defp add_reason(acc, instance_id, reason) do
    Map.update(acc, instance_id, MapSet.new([reason]), &MapSet.put(&1, reason))
  end

  defp add_handoff_reasons(acc) do
    rows =
      Repo.all(
        from(h in "agent_switch_handoffs",
          join: from_run in "runs",
          on: from_run.id == h.from_run_id,
          left_join: to_run in "runs",
          on: to_run.id == h.to_run_id,
          left_join: worktree in "worktrees",
          on: worktree.id == h.worktree_id,
          left_join: task in "tasks",
          on: task.id == h.task_id,
          where: h.state not in ^@terminal_handoff_states,
          select: %{
            from_instance_id: from_run.instance_id,
            to_instance_id: to_run.instance_id,
            worktree_instance_id: worktree.instance_id,
            task_host_instance_id: task.host_instance_id
          }
        )
      )

    Enum.reduce(rows, acc, fn row, inner ->
      inner
      |> add_reason(row.from_instance_id, "active_switch_handoff")
      |> add_reason(row.to_instance_id, "active_switch_handoff")
      |> add_reason(row.worktree_instance_id, "active_switch_handoff")
      |> add_reason(row.task_host_instance_id, "active_switch_handoff")
    end)
  end

  defp add_pausing_task_reasons(acc) do
    rows =
      Repo.all(
        from(t in "tasks",
          join: paused_run in "runs",
          on: paused_run.id == t.pausing_until_stop_of_run_id,
          where: not is_nil(t.pausing_until_stop_of_run_id),
          select: %{
            host_instance_id: t.host_instance_id,
            run_instance_id: paused_run.instance_id
          }
        )
      )

    Enum.reduce(rows, acc, fn row, inner ->
      inner
      |> add_reason(row.host_instance_id, "pausing_task")
      |> add_reason(row.run_instance_id, "pausing_task")
    end)
  end

  defp load_affected_instances(references) do
    rows =
      Repo.all(
        from(i in "instances",
          join: u in "users",
          on: u.id == i.owner_user_id,
          order_by: [asc: i.id],
          select: %{
            id: i.id,
            team_id: u.team_id,
            instance_kind: i.instance_kind,
            hostname: i.hostname,
            revoked_at: i.revoked_at
          }
        )
      )

    Enum.flat_map(rows, fn row ->
      ref_reasons = references |> Map.get(row.id, MapSet.new()) |> MapSet.to_list()
      revoked? = not is_nil(row.revoked_at)

      if revoked? and ref_reasons == [] do
        []
      else
        reasons = Enum.sort(Enum.uniq([revoked_reason(revoked?) | ref_reasons]))

        [
          %{
            "instance_id" => UUID.string(row.id),
            "team_id" => UUID.string(row.team_id),
            "instance_kind" => row.instance_kind,
            "hostname" => row.hostname,
            "revoked" => revoked?,
            "revoked_at" => Params.iso8601(row.revoked_at),
            "reasons" => reasons
          }
        ]
      end
    end)
  end

  defp revoked_reason(true), do: "revoked"
  defp revoked_reason(false), do: "unrevoked"

  defp load_residuals do
    %{
      "worktree_claims" => load_claim_residuals(),
      "active_runs" => load_active_run_residuals(),
      "active_switch_handoffs" => load_active_switch_residuals(),
      "pausing_tasks" => load_pausing_task_residuals()
    }
  end

  defp load_claim_residuals do
    Repo.all(
      from(c in "worktree_claims",
        where:
          not is_nil(c.owner_run_id) or not is_nil(c.fenced_until_stop_of_run_id) or
            not is_nil(c.active_switch_id),
        order_by: [asc: c.instance_id, asc: c.worktree_id],
        select: %{
          instance_id: c.instance_id,
          worktree_id: c.worktree_id,
          owner_run_id: c.owner_run_id,
          active_switch_id: c.active_switch_id,
          fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
          lock_version: c.lock_version
        }
      )
    )
    |> Enum.map(fn row ->
      reasons =
        []
        |> append_reason(not is_nil(row.owner_run_id), "owner_run")
        |> append_reason(not is_nil(row.fenced_until_stop_of_run_id), "fenced_until_stop_of_run")
        |> append_reason(not is_nil(row.active_switch_id), "active_switch")
        |> Enum.sort()

      %{
        "instance_id" => UUID.string(row.instance_id),
        "worktree_id" => UUID.string(row.worktree_id),
        "owner_run_id" => UUID.string(row.owner_run_id),
        "active_switch_id" => UUID.string(row.active_switch_id),
        "fenced_until_stop_of_run_id" => UUID.string(row.fenced_until_stop_of_run_id),
        "lock_version" => row.lock_version,
        "reasons" => reasons
      }
    end)
  end

  defp append_reason(list, true, reason), do: [reason | list]
  defp append_reason(list, false, _reason), do: list

  defp load_active_run_residuals do
    Repo.all(
      from(r in "runs",
        where: r.state in ^@active_run_states,
        order_by: [asc: r.id],
        select: %{
          id: r.id,
          execution_request_id: r.execution_request_id,
          instance_id: r.instance_id,
          state: r.state,
          generation: r.generation,
          access_mode: r.access_mode
        }
      )
    )
    |> Enum.map(fn row ->
      %{
        "run_id" => UUID.string(row.id),
        "execution_request_id" => UUID.string(row.execution_request_id),
        "instance_id" => UUID.string(row.instance_id),
        "state" => row.state,
        "generation" => row.generation,
        "access_mode" => row.access_mode
      }
    end)
  end

  defp load_active_switch_residuals do
    Repo.all(
      from(h in "agent_switch_handoffs",
        where: h.state not in ^@terminal_handoff_states,
        order_by: [asc: h.switch_id, asc: h.id],
        select: %{
          id: h.id,
          switch_id: h.switch_id,
          task_id: h.task_id,
          worktree_id: h.worktree_id,
          from_run_id: h.from_run_id,
          to_run_id: h.to_run_id,
          state: h.state
        }
      )
    )
    |> Enum.map(fn row ->
      %{
        "handoff_id" => UUID.string(row.id),
        "switch_id" => UUID.string(row.switch_id),
        "task_id" => UUID.string(row.task_id),
        "worktree_id" => UUID.string(row.worktree_id),
        "from_run_id" => UUID.string(row.from_run_id),
        "to_run_id" => UUID.string(row.to_run_id),
        "state" => row.state
      }
    end)
  end

  defp load_pausing_task_residuals do
    Repo.all(
      from(t in "tasks",
        where: not is_nil(t.pausing_until_stop_of_run_id),
        order_by: [asc: t.id],
        select: %{
          id: t.id,
          pausing_until_stop_of_run_id: t.pausing_until_stop_of_run_id,
          host_instance_id: t.host_instance_id
        }
      )
    )
    |> Enum.map(fn row ->
      %{
        "task_id" => UUID.string(row.id),
        "pausing_until_stop_of_run_id" => UUID.string(row.pausing_until_stop_of_run_id),
        "host_instance_id" => UUID.string(row.host_instance_id)
      }
    end)
  end
end
