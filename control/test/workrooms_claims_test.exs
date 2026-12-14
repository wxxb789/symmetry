defmodule SymmetryControl.Workrooms.ClaimsTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Repo
  alias SymmetryControl.Worktrees.WriterLock

  setup do
    user = user()
    project = project()
    {instance_record, _token} = instance(user)
    room = workroom(project, %{max_agent_hops: 2})
    worktree = worktree(instance_record)

    %{
      user: user,
      project: project,
      instance: instance_record,
      room: room,
      worktree: worktree,
      credential: user_credential(user)
    }
  end

  test "exactly one writer acquires a dirty worktree and a same-owner retry is idempotent", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)
    run2 = run(ctx.instance, ctx.user, ctx.room)

    assert {:ok, first} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    refute first.replayed

    assert {:ok, replay} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    assert replay.replayed

    assert {:error, :worktree_claimed} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run2.run_id,
               claim_id: run2.claim_id,
               generation: 1,
               runtime_epoch: 0
             })
  end

  test "concurrent writers serialize to one owner", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)
    run2 = run(ctx.instance, ctx.user, ctx.room)
    instance_credential = instance_credential(ctx.instance)

    parent = self()

    tasks =
      Enum.map([run1, run2], fn run ->
        Task.async(fn ->
          Sandbox.allow(Repo, parent, self())

          result =
            WriterLock.acquire!(ctx.worktree, instance_credential, %{
              run_id: run.run_id,
              claim_id: run.claim_id,
              generation: 1,
              runtime_epoch: 0
            })

          {run.run_id, result}
        end)
      end)

    results = Task.await_many(tasks, 10_000)

    successes = Enum.filter(results, fn {_run_id, result} -> match?({:ok, _}, result) end)
    failures = Enum.filter(results, fn {_run_id, result} -> match?({:error, :worktree_claimed}, result) end)

    assert length(successes) == 1
    assert length(failures) == 1

    {winner_run_id, _ok} = hd(successes)
    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim.owner_run_id == winner_run_id
  end

  test "release requires a durable same-owner stop proof and never clears a replacement", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)
    run2 = run(ctx.instance, ctx.user, ctx.room)

    {:ok, _} =
      WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
        run_id: run1.run_id,
        claim_id: run1.claim_id,
        generation: 1,
        runtime_epoch: 0
      })

    assert {:error, :unproven_stop} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               stop_proof: %{"wait_stopped" => false, "os_mechanism" => "windows_job_object"}
             })

    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

    assert {:ok, released} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    refute released.replayed

    assert {:ok, replay} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    assert replay.replayed

    assert {:ok, _} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run2.run_id,
               claim_id: run2.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    assert {:error, :worktree_claim_not_owned} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run2.run_id
  end

  test "release without runtime_epoch fails closed instead of matching an epoch-0 claim", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)

    assert {:ok, _} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

    assert {:error, :invalid_fence} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               stop_proof: proof
             })

    assert {:error, :invalid_fence} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: nil,
               stop_proof: proof
             })

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run1.run_id

    # The exact same request with the proven epoch still releases the claim.
    assert {:ok, _} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil
  end

  test "a stale generation cannot acquire and an active switch blocks admission", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)

    assert {:ok, _} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    assert {:error, :ownership_lost} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 2,
               runtime_epoch: 0
             })

    Repo.update_all(
      from(c in "worktree_claims",
        where: c.worktree_id == type(^ctx.worktree, :binary_id)
      ),
      set: [active_switch_id: Ecto.UUID.dump!(Ecto.UUID.generate())]
    )

    run2 = run(ctx.instance, ctx.user, ctx.room)

    assert {:error, :switch_in_progress} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run2.run_id,
               claim_id: run2.claim_id,
               generation: 1,
               runtime_epoch: 0
             })
  end

  test "readonly runs cannot acquire the physical writer lock", ctx do
    ro_run = run(ctx.instance, ctx.user, ctx.room, %{access_mode: "readonly"})

    assert {:error, :run_not_writer} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: ro_run.run_id,
               claim_id: ro_run.claim_id,
               generation: 1,
               runtime_epoch: 0
             })
  end
end
