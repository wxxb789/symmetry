defmodule SymmetryControl.WireCutover0049bTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.Occupancy0049bHelpers

  alias SymmetryControl.Accounts
  alias SymmetryControl.Contracts
  alias SymmetryControl.GraphFixtures
  alias SymmetryControl.Repo
  alias SymmetryControl.Worktrees.RunStops

  require Phoenix.ChannelTest

  defp bound_task_room!(ctx) do
    %{task: task, room: room} = create_task!(ctx)
    bind_task!(ctx, task)
    %{task_id: task, room_id: room}
  end

  defp admit_run!(ctx, task_room, wake_label) do
    seq = wake!(ctx, task_room.room_id, wake_label)
    request = request_at!(task_room.room_id, seq)
    claim_id = uuid7()

    response =
      admit_as(ctx.alice_instance_token, task_room.room_id, %{
        "claim_id" => claim_id,
        "local_worktree_id" => ctx.local_worktree_id,
        "request_id" => request.id
      })

    assert response.status == 200, response.resp_body
    json_body(response)
  end

  defp ws_grant(ctx) do
    {:ok, credential} = Accounts.authenticate_session(ctx.alice_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)
    grant.token
  end

  defp connect_socket(token) do
    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: token})

    socket
  end

  defp terminal_fields(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{
          state: r.state,
          terminal_transition_id: r.terminal_transition_id,
          terminal_body: r.terminal_body,
          terminal_body_sha256: r.terminal_body_sha256,
          terminal_accepted_at: r.terminal_accepted_at
        }
      )
    )
  end

  defp legacy_rows(run_id) do
    Repo.all(
      from(s in "run_stops_legacy",
        where: s.run_id == type(^run_id, :binary_id),
        select: %{
          run_id: s.run_id,
          launch_id: s.launch_id,
          receipt_id: s.receipt_id,
          source: s.source,
          worktree_id: s.worktree_id,
          fence: s.fence,
          stop_proof: s.stop_proof,
          release_digest: s.release_digest
        }
      )
    )
  end

  test "an old 2.1.0 HTTP request and channel join receive protocol_version_mismatch while 2.2.0 progresses" do
    ctx = world()
    task_room = bound_task_room!(ctx)

    old_http =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> put_req_header("x-symmetry-protocol-version", "2.1.0")
      |> get("/api/v2/workrooms/#{task_room.room_id}/events")

    assert old_http.status == 422
    old_body = json_body(old_http)
    assert old_body["error"] == "protocol_version_mismatch"
    assert old_body["context"] == %{"expected" => "2.2.0", "received" => "2.1.0"}

    current_http =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> put_req_header("x-symmetry-protocol-version", "2.2.0")
      |> get("/api/v2/workrooms/#{task_room.room_id}/events")

    assert current_http.status == 200, current_http.resp_body

    socket = connect_socket(ws_grant(ctx))

    old_join =
      Phoenix.ChannelTest.join(socket, "workroom:" <> task_room.room_id, %{
        "protocol_version" => "2.1.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    assert {:error, rejection} = old_join

    assert rejection == %{
             error: "protocol_version_mismatch",
             retry: "never",
             context: %{expected: "2.2.0", received: "2.1.0"}
           }

    current_join =
      Phoenix.ChannelTest.join(connect_socket(ws_grant(ctx)), "workroom:" <> task_room.room_id, %{
        "protocol_version" => "2.2.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    assert {:ok, reply, _channel} = current_join
    assert reply["mode"] == "snapshot"
  end

  test "retained run_stops, run_stops_legacy evidence and terminal fences stay byte-identical across new operations" do
    ctx = world()
    task_room = bound_task_room!(ctx)
    retained = admit_run!(ctx, task_room, "wake-retained")

    release =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        %{
          "schema_version" => "symmetry.v2.worktree_release",
          "local_worktree_id" => ctx.local_worktree_id,
          "stop_proof" => %{
            "run_id" => retained["run_id"],
            "claim_id" => retained["claim_id"],
            "os_mechanism" => "linux_process_group",
            "wait_stopped" => true
          }
        }
      )

    assert release.status == 200, release.resp_body

    ended =
      put_as(retained["run_token"], "/api/v2/runs/#{retained["run_id"]}/terminal/end-retained-0049b", %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "claim_id" => retained["claim_id"],
        "transition_id" => "end-retained-0049b",
        "state" => "stopped"
      })

    assert ended.status == 200, ended.resp_body

    legacy_run = GraphFixtures.run(ctx.alice_instance, ctx.alice, task_room.room_id, %{task_id: task_room.task_id})

    legacy = %{
      run_id: Ecto.UUID.dump!(legacy_run.run_id),
      launch_id: "launch-legacy-" <> legacy_run.run_id,
      receipt_id: "rcpt-legacy-" <> legacy_run.run_id,
      source: "claim:" <> ctx.worktree_id,
      worktree_id: Ecto.UUID.dump!(ctx.worktree_id),
      fence: %{
        "claim_id" => legacy_run.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-legacy-" <> legacy_run.run_id,
        "launch_id" => "launch-legacy-" <> legacy_run.run_id,
        "receipt_id" => "rcpt-legacy-" <> legacy_run.run_id
      },
      stop_proof: %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-legacy-" <> legacy_run.run_id,
        "receipt_id" => "rcpt-legacy-" <> legacy_run.run_id
      },
      release_digest: :crypto.hash(:sha256, "legacy-0049b")
    }

    Repo.insert_all("run_stops_legacy", [legacy])

    stops_before = stop_rows(retained["run_id"])
    assert length(stops_before) == 1
    legacy_before = legacy_rows(legacy_run.run_id)
    assert length(legacy_before) == 1
    terminal_before = terminal_fields(retained["run_id"])
    assert terminal_before.state == "stopped"
    assert terminal_before.terminal_transition_id == "end-retained-0049b"

    # Fresh-install cutover: new operations on other runs happen with no drain step.
    new_ctx = world()
    new_task_room = bound_task_room!(new_ctx)
    new_run = admit_run!(new_ctx, new_task_room, "wake-new-cutover")

    prelaunch_id =
      "prelaunch-" <>
        (:sha256 |> :crypto.hash(new_run["run_id"]) |> Base.encode16(case: :lower) |> binary_part(0, 32))

    ended =
      put_as(
        new_run["run_token"],
        "/api/v2/runs/#{new_run["run_id"]}/terminal/#{prelaunch_id}",
        %{
          "schema_version" => "symmetry.v2.terminal_transition",
          "claim_id" => new_run["claim_id"],
          "transition_id" => prelaunch_id,
          "state" => "failed"
        }
      )

    assert ended.status == 200, ended.resp_body

    no_launch =
      post_as(
        new_ctx.alice_instance_token,
        "/api/v2/instances/#{new_ctx.alice_instance_id}/worktree-claims/no-launch-stop",
        %{
          "schema_version" => "symmetry.v2.no_launch_stop",
          "local_worktree_id" => new_ctx.local_worktree_id,
          "run_id" => new_run["run_id"],
          "claim_id" => new_run["claim_id"]
        }
      )

    assert no_launch.status == 200, no_launch.resp_body
    assert stop_rows(new_run["run_id"]) == []
    assert RunStops.stopped?(new_run["run_id"]) == false

    assert stop_rows(retained["run_id"]) == stops_before
    assert legacy_rows(legacy_run.run_id) == legacy_before
    assert terminal_fields(retained["run_id"]) == terminal_before
    assert Contracts.protocol_version() == "2.2.0"
  end
end
