defmodule SymmetryControl.TurnReceipts0049aTest do
  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.GraphFixtures, only: [project: 0, user_credential: 1]

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Accounts
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Tasks
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Redaction

  setup do
    Clock.clear_test_time()
    on_exit(fn -> Clock.clear_test_time() end)

    owner = user()
    {daemon, token} = instance(owner)
    {_owner_session, owner_token} = session_token(owner)

    %{task: task, workroom: room} =
      Tasks.create!(:portal, %{
        project_id: project(),
        title: "Turn receipts 0049a",
        contract: "Prove durable immutable turn start/publish/hold receipts",
        driver_user_id: owner.id,
        default_agent_profile: "codex"
      })

    %{
      task: task.id,
      room: room.id,
      daemon: daemon.id,
      token: token,
      owner: user_credential(owner),
      owner_id: owner.id,
      owner_token: owner_token
    }
  end

  test "bound writer Start and Publish exact replay return stored results without duplicate event or hop",
       ctx do
    run = bind_and_admit_writer(ctx, "bound-replay")
    attrs = turn_start_attrs(run, "turn-replay")
    first_start = post_as(run["run_token"], run_path(run, "turns"), attrs)
    assert first_start.status == 200, first_start.resp_body
    started = json_body(first_start)

    assert %{
             "replayed" => false,
             "run_id" => run_id,
             "turn_id" => "turn-replay",
             "observed_room_seq" => seed,
             "room_seq" => seed,
             "state_version" => state_version,
             "redaction_version" => 0,
             "canonical_seed_json" => canonical_seed_json,
             "seed_sha256" => seed_sha256
           } = started

    assert run_id == run["run_id"]
    assert seed == run["seed_room_seq"]
    room_snapshot = room_snapshot(ctx.room)

    for token <- [run["run_token"], ctx.token] do
      replay = post_as(token, run_path(run, "turns"), attrs)
      assert replay.status == 200, replay.resp_body

      assert %{
               "replayed" => true,
               "observed_room_seq" => ^seed,
               "room_seq" => ^seed,
               "state_version" => ^state_version,
               "redaction_version" => 0,
               "canonical_seed_json" => ^canonical_seed_json,
               "seed_sha256" => ^seed_sha256
             } = json_body(replay)
    end

    assert room_snapshot(ctx.room) == room_snapshot
    assert count_runs(ctx.room) == 1
    assert count_turn_receipts(run["run_id"]) == 1

    body = turn_body(ctx, run, "turn-replay", "@claude_code take this reply")
    published = post_as(run["run_token"], run_path(run, "room-messages"), body)
    assert published.status == 200, published.resp_body
    first_publish = json_body(published)
    seq = first_publish["seq"]

    assert %{"silent" => false, "seq" => ^seq, "room_seq" => ^seq} = first_publish
    assert first_publish["event"]["kind"] == "message"
    refute Map.has_key?(first_publish["event"]["payload"], "turn_ref")
    assert length(first_publish["wakeups"]) == 1
    assert message_seq(run["run_id"]) == [seq]
    assert wake_requests(ctx.room, seq, "claude_code") == 1
    assert room_hops(ctx.room) == 2
    closed_receipt = turn_receipt_row(run["run_id"], "turn-replay")

    :ok = Notify.subscribe(ctx.room)
    room_after_publish = room_snapshot(ctx.room)

    for token <- [run["run_token"], ctx.token] do
      replay = post_as(token, run_path(run, "room-messages"), body)
      assert replay.status == 200, replay.resp_body
      assert json_body(replay) == first_publish
    end

    room_topic = "workroom:events:" <> ctx.room
    refute_receive %Broadcast{topic: ^room_topic}, 50
    assert message_seq(run["run_id"]) == [seq]
    assert wake_requests(ctx.room, seq, "claude_code") == 1
    assert room_hops(ctx.room) == 2
    assert room_snapshot(ctx.room) == room_after_publish

    conflict =
      post_as(ctx.token, run_path(run, "room-messages"), Map.put(body, "body", "different settled body"))

    assert_error(conflict, 409, "idempotency_conflict")
    assert message_seq(run["run_id"]) == [seq]
    assert wake_requests(ctx.room, seq, "claude_code") == 1
    assert room_snapshot(ctx.room) == room_after_publish
    assert turn_receipt_row(run["run_id"], "turn-replay") == closed_receipt

    {:ok, expiry, 0} = DateTime.from_iso8601(run["lease_expires_at"])
    Clock.put_test_time(DateTime.shift(expiry, minute: 1))
    after_expiry = post_as(ctx.token, run_path(run, "room-messages"), body)
    assert after_expiry.status == 200, after_expiry.resp_body
    assert json_body(after_expiry) == first_publish
    assert turn_receipt_row(run["run_id"], "turn-replay") == closed_receipt

    assert_error(
      post_as(ctx.token, run_path(run, "room-messages"), Map.put(body, "body", "different after expiry")),
      409,
      "idempotency_conflict"
    )

    assert turn_receipt_row(run["run_id"], "turn-replay") == closed_receipt
  end

  test "Start after Publish returns turn_closed, preserves the closed turn, and still allows a new turn", ctx do
    run = bind_and_admit_writer(ctx, "closed-turn")
    attrs = turn_start_attrs(run, "turn-once")
    first_start = post_as(run["run_token"], run_path(run, "turns"), attrs)
    assert first_start.status == 200, first_start.resp_body

    body = turn_body(ctx, run, "turn-once", "The settled visible reply")
    published = post_as(run["run_token"], run_path(run, "room-messages"), body)
    assert published.status == 200, published.resp_body
    seq = json_body(published)["seq"]
    assert message_seq(run["run_id"]) == [seq]

    same = post_as(ctx.token, run_path(run, "turns"), attrs)
    assert_error(same, 409, "turn_closed")

    different =
      post_as(ctx.token, run_path(run, "turns"), Map.put(attrs, "steer_mode", "native_mid_turn"))

    assert_error(different, 409, "turn_closed")
    assert run_state(run["run_id"]).active_turn == nil
    assert message_seq(run["run_id"]) == [seq]

    assert %{status: "closed", closed_reason: "published", publish_receipt: receipt} =
             turn_receipt_row(run["run_id"], "turn-once")

    assert is_map(receipt)
    assert one_accounted_turn_start(run["run_id"], "turn-once")

    next = post_as(run["run_token"], run_path(run, "turns"), Map.put(attrs, "turn_id", "turn-next"))
    assert next.status == 200, next.resp_body
    assert %{"replayed" => false, "turn_id" => "turn-next"} = json_body(next)
    assert run_state(run["run_id"]).active_turn == "turn-next"
    assert %{status: "closed"} = turn_receipt_row(run["run_id"], "turn-once")
  end

  test "Hold first acceptance and exact replay are immutable while a different body conflicts", ctx do
    run = bind_and_admit_writer(ctx, "held-turn")
    start_turn(ctx, run, "turn-held")
    {:ok, human} = Messages.post_message(ctx.room, ctx.owner, %{body: "newer input", client_msg_id: "hold-newer"})

    body = turn_body(ctx, run, "turn-held", "A stale draft computed earlier")
    rejected = post_as(run["run_token"], run_path(run, "room-messages"), body)
    assert_error(rejected, 409, "stale_room_seq")
    assert json_body(rejected)["context"]["current_room_seq"] == human.seq
    assert message_seq(run["run_id"]) == []

    held = post_as(run["run_token"], run_path(run, "room-held-drafts"), body)
    assert held.status == 200, held.resp_body
    held_receipt = json_body(held)
    held_seq = held_receipt["seq"]

    assert %{"state" => "reconciling", "seq" => ^held_seq} = held_receipt
    assert held_receipt["event"]["kind"] == "held_draft"
    assert held_seq > human.seq
    assert event_sequences(run["run_id"], "held_draft") == [held_seq]
    assert reconcile_requests(ctx.room) == 1
    assert run_state(run["run_id"]).active_turn == nil
    assert %{status: "closed", closed_reason: "held"} = turn_receipt_row(run["run_id"], "turn-held")

    :ok = Notify.subscribe(ctx.room)
    replay = post_as(ctx.token, run_path(run, "room-held-drafts"), body)
    assert replay.status == 200, replay.resp_body

    assert %{
             "replayed" => true,
             "seq" => ^held_seq,
             "state" => "reconciling",
             "event" => nil
           } = json_body(replay)

    room_topic = "workroom:events:" <> ctx.room
    refute_receive %Broadcast{topic: ^room_topic}, 50
    assert event_sequences(run["run_id"], "held_draft") == [held_seq]
    assert reconcile_requests(ctx.room) == 1

    conflict =
      post_as(ctx.token, run_path(run, "room-held-drafts"), Map.put(body, "body", "different held body"))

    assert_error(conflict, 409, "idempotency_conflict")
    assert event_sequences(run["run_id"], "held_draft") == [held_seq]
    assert reconcile_requests(ctx.room) == 1
  end

  test "terminal settlement closes an open turn receipt", ctx do
    run = bind_and_admit_writer(ctx, "terminal-turn")
    attrs = start_turn(ctx, run, "turn-terminal")

    body =
      Map.merge(fence(run), %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "transition_id" => "terminal-close-turn",
        "state" => "succeeded"
      })

    settled = put_as(ctx.token, run_path(run, "terminal/terminal-close-turn"), body)
    assert settled.status == 200, settled.resp_body
    assert %{status: "closed", closed_reason: "terminal"} = turn_receipt_row(run["run_id"], "turn-terminal")
    assert run_state(run["run_id"]).active_turn == nil
    assert_error(post_as(ctx.token, run_path(run, "turns"), attrs), 409, "turn_closed")
  end

  test "expiry closes an open turn receipt", ctx do
    run = admit_readonly(ctx, "expire-turn")
    attrs = start_turn(ctx, run, "turn-expire")
    {:ok, expiry, 0} = DateTime.from_iso8601(run["lease_expires_at"])
    Clock.put_test_time(DateTime.shift(expiry, second: 481))

    assert Runs.expire_overdue_runs() == 1
    assert %{status: "closed", closed_reason: "expired"} = turn_receipt_row(run["run_id"], "turn-expire")
    assert run_state(run["run_id"]).active_turn == nil
    assert_error(post_as(ctx.token, run_path(run, "turns"), attrs), 409, "turn_closed")
  end

  test "forfeit closes an open turn receipt without fabricating a stop", ctx do
    run = bind_and_admit_writer(ctx, "forfeit-turn")
    start_turn(ctx, run, "turn-forfeit")

    assert :ok = Accounts.revoke_instance(ctx.daemon, ctx.owner_id)
    assert %{status: "closed", closed_reason: "forfeited"} = turn_receipt_row(run["run_id"], "turn-forfeit")
    assert run_state(run["run_id"]).active_turn == nil
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run["run_id"], :binary_id)))
  end

  test "switch-source Stop closes an open turn receipt", ctx do
    run = bind_and_admit_writer(ctx, "switch-turn")
    start_turn(ctx, run, "turn-switch")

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

    proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "linux_process_group",
      "claim_id" => run["claim_id"],
      "generation" => run["generation"],
      "runtime_epoch" => run["runtime_epoch"],
      "owner_session_id" => run["owner_session_id"],
      # ---------------------------------------------------------------------------
      # Helpers
      # ---------------------------------------------------------------------------
      "launch_id" => run["launch_id"],
      "receipt_id" => run["receipt_id"]
    }

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => run["worktree_id"],
      "from_run_id" => run["run_id"],
      "stop_proof" => proof,
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    stopped = put_as(ctx.token, "/api/v2/receipts/stop-proof/#{switch_id}", stop_body)
    assert stopped.status == 200, stopped.resp_body
    assert %{status: "closed", closed_reason: "switched"} = turn_receipt_row(run["run_id"], "turn-switch")
    assert run_state(run["run_id"]).active_turn == nil
    assert_error(post_as(ctx.token, run_path(run, "turns"), turn_start_attrs(run, "turn-switch")), 409, "turn_closed")
  end

  test "redaction scrubs stored Publish receipt events and replay never returns the body", ctx do
    secret = "redact-me-0049a-secret-body"

    run = bind_and_admit_writer(ctx, "redact-publish")
    start_turn(ctx, run, "turn-redact-publish")
    body = turn_body(ctx, run, "turn-redact-publish", secret)

    published = post_as(run["run_token"], run_path(run, "room-messages"), body)
    assert published.status == 200, published.resp_body
    seq = json_body(published)["seq"]

    assert {:ok, _} = Redaction.redact(ctx.room, ctx.owner, seq, "secret", "redact-turn-publish")

    publish_receipt = turn_receipt_row(run["run_id"], "turn-redact-publish").publish_receipt
    assert publish_receipt["event"] == nil
    refute String.contains?(Jason.encode!(publish_receipt), secret)

    replay = post_as(ctx.token, run_path(run, "room-messages"), body)
    assert replay.status == 200, replay.resp_body
    assert json_body(replay)["event"] == nil
    refute String.contains?(replay.resp_body, secret)
  end

  test "redaction scrubs stored Hold receipt events", ctx do
    secret = "redact-me-0049a-hold-secret"
    held_run = bind_and_admit_writer(ctx, "redact-hold")
    start_turn(ctx, held_run, "turn-redact-hold")
    {:ok, _human} = Messages.post_message(ctx.room, ctx.owner, %{body: "newer", client_msg_id: "redact-hold-newer"})
    held_body = turn_body(ctx, held_run, "turn-redact-hold", secret)
    assert_error(post_as(held_run["run_token"], run_path(held_run, "room-messages"), held_body), 409, "stale_room_seq")

    held = post_as(held_run["run_token"], run_path(held_run, "room-held-drafts"), held_body)
    assert held.status == 200, held.resp_body
    held_seq = json_body(held)["seq"]
    assert {:ok, _} = Redaction.redact(ctx.room, ctx.owner, held_seq, "secret", "redact-turn-hold")

    hold_receipt = turn_receipt_row(held_run["run_id"], "turn-redact-hold").hold_receipt
    assert hold_receipt["event"] == nil
    refute String.contains?(Jason.encode!(hold_receipt), secret)

    hold_replay = post_as(ctx.token, run_path(held_run, "room-held-drafts"), held_body)
    assert hold_replay.status == 200, hold_replay.resp_body
    assert json_body(hold_replay)["seq"] == held_seq
    refute String.contains?(hold_replay.resp_body, secret)
  end

  test "legacy closed turn without a receipt row still refuses Start with turn_closed", ctx do
    run = bind_and_admit_writer(ctx, "legacy-closed")
    attrs = turn_start_attrs(run, "turn-legacy")
    start_turn(ctx, run, "turn-legacy")

    body = turn_body(ctx, run, "turn-legacy", "closed before migration")
    published = post_as(run["run_token"], run_path(run, "room-messages"), body)
    assert published.status == 200, published.resp_body

    Repo.delete_all(
      from(t in "turn_receipts",
        where: t.run_id == type(^run["run_id"], :binary_id) and t.turn_id == "turn-legacy"
      )
    )

    assert_error(post_as(ctx.token, run_path(run, "turns"), attrs), 409, "turn_closed")
    assert run_state(run["run_id"]).active_turn == nil
  end

  defp bind_and_admit_writer(ctx, client_msg_id) do
    local_id = Base.encode16(:crypto.strong_rand_bytes(32), case: :lower)
    base = "/api/v2/instances/#{ctx.daemon}"

    registered =
      put_as(ctx.token, "#{base}/worktrees/#{local_id}", %{
        "schema_version" => "symmetry.v2.worktree_registration",
        "instance_id" => ctx.daemon,
        "worktree_id" => local_id,
        "git_dir_fs_id" => "git-dir-#{client_msg_id}",
        "toplevel_fs_id" => "checkout-#{client_msg_id}",
        "toplevel" => "/workspace/#{client_msg_id}",
        "git_dir" => "/workspace/#{client_msg_id}/.git"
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

    assert {:ok, %{seq: seq}} =
             Messages.post_message(ctx.room, ctx.owner, %{
               body: "@codex #{client_msg_id}",
               client_msg_id: client_msg_id
             })

    request = request_at(ctx.room, seq)
    run = accepted_admit(ctx, %{"request_id" => request.id})
    assert run["access_mode"] == "writer"
    assert run["worktree_id"] == worktree_id
    run
  end

  defp admit_readonly(ctx, client_msg_id) do
    assert {:ok, %{seq: seq}} =
             Messages.post_message(ctx.room, ctx.owner, %{
               body: "@codex #{client_msg_id}",
               client_msg_id: client_msg_id,
               readonly_targets: ["codex"]
             })

    request = request_at(ctx.room, seq)
    run = accepted_admit(ctx, %{"request_id" => request.id})
    assert run["access_mode"] == "readonly"
    run
  end

  defp accepted_admit(ctx, attrs) do
    response = post_as(ctx.token, "/api/v2/workrooms/#{ctx.room}/admit", attrs)
    assert response.status == 200, response.resp_body
    json_body(response)
  end

  defp start_turn(_ctx, run, turn_id) do
    attrs = turn_start_attrs(run, turn_id)
    response = post_as(run["run_token"], run_path(run, "turns"), attrs)
    assert response.status == 200, response.resp_body
    assert %{"replayed" => false, "turn_id" => ^turn_id} = json_body(response)
    attrs
  end

  defp turn_start_attrs(run, turn_id) do
    Map.merge(fence(run), %{
      "turn_id" => turn_id,
      "steer_mode" => "unsupported",
      "seed_room_seq" => run["seed_room_seq"],
      "redaction_version" => run["redaction_version"]
    })
  end

  defp turn_body(ctx, run, turn_id, body) do
    Map.merge(fence(run), %{
      "workroom_id" => ctx.room,
      "turn_id" => turn_id,
      "body" => body
    })
  end

  defp fence(run), do: Map.take(run, ~w(claim_id generation runtime_epoch))
  defp run_path(run, suffix), do: "/api/v2/runs/#{run["run_id"]}/#{suffix}"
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
          observed: r.observed_room_seq
        }
      )
    )
  end

  defp turn_receipt_row(run_id, turn_id) do
    Repo.one!(
      from(t in "turn_receipts",
        where: t.run_id == type(^run_id, :binary_id) and t.turn_id == ^turn_id,
        select: %{
          status: t.status,
          closed_reason: t.closed_reason,
          publish_receipt: t.publish_receipt,
          hold_receipt: t.hold_receipt
        }
      )
    )
  end

  defp room_snapshot(room_id) do
    Repo.one!(
      from(w in "workrooms",
        where: w.id == type(^room_id, :binary_id),
        select: %{state_version: w.state_version, updated_at: w.updated_at, agent_hops_remaining: w.agent_hops_remaining}
      )
    )
  end

  defp room_hops(room_id), do: room_snapshot(room_id).agent_hops_remaining

  defp count_runs(room_id) do
    Repo.aggregate(
      from(r in "runs",
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where: e.workroom_id == type(^room_id, :binary_id)
      ),
      :count
    )
  end

  defp count_turn_receipts(run_id) do
    Repo.aggregate(from(t in "turn_receipts", where: t.run_id == type(^run_id, :binary_id)), :count)
  end

  defp one_accounted_turn_start(run_id, turn_id) do
    Repo.one!(
      from(t in "turn_receipts",
        where: t.run_id == type(^run_id, :binary_id) and t.turn_id == ^turn_id and t.status == "closed",
        select: count(t.turn_id)
      )
    ) == 1
  end

  defp message_seq(run_id) do
    Repo.all(
      from(e in "room_events",
        where: e.source_run_id == type(^run_id, :binary_id) and e.kind == "message",
        order_by: [asc: e.seq],
        select: e.seq
      )
    )
  end

  defp event_sequences(run_id, kind) do
    Repo.all(
      from(e in "room_events",
        where: e.source_run_id == type(^run_id, :binary_id) and e.kind == ^kind,
        order_by: [asc: e.seq],
        select: e.seq
      )
    )
  end

  defp wake_requests(room_id, seq, target) do
    Repo.aggregate(
      from(e in "execution_requests",
        where:
          e.workroom_id == type(^room_id, :binary_id) and e.cause_event_seq == ^seq and
            e.target_agent_profile == ^target and e.disposition == "wake"
      ),
      :count
    )
  end

  defp reconcile_requests(room_id) do
    Repo.aggregate(
      from(e in "execution_requests",
        where: e.workroom_id == type(^room_id, :binary_id) and e.kind == "reconcile_draft"
      ),
      :count
    )
  end
end
