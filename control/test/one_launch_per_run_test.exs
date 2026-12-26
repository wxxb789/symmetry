defmodule SymmetryControl.OneLaunchPerRunTest do
  @moduledoc """
  Goal 0047c: one launch per Run. After an accepted Stop, the same Run cannot reacquire the
  worktree under another launch or receipt, including while stopping or after a switch
  completes; a new Run on the same worktree can acquire it.
  """

  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @proof %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

  setup do
    alice = user(%{"email" => "one-launch-#{System.unique_integer([:positive])}@example.com"})
    project_id = project()
    {instance, _token} = instance(alice)
    worktree = worktree(instance)
    task = task(project_id, alice, %{execution_mode: "gdd", mode_generation: 1, host_instance_id: instance.id, worktree_id: worktree})
    room = workroom(project_id, %{task_id: task})

    %{alice: alice, instance: instance, worktree: worktree, task: task, room: room}
  end

  test "a stopping run cannot reacquire after its accepted stop", ctx do
    writer = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, writer)
    credential = Credential.instance(ctx.instance, ctx.alice)
    fence = WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_fence
    release_attrs = release_attrs(writer, fence)

    assert {:ok, %{pausing: true}} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert Repo.one!(from(r in "runs", where: r.id == type(^writer.run_id, :binary_id), select: r.state)) ==
             "stopping"

    assert {:ok, %{replayed: false}} = WriterLock.release!(ctx.worktree, credential, release_attrs)
    assert RunStops.stopped?(writer.run_id)
    stops = stop_rows(writer.run_id)
    claim_after = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after.owner_run_id == nil

    replacement = %{fence | "launch_id" => "launch-replacement", "receipt_id" => "rcpt-replacement"}
    assert {:error, :ownership_lost} =
             WriterLock.acquire!(ctx.worktree, credential, Map.put(replacement, "run_id", writer.run_id))

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after
    assert stop_rows(writer.run_id) == stops

    new_run = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task})
    assert {:ok, %{acquired: true}} = WriterLock.acquire!(ctx.worktree, credential, fence_for(new_run))
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == new_run.run_id
    assert {:error, :ownership_lost} =
             WriterLock.acquire!(ctx.worktree, credential, Map.put(replacement, "run_id", writer.run_id))
    assert stop_rows(writer.run_id) == stops
  end

  test "a switch-stopped source run cannot reacquire after completion while a new run can", ctx do
    writer = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, writer)
    credential = Credential.instance(ctx.instance, ctx.alice)
    fence = WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_fence

    assert {:ok, %{switch_id: switch_id}} =
             Switches.initiate(ctx.task, user_credential(ctx.alice), %{
               from_run_id: writer.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    stop_proof =
      Map.merge(@proof, %{
        "claim_id" => fence["claim_id"],
        "generation" => fence["generation"],
        "runtime_epoch" => fence["runtime_epoch"],
        "owner_session_id" => fence["owner_session_id"],
        "launch_id" => fence["launch_id"],
        "receipt_id" => fence["receipt_id"]
      })

    assert {:ok, {:accepted, _}} =
             Runs.record_stop_proof(
               switch_id,
               %{
                 "schema_version" => "symmetry.v2.switch_receipt",
                 "switch_id" => switch_id,
                 "worktree_id" => ctx.worktree,
                 "from_run_id" => writer.run_id,
                 "stop_proof" => stop_proof,
                 "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
               },
               credential
             )

    assert {:ok, %{state: "completed"}} =
             Switches.complete(switch_id, credential, %{
               "schema_version" => "symmetry.v2.switch_completion",
               "switch_id" => switch_id,
               "worktree_id" => ctx.worktree,
               "from_run_id" => writer.run_id,
               "outcome" => "completed",
               "stop_proof" => stop_proof,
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
             })

    assert Repo.one!(from(r in "runs", where: r.id == type(^writer.run_id, :binary_id), select: r.state)) ==
             "stopped"

    claim_after = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after.owner_run_id == nil
    assert claim_after.active_switch_id == nil
    stops = stop_rows(writer.run_id)
    assert [{launch, _, _, _}] = stops
    assert launch == fence["launch_id"]

    changed = %{fence | "launch_id" => "launch-after-switch", "receipt_id" => "rcpt-after-switch"}
    assert {:error, :run_not_active} = WriterLock.acquire!(ctx.worktree, credential, Map.put(changed, "run_id", writer.run_id))
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after
    assert stop_rows(writer.run_id) == stops

    new_run = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task})
    assert {:ok, %{acquired: true}} = WriterLock.acquire!(ctx.worktree, credential, fence_for(new_run))
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == new_run.run_id
    assert {:error, :run_not_active} = WriterLock.acquire!(ctx.worktree, credential, Map.put(changed, "run_id", writer.run_id))
    assert stop_rows(writer.run_id) == stops
  end

  defp release_attrs(run, fence) do
    Map.merge(fence, %{
      "run_id" => run.run_id,
      "stop_proof" => Map.merge(@proof, %{"launch_id" => fence["launch_id"], "receipt_id" => fence["receipt_id"]})
    })
  end

  defp fence_for(run) do
    %{
      run_id: run.run_id,
      claim_id: run.claim_id,
      generation: 1,
      runtime_epoch: 0,
      launch_id: "launch-" <> run.run_id,
      receipt_id: "rcpt-" <> run.run_id
    }
  end

  defp stop_rows(run_id) do
    Repo.all(
      from(s in "run_stops",
        where: s.run_id == type(^run_id, :binary_id),
        order_by: s.launch_id,
        select: {s.launch_id, s.proof_sha256, s.accepted_at, s.worktree_id}
      )
    )
  end
end
