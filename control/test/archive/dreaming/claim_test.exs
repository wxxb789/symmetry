defmodule SymmetryControl.Archive.Dreaming.ClaimTest do
  # async: false because the Dream config is application env.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.SchedulerWorker
  alias SymmetryControl.Archive.Dreaming.Worker
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do
    ArchiveWorld.dream_env()
    {:ok, world: ArchiveWorld.new()}
  end

  defp claim(world, owner \\ "w"), do: Dreaming.claim(world.project_id, owner: owner)

  defp recent, do: %{"last_activity_at" => DateTime.to_iso8601(DateTime.utc_now())}

  test "only terminal or idle ad-hoc human sessions with real turns count as evidence",
       %{world: world} do
    ArchiveWorld.dream_env(min_sessions: 2)
    ArchiveWorld.session!(world, ["idle"])

    ArchiveWorld.session!(world, ["active"], recent())
    ArchiveWorld.session!(world, ["still running"], %{"outcome" => "active"})
    ArchiveWorld.session!(world, [Archive.turn(1, "seed", %{"is_imported_seed" => true})])
    automation = ArchiveWorld.new(project_id: world.project_id, instance_kind: "automation")
    ArchiveWorld.session!(automation, ["automated"], %{"outcome" => "succeeded"})

    assert claim(world) == {:error, :insufficient_evidence}

    ArchiveWorld.session!(world, ["finished"], Map.put(recent(), "outcome", "failed"))
    assert {:ok, claim} = claim(world)
    assert claim.turns |> Enum.map(& &1["content_text"]) |> Enum.sort() == ["finished", "idle"]
  end

  test "the scheduler enqueues projects with idle work, never automation-only ones",
       %{world: world} do
    automation = ArchiveWorld.new(instance_kind: "automation")
    busy = ArchiveWorld.new()
    ArchiveWorld.session!(world, ["idle"])
    ArchiveWorld.session!(automation, ["automated"], %{"outcome" => "succeeded"})
    ArchiveWorld.session!(busy, ["active"], recent())

    assert SchedulerWorker.perform(%Oban.Job{}) == :ok

    assert Enum.map(rows("oban_jobs", worker: inspect(Worker)), & &1.args) ==
             [%{"project_id" => world.project_id}]
  end

  test "a claim records its attempt, frozen inputs, reservation and bounded prompt",
       %{world: world} do
    ArchiveWorld.dream_env(max_input_bytes: 4_000)
    %{turn_ids: ids} = ArchiveWorld.session!(world, for(n <- 1..8, do: "#{n} #{String.duplicate("z", 900)}"))

    assert {:ok, claim} = claim(world)
    assert byte_size(Jason.encode!(claim.prompt)) <= 4_000
    assert claim.prompt["max_completion_tokens"] == 8_000

    gathered = Enum.map(claim.turns, & &1["turn_id"])
    assert gathered != [] and length(gathered) < length(ids)

    inputs = rows("dream_attempt_inputs", claim_attempt_id: claim.attempt_id)
    assert Enum.sort(Enum.map(inputs, & &1.turn_id)) == Enum.sort(gathered)
    assert Enum.all?(inputs, &(&1.input_kind == "gathered"))

    assert %{dispatch_state: "claimed", finished_at: nil, reserved_budget_microusd: reserved} =
             row!("dream_claim_attempts", claim_attempt_id: claim.attempt_id)

    assert reserved == claim.reserved_budget_microusd
  end

  test "a live lease blocks other claimers and the worker leaves it alone", %{world: world} do
    ArchiveWorld.session!(world, ["x"])
    {:ok, claim} = claim(world)

    assert claim(world, "other") == {:error, :claim_held}
    assert Worker.perform(%Oban.Job{id: 1, args: %{"project_id" => world.project_id}}) == :ok
    assert [%{claim_attempt_id: id}] = rows("dream_claim_attempts", dream_batch_id: claim.claim_id)
    assert id == claim.attempt_id
  end

  test "an expired lease is taken over by a new attempt that leaves the old one intact",
       %{world: world} do
    ArchiveWorld.session!(world, ["x"])
    {:ok, first} = claim(world)
    attempt = row!("dream_claim_attempts", claim_attempt_id: first.attempt_id)
    inputs = rows("dream_attempt_inputs", claim_attempt_id: first.attempt_id)
    update!("dream_batch_claims", [id: first.claim_id], lease_expires_at: DateTime.shift(DateTime.utc_now(), minute: -1))

    assert {:ok, second} = claim(world, "other")
    assert second.claim_id == first.claim_id
    assert second.attempt_id != first.attempt_id
    assert %{claim_owner: "other", retry_count: 1} = row!("dream_batch_claims", id: first.claim_id)
    assert row!("dream_claim_attempts", claim_attempt_id: first.attempt_id) == attempt
    assert rows("dream_attempt_inputs", claim_attempt_id: first.attempt_id) == inputs
  end

  test "a lower turn_seq arriving after a commit is gathered by the next claim", %{world: world} do
    native = %{"native_session_id" => "late", "outcome" => "succeeded"}
    ArchiveWorld.session!(world, [Archive.turn(1, "one"), Archive.turn(3, "three")], native)
    {:ok, first} = claim(world)
    {:ok, _} = ArchiveWorld.commit(first, ArchiveWorld.proposal(first, "n", "one"))

    ArchiveWorld.session!(world, [Archive.turn(2, "two")], native)

    assert {:ok, second} = claim(world)
    assert Enum.map(second.turns, & &1["turn_seq"]) == [2]
  end
end
