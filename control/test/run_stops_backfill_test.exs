defmodule SymmetryControl.RunStopsBackfillTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.{CanonicalJson, Repo, Runs}
  alias SymmetryControl.Repo.Migrations.ImmutableRunStops
  alias SymmetryControl.Worktrees.WriterLock

  setup_all do
    if !Code.ensure_loaded?(ImmutableRunStops),
      do: Code.require_file("../priv/repo/migrations/20261225000000_immutable_run_stops.exs", __DIR__)

    :ok
  end

  test "backfill preserves retained evidence, not an overwritten direct stop or a bare receipt" do
    user = user()
    {instance, _} = instance(user)
    project = project()
    worktree = worktree(instance)
    bare_worktree = worktree(instance)
    task = task(project, user, %{worktree_id: worktree, host_instance_id: instance.id})
    room = workroom(project, %{task_id: task})
    credential = instance_credential(instance)
    a = legacy_stop(run(instance, user, room))
    b = legacy_stop(run(instance, user, room))
    c = legacy_stop(run(instance, user, room))
    d = legacy_stop(run(instance, user, room))

    other_bare_worktree = worktree(instance)
    # A was overwritten by B, which agrees with its handoff. Only the handoff
    # authenticates C's bare receipt.
    for {id, evidence} <- [{worktree, b}, {bare_worktree, c["stop_proof"]}, {other_bare_worktree, d["stop_proof"]}] do
      insert_claim_stop(instance.id, id, evidence)
    end

    insert_handoff(task, worktree, b)
    insert_handoff(task, bare_worktree, c)

    ImmutableRunStops.backfill(Repo)

    stop_ids = from(s in "run_stops", select: s.run_id) |> Repo.all() |> Enum.map(&Ecto.UUID.load!/1)
    assert Enum.sort(stop_ids) == Enum.sort([b["run_id"], c["run_id"]])
    claim = WriterLock.fetch(instance.id, worktree)

    assert {:error, :worktree_claim_not_owned} = WriterLock.release!(worktree, credential, release(a))
    assert {:ok, %{replayed: true}} = WriterLock.release!(worktree, credential, release(b))
    assert {:ok, %{replayed: true}} = WriterLock.release!(bare_worktree, credential, release(c))
    assert {:error, :worktree_claim_not_owned} = WriterLock.release!(other_bare_worktree, credential, release(d))
    assert WriterLock.fetch(instance.id, worktree) == claim
  end

  test "colliding historical receipts keep their independent exact replay paths" do
    user = user()
    {instance, _} = instance(user)
    project = project()
    worktree = worktree(instance)
    task = task(project, user, %{worktree_id: worktree, host_instance_id: instance.id})
    room = workroom(project, %{task_id: task})
    credential = instance_credential(instance)
    switch_stop = legacy_stop(run(instance, user, room))

    direct_stop =
      switch_stop
      |> put_in(["fence", "receipt_id"], "second-receipt")
      |> put_in(["stop_proof", "receipt_id"], "second-receipt")

    insert_claim_stop(instance.id, worktree, direct_stop)
    {switch, body} = insert_handoff(task, worktree, switch_stop)

    ImmutableRunStops.backfill(Repo)

    run_id = switch_stop["run_id"]
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run_id, :binary_id)))

    successor = run(instance, user, room)
    claim(instance, worktree, successor)
    assert {:ok, %{replayed: false}} = WriterLock.release!(worktree, credential, release(legacy_stop(successor)))
    retained_claim = WriterLock.fetch(instance.id, worktree)
    assert retained_claim.last_stop_proof == direct_stop

    assert {:ok, %{replayed: true}} = WriterLock.release!(worktree, credential, release(direct_stop))
    assert {:ok, %{replayed: true}} = WriterLock.release!(worktree, credential, release(switch_stop))
    assert {:ok, {:replayed, _}} = Runs.record_stop_proof(switch, body, credential)

    altered = put_in(body, ["stop_proof", "os_mechanism"], "windows_job_object")
    assert {:error, :idempotency_conflict} = Runs.record_stop_proof(switch, altered, credential)
    assert WriterLock.fetch(instance.id, worktree) == retained_claim
  end

  defp insert_claim_stop(instance, worktree, evidence) do
    Repo.insert_all("worktree_claims", [
      %{instance_id: Ecto.UUID.dump!(instance), worktree_id: Ecto.UUID.dump!(worktree), last_stop_proof: evidence}
    ])
  end

  defp insert_handoff(task, worktree, stop) do
    switch = Ecto.UUID.generate()
    proof = Map.merge(stop["stop_proof"], stop["fence"])

    body = %{
      "switch_id" => switch,
      "worktree_id" => worktree,
      "from_run_id" => stop["run_id"],
      "stop_proof" => proof,
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: Ecto.UUID.dump!(task),
        worktree_id: Ecto.UUID.dump!(worktree),
        switch_id: Ecto.UUID.dump!(switch),
        from_run_id: Ecto.UUID.dump!(stop["run_id"]),
        from_fence: stop["fence"],
        stop_proof: proof,
        stop_receipt_body: body,
        stop_receipt_sha256: CanonicalJson.sha256(body),
        state: "completed"
      }
    ])

    {switch, body}
  end

  defp legacy_stop(run) do
    fence = WriterLock.fence(%{run_id: run.run_id, claim_id: run.claim_id, generation: 1, runtime_epoch: 0})

    %{
      "run_id" => run.run_id,
      "fence" => fence,
      "stop_proof" =>
        Map.merge(Map.take(fence, ~w(launch_id receipt_id)), %{
          "wait_stopped" => true,
          "os_mechanism" => "linux_process_group"
        })
    }
  end

  defp release(stop), do: Map.merge(stop["fence"], Map.take(stop, ~w(run_id stop_proof)))
end
