defmodule SymmetryControl.Gdd.HumanGrantTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd

  test "only the driver grants a confirmation, once per action and destination" do
    world = GddFixtures.world()

    grant = %{
      action_key: Fixtures.unique("publish-action"),
      provider: "github",
      destination_repo: "acme/widgets",
      target_branch: "main"
    }

    confirm = fn session, attrs -> Gdd.grant_human_confirmation(world.task_id, session, Map.merge(grant, attrs)) end

    assert confirm.(Fixtures.sign_in(), %{}) == {:error, :driver_mismatch}
    assert confirm.(world.instance.credential, %{}) == {:error, :unauthorized_credential_class}
    assert confirm.(world.session, %{target_branch: "bad..ref"}) == {:error, :invalid_grant}
    assert count("gdd_human_confirmation_grants") == 0

    assert {:ok, first} = confirm.(world.session, %{})
    assert confirm.(world.session, %{}) == {:ok, first}
    assert confirm.(world.session, %{target_branch: "release"}) == {:error, :idempotency_conflict}
    assert count("gdd_human_confirmation_grants") == 1
  end
end
