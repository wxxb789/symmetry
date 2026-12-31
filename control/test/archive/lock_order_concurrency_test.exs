defmodule SymmetryControl.Archive.LockOrderConcurrencyTest do
  # Real connections: these are row-lock ordering rules.
  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive
  alias SymmetryControl.Runs

  setup do: {:ok, world: ArchiveWorld.new()}

  # Holds the row with the lowest id, lets `fun` queue behind it, and proves that
  # `fun` has not yet locked any higher row.
  defp assert_locks_ascending(table, ids, fun) do
    [first | later] = Enum.sort(ids)

    lock = fn id, suffix ->
      Repo.query!("SELECT 1 FROM #{table} WHERE id = $1 FOR UPDATE #{suffix}", [Ecto.UUID.dump!(id)])
    end

    holder = hold!(fn -> lock.(first, "") end)
    task = Task.async(fun)
    wait_blocked_on!(holder)

    assert {:ok, _} = Repo.transaction(fn -> Enum.each(later, &lock.(&1, "NOWAIT")) end)

    release!(holder)
    Task.await(task)
  end

  test "ingest and quarantine lock sessions in ascending id order", %{world: world} do
    sessions = for n <- 1..3, do: ArchiveWorld.session!(world, ["s#{n}"], %{"native_session_id" => "n#{n}"})
    by_id = Enum.sort_by(sessions, & &1.id, :desc)
    ids = Enum.map(by_id, & &1.id)

    wire =
      Enum.map(by_id, fn session ->
        [%{"native_session_id" => native}] = session.body["sessions"]
        %{"native_session_id" => native, "turns" => [Archive.turn(2, "more")]}
      end)

    body = Archive.body(world.instance, world.repository, wire)

    assert {:ok, %{"sessions" => acked}} =
             assert_locks_ascending("collected_sessions", ids, fn -> Archive.ingest(world.instance, body) end)

    assert Enum.map(acked, & &1["session_id"]) == ids

    turn_ids = Enum.flat_map(by_id, & &1.turn_ids)

    assert {:ok, %{"quarantined_turns" => 3}} =
             assert_locks_ascending("collected_sessions", ids, fn ->
               ArchiveWorld.quarantine(world, turn_ids)
             end)
  end

  describe "Dream commit and quarantine serialise on the input rows" do
    setup %{world: world} do
      ArchiveWorld.dream_env()
      %{turn_ids: [turn_id]} = ArchiveWorld.session!(world, ["evidence"])
      {:ok, claim} = Dreaming.claim(world.project_id, owner: "w")
      {:ok, claim: claim, turn_id: turn_id, proposal: ArchiveWorld.proposal(claim, "note", "evidence")}
    end

    test "a quarantine that locks first aborts commit and dispatch preparation", ctx do
      %{claim: claim, proposal: proposal} = ctx

      for attempt <- [
            fn -> ArchiveWorld.commit(claim, proposal) end,
            fn -> Dreaming.prepare_dispatch(claim) end
          ] do
        holder = hold!(fn -> ArchiveWorld.quarantine(ctx.world, [ctx.turn_id]) end)
        task = Task.async(attempt)
        wait_blocked_on!(holder)
        assert {:ok, _} = release!(holder)
        assert Task.await(task) == {:error, :quarantined_input}
      end

      assert count("memory_revisions") == 0
    end

    test "a commit that locks first publishes and is then redacted", ctx do
      holder = hold!(fn -> ArchiveWorld.commit(ctx.claim, ctx.proposal) end)
      task = Task.async(fn -> ArchiveWorld.quarantine(ctx.world, [ctx.turn_id]) end)
      wait_blocked_on!(holder)

      assert {:ok, %{"notes" => [%{"revision_id" => id}]}} = release!(holder)
      assert {:ok, %{"redacted_revisions" => [^id]}} = Task.await(task)
      assert %{is_quarantined: true, body_markdown: ""} = row!("memory_revisions", id: id)
    end

    test "a worker taken over while waiting for the claim lock cannot admit egress", ctx do
      {:ok, _} = Dreaming.prepare_dispatch(ctx.claim)

      holder =
        hold!(fn ->
          update!("dream_batch_claims", [id: ctx.claim.claim_id],
            lease_expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)
          )

          Dreaming.claim(ctx.world.project_id, owner: "other")
        end)

      task =
        Task.async(fn ->
          Dreaming.admit_dispatch_egress(ctx.claim.claim_id, ctx.claim.attempt_id, "w")
        end)

      wait_blocked_on!(holder)
      assert {:ok, _} = release!(holder)

      assert Task.await(task) == {:error, :stale_claim}

      assert row!("dream_claim_attempts", claim_attempt_id: ctx.claim.attempt_id).dispatch_state ==
               "dispatching"
    end
  end

  describe "memory writers" do
    setup %{world: world} do
      ArchiveWorld.dream_env()
      %{turn_ids: [turn_id]} = ArchiveWorld.session!(world, ["evidence"])

      notes =
        for slug <- ["alpha", "beta"],
            do: Map.put(ArchiveWorld.note!(world, slug: slug, inputs: [turn_id]), :slug, slug)

      {:ok, claim} = Dreaming.claim(world.project_id, owner: "w")
      # Highest note id first, the opposite of the lock order.
      ordered = Enum.sort_by(notes, & &1.note_id, :desc)

      proposal = %{
        "notes" => Enum.flat_map(ordered, &ArchiveWorld.proposal(claim, &1.slug, "evidence")["notes"])
      }

      {:ok, claim: claim, turn_id: turn_id, notes: ordered, proposal: proposal}
    end

    test "commit and quarantine lock notes in ascending id order, keeping proposal order", ctx do
      ids = Enum.map(ctx.notes, & &1.note_id)

      assert {:ok, %{"notes" => committed}} =
               assert_locks_ascending("memory_notes", ids, fn ->
                 ArchiveWorld.commit(ctx.claim, ctx.proposal)
               end)

      assert Enum.map(committed, & &1["slug"]) == Enum.map(ctx.notes, & &1.slug)

      assert {:ok, _} =
               assert_locks_ascending("memory_notes", ids, fn ->
                 ArchiveWorld.quarantine(ctx.world, [ctx.turn_id])
               end)
    end

    test "approve, edit, commit and quarantine race without deadlock", ctx do
      [%{note_id: note_id, revision_id: revision_id} | _] = ctx.notes
      member = ArchiveWorld.member(ctx.world)

      results =
        concurrently([
          fn -> Lifecycle.approve(member, revision_id) end,
          fn -> Lifecycle.edit(member, note_id, %{"title" => "Edited"}) end,
          fn -> ArchiveWorld.commit(ctx.claim, ctx.proposal) end,
          fn -> ArchiveWorld.quarantine(ctx.world, [ctx.turn_id]) end
        ])

      allowed = [:revision_superseded, :revision_quarantined, :quarantined_input]
      assert {:ok, _} = List.last(results)

      for result <- results do
        assert match?({:ok, _}, result) or elem(result, 1) in allowed, inspect(result)
      end
    end
  end

  test "credential fetch, rotation, ingest and settlement never deadlock" do
    execution = World.new()
    run = World.run!(execution)
    name = Fixtures.unique("cred")
    ArchiveWorld.team_credential!(name)
    {:ok, _} = ArchiveWorld.fetch_credential(execution, run, name)
    world = ArchiveWorld.of_execution(execution)
    attrs = Map.put(ArchiveWorld.managed_attrs(run), "native_session_id", "managed")
    %{turn_ids: [turn_id]} = ArchiveWorld.session!(world, ["leak"], attrs)
    append = ArchiveWorld.body(world, [Archive.turn(2, "more")], attrs)

    assert [fetched, quarantined, ingested, settled] =
             concurrently([
               fn -> ArchiveWorld.fetch_credential(execution, run, name) end,
               fn -> ArchiveWorld.quarantine(world, [turn_id]) end,
               fn -> Archive.ingest(world.instance, append) end,
               # The daemon settles with its instance token: rotation revokes the run token.
               fn ->
                 transition = Fixtures.unique("transition")
                 body = World.terminal_body(run, transition, "succeeded")
                 Runs.settle_terminal(run.run_id, transition, body, execution.instance.credential)
               end
             ])

    assert match?({:ok, _}, fetched) or
             fetched in [{:error, :credential_rotation_required}, {:error, :run_fence_stale}]

    assert {:ok, %{"rotation_flagged" => true}} = quarantined
    assert {:ok, _} = ingested
    assert {:ok, {:accepted, _}} = settled
  end
end
