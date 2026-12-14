defmodule SymmetryControlWeb.RunRoomMessageTest do
  use SymmetryControl.AuthCase, async: false

  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Workrooms.Messages

  test "a stale room cut publishes the catalogued conflict envelope", %{conn: conn} do
    alice = user()
    {instance, _instance_token} = instance(alice)
    project = project()
    room = workroom(project)
    run = run(instance, alice, room)
    turn = start_turn(run)

    # A concurrent human message advances the locked room watermark past the run's observed cut,
    # so the very next agent reply is stale by exactly that sequence.
    {:ok, _human} = Messages.post_message(room, user_credential(alice), %{body: "newer", client_msg_id: "newer-1"})

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_post("/api/v2/runs/#{run.run_id}/room-messages", %{
        "workroom_id" => room,
        "turn_id" => turn.turn_id,
        "body" => "late reply",
        "claim_id" => run.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0
      })

    assert response.status == 409

    body = json_body(response)
    assert body["error"] == "stale_room_seq"
    assert body["retry"] == "after_refresh"
    assert body["context"] == %{"current_room_seq" => 1}
    assert Enum.sort(Map.keys(body)) == ["context", "error", "retry"]
  end

  test "a clean silent NO_REPLY reply admits a null seq through the compiled receipt schema", %{
    conn: conn
  } do
    alice = user()
    {instance_record, _instance_token} = instance(alice)
    room = workroom(project())
    run = run(instance_record, alice, room)
    turn = start_turn(run)
    head = String.duplicate("a", 40)
    digest = String.duplicate("b", 64)

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_post("/api/v2/runs/#{run.run_id}/room-messages", %{
        "workroom_id" => room,
        "turn_id" => turn.turn_id,
        "body" => "NO_REPLY",
        "claim_id" => run.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "silence_intent" => true,
        "before_head" => head,
        "after_head" => head,
        "before_status_sha256" => digest,
        "after_status_sha256" => digest,
        "before_content_sha256" => digest,
        "after_content_sha256" => digest,
        "mutating_tools" => [],
        "mutation_evidence_status" => "observed"
      })

    assert response.status == 200
    body = json_body(response)
    assert body["silent"] == true
    assert body["seq"] == nil
    assert body["event"] == nil
    assert body["wakeups"] == []
    assert is_integer(body["room_seq"])
  end
end
