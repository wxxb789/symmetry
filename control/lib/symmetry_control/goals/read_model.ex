defmodule SymmetryControl.Goals.ReadModel do
  @moduledoc """
  Read-only projections for the durable Goal records.

  This module deliberately does not use WorkItem board state, model narration, or
  in-memory process state as evidence of progress. Accepted work is derived from
  immutable `WorkOutcome` receipts bound to the current Goal revision and subject.
  Task and Run state is exposed separately as execution information.
  """

  import Ecto.Query

  alias SymmetryControl.Goals.ContextSnapshot
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.GoalBudgetReservation
  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Goals.GoalExternalWait
  alias SymmetryControl.Goals.ReadModel.Accounting
  alias SymmetryControl.Goals.ReadModel.Blockers
  alias SymmetryControl.Goals.ReadModel.Completion
  alias SymmetryControl.Goals.ReadModel.Records
  alias SymmetryControl.Goals.ReadModel.Support
  alias SymmetryControl.Goals.RunEvidence
  alias SymmetryControl.Goals.RunUsage
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Runtime
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo

  # Loaded goal-revision context: `current_*` fields hold current-revision subsets; the
  # unfiltered lists stay unfiltered for the passes that must see every revision.
  defmodule Projection do
    @moduledoc false

    defstruct [
      :goal,
      :current_revision,
      :revision,
      :work_items,
      :dependencies,
      :outcomes,
      :decisions,
      :tasks,
      :runs,
      :current_work_items,
      :current_dependencies,
      :current_outcomes,
      :current_work_item_ids,
      :current_tasks,
      :current_runs,
      :accepted,
      :current_work_items_by_id,
      :tasks_by_id,
      :runs_by_id,
      :evidence,
      :reservations,
      :usage,
      :runtimes,
      :external_waits,
      :automatic_admission_blocked_events,
      :automatic_reconciliation_deferred_events,
      :task_settled_events,
      :settled_receipts,
      :execution,
      :graph
    ]
  end

  @event_limit 100
  @attention_limit 100

  @doc "Fetch and project one Goal from durable records."
  @spec fetch(Ecto.UUID.t() | Goal.t(), keyword()) :: {:ok, map()} | {:error, :not_found}
  def fetch(goal_or_id, opts \\ [])

  def fetch(%Goal{} = goal, opts), do: {:ok, project(goal, load_data(goal, opts))}

  def fetch(goal_id, opts) do
    repo = Keyword.get(opts, :repo, Repo)

    case repo.get(Goal, goal_id) do
      nil -> {:error, :not_found}
      goal -> {:ok, project(goal, load_data(goal, opts))}
    end
  end

  @doc "Build a Goal projection from a Goal struct/map and optional related rows."
  @spec project(map(), map() | keyword()) :: map()
  def project(goal, related \\ %{})

  def project(goal, related) when is_list(related), do: project(goal, Map.new(related))

  def project(goal, related) when is_map(goal) and is_map(related) do
    projection = build_projection(goal, related)
    goal = projection.goal
    state = Support.map_value(goal, :state, "draft")

    blockers = Blockers.blockers(projection)
    settlement_attention = Blockers.settlement_attention(projection)
    completion = Completion.completion_projection(projection)
    current_rev = projection.current_revision

    %{
      id: Support.map_value(goal, :id),
      project_id: Support.map_value(goal, :project_id),
      title: Support.map_value(goal, :title),
      state: state,
      current_revision: projection.current_revision,
      next_wake_at: Support.map_value(goal, :next_wake_at),
      updated_at: Support.map_value(goal, :updated_at),
      version: Support.map_value(goal, :operator_version),
      lifecycle: Records.lifecycle_projection(state),
      revision: Records.revision_projection(projection.revision),
      blockers: blockers,
      blocker_reasons: Enum.map(blockers, & &1.reason),
      settlement_attention: settlement_attention,
      attention_reasons: settlement_attention |> Enum.map(& &1.settlement) |> Enum.uniq(),
      completion: completion,
      allowed_actions: Completion.allowed_actions(state, projection, completion),
      work_items: Enum.map(projection.current_work_items, &Records.item_projection(projection, &1)),
      graph: projection.graph,
      decisions: Enum.map(projection.decisions, &Records.decision_projection(&1, current_rev)),
      accepted_outcomes: projection.accepted |> Map.values() |> Enum.map(&Records.outcome_projection/1),
      execution: Records.goal_execution_projection(projection.current_tasks, projection.current_runs),
      planning:
        Records.planning_execution_projection(
          projection.current_tasks,
          projection.current_runs,
          projection.runtimes
        ),
      accounting: Accounting.accounting_projection(projection),
      external_waits:
        projection.external_waits
        |> Enum.filter(&(Support.map_value(&1, :goal_revision) == projection.current_revision))
        |> Enum.map(&Records.external_wait_projection/1),
      history: %{
        work_items:
          projection.work_items
          |> Enum.reject(&MapSet.member?(projection.current_work_item_ids, Support.map_value(&1, :id)))
          |> Enum.map(&Records.historical_work_item_projection/1),
        dependencies:
          projection.dependencies
          |> Enum.reject(&current_dependency?(&1, projection.current_work_item_ids))
          |> Enum.map(&Records.dependency_projection/1),
        outcomes:
          projection.outcomes
          |> Enum.reject(&current_outcome?(&1, projection.current_revision, projection.current_work_item_ids))
          |> Enum.map(&Records.outcome_projection/1),
        external_waits:
          projection.external_waits
          |> Enum.reject(&(Support.map_value(&1, :goal_revision) == projection.current_revision))
          |> Enum.map(&Records.external_wait_projection/1)
      },
      source: :durable_records
    }
  end

  defp build_projection(goal, related) do
    goal = Support.map_value(goal, :goal, goal)
    current_revision = Support.map_value(goal, :current_revision)
    revisions = records(related, :revisions, Support.map_value(goal, :revisions, []))
    work_items = records(related, :work_items, Support.map_value(goal, :work_items, []))
    dependencies = records(related, :dependencies, Support.map_value(goal, :dependencies, []))
    outcomes = records(related, :outcomes, Support.map_value(goal, :outcomes, []))
    decisions = records(related, :decisions, Support.map_value(goal, :decisions, []))
    tasks = records(related, :tasks, [])
    runs = records(related, :runs, [])
    evidence = records(related, :evidence, [])
    reservations = records(related, :reservations, [])
    usage = records(related, :usage, [])
    runtimes = records(related, :runtimes, [])
    external_waits = records(related, :external_waits, [])
    task_settled_events = records(related, :task_settled_events, records(related, :events, []))

    automatic_admission_blocked_events =
      records(related, :automatic_admission_blocked_events, records(related, :events, []))

    automatic_reconciliation_deferred_events =
      records(related, :automatic_reconciliation_deferred_events, records(related, :events, []))

    current_work_items = current_revision_work_items(work_items, current_revision)
    current_work_item_ids = MapSet.new(Enum.map(current_work_items, &Support.map_value(&1, :id)))
    current_dependencies = current_revision_dependencies(dependencies, current_work_item_ids)

    current_outcomes =
      current_revision_outcomes(outcomes, current_revision, current_work_item_ids)

    current_tasks = current_goal_tasks(tasks, current_work_item_ids, current_revision)
    current_task_ids = MapSet.new(Enum.map(current_tasks, &Support.map_value(&1, :id)))

    current_runs =
      Enum.filter(runs, &MapSet.member?(current_task_ids, Support.map_value(&1, :task_id)))

    accepted = accepted_outcomes(current_outcomes)

    execution =
      Records.execution_by_work_item(current_work_items, current_tasks, current_runs, runtimes)

    graph =
      Records.graph_projection(current_work_items, current_dependencies, accepted, current_revision)

    projection = %Projection{
      goal: goal,
      current_revision: current_revision,
      revision: current_revision_record(revisions, current_revision),
      work_items: work_items,
      dependencies: dependencies,
      outcomes: outcomes,
      decisions: decisions,
      tasks: tasks,
      runs: runs,
      current_work_items: current_work_items,
      current_dependencies: current_dependencies,
      current_outcomes: current_outcomes,
      current_work_item_ids: current_work_item_ids,
      current_tasks: current_tasks,
      current_runs: current_runs,
      accepted: accepted,
      current_work_items_by_id: Map.new(current_work_items, &{Support.map_value(&1, :id), &1}),
      tasks_by_id: Map.new(tasks, &{Support.map_value(&1, :id), &1}),
      runs_by_id: Map.new(runs, &{Support.map_value(&1, :id), &1}),
      evidence: evidence,
      reservations: reservations,
      usage: usage,
      runtimes: runtimes,
      external_waits: external_waits,
      automatic_admission_blocked_events: automatic_admission_blocked_events,
      automatic_reconciliation_deferred_events: automatic_reconciliation_deferred_events,
      task_settled_events: task_settled_events,
      execution: execution,
      graph: graph
    }

    %{projection | settled_receipts: Blockers.current_task_settlements(projection)}
  end

  @doc "List compact, ordered Goal audit events without exposing raw payloads."
  @spec events(Ecto.UUID.t() | Goal.t(), keyword()) :: {:ok, map()} | {:error, :not_found}
  def events(goal_or_id, opts \\ [])

  def events(%Goal{id: goal_id}, opts), do: events(goal_id, opts)

  def events(goal_id, opts) do
    repo = Keyword.get(opts, :repo, Repo)
    limit = bounded_limit(Keyword.get(opts, :limit, @event_limit), @event_limit)
    after_sequence = Keyword.get(opts, :after)

    query =
      from event in GoalEvent,
        where: event.goal_id == ^goal_id,
        order_by: [asc: event.sequence, asc: event.id],
        limit: ^(limit + 1)

    query =
      if is_integer(after_sequence),
        do: where(query, [event], event.sequence > ^after_sequence),
        else: query

    case repo.get(Goal, goal_id) do
      nil ->
        {:error, :not_found}

      _goal ->
        rows = repo.all(query)
        {page, rest} = Enum.split(rows, limit)

        next_after =
          if rest == [], do: nil, else: page |> List.last() |> Support.map_value(:sequence)

        {:ok, %{entries: Enum.map(page, &Records.event_projection/1), next_after: next_after}}
    end
  end

  @doc "Return the dependency graph for a Goal, using accepted receipts for edge satisfaction."
  @spec graph(Ecto.UUID.t() | map(), keyword()) :: {:ok, map()} | {:error, :not_found}
  def graph(goal_or_projection, opts \\ [])

  def graph(%{graph: graph}, _opts) when is_map(graph), do: {:ok, graph}

  def graph(%Goal{} = goal, opts), do: graph(project(goal, load_data(goal, opts)), opts)

  def graph(goal_id, opts) do
    case fetch(goal_id, opts) do
      {:ok, projection} -> {:ok, projection.graph}
      error -> error
    end
  end

  @doc "Return a compact attention feed for Goals and their durable blockers."
  @spec attention(keyword() | map()) :: {:ok, map()} | {:error, term()}
  def attention(opts \\ [])

  def attention(opts) when is_map(opts), do: attention(normalize_options(opts))

  def attention(opts) when is_list(opts) do
    repo = Keyword.get(opts, :repo, Repo)
    limit = bounded_limit(Keyword.get(opts, :limit, @attention_limit), @attention_limit)
    state = Keyword.get(opts, :state)
    project_id = Keyword.get(opts, :project_id)
    cursor = Keyword.get(opts, :cursor) || Keyword.get(opts, :after)

    query =
      from goal in Goal,
        order_by: [desc: goal.updated_at, desc: goal.id],
        limit: ^(limit + 1)

    query = if state, do: where(query, [goal], goal.state == ^state), else: query
    query = if project_id, do: where(query, [goal], goal.project_id == ^project_id), else: query

    with {:ok, query, cursor_id} <- attention_cursor(query, cursor),
         {:ok, rows} <- run_attention_query(query, repo, cursor_id) do
      {page, rest} = Enum.split(rows, limit)

      entries =
        page
        |> Enum.map(fn goal ->
          case fetch(goal, Keyword.put(opts, :repo, repo)) do
            {:ok, projection} -> attention_entry(projection)
            _ -> nil
          end
        end)
        |> Enum.reject(&is_nil/1)
        |> Enum.filter(&attention_entry?/1)

      next_cursor = next_attention_cursor(rest, page)
      {:ok, %{entries: entries, next_after: next_cursor, next_cursor: next_cursor}}
    end
  end

  # A cursor the database cannot cast is forged client input: the read refuses
  # it exactly like an undecodable cursor instead of surfacing a server fault.
  # Attribution is by value equality, so only a cast failure of a different
  # value than the cursor (an uncast `project_id` from an internal caller, say)
  # is a server-side query fault and stays one. Known limit: the identical
  # forged value in two parameters is attributed to the cursor; unreachable
  # over HTTP, where the portal route pre-casts `project_id` through
  # `Ecto.UUID.cast` and the operator route refuses the parameter outright.
  defp run_attention_query(query, repo, cursor_id) do
    {:ok, repo.all(query)}
  rescue
    error in [Ecto.Query.CastError] ->
      if cursor_id != nil and error.value == cursor_id do
        {:error, :invalid_cursor}
      else
        reraise(error, __STACKTRACE__)
      end
  end

  @doc "Fetch one authorized compact ContextSnapshot projection."
  @spec context(Ecto.UUID.t(), Ecto.UUID.t() | nil, keyword()) ::
          {:ok, map()} | {:error, :not_found}
  def context(goal_id, snapshot_id, opts \\ []) do
    repo = Keyword.get(opts, :repo, Repo)

    query =
      from snapshot in ContextSnapshot,
        where: snapshot.goal_id == ^goal_id,
        order_by: [desc: snapshot.inserted_at, desc: snapshot.id],
        limit: 1

    query = if snapshot_id, do: where(query, [snapshot], snapshot.id == ^snapshot_id), else: query

    case repo.one(query) do
      nil -> {:error, :not_found}
      snapshot -> {:ok, Records.context_projection(snapshot, opts)}
    end
  end

  @doc "Sanitize an arbitrary context payload at the read boundary."
  @spec sanitize_context(term()) :: term()
  def sanitize_context(payload), do: Support.sanitize(payload, Support.context_limit())

  defp load_data(goal, opts) do
    repo = Keyword.get(opts, :repo, Repo)

    # Keep a Goal projection read serialized on the calling process: parallel
    # preloads spawn sibling processes, and in the SQL sandbox those siblings
    # queue for the caller's single owned connection until DBConnection drops a
    # request that waits past its queue window; under the pool they would load
    # on other connections instead. Ecto's own skip covers only a connection
    # pinned in the caller's process (`Repo.transaction`/`Repo.checkout`), not
    # the sandbox's owned connection, so `in_parallel: false` stays required.
    preloads = [:revisions, :work_items, :dependencies, :outcomes, :decisions]

    preloaded =
      repo.preload(goal, preloads, in_parallel: false)

    task_query =
      from task in Task,
        where: task.goal_id == ^goal.id,
        order_by: [asc: task.inserted_at, asc: task.id]

    tasks = repo.all(task_query)
    task_ids = Enum.map(tasks, & &1.id)

    runs =
      if task_ids == [] do
        []
      else
        repo.all(
          from run in Run,
            where: run.task_id in ^task_ids,
            order_by: [asc: run.generation, asc: run.id]
        )
      end

    run_ids = Enum.map(runs, & &1.id)

    evidence =
      if run_ids == [] do
        []
      else
        repo.all(
          from row in RunEvidence,
            where: row.run_id in ^run_ids,
            order_by: [asc: row.inserted_at, asc: row.id]
        )
      end

    usage =
      if run_ids == [] do
        []
      else
        repo.all(
          from row in RunUsage,
            where: row.run_id in ^run_ids,
            order_by: [asc: row.inserted_at, asc: row.id]
        )
      end

    reservations = repo.all(from row in GoalBudgetReservation, where: row.goal_id == ^goal.id)

    external_waits =
      repo.all(
        from wait in GoalExternalWait,
          where: wait.goal_id == ^goal.id,
          order_by: [asc: wait.inserted_at, asc: wait.id]
      )

    task_settled_events = load_revision_events(repo, goal, "task_settled")

    automatic_admission_blocked_events =
      load_revision_events(repo, goal, "automatic_admission_blocked")

    automatic_reconciliation_deferred_events =
      load_revision_events(repo, goal, "automatic_reconciliation_deferred")

    runtimes =
      runs
      |> Enum.map(&Support.map_value(&1, :runtime_id))
      |> Enum.reject(&is_nil/1)
      |> Enum.uniq()
      |> case do
        [] -> []
        runtime_ids -> repo.all(from runtime in Runtime, where: runtime.id in ^runtime_ids)
      end

    %{
      goal: preloaded,
      revisions: preloaded.revisions,
      work_items: preloaded.work_items,
      dependencies: preloaded.dependencies,
      outcomes: preloaded.outcomes,
      decisions: preloaded.decisions,
      tasks: tasks,
      runs: runs,
      evidence: evidence,
      usage: usage,
      reservations: reservations,
      external_waits: external_waits,
      runtimes: runtimes,
      task_settled_events: task_settled_events,
      automatic_admission_blocked_events: automatic_admission_blocked_events,
      automatic_reconciliation_deferred_events: automatic_reconciliation_deferred_events
    }
  end

  defp load_revision_events(repo, goal, kind) do
    repo.all(
      from event in GoalEvent,
        where:
          event.goal_id == ^goal.id and event.revision == ^goal.current_revision and
            event.kind == ^kind,
        order_by: [asc: event.sequence, asc: event.id]
    )
  end

  defp current_revision_record(_revisions, nil), do: nil

  defp current_revision_record(revisions, current_revision),
    do: Enum.find(revisions, &(Support.map_value(&1, :revision) == current_revision))

  defp current_revision_work_items(work_items, current_revision) do
    Enum.filter(work_items, &(Support.map_value(&1, :admitted_revision) == current_revision))
  end

  defp current_revision_dependencies(dependencies, current_work_item_ids) do
    Enum.filter(dependencies, &current_dependency?(&1, current_work_item_ids))
  end

  defp current_dependency?(dependency, current_work_item_ids) do
    MapSet.member?(current_work_item_ids, Support.map_value(dependency, :work_item_id)) and
      MapSet.member?(current_work_item_ids, Support.map_value(dependency, :depends_on_id))
  end

  defp current_revision_outcomes(outcomes, current_revision, current_work_item_ids) do
    Enum.filter(outcomes, &current_outcome?(&1, current_revision, current_work_item_ids))
  end

  defp current_outcome?(outcome, current_revision, current_work_item_ids) do
    Support.map_value(outcome, :goal_revision) == current_revision and
      MapSet.member?(current_work_item_ids, Support.map_value(outcome, :work_item_id))
  end

  defp current_goal_tasks(tasks, current_work_item_ids, current_revision) do
    Enum.filter(tasks, fn task ->
      MapSet.member?(current_work_item_ids, Support.map_value(task, :work_item_id)) or
        Support.planning_task?(task, current_revision)
    end)
  end

  defp accepted_outcomes(outcomes) do
    outcomes
    |> Enum.filter(&(Support.map_value(&1, :disposition) == "accepted"))
    |> Enum.sort_by(fn outcome ->
      {Support.map_value(outcome, :inserted_at), Support.map_value(outcome, :id)}
    end)
    |> Map.new(fn outcome -> {Support.map_value(outcome, :work_item_id), outcome} end)
  end

  defp attention_entry(projection) do
    %{
      goal_id: projection.id,
      project_id: projection.project_id,
      title: projection.title,
      state: projection.state,
      current_revision: projection.current_revision,
      blockers: projection.blockers,
      blocker_reasons: projection.blocker_reasons,
      settlement_attention: projection.settlement_attention,
      attention_reasons: projection.attention_reasons,
      active_tasks: projection.execution.active_task_count,
      nonterminal_tasks: projection.execution.nonterminal_task_count,
      ready_to_achieve?: projection.completion.ready?,
      updated_at: projection.updated_at,
      source: :durable_records
    }
  end

  defp attention_entry?(entry) do
    entry.blockers != [] or entry.settlement_attention != [] or entry.active_tasks > 0 or
      entry.state in ["draft", "paused"] or entry.ready_to_achieve?
  end

  defp next_attention_cursor([], _page), do: nil

  defp next_attention_cursor(_rest, page) do
    last = List.last(page)

    encode_attention_cursor(
      Support.map_value(last, :updated_at),
      Support.map_value(last, :id)
    )
  end

  defp attention_cursor(query, nil), do: {:ok, query, nil}

  defp attention_cursor(query, %{updated_at: updated_at, id: id}) do
    with {:ok, updated_at} <- attention_timestamp(updated_at),
         true <- is_binary(id) and id != "" do
      query =
        where(
          query,
          [goal],
          goal.updated_at < ^updated_at or (goal.updated_at == ^updated_at and goal.id < ^id)
        )

      {:ok, query, id}
    else
      _ -> {:error, :invalid_cursor}
    end
  end

  defp attention_cursor(query, %{"updated_at" => updated_at, "id" => id}) do
    attention_cursor(query, %{updated_at: updated_at, id: id})
  end

  defp attention_cursor(query, cursor) when is_binary(cursor) do
    case decode_attention_cursor(cursor) do
      {:ok, decoded} -> attention_cursor(query, decoded)
      :error -> {:error, :invalid_cursor}
    end
  end

  defp attention_cursor(_query, _cursor), do: {:error, :invalid_cursor}

  defp encode_attention_cursor(updated_at, id) when is_binary(id) and id != "" do
    case attention_timestamp(updated_at) do
      {:ok, updated_at} ->
        %{"updated_at" => DateTime.to_iso8601(updated_at), "id" => id}
        |> Jason.encode!()
        |> Base.url_encode64(padding: false)

      _ ->
        nil
    end
  end

  defp encode_attention_cursor(_updated_at, _id), do: nil

  defp decode_attention_cursor(cursor) do
    with {:ok, encoded} <- Base.url_decode64(cursor, padding: false),
         {:ok, %{"updated_at" => updated_at, "id" => id}} <- Jason.decode(encoded),
         {:ok, updated_at} <- attention_timestamp(updated_at),
         true <- is_binary(id) and id != "" do
      {:ok, %{updated_at: updated_at, id: id}}
    else
      _ -> :error
    end
  end

  defp attention_timestamp(%DateTime{} = value), do: {:ok, value}

  defp attention_timestamp(%NaiveDateTime{} = value), do: DateTime.from_naive(value, "Etc/UTC")

  defp attention_timestamp(value) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, datetime, _offset} -> {:ok, datetime}
      _ -> :error
    end
  end

  defp attention_timestamp(_value), do: :error

  defp records(related, key, fallback) do
    case Support.map_value(related, key) do
      nil -> normalize_records(fallback)
      rows -> normalize_records(rows)
    end
  end

  defp normalize_records(%Ecto.Association.NotLoaded{}), do: []
  defp normalize_records(nil), do: []
  defp normalize_records(rows) when is_list(rows), do: rows
  defp normalize_records(rows) when is_map(rows), do: Map.values(rows)
  defp normalize_records(row), do: [row]

  defp bounded_limit(value, max) when is_integer(value) and value > 0, do: min(value, max)
  defp bounded_limit(_value, max), do: max

  defp normalize_options(options) do
    Enum.reduce(options, [], fn
      {:after, value}, acc -> Keyword.put(acc, :after, value)
      {:cursor, value}, acc -> Keyword.put(acc, :cursor, value)
      {:limit, value}, acc -> Keyword.put(acc, :limit, value)
      {:project_id, value}, acc -> Keyword.put(acc, :project_id, value)
      {:repo, value}, acc -> Keyword.put(acc, :repo, value)
      {:state, value}, acc -> Keyword.put(acc, :state, value)
      {"after", value}, acc -> Keyword.put(acc, :after, value)
      {"cursor", value}, acc -> Keyword.put(acc, :cursor, value)
      {"limit", value}, acc -> Keyword.put(acc, :limit, value)
      {"project_id", value}, acc -> Keyword.put(acc, :project_id, value)
      {"repo", value}, acc -> Keyword.put(acc, :repo, value)
      {"state", value}, acc -> Keyword.put(acc, :state, value)
      _, acc -> acc
    end)
  end
end
