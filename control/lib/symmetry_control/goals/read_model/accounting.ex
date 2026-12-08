defmodule SymmetryControl.Goals.ReadModel.Accounting do
  @moduledoc false

  alias SymmetryControl.Goals.ReadModel.Support

  def accounting_projection(projection) do
    usage_summary = effective_usage_summary(projection)

    %{
      held_microusd:
        projection.reservations
        |> Enum.filter(&(Support.map_value(&1, :state) == "held"))
        |> Enum.map(&Support.map_value(&1, :reserved_microusd, 0))
        |> Enum.sum()
        |> Support.microusd_wire_value(),
      unknown_reservation_count: Enum.count(projection.reservations, &(Support.map_value(&1, :state) == "unknown")),
      settled_reservation_count: Enum.count(projection.reservations, &(Support.map_value(&1, :state) == "settled")),
      released_reservation_count: Enum.count(projection.reservations, &(Support.map_value(&1, :state) == "released")),
      usage_records: length(projection.usage),
      usage_leaf_count: usage_summary.usage_leaf_count,
      known_usage_cost_microusd: Support.microusd_wire_value(usage_summary.known_cost_microusd),
      usage_cost_microusd:
        if(usage_summary.unknown_usage_count == 0,
          do: Support.microusd_wire_value(usage_summary.known_cost_microusd)
        ),
      usage_cost_unknown?: usage_summary.unknown_usage_count > 0,
      unknown_usage_count: usage_summary.unknown_usage_count
    }
  end

  def budget_blocker(projection) do
    policy = Support.map_value(projection.revision, :execution_policy, %{})
    limit = Support.value(policy, :budget_limit_microusd)
    strict? = Support.value(policy, :budget_mode) == "strict"

    if is_integer(limit) do
      usage_summary = effective_usage_summary(projection)

      held =
        Enum.reduce(projection.reservations, 0, fn reservation, held_total ->
          state = Support.map_value(reservation, :state)
          reserved = Support.map_value(reservation, :reserved_microusd, 0) || 0
          if state in ["held", "unknown"], do: held_total + reserved, else: held_total
        end)

      spent = usage_summary.known_cost_microusd

      committed =
        spent +
          Enum.reduce(projection.reservations, 0, fn reservation, total ->
            task_id = Support.map_value(reservation, :task_id)
            state = Support.map_value(reservation, :state)
            reserved = Support.map_value(reservation, :reserved_microusd, 0) || 0
            known_for_task = Map.get(usage_summary.known_by_task, task_id, 0)

            liability? =
              state in ["held", "unknown"] or
                (state == "settled" and MapSet.member?(usage_summary.unknown_task_ids, task_id))

            if liability?, do: total + max(reserved - known_for_task, 0), else: total
          end)

      unknown_reservations =
        Enum.count(projection.reservations, &(Support.map_value(&1, :state) == "unknown"))

      unknown_usage? = usage_summary.unknown_usage_count > 0

      if committed >= limit or (strict? and (unknown_reservations > 0 or unknown_usage?)) do
        %{
          reason: "budget_blocked",
          count: 1,
          details: [
            %{
              limit_microusd: Support.microusd_wire_value(limit),
              reserved_microusd: Support.microusd_wire_value(held),
              spent_microusd: Support.microusd_wire_value(spent),
              committed_microusd: Support.microusd_wire_value(committed),
              unknown_reservation_count: unknown_reservations,
              unknown_usage?: unknown_usage?
            }
          ]
        }
      end
    end
  end

  defp effective_usage_summary(projection) do
    task_id_by_run =
      Map.new(projection.runs, &{Support.map_value(&1, :id), Support.map_value(&1, :task_id)})

    goal_task_ids =
      projection.tasks
      |> Enum.filter(&Support.goal_task?/1)
      |> MapSet.new(&Support.map_value(&1, :id))

    leaves =
      projection.usage
      |> latest_usage()
      |> Enum.flat_map(fn row ->
        with task_id when is_binary(task_id) <-
               Map.get(task_id_by_run, Support.map_value(row, :run_id)),
             true <- MapSet.member?(goal_task_ids, task_id) do
          [%{task_id: task_id, row: row}]
        else
          _ -> []
        end
      end)

    leaves_by_run = MapSet.new(leaves, &Support.map_value(&1.row, :run_id))

    missing_terminal_task_ids =
      projection.runs
      |> Enum.filter(fn run ->
        task_id = Support.map_value(run, :task_id)

        MapSet.member?(goal_task_ids, task_id) and
          Support.map_value(run, :state) in Support.accounting_terminal_run_states() and
          not MapSet.member?(leaves_by_run, Support.map_value(run, :id))
      end)
      |> Enum.map(&Support.map_value(&1, :task_id))

    known_by_task =
      Enum.reduce(leaves, %{}, fn %{task_id: task_id, row: row}, totals ->
        case Support.map_value(row, :cost_microusd) do
          cost when is_integer(cost) -> Map.update(totals, task_id, cost, &(&1 + cost))
          _ -> totals
        end
      end)

    known_cost_microusd = known_by_task |> Map.values() |> Enum.sum()

    unknown_leaf_task_ids =
      leaves
      |> Enum.filter(&is_nil(Support.map_value(&1.row, :cost_microusd)))
      |> Enum.map(& &1.task_id)

    unknown_leaf_count = Enum.count(leaves, &is_nil(Support.map_value(&1.row, :cost_microusd)))

    %{
      known_by_task: known_by_task,
      known_cost_microusd: known_cost_microusd,
      unknown_usage_count: unknown_leaf_count + length(missing_terminal_task_ids),
      unknown_task_ids: MapSet.new(unknown_leaf_task_ids ++ missing_terminal_task_ids),
      usage_leaf_count: length(leaves)
    }
  end

  defp latest_usage(usage) do
    run_by_usage_id =
      Map.new(usage, fn row ->
        {Support.map_value(row, :id), Support.map_value(row, :run_id)}
      end)

    superseded_ids =
      usage
      |> Enum.flat_map(fn row ->
        id = Support.map_value(row, :id)
        run_id = Support.map_value(row, :run_id)
        supersedes_id = Support.map_value(row, :supersedes_id)

        if is_nil(supersedes_id) or Support.same_uuid?(id, supersedes_id) or
             Map.get(run_by_usage_id, supersedes_id) != run_id,
           do: [],
           else: [supersedes_id]
      end)
      |> MapSet.new()

    usage
    |> Enum.reject(&MapSet.member?(superseded_ids, Support.map_value(&1, :id)))
    |> Enum.sort_by(fn row ->
      {
        Support.map_value(row, :run_id),
        Support.map_value(row, :inserted_at),
        Support.map_value(row, :id)
      }
    end)
    |> Enum.reduce(%{}, fn row, acc ->
      key = {Support.map_value(row, :run_id), Support.map_value(row, :usage_key)}
      Map.put(acc, key, row)
    end)
    |> Map.values()
  end
end
