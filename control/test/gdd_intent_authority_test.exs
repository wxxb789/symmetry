defmodule SymmetryControl.Gdd.IntentAuthorityTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Gdd
  alias SymmetryControl.Repo

  @subject "0123456789abcdef0123456789abcdef01234567"
  @policy :binary.copy(<<7>>, 32)

  setup do
    alice = user(%{"email" => "alice@example.com"})
    project = project()
    {instance, _token} = instance(alice)
    bundle_id = bundle_revision()

    task =
      task(project, alice, %{
        execution_mode: "gdd",
        mode_generation: 1,
        title: "GDD intent task",
        host_instance_id: instance.id
      })

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(bundle_id)]
    )

    room = workroom(project, %{task_id: task})

    %{alice: alice, project: project, instance: instance, task: task, room: room, bundle_id: bundle_id}
  end

  test "P0-1: intent creation requires a same-team host or active agent-run instance", ctx do
    assert {:ok, _intent, :created} = Gdd.create_intent(base(ctx, "review"), instance_cred(ctx))

    {peer, _token} = instance(ctx.alice)

    run(peer, ctx.alice, ctx.room, %{
      task_id: ctx.task,
      kind: "gdd_stage",
      disposition: "stage",
      access_mode: "readonly"
    })

    assert {:ok, _intent, :created} = Gdd.create_intent(base(ctx, "gates"), instance_cred(%{ctx | instance: peer}))

    {idle, _token} = instance(ctx.alice)
    assert {:error, :unauthorized} = Gdd.create_intent(base(ctx, "review"), instance_cred(%{ctx | instance: idle}))

    other_team_id = Ecto.UUID.generate()
    now = DateTime.utc_now()

    Repo.insert_all("teams", [
      %{
        id: Ecto.UUID.dump!(other_team_id),
        slug: "other-team-#{System.unique_integer([:positive])}",
        name: "Other Team",
        allowed_tenant_ids: ["99999999-9999-9999-9999-999999999999"],
        inserted_at: now,
        updated_at: now
      }
    ])

    outsider = user(%{"email" => "outsider-gdd@other.example"})

    Repo.update_all(
      from(u in "users", where: u.id == type(^outsider.id, :binary_id)),
      set: [team_id: Ecto.UUID.dump!(other_team_id)]
    )

    {cross_team, _token} = instance(outsider)

    assert {:error, :unauthorized} =
             Gdd.create_intent(base(ctx, "review"), instance_cred(%{ctx | instance: cross_team}))

    assert {:error, :unauthorized_credential_class} =
             Gdd.create_intent(base(ctx, "review"), %Credential{kind: :user_session, user_id: ctx.alice.id})
  end

  defp base(ctx, stage) do
    %{
      task_id: ctx.task,
      mode_generation: 1,
      stage: stage,
      subject_commit_oid: @subject,
      contract_rev: 1,
      check_policy_sha256: @policy,
      bundle_revision_id: ctx.bundle_id
    }
  end

  defp instance_cred(ctx), do: %Credential{kind: :instance_token, instance_id: ctx.instance.id}
end
