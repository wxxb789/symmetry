defmodule SymmetryControl.Cutover.Inventory do
  @moduledoc """
  Builds the authoritative affected-fleet inventory inside the caller's
  REPEATABLE READ transaction.

  The returned revision digest binds the active drain epoch to every authoritative
  input: the drain row (`state_version` included), all affected instances, every
  residual blocker list, and deterministic row coordinates for worktrees/claims,
  runs, switch handoffs, tasks, relay transfers, GDD stage intents, and PR review
  requests so a create-then-settle ABA cycle still changes the revision.
  """

  import Ecto.Query

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Worktrees.RunStops

  require RunStops

  @active_run_states ["claimed", "running", "stopping"]
  @terminal_handoff_states ["completed", "aborted", "superseded"]
  @relay_active_states ["reserved", "rolling_back"]
  @gdd_unsettled_states ["dispatch_admitted", "running", "potentially_issued", "unknown_needs_readback"]
  @pr_review_unsettled_states ["dispatch_admitted", "potentially_issued", "unknown_needs_readback"]

  @spec build(map(), map()) :: map()
  def build(_drain, status) do
    references = reference_reasons()
    instances = load_affected_instances(references)
    residuals = load_residuals()
    control_drained = Enum.all?(Map.values(residuals), &(&1 == []))

    revision =
      %{
        "drain" => status,
        "instances" => instances,
        "residuals" => residuals,
        "control_drained" => control_drained,
        "worktree_states" => worktree_revision_states(),
        "run_states" => run_revision_states(),
        "switch_handoff_states" => switch_handoff_revision_states(),
        "task_states" => task_revision_states(),
        "relay_transfer_states" => relay_transfer_revision_states(),
        "gdd_intent_states" => gdd_intent_revision_states(),
        "pr_review_states" => pr_review_revision_states()
      }
      |> CanonicalJson.sha256()
      |> Base.encode16(case: :lower)

    %{
      "drain" => status,
      "drain_id" => status["drain_id"],
      "drain_epoch" => status["drain_epoch"],
      "revision" => revision,
      "control_drained" => control_drained,
      "instance_count" => length(instances),
      "instances" => instances,
      "residuals" => residuals
    }
  end

  # ---------------------------------------------------------------------------
  # Affected-instance references
  # ---------------------------------------------------------------------------

  defp reference_reasons do
    %{}
    |> add_reasons(instance_ids("worktrees"), "worktree")
    |> add_reasons(instance_ids("worktree_claims"), "worktree_claim")
    |> add_reasons(active_run_instance_ids(), "active_run")
    |> add_handoff_reasons()
    |> add_pausing_task_reasons()
    |> add_reasons(active_relay_instance_ids(), "active_relay_transfer")
    |> add_reasons(unsettled_gdd_intent_instance_ids(), "unsettled_gdd_intent")
    |> add_reasons(unsettled_pr_review_instance_ids(), "unsettled_pr_review")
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

  defp active_relay_instance_ids do
    Repo.all(
      from(t in "worktree_relay_transfers",
        where: t.state in ^@relay_active_states,
        select: {t.source_instance_id, t.target_instance_id}
      )
    )
    |> Enum.flat_map(&Tuple.to_list/1)
  end

  defp unsettled_gdd_intent_instance_ids do
    Repo.all(
      from(g in "gdd_stage_intents",
        left_join: r in "runs",
        on: r.id == g.admitted_run_id,
        where: g.state in ^@gdd_unsettled_states,
        select: {g.admitted_instance_id, r.instance_id}
      )
    )
    |> Enum.flat_map(&Tuple.to_list/1)
  end

  defp unsettled_pr_review_instance_ids do
    Repo.all(
      from(r in "pr_review_requests",
        where: r.state in ^@pr_review_unsettled_states,
        select: {r.admitted_instance_id, r.assigned_poster_instance_id}
      )
    )
    |> Enum.flat_map(&Tuple.to_list/1)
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
          left_join: from_run in "runs",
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
          left_join: paused_run in "runs",
          on: paused_run.id == t.pausing_until_stop_of_run_id,
          where: RunStops.pause_blocked(t.pausing_until_stop_of_run_id, t.pausing_until_stop_of_launch_id),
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

  # ---------------------------------------------------------------------------
  # Residual blockers
  # ---------------------------------------------------------------------------

  defp load_residuals do
    %{
      "worktree_claims" => load_claim_residuals(),
      "active_runs" => load_active_run_residuals(),
      "active_switch_handoffs" => load_active_switch_residuals(),
      "pausing_tasks" => load_pausing_task_residuals(),
      "active_relay_transfers" => load_active_relay_residuals(),
      "unsettled_gdd_intents" => load_unsettled_gdd_intent_residuals(),
      "unsettled_pr_reviews" => load_unsettled_pr_review_residuals()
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
        where: RunStops.pause_blocked(t.pausing_until_stop_of_run_id, t.pausing_until_stop_of_launch_id),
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

  defp load_active_relay_residuals do
    Repo.all(
      from(t in "worktree_relay_transfers",
        where: t.state in ^@relay_active_states,
        order_by: [asc: t.id],
        select: %{
          id: t.id,
          task_id: t.task_id,
          workroom_id: t.workroom_id,
          source_instance_id: t.source_instance_id,
          source_worktree_id: t.source_worktree_id,
          target_instance_id: t.target_instance_id,
          verified_target_worktree_id: t.verified_target_worktree_id,
          state: t.state
        }
      )
    )
    |> Enum.map(fn row ->
      %{
        "transfer_id" => UUID.string(row.id),
        "task_id" => UUID.string(row.task_id),
        "workroom_id" => UUID.string(row.workroom_id),
        "source_instance_id" => UUID.string(row.source_instance_id),
        "source_worktree_id" => UUID.string(row.source_worktree_id),
        "target_instance_id" => UUID.string(row.target_instance_id),
        "verified_target_worktree_id" => UUID.string(row.verified_target_worktree_id),
        "state" => row.state
      }
    end)
  end

  defp load_unsettled_gdd_intent_residuals do
    Repo.all(
      from(g in "gdd_stage_intents",
        where: g.state in ^@gdd_unsettled_states,
        order_by: [asc: g.id],
        select: %{
          id: g.id,
          task_id: g.task_id,
          stage: g.stage,
          action_key: g.action_key,
          state: g.state,
          admitted_instance_id: g.admitted_instance_id,
          admitted_run_id: g.admitted_run_id
        }
      )
    )
    |> Enum.map(fn row ->
      %{
        "intent_id" => UUID.string(row.id),
        "task_id" => UUID.string(row.task_id),
        "stage" => row.stage,
        "action_key" => row.action_key,
        "state" => row.state,
        "admitted_instance_id" => UUID.string(row.admitted_instance_id),
        "admitted_run_id" => UUID.string(row.admitted_run_id)
      }
    end)
  end

  defp load_unsettled_pr_review_residuals do
    Repo.all(
      from(r in "pr_review_requests",
        where: r.state in ^@pr_review_unsettled_states,
        order_by: [asc: r.id],
        select: %{
          id: r.id,
          task_id: r.task_id,
          action_key: r.action_key,
          state: r.state,
          admitted_instance_id: r.admitted_instance_id,
          assigned_poster_instance_id: r.assigned_poster_instance_id
        }
      )
    )
    |> Enum.map(fn row ->
      %{
        "request_id" => UUID.string(row.id),
        "task_id" => UUID.string(row.task_id),
        "action_key" => row.action_key,
        "state" => row.state,
        "admitted_instance_id" => UUID.string(row.admitted_instance_id),
        "assigned_poster_instance_id" => UUID.string(row.assigned_poster_instance_id)
      }
    end)
  end

  # ---------------------------------------------------------------------------
  # Revision evidence (sensitive to create+settle ABA cycles)
  # ---------------------------------------------------------------------------

  defp worktree_revision_states do
    Repo.all(
      from(w in "worktrees",
        left_join: c in "worktree_claims",
        on: c.worktree_id == w.id and c.instance_id == w.instance_id,
        order_by: [asc: w.instance_id, asc: w.id],
        select: %{
          instance_id: w.instance_id,
          worktree_id: w.id,
          local_worktree_id: w.local_worktree_id,
          git_common_dir_fs_id: w.git_common_dir_fs_id,
          display_path: w.display_path,
          registration_version: w.registration_version,
          lock_version: coalesce(c.lock_version, 0),
          stopped: fragment("EXISTS (SELECT 1 FROM run_stops s WHERE s.worktree_id = ?)", w.id),
          owner_run_id: c.owner_run_id,
          active_switch_id: c.active_switch_id,
          fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id
        }
      )
    )
    |> Enum.map(&revision_row(&1, [:instance_id, :worktree_id, :owner_run_id, :active_switch_id, :fenced_until_stop_of_run_id]))
  end

  defp run_revision_states do
    Repo.all(
      from(r in "runs",
        order_by: [asc: r.id],
        select: %{
          id: r.id,
          execution_request_id: r.execution_request_id,
          instance_id: r.instance_id,
          state: r.state,
          generation: r.generation,
          updated_at: r.updated_at
        }
      )
    )
    |> Enum.map(&revision_row(&1, [:id, :execution_request_id, :instance_id]))
  end

  defp switch_handoff_revision_states do
    Repo.all(
      from(h in "agent_switch_handoffs",
        order_by: [asc: h.id],
        select: %{
          id: h.id,
          switch_id: h.switch_id,
          task_id: h.task_id,
          worktree_id: h.worktree_id,
          from_run_id: h.from_run_id,
          to_run_id: h.to_run_id,
          state: h.state,
          updated_at: h.updated_at
        }
      )
    )
    |> Enum.map(&revision_row(&1, [:id, :switch_id, :task_id, :worktree_id, :from_run_id, :to_run_id]))
  end

  defp task_revision_states do
    Repo.all(
      from(t in "tasks",
        order_by: [asc: t.id],
        select: %{
          id: t.id,
          host_instance_id: t.host_instance_id,
          worktree_id: t.worktree_id,
          pausing_until_stop_of_run_id: t.pausing_until_stop_of_run_id,
          pausing_until_stop_of_launch_id: t.pausing_until_stop_of_launch_id,
          state: t.state,
          mode_generation: t.mode_generation,
          lock_version: t.lock_version,
          updated_at: t.updated_at
        }
      )
    )
    |> Enum.map(&revision_row(&1, [:id, :host_instance_id, :worktree_id, :pausing_until_stop_of_run_id]))
  end

  defp relay_transfer_revision_states do
    Repo.all(
      from(t in "worktree_relay_transfers",
        order_by: [asc: t.id],
        select: %{
          id: t.id,
          task_id: t.task_id,
          state: t.state,
          source_instance_id: t.source_instance_id,
          target_instance_id: t.target_instance_id,
          verified_target_worktree_id: t.verified_target_worktree_id,
          updated_at: t.updated_at
        }
      )
    )
    |> Enum.map(&revision_row(&1, [:id, :task_id, :source_instance_id, :target_instance_id, :verified_target_worktree_id]))
  end

  defp gdd_intent_revision_states do
    Repo.all(
      from(g in "gdd_stage_intents",
        order_by: [asc: g.id],
        select: %{
          id: g.id,
          task_id: g.task_id,
          stage: g.stage,
          state: g.state,
          admitted_instance_id: g.admitted_instance_id,
          admitted_run_id: g.admitted_run_id,
          updated_at: g.updated_at
        }
      )
    )
    |> Enum.map(&revision_row(&1, [:id, :task_id, :admitted_instance_id, :admitted_run_id]))
  end

  defp pr_review_revision_states do
    Repo.all(
      from(r in "pr_review_requests",
        order_by: [asc: r.id],
        select: %{
          id: r.id,
          task_id: r.task_id,
          state: r.state,
          assigned_poster_instance_id: r.assigned_poster_instance_id,
          admitted_instance_id: r.admitted_instance_id,
          updated_at: r.updated_at
        }
      )
    )
    |> Enum.map(&revision_row(&1, [:id, :task_id, :assigned_poster_instance_id, :admitted_instance_id]))
  end

  defp revision_row(row, uuid_keys) do
    Map.new(row, fn {key, value} ->
      converted =
        cond do
          key in uuid_keys -> UUID.string(value)
          match?(%DateTime{}, value) -> Params.iso8601(value)
          match?(%NaiveDateTime{}, value) -> Params.iso8601(value)
          true -> value
        end

      {Atom.to_string(key), converted}
    end)
  end
end
