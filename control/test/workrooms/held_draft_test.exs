defmodule SymmetryControl.Workrooms.HeldDraftTest do
  use SymmetryControl.DataCase

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.Steering

  setup do
    world = World.new()
    run = World.run!(world)
    World.start_turn!(world, run, turn_id: "t1")
    %{world: world, run: run}
  end

  defp hold(world, run, attrs \\ %{}) do
    attrs = Map.merge(%{turn_id: "t1", body: "stale draft", claim_id: run.claim_id}, Map.new(attrs))
    Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, attrs)
  end

  defp room(world), do: row!("workrooms", id: world.room_id)
  defp make_stale(world), do: World.post!(world, "[discuss] newer context")
  defp reconciles(world), do: rows("execution_requests", workroom_id: world.room_id, kind: "reconcile_draft")
  defp drafts(world), do: rows("held_drafts", workroom_id: world.room_id)

  test "a stale reply becomes a sequenced draft with a readonly reconcile and keeps the writer claim", context do
    %{world: world, run: run} = context
    watermark = row!("runs", id: run.run_id).observed_room_seq
    make_stale(world)
    %{room_seq: head, state_version: version} = room(world)
    :ok = Notify.subscribe(world.room_id)

    assert {:ok, held} = hold(world, run, workspace_display: "2 files")
    assert %{state: "reconciling", attempt: 1, seq: seq} = held
    assert seq == head + 1

    assert_received %Broadcast{event: "room:event", payload: %{event: %{"kind" => "held_draft", "seq" => ^seq}}}
    assert_received %Broadcast{event: "room:state_updated", payload: %{"state_version" => new_version}}
    assert new_version == version + 1

    assert [%{access_mode: "readonly", disposition: "wake", state: "pending"} = reconcile] = reconciles(world)
    assert reconcile.id == held.reconcile_request_id
    assert reconcile.root_request_id == run.request_id

    assert %{active_turn_id: nil, observed_room_seq: ^watermark, state: "running"} = row!("runs", id: run.run_id)
    assert World.claim(world).owner_run_id == run.run_id
    assert %{closed_reason: "held"} = row!("turn_receipts", run_id: run.run_id)

    assert {:error, :turn_closed} =
             Steering.start_turn(run.run_id, run.credential, World.turn_attrs(run, turn_id: "t1"))
  end

  defp reconcile_and_hold(world, held) do
    reconciler = World.admit!(world, request_id: held.reconcile_request_id)
    World.start_turn!(world, reconciler, turn_id: "t1")
    make_stale(world)
    {:ok, next} = hold(world, reconciler)
    next
  end

  test "reconciliation is attempted twice, then the draft is held for a human", %{world: world, run: run} do
    make_stale(world)
    {:ok, first} = hold(world, run)

    second = reconcile_and_hold(world, first)
    third = reconcile_and_hold(world, second)

    assert %{state: "reconciling", attempt: 2} = second
    assert %{state: "held_for_human", reconcile_request_id: nil, attempt: 2} = third

    requests = reconciles(world)
    assert Enum.sort(Enum.map(requests, & &1.reconcile_attempt)) == [1, 2]
    assert Enum.all?(requests, &(&1.root_request_id == run.request_id))
    assert length(Enum.uniq_by(requests, & &1.epoch_id)) == 1
    assert length(drafts(world)) == 3
  end

  test "the reconcile Run is seeded with the draft and every event missed up to its cut", context do
    %{world: world, run: run} = context
    make_stale(world)
    {:ok, held} = hold(world, run)
    World.post!(world, "[discuss] posted after the draft")

    reconciler = World.admit!(world, request_id: held.reconcile_request_id)
    %{"seed_payload" => seed, "seed_room_seq" => cut, "access_mode" => "readonly"} = reconciler.receipt

    assert %{"kind" => "held_draft", "seq" => held_seq} = seed["held_event"]
    assert held_seq == held.seq
    assert seed["held_event_seq"] == held.seq
    assert seed["to_seq"] == cut
    assert Enum.map(seed["missed_events"], & &1["seq"]) == Enum.to_list(seed["from_seq"]..cut)
    assert List.last(seed["missed_events"])["payload"]["body"] == "[discuss] posted after the draft"
  end

  test "replay is immutable, even after expiry, and a different body conflicts", %{world: world, run: run} do
    make_stale(world)
    {:ok, first} = hold(world, run)
    World.travel!(run, :expired)
    head = room(world).room_seq

    assert {:ok, replay} = hold(world, run)
    assert %{replayed: true, event: nil, reconcile_request_id: nil} = replay
    assert {replay.seq, replay.state} == {first.seq, first.state}
    assert {:error, :idempotency_conflict} = hold(world, run, body: "another draft")

    assert room(world).room_seq == head
    assert length(reconciles(world)) == 1
    assert length(drafts(world)) == 1
  end

  test "first acceptance needs a stale watermark, the active turn and a live lease", %{world: world, run: run} do
    assert {:error, :reply_not_stale} = hold(world, run)

    make_stale(world)
    assert {:error, :turn_not_active} = hold(world, run, turn_id: "foreign-turn")

    World.travel!(run, :expired)
    assert {:error, :lease_expired} = hold(world, run)

    assert drafts(world) == []
    assert row!("runs", id: run.run_id).active_turn_id == "t1"
  end

  test "a published turn cannot also be held", %{world: world, run: run} do
    {:ok, _} = World.publish(world, run, "t1", "published first")

    assert {:error, :turn_not_active} = hold(world, run)
    assert drafts(world) == []
    assert reconciles(world) == []
  end

  test "redacting a held draft removes it from the stored receipt", %{world: world, run: run} do
    make_stale(world)
    {:ok, held} = hold(world, run, body: "leaked-value")

    {:ok, _} = Redaction.redact(world.room_id, world.session, held.seq, "leak")

    assert {:ok, %{replayed: true, event: nil, seq: seq}} = hold(world, run, body: "leaked-value")
    assert seq == held.seq
    refute inspect(row!("turn_receipts", run_id: run.run_id)) =~ "leaked-value"
  end
end
