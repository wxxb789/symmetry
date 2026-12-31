defmodule SymmetryControl.Workrooms.RoomProjectionTest do
  @moduledoc "What a reader gets from join, event paging and the room state projection."
  use SymmetryControl.DataCase

  alias SymmetryControl.Contracts
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.SnapshotRelay

  setup do: %{world: World.new()}

  defp joined(world, after_seq, version \\ 0) do
    {:ok, payload} = Query.join(world.room_id, world.session, after_seq, version)
    assert Contracts.validate("workroom-join", Jason.decode!(Jason.encode!(payload))) == :ok
    payload
  end

  defp chat(world, count), do: Enum.map(1..count, &World.post!(world, "[discuss] #{&1}").seq)

  defp seqs(events), do: Enum.map(events, & &1["seq"])

  test "join is a snapshot for a cold, stale or future cursor and a delta otherwise", %{world: world} do
    chat(world, 3)
    {:ok, _} = Redaction.redact(world.room_id, world.session, 1)

    for {label, after_seq, version, mode} <- [
          {"cold", 0, 1, "snapshot"},
          {"stale redaction version", 2, 0, "snapshot"},
          {"beyond the cut", 9, 1, "snapshot"},
          {"caught up", 4, 1, "delta"},
          {"behind", 2, 1, "delta"}
        ] do
      assert {label, joined(world, after_seq, version)["mode"]} == {label, mode}
    end

    assert seqs(joined(world, 2, 1)["events"]) == [3, 4]
    assert Query.join(world.room_id, world.session, -1, 0) == {:error, :invalid_cursor}
  end

  test "a cursor more than 500 events behind gets a snapshot of the newest 100", %{world: world} do
    insert_events(world, 502)

    # Raw joins: the filler rows exist to count, not to match the wire schema.
    {:ok, far} = Query.join(world.room_id, world.session, 1, 0)
    assert %{"mode" => "snapshot", "room_seq" => 502, "snapshot" => %{"recent_events" => recent}} = far
    assert seqs(recent) == Enum.to_list(403..502)

    {:ok, near} = Query.join(world.room_id, world.session, 2, 0)
    assert near["mode"] == "delta"
    assert seqs(near["events"]) == Enum.to_list(3..502)
  end

  defp insert_events(world, count) do
    Repo.query!(
      """
      INSERT INTO room_events (workroom_id, seq, id, kind, author_kind, payload, occurred_at)
      SELECT $1, n, uuidv7(), 'system_notice', 'system', '{"notice":"filler"}', now()
      FROM generate_series(1, $2::int) AS n
      """,
      [Ecto.UUID.dump!(world.room_id), count]
    )

    update!("workrooms", [id: world.room_id], room_seq: count)
  end

  test "event paging returns contiguous ascending windows with the cut", %{world: world} do
    chat(world, 6)

    for {opts, expected} <- [
          {[after_seq: 2, limit: 3], [3, 4, 5]},
          {[before_seq: 5, limit: 2], [3, 4]},
          {[limit: 2], [5, 6]},
          {[after_seq: 1, to_seq: 3], [2, 3]}
        ] do
      assert {:ok, %{"cut_seq" => 6, "redaction_version" => 0, "events" => events}} =
               Query.events(world.room_id, world.session, opts)

      assert {opts, seqs(events)} == {opts, expected}
    end
  end

  test "a silently settled turn leaves active_turns on a caught-up delta", %{world: world} do
    writer = World.run!(world)
    reviewer = World.run!(world, access: :readonly, agent: "reviewer")
    turn = World.start_turn!(world, writer)
    other = World.start_turn!(world, reviewer)
    before = joined(world, 0)

    {:ok, %{silent: true}} =
      World.publish(world, reviewer, other.turn_id, "NO_REPLY", %{mutation_evidence_status: "observed"})

    delta = joined(world, before["room_seq"])
    assert {delta["mode"], delta["events"]} == {"delta", []}
    assert delta["active_turns"] == [%{"run_id" => writer.run_id, "turn_id" => turn.turn_id}]
    assert delta["state_version"] > before["state_version"]
    # Unordered: both runs share the sandbox transaction's `inserted_at`.
    active = Enum.map(delta["projection"]["active_runs"], & &1["run_id"])
    assert Enum.sort(active) == Enum.sort([writer.run_id, reviewer.run_id])
  end

  test "snapshot, delta and state frame carry the same current projection", %{world: world} do
    run = World.run!(world)
    turn = World.start_turn!(world, run)

    {:ok, approval} =
      Approvals.request(world.room_id, run.run_id, run.credential, %{
        turn_id: turn.turn_id,
        claim_id: run.claim_id,
        payload: %{"tool" => "shell"}
      })

    insert!("task_plan_items", task_id: world.task_id, item_key: "a", title: "First", ordinal: 1)

    {:ok, _} =
      SnapshotRelay.report_diff_projection(world.task_id, world.instance.credential, %{
        run_id: run.run_id,
        claim_id: run.claim_id,
        local_worktree_id: world.worktree.local_id,
        head: Fixtures.oid(),
        patch_preview: "+line"
      })

    %{"snapshot" => pending_snapshot} = joined(world, 0)
    assert [%{"approval_id" => approval_id}] = pending_snapshot["pending_approvals"]
    assert approval_id == approval.approval_id

    World.initiate_switch!(world, run)

    %{"snapshot" => snapshot, "room_seq" => cut} = joined(world, 0)
    %{"projection" => delta} = joined(world, cut)
    {:ok, state} = Query.room_state_projection(world.room_id)

    shared = ~w(driver worktree_claim active_runs plan diff pending_approvals latest_switch gdd_stage)
    assert Map.take(delta, shared) == Map.take(snapshot, shared)
    assert Map.take(state, shared) == Map.take(snapshot, shared)
    assert delta["state_version"] == state["state_version"]

    assert snapshot["driver"] == %{
             "user_id" => world.user.id,
             "revision" => 1,
             "execution_mode" => "interactive",
             "mode_generation" => 1
           }

    assert snapshot["worktree_claim"]["owner_run_id"] == run.run_id
    assert [%{"run_id" => run_id, "state" => "stopping"}] = snapshot["active_runs"]
    assert run_id == run.run_id
    assert [%{"item_key" => "a"}] = snapshot["plan"]
    assert snapshot["diff"]["patch_preview"] == "+line"
    assert %{"state" => "pending", "to_agent_profile" => "claude_code"} = snapshot["latest_switch"]
  end
end
