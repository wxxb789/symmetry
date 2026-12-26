defmodule SymmetryControl.Workrooms.ClaimsTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Repo
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  setup do
    user = user()
    project = project()
    {instance_record, token} = instance(user)
    room = workroom(project, %{max_agent_hops: 2})
    worktree = worktree(instance_record)

    %{
      user: user,
      token: token,
      project: project,
      instance: instance_record,
      room: room,
      worktree: worktree,
      credential: user_credential(user)
    }
  end

  test "exactly one writer acquires a dirty worktree and a same-owner retry is idempotent", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)
    run2 = run(ctx.instance, ctx.user, ctx.room)

    assert {:ok, first} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    refute first.replayed

    assert {:ok, replay} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    assert replay.replayed

    assert {:error, :worktree_claimed} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run2.run_id,
               claim_id: run2.claim_id,
               generation: 1,
               runtime_epoch: 0
             })
  end

  test "concurrent writers serialize to one owner", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)
    run2 = run(ctx.instance, ctx.user, ctx.room)
    instance_credential = instance_credential(ctx.instance)

    parent = self()

    tasks =
      Enum.map([run1, run2], fn run ->
        Task.async(fn ->
          Sandbox.allow(Repo, parent, self())

          result =
            WriterLock.acquire!(ctx.worktree, instance_credential, %{
              run_id: run.run_id,
              claim_id: run.claim_id,
              generation: 1,
              runtime_epoch: 0
            })

          {run.run_id, result}
        end)
      end)

    results = Task.await_many(tasks, 10_000)

    successes = Enum.filter(results, fn {_run_id, result} -> match?({:ok, _}, result) end)
    failures = Enum.filter(results, fn {_run_id, result} -> match?({:error, :worktree_claimed}, result) end)

    assert length(successes) == 1
    assert length(failures) == 1

    {winner_run_id, _ok} = hd(successes)
    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim.owner_run_id == winner_run_id
  end

  test "release requires a durable same-owner stop proof and never clears a replacement", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)
    run2 = run(ctx.instance, ctx.user, ctx.room)

    {:ok, _} =
      WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
        run_id: run1.run_id,
        claim_id: run1.claim_id,
        generation: 1,
        runtime_epoch: 0
      })

    assert {:error, :unproven_stop} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               stop_proof: %{"wait_stopped" => false, "os_mechanism" => "windows_job_object"}
             })

    proof = stop_proof(run1)

    assert {:ok, released} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    refute released.replayed

    assert {:ok, replay} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    assert replay.replayed

    assert {:ok, _} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run2.run_id,
               claim_id: run2.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    claim_with_run2 = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    assert {:ok, replay_under_successor} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    assert replay_under_successor.replayed
    assert replay_under_successor.lock_version == claim_with_run2.lock_version
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_run2

    assert {:error, :idempotency_conflict} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 1,
               stop_proof: proof
             })

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_run2
  end

  test "release without runtime_epoch fails closed instead of matching an epoch-0 claim", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)

    assert {:ok, _} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    proof = stop_proof(run1)

    assert {:error, :invalid_fence} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               stop_proof: proof
             })

    assert {:error, :invalid_fence} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: nil,
               stop_proof: proof
             })

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run1.run_id

    # The exact same request with the proven epoch still releases the claim.
    assert {:ok, _} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil
  end

  test "release rejects a stop proof receipt the stored owner fence never bound", ctx do
    bound_task =
      task(ctx.project, ctx.user, %{host_instance_id: ctx.instance.id, worktree_id: ctx.worktree})

    run1 = run(ctx.instance, ctx.user, ctx.room)
    launch_id = "launch-" <> run1.run_id
    receipt_id = "rcpt-" <> run1.run_id

    assert {:ok, _} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               owner_session_id: run1.harness_session_id,
               launch_id: launch_id,
               receipt_id: receipt_id
             })

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^bound_task, :binary_id)),
      set: [pausing_until_stop_of_run_id: Ecto.UUID.dump!(run1.run_id), pausing_until_stop_of_launch_id: launch_id]
    )

    # The HTTP release contract carries `receipt_id` only inside `stop_proof`, so this request
    # passes `nil` at the top level: a same-launch proof with another receipt must still fail
    # closed and leave both the physical claim and the pausing barrier in place.
    forged_proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      "launch_id" => launch_id,
      "receipt_id" => "rcpt-forged"
    }

    assert {:error, :ownership_lost} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               owner_session_id: run1.harness_session_id,
               launch_id: launch_id,
               stop_proof: forged_proof
             })

    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim.owner_run_id == run1.run_id
    assert claim.owner_fence["receipt_id"] == receipt_id
    assert pausing_run_id(bound_task) == Ecto.UUID.dump!(run1.run_id)

    # The receipt the stored owner fence was written with still releases claim and barrier.
    assert {:ok, released} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               owner_session_id: run1.harness_session_id,
               launch_id: launch_id,
               stop_proof: %{forged_proof | "receipt_id" => receipt_id}
             })

    refute released.replayed
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil
    refute RunStops.pause_blocked?(SymmetryControl.Tasks.lock!(bound_task))
  end

  test "a stale generation cannot acquire and an active switch blocks admission", ctx do
    run1 = run(ctx.instance, ctx.user, ctx.room)

    assert {:ok, _} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    assert {:error, :ownership_lost} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 2,
               runtime_epoch: 0
             })

    Repo.update_all(
      from(c in "worktree_claims",
        where: c.worktree_id == type(^ctx.worktree, :binary_id)
      ),
      set: [active_switch_id: Ecto.UUID.dump!(Ecto.UUID.generate())]
    )

    run2 = run(ctx.instance, ctx.user, ctx.room)

    assert {:error, :switch_in_progress} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run2.run_id,
               claim_id: run2.claim_id,
               generation: 1,
               runtime_epoch: 0
             })
  end

  test "readonly runs cannot acquire the physical writer lock", ctx do
    ro_run = run(ctx.instance, ctx.user, ctx.room, %{access_mode: "readonly"})

    assert {:error, :run_not_writer} =
             WriterLock.acquire!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: ro_run.run_id,
               claim_id: ro_run.claim_id,
               generation: 1,
               runtime_epoch: 0
             })
  end

  test "release rejects conflicting proof identity spellings without clearing the claim or pause", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)
    claim(ctx.instance, ctx.worktree, run)
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    task_id = task(ctx.project, ctx.user, %{host_instance_id: ctx.instance.id, worktree_id: ctx.worktree})
    paused_run = Ecto.UUID.dump!(run.run_id)

    Repo.update_all(from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [
        pausing_until_stop_of_run_id: paused_run,
        pausing_until_stop_of_launch_id: claim_before.owner_fence["launch_id"]
      ]
    )

    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}
    release = Map.merge(claim_before.owner_fence, %{"run_id" => run.run_id, "stop_proof" => proof})
    identities = Map.put(release, "owner_run_id", run.run_id)

    identity_fields = [
      :claim_id,
      :generation,
      :runtime_epoch,
      :owner_session_id,
      :launch_id,
      :receipt_id,
      :run_id,
      :owner_run_id
    ]

    for field <- identity_fields do
      key = Atom.to_string(field)
      exact = Map.fetch!(identities, key)
      wrong = if is_integer(exact), do: exact + 1, else: Ecto.UUID.generate()

      for fields <- [%{key => wrong}, %{field => wrong}, %{key => exact, field => wrong}, %{key => wrong, field => exact}] do
        assert {:error, :ownership_lost} =
                 WriterLock.release!(ctx.worktree, credential, %{release | "stop_proof" => Map.merge(proof, fields)})
      end
    end

    for fields <- [
          %{owner_run_id: nil},
          %{"owner_run_id" => nil},
          %{"owner_run_id" => run.run_id, owner_run_id: nil},
          %{"owner_run_id" => nil, owner_run_id: run.run_id},
          %{"owner_run_id" => Ecto.UUID.generate()},
          %{owner_run_id: Ecto.UUID.generate()}
        ] do
      assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, Map.merge(release, fields))

      assert {:error, :ownership_lost} =
               WriterLock.release!(ctx.worktree, credential, %{release | "stop_proof" => Map.merge(proof, fields)})
    end

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_before
    assert pausing_run_id(task_id) == paused_run

    generation = run.generation
    full_proof = Map.merge(proof, %{"generation" => generation, generation: generation})
    exact = %{release | "stop_proof" => full_proof}
    assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, exact)
    refute RunStops.pause_blocked?(SymmetryControl.Tasks.lock!(task_id))

    for field <- identity_fields do
      key = Atom.to_string(field)
      value = Map.fetch!(identities, key)

      for spelling <- [%{key => value}, %{field => value}, %{key => value, field => value}] do
        assert {:ok, %{released: true, replayed: true}} =
                 WriterLock.release!(ctx.worktree, credential, %{release | "stop_proof" => Map.merge(proof, spelling)})
      end
    end

    assert {:error, :ownership_lost} =
             WriterLock.release!(ctx.worktree, credential, %{exact | "generation" => generation + 1})
  end

  test "proof receipt binds the release when the top-level receipt is omitted", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)
    claim(ctx.instance, ctx.worktree, run)
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    fence = claim_before.owner_fence

    proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      launch_id: fence["launch_id"],
      receipt_id: fence["receipt_id"]
    }

    release = Map.merge(Map.delete(fence, "receipt_id"), %{"run_id" => run.run_id, "stop_proof" => proof})
    invalid = %{release | "stop_proof" => %{proof | receipt_id: "other-receipt"}}
    assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, invalid)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_before
    assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, release)
    assert {:ok, %{released: true, replayed: true}} = WriterLock.release!(ctx.worktree, credential, release)

    assert {:ok, %{released: true, replayed: true}} =
             WriterLock.release!(ctx.worktree, credential, Map.put(release, :receipt_id, ""))
  end

  test "release accepts optional nil proof identity only without a conflicting spelling", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)
    claim(ctx.instance, ctx.worktree, run)
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    fence = claim_before.owner_fence

    proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      "launch_id" => nil,
      owner_session_id: nil,
      receipt_id: nil
    }

    release = Map.merge(fence, %{"run_id" => run.run_id, "stop_proof" => proof})
    invalid = %{release | "stop_proof" => Map.put(proof, "receipt_id", fence["receipt_id"])}
    assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, invalid)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_before
    assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, release)
    assert {:ok, %{released: true, replayed: true}} = WriterLock.release!(ctx.worktree, credential, release)
  end

  test "release rejects nil required or contradictory top-level identities", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)
    claim(ctx.instance, ctx.worktree, run)
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}
    release = Map.merge(claim_before.owner_fence, %{"run_id" => run.run_id, "stop_proof" => proof})

    for field <- [:claim_id, :generation, :runtime_epoch] do
      key = Atom.to_string(field)

      for invalid <- [
            Map.put(release, key, nil),
            Map.put(Map.delete(release, key), field, nil),
            Map.put(release, field, nil)
          ] do
        assert {:error, :invalid_fence} = WriterLock.release!(ctx.worktree, credential, invalid)
      end

      assert {:error, :ownership_lost} =
               WriterLock.release!(ctx.worktree, credential, Map.merge(release, %{key => nil, field => release[key]}))
    end

    for invalid <- [
          Map.put(release, "run_id", nil),
          Map.put(release, :run_id, nil),
          Map.put(Map.delete(release, "run_id"), :run_id, nil)
        ] do
      assert_raise ArgumentError, fn -> WriterLock.release!(ctx.worktree, credential, invalid) end
    end

    assert {:error, :ownership_lost} =
             WriterLock.release!(ctx.worktree, credential, Map.merge(release, %{"run_id" => nil, run_id: run.run_id}))

    for field <- [:owner_session_id, :launch_id, :receipt_id] do
      key = Atom.to_string(field)
      invalid = Map.merge(release, %{field => release[key], key => "different"})
      assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, invalid)
    end

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_before
    assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, release)
  end

  test "HTTP release replays only the original fence when the proof omits it", ctx do
    local_id = String.duplicate("a", 64)
    worktree = worktree(ctx.instance, %{local_worktree_id: local_id})
    run = run(ctx.instance, ctx.user, ctx.room)
    claim(ctx.instance, worktree, run)
    fence = WriterLock.fetch(ctx.instance.id, worktree).owner_fence
    path = "/api/v2/instances/#{ctx.instance.id}/worktree-claims/release"
    conn = send_bearer(ctx.conn, ctx.token)

    release =
      fence
      |> Map.delete("receipt_id")
      |> Map.merge(%{
        "schema_version" => "symmetry.v2.worktree_release",
        "local_worktree_id" => local_id,
        "owner_run_id" => run.run_id,
        "stop_proof" => %{
          "wait_stopped" => true,
          "os_mechanism" => "windows_job_object",
          "launch_id" => fence["launch_id"],
          "receipt_id" => fence["receipt_id"]
        }
      })

    assert %{status: 200} = accepted = json_post(conn, path, release)
    assert json_body(accepted)["state"] == "unclaimed"
    released = WriterLock.fetch(ctx.instance.id, worktree)
    assert released.owner_run_id == nil

    for {field, wrong} <- [
          {"generation", run.generation + 1},
          {"runtime_epoch", run.runtime_epoch + 1},
          {"claim_id", Ecto.UUID.generate()},
          {"owner_session_id", "other-session"}
        ] do
      assert %{status: 409} = rejected = json_post(conn, path, Map.put(release, field, wrong))
      assert json_body(rejected)["error"] == "idempotency_conflict"
    end

    assert %{status: 200} = replay = json_post(conn, path, release)
    assert json_body(replay) == json_body(accepted)
    assert WriterLock.fetch(ctx.instance.id, worktree) == released
  end

  test "a stopped run cannot reacquire with another launch or receipt while a new run can", ctx do
    credential = instance_credential(ctx.instance)
    run1 = run(ctx.instance, ctx.user, ctx.room)
    launch = "launch-" <> run1.run_id
    fence = %{run_id: run1.run_id, claim_id: run1.claim_id, generation: 1, runtime_epoch: 0, launch_id: launch, receipt_id: "rcpt-" <> run1.run_id}

    assert {:ok, %{acquired: true}} = WriterLock.acquire!(ctx.worktree, credential, fence)
    assert {:ok, %{replayed: false}} = WriterLock.release!(ctx.worktree, credential, Map.put(fence, :stop_proof, stop_proof(run1)))
    claim_after_stop = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after_stop.owner_run_id == nil
    assert [{^launch, _, _, _}] = stops = stop_rows(run1.run_id)

    assert {:error, :ownership_lost} = WriterLock.acquire!(ctx.worktree, credential, fence)
    changed = %{fence | launch_id: "launch-second", receipt_id: "rcpt-second"}
    assert {:error, :ownership_lost} = WriterLock.acquire!(ctx.worktree, credential, changed)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after_stop
    assert stop_rows(run1.run_id) == stops

    run2 = run(ctx.instance, ctx.user, ctx.room)
    assert {:ok, %{acquired: true}} = WriterLock.acquire!(ctx.worktree, credential, %{run_id: run2.run_id, claim_id: run2.claim_id, generation: 1, runtime_epoch: 0})
    claim_run2 = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_run2.owner_run_id == run2.run_id
    assert {:error, :ownership_lost} = WriterLock.acquire!(ctx.worktree, credential, changed)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_run2
    assert stop_rows(run1.run_id) == stops

    assert {:ok, %{replayed: true}} = WriterLock.release!(ctx.worktree, credential, Map.put(fence, :stop_proof, stop_proof(run1)))
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_run2
    assert stop_rows(run1.run_id) == stops

    changed_proof = Map.put(fence, :stop_proof, Map.put(stop_proof(run1), "os_mechanism", "linux_process_group"))
    assert {:error, :idempotency_conflict} = WriterLock.release!(ctx.worktree, credential, changed_proof)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_run2
    assert stop_rows(run1.run_id) == stops
  end

  defp pausing_run_id(task_id) do
    Repo.one(
      from(t in "tasks",
        where: t.id == type(^task_id, :binary_id),
        select: t.pausing_until_stop_of_run_id
      )
    )
  end

  defp stop_proof(run) do
    %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      "launch_id" => "launch-" <> run.run_id,
      "receipt_id" => "rcpt-" <> run.run_id
    }
  end

  defp stop_rows(run_id) do
    Repo.all(
      from(s in "run_stops",
        where: s.run_id == type(^run_id, :binary_id),
        order_by: s.launch_id,
        select: {s.launch_id, s.proof_sha256, s.accepted_at, s.worktree_id}
      )
    )
  end
end
