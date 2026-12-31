defmodule SymmetryControl.Archive.RecallScanTest do
  # async: false because the scan clock and budget are application env.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do
    world = ArchiveWorld.new()
    {:ok, world: world, credential: ArchiveWorld.recall_credential(world)}
  end

  defp scan(ctx, id, pattern, extra \\ %{}) do
    args = Map.merge(%{"session_id" => id, "keyword_or_re2" => pattern}, extra)
    Recall.execute(ctx.credential, "symmetry_scan", args)
  end

  defp seqs({:ok, %{"turns" => turns}}), do: Enum.map(turns, & &1["turn_seq"])

  test "role_filter narrows hits and ^$ finds only empty fields", ctx do
    named = %{"tool_name" => "Bash"}

    %{id: id} =
      ArchiveWorld.session!(ctx.world, [
        Archive.turn(1, "gull", Map.put(named, "role", "user")),
        Archive.turn(2, "", named),
        Archive.turn(3, "gull", named)
      ])

    assert seqs(scan(ctx, id, "gull")) == [1, 3]
    assert seqs(scan(ctx, id, "gull", %{"role_filter" => "user"})) == [1]
    assert seqs(scan(ctx, id, "gull", %{"role_filter" => ["assistant"]})) == [3]
    assert seqs(scan(ctx, id, "^$")) == [2]
  end

  describe "when the scan budget runs out" do
    # A clock that advances one tick per reading, so a budget of n covers n - 1 turns.
    defp budget(ticks) do
      counter = :counters.new(1, [])

      put_env(:archive_scan_clock, fn ->
        :counters.add(counter, 1, 1)
        :counters.get(counter, 1)
      end)

      put_env(:archive_scan_budget_ms, ticks)
    end

    setup ctx do
      turns = for n <- 1..7, do: if(rem(n, 3) == 0, do: "other", else: "tern #{n}")
      %{id: id} = ArchiveWorld.session!(ctx.world, turns)
      {:ok, id: id}
    end

    defp follow(ctx, cursor) do
      extra = if cursor, do: %{"cursor" => cursor}, else: %{}
      {:ok, page} = result = scan(ctx, ctx.id, "tern", extra)

      case page do
        %{"truncated" => false, "next_cursor" => nil} -> seqs(result)
        %{"truncated" => true, "next_cursor" => "s:" <> _ = next} -> seqs(result) ++ follow(ctx, next)
      end
    end

    test "the sequence cursor resumes without skipping or replaying", ctx do
      budget(3)
      assert follow(ctx, nil) == [1, 2, 4, 5, 7]
    end

    test "a scan that cannot advance times out instead of claiming completion", ctx do
      for {ticks, extra} <- [{1, %{}}, {1, %{"cursor" => "s:4"}}, {3, %{"cursor" => "4"}}] do
        budget(ticks)

        assert {:error, %{code: "scan_timeout", status: :request_timeout}} =
                 scan(ctx, ctx.id, "tern", extra),
               inspect({ticks, extra})
      end
    end
  end
end
