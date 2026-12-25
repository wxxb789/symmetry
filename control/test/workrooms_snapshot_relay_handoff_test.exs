defmodule SymmetryControl.Workrooms.SnapshotRelayHandoffTest do
  @moduledoc """
  Goal 0034e: executable Snapshot Relay staging, consent, reservation, and readback handoff.

  Cases drive the production `Workrooms.SnapshotRelay` interfaces and `Worktrees.WriterLock`
  reservation fence on PostgreSQL 18. Every case asserts the authoritative `tasks` host and
  worktree binding, the durable `worktree_relay_transfers` row, and the claim/reservation
  state, never diagnostic text.
  """

  use SymmetryControl.DataCase, async: false
  use ExUnitProperties

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Worktrees.WriterLock

  @candidate String.duplicate("a", 40)
  @other_candidate String.duplicate("b", 40)
  @manifest_sha String.duplicate("c", 64)
  @other_manifest_sha String.duplicate("d", 64)
  @t0 ~U[2026-12-25 00:00:00.000000Z]
  @ttl_seconds 120

  setup do
    alice = user(%{"email" => "alice@example.com"})
    bob = user(%{"email" => "bob@example.com"})
    project = project()
    {inst_a, _token_a} = instance(alice)
    {inst_b, _token_b} = instance(bob)
    wt_a = worktree(inst_a, %{local_worktree_id: "wt-relay-a"})
    wt_b = worktree(inst_b, %{local_worktree_id: "wt-relay-b"})
    wt_b_spare = worktree(inst_b, %{local_worktree_id: "wt-relay-b-spare"})
    task = task(project, alice, %{host_instance_id: inst_a.id, worktree_id: wt_a})
    room = workroom(project, %{task_id: task})

    Clock.put_test_time(@t0)

    %{
      alice: alice,
      bob: bob,
      project: project,
      inst_a: inst_a,
      inst_b: inst_b,
      wt_a: wt_a,
      wt_b: wt_b,
      wt_b_spare: wt_b_spare,
      task: task,
      room: room
    }
  end

  test "staging binds the candidate, manifest, destination, and expiry on a free source worktree", ctx do
    host_binding = task_binding(ctx)
    claims_before = claim_rows(ctx)

    assert {:ok, staged} =
             stage(ctx, %{
               candidate_oid: @candidate,
               file_manifest_sha256: @manifest_sha,
               target_instance_id: ctx.inst_b.id,
               manifest: %{"files" => [%{"path" => "tracked.txt"}]},
               ttl_seconds: @ttl_seconds
             })

    assert staged["state"] == "staged"
    assert staged["candidate_oid"] == @candidate
    assert staged["file_manifest_sha256"] == @manifest_sha
    assert staged["target_instance_id"] == ctx.inst_b.id

    row = transfer_row(staged["transfer_id"])
    assert row.task_id == ctx.task
    assert row.source_instance_id == ctx.inst_a.id
    assert row.source_worktree_id == ctx.wt_a
    assert row.target_instance_id == ctx.inst_b.id
    assert row.state == "staged"
    assert row.expires_at == DateTime.shift(@t0, second: @ttl_seconds)
    assert row.manifest == %{"files" => [%{"path" => "tracked.txt"}]}

    assert {:ok, readback} = SnapshotRelay.get_transfer(staged["transfer_id"], instance_credential(ctx.inst_b))
    assert readback["state"] == "staged"
    assert readback["consented"] == false
    assert readback["source_local_worktree_id"] == "wt-relay-a"
    assert readback["expires_at"] == DateTime.to_iso8601(DateTime.shift(@t0, second: @ttl_seconds))

    # Malformed candidates, manifests, and destinations never create a transfer row.
    assert {:error, :invalid_candidate_oid} = stage(ctx, %{candidate_oid: "not-an-oid"})
    assert {:error, :invalid_manifest_digest} = stage(ctx, %{file_manifest_sha256: "short"})
    assert {:error, :invalid_target_instance} = stage(ctx, %{target_instance_id: "nope"})
    assert transfer_count(ctx) == 1
    assert task_binding(ctx) == host_binding
    assert claim_rows(ctx) == claims_before
    refute WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a)
    refute WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b)

    # Only the bound source instance may stage, and only while its physical claim is free.
    assert {:error, :host_instance_mismatch} = stage(ctx, %{source: ctx.inst_b})

    run = run(ctx.inst_a, ctx.alice, ctx.room, %{task_id: ctx.task, access_mode: "writer"})
    claim(ctx.inst_a, ctx.wt_a, run)
    assert {:error, :worktree_claimed} = stage(ctx)
    assert transfer_count(ctx) == 1
    assert task_binding(ctx) == host_binding
    assert length(claim_rows(ctx)) == length(claims_before) + 1
    refute WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a)
    refute WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b)
  end

  test "consent binds exactly the staged candidate, manifest, destination, and expiry", ctx do
    host_binding = task_binding(ctx)
    transfer_id = staged_id(ctx)

    assert {:error, :relay_candidate_mismatch} =
             SnapshotRelay.consent(transfer_id, user_credential(ctx.alice), %{
               candidate_oid: @other_candidate,
               file_manifest_sha256: @manifest_sha,
               target_instance_id: ctx.inst_b.id
             })

    assert {:error, :relay_candidate_mismatch} =
             SnapshotRelay.consent(transfer_id, user_credential(ctx.alice), %{
               candidate_oid: @candidate,
               file_manifest_sha256: @other_manifest_sha,
               target_instance_id: ctx.inst_b.id
             })

    assert {:error, :relay_candidate_mismatch} =
             SnapshotRelay.consent(transfer_id, user_credential(ctx.alice), %{
               candidate_oid: @candidate,
               file_manifest_sha256: @manifest_sha,
               target_instance_id: ctx.inst_a.id
             })

    assert transfer_row(transfer_id).state == "staged"
    assert task_binding(ctx) == host_binding
    refute WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a)
    refute WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b)

    # The driver seat, not mere membership, authorizes consent.
    assert {:error, :driver_required} =
             SnapshotRelay.consent(transfer_id, user_credential(ctx.bob), %{
               candidate_oid: @candidate,
               file_manifest_sha256: @manifest_sha,
               target_instance_id: ctx.inst_b.id
             })

    assert {:ok, consented} =
             SnapshotRelay.consent(transfer_id, user_credential(ctx.alice), %{
               candidate_oid: @candidate,
               file_manifest_sha256: @manifest_sha,
               target_instance_id: ctx.inst_b.id
             })

    assert consented.state == "consented"
    assert consented.event["kind"] == "relay_state"
    assert consented.event["payload"]["candidate_oid"] == @candidate
    assert consented.event["payload"]["file_manifest_sha256"] == @manifest_sha

    stored = transfer_row(transfer_id)
    assert stored.state == "consented"
    assert stored.consented_by_user_id == ctx.alice.id
    assert stored.consented_at == @t0

    assert {:ok, replay} =
             SnapshotRelay.consent(transfer_id, user_credential(ctx.alice), %{
               candidate_oid: @candidate,
               file_manifest_sha256: @manifest_sha,
               target_instance_id: ctx.inst_b.id
             })

    assert replay.replayed == true
    assert replay.state == "consented"
    assert task_binding(ctx) == host_binding
    refute WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a)
    refute WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b)

    # Expiry is judged against the frozen clock: exact binding cannot revive a stale consent.
    expired_id = staged_id(ctx)
    Clock.put_test_time(DateTime.shift(@t0, second: @ttl_seconds + 1))

    assert {:error, :relay_consent_expired} =
             SnapshotRelay.consent(expired_id, user_credential(ctx.alice), %{
               candidate_oid: @candidate,
               file_manifest_sha256: @manifest_sha,
               target_instance_id: ctx.inst_b.id
             })

    assert {:ok, expired_readback} = SnapshotRelay.get_transfer(expired_id, instance_credential(ctx.inst_b))
    assert expired_readback["state"] == "expired"
    assert expired_readback["consented"] == false
    assert task_binding(ctx) == host_binding
    refute WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a)
    refute WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b)
  end

  test "reservation must precede transfer and records the verified destination worktree", ctx do
    transfer_id = consented_id(ctx)

    assert {:error, :relay_consent_required} =
             SnapshotRelay.complete_transfer(transfer_id, instance_credential(ctx.inst_b), %{
               verified_candidate_oid: @candidate,
               verified_manifest_sha256: @manifest_sha,
               target_worktree_id: ctx.wt_b
             })

    assert {:error, :unauthorized} =
             SnapshotRelay.reserve_transfer(transfer_id, instance_credential(ctx.inst_a), %{
               target_worktree_id: ctx.wt_a
             })

    assert {:error, :worktree_not_found} =
             SnapshotRelay.reserve_transfer(transfer_id, instance_credential(ctx.inst_b), %{
               target_worktree_id: ctx.wt_a
             })

    assert {:ok, reserved} =
             SnapshotRelay.reserve_transfer(transfer_id, instance_credential(ctx.inst_b), %{
               target_worktree_id: ctx.wt_b
             })

    assert reserved["replayed"] == false
    assert reserved["state"] == "reserved"
    assert reserved["target_worktree_id"] == ctx.wt_b

    stored = transfer_row(transfer_id)
    assert stored.state == "reserved"
    assert stored.verified_target_worktree_id == ctx.wt_b
    assert stored.completed_at == nil

    assert WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a)
    assert WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b)

    assert {:ok, reserved_readback} = SnapshotRelay.get_transfer(transfer_id, instance_credential(ctx.inst_b))
    assert reserved_readback["state"] == "reserved"
    assert reserved_readback["consented"] == true
    assert reserved_readback["verified_target_worktree_id"] == ctx.wt_b

    assert {:ok, replay} =
             SnapshotRelay.reserve_transfer(transfer_id, instance_credential(ctx.inst_b), %{
               target_worktree_id: ctx.wt_b
             })

    assert replay["replayed"] == true
    assert replay["state"] == "reserved"

    # The authoritative task binding is still the source host until destination readback commits.
    assert task_binding(ctx) == {ctx.inst_a.id, ctx.wt_a}
  end

  test "a reserved destination worktree refuses the transfer and keeps the task binding", ctx do
    wctx = fresh_world(ctx)
    transfer_id = consented_id(wctx)

    # A different task physically owns the destination worktree, so a writer claim
    # produced through the daemon seam blocks the reservation.
    other_task = task(wctx.project, ctx.bob, %{host_instance_id: wctx.inst_b.id, worktree_id: wctx.wt_b})
    other_room = workroom(wctx.project, %{task_id: other_task})
    run = run(wctx.inst_b, ctx.bob, other_room, %{task_id: other_task, access_mode: "writer"})
    claim(wctx.inst_b, wctx.wt_b, run)

    assert {:error, :worktree_claimed} =
             SnapshotRelay.reserve_transfer(transfer_id, instance_credential(wctx.inst_b), %{
               target_worktree_id: wctx.wt_b
             })

    assert transfer_row(transfer_id).state == "consented"
    assert task_binding(wctx) == {wctx.inst_a.id, wctx.wt_a}
    refute WriterLock.reserved?(wctx.inst_a.id, wctx.wt_a)
    refute WriterLock.reserved?(wctx.inst_b.id, wctx.wt_b)
    assert [claim] = claim_rows(wctx)
    assert claim.owner_run_id == run.run_id
  end

  test "must-fail: changed candidate, manifest, destination, or readback never rebinds the host", ctx do
    transfer_id = reserved_id(ctx)
    host_before = task_binding(ctx)
    claims_before = claim_rows(ctx)

    assert {:error, :relay_candidate_mismatch} = complete(ctx, transfer_id, %{verified_candidate_oid: @other_candidate})
    assert refused_binding(ctx, transfer_id, host_before, claims_before)

    assert {:error, :relay_candidate_mismatch} =
             complete(ctx, transfer_id, %{verified_manifest_sha256: @other_manifest_sha})

    assert refused_binding(ctx, transfer_id, host_before, claims_before)

    assert {:error, :worktree_not_found} = complete(ctx, transfer_id, %{target_worktree_id: ctx.wt_b_spare})
    assert refused_binding(ctx, transfer_id, host_before, claims_before)

    assert {:error, :invalid_manifest_digest} = complete(ctx, transfer_id, %{verified_manifest_sha256: nil})
    assert refused_binding(ctx, transfer_id, host_before, claims_before)

    # Only the destination instance may complete; the source host is refused even with the
    # exact candidate and manifest readback.
    assert {:error, :unauthorized} = complete_as(ctx, transfer_id, ctx.inst_a)
    assert refused_binding(ctx, transfer_id, host_before, claims_before)

    assert {:ok, completed} = complete(ctx, transfer_id)
    assert completed.state == "transferred"
    assert completed.candidate_oid == @candidate

    assert task_binding(ctx) == {ctx.inst_b.id, ctx.wt_b}

    stored = transfer_row(transfer_id)
    assert stored.state == "transferred"
    assert stored.verified_target_worktree_id == ctx.wt_b
    assert stored.completed_at == Clock.now()

    assert {:ok, readback} = SnapshotRelay.get_transfer(transfer_id, instance_credential(ctx.inst_b))
    assert readback["state"] == "transferred"
    assert readback["consented"] == false
    assert readback["verified_target_worktree_id"] == ctx.wt_b
    assert readback["candidate_oid"] == @candidate
    assert readback["file_manifest_sha256"] == @manifest_sha

    assert {:ok, replay} = complete(ctx, transfer_id)
    assert replay.replayed == true
    assert replay.state == "transferred"
    refute WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a)
    refute WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b)
  end

  test "expired consent never rebinds the host and reconciles through rollback ordering", ctx do
    transfer_id = reserved_id(ctx)
    host_before = task_binding(ctx)

    Clock.put_test_time(DateTime.shift(@t0, second: @ttl_seconds + 1))

    assert {:error, :relay_consent_expired} = complete(ctx, transfer_id)
    assert refused_binding(ctx, transfer_id, host_before, [])

    # A reservation never jumps straight to aborted.
    assert {:error, :relay_invalid_state} =
             SnapshotRelay.reconcile_transfer(transfer_id, instance_credential(ctx.inst_b), %{
               rollback_completed: true
             })

    assert transfer_row(transfer_id).state == "reserved"

    assert {:ok, rolling_back} = SnapshotRelay.reconcile_transfer(transfer_id, instance_credential(ctx.inst_b), %{})
    assert rolling_back["state"] == "rolling_back"
    assert transfer_row(transfer_id).state == "rolling_back"

    assert {:ok, aborted} =
             SnapshotRelay.reconcile_transfer(transfer_id, instance_credential(ctx.inst_b), %{
               rollback_completed: true
             })

    assert aborted["state"] == "aborted"
    assert transfer_row(transfer_id).state == "aborted"
    refute WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a)
    refute WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b)
    assert task_binding(ctx) == host_before

    assert {:ok, aborted_replay} = SnapshotRelay.reconcile_transfer(transfer_id, instance_credential(ctx.inst_b), %{})
    assert aborted_replay["state"] == "aborted"

    # A transferred relay is never reconciled back into a rollback.
    completed_id = reserved_id(ctx)
    assert {:ok, %{state: "transferred"}} = complete(ctx, completed_id)
    assert task_binding(ctx) == {ctx.inst_b.id, ctx.wt_b}

    assert {:ok, transferred} =
             SnapshotRelay.reconcile_transfer(completed_id, instance_credential(ctx.inst_b), %{
               rollback_completed: true
             })

    assert transferred["state"] == "transferred"
    assert task_binding(ctx) == {ctx.inst_b.id, ctx.wt_b}
  end

  test "a former-host writer report is denied after a rebind and changes no task or claim state", ctx do
    transfer_id = reserved_id(ctx)
    assert {:ok, %{state: "transferred"}} = complete(ctx, transfer_id)
    assert task_binding(ctx) == {ctx.inst_b.id, ctx.wt_b}

    transfer_before = transfer_row(transfer_id)
    assert transfer_before.state == "transferred"
    assert transfer_before.verified_target_worktree_id == ctx.wt_b
    assert transfer_before.completed_at

    stale_run =
      run(ctx.inst_a, ctx.alice, ctx.room, %{
        task_id: ctx.task,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer"
      })

    task_before = task_row(ctx)
    claims_before = claim_rows(ctx)
    assert claims_before == []

    diff_attrs = %{
      run_id: stale_run.run_id,
      worktree_id: ctx.wt_a,
      local_worktree_id: "wt-relay-a",
      launch_id: "launch-" <> stale_run.run_id,
      receipt_id: "rcpt-" <> stale_run.run_id,
      claim_id: stale_run.claim_id,
      generation: stale_run.generation,
      runtime_epoch: stale_run.runtime_epoch,
      head: String.duplicate("e", 40),
      branch: "main",
      dirty: false,
      changed_paths: 1,
      diff_stat: "1 file changed"
    }

    assert {:error, :host_instance_mismatch} =
             SnapshotRelay.report_diff_projection(ctx.task, instance_credential(ctx.inst_a), diff_attrs)

    assert task_row(ctx) == task_before
    assert transfer_row(transfer_id) == transfer_before
    assert claim_rows(ctx) == claims_before

    assert Repo.all(from(w in "worktrees", where: w.id == type(^ctx.wt_a, :binary_id), select: w.diff_projection)) ==
             [nil]

    assert Repo.all(from(w in "worktrees", where: w.id == type(^ctx.wt_b, :binary_id), select: w.diff_projection)) ==
             [nil]
  end

  @tag timeout: 240_000
  test "generated completion mutations never rebind and only exact destination readback does", ctx do
    check all(
            mutations <-
              list_of(member_of([:candidate, :manifest, :destination, :missing_manifest, :foreign_instance]),
                min_length: 1,
                max_length: 4
              ),
            max_runs: 12
          ) do
      wctx = fresh_world(ctx)
      transfer_id = reserved_id(wctx)
      host_before = task_binding(wctx)

      Enum.each(mutations, fn mutation ->
        {attrs, expected_error, instance} =
          case mutation do
            :candidate -> {%{verified_candidate_oid: @other_candidate}, :relay_candidate_mismatch, wctx.inst_b}
            :manifest -> {%{verified_manifest_sha256: @other_manifest_sha}, :relay_candidate_mismatch, wctx.inst_b}
            :destination -> {%{target_worktree_id: wctx.wt_b_spare}, :worktree_not_found, wctx.inst_b}
            :missing_manifest -> {%{verified_manifest_sha256: nil}, :invalid_manifest_digest, wctx.inst_b}
            :foreign_instance -> {%{}, :unauthorized, wctx.inst_a}
          end

        assert {:error, ^expected_error} = complete_as(wctx, transfer_id, instance, attrs)
        assert task_binding(wctx) == host_before
        assert transfer_row(transfer_id).state == "reserved"
        assert WriterLock.reserved?(wctx.inst_a.id, wctx.wt_a)
        assert WriterLock.reserved?(wctx.inst_b.id, wctx.wt_b)
        assert claim_rows(wctx) == []

        assert {:ok, readback} = SnapshotRelay.get_transfer(transfer_id, instance_credential(wctx.inst_b))
        assert readback["state"] == "reserved"
        assert readback["verified_target_worktree_id"] == wctx.wt_b
      end)

      assert {:ok, %{state: "transferred"}} = complete(wctx, transfer_id)
      assert task_binding(wctx) == {wctx.inst_b.id, wctx.wt_b}
      assert transfer_row(transfer_id).state == "transferred"
    end
  end

  # ---------------------------------------------------------------------------
  # Read models
  # ---------------------------------------------------------------------------

  defp task_binding(ctx) do
    from(t in "tasks",
      where: t.id == type(^ctx.task, :binary_id),
      select: {t.host_instance_id, t.worktree_id}
    )
    |> Repo.one!()
    |> then(fn {host, worktree} -> {UUID.string(host), UUID.string(worktree)} end)
  end

  defp task_row(ctx) do
    Repo.one!(
      from(t in "tasks",
        where: t.id == type(^ctx.task, :binary_id),
        select: %{host_instance_id: t.host_instance_id, worktree_id: t.worktree_id, updated_at: t.updated_at}
      )
    )
  end

  defp claim_rows(ctx) do
    from(c in "worktree_claims",
      where: c.worktree_id == type(^ctx.wt_a, :binary_id) or c.worktree_id == type(^ctx.wt_b, :binary_id),
      order_by: [asc: c.worktree_id],
      select: %{
        instance_id: c.instance_id,
        worktree_id: c.worktree_id,
        owner_run_id: c.owner_run_id,
        fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
        owner_fence: c.owner_fence
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        row
        | instance_id: UUID.string(row.instance_id),
          worktree_id: UUID.string(row.worktree_id),
          owner_run_id: UUID.string(row.owner_run_id),
          fenced_until_stop_of_run_id: UUID.string(row.fenced_until_stop_of_run_id)
      }
    end)
  end

  defp transfer_row(transfer_id) do
    from(t in "worktree_relay_transfers",
      where: t.id == type(^transfer_id, :binary_id),
      select: %{
        task_id: t.task_id,
        source_instance_id: t.source_instance_id,
        source_worktree_id: t.source_worktree_id,
        target_instance_id: t.target_instance_id,
        candidate_oid: t.candidate_oid,
        file_manifest_sha256: t.file_manifest_sha256,
        manifest: t.manifest,
        state: t.state,
        consented_by_user_id: t.consented_by_user_id,
        consented_at: t.consented_at,
        expires_at: t.expires_at,
        verified_target_worktree_id: t.verified_target_worktree_id,
        completed_at: t.completed_at
      }
    )
    |> Repo.one!()
    |> then(fn row ->
      %{
        row
        | task_id: UUID.string(row.task_id),
          source_instance_id: UUID.string(row.source_instance_id),
          source_worktree_id: UUID.string(row.source_worktree_id),
          target_instance_id: UUID.string(row.target_instance_id),
          consented_by_user_id: UUID.string(row.consented_by_user_id),
          verified_target_worktree_id: UUID.string(row.verified_target_worktree_id)
      }
    end)
  end

  defp transfer_count(ctx) do
    Repo.one!(from(t in "worktree_relay_transfers", where: t.task_id == type(^ctx.task, :binary_id), select: count(t.id)))
  end

  defp refused_binding(ctx, transfer_id, host_before, claims_before) do
    row = transfer_row(transfer_id)

    task_binding(ctx) == host_before and row.state == "reserved" and
      row.verified_target_worktree_id == ctx.wt_b and
      WriterLock.reserved?(ctx.inst_a.id, ctx.wt_a) and
      WriterLock.reserved?(ctx.inst_b.id, ctx.wt_b) and claim_rows(ctx) == claims_before
  end

  # ---------------------------------------------------------------------------
  # Production-seam drivers
  # ---------------------------------------------------------------------------

  defp stage(ctx, overrides \\ %{}) do
    instance = Map.get(overrides, :source, ctx.inst_a)

    attrs =
      Map.merge(
        %{
          candidate_oid: @candidate,
          file_manifest_sha256: @manifest_sha,
          target_instance_id: ctx.inst_b.id,
          manifest: %{},
          ttl_seconds: @ttl_seconds
        },
        Map.delete(overrides, :source)
      )

    SnapshotRelay.stage_candidate(ctx.task, instance_credential(instance), attrs)
  end

  defp staged_id(ctx) do
    assert {:ok, staged} = stage(ctx)
    staged["transfer_id"]
  end

  defp consented_id(ctx) do
    transfer_id = staged_id(ctx)

    assert {:ok, %{state: "consented"}} =
             SnapshotRelay.consent(transfer_id, user_credential(ctx.alice), %{
               candidate_oid: @candidate,
               file_manifest_sha256: @manifest_sha,
               target_instance_id: ctx.inst_b.id
             })

    transfer_id
  end

  defp reserved_id(ctx) do
    transfer_id = consented_id(ctx)

    assert {:ok, %{"state" => "reserved"}} =
             SnapshotRelay.reserve_transfer(transfer_id, instance_credential(ctx.inst_b), %{
               target_worktree_id: ctx.wt_b
             })

    transfer_id
  end

  defp complete(ctx, transfer_id, overrides \\ %{}) do
    complete_as(ctx, transfer_id, ctx.inst_b, overrides)
  end

  defp complete_as(ctx, transfer_id, instance, overrides \\ %{}) do
    attrs =
      Map.merge(
        %{verified_candidate_oid: @candidate, verified_manifest_sha256: @manifest_sha, target_worktree_id: ctx.wt_b},
        overrides
      )

    SnapshotRelay.complete_transfer(transfer_id, instance_credential(instance), attrs)
  end

  defp fresh_world(ctx) do
    wt_a = worktree(ctx.inst_a, %{local_worktree_id: "wt-relay-#{System.unique_integer([:positive])}"})
    wt_b = worktree(ctx.inst_b, %{local_worktree_id: "wt-relay-dst-#{System.unique_integer([:positive])}"})
    wt_b_spare = worktree(ctx.inst_b, %{local_worktree_id: "wt-relay-spare-#{System.unique_integer([:positive])}"})
    task = task(ctx.project, ctx.alice, %{host_instance_id: ctx.inst_a.id, worktree_id: wt_a})
    room = workroom(ctx.project, %{task_id: task})

    Map.merge(ctx, %{task: task, room: room, wt_a: wt_a, wt_b: wt_b, wt_b_spare: wt_b_spare})
  end
end
