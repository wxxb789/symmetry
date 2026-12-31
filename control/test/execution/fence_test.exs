defmodule SymmetryControl.Execution.FenceTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering

  setup do
    World.freeze!()
    world = World.new()
    run = World.run!(world)
    %{world: world, run: run}
  end

  defp locked(fun), do: Repo.transaction(fun)

  defp error(fun) do
    case locked(fun) do
      {:error, reason} -> reason
      {:ok, _} -> :ok
    end
  end

  defp result({:ok, {:error, reason}}), do: reason
  defp result({:ok, _}), do: :ok
  defp result({:error, reason}), do: reason

  defp fence_attrs(run, overrides \\ %{}), do: Map.merge(%{"claim_id" => run.claim_id}, overrides)

  defp terminal(run), do: World.terminal_body(run, "t-1", "succeeded")

  defp stream(run, credential, opts \\ []) do
    opts = Keyword.put_new(opts, :fence, fence_attrs(run))
    result(locked(fn -> Fence.verify_stream!(run.run_id, credential, opts) end))
  end

  defp live(run, credential \\ nil, attrs \\ nil),
    do: error(fn -> Fence.lock_live!(run.run_id, credential || run.credential, attrs || fence_attrs(run)) end)

  # What the HTTP and socket layers ask of a run token before serving a request.
  defp run_token_request(run) do
    {:ok, credential} = Accounts.authenticate_run(run.run_id, run.token)
    if Accounts.live_run_credential?(credential), do: :ok, else: {:error, :lease_expired}
  end

  defp rotate_instance_token!(instance_id) do
    raw = Token.random("sym_inst_", 32)
    update!("instances", [id: instance_id], token_sha256: Token.hash(raw))
    raw
  end

  defp revoke_row!(instance_id), do: update!("instances", [id: instance_id], revoked_at: DateTime.utc_now())

  # Every entry point that judges a caller, as `credential -> outcome`.
  defp entry_points(world, run) do
    id = run.run_id
    attrs = fence_attrs(run)

    base = %{
      live: fn c -> error(fn -> Fence.lock_live!(id, c, attrs) end) end,
      holder: fn c -> error(fn -> Fence.lock_holder!(id, c, attrs) end) end,
      prompt: fn c -> error(fn -> Fence.lock_prompt_request!(id, c, attrs, world.room_id, nil) end) end,
      terminal: fn c -> error(fn -> Fence.lock_terminal!(id, c, "t-1", terminal(run)) end) end,
      stream: fn c -> stream(run, c) end
    }

    instance_only = %{
      instance: fn c -> error(fn -> Fence.lock_instance!(id, c.instance_id, attrs, credential: c) end) end,
      stop_run: fn c -> error(fn -> Fence.lock_stop_run!(id, c) end) end
    }

    {base, instance_only}
  end

  describe "caller checks" do
    test "judge caller revocation, then ownership, then the run instance's revocation", %{world: world, run: run} do
      foreign = Fixtures.enroll(world.user)
      {shared, instance_only} = entry_points(world, run)
      revoke_row!(world.instance.id)

      for {name, call} <- Map.merge(shared, instance_only) do
        assert {name, call.(world.instance.credential)} == {name, :credential_revoked}
        assert {name, call.(foreign.credential)} == {name, :unauthorized}
      end

      for {name, call} <- shared do
        assert {name, call.(run.credential)} == {name, :credential_revoked}
      end

      revoke_row!(foreign.id)

      for {name, call} <- Map.merge(shared, instance_only) do
        assert {name, call.(foreign.credential)} == {name, :credential_revoked}
      end
    end

    test "refuse an instance credential whose token has since been rotated", %{world: world, run: run} do
      stale = world.instance.credential
      raw = rotate_instance_token!(world.instance.id)

      assert {:error, :credential_revoked} = Runs.settle_terminal(run.run_id, "t-1", terminal(run), stale)
      assert stream(run, stale) == :credential_revoked

      {:ok, fresh} = Accounts.authenticate_instance(raw)
      assert stream(run, fresh) == :ok
      assert {:ok, {:accepted, _}} = Runs.settle_terminal(run.run_id, "t-1", terminal(run), fresh)
    end

    test "a rotated run token is unauthorized and writes nothing", %{run: run} do
      update!("leases", [run_id: run.run_id], lease_token_sha256: Token.hash("rotated"))
      before = row!("runs", id: run.run_id)

      assert live(run) == :unauthorized
      assert {:error, :unauthorized} = Runs.record_progress(run.run_id, fence_attrs(run), run.credential)
      assert {:error, :unauthorized} = World.settle(run)
      assert row!("runs", id: run.run_id) == before
    end
  end

  describe "claim_id" do
    test "a missing, wrong or superseded claim loses ownership and writes nothing", %{world: world, run: run} do
      other = World.run!(world, access: :readonly, agent: "claude_code")
      before = row!("runs", id: run.run_id)

      for claim <- [nil, "not-a-claim", Ecto.UUID.generate(), other.claim_id] do
        attrs = %{"claim_id" => claim, "observed_room_seq" => 9}
        body = Map.put(terminal(run), "claim_id", claim)

        assert {claim, live(run, run.credential, attrs)} == {claim, :ownership_lost}
        assert {:error, :ownership_lost} = Runs.record_progress(run.run_id, attrs, run.credential)

        assert {:error, :ownership_lost} =
                 Runs.settle_terminal(run.run_id, "t-1", body, world.instance.credential)
      end

      update!("execution_requests", [id: run.request_id], current_generation: 2)

      assert live(run) == :ownership_lost
      assert {:error, :ownership_lost} = World.settle(run)
      assert row!("runs", id: run.run_id) == before
    end
  end

  describe "lease" do
    test "is live at expires_at and dead one microsecond later", %{world: world, run: run} do
      replay = fn -> World.admit(world, %{request_id: run.request_id, claim_id: run.claim_id}) end
      progress = fn -> Runs.record_progress(run.run_id, fence_attrs(run), run.credential) end

      # Replay rotates the run token and progress renews the lease, so each goes last in turn.
      readers = [stream: fn -> stream(run, run.credential) end, run_token_request: fn -> run_token_request(run) end]

      World.travel!(run, :expired)

      for {name, check} <- readers ++ [progress: progress, admission_replay: replay] do
        assert {name, check.()} in [{name, :lease_expired}, {name, {:error, :lease_expired}}]
      end

      for writer <- [progress, replay] do
        World.travel!(run, :expiry)
        for {name, check} <- readers, writer == progress, do: assert({name, check.()} == {name, :ok})
        assert {:ok, _} = writer.()
      end
    end

    test "after expiry committed publish and hold still replay; Start and any first acceptance do not", %{
      world: world,
      run: run
    } do
      published = World.start_turn!(world, run)
      publish_attrs = %{turn_id: published.turn_id, body: "done", claim_id: run.claim_id}
      {:ok, _} = Messages.publish_reply(world.room_id, run.run_id, run.credential, publish_attrs)

      held = World.start_turn!(world, run)
      World.post!(world, "more context")
      hold_attrs = %{turn_id: held.turn_id, body: "stale", claim_id: run.claim_id}
      {:ok, _} = Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, hold_attrs)

      open = World.turn_attrs(run)
      {:ok, _} = Steering.start_turn(run.run_id, run.credential, open)
      idle = World.run!(world, access: :readonly, agent: "claude_code")
      World.travel!(run, :expired)

      assert {:error, :lease_expired} = Steering.start_turn(run.run_id, run.credential, open)
      assert {:ok, _} = Messages.publish_reply(world.room_id, run.run_id, run.credential, publish_attrs)
      assert {:ok, _} = Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, hold_attrs)

      first = %{turn_id: open.turn_id, body: "late", claim_id: run.claim_id}

      assert {:error, :lease_expired} = Messages.publish_reply(world.room_id, run.run_id, run.credential, first)
      assert {:error, :lease_expired} = Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, first)

      assert {:error, :lease_expired} = Steering.start_turn(idle.run_id, idle.credential, World.turn_attrs(idle))
    end

    test "live lock judges identity, then expiry, then the token", %{run: run} do
      update!("leases", [run_id: run.run_id], lease_token_sha256: Token.hash("rotated"))
      assert live(run) == :unauthorized

      World.travel!(run, :expired)
      assert live(run) == :lease_expired
      assert live(run, run.credential, %{"claim_id" => Ecto.UUID.generate()}) == :ownership_lost
    end
  end

  describe "server-side instance lock" do
    test "refuses a foreign instance, a stale token and an unknown proof", %{world: world, run: run} do
      foreign = Fixtures.enroll(world.user)
      own = world.instance

      lock = fn instance_id, proof, opts ->
        error(fn -> Fence.lock_instance!(run.run_id, instance_id, proof, opts) end)
      end

      assert lock.(foreign.id, :admitted, []) == :unauthorized
      assert lock.(own.id, "anything", []) == :ownership_lost
      assert lock.(own.id, %{"claim_id" => Ecto.UUID.generate()}, []) == :ownership_lost
      assert lock.(own.id, fence_attrs(run), []) == :ok

      rotate_instance_token!(own.id)
      assert lock.(own.id, :admitted, credential: own.credential) == :credential_revoked
    end

    test ":admitted skips the claim_id but still binds generation and lease", %{world: world, run: run} do
      lock = fn -> error(fn -> Fence.lock_instance!(run.run_id, world.instance.id, :admitted) end) end
      assert lock.() == :ok

      update!("leases", [run_id: run.run_id], claim_id: Ecto.UUID.generate())
      assert lock.() == :ownership_lost

      update!("leases", [run_id: run.run_id], claim_id: run.claim_id)
      update!("execution_requests", [id: run.request_id], current_generation: 2)
      assert lock.() == :ownership_lost
    end
  end

  describe "admission replay" do
    test "reports a rejected replay before instance revocation", %{world: world, run: run} do
      revoke_row!(world.instance.id)
      credential = world.instance.credential

      replay = fn accept -> error(fn -> Fence.lock_admission_replay!(run.run_id, credential, accept) end) end

      assert replay.(fn _ -> {:error, :idempotency_conflict} end) == :idempotency_conflict
      assert replay.(fn _ -> :ok end) == :credential_revoked
    end

    test "binds the lease: missing is lease_expired, another claim is ownership_lost", %{world: world, run: run} do
      bind = fn ->
        error(fn ->
          run.run_id
          |> Fence.lock_admission_replay!(world.instance.credential, fn _ -> :ok end)
          |> Fence.bind_lease!()
        end)
      end

      assert bind.() == :ok

      update!("leases", [run_id: run.run_id], claim_id: Ecto.UUID.generate())
      assert bind.() == :ownership_lost

      Repo.delete_all(from(l in "leases", where: l.run_id == type(^run.run_id, :binary_id)))
      assert bind.() == :lease_expired
    end
  end

  describe "approval locks" do
    setup %{world: world, run: run} do
      turn = World.start_turn!(world, run)
      attrs = Map.merge(fence_attrs(run), %{"turn_id" => turn.turn_id, "payload" => %{"tool" => "rm"}})
      {:ok, approval} = Approvals.request(world.room_id, run.run_id, run.credential, attrs)
      %{approval_id: approval.approval_id}
    end

    test "select one approval in any status, or only the run's pending ones in id order", ctx do
      %{world: world, run: run, approval_id: approval_id} = ctx
      first = row!("approval_requests", id: approval_id)
      second_id = insert!("approval_requests", %{first | id: Ecto.UUID.generate(), turn_id: "another-turn"})
      update!("approval_requests", [id: approval_id], status: "approved")

      prompts = fn which ->
        {:ok, fence} = locked(fn -> Fence.lock_prompts!(run.run_id, world.room_id, which) end)
        Enum.map(fence.approvals, &Ecto.UUID.load!(&1.id))
      end

      assert prompts.({:id, approval_id}) == [approval_id]
      assert prompts.({:id, Ecto.UUID.generate()}) == []
      assert prompts.(:pending) == [second_id]

      update!("approval_requests", [id: approval_id], status: "pending")
      assert prompts.(:pending) == Enum.sort([approval_id, second_id])
    end

    test "replay a known id after expiry with only owner and token checks; a new id is fully verified", ctx do
      %{world: world, run: run, approval_id: approval_id} = ctx
      update!("approval_requests", [id: approval_id], status: "expired")
      World.travel!(run, :expired)
      stale = %{"claim_id" => Ecto.UUID.generate()}

      request = fn credential, room_id, id ->
        locked(fn -> Fence.lock_prompt_request!(run.run_id, credential, stale, room_id, id) end)
      end

      assert {:ok, {:replay, _, %{status: "expired"}}} = request.(run.credential, world.room_id, approval_id)
      assert {:error, :ownership_lost} = request.(run.credential, world.room_id, Ecto.UUID.generate())
      assert {:error, :workroom_mismatch} = request.(run.credential, Ecto.UUID.generate(), approval_id)

      assert {:error, :unauthorized} =
               request.(Fixtures.enroll(world.user).credential, world.room_id, approval_id)

      update!("leases", [run_id: run.run_id], lease_token_sha256: Token.hash("rotated"))
      assert {:error, :unauthorized} = request.(run.credential, world.room_id, approval_id)
    end
  end

  test "stop-fact lock names a missing run a proof mismatch", %{world: world} do
    assert error(fn -> Fence.lock_stop_run!(Ecto.UUID.generate(), world.instance.credential) end) ==
             :stop_proof_mismatch
  end

  test "terminal lock refuses a second transition id", %{run: run} do
    {:ok, _} = World.settle(run, "succeeded", "t-1")

    assert error(fn -> Fence.lock_terminal!(run.run_id, run.credential, "t-2", terminal(run)) end) ==
             :terminal_already_settled
  end

  test "an empty forfeiture scope locks nothing but the instance", %{world: world} do
    instance_id = Ecto.UUID.dump!(world.instance.id)
    scope = %{run_ids: [], task_ids: [], room_ids: [], worktree_ids: []}

    assert {:ok, %{instance: %{revoked_at: nil}, rooms: rooms, runs: [], handoffs: [], requests: requests}} =
             locked(fn -> Fence.lock_instance_scope!(instance_id, scope) end)

    assert {rooms, requests} == {%{}, %{}}
  end

  describe "preview stream" do
    setup %{world: world, run: run} do
      %{turn: World.start_turn!(world, run)}
    end

    test "admits the live holder of the active turn only", %{world: world, run: run, turn: turn} do
      opts = [workroom_id: world.room_id, turn_id: turn.turn_id]
      assert stream(run, run.credential, opts) == :ok

      stale = [fence: %{"claim_id" => Ecto.UUID.generate()}]
      assert stream(run, run.credential, opts ++ stale) == :ownership_lost
      assert stream(run, run.credential, Keyword.put(opts, :turn_id, "other-turn")) == :turn_not_active

      World.travel!(run, :expired)
      assert stream(run, run.credential, opts) == :lease_expired

      World.travel!(run, :expiry)
      {:ok, _} = World.settle(run)
      assert stream(run, run.credential, Keyword.delete(opts, :turn_id)) == :turn_not_active
    end

    test "refuses a task writer that no longer holds its claim", %{world: world, run: run} do
      {:ok, _} = World.release(world, run)
      assert stream(run, run.credential, workroom_id: world.room_id) == :ownership_lost
      assert stream(run, run.credential, task_id: world.task_id) == :ownership_lost
    end

    test "refuses a switch-fenced writer", %{world: world, run: run} do
      World.initiate_switch!(world, run)

      assert stream(run, run.credential, workroom_id: world.room_id) == :ownership_lost
    end
  end
end
