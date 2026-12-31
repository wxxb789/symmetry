defmodule SymmetryControl.Workrooms.ProjectionConcurrencyTest do
  @moduledoc """
  Readers see only committed projections while writers race.

  Real connections: isolation level and concurrent commits cannot be observed inside
  one sandbox transaction.
  """
  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.ProbeRepo
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Threads

  test "projection reads are repeatable-read, read-only and take no advisory lock" do
    options = Keyword.take(Repo.config(), [:hostname, :port, :username, :password, :database]) ++ [pool_size: 1]
    start_supervised!({ProbeRepo, options})

    assert {:ok, {["repeatable read"], ["on"]}} =
             Query.consistent_read(ProbeRepo, fn ->
               %{rows: [isolation]} = ProbeRepo.query!("SHOW transaction_isolation")
               %{rows: [read_only]} = ProbeRepo.query!("SHOW transaction_read_only")
               {isolation, read_only}
             end)

    world = World.new()

    {_, statements} =
      capture_queries(fn ->
        {:ok, _} = Query.join(world.room_id, world.session, 0, 0)
        {:ok, _} = Query.events(world.room_id, world.session, [])
        {:ok, _} = Query.room_state_projection(world.room_id)
      end)

    assert statements != []
    refute Enum.any?(statements, &(&1 =~ "advisory"))
  end

  test "each write bumps state_version once and every read or broadcast is a committed state" do
    world = World.new()

    for key <- ["a", "b"] do
      insert!("task_plan_items", task_id: world.task_id, item_key: key, title: key)
    end

    update = fn key, state, id ->
      {:ok, receipt} =
        Threads.update_plan_item(world.room_id, world.session, %{item_key: key, state: state, client_command_id: id})

      receipt
    end

    read = fn ->
      {:ok, reply} = Query.join(world.room_id, world.session, 0, 0)
      {reply["state_version"], reply["room_seq"], reply["snapshot"]["plan"]}
    end

    {version, seq, plan} = base = read.()
    :ok = Notify.subscribe(world.room_id)

    writer = fn key ->
      fn -> Enum.map(~w(in_progress blocked done), &update.(key, &1, "#{key}-#{&1}")) end
    end

    [reads, a, b] = concurrently([fn -> Enum.map(1..12, fn _ -> read.() end) end, writer.("a"), writer.("b")])

    committed =
      Map.new([base | Enum.map(a ++ b, &{version + &1.event_seq - seq, &1.event_seq, &1.plan})], fn {v, s, p} ->
        {v, {s, p}}
      end)

    # Six writes, six consecutive versions.
    assert Enum.sort(Map.keys(committed)) == Enum.to_list(version..(version + 6))
    assert plan != elem(committed[version + 6], 1)

    for {v, s, p} <- reads, do: assert(committed[v] == {s, p})
    assert Enum.sort_by(reads, &elem(&1, 0)) == reads

    for _ <- 1..6 do
      assert_received %{event: "room:state_updated", payload: payload}
      assert committed[payload["state_version"]] == {payload["room_seq"], payload["plan"]}
    end

    refute_received %{event: "room:state_updated"}
    assert %{replayed: true} = update.("a", "done", "a-done")
    assert elem(read.(), 0) == version + 6
  end
end
