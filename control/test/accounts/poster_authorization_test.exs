defmodule SymmetryControl.Accounts.PosterAuthorizationTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Accounts

  test "the poster actor is bounded by its column instead of failing in the database" do
    user = Fixtures.user()
    automation = Fixtures.enroll(user, instance_kind: "automation")

    authorize = fn actor ->
      Accounts.authorize_dedicated_poster(automation.id, user.id, %{provider: "github", actor: actor})
    end

    assert authorize.(String.duplicate("a", 256)) == {:error, :invalid_poster_authorization}
    assert {:ok, %{dedicated_poster: true}} = authorize.(String.duplicate("é", 255))
  end
end
