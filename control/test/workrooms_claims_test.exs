defmodule SymmetryControl.Workrooms.ClaimsTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @local_id String.duplicate("a", 64)

  setup do
    user = user()
    project = project()
    {instance_record, token} = instance(user)
    worktree = worktree(instance_record, %{local_worktree_id: @local_id})
    task = task(project, user, %{host_instance_id: instance_record.id, worktree_id: worktree})
    room = workroom(project, %{task_id: task, max_agent_hops: 2})

    %{
      user: user,
      token: token,
      instance: instance_record,
      instance_credential: instance_credential(instance_record),
      worktree: worktree,
      task: task,
      room: room
    }
  end

  test "exactly one writer admits on a dirty worktree and an exact retry keeps its claim", ctx do
    Repo.update_all(from(w in "worktrees", where: w.id == type(^ctx.worktree, :binary_id)),
      set: [read_only: %{"dirty" => true}]
    )

    attrs = pending_admit(ctx)
    other = pending_admit(ctx)
    assert {:ok, first} = admit(ctx, attrs)
    occupied = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert occupied.owner_run_id == first["run_id"]
    assert occupied.owner_fence == %{"claim_id" => attrs.claim_id}

    assert {:ok, replay} = admit(ctx, attrs)
    assert replay["run_id"] == first["run_id"]
    assert {:error, :worktree_claimed} = admit(ctx, other)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == occupied
  end

  test "concurrent writer admits serialize to one owner", ctx do
    requests = [pending_admit(ctx), pending_admit(ctx)]
    parent = self()

    tasks =
      Enum.map(requests, fn attrs ->
        Task.async(fn ->
          Sandbox.allow(Repo, parent, self())
          admit(ctx, attrs)
        end)
      end)

    assert [{:error, :worktree_claimed}, {:ok, winner}] = tasks |> Task.await_many(10_000) |> Enum.sort()
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == winner["run_id"]
  end

  test "release requires a durable same-owner stop proof and never clears a replacement", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, run1)
    release = release_attrs(run1, @local_id)
    occupied = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    assert {:error, :unproven_stop} = release(ctx, put_in(release, ["stop_proof", "wait_stopped"], false))
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == occupied
    assert stop_rows(run1.run_id) == []

    assert {:ok, %{replayed: false} = released} = release(ctx, release)
    assert {:ok, %{replayed: true} = replay} = release(ctx, release)
    assert replay.lock_version == released.lock_version
    assert [{proof, _, _, _}] = stops = stop_rows(run1.run_id)
    assert proof == release["stop_proof"]

    assert {:ok, successor} = admit(ctx, pending_admit(ctx))
    claim_with_successor = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_with_successor.owner_run_id == successor["run_id"]

    assert {:ok, %{replayed: true} = replay_under_successor} = release(ctx, release)
    assert replay_under_successor.lock_version == released.lock_version
    assert {:error, :idempotency_conflict} =
             release(ctx, put_in(release, ["stop_proof", "os_mechanism"], "systemd_scope"))

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_successor
    assert stop_rows(run1.run_id) == stops
  end

  test "release without both required proof identities fails closed", ctx do
    writer = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, writer)
    before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    attrs = release_attrs(writer, @local_id)
    proof = attrs["stop_proof"]

    for key <- ["run_id", "claim_id"], malformed <- [Map.delete(proof, key), Map.put(proof, key, nil)] do
      assert {:error, :unproven_stop} = release(ctx, %{attrs | "stop_proof" => malformed})
    end

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == before
    assert stop_rows(writer.run_id) == []
    assert {:ok, %{replayed: false}} = release(ctx, attrs)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil
  end

  test "release rejects proof not bound to the owner and leaves the pause barrier intact", ctx do
    writer = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, writer)
    before = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    Repo.update_all(from(t in "tasks", where: t.id == type(^ctx.task, :binary_id)),
      set: [pausing_until_stop_of_run_id: Ecto.UUID.dump!(writer.run_id), pausing_until_stop_of_launch_id: writer.claim_id]
    )

    attrs = release_attrs(writer, @local_id)

    for key <- ["run_id", "claim_id"] do
      assert {:error, :stop_proof_mismatch} = release(ctx, put_in(attrs, ["stop_proof", key], Ecto.UUID.generate()))
    end

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == before
    assert RunStops.pause_blocked?(Tasks.lock!(ctx.task))
    assert stop_rows(writer.run_id) == []

    assert {:ok, %{replayed: false}} = release(ctx, attrs)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil
    refute RunStops.pause_blocked?(Tasks.lock!(ctx.task))
  end

  test "an active switch blocks a competing Admit and direct release", ctx do
    writer = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, writer)

    assert {:ok, %{switch_id: switch_id}} =
             Switches.initiate(ctx.task, user_credential(ctx.user), %{
               from_run_id: writer.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    assert %{active_switch_id: ^switch_id} = fenced = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert {:error, :switch_in_progress} = admit(ctx, pending_admit(ctx))
    assert {:error, :switch_in_progress} = release(ctx, release_attrs(writer, @local_id))
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == fenced
    assert stop_rows(writer.run_id) == []
  end

  test "readonly Admit does not acquire the physical writer lock", ctx do
    assert {:ok, %{"access_mode" => "readonly"}} = admit(ctx, pending_admit(ctx, "readonly"))
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == nil

    assert {:ok, %{"access_mode" => "writer", "run_id" => run_id}} = admit(ctx, pending_admit(ctx))
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run_id
  end

  test "release rejects ambiguous proof identity keys", ctx do
    writer = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, writer)
    before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    attrs = release_attrs(writer, @local_id)

    for field <- [:run_id, :claim_id] do
      ambiguous = put_in(attrs, ["stop_proof", field], Ecto.UUID.generate())
      assert {:error, :unproven_stop} = release(ctx, ambiguous)
    end

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == before
    assert stop_rows(writer.run_id) == []
    assert {:ok, %{replayed: false}} = release(ctx, attrs)
  end

  test "HTTP release replays only the original proof and rejects retired fence echoes", ctx do
    writer = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, writer)
    path = "/api/v2/instances/#{ctx.instance.id}/worktree-claims/release"
    conn = send_bearer(ctx.conn, ctx.token)
    attrs = release_attrs(writer, @local_id)

    for {field, value} <- [{"generation", 1}, {"runtime_epoch", 0}, {"launch_id", "old"}, {"receipt_id", "old"}] do
      assert %{status: 400} = json_post(conn, path, Map.put(attrs, field, value))
      assert %{status: 400} = json_post(conn, path, put_in(attrs, ["stop_proof", field], value))
    end

    assert %{status: 200} = accepted = json_post(conn, path, attrs)
    assert json_body(accepted)["state"] == "unclaimed"
    released = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert released.owner_run_id == nil
    stops = stop_rows(writer.run_id)

    mismatch = put_in(attrs, ["stop_proof", "claim_id"], Ecto.UUID.generate())
    assert %{status: 409} = rejected = json_post(conn, path, mismatch)
    assert json_body(rejected)["error"] == "stop_proof_mismatch"

    changed = put_in(attrs, ["stop_proof", "os_mechanism"], "systemd_scope")
    assert %{status: 409} = rejected = json_post(conn, path, changed)
    assert json_body(rejected)["error"] == "idempotency_conflict"

    assert %{status: 200} = replay = json_post(conn, path, attrs)
    assert json_body(replay) == json_body(accepted)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == released
    assert stop_rows(writer.run_id) == stops
  end

  test "a physically stopped but not ended writer cannot reoccupy its worktree", ctx do
    attrs = pending_admit(ctx)
    assert {:ok, writer} = admit(ctx, attrs)
    run_id = writer["run_id"]

    assert %{status: 200} =
             ctx.conn
             |> send_bearer(writer["run_token"])
             |> json_post("/api/v2/runs/#{run_id}/turns", %{
               "claim_id" => writer["claim_id"],
               "turn_id" => "turn-before-stop",
               "steer_mode" => "native_mid_turn",
               "seed_room_seq" => writer["seed_room_seq"],
               "redaction_version" => writer["redaction_version"]
             })

    stop = release_attrs(writer, @local_id)
    assert {:ok, %{replayed: false}} = release(ctx, stop)
    claim_after_stop = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after_stop.owner_run_id == nil
    assert [_] = stops = stop_rows(run_id)

    assert {:error, :run_already_active} = admit(ctx, attrs)
    assert {:error, :no_runnable_request} = admit(ctx, %{attrs | claim_id: Ecto.UUID.generate()})
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after_stop

    assert {:ok, successor} = admit(ctx, pending_admit(ctx))
    assert successor["run_id"] != run_id
    claim_with_successor = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_with_successor.owner_run_id == successor["run_id"]

    assert {:error, :run_already_active} = admit(ctx, attrs)
    assert {:ok, %{replayed: true}} = release(ctx, stop)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_successor
    assert stop_rows(run_id) == stops
  end

  defp pending_admit(ctx, access_mode \\ "writer") do
    request_id =
      Admission.insert_request!(%{
        workroom_id: ctx.room,
        task_id: ctx.task,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: access_mode,
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0
      })

    %{request_id: request_id, claim_id: Ecto.UUID.generate(), local_worktree_id: @local_id}
  end

  defp admit(ctx, attrs), do: Admission.admit_next(ctx.room, ctx.instance_credential, attrs)
  defp release(ctx, attrs), do: WriterLock.release!(ctx.worktree, ctx.instance_credential, attrs)

  defp stop_rows(run_id) do
    Repo.all(
      from(s in "run_stops",
        where: s.run_id == type(^run_id, :binary_id),
        select: {s.stop_proof, s.proof_sha256, s.accepted_at, s.worktree_id}
      )
    )
  end
end
