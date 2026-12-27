defmodule SymmetryControl.GddConcurrencyTest do
  @moduledoc """
  Real PostgreSQL independent-connection concurrency proofs (no shared Sandbox tx):
  - P2-04: Two concurrent distinct webhook deliveries in the same project on two
    independent PG connections serialize cleanly on `Support.next_project_task_number!`.
  - R2-P2-01: Concurrent `Worktrees.release` (stop-proof clearing pausing barrier)
    vs same-worktree `Workrooms.Admission.admit_next` on two independent PG connections
    observe task-first lock order with ZERO deadlocks!
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CutoverTestSupport
  alias SymmetryControl.PrReview
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Webhooks
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Worktrees

  @base_oid "1111111111111111111111111111111111111111"
  @head_oid "2222222222222222222222222222222222222222"
  @other_head_oid "3333333333333333333333333333333333333333"

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)
    CutoverTestSupport.reset_store!()
    prev_review = Application.get_env(:symmetry_control, :pr_review)

    on_exit(fn ->
      Application.put_env(:symmetry_control, :pr_review, prev_review)
      # Clean up committed rows from sandbox: false tests so subsequent sandboxed tests
      # start from a clean database regardless of ExUnit random seed order!
      :ok = Sandbox.checkout(Repo, sandbox: false)

      CutoverTestSupport.reset_store!()
    end)

    :ok
  end

  test "P2-04: concurrent webhook deliveries on two independent PG connections serialize task numbering with zero unique violations" do
    alice = user(%{"email" => "conc-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {_poster, _tok} = dedicated_poster(alice, "github", "symmetry-bot")
    repo_id = repository(project, %{full_name: "acme/conc-#{System.unique_integer([:positive])}", external_id: "r-conc"})
    {trig, secret} = trigger(repo_id, %{subscription_id: "hook-conc-#{System.unique_integer([:positive])}"})
    full_name = Repo.one!(from(r in "repositories", where: r.id == type(^repo_id, :binary_id), select: r.full_name))

    Application.put_env(:symmetry_control, :pr_review,
      enabled: true,
      endpoint: "http://127.0.0.1:9/review",
      api_key: "review-key",
      automation_actors: ["symmetry-bot"],
      providers: %{github: %{base_url: "http://127.0.0.1:9", token: "gh-tok"}}
    )

    body1 =
      Jason.encode!(%{
        "action" => "opened",
        "repository" => %{"full_name" => full_name},
        "pull_request" => %{
          "number" => 201,
          "draft" => false,
          "title" => "Conc 1",
          "html_url" => "https://github.com/#{full_name}/pull/201",
          "user" => %{"login" => "mallory"},
          "base" => %{"sha" => @base_oid},
          "head" => %{"sha" => @head_oid}
        }
      })

    body2 =
      Jason.encode!(%{
        "action" => "opened",
        "repository" => %{"full_name" => full_name},
        "pull_request" => %{
          "number" => 202,
          "draft" => false,
          "title" => "Conc 2",
          "html_url" => "https://github.com/#{full_name}/pull/202",
          "user" => %{"login" => "mallory"},
          "base" => %{"sha" => @base_oid},
          "head" => %{"sha" => @other_head_oid}
        }
      })

    sign = fn body -> "sha256=" <> Base.encode16(:crypto.mac(:hmac, :sha256, secret, body), case: :lower) end

    h1 = [
      {"x-github-event", "pull_request"},
      {"x-github-hook-id", trig.subscription_id},
      {"x-github-delivery", "conc-indep-1-#{System.unique_integer([:positive])}"},
      {"x-hub-signature-256", sign.(body1)}
    ]

    h2 = [
      {"x-github-event", "pull_request"},
      {"x-github-hook-id", trig.subscription_id},
      {"x-github-delivery", "conc-indep-2-#{System.unique_integer([:positive])}"},
      {"x-hub-signature-256", sign.(body2)}
    ]

    [res1, res2] =
      run_concurrent_connections([
        fn -> Webhooks.ingest(:github, body1, h1) end,
        fn -> Webhooks.ingest(:github, body2, h2) end
      ])

    assert {:ok, %{status: :accepted, request_id: r1}} = res1
    assert {:ok, %{status: :accepted, request_id: r2}} = res2
    assert r1 != r2

    numbers =
      Repo.all(
        from(t in "tasks",
          where: t.project_id == type(^project, :binary_id),
          order_by: [asc: t.number],
          select: t.number
        )
      )

    assert numbers == [1, 2]
  end

  test "R2-P2-01: concurrent Worktrees.release (stop-proof) vs same-worktree admission never deadlocks on PG" do
    alice = user(%{"email" => "lock-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {inst, _tok} = instance(alice)
    local_wt = "wt-lock-#{System.unique_integer([:positive])}"
    wt = worktree(inst, %{local_worktree_id: local_wt})

    task_id =
      task(project, alice, %{execution_mode: "gdd", mode_generation: 1, worktree_id: wt, host_instance_id: inst.id})

    room = workroom(project, %{task_id: task_id})

    # Active writer run holding the physical worktree claim + pausing barrier on task.
    writer = run(inst, alice, room, %{task_id: task_id, access_mode: "writer"})
    claim(inst, wt, writer)

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [
        pausing_until_stop_of_run_id: Ecto.UUID.dump!(writer.run_id),
        pausing_until_stop_of_launch_id: "launch-" <> writer.run_id
      ]
    )

    # Queued next writer request on the same worktree/workroom.
    pending_req = Ecto.UUID.generate()

    Repo.insert_all("execution_requests", [
      %{
        id: Ecto.UUID.dump!(pending_req),
        workroom_id: Ecto.UUID.dump!(room),
        task_id: Ecto.UUID.dump!(task_id),
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0,
        state: "pending"
      }
    ])

    inst_cred = Credential.instance(inst, alice)

    release_attrs = %{
      "local_worktree_id" => local_wt,
      "owner_run_id" => writer.run_id,
      "owner_session_id" => "session-" <> writer.run_id,
      "claim_id" => writer.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> writer.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-" <> writer.run_id,
        "receipt_id" => "rcpt-" <> writer.run_id
      }
    }

    [release_res, admit_res] =
      run_concurrent_connections([
        fn -> Worktrees.release(release_attrs, inst_cred) end,
        fn -> Admission.admit_next(room, inst_cred, %{request_id: pending_req}) end
      ])

    # Release MUST succeed cleanly with zero PG deadlock; admission either saw the claim
    # before release (`:worktree_claimed`) or admitted cleanly right after release (`{:ok, _}`)!
    assert {:ok, %{outcome: "released"}} = release_res
    assert match?({:ok, _}, admit_res) or admit_res == {:error, :worktree_claimed}
  end

  test "R2-P2-01 (a): different tasks on the same physical worktree — concurrent release replay vs writer admission never deadlocks on PG" do
    alice = user(%{"email" => "lock-a-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {inst, _tok} = instance(alice)
    local_wt = "wt-lock-diff-tasks-#{System.unique_integer([:positive])}"
    wt = worktree(inst, %{local_worktree_id: local_wt})

    task1 = task(project, alice, %{execution_mode: "gdd", mode_generation: 1, worktree_id: wt, host_instance_id: inst.id})
    room1 = workroom(project, %{task_id: task1})
    writer1 = run(inst, alice, room1, %{task_id: task1, access_mode: "writer"})
    claim(inst, wt, writer1)

    # Task 2 is a DIFFERENT task bound to the SAME physical worktree `wt`!
    task2 = task(project, alice, %{execution_mode: "gdd", mode_generation: 1, worktree_id: wt, host_instance_id: inst.id})
    room2 = workroom(project, %{task_id: task2})
    pending_req2 = Ecto.UUID.generate()

    Repo.insert_all("execution_requests", [
      %{
        id: Ecto.UUID.dump!(pending_req2),
        workroom_id: Ecto.UUID.dump!(room2),
        task_id: Ecto.UUID.dump!(task2),
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0,
        state: "pending"
      }
    ])

    inst_cred = Credential.instance(inst, alice)

    release_attrs = %{
      "local_worktree_id" => local_wt,
      "owner_run_id" => writer1.run_id,
      "owner_session_id" => "session-" <> writer1.run_id,
      "claim_id" => writer1.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> writer1.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-" <> writer1.run_id,
        "receipt_id" => "rcpt-" <> writer1.run_id
      }
    }

    # First release clears the claim; now race release replay (on task1) against writer admission (on task2)!
    assert {:ok, %{outcome: "released"}} = Worktrees.release(release_attrs, inst_cred)

    [replay_release_res, admit_task2_res] =
      run_concurrent_connections([
        fn -> Worktrees.release(release_attrs, inst_cred) end,
        fn -> Admission.admit_next(room2, inst_cred, %{request_id: pending_req2}) end
      ])

    assert match?({:ok, _}, admit_task2_res)

    assert match?({:ok, %{outcome: "released"}}, replay_release_res) or
             replay_release_res == {:error, :worktree_claim_conflict}
  end

  test "R2-P2-01 (b): switch stop-proof clearing pausing task vs terminal settlement never deadlocks on PG" do
    alice = user(%{"email" => "lock-b-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {inst, _tok} = instance(alice)
    local_wt = "wt-lock-switch-#{System.unique_integer([:positive])}"
    wt = worktree(inst, %{local_worktree_id: local_wt})

    task_id =
      task(project, alice, %{execution_mode: "gdd", mode_generation: 1, worktree_id: wt, host_instance_id: inst.id})

    room = workroom(project, %{task_id: task_id})
    writer = run(inst, alice, room, %{task_id: task_id, access_mode: "writer"})
    switch_id = Ecto.UUID.generate()

    owner_fence = %{
      "claim_id" => writer.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "owner_session_id" => "session-" <> writer.run_id,
      "launch_id" => "launch-" <> writer.run_id,
      "receipt_id" => "rcpt-" <> writer.run_id
    }

    Repo.insert_all("worktree_claims", [
      %{
        instance_id: Ecto.UUID.dump!(inst.id),
        worktree_id: Ecto.UUID.dump!(wt),
        owner_run_id: Ecto.UUID.dump!(writer.run_id),
        owner_fence: owner_fence,
        active_switch_id: Ecto.UUID.dump!(switch_id),
        fenced_until_stop_of_run_id: Ecto.UUID.dump!(writer.run_id),
        lock_version: 1
      }
    ])

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: Ecto.UUID.dump!(task_id),
        worktree_id: Ecto.UUID.dump!(wt),
        switch_id: Ecto.UUID.dump!(switch_id),
        from_run_id: Ecto.UUID.dump!(writer.run_id),
        from_fence: owner_fence,
        state: "pending"
      }
    ])

    # Stop-proof and terminal settlement race while this physical pause target exists.
    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [
        pausing_until_stop_of_run_id: Ecto.UUID.dump!(writer.run_id),
        pausing_until_stop_of_launch_id: owner_fence["launch_id"]
      ]
    )

    inst_cred = Credential.instance(inst, alice)

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => wt,
      "from_run_id" => writer.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "claim_id" => writer.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> writer.run_id,
        "launch_id" => "launch-" <> writer.run_id,
        "receipt_id" => "rcpt-" <> writer.run_id
      },
      "fidelity" => %{"converted" => true, "installed" => true, "loaded" => true, "losses" => []}
    }

    term_body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "run_id" => writer.run_id,
      "transition_id" => "term-switch-race-1",
      "claim_id" => writer.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "state" => "stopped",
      "outcome" => %{"exit_code" => 0}
    }

    [stop_res, term_res] =
      run_concurrent_connections([
        fn -> Runs.record_stop_proof(switch_id, stop_body, inst_cred) end,
        fn -> Runs.settle_terminal(writer.run_id, "term-switch-race-1", term_body, inst_cred) end
      ])

    # 0048a made the accepted switch Stop atomically settle the source Run with the
    # canonical `switch-stop-<switch_id>` terminal. If the daemon's End wins the lock
    # race first, the Stop preserves that existing terminal; if the Stop wins first,
    # the competing End must be refused as `terminal_already_settled` instead of
    # overwriting the committed terminal. Both serializations clear the pause barrier.
    assert {:ok, {:accepted, _}} = stop_res

    run_terminal = fn ->
      Repo.one!(
        from(r in "runs",
          where: r.id == type(^writer.run_id, :binary_id),
          select: %{state: r.state, transition: r.terminal_transition_id}
        )
      )
    end

    case term_res do
      {:ok, {:accepted, _}} ->
        assert run_terminal.() == %{state: "stopped", transition: "term-switch-race-1"}

      {:error, :terminal_already_settled} ->
        assert run_terminal.() == %{state: "stopped", transition: "switch-stop-" <> switch_id}

      other ->
        flunk("unexpected concurrent terminal result: #{inspect(other)}")
    end

    refute SymmetryControl.Worktrees.RunStops.pause_blocked?(SymmetryControl.Tasks.lock!(task_id))
  end

  test "R2-P2-01 (c): concurrent heartbeat + register vs release + claim on the SAME existing worktree never deadlocks on PG" do
    alice = user(%{"email" => "lock-c-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {inst, _tok} = instance(alice)
    local_wt = "wt-lock-hb-reg-#{System.unique_integer([:positive])}"
    wt = worktree(inst, %{local_worktree_id: local_wt})

    task_id =
      task(project, alice, %{execution_mode: "gdd", mode_generation: 1, worktree_id: wt, host_instance_id: inst.id})

    room = workroom(project, %{task_id: task_id})
    writer = run(inst, alice, room, %{task_id: task_id, access_mode: "writer"})
    claim(inst, wt, writer)

    inst_cred = Credential.instance(inst, alice)

    # Fetch existing physical identity columns so register matches the existing worktree row.
    wt_row =
      Repo.one!(
        from(w in "worktrees",
          where: w.id == type(^wt, :binary_id),
          select: %{git_dir_fs_id: w.git_dir_fs_id, toplevel_fs_id: w.toplevel_fs_id}
        )
      )

    heartbeat_attrs = %{
      "instance_id" => inst.id,
      "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
      "worktrees" => [%{"local_worktree_id" => local_wt, "read_only" => %{"branch" => "main", "dirty" => false}}],
      "harness" => %{},
      "harnesses" => []
    }

    register_attrs = %{
      "instance_id" => inst.id,
      "worktree_id" => local_wt,
      "git_dir_fs_id" => wt_row.git_dir_fs_id,
      "toplevel_fs_id" => wt_row.toplevel_fs_id,
      "display_path" => "/tmp/wt",
      "read_only" => %{"branch" => "main"}
    }

    release_attrs = %{
      "local_worktree_id" => local_wt,
      "owner_run_id" => writer.run_id,
      "owner_session_id" => "session-" <> writer.run_id,
      "claim_id" => writer.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> writer.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-" <> writer.run_id,
        "receipt_id" => "rcpt-" <> writer.run_id
      }
    }

    claim_attrs = %{
      "local_worktree_id" => local_wt,
      "owner_run_id" => writer.run_id,
      "owner_session_id" => "session-" <> writer.run_id,
      "claim_id" => writer.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> writer.run_id
    }

    # Race 4 separate PG connections concurrently on the SAME existing worktree & instance:
    # heartbeat + register vs release + claim -> ZERO deadlocks!
    results =
      run_concurrent_connections([
        fn -> Worktrees.heartbeat(heartbeat_attrs, inst_cred) end,
        fn -> Worktrees.register(register_attrs, inst_cred) end,
        fn -> Worktrees.release(release_attrs, inst_cred) end,
        fn -> Worktrees.claim(claim_attrs, inst_cred) end
      ])

    assert [hb_res, reg_res, rel_res, claim_res] = results
    assert {:ok, _} = hb_res
    assert {:ok, {:updated, _}} = reg_res
    assert {:ok, %{outcome: "released"}} = rel_res
    assert match?({:ok, _}, claim_res) or claim_res == {:error, :worktree_claim_conflict}
  end

  test "R2-P2-01 (d): concurrent first registration of a brand-new worktree succeeds cleanly without unique constraint errors",
    do: assert_concurrent_first_register_and_multi_row_order()

  defp assert_concurrent_first_register_and_multi_row_order do
    alice = user(%{"email" => "lock-d-#{System.unique_integer([:positive])}@example.com"})
    {inst, _tok} = instance(alice)
    inst_cred = Credential.instance(inst, alice)

    # (a) Two concurrent first registrations of the exact same brand-new worktree:
    #     BOTH must succeed cleanly (one :created, one :updated) with ZERO unique-constraint crashes!
    new_local = "wt-first-race-#{System.unique_integer([:positive])}"

    first_reg_attrs = %{
      "instance_id" => inst.id,
      "worktree_id" => new_local,
      "git_dir_fs_id" => "gitdir-first-#{new_local}",
      "toplevel_fs_id" => "top-first-#{new_local}",
      "display_path" => "/tmp/#{new_local}",
      "read_only" => %{"branch" => "main"}
    }

    [r1, r2] =
      run_concurrent_connections([
        fn -> Worktrees.register(first_reg_attrs, inst_cred) end,
        fn -> Worktrees.register(first_reg_attrs, inst_cred) end
      ])

    assert {:ok, {outcome1, ack1}} = r1
    assert {:ok, {outcome2, ack2}} = r2
    assert Enum.sort([outcome1, outcome2]) == [:created, :updated]
    assert ack1.worktree_id == ack2.worktree_id

    # (b) Multi-row register/2 collision vs heartbeat/2 with REVERSED input order:
    #     Explicitly force `UUID_1 < UUID_2` while `local_worktree_id_1 > local_worktree_id_2`
    #     so old local-ID ordering would deterministically invert against canonical DB `id`
    #     ordering, then synchronize at the row-lock boundary via a real PostgreSQL blocker!
    [uuid_1, uuid_2] = Enum.sort([Ecto.UUID.generate(), Ecto.UUID.generate()])
    assert uuid_1 < uuid_2
    suffix = System.unique_integer([:positive])
    wt_a = worktree(inst, %{id: uuid_1, local_worktree_id: "wt-z-high-local-#{suffix}"})
    wt_b = worktree(inst, %{id: uuid_2, local_worktree_id: "wt-a-low-local-#{suffix}"})
    assert wt_a < wt_b

    row_a =
      Repo.one!(
        from(w in "worktrees",
          where: w.id == type(^wt_a, :binary_id),
          select: %{
            local_worktree_id: w.local_worktree_id,
            git_dir_fs_id: w.git_dir_fs_id,
            toplevel_fs_id: w.toplevel_fs_id
          }
        )
      )

    row_b =
      Repo.one!(
        from(w in "worktrees",
          where: w.id == type(^wt_b, :binary_id),
          select: %{
            local_worktree_id: w.local_worktree_id,
            git_dir_fs_id: w.git_dir_fs_id,
            toplevel_fs_id: w.toplevel_fs_id
          }
        )
      )

    # Reversed input order heartbeat vs cross-row colliding register (which locks BOTH rows in id ASC)!
    hb_multi = %{
      "instance_id" => inst.id,
      "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
      "worktrees" => [
        %{"local_worktree_id" => row_b.local_worktree_id, "read_only" => %{"branch" => "b"}},
        %{"local_worktree_id" => row_a.local_worktree_id, "read_only" => %{"branch" => "a"}}
      ],
      "harness" => %{},
      "harnesses" => []
    }

    assert row_a.local_worktree_id > row_b.local_worktree_id

    reg_cross = %{
      "instance_id" => inst.id,
      "worktree_id" => row_b.local_worktree_id,
      "git_dir_fs_id" => row_a.git_dir_fs_id,
      "toplevel_fs_id" => row_b.toplevel_fs_id,
      "display_path" => "/tmp/cross",
      "read_only" => %{}
    }

    # Hold a row lock on `wt_a` (the first canonical `ORDER BY id ASC` lock) on a third
    # connection so BOTH `heartbeat/2` and `register/2` queue simultaneously at the exact
    # PostgreSQL row-lock boundary before releasing, proving deterministic deadlock freedom!
    parent = self()

    blocker =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        Repo.transaction(fn ->
          %{rows: [[pg_pid]]} = Repo.query!("SELECT pg_backend_pid()")
          _ = Repo.one!(from(w in "worktrees", where: w.id == type(^wt_a, :binary_id), select: w.id, lock: "FOR UPDATE"))
          send(parent, {:blocker_locked, pg_pid})

          receive do
            :release_blocker -> :ok
          after
            5_000 -> :timeout
          end
        end)
      end)

    assert_receive {:blocker_locked, blocker_pg_pid}, 5_000

    t_hb =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)
        %{rows: [[pg_pid]]} = Repo.query!("SELECT pg_backend_pid()")
        send(parent, {:worker_pid, :hb, pg_pid})
        Worktrees.heartbeat(hb_multi, inst_cred)
      end)

    t_reg =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)
        %{rows: [[pg_pid]]} = Repo.query!("SELECT pg_backend_pid()")
        send(parent, {:worker_pid, :reg, pg_pid})
        Worktrees.register(reg_cross, inst_cred)
      end)

    assert_receive {:worker_pid, :hb, hb_pg_pid}, 5_000
    assert_receive {:worker_pid, :reg, reg_pg_pid}, 5_000
    assert hb_pg_pid != reg_pg_pid
    assert hb_pg_pid != blocker_pg_pid
    assert reg_pg_pid != blocker_pg_pid

    # R6-P3-01: Poll PostgreSQL `pg_stat_activity` + `pg_blocking_pids()` until BOTH distinct
    # worker sessions (`hb_pg_pid` AND `reg_pg_pid`) are genuinely blocked on the tuple-lock
    # queue rooted at `blocker_pg_pid` BEFORE releasing!
    wait_until_sessions_blocked_by!(blocker_pg_pid, [hb_pg_pid, reg_pg_pid], 5_000)
    send(blocker.pid, :release_blocker)

    assert {:ok, :ok} = Task.await(blocker, 10_000)
    hb_multi_res = Task.await(t_hb, 10_000)
    reg_cross_res = Task.await(t_reg, 10_000)

    assert {:ok, %{registered_worktrees: 2}} = hb_multi_res
    assert {:error, :worktree_identity_conflict} = reg_cross_res
  end

  test "P1-11: concurrent immediate webhook fallback vs queued-then-unqualified worker fallback produces ZERO deadlocks and ONE human-review Task" do
    prev_review = Application.get_env(:symmetry_control, :pr_review)
    on_exit(fn -> Application.put_env(:symmetry_control, :pr_review, prev_review) end)

    alice = user(%{"email" => "p111-race-#{System.unique_integer([:positive])}@example.com"})
    proj = project()

    ado_repo =
      repository(proj, %{provider: "azure_devops", full_name: "acme/core/p111-race", external_id: "repo-p111-race"})

    {ado_trig, _} =
      trigger(ado_repo, %{
        provider: "azure_devops",
        subscription_id: "ado-p111-race",
        organization: "acme",
        project_name: "core"
      })

    {_poster, _} = dedicated_poster(alice, "azure_devops", "ado-bot@acme.com")

    # 1. Ingest delivery #1 while qualified -> creates an unbound request with task_id = nil.
    Application.put_env(:symmetry_control, :pr_review,
      enabled: true,
      endpoint: "http://127.0.0.1:9/review",
      api_key: "review-key",
      providers: %{azure_devops: %{base_url: "http://127.0.0.1:9", token: "pat", organization: "acme", project: "core"}}
    )

    {:ok, {:created, queued_req}} =
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{provider: "azure_devops", pr_number: 55, unbound: true, delivery_id: "del-race-1", trigger_policy_rev: 1},
          ado_trig
        )
      end)

    assert queued_req.state == "unbound"
    assert is_nil(queued_req.task_id)

    # 2. Disable qualification, then RACE immediate webhook fallback (delivery #2) against
    #    worker fallback on queued delivery #1 across independent PG connections!
    Application.put_env(:symmetry_control, :pr_review, enabled: false, endpoint: nil, api_key: nil, providers: %{})

    [webhook_res, worker_res] =
      run_concurrent_connections([
        fn ->
          Repo.transaction(fn ->
            PrReview.ingest_delivery!(
              %{provider: "azure_devops", pr_number: 55, unbound: true, delivery_id: "del-race-2", trigger_policy_rev: 1},
              ado_trig
            )
          end)
        end,
        fn -> PrReview.run_review(queued_req.id) end
      ])

    assert {:ok, {_kind, _req}} = webhook_res
    assert {:ok, _req} = worker_res
    assert Repo.aggregate(from(t in "tasks", where: t.project_id == type(^proj, :binary_id)), :count) == 1
  end

  defp run_concurrent_connections(funs) do
    parent = self()

    tasks =
      for fun <- funs do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)
          send(parent, {:ready, self()})

          receive do
            :go -> :ok
          after
            5_000 -> :timeout
          end

          fun.()
        end)
      end

    for task <- tasks do
      pid = task.pid
      assert_receive {:ready, ^pid}, 5_000
    end

    for task <- tasks, do: send(task.pid, :go)
    Enum.map(tasks, &Task.await(&1, 10_000))
  end

  defp wait_until_sessions_blocked_by!(blocker_pg_pid, worker_pids, timeout_ms) do
    deadline = System.monotonic_time(:millisecond) + timeout_ms
    poll_sessions_blocked_by!(blocker_pg_pid, worker_pids, deadline)
  end

  defp poll_sessions_blocked_by!(blocker_pg_pid, worker_pids, deadline) do
    %{rows: rows} =
      Repo.query!(
        """
        SELECT a.pid, a.wait_event_type, a.wait_event, pg_blocking_pids(a.pid)
        FROM pg_stat_activity a
        WHERE a.pid = ANY($1::int[])
        """,
        [worker_pids]
      )

    # Both distinct sessions must be in `wait_event_type = 'Lock'` and blocked directly
    # by `blocker_pg_pid` OR transitively queued behind the other worker which is blocked
    # by `blocker_pg_pid` (PostgreSQL queues a second `FOR UPDATE` tuple lock behind the first!).
    allowed_blockers = MapSet.new([blocker_pg_pid | worker_pids])

    blocked_on_chain =
      Enum.filter(rows, fn [_pid, wait_type, _wait_event, blockers] ->
        wait_type == "Lock" and is_list(blockers) and
          Enum.any?(blockers, &MapSet.member?(allowed_blockers, &1))
      end)

    direct_on_blocker? =
      Enum.any?(rows, fn [_pid, wait_type, _wait_event, blockers] ->
        wait_type == "Lock" and is_list(blockers) and blocker_pg_pid in blockers
      end)

    cond do
      length(blocked_on_chain) == length(worker_pids) and direct_on_blocker? ->
        :ok

      System.monotonic_time(:millisecond) >= deadline ->
        flunk(
          "timed out waiting for PG sessions #{inspect(worker_pids)} blocked on pid #{blocker_pg_pid} (saw #{inspect(rows)})"
        )

      true ->
        Process.sleep(15)
        poll_sessions_blocked_by!(blocker_pg_pid, worker_pids, deadline)
    end
  end
end
