defmodule SymmetryControl.ExecutionFenceTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Accounts
  alias SymmetryControl.AuthFixtures
  alias SymmetryControl.Execution.Fence

  test "lock_and_authorize_instance!/2 rejects a revoked instance with :credential_revoked" do
    user = AuthFixtures.user()
    {instance, _token} = AuthFixtures.instance(user)
    run = AuthFixtures.run(instance)

    assert {:ok, %Fence{}} =
             Repo.transaction(fn -> Fence.lock_and_authorize_instance!(run.run_id, instance.id) end)

    assert :ok = Accounts.revoke_instance(instance.id, user.id)

    assert {:error, :credential_revoked} =
             Repo.transaction(fn -> Fence.lock_and_authorize_instance!(run.run_id, instance.id) end)
  end
end
