defmodule SymmetryControl.Workrooms.ReplySettlementTest do
  @moduledoc "Publishing an agent reply: freshness, receipts, replay and redaction of stored receipts."
  use SymmetryControlWeb.ConnCase

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Redaction

  setup do
    world = World.new()
    run = World.run!(world)
    turn = World.start_turn!(world, run, turn_id: "t1")
    %{world: world, run: run, turn: turn}
  end

  defp room(world), do: row!("workrooms", id: world.room_id)

  defp post_reply(token, world, run, attrs) do
    body =
      Map.merge(%{claim_id: run.claim_id, workroom_id: world.room_id, turn_id: "t1", body: "the reply"}, attrs)

    json_post(as(token), "/api/v2/runs/#{run.run_id}/room-messages", body)
  end

  defp wakes(world, seq), do: count("execution_requests", workroom_id: world.room_id, cause_event_seq: seq)

  defp snapshot(world) do
    {room(world), count("room_events", workroom_id: world.room_id),
     count("execution_requests", workroom_id: world.room_id)}
  end

  test "a fresh reply appends one message, wakes mentions, closes the turn and keeps the Run live", context do
    %{world: world, run: run, turn: turn} = context
    hops = room(world).agent_hops_remaining

    receipt = world |> then(&post_reply(run.token, &1, run, %{body: "@claude_code please review"})) |> json_response(200)

    assert %{"silent" => false, "seq" => seq, "room_seq" => seq, "event" => event, "wakeups" => [_]} = receipt
    assert seq == turn.room_seq + 1
    assert %{"kind" => "message", "seq" => ^seq} = event
    refute Map.has_key?(event["payload"], "turn_ref")
    assert wakes(world, seq) == 1
    assert room(world).agent_hops_remaining == hops - 1

    assert %{state: "running", active_turn_id: nil, last_turn_id: "t1", observed_room_seq: observed} =
             row!("runs", id: run.run_id)

    assert observed == seq - 1
    assert %{status: "closed", closed_reason: "published"} = row!("turn_receipts", run_id: run.run_id)
  end

  test "exact replay returns the stored receipt, even after expiry, with no new effect", context do
    %{world: world, run: run} = context
    body = %{body: "@claude_code take this"}
    first = run.token |> post_reply(world, run, body) |> json_response(200)
    :ok = Notify.subscribe(world.room_id)
    before = snapshot(world)

    for token <- [run.token, world.instance.token] do
      assert token |> post_reply(world, run, body) |> json_response(200) == first
    end

    World.travel!(run, :expired)
    assert world.instance.token |> post_reply(world, run, body) |> json_response(200) == first

    conflict = post_reply(world.instance.token, world, run, %{body: "something else"})
    assert %{"error" => "idempotency_conflict"} = json_response(conflict, 409)

    assert snapshot(world) == before
    refute_received %Broadcast{}
  end

  test "a reply behind the room head is refused with the current sequence and nothing is written", context do
    %{world: world, run: run} = context
    World.post!(world, "[discuss] newer context")
    head = room(world).room_seq
    before = snapshot(world)

    response = run.token |> post_reply(world, run, %{}) |> json_response(409)

    assert %{"error" => "stale_room_seq", "retry" => "after_refresh", "context" => %{"current_room_seq" => ^head}} =
             response

    assert {:error, {:stale_room_seq, ^head}} =
             World.publish(world, run, "t1", "the reply", observed_room_seq: head)

    assert snapshot(world) == before
    assert row!("runs", id: run.run_id).active_turn_id == "t1"
  end

  test "first acceptance needs the active turn and a live lease", %{world: world, run: run} do
    assert {:error, :turn_not_active} = World.publish(world, run, "other-turn", "hello")

    World.travel!(run, :expired)
    assert {:error, :lease_expired} = World.publish(world, run, "t1", "hello")
  end

  test "with no hop budget the addressed turn still runs but its reply wakes nobody" do
    world = World.new()
    update!("workrooms", [id: world.room_id], max_agent_hops: 0, agent_hops_remaining: 0)
    run = World.run!(world)
    World.start_turn!(world, run, turn_id: "t1")

    assert {:ok, receipt} = World.publish(world, run, "t1", "@claude_code over to you")
    assert receipt.wakeups == []
    assert wakes(world, receipt.seq) == 0

    assert %{"notice" => "agent_hop_budget_exhausted", "skipped_targets" => ["claude_code"]} =
             receipt.notice["payload"]
  end

  test "a clean NO_REPLY publishes nothing, closes the turn, keeps the Run running and replays", context do
    %{world: world} = context
    run = World.run!(world, agent: "consultant", access: :readonly)
    World.start_turn!(world, run, turn_id: "quiet")
    head = room(world).room_seq
    attrs = %{turn_id: "quiet", body: "  NO_REPLY  ", mutation_evidence_status: "observed"}
    :ok = Notify.subscribe(world.room_id)

    first = run.token |> post_reply(world, run, attrs) |> json_response(200)
    assert first == %{"silent" => true, "seq" => nil, "event" => nil, "wakeups" => [], "room_seq" => head}

    assert_received %Broadcast{event: "run:turn_ended", payload: %{"turn_id" => "quiet", "outcome" => "no_reply"}}
    assert_received %Broadcast{event: "room:state_updated", payload: %{"active_turns" => active}}
    refute Enum.any?(active, &(&1["turn_id"] == "quiet"))
    refute_received %Broadcast{event: "room:event"}

    assert room(world).room_seq == head
    assert %{state: "running", active_turn_id: nil} = row!("runs", id: run.run_id)
    assert %{closed_reason: "published"} = row!("turn_receipts", run_id: run.run_id)
    assert run.token |> post_reply(world, run, attrs) |> json_response(200) == first
  end

  describe "observed native session id" do
    @clean %{body: "NO_REPLY", mutation_evidence_status: "observed"}

    for {settlement, reply} <- [silent: @clean, published: %{body: "answer"}, held: %{body: "stale answer"}],
        {label, id, stored} <- [
          {"a well-formed", "claude-77.a:b", "claude-77.a:b"},
          {"a secret-like", "invalid prose Bearer ghp_secret", nil}
        ] do
      test "#{label} id on a #{settlement} settlement is #{if stored, do: "persisted", else: "dropped"}", %{
        world: world
      } do
        run = World.run!(world, agent: "consultant", access: :readonly)
        World.start_turn!(world, run, turn_id: "s1")

        attrs =
          Map.merge(unquote(Macro.escape(reply)), %{
            turn_id: "s1",
            claim_id: run.claim_id,
            observed_native_session_id: unquote(id)
          })

        settle =
          if unquote(settlement) == :held do
            World.post!(world, "[discuss] newer")
            &Messages.hold_stale_reply/4
          else
            &Messages.publish_reply/4
          end

        assert {:ok, receipt} = settle.(world.room_id, run.run_id, run.credential, attrs)
        assert row!("runs", id: run.run_id).observed_native_session_id == unquote(stored)
        refute inspect(receipt.event) =~ "ghp_secret"
      end
    end
  end

  test "redacting a published reply removes it from the stored receipt that replay serves", context do
    %{world: world, run: run} = context
    {:ok, first} = World.publish(world, run, "t1", "leaked-value")

    {:ok, _} = Redaction.redact(world.room_id, world.session, first.seq, "leak")

    assert {:ok, replay} = World.publish(world, run, "t1", "leaked-value")
    assert %{event: nil, seq: seq} = replay
    assert seq == first.seq
    refute inspect(row!("turn_receipts", run_id: run.run_id)) =~ "leaked-value"
  end
end
