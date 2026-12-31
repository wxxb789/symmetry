defmodule SymmetryControlWeb.VcsCustodyTest do
  @moduledoc "Isolated VCS publication custody: granted only by an operator, and dropped with the incarnation."
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.EntraStub
  alias SymmetryControl.Gdd.Grants

  @grant %{
    verified: true,
    provider: "github",
    principal: "symmetry-bot",
    credential_fingerprint: String.duplicate("a", 64)
  }
  @cleared %{
    isolated_vcs_custody_verified: false,
    isolated_vcs_provider: nil,
    isolated_vcs_principal: nil,
    isolated_vcs_credential_fingerprint: nil
  }
  @granted %{
    isolated_vcs_custody_verified: true,
    isolated_vcs_provider: "github",
    isolated_vcs_principal: "symmetry-bot",
    isolated_vcs_credential_fingerprint: String.duplicate("a", 64)
  }

  setup do
    user = Fixtures.user()
    %{user: user, automation: Fixtures.enroll(user, instance_kind: "automation")}
  end

  defp custody(instance_id), do: "instances" |> row!(id: instance_id) |> Map.take(Map.keys(@cleared))

  defp attest!(context, grant \\ @grant) do
    {:ok, _} = Accounts.attest_isolated_vcs_custody(context.automation.id, context.user.id, grant)
  end

  test "enrollment never grants custody, whatever the daemon declares", %{user: user} do
    declared = Map.merge(%{instance_kind: "automation"}, @granted)
    assert custody(Fixtures.enroll(user, declared).id) == @cleared
  end

  test "only an automation instance with a provider and principal can be attested", context do
    member = Fixtures.enroll(context.user)

    refusals = [
      {member.id, @grant, :automation_instance_required},
      {context.automation.id, %{verified: true}, :invalid_custody_attestation},
      {context.automation.id, %{@grant | provider: "gitlab"}, :invalid_custody_attestation},
      {context.automation.id, %{@grant | principal: "  "}, :invalid_custody_attestation},
      {context.automation.id, %{@grant | verified: "true"}, :invalid_custody_attestation},
      {context.automation.id, %{@grant | principal: String.duplicate("p", 256)}, :invalid_custody_attestation},
      {context.automation.id, %{@grant | credential_fingerprint: String.duplicate("A", 64)},
       :invalid_custody_attestation},
      {context.automation.id, %{@grant | credential_fingerprint: "SHA256:abc"}, :invalid_custody_attestation}
    ]

    for {instance_id, grant, reason} <- refusals do
      assert Accounts.attest_isolated_vcs_custody(instance_id, context.user.id, grant) == {:error, reason}, inspect(grant)
      assert custody(instance_id) == @cleared
    end

    attest!(context)
    assert custody(context.automation.id) == @granted

    attest!(context, %{verified: false})
    assert custody(context.automation.id) == @cleared
  end

  test "an admitted intent reports custody only while the admitted automation instance is attested", context do
    intent = %{task_id: Ecto.UUID.generate(), action_key: "action-key", admitted_instance_id: context.automation.id}

    unattested = Grants.attach_human_grant(intent)
    assert Map.take(unattested, Map.keys(@cleared)) == @cleared

    attest!(context)
    assert Map.take(Grants.attach_human_grant(intent), Map.keys(@cleared)) == @granted

    unadmitted = Grants.attach_human_grant(%{intent | admitted_instance_id: nil})
    assert Map.take(unadmitted, Map.keys(@cleared)) == @cleared
  end

  test "revocation clears custody, and re-enrollment clears stale columns again", context do
    attest!(context)
    :ok = Accounts.revoke_instance(context.automation.id, context.user.id)
    assert custody(context.automation.id) == @cleared

    update!("instances", [id: context.automation.id], @granted)

    proof = EntraStub.enrollment_token(%{"tid" => context.user.entra_tid, "oid" => context.user.entra_oid})

    attrs =
      Fixtures.instance_attrs(
        instance_kind: "automation",
        machine_fingerprint: context.automation.record.machine_fingerprint
      )

    assert {:ok, %{outcome: :issued}} = Accounts.re_enroll_instance(context.automation.id, proof, attrs)
    assert custody(context.automation.id) == @cleared
  end

  test "the attestation endpoint takes a closed request body", context do
    session = Fixtures.sign_in(context.user)
    path = "/api/v2/instances/#{context.automation.id}/vcs-custody-attestation"
    body = %{provider: "github", principal: "symmetry-bot", credential_fingerprint: @grant.credential_fingerprint}

    for field <- Map.keys(@granted) -- [:isolated_vcs_custody_verified] do
      response = session.raw_token |> as() |> json_post(path, Map.put(body, field, "symmetry-bot"))
      assert json_response(response, 400), "accepted #{field}"
    end

    assert custody(context.automation.id) == @cleared

    for invalid <- [%{principal: String.duplicate("p", 256)}, %{credential_fingerprint: String.duplicate("A", 64)}] do
      response = session.raw_token |> as() |> json_post(path, Map.merge(body, invalid))
      assert response.status in 400..499, "accepted #{inspect(invalid)}"
    end

    assert %{"isolated_vcs_custody_verified" => true, "isolated_vcs_principal" => "symmetry-bot"} =
             session.raw_token |> as() |> json_post(path, body) |> json_response(200)
  end
end
