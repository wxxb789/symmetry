defmodule SymmetryControl.Workrooms.ClaimsTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Repo
  alias SymmetryControl.Worktrees.WriterLock

  setup do
    user = user()
    project = project()
    {instance_record, token} = instance(user)
    room = workroom(project, %{max_agent_hops: 2})
    worktree = worktree(instance_record)

    %{
      user: user,
      project: project,
      instance: instance_record,
      token: token,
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

    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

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

    assert {:error, :worktree_claim_not_owned} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), %{
               run_id: run1.run_id,
               claim_id: run1.claim_id,
               generation: 1,
               runtime_epoch: 0,
               stop_proof: proof
             })

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run2.run_id
  end

  test "release and replay reject a stop proof generation that disagrees with the release fence", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)
    attrs = %{run_id: run.run_id, claim_id: run.claim_id, generation: 1, runtime_epoch: 0}

    assert {:ok, _} = WriterLock.acquire!(ctx.worktree, credential, attrs)

    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object", "generation" => 1}
    release = Map.put(attrs, :stop_proof, proof)

    assert {:error, :ownership_lost} =
             WriterLock.release!(ctx.worktree, credential, %{release | stop_proof: %{proof | "generation" => 2}})

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run.run_id

    assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, release)

    assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, %{release | generation: 2})
    assert {:ok, %{released: true, replayed: true}} = WriterLock.release!(ctx.worktree, credential, release)
  end

  for field <- [
        :claim_id,
        :generation,
        :runtime_epoch,
        :owner_session_id,
        :launch_id,
        :receipt_id,
        :run_id,
        :owner_run_id
      ] do
    test "release rejects an explicit conflicting #{field} without clearing the claim or pause", ctx do
      field = unquote(field)
      key = Atom.to_string(field)
      run = run(ctx.instance, ctx.user, ctx.room)
      credential = instance_credential(ctx.instance)
      claim(ctx.instance, ctx.worktree, run)
      fence = WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_fence
      attrs = Map.put(fence, "run_id", run.run_id)
      expected = Map.fetch!(Map.put(attrs, "owner_run_id", run.run_id), key)
      wrong = if is_integer(expected), do: expected + 1, else: Ecto.UUID.generate()

      task_id = task(ctx.project, ctx.user, %{host_instance_id: ctx.instance.id, worktree_id: ctx.worktree})
      paused_run = Ecto.UUID.dump!(run.run_id)

      Repo.update_all(from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
        set: [pausing_until_stop_of_run_id: paused_run]
      )

      proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

      for fields <- [
            %{key => wrong},
            %{field => wrong},
            %{key => expected, field => wrong},
            %{key => wrong, field => expected}
          ] do
        release = Map.put(attrs, :stop_proof, Map.merge(proof, fields))
        assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, release)
        assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run.run_id
        assert pausing_run_id(task_id) == paused_run
      end

      exact = Map.merge(proof, %{key => expected, field => expected})
      release = Map.put(attrs, :stop_proof, exact)
      assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, release)

      for fields <- [%{key => expected}, %{field => expected}, %{key => expected, field => expected}] do
        replay = %{release | stop_proof: Map.merge(proof, fields)}
        assert {:ok, %{released: true, replayed: true}} = WriterLock.release!(ctx.worktree, credential, replay)
      end

      assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil
      assert pausing_run_id(task_id) == nil
    end
  end

  test "release binds an atom-keyed proof receipt when the top-level receipt is omitted", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)

    attrs = %{
      run_id: run.run_id,
      claim_id: run.claim_id,
      generation: 1,
      runtime_epoch: 0,
      launch_id: "custom-launch",
      receipt_id: "custom-receipt"
    }

    assert {:ok, _} = WriterLock.acquire!(ctx.worktree, credential, attrs)

    proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      launch_id: attrs.launch_id,
      receipt_id: attrs.receipt_id
    }

    release = attrs |> Map.delete(:receipt_id) |> Map.put(:stop_proof, proof)
    wrong = %{release | stop_proof: %{proof | receipt_id: "different"}}
    assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, wrong)
    assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, release)
    assert {:ok, %{released: true, replayed: true}} = WriterLock.release!(ctx.worktree, credential, release)

    assert {:ok, %{released: true, replayed: true}} =
             WriterLock.release!(ctx.worktree, credential, Map.put(release, :receipt_id, ""))
  end

  test "release accepts nil optional proof fields but rejects a conflicting second spelling", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)
    claim(ctx.instance, ctx.worktree, run)

    proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      "launch_id" => nil,
      owner_session_id: nil,
      receipt_id: nil
    }

    release = %{run_id: run.run_id, claim_id: run.claim_id, generation: 1, runtime_epoch: 0, stop_proof: proof}
    conflicting = %{release | stop_proof: Map.put(proof, "receipt_id", "rcpt-" <> run.run_id)}
    assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, conflicting)
    assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, release)
    assert {:ok, %{released: true, replayed: true}} = WriterLock.release!(ctx.worktree, credential, release)
  end

  test "release rejects an explicit top-level owner_run_id that disagrees with run_id", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)
    claim(ctx.instance, ctx.worktree, run)
    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}
    release = %{run_id: run.run_id, claim_id: run.claim_id, generation: 1, runtime_epoch: 0, stop_proof: proof}

    for key <- [:owner_run_id, "owner_run_id"] do
      assert {:error, :ownership_lost} =
               WriterLock.release!(ctx.worktree, credential, Map.put(release, key, Ecto.UUID.generate()))
    end

    exact = Map.put(release, :owner_run_id, run.run_id)
    assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, exact)

    for owner_fields <- [%{}, %{owner_run_id: run.run_id}, %{"owner_run_id" => run.run_id}] do
      assert {:ok, %{released: true, replayed: true}} =
               WriterLock.release!(ctx.worktree, credential, Map.merge(release, owner_fields))
    end
  end

  for {location, spelling} <- [
        attrs: :atom,
        attrs: :string,
        attrs: :atom_nil_with_matching_string,
        attrs: :string_nil_with_matching_atom,
        stop_proof: :atom,
        stop_proof: :string
      ] do
    test "release rejects nil owner_run_id in #{location} (#{spelling}) without clearing the claim or pause", ctx do
      run = run(ctx.instance, ctx.user, ctx.room)
      credential = instance_credential(ctx.instance)
      claim(ctx.instance, ctx.worktree, run)
      fence = WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_fence
      task_id = task(ctx.project, ctx.user, %{host_instance_id: ctx.instance.id, worktree_id: ctx.worktree})
      paused_run = Ecto.UUID.dump!(run.run_id)

      Repo.update_all(from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
        set: [pausing_until_stop_of_run_id: paused_run]
      )

      proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}
      release = Map.merge(fence, %{"run_id" => run.run_id, "stop_proof" => proof})

      fields =
        case unquote(spelling) do
          :atom -> %{owner_run_id: nil}
          :string -> %{"owner_run_id" => nil}
          :atom_nil_with_matching_string -> %{"owner_run_id" => run.run_id, owner_run_id: nil}
          :string_nil_with_matching_atom -> %{"owner_run_id" => nil, owner_run_id: run.run_id}
        end

      invalid =
        case unquote(location) do
          :attrs -> Map.merge(release, fields)
          :stop_proof -> %{release | "stop_proof" => Map.merge(proof, fields)}
        end

      assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, invalid)
      assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run.run_id
      assert pausing_run_id(task_id) == paused_run

      assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, release)
      assert {:ok, %{released: true, replayed: true}} = WriterLock.release!(ctx.worktree, credential, release)
    end
  end

  for field <- [:owner_session_id, :launch_id, :receipt_id] do
    test "release rejects conflicting top-level spellings of #{field}", ctx do
      field = unquote(field)
      key = Atom.to_string(field)
      run = run(ctx.instance, ctx.user, ctx.room)
      credential = instance_credential(ctx.instance)
      claim(ctx.instance, ctx.worktree, run)
      fence = WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_fence
      expected = Map.fetch!(fence, key)

      proof =
        Map.merge(Map.take(fence, ["launch_id", "receipt_id"]), %{
          "wait_stopped" => true,
          "os_mechanism" => "windows_job_object"
        })

      attrs = Map.merge(fence, %{"run_id" => run.run_id, "stop_proof" => proof})
      contradictory = Map.merge(attrs, %{field => expected, key => "different"})
      assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, contradictory)
      assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run.run_id

      exact = Map.put(attrs, field, expected)
      assert {:ok, %{released: true, replayed: false}} = WriterLock.release!(ctx.worktree, credential, exact)
      assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, contradictory)
    end
  end

  test "HTTP release replays only the original fence when the proof omits it", ctx do
    local_id = String.duplicate("a", 64)
    worktree = worktree(ctx.instance, %{local_worktree_id: local_id})
    run = run(ctx.instance, ctx.user, ctx.room)
    claim(ctx.instance, worktree, run)
    path = "/api/v2/instances/#{ctx.instance.id}/worktree-claims/release"
    conn = send_bearer(ctx.conn, ctx.token)
    release = http_release(run, local_id)
    fence = WriterLock.fetch(ctx.instance.id, worktree).owner_fence

    released = json_post(conn, path, release)
    assert released.status == 200
    assert json_body(released)["state"] == "unclaimed"

    recorded = WriterLock.fetch(ctx.instance.id, worktree)
    assert recorded.owner_run_id == nil
    assert recorded.last_stop_proof == %{"run_id" => run.run_id, "fence" => fence, "stop_proof" => release["stop_proof"]}

    for {field, wrong} <- [
          {"generation", 2},
          {"runtime_epoch", 1},
          {"claim_id", Ecto.UUID.generate()},
          {"owner_session_id", "other-session"}
        ] do
      rejected = json_post(conn, path, Map.put(release, field, wrong))
      assert rejected.status == 409
      assert json_body(rejected)["error"] == "worktree_claim_conflict"
    end

    replay = json_post(conn, path, release)
    assert replay.status == 200
    assert json_body(replay) == json_body(released)
    assert WriterLock.fetch(ctx.instance.id, worktree) == recorded
  end

  test "a pre-upgrade bare release receipt rejects exact replay without being rewritten", ctx do
    local_id = String.duplicate("a", 64)
    worktree = worktree(ctx.instance, %{local_worktree_id: local_id})
    run = run(ctx.instance, ctx.user, ctx.room)
    release = http_release(run, local_id)

    # The old release committed and cleared the owner fence, but the daemon did not see the ACK.
    Repo.insert_all("worktree_claims", [
      %{
        instance_id: Ecto.UUID.dump!(ctx.instance.id),
        worktree_id: Ecto.UUID.dump!(worktree),
        last_stop_proof: release["stop_proof"],
        lock_version: 3
      }
    ])

    recorded = WriterLock.fetch(ctx.instance.id, worktree)
    attrs = Map.put(release, "run_id", run.run_id)

    assert {:error, :worktree_claim_not_owned} =
             WriterLock.release!(worktree, instance_credential(ctx.instance), attrs)

    conn = send_bearer(ctx.conn, ctx.token)
    rejected = json_post(conn, "/api/v2/instances/#{ctx.instance.id}/worktree-claims/release", release)
    assert rejected.status == 409
    assert json_body(rejected)["error"] == "worktree_claim_conflict"
    assert WriterLock.fetch(ctx.instance.id, worktree) == recorded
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

    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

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

  test "explicit nil cannot stand in for a required release identity under either spelling", ctx do
    run = run(ctx.instance, ctx.user, ctx.room)
    credential = instance_credential(ctx.instance)
    claim(ctx.instance, ctx.worktree, run)

    fence = WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_fence
    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}
    release = Map.merge(fence, %{"run_id" => run.run_id, "stop_proof" => proof})

    for field <- [:claim_id, :generation, :runtime_epoch] do
      key = Atom.to_string(field)

      for invalid <- [
            Map.put(release, key, nil),
            release |> Map.delete(key) |> Map.put(field, nil),
            Map.put(release, field, nil)
          ] do
        assert {:error, :invalid_fence} = WriterLock.release!(ctx.worktree, credential, invalid)
      end

      shadowed_nil = Map.merge(release, %{key => nil, field => Map.fetch!(release, key)})
      assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, shadowed_nil)
    end

    for invalid <- [
          Map.put(release, "run_id", nil),
          Map.put(release, :run_id, nil),
          release |> Map.delete("run_id") |> Map.put(:run_id, nil)
        ] do
      assert_raise ArgumentError, "invalid UUID nil", fn ->
        WriterLock.release!(ctx.worktree, credential, invalid)
      end
    end

    shadowed_nil = Map.merge(release, %{"run_id" => nil, run_id: run.run_id})
    assert {:error, :ownership_lost} = WriterLock.release!(ctx.worktree, credential, shadowed_nil)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == run.run_id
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
      set: [pausing_until_stop_of_run_id: Ecto.UUID.dump!(run1.run_id)]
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
    assert pausing_run_id(bound_task) == nil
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

  defp http_release(run, local_id) do
    %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => run.harness_session_id,
      "claim_id" => run.claim_id,
      "generation" => run.generation,
      "runtime_epoch" => run.runtime_epoch,
      "launch_id" => "launch-" <> run.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-" <> run.run_id,
        "receipt_id" => "rcpt-" <> run.run_id
      }
    }
  end

  defp pausing_run_id(task_id) do
    Repo.one(
      from(t in "tasks",
        where: t.id == type(^task_id, :binary_id),
        select: t.pausing_until_stop_of_run_id
      )
    )
  end
end
