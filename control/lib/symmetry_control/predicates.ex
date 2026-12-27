defmodule SymmetryControl.Predicates do
  @moduledoc """
  Single Control-side reader for the derived execution predicates.

  Every function reads one of the PostgreSQL views defined by the `0049c`
  migration (`protocol_live_runs`, `protocol_occupied_worktrees`,
  `protocol_pause_satisfied_tasks`, `protocol_resume_allowed_tasks`, and
  `protocol_drain_residuals`) so the UI authority, cutover inventory and runbook
  SQL cannot drift into separate definitions. `drained` additionally requires
  authoritative daemon local journal attestation; these functions expose only
  the Control-side residual result.
  """

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID

  @type resume_check :: :allowed | :unproven_stop | :binding_required | :unresolved_intents

  @spec live?(term()) :: boolean()
  def live?(run_id) do
    with run when is_binary(run) <- canonical_uuid(run_id) do
      Repo.exists?(
        from(l in "protocol_live_runs", where: l.run_id == type(^run, :binary_id))
      )
    else
      _other -> false
    end
  end

  @spec occupied?(term(), term()) :: boolean()
  def occupied?(instance_id, worktree_id) do
    with instance when is_binary(instance) <- canonical_uuid(instance_id),
         worktree when is_binary(worktree) <- canonical_uuid(worktree_id) do
      Repo.exists?(
        from(o in "protocol_occupied_worktrees",
          where:
            o.instance_id == type(^instance, :binary_id) and
              o.worktree_id == type(^worktree, :binary_id)
        )
      )
    else
      _other -> false
    end
  end

  @spec occupied_any_instance?(term()) :: boolean()
  def occupied_any_instance?(worktree_id) do
    with worktree when is_binary(worktree) <- canonical_uuid(worktree_id) do
      Repo.exists?(
        from(o in "protocol_occupied_worktrees",
          where: o.worktree_id == type(^worktree, :binary_id)
        )
      )
    else
      _other -> false
    end
  end

  @doc "Authoritative owner for one worktree, or `nil` when unoccupied."
  @spec occupied_owner(term(), term()) :: {:ok, String.t() | nil} | :error
  def occupied_owner(instance_id, worktree_id) do
    with instance when is_binary(instance) <- canonical_uuid(instance_id),
         worktree when is_binary(worktree) <- canonical_uuid(worktree_id) do
      owner =
        Repo.one(
          from(o in "protocol_occupied_worktrees",
            where:
              o.instance_id == type(^instance, :binary_id) and
                o.worktree_id == type(^worktree, :binary_id),
            order_by: [asc: o.owner_run_id],
            limit: 1,
            select: o.owner_run_id
          )
        )

      {:ok, UUID.string(owner)}
    else
      _other -> :error
    end
  end

  @spec pause_satisfied?(term()) :: boolean()
  def pause_satisfied?(task_id) do
    with task when is_binary(task) <- canonical_uuid(task_id) do
      Repo.exists?(
        from(p in "protocol_pause_satisfied_tasks",
          where: p.task_id == type(^task, :binary_id)
        )
      )
    else
      _other -> false
    end
  end

  @spec live_writer_for_task?(term()) :: boolean()
  def live_writer_for_task?(task_id) do
    with task when is_binary(task) <- canonical_uuid(task_id) do
      Repo.exists?(
        from(l in "protocol_live_runs",
          where:
            l.task_id == type(^task, :binary_id) and l.access_mode == "writer"
        )
      )
    else
      _other -> false
    end
  end

  @spec occupied_task_worktree?(map()) :: boolean()
  def occupied_task_worktree?(%{worktree_id: worktree_id}) when is_binary(worktree_id) do
    occupied_any_instance?(worktree_id)
  end

  def occupied_task_worktree?(_task), do: false

  @spec unresolved_effects?(term()) :: boolean()
  def unresolved_effects?(task_id) do
    with task when is_binary(task) <- canonical_uuid(task_id) do
      Repo.exists?(
        from(g in "gdd_stage_intents",
          where:
            g.task_id == type(^task, :binary_id) and
              g.state in ["dispatch_admitted", "running", "potentially_issued", "unknown_needs_readback"]
        )
      ) or
        Repo.exists?(
          from(r in "pr_review_requests",
            where:
              r.task_id == type(^task, :binary_id) and
                r.state in ["dispatch_admitted", "potentially_issued", "unknown_needs_readback"]
          )
        )
    else
      _other -> false
    end
  end

  @spec resume_allowed?(term()) :: boolean()
  def resume_allowed?(task_id) do
    with task when is_binary(task) <- canonical_uuid(task_id) do
      Repo.exists?(
        from(r in "protocol_resume_allowed_tasks",
          where: r.task_id == type(^task, :binary_id)
        )
      )
    else
      _other -> false
    end
  end

  @doc "Preserves `Gdd.resume_gdd/3` refusal order while sharing the derived predicates."
  @spec resume_check(map()) :: resume_check()
  def resume_check(task) do
    cond do
      not pause_satisfied?(task.id) or live_writer_for_task?(task.id) or
          occupied_task_worktree?(task) ->
        :unproven_stop

      not Tasks.bound?(task) ->
        :binding_required

      unresolved_effects?(task.id) or not resume_allowed?(task.id) ->
        :unresolved_intents

      true ->
        :allowed
    end
  end

  @doc "Representative blocking writer Run for each Task whose pause barrier is open."
  @spec pausing_tasks() :: [map()]
  def pausing_tasks do
    Repo.all(
      from(u in "protocol_unstopped_writer_runs",
        join: t in "tasks",
        on: t.id == u.task_id,
        where: not is_nil(u.task_id),
        order_by: [asc: t.id, asc: u.run_id],
        select: %{
          task_id: t.id,
          host_instance_id: t.host_instance_id,
          run_id: u.run_id,
          run_instance_id: u.instance_id
        }
      )
    )
    |> Enum.reduce(%{}, fn row, acc ->
      Map.put_new(acc, row.task_id, %{
        task_id: UUID.string(row.task_id),
        host_instance_id: UUID.string(row.host_instance_id),
        run_id: UUID.string(row.run_id),
        run_instance_id: UUID.string(row.run_instance_id)
      })
    end)
    |> Map.values()
    |> Enum.sort_by(& &1.task_id)
  end

  @spec drain_residuals() :: map()
  def drain_residuals do
    Repo.one(
      from d in "protocol_drain_residuals",
        select: %{
          live_runs: d.live_runs,
          occupied_worktrees: d.occupied_worktrees,
          open_claims: d.open_claims,
          pausing_tasks: d.pausing_tasks,
          active_switch_handoffs: d.active_switch_handoffs,
          active_relay_transfers: d.active_relay_transfers,
          unsettled_gdd_intents: d.unsettled_gdd_intents,
          unsettled_pr_reviews: d.unsettled_pr_reviews,
          control_drained: d.control_drained
        }
    )
  end

  @spec control_drained?() :: boolean()
  def control_drained? do
    case drain_residuals() do
      %{control_drained: true} -> true
      _other -> false
    end
  end

  defp canonical_uuid(value) do
    case UUID.dump_or_nil(value) do
      nil -> nil
      binary -> UUID.string(binary)
    end
  end
end
