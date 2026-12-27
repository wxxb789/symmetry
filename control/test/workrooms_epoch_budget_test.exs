defmodule SymmetryControl.Workrooms.EpochBudgetTest do
  @moduledoc """
  Goal 0034b: executable epoch budgeting and the I2 termination bound.

  Cases drive the production `Workrooms.Messages`, `Workrooms.Steering`,
  `Workrooms.Admission`, `Workrooms.Command`, and `Workrooms.Threads` seams against a
  real PostgreSQL transaction boundary and assert persisted credits, request counts,
  and dispositions rather than diagnostic text.
  """

  use SymmetryControl.DataCase, async: false
  use ExUnitProperties

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Threads
  alias SymmetryControl.Worktrees.WriterLock

  @max_reconcile_attempts 2
  @max_physical_attempts 2
  @pool ~w(codex claude_code pi)
  @local_worktree_id String.duplicate("a", 64)

  setup do
    user = user()
    project = project()
    {instance, _token} = instance(user)
    worktree_id = worktree(instance, %{local_worktree_id: @local_worktree_id})

    %{
      user: user,
      project: project,
      instance: instance,
      worktree_id: worktree_id,
      credential: user_credential(user)
    }
  end

  test "human and zero-hop automation epochs assign dispositions and credits", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 2})

    assert {:ok, human} = human_post(room, ctx.credential, "please start", "epoch-human")
    assert human.epoch_id == 1
    assert human.dispositions == %{"codex" => "wake"}
    assert room_row(room).epoch_kind == "human"
    assert room_row(room).agent_hops_remaining == 2

    assert {:ok, automation} =
             Messages.post_system_message(room, %{body: "@codex webhook", client_msg_id: "epoch-automation"})

    assert automation.epoch_id == 2
    assert automation.dispositions == %{}
    assert room_row(room).epoch_kind == "automation"
    assert room_row(room).agent_hops_remaining == 0

    # The automation epoch never spawns a request, and the earlier human wake stays intact.
    assert room |> request_rows(human.seq) |> length() == 1
    assert request_rows(room, automation.seq) == []

    assert {:ok, second_human} = human_post(room, ctx.credential, "work resumes", "epoch-human-2")
    assert second_human.epoch_id == 3
    assert room_row(room).epoch_kind == "human"
    assert room_row(room).agent_hops_remaining == 2
  end

  test "thread posts target only explicit mentions while main-room posts use the default profile", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 2})
    assert {:ok, root} = human_post(room, ctx.credential, "root", "thread-root")
    assert root.dispositions == %{"codex" => "wake"}

    assert {:ok, thread} = Threads.open_thread(room, ctx.credential, %{root_event_seq: root.seq})
    thread_id = thread["thread_id"]

    requests_before = total_requests(room)

    assert {:ok, unmentioned} =
             Messages.post_message(room, ctx.credential, %{
               body: "follower note without a target",
               client_msg_id: "thread-quiet",
               thread_id: thread_id
             })

    assert unmentioned.dispositions == %{}
    assert total_requests(room) == requests_before

    assert {:ok, mentioned} =
             Messages.post_message(room, ctx.credential, %{
               body: "@claude_code please review",
               client_msg_id: "thread-explicit",
               thread_id: thread_id
             })

    assert mentioned.dispositions == %{"claude_code" => "wake"}
    assert [row] = request_rows(room, mentioned.seq)
    assert row.target == "claude_code"
    assert row.disposition == "wake"

    # A main-room post with no mention keeps the default profile fallback.
    assert {:ok, main_room} = human_post(room, ctx.credential, "plain follow-up", "main-default")
    assert main_room.dispositions == %{"codex" => "wake"}

    assert {:ok, discuss} = human_post(room, ctx.credential, "[discuss] no dispatch", "main-discuss")
    assert discuss.dispositions == %{}
    assert request_rows(room, discuss.seq) == []
  end

  test "the initial addressed target runs on a zero hop budget and later mentions spend nothing", ctx do
    room = writer_room(ctx, 0)

    assert {:ok, posted} = human_post(room, ctx.credential, "@codex take it", "zero-hop")
    assert posted.dispositions == %{"codex" => "wake"}
    assert room_row(room).agent_hops_remaining == 0

    [request] = request_rows(room, posted.seq)
    assert request.disposition == "wake"

    {credential, admitted} = admit_and_start(room, ctx.instance, ctx.user, request.id, "zero-turn")
    assert admitted["access_mode"] == "writer"

    assert {:ok, reply} =
             publish(room, admitted, credential, "zero-turn", "done @claude_code")

    assert reply.agent_hops_remaining == 0
    assert request_rows(room, reply.event["seq"]) == []
    assert reply.notice["payload"]["notice"] == "agent_hop_budget_exhausted"
    assert reply.notice["payload"]["skipped_targets"] == ["claude_code"]
  end

  test "multi-target posts settle wake XOR steer per initial target", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 2})
    codex_run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    start_turn(codex_run)
    claude_run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "claude_code"})
    start_turn(claude_run)

    assert {:ok, receipt} =
             human_post(room, ctx.credential, "@codex @claude_code @pi move", "multi-target")

    assert receipt.dispositions == %{
             "claude_code" => "steer",
             "codex" => "steer",
             "pi" => "wake"
           }

    rows = request_rows(room, receipt.seq)
    assert length(rows) == 3

    for {target, disposition} <- receipt.dispositions do
      assert [row] = Enum.filter(rows, &(&1.target == target))
      assert row.disposition == disposition
    end

    assert [wake] = Enum.filter(rows, &(&1.disposition == "wake"))
    assert wake.target == "pi"
    assert wake.state == "pending"

    steer_commands =
      Repo.all(
        from(c in "run_commands",
          where: c.covered_room_seq == ^receipt.seq and c.kind == "steer",
          select: %{run_id: c.run_id, target_turn_id: c.target_turn_id}
        )
      )

    assert length(steer_commands) == 2

    # I2: the initial target set is charged no hop credit.
    assert room_row(room).agent_hops_remaining == 2
  end

  test "a same-epoch reply debits one credit per distinct mentioned target", ctx do
    room = writer_room(ctx, 2)

    assert {:ok, posted} = human_post(room, ctx.credential, "@codex begin", "same-epoch")
    [request] = request_rows(room, posted.seq)
    {credential, admitted} = admit_and_start(room, ctx.instance, ctx.user, request.id, "same-turn")
    run_epoch = run_row(admitted["run_id"]).epoch_id
    assert run_epoch == posted.epoch_id

    assert {:ok, reply} = publish(room, admitted, credential, "same-turn", "@claude_code @pi next")
    assert reply.agent_hops_remaining == 0
    assert room_row(room).agent_hops_remaining == 0

    wake_targets =
      room
      |> request_rows(reply.event["seq"])
      |> Enum.map(& &1.target)
      |> Enum.sort()

    assert wake_targets == ["claude_code", "pi"]
    assert Enum.all?(request_rows(room, reply.event["seq"]), &(&1.disposition == "wake"))
  end

  test "must-fail: an exhausted budget schedules no extra hop and never debits below zero", ctx do
    room = writer_room(ctx, 1)

    assert {:ok, posted} = human_post(room, ctx.credential, "@codex begin", "exhaust-1")
    [request] = request_rows(room, posted.seq)
    {codex_credential, codex_run} = admit_and_start(room, ctx.instance, ctx.user, request.id, "exhaust-codex")

    assert {:ok, first} = publish(room, codex_run, codex_credential, "exhaust-codex", "@claude_code @pi work")
    assert first.agent_hops_remaining == 0
    assert room_row(room).agent_hops_remaining == 0
    assert first.notice["payload"]["skipped_targets"] == ["pi"]

    [claude_request] =
      Enum.filter(request_rows(room, first.event["seq"]), &(&1.target == "claude_code"))

    finish_run!(ctx.instance, codex_run, codex_credential)

    {claude_credential, claude_run} =
      admit_and_start(room, ctx.instance, ctx.user, claude_request.id, "exhaust-claude")

    assert {:ok, second} = publish(room, claude_run, claude_credential, "exhaust-claude", "@pi again")
    assert second.agent_hops_remaining == 0
    assert room_row(room).agent_hops_remaining == 0

    # No runnable request is minted for the refused hop, only the exhaustion notice.
    assert request_rows(room, second.event["seq"]) == []
    assert second.notice["payload"]["notice"] == "agent_hop_budget_exhausted"
    assert second.notice["payload"]["skipped_targets"] == ["pi"]

    assert {:error, :no_runnable_request} =
             admit(room, ctx.instance)
  end

  test "must-fail: an old-epoch reply never debits a newer epoch's credit", ctx do
    room = writer_room(ctx, 3)

    assert {:ok, first_post} = human_post(room, ctx.credential, "@codex begin", "overlap-1")
    [request] = request_rows(room, first_post.seq)

    {credential, admitted} = admit_and_start(room, ctx.instance, ctx.user, request.id, "overlap-turn")

    assert {:ok, second_post} =
             human_post(room, ctx.credential, "@codex @claude_code step two", "overlap-2")

    assert second_post.epoch_id == first_post.epoch_id + 1
    assert room_row(room).agent_hops_remaining == 3
    steer = Enum.find(request_rows(room, second_post.seq), &(&1.disposition == "steer"))
    assert steer.target == "codex"

    [command] = commands(admitted["run_id"])

    assert {:ok, applied} =
             Steering.ack_applied(admitted["run_id"], command.id, credential, %{
               claim_id: admitted["claim_id"],
               turn_id: "overlap-turn",
               covered_room_seq: command.covered_room_seq
             })

    assert applied.advanced

    assert {:ok, reply} = publish(room, admitted, credential, "overlap-turn", "@pi late reply")
    assert reply.event["seq"] == second_post.seq + 1
    # The reply belongs to the superseded epoch, so the newer credits are untouched.
    assert run_row(admitted["run_id"]).epoch_id == first_post.epoch_id
    assert reply.agent_hops_remaining == 3
    assert room_row(room).agent_hops_remaining == 3
    assert request_rows(room, reply.event["seq"]) == []
    assert reply.notice == nil
  end

  test "chained stale reconciliation stays inside the I2 logical-turn factor", ctx do
    room = writer_room(ctx, 1)

    assert {:ok, posted} = human_post(room, ctx.credential, "@codex begin", "i2-chain-1")
    epoch = posted.epoch_id
    [request] = request_rows(room, posted.seq)
    assert request.epoch_id == epoch

    {credential, admitted} = admit_and_start(room, ctx.instance, ctx.user, request.id, "i2-turn-1")

    {chain, _last} =
      Enum.reduce(1..3, {[], {credential, admitted}}, fn attempt, {chain, {credential, admitted}} ->
        assert {:ok, interleaved} =
                 human_post(room, ctx.credential, "moved #{attempt}", "i2-chain-move-#{attempt}")

        assert interleaved.epoch_id > epoch

        assert {:ok, held} =
                 hold(room, admitted, credential, "i2-turn-#{attempt}", "stale draft #{attempt}")

        assert held.event["kind"] == "held_draft"

        next =
          case held.reconcile_request_id do
            nil -> nil
            request_id -> admit_and_start(room, ctx.instance, ctx.user, request_id, "i2-turn-#{attempt + 1}")
          end

        {[held | chain], next || {credential, admitted}}
      end)

    assert Enum.map(Enum.reverse(chain), & &1.state) == ["reconciling", "reconciling", "held_for_human"]

    # The reconcile requests inherit the original epoch, so they count against its bound.
    requests =
      Repo.all(
        from(e in "execution_requests",
          where: e.workroom_id == type(^room, :binary_id),
          select: %{id: e.id, epoch_id: e.epoch_id, kind: e.kind, access_mode: e.access_mode}
        )
      )

    epoch_requests = Enum.filter(requests, &(&1.epoch_id == epoch))
    assert length(epoch_requests) == 1 + @max_reconcile_attempts

    reconciles = Enum.filter(epoch_requests, &(&1.kind == "reconcile_draft"))
    assert length(reconciles) == @max_reconcile_attempts
    assert Enum.all?(reconciles, &(&1.access_mode == "readonly"))

    logical_turns = length(epoch_requests)
    initial_targets = map_size(posted.dispositions)
    assert logical_turns <= (initial_targets + 1) * (1 + @max_reconcile_attempts)

    physical_runs =
      Repo.aggregate(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          where: e.workroom_id == type(^room, :binary_id) and e.epoch_id == ^epoch
        ),
        :count
      )

    assert physical_runs == logical_turns
    assert physical_runs <= logical_turns * @max_physical_attempts
    assert room_row(room).agent_hops_remaining >= 0
  end

  test "the physical attempt guard admits two runs and refuses the third", ctx do
    room = writer_room(ctx, 1)

    assert {:ok, posted} = human_post(room, ctx.credential, "@codex retry", "retry-1")
    [request] = request_rows(room, posted.seq)

    # Control has no producer that returns a running request to `pending` (only
    # `Admission.admit_next/3` writes `runs`, and it marks the request running in the same
    # transaction), so the retry admission is driven by an explicit test-only requeue.
    # The terminal reports below are the production daemon path.
    for generation <- [1, 2] do
      {:ok, admitted} = admit(room, ctx.instance, request.id)
      assert run_row(admitted["run_id"]).generation == generation
      credential = admitted_credential(admitted, ctx.instance, ctx.user)
      end_run!(admitted, credential, "failed", prelaunch_transition_id(admitted["run_id"]))

      assert {:ok, %{released: true}} =
               WriterLock.no_launch_stop!(ctx.worktree_id, instance_credential(ctx.instance), %{
                 "schema_version" => "symmetry.v2.no_launch_stop",
                 "run_id" => admitted["run_id"],
                 "claim_id" => admitted["claim_id"],
                 "local_worktree_id" => @local_worktree_id
               })

      requeue_request!(request.id)
    end

    assert {:error, :physical_attempts_exhausted} =
             admit(room, ctx.instance, request.id)

    runs = runs_for(request.id)
    assert Enum.map(runs, & &1.generation) == [1, 2]
    assert length(runs) == @max_physical_attempts

    logical_turns = length(requests_for_room(room))
    assert length(runs) <= logical_turns * @max_physical_attempts
  end

  @tag timeout: 240_000
  test "generated epoch interleavings preserve the I2 termination bound", ctx do
    check all(
            max_hops <- integer(0..3),
            choices <- list_of(integer(0..999), min_length: 4, max_length: 10),
            max_runs: 12
          ) do
      room = writer_room(ctx, max_hops)
      world = %{room: room, instance: ctx.instance, user: ctx.user, credential: ctx.credential}

      # Seed one human epoch so the generated tail always has requests to account for.
      {:ok, seed} = human_post(room, ctx.credential, "@codex seed epoch", "prop-seed")

      # Bootstrap one reconciliation so the generated tail always exercises the
      # (1 + max_reconcile_attempts) factor instead of leaving it inert.
      state =
        %{epochs: %{seed.epoch_id => map_size(seed.dispositions)}, counter: 0}
        |> bootstrap_reconcile!(world)
        |> then(fn state -> Enum.reduce(choices, state, fn choice, state -> step(choice, state, world) end) end)

      assert_epoch_bound(state, world, max_hops)
    end
  end

  @tag timeout: 240_000
  test "generated active-target sets keep one wake XOR steer disposition per initial target", ctx do
    check all(
            active <- list_of(member_of([0, 1, 2]), max_length: 2, uniq: true),
            mentions <- list_of(member_of([0, 1, 2]), max_length: 3, uniq: true),
            max_hops <- integer(0..3),
            max_runs: 40
          ) do
      room = workroom(ctx.project, %{max_agent_hops: max_hops})
      active_targets = active |> Enum.map(&Enum.at(@pool, &1)) |> Enum.uniq()
      mentioned_targets = mentions |> Enum.map(&Enum.at(@pool, &1)) |> Enum.uniq()

      Enum.each(active_targets, fn target ->
        active_run = run(ctx.instance, ctx.user, room, %{target_agent_profile: target})
        start_turn(active_run)
      end)

      body =
        case mentioned_targets do
          [] -> "no explicit target here"
          targets -> Enum.map_join(targets, " ", &"@#{&1}")
        end

      assert {:ok, receipt} =
               human_post(room, ctx.credential, body, "xor-#{System.unique_integer([:positive])}")

      expected_targets =
        if mentioned_targets == [] do
          ["codex"]
        else
          Enum.sort(mentioned_targets)
        end

      assert receipt.dispositions |> Map.keys() |> Enum.sort() == expected_targets

      rows = request_rows(room, receipt.seq)
      assert length(rows) == length(expected_targets)

      Enum.each(expected_targets, fn target ->
        assert [row] = Enum.filter(rows, &(&1.target == target))

        expected_disposition = if target in active_targets, do: "steer", else: "wake"
        assert row.disposition == expected_disposition

        case expected_disposition do
          "steer" ->
            refute Enum.any?(rows, &(&1.target == target and &1.disposition == "wake"))
            assert command_count(room) >= 1

          "wake" ->
            assert row.state == "pending"
            assert row.access_mode in ["writer", "readonly"]
        end
      end)

      assert room_row(room).agent_hops_remaining == max_hops
    end
  end

  # ---------------------------------------------------------------------------
  # Property driver
  # ---------------------------------------------------------------------------

  defp step(choice, state, world) do
    operations =
      [:human_post, :automation_post, :run_next] ++
        if(pending_wake_request(world.room), do: [:run_next], else: [])

    case Enum.at(operations, rem(choice, length(operations))) do
      :human_post -> human_post_step(state, world)
      :automation_post -> automation_post_step(state, world)
      :run_next -> run_next_step(state, world)
    end
  end

  defp bootstrap_reconcile!(state, world) do
    request = pending_wake_request(world.room)
    {credential, admitted} = admit_and_start(world.room, world.instance, world.user, request.id, "prop-boot")

    {:ok, interleaved} =
      human_post(world.room, world.credential, "@codex bootstrap", "prop-boot-interleave")

    assert {:ok, held} = hold(world.room, admitted, credential, "prop-boot", "bootstrap stale draft")
    assert held.event["kind"] == "held_draft"
    assert is_binary(held.reconcile_request_id)
    finish_run!(world.instance, admitted, credential)

    %{
      state
      | epochs: Map.put(state.epochs, interleaved.epoch_id, map_size(interleaved.dispositions)),
        counter: state.counter + 1
    }
  end

  defp human_post_step(state, world) do
    body =
      case rem(state.counter, 3) do
        0 -> "plain epoch start"
        1 -> "@codex and @claude_code continue"
        _ -> "@pi continue alone"
      end

    case human_post(world.room, world.credential, body, "prop-#{state.counter}") do
      {:ok, receipt} ->
        %{
          state
          | epochs: Map.put(state.epochs, receipt.epoch_id, map_size(receipt.dispositions)),
            counter: state.counter + 1
        }

      {:error, _reason} ->
        %{state | counter: state.counter + 1}
    end
  end

  defp automation_post_step(state, world) do
    case Messages.post_system_message(world.room, %{
           body: "@codex automation #{state.counter}",
           client_msg_id: "prop-auto-#{state.counter}"
         }) do
      {:ok, receipt} ->
        %{
          state
          | epochs: Map.put(state.epochs, receipt.epoch_id, 0),
            counter: state.counter + 1
        }

      {:error, _reason} ->
        %{state | counter: state.counter + 1}
    end
  end

  defp run_next_step(state, world) do
    case pending_wake_request(world.room) do
      nil ->
        %{state | counter: state.counter + 1}

      request ->
        turn_id = "prop-turn-#{state.counter}"

        {credential, admitted} = admit_and_start(world.room, world.instance, world.user, request.id, turn_id)

        state =
          if rem(state.counter, 3) == 0 do
            # Interleave one human post so the turn goes stale and chains a bounded reconcile.
            {:ok, interleaved} =
              human_post(world.room, world.credential, "@codex interleave #{state.counter}", "prop-int-#{state.counter}")

            assert {:ok, held} =
                     hold(world.room, admitted, credential, turn_id, "stale draft #{state.counter}")

            assert held.event["kind"] == "held_draft"
            %{state | epochs: Map.put(state.epochs, interleaved.epoch_id, map_size(interleaved.dispositions))}
          else
            body = if rem(state.counter, 2) == 0, do: "@claude_code follow on", else: "plain reply"
            assert {:ok, _receipt} = publish(world.room, admitted, credential, turn_id, body)
            state
          end

        finish_run!(world.instance, admitted, credential)
        %{state | counter: state.counter + 1}
    end
  end

  defp assert_epoch_bound(state, world, max_hops) do
    room = world.room

    requests =
      Repo.all(
        from(e in "execution_requests",
          where: e.workroom_id == type(^room, :binary_id),
          select: %{id: e.id, epoch_id: e.epoch_id, kind: e.kind}
        )
      )

    assert requests != [], "the generated sequence must mint at least one request"
    assert Enum.any?(requests, &(&1.kind == "reconcile_draft")), "the generated sequence must reach reconciliation"

    Enum.each(requests, fn request ->
      assert Map.has_key?(state.epochs, request.epoch_id),
             "request #{request.id} belongs to unrecorded epoch #{request.epoch_id}"
    end)

    Enum.each(state.epochs, fn {epoch, initial_targets} ->
      epoch_requests = Enum.filter(requests, &(&1.epoch_id == epoch))
      logical_turns = length(epoch_requests)

      assert logical_turns <= (initial_targets + max_hops) * (1 + @max_reconcile_attempts)

      physical_runs =
        Repo.aggregate(
          from(r in "runs",
            join: e in "execution_requests",
            on: e.id == r.execution_request_id,
            where: e.workroom_id == type(^room, :binary_id) and e.epoch_id == ^epoch
          ),
          :count
        )

      assert physical_runs <= logical_turns * @max_physical_attempts

      # Control has no producer that requeues a running request, so every logical turn
      # owns at most one run; the tighter measured bound still proves the factor holds.
      assert physical_runs <= logical_turns
    end)

    credit = room_row(room).agent_hops_remaining
    assert credit >= 0
    assert credit <= max_hops
  end

  # ---------------------------------------------------------------------------
  # Production calls
  # ---------------------------------------------------------------------------

  defp human_post(room, credential, body, client_msg_id) do
    Messages.post_message(room, credential, %{body: body, client_msg_id: client_msg_id})
  end

  defp writer_room(ctx, max_hops) do
    task_id = task(ctx.project, ctx.user, %{host_instance_id: ctx.instance.id, worktree_id: ctx.worktree_id})
    workroom(ctx.project, %{task_id: task_id, max_agent_hops: max_hops})
  end

  defp admit(room, instance, request_id \\ nil) do
    Admission.admit_next(room, instance_credential(instance), %{
      claim_id: Ecto.UUID.generate(),
      local_worktree_id: @local_worktree_id,
      request_id: request_id
    })
  end

  defp admit_and_start(room, instance, user, request_id, turn_id) do
    {:ok, admitted} = admit(room, instance, request_id)

    credential = admitted_credential(admitted, instance, user)

    {:ok, _receipt} =
      Steering.start_turn(admitted["run_id"], credential, %{
        turn_id: turn_id,
        steer_mode: "native_mid_turn",
        seed_room_seq: admitted["seed_room_seq"],
        redaction_version: admitted["redaction_version"],
        claim_id: admitted["claim_id"]
      })

    {credential, admitted}
  end

  defp admitted_credential(admitted, instance, user) do
    %Credential{
      kind: :run_token,
      id: admitted["run_id"],
      instance_id: instance.id,
      user_id: user.id,
      raw_token: admitted["run_token"]
    }
  end

  defp publish(room, admitted, credential, turn_id, body) do
    Messages.publish_reply(room, admitted["run_id"], credential, %{
      claim_id: admitted["claim_id"],
      turn_id: turn_id,
      body: body
    })
  end

  defp hold(room, admitted, credential, turn_id, body) do
    Messages.hold_stale_reply(room, admitted["run_id"], credential, %{
      claim_id: admitted["claim_id"],
      turn_id: turn_id,
      body: body
    })
  end

  defp finish_run!(instance, admitted, credential) do
    end_run!(admitted, credential, "stopped")

    if admitted["access_mode"] == "writer" do
      assert {:ok, %{released: true}} =
               WriterLock.release!(
                 admitted["worktree_id"],
                 instance_credential(instance),
                 release_attrs(admitted, admitted["local_worktree_id"])
               )
    end
  end

  defp prelaunch_transition_id(run_id) do
    "prelaunch-" <> (:sha256 |> :crypto.hash(run_id) |> Base.encode16(case: :lower) |> binary_part(0, 32))
  end

  defp end_run!(admitted, credential, state, transition_id \\ nil) do
    run_id = admitted["run_id"]
    transition_id = transition_id || "end-" <> run_id

    attrs = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "claim_id" => admitted["claim_id"],
      "transition_id" => transition_id,
      "state" => state
    }

    assert {:ok, {:accepted, _receipt}} = Runs.settle_terminal(run_id, transition_id, attrs, credential)
  end

  defp requeue_request!(request_id) do
    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^request_id, :binary_id)),
      set: [state: "pending", updated_at: SymmetryControl.Clock.now()]
    )
  end

  defp runs_for(request_id) do
    Repo.all(
      from(r in "runs",
        where: r.execution_request_id == type(^request_id, :binary_id),
        order_by: [asc: r.generation],
        select: %{generation: r.generation, state: r.state}
      )
    )
  end

  defp requests_for_room(room_id) do
    Repo.all(
      from(e in "execution_requests",
        where: e.workroom_id == type(^room_id, :binary_id),
        select: %{id: e.id, epoch_id: e.epoch_id}
      )
    )
  end

  # ---------------------------------------------------------------------------
  # Durable reads
  # ---------------------------------------------------------------------------

  defp room_row(room_id) do
    Repo.one!(
      from(w in "workrooms",
        where: w.id == type(^room_id, :binary_id),
        select: %{
          epoch_id: w.epoch_id,
          epoch_kind: w.epoch_kind,
          agent_hops_remaining: w.agent_hops_remaining
        }
      )
    )
  end

  defp run_row(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{epoch_id: r.epoch_id, generation: r.generation}
      )
    )
  end

  defp request_rows(room_id, cause_seq) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room_id, :binary_id) and e.cause_event_seq == ^cause_seq,
      order_by: [asc: e.inserted_at],
      select: %{
        id: e.id,
        target: e.target_agent_profile,
        disposition: e.disposition,
        state: e.state,
        access_mode: e.access_mode,
        epoch_id: e.epoch_id,
        kind: e.kind
      }
    )
    |> Repo.all()
    |> Enum.map(&%{&1 | id: Ecto.UUID.load!(&1.id)})
  end

  defp pending_wake_request(room_id) do
    from(e in "execution_requests",
      where:
        e.workroom_id == type(^room_id, :binary_id) and e.state == "pending" and
          e.disposition in ["wake", "stage"] and is_nil(e.stage),
      order_by: [asc: e.cause_event_seq, asc: e.inserted_at],
      limit: 1,
      select: %{id: e.id}
    )
    |> Repo.one()
    |> case do
      nil -> nil
      %{id: id} -> %{id: Ecto.UUID.load!(id)}
    end
  end

  defp total_requests(room_id) do
    Repo.aggregate(
      from(e in "execution_requests", where: e.workroom_id == type(^room_id, :binary_id)),
      :count
    )
  end

  defp commands(run_id) do
    from(c in "run_commands",
      where: c.run_id == type(^run_id, :binary_id),
      order_by: [asc: c.command_seq],
      select: %{id: c.id, kind: c.kind, covered_room_seq: c.covered_room_seq, state: c.state}
    )
    |> Repo.all()
    |> Enum.map(&%{&1 | id: Ecto.UUID.load!(&1.id)})
  end

  defp command_count(room_id) do
    Repo.aggregate(
      from(c in "run_commands",
        join: r in "runs",
        on: r.id == c.run_id,
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where: e.workroom_id == type(^room_id, :binary_id)
      ),
      :count
    )
  end
end
