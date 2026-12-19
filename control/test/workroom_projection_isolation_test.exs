defmodule SymmetryControlWeb.WorkroomProjectionIsolationTest do
  @moduledoc """
  Proves Workroom reads use plain committed snapshots: no advisory locks, no
  projection sequence allocation, and a write-incremented per-room `state_version`.
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Repo
  alias SymmetryControl.TestSupport.ReleaseProbeRepo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Workrooms.Threads
  alias SymmetryControl.Worktrees.WriterLock

  setup do
    Sandbox.mode(Repo, :auto)

    on_exit(fn ->
      cleanup_database!()
      Sandbox.mode(Repo, :manual)
    end)

    alice = user(%{"email" => "projection-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {instance, _token} = instance(alice)
    worktree = worktree(instance)
    task = task(project, alice, %{host_instance_id: instance.id, worktree_id: worktree})
    room = workroom(project, %{task_id: task})
    run = run(instance, alice, room, %{task_id: task})
    turn_id = "turn-" <> Ecto.UUID.generate()

    Repo.update_all(
      from(r in "runs", where: r.id == type(^run.run_id, :binary_id)),
      set: [active_turn_id: turn_id, state: "running"]
    )

    %{
      alice: alice,
      instance: instance,
      task: task,
      room: room,
      worktree: worktree,
      run: run,
      turn_id: turn_id,
      credential: run_credential(run)
    }
  end

  test "join snapshot, delta, and room:state_updated reads take no advisory lock", ctx do
    {:ok, msg} =
      Messages.post_message(ctx.room, user_credential(ctx.alice), %{
        body: "hello",
        client_msg_id: "projection-lock-check"
      })

    {:ok, snapshot} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
    assert snapshot["mode"] == "snapshot"

    {:ok, delta} = Query.join(ctx.room, user_credential(ctx.alice), msg.seq, 0)
    assert delta["mode"] == "delta"

    {:ok, state} = Query.room_state_projection(ctx.room)
    assert snapshot["state_version"] == delta["state_version"]
    assert delta["state_version"] == state["state_version"]
    assert state["room_seq"] == msg.seq

    # Observe pg_locks on the same backend inside a read snapshot while issuing the
    # three deterministic projection reads.
    Repo.transaction(fn ->
      {:ok, _snapshot_again} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
      {:ok, _delta_again} = Query.join(ctx.room, user_credential(ctx.alice), msg.seq, 0)
      {:ok, _state_again} = Query.room_state_projection(ctx.room)

      %{rows: [[advisory_count]]} =
        Repo.query!(
          "SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'"
        )

      assert advisory_count == 0
    end)
  end

  test "schema has state_version and no workroom_projection_seq" do
    %{rows: [[column_name, data_type]]} =
      Repo.query!(
        "SELECT column_name, data_type FROM information_schema.columns WHERE table_name = 'workrooms' AND column_name = 'state_version'"
      )

    assert column_name == "state_version"
    assert data_type == "bigint"

    %{rows: [[sequence]]} =
      Repo.query!("SELECT to_regclass('workroom_projection_seq')::text")

    assert sequence == nil

    %{rows: [[receipt_column]]} =
      Repo.query!(
        "SELECT column_name FROM information_schema.columns WHERE table_name = 'runs' AND column_name = 'start_turn_receipt'"
      )

    assert receipt_column == "start_turn_receipt"
  end

  test "consistent_read uses REPEATABLE READ READ ONLY and no advisory lock on a real non-sandbox connection" do
    config = Repo.config()

    options =
      Keyword.take(config, [:hostname, :port, :username, :password, :database, :socket, :socket_dir]) ++
        [pool_size: 2, log: false]

    Application.put_env(:symmetry_control, ReleaseProbeRepo, options)
    on_exit(fn -> Application.delete_env(:symmetry_control, ReleaseProbeRepo) end)
    start_supervised!({ReleaseProbeRepo, []})

    result =
      Query.consistent_read(ReleaseProbeRepo, fn ->
        %{rows: [[isolation]]} = ReleaseProbeRepo.query!("SHOW transaction_isolation")
        %{rows: [[read_only]]} = ReleaseProbeRepo.query!("SHOW transaction_read_only")

        %{rows: [[advisory_count]]} =
          ReleaseProbeRepo.query!(
            "SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'"
          )

        %{isolation: isolation, read_only: read_only, advisory_count: advisory_count}
      end)

    assert result == {:ok, %{isolation: "repeatable read", read_only: "on", advisory_count: 0}}
  end

  test "concurrent projection writes increment state_version once and publish consistent snapshots", ctx do
    Repo.insert_all(
      "task_plan_items",
      for i <- 0..3 do
        %{
          task_id: Ecto.UUID.dump!(ctx.task),
          item_key: "conc-#{i}",
          title: "Concurrent item #{i}",
          state: "pending",
          ordinal: i
        }
      end
    )

    {:ok, base} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
    :ok = Notify.subscribe(ctx.room)
    parent = self()

    reader =
      Task.async(fn ->
        send(parent, {:ready, :reader})
        receive do: (:go -> :ok)

        for _ <- 1..40 do
          {:ok, snap} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
          snap
        end
      end)

    writers =
      for writer <- 0..3 do
        Task.async(fn ->
          send(parent, {:ready, writer})
          receive do: (:go -> :ok)

          for step <- 1..5 do
            state = Enum.at(["pending", "in_progress", "done"], rem(step + writer, 3))

            {:ok, receipt} =
              Threads.update_plan_item(ctx.room, user_credential(ctx.alice), %{
                item_key: "conc-#{rem(step + writer, 4)}",
                state: state,
                client_command_id: "conc-#{writer}-#{step}"
              })

            receipt
          end
        end)
      end

    assert_receive {:ready, :reader}, 2_000

    for writer <- 0..3, do: assert_receive({:ready, ^writer}, 2_000)
    for task <- [reader | writers], do: send(task.pid, :go)
    [reads | writer_results] = Task.await_many([reader | writers], 20_000)

    assert length(reads) == 40

    committed =
      Map.new(
        [
          {base["state_version"], %{room_seq: base["room_seq"], plan: base["snapshot"]["plan"]}}
          | for receipt <- List.flatten(writer_results) do
              room_seq = receipt.event_seq
              state_version = base["state_version"] + (room_seq - base["room_seq"])
              {state_version, %{room_seq: room_seq, plan: receipt.plan}}
            end
        ]
      )

    assert map_size(committed) == 21
    assert Enum.all?(base["state_version"]..(base["state_version"] + 20), &Map.has_key?(committed, &1))

    for snap <- reads do
      assert is_integer(snap["state_version"]) and snap["state_version"] >= base["state_version"]
      assert is_integer(snap["room_seq"]) and snap["room_seq"] >= base["room_seq"]
      assert is_integer(snap["redaction_version"])
      assert length(snap["snapshot"]["plan"]) == 4
      committed_snap = Map.fetch!(committed, snap["state_version"])
      assert snap["room_seq"] == committed_snap.room_seq
      assert snap["snapshot"]["plan"] == committed_snap.plan
    end

    assert reads
           |> Enum.chunk_every(2, 1, :discard)
           |> Enum.all?(fn [a, b] -> b["state_version"] >= a["state_version"] and b["room_seq"] >= a["room_seq"] end)

    {:ok, final} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
    assert final["state_version"] == base["state_version"] + 20
    assert final["room_seq"] == base["room_seq"] + 20
    assert length(final["snapshot"]["plan"]) == 4

    broadcasts = collect_state_broadcasts([])
    assert length(broadcasts) >= 20

    for payload <- broadcasts do
      assert payload["workroom_id"] == ctx.room
      assert is_integer(payload["state_version"]) and payload["state_version"] <= final["state_version"]
      assert is_integer(payload["room_seq"]) and payload["room_seq"] <= final["room_seq"]
      assert is_integer(payload["redaction_version"])
      assert length(payload["plan"]) == 4
      committed_snap = Map.fetch!(committed, payload["state_version"])
      assert payload["room_seq"] == committed_snap.room_seq
      assert payload["plan"] == committed_snap.plan
    end

    assert Enum.any?(broadcasts, &(&1["state_version"] == final["state_version"]))
    assert Enum.all?(broadcasts, &(&1["state_version"] >= base["state_version"]))
    assert Enum.all?(1..20, fn step -> Enum.any?(broadcasts, &(&1["state_version"] >= base["state_version"] + step)) end)
  end

  test "concurrent WriterLock release, Admission, and diff projection take no PostgreSQL deadlock", ctx do
    parent = self()
    cred = instance_credential(ctx.instance)
    launch_id = "launch-" <> ctx.run.run_id
    receipt_id = "rcpt-" <> ctx.run.run_id

    claim_attrs = %{
      run_id: ctx.run.run_id,
      claim_id: ctx.run.claim_id,
      generation: 1,
      runtime_epoch: 0,
      owner_session_id: ctx.run.harness_session_id,
      launch_id: launch_id,
      receipt_id: receipt_id
    }

    assert {:ok, _} = WriterLock.acquire!(ctx.worktree, cred, claim_attrs)

    local_wt =
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.worktree, :binary_id), select: w.local_worktree_id))

    diff_attrs = %{
      claim_id: ctx.run.claim_id,
      generation: 1,
      runtime_epoch: 0,
      run_id: ctx.run.run_id,
      worktree_id: ctx.worktree,
      local_worktree_id: local_wt,
      launch_id: launch_id,
      receipt_id: receipt_id,
      branch: "main",
      head: String.duplicate("a", 40),
      dirty: false,
      changed_paths: 0
    }

    base_seq =
      Repo.one!(from(w in "workrooms", where: w.id == type(^ctx.room, :binary_id), select: w.room_seq))

    for i <- 1..12 do
      Admission.insert_request!(%{
        workroom_id: ctx.room,
        task_id: ctx.task,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: base_seq + i,
        epoch_id: 0
      })
    end

    release_attrs = Map.put(claim_attrs, :stop_proof, %{"wait_stopped" => true, "os_mechanism" => "linux_process_group"})

    run_loop = fn label, fun ->
      Task.async(fn ->
        send(parent, {:ready, label})
        receive do: (:go -> :ok)

        try do
          Enum.map(1..25, fn _ -> fun.() end)
        rescue
          error -> [{:raised, error}]
        catch
          kind, reason -> [{:caught, kind, reason}]
        end
      end)
    end

    owner =
      run_loop.(:owner, fn ->
        case WriterLock.release!(ctx.worktree, cred, release_attrs) do
          {:ok, _} -> WriterLock.acquire!(ctx.worktree, cred, claim_attrs)
          other -> other
        end
      end)

    admission = run_loop.(:admission, fn -> Admission.admit_next(ctx.room, cred) end)
    diff = run_loop.(:diff, fn -> SnapshotRelay.report_diff_projection(ctx.task, cred, diff_attrs) end)

    for label <- [:owner, :admission, :diff], do: assert_receive({:ready, ^label}, 2_000)
    for task <- [owner, admission, diff], do: send(task.pid, :go)

    results = Enum.flat_map(Task.await_many([owner, admission, diff], 30_000), & &1)
    deadlocks = Enum.filter(results, &deadlock_error?/1)

    assert results != []
    assert deadlocks == [], "PostgreSQL deadlock observed: #{inspect(deadlocks)}"
  end

  defp deadlock_error?(%Postgrex.Error{} = error) do
    code = error.postgres && error.postgres[:code]

    code in [:deadlock_detected, "40P01"] or
      String.contains?(String.downcase(Exception.message(error)), "deadlock")
  end

  defp deadlock_error?({:error, reason}), do: deadlock_error?(reason)
  defp deadlock_error?({:raised, reason}), do: deadlock_error?(reason)
  defp deadlock_error?({:caught, _kind, reason}), do: deadlock_error?(reason)
  defp deadlock_error?(results) when is_list(results), do: Enum.any?(results, &deadlock_error?/1)
  defp deadlock_error?(_other), do: false

  defp collect_state_broadcasts(acc) do
    receive do
      %Phoenix.Socket.Broadcast{event: "room:state_updated", payload: payload} ->
        collect_state_broadcasts([payload | acc])

      _other ->
        collect_state_broadcasts(acc)
    after
      500 -> Enum.reverse(acc)
    end
  end

  defp cleanup_database! do
    Repo.query!("""
    TRUNCATE TABLE
      worktree_relay_transfers,
      workroom_mutation_receipts,
      user_inbox_items,
      thread_subscriptions,
      threads,
      held_drafts,
      approval_requests,
      task_pinned_artifacts,
      task_plan_items,
      task_contract_revisions,
      agent_switch_handoffs,
      run_commands,
      room_events,
      worktree_claims,
      leases,
      runs,
      execution_requests,
      workrooms,
      tasks,
      worktrees,
      instances,
      projects,
      user_sessions,
      users
    CASCADE
    """)
  end
end
