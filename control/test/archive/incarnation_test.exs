defmodule SymmetryControl.Archive.IncarnationTest do
  use SymmetryControl.DataCase
  use ExUnitProperties

  alias SymmetryControl.Archive.Retention
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Contracts
  alias SymmetryControl.Fixtures.Archive

  setup do: {:ok, world: ArchiveWorld.new()}

  # Ingests `{source_incarnation, turn_seq, content}` turns into one native session.
  defp send!(world, turns, native \\ "native") do
    turns =
      Enum.map(turns, fn {source, seq, content} ->
        Archive.turn(seq, content, %{"incarnation_seq" => source})
      end)

    ArchiveWorld.session!(world, turns, %{"native_session_id" => native})
  end

  defp control_incarnations(session), do: Enum.map(session.response["turns"], & &1["incarnation_seq"])

  test "resending a coordinate with the same digest writes nothing, even after a bump",
       %{world: world} do
    first = send!(world, [{1, 1, "original"}])
    rewrite = send!(world, [{1, 1, "rewritten"}])

    again = send!(world, [{1, 1, "rewritten"}])
    assert again.turn_ids == rewrite.turn_ids
    assert [%{"replayed" => true}] = again.response["turns"]
    assert count("collected_turns", session_id: first.id) == 2
  end

  test "conflicts and higher source incarnations open new incarnations and keep history",
       %{world: world} do
    first = send!(world, [{1, 1, "a"}, {1, 2, "b"}])
    rewrite = send!(world, [{1, 1, "a"}, {1, 2, "changed"}])

    assert control_incarnations(rewrite) == [2, 2]
    assert rewrite.turn_ids -- first.turn_ids == rewrite.turn_ids
    assert row!("collected_turns", id: Enum.at(first.turn_ids, 1)).content_text == "b"

    appended = send!(world, [{1, 3, "c"}])
    assert control_incarnations(appended) == [2]

    explicit = send!(world, [{5, 1, "later"}])
    assert control_incarnations(explicit) == [5]
    assert row!("collected_sessions", id: first.id).current_incarnation_seq == 5
  end

  test "two source incarnations in one batch get distinct Control incarnations in request order",
       %{world: world} do
    send!(world, [{1, 1, "a"}])
    batch = send!(world, [{1, 1, "conflict"}, {2, 1, "second"}])

    assert [
             %{"source_incarnation_seq" => 1, "incarnation_seq" => 3},
             %{"source_incarnation_seq" => 2, "incarnation_seq" => 2}
           ] = batch.response["turns"]
  end

  property "Control incarnations are never reused and map one source coordinate each",
           %{world: world} do
    step = tuple({integer(1..4), integer(1..2), member_of(["a", "b"])})

    check all(steps <- list_of(step, min_length: 2, max_length: 6), max_runs: 15) do
      native = Fixtures.unique("sequence")
      sessions = Enum.map(steps, &send!(world, [&1], native))
      id = hd(sessions).id
      turns = rows("collected_turns", session_id: id)

      # A coordinate is written once, so reuse of a retired incarnation would show as a
      # changed digest under an old turn id.
      for {session, {_source, _seq, content}} <- Enum.zip(sessions, steps),
          turn_id <- session.turn_ids do
        assert Enum.find(turns, &(&1.id == turn_id)).content_text == content
      end

      mapped = Enum.map(rows("collected_session_incarnations", session_id: id), & &1.control_incarnation_seq)
      assert mapped == Enum.uniq(mapped)
    end
  end

  test "the schema refuses two sources mapped to one Control incarnation", %{world: world} do
    session = send!(world, [{1, 1, "a"}])

    assert_raise Postgrex.Error, ~r/collected_session_incarnations_control_unique_idx/, fn ->
      insert!("collected_session_incarnations", %{
        session_id: session.id,
        source_incarnation_seq: 9,
        control_incarnation_seq: 1
      })
    end
  end

  test "a bump past int32 is an incarnation overflow, not a database error", %{world: world} do
    body = fn content ->
      ArchiveWorld.body(world, [Archive.turn(1, content, %{"incarnation_seq" => 2_147_483_647})], %{
        "native_session_id" => "edge"
      })
    end

    Archive.ingest!(world.instance, body.("a"))
    assert Archive.ingest(world.instance, body.("b")) == {:error, :incarnation_overflow}
  end

  test "the acknowledgement identifies every session and turn in request order", %{world: world} do
    sessions = [
      %{"native_session_id" => "z", "harness_kind" => "codex", "turns" => [Archive.turn(1, "z")]},
      %{"native_session_id" => "a", "turns" => [Archive.turn(2, "a2"), Archive.turn(1, "a1")]}
    ]

    response =
      Archive.ingest!(world.instance, Archive.body(world.instance, world.repository, sessions))

    assert :ok = Contracts.validate(:archive_ingest_response, response)

    assert Enum.map(response["sessions"], &{&1["harness_kind"], &1["native_session_id"]}) ==
             [{"codex", "z"}, {"claude_code", "a"}]

    assert [[1], [2, 1]] =
             Enum.map(response["sessions"], fn s -> Enum.map(s["turns"], & &1["turn_seq"]) end)

    for turn <- Enum.flat_map(response["sessions"], & &1["turns"]) do
      assert %{"source_incarnation_seq" => 1, "incarnation_seq" => 1} = turn
    end
  end

  test "a batch id replays its receipt after retention and refuses a different body",
       %{world: world} do
    old = DateTime.utc_now() |> DateTime.shift(day: -400) |> DateTime.to_iso8601()
    body = ArchiveWorld.body(world, [Archive.turn(1, "old", %{"occurred_at" => old})])
    first = Archive.ingest!(world.instance, body)

    assert {:ok, %{"deleted_turns" => 1}} = Retention.run(ArchiveWorld.member(world))

    assert Archive.ingest!(world.instance, body) == %{first | "replayed" => true}
    assert count("collected_turns") == 0

    altered = update_in(body["sessions"], fn [s] -> [Map.put(s, "git_branch", "x")] end)
    assert Archive.ingest(world.instance, altered) == {:error, :batch_id_conflict}
  end
end
