defmodule SymmetryControl.RunStopsBackfillTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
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
    # A was overwritten by B. Only the handoff authenticates C's bare receipt.
    for {id, evidence} <- [{worktree, b}, {bare_worktree, c["stop_proof"]}, {other_bare_worktree, d["stop_proof"]}] do
      Repo.insert_all("worktree_claims", [
        %{instance_id: Ecto.UUID.dump!(instance.id), worktree_id: Ecto.UUID.dump!(id), last_stop_proof: evidence}
      ])
    end

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: Ecto.UUID.dump!(task),
        worktree_id: Ecto.UUID.dump!(bare_worktree),
        switch_id: Ecto.UUID.bingenerate(),
        from_run_id: Ecto.UUID.dump!(c["run_id"]),
        from_fence: c["fence"],
        stop_proof: Map.merge(c["stop_proof"], c["fence"]),
        state: "completed"
      }
    ])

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
