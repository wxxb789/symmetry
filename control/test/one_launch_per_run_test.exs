defmodule SymmetryControl.OneLaunchPerRunTest do
  @moduledoc """
  Goal 0047c: one launch per Run. After an accepted Stop, neither Admit replay nor a new
  claim against the source request can reoccupy the worktree. A new Run on a new request can.
  """

  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees.WriterLock

  @local_id String.duplicate("a", 64)

  setup do
    alice = user(%{"email" => "one-launch-#{System.unique_integer([:positive])}@example.com"})
    project_id = project()
    {instance, _token} = instance(alice)
    worktree = worktree(instance, %{local_worktree_id: @local_id})

    task =
      task(project_id, alice, %{
        execution_mode: "gdd",
        mode_generation: 1,
        host_instance_id: instance.id,
        worktree_id: worktree
      })

    room = workroom(project_id, %{task_id: task})

    %{
      alice: alice,
      instance: instance,
      credential: instance_credential(instance),
      worktree: worktree,
      task: task,
      room: room
    }
  end

  test "a stopping run cannot reacquire after its accepted stop", ctx do
    attrs = pending_admit(ctx)
    assert {:ok, writer} = admit(ctx, attrs)
    run_id = writer["run_id"]
    release = release_attrs(writer, @local_id)

    assert {:ok, %{pausing: true}} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert Repo.one!(from(r in "runs", where: r.id == type(^run_id, :binary_id), select: r.state)) == "stopping"

    assert {:ok, %{replayed: false}} = WriterLock.release!(ctx.worktree, ctx.credential, release)
    assert [{proof, _, _, _}] = stops = stop_rows(run_id)
    assert proof == release["stop_proof"]
    claim_after = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after.owner_run_id == nil

    assert {:error, :run_already_active} = admit(ctx, attrs)
    assert {:error, :no_runnable_request} = admit(ctx, %{attrs | claim_id: Ecto.UUID.generate()})
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after

    assert {:ok, successor} = admit(ctx, pending_admit(ctx))
    assert successor["run_id"] != run_id
    claim_with_successor = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_with_successor.owner_run_id == successor["run_id"]
    assert {:error, :run_already_active} = admit(ctx, attrs)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_successor
    assert stop_rows(run_id) == stops
  end

  test "a switch-stopped source run cannot reacquire after completion while a new run can", ctx do
    attrs = pending_admit(ctx)
    assert {:ok, writer} = admit(ctx, attrs)
    run_id = writer["run_id"]

    assert {:ok, %{switch_id: switch_id}} =
             Switches.initiate(ctx.task, user_credential(ctx.alice), %{
               from_run_id: run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    proof = stop_proof(writer)

    assert {:ok, {:accepted, _}} =
             Runs.record_stop_proof(
               switch_id,
               %{
                 "schema_version" => "symmetry.v2.switch_receipt",
                 "switch_id" => switch_id,
                 "stop_proof" => proof,
                 "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
               },
               ctx.credential
             )

    assert {:ok, %{state: "completed", wake_request_id: target_request_id}} =
             Switches.complete(switch_id, ctx.credential, %{
               "schema_version" => "symmetry.v2.switch_completion",
               "switch_id" => switch_id,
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
             })

    assert Repo.one!(from(r in "runs", where: r.id == type(^run_id, :binary_id), select: r.state)) == "stopped"

    claim_after = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after.owner_run_id == nil
    assert claim_after.active_switch_id == nil
    assert [{^proof, _, _, _}] = stops = stop_rows(run_id)

    assert {:error, :run_not_active} = admit(ctx, attrs)
    assert {:error, :no_runnable_request} = admit(ctx, %{attrs | claim_id: Ecto.UUID.generate()})
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after

    assert {:ok, %{"target_agent_profile" => "claude_code"} = successor} = admit(ctx, admit_attrs(target_request_id))
    assert successor["run_id"] != run_id
    claim_with_successor = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_with_successor.owner_run_id == successor["run_id"]
    assert {:error, :run_not_active} = admit(ctx, attrs)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_successor
    assert stop_rows(run_id) == stops
  end

  defp pending_admit(ctx) do
    %{
      workroom_id: ctx.room,
      task_id: ctx.task,
      kind: "chat_turn",
      disposition: "wake",
      target_agent_profile: "codex",
      cause_event_seq: System.unique_integer([:positive]),
      epoch_id: 0
    }
    |> Admission.insert_request!()
    |> admit_attrs()
  end

  defp admit_attrs(request_id),
    do: %{request_id: request_id, claim_id: Ecto.UUID.generate(), local_worktree_id: @local_id}

  defp admit(ctx, attrs), do: Admission.admit_next(ctx.room, ctx.credential, attrs)

  defp stop_rows(run_id) do
    Repo.all(
      from(s in "run_stops",
        where: s.run_id == type(^run_id, :binary_id),
        select: {s.stop_proof, s.proof_sha256, s.accepted_at, s.worktree_id}
      )
    )
  end
end
