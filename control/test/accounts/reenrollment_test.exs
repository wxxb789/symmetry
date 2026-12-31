defmodule SymmetryControlWeb.ReenrollmentTest do
  @moduledoc "A revoked instance returns only through explicit re-enrollment, as a new incarnation."
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.EntraStub
  alias SymmetryControl.Runs

  setup do
    user = Fixtures.user()
    %{user: user, instance: Fixtures.enroll(user)}
  end

  defp enroll(context, path, kind \\ "member") do
    body =
      [instance_kind: kind, machine_fingerprint: context.instance.record.machine_fingerprint]
      |> Fixtures.instance_attrs()
      |> Map.merge(%{
        schema_version: "symmetry.v2.enroll_request",
        access_token: EntraStub.enrollment_token(%{"tid" => context.user.entra_tid, "oid" => context.user.entra_oid})
      })

    json_post(api_conn(), path, body)
  end

  defp re_enroll(context), do: enroll(context, "/api/v2/instances/#{context.instance.id}/re-enroll")

  defp revoke!(context), do: :ok = Accounts.revoke_instance(context.instance.id, context.user.id)

  defp settle(token, run) do
    token
    |> as()
    |> json_put(
      "/api/v2/runs/#{run.run_id}/terminal/late-terminal",
      World.terminal_body(run, "late-terminal", "succeeded")
    )
  end

  test "a live instance cannot be re-enrolled or change its trust class", context do
    assert %{"error" => "instance_not_revoked"} = context |> re_enroll() |> json_response(409)

    assert %{"error" => "instance_kind_conflict"} =
             context |> enroll("/api/v2/instances/enroll", "automation") |> json_response(409)
  end

  test "plain enrollment never resurrects a revoked instance; re-enrollment restores the same id", context do
    revoke!(context)

    assert %{"error" => "instance_revoked"} = context |> enroll("/api/v2/instances/enroll") |> json_response(409)
    assert row!("instances", id: context.instance.id).revoked_at

    assert %{"instance_id" => id} = context |> re_enroll() |> json_response(201)
    assert id == context.instance.id
    refute row!("instances", id: id).revoked_at
  end

  test "re-enrollment never revives prior recall or run credentials", context do
    world = World.new(user: context.user, instance: context.instance)
    recall = Fixtures.recall(context.instance)
    run = World.run!(world)

    revoke!(context)
    assert context |> re_enroll() |> json_response(201)

    assert {:error, :credential_revoked} = Accounts.authenticate_recall(recall.token)
    assert {:error, :credential_invalid} = Accounts.authenticate_run(run.run_id, run.token)

    progress = %{claim_id: run.claim_id, observed_room_seq: 1}
    assert {:error, :unauthorized} = Runs.record_progress(run.run_id, progress, run.credential)
  end

  test "re-enrollment never reopens terminal settlement", context do
    world = World.new(user: context.user, instance: context.instance)
    forfeited = World.run!(world)
    expired_at = DateTime.shift(DateTime.utc_now(), hour: -2)
    update!("leases", [run_id: forfeited.run_id], expires_at: expired_at)

    revoke!(context)
    %{"instance_token" => token} = context |> re_enroll() |> json_response(201)

    assert %{"error" => "terminal_already_settled"} = token |> settle(forfeited) |> json_response(409)
    assert DateTime.compare(World.lease_expires_at(forfeited), expired_at) != :gt

    {:ok, credential} = Accounts.authenticate_instance(token)
    fresh = World.new(user: context.user, instance: %{context.instance | token: token, credential: credential})
    run = World.run!(fresh)
    World.travel!(run, :past_grace)

    assert %{"error" => "terminal_grace_expired"} = token |> settle(run) |> json_response(409)
  end
end
