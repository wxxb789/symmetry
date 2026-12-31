defmodule SymmetryControl.Execution.RunTerminalTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Steering

  setup do
    World.freeze!()
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp body(run, id, extra \\ %{}), do: Map.merge(World.terminal_body(run, id, "succeeded"), extra)

  defp settle(run, id, body, credential \\ nil),
    do: Runs.settle_terminal(run.run_id, id, body, credential || run.credential)

  test "accepts once, replays the same canonical body and refuses any other", %{run: run} do
    json = ~s({"outcome":{"exit_code":0,"summary":"ok"},"state":"succeeded"})
    reordered = ~s({"state":"succeeded","outcome":{"summary":"ok","exit_code":0}})
    first = body(run, "t-1", Jason.decode!(json))

    assert {:ok, {:accepted, %{"state" => "succeeded", "replayed" => false}}} = settle(run, "t-1", first)

    assert {:ok, {:replayed, %{"replayed" => true}}} = settle(run, "t-1", body(run, "t-1", Jason.decode!(reordered)))

    assert {:error, :idempotency_conflict} = settle(run, "t-1", body(run, "t-1", %{"outcome" => %{"exit_code" => 1}}))
    assert {:error, :terminal_already_settled} = settle(run, "t-2", body(run, "t-2"))
  end

  test "a first terminal is accepted through exactly lease + 480s, an exact replay forever", %{
    world: world,
    run: run
  } do
    for {boundary, expected} <- [expired: :ok, grace_end: :ok, past_grace: :terminal_grace_expired] do
      other = World.run!(world, access: :readonly, agent: "agent-#{boundary}")
      World.travel!(other, boundary)

      case expected do
        :ok -> assert {:ok, {:accepted, _}} = settle(other, "t-1", body(other, "t-1"))
        reason -> assert {:error, ^reason} = settle(other, "t-1", body(other, "t-1"))
      end
    end

    World.travel!(run, :grace_end)

    assert {:error, :lease_expired} =
             Steering.start_turn(run.run_id, run.credential, World.turn_attrs(run))

    {:ok, _} = settle(run, "t-1", body(run, "t-1"))
    World.advance!(30 * 24 * 3600)

    assert {:ok, {:replayed, _}} = settle(run, "t-1", body(run, "t-1"))
    assert {:error, :idempotency_conflict} = settle(run, "t-1", body(run, "t-1", %{"extra" => true}))
  end

  test "a restarted daemon settles and replays with its instance token and the admitted claim_id", %{
    world: world,
    run: run
  } do
    credential = world.instance.credential

    assert {:ok, {:accepted, _}} = settle(run, "t-1", body(run, "t-1"), credential)
    assert {:ok, {:replayed, _}} = settle(run, "t-1", body(run, "t-1"), credential)
  end
end
