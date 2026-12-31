defmodule SymmetryControl.Workrooms.RedactionTest do
  @moduledoc """
  Quarantine: the event becomes a contiguous content-free tombstone, the redaction
  version advances once, and no durable copy of the body survives.
  """
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.Threads

  @secret "AKIA-TEST-SECRET-9137"

  setup do: %{world: World.new()}

  defp redact(world, seq, command_id \\ nil, reason \\ "leaked"),
    do: Redaction.redact(world.room_id, world.session, seq, reason, command_id)

  defp redact!(world, seq) do
    {:ok, receipt} = redact(world, seq)
    receipt
  end

  defp redaction_version(world), do: row!("workrooms", id: world.room_id).redaction_version

  # Every row that could keep a copy of an event body.
  defp durable_copies(world) do
    %{
      events: rows("room_events", workroom_id: world.room_id),
      requests: rows("execution_requests", workroom_id: world.room_id),
      commands: rows("run_commands"),
      held_drafts: rows("held_drafts", workroom_id: world.room_id),
      receipts: rows("workroom_mutation_receipts", workroom_id: world.room_id)
    }
  end

  defp refute_secret(term), do: refute(inspect(term, limit: :infinity, printable_limit: :infinity) =~ @secret)

  test "every read path shows the same content-free contiguous tombstone", %{world: world} do
    World.post!(world, "[discuss] earlier")
    %{seq: seq} = World.post!(world, "[discuss] token #{@secret}")
    World.post!(world, "[discuss] later")

    assert {:ok, %{replayed: false, redaction_version: 1, event: applied}} = redact(world, seq)
    assert %{"kind" => "redaction_applied", "payload" => %{"target_seq" => ^seq, "redaction_version" => 1}} = applied
    assert row!("room_events", workroom_id: world.room_id, seq: seq).payload == %{}

    {:ok, snapshot} = Query.join(world.room_id, world.session, 0, 0)
    {:ok, delta} = Query.join(world.room_id, world.session, seq - 1, 1)
    {:ok, page} = Query.events(world.room_id, world.session, after_seq: 0)
    {:ok, state} = Query.room_state_projection(world.room_id)

    assert {snapshot["mode"], delta["mode"]} == {"snapshot", "delta"}
    assert state["redaction_version"] == 1

    for events <- [snapshot["snapshot"]["recent_events"], delta["events"], page["events"]] do
      assert Enum.map(events, & &1["seq"]) == Enum.to_list(hd(events)["seq"]..(seq + 2))
      tombstone = Enum.find(events, &(&1["seq"] == seq))
      assert Enum.sort(Map.keys(tombstone)) == ~w(id kind occurred_at redacted_event_id seq)
      assert tombstone["kind"] == "quarantined_tombstone"
    end

    refute_secret([snapshot, delta, page, state, durable_copies(world)])
  end

  test "is one idempotent room command", %{world: world} do
    %{seq: seq} = World.post!(world, "[discuss] #{@secret}")

    assert {:ok, %{replayed: false}} = redact(world, seq, "redact-1")
    assert {:ok, %{replayed: true, event: nil, redaction_version: 1}} = redact(world, seq, "redact-1")
    assert redact(world, seq, "redact-1", "another reason") == {:error, :idempotency_conflict}
    assert redact(world, seq, "redact-2") == {:error, :already_redacted}
    assert redact(world, seq + 100) == {:error, :event_not_found}
    assert redaction_version(world) == 1
  end

  test "withholds a pending steer and scrubs commands that already settled", %{world: world} do
    run = World.run!(world)
    World.start_turn!(world, run)
    %{seq: settled_seq} = World.post!(world, "@codex use #{@secret} first")
    update!("run_commands", [covered_room_seq: settled_seq], state: "applied")
    %{seq: pending_seq} = World.post!(world, "@codex and #{@secret} second")

    assert [_] = Command.pending(world.room_id, world.instance.credential)

    redact!(world, settled_seq)
    redact!(world, pending_seq)

    assert Command.pending(world.room_id, world.instance.credential) == []

    assert Enum.map(Enum.sort_by(rows("run_commands", run_id: run.run_id), & &1.command_seq), &{&1.state, &1.payload}) ==
             [
               {"applied", %{"redacted" => true, "target_seq" => settled_seq}},
               {"rejected", %{"redacted" => true, "target_seq" => pending_seq}}
             ]

    assert World.claim(world).owner_run_id == run.run_id
    refute_secret(durable_copies(world))
  end

  test "later reconcile seeds keep the routing metadata and carry tombstones", %{world: world} do
    run = World.run!(world)
    turn = World.start_turn!(world, run)

    # A thread summary moves the room on without opening a new epoch.
    %{seq: root} = World.post!(world, "[discuss] #{@secret}")
    {:ok, thread} = Threads.open_thread(world.room_id, world.session, %{root_event_seq: root})
    {:ok, _} = Threads.summarize_thread(world.room_id, thread["id"], world.session, %{summary: "moved on"})

    {:ok, held} =
      Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, %{
        turn_id: turn.turn_id,
        claim_id: run.claim_id,
        body: "draft quoting #{@secret}",
        workspace_display: %{"note" => @secret}
      })

    routing = row!("execution_requests", id: held.reconcile_request_id).seed_payload

    redact!(world, held.seq)
    redact!(world, root)

    scrubbed = row!("execution_requests", id: held.reconcile_request_id).seed_payload
    assert Map.take(scrubbed, ~w(held_event_seq from_seq to_seq)) == Map.take(routing, ~w(held_event_seq from_seq to_seq))
    assert scrubbed["redacted_seqs"] == Enum.sort([root, held.seq])

    assert %{missed_events: missed, workspace_display: nil} = row!("held_drafts", event_seq: held.seq)
    assert missed == %{}

    reconcile = World.admit!(world, request_id: held.reconcile_request_id)
    seed = reconcile.receipt["seed_payload"]

    assert seed["held_event"]["kind"] == "quarantined_tombstone"
    assert Enum.any?(seed["missed_events"], &(&1["seq"] == root and &1["kind"] == "quarantined_tombstone"))
    later = World.run!(world, access: :readonly, agent: "reviewer")
    refute_secret([reconcile.receipt, later.receipt, durable_copies(world)])
  end

  test "an admission replayed after redaction does not hand the body out again", %{world: world} do
    %{seq: seq} = World.post!(world, "@codex use #{@secret}")
    claim_id = Ecto.UUID.generate()
    {:ok, first} = World.admit(world, claim_id: claim_id)
    assert first["canonical_seed_json"] =~ @secret

    redact!(world, seq)

    {:ok, replay} = World.admit(world, claim_id: claim_id)
    refute_secret([replay, rows("runs", id: first["run_id"])])
  end
end
