defmodule SymmetryControl.Workrooms.InvariantsPropertyTest do
  # Each stateful property batch holds one sandbox owner for its whole runtime, so the
  # connection-ownership window must outlast the test's own 900 s budget; a shorter window
  # expires mid-run and surfaces as an unrelated "cannot find ownership process" error.
  use SymmetryControl.DataCase, async: false, ownership_timeout: 1_000_000
  use ExUnitProperties

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees.WriterLock

  @proof %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

  @max_runs 1_000
  # Split the 1,000 generated sequences into independent batches. Each batch still executes
  # stateful runs against the real PostgreSQL transaction boundaries, but a fresh sandbox
  # transaction bounds per-test accumulated data and wall time, so a saturated shared runner
  # can no longer blow a single test's budget (observed: 3 to 30 min for the identical
  # revision on GitHub-hosted runners with all batches sharing one transaction).
  @runs_per_batch 100

  for batch <- 0..(div(@max_runs, @runs_per_batch) - 1) do
    @tag timeout: 900_000
    test "stateful invariants I1-I4 over generated valid room and switch sequences (batch #{batch + 1})" do
      check all(
              max_hops <- integer(0..5),
              choices <- list_of(integer(0..999), min_length: 2, max_length: 14),
              max_runs: @runs_per_batch
            ) do
        # Each StreamData run executes against real independent PostgreSQL transactions
        # (via Ecto Sandbox shared mode) so domain transactions that roll back on conflict
        # (competing room claims, premature switch completion) exercise real transaction boundaries (P2-08).
        world = world!(max_hops)
        model = initial_model(world, max_hops)

        final =
          Enum.reduce(choices, model, fn choice, model ->
            operation = choose(available(model), choice)
            apply_operation(operation, model, world)
          end)

        assert_consistent!(final, world)
      end
    end
  end

  defp world!(max_hops) do
    user = user()
    other = user()
    project = project()
    {instance_record, _instance_token} = instance(user)
    worktree = worktree(instance_record)

    task =
      task(project, user, %{
        host_instance_id: instance_record.id,
        worktree_id: worktree,
        execution_mode: "gdd"
      })

    room = workroom(project, %{task_id: task, max_agent_hops: max_hops})
    # Competing second room bound to the SAME physical worktree (I1 / P2-08).
    task2 = task(project, other, %{host_instance_id: instance_record.id, worktree_id: worktree})
    room2 = workroom(project, %{task_id: task2, max_agent_hops: max_hops})
    run1 = run(instance_record, user, room, %{target_agent_profile: "codex", task_id: task})
    run2 = run(instance_record, user, room, %{target_agent_profile: "claude_code", task_id: task})
    competing_run = run(instance_record, other, room2, %{target_agent_profile: "codex", task_id: task2})
    claim(instance_record, worktree, run1)

    %{
      user: user,
      other: other,
      instance: instance_record,
      worktree: worktree,
      task: task,
      room: room,
      room2: room2,
      run1: run1,
      run2: run2,
      competing_run: competing_run,
      max_hops: max_hops
    }
  end

  defp initial_model(world, max_hops) do
    %{
      room_seq: 0,
      observed: 0,
      hops: max_hops,
      active_turn: nil,
      command_id: nil,
      command_covered: nil,
      command_status: :none,
      switch_id: nil,
      switch_state: nil,
      owner: world.run1.run_id,
      run1_id: world.run1.run_id,
      run2_id: world.run2.run_id,
      reconciles: 0,
      pending_reconcile_id: nil,
      lease_expired: false,
      pending_approval_id: nil,
      unacked_release: nil,
      released_run2: false,
      paused: false,
      competing_stopped: false,
      counter: 0
    }
  end

  defp available(model) do
    base = [:post_mention, :post_default, :competing_claim_attempt]

    base
    |> maybe(
      model.active_turn == nil and model.owner == model.run1_id and model.switch_state == nil and not model.lease_expired,
      :start_turn
    )
    |> maybe(
      model.active_turn != nil and model.observed == model.room_seq and not model.lease_expired,
      :publish
    )
    |> maybe(
      model.active_turn != nil and model.observed < model.room_seq and not model.lease_expired,
      :hold
    )
    |> maybe(model.pending_reconcile_id != nil, :run_chained_reconcile)
    |> maybe(
      model.active_turn != nil and not model.lease_expired and model.command_id != nil and
        model.command_status in [:none, :unknown] and
        model.command_covered != nil and model.command_covered == model.observed + 1,
      :ack
    )
    |> maybe(
      model.active_turn != nil and not model.lease_expired and model.command_id != nil and
        model.command_status == :none,
      :resolve_not_applied
    )
    |> maybe(
      model.active_turn != nil and not model.lease_expired and model.command_id != nil and
        model.command_status == :none,
      :resolve_unknown
    )
    |> maybe(
      model.active_turn != nil and not model.lease_expired and model.pending_approval_id == nil and
        model.switch_state == nil,
      :request_approval_and_expire_lease
    )
    |> maybe(model.lease_expired, :renew_lease)
    |> maybe(
      model.owner == nil and model.switch_state == nil and not model.released_run2 and not model.paused,
      :acquire_run2
    )
    |> maybe(model.owner == model.run2_id and model.switch_state == nil, :release)
    |> maybe(model.owner == model.run2_id and model.switch_state == nil, :drop_ack)
    |> maybe(model.unacked_release != nil, :replay_release)
    |> maybe(model.owner == model.run1_id and model.switch_state == nil and not model.paused, :release_before_pause)
    |> maybe(model.owner == model.run1_id and model.switch_id == nil, :switch_initiate)
    |> maybe(model.switch_state == "pending", :switch_stop)
    |> maybe(model.switch_state == "pending", :switch_complete_premature)
    |> maybe(model.switch_state == "stop_proven", :switch_complete)
    |> maybe(model.switch_state == "stop_proven", :switch_abort)
  end

  defp maybe(operations, true, operation), do: operations ++ [operation]
  defp maybe(operations, _false, _operation), do: operations

  defp choose([], _choice), do: :noop
  defp choose(operations, choice), do: Enum.at(operations, rem(choice, length(operations)))

  defp apply_operation(:noop, model, _world), do: model

  defp apply_operation(:competing_claim_attempt, model, world) do
    # Competing room on the exact same physical worktree must be rejected whenever owned or fenced (I1).
    run = world.competing_run
    launch = "competing-" <> Integer.to_string(model.counter)

    fence = %{
      run_id: run.run_id,
      claim_id: run.claim_id,
      generation: 1,
      runtime_epoch: 0,
      launch_id: launch,
      receipt_id: "receipt-" <> launch
    }

    res = WriterLock.acquire!(world.worktree, instance_credential(world.instance), fence)
    competing_stopped = model.competing_stopped or match?({:ok, _}, res)

    cond do
      model.competing_stopped ->
        assert {:error, :ownership_lost} = res

      model.owner != nil or model.switch_state in ["pending", "stop_proven"] ->
        assert {:error, reason} = res
        assert reason in [:worktree_claimed, :switch_in_progress]

      true ->
        if match?({:ok, _}, res) do
          {:ok, _} =
            WriterLock.release!(world.worktree, instance_credential(world.instance), Map.put(fence, :stop_proof, @proof))
        end
    end

    assert_one_owner(world)
    bump(%{model | competing_stopped: competing_stopped})
  end

  defp apply_operation(:switch_complete_premature, model, world) do
    # I4: Switch completion BEFORE WaitStopped proof MUST fail closed and never admit B.
    body = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => model.switch_id,
      "worktree_id" => world.worktree,
      "from_run_id" => world.run1.run_id,
      "outcome" => "completed",
      "stop_proof" => @proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "premature-seed",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    res = Switches.complete(model.switch_id, instance_credential(world.instance), body)
    assert {:error, :stop_not_proven} = res

    refute wake_request?(world.room, "pi")
    bump(model)
  end

  defp apply_operation(:start_turn, model, world) do
    turn_id = "turn-#{model.counter}"

    base_attrs = %{
      turn_id: turn_id,
      steer_mode: "native_mid_turn",
      redaction_version: 0,
      runtime_epoch: 0,
      claim_id: world.run1.claim_id,
      generation: 1
    }

    {:ok, _receipt} =
      Steering.start_turn(world.run1.run_id, run_credential(world.run1), Map.put(base_attrs, :dispatch_only, true))

    {:ok, _receipt} = Steering.start_turn(world.run1.run_id, run_credential(world.run1), base_attrs)

    observed =
      Repo.one!(from(r in "runs", where: r.id == type(^world.run1.run_id, :binary_id), select: r.observed_room_seq))

    bump(%{model | active_turn: turn_id, observed: observed})
  end

  defp apply_operation(operation, model, world) when operation in [:post_mention, :post_default] do
    body = if operation == :post_mention, do: "@codex and @claude_code please continue", else: "plain human turn"

    {:ok, receipt} =
      Messages.post_message(world.room, user_credential(world.user), %{
        body: body,
        client_msg_id: "cid-#{model.counter}-#{System.unique_integer([:positive])}"
      })

    assert_dispositions!(world.room, receipt.seq)

    latest = latest_command_id(world, model.active_turn)
    covered = if latest, do: covered_seq(world.run1.run_id, latest)

    bump(%{
      model
      | room_seq: receipt.seq,
        command_id: latest || model.command_id,
        command_covered: if(latest != nil and latest != model.command_id, do: covered, else: model.command_covered),
        command_status: if(latest != nil and latest != model.command_id, do: :none, else: model.command_status)
    })
  end

  defp apply_operation(:publish, model, world) do
    owner_before = current_owner(world)

    {:ok, receipt} =
      Messages.publish_reply(world.room, world.run1.run_id, run_credential(world.run1), %{
        claim_id: world.run1.claim_id,
        generation: world.run1.generation,
        runtime_epoch: 0,
        turn_id: model.active_turn,
        body: "published reply without extra mentions"
      })

    assert receipt.event["seq"] == model.room_seq + 1
    # I3: Durable observed_room_seq on source run equals S - 1.
    assert Repo.one(from(r in "runs", where: r.id == type(^world.run1.run_id, :binary_id), select: r.observed_room_seq)) ==
             receipt.event["seq"] - 1

    assert current_owner(world) == owner_before
    assert_one_owner(world)

    bump(%{
      model
      | room_seq: receipt.seq,
        hops: receipt.agent_hops_remaining,
        active_turn: nil,
        command_id: nil,
        command_covered: nil,
        command_status: :none,
        pending_approval_id: nil
    })
  end

  defp apply_operation(:hold, model, world) do
    owner_before = current_owner(world)

    {:ok, receipt} =
      Messages.hold_stale_reply(world.room, world.run1.run_id, run_credential(world.run1), %{
        claim_id: world.run1.claim_id,
        generation: world.run1.generation,
        runtime_epoch: 0,
        turn_id: model.active_turn,
        body: "stale draft"
      })

    assert receipt.event["kind"] == "held_draft"
    assert current_owner(world) == owner_before
    assert_one_owner(world)
    # I2: At most 2 reconcile attempts per root request.
    if model.reconciles >= 2 do
      assert receipt.state == "held_for_human"
    end

    bump(%{
      model
      | room_seq: receipt.seq,
        active_turn: nil,
        command_id: nil,
        command_covered: nil,
        command_status: :none,
        pending_approval_id: nil,
        reconciles: model.reconciles + 1,
        pending_reconcile_id: receipt.reconcile_request_id
    })
  end

  defp apply_operation(:run_chained_reconcile, model, world) do
    # P2-08: Exercise chained reconciliation admission + readonly turn + second hold under
    # real PG transactions, verifying root_request_id attempt cap (<= 2) and writer claim invariance.
    owner_before = current_owner(world)

    case Admission.admit_next(world.room, instance_credential(world.instance), %{
           request_id: model.pending_reconcile_id
         }) do
      {:ok, admitted} ->
        assert admitted["access_mode"] == "readonly"
        assert admitted["seed_payload"]["held_event_seq"]

        r_cred = %SymmetryControl.Accounts.Credential{
          kind: :run_token,
          id: admitted["run_id"],
          instance_id: world.instance.id,
          user_id: world.user.id,
          raw_token: admitted["run_token"]
        }

        {:ok, _} =
          Steering.start_turn(admitted["run_id"], r_cred, %{
            runtime_epoch: 0,
            turn_id: "rec-turn-#{model.counter}",
            steer_mode: "unsupported",
            seed_room_seq: admitted["seed_room_seq"],
            redaction_version: admitted["redaction_version"],
            dispatch_only: true,
            seed_receipt: %{
              "run_id" => admitted["run_id"],
              "turn_id" => "rec-turn-#{model.counter}",
              "seed_room_seq" => admitted["seed_room_seq"],
              "seed_sha256" => admitted["seed_sha256"]
            },
            claim_id: admitted["claim_id"],
            generation: admitted["generation"]
          })

        {:ok, _} =
          Steering.start_turn(admitted["run_id"], r_cred, %{
            runtime_epoch: 0,
            turn_id: "rec-turn-#{model.counter}",
            steer_mode: "unsupported",
            seed_room_seq: admitted["seed_room_seq"],
            redaction_version: admitted["redaction_version"],
            seed_receipt: %{
              "run_id" => admitted["run_id"],
              "turn_id" => "rec-turn-#{model.counter}",
              "seed_room_seq" => admitted["seed_room_seq"],
              "seed_sha256" => admitted["seed_sha256"]
            },
            claim_id: admitted["claim_id"],
            generation: admitted["generation"]
          })

        # Advance room so the reconcile turn itself goes stale and chains!
        {:ok, post} =
          Messages.post_message(world.room, user_credential(world.user), %{
            body: "chained reconcile interrupt #{model.counter}",
            client_msg_id: "rec-int-#{model.counter}-#{System.unique_integer([:positive])}"
          })

        {:ok, held2} =
          Messages.hold_stale_reply(world.room, admitted["run_id"], r_cred, %{
            runtime_epoch: 0,
            turn_id: "rec-turn-#{model.counter}",
            body: "chained stale draft #{model.counter}",
            claim_id: admitted["claim_id"],
            generation: admitted["generation"]
          })

        assert current_owner(world) == owner_before
        assert_one_owner(world)

        total_reconciles =
          Repo.aggregate(
            from(e in "execution_requests",
              where: e.root_request_id == type(^world.run1.request_id, :binary_id) and e.kind == "reconcile_draft"
            ),
            :count
          )

        assert total_reconciles <= 2

        bump(%{
          model
          | room_seq: max(post.seq, held2.seq),
            reconciles: model.reconciles + 1,
            pending_reconcile_id: held2.reconcile_request_id
        })

      {:error, _reason} ->
        bump(%{model | pending_reconcile_id: nil})
    end
  end

  defp apply_operation(:request_approval_and_expire_lease, model, world) do
    # P1-08 & P2-08: Request approval on active turn, expire run lease, verify both
    # lease-fenced write rejection AND channel-independent durable expiry sweep.
    owner_before = current_owner(world)

    {:ok, approval} =
      Approvals.request(world.room, world.run1.run_id, instance_credential(world.instance), %{
        claim_id: world.run1.claim_id,
        generation: world.run1.generation,
        runtime_epoch: 0,
        turn_id: model.active_turn,
        payload: %{"tool" => "bash"}
      })

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^world.run1.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -2)]
    )

    # Lease expiry MUST NOT release the physical worktree writer claim (I1).
    assert current_owner(world) == owner_before

    # Lease expiry MUST block publication and allow channel-independent sweeper to expire prompt.
    assert {:error, :lease_expired} =
             Messages.publish_reply(world.room, world.run1.run_id, run_credential(world.run1), %{
               claim_id: world.run1.claim_id,
               generation: world.run1.generation,
               runtime_epoch: 0,
               turn_id: model.active_turn,
               body: "must fail after lease expiry"
             })

    {:ok, expired_events} = Approvals.expire_all_stale()
    assert Enum.any?(expired_events, &(&1["payload"]["approval_request_id"] == approval.approval_id))

    new_seq = room_seq(world.room)
    bump(%{model | room_seq: new_seq, lease_expired: true, pending_approval_id: nil})
  end

  defp apply_operation(:renew_lease, model, world) do
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^world.run1.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: 10)]
    )

    bump(%{model | lease_expired: false})
  end

  defp apply_operation(:ack, model, world) do
    command = command!(model.command_id)

    {:ok, receipt} =
      Steering.ack_applied(world.run1.run_id, model.command_id, run_credential(world.run1), %{
        claim_id: world.run1.claim_id,
        generation: world.run1.generation,
        runtime_epoch: 0,
        turn_id: model.active_turn,
        covered_room_seq: command.covered_room_seq
      })

    assert receipt.advanced
    assert_steer_settled(model.command_id)

    bump(%{model | observed: command.covered_room_seq, command_status: :applied})
  end

  defp apply_operation(:resolve_not_applied, model, world) do
    {:ok, receipt} =
      Steering.resolve_unapplied(world.run1.run_id, model.command_id, run_credential(world.run1), %{
        claim_id: world.run1.claim_id,
        generation: world.run1.generation,
        runtime_epoch: 0,
        turn_id: model.active_turn,
        status: "not_applied_proven"
      })

    assert receipt.disposition == "wake"
    bump(%{model | command_status: :wake})
  end

  defp apply_operation(:resolve_unknown, model, world) do
    {:ok, receipt} =
      Steering.resolve_unapplied(world.run1.run_id, model.command_id, run_credential(world.run1), %{
        claim_id: world.run1.claim_id,
        generation: world.run1.generation,
        runtime_epoch: 0,
        turn_id: model.active_turn,
        status: "unknown"
      })

    assert receipt.disposition == "steer_unknown"
    bump(%{model | command_status: :unknown})
  end

  defp apply_operation(:acquire_run2, model, world) do
    {:ok, _receipt} =
      WriterLock.acquire!(world.worktree, instance_credential(world.instance), %{
        run_id: world.run2.run_id,
        claim_id: world.run2.claim_id,
        generation: 1,
        runtime_epoch: 0
      })

    assert_one_owner(world)
    bump(%{model | owner: world.run2.run_id})
  end

  defp apply_operation(:release, model, world) do
    {:ok, %{replayed: false}} = release(world, model.owner)

    assert current_owner(world) == nil
    bump(%{model | owner: nil, released_run2: true})
  end

  defp apply_operation(:drop_ack, model, world) do
    owner = model.owner
    %{apply_operation(:release, model, world) | unacked_release: owner}
  end

  defp apply_operation(:replay_release, model, world) do
    claim = WriterLock.fetch(world.instance.id, world.worktree)
    assert {:ok, %{replayed: true}} = release(world, model.unacked_release)
    assert WriterLock.fetch(world.instance.id, world.worktree) == claim
    bump(%{model | unacked_release: nil})
  end

  defp apply_operation(:release_before_pause, model, world) do
    # The other active writer in this fixture has no persisted physical claim.
    # Settle it first so the operation isolates the released physical writer.
    run2 = world.run2

    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               run2.run_id,
               Ecto.UUID.generate(),
               %{
                 "claim_id" => run2.claim_id,
                 "generation" => run2.generation,
                 "runtime_epoch" => 0,
                 "state" => "stopped",
                 "outcome" => %{"exit_code" => 0}
               },
               instance_credential(world.instance)
             )

    assert {:ok, %{replayed: false}} = release(world, model.owner)

    assert {:ok, %{pausing: false, event: event}} =
             Driver.pause_take_over(world.task, user_credential(world.user), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    bump(%{model | owner: nil, paused: true, active_turn: nil, room_seq: event["seq"]})
  end

  defp apply_operation(:switch_initiate, model, world) do
    {:ok, receipt} =
      Switches.initiate(world.task, user_credential(world.user), %{
        from_run_id: world.run1.run_id,
        to_agent_profile: "pi",
        expected_driver_revision: 1
      })

    refute wake_request?(world.room, "pi")
    assert current_owner(world) == world.run1.run_id

    bump(%{model | switch_id: receipt.switch_id, switch_state: receipt.state, room_seq: receipt.event["seq"]})
  end

  defp apply_operation(:switch_stop, model, world) do
    fenced_proof =
      Map.merge(@proof, %{
        "claim_id" => world.run1.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> world.run1.run_id,
        "launch_id" => "launch-" <> world.run1.run_id,
        "receipt_id" => "rcpt-" <> world.run1.run_id
      })

    {:ok, {:accepted, _receipt}} =
      Runs.record_stop_proof(
        model.switch_id,
        %{
          "schema_version" => "symmetry.v2.switch_receipt",
          "switch_id" => model.switch_id,
          "worktree_id" => world.worktree,
          "from_run_id" => world.run1.run_id,
          "stop_proof" => fenced_proof,
          "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
        },
        instance_credential(world.instance)
      )

    refute wake_request?(world.room, "pi")
    assert current_owner(world) == nil
    # The accepted switch Stop ends the source Run and clears its active turn.
    bump(%{
      model
      | owner: nil,
        switch_state: "stop_proven",
        active_turn: nil,
        command_id: nil,
        command_covered: nil,
        command_status: :none,
        pending_approval_id: nil
    })
  end

  defp apply_operation(:switch_complete, model, world) do
    refute wake_request?(world.room, "pi")

    fenced_proof =
      Map.merge(@proof, %{
        "claim_id" => world.run1.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> world.run1.run_id,
        "launch_id" => "launch-" <> world.run1.run_id,
        "receipt_id" => "rcpt-" <> world.run1.run_id
      })

    body = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => model.switch_id,
      "worktree_id" => world.worktree,
      "from_run_id" => world.run1.run_id,
      "outcome" => "completed",
      "stop_proof" => fenced_proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "seed-#{model.counter}",
        "losses" => %{
          "encrypted_thinking_stripped" => 1,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    {:ok, receipt} = Switches.complete(model.switch_id, instance_credential(world.instance), body)

    assert receipt.state == "completed"
    assert wake_request?(world.room, "pi")

    bump(%{model | switch_state: "completed", room_seq: receipt.event["seq"]})
  end

  defp apply_operation(:switch_abort, model, world) do
    fenced_proof =
      Map.merge(@proof, %{
        "claim_id" => world.run1.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> world.run1.run_id,
        "launch_id" => "launch-" <> world.run1.run_id,
        "receipt_id" => "rcpt-" <> world.run1.run_id
      })

    body = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => model.switch_id,
      "worktree_id" => world.worktree,
      "from_run_id" => world.run1.run_id,
      "outcome" => "aborted",
      "stop_proof" => fenced_proof,
      "fidelity" => %{
        "converted" => false,
        "installed" => false,
        "loaded" => false,
        "resumed" => nil,
        "seeded_target_session_id" => nil,
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 1,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 1
        }
      },
      "error" => "simulated failure"
    }

    {:ok, receipt} = Switches.complete(model.switch_id, instance_credential(world.instance), body)
    assert receipt.state == "aborted"
    refute wake_request?(world.room, "pi")
    bump(%{model | switch_state: "aborted", room_seq: receipt.event["seq"]})
  end

  defp assert_consistent!(model, world) do
    assert_one_owner(world)
    assert model.room_seq <= room_seq(world.room)

    assert hops_in_bound!(world.room, model.hops)
    assert model.observed <= model.room_seq

    if wake_request?(world.room, "pi") do
      assert model.switch_state == "completed"
    end

    # I2: Reconcile attempts per root request never exceed 2.
    reconciles =
      Repo.aggregate(
        from(e in "execution_requests",
          where: e.root_request_id == type(^world.run1.request_id, :binary_id) and e.kind == "reconcile_draft"
        ),
        :count
      )

    assert reconciles <= 2
  end

  defp assert_dispositions!(room, cause_seq) do
    rows =
      Repo.all(
        from(e in "execution_requests",
          where: e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == ^cause_seq,
          select: %{target: e.target_agent_profile, disposition: e.disposition}
        )
      )

    rows
    |> Enum.group_by(& &1.target)
    |> Enum.each(fn {_target, entries} ->
      dispositions = entries |> Enum.map(& &1.disposition) |> Enum.uniq()
      assert length(dispositions) == 1
      assert hd(dispositions) in ["wake", "steer", "steer_unknown"]
    end)
  end

  defp assert_steer_settled(command_id) do
    state =
      Repo.one(
        from(c in "run_commands",
          where: c.id == type(^command_id, :binary_id),
          select: c.state
        )
      )

    assert state == "applied"
  end

  defp assert_one_owner(world) do
    owners =
      Repo.all(
        from(c in "worktree_claims",
          where: c.worktree_id == type(^world.worktree, :binary_id),
          select: c.owner_run_id
        )
      )

    assert length(Enum.reject(owners, &is_nil/1)) <= 1
  end

  defp hops_in_bound!(room, hops) do
    assert hops >= 0

    assert hops <=
             Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.max_agent_hops))

    true
  end

  defp current_owner(world) do
    from(c in "worktree_claims",
      where: c.worktree_id == type(^world.worktree, :binary_id),
      select: c.owner_run_id
    )
    |> Repo.one()
    |> normalize_uuid()
  end

  defp release(world, owner) do
    run = if owner == world.run1.run_id, do: world.run1, else: world.run2

    WriterLock.release!(world.worktree, instance_credential(world.instance), %{
      run_id: owner,
      claim_id: run.claim_id,
      generation: 1,
      runtime_epoch: 0,
      stop_proof: Map.merge(@proof, %{"launch_id" => "launch-" <> owner, "receipt_id" => "rcpt-" <> owner})
    })
  end

  defp latest_command_id(world, active_turn) when is_binary(active_turn) do
    from(c in "run_commands",
      where:
        c.run_id == type(^world.run1.run_id, :binary_id) and c.kind == "steer" and
          c.state in ["pending", "dispatched"] and c.target_turn_id == ^active_turn,
      order_by: [desc: c.command_seq],
      limit: 1,
      select: c.id
    )
    |> Repo.one()
    |> normalize_uuid()
  end

  defp latest_command_id(_world, _active_turn), do: nil

  defp covered_seq(run_id, command_id) do
    Repo.one(
      from(c in "run_commands",
        where: c.id == type(^command_id, :binary_id) and c.run_id == type(^run_id, :binary_id),
        select: c.covered_room_seq
      )
    )
  end

  defp command!(command_id) do
    Repo.one!(
      from(c in "run_commands",
        where: c.id == type(^command_id, :binary_id),
        select: %{id: c.id, state: c.state, covered_room_seq: c.covered_room_seq}
      )
    )
  end

  defp wake_request?(room, target) do
    Repo.exists?(
      from(e in "execution_requests",
        where:
          e.workroom_id == type(^room, :binary_id) and e.target_agent_profile == ^target and
            e.disposition == "wake"
      )
    )
  end

  defp room_seq(room) do
    Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.room_seq))
  end

  defp normalize_uuid(nil), do: nil
  defp normalize_uuid(<<_::128>> = value), do: Ecto.UUID.load!(value)
  defp normalize_uuid(value), do: value

  defp bump(model), do: %{model | counter: model.counter + 1}
end
