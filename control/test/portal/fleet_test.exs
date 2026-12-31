defmodule SymmetryControl.Portal.FleetTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Portal.Fleet
  alias SymmetryControlWeb.Presence

  defp overview(credential) do
    {:ok, overview} = Fleet.fleet_overview(credential)
    overview
  end

  test "an enrolled instance is online only while tracked, and missing provenance is empty" do
    user = Fixtures.user()
    credential = Fixtures.sign_in(user)
    instance = Fixtures.enroll(user)
    find = fn -> Enum.find(overview(credential)["instances"], &(&1["instance_id"] == instance.id)) end

    insert!("instance_harness_status", %{
      instance_id: instance.id,
      provenance: %{"entries" => %{}},
      reported_at: DateTime.utc_now()
    })

    assert %{"online" => false, "presence_state" => "disconnected", "provenance" => []} = find.()

    {:ok, _} = Presence.track(self(), "fleet:" <> user.team_id, instance.id, %{})

    assert %{"online" => true, "presence_state" => "online"} = find.()
  end

  test "executable artifacts wait for approval; inert ones need none" do
    artifact = fn id, kind, mode ->
      %{
        "id" => id,
        "kind" => kind,
        "target_path" => ".agents/#{id}",
        "content_sha256" => Fixtures.sha256(id),
        "files" => [%{"path" => id, "mode" => mode, "content_base64" => Base.encode64("content")}]
      }
    end

    Fixtures.bundle_revision(%{
      manifest: %{"artifacts" => [artifact.("run.sh", "skill", 0o755), artifact.("guide.md", "skill", 0o644)]}
    })

    overview = overview(Fixtures.sign_in())
    by_id = Map.new(overview["current_bundle"]["artifacts"], &{&1["id"], &1})

    assert %{"executable" => true, "approved" => false, "approval_state" => "pending"} = by_id["run.sh"]
    assert %{"executable" => false, "approved" => false, "approval_state" => "not_required"} = by_id["guide.md"]
    assert Enum.map(overview["pending_approvals"], & &1["id"]) == ["run.sh"]
  end
end
