defmodule SymmetryControl.Workrooms.ApprovalsTest do
  @moduledoc """
  Native tool approval prompts. Expiry caused by Run End, Pause and Agent Switch is
  asserted with those operations.
  """
  use SymmetryControlWeb.ConnCase

  alias Ecto.Adapters.SQL.Sandbox
  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.ApprovalSweeper
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify

  @payload %{"tool" => "bash", "command" => "ls"}

  setup do
    world = World.new()
    run = World.run!(world)
    World.start_turn!(world, run, turn_id: "t1")
    %{world: world, run: run, id: Ecto.UUID.generate()}
  end

  defp request(world, run, id, attrs \\ %{}) do
    attrs =
      Map.merge(%{claim_id: run.claim_id, turn_id: "t1", approval_id: id, payload: @payload}, Map.new(attrs))

    Approvals.request(world.room_id, run.run_id, run.credential, attrs)
  end

  defp status(id), do: row!("approval_requests", id: id).status

  defp post_approval(token, world, run, id) do
    body = %{
      claim_id: run.claim_id,
      workroom_id: world.room_id,
      turn_id: "t1",
      approval_id: id,
      payload: @payload
    }

    json_post(as(token), "/api/v2/runs/#{run.run_id}/approvals", body)
  end

  defp expire_lease!(run),
    do: update!("leases", [run_id: run.run_id], expires_at: DateTime.shift(DateTime.utc_now(), minute: -1))

  test "a fenced prompt is admitted once over HTTP and replays by id", %{world: world, run: run, id: id} do
    assert %{"replayed" => false, "approval_id" => ^id, "state" => "pending", "event" => %{}} =
             run.token |> post_approval(world, run, id) |> json_response(200)

    assert %{"replayed" => true, "approval_id" => ^id, "event" => nil} =
             run.token |> post_approval(world, run, id) |> json_response(200)

    assert count("approval_requests", run_id: run.run_id) == 1
  end

  test "a prompt that fails the fence leaves no row", %{world: world, run: run, id: id} do
    assert {:error, :ownership_lost} = request(world, run, id, claim_id: nil)
    assert {:error, :ownership_lost} = request(world, run, id, claim_id: Ecto.UUID.generate())
    assert {:error, :turn_not_active} = request(world, run, id, turn_id: "t2")
    assert {:error, :invalid_approval_id} = request(world, run, "nope")

    update!("leases", [run_id: run.run_id], lease_token_sha256: Fixtures.sha256("rotated"))
    assert {:error, :unauthorized} = request(world, run, id)

    World.travel!(run, :expired)
    assert %{"error" => "lease_expired"} = world.instance.token |> post_approval(world, run, id) |> json_response(409)

    assert count("approval_requests", run_id: run.run_id) == 0
  end

  test "the live event carries only a bounded tool preview", %{world: world, run: run, id: id} do
    :ok = Notify.subscribe(world.room_id)
    long = String.duplicate("x", 2_000)

    {:ok, _} =
      request(world, run, id, payload: %{"tool" => "bash", "command" => long, "summary" => long, "env" => "secret"})

    assert_received %Broadcast{event: "room:event", payload: %{event: %{"kind" => "approval_state"} = event}}

    assert %{"status" => "pending", "approval_request_id" => ^id, "tool_name" => "bash", "turn_id" => "t1"} =
             event["payload"]

    assert byte_size(event["payload"]["command"]) <= 512
    assert byte_size(event["payload"]["summary"]) <= 512
    refute Map.has_key?(event["payload"], "env")
    assert_received %Broadcast{event: "room:state_updated"}
  end

  test "the driver's decision is delivered as one approve_tool command", %{world: world, run: run, id: id} do
    {:ok, _} = request(world, run, id)
    resolve = fn decision -> Approvals.resolve(world.room_id, id, world.session, decision, "cmd-1") end

    assert {:ok, %{status: "approved", command: command}} = resolve.("approved")

    assert %{kind: "approve_tool", payload: %{"decision" => "approved", "turn_id" => "t1"}} = command
    assert {:ok, %{replayed: true, status: "approved", command: nil}} = resolve.("approved")
    assert {:error, :idempotency_conflict} = resolve.("rejected")

    assert {:error, :approval_already_resolved} =
             Approvals.resolve(world.room_id, id, world.session, "rejected")

    assert count("run_commands", run_id: run.run_id, kind: "approve_tool") == 1
    assert {:ok, %{replayed: true, decision: "approved"}} = request(world, run, id)
  end

  test "an existing id replays its current state after expiry and Run end; a new payload conflicts", context do
    %{world: world, run: run, id: id} = context
    {:ok, _} = request(world, run, id)
    {:ok, _} = World.settle(run)

    World.travel!(run, :past_grace)
    assert {:ok, %{replayed: true, state: "expired", decision: nil, event: nil}} = request(world, run, id)
    assert {:error, :idempotency_conflict} = request(world, run, id, payload: %{"tool" => "rm"})
  end

  describe "a pending prompt expires with an approval_state event" do
    setup %{world: world, run: run, id: id} do
      {:ok, _} = request(world, run, id)
      :ok = Notify.subscribe(world.room_id)
    end

    defp assert_expired(id) do
      assert status(id) == "expired"

      assert_received %Broadcast{
        event: "room:event",
        payload: %{event: %{"payload" => %{"approval_request_id" => ^id, "status" => "expired"}}}
      }
    end

    test "when its turn settles as a held draft", %{world: world, run: run, id: id} do
      attrs = %{turn_id: "t1", body: "stale", claim_id: run.claim_id}
      assert {:ok, _} = Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, attrs)
      assert_expired(id)
    end

    test "when progress is reported on a lapsed lease", %{run: run, id: id} do
      World.travel!(run, :expired)

      assert {:error, :lease_expired} =
               Runs.record_progress(run.run_id, %{claim_id: run.claim_id}, run.credential)

      assert_expired(id)
    end

    test "when the driver answers too late", %{world: world, run: run, id: id} do
      expire_lease!(run)

      assert {:error, :approval_expired} = Approvals.resolve(world.room_id, id, world.session, "approved")
      assert_expired(id)
      assert count("run_commands", run_id: run.run_id, kind: "approve_tool") == 0
    end

    test "when the sweeper finds a lapsed lease with no channel involved", %{run: run, id: id} do
      sweeper = start_supervised!({ApprovalSweeper, name: :approvals_test_sweeper, enabled: false})
      Sandbox.allow(Repo, self(), sweeper)

      assert {:ok, _} = ApprovalSweeper.sweep_now(sweeper)
      assert status(id) == "pending"

      expire_lease!(run)
      assert {:ok, events} = ApprovalSweeper.sweep_now(sweeper)
      assert Enum.any?(events, &(&1["payload"]["approval_request_id"] == id))
      assert_expired(id)
    end
  end
end
