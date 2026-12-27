defmodule SymmetryControlWeb.WorkroomSinglePathHttpTest do
  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo

  @protocol SymmetryControl.Contracts.protocol_version()

  test "HTTP requests presenting protocol 2.1.0 fail closed", %{conn: conn} do
    alice = user()
    {instance_record, instance_token} = instance(alice)
    room = workroom(project())
    run = run(instance_record, alice, room)

    body = %{
      "claim_id" => run.claim_id,
      "turn_id" => "turn-version",
      "steer_mode" => "unsupported",
      "redaction_version" => 0
    }

    response =
      conn
      |> put_req_header("x-symmetry-protocol-version", "2.1.0")
      |> send_bearer(instance_token)
      |> json_post("/api/v2/runs/#{run.run_id}/turns", body)

    assert response.status == 422
    payload = json_body(response)
    assert payload["error"] == "protocol_version_mismatch"
    assert payload["retry"] == "never"
    assert payload["context"] == %{"expected" => @protocol, "received" => "2.1.0"}
  end

  test "HTTP admission through StartTurn activates once and replays via instance_token", %{conn: conn} do
    alice = user()
    {instance_record, instance_token} = instance(alice)
    local_id = String.duplicate("a", 64)
    wt = worktree(instance_record, %{local_worktree_id: local_id})
    task = task(project(), alice, %{host_instance_id: instance_record.id, worktree_id: wt})
    room = workroom(project(), %{task_id: task, max_agent_hops: 3})

    {:ok, msg} =
      SymmetryControl.Workrooms.Messages.post_message(room, user_credential(alice), %{
        body: "@codex start through http",
        client_msg_id: "http-start-1"
      })

    admit =
      conn
      |> send_bearer(instance_token)
      |> json_post("/api/v2/workrooms/#{room}/admit", %{
        "claim_id" => Ecto.UUID.generate(),
        "local_worktree_id" => local_id
      })

    assert admit.status == 200
    admitted = json_body(admit)
    assert admitted["seed_room_seq"] == msg.seq

    attrs = %{
      "claim_id" => admitted["claim_id"],
      "turn_id" => "turn-http-single",
      "steer_mode" => "native_mid_turn",
      "seed_room_seq" => admitted["seed_room_seq"],
      "redaction_version" => admitted["redaction_version"]
    }

    response =
      conn
      |> send_bearer(admitted["run_token"])
      |> json_post("/api/v2/runs/#{admitted["run_id"]}/turns", attrs)

    assert response.status == 200
    started = json_body(response)
    assert started["replayed"] == false
    assert started["turn_id"] == "turn-http-single"
    assert started["observed_room_seq"] == msg.seq
    assert started["state_version"] > 0
    assert started["seed_sha256"] == admitted["seed_sha256"]

    replay_conn = build_conn()
    replay =
      replay_conn
      |> send_bearer(instance_token)
      |> json_post("/api/v2/runs/#{admitted["run_id"]}/turns", attrs)

    assert replay.status == 200
    replayed = json_body(replay)
    assert replayed["replayed"] == true
    assert replayed["state_version"] == started["state_version"]
    assert replayed["canonical_seed_json"] == started["canonical_seed_json"]
    assert replayed["seed_sha256"] == started["seed_sha256"]

    assert Repo.one(
             from(r in "runs",
               where: r.id == type(^admitted["run_id"], :binary_id),
               select: r.active_turn_id
             )
           ) == "turn-http-single"
  end

  test "HTTP steer applied advances only while active and replays with instance_token", %{conn: conn} do
    {run, command} = active_steer("applied")

    body = %{
      "claim_id" => run.claim_id,
      "turn_id" => "turn-active",
      "covered_room_seq" => command.covered_room_seq
    }

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_put("/api/v2/runs/#{run.run_id}/steer/#{command.id}/applied", body)

    assert response.status == 200
    receipt = json_body(response)
    assert receipt["outcome"] == "applied"
    assert receipt["advanced"] == true
    assert receipt["seq"] == command.covered_room_seq

    replay =
      build_conn()
      |> send_bearer(run.instance_token)
      |> json_put("/api/v2/runs/#{run.run_id}/steer/#{command.id}/applied", body)

    assert replay.status == 200
    replayed = json_body(replay)
    assert replayed["replayed"] == true
    assert replayed["outcome"] == "applied"
    assert replayed["seq"] == command.covered_room_seq

    assert Repo.one(
             from(r in "runs",
               where: r.id == type(^run.run_id, :binary_id),
               select: %{observed: r.observed_room_seq, turn: r.active_turn_id}
             )
           ) == %{observed: command.covered_room_seq, turn: "turn-active"}
  end

  test "HTTP steer not_applied_proven converts to wake once and replays with instance_token", %{conn: conn} do
    {run, command} = active_steer("not-applied")

    body = %{
      "claim_id" => run.claim_id,
      "turn_id" => "turn-active",
      "status" => "not_applied_proven"
    }

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_put("/api/v2/runs/#{run.run_id}/steer/#{command.id}/unapplied", body)

    assert response.status == 200
    receipt = json_body(response)
    assert receipt["outcome"] == "not_applied_proven"
    assert receipt["disposition"] == "wake"
    assert receipt["command_state"] == "rejected"
    assert receipt["replayed"] == false

    replay =
      build_conn()
      |> send_bearer(run.instance_token)
      |> json_put("/api/v2/runs/#{run.run_id}/steer/#{command.id}/unapplied", body)

    assert replay.status == 200
    replayed = json_body(replay)
    assert replayed["replayed"] == true
    assert replayed["disposition"] == "wake"

    assert Repo.one(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^run.workroom_id, :binary_id) and
                   e.cause_event_seq == ^command.covered_room_seq and
                   e.disposition == "wake",
               select: count(e.id)
             )
           ) == 1
  end

  test "HTTP steer unknown holds steer_unknown with zero wake and replays with instance_token", %{conn: conn} do
    {run, command} = active_steer("unknown")

    body = %{
      "claim_id" => run.claim_id,
      "turn_id" => "turn-active",
      "status" => "unknown"
    }

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_put("/api/v2/runs/#{run.run_id}/steer/#{command.id}/unapplied", body)

    assert response.status == 200
    receipt = json_body(response)
    assert receipt["outcome"] == "unknown"
    assert receipt["disposition"] == "steer_unknown"
    assert receipt["command_state"] == "unknown"

    replay =
      build_conn()
      |> send_bearer(run.instance_token)
      |> json_put("/api/v2/runs/#{run.run_id}/steer/#{command.id}/unapplied", body)

    assert replay.status == 200
    replayed = json_body(replay)
    assert replayed["replayed"] == true
    assert replayed["outcome"] == "unknown"

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^run.workroom_id, :binary_id) and
                   e.cause_event_seq == ^command.covered_room_seq and
                   e.disposition == "wake"
             )
           )
  end

  defp active_steer(tag) do
    alice = user()
    {instance_record, instance_token} = instance(alice)
    project = project()
    wt = worktree(instance_record)
    task = task(project, alice, %{host_instance_id: instance_record.id, worktree_id: wt})
    room = workroom(project, %{task_id: task, max_agent_hops: 3})
    run = run(instance_record, alice, room, %{target_agent_profile: "codex", task_id: task})
    claim(instance_record, wt, run)
    start_turn(run, %{turn_id: "turn-active"})

    {:ok, _message} =
      SymmetryControl.Workrooms.Messages.post_message(room, user_credential(alice), %{
        body: "@codex steer #{tag}",
        client_msg_id: "http-steer-#{tag}"
      })

    command =
      Repo.one!(
        from(c in "run_commands",
          where: c.run_id == type(^run.run_id, :binary_id) and c.kind == "steer",
          order_by: [desc: c.command_seq],
          limit: 1,
          select: %{id: c.id, covered_room_seq: c.covered_room_seq}
        )
      )
      |> Map.update!(:id, &Ecto.UUID.load!/1)

    {Map.put(run, :instance_token, instance_token), command}
  end
end
