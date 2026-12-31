defmodule SymmetryControl.Accounts.GroupPolicyTest do
  @moduledoc "async: false because the required group is global application env."
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Accounts.EntraVerifier
  alias SymmetryControl.EntraStub

  @group "99999999-9999-9999-9999-999999999999"

  setup do
    EntraStub.ensure_jwks!()
    put_env(:entra, Keyword.put(Application.fetch_env!(:symmetry_control, :entra), :required_group_id, @group))
  end

  test "a required group fails closed on absence and on anything that cannot be resolved" do
    cases = [
      {%{"groups" => [@group, "other"]}, :ok},
      {%{"groups" => [@group], "hasgroups" => false, "_claim_names" => %{}}, :ok},
      {%{}, :group_required},
      {%{"groups" => ["other"]}, :group_required},
      {%{"groups" => @group}, :group_claim_unresolved},
      {%{"groups" => [@group, 7]}, :group_claim_unresolved},
      {%{"groups" => [@group], "hasgroups" => true}, :group_claim_unresolved},
      {%{"groups" => [@group], "hasgroups" => nil}, :group_claim_unresolved},
      {%{"groups" => [@group], "_claim_names" => %{"groups" => "src1"}}, :group_claim_unresolved},
      {%{"groups" => [@group], "_claim_names" => nil}, :group_claim_unresolved}
    ]

    for {claims, expected} <- cases do
      result = EntraVerifier.verify_id_token(EntraStub.id_token(claims))

      case expected do
        :ok -> assert {:ok, _} = result, inspect(claims)
        reason -> assert result == {:error, reason}, inspect(claims)
      end
    end
  end

  test "login rejects a user outside the required group" do
    {:ok, %{state: state, binding: binding}} = SymmetryControl.Accounts.start_login(String.duplicate("c", 43), nil)

    assert SymmetryControl.Accounts.complete_login(state, EntraStub.id_token(), binding) ==
             {:error, {:entra, :group_required}}
  end
end
