defmodule SymmetryControl.SettleRuns0048aTest do
  @moduledoc """
  Goal 0048a: durable interactive End, atomic switch-source Stop/End, terminal
  request states, and the stopping guard.
  """

  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Clock
  alias SymmetryControl.Cutover.Inventory
  alias SymmetryControl.Gdd
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Switches

  @proof %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

  setup do
    alice = user(%{"email" => "settle-0048a-#{System.unique_integer([:positive])}@example.com"})
    project_id = project()
    {instance, _token} = instance(alice)
    worktree = worktree(instance)

    task =
      task(project_id, alice, %{
        execution_mode: "interactive",
        host_instance_id: instance.id,
        worktree_id: worktree
      })

    room = workroom(project_id, %{task_id: task, max_agent_hops: 3})

    %{
      alice: alice,
      project_id: project_id,
      instance: instance,
      worktree: worktree,
      task: task,
      room: room
    }
  end

  test "End settles Run and Request, holds failures for human without requeue, and preserves superseded requests", ctx do
    run = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task, access_mode: "readonly"})
    start_turn(run)
    transition = "interactive-end-done"
    body = terminal_body(run, transition, "succeeded")

    assert {:ok, {:accepted, receipt}} =
             Runs.settle_terminal(run.run_id, transition, body, instance_credential(ctx.instance))

    assert receipt["state"] == "succeeded"
    assert Repo.one!(from(r in "runs", where: r.id == type(^run.run_id, :binary_id), select: r.state)) == "succeeded"

    assert Repo.one!(from(e in "execution_requests", where: e.id == type(^run.request_id, :binary_id), select: e.state)) ==
             "done"

    assert Repo.one!(from(r in "runs", where: r.id == type(^run.run_id, :binary_id), select: r.active_turn_id)) == nil

    assert {:ok, {:replayed, replay}} =
             Runs.settle_terminal(run.run_id, transition, body, instance_credential(ctx.instance))

    assert replay["state"] == "succeeded"
    assert replay["transition_id"] == transition

    assert Repo.one!(from(e in "execution_requests", where: e.id == type(^run.request_id, :binary_id), select: e.state)) ==
             "done"

    failed = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task, access_mode: "readonly"})
    failed_transition = "interactive-end-failed"

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(
               failed.run_id,
               failed_transition,
               terminal_body(failed, failed_transition, "failed"),
               instance_credential(ctx.instance)
             )

    assert Repo.one!(
             from(e in "execution_requests", where: e.id == type(^failed.request_id, :binary_id), select: e.state)
           ) == "held_for_human"

    assert {:error, :no_runnable_request} =
             Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{request_id: failed.request_id})

    superseded = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task, access_mode: "readonly"})

    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^superseded.request_id, :binary_id)),
      set: [state: "superseded"]
    )

    superseded_transition = "interactive-end-superseded"

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(
               superseded.run_id,
               superseded_transition,
               terminal_body(superseded, superseded_transition, "succeeded"),
               instance_credential(ctx.instance)
             )

    assert Repo.one!(
             from(e in "execution_requests", where: e.id == type(^superseded.request_id, :binary_id), select: e.state)
           ) == "superseded"
  end

  test "switch stop ends the source Run and Request in the same transaction before completion admits the target",
       ctx do
    _bundle = bundle_revision()
    run = writer_run(ctx, %{task_id: ctx.task})
    turn = start_turn(run)

    {:ok, approval} =
      Approvals.request(ctx.room, run.run_id, instance_credential(ctx.instance), %{
        claim_id: run.claim_id,
        generation: run.generation,
        runtime_epoch: run.runtime_epoch,
        turn_id: turn.turn_id,
        payload: %{"tool" => "shell"}
      })

    assert {:ok, initiated} =
             Switches.initiate(ctx.task, user_credential(ctx.alice), %{
               from_run_id: run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    assert Repo.one!(from(r in "runs", where: r.id == type(^run.run_id, :binary_id), select: r.state)) == "stopping"

    assert Repo.one!(
             from(a in "approval_requests", where: a.id == type(^approval.approval_id, :binary_id), select: a.status)
           ) == "expired"

    proof = fenced_proof(run)

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => run.run_id,
      "stop_proof" => proof,
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, {:accepted, _receipt}} =
             Runs.record_stop_proof(initiated.switch_id, stop_body, instance_credential(ctx.instance))

    source =
      Repo.one!(
        from(r in "runs",
          where: r.id == type(^run.run_id, :binary_id),
          select: %{state: r.state, terminal: r.terminal_transition_id, active_turn: r.active_turn_id}
        )
      )

    assert source == %{
             state: "stopped",
             terminal: "switch-stop-" <> initiated.switch_id,
             active_turn: nil
           }

    assert Repo.one!(from(e in "execution_requests", where: e.id == type(^run.request_id, :binary_id), select: e.state)) ==
             "done"

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.target_agent_profile == "claude_code" and
                   e.disposition == "wake"
             )
           )

    assert {:ok, %{state: "completed"}} =
             Switches.complete(
               initiated.switch_id,
               instance_credential(ctx.instance),
               completion_body(ctx.worktree, run, initiated.switch_id, proof)
             )

    assert Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.target_agent_profile == "claude_code" and
                   e.disposition == "wake" and e.state == "pending"
             )
           )

    assert {:ok, {:replayed, _receipt}} =
             Runs.record_stop_proof(initiated.switch_id, stop_body, instance_credential(ctx.instance))

    assert Repo.one!(
             from(c in "worktree_claims", where: c.worktree_id == type(^ctx.worktree, :binary_id), select: c.owner_run_id)
           ) == nil

    expiry = Repo.one!(from(l in "leases", where: l.run_id == type(^run.run_id, :binary_id), select: l.expires_at))
    Clock.put_test_time(DateTime.shift(expiry, second: 481))

    assert {:ok, {:replayed, terminal_receipt}} =
             Runs.settle_terminal(
               run.run_id,
               "switch-stop-" <> initiated.switch_id,
               terminal_body(run, "switch-stop-" <> initiated.switch_id, "stopped"),
               instance_credential(ctx.instance)
             )

    assert terminal_receipt["state"] == "stopped"
    Clock.clear_test_time()

    inventory = Inventory.build(%{}, %{})
    refute Enum.any?(inventory["residuals"]["active_runs"], &(&1["run_id"] == run.run_id))
    refute Enum.any?(inventory["residuals"]["worktree_claims"], &(&1["worktree_id"] == ctx.worktree))
    refute Enum.any?(inventory["residuals"]["active_switch_handoffs"], &(&1["switch_id"] == initiated.switch_id))

    assert {:ok, resumed} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert resumed.mode_generation == 2
  end

  test "pause cannot move a stopping Run back to running through Start or publish", ctx do
    task =
      task(ctx.project_id, ctx.alice, %{
        execution_mode: "gdd",
        host_instance_id: ctx.instance.id,
        worktree_id: ctx.worktree
      })

    room = workroom(ctx.project_id, %{task_id: task, max_agent_hops: 3})
    run = writer_run(%{ctx | task: task, room: room}, %{task_id: task})
    turn = start_turn(run)

    assert {:ok, %{pausing: true}} =
             Driver.pause_take_over(task, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert Repo.one!(from(r in "runs", where: r.id == type(^run.run_id, :binary_id), select: r.state)) == "stopping"

    room_seq = Repo.one!(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.room_seq))
    Runs.update!(run.run_id, observed_room_seq: room_seq)

    assert {:ok, _receipt} =
             Messages.publish_reply(room, run.run_id, run_credential(run), %{
               claim_id: run.claim_id,
               generation: 1,
               runtime_epoch: 0,
               turn_id: turn.turn_id,
               body: "reply while stopping"
             })

    assert Repo.one!(from(r in "runs", where: r.id == type(^run.run_id, :binary_id), select: r.state)) == "stopping"

    assert Repo.one!(from(e in "execution_requests", where: e.id == type(^run.request_id, :binary_id), select: e.state)) ==
             "running"

    new_turn_attrs = %{
      turn_id: "turn-after-stop",
      steer_mode: "native_mid_turn",
      seed_room_seq: room_seq,
      redaction_version: 0,
      runtime_epoch: 0,
      claim_id: run.claim_id,
      generation: 1
    }

    result = Steering.start_turn(run.run_id, run_credential(run), new_turn_attrs)
    assert Repo.one!(from(r in "runs", where: r.id == type(^run.run_id, :binary_id), select: r.state)) == "stopping"
    assert {:error, :run_not_active} = result
  end

  test "End without Stop keeps the writer claim owned", ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    transition = "writer-end-without-stop"

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(
               run.run_id,
               transition,
               terminal_body(run, transition, "succeeded"),
               instance_credential(ctx.instance)
             )

    assert Repo.one!(from(r in "runs", where: r.id == type(^run.run_id, :binary_id), select: r.state)) ==
             "succeeded"

    assert Repo.one!(from(e in "execution_requests", where: e.id == type(^run.request_id, :binary_id), select: e.state)) ==
             "done"

    assert Repo.one!(
             from(c in "worktree_claims",
               where:
                 c.instance_id == type(^ctx.instance.id, :binary_id) and
                   c.worktree_id == type(^ctx.worktree, :binary_id),
               select: c.owner_run_id
             )
           ) == Ecto.UUID.dump!(run.run_id)
  end

  test "source End(stopped) before switch stop preserves the stopped Run and Request through completion",
       ctx do
    _bundle = bundle_revision()
    run = writer_run(ctx, %{task_id: ctx.task})
    _turn = start_turn(run)

    assert {:ok, initiated} =
             Switches.initiate(ctx.task, user_credential(ctx.alice), %{
               from_run_id: run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    end_transition = "end-daemon-won"

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(
               run.run_id,
               end_transition,
               terminal_body(run, end_transition, "stopped"),
               instance_credential(ctx.instance)
             )

    assert Repo.one!(
             from(r in "runs",
               where: r.id == type(^run.run_id, :binary_id),
               select: %{state: r.state, terminal: r.terminal_transition_id, active_turn: r.active_turn_id}
             )
           ) == %{state: "stopped", terminal: end_transition, active_turn: nil}

    assert Repo.one!(from(e in "execution_requests", where: e.id == type(^run.request_id, :binary_id), select: e.state)) ==
             "done"

    proof = fenced_proof(run)

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => run.run_id,
      "stop_proof" => proof,
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, {:accepted, _receipt}} =
             Runs.record_stop_proof(initiated.switch_id, stop_body, instance_credential(ctx.instance))

    assert Repo.one!(
             from(r in "runs",
               where: r.id == type(^run.run_id, :binary_id),
               select: %{state: r.state, terminal: r.terminal_transition_id}
             )
           ) == %{state: "stopped", terminal: end_transition}

    assert Repo.one!(from(e in "execution_requests", where: e.id == type(^run.request_id, :binary_id), select: e.state)) ==
             "done"

    assert {:ok, %{state: "completed"}} =
             Switches.complete(
               initiated.switch_id,
               instance_credential(ctx.instance),
               completion_body(ctx.worktree, run, initiated.switch_id, proof)
             )

    assert Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.target_agent_profile == "claude_code" and
                   e.disposition == "wake" and e.state == "pending"
             )
           )

    expiry = Repo.one!(from(l in "leases", where: l.run_id == type(^run.run_id, :binary_id), select: l.expires_at))
    Clock.put_test_time(DateTime.shift(expiry, second: 481))

    assert {:ok, {:replayed, terminal_receipt}} =
             Runs.settle_terminal(
               run.run_id,
               end_transition,
               terminal_body(run, end_transition, "stopped"),
               instance_credential(ctx.instance)
             )

    assert terminal_receipt["state"] == "stopped"
    Clock.clear_test_time()
  end

  defp writer_run(ctx, attrs) do
    run = run(ctx.instance, ctx.alice, ctx.room, Map.put(attrs, :access_mode, "writer"))
    claim(ctx.instance, ctx.worktree, run)
    run
  end

  defp terminal_body(run, transition, state) do
    %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => run.generation,
      "claim_id" => run.claim_id,
      "transition_id" => transition,
      "state" => state,
      "runtime_epoch" => run.runtime_epoch
    }
  end

  defp fenced_proof(run) do
    Map.merge(@proof, %{
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "owner_session_id" => run.harness_session_id,
      "launch_id" => "launch-" <> run.run_id,
      "receipt_id" => "rcpt-" <> run.run_id
    })
  end

  defp completion_body(worktree, run, switch_id, proof) do
    %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "worktree_id" => worktree,
      "from_run_id" => run.run_id,
      "outcome" => "completed",
      "stop_proof" => proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "seed-after-switch",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 1
        }
      }
    }
  end
end
