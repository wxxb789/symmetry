defmodule SymmetryControl.SwitchStopConformanceTest do
  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.GraphFixtures, only: [project: 0, user_credential: 1]

  alias SymmetryControl.Cutover.Inventory
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks

  @transitions_file Path.join(SymmetryControl.Contracts.contracts_root(), "generated/protocol-transitions.json")

  setup do
    owner = user()
    {daemon, token} = instance(owner)
    {_owner_session, owner_token} = session_token(owner)

    %{task: task, workroom: room} =
      Tasks.create!(:portal, %{
        project_id: project(),
        title: "Switch stop conformance",
        contract: "Verify the product-bound switch source End",
        driver_user_id: owner.id,
        default_agent_profile: "codex"
      })

    %{
      task: task.id,
      room: room.id,
      daemon: daemon.id,
      token: token,
      owner: user_credential(owner),
      owner_token: owner_token
    }
  end

  test "product-bound switch Stop ends the source Run and Request before completion admits the target",
       ctx do
    assert replay_for("record-switch-stop") == "canonical-body"
    base = "/api/v2/instances/#{ctx.daemon}"
    local_id = String.duplicate("e", 64)

    registered =
      put_as(ctx.token, "#{base}/worktrees/#{local_id}", %{
        "schema_version" => "symmetry.v2.worktree_registration",
        "instance_id" => ctx.daemon,
        "worktree_id" => local_id,
        "git_dir_fs_id" => "git-dir-switch",
        "toplevel_fs_id" => "checkout-switch",
        "toplevel" => "/workspace/switch",
        "git_dir" => "/workspace/switch/.git"
      })

    assert registered.status == 201, registered.resp_body
    worktree_id = json_body(registered)["worktree_id"]

    bound =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/bind", %{
        "instance_id" => ctx.daemon,
        "local_worktree_id" => local_id,
        "expected_driver_revision" => 1
      })

    assert bound.status == 200, bound.resp_body

    writer_seq = post_wake(ctx, id: "switch-wake")
    writer_request = request_at(ctx.room, writer_seq)
    run = accepted_admit(ctx, %{"request_id" => writer_request.id})
    assert run["access_mode"] == "writer"
    assert run["worktree_id"] == worktree_id

    initiate =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/switch", %{
        "from_run_id" => run["run_id"],
        "to_agent_profile" => "claude_code",
        "expected_driver_revision" => 1
      })

    assert initiate.status == 202, initiate.resp_body
    switch_id = json_body(initiate)["switch_id"]
    assert is_binary(switch_id)
    assert %{state: "stopping", active_turn: nil} = run_state(run["run_id"])

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^writer_request.id, :binary_id),
               select: e.state
             )
           ) == "running"

    proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "linux_process_group",
      "claim_id" => run["claim_id"],
      "generation" => run["generation"],
      "runtime_epoch" => run["runtime_epoch"],
      "owner_session_id" => run["owner_session_id"],
      "launch_id" => run["launch_id"],
      "receipt_id" => run["receipt_id"]
    }

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => worktree_id,
      "from_run_id" => run["run_id"],
      "stop_proof" => proof,
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    completion = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "worktree_id" => worktree_id,
      "from_run_id" => run["run_id"],
      "outcome" => "completed",
      "stop_proof" => proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "switch-conformance-target",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    # Completion cannot settle the switch or admit the target before source End.
    assert_error(
      put_as(ctx.token, "/api/v2/receipts/switch-completion/#{switch_id}", completion),
      409,
      "stop_not_proven"
    )

    assert %{state: "stopping", terminal: nil} = run_state(run["run_id"])

    stop = put_as(ctx.token, "/api/v2/receipts/stop-proof/#{switch_id}", stop_body)
    assert stop.status == 200, stop.resp_body
    assert json_body(stop)["outcome"] == "accepted"

    assert %{state: "stopped", terminal: "switch-stop-" <> ^switch_id, active_turn: nil} =
             run_state(run["run_id"])

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^writer_request.id, :binary_id),
               select: e.state
             )
           ) == "done"

    claim =
      Repo.one!(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^ctx.daemon, :binary_id) and
              c.worktree_id == type(^worktree_id, :binary_id),
          select: %{owner_run_id: c.owner_run_id, active_switch_id: c.active_switch_id}
        )
      )

    assert claim.owner_run_id == nil
    assert claim.active_switch_id == Ecto.UUID.dump!(switch_id)

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and
                   e.target_agent_profile == "claude_code" and e.disposition == "wake"
             )
           )

    completed = put_as(ctx.token, "/api/v2/receipts/switch-completion/#{switch_id}", completion)
    assert completed.status == 200, completed.resp_body
    assert %{"state" => "completed", "replayed" => false} = json_body(completed)

    assert Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and
                   e.target_agent_profile == "claude_code" and
                   e.disposition == "wake" and e.state == "pending"
             )
           )

    replay_stop = put_as(ctx.token, "/api/v2/receipts/stop-proof/#{switch_id}", stop_body)
    assert replay_stop.status == 200, replay_stop.resp_body
    assert json_body(replay_stop)["replayed"] == true
    assert %{state: "stopped", terminal: "switch-stop-" <> ^switch_id} = run_state(run["run_id"])

    replay_completion = put_as(ctx.token, "/api/v2/receipts/switch-completion/#{switch_id}", completion)
    assert replay_completion.status == 200, replay_completion.resp_body
    assert json_body(replay_completion)["replayed"] == true

    inventory = Inventory.build(%{}, %{})
    refute Enum.any?(inventory["residuals"]["active_runs"], &(&1["run_id"] == run["run_id"]))
    refute Enum.any?(inventory["residuals"]["worktree_claims"], &(&1["worktree_id"] == worktree_id))
    refute Enum.any?(inventory["residuals"]["active_switch_handoffs"], &(&1["switch_id"] == switch_id))
  end

  defp replay_for(transition) do
    @transitions_file |> File.read!() |> Jason.decode!() |> get_in([Access.key!(transition), Access.key!("replay")])
  end

  defp post_wake(ctx, opts) do
    id = Keyword.fetch!(opts, :id)

    assert {:ok, %{seq: seq}} =
             SymmetryControl.Workrooms.Messages.post_message(ctx.room, ctx.owner, %{
               body: "@codex #{id}",
               client_msg_id: id,
               readonly_targets: []
             })

    seq
  end

  defp accepted_admit(ctx, attrs) do
    response = post_as(ctx.token, "/api/v2/workrooms/#{ctx.room}/admit", attrs)
    assert response.status == 200, response.resp_body
    json_body(response)
  end

  defp post_as(token, path, body), do: build_conn() |> send_bearer(token) |> json_post(path, body)
  defp put_as(token, path, body), do: build_conn() |> send_bearer(token) |> json_put(path, body)

  defp assert_error(response, status, error) do
    assert {response.status, json_body(response)["error"]} == {status, error}
  end

  defp request_at(room, seq) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == ^seq,
      select: %{id: e.id, state: e.state, kind: e.kind, disposition: e.disposition}
    )
    |> Repo.one!()
    |> Map.update!(:id, &Ecto.UUID.load!/1)
  end

  defp run_state(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{
          state: r.state,
          active_turn: r.active_turn_id,
          last_turn: r.last_turn_id,
          observed: r.observed_room_seq,
          terminal: r.terminal_transition_id
        }
      )
    )
  end
end
