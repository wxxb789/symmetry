defmodule SymmetryControl.Workrooms.StartTurnTest do
  use SymmetryControl.DataCase

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.Steering

  setup do
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp start(run, attrs, credential \\ nil),
    do: Steering.start_turn(run.run_id, credential || run.credential, World.turn_attrs(run, attrs))

  defp flush do
    receive do
      %Broadcast{} -> flush()
    after
      0 -> :ok
    end
  end

  defp run_row(run), do: row!("runs", id: run.run_id)
  defp request_state(run), do: row!("execution_requests", id: run.request_id).state

  describe "first activation" do
    test "activates at the admitted seed cut and causal epoch, not the newer room head", %{world: world, run: run} do
      cut = run.receipt["seed_room_seq"]
      World.post!(world, "[discuss] later chatter")
      head = row!("workrooms", id: world.room_id).room_seq
      assert head == cut + 1

      assert {:error, :seed_cut_mismatch} = start(run, seed_room_seq: head)
      assert {:error, :invalid_seed_room_seq} = start(run, seed_room_seq: head + 1)
      assert %{state: "claimed", active_turn_id: nil} = run_row(run)
      assert request_state(run) == "running"

      assert {:ok, receipt} = start(run, turn_id: "t1")
      assert %{replayed: false, observed_room_seq: ^cut, room_seq: ^head} = receipt
      assert receipt.seed_sha256 == Fixtures.sha256(receipt.canonical_seed_json)

      request = row!("execution_requests", id: run.request_id)
      assert request.epoch_id < row!("workrooms", id: world.room_id).epoch_id

      assert %{state: "running", active_turn_id: "t1", observed_room_seq: ^cut, epoch_id: epoch} = run_row(run)
      assert epoch == request.epoch_id
      assert request.state == "running"
    end

    test "a seed that no longer matches the admission digest is refused without effect", %{run: run} do
      update!("runs", [id: run.run_id], seed_sha256: String.duplicate("0", 64))

      assert {:error, :invalid_seed_receipt} = start(run, turn_id: "t1")
      assert %{state: "claimed", active_turn_id: nil} = run_row(run)
      assert count("turn_receipts", run_id: run.run_id) == 0
    end

    test "only a new activation announces the turn, once, with the committed state_version" do
      world = World.new()
      :ok = Notify.subscribe(world.room_id)
      run = World.run!(world)
      refute_received %Broadcast{event: "run:turn_started"}
      flush()

      assert {:error, :seed_cut_mismatch} = start(run, turn_id: "t1", seed_room_seq: 0)
      refute_received %Broadcast{}

      assert {:ok, %{state_version: version}} = start(run, turn_id: "t1")
      assert_received %Broadcast{event: "run:turn_started", payload: %{"turn_id" => "t1", "state_version" => ^version}}
      assert_received %Broadcast{event: "room:state_updated", payload: %{"state_version" => ^version}}
      refute_received %Broadcast{}

      assert {:ok, %{replayed: true}} = start(run, turn_id: "t1")
      refute_received %Broadcast{}
    end

    test "stores only scalar receipt metadata, never seed text" do
      world = World.new()
      %{seq: seq} = World.post!(world, "@codex SEED-ONLY-TEXT")

      run =
        World.admit!(world, request_id: row!("execution_requests", cause_event_seq: seq, workroom_id: world.room_id).id)

      assert {:ok, receipt} = start(run, turn_id: "t1")
      assert receipt.canonical_seed_json =~ "SEED-ONLY-TEXT"

      stored = row!("turn_receipts", run_id: run.run_id)
      refute inspect(stored, limit: :infinity, printable_limit: :infinity) =~ "SEED-ONLY-TEXT"
      assert Enum.all?(Map.values(stored.start_receipt), &(is_binary(&1) or is_integer(&1)))
    end

    test "a writer that no longer holds the worktree claim cannot start", %{world: world, run: run} do
      {:ok, _} = World.release(world, run)

      assert {:error, :worktree_claim_not_owned} = start(run, turn_id: "t1")
      assert run_row(run).active_turn_id == nil
    end
  end

  describe "replay and overlap" do
    setup %{run: run} do
      {:ok, first} = start(run, turn_id: "t1")
      %{first: first}
    end

    test "the same request returns the stored receipt to the run or host instance token", context do
      %{world: world, run: run, first: first} = context
      World.post!(world, "[discuss] the room moves on")

      for credential <- [run.credential, world.instance.credential] do
        assert {:ok, replay} = start(run, [turn_id: "t1"], credential)
        assert replay == %{first | replayed: true}
      end

      assert count("turn_receipts", run_id: run.run_id) == 1
    end

    test "a changed request under the same turn_id conflicts, another turn_id must wait", %{run: run} do
      for change <- [
            [steer_mode: "next_turn"],
            [seed_room_seq: run.receipt["seed_room_seq"]],
            [redaction_version: run.receipt["redaction_version"] + 1]
          ] do
        assert {:error, :idempotency_conflict} = start(run, [turn_id: "t1"] ++ change), inspect(change)
      end

      assert {:error, :ownership_lost} = start(run, turn_id: "t1", claim_id: Ecto.UUID.generate())
      assert {:error, :turn_already_active} = start(run, turn_id: "t2")
    end

    test "replay needs a live lease", %{run: run} do
      World.travel!(run, :expired)
      assert {:error, :lease_expired} = start(run, turn_id: "t1")
    end

    test "a receipt whose turn left the live slot is closed, never re-activated", %{run: run} do
      update!("runs", [id: run.run_id], active_turn_id: nil)

      assert {:error, :turn_closed} = start(run, turn_id: "t1")
      assert run_row(run).active_turn_id == nil
    end

    test "a settled turn stays closed while the running Run accepts a new one", %{world: world, run: run} do
      {:ok, _} = World.publish(world, run, "t1", "done")
      assert %{state: "running", active_turn_id: nil} = run_row(run)

      for attrs <- [[turn_id: "t1"], [turn_id: "t1", steer_mode: "next_turn"]] do
        assert {:error, :turn_closed} = start(run, attrs)
      end

      assert {:ok, %{replayed: false, turn_id: "t2"}} = start(run, turn_id: "t2")
      assert run_row(run).active_turn_id == "t2"
    end
  end

  describe "redaction fence" do
    setup do
      world = World.new()
      %{seq: seq} = World.post!(world, "@codex the password is hunter2")
      request = row!("execution_requests", workroom_id: world.room_id, cause_event_seq: seq)
      %{world: world, run: World.admit!(world, request_id: request.id), seq: seq}
    end

    defp redact!(world, seq) do
      {:ok, receipt} = Redaction.redact(world.room_id, world.session, seq, "leak")
      receipt.redaction_version
    end

    test "redaction after admission blocks the start and leaves the Run untouched", %{
      world: world,
      run: run,
      seq: seq
    } do
      version = redact!(world, seq)
      before = run_row(run)

      for requested <- [run.receipt["redaction_version"], version] do
        assert {:error, :stale_redaction_version} = start(run, redaction_version: requested)
      end

      assert run_row(run) == before
    end

    test "redaction after activation blocks replay; a later turn gets a clean seed", %{
      world: world,
      run: run,
      seq: seq
    } do
      {:ok, first} = start(run, turn_id: "t1")
      assert first.canonical_seed_json =~ "hunter2"
      version = redact!(world, seq)

      assert {:error, :stale_redaction_version} = start(run, turn_id: "t1")

      # The redaction_applied event made the turn stale, so it settles as a held draft.
      held = %{turn_id: "t1", body: "stale", claim_id: run.claim_id}
      {:ok, _} = Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, held)
      assert {:ok, later} = start(run, turn_id: "t2", redaction_version: version)
      refute later.canonical_seed_json =~ "hunter2"
    end
  end
end
