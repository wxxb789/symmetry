defmodule SymmetryControl.Workrooms.RoomSyncPropertyTest do
  use SymmetryControl.DataCase
  use ExUnitProperties

  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction

  property "from any cursor a reader gets every seq up to the cut, redacted seqs as tombstones" do
    world = World.new()

    check all(
            steps <- list_of(one_of([constant(:post), {:redact, positive_integer()}]), min_length: 1, max_length: 5),
            cursor <- non_negative_integer(),
            max_runs: 25
          ) do
      Enum.each(steps, &apply_step(world, &1))

      room = row!("workrooms", id: world.room_id)
      redacted = for e <- rows("room_events", workroom_id: world.room_id), e.is_quarantined, do: e.seq
      after_seq = rem(cursor, room.room_seq + 1)

      {:ok, reply} = Query.join(world.room_id, world.session, after_seq, room.redaction_version)

      {events, first} =
        case reply do
          %{"mode" => "delta", "events" => events} -> {events, after_seq + 1}
          %{"mode" => "snapshot", "snapshot" => %{"recent_events" => events}} -> {events, max(room.room_seq - 99, 1)}
        end

      assert Enum.map(events, & &1["seq"]) == Enum.to_list(first..room.room_seq//1)

      assert for(e <- events, e["kind"] == "quarantined_tombstone", do: e["seq"]) ==
               Enum.filter(Enum.map(events, & &1["seq"]), &(&1 in redacted))
    end
  end

  defp apply_step(world, :post), do: World.post!(world, "[discuss] note")

  defp apply_step(world, {:redact, pick}) do
    case row!("workrooms", id: world.room_id).room_seq do
      0 ->
        :ok

      head ->
        result = Redaction.redact(world.room_id, world.session, rem(pick, head) + 1)
        assert match?({:ok, _}, result) or result == {:error, :already_redacted}
    end
  end
end
