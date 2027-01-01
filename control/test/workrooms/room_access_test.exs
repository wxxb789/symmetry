defmodule SymmetryControl.Workrooms.RoomAccessTest do
  @moduledoc "Which credential may read, mutate or promote a Workroom."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.RoomAccess
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Workrooms.Switches

  # A user of another team; only a team-less insert can create one.
  defp outsider do
    user = Fixtures.user()
    team_id = insert!("teams", slug: Fixtures.unique("team"), name: "Other")
    update!("users", [id: user.id], team_id: team_id)
    Fixtures.sign_in(user)
  end

  test "each credential class reaches exactly its own rooms" do
    world = World.new()
    other = World.new(user: world.user)
    run = World.run!(world)
    foreign_run = World.run!(other)
    bystander = Fixtures.enroll(world.user)

    for {label, credential, allowed?} <- [
          {"team member", Fixtures.sign_in(), true},
          {"other team", outsider(), false},
          {"the run of this room", run.credential, true},
          {"a run of another room", foreign_run.credential, false},
          {"host instance", world.instance.credential, true},
          {"non-host instance", bystander.credential, false},
          {"recall token", Fixtures.recall(world.instance).credential, false}
        ] do
      expected = if allowed?, do: :ok, else: :unauthorized

      assert {label, reason(Query.join(world.room_id, credential, 0, 0))} == {label, expected}
    end

    assert RoomAccess.room_member?(Query.room(world.room_id), world.user.id)
  end

  defp reason({:ok, _}), do: :ok
  defp reason({:error, reason}), do: reason

  test "task mutations require project membership" do
    world = World.new()
    run = World.run!(world)

    assert Switches.initiate(world.task_id, outsider(), %{
             from_run_id: run.run_id,
             to_agent_profile: "omp",
             expected_driver_revision: 1
           }) == {:error, :unauthorized}

    stranger = Fixtures.enroll()
    update!("users", [id: stranger.record.owner_user_id], team_id: insert!("teams", slug: "elsewhere", name: "E"))
    credential = %{stranger.credential | instance_id: world.instance.id}

    assert SnapshotRelay.stage_candidate(world.task_id, credential, %{
             candidate_oid: Fixtures.oid(),
             file_manifest_sha256: Fixtures.sha256("m"),
             target_instance_id: stranger.id,
             manifest: %{"entries" => [], "total_bytes" => 0}
           }) == {:error, :unauthorized}
  end

  test "redaction and approval resolution need the driver, and refusals never reveal a receipt" do
    world = World.new()
    run = World.run!(world)
    turn = World.start_turn!(world, run)
    %{seq: seq} = World.post!(world, "[discuss] note")

    {:ok, approval} =
      Approvals.request(world.room_id, run.run_id, run.credential, %{
        turn_id: turn.turn_id,
        claim_id: run.claim_id,
        payload: %{"tool" => "shell"}
      })

    teammate = Fixtures.sign_in()
    stranger = outsider()

    for {credential, expected} <- [{teammate, :driver_required}, {stranger, :unauthorized}] do
      assert Redaction.redact(world.room_id, credential, seq, nil, "r-1") == {:error, expected}

      assert Approvals.resolve(world.room_id, approval.approval_id, credential, "approved", "a-1") ==
               {:error, expected}
    end

    {:ok, _} = Redaction.redact(world.room_id, world.session, seq, nil, "r-1")
    assert Redaction.redact(world.room_id, stranger, seq, nil, "r-1") == {:error, :unauthorized}

    # A room with no Task has no driver seat to require.
    room = Fixtures.room(world.project_id)
    {:ok, %{seq: lone}} = Messages.post_message(room.id, teammate, %{body: "[discuss] x", client_msg_id: "c-1"})
    assert {:ok, _} = Redaction.redact(room.id, teammate, lone)
  end

  test "only a human project member promotes a room into a task" do
    world = World.new()
    room = Fixtures.room(world.project_id)

    assert Messages.promote(room.id, world.instance.credential) == {:error, :unauthorized_credential_class}
    assert Messages.promote(room.id, outsider()) == {:error, :unauthorized}
    assert {:ok, %{task_id: task_id, replayed: false}} = Messages.promote(room.id, world.session, %{title: "Work"})
    assert row!("tasks", id: task_id).driver_user_id == world.user.id
    assert {:ok, %{task_id: ^task_id, replayed: true}} = Messages.promote(room.id, world.session)
  end
end
