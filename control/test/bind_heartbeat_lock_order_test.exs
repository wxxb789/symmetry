defmodule SymmetryControl.BindHeartbeatLockOrderTest do
  @moduledoc """
  Two-connection regression for the 0047b lock-order fix: Bind locks task -> room ->
  worktree -> instance while a heartbeat holds the instance FOR KEY SHARE and waits on
  the worktree FOR UPDATE. A blocker holds the worktree lock first so heartbeat queues
  ahead of Bind deterministically; releasing it must let both complete without a
  PostgreSQL deadlock.
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.Workrooms.Bind
  alias SymmetryControl.Worktrees

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)
    on_exit(fn -> :ok = Sandbox.checkout(Repo, sandbox: false) end)
    :ok
  end

  test "Bind and heartbeat serialize worktree then instance without deadlock" do
    alice = user(%{"email" => "lock-order-#{System.unique_integer([:positive])}@example.com"})
    project_id = project()
    {instance, _token} = instance(alice)
    worktree_id = worktree(instance)

    local_id =
      Repo.one!(
        from(w in "worktrees",
          where: w.id == type(^worktree_id, :binary_id),
          select: w.local_worktree_id
        )
      )

    %{task: task, workroom: _room} =
      Tasks.create!(:portal, %{
        project_id: project_id,
        title: "Bind heartbeat lock order",
        driver_user_id: alice.id,
        author_user_id: alice.id,
        default_agent_profile: "codex"
      })

    on_exit(fn ->
      :ok = Sandbox.checkout(Repo, sandbox: false)
      cleanup_committed_rows(alice.id, project_id, instance.id, worktree_id, task.id)
      Sandbox.checkin(Repo)
    end)

    heartbeat_attrs = %{
      "instance_id" => instance.id,
      "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
      "worktrees" => [
        %{"local_worktree_id" => local_id, "read_only" => %{"branch" => "main", "dirty" => false}}
      ],
      "harness" => %{},
      "harnesses" => []
    }

    heartbeat_credential = Credential.instance(instance, alice)
    bind_credential = user_credential(alice)

    bind_attrs = %{
      "instance_id" => instance.id,
      "local_worktree_id" => local_id,
      "expected_driver_revision" => 1
    }

    parent = self()

    blocker =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)
        pg_pid = pg_backend_pid()
        Repo.query!("BEGIN")
        Repo.query!("SELECT id FROM worktrees WHERE id = $1::uuid FOR UPDATE", [Ecto.UUID.dump!(worktree_id)])
        send(parent, {:blocker_ready, self(), pg_pid})

        receive do
          :release ->
            Repo.query!("COMMIT")
            :ok
        end
      end)

    assert_receive {:blocker_ready, blocker_pid, blocker_pg_pid}, 5_000

    heartbeat =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)
        send(parent, {:heartbeat_pid, pg_backend_pid()})
        Worktrees.heartbeat(heartbeat_attrs, heartbeat_credential)
      end)

    assert_receive {:heartbeat_pid, heartbeat_pg_pid}, 5_000
    wait_blocked_on!(blocker_pg_pid, heartbeat_pg_pid)

    bind =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)
        send(parent, {:bind_pid, pg_backend_pid()})
        Bind.bind_task(task.id, bind_credential, bind_attrs)
      end)

    assert_receive {:bind_pid, bind_pg_pid}, 5_000
    # Bind queues behind the already-waiting heartbeat (or the blocker itself
    # when the lock manager reports the holder directly).
    wait_blocked_on_any!(bind_pg_pid, [blocker_pg_pid, heartbeat_pg_pid])

    send(blocker_pid, :release)

    assert {:ok, heartbeat_ack} = Task.await(heartbeat, 10_000)
    assert heartbeat_ack.instance_id == instance.id
    assert heartbeat_ack.registered_worktrees == 1

    assert {:ok, bound} = Task.await(bind, 10_000)
    assert bound["task_id"] == task.id
    assert bound["host_instance_id"] == instance.id
    assert bound["worktree_id"] == worktree_id
    assert Task.await(blocker, 5_000) == :ok
  end

  defp pg_backend_pid do
    %{rows: [[pid]]} = Repo.query!("SELECT pg_backend_pid()")
    pid
  end

  defp cleanup_committed_rows(user_id, project_id, instance_id, worktree_id, task_id) do
    dump = &Ecto.UUID.dump!/1

    Repo.query!("DELETE FROM room_events WHERE workroom_id IN (SELECT id FROM workrooms WHERE project_id = $1)", [
      dump.(project_id)
    ])

    Repo.query!("DELETE FROM workrooms WHERE project_id = $1", [dump.(project_id)])
    Repo.query!("DELETE FROM tasks WHERE id = $1", [dump.(task_id)])
    Repo.query!("DELETE FROM worktrees WHERE id = $1", [dump.(worktree_id)])
    Repo.query!("DELETE FROM instance_harness_status WHERE instance_id = $1", [dump.(instance_id)])
    Repo.query!("DELETE FROM instances WHERE id = $1", [dump.(instance_id)])
    Repo.query!("DELETE FROM projects WHERE id = $1", [dump.(project_id)])
    Repo.query!("DELETE FROM users WHERE id = $1", [dump.(user_id)])
    :ok
  end

  defp wait_blocked_on!(blocker_pid, worker_pid) do
    wait_blocked_on_any!(worker_pid, [blocker_pid])
  end

  defp wait_blocked_on_any!(worker_pid, expected_blockers, deadline \\ System.monotonic_time(:millisecond) + 5_000) do
    %{rows: [[wait_type, blockers]]} =
      Repo.query!(
        "SELECT wait_event_type, pg_blocking_pids($1) FROM pg_stat_activity WHERE pid = $1::int",
        [worker_pid]
      )

    cond do
      wait_type == "Lock" and Enum.any?(blockers, &(&1 in expected_blockers)) ->
        :ok

      System.monotonic_time(:millisecond) >= deadline ->
        flunk(
          "worker pg pid #{worker_pid} did not block on #{inspect(expected_blockers)}: #{inspect({wait_type, blockers})}"
        )

      true ->
        Process.sleep(10)
        wait_blocked_on_any!(worker_pid, expected_blockers, deadline)
    end
  end
end
