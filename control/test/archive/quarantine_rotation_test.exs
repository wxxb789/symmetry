defmodule SymmetryControl.Archive.QuarantineRotationTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.QuarantineRemediationWorker
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do
    execution = World.new()
    run = World.run!(execution)
    name = Fixtures.unique("cred")
    credential_id = ArchiveWorld.team_credential!(name)
    {:ok, _} = ArchiveWorld.fetch_credential(execution, run, name)
    world = ArchiveWorld.of_execution(execution)

    {:ok, execution: execution, run: run, world: world, name: name, credential_id: credential_id}
  end

  defp rotation_required?(id), do: row!("team_credentials", id: id).rotation_required

  test "only credentials named or granted to overlapping runs are flagged", ctx do
    %{turn_ids: [managed]} = ArchiveWorld.session!(ctx.world, ["managed"], ArchiveWorld.managed_attrs(ctx.run))
    %{turn_ids: [adhoc, other]} = ArchiveWorld.session!(ctx.world, ["adhoc", "other"])
    named = Fixtures.unique("named")
    named_id = ArchiveWorld.team_credential!(named)

    assert {:ok, %{"rotation_flagged" => false, "flagged_credential_ids" => [], "revoked_lease_count" => 0}} =
             ArchiveWorld.quarantine(ctx.world, [adhoc])

    refute rotation_required?(ctx.credential_id)

    assert {:ok, %{"rotation_flagged" => true, "flagged_credential_ids" => [^named_id]}} =
             ArchiveWorld.quarantine(ctx.world, [other], %{"credential_names" => [named]})

    refute rotation_required?(ctx.credential_id)

    granted_id = ctx.credential_id

    assert {:ok, %{"flagged_credential_ids" => [^granted_id]}} =
             ArchiveWorld.quarantine(ctx.world, [managed])

    assert rotation_required?(ctx.credential_id)
  end

  test "rotation revokes live leases, even at the expiry instant, and alerts the operator", ctx do
    %{turn_ids: [turn_id]} =
      ArchiveWorld.session!(ctx.world, ["leak"], ArchiveWorld.managed_attrs(ctx.run))

    World.travel!(ctx.run, :expiry)

    assert {:ok, %{"revoked_lease_count" => 1}} = ArchiveWorld.quarantine(ctx.world, [turn_id])
    assert Accounts.authenticate_run(ctx.run.run_id, ctx.run.token) == {:error, :credential_invalid}

    assert %{"credential_ids" => [_], "revoked_lease_count" => 1, "turn_ids" => [^turn_id]} =
             row!("operator_alerts", kind: "credential_rotation_required", project_id: ctx.world.project_id).payload

    # A second, still-leased run cannot read the flagged secret either.
    other = World.new(project_id: ctx.execution.project_id, user: ctx.execution.user, instance: ctx.execution.instance)
    run = World.run!(other)
    assert ArchiveWorld.fetch_credential(other, run, ctx.name) == {:error, :credential_rotation_required}
  end

  test "a remediation left pending by a crash is applied once and replays its counts", ctx do
    %{turn_ids: [turn_id]} =
      ArchiveWorld.session!(ctx.world, ["leak"], ArchiveWorld.managed_attrs(ctx.run))

    remediation_id =
      insert!("quarantine_remediations", %{
        team_id: Fixtures.team().id,
        affected_project_ids: [Ecto.UUID.dump!(ctx.world.project_id)],
        turn_ids: [Ecto.UUID.dump!(turn_id)],
        credential_ids: [Ecto.UUID.dump!(ctx.credential_id)]
      })

    job = %Oban.Job{args: %{"remediation_id" => remediation_id}}
    assert QuarantineRemediationWorker.perform(job) == :ok
    assert rotation_required?(ctx.credential_id)
    version = row!("team_credentials", id: ctx.credential_id).lock_version

    assert QuarantineRemediationWorker.perform(job) == :ok
    assert row!("team_credentials", id: ctx.credential_id).lock_version == version

    assert Quarantine.apply_remediation(remediation_id) ==
             {:ok, %{flagged_count: 1, credential_ids: [ctx.credential_id], revoked_lease_count: 1}}

    assert count("operator_alerts", project_id: ctx.world.project_id) == 1
  end

  test "a completed remediation replays what it did, not what was planned", ctx do
    remediation_id =
      insert!("quarantine_remediations", %{
        team_id: Fixtures.team().id,
        credential_ids: [Ecto.UUID.dump!(ctx.credential_id)],
        status: "completed"
      })

    assert Quarantine.apply_remediation(remediation_id) ==
             {:ok, %{flagged_count: 0, credential_ids: [], revoked_lease_count: 0}}

    refute rotation_required?(ctx.credential_id)
  end

  test "the redaction transaction enqueues the recovery job", ctx do
    %{turn_ids: [turn_id]} =
      ArchiveWorld.session!(ctx.world, [Archive.turn(1, "leak")], ArchiveWorld.managed_attrs(ctx.run))

    {:ok, _} = ArchiveWorld.quarantine(ctx.world, [turn_id])

    assert [%{id: remediation_id, status: "completed"}] =
             rows("quarantine_remediations", team_id: Fixtures.team().id)

    assert Enum.any?(rows("oban_jobs"), &(&1.args["remediation_id"] == remediation_id))
  end
end
