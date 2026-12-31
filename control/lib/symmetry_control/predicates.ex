defmodule SymmetryControl.Predicates do
  @moduledoc """
  Single Control-side reader for the derived execution predicates.

  Every derived decision reads the PostgreSQL views of the schema baseline
  (`protocol_live_runs`, `protocol_occupied_worktrees`,
  `protocol_pause_satisfied_tasks`, `protocol_resume_allowed_tasks` and
  `protocol_drain_residuals`) so the UI authority and every decision cannot drift into separate definitions. These functions
  expose the Control-side result only.
  """

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID

  @type resume_check :: :allowed | :unproven_stop | :binding_required | :unresolved_intents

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
    case canonical_uuid(task_id) do
      task when is_binary(task) ->
        Repo.exists?(
          from(p in "protocol_pause_satisfied_tasks",
            where: p.task_id == type(^task, :binary_id)
          )
        )

      _other ->
        false
    end
  end

  @doc "Control-side drain diagnostic: what is still open. Read-only; no decision depends on it."
  @spec drain_residuals() :: map()
  def drain_residuals do
    Repo.one!(
      from(d in "protocol_drain_residuals",
        select:
          map(d, [
            :live_runs,
            :occupied_worktrees,
            :open_claims,
            :pausing_tasks,
            :active_switch_handoffs,
            :active_relay_transfers,
            :unsettled_gdd_intents,
            :unsettled_pr_reviews,
            :control_drained
          ])
      )
    )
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

  defp live_writer_for_task?(task_id) do
    Repo.exists?(
      from(l in "protocol_live_runs",
        where: l.task_id == type(^task_id, :binary_id) and l.access_mode == "writer"
      )
    )
  end

  defp occupied_task_worktree?(%{worktree_id: worktree_id}) when is_binary(worktree_id) do
    Repo.exists?(from(o in "protocol_occupied_worktrees", where: o.worktree_id == type(^worktree_id, :binary_id)))
  end

  defp occupied_task_worktree?(_task), do: false

  defp unresolved_effects?(task_id) do
    Repo.exists?(
      from(g in "gdd_stage_intents",
        where:
          g.task_id == type(^task_id, :binary_id) and
            g.state in ["dispatch_admitted", "running", "potentially_issued", "unknown_needs_readback"]
      )
    ) or
      Repo.exists?(
        from(r in "pr_review_requests",
          where:
            r.task_id == type(^task_id, :binary_id) and
              r.state in ["dispatch_admitted", "potentially_issued", "unknown_needs_readback"]
        )
      )
  end

  defp resume_allowed?(task_id) do
    Repo.exists?(from(r in "protocol_resume_allowed_tasks", where: r.task_id == type(^task_id, :binary_id)))
  end

  defp canonical_uuid(value) do
    case UUID.dump_or_nil(value) do
      nil -> nil
      binary -> UUID.string(binary)
    end
  end
end
