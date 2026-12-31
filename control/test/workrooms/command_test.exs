defmodule SymmetryControl.Workrooms.CommandTest do
  @moduledoc "The room command pipeline (receipts) and run command acknowledgement."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Command

  describe "run/7 receipts" do
    setup do
      %{world: World.new()}
    end

    defp command(world, key) do
      test = self()

      attrs = %{
        client_command_id: key[:id],
        actor_user_id: key[:actor] || world.user.id,
        digest: %{"value" => key[:value] || 1}
      }

      Command.run(
        {:workroom, key[:room] || world.room_id},
        world.session,
        key[:kind] || "probe",
        attrs,
        fn _ctx -> :ok end,
        fn _ctx ->
          send(test, :executed)
          {%{"result" => key[:value] || 1}, []}
        end
      )
    end

    test "replays by scope, actor, kind and client_command_id; another digest conflicts", %{world: world} do
      assert {:ok, %{"result" => 1, "replayed" => false}} = command(world, id: "c1")
      assert_received :executed

      assert {:ok, %{"result" => 1, "replayed" => true}} = command(world, id: "c1")
      assert {:error, :idempotency_conflict} = command(world, id: "c1", value: 2)
      refute_received :executed

      other_scope = World.new(user: world.user, instance: world.instance, project_id: world.project_id)

      for key <- [
            [id: "c2"],
            [id: "c1", kind: "other"],
            [id: "c1", actor: Fixtures.user().id],
            [id: "c1", room: other_scope.room_id],
            [id: nil],
            [id: nil]
          ] do
        assert {:ok, %{"replayed" => false}} = command(world, key), inspect(key)
        assert_received :executed
      end
    end
  end

  describe "acknowledge/3" do
    setup do
      world = World.new()
      %{world: world, run: World.run!(world)}
    end

    defp ack(world, run, command, attrs, credential \\ nil) do
      attrs =
        Map.merge(
          %{run_id: run.run_id, claim_id: run.claim_id, command_id: command.id, command_seq: command.command_seq},
          Map.new(attrs)
        )

      Command.acknowledge(world.room_id, credential || run.credential, attrs)
    end

    defp state(command), do: row!("run_commands", id: command.id).state
    defp queue!(run, kind), do: Command.insert_run_command!(run.run_id, kind, [])

    test "a delivery ack marks dispatched idempotently; steers never take an outcome", %{world: world, run: run} do
      steer = queue!(run, "steer")

      for outcome <- ["applied", "rejected", "unknown"] do
        assert {:error, :invalid_request} = ack(world, run, steer, outcome: outcome)
      end

      assert state(steer) == "pending"

      for credential <- [run.credential, world.instance.credential] do
        assert {:ok, id} = ack(world, run, steer, %{}, credential)
        assert id == steer.id
        assert state(steer) == "dispatched"
      end
    end

    test "abort and approve_tool settle once with the reported outcome", %{world: world, run: run} do
      for kind <- ["abort", "approve_tool"], outcome <- ["applied", "rejected", "unknown"] do
        command = queue!(run, kind)
        assert {:ok, _} = ack(world, run, command, outcome: outcome)
        assert state(command) == outcome

        for late <- [nil, "applied", "rejected"] do
          assert {:ok, _} = ack(world, run, command, outcome: late)
          assert state(command) == outcome
        end
      end
    end

    test "an ack that fails the fence or names no command changes nothing", %{world: world, run: run} do
      command = queue!(run, "abort")
      rotated = %{run.credential | raw_token: "sym_run_rotated"}
      outcome = %{outcome: "applied"}

      assert {:error, :ownership_lost} = ack(world, run, command, Map.put(outcome, :claim_id, Ecto.UUID.generate()))
      assert {:error, :unauthorized} = ack(world, run, command, outcome, rotated)
      assert {:error, :command_not_found} = ack(world, run, %{command | command_seq: 99}, outcome)
      assert {:error, :command_not_found} = ack(%{world | room_id: World.new().room_id}, run, command, outcome)
      assert {:error, :invalid_command} = ack(world, run, command, outcome: "done")

      World.travel!(run, :expired)
      assert {:error, :lease_expired} = ack(world, run, command, outcome)

      assert state(command) == "pending"
    end
  end
end
