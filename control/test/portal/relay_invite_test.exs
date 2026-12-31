defmodule SymmetryControlWeb.PortalRelayInviteTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Portal.Workspace

  test "an untyped note is refused by the schema at the seam and by the domain" do
    world = World.new()
    attrs = %{"target_user_id" => Fixtures.user().id, "note" => 123}

    conn = json_post(as(world.session.raw_token), "/portal/api/workrooms/#{world.room_id}/relay-invite", attrs)

    assert json_response(conn, 400)["error"] == "malformed_wire_json"

    assert Workspace.relay_invite(world.session, world.room_id, attrs) ==
             {:error, {:invalid_field, "note", "invalid_request"}}
  end
end
